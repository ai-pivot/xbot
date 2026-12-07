package sqlite

import (
	"fmt"
	"time"

	"xbot/storage/common"
)

const messageFeedbackTableDDL = `
CREATE TABLE IF NOT EXISTS message_feedback (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    channel     TEXT    NOT NULL DEFAULT 'web',
    chat_id     TEXT    NOT NULL,
    turn_id     INTEGER NOT NULL DEFAULT 0,
    message_id  TEXT    NOT NULL,
    user_id     TEXT    NOT NULL DEFAULT '',
    rating      INTEGER NOT NULL CHECK (rating IN (-1, 1)),
    model       TEXT    NOT NULL DEFAULT '',
    prompt_text TEXT    NOT NULL DEFAULT '',
    reply_text  TEXT    NOT NULL DEFAULT '',
    note        TEXT    NOT NULL DEFAULT '',
    created_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
    updated_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(channel, chat_id, message_id, user_id)
);
CREATE INDEX IF NOT EXISTS idx_message_feedback_chat ON message_feedback(channel, chat_id, user_id);
CREATE INDEX IF NOT EXISTS idx_message_feedback_rating ON message_feedback(rating, updated_at DESC);
`

// MessageFeedbackService stores per-message thumbs-up / thumbs-down ratings in SQLite.
type MessageFeedbackService struct {
	db *DB
}

// NewMessageFeedbackService creates a MessageFeedbackService backed by db.
func NewMessageFeedbackService(db *DB) *MessageFeedbackService {
	return &MessageFeedbackService{db: db}
}

var _ common.MessageFeedbackStore = (*MessageFeedbackService)(nil)

func (s *MessageFeedbackService) UpsertMessageFeedback(fb common.MessageFeedback) error {
	if fb.Channel == "" {
		fb.Channel = "web"
	}
	if fb.ChatID == "" || fb.MessageID == "" {
		return fmt.Errorf("chat_id and message_id are required")
	}
	if fb.Rating == 0 {
		_, err := s.db.Conn().Exec(
			`DELETE FROM message_feedback WHERE channel = ? AND chat_id = ? AND message_id = ? AND user_id = ?`,
			fb.Channel, fb.ChatID, fb.MessageID, fb.UserID,
		)
		return err
	}
	if fb.Rating != 1 && fb.Rating != -1 {
		return fmt.Errorf("invalid rating %d: must be -1, 0, or 1", fb.Rating)
	}
	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	_, err := s.db.Conn().Exec(
		`INSERT INTO message_feedback (
			channel, chat_id, turn_id, message_id, user_id, rating,
			model, prompt_text, reply_text, note, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(channel, chat_id, message_id, user_id) DO UPDATE SET
			turn_id     = CASE WHEN excluded.turn_id != 0 THEN excluded.turn_id ELSE message_feedback.turn_id END,
			rating      = excluded.rating,
			model       = CASE WHEN excluded.model != '' THEN excluded.model ELSE message_feedback.model END,
			prompt_text = CASE WHEN excluded.prompt_text != '' THEN excluded.prompt_text ELSE message_feedback.prompt_text END,
			reply_text  = CASE WHEN excluded.reply_text != '' THEN excluded.reply_text ELSE message_feedback.reply_text END,
			note        = CASE WHEN excluded.note != '' THEN excluded.note ELSE message_feedback.note END,
			updated_at  = excluded.updated_at`,
		fb.Channel, fb.ChatID, fb.TurnID, fb.MessageID, fb.UserID, fb.Rating,
		fb.Model, fb.PromptText, fb.ReplyText, fb.Note, now, now,
	)
	return err
}

func (s *MessageFeedbackService) GetChatFeedbackRatings(channel, chatID, userID string) (map[string]int, error) {
	if channel == "" {
		channel = "web"
	}
	rows, err := s.db.Conn().Query(
		`SELECT message_id, rating FROM message_feedback WHERE channel = ? AND chat_id = ? AND user_id = ?`,
		channel, chatID, userID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]int)
	for rows.Next() {
		var msgID string
		var rating int
		if err := rows.Scan(&msgID, &rating); err != nil {
			return nil, err
		}
		out[msgID] = rating
	}
	return out, rows.Err()
}
func (s *MessageFeedbackService) ListMessageFeedback(limit int) ([]common.MessageFeedback, error) {
	if limit <= 0 || limit > 2000 {
		limit = 200
	}
	rows, err := s.db.Conn().Query(
		`SELECT id, channel, chat_id, turn_id, message_id, user_id, rating,
		        model, prompt_text, reply_text, note, created_at, updated_at
		   FROM message_feedback
		  ORDER BY updated_at DESC, id DESC
		  LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []common.MessageFeedback
	for rows.Next() {
		var fb common.MessageFeedback
		var createdStr, updatedStr string
		if err := rows.Scan(
			&fb.ID, &fb.Channel, &fb.ChatID, &fb.TurnID, &fb.MessageID, &fb.UserID,
			&fb.Rating, &fb.Model, &fb.PromptText, &fb.ReplyText, &fb.Note,
			&createdStr, &updatedStr,
		); err != nil {
			return nil, err
		}
		fb.CreatedAt = parseSQLiteTime(createdStr)
		fb.UpdatedAt = parseSQLiteTime(updatedStr)
		out = append(out, fb)
	}
	return out, rows.Err()
}
