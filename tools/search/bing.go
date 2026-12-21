package search

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/andybalholm/cascadia"
	"golang.org/x/net/html"
)

const defaultBingEndpoint = "https://www.bing.com/search"

var (
	bingSelAlgo    = cascadia.MustCompile("li.b_algo")
	bingSelLink    = cascadia.MustCompile("h2 a")
	bingSelSnippet = cascadia.MustCompile(".b_caption p, p.b_lineclamp2, p.b_lineclamp3, p.b_lineclamp4, .b_algoSlug")
)

// BingHTMLProvider scrapes Bing's standard organic search results without an API key.
// It supports both English and Chinese queries (switching mkt=zh-CN automatically)
// and decodes Bing's /ck/a?u=a1... base64 redirect URLs into real target URLs.
type BingHTMLProvider struct {
	endpoint string
	client   *http.Client
}

// NewBingHTMLProvider creates a keyless Bing HTML search provider.
func NewBingHTMLProvider(client *http.Client) *BingHTMLProvider {
	return &BingHTMLProvider{
		endpoint: defaultBingEndpoint,
		client:   client,
	}
}

func (p *BingHTMLProvider) Name() string      { return "bing" }
func (p *BingHTMLProvider) RequiresKey() bool { return false }

func (p *BingHTMLProvider) Search(ctx context.Context, q Query) ([]Hit, error) {
	u, err := url.Parse(p.endpoint)
	if err != nil {
		return nil, fmt.Errorf("bing parse endpoint: %w", err)
	}
	params := u.Query()
	params.Set("q", BuildDomainQuery(q))
	count := q.MaxResults + 4
	if count < 10 {
		count = 10
	}
	params.Set("count", fmt.Sprintf("%d", count))
	if q.Language == "zh" {
		params.Set("mkt", "zh-CN")
		params.Set("setlang", "zh-hans")
	} else {
		params.Set("mkt", "en-US")
		params.Set("setlang", "en")
	}
	switch q.TimeRange {
	case "day":
		params.Set("filters", `ex1:"ez1"`)
	case "week":
		params.Set("filters", `ex1:"ez2"`)
	case "month":
		params.Set("filters", `ex1:"ez3"`)
	}
	u.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("bing request: %w", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	if q.Language == "zh" {
		req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	} else {
		req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("bing http: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &RateLimitError{Provider: p.Name(), Status: resp.StatusCode, Detail: "too many requests"}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("bing status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("bing read: %w", err)
	}

	hits, err := parseBingHTML(string(body))
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		lower := strings.ToLower(string(body))
		if strings.Contains(lower, "captcha") || strings.Contains(lower, "challenge") {
			return nil, &RateLimitError{Provider: p.Name(), Detail: "challenge page returned"}
		}
		return nil, fmt.Errorf("bing returned 0 organic hits")
	}
	// Bing serves unrelated decoy results on flagged datacenter IPs (HTTP 200 with
	// random pages like "Italy Population"). Verify at least one result matches a
	// query term before returning so decoy pages trigger clean fallback.
	if !hitsMatchAnyQueryTerm(q.Text, hits) {
		return nil, &RateLimitError{Provider: p.Name(), Detail: "unrelated decoy SERP detected"}
	}
	return hits, nil
}

func hitsMatchAnyQueryTerm(query string, hits []Hit) bool {
	tokens := extractRelevanceTokens(query)
	if len(tokens) == 0 {
		return true
	}
	for _, h := range hits {
		hay := strings.ToLower(h.Title + " " + h.Snippet + " " + h.URL)
		hayWords := asciiWordSet(hay)
		for _, tok := range tokens {
			if HasChinese(tok) {
				if strings.Contains(hay, tok) {
					return true
				}
			} else if _, ok := hayWords[tok]; ok {
				return true
			}
		}
	}
	return false
}

func asciiWordSet(s string) map[string]struct{} {
	words := make(map[string]struct{})
	var cur []rune
	flush := func() {
		if len(cur) >= 2 {
			words[string(cur)] = struct{}{}
		}
		cur = cur[:0]
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			cur = append(cur, r)
		} else {
			flush()
		}
	}
	flush()
	return words
}

func extractRelevanceTokens(q string) []string {
	var out []string
	var cur []rune
	flushASCII := func() {
		if len(cur) >= 2 {
			w := strings.ToLower(string(cur))
			switch w {
			case "in", "on", "to", "of", "is", "at", "by", "or", "as", "an",
				"the", "and", "for", "with", "about", "how":
			default:
				out = append(out, w)
			}
		}
		cur = cur[:0]
	}
	var han []rune
	flushHan := func() {
		if len(han) == 1 {
			out = append(out, string(han))
		} else {
			for i := 0; i+1 < len(han); i++ {
				out = append(out, string(han[i:i+2]))
			}
		}
		han = han[:0]
	}
	for _, r := range q {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
			flushHan()
			cur = append(cur, r)
		case HasChinese(string(r)):
			flushASCII()
			han = append(han, r)
		default:
			flushASCII()
			flushHan()
		}
	}
	flushASCII()
	flushHan()
	return out
}

func parseBingHTML(rawHTML string) ([]Hit, error) {
	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		return nil, fmt.Errorf("bing html parse: %w", err)
	}
	nodes := bingSelAlgo.MatchAll(doc)
	hits := make([]Hit, 0, len(nodes))
	for _, n := range nodes {
		a := bingSelLink.MatchFirst(n)
		if a == nil {
			continue
		}
		href := attrVal(a, "href")
		targetURL := decodeBingRedirectURL(href)
		if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
			continue
		}
		title := CleanSnippet(nodeText(a), 200)
		if title == "" {
			continue
		}
		snippet := ""
		if sn := bingSelSnippet.MatchFirst(n); sn != nil {
			snippet = CleanSnippet(nodeText(sn), 500)
		}
		hits = append(hits, Hit{
			Title:   title,
			URL:     targetURL,
			Snippet: snippet,
			Source:  "bing",
		})
	}
	return hits, nil
}

// decodeBingRedirectURL resolves Bing's click-tracking redirect wrapper
// (/ck/a?...&u=a1<base64url>) back to the clean destination URL.
func decodeBingRedirectURL(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if !strings.Contains(u.Path, "/ck/a") {
		return raw
	}
	enc := u.Query().Get("u")
	if !strings.HasPrefix(enc, "a1") || len(enc) <= 2 {
		return raw
	}
	b64 := enc[2:]
	decoded, err := base64.RawURLEncoding.DecodeString(b64)
	if err != nil {
		// Pad if needed
		if rem := len(b64) % 4; rem != 0 {
			b64 += strings.Repeat("=", 4-rem)
		}
		decoded, err = base64.URLEncoding.DecodeString(b64)
		if err != nil {
			return raw
		}
	}
	dest := strings.TrimSpace(string(decoded))
	if strings.HasPrefix(dest, "http://") || strings.HasPrefix(dest, "https://") {
		return dest
	}
	return raw
}

func attrVal(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func nodeText(n *html.Node) string {
	if n == nil {
		return ""
	}
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		if cur.Type == html.ElementNode && (cur.Data == "script" || cur.Data == "style") {
			return
		}
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}
