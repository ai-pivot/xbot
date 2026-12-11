package sqlite

import (
	"testing"
	"time"

	"xbot/llm"
)

func TestGetTurnOutline_ChronologicalAndAssistantPreview(t *testing.T) {
	db := openTestDB(t)
	tenantSvc := NewTenantService(db)
	tenantID, err := tenantSvc.GetOrCreateTenantID("web", "chat-outline")
	if err != nil {
		t.Fatalf("GetOrCreateTenantID: %v", err)
	}
	svc := NewSessionService(db)

	t1 := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 6, 10, 30, 0, 0, time.UTC)
	t3 := time.Date(2026, 12, 7, 11, 15, 0, 0, time.UTC)

	msgs := []llm.ChatMessage{
		{Role: "user", Content: "first question", TurnID: 101, Timestamp: t1},
		{Role: "assistant", Content: "first reply", TurnID: 101, Timestamp: t1.Add(time.Second)},
		{Role: "user", Content: "second question", TurnID: 102, Timestamp: t2},
		{Role: "assistant", Content: "second reply", TurnID: 102, Timestamp: t2.Add(time.Second)},
		{Role: "user", Content: "third question", TurnID: 103, Timestamp: t3},
		{Role: "assistant", Content: "third reply", TurnID: 103, Timestamp: t3.Add(time.Second)},
	}
	for _, m := range msgs {
		if err := svc.AddMessage(tenantID, m); err != nil {
			t.Fatalf("AddMessage(%q): %v", m.Content, err)
		}
	}

	entries, total, err := svc.GetTurnOutline(tenantID, 2)
	if err != nil {
		t.Fatalf("GetTurnOutline: %v", err)
	}
	if total != 3 {
		t.Fatalf("total = %d, want 3", total)
	}
	if len(entries) != 2 {
		t.Fatalf("len(entries) = %d, want 2", len(entries))
	}
	if entries[0].Seq != 2 || entries[0].TurnID != 102 || entries[0].UserText != "second question" || entries[0].AssistantText != "second reply" {
		t.Fatalf("entries[0] = %+v, want seq=2 turn=102 second question/reply", entries[0])
	}
	if entries[1].Seq != 3 || entries[1].TurnID != 103 || entries[1].UserText != "third question" || entries[1].AssistantText != "third reply" {
		t.Fatalf("entries[1] = %+v, want seq=3 turn=103 third question/reply", entries[1])
	}

	// Dynamic cursor pagination: fetch turns strictly older than entries[0].DBID.
	older, total2, hasMore, err := svc.GetTurnOutlineBefore(tenantID, entries[0].DBID, 2)
	if err != nil {
		t.Fatalf("GetTurnOutlineBefore: %v", err)
	}
	if total2 != 3 || hasMore {
		t.Fatalf("older total=%d hasMore=%v, want total=3 hasMore=false", total2, hasMore)
	}
	if len(older) != 1 || older[0].Seq != 1 || older[0].TurnID != 101 || older[0].UserText != "first question" || older[0].AssistantText != "first reply" {
		t.Fatalf("older = %+v, want seq=1 turn=101 first question/reply", older)
	}

	// Window bound jump: 2 messages after first question (msg #1) -> msg #4 (second reply), hasNewer=true.
	boundID, hasNewer, err := svc.ResolveDisplayWindowBoundAfter(tenantID, older[0].DBID, 101, 2)
	if err != nil {
		t.Fatalf("ResolveDisplayWindowBoundAfter: %v", err)
	}
	if !hasNewer || boundID <= older[0].DBID {
		t.Fatalf("boundID=%d hasNewer=%v, want hasNewer=true boundID > %d", boundID, hasNewer, older[0].DBID)
	}
	// When target is near the tail (afterCount=10), returns (0, false).
	boundTail, hasNewerTail, err := svc.ResolveDisplayWindowBoundAfter(tenantID, entries[1].DBID, 103, 10)
	if err != nil {
		t.Fatalf("ResolveDisplayWindowBoundAfter(tail): %v", err)
	}
	if hasNewerTail || boundTail != 0 {
		t.Fatalf("tail boundID=%d hasNewer=%v, want (0, false)", boundTail, hasNewerTail)
	}
}
