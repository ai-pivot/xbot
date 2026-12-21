package pg

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type mailboxStore struct {
	pool *pgxpool.Pool
}

func newMailboxStore(pool *pgxpool.Pool) MailboxStore {
	return &mailboxStore{pool: pool}
}

func (s *mailboxStore) EnqueueMailbox(item MailboxItem) (int64, bool, error) {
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
	ctx := context.Background()

	if item.IdempotencyKey != "" {
		var id int64
		err := s.pool.QueryRow(ctx, `
			INSERT INTO agent_mailbox
			(channel, chat_id, sender_id, sender_name, kind, correlation_id, idempotency_key,
			 priority, content, metadata_json, status, deliver_after, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
			ON CONFLICT (channel, chat_id, idempotency_key) WHERE idempotency_key <> ''
			DO NOTHING
			RETURNING id
		`, sanitizeText(item.Channel), sanitizeText(item.ChatID), sanitizeText(item.SenderID),
			sanitizeText(item.SenderName), sanitizeText(item.Kind), sanitizeText(item.CorrelationID),
			sanitizeText(item.IdempotencyKey), item.Priority, sanitizeText(item.Content),
			sanitizeText(item.MetadataJSON), item.Status, item.DeliverAfter, item.CreatedAt, item.UpdatedAt).Scan(&id)
		if err == nil {
			return id, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return 0, false, fmt.Errorf("enqueue idempotent mailbox item: %w", err)
		}
		err = s.pool.QueryRow(ctx, `
			SELECT id FROM agent_mailbox
			WHERE channel = $1 AND chat_id = $2 AND idempotency_key = $3
			LIMIT 1
		`, sanitizeText(item.Channel), sanitizeText(item.ChatID), sanitizeText(item.IdempotencyKey)).Scan(&id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return 0, false, fmt.Errorf("lookup duplicate mailbox item: %w", err)
		}
		return id, false, nil
	}

	var id int64
	err := s.pool.QueryRow(ctx, `
		INSERT INTO agent_mailbox
		(channel, chat_id, sender_id, sender_name, kind, correlation_id, idempotency_key,
		 priority, content, metadata_json, status, deliver_after, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, '', $7, $8, $9, $10, $11, $12, $13)
		RETURNING id
	`, sanitizeText(item.Channel), sanitizeText(item.ChatID), sanitizeText(item.SenderID),
		sanitizeText(item.SenderName), sanitizeText(item.Kind), sanitizeText(item.CorrelationID),
		item.Priority, sanitizeText(item.Content), sanitizeText(item.MetadataJSON),
		item.Status, item.DeliverAfter, item.CreatedAt, item.UpdatedAt).Scan(&id)
	if err != nil {
		return 0, false, fmt.Errorf("enqueue mailbox item: %w", err)
	}
	return id, true, nil
}

func (s *mailboxStore) ClaimReadyMailbox(channel, chatID string, nowMS int64, limit int) ([]MailboxItem, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	ctx := context.Background()
	rows, err := s.pool.Query(ctx, `
		SELECT id, channel, chat_id, sender_id, sender_name, kind, correlation_id, idempotency_key,
		       priority, content, metadata_json, status, deliver_after, created_at, updated_at
		FROM agent_mailbox
		WHERE channel = $1 AND chat_id = $2 AND status = $3 AND deliver_after <= $4
		ORDER BY priority DESC, id ASC
		LIMIT $5
	`, sanitizeText(channel), sanitizeText(chatID), MailboxStatusPending, nowMS, limit)
	if err != nil {
		return nil, fmt.Errorf("claim ready mailbox items: %w", err)
	}
	defer rows.Close()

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

func (s *mailboxStore) AckMailbox(ids []int64, nowMS int64) error {
	if len(ids) == 0 {
		return nil
	}
	if nowMS <= 0 {
		nowMS = time.Now().UnixMilli()
	}
	ctx := context.Background()
	_, err := s.pool.Exec(ctx, `
		UPDATE agent_mailbox
		SET status = $1, updated_at = $2
		WHERE status = $3 AND id = ANY($4)
	`, MailboxStatusAcked, nowMS, MailboxStatusPending, ids)
	if err != nil {
		return fmt.Errorf("ack mailbox items: %w", err)
	}
	return nil
}

func (s *mailboxStore) PruneAckedMailbox(olderThanMS int64) (int64, error) {
	if olderThanMS <= 0 {
		return 0, nil
	}
	res, err := s.pool.Exec(context.Background(),
		`DELETE FROM agent_mailbox WHERE status = $1 AND updated_at < $2`,
		MailboxStatusAcked, olderThanMS,
	)
	if err != nil {
		return 0, fmt.Errorf("prune acked mailbox: %w", err)
	}
	return res.RowsAffected(), nil
}

func (s *mailboxStore) ListPendingMailboxDestinations() ([]MailboxDestination, error) {
	ctx := context.Background()
	rows, err := s.pool.Query(ctx, `
		SELECT channel, chat_id, MIN(deliver_after)
		FROM agent_mailbox
		WHERE status = $1
		GROUP BY channel, chat_id
		ORDER BY MIN(deliver_after) ASC, channel ASC, chat_id ASC
	`, MailboxStatusPending)
	if err != nil {
		return nil, fmt.Errorf("list pending mailbox destinations: %w", err)
	}
	defer rows.Close()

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
