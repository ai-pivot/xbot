package search

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const defaultExaMCPEndpoint = "https://mcp.exa.ai/mcp"

// ExaMCPProvider queries Exa's hosted MCP Streamable-HTTP endpoint.
// It works out-of-the-box with zero API key (free anonymous tier, same endpoint
// used by OpenCode) and automatically upgrades to higher quotas when an
// optional Exa API key is provided.
type ExaMCPProvider struct {
	endpoint string
	apiKey   string
	client   *http.Client
}

// NewExaMCPProvider creates an Exa MCP search provider.
// Pass apiKey="" for the zero-key free tier.
func NewExaMCPProvider(client *http.Client, apiKey string) *ExaMCPProvider {
	return &ExaMCPProvider{
		endpoint: defaultExaMCPEndpoint,
		apiKey:   strings.TrimSpace(apiKey),
		client:   client,
	}
}

func (p *ExaMCPProvider) Name() string {
	if p.apiKey != "" {
		return "exa"
	}
	return "exa_free"
}

func (p *ExaMCPProvider) RequiresKey() bool {
	return p.apiKey != ""
}

type exaMCPRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int             `json:"id"`
	Method  string          `json:"method"`
	Params  exaMCPCallParam `json:"params"`
}

type exaMCPCallParam struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

type exaMCPResponse struct {
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
	Result *struct {
		IsError bool `json:"isError,omitempty"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result,omitempty"`
}

func (p *ExaMCPProvider) Search(ctx context.Context, q Query) ([]Hit, error) {
	queryText := BuildDomainQuery(q)
	if q.Topic == "news" && !strings.Contains(strings.ToLower(queryText), "news") {
		queryText += " news"
	}

	args := map[string]any{
		"query":      queryText,
		"numResults": q.MaxResults,
	}
	if q.TimeRange == "day" || q.TimeRange == "week" {
		args["livecrawl"] = "preferred"
	}

	payload, err := json.Marshal(exaMCPRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "tools/call",
		Params: exaMCPCallParam{
			Name:      "web_search_exa",
			Arguments: args,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("exa_mcp marshal: %w", err)
	}

	target := p.endpoint
	if p.apiKey != "" {
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		target += sep + "exaApiKey=" + url.QueryEscape(p.apiKey)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("exa_mcp request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", "xbot-mcp-client/1.0")

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("exa_mcp http: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("exa_mcp read: %w", err)
	}

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden {
		return nil, &RateLimitError{Provider: p.Name(), Status: resp.StatusCode, Detail: CleanSnippet(string(body), 160)}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("exa_mcp status %d: %s", resp.StatusCode, CleanSnippet(string(body), 200))
	}

	mcpResp, err := decodeExaMCPBody(body)
	if err != nil {
		return nil, err
	}
	if mcpResp.Error != nil {
		msg := mcpResp.Error.Message
		if strings.Contains(strings.ToLower(msg), "rate") || strings.Contains(strings.ToLower(msg), "limit") {
			return nil, &RateLimitError{Provider: p.Name(), Detail: msg}
		}
		return nil, fmt.Errorf("exa_mcp rpc error %d: %s", mcpResp.Error.Code, msg)
	}
	if mcpResp.Result == nil || len(mcpResp.Result.Content) == 0 {
		return nil, fmt.Errorf("exa_mcp empty result")
	}

	var combined strings.Builder
	for _, c := range mcpResp.Result.Content {
		if c.Text != "" {
			if combined.Len() > 0 {
				combined.WriteString("\n\n")
			}
			combined.WriteString(c.Text)
		}
	}
	rawText := combined.String()
	lowerText := strings.ToLower(rawText)
	if mcpResp.Result.IsError {
		if strings.Contains(lowerText, "ratelimited") || strings.Contains(lowerText, "rate limit") || strings.Contains(lowerText, "too many") {
			return nil, &RateLimitError{Provider: p.Name(), Detail: CleanSnippet(rawText, 180)}
		}
		return nil, fmt.Errorf("exa_mcp tool error: %s", CleanSnippet(rawText, 180))
	}

	hits := parseExaMCPText(rawText, p.Name())
	if len(hits) == 0 {
		if strings.Contains(lowerText, "ratelimited") || strings.Contains(lowerText, "rate limit") {
			return nil, &RateLimitError{Provider: p.Name(), Detail: CleanSnippet(rawText, 180)}
		}
		return nil, fmt.Errorf("exa_mcp returned no parseable hits")
	}
	return hits, nil
}

func decodeExaMCPBody(body []byte) (*exaMCPResponse, error) {
	trimmed := bytes.TrimSpace(body)
	// Plain JSON response
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var out exaMCPResponse
		if err := json.Unmarshal(trimmed, &out); err != nil {
			return nil, fmt.Errorf("exa_mcp json: %w", err)
		}
		return &out, nil
	}
	// Streamable HTTP SSE format: lines starting with "data: "
	scanner := bufio.NewScanner(bytes.NewReader(trimmed))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var lastErr error
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var out exaMCPResponse
		if err := json.Unmarshal([]byte(data), &out); err == nil {
			if out.Result != nil || out.Error != nil {
				return &out, nil
			}
		} else {
			lastErr = err
		}
	}
	if lastErr != nil {
		return nil, fmt.Errorf("exa_mcp sse decode: %w", lastErr)
	}
	return nil, fmt.Errorf("exa_mcp: no json payload found in response")
}

// parseExaMCPText parses Exa MCP markdown/key-value blocks:
//
//	Title: ...
//	URL: https://...
//	Published: ...
//	Author: ...
//	Highlights:
//	...
func parseExaMCPText(text, source string) []Hit {
	lines := strings.Split(text, "\n")
	var hits []Hit
	var cur *Hit
	var bodyBuf strings.Builder
	inBody := false

	flush := func() {
		if cur == nil {
			return
		}
		if cur.URL != "" {
			if cur.Title == "" {
				cur.Title = cur.URL
			}
			cur.Snippet = CleanSnippet(bodyBuf.String(), 600)
			cur.Source = source
			hits = append(hits, *cur)
		}
		cur = nil
		bodyBuf.Reset()
		inBody = false
	}

	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		switch {
		case strings.HasPrefix(line, "Title:"):
			flush()
			cur = &Hit{Title: strings.TrimSpace(strings.TrimPrefix(line, "Title:"))}
		case cur != nil && strings.HasPrefix(line, "URL:"):
			cur.URL = strings.TrimSpace(strings.TrimPrefix(line, "URL:"))
			inBody = false
		case cur != nil && strings.HasPrefix(line, "Published:"):
			pub := strings.TrimSpace(strings.TrimPrefix(line, "Published:"))
			if pub != "" && !strings.EqualFold(pub, "N/A") {
				cur.PublishedAt = pub
			}
			inBody = false
		case cur != nil && strings.HasPrefix(line, "Published Date:"):
			pub := strings.TrimSpace(strings.TrimPrefix(line, "Published Date:"))
			if pub != "" && !strings.EqualFold(pub, "N/A") {
				cur.PublishedAt = pub
			}
			inBody = false
		case cur != nil && strings.HasPrefix(line, "Author:"):
			inBody = false
		case cur != nil && (strings.HasPrefix(line, "Highlights:") || strings.HasPrefix(line, "Text:") || strings.HasPrefix(line, "Summary:")):
			inBody = true
			rest := line[strings.IndexByte(line, ':')+1:]
			rest = strings.TrimSpace(rest)
			if rest != "" {
				bodyBuf.WriteString(rest)
				bodyBuf.WriteByte(' ')
			}
		case cur != nil && inBody:
			if line != "" && line != "---" {
				bodyBuf.WriteString(line)
				bodyBuf.WriteByte(' ')
			}
		}
	}
	flush()
	return hits
}
