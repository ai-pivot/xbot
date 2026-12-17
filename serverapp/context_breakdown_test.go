package serverapp

import (
	"strings"
	"testing"

	"xbot/llm"
	"xbot/storage/common"
)

func TestComputeContextBreakdownReconciliation(t *testing.T) {
	msgs := []llm.ChatMessage{
		{Role: "user", Content: "请帮我分析一下上下文组成"},
		{
			Role:             "assistant",
			Content:          "好的，我先查一下代码。",
			ReasoningContent: "需要先读 rpc_table.go 和 ContextRing.tsx",
			ToolCalls:        []llm.ToolCall{{Name: "Read", Arguments: `{"path":"serverapp/rpc_table.go"}`}},
		},
		{Role: "tool", ToolName: "Read", Content: strings.Repeat("package serverapp // tool output line\n", 100)},
	}

	// Case 1: authoritative prompt_tokens > raw history + liveSystemTokens
	// (e.g. heuristic underestimates code/JSON tokens). Residual MUST be scaled
	// proportionally across all buckets instead of dumped into System.
	const liveSys int64 = 400
	const authTotal int64 = 12000
	b := computeContextBreakdown(msgs, authTotal, liveSys)
	if b == nil {
		t.Fatal("expected non-nil breakdown")
	}
	if b.MessageCount != 3 {
		t.Fatalf("MessageCount = %d, want 3", b.MessageCount)
	}
	if b.System <= 0 || b.User <= 0 || b.Assistant <= 0 || b.Thinking <= 0 || b.Tools <= 0 {
		t.Fatalf("expected all 5 buckets > 0, got %+v", *b)
	}
	sum := b.System + b.User + b.Assistant + b.Thinking + b.Tools
	if sum != authTotal {
		t.Fatalf("sum = %d, want exact %d (breakdown=%+v)", sum, authTotal, *b)
	}
	// System must stay proportional (~20-35% of 12000 here, NOT >85% from residual dumping).
	if b.System >= b.Tools {
		t.Fatalf("expected Tools (%d) > System (%d) when tool output dominates; got %+v", b.Tools, b.System, *b)
	}

	// Case 2: authoritative prompt_tokens < raw estimate → proportional scaling, exact sum.
	const smallAuth int64 = 25
	b2 := computeContextBreakdown(msgs, smallAuth, liveSys)
	sum2 := b2.System + b2.User + b2.Assistant + b2.Thinking + b2.Tools
	if sum2 != smallAuth {
		t.Fatalf("scaled sum = %d, want exact %d (breakdown=%+v)", sum2, smallAuth, *b2)
	}
}

func TestHydrateAssistantContentFromIterations(t *testing.T) {
	msgs := []llm.ChatMessage{
		{Role: "user", Content: "hi", TurnID: 10},
		{Role: "assistant", Content: "", ToolCalls: []llm.ToolCall{{Name: "Read"}}, TurnID: 10},
		{Role: "tool", Content: "ok", TurnID: 10},
		// v55+ final assistant row has empty Content; real text lives in iteration_history.
		{Role: "assistant", Content: "", TurnID: 10},
	}

	hydrateAssistantContentFromIterations(msgs, func(turnIDs []uint64) (map[uint64][]common.IterationRecord, error) {
		if len(turnIDs) != 1 || turnIDs[0] != 10 {
			t.Fatalf("unexpected turnIDs: %v", turnIDs)
		}
		return map[uint64][]common.IterationRecord{
			10: {
				{Iteration: 1, Content: "intermediate"},
				{Iteration: 2, Content: "final hydrated reply"},
			},
		}, nil
	})

	if msgs[3].Content != "final hydrated reply" {
		t.Fatalf("expected final assistant content hydrated, got %q", msgs[3].Content)
	}
	if msgs[1].Content != "" {
		t.Fatalf("expected intermediate tool-call assistant row unchanged, got %q", msgs[1].Content)
	}
}
