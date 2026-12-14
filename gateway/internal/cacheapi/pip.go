package cacheapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

const maxProjectMetadataBytes = 32 << 20

type pipProjectMetadata struct {
	Info struct {
		Name         string   `json:"name"`
		Version      string   `json:"version"`
		RequiresDist []string `json:"requires_dist"`
	} `json:"info"`
}

type pipFile struct {
	Filename string          `json:"filename"`
	URL      string          `json:"url"`
	Yanked   json.RawMessage `json:"yanked"`
}

type pipSimpleDocument struct {
	Files []pipFile `json:"files"`
}

func (h *Handler) prefetchPip(ctx context.Context, request Request) (Result, error) {
	result := Result{Ecosystem: "pip", Requested: append([]string(nil), request.Packages...)}
	if h.cfg.PyPI == nil {
		return result, errors.New("PyPI cache is disabled")
	}
	prefix := h.cfg.PyPIPrefix
	if prefix == "" {
		return result, errors.New("PyPI public prefix is not configured")
	}
	queue := make([]string, 0, len(request.Packages))
	rootNames := make(map[string]bool, len(request.Packages))
	for _, name := range request.Packages {
		normalized := normalizePipName(name)
		if normalized == "" {
			return result, fmt.Errorf("invalid pip project name %q", name)
		}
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
		visited[name] = true
		if len(visited) > maxDependencyCount {
			return result, fmt.Errorf("pip dependency graph exceeds %d projects", maxDependencyCount)
		}
		metadataRoute := strings.TrimSuffix(prefix, "/") + "/pypi/" + url.PathEscape(name) + "/json"
		metadataBytes, err := fetchMetadata(ctx, h.cfg.PyPI, metadataRoute, nil, maxProjectMetadataBytes)
		if err != nil {
			if rootNames[name] {
				return result, fmt.Errorf("resolve pip project %s: %w", name, err)
			}
			result.UnresolvedDependencies = appendUnique(result.UnresolvedDependencies, name)
			continue
		}
		var metadata pipProjectMetadata
		if err := json.Unmarshal(metadataBytes, &metadata); err != nil {
			return result, fmt.Errorf("decode PyPI metadata for %s: %w", name, err)
		}
		simpleRoute := strings.TrimSuffix(prefix, "/") + "/+simple/" + url.PathEscape(name) + "/"
		headers := make(http.Header)
		headers.Set("Accept", "application/vnd.pypi.simple.v1+json")
		simpleBytes, err := fetchMetadata(ctx, h.cfg.PyPI, simpleRoute, headers, maxProjectMetadataBytes)
		if err != nil {
			return result, fmt.Errorf("load PyPI release files for %s: %w", name, err)
		}
		var simple pipSimpleDocument
		if err := json.Unmarshal(simpleBytes, &simple); err != nil {
			return result, fmt.Errorf("decode PyPI Simple API response for %s: %w", name, err)
		}
		selected := selectPipArtifact(simple.Files, metadata.Info.Name, metadata.Info.Version, request.Platform)
		if selected == nil {
			return result, fmt.Errorf("PyPI project %s has no usable release files", name)
		}
		artifactRoute, err := localPipRoute(selected.URL, prefix)
		if err != nil {
			return result, fmt.Errorf("PyPI project %s has an invalid local artifact URL: %w", name, err)
		}
		n, err := fetchArtifact(ctx, h.cfg.PyPI, artifactRoute, nil)
		if err != nil {
			return result, fmt.Errorf("prefetch pip project %s: %w", name, err)
		}
		result.ObjectsFetched++
		result.BytesFetched += n
		version := metadata.Info.Version
		if version == "" {
			version = "latest"
		}
		projectName := metadata.Info.Name
		if projectName == "" {
			projectName = name
		}
		result.Resolved = append(result.Resolved, projectName+"=="+version)
		if request.includeDependencies() {
			for _, raw := range metadata.Info.RequiresDist {
				dependency := parsePEP508Name(raw)
				if dependency != "" && !visited[dependency] {
					queue = append(queue, dependency)
				}
			}
		}
	}
	return result, nil
}

func selectPipArtifact(files []pipFile, project, version, platform string) *pipFile {
	var source, universal, matching, fallback *pipFile
	normalizedProject := normalizePipName(project)
	projectPrefix := normalizedProject + "-" + strings.ToLower(version) + "-"
	wheelProjectPrefix := strings.ReplaceAll(normalizedProject, "-", "_") + "-" + strings.ToLower(version) + "-"
	for i := range files {
		file := &files[i]
		if file.URL == "" || isYanked(file.Yanked) {
			continue
		}
		lower := strings.ToLower(file.Filename)
		if version != "" && !strings.HasPrefix(lower, projectPrefix) && !strings.HasPrefix(lower, wheelProjectPrefix) {
			continue
		}
		switch {
		case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".zip"), strings.HasSuffix(lower, ".tar.bz2"), strings.HasSuffix(lower, ".tar.xz"):
			if source == nil {
				source = file
			}
		case strings.HasSuffix(lower, ".whl"):
			if strings.Contains(lower, "py3-none-any") {
				universal = file
			}
			if platform != "" && strings.Contains(lower, strings.ToLower(strings.ReplaceAll(platform, "-", "_"))) {
				matching = file
			}
			if fallback == nil {
				fallback = file
			}
		}
	}
	if universal != nil {
		return universal
	}
	if matching != nil {
		return matching
	}
	if source != nil {
		return source
	}
	return fallback
}

func isYanked(value json.RawMessage) bool {
	if len(value) == 0 || string(value) == "null" || string(value) == "false" || string(value) == "\"\"" {
		return false
	}
	return true
}

func localPipRoute(raw, prefix string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if parsed.User != nil || parsed.Path == "" {
		return "", errors.New("invalid URL")
	}
	if parsed.Scheme != "" && parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", errors.New("unsupported URL scheme")
	}
	expectedPrefix := strings.TrimSuffix(prefix, "/") + "/files/"
	if !strings.HasPrefix(parsed.Path, expectedPrefix) {
		return "", errors.New("URL is outside the configured local PyPI artifact route")
	}
	return parsed.EscapedPath(), nil
}

var pep508Name = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*`)

func parsePEP508Name(value string) string {
	value = strings.TrimSpace(value)
	if strings.Contains(value, " @ ") {
		value = strings.SplitN(value, " @ ", 2)[0]
	}
	name := pep508Name.FindString(value)
	return normalizePipName(name)
}

func normalizePipName(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var b strings.Builder
	separator := false
	for _, r := range value {
		if r == '-' || r == '_' || r == '.' {
			if !separator && b.Len() > 0 {
				b.WriteByte('-')
			}
			separator = true
			continue
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			separator = false
			continue
		}
		return ""
	}
	return strings.Trim(b.String(), "-")
}
