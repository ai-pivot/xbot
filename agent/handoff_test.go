package agent

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"

	"xbot/llm"
	"xbot/protocol"
)

func validTestHandoff(note string) string {
	return `# Session Handoff

## Goal & Requests
- ` + note + `

## Constraints & Decisions
- Keep KV cache prefix intact.

## Progress & Status
- [done/verified] Completed initial analysis.

## Files & Codebase Context
- [read] agent/compress.go — compaction core.

## Next Actions
- Continue implementation.`
}

func TestValidateHandoffSummary_FailClosed(t *testing.T) {
	if err := validateHandoffSummary(validTestHandoff("fix bug"), llm.FinishReasonStop); err != nil {
		t.Fatalf("valid handoff rejected: %v", err)
	}
	if err := validateHandoffSummary(validTestHandoff("fix bug"), llm.FinishReasonLength); err == nil {
		t.Fatal("expected FinishReasonLength truncation to be rejected fail-closed")
	}
	if err := validateHandoffSummary("", llm.FinishReasonStop); err == nil {
		t.Fatal("expected empty output to be rejected")
	}
	if err := validateHandoffSummary("## Goal & Requests\n- x\n## Constraints & Decisions\n- x\n## Progress & Status\n- x\n## Files & Codebase Context\n- x\n## Next Actions\n- x", llm.FinishReasonStop); err == nil {
		t.Fatal("expected missing # Session Handoff title to be rejected")
	}
	if err := validateHandoffSummary("# Session Handoff\n\n## Goal & Requests\n- only one section", llm.FinishReasonStop); err == nil {
		t.Fatal("expected missing H2 sections to be rejected")
	}
	outOfOrder := `# Session Handoff

## Next Actions
- first
## Goal & Requests
- out of order
## Constraints & Decisions
- x
## Progress & Status
- x
## Files & Codebase Context
- x`
	if err := validateHandoffSummary(outOfOrder, llm.FinishReasonStop); err == nil {
		t.Fatal("expected out-of-order headings to be rejected")
	}
}

func TestRedactHandoffSecrets(t *testing.T) {
	raw := strings.Join([]string{
		"openai=sk-1234567890abcdef1234567890",
		"gh=ghp_1234567890abcdefghij1234567890",
		"aws=AKIAIOSFODNN7EXAMPLE",
		"hdr=Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
		`password="supersecretpass"`,
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----",
	}, "\n")
	got := redactHandoffSecrets(raw)
	for _, secret := range []string{
		"sk-1234567890abcdef1234567890",
		"ghp_1234567890abcdefghij1234567890",
		"AKIAIOSFODNN7EXAMPLE",
		"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
		"supersecretpass",
		"MIIEowIBAAKCAQEA",
	} {
		if strings.Contains(got, secret) {
			t.Errorf("secret %q leaked after redaction:\n%s", secret, got)
		}
	}
}

func TestCompactMessages_FailClosedRetryRecoversAndWritesVerifiedFile(t *testing.T) {
	handoffDir := t.TempDir()
	hostState := &CompactionHostState{
		SessionID:  "web:chat_v3",
		HandoffDir: handoffDir,
		CurrentDir: "/workspace/repo",
		Goal:       &protocol.GoalInfo{Objective: "Ship Compaction v3", Status: "active"},
		Todos: []TodoProgressItem{
			{Text: "Write handoff.go", Status: "done"},
			{Text: "Run full CI", Status: "doing"},
		},
		RunningBgTasks: []CompactionBgTask{
			{ID: "bg_42", Command: "go test ./...", Status: "running"},
		},
		RunningSubAgents: []CompactionSubAgent{
			{Role: "reviewer", Instance: "r1", Running: true},
		},
	}

	mock := &mockLLM{
		responses: []llm.LLMResponse{
			// Attempt 1: malformed (missing sections) -> must fail-closed & retry once
			{Content: "incomplete summary without headings", FinishReason: llm.FinishReasonStop},
			// Attempt 2: valid 5-section handoff with an embedded secret -> must succeed & redact
			{Content: validTestHandoff("ship v3 with token sk-abcdefghijklmnopqrstuvwxyz1234"), FinishReason: llm.FinishReasonStop},
		},
	}

	messages := []llm.ChatMessage{
		llm.NewSystemMessage("You are xbot."),
		llm.NewUserMessage("analyze logs"),
		{
			Role:      "assistant",
			ToolCalls: []llm.ToolCall{{ID: "t1", Name: "Read", Arguments: `{"path":"big.log"}`}},
		},
		llm.NewToolMessage("Read", "t1", `{"path":"big.log"}`, "📂 [offload:ol_cafebabe] Read(big.log) — 50KB build log"),
		llm.NewAssistantMessage("found root cause"),
		llm.NewUserMessage("continue"),
	}

	ctx := withCompactionHostState(context.Background(), hostState)
	res, err := compactMessages(ctx, messages, mock, "test-model", 200_000, 10_000, 0)
	if err != nil {
		t.Fatalf("compactMessages should recover on retry 2, got err: %v", err)
	}
	if res.LLMCalls != 2 {
		t.Fatalf("expected 2 LLM calls (1 failed + 1 retry), got %d", res.LLMCalls)
	}
	if res.HandoffPath == "" {
		t.Fatal("expected verified handoff file to be written")
	}

	// Verify file on disk exists, has 0600 permissions on POSIX, and matches embedded checkpoint.
	data, err := os.ReadFile(res.HandoffPath)
	if err != nil {
		t.Fatalf("read handoff file: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(res.HandoffPath)
		if err != nil {
			t.Fatalf("stat handoff file: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("handoff file perm = %o, want 0600", info.Mode().Perm())
		}
	}

	summaryMsg := res.LLMView[1].Content
	if !strings.HasPrefix(summaryMsg, "[Compacted context]\n\n# Session Handoff") {
		t.Fatalf("summary must preserve [Compacted context] prefix + # Session Handoff header, got: %q", truncateRunes(summaryMsg, 120))
	}
	if !strings.Contains(summaryMsg, string(data)) {
		t.Error("embedded checkpoint body must contain the exact verified handoff file text")
	}
	if strings.Contains(summaryMsg, "sk-abcdefghijklmnopqrstuvwxyz1234") {
		t.Error("secret was not redacted in checkpoint")
	}
	// Deterministic Host-Verified Appendix checks (zero hallucination even though LLM omitted them)
	for _, want := range []string{
		"## Live Runtime State (Host-Verified)",
		"Ship Compaction v3",
		"Run full CI",
		"bg_42",
		"reviewer/r1",
		"📂 [offload:ol_cafebabe]",
	} {
		if !strings.Contains(summaryMsg, want) {
			t.Errorf("checkpoint missing deterministic host-verified item %q:\n%s", want, summaryMsg)
		}
	}
	// Offload handle in appendix must survive extractOffloadIDs cleanup!
	ids := extractOffloadIDs(res.LLMView)
	if !ids["ol_cafebabe"] {
		t.Error("expected deterministic offload handle ol_cafebabe to be extracted for cleanup protection")
	}
	// Continuation message must carry verify-before-trust framing and zero Mask mentions.
	contMsg := res.LLMView[2].Content
	if !strings.Contains(contMsg, "Verify before trusting remembered details") {
		t.Errorf("continuation missing verify-before-trust instruction: %q", contMsg)
	}
	if strings.Contains(contMsg, "recall_masked") || strings.Contains(contMsg, "mk_") {
		t.Errorf("continuation must not mention retired Mask tool: %q", contMsg)
	}
}

func TestCompactMessages_FailClosedRejectsAfterBothAttemptsTruncated(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{Content: validTestHandoff("cut off 1"), FinishReason: llm.FinishReasonLength},
			{Content: validTestHandoff("cut off 2"), FinishReason: llm.FinishReasonLength},
		},
	}
	messages := []llm.ChatMessage{
		llm.NewSystemMessage("sys"),
		llm.NewUserMessage("task 1"),
		llm.NewAssistantMessage("ans 1"),
		llm.NewUserMessage("task 2"),
	}
	if _, err := compactMessages(context.Background(), messages, mock, "test-model", 200_000, 10_000, 0); err == nil {
		t.Fatal("expected fail-closed error when both attempts truncate with finish_reason=length")
	}
}

func TestSelectCompactionTail_ExpandsShortFollowUpAndPreservesToolPairs(t *testing.T) {
	messages := []llm.ChatMessage{
		llm.NewSystemMessage("sys"),
	}
	// Build 20 old turns (~20k tokens total)
	for i := 0; i < 20; i++ {
		messages = append(messages,
			llm.NewUserMessage(strings.Repeat("old context ", 80)),
			llm.ChatMessage{
				Role:      "assistant",
				ToolCalls: []llm.ToolCall{{ID: "old_" + string(rune('a'+i)), Name: "Shell", Arguments: `{"command":"echo old"}`}},
			},
			llm.NewToolMessage("Shell", "old_"+string(rune('a'+i)), `{"command":"echo old"}`, strings.Repeat("tool output ", 80)),
			llm.NewAssistantMessage(strings.Repeat("old reply ", 80)),
		)
	}
	// User just typed a 2-char follow-up: "继续"
	messages = append(messages, llm.NewUserMessage("继续"))

	tailStart, _, origStart := selectCompactionTail(messages, 200_000, 32_768)
	if tailStart >= origStart {
		t.Fatalf("short follow-up tail should expand backwards to retain recent working context (tailStart=%d origStart=%d)", tailStart, origStart)
	}
	if tailStart <= 1 {
		t.Fatalf("tail expansion must leave older history to compress (tailStart=%d)", tailStart)
	}
	if messages[tailStart].Role == "tool" {
		t.Fatalf("tail boundary must never start on an orphaned tool message (index %d)", tailStart)
	}
}

func TestHandoffPromptHasZeroMaskReferences(t *testing.T) {
	v := buildHandoffVerbatimInstruction(12000, "- Working directory: `/repo`")
	f := buildHandoffFlattenPrompt(12000, "- Working directory: `/repo`", "[USER] hi")
	c := buildHandoffContinuationMessage(10, "/tmp/h.md")
	for name, text := range map[string]string{"verbatim": v, "flatten": f, "continuation": c} {
		for _, forbidden := range []string{"recall_masked", "masked:mk_", "mk_xxx", "mk_..."} {
			if strings.Contains(text, forbidden) {
				t.Errorf("%s prompt still mentions retired mask token %q", name, forbidden)
			}
		}
	}
}
