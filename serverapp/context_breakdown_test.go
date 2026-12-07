package serverapp

import (
	"testing"

	"xbot/llm"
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
		{Role: "tool", ToolName: "Read", Content: "package serverapp\n// file content here..."},
	}

	// Case 1: authoritative prompt_tokens > raw history estimate (typical: system prompt + tool schemas).
	const authTotal int64 = 12000
	b := computeContextBreakdown(msgs, authTotal)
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

	// Case 2: authoritative prompt_tokens < raw history estimate → proportional scaling, exact sum.
	const smallAuth int64 = 25
	b2 := computeContextBreakdown(msgs, smallAuth)
	sum2 := b2.System + b2.User + b2.Assistant + b2.Thinking + b2.Tools
	if sum2 != smallAuth {
		t.Fatalf("scaled sum = %d, want exact %d (breakdown=%+v)", sum2, smallAuth, *b2)
	}
}
