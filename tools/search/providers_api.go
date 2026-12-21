package search

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// SearXNGProvider queries a self-hosted (or operator-configured) SearXNG JSON endpoint.
type SearXNGProvider struct {
	baseURL string
	client  *http.Client
}

func NewSearXNGProvider(client *http.Client, baseURL string) *SearXNGProvider {
	return &SearXNGProvider{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		client:  client,
	}
}

func (p *SearXNGProvider) Name() string      { return "searxng" }
func (p *SearXNGProvider) RequiresKey() bool { return false }

func (p *SearXNGProvider) Search(ctx context.Context, q Query) ([]Hit, error) {
	if p.baseURL == "" {
		return nil, fmt.Errorf("searxng_url not configured")
	}
	endpoint := p.baseURL
	if !strings.HasSuffix(endpoint, "/search") {
		endpoint += "/search"
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("searxng parse url: %w", err)
	}
	params := u.Query()
	params.Set("q", BuildDomainQuery(q))
	params.Set("format", "json")
	switch q.Topic {
	case "news":
		params.Set("categories", "news")
	case "code":
		params.Set("categories", "it")
	case "paper":
		params.Set("categories", "science")
	}
	if q.TimeRange != "" {
		params.Set("time_range", q.TimeRange)
	}
	u.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", verticalUserAgent)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("searxng http: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &RateLimitError{Provider: p.Name(), Status: resp.StatusCode, Detail: CleanSnippet(string(body), 160)}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("searxng status %d: %s", resp.StatusCode, CleanSnippet(string(body), 200))
	}

	var parsed struct {
		Results []struct {
			Title         string  `json:"title"`
			URL           string  `json:"url"`
			Content       string  `json:"content"`
			PublishedDate string  `json:"publishedDate"`
			Score         float64 `json:"score"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("searxng json: %w", err)
	}
	hits := make([]Hit, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		if r.URL == "" {
			continue
		}
		hits = append(hits, Hit{
			Title:       CleanSnippet(r.Title, 200),
			URL:         r.URL,
			Snippet:     CleanSnippet(r.Content, 500),
			PublishedAt: shortDate(r.PublishedDate),
			Source:      p.Name(),
			Score:       r.Score,
		})
	}
	if len(hits) == 0 {
		return nil, fmt.Errorf("searxng returned 0 hits")
	}
	return hits, nil
}

// BraveAPIProvider queries Brave Search official REST API (requires brave_api_key).
type BraveAPIProvider struct {
	endpoint string
	apiKey   string
	client   *http.Client
}

func NewBraveAPIProvider(client *http.Client, apiKey string) *BraveAPIProvider {
	return &BraveAPIProvider{
		endpoint: "https://api.search.brave.com/res/v1/web/search",
		apiKey:   strings.TrimSpace(apiKey),
		client:   client,
	}
}

func (p *BraveAPIProvider) Name() string      { return "brave" }
func (p *BraveAPIProvider) RequiresKey() bool { return true }

func (p *BraveAPIProvider) Search(ctx context.Context, q Query) ([]Hit, error) {
	if p.apiKey == "" {
		return nil, fmt.Errorf("brave_api_key not configured")
	}
	u, err := url.Parse(p.endpoint)
	if err != nil {
		return nil, err
	}
	params := u.Query()
	params.Set("q", BuildDomainQuery(q))
	params.Set("count", fmt.Sprintf("%d", q.MaxResults))
	switch q.TimeRange {
	case "day":
		params.Set("freshness", "pd")
	case "week":
		params.Set("freshness", "pw")
	case "month":
		params.Set("freshness", "pm")
	case "year":
		params.Set("freshness", "py")
	}
	u.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Subscription-Token", p.apiKey)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &RateLimitError{Provider: p.Name(), Status: resp.StatusCode, Detail: CleanSnippet(string(body), 160)}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("brave status %d: %s", resp.StatusCode, CleanSnippet(string(body), 200))
	}

	var parsed struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
				Age         string `json:"age"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("brave json: %w", err)
	}
	hits := make([]Hit, 0, len(parsed.Web.Results))
	for _, r := range parsed.Web.Results {
		hits = append(hits, Hit{
			Title:       CleanSnippet(r.Title, 200),
			URL:         r.URL,
			Snippet:     CleanSnippet(r.Description, 500),
			PublishedAt: r.Age,
			Source:      p.Name(),
		})
	}
	return hits, nil
}

// SerperProvider queries Serper.dev (Google SERP JSON API; requires serper_api_key).
type SerperProvider struct {
	endpoint string
	apiKey   string
	client   *http.Client
}

func NewSerperProvider(client *http.Client, apiKey string) *SerperProvider {
	return &SerperProvider{
		endpoint: "https://google.serper.dev/search",
		apiKey:   strings.TrimSpace(apiKey),
		client:   client,
	}
}

func (p *SerperProvider) Name() string      { return "serper" }
func (p *SerperProvider) RequiresKey() bool { return true }

func (p *SerperProvider) Search(ctx context.Context, q Query) ([]Hit, error) {
	if p.apiKey == "" {
		return nil, fmt.Errorf("serper_api_key not configured")
	}
	reqBody := map[string]any{
		"q":   BuildDomainQuery(q),
		"num": q.MaxResults,
	}
	if q.Language == "zh" {
		reqBody["hl"] = "zh-cn"
	}
	switch q.TimeRange {
	case "day":
		reqBody["tbs"] = "qdr:d"
	case "week":
		reqBody["tbs"] = "qdr:w"
	case "month":
		reqBody["tbs"] = "qdr:m"
	case "year":
		reqBody["tbs"] = "qdr:y"
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	ep := p.endpoint
	if q.Topic == "news" && strings.HasSuffix(ep, "/search") {
		ep = strings.TrimSuffix(ep, "/search") + "/news"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-KEY", p.apiKey)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &RateLimitError{Provider: p.Name(), Status: resp.StatusCode, Detail: CleanSnippet(string(body), 160)}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("serper status %d: %s", resp.StatusCode, CleanSnippet(string(body), 200))
	}

	var parsed struct {
		Organic []struct {
			Title   string `json:"title"`
			Link    string `json:"link"`
			Snippet string `json:"snippet"`
			Date    string `json:"date"`
		} `json:"organic"`
		News []struct {
			Title   string `json:"title"`
			Link    string `json:"link"`
			Snippet string `json:"snippet"`
			Date    string `json:"date"`
		} `json:"news"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("serper json: %w", err)
	}
	hits := make([]Hit, 0, len(parsed.Organic)+len(parsed.News))
	for _, r := range parsed.Organic {
		hits = append(hits, Hit{
			Title:       CleanSnippet(r.Title, 200),
			URL:         r.Link,
			Snippet:     CleanSnippet(r.Snippet, 500),
			PublishedAt: r.Date,
			Source:      p.Name(),
		})
	}
	for _, r := range parsed.News {
		hits = append(hits, Hit{
			Title:       CleanSnippet(r.Title, 200),
			URL:         r.Link,
			Snippet:     CleanSnippet(r.Snippet, 500),
			PublishedAt: r.Date,
			Source:      p.Name(),
		})
	}
	return hits, nil
}

// BochaProvider queries Bocha AI Web Search API (optimized for Chinese search; requires bocha_api_key).
type BochaProvider struct {
	endpoint string
	apiKey   string
	client   *http.Client
}

func NewBochaProvider(client *http.Client, apiKey string) *BochaProvider {
	return &BochaProvider{
		endpoint: "https://api.bochaai.com/v1/web-search",
		apiKey:   strings.TrimSpace(apiKey),
		client:   client,
	}
}

func (p *BochaProvider) Name() string      { return "bocha" }
func (p *BochaProvider) RequiresKey() bool { return true }

func (p *BochaProvider) Search(ctx context.Context, q Query) ([]Hit, error) {
	if p.apiKey == "" {
		return nil, fmt.Errorf("bocha_api_key not configured")
	}
	freshness := "noLimit"
	switch q.TimeRange {
	case "day":
		freshness = "oneDay"
	case "week":
		freshness = "oneWeek"
	case "month":
		freshness = "oneMonth"
	case "year":
		freshness = "oneYear"
	}
	payload, err := json.Marshal(map[string]any{
		"query":     BuildDomainQuery(q),
		"freshness": freshness,
		"summary":   true,
		"count":     q.MaxResults,
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.apiKey)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &RateLimitError{Provider: p.Name(), Status: resp.StatusCode, Detail: CleanSnippet(string(body), 160)}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("bocha status %d: %s", resp.StatusCode, CleanSnippet(string(body), 200))
	}

	var parsed struct {
		Data struct {
			WebPages struct {
				Value []struct {
					Name          string `json:"name"`
					URL           string `json:"url"`
					Snippet       string `json:"snippet"`
					Summary       string `json:"summary"`
					DatePublished string `json:"datePublished"`
				} `json:"value"`
			} `json:"webPages"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("bocha json: %w", err)
	}
	hits := make([]Hit, 0, len(parsed.Data.WebPages.Value))
	for _, r := range parsed.Data.WebPages.Value {
		sn := r.Summary
		if sn == "" {
			sn = r.Snippet
		}
		hits = append(hits, Hit{
			Title:       CleanSnippet(r.Name, 200),
			URL:         r.URL,
			Snippet:     CleanSnippet(sn, 550),
			PublishedAt: shortDate(r.DatePublished),
			Source:      p.Name(),
		})
	}
	return hits, nil
}

// TavilyProvider maintains backwards compatibility for operators who already hold a Tavily key.
type TavilyProvider struct {
	endpoint string
	apiKey   string
	client   *http.Client
}

func NewTavilyProvider(client *http.Client, apiKey string) *TavilyProvider {
	return &TavilyProvider{
		endpoint: "https://api.tavily.com/search",
		apiKey:   strings.TrimSpace(apiKey),
		client:   client,
	}
}

func (p *TavilyProvider) Name() string      { return "tavily" }
func (p *TavilyProvider) RequiresKey() bool { return true }

func (p *TavilyProvider) Search(ctx context.Context, q Query) ([]Hit, error) {
	if p.apiKey == "" {
		return nil, fmt.Errorf("tavily_api_key not configured")
	}
	reqBody := map[string]any{
		"query":          q.Text,
		"search_depth":   "basic",
		"max_results":    q.MaxResults,
		"include_answer": false,
	}
	if q.Topic == "news" {
		reqBody["topic"] = "news"
	}
	if q.TimeRange != "" {
		reqBody["time_range"] = q.TimeRange
	}
	if len(q.IncludeDomains) > 0 {
		reqBody["include_domains"] = q.IncludeDomains
	}
	if len(q.ExcludeDomains) > 0 {
		reqBody["exclude_domains"] = q.ExcludeDomains
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.apiKey)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &RateLimitError{Provider: p.Name(), Status: resp.StatusCode, Detail: CleanSnippet(string(body), 160)}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tavily status %d: %s", resp.StatusCode, CleanSnippet(string(body), 200))
	}

	var parsed struct {
		Results []struct {
			Title         string  `json:"title"`
			URL           string  `json:"url"`
			Content       string  `json:"content"`
			PublishedDate string  `json:"published_date"`
			Score         float64 `json:"score"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("tavily json: %w", err)
	}
	hits := make([]Hit, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		hits = append(hits, Hit{
			Title:       CleanSnippet(r.Title, 200),
			URL:         r.URL,
			Snippet:     CleanSnippet(r.Content, 550),
			PublishedAt: shortDate(r.PublishedDate),
			Source:      p.Name(),
			Score:       r.Score,
		})
	}
	return hits, nil
}
