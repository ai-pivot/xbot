//go:build !windows

package tools

import (
	"context"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
)

func TestShellPersistentEnvAcrossCalls(t *testing.T) {
	sessionKey := "test-persist-env-" + t.Name()
	t.Cleanup(func() { ClearShellEnv(sessionKey) })

	tool := &ShellTool{}
	sb := &NoneSandbox{}
	dir := t.TempDir()
	tc := &ToolContext{
		Ctx:           context.Background(),
		Sandbox:       sb,
		SessionKey:    sessionKey,
		WorkingDir:    dir,
		WorkspaceRoot: dir,
		CurrentDir:    dir,
	}

	res1, err := tool.Execute(tc, `{"command":"export XBOT_PERSIST_VAR=hello_persist_42"}`)
	if err != nil || res1.IsError {
		t.Fatalf("first Shell call failed: err=%v res=%+v", err, res1)
	}

	res2, err := tool.Execute(tc, `{"command":"echo \"$XBOT_PERSIST_VAR|$PYTHONUNBUFFERED\""}`)
	if err != nil || res2.IsError {
		t.Fatalf("second Shell call failed: err=%v res=%+v", err, res2)
	}
	if !strings.Contains(res2.Summary, "hello_persist_42|1") {
		t.Fatalf("expected persisted env + PYTHONUNBUFFERED=1, got %q", res2.Summary)
	}
}

func TestShellOptionalPTYMode(t *testing.T) {
	tool := &ShellTool{}
	sb := &NoneSandbox{}
	dir := t.TempDir()
	tc := &ToolContext{
		Ctx:           context.Background(),
		Sandbox:       sb,
		WorkingDir:    dir,
		WorkspaceRoot: dir,
		CurrentDir:    dir,
	}

	res, err := tool.Execute(tc, `{"command":"if [ -t 1 ]; then echo IS_TTY_YES; else echo IS_TTY_NO; fi","pty":true}`)
	if err != nil || res.IsError {
		t.Fatalf("PTY Shell call failed: err=%v res=%+v", err, res)
	}
	if !strings.Contains(res.Summary, "IS_TTY_YES") {
		t.Fatalf("expected real PTY (isatty==true), got %q", res.Summary)
	}
}

func TestShellLiveOutputCallbackStreamsWhileRunning(t *testing.T) {
	tool := &ShellTool{}
	sb := &NoneSandbox{}
	dir := t.TempDir()

	var mu sync.Mutex
	var chunks []string
	ctx := WithToolOutputCallback(context.Background(), func(tail string) {
		mu.Lock()
		chunks = append(chunks, tail)
		mu.Unlock()
	})

	tc := &ToolContext{
		Ctx:           ctx,
		Sandbox:       sb,
		WorkingDir:    dir,
		WorkspaceRoot: dir,
		CurrentDir:    dir,
	}

	res, err := tool.Execute(tc, `{"command":"echo LINE_ONE; sleep 0.25; echo LINE_TWO"}`)
	if err != nil || res.IsError {
		t.Fatalf("streaming Shell call failed: err=%v res=%+v", err, res)
	}

	mu.Lock()
	got := append([]string(nil), chunks...)
	mu.Unlock()

	if len(got) < 2 {
		t.Fatalf("expected at least 2 live output snapshots while running, got %d: %v", len(got), got)
	}
	if !strings.Contains(got[0], "LINE_ONE") {
		t.Fatalf("first live snapshot should contain LINE_ONE, got %q", got[0])
	}
	if !strings.Contains(got[len(got)-1], "LINE_TWO") {
		t.Fatalf("last live snapshot should contain LINE_TWO, got %q", got[len(got)-1])
	}
}

func TestFormatShellOutputHeadTailAndSpillFile(t *testing.T) {
	headMarker := "FIRST_COMPILE_ERROR_AT_TOP\n"
	tailMarker := "\nFINAL_TEST_SUMMARY_AT_BOTTOM"
	middle := strings.Repeat("middle-log-line-0123456789\n", 3500) // ~94 KB
	raw := headMarker + middle + tailMarker

	out := formatShellOutput(raw)
	if !strings.Contains(out, "FIRST_COMPILE_ERROR_AT_TOP") {
		t.Fatalf("head marker lost in truncated output")
	}
	if !strings.Contains(out, "FINAL_TEST_SUMMARY_AT_BOTTOM") {
		t.Fatalf("tail marker lost in truncated output")
	}
	if !strings.Contains(out, "bytes omitted") {
		t.Fatalf("expected omission notice, got len=%d", len(out))
	}

	re := regexp.MustCompile(`saved to ([^\s]+)`)
	m := re.FindStringSubmatch(out)
	if len(m) < 2 {
		t.Fatalf("expected spill file path in output notice, got %q", out[len(out)/2-100:len(out)/2+200])
	}
	spillPath := m[1]
	t.Cleanup(func() { _ = os.Remove(spillPath) })

	diskBytes, err := os.ReadFile(spillPath)
	if err != nil {
		t.Fatalf("failed to read spill file %s: %v", spillPath, err)
	}
	if string(diskBytes) != raw {
		t.Fatalf("spill file content mismatch: got %d bytes, want %d bytes", len(diskBytes), len(raw))
	}
}
