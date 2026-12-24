package gateway

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDispatchesConfiguredBackends(t *testing.T) {
	makeHandler := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Backend", name)
			w.WriteHeader(http.StatusNoContent)
		})
	}
	h := New(Routes{
		OCI:         makeHandler("oci"),
		Pacman:      makeHandler("pacman"),
		APT:         makeHandler("apt"),
		PyPI:        makeHandler("pypi"),
		DevPI:       makeHandler("devpi"),
		APTPrefix:   "/apt/",
		PyPIPrefix:  "/root/pypi/",
		DevPIPrefix: "/devpi/",
	})

	tests := []struct {
		path string
		want string
	}{
		{"/v2/", "oci"},
		{"/pacman/repos/x86_64/core/core.db", "pacman"},
		{"/apt/deb.debian.org/debian/dists/stable/InRelease", "apt"},
		{"/root/pypi/+simple/example/", "pypi"},
		{"/devpi/+search", "devpi"},
		{"/devpi/+static-1.0/app.js", "devpi"},
	}
	for _, test := range tests {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://cache"+test.path, nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Errorf("%s: status = %d, want 204", test.path, rec.Code)
		}
		if got := rec.Header().Get("X-Backend"); got != test.want {
			t.Errorf("%s: backend = %q, want %q", test.path, got, test.want)
		}
	}
}

func TestDisabledPackageBackendsReturnNotFound(t *testing.T) {
	h := New(Routes{
		OCI:    http.NotFoundHandler(),
		Pacman: http.NotFoundHandler(),
	})
	for _, path := range []string{
		"/apt/deb.debian.org/debian/dists/stable/InRelease",
		"/root/pypi/+simple/example/",
		"/devpi/+search",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://cache"+path, nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", path, rec.Code)
		}
	}
}

type aptReadyHandler struct {
	err error
}

func (h aptReadyHandler) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (h aptReadyHandler) Ready() error { return h.err }

func TestAPTReadinessEndpoint(t *testing.T) {
	for _, test := range []struct {
		name    string
		handler http.Handler
		want    int
	}{
		{name: "ready", handler: aptReadyHandler{}, want: http.StatusNoContent},
		{name: "not ready", handler: aptReadyHandler{err: errors.New("cache directory unavailable")}, want: http.StatusServiceUnavailable},
		{name: "disabled", handler: nil, want: http.StatusServiceUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := New(Routes{APT: test.handler})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://cache/healthz/apt", nil))
			if rec.Code != test.want {
				t.Fatalf("status = %d, want %d", rec.Code, test.want)
			}
		})
	}
}
func TestGameCDNDispatchAndHealth(t *testing.T) {
	makeHandler := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Backend", name)
			w.WriteHeader(http.StatusNoContent)
		})
	}
	game := makeHandler("gamecdn")
	h := New(Routes{
		OCI: makeHandler("oci"), Pacman: makeHandler("pacman"), APT: makeHandler("apt"),
		PyPI: makeHandler("pypi"), DevPI: makeHandler("devpi"),
		GameCDN: game, GameCDNPrefix: "/gamecdn/",
		GameCDNHostMatch: func(host string) bool { return host == "cdn.example.test" },
	})
	for _, test := range []struct{ name, target, host, want string }{
		{"prefix", "http://cache/gamecdn/cdn.example.test/file.bin", "cache", "gamecdn"},
		{"host-mode", "http://cdn.example.test/launcher/file.bin", "cdn.example.test", "gamecdn"},
		{"oci-still-wins", "http://cache/v2/", "cache", "oci"},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, test.target, nil)
		req.Host = test.host
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("X-Backend"); got != test.want {
			t.Fatalf("%s: backend=%q want %q", test.name, got, test.want)
		}
	}
	// health
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://cache/healthz/gamecdn", nil))
	if rec.Code != http.StatusServiceUnavailable { // no Ready() impl on plain handler
		t.Fatalf("healthz/gamecdn without Ready: %d", rec.Code)
	}
	h2 := New(Routes{GameCDN: aptReadyHandler{}})
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://cache/healthz/gamecdn", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("healthz/gamecdn ready: %d", rec.Code)
	}
}
