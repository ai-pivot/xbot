package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"xbot/bus"
	"xbot/llm"
	"xbot/session"
	"xbot/storage/common"
	"xbot/storage/sqlite"
)

type captureResumeLLM struct {
	mu       sync.Mutex
	calls    int
	lastMsgs []llm.ChatMessage
	reply    string
	doneCh   chan struct{}
}

func (m *captureResumeLLM) Generate(_ context.Context, _ string, messages []llm.ChatMessage, _ []llm.ToolDefinition, _ string) (*llm.LLMResponse, error) {
	m.mu.Lock()
	m.calls++
	m.lastMsgs = append([]llm.ChatMessage(nil), messages...)
	reply := m.reply
	ch := m.doneCh
	m.mu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
	return &llm.LLMResponse{Content: reply, FinishReason: llm.FinishReasonStop}, nil
}

func (m *captureResumeLLM) ListModels() []string { return []string{"test-model"} }

func TestHandleCancelledRun_GracefulShutdownPreservesResumability(t *testing.T) {
	dir := t.TempDir()
	mt, err := session.NewMultiTenant(filepath.Join(dir, "main.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mt.Close() })

	a := &Agent{multiSession: mt}
	ts, err := mt.GetOrCreateSession("web", "chat-restart-1")
	if err != nil {
		t.Fatal(err)
	}

	u := llm.NewUserMessage("please finish the migration")
	u.TurnID = 42
	if _, err := ts.AppendMessage(u); err != nil {
		t.Fatal(err)
	}

	// Mark graceful shutdown before cancelling the running turn.
	a.BeginShutdown()
	if !a.IsShuttingDown() {
		t.Fatal("expected IsShuttingDown() == true after BeginShutdown()")
	}

	out := &RunOutput{
		IterationHistory: []IterationSnapshot{{Iteration: 1}},
	}
	msg := bus.InboundMessage{
		Channel:  "web",
		ChatID:   "chat-restart-1",
		SenderID: "u1",
		Metadata: map[string]string{"turn_id": "42"},
	}
	if _, err := a.handleCancelledRun(context.Background(), msg, out, ts); err != nil {
		t.Fatalf("handleCancelledRun: %v", err)
	}

	// Key invariant: after graceful shutdown cancel, HasAssistantReplyAfterLastUser
	// MUST return false so resumePendingTurns does NOT skip resume!
	hasReply, err := ts.HasAssistantReplyAfterLastUser()
	if err != nil {
		t.Fatalf("HasAssistantReplyAfterLastUser: %v", err)
	}
	if hasReply {
		t.Fatal("expected HasAssistantReplyAfterLastUser() == false after graceful shutdown cancel")
	}

	// LLM Replay() must NOT end with a trailing assistant "[interrupted]" row
	// or a misleading "user_cancelled" tool result.
	replayed, err := ts.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(replayed) == 0 {
		t.Fatal("expected user message in replayed history")
	}
	last := replayed[len(replayed)-1]
	if last.Role != "user" {
		t.Fatalf("expected replayed LLM history to end on user message, got role=%q content=%q", last.Role, last.Content)
	}
}

func TestTrimTrailingInterruptedAssistants(t *testing.T) {
	msgs := []llm.ChatMessage{
		llm.NewUserMessage("task"),
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "c1", Name: "Shell", Arguments: "{}"}}},
		{Role: "tool", ToolCallID: "c1", ToolName: "Shell", Content: "ok"},
		llm.NewAssistantMessage("[interrupted]"),
		llm.NewAssistantMessage("[interrupted] partial"),
	}
	got := trimTrailingInterruptedAssistants(msgs)
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3 (stripped trailing interrupted placeholders)", len(got))
	}
	if got[len(got)-1].Role != "tool" {
		t.Fatalf("last role = %q, want tool", got[len(got)-1].Role)
	}
}

func TestResumeInteractiveSession_RestoresAndContinuesSameTurn(t *testing.T) {
	dir := t.TempDir()
	agentsDir := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	roleWithPrompt(t, agentsDir, "reviewer", "You are a code reviewer.")

	mt, err := session.NewMultiTenant(filepath.Join(dir, "main.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mt.Close() })

	mockLLM := &captureResumeLLM{
		reply:  "resumed review completed",
		doneCh: make(chan struct{}),
	}
	cfg := Config{WorkDir: dir, XbotHome: dir, AgentsDir: agentsDir, MemoryProvider: "none"}
	skills, agents, chatHistory, registry, cardBuilder := initStores(cfg)
	a := &Agent{
		multiSession: mt,
		tools:        registry,
		skills:       skills,
		agents:       agents,
		chatHistory:  chatHistory,
		cardBuilder:  cardBuilder,
		workDir:      dir,
		agentsDir:    agentsDir,
		xbotHome:     dir,
	}

	const (
		parentChannel = "web"
		parentChatID  = "web-4"
		roleName      = "reviewer"
		instance      = "pr-1"
		senderID      = "user-1"
	)
	fullKey := interactiveKey(parentChannel, parentChatID, roleName, instance)

	// Persist interrupted subagent state in DB (simulating state left by graceful shutdown
	// before restart; a.interactiveSubAgents is completely EMPTY in the fresh process).
	subSess, err := mt.GetOrCreateSession("agent", fullKey)
	if err != nil {
		t.Fatal(err)
	}
	u := llm.NewUserMessage("review the PR diff")
	u.TurnID = 7
	if _, err := subSess.AppendMessage(u); err != nil {
		t.Fatal(err)
	}
	// Simulate an interrupted marker left behind before restart.
	if _, err := subSess.AppendMessage(llm.NewAssistantMessage("[interrupted]")); err != nil {
		t.Fatal(err)
	}

	svc := sqlite.NewInteractiveAgentService(mt.DB().Conn())
	if err := svc.Upsert(common.InteractiveAgentRecord{
		AgentKey:      fullKey,
		ParentChannel: parentChannel,
		ParentChatID:  parentChatID,
		RoleName:      roleName,
		Instance:      instance,
		Background:    true,
		Status:        common.InteractiveAgentInterrupted,
		TurnID:        7,
		OriginUserID:  senderID,
		WorkspaceRoot: dir,
	}); err != nil {
		t.Fatalf("Upsert interactive agent: %v", err)
	}

	// Inject UserContext with our mock LLM so restoreOneAgent builds a live RunConfig.
	uc := &UserContext{
		SenderID:  senderID,
		LLMClient: mockLLM,
		Model:     "test-model",
	}
	ctx := WithUserContext(context.Background(), uc)

	// Verify RunningInteractiveSessions sees nothing before resume (fresh process).
	if got := a.RunningInteractiveSessions(); len(got) != 0 {
		t.Fatalf("expected 0 running interactive sessions before resume, got %d", len(got))
	}

	if err := a.ResumeInteractiveSession(ctx, fullKey, senderID); err != nil {
		t.Fatalf("ResumeInteractiveSession: %v", err)
	}

	// Wait for the async resumed Run to invoke mockLLM.
	select {
	case <-mockLLM.doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for resumed interactive sub-agent to call LLM")
	}

	// Wait for async goroutine to finish persisting the reply & marking idle.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		hasReply, herr := subSess.HasAssistantReplyAfterLastUser()
		if herr == nil && hasReply {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	hasReply, err := subSess.HasAssistantReplyAfterLastUser()
	if err != nil {
		t.Fatalf("HasAssistantReplyAfterLastUser after resume: %v", err)
	}
	if !hasReply {
		t.Fatal("expected resumed interactive sub-agent to persist final assistant reply")
	}

	// Verify LLM input had NO duplicate empty user message and NO trailing "[interrupted]".
	mockLLM.mu.Lock()
	sent := append([]llm.ChatMessage(nil), mockLLM.lastMsgs...)
	mockLLM.mu.Unlock()
	if len(sent) < 2 {
		t.Fatalf("expected at least [system, user], got %d msgs: %+v", len(sent), sent)
	}
	if sent[0].Role != "system" {
		t.Fatalf("expected first message to be system, got %q", sent[0].Role)
	}
	lastSent := sent[len(sent)-1]
	if lastSent.Role != "user" || !strings.Contains(lastSent.Content, "review the PR diff") {
		t.Fatalf("expected last message to be original user task (no empty user / no [interrupted]), got role=%q content=%q", lastSent.Role, lastSent.Content)
	}

	// Verify the resumed Run reused TurnID=7 rather than allocating TurnID=8.
	val, ok := a.interactiveSubAgents.Load(fullKey)
	if !ok {
		t.Fatal("expected restored interactive session in map")
	}
	ia := val.(*interactiveAgent)
	ia.mu.Lock()
	gotTurnID := ia.cfg.TurnID
	ia.mu.Unlock()
	if gotTurnID != 7 {
		t.Fatalf("expected resumed interactive session to reuse TurnID=7, got %d", gotTurnID)
	}
}
