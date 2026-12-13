package pypi

import (
	"context"
	"encoding/json"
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

func testServer(t *testing.T, upstream *httptest.Server) *Server {
	t.Helper()
	cfg := DefaultConfig()
	cfg.IndexURL = upstream.URL + "/simple/"
	cfg.MetadataURL = upstream.URL + "/pypi/"
	cfg.ArtifactOrigin = upstream.URL
	cfg.CacheDir = t.TempDir()
	cfg.SearchIndexFile = cfg.CacheDir + "/search-index.json"
	cfg.PublicPrefix = "/root/pypi/"
	cfg.SearchPrefix = "/devpi/"
	cfg.PublicURL = ""
	cfg.Retries = 0
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNormalizeProjectName(t *testing.T) {
	for input, want := range map[string]string{
		"Foo_Bar": "foo-bar", "foo.bar": "foo-bar", "FOO---bar": "foo-bar",
		"Requests": "requests", "zope.interface": "zope-interface",
	} {
		if got := NormalizeProjectName(input); got != want {
			t.Errorf("NormalizeProjectName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestSimpleJSONRewritesArtifactURLsAndPreservesMetadata(t *testing.T) {
	artifact := []byte("wheel contents for cache test")
	hash := HashForTest(artifact)
	metadata := []byte("Metadata-Version: 2.3\nName: demo\n")
	metadataHash := HashForTest(metadata)
	var artifactRequests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/simple/demo-project/":
			if !strings.Contains(r.Header.Get("Accept"), "application/vnd.pypi.simple.v1+json") {
				t.Errorf("missing PEP 691 Accept header: %q", r.Header.Get("Accept"))
			}
			w.Header().Set("Content-Type", "application/vnd.pypi.simple.v1+json")
			fmt.Fprintf(w, `{"meta":{"api-version":"1.1"},"name":"Demo.Project","files":[{"filename":"demo-1.0-py3-none-any.whl","url":%q,"hashes":{"sha256":%q},"requires-python":">=3.9","yanked":"broken release","core-metadata":{"sha256":%q}}]}`, upstreamURL(r, "/packages/demo-1.0.whl"), hash, metadataHash)
		case "/packages/demo-1.0.whl":
			artifactRequests.Add(1)
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("ETag", "\"artifact-v1\"")
			w.Write(artifact)
		case "/packages/demo-1.0.whl.metadata":
			w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
			w.Write([]byte("Metadata-Version: 2.3\nName: demo\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	s := testServer(t, upstream)

	req := httptest.NewRequest(http.MethodGet, "/root/pypi/+simple/Demo.Project/", nil)
	req.Header.Set("Accept", "application/vnd.pypi.simple.v1+json")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("project index status = %d: %s", rec.Code, rec.Body.String())
	}
	var doc struct {
		Name  string `json:"name"`
		Files []struct {
			URL            string            `json:"url"`
			Hashes         map[string]string `json:"hashes"`
			RequiresPython string            `json:"requires-python"`
			Yanked         string            `json:"yanked"`
			CoreMetadata   map[string]string `json:"core-metadata"`
		} `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Name != "Demo.Project" || len(doc.Files) != 1 {
		t.Fatalf("unexpected project document: %+v", doc)
	}
	file := doc.Files[0]
	if strings.Contains(file.URL, "files.pythonhosted.org") || strings.Contains(file.URL, upstream.URL) {
		t.Fatalf("index leaked an upstream artifact URL: %q", file.URL)
	}
	if !strings.HasPrefix(file.URL, "/root/pypi/files/") {
		t.Fatalf("artifact URL did not stay on gateway: %q", file.URL)
	}
	if file.Hashes["sha256"] != hash || file.RequiresPython != ">=3.9" || file.Yanked != "broken release" || file.CoreMetadata["sha256"] != metadataHash {
		t.Fatalf("distribution metadata was not preserved: %+v", file)
	}

	downloadURL := strings.Split(file.URL, "#")[0]
	download := httptest.NewRequest(http.MethodGet, downloadURL, nil)
	download.Header.Set("Range", "bytes=1-4")
	downloadRec := httptest.NewRecorder()
	s.ServeHTTP(downloadRec, download)
	if downloadRec.Code != http.StatusPartialContent || downloadRec.Body.String() != string(artifact[1:5]) {
		t.Fatalf("range response = %d %q", downloadRec.Code, downloadRec.Body.String())
	}
	if artifactRequests.Load() != 1 {
		t.Fatalf("artifact upstream requests = %d, want 1", artifactRequests.Load())
	}

	metadataURL := strings.Split(file.URL, "#")[0] + ".metadata"
	metaRec := httptest.NewRecorder()
	s.ServeHTTP(metaRec, httptest.NewRequest(http.MethodGet, metadataURL, nil))
	if metaRec.Code != http.StatusOK || !strings.Contains(metaRec.Body.String(), "Name: demo") {
		t.Fatalf("PEP 658 metadata response = %d %q", metaRec.Code, metaRec.Body.String())
	}

	// HTML clients receive the same rewritten local file URL and PEP 658 attributes.
	htmlReq := httptest.NewRequest(http.MethodGet, "/root/pypi/+simple/demo-project/", nil)
	htmlReq.Header.Set("Accept", "text/html")
	htmlRec := httptest.NewRecorder()
	s.ServeHTTP(htmlRec, htmlReq)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("HTML index status = %d", htmlRec.Code)
	}
	for _, fragment := range []string{"data-requires-python=\"&gt;=3.9\"", "data-yanked=\"broken release\"", "data-core-metadata=\"sha256=" + metadataHash + "\"", "/root/pypi/files/"} {
		if !strings.Contains(htmlRec.Body.String(), fragment) {
			t.Errorf("HTML index missing %q: %s", fragment, htmlRec.Body.String())
		}
	}
}

func upstreamURL(r *http.Request, path string) string {
	return "http://" + r.Host + path
}

func TestSearchIndexesNamesAndMetadataAndPersists(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/simple/":
			w.Header().Set("Content-Type", "application/vnd.pypi.simple.v1+json")
			_, _ = io.WriteString(w, `{"meta":{"api-version":"1.1"},"projects":[{"name":"Demo"},{"name":"Other_Pkg"}]}`)
		case "/pypi/demo/json":
			_, _ = io.WriteString(w, `{"info":{"version":"1.2.3","summary":"A fast rendering toolkit","description":"A fast package for rendering widgets."}}`)
		case "/pypi/other-pkg/json":
			_, _ = io.WriteString(w, `{"info":{"version":"0.4","summary":"Miscellaneous tools","description":"Other helpers."}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	s := testServer(t, upstream)
	s.refreshSearch(context.Background())

	req := httptest.NewRequest(http.MethodGet, "/devpi/+search.json?q=FAST&page=1", nil)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	s.SearchHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("search status = %d: %s", rec.Code, rec.Body.String())
	}
	var result searchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Total != 1 || len(result.Results) != 1 {
		t.Fatalf("unexpected search results: %+v", result)
	}
	if result.Results[0].Name != "Demo" || result.Results[0].Version != "1.2.3" {
		t.Fatalf("metadata not indexed: %+v", result.Results[0])
	}
	if result.Results[0].URL != "/root/pypi/+simple/demo/" {
		t.Fatalf("project link = %q", result.Results[0].URL)
	}
	if !result.Coverage.NamesComplete || result.Coverage.NamesIndexed != 2 || result.Coverage.MetadataIndexed != 2 {
		t.Fatalf("incorrect coverage state: %+v", result.Coverage)
	}

	restarted, err := New(s.cfg)
	if err != nil {
		t.Fatal(err)
	}
	persisted := httptest.NewRecorder()
	restarted.SearchHandler().ServeHTTP(persisted, req)
	var persistedResult searchResult
	if err := json.Unmarshal(persisted.Body.Bytes(), &persistedResult); err != nil {
		t.Fatal(err)
	}
	if persistedResult.Total != 1 || persistedResult.Results[0].Summary != "A fast rendering toolkit" {
		t.Fatalf("search index was not restored: %+v", persistedResult)
	}

	htmlReq := httptest.NewRequest(http.MethodGet, "/devpi/+search?q=fast", nil)
	htmlRec := httptest.NewRecorder()
	restarted.SearchHandler().ServeHTTP(htmlRec, htmlReq)
	if htmlRec.Code != http.StatusOK || !strings.Contains(htmlRec.Body.String(), "A fast rendering toolkit") {
		t.Fatalf("search HTML missing indexed result: %d %s", htmlRec.Code, htmlRec.Body.String())
	}
}

func TestSearchPaginationAndStaticNamespace(t *testing.T) {
	upstream := httptest.NewServer(http.NotFoundHandler())
	defer upstream.Close()
	s := testServer(t, upstream)
	s.search.replaceNames([]string{"alpha", "alpine", "alphabet", "superlib"})
	req := httptest.NewRequest(http.MethodGet, "/devpi/+search.json?q=alp&per_page=1&page=2", nil)
	rec := httptest.NewRecorder()
	s.SearchHandler().ServeHTTP(rec, req)
	var result searchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Total != 3 || result.Page != 2 || result.Pages != 3 || len(result.Results) != 1 {
		t.Fatalf("pagination result = %+v", result)
	}
	substringReq := httptest.NewRequest(http.MethodGet, "/devpi/+search.json?q=lib", nil)
	substringRec := httptest.NewRecorder()
	s.SearchHandler().ServeHTTP(substringRec, substringReq)
	var substringResult searchResult
	if err := json.Unmarshal(substringRec.Body.Bytes(), &substringResult); err != nil {
		t.Fatal(err)
	}
	if substringResult.Total != 1 || substringResult.Results[0].Name != "superlib" {
		t.Fatalf("substring project-name search = %+v", substringResult)
	}

	root := httptest.NewRecorder()
	s.SearchHandler().ServeHTTP(root, httptest.NewRequest(http.MethodGet, "/devpi/", nil))
	if root.Code != http.StatusTemporaryRedirect || root.Header().Get("Location") != "/devpi/+search" {
		t.Fatalf("search namespace root = %d %q", root.Code, root.Header().Get("Location"))
	}
	css := httptest.NewRecorder()
	s.SearchHandler().ServeHTTP(css, httptest.NewRequest(http.MethodGet, "/devpi/static/gocache.css", nil))
	if css.Code != http.StatusOK || !strings.Contains(css.Body.String(), "font-family") && !strings.Contains(css.Body.String(), "system-ui") {
		t.Fatalf("embedded CSS response = %d", css.Code)
	}
}

func TestSearchBeforeInitializationIsPredictable(t *testing.T) {
	upstream := httptest.NewServer(http.NotFoundHandler())
	defer upstream.Close()
	s := testServer(t, upstream)
	rec := httptest.NewRecorder()
	s.SearchHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/devpi/+search", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "initializing") {
		t.Fatalf("pre-initialization response was not informative: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCacheDeduplicatesConcurrentMisses(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		time.Sleep(25 * time.Millisecond)
		_, _ = io.WriteString(w, "cache body")
	}))
	defer upstream.Close()
	s := testServer(t, upstream)

	const callers = 12
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entry, err := s.cache.fetch(context.Background(), s.indexClient, "simple-root", upstream.URL+"/simple/", time.Hour, 1024, "")
			if err != nil {
				errs <- err
				return
			}
			raw, readErr := os.ReadFile(entry.path)
			if readErr != nil {
				errs <- readErr
				return
			}
			if string(raw) != "cache body" {
				errs <- fmt.Errorf("unexpected cache body %q", raw)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("upstream requests = %d, want one", requests.Load())
	}
}

func TestRejectsCrossOriginRedirect(t *testing.T) {
	var malicious atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		malicious.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/stolen", http.StatusFound)
	}))
	defer upstream.Close()
	s := testServer(t, upstream)
	_, err := s.cache.fetch(context.Background(), s.indexClient, "simple-root", upstream.URL+"/simple/", time.Minute, 1024, "")
	if err == nil {
		t.Fatal("expected cross-origin redirect to be rejected")
	}
	if malicious.Load() {
		t.Fatal("client followed a redirect to an unconfigured origin")
	}
}

func TestRejectsCorruptArtifactHash(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "wrong bytes")
	}))
	defer upstream.Close()
	s := testServer(t, upstream)
	_, err := s.cache.fetch(context.Background(), s.artifactClient, "artifacts", upstream.URL+"/packages/x.whl", time.Hour, 1024, strings.Repeat("0", 64))
	if err == nil || !strings.Contains(err.Error(), "SHA256") {
		t.Fatalf("expected integrity validation failure, got %v", err)
	}
}

func TestSimpleRootHTMLAndConditionalRequests(t *testing.T) {
	var originRequests, conditionalRequests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originRequests.Add(1)
		if r.Header.Get("If-None-Match") == "\"root-v1\"" {
			conditionalRequests.Add(1)
			w.Header().Set("ETag", "\"root-v1\"")
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.pypi.simple.v1+json")
		w.Header().Set("ETag", "\"root-v1\"")
		w.Header().Set("Last-Modified", "Sun, 13 Dec 2026 10:00:00 GMT")
		_, _ = io.WriteString(w, `{"meta":{"api-version":"1.1"},"projects":[{"name":"Foo_Bar"}]}`)
	}))
	defer upstream.Close()
	s := testServer(t, upstream)

	jsonRequest := httptest.NewRequest(http.MethodGet, "/root/pypi/+simple/", nil)
	jsonRequest.Header.Set("Accept", "application/vnd.pypi.simple.v1+json")
	first := httptest.NewRecorder()
	s.ServeHTTP(first, jsonRequest)
	if first.Code != http.StatusOK {
		t.Fatalf("first root response = %d", first.Code)
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("root representation did not include an ETag")
	}

	conditional := httptest.NewRequest(http.MethodGet, "/root/pypi/+simple/", nil)
	conditional.Header.Set("Accept", "application/vnd.pypi.simple.v1+json")
	conditional.Header.Set("If-None-Match", "W/"+etag)
	second := httptest.NewRecorder()
	s.ServeHTTP(second, conditional)
	if second.Code != http.StatusNotModified {
		t.Fatalf("conditional response = %d, want 304", second.Code)
	}
	if originRequests.Load() != 1 {
		t.Fatalf("upstream requests = %d, want 1 cache hit", originRequests.Load())
	}

	target := strings.TrimSuffix(s.cfg.IndexURL, "/") + "/"
	_, metaPath, _ := s.cache.paths("simple-root", target)
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	var meta cacheMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	meta.ExpiresAt = time.Now().Add(-time.Minute)
	if err := atomicJSON(metaPath, &meta); err != nil {
		t.Fatal(err)
	}

	refreshed := httptest.NewRecorder()
	s.ServeHTTP(refreshed, jsonRequest)
	if refreshed.Code != http.StatusOK {
		t.Fatalf("revalidated response = %d", refreshed.Code)
	}
	if originRequests.Load() != 2 || conditionalRequests.Load() != 1 {
		t.Fatalf("conditional upstream revalidation counts = %d total, %d conditional", originRequests.Load(), conditionalRequests.Load())
	}

	htmlRequest := httptest.NewRequest(http.MethodGet, "/root/pypi/+simple/", nil)
	htmlResponse := httptest.NewRecorder()
	s.ServeHTTP(htmlResponse, htmlRequest)
	if htmlResponse.Code != http.StatusOK || !strings.Contains(htmlResponse.Body.String(), "/root/pypi/+simple/foo-bar/") {
		t.Fatalf("PEP 503 root HTML response = %d %s", htmlResponse.Code, htmlResponse.Body.String())
	}
}
