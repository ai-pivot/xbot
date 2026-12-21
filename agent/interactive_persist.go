package agent

// interactive_persist.go —— interactive SubAgent 的持久化与「递归恢复」。
//
// 背景（2026-10-21）：interactiveSubAgents 是进程内 sync.Map，进程重启即清空，
// 于是重启前存在的子代理全部变成 `unknown channel`（SendMessage / SubAgent send
// 都找不到）。消息本身在各自的 TenantSession 里没丢，丢的是「可寻址的实例」。
//
// 设计：
//   - 每个子代理在 spawn / 状态变化时把「重建所需的最小事实」写进主库
//     interactive_agents 表（见 storage/sqlite/interactive_agents.go）；
//   - 主会话每次进入一个 turn（processMessage）时，按 parent 递归恢复整棵树：
//     父 → 子 → 孙，深度受限、幂等、单个失败不影响其它；
//   - 重启前处于 running 的子代理，其 goroutine 已随进程消失，不可能「恢复成
//     正在计算」；恢复时标记 interrupted，并复用主代理同一套 resume 路径
//     （InjectInboundResume → resume_turn metadata）续上同一个 turn。

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"xbot/internal/sessionaddr"

	"xbot/bus"
	log "xbot/logger"
	"xbot/storage"
	"xbot/storage/common"
	"xbot/tools"
)

// maxAgentRestoreDepth 限制递归深度，防御 parent_key 意外成环。
const maxAgentRestoreDepth = 6

// interactiveAgentSvc 返回注册表的读写入口（后端无关）。
// PG 后端没有 SQLite 句柄 —— 必须经 storage.Storage，绝不调用 DB()。
func (a *Agent) interactiveAgentSvc() storage.InteractiveAgentStore {
	if a == nil || a.multiSession == nil || a.multiSession.Store() == nil {
		return nil
	}
	return a.multiSession.Store().InteractiveAgents()
}

// splitParentKey 把 "channel:chatID" 拆成两段。
// 对 agent 通道，chatID 形如 "role/instance"，内部仍可能含 ":"（instance 带冒号），
// 所以只在第一个 ":" 处切分。
func splitParentKey(key string) (channel, chatID string) {
	if i := strings.Index(key, ":"); i > 0 {
		return key[:i], key[i+1:]
	}
	return "", key
}

// persistInteractiveAgent 把会话的可恢复事实写入注册表（幂等 upsert）。
// status 传当前状态（running / idle / unloaded）。
func (a *Agent) persistInteractiveAgent(ia *interactiveAgent, status string) {
	if ia == nil || a.multiSession == nil {
		return
	}
	svc := a.interactiveAgentSvc()
	if svc == nil {
		return
	}
	ia.mu.Lock()
	if ia.isDestroyed() && status != common.InteractiveAgentUnloaded {
		ia.mu.Unlock()
		return
	}
	parentKey := ia.parentKey
	roleName := ia.roleName
	instance := ia.instance
	groupID := ia.groupID
	task := ia.task
	background := ia.background
	modelName := ia.modelName()
	subID := ia.subID
	lastError := ia.lastError
	lastReply := ia.lastReply
	originUserID := ""
	if ia.userCtx != nil {
		originUserID = ia.userCtx.SenderID
	}
	workspaceRoot := ""
	parentAgentID := ""
	if ia.cfg != nil {
		workspaceRoot = ia.cfg.WorkspaceRoot
		parentAgentID = strings.Trim(ia.cfg.AgentID, "/")
	}
	ia.mu.Unlock()

	parentChannel, parentChatID := splitParentKey(parentKey)

	agentKey := sessionaddr.Agent(roleName + "/" + instance)
	if parentChannel != "" && parentChatID != "" {
		agentKey = sessionaddr.Agent(interactiveKey(parentChannel, parentChatID, roleName, instance))
	}
	rec := common.InteractiveAgentRecord{
		AgentKey:      agentKey,
		ParentChannel: parentChannel,
		ParentChatID:  parentChatID,
		RoleName:      roleName,
		Instance:      instance,
		GroupID:       groupID,
		Task:          task,
		Background:    background,
		Status:        status,
		ModelName:     modelName,
		SubID:         subID,
		OriginUserID:  originUserID,
		WorkspaceRoot: workspaceRoot,
		ParentAgentID: parentAgentID,
		LastError:     lastError,
		LastReply:     lastReply,
	}
	if err := svc.Upsert(rec); err != nil {
		log.WithError(err).WithField("agent_key", rec.AgentKey).
			Warn("Failed to persist interactive agent (restart recovery will miss it)")
	}
}

// markPersistedAgentStatus 把会话状态写回注册表。
//
// 走 persistInteractiveAgent（全量 upsert）而不是一条 UPDATE status/turn_id：
// 注册表的字段是**一起**描述“这个子代理现在是什么样”的，分成两条写路径必然
// 漂移 —— 实际情况是 persistInteractiveAgent 只在 spawn/restore 调用，而
// MarkStatus 只改 status/turn_id，于是 last_reply 在 spawn 之后**再也没有任何
// 代码写过**（内存里 ia.lastReply 明明一直有值），last_reply_at 永远停在 spawn
// 那一刻，UI 和恢复逻辑读到的都是陈旧数据。
//
// turnID 保留在签名里是为了让调用点显式表达意图；SubAgent 的 turn 是 untracked
// （RunConfig.TurnID 注释：0 = SubAgent/tests），因此不写入注册表。
func (a *Agent) markPersistedAgentStatus(ia *interactiveAgent, status string, turnID uint64) {
	if ia == nil || a.multiSession == nil {
		return
	}
	a.persistInteractiveAgent(ia, status)
}

// restoreInteractiveTree 递归恢复 parent 名下的整棵子代理树。
//
// 幂等：已在内存中的实例直接跳过（LoadOrStore 语义）；单个恢复失败只记日志，
// 不影响同级的其它子代理，也不影响调用方（主会话照常处理当前消息）。
func (a *Agent) restoreInteractiveTree(ctx context.Context, parentChannel, parentChatID string, depth int) {
	if a.multiSession == nil || parentChannel == "" || parentChatID == "" {
		return
	}
	svc := a.interactiveAgentSvc()
	if svc == nil {
		return
	}
	if depth > maxAgentRestoreDepth {
		log.WithFields(log.Fields{"parent": sessionaddr.Key(parentChannel, parentChatID), "depth": depth}).
			Warn("Sub-agent restore depth exceeded — stopping recursion (possible parent cycle)")
		return
	}

	rows, err := svc.ListChildAgents(parentChannel, parentChatID)
	if err != nil {
		log.WithError(err).Warn("Failed to list child agents for restore")
		return
	}
	if len(rows) == 0 {
		return
	}

	restored := 0
	for _, rec := range rows {
		if rec.Status == common.InteractiveAgentUnloaded {
			continue
		}
		if err := a.restoreOneAgent(ctx, rec); err != nil {
			log.WithError(err).WithField("agent_key", rec.AgentKey).
				Warn("Failed to restore interactive agent (skipping subtree of this node)")
			continue
		}
		restored++
		// 递归恢复它的孩子。子代理的 parent 记录可能是
		//   1) (rec.ParentChannel, originChatID + "/" + role + ":" + instance)（2+ 层真实 mapKey）
		//   2) (rec.ParentChannel, rec.ParentChatID + "/" + role + ":" + instance)（层次化完整路径）
		// 两边都查（幂等），确保深度 >= 3（曾孙及以上）与兄弟分支都能完整恢复。
		originChat, _ := restoreMapKey(rec)
		childFlatChatID := originChat + "/" + rec.RoleName + ":" + rec.Instance
		a.restoreInteractiveTree(ctx, rec.ParentChannel, childFlatChatID, depth+1)
		childNestedChatID := rec.ParentChatID + "/" + rec.RoleName + ":" + rec.Instance
		if childNestedChatID != childFlatChatID {
			a.restoreInteractiveTree(ctx, rec.ParentChannel, childNestedChatID, depth+1)
		}
	}
	if restored > 0 {
		log.WithFields(log.Fields{
			"parent":   sessionaddr.Key(parentChannel, parentChatID),
			"restored": restored,
			"total":    len(rows),
			"depth":    depth,
		}).Info("Restored interactive sub-agents from the registry")
	}
}

// restoreMapKey 由持久化记录推出「内存里的会话 key」与「origin chatID」。
//
// 不变式（2026-10-26 定，有回归测试锁住）：
//
//	spawn 时   key = interactiveKey(originChannel, originChatID, role, instance)
//	restore 时 必须得到**同一个**字符串
//
// 记录里 parentChatID 形如 "<originChatID>/<parentRole>:<parentInstance>"，
// 因此 origin chatID 就是第一个 "/" 之前那段。两处一旦走偏，恢复出来的实例
// 会挂在错 key 下，父代理随后报
// "no sub-agent with instance=… in your sub-agent tree"。
// extractOriginChatID strips trailing "/<role>:<instance>" segments from
// parentChatID while preserving leading filesystem paths (e.g. CLI "/home/u/repo").
func extractOriginChatID(parentChatID string) string {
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

// reconstructCallChainFromParent rebuilds the ancestor role call-chain from
// parentChatID's trailing "/<role>:<instance>" segments + the agent's own role
// so restored sub-agents enforce MaxSubAgentDepth identically to freshly spawned ones.
func reconstructCallChainFromParent(parentChatID, roleName string) []string {
	var roles []string
	cur := parentChatID
	for {
		slash := strings.LastIndex(cur, "/")
		if slash <= 0 || slash == len(cur)-1 {
			break
		}
		tail := cur[slash+1:]
		colon := strings.Index(tail, ":")
		if colon <= 0 || colon >= len(tail)-1 {
			break
		}
		roles = append(roles, tail[:colon])
		cur = cur[:slash]
	}
	for i, j := 0, len(roles)-1; i < j; i, j = i+1, j-1 {
		roles[i], roles[j] = roles[j], roles[i]
	}
	if roleName != "" {
		roles = append(roles, roleName)
	}
	return roles
}

func restoreMapKey(rec common.InteractiveAgentRecord) (originChatID, mapKey string) {
	originChatID = extractOriginChatID(rec.ParentChatID)
	return originChatID, interactiveKey(rec.ParentChannel, originChatID, rec.RoleName, rec.Instance)
}

// restoreOneAgent 重建单个子代理并注册 AgentChannel（幂等）。
func (a *Agent) restoreOneAgent(ctx context.Context, rec common.InteractiveAgentRecord) error {
	// ⛔ 2026-10-26 树断链 bug：spawn 用 interactiveKey(origin, role, instance) 建 key，
	// 而恢复用 interactiveKey(parentChannel, parentChatID, ...) —— parentChatID 是
	// 「<origin_chatID>/<parent_role>:<parent_instance>」，两者拼出来根本不是同一个 key。
	// 后果：实例挂在错 key 下，SubAgent/SendMessage 按 (origin, role, instance) 解析时
	// 找不到 ⇒ 父代理报 "no sub-agent with instance=… in your sub-agent tree"。
	// 父的 origin chatID 就是 parentChatID 里第一个 "/" 之前那段。
	originChatID, mapKey := restoreMapKey(rec)
	if existing, ok := a.interactiveSubAgents.Load(mapKey); ok {
		// 正在销毁的那一代不挡恢复（墓碑会话没有可用资源）：摘掉后重建。
		if ia, ok := existing.(*interactiveAgent); ok && ia != nil && ia.isDestroyed() {
			a.interactiveSubAgents.CompareAndDelete(mapKey, existing)
		} else {
			// 已在内存：如果记录说它 running，但内存里其实是 idle（上一个进程遗留），
			// 改标记并 resume。
			if ia, ok := existing.(*interactiveAgent); ok && ia != nil {
				a.resumeIfPreviouslyRunning(rec, ia)
			}
			return nil
		}
	}

	// 1) 重新解析 role 定义（含用户/项目级 .agents 目录；文件被删则明确失败）。
	role, err := a.lookupRoleDefinitionForWorkspace(rec.RoleName, rec.WorkspaceRoot)
	if err != nil {
		return err
	}

	parentMsg := bus.InboundMessage{
		Channel:  rec.ParentChannel,
		ChatID:   originChatID,
		SenderID: rec.OriginUserID,
		Content:  rec.Task,
	}
	parentCtx := a.buildParentToolContext(ctx, rec.ParentChannel, originChatID, rec.OriginUserID, parentMsg)
	if rec.WorkspaceRoot != "" {
		parentCtx.WorkspaceRoot = rec.WorkspaceRoot
		parentCtx.WorkingDir = rec.WorkspaceRoot
	}
	modelSpec := rec.ModelName
	if rec.SubID != "" && rec.ModelName != "" && !strings.Contains(rec.ModelName, "|") {
		modelSpec = rec.SubID + "|" + rec.ModelName
	}
	cfg, err := a.buildSubAgentRunConfig(
		ctx, parentCtx, rec.Task, tools.RoleSystemPrompt(role), role.AllowedTools, role.Capabilities,
		role.Name, true, rec.Instance, modelSpec)
	if err != nil {
		return err
	}

	// systemPrompt 必须从**重建的 cfg** 里取回。
	//
	// ⛔ 2026-10-22 P0（"Error: assert: LLM messages must have exactly one system
	// message; got 0"）：旧实现漏了这一行 —— 恢复出来的 interactiveAgent
	// systemPrompt 是零值（Role=""），而 SendToInteractiveSession 的拼装是
	//   newMessages = [ia.systemPrompt] + ia.messages + [user]
	// ⇒ 零值消息被当成普通消息插在最前面，整条链**一条 system 都没有** ⇒
	// engine 的断言直接判 session 不可用（只能 unload 重建）。
	// 恢复路径必须与 spawn 路径同构：systemPrompt = cfg.Messages[0]。
	if len(cfg.Messages) == 0 || cfg.Messages[0].Role != "system" {
		return fmt.Errorf("restore sub-agent %q: rebuilt config carries no system prompt (messages=%d) — refusing to resurrect a promptless session",
			rec.AgentKey, len(cfg.Messages))
	}

	// ⛔ 2026-11-04 P0（用户报「我批的是首辅的 report，批复却发给了御前」）：
	// `cfg.CallerSessionKey` 只在 **spawn 路径**（interactive.go:1470）设置，
	// 恢复路径漏了 —— 恢复出来的子代理 CallerSessionKey 为空，于是
	// `tools/send_message.go:276 resolveUserBoardTarget` 走 fallback
	// `rootChannel + ":" + rootChatID` = 用户根会话（御前），
	// SendMessage(to="user", kind="report") 落库的 `from.session` 就成了御前会话，
	// 用户批复（decision）按 originSession 回流时自然回到御前。
	// 恢复路径必须与 spawn 路径同构：本子代理的物理会话 key 交给它自己。
	// `mapKey` 就是 interactiveKey 的产物（与 spawn 时逐字一致），直接用。
	cfg.CallerSessionKey = mapKey

	// Restore must wire the same live progress path as spawn. Subsequent sends
	// copy this config; without these callbacks Run still executes/persists its
	// iterations, but neither SSE nor GetActiveProgress sees any live updates.
	a.wireSubAgentProgress(mapKey, originChatID, &cfg)

	restoredUserCtx := UserContextFromContext(ctx)
	if restoredUserCtx == nil && rec.OriginUserID != "" {
		restoredUserCtx = &UserContext{SenderID: rec.OriginUserID}
	}
	ia := &interactiveAgent{
		roleName:     rec.RoleName,
		instance:     rec.Instance,
		groupID:      rec.GroupID,
		subID:        rec.SubID,
		task:         rec.Task,
		background:   rec.Background,
		cfg:          &cfg,
		systemPrompt: cfg.Messages[0], // 见上：拼装链的第一条，缺了就 got 0
		userCtx:      restoredUserCtx,
		parentKey:    rec.ParentChannel + ":" + rec.ParentChatID,
		callChain:    reconstructCallChainFromParent(rec.ParentChatID, rec.RoleName),
		lastUsed:     time.Now(),
		lastError:    rec.LastError,
		lastReply:    rec.LastReply,
	}

	// 3) 恢复历史消息（TenantSession，channel="agent"）。
	//
	// 会话 key 必须与 spawn 时的完全一致（interactiveKey → mapKey，形如
	// "web:chat/role:instance"）。旧实现传 ("agent", "<role>/<instance>") ——
	// 那是**另一个库**（恒为空），恢复出来的子代理看起来"历史全丢"，随后第一条
	// send 只剩 [system, user]，把用户的连续对话拆成孤立轮次。
	if ts, tsErr := a.multiSession.GetOrCreateSession("agent", mapKey); tsErr == nil {
		if msgs, mErr := ts.GetMessages(); mErr == nil {
			ia.messages = msgs
		} else {
			log.WithError(mErr).WithField("agent_key", rec.AgentKey).
				Warn("Restore: failed to load sub-agent history (session kept, history empty)")
		}
	} else {
		log.WithError(tsErr).WithField("agent_key", rec.AgentKey).
			Warn("Restore: failed to open sub-agent tenant session (history will look empty)")
	}

	// 4) 原子占位（并发恢复只留一个实例）。
	if _, loaded := a.interactiveSubAgents.LoadOrStore(mapKey, ia); loaded {
		return nil
	}

	a.retryOwnerNotifications(mapKey)

	// 5) 注册作用域化的 AgentChannel（按完整 mapKey 隔离，避免不同会话同名子代理互相劫持）。
	if a.registerAgentChannel != nil {
		sendFn := func(sendCtx context.Context, task string) (string, error) {
			if err := a.ContinueInteractiveSession(sendCtx, mapKey, task, rec.OriginUserID); err != nil {
				return "", err
			}
			return "delivered to " + rec.AgentKey, nil
		}
		scopedKey := sessionaddr.Agent(mapKey)
		if regErr := a.registerAgentChannel(scopedKey, sendFn); regErr != nil {
			log.WithError(regErr).WithField("agent_key", rec.AgentKey).
				Warn("Restore: AgentChannel registration failed (SendMessage routing unavailable for this agent)")
		}
	}

	// 6) 「忙碌」恢复：上一个进程的 goroutine 已消失，标记 interrupted 后走 resume。
	a.resumeIfPreviouslyRunning(rec, ia)
	return nil
}

// resumeIfPreviouslyRunning 对「重启前仍在跑」的子代理触发 resume turn。
//
// 不是恢复成「正在计算」（物理上不可能），而是用与主代理相同的 resume 语义
// 续上同一个 turn：resume_turn metadata → 同一个 turnID → 内容拼接。
func (a *Agent) resumeIfPreviouslyRunning(rec common.InteractiveAgentRecord, ia *interactiveAgent) {
	if rec.Status != common.InteractiveAgentRunning && rec.Status != common.InteractiveAgentInterrupted {
		return
	}
	ia.mu.Lock()
	alreadyRunning := ia.running
	ia.mu.Unlock()
	if alreadyRunning {
		return // 本进程里它已经真的在跑，不要再插一条 resume
	}
	key := rec.AgentKey
	if key == "" {
		key = sessionaddr.Agent(rec.RoleName + "/" + rec.Instance)
	}
	if svc := a.interactiveAgentSvc(); svc != nil {
		if err := svc.MarkStatus(key, common.InteractiveAgentInterrupted, rec.TurnID); err != nil {
			log.WithError(err).WithField("agent_key", key).Warn("Restore: failed to mark interrupted")
		}
	}

	// ⛔ 2026-10-26「假忙碌」bug：旧实现这里是
	//     a.InjectInboundResume("agent", rec.RoleName+"/"+rec.Instance, ...)
	// 它把 resume 消息投进 bus.Inbound 的 "agent" 渠道 —— 但：
	//   1) 系统里没有名为 "agent" 的渠道消费者；
	//   2) interactive 会话从不通过 bus.Inbound 驱动，它只走
	//      SendToInteractiveSession / ContinueInteractiveSession。
	// ⇒ 消息进了没人读的队列，会话状态却一直是 running（DB 与内存都这么标），
	//   于是「假忙碌」：首辅 15:09 恢复后到 15:48 一条日志都没有，
	//   工部交付的回执只能躺在 pendingMessages 里没人 drain。
	//
	// 现在改为：**如实标记 interrupted 并置回 idle**，不假装续跑。
	// 下一次 send / 上级投递会正常驱动它（idle 分支会起新一轮 Run）。
	// 代价：重启前那一轮不会自动接上——这是可接受的，远好过静默卡死。
	ia.mu.Lock()
	ia.running = false
	ia.cancelCurrent = nil
	ia.mu.Unlock()
	log.WithFields(log.Fields{
		"agent_key": key,
		"turn_id":   rec.TurnID,
	}).Info("Restore: 上一轮未完成 → 标记 interrupted 并置 idle，等待下一次 send 驱动")
}

// lookupRoleDefinition 从 agents 目录重新解析 role（恢复时以磁盘定义为准）。
//
// 但「磁盘目录」不是唯一来源：内置（embed）role（如 explore）从来不在
// agents 目录里，spawn 侧一直靠 tools.GetSubAgentRole 的 embed fallback 拿到它。
// 恢复侧此前只查磁盘，于是每次恢复内置 role 的子代理都记一条
// 「role definition explore not found in …/agents (the role file was deleted or
// renamed after spawn)」并整棵子树跳过 —— 生产窗口内实测 250 条，根因只有这一个。
// 2026-10-31：与 spawn 侧对齐，磁盘查不到时回落到 embed 定义。
func (a *Agent) lookupRoleDefinition(roleName string) (*tools.SubAgentRole, error) {
	return a.lookupRoleDefinitionForWorkspace(roleName, "")
}

func (a *Agent) lookupRoleDefinitionForWorkspace(roleName, workspaceRoot string) (*tools.SubAgentRole, error) {
	// Check project-level .agents / .xbot/agents first when workspaceRoot is known.
	if workspaceRoot != "" {
		for _, candidateDir := range []string{
			filepath.Join(workspaceRoot, ".xbot", "agents"),
			filepath.Join(workspaceRoot, ".agents"),
		} {
			if roles, err := tools.LoadAgentRoles(candidateDir); err == nil {
				for i := range roles {
					if roles[i].Name == roleName {
						return &roles[i], nil
					}
				}
			}
		}
	}
	dir := a.agentsDir
	roles, err := tools.LoadAgentRoles(dir)
	if err != nil {
		return nil, err
	}
	for i := range roles {
		if roles[i].Name == roleName {
			return &roles[i], nil
		}
	}
	if role, ok := embeddedRoleDefinition(roleName); ok {
		return role, nil
	}
	return nil, &restoreRoleMissingError{role: roleName, dir: dir}
}

// embeddedRoleDefinition 从二进制内嵌的 agent 定义里解析 role。
// 与 tools.GetSubAgentRole 的 embed 分支同义，但不依赖全局 agentsDir 状态，
// 便于恢复路径单测隔离。
func embeddedRoleDefinition(roleName string) (*tools.SubAgentRole, bool) {
	data, err := tools.ReadEmbeddedAgentFile(roleName)
	if err != nil {
		return nil, false
	}
	role, err := tools.ParseAgentFileContent(data, roleName)
	if err != nil || role.Name == "" {
		return nil, false
	}
	return &role, true
}

// restoreRoleMissingError 表示 role 定义文件已不存在 —— 恢复必须显式失败，
// 不能用一个空 prompt 的「假角色」顶上。
type restoreRoleMissingError struct {
	role string
	dir  string
}

func (e *restoreRoleMissingError) Error() string {
	return "cannot restore sub-agent: role definition " + e.role + " not found in " + e.dir +
		" (the role file was deleted or renamed after spawn)"
}

// ─── 2026-11-12：让 agent 不必读源码也能正确操作 ───
//
// 事故背景（用户上报，御前实操踩中）：
//   xbot 重启后内存里的 interactive 会话空了。agent 想"唤醒"重启前的首辅，
//   先试 SubAgent(action="send") → 报 "no sub-agent with instance=main"（因为
//   restoreInteractiveTree 只在 processMessage 入口跑，send 路径不触发它）；
//   agent 据此判断"实例不存在"，改用 interactive=true 新建 —— 于是建出一个空会话，
//   占住了同一个 key，restoreInteractiveTree 因"已在内存"而跳过，
//   原记录的历史被永久遮蔽。
//
// 两处缺口都要在代码里补，而不是靠 agent "记住先发条消息再 send"：
//   ① send 路径：解析失败 → 先按注册表恢复 → 重试（restoreTreeOnDemand）
//   ② spawn 路径：内存里没有但注册表有 → 先恢复，再走"已存在"分支（restoreFromRegistryIfPresent）

// countLoadedInteractiveSessions 用于判断一次 restore 是否真的新增了会话。
func (a *Agent) countLoadedInteractiveSessions() int {
	n := 0
	a.interactiveSubAgents.Range(func(_, _ any) bool {
		n++
		return true
	})
	return n
}

// restoreTreeOnDemand 按父会话地址做一次懒恢复，返回是否新增了会话。
//
// 这是 restoreInteractiveTree 的"按需触发"包装：send/inspect/interrupt 在解析
// 失败时调用它，把"重启后未恢复"这件事在**调用点**解决掉，而不是把
// "先发条消息再 send" 这种隐含前提留给调用方去猜。
func (a *Agent) restoreTreeOnDemand(ctx context.Context, parentChannel, parentChatID string) bool {
	if parentChannel == "" || parentChatID == "" {
		return false
	}
	before := a.countLoadedInteractiveSessions()
	a.restoreInteractiveTree(ctx, parentChannel, parentChatID, 0)
	return a.countLoadedInteractiveSessions() > before
}

// restoreFromRegistryIfPresent 在 spawn 新建之前，尝试从注册表恢复同 key 的实例。
//
// 返回 true 表示已恢复（调用方的 LoadOrStore 会因此命中"已存在"分支，
// 于是返回"用 send 继续"而不是新建空会话）。
//
// 不恢复的情形（都允许正常新建）：
//   - key 已在内存（无需恢复）
//   - 注册表无记录（真·首次创建）
//   - 记录状态是 unloaded（用户/agent 显式卸载过，新建是明确意图）
//   - 恢复失败（role 定义被删等）—— 记 Warn 后落到新建，不阻塞调用方
//
// restoreDecision 是「spawn 前该不该从注册表恢复」的纯判定结果。
//
// 抽成纯函数是为了可表驱动测试：这条判定曾是 2026-11-12 事故的直接原因
// （旧代码在内存为空时**没有任何注册表检查**，直接新建空会话、遮蔽历史）。
type restoreDecision int

const (
	restoreNo  restoreDecision = iota // 不需要/不能恢复，按新建处理
	restoreYes                        // 应恢复
)

// decideRestore 纯判定：给定「内存是否已有」与「注册表查询结果」，决定是否恢复。
func decideRestore(inMemory bool, rec *common.InteractiveAgentRecord, getErr error) restoreDecision {
	if inMemory {
		return restoreNo // 已在内存，无需恢复
	}
	if getErr != nil || rec == nil {
		return restoreNo // 无记录 = 真·首次创建
	}
	if rec.Status == common.InteractiveAgentUnloaded {
		return restoreNo // 显式卸载过：新建是明确意图，恢复会违背它
	}
	return restoreYes
}

func (a *Agent) restoreFromRegistryIfPresent(ctx context.Context, key, parentKey, roleName string) bool {
	_, inMemory := a.interactiveSubAgents.Load(key)
	svc := a.interactiveAgentSvc()
	if svc == nil {
		return false
	}
	rec, err := svc.Get(sessionaddr.Agent(key))
	if (err != nil || rec == nil) && parentKey != "" {
		if pCh, pChat := splitParentKey(parentKey); pCh != "" && pChat != "" {
			if _, _, role, instance := parseInteractiveKeyTail(key); role != "" {
				nestedAgentKey := sessionaddr.Agent(interactiveKey(pCh, pChat, role, instance))
				if nestedRec, nestedErr := svc.Get(nestedAgentKey); nestedErr == nil && nestedRec != nil {
					rec, err = nestedRec, nil
				}
			}
		}
	}
	if err != nil || rec == nil {
		if _, _, role, instance := parseInteractiveKeyTail(key); role != "" && instance != "" {
			if legacyRec, legacyErr := svc.Get(sessionaddr.Agent(role + "/" + instance)); legacyErr == nil && legacyRec != nil &&
				legacyRec.ParentChannel != "" && legacyRec.ParentChatID != "" &&
				interactiveKey(legacyRec.ParentChannel, extractOriginChatID(legacyRec.ParentChatID), legacyRec.RoleName, legacyRec.Instance) == key {
				rec, err = legacyRec, nil
			}
		}
	}
	if decideRestore(inMemory, rec, err) != restoreYes {
		return false
	}
	if rerr := a.restoreOneAgent(ctx, *rec); rerr != nil {
		log.WithError(rerr).WithFields(log.Fields{
			"key": key, "role": roleName, "status": rec.Status,
		}).Warn("SpawnInteractive: 注册表有记录但恢复失败，按新建处理（该实例的历史将不可见）")
		return false
	}
	log.WithFields(log.Fields{
		"key": key, "role": roleName, "status": rec.Status,
	}).Info("SpawnInteractive: 已从注册表恢复既有实例（重启恢复）——返回\"已存在\"，不新建")
	return true
}
