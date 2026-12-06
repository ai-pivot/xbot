package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"xbot/bus"
	"xbot/tools"
)

func requireGitForDiffTest(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}
}

func newTestAgentWithCheckpoints(t *testing.T, channelName, chatID string) (*Agent, *tools.CheckpointStore, string) {
	t.Helper()
	storeDir := t.TempDir()
	workDir := t.TempDir()

	store, err := tools.NewCheckpointStore(storeDir)
	if err != nil {
		t.Fatalf("NewCheckpointStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ag := &Agent{commands: NewCommandRegistry()}
	registerBuiltinCommands(ag.commands)
	ag.checkpointStores.Store(qualifyChatID(channelName, chatID), store)
	return ag, store, workDir
}

func execDiffCommand(t *testing.T, ag *Agent, channelName, chatID, content string) string {
	t.Helper()
	cmd := ag.commands.Match(content)
	if cmd == nil {
		t.Fatalf("CommandRegistry.Match(%q) = nil", content)
	}
	if cmd.Name() != "/diff" {
		t.Fatalf("CommandRegistry.Match(%q) = %q, want /diff", content, cmd.Name())
	}
	out, err := cmd.Execute(context.Background(), ag, bus.InboundMessage{
		Channel: channelName,
		ChatID:  chatID,
		Content: content,
	})
	if err != nil {
		t.Fatalf("Execute(%q) returned error: %v", content, err)
	}
	if out == nil {
		t.Fatalf("Execute(%q) returned nil OutboundMsg", content)
	}
	return out.Content
}

func TestDiffCommand_NoCheckpointStoreAndEmptyTurns(t *testing.T) {
	ag := &Agent{commands: NewCommandRegistry()}
	registerBuiltinCommands(ag.commands)

	// No CheckpointStore registered for this session.
	got := execDiffCommand(t, ag, "cli", "chat-empty", "/diff")
	if !strings.Contains(got, "暂无") && !strings.Contains(got, "Checkpoint") {
		t.Fatalf("expected graceful no-checkpoint hint, got:\n%s", got)
	}

	// Store exists, but zero turns captured yet.
	store, err := tools.NewCheckpointStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	ag.checkpointStores.Store(qualifyChatID("cli", "chat-zero"), store)

	gotZero := execDiffCommand(t, ag, "cli", "chat-zero", "/diff")
	if !strings.Contains(gotZero, "尚未记录") {
		t.Fatalf("expected graceful empty-turns hint for /diff, got:\n%s", gotZero)
	}
	gotList := execDiffCommand(t, ag, "cli", "chat-zero", "/diff list")
	if !strings.Contains(gotList, "尚未记录") {
		t.Fatalf("expected graceful empty-turns hint for /diff list, got:\n%s", gotList)
	}
}

func TestDiffCommand_LatestTurnSpecificTurnRangeAndList(t *testing.T) {
	requireGitForDiffTest(t)

	ag, store, workDir := newTestAgentWithCheckpoints(t, "cli", "chat-1")
	target := filepath.Join(workDir, "app.go")

	// Turn 1 snapshot: v1
	if err := os.WriteFile(target, []byte("package main\n\nconst Version = 1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := store.CaptureTurn(1, workDir); err != nil {
		t.Fatalf("CaptureTurn(1): %v", err)
	}

	// No edits yet -> /diff should report no changes cleanly.
	noChange := execDiffCommand(t, ag, "cli", "chat-1", "/diff")
	if !strings.Contains(noChange, "无变更") {
		t.Fatalf("expected no-change message, got:\n%s", noChange)
	}

	// Turn 1 edits -> v2, then CaptureTurn(2)
	if err := os.WriteFile(target, []byte("package main\n\nconst Version = 2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := store.CaptureTurn(2, workDir); err != nil {
		t.Fatalf("CaptureTurn(2): %v", err)
	}

	// Turn 2 edits -> v3 (current workspace)
	if err := os.WriteFile(target, []byte("package main\n\nconst Version = 3\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// 1. /diff (no args): latest turn (2) -> current workspace (v3).
	diffLatest := execDiffCommand(t, ag, "cli", "chat-1", "/diff")
	for _, want := range []string{"```diff", "app.go", "-const Version = 2", "+const Version = 3"} {
		if !strings.Contains(diffLatest, want) {
			t.Errorf("/diff output missing %q:\n%s", want, diffLatest)
		}
	}

	// 2. /diff 1: Turn 1 -> current workspace (v1 -> v3).
	diffFrom1 := execDiffCommand(t, ag, "cli", "chat-1", "/diff 1")
	for _, want := range []string{"```diff", "-const Version = 1", "+const Version = 3"} {
		if !strings.Contains(diffFrom1, want) {
			t.Errorf("/diff 1 output missing %q:\n%s", want, diffFrom1)
		}
	}

	// 3. /diff 1 2: Turn 1 -> Turn 2 (v1 -> v2).
	diffRange := execDiffCommand(t, ag, "cli", "chat-1", "/diff 1 2")
	for _, want := range []string{"```diff", "-const Version = 1", "+const Version = 2"} {
		if !strings.Contains(diffRange, want) {
			t.Errorf("/diff 1 2 output missing %q:\n%s", want, diffRange)
		}
	}
	if strings.Contains(diffRange, "+const Version = 3") {
		t.Errorf("/diff 1 2 leaked current workspace v3:\n%s", diffRange)
	}

	// 4. /diff list: lists all captured turns (1 and 2).
	listOut := execDiffCommand(t, ag, "cli", "chat-1", "/diff list")
	for _, want := range []string{"Turn 1", "Turn 2", "最新"} {
		if !strings.Contains(listOut, want) {
			t.Errorf("/diff list missing %q:\n%s", want, listOut)
		}
	}

	// 5. Missing turn reports helpful error with available turns.
	missingOut := execDiffCommand(t, ag, "cli", "chat-1", "/diff 99")
	if !strings.Contains(missingOut, "失败") || !strings.Contains(missingOut, "1, 2") {
		t.Errorf("expected helpful missing-turn message, got:\n%s", missingOut)
	}

	// 6. Invalid arguments return usage instructions.
	invalidOut := execDiffCommand(t, ag, "cli", "chat-1", "/diff abc")
	if !strings.Contains(invalidOut, "用法") || !strings.Contains(invalidOut, "/diff list") {
		t.Errorf("expected usage hint for invalid args, got:\n%s", invalidOut)
	}
}

func TestDiffCommand_TruncatesLargeDiffUTF8Safely(t *testing.T) {
	requireGitForDiffTest(t)

	ag, store, workDir := newTestAgentWithCheckpoints(t, "cli", "chat-big")
	target := filepath.Join(workDir, "big.txt")

	if err := os.WriteFile(target, []byte("初始内容\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := store.CaptureTurn(1, workDir); err != nil {
		t.Fatalf("CaptureTurn(1): %v", err)
	}

	// Write > maxDiffOutputBytes of CJK lines to verify UTF-8 safe truncation.
	var sb strings.Builder
	for i := 0; i < 600; i++ {
		sb.WriteString("这是一行用于测试超长工作区差异截断安全性的中文内容行。\n")
	}
	if err := os.WriteFile(target, []byte(sb.String()), 0644); err != nil {
		t.Fatal(err)
	}

	got := execDiffCommand(t, ag, "cli", "chat-big", "/diff")
	if !utf8.ValidString(got) {
		t.Fatalf("/diff truncated output is not valid UTF-8")
	}
	if !strings.Contains(got, "```diff") {
		t.Errorf("expected markdown diff block:\n%s", got)
	}
	if !strings.Contains(got, "截断") {
		t.Errorf("expected truncation notice for large diff, len=%d", len(got))
	}
}
