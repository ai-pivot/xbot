//go:build !windows

package agent

import (
	"context"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"xbot/tools"
)

func TestHasActiveSubAgents_IgnoresBgShellWaitsForSubAgent(t *testing.T) {
	a := &Agent{}
	mgr := tools.NewBackgroundTaskManager()
	a.bgTaskMgr.Store(mgr)

	sessionKey := qualifyChatID("cli", "/app")

	// Start a real long-running background Shell task (simulates QEMU/server daemon).
	cmd := exec.Command("sh", "-c", "sleep 300")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pid := cmd.Process.Pid
	doneCh := make(chan struct{})
	exitCh := make(chan int, 1)
	go func() {
		_ = cmd.Wait()
		exitCh <- 0
		close(doneCh)
	}()

	bgTask := mgr.Adopt(sessionKey, "cli_user", "sleep 300", cmd.Process, "", exitCh, func() string { return "" })

	if !a.HasActiveBackgroundWork("cli", "/app") {
		t.Fatal("expected HasActiveBackgroundWork=true while bg shell is running")
	}
	if a.HasActiveSubAgents("cli", "/app") {
		t.Fatal("expected HasActiveSubAgents=false when ONLY a bg shell task is running")
	}

	// Pending shell notification must not block HasActiveSubAgents.
	a.enqueueBgNotification(bgTask)
	if a.HasActiveSubAgents("cli", "/app") {
		t.Fatal("expected HasActiveSubAgents=false when only pending shell notification exists")
	}
	_ = a.takePendingBgNotifications(sessionKey)

	// Registering a running SubAgent task MUST make HasActiveSubAgents return true.
	sub := mgr.RegisterSubAgentTask("sub-test1", sessionKey, "cli_user", "explore", "inst1", func() {})
	if !a.HasActiveSubAgents("cli", "/app") {
		t.Fatal("expected HasActiveSubAgents=true while SubAgentTask is running")
	}
	mgr.CloseSubAgentTask(sub.ID, tools.BgTaskDone, "done")
	if a.HasActiveSubAgents("cli", "/app") {
		t.Fatal("expected HasActiveSubAgents=false after SubAgentTask closed")
	}

	// Pending SubAgent notification MUST make HasActiveSubAgents return true.
	a.enqueueBgNotification(&tools.SubAgentBgNotify{Key: sessionKey, Sid: "cli_user"})
	if !a.HasActiveSubAgents("cli", "/app") {
		t.Fatal("expected HasActiveSubAgents=true when SubAgentBgNotify is pending")
	}
	_ = a.takePendingBgNotifications(sessionKey)

	// CleanupSessionBgTasks must kill the background shell process tree so it exits immediately.
	a.CleanupSessionBgTasks("cli", "/app")
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		t.Fatalf("background shell pid %d was NOT killed by CleanupSessionBgTasks", pid)
	}
}

func TestSystemPromptMiddleware_DisableMemoryPrompt(t *testing.T) {
	loader := NewPromptLoader("")
	mw := NewSystemPromptMiddleware(loader, "xbot")
	mc := NewMessageContext(context.Background(), "hi", nil, "cli", "/tmp", "user", "u1", "/tmp")
	mc.SetExtra(ExtraKeyDisableMemoryPrompt, true)
	if err := mw.Process(mc); err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	base := mc.SystemParts["00_base"]
	if strings.Contains(base, "memory_search") || strings.Contains(base, "memory_confirm") {
		t.Fatalf("expected memory tool instructions omitted when memory tools disabled, got:\n%s", base)
	}
}
