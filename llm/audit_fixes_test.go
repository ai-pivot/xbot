package llm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOpenAI_ReturnPromptTokenIDsGated(t *testing.T) {
	var seenBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		seenBody = nil
		_ = json.Unmarshal(raw, &seenBody)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `data: {"id":"1","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	// Default: return_prompt_token_ids must NOT be sent so strict OpenAI endpoints don't 400.
	t.Setenv("XBOT_LLM_PROMPT_TOKEN_IDS", "")
	o := NewOpenAILLM(OpenAIConfig{BaseURL: srv.URL, APIKey: "k"})
	ch, err := o.GenerateStream(context.Background(), "m", []ChatMessage{{Role: "user", Content: "hi"}}, nil, "")
	if err != nil {
		t.Fatalf("GenerateStream default: %v", err)
	}
	for range ch {
	}
	if _, ok := seenBody["return_prompt_token_ids"]; ok {
		t.Fatalf("return_prompt_token_ids should NOT be sent when logprobs/routed_experts are off: %v", seenBody)
	}

	// With logprobs enabled: return_prompt_token_ids MUST be sent.
	oRL := NewOpenAILLM(OpenAIConfig{BaseURL: srv.URL, APIKey: "k", Logprobs: true})
	ch2, err := oRL.GenerateStream(context.Background(), "m", []ChatMessage{{Role: "user", Content: "hi"}}, nil, "")
	if err != nil {
		t.Fatalf("GenerateStream logprobs: %v", err)
	}
	for range ch2 {
	}
	if v, ok := seenBody["return_prompt_token_ids"].(bool); !ok || !v {
		t.Fatalf("expected return_prompt_token_ids=true when logprobs=true, got %v", seenBody["return_prompt_token_ids"])
	}
}

func TestSSEFilterDecoder_EOFWithoutTrailingBlankAndLargeLine(t *testing.T) {
	// 1) Final event without trailing blank line must be flushed instead of dropped.
	payload := "data: {\"a\":1}\n"
	dec := &sseEventFilterDecoder{rc: io.NopCloser(strings.NewReader(payload)), reader: nil}
	// Use registered constructor path via bufio.NewReaderSize directly.
	dec2 := newTestSSEFilterDecoder(payload)
	if !dec2.Next() {
		t.Fatalf("expected final event without trailing blank line to be emitted, err=%v", dec2.Err())
	}
	if got := strings.TrimSpace(string(dec2.Event().Data)); got != `{"a":1}` {
		t.Fatalf("unexpected data: %q", got)
	}
	if dec2.Next() {
		t.Fatalf("expected EOF after single event")
	}
	_ = dec

	// 2) Line > 64KB (previously would fail at scanner limit for >32MB; verify arbitrary size works).
	big := strings.Repeat("x", 1<<20)
	decBig := newTestSSEFilterDecoder("data: " + big + "\n\n")
	if !decBig.Next() {
		t.Fatalf("expected large event, err=%v", decBig.Err())
	}
	if got := strings.TrimSpace(string(decBig.Event().Data)); len(got) != len(big) {
		t.Fatalf("got len %d, want %d", len(got), len(big))
	}
}

func newTestSSEFilterDecoder(s string) *sseEventFilterDecoder {
	rc := io.NopCloser(strings.NewReader(s))
	return &sseEventFilterDecoder{rc: rc, reader: bufio.NewReaderSize(rc, 64*1024)}
}

func TestAnthropic_PromptTokensIncludesCacheAndEmptyStreamErrors(t *testing.T) {
	// 1) PromptTokens must include cache_creation + cache_read tokens, and signature must be captured.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":10,\"cache_creation_input_tokens\":200,\"cache_read_input_tokens\":1000,\"output_tokens\":0}}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\"}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"hmm\"}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig_abc\"}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"done\"}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	a := NewAnthropicLLM(AnthropicConfig{BaseURL: srv.URL, APIKey: "k"})
	ch, err := a.GenerateStream(context.Background(), "claude-sonnet-4-20250514", []ChatMessage{{Role: "user", Content: "hi"}}, nil, "enabled")
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	resp, err := CollectStream(context.Background(), ch)
	if err != nil {
		t.Fatalf("CollectStream: %v", err)
	}
	if resp.Usage.PromptTokens != 1210 {
		t.Fatalf("PromptTokens = %d, want 1210 (10 + 200 + 1000)", resp.Usage.PromptTokens)
	}
	if len(resp.ReasoningItems) == 0 || resp.ReasoningItems[0].EncryptedContent != "sig_abc" {
		t.Fatalf("expected thinking signature sig_abc, got %+v", resp.ReasoningItems)
	}

	// 2) Empty stream without message_stop must return error (not silent success).
	emptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
	}))
	defer emptySrv.Close()
	a2 := NewAnthropicLLM(AnthropicConfig{BaseURL: emptySrv.URL, APIKey: "k"})
	ch2, err := a2.GenerateStream(context.Background(), "claude-sonnet-4-20250514", []ChatMessage{{Role: "user", Content: "hi"}}, nil, "")
	if err != nil {
		t.Fatalf("GenerateStream empty: %v", err)
	}
	if _, err := CollectStream(context.Background(), ch2); err == nil {
		t.Fatalf("expected error for empty anthropic stream, got nil")
	}
}

func TestRetryLLM_CancelInterruptsBackoffAndAcquire(t *testing.T) {
	// 1) acquire must return ctx.Err() instead of bypassing semaphore when cancelled.
	r := NewRetryLLM(newFailNLLM(0, nil), RetryConfig{Attempts: 2, MaxConcurrent: 1})
	// Occupy the single slot.
	r.sem <- struct{}{}
	defer func() { <-r.sem }()

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Generate(cancelCtx, "m", nil, nil, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from acquire, got %v", err)
	}

	// 2) Retry backoff must abort promptly on ctx cancel instead of sleeping full delay.
	inner := newFailNLLM(5, errors.New("temporary 503"))
	r2 := NewRetryLLM(inner, RetryConfig{Attempts: 5, Delay: 10 * time.Second, MaxDelay: 10 * time.Second})
	ctx2, cancel2 := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel2()
	start := time.Now()
	_, err := r2.Generate(ctx2, "m", nil, nil, "")
	if err == nil {
		t.Fatalf("expected error on cancelled backoff")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("backoff ignored ctx cancellation, took %v", elapsed)
	}
}

type dummyToolDef struct{}

func (dummyToolDef) Name() string        { return "Read" }
func (dummyToolDef) Description() string { return "read file" }
func (dummyToolDef) Parameters() []ToolParam {
	return []ToolParam{{Name: "path", Type: "string", Description: "path", Required: true}}
}

func TestToolChoiceNone_AllProviders(t *testing.T) {
	ctxNone := WithToolChoiceNone(context.Background())
	tools := []ToolDefinition{dummyToolDef{}}
	msgs := []ChatMessage{{Role: "user", Content: "summarize"}}

	// 1. OpenAI Chat Completions
	o := NewOpenAILLM(OpenAIConfig{BaseURL: "http://127.0.0.1:1", APIKey: "k"})
	p := o.buildParams(ctxNone, "gpt-4o", msgs, tools, "", true)
	rawOAI, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal openai params: %v", err)
	}
	if !strings.Contains(string(rawOAI), `"tool_choice":"none"`) {
		t.Fatalf("openai params missing tool_choice=none: %s", rawOAI)
	}

	// 2. Anthropic
	var seenAnthropic map[string]any
	aSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &seenAnthropic)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer aSrv.Close()
	a := NewAnthropicLLM(AnthropicConfig{BaseURL: aSrv.URL, APIKey: "k"})
	if _, err := a.Generate(ctxNone, "claude-sonnet-4-20250514", msgs, tools, ""); err != nil {
		t.Fatalf("anthropic Generate: %v", err)
	}
	tc, ok := seenAnthropic["tool_choice"].(map[string]any)
	if !ok || tc["type"] != "none" {
		t.Fatalf("anthropic missing tool_choice={type:none}: %v", seenAnthropic["tool_choice"])
	}

	// 3. Google Gemini
	g := NewGoogleLLM(GoogleConfig{BaseURL: "http://127.0.0.1:1", APIKey: "k"})
	gReq := g.toGeminiRequest(ctxNone, "gemini-2.5-pro", msgs, tools, "")
	if gReq.ToolConfig == nil || gReq.ToolConfig.FunctionCallingConfig.Mode != "NONE" {
		t.Fatalf("gemini missing ToolConfig.Mode=NONE: %+v", gReq.ToolConfig)
	}
}
