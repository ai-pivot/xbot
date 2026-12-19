package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"xbot/internal/ftsutil"
	"xbot/llm"
	log "xbot/logger"
	"xbot/storage/common"
)

// SessionService handles session message operations
type SessionService struct {
	db *DB
}

// NewSessionService creates a new session service
func NewSessionService(db *DB) *SessionService {
	return &SessionService{db: db}
}

// conn returns the underlying database connection.
// Returns an error if the database has been closed (nil connection).
func (s *SessionService) conn() (*sql.DB, error) {
	c := s.db.Conn()
	if c == nil {
		return nil, fmt.Errorf("database connection is closed")
	}
	return c, nil
}

// AddMessage adds a message to a tenant's session
func (s *SessionService) AddMessage(tenantID int64, msg llm.ChatMessage) error {
	_, err := s.AddMessageWithID(tenantID, msg)
	return err
}

// AddMessageWithID adds a message and returns the auto-increment id from the DB.
// Delegates to AppendMessage which acquires the striped historyLock, ensuring
// append-only mutations are serialized per tenant.
func (s *SessionService) AddMessageWithID(tenantID int64, msg llm.ChatMessage) (int64, error) {
	return s.AppendMessage(tenantID, msg)
}

// ReplaceToolMessage updates the most recent matching tool-role message.
//
// Parameters:
//   - toolName:    filter by tool_name. Empty string = match any (wildcard).
//   - toolCallID:  filter by tool_call_id. Empty string = match any (wildcard).
//   - content:     new content to write.
//
// Returns sql.ErrNoRows if no matching message exists.
func (s *SessionService) ReplaceToolMessage(tenantID int64, toolName, toolCallID, content string) error {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	return s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		if toolName == "AskUser" {
			_, err := validateAndAppendAskAnswerWith(store, tenantID, content)
			return err
		}
		replay, err := replayWith(store, tenantID)
		if err != nil {
			return err
		}
		for i := len(replay.Messages) - 1; i >= 0; i-- {
			msg := replay.Messages[i]
			if msg.Role == "tool" && (toolName == "" || msg.ToolName == toolName) && (toolCallID == "" || msg.ToolCallID == toolCallID) {
				msg.Content = content
				occurrence := 0
				for j := 0; j < i; j++ {
					if replay.Messages[j].ID == msg.ID {
						occurrence++
					}
				}
				_, err := appendControlWith(store, tenantID, HistoryRecordContextEdit, msg.ID, MessageMutations{Mutations: []MessageMutation{{TargetHistoryID: msg.ID, TargetOccurrence: occurrence, Message: msg}}})
				return err
			}
		}
		return sql.ErrNoRows
	})
}

// GetHistory retrieves the most recent messages for a tenant.
// limit specifies the minimum number of user/assistant messages to return.
// Tool messages between them are included to maintain context continuity.
// display_only messages (e.g. cron results) are excluded from LLM context.
// GetHistory returns the last `limit` messages (rows). If beforeID > 0,
// returns messages with id < beforeID only.
func (s *SessionService) GetHistory(tenantID int64, limit int) ([]llm.ChatMessage, error) {
	return s.GetHistoryBefore(tenantID, 0, limit)
}

// GetHistoryBefore returns up to `limit` raw history messages (rows) that
// occur before beforeID. If beforeID <= 0, returns the most recent `limit`
// messages. The result is chronologically ordered (oldest first).
//
// The limit counts MESSAGES, not user turns. Counting turns let a single
// turn with many tool/assistant rows balloon the returned window to millions
// of tokens (one turn commonly holds 10-50 rows). Bounding by message count
// keeps the payload proportional to what the client can render.
func (s *SessionService) GetHistoryBefore(tenantID int64, beforeID int64, limit int) ([]llm.ChatMessage, error) {
	replay, err := s.Replay(tenantID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, nil
	}
	msgs := replay.Messages
	// If beforeID specified, slice to only messages with id < beforeID.
	if beforeID > 0 {
		cut := len(msgs)
		for i, m := range msgs {
			if m.ID >= beforeID {
				cut = i
				break
			}
		}
		msgs = msgs[:cut]
		if len(msgs) == 0 {
			return nil, nil
		}
	}
	// Walk backwards counting messages; start is the first message of the
	// window (oldest). Messages are already in chronological order.
	start := 0
	if len(msgs) > limit {
		start = len(msgs) - limit
	}
	return append([]llm.ChatMessage(nil), msgs[start:]...), nil
}

// GetHistoryBeforeForDisplay returns up to `limit` messages (including
// pre-compression) before beforeID, plus the total count of messages
// before beforeID (for has_more pagination).
// Unlike GetHistoryBefore which uses Replay() (replacing old messages with
// the compress summary), this uses ReplayForDisplay() which preserves all
// messages from the append-only session_messages table.
//
// total is the count of messages with id < beforeID — not the full session
// count — so has_more = (total > len(returned)) converges to false at the
// earliest page instead of staying true forever.
func (s *SessionService) GetHistoryBeforeForDisplay(tenantID int64, beforeID int64, limit int) ([]llm.ChatMessage, int, error) {
	if limit <= 0 {
		return nil, 0, nil
	}
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	conn, err := s.conn()
	if err != nil {
		return nil, 0, err
	}
	replay, total, err := replayForDisplayWindow(conn, tenantID, beforeID, int64(limit))
	if err != nil {
		return nil, 0, err
	}
	if total == 0 {
		return nil, 0, nil
	}
	return replay.Messages, total, nil
}

// GetAllMessages retrieves all non-display-only messages for a tenant.
// Used by memory consolidation and context building.
//
// Design decision: display_only messages (e.g. cron task results) are intentionally
// excluded because they are produced by an independent agent loop with no shared
// conversation context. Including them in consolidation would inject unrelated content
// into the user's long-term memory summary. If future features need to retrieve cron
// execution history, a dedicated query (without the display_only filter) should be added.
func (s *SessionService) GetAllMessages(tenantID int64) ([]llm.ChatMessage, error) {
	replay, err := s.Replay(tenantID)
	if err != nil {
		return nil, err
	}
	return replay.Messages, nil
}

// GetMessagesCount returns the number of active messages for a tenant.
// Uses a checkpoint-aware SQL count instead of full Replay() to avoid
// deserializing all control records just to count messages.
func (s *SessionService) GetMessagesCount(tenantID int64) (int, error) {
	return s.countActiveMessages(tenantID, false)
}

// GetUserMessageCount returns the number of user-role messages for a tenant.
// Used by consolidation logic to count conversation turns, not raw message rows
// (which include tool calls, assistant iterations, etc.).
// Excludes display_only messages (cron results).
func (s *SessionService) GetUserMessageCount(tenantID int64) (int, error) {
	return s.countActiveMessages(tenantID, true)
}

// Clear removes all messages for a tenant
func (s *SessionService) Clear(tenantID int64) error {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	conn, err := s.conn()
	if err != nil {
		return err
	}
	// Delete dependent tables first (no FK cascade when foreign_keys=OFF).
	_, _ = conn.Exec("DELETE FROM session_timeline WHERE tenant_id = ?", tenantID)
	_, _ = conn.Exec("DELETE FROM iteration_history WHERE tenant_id = ?", tenantID)
	result, err := conn.Exec("DELETE FROM session_messages WHERE tenant_id = ?", tenantID)
	if err != nil {
		return fmt.Errorf("clear session messages: %w", err)
	}
	rows, _ := result.RowsAffected()
	log.WithFields(log.Fields{
		"tenant_id": tenantID,
		"messages":  rows,
	}).Debug("Session messages cleared")
	return nil
}

// UpdateMessageContent updates the content of the Nth message (0-indexed) for a tenant.
// Used by observation masking to persist masked content back to session.
func (s *SessionService) UpdateMessageContent(tenantID int64, messageIndex int, content string) error {
	return s.UpdateMessageContentNonDisplayOnly(tenantID, messageIndex, content)
}

// UpdateMessageContentNonDisplayOnly updates the content of the Nth non-display-only message (0-indexed) for a tenant.
// The index corresponds to the ordering used by GetAllMessages (which excludes display_only messages).
// Used by context_edit persistence to sync in-memory edits back to the database.
func (s *SessionService) UpdateMessageContentNonDisplayOnly(tenantID int64, messageIndex int, content string) error {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	return s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		replay, err := replayWith(store, tenantID)
		if err != nil {
			return err
		}
		if messageIndex < 0 || messageIndex >= len(replay.Messages) {
			return fmt.Errorf("no non-display-only message found at index %d for tenant %d", messageIndex, tenantID)
		}
		msg := replay.Messages[messageIndex]
		msg.Content = content
		occurrence := 0
		for i := 0; i < messageIndex; i++ {
			if replay.Messages[i].ID == msg.ID {
				occurrence++
			}
		}
		_, err = appendControlWith(store, tenantID, HistoryRecordContextEdit, msg.ID, MessageMutations{Mutations: []MessageMutation{{TargetHistoryID: msg.ID, TargetOccurrence: occurrence, Message: msg}}})
		return err
	})
}

// UpdateUserMessageContextTokens sets the context_tokens field on the most recent
// user-role message for a tenant. This records the exact API prompt_tokens at the
// time that user message was sent, enabling precise token accounting for rewind.
func (s *SessionService) UpdateUserMessageContextTokens(tenantID int64, promptTokens int64) error {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	conn, err := s.conn()
	if err != nil {
		return err
	}
	result, err := conn.Exec(`
UPDATE session_messages SET context_tokens = ?
WHERE id = (
SELECT id FROM session_messages
WHERE tenant_id = ? AND role = 'user' AND COALESCE(display_only, 0) = 0
ORDER BY id DESC LIMIT 1
)
`, promptTokens, tenantID)
	if err != nil {
		return fmt.Errorf("update user message context_tokens: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// GetLastUserMessageContextTokens returns the context_tokens of the most recent
// non-display-only user message for a tenant. Used by rewind to restore accurate
// token state. Returns (0, nil) if no user message or context_tokens is 0.
func (s *SessionService) GetLastUserMessageContextTokens(tenantID int64) (int64, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	conn, err := s.conn()
	if err != nil {
		return 0, err
	}
	var tokens sql.NullInt64
	err = conn.QueryRow(`
SELECT context_tokens FROM session_messages
WHERE tenant_id = ? AND role = 'user' AND COALESCE(display_only, 0) = 0
ORDER BY id DESC LIMIT 1
`, tenantID).Scan(&tokens)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("get last user message context_tokens: %w", err)
	}
	if tokens.Valid {
		return tokens.Int64, nil
	}
	return 0, nil
}

// GetLastUserMessageContent returns the content of the most recent
// non-display-only, non-internal user message in this tenant's session.
// Used by /continue and shutdown-resume to verify there is a turn to resume.
// Returns ("", nil) when the tenant has no resumable user message.
//
// internal_only rows are filtered: view_image follow-up injections ride the
// user role with the triggering message's turn (v67) and must not be picked
// as resume content.
func (s *SessionService) GetLastUserMessageContent(tenantID int64) (string, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	conn, err := s.conn()
	if err != nil {
		return "", err
	}
	var content string
	err = conn.QueryRow(`
SELECT content FROM session_messages
WHERE tenant_id = ? AND role = 'user' AND COALESCE(display_only, 0) = 0 AND COALESCE(internal_only, 0) = 0
ORDER BY id DESC LIMIT 1
`, tenantID).Scan(&content)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get last user message content: %w", err)
	}
	return content, nil
}

// GetLastAssistantPreview returns the truncated text of the most recent FINAL
// assistant reply. The reply text lives in iteration_history: the assistant
// rows in session_messages are frequently empty placeholders (tool-only
// iterations), which made a session_messages-based query return "" and the
// push body fall back to "本轮回复已完成".
func (s *SessionService) GetLastAssistantPreview(tenantID int64, maxRunes int) (string, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	conn, err := s.conn()
	if err != nil {
		return "", err
	}
	var content string
	err = conn.QueryRow(`
	SELECT content FROM iteration_history
	WHERE tenant_id = ? AND content <> ''
  AND turn_id = (SELECT COALESCE(MAX(turn_id), 0) FROM iteration_history WHERE tenant_id = ?)
	ORDER BY iteration DESC LIMIT 1`, tenantID, tenantID).Scan(&content)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get last assistant preview: %w", err)
	}
	return truncate(content, maxRunes), nil
}

// HasAssistantReplyAfterLastUser checks whether the last user message in
// this tenant's session already has a subsequent final assistant reply (no
// tool calls). Used by resume flows to detect turns that completed naturally
// between shutdown collection and cancel() — if so, the resume is skipped.
//
// Note: The (tool_calls IS NULL OR tool_calls = ”) filter matches only
// final text replies. If a provider returns content + tool_calls in the
// same message as the final reply, this check would miss it — but that's
// safe: the re-injected turn is idempotent. The worst case is a duplicate
// turn, not data loss.
//
// The anchor subquery filters internal_only the same way
// GetLastUserMessageContent does, so both resume-flow checks anchor on the
// same "last real user message" (view_image follow-up injections ride the
// user role). Behavior is equivalent either way today — an injection row
// always shares its turn and can never follow that turn's final reply — but
// keeping one anchor definition avoids depending on that cross-function
// invariant.
func (s *SessionService) HasAssistantReplyAfterLastUser(tenantID int64) (bool, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	conn, err := s.conn()
	if err != nil {
		return false, err
	}
	var count int
	err = conn.QueryRow(`
SELECT COUNT(*) FROM session_messages sm
WHERE sm.tenant_id = ?
  AND sm.role = 'assistant'
  AND COALESCE(sm.display_only, 0) = 0
  AND (sm.tool_calls IS NULL OR sm.tool_calls = '')
  AND COALESCE(sm.content, '') <> '[interrupted]'
  AND COALESCE(sm.content, '') NOT LIKE '[interrupted] %'
  AND sm.id > (
    SELECT sm2.id FROM session_messages sm2
    WHERE sm2.tenant_id = ? AND sm2.role = 'user' AND COALESCE(sm2.display_only, 0) = 0
		AND COALESCE(sm2.internal_only, 0) = 0
    ORDER BY sm2.id DESC LIMIT 1
  )
`, tenantID, tenantID).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("has assistant reply after last user: %w", err)
	}
	return count > 0, nil
}

// GetMaxTurnID returns the highest turn_id for a tenant across BOTH
// session_messages and iteration_history. Used by chatProcessLoop to restore
// the per-session turn ID counter after a server restart, ensuring turn_id
// remains globally monotonic.
//
// It MUST include iteration_history: rewind truncates session_messages but (before
// the v56 fix) left orphaned iteration_history rows behind; restoring from
// session_messages alone would reuse those orphaned turn_ids and mix stale
// iterations into new turns. Taking the max over both tables keeps the counter
// past any orphaned turn_id.
// Returns 0 if neither table has a turn_id (new or legacy sessions).
func (s *SessionService) GetMaxTurnID(tenantID int64) (uint64, error) {
	conn, err := s.conn()
	if err != nil {
		return 0, err
	}
	var msgMax sql.NullInt64
	if err := conn.QueryRow(
		"SELECT MAX(turn_id) FROM session_messages WHERE tenant_id = ?", tenantID,
	).Scan(&msgMax); err != nil {
		return 0, fmt.Errorf("get max turn_id: %w", err)
	}
	var iterMax sql.NullInt64
	if err := conn.QueryRow(
		"SELECT MAX(turn_id) FROM iteration_history WHERE tenant_id = ?", tenantID,
	).Scan(&iterMax); err != nil {
		return 0, fmt.Errorf("get max iteration turn_id: %w", err)
	}
	max := uint64(0)
	if msgMax.Valid {
		max = uint64(msgMax.Int64)
	}
	if iterMax.Valid && uint64(iterMax.Int64) > max {
		max = uint64(iterMax.Int64)
	}
	return max, nil
}

// GetLastUserTurnID returns the turn_id of the LAST non-display-only user
// message in the session. A restart-resumed Run (InjectInboundResume) reuses
// this turn id so the interrupted work and the resumed work belong to ONE turn
// — the frontend renders a single assistant block instead of one per restart.
// Returns 0 when the session has no user message or the last one predates
// turn_id stamping (legacy rows) — the caller then falls back to allocating a
// fresh turn id.
func (s *SessionService) GetLastUserTurnID(tenantID int64) (uint64, error) {
	conn, err := s.conn()
	if err != nil {
		return 0, err
	}
	var turnID sql.NullInt64
	if err := conn.QueryRow(`
		SELECT turn_id FROM session_messages
		WHERE tenant_id = ? AND role = 'user' AND COALESCE(display_only, 0) = 0
		ORDER BY id DESC LIMIT 1
	`, tenantID).Scan(&turnID); err != nil {
		if err == sql.ErrNoRows {
			return 0, nil
		}
		return 0, fmt.Errorf("get last user turn_id: %w", err)
	}
	if !turnID.Valid || turnID.Int64 <= 0 {
		return 0, nil
	}
	return uint64(turnID.Int64), nil
}

// GetMaxIterationForTurn returns the highest iteration number recorded for a
// turn in iteration_history. A restart-resumed Run uses it to CONTINUE the
// interrupted turn's iteration numbering (IterationStart offset): iteration
// numbers are turn-scoped ((turn_id, iteration) uniqueness), so restarting at 1
// would collide with the interrupted Run's records and break the frontend's
// per-turn iteration advance/merge checks. Returns 0 when the turn has no
// records (fresh turn — a resume of a turn interrupted before its first
// iteration snapshot).
func (s *SessionService) GetMaxIterationForTurn(tenantID int64, turnID uint64) (int, error) {
	conn, err := s.conn()
	if err != nil {
		return 0, err
	}
	var maxIter sql.NullInt64
	if err := conn.QueryRow(
		"SELECT MAX(iteration) FROM iteration_history WHERE tenant_id = ? AND turn_id = ?",
		tenantID, turnID,
	).Scan(&maxIter); err != nil {
		return 0, fmt.Errorf("get max iteration for turn: %w", err)
	}
	if !maxIter.Valid || maxIter.Int64 < 0 {
		return 0, nil
	}
	return int(maxIter.Int64), nil
}

// SetTenantCWD / GetTenantCWD 已迁移到 TenantService（v71 每会话一个 DB 拆分）：
// tenants 是主库表，而 SessionService 现在绑定会话库 —— CWD 读写经 TenantService
// （主库）进行。见 tenant.go 的 TenantService.SetTenantCWD / GetTenantCWD。

// HasLegacyRows reports whether tenantID has ANY rows in this DB's
// session_messages or iteration_history (existence probe — index-backed,
// constant time per table regardless of table size).
//
// Used by the per-session DB split (v71) to decide whether a legacy-database
// copy is needed at all: a BRAND-NEW session has zero rows in the main DB and
// must never pay the ATTACH+copy cost (2026-09-30 production incident — new-
// session creation failed with SQLITE_IOERR_SHORT_READ because the
// unconditional ATTACH hit a broken main-DB WAL state). The probe deliberately
// runs through this service's existing (warm) connection — the same path the
// rest of the server uses — never through a fresh ATTACH.
func (s *SessionService) HasLegacyRows(tenantID int64) (bool, error) {
	conn, err := s.conn()
	if err != nil {
		return false, err
	}
	var n int
	if err := conn.QueryRow(`
		SELECT (SELECT EXISTS(SELECT 1 FROM session_messages WHERE tenant_id = ? LIMIT 1))
		     + (SELECT EXISTS(SELECT 1 FROM iteration_history WHERE tenant_id = ? LIMIT 1))
	`, tenantID, tenantID).Scan(&n); err != nil {
		return false, fmt.Errorf("probe legacy rows: %w", err)
	}
	return n > 0, nil
}

// LatestPreview returns the preview text for a session: the latest
// user/assistant non-display-only message, truncated to 256 bytes in SQL —
// the exact semantics the ListUserChats subquery used before the per-session
// DB split (v71). The write path (TenantSession append hooks) mirrors this:
// an eligible append IS the latest eligible row (ids are monotonic), so it
// updates tenants.preview directly with the message content.
func (s *SessionService) LatestPreview(tenantID int64) (string, error) {
	conn, err := s.conn()
	if err != nil {
		return "", err
	}
	var preview sql.NullString
	err = conn.QueryRow(`
		SELECT substr(content, 1, 256) FROM session_messages
		WHERE tenant_id = ? AND role IN ('user', 'assistant') AND COALESCE(display_only, 0) = 0
		ORDER BY id DESC LIMIT 1`, tenantID).Scan(&preview)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("query latest preview message: %w", err)
	}
	if preview.Valid {
		return preview.String, nil
	}
	return "", nil
}

// SearchMessages performs a bounded read-only scan over visible user/assistant
// messages in this session database for Layer 2 deep recall.
func (s *SessionService) SearchMessages(ctx context.Context, tenantID int64, query string, limit int) ([]SessionMessageMatch, error) {
	raw := strings.TrimSpace(query)
	if raw == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 3
	}
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}

	tokens := ftsutil.RawTokens(raw)
	if len(tokens) > 8 {
		tokens = tokens[:8]
	}

	var where strings.Builder
	args := []any{tenantID}
	where.WriteString(`
		tenant_id = ?
		AND role IN ('user', 'assistant')
		AND COALESCE(display_only, 0) = 0
		AND COALESCE(internal_only, 0) = 0
		AND COALESCE(record_type, 'message') = 'message'
		AND TRIM(content) != ''
	`)
	if len(tokens) == 0 {
		where.WriteString(` AND LOWER(content) LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeSQLiteLike(strings.ToLower(raw))+"%")
	} else {
		for _, tok := range tokens {
			where.WriteString(` AND LOWER(content) LIKE ? ESCAPE '\'`)
			args = append(args, "%"+escapeSQLiteLike(strings.ToLower(tok))+"%")
		}
	}
	args = append(args, limit)

	rows, err := conn.QueryContext(ctx, `
		SELECT id, COALESCE(turn_id, 0), role, content, COALESCE(CAST(created_at AS TEXT), '')
		  FROM session_messages
		 WHERE `+where.String()+`
		 ORDER BY id DESC
		 LIMIT ?
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("search session messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var matches []SessionMessageMatch
	for rows.Next() {
		var m SessionMessageMatch
		var content string
		if scanErr := rows.Scan(&m.MessageID, &m.TurnID, &m.Role, &content, &m.CreatedAt); scanErr != nil {
			continue
		}
		m.Snippet = common.ExtractMatchSnippet(content, raw, tokens, common.SessionCatalogSnippetMaxRunes)
		matches = append(matches, m)
	}
	return matches, rows.Err()
}

// PeekMessagesAroundTurn returns a compact chronological window of user/assistant
// messages centered around turnID (or the latest messages when turnID == 0).
func (s *SessionService) PeekMessagesAroundTurn(ctx context.Context, tenantID int64, turnID uint64, radius int) ([]SessionPeekMessage, error) {
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}
	if radius <= 0 {
		radius = 2
	}
	if radius > 8 {
		radius = 8
	}

	const basePred = `
		tenant_id = ?
		AND role IN ('user', 'assistant')
		AND COALESCE(display_only, 0) = 0
		AND COALESCE(internal_only, 0) = 0
		AND COALESCE(record_type, 'message') = 'message'
		AND TRIM(content) != ''
	`

	scanPeekRows := func(rows *sql.Rows, matchedTurn uint64) ([]SessionPeekMessage, error) {
		defer func() { _ = rows.Close() }()
		var out []SessionPeekMessage
		for rows.Next() {
			var m SessionPeekMessage
			var rawContent string
			if scanErr := rows.Scan(&m.ID, &m.TurnID, &m.Role, &rawContent, &m.CreatedAt); scanErr != nil {
				continue
			}
			m.Content = common.NormalizeCatalogText(rawContent, 600)
			m.Matched = matchedTurn > 0 && m.TurnID == matchedTurn
			out = append(out, m)
		}
		return out, rows.Err()
	}

	if turnID > 0 {
		var minID, maxID sql.NullInt64
		_ = conn.QueryRowContext(ctx, `
			SELECT MIN(id), MAX(id) FROM session_messages
			 WHERE `+basePred+` AND turn_id = ?
		`, tenantID, turnID).Scan(&minID, &maxID)

		if minID.Valid && maxID.Valid {
			beforeRows, bErr := conn.QueryContext(ctx, `
				SELECT id, COALESCE(turn_id, 0), role, content, COALESCE(CAST(created_at AS TEXT), '')
				  FROM session_messages
				 WHERE `+basePred+` AND id < ?
				 ORDER BY id DESC LIMIT ?
			`, tenantID, minID.Int64, radius)
			var before []SessionPeekMessage
			if bErr == nil {
				before, _ = scanPeekRows(beforeRows, turnID)
				slices.Reverse(before)
			}

			midRows, mErr := conn.QueryContext(ctx, `
				SELECT id, COALESCE(turn_id, 0), role, content, COALESCE(CAST(created_at AS TEXT), '')
				  FROM session_messages
				 WHERE `+basePred+` AND id >= ? AND id <= ?
				 ORDER BY id ASC LIMIT 8
			`, tenantID, minID.Int64, maxID.Int64)
			var mid []SessionPeekMessage
			if mErr == nil {
				mid, _ = scanPeekRows(midRows, turnID)
			}

			afterRows, aErr := conn.QueryContext(ctx, `
				SELECT id, COALESCE(turn_id, 0), role, content, COALESCE(CAST(created_at AS TEXT), '')
				  FROM session_messages
				 WHERE `+basePred+` AND id > ?
				 ORDER BY id ASC LIMIT ?
			`, tenantID, maxID.Int64, radius)
			var after []SessionPeekMessage
			if aErr == nil {
				after, _ = scanPeekRows(afterRows, turnID)
			}

			combined := make([]SessionPeekMessage, 0, len(before)+len(mid)+len(after))
			combined = append(combined, before...)
			combined = append(combined, mid...)
			combined = append(combined, after...)
			return combined, nil
		}
	}

	// Fallback / turnID == 0: latest messages in chronological order
	window := max(6, radius*2+2)
	rows, err := conn.QueryContext(ctx, `
		SELECT id, COALESCE(turn_id, 0), role, content, COALESCE(CAST(created_at AS TEXT), '')
		  FROM session_messages
		 WHERE `+basePred+`
		 ORDER BY id DESC LIMIT ?
	`, tenantID, window)
	if err != nil {
		return nil, fmt.Errorf("peek latest session messages: %w", err)
	}
	latest, err := scanPeekRows(rows, 0)
	if err != nil {
		return nil, err
	}
	slices.Reverse(latest)
	return latest, nil
}

// IterationRecord is a structured iteration history entry (v54+).
// Replaces the Detail JSON blob — every intermediate assistant message now
// has its iteration data in a dedicated table row, not just the final message.

// RedactIterationTools 对 iteration_history.tools 这一 **JSON 列** 脱敏，并保证
// 「入参是合法 JSON ⇒ 出参仍是合法 JSON」：该列由前端/回放按 JSON 解析，写进非法
// JSON 比丢一次工具快照更糟。正常路径下 redact.Secrets 不会破坏 JSON（见
// redact.benignValue 的裸标量豁免 + maskLike 的引号配平），这里只是保险丝。
//
// 保险丝的兜底值是 JSON 字面量 null（既能当数组元素也能当整列值，解码侧一律按空处理），
// 绝不放回原文 —— 放回原文等于漏打码。
//
// 导出给 PG 后端复用（storage/pg_session.go），保证两个后端同一语义。
func RedactIterationTools(raw string) string {
	// 2026-11-10 用户裁定：存储原版。此函数保留为 identity（PG 后端仍调用它，
	// 但不再做任何替换）；脱敏只在出站到前端/飞书的路径上做。
	return raw
}

// AppendIterationHistory inserts a single iteration record linked to a message.
func (s *SessionService) AppendIterationHistory(tenantID int64, msgID int64, turnID uint64, rec IterationRecord) error {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	content := rec.Content
	reasoning := rec.Reasoning
	tools := RedactIterationTools(rec.Tools)
	now := time.Now()
	return s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		if _, err := store.Exec(`
			INSERT INTO iteration_history (message_id, tenant_id, turn_id, iteration, content, reasoning, tools, tokens, ttft_ms, tokens_per_sec, total_ms, tpot_ms, input_tokens, cached_tokens, model, subscription_id, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, msgID, tenantID, turnID, rec.Iteration, content, reasoning, tools, rec.Tokens, rec.TTFTMs, rec.TokensPerSec, rec.TotalMs, rec.TPOTMs, rec.InputTokens, rec.CachedTokens, rec.Model, rec.SubscriptionID, canonicalTimestamp(now)); err != nil {
			return fmt.Errorf("append iteration_history: %w", err)
		}
		tlRec := rec
		tlRec.MessageID = msgID
		tlRec.TurnID = turnID
		tlRec.Tools = tools
		tlRec.CreatedAt = now
		summaryJSON, detailJSON := buildIterationTimelinePayloads(tlRec)
		if _, err := upsertIterationTimelineWith(store, tenantID, turnID, rec.Iteration, summaryJSON, detailJSON, now); err != nil {
			return err
		}
		return nil
	})
}

// AppendIterationHistories writes many iteration records, in order.
//
// SQLite is local, so a plain loop is already fast; the method exists so callers
// that copy a whole session's history (fork) have one code path, and so a
// remote backend can pipeline instead (see pgSessionStore).
func (s *SessionService) AppendIterationHistories(tenantID int64, recs []IterationRecord) error {
	for i, rec := range recs {
		if err := s.AppendIterationHistory(tenantID, rec.MessageID, rec.TurnID, rec); err != nil {
			return fmt.Errorf("append iteration_history item %d: %w", i, err)
		}
	}
	return nil
}

// AppendIterationTool 把一个工具快照（序列化 JSON 对象）追加进 iteration_history
// 中【已存在】的 (turn_id, iteration) 记录的 tools JSON 数组尾部。
//
// 为什么需要它（2026-09-30 pre_turn_end 合成工具丢失事故）：turn 尾部的合成工具
// （bg task / cron / hook 的 pre_turn_end 通知）在 content-only 迭代快照落库
// **之后**注入（handleFinalResponse → snapshotCompletedIteration 先写库，然后
// maybeContinueTurn → injectSyntheticToolPair 才把工具塞进内存
// structuredProgress.CompletedTools——而该内存态马上被 beginIteration 清空）。
// 没有本方法时 iteration_history 的 tools JSON 永远缺这个工具 ⇒ 刷新/切会话后
// 前端再也渲染不出来。
//
// found=false（记录不存在）是**正常业务结果**，不是错误：
//   - 迭代中途注入（bg task / cron 在 Run 进行中投递）时该迭代的快照尚未写库，
//     工具会随后续 snapshotCompletedIteration 正常写入——两条路径互斥，永不双写；
//   - 无持久化配置的 Run 根本不会走到这里（调用方先判 structuredProgress）。
//
// toolJSON 必须是合法的 JSON 对象（单个工具快照）；存在值不是 JSON 数组时返回
// 错误而非覆盖——绝不破坏已有数据。
func (s *SessionService) AppendIterationTool(tenantID int64, turnID uint64, iteration int, toolJSON string) (bool, error) {
	if !json.Valid([]byte(toolJSON)) {
		return false, fmt.Errorf("append iteration tool: toolJSON is not valid JSON")
	}
	// 写入侧脱敏：tools 数组里的工具快照同样是凭据明文来源。**前置 json.Valid 不被绕过**：
	// 先验入参（上一行），脱敏后再验一次出参 —— 保证落库的仍是合法 JSON。
	// 存储原版：tool JSON 不做写入侧脱敏（2026-11-10 用户裁定）。
	if !json.Valid([]byte(toolJSON)) {
		return false, fmt.Errorf("append iteration tool: redaction produced invalid JSON")
	}
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	conn, err := s.conn()
	if err != nil {
		return false, err
	}
	var existing sql.NullString
	err = conn.QueryRow(
		"SELECT tools FROM iteration_history WHERE tenant_id = ? AND turn_id = ? AND iteration = ?",
		tenantID, turnID, iteration,
	).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("append iteration tool: read tools: %w", err)
	}
	arr := []json.RawMessage{}
	if existing.Valid && strings.TrimSpace(existing.String) != "" {
		if err := json.Unmarshal([]byte(existing.String), &arr); err != nil {
			return false, fmt.Errorf("append iteration tool: existing tools is not a JSON array (turn %d iter %d): %w", turnID, iteration, err)
		}
	}
	arr = append(arr, json.RawMessage(toolJSON))
	merged, err := json.Marshal(arr)
	if err != nil {
		return false, fmt.Errorf("append iteration tool: marshal merged array: %w", err)
	}
	result, err := conn.Exec(
		"UPDATE iteration_history SET tools = ? WHERE tenant_id = ? AND turn_id = ? AND iteration = ?",
		string(merged), tenantID, turnID, iteration,
	)
	if err != nil {
		return false, fmt.Errorf("append iteration tool: update: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows > 0 {
		if err := syncIterationTimelineFromHistory(conn, tenantID, turnID, iteration); err != nil {
			return false, err
		}
	}
	return rows > 0, nil
}

// GetIterationHistoryByTurn returns all iteration records for a given
// (tenant_id, turn_id) pair, ordered by iteration number. This is the
// ONLY query method used by ConvertMessagesToHistoryWithIterations.
func (s *SessionService) GetIterationHistoryByTurn(tenantID int64, turnID uint64) ([]IterationRecord, error) {
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(`
		SELECT message_id, turn_id, iteration, content, reasoning, tools, tokens, ttft_ms, tokens_per_sec, total_ms, tpot_ms, input_tokens, cached_tokens, model, subscription_id, COALESCE(created_at, '')
		FROM iteration_history
		WHERE tenant_id = ? AND turn_id = ?
		ORDER BY iteration ASC
	`, tenantID, turnID)
	if err != nil {
		return nil, fmt.Errorf("get iteration_history by turn: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanIterationRecords(rows)
}

// GetIterationHistoryBeforeRange 返回该 turn 中 **严格早于** beforeIter 的全部
// 迭代记录（iteration < beforeIter），按 iteration 升序。
//
// 语义边界（存储层只负责范围，不负责区域）：
//   - `iteration < beforeIter` 是**排他**边界 —— beforeIter 自身不在结果内
//     （它是调用方已持有窗口的最小迭代号；重复下发同号只会多做一次无用的
//     union，见 docs/plan-history-fold-windowing.md §3.2）。
//   - 服务端上层（区域段取回端点）拿到这批记录后自行做区域（fold run）划分与
//     窗口切段 —— 存储层不承担「区域原子」语义。
//   - tenant_id / turn_id 双重过滤：每会话独立 DB 下 tenant_id 恒为该会话
//     tenant（WHERE tenant_id=? 代码零改动的既有契约），turn_id 隔离同一会话内
//     的不同 turn。
//
// SELECT 列清单与 GetIterationHistoryByTurn **逐列一致**（含
// COALESCE(created_at, ”)：created_at 允许 NULL，直接 Scan 进 string 会报错），
// 并复用 scanIterationRecords —— 新增列时两处必须同步，否则扫描错位。
func (s *SessionService) GetIterationHistoryBeforeRange(tenantID int64, turnID uint64, beforeIter int) ([]IterationRecord, error) {
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(`
		SELECT message_id, turn_id, iteration, content, reasoning, tools, tokens, ttft_ms, tokens_per_sec, total_ms, tpot_ms, input_tokens, cached_tokens, model, subscription_id, COALESCE(created_at, '')
		FROM iteration_history
		WHERE tenant_id = ? AND turn_id = ? AND iteration < ?
		ORDER BY iteration ASC
	`, tenantID, turnID, beforeIter)
	if err != nil {
		return nil, fmt.Errorf("get iteration_history before range: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanIterationRecords(rows)
}

// GetIterationHistoryByNumber 按 (tenant_id, turn_id, iteration) 定位**单条**
// 迭代记录 —— 详情端点（POST /api/iteration_detail）的取回查询。
//
// iteration 列是 turn 内的逻辑唯一地址（1 起单调、续跑续接，见方案 §3.6）；
// 未命中返回 (zero, false, nil)：**「不存在」是正常业务结果**，不是错误 ——
// 上层据此返回 404（属主/存在性判断在 serverapp 层，存储层不构造 HTTP 语义）。
//
// ORDER BY id ASC LIMIT 1：若历史数据里同一 (turn, iteration) 意外出现多行
// （理论上不应发生），取最早写入的一行 —— 与 GetIterationHistoryByTurn 在
// 复合索引 (tenant_id, turn_id, iteration) 上的同键 tie-break 顺序（rowid 升序）
// 保持一致，避免同一数据两个查询给出不同答案。
func (s *SessionService) GetIterationHistoryByNumber(tenantID int64, turnID uint64, iteration int) (IterationRecord, bool, error) {
	conn, err := s.conn()
	if err != nil {
		return IterationRecord{}, false, err
	}
	var rec IterationRecord
	var createdAt string
	err = conn.QueryRow(`
		SELECT message_id, turn_id, iteration, content, reasoning, tools, tokens, ttft_ms, tokens_per_sec, total_ms, tpot_ms, input_tokens, cached_tokens, model, subscription_id, COALESCE(created_at, '')
		FROM iteration_history
		WHERE tenant_id = ? AND turn_id = ? AND iteration = ?
		ORDER BY id ASC LIMIT 1
	`, tenantID, turnID, iteration).Scan(
		&rec.MessageID, &rec.TurnID, &rec.Iteration, &rec.Content, &rec.Reasoning, &rec.Tools,
		&rec.Tokens, &rec.TTFTMs, &rec.TokensPerSec, &rec.TotalMs, &rec.TPOTMs,
		&rec.InputTokens, &rec.CachedTokens, &rec.Model, &rec.SubscriptionID, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return IterationRecord{}, false, nil
	}
	if err != nil {
		return IterationRecord{}, false, fmt.Errorf("get iteration_history by number: %w", err)
	}
	rec.CreatedAt = parseIterationTime(createdAt)
	return rec, true, nil
}

// GetIterationHistoryByTurns 批量查询多个 turn 的 iteration_history —— 一次
// IN 查询替代循环单查。history 接口原来对每个 turn 单查一次 DB（100 条消息
// 可能 10-30 个 turn → 10-30 次 SQLite 查询），是接口慢的主要根源。
func (s *SessionService) GetIterationHistoryByTurns(tenantID int64, turnIDs []uint64) (map[uint64][]IterationRecord, error) {
	result := make(map[uint64][]IterationRecord)
	if len(turnIDs) == 0 {
		return result, nil
	}
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}
	placeholders := make([]string, len(turnIDs))
	args := make([]any, 0, len(turnIDs)+1)
	args = append(args, tenantID)
	for i, id := range turnIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	query := fmt.Sprintf(`
		SELECT message_id, turn_id, iteration, content, reasoning, tools, tokens, ttft_ms, tokens_per_sec, total_ms, tpot_ms, input_tokens, cached_tokens, model, subscription_id, COALESCE(created_at, '')
		FROM iteration_history
		WHERE tenant_id = ? AND turn_id IN (%s)
		ORDER BY turn_id ASC, iteration ASC
	`, strings.Join(placeholders, ","))
	rows, err := conn.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("get iteration_history by turns: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rec IterationRecord
		var createdAt string
		if err := rows.Scan(&rec.MessageID, &rec.TurnID, &rec.Iteration, &rec.Content, &rec.Reasoning, &rec.Tools, &rec.Tokens, &rec.TTFTMs, &rec.TokensPerSec, &rec.TotalMs, &rec.TPOTMs, &rec.InputTokens, &rec.CachedTokens, &rec.Model, &rec.SubscriptionID, &createdAt); err != nil {
			continue
		}
		rec.CreatedAt = parseIterationTime(createdAt)
		result[rec.TurnID] = append(result[rec.TurnID], rec)
	}
	return result, rows.Err()
}

// GetSyntheticPairRowsByTurn 返回该 turn 的【注入型】合成工具对候选行：
// 带 tool_calls 的 assistant 行 + tool 结果行（时间序）。
//
// 供 /api/regions、/api/iteration_detail 的旧数据修复（channel.
// MergeSyntheticPairsIntoSegment/IntoRecord）使用：Fix A 之前的数据
// iteration_history.tools 缺注入型工具，需从 session_messages 的工具对补回。
//
// 过滤条件：record_type='message' AND display_only=0 AND internal_only=0 ——
// 注入型工具对是正常 LLM 上下文行；display_only（cron 结果展示行）与
// internal_only（多模态注入载体）不参与工具对合并。assistant 行只在 SQL 层
// 粗过滤 tool_calls 非空（大 turn 上把行数从「全部消息」压到「每迭代两行」），
// 合成名单（恰好一个调用 + IsSyntheticToolName）由 channel 层判定 —— 名单
// 演进不在 SQL 里重复。
//
// 返回行只填充合并所需字段（ID/Role/Content/ToolCallID/ToolName/ToolCalls/
// TurnID/Timestamp），不经过 Replay 折叠 —— 工具对是 append-only 的普通
// message 行，压缩快照不可能吞掉它们。
func (s *SessionService) GetSyntheticPairRowsByTurn(tenantID int64, turnID uint64) ([]llm.ChatMessage, error) {
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(`
		SELECT id, role, content, COALESCE(tool_call_id, ''), COALESCE(tool_name, ''),
		       COALESCE(tool_calls, ''), COALESCE(turn_id, 0), COALESCE(created_at, ''),
		       COALESCE(iteration, 0)
		FROM session_messages
		WHERE tenant_id = ? AND turn_id = ? AND record_type = 'message'
		  AND display_only = 0 AND internal_only = 0
		  AND ((role = 'assistant' AND tool_calls IS NOT NULL AND tool_calls != '' AND tool_calls != '[]')
		    OR role = 'tool')
		ORDER BY id ASC
	`, tenantID, turnID)
	if err != nil {
		return nil, fmt.Errorf("get synthetic pair rows by turn: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var msgs []llm.ChatMessage
	for rows.Next() {
		var m llm.ChatMessage
		var toolCalls, createdAt string
		if err := rows.Scan(&m.ID, &m.Role, &m.Content, &m.ToolCallID, &m.ToolName, &toolCalls, &m.TurnID, &createdAt, &m.Iteration); err != nil {
			continue // 单行损坏跳过（与 scanIterationRecords 同纪律），不阻塞整段回放
		}
		m.Timestamp = parseSQLiteTime(createdAt)
		if m.Role == "assistant" && toolCalls != "" {
			// 与读取路径（history.go replay）同款解析；损坏 JSON 的行无法识别为
			// 工具对候选 → 跳过（其配对 tool 行只是多一条无人引用的结果映射）。
			if err := json.Unmarshal([]byte(toolCalls), &m.ToolCalls); err != nil {
				continue
			}
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate synthetic pair rows: %w", err)
	}
	return msgs, nil
}

// GetIterationAnchorsByTurn 返回该 turn 全部迭代的轻量锚点（iteration +
// created_at）—— 把工具对注入时刻映射到迭代号的唯一依据（锚定规则与
// channel.MergeSyntheticToolPairs 完全一致：channel.anchorPairRecord）。
//
// ⚠️ 记录只填 Iteration/CreatedAt 两字段，其余零值 —— 只作锚点，绝不能
// 当完整迭代记录装配（content/tools 大字段正是折叠视图要省的；detail/
// regions 端点拉全量就违背了按需取回的设计）。
func (s *SessionService) GetIterationAnchorsByTurn(tenantID int64, turnID uint64) ([]IterationRecord, error) {
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(`
		SELECT iteration, COALESCE(created_at, '')
		FROM iteration_history
		WHERE tenant_id = ? AND turn_id = ?
		ORDER BY iteration ASC
	`, tenantID, turnID)
	if err != nil {
		return nil, fmt.Errorf("get iteration anchors by turn: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var anchors []IterationRecord
	for rows.Next() {
		var rec IterationRecord
		var createdAt string
		if err := rows.Scan(&rec.Iteration, &createdAt); err != nil {
			continue
		}
		rec.CreatedAt = parseIterationTime(createdAt)
		anchors = append(anchors, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate iteration anchors: %w", err)
	}
	return anchors, nil
}

func scanIterationRecords(rows *sql.Rows) ([]IterationRecord, error) {
	var records []IterationRecord
	for rows.Next() {
		var rec IterationRecord
		var createdAt string
		if err := rows.Scan(&rec.MessageID, &rec.TurnID, &rec.Iteration, &rec.Content, &rec.Reasoning, &rec.Tools, &rec.Tokens, &rec.TTFTMs, &rec.TokensPerSec, &rec.TotalMs, &rec.TPOTMs, &rec.InputTokens, &rec.CachedTokens, &rec.Model, &rec.SubscriptionID, &createdAt); err != nil {
			continue
		}
		rec.CreatedAt = parseIterationTime(createdAt)
		records = append(records, rec)
	}
	return records, rows.Err()
}

// GetAllIterationHistory returns ALL iteration records for a tenant, ordered by
// (turn_id, iteration). Used by session export to include per-iteration
// TTFT/TPOT/tokens/timing for every completed iteration.
func (s *SessionService) GetAllIterationHistory(tenantID int64) ([]IterationRecord, error) {
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(`
		SELECT message_id, turn_id, iteration, content, reasoning, tools, tokens, ttft_ms, tokens_per_sec, total_ms, tpot_ms, input_tokens, cached_tokens, model, subscription_id, COALESCE(created_at, '')
		FROM iteration_history
		WHERE tenant_id = ?
		ORDER BY turn_id ASC, iteration ASC
	`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("get all iteration_history: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanIterationRecords(rows)
}

// ── Tenant usage aggregation (v59) ─────────────────────────────────────────
//
// iteration_history now carries input_tokens / cached_tokens / model per
// iteration, making it the single source for usage & perf aggregation. The
// helpers below answer "what did this session consume / how did it perform"
// without a separate session-level ledger.

// UsageModelRow is a per-(subscription, model) usage breakdown
// (GROUP BY subscription_id, model — v62 model-subscription integration).

// UsageIterationRow is a single recent iteration's usage/perf record.

// TenantUsageStats aggregates a session's usage & performance from
// iteration_history (plus tenant watermark / metadata).

// GetTenantUsageStats aggregates usage & perf stats for a tenant from
// iteration_history, tenant_state and tenants. recentLimit caps the
// RecentIterations detail rows (0 = default 20, negative = skip).
func (s *SessionService) GetTenantUsageStats(tenantID int64, recentLimit int) (*TenantUsageStats, error) {
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}
	stats := &TenantUsageStats{}

	// Main aggregate. NULLIF excludes unrecorded zeros (pre-v59 rows /
	// non-streaming iterations) from the averages so they don't skew means.
	err = conn.QueryRow(`
		SELECT COUNT(*), COUNT(DISTINCT turn_id),
		       COALESCE(SUM(input_tokens), 0), COALESCE(SUM(tokens), 0), COALESCE(SUM(cached_tokens), 0),
		       COALESCE(SUM(total_ms), 0),
		       COALESCE(AVG(NULLIF(ttft_ms, 0)), 0), COALESCE(AVG(NULLIF(tpot_ms, 0)), 0), COALESCE(AVG(NULLIF(tokens_per_sec, 0)), 0),
		       COALESCE(MIN(created_at), ''), COALESCE(MAX(created_at), '')
		FROM iteration_history WHERE tenant_id = ?
	`, tenantID).Scan(
		&stats.IterationCount, &stats.TurnCount,
		&stats.InputTokens, &stats.OutputTokens, &stats.CachedTokens,
		&stats.LLMTotalMs,
		&stats.AvgTTFTMs, &stats.AvgTPOTMs, &stats.AvgTokensPerSec,
		&stats.FirstIterationAt, &stats.LastIterationAt,
	)
	if err != nil {
		return nil, fmt.Errorf("get tenant usage stats: %w", err)
	}

	// Per-(subscription, model) breakdown. model='' rows are pre-v59 history
	// (before the model column existed) — they have no model attribution and no
	// input/cached data, showing as a nameless "in=0 all-out" entry that drowns
	// the real models. Exclude them from the per-model split (they still count
	// toward the main aggregate above). subscription_id='' is pre-v62 history —
	// grouped under the empty subscription (model-only attribution).
	modelRows, err := conn.Query(`
		SELECT COALESCE(subscription_id, ''), COALESCE(model, ''), COUNT(*), COUNT(DISTINCT turn_id),
		       COALESCE(SUM(input_tokens), 0), COALESCE(SUM(tokens), 0), COALESCE(SUM(cached_tokens), 0),
		       COALESCE(AVG(NULLIF(ttft_ms, 0)), 0), COALESCE(AVG(NULLIF(tpot_ms, 0)), 0)
		FROM iteration_history WHERE tenant_id = ? AND model != ''
		GROUP BY subscription_id, model ORDER BY SUM(input_tokens) + SUM(tokens) DESC
	`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("get tenant usage by model: %w", err)
	}
	defer func() { _ = modelRows.Close() }()
	for modelRows.Next() {
		var r UsageModelRow
		if err := modelRows.Scan(&r.SubscriptionID, &r.Model, &r.Iterations, &r.Turns, &r.InputTokens, &r.OutputTokens, &r.CachedTokens, &r.AvgTTFTMs, &r.AvgTPOTMs); err != nil {
			continue
		}
		stats.ByModel = append(stats.ByModel, r)
	}
	if err := modelRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tenant usage by model: %w", err)
	}
	if err := modelRows.Close(); err != nil {
		return nil, fmt.Errorf("close tenant usage by model rows: %w", err)
	}

	// Recent iterations (newest first, then chronological for display).
	if recentLimit != 0 {
		if recentLimit < 0 || recentLimit > 500 {
			recentLimit = 500
		} else if recentLimit < 1 {
			recentLimit = 20
		}
		iterRows, err := conn.Query(`
			SELECT turn_id, iteration, input_tokens, tokens, cached_tokens, ttft_ms, tpot_ms, tokens_per_sec, total_ms, COALESCE(model, ''), COALESCE(created_at, ''), COALESCE(subscription_id, '')
			FROM iteration_history WHERE tenant_id = ?
			ORDER BY id DESC LIMIT ?
		`, tenantID, recentLimit)
		if err != nil {
			return nil, fmt.Errorf("get recent iterations: %w", err)
		}
		defer func() { _ = iterRows.Close() }()
		for iterRows.Next() {
			var r UsageIterationRow
			if err := iterRows.Scan(&r.TurnID, &r.Iteration, &r.InputTokens, &r.OutputTokens, &r.CachedTokens, &r.TTFTMs, &r.TPOTMs, &r.TokensPerSec, &r.TotalMs, &r.Model, &r.CreatedAt, &r.SubscriptionID); err != nil {
				continue
			}
			stats.RecentIterations = append(stats.RecentIterations, r)
		}
		if err := iterRows.Err(); err != nil {
			return nil, fmt.Errorf("iterate recent iterations: %w", err)
		}
		if err := iterRows.Close(); err != nil {
			return nil, fmt.Errorf("close recent iterations rows: %w", err)
		}
		// Reverse to chronological order (oldest → newest).
		for i, j := 0, len(stats.RecentIterations)-1; i < j; i, j = i+1, j-1 {
			stats.RecentIterations[i], stats.RecentIterations[j] = stats.RecentIterations[j], stats.RecentIterations[i]
		}
	}

	// tenant_state watermark + tenants metadata（CurrentModel/SessionCreatedAt/
	// SessionLastActive/LastPromptTokens/LastCompletionTokens）由调用方填充：
	// v71 每会话一个 DB 拆分后，tenant_state/tenants 是主库表，而 SessionService
	// 绑定会话库 —— 这四个字段从主库读会失败。调用方（TenantSession /
	// MultiTenantSession，持有主库 MemoryService/TenantService）负责补齐。
	return stats, nil
}

// ── Time-bucketed usage aggregation (full history, no LIMIT) ──────────────

// UsageBucket is one fixed-width time bucket of a session's usage, aggregated
// ENTIRELY inside SQL over the full iteration_history table (no LIMIT — the
// trend chart must cover the whole history, not just the newest N detail rows).

// Supported bucket widths (seconds). A closed set on purpose: the width is a
// SQL divisor, so arbitrary client values must be rejected rather than silently
// producing a mis-aligned or absurd series.
const (
	UsageBucketMinuteSeconds int64 = 60
	UsageBucketHourSeconds   int64 = 3600
	UsageBucketDaySeconds    int64 = 86400
)

// Bucket count clamp (defensive: the returned series size must be bounded).
const (
	minUsageBuckets = 1
	maxUsageBuckets = 1000
)

// UsageBucketSecondsForGranularity maps an API granularity name to its bucket
// width in seconds; false for unknown names (single source of truth for the
// allowed granularities).
func UsageBucketSecondsForGranularity(granularity string) (int64, bool) {
	switch granularity {
	case "minute":
		return UsageBucketMinuteSeconds, true
	case "hour":
		return UsageBucketHourSeconds, true
	case "day":
		return UsageBucketDaySeconds, true
	}
	return 0, false
}

// GetTenantUsageBuckets aggregates a tenant's iteration_history into `count`
// fixed-width buckets ending with the in-progress bucket, entirely in SQL:
//
//	SUM(input_tokens) / SUM(cached_tokens) / SUM(tokens) / COUNT(*)
//
// Why this exact expression (the bucketing maths):
//
//		((strftime('%s', created_at) + shift) / W) * W - shift
//
//	  - `strftime('%s', created_at)` normalises BOTH storage shapes to UTC epoch
//	    seconds: RFC3339 with an offset (`2026-09-19T16:00:00+08:00`) and SQLite's
//	    naive UTC (`YYYY-MM-DD HH:MM:SS`, DEFAULT CURRENT_TIMESTAMP) — no timestamp
//	    parsing happens in Go, and an offset-carrying value is not silently read
//	    as wall-clock.
//	  - `shift` = tzOffsetMinutes*60 moves the instant into the caller's
//	    wall-clock space, the integer division floors it there (both operands are
//	    integers ⇒ SQLite does truncating integer division), then the shift is
//	    subtracted back so `bucket_start` is a real UTC instant (epoch seconds)
//	    that a client can match with its own `floor(ts + shift)`.
//	  - Dividing by the width in ONE expression (rather than range comparisons)
//	    is what makes the aggregation start at the right boundary for any
//	    offset-compatible width: local midnight in UTC+8 is 16:00Z of the
//	    previous day, not a UTC midnight.
//
// Rows whose created_at cannot be converted (NULL / malformed) are excluded —
// they cannot be placed on the time axis, and coercing them to a bucket would
// invent data. A session with no history returns an EMPTY (non-nil) slice.
func (s *SessionService) GetTenantUsageBuckets(tenantID int64, bucketSeconds int64, count int, tzOffsetMinutes int) ([]UsageBucket, error) {
	switch bucketSeconds {
	case UsageBucketMinuteSeconds, UsageBucketHourSeconds, UsageBucketDaySeconds:
	default:
		return nil, fmt.Errorf("unsupported bucket width %ds (want 60, 3600 or 86400)", bucketSeconds)
	}
	if count < minUsageBuckets {
		count = minUsageBuckets
	} else if count > maxUsageBuckets {
		count = maxUsageBuckets
	}
	// Real offsets live in [-12h, +14h]; clamp so a hostile value cannot shift
	// the series off the calendar.
	if tzOffsetMinutes < -14*60 {
		tzOffsetMinutes = -14 * 60
	} else if tzOffsetMinutes > 14*60 {
		tzOffsetMinutes = 14 * 60
	}

	conn, err := s.conn()
	if err != nil {
		return nil, err
	}

	shift := int64(tzOffsetMinutes) * 60 // seconds east of UTC
	windowStart := FloorEpochBucket(time.Now().Unix(), bucketSeconds, shift) -
		(int64(count)-1)*bucketSeconds

	rows, err := conn.Query(`
		SELECT ((CAST(strftime('%s', created_at) AS INTEGER) + ?) / ?) * ? - ? AS bucket_start,
		       COALESCE(SUM(input_tokens), 0), COALESCE(SUM(cached_tokens), 0),
		       COALESCE(SUM(tokens), 0), COUNT(*),
		       COALESCE(SUM(ttft_ms), 0), COALESCE(SUM(total_ms), 0)
		FROM iteration_history
		WHERE tenant_id = ?
		  AND created_at IS NOT NULL
		  AND strftime('%s', created_at) IS NOT NULL
		GROUP BY bucket_start
		HAVING bucket_start >= ?
		ORDER BY bucket_start
	`, shift, bucketSeconds, bucketSeconds, shift, tenantID, windowStart)
	if err != nil {
		return nil, fmt.Errorf("get tenant usage buckets: %w", err)
	}
	defer func() { _ = rows.Close() }()

	buckets := []UsageBucket{}
	for rows.Next() {
		var b UsageBucket
		if err := rows.Scan(&b.BucketStart, &b.InputTokens, &b.CachedTokens, &b.OutputTokens, &b.Calls, &b.TTFTMsSum, &b.TotalMsSum); err != nil {
			return nil, fmt.Errorf("scan usage bucket: %w", err)
		}
		buckets = append(buckets, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate usage buckets: %w", err)
	}
	return buckets, nil
}

// FloorEpochBucket floors an epoch-second instant to a bucket boundary in the
// shifted (wall-clock) space and returns the boundary as epoch seconds.
func FloorEpochBucket(epoch, bucketSeconds, shiftSeconds int64) int64 {
	shifted := epoch + shiftSeconds
	if shifted >= 0 {
		return (shifted/bucketSeconds)*bucketSeconds - shiftSeconds
	}
	// Pre-1970 instants need floor (not truncating) division; irrelevant in
	// practice, kept explicit so the maths is always a true floor.
	q := shifted / bucketSeconds
	if q*bucketSeconds != shifted {
		q--
	}
	return q*bucketSeconds - shiftSeconds
}
