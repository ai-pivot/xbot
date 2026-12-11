package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func extractSessionID(t *testing.T, summary string) string {
	t.Helper()
	re := regexp.MustCompile(`session_id:\s*(\S+)`)
	m := re.FindStringSubmatch(summary)
	if len(m) < 2 {
		t.Fatalf("failed to extract session_id from:\n%s", summary)
	}
	return m[1]
}

func mustExecTerminal(t *testing.T, tool *TerminalTool, ctx *ToolContext, payload map[string]any) *ToolResult {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	res, err := tool.Execute(ctx, string(raw))
	if err != nil {
		t.Fatalf("Terminal.Execute(%s) returned error: %v", string(raw), err)
	}
	return res
}

func TestTerminal_RegisteredInDefaultRegistry(t *testing.T) {
	r := DefaultRegistry("flat")
	tool, ok := r.Get("Terminal")
	if !ok {
		t.Fatal("expected Terminal to be registered in DefaultRegistry")
	}
	if tool.Name() != "Terminal" {
		t.Fatalf("got tool name %q, want Terminal", tool.Name())
	}
}

func TestTerminalRingBuffer_IncrementalWrapAndOverflow(t *testing.T) {
	rb := newTerminalRingBuffer(10)

	rb.Write([]byte("hello"))
	got, dropped := rb.ReadDelta()
	if string(got) != "hello" || dropped != 0 {
		t.Fatalf("read1 = (%q, %d), want (\"hello\", 0)", string(got), dropped)
	}

	// Second read with no new writes returns empty.
	got, dropped = rb.ReadDelta()
	if len(got) != 0 || dropped != 0 {
		t.Fatalf("read2 = (%q, %d), want empty", string(got), dropped)
	}

	// Wrap around without overflowing unread data (write 8 bytes into cap 10).
	rb.Write([]byte("12345678"))
	got, dropped = rb.ReadDelta()
	if string(got) != "12345678" || dropped != 0 {
		t.Fatalf("read3 = (%q, %d), want (\"12345678\", 0)", string(got), dropped)
	}

	// Overflow unread bytes (write 14 bytes into cap 10 -> 4 dropped, last 10 retained).
	rb.Write([]byte("abcdefghijklmn"))
	got, dropped = rb.ReadDelta()
	if string(got) != "efghijklmn" || dropped != 4 {
		t.Fatalf("read4 = (%q, %d), want (\"efghijklmn\", 4)", string(got), dropped)
	}

	// Concurrent writes and reads under -race.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			rb.Write([]byte("xyz"))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			_, _ = rb.ReadDelta()
		}
	}()
	wg.Wait()
}

func TestCleanTerminalOutput_ANSIProgressAndUTF8(t *testing.T) {
	raw := "\x1b[?2004h\x1b]0;title\x07\x1b[32mhello\x1b[0m\r\n" +
		"progress 10%\rprogress 50%\rprogress 100%\r\n" +
		"chunk_end\r\n" +
		"nul\x00byte\x07\n" +
		"中文\xe4\xb8" // torn UTF-8 tail

	got := cleanTerminalOutput(raw)
	if !utf8.ValidString(got) {
		t.Fatalf("cleanTerminalOutput produced invalid UTF-8: %q", got)
	}
	if strings.Contains(got, "\x1b") {
		t.Fatalf("ANSI escape leaked into output: %q", got)
	}
	if strings.ContainsRune(got, 0) || strings.ContainsRune(got, '\x07') {
		t.Fatalf("NUL or BEL leaked into output: %q", got)
	}
	for _, want := range []string{"hello", "progress 100%", "chunk_end", "nulbyte", "中文"} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%q", want, got)
		}
	}
	if strings.Contains(got, "progress 10%") || strings.Contains(got, "progress 50%") {
		t.Errorf("progress bar overwrite was not collapsed:\n%q", got)
	}

	// Trailing CR at end of chunk must not erase line content.
	if gotCR := cleanTerminalOutput("keepme\r"); gotCR != "keepme" {
		t.Errorf("cleanTerminalOutput(\"keepme\\r\") = %q, want \"keepme\"", gotCR)
	}
}

func TestDecodeTerminalInput_ControlKeysAndRawText(t *testing.T) {
	tests := []struct {
		in   string
		want []byte
	}{
		{"<ctrl+c>", []byte{0x03}},
		{"<CTRL+D>", []byte{0x04}},
		{"<ctrl+z>", []byte{0x1a}},
		{"echo hi<enter>", []byte("echo hi\r")},
		{"<esc>:wq<enter>", []byte("\x1b:wq\r")},
		{"a\tb<tab>", []byte("a\tb\t")},
		{"export FOO=bar\n", []byte("export FOO=bar\n")},
		{"if a < b && c > d\n", []byte("if a < b && c > d\n")},
		{"<unknown>text", []byte("<unknown>text")},
	}
	for _, tc := range tests {
		got := decodeTerminalInput(tc.in)
		if string(got) != string(tc.want) {
			t.Errorf("decodeTerminalInput(%q) = %x, want %x", tc.in, got, tc.want)
		}
	}
}

type mockNonNoneSandbox struct {
	Sandbox
	name string
}

func (m *mockNonNoneSandbox) Name() string { return m.name }

func TestTerminal_NonNoneSandboxReturnsClearHint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY not supported on Windows")
	}
	mgr := NewTerminalManager()
	defer mgr.CloseAll()
	tool := &TerminalTool{Manager: mgr}

	ctx := &ToolContext{
		Ctx:     context.Background(),
		Sandbox: &mockNonNoneSandbox{name: "docker"},
	}
	res := mustExecTerminal(t, tool, ctx, map[string]any{
		"action":  "start",
		"command": "sh",
	})
	if !res.IsError {
		t.Fatalf("expected IsError=true in docker sandbox, got: %+v", res)
	}
	if !strings.Contains(res.Summary, "docker") || !strings.Contains(res.Summary, "Shell") {
		t.Fatalf("expected clear sandbox hint mentioning docker and Shell, got: %s", res.Summary)
	}
}

func TestTerminal_ScopedModeCwdGuard(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY not supported on Windows")
	}
	ws := t.TempDir()
	outside := t.TempDir()
	sub := filepath.Join(ws, "sub")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}

	mgr := NewTerminalManager()
	defer mgr.CloseAll()
	tool := &TerminalTool{Manager: mgr}

	// Scoped context (WorkspaceRoot set, Sandbox == nil).
	ctx := &ToolContext{
		Ctx:           context.Background(),
		WorkspaceRoot: ws,
		WorkingDir:    ws,
	}

	// Escaping workspace must fail.
	raw, _ := json.Marshal(map[string]any{
		"action":  "start",
		"command": "pwd",
		"cwd":     outside,
	})
	if _, err := tool.Execute(ctx, string(raw)); err == nil {
		t.Fatalf("expected error when cwd (%s) escapes workspace (%s)", outside, ws)
	}

	// Subdir inside workspace succeeds and runs in sub.
	res := mustExecTerminal(t, tool, ctx, map[string]any{
		"action":   "start",
		"command":  "pwd",
		"cwd":      "sub",
		"yield_ms": 500,
	})
	if res.IsError {
		t.Fatalf("unexpected error result: %s", res.Summary)
	}
	if !strings.Contains(res.Summary, filepath.Base(sub)) {
		t.Fatalf("expected pwd output to contain %q, got:\n%s", filepath.Base(sub), res.Summary)
	}
}

func TestTerminal_InteractiveSessionStateCtrlCListAndClose(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY not supported on Windows")
	}

	mgr := NewTerminalManager()
	defer mgr.CloseAll()
	tool := &TerminalTool{Manager: mgr}
	ctx := &ToolContext{
		Ctx:        context.Background(),
		WorkingDir: t.TempDir(),
	}

	// 1. Start persistent sh session.
	startRes := mustExecTerminal(t, tool, ctx, map[string]any{
		"action":   "start",
		"command":  "PS1='TESTSH> ' /bin/sh",
		"cols":     100,
		"rows":     30,
		"yield_ms": 300,
	})
	if startRes.IsError {
		t.Fatalf("start failed: %s", startRes.Summary)
	}
	if !strings.Contains(startRes.Summary, "alive: true") {
		t.Fatalf("expected alive: true after start, got:\n%s", startRes.Summary)
	}
	sid := extractSessionID(t, startRes.Summary)

	// 2. Write export command and verify state persists across separate writes.
	w1 := mustExecTerminal(t, tool, ctx, map[string]any{
		"action":     "write",
		"session_id": sid,
		"input":      "export FOO=bar_persist_42\n",
		"yield_ms":   250,
	})
	if w1.IsError || !strings.Contains(w1.Summary, "alive: true") {
		t.Fatalf("write1 unexpected result:\n%s", w1.Summary)
	}

	w2 := mustExecTerminal(t, tool, ctx, map[string]any{
		"action":     "write",
		"session_id": sid,
		"input":      "echo VALUE=$FOO<enter>",
		"yield_ms":   300,
	})
	if w2.IsError {
		t.Fatalf("write2 failed:\n%s", w2.Summary)
	}
	if !strings.Contains(w2.Summary, "VALUE=bar_persist_42") {
		t.Fatalf("expected persisted env var VALUE=bar_persist_42, got:\n%s", w2.Summary)
	}

	// 3. Subsequent read without new activity returns no repeated output.
	r1 := mustExecTerminal(t, tool, ctx, map[string]any{
		"action":     "read",
		"session_id": sid,
		"yield_ms":   100,
	})
	if strings.Contains(r1.Summary, "VALUE=bar_persist_42") {
		t.Fatalf("read repeated already-consumed output:\n%s", r1.Summary)
	}

	// 4. Start a blocking command and interrupt it with <ctrl+c>.
	_ = mustExecTerminal(t, tool, ctx, map[string]any{
		"action":     "write",
		"session_id": sid,
		"input":      "sleep 60\n",
		"yield_ms":   150,
	})
	ctrlC := mustExecTerminal(t, tool, ctx, map[string]any{
		"action":     "write",
		"session_id": sid,
		"input":      "<ctrl+c>",
		"yield_ms":   250,
	})
	if ctrlC.IsError || !strings.Contains(ctrlC.Summary, "alive: true") {
		t.Fatalf("shell should remain alive after <ctrl+c>, got:\n%s", ctrlC.Summary)
	}

	afterInt := mustExecTerminal(t, tool, ctx, map[string]any{
		"action":     "write",
		"session_id": sid,
		"input":      "echo RECOVERED_OK\n",
		"yield_ms":   300,
	})
	if !strings.Contains(afterInt.Summary, "RECOVERED_OK") {
		t.Fatalf("shell did not recover after <ctrl+c>, got:\n%s", afterInt.Summary)
	}

	// 5. List sessions includes sid and metadata.
	listRes := mustExecTerminal(t, tool, ctx, map[string]any{
		"action": "list",
	})
	if !strings.Contains(listRes.Summary, sid) || !strings.Contains(listRes.Summary, "true") {
		t.Fatalf("list output missing session %s:\n%s", sid, listRes.Summary)
	}

	// 6. Close session cleans up process and removes from manager.
	closeRes := mustExecTerminal(t, tool, ctx, map[string]any{
		"action":     "close",
		"session_id": sid,
	})
	if closeRes.IsError || !strings.Contains(closeRes.Summary, "Closed terminal session "+sid) {
		t.Fatalf("unexpected close result:\n%s", closeRes.Summary)
	}

	// Reading closed session reports not found.
	afterClose := mustExecTerminal(t, tool, ctx, map[string]any{
		"action":     "read",
		"session_id": sid,
		"yield_ms":   50,
	})
	if !afterClose.IsError || !strings.Contains(afterClose.Summary, "not found") {
		t.Fatalf("expected not found after close, got:\n%s", afterClose.Summary)
	}
}

func TestTerminal_MaxSessionsAndIdleReap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY not supported on Windows")
	}

	mgr := NewTerminalManager()
	mgr.maxActive = 2
	mgr.idleTimeout = 120 * time.Millisecond
	mgr.sweepPeriod = 50 * time.Millisecond
	defer mgr.CloseAll()

	tool := &TerminalTool{Manager: mgr}
	ctx := &ToolContext{Ctx: context.Background(), WorkingDir: t.TempDir()}

	s1 := mustExecTerminal(t, tool, ctx, map[string]any{"action": "start", "command": "cat", "yield_ms": 50})
	s2 := mustExecTerminal(t, tool, ctx, map[string]any{"action": "start", "command": "cat", "yield_ms": 50})
	if s1.IsError || s2.IsError {
		t.Fatalf("expected first two sessions to start: s1=%v s2=%v", s1.Summary, s2.Summary)
	}

	// 3rd session exceeds maxActive=2.
	s3 := mustExecTerminal(t, tool, ctx, map[string]any{"action": "start", "command": "cat", "yield_ms": 50})
	if !s3.IsError || !strings.Contains(s3.Summary, "maximum active terminal sessions") {
		t.Fatalf("expected max active sessions error, got:\n%s", s3.Summary)
	}

	// Wait for idle timeout and trigger sweep; sessions should be reaped cleanly.
	time.Sleep(180 * time.Millisecond)
	mgr.SweepIdle()

	listRes := mustExecTerminal(t, tool, ctx, map[string]any{"action": "list"})
	if !strings.Contains(listRes.Summary, "No active or recent terminal sessions") {
		t.Fatalf("expected all idle sessions reaped, got:\n%s", listRes.Summary)
	}
}

func TestTerminal_ConcurrentReadWriteRace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PTY not supported on Windows")
	}

	mgr := NewTerminalManager()
	defer mgr.CloseAll()
	tool := &TerminalTool{Manager: mgr}
	ctx := &ToolContext{Ctx: context.Background(), WorkingDir: t.TempDir()}

	startRes := mustExecTerminal(t, tool, ctx, map[string]any{
		"action":   "start",
		"command":  "cat",
		"yield_ms": 100,
	})
	sid := extractSessionID(t, startRes.Summary)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				_, _ = tool.Execute(ctx, fmt.Sprintf(`{"action":"write","session_id":%q,"input":"msg-%d-%d\n","yield_ms":50}`, sid, idx, j))
				_, _ = tool.Execute(ctx, fmt.Sprintf(`{"action":"read","session_id":%q,"yield_ms":50}`, sid))
				_, _ = tool.Execute(ctx, `{"action":"list"}`)
			}
		}()
	}
	wg.Wait()

	closeRes := mustExecTerminal(t, tool, ctx, map[string]any{
		"action":     "close",
		"session_id": sid,
	})
	if closeRes.IsError {
		t.Fatalf("close failed: %s", closeRes.Summary)
	}
}
