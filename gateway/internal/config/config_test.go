package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadFileAndLegacyDevPIRoute(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gocache.yaml")
	raw := `
listen: ":8080"
oci:
  config_file: ../OCI/regproxy.yaml
pacman:
  cache_dir: /cache/pacman
  max_cache_size: 1048576
  metadata_ttl: 5m
  package_ttl: 720h
  gc_interval: 30m
  request_timeout: 1h
  dial_timeout: 10s
  response_header_timeout: 30s
  retries: 2
  architectures:
    x86_64:
      mirrors: [https://mirror.example/archlinux]
      paths:
        core: core/os/x86_64
        multilib: multilib/os/x86_64
    aarch64:
      mirrors: [https://arm.example]
      paths:
        core: core/os/aarch64
  repositories:
    core:
      architectures: [x86_64, aarch64]
    multilib:
      architectures: [x86_64]
apt:
  enabled: true
  prefix: /apt/
  cache_dir: /var/cache/gocache/apt
  max_cache_size: 53687091200
  metadata_ttl: 5m
  index_ttl: 30m
  package_ttl: 8760h
  metadata_stale_if_error: 30m
  package_stale_if_error: 720h
  upstream_timeout: 30m
  dial_timeout: 10s
  max_retries: 2
  gc_interval: 15m
  mirrors:
    deb.debian.org:
      - https://deb.debian.org
      - https://ftp.debian.org
pypi:
  prefix: /root/pypi/
  outside_url: https://packages.example.test
  cache_dir: /cache/pypi
  index_ttl: 10m
devpi:
  prefix: /devpi/
  strip_prefix: true
  outside_url: https://packages.example.test/devpi
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":8080" {
		t.Fatalf("listen = %q", cfg.Listen)
	}
	if cfg.Pacman.Architectures["aarch64"].Paths["core"] != "core/os/aarch64" {
		t.Fatalf("wrong aarch64 path: %#v", cfg.Pacman.Architectures["aarch64"])
	}
	if !cfg.APT.Enabled || cfg.APT.Prefix != "/apt/" || cfg.APT.CacheDir != "/var/cache/gocache/apt" {
		t.Fatalf("unexpected native APT configuration: %#v", cfg.APT)
	}
	if cfg.APT.MaxCacheSize != 53687091200 || time.Duration(cfg.APT.MetadataTTL) != 5*time.Minute {
		t.Fatalf("APT size or metadata TTL not loaded: %#v", cfg.APT)
	}
	if origins := cfg.APT.Mirrors["deb.debian.org"]; len(origins) != 2 || origins[0] != "https://deb.debian.org" {
		t.Fatalf("APT mirror failover list = %#v", origins)
	}
	if cfg.PyPI.Prefix != "/root/pypi/" || cfg.PyPI.SearchPrefix != "/devpi/" {
		t.Fatalf("unexpected native PyPI routes: %#v", cfg.PyPI)
	}
	if cfg.PyPI.OutsideURL != "https://packages.example.test" {
		t.Fatalf("PyPI outside_url = %q", cfg.PyPI.OutsideURL)
	}
	if cfg.DevPI.Prefix != "/devpi/" || cfg.DevPI.OutsideURL != "https://packages.example.test/devpi" {
		t.Fatalf("legacy devpi URL configuration was not preserved: %#v", cfg.DevPI)
	}
	if cfg.PyPI.UpstreamIndexURL != "https://pypi.org/simple/" {
		t.Fatalf("unexpected default upstream: %q", cfg.PyPI.UpstreamIndexURL)
	}
}

func TestLoadFileWithSingleConfiguredArchitecture(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gocache.yaml")
	raw := `
listen: ":8080"
oci:
  config_file: oci.yaml
pacman:
  cache_dir: /cache/pacman
  max_cache_size: 1048576
  architectures:
    x86_64:
      mirrors: [https://mirror.example]
      paths:
        core: core/os/x86_64
        extra: extra/os/x86_64
        multilib: multilib/os/x86_64
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Pacman.Architectures) != 1 {
		t.Fatalf("unexpected default architectures survived YAML load: %#v", cfg.Pacman.Architectures)
	}
	for _, repository := range cfg.Pacman.Repositories {
		for _, arch := range repository.Architectures {
			if arch != "x86_64" {
				t.Fatalf("unconfigured architecture %q remains in repository matrix", arch)
			}
		}
	}
}

func TestPackageBackendsAreOptional(t *testing.T) {
	cfg := validConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("optional APT backend should be disabled by default: %v", err)
	}
}

func TestValidateRejectsUnavailableRepository(t *testing.T) {
	cfg := Default()
	cfg.OCI.ConfigFile = "oci.yaml"
	cfg.Pacman.Architectures = map[string]Architecture{
		"aarch64": {Mirrors: []string{"https://arm.example"}, Paths: map[string]string{"core": "core/os/aarch64"}},
	}
	cfg.Pacman.Repositories = map[string]Repository{"multilib": {Architectures: []string{"aarch64"}}}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("expected unavailable repository error, got %v", err)
	}
}

func TestValidateRejectsUnsafePrefixes(t *testing.T) {
	for _, prefix := range []string{"/", "apt/", "/apt", "/apt//", "/apt/../"} {
		cfg := validConfig()
		cfg.APT = validAPT()
		cfg.APT.Prefix = prefix
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate accepted unsafe APT prefix %q", prefix)
		}
	}
	for _, prefix := range []string{"/", "root/pypi/", "/root//pypi/", "/root/pypi/../"} {
		cfg := validConfig()
		cfg.PyPI.Prefix = prefix
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate accepted unsafe PyPI prefix %q", prefix)
		}
	}
}

func TestValidateRejectsReservedAndOverlappingPrefixes(t *testing.T) {
	t.Run("reserved", func(t *testing.T) {
		cfg := validConfig()
		cfg.APT = validAPT()
		cfg.APT.Prefix = "/v2/cache/"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("expected reserved route error, got %v", err)
		}
	})
	t.Run("overlap", func(t *testing.T) {
		cfg := validConfig()
		cfg.APT = validAPT()
		cfg.APT.Prefix = "/root/pypi/extra/"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "overlap") {
			t.Fatalf("expected overlapping prefix error, got %v", err)
		}
	})
	t.Run("search", func(t *testing.T) {
		cfg := validConfig()
		cfg.PyPI.SearchPrefix = "/root/pypi/search/"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "overlap") {
			t.Fatalf("expected search prefix overlap error, got %v", err)
		}
	})
}

func TestValidateRejectsInvalidURLsAndDurations(t *testing.T) {
	t.Run("outside url path", func(t *testing.T) {
		cfg := validConfig()
		cfg.PyPI.OutsideURL = "https://packages.example.test/subpath"
		if err := cfg.Validate(); err == nil {
			t.Fatal("accepted PyPI outside_url with a path")
		}
	})
	t.Run("artifact path", func(t *testing.T) {
		cfg := validConfig()
		cfg.PyPI.ArtifactOrigin = "https://files.pythonhosted.org/packages"
		if err := cfg.Validate(); err == nil {
			t.Fatal("accepted artifact origin with a path")
		}
	})
	t.Run("credentials", func(t *testing.T) {
		cfg := validConfig()
		cfg.PyPI.MetadataURL = "https://user:pass@pypi.org/pypi/"
		if err := cfg.Validate(); err == nil {
			t.Fatal("accepted credentials in metadata URL")
		}
	})
	t.Run("duration", func(t *testing.T) {
		cfg := validConfig()
		cfg.PyPI.IndexTTL = "sometimes"
		if err := cfg.Validate(); err == nil {
			t.Fatal("accepted invalid duration")
		}
	})
}

func TestValidateRejectsLegacySearchURLPrefixMismatch(t *testing.T) {
	cfg := validConfig()
	cfg.DevPI.OutsideURL = "https://packages.example.test/other"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "path must match") {
		t.Fatalf("expected search outside URL mismatch, got %v", err)
	}
}

func TestValidateRejectsPrefixesThatNeedEscaping(t *testing.T) {
	for _, prefix := range []string{"/café/", "/apt cache/"} {
		cfg := validConfig()
		cfg.APT = validAPT()
		cfg.APT.Prefix = prefix
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate accepted prefix %q", prefix)
		}
	}
}

func validAPT() APT {
	apt := Default().APT
	apt.Enabled = true
	apt.Mirrors = map[string]MirrorList{
		"deb.debian.org": {"https://deb.debian.org"},
	}
	return apt
}

func TestValidateRejectsLegacyAPTBackend(t *testing.T) {
	cfg := validConfig()
	cfg.APT.Backend = "http://apt-cacher-ng:3142"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "apt.backend has been removed") {
		t.Fatalf("expected legacy APT migration error, got %v", err)
	}
}

func TestValidateRejectsPrivateAPTUpstreams(t *testing.T) {
	for _, upstream := range []string{"http://127.0.0.1:3142", "http://apt.internal", "http://localhost"} {
		cfg := validConfig()
		cfg.APT = validAPT()
		cfg.APT.Mirrors["deb.debian.org"] = MirrorList{upstream}
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate accepted private APT upstream %q", upstream)
		}
	}
}

func TestValidateRejectsCredentialsInAPTUpstream(t *testing.T) {
	cfg := validConfig()
	cfg.APT = validAPT()
	cfg.APT.Mirrors["deb.debian.org"] = MirrorList{"https://user:secret@deb.debian.org"}
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate accepted credentials in APT upstream")
	}
}

func validConfig() Config {
	cfg := Default()
	cfg.OCI.ConfigFile = "oci.yaml"
	cfg.Pacman.CacheDir = "/tmp/gocache-pacman-test"
	cfg.Pacman.MaxCacheSize = 1 << 20
	cfg.Pacman.Architectures = map[string]Architecture{
		"x86_64": {
			Mirrors: []string{"https://mirror.example"},
			Paths: map[string]string{
				"core":     "core/os/x86_64",
				"multilib": "multilib/os/x86_64",
			},
		},
	}
	cfg.Pacman.Repositories = map[string]Repository{
		"core":     {Architectures: []string{"x86_64"}},
		"multilib": {Architectures: []string{"x86_64"}},
	}
	return cfg
}

func TestValidateGameCDN(t *testing.T) {
	base := validConfig()
	base.GameCDN = GameCDN{
		Enabled: true, Prefix: "/gamecdn/", CacheDir: "/var/cache/gocache/gamecdn",
		MaxCacheSize: 1024, TTL: CacheDuration(time.Hour), StaleIfError: CacheDuration(time.Minute),
		UpstreamTimeout: CacheDuration(time.Second), DialTimeout: CacheDuration(time.Second),
		GCInterval: CacheDuration(time.Minute), QueryMode: "include",
		Domains: []GameCDNDomain{{Host: "cdn.example.test", Upstreams: []string{"https://origin.example.test"}}},
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("valid gamecdn config rejected: %v", err)
	}

	t.Run("reserved prefix", func(t *testing.T) {
		cfg := base
		cfg.GameCDN.Prefix = "/v2/"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("expected reserved route error, got %v", err)
		}
	})
	t.Run("overlap apt", func(t *testing.T) {
		cfg := base
		cfg.APT = validAPT()
		cfg.GameCDN.Prefix = cfg.APT.Prefix
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "overlap") {
			t.Fatalf("expected overlap error, got %v", err)
		}
	})
	t.Run("bad host", func(t *testing.T) {
		cfg := base
		cfg.GameCDN.Domains = []GameCDNDomain{{Host: "http://bad"}}
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected invalid host error")
		}
	})
	t.Run("private upstream rejected by default", func(t *testing.T) {
		cfg := base
		cfg.GameCDN.Domains = []GameCDNDomain{{Host: "cdn.example.test", Upstreams: []string{"http://127.0.0.1:8080"}}}
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected private upstream error")
		}
	})
	t.Run("private upstream allowed when opted in", func(t *testing.T) {
		cfg := base
		cfg.GameCDN.AllowPrivateUpstreams = true
		cfg.GameCDN.Domains = []GameCDNDomain{{Host: "cdn.example.test", Upstreams: []string{"http://127.0.0.1:8080"}}}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("invalid query mode", func(t *testing.T) {
		cfg := base
		cfg.GameCDN.QueryMode = "maybe"
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected query_mode error")
		}
	})
	t.Run("disabled requires no domains", func(t *testing.T) {
		cfg := validConfig()
		cfg.GameCDN.Enabled = false
		cfg.GameCDN.Domains = nil
		if err := cfg.Validate(); err != nil {
			t.Fatalf("disabled gamecdn should not validate domains: %v", err)
		}
	})
}
