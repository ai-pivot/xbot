package sqlite

import (
	"testing"
)

func TestMailboxStore_IdempotentEnqueueClaimAckAndDestinations(t *testing.T) {
	db := openTestDB(t)
	mb := NewMailboxService(db)

	// Enqueue normal + high priority + delayed items, plus duplicate idempotency key.
	id1, created1, err := mb.EnqueueMailbox(MailboxItem{
		Channel:        "agent",
		ChatID:         "web:c1/coder:main",
		SenderID:       "web:c1",
		Kind:           "text",
		CorrelationID:  "corr-1",
		IdempotencyKey: "k-1",
		Priority:       1,
		Content:        "first",
		DeliverAfter:   1000,
	})
	if err != nil || !created1 || id1 <= 0 {
		t.Fatalf("EnqueueMailbox #1: id=%d created=%v err=%v", id1, created1, err)
	}

	idDup, createdDup, err := mb.EnqueueMailbox(MailboxItem{
		Channel:        "agent",
		ChatID:         "web:c1/coder:main",
		IdempotencyKey: "k-1",
		Content:        "duplicate ignored",
	})
	if err != nil || createdDup || idDup != id1 {
		t.Fatalf("EnqueueMailbox duplicate: id=%d want %d, created=%v err=%v", idDup, id1, createdDup, err)
	}

	idHigh, createdHigh, err := mb.EnqueueMailbox(MailboxItem{
		Channel:      "agent",
		ChatID:       "web:c1/coder:main",
		Priority:     10,
		Content:      "urgent",
		DeliverAfter: 1000,
	})
	if err != nil || !createdHigh {
		t.Fatalf("EnqueueMailbox high priority: created=%v err=%v", createdHigh, err)
	}

	idFuture, _, err := mb.EnqueueMailbox(MailboxItem{
		Channel:      "agent",
		ChatID:       "web:c1/coder:main",
		Priority:     99,
		Content:      "future",
		DeliverAfter: 5000,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := mb.EnqueueMailbox(MailboxItem{
		Channel:      "web",
		ChatID:       "c1",
		Content:      "to human",
		DeliverAfter: 2000,
	}); err != nil {
		t.Fatal(err)
	}

	// Claim ready at now=2000 returns idHigh (prio 10) then id1 (prio 1), skipping idFuture.
	ready, err := mb.ClaimReadyMailbox("agent", "web:c1/coder:main", 2000, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(ready) != 2 || ready[0].ID != idHigh || ready[1].ID != id1 {
		t.Fatalf("ClaimReadyMailbox = %+v, want [%d, %d]", ready, idHigh, id1)
	}

	// Ack delivered items.
	if err := mb.AckMailbox([]int64{idHigh, id1}, 2100); err != nil {
		t.Fatal(err)
	}
	readyAfterAck, err := mb.ClaimReadyMailbox("agent", "web:c1/coder:main", 2000, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(readyAfterAck) != 0 {
		t.Fatalf("expected 0 ready items after ack at t=2000, got %+v", readyAfterAck)
	}

	// Pending destinations lists web:c1 (2000) before future agent item (5000).
	dests, err := mb.ListPendingMailboxDestinations()
	if err != nil {
		t.Fatal(err)
	}
	if len(dests) != 2 || dests[0].Channel != "web" || dests[1].ChatID != "web:c1/coder:main" || dests[1].NextDeliverAt != 5000 {
		t.Fatalf("ListPendingMailboxDestinations = %+v", dests)
	}

	// At t=5000 the future item becomes claimable.
	readyFuture, err := mb.ClaimReadyMailbox("agent", "web:c1/coder:main", 5000, 10)
	if err != nil || len(readyFuture) != 1 || readyFuture[0].ID != idFuture {
		t.Fatalf("ClaimReadyMailbox future = %+v, err=%v", readyFuture, err)
	}
}
