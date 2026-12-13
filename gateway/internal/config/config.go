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

// Config is the unified gateway configuration.
type Config struct {
	Listen string       `yaml:"listen"`
	OCI    OCI          `yaml:"oci"`
	Pacman Pacman       `yaml:"pacman"`
	APT    PackageProxy `yaml:"apt"`
	PyPI   PackageProxy `yaml:"pypi"`
	DevPI  PackageProxy `yaml:"devpi"`
}

// OCI points at the existing regproxy configuration.
type OCI struct {
	ConfigFile string `yaml:"config_file"`
}

// Pacman configures the native Arch Linux repository pull-through cache.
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

// Architecture contains ordered mirror roots and the path of each repository
// below those roots. Mirror URL paths are supported, e.g. /archlinux.
type Architecture struct {
	Mirrors []string          `yaml:"mirrors"`
	Paths   map[string]string `yaml:"paths"`
}

// Repository lists the architectures for which a repository is valid.
type Repository struct {
	Architectures []string `yaml:"architectures"`
}

// PackageProxy configures an external package-cache backend. Prefix is the
// public path mounted by gocache. StripPrefix removes it before forwarding;
// apt-cacher-ng uses this for mirror-style URLs, while devpi keeps its native
// /root/pypi/... path. OutsideURL is sent as X-outside-url when configured.
type PackageProxy struct {
	Backend     string `yaml:"backend"`
	Prefix      string `yaml:"prefix"`
	StripPrefix bool   `yaml:"strip_prefix"`
	OutsideURL  string `yaml:"outside_url"`
}

// Default returns configuration defaults. Optional APT, PyPI and DevPI routes
// remain disabled until their backend URLs are explicitly configured.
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
					Mirrors: []string{
						"https://geo.mirror.pkgbuild.com",
						"https://mirrors.kernel.org/archlinux",
					},
					Paths: map[string]string{
						"core": "core/os/x86_64", "extra": "extra/os/x86_64",
						"multilib": "multilib/os/x86_64",
					},
				},
				"aarch64": {
					Mirrors: []string{"https://mirror.archlinuxarm.org"},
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
		APT: PackageProxy{
			Prefix:      "/apt/",
			StripPrefix: true,
		},
		PyPI: PackageProxy{
			Prefix: "/root/pypi/",
		},
		DevPI: PackageProxy{
			Prefix:      "/devpi/",
			StripPrefix: true,
		},
	}
}

// LoadFile reads and validates a YAML configuration file.
func LoadFile(path string) (Config, error) {
	cfg := Default()
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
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
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// Validate checks every enabled route and all configured Pacman mirror origins.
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
	if err := validatePackageProxy("apt", c.APT, false); err != nil {
		return err
	}
	if err := validatePackageProxy("pypi", c.PyPI, false); err != nil {
		return err
	}
	if err := validatePackageProxy("devpi", c.DevPI, true); err != nil {
		return err
	}
	packageRoutes := []struct {
		name  string
		proxy PackageProxy
	}{
		{name: "apt", proxy: c.APT},
		{name: "pypi", proxy: c.PyPI},
		{name: "devpi", proxy: c.DevPI},
	}
	for i := range packageRoutes {
		for j := i + 1; j < len(packageRoutes); j++ {
			if packageRoutes[i].proxy.Backend != "" && packageRoutes[j].proxy.Backend != "" &&
				prefixesOverlap(packageRoutes[i].proxy.Prefix, packageRoutes[j].proxy.Prefix) {
				return fmt.Errorf("%s.prefix and %s.prefix must not overlap", packageRoutes[i].name, packageRoutes[j].name)
			}
		}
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

func validatePackageProxy(name string, p PackageProxy, allowOutsideURLPath bool) error {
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
	if allowOutsideURLPath && p.OutsideURL == "" {
		return fmt.Errorf("%s.outside_url is required so devpi-web can generate links below its public prefix", name)
	}
	if p.OutsideURL != "" {
		outside, err := url.Parse(p.OutsideURL)
		if err != nil || (outside.Scheme != "http" && outside.Scheme != "https") ||
			outside.Host == "" || outside.User != nil || outside.RawQuery != "" || outside.Fragment != "" {
			return fmt.Errorf("%s.outside_url must be an absolute HTTP(S) URL without credentials, query, or fragment: %q", name, p.OutsideURL)
		}
		if allowOutsideURLPath {
			if outside.Path != strings.TrimSuffix(p.Prefix, "/") {
				return fmt.Errorf("%s.outside_url path must match the public prefix without its trailing slash (%q)", name, strings.TrimSuffix(p.Prefix, "/"))
			}
		} else if outside.Path != "" && outside.Path != "/" {
			return fmt.Errorf("%s.outside_url must be an absolute HTTP(S) origin: %q", name, p.OutsideURL)
		}
	}
	return nil
}

func validatePublicPrefix(prefix string) error {
	if prefix == "" || prefix == "/" ||
		!strings.HasPrefix(prefix, "/") || !strings.HasSuffix(prefix, "/") ||
		strings.Contains(prefix, "//") || strings.ContainsAny(prefix, "\\?#%\x00") {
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

func validateRelativePath(value string) error {
	if value == "" || strings.HasPrefix(value, "/") ||
		strings.ContainsAny(value, "\\?#%\x00") {
		return errors.New("path must be a clean relative path")
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("invalid path segment %q", segment)
		}
		for _, r := range segment {
			if r < 0x20 || r == 0x7f {
				return errors.New("path contains a control character")
			}
		}
	}
	return nil
}
