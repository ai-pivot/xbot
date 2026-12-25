package agent

import (
	"context"
	"strings"
	"testing"

	"xbot/protocol"
)

// TestUnifiedNotificationPersistsUserRowAndEmitsEvent verifies that mid-turn
// notifications (replacing legacy synthetic tool pairs) persist as a single
// user-role row carrying a NotificationEnvelope in RecordData and emit
// PhaseNotificationInjected without writing fake tools into iteration_history.
func TestUnifiedNotificationPersistsUserRowAndEmitsEvent(t *testing.T) {
	_, sess := newAgentHistorySession(t)
	const turnID = 42
	var emitted []*ProgressEvent
	state := &runState{
		cfg: RunConfig{
			Session: sess,
			TurnID:  turnID,
			ProgressEventHandler: func(ev *ProgressEvent) {
				emitted = append(emitted, ev)
			},
		},
		persistence:        NewPersistenceBridge(sess, 0),
		structuredProgress: &StructuredProgress{TurnID: turnID, Iteration: 1},
	}
	state.snapshotCompletedIteration(1)

	content, env := BuildPreTurnEndNotification(1, "goal unfinished, continue")
	if err := state.injectNotificationMessage(context.Background(), 1, content, env, false); err != nil {
		t.Fatal(err)
	}

	msgs, err := sess.GetMessages()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Role != "user" || !strings.Contains(msgs[0].Content, "goal unfinished, continue") {
		t.Fatalf("persisted notification mismatch: %+v", msgs)
	}
	parsed, ok := protocol.ParseNotificationEnvelope(msgs[0].RecordData)
	if !ok || len(parsed.Items) != 1 || parsed.Items[0].Kind != protocol.NotifyPreTurnEnd {
		t.Fatalf("persisted NotificationEnvelope mismatch: ok=%v parsed=%+v", ok, parsed)
	}
	if len(emitted) != 1 || emitted[0].Structured == nil || emitted[0].Structured.Phase != PhaseNotificationInjected {
		t.Fatalf("expected 1 PhaseNotificationInjected event, got %+v", emitted)
	}
}

// TestHiddenNotificationPersistsToDBWithoutEmittingSSE verifies that hidden
// on-policy notifications (system_reminder / dynamic_context) persist into DB
// with Internal=true and Hidden=true while emitting ZERO SSE events.
func TestHiddenNotificationPersistsToDBWithoutEmittingSSE(t *testing.T) {
	_, sess := newAgentHistorySession(t)
	var emitted []*ProgressEvent
	state := &runState{
		cfg: RunConfig{
			Session: sess,
			TurnID:  7,
			ProgressEventHandler: func(ev *ProgressEvent) {
				emitted = append(emitted, ev)
			},
		},
		persistence:        NewPersistenceBridge(sess, 0),
		structuredProgress: &StructuredProgress{TurnID: 7, Iteration: 1},
	}
	env := BuildSystemReminderNotification(1)
	if err := state.injectNotificationMessage(context.Background(), 1, "<system-reminder>hi</system-reminder>", env, false); err != nil {
		t.Fatal(err)
	}
	if len(emitted) != 0 {
		t.Fatalf("hidden notification must not emit SSE events, got %d", len(emitted))
	}
	msgs, err := sess.GetMessages()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Role != "user" || !msgs[0].Internal {
		t.Fatalf("hidden reminder must persist with Role=user, Internal=true: %+v", msgs)
	}
	parsed, ok := protocol.ParseNotificationEnvelope(msgs[0].RecordData)
	if !ok || !parsed.IsHidden() {
		t.Fatalf("hidden reminder must carry hidden NotificationEnvelope: ok=%v parsed=%+v", ok, parsed)
	}
}
