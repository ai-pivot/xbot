package sqlite

import (
	"path/filepath"
	"testing"

	"xbot/storage/common"
)

func TestMessageFeedbackRoundTripAndDelete(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "feedback.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	svc := NewMessageFeedbackService(db)

	// Upsert thumbs-up
	if err := svc.UpsertMessageFeedback(common.MessageFeedback{
		Channel:    "web",
		ChatID:     "chat-1",
		TurnID:     42,
		MessageID:  "msg-100",
		UserID:     "user-a",
		Rating:     1,
		Model:      "gpt-5",
		PromptText: "fix the jump",
		ReplyText:  "fixed!",
	}); err != nil {
		t.Fatalf("Upsert(+1): %v", err)
	}

	ratings, err := svc.GetChatFeedbackRatings("web", "chat-1", "user-a")
	if err != nil {
		t.Fatalf("GetChatFeedbackRatings: %v", err)
	}
	if ratings["msg-100"] != 1 {
		t.Fatalf("expected rating 1, got %v", ratings)
	}

	// Flip to thumbs-down — preserves prompt/reply when omitted in update
	if err := svc.UpsertMessageFeedback(common.MessageFeedback{
		Channel:   "web",
		ChatID:    "chat-1",
		MessageID: "msg-100",
		UserID:    "user-a",
		Rating:    -1,
	}); err != nil {
		t.Fatalf("Upsert(-1): %v", err)
	}

	items, err := svc.ListMessageFeedback(10)
	if err != nil {
		t.Fatalf("ListMessageFeedback: %v", err)
	}
	if len(items) != 1 || items[0].Rating != -1 || items[0].PromptText != "fix the jump" || items[0].TurnID != 42 {
		t.Fatalf("unexpected item after flip: %+v", items)
	}

	// Clear rating (0 deletes)
	if err := svc.UpsertMessageFeedback(common.MessageFeedback{
		Channel:   "web",
		ChatID:    "chat-1",
		MessageID: "msg-100",
		UserID:    "user-a",
		Rating:    0,
	}); err != nil {
		t.Fatalf("Upsert(0): %v", err)
	}

	ratings, err = svc.GetChatFeedbackRatings("web", "chat-1", "user-a")
	if err != nil {
		t.Fatalf("GetChatFeedbackRatings after clear: %v", err)
	}
	if len(ratings) != 0 {
		t.Fatalf("expected empty ratings after clear, got %v", ratings)
	}
}
