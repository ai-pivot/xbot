package sqlite

import (
	"fmt"
	"testing"
)

func TestResolveNotice_PreservesNoticeRecordTypeAndCorrelation(t *testing.T) {
	db, svc, tenantID := newHistoryTestService(t)

	// Seed a report notice card and an ask_user notice card on the user's notice stream.
	reportID, created, err := svc.AppendStructuredMessage(tenantID, StructuredMessage{
		ChatID:         "chat1",
		Kind:           StructuredKindReport,
		RecordType:     HistoryRecordNotice,
		CorrelationID:  "corr-report-1",
		IdempotencyKey: "notice-report-1",
		Direction:      "in",
		SenderType:     "agent",
		SenderID:       "agent:web:chat1/worker:main",
		SenderName:     "worker/main",
		Content:        "Deploy finished, approve release?",
	})
	if err != nil || !created {
		t.Fatalf("AppendStructuredMessage(report notice): id=%d created=%v err=%v", reportID, created, err)
	}

	askID, created, err := svc.AppendStructuredMessage(tenantID, StructuredMessage{
		ChatID:         "chat1",
		Kind:           StructuredKindAskUser,
		RecordType:     HistoryRecordNotice,
		CorrelationID:  "corr-ask-1",
		IdempotencyKey: "notice-ask-1",
		Direction:      "in",
		SenderType:     "agent",
		SenderID:       "agent:web:chat1/worker:main",
		SenderName:     "worker/main",
		Content:        "Choose region?",
	})
	if err != nil || !created {
		t.Fatalf("AppendStructuredMessage(ask_user notice): id=%d created=%v err=%v", askID, created, err)
	}

	// 1. ResolveNotice on report notice card must inherit record_type='notice', display_only=1, correlation_id.
	res, err := svc.ResolveNotice(tenantID, "chat1", reportID, NoticeActionApprove, "LGTM", `{"note":"ok"}`, "res-1", "web-u1", "Alice")
	if err != nil {
		t.Fatalf("ResolveNotice: %v", err)
	}
	if !res.Created || res.Written == nil {
		t.Fatalf("ResolveNotice unexpected result: %+v", res)
	}
	if res.Written.CorrelationID != "corr-report-1" {
		t.Fatalf("written CorrelationID = %q, want %q", res.Written.CorrelationID, "corr-report-1")
	}

	// 2. AnswerAskUser on ask_user notice card must inherit record_type='notice', display_only=1.
	ansID, qID, created, err := svc.AnswerAskUser(tenantID, "chat1", "corr-ask-1", "us-east-1", `{"choice":"us-east-1"}`, "ans-1", "web-u1", "Alice", false)
	if err != nil || !created || qID != askID {
		t.Fatalf("AnswerAskUser: ansID=%d qID=%d created=%v err=%v", ansID, qID, created, err)
	}

	// Verify DB columns directly: all notice resolution rows have record_type='notice' and display_only=1.
	for _, id := range []int64{reportID, askID, res.WrittenID, ansID} {
		var rt string
		var displayOnly int
		if err := db.Conn().QueryRow(`SELECT COALESCE(record_type,''), COALESCE(display_only,0) FROM session_messages WHERE id = ?`, id).Scan(&rt, &displayOnly); err != nil {
			t.Fatalf("query row %d: %v", id, err)
		}
		if rt != string(HistoryRecordNotice) || displayOnly != 1 {
			t.Fatalf("row %d: (record_type=%q, display_only=%d), want ('notice', 1)", id, rt, displayOnly)
		}
	}

	// Neither LLM Replay nor Display Replay may see notice cards or notice resolutions!
	llmReplay, err := svc.Replay(tenantID)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if len(llmReplay.Messages) != 0 {
		t.Fatalf("Replay() leaked %d notice rows: %+v", len(llmReplay.Messages), llmReplay.Messages)
	}
	dispReplay, err := svc.ReplayForDisplay(tenantID)
	if err != nil {
		t.Fatalf("ReplayForDisplay: %v", err)
	}
	if len(dispReplay.Messages) != 0 {
		t.Fatalf("ReplayForDisplay() leaked %d notice rows: %+v", len(dispReplay.Messages), dispReplay.Messages)
	}

	// 3. AppendDecision on another report notice card also inherits notice visibility & correlation_id.
	report2ID, _, err := svc.AppendStructuredMessage(tenantID, StructuredMessage{
		ChatID:         "chat1",
		Kind:           StructuredKindReport,
		RecordType:     HistoryRecordNotice,
		CorrelationID:  "corr-report-2",
		IdempotencyKey: "notice-report-2",
		Direction:      "in",
		SenderType:     "agent",
		SenderID:       "agent:web:chat1/worker:main",
		Content:        "Second report",
	})
	if err != nil {
		t.Fatal(err)
	}
	decID, created, err := svc.AppendDecision(tenantID, StructuredMessage{
		ChatID:         "chat1",
		Kind:           StructuredKindDecision,
		ReplyTo:        fmt.Sprintf("%d", report2ID),
		IdempotencyKey: "dec-2",
		Direction:      "in",
		SenderType:     "user",
		SenderID:       "web-u1",
		Content:        "rejected",
	})
	if err != nil || !created {
		t.Fatalf("AppendDecision: id=%d created=%v err=%v", decID, created, err)
	}
	var decRT, decCorr string
	var decDisp int
	if err := db.Conn().QueryRow(`SELECT record_type, display_only, correlation_id FROM session_messages WHERE id = ?`, decID).Scan(&decRT, &decDisp, &decCorr); err != nil {
		t.Fatal(err)
	}
	if decRT != string(HistoryRecordNotice) || decDisp != 1 || decCorr != "corr-report-2" {
		t.Fatalf("decision row = (rt=%q disp=%d corr=%q), want ('notice', 1, 'corr-report-2')", decRT, decDisp, decCorr)
	}

	// ListStructuredMessages still sees all of them cleanly.
	allStructured, _, _, err := svc.ListStructuredMessages(tenantID, "", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(allStructured) != 6 {
		t.Fatalf("ListStructuredMessages len = %d, want 6", len(allStructured))
	}
}
