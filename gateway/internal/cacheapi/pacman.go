package cacheapi

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/klauspost/compress/zstd"
)

type pacmanPackage struct {
	Name       string
	Version    string
	Filename   string
	Repository string
	Depends    []string
	Provides   []string
}

const maxPacmanDatabaseBytes = 256 << 20

func (h *Handler) prefetchPacman(ctx context.Context, request Request) (Result, error) {
	result := Result{Ecosystem: "pacman", Requested: append([]string(nil), request.Packages...)}
	if h.cfg.Pacman == nil {
		return result, errors.New("Pacman cache is disabled")
	}
	if !validToken(request.Architecture) {
		return result, errors.New("Pacman requires a valid architecture")
	}
	repositories := append([]string(nil), request.Repositories...)
	if len(repositories) == 0 && request.Repository != "" {
		repositories = append(repositories, request.Repository)
	}
	if len(repositories) == 0 {
		return result, errors.New("Pacman requires repository or repositories")
	}

	packages := make(map[string]pacmanPackage)
	providers := make(map[string]string)
	seenRepositories := make(map[string]bool)
	architecture, ok := h.cfg.PacmanConfig.Architectures[request.Architecture]
	if !ok {
		return result, fmt.Errorf("Pacman architecture %q is not configured", request.Architecture)
	}
	for _, repo := range repositories {
		if !validToken(repo) || seenRepositories[repo] {
			return result, fmt.Errorf("invalid or duplicate Pacman repository %q", repo)
		}
		seenRepositories[repo] = true
		repository, ok := h.cfg.PacmanConfig.Repositories[repo]
		if !ok || !containsString(repository.Architectures, request.Architecture) || architecture.Paths[repo] == "" {
			return result, fmt.Errorf("Pacman repository %q is not available for architecture %q", repo, request.Architecture)
		}

		dbRoute := "/pacman/repos/" + request.Architecture + "/" + repo + "/" + repo + ".db"
		db, err := fetchMetadata(ctx, h.cfg.Pacman, dbRoute, nil, maxPacmanDatabaseBytes)
		if err != nil {
			return result, fmt.Errorf("fetch Pacman repository database %s: %w", repo, err)
		}
		result.ObjectsFetched++
		result.BytesFetched += int64(len(db))
		records, repoProviders, err := parsePacmanDatabase(db)
		if err != nil {
			return result, fmt.Errorf("parse Pacman repository database %s: %w", repo, err)
		}
		for name, pkg := range records {
			pkg.Repository = repo
			if _, exists := packages[name]; !exists {
				packages[name] = pkg
			}
		}
		for name, provider := range repoProviders {
			if _, exists := providers[name]; !exists {
				providers[name] = provider
			}
		}
	}
	if len(packages) == 0 {
		return result, errors.New("selected Pacman repositories contain no package descriptors")
	}

	queue := make([]string, 0, len(request.Packages))
	rootNames := make(map[string]bool, len(request.Packages))
	for _, name := range request.Packages {
		normalized := pacmanDependencyName(name)
		queue = append(queue, normalized)
		rootNames[normalized] = true
	}
	visited := make(map[string]bool)
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if name == "" || visited[name] {
			continue
		}
		pkg, ok := packages[name]
		if !ok {
			if provider, exists := providers[name]; exists {
				pkg, ok = packages[provider]
			}
		}
		if !ok {
			if rootNames[name] {
				return result, fmt.Errorf("Pacman package %q was not found in the selected repositories", name)
			}
			result.UnresolvedDependencies = appendUnique(result.UnresolvedDependencies, name)
			continue
		}
		visited[pkg.Name] = true
		if len(visited) > maxDependencyCount {
			return result, fmt.Errorf("Pacman dependency graph exceeds %d packages", maxDependencyCount)
		}
		if pkg.Filename == "" || strings.Contains(pkg.Filename, "/") || !validToken(pkg.Filename) {
			return result, fmt.Errorf("Pacman package %s has an unsafe FILENAME field", pkg.Name)
		}
		artifactRoute := "/pacman/repos/" + request.Architecture + "/" + pkg.Repository + "/" + pkg.Filename
		n, fetchErr := fetchArtifact(ctx, h.cfg.Pacman, artifactRoute, nil)
		if fetchErr != nil {
			return result, fmt.Errorf("prefetch Pacman package %s: %w", pkg.Name, fetchErr)
		}
		result.ObjectsFetched++
		result.BytesFetched += n
		result.Resolved = append(result.Resolved, pkg.Name+"="+pkg.Version)
		if request.includeDependencies() {
			for _, dependency := range pkg.Depends {
				if !visited[dependency] {
					queue = append(queue, dependency)
				}
			}
		}
	}
	return result, nil
}

// parsePacmanDatabase accepts gzip, zstd, and uncompressed tar sync databases.
func parsePacmanDatabase(data []byte) (map[string]pacmanPackage, map[string]string, error) {
	var input io.Reader = bytes.NewReader(data)
	var closeInput func()
	switch {
	case len(data) >= 4 && bytes.Equal(data[:4], []byte{0x28, 0xb5, 0x2f, 0xfd}):
		decoder, err := zstd.NewReader(input, zstd.WithDecoderMaxMemory(maxPacmanDatabaseBytes))
		if err != nil {
			return nil, nil, fmt.Errorf("decode zstd Pacman database: %w", err)
		}
		input = decoder
		closeInput = decoder.Close
	case len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b:
		decoder, err := gzip.NewReader(input)
		if err != nil {
			return nil, nil, fmt.Errorf("decode gzip Pacman database: %w", err)
		}
		input = decoder
		closeInput = func() { _ = decoder.Close() }
	}
	if closeInput != nil {
		defer closeInput()
	}
	reader := tar.NewReader(input)
	packages := make(map[string]pacmanPackage)
	providers := make(map[string]string)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read Pacman repository archive: %w", err)
		}
		if header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA {
			continue
		}
		if header.Size < 0 || header.Size > 16<<20 || !strings.HasSuffix(header.Name, "/desc") {
			continue
		}
		body, err := io.ReadAll(io.LimitReader(reader, header.Size+1))
		if err != nil || int64(len(body)) != header.Size {
			return nil, nil, fmt.Errorf("read Pacman descriptor %s", header.Name)
		}
		fields := parseALPMFields(body)
		name := firstValue(fields["NAME"])
		filename := firstValue(fields["FILENAME"])
		if name == "" || filename == "" {
			continue
		}
		pkg := pacmanPackage{
			Name: name, Version: firstValue(fields["VERSION"]),
			Filename: filename, Depends: pacmanDependencyNames(fields["DEPENDS"]),
			Provides: pacmanDependencyNames(fields["PROVIDES"]),
		}
		packages[name] = pkg
		for _, provided := range pkg.Provides {
			if _, exists := providers[provided]; !exists {
				providers[provided] = name
			}
		}
	}
	return packages, providers, nil
}

func parseALPMFields(data []byte) map[string][]string {
	fields := make(map[string][]string)
	current := ""
	for _, line := range strings.Split(string(data), "\n") {
		if len(line) > 2 && strings.HasPrefix(line, "%") && strings.HasSuffix(line, "%") {
			current = strings.Trim(line, "%")
			continue
		}
		if current != "" && strings.TrimSpace(line) != "" {
			fields[current] = append(fields[current], strings.TrimSpace(line))
		}
	}
	return fields
}

func firstValue(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func pacmanDependencyNames(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		name := pacmanDependencyName(value)
		if name != "" {
			result = append(result, name)
		}
	}
	return result
}

func pacmanDependencyName(value string) string {
	value = strings.TrimSpace(value)
	for i, r := range value {
		if r == '<' || r == '>' || r == '=' || r == ':' {
			value = value[:i]
			break
		}
	}
	return strings.TrimSpace(value)
}
