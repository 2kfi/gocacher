package aptcache

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestHEADUsesCachedObject(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, "cached-package")
		}
	}))
	defer upstream.Close()
	h := newTestHandler(t, testConfig(upstream.URL))
	urlPath := "/apt/mirror.example.test/debian/pool/main/a/app.deb"

	warm := get(t, h, urlPath, nil)
	if warm.Code != http.StatusOK {
		t.Fatalf("GET status = %d", warm.Code)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodHead, "http://cache.example.test"+urlPath, nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("HEAD status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Length") != "14" {
		t.Fatalf("HEAD Content-Length = %q, want 14", rec.Header().Get("Content-Length"))
	}
	if calls.Load() != 1 {
		t.Fatalf("HEAD caused an upstream request: calls=%d", calls.Load())
	}
}

func TestGarbageCollectionEnforcesSizeLimit(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "larger-than-cap")
	}))
	defer upstream.Close()
	cfg := testConfig(upstream.URL)
	cfg.MaxCacheSize = 4
	h := newTestHandler(t, cfg)
	rec := get(t, h, "/apt/mirror.example.test/debian/pool/main/a/app.deb", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("download status = %d", rec.Code)
	}
	if err := h.Collect(); err != nil {
		t.Fatal(err)
	}
	metas, _ := filepath.Glob(filepath.Join(cfg.CacheDir, "*.meta"))
	bodies, _ := filepath.Glob(filepath.Join(cfg.CacheDir, "*.body"))
	if len(metas) != 0 || len(bodies) != 0 {
		t.Fatalf("GC retained oversized cache object: meta=%d body=%d", len(metas), len(bodies))
	}
}

func TestGarbageCollectionExpiresMetadata(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "signed")
	}))
	defer upstream.Close()
	cfg := testConfig(upstream.URL)
	cfg.MetadataTTL = time.Millisecond
	cfg.MetadataStaleIfError = 0
	h := newTestHandler(t, cfg)
	rec := get(t, h, "/apt/mirror.example.test/debian/dists/stable/InRelease", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("download status = %d", rec.Code)
	}
	time.Sleep(5 * time.Millisecond)
	if err := h.Collect(); err != nil {
		t.Fatal(err)
	}
	metas, _ := filepath.Glob(filepath.Join(cfg.CacheDir, "*.meta"))
	bodies, _ := filepath.Glob(filepath.Join(cfg.CacheDir, "*.body"))
	if len(metas) != 0 || len(bodies) != 0 {
		t.Fatalf("GC retained expired metadata: meta=%d body=%d", len(metas), len(bodies))
	}
}
