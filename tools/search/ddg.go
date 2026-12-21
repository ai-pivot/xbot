package search

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/andybalholm/cascadia"
	"golang.org/x/net/html"
)

const defaultDDGLiteEndpoint = "https://lite.duckduckgo.com/lite/"

var (
	ddgSelTR      = cascadia.MustCompile("tr")
	ddgSelLink    = cascadia.MustCompile("a.result-link")
	ddgSelSnippet = cascadia.MustCompile("td.result-snippet")
)

// DDGLiteProvider queries DuckDuckGo's lightweight HTML form endpoint with zero API key.
type DDGLiteProvider struct {
	endpoint string
	client   *http.Client
}

// NewDDGLiteProvider creates a keyless DuckDuckGo Lite search provider.
func NewDDGLiteProvider(client *http.Client) *DDGLiteProvider {
	return &DDGLiteProvider{
		endpoint: defaultDDGLiteEndpoint,
		client:   client,
	}
}

func (p *DDGLiteProvider) Name() string      { return "ddg" }
func (p *DDGLiteProvider) RequiresKey() bool { return false }

func (p *DDGLiteProvider) Search(ctx context.Context, q Query) ([]Hit, error) {
	form := url.Values{}
	form.Set("q", BuildDomainQuery(q))
	if q.Language == "zh" {
		form.Set("kl", "cn-zh")
	}
	switch q.TimeRange {
	case "day":
		form.Set("df", "d")
	case "week":
		form.Set("df", "w")
	case "month":
		form.Set("df", "m")
	case "year":
		form.Set("df", "y")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("ddg request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Referer", "https://lite.duckduckgo.com/")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ddg http: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusAccepted {
		return nil, &RateLimitError{Provider: p.Name(), Status: resp.StatusCode, Detail: "rate limited"}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ddg status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("ddg read: %w", err)
	}

	hits, err := parseDDGLiteHTML(string(body))
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		lower := strings.ToLower(string(body))
		if strings.Contains(lower, "anomaly") || strings.Contains(lower, "captcha") {
			return nil, &RateLimitError{Provider: p.Name(), Detail: "anomaly challenge"}
		}
		return nil, fmt.Errorf("ddg returned 0 hits")
	}
	return hits, nil
}

func parseDDGLiteHTML(rawHTML string) ([]Hit, error) {
	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		return nil, fmt.Errorf("ddg html parse: %w", err)
	}
	rows := ddgSelTR.MatchAll(doc)
	hits := make([]Hit, 0, 10)
	for i := 0; i < len(rows); i++ {
		a := ddgSelLink.MatchFirst(rows[i])
		if a == nil {
			continue
		}
		targetURL := decodeDDGRedirectURL(attrVal(a, "href"))
		if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
			continue
		}
		title := CleanSnippet(nodeText(a), 200)
		if title == "" {
			continue
		}
		snippet := ""
		// DDG Lite puts the snippet in the next <tr>.
		for j := i + 1; j < len(rows) && j <= i+3; j++ {
			if sn := ddgSelSnippet.MatchFirst(rows[j]); sn != nil {
				snippet = CleanSnippet(nodeText(sn), 500)
				break
			}
			if ddgSelLink.MatchFirst(rows[j]) != nil {
				break
			}
		}
		hits = append(hits, Hit{
			Title:   title,
			URL:     targetURL,
			Snippet: snippet,
			Source:  "ddg",
		})
	}
	return hits, nil
}

func decodeDDGRedirectURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if uddg := u.Query().Get("uddg"); uddg != "" {
		if unesc, err := url.QueryUnescape(uddg); err == nil && (strings.HasPrefix(unesc, "http://") || strings.HasPrefix(unesc, "https://")) {
			return unesc
		}
	}
	return raw
}
