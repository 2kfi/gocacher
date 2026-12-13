package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gocache.yaml")
	raw := `
listen: ":8080"
oci:
  config_file: ../OCI/regproxy.yaml
pacman:
  cache_dir: /tmp/pacman-cache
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
      mirrors:
        - https://mirror-one.example
        - https://mirror-two.example/archlinux
      paths:
        core: core/os/x86_64
        extra: extra/os/x86_64
        multilib: multilib/os/x86_64
    aarch64:
      mirrors:
        - https://arm.example
      paths:
        core: core/os/aarch64
        extra: extra/os/aarch64
  repositories:
    core:
      architectures: [x86_64, aarch64]
    extra:
      architectures: [x86_64, aarch64]
    multilib:
      architectures: [x86_64]
apt:
  backend: http://apt-cacher-ng:3142
pypi:
  backend: http://devpi:3141
  outside_url: https://packages.example.test
devpi:
  backend: http://devpi:3141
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
	if got := cfg.Pacman.Architectures["aarch64"].Paths["core"]; got != "core/os/aarch64" {
		t.Fatalf("aarch64 core path = %q", got)
	}
	if got := cfg.Pacman.Architectures["x86_64"].Mirrors[1]; got != "https://mirror-two.example/archlinux" {
		t.Fatalf("second x86_64 mirror = %q", got)
	}
	if cfg.Pacman.CacheDir != "/tmp/pacman-cache" || cfg.Pacman.MaxCacheSize != 1048576 {
		t.Fatalf("unexpected Pacman cache settings: %#v", cfg.Pacman)
	}
	if cfg.APT.Prefix != "/apt/" || !cfg.APT.StripPrefix {
		t.Fatalf("unexpected APT route defaults: %#v", cfg.APT)
	}
	if cfg.PyPI.Prefix != "/root/pypi/" || cfg.PyPI.OutsideURL != "https://packages.example.test" {
		t.Fatalf("unexpected PyPI route: %#v", cfg.PyPI)
	}
	if cfg.DevPI.Prefix != "/devpi/" || !cfg.DevPI.StripPrefix ||
		cfg.DevPI.OutsideURL != "https://packages.example.test/devpi" {
		t.Fatalf("unexpected devpi UI route: %#v", cfg.DevPI)
	}
}

func TestDefaultPacmanRepositoryMatrix(t *testing.T) {
	cfg := Default()
	for arch, architecture := range cfg.Pacman.Architectures {
		if len(architecture.Mirrors) != 0 {
			t.Fatalf("default Go configuration must not hardcode mirror URLs for %s", arch)
		}
	}
	if !contains(cfg.Pacman.Repositories["core"].Architectures, "x86_64") ||
		!contains(cfg.Pacman.Repositories["core"].Architectures, "aarch64") {
		t.Fatal("core must support x86_64 and aarch64")
	}
	if !contains(cfg.Pacman.Repositories["extra"].Architectures, "x86_64") ||
		!contains(cfg.Pacman.Repositories["extra"].Architectures, "aarch64") {
		t.Fatal("extra must support x86_64 and aarch64")
	}
	if contains(cfg.Pacman.Repositories["multilib"].Architectures, "aarch64") {
		t.Fatal("multilib must not support aarch64")
	}
}

func TestPackageBackendsAreOptional(t *testing.T) {
	cfg := validConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("optional package backends should be disabled by default: %v", err)
	}
}

func TestValidateRejectsUnavailableRepository(t *testing.T) {
	cfg := validConfig()
	cfg.Pacman.Repositories["multilib"] = Repository{Architectures: []string{"aarch64"}}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("expected unavailable repository error, got %v", err)
	}
}

func TestValidateRejectsInvalidPacmanMirrorAndPath(t *testing.T) {
	t.Run("untrusted scheme", func(t *testing.T) {
		cfg := validConfig()
		a := cfg.Pacman.Architectures["x86_64"]
		a.Mirrors = []string{"file:///etc"}
		cfg.Pacman.Architectures["x86_64"] = a
		if err := cfg.Validate(); err == nil {
			t.Fatal("accepted non-HTTP mirror")
		}
	})
	t.Run("path traversal", func(t *testing.T) {
		cfg := validConfig()
		a := cfg.Pacman.Architectures["x86_64"]
		a.Paths["core"] = "../core"
		cfg.Pacman.Architectures["x86_64"] = a
		if err := cfg.Validate(); err == nil {
			t.Fatal("accepted unsafe upstream repository path")
		}
	})
	t.Run("mirror credentials", func(t *testing.T) {
		cfg := validConfig()
		a := cfg.Pacman.Architectures["x86_64"]
		a.Mirrors = []string{"https://user:pass@mirror.example"}
		cfg.Pacman.Architectures["x86_64"] = a
		if err := cfg.Validate(); err == nil {
			t.Fatal("accepted mirror credentials")
		}
	})
}

func TestValidateRejectsUnsafePackagePrefix(t *testing.T) {
	for _, prefix := range []string{"/", "apt/", "/apt", "/apt//", "/apt/../"} {
		cfg := validConfig()
		cfg.APT = PackageProxy{Backend: "http://apt-cacher-ng:3142", Prefix: prefix, StripPrefix: true}
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate accepted unsafe APT prefix %q", prefix)
		}
	}
}

func TestValidateRejectsReservedAndOverlappingPrefixes(t *testing.T) {
	t.Run("reserved route", func(t *testing.T) {
		cfg := validConfig()
		cfg.APT = PackageProxy{Backend: "http://apt-cacher-ng:3142", Prefix: "/v2/cache/", StripPrefix: true}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("expected reserved route error, got %v", err)
		}
	})
	t.Run("overlap", func(t *testing.T) {
		cfg := validConfig()
		cfg.APT = PackageProxy{Backend: "http://apt-cacher-ng:3142", Prefix: "/packages/", StripPrefix: true}
		cfg.PyPI = PackageProxy{Backend: "http://devpi:3141", Prefix: "/packages/pypi/"}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "overlap") {
			t.Fatalf("expected overlapping prefix error, got %v", err)
		}
	})
}

func TestValidateRejectsInvalidPackageBackendAndOutsideURL(t *testing.T) {
	t.Run("backend credentials", func(t *testing.T) {
		cfg := validConfig()
		cfg.APT = PackageProxy{Backend: "http://user:pass@apt-cacher-ng:3142", Prefix: "/apt/", StripPrefix: true}
		if err := cfg.Validate(); err == nil {
			t.Fatal("Validate accepted credentials embedded in backend URL")
		}
	})
	t.Run("outside URL path", func(t *testing.T) {
		cfg := validConfig()
		cfg.PyPI = PackageProxy{Backend: "http://devpi:3141", Prefix: "/root/pypi/", OutsideURL: "https://packages.example.test/subpath"}
		if err := cfg.Validate(); err == nil {
			t.Fatal("Validate accepted an outside_url with a path")
		}
	})
}

func validConfig() Config {
	cfg := Default()
	cfg.OCI.ConfigFile = "oci.yaml"
	x86 := cfg.Pacman.Architectures["x86_64"]
	x86.Mirrors = []string{"https://geo.mirror.pkgbuild.com", "https://mirrors.kernel.org/archlinux"}
	cfg.Pacman.Architectures["x86_64"] = x86
	arm := cfg.Pacman.Architectures["aarch64"]
	arm.Mirrors = []string{"https://mirror.archlinuxarm.org"}
	cfg.Pacman.Architectures["aarch64"] = arm
	return cfg
}

func TestValidateAcceptsDevPIWebPrefix(t *testing.T) {
	cfg := validConfig()
	cfg.DevPI = PackageProxy{Backend: "http://devpi:3141", Prefix: "/devpi/", StripPrefix: true, OutsideURL: "https://packages.example.test/devpi"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid devpi-web prefix rejected: %v", err)
	}
}

func TestValidateRejectsDevPIOutsideURLPrefixMismatch(t *testing.T) {
	cfg := validConfig()
	cfg.DevPI = PackageProxy{Backend: "http://devpi:3141", Prefix: "/devpi/", StripPrefix: true, OutsideURL: "https://packages.example.test/other"}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "path must match") {
		t.Fatalf("expected devpi outside_url path mismatch error, got %v", err)
	}
}

func TestValidateRejectsPrefixesThatNeedEscaping(t *testing.T) {
	for _, prefix := range []string{"/café/", "/apt cache/"} {
		cfg := validConfig()
		cfg.APT = PackageProxy{Backend: "http://apt-cacher-ng:3142", Prefix: prefix, StripPrefix: true}
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate accepted prefix %q", prefix)
		}
	}
}

func contains(values []string, value string) bool {
	for _, item := range values {
		if item == value {
			return true
		}
	}
	return false
}
