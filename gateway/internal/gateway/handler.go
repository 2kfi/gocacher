// Package gateway dispatches public requests to the unified cache handlers.
package gateway

import (
	"net/http"
	"strings"
)

type Routes struct {
	OCI           http.Handler
	Pacman        http.Handler
	APT           http.Handler
	PyPI          http.Handler
	DevPI         http.Handler // Native search handler mounted at the legacy /devpi/ prefix.
	CacheAPI      http.Handler
	GameCDN       http.Handler
	APTPrefix     string
	PyPIPrefix    string
	DevPIPrefix   string
	GameCDNPrefix string
	// GameCDNHostMatch, when set, enables transparent Host-header routing
	// to GameCDN for allowlisted game CDN domains.
	GameCDNHostMatch func(host string) bool
}

type Handler struct{ routes Routes }

func New(routes Routes) *Handler { return &Handler{routes: routes} }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	if path == "/healthz" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if path == "/healthz/apt" {
		ready, ok := h.routes.APT.(interface{ Ready() error })
		if !ok || ready == nil {
			http.Error(w, "APT cache is disabled", http.StatusServiceUnavailable)
			return
		}
		if err := ready.Ready(); err != nil {
			http.Error(w, "APT cache is not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if path == "/api/v1/cache/prefetch" && h.routes.CacheAPI != nil {
		h.routes.CacheAPI.ServeHTTP(w, r)
		return
	}
	if path == "/healthz/gamecdn" {
		ready, ok := h.routes.GameCDN.(interface{ Ready() error })
		if !ok || ready == nil {
			http.Error(w, "game CDN cache is disabled", http.StatusServiceUnavailable)
			return
		}
		if err := ready.Ready(); err != nil {
			http.Error(w, "game CDN cache is not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// Transparent mode: requests whose Host is an allowlisted game CDN
	// domain belong to the game CDN cache regardless of path. Health and
	// the prefetch API above take precedence.
	if h.routes.GameCDN != nil && h.routes.GameCDNHostMatch != nil && h.routes.GameCDNHostMatch(r.Host) {
		h.routes.GameCDN.ServeHTTP(w, r)
		return
	}
	switch {
	case path == "/v2" || strings.HasPrefix(path, "/v2/"):
		if h.routes.OCI != nil {
			h.routes.OCI.ServeHTTP(w, r)
			return
		}
	case strings.HasPrefix(path, "/pacman/repos/"):
		if h.routes.Pacman != nil {
			h.routes.Pacman.ServeHTTP(w, r)
			return
		}
	case h.routes.GameCDN != nil && h.routes.GameCDNPrefix != "" && strings.HasPrefix(path, h.routes.GameCDNPrefix):
		h.routes.GameCDN.ServeHTTP(w, r)
		return
	case h.routes.APT != nil && h.routes.APTPrefix != "" && strings.HasPrefix(path, h.routes.APTPrefix):
		h.routes.APT.ServeHTTP(w, r)
		return
	case h.routes.PyPI != nil && h.routes.PyPIPrefix != "" && strings.HasPrefix(path, h.routes.PyPIPrefix):
		h.routes.PyPI.ServeHTTP(w, r)
		return
	case h.routes.DevPI != nil && h.routes.DevPIPrefix != "" && strings.HasPrefix(path, h.routes.DevPIPrefix):
		h.routes.DevPI.ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}
