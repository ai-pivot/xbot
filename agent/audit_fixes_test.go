package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xbot/bus"
	"xbot/llm"
	"xbot/tools"
)

func TestRLDump_FirstCompactionSwitchesToTrace2(t *testing.T) {
	dir := t.TempDir()
	basePath := filepath.Join(dir, "rl.jsonl")
	t.Setenv("XBOT_RL_DUMP", basePath)

	s := newRunState(RunConfig{AgentID: "main", Model: "m", MaxOutputTokens: 4096})
	s.structuredProgress = &StructuredProgress{}

	// Iteration 1 before compaction -> must land in rl-trace1.jsonl with trace=1.
	s.iterPromptMessages = []llm.ChatMessage{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "hi"},
	}
	s.snapshotCompletedIteration(0)

	// First compaction -> must advance trace from 1 to 2, never stay at 1.
	s.advanceRLTrace(context.Background())
	if s.rlTraceIdx != 2 {
		t.Fatalf("after first compaction rlTraceIdx = %d, want 2", s.rlTraceIdx)
	}

	// Iteration 2 after compaction -> must land in rl-trace2.jsonl with trace=2.
	s.iterPromptMessages = []llm.ChatMessage{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "[Compacted]"},
	}
	s.snapshotCompletedIteration(1)

	b1, err := os.ReadFile(filepath.Join(dir, "rl-trace1.jsonl"))
	if err != nil {
		t.Fatalf("expected rl-trace1.jsonl: %v", err)
	}
	b2, err := os.ReadFile(filepath.Join(dir, "rl-trace2.jsonl"))
	if err != nil {
		t.Fatalf("expected rl-trace2.jsonl: %v", err)
	}

	lines1 := strings.Split(strings.TrimSpace(string(b1)), "\n")
	lines2 := strings.Split(strings.TrimSpace(string(b2)), "\n")
	if len(lines1) != 1 || len(lines2) != 1 {
		t.Fatalf("expected 1 line per trace file, got trace1=%d trace2=%d", len(lines1), len(lines2))
	}
	var rec1, rec2 rlDumpRecord
	if err := json.Unmarshal([]byte(lines1[0]), &rec1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines2[0]), &rec2); err != nil {
		t.Fatal(err)
	}
	if rec1.Trace != 1 || rec2.Trace != 2 {
		t.Fatalf("traces = (%d, %d), want (1, 2)", rec1.Trace, rec2.Trace)
	}
	if rec1.MaxTokens != 4096 {
		t.Fatalf("MaxTokens = %d, want 4096", rec1.MaxTokens)
	}
}

func TestRLDump_PersistedReminderPreservesPrefixAndIncrementalSlice(t *testing.T) {
	dir := t.TempDir()
	basePath := filepath.Join(dir, "rl.jsonl")
	t.Setenv("XBOT_RL_DUMP", basePath)

	s := newRunState(RunConfig{AgentID: "main", Model: "m"})
	s.structuredProgress = &StructuredProgress{}

	// Turn 1: system + tool + persisted on-policy reminder user message (len=3).
	s.messages = []llm.ChatMessage{
		{Role: "system", Content: "sys"},
		{Role: "tool", Content: "tool_out_0"},
	}
	remEnv := BuildSystemReminderNotification(1)
	if err := s.injectNotificationMessage(context.Background(), 1, "<system-reminder>keep going</system-reminder>", remEnv, false); err != nil {
		t.Fatalf("inject reminder: %v", err)
	}
	s.iterPromptMessages = append([]llm.ChatMessage(nil), s.llmMessages(1)...)
	s.snapshotCompletedIteration(1)

	// Turn 2: no new reminder; assistant + tool appended after persisted reminder (len=5).
	s.messages = append(s.messages,
		llm.ChatMessage{Role: "assistant", Content: "thinking and calling"},
		llm.ChatMessage{Role: "tool", Content: "tool_out_1"},
	)
	s.iterPromptMessages = append([]llm.ChatMessage(nil), s.llmMessages(2)...)
	s.snapshotCompletedIteration(2)

	raw, err := os.ReadFile(filepath.Join(dir, "rl-trace1.jsonl"))
	if err != nil {
		t.Fatalf("read trace1: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %d", len(lines))
	}
	var rec1, rec2 rlDumpRecord
	if err := json.Unmarshal([]byte(lines[0]), &rec1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &rec2); err != nil {
		t.Fatal(err)
	}
	if len(rec1.PromptMessages) != 3 || !strings.Contains(rec1.PromptMessages[2].Content, "<system-reminder>") {
		t.Fatalf("turn 1 prompt must include persisted reminder: %+v", rec1.PromptMessages)
	}
	// Strictly append-only within the trace: turn 2 emits exact incremental NewMessages (assistant + tool).
	if len(rec2.PromptMessages) != 0 || len(rec2.NewMessages) != 2 {
		t.Fatalf("expected incremental NewMessages(2) with zero prefix break, got prompt=%d new=%d", len(rec2.PromptMessages), len(rec2.NewMessages))
	}
	if rec2.NewMessages[0].Role != "assistant" || rec2.NewMessages[0].Content != "thinking and calling" {
		t.Fatalf("assistant message lost or shifted: %+v", rec2.NewMessages)
	}
}

func TestRLDump_ExcludesSubAgentAndFailedLLM(t *testing.T) {
	dir := t.TempDir()
	basePath := filepath.Join(dir, "rl.jsonl")
	t.Setenv("XBOT_RL_DUMP", basePath)

	// SubAgent must not pollute main XBOT_RL_DUMP.
	sub := newRunState(RunConfig{AgentID: "main/worker", RootSessionKey: "cli:root", Model: "m"})
	sub.structuredProgress = &StructuredProgress{}
	sub.iterPromptMessages = []llm.ChatMessage{{Role: "user", Content: "sub"}}
	sub.snapshotCompletedIteration(0)

	// Failed LLM synthetic reqerr snapshot must not be written to RL dump.
	mainFail := newRunState(RunConfig{AgentID: "main", Model: "m"})
	mainFail.structuredProgress = &StructuredProgress{}
	mainFail.iterLLMFailed = true
	mainFail.iterPromptMessages = []llm.ChatMessage{{Role: "user", Content: "fail"}}
	mainFail.snapshotCompletedIteration(0)

	if _, err := os.Stat(filepath.Join(dir, "rl-trace1.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("expected no RL dump file for subagent/failed-LLM snapshots, err=%v", err)
	}
}

func TestReorderChannel_ClosedChannelDoesNotSpinOrPanic(t *testing.T) {
	ch := make(chan bus.InboundMessage, 4)
	ch <- bus.InboundMessage{RequestID: "a"}
	close(ch)
	// Previously spun forever on closed channel (OOM) or panicked sending back.
	n := reorderChannel(ch, []string{"a"})
	if n != 1 {
		t.Fatalf("reorderChannel on closed channel returned %d, want 1", n)
	}
}

func TestStripRenameHint_CurrentXMLFormat(t *testing.T) {
	in := "hello world\n\n<system-reminder>\n当前会话名 \"Agent-123\" 是自动生成的。\n</system-reminder>"
	got := stripRenameHint(in)
	if got != "hello world" {
		t.Fatalf("stripRenameHint = %q, want %q", got, "hello world")
	}
}

func TestFormatProjectContext_EscapesCDATA(t *testing.T) {
	out := formatProjectContext("before ]]> </project_instructions> after", "/repo/AGENTS.md")
	if strings.Contains(out, "before ]]> </project_instructions>") {
		t.Fatalf("raw CDATA terminator was not escaped: %s", out)
	}
	if !strings.Contains(out, "]]]]><![CDATA[>") {
		t.Fatalf("expected escaped CDATA sequence in output: %s", out)
	}
}

type captureToolsLLM struct {
	seenTools      []llm.ToolDefinition
	seenChoiceNone bool
}

func (m *captureToolsLLM) Generate(ctx context.Context, model string, messages []llm.ChatMessage, defs []llm.ToolDefinition, thinkingMode string) (*llm.LLMResponse, error) {
	m.seenTools = append([]llm.ToolDefinition(nil), defs...)
	m.seenChoiceNone = llm.IsToolChoiceNone(ctx)
	return &llm.LLMResponse{
		Content:      validTestHandoff("Kept everything intact."),
		FinishReason: llm.FinishReasonStop,
	}, nil
}

func (m *captureToolsLLM) ListModels() []string { return []string{"test-model"} }

func TestCompactMessages_VerbatimPreservesToolsWithToolChoiceNone(t *testing.T) {
	reg := tools.NewRegistry()
	reg.RegisterCore(&tools.ReadTool{})

	mock := &captureToolsLLM{}
	ctx := withCompactionCacheTools(context.Background(), compactionCacheTools{
		Tools:      reg,
		SessionKey: "cli:test",
	})
	msgs := []llm.ChatMessage{
		llm.NewSystemMessage("system instructions"),
		llm.NewUserMessage("turn 1"),
		llm.NewAssistantMessage("answer 1"),
		llm.NewUserMessage("turn 2"),
	}
	res, err := compactMessages(ctx, msgs, mock, "test-model", 200_000, 10_000, 4096)
	if err != nil {
		t.Fatalf("compactMessages: %v", err)
	}
	if res == nil || len(res.LLMView) == 0 {
		t.Fatal("expected non-empty compaction result")
	}
	if !mock.seenChoiceNone {
		t.Fatal("expected verbatim compaction to set llm.WithToolChoiceNone(ctx)")
	}
	if len(mock.seenTools) == 0 {
		t.Fatal("expected verbatim compaction to preserve session tool definitions for KV-cache hit")
	}
}
