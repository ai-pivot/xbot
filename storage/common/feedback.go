package common

import "time"

// MessageFeedback represents a user's thumbs-up (+1) or thumbs-down (-1) rating
// on an assistant turn/message, persisted for cross-device sync and future
// DPO / RL preference dataset export.
type MessageFeedback struct {
	ID         int64     `json:"id"`
	Channel    string    `json:"channel"`
	ChatID     string    `json:"chat_id"`
	TurnID     int64     `json:"turn_id"`
	MessageID  string    `json:"message_id"`
	UserID     string    `json:"user_id"`
	Rating     int       `json:"rating"` // +1 (thumbs up) or -1 (thumbs down)
	Model      string    `json:"model,omitempty"`
	PromptText string    `json:"prompt_text,omitempty"`
	ReplyText  string    `json:"reply_text,omitempty"`
	Note       string    `json:"note,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// MessageFeedbackStore persists and queries per-message user ratings.
type MessageFeedbackStore interface {
	// UpsertMessageFeedback inserts or updates a rating (+1 or -1).
	// When rating == 0, the existing feedback row for (channel, chat_id, message_id, user_id) is deleted.
	UpsertMessageFeedback(fb MessageFeedback) error
	// GetChatFeedbackRatings returns a map of message_id -> rating (+1 / -1) for a chat and user.
	GetChatFeedbackRatings(channel, chatID, userID string) (map[string]int, error)
	// ListMessageFeedback returns recent feedback entries (ordered by updated_at DESC) for DPO/RL export.
	ListMessageFeedback(limit int) ([]MessageFeedback, error)
}
