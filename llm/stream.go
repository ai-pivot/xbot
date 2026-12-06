package llm

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// streamIdleTimeout is the maximum silence allowed between SSE chunks before
// a stream is considered hung. Set to 300s (5 min) because Gemini native SSE
// buffers the entire functionCall.args JSON object server-side before emitting
// the functionCall chunk.
var streamIdleTimeout = 300 * time.Second

// snapshotToolCalls returns an ordered copy of the accumulated tool call deltas.
// Used by the onToolCall streaming callback to notify UI of tool names as
// soon as they arrive (before arguments finish streaming).
func snapshotToolCalls(toolCalls map[int]*ToolCallDelta) []ToolCallDelta {
	if len(toolCalls) == 0 {
		return nil
	}
	maxIdx := -1
	for idx := range toolCalls {
		if idx > maxIdx {
			maxIdx = idx
		}
	}
	result := make([]ToolCallDelta, 0, maxIdx+1)
	for i := 0; i <= maxIdx; i++ {
		if tc, ok := toolCalls[i]; ok {
			result = append(result, *tc)
		}
	}
	return result
}

// orderedToolCalls converts the map-based tool call accumulation into an
// ordered slice, sorted by stream index.
func orderedToolCalls(toolCalls map[int]*ToolCallDelta) []ToolCall {
	if len(toolCalls) == 0 {
		return nil
	}
	maxIdx := -1
	for idx := range toolCalls {
		if idx > maxIdx {
			maxIdx = idx
		}
	}
	result := make([]ToolCall, 0, len(toolCalls))
	for i := 0; i <= maxIdx; i++ {
		tc, ok := toolCalls[i]
		if !ok {
			continue
		}
		result = append(result, ToolCall{
			ID:        tc.ID,
			Name:      tc.Name,
			Arguments: tc.Arguments,
		})
	}
	return result
}

// safeCallback invokes f with a panic recovery guard and context cancellation check.
func safeCallback(ctx context.Context, f func(string), s string) {
	if f == nil {
		return
	}
	func() {
		defer func() { recover() }()
		select {
		case <-ctx.Done():
			return
		default:
		}
		f(s)
	}()
}

// CollectStream collects all events from a stream channel and assembles them into a single LLMResponse.
// It handles content, reasoning content, tool calls (accumulating deltas by index), usage, and finish reason.
// Returns an error if the stream emits an EventError or if ctx is cancelled during collection.
func CollectStream(ctx context.Context, eventCh <-chan StreamEvent) (*LLMResponse, error) {
	return CollectStreamWithCallback(ctx, eventCh, nil, nil, nil, nil)
}

// CollectStreamWithCallback is like CollectStream but calls onContent with the
// accumulated text content after each EventContent delta. Optionally calls
// onReasoning with accumulated reasoning content after each EventReasoningContent
// delta (for real-time thinking/reasoning display). Optionally calls onToolCall
// with the current snapshot of tool calls whenever a new tool name arrives in
// the stream — this enables early tool detection (showing "generating tool X"
// before arguments finish streaming, similar to Cursor). EventError handling
// is identical to CollectStream (returns partial content).
//
// TTFT baseline: CollectStreamWithCallback measures from the moment collection
// starts. Callers that start collecting AFTER the request was sent (GenerateStream
// blocks until the SSE connection is established and the first chunks may
// already be buffered in eventCh) MUST use CollectStreamWithCallbackFrom with
// the request-send timestamp — otherwise TTFT silently drops the entire
// request-setup window (DNS+TLS+request+response headers) and reports only
// the local collection latency (~0ms when the first chunk is pre-buffered).
func CollectStreamWithCallback(ctx context.Context, eventCh <-chan StreamEvent, onContent func(content string), onReasoning func(content string), onToolCall func(toolCalls []ToolCallDelta), onUsage func(usage *TokenUsage)) (*LLMResponse, error) {
	return CollectStreamWithCallbackFrom(ctx, eventCh, time.Now(), onContent, onReasoning, onToolCall, onUsage)
}

// CollectStreamWithCallbackFrom is CollectStreamWithCallback with an explicit
// requestStart timestamp (the moment the HTTP request was SENT, recorded by
// the caller BEFORE initiating the request). TTFT/TotalMs are measured from
// requestStart so the request-setup window is included — the only correct
// definition of time-to-first-token.
func CollectStreamWithCallbackFrom(ctx context.Context, eventCh <-chan StreamEvent, requestStart time.Time, onContent func(content string), onReasoning func(content string), onToolCall func(toolCalls []ToolCallDelta), onUsage func(usage *TokenUsage)) (*LLMResponse, error) {
	var resp LLMResponse
	var content strings.Builder
	var reasoningContent strings.Builder
	// Responses API 的 reasoning items（含 encrypted_content）——必须原样回传，
	// 跨流式事件累积（见 llm/openai_responses.go）。
	var reasoningItems []ReasoningItem
	toolCalls := make(map[int]*ToolCallDelta) // index → accumulated delta
	var gotDone bool                          // tracks whether EventDone was explicitly received

	var firstChunkAt time.Time
	var lastChunkAt time.Time
	var chunkCount int64 // all chunk types: content + reasoning + tool_call
	// 2026-12-02：逐 token logprob 累积（GRPO/RL 用；默认不产生事件 ⇒ 保持 nil）
	var tokenLogprobs []TokenLogprob
	// 2026-12-02：R3 路由快照（base64）；流式下取最后一个非空值
	var routedExperts string
	var promptTokenIDs []int64

	finalizeStats := func() {
		// 2026-12-02：把累积的 token logprob 挂到响应上（GRPO/RL 用）。
		// 无论是否收到 chunk 都赋值（nil 时等于不改动）。
		resp.TokenLogprobs = tokenLogprobs
		resp.RoutedExperts = routedExperts
		// 2026-12-04：prompt 的真实 token id（引擎直发，RL/GRPO 拼 prompt 必需）
		resp.PromptTokenIDs = promptTokenIDs
		if firstChunkAt.IsZero() {
			return // no chunks received
		}
		totalMs := time.Since(requestStart).Milliseconds()
		ttftMs := firstChunkAt.Sub(requestStart).Milliseconds()
		stats := &StreamStats{
			TTFTMs:  ttftMs,
			TotalMs: totalMs,
			Chunks:  chunkCount,
		}
		// SSE interval: chunk-based, includes network/SSE/hub latency
		if chunkCount > 1 {
			stats.SSEIntervalMs = lastChunkAt.Sub(firstChunkAt).Milliseconds() / (chunkCount - 1)
		}
		// True TPOT: use API-returned completion_tokens (model generation rate,
		// excludes network/SSE latency). TPOT = (Total - TTFT) / (tokens - 1).
		generationMs := totalMs - ttftMs
		if generationMs < 0 {
			generationMs = 0
		}
		tokens := resp.Usage.CompletionTokens
		if tokens > 1 {
			stats.TPOTMs = generationMs / (tokens - 1)
			// Average generation speed (tokens/sec), excluding TTFT
			if generationMs > 0 {
				stats.TokensPerSec = tokens * 1000 / generationMs
			}
		} else if chunkCount > 1 {
			// Fallback when completion_tokens unavailable (stream cancelled
			// before usage event): use SSE interval as approximate TPOT
			stats.TPOTMs = stats.SSEIntervalMs
		}
		resp.StreamStats = stats
	}

	// Idle timeout: if no chunk arrives for this duration, the stream is considered
	// hung and we return an error. This replaces the old approach of using ctx deadline
	// as a total stream timeout, which incorrectly killed actively-streaming responses
	// that simply took longer than the deadline to generate all output.
	//
	// Why 300s (5 min) instead of 120s:
	// Google Gemini native SSE does NOT stream functionCall.args incrementally — the
	// server buffers the entire JSON arguments object (e.g., a 40KB+ HTML/code file in
	// FileCreate/FileReplace) and emits a single functionCall chunk only after all
	// argument tokens are generated. A 120s idle cutoff prematurely kills large tool
	// calls after the initial thought chunk and triggers 5 futile retries.
	idleTimeout := streamIdleTimeout
	idleTimer := time.NewTimer(idleTimeout)
	defer idleTimer.Stop()

	for {
		// Explicit context check BEFORE the select. Go's select is pseudo-random
		// when multiple cases are ready. If ctx is canceled AND the event channel
		// has buffered data, the select may pick eventCh over ctx.Done(), causing
		// the stream to complete normally without detecting the cancellation.
		// This check guarantees ctx.Err() is seen on every iteration.
		if err := ctx.Err(); err != nil {
			resp.Content = content.String()
			resp.ReasoningContent = reasoningContent.String()
			resp.ToolCalls = orderedToolCalls(toolCalls)
			resp.ReasoningItems = reasoningItems
			finalizeStats()
			return &resp, err
		}
		select {
		case <-ctx.Done():
			// Caller cancelled or their total deadline exceeded.
			// Return partial content accumulated so far.
			resp.Content = content.String()
			resp.ReasoningContent = reasoningContent.String()
			resp.ToolCalls = orderedToolCalls(toolCalls)
			resp.ReasoningItems = reasoningItems
			finalizeStats()
			return &resp, ctx.Err()

		case <-idleTimer.C:
			// No chunk received for streamIdleTimeout — stream is hung.
			resp.Content = content.String()
			resp.ReasoningContent = reasoningContent.String()
			resp.ToolCalls = orderedToolCalls(toolCalls)
			resp.ReasoningItems = reasoningItems
			finalizeStats()
			return &resp, fmt.Errorf("stream idle timeout after %v: %w", streamIdleTimeout, context.DeadlineExceeded)

		case ev, ok := <-eventCh:
			if !ok {
				if !gotDone {
					resp.Content = content.String()
					resp.ReasoningContent = reasoningContent.String()
					resp.ToolCalls = orderedToolCalls(toolCalls)
					resp.ReasoningItems = reasoningItems
					finalizeStats()
					return &resp, fmt.Errorf("stream ended without EventDone (possible truncation)")
				}
				// Channel closed normally — stream completed.
				resp.Content = content.String()
				resp.ReasoningContent = reasoningContent.String()
				resp.ToolCalls = orderedToolCalls(toolCalls)
				resp.ReasoningItems = reasoningItems
				finalizeStats()

				// Infer finish_reason from actual response data.
				// Some providers send "stop" instead of "tool_calls" even when tool_calls are present.
				if resp.FinishReason == "" && len(resp.ToolCalls) > 0 {
					resp.FinishReason = FinishReasonToolCalls
				}
				return &resp, nil
			}

			// Record chunk timing — any event type counts (content, reasoning, tool_call).
			now := time.Now()
			if firstChunkAt.IsZero() {
				firstChunkAt = now
			}
			lastChunkAt = now
			chunkCount++

			// Reset idle timer — we received a chunk, so the stream is alive.
			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}
			idleTimer.Reset(streamIdleTimeout)

			switch ev.Type {
			case EventContent:
				content.WriteString(ev.Content)
				safeCallback(ctx, onContent, content.String())
			case EventRoutedExperts:
				// 2026-12-02：R3——取最后一个非空的路由快照
				if ev.RoutedExperts != "" {
					routedExperts = ev.RoutedExperts
				}
			case EventPromptTokenIDs:
				// 2026-12-04：prompt 的真实 token id（引擎直发）。同一次请求只发一次，
				// 但重试/多 choice 时可能重复 —— 取最后一个非空。
				if len(ev.PromptTokenIDs) > 0 {
					promptTokenIDs = ev.PromptTokenIDs
				}
			case EventTokenLogprob:
				// 2026-12-02：逐 token logprob（GRPO/RL 训练用）。
				if ev.TokenLogprob != nil {
					tokenLogprobs = append(tokenLogprobs, *ev.TokenLogprob)
				}
			case EventReasoningContent:
				reasoningContent.WriteString(ev.ReasoningContent)
				safeCallback(ctx, onReasoning, reasoningContent.String())
			case EventReasoningItem:
				// Responses API：reasoning item（id/encrypted_content/summary）。
				// 同一 id 可能来两次（output_item.done 与 response.completed），
				// 后者补齐 encrypted_content ⇒ 按 id 合并而不是重复追加。
				if ev.ReasoningItem == nil {
					continue
				}
				merged := false
				for i := range reasoningItems {
					if reasoningItems[i].ID != ev.ReasoningItem.ID {
						continue
					}
					if ev.ReasoningItem.EncryptedContent != "" {
						reasoningItems[i].EncryptedContent = ev.ReasoningItem.EncryptedContent
					}
					if ev.ReasoningItem.Summary != "" {
						reasoningItems[i].Summary = ev.ReasoningItem.Summary
					}
					if ev.ReasoningItem.Content != "" {
						reasoningItems[i].Content = ev.ReasoningItem.Content
					}
					merged = true
					break
				}
				if !merged {
					reasoningItems = append(reasoningItems, *ev.ReasoningItem)
				}
			case EventToolCall:
				if ev.ToolCall == nil {
					continue
				}
				idx := ev.ToolCall.Index
				tc := toolCalls[idx]
				if tc == nil {
					tc = &ToolCallDelta{Index: idx}
					toolCalls[idx] = tc
				}
				if ev.ToolCall.ID != "" {
					tc.ID = ev.ToolCall.ID
				}
				if ev.ToolCall.Name != "" {
					tc.Name = ev.ToolCall.Name
				}
				if ev.ToolCall.ArgumentsComplete {
					tc.Arguments = ev.ToolCall.Arguments
				} else {
					tc.Arguments += ev.ToolCall.Arguments
				}
				// Fire callback on every tool call event (name arrival + argument
				// progress). Originally fired only on name arrival for early tool
				// detection. Now also fires on argument deltas so the UI can show
				// real-time argument generation progress (e.g. "42 chars").
				// The TUI's ~100ms tick rate naturally coalesces high-frequency
				// deltas — no explicit throttle needed here.
				if onToolCall != nil {
					func() {
						defer func() { recover() }()
						select {
						case <-ctx.Done():
							return
						default:
						}
						onToolCall(snapshotToolCalls(toolCalls))
					}()
				}
			case EventUsage:
				if ev.Usage != nil {
					resp.Usage = *ev.Usage
					if onUsage != nil {
						func() {
							defer func() { recover() }()
							select {
							case <-ctx.Done():
								return
							default:
							}
							onUsage(ev.Usage)
						}()
					}
				}
			case EventDone:
				gotDone = true
				if ev.FinishReason != "" {
					resp.FinishReason = ev.FinishReason
				}
			case EventError:
				if ev.Error != "" {
					// Return partial content accumulated so far instead of nil,
					// so the engine can display what was received before the stream broke.
					resp.Content = content.String()
					resp.ReasoningContent = reasoningContent.String()
					resp.ToolCalls = orderedToolCalls(toolCalls)
					resp.ReasoningItems = reasoningItems
					finalizeStats()
					return &resp, fmt.Errorf("stream error: %s", ev.Error)
				}
			}
		}
	}
}

// sendStreamEvent sends ev to ch unless ctx is cancelled, preventing stream
// pump goroutines from blocking forever when CollectStream returns early.
func sendStreamEvent(ctx context.Context, ch chan<- StreamEvent, ev StreamEvent) bool {
	select {
	case ch <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

// trySendStreamEvent attempts a non-blocking send on ch (used on cancellation
// paths where the consumer may have already stopped reading).
func trySendStreamEvent(ch chan<- StreamEvent, ev StreamEvent) {
	select {
	case ch <- ev:
	default:
	}
}
