// Package gamecdn implements a native, disk-backed pull-through cache for
// game CDN downloads, inspired by the behavior (not the code) of LanCache.
//
// Clients reach the handler in one of two ways on the gateway's single
// port: by Host header (transparent mode: the CDN hostname resolves to this
// gateway, mirroring LanCache's DNS model) or under the configured prefix
// as /gamecdn/{cdn-host}/{path} (explicit mode, useful without DNS control).
// Only operator-configured domains are ever proxied; the requested host is
// an allowlist key, never an arbitrary proxy destination.
package gamecdn

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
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
	"strconv"
	"strings"
	"sync"
	"time"
)

// Query modes for cache-key construction.
const (
	QueryInclude = "include"
	QueryExclude = "exclude"
)

// Domain is one allowlisted CDN domain rule.
type Domain struct {
	// Host is a hostname suffix rule: "example.com" matches example.com and
	// any subdomain; "*.example.com" matches subdomains only.
	Host string
	// Upstreams are ordered failover origins (scheme://host[:port]).
	// Empty means https://<requested host>.
	Upstreams []string
	// Namespace overrides the cache-key namespace. The default is the
	// requested host, which isolates entries per host. Setting the same
	// namespace on several domains deliberately allows cross-host reuse;
	// only do this when the hosts serve identical bytes for identical paths.
	Namespace string
	// QueryMode overrides Config.QueryMode for this domain.
	QueryMode string
	// TTL overrides Config.TTL for this domain. Zero means Config.TTL.
	TTL time.Duration
}

// Config describes the game CDN domains and local cache policy.
type Config struct {
	Prefix           string
	CacheDir         string
	MaxCacheSize     int64
	MaxObjectSize    int64 // 0 = unlimited
	TTL              time.Duration
	StaleIfError     time.Duration
	UpstreamTimeout  time.Duration
	DialTimeout      time.Duration
	MaxRetries       int
	GCInterval       time.Duration
	AllowPrivate     bool // allow loopback/private upstream addresses (tests, LAN mirrors)
	QueryMode        string
	StripQueryParams []string
	PurgeToken       string
	Domains          []Domain
}

type cachedObject struct {
	key          string `json:"-"`
	Host         string
	Namespace    string
	Path         string
	ContentType  string
	ETag         string
	LastModified string
	CacheControl string
	Size         int64
	SHA256       string
	FetchedAt    time.Time
	ExpiresAt    time.Time
}

type domainRule struct {
	pattern   string // normalized, without "*."
	subOnly   bool
	upstreams []*url.URL // nil = https://<requested host>
	namespace string
	queryMode string
	ttl       time.Duration
}

type resolved struct {
	rule        *domainRule
	host        string // canonical requested host (no port, lowercase)
	upstreamURL *url.URL
	path        string // cleaned decoded path
	rawQuery    string
	namespace   string
	key         string
}

// Handler is a disk-backed pull-through cache for allowlisted CDN domains.
type Handler struct {
	cfg      Config
	rules    []domainRule
	client   *http.Client
	strip    map[string]bool
	flights  map[string]chan struct{}
	flightMu sync.Mutex

	gcMu  sync.Mutex
	pinMu sync.Mutex
	pins  map[string]int
}

// New validates configuration and creates a game CDN handler.
func New(cfg Config) (*Handler, error) {
	if cfg.Prefix == "" {
		cfg.Prefix = "/gamecdn/"
	}
	if cfg.QueryMode == "" {
		cfg.QueryMode = QueryInclude
	}
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	h := &Handler{
		cfg:     cfg,
		flights: make(map[string]chan struct{}),
		pins:    make(map[string]int),
		strip:   make(map[string]bool, len(cfg.StripQueryParams)),
	}
	for _, name := range cfg.StripQueryParams {
		h.strip[strings.ToLower(name)] = true
	}
	for _, d := range cfg.Domains {
		rule := domainRule{
			subOnly:   strings.HasPrefix(d.Host, "*."),
			namespace: d.Namespace,
			queryMode: d.QueryMode,
			ttl:       d.TTL,
		}
		rule.pattern = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(d.Host, "*."), "."))
		for _, raw := range d.Upstreams {
			u, _ := url.Parse(raw)
			rule.upstreams = append(rule.upstreams, u)
		}
		h.rules = append(h.rules, rule)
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
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many upstream redirects")
			}
			// Game CDNs routinely redirect to other CDN hosts (often with
			// signed URLs). Follow http(s) redirects anywhere the dialer
			// permits; the final 200 is stored under the original key.
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("redirect to non-HTTP(S) URL %q", req.URL.Scheme)
			}
			return nil
		},
	}
	for _, dir := range []string{cfg.CacheDir, h.objectsDir(), h.tmpDir()} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("create game CDN cache directory: %w", err)
		}
	}
	if err := h.cleanTemps(); err != nil {
		return nil, fmt.Errorf("clean abandoned downloads: %w", err)
	}
	if err := h.Collect(); err != nil {
		return nil, fmt.Errorf("initialize game CDN cache collection: %w", err)
	}
	return h, nil
}

func validateConfig(cfg Config) error {
	if !strings.HasPrefix(cfg.Prefix, "/") || !strings.HasSuffix(cfg.Prefix, "/") ||
		strings.Contains(cfg.Prefix, "//") || strings.ContainsAny(cfg.Prefix, "\\?#%\x00") {
		return errors.New("game_cdn prefix must be a clean absolute path ending in /")
	}
	if cfg.CacheDir == "" || !filepath.IsAbs(cfg.CacheDir) {
		return errors.New("game_cdn cache_dir must be an absolute path")
	}
	if cfg.MaxCacheSize <= 0 {
		return errors.New("game_cdn max_cache_size must be greater than zero")
	}
	if cfg.MaxObjectSize < 0 {
		return errors.New("game_cdn max_object_size must not be negative")
	}
	if cfg.TTL <= 0 {
		return errors.New("game_cdn ttl must be greater than zero")
	}
	if cfg.StaleIfError < 0 {
		return errors.New("game_cdn stale_if_error must not be negative")
	}
	if cfg.UpstreamTimeout <= 0 || cfg.DialTimeout <= 0 || cfg.GCInterval <= 0 {
		return errors.New("game_cdn upstream_timeout, dial_timeout and gc_interval must be greater than zero")
	}
	if cfg.MaxRetries < 0 || cfg.MaxRetries > 5 {
		return errors.New("game_cdn max_retries must be between 0 and 5")
	}
	if cfg.QueryMode != QueryInclude && cfg.QueryMode != QueryExclude {
		return errors.New("game_cdn query_mode must be \"include\" or \"exclude\"")
	}
	for _, name := range cfg.StripQueryParams {
		if name == "" || strings.ContainsAny(name, " \t&=%") {
			return fmt.Errorf("game_cdn strip_query_params contains invalid parameter name %q", name)
		}
	}
	if len(cfg.Domains) == 0 {
		return errors.New("game_cdn domains must contain at least one configured domain")
	}
	for _, d := range cfg.Domains {
		pattern := strings.TrimSuffix(strings.TrimPrefix(strings.ToLower(d.Host), "*."), ".")
		if !validHostname(pattern) {
			return fmt.Errorf("game_cdn domain host %q is not a valid hostname pattern", d.Host)
		}
		if d.Namespace != "" && !validNamespace(d.Namespace) {
			return fmt.Errorf("game_cdn domain %q has invalid cache_namespace %q", d.Host, d.Namespace)
		}
		if d.QueryMode != "" && d.QueryMode != QueryInclude && d.QueryMode != QueryExclude {
			return fmt.Errorf("game_cdn domain %q query_mode must be \"include\" or \"exclude\"", d.Host)
		}
		if d.TTL < 0 {
			return fmt.Errorf("game_cdn domain %q ttl must not be negative", d.Host)
		}
		for _, raw := range d.Upstreams {
			u, err := url.Parse(raw)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
				u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
				return fmt.Errorf("game_cdn domain %q has invalid upstream origin %q", d.Host, raw)
			}
			if !cfg.AllowPrivate && !safeHost(u.Hostname()) {
				return fmt.Errorf("game_cdn domain %q upstream %q is a prohibited local or private host", d.Host, u.Hostname())
			}
		}
	}
	return nil
}

func validNamespace(ns string) bool {
	if ns == "" || len(ns) > 64 {
		return false
	}
	for _, r := range ns {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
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

func publicIP(ip net.IP) bool {
	return ip != nil && ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() &&
		!ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast() && !ip.IsMulticast() && !ip.IsUnspecified()
}

func safeHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return publicIP(ip)
	}
	return strings.Contains(host, ".")
}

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
		if !h.cfg.AllowPrivate && !publicIP(candidate.IP) {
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
	return nil, fmt.Errorf("game CDN upstream host %q has no permitted IP addresses", host)
}

// Ready verifies the cache directory is writable (exposed as /healthz/gamecdn).
func (h *Handler) Ready() error {
	if h == nil || len(h.rules) == 0 {
		return errors.New("game CDN cache is not configured")
	}
	if err := os.MkdirAll(h.cfg.CacheDir, 0o750); err != nil {
		return err
	}
	f, err := os.CreateTemp(h.cfg.CacheDir, ".ready-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write([]byte("ready")); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func (h *Handler) objectsDir() string { return filepath.Join(h.cfg.CacheDir, "objects") }
func (h *Handler) tmpDir() string     { return filepath.Join(h.cfg.CacheDir, "tmp") }

func (h *Handler) blobPath(key string) string {
	return filepath.Join(h.objectsDir(), key[:2], key+".blob")
}
func (h *Handler) metaPath(key string) string {
	return filepath.Join(h.objectsDir(), key[:2], key+".json")
}

func (h *Handler) cleanTemps() error {
	files, err := filepath.Glob(filepath.Join(h.tmpDir(), "*"))
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// normalizeHost strips any port and trailing dot, lowercases.
func normalizeHost(hostport string) string {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return host
}

func (r *domainRule) matches(host string) bool {
	if r.subOnly {
		return host != r.pattern && strings.HasSuffix(host, "."+r.pattern)
	}
	return host == r.pattern || strings.HasSuffix(host, "."+r.pattern)
}

func (h *Handler) matchRule(host string) *domainRule {
	host = normalizeHost(host)
	for i := range h.rules {
		if h.rules[i].matches(host) {
			return &h.rules[i]
		}
	}
	return nil
}

// MatchHost reports whether host (with optional port) is an allowlisted
// game CDN domain. Used by the gateway for transparent Host routing.
func (h *Handler) MatchHost(host string) bool { return h.matchRule(host) != nil }

// resolve determines the domain rule, upstream URL, namespace and cache key.
// Prefix mode: {prefix}{host}[:{port}]/{path}; otherwise Host-header mode.
func (h *Handler) resolve(r *http.Request) (*resolved, error) {
	escaped := r.URL.EscapedPath()
	var hostport, reqPath string
	if strings.HasPrefix(escaped, h.cfg.Prefix) {
		rest := strings.TrimPrefix(escaped, h.cfg.Prefix)
		seg, tail, _ := strings.Cut(rest, "/")
		unescaped, err := url.PathUnescape(seg)
		if err != nil || unescaped == "" {
			return nil, errors.New("invalid game CDN host in path")
		}
		hostport = normalizeHost(unescaped)
		reqPath = "/" + tail
	} else {
		hostport = normalizeHost(r.Host)
		reqPath = escaped
	}
	decoded, err := url.PathUnescape(reqPath)
	if err != nil {
		return nil, errors.New("invalid path encoding")
	}
	if decoded == "" {
		decoded = "/"
	}
	cleaned := path.Clean(decoded)
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	rule := h.matchRule(hostport)
	if rule == nil {
		return nil, fmt.Errorf("host %q is not a configured game CDN domain", hostport)
	}
	mode := rule.queryMode
	if mode == "" {
		mode = h.cfg.QueryMode
	}
	namespace := rule.namespace
	if namespace == "" {
		namespace = hostport
	}
	key := h.cacheKey(namespace, cleaned, r.URL.Query(), mode)
	upstream := h.upstreamURL(rule, hostport, cleaned, r.URL.RawQuery)
	return &resolved{
		rule: rule, host: hostport, upstreamURL: upstream,
		path: cleaned, rawQuery: r.URL.RawQuery, namespace: namespace, key: key,
	}, nil
}

func (h *Handler) upstreamURL(rule *domainRule, hostport, cleanedPath, rawQuery string) *url.URL {
	upstreamPath := (&url.URL{Path: cleanedPath}).EscapedPath()
	if len(rule.upstreams) > 0 {
		u := *rule.upstreams[0]
		u.Path = upstreamPath
		u.RawPath = ""
		u.RawQuery = rawQuery
		return &u
	}
	return &url.URL{Scheme: "https", Host: hostport, Path: cleanedPath, RawQuery: rawQuery}
}

func (h *Handler) cacheKey(namespace, cleanedPath string, query url.Values, mode string) string {
	queryPart := ""
	if mode == QueryInclude {
		filtered := make(url.Values, len(query))
		for name, values := range query {
			if h.strip[strings.ToLower(name)] {
				continue
			}
			filtered[name] = values
		}
		queryPart = filtered.Encode() // sorted by key: deterministic
	}
	sum := sha256.Sum256([]byte(namespace + "\x00" + cleanedPath + "\x00" + queryPart))
	return hex.EncodeToString(sum[:])
}

// ServeHTTP serves GET/HEAD (and token-gated DELETE purge) for configured domains.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	res, err := h.resolve(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodDelete:
		h.servePurge(w, r, res)
	case http.MethodGet, http.MethodHead:
		if requestNoStore(r) {
			h.serveBypass(w, r, res)
			return
		}
		h.serveObject(w, r, res)
	default:
		w.Header().Set("Allow", "GET, HEAD, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (h *Handler) servePurge(w http.ResponseWriter, r *http.Request, res *resolved) {
	if h.cfg.PurgeToken == "" {
		http.Error(w, "purge is disabled (set GOCACHE_GAMECDN_PURGE_TOKEN)", http.StatusForbidden)
		return
	}
	got := r.Header.Get("X-Gocache-Purge-Token")
	if subtle.ConstantTimeCompare([]byte(got), []byte(h.cfg.PurgeToken)) != 1 {
		http.Error(w, "invalid purge token", http.StatusForbidden)
		return
	}
	_ = h.deleteEntry(res.key)
	w.WriteHeader(http.StatusNoContent)
}

func parseCacheControl(value string) map[string]string {
	dirs := make(map[string]string)
	for _, part := range strings.Split(value, ",") {
		name, val, _ := strings.Cut(strings.TrimSpace(part), "=")
		dirs[strings.ToLower(strings.TrimSpace(name))] = strings.Trim(strings.TrimSpace(val), `"`)
	}
	return dirs
}

func hasDirective(header http.Header, wanted string) bool {
	for _, value := range header.Values("Cache-Control") {
		if _, ok := parseCacheControl(value)[wanted]; ok {
			return true
		}
	}
	return false
}

func requestNoStore(r *http.Request) bool { return hasDirective(r.Header, "no-store") }

func requestForcesRevalidation(r *http.Request) bool {
	return hasDirective(r.Header, "no-cache") || strings.EqualFold(strings.TrimSpace(r.Header.Get("Pragma")), "no-cache")
}

// effectiveTTL returns storeability and lifetime. Honors no-store/private
// (not stored), no-cache (stored, expires immediately), s-maxage/max-age
// and Expires when present, capped at the configured domain TTL.
func effectiveTTL(header http.Header, fallback time.Duration) (time.Duration, bool) {
	for _, v := range header.Values("Cache-Control") {
		dirs := parseCacheControl(v)
		if _, ok := dirs["no-store"]; ok {
			return 0, false
		}
		if _, ok := dirs["private"]; ok {
			return 0, false
		}
		if _, ok := dirs["no-cache"]; ok {
			return 0, true
		}
		for _, name := range []string{"s-maxage", "max-age"} {
			if raw, ok := dirs[name]; ok {
				if secs, err := strconv.Atoi(raw); err == nil && secs >= 0 {
					ttl := time.Duration(secs) * time.Second
					if ttl > fallback {
						ttl = fallback
					}
					return ttl, true
				}
			}
		}
	}
	if exp := header.Get("Expires"); exp != "" {
		if t, err := http.ParseTime(exp); err == nil {
			ttl := time.Until(t)
			if ttl < 0 {
				ttl = 0
			}
			if ttl > fallback {
				ttl = fallback
			}
			return ttl, true
		}
	}
	return fallback, true
}

func responseCacheable(resp *http.Response) bool {
	if resp.StatusCode != http.StatusOK {
		return false
	}
	if v := strings.TrimSpace(resp.Header.Get("Vary")); v == "*" || v != "" {
		return false // we do not key by varied request headers
	}
	if len(resp.Header.Values("Set-Cookie")) > 0 {
		return false
	}
	return true
}

func (h *Handler) serveObject(w http.ResponseWriter, r *http.Request, res *resolved) {
	entry, unpin := h.pinEntry(res.key)
	force := requestForcesRevalidation(r) || (entry != nil && entryNeedsRevalidation(entry))
	if entry != nil && time.Now().Before(entry.ExpiresAt) && !force {
		h.serveFile(w, r, entry, "HIT", false, unpin)
		return
	}
	release, leader := h.acquire(res.key)
	if !leader {
		unpin()
		select {
		case <-release:
			h.serveObject(w, r, res)
		case <-r.Context().Done():
			http.Error(w, "request canceled", http.StatusRequestTimeout)
		}
		return
	}
	defer h.release(res.key, release)

	// Double-check after acquiring leadership: a prior flight may have filled it.
	current, unpinCurrent := h.pinEntry(res.key)
	unpin()
	entry = current
	force = requestForcesRevalidation(r) || (entry != nil && entryNeedsRevalidation(entry))
	if entry != nil && time.Now().Before(entry.ExpiresAt) && !force {
		h.serveFile(w, r, entry, "HIT", false, unpinCurrent)
		return
	}

	// Detached context: one client disconnecting must not abort the shared fill.
	ctx := context.WithoutCancel(r.Context())
	resp, err := h.fetch(ctx, res, entry)
	if err != nil {
		if entry != nil && !force && h.mayServeStale(entry, time.Now()) {
			h.serveFile(w, r, entry, "STALE", true, unpinCurrent)
			return
		}
		unpinCurrent()
		http.Error(w, "game CDN upstream unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified && entry != nil {
		ttl, _ := effectiveTTL(resp.Header, h.domainTTL(res.rule))
		h.mergeValidators(entry, resp.Header)
		now := time.Now()
		entry.FetchedAt = now
		entry.ExpiresAt = now.Add(ttl)
		writeErr := h.writeEntry(res.key, entry)
		if writeErr != nil {
			unpinCurrent()
			http.Error(w, "cached object disappeared during revalidation", http.StatusBadGateway)
			return
		}
		h.serveFile(w, r, entry, "REVALIDATED", false, unpinCurrent)
		return
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		// Authoritative absence: evict any stale entry and pass status through.
		unpinCurrent()
		_ = h.deleteEntry(res.key)
		copyResponse(w, resp)
		return
	}
	if resp.StatusCode != http.StatusOK {
		unpinCurrent()
		copyResponse(w, resp)
		return
	}
	// 200: download fully to staging, then publish (or serve uncached).
	done := h.storeOrServe(w, r, res, resp, unpinCurrent)
	_ = done
}

func entryNeedsRevalidation(e *cachedObject) bool {
	dirs := parseCacheControl(e.CacheControl)
	_, noCache := dirs["no-cache"]
	_, must := dirs["must-revalidate"]
	return noCache || must
}

func (h *Handler) domainTTL(rule *domainRule) time.Duration {
	if rule != nil && rule.ttl > 0 {
		return rule.ttl
	}
	return h.cfg.TTL
}

func (h *Handler) mergeValidators(e *cachedObject, header http.Header) {
	if v := header.Get("ETag"); v != "" {
		e.ETag = v
	}
	if v := header.Get("Last-Modified"); v != "" {
		e.LastModified = v
	}
	if v := header.Get("Cache-Control"); v != "" {
		e.CacheControl = v
	}
	if v := header.Get("Content-Type"); v != "" {
		e.ContentType = v
	}
}

func (h *Handler) mayServeStale(e *cachedObject, now time.Time) bool {
	if h.cfg.StaleIfError <= 0 {
		return false
	}
	return now.Before(e.ExpiresAt.Add(h.cfg.StaleIfError))
}

// fetch performs a full-object GET (client Range is intentionally not
// forwarded: a cold range downloads and caches the whole object, then
// ServeContent answers the range locally). Conditional validators are
// added when a stale entry exists.
func (h *Handler) fetch(ctx context.Context, res *resolved, stale *cachedObject) (*http.Response, error) {
	upstreams := res.rule.upstreams
	if len(upstreams) == 0 {
		upstreams = []*url.URL{{Scheme: "https", Host: res.host}}
	}
	var lastErr error
	for _, origin := range upstreams {
		u := *origin
		escapedPath := (&url.URL{Path: res.path}).EscapedPath()
		u.Path = escapedPath
		u.RawPath = ""
		u.RawQuery = res.rawQuery
		for attempt := 0; attempt <= h.cfg.MaxRetries; attempt++ {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("User-Agent", "gocache-gamecdn/1.0")
			req.Header.Set("Accept-Encoding", "identity")
			req.Header.Set("Accept", "*/*")
			if stale != nil {
				if stale.ETag != "" {
					req.Header.Set("If-None-Match", stale.ETag)
				} else if stale.LastModified != "" {
					req.Header.Set("If-Modified-Since", stale.LastModified)
				}
			}
			resp, reqErr := h.client.Do(req)
			if reqErr != nil {
				lastErr = reqErr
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
		lastErr = errors.New("all configured game CDN upstreams failed")
	}
	return nil, lastErr
}

// serveBypass streams a request no-store response directly, forwarding
// Range/If-Range. Nothing is read from or written to the cache.
func (h *Handler) serveBypass(w http.ResponseWriter, r *http.Request, res *resolved) {
	ctx := context.WithoutCancel(r.Context())
	upstreams := res.rule.upstreams
	if len(upstreams) == 0 {
		upstreams = []*url.URL{{Scheme: "https", Host: res.host}}
	}
	origin := upstreams[0]
	u := *origin
	u.Path = (&url.URL{Path: res.path}).EscapedPath()
	u.RawPath = ""
	u.RawQuery = res.rawQuery
	req, err := http.NewRequestWithContext(ctx, r.Method, u.String(), nil)
	if err != nil {
		http.Error(w, "invalid upstream request", http.StatusBadGateway)
		return
	}
	req.Header.Set("User-Agent", "gocache-gamecdn/1.0")
	req.Header.Set("Accept-Encoding", "identity")
	for _, name := range []string{"Range", "If-Range"} {
		if v := r.Header.Get(name); v != "" {
			req.Header.Set(name, v)
		}
	}
	resp, err := h.client.Do(req)
	if err != nil {
		http.Error(w, "game CDN upstream unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	w.Header().Set("X-Gocache-Cache", "BYPASS")
	copyResponse(w, resp)
}

// storeOrServe downloads resp to staging, publishes it when cacheable, and
// serves the client from the published object (MISS) or staging (BYPASS).
func (h *Handler) storeOrServe(w http.ResponseWriter, r *http.Request, res *resolved, resp *http.Response, unpin func()) bool {
	ttl, ttlOK := effectiveTTL(resp.Header, h.domainTTL(res.rule))
	cacheable := ttlOK && responseCacheable(resp) &&
		(h.cfg.MaxObjectSize == 0 || resp.ContentLength < 0 || resp.ContentLength <= h.cfg.MaxObjectSize)

	tmpFile, err := os.CreateTemp(h.tmpDir(), "download-*")
	if err != nil {
		unpin()
		http.Error(w, "game CDN upstream unavailable", http.StatusBadGateway)
		return false
	}
	tmpName := tmpFile.Name()
	committed := false
	defer func() {
		_ = tmpFile.Close()
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()

	hasher := sha256.New()
	var written int64
	buf := make([]byte, 256*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if _, werr := tmpFile.Write(chunk); werr != nil {
				unpin()
				http.Error(w, "game CDN upstream unavailable", http.StatusBadGateway)
				return false
			}
			_, _ = hasher.Write(chunk)
			written += int64(n)
			if cacheable && h.cfg.MaxObjectSize > 0 && written > h.cfg.MaxObjectSize {
				cacheable = false // oversized: serve from staging, do not store
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			unpin()
			http.Error(w, "game CDN upstream unavailable", http.StatusBadGateway)
			return false
		}
	}
	if resp.ContentLength >= 0 && written != resp.ContentLength {
		unpin()
		http.Error(w, "truncated upstream response", http.StatusBadGateway)
		return false
	}
	if err := tmpFile.Sync(); err != nil {
		unpin()
		http.Error(w, "game CDN upstream unavailable", http.StatusBadGateway)
		return false
	}
	if err := tmpFile.Close(); err != nil {
		unpin()
		http.Error(w, "game CDN upstream unavailable", http.StatusBadGateway)
		return false
	}

	now := time.Now()
	if cacheable {
		entry := &cachedObject{
			Host: res.host, Namespace: res.namespace, Path: res.path,
			ContentType: resp.Header.Get("Content-Type"), ETag: resp.Header.Get("ETag"),
			LastModified: resp.Header.Get("Last-Modified"), CacheControl: resp.Header.Get("Cache-Control"),
			Size: written, SHA256: hex.EncodeToString(hasher.Sum(nil)),
			FetchedAt: now, ExpiresAt: now.Add(ttl),
		}
		unpin()
		h.gcMu.Lock()
		if err := os.MkdirAll(filepath.Dir(h.blobPath(res.key)), 0o750); err == nil {
			err = os.Rename(tmpName, h.blobPath(res.key))
			if err == nil {
				committed = true
				err = h.writeEntryLocked(res.key, entry)
			}
		}
		h.gcMu.Unlock()
		if committed {
			pinned, release := h.pinEntry(res.key)
			if pinned != nil {
				h.serveFile(w, r, pinned, "MISS", false, release)
				return true
			}
			// Fall through to staging serve (file was renamed; reopen blob).
			h.serveBlobPath(w, r, h.blobPath(res.key), entry, "MISS", false)
			return true
		}
		// Publishing failed (e.g. concurrent purge): serve from the blob if present.
		if _, err := os.Stat(h.blobPath(res.key)); err == nil {
			h.serveBlobPath(w, r, h.blobPath(res.key), entry, "MISS", false)
			return true
		}
	}

	// Uncacheable: serve from staging without storing.
	unpin()
	f, err := os.Open(tmpName)
	if err != nil {
		http.Error(w, "game CDN upstream unavailable", http.StatusBadGateway)
		return false
	}
	defer f.Close()
	entry := &cachedObject{
		Host: res.host, Namespace: res.namespace, Path: res.path,
		ContentType: resp.Header.Get("Content-Type"), ETag: resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"), Size: written, FetchedAt: now,
	}
	w.Header().Set("X-Gocache-Cache", "BYPASS")
	serveContent(w, r, entry, f, written)
	return true
}

func serveContent(w http.ResponseWriter, r *http.Request, entry *cachedObject, f *os.File, size int64) {
	if entry.ContentType != "" {
		w.Header().Set("Content-Type", entry.ContentType)
	}
	if entry.ETag != "" {
		w.Header().Set("ETag", entry.ETag)
	}
	if entry.LastModified != "" {
		w.Header().Set("Last-Modified", entry.LastModified)
	}
	name := path.Base(entry.Path)
	http.ServeContent(w, r, name, entry.FetchedAt, io.NewSectionReader(f, 0, size))
}

func (h *Handler) serveFile(w http.ResponseWriter, r *http.Request, entry *cachedObject, state string, stale bool, unpin func()) {
	serveFileByKey(h, w, r, entry, state, stale, unpin)
}

// serveBlobPath serves a committed blob directly (used if pinning races).
func (h *Handler) serveBlobPath(w http.ResponseWriter, r *http.Request, blob string, entry *cachedObject, state string, stale bool) {
	f, err := os.Open(blob)
	if err != nil {
		http.Error(w, "cached object unavailable", http.StatusBadGateway)
		return
	}
	defer f.Close()
	h.decorate(w, entry, state, stale)
	serveContent(w, r, entry, f, entry.Size)
}

func serveFileByKey(h *Handler, w http.ResponseWriter, r *http.Request, entry *cachedObject, state string, stale bool, unpin func()) {
	defer unpin()
	if entry == nil {
		http.Error(w, "cached object unavailable", http.StatusBadGateway)
		return
	}
	f, err := os.Open(h.blobPath(entry.key))
	if err != nil {
		http.Error(w, "cached object unavailable", http.StatusBadGateway)
		return
	}
	defer f.Close()
	h.touch(entry.key)
	h.decorate(w, entry, state, stale)
	serveContent(w, r, entry, f, entry.Size)
}

func (h *Handler) decorate(w http.ResponseWriter, entry *cachedObject, state string, stale bool) {
	w.Header().Set("X-Gocache-Cache", state)
	if age := int64(time.Since(entry.FetchedAt).Seconds()); age > 0 {
		w.Header().Set("Age", strconv.FormatInt(age, 10))
	}
	if stale {
		w.Header().Set("Warning", `110 - "Response is Stale"`)
	}
}

func (h *Handler) touch(key string) {
	now := time.Now()
	_ = os.Chtimes(h.blobPath(key), now, now)
}

func copyResponse(w http.ResponseWriter, resp *http.Response) {
	for name, values := range resp.Header {
		if isHopHeader(name) {
			continue
		}
		for _, v := range values {
			w.Header().Add(name, v)
		}
	}
	if w.Header().Get("X-Gocache-Cache") == "" && resp.Request != nil {
		// leave unset for pure passthrough of non-200 statuses
	}
	w.WriteHeader(resp.StatusCode)
	if resp.Body != nil {
		_, _ = io.Copy(w, resp.Body)
	}
}

func isHopHeader(name string) bool {
	switch strings.ToLower(name) {
	case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
		"te", "trailer", "transfer-encoding", "upgrade":
		return true
	}
	return false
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

func (h *Handler) pinEntry(key string) (*cachedObject, func()) {
	h.gcMu.Lock()
	entry, err := h.loadEntry(key)
	if err == nil && entry != nil {
		h.pinMu.Lock()
		h.pins[key]++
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
			if h.pins[key] <= 1 {
				delete(h.pins, key)
			} else {
				h.pins[key]--
			}
			h.pinMu.Unlock()
		})
	}
}

func (h *Handler) isPinned(key string) bool {
	h.pinMu.Lock()
	defer h.pinMu.Unlock()
	return h.pins[key] > 0
}

func (h *Handler) loadEntry(key string) (*cachedObject, error) {
	data, err := os.ReadFile(h.metaPath(key))
	if err != nil {
		return nil, err
	}
	var e cachedObject
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, err
	}
	e.key = key
	if _, err := os.Stat(h.blobPath(key)); err != nil {
		return nil, err
	}
	return &e, nil
}

func (h *Handler) writeEntry(key string, e *cachedObject) error {
	h.gcMu.Lock()
	defer h.gcMu.Unlock()
	return h.writeEntryLocked(key, e)
}

func (h *Handler) writeEntryLocked(key string, e *cachedObject) error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	dir := filepath.Dir(h.metaPath(key))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".meta-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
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
	return os.Rename(tmpName, h.metaPath(key))
}

func (h *Handler) deleteEntry(key string) error {
	h.gcMu.Lock()
	defer h.gcMu.Unlock()
	_ = os.Remove(h.blobPath(key))
	_ = os.Remove(h.metaPath(key))
	return nil
}

// Collect removes expired entries (past TTL + stale window), orphan files,
// then evicts least-recently-used objects until the cache is within budget.
func (h *Handler) Collect() error {
	h.gcMu.Lock()
	defer h.gcMu.Unlock()
	type item struct {
		key    string
		size   int64
		mtime  time.Time
		expire time.Time
	}
	var items []item
	seen := make(map[string]bool)
	now := time.Now()
	var firstErr error
	note := func(err error) {
		if firstErr == nil && err != nil {
			firstErr = err
		}
	}
	// Walk metadata files.
	metaFiles, _ := filepath.Glob(filepath.Join(h.objectsDir(), "*", "*.json"))
	for _, mf := range metaFiles {
		key := strings.TrimSuffix(filepath.Base(mf), ".json")
		if len(key) != 64 {
			note(os.Remove(mf))
			continue
		}
		seen[key] = true
		data, err := os.ReadFile(mf)
		if err != nil {
			continue
		}
		var e cachedObject
		if json.Unmarshal(data, &e) != nil {
			note(os.Remove(mf))
			note(os.Remove(h.blobPath(key)))
			continue
		}
		blob := h.blobPath(key)
		info, err := os.Stat(blob)
		if err != nil {
			note(os.Remove(mf)) // orphan metadata
			continue
		}
		if !h.isPinned(key) && now.After(e.ExpiresAt.Add(h.cfg.StaleIfError)) {
			note(os.Remove(blob))
			note(os.Remove(mf))
			continue
		}
		items = append(items, item{key: key, size: info.Size(), mtime: info.ModTime(), expire: e.ExpiresAt})
	}
	// Orphan blobs (no metadata) are useless and removed.
	blobFiles, _ := filepath.Glob(filepath.Join(h.objectsDir(), "*", "*.blob"))
	for _, bf := range blobFiles {
		key := strings.TrimSuffix(filepath.Base(bf), ".blob")
		if !seen[key] {
			note(os.Remove(bf))
		}
	}
	if h.cfg.MaxCacheSize > 0 {
		var total int64
		for _, it := range items {
			total += it.size
		}
		if total > h.cfg.MaxCacheSize {
			// Oldest access (blob mtime) first.
			for i := 0; i < len(items); i++ {
				for j := i + 1; j < len(items); j++ {
					if items[j].mtime.Before(items[i].mtime) {
						items[i], items[j] = items[j], items[i]
					}
				}
			}
			for _, it := range items {
				if total <= h.cfg.MaxCacheSize {
					break
				}
				if h.isPinned(it.key) {
					continue
				}
				note(os.Remove(h.blobPath(it.key)))
				note(os.Remove(h.metaPath(it.key)))
				total -= it.size
			}
		}
	}
	return firstErr
}

// RunGC collects periodically until ctx is done.
func (h *Handler) RunGC(ctx context.Context) {
	ticker := time.NewTicker(h.cfg.GCInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := h.Collect(); err != nil {
				_ = err // best effort; surfaced on next explicit Collect
			}
		}
	}
}
