package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"xbot/llm"
)

func TestEmptyReplyAfterReasoning_RetriesAndAdvancesRLTrace(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XBOT_RL_DUMP", filepath.Join(dir, "rl.jsonl"))

	s := newRunState(RunConfig{AgentID: "main", Model: "test-model", MaxOutputTokens: 4096})
	s.structuredProgress = &StructuredProgress{Iteration: 1}
	s.curIteration = 1
	s.messages = []llm.ChatMessage{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "inspect /app/pretrain.py"},
	}
	s.iterPromptMessages = append([]llm.ChatMessage(nil), s.messages...)

	emptyResp := &llm.LLMResponse{
		Content:          "",
		ReasoningContent: "Let me run Shell to inspect /app/pretrain.py.",
		FinishReason:     llm.FinishReasonStop,
	}

	// Retry 1: must trigger continuation nudge and advance RL trace from 1 -> 2.
	out, retry := s.handleFinalResponse(context.Background(), emptyResp)
	if !retry || out != nil {
		t.Fatalf("retry 1: want (nil, true), got (%+v, %v)", out, retry)
	}
	if s.emptyReplyRetryCount != 1 {
		t.Fatalf("emptyReplyRetryCount = %d, want 1", s.emptyReplyRetryCount)
	}
	if s.rlTraceIdx != 2 {
		t.Fatalf("rlTraceIdx = %d, want 2 after advanceRLTrace", s.rlTraceIdx)
	}
	if len(s.messages) != 4 || s.messages[2].Role != "assistant" || s.messages[3].Role != "user" {
		t.Fatalf("unexpected continuation messages: %+v", s.messages)
	}
	if !strings.Contains(s.messages[3].Content, "tool call or final answer") {
		t.Fatalf("unexpected nudge content: %q", s.messages[3].Content)
	}

	// Next turn succeeds with a tool call -> must reset emptyReplyRetryCount to 0.
	toolResp := &llm.LLMResponse{
		ReasoningContent: "Issuing Shell now.",
		ToolCalls:        []llm.ToolCall{{ID: "call_1", Name: "Shell", Arguments: `{"command":"ls"}`}},
		FinishReason:     llm.FinishReasonToolCalls,
	}
	out, retry = s.handleFinalResponse(context.Background(), toolResp)
	if retry || out != nil {
		t.Fatalf("tool call turn: want (nil, false), got (%+v, %v)", out, retry)
	}
	if s.emptyReplyRetryCount != 0 {
		t.Fatalf("emptyReplyRetryCount = %d after tool call, want 0", s.emptyReplyRetryCount)
	}
}

func TestEmptyReplyAfterReasoning_StopsAfterMaxRetries(t *testing.T) {
	s := newRunState(RunConfig{AgentID: "main", Model: "test-model", MaxOutputTokens: 4096})
	s.structuredProgress = &StructuredProgress{Iteration: 1}
	s.messages = []llm.ChatMessage{{Role: "user", Content: "hi"}}

	emptyResp := &llm.LLMResponse{
		Content:          "   \n\n  ",
		ReasoningContent: "Thinking without emitting output.",
		FinishReason:     llm.FinishReasonStop,
	}

	// Retries 1 and 2 must retry.
	for i := 1; i <= 2; i++ {
		out, retry := s.handleFinalResponse(context.Background(), emptyResp)
		if !retry || out != nil {
			t.Fatalf("attempt %d: want (nil, true), got (%+v, %v)", i, out, retry)
		}
	}

	// 3rd consecutive empty reply must stop (no infinite loop) and return final output.
	out, retry := s.handleFinalResponse(context.Background(), emptyResp)
	if retry || out == nil {
		t.Fatalf("attempt 3: want (non-nil, false), got (%+v, %v)", out, retry)
	}
	if out.ReasoningContent != emptyResp.ReasoningContent {
		t.Fatalf("reasoning lost on final exit: %q", out.ReasoningContent)
	}
}

func TestEmptyReplyAfterReasoning_DoesNotTriggerOnNormalOrNoReasoningOrContentFilter(t *testing.T) {
	cases := []struct {
		name string
		resp *llm.LLMResponse
	}{
		{
			name: "normal_non_empty_content",
			resp: &llm.LLMResponse{
				Content:          "All done.",
				ReasoningContent: "Verified tests pass.",
				FinishReason:     llm.FinishReasonStop,
			},
		},
		{
			name: "empty_without_reasoning",
			resp: &llm.LLMResponse{
				Content:          "",
				ReasoningContent: "",
				FinishReason:     llm.FinishReasonStop,
			},
		},
		{
			name: "content_filter_with_reasoning",
			resp: &llm.LLMResponse{
				Content:          "",
				ReasoningContent: "Some thought",
				FinishReason:     llm.FinishReasonContentFilter,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newRunState(RunConfig{AgentID: "main", Model: "test-model", MaxOutputTokens: 4096})
			s.messages = []llm.ChatMessage{{Role: "user", Content: "hi"}}
			out, retry := s.handleFinalResponse(context.Background(), tc.resp)
			if retry || out == nil {
				t.Fatalf("%s: want (non-nil, false), got (%+v, %v)", tc.name, out, retry)
			}
			if s.emptyReplyRetryCount != 0 {
				t.Fatalf("%s: emptyReplyRetryCount = %d, want 0", tc.name, s.emptyReplyRetryCount)
			}
		})
	}
}
