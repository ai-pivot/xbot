package agent

import (
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"xbot/bus"
	"xbot/session"
)

func TestRecoverPendingMailbox_PersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "main.db")

	mt1, err := session.NewMultiTenant(dbPath)
	if err != nil {
		t.Fatalf("open mt1: %v", err)
	}
	ag1 := &Agent{multiSession: mt1, bus: bus.NewMessageBus()}
	ss := &bgSessionState{notifyCh: make(chan struct{}, 1)}
	ss.busy.Store(true)
	ag1.bgSessionStates.Store(qualifyChatID("web", "web-4"), ss)

	delivered := ag1.DeliverStructuredMessage(&StructuredQueueItem{
		ID:            "mb-restart-1",
		Channel:       "web",
		ChatID:        "web-4",
		SenderID:      "sub-1",
		Kind:          "report",
		CorrelationID: "corr-restart-1",
		Priority:      StructuredPriorityHigh,
		Content:       "report across restart",
	})
	if !delivered {
		t.Fatal("DeliverStructuredMessage returned false while busy")
	}
	if got := ag1.StructuredQueueLen("web", "web-4"); got != 1 {
		t.Fatalf("queued len = %d, want 1", got)
	}
	dests, err := mt1.Store().Mailbox().ListPendingMailboxDestinations()
	if err != nil {
		t.Fatalf("ListPendingMailboxDestinations before close: %v", err)
	}
	if len(dests) != 1 || dests[0].Channel != "web" || dests[0].ChatID != "web-4" {
		t.Fatalf("pending destinations before close = %+v, want [{web web-4}]", dests)
	}
	if err := mt1.Close(); err != nil {
		t.Fatalf("close mt1: %v", err)
	}

	mt2, err := session.NewMultiTenant(dbPath)
	if err != nil {
		t.Fatalf("open mt2: %v", err)
	}
	defer func() { _ = mt2.Close() }()
	ag2 := &Agent{multiSession: mt2, bus: bus.NewMessageBus()}
	if err := ag2.ReconcileInteractiveAgentsOnStartup(); err != nil {
		t.Fatalf("ReconcileInteractiveAgentsOnStartup: %v", err)
	}

	msgs := drainBusInbound(ag2.bus)
	if len(msgs) != 1 {
		t.Fatalf("recovered inbound count = %d, want 1", len(msgs))
	}
	if msgs[0].Channel != "web" || msgs[0].ChatID != "web-4" || msgs[0].SenderID != "sub-1" {
		t.Fatalf("recovered inbound = %+v", msgs[0])
	}
	if msgs[0].Content != "report across restart" {
		t.Fatalf("recovered content = %q, want %q", msgs[0].Content, "report across restart")
	}
	mbIDStr := msgs[0].Metadata["mailbox_id"]
	mbID, err := strconv.ParseInt(mbIDStr, 10, 64)
	if err != nil || mbID <= 0 {
		t.Fatalf("expected deferred mailbox_id metadata for at-least-once ACK, got %q (err=%v)", mbIDStr, err)
	}
	// Before processMessage durably persists the user message, the mailbox row
	// must remain pending (true at-least-once: survives a second crash).
	destsBeforeAck, err := mt2.Store().Mailbox().ListPendingMailboxDestinations()
	if err != nil {
		t.Fatalf("ListPendingMailboxDestinations before ACK: %v", err)
	}
	if len(destsBeforeAck) != 1 {
		t.Fatalf("pending destinations before durable commit ACK = %+v, want 1", destsBeforeAck)
	}
	// Once processMessage commits the user message and calls ackMailboxIDs, the
	// mailbox row is cleared.
	ag2.ackMailboxIDs(mbID)
	destsAfter, err := mt2.Store().Mailbox().ListPendingMailboxDestinations()
	if err != nil {
		t.Fatalf("ListPendingMailboxDestinations after ACK: %v", err)
	}
	if len(destsAfter) != 0 {
		t.Fatalf("pending destinations after ACK = %+v, want empty (acked)", destsAfter)
	}
}

func TestDeliveryMu_BusyToIdleTransitionNeverStrandsQueuedItem(t *testing.T) {
	mt, _ := newAgentHistorySession(t)
	ag := &Agent{multiSession: mt, bus: bus.NewMessageBus()}

	const trials = 40
	for i := 0; i < trials; i++ {
		chatID := fmt.Sprintf("web-%d", i)
		key := qualifyChatID("web", chatID)
		ss := &bgSessionState{notifyCh: make(chan struct{}, 1)}
		ss.busy.Store(true)
		ag.bgSessionStates.Store(key, ss)

		var wg sync.WaitGroup
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			ag.DeliverStructuredMessage(&StructuredQueueItem{
				ID:       fmt.Sprintf("toctou-%d", idx),
				Channel:  "web",
				ChatID:   chatID,
				SenderID: "agent-a",
				Kind:     "report",
				Priority: StructuredPriorityHigh,
				Content:  fmt.Sprintf("payload-%d", idx),
			})
		}(i)
		go func() {
			defer wg.Done()
			ag.markSessionIdleAndDrainQueue(ss, key, true)
		}()
		wg.Wait()

		if got := ag.StructuredQueueLen("web", chatID); got != 0 {
			t.Fatalf("trial %d: stranded %d items in StructuredQueue after idle transition", i, got)
		}
	}

	msgs := drainBusInbound(ag.bus)
	if len(msgs) != trials {
		t.Fatalf("delivered inbound messages = %d, want %d (no dropped or double deliveries)", len(msgs), trials)
	}
}
