package search

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultCacheTTL     = 15 * time.Minute
	defaultCacheMaxSize = 256
	defaultHTTPTimeout  = 18 * time.Second
)

type cacheEntry struct {
	resp      Response
	expiresAt time.Time
	lastUsed  time.Time
}

type breakerState struct {
	fails     int
	openUntil time.Time
}

// Router orchestrates keyless Tier-0 providers, vertical Tier-1 providers, and
// optional self-hosted/API Tier-2 providers with RRF fusion, circuit breaking,
// and an in-memory TTL cache.
type Router struct {
	client  *http.Client
	nowFn   func() time.Time
	factory func(name string, cfg RuntimeConfig) Provider

	mu       sync.Mutex
	cache    map[string]*cacheEntry
	breakers map[string]*breakerState
}

// NewRouter creates a production Search Router with zero external dependencies.
func NewRouter(client *http.Client) *Router {
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	r := &Router{
		client:   client,
		nowFn:    time.Now,
		cache:    make(map[string]*cacheEntry),
		breakers: make(map[string]*breakerState),
	}
	r.factory = r.defaultProvider
	return r
}

func (r *Router) defaultProvider(name string, cfg RuntimeConfig) Provider {
	switch name {
	case "exa_free":
		return NewExaMCPProvider(r.client, "")
	case "exa":
		return NewExaMCPProvider(r.client, cfg.ExaAPIKey)
	case "bing":
		return NewBingHTMLProvider(r.client)
	case "ddg":
		return NewDDGLiteProvider(r.client)
	case "searxng":
		return NewSearXNGProvider(r.client, cfg.SearXNGURL)
	case "brave":
		return NewBraveAPIProvider(r.client, cfg.BraveAPIKey)
	case "serper":
		return NewSerperProvider(r.client, cfg.SerperAPIKey)
	case "bocha":
		return NewBochaProvider(r.client, cfg.BochaAPIKey)
	case "tavily":
		return NewTavilyProvider(r.client, cfg.TavilyAPIKey)
	case "github":
		return NewGitHubProvider(r.client)
	case "stackoverflow":
		return NewStackOverflowProvider(r.client)
	case "arxiv":
		return NewArxivProvider(r.client)
	case "wikipedia":
		return NewWikipediaProvider(r.client)
	default:
		return nil
	}
}

// Search executes a query using caching, routing, circuit breakers, and RRF fusion.
func (r *Router) Search(ctx context.Context, cfg RuntimeConfig, raw Query) (*Response, error) {
	return r.search(ctx, cfg, raw, false)
}

// Test executes a live uncached probe (for Settings UI health checks).
func (r *Router) Test(ctx context.Context, cfg RuntimeConfig, raw Query) (*Response, error) {
	return r.search(ctx, cfg, raw, true)
}

func (r *Router) search(ctx context.Context, cfg RuntimeConfig, raw Query, bypassCache bool) (*Response, error) {
	start := r.nowFn()
	q := NormalizeQuery(raw)
	if q.Text == "" {
		return nil, fmt.Errorf("query is required")
	}

	cacheKey := r.cacheKey(cfg, q)
	if !bypassCache {
		if cached, ok := r.getCache(cacheKey); ok {
			cached.Cached = true
			cached.ElapsedMs = r.nowFn().Sub(start).Milliseconds()
			return &cached, nil
		}
	}

	// Build primary waterfall plan + optional parallel vertical providers.
	plan := r.buildPlan(cfg, q)
	verticals := r.verticalProviders(q)

	var (
		hitLists   [][]Hit
		used       []string
		fallbacks  []string
		primaryGot int
	)

	// Run verticals concurrently while primary plan executes.
	type provRes struct {
		name string
		hits []Hit
		err  error
	}
	var vertCh chan provRes
	if len(verticals) > 0 {
		vertCh = make(chan provRes, len(verticals))
		for _, vp := range verticals {
			vp := vp
			go func() {
				if r.isCircuitOpen(vp.Name()) {
					vertCh <- provRes{name: vp.Name(), err: fmt.Errorf("circuit open")}
					return
				}
				h, err := vp.Search(ctx, q)
				if err != nil {
					r.recordFailure(vp.Name(), err)
				} else {
					r.recordSuccess(vp.Name())
				}
				vertCh <- provRes{name: vp.Name(), hits: h, err: err}
			}()
		}
	}

	// Execute primary waterfall cleanly until satisfied.
	minDesired := q.MaxResults / 2
	if minDesired < 2 {
		minDesired = 2
	}
	for _, p := range plan.waterfall {
		if primaryGot >= minDesired {
			break
		}
		if ctx.Err() != nil {
			break
		}
		if !bypassCache && r.isCircuitOpen(p.Name()) {
			fallbacks = append(fallbacks, fmt.Sprintf("%s: skipped (cooling down)", p.Name()))
			continue
		}
		h, err := p.Search(ctx, q)
		if err != nil {
			r.recordFailure(p.Name(), err)
			fallbacks = append(fallbacks, fmt.Sprintf("%s: %v", p.Name(), err))
			continue
		}
		r.recordSuccess(p.Name())
		if len(h) > 0 {
			hitLists = append(hitLists, h)
			used = append(used, p.Name())
			primaryGot += len(h)
		}
	}

	// Collect vertical results if launched.
	if vertCh != nil {
		for range verticals {
			res := <-vertCh
			if res.err == nil && len(res.hits) > 0 {
				hitLists = append(hitLists, res.hits)
				used = append(used, res.name)
			}
		}
	}

	// Last-resort encyclopedia fallback if every general web engine failed.
	if len(hitLists) == 0 && ctx.Err() == nil {
		if wp := r.factory("wikipedia", cfg); wp != nil {
			if h, err := wp.Search(ctx, q); err == nil && len(h) > 0 {
				hitLists = append(hitLists, h)
				used = append(used, wp.Name())
			}
		}
	}

	if len(hitLists) == 0 {
		if len(fallbacks) > 0 {
			return nil, fmt.Errorf("all search providers failed (%s)", strings.Join(fallbacks, "; "))
		}
		return nil, fmt.Errorf("no search results found for %q", q.Text)
	}

	fused := FuseRRF(hitLists, q.MaxResults, q.IncludeDomains, q.ExcludeDomains)
	resp := Response{
		Query:          q.Text,
		Hits:           fused,
		ProvidersUsed:  uniqueStrings(used),
		FallbackErrors: fallbacks,
		ElapsedMs:      r.nowFn().Sub(start).Milliseconds(),
	}

	if !bypassCache && len(fused) > 0 {
		r.putCache(cacheKey, resp)
	}
	return &resp, nil
}

type routePlan struct {
	waterfall []Provider
}

func (r *Router) buildPlan(cfg RuntimeConfig, q Query) routePlan {
	var plan routePlan
	added := make(map[string]bool)
	addWF := func(name string) {
		if added[name] {
			return
		}
		if p := r.factory(name, cfg); p != nil {
			added[name] = true
			plan.waterfall = append(plan.waterfall, p)
		}
	}

	mode := cfg.EffectiveProvider()
	if mode != "auto" {
		// Explicit user preference first, then graceful zero-key fallback.
		addWF(mode)
		addWF("exa_free")
		addWF("ddg")
		addWF("bing")
		return plan
	}

	// Auto mode Tier 2: operator-configured self-hosted or keyed engines win.
	if strings.TrimSpace(cfg.SearXNGURL) != "" {
		addWF("searxng")
	}
	if q.Language == "zh" && strings.TrimSpace(cfg.BochaAPIKey) != "" {
		addWF("bocha")
	}
	if strings.TrimSpace(cfg.ExaAPIKey) != "" {
		addWF("exa")
	}
	if strings.TrimSpace(cfg.BraveAPIKey) != "" {
		addWF("brave")
	}
	if strings.TrimSpace(cfg.SerperAPIKey) != "" {
		addWF("serper")
	}
	if q.Language != "zh" && strings.TrimSpace(cfg.BochaAPIKey) != "" {
		addWF("bocha")
	}
	if strings.TrimSpace(cfg.TavilyAPIKey) != "" {
		addWF("tavily")
	}

	// Auto mode Tier 0 (zero-key default & fallback chain):
	// Exa Free MCP handles both English and Chinese queries with high-signal
	// highlights; cascade to DDG Lite -> Bing HTML only on error/shortfall.
	addWF("exa_free")
	addWF("ddg")
	addWF("bing")
	return plan
}

func (r *Router) verticalProviders(q Query) []Provider {
	if len(q.IncludeDomains) > 0 {
		return nil
	}
	var names []string
	switch q.Topic {
	case "code":
		names = []string{"github", "stackoverflow"}
	case "paper":
		names = []string{"arxiv"}
	default:
		return nil
	}
	var out []Provider
	for _, n := range names {
		if p := r.factory(n, RuntimeConfig{}); p != nil {
			out = append(out, p)
		}
	}
	return out
}

// FuseRRF merges multiple ranked hit lists using Reciprocal Rank Fusion (k=60),
// normalizing URLs to remove duplicates and applying domain include/exclude filters.
func FuseRRF(lists [][]Hit, maxResults int, includeDomains, excludeDomains []string) []Hit {
	const rrfK = 60.0
	type entry struct {
		hit   Hit
		score float64
		order int
	}
	byURL := make(map[string]*entry)
	seq := 0

	for _, list := range lists {
		for rank, h := range list {
			if h.URL == "" {
				continue
			}
			if !MatchesDomainFilters(h.URL, includeDomains, excludeDomains) {
				continue
			}
			key := NormalizeURL(h.URL)
			if key == "" {
				continue
			}
			contrib := 1.0 / (rrfK + float64(rank+1))
			if cur, ok := byURL[key]; ok {
				cur.score += contrib
				// Prefer the richer snippet & keep published date if missing.
				if len(h.Snippet) > len(cur.hit.Snippet) {
					cur.hit.Snippet = h.Snippet
				}
				if cur.hit.PublishedAt == "" && h.PublishedAt != "" {
					cur.hit.PublishedAt = h.PublishedAt
				}
				if h.Source != "" && !strings.Contains(cur.hit.Source, h.Source) {
					cur.hit.Source += "+" + h.Source
				}
			} else {
				byURL[key] = &entry{hit: h, score: contrib, order: seq}
				seq++
			}
		}
	}

	merged := make([]*entry, 0, len(byURL))
	for _, e := range byURL {
		e.hit.Score = e.score
		merged = append(merged, e)
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].score != merged[j].score {
			return merged[i].score > merged[j].score
		}
		return merged[i].order < merged[j].order
	})

	if maxResults > 0 && len(merged) > maxResults {
		merged = merged[:maxResults]
	}
	out := make([]Hit, len(merged))
	for i, e := range merged {
		out[i] = e.hit
	}
	return out
}

func (r *Router) isCircuitOpen(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.breakers[name]
	if !ok {
		return false
	}
	return r.nowFn().Before(st.openUntil)
}

func (r *Router) recordFailure(name string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.breakers[name]
	if !ok {
		st = &breakerState{}
		r.breakers[name] = st
	}
	st.fails++
	// Rate limits trip immediately; transient errors trip after 2 consecutive failures.
	if IsRateLimit(err) || st.fails >= 2 {
		cooldown := 60 * time.Second
		if st.fails == 2 {
			cooldown = 3 * time.Minute
		} else if st.fails >= 3 {
			cooldown = 10 * time.Minute
		}
		st.openUntil = r.nowFn().Add(cooldown)
	}
}

func (r *Router) recordSuccess(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.breakers, name)
}

func (r *Router) cacheKey(cfg RuntimeConfig, q Query) string {
	// Include provider mode + whether Tier-2 sources are configured (never raw secret).
	fp := struct {
		Mode       string   `json:"m"`
		HasSearXNG string   `json:"sx,omitempty"`
		HasExa     bool     `json:"ex,omitempty"`
		HasBrave   bool     `json:"br,omitempty"`
		HasSerper  bool     `json:"sp,omitempty"`
		HasBocha   bool     `json:"bo,omitempty"`
		HasTavily  bool     `json:"tv,omitempty"`
		Text       string   `json:"q"`
		Max        int      `json:"n"`
		Topic      string   `json:"tp"`
		TimeRange  string   `json:"tr"`
		Lang       string   `json:"lg"`
		Inc        []string `json:"in,omitempty"`
		Exc        []string `json:"exd,omitempty"`
	}{
		Mode:       cfg.EffectiveProvider(),
		HasSearXNG: strings.TrimSpace(cfg.SearXNGURL),
		HasExa:     cfg.ExaAPIKey != "",
		HasBrave:   cfg.BraveAPIKey != "",
		HasSerper:  cfg.SerperAPIKey != "",
		HasBocha:   cfg.BochaAPIKey != "",
		HasTavily:  cfg.TavilyAPIKey != "",
		Text:       strings.ToLower(q.Text),
		Max:        q.MaxResults,
		Topic:      q.Topic,
		TimeRange:  q.TimeRange,
		Lang:       q.Language,
		Inc:        q.IncludeDomains,
		Exc:        q.ExcludeDomains,
	}
	b, _ := json.Marshal(fp)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (r *Router) getCache(key string) (Response, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ent, ok := r.cache[key]
	if !ok {
		return Response{}, false
	}
	now := r.nowFn()
	if now.After(ent.expiresAt) {
		delete(r.cache, key)
		return Response{}, false
	}
	ent.lastUsed = now
	// Return a shallow copy of slices to prevent mutation.
	cp := ent.resp
	cp.Hits = append([]Hit(nil), ent.resp.Hits...)
	cp.ProvidersUsed = append([]string(nil), ent.resp.ProvidersUsed...)
	cp.FallbackErrors = append([]string(nil), ent.resp.FallbackErrors...)
	return cp, true
}

func (r *Router) putCache(key string, resp Response) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.nowFn()
	if len(r.cache) >= defaultCacheMaxSize {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range r.cache {
			if now.After(v.expiresAt) {
				delete(r.cache, k)
				continue
			}
			if oldestKey == "" || v.lastUsed.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.lastUsed
			}
		}
		if len(r.cache) >= defaultCacheMaxSize && oldestKey != "" {
			delete(r.cache, oldestKey)
		}
	}
	r.cache[key] = &cacheEntry{
		resp:      resp,
		expiresAt: now.Add(defaultCacheTTL),
		lastUsed:  now,
	}
}

func uniqueStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
