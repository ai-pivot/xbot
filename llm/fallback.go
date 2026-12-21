package llm

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// CircuitBreaker tracks consecutive provider failures and temporarily opens
// the circuit to prevent repeatedly waiting on a dead upstream endpoint.
type CircuitBreaker struct {
	mu          sync.Mutex
	threshold   int
	cooldown    time.Duration
	failures    int
	openedUntil time.Time
	nowFunc     func() time.Time
}

// NewCircuitBreaker constructs a circuit breaker that opens after threshold
// consecutive failures and half-opens after cooldown.
func NewCircuitBreaker(threshold int, cooldown time.Duration) *CircuitBreaker {
	if threshold <= 0 {
		threshold = 3
	}
	if cooldown <= 0 {
		cooldown = 60 * time.Second
	}
	return &CircuitBreaker{
		threshold: threshold,
		cooldown:  cooldown,
		nowFunc:   time.Now,
	}
}

// Allow returns true if a request should be attempted against this provider.
func (cb *CircuitBreaker) Allow() bool {
	if cb == nil {
		return true
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.openedUntil.IsZero() {
		return true
	}
	if cb.nowFunc().After(cb.openedUntil) {
		// Half-open: allow one probe attempt.
		return true
	}
	return false
}

// RecordSuccess resets the failure counter and closes the circuit.
func (cb *CircuitBreaker) RecordSuccess() {
	if cb == nil {
		return
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.failures = 0
	cb.openedUntil = time.Time{}
}

// RecordFailure increments consecutive failures and opens the circuit once
// threshold is reached. Context cancellation by the caller is ignored.
func (cb *CircuitBreaker) RecordFailure(err error) {
	if cb == nil || err == nil || errors.Is(err, context.Canceled) {
		return
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.failures++
	if cb.failures >= cb.threshold {
		cb.openedUntil = cb.nowFunc().Add(cb.cooldown)
	}
}

// IsOpen reports whether the circuit is currently open (blocking requests).
func (cb *CircuitBreaker) IsOpen() bool {
	return !cb.Allow()
}

// FallbackEntry pairs a fallback LLM client with an optional model override
// and its own circuit breaker.
type FallbackEntry struct {
	Name    string
	Client  LLM
	Model   string // optional override; if empty uses caller's model
	Breaker *CircuitBreaker
}

// FallbackLLM routes requests to a primary LLM and transparently fails over
// to ordered backup providers when a provider fails or its circuit is open.
type FallbackLLM struct {
	entries []FallbackEntry
}

// NewFallbackLLM creates a FallbackLLM from an ordered list of entries
// (entries[0] is primary). Missing breakers are initialized with defaults.
func NewFallbackLLM(entries ...FallbackEntry) *FallbackLLM {
	out := make([]FallbackEntry, 0, len(entries))
	for i, e := range entries {
		if e.Client == nil {
			continue
		}
		if e.Name == "" {
			e.Name = fmt.Sprintf("provider-%d", i)
		}
		if e.Breaker == nil {
			e.Breaker = NewCircuitBreaker(3, 60*time.Second)
		}
		out = append(out, e)
	}
	return &FallbackLLM{entries: out}
}

func (f *FallbackLLM) ListModels() []string {
	seen := make(map[string]bool)
	var models []string
	for _, e := range f.entries {
		for _, m := range e.Client.ListModels() {
			if !seen[m] {
				seen[m] = true
				models = append(models, m)
			}
		}
	}
	return models
}

// Generate tries each healthy entry in order. User cancellation and
// input-too-long errors are NOT failed over (the latter needs compaction).
func (f *FallbackLLM) Generate(ctx context.Context, model string, messages []ChatMessage, tools []ToolDefinition, thinkingMode string) (*LLMResponse, error) {
	if len(f.entries) == 0 {
		return nil, fmt.Errorf("fallback LLM: no providers configured")
	}
	var lastErr error
	attempted := 0
	for i := range f.entries {
		e := &f.entries[i]
		if !e.Breaker.Allow() {
			continue
		}
		attempted++
		useModel := model
		if e.Model != "" {
			useModel = e.Model
		}
		resp, err := e.Client.Generate(ctx, useModel, messages, tools, thinkingMode)
		if err == nil {
			e.Breaker.RecordSuccess()
			return resp, nil
		}
		lastErr = err
		if errors.Is(err, context.Canceled) || IsInputTooLongError(err) {
			return nil, err
		}
		e.Breaker.RecordFailure(err)
	}
	if attempted == 0 {
		// All circuits open: force-probe primary so recovery can happen.
		e := &f.entries[0]
		useModel := model
		if e.Model != "" {
			useModel = e.Model
		}
		resp, err := e.Client.Generate(ctx, useModel, messages, tools, thinkingMode)
		if err == nil {
			e.Breaker.RecordSuccess()
			return resp, nil
		}
		e.Breaker.RecordFailure(err)
		return nil, err
	}
	return nil, lastErr
}

// GenerateStream tries each healthy streaming entry in order.
func (f *FallbackLLM) GenerateStream(ctx context.Context, model string, messages []ChatMessage, tools []ToolDefinition, thinkingMode string) (<-chan StreamEvent, error) {
	if len(f.entries) == 0 {
		return nil, fmt.Errorf("fallback LLM: no providers configured")
	}
	var lastErr error
	for i := range f.entries {
		e := &f.entries[i]
		if !e.Breaker.Allow() {
			continue
		}
		streamClient, ok := e.Client.(StreamingLLM)
		if !ok {
			continue
		}
		useModel := model
		if e.Model != "" {
			useModel = e.Model
		}
		ch, err := streamClient.GenerateStream(ctx, useModel, messages, tools, thinkingMode)
		if err == nil {
			e.Breaker.RecordSuccess()
			return ch, nil
		}
		lastErr = err
		if errors.Is(err, context.Canceled) || IsInputTooLongError(err) {
			return nil, err
		}
		e.Breaker.RecordFailure(err)
	}
	if lastErr == nil {
		return nil, fmt.Errorf("fallback LLM: no streaming providers available")
	}
	return nil, lastErr
}
