package aptcache

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testConfig(upstreams ...string) Config {
	return Config{
		Prefix:               "/apt/",
		CacheDir:             filepath.Join(os.TempDir(), fmt.Sprintf("gocache-apt-test-%d", time.Now().UnixNano())),
		MaxCacheSize:         32 << 20,
		MetadataTTL:          time.Minute,
		IndexTTL:             time.Minute,
		PackageTTL:           time.Hour,
		MetadataStaleIfError: time.Minute,
		PackageStaleIfError:  time.Hour,
		UpstreamTimeout:      5 * time.Second,
		DialTimeout:          time.Second,
		MaxRetries:           0,
		GCInterval:           time.Hour,
		Mirrors:              map[string][]string{"mirror.example.test": upstreams},
	}
}

func newTestHandler(t *testing.T, cfg Config) *Handler {
	t.Helper()
	h, err := newHandler(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(cfg.CacheDir) })
	return h
}

func get(t *testing.T, h http.Handler, path string, headers http.Header) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://cache.example.test"+path, nil)
	for name, values := range headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	h.ServeHTTP(rec, req)
	return rec
}

func TestSuccessfulDownloadAndCacheHit(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/debian/dists/stable/InRelease" {
			t.Errorf("upstream path = %q", r.URL.Path)
		}
		w.Header().Set("ETag", "\"release-v1\"")
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		_, _ = io.WriteString(w, "signed repository metadata")
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(upstream.URL))

	first := get(t, h, "/apt/mirror.example.test/debian/dists/stable/InRelease", nil)
	second := get(t, h, "/apt/mirror.example.test/debian/dists/stable/InRelease", nil)
	for _, response := range []*httptest.ResponseRecorder{first, second} {
		if response.Code != http.StatusOK || response.Body.String() != "signed repository metadata" {
			t.Fatalf("unexpected response: status=%d body=%q", response.Code, response.Body.String())
		}
	}
	if first.Header().Get("X-Gocache-Cache") != "MISS" || second.Header().Get("X-Gocache-Cache") != "HIT" {
		t.Fatalf("cache states = %q, %q", first.Header().Get("X-Gocache-Cache"), second.Header().Get("X-Gocache-Cache"))
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream requests = %d, want 1", calls.Load())
	}
}

func TestConcurrentRequestsAreDeduplicated(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		time.Sleep(75 * time.Millisecond)
		_, _ = io.WriteString(w, "package-index")
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(upstream.URL))

	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := get(t, h, "/apt/mirror.example.test/debian/dists/stable/main/binary-amd64/Packages.gz", nil)
			if rec.Code != http.StatusOK || rec.Body.String() != "package-index" {
				errs <- fmt.Errorf("status=%d body=%q", rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream requests = %d, want 1", calls.Load())
	}
}

func TestLargeDownloadStreamsToDisk(t *testing.T) {
	payload := bytes.Repeat([]byte("APT-package-block-"), 512*1024)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(upstream.URL))

	rec := get(t, h, "/apt/mirror.example.test/debian/pool/main/a/app_1_amd64.deb", nil)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("large download mismatch: status=%d bytes=%d", rec.Code, rec.Body.Len())
	}
	objects, err := filepath.Glob(filepath.Join(h.cfg.CacheDir, "*.body"))
	if err != nil || len(objects) != 1 {
		t.Fatalf("cached objects = %d, err=%v", len(objects), err)
	}
	info, err := os.Stat(objects[0])
	if err != nil || info.Size() != int64(len(payload)) {
		t.Fatalf("cached size = %v, err=%v", info, err)
	}
}

func TestInterruptedDownloadIsNotPublished(t *testing.T) {
	var complete atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !complete.Load() {
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "short")
			return
		}
		_, _ = io.WriteString(w, strings.Repeat("x", 100))
	}))
	defer upstream.Close()
	cfg := testConfig(upstream.URL)
	h := newTestHandler(t, cfg)

	first := get(t, h, "/apt/mirror.example.test/debian/pool/main/a/app.deb", nil)
	if first.Code != http.StatusOK || first.Body.String() != "short" {
		t.Fatalf("interrupted stream status=%d body=%q; want partial streamed bytes without cache publication", first.Code, first.Body.String())
	}
	metas, _ := filepath.Glob(filepath.Join(cfg.CacheDir, "*.meta"))
	if len(metas) != 0 {
		t.Fatalf("interrupted response published %d metadata entries", len(metas))
	}

	complete.Store(true)
	second := get(t, h, "/apt/mirror.example.test/debian/pool/main/a/app.deb", nil)
	if second.Code != http.StatusOK || second.Body.Len() != 100 {
		t.Fatalf("recovery status=%d bytes=%d", second.Code, second.Body.Len())
	}
}

func TestRangeFromCachedObject(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, "0123456789")
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(upstream.URL))
	urlPath := "/apt/mirror.example.test/debian/pool/main/a/app.deb"

	if rec := get(t, h, urlPath, nil); rec.Code != http.StatusOK {
		t.Fatalf("warm status = %d", rec.Code)
	}
	headers := make(http.Header)
	headers.Set("Range", "bytes=2-5")
	rec := get(t, h, urlPath, headers)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "2345" {
		t.Fatalf("range status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Range") != "bytes 2-5/10" || rec.Header().Get("Content-Length") != "4" {
		t.Fatalf("range headers = %#v", rec.Header())
	}
	if calls.Load() != 1 {
		t.Fatalf("range request unexpectedly reached upstream: calls=%d", calls.Load())
	}
}

func TestRangeMissDoesNotCache206(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Range") != "bytes=0-2" {
			t.Errorf("upstream Range = %q", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 0-2/10")
		w.Header().Set("Content-Length", "3")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "012")
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(upstream.URL))
	headers := make(http.Header)
	headers.Set("Range", "bytes=0-2")
	for i := 0; i < 2; i++ {
		rec := get(t, h, "/apt/mirror.example.test/debian/pool/main/a/app.deb", headers)
		if rec.Code != http.StatusPartialContent || rec.Body.String() != "012" {
			t.Fatalf("partial response %d: status=%d body=%q", i, rec.Code, rec.Body.String())
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("partial responses were cached: upstream calls=%d", calls.Load())
	}
}

func TestConditionalRequestsAndRevalidation(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("If-None-Match") == "\"v1\"" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", "\"v1\"")
		_, _ = io.WriteString(w, "Release body")
	}))
	defer upstream.Close()
	cfg := testConfig(upstream.URL)
	cfg.MetadataTTL = 15 * time.Millisecond
	h := newTestHandler(t, cfg)
	urlPath := "/apt/mirror.example.test/debian/dists/stable/InRelease"

	first := get(t, h, urlPath, nil)
	if first.Code != http.StatusOK {
		t.Fatalf("initial status = %d", first.Code)
	}
	headers := make(http.Header)
	headers.Set("If-None-Match", "\"v1\"")
	conditional := get(t, h, urlPath, headers)
	if conditional.Code != http.StatusNotModified {
		t.Fatalf("conditional status = %d, want 304", conditional.Code)
	}
	if calls.Load() != 1 {
		t.Fatalf("fresh conditional request reached upstream: calls=%d", calls.Load())
	}

	time.Sleep(25 * time.Millisecond)
	revalidated := get(t, h, urlPath, nil)
	if revalidated.Code != http.StatusOK || revalidated.Body.String() != "Release body" {
		t.Fatalf("revalidation status=%d body=%q", revalidated.Code, revalidated.Body.String())
	}
	if revalidated.Header().Get("X-Gocache-Cache") != "REVALIDATED" || calls.Load() != 2 {
		t.Fatalf("revalidation state=%q calls=%d", revalidated.Header().Get("X-Gocache-Cache"), calls.Load())
	}
}

func TestLastModifiedConditionalRequest(t *testing.T) {
	modified := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Last-Modified", modified.Format(http.TimeFormat))
		_, _ = io.WriteString(w, "old index")
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(upstream.URL))
	urlPath := "/apt/mirror.example.test/debian/dists/stable/Release"
	if first := get(t, h, urlPath, nil); first.Code != http.StatusOK {
		t.Fatalf("initial status = %d", first.Code)
	}
	headers := make(http.Header)
	headers.Set("If-Modified-Since", modified.Format(http.TimeFormat))
	rec := get(t, h, urlPath, headers)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("If-Modified-Since status = %d, want 304", rec.Code)
	}
}

func TestExpirationAndStaleMetadataBound(t *testing.T) {
	var fail atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "signed")
	}))
	defer upstream.Close()
	cfg := testConfig(upstream.URL)
	cfg.MetadataTTL = time.Millisecond
	cfg.MetadataStaleIfError = time.Minute
	cfg.MaxRetries = 0
	h := newTestHandler(t, cfg)
	urlPath := "/apt/mirror.example.test/debian/dists/stable/InRelease"

	if rec := get(t, h, urlPath, nil); rec.Code != http.StatusOK {
		t.Fatalf("initial status = %d", rec.Code)
	}
	time.Sleep(5 * time.Millisecond)
	fail.Store(true)
	stale := get(t, h, urlPath, nil)
	if stale.Code != http.StatusOK || stale.Header().Get("X-Gocache-Cache") != "STALE" {
		t.Fatalf("stale response status=%d cache=%q", stale.Code, stale.Header().Get("X-Gocache-Cache"))
	}

	// Expire the stale allowance deterministically instead of relying on a
	// sub-25ms sleep that can be exceeded by ordinary CI scheduling jitter.
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	target.Path = "/debian/dists/stable/InRelease"
	key := cacheKey(target)
	entry, unpin := h.pinEntry(key)
	if entry == nil {
		t.Fatal("expected metadata cache entry")
	}
	entry.ValidatedAt = time.Now().Add(-2 * time.Minute)
	if err := h.writeEntry(key, entry); err != nil {
		unpin()
		t.Fatal(err)
	}
	unpin()

	expired := get(t, h, urlPath, nil)
	if expired.Code != http.StatusBadGateway {
		t.Fatalf("over-age metadata status=%d, want 502", expired.Code)
	}
}

func TestConfiguredUpstreamFailover(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "temporary failure", http.StatusBadGateway)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "from fallback mirror")
	}))
	defer second.Close()
	cfg := testConfig(first.URL, second.URL)
	cfg.MaxRetries = 0
	h := newTestHandler(t, cfg)
	rec := get(t, h, "/apt/mirror.example.test/debian/dists/stable/InRelease", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "from fallback mirror" {
		t.Fatalf("failover status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestRedirectCannotEscapeConfiguredMirrors(t *testing.T) {
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "should not be reached")
	}))
	defer attacker.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, attacker.URL+"/payload", http.StatusFound)
	}))
	defer redirector.Close()
	cfg := testConfig(redirector.URL)
	cfg.MaxRetries = 0
	h := newTestHandler(t, cfg)
	rec := get(t, h, "/apt/mirror.example.test/debian/dists/stable/InRelease", nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("unapproved redirect status = %d, want 502", rec.Code)
	}
}

func TestRejectsTraversalAndUnknownMirror(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Fatal("upstream must not be called")
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(upstream.URL))
	for _, path := range []string{
		"/apt/mirror.example.test/debian/%2e%2e/secret",
		"/apt/mirror.example.test/debian/%2fetc/passwd",
		"/apt/mirror.example.test/debian/..%2fsecret",
		"/apt/mirror.example.test/debian/%5cwindows",
		"/apt/unknown.example.test/debian/dists/stable/InRelease",
	} {
		rec := get(t, h, path, nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", path, rec.Code)
		}
	}
}

func TestDoesNotForwardCredentialsOrProxyHeaders(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, name := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Forwarded", "X-Forwarded-For"} {
			if value := r.Header.Get(name); value != "" {
				t.Errorf("forwarded %s=%q", name, value)
			}
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(upstream.URL))
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer secret")
	headers.Set("Proxy-Authorization", "Basic secret")
	headers.Set("Cookie", "session=secret")
	headers.Set("Forwarded", "for=127.0.0.1")
	headers.Set("X-Forwarded-For", "127.0.0.1")
	rec := get(t, h, "/apt/mirror.example.test/debian/dists/stable/InRelease", headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestMetadataBytesArePreserved(t *testing.T) {
	const signed = "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA256\n\nOrigin: Debian\nSuite: stable\n-----BEGIN PGP SIGNATURE-----\nabc123\n-----END PGP SIGNATURE-----\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, signed)
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(upstream.URL))
	rec := get(t, h, "/apt/mirror.example.test/debian/dists/stable/InRelease", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != signed {
		t.Fatal("signed metadata was modified")
	}
}

func TestRejectsPrivateConfiguredOrigins(t *testing.T) {
	cfg := testConfig("http://127.0.0.1:3142")
	if _, err := New(cfg); err == nil {
		t.Fatal("New accepted a loopback upstream")
	}
	cfg = testConfig("http://apt.internal")
	if _, err := New(cfg); err == nil {
		t.Fatal("New accepted an internal hostname")
	}
}

func TestReadinessAndMethodValidation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(upstream.URL))
	if err := h.Ready(); err != nil {
		t.Fatalf("Ready: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://cache/apt/mirror.example.test/debian/file", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d", rec.Code)
	}
}

func TestNoStoreRequestBypassesExistingCache(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("If-None-Match") != "" {
			t.Errorf("no-store request forwarded cached validator %q", r.Header.Get("If-None-Match"))
		}
		if calls.Load() == 1 {
			w.Header().Set("ETag", "\"cached-v1\"")
			_, _ = io.WriteString(w, "cached")
			return
		}
		_, _ = io.WriteString(w, "uncached")
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(upstream.URL))
	urlPath := "/apt/mirror.example.test/debian/dists/stable/InRelease"
	first := get(t, h, urlPath, nil)
	if first.Body.String() != "cached" {
		t.Fatalf("initial body = %q", first.Body.String())
	}
	headers := make(http.Header)
	headers.Set("Cache-Control", "no-store")
	second := get(t, h, urlPath, headers)
	if second.Code != http.StatusOK || second.Body.String() != "uncached" {
		t.Fatalf("no-store status=%d body=%q", second.Code, second.Body.String())
	}
	if calls.Load() != 2 {
		t.Fatalf("no-store request did not reach upstream: calls=%d", calls.Load())
	}
}

func TestUpstreamBodyReadHasInactivityTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(w, "first")
		w.(http.Flusher).Flush()
		time.Sleep(150 * time.Millisecond)
		_, _ = io.WriteString(w, "later")
	}))
	defer upstream.Close()
	cfg := testConfig(upstream.URL)
	cfg.UpstreamTimeout = 30 * time.Millisecond
	h := newTestHandler(t, cfg)
	rec := get(t, h, "/apt/mirror.example.test/debian/pool/main/a/timeout.deb", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "first" {
		t.Fatalf("streamed timeout response status=%d body=%q", rec.Code, rec.Body.String())
	}
	metas, _ := filepath.Glob(filepath.Join(cfg.CacheDir, "*.meta"))
	if len(metas) != 0 {
		t.Fatalf("timed-out upstream body was cached: entries=%d", len(metas))
	}
}

func TestIfModifiedSinceRejectsOneSecondNewerCachedObject(t *testing.T) {
	requested := time.Now().UTC().Truncate(time.Second)
	lastModified := requested.Add(time.Second)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Last-Modified", lastModified.Format(http.TimeFormat))
		_, _ = io.WriteString(w, "newer representation")
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(upstream.URL))
	urlPath := "/apt/mirror.example.test/debian/dists/stable/Release"
	first := get(t, h, urlPath, nil)
	if first.Code != http.StatusOK {
		t.Fatalf("initial status = %d", first.Code)
	}
	headers := make(http.Header)
	headers.Set("If-Modified-Since", requested.Format(http.TimeFormat))
	second := get(t, h, urlPath, headers)
	if second.Code != http.StatusOK || second.Body.String() != "newer representation" {
		t.Fatalf("one-second-newer object incorrectly considered unchanged: status=%d body=%q", second.Code, second.Body.String())
	}
}
