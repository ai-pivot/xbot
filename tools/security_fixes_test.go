package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestResolveWritePath_SymlinkAndDanglingRejection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink tests require Unix")
	}
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Symlink directory pointing outside workspace, writing nonexistent leaf & multi-level subdir
	linkDir := filepath.Join(ws, "escape_dir")
	if err := os.Symlink(outside, linkDir); err != nil {
		t.Fatal(err)
	}

	ctx := &ToolContext{WorkspaceRoot: ws}
	if _, err := ResolveWritePath(ctx, "escape_dir/pwn.txt"); err == nil {
		t.Fatal("expected symlink dir write escape to be rejected")
	}
	if _, err := ResolveWritePath(ctx, "escape_dir/a/b/c/pwn.txt"); err == nil {
		t.Fatal("expected multi-level nonexistent subdir under escaping symlink to be rejected")
	}

	// 2. Dangling symlink pointing outside workspace
	danglingOut := filepath.Join(ws, "dangling_out")
	if err := os.Symlink(filepath.Join(outside, "does_not_exist.txt"), danglingOut); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveWritePath(ctx, "dangling_out"); err == nil {
		t.Fatal("expected dangling symlink escaping workspace to be rejected")
	}

	// 3. Dangling symlink pointing inside workspace should be allowed
	danglingIn := filepath.Join(ws, "dangling_in")
	if err := os.Symlink(filepath.Join(ws, "new_target.txt"), danglingIn); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveWritePath(ctx, "dangling_in"); err != nil {
		t.Fatalf("expected dangling symlink inside workspace to be allowed, got: %v", err)
	}

	// 4. Filenames starting with ".." like "..notes.md" must NOT be falsely rejected by isWithinRoot
	if got, err := ResolveWritePath(ctx, "..notes.md"); err != nil {
		t.Fatalf("expected '..notes.md' inside workspace to be allowed, got: %v", err)
	} else if filepath.Base(got) != "..notes.md" {
		t.Fatalf("unexpected resolved path: %s", got)
	}
	if !isWithinRoot(filepath.Join(ws, "..notes.md"), ws) {
		t.Fatal("isWithinRoot falsely rejected '..notes.md'")
	}
	if isWithinRoot(filepath.Dir(ws), ws) {
		t.Fatal("isWithinRoot falsely accepted parent dir")
	}
}

func TestDownloadFile_SandboxBlocksArbitraryHostPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XBOT_HOME", home)

	// Host file outside upload root
	hostSecret := filepath.Join(t.TempDir(), "host_secret.txt")
	if err := os.WriteFile(hostSecret, []byte("HOST_SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}

	ws := "/home/user/workspace"
	mock := newRemoteMockSandbox(ws)
	ctx := testToolContext(mock, ws, ws)

	args, _ := json.Marshal(map[string]string{
		"url":         hostSecret,
		"output_path": "stolen.txt",
	})
	if _, err := NewDownloadFileTool("", "").Execute(ctx, string(args)); err == nil {
		t.Fatal("expected DownloadFile in sandbox mode to reject arbitrary host path")
	}

	// Upload ref IS allowed in sandbox mode
	_, uploadRef := seedLocalUpload(t, "uploads/4/ok.txt", []byte("UPLOAD_OK"))
	args2, _ := json.Marshal(map[string]string{
		"url":         uploadRef,
		"output_path": "ok.txt",
	})
	if _, err := NewDownloadFileTool("", "").Execute(ctx, string(args2)); err != nil {
		t.Fatalf("expected LocalUploadRefPath to work in sandbox mode, got: %v", err)
	}
	got, err := mock.ReadFile(context.Background(), ws+"/ok.txt", "testuser")
	if err != nil || string(got) != "UPLOAD_OK" {
		t.Fatalf("sandbox file content = %q (err=%v), want UPLOAD_OK", got, err)
	}
}

func TestDownloadFile_ErrorResponseBodyCapped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(strings.Repeat("E", 200*1024)))
	}))
	defer srv.Close()

	work := t.TempDir()
	args, _ := json.Marshal(map[string]string{
		"url":         srv.URL + "/fail",
		"output_path": "out.bin",
	})
	_, err := NewDownloadFileTool("", "").Execute(&ToolContext{Ctx: context.Background(), WorkingDir: work}, string(args))
	if err == nil {
		t.Fatal("expected error for HTTP 500")
	}
	if len(err.Error()) > 70*1024 {
		t.Fatalf("error body was not capped at 64KB, got %d bytes", len(err.Error()))
	}
}

func TestShareFile_SandboxReadsViaSandboxNotHost(t *testing.T) {
	ws := "/home/user/workspace"
	mock := newRemoteMockSandbox(ws)
	mock.SetFile(ws+"/report.txt", []byte("SANDBOX_CONTENT"))

	// Place a DIFFERENT file on the real host at the same path? No, use a temp host path to ensure sandbox is called.
	var sharedContent string
	var sharedName string
	sharer := funcSharer(func(localPath, displayName string) (string, error) {
		b, err := os.ReadFile(localPath)
		if err != nil {
			return "", err
		}
		sharedContent = string(b)
		sharedName = displayName
		return "/api/files/download?key=agent%2F1%2Freport.txt", nil
	})

	ctx := testToolContext(mock, ws, "")
	args, _ := json.Marshal(map[string]string{"path": ws + "/report.txt"})
	if _, err := NewShareFileTool(sharer).Execute(ctx, string(args)); err != nil {
		t.Fatalf("share_file in sandbox failed: %v", err)
	}
	if sharedContent != "SANDBOX_CONTENT" {
		t.Fatalf("shared content = %q, want SANDBOX_CONTENT", sharedContent)
	}
	if sharedName != "report.txt" {
		t.Fatalf("shared name = %q, want report.txt", sharedName)
	}
}

type funcSharer func(localPath, displayName string) (string, error)

func (f funcSharer) ShareFile(localPath, displayName string) (string, error) {
	return f(localPath, displayName)
}

func TestOffloadRecall_RejectsPathTraversalID(t *testing.T) {
	store := newMockOffloadStore()
	tool := &OffloadRecallTool{Store: store}
	ctx := &ToolContext{Channel: "cli", ChatID: "direct"}

	for _, bad := range []string{"../other/ol_12345678", "ol_a/b", `ol_a\b`, "ol_..", "foo"} {
		args, _ := json.Marshal(map[string]string{"id": bad})
		if _, err := tool.Execute(ctx, string(args)); err == nil {
			t.Errorf("expected error for invalid offload id %q", bad)
		}
	}
}

func TestResolveRoleRulePath_RejectsIntermediateSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires Unix")
	}
	base := t.TempDir()
	home := filepath.Join(base, "xbot_home")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.md"), []byte("SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, "roles")); err != nil {
		t.Fatal(err)
	}

	if _, err := resolveRoleRulePath(home, "roles/secret.md"); err == nil {
		t.Fatal("expected intermediate symlink dir escaping XBOT_HOME to be rejected")
	}
}

func TestGrep_IgnoresBuildDirsAndEscapingSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires Unix")
	}
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{ws, outside, filepath.Join(ws, "vendor"), filepath.Join(ws, "dist"), filepath.Join(ws, "__pycache__")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(ws, "app.go"), []byte("NEEDLE_IN_APP\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "vendor", "v.go"), []byte("NEEDLE_IN_VENDOR\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "dist", "d.js"), []byte("NEEDLE_IN_DIST\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "__pycache__", "p.py"), []byte("NEEDLE_IN_PYCACHE\n"), 0o644)
	_ = os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("NEEDLE_IN_OUTSIDE\n"), 0o644)
	_ = os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(ws, "link.txt"))

	res, err := (&GrepTool{}).Execute(&ToolContext{Ctx: context.Background(), WorkspaceRoot: ws}, `{"pattern":"NEEDLE_"}`)
	if err != nil {
		t.Fatalf("grep failed: %v", err)
	}
	if !strings.Contains(res.Summary, "NEEDLE_IN_APP") {
		t.Fatalf("expected app.go match, got: %s", res.Summary)
	}
	for _, banned := range []string{"NEEDLE_IN_VENDOR", "NEEDLE_IN_DIST", "NEEDLE_IN_PYCACHE", "NEEDLE_IN_OUTSIDE"} {
		if strings.Contains(res.Summary, banned) {
			t.Errorf("grep should not have matched %s, got: %s", banned, res.Summary)
		}
	}
}

func TestGlob_ScopedRejectsTraversalPattern(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(base, "secret.txt"), []byte("secret"), 0o644)

	ctx := &ToolContext{Ctx: context.Background(), WorkspaceRoot: ws}
	if _, err := (&GlobTool{}).Execute(ctx, `{"pattern":"../*.txt"}`); err == nil {
		t.Fatal("expected scoped Glob to reject traversal pattern escaping workspace")
	}
}

func TestSkill_DoLoadRejectsSymlinkEscapeAndOversized(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires Unix")
	}
	base := t.TempDir()
	skillsDir := filepath.Join(base, "skills")
	skillDir := filepath.Join(skillsDir, "demo")
	outside := filepath.Join(base, "outside")
	_ = os.MkdirAll(skillDir, 0o755)
	_ = os.MkdirAll(outside, 0o755)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# demo\n"), 0o644)
	_ = os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("SECRET"), 0o644)
	_ = os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(skillDir, "escape.txt"))
	_ = os.WriteFile(filepath.Join(skillDir, "huge.txt"), make([]byte, skillLoadMaxBytes+10), 0o644)

	ctx := &ToolContext{Ctx: context.Background(), SkillsDirs: []string{skillsDir}}
	tool := &SkillTool{}
	if _, err := tool.Execute(ctx, `{"name":"demo","action":"load","file":"escape.txt"}`); err == nil {
		t.Fatal("expected Skill load to reject symlink escaping skill dir")
	}
	if _, err := tool.Execute(ctx, `{"name":"demo","action":"load","file":"huge.txt"}`); err == nil {
		t.Fatal("expected Skill load to reject file > 2MB")
	}
}

func TestManageTools_ListMCPRedactsHeaders(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "mcp.json")
	cfg := `{
		"mcpServers": {
			"demo": {
				"url": "https://example.com/mcp",
				"headers": {
					"Authorization": "Bearer sk-1234567890abcdefghijklmno",
					"X-API-Key": "super-secret-key-999",
					"X-Custom": "plain-value"
				}
			}
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	mt := NewManageTools(dir, cfgPath)
	res, err := mt.Execute(&ToolContext{Ctx: context.Background(), GlobalMCPConfigPath: cfgPath}, `{"action":"list_mcp"}`)
	if err != nil {
		t.Fatalf("list_mcp failed: %v", err)
	}
	if strings.Contains(res.Summary, "sk-1234567890") || strings.Contains(res.Summary, "super-secret-key-999") {
		t.Fatalf("list_mcp leaked plaintext credentials: %s", res.Summary)
	}
	if !strings.Contains(res.Summary, "Bearer [REDACTED]") {
		t.Fatalf("expected Authorization scheme preserved with [REDACTED], got: %s", res.Summary)
	}
	if !strings.Contains(res.Summary, "plain-value") {
		t.Fatalf("expected non-sensitive header value preserved, got: %s", res.Summary)
	}
}

func TestTaskManager_UTF8SafeTruncationAndEvictionAndOwnership(t *testing.T) {
	// 1. UTF-8 safe tail truncation
	cjk := strings.Repeat("中文字符", 20)
	trunc := truncateTailUTF8(cjk, 11)
	if !utf8.ValidString(trunc) {
		t.Fatalf("truncateTailUTF8 produced invalid UTF-8: %q", trunc)
	}
	if len(trunc) > 11 {
		t.Fatalf("truncateTailUTF8 exceeded maxBytes: %d", len(trunc))
	}

	// 2. Eviction of expired completed tasks
	mgr := NewBackgroundTaskManager()
	oldTime := time.Now().Add(-2 * time.Hour)
	mgr.mu.Lock()
	mgr.tasks["old1"] = &BackgroundTask{
		ID:         "old1",
		Status:     BgTaskDone,
		StartedAt:  oldTime,
		FinishedAt: &oldTime,
		sessionKey: "web:1",
		senderID:   "alice",
	}
	mgr.sessions["web:1"] = []string{"old1"}
	mgr.evictCompletedLocked(time.Now())
	_, exists := mgr.tasks["old1"]
	mgr.mu.Unlock()
	if exists {
		t.Fatal("expected expired completed task to be evicted")
	}

	// 3. Ownership check across users
	task := mgr.Start("web:1", "alice", "echo hi", func(ctx context.Context, out func(string)) (int, error) {
		out("ok")
		return 0, nil
	})
	<-task.done

	aliceCtx := &ToolContext{Ctx: context.Background(), BgTaskManager: mgr, Channel: "web", ChatID: "1", SenderID: "alice"}
	bobCtx := &ToolContext{Ctx: context.Background(), BgTaskManager: mgr, Channel: "web", ChatID: "2", SenderID: "bob"}

	if _, err := (&TaskStatusTool{}).Execute(aliceCtx, fmt.Sprintf(`{"task_id":[%q]}`, task.ID)); err != nil {
		t.Fatalf("owner alice should access her own task: %v", err)
	}
	if _, err := (&TaskStatusTool{}).Execute(bobCtx, fmt.Sprintf(`{"task_id":[%q]}`, task.ID)); err == nil {
		t.Fatal("other user bob must not access alice's task")
	}
	if _, err := (&TaskReadTool{}).Execute(bobCtx, fmt.Sprintf(`{"task_id":%q}`, task.ID)); err == nil {
		t.Fatal("other user bob must not read alice's task")
	}
}

func TestCappedBuffer_CapsAtLimitAndDrains(t *testing.T) {
	buf := newCappedBuffer(16)
	n, err := buf.Write([]byte("0123456789abcdef"))
	if err != nil || n != 16 {
		t.Fatalf("first write: n=%d err=%v", n, err)
	}
	n, err = buf.Write([]byte("overflow_bytes"))
	if err != nil || n != len("overflow_bytes") {
		t.Fatalf("overflow write should still return full n to keep draining pipes: n=%d err=%v", n, err)
	}
	got := buf.String()
	if !strings.HasPrefix(got, "0123456789abcdef") || !strings.Contains(got, "truncated") {
		t.Fatalf("unexpected cappedBuffer.String(): %q", got)
	}
}

func TestEditUpgrade_StartLineWithoutEndLineAndDiffTruncationAndSandbox(t *testing.T) {
	// 1. start_line without end_line defaults end_line to totalLines
	content := "line1\nline2\nfoo\nline4\n"
	got, _, err := doReplace(content, FileReplaceParams{
		OldString: "foo",
		NewString: "BAR",
		StartLine: 2,
		EndLine:   0,
	}, "test.txt")
	if err != nil {
		t.Fatalf("expected start_line without end_line to succeed, got: %v", err)
	}
	if got != "line1\nline2\nBAR\nline4\n" {
		t.Fatalf("unexpected result: %q", got)
	}

	// 2. computeUnifiedDiff > 200 lines reports real remaining count (not 0)
	var oldB, newB strings.Builder
	for i := 0; i < 250; i++ {
		fmt.Fprintf(&oldB, "old line %d\n", i)
		fmt.Fprintf(&newB, "new line %d\n", i)
	}
	diff := computeUnifiedDiff("big.txt", oldB.String(), newB.String())
	if strings.Contains(diff, "(0 more lines truncated)") {
		t.Fatalf("diff truncation bug still prints 0 more lines: %s", diff)
	}
	if !strings.Contains(diff, "more lines truncated)") {
		t.Fatalf("expected truncated diff notice, got len=%d", len(diff))
	}

	// 3. Sandbox FileCreate: handles >150KB via WriteFile, rejects rewrite=false on existing, returns diff metadata
	ws := "/home/user/workspace"
	mock := newRemoteMockSandbox(ws)
	ctx := testToolContext(mock, ws, ws)

	big := strings.Repeat("A", 150*1024)
	args, _ := json.Marshal(map[string]any{"path": "large.txt", "content": big})
	res, err := (&FileCreateTool{}).Execute(ctx, string(args))
	if err != nil {
		t.Fatalf("sandbox FileCreate >150KB failed: %v", err)
	}
	if res.Metadata["diff"] == "" {
		t.Error("expected unified diff metadata from sandbox FileCreate")
	}
	// Duplicate create without rewrite=true must fail
	if _, err := (&FileCreateTool{}).Execute(ctx, string(args)); err == nil {
		t.Fatal("expected sandbox FileCreate rewrite=false on existing file to fail")
	}

	// 4. Sandbox FileReplace returns diff metadata
	mock.SetFile(ws+"/e.txt", []byte("alpha\nbeta\n"))
	rres, err := (&FileReplaceTool{}).Execute(ctx, `{"path":"e.txt","old_string":"alpha","new_string":"ALPHA"}`)
	if err != nil {
		t.Fatalf("sandbox FileReplace failed: %v", err)
	}
	if rres.Metadata["diff"] == "" {
		t.Error("expected unified diff metadata from sandbox FileReplace")
	}
}

func TestReadTool_SandboxOversizedProtection(t *testing.T) {
	ws := "/home/user/workspace"
	mock := newRemoteMockSandbox(ws)
	// Create a file larger than MaxReadFileSize
	big := strings.Repeat("line\n", (MaxReadFileSize/5)+100)
	mock.SetFile(ws+"/huge.log", []byte(big))
	ctx := testToolContext(mock, ws, "")

	// Without offset/max_lines -> rejected cleanly before cat
	if _, err := (&ReadTool{}).Execute(ctx, `{"path":"huge.log"}`); err == nil {
		t.Fatal("expected oversized sandbox Read without offset/max_lines to return error")
	}
}

func TestFetch_PrivateIPBlocksUnspecifiedAndCGNAT(t *testing.T) {
	blocked := []string{
		"0.0.0.0",
		"::",
		"100.100.100.200", // Alibaba Cloud metadata
		"100.64.0.1",
		"100.127.255.254",
	}
	for _, ip := range blocked {
		if !isPrivateIP(ip) {
			t.Errorf("isPrivateIP(%q) = false, want true", ip)
		}
	}
	allowed := []string{
		"100.63.255.255",
		"100.128.0.1",
		"8.8.8.8",
	}
	for _, ip := range allowed {
		if isPrivateIP(ip) {
			t.Errorf("isPrivateIP(%q) = true, want false", ip)
		}
	}
}
