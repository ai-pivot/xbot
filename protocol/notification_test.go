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
