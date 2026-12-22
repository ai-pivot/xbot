package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"xbot/llm"
	"xbot/protocol"
	"xbot/tools"
)

func TestBuildNotificationBatch_AllTypesAndParity(t *testing.T) {
	now := time.Now()
	finished := now.Add(4200 * time.Millisecond)
	notifs := []tools.BgNotification{
		&tools.BackgroundTask{
			ID:         "bg42",
			Command:    "go test ./...",
			Status:     "done",
			ExitCode:   0,
			StartedAt:  now,
			FinishedAt: &finished,
			Output:     "PASS\nok  xbot/agent 4.2s",
		},
		&tools.SubAgentBgNotify{
			Key:      "web:s1",
			Type:     tools.SubAgentBgNotifyCompleted,
			Role:     "research",
			Instance: "inst-1",
			Content:  "Found 3 matches",
			Elapsed:  3 * time.Second,
			Sid:      "u1",
		},
		&tools.CronFired{
			Key:     "web:s1",
			Sid:     "u1",
			Message: "daily health check",
		},
		&tools.AsyncMessageNotification{
			Key:     "web:s1",
			Sid:     "u1",
			Source:  tools.AsyncSourceUserInterrupt,
			Content: "看看这张图 ![img](/api/files/download?key=abc.png)",
		},
		&tools.AsyncMessageNotification{
			Key:     "web:s1",
			Sid:     "peer",
			Source:  tools.AsyncSourcePeer,
			Content: "peer sync done",
		},
		&tools.StructuredNotice{
			Key:           "web:s1",
			Sid:           "u1",
			Kind:          "answer",
			CorrelationID: "ask-9",
			Content:       "Option A selected",
		},
		&tools.QueuedUserMessage{
			Key:     "web:s1",
			Sid:     "parent",
			Origin:  triggerSourceBackgroundTask,
			Content: "subagent bg output",
		},
	}

	batch, ok := BuildNotificationBatch(context.Background(), nil, "web:s1", "web:s1", "", "u1", notifs)
	if !ok {
		t.Fatal("expected non-empty batch")
	}
	if batch.Envelope == nil || batch.Envelope.Schema != protocol.NotificationSchema {
		t.Fatalf("unexpected envelope: %+v", batch.Envelope)
	}
	if len(batch.Envelope.Items) != 7 {
		t.Fatalf("items=%d, want 7", len(batch.Envelope.Items))
	}

	wantKinds := []protocol.NotificationKind{
		protocol.NotifyBgTask,
		protocol.NotifySubAgent,
		protocol.NotifyCron,
		protocol.NotifyUserInterrupt,
		protocol.NotifyAsyncMessage,
		protocol.NotifyStructured,
		protocol.NotifyDelivered,
	}
	for i, wk := range wantKinds {
		if batch.Envelope.Items[i].Kind != wk {
			t.Errorf("item[%d].Kind = %q, want %q", i, batch.Envelope.Items[i].Kind, wk)
		}
	}

	// Native multimodal image ref in user_interrupt MUST be preserved verbatim
	// (no tool-role localization mangling!).
	if !strings.Contains(batch.Content, `<user-interject`) {
		t.Fatalf("missing <user-interject> block in content: %s", batch.Content)
	}
	if !strings.Contains(batch.Content, `![img](/api/files/download?key=abc.png)`) {
		t.Fatalf("user_interrupt image ref should be preserved verbatim for native user-role multimodal parsing, got: %s", batch.Content)
	}

	// Encode + parse round-trip matches the exact envelope.
	encoded := protocol.EncodeNotificationEnvelope(batch.Envelope)
	parsed, ok := protocol.ParseNotificationEnvelope(encoded)
	if !ok || len(parsed.Items) != 7 {
		t.Fatalf("round-trip failed: ok=%v parsed=%+v", ok, parsed)
	}
	if !llm.IsTrailingSyntheticNotification([]llm.ChatMessage{{Role: "user", Content: batch.Content, RecordData: encoded}}) {
		t.Fatal("IsTrailingSyntheticNotification should recognize unified notification messages")
	}
}

func TestRewriteSyntheticPairsForLLM_CoalescesNotificationsPreservesCompaction(t *testing.T) {
	// 1) Verbatim compaction prefix: [system, user, user(instruction)] — NEITHER
	// is a notification, so RewriteSyntheticPairsForLLM must keep them separate!
	compaction := []llm.ChatMessage{
		llm.NewSystemMessage("sys"),
		llm.NewUserMessage("task"),
		llm.NewUserMessage("Output ONLY summary"),
	}
	gotComp := llm.RewriteSyntheticPairsForLLM(compaction)
	if len(gotComp) != 3 {
		t.Fatalf("verbatim compaction messages were unexpectedly coalesced: len=%d", len(gotComp))
	}

	// 2) Adjacent notification user messages MUST coalesce for strict alternation.
	n1 := llm.NewUserMessage(`<task-notification type="cron" id="c1">job 1</task-notification>`)
	n1.RecordData = protocol.EncodeNotificationEnvelope(protocol.NewNotificationEnvelope(protocol.NotificationItem{Kind: protocol.NotifyCron, Message: "job 1"}))
	n2 := llm.NewUserMessage(`<task-notification type="bg_task" id="b1">job 2</task-notification>`)
	n2.RecordData = protocol.EncodeNotificationEnvelope(protocol.NewNotificationEnvelope(protocol.NotificationItem{Kind: protocol.NotifyBgTask, Task: "job 2"}))
	gotNotif := llm.RewriteSyntheticPairsForLLM([]llm.ChatMessage{
		llm.NewSystemMessage("sys"),
		n1,
		n2,
	})
	if len(gotNotif) != 2 {
		t.Fatalf("consecutive notification user messages should coalesce to 1 user msg, got len=%d", len(gotNotif))
	}
	if !strings.Contains(gotNotif[1].Content, "job 1") || !strings.Contains(gotNotif[1].Content, "job 2") {
		t.Fatalf("coalesced content lost payload: %q", gotNotif[1].Content)
	}
}
