package protocol

import "testing"

func TestNotificationEnvelope_EncodeParseAndIsolation(t *testing.T) {
	code := 0
	env := NewNotificationEnvelope(
		NotificationItem{
			Kind:      NotifyBgTask,
			ID:        "bg_1",
			Title:     "后台任务完成",
			Task:      "go test -race ./...",
			Status:    "completed",
			ExitCode:  &code,
			ElapsedMS: 18400,
			Output:    "PASS",
		},
		NotificationItem{
			Kind:      NotifySubAgent,
			ID:        "bgsub_researcher_1",
			Role:      "researcher",
			Instance:  "1",
			Status:    "completed",
			ElapsedMS: 12600,
			Message:   "summary ready",
		},
	)
	raw := EncodeNotificationEnvelope(env)
	if raw == "" {
		t.Fatalf("expected non-empty encoded envelope")
	}

	got, ok := ParseNotificationEnvelope(raw)
	if !ok || got == nil {
		t.Fatalf("ParseNotificationEnvelope failed for %q", raw)
	}
	if got.Schema != NotificationSchema || len(got.Items) != 2 {
		t.Fatalf("unexpected parsed envelope: %+v", got)
	}
	if got.Items[0].ExitCode == nil || *got.Items[0].ExitCode != 0 || got.Items[1].Role != "researcher" {
		t.Fatalf("fields lost across round-trip: %+v", got.Items)
	}

	// Must ignore unrelated record_data JSON (e.g. group message envelope).
	if _, ok := ParseNotificationEnvelope(`{"kind":"group","to":"all"}`); ok {
		t.Fatalf("group record_data must not parse as NotificationEnvelope")
	}
	if _, ok := ParseNotificationEnvelope(""); ok {
		t.Fatalf("empty string must not parse as NotificationEnvelope")
	}
}

func TestBuildAskAnswerNotification_RoundTrip(t *testing.T) {
	card := &AskCard{
		ID:    "ask_123",
		Title: "v4 已就绪，但 E2B worker FD 耗尽",
		Mode:  "single",
		Options: []AskOption{
			{ID: "opt_docker", Label: "先用 docker 后端跑一版 v4 评测"},
			{ID: "opt_wait", Label: "等待 E2B 恢复"},
		},
		Status: "answered",
		Answer: &AskAnswer{
			SelectedIDs: []string{"opt_docker"},
			FreeText:    "顺便保留日志",
			Action:      "confirm",
		},
	}

	env := BuildAskAnswerNotification(card)
	if env == nil || len(env.Items) != 1 {
		t.Fatalf("expected 1-item envelope, got %+v", env)
	}
	raw := EncodeNotificationEnvelope(env)
	got, ok := ParseNotificationEnvelope(raw)
	if !ok || got == nil || len(got.Items) != 1 {
		t.Fatalf("round-trip failed: ok=%v got=%+v", ok, got)
	}
	it := got.Items[0]
	if it.Kind != NotifyAskAnswer || it.ID != "ask_123" || it.Mode != "single" || it.Status != "answered" {
		t.Fatalf("unexpected item metadata: %+v", it)
	}
	if len(it.Selected) != 1 || it.Selected[0] != "先用 docker 后端跑一版 v4 评测" {
		t.Fatalf("expected resolved option label, got %+v", it.Selected)
	}
	if it.Note != "顺便保留日志" {
		t.Fatalf("expected note preserved, got %q", it.Note)
	}

	// Confirm-only card (no selected options, no note) sets status="confirmed".
	confirmEnv := BuildAskAnswerNotification(&AskCard{
		ID:     "ask_confirm",
		Title:  "确认重启服务",
		Mode:   "confirm",
		Status: "answered",
		Answer: &AskAnswer{Action: "confirm"},
	})
	if confirmEnv == nil || len(confirmEnv.Items) != 1 || confirmEnv.Items[0].Status != "confirmed" {
		t.Fatalf("expected confirm-only status=confirmed, got %+v", confirmEnv)
	}
}
