package sqlite

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"xbot/storage/internal"
)

type timelineSummaryPayload struct {
	Role           string `json:"role,omitempty"`
	Content        string `json:"content,omitempty"`
	AfterIteration int    `json:"after_iteration,omitempty"`
	Model          string `json:"model,omitempty"`
	Tokens         int64  `json:"tokens,omitempty"`
	InputTokens    int64  `json:"input_tokens,omitempty"`
	CachedTokens   int64  `json:"cached_tokens,omitempty"`
	TotalMs        int64  `json:"total_ms,omitempty"`
	HasReasoning   bool   `json:"has_reasoning,omitempty"`
	ToolCount      int    `json:"tool_count,omitempty"`
}

func marshalTimelineJSON(v any, fallback string) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fallback
	}
	return string(b)
}

func buildIterationTimelinePayloads(rec IterationRecord) (summaryJSON, detailJSON string) {
	toolCount := 0
	if rec.Tools != "" && rec.Tools != "[]" && rec.Tools != "null" {
		var tools []json.RawMessage
		if json.Unmarshal([]byte(rec.Tools), &tools) == nil {
			toolCount = len(tools)
		}
	}
	summary := timelineSummaryPayload{
		Role:         "assistant",
		Content:      truncatePreview(rec.Content, 256),
		Model:        rec.Model,
		Tokens:       rec.Tokens,
		InputTokens:  rec.InputTokens,
		CachedTokens: rec.CachedTokens,
		TotalMs:      rec.TotalMs,
		HasReasoning: strings.TrimSpace(rec.Reasoning) != "",
		ToolCount:    toolCount,
	}
	summaryJSON = marshalTimelineJSON(summary, "{}")
	detailJSON = marshalTimelineJSON(rec, "")
	return summaryJSON, detailJSON
}

func truncatePreview(s string, maxBytes int) string {
	if len(s) <= maxBytes || maxBytes <= 0 {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}

func appendTimelineBlockWith(execer historyExecer, tenantID int64, b TimelineBlock) (int64, error) {
	ts := b.CreatedAt
	if ts.IsZero() {
		ts = time.Now()
	}
	summary := b.SummaryJSON
	if summary == "" {
		summary = "{}"
	}
	res, err := execer.Exec(`
		INSERT INTO session_timeline
		(tenant_id, turn_id, iteration, block_kind, history_id, summary_json, detail_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, tenantID, int64(b.TurnID), b.Iteration, string(b.BlockKind), b.HistoryID, summary, b.DetailJSON, canonicalTimestamp(ts))
	if err != nil {
		return 0, fmt.Errorf("append timeline block (%s): %w", b.BlockKind, err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("read timeline block seq: %w", err)
	}
	return seq, nil
}

func upsertIterationTimelineWith(store historyQueryExecer, tenantID int64, turnID uint64, iteration int, summaryJSON, detailJSON string, createdAt time.Time) (int64, error) {
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	if summaryJSON == "" {
		summaryJSON = "{}"
	}
	if turnID == 0 {
		return appendTimelineBlockWith(store, tenantID, TimelineBlock{
			TenantID:    tenantID,
			TurnID:      0,
			Iteration:   iteration,
			BlockKind:   TimelineBlockAssistantIter,
			SummaryJSON: summaryJSON,
			DetailJSON:  detailJSON,
			CreatedAt:   createdAt,
		})
	}
	_, err := store.Exec(`
		INSERT INTO session_timeline
		(tenant_id, turn_id, iteration, block_kind, history_id, summary_json, detail_json, created_at)
		VALUES (?, ?, ?, 'assistant_iter', 0, ?, ?, ?)
		ON CONFLICT(tenant_id, turn_id, iteration) WHERE block_kind = 'assistant_iter' AND turn_id > 0
		DO UPDATE SET
			summary_json = excluded.summary_json,
			detail_json  = CASE WHEN excluded.detail_json <> '' THEN excluded.detail_json ELSE session_timeline.detail_json END
	`, tenantID, int64(turnID), iteration, summaryJSON, detailJSON, canonicalTimestamp(createdAt))
	if err != nil {
		return 0, fmt.Errorf("upsert iteration timeline: %w", err)
	}
	var seq int64
	if err := store.QueryRow(`
		SELECT seq FROM session_timeline
		WHERE tenant_id = ? AND turn_id = ? AND iteration = ? AND block_kind = 'assistant_iter'
		LIMIT 1
	`, tenantID, int64(turnID), iteration).Scan(&seq); err != nil {
		return 0, fmt.Errorf("read upserted iteration timeline seq: %w", err)
	}
	return seq, nil
}

func syncIterationTimelineFromHistory(store historyQueryExecer, tenantID int64, turnID uint64, iteration int) error {
	if turnID == 0 {
		return nil
	}
	var rec IterationRecord
	var createdAt string
	err := store.QueryRow(`
		SELECT message_id, turn_id, iteration, content, reasoning, tools, tokens, ttft_ms, tokens_per_sec, total_ms, tpot_ms, input_tokens, cached_tokens, model, subscription_id, COALESCE(created_at, '')
		FROM iteration_history
		WHERE tenant_id = ? AND turn_id = ? AND iteration = ?
		ORDER BY id ASC LIMIT 1
	`, tenantID, int64(turnID), iteration).Scan(
		&rec.MessageID, &rec.TurnID, &rec.Iteration, &rec.Content, &rec.Reasoning, &rec.Tools,
		&rec.Tokens, &rec.TTFTMs, &rec.TokensPerSec, &rec.TotalMs, &rec.TPOTMs,
		&rec.InputTokens, &rec.CachedTokens, &rec.Model, &rec.SubscriptionID, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("query iteration_history for timeline sync: %w", err)
	}
	rec.CreatedAt = parseIterationTime(createdAt)
	summaryJSON, detailJSON := buildIterationTimelinePayloads(rec)
	_, err = upsertIterationTimelineWith(store, tenantID, turnID, iteration, summaryJSON, detailJSON, rec.CreatedAt)
	return err
}

func (s *SessionService) AppendTimelineBlock(tenantID int64, b TimelineBlock) (int64, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()

	var seq int64
	err := s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		var err error
		seq, err = appendTimelineBlockWith(store, tenantID, b)
		return err
	})
	return seq, err
}

func (s *SessionService) UpsertIterationTimeline(tenantID int64, turnID uint64, iteration int, summaryJSON, detailJSON string, createdAt time.Time) (int64, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()

	var seq int64
	err := s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		var err error
		seq, err = upsertIterationTimelineWith(store, tenantID, turnID, iteration, summaryJSON, detailJSON, createdAt)
		return err
	})
	return seq, err
}

func (s *SessionService) GetTimelineBefore(tenantID int64, beforeSeq int64, limit int) ([]TimelineBlock, bool, int64, error) {
	if err := s.EnsureTimelineBackfilled(tenantID); err != nil {
		return nil, false, 0, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	conn, err := s.conn()
	if err != nil {
		return nil, false, 0, err
	}

	var headSeq int64
	if err := conn.QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM session_timeline WHERE tenant_id = ?`, tenantID).Scan(&headSeq); err != nil {
		return nil, false, 0, fmt.Errorf("query timeline head seq: %w", err)
	}

	query := `
		SELECT seq, turn_id, iteration, block_kind, history_id, summary_json, created_at
		FROM session_timeline
		WHERE tenant_id = ?
	`
	args := []any{tenantID}
	if beforeSeq > 0 {
		query += ` AND seq < ?`
		args = append(args, beforeSeq)
	}
	query += ` ORDER BY seq DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := conn.Query(query, args...)
	if err != nil {
		return nil, false, 0, fmt.Errorf("query timeline before: %w", err)
	}
	defer func() { _ = rows.Close() }()

	blocks := make([]TimelineBlock, 0, limit)
	for rows.Next() {
		b, err := scanTimelineSummaryRow(tenantID, rows)
		if err != nil {
			return nil, false, 0, err
		}
		blocks = append(blocks, b)
	}
	if err := rows.Err(); err != nil {
		return nil, false, 0, fmt.Errorf("iterate timeline before: %w", err)
	}

	hasMore := len(blocks) > limit
	if hasMore {
		blocks = blocks[:limit]
	}
	// Reverse DESC -> chronological ASC order.
	for i, j := 0, len(blocks)-1; i < j; i, j = i+1, j-1 {
		blocks[i], blocks[j] = blocks[j], blocks[i]
	}
	return blocks, hasMore, headSeq, nil
}

func (s *SessionService) GetTimelineAfter(tenantID int64, afterSeq int64, limit int) ([]TimelineBlock, bool, int64, error) {
	if err := s.EnsureTimelineBackfilled(tenantID); err != nil {
		return nil, false, 0, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	conn, err := s.conn()
	if err != nil {
		return nil, false, 0, err
	}

	var headSeq int64
	if err := conn.QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM session_timeline WHERE tenant_id = ?`, tenantID).Scan(&headSeq); err != nil {
		return nil, false, 0, fmt.Errorf("query timeline head seq: %w", err)
	}

	rows, err := conn.Query(`
		SELECT seq, turn_id, iteration, block_kind, history_id, summary_json, created_at
		FROM session_timeline
		WHERE tenant_id = ? AND seq > ?
		ORDER BY seq ASC
		LIMIT ?
	`, tenantID, afterSeq, limit+1)
	if err != nil {
		return nil, false, 0, fmt.Errorf("query timeline after: %w", err)
	}
	defer func() { _ = rows.Close() }()

	blocks := make([]TimelineBlock, 0, limit)
	for rows.Next() {
		b, err := scanTimelineSummaryRow(tenantID, rows)
		if err != nil {
			return nil, false, 0, err
		}
		blocks = append(blocks, b)
	}
	if err := rows.Err(); err != nil {
		return nil, false, 0, fmt.Errorf("iterate timeline after: %w", err)
	}

	hasMore := len(blocks) > limit
	if hasMore {
		blocks = blocks[:limit]
	}
	return blocks, hasMore, headSeq, nil
}

func (s *SessionService) GetTimelineDetail(tenantID int64, seq int64) (*TimelineBlock, bool, error) {
	conn, err := s.conn()
	if err != nil {
		return nil, false, err
	}
	var (
		b         TimelineBlock
		turnID    int64
		blockKind string
		createdAt string
	)
	err = conn.QueryRow(`
		SELECT seq, turn_id, iteration, block_kind, history_id, summary_json, detail_json, created_at
		FROM session_timeline
		WHERE tenant_id = ? AND seq = ?
		LIMIT 1
	`, tenantID, seq).Scan(&b.Seq, &turnID, &b.Iteration, &blockKind, &b.HistoryID, &b.SummaryJSON, &b.DetailJSON, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("query timeline detail: %w", err)
	}
	b.TenantID = tenantID
	if turnID > 0 {
		b.TurnID = uint64(turnID)
	}
	b.BlockKind = TimelineBlockKind(blockKind)
	b.CreatedAt = internal.ParseTimestamp(createdAt)
	return &b, true, nil
}

func scanTimelineSummaryRow(tenantID int64, rows *sql.Rows) (TimelineBlock, error) {
	var (
		b         TimelineBlock
		turnID    int64
		blockKind string
		createdAt string
	)
	if err := rows.Scan(&b.Seq, &turnID, &b.Iteration, &blockKind, &b.HistoryID, &b.SummaryJSON, &createdAt); err != nil {
		return TimelineBlock{}, fmt.Errorf("scan timeline block: %w", err)
	}
	b.TenantID = tenantID
	if turnID > 0 {
		b.TurnID = uint64(turnID)
	}
	b.BlockKind = TimelineBlockKind(blockKind)
	b.CreatedAt = internal.ParseTimestamp(createdAt)
	return b, nil
}

func (s *SessionService) EnsureTimelineBackfilled(tenantID int64) error {
	conn, err := s.conn()
	if err != nil {
		return err
	}
	var exists int
	if err := conn.QueryRow(`SELECT EXISTS(SELECT 1 FROM session_timeline WHERE tenant_id = ? LIMIT 1)`, tenantID).Scan(&exists); err != nil {
		return fmt.Errorf("probe timeline rows: %w", err)
	}
	if exists != 0 {
		return nil
	}
	hasLegacy, err := s.HasLegacyRows(tenantID)
	if err != nil || !hasLegacy {
		return err
	}

	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()

	return s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		var recheck int
		if err := store.QueryRow(`SELECT EXISTS(SELECT 1 FROM session_timeline WHERE tenant_id = ? LIMIT 1)`, tenantID).Scan(&recheck); err != nil {
			return fmt.Errorf("recheck timeline rows: %w", err)
		}
		if recheck != 0 {
			return nil
		}

		records, err := getHistoryFromWith(store, tenantID, 0, 0, true)
		if err != nil {
			return err
		}
		display, err := replayDisplayRecords(records)
		if err != nil {
			return err
		}

		iterRows, err := store.Query(`
			SELECT message_id, turn_id, iteration, content, reasoning, tools, tokens, ttft_ms, tokens_per_sec, total_ms, tpot_ms, input_tokens, cached_tokens, model, subscription_id, COALESCE(created_at, '')
			FROM iteration_history
			WHERE tenant_id = ?
			ORDER BY turn_id ASC, iteration ASC
		`, tenantID)
		if err != nil {
			return fmt.Errorf("backfill load iteration_history: %w", err)
		}
		iters, scanErr := scanIterationRecords(iterRows)
		_ = iterRows.Close()
		if scanErr != nil {
			return scanErr
		}

		itersByTurn := make(map[uint64][]IterationRecord)
		var turnOrder []uint64
		for _, it := range iters {
			if _, ok := itersByTurn[it.TurnID]; !ok {
				turnOrder = append(turnOrder, it.TurnID)
			}
			itersByTurn[it.TurnID] = append(itersByTurn[it.TurnID], it)
		}
		emittedIter := make(map[uint64]int) // count emitted per turn

		flushTurnIters := func(turnID uint64, maxIter int) error {
			if turnID == 0 {
				return nil
			}
			list := itersByTurn[turnID]
			idx := emittedIter[turnID]
			for idx < len(list) {
				it := list[idx]
				if maxIter > 0 && it.Iteration > maxIter {
					break
				}
				summaryJSON, detailJSON := buildIterationTimelinePayloads(it)
				if _, err := upsertIterationTimelineWith(store, tenantID, it.TurnID, it.Iteration, summaryJSON, detailJSON, it.CreatedAt); err != nil {
					return err
				}
				idx++
			}
			emittedIter[turnID] = idx
			return nil
		}

		for _, msg := range display.Messages {
			switch {
			case msg.CommandRow:
				if _, err := appendTimelineBlockWith(store, tenantID, TimelineBlock{
					TenantID:    tenantID,
					TurnID:      msg.TurnID,
					Iteration:   msg.Iteration,
					BlockKind:   TimelineBlockCommand,
					HistoryID:   msg.ID,
					SummaryJSON: marshalTimelineJSON(timelineSummaryPayload{Role: msg.Role, Content: msg.Content}, "{}"),
					CreatedAt:   msg.Timestamp,
				}); err != nil {
					return err
				}
			case strings.HasPrefix(msg.Content, "[Compacted context]") && msg.TurnID > 0 && msg.Iteration > 0:
				if err := flushTurnIters(msg.TurnID, msg.Iteration); err != nil {
					return err
				}
				if _, err := appendTimelineBlockWith(store, tenantID, TimelineBlock{
					TenantID:    tenantID,
					TurnID:      msg.TurnID,
					Iteration:   msg.Iteration,
					BlockKind:   TimelineBlockCompaction,
					HistoryID:   msg.ID,
					SummaryJSON: marshalTimelineJSON(timelineSummaryPayload{Role: "system", Content: msg.Content, AfterIteration: msg.Iteration}, "{}"),
					CreatedAt:   msg.Timestamp,
				}); err != nil {
					return err
				}
			case strings.HasPrefix(msg.Content, "[Compacted context]"):
				if _, err := appendTimelineBlockWith(store, tenantID, TimelineBlock{
					TenantID:    tenantID,
					TurnID:      msg.TurnID,
					Iteration:   msg.Iteration,
					BlockKind:   TimelineBlockCompaction,
					HistoryID:   msg.ID,
					SummaryJSON: marshalTimelineJSON(timelineSummaryPayload{Role: "system", Content: msg.Content, AfterIteration: msg.Iteration}, "{}"),
					CreatedAt:   msg.Timestamp,
				}); err != nil {
					return err
				}
			case msg.Role == "user" && !msg.DisplayOnly && !msg.Internal:
				if _, err := appendTimelineBlockWith(store, tenantID, TimelineBlock{
					TenantID:    tenantID,
					TurnID:      msg.TurnID,
					Iteration:   msg.Iteration,
					BlockKind:   TimelineBlockUser,
					HistoryID:   msg.ID,
					SummaryJSON: marshalTimelineJSON(timelineSummaryPayload{Role: "user", Content: msg.Content}, "{}"),
					CreatedAt:   msg.Timestamp,
				}); err != nil {
					return err
				}
			case msg.Role == "assistant" && !msg.DisplayOnly && !msg.Internal && len(msg.ToolCalls) == 0:
				if msg.TurnID > 0 {
					if err := flushTurnIters(msg.TurnID, 0); err != nil {
						return err
					}
				}
				if strings.TrimSpace(msg.Content) != "" {
					if _, err := appendTimelineBlockWith(store, tenantID, TimelineBlock{
						TenantID:    tenantID,
						TurnID:      msg.TurnID,
						Iteration:   msg.Iteration,
						BlockKind:   TimelineBlockAssistantReply,
						HistoryID:   msg.ID,
						SummaryJSON: marshalTimelineJSON(timelineSummaryPayload{Role: "assistant", Content: msg.Content}, "{}"),
						CreatedAt:   msg.Timestamp,
					}); err != nil {
						return err
					}
				}
			}
		}

		// Flush any trailing iterations belonging to turns without a final reply yet.
		for _, turnID := range turnOrder {
			if err := flushTurnIters(turnID, 0); err != nil {
				return err
			}
		}
		return nil
	})
}
