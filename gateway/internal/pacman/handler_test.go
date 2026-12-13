package pacman

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arkan/regproxy/gateway/internal/config"
)

func testConfig(cacheDir string, mirrors ...string) config.Pacman {
	if len(mirrors) == 0 {
		mirrors = []string{"http://127.0.0.1:1"}
	}
	return config.Pacman{
		CacheDir: cacheDir, MaxCacheSize: 1 << 30,
		MetadataTTL: "1h", PackageTTL: "1h", GCInterval: "1h",
		RequestTimeout: "5s", DialTimeout: "1s", ResponseHeaderTimeout: "1s",
		Retries: 0,
		Architectures: map[string]config.Architecture{
			"x86_64": {
				Mirrors: mirrors,
				Paths: map[string]string{
					"core": "core/os/x86_64", "extra": "extra/os/x86_64",
					"multilib": "multilib/os/x86_64",
				},
			},
			"aarch64": {
				Mirrors: mirrors,
				Paths: map[string]string{
					"core": "core/os/aarch64", "extra": "extra/os/aarch64",
				},
			},
		},
		Repositories: map[string]config.Repository{
			"core":     {Architectures: []string{"x86_64", "aarch64"}},
			"extra":    {Architectures: []string{"x86_64", "aarch64"}},
			"multilib": {Architectures: []string{"x86_64"}},
		},
	}
}

func newTestHandler(t *testing.T, cfg config.Pacman) *Handler {
	t.Helper()
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func perform(h http.Handler, method, requestPath string, headers http.Header) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, "http://cache"+requestPath, nil)
	if headers != nil {
		req.Header = headers.Clone()
	}
	h.ServeHTTP(rec, req)
	return rec
}

func TestRepositoryArchitectureMatrix(t *testing.T) {
	var requests atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, r.URL.Path)
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(t.TempDir(), upstream.URL))

	cases := []struct {
		path string
		want string
	}{
		{"/pacman/repos/x86_64/core/core.db", "/core/os/x86_64/core.db"},
		{"/pacman/repos/x86_64/extra/extra.db", "/extra/os/x86_64/extra.db"},
		{"/pacman/repos/x86_64/multilib/multilib.db", "/multilib/os/x86_64/multilib.db"},
		{"/pacman/repos/aarch64/core/core.db", "/core/os/aarch64/core.db"},
		{"/pacman/repos/aarch64/extra/extra.db", "/extra/os/aarch64/extra.db"},
	}
	for _, tc := range cases {
		rec := perform(h, http.MethodGet, tc.path, nil)
		if rec.Code != http.StatusOK || rec.Body.String() != tc.want {
			t.Fatalf("%s: status=%d body=%q want=%q", tc.path, rec.Code, rec.Body.String(), tc.want)
		}
	}
	rec := perform(h, http.MethodGet, "/pacman/repos/aarch64/multilib/multilib.db", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("aarch64 multilib status=%d, want 404", rec.Code)
	}
	rec = perform(h, http.MethodGet, "/pacman/repos/riscv64/core/core.db", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unsupported architecture status=%d, want 404", rec.Code)
	}
	if got := requests.Load(); got != int64(len(cases)) {
		t.Fatalf("upstream requests=%d, want %d", got, len(cases))
	}
}

func TestDatabaseSignatureAndPackageBytesAreCachedUnmodified(t *testing.T) {
	var requests atomic.Int64
	objects := map[string]string{
		"/core/os/x86_64/core.db":                          "signed-db-bytes",
		"/core/os/x86_64/core.db.sig":                      "db-signature-bytes",
		"/core/os/x86_64/pkg-1.2-1-x86_64.pkg.tar.zst":     "compressed-package-bytes",
		"/core/os/x86_64/oldpkg-1.0-1-x86_64.pkg.tar.xz":   "old-package-bytes",
		"/core/os/x86_64/pkg-1.2-1-x86_64.pkg.tar.zst.sig": "package-signature-bytes",
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("ETag", fmt.Sprintf("%q", "arch-mirror-v1"))
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		body, ok := objects[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(t.TempDir(), upstream.URL))

	for upstreamPath, expected := range objects {
		publicPath := "/pacman/repos/x86_64/core/" + strings.TrimPrefix(upstreamPath, "/core/os/x86_64/")
		for i := 0; i < 2; i++ {
			rec := perform(h, http.MethodGet, publicPath, nil)
			if rec.Code != http.StatusOK || rec.Body.String() != expected {
				t.Fatalf("%s: status=%d body=%q", publicPath, rec.Code, rec.Body.String())
			}
			if i == 1 && rec.Header().Get("X-Gocache-Cache") != "HIT" {
				t.Fatalf("%s second response cache header=%q", publicPath, rec.Header().Get("X-Gocache-Cache"))
			}
		}
	}
	if got := requests.Load(); got != int64(len(objects)) {
		t.Fatalf("upstream requests=%d, want one per artifact (%d)", got, len(objects))
	}
}

func TestConcurrentMissesAreDeduplicated(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var requests atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
		}
		<-release
		_, _ = io.WriteString(w, "same-package")
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(t.TempDir(), upstream.URL))

	const clients = 12
	var wg sync.WaitGroup
	results := make(chan int, clients)
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := perform(h, http.MethodGet, "/pacman/repos/x86_64/core/demo-1.pkg.tar.zst", nil)
			results <- rec.Code
		}()
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream fetch did not start")
	}
	time.Sleep(40 * time.Millisecond)
	close(release)
	wg.Wait()
	close(results)
	for status := range results {
		if status != http.StatusOK {
			t.Fatalf("concurrent response status=%d", status)
		}
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("duplicate upstream downloads: %d", got)
	}
}

func TestRangeAndHeadFromCache(t *testing.T) {
	var requests atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("ETag", fmt.Sprintf("%q", "v1"))
		_, _ = io.WriteString(w, "abcdefg")
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(t.TempDir(), upstream.URL))
	requestPath := "/pacman/repos/x86_64/core/demo-1.pkg.tar.zst"
	if rec := perform(h, http.MethodGet, requestPath, nil); rec.Code != http.StatusOK {
		t.Fatalf("warm cache status=%d", rec.Code)
	}

	rangeHeaders := make(http.Header)
	rangeHeaders.Set("Range", "bytes=1-3")
	rec := perform(h, http.MethodGet, requestPath, rangeHeaders)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "bcd" {
		t.Fatalf("range response status=%d body=%q", rec.Code, rec.Body.String())
	}
	head := perform(h, http.MethodHead, requestPath, nil)
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") != "7" {
		t.Fatalf("HEAD status=%d length=%q body=%q", head.Code, head.Header().Get("Content-Length"), head.Body.String())
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("cache range/HEAD unexpectedly contacted upstream %d times", got)
	}
}

func TestRangeMissPassesThroughWithoutCachingPartialBytes(t *testing.T) {
	var requests atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Range") == "bytes=2-4" {
			w.Header().Set("Content-Range", "bytes 2-4/7")
			w.Header().Set("Content-Length", "3")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "cde")
			return
		}
		_, _ = io.WriteString(w, "abcdefg")
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(t.TempDir(), upstream.URL))
	requestPath := "/pacman/repos/x86_64/core/demo.pkg.tar.zst"
	headers := make(http.Header)
	headers.Set("Range", "bytes=2-4")
	rec := perform(h, http.MethodGet, requestPath, headers)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "cde" ||
		rec.Header().Get("X-Gocache-Cache") != "BYPASS" {
		t.Fatalf("range miss response status=%d body=%q cache=%q", rec.Code, rec.Body.String(), rec.Header().Get("X-Gocache-Cache"))
	}
	full := perform(h, http.MethodGet, requestPath, nil)
	if full.Code != http.StatusOK || full.Body.String() != "abcdefg" {
		t.Fatalf("full response status=%d body=%q", full.Code, full.Body.String())
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("partial response was cached as complete; upstream requests=%d", got)
	}
}

func TestMirrorFallback(t *testing.T) {
	var firstHits, secondHits atomic.Int64
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstHits.Add(1)
		http.NotFound(w, r)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits.Add(1)
		_, _ = io.WriteString(w, "from-second-mirror")
	}))
	defer second.Close()
	h := newTestHandler(t, testConfig(t.TempDir(), first.URL, second.URL))
	rec := perform(h, http.MethodGet, "/pacman/repos/x86_64/core/core.db", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "from-second-mirror" {
		t.Fatalf("fallback response status=%d body=%q", rec.Code, rec.Body.String())
	}
	if firstHits.Load() == 0 || secondHits.Load() == 0 {
		t.Fatalf("fallback not attempted: first=%d second=%d", firstHits.Load(), secondHits.Load())
	}
}

func TestUnconfiguredRedirectIsRejected(t *testing.T) {
	var redirected atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
		_, _ = io.WriteString(w, "not-allowed")
	}))
	defer target.Close()
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/file", http.StatusFound)
	}))
	defer mirror.Close()
	cfg := testConfig(t.TempDir(), mirror.URL)
	cfg.Retries = 0
	h := newTestHandler(t, cfg)
	rec := perform(h, http.MethodGet, "/pacman/repos/x86_64/core/core.db", nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("redirect response status=%d body=%q", rec.Code, rec.Body.String())
	}
	if redirected.Load() != 0 {
		t.Fatal("client followed redirect to an unconfigured origin")
	}
}

func TestRedirectContainingURLCredentialsIsRejected(t *testing.T) {
	var server *httptest.Server
	var requests atomic.Int64
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			target := strings.Replace(server.URL, "://", "://user:secret@", 1) + r.URL.Path
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "redirect-was-followed")
	}))
	defer server.Close()

	cfg := testConfig(t.TempDir(), server.URL)
	h := newTestHandler(t, cfg)
	rec := perform(h, http.MethodGet, "/pacman/repos/x86_64/core/core.db", nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("credential redirect status=%d body=%q", rec.Code, rec.Body.String())
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("credential redirect was followed: requests=%d", got)
	}
}

func TestInterruptedDownloadIsNeverCached(t *testing.T) {
	var requests atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Length", "30")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "incomplete")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer upstream.Close()
	cfg := testConfig(t.TempDir(), upstream.URL)
	cfg.Retries = 0
	h := newTestHandler(t, cfg)
	requestPath := "/pacman/repos/x86_64/core/broken.pkg.tar.zst"
	first := perform(h, http.MethodGet, requestPath, nil)
	second := perform(h, http.MethodGet, requestPath, nil)
	if first.Code != http.StatusBadGateway || second.Code != http.StatusBadGateway {
		t.Fatalf("incomplete responses should fail: first=%d second=%d", first.Code, second.Code)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("incomplete object was cached; upstream requests=%d", got)
	}
}

func TestMetadataRevalidationUsesETag(t *testing.T) {
	var requests atomic.Int64
	etag := fmt.Sprintf("%q", "database-v1")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		_, _ = io.WriteString(w, "database")
	}))
	defer upstream.Close()
	cfg := testConfig(t.TempDir(), upstream.URL)
	cfg.MetadataTTL = "10ms"
	h := newTestHandler(t, cfg)
	requestPath := "/pacman/repos/x86_64/core/core.db"
	perform(h, http.MethodGet, requestPath, nil)
	time.Sleep(25 * time.Millisecond)
	rec := perform(h, http.MethodGet, requestPath, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "database" {
		t.Fatalf("revalidated metadata status=%d body=%q", rec.Code, rec.Body.String())
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("expected one conditional revalidation, got %d upstream requests", got)
	}
}

func TestExpiredPackageCanBeServedStaleOnMirrorFailure(t *testing.T) {
	var fail atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "immutable-package")
	}))
	defer upstream.Close()
	cfg := testConfig(t.TempDir(), upstream.URL)
	cfg.PackageTTL = "10ms"
	h := newTestHandler(t, cfg)
	requestPath := "/pacman/repos/x86_64/core/demo-1.pkg.tar.zst"
	perform(h, http.MethodGet, requestPath, nil)
	time.Sleep(25 * time.Millisecond)
	fail.Store(true)
	rec := perform(h, http.MethodGet, requestPath, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "immutable-package" ||
		rec.Header().Get("X-Gocache-Cache") != "STALE" {
		t.Fatalf("stale package response status=%d body=%q cache=%q", rec.Code, rec.Body.String(), rec.Header().Get("X-Gocache-Cache"))
	}
}

func TestLargeDownloadStreamsToDisk(t *testing.T) {
	payload := bytes.Repeat([]byte("arch-package-data"), 512*1024)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(t.TempDir(), upstream.URL))
	rec := perform(h, http.MethodGet, "/pacman/repos/x86_64/core/large.pkg.tar.zst", nil)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("large package response status=%d bytes=%d", rec.Code, rec.Body.Len())
	}
}

func TestPathTraversalAndInvalidMethodsAreRejected(t *testing.T) {
	var unsafeRequest atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		unsafeRequest.Store(true)
		http.Error(w, "unexpected unsafe request", http.StatusBadRequest)
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(t.TempDir(), upstream.URL))
	for _, p := range []string{
		"/pacman/repos/x86_64/core/%2e%2e/secret",
		"/pacman/repos/x86_64/core/%2fetc%2fpasswd",
		"/pacman/repos/x86_64/core/%5csecret",
		"/pacman/repos/x86_64/core/%00",
		"/pacman/repos/x86_64/core/%252e%252e",
	} {
		rec := perform(h, http.MethodGet, p, nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status=%d, want 404", p, rec.Code)
		}
	}
	rec := perform(h, http.MethodPost, "/pacman/repos/x86_64/core/core.db", nil)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("POST status=%d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	if unsafeRequest.Load() {
		t.Fatal("unsafe request reached upstream")
	}
}

func TestDiskCacheIntegrityAndGarbageCollection(t *testing.T) {
	root := t.TempDir()
	cache, err := newDiskCache(root, 5)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := cache.store("expired", strings.NewReader("meta"), 4, nil, false, "mirror"); err != nil {
		t.Fatal(err)
	}
	expired, err := os.ReadFile(cache.metadataPath("expired"))
	if err != nil {
		t.Fatal(err)
	}
	var meta cacheMetadata
	if err := json.Unmarshal(expired, &meta); err != nil {
		t.Fatal(err)
	}
	meta.FetchedAt = now.Add(-time.Hour)
	if err := writeJSONAtomic(cache.metadataPath("expired"), &meta); err != nil {
		t.Fatal(err)
	}
	if err := cache.collect(now, time.Minute, time.Hour, func(string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cache.objectPath("expired")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired metadata object still exists: %v", err)
	}

	// A live temporary download must survive cleanup even after its timestamp
	// exceeds the abandoned-temp retention threshold.
	part, err := os.CreateTemp(filepath.Dir(cache.objectPath("placeholder")), ".active-*.part")
	if err != nil {
		t.Fatal(err)
	}
	partPath := part.Name()
	if err := part.Close(); err != nil {
		t.Fatal(err)
	}
	oldTempTime := now.Add(-2 * time.Hour)
	if err := os.Chtimes(partPath, oldTempTime, oldTempTime); err != nil {
		t.Fatal(err)
	}
	cache.tempMu.Lock()
	cache.temps[partPath] = struct{}{}
	cache.tempMu.Unlock()
	if err := cache.collect(now, time.Minute, time.Hour, func(string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(partPath); err != nil {
		t.Fatalf("active temporary download was removed: %v", err)
	}
	cache.tempMu.Lock()
	delete(cache.temps, partPath)
	cache.tempMu.Unlock()
	if err := cache.collect(now, time.Minute, time.Hour, func(string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(partPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abandoned temporary file was not removed: %v", err)
	}

	if _, err := cache.store("corrupt", strings.NewReader("good"), 4, nil, true, "mirror"); err != nil {
		t.Fatal(err)
	}
	valid, _, err := cache.open("corrupt")
	if err != nil {
		t.Fatal(err)
	}
	_ = valid.Close()
	corruptMetaBytes, err := os.ReadFile(cache.metadataPath("corrupt"))
	if err != nil {
		t.Fatal(err)
	}
	var corruptMeta cacheMetadata
	if err := json.Unmarshal(corruptMetaBytes, &corruptMeta); err != nil {
		t.Fatal(err)
	}
	// Tampering only with the sidecar digest must invalidate the in-memory
	// fingerprint shortcut and force the object checksum to be revalidated.
	corruptMeta.SHA256 = strings.Repeat("0", 64)
	if err := writeJSONAtomic(cache.metadataPath("corrupt"), &corruptMeta); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cache.open("corrupt"); err == nil {
		t.Fatal("metadata digest tampering was not detected")
	}
	if _, err := os.Stat(cache.objectPath("corrupt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt object was not removed: %v", err)
	}

	// Enforce the size limit by evicting the oldest cached object.
	if _, err := cache.store("old", strings.NewReader("1234"), 4, nil, true, "mirror"); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.store("new", strings.NewReader("5678"), 4, nil, true, "mirror"); err != nil {
		t.Fatal(err)
	}
	oldTime, newTime := now.Add(-time.Hour), now
	if err := os.Chtimes(cache.objectPath("old"), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(cache.objectPath("new"), newTime, newTime); err != nil {
		t.Fatal(err)
	}
	if err := cache.collect(now, time.Hour, time.Hour, func(string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cache.objectPath("old")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("least-recently-used object was not evicted: %v", err)
	}
	if _, err := os.Stat(cache.objectPath("new")); err != nil {
		t.Fatalf("newest object was evicted: %v", err)
	}
}

func TestMetadataAndPackageSignaturePolicies(t *testing.T) {
	if isPackageArtifact("core.db") || isPackageArtifact("core.db.sig") ||
		isPackageArtifact("extra.files.tar.zst.sig") || isPackageArtifact("lastupdate") {
		t.Fatal("repository metadata and signatures must use metadata policy")
	}
	for _, filename := range []string{
		"glibc-2.1-1-x86_64.pkg.tar.zst",
		"glibc-2.1-1-x86_64.pkg.tar.zst.sig",
		"oldpkg-1.0-1-x86_64.pkg.tar.xz",
		"oldpkg-1.0-1-x86_64.pkg.tar.gz",
	} {
		if !isPackageArtifact(filename) {
			t.Errorf("%s must use immutable package policy", filename)
		}
	}
}

func TestCacheLeasePreventsCollectionDuringRevalidation(t *testing.T) {
	cache, err := newDiskCache(t.TempDir(), 16)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cache.store("leased", strings.NewReader("data"), 4, nil, true, "mirror"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(cache.metadataPath("leased"))
	if err != nil {
		t.Fatal(err)
	}
	var meta cacheMetadata
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	meta.FetchedAt = time.Now().Add(-2 * time.Hour)
	if err := writeJSONAtomic(cache.metadataPath("leased"), &meta); err != nil {
		t.Fatal(err)
	}
	release := cache.protect("leased")
	now := time.Now()
	if err := cache.collect(now, time.Minute, time.Hour, func(string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cache.objectPath("leased")); err != nil {
		t.Fatalf("GC removed leased object: %v", err)
	}
	release()
	if err := cache.collect(now, time.Minute, time.Hour, func(string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cache.objectPath("leased")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired object survived lease release: %v", err)
	}
}

func TestCacheBoundsUnknownLengthWrites(t *testing.T) {
	cache, err := newDiskCache(t.TempDir(), 4)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cache.store("too-large", strings.NewReader("12345"), -1, nil, true, "mirror"); !errors.Is(err, errCacheObjectTooLarge) {
		t.Fatalf("oversized unknown-length response error = %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(cache.root, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("temporary oversized data was retained: %#v", entries)
	}
}

func TestOversizedArtifactBypassesDiskCache(t *testing.T) {
	const payload = "package-is-bigger-than-cache"
	var requests atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, payload)
	}))
	defer upstream.Close()

	cfg := testConfig(t.TempDir(), upstream.URL)
	cfg.MaxCacheSize = 4
	h := newTestHandler(t, cfg)
	path := "/pacman/repos/x86_64/core/demo.pkg.tar.zst"
	rec := perform(h, http.MethodGet, path, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != payload {
		t.Fatalf("oversized response status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Gocache-Cache") != "BYPASS" {
		t.Fatalf("oversized cache status=%q", rec.Header().Get("X-Gocache-Cache"))
	}
	rt, err := h.parseRoute(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := h.readCache(rt.id); ok {
		t.Fatal("oversized artifact was written to cache")
	}
	if requests.Load() != 2 {
		t.Fatalf("expected one rejected cache attempt and one direct stream, got %d", requests.Load())
	}
}

func TestCancelledWaiterDoesNotCancelSharedDownload(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var requests atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
		}
		<-release
		_, _ = io.WriteString(w, "shared-package")
	}))
	defer upstream.Close()

	h := newTestHandler(t, testConfig(t.TempDir(), upstream.URL))
	path := "/pacman/repos/x86_64/core/demo.pkg.tar.zst"
	id := cacheID("x86_64/core/demo.pkg.tar.zst")
	ctx1, cancel1 := context.WithCancel(context.Background())
	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodGet, "http://cache"+path, nil).WithContext(ctx1)
	done1 := make(chan struct{})
	go func() {
		h.ServeHTTP(rec1, req1)
		close(done1)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first shared download did not start")
	}

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "http://cache"+path, nil)
	done2 := make(chan struct{})
	go func() {
		h.ServeHTTP(rec2, req2)
		close(done2)
	}()
	deadline := time.After(2 * time.Second)
	for {
		h.flightMu.Lock()
		waiters := 0
		if running := h.flights[id]; running != nil {
			waiters = running.waiters
		}
		h.flightMu.Unlock()
		if waiters == 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("second request did not join shared download")
		case <-time.After(5 * time.Millisecond):
		}
	}

	cancel1()
	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled waiter did not return")
	}
	close(release)
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("remaining waiter did not receive download")
	}
	if rec2.Code != http.StatusOK || rec2.Body.String() != "shared-package" {
		t.Fatalf("remaining waiter response status=%d body=%q", rec2.Code, rec2.Body.String())
	}
	if requests.Load() != 1 {
		t.Fatalf("shared upstream fetch count=%d, want 1", requests.Load())
	}
}

func TestCompletedCacheEntryIsRecheckedBeforeNewFlight(t *testing.T) {
	var requests atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, "unexpected")
	}))
	defer upstream.Close()

	h := newTestHandler(t, testConfig(t.TempDir(), upstream.URL))
	id := cacheID("x86_64/core/demo.pkg.tar.zst")
	if _, err := h.cache.store(id, strings.NewReader("already-cached"), int64(len("already-cached")), nil, true, upstream.URL); err != nil {
		t.Fatal(err)
	}
	result := h.fetchDeduplicated(context.Background(), route{
		arch: "x86_64", repo: "core", filename: "demo.pkg.tar.zst", id: id,
	})
	if result.err != nil || result.status != 0 {
		t.Fatalf("fresh cache recheck returned %#v", result)
	}
	if requests.Load() != 0 {
		t.Fatalf("fresh cached artifact was fetched again: %d", requests.Load())
	}
}

func TestValidatorsAreNotSentToFallbackMirrors(t *testing.T) {
	var firstUnavailable atomic.Bool
	var secondSawValidator atomic.Bool
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if firstUnavailable.Load() {
			http.Error(w, "mirror down", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("ETag", `"shared-tag"`)
		_, _ = io.WriteString(w, "first-mirror-copy")
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Modified-Since") != "" {
			secondSawValidator.Store(true)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"shared-tag"`)
		_, _ = io.WriteString(w, "fallback-mirror-copy")
	}))
	defer second.Close()

	cfg := testConfig(t.TempDir(), first.URL, second.URL)
	cfg.MetadataTTL = "10ms"
	h := newTestHandler(t, cfg)
	path := "/pacman/repos/x86_64/core/core.db"
	if rec := perform(h, http.MethodGet, path, nil); rec.Code != http.StatusOK {
		t.Fatalf("initial mirror status=%d", rec.Code)
	}
	time.Sleep(25 * time.Millisecond)
	firstUnavailable.Store(true)
	rec := perform(h, http.MethodGet, path, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "fallback-mirror-copy" {
		t.Fatalf("fallback response status=%d body=%q", rec.Code, rec.Body.String())
	}
	if secondSawValidator.Load() {
		t.Fatal("validator from first mirror was sent to fallback mirror")
	}
}

func TestStaleHEADUsesSharedGETRefresh(t *testing.T) {
	var updated atomic.Bool
	var requests atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if updated.Load() {
			w.Header().Set("ETag", `"v2"`)
			_, _ = io.WriteString(w, "replacement-package-data")
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = io.WriteString(w, "old")
	}))
	defer upstream.Close()

	cfg := testConfig(t.TempDir(), upstream.URL)
	cfg.MetadataTTL = "1m"
	h := newTestHandler(t, cfg)
	path := "/pacman/repos/x86_64/core/core.db"
	if rec := perform(h, http.MethodGet, path, nil); rec.Code != http.StatusOK {
		t.Fatalf("initial GET status=%d", rec.Code)
	}
	rt, err := h.parseRoute(path)
	if err != nil {
		t.Fatal(err)
	}
	meta, exists := h.readCache(rt.id)
	if !exists {
		t.Fatal("initial GET did not populate the cache")
	}
	meta.FetchedAt = time.Now().Add(-2 * time.Minute)
	if err := writeJSONAtomic(h.cache.metadataPath(rt.id), meta); err != nil {
		t.Fatal(err)
	}
	updated.Store(true)

	head := perform(h, http.MethodHead, path, nil)
	wantLength := fmt.Sprint(len("replacement-package-data"))
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") != wantLength {
		t.Fatalf("stale HEAD status=%d length=%q body=%q", head.Code, head.Header().Get("Content-Length"), head.Body.String())
	}
	get := perform(h, http.MethodGet, path, nil)
	if get.Code != http.StatusOK || get.Body.String() != "replacement-package-data" {
		t.Fatalf("GET after HEAD refresh status=%d body=%q", get.Code, get.Body.String())
	}
	if requests.Load() != 2 {
		t.Fatalf("HEAD refresh requests=%d, want 2 total", requests.Load())
	}
}
