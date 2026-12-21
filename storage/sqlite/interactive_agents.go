package sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"xbot/internal/sessionaddr"
)

// InteractiveAgentRecord 是 interactive_agents 表的一行。
//
// 只存「重建所需的最小事实」：可寻址身份（agent_key / parent_*）、角色与运行
// 参数、运行状态、以及重建 RunConfig 需要的上下文快照。messages 不在这里 ——
// 它们在各自子代理的 TenantSession 里（channel="agent"）。
// InteractiveAgentService 是 interactive_agents 表的唯一读写入口。
type InteractiveAgentService struct {
	sqliteDB *DB
	db       *sql.DB
}

// NewInteractiveAgentServiceFromDB binds to *DB (production path: follows walguard pool swaps and shares writeMu).
func NewInteractiveAgentServiceFromDB(db *DB) *InteractiveAgentService {
	if db == nil {
		return &InteractiveAgentService{}
	}
	return &InteractiveAgentService{sqliteDB: db, db: db.Conn()}
}

func NewInteractiveAgentService(db *sql.DB) *InteractiveAgentService {
	return &InteractiveAgentService{db: db}
}

func (s *InteractiveAgentService) conn() *sql.DB {
	if s == nil {
		return nil
	}
	if s.sqliteDB != nil {
		if c := s.sqliteDB.Conn(); c != nil {
			return c
		}
	}
	return s.db
}

func (s *InteractiveAgentService) writeLock() func() {
	if s != nil && s.sqliteDB != nil {
		mu := s.sqliteDB.writeMutex()
		mu.Lock()
		return mu.Unlock
	}
	return func() {}
}

const interactiveAgentColumns = `agent_key, parent_channel, parent_chat_id, role_name, instance, group_id,
	task, background, status, turn_id, model_name, sub_id, origin_user_id,
	workspace_root, parent_agent_id, COALESCE(last_error,''), COALESCE(last_reply,''),
	COALESCE(last_reply_at,''), created_at, updated_at`

// Upsert 写入或更新一条记录（保留 created_at）。
func (s *InteractiveAgentService) Upsert(rec InteractiveAgentRecord) error {
	now := time.Now().UTC().Format(time.RFC3339)
	if rec.CreatedAt == "" {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	bg := 0
	if rec.Background {
		bg = 1
	}
	// last_reply_at 只在「回复文本真的变了」时前进（v77）：注册表在状态变更时
	// upsert，若每次都刷新时间戳，last_reply_at 会退化成一个 updated_at 副本。
	lastReplyAt := ""
	if rec.LastReply != "" {
		lastReplyAt = rec.UpdatedAt
	}
	defer s.writeLock()()
	_, err := s.conn().Exec(`
		INSERT INTO interactive_agents (
			agent_key, parent_channel, parent_chat_id, role_name, instance, group_id,
			task, background, status, turn_id, model_name, sub_id, origin_user_id,
			workspace_root, parent_agent_id, last_error, last_reply, last_reply_at, created_at, updated_at
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(agent_key) DO UPDATE SET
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
		rec.AgentKey, rec.ParentChannel, rec.ParentChatID, rec.RoleName, rec.Instance, rec.GroupID,
		rec.Task, bg, rec.Status, rec.TurnID, rec.ModelName, rec.SubID,
		rec.OriginUserID, rec.WorkspaceRoot, rec.ParentAgentID, rec.LastError, rec.LastReply, lastReplyAt,
		rec.CreatedAt, rec.UpdatedAt)
	if err != nil {
		return fmt.Errorf("upsert interactive agent %s: %w", rec.AgentKey, err)
	}
	return nil
}

// Get 按 agent_key 读一条。不存在时返回 ErrInteractiveAgentNotFound。
func (s *InteractiveAgentService) Get(agentKey string) (*InteractiveAgentRecord, error) {
	row := s.conn().QueryRow(`SELECT `+interactiveAgentColumns+` FROM interactive_agents WHERE agent_key = ?`, agentKey)
	rec, err := scanInteractiveAgent(row)
	if err == nil {
		return &rec, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	// Legacy bare key fallback:
	//  - "agent:role" or "agent:role:instance" (no '/')
	//  - "agent:role/instance" (single '/', no ':' in role — distinct from scoped "agent:web:web-4/role:instance")
	// When unambiguous across roots, resolve to it.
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
			var nonUnloaded []InteractiveAgentRecord
			for _, c := range candidates {
				if c.Status != InteractiveAgentUnloaded {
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
	return nil, ErrInteractiveAgentNotFound
}

// FindByRoleInstance returns all persisted interactive_agents rows matching role_name and instance.
func (s *InteractiveAgentService) FindByRoleInstance(roleName, instance string) ([]InteractiveAgentRecord, error) {
	rows, err := s.conn().Query(
		`SELECT `+interactiveAgentColumns+` FROM interactive_agents
		  WHERE role_name = ? AND instance = ?
		  ORDER BY updated_at DESC, agent_key ASC`, roleName, instance)
	if err != nil {
		return nil, fmt.Errorf("find agents by role=%q instance=%q: %w", roleName, instance, err)
	}
	defer func() { _ = rows.Close() }()

	var out []InteractiveAgentRecord
	for rows.Next() {
		rec, err := scanInteractiveAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ListChildAgents 返回某个会话下属的全部子代理（含 unloaded，调用方决定是否跳过）。
// 按 created_at 升序，保证恢复顺序稳定（父先于孙）。
func (s *InteractiveAgentService) ListChildAgents(parentChannel, parentChatID string) ([]InteractiveAgentRecord, error) {
	rows, err := s.conn().Query(
		`SELECT `+interactiveAgentColumns+` FROM interactive_agents
		  WHERE parent_channel = ? AND parent_chat_id = ?
		  ORDER BY created_at ASC`, parentChannel, parentChatID)
	if err != nil {
		return nil, fmt.Errorf("list child agents of %s:%s: %w", parentChannel, parentChatID, err)
	}
	defer func() { _ = rows.Close() }()

	var out []InteractiveAgentRecord
	for rows.Next() {
		rec, err := scanInteractiveAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// MarkStatus 只更新状态与 turn_id（其他字段不动）—— 供 Run 开始/结束、unload、
// 重启后标记 interrupted 使用。
func (s *InteractiveAgentService) MarkStatus(agentKey, status string, turnID uint64) error {
	defer s.writeLock()()
	_, err := s.conn().Exec(
		`UPDATE interactive_agents SET status = ?, turn_id = ?, updated_at = ? WHERE agent_key = ?`,
		status, turnID, time.Now().UTC().Format(time.RFC3339), agentKey)
	if err != nil {
		return fmt.Errorf("mark interactive agent %s %s: %w", agentKey, status, err)
	}
	return nil
}

// MarkAllRunningAsInterrupted 把所有 running 记录改成 interrupted，返回改动条数。
//
// 进程启动时调用：上一个进程里正在跑的子代理，其 goroutine 已经随进程消失，
// 不可能「恢复成正在计算」；标记为 interrupted 后，由递归恢复在第一次 tick
// 时用 InjectInboundResume 续上同一个 turn。
func (s *InteractiveAgentService) MarkAllRunningAsInterrupted() (int64, error) {
	defer s.writeLock()()
	res, err := s.conn().Exec(
		`UPDATE interactive_agents SET status = ?, updated_at = ? WHERE status = ?`,
		InteractiveAgentInterrupted, time.Now().UTC().Format(time.RFC3339), InteractiveAgentRunning)
	if err != nil {
		return 0, fmt.Errorf("mark running agents interrupted: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// MarkUnloadedCascade 把一个 agent 及其所有后代标记为 unloaded（级联卸载）。
func (s *InteractiveAgentService) MarkUnloadedCascade(agentKey string) error {
	defer s.writeLock()()
	now := time.Now().UTC().Format(time.RFC3339)
	// 递归 CTE：从 agentKey 出发，沿 parent_channel="agent" + parent_chat_id 展开。
	_, err := s.conn().Exec(`
		WITH RECURSIVE tree(key) AS (
			SELECT ?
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
		UPDATE interactive_agents SET status = ?, updated_at = ?
		 WHERE agent_key IN (SELECT key FROM tree)`,
		agentKey, InteractiveAgentUnloaded, now)
	if err != nil {
		return fmt.Errorf("cascade unload %s: %w", agentKey, err)
	}
	return nil
}

// orphanIdleChunk 是 MarkOrphanedIdleUnloaded 单条 SQL 里放多少个 live key。
// SQLite 的绑定参数上限是 999（新版本 32766），分块后活会话再多也不会撞上限。
const orphanIdleChunk = 400

// MarkOrphanedIdleUnloaded 把「注册行还在、但会话已经不存在」的 idle 记录标记为
// unloaded，返回改动条数。僵尸行（组织树把已销毁的会话当活的列出来）的唯一清理口。
//
// 判定僵尸要**同时**满足两条：
//
//  1. agent_key 不在 liveKeys 里 —— 进程内 interactiveSubAgents 没有这个实例；
//  2. tenants 表里查不到它对应的会话 —— destroyInteractiveSession 已经把会话库连
//     同租户一起删掉，这一行只剩空壳。
//
// 第 2 条不能省。只按「运行时没有」判定会把「重启前 idle、会话还在、下一条消息就能
// 恢复」的正常子代理一起判死；而 restoreInteractiveTree 会跳过 unloaded ⇒ 重启恢复
// 功能被自己对账关掉。（2026-10-23 生产库实测：75 条 idle 里 64 条是真空壳、
// 11 条是可恢复的正常会话。）
//
// 会话 key 的算法必须与 spawn / restore 用的 interactiveKey 完全同构：
//
//	"<parent_channel>:<parent_chat_id>/<role_name>[:<instance>]"
//
// （restoreOneAgent 用 interactiveKey(...) 打开 channel="agent" 的租户会话；这里用
// SQL 拼同一个串。拼错就等于把活会话认成僵尸，所以两处改动必须一起改。）
//
// 幂等：只改 status='idle' 的行，第二次执行影响 0 行。
func (s *InteractiveAgentService) MarkOrphanedIdleUnloaded(liveKeys []string) (int64, error) {
	conn := s.conn()
	if s == nil || conn == nil {
		return 0, nil
	}
	defer s.writeLock()()
	now := time.Now().UTC().Format(time.RFC3339)

	// Query orphaned idle candidate keys first, filter liveKeys in Go, then
	// batch-update with IN (...) — avoids the >400 inverted chunked NOT IN bug
	// AND handles CLI chat IDs that start with '/' (where instr(parent_chat_id, '/') == 1).
	const selectOrphans = `
		SELECT ia.agent_key, ia.parent_channel, ia.parent_chat_id, ia.role_name, ia.instance
		  FROM interactive_agents ia
		 WHERE ia.status = ?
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

	rows, err := conn.Query(selectOrphans, InteractiveAgentIdle)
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
			_ = rows.Close()
			return 0, fmt.Errorf("scan orphaned idle agent: %w", err)
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("iterate orphaned idle agents: %w", err)
	}
	_ = rows.Close()

	liveSet := make(map[string]struct{}, len(liveKeys))
	for _, k := range liveKeys {
		liveSet[k] = struct{}{}
	}

	var deadKeys []string
	for _, c := range candidates {
		if _, alive := liveSet[c.agentKey]; alive {
			continue
		}
		// Legacy flat-key fallback for nested sub-agents created before hierarchical
		// tenant keys: extract origin chat ID safely (preserving leading '/' CLI paths).
		originChat := extractOriginChatIDForReconcile(c.parentChatID)
		if originChat != c.parentChatID {
			flatChatID := c.parentChannel + ":" + originChat + "/" + c.roleName
			if c.instance != "" {
				flatChatID += ":" + c.instance
			}
			var exists int
			if qerr := conn.QueryRow(`SELECT 1 FROM tenants WHERE channel = 'agent' AND chat_id = ? LIMIT 1`, flatChatID).Scan(&exists); qerr == nil {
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
		args = append(args, InteractiveAgentUnloaded, now, InteractiveAgentIdle)
		for i, k := range chunk {
			if i > 0 {
				ph.WriteByte(',')
			}
			ph.WriteByte('?')
			args = append(args, k)
		}
		res, err := conn.Exec(
			`UPDATE interactive_agents SET status = ?, updated_at = ? WHERE status = ? AND agent_key IN (`+ph.String()+`)`,
			args...,
		)
		if err != nil {
			return total, fmt.Errorf("mark orphaned idle agents unloaded: %w", err)
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, nil
}

// extractOriginChatIDForReconcile strips trailing "/<role>:<instance>" segments
// from parentChatID while preserving leading filesystem paths (e.g. "/home/user/repo").
func extractOriginChatIDForReconcile(parentChatID string) string {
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

// PruneUnloaded permanently deletes unloaded tombstone rows older than olderThan.
func (s *InteractiveAgentService) PruneUnloaded(olderThan time.Duration) (int64, error) {
	conn := s.conn()
	if s == nil || conn == nil || olderThan <= 0 {
		return 0, nil
	}
	defer s.writeLock()()
	cutoff := time.Now().UTC().Add(-olderThan).Format(time.RFC3339)
	res, err := conn.Exec(
		`DELETE FROM interactive_agents WHERE status = ? AND updated_at < ?`,
		InteractiveAgentUnloaded, cutoff,
	)
	if err != nil {
		return 0, fmt.Errorf("prune unloaded interactive agents: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func scanInteractiveAgent(sc interface{ Scan(...any) error }) (InteractiveAgentRecord, error) {
	var rec InteractiveAgentRecord
	var bg int
	err := sc.Scan(
		&rec.AgentKey, &rec.ParentChannel, &rec.ParentChatID, &rec.RoleName, &rec.Instance, &rec.GroupID,
		&rec.Task, &bg, &rec.Status, &rec.TurnID, &rec.ModelName, &rec.SubID, &rec.OriginUserID,
		&rec.WorkspaceRoot, &rec.ParentAgentID, &rec.LastError, &rec.LastReply, &rec.LastReplyAt,
		&rec.CreatedAt, &rec.UpdatedAt)
	if err != nil {
		return rec, err
	}
	rec.Background = bg != 0
	return rec, nil
}

// AgentActivity 是「活跃子代理」视图的一行（/api/agents 的 items 元素）。

// ListActive 返回最近活跃的子代理，按 updated_at 倒序。
//
// 「活跃」= updated_at >= cutoff。**默认排除 unloaded**：卸载掉的子代理不该再
// 占用户的视线（这是本接口的主要过滤语义，调用方可用 includeUnloaded 显式要回）。
//
// 只打主库：不触碰任何会话分库，也不重建子代理（纯读表）。
//
// 时间比较口径：updated_at 由 Upsert 写成 UTC RFC3339（秒精度、固定宽度），
// 所以 cutoff 也按同一 layout 格式化后做**字符串比较** —— 宽度相同的 UTC 串，
// 字符串序 == 时间序（这里不用 activityTimeLayout：那列不是本文件写的）。
func (s *InteractiveAgentService) ListActive(cutoff time.Time, includeUnloaded bool) ([]AgentActivity, error) {
	conn := s.conn()
	if s == nil || conn == nil {
		return nil, nil
	}
	query := `SELECT agent_key, role_name, instance, status, updated_at, COALESCE(last_reply_at,'')
	            FROM interactive_agents
	           WHERE updated_at >= ?`
	if !includeUnloaded {
		query += ` AND status <> '` + InteractiveAgentUnloaded + `'`
	}
	query += ` ORDER BY updated_at DESC, agent_key ASC`

	rows, err := conn.Query(query, cutoff.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, fmt.Errorf("list active agents: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]AgentActivity, 0, 64)
	for rows.Next() {
		var a AgentActivity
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

// ListSessionAgentsPage returns cursor-paginated subagents scoped to a parent session
// (direct children + multi-level descendants), keeping O(1) main-DB cost without touching session DBs.
func (s *InteractiveAgentService) ListSessionAgentsPage(q SessionAgentsQuery) (SessionAgentsPage, error) {
	var page SessionAgentsPage
	conn := s.conn()
	if s == nil || conn == nil {
		return page, nil
	}

	limit := q.Limit
	if limit <= 0 {
		limit = defaultSessionAgentsLimit
	}
	if limit > maxSessionAgentsLimit {
		limit = maxSessionAgentsLimit
	}

	var scopeCond strings.Builder
	scopeArgs := make([]any, 0, 5)
	if q.ParentChatID != "" {
		parentCh := q.ParentChannel
		if parentCh == "" {
			parentCh = "web"
		}
		scopeCond.WriteString(`parent_channel = ? AND (parent_chat_id = ? OR substr(parent_chat_id, 1, length(?) + 1) = ? || '/')`)
		scopeArgs = append(scopeArgs, parentCh, q.ParentChatID, q.ParentChatID, q.ParentChatID)
	} else {
		scopeCond.WriteString(`1 = 1`)
	}

	const activePredicate = `status IN ('running', 'waiting_input', 'pending')`

	const selectCols = `agent_key, parent_channel, parent_chat_id, role_name, instance, task, status, updated_at, COALESCE(last_reply_at,''), created_at, COALESCE(last_reply,'')`
	scanItem := func(sc interface{ Scan(...any) error }) (SessionAgentItem, error) {
		var item SessionAgentItem
		err := sc.Scan(
			&item.AgentKey, &item.ParentChannel, &item.ParentChatID,
			&item.RoleName, &item.Instance, &item.Task, &item.Status,
			&item.UpdatedAt, &item.LastReplyAt, &item.CreatedAt, &item.LastReply,
		)
		return item, err
	}

	// 1. Always fetch active items for the session so UI sees running/waiting subagents even when paginated.
	activeRows, err := conn.Query(
		`SELECT `+selectCols+` FROM interactive_agents WHERE `+scopeCond.String()+` AND `+activePredicate+` ORDER BY updated_at DESC, agent_key DESC`,
		scopeArgs...,
	)
	if err != nil {
		return page, fmt.Errorf("list active session agents: %w", err)
	}
	for activeRows.Next() {
		item, err := scanItem(activeRows)
		if err != nil {
			_ = activeRows.Close()
			return page, err
		}
		page.ActiveItems = append(page.ActiveItems, item)
	}
	if err := activeRows.Err(); err != nil {
		_ = activeRows.Close()
		return page, err
	}
	_ = activeRows.Close()
	page.ActiveCount = len(page.ActiveItems)

	// 2. Build filter clause for counts & paginated items.
	unloadedClause := ""
	if !q.IncludeUnloaded {
		unloadedClause = ` AND status <> '` + InteractiveAgentUnloaded + `'`
	}
	if err := conn.QueryRow(
		`SELECT COUNT(*) FROM interactive_agents WHERE `+scopeCond.String()+unloadedClause,
		scopeArgs...,
	).Scan(&page.TotalCount); err != nil {
		return page, fmt.Errorf("count session agents: %w", err)
	}
	if err := conn.QueryRow(
		`SELECT COUNT(*) FROM interactive_agents WHERE `+scopeCond.String()+unloadedClause+` AND NOT (`+activePredicate+`)`,
		scopeArgs...,
	).Scan(&page.TotalHistory); err != nil {
		return page, fmt.Errorf("count history session agents: %w", err)
	}

	var listQuery strings.Builder
	listArgs := append([]any(nil), scopeArgs...)
	listQuery.WriteString(`SELECT ` + selectCols + ` FROM interactive_agents WHERE ` + scopeCond.String() + unloadedClause)
	switch q.StatusFilter {
	case "active":
		listQuery.WriteString(` AND ` + activePredicate)
	case "history":
		listQuery.WriteString(` AND NOT (` + activePredicate + `)`)
	}
	if q.CursorUpdatedAt != "" {
		listQuery.WriteString(` AND (updated_at < ? OR (updated_at = ? AND agent_key < ?))`)
		listArgs = append(listArgs, q.CursorUpdatedAt, q.CursorUpdatedAt, q.CursorAgentKey)
	}
	listQuery.WriteString(` ORDER BY updated_at DESC, agent_key DESC LIMIT ?`)
	listArgs = append(listArgs, limit+1)

	rows, err := conn.Query(listQuery.String(), listArgs...)
	if err != nil {
		return page, fmt.Errorf("list session agents page: %w", err)
	}
	defer func() { _ = rows.Close() }()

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
