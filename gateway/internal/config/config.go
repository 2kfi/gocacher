// Package config loads configuration for the unified gateway.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen string       `yaml:"listen"`
	OCI    OCI          `yaml:"oci"`
	Pacman Pacman       `yaml:"pacman"`
	APT    PackageProxy `yaml:"apt"`
	PyPI   PyPI         `yaml:"pypi"`
	// DevPI is retained only to read legacy /devpi/ public URL configuration.
	// It no longer starts or proxies to a devpi process.
	DevPI PackageProxy `yaml:"devpi"`
}

type OCI struct {
	ConfigFile string `yaml:"config_file"`
}

type Pacman struct {
	CacheDir              string                  `yaml:"cache_dir"`
	MaxCacheSize          int64                   `yaml:"max_cache_size"`
	MetadataTTL           string                  `yaml:"metadata_ttl"`
	PackageTTL            string                  `yaml:"package_ttl"`
	GCInterval            string                  `yaml:"gc_interval"`
	RequestTimeout        string                  `yaml:"request_timeout"`
	DialTimeout           string                  `yaml:"dial_timeout"`
	ResponseHeaderTimeout string                  `yaml:"response_header_timeout"`
	Retries               int                     `yaml:"retries"`
	Architectures         map[string]Architecture `yaml:"architectures"`
	Repositories          map[string]Repository   `yaml:"repositories"`
}

type Architecture struct {
	Mirrors []string          `yaml:"mirrors"`
	Paths   map[string]string `yaml:"paths"`
}

type Repository struct {
	Architectures []string `yaml:"architectures"`
}

// PackageProxy remains for APT's existing apt-cacher-ng integration and for
// reading the legacy devpi route's public prefix during configuration migration.
type PackageProxy struct {
	Backend     string `yaml:"backend"`
	Prefix      string `yaml:"prefix"`
	StripPrefix bool   `yaml:"strip_prefix"`
	OutsideURL  string `yaml:"outside_url"`
}

// PyPI configures the in-process PyPI Simple API mirror and local search index.
type PyPI struct {
	// Backend is accepted for old YAML files but intentionally unused.
	Backend               string `yaml:"backend"`
	Prefix                string `yaml:"prefix"`
	SearchPrefix          string `yaml:"search_prefix"`
	OutsideURL            string `yaml:"outside_url"`
	UpstreamIndexURL      string `yaml:"upstream_index_url"`
	MetadataURL           string `yaml:"metadata_url"`
	ArtifactOrigin        string `yaml:"artifact_origin"`
	CacheDir              string `yaml:"cache_dir"`
	SearchIndexFile       string `yaml:"search_index_file"`
	MaxCacheSize          int64  `yaml:"max_cache_size"`
	MaxArtifactSize       int64  `yaml:"max_artifact_size"`
	IndexTTL              string `yaml:"index_ttl"`
	ProjectTTL            string `yaml:"project_ttl"`
	ArtifactTTL           string `yaml:"artifact_ttl"`
	UpstreamTimeout       string `yaml:"upstream_timeout"`
	SearchRefreshInterval string `yaml:"search_refresh_interval"`
	MetadataPerRefresh    int    `yaml:"metadata_per_refresh"`
	Retries               int    `yaml:"retries"`
}

func Default() Config {
	return Config{
		Listen: ":8080",
		Pacman: Pacman{
			CacheDir:              "/var/cache/gocache/pacman",
			MaxCacheSize:          100 << 30,
			MetadataTTL:           "5m",
			PackageTTL:            "720h",
			GCInterval:            "30m",
			RequestTimeout:        "1h",
			DialTimeout:           "10s",
			ResponseHeaderTimeout: "30s",
			Retries:               2,
			Architectures: map[string]Architecture{
				"x86_64": {
					Mirrors: nil,
					Paths: map[string]string{
						"core": "core/os/x86_64", "extra": "extra/os/x86_64",
						"multilib": "multilib/os/x86_64",
					},
				},
				"aarch64": {
					Mirrors: nil,
					Paths: map[string]string{
						"core": "core/os/aarch64", "extra": "extra/os/aarch64",
					},
				},
			},
			Repositories: map[string]Repository{
				"core":     {Architectures: []string{"x86_64", "aarch64"}},
				"extra":    {Architectures: []string{"x86_64", "aarch64"}},
				"multilib": {Architectures: []string{"x86_64"}},
			},
		},
		APT:    PackageProxy{Prefix: "/apt/", StripPrefix: true},
		PyPI:   PyPI{
			Prefix: "/root/pypi/", SearchPrefix: "/devpi/",
			UpstreamIndexURL: "https://pypi.org/simple/",
			MetadataURL:      "https://pypi.org/pypi/",
			ArtifactOrigin:   "https://files.pythonhosted.org",
			CacheDir:         "./data/pypi-cache", MaxCacheSize: 20 << 30,
			MaxArtifactSize: 8 << 30, IndexTTL: "5m", ProjectTTL: "15m",
			ArtifactTTL: "8760h", UpstreamTimeout: "30m",
			SearchRefreshInterval: "6h", MetadataPerRefresh: 500, Retries: 2,
		},
		DevPI:  PackageProxy{Prefix: "/devpi/", StripPrefix: true},
	}
}

func LoadFile(path string) (Config, error) {
	cfg := Default()
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	// yaml.v3 merges maps into Default(). Replace user-supplied Pacman maps
	// so omitted architectures do not survive with empty mirror lists.
	var explicit struct {
		Pacman struct {
			Architectures map[string]Architecture `yaml:"architectures"`
			Repositories  map[string]Repository   `yaml:"repositories"`
		} `yaml:"pacman"`
	}
	if err := yaml.Unmarshal(raw, &explicit); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}
	if explicit.Pacman.Architectures != nil {
		cfg.Pacman.Architectures = explicit.Pacman.Architectures
		if explicit.Pacman.Repositories != nil {
			cfg.Pacman.Repositories = explicit.Pacman.Repositories
		} else {
			for name, repository := range cfg.Pacman.Repositories {
				filtered := make([]string, 0, len(repository.Architectures))
				for _, arch := range repository.Architectures {
					if _, ok := cfg.Pacman.Architectures[arch]; ok {
						filtered = append(filtered, arch)
					}
				}
				if len(filtered) == 0 {
					delete(cfg.Pacman.Repositories, name)
				} else {
					repository.Architectures = filtered
					cfg.Pacman.Repositories[name] = repository
				}
			}
		}
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}
	if value := os.Getenv("GOCACHE_PYPI_OUTSIDE_URL"); value != "" {
		cfg.PyPI.OutsideURL = value
	}
	if value := os.Getenv("GOCACHE_DEVPI_OUTSIDE_URL"); value != "" {
		cfg.DevPI.OutsideURL = value
	}
	defaults := Default()
	if cfg.PyPI.SearchPrefix == defaults.PyPI.SearchPrefix && cfg.DevPI.Prefix != "" && cfg.DevPI.Prefix != defaults.DevPI.Prefix {
		cfg.PyPI.SearchPrefix = cfg.DevPI.Prefix
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (c *Config) Validate() error {
	if c.Listen == "" {
		return errors.New("listen is required")
	}
	if c.OCI.ConfigFile == "" {
		return errors.New("oci.config_file is required")
	}
	if err := validatePacman(c.Pacman); err != nil {
		return err
	}
	if err := validatePackageProxy("apt", c.APT); err != nil {
		return err
	}
	if err := validateNativePyPI(c.PyPI); err != nil {
		return err
	}
	if err := validateLegacySearch(c.DevPI); err != nil {
		return err
	}
	if prefixesOverlap(c.APT.Prefix, c.PyPI.Prefix) && c.APT.Backend != "" {
		return errors.New("apt.prefix and pypi.prefix must not overlap")
	}
	if prefixesOverlap(c.PyPI.Prefix, c.PyPI.SearchPrefix) {
		return errors.New("pypi.prefix and pypi.search_prefix must not overlap")
	}
	if prefixesOverlap(c.PyPI.Prefix, c.DevPI.Prefix) {
		return errors.New("pypi.prefix and legacy devpi prefix must not overlap")
	}
	return nil
}

func validatePacman(p Pacman) error {
	if strings.TrimSpace(p.CacheDir) == "" {
		return errors.New("pacman.cache_dir is required")
	}
	if p.MaxCacheSize <= 0 {
		return errors.New("pacman.max_cache_size must be greater than zero")
	}
	if p.Retries < 0 || p.Retries > 10 {
		return errors.New("pacman.retries must be between 0 and 10")
	}
	for name, value := range map[string]string{
		"metadata_ttl": p.MetadataTTL, "package_ttl": p.PackageTTL,
		"gc_interval": p.GCInterval, "request_timeout": p.RequestTimeout,
		"dial_timeout": p.DialTimeout, "response_header_timeout": p.ResponseHeaderTimeout,
	} {
		if _, err := time.ParseDuration(value); err != nil || value == "" {
			return fmt.Errorf("pacman.%s must be a valid Go duration", name)
		}
		d, _ := time.ParseDuration(value)
		if d <= 0 {
			return fmt.Errorf("pacman.%s must be positive", name)
		}
	}
	if len(p.Architectures) == 0 {
		return errors.New("pacman.architectures must not be empty")
	}
	if len(p.Repositories) == 0 {
		return errors.New("pacman.repositories must not be empty")
	}
	for arch, architecture := range p.Architectures {
		if !validConfigName(arch) {
			return fmt.Errorf("invalid pacman architecture name %q", arch)
		}
		if len(architecture.Mirrors) == 0 {
			return fmt.Errorf("pacman architecture %q must configure at least one mirror", arch)
		}
		for _, raw := range architecture.Mirrors {
			u, err := url.Parse(raw)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
				u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				return fmt.Errorf("pacman architecture %q has invalid mirror URL %q", arch, raw)
			}
			for _, segment := range strings.Split(strings.Trim(u.Path, "/"), "/") {
				if segment == "." || segment == ".." || strings.Contains(segment, "\\") {
					return fmt.Errorf("pacman mirror URL %q has an unsafe path", raw)
				}
			}
		}
		for repo, upstreamPath := range architecture.Paths {
			if !validConfigName(repo) {
				return fmt.Errorf("invalid pacman repository name %q", repo)
			}
			if err := validateRelativePath(upstreamPath); err != nil {
				return fmt.Errorf("pacman architecture %q repository %q: %w", arch, repo, err)
			}
		}
	}
	for repo, repository := range p.Repositories {
		if !validConfigName(repo) || len(repository.Architectures) == 0 {
			return fmt.Errorf("pacman repository %q must be named and have at least one architecture", repo)
		}
		seen := make(map[string]struct{})
		for _, arch := range repository.Architectures {
			if _, ok := seen[arch]; ok {
				return fmt.Errorf("pacman repository %q repeats architecture %q", repo, arch)
			}
			seen[arch] = struct{}{}
			architecture, ok := p.Architectures[arch]
			if !ok {
				return fmt.Errorf("pacman repository %q references unknown architecture %q", repo, arch)
			}
			if architecture.Paths[repo] == "" {
				return fmt.Errorf("pacman repository %q is not available for architecture %q", repo, arch)
			}
		}
	}
	return nil
}

func validConfigName(value string) bool {
	if value == "" || value == "." || value == ".." {
		return false
	}
	for _, r := range value {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

func validatePackageProxy(name string, p PackageProxy) error {
	if p.Backend == "" {
		if p.OutsideURL != "" {
			return fmt.Errorf("%s.outside_url requires %s.backend", name, name)
		}
		return nil
	}
	u, err := url.Parse(p.Backend)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
		u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%s.backend must be an absolute HTTP(S) URL without credentials, query, or fragment: %q", name, p.Backend)
	}
	if err := validatePublicPrefix(p.Prefix); err != nil {
		return fmt.Errorf("%s.prefix: %w", name, err)
	}
	if prefixesOverlap(p.Prefix, "/v2/") || prefixesOverlap(p.Prefix, "/pacman/repos/") {
		return fmt.Errorf("%s.prefix overlaps a reserved gateway route", name)
	}
	if p.OutsideURL != "" {
		outside, err := url.Parse(p.OutsideURL)
		if err != nil || (outside.Scheme != "http" && outside.Scheme != "https") ||
			outside.Host == "" || outside.User != nil || outside.RawQuery != "" || outside.Fragment != "" {
			return fmt.Errorf("%s.outside_url must be an absolute HTTP(S) URL without credentials, query, or fragment: %q", name, p.OutsideURL)
		}
		if outside.Path != "" && outside.Path != "/" {
			return fmt.Errorf("%s.outside_url must be an absolute HTTP(S) origin: %q", name, p.OutsideURL)
		}
	}
	return nil
}

func validateNativePyPI(p PyPI) error {
	if err := validatePublicPrefix(p.Prefix); err != nil {
		return fmt.Errorf("pypi.prefix: %w", err)
	}
	if err := validatePublicPrefix(p.SearchPrefix); err != nil {
		return fmt.Errorf("pypi.search_prefix: %w", err)
	}
	for _, reserved := range []string{"/v2/", "/pacman/repos/", "/healthz/"} {
		if prefixesOverlap(p.Prefix, reserved) || prefixesOverlap(p.SearchPrefix, reserved) {
			return fmt.Errorf("pypi public or search prefix overlaps reserved gateway route %q", reserved)
		}
	}
	for name, value := range map[string]string{
		"upstream_index_url": p.UpstreamIndexURL,
		"metadata_url":       p.MetadataURL,
		"artifact_origin":    p.ArtifactOrigin,
	} {
		u, err := url.Parse(value)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
			u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("pypi.%s must be an absolute HTTP(S) URL without credentials, query or fragment", name)
		}
		if name == "artifact_origin" && u.Path != "" && u.Path != "/" {
			return errors.New("pypi.artifact_origin must be an origin without a path")
		}
	}
	if p.CacheDir == "" {
		return errors.New("pypi.cache_dir is required")
	}
	if p.SearchIndexFile != "" && p.SearchIndexFile == p.CacheDir {
		return errors.New("pypi.search_index_file must be a file path")
	}
	if p.MaxCacheSize < 0 || p.MaxArtifactSize < 0 {
		return errors.New("pypi cache and artifact size limits must not be negative")
	}
	if p.MetadataPerRefresh < 0 || p.Retries < 0 {
		return errors.New("pypi indexing and retry limits must not be negative")
	}
	for name, value := range map[string]string{
		"index_ttl": p.IndexTTL, "project_ttl": p.ProjectTTL,
		"artifact_ttl": p.ArtifactTTL, "upstream_timeout": p.UpstreamTimeout,
		"search_refresh_interval": p.SearchRefreshInterval,
	} {
		if value == "" {
			continue
		}
		duration, err := time.ParseDuration(value)
		if err != nil || duration <= 0 {
			return fmt.Errorf("pypi.%s must be a positive Go duration", name)
		}
	}
	if p.OutsideURL != "" {
		u, err := url.Parse(p.OutsideURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
			u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
			u.Path != "" && u.Path != "/" {
			return errors.New("pypi.outside_url must be an absolute HTTP(S) origin")
		}
	}
	return nil
}

func validateLegacySearch(p PackageProxy) error {
	if err := validatePublicPrefix(p.Prefix); err != nil {
		return fmt.Errorf("devpi.prefix: %w", err)
	}
	if p.OutsideURL == "" {
		return nil
	}
	u, err := url.Parse(p.OutsideURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
		u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("devpi.outside_url must be an absolute HTTP(S) URL without credentials, query, or fragment")
	}
	if u.Path != strings.TrimSuffix(p.Prefix, "/") {
		return fmt.Errorf("devpi.outside_url path must match the public prefix without its trailing slash (%q)", strings.TrimSuffix(p.Prefix, "/"))
	}
	return nil
}

func validatePublicPrefix(prefix string) error {
	if prefix == "" || prefix == "/" || !strings.HasPrefix(prefix, "/") || !strings.HasSuffix(prefix, "/") ||
		strings.Contains(prefix, "//") || strings.ContainsAny(prefix, "\\\\?#%\x00") {
		return errors.New("must be a clean absolute path ending in /")
	}
	for _, r := range prefix {
		if !isUnescapedPathChar(r) {
			return fmt.Errorf("character %q must be URL-escaped", r)
		}
	}
	for _, segment := range strings.Split(strings.Trim(prefix, "/"), "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("invalid path segment %q", segment)
		}
	}
	return nil
}

func isUnescapedPathChar(r rune) bool {
	if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
		return true
	}
	switch r {
	case 45, 46, 95, 126, 33, 36, 38, 39, 40, 41, 42, 43, 44, 59, 61, 58, 64, 47:
		return true
	default:
		return false
	}
}

func prefixesOverlap(a, b string) bool {
	return a != "" && b != "" && (strings.HasPrefix(a, b) || strings.HasPrefix(b, a))
}

func validateRelativePath(path string) error {
	if strings.HasPrefix(path, "/") {
		return errors.New("path must be relative")
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("invalid path segment %q", segment)
		}
	}
	return nil
}

// Duration parses a positive duration from a PyPI YAML setting.
func Duration(value, fallback string) (time.Duration, error) {
	if value == "" {
		value = fallback
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid duration %q", value)
	}
	return d, nil
}
