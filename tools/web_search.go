package tools

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"xbot/llm"
	"xbot/tools/search"
)

// WebSearchTool is XBot's multi-engine web search tool.
//
// It works out-of-the-box with ZERO API keys (auto-routing across Exa Free MCP,
// Bing HTML, DuckDuckGo Lite, plus keyless vertical sources for code/papers) and
// seamlessly upgrades to self-hosted SearXNG or keyed providers (Exa, Brave,
// Serper, Bocha, Tavily) whenever configured in user settings or config.json.
type WebSearchTool struct {
	mu       sync.RWMutex
	defaults search.RuntimeConfig
	router   *search.Router
	fetcher  *FetchTool
}

// NewWebSearchTool creates a WebSearchTool with an optional legacy Tavily key fallback.
func NewWebSearchTool(tavilyKey string) *WebSearchTool {
	return NewWebSearchToolWithConfig(search.RuntimeConfig{
		Provider:     "auto",
		TavilyAPIKey: tavilyKey,
	})
}

// NewWebSearchToolWithConfig creates a WebSearchTool with full config.json defaults.
func NewWebSearchToolWithConfig(defaults search.RuntimeConfig) *WebSearchTool {
	return &WebSearchTool{
		defaults: defaults,
		router:   search.NewRouter(nil),
		fetcher:  NewFetchTool(),
	}
}

// SetAPIKey updates the legacy Tavily API key default at runtime.
func (t *WebSearchTool) SetAPIKey(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.defaults.TavilyAPIKey = key
}

// SetDefaults replaces the config.json fallback defaults at runtime.
func (t *WebSearchTool) SetDefaults(defaults search.RuntimeConfig) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.defaults = defaults
}

func (t *WebSearchTool) Name() string {
	return "WebSearch"
}

func (t *WebSearchTool) Description() string {
	return `Search the web for real-time documentation, news, code, and papers (works out-of-the-box with zero API keys, and automatically uses configured SearXNG/Exa/Brave/Serper/Bocha/Tavily engines).
Parameters (JSON):
  - query: string, search query (required)
  - topic: string, "general" | "news" | "code" | "paper" (optional, default: "general"; "code" adds GitHub+StackOverflow, "paper" adds arXiv)
  - time_range: string, "day" | "week" | "month" | "year" (optional)
  - max_results: number, 1-15 (optional, default: 6)
  - include_domains: string[], limit results to these domains (optional, e.g. ["go.dev", "github.com"])
  - exclude_domains: string[], exclude these domains (optional)
  - fetch_top: number, 0-3 (optional, default: 0; when > 0, concurrently fetches top N pages as clean Markdown)
Example: {"query": "Go 1.24 swiss tables map", "topic": "code", "max_results": 6}`
}

func (t *WebSearchTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		{Name: "query", Type: "string", Description: "The search query to look up on the web", Required: true},
		{Name: "topic", Type: "string", Description: "Search vertical: 'general', 'news', 'code', or 'paper'", Required: false},
		{Name: "time_range", Type: "string", Description: "Recency filter: 'day', 'week', 'month', or 'year'", Required: false},
		{Name: "max_results", Type: "number", Description: "Maximum number of results (1-15, default 6)", Required: false},
		{Name: "include_domains", Type: "array", Items: &llm.ToolParamItems{Type: "string"}, Description: "Only include results from these domains", Required: false},
		{Name: "exclude_domains", Type: "array", Items: &llm.ToolParamItems{Type: "string"}, Description: "Exclude results from these domains", Required: false},
		{Name: "fetch_top", Type: "number", Description: "Concurrently fetch full Markdown content of top N results (0-3, default 0)", Required: false},
	}
}

func (t *WebSearchTool) resolveConfig(ctx *ToolContext) search.RuntimeConfig {
	t.mu.RLock()
	cfg := t.defaults
	t.mu.RUnlock()

	if ctx == nil || ctx.ConfigGet == nil {
		return cfg
	}
	read := func(key, fallback string) string {
		if val, err := ctx.ConfigGet(key); err == nil && strings.TrimSpace(val) != "" {
			return strings.TrimSpace(val)
		}
		return fallback
	}
	cfg.Provider = read("search_provider", cfg.Provider)
	cfg.SearXNGURL = read("searxng_url", cfg.SearXNGURL)
	cfg.ExaAPIKey = read("exa_api_key", cfg.ExaAPIKey)
	cfg.BraveAPIKey = read("brave_api_key", cfg.BraveAPIKey)
	cfg.SerperAPIKey = read("serper_api_key", cfg.SerperAPIKey)
	cfg.BochaAPIKey = read("bocha_api_key", cfg.BochaAPIKey)
	cfg.TavilyAPIKey = read("tavily_api_key", cfg.TavilyAPIKey)
	return cfg
}

// TestSearch runs a live, uncached probe using the provided runtime config.
// Used by the Web Settings UI ("Test Search") to verify provider connectivity.
func (t *WebSearchTool) TestSearch(ctx context.Context, cfg search.RuntimeConfig, query string) (*search.Response, error) {
	if strings.TrimSpace(query) == "" {
		query = "Go programming language"
	}
	return t.router.Test(ctx, cfg, search.Query{
		Text:       query,
		MaxResults: 3,
		Topic:      "general",
	})
}

func (t *WebSearchTool) Execute(ctx *ToolContext, input string) (*ToolResult, error) {
	params, err := parseToolArgs[struct {
		Query          string   `json:"query"`
		Topic          string   `json:"topic"`
		TimeRange      string   `json:"time_range"`
		MaxResults     int      `json:"max_results"`
		IncludeDomains []string `json:"include_domains"`
		ExcludeDomains []string `json:"exclude_domains"`
		FetchTop       int      `json:"fetch_top"`
		// Legacy Tavily params accepted silently for backwards compatibility.
		SearchDepth   string `json:"search_depth"`
		IncludeAnswer *bool  `json:"include_answer"`
	}](input)
	if err != nil {
		return nil, err
	}

	if strings.TrimSpace(params.Query) == "" {
		return nil, fmt.Errorf("query is required")
	}

	reqCtx := context.Background()
	if ctx != nil && ctx.Ctx != nil {
		reqCtx = ctx.Ctx
	}

	cfg := t.resolveConfig(ctx)
	resp, err := t.router.Search(reqCtx, cfg, search.Query{
		Text:           params.Query,
		Topic:          params.Topic,
		TimeRange:      params.TimeRange,
		MaxResults:     params.MaxResults,
		IncludeDomains: params.IncludeDomains,
		ExcludeDomains: params.ExcludeDomains,
	})
	if err != nil {
		return nil, err
	}

	fetchTop := params.FetchTop
	if fetchTop < 0 {
		fetchTop = 0
	}
	if fetchTop > 3 {
		fetchTop = 3
	}
	var fetchedBodies map[int]string
	if fetchTop > 0 && len(resp.Hits) > 0 && t.fetcher != nil {
		fetchedBodies = t.fetchTopPages(reqCtx, resp.Hits, fetchTop)
	}

	return NewResult(formatSearchResponse(resp, fetchedBodies)), nil
}

func (t *WebSearchTool) fetchTopPages(parentCtx context.Context, hits []search.Hit, n int) map[int]string {
	if n > len(hits) {
		n = len(hits)
	}
	fetchCtx, cancel := context.WithTimeout(parentCtx, 12*time.Second)
	defer cancel()

	out := make(map[int]string, n)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		i := i
		targetURL := hits[i].URL
		wg.Add(1)
		go func() {
			defer wg.Done()
			md, err := t.fetcher.FetchMarkdown(&ToolContext{Ctx: fetchCtx}, targetURL, 2000)
			if err != nil || strings.TrimSpace(md) == "" {
				return
			}
			mu.Lock()
			out[i] = md
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

func formatSearchResponse(resp *search.Response, fetched map[int]string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# Web Search: %s\n", resp.Query)
	if len(resp.ProvidersUsed) > 0 {
		cacheTag := ""
		if resp.Cached {
			cacheTag = " · cached"
		}
		fmt.Fprintf(&sb, "_Engines: %s (%dms%s)_\n\n", strings.Join(resp.ProvidersUsed, ", "), resp.ElapsedMs, cacheTag)
	} else {
		sb.WriteString("\n")
	}

	if len(resp.Hits) == 0 {
		sb.WriteString("No results found.\n")
		return sb.String()
	}

	for i, h := range resp.Hits {
		fmt.Fprintf(&sb, "### %d. %s\n", i+1, h.Title)
		meta := fmt.Sprintf("**URL:** %s", h.URL)
		if h.PublishedAt != "" {
			meta += fmt.Sprintf("  |  **Date:** %s", h.PublishedAt)
		}
		if h.Source != "" {
			meta += fmt.Sprintf("  |  **Source:** %s", h.Source)
		}
		sb.WriteString(meta + "\n\n")
		if h.Snippet != "" {
			sb.WriteString(h.Snippet)
			sb.WriteString("\n\n")
		}
		if body, ok := fetched[i]; ok && body != "" {
			sb.WriteString("<details><summary>Fetched Page Content</summary>\n\n")
			sb.WriteString(body)
			sb.WriteString("\n</details>\n\n")
		}
	}

	return sb.String()
}
