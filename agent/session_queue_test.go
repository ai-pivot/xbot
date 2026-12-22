package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"xbot/bus"
	"xbot/llm"
	"xbot/protocol"
	"xbot/tools"
)

// ─── Shadow queue unit tests ───

func TestQueueShadow_FIFOAppendDequeue(t *testing.T) {
	ss := &bgSessionState{}
	ss.queueAppend(queuedEntry{MsgID: "m1", TurnID: 1, Source: "user"})
	ss.queueAppend(queuedEntry{MsgID: "m2", TurnID: 2, Source: "notification"})
	ss.queueAppend(queuedEntry{MsgID: "m3", TurnID: 3, Source: "user"})

	snap := ss.queueSnapshot()
	if len(snap) != 3 {
		t.Fatalf("snapshot len=%d, want 3", len(snap))
	}
	// FIFO: snapshot order mirrors msgCh order exactly.
	for i, want := range []string{"m1", "m2", "m3"} {
		if snap[i].MsgID != want {
			t.Fatalf("snapshot[%d]=%s, want %s", i, snap[i].MsgID, want)
		}
	}

	// Dequeue in order — each returns cancelled=false.
	for _, want := range []string{"m1", "m2", "m3"} {
		if cancelled := ss.queueDequeue(want); cancelled {
			t.Fatalf("dequeue(%s) cancelled=true, want false", want)
		}
	}
	if got := ss.queueSnapshot(); len(got) != 0 {
		t.Fatalf("snapshot after full dequeue len=%d, want 0", len(got))
	}
	// Dequeue on empty queue is a shadow miss — returns false (process normally).
	if cancelled := ss.queueDequeue("unknown"); cancelled {
		t.Fatal("dequeue on empty queue returned cancelled=true")
	}
}

func TestQueueShadow_CancelSkipsDequeue(t *testing.T) {
	ss := &bgSessionState{}
	ss.queueAppend(queuedEntry{MsgID: "m1", TurnID: 1})
	ss.queueAppend(queuedEntry{MsgID: "m2", TurnID: 2})

	if !ss.queueMarkCancelled("m1") {
		t.Fatal("queueMarkCancelled(m1) = false, want true")
	}
	// Double-cancel is rejected (already cancelled).
	if ss.queueMarkCancelled("m1") {
		t.Fatal("double queueMarkCancelled(m1) = true, want false")
	}
	// Cancel of an unknown message is rejected.
	if ss.queueMarkCancelled("nope") {
		t.Fatal("queueMarkCancelled(unknown) = true, want false")
	}

	// Cancelled items are hidden from the snapshot (tray disappears immediately).
	snap := ss.queueSnapshot()
	if len(snap) != 1 || snap[0].MsgID != "m2" {
		t.Fatalf("snapshot after cancel=%+v, want only m2", snap)
	}

	// Dequeue of the cancelled head reports cancelled=true (chatProcessLoop skips it).
	if cancelled := ss.queueDequeue("m1"); !cancelled {
		t.Fatal("dequeue(m1) cancelled=false, want true")
	}
	// Dequeue of the next item proceeds normally.
	if cancelled := ss.queueDequeue("m2"); cancelled {
		t.Fatal("dequeue(m2) cancelled=true, want false")
	}
}

func TestQueuedEntrySourceClassification(t *testing.T) {
	cases := []struct {
		name     string
		metadata map[string]string
		content  string
		want     string
	}{
		{"notification", map[string]string{bgNotificationMetadataKey: "true"}, "bg task done", "notification"},
		{"answer", map[string]string{"ask_user_answered": "true"}, "yes", "answer"},
		{"resume", map[string]string{"resume_turn": "true"}, "", "resume"},
		{"command", nil, "/new", "command"},
		{"user", nil, "hello", "user"},
	}
	for _, tc := range cases {
		got := queuedEntrySource(bus.InboundMessage{Metadata: tc.metadata, Content: tc.content})
		if got != tc.want {
			t.Errorf("%s: queuedEntrySource=%q, want %q", tc.name, got, tc.want)
		}
	}
}

func newQueuedEntryPreview(runes int) string {
	return strings.Repeat("x", runes)
}

func TestQueuedEntryPreviewTruncates(t *testing.T) {
	e := newQueuedEntry(bus.InboundMessage{RequestID: "r1", Content: newQueuedEntryPreview(200)}, 7)
	got := []rune(e.Preview)
	if len(got) != queuePreviewRunes+1 { // +1 for the ellipsis rune
		t.Fatalf("preview runes=%d, want %d (+ellipsis)", len(got), queuePreviewRunes)
	}
	if !strings.HasSuffix(e.Preview, "…") {
		t.Fatalf("preview missing ellipsis: %q", e.Preview)
	}
	if e.TurnID != 7 || e.MsgID != "r1" {
		t.Fatalf("entry=%+v", e)
	}
}

// ─── Agent-level queue API tests ───

func TestCancelQueuedMessage(t *testing.T) {
	chatKey := "cli:queue-cancel"
	ss := &bgSessionState{notifyCh: make(chan struct{}, 1)}
	a := &Agent{}
	a.bgSessionStates.Store(chatKey, ss)
	defer a.bgSessionStates.Delete(chatKey)

	ss.queueAppend(queuedEntry{MsgID: "req-1", TurnID: 1, Source: "user"})
	ss.queueAppend(queuedEntry{MsgID: "req-2", TurnID: 2, Source: "user"})

	if !a.CancelQueuedMessage("cli", "queue-cancel", "req-1") {
		t.Fatal("CancelQueuedMessage(req-1) = false, want true")
	}
	// Already cancelled → false (idempotent rejection).
	if a.CancelQueuedMessage("cli", "queue-cancel", "req-1") {
		t.Fatal("double CancelQueuedMessage = true, want false")
	}
	// Unknown message → false.
	if a.CancelQueuedMessage("cli", "queue-cancel", "nope") {
		t.Fatal("CancelQueuedMessage(unknown) = true, want false")
	}
	// Unknown session → false (no panic).
	if a.CancelQueuedMessage("cli", "no-such-chat", "req-1") {
		t.Fatal("CancelQueuedMessage(unknown session) = true, want false")
	}
	// Snapshot API hides the cancelled item.
	items := a.QueueSnapshotFor("cli", "queue-cancel")
	if len(items) != 1 || items[0].MsgID != "req-2" || items[0].TurnID != 2 {
		t.Fatalf("snapshot=%+v, want only req-2", items)
	}
	// Dequeue skips the cancelled message.
	if cancelled := ss.queueDequeue("req-1"); !cancelled {
		t.Fatal("dequeue(req-1) cancelled=false, want true")
	}
}

func TestQueueSnapshotForUnknownSession(t *testing.T) {
	a := &Agent{}
	if items := a.QueueSnapshotFor("cli", "unknown"); items != nil {
		t.Fatalf("snapshot for unknown session=%+v, want nil", items)
	}
}

// ─── ⚡ User interrupt injection tests ───

func TestInjectUserInterrupt_BusyRoutesThroughAsyncPipeline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr := tools.NewBackgroundTaskManager()
	a := &Agent{agentCtx: ctx}
	a.bgTaskMgr.Store(mgr)

	chatKey := "cli:interrupt-busy"
	ss := &bgSessionState{notifyCh: make(chan struct{}, 1)}
	ss.busy.Store(true)
	a.bgSessionStates.Store(chatKey, ss)
	defer a.bgSessionStates.Delete(chatKey)

	if !a.InjectUserInterrupt("cli", "interrupt-busy", "user-1", "先别停，顺便看看 X") {
		t.Fatal("InjectUserInterrupt(busy) = false, want true (routed for injection)")
	}
	// SendAsyncMessage publishes to mgr.NotifyCh — bgNotifyLoop (not running in
	// this test) is what buffers it into bgRunPending. Assert directly at the
	// channel boundary.
	select {
	case notif := <-mgr.NotifyCh:
		async, ok := notif.(*tools.AsyncMessageNotification)
		if !ok {
			t.Fatalf("notif type=%T, want *AsyncMessageNotification", notif)
		}
		if async.Source != tools.AsyncSourceUserInterrupt {
			t.Fatalf("source=%q, want %q", async.Source, tools.AsyncSourceUserInterrupt)
		}
		if async.SessionKey() != chatKey {
			t.Fatalf("key=%q, want %q", async.SessionKey(), chatKey)
		}
		if async.Content != "先别停，顺便看看 X" || async.SenderID() != "user-1" {
			t.Fatalf("notif=%+v", async)
		}
	default:
		t.Fatal("InjectUserInterrupt did not publish to NotifyCh (busy path must route through the async pipeline)")
	}
}

func TestInjectUserInterrupt_IdleDegradesToNormalMessage(t *testing.T) {
	a := &Agent{agentCtx: context.Background(), bus: bus.NewMessageBus()}
	mgr := tools.NewBackgroundTaskManager()
	a.bgTaskMgr.Store(mgr)

	// No registered session state (idle) — or busy=false.
	chatKey := "cli:interrupt-idle"
	ss := &bgSessionState{notifyCh: make(chan struct{}, 1)}
	a.bgSessionStates.Store(chatKey, ss)
	defer a.bgSessionStates.Delete(chatKey)

	if a.InjectUserInterrupt("cli", "interrupt-idle", "user-1", "plain message") {
		t.Fatal("InjectUserInterrupt(idle) = true, want false (degraded to normal send)")
	}
	// CR#1 (double-send fix): the idle branch MUST NOT inject the message itself —
	// the caller (web_inbound) falls through to its own normal dispatch path, and
	// doing both would process the same message twice (two turns, two replies).
	// Assert the bus stayed silent; the degrade is the caller's contract.
	select {
	case msg := <-a.bus.Inbound:
		t.Fatalf("idle branch must NOT self-inject (double-send); got %+v", msg)
	default:
	}
}

// ─── Run drain tests: user_interrupt + async_message (busy-drop fix) ───

func TestDrainAndInjectBgNotifications_UserInterrupt(t *testing.T) {
	_, sess := newAgentHistorySession(t)
	a := &Agent{}
	chatKey := "test:interrupt-drain"
	ss := &bgSessionState{notifyCh: make(chan struct{}, 1)}
	a.bgSessionStates.Store(chatKey, ss)
	defer a.bgSessionStates.Delete(chatKey)

	a.enqueueBgNotifications([]tools.BgNotification{
		&tools.AsyncMessageNotification{Key: chatKey, Sid: "u1", Content: "插话内容", Source: tools.AsyncSourceUserInterrupt},
	})

	state := &runState{
		cfg: RunConfig{
			Session:                    sess,
			DrainBgNotifications:       a.wireBgNotificationDrain(chatKey),
			AcknowledgeBgNotifications: a.wireBgNotificationAcknowledge(chatKey),
		},
		persistence: NewPersistenceBridge(sess, 0),
	}
	if consumed := state.drainAndInjectBgNotifications(context.Background(), 1); consumed != 1 {
		t.Fatalf("consumed=%d, want 1", consumed)
	}
	if state.persistenceErr != nil {
		t.Fatal(state.persistenceErr)
	}
	// Unified notification architecture: the interject is injected as a clean
	// user-role <user-interject> message with a structured NotificationEnvelope
	// in RecordData (no fake synthetic tool pair, and NOT silently dropped).
	var interjectMsg *llm.ChatMessage
	for i := range state.messages {
		if state.messages[i].Role == "user" && strings.Contains(state.messages[i].Content, "<user-interject") {
			interjectMsg = &state.messages[i]
		}
	}
	if interjectMsg == nil {
		t.Fatalf("no <user-interject> user message injected, messages=%+v", state.messages)
	}
	if !strings.Contains(interjectMsg.Content, "插话内容") {
		t.Fatalf("interject content=%q, want 插话内容", interjectMsg.Content)
	}
	if env, ok := protocol.ParseNotificationEnvelope(interjectMsg.RecordData); !ok || len(env.Items) != 1 || env.Items[0].Kind != protocol.NotifyUserInterrupt {
		t.Fatalf("interject RecordData=%q, want NotificationEnvelope with kind=interrupt", interjectMsg.RecordData)
	}
	// Acknowledged — nothing left pending.
	if pending := a.pendingBgNotifications(chatKey); len(pending) != 0 {
		t.Fatalf("pending after drain=%d, want 0", len(pending))
	}
}

// TestDrainAndInjectBgNotifications_AsyncMessageNotDropped is the regression
// test for the long-standing busy-drop bug: AsyncMessageNotification (peer
// messages, webhook events) had NO case in the Run drain switch — the message
// was consumed (acknowledged) and silently dropped.
func TestDrainAndInjectBgNotifications_AsyncMessageNotDropped(t *testing.T) {
	_, sess := newAgentHistorySession(t)
	a := &Agent{}
	chatKey := "test:async-drain"
	ss := &bgSessionState{notifyCh: make(chan struct{}, 1)}
	a.bgSessionStates.Store(chatKey, ss)
	defer a.bgSessionStates.Delete(chatKey)

	a.enqueueBgNotifications([]tools.BgNotification{
		&tools.AsyncMessageNotification{Key: chatKey, Sid: "peer", Content: "peer message body", Source: tools.AsyncSourcePeer},
	})

	state := &runState{
		cfg: RunConfig{
			Session:                    sess,
			DrainBgNotifications:       a.wireBgNotificationDrain(chatKey),
			AcknowledgeBgNotifications: a.wireBgNotificationAcknowledge(chatKey),
		},
		persistence: NewPersistenceBridge(sess, 0),
	}
	if consumed := state.drainAndInjectBgNotifications(context.Background(), 1); consumed != 1 {
		t.Fatalf("consumed=%d, want 1", consumed)
	}
	if state.persistenceErr != nil {
		t.Fatal(state.persistenceErr)
	}
	var found bool
	for _, m := range state.messages {
		if m.Role == "user" && strings.Contains(m.Content, `<task-notification type="async"`) && strings.Contains(m.Content, "peer message body") {
			if env, ok := protocol.ParseNotificationEnvelope(m.RecordData); ok && len(env.Items) == 1 && env.Items[0].Kind == protocol.NotifyAsyncMessage {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("async notification user message missing (message was dropped!), messages=%+v", state.messages)
	}
}

// ─── Reorder (Staging Tray drag-and-drop) ───

func TestQueueShadow_Reorder(t *testing.T) {
	ss := &bgSessionState{}
	for _, id := range []string{"m1", "m2", "m3", "m4"} {
		ss.queueAppend(queuedEntry{MsgID: id})
	}

	// Listed ids are ordered exactly as given; unlisted ids keep their relative
	// order after them (never dropped, never duplicated).
	order := ss.queueReorder([]string{"m3", "m1"})
	want := []string{"m3", "m1", "m2", "m4"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("queueReorder order=%v, want %v", order, want)
	}

	snap := ss.queueSnapshot()
	if len(snap) != 4 {
		t.Fatalf("snapshot len=%d, want 4 (reorder must not drop entries)", len(snap))
	}
	for i, w := range want {
		if snap[i].MsgID != w {
			t.Fatalf("snapshot[%d]=%s, want %s", i, snap[i].MsgID, w)
		}
	}

	// Unknown ids are ignored; an empty id list is a no-op.
	if got := ss.queueReorder([]string{"nope"}); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("reorder with unknown id changed order: %v", got)
	}
	// Empty ids (notifications without a request id) are never ranked.
	ss.queueAppend(queuedEntry{MsgID: ""})
	if got := ss.queueReorder([]string{"m2", ""}); strings.Join(got, ",") != "m2,m3,m1,m4," {
		t.Fatalf("empty-id entry must keep arrival order, got %v", got)
	}
}

func TestReorderChannel_MirrorsOrder(t *testing.T) {
	ch := make(chan bus.InboundMessage, 8)
	for _, id := range []string{"m1", "m2", "m3"} {
		ch <- bus.InboundMessage{RequestID: id, Content: "c-" + id}
	}

	if n := reorderChannel(ch, []string{"m3", "m1", "m2"}); n != 3 {
		t.Fatalf("reorderChannel drained %d, want 3", n)
	}
	// The channel now yields the requested order — this is the real delivery
	// order chatProcessLoop consumes.
	for _, want := range []string{"m3", "m1", "m2"} {
		got := <-ch
		if got.RequestID != want {
			t.Fatalf("channel head=%s, want %s", got.RequestID, want)
		}
	}
	if len(ch) != 0 {
		t.Fatalf("channel should be empty, len=%d", len(ch))
	}
}

func TestReorderQueue_Agent(t *testing.T) {
	chatKey := "cli:queue-reorder"
	ss := &bgSessionState{notifyCh: make(chan struct{}, 1)}
	ss.msgCh = make(chan bus.InboundMessage, 8)
	a := &Agent{}
	a.bgSessionStates.Store(chatKey, ss)
	defer a.bgSessionStates.Delete(chatKey)

	for _, id := range []string{"r1", "r2", "r3"} {
		ss.queueAppend(queuedEntry{MsgID: id})
		ss.msgCh <- bus.InboundMessage{RequestID: id}
	}

	if !a.ReorderQueue("cli", "queue-reorder", []string{"r3", "r1", "r2"}) {
		t.Fatal("ReorderQueue returned false, want true")
	}
	items := a.QueueSnapshotFor("cli", "queue-reorder")
	for i, want := range []string{"r3", "r1", "r2"} {
		if items[i].MsgID != want {
			t.Fatalf("snapshot[%d]=%s, want %s", i, items[i].MsgID, want)
		}
	}
	for _, want := range []string{"r3", "r1", "r2"} {
		got := <-ss.msgCh
		if got.RequestID != want {
			t.Fatalf("delivery head=%s, want %s (queue order must reach msgCh)", got.RequestID, want)
		}
	}

	// A no-op reorder (same order) reports false and does not broadcast.
	if a.ReorderQueue("cli", "queue-reorder", []string{"r3", "r1", "r2"}) {
		t.Fatal("ReorderQueue on unchanged order = true, want false")
	}
	// Unknown session / empty queue → false, no panic.
	if a.ReorderQueue("cli", "no-such-chat", []string{"r1"}) {
		t.Fatal("ReorderQueue(unknown session) = true, want false")
	}
}

// 投递在途（producer 处于 queueAppend 与 channel send 完成之间）时，条目已在
// shadow queue（客户端已看到）但不在 msgCh —— 此时排空投影会漏掉它，投影出的
// 执行顺序与显示顺序不一致。守卫：等待有界时间，仍在途则拒绝（不投影、不广播、
// 不动顺序），宁可不做也不谎报。
func TestReorderQueue_RefusesWhileAdmitInFlight(t *testing.T) {
	chatKey := "cli:queue-inflight"
	ss := &bgSessionState{notifyCh: make(chan struct{}, 1)}
	ss.msgCh = make(chan bus.InboundMessage, 8)
	a := &Agent{}
	a.bgSessionStates.Store(chatKey, ss)
	defer a.bgSessionStates.Delete(chatKey)

	for _, id := range []string{"r1", "r2"} {
		ss.queueAppend(queuedEntry{MsgID: id})
		ss.msgCh <- bus.InboundMessage{RequestID: id}
	}
	// Producer sits between queueAppend and its send: shadow shows r3, channel
	// does not hold it yet (the saturated-channel case).
	ss.queueAppend(queuedEntry{MsgID: "r3"})
	ss.inflightAdmits.Add(1)

	start := time.Now()
	if a.ReorderQueue("cli", "queue-inflight", []string{"r3", "r1", "r2"}) {
		t.Fatal("ReorderQueue = true while an admit is in flight, want false")
	}
	if elapsed := time.Since(start); elapsed < queueReorderAdmitWait {
		t.Fatalf("waited %v, want >= bounded admit wait %v", elapsed, queueReorderAdmitWait)
	}

	// A refused reorder must not mutate the shadow order nor touch msgCh.
	items := a.QueueSnapshotFor("cli", "queue-inflight")
	for i, want := range []string{"r1", "r2", "r3"} {
		if items[i].MsgID != want {
			t.Fatalf("snapshot[%d]=%s, want %s（拒绝时不得改顺序）", i, items[i].MsgID, want)
		}
	}
	if got := len(ss.msgCh); got != 2 {
		t.Fatalf("msgCh len=%d, want 2（拒绝时不得动投递通道）", got)
	}

	// Once the admit lands the same reorder succeeds and is projected.
	ss.inflightAdmits.Add(-1)
	ss.msgCh <- bus.InboundMessage{RequestID: "r3"}
	if !a.ReorderQueue("cli", "queue-inflight", []string{"r3", "r1", "r2"}) {
		t.Fatal("ReorderQueue = false after the admit landed, want true")
	}
	for _, want := range []string{"r3", "r1", "r2"} {
		if got := <-ss.msgCh; got.RequestID != want {
			t.Fatalf("delivery head=%s, want %s", got.RequestID, want)
		}
	}
}
