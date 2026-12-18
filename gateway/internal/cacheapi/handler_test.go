package cacheapi

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestParseOCIReference(t *testing.T) {
	for _, test := range []struct {
		input, defaultUpstream, repo, ref string
	}{
		{"nginx", "docker.io", "library/nginx", "latest"},
		{"ghcr.io/example/app:v2", "docker.io", "ghcr.io/example/app", "v2"},
		{"docker.io/library/alpine@sha256:abc", "docker.io", "docker.io/library/alpine", "sha256:abc"},
	} {
		repo, ref, err := parseOCIReference(test.input, test.defaultUpstream)
		if err != nil || repo != test.repo || ref != test.ref {
			t.Fatalf("parseOCIReference(%q) = (%q, %q, %v), want (%q, %q)", test.input, repo, ref, err, test.repo, test.ref)
		}
	}
}

func TestParseAPTDependencies(t *testing.T) {
	groups := parseAPTDependencyGroups("libc6 (>= 2.35), foo | bar:any, zlib1g")
	if len(groups) != 3 || groups[0][0] != "libc6" || groups[1][0] != "foo" || groups[1][1] != "bar" {
		t.Fatalf("unexpected dependency groups: %#v", groups)
	}
}

func TestParsePacmanDatabase(t *testing.T) {
	var compressed bytes.Buffer
	zw, err := zstd.NewWriter(&compressed)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(zw)
	descriptor := "%NAME%\nfoo\n\n%VERSION%\n1.0-1\n\n%FILENAME%\nfoo-1.0-1-x86_64.pkg.tar.zst\n\n%DEPENDS%\nbar>=1\n"
	if err := tw.WriteHeader(&tar.Header{Name: "foo-1.0-1/desc", Mode: 0600, Size: int64(len(descriptor))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(descriptor)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	packages, _, err := parsePacmanDatabase(compressed.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if packages["foo"].Version != "1.0-1" || len(packages["foo"].Depends) != 1 || packages["foo"].Depends[0] != "bar" {
		t.Fatalf("unexpected Pacman package: %#v", packages["foo"])
	}
}

func TestParsePacmanDatabaseAcceptsGzipAndPlainTar(t *testing.T) {
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	descriptor := "%NAME%\nfoo\n\n%VERSION%\n1.0-1\n\n%FILENAME%\nfoo-1.0-1-x86_64.pkg.tar.zst\n"
	if err := tw.WriteHeader(&tar.Header{Name: "foo-1.0-1/desc", Mode: 0600, Size: int64(len(descriptor))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(descriptor)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"plain": raw.Bytes()} {
		t.Run(name, func(t *testing.T) {
			packages, _, err := parsePacmanDatabase(data)
			if err != nil {
				t.Fatal(err)
			}
			if packages["foo"].Version != "1.0-1" {
				t.Fatalf("unexpected package: %#v", packages["foo"])
			}
		})
	}
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := gz.Write(raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	packages, _, err := parsePacmanDatabase(compressed.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if packages["foo"].Version != "1.0-1" {
		t.Fatalf("unexpected gzip package: %#v", packages["foo"])
	}
}

func TestLocalPipRouteWithTrailingPrefixSlash(t *testing.T) {
	route, err := localPipRoute("http://localhost:8080/root/pypi/files/token#sha256=abc", "/root/pypi/")
	if err != nil {
		t.Fatal(err)
	}
	if route != "/root/pypi/files/token" {
		t.Fatalf("got route %q", route)
	}
}

func TestSelectPipArtifactUsesCurrentProjectVersion(t *testing.T) {
	files := []pipFile{
		{Filename: "demo-1.0-py3-none-any.whl", URL: "/old"},
		{Filename: "demo-2.0-cp312-cp312-manylinux_x86_64.whl", URL: "/platform"},
		{Filename: "demo-2.0-py3-none-any.whl", URL: "/universal"},
	}
	selected := selectPipArtifact(files, "demo", "2.0", "manylinux_x86_64")
	if selected == nil || selected.URL != "/universal" {
		t.Fatalf("selected %#v; want current universal wheel", selected)
	}
}
