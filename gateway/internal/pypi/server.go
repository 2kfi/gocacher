// Package pypi implements a native, filesystem-backed PyPI mirror and package index.
package pypi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config controls the native PyPI mirror. All upstream origins are operator
// configuration; request paths can never select a host.
type Config struct {
	PublicPrefix          string
	PublicURL             string
	SearchPrefix          string
	IndexURL              string
	MetadataURL           string
	ArtifactOrigin        string
	CacheDir              string
	SearchIndexFile       string
	MaxCacheBytes         int64
	MaxArtifactBytes      int64
	IndexTTL              time.Duration
	ProjectTTL            time.Duration
	ArtifactTTL           time.Duration
	UpstreamTimeout       time.Duration
	SearchRefreshInterval time.Duration
	MetadataPerRefresh    int
	Retries               int
}

func DefaultConfig() Config {
	return Config{
		PublicPrefix: "/root/pypi/", SearchPrefix: "/devpi/",
		IndexURL: "https://pypi.org/simple/", MetadataURL: "https://pypi.org/pypi/",
		ArtifactOrigin: "https://files.pythonhosted.org",
		CacheDir:       "/var/cache/gocache/pypi", MaxCacheBytes: 20 << 30,
		MaxArtifactBytes: 8 << 30, IndexTTL: 5 * time.Minute,
		ProjectTTL: 15 * time.Minute, ArtifactTTL: 365 * 24 * time.Hour,
		UpstreamTimeout: 2 * time.Minute, SearchRefreshInterval: 6 * time.Hour,
		MetadataPerRefresh: 500, Retries: 2,
	}
}

type Server struct {
	cfg            Config
	cache          *diskCache
	indexClient    *http.Client
	metadataClient *http.Client
	artifactClient *http.Client
	indexOrigin    *url.URL
	metadataBase   *url.URL
	artifactBase   *url.URL
	search         *searchIndex
}

type simpleRoot struct {
	Meta struct {
		APIVersion string `json:"api-version"`
	} `json:"meta"`
	Projects []struct {
		Name string `json:"name"`
	} `json:"projects"`
}

type simpleDocument struct {
	Meta struct {
		APIVersion string `json:"api-version"`
	} `json:"meta"`
	Name  string            `json:"name"`
	Files []json.RawMessage `json:"files"`
}

type artifactReference struct {
	Path           string `json:"path"`
	SHA256         string `json:"sha256,omitempty"`
	MetadataSHA256 string `json:"metadata_sha256,omitempty"`
}

func New(cfg Config) (*Server, error) {
	defaults := DefaultConfig()
	if cfg.PublicPrefix == "" {
		cfg.PublicPrefix = defaults.PublicPrefix
	}
	if cfg.SearchPrefix == "" {
		cfg.SearchPrefix = defaults.SearchPrefix
	}
	if cfg.IndexURL == "" {
		cfg.IndexURL = defaults.IndexURL
	}
	if cfg.MetadataURL == "" {
		cfg.MetadataURL = defaults.MetadataURL
	}
	if cfg.ArtifactOrigin == "" {
		cfg.ArtifactOrigin = defaults.ArtifactOrigin
	}
	if cfg.CacheDir == "" {
		cfg.CacheDir = defaults.CacheDir
	}
	if cfg.SearchIndexFile == "" {
		cfg.SearchIndexFile = filepath.Join(cfg.CacheDir, "search-index.json")
	}
	if cfg.MaxCacheBytes == 0 {
		cfg.MaxCacheBytes = defaults.MaxCacheBytes
	}
	if cfg.MaxArtifactBytes == 0 {
		cfg.MaxArtifactBytes = defaults.MaxArtifactBytes
	}
	if cfg.IndexTTL <= 0 {
		cfg.IndexTTL = defaults.IndexTTL
	}
	if cfg.ProjectTTL <= 0 {
		cfg.ProjectTTL = defaults.ProjectTTL
	}
	if cfg.ArtifactTTL <= 0 {
		cfg.ArtifactTTL = defaults.ArtifactTTL
	}
	if cfg.UpstreamTimeout <= 0 {
		cfg.UpstreamTimeout = defaults.UpstreamTimeout
	}
	if cfg.SearchRefreshInterval <= 0 {
		cfg.SearchRefreshInterval = defaults.SearchRefreshInterval
	}
	if cfg.MetadataPerRefresh <= 0 {
		cfg.MetadataPerRefresh = defaults.MetadataPerRefresh
	}
	if cfg.Retries < 0 {
		return nil, errors.New("pypi retries must not be negative")
	}
	if cfg.MaxCacheBytes < 0 || cfg.MaxArtifactBytes < 0 {
		return nil, errors.New("pypi size limits must not be negative")
	}
	if err := validatePrefix(cfg.PublicPrefix); err != nil {
		return nil, fmt.Errorf("pypi public_prefix: %w", err)
	}
	if err := validatePrefix(cfg.SearchPrefix); err != nil {
		return nil, fmt.Errorf("pypi search_prefix: %w", err)
	}
	indexOrigin, err := parseBaseURL(cfg.IndexURL, true)
	if err != nil {
		return nil, fmt.Errorf("pypi index_url: %w", err)
	}
	metadataBase, err := parseBaseURL(cfg.MetadataURL, true)
	if err != nil {
		return nil, fmt.Errorf("pypi metadata_url: %w", err)
	}
	artifactBase, err := parseBaseURL(cfg.ArtifactOrigin, false)
	if err != nil {
		return nil, fmt.Errorf("pypi artifact_origin: %w", err)
	}
	if cfg.PublicURL != "" {
		public, parseErr := url.Parse(cfg.PublicURL)
		if parseErr != nil || (public.Scheme != "http" && public.Scheme != "https") ||
			public.Host == "" || public.User != nil || public.RawQuery != "" || public.Fragment != "" {
			return nil, fmt.Errorf("pypi public_url must be an absolute HTTP(S) origin: %q", cfg.PublicURL)
		}
		if public.Path != "" && public.Path != "/" {
			return nil, errors.New("pypi public_url must not contain a path; put the mount point in public_prefix")
		}
	}
	if err := os.MkdirAll(cfg.CacheDir, 0o750); err != nil {
		return nil, fmt.Errorf("create PyPI cache directory: %w", err)
	}
	cache := &diskCache{root: cfg.CacheDir, maxBytes: cfg.MaxCacheBytes, retries: cfg.Retries}
	if err := cache.ensure(); err != nil {
		return nil, err
	}
	s := &Server{
		cfg: cfg, cache: cache, indexOrigin: indexOrigin, metadataBase: metadataBase,
		artifactBase:   artifactBase,
		indexClient:    fixedOriginClient(indexOrigin, cfg.UpstreamTimeout),
		metadataClient: fixedOriginClient(metadataBase, cfg.UpstreamTimeout),
		artifactClient: fixedOriginClient(artifactBase, cfg.UpstreamTimeout),
	}
	s.search = newSearchIndex(cfg.SearchIndexFile)
	return s, nil
}

// Start runs the persistent search-index updater and cache collector until ctx ends.
func (s *Server) Start(ctx context.Context) {
	go s.refreshSearchLoop(ctx)
	go s.cache.collectLoop(ctx, time.Hour)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	escaped := r.URL.EscapedPath()
	if !strings.HasPrefix(escaped, s.cfg.PublicPrefix) {
		http.NotFound(w, r)
		return
	}
	remainder := strings.TrimPrefix(escaped, s.cfg.PublicPrefix)
	switch {
	case remainder == "+simple" || remainder == "+simple/":
		s.serveSimpleRoot(w, r)
	case strings.HasPrefix(remainder, "+simple/"):
		s.serveProjectSimple(w, r, strings.TrimPrefix(remainder, "+simple/"))
	case strings.HasPrefix(remainder, "pypi/"):
		s.serveProjectMetadata(w, r, strings.TrimPrefix(remainder, "pypi/"))
	case strings.HasPrefix(remainder, "files/"):
		s.serveArtifact(w, r, strings.TrimPrefix(remainder, "files/"))
	default:
		http.NotFound(w, r)
	}
}

// SearchHandler exposes /devpi/+search and /devpi/+search.json without devpi.
func (s *Server) serveSimpleRoot(w http.ResponseWriter, r *http.Request) {
	target := strings.TrimSuffix(s.cfg.IndexURL, "/") + "/"
	entry, err := s.cache.fetch(r.Context(), s.indexClient, "simple-root", target, s.cfg.IndexTTL, 128<<20, "")
	if err != nil {
		http.Error(w, "PyPI index is temporarily unavailable", http.StatusBadGateway)
		return
	}
	raw, err := os.ReadFile(entry.path)
	if err != nil {
		http.Error(w, "PyPI index cache is unavailable", http.StatusBadGateway)
		return
	}
	var root simpleRoot
	if err := json.Unmarshal(raw, &root); err != nil {
		http.Error(w, "upstream returned an invalid PyPI index", http.StatusBadGateway)
		return
	}
	if root.Meta.APIVersion == "" {
		root.Meta.APIVersion = "1.1"
	}
	w.Header().Set("Vary", "Accept")
	if wantsSimpleJSON(r.Header.Get("Accept")) {
		payload, marshalErr := json.Marshal(root)
		if marshalErr != nil {
			http.Error(w, "could not encode PyPI index", http.StatusInternalServerError)
			return
		}
		writeRepresentation(w, r, payload, "application/vnd.pypi.simple.v1+json", entry.modified)
		return
	}
	var body strings.Builder
	body.WriteString("<!doctype html><html><head><meta charset=\"utf-8\"><title>Simple Index</title></head><body>\n")
	for _, project := range root.Projects {
		name := html.EscapeString(project.Name)
		href := html.EscapeString(s.cfg.PublicPrefix + "+simple/" + url.PathEscape(normalizeName(project.Name)) + "/")
		fmt.Fprintf(&body, "<a href=\"%s\">%s</a><br>\n", href, name)
	}
	body.WriteString("</body></html>\n")
	writeRepresentation(w, r, []byte(body.String()), "text/html; charset=UTF-8", entry.modified)
}

func (s *Server) serveProjectSimple(w http.ResponseWriter, r *http.Request, rawName string) {
	rawName = strings.TrimSuffix(rawName, "/")
	name, err := decodeProjectPath(rawName)
	if err != nil {
		http.Error(w, "invalid project name", http.StatusBadRequest)
		return
	}
	normalized := normalizeName(name)
	if normalized == "" {
		http.Error(w, "invalid project name", http.StatusBadRequest)
		return
	}
	if !strings.HasSuffix(r.URL.EscapedPath(), "/") {
		http.Redirect(w, r, s.cfg.PublicPrefix+"+simple/"+url.PathEscape(normalized)+"/", http.StatusPermanentRedirect)
		return
	}
	target := strings.TrimSuffix(s.cfg.IndexURL, "/") + "/" + url.PathEscape(normalized) + "/"
	entry, err := s.cache.fetch(r.Context(), s.indexClient, "simple-project", target, s.cfg.ProjectTTL, 64<<20, "")
	if err != nil {
		if errors.Is(err, errUpstreamNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "PyPI project index is temporarily unavailable", http.StatusBadGateway)
		return
	}
	raw, err := os.ReadFile(entry.path)
	if err != nil {
		http.Error(w, "PyPI project cache is unavailable", http.StatusBadGateway)
		return
	}
	var doc simpleDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		http.Error(w, "upstream returned an invalid project index", http.StatusBadGateway)
		return
	}
	if doc.Meta.APIVersion == "" {
		doc.Meta.APIVersion = "1.1"
	}
	if doc.Name == "" {
		doc.Name = normalized
	}
	for i, fileRaw := range doc.Files {
		var file map[string]json.RawMessage
		if err := json.Unmarshal(fileRaw, &file); err != nil {
			http.Error(w, "upstream returned invalid distribution metadata", http.StatusBadGateway)
			return
		}
		var upstreamURL string
		if err := json.Unmarshal(file["url"], &upstreamURL); err != nil || upstreamURL == "" {
			http.Error(w, "upstream returned an invalid distribution URL", http.StatusBadGateway)
			return
		}
		local, rewriteErr := s.localFileURL(target, upstreamURL, file["hashes"], firstRaw(file, "core-metadata", "dist-info-metadata"))
		if rewriteErr != nil {
			http.Error(w, "upstream returned a distribution URL outside the configured artifact origin", http.StatusBadGateway)
			return
		}
		encoded, _ := json.Marshal(local)
		file["url"] = encoded
		doc.Files[i], _ = json.Marshal(file)
	}
	w.Header().Set("Vary", "Accept")
	if wantsSimpleJSON(r.Header.Get("Accept")) {
		payload, marshalErr := json.Marshal(doc)
		if marshalErr != nil {
			http.Error(w, "could not encode project index", http.StatusInternalServerError)
			return
		}
		writeRepresentation(w, r, payload, "application/vnd.pypi.simple.v1+json", entry.modified)
		return
	}
	payload, err := renderSimpleHTML(doc)
	if err != nil {
		http.Error(w, "could not render project index", http.StatusInternalServerError)
		return
	}
	writeRepresentation(w, r, payload, "text/html; charset=UTF-8", entry.modified)
}

func (s *Server) localFileURL(projectURL, upstream string, hashes, metadata json.RawMessage) (string, error) {
	base, err := url.Parse(projectURL)
	if err != nil {
		return "", err
	}
	ref, err := url.Parse(upstream)
	if err != nil {
		return "", err
	}
	resolved := base.ResolveReference(ref)
	if resolved.Scheme != s.artifactBase.Scheme || !strings.EqualFold(resolved.Host, s.artifactBase.Host) ||
		resolved.User != nil || resolved.RawQuery != "" || !safeArtifactPath(resolved.EscapedPath()) {
		return "", errors.New("invalid artifact origin or path")
	}
	refData := artifactReference{Path: resolved.EscapedPath()}
	var parsedHashes map[string]string
	if json.Unmarshal(hashes, &parsedHashes) == nil {
		refData.SHA256 = parsedHashes["sha256"]
	}
	if refData.SHA256 == "" && resolved.Fragment != "" {
		values, _ := url.ParseQuery(resolved.Fragment)
		refData.SHA256 = values.Get("sha256")
	}
	var coreMetadata map[string]string
	_ = json.Unmarshal(metadata, &coreMetadata)
	refData.MetadataSHA256 = coreMetadata["sha256"]
	payload, err := json.Marshal(refData)
	if err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(payload)
	local := s.cfg.PublicPrefix + "files/" + token
	if resolved.Fragment != "" {
		local += "#" + resolved.Fragment
	} else if refData.SHA256 != "" {
		local += "#sha256=" + refData.SHA256
	}
	if s.cfg.PublicURL != "" {
		local = strings.TrimSuffix(s.cfg.PublicURL, "/") + local
	}
	return local, nil
}

func (s *Server) serveProjectMetadata(w http.ResponseWriter, r *http.Request, raw string) {
	parts := strings.Split(strings.TrimSuffix(raw, "/"), "/")
	if len(parts) != 2 || parts[1] != "json" {
		http.NotFound(w, r)
		return
	}
	name, err := decodeProjectPath(parts[0])
	if err != nil {
		http.Error(w, "invalid project name", http.StatusBadRequest)
		return
	}
	target := strings.TrimSuffix(s.metadataBase.String(), "/") + "/" + url.PathEscape(normalizeName(name)) + "/json"
	entry, err := s.cache.fetch(r.Context(), s.metadataClient, "project-metadata", target, s.cfg.ProjectTTL, 32<<20, "")
	if err != nil {
		if errors.Is(err, errUpstreamNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "PyPI project metadata is temporarily unavailable", http.StatusBadGateway)
		return
	}
	serveEntry(w, r, entry, normalizeName(name)+".json")
}

func (s *Server) serveArtifact(w http.ResponseWriter, r *http.Request, rawToken string) {
	token := strings.TrimSuffix(rawToken, "/")
	metadata := strings.HasSuffix(token, ".metadata")
	if metadata {
		token = strings.TrimSuffix(token, ".metadata")
	}
	if token == "" || strings.Contains(token, "/") {
		http.Error(w, "invalid artifact reference", http.StatusBadRequest)
		return
	}
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		http.Error(w, "invalid artifact reference", http.StatusBadRequest)
		return
	}
	var ref artifactReference
	if err := json.Unmarshal(decoded, &ref); err != nil || !safeArtifactPath(ref.Path) {
		http.Error(w, "invalid artifact reference payload", http.StatusBadRequest)
		return
	}
	targetPath := ref.Path
	expected := ref.SHA256
	if metadata {
		targetPath += ".metadata"
		expected = ref.MetadataSHA256
	}
	target := strings.TrimSuffix(s.artifactBase.String(), "/") + targetPath
	entry, err := s.cache.fetch(r.Context(), s.artifactClient, "artifacts", target, s.cfg.ArtifactTTL, s.cfg.MaxArtifactBytes, expected)
	if err != nil {
		if errors.Is(err, errUpstreamNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "package artifact is temporarily unavailable", http.StatusBadGateway)
		return
	}
	filename := filepath.Base(strings.TrimSuffix(targetPath, ".metadata"))
	serveEntry(w, r, entry, filename)
}

func firstRaw(values map[string]json.RawMessage, names ...string) json.RawMessage {
	for _, name := range names {
		if raw := values[name]; len(raw) > 0 {
			return raw
		}
	}
	return nil
}

func safeArtifactPath(escaped string) bool {
	if !strings.HasPrefix(escaped, "/packages/") || strings.ContainsAny(escaped, "\\\x00") {
		return false
	}
	for _, segment := range strings.Split(strings.TrimPrefix(escaped, "/"), "/") {
		decoded, err := url.PathUnescape(segment)
		if err != nil || decoded == "" || decoded == "." || decoded == ".." || strings.ContainsAny(decoded, "/\\\x00") {
			return false
		}
	}
	return true
}

func decodeProjectPath(raw string) (string, error) {
	if raw == "" || strings.Contains(raw, "/") {
		return "", errors.New("invalid project path")
	}
	name, err := url.PathUnescape(raw)
	if err != nil || !validProjectName(name) {
		return "", errors.New("invalid project name")
	}
	return name, nil
}

// NormalizeProjectName implements the PEP 503 project-name normalization rule.
func NormalizeProjectName(name string) string { return normalizeName(name) }

func normalizeName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	separator := false
	for _, r := range name {
		if r == '.' || r == '_' || r == '-' {
			if !separator {
				b.WriteByte('-')
				separator = true
			}
			continue
		}
		b.WriteRune(r)
		separator = false
	}
	return b.String()
}

func validProjectName(name string) bool {
	if len(name) == 0 || len(name) > 200 {
		return false
	}
	for i, r := range name {
		valid := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-'
		if !valid {
			return false
		}
		if i == 0 && !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

func wantsSimpleJSON(accept string) bool {
	for _, item := range strings.Split(accept, ",") {
		parts := strings.Split(strings.TrimSpace(item), ";")
		if strings.TrimSpace(parts[0]) != "application/vnd.pypi.simple.v1+json" {
			continue
		}
		for _, param := range parts[1:] {
			param = strings.TrimSpace(param)
			if strings.HasPrefix(param, "q=") {
				q, err := strconv.ParseFloat(strings.TrimPrefix(param, "q="), 64)
				if err == nil && q <= 0 {
					return false
				}
			}
		}
		return true
	}
	return false
}

func renderSimpleHTML(doc simpleDocument) ([]byte, error) {
	var b strings.Builder
	b.WriteString("<!doctype html><html><head><meta charset=\"utf-8\"><title>")
	b.WriteString(html.EscapeString(doc.Name))
	b.WriteString("</title></head><body>\n")
	for _, raw := range doc.Files {
		var f map[string]json.RawMessage
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, err
		}
		var filename, href, requiresPython, yanked string
		_ = json.Unmarshal(f["filename"], &filename)
		_ = json.Unmarshal(f["url"], &href)
		_ = json.Unmarshal(f["requires-python"], &requiresPython)
		_ = json.Unmarshal(f["yanked"], &yanked)
		if filename == "" || href == "" {
			continue
		}
		fmt.Fprintf(&b, "<a href=\"%s\"", html.EscapeString(href))
		if requiresPython != "" {
			fmt.Fprintf(&b, " data-requires-python=\"%s\"", html.EscapeString(requiresPython))
		}
		if len(f["yanked"]) > 0 && string(f["yanked"]) != "false" && string(f["yanked"]) != "null" {
			fmt.Fprintf(&b, " data-yanked=\"%s\"", html.EscapeString(yanked))
		}
		meta := f["core-metadata"]
		if len(meta) == 0 {
			meta = f["dist-info-metadata"]
		}
		if len(meta) > 0 && string(meta) != "false" && string(meta) != "null" {
			value := "true"
			var details map[string]string
			if json.Unmarshal(meta, &details) == nil && len(details) > 0 {
				for k, v := range details {
					value = k + "=" + v
					break
				}
			}
			fmt.Fprintf(&b, " data-core-metadata=\"%s\" data-dist-info-metadata=\"%s\"", html.EscapeString(value), html.EscapeString(value))
		}
		fmt.Fprintf(&b, ">%s</a><br>\n", html.EscapeString(filename))
	}
	b.WriteString("</body></html>\n")
	return []byte(b.String()), nil
}

func etagMatches(header, etag string) bool {
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || strings.TrimPrefix(candidate, "W/") == etag {
			return true
		}
	}
	return false
}

func writeRepresentation(w http.ResponseWriter, r *http.Request, body []byte, contentType string, modified time.Time) {
	sum := sha256.Sum256(body)
	etag := "\"" + hex.EncodeToString(sum[:]) + "\""
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "public, max-age=60")
	if !modified.IsZero() {
		w.Header().Set("Last-Modified", modified.UTC().Format(http.TimeFormat))
	}
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if !modified.IsZero() {
		if since, err := http.ParseTime(r.Header.Get("If-Modified-Since")); err == nil && !modified.After(since.Add(time.Second)) && r.Header.Get("If-None-Match") == "" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func serveEntry(w http.ResponseWriter, r *http.Request, entry *cacheEntry, name string) {
	file, err := os.Open(entry.path)
	if err != nil {
		http.Error(w, "cached resource unavailable", http.StatusBadGateway)
		return
	}
	defer file.Close()
	contentType := entry.contentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	if entry.etag != "" {
		w.Header().Set("ETag", entry.etag)
	}
	if !entry.modified.IsZero() {
		w.Header().Set("Last-Modified", entry.modified.UTC().Format(http.TimeFormat))
	}
	w.Header().Set("Cache-Control", "public, max-age=300")
	if entry.etag != "" && etagMatches(r.Header.Get("If-None-Match"), entry.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	http.ServeContent(w, r, name, entry.modified, file)
}

func parseBaseURL(raw string, allowPath bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("must be an absolute HTTP(S) URL without credentials, query, or fragment: %q", raw)
	}
	if !allowPath && u.Path != "" && u.Path != "/" {
		return nil, errors.New("must be an origin without a path")
	}
	return u, nil
}

func validatePrefix(prefix string) error {
	if prefix == "" || !strings.HasPrefix(prefix, "/") || !strings.HasSuffix(prefix, "/") ||
		strings.Contains(prefix, "//") || strings.ContainsAny(prefix, "\\\\?#%\x00") {
		return errors.New("must be a clean absolute path ending in /")
	}
	for _, segment := range strings.Split(strings.Trim(prefix, "/"), "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("invalid path segment %q", segment)
		}
	}
	return nil
}

func fixedOriginClient(origin *url.URL, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many upstream redirects")
			}
			if req.URL.Scheme != origin.Scheme || !strings.EqualFold(req.URL.Host, origin.Host) {
				return errors.New("upstream redirect changed the configured origin")
			}
			return nil
		},
	}
}

var errUpstreamNotFound = errors.New("upstream returned not found")

type cacheMeta struct {
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"last_modified,omitempty"`
	ContentType  string    `json:"content_type,omitempty"`
	ExpiresAt    time.Time `json:"expires_at"`
	LastAccess   time.Time `json:"last_access"`
	Modified     time.Time `json:"modified,omitempty"`
	Size         int64     `json:"size"`
	SHA256       string    `json:"sha256"`
}

func validCachedFile(path string, meta *cacheMeta) bool {
	if meta == nil || meta.SHA256 == "" {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() != meta.Size {
		return false
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return false
	}
	return strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), meta.SHA256)
}

type cacheEntry struct {
	path        string
	etag        string
	contentType string
	modified    time.Time
	size        int64
}

type diskCache struct {
	root     string
	maxBytes int64
	retries  int
	locks    sync.Map
	gcMu     sync.Mutex
}

func (c *diskCache) ensure() error {
	for _, dir := range []string{"simple-root", "simple-project", "project-metadata", "artifacts"} {
		if err := os.MkdirAll(filepath.Join(c.root, dir), 0o750); err != nil {
			return fmt.Errorf("create PyPI cache: %w", err)
		}
	}
	return nil
}

func (c *diskCache) paths(kind, key string) (string, string, string) {
	sum := sha256.Sum256([]byte(kind + "\x00" + key))
	name := hex.EncodeToString(sum[:])
	dir := filepath.Join(c.root, kind, name[:2])
	return filepath.Join(dir, name+".data"), filepath.Join(dir, name+".meta"), name
}

func (c *diskCache) fetch(ctx context.Context, client *http.Client, kind, target string, ttl time.Duration, maxBytes int64, expectedSHA256 string) (*cacheEntry, error) {
	dataPath, metaPath, lockKey := c.paths(kind, target)
	lockValue, _ := c.locks.LoadOrStore(lockKey, &sync.Mutex{})
	lock := lockValue.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()
	_ = os.MkdirAll(filepath.Dir(dataPath), 0o750)

	var old *cacheMeta
	if raw, err := os.ReadFile(metaPath); err == nil {
		var meta cacheMeta
		if json.Unmarshal(raw, &meta) == nil {
			if info, statErr := os.Stat(dataPath); statErr == nil && info.Size() == meta.Size {
				old = &meta
			}
		}
	}
	if old != nil && !validCachedFile(dataPath, old) {
		old = nil
	}
	if old != nil && time.Now().Before(old.ExpiresAt) {
		old.LastAccess = time.Now()
		_ = atomicJSON(metaPath, old)
		return &cacheEntry{path: dataPath, etag: old.ETag, contentType: old.ContentType, modified: old.Modified, size: old.Size}, nil
	}

	var lastErr error
	for attempt := 0; attempt <= c.retries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "gocahcer-native-pypi/1.0")
		req.Header.Set("Accept", "application/vnd.pypi.simple.v1+json, application/json;q=0.9, */*;q=0.1")
		if old != nil {
			if old.ETag != "" {
				req.Header.Set("If-None-Match", old.ETag)
			}
			if old.LastModified != "" {
				req.Header.Set("If-Modified-Since", old.LastModified)
			}
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			if attempt < c.retries && waitRetry(ctx, attempt) == nil {
				continue
			}
			break
		}
		if resp.StatusCode == http.StatusNotModified && old != nil {
			resp.Body.Close()
			old.ExpiresAt = time.Now().Add(ttl)
			old.LastAccess = time.Now()
			if value := resp.Header.Get("ETag"); value != "" {
				old.ETag = value
			}
			if value := resp.Header.Get("Last-Modified"); value != "" {
				old.LastModified = value
				if parsed, parseErr := http.ParseTime(value); parseErr == nil {
					old.Modified = parsed
				}
			}
			if value := resp.Header.Get("Content-Type"); value != "" {
				old.ContentType = value
			}
			if err := atomicJSON(metaPath, old); err != nil {
				return nil, err
			}
			return &cacheEntry{path: dataPath, etag: old.ETag, contentType: old.ContentType, modified: old.Modified, size: old.Size}, nil
		}
		if resp.StatusCode == http.StatusNotFound {
			resp.Body.Close()
			lastErr = errUpstreamNotFound
			break
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			status := resp.StatusCode
			resp.Body.Close()
			lastErr = fmt.Errorf("upstream returned HTTP %d", status)
			if (status == http.StatusTooManyRequests || status >= 500) && attempt < c.retries && waitRetry(ctx, attempt) == nil {
				continue
			}
			break
		}
		entry, saveErr := c.storeResponse(resp, dataPath, metaPath, ttl, maxBytes, expectedSHA256)
		resp.Body.Close()
		if saveErr != nil {
			lastErr = saveErr
			if attempt < c.retries && waitRetry(ctx, attempt) == nil {
				continue
			}
			break
		}
		return entry, nil
	}
	if old != nil {
		if validCachedFile(dataPath, old) {
			return &cacheEntry{path: dataPath, etag: old.ETag, contentType: old.ContentType, modified: old.Modified, size: old.Size}, nil
		}
	}
	if lastErr == nil {
		lastErr = errors.New("upstream request failed")
	}
	return nil, lastErr
}

func (c *diskCache) storeResponse(resp *http.Response, dataPath, metaPath string, ttl time.Duration, maxBytes int64, expected string) (*cacheEntry, error) {
	if maxBytes <= 0 {
		maxBytes = 64 << 20
	}
	if resp.ContentLength > maxBytes {
		return nil, errors.New("upstream resource exceeds configured size limit")
	}
	tmp, err := os.CreateTemp(filepath.Dir(dataPath), ".download-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(resp.Body, maxBytes+1))
	if copyErr != nil {
		tmp.Close()
		return nil, copyErr
	}
	if n > maxBytes {
		tmp.Close()
		return nil, errors.New("upstream resource exceeds configured size limit")
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	if expected != "" && !strings.EqualFold(expected, digest) {
		tmp.Close()
		return nil, errors.New("download SHA256 does not match the PyPI index")
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(tmpName, dataPath); err != nil {
		return nil, err
	}
	meta := cacheMeta{
		ETag: resp.Header.Get("ETag"), LastModified: resp.Header.Get("Last-Modified"),
		ContentType: resp.Header.Get("Content-Type"), ExpiresAt: time.Now().Add(ttl),
		LastAccess: time.Now(), Size: n, SHA256: digest,
	}
	if parsed, err := http.ParseTime(meta.LastModified); err == nil {
		meta.Modified = parsed
	}
	if err := atomicJSON(metaPath, meta); err != nil {
		return nil, err
	}
	return &cacheEntry{path: dataPath, etag: meta.ETag, contentType: meta.ContentType, modified: meta.Modified, size: n}, nil
}

func atomicJSON(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".meta-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := json.NewEncoder(tmp).Encode(value); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func waitRetry(ctx context.Context, attempt int) error {
	timer := time.NewTimer(time.Duration(attempt+1) * 150 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *diskCache) collectLoop(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = c.collect()
		}
	}
}

func (c *diskCache) collect() error {
	c.gcMu.Lock()
	defer c.gcMu.Unlock()
	type item struct {
		data, meta      string
		access, expires time.Time
		size            int64
	}
	var items []item
	var total int64
	for _, kind := range []string{"simple-root", "simple-project", "project-metadata", "artifacts"} {
		root := filepath.Join(c.root, kind)
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() || !strings.HasSuffix(path, ".meta") {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			var meta cacheMeta
			if json.Unmarshal(raw, &meta) != nil {
				_ = os.Remove(path)
				return nil
			}
			data := strings.TrimSuffix(path, ".meta") + ".data"
			if _, err := os.Stat(data); err != nil {
				_ = os.Remove(path)
				return nil
			}
			items = append(items, item{data: data, meta: path, access: meta.LastAccess, expires: meta.ExpiresAt, size: meta.Size})
			total += meta.Size
			return nil
		})
		if err != nil {
			return err
		}
	}
	now := time.Now()
	if c.maxBytes <= 0 {
		for _, it := range items {
			if !it.expires.IsZero() && now.After(it.expires) {
				_ = os.Remove(it.data)
				_ = os.Remove(it.meta)
			}
		}
		return nil
	}
	sort.Slice(items, func(i, j int) bool {
		iExpired := !items[i].expires.IsZero() && now.After(items[i].expires)
		jExpired := !items[j].expires.IsZero() && now.After(items[j].expires)
		if iExpired != jExpired {
			return iExpired
		}
		return items[i].access.Before(items[j].access)
	})
	for _, it := range items {
		expired := !it.expires.IsZero() && now.After(it.expires)
		if !expired && total <= c.maxBytes {
			break
		}
		_ = os.Remove(it.data)
		_ = os.Remove(it.meta)
		total -= it.size
	}
	return nil
}

func (s *Server) localProjectURL(name string) string {
	path := s.cfg.PublicPrefix + "+simple/" + url.PathEscape(normalizeName(name)) + "/"
	if s.cfg.PublicURL != "" {
		return strings.TrimSuffix(s.cfg.PublicURL, "/") + path
	}
	return path
}

func HashForTest(data []byte) string {
	sum := sha256.Sum256(bytes.Clone(data))
	return hex.EncodeToString(sum[:])
}
