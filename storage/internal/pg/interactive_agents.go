package pg

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"xbot/internal/sessionaddr"
	"xbot/storage/sqlite"
)

// interactiveAgentStore implements InteractiveAgentStore on PostgreSQL.
//
// Semantics mirror sqlite.InteractiveAgentService exactly (same ordering, same
// last_reply_at rule, same not-found sentinel). Timestamps stay RFC3339 TEXT on
// purpose: the registry compares and orders them as fixed-width UTC strings
// (see sqlite.ListActive), so both backends must produce the same values.
type interactiveAgentStore struct {
	pool *pgxpool.Pool
}

func newInteractiveAgentStore(pool *pgxpool.Pool) *interactiveAgentStore {
	return &interactiveAgentStore{pool: pool}
}

const interactiveAgentColumns = `agent_key, parent_channel, parent_chat_id, role_name, instance,
	group_id, task, background, status, turn_id, model_name, sub_id, origin_user_id,
	workspace_root, parent_agent_id, last_error, last_reply, last_reply_at,
	created_at, updated_at`

func scanInteractiveAgent(row pgx.Row) (sqlite.InteractiveAgentRecord, error) {
	var rec sqlite.InteractiveAgentRecord
	err := row.Scan(
		&rec.AgentKey, &rec.ParentChannel, &rec.ParentChatID, &rec.RoleName, &rec.Instance,
		&rec.GroupID, &rec.Task, &rec.Background, &rec.Status, &rec.TurnID,
		&rec.ModelName, &rec.SubID, &rec.OriginUserID, &rec.WorkspaceRoot,
		&rec.ParentAgentID, &rec.LastError, &rec.LastReply, &rec.LastReplyAt,
		&rec.CreatedAt, &rec.UpdatedAt)
	return rec, err
}

func (s *interactiveAgentStore) Upsert(rec sqlite.InteractiveAgentRecord) error {
	now := time.Now().UTC().Format(time.RFC3339)
	if rec.CreatedAt == "" {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	lastReplyAt := ""
	if rec.LastReply != "" {
		lastReplyAt = rec.UpdatedAt
	}
	_, err := s.pool.Exec(context.Background(), `
		INSERT INTO interactive_agents (
			agent_key, parent_channel, parent_chat_id, role_name, instance, group_id,
			task, background, status, turn_id, model_name, sub_id, origin_user_id,
			workspace_root, parent_agent_id, last_error, last_reply, last_reply_at,
			created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)
		ON CONFLICT (agent_key) DO UPDATE SET
			parent_channel=excluded.parent_channel,
			parent_chat_id=excluded.parent_chat_id,
			role_name=excluded.role_name,
			instance=excluded.instance,
			group_id=excluded.group_id,
			task=excluded.task,
			background=excluded.background,
			status=excluded.status,
			turn_id=excluded.turn_id,
			model_name=excluded.model_name,
			sub_id=excluded.sub_id,
			origin_user_id=excluded.origin_user_id,
			workspace_root=excluded.workspace_root,
			parent_agent_id=excluded.parent_agent_id,
			last_error=excluded.last_error,
			last_reply=excluded.last_reply,
			last_reply_at=CASE
				WHEN excluded.last_reply <> '' AND excluded.last_reply <> interactive_agents.last_reply
				THEN excluded.updated_at
				ELSE interactive_agents.last_reply_at END,
			updated_at=excluded.updated_at`,
		rec.AgentKey, rec.ParentChannel, rec.ParentChatID, rec.RoleName, rec.Instance,
		rec.GroupID, rec.Task, rec.Background, rec.Status, rec.TurnID,
		rec.ModelName, rec.SubID, rec.OriginUserID, rec.WorkspaceRoot,
		rec.ParentAgentID, rec.LastError, rec.LastReply, lastReplyAt,
		rec.CreatedAt, rec.UpdatedAt)
	if err != nil {
		return fmt.Errorf("upsert interactive agent %s: %w", rec.AgentKey, err)
	}
	return nil
}

func (s *interactiveAgentStore) Get(agentKey string) (*sqlite.InteractiveAgentRecord, error) {
	rec, err := scanInteractiveAgent(s.pool.QueryRow(context.Background(),
		`SELECT `+interactiveAgentColumns+` FROM interactive_agents WHERE agent_key = $1`, agentKey))
	if err == nil {
		return &rec, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("get interactive agent %s: %w", agentKey, err)
	}
	if addr, ok := sessionaddr.Parse(agentKey); ok && addr.Channel == sessionaddr.AgentChannel && addr.ChatID != "" {
		rest := addr.ChatID
		role, inst := "", ""
		matched := false
		if !strings.Contains(rest, "/") {
			role = rest
			if r, i, hasColon := strings.Cut(rest, ":"); hasColon {
				role, inst = r, i
			}
			matched = true
		} else if r, i, hasSlash := strings.Cut(rest, "/"); hasSlash && !strings.Contains(r, ":") && !strings.Contains(i, "/") {
			role, inst = r, i
			matched = true
		}
		if matched {
			candidates, ferr := s.FindByRoleInstance(role, inst)
			if ferr != nil {
				return nil, ferr
			}
			if len(candidates) == 0 && inst == "" {
				candidates, ferr = s.FindByRoleInstance(role, "main")
				if ferr != nil {
					return nil, ferr
				}
			}
			var nonUnloaded []sqlite.InteractiveAgentRecord
			for _, c := range candidates {
				if c.Status != sqlite.InteractiveAgentUnloaded {
					nonUnloaded = append(nonUnloaded, c)
				}
			}
			if len(nonUnloaded) == 1 {
				hit := nonUnloaded[0]
				return &hit, nil
			}
			if len(nonUnloaded) == 0 && len(candidates) == 1 {
				hit := candidates[0]
				return &hit, nil
			}
		}
	}
	return nil, sqlite.ErrInteractiveAgentNotFound
}

func (s *interactiveAgentStore) FindByRoleInstance(roleName, instance string) ([]sqlite.InteractiveAgentRecord, error) {
	rows, err := s.pool.Query(context.Background(),
		`SELECT `+interactiveAgentColumns+` FROM interactive_agents
		  WHERE role_name = $1 AND instance = $2
		  ORDER BY updated_at DESC, agent_key ASC`, roleName, instance)
	if err != nil {
		return nil, fmt.Errorf("find agents by role=%q instance=%q: %w", roleName, instance, err)
	}
	defer rows.Close()

	var out []sqlite.InteractiveAgentRecord
	for rows.Next() {
		rec, err := scanInteractiveAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *interactiveAgentStore) ListChildAgents(parentChannel, parentChatID string) ([]sqlite.InteractiveAgentRecord, error) {
	rows, err := s.pool.Query(context.Background(),
		`SELECT `+interactiveAgentColumns+` FROM interactive_agents
		  WHERE parent_channel = $1 AND parent_chat_id = $2
		  ORDER BY created_at ASC`, parentChannel, parentChatID)
	if err != nil {
		return nil, fmt.Errorf("list child agents of %s:%s: %w", parentChannel, parentChatID, err)
	}
	defer rows.Close()

	var out []sqlite.InteractiveAgentRecord
	for rows.Next() {
		rec, err := scanInteractiveAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *interactiveAgentStore) MarkStatus(agentKey, status string, turnID uint64) error {
	_, err := s.pool.Exec(context.Background(),
		`UPDATE interactive_agents SET status = $1, turn_id = $2, updated_at = $3 WHERE agent_key = $4`,
		status, turnID, time.Now().UTC().Format(time.RFC3339), agentKey)
	if err != nil {
		return fmt.Errorf("mark interactive agent %s %s: %w", agentKey, status, err)
	}
	return nil
}

func (s *interactiveAgentStore) MarkAllRunningAsInterrupted() (int64, error) {
	res, err := s.pool.Exec(context.Background(),
		`UPDATE interactive_agents SET status = $1, updated_at = $2 WHERE status = $3`,
		sqlite.InteractiveAgentInterrupted, time.Now().UTC().Format(time.RFC3339),
		sqlite.InteractiveAgentRunning)
	if err != nil {
		return 0, fmt.Errorf("mark running agents interrupted: %w", err)
	}
	return res.RowsAffected(), nil
}

func (s *interactiveAgentStore) MarkUnloadedCascade(agentKey string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.pool.Exec(context.Background(), `
		WITH RECURSIVE tree(key) AS (
			SELECT $1::text
			UNION ALL
			SELECT a.agent_key FROM interactive_agents a
			  JOIN tree t ON (
			       (a.parent_channel = 'agent'
			        AND (a.parent_chat_id = substr(t.key, length('agent:') + 1)
			             OR a.parent_chat_id = t.key))
			    OR (a.parent_channel <> '' AND a.parent_chat_id <> ''
			        AND (a.parent_channel || ':' || a.parent_chat_id) = substr(t.key, length('agent:') + 1))
			  )
		)
		UPDATE interactive_agents SET status = $2, updated_at = $3
		 WHERE agent_key IN (SELECT key FROM tree)`,
		agentKey, sqlite.InteractiveAgentUnloaded, now)
	if err != nil {
		return fmt.Errorf("cascade unload %s: %w", agentKey, err)
	}
	return nil
}

const orphanIdleChunk = 400

func (s *interactiveAgentStore) MarkOrphanedIdleUnloaded(liveKeys []string) (int64, error) {
	now := time.Now().UTC().Format(time.RFC3339)

	const selectOrphans = `
		SELECT ia.agent_key, ia.parent_channel, ia.parent_chat_id, ia.role_name, ia.instance
		  FROM interactive_agents ia
		 WHERE ia.status = $1
		   AND NOT EXISTS (
		         SELECT 1 FROM tenants t
		          WHERE t.channel = 'agent'
		            AND (
		                  t.chat_id = substr(ia.agent_key, length('agent:') + 1)
		               OR t.chat_id = ia.parent_channel || ':' || ia.parent_chat_id
		                            || '/' || ia.role_name
		                            || CASE WHEN ia.instance <> '' THEN ':' || ia.instance ELSE '' END
		                )
		       )`

	rows, err := s.pool.Query(context.Background(), selectOrphans, sqlite.InteractiveAgentIdle)
	if err != nil {
		return 0, fmt.Errorf("select orphaned idle agents: %w", err)
	}
	type orphanCandidate struct {
		agentKey      string
		parentChannel string
		parentChatID  string
		roleName      string
		instance      string
	}
	var candidates []orphanCandidate
	for rows.Next() {
		var c orphanCandidate
		if err := rows.Scan(&c.agentKey, &c.parentChannel, &c.parentChatID, &c.roleName, &c.instance); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan orphaned idle agent: %w", err)
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("iterate orphaned idle agents: %w", err)
	}
	rows.Close()

	liveSet := make(map[string]struct{}, len(liveKeys))
	for _, k := range liveKeys {
		liveSet[k] = struct{}{}
	}

	var deadKeys []string
	for _, c := range candidates {
		if _, alive := liveSet[c.agentKey]; alive {
			continue
		}
		originChat := extractPGOriginChatID(c.parentChatID)
		if originChat != c.parentChatID {
			flatChatID := c.parentChannel + ":" + originChat + "/" + c.roleName
			if c.instance != "" {
				flatChatID += ":" + c.instance
			}
			var exists int
			if qerr := s.pool.QueryRow(context.Background(), `SELECT 1 FROM tenants WHERE channel = 'agent' AND chat_id = $1 LIMIT 1`, flatChatID).Scan(&exists); qerr == nil {
				continue
			}
		}
		deadKeys = append(deadKeys, c.agentKey)
	}
	if len(deadKeys) == 0 {
		return 0, nil
	}

	var total int64
	for start := 0; start < len(deadKeys); start += orphanIdleChunk {
		end := start + orphanIdleChunk
		if end > len(deadKeys) {
			end = len(deadKeys)
		}
		chunk := deadKeys[start:end]

		var ph strings.Builder
		args := make([]any, 0, len(chunk)+3)
		args = append(args, sqlite.InteractiveAgentUnloaded, now, sqlite.InteractiveAgentIdle)
		for i, k := range chunk {
			if i > 0 {
				ph.WriteByte(',')
			}
			ph.WriteByte('$')
			fmt.Fprintf(&ph, "%d", len(args)+1)
			args = append(args, k)
		}
		res, err := s.pool.Exec(context.Background(),
			`UPDATE interactive_agents SET status = $1, updated_at = $2 WHERE status = $3 AND agent_key IN (`+ph.String()+`)`, args...)
		if err != nil {
			return total, fmt.Errorf("mark orphaned idle agents unloaded: %w", err)
		}
		total += res.RowsAffected()
	}
	return total, nil
}

func extractPGOriginChatID(parentChatID string) string {
	cur := parentChatID
	for {
		slash := strings.LastIndex(cur, "/")
		if slash <= 0 || slash == len(cur)-1 {
			return cur
		}
		tail := cur[slash+1:]
		colon := strings.Index(tail, ":")
		if colon <= 0 || colon >= len(tail)-1 {
			return cur
		}
		cur = cur[:slash]
	}
}

func (s *interactiveAgentStore) PruneUnloaded(olderThan time.Duration) (int64, error) {
	if olderThan <= 0 {
		return 0, nil
	}
	cutoff := time.Now().UTC().Add(-olderThan).Format(time.RFC3339)
	res, err := s.pool.Exec(
		context.Background(),
		`DELETE FROM interactive_agents WHERE status = $1 AND updated_at < $2`,
		sqlite.InteractiveAgentUnloaded, cutoff,
	)
	if err != nil {
		return 0, fmt.Errorf("prune unloaded interactive agents: %w", err)
	}
	return res.RowsAffected(), nil
}

func (s *interactiveAgentStore) ListActive(cutoff time.Time, includeUnloaded bool) ([]sqlite.AgentActivity, error) {
	query := `SELECT agent_key, role_name, instance, status, updated_at, last_reply_at
	            FROM interactive_agents
	           WHERE updated_at >= $1`
	if !includeUnloaded {
		query += ` AND status <> '` + sqlite.InteractiveAgentUnloaded + `'`
	}
	query += ` ORDER BY updated_at DESC, agent_key ASC`

	rows, err := s.pool.Query(context.Background(), query, cutoff.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, fmt.Errorf("list active agents: %w", err)
	}
	defer rows.Close()

	out := make([]sqlite.AgentActivity, 0, 64)
	for rows.Next() {
		var a sqlite.AgentActivity
		if err := rows.Scan(&a.AgentKey, &a.RoleName, &a.Instance, &a.Status, &a.UpdatedAt, &a.LastReplyAt); err != nil {
			return nil, fmt.Errorf("scan active agent: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

const (
	defaultSessionAgentsLimit = 20
	maxSessionAgentsLimit     = 100
)

func (s *interactiveAgentStore) ListSessionAgentsPage(q SessionAgentsQuery) (SessionAgentsPage, error) {
	var page SessionAgentsPage
	limit := q.Limit
	if limit <= 0 {
		limit = defaultSessionAgentsLimit
	}
	if limit > maxSessionAgentsLimit {
		limit = maxSessionAgentsLimit
	}

	ctx := context.Background()
	var scopeCond string
	var scopeArgs []any
	if q.ParentChatID != "" {
		parentCh := q.ParentChannel
		if parentCh == "" {
			parentCh = "web"
		}
		scopeCond = `parent_channel = $1 AND (parent_chat_id = $2 OR left(parent_chat_id, length($2) + 1) = $2 || '/')`
		scopeArgs = []any{parentCh, q.ParentChatID}
	} else {
		scopeCond = `true`
	}

	const activePredicate = `status IN ('running', 'waiting_input', 'pending')`
	const selectCols = `agent_key, parent_channel, parent_chat_id, role_name, instance, task, status, updated_at, last_reply_at, created_at, last_reply`
	scanItem := func(row pgx.Row) (SessionAgentItem, error) {
		var item SessionAgentItem
		err := row.Scan(
			&item.AgentKey, &item.ParentChannel, &item.ParentChatID,
			&item.RoleName, &item.Instance, &item.Task, &item.Status,
			&item.UpdatedAt, &item.LastReplyAt, &item.CreatedAt, &item.LastReply,
		)
		return item, err
	}

	activeRows, err := s.pool.Query(ctx,
		`SELECT `+selectCols+` FROM interactive_agents WHERE `+scopeCond+` AND `+activePredicate+` ORDER BY updated_at DESC, agent_key DESC`,
		scopeArgs...,
	)
	if err != nil {
		return page, fmt.Errorf("list active session agents: %w", err)
	}
	for activeRows.Next() {
		item, err := scanItem(activeRows)
		if err != nil {
			activeRows.Close()
			return page, err
		}
		page.ActiveItems = append(page.ActiveItems, item)
	}
	if err := activeRows.Err(); err != nil {
		activeRows.Close()
		return page, err
	}
	activeRows.Close()
	page.ActiveCount = len(page.ActiveItems)

	unloadedClause := ""
	if !q.IncludeUnloaded {
		unloadedClause = ` AND status <> '` + sqlite.InteractiveAgentUnloaded + `'`
	}
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM interactive_agents WHERE `+scopeCond+unloadedClause,
		scopeArgs...,
	).Scan(&page.TotalCount); err != nil {
		return page, fmt.Errorf("count session agents: %w", err)
	}
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM interactive_agents WHERE `+scopeCond+unloadedClause+` AND NOT (`+activePredicate+`)`,
		scopeArgs...,
	).Scan(&page.TotalHistory); err != nil {
		return page, fmt.Errorf("count history session agents: %w", err)
	}

	var listQuery strings.Builder
	listArgs := append([]any(nil), scopeArgs...)
	listQuery.WriteString(`SELECT ` + selectCols + ` FROM interactive_agents WHERE ` + scopeCond + unloadedClause)
	switch q.StatusFilter {
	case "active":
		listQuery.WriteString(` AND ` + activePredicate)
	case "history":
		listQuery.WriteString(` AND NOT (` + activePredicate + `)`)
	}
	if q.CursorUpdatedAt != "" {
		n := len(listArgs)
		fmt.Fprintf(&listQuery, ` AND (updated_at < $%d OR (updated_at = $%d AND agent_key < $%d))`, n+1, n+2, n+3)
		listArgs = append(listArgs, q.CursorUpdatedAt, q.CursorUpdatedAt, q.CursorAgentKey)
	}
	fmt.Fprintf(&listQuery, ` ORDER BY updated_at DESC, agent_key DESC LIMIT $%d`, len(listArgs)+1)
	listArgs = append(listArgs, limit+1)

	rows, err := s.pool.Query(ctx, listQuery.String(), listArgs...)
	if err != nil {
		return page, fmt.Errorf("list session agents page: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		item, err := scanItem(rows)
		if err != nil {
			return page, err
		}
		page.Items = append(page.Items, item)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if len(page.Items) > limit {
		page.HasMore = true
		page.Items = page.Items[:limit]
	}
	if page.HasMore && len(page.Items) > 0 {
		last := page.Items[len(page.Items)-1]
		page.NextCursor = last.UpdatedAt + "|" + last.AgentKey
	}
	return page, nil
}

var _ InteractiveAgentStore = (*interactiveAgentStore)(nil)
