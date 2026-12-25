package sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"xbot/storage/common"
)

// TurnOutlineEntry aliases common.TurnOutlineEntry.
type TurnOutlineEntry = common.TurnOutlineEntry

// GetTurnOutline returns the latest `limit` visible user turns in chronological
// order together with the total visible user turn count for the tenant.
func (s *SessionService) GetTurnOutline(tenantID int64, limit int) ([]TurnOutlineEntry, int, error) {
	entries, total, _, err := s.GetTurnOutlineBefore(tenantID, 0, limit)
	return entries, total, err
}

// GetTurnOutlineBefore returns up to `limit` visible user turns older than
// `beforeID` (when beforeID > 0; otherwise the latest `limit` turns) in
// chronological ascending order, together with total visible user turns and
// whether even older turns exist before the returned slice.
func (s *SessionService) GetTurnOutlineBefore(tenantID int64, beforeID int64, limit int) ([]TurnOutlineEntry, int, bool, error) {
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

	// Uses covering partial index idx_sm_turn_user (tenant_id, turn_id, id)
	// WHERE record_type='message' AND display_only=0 AND role='user' — avoids
	// scanning session_messages table pages (90ms+ -> <1ms on 140k-row sessions).
	var total int
	if err := conn.QueryRow(`
		SELECT COUNT(*) FROM session_messages
		WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
		  AND COALESCE(internal_only, 0) = 0
		  AND NOT (COALESCE(iteration, 0) > 0 AND COALESCE(record_data, '') LIKE '%"xbot.notification/v1"%')
		  AND role = 'user' AND turn_id >= 0`,
		tenantID,
	).Scan(&total); err != nil {
		return nil, 0, false, fmt.Errorf("count turn outline: %w", err)
	}
	if total == 0 {
		return nil, 0, false, nil
	}

	var query string
	var qArgs []any
	if beforeID > 0 {
		query = `
			SELECT id, COALESCE(turn_id, 0), substr(content, 1, 240), created_at
			FROM session_messages
			WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
			  AND COALESCE(internal_only, 0) = 0
			  AND NOT (COALESCE(iteration, 0) > 0 AND COALESCE(record_data, '') LIKE '%"xbot.notification/v1"%')
			  AND role = 'user' AND COALESCE(content, '') != '' AND id < ?
			ORDER BY id DESC
			LIMIT ?`
		qArgs = []any{tenantID, beforeID, limit + 1}
	} else {
		query = `
			SELECT id, COALESCE(turn_id, 0), substr(content, 1, 240), created_at
			FROM session_messages
			WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
			  AND COALESCE(internal_only, 0) = 0
			  AND NOT (COALESCE(iteration, 0) > 0 AND COALESCE(record_data, '') LIKE '%"xbot.notification/v1"%')
			  AND role = 'user' AND COALESCE(content, '') != ''
			ORDER BY id DESC
			LIMIT ?`
		qArgs = []any{tenantID, limit + 1}
	}

	rows, err := conn.Query(query, qArgs...)
	if err != nil {
		return nil, 0, false, fmt.Errorf("query turn outline: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var desc []TurnOutlineEntry
	for rows.Next() {
		var e TurnOutlineEntry
		var createdAt string
		if err := rows.Scan(&e.DBID, &e.TurnID, &e.UserText, &createdAt); err != nil {
			return nil, 0, false, fmt.Errorf("scan turn outline: %w", err)
		}
		e.Timestamp = normalizeOutlineTimestamp(createdAt)
		desc = append(desc, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, fmt.Errorf("iterate turn outline: %w", err)
	}

	hasMore := len(desc) > limit
	if hasMore {
		desc = desc[:limit]
	}
	n := len(desc)
	if n == 0 {
		return nil, total, false, nil
	}

	// Count how many visible user turns are strictly older than our oldest returned row
	// so every entry carries its exact 1-based global sequence number across pages.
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
			return nil, 0, false, fmt.Errorf("count older turn outline: %w", err)
		}
	}

	// Reverse into chronological ascending order and collect distinct turn_ids.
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

	// Batch-fetch first non-empty assistant preview for each structured turn_id.
	if len(turnIDs) > 0 {
		placeholders := strings.TrimRight(strings.Repeat("?,", len(turnIDs)), ",")
		args := make([]any, 0, 1+len(turnIDs))
		args = append(args, tenantID)
		for _, tid := range turnIDs {
			args = append(args, tid)
		}
		aRows, aErr := conn.Query(fmt.Sprintf(`
			SELECT turn_id, substr(content, 1, 240)
			FROM session_messages
			WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
			  AND role = 'assistant' AND COALESCE(content, '') != ''
			  AND turn_id IN (%s)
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

// ResolveDisplayWindowBoundAfter finds the `beforeID` cursor that places
// `(targetDBID / targetTurnID)` inside a localized display window by advancing
// `afterCount` visible messages past the target. Returns `(0, false, nil)` when
// the target is already within `afterCount` messages of the latest tail.
func (s *SessionService) ResolveDisplayWindowBoundAfter(tenantID int64, targetDBID int64, targetTurnID uint64, afterCount int) (int64, bool, error) {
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
			  AND turn_id = ?`,
			tenantID, targetTurnID,
		).Scan(&anchorID)
		if err != nil {
			return 0, false, fmt.Errorf("resolve anchor for turn %d: %w", targetTurnID, err)
		}
	}
	if anchorID <= 0 {
		return 0, false, nil
	}

	var boundID int64
	err = conn.QueryRow(`
		SELECT id FROM session_messages
		WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
		  AND id > ?
		ORDER BY id ASC
		LIMIT 1 OFFSET ?`,
		tenantID, anchorID, afterCount,
	).Scan(&boundID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("resolve window bound after %d: %w", anchorID, err)
	}
	return boundID, boundID > 0, nil
}

func normalizeOutlineTimestamp(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return raw
}
