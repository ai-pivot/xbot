package tools

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestInteractionTask_TaskReadAndTaskStatusAndTaskWait(t *testing.T) {
	ResetInteractionTasksForTest()
	t.Cleanup(ResetInteractionTasksForTest)

	const askID = "ask-11111111-2222-3333-4444-555555555555"
	RegisterInteractionTask(
		askID,
		"ask_user",
		42,
		"b300-9 root disk is 97% full",
		"1. [q1] Cleanup /tmp experiments? (options: Clean now / Tonight)",
		"web:web-4",
		"user-1",
	)

	ctx := &ToolContext{
		Ctx:            context.Background(),
		BgTaskManager:  NewBackgroundTaskManager(),
		RootSessionKey: "web:web-4",
		OriginUserID:   "user-1",
	}

	// 1. task_read while waiting_user
	readTool := &TaskReadTool{}
	res, err := readTool.Execute(ctx, `{"task_id":"`+askID+`"}`)
	if err != nil {
		t.Fatalf("task_read(askID) failed: %v", err)
	}
	for _, want := range []string{askID, "waiting_user", "b300-9 root disk is 97% full", "Cleanup /tmp experiments"} {
		if !strings.Contains(res.Summary, want) {
			t.Errorf("task_read(waiting) missing %q in:\n%s", want, res.Summary)
		}
	}

	// 2. task_status while waiting_user
	statusTool := &TaskStatusTool{}
	sres, err := statusTool.Execute(ctx, `{"task_id":["`+askID+`"]}`)
	if err != nil {
		t.Fatalf("task_status(askID) failed: %v", err)
	}
	if !strings.Contains(sres.Summary, "waiting_user") {
		t.Errorf("task_status missing waiting_user:\n%s", sres.Summary)
	}

	// 3. task_wait blocks until CompleteInteractionTask resolves it
	waitTool := &TaskWaitTool{}
	go func() {
		time.Sleep(40 * time.Millisecond)
		CompleteInteractionTask(askID, "answered", "[系统] 用户回答了卡片 #42。\n用户选择：\n- [q1] Cleanup /tmp experiments?\n  已选：Clean now（id: clean — Free 77GB immediately）")
	}()
	start := time.Now()
	wres, err := waitTool.Execute(ctx, `{"task_id":["`+askID+`"],"timeout":5}`)
	if err != nil {
		t.Fatalf("task_wait(askID) failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("task_wait took too long: %v", elapsed)
	}
	for _, want := range []string{"Status: answered", "Clean now", "Free 77GB immediately"} {
		if !strings.Contains(wres.Summary, want) {
			t.Errorf("task_wait(done) missing %q in:\n%s", want, wres.Summary)
		}
	}

	// 4. Already-answered task_wait returns immediately
	start = time.Now()
	wres2, err := waitTool.Execute(ctx, `{"task_id":["`+askID+`"],"timeout":5}`)
	if err != nil {
		t.Fatalf("task_wait(already answered) failed: %v", err)
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Errorf("task_wait(already answered) should return immediately")
	}
	if !strings.Contains(wres2.Summary, "Clean now") {
		t.Errorf("task_wait(already answered) missing reply:\n%s", wres2.Summary)
	}

	// 5. Cross-session isolation: another user/session must NOT access askID
	otherCtx := &ToolContext{
		Ctx:            context.Background(),
		BgTaskManager:  NewBackgroundTaskManager(),
		RootSessionKey: "web:other-chat",
		OriginUserID:   "other-user",
	}
	if _, err := readTool.Execute(otherCtx, `{"task_id":"`+askID+`"}`); err == nil {
		t.Error("other user/session must not be able to task_read another session's ask_user task")
	}
}

func TestInteractionTask_MultiWaitMixedWithSubAgent(t *testing.T) {
	ResetInteractionTasksForTest()
	t.Cleanup(ResetInteractionTasksForTest)

	mgr := NewBackgroundTaskManager()
	sub := mgr.RegisterSubAgentTask("sub-mix-1", "web:web-4", "user-1", "explore", "i1", nil)
	const askID = "ask-mix-1"
	RegisterInteractionTask(askID, "ask_user", 99, "pick mode", "1. [q1] mode?", "web:web-4", "user-1")

	ctx := &ToolContext{
		Ctx:            context.Background(),
		BgTaskManager:  mgr,
		RootSessionKey: "web:web-4",
		OriginUserID:   "user-1",
	}

	go func() {
		time.Sleep(30 * time.Millisecond)
		CompleteInteractionTask(askID, "answered", "User selected Option A")
	}()

	waitTool := &TaskWaitTool{}
	res, err := waitTool.Execute(ctx, `{"task_id":["`+sub.ID+`","`+askID+`"],"mode":"any","timeout":5}`)
	if err != nil {
		t.Fatalf("mixed task_wait(mode=any) failed: %v", err)
	}
	for _, want := range []string{"First task completed (mode: any)", askID, "User selected Option A", sub.ID, "still running"} {
		if !strings.Contains(res.Summary, want) {
			t.Errorf("mixed task_wait(any) missing %q in:\n%s", want, res.Summary)
		}
	}
}
