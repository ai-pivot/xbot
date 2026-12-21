package search

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestExaMCPProvider_SSEAndRateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("exaApiKey") == "rate-me" {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate limit"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message\n")
		_, _ = fmt.Fprint(w, `data: {"result":{"content":[{"type":"text","text":"Title: Go 1.24 Release Notes\nURL: https://go.dev/doc/go1.24\nPublished: 2025-02-11\nAuthor: Go Team\nHighlights:\nGeneric type aliases are now fully supported.\n\nTitle: Go Blog\nURL: https://go.dev/blog/\nPublished: N/A\nHighlights:\nOfficial Go engineering blog."}]}}`+"\n\n")
	}))
	defer srv.Close()

	p := NewExaMCPProvider(srv.Client(), "")
	p.endpoint = srv.URL
	hits, err := p.Search(context.Background(), NormalizeQuery(Query{Text: "go 1.24"}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("got %d hits, want 2", len(hits))
	}
	if hits[0].Title != "Go 1.24 Release Notes" || hits[0].URL != "https://go.dev/doc/go1.24" || hits[0].PublishedAt != "2025-02-11" {
		t.Fatalf("unexpected hit[0]: %+v", hits[0])
	}
	if !strings.Contains(hits[0].Snippet, "Generic type aliases") {
		t.Fatalf("missing highlight snippet: %q", hits[0].Snippet)
	}

	rl := NewExaMCPProvider(srv.Client(), "rate-me")
	rl.endpoint = srv.URL
	_, err = rl.Search(context.Background(), NormalizeQuery(Query{Text: "go"}))
	if !IsRateLimit(err) {
		t.Fatalf("expected RateLimitError, got: %v", err)
	}
}

func TestBingHTMLProvider_DecodeRedirectAndParse(t *testing.T) {
	dest := "https://go.dev/doc/go1.24"
	enc := "a1" + base64.RawURLEncoding.EncodeToString([]byte(dest))
	htmlPage := fmt.Sprintf(`<html><body><ol id="b_results">
		<li class="b_algo">
			<h2><a href="https://www.bing.com/ck/a?u=%s&amp;ntb=1">Go 1.24 Notes</a></h2>
			<div class="b_caption"><p>New Swiss Tables map implementation in Go 1.24.</p></div>
		</li>
		<li class="b_algo">
			<h2><a href="https://pkg.go.dev/std">Go Standard Library</a></h2>
			<div class="b_caption"><p>Packages in the Go standard library.</p></div>
		</li>
	</ol></body></html>`, enc)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query().Get("mkt"); q != "zh-CN" {
			t.Errorf("expected mkt=zh-CN for Chinese query, got %q", q)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(htmlPage))
	}))
	defer srv.Close()

	p := NewBingHTMLProvider(srv.Client())
	p.endpoint = srv.URL
	hits, err := p.Search(context.Background(), NormalizeQuery(Query{Text: "Go 语言 1.24 发布"}))
	if err != nil {
		t.Fatalf("bing search failed: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("got %d hits, want 2", len(hits))
	}
	if hits[0].URL != dest {
		t.Fatalf("bing redirect not decoded: got %q, want %q", hits[0].URL, dest)
	}
	if !strings.Contains(hits[0].Snippet, "Swiss Tables") {
		t.Fatalf("unexpected snippet: %q", hits[0].Snippet)
	}
}

func TestDDGLiteProvider_ParseAndUnwrap(t *testing.T) {
	htmlPage := `<html><body><table>
		<tr><td><a class="result-link" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fgo.dev%2Fdoc%2F">Go Documentation</a></td></tr>
		<tr><td class="result-snippet">Official docs for the Go programming language.</td></tr>
	</table></body></html>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		_, _ = w.Write([]byte(htmlPage))
	}))
	defer srv.Close()

	p := NewDDGLiteProvider(srv.Client())
	p.endpoint = srv.URL
	hits, err := p.Search(context.Background(), NormalizeQuery(Query{Text: "go docs"}))
	if err != nil {
		t.Fatalf("ddg search failed: %v", err)
	}
	if len(hits) != 1 || hits[0].URL != "https://go.dev/doc/" {
		t.Fatalf("unexpected ddg hits: %+v", hits)
	}
}

func TestSearXNGAndAPIProviders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/search"):
			_, _ = w.Write([]byte(`{"results":[{"title":"SearX Result","url":"https://example.org/a","content":"clean snippet","publishedDate":"2026-01-02T00:00:00Z"}]}`))
		case strings.HasPrefix(r.URL.Path, "/brave"):
			if r.Header.Get("X-Subscription-Token") != "b-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"web":{"results":[{"title":"Brave Hit","url":"https://brave.example/1","description":"brave desc","age":"2 days ago"}]}}`))
		case strings.HasPrefix(r.URL.Path, "/serper"):
			_, _ = w.Write([]byte(`{"organic":[{"title":"Serper Hit","link":"https://serper.example/1","snippet":"google serp","date":"2026-02-01"}]}`))
		case strings.HasPrefix(r.URL.Path, "/bocha"):
			_, _ = w.Write([]byte(`{"data":{"webPages":{"value":[{"name":"博查结果","url":"https://bocha.example/1","summary":"中文深度摘要","datePublished":"2026-03-01"}]}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	q := NormalizeQuery(Query{Text: "test query", MaxResults: 5})

	sx := NewSearXNGProvider(srv.Client(), srv.URL)
	if hits, err := sx.Search(context.Background(), q); err != nil || len(hits) != 1 || hits[0].Source != "searxng" {
		t.Fatalf("searxng failed: hits=%+v err=%v", hits, err)
	}

	br := NewBraveAPIProvider(srv.Client(), "b-key")
	br.endpoint = srv.URL + "/brave"
	if hits, err := br.Search(context.Background(), q); err != nil || len(hits) != 1 || hits[0].Title != "Brave Hit" {
		t.Fatalf("brave failed: hits=%+v err=%v", hits, err)
	}

	sp := NewSerperProvider(srv.Client(), "s-key")
	sp.endpoint = srv.URL + "/serper"
	if hits, err := sp.Search(context.Background(), q); err != nil || len(hits) != 1 || hits[0].Title != "Serper Hit" {
		t.Fatalf("serper failed: hits=%+v err=%v", hits, err)
	}

	bo := NewBochaProvider(srv.Client(), "bo-key")
	bo.endpoint = srv.URL + "/bocha"
	if hits, err := bo.Search(context.Background(), q); err != nil || len(hits) != 1 || hits[0].Snippet != "中文深度摘要" {
		t.Fatalf("bocha failed: hits=%+v err=%v", hits, err)
	}
}

type stubProvider struct {
	name  string
	hits  []Hit
	err   error
	calls atomic.Int32
}

func (s *stubProvider) Name() string      { return s.name }
func (s *stubProvider) RequiresKey() bool { return false }
func (s *stubProvider) Search(_ context.Context, _ Query) ([]Hit, error) {
	s.calls.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	return s.hits, nil
}

func TestRouter_FallbackCircuitBreakerCacheAndRRF(t *testing.T) {
	exa := &stubProvider{name: "exa_free", err: &RateLimitError{Provider: "exa_free", Status: 429, Detail: "quota"}}
	bing := &stubProvider{
		name: "bing",
		hits: []Hit{
			{Title: "Shared Doc", URL: "https://go.dev/doc/?utm_source=bing", Snippet: "short", Source: "bing"},
			{Title: "Bing Only", URL: "https://example.com/bing", Snippet: "bing snippet", Source: "bing"},
		},
	}
	gh := &stubProvider{
		name: "github",
		hits: []Hit{
			{Title: "Shared Doc", URL: "https://www.go.dev/doc", Snippet: "much longer richer snippet from github", Source: "github"},
			{Title: "Go Repo", URL: "https://github.com/golang/go", Snippet: "★ 125000 · Go", Source: "github"},
		},
	}

	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	router := NewRouter(nil)
	router.nowFn = func() time.Time { return now }
	router.factory = func(name string, _ RuntimeConfig) Provider {
		switch name {
		case "exa_free":
			return exa
		case "bing":
			return bing
		case "github":
			return gh
		default:
			return nil
		}
	}

	// First call: exa_free rate-limits → trips breaker → cascades to bing + vertical github, fuses via RRF.
	resp, err := router.Search(context.Background(), RuntimeConfig{}, Query{Text: "golang generics", Topic: "code", MaxResults: 5})
	if err != nil {
		t.Fatalf("router search failed: %v", err)
	}
	if resp.Cached {
		t.Fatalf("first call must not be cached")
	}
	if len(resp.Hits) != 3 {
		t.Fatalf("expected 3 deduped hits, got %d: %+v", len(resp.Hits), resp.Hits)
	}
	// Shared Doc appears in both bing and github → highest RRF score + richer snippet retained.
	if resp.Hits[0].Title != "Shared Doc" || !strings.Contains(resp.Hits[0].Snippet, "much longer") {
		t.Fatalf("expected RRF fused Shared Doc first, got %+v", resp.Hits[0])
	}
	if !strings.Contains(resp.Hits[0].Source, "bing") || !strings.Contains(resp.Hits[0].Source, "github") {
		t.Fatalf("expected merged sources, got %q", resp.Hits[0].Source)
	}
	if exa.calls.Load() != 1 || bing.calls.Load() != 1 {
		t.Fatalf("unexpected call counts: exa=%d bing=%d", exa.calls.Load(), bing.calls.Load())
	}

	// Second identical call hits LRU cache (0 extra provider calls).
	resp2, err := router.Search(context.Background(), RuntimeConfig{}, Query{Text: "golang generics", Topic: "code", MaxResults: 5})
	if err != nil || !resp2.Cached {
		t.Fatalf("expected cached hit, got cached=%v err=%v", resp2.Cached, err)
	}
	if bing.calls.Load() != 1 {
		t.Fatalf("expected cached response to skip providers, bing calls=%d", bing.calls.Load())
	}

	// Different query within cooldown window skips tripped exa_free immediately.
	_, err = router.Search(context.Background(), RuntimeConfig{}, Query{Text: "golang slices", MaxResults: 5})
	if err != nil {
		t.Fatalf("second query failed: %v", err)
	}
	if exa.calls.Load() != 1 {
		t.Fatalf("expected exa_free circuit breaker to skip call during cooldown, got calls=%d", exa.calls.Load())
	}
}

func TestBingHTMLProvider_RejectsUnrelatedDecoySERP(t *testing.T) {
	decoyHTML := `<html><body><ol id="b_results">
		<li class="b_algo">
			<h2><a href="https://www.worldometers.info/world-population/italy-population/">Italy Population (2026)</a></h2>
			<div class="b_caption"><p>Population of Italy: current, historical, and projected population.</p></div>
		</li>
	</ol></body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(decoyHTML))
	}))
	defer srv.Close()

	p := NewBingHTMLProvider(srv.Client())
	p.endpoint = srv.URL
	_, err := p.Search(context.Background(), NormalizeQuery(Query{Text: "LoRA Without Regret RL"}))
	if !IsRateLimit(err) {
		t.Fatalf("expected RateLimitError for decoy SERP, got: %v", err)
	}
}

func TestDomainFiltersAndNormalization(t *testing.T) {
	if got := NormalizeURL("https://www.Go.Dev/doc/?utm_source=x&a=1#sec"); got != "https://go.dev/doc?a=1" {
		t.Fatalf("NormalizeURL got %q", got)
	}
	if !MatchesDomainFilters("https://pkg.go.dev/net/http", []string{"go.dev"}, nil) {
		t.Fatalf("subdomain should match include domain go.dev")
	}
	if MatchesDomainFilters("https://spam.example.com/x", nil, []string{"example.com"}) {
		t.Fatalf("subdomain should be excluded by example.com")
	}
}
