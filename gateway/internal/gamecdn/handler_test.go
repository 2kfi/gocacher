package gamecdn

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeUpstream struct {
	calls   atomic.Int64
	served  atomic.Int64 // 200 responses with a body
	handler http.HandlerFunc
	server  *httptest.Server
}

func newFakeUpstream(t *testing.T, body string) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{}
	f.handler = func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Type", "application/octet-stream")
		f.served.Add(1)
		_, _ = io.WriteString(w, body)
	}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler(w, r)
	}))
	t.Cleanup(f.server.Close)
	return f
}

func testConfig(cacheDir string, upstreams map[string]string) Config {
	domains := make([]Domain, 0, len(upstreams))
	for host, upstream := range upstreams {
		domains = append(domains, Domain{Host: host, Upstreams: []string{upstream}})
	}
	return Config{
		Prefix: "/gamecdn/", CacheDir: cacheDir,
		MaxCacheSize: 64 << 20, TTL: time.Hour, StaleIfError: time.Hour,
		UpstreamTimeout: 5 * time.Second, DialTimeout: 2 * time.Second,
		GCInterval: time.Hour, AllowPrivate: true, QueryMode: QueryInclude,
		Domains: domains,
	}
}

func doReq(h http.Handler, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

const oneHost = "http://cache/gamecdn/cdn-a.test/game/file.bin"

func TestMissThenHit(t *testing.T) {
	up := newFakeUpstream(t, "game-bytes")
	h, err := New(testConfig(t.TempDir(), map[string]string{"cdn-a.test": up.server.URL}))
	if err != nil {
		t.Fatal(err)
	}
	first := doReq(h, http.MethodGet, oneHost, nil)
	if first.Code != http.StatusOK || first.Body.String() != "game-bytes" {
		t.Fatalf("first: code=%d body=%q", first.Code, first.Body.String())
	}
	if got := first.Header().Get("X-Gocache-Cache"); got != "MISS" {
		t.Fatalf("first X-Gocache-Cache = %q, want MISS", got)
	}
	second := doReq(h, http.MethodGet, oneHost, nil)
	if got := second.Header().Get("X-Gocache-Cache"); got != "HIT" {
		t.Fatalf("second X-Gocache-Cache = %q, want HIT", got)
	}
	if up.calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", up.calls.Load())
	}
}

func TestRangeRequests(t *testing.T) {
	up := newFakeUpstream(t, "0123456789")
	h, err := New(testConfig(t.TempDir(), map[string]string{"cdn-a.test": up.server.URL}))
	if err != nil {
		t.Fatal(err)
	}
	// Cold range: full object is fetched and cached, range answered locally.
	rec := doReq(h, http.MethodGet, oneHost, map[string]string{"Range": "bytes=2-5"})
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("cold range code = %d, want 206", rec.Code)
	}
	if rec.Body.String() != "2345" {
		t.Fatalf("cold range body = %q, want 2345", rec.Body.String())
	}
	if got := rec.Header().Get("Content-Range"); got != "bytes 2-5/10" {
		t.Fatalf("Content-Range = %q", got)
	}
	// Warm range served from cache.
	rec = doReq(h, http.MethodGet, oneHost, map[string]string{"Range": "bytes=8-"})
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "89" {
		t.Fatalf("warm range: code=%d body=%q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Gocache-Cache"); got != "HIT" {
		t.Fatalf("warm range X-Cache = %q, want HIT", got)
	}
	// Unsatisfiable range.
	rec = doReq(h, http.MethodGet, oneHost, map[string]string{"Range": "bytes=99-100"})
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("unsatisfiable code = %d, want 416", rec.Code)
	}
	if up.calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", up.calls.Load())
	}
}

func TestHeadRequests(t *testing.T) {
	up := newFakeUpstream(t, "head-body")
	h, err := New(testConfig(t.TempDir(), map[string]string{"cdn-a.test": up.server.URL}))
	if err != nil {
		t.Fatal(err)
	}
	// Cold HEAD fills the cache (full GET upstream) and answers locally.
	head := doReq(h, http.MethodHead, oneHost, nil)
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Fatalf("cold HEAD: code=%d bodylen=%d", head.Code, head.Body.Len())
	}
	if head.Header().Get("Content-Length") != "9" {
		t.Fatalf("cold HEAD Content-Length = %q, want 9", head.Header().Get("Content-Length"))
	}
	get := doReq(h, http.MethodGet, oneHost, nil)
	if got := get.Header().Get("X-Gocache-Cache"); got != "HIT" {
		t.Fatalf("GET after HEAD X-Cache = %q, want HIT", got)
	}
	if up.calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", up.calls.Load())
	}
}

func TestConcurrentRequestsShareOneFetch(t *testing.T) {
	var calls atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(250 * time.Millisecond) // widen the race window
		_, _ = io.WriteString(w, "shared-body")
	}))
	defer up.Close()
	h, err := New(testConfig(t.TempDir(), map[string]string{"cdn-a.test": up.URL}))
	if err != nil {
		t.Fatal(err)
	}
	const n = 12
	start := make(chan struct{})
	var wg sync.WaitGroup
	bodies := make([]string, n)
	codes := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			rec := doReq(h, http.MethodGet, oneHost, nil)
			codes[i] = rec.Code
			bodies[i] = rec.Body.String()
		}(i)
	}
	close(start)
	wg.Wait()
	for i := 0; i < n; i++ {
		if codes[i] != http.StatusOK || bodies[i] != "shared-body" {
			t.Fatalf("request %d: code=%d body=%q", i, codes[i], bodies[i])
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want exactly 1 (singleflight)", calls.Load())
	}
}

func expireEntry(t *testing.T, h *Handler, target string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	res, err := h.resolve(req)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := h.loadEntry(res.key)
	if err != nil {
		t.Fatal(err)
	}
	entry.ExpiresAt = time.Now().Add(-time.Minute)
	if err := h.writeEntry(res.key, entry); err != nil {
		t.Fatal(err)
	}
}

func TestRevalidation304(t *testing.T) {
	var sawValidator atomic.Bool
	up := &fakeUpstream{}
	up.handler = func(w http.ResponseWriter, r *http.Request) {
		up.calls.Add(1)
		if r.Header.Get("If-None-Match") == `"v1"` {
			sawValidator.Store(true)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		up.served.Add(1)
		_, _ = io.WriteString(w, "validated-body")
	}
	up.server = httptest.NewServer(up.handler)
	defer up.server.Close()

	h, err := New(testConfig(t.TempDir(), map[string]string{"cdn-a.test": up.server.URL}))
	if err != nil {
		t.Fatal(err)
	}
	if rec := doReq(h, http.MethodGet, oneHost, nil); rec.Code != http.StatusOK {
		t.Fatalf("prime code=%d", rec.Code)
	}
	expireEntry(t, h, oneHost)
	rec := doReq(h, http.MethodGet, oneHost, nil)
	if !sawValidator.Load() {
		t.Fatal("upstream did not receive If-None-Match validator")
	}
	if got := rec.Header().Get("X-Gocache-Cache"); got != "REVALIDATED" {
		t.Fatalf("X-Cache = %q, want REVALIDATED", got)
	}
	if rec.Body.String() != "validated-body" {
		t.Fatalf("body = %q", rec.Body.String())
	}
	if up.served.Load() != 1 {
		t.Fatalf("upstream full bodies served = %d, want 1", up.served.Load())
	}
}

func TestStaleIfErrorAndUpstreamFailure(t *testing.T) {
	up := newFakeUpstream(t, "stale-body")
	cfg := testConfig(t.TempDir(), map[string]string{"cdn-a.test": up.server.URL})
	cfg.MaxRetries = 0
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rec := doReq(h, http.MethodGet, oneHost, nil); rec.Code != http.StatusOK {
		t.Fatalf("prime code=%d", rec.Code)
	}
	expireEntry(t, h, oneHost)
	up.handler = func(w http.ResponseWriter, r *http.Request) {
		up.calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}
	rec := doReq(h, http.MethodGet, oneHost, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "stale-body" {
		t.Fatalf("stale serve: code=%d body=%q X-Cache=%q", rec.Code, rec.Body.String(), rec.Header().Get("X-Gocache-Cache"))
	}
	if got := rec.Header().Get("X-Gocache-Cache"); got != "STALE" {
		t.Fatalf("X-Gocache-Cache=%q, want STALE", got)
	}
	if rec.Header().Get("Warning") == "" {
		t.Fatal("expected Warning: 110 stale header")
	}
}

func TestUpstreamFailureWithoutCache(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer down.Close()
	h, err := New(testConfig(t.TempDir(), map[string]string{"cdn-a.test": down.URL}))
	if err != nil {
		t.Fatal(err)
	}
	rec := doReq(h, http.MethodGet, oneHost, nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("code=%d, want 502", rec.Code)
	}
}

func TestNotFoundNotCached(t *testing.T) {
	var calls atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.NotFound(w, r)
	}))
	defer up.Close()
	h, err := New(testConfig(t.TempDir(), map[string]string{"cdn-a.test": up.URL}))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		rec := doReq(h, http.MethodGet, oneHost, nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("request %d code=%d, want 404", i, rec.Code)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls=%d, want 2 (404s are not cached)", calls.Load())
	}
}

func TestPurgeInvalidation(t *testing.T) {
	up := newFakeUpstream(t, "purge-body")
	cfg := testConfig(t.TempDir(), map[string]string{"cdn-a.test": up.server.URL})
	cfg.PurgeToken = "secret-token"
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rec := doReq(h, http.MethodGet, oneHost, nil); rec.Code != http.StatusOK {
		t.Fatalf("prime code=%d", rec.Code)
	}
	if rec := doReq(h, http.MethodDelete, oneHost, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("purge without token code=%d, want 403", rec.Code)
	}
	if rec := doReq(h, http.MethodDelete, oneHost, map[string]string{"X-Gocache-Purge-Token": "wrong"}); rec.Code != http.StatusForbidden {
		t.Fatalf("purge wrong token code=%d, want 403", rec.Code)
	}
	if rec := doReq(h, http.MethodDelete, oneHost, map[string]string{"X-Gocache-Purge-Token": "secret-token"}); rec.Code != http.StatusNoContent {
		t.Fatalf("purge code=%d, want 204", rec.Code)
	}
	rec := doReq(h, http.MethodGet, oneHost, nil)
	if got := rec.Header().Get("X-Gocache-Cache"); got != "MISS" {
		t.Fatalf("after purge X-Cache=%q, want MISS", got)
	}
	if up.calls.Load() != 2 {
		t.Fatalf("upstream calls=%d, want 2", up.calls.Load())
	}

	// Purge disabled when no token configured.
	h2, err := New(testConfig(t.TempDir(), map[string]string{"cdn-a.test": up.server.URL}))
	if err != nil {
		t.Fatal(err)
	}
	if rec := doReq(h2, http.MethodDelete, oneHost, map[string]string{"X-Gocache-Purge-Token": "anything"}); rec.Code != http.StatusForbidden {
		t.Fatalf("disabled purge code=%d, want 403", rec.Code)
	}
}

func TestDomainIsolation(t *testing.T) {
	upA := newFakeUpstream(t, "body-A")
	upB := newFakeUpstream(t, "body-B")
	h, err := New(testConfig(t.TempDir(), map[string]string{
		"cdn-a.test": upA.server.URL, "cdn-b.test": upB.server.URL,
	}))
	if err != nil {
		t.Fatal(err)
	}
	urlA := "http://cache/gamecdn/cdn-a.test/game/file.bin"
	urlB := "http://cache/gamecdn/cdn-b.test/game/file.bin"
	if rec := doReq(h, http.MethodGet, urlA, nil); rec.Body.String() != "body-A" {
		t.Fatalf("A body=%q", rec.Body.String())
	}
	if rec := doReq(h, http.MethodGet, urlB, nil); rec.Body.String() != "body-B" {
		t.Fatalf("B body=%q (cross-domain leakage?)", rec.Body.String())
	}
	// Repeat: both HIT from their own isolated entries.
	if rec := doReq(h, http.MethodGet, urlA, nil); rec.Body.String() != "body-A" || rec.Header().Get("X-Gocache-Cache") != "HIT" {
		t.Fatalf("A repeat: body=%q X-Cache=%q", rec.Body.String(), rec.Header().Get("X-Gocache-Cache"))
	}
	if rec := doReq(h, http.MethodGet, urlB, nil); rec.Body.String() != "body-B" || rec.Header().Get("X-Gocache-Cache") != "HIT" {
		t.Fatalf("B repeat: body=%q X-Cache=%q", rec.Body.String(), rec.Header().Get("X-Gocache-Cache"))
	}
	if upA.calls.Load() != 1 || upB.calls.Load() != 1 {
		t.Fatalf("calls A=%d B=%d, want 1/1", upA.calls.Load(), upB.calls.Load())
	}
}

func TestSharedNamespaceAllowsExplicitReuse(t *testing.T) {
	upA := newFakeUpstream(t, "body-A")
	upB := newFakeUpstream(t, "body-B")
	cfg := testConfig(t.TempDir(), map[string]string{"cdn-a.test": upA.server.URL})
	cfg.Domains = append(cfg.Domains, Domain{
		Host: "cdn-b.test", Upstreams: []string{upB.server.URL}, Namespace: "cdn-a.test",
	})
	cfg.Domains[0].Namespace = "cdn-a.test"
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rec := doReq(h, http.MethodGet, "http://cache/gamecdn/cdn-a.test/game/file.bin", nil); rec.Body.String() != "body-A" {
		t.Fatalf("A body=%q", rec.Body.String())
	}
	rec := doReq(h, http.MethodGet, "http://cache/gamecdn/cdn-b.test/game/file.bin", nil)
	if rec.Body.String() != "body-A" || rec.Header().Get("X-Gocache-Cache") != "HIT" {
		t.Fatalf("shared-namespace B: body=%q X-Cache=%q, want body-A HIT", rec.Body.String(), rec.Header().Get("X-Gocache-Cache"))
	}
	if upB.calls.Load() != 0 {
		t.Fatalf("upstream B calls=%d, want 0 (explicit shared namespace)", upB.calls.Load())
	}
}

func TestQueryKeyModes(t *testing.T) {
	up := newFakeUpstream(t, "q-body")
	cfg := testConfig(t.TempDir(), map[string]string{"cdn-a.test": up.server.URL})
	cfg.StripQueryParams = []string{"sig"}
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	base := "http://cache/gamecdn/cdn-a.test/game/file.bin"
	doReq(h, http.MethodGet, base+"?v=1&sig=aaa", nil)
	// Different signature only: same entry (sig stripped from key).
	rec := doReq(h, http.MethodGet, base+"?v=1&sig=bbb", nil)
	if got := rec.Header().Get("X-Gocache-Cache"); got != "HIT" {
		t.Fatalf("sig-variant X-Cache=%q, want HIT (sig stripped)", got)
	}
	// Different v (included): different entry.
	rec = doReq(h, http.MethodGet, base+"?v=2&sig=aaa", nil)
	if got := rec.Header().Get("X-Gocache-Cache"); got != "MISS" {
		t.Fatalf("v-variant X-Cache=%q, want MISS (query included)", got)
	}
	if up.calls.Load() != 2 {
		t.Fatalf("calls=%d, want 2", up.calls.Load())
	}

	// Per-domain exclude mode collapses all query variants.
	up2 := newFakeUpstream(t, "q2")
	cfg2 := testConfig(t.TempDir(), nil)
	cfg2.Domains = []Domain{{Host: "cdn-a.test", Upstreams: []string{up2.server.URL}, QueryMode: QueryExclude}}
	h2, err := New(cfg2)
	if err != nil {
		t.Fatal(err)
	}
	doReq(h2, http.MethodGet, base+"?token=x", nil)
	rec = doReq(h2, http.MethodGet, base+"?token=y&v=9", nil)
	if got := rec.Header().Get("X-Gocache-Cache"); got != "HIT" {
		t.Fatalf("exclude-mode X-Cache=%q, want HIT", got)
	}
}

func TestNoStoreResponseNotCached(t *testing.T) {
	var calls atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, "ephemeral")
	}))
	defer up.Close()
	h, err := New(testConfig(t.TempDir(), map[string]string{"cdn-a.test": up.URL}))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		rec := doReq(h, http.MethodGet, oneHost, nil)
		if rec.Code != http.StatusOK || rec.Body.String() != "ephemeral" {
			t.Fatalf("request %d: code=%d body=%q", i, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-Gocache-Cache"); got != "BYPASS" {
			t.Fatalf("request %d X-Cache=%q, want BYPASS", i, got)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("calls=%d, want 2 (no-store never cached)", calls.Load())
	}
}

func TestHostModeAndUnconfiguredHosts(t *testing.T) {
	up := newFakeUpstream(t, "host-body")
	h, err := New(testConfig(t.TempDir(), map[string]string{"cdn-a.test": up.server.URL}))
	if err != nil {
		t.Fatal(err)
	}
	if !h.MatchHost("cdn-a.test") || !h.MatchHost("cdn-a.test:443") || !h.MatchHost("sub.cdn-a.test") {
		t.Fatal("MatchHost should accept exact, ported and subdomain hosts")
	}
	if h.MatchHost("evil.test") || h.MatchHost("cdn-a.test.evil.test") {
		t.Fatal("MatchHost must reject unconfigured / suffix-attack hosts")
	}
	// Transparent Host mode (no prefix).
	req := httptest.NewRequest(http.MethodGet, "http://cdn-a.test/game/file.bin", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "host-body" {
		t.Fatalf("host mode: code=%d body=%q", rec.Code, rec.Body.String())
	}
	// Unconfigured host in prefix mode: never proxied.
	if rec := doReq(h, http.MethodGet, "http://cache/gamecdn/evil.test/game/file.bin", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unconfigured prefix host code=%d, want 404", rec.Code)
	}
	// Unconfigured Host header.
	req = httptest.NewRequest(http.MethodGet, "http://evil.test/game/file.bin", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unconfigured Host code=%d, want 404", rec.Code)
	}
}

func TestMethodsRejected(t *testing.T) {
	up := newFakeUpstream(t, "x")
	h, err := New(testConfig(t.TempDir(), map[string]string{"cdn-a.test": up.server.URL}))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch} {
		if rec := doReq(h, m, oneHost, nil); rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s code=%d, want 405", m, rec.Code)
		}
	}
}

func TestGCExpiresAndEvictsLRU(t *testing.T) {
	up := newFakeUpstream(t, strings.Repeat("x", 100))
	cfg := testConfig(t.TempDir(), map[string]string{"cdn-a.test": up.server.URL})
	cfg.MaxCacheSize = 150 // fits one 100-byte object, not two
	cfg.MaxRetries = 0
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	url1 := "http://cache/gamecdn/cdn-a.test/game/one.bin"
	url2 := "http://cache/gamecdn/cdn-a.test/game/two.bin"
	doReq(h, http.MethodGet, url1, nil)
	doReq(h, http.MethodGet, url2, nil)
	// Make url1 the older entry, then collect: exceeding budget evicts url1.
	req1 := httptest.NewRequest(http.MethodGet, url1, nil)
	res1, _ := h.resolve(req1)
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(h.blobPath(res1.key), old, old); err != nil {
		t.Fatal(err)
	}
	if err := h.Collect(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.loadEntry(res1.key); err == nil {
		t.Fatal("oldest entry should have been evicted by GC")
	}
	req2 := httptest.NewRequest(http.MethodGet, url2, nil)
	res2, _ := h.resolve(req2)
	if _, err := h.loadEntry(res2.key); err != nil {
		t.Fatalf("newer entry should survive GC: %v", err)
	}
	// Expired beyond stale window is collected too.
	entry2, err := h.loadEntry(res2.key)
	if err != nil {
		t.Fatal(err)
	}
	entry2.ExpiresAt = time.Now().Add(-48 * time.Hour) // stale window is 1h in test config
	if err := h.writeEntry(res2.key, entry2); err != nil {
		t.Fatal(err)
	}
	if err := h.Collect(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.loadEntry(res2.key); err == nil {
		t.Fatal("entry expired beyond stale window should be collected")
	}
	fmt.Sprintf("%d", up.calls.Load()) // keep upstream referenced
}
