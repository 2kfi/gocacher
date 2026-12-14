package cacheapi

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

const maxPackageIndexBytes = 256 << 20

type aptPackage struct {
	Name       string
	Version    string
	Filename   string
	Depends    string
	PreDepends string
	Provides   string
}

func (h *Handler) prefetchAPT(ctx context.Context, request Request) (Result, error) {
	result := Result{Ecosystem: "apt", Requested: append([]string(nil), request.Packages...)}
	if h.cfg.APT == nil || !h.cfg.APTConfig.Enabled {
		return result, errors.New("APT cache is disabled")
	}
	mirror, err := h.aptMirror(request.Mirror)
	if err != nil {
		return result, err
	}
	repositoryPath, err := cleanRelativePath(request.RepositoryPath)
	if err != nil {
		return result, fmt.Errorf("repository_path: %w", err)
	}
	if !validToken(request.Architecture) || !validToken(request.Suite) {
		return result, errors.New("APT requires a valid architecture and suite")
	}
	if len(request.Components) == 0 {
		return result, errors.New("APT requires at least one component, such as main")
	}
	for _, component := range request.Components {
		if !validToken(component) {
			return result, fmt.Errorf("invalid APT component %q", component)
		}
	}

	packages := make(map[string]aptPackage)
	providers := make(map[string]string)
	for _, component := range request.Components {
		indexPath := joinURLPath(h.cfg.APTPrefix, mirror, repositoryPath, "dists", request.Suite,
			component, "binary-"+request.Architecture, "Packages.gz")
		body, records, fetchErr := h.fetchAPTIndex(ctx, indexPath)
		if fetchErr != nil {
			return result, fmt.Errorf("load APT index for %s: %w", component, fetchErr)
		}
		result.ObjectsFetched++
		result.BytesFetched += int64(len(body))
		for _, pkg := range records {
			key := strings.ToLower(pkg.Name)
			if key != "" {
				if _, exists := packages[key]; !exists {
					packages[key] = pkg
				}
				for _, provided := range parseAPTDependencies(pkg.Provides) {
					if _, exists := providers[provided]; !exists {
						providers[provided] = key
					}
				}
			}
		}
	}
	if len(packages) == 0 {
		return result, errors.New("APT indexes did not contain any package records")
	}

	queue := make([]string, 0, len(request.Packages))
	rootNames := make(map[string]bool, len(request.Packages))
	for _, name := range request.Packages {
		normalized := aptDependencyName(name)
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
			if provider, found := providers[name]; found {
				pkg, ok = packages[provider]
			}
		}
		if !ok {
			if rootNames[name] {
				return result, fmt.Errorf("APT package %q was not found in the selected indexes", name)
			}
			result.UnresolvedDependencies = appendUnique(result.UnresolvedDependencies, name)
			continue
		}
		pkgName := strings.ToLower(pkg.Name)
		if visited[pkgName] {
			continue
		}
		visited[pkgName] = true
		if len(visited) > maxDependencyCount {
			return result, fmt.Errorf("APT dependency graph exceeds %d packages", maxDependencyCount)
		}
		filename, pathErr := cleanRelativePath(pkg.Filename)
		if pathErr != nil {
			return result, fmt.Errorf("APT package %s has an unsafe Filename field", pkg.Name)
		}
		artifactPath := joinURLPath(h.cfg.APTPrefix, mirror, repositoryPath, filename)
		n, fetchErr := fetchArtifact(ctx, h.cfg.APT, artifactPath, nil)
		if fetchErr != nil {
			return result, fmt.Errorf("prefetch APT package %s: %w", pkg.Name, fetchErr)
		}
		result.ObjectsFetched++
		result.BytesFetched += n
		result.Resolved = append(result.Resolved, pkg.Name+"="+pkg.Version)
		if request.includeDependencies() {
			groups := append(parseAPTDependencyGroups(pkg.PreDepends), parseAPTDependencyGroups(pkg.Depends)...)
			for _, alternatives := range groups {
				selected := ""
				for _, candidate := range alternatives {
					if _, exists := packages[candidate]; exists {
						selected = candidate
						break
					}
					if _, exists := providers[candidate]; exists {
						selected = candidate
						break
					}
				}
				if selected == "" {
					if len(alternatives) > 0 {
						result.UnresolvedDependencies = appendUnique(result.UnresolvedDependencies, strings.Join(alternatives, "|"))
					}
				} else if !visited[selected] {
					queue = append(queue, selected)
				}
			}
		}
	}
	return result, nil
}

func (h *Handler) fetchAPTIndex(ctx context.Context, route string) ([]byte, []aptPackage, error) {
	compressed, err := fetchMetadata(ctx, h.cfg.APT, route, nil, maxPackageIndexBytes)
	if err == nil {
		records, parseErr := parsePackagesIndex(compressed, true)
		if parseErr == nil {
			return compressed, records, nil
		}
	}
	plainRoute := strings.TrimSuffix(route, ".gz")
	plain, plainErr := fetchMetadata(ctx, h.cfg.APT, plainRoute, nil, maxPackageIndexBytes)
	if plainErr != nil {
		if err != nil {
			return nil, nil, fmt.Errorf("Packages.gz: %v; Packages: %w", err, plainErr)
		}
		return nil, nil, fmt.Errorf("Packages index: %w", plainErr)
	}
	records, parseErr := parsePackagesIndex(plain, false)
	if parseErr != nil {
		return nil, nil, parseErr
	}
	return plain, records, nil
}

func (h *Handler) aptMirror(requested string) (string, error) {
	if requested != "" {
		for host := range h.cfg.APTConfig.Mirrors {
			if strings.EqualFold(host, requested) {
				return strings.ToLower(host), nil
			}
		}
		return "", fmt.Errorf("APT mirror %q is not configured", requested)
	}
	if len(h.cfg.APTConfig.Mirrors) != 1 {
		return "", errors.New("APT mirror must be specified when multiple mirrors are configured")
	}
	for host := range h.cfg.APTConfig.Mirrors {
		return strings.ToLower(host), nil
	}
	return "", errors.New("no APT mirror is configured")
}

func parsePackagesIndex(data []byte, compressed bool) ([]aptPackage, error) {
	var input io.Reader = bytes.NewReader(data)
	var gz *gzip.Reader
	if compressed {
		var err error
		gz, err = gzip.NewReader(input)
		if err != nil {
			return nil, fmt.Errorf("Packages.gz is not valid gzip: %w", err)
		}
		defer gz.Close()
		input = gz
	}
	limited := io.LimitReader(input, maxPackageIndexBytes+1)
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	var result []aptPackage
	fields := make(map[string]string)
	lastKey := ""
	flush := func() {
		if fields["Package"] != "" && fields["Filename"] != "" {
			result = append(result, aptPackage{
				Name: fields["Package"], Version: fields["Version"],
				Filename: fields["Filename"], Depends: fields["Depends"],
				PreDepends: fields["Pre-Depends"], Provides: fields["Provides"],
			})
		}
		fields = make(map[string]string)
		lastKey = ""
	}
	var scanned int64
	for scanner.Scan() {
		line := scanner.Text()
		scanned += int64(len(line) + 1)
		if scanned > maxPackageIndexBytes {
			return nil, errors.New("expanded APT Packages index exceeds size limit")
		}
		if line == "" {
			flush()
			continue
		}
		if (line[0] == ' ' || line[0] == '\t') && lastKey != "" {
			fields[lastKey] += " " + strings.TrimSpace(line)
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		lastKey = key
		fields[key] = strings.TrimSpace(value)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	flush()
	return result, nil
}

func parseAPTDependencyGroups(value string) [][]string {
	var groups [][]string
	for _, group := range strings.Split(value, ",") {
		var alternatives []string
		for _, alternative := range strings.Split(group, "|") {
			name := aptDependencyName(alternative)
			if name != "" {
				alternatives = append(alternatives, name)
			}
		}
		if len(alternatives) > 0 {
			groups = append(groups, alternatives)
		}
	}
	return groups
}

func parseAPTDependencies(value string) []string {
	groups := parseAPTDependencyGroups(value)
	var result []string
	for _, group := range groups {
		result = append(result, group...)
	}
	return result
}

func aptDependencyName(value string) string {
	value = strings.TrimSpace(value)
	var b strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '+' || r == '.' || r == '-' {
			b.WriteRune(r)
			continue
		}
		break
	}
	return strings.ToLower(b.String())
}

func joinURLPath(prefix string, segments ...string) string {
	all := make([]string, 0, len(segments)+1)
	all = append(all, strings.TrimSuffix(prefix, "/"))
	all = append(all, segments...)
	return strings.Join(all, "/")
}
