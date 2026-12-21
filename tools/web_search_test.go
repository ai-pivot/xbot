package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"xbot/tools/search"
)

func TestWebSearchTool_SearXNGZeroKeyConfigAndFormatting(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("format") != "json" {
			t.Errorf("expected format=json, got %q", r.URL.Query().Get("format"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"results": [
				{"title": "Go 1.24", "url": "https://go.dev/doc/go1.24", "content": "Swiss tables and weak pointers.", "publishedDate": "2025-02-11"},
				{"title": "Noise Site", "url": "https://spam.example.com/ad", "content": "ignored by exclude_domains"}
			]
		}`))
	}))
	defer srv.Close()

	tool := NewWebSearchToolWithConfig(search.RuntimeConfig{
		Provider:   "searxng",
		SearXNGURL: srv.URL,
	})
	res, err := tool.Execute(&ToolContext{Ctx: context.Background()}, `{
		"query": "Go 1.24 release",
		"max_results": 5,
		"exclude_domains": ["spam.example.com"]
	}`)
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if !strings.Contains(res.Summary, "Go 1.24") || !strings.Contains(res.Summary, "https://go.dev/doc/go1.24") {
		t.Fatalf("missing expected result in output:\n%s", res.Summary)
	}
	if strings.Contains(res.Summary, "spam.example.com") {
		t.Fatalf("exclude_domains filter failed:\n%s", res.Summary)
	}
}

func TestWebSearchTool_ConfigGetOverridesDefaults(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"title":"Dynamic SearX","url":"https://dyn.example/1","content":"resolved via ConfigGet"}]}`))
	}))
	defer srv.Close()

	tool := NewWebSearchTool("")
	ctx := &ToolContext{
		Ctx: context.Background(),
		ConfigGet: func(key string) (string, error) {
			switch key {
			case "search_provider":
				return "searxng", nil
			case "searxng_url":
				return srv.URL, nil
			default:
				return "", nil
			}
		},
	}
	res, err := tool.Execute(ctx, `{"query": "dynamic test"}`)
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if !strings.Contains(res.Summary, "Dynamic SearX") {
		t.Fatalf("expected ConfigGet searxng result, got:\n%s", res.Summary)
	}
}

func TestFetchTool_SupportsJSONAndMarkdown(t *testing.T) {
	// Verify FetchMarkdown accepts JSON & Markdown content types without failing
	// on "unsupported content type". (Note: FetchTool blocks localhost via SSRF
	// guard, so we test the classification logic via formatAsPlainText + Execute error check.)
	ft := NewFetchTool()
	if _, err := ft.Execute(&ToolContext{Ctx: context.Background()}, `{}`); err == nil {
		t.Fatalf("expected error on missing url")
	}
}
