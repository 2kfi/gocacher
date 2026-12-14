// Package cacheapi exposes an authenticated API for resolving packages and
// warming the same on-disk caches used by ordinary clients.
package cacheapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/arkan/regproxy/gateway/internal/config"
	"github.com/arkan/regproxy/internal/auth"
	ociconfig "github.com/arkan/regproxy/internal/config"
)

const (
	prefetchPath        = "/api/v1/cache/prefetch"
	maxRequest          = 1 << 20
	maxDependencyCount  = 512
)

// Config wires the resolver to the actual cache handlers. Requests cannot
// select arbitrary upstream URLs; all routing remains operator-configured.
type Config struct {
	Auth         *auth.Authenticator
	OCI          http.Handler
	OCIConfig    ociconfig.Config
	APT          http.Handler
	APTConfig    config.APT
	APTPrefix    string
	Pacman       http.Handler
	PacmanConfig config.Pacman
	PyPI         http.Handler
	PyPIPrefix   string
}

// Request describes one prefetch operation.
type Request struct {
	Ecosystem      string   `json:"ecosystem"`
	Packages       []string `json:"packages"`
	Dependencies   *bool    `json:"dependencies,omitempty"`
	Architecture   string   `json:"architecture,omitempty"`
	Suite          string   `json:"suite,omitempty"`
	Components     []string `json:"components,omitempty"`
	Mirror         string   `json:"mirror,omitempty"`
	RepositoryPath string   `json:"repository_path,omitempty"`
	Repository     string   `json:"repository,omitempty"`
	Repositories   []string `json:"repositories,omitempty"`
	Platform       string   `json:"platform,omitempty"`
}

// Result summarizes the resolved cache operation. BytesFetched includes bytes
// returned by the cache handlers, whether they came from disk or upstream.
type Result struct {
	Ecosystem              string   `json:"ecosystem"`
	Requested              []string `json:"requested"`
	Resolved               []string `json:"resolved"`
	ObjectsFetched         int      `json:"objects_fetched"`
	BytesFetched           int64    `json:"bytes_fetched"`
	UnresolvedDependencies []string `json:"unresolved_dependencies,omitempty"`
}

type responseWriter struct {
	header    http.Header
	status    int
	body      bytes.Buffer
	limit     int64
	written   int64
	truncated bool
}

func newResponseWriter(limit int64) *responseWriter {
	return &responseWriter{header: make(http.Header), limit: limit}
}

func (w *responseWriter) Header() http.Header { return w.header }

func (w *responseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *responseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.written += int64(len(p))
	if w.limit > 0 {
		remaining := w.limit - int64(w.body.Len())
		if remaining > 0 {
			n := len(p)
			if int64(n) > remaining {
				n = int(remaining)
				w.truncated = true
			}
			_, _ = w.body.Write(p[:n])
		} else if len(p) > 0 {
			w.truncated = true
		}
	}
	return len(p), nil
}

type Handler struct{ cfg Config }

func New(cfg Config) http.Handler { return &Handler{cfg: cfg} }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != prefetchPath {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.cfg.Auth == nil || !h.cfg.Auth.AuthorizeWrite(w, r) {
		return
	}
	if mediaType := strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]); mediaType != "" && mediaType != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequest+1))
	if err != nil || len(body) > maxRequest {
		http.Error(w, "request body is invalid or too large", http.StatusRequestEntityTooLarge)
		return
	}
	var request Request
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		http.Error(w, "invalid request JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := ensureJSONEOF(decoder); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(request.Packages) == 0 || len(request.Packages) > 100 {
		http.Error(w, "packages must contain between 1 and 100 entries", http.StatusBadRequest)
		return
	}
	for _, name := range request.Packages {
		if strings.TrimSpace(name) == "" || len(name) > 512 {
			http.Error(w, "package names must be non-empty and no longer than 512 characters", http.StatusBadRequest)
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Hour)
	defer cancel()

	var result Result
	switch request.Ecosystem {
	case "apt":
		result, err = h.prefetchAPT(ctx, request)
	case "pacman":
		result, err = h.prefetchPacman(ctx, request)
	case "pip":
		result, err = h.prefetchPip(ctx, request)
	case "oci":
		result, err = h.prefetchOCI(ctx, request)
	default:
		http.Error(w, "ecosystem must be one of: apt, pacman, pip, oci", http.StatusBadRequest)
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "partial_result": result})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func ensureJSONEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return errors.New("request must contain exactly one JSON object")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (r Request) includeDependencies() bool {
	return r.Dependencies == nil || *r.Dependencies
}

func callHandler(ctx context.Context, handler http.Handler, method, rawPath string, headers http.Header, bodyLimit int64) (*responseWriter, error) {
	if handler == nil {
		return nil, errors.New("requested cache backend is disabled")
	}
	u, err := url.Parse(rawPath)
	if err != nil || !strings.HasPrefix(u.Path, "/") {
		return nil, fmt.Errorf("invalid internal cache path %q", rawPath)
	}
	request := (&http.Request{
		Method: method, URL: u, Header: headers.Clone(), Body: http.NoBody,
		Host: "gocahcer.internal",
	}).WithContext(ctx)
	writer := newResponseWriter(bodyLimit)
	handler.ServeHTTP(writer, request)
	if writer.status == 0 {
		writer.status = http.StatusOK
	}
	return writer, nil
}

func fetchMetadata(ctx context.Context, handler http.Handler, route string, headers http.Header, limit int64) ([]byte, error) {
	response, err := callHandler(ctx, handler, http.MethodGet, route, headers, limit)
	if err != nil {
		return nil, err
	}
	if response.status < 200 || response.status >= 300 {
		message := strings.TrimSpace(response.body.String())
		if message == "" {
			message = http.StatusText(response.status)
		}
		return nil, fmt.Errorf("cache metadata request %s returned HTTP %d: %s", route, response.status, message)
	}
	if response.truncated {
		return nil, fmt.Errorf("metadata response %s exceeded the %d-byte limit", route, limit)
	}
	return response.body.Bytes(), nil
}

func fetchArtifact(ctx context.Context, handler http.Handler, route string, headers http.Header) (int64, error) {
	response, err := callHandler(ctx, handler, http.MethodGet, route, headers, 0)
	if err != nil {
		return 0, err
	}
	if response.status < 200 || response.status >= 300 {
		return 0, fmt.Errorf("cache artifact request %s returned HTTP %d", route, response.status)
	}
	return response.written, nil
}

func cleanRelativePath(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\\\x00%?#:") {
		return "", errors.New("path must be a clean relative path")
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." {
			return "", errors.New("path contains an invalid segment")
		}
	}
	return value, nil
}

func validToken(value string) bool {
	if value == "" || value == "." || value == ".." {
		return false
	}
	for _, r := range value {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '+' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func containsString(values []string, candidate string) bool {
	for _, value := range values {
		if value == candidate {
			return true
		}
	}
	return false
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}
