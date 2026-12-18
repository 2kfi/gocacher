// Package cachearchive exports and restores the durable contents of gocahcer caches.
package cachearchive

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	formatVersion   = 1
	manifestName    = "manifest.json"
	maxManifestSize = 8 << 20
	maxFiles        = 1_000_000
	maxExpandedSize = int64(1 << 40)
)

// Component maps an archive namespace to a configured cache directory.
type Component struct {
	Name string
	Root string
}

type fileEntry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Mode   int64  `json:"mode"`
}

type manifest struct {
	Version   int         `json:"version"`
	CreatedAt time.Time   `json:"created_at"`
	Files     []fileEntry `json:"files"`
}

// Export writes a portable tar archive. Set compress to true for .tar.gz;
// false produces a plain .tar file.
func Export(output io.Writer, components []Component, compress bool) error {
	entries := make([]fileEntry, 0)
	roots := make(map[string]string, len(components))
	for _, component := range components {
		if !validComponent(component.Name) || component.Root == "" {
			return fmt.Errorf("invalid cache component %q", component.Name)
		}
		if _, exists := roots[component.Name]; exists {
			return fmt.Errorf("duplicate cache component %q", component.Name)
		}
		root, err := filepath.Abs(component.Root)
		if err != nil {
			return err
		}
		roots[component.Name] = root
		err = filepath.WalkDir(root, func(filename string, item os.DirEntry, walkErr error) error {
			if walkErr != nil {
				if errors.Is(walkErr, os.ErrNotExist) && filename == root {
					return filepath.SkipDir
				}
				return walkErr
			}
			if item.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if item.IsDir() {
				return nil
			}
			info, err := item.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || isTemporary(item.Name()) {
				return nil
			}
			rel, err := filepath.Rel(root, filename)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if !safeArchivePath(rel) {
				return fmt.Errorf("unsafe cache path %q", rel)
			}
			sum, size, err := hashFile(filename)
			if err != nil {
				return err
			}
			entries = append(entries, fileEntry{
				Path: component.Name + "/" + rel, Size: size,
				SHA256: sum, Mode: int64(info.Mode().Perm()),
			})
			if len(entries) > maxFiles {
				return fmt.Errorf("cache archive exceeds %d files", maxFiles)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("scan %s cache: %w", component.Name, err)
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	var total int64
	for _, entry := range entries {
		if entry.Size > maxExpandedSize-total {
			return fmt.Errorf("cache archive exceeds %d bytes uncompressed", maxExpandedSize)
		}
		total += entry.Size
	}
	data, err := json.Marshal(manifest{Version: formatVersion, CreatedAt: time.Now().UTC(), Files: entries})
	if err != nil {
		return err
	}

	var archiveWriter io.Writer = output
	var gz *gzip.Writer
	if compress {
		gz = gzip.NewWriter(output)
		gz.Name = "gocahcer-cache.tar"
		archiveWriter = gz
	}
	tw := tar.NewWriter(archiveWriter)
	finishWithError := func(cause error) error {
		_ = tw.Close()
		if gz != nil {
			_ = gz.Close()
		}
		return cause
	}
	if err := tw.WriteHeader(&tar.Header{
		Name: manifestName, Mode: 0600, Size: int64(len(data)),
		Typeflag: tar.TypeReg, ModTime: time.Now().UTC(),
	}); err != nil {
		return finishWithError(err)
	}
	if _, err := tw.Write(data); err != nil {
		return finishWithError(err)
	}
	for _, entry := range entries {
		component, rel, _ := strings.Cut(entry.Path, "/")
		filename := filepath.Join(roots[component], filepath.FromSlash(rel))
		info, err := os.Stat(filename)
		if err != nil {
			return finishWithError(fmt.Errorf("open %s: %w", entry.Path, err))
		}
		if !info.Mode().IsRegular() || info.Size() != entry.Size {
			return finishWithError(fmt.Errorf("cache file changed during export: %s", entry.Path))
		}
		if err := tw.WriteHeader(&tar.Header{
			Name: entry.Path, Mode: entry.Mode, Size: entry.Size,
			Typeflag: tar.TypeReg, ModTime: info.ModTime().UTC(),
		}); err != nil {
			return finishWithError(err)
		}
		file, err := os.Open(filename)
		if err != nil {
			return finishWithError(err)
		}
		hash := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(tw, hash), file)
		closeErr := file.Close()
		if copyErr != nil {
			return finishWithError(copyErr)
		}
		if closeErr != nil {
			return finishWithError(closeErr)
		}
		if written != entry.Size || hex.EncodeToString(hash.Sum(nil)) != entry.SHA256 {
			return finishWithError(fmt.Errorf("cache file changed during export: %s", entry.Path))
		}
	}
	if err := tw.Close(); err != nil {
		if gz != nil {
			_ = gz.Close()
		}
		return err
	}
	if gz != nil {
		return gz.Close()
	}
	return nil
}

// Import auto-detects gzip-compressed and plain tar archives. It validates the
// complete archive in a private staging directory before merging cache files.
func Import(input io.Reader, components []Component) error {
	roots := make(map[string]string, len(components))
	for _, component := range components {
		if !validComponent(component.Name) || component.Root == "" {
			return fmt.Errorf("invalid cache component %q", component.Name)
		}
		if _, exists := roots[component.Name]; exists {
			return fmt.Errorf("duplicate cache component %q", component.Name)
		}
		root, err := filepath.Abs(component.Root)
		if err != nil {
			return err
		}
		roots[component.Name] = root
	}
	buffered := bufio.NewReader(input)
	var archiveReader io.Reader = buffered
	var gz *gzip.Reader
	magic, _ := buffered.Peek(2)
	if len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		var err error
		gz, err = gzip.NewReader(buffered)
		if err != nil {
			return fmt.Errorf("open gzip archive: %w", err)
		}
		defer gz.Close()
		archiveReader = gz
	}
	tr := tar.NewReader(archiveReader)
	header, err := tr.Next()
	if err != nil {
		return fmt.Errorf("read cache archive manifest: %w", err)
	}
	if header.Name != manifestName || header.Typeflag != tar.TypeReg || header.Size < 0 || header.Size > maxManifestSize {
		return errors.New("cache archive must begin with a regular manifest.json file")
	}
	manifestBytes, err := io.ReadAll(io.LimitReader(tr, maxManifestSize+1))
	if err != nil {
		return err
	}
	if int64(len(manifestBytes)) != header.Size {
		return errors.New("truncated cache archive manifest")
	}
	var parsed manifest
	if err := json.Unmarshal(manifestBytes, &parsed); err != nil {
		return fmt.Errorf("decode cache archive manifest: %w", err)
	}
	if parsed.Version != formatVersion {
		return fmt.Errorf("unsupported cache archive version %d", parsed.Version)
	}
	if len(parsed.Files) > maxFiles {
		return fmt.Errorf("cache archive exceeds %d files", maxFiles)
	}
	expected := make(map[string]fileEntry, len(parsed.Files))
	var total int64
	for _, entry := range parsed.Files {
		component, rel, ok := strings.Cut(entry.Path, "/")
		if !ok || !validComponent(component) || !safeArchivePath(rel) {
			return fmt.Errorf("unsafe archive path %q", entry.Path)
		}
		if _, ok := roots[component]; !ok {
			return fmt.Errorf("archive contains unsupported cache component %q", component)
		}
		if entry.Size < 0 || len(entry.SHA256) != sha256.Size*2 || entry.Mode < 0 || entry.Mode > 0777 {
			return fmt.Errorf("invalid manifest entry %q", entry.Path)
		}
		if _, duplicate := expected[entry.Path]; duplicate {
			return fmt.Errorf("duplicate manifest path %q", entry.Path)
		}
		expected[entry.Path] = entry
		if entry.Size > maxExpandedSize-total {
			return fmt.Errorf("cache archive exceeds %d bytes uncompressed", maxExpandedSize)
		}
		total += entry.Size
	}
	stage, err := os.MkdirTemp("", "gocahcer-cache-import-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	seen := make(map[string]bool, len(expected))
	for {
		header, err = tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read cache archive: %w", err)
		}
		if header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA {
			return fmt.Errorf("archive entry %q is not a regular file", header.Name)
		}
		entry, ok := expected[header.Name]
		if !ok || seen[header.Name] {
			return fmt.Errorf("unexpected or duplicate archive entry %q", header.Name)
		}
		if header.Size != entry.Size {
			return fmt.Errorf("size mismatch for %q", header.Name)
		}
		component, rel, _ := strings.Cut(entry.Path, "/")
		destination := filepath.Join(stage, component, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
			return err
		}
		file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		hash := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(file, hash), io.LimitReader(tr, entry.Size+1))
		syncErr := file.Sync()
		closeErr := file.Close()
		if copyErr != nil {
			return copyErr
		}
		if syncErr != nil {
			return syncErr
		}
		if closeErr != nil {
			return closeErr
		}
		if written != entry.Size || hex.EncodeToString(hash.Sum(nil)) != entry.SHA256 {
			return fmt.Errorf("integrity check failed for %q", entry.Path)
		}
		seen[entry.Path] = true
	}
	if len(seen) != len(expected) {
		return fmt.Errorf("archive is incomplete: received %d of %d files", len(seen), len(expected))
	}
	// All manifest-listed payload bytes have been consumed and checked. Avoid
	// draining arbitrary trailing gzip data after the tar end marker.

	paths := make([]string, 0, len(expected))
	for name := range expected {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	targets := make(map[string]string, len(paths))
	for _, name := range paths {
		entry := expected[name]
		component, rel, _ := strings.Cut(entry.Path, "/")
		target, err := safeTarget(roots[component], rel)
		if err != nil {
			return fmt.Errorf("prepare import %s: %w", name, err)
		}
		targets[name] = target
	}
	for _, name := range paths {
		entry := expected[name]
		component, rel, _ := strings.Cut(entry.Path, "/")
		source := filepath.Join(stage, component, filepath.FromSlash(rel))
		if err := atomicCopy(source, targets[name], os.FileMode(entry.Mode)); err != nil {
			return fmt.Errorf("import %s: %w", name, err)
		}
	}
	return nil
}

func hashFile(filename string) (string, int64, error) {
	file, err := os.Open(filename)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hash.Sum(nil)), size, nil
}

func validComponent(value string) bool {
	switch value {
	case "oci", "apt", "pacman", "pip":
		return true
	default:
		return false
	}
}

func safeArchivePath(value string) bool {
	if value == "" || strings.ContainsAny(value, "\\\x00:") || strings.HasPrefix(value, "/") {
		return false
	}
	clean := path.Clean(value)
	return clean == value && clean != "." && clean != ".." && !strings.HasPrefix(clean, "../")
}

func isTemporary(name string) bool {
	lower := strings.ToLower(name)
	for _, prefix := range []string{".tmp-", ".apt-download-", ".apt-metadata-", ".pacman-", ".pypi-", ".gocahcer-import-", ".upload-"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return strings.HasSuffix(lower, ".part") || strings.HasSuffix(lower, ".tmp")
}

func safeTarget(root, relative string) (string, error) {
	if !safeArchivePath(relative) {
		return "", errors.New("unsafe relative path")
	}
	if err := os.MkdirAll(root, 0750); err != nil {
		return "", err
	}
	current, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	parts := strings.Split(filepath.FromSlash(relative), string(os.PathSeparator))
	for _, part := range parts[:len(parts)-1] {
		current = filepath.Join(current, part)
		info, statErr := os.Lstat(current)
		if errors.Is(statErr, os.ErrNotExist) {
			if err := os.Mkdir(current, 0750); err != nil && !errors.Is(err, os.ErrExist) {
				return "", err
			}
			info, statErr = os.Lstat(current)
		}
		if statErr != nil {
			return "", statErr
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("path component %q is not a real directory", current)
		}
	}
	target := filepath.Join(current, filepath.Base(filepath.FromSlash(relative)))
	if info, statErr := os.Lstat(target); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("refusing to replace a symlink")
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return "", statErr
	}
	return target, nil
}

func atomicCopy(source, target string, mode os.FileMode) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	tmp, err := os.CreateTemp(filepath.Dir(target), ".gocahcer-import-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := io.Copy(tmp, input); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode.Perm()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(target))
	if err == nil {
		err = dir.Sync()
		_ = dir.Close()
	}
	return err
}
