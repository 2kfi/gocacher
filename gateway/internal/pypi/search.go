package pypi

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

type searchProject struct {
	Name            string    `json:"name"`
	URL             string    `json:"url,omitempty"`
	Version         string    `json:"version,omitempty"`
	Summary         string    `json:"summary,omitempty"`
	Description     string    `json:"description,omitempty"`
	MetadataIndexed bool      `json:"metadata_indexed"`
	UpdatedAt       time.Time `json:"updated_at,omitempty"`
}

type searchSnapshot struct {
	Version       int             `json:"version"`
	NamesComplete bool            `json:"names_complete"`
	RefreshedAt   time.Time       `json:"refreshed_at,omitempty"`
	Projects      []searchProject `json:"projects"`
}

type searchCoverage struct {
	Initializing    bool      `json:"initializing"`
	NamesComplete   bool      `json:"names_complete"`
	NamesIndexed    int       `json:"names_indexed"`
	MetadataIndexed int       `json:"metadata_indexed"`
	MetadataTotal   int       `json:"metadata_total"`
	RefreshedAt     time.Time `json:"refreshed_at,omitempty"`
	LastError       string    `json:"last_error,omitempty"`
}

type searchResult struct {
	Query    string          `json:"query"`
	Page     int             `json:"page"`
	PerPage  int             `json:"per_page"`
	Total    int             `json:"total"`
	Pages    int             `json:"pages"`
	Coverage searchCoverage  `json:"coverage"`
	Results  []searchProject `json:"results"`
}

type searchIndex struct {
	mu               sync.RWMutex
	file             string
	projects         map[string]searchProject
	termIndex        map[string]map[string]struct{}
	prefixIndex      map[string]map[string]struct{}
	projectTokens    map[string][]string
	nameGramIndex    map[string]map[string]struct{}
	projectNameGrams map[string][]string
	namesComplete    bool
	refreshedAt      time.Time
	initializing     bool
	lastError        string
}

func newSearchIndex(file string) *searchIndex {
	idx := &searchIndex{file: file, projects: make(map[string]searchProject), termIndex: make(map[string]map[string]struct{}), prefixIndex: make(map[string]map[string]struct{}), projectTokens: make(map[string][]string), nameGramIndex: make(map[string]map[string]struct{}), projectNameGrams: make(map[string][]string), initializing: true}
	raw, err := os.ReadFile(file)
	if err != nil {
		return idx
	}
	var snapshot searchSnapshot
	if json.Unmarshal(raw, &snapshot) != nil || snapshot.Version != 1 {
		return idx
	}
	for _, project := range snapshot.Projects {
		if validProjectName(project.Name) {
			idx.projects[normalizeName(project.Name)] = project
		}
	}
	idx.namesComplete = snapshot.NamesComplete
	idx.refreshedAt = snapshot.RefreshedAt
	idx.initializing = !snapshot.NamesComplete && len(idx.projects) == 0
	idx.rebuildIndexLocked()
	return idx
}

// searchTokens splits names and metadata into normalized Unicode word tokens.
// A bounded term set keeps the in-memory inverted index predictable.
func searchTokens(value string) []string {
	fields := strings.FieldsFunc(strings.ToLower(value), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
	seen := make(map[string]struct{}, 32)
	tokens := make([]string, 0, 32)
	for _, token := range fields {
		if token == "" {
			continue
		}
		if _, ok := seen[token]; ok {
			continue
		}
		seen[token] = struct{}{}
		tokens = append(tokens, token)
		if len(tokens) >= 128 {
			break
		}
	}
	return tokens
}

func searchPrefix(token string) string {
	runes := []rune(token)
	if len(runes) > 3 {
		runes = runes[:3]
	}
	return string(runes)
}

func (idx *searchIndex) rebuildIndexLocked() {
	idx.termIndex = make(map[string]map[string]struct{})
	idx.prefixIndex = make(map[string]map[string]struct{})
	idx.projectTokens = make(map[string][]string, len(idx.projects))
	idx.nameGramIndex = make(map[string]map[string]struct{})
	idx.projectNameGrams = make(map[string][]string, len(idx.projects))
	for key, project := range idx.projects {
		idx.addProjectIndex(key, project)
	}
}

func (idx *searchIndex) removeProjectIndex(key string) {
	for _, token := range idx.projectTokens[key] {
		if keys := idx.termIndex[token]; keys != nil {
			delete(keys, key)
			if len(keys) == 0 {
				delete(idx.termIndex, token)
			}
		}
		prefix := searchPrefix(token)
		if keys := idx.prefixIndex[prefix]; keys != nil {
			delete(keys, key)
			if len(keys) == 0 {
				delete(idx.prefixIndex, prefix)
			}
		}
	}
	delete(idx.projectTokens, key)
	for _, gram := range idx.projectNameGrams[key] {
		if keys := idx.nameGramIndex[gram]; keys != nil {
			delete(keys, key)
			if len(keys) == 0 {
				delete(idx.nameGramIndex, gram)
			}
		}
	}
	delete(idx.projectNameGrams, key)
}

func (idx *searchIndex) addProjectIndex(key string, project searchProject) {
	text := project.Name
	if project.MetadataIndexed {
		text += " " + project.Summary + " " + project.Description
	}
	tokens := searchTokens(text)
	idx.projectTokens[key] = tokens
	grams := nameTrigrams(normalizeName(project.Name))
	idx.projectNameGrams[key] = grams
	for _, gram := range grams {
		set := idx.nameGramIndex[gram]
		if set == nil {
			set = make(map[string]struct{})
			idx.nameGramIndex[gram] = set
		}
		set[key] = struct{}{}
	}
	for _, token := range tokens {
		set := idx.termIndex[token]
		if set == nil {
			set = make(map[string]struct{})
			idx.termIndex[token] = set
		}
		set[key] = struct{}{}
		prefix := searchPrefix(token)
		prefixSet := idx.prefixIndex[prefix]
		if prefixSet == nil {
			prefixSet = make(map[string]struct{})
			idx.prefixIndex[prefix] = prefixSet
		}
		prefixSet[key] = struct{}{}
	}
}

func nameTrigrams(value string) []string {
	runes := []rune(value)
	if len(runes) < 3 {
		return nil
	}
	seen := make(map[string]struct{}, len(runes)-2)
	grams := make([]string, 0, len(runes)-2)
	for i := 0; i+3 <= len(runes); i++ {
		gram := string(runes[i : i+3])
		if _, ok := seen[gram]; ok {
			continue
		}
		seen[gram] = struct{}{}
		grams = append(grams, gram)
	}
	return grams
}

func (idx *searchIndex) nameSubstringCandidates(word string) map[string]struct{} {
	grams := nameTrigrams(word)
	if len(grams) == 0 {
		return nil
	}
	var candidates map[string]struct{}
	for _, gram := range grams {
		set := idx.nameGramIndex[gram]
		if len(set) == 0 {
			return nil
		}
		if candidates == nil {
			candidates = make(map[string]struct{}, len(set))
			for key := range set {
				candidates[key] = struct{}{}
			}
			continue
		}
		for key := range candidates {
			if _, ok := set[key]; !ok {
				delete(candidates, key)
			}
		}
		if len(candidates) == 0 {
			return nil
		}
	}
	for key := range candidates {
		if project, ok := idx.projects[key]; !ok || !strings.Contains(normalizeName(project.Name), word) {
			delete(candidates, key)
		}
	}
	return candidates
}

func tokenMatches(tokens []string, query string) bool {
	for _, token := range tokens {
		if strings.HasPrefix(token, query) {
			return true
		}
	}
	return false
}

func (idx *searchIndex) replaceNames(names []string) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	next := make(map[string]searchProject, len(names))
	for _, name := range names {
		if !validProjectName(name) {
			continue
		}
		key := normalizeName(name)
		if key == "" {
			continue
		}
		project, exists := idx.projects[key]
		if !exists {
			project = searchProject{Name: name}
		} else {
			project.Name = name
		}
		next[key] = project
	}
	idx.projects = next
	idx.rebuildIndexLocked()
	idx.namesComplete = true
	idx.refreshedAt = time.Now().UTC()
	idx.initializing = false
	idx.lastError = ""
	if err := idx.saveLocked(); err != nil {
		idx.lastError = "search index persistence unavailable"
	}
}

func (idx *searchIndex) metadataCandidates(limit int, staleAfter time.Duration) []searchProject {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	var missing, stale []searchProject
	for _, project := range idx.projects {
		switch {
		case !project.MetadataIndexed:
			missing = append(missing, project)
		case staleAfter > 0 && time.Since(project.UpdatedAt) > staleAfter:
			stale = append(stale, project)
		}
	}
	less := func(projects []searchProject) {
		sort.Slice(projects, func(i, j int) bool {
			if projects[i].UpdatedAt.Equal(projects[j].UpdatedAt) {
				return normalizeName(projects[i].Name) < normalizeName(projects[j].Name)
			}
			return projects[i].UpdatedAt.Before(projects[j].UpdatedAt)
		})
	}
	less(missing)
	less(stale)
	projects := missing
	if len(projects) < limit {
		projects = append(projects, stale...)
	}
	if len(projects) > limit {
		projects = projects[:limit]
	}
	return projects
}

func (idx *searchIndex) applyMetadata(values []searchProject) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	for _, value := range values {
		key := normalizeName(value.Name)
		if key == "" {
			continue
		}
		current, ok := idx.projects[key]
		if !ok {
			continue
		}
		idx.removeProjectIndex(key)
		current.Version = value.Version
		current.Summary = value.Summary
		current.Description = value.Description
		current.MetadataIndexed = value.MetadataIndexed
		current.UpdatedAt = value.UpdatedAt
		idx.projects[key] = current
		idx.addProjectIndex(key, current)
	}
	idx.lastError = ""
	if err := idx.saveLocked(); err != nil {
		idx.lastError = "search index persistence unavailable"
	}
}

func (idx *searchIndex) setError(err error) {
	if err == nil {
		return
	}
	idx.mu.Lock()
	idx.lastError = "index refresh unavailable"
	idx.mu.Unlock()
}

func (idx *searchIndex) saveLocked() error {
	projects := make([]searchProject, 0, len(idx.projects))
	for _, project := range idx.projects {
		project.URL = ""
		projects = append(projects, project)
	}
	sort.Slice(projects, func(i, j int) bool {
		return normalizeName(projects[i].Name) < normalizeName(projects[j].Name)
	})
	return atomicJSON(idx.file, searchSnapshot{Version: 1, NamesComplete: idx.namesComplete, RefreshedAt: idx.refreshedAt, Projects: projects})
}

func (idx *searchIndex) query(query string, page, perPage int, publicURL, publicPrefix string) searchResult {
	q := strings.ToLower(strings.TrimSpace(query))
	words := searchTokens(q)
	normalizedQuery := normalizeName(q)
	idx.mu.RLock()
	candidates := make(map[string]struct{})
	firstWord := true
	if len(words) == 0 {
		for key := range idx.projects {
			candidates[key] = struct{}{}
		}
	} else {
		for _, word := range words {
			var wordCandidates map[string]struct{}
			if len([]rune(word)) >= 3 {
				prefixSet := idx.prefixIndex[searchPrefix(word)]
				wordCandidates = make(map[string]struct{}, len(prefixSet))
				for key := range prefixSet {
					if tokenMatches(idx.projectTokens[key], word) {
						wordCandidates[key] = struct{}{}
					}
				}
			} else {
				wordCandidates = make(map[string]struct{})
				for key := range idx.termIndex[word] {
					wordCandidates[key] = struct{}{}
				}
			}
			for key := range idx.nameSubstringCandidates(word) {
				wordCandidates[key] = struct{}{}
			}
			if firstWord {
				for key := range wordCandidates {
					candidates[key] = struct{}{}
				}
				firstWord = false
			} else {
				for key := range candidates {
					if _, ok := wordCandidates[key]; !ok {
						delete(candidates, key)
					}
				}
			}
			if len(candidates) == 0 {
				break
			}
		}
	}
	matches := make([]searchProject, 0, len(candidates))
	for key := range candidates {
		if project, ok := idx.projects[key]; ok {
			matches = append(matches, project)
		}
	}
	coverage := searchCoverage{
		Initializing: idx.initializing, NamesComplete: idx.namesComplete,
		NamesIndexed: len(idx.projects), RefreshedAt: idx.refreshedAt, LastError: idx.lastError,
	}
	for _, project := range idx.projects {
		if project.MetadataIndexed {
			coverage.MetadataIndexed++
		}
	}
	coverage.MetadataTotal = len(idx.projects)
	idx.mu.RUnlock()

	rank := func(project searchProject) int {
		if normalizedQuery == "" || len(words) == 0 {
			return 3
		}
		name := normalizeName(project.Name)
		switch {
		case name == normalizedQuery:
			return 0
		case strings.HasPrefix(name, normalizedQuery):
			return 1
		case tokenMatches(searchTokens(project.Name), words[0]):
			return 2
		default:
			return 3
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		ri, rj := rank(matches[i]), rank(matches[j])
		if ri != rj {
			return ri < rj
		}
		a, b := strings.ToLower(matches[i].Name), strings.ToLower(matches[j].Name)
		if a == b {
			return a < b
		}
		return a < b
	})
	total := len(matches)
	pages := 0
	if total > 0 {
		pages = (total + perPage - 1) / perPage
	}
	if page < 1 {
		page = 1
	}
	if pages > 0 && page > pages {
		page = pages
	}
	start := (page - 1) * perPage
	if start > total {
		start = total
	}
	end := start + perPage
	if end > total {
		end = total
	}
	results := append([]searchProject(nil), matches[start:end]...)
	for i := range results {
		path := publicPrefix + "+simple/" + url.PathEscape(normalizeName(results[i].Name)) + "/"
		if publicURL != "" {
			path = strings.TrimSuffix(publicURL, "/") + path
		}
		results[i].URL = path
	}
	return searchResult{Query: query, Page: page, PerPage: perPage, Total: total, Pages: pages, Coverage: coverage, Results: results}
}

type projectJSON struct {
	Info struct {
		Version     string `json:"version"`
		Summary     string `json:"summary"`
		Description string `json:"description"`
	} `json:"info"`
}

func (s *Server) refreshSearchLoop(ctx context.Context) {
	s.refreshSearch(ctx)
	ticker := time.NewTicker(s.cfg.SearchRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.refreshSearch(ctx)
		}
	}
}

func (s *Server) refreshSearch(ctx context.Context) {
	target := strings.TrimSuffix(s.cfg.IndexURL, "/") + "/"
	entry, err := s.cache.fetch(ctx, s.indexClient, "simple-root", target, s.cfg.IndexTTL, 128<<20, "")
	if err != nil {
		s.search.setError(err)
		return
	}
	raw, err := os.ReadFile(entry.path)
	if err != nil {
		s.search.setError(err)
		return
	}
	var listing simpleRoot
	if err := json.Unmarshal(raw, &listing); err != nil {
		s.search.setError(fmt.Errorf("decode upstream project listing: %w", err))
		return
	}
	names := make([]string, 0, len(listing.Projects))
	for _, project := range listing.Projects {
		names = append(names, project.Name)
	}
	s.search.replaceNames(names)

	candidates := s.search.metadataCandidates(s.cfg.MetadataPerRefresh, s.cfg.ProjectTTL)
	if len(candidates) == 0 {
		return
	}
	type result struct{ project searchProject }
	jobs := make(chan searchProject)
	results := make(chan result, len(candidates))
	workers := 4
	if workers > len(candidates) {
		workers = len(candidates)
	}
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for project := range jobs {
				indexed, fetchErr := s.fetchProjectMetadata(ctx, project.Name)
				if fetchErr == nil {
					results <- result{project: indexed}
				} else {
					s.search.setError(fetchErr)
				}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, candidate := range candidates {
			select {
			case <-ctx.Done():
				return
			case jobs <- candidate:
			}
		}
	}()
	go func() { wg.Wait(); close(results) }()
	updates := make([]searchProject, 0, len(candidates))
	for item := range results {
		updates = append(updates, item.project)
	}
	if len(updates) > 0 {
		s.search.applyMetadata(updates)
	}
}

func (s *Server) fetchProjectMetadata(ctx context.Context, name string) (searchProject, error) {
	target := strings.TrimSuffix(s.metadataBase.String(), "/") + "/" + url.PathEscape(normalizeName(name)) + "/json"
	entry, err := s.cache.fetch(ctx, s.metadataClient, "project-metadata", target, s.cfg.ProjectTTL, 32<<20, "")
	if err != nil {
		return searchProject{}, err
	}
	raw, err := os.ReadFile(entry.path)
	if err != nil {
		return searchProject{}, err
	}
	var metadata projectJSON
	if err := json.Unmarshal(raw, &metadata); err != nil {
		return searchProject{}, err
	}
	description := []rune(metadata.Info.Description)
	if len(description) > 12000 {
		description = description[:12000]
	}
	summary := []rune(metadata.Info.Summary)
	if len(summary) > 1000 {
		summary = summary[:1000]
	}
	return searchProject{
		Name: name, Version: metadata.Info.Version, Summary: string(summary),
		Description: string(description), MetadataIndexed: true, UpdatedAt: time.Now().UTC(),
	}, nil
}

type searchPageData struct {
	Query       string
	Results     []searchProject
	Coverage    searchCoverage
	Page        int
	Pages       int
	Total       int
	Previous    int
	Next        int
	HasPrevious bool
	HasNext     bool
	SearchPath  string
	StaticURL   string
}

var searchTemplate = template.Must(template.New("search").Funcs(template.FuncMap{
	"query": url.QueryEscape,
}).Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<link rel="stylesheet" href="{{.StaticURL}}">
<title>Package search · gocahcer</title>
</head>
<body>
<h1>Python package search</h1>
<p class="muted">Search the locally indexed PyPI project catalogue.</p>
<form action="{{.SearchPath}}" method="get">
<input type="search" name="q" value="{{.Query}}" placeholder="Search package names and indexed metadata">
<button type="submit">Search</button>
</form>
{{if .Coverage.Initializing}}<p role="status">The project catalogue is initializing. Name search will become available when the first upstream listing has been indexed.</p>{{end}}
{{if .Coverage.LastError}}<p class="muted">Last refresh issue: {{.Coverage.LastError}}</p>{{end}}
<p class="muted">Name coverage: {{if .Coverage.NamesComplete}}complete{{else}}initializing{{end}} ({{.Coverage.NamesIndexed}} projects). Metadata indexed for {{.Coverage.MetadataIndexed}} of {{.Coverage.MetadataTotal}} projects; metadata searches cover only this subset.</p>
{{if .Query}}
<p>{{.Total}} matching projects</p>
{{if .Results}}
{{range .Results}}
<article>
<h2><a href="{{.URL}}">{{.Name}}</a></h2>
{{if .Version}}<p class="muted">Latest indexed version: {{.Version}}</p>{{end}}
{{if .Summary}}<p>{{.Summary}}</p>{{else}}<p class="muted">No project description indexed yet.</p>{{end}}
</article>
{{end}}
{{else}}
<p>No matching projects were found in the currently indexed catalogue.</p>
{{end}}
{{if or .HasPrevious .HasNext}}<nav>
{{if .HasPrevious}}<a href="{{.SearchPath}}?q={{query .Query}}&amp;page={{.Previous}}">Previous</a>{{end}}
<span>Page {{.Page}} of {{.Pages}}</span>
{{if .HasNext}}<a href="{{.SearchPath}}?q={{query .Query}}&amp;page={{.Next}}">Next</a>{{end}}
</nav>{{end}}
{{else}}
<p class="muted">Enter a package name or a term from metadata that has been indexed.</p>
{{end}}
</body></html>`))

// SearchHandler mounts the native search UI and embedded stylesheet at the legacy /devpi/ prefix.
func (s *Server) SearchHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		base := strings.TrimSuffix(s.cfg.SearchPrefix, "/")
		path := r.URL.EscapedPath()
		if path == base || path == base+"/" {
			http.Redirect(w, r, base+"/+search", http.StatusTemporaryRedirect)
			return
		}
		if path == base+"/static/gocache.css" {
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
			w.Header().Set("Cache-Control", "public, max-age=3600")
			if r.Method != http.MethodHead {
				_, _ = io.WriteString(w, searchCSS)
			}
			return
		}
		if path != base+"/+search" && path != base+"/+search/" && path != base+"/+search.json" {
			http.NotFound(w, r)
			return
		}
		s.serveSearch(w, r)
	})
}

func (s *Server) serveSearch(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(query) > 200 {
		http.Error(w, "search query is too long", http.StatusBadRequest)
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	if perPage < 1 {
		perPage = 20
	}
	if perPage > 50 {
		perPage = 50
	}
	result := s.search.query(query, page, perPage, s.cfg.PublicURL, s.cfg.PublicPrefix)
	jsonResponse := strings.HasSuffix(r.URL.EscapedPath(), ".json") ||
		r.URL.Query().Get("format") == "json" ||
		strings.Contains(r.Header.Get("Accept"), "application/json")
	if jsonResponse {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodHead {
			_ = json.NewEncoder(w).Encode(result)
		}
		return
	}
	data := searchPageData{
		Query: query, Results: result.Results, Coverage: result.Coverage,
		Page: result.Page, Pages: result.Pages, Total: result.Total,
		SearchPath: strings.TrimSuffix(s.cfg.SearchPrefix, "/") + "/+search",
		StaticURL:  strings.TrimSuffix(s.cfg.SearchPrefix, "/") + "/static/gocache.css",
	}
	if data.Page > 1 {
		data.HasPrevious = true
		data.Previous = data.Page - 1
	}
	if data.Page < data.Pages {
		data.HasNext = true
		data.Next = data.Page + 1
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	if err := searchTemplate.Execute(w, data); err != nil {
		http.Error(w, "could not render package search", http.StatusInternalServerError)
	}
}

const searchCSS = `:root{color-scheme:light dark;font:16px/1.55 system-ui,sans-serif}body{max-width:920px;margin:3rem auto;padding:0 1.2rem}h1{font-size:1.8rem;margin-bottom:.3rem}.muted{opacity:.72}form{display:flex;gap:.6rem;margin:1.5rem 0}input{flex:1;min-width:0;padding:.75rem;border:1px solid #8888;border-radius:.5rem;font:inherit}button{padding:.7rem 1rem;border:0;border-radius:.5rem;font:inherit;cursor:pointer}article{padding:1rem 0;border-bottom:1px solid #8885}article h2{font-size:1.1rem;margin:0}a{overflow-wrap:anywhere}nav{display:flex;gap:1rem;margin:1.5rem 0}`
