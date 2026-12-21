package search

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode"
)

// Query describes a normalized web search request across all providers.
type Query struct {
	Text           string   `json:"query"`
	MaxResults     int      `json:"max_results,omitempty"`
	Topic          string   `json:"topic,omitempty"`           // general | news | code | paper
	TimeRange      string   `json:"time_range,omitempty"`      // "" | day | week | month | year
	IncludeDomains []string `json:"include_domains,omitempty"` // optional domain allowlist
	ExcludeDomains []string `json:"exclude_domains,omitempty"` // optional domain denylist
	Language       string   `json:"language,omitempty"`        // auto | zh | en
}

// Hit represents one normalized search result item.
type Hit struct {
	Title       string  `json:"title"`
	URL         string  `json:"url"`
	Snippet     string  `json:"snippet"`
	PublishedAt string  `json:"published_at,omitempty"`
	Source      string  `json:"source"`
	Score       float64 `json:"score,omitempty"`
}

// Response is the fused search response returned by Router.Search.
type Response struct {
	Query          string   `json:"query"`
	Hits           []Hit    `json:"hits"`
	ProvidersUsed  []string `json:"providers_used"`
	FallbackErrors []string `json:"fallback_errors,omitempty"`
	Cached         bool     `json:"cached,omitempty"`
	ElapsedMs      int64    `json:"elapsed_ms"`
}

// RuntimeConfig holds per-call provider selection and optional credentials.
// All fields may be empty: in that case auto mode uses zero-key providers.
type RuntimeConfig struct {
	Provider     string // auto | searxng | exa | brave | serper | bocha | tavily | bing | ddg
	SearXNGURL   string
	ExaAPIKey    string
	BraveAPIKey  string
	SerperAPIKey string
	BochaAPIKey  string
	TavilyAPIKey string
}

// EffectiveProvider returns the normalized provider selection (default "auto").
func (c RuntimeConfig) EffectiveProvider() string {
	p := strings.ToLower(strings.TrimSpace(c.Provider))
	switch p {
	case "auto", "searxng", "exa", "brave", "serper", "bocha", "tavily", "bing", "ddg":
		return p
	default:
		return "auto"
	}
}

// Provider is the common contract implemented by every search backend.
type Provider interface {
	Name() string
	RequiresKey() bool
	Search(ctx context.Context, q Query) ([]Hit, error)
}

// RateLimitError marks an upstream 429 / quota / anti-bot throttle response
// so the router immediately cools down that provider and cascades cleanly.
type RateLimitError struct {
	Provider string
	Status   int
	Detail   string
}

func (e *RateLimitError) Error() string {
	if e.Status > 0 {
		return fmt.Sprintf("%s rate-limited (HTTP %d): %s", e.Provider, e.Status, e.Detail)
	}
	return fmt.Sprintf("%s rate-limited: %s", e.Provider, e.Detail)
}

// IsRateLimit reports whether err (or a wrapped error) is a RateLimitError.
func IsRateLimit(err error) bool {
	var rl *RateLimitError
	return errors.As(err, &rl)
}

// NormalizeQuery applies safe defaults and canonicalizes enum values.
func NormalizeQuery(q Query) Query {
	q.Text = strings.TrimSpace(q.Text)
	if q.MaxResults <= 0 {
		q.MaxResults = 6
	}
	if q.MaxResults > 15 {
		q.MaxResults = 15
	}
	switch strings.ToLower(strings.TrimSpace(q.Topic)) {
	case "news", "code", "paper":
		q.Topic = strings.ToLower(strings.TrimSpace(q.Topic))
	default:
		q.Topic = "general"
	}
	switch strings.ToLower(strings.TrimSpace(q.TimeRange)) {
	case "day", "d":
		q.TimeRange = "day"
	case "week", "w":
		q.TimeRange = "week"
	case "month", "m":
		q.TimeRange = "month"
	case "year", "y":
		q.TimeRange = "year"
	default:
		q.TimeRange = ""
	}
	switch strings.ToLower(strings.TrimSpace(q.Language)) {
	case "zh", "en":
		q.Language = strings.ToLower(strings.TrimSpace(q.Language))
	default:
		if HasChinese(q.Text) {
			q.Language = "zh"
		} else {
			q.Language = "en"
		}
	}
	q.IncludeDomains = cleanDomains(q.IncludeDomains)
	q.ExcludeDomains = cleanDomains(q.ExcludeDomains)
	return q
}

func cleanDomains(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		d := strings.ToLower(strings.TrimSpace(raw))
		d = strings.TrimPrefix(d, "https://")
		d = strings.TrimPrefix(d, "http://")
		d = strings.TrimPrefix(d, "www.")
		if idx := strings.IndexByte(d, '/'); idx >= 0 {
			d = d[:idx]
		}
		if d == "" {
			continue
		}
		if _, ok := seen[d]; ok {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	return out
}

// HasChinese reports whether s contains at least one CJK Han ideograph.
func HasChinese(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// BuildDomainQuery appends site: / -site: operators for HTML engines that do not
// accept structured domain filter parameters.
func BuildDomainQuery(q Query) string {
	var b strings.Builder
	b.WriteString(q.Text)
	if len(q.IncludeDomains) == 1 {
		b.WriteString(" site:")
		b.WriteString(q.IncludeDomains[0])
	} else if len(q.IncludeDomains) > 1 {
		b.WriteString(" (")
		for i, d := range q.IncludeDomains {
			if i > 0 {
				b.WriteString(" OR ")
			}
			b.WriteString("site:")
			b.WriteString(d)
		}
		b.WriteByte(')')
	}
	for _, d := range q.ExcludeDomains {
		b.WriteString(" -site:")
		b.WriteString(d)
	}
	return b.String()
}

var trackingParams = map[string]struct{}{
	"utm_source": {}, "utm_medium": {}, "utm_campaign": {}, "utm_term": {}, "utm_content": {},
	"spm": {}, "fbclid": {}, "gclid": {}, "msclkid": {}, "ref": {}, "ref_src": {},
}

// NormalizeURL strips fragments, trailing slashes, and tracking query params for dedup.
func NormalizeURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return raw
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Host = strings.TrimPrefix(u.Host, "www.")
	u.Fragment = ""
	if u.RawQuery != "" {
		vals := u.Query()
		for k := range vals {
			if _, drop := trackingParams[strings.ToLower(k)]; drop {
				vals.Del(k)
			}
		}
		u.RawQuery = vals.Encode()
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String()
}

// MatchesDomainFilters checks whether rawURL passes include/exclude domain lists.
func MatchesDomainFilters(rawURL string, include, exclude []string) bool {
	if len(include) == 0 && len(exclude) == 0 {
		return true
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return len(include) == 0
	}
	host := strings.ToLower(strings.TrimPrefix(u.Hostname(), "www."))
	for _, ex := range exclude {
		if host == ex || strings.HasSuffix(host, "."+ex) {
			return false
		}
	}
	if len(include) == 0 {
		return true
	}
	for _, inc := range include {
		if host == inc || strings.HasSuffix(host, "."+inc) {
			return true
		}
	}
	return false
}

// CleanSnippet normalizes whitespace and truncates safely by rune count.
func CleanSnippet(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if maxRunes <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return strings.TrimSpace(string(runes[:maxRunes])) + "…"
}
