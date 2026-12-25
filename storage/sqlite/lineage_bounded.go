package sqlite

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"xbot/llm"
	"xbot/storage/common"
	"xbot/storage/internal"
)

func normalizeExclusiveUpperBound(uptoID int64) int64 {
	if uptoID <= 0 || uptoID == math.MaxInt64 {
		return math.MaxInt64
	}
	return uptoID + 1
}

// GetReplayRecordsUpTo returns the minimal history record slice needed to replay
// tenantID up to uptoID (inclusive): starting at the newest valid compress/prune
// checkpoint with id <= uptoID (if one exists), or from the beginning if none.
// Uses idx_sm_tenant_record + PRIMARY KEY range scan instead of loading the entire table.
func (s *SessionService) GetReplayRecordsUpTo(tenantID, uptoID int64) ([]HistoryRecord, bool, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	conn, err := s.conn()
	if err != nil {
		return nil, false, err
	}
	upper := normalizeExclusiveUpperBound(uptoID)
	rows, err := conn.Query(`
		SELECT id, record_type, COALESCE(record_data, ''), created_at
		FROM session_messages
		WHERE tenant_id = ? AND record_type IN ('compress', 'prune') AND id < ?
		ORDER BY id DESC
	`, tenantID, upper)
	if err != nil {
		return nil, false, fmt.Errorf("query bounded replay checkpoints: %w", err)
	}
	var fromHistoryID int64
	hasCheckpoint := false
	for rows.Next() {
		var record HistoryRecord
		var rawData, createdAt string
		if sErr := rows.Scan(&record.HistoryID, &record.Type, &rawData, &createdAt); sErr != nil {
			_ = rows.Close()
			return nil, false, fmt.Errorf("scan bounded replay checkpoint: %w", sErr)
		}
		record.Data = json.RawMessage(rawData)
		record.CreatedAt = internal.ParseTimestamp(createdAt)
		var snapshot ContextSnapshot
		if json.Unmarshal(record.Data, &snapshot) != nil || !ValidCheckpointSnapshot(record.HistoryID, snapshot) {
			continue
		}
		fromHistoryID = record.HistoryID
		hasCheckpoint = true
		break
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return nil, false, fmt.Errorf("iterate bounded replay checkpoints: %w", rErr)
	}
	_ = rows.Close()

	toID := upper
	if upper == math.MaxInt64 {
		toID = 0
	}
	recs, err := getHistoryFromWith(conn, tenantID, fromHistoryID, toID, false)
	if err != nil {
		return nil, false, err
	}
	return recs, hasCheckpoint, nil
}

// GetHistoryBeforeForDisplayUpTo returns up to `limit` display messages (aligned
// to turn boundaries) with id < beforeID AND id <= uptoID, plus total display rows
// matching that upper bound. Delegates directly to SQLite's indexed replayForDisplayWindow.
func (s *SessionService) GetHistoryBeforeForDisplayUpTo(tenantID, beforeID, uptoID int64, limit int) ([]llm.ChatMessage, int, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	conn, err := s.conn()
	if err != nil {
		return nil, 0, err
	}
	effBefore := normalizeExclusiveUpperBound(uptoID)
	if beforeID > 0 && beforeID < effBefore {
		effBefore = beforeID
	}
	if limit <= 0 {
		total, err := countDisplayRowsBefore(conn, tenantID, effBefore)
		return nil, total, err
	}
	replay, total, err := replayForDisplayWindow(conn, tenantID, effBefore, int64(limit))
	if err != nil {
		return nil, 0, err
	}
	if total == 0 {
		return nil, 0, nil
	}
	return replay.Messages, total, nil
}

// GetLatestHistoryMetaUpTo returns (maxHistoryID, maxTurnID) for rows with id <= uptoID.
func (s *SessionService) GetLatestHistoryMetaUpTo(tenantID, uptoID int64) (int64, uint64, error) {
	conn, err := s.conn()
	if err != nil {
		return 0, 0, err
	}
	upper := normalizeExclusiveUpperBound(uptoID)
	var maxID sql.NullInt64
	var maxTurn sql.NullInt64
	if err := conn.QueryRow(`
		SELECT COALESCE(MAX(id), 0), COALESCE(MAX(turn_id), 0)
		FROM session_messages
		WHERE tenant_id = ? AND id < ?
	`, tenantID, upper).Scan(&maxID, &maxTurn); err != nil {
		return 0, 0, fmt.Errorf("query latest history meta up to %d: %w", uptoID, err)
	}
	var turn uint64
	if maxTurn.Valid && maxTurn.Int64 > 0 {
		turn = uint64(maxTurn.Int64)
	}
	return maxID.Int64, turn, nil
}

// GetMaxTurnIDUpTo returns the highest turn_id for rows with id <= uptoID.
func (s *SessionService) GetMaxTurnIDUpTo(tenantID, uptoID int64) (uint64, error) {
	_, maxTurn, err := s.GetLatestHistoryMetaUpTo(tenantID, uptoID)
	return maxTurn, err
}

// GetLastUserTurnIDUpTo returns the most recent visible user turn_id with id <= uptoID.
func (s *SessionService) GetLastUserTurnIDUpTo(tenantID, uptoID int64) (uint64, error) {
	conn, err := s.conn()
	if err != nil {
		return 0, err
	}
	upper := normalizeExclusiveUpperBound(uptoID)
	var turnID sql.NullInt64
	err = conn.QueryRow(`
		SELECT turn_id
		FROM session_messages
		WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
		  AND role = 'user' AND COALESCE(turn_id, 0) > 0 AND id < ?
		ORDER BY id DESC
		LIMIT 1
	`, tenantID, upper).Scan(&turnID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("query last user turn id up to %d: %w", uptoID, err)
	}
	if turnID.Valid && turnID.Int64 > 0 {
		return uint64(turnID.Int64), nil
	}
	return 0, nil
}

// GetLastUserMessageContextTokensUpTo returns (tokens, found, err) for the latest
// non-display-only user message with id <= uptoID.
func (s *SessionService) GetLastUserMessageContextTokensUpTo(tenantID, uptoID int64) (int64, bool, error) {
	conn, err := s.conn()
	if err != nil {
		return 0, false, err
	}
	upper := normalizeExclusiveUpperBound(uptoID)
	var tok sql.NullInt64
	err = conn.QueryRow(`
		SELECT COALESCE(context_tokens, 0)
		FROM session_messages
		WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
		  AND role = 'user' AND id < ?
		ORDER BY id DESC
		LIMIT 1
	`, tenantID, upper).Scan(&tok)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("query last user context tokens up to %d: %w", uptoID, err)
	}
	return tok.Int64, true, nil
}

// LatestAskControlRecordUpTo returns the newest ask_question/ask_answer control
// record with id <= uptoID.
func (s *SessionService) LatestAskControlRecordUpTo(tenantID, uptoID int64) (int64, HistoryRecordType, error) {
	conn, err := s.conn()
	if err != nil {
		return 0, "", err
	}
	upper := normalizeExclusiveUpperBound(uptoID)
	var id int64
	var recordType string
	err = conn.QueryRow(`
		SELECT id, record_type
		FROM session_messages
		WHERE tenant_id = ? AND record_type IN ('ask_question', 'ask_answer') AND id < ?
		ORDER BY id DESC
		LIMIT 1
	`, tenantID, upper).Scan(&id, &recordType)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("query latest ask control record up to %d: %w", uptoID, err)
	}
	return id, HistoryRecordType(recordType), nil
}

// HasTurnsUpTo checks which of the requested turnIDs exist in session_messages
// with id <= uptoID, using a single indexed IN query instead of a full table scan.
func (s *SessionService) HasTurnsUpTo(tenantID, uptoID int64, turnIDs []uint64) (map[uint64]bool, error) {
	out := make(map[uint64]bool, len(turnIDs))
	if len(turnIDs) == 0 {
		return out, nil
	}
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}
	upper := normalizeExclusiveUpperBound(uptoID)
	placeholders := strings.TrimRight(strings.Repeat("?,", len(turnIDs)), ",")
	args := make([]any, 0, 2+len(turnIDs))
	args = append(args, tenantID, upper)
	for _, tid := range turnIDs {
		args = append(args, tid)
	}
	rows, err := conn.Query(fmt.Sprintf(`
		SELECT DISTINCT turn_id
		FROM session_messages
		WHERE tenant_id = ? AND id < ? AND turn_id IN (%s)
	`, placeholders), args...)
	if err != nil {
		return nil, fmt.Errorf("query turns up to %d: %w", uptoID, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var tid sql.NullInt64
		if sErr := rows.Scan(&tid); sErr == nil && tid.Valid && tid.Int64 > 0 {
			out[uint64(tid.Int64)] = true
		}
	}
	return out, rows.Err()
}

// GetHistoryRowByID returns a single session_messages row by (tenantID, historyID)
// using the primary key index (found=false when absent).
func (s *SessionService) GetHistoryRowByID(tenantID, historyID int64) (HistoryRecord, bool, error) {
	conn, err := s.conn()
	if err != nil {
		return HistoryRecord{}, false, err
	}
	recs, err := getHistoryFromWith(conn, tenantID, historyID, historyID+1, false)
	if err != nil {
		return HistoryRecord{}, false, err
	}
	if len(recs) == 0 {
		return HistoryRecord{}, false, nil
	}
	return recs[0], true, nil
}

// CountVisibleUserMessagesUpTo counts non-display-only user messages with id <= uptoID.
// Predicate aligns with covering partial index idx_sm_turn_user (tenant_id, turn_id, id).
func (s *SessionService) CountVisibleUserMessagesUpTo(tenantID, uptoID int64) (int, error) {
	conn, err := s.conn()
	if err != nil {
		return 0, err
	}
	upper := normalizeExclusiveUpperBound(uptoID)
	var cnt int
	if err := conn.QueryRow(`
		SELECT COUNT(*)
		FROM session_messages
		WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
		  AND role = 'user' AND turn_id >= 0 AND id < ?
	`, tenantID, upper).Scan(&cnt); err != nil {
		return 0, fmt.Errorf("count visible user messages up to %d: %w", uptoID, err)
	}
	return cnt, nil
}

// GetTurnOutlineBeforeUpTo returns up to `limit` visible user turns with
// id < beforeID (if beforeID > 0) AND id <= uptoID, in chronological ascending
// order, plus total visible user turns with id <= uptoID and whether older turns
// exist before the returned slice.
func (s *SessionService) GetTurnOutlineBeforeUpTo(tenantID, beforeID, uptoID int64, limit int) ([]TurnOutlineEntry, int, bool, error) {
	upper := normalizeExclusiveUpperBound(uptoID)
	if upper == math.MaxInt64 {
		return s.GetTurnOutlineBefore(tenantID, beforeID, limit)
	}
	if limit <= 0 {
		limit = 60
	}
	if limit > 500 {
		limit = 500
	}
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	conn, err := s.conn()
	if err != nil {
		return nil, 0, false, err
	}

	var total int
	if err := conn.QueryRow(`
		SELECT COUNT(*) FROM session_messages
		WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
		  AND COALESCE(internal_only, 0) = 0
		  AND NOT (COALESCE(iteration, 0) > 0 AND COALESCE(record_data, '') LIKE '%"xbot.notification/v1"%')
		  AND role = 'user' AND turn_id >= 0 AND id < ?`,
		tenantID, upper,
	).Scan(&total); err != nil {
		return nil, 0, false, fmt.Errorf("count bounded turn outline: %w", err)
	}
	if total == 0 {
		return nil, 0, false, nil
	}

	effBefore := upper
	if beforeID > 0 && beforeID < effBefore {
		effBefore = beforeID
	}

	rows, err := conn.Query(`
		SELECT id, COALESCE(turn_id, 0), substr(content, 1, 240), created_at
		FROM session_messages
		WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
		  AND COALESCE(internal_only, 0) = 0
		  AND NOT (COALESCE(iteration, 0) > 0 AND COALESCE(record_data, '') LIKE '%"xbot.notification/v1"%')
		  AND role = 'user' AND COALESCE(content, '') != '' AND id < ?
		ORDER BY id DESC
		LIMIT ?`,
		tenantID, effBefore, limit+1,
	)
	if err != nil {
		return nil, 0, false, fmt.Errorf("query bounded turn outline: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var desc []TurnOutlineEntry
	for rows.Next() {
		var e TurnOutlineEntry
		var createdAt string
		if sErr := rows.Scan(&e.DBID, &e.TurnID, &e.UserText, &createdAt); sErr != nil {
			return nil, 0, false, fmt.Errorf("scan bounded turn outline: %w", sErr)
		}
		e.Timestamp = normalizeOutlineTimestamp(createdAt)
		desc = append(desc, e)
	}
	if rErr := rows.Err(); rErr != nil {
		return nil, 0, false, fmt.Errorf("iterate bounded turn outline: %w", rErr)
	}

	hasMore := len(desc) > limit
	if hasMore {
		desc = desc[:limit]
	}
	n := len(desc)
	if n == 0 {
		return nil, total, false, nil
	}

	oldestID := desc[n-1].DBID
	var olderCount int
	if hasMore {
		if err := conn.QueryRow(`
			SELECT COUNT(*) FROM session_messages
			WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
			  AND COALESCE(internal_only, 0) = 0
			  AND NOT (COALESCE(iteration, 0) > 0 AND COALESCE(record_data, '') LIKE '%"xbot.notification/v1"%')
			  AND role = 'user' AND turn_id >= 0 AND id < ?`,
			tenantID, oldestID,
		).Scan(&olderCount); err != nil {
			return nil, 0, false, fmt.Errorf("count older bounded turn outline: %w", err)
		}
	}

	out := make([]TurnOutlineEntry, n)
	turnIDSet := make(map[uint64]struct{}, n)
	var turnIDs []uint64
	for i := 0; i < n; i++ {
		e := desc[n-1-i]
		e.Seq = olderCount + i + 1
		out[i] = e
		if e.TurnID > 0 {
			if _, seen := turnIDSet[e.TurnID]; !seen {
				turnIDSet[e.TurnID] = struct{}{}
				turnIDs = append(turnIDs, e.TurnID)
			}
		}
	}

	if len(turnIDs) > 0 {
		placeholders := strings.TrimRight(strings.Repeat("?,", len(turnIDs)), ",")
		args := make([]any, 0, 2+len(turnIDs))
		args = append(args, tenantID, upper)
		for _, tid := range turnIDs {
			args = append(args, tid)
		}
		aRows, aErr := conn.Query(fmt.Sprintf(`
			SELECT turn_id, substr(content, 1, 240)
			FROM session_messages
			WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
			  AND role = 'assistant' AND COALESCE(content, '') != ''
			  AND id < ? AND turn_id IN (%s)
			ORDER BY id ASC`, placeholders), args...)
		if aErr == nil {
			defer func() { _ = aRows.Close() }()
			assistantByTurn := make(map[uint64]string, len(turnIDs))
			for aRows.Next() {
				var tid uint64
				var text string
				if sErr := aRows.Scan(&tid, &text); sErr == nil {
					if _, exists := assistantByTurn[tid]; !exists {
						assistantByTurn[tid] = text
					}
				}
			}
			for i := range out {
				if out[i].TurnID > 0 {
					out[i].AssistantText = assistantByTurn[out[i].TurnID]
				}
			}
		}
	}

	return out, total, hasMore, nil
}

// ResolveDisplayWindowBoundAfterUpTo resolves the `beforeID` cursor `afterCount`
// visible messages past `(targetDBID / targetTurnID)` bounded by id <= uptoID.
func (s *SessionService) ResolveDisplayWindowBoundAfterUpTo(tenantID, targetDBID int64, targetTurnID uint64, uptoID int64, afterCount int) (int64, bool, error) {
	upper := normalizeExclusiveUpperBound(uptoID)
	if upper == math.MaxInt64 {
		return s.ResolveDisplayWindowBoundAfter(tenantID, targetDBID, targetTurnID, afterCount)
	}
	if afterCount <= 0 {
		afterCount = 15
	}
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	conn, err := s.conn()
	if err != nil {
		return 0, false, err
	}

	anchorID := targetDBID
	if anchorID <= 0 && targetTurnID > 0 {
		err := conn.QueryRow(`
			SELECT COALESCE(MIN(id), 0) FROM session_messages
			WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
			  AND turn_id = ? AND id < ?`,
			tenantID, targetTurnID, upper,
		).Scan(&anchorID)
		if err != nil {
			return 0, false, fmt.Errorf("resolve bounded anchor for turn %d: %w", targetTurnID, err)
		}
	}
	if anchorID <= 0 {
		return 0, false, nil
	}

	var boundID int64
	err = conn.QueryRow(`
		SELECT id FROM session_messages
		WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
		  AND id > ? AND id < ?
		ORDER BY id ASC
		LIMIT 1 OFFSET ?`,
		tenantID, anchorID, upper, afterCount,
	).Scan(&boundID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("resolve bounded window bound after %d: %w", anchorID, err)
	}
	return boundID, boundID > 0, nil
}

// GetBranchDivergenceDigest summarizes activity on tenantID strictly after
// afterHistoryID using O(1) indexed queries on the branch's own DB.
// Reads both plain session_messages.content and structured iteration_history.content
// so multi-iteration assistant replies produce accurate previews.
func (s *SessionService) GetBranchDivergenceDigest(tenantID, afterHistoryID int64) (common.BranchDivergenceDigest, error) {
	conn, err := s.conn()
	if err != nil {
		return common.BranchDivergenceDigest{}, err
	}
	var out common.BranchDivergenceDigest

	// 1. Count visible user turns strictly after afterHistoryID using covering idx_sm_turn_user.
	if err := conn.QueryRow(`
		SELECT COUNT(*) FROM session_messages
		WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
		  AND role = 'user' AND turn_id >= 0 AND id > ?
	`, tenantID, afterHistoryID).Scan(&out.OwnTurnCount); err != nil {
		return out, fmt.Errorf("count branch own turns: %w", err)
	}
	if out.OwnTurnCount == 0 {
		return out, nil
	}

	// 2. First visible user message after the split point.
	var firstUserID int64
	var firstTurnID sql.NullInt64
	var firstUserText, firstCreatedAt string
	err = conn.QueryRow(`
		SELECT id, COALESCE(turn_id, 0), substr(COALESCE(content, ''), 1, 240), COALESCE(created_at, '')
		FROM session_messages
		WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
		  AND role = 'user' AND id > ?
		ORDER BY id ASC
		LIMIT 1
	`, tenantID, afterHistoryID).Scan(&firstUserID, &firstTurnID, &firstUserText, &firstCreatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return out, nil
		}
		return out, fmt.Errorf("query first divergent user message: %w", err)
	}
	out.FirstUserText = strings.TrimSpace(firstUserText)
	if ts := internal.ParseTimestamp(firstCreatedAt); !ts.IsZero() {
		out.LastActiveNs = ts.UnixNano()
	}

	// 3. Latest activity timestamp among rows after afterHistoryID.
	var lastCreatedAt string
	if lErr := conn.QueryRow(`
		SELECT COALESCE(created_at, '')
		FROM session_messages
		WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0 AND id > ?
		ORDER BY id DESC
		LIMIT 1
	`, tenantID, afterHistoryID).Scan(&lastCreatedAt); lErr == nil {
		if ts := internal.ParseTimestamp(lastCreatedAt); !ts.IsZero() {
			out.LastActiveNs = ts.UnixNano()
		}
	}

	// 4. First assistant reply for that divergent turn (plain content first, then iteration_history).
	var asstContent string
	if firstTurnID.Valid && firstTurnID.Int64 > 0 {
		var foundID int64
		aErr := conn.QueryRow(`
			SELECT id, substr(COALESCE(content, ''), 1, 240)
			FROM session_messages
			WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
			  AND role = 'assistant' AND turn_id = ? AND id > ?
			ORDER BY id DESC
			LIMIT 1
		`, tenantID, firstTurnID.Int64, firstUserID).Scan(&foundID, &asstContent)
		if aErr == nil && foundID > 0 {
			out.HasReply = true
			out.FirstAssistantText = strings.TrimSpace(asstContent)
		}
		if out.FirstAssistantText == "" {
			var iterContent string
			iErr := conn.QueryRow(`
				SELECT substr(COALESCE(content, ''), 1, 240)
				FROM iteration_history
				WHERE tenant_id = ? AND turn_id = ? AND COALESCE(content, '') != ''
				ORDER BY iteration DESC, id DESC
				LIMIT 1
			`, tenantID, firstTurnID.Int64).Scan(&iterContent)
			if iErr == nil && strings.TrimSpace(iterContent) != "" {
				out.HasReply = true
				out.FirstAssistantText = strings.TrimSpace(iterContent)
			}
		}
	} else {
		// Fallback for legacy turn_id=0 rows: look for assistant row before the next user message.
		var foundID int64
		aErr := conn.QueryRow(`
			SELECT id, substr(COALESCE(content, ''), 1, 240)
			FROM session_messages
			WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
			  AND role = 'assistant' AND id > ?
			ORDER BY id ASC
			LIMIT 1
		`, tenantID, firstUserID).Scan(&foundID, &asstContent)
		if aErr == nil && foundID > 0 {
			out.HasReply = true
			out.FirstAssistantText = strings.TrimSpace(asstContent)
		}
	}
	return out, nil
}
