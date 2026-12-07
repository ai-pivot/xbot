package sqlite

import (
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
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	conn, err := s.conn()
	if err != nil {
		return nil, 0, err
	}

	var total int
	if err := conn.QueryRow(`
		SELECT COUNT(*) FROM session_messages
		WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
		  AND role = 'user' AND COALESCE(content, '') != ''`,
		tenantID,
	).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count turn outline: %w", err)
	}
	if total == 0 {
		return nil, 0, nil
	}

	rows, err := conn.Query(`
		SELECT id, COALESCE(turn_id, 0), substr(content, 1, 240), created_at
		FROM session_messages
		WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0
		  AND role = 'user' AND COALESCE(content, '') != ''
		ORDER BY id DESC
		LIMIT ?`,
		tenantID, limit,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("query turn outline: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var desc []TurnOutlineEntry
	turnIDSet := make(map[uint64]struct{})
	var turnIDs []uint64
	for rows.Next() {
		var e TurnOutlineEntry
		var createdAt string
		if err := rows.Scan(&e.DBID, &e.TurnID, &e.UserText, &createdAt); err != nil {
			return nil, 0, fmt.Errorf("scan turn outline: %w", err)
		}
		e.Timestamp = normalizeOutlineTimestamp(createdAt)
		desc = append(desc, e)
		if e.TurnID > 0 {
			if _, seen := turnIDSet[e.TurnID]; !seen {
				turnIDSet[e.TurnID] = struct{}{}
				turnIDs = append(turnIDs, e.TurnID)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate turn outline: %w", err)
	}

	// Reverse into chronological ascending order and assign 1-based global seq.
	n := len(desc)
	out := make([]TurnOutlineEntry, n)
	baseSeq := total - n
	for i := 0; i < n; i++ {
		e := desc[n-1-i]
		e.Seq = baseSeq + i + 1
		out[i] = e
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

	return out, total, nil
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
