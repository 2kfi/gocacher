// Package pacman implements a native, filesystem-backed Arch Linux repository
// pull-through cache for the unified gocache gateway.
package pacman

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/arkan/regproxy/gateway/internal/config"
)

const maxErrorBody = 1 << 20

type Handler struct {
	cfg            config.Pacman
	architectures  map[string]config.Architecture
	repositories   map[string]config.Repository
	cache          *diskCache
	client         *http.Client
	metadataTTL    time.Duration
	packageTTL     time.Duration
	gcInterval     time.Duration
	requestTimeout time.Duration
	retries        int

	allowedOrigins map[string]struct{}
	flightMu       sync.Mutex
	flights        map[string]*flight
}

type flight struct {
	done   chan struct{}
	result fetchResult
}

type fetchResult struct {
	err      error
	status   int
	headers  http.Header
	body     []byte
	upstream string
}

type route struct {
	arch     string
	repo     string
	filename string
	key      string
	id       string
}

// New creates a native Pacman cache handler. All upstream origins are derived
// exclusively from the configured architecture mirror lists.
func New(cfg config.Pacman) (*Handler, error) {
	if len(cfg.Architectures) == 0 || len(cfg.Repositories) == 0 {
		return nil, errors.New("pacman architectures and repositories must be configured")
	}
	metadataTTL, err := durationOr(cfg.MetadataTTL, 5*time.Minute)
	if err != nil {
		return nil, fmt.Errorf("pacman.metadata_ttl: %w", err)
	}
	packageTTL, err := durationOr(cfg.PackageTTL, 30*24*time.Hour)
	if err != nil {
		return nil, fmt.Errorf("pacman.package_ttl: %w", err)
	}
	gcInterval, err := durationOr(cfg.GCInterval, 30*time.Minute)
	if err != nil {
		return nil, fmt.Errorf("pacman.gc_interval: %w", err)
	}
	requestTimeout, err := durationOr(cfg.RequestTimeout, time.Hour)
	if err != nil {
		return nil, fmt.Errorf("pacman.request_timeout: %w", err)
	}
	dialTimeout, err := durationOr(cfg.DialTimeout, 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("pacman.dial_timeout: %w", err)
	}
	headerTimeout, err := durationOr(cfg.ResponseHeaderTimeout, 30*time.Second)
	if err != nil {
		return nil, fmt.Errorf("pacman.response_header_timeout: %w", err)
	}
	if cfg.Retries < 0 || cfg.Retries > 10 {
		return nil, errors.New("pacman.retries must be between 0 and 10")
	}
	cache, err := newDiskCache(cfg.CacheDir, cfg.MaxCacheSize)
	if err != nil {
		return nil, err
	}

	allowed := make(map[string]struct{})
	for arch, architecture := range cfg.Architectures {
		if !validName(arch) {
			return nil, fmt.Errorf("invalid pacman architecture name %q", arch)
		}
		if len(architecture.Mirrors) == 0 {
			return nil, fmt.Errorf("pacman architecture %q has no mirrors", arch)
		}
		for _, raw := range architecture.Mirrors {
			u, parseErr := url.Parse(raw)
			if parseErr != nil || (u.Scheme != "http" && u.Scheme != "https") ||
				u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				return nil, fmt.Errorf("invalid Pacman mirror URL %q", raw)
			}
			allowed[origin(u)] = struct{}{}
		}
		for repo, upstreamPath := range architecture.Paths {
			if !validName(repo) {
				return nil, fmt.Errorf("invalid Pacman repository name %q", repo)
			}
			if err := validateUpstreamPath(upstreamPath); err != nil {
				return nil, fmt.Errorf("pacman architecture %q repository %q: %w", arch, repo, err)
			}
		}
	}
	for repo, repository := range cfg.Repositories {
		if !validName(repo) || len(repository.Architectures) == 0 {
			return nil, fmt.Errorf("invalid or empty pacman repository configuration %q", repo)
		}
		for _, arch := range repository.Architectures {
			a, ok := cfg.Architectures[arch]
			if !ok || a.Paths[repo] == "" {
				return nil, fmt.Errorf("pacman repository %q is not available for architecture %q", repo, arch)
			}
		}
	}

	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     true,
	}
	h := &Handler{
		cfg: cfg, architectures: cfg.Architectures, repositories: cfg.Repositories,
		cache: cache, metadataTTL: metadataTTL, packageTTL: packageTTL,
		gcInterval: gcInterval, requestTimeout: requestTimeout, retries: cfg.Retries,
		allowedOrigins: allowed, flights: make(map[string]*flight),
	}
	h.client = &http.Client{
		Transport: transport,
		Timeout:   requestTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many upstream redirects")
			}
			if req.URL.User != nil {
				return errors.New("upstream redirects containing URL credentials are rejected")
			}
			if _, ok := h.allowedOrigins[origin(req.URL)]; !ok {
				return fmt.Errorf("upstream redirect to unconfigured origin %q rejected", origin(req.URL))
			}
			return nil
		},
	}
	return h, nil
}

func origin(u *url.URL) string {
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

func durationOr(value string, fallback time.Duration) (time.Duration, error) {
	if strings.TrimSpace(value) == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("must be a positive Go duration, got %q", value)
	}
	return d, nil
}

func validName(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.') {
			return false
		}
	}
	return value != "." && value != ".."
}

func validateUpstreamPath(value string) error {
	if value == "" || strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\\\x00%?#") {
		return errors.New("upstream path must be a clean relative path")
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("invalid upstream path segment %q", segment)
		}
	}
	return nil
}

// ServeHTTP handles public /pacman/repos/{arch}/{repo}/{artifact} requests.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.RawQuery != "" {
		http.Error(w, "query strings are not supported for Pacman artifacts", http.StatusBadRequest)
		return
	}
	rt, err := h.parseRoute(r.URL.EscapedPath())
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	meta, exists := h.readCache(rt.id)
	if exists && time.Since(meta.FetchedAt) < h.ttl(meta) {
		if h.serveCached(w, r, rt, "HIT") {
			return
		}
		exists = false
	}
	if exists && r.Header.Get("Range") != "" && meta.Package {
		// Versioned package archives and their detached signatures are immutable.
		// A stale copy remains safe to use while a mirror is unavailable.
		if h.serveCached(w, r, rt, "STALE") {
			return
		}
	}

	if r.Method == http.MethodHead {
		h.serveHead(w, r, rt, meta, exists)
		return
	}
	if r.Header.Get("Range") != "" && !exists {
		h.serveDirect(w, r, rt, nil)
		return
	}

	result := h.fetchDeduplicated(r.Context(), rt, meta, exists)
	if result.err != nil || result.status != 0 {
		if exists && meta.Package && staleFallbackAllowed(result) {
			if h.serveCached(w, r, rt, "STALE") {
				return
			}
		}
		if result.status != 0 {
			writeUpstreamResult(w, r, result)
			return
		}
		writeFetchError(w, result.err)
		return
	}
	if !h.serveCached(w, r, rt, "MISS") {
		http.Error(w, "upstream artifact was not committed to cache", http.StatusBadGateway)
	}
}

func (h *Handler) parseRoute(escapedPath string) (route, error) {
	const prefix = "/pacman/repos/"
	if !strings.HasPrefix(escapedPath, prefix) {
		return route{}, errors.New("not a Pacman repository path")
	}
	parts := strings.Split(strings.TrimPrefix(escapedPath, prefix), "/")
	if len(parts) < 3 {
		return route{}, errors.New("Pacman repository path is incomplete")
	}
	arch, err := decodeSegment(parts[0])
	if err != nil {
		return route{}, err
	}
	repo, err := decodeSegment(parts[1])
	if err != nil {
		return route{}, err
	}
	architecture, ok := h.architectures[arch]
	if !ok {
		return route{}, errors.New("unsupported architecture")
	}
	repository, ok := h.repositories[repo]
	if !ok || !contains(repository.Architectures, arch) {
		return route{}, errors.New("unsupported repository")
	}
	if architecture.Paths[repo] == "" {
		return route{}, errors.New("repository is not configured for architecture")
	}
	filenameParts := make([]string, 0, len(parts)-2)
	for _, part := range parts[2:] {
		decoded, decodeErr := decodeSegment(part)
		if decodeErr != nil {
			return route{}, decodeErr
		}
		if decoded == "" || decoded == "." || decoded == ".." {
			return route{}, errors.New("invalid artifact path segment")
		}
		filenameParts = append(filenameParts, decoded)
	}
	filename := strings.Join(filenameParts, "/")
	key := arch + "/" + repo + "/" + filename
	return route{arch: arch, repo: repo, filename: filename, key: key, id: cacheID(key)}, nil
}

func decodeSegment(segment string) (string, error) {
	decoded, err := url.PathUnescape(segment)
	if err != nil {
		return "", errors.New("invalid escaped path")
	}
	if decoded == "" || strings.ContainsAny(decoded, "/\\\x00%") {
		return "", errors.New("encoded path separators, percent escapes, and null bytes are not allowed")
	}
	for _, r := range decoded {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("control characters are not allowed in artifact paths")
		}
	}
	return decoded, nil
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func (h *Handler) ttl(meta *cacheMetadata) time.Duration {
	if meta.Package {
		return h.packageTTL
	}
	return h.metadataTTL
}

func (h *Handler) readCache(id string) (*cacheMetadata, bool) {
	file, meta, err := h.cache.open(id)
	if err != nil {
		return nil, false
	}
	_ = file.Close()
	return meta, true
}

func (h *Handler) serveCached(w http.ResponseWriter, r *http.Request, rt route, cacheStatus string) bool {
	file, meta, err := h.cache.open(rt.id)
	if err != nil {
		return false
	}
	defer file.Close()
	w.Header().Set("X-Gocache-Cache", cacheStatus)
	if meta.Upstream != "" {
		w.Header().Set("X-Gocache-Upstream", meta.Upstream)
	}
	if meta.ETag != "" {
		w.Header().Set("ETag", meta.ETag)
	}
	modTime := parseHeaderTime(meta.LastModified, time.Time{})
	if !modTime.IsZero() {
		w.Header().Set("Last-Modified", modTime.UTC().Format(http.TimeFormat))
	}
	if meta.ContentType != "" {
		w.Header().Set("Content-Type", meta.ContentType)
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	if matchesETag(r.Header.Get("If-None-Match"), meta.ETag) {
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	http.ServeContent(w, r, path.Base(rt.filename), modTime, file)
	return true
}

func matchesETag(header, etag string) bool {
	if header == "" || etag == "" {
		return false
	}
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" {
			return true
		}
		candidate = strings.TrimPrefix(candidate, "W/")
		current := strings.TrimPrefix(etag, "W/")
		if candidate == current {
			return true
		}
	}
	return false
}

func (h *Handler) fetchDeduplicated(ctx context.Context, rt route, old *cacheMetadata, exists bool) fetchResult {
	h.flightMu.Lock()
	if running, ok := h.flights[rt.id]; ok {
		h.flightMu.Unlock()
		select {
		case <-ctx.Done():
			return fetchResult{err: ctx.Err()}
		case <-running.done:
			return running.result
		}
	}
	running := &flight{done: make(chan struct{})}
	h.flights[rt.id] = running
	h.flightMu.Unlock()

	running.result = h.fetchToCache(ctx, rt, old, exists)
	h.flightMu.Lock()
	delete(h.flights, rt.id)
	close(running.done)
	h.flightMu.Unlock()
	return running.result
}

func (h *Handler) fetchToCache(ctx context.Context, rt route, old *cacheMetadata, exists bool) fetchResult {
	architecture := h.architectures[rt.arch]
	upstreamPath := architecture.Paths[rt.repo]
	var last fetchResult
	for _, rawMirror := range architecture.Mirrors {
		for attempt := 0; attempt <= h.retries; attempt++ {
			requestCtx, cancel := context.WithTimeout(ctx, h.requestTimeout)
			target, err := mirrorURL(rawMirror, upstreamPath, rt.filename)
			if err != nil {
				cancel()
				return fetchResult{err: err}
			}
			req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, target, nil)
			if err != nil {
				cancel()
				return fetchResult{err: err}
			}
			req.Header.Set("Accept-Encoding", "identity")
			if exists && old != nil {
				if old.ETag != "" {
					req.Header.Set("If-None-Match", old.ETag)
				}
				if old.LastModified != "" {
					req.Header.Set("If-Modified-Since", old.LastModified)
				}
			}
			resp, requestErr := h.client.Do(req)
			if requestErr != nil {
				cancel()
				last = fetchResult{err: requestErr, upstream: originFromString(rawMirror)}
				if ctx.Err() != nil {
					return last
				}
				continue
			}
			switch {
			case resp.StatusCode == http.StatusNotModified && exists && old != nil:
				_ = resp.Body.Close()
				refreshErr := h.cache.refresh(rt.id, old, resp.Header, rawMirror)
				cancel()
				if refreshErr != nil {
					return fetchResult{err: refreshErr}
				}
				return fetchResult{}
			case resp.StatusCode == http.StatusOK:
				meta, storeErr := h.cache.store(rt.id, resp.Body, resp.ContentLength, resp.Header,
					isPackageArtifact(rt.filename), rawMirror)
				_ = resp.Body.Close()
				cancel()
				if storeErr == nil && meta != nil {
					return fetchResult{}
				}
				last = fetchResult{err: storeErr, upstream: rawMirror}
				if ctx.Err() != nil {
					return last
				}
				continue
			case resp.StatusCode == http.StatusPartialContent:
				last = captureResponse(resp, rawMirror)
				cancel()
				return last
			default:
				last = captureResponse(resp, rawMirror)
				cancel()
				if retryableStatus(last.status) {
					continue
				}
				return last
			}
		}
	}
	if last.err == nil && last.status == 0 {
		last.err = errors.New("all configured Pacman mirrors failed")
	}
	return last
}

func retryableStatus(status int) bool {
	return status == http.StatusNotFound || status == http.StatusTooManyRequests || status >= 500
}

func staleFallbackAllowed(result fetchResult) bool {
	if result.err != nil {
		return true
	}
	return result.status == http.StatusNotFound || result.status == http.StatusTooManyRequests || result.status >= 500
}

func captureResponse(resp *http.Response, upstream string) fetchResult {
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	if err != nil {
		return fetchResult{err: err, upstream: upstream}
	}
	headers := resp.Header.Clone()
	if resp.ContentLength > int64(len(body)) {
		headers.Del("Content-Length")
	}
	return fetchResult{status: resp.StatusCode, headers: headers, body: body, upstream: upstream}
}

func (h *Handler) serveHead(w http.ResponseWriter, r *http.Request, rt route, old *cacheMetadata, exists bool) {
	if exists {
		architecture := h.architectures[rt.arch]
		var last fetchResult
		var lastErr error
		for _, rawMirror := range architecture.Mirrors {
			for attempt := 0; attempt <= h.retries; attempt++ {
				resp, err := h.headFromMirror(r.Context(), rawMirror, architecture.Paths[rt.repo], rt.filename, old)
				if err != nil {
					lastErr = err
					if r.Context().Err() != nil {
						break
					}
					continue
				}
				if resp.StatusCode == http.StatusNotModified {
					_ = resp.Body.Close()
					cancelHead(resp)
					if err := h.cache.refresh(rt.id, old, resp.Header, rawMirror); err != nil {
						http.Error(w, "could not update cache metadata", http.StatusInternalServerError)
						return
					}
					if h.serveCached(w, r, rt, "REVALIDATED") {
						return
					}
					break
				}
				if retryableStatus(resp.StatusCode) {
					last = captureResponse(resp, rawMirror)
					cancelHead(resp)
					continue
				}
				copyResponseHeaders(w.Header(), resp.Header)
				w.Header().Set("X-Gocache-Cache", "MISS")
				w.Header().Set("X-Gocache-Upstream", rawMirror)
				resp.Body.Close()
				cancelHead(resp)
				w.WriteHeader(resp.StatusCode)
				return
			}
		}
		if old.Package && h.serveCached(w, r, rt, "STALE") {
			return
		}
		if last.status != 0 {
			writeUpstreamResult(w, r, last)
			return
		}
		writeFetchError(w, lastErr)
		return
	}
	h.serveDirect(w, r, rt, nil)
}

func (h *Handler) headFromMirror(ctx context.Context, mirror, repoPath, filename string, old *cacheMetadata) (*http.Response, error) {
	requestCtx, cancel := context.WithTimeout(ctx, h.requestTimeout)
	target, err := mirrorURL(mirror, repoPath, filename)
	if err != nil {
		cancel()
		return nil, err
	}
	req, err := http.NewRequestWithContext(requestCtx, http.MethodHead, target, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	if old != nil {
		if old.ETag != "" {
			req.Header.Set("If-None-Match", old.ETag)
		}
		if old.LastModified != "" {
			req.Header.Set("If-Modified-Since", old.LastModified)
		}
	}
	resp, err := h.client.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	// The caller closes the body; the response's request context is canceled
	// by this explicit cancel after the HEAD body has been closed.
	resp.Request = resp.Request.WithContext(context.WithValue(resp.Request.Context(), headCancelKey{}, cancel))
	return resp, nil
}

type headCancelKey struct{}

func cancelHead(resp *http.Response) {
	if resp.Request != nil {
		if cancel, ok := resp.Request.Context().Value(headCancelKey{}).(context.CancelFunc); ok {
			cancel()
		}
	}
}

func (h *Handler) serveDirect(w http.ResponseWriter, r *http.Request, rt route, old *cacheMetadata) {
	architecture := h.architectures[rt.arch]
	var lastErr error
	var lastResult fetchResult
	for _, mirror := range architecture.Mirrors {
		for attempt := 0; attempt <= h.retries; attempt++ {
			requestCtx, cancel := context.WithTimeout(r.Context(), h.requestTimeout)
			target, err := mirrorURL(mirror, architecture.Paths[rt.repo], rt.filename)
			if err != nil {
				cancel()
				lastErr = err
				continue
			}
			req, err := http.NewRequestWithContext(requestCtx, r.Method, target, nil)
			if err != nil {
				cancel()
				lastErr = err
				continue
			}
			copyRequestHeaders(req.Header, r.Header)
			req.Header.Set("Accept-Encoding", "identity")
			if old != nil && r.Header.Get("Range") == "" {
				if old.ETag != "" {
					req.Header.Set("If-None-Match", old.ETag)
				}
				if old.LastModified != "" {
					req.Header.Set("If-Modified-Since", old.LastModified)
				}
			}
			resp, requestErr := h.client.Do(req)
			if requestErr != nil {
				cancel()
				lastErr = requestErr
				continue
			}
			if retryableStatus(resp.StatusCode) {
				lastResult = captureResponse(resp, mirror)
				cancel()
				continue
			}
			copyResponseHeaders(w.Header(), resp.Header)
			w.Header().Set("X-Gocache-Cache", "BYPASS")
			w.Header().Set("X-Gocache-Upstream", mirror)
			w.WriteHeader(resp.StatusCode)
			if r.Method != http.MethodHead {
				_, _ = io.Copy(w, resp.Body)
			}
			_ = resp.Body.Close()
			cancel()
			return
		}
	}
	if lastResult.status != 0 {
		writeUpstreamResult(w, r, lastResult)
		return
	}
	writeFetchError(w, lastErr)
}

func copyRequestHeaders(dst, src http.Header) {
	for _, name := range []string{"Range", "If-Range", "If-None-Match", "If-Modified-Since"} {
		if value := src.Get(name); value != "" {
			dst.Set(name, value)
		}
	}
}

func copyResponseHeaders(dst, src http.Header) {
	for key, values := range src {
		switch strings.ToLower(key) {
		case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
			"te", "trailer", "transfer-encoding", "upgrade":
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

func writeUpstreamResult(w http.ResponseWriter, r *http.Request, result fetchResult) {
	copyResponseHeaders(w.Header(), result.headers)
	if result.upstream != "" {
		w.Header().Set("X-Gocache-Upstream", result.upstream)
	}
	w.Header().Set("X-Gocache-Cache", "BYPASS")
	w.WriteHeader(result.status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(result.body)
	}
}

func writeFetchError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		status = http.StatusGatewayTimeout
	}
	if err == nil {
		err = errors.New("upstream request failed")
	}
	http.Error(w, err.Error(), status)
}

func mirrorURL(rawMirror, repositoryPath, filename string) (string, error) {
	base, err := url.Parse(rawMirror)
	if err != nil {
		return "", err
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/" + strings.Trim(repositoryPath, "/") + "/" + strings.TrimLeft(filename, "/")
	base.RawPath = ""
	base.RawQuery = ""
	base.Fragment = ""
	return base.String(), nil
}

func originFromString(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return origin(u)
}

// RunGC periodically removes expired artifacts and enforces the configured
// maximum cache size. It exits when the supplied context is canceled.
func (h *Handler) RunGC(ctx context.Context) {
	if h.gcInterval <= 0 {
		return
	}
	ticker := time.NewTicker(h.gcInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			active := make(map[string]struct{})
			h.flightMu.Lock()
			for id := range h.flights {
				active[id] = struct{}{}
			}
			h.flightMu.Unlock()
			if err := h.cache.collect(now, h.metadataTTL, h.packageTTL, func(id string) bool {
				_, ok := active[id]
				return ok
			}); err != nil {
				slog.Warn("Pacman cache garbage collection failed", "error", err)
			}
		}
	}
}
