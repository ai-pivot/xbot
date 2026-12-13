package tools

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xbot/storage/sqlite"
)

func TestBackgroundTaskManager_DiskLogOver50KBAndRestartRecovery(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	store := sqlite.NewBackgroundTaskServiceFromDB(db)
	logDir := filepath.Join(t.TempDir(), "task_logs")

	// 1. Live manager > 80KB output must be readable in full from disk log.
	mgr1 := NewBackgroundTaskManager()
	mgr1.SetPersistence(store, logDir)
	bigChunk := strings.Repeat("line-0123456789abcdef\n", 4000) // ~88KB > 50KB RAM cap
	task1 := mgr1.Start("web:web-1", "u-1", "emit big output", func(ctx context.Context, out func(string)) (int, error) {
		out(bigChunk)
		return 0, nil
	})
	<-task1.done

	readTool := &TaskReadTool{}
	res, err := readTool.Execute(&ToolContext{
		BgTaskManager: mgr1,
		Channel:       "web",
		ChatID:        "web-1",
		OriginUserID:  "u-1",
	}, `{"task_id":"`+task1.ID+`"}`)
	if err != nil {
		t.Fatalf("TaskReadTool on >80KB task: %v", err)
	}
	if len(res.Summary) < 80000 {
		t.Fatalf("expected full >80KB disk log read, got len=%d (truncated to RAM?)", len(res.Summary))
	}

	// 2. Start a task, write a pre-crash chunk, then simulate server restart before it completes.
	started := make(chan struct{})
	blockForever := make(chan struct{})
	defer close(blockForever)
	task2 := mgr1.Start("web:web-1", "u-1", "long train", func(ctx context.Context, out func(string)) (int, error) {
		out("epoch 1 loss=0.42\n")
		close(started)
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-blockForever:
			return 0, nil
		}
	})
	<-started
	time.Sleep(30 * time.Millisecond)

	// New manager after server restart (fresh empty in-memory maps!).
	mgr2 := NewBackgroundTaskManager()
	mgr2.SetPersistence(store, logDir)
	if err := mgr2.ReconcileOnStartup(); err != nil {
		t.Fatalf("ReconcileOnStartup: %v", err)
	}

	// Pull path: task_status, task_read, task_wait must NOT return "not found".
	ctx2 := &ToolContext{
		Ctx:           context.Background(),
		BgTaskManager: mgr2,
		Channel:       "web",
		ChatID:        "web-1",
		OriginUserID:  "u-1",
	}
	statusRes, err := (&TaskStatusTool{}).Execute(ctx2, `{"task_id":["`+task2.ID+`"]}`)
	if err != nil {
		t.Fatalf("TaskStatusTool after restart: %v", err)
	}
	if !strings.Contains(statusRes.Summary, "Status: interrupted") || !strings.Contains(statusRes.Summary, "epoch 1 loss=0.42") {
		t.Fatalf("unexpected post-restart status output: %s", statusRes.Summary)
	}

	waitRes, err := (&TaskWaitTool{}).Execute(ctx2, `{"task_id":["`+task2.ID+`"]}`)
	if err != nil {
		t.Fatalf("TaskWaitTool after restart: %v", err)
	}
	if !strings.Contains(waitRes.Summary, "Status: interrupted") {
		t.Fatalf("expected interrupted wait result, got: %s", waitRes.Summary)
	}

	readAfterRes, err := readTool.Execute(ctx2, `{"task_id":"`+task2.ID+`"}`)
	if err != nil {
		t.Fatalf("TaskReadTool after restart: %v", err)
	}
	if !strings.Contains(readAfterRes.Summary, "epoch 1 loss=0.42") {
		t.Fatalf("expected persisted pre-crash output, got: %s", readAfterRes.Summary)
	}

	// Deferred next-turn push: ClaimInterruptedNotices delivers once.
	notices := mgr2.ClaimInterruptedNotices("web", "web-1")
	if len(notices) != 1 {
		t.Fatalf("claimed %d notices, want 1", len(notices))
	}
	it := notices[0].(*InterruptedTaskNotice)
	if it.Record.ID != task2.ID || !strings.Contains(it.FormatNotification(), "epoch 1 loss=0.42") {
		t.Fatalf("unexpected notification payload: %+v", it)
	}
	if again := mgr2.ClaimInterruptedNotices("web", "web-1"); len(again) != 0 {
		t.Fatalf("expected atomic single delivery, got %d on second claim", len(again))
	}
}
