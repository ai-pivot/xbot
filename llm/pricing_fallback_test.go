package llm

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestEstimateCostUSD(t *testing.T) {
	cost := EstimateCostUSD("claude-sonnet-4-5", 1_000_000, 100_000, 500_000)
	// uncached 500k * $3/1M = $1.50; cached 500k * $0.30/1M = $0.15; out 100k * $15/1M = $1.50 => $3.15
	if cost < 3.14 || cost > 3.16 {
		t.Fatalf("EstimateCostUSD claude-sonnet-4-5 = %.4f, want ~3.15", cost)
	}
	if got := EstimateCostUSD("anthropic/claude-opus-4", 1_000_000, 0, 0); got < 14.9 || got > 15.1 {
		t.Fatalf("provider-prefixed opus = %.4f, want 15.0", got)
	}
	if got := EstimateCostUSD("unknown-custom-model-xyz", 1000, 1000, 0); got != 0 {
		t.Fatalf("unknown model cost = %.4f, want 0", got)
	}
}

func TestParseRetryAfter(t *testing.T) {
	d, ok := parseRetryAfter(errors.New("HTTP 429 Too Many Requests; Retry-After: 12"))
	if !ok || d != 12*time.Second {
		t.Fatalf("got (%v, %v), want (12s, true)", d, ok)
	}
	d, ok = parseRetryAfter(errors.New("Retry-After: 999"))
	if !ok || d != 60*time.Second {
		t.Fatalf("clamping failed: got (%v, %v), want (60s, true)", d, ok)
	}
}

func TestFallbackLLMAndCircuitBreaker(t *testing.T) {
	primary := newFailNLLM(10, errors.New("503 upstream down"))
	backup := newFailNLLM(0, nil)
	backup.response = &LLMResponse{Content: "from-backup", FinishReason: FinishReasonStop}

	cb1 := NewCircuitBreaker(2, time.Minute)
	fb := NewFallbackLLM(
		FallbackEntry{Name: "primary", Client: primary, Breaker: cb1},
		FallbackEntry{Name: "backup", Client: backup},
	)

	for i := 0; i < 3; i++ {
		resp, err := fb.Generate(context.Background(), "m", nil, nil, "")
		if err != nil {
			t.Fatalf("call %d failed: %v", i, err)
		}
		if resp.Content != "from-backup" {
			t.Fatalf("call %d content=%q, want from-backup", i, resp.Content)
		}
	}
	if !cb1.IsOpen() {
		t.Fatalf("expected primary circuit breaker to be open after 2 failures")
	}
	// Primary should have been tried only 2 times, 3rd call skipped directly to backup.
	if primary.calls.Load() != 2 {
		t.Fatalf("primary calls = %d, want 2 (3rd should bypass open circuit)", primary.calls.Load())
	}
}
