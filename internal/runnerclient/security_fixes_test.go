package runnerclient

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"xbot/internal/runnerproto"
)

func TestPathGuard_PrefixSymlinkAndDockerMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix path tests")
	}
	base := t.TempDir()
	ws := filepath.Join(base, "workspace")
	sibling := filepath.Join(base, "workspace2")
	_ = os.MkdirAll(ws, 0o755)
	_ = os.MkdirAll(sibling, 0o755)

	pg := &PathGuard{Workspace: ws}
	// Sibling prefix bypass must be rejected
	if err := pg.Validate(filepath.Join(sibling, "secret.txt")); err == nil {
		t.Fatal("expected sibling prefix /workspace2 to be rejected")
	}
	// Valid nonexistent nested path inside workspace must pass
	if err := pg.Validate(filepath.Join(ws, "a", "b", "new.txt")); err != nil {
		t.Fatalf("expected nested new file inside workspace to pass, got: %v", err)
	}
	// Symlink pointing outside workspace with nonexistent leaf must be rejected
	_ = os.Symlink(sibling, filepath.Join(ws, "link_out"))
	if err := pg.Validate(filepath.Join(ws, "link_out", "new.txt")); err == nil {
		t.Fatal("expected nonexistent file under escaping symlink to be rejected")
	}
	// Dangling symlink pointing outside must be rejected
	_ = os.Symlink(filepath.Join(sibling, "ghost.txt"), filepath.Join(ws, "dangling_out"))
	if err := pg.Validate(filepath.Join(ws, "dangling_out")); err == nil {
		t.Fatal("expected dangling symlink escaping workspace to be rejected")
	}

	// DockerMode without FullControl must still enforce workspace containment
	dockerPG := &PathGuard{Workspace: "/workspace", DockerMode: true, FullControl: false}
	if err := dockerPG.Validate("/workspace/sub/file.go"); err != nil {
		t.Fatalf("DockerMode valid workspace path rejected: %v", err)
	}
	if err := dockerPG.Validate("/workspace2/evil.go"); err == nil {
		t.Fatal("DockerMode sibling prefix bypass must be rejected")
	}
	if err := dockerPG.Validate("/etc/passwd"); err == nil {
		t.Fatal("DockerMode /etc/passwd must be rejected when FullControl=false")
	}
	// FullControl skips check
	fcPG := &PathGuard{Workspace: "/workspace", DockerMode: true, FullControl: true}
	if err := fcPG.Validate("/etc/passwd"); err != nil {
		t.Fatalf("FullControl should allow any path, got: %v", err)
	}
}

func TestIsFireAndForgetMessage_IncludesPTY(t *testing.T) {
	for _, typ := range []string{
		runnerproto.ProtoStdioWrite,
		runnerproto.ProtoPtyStdin,
		runnerproto.ProtoPtyResize,
	} {
		if !isFireAndForgetMessage(typ) {
			t.Errorf("isFireAndForgetMessage(%q) = false, want true", typ)
		}
	}
	for _, typ := range []string{
		runnerproto.ProtoExec,
		runnerproto.ProtoPtyCreate,
		runnerproto.ProtoPtyClose,
	} {
		if isFireAndForgetMessage(typ) {
			t.Errorf("isFireAndForgetMessage(%q) = true, want false", typ)
		}
	}
}

func TestBgTaskManager_DeltaOutputRaceFreeAndEnv(t *testing.T) {
	skipOnWindows(t)
	t.Setenv("XBOT_RUNNER_TOKEN", "secret-runner-token-xyz")

	ws := t.TempDir()
	m := newBgTaskManager(false, false, ws, nil)

	// Start a task that prints incremental lines and checks PATH & secret filtering
	_, err := m.Start(runnerproto.BgExecRequest{
		TaskID:  "delta-1",
		Shell:   true,
		Command: `echo "line1"; sleep 0.05; echo "line2:$XBOT_RUNNER_TOKEN"; echo "PATH_SET=$(test -n "$PATH" && echo yes)"`,
		Dir:     ws,
		Env:     []string{"EXTRA_VAR=1"},
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	var combined strings.Builder
	var wg sync.WaitGroup
	// Concurrent Status polling to verify race-freedom under -race
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				_, _ = m.Status(runnerproto.BgStatusRequest{TaskID: "delta-1"})
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}
	wg.Wait()

	// Now start a second clean task and poll sequentially to verify exact delta semantics (no duplication)
	_, err = m.Start(runnerproto.BgExecRequest{
		TaskID:  "delta-2",
		Shell:   true,
		Command: `echo "partA"; sleep 0.08; echo "partB:$XBOT_RUNNER_TOKEN:PATH=$(test -n "$PATH" && echo ok)"`,
		Dir:     ws,
		Env:     []string{"FOO=bar"},
	})
	if err != nil {
		t.Fatalf("Start delta-2 failed: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, err := m.Status(runnerproto.BgStatusRequest{TaskID: "delta-2"})
		if err != nil {
			t.Fatalf("Status failed: %v", err)
		}
		combined.WriteString(st.Stdout)
		if st.Status != "running" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Polling again after completion must return empty delta
	st2, err := m.Status(runnerproto.BgStatusRequest{TaskID: "delta-2"})
	if err != nil {
		t.Fatalf("second post-completion Status failed: %v", err)
	}
	if st2.Stdout != "" {
		t.Fatalf("expected empty delta on repeat Status, got: %q", st2.Stdout)
	}

	out := combined.String()
	if strings.Count(out, "partA") != 1 {
		t.Fatalf("expected partA exactly once (no duplicate output), got: %q", out)
	}
	if strings.Contains(out, "secret-runner-token-xyz") {
		t.Fatalf("XBOT_RUNNER_TOKEN leaked into bg task env: %q", out)
	}
	if !strings.Contains(out, "PATH=ok") {
		t.Fatalf("PATH was wiped when req.Env was set: %q", out)
	}
}

func TestNativeExecutor_TimeoutDoesNotHangOnGrandchildPipe(t *testing.T) {
	skipOnWindows(t)
	ws := t.TempDir()
	exec := NewNativeExecutor(ws)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	res, err := exec.Exec(ctx, ExecSpec{
		Shell:   true,
		Command: `(sleep 10) & echo started; sleep 10`,
		Dir:     ws,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Exec returned unexpected error: %v", err)
	}
	if !res.TimedOut {
		t.Fatalf("expected TimedOut=true, got %+v", res)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Exec hung on grandchild pipe holder: took %v", elapsed)
	}
}
