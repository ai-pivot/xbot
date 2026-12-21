package llm

import (
	"encoding/json"
	"os"
	"strings"
	"sync"
)

// ModelPrice represents per-1M-token USD pricing for a model family.
type ModelPrice struct {
	InputPer1M      float64 `json:"input_per_1m"`
	OutputPer1M     float64 `json:"output_per_1m"`
	CacheReadPer1M  float64 `json:"cache_read_per_1m"`
	CacheWritePer1M float64 `json:"cache_write_per_1m,omitempty"`
}

// defaultModelPrices contains conservative, widely-published USD per 1M token
// rates for common coding models. Users can override or extend via the
// XBOT_MODEL_PRICING_JSON env var (map[prefix]ModelPrice).
var defaultModelPrices = []struct {
	prefix string
	price  ModelPrice
}{
	// Anthropic Claude 4 / 3.7 / 3.5
	{"claude-opus-4", ModelPrice{InputPer1M: 15.0, OutputPer1M: 75.0, CacheReadPer1M: 1.50, CacheWritePer1M: 18.75}},
	{"claude-sonnet-4", ModelPrice{InputPer1M: 3.0, OutputPer1M: 15.0, CacheReadPer1M: 0.30, CacheWritePer1M: 3.75}},
	{"claude-3-7-sonnet", ModelPrice{InputPer1M: 3.0, OutputPer1M: 15.0, CacheReadPer1M: 0.30, CacheWritePer1M: 3.75}},
	{"claude-3-5-sonnet", ModelPrice{InputPer1M: 3.0, OutputPer1M: 15.0, CacheReadPer1M: 0.30, CacheWritePer1M: 3.75}},
	{"claude-haiku-4", ModelPrice{InputPer1M: 0.80, OutputPer1M: 4.0, CacheReadPer1M: 0.08, CacheWritePer1M: 1.0}},
	{"claude-3-5-haiku", ModelPrice{InputPer1M: 0.80, OutputPer1M: 4.0, CacheReadPer1M: 0.08, CacheWritePer1M: 1.0}},

	// OpenAI GPT-5 / GPT-4.1 / o-series
	{"gpt-5-mini", ModelPrice{InputPer1M: 0.25, OutputPer1M: 2.0, CacheReadPer1M: 0.025}},
	{"gpt-5", ModelPrice{InputPer1M: 1.25, OutputPer1M: 10.0, CacheReadPer1M: 0.125}},
	{"gpt-4.1-mini", ModelPrice{InputPer1M: 0.40, OutputPer1M: 1.60, CacheReadPer1M: 0.10}},
	{"gpt-4.1-nano", ModelPrice{InputPer1M: 0.10, OutputPer1M: 0.40, CacheReadPer1M: 0.025}},
	{"gpt-4.1", ModelPrice{InputPer1M: 2.0, OutputPer1M: 8.0, CacheReadPer1M: 0.50}},
	{"gpt-4o-mini", ModelPrice{InputPer1M: 0.15, OutputPer1M: 0.60, CacheReadPer1M: 0.075}},
	{"gpt-4o", ModelPrice{InputPer1M: 2.50, OutputPer1M: 10.0, CacheReadPer1M: 1.25}},
	{"o4-mini", ModelPrice{InputPer1M: 1.10, OutputPer1M: 4.40, CacheReadPer1M: 0.275}},
	{"o3-mini", ModelPrice{InputPer1M: 1.10, OutputPer1M: 4.40, CacheReadPer1M: 0.55}},
	{"o3", ModelPrice{InputPer1M: 2.0, OutputPer1M: 8.0, CacheReadPer1M: 0.50}},

	// Google Gemini
	{"gemini-3-pro", ModelPrice{InputPer1M: 1.25, OutputPer1M: 10.0, CacheReadPer1M: 0.31}},
	{"gemini-3-flash", ModelPrice{InputPer1M: 0.15, OutputPer1M: 0.60, CacheReadPer1M: 0.0375}},
	{"gemini-2.5-pro", ModelPrice{InputPer1M: 1.25, OutputPer1M: 10.0, CacheReadPer1M: 0.31}},
	{"gemini-2.5-flash", ModelPrice{InputPer1M: 0.15, OutputPer1M: 0.60, CacheReadPer1M: 0.0375}},

	// DeepSeek
	{"deepseek-reasoner", ModelPrice{InputPer1M: 0.55, OutputPer1M: 2.19, CacheReadPer1M: 0.14}},
	{"deepseek-r1", ModelPrice{InputPer1M: 0.55, OutputPer1M: 2.19, CacheReadPer1M: 0.14}},
	{"deepseek-v4", ModelPrice{InputPer1M: 0.27, OutputPer1M: 1.10, CacheReadPer1M: 0.07}},
	{"deepseek-v3", ModelPrice{InputPer1M: 0.27, OutputPer1M: 1.10, CacheReadPer1M: 0.07}},
	{"deepseek-chat", ModelPrice{InputPer1M: 0.27, OutputPer1M: 1.10, CacheReadPer1M: 0.07}},
	{"deepseek", ModelPrice{InputPer1M: 0.27, OutputPer1M: 1.10, CacheReadPer1M: 0.07}},

	// Qwen / GLM / Kimi
	{"qwen3-coder", ModelPrice{InputPer1M: 0.30, OutputPer1M: 1.20, CacheReadPer1M: 0.075}},
	{"qwen", ModelPrice{InputPer1M: 0.40, OutputPer1M: 1.20, CacheReadPer1M: 0.10}},
	{"glm-4", ModelPrice{InputPer1M: 0.50, OutputPer1M: 2.00, CacheReadPer1M: 0.125}},
	{"kimi-k2", ModelPrice{InputPer1M: 0.60, OutputPer1M: 2.50, CacheReadPer1M: 0.15}},
}

var (
	customPricesOnce sync.Once
	customPrices     map[string]ModelPrice
)

func loadCustomPrices() map[string]ModelPrice {
	customPricesOnce.Do(func() {
		raw := strings.TrimSpace(os.Getenv("XBOT_MODEL_PRICING_JSON"))
		if raw == "" {
			return
		}
		var m map[string]ModelPrice
		if err := json.Unmarshal([]byte(raw), &m); err == nil {
			customPrices = make(map[string]ModelPrice, len(m))
			for k, v := range m {
				customPrices[strings.ToLower(strings.TrimSpace(k))] = v
			}
		}
	})
	return customPrices
}

// LookupModelPrice returns the per-1M-token USD pricing for model.
// Matches provider-prefixed names (e.g. "anthropic/claude-sonnet-4-5") by
// stripping any leading vendor segment before prefix matching.
func LookupModelPrice(model string) (ModelPrice, bool) {
	norm := strings.ToLower(strings.TrimSpace(model))
	if norm == "" {
		return ModelPrice{}, false
	}
	// Strip provider prefix like "openrouter/anthropic/claude-sonnet-4".
	base := norm
	if idx := strings.LastIndex(base, "/"); idx >= 0 && idx+1 < len(base) {
		base = base[idx+1:]
	}

	if overrides := loadCustomPrices(); len(overrides) > 0 {
		if p, ok := overrides[norm]; ok {
			return p, true
		}
		if p, ok := overrides[base]; ok {
			return p, true
		}
		for k, p := range overrides {
			if strings.HasPrefix(base, k) || strings.Contains(base, k) {
				return p, true
			}
		}
	}

	for _, entry := range defaultModelPrices {
		if strings.HasPrefix(base, entry.prefix) || strings.Contains(base, entry.prefix) {
			return entry.price, true
		}
	}
	return ModelPrice{}, false
}

// EstimateCostUSD estimates the USD cost for token usage on model.
// inputTokens is total prompt tokens (including cachedTokens); non-cached input
// is billed at InputPer1M and cachedTokens at CacheReadPer1M.
// Returns 0 when model pricing is unknown.
func EstimateCostUSD(model string, inputTokens, outputTokens, cachedTokens int64) float64 {
	price, ok := LookupModelPrice(model)
	if !ok {
		return 0
	}
	if cachedTokens < 0 {
		cachedTokens = 0
	}
	if cachedTokens > inputTokens {
		cachedTokens = inputTokens
	}
	uncached := inputTokens - cachedTokens
	if uncached < 0 {
		uncached = 0
	}
	if outputTokens < 0 {
		outputTokens = 0
	}
	cost := (float64(uncached) * price.InputPer1M / 1_000_000.0) +
		(float64(cachedTokens) * price.CacheReadPer1M / 1_000_000.0) +
		(float64(outputTokens) * price.OutputPer1M / 1_000_000.0)
	if cost < 0 {
		return 0
	}
	return cost
}
