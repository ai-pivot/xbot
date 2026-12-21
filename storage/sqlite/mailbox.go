package sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const mailboxAckChunk = 500

// MailboxService persists inter-agent and structured-receipt deliveries in the
// main SQLite database's agent_mailbox table.
type MailboxService struct {
	db *DB
}

func NewMailboxService(db *DB) *MailboxService {
	return &MailboxService{db: db}
}

func (s *MailboxService) conn() (*sql.DB, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("mailbox service has no database")
	}
	c := s.db.Conn()
	if c == nil {
		return nil, fmt.Errorf("database connection is closed")
	}
	return c, nil
}

func (s *MailboxService) EnqueueMailbox(item MailboxItem) (int64, bool, error) {
	conn, err := s.conn()
	if err != nil {
		return 0, false, err
	}
	if item.Channel == "" || item.ChatID == "" {
		return 0, false, fmt.Errorf("mailbox destination channel/chat_id required")
	}
	nowMS := time.Now().UnixMilli()
	if item.CreatedAt <= 0 {
		item.CreatedAt = nowMS
	}
	if item.UpdatedAt <= 0 {
		item.UpdatedAt = item.CreatedAt
	}
	if item.Status == "" {
		item.Status = MailboxStatusPending
	}
	if item.MetadataJSON == "" {
		item.MetadataJSON = "{}"
	}

	if item.IdempotencyKey != "" {
		res, err := conn.Exec(`
			INSERT INTO agent_mailbox
			(channel, chat_id, sender_id, sender_name, kind, correlation_id, idempotency_key,
			 priority, content, metadata_json, status, deliver_after, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(channel, chat_id, idempotency_key)
			WHERE idempotency_key IS NOT NULL AND idempotency_key <> ''
			DO NOTHING
		`, item.Channel, item.ChatID, item.SenderID, item.SenderName, item.Kind, item.CorrelationID,
			item.IdempotencyKey, item.Priority, item.Content, item.MetadataJSON,
			item.Status, item.DeliverAfter, item.CreatedAt, item.UpdatedAt)
		if err != nil {
			return 0, false, fmt.Errorf("enqueue idempotent mailbox item: %w", err)
		}
		affected, rerr := res.RowsAffected()
		if rerr != nil {
			return 0, false, fmt.Errorf("read mailbox rows affected: %w", rerr)
		}
		if affected == 0 {
			var existingID int64
			err := conn.QueryRow(`
				SELECT id FROM agent_mailbox
				WHERE channel = ? AND chat_id = ? AND idempotency_key = ?
				LIMIT 1
			`, item.Channel, item.ChatID, item.IdempotencyKey).Scan(&existingID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return 0, false, fmt.Errorf("lookup duplicate mailbox item: %w", err)
			}
			return existingID, false, nil
		}
		id, err := res.LastInsertId()
		if err != nil {
			return 0, false, fmt.Errorf("read inserted mailbox id: %w", err)
		}
		return id, true, nil
	}

	res, err := conn.Exec(`
		INSERT INTO agent_mailbox
		(channel, chat_id, sender_id, sender_name, kind, correlation_id, idempotency_key,
		 priority, content, metadata_json, status, deliver_after, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?)
	`, item.Channel, item.ChatID, item.SenderID, item.SenderName, item.Kind, item.CorrelationID,
		item.Priority, item.Content, item.MetadataJSON,
		item.Status, item.DeliverAfter, item.CreatedAt, item.UpdatedAt)
	if err != nil {
		return 0, false, fmt.Errorf("enqueue mailbox item: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, false, fmt.Errorf("read inserted mailbox id: %w", err)
	}
	return id, true, nil
}

func (s *MailboxService) ClaimReadyMailbox(channel, chatID string, nowMS int64, limit int) ([]MailboxItem, error) {
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := conn.Query(`
		SELECT id, channel, chat_id, sender_id, sender_name, kind, correlation_id, idempotency_key,
		       priority, content, metadata_json, status, deliver_after, created_at, updated_at
		FROM agent_mailbox
		WHERE channel = ? AND chat_id = ? AND status = ? AND deliver_after <= ?
		ORDER BY priority DESC, id ASC
		LIMIT ?
	`, channel, chatID, MailboxStatusPending, nowMS, limit)
	if err != nil {
		return nil, fmt.Errorf("claim ready mailbox items: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var items []MailboxItem
	for rows.Next() {
		var m MailboxItem
		if err := rows.Scan(
			&m.ID, &m.Channel, &m.ChatID, &m.SenderID, &m.SenderName, &m.Kind, &m.CorrelationID,
			&m.IdempotencyKey, &m.Priority, &m.Content, &m.MetadataJSON, &m.Status,
			&m.DeliverAfter, &m.CreatedAt, &m.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan mailbox item: %w", err)
		}
		items = append(items, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate mailbox items: %w", err)
	}
	return items, nil
}

func (s *MailboxService) AckMailbox(ids []int64, nowMS int64) error {
	if len(ids) == 0 {
		return nil
	}
	conn, err := s.conn()
	if err != nil {
		return err
	}
	if nowMS <= 0 {
		nowMS = time.Now().UnixMilli()
	}
	for start := 0; start < len(ids); start += mailboxAckChunk {
		end := start + mailboxAckChunk
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		ph := make([]string, len(chunk))
		args := make([]any, 0, len(chunk)+3)
		args = append(args, MailboxStatusAcked, nowMS, MailboxStatusPending)
		for i, id := range chunk {
			ph[i] = "?"
			args = append(args, id)
		}
		query := fmt.Sprintf(
			`UPDATE agent_mailbox SET status = ?, updated_at = ? WHERE status = ? AND id IN (%s)`,
			strings.Join(ph, ","),
		)
		if _, err := conn.Exec(query, args...); err != nil {
			return fmt.Errorf("ack mailbox items: %w", err)
		}
	}
	return nil
}

func (s *MailboxService) PruneAckedMailbox(olderThanMS int64) (int64, error) {
	conn, err := s.conn()
	if err != nil {
		return 0, err
	}
	if olderThanMS <= 0 {
		return 0, nil
	}
	res, err := conn.Exec(
		`DELETE FROM agent_mailbox WHERE status = ? AND updated_at < ?`,
		MailboxStatusAcked, olderThanMS,
	)
	if err != nil {
		return 0, fmt.Errorf("prune acked mailbox: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func (s *MailboxService) ListPendingMailboxDestinations() ([]MailboxDestination, error) {
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(`
		SELECT channel, chat_id, MIN(deliver_after)
		FROM agent_mailbox
		WHERE status = ?
		GROUP BY channel, chat_id
		ORDER BY MIN(deliver_after) ASC, channel ASC, chat_id ASC
	`, MailboxStatusPending)
	if err != nil {
		return nil, fmt.Errorf("list pending mailbox destinations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []MailboxDestination
	for rows.Next() {
		var d MailboxDestination
		if err := rows.Scan(&d.Channel, &d.ChatID, &d.NextDeliverAt); err != nil {
			return nil, fmt.Errorf("scan mailbox destination: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate mailbox destinations: %w", err)
	}
	return out, nil
}
