package channel

import (
	"testing"
	"time"

	"xbot/llm"
	"xbot/protocol"
	"xbot/storage/common"
)

func TestConvertMessagesToHistoryWithIterationsView_UnifiedNotifications(t *testing.T) {
	now := time.Now().UTC()
	idleEnv := protocol.NewNotificationEnvelope(protocol.NotificationItem{
		Kind:    protocol.NotifyCron,
		ID:      "cron-1",
		Title:   "定时任务已触发",
		Message: "check health",
	})
	midEnv := protocol.NewNotificationEnvelope(
		protocol.NotificationItem{
			Kind:      protocol.NotifyBgTask,
			ID:        "bg-7",
			Title:     "后台任务完成",
			Task:      "go test ./...",
			Status:    "done",
			ElapsedMS: 1800,
			Output:    "PASS",
		},
		protocol.NotificationItem{
			Kind:    protocol.NotifyUserInterrupt,
			ID:      "int-1",
			Title:   "用户补充",
			Message: "先看 auth.go",
		},
	)

	idleUser := llm.NewUserMessage(`<task-notification type="cron" id="cron-1">check health</task-notification>`)
	idleUser.ID = 10
	idleUser.TurnID = 100
	idleUser.Iteration = 0
	idleUser.Timestamp = now
	idleUser.RecordData = protocol.EncodeNotificationEnvelope(idleEnv)

	midNotif := llm.NewUserMessage(`<task-notification type="bg_task" id="bg-7">PASS</task-notification>`)
	midNotif.ID = 11
	midNotif.TurnID = 100
	midNotif.Iteration = 1
	midNotif.Timestamp = now.Add(2 * time.Second)
	midNotif.RecordData = protocol.EncodeNotificationEnvelope(midEnv)

	finalAssistant := llm.NewAssistantMessage("全部检查完成")
	finalAssistant.ID = 12
	finalAssistant.TurnID = 100
	finalAssistant.Timestamp = now.Add(4 * time.Second)

	iterRecs := map[uint64][]common.IterationRecord{
		100: {
			{TurnID: 100, Iteration: 1, Content: "checking", CreatedAt: now.Add(1 * time.Second)},
			{TurnID: 100, Iteration: 2, Content: "全部检查完成", CreatedAt: now.Add(3 * time.Second)},
		},
	}

	for _, foldView := range []bool{false, true} {
		hist := ConvertMessagesToHistoryWithIterationsView([]llm.ChatMessage{idleUser, midNotif, finalAssistant}, iterRecs, foldView)
		if len(hist) != 2 {
			t.Fatalf("foldView=%v: expected 2 top-level rows (idle notification + assistant), got %d: %+v", foldView, len(hist), hist)
		}
		if hist[0].Role != "user" || !hist[0].IsNotification || hist[0].Notification == nil || len(hist[0].Notification.Items) != 1 {
			t.Fatalf("foldView=%v: top-level idle notification missing metadata: %+v", foldView, hist[0])
		}
		if hist[0].Notification.Items[0].Kind != protocol.NotifyCron {
			t.Fatalf("foldView=%v: idle kind = %q, want cron", foldView, hist[0].Notification.Items[0].Kind)
		}
		if hist[1].Role != "assistant" || len(hist[1].Iterations) != 2 {
			t.Fatalf("foldView=%v: assistant iterations = %+v", foldView, hist[1])
		}
		it1 := hist[1].Iterations[0]
		if len(it1.Notifications) != 1 || len(it1.Notifications[0].Items) != 2 {
			t.Fatalf("foldView=%v: mid-turn notifications not attached to iter 1: %+v", foldView, it1.Notifications)
		}
		if it1.Notifications[0].Items[0].Kind != protocol.NotifyBgTask || it1.Notifications[0].Items[1].Kind != protocol.NotifyUserInterrupt {
			t.Fatalf("foldView=%v: unexpected mid-turn item kinds: %+v", foldView, it1.Notifications[0].Items)
		}
		if len(hist[1].Iterations[1].Notifications) != 0 {
			t.Fatalf("foldView=%v: iter 2 should have no notifications, got %+v", foldView, hist[1].Iterations[1].Notifications)
		}
	}
}

func TestConvertMessagesToHistoryWithIterationsView_EarlyExitCancelNotification(t *testing.T) {
	now := time.Now().UTC()
	userMsg := llm.NewUserMessage("跑一下测试")
	userMsg.ID = 20
	userMsg.TurnID = 200
	userMsg.Timestamp = now

	cancelEnv := protocol.NewNotificationEnvelope(protocol.NotificationItem{
		Kind:    protocol.NotifyCancelled,
		ID:      "user_cancelled",
		Title:   "已取消",
		Status:  "cancelled",
		Message: "User cancelled this run.",
	})
	cancelNotif := llm.NewUserMessage(`<task-notification type="cancel" id="user_cancelled">User cancelled</task-notification>`)
	cancelNotif.ID = 21
	cancelNotif.TurnID = 200
	cancelNotif.Iteration = 1
	cancelNotif.DisplayOnly = true
	cancelNotif.Timestamp = now.Add(time.Second)
	cancelNotif.RecordData = protocol.EncodeNotificationEnvelope(cancelEnv)

	interrupted := llm.NewAssistantMessage("[interrupted]")
	interrupted.ID = 22
	interrupted.TurnID = 200
	interrupted.Interrupted = true
	interrupted.Timestamp = now.Add(2 * time.Second)

	hist := ConvertMessagesToHistoryWithIterationsView([]llm.ChatMessage{userMsg, cancelNotif, interrupted}, nil, true)
	if len(hist) != 2 {
		t.Fatalf("expected 2 rows (user + cancelled assistant), got %d: %+v", len(hist), hist)
	}
	if hist[0].IsNotification {
		t.Fatal("real human user row must not be marked IsNotification")
	}
	if hist[1].Role != "assistant" || len(hist[1].Iterations) != 1 || len(hist[1].Iterations[0].Notifications) != 1 {
		t.Fatalf("cancel notification not attached to interrupted assistant row: %+v", hist[1])
	}
	if hist[1].Iterations[0].Notifications[0].Items[0].Kind != protocol.NotifyCancelled {
		t.Fatalf("kind = %q, want cancel", hist[1].Iterations[0].Notifications[0].Items[0].Kind)
	}
}
