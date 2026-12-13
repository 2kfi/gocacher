package pacman

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type cacheMetadata struct {
	FetchedAt    time.Time `json:"fetched_at"`
	Size         int64     `json:"size"`
	SHA256       string    `json:"sha256"`
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"last_modified,omitempty"`
	ContentType  string    `json:"content_type,omitempty"`
	Package      bool      `json:"package"`
	Upstream     string    `json:"upstream,omitempty"`
}

var errCacheObjectTooLarge = errors.New("Pacman artifact exceeds the configured cache size limit")

type diskCache struct {
	root     string
	maxSize  int64
	mu       sync.RWMutex
	verifyMu sync.Mutex
	tempMu   sync.Mutex
	temps    map[string]struct{}
	inUse    map[string]int
	verified map[string]fileFingerprint
}

type fileFingerprint struct {
	size    int64
	modTime int64
	digest  string
}

func newDiskCache(root string, maxSize int64) (*diskCache, error) {
	if root == "" {
		return nil, errors.New("pacman.cache_dir is required")
	}
	if maxSize <= 0 {
		return nil, errors.New("pacman.max_cache_size must be greater than zero")
	}
	if err := os.MkdirAll(filepath.Join(root, "objects"), 0o750); err != nil {
		return nil, fmt.Errorf("create pacman cache: %w", err)
	}
	return &diskCache{
		root: root, maxSize: maxSize,
		temps:    make(map[string]struct{}),
		inUse:    make(map[string]int),
		verified: make(map[string]fileFingerprint),
	}, nil
}

func cacheID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// protect leases an object while a request revalidates or refreshes it.
func (c *diskCache) protect(id string) func() {
	c.mu.Lock()
	c.inUse[id]++
	c.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			if c.inUse[id] <= 1 {
				delete(c.inUse, id)
			} else {
				c.inUse[id]--
			}
			c.mu.Unlock()
		})
	}
}

func (c *diskCache) objectPath(id string) string {
	return filepath.Join(c.root, "objects", id+".blob")
}

func (c *diskCache) metadataPath(id string) string {
	return filepath.Join(c.root, "objects", id+".json")
}

func (c *diskCache) open(id string) (*os.File, *cacheMetadata, error) {
	c.mu.RLock()
	metaBytes, err := os.ReadFile(c.metadataPath(id))
	if err != nil {
		c.mu.RUnlock()
		return nil, nil, err
	}
	var meta cacheMetadata
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		c.mu.RUnlock()
		return nil, nil, fmt.Errorf("decode cache metadata: %w", err)
	}
	file, err := os.Open(c.objectPath(id))
	if err != nil {
		c.mu.RUnlock()
		return nil, nil, err
	}
	info, err := file.Stat()
	c.mu.RUnlock()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	if info.Size() != meta.Size || len(meta.SHA256) != sha256.Size*2 {
		file.Close()
		c.remove(id)
		return nil, nil, errors.New("cached object failed size or digest metadata validation")
	}
	if err := c.verify(id, file, info, meta.SHA256); err != nil {
		file.Close()
		c.remove(id)
		return nil, nil, err
	}
	return file, &meta, nil
}

func (c *diskCache) verify(id string, file *os.File, info os.FileInfo, digest string) error {
	fingerprint := fileFingerprint{size: info.Size(), modTime: info.ModTime().UnixNano(), digest: digest}
	c.verifyMu.Lock()
	defer c.verifyMu.Unlock()
	if known, ok := c.verified[id]; ok && known == fingerprint {
		_, err := file.Seek(0, io.SeekStart)
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != strings.ToLower(digest) {
		return errors.New("cached object checksum mismatch")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	c.verified[id] = fingerprint
	return nil
}

func (c *diskCache) store(id string, body io.Reader, expectedSize int64, headers map[string][]string, packageObject bool, upstream string) (*cacheMetadata, error) {
	if expectedSize > c.maxSize {
		return nil, fmt.Errorf("%w: response declares %d bytes; maximum is %d", errCacheObjectTooLarge, expectedSize, c.maxSize)
	}
	dir := filepath.Join(c.root, "objects")
	tmp, err := os.CreateTemp(dir, ".pacman-*.part")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	c.tempMu.Lock()
	c.temps[tmpName] = struct{}{}
	c.tempMu.Unlock()
	ok := false
	defer func() {
		tmp.Close()
		if !ok {
			_ = os.Remove(tmpName)
		}
		c.tempMu.Lock()
		delete(c.temps, tmpName)
		c.tempMu.Unlock()
	}()

	h := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(body, c.maxSize+1))
	if err != nil {
		return nil, fmt.Errorf("stream upstream artifact: %w", err)
	}
	if written > c.maxSize {
		return nil, fmt.Errorf("%w: response exceeded %d bytes", errCacheObjectTooLarge, c.maxSize)
	}
	if expectedSize >= 0 && written != expectedSize {
		return nil, fmt.Errorf("incomplete upstream artifact: received %d bytes, expected %d", written, expectedSize)
	}
	if err := tmp.Sync(); err != nil {
		return nil, fmt.Errorf("sync temporary artifact: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("close temporary artifact: %w", err)
	}

	meta := &cacheMetadata{
		FetchedAt: time.Now().UTC(),
		Size:      written,
		SHA256:    hex.EncodeToString(h.Sum(nil)),
		Package:   packageObject,
		Upstream:  upstream,
	}
	meta.ETag = firstHeader(headers, "ETag")
	meta.LastModified = firstHeader(headers, "Last-Modified")
	meta.ContentType = firstHeader(headers, "Content-Type")

	c.mu.Lock()
	defer c.mu.Unlock()
	if err := os.Remove(c.metadataPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.Rename(tmpName, c.objectPath(id)); err != nil {
		return nil, err
	}
	if err := writeJSONAtomic(c.metadataPath(id), meta); err != nil {
		os.Remove(c.objectPath(id))
		return nil, err
	}
	info, err := os.Stat(c.objectPath(id))
	if err == nil {
		c.verifyMu.Lock()
		c.verified[id] = fileFingerprint{size: info.Size(), modTime: info.ModTime().UnixNano(), digest: meta.SHA256}
		c.verifyMu.Unlock()
	}
	ok = true
	return meta, nil
}

func (c *diskCache) refresh(id string, meta *cacheMetadata, headers map[string][]string, upstream string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	currentBytes, err := os.ReadFile(c.metadataPath(id))
	if err != nil {
		return fmt.Errorf("read cache metadata before refresh: %w", err)
	}
	var current cacheMetadata
	if err := json.Unmarshal(currentBytes, &current); err != nil {
		return fmt.Errorf("decode cache metadata before refresh: %w", err)
	}
	if current.Size != meta.Size || current.SHA256 != meta.SHA256 {
		return errors.New("cached object changed during metadata revalidation")
	}
	*meta = current
	meta.FetchedAt = time.Now().UTC()
	if value := firstHeader(headers, "ETag"); value != "" {
		meta.ETag = value
	}
	if value := firstHeader(headers, "Last-Modified"); value != "" {
		meta.LastModified = value
	}
	if value := firstHeader(headers, "Content-Type"); value != "" {
		meta.ContentType = value
	}
	if upstream != "" {
		meta.Upstream = upstream
	}
	return writeJSONAtomic(c.metadataPath(id), meta)
}

func writeJSONAtomic(path string, value any) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".metadata-*.part")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	enc := json.NewEncoder(tmp)
	if err := enc.Encode(value); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func firstHeader(headers map[string][]string, name string) string {
	for key, values := range headers {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}

func (c *diskCache) remove(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = os.Remove(c.objectPath(id))
	_ = os.Remove(c.metadataPath(id))
	c.verifyMu.Lock()
	delete(c.verified, id)
	c.verifyMu.Unlock()
}

func (c *diskCache) collect(now time.Time, metadataTTL, packageTTL time.Duration, active func(string) bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	dir := filepath.Join(c.root, "objects")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	type item struct {
		id      string
		size    int64
		modTime time.Time
	}
	items := make([]item, 0, len(entries))
	var total int64
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(name, ".part") {
			tempPath := filepath.Join(dir, name)
			c.tempMu.Lock()
			_, writing := c.temps[tempPath]
			c.tempMu.Unlock()
			if writing {
				continue
			}
			info, statErr := entry.Info()
			if statErr == nil && now.Sub(info.ModTime()) > time.Hour {
				_ = os.Remove(tempPath)
			}
			continue
		}
		if !strings.HasSuffix(name, ".blob") {
			continue
		}
		id := strings.TrimSuffix(name, ".blob")
		if c.inUse[id] > 0 || (active != nil && active(id)) {
			continue
		}
		info, statErr := entry.Info()
		if statErr != nil {
			continue
		}
		metaBytes, readErr := os.ReadFile(c.metadataPath(id))
		if readErr != nil {
			_ = os.Remove(c.objectPath(id))
			continue
		}
		var meta cacheMetadata
		if json.Unmarshal(metaBytes, &meta) != nil {
			_ = os.Remove(c.objectPath(id))
			_ = os.Remove(c.metadataPath(id))
			continue
		}
		ttl := packageTTL
		if !meta.Package {
			ttl = metadataTTL
		}
		if now.Sub(meta.FetchedAt) > ttl {
			_ = os.Remove(c.objectPath(id))
			_ = os.Remove(c.metadataPath(id))
			c.verifyMu.Lock()
			delete(c.verified, id)
			c.verifyMu.Unlock()
			continue
		}
		total += info.Size()
		items = append(items, item{id: id, size: info.Size(), modTime: info.ModTime()})
	}
	if total > c.maxSize {
		sort.Slice(items, func(i, j int) bool { return items[i].modTime.Before(items[j].modTime) })
		for _, it := range items {
			if total <= c.maxSize {
				break
			}
			if c.inUse[it.id] > 0 || (active != nil && active(it.id)) {
				continue
			}
			_ = os.Remove(c.objectPath(it.id))
			_ = os.Remove(c.metadataPath(it.id))
			c.verifyMu.Lock()
			delete(c.verified, it.id)
			c.verifyMu.Unlock()
			total -= it.size
		}
	}
	return nil
}

func isActiveKey(key string, active map[string]struct{}) bool {
	_, ok := active[cacheID(key)]
	return ok
}

func parseHeaderTime(value string, fallback time.Time) time.Time {
	if value == "" {
		return fallback
	}
	if parsed, err := time.Parse(time.RFC1123, value); err == nil {
		return parsed
	}
	if parsed, err := time.Parse(time.RFC1123Z, value); err == nil {
		return parsed
	}
	return fallback
}

// isPackageArtifact recognizes versioned Arch package archives and their
// detached signatures. All other repository files use the short metadata TTL.
func isPackageArtifact(filename string) bool {
	name := filepath.Base(filename)
	name = strings.TrimSuffix(name, ".sig")
	return strings.Contains(name, ".pkg.tar.") || strings.HasSuffix(name, ".pkg.tar")
}
