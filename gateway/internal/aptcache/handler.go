// Package aptcache implements a native, disk-backed APT pull-through cache.
package aptcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config describes the APT mirrors and local cache policy.
type Config struct {
	Prefix               string
	CacheDir             string
	MaxCacheSize         int64
	MetadataTTL          time.Duration
	IndexTTL             time.Duration
	PackageTTL           time.Duration
	MetadataStaleIfError time.Duration
	PackageStaleIfError  time.Duration
	UpstreamTimeout      time.Duration
	DialTimeout          time.Duration
	MaxRetries           int
	GCInterval           time.Duration
	Mirrors              map[string][]string
}

type cachedObject struct {
	Object      string
	Status      int
	Header      http.Header
	Size        int64
	Category    string
	StoredAt    time.Time
	ValidatedAt time.Time
	ExpiresAt   time.Time
}

type mirror struct {
	origin *url.URL
}

type Handler struct {
	cfg        Config
	mirrors    map[string][]mirror
	client     *http.Client
	allowLocal bool

	flightMu sync.Mutex
	flights  map[string]chan struct{}

	// gcMu serializes metadata publication, collection, and the short file-open
	// operation used to acquire a stable descriptor for cache hits.
	gcMu sync.Mutex

	pinMu sync.Mutex
	pins  map[string]int

	budgetMu sync.Mutex
	diskUsed int64

	tempMu      sync.Mutex
	activeTemps map[string]struct{}
}

// New validates configuration and creates an APT handler. Mirror DNS targets
// are checked again when dialing so a public hostname cannot resolve to a
// private or loopback address at request time.
func New(cfg Config) (*Handler, error) {
	return newHandler(cfg, false)
}

// newHandler's allowLocal switch is deliberately unexported and exists only
// for httptest servers in this package's tests.
func newHandler(cfg Config, allowLocal bool) (*Handler, error) {
	if cfg.Prefix == "" {
		cfg.Prefix = "/apt/"
	}
	if err := validateConfig(cfg, allowLocal); err != nil {
		return nil, err
	}
	h := &Handler{
		cfg:         cfg,
		mirrors:     make(map[string][]mirror, len(cfg.Mirrors)),
		allowLocal:  allowLocal,
		flights:     make(map[string]chan struct{}),
		pins:        make(map[string]int),
		activeTemps: make(map[string]struct{}),
	}
	for host, upstreams := range cfg.Mirrors {
		key := strings.ToLower(strings.TrimSuffix(host, "."))
		for _, raw := range upstreams {
			u, _ := url.Parse(raw)
			h.mirrors[key] = append(h.mirrors[key], mirror{origin: u})
		}
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           h.dialContext,
		TLSHandshakeTimeout:   cfg.DialTimeout,
		ResponseHeaderTimeout: cfg.UpstreamTimeout,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		DisableCompression:    true,
		ForceAttemptHTTP2:     true,
	}
	h.client = &http.Client{
		Transport: transport,
		// ResponseHeaderTimeout bounds upstream latency before headers. A total
		// client timeout would abort legitimate multi-gigabyte package transfers.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many upstream redirects")
			}
			if !h.allowedOrigin(req.URL) {
				return fmt.Errorf("redirect target %q is not a configured APT mirror", req.URL.Host)
			}
			return nil
		},
	}
	if err := os.MkdirAll(cfg.CacheDir, 0o750); err != nil {
		return nil, fmt.Errorf("create APT cache directory: %w", err)
	}
	if err := h.cleanAbandonedTemps(); err != nil {
		return nil, fmt.Errorf("clean abandoned APT downloads: %w", err)
	}
	if err := h.recountDiskUsage(); err != nil {
		return nil, fmt.Errorf("inspect APT cache usage: %w", err)
	}
	if err := h.Collect(); err != nil {
		return nil, fmt.Errorf("initialize APT cache collection: %w", err)
	}
	return h, nil
}

func validateConfig(cfg Config, allowLocal bool) error {
	if !strings.HasPrefix(cfg.Prefix, "/") || !strings.HasSuffix(cfg.Prefix, "/") ||
		strings.Contains(cfg.Prefix, "//") || strings.ContainsAny(cfg.Prefix, "\\?#%\x00") {
		return errors.New("APT prefix must be a clean absolute path ending in /")
	}
	if cfg.CacheDir == "" || !filepath.IsAbs(cfg.CacheDir) {
		return errors.New("APT cache_dir must be an absolute path")
	}
	if cfg.MaxCacheSize <= 0 {
		return errors.New("APT max_cache_size must be greater than zero")
	}
	if cfg.MetadataTTL <= 0 || cfg.IndexTTL <= 0 || cfg.PackageTTL <= 0 {
		return errors.New("APT metadata_ttl, index_ttl and package_ttl must be greater than zero")
	}
	if cfg.MetadataStaleIfError < 0 || cfg.PackageStaleIfError < 0 {
		return errors.New("APT stale-if-error durations cannot be negative")
	}
	if cfg.UpstreamTimeout <= 0 || cfg.DialTimeout <= 0 {
		return errors.New("APT upstream_timeout and dial_timeout must be greater than zero")
	}
	if cfg.MaxRetries < 0 || cfg.MaxRetries > 5 {
		return errors.New("APT max_retries must be between 0 and 5")
	}
	if cfg.GCInterval <= 0 {
		return errors.New("APT gc_interval must be greater than zero")
	}
	if len(cfg.Mirrors) == 0 {
		return errors.New("APT mirrors must contain at least one explicitly allowed upstream")
	}
	for host, origins := range cfg.Mirrors {
		if !validHostname(host) {
			return fmt.Errorf("APT mirror key %q is not a valid hostname", host)
		}
		if len(origins) == 0 {
			return fmt.Errorf("APT mirror %q has no upstream origins", host)
		}
		for _, raw := range origins {
			u, err := url.Parse(raw)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
				u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
				(u.Path != "" && u.Path != "/") {
				return fmt.Errorf("APT mirror %q has an invalid HTTP(S) origin %q", host, raw)
			}
			if !allowLocal && !safeConfiguredHost(u.Hostname()) {
				return fmt.Errorf("APT mirror %q uses a prohibited local or private upstream %q", host, u.Hostname())
			}
		}
	}
	return nil
}

func validHostname(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" || len(host) > 253 || strings.ContainsAny(host, ":%@/\\\x00") {
		return false
	}
	if net.ParseIP(host) != nil {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-') {
				return false
			}
		}
	}
	return true
}

func safeConfiguredHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") || host == "localhost" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return publicIP(ip)
	}
	return strings.Contains(host, ".")
}

func publicIP(ip net.IP) bool {
	return ip != nil && ip.IsGlobalUnicast() && !ip.IsPrivate() &&
		!ip.IsLoopback() && !ip.IsLinkLocalUnicast() &&
		!ip.IsLinkLocalMulticast() && !ip.IsMulticast() && !ip.IsUnspecified()
}


// idleTimeoutConn applies an inactivity timeout to each upstream socket read.
// Unlike http.Client.Timeout, it does not impose a maximum total download time.
type idleTimeoutConn struct {
	net.Conn
	timeout time.Duration
}

func (c *idleTimeoutConn) Read(p []byte) (int, error) {
	if c.timeout > 0 {
		_ = c.Conn.SetReadDeadline(time.Now().Add(c.timeout))
	}
	return c.Conn.Read(p)
}

func (h *Handler) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: h.cfg.DialTimeout, KeepAlive: 30 * time.Second}
	var lastErr error
	for _, candidate := range ips {
		if !h.allowLocal && !publicIP(candidate.IP) {
			continue
		}
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(candidate.IP.String(), port))
		if dialErr == nil {
			return &idleTimeoutConn{Conn: conn, timeout: h.cfg.UpstreamTimeout}, nil
		}
		lastErr = dialErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("APT upstream host %q has no permitted IP addresses", host)
}

func (h *Handler) allowedOrigin(target *url.URL) bool {
	if target == nil || target.User != nil || target.Host == "" ||
		(target.Scheme != "http" && target.Scheme != "https") {
		return false
	}
	for _, configured := range h.mirrors {
		for _, candidate := range configured {
			if strings.EqualFold(candidate.origin.Scheme, target.Scheme) &&
				strings.EqualFold(candidate.origin.Host, target.Host) {
				return true
			}
		}
	}
	return false
}

// cleanAbandonedTemps removes temp files left by a previous process. This is
// called once before the handler begins serving requests.
func (h *Handler) cleanAbandonedTemps() error {
	for _, pattern := range []string{".apt-download-*", ".apt-metadata-*"} {
		files, err := filepath.Glob(filepath.Join(h.cfg.CacheDir, pattern))
		if err != nil {
			return err
		}
		for _, file := range files {
			if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func (h *Handler) recountDiskUsage() error {
	files, err := filepath.Glob(filepath.Join(h.cfg.CacheDir, "*.body"))
	if err != nil {
		return err
	}
	var used int64
	for _, file := range files {
		info, err := os.Stat(file)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		if info.Mode().IsRegular() {
			used += info.Size()
		}
	}
	h.budgetMu.Lock()
	h.diskUsed = used
	h.budgetMu.Unlock()
	return nil
}

// reserveDisk reserves cache space before writing each chunk. Active staging
// files and completed objects share one hard disk budget.
func (h *Handler) reserveDisk(n int64) bool {
	if n <= 0 || n > h.cfg.MaxCacheSize {
		return false
	}
	h.budgetMu.Lock()
	defer h.budgetMu.Unlock()
	if h.diskUsed > h.cfg.MaxCacheSize-n {
		return false
	}
	h.diskUsed += n
	return true
}

func (h *Handler) releaseDisk(n int64) {
	if n <= 0 {
		return
	}
	h.budgetMu.Lock()
	h.diskUsed -= n
	if h.diskUsed < 0 {
		h.diskUsed = 0
	}
	h.budgetMu.Unlock()
}

func (h *Handler) registerTemp(name string) {
	h.tempMu.Lock()
	h.activeTemps[name] = struct{}{}
	h.tempMu.Unlock()
}

func (h *Handler) unregisterTemp(name string) {
	h.tempMu.Lock()
	delete(h.activeTemps, name)
	h.tempMu.Unlock()
}

func (h *Handler) isActiveTemp(name string) bool {
	h.tempMu.Lock()
	_, ok := h.activeTemps[name]
	h.tempMu.Unlock()
	return ok
}

// pinEntry prevents collection from unlinking an object during revalidation or
// before the request has opened its file descriptor.
func (h *Handler) pinEntry(key string) (*cachedObject, func()) {
	h.gcMu.Lock()
	entry, err := h.loadEntry(key)
	if err == nil && entry != nil {
		h.pinMu.Lock()
		h.pins[entry.Object]++
		h.pinMu.Unlock()
	}
	h.gcMu.Unlock()
	if entry == nil || err != nil {
		return nil, func() {}
	}
	var once sync.Once
	return entry, func() {
		once.Do(func() {
			h.pinMu.Lock()
			if h.pins[entry.Object] <= 1 {
				delete(h.pins, entry.Object)
			} else {
				h.pins[entry.Object]--
			}
			h.pinMu.Unlock()
		})
	}
}

func (h *Handler) isPinned(name string) bool {
	h.pinMu.Lock()
	ok := h.pins[name] > 0
	h.pinMu.Unlock()
	return ok
}

func hasDirective(header http.Header, wanted string) bool {
	for _, value := range header.Values("Cache-Control") {
		for _, directive := range strings.Split(value, ",") {
			name := strings.TrimSpace(strings.SplitN(directive, "=", 2)[0])
			if strings.EqualFold(name, wanted) {
				return true
			}
		}
	}
	return false
}

func requiresRevalidation(header http.Header) bool {
	return hasDirective(header, "no-cache") ||
		hasDirective(header, "must-revalidate") ||
		hasDirective(header, "proxy-revalidate")
}

func requestNoStore(r *http.Request) bool {
	return hasDirective(r.Header, "no-store")
}

// Ready verifies that the configured cache directory is writable. The
// gateway exposes this through /healthz/apt for its container healthcheck.
func (h *Handler) Ready() error {
	if h == nil || len(h.mirrors) == 0 {
		return errors.New("APT cache is not configured")
	}
	if err := os.MkdirAll(h.cfg.CacheDir, 0o750); err != nil {
		return err
	}
	f, err := os.CreateTemp(h.cfg.CacheDir, ".ready-*")
	if err != nil {
		return err
	}
	name := f.Name()
	if _, err = f.Write([]byte("ready")); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return err
	}
	if err = f.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Remove(name)
}

// ServeHTTP implements GET and HEAD for /apt/{mirror-host}/{repository-path}.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	host, segments, err := parsePublicPath(r.URL.EscapedPath(), h.cfg.Prefix)
	if err != nil {
		http.Error(w, "invalid APT repository path", http.StatusNotFound)
		return
	}
	origins, ok := h.mirrors[host]
	if !ok || len(origins) == 0 {
		http.Error(w, "APT mirror is not configured", http.StatusNotFound)
		return
	}
	category := classifyPath(segments)
	target := *origins[0].origin
	target.Path = "/" + strings.Join(segments, "/")
	target.RawQuery = r.URL.RawQuery
	key := cacheKey(&target)
	h.serveObject(w, r, &target, host, key, category)
}

func parsePublicPath(escapedPath, prefix string) (string, []string, error) {
	if !strings.HasPrefix(escapedPath, prefix) {
		return "", nil, errors.New("path is outside APT prefix")
	}
	remainder := strings.TrimPrefix(escapedPath, prefix)
	trailingSlash := strings.HasSuffix(remainder, "/")
	if trailingSlash {
		remainder = strings.TrimSuffix(remainder, "/")
	}
	raw := strings.Split(remainder, "/")
	if len(raw) < 2 || raw[0] == "" {
		return "", nil, errors.New("APT path must include a mirror hostname and a repository path")
	}
	host, err := url.PathUnescape(raw[0])
	if err != nil || strings.Contains(host, "%") || !validHostname(host) {
		return "", nil, errors.New("invalid APT mirror hostname")
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	segments := make([]string, 0, len(raw)-1)
	for _, part := range raw[1:] {
		if part == "" {
			return "", nil, errors.New("empty APT path segment")
		}
		decoded, decodeErr := url.PathUnescape(part)
		if decodeErr != nil || decoded == "" || decoded == "." || decoded == ".." ||
			strings.ContainsAny(decoded, "/\\\x00") || strings.Contains(decoded, "%") {
			return "", nil, errors.New("invalid APT path segment")
		}
		segments = append(segments, decoded)
	}
	if len(segments) == 0 {
		return "", nil, errors.New("APT repository path is missing")
	}
	if trailingSlash {
		segments = append(segments, "")
	}
	return host, segments, nil
}

func cacheKey(target *url.URL) string {
	sum := sha256.Sum256([]byte(target.String()))
	return hex.EncodeToString(sum[:])
}

func classifyPath(segments []string) string {
	clean := strings.TrimSuffix(strings.Join(segments, "/"), "/")
	base := strings.ToLower(path.Base(clean))
	if strings.Contains("/"+clean+"/", "/by-hash/") {
		return "index"
	}
	switch base {
	case "inrelease", "release", "release.gpg":
		return "metadata"
	}
	if strings.HasPrefix(base, "packages") || strings.HasPrefix(base, "sources") ||
		strings.HasPrefix(base, "contents") || strings.HasPrefix(base, "translation-") {
		return "index"
	}
	for _, suffix := range []string{".deb", ".udeb", ".dsc", ".tar.gz", ".tar.xz", ".tar.zst", ".diff.gz"} {
		if strings.HasSuffix(base, suffix) {
			return "package"
		}
	}
	if strings.Contains("/"+clean+"/", "/pool/") {
		return "package"
	}
	if strings.Contains("/"+clean+"/", "/dists/") {
		return "index"
	}
	return "metadata"
}

func (h *Handler) ttl(category string) time.Duration {
	switch category {
	case "index":
		return h.cfg.IndexTTL
	case "package":
		return h.cfg.PackageTTL
	default:
		return h.cfg.MetadataTTL
	}
}

func (h *Handler) staleWindow(category string) time.Duration {
	if category == "package" {
		return h.cfg.PackageStaleIfError
	}
	return h.cfg.MetadataStaleIfError
}

func (h *Handler) serveObject(w http.ResponseWriter, r *http.Request, target *url.URL, host, key, category string) {
	entry, unpin := h.pinEntry(key)
	force := requestForcesRevalidation(r) || entry != nil && requiresRevalidation(entry.Header)
	if entry != nil && time.Now().Before(entry.ExpiresAt) && !force {
		h.touch(entry)
		h.serveFile(w, r, entry, "HIT", false, unpin)
		return
	}
	if r.Method == http.MethodHead && entry == nil {
		unpin()
		resp, err := h.fetch(r, http.MethodHead, target, host, nil, false)
		if err != nil {
			http.Error(w, "APT upstream unavailable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		copyResponse(w, resp)
		return
	}

	release, leader := h.acquire(key)
	if !leader {
		unpin()
		select {
		case <-release:
			h.serveObject(w, r, target, host, key, category)
		case <-r.Context().Done():
			http.Error(w, "request canceled", http.StatusRequestTimeout)
		}
		return
	}
	defer h.release(key, release)

	current, unpinCurrent := h.pinEntry(key)
	unpin()
	entry = current
	force = requestForcesRevalidation(r) || entry != nil && requiresRevalidation(entry.Header)
	if entry != nil && time.Now().Before(entry.ExpiresAt) && !force {
		h.touch(entry)
		h.serveFile(w, r, entry, "HIT", false, unpinCurrent)
		return
	}

	stale := entry
	if requestNoStore(r) {
		stale = nil
	}
	resp, err := h.fetch(r, r.Method, target, host, stale, stale == nil)
	if err != nil {
		if stale != nil && !requestForcesRevalidation(r) && !requestNoStore(r) && h.mayServeStale(stale, time.Now()) {
			h.serveFile(w, r, stale, "STALE", true, unpinCurrent)
			return
		}
		unpinCurrent()
		http.Error(w, "APT upstream unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified && stale != nil {
		mergeHeaders(stale.Header, resp.Header)
		stale.ValidatedAt = time.Now()
		stale.ExpiresAt = stale.ValidatedAt.Add(h.ttl(stale.Category))
		h.gcMu.Lock()
		_, statErr := os.Stat(filepath.Join(h.cfg.CacheDir, stale.Object))
		writeErr := statErr
		if writeErr == nil {
			writeErr = h.writeEntry(key, stale)
		}
		h.gcMu.Unlock()
		if writeErr != nil {
			unpinCurrent()
			http.Error(w, "APT cached object disappeared during revalidation", http.StatusBadGateway)
			return
		}
		h.serveFile(w, r, stale, "REVALIDATED", false, unpinCurrent)
		return
	}

	if resp.StatusCode != http.StatusOK || r.Method == http.MethodHead ||
		!cacheable(resp) || requestNoStore(r) {
		unpinCurrent()
		copyResponse(w, resp)
		return
	}

	// The previous object is no longer needed for this response. The streaming
	// copy below writes to the client immediately while staging a bounded copy.
	unpinCurrent()
	_ = h.streamAndCache(w, key, category, resp)
}

func requestForcesRevalidation(r *http.Request) bool {
	return hasDirective(r.Header, "no-cache") || requestNoStore(r) ||
		strings.EqualFold(strings.TrimSpace(r.Header.Get("Pragma")), "no-cache")
}

func (h *Handler) acquire(key string) (chan struct{}, bool) {
	h.flightMu.Lock()
	defer h.flightMu.Unlock()
	if done, ok := h.flights[key]; ok {
		return done, false
	}
	done := make(chan struct{})
	h.flights[key] = done
	return done, true
}

func (h *Handler) release(key string, done chan struct{}) {
	h.flightMu.Lock()
	delete(h.flights, key)
	close(done)
	h.flightMu.Unlock()
}

func (h *Handler) fetch(r *http.Request, method string, target *url.URL, host string, stale *cachedObject, allowRange bool) (*http.Response, error) {
	// A request carrying no-store must not reuse a conditional validator from
	// the local cache; it is a true pass-through to the configured origin.
	if requestNoStore(r) {
		stale = nil
		allowRange = true
	}
	origins := h.mirrors[host]
	if len(origins) == 0 {
		return nil, errors.New("no configured APT upstream")
	}
	var lastErr error
	for _, origin := range origins {
		upstreamURL := *target
		upstreamURL.Scheme = origin.origin.Scheme
		upstreamURL.Host = origin.origin.Host
		for attempt := 0; attempt <= h.cfg.MaxRetries; attempt++ {
			req, err := http.NewRequestWithContext(r.Context(), method, upstreamURL.String(), nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("User-Agent", "gocache-apt/1.0")
			req.Header.Set("Accept-Encoding", "identity")
			// Do not vary upstream representations by client-controlled Accept.
			req.Header.Set("Accept", "*/*")
			if allowRange {
				if value := r.Header.Get("Range"); value != "" {
					req.Header.Set("Range", value)
				}
				if value := r.Header.Get("If-Range"); value != "" {
					req.Header.Set("If-Range", value)
				}
			}
			if stale != nil {
				if etag := stale.Header.Get("ETag"); etag != "" {
					req.Header.Set("If-None-Match", etag)
				} else if modified := stale.Header.Get("Last-Modified"); modified != "" {
					req.Header.Set("If-Modified-Since", modified)
				}
			}
			resp, requestErr := h.client.Do(req)
			if requestErr != nil {
				lastErr = requestErr
				continue
			}
			if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
				lastErr = fmt.Errorf("upstream returned HTTP %d", resp.StatusCode)
				_ = resp.Body.Close()
				continue
			}
			return resp, nil
		}
	}
	if lastErr == nil {
		lastErr = errors.New("all configured APT upstreams failed")
	}
	return nil, lastErr
}

func cacheable(resp *http.Response) bool {
	if resp.StatusCode != http.StatusOK {
		return false
	}
	cc := strings.ToLower(resp.Header.Get("Cache-Control"))
	if strings.Contains(cc, "no-store") || strings.Contains(cc, "private") {
		return false
	}
	// The URL cache key intentionally does not vary by request headers.
	// Refuse every Vary response rather than sharing representation bytes
	// across clients that may have requested different encodings or formats.
	for _, value := range resp.Header.Values("Vary") {
		if strings.TrimSpace(value) != "" {
			return false
		}
	}
	return true
}

// streamAndCache sends each upstream chunk to the client immediately while
// staging a bounded copy. Only complete HTTP 200 responses are published.
func (h *Handler) streamAndCache(w http.ResponseWriter, key, category string, resp *http.Response) error {
	if resp.ContentLength > h.cfg.MaxCacheSize {
		copyResponse(w, resp)
		return nil
	}
	tmp, err := os.CreateTemp(h.cfg.CacheDir, ".apt-download-*")
	if err != nil {
		copyResponse(w, resp)
		return err
	}
	tmpName := tmp.Name()
	h.registerTemp(tmpName)

	var staged int64
	closed := false
	committed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		h.unregisterTemp(tmpName)
		if !committed {
			_ = os.Remove(tmpName)
			h.releaseDisk(staged)
		}
	}()

	copyResponseHeaders(w, resp)
	w.Header().Set("X-Gocache-Cache", "MISS")
	w.WriteHeader(resp.StatusCode)

	buf := make([]byte, 128*1024)
	var received int64
	cacheEnabled := true
	disableCache := func() {
		if !cacheEnabled {
			return
		}
		cacheEnabled = false
		_ = tmp.Close()
		closed = true
		_ = os.Remove(tmpName)
		h.unregisterTemp(tmpName)
		h.releaseDisk(staged)
		staged = 0
	}

	for {
		nr, readErr := resp.Body.Read(buf)
		if nr > 0 {
			chunk := buf[:nr]
			if _, writeErr := w.Write(chunk); writeErr != nil {
				return writeErr
			}
			received += int64(nr)
			if cacheEnabled {
				if !h.reserveDisk(int64(nr)) {
					disableCache()
				} else {
					nw, writeErr := tmp.Write(chunk)
					if nw > 0 {
						staged += int64(nw)
					}
					if writeErr != nil || nw != nr {
						if nw < nr {
							h.releaseDisk(int64(nr - nw))
						}
						disableCache()
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return readErr
		}
	}
	if resp.ContentLength >= 0 && received != resp.ContentLength {
		return fmt.Errorf("APT object length mismatch: received %d bytes, expected %d", received, resp.ContentLength)
	}
	if !cacheEnabled {
		return nil
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		closed = true
		return err
	}
	closed = true

	now := time.Now()
	objectName := key + "." + strconv.FormatInt(now.UnixNano(), 10) + ".body"
	objectPath := filepath.Join(h.cfg.CacheDir, objectName)
	entry := &cachedObject{
		Object:      objectName,
		Status:      http.StatusOK,
		Header:      cloneHeader(resp.Header),
		Size:        received,
		Category:    category,
		StoredAt:    now,
		ValidatedAt: now,
		ExpiresAt:   now.Add(h.ttl(category)),
	}
	if entry.Header.Get("Content-Length") == "" {
		entry.Header.Set("Content-Length", strconv.FormatInt(received, 10))
	}

	h.gcMu.Lock()
	if err := os.Rename(tmpName, objectPath); err != nil {
		h.gcMu.Unlock()
		return err
	}
	if err := h.writeEntry(key, entry); err != nil {
		_ = os.Remove(objectPath)
		h.gcMu.Unlock()
		return err
	}
	h.gcMu.Unlock()
	committed = true
	return nil
}

func cloneHeader(src http.Header) http.Header {
	dst := make(http.Header)
	for name, values := range src {
		if hopByHop(name) {
			continue
		}
		dst[name] = append([]string(nil), values...)
	}
	return dst
}

func mergeHeaders(dst, src http.Header) {
	for name, values := range src {
		if hopByHop(name) || strings.EqualFold(name, "Content-Length") {
			continue
		}
		dst[name] = append([]string(nil), values...)
	}
}

func hopByHop(name string) bool {
	switch strings.ToLower(name) {
	case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
		"te", "trailer", "transfer-encoding", "upgrade":
		return true
	default:
		return false
	}
}

func (h *Handler) entryPath(key string) string {
	return filepath.Join(h.cfg.CacheDir, key+".meta")
}

func (h *Handler) loadEntry(key string) (*cachedObject, error) {
	raw, err := os.ReadFile(h.entryPath(key))
	if err != nil {
		return nil, err
	}
	var entry cachedObject
	if err := json.Unmarshal(raw, &entry); err != nil {
		_ = os.Remove(h.entryPath(key))
		return nil, err
	}
	if !strings.HasPrefix(entry.Object, key+".") || !strings.HasSuffix(entry.Object, ".body") ||
		filepath.Base(entry.Object) != entry.Object {
		_ = os.Remove(h.entryPath(key))
		return nil, errors.New("invalid APT cache object reference")
	}
	info, err := os.Stat(filepath.Join(h.cfg.CacheDir, entry.Object))
	if err != nil || !info.Mode().IsRegular() || info.Size() != entry.Size {
		_ = os.Remove(h.entryPath(key))
		return nil, errors.New("APT cache object is missing or incomplete")
	}
	return &entry, nil
}

func (h *Handler) writeEntry(key string, entry *cachedObject) error {
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(h.cfg.CacheDir, ".apt-metadata-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, h.entryPath(key))
}

func (h *Handler) touch(entry *cachedObject) {
	now := time.Now()
	_ = os.Chtimes(filepath.Join(h.cfg.CacheDir, entry.Object), now, now)
}

func (h *Handler) mayServeStale(entry *cachedObject, now time.Time) bool {
	if entry == nil || requiresRevalidation(entry.Header) {
		return false
	}
	return now.Sub(entry.ValidatedAt) <= h.ttl(entry.Category)+h.staleWindow(entry.Category)
}

func (h *Handler) serveFile(w http.ResponseWriter, r *http.Request, entry *cachedObject, state string, stale bool, releasePin func()) {
	// Open while serialized against collection, then drop the lock immediately.
	// An open file descriptor remains readable after an unlink on supported
	// container filesystems, so slow clients cannot block unrelated cache I/O.
	h.gcMu.Lock()
	file, err := os.Open(filepath.Join(h.cfg.CacheDir, entry.Object))
	h.gcMu.Unlock()
	if releasePin != nil {
		releasePin()
	}
	if err != nil {
		http.Error(w, "APT cached object unavailable", http.StatusBadGateway)
		return
	}
	defer file.Close()

	for name, values := range entry.Header {
		if hopByHop(name) || strings.EqualFold(name, "Content-Length") {
			continue
		}
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	w.Header().Set("Content-Length", strconv.FormatInt(entry.Size, 10))
	w.Header().Set("X-Gocache-Cache", state)
	age := int64(time.Since(entry.ValidatedAt).Seconds())
	if age > 0 {
		w.Header().Set("Age", strconv.FormatInt(age, 10))
	}
	if stale {
		w.Header().Set("Warning", "110 - \"Response is stale\"")
	}
	etag := entry.Header.Get("ETag")
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	if value := r.Header.Get("If-Match"); value != "" {
		matched := value == "*" || etag != "" && etagMatches(value, etag, false)
		if !matched {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
	}
	if value := r.Header.Get("If-None-Match"); value != "" {
		matched := value == "*" || etag != "" && etagMatches(value, etag, true)
		if matched {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	modTime := time.Time{}
	if value := entry.Header.Get("Last-Modified"); value != "" {
		if parsed, parseErr := http.ParseTime(value); parseErr == nil {
			modTime = parsed
		}
	}
	// ServeContent applies Last-Modified preconditions and byte ranges.
	// ETag preconditions are evaluated explicitly above.
	http.ServeContent(w, r, path.Base(r.URL.Path), modTime, file)
}

func etagMatches(header, etag string, weak bool) bool {
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || candidate == etag {
			return true
		}
		if weak {
			candidate = strings.TrimPrefix(candidate, "W/")
			actual := strings.TrimPrefix(etag, "W/")
			if candidate == actual {
				return true
			}
		}
	}
	return false
}

func copyResponseHeaders(w http.ResponseWriter, resp *http.Response) {
	for name, values := range resp.Header {
		if hopByHop(name) {
			continue
		}
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	if resp.ContentLength >= 0 && w.Header().Get("Content-Length") == "" {
		w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
}

func copyResponse(w http.ResponseWriter, resp *http.Response) {
	copyResponseHeaders(w, resp)
	w.WriteHeader(resp.StatusCode)
	if resp.Request != nil && resp.Request.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(w, resp.Body)
}

// Collect removes objects beyond their stale retention window and evicts least
// recently used objects until the configured size cap is met.
func (h *Handler) Collect() error {
	h.gcMu.Lock()
	defer h.gcMu.Unlock()

	now := time.Now()
	// Remove abandoned transfer files only after an age threshold, while
	// keeping active requests protected by the active-temp registry.
	downloads, err := filepath.Glob(filepath.Join(h.cfg.CacheDir, ".apt-download-*"))
	if err != nil {
		return err
	}
	for _, name := range downloads {
		if h.isActiveTemp(name) {
			continue
		}
		info, statErr := os.Stat(name)
		if statErr == nil && now.Sub(info.ModTime()) > time.Hour {
			if os.Remove(name) == nil {
				h.releaseDisk(info.Size())
			}
		}
	}
	metadataTemps, _ := filepath.Glob(filepath.Join(h.cfg.CacheDir, ".apt-metadata-*"))
	for _, name := range metadataTemps {
		info, statErr := os.Stat(name)
		if statErr == nil && now.Sub(info.ModTime()) > time.Hour {
			_ = os.Remove(name)
		}
	}

	entries, err := filepath.Glob(filepath.Join(h.cfg.CacheDir, "*.meta"))
	if err != nil {
		return err
	}
	type item struct {
		key   string
		entry cachedObject
		path  string
		used  time.Time
	}
	items := make([]item, 0, len(entries))
	usedObjects := make(map[string]bool)
	for _, metaPath := range entries {
		raw, readErr := os.ReadFile(metaPath)
		if readErr != nil {
			continue
		}
		var entry cachedObject
		if json.Unmarshal(raw, &entry) != nil {
			_ = os.Remove(metaPath)
			continue
		}
		key := strings.TrimSuffix(filepath.Base(metaPath), ".meta")
		if len(key) != 64 || !strings.HasPrefix(entry.Object, key+".") ||
			!strings.HasSuffix(entry.Object, ".body") || filepath.Base(entry.Object) != entry.Object {
			_ = os.Remove(metaPath)
			continue
		}
		objectPath := filepath.Join(h.cfg.CacheDir, entry.Object)
		info, statErr := os.Stat(objectPath)
		if statErr != nil || !info.Mode().IsRegular() || info.Size() != entry.Size {
			_ = os.Remove(metaPath)
			continue
		}
		pinned := h.isPinned(entry.Object)
		expired := now.After(entry.ExpiresAt.Add(h.staleWindow(entry.Category)))
		if expired && !pinned {
			_ = os.Remove(metaPath)
			if os.Remove(objectPath) == nil {
				h.releaseDisk(info.Size())
			}
			continue
		}
		usedObjects[entry.Object] = true
		items = append(items, item{key: key, entry: entry, path: objectPath, used: info.ModTime()})
	}

	// Delete orphan bodies, but never unlink a body pinned by a revalidation.
	bodies, _ := filepath.Glob(filepath.Join(h.cfg.CacheDir, "*.body"))
	for _, body := range bodies {
		name := filepath.Base(body)
		if usedObjects[name] || h.isPinned(name) {
			continue
		}
		info, statErr := os.Stat(body)
		if statErr == nil && os.Remove(body) == nil {
			h.releaseDisk(info.Size())
		}
	}

	h.budgetMu.Lock()
	overLimit := h.diskUsed > h.cfg.MaxCacheSize
	h.budgetMu.Unlock()
	if !overLimit {
		return nil
	}
	sort.Slice(items, func(i, j int) bool { return items[i].used.Before(items[j].used) })
	for _, item := range items {
		if h.isPinned(item.entry.Object) {
			continue
		}
		h.budgetMu.Lock()
		withinLimit := h.diskUsed <= h.cfg.MaxCacheSize
		h.budgetMu.Unlock()
		if withinLimit {
			break
		}
		_ = os.Remove(h.entryPath(item.key))
		if os.Remove(item.path) == nil {
			h.releaseDisk(item.entry.Size)
		}
	}
	return nil
}

// RunGC performs periodic cache collection until ctx is canceled.
func (h *Handler) RunGC(ctx context.Context) {
	ticker := time.NewTicker(h.cfg.GCInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = h.Collect()
		}
	}
}
