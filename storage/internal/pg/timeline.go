package pg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"xbot/storage/sqlite"
)

type pgTimelineSummaryPayload struct {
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

func marshalPGTimelineJSON(v any, fallback string) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fallback
	}
	return sanitizeText(string(b))
}

func truncatePGPreview(s string, maxBytes int) string {
	if len(s) <= maxBytes || maxBytes <= 0 {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}

func buildPGIterationTimelinePayloads(rec sqlite.IterationRecord) (summaryJSON, detailJSON string) {
	toolCount := 0
	if rec.Tools != "" && rec.Tools != "[]" && rec.Tools != "null" {
		var tools []json.RawMessage
		if json.Unmarshal([]byte(rec.Tools), &tools) == nil {
			toolCount = len(tools)
		}
	}
	summary := pgTimelineSummaryPayload{
		Role:         "assistant",
		Content:      truncatePGPreview(rec.Content, 256),
		Model:        rec.Model,
		Tokens:       rec.Tokens,
		InputTokens:  rec.InputTokens,
		CachedTokens: rec.CachedTokens,
		TotalMs:      rec.TotalMs,
		HasReasoning: strings.TrimSpace(rec.Reasoning) != "",
		ToolCount:    toolCount,
	}
	summaryJSON = marshalPGTimelineJSON(summary, "{}")
	detailJSON = marshalPGTimelineJSON(rec, "")
	return summaryJSON, detailJSON
}

func (s *sessionStore) insertTimelineBlockWith(ctx context.Context, queryRow func(context.Context, string, ...any) pgx.Row, tenantID int64, b TimelineBlock) (int64, error) {
	ts := b.CreatedAt
	if ts.IsZero() {
		ts = time.Now()
	}
	summary := b.SummaryJSON
	if summary == "" {
		summary = "{}"
	}
	var seq int64
	err := queryRow(ctx, `
		INSERT INTO session_timeline
		(tenant_id, turn_id, iteration, block_kind, history_id, summary_json, detail_json, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING seq
	`, tenantID, int64(b.TurnID), b.Iteration, string(b.BlockKind), b.HistoryID, sanitizeText(summary), sanitizeText(b.DetailJSON), ts).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("append timeline block (%s): %w", b.BlockKind, err)
	}
	return seq, nil
}

func (s *sessionStore) upsertIterationTimelineWith(ctx context.Context, queryRow func(context.Context, string, ...any) pgx.Row, tenantID int64, turnID uint64, iteration int, summaryJSON, detailJSON string, createdAt time.Time) (int64, error) {
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	if summaryJSON == "" {
		summaryJSON = "{}"
	}
	if turnID == 0 {
		return s.insertTimelineBlockWith(ctx, queryRow, tenantID, TimelineBlock{
			TenantID:    tenantID,
			TurnID:      0,
			Iteration:   iteration,
			BlockKind:   TimelineBlockAssistantIter,
			SummaryJSON: summaryJSON,
			DetailJSON:  detailJSON,
			CreatedAt:   createdAt,
		})
	}
	var seq int64
	err := queryRow(ctx, `
		INSERT INTO session_timeline
		(tenant_id, turn_id, iteration, block_kind, history_id, summary_json, detail_json, created_at)
		VALUES ($1, $2, $3, 'assistant_iter', 0, $4, $5, $6)
		ON CONFLICT (tenant_id, turn_id, iteration) WHERE block_kind = 'assistant_iter' AND turn_id > 0
		DO UPDATE SET
			summary_json = EXCLUDED.summary_json,
			detail_json  = CASE WHEN EXCLUDED.detail_json <> '' THEN EXCLUDED.detail_json ELSE session_timeline.detail_json END
		RETURNING seq
	`, tenantID, int64(turnID), iteration, sanitizeText(summaryJSON), sanitizeText(detailJSON), createdAt).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("upsert iteration timeline: %w", err)
	}
	return seq, nil
}

func (s *sessionStore) syncIterationTimelineFromHistory(ctx context.Context, tenantID int64, turnID uint64, iteration int) error {
	if turnID == 0 {
		return nil
	}
	rec, ok, err := s.GetIterationHistoryByNumber(tenantID, turnID, iteration)
	if err != nil || !ok {
		return err
	}
	summaryJSON, detailJSON := buildPGIterationTimelinePayloads(rec)
	_, err = s.upsertIterationTimelineWith(ctx, s.pool.QueryRow, tenantID, turnID, iteration, summaryJSON, detailJSON, rec.CreatedAt)
	return err
}

func (s *sessionStore) AppendTimelineBlock(tenantID int64, b TimelineBlock) (int64, error) {
	return s.insertTimelineBlockWith(context.Background(), s.pool.QueryRow, tenantID, b)
}

func (s *sessionStore) UpsertIterationTimeline(tenantID int64, turnID uint64, iteration int, summaryJSON, detailJSON string, createdAt time.Time) (int64, error) {
	return s.upsertIterationTimelineWith(context.Background(), s.pool.QueryRow, tenantID, turnID, iteration, summaryJSON, detailJSON, createdAt)
}

func (s *sessionStore) GetTimelineBefore(tenantID int64, beforeSeq int64, limit int) ([]TimelineBlock, bool, int64, error) {
	if err := s.EnsureTimelineBackfilled(tenantID); err != nil {
		return nil, false, 0, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	ctx := context.Background()

	var headSeq int64
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(MAX(seq), 0) FROM session_timeline WHERE tenant_id = $1`, tenantID).Scan(&headSeq); err != nil {
		return nil, false, 0, fmt.Errorf("query timeline head seq: %w", err)
	}

	var (
		rows pgx.Rows
		err  error
	)
	if beforeSeq > 0 {
		rows, err = s.pool.Query(ctx, `
			SELECT seq, turn_id, iteration, block_kind, history_id, summary_json, created_at
			FROM session_timeline
			WHERE tenant_id = $1 AND seq < $2
			ORDER BY seq DESC
			LIMIT $3
		`, tenantID, beforeSeq, limit+1)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT seq, turn_id, iteration, block_kind, history_id, summary_json, created_at
			FROM session_timeline
			WHERE tenant_id = $1
			ORDER BY seq DESC
			LIMIT $2
		`, tenantID, limit+1)
	}
	if err != nil {
		return nil, false, 0, fmt.Errorf("query timeline before: %w", err)
	}
	defer rows.Close()

	blocks, err := scanPGTimelineSummaryRows(tenantID, rows)
	if err != nil {
		return nil, false, 0, err
	}
	hasMore := len(blocks) > limit
	if hasMore {
		blocks = blocks[:limit]
	}
	for i, j := 0, len(blocks)-1; i < j; i, j = i+1, j-1 {
		blocks[i], blocks[j] = blocks[j], blocks[i]
	}
	return blocks, hasMore, headSeq, nil
}

func (s *sessionStore) GetTimelineAfter(tenantID int64, afterSeq int64, limit int) ([]TimelineBlock, bool, int64, error) {
	if err := s.EnsureTimelineBackfilled(tenantID); err != nil {
		return nil, false, 0, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	ctx := context.Background()

	var headSeq int64
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(MAX(seq), 0) FROM session_timeline WHERE tenant_id = $1`, tenantID).Scan(&headSeq); err != nil {
		return nil, false, 0, fmt.Errorf("query timeline head seq: %w", err)
	}

	rows, err := s.pool.Query(ctx, `
		SELECT seq, turn_id, iteration, block_kind, history_id, summary_json, created_at
		FROM session_timeline
		WHERE tenant_id = $1 AND seq > $2
		ORDER BY seq ASC
		LIMIT $3
	`, tenantID, afterSeq, limit+1)
	if err != nil {
		return nil, false, 0, fmt.Errorf("query timeline after: %w", err)
	}
	defer rows.Close()

	blocks, err := scanPGTimelineSummaryRows(tenantID, rows)
	if err != nil {
		return nil, false, 0, err
	}
	hasMore := len(blocks) > limit
	if hasMore {
		blocks = blocks[:limit]
	}
	return blocks, hasMore, headSeq, nil
}

func (s *sessionStore) GetTimelineDetail(tenantID int64, seq int64) (*TimelineBlock, bool, error) {
	ctx := context.Background()
	var (
		b         TimelineBlock
		turnID    int64
		blockKind string
	)
	err := s.pool.QueryRow(ctx, `
		SELECT seq, turn_id, iteration, block_kind, history_id, summary_json, detail_json, created_at
		FROM session_timeline
		WHERE tenant_id = $1 AND seq = $2
		LIMIT 1
	`, tenantID, seq).Scan(&b.Seq, &turnID, &b.Iteration, &blockKind, &b.HistoryID, &b.SummaryJSON, &b.DetailJSON, &b.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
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
	return &b, true, nil
}

func scanPGTimelineSummaryRows(tenantID int64, rows pgx.Rows) ([]TimelineBlock, error) {
	var blocks []TimelineBlock
	for rows.Next() {
		var (
			b         TimelineBlock
			turnID    int64
			blockKind string
		)
		if err := rows.Scan(&b.Seq, &turnID, &b.Iteration, &blockKind, &b.HistoryID, &b.SummaryJSON, &b.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan timeline block: %w", err)
		}
		b.TenantID = tenantID
		if turnID > 0 {
			b.TurnID = uint64(turnID)
		}
		b.BlockKind = TimelineBlockKind(blockKind)
		blocks = append(blocks, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate timeline blocks: %w", err)
	}
	return blocks, nil
}

func (s *sessionStore) EnsureTimelineBackfilled(tenantID int64) error {
	ctx := context.Background()
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM session_timeline WHERE tenant_id = $1 LIMIT 1)`, tenantID).Scan(&exists); err != nil {
		return fmt.Errorf("probe timeline rows: %w", err)
	}
	if exists {
		return nil
	}
	var hasLegacy bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM session_messages WHERE tenant_id = $1 LIMIT 1)
		    OR EXISTS(SELECT 1 FROM iteration_history WHERE tenant_id = $1 LIMIT 1)
	`, tenantID).Scan(&hasLegacy); err != nil || !hasLegacy {
		return err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, tenantID); err != nil {
		return fmt.Errorf("advisory lock timeline backfill: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM session_timeline WHERE tenant_id = $1 LIMIT 1)`, tenantID).Scan(&exists); err != nil {
		return fmt.Errorf("recheck timeline rows: %w", err)
	}
	if exists {
		return tx.Commit(ctx)
	}

	msgs, err := s.displayHistoryBefore(tenantID, 0, 100000)
	if err != nil {
		return err
	}
	iters, err := s.GetAllIterationHistory(tenantID)
	if err != nil {
		return err
	}

	itersByTurn := make(map[uint64][]sqlite.IterationRecord)
	var turnOrder []uint64
	for _, it := range iters {
		if _, ok := itersByTurn[it.TurnID]; !ok {
			turnOrder = append(turnOrder, it.TurnID)
		}
		itersByTurn[it.TurnID] = append(itersByTurn[it.TurnID], it)
	}
	emittedIter := make(map[uint64]int)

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
			summaryJSON, detailJSON := buildPGIterationTimelinePayloads(it)
			if _, err := s.upsertIterationTimelineWith(ctx, tx.QueryRow, tenantID, it.TurnID, it.Iteration, summaryJSON, detailJSON, it.CreatedAt); err != nil {
				return err
			}
			idx++
		}
		emittedIter[turnID] = idx
		return nil
	}

	for _, msg := range msgs {
		switch {
		case msg.CommandRow:
			if _, err := s.insertTimelineBlockWith(ctx, tx.QueryRow, tenantID, TimelineBlock{
				TenantID:    tenantID,
				TurnID:      msg.TurnID,
				Iteration:   msg.Iteration,
				BlockKind:   TimelineBlockCommand,
				HistoryID:   msg.ID,
				SummaryJSON: marshalPGTimelineJSON(pgTimelineSummaryPayload{Role: msg.Role, Content: msg.Content}, "{}"),
				CreatedAt:   msg.Timestamp,
			}); err != nil {
				return err
			}
		case strings.HasPrefix(msg.Content, "[Compacted context]") && msg.TurnID > 0 && msg.Iteration > 0:
			if err := flushTurnIters(msg.TurnID, msg.Iteration); err != nil {
				return err
			}
			if _, err := s.insertTimelineBlockWith(ctx, tx.QueryRow, tenantID, TimelineBlock{
				TenantID:    tenantID,
				TurnID:      msg.TurnID,
				Iteration:   msg.Iteration,
				BlockKind:   TimelineBlockCompaction,
				HistoryID:   msg.ID,
				SummaryJSON: marshalPGTimelineJSON(pgTimelineSummaryPayload{Role: "system", Content: msg.Content, AfterIteration: msg.Iteration}, "{}"),
				CreatedAt:   msg.Timestamp,
			}); err != nil {
				return err
			}
		case strings.HasPrefix(msg.Content, "[Compacted context]"):
			if _, err := s.insertTimelineBlockWith(ctx, tx.QueryRow, tenantID, TimelineBlock{
				TenantID:    tenantID,
				TurnID:      msg.TurnID,
				Iteration:   msg.Iteration,
				BlockKind:   TimelineBlockCompaction,
				HistoryID:   msg.ID,
				SummaryJSON: marshalPGTimelineJSON(pgTimelineSummaryPayload{Role: "system", Content: msg.Content, AfterIteration: msg.Iteration}, "{}"),
				CreatedAt:   msg.Timestamp,
			}); err != nil {
				return err
			}
		case msg.Role == "user" && !msg.DisplayOnly && !msg.Internal:
			if _, err := s.insertTimelineBlockWith(ctx, tx.QueryRow, tenantID, TimelineBlock{
				TenantID:    tenantID,
				TurnID:      msg.TurnID,
				Iteration:   msg.Iteration,
				BlockKind:   TimelineBlockUser,
				HistoryID:   msg.ID,
				SummaryJSON: marshalPGTimelineJSON(pgTimelineSummaryPayload{Role: "user", Content: msg.Content}, "{}"),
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
				if _, err := s.insertTimelineBlockWith(ctx, tx.QueryRow, tenantID, TimelineBlock{
					TenantID:    tenantID,
					TurnID:      msg.TurnID,
					Iteration:   msg.Iteration,
					BlockKind:   TimelineBlockAssistantReply,
					HistoryID:   msg.ID,
					SummaryJSON: marshalPGTimelineJSON(pgTimelineSummaryPayload{Role: "assistant", Content: msg.Content}, "{}"),
					CreatedAt:   msg.Timestamp,
				}); err != nil {
					return err
				}
			}
		}
	}

	for _, turnID := range turnOrder {
		if err := flushTurnIters(turnID, 0); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
