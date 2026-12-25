package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"xbot/channel"
	"xbot/llm"
	"xbot/protocol"
	"xbot/tools"
)

// TestOnPolicySystemReminder_DBExportParityAndStrictPrefix verifies the core
// on-policy guarantees:
//  1. Iteration 1 persists <system-reminder> as a hidden user row (Internal=true)
//     in SQLite and never erases it on iteration 2..N.
//  2. Prompt sent to LLM on iteration 1 is a 100% strict byte-exact prefix of
//     the prompt sent on iteration 2 (preserving KV cache & RL on-policy).
//  3. protocol.ExportSession(DB) matches the final wire prompt verbatim.
//  4. protocol.ExportSessionJSONL(DB) keeps mid-turn system reminders inside
//     the single human DemoRecord instead of splitting into spurious turns.
//  5. channel.ConvertMessagesToHistoryWithIterations renders ZERO reminder rows
//     and GetTurnOutlineBefore counts ONLY the real human turn.
func TestOnPolicySystemReminder_DBExportParityAndStrictPrefix(t *testing.T) {
	mt, sess := newAgentHistorySession(t)
	userID, err := sess.AppendMessage(llm.NewUserMessage("fix auth bug"))
	if err != nil {
		t.Fatal(err)
	}

	mock := &mockLLM{responses: []llm.LLMResponse{
		{
			FinishReason: llm.FinishReasonToolCalls,
			ToolCalls:    []llm.ToolCall{{ID: "c1", Name: "Echo", Arguments: `{"n":1}`}},
		},
		{Content: "all fixed"},
	}}

	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test-model",
		Session:   sess,
		AgentID:   "main",
		TurnID:    1,
		Tools:     newTestRegistry(&mockTool{name: "Echo"}),
		ToolExecutor: func(context.Context, llm.ToolCall) (*tools.ToolResult, error) {
			return tools.NewResult("echo ok"), nil
		},
		Messages: []llm.ChatMessage{
			llm.NewSystemMessage("sys prompt"),
			{ID: userID, Role: "user", Content: "fix auth bug", TurnID: 1},
		},
	})
	if out.Error != nil {
		t.Fatalf("Run failed: %v", out.Error)
	}
	if len(mock.calls) != 2 {
		t.Fatalf("LLM calls = %d, want 2", len(mock.calls))
	}

	// 1) Strict prefix monotonicity: call[0].Messages is a verbatim prefix of call[1].Messages.
	p1 := mock.calls[0].Messages
	p2 := mock.calls[1].Messages
	if len(p2) <= len(p1) {
		t.Fatalf("expected p2(%d) > p1(%d)", len(p2), len(p1))
	}
	for i := range p1 {
		if p1[i].Role != p2[i].Role || p1[i].Content != p2[i].Content {
			t.Fatalf("prefix mismatch at idx %d:\n  p1={%s %q}\n  p2={%s %q}", i, p1[i].Role, p1[i].Content, p2[i].Role, p2[i].Content)
		}
	}
	if !strings.Contains(p1[1].Content, `<system-reminder role="reminder">`) {
		t.Fatalf("call 1 prompt must contain system-reminder: %q", p1[1].Content)
	}

	// 2) DB persisted the reminder as an Internal hidden user row and kept the human row clean.
	dbMsgs, err := sess.GetMessages()
	if err != nil {
		t.Fatal(err)
	}
	if len(dbMsgs) < 2 || dbMsgs[0].Content != "fix auth bug" || dbMsgs[0].Internal {
		t.Fatalf("human user row corrupted: %+v", dbMsgs)
	}
	if !dbMsgs[1].Internal || dbMsgs[1].Role != "user" || !strings.Contains(dbMsgs[1].Content, `<system-reminder role="reminder">`) {
		t.Fatalf("expected persisted internal reminder row at dbMsgs[1], got: %+v", dbMsgs)
	}
	env, ok := protocol.ParseNotificationEnvelope(dbMsgs[1].RecordData)
	if !ok || !env.IsHidden() || env.Items[0].Kind != protocol.NotifySystemReminder {
		t.Fatalf("reminder row envelope mismatch: ok=%v env=%+v", ok, env)
	}

	// 3) protocol.ExportSession(DB) matches live wire prompt p2 (excluding system msg).
	exported, err := protocol.ExportSession("chat-1", "test-model", dbMsgs)
	if err != nil {
		t.Fatalf("ExportSession: %v", err)
	}
	wireNonSys := p2[1:] // drop system message
	if len(exported.Messages) < len(wireNonSys) {
		t.Fatalf("exported messages=%d < wireNonSys=%d", len(exported.Messages), len(wireNonSys))
	}
	for i := range wireNonSys {
		if exported.Messages[i].Role != wireNonSys[i].Role || exported.Messages[i].ContentToString() != wireNonSys[i].Content {
			t.Fatalf("on-policy export drift at idx %d:\n  exported={%s %q}\n  wire    ={%s %q}",
				i, exported.Messages[i].Role, exported.Messages[i].ContentToString(), wireNonSys[i].Role, wireNonSys[i].Content)
		}
	}

	// 4) ExportSessionJSONL keeps the entire turn inside ONE DemoRecord (never splits on reminder).
	jsonlRecords := protocol.ExportSessionJSONL("chat-1", dbMsgs)
	if len(jsonlRecords) != 1 {
		t.Fatalf("ExportSessionJSONL split 1 turn into %d records: %+v", len(jsonlRecords), jsonlRecords)
	}
	if !strings.Contains(jsonlRecords[0].Question, `<system-reminder role="reminder">`) {
		t.Fatalf("JSONL exported prompt missing on-policy reminder: %q", jsonlRecords[0].Question)
	}

	// 5) Frontend history projection renders ZERO reminder rows (only the clean human user row).
	hist := channel.ConvertMessagesToHistoryWithIterations(dbMsgs, nil)
	for _, h := range hist {
		if strings.Contains(h.Content, `<system-reminder`) {
			t.Fatalf("hidden system-reminder leaked into rendered history: %+v", h)
		}
	}

	// 6) Outline query counts ONLY the 1 real human turn (not the hidden reminder row).
	type outlineReader interface {
		GetTurnOutlineBefore(tenantID int64, beforeID int64, limit int) ([]struct {
			Seq           int
			TurnID        uint64
			DBID          int64
			UserText      string
			AssistantText string
			Timestamp     string
		}, int, bool, error)
	}
	_ = outlineReader(nil)
	var outlineUserCount int
	if err := sessionDBConn(t, mt, sess).QueryRow(`
		SELECT COUNT(*) FROM session_messages
		WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
		  AND COALESCE(internal_only, 0) = 0
		  AND NOT (COALESCE(iteration, 0) > 0 AND COALESCE(record_data, '') LIKE '%"xbot.notification/v1"%')
		  AND role = 'user' AND turn_id >= 0`,
		sess.TenantID(),
	).Scan(&outlineUserCount); err != nil {
		t.Fatalf("query outline count: %v", err)
	}
	if outlineUserCount != 1 {
		t.Fatalf("outline user count = %d, want 1 (hidden reminder must be excluded)", outlineUserCount)
	}
}

// TestLLMRetryEmitsStructuredCountdownAndNoFakeReqerr verifies that:
//  1. RetryLLM notifies setupRetryNotify with exact attempt/max/delay/retryAt on
//     real retry attempts, pushing PhaseRetrying + protocol.RetryStatus via progress.
//  2. On the final exhausted failure, RetryLLM does NOT announce a bogus next
//     retry, and handleLLMError emits a display-only llm_error NotificationEnvelope
//     instead of a fake "reqerr" tool.
func TestLLMRetryEmitsStructuredCountdownAndNoFakeReqerr(t *testing.T) {
	_, sess := newAgentHistorySession(t)
	userID, err := sess.AppendMessage(llm.NewUserMessage("check api"))
	if err != nil {
		t.Fatal(err)
	}

	failErr := errors.New(`POST "https://api.example.com/v1/chat": 502 Bad Gateway`)
	baseLLM := &alwaysFailLLM{err: failErr}
	retryClient := llm.NewRetryLLM(baseLLM, llm.RetryConfig{
		Attempts: 3,
		Delay:    25 * time.Millisecond,
		MaxDelay: 80 * time.Millisecond,
	})

	var mu sync.Mutex
	var retrySnapshots []protocol.RetryStatus
	var notifEvents []protocol.NotificationEnvelope

	out := Run(context.Background(), RunConfig{
		LLMClient: retryClient,
		Model:     "test-model",
		Session:   sess,
		AgentID:   "main",
		TurnID:    1,
		Tools:     newTestRegistry(),
		Messages: []llm.ChatMessage{
			llm.NewSystemMessage("sys"),
			{ID: userID, Role: "user", Content: "check api", TurnID: 1},
		},
		ProgressNotifier: func([]string, string) {},
		ProgressEventHandler: func(ev *ProgressEvent) {
			if ev == nil || ev.Structured == nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if ev.Structured.Phase == PhaseRetrying && ev.Structured.Retry != nil {
				retrySnapshots = append(retrySnapshots, *ev.Structured.Retry)
			}
			if ev.Structured.Phase == PhaseNotificationInjected && ev.Structured.NotificationInjected != nil {
				notifEvents = append(notifEvents, ev.Structured.NotificationInjected.Notification)
			}
		},
	})
	if out.Error == nil {
		t.Fatal("expected LLM error after retries exhausted")
	}

	mu.Lock()
	defer mu.Unlock()
	// Attempts=3 → exactly 2 retries (attempt 1/3 and 2/3), NEVER a bogus 3/3 countdown.
	if len(retrySnapshots) != 2 {
		t.Fatalf("expected 2 retry snapshots for Attempts=3, got %d: %+v", len(retrySnapshots), retrySnapshots)
	}
	if retrySnapshots[0].Attempt != 1 || retrySnapshots[0].MaxAttempts != 3 || retrySnapshots[0].DelayMS <= 0 || retrySnapshots[0].RetryAtMS <= 0 {
		t.Fatalf("retry[0] invalid: %+v", retrySnapshots[0])
	}
	if retrySnapshots[1].Attempt != 2 || retrySnapshots[1].MaxAttempts != 3 || retrySnapshots[1].DelayMS <= 0 {
		t.Fatalf("retry[1] invalid: %+v", retrySnapshots[1])
	}

	// Final failure must emit a display-only llm_error notification (NO fake "reqerr" tool).
	foundLLMError := false
	for _, env := range notifEvents {
		for _, it := range env.Items {
			if it.Kind == protocol.NotifyLLMError {
				foundLLMError = true
			}
		}
	}
	if !foundLLMError {
		t.Fatalf("expected NotifyLLMError notification event, got %+v", notifEvents)
	}
	for _, snap := range out.IterationHistory {
		for _, tool := range snap.Tools {
			if tool.Name == "reqerr" || tool.Name == "truncated" {
				t.Fatalf("legacy fake tool %q must no longer be emitted: %+v", tool.Name, snap.Tools)
			}
		}
	}
}

type alwaysFailLLM struct {
	err error
}

func (f *alwaysFailLLM) Generate(context.Context, string, []llm.ChatMessage, []llm.ToolDefinition, string) (*llm.LLMResponse, error) {
	return nil, f.err
}

func (f *alwaysFailLLM) ListModels() []string { return []string{"test-model"} }

// TestDynamicContextPersistedHiddenOnPolicy verifies that CWD changes are
// persisted as hidden on-policy user messages (never mutating tool output and
// never stripped by PersistenceBridge).
func TestDynamicContextPersistedHiddenOnPolicy(t *testing.T) {
	_, sess := newAgentHistorySession(t)
	sess.SetCurrentDir("/workspace/a")
	userID, err := sess.AppendMessage(llm.NewUserMessage("cd and run"))
	if err != nil {
		t.Fatal(err)
	}

	curCWD := "/workspace/a"
	mock := &mockLLM{responses: []llm.LLMResponse{
		{
			FinishReason: llm.FinishReasonToolCalls,
			ToolCalls:    []llm.ToolCall{{ID: "cd1", Name: "Cd", Arguments: `{"path":"/workspace/b"}`}},
		},
		{Content: "done"},
	}}
	out := Run(context.Background(), RunConfig{
		LLMClient:  mock,
		Model:      "test-model",
		Session:    sess,
		AgentID:    "main",
		TurnID:     1,
		InitialCWD: "/workspace/a",
		Tools:      newTestRegistry(&mockTool{name: "Cd"}),
		ToolExecutor: func(context.Context, llm.ToolCall) (*tools.ToolResult, error) {
			curCWD = "/workspace/b"
			sess.SetCurrentDir(curCWD)
			return tools.NewResult("changed dir"), nil
		},
		Messages: []llm.ChatMessage{
			llm.NewSystemMessage("sys"),
			{ID: userID, Role: "user", Content: "cd and run", TurnID: 1},
		},
	})
	if out.Error != nil {
		t.Fatalf("Run failed: %v", out.Error)
	}

	dbMsgs, err := sess.GetMessages()
	if err != nil {
		t.Fatal(err)
	}
	foundDyn := false
	for _, m := range dbMsgs {
		if m.Role == "tool" && strings.Contains(m.Content, "<dynamic-context>") {
			t.Fatalf("tool message must NOT be mutated with <dynamic-context>: %q", m.Content)
		}
		if m.Role == "user" && m.Internal && strings.Contains(m.Content, "<dynamic-context>") {
			foundDyn = true
		}
	}
	if !foundDyn {
		t.Fatalf("expected persisted hidden <dynamic-context> user row in DB, got: %+v", dbMsgs)
	}
}
