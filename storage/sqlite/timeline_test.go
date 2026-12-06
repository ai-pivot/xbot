package sqlite

import (
	"testing"

	"xbot/llm"
)

func TestTimelineStore_AppendPaginateCatchUpAndBackfill(t *testing.T) {
	db, svc, tenantID := newHistoryTestService(t)

	// 1. Live write ordering across user -> iter 1 -> compaction -> iter 2 -> reply -> command.
	u1ID, err := svc.AppendMessage(tenantID, llm.ChatMessage{Role: "user", Content: "start task", TurnID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.AppendIterationHistory(tenantID, 0, 1, IterationRecord{
		Iteration: 1,
		Content:   "step 1 thinking",
		Reasoning: "deep thought",
		Tools:     `[{"name":"Read","output":"ok"}]`,
		Tokens:    42,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AppendContextSnapshotAt(tenantID, HistoryRecordCompress, 1, 1, []llm.ChatMessage{
		{ID: u1ID, Role: "user", Content: "start task", TurnID: 1},
		{Role: "user", Content: "[Compacted context]\n\nsummary 1"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.AppendIterationHistory(tenantID, 0, 1, IterationRecord{
		Iteration: 2,
		Content:   "step 2",
		Tools:     `[]`,
	}); err != nil {
		t.Fatal(err)
	}
	okTool, err := svc.AppendIterationTool(tenantID, 1, 2, `{"name":"Notify","output":"sent"}`)
	if err != nil || !okTool {
		t.Fatalf("AppendIterationTool: ok=%v err=%v", okTool, err)
	}
	if _, err := svc.AppendMessage(tenantID, llm.ChatMessage{Role: "assistant", Content: "final answer", TurnID: 1, Iteration: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AppendCommandMessage(tenantID, "user", "!status"); err != nil {
		t.Fatal(err)
	}

	// Paginate backwards 3 at a time -> 6 total blocks.
	p1, hasMore, headSeq, err := svc.GetTimelineBefore(tenantID, 0, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !hasMore || len(p1) != 3 || headSeq != p1[2].Seq {
		t.Fatalf("page1 = (len=%d hasMore=%v headSeq=%d), want len=3 hasMore=true", len(p1), hasMore, headSeq)
	}
	p2, hasMore2, _, err := svc.GetTimelineBefore(tenantID, p1[0].Seq, 3)
	if err != nil {
		t.Fatal(err)
	}
	if hasMore2 || len(p2) != 3 {
		t.Fatalf("page2 = (len=%d hasMore=%v), want len=3 hasMore=false", len(p2), hasMore2)
	}

	all := append(p2, p1...)
	wantKinds := []TimelineBlockKind{
		TimelineBlockUser,
		TimelineBlockAssistantIter,
		TimelineBlockCompaction,
		TimelineBlockAssistantIter,
		TimelineBlockAssistantReply,
		TimelineBlockCommand,
	}
	for i, wk := range wantKinds {
		if all[i].BlockKind != wk {
			t.Fatalf("block[%d].BlockKind = %q, want %q", i, all[i].BlockKind, wk)
		}
	}

	// Detail lookup on iter 2 must contain synced AppendIterationTool payload.
	detail, found, err := svc.GetTimelineDetail(tenantID, all[3].Seq)
	if err != nil || !found {
		t.Fatalf("GetTimelineDetail: found=%v err=%v", found, err)
	}
	if detail.DetailJSON == "" || detail.TurnID != 1 || detail.Iteration != 2 {
		t.Fatalf("unexpected detail block: %+v", detail)
	}

	// Catch-up after seq[2] returns the trailing 3 blocks in ascending order.
	after, afterMore, _, err := svc.GetTimelineAfter(tenantID, all[2].Seq, 10)
	if err != nil {
		t.Fatal(err)
	}
	if afterMore || len(after) != 3 || after[0].Seq != all[3].Seq || after[2].Seq != all[5].Seq {
		t.Fatalf("GetTimelineAfter unexpected: len=%d more=%v blocks=%+v", len(after), afterMore, after)
	}

	// Rewind to u1ID removes all timeline blocks for turn 1 (plus later history_ids).
	u2ID, err := svc.AppendMessage(tenantID, llm.ChatMessage{Role: "user", Content: "turn 2", TurnID: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := svc.RewindToHistoryID(tenantID, u2ID); err != nil {
		t.Fatalf("RewindToHistoryID: %v", err)
	}
	afterRewind, _, _, err := svc.GetTimelineBefore(tenantID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterRewind) != 6 {
		t.Fatalf("after rewind expected 6 blocks, got %d", len(afterRewind))
	}

	// 2. Simulate pre-v81 legacy rows (session_timeline empty) -> lazy backfill reconstructs causal order.
	if _, err := db.Conn().Exec(`DELETE FROM session_timeline WHERE tenant_id = ?`, tenantID); err != nil {
		t.Fatal(err)
	}
	backfilled, bfMore, _, err := svc.GetTimelineBefore(tenantID, 0, 20)
	if err != nil {
		t.Fatalf("GetTimelineBefore backfill: %v", err)
	}
	if bfMore || len(backfilled) != len(wantKinds) {
		t.Fatalf("backfilled len=%d more=%v, want %d", len(backfilled), bfMore, len(wantKinds))
	}
	for i, wk := range wantKinds {
		if backfilled[i].BlockKind != wk {
			t.Fatalf("backfilled[%d].BlockKind = %q, want %q", i, backfilled[i].BlockKind, wk)
		}
	}
}
