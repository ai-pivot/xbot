package agent

import (
	"context"
	"strings"
	"testing"

	"xbot/llm"
)

func TestRewriteSyntheticPairsForLLM_AllNotificationTypesAndAlternation(t *testing.T) {
	types := []struct {
		name string
		id   string
		body string
	}{
		{"background_task_result", "bg_1", "exit=0 ok"},
		{"bg_subagent_completed", "bgsub_1", "subagent done"},
		{"cron_fired", "cron_1", "tick"},
		{"user_interrupt", "ui_1", "please check X"},
		{"async_message", "async_1", "peer msg"},
		{"delivered_message", "del_1", "delivered"},
		{"structured_notice", "st_1", "approved"},
		{"pre_turn_end", "pte_1", "continue"},
	}

	for _, tc := range types {
		a, tm := newSyntheticToolPair(tc.name, tc.id, tc.body)
		in := []llm.ChatMessage{
			{Role: "system", Content: "sys"},
			{Role: "user", Content: "initial request"},
			{Role: "assistant", Content: "working"},
			a,
			tm,
		}
		got := rewriteSyntheticPairsForLLM(in)
		// Input slice must not be mutated (DB/UI keeps synthetic pair intact).
		if len(in) != 5 || in[3].Role != "assistant" || in[4].Role != "tool" {
			t.Fatalf("%s: input mutated", tc.name)
		}
		if len(got) != 4 {
			t.Fatalf("%s: got %d msgs, want 4", tc.name, len(got))
		}
		last := got[3]
		if last.Role != "user" {
			t.Fatalf("%s: rewritten role=%q, want user", tc.name, last.Role)
		}
		if !strings.Contains(last.Content, `<task-notification type="`+tc.name+`" id="`+tc.id+`">`) ||
			!strings.Contains(last.Content, tc.body) {
			t.Fatalf("%s: unexpected notification content: %q", tc.name, last.Content)
		}
	}

	// Two consecutive synthetic notifications must merge into ONE user message (no user->user).
	a1, t1 := newSyntheticToolPair("background_task_result", "bg_1", "first")
	a2, t2 := newSyntheticToolPair("bg_subagent_completed", "bgsub_2", "second")
	merged := rewriteSyntheticPairsForLLM([]llm.ChatMessage{
		{Role: "user", Content: "hi"},
		{Role: "assistant", Content: "ok"},
		a1, t1,
		a2, t2,
	})
	if len(merged) != 3 {
		t.Fatalf("consecutive notifications must merge into 1 user msg, got %d: %+v", len(merged), merged)
	}
	if merged[2].Role != "user" || !strings.Contains(merged[2].Content, "first") || !strings.Contains(merged[2].Content, "second") {
		t.Fatalf("merged content invalid: %+v", merged[2])
	}

	// Real tool calls must NEVER be rewritten.
	real := []llm.ChatMessage{
		{Role: "user", Content: "run ls"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "Shell", Arguments: `{"command":"ls"}`}}},
		llm.NewToolMessage("Shell", "call_1", `{"command":"ls"}`, "file.txt"),
	}
	gotReal := rewriteSyntheticPairsForLLM(real)
	if len(gotReal) != 3 || gotReal[1].Role != "assistant" || gotReal[2].Role != "tool" {
		t.Fatalf("real tool call should remain untouched: %+v", gotReal)
	}
}

func TestLLMMessages_SkipsSystemReminderOnSyntheticNotificationTail(t *testing.T) {
	a, tm := newSyntheticToolPair("background_task_result", "bg_42", "done")
	s := &runState{
		cfg: RunConfig{
			AgentID:       "main",
			WorkspaceRoot: "/tmp/ws",
		},
		messages: []llm.ChatMessage{
			{Role: "user", Content: "run build"},
			{Role: "assistant", Content: "started"},
			a,
			tm,
		},
	}
	if err := s.ensureSystemReminder(context.Background(), 1); err != nil {
		t.Fatalf("ensureSystemReminder: %v", err)
	}
	got := s.llmMessages(1)
	if len(got) != 3 {
		t.Fatalf("expected 3 messages after rewriting synthetic pair, got %d", len(got))
	}
	if strings.Contains(got[2].Content, "<system-reminder") {
		t.Fatalf("system-reminder must NOT attach to trailing <task-notification>: %q", got[2].Content)
	}
	if !strings.Contains(got[2].Content, `<task-notification type="background_task_result" id="bg_42">`) {
		t.Fatalf("expected rewritten <task-notification>, got %q", got[2].Content)
	}

	// Normal user tail MUST still receive <system-reminder>.
	sNormal := &runState{
		cfg: RunConfig{
			AgentID:       "main",
			WorkspaceRoot: "/tmp/ws",
		},
		messages: []llm.ChatMessage{
			{Role: "user", Content: "fix bug"},
		},
	}
	if err := sNormal.ensureSystemReminder(context.Background(), 1); err != nil {
		t.Fatalf("ensureSystemReminder normal: %v", err)
	}
	gotNormal := sNormal.llmMessages(1)
	if len(gotNormal) != 1 || !strings.Contains(gotNormal[0].Content, `<system-reminder role="reminder">`) {
		t.Fatalf("normal user turn must still receive system-reminder, got: %+v", gotNormal)
	}
}
