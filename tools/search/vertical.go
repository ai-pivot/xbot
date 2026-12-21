package search

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const verticalUserAgent = "xbot/1.0 (+https://github.com/ai-pivot/xbot)"

// GitHubProvider searches GitHub repositories via the public keyless REST API.
type GitHubProvider struct {
	endpoint string
	client   *http.Client
}

func NewGitHubProvider(client *http.Client) *GitHubProvider {
	return &GitHubProvider{
		endpoint: "https://api.github.com/search/repositories",
		client:   client,
	}
}

func (p *GitHubProvider) Name() string      { return "github" }
func (p *GitHubProvider) RequiresKey() bool { return false }

func (p *GitHubProvider) Search(ctx context.Context, q Query) ([]Hit, error) {
	u, err := url.Parse(p.endpoint)
	if err != nil {
		return nil, err
	}
	params := u.Query()
	params.Set("q", q.Text)
	limit := q.MaxResults
	if limit > 6 {
		limit = 6
	}
	params.Set("per_page", fmt.Sprintf("%d", limit))
	u.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", verticalUserAgent)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden {
		return nil, &RateLimitError{Provider: p.Name(), Status: resp.StatusCode, Detail: "github rate limit"}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1*1024*1024))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Items []struct {
			FullName    string `json:"full_name"`
			HTMLURL     string `json:"html_url"`
			Description string `json:"description"`
			Language    string `json:"language"`
			Stars       int    `json:"stargazers_count"`
			UpdatedAt   string `json:"updated_at"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	hits := make([]Hit, 0, len(parsed.Items))
	for _, it := range parsed.Items {
		meta := fmt.Sprintf("★ %d", it.Stars)
		if it.Language != "" {
			meta += " · " + it.Language
		}
		snippet := meta
		if it.Description != "" {
			snippet = meta + " — " + it.Description
		}
		hits = append(hits, Hit{
			Title:       it.FullName,
			URL:         it.HTMLURL,
			Snippet:     CleanSnippet(snippet, 400),
			PublishedAt: shortDate(it.UpdatedAt),
			Source:      p.Name(),
		})
	}
	return hits, nil
}

// StackOverflowProvider searches StackOverflow questions via the keyless StackExchange API.
type StackOverflowProvider struct {
	endpoint string
	client   *http.Client
}

func NewStackOverflowProvider(client *http.Client) *StackOverflowProvider {
	return &StackOverflowProvider{
		endpoint: "https://api.stackexchange.com/2.3/search/advanced",
		client:   client,
	}
}

func (p *StackOverflowProvider) Name() string      { return "stackoverflow" }
func (p *StackOverflowProvider) RequiresKey() bool { return false }

func (p *StackOverflowProvider) Search(ctx context.Context, q Query) ([]Hit, error) {
	u, err := url.Parse(p.endpoint)
	if err != nil {
		return nil, err
	}
	params := u.Query()
	params.Set("order", "desc")
	params.Set("sort", "relevance")
	params.Set("q", q.Text)
	params.Set("site", "stackoverflow")
	limit := q.MaxResults
	if limit > 6 {
		limit = 6
	}
	params.Set("pagesize", fmt.Sprintf("%d", limit))
	u.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", verticalUserAgent)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusBadRequest {
		return nil, &RateLimitError{Provider: p.Name(), Status: resp.StatusCode, Detail: "stackexchange throttle"}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("stackoverflow status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1*1024*1024))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Items []struct {
			Title       string   `json:"title"`
			Link        string   `json:"link"`
			Score       int      `json:"score"`
			AnswerCount int      `json:"answer_count"`
			IsAnswered  bool     `json:"is_answered"`
			Tags        []string `json:"tags"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	hits := make([]Hit, 0, len(parsed.Items))
	for _, it := range parsed.Items {
		status := "unanswered"
		if it.IsAnswered {
			status = "answered"
		}
		snippet := fmt.Sprintf("score %d · %d answers (%s)", it.Score, it.AnswerCount, status)
		if len(it.Tags) > 0 {
			snippet += " · tags: " + strings.Join(it.Tags, ", ")
		}
		hits = append(hits, Hit{
			Title:   CleanSnippet(it.Title, 200),
			URL:     it.Link,
			Snippet: snippet,
			Source:  p.Name(),
		})
	}
	return hits, nil
}

// ArxivProvider searches arXiv preprints via the public Atom XML API (zero key).
type ArxivProvider struct {
	endpoint string
	client   *http.Client
}

func NewArxivProvider(client *http.Client) *ArxivProvider {
	return &ArxivProvider{
		endpoint: "https://export.arxiv.org/api/query",
		client:   client,
	}
}

func (p *ArxivProvider) Name() string      { return "arxiv" }
func (p *ArxivProvider) RequiresKey() bool { return false }

type arxivFeed struct {
	Entries []struct {
		ID        string `xml:"id"`
		Title     string `xml:"title"`
		Summary   string `xml:"summary"`
		Published string `xml:"published"`
		Authors   []struct {
			Name string `xml:"name"`
		} `xml:"author"`
	} `xml:"entry"`
}

func (p *ArxivProvider) Search(ctx context.Context, q Query) ([]Hit, error) {
	u, err := url.Parse(p.endpoint)
	if err != nil {
		return nil, err
	}
	params := u.Query()
	params.Set("search_query", "all:"+q.Text)
	limit := q.MaxResults
	if limit > 8 {
		limit = 8
	}
	params.Set("max_results", fmt.Sprintf("%d", limit))
	u.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", verticalUserAgent)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &RateLimitError{Provider: p.Name(), Status: resp.StatusCode, Detail: "arxiv rate limit"}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("arxiv status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, err
	}
	var feed arxivFeed
	if err := xml.Unmarshal(body, &feed); err != nil {
		return nil, fmt.Errorf("arxiv xml: %w", err)
	}
	hits := make([]Hit, 0, len(feed.Entries))
	for _, e := range feed.Entries {
		if e.ID == "" {
			continue
		}
		var authors []string
		for i, a := range e.Authors {
			if i >= 3 {
				authors = append(authors, "et al.")
				break
			}
			if name := strings.TrimSpace(a.Name); name != "" {
				authors = append(authors, name)
			}
		}
		prefix := ""
		if len(authors) > 0 {
			prefix = strings.Join(authors, ", ") + " — "
		}
		hits = append(hits, Hit{
			Title:       CleanSnippet(e.Title, 200),
			URL:         strings.TrimSpace(e.ID),
			Snippet:     CleanSnippet(prefix+e.Summary, 500),
			PublishedAt: shortDate(e.Published),
			Source:      p.Name(),
		})
	}
	return hits, nil
}

// WikipediaProvider searches English or Chinese Wikipedia via the public MediaWiki API.
type WikipediaProvider struct {
	enEndpoint string
	zhEndpoint string
	client     *http.Client
}

func NewWikipediaProvider(client *http.Client) *WikipediaProvider {
	return &WikipediaProvider{
		enEndpoint: "https://en.wikipedia.org/w/api.php",
		zhEndpoint: "https://zh.wikipedia.org/w/api.php",
		client:     client,
	}
}

func (p *WikipediaProvider) Name() string      { return "wikipedia" }
func (p *WikipediaProvider) RequiresKey() bool { return false }

func (p *WikipediaProvider) Search(ctx context.Context, q Query) ([]Hit, error) {
	ep := p.enEndpoint
	host := "en.wikipedia.org"
	if q.Language == "zh" {
		ep = p.zhEndpoint
		host = "zh.wikipedia.org"
	}
	u, err := url.Parse(ep)
	if err != nil {
		return nil, err
	}
	params := u.Query()
	params.Set("action", "query")
	params.Set("list", "search")
	params.Set("srsearch", q.Text)
	params.Set("format", "json")
	limit := q.MaxResults
	if limit > 5 {
		limit = 5
	}
	params.Set("srlimit", fmt.Sprintf("%d", limit))
	u.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", verticalUserAgent)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden {
		return nil, &RateLimitError{Provider: p.Name(), Status: resp.StatusCode, Detail: "wikipedia throttle"}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("wikipedia status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1*1024*1024))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Query struct {
			Search []struct {
				Title     string `json:"title"`
				Snippet   string `json:"snippet"`
				Timestamp string `json:"timestamp"`
			} `json:"search"`
		} `json:"query"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	hits := make([]Hit, 0, len(parsed.Query.Search))
	for _, it := range parsed.Query.Search {
		pageURL := fmt.Sprintf("https://%s/wiki/%s", host, url.PathEscape(strings.ReplaceAll(it.Title, " ", "_")))
		hits = append(hits, Hit{
			Title:       it.Title,
			URL:         pageURL,
			Snippet:     CleanSnippet(stripHTMLTags(it.Snippet), 400),
			PublishedAt: shortDate(it.Timestamp),
			Source:      p.Name(),
		})
	}
	return hits, nil
}

func stripHTMLTags(s string) string {
	var b strings.Builder
	inTag := false
	for _, r := range s {
		switch r {
		case '<':
			inTag = true
		case '>':
			inTag = false
		default:
			if !inTag {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

func shortDate(iso string) string {
	iso = strings.TrimSpace(iso)
	if len(iso) >= 10 {
		return iso[:10]
	}
	return iso
}
