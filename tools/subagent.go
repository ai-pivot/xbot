package tools

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"xbot/internal/sessionaddr"
	"xbot/llm"
)

// InteractiveSubAgentManager 扩展 SubAgentManager，支持 interactive mode。
// agent 包的 Agent 实现此接口（如果是 nil 则不支持 interactive）。
type InteractiveSubAgentManager interface {
	SubAgentManager
	// SpawnInteractive 创建/复用 interactive SubAgent session 并执行任务。
	// instance 为空时行为与旧版一致；设置 instance 后同一 role 可创建多个独立 session。
	// model 为可选的模型覆盖，为空时继承主 Agent 模型。
	SpawnInteractive(ctx *ToolContext, task, roleName, systemPrompt string, allowedTools []string, caps SubAgentCapabilities, instance, model string) (string, error)
	// SendInteractive 向已有的 interactive session 发送消息。
	SendInteractive(ctx *ToolContext, task, roleName, systemPrompt string, allowedTools []string, caps SubAgentCapabilities, instance, model string) (string, error)
	// UnloadInteractive 结束 interactive session（巩固记忆 + 清理）。
	//
	// ⚠️ 破坏性且不可逆：会把注册表状态级联标记为 unloaded，而**重启恢复
	// （restoreInteractiveTree）明确跳过 unloaded** —— unload 之后该实例的历史
	// 不会被 restore 找回来。只想释放内存/打断当前迭代 → 用 InterruptInteractive；
	// 只有确定「这个实例及其历史都不再需要」时才 unload。
	UnloadInteractive(ctx *ToolContext, roleName, instance string) error
	// InspectInteractive 返回 interactive session 的最近活动摘要（tail 风格）。
	InspectInteractive(ctx *ToolContext, roleName, instance string, tailCount int) (string, error)
	// InterruptInteractive 中断 interactive session 当前正在执行的迭代。
	InterruptInteractive(ctx *ToolContext, roleName, instance string) error
}

type SubAgentTool struct{}

func (t *SubAgentTool) Name() string {
	return "SubAgent"
}

func (t *SubAgentTool) Description() string {
	return `Delegate work to an independent sub-agent with a role from <available_agents>.

Both role and instance are REQUIRED on every call (copy role verbatim from <available_agents>; instance is a stable unique ID like "review-1").
Sub-agents run in background by default: spawn returns a task ID immediately and completion arrives automatically as a notification. Use task_status/task_wait for async tasks, or set background=false to block for the reply.
Set interactive=true for persistent multi-turn sessions controlled via action: "send", "inspect", "interrupt" (stop current turn), or "unload" (irreversibly terminates and discards session recovery).`
}

func (t *SubAgentTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		{Name: "task", Type: "string", Description: "Task or message (required for spawn and action=\"send\")."},
		{Name: "role", Type: "string", Description: "REQUIRED. Exact role from <available_agents> (e.g. \"explore\").", Required: true},
		{Name: "instance", Type: "string", Description: "REQUIRED. Stable unique ID for this sub-agent (e.g. \"review-1\").", Required: true},
		{Name: "interactive", Type: "boolean", Description: "Create/reuse a persistent multi-turn session."},
		{Name: "background", Type: "boolean", Description: "Run in background (default: true; set false to block for final reply)."},
		{Name: "action", Type: "string", Description: `Control action: "send", "inspect", "interrupt", or "unload" (irreversible).`},
		{Name: "tail", Type: "integer", Description: `For action="inspect": recent iterations to show (default: 5).`},
		{Name: "model_tier", Type: "string", Description: `Override model tier: "vanguard" (strongest), "balance" (default), or "swift" (fastest).`},
		{Name: "fork", Type: "string", Description: `Fork context into a NEW sub-agent (invalid with action): "me", "role:instance", "agent:role/instance", or a full session key.`},
		{Name: "isolation", Type: "string", Description: `Workspace isolation: "shared" (default) or "worktree" (isolated git worktree).`},
	}
}

func (t *SubAgentTool) Execute(ctx *ToolContext, input string) (*ToolResult, error) {
	params, err := parseToolArgs[struct {
		Task        string `json:"task"`
		Role        string `json:"role"`
		Interactive bool   `json:"interactive"`
		// *bool so "background" defaults to TRUE (background) unless the LLM
		// explicitly passes background=false to block synchronously.
		Background *bool  `json:"background"`
		Action     string `json:"action"`
		Instance   string `json:"instance"`
		Tail       int    `json:"tail"`
		ModelTier  string `json:"model_tier"`
		Fork       string `json:"fork"`
		Isolation  string `json:"isolation"`
	}](input)
	if err != nil {
		return nil, err
	}

	// fork is only valid when creating a NEW session. On existing sessions
	// (action="send") or control actions the session already has its context.
	if params.Fork != "" && params.Action != "" {
		return nil, fmt.Errorf("fork is only valid when creating a new session (omit action), not with action=%q", params.Action)
	}

	// Default: BACKGROUND. Sub-agents run async by default — spawn returns
	// immediately with a task ID, completion is injected as a notification and
	// can be awaited via task_wait. Explicit background=false blocks the parent
	// turn until the final reply arrives.
	background := true
	if params.Background != nil {
		background = *params.Background
	}

	requiresTask := params.Action == "" || params.Action == "send"
	if requiresTask && params.Task == "" {
		return nil, fmt.Errorf("task is required")
	}

	const maxTaskLength = 50 * 1024 // 50KB
	if len(params.Task) > maxTaskLength {
		return nil, fmt.Errorf("task parameter exceeds maximum allowed size (%d bytes)", maxTaskLength)
	}

	// role：best-effort（用户决策 2026-09-16）—— 缺省/拼写不准都尽量匹配，
	// 只有"有歧义"（并列最高分 / 多个名字候选）才报错。解析在下面（需要
	// sandbox / 工作目录上下文才能枚举可见角色）。
	if params.Instance == "" {
		return nil, fmt.Errorf("instance is required — provide a unique ID (e.g. \"task-1\") to identify this session. Use different instance values to run multiple sub-agents of the same role in parallel")
	}

	// 检查 ctx 是否为 nil，避免后续访问 panic
	if ctx == nil {
		return nil, fmt.Errorf("tool context is required")
	}

	// Ensure global agents are synced to workspace
	EnsureSynced(ctx)

	originUserID := ctx.OriginUserID
	if originUserID == "" {
		originUserID = ctx.SenderID // fallback：兼容旧数据
	}

	var userAgentDirs []string
	var roleSb Sandbox
	var roleUserID string
	if shouldUseSandbox(ctx) {
		roleSb = ctx.Sandbox
		roleUserID = ctx.OriginUserID
		if roleUserID == "" {
			roleUserID = ctx.SenderID
		}
		// Remote sandbox: agents were synced to runner's workspace/agents/ by syncToRunner.
		// Use runner workspace paths instead of server-local paths.
		if sbDir := sandboxBaseDir(ctx); sbDir != "" {
			userAgentDirs = append(userAgentDirs, filepath.Join(sbDir, "agents"))
		}
	} else {
		// Local / docker mode: use server-local paths
		if originUserID != "" && ctx.WorkingDir != "" {
			userAgentDirs = append(userAgentDirs, UserAgentsRoot(ctx.WorkingDir, originUserID))
		}
		if ctx.WorkspaceRoot != "" {
			userAgentDirs = append(userAgentDirs, filepath.Join(ctx.WorkspaceRoot, ".agents"))
		}
	}
	// ⛔ role 自动推断**只允许用于 spawn（新建会话）**。
	//
	// send / inspect / interrupt / unload 是对**已存在会话**寻址：这里**绝不能**推断或
	// 回填 role —— 否则"模型没传 role"会被换成一个**编造的 role**。现场（2026-09-17
	// 09:06）：会话 `explore:fuse-attn` 真实 role 是 explore，却被自动配上 `qa`
	// ⇒ 解析器按 role 找不到 ⇒ 报错，且两次调用表现不一致（用户："那个 qa 是有 bug
	// 你自动给他设置的"）。这些 action 的 role 原样透传（允许为空），由 agent 侧在
	// **发起者的子代理树内**按 instance 匹配。
	role := &SubAgentRole{Name: params.Role}
	roleNote := ""
	if params.Action == "" {
		resolvedRole, _, roleErr := ResolveSubAgentRoleSandbox(ctx.Ctx, params.Role, params.Task, roleSb, roleUserID, userAgentDirs...)
		if roleErr != nil {
			return nil, roleErr
		}
		role = resolvedRole
		// 下游全部用 params.Role 做会话 key / AgentChannel 名 —— 匹配成功后必须回填。
		params.Role = role.Name
	}

	// Resolve model: model_tier param > role.Model > "balance" (default tier)
	effectiveModel := role.Model
	if params.ModelTier != "" {
		effectiveModel = params.ModelTier
	}
	if effectiveModel == "" {
		effectiveModel = "balance"
	}

	if ctx.Manager == nil {
		return nil, fmt.Errorf("sub-agent capability not available")
	}

	// Interactive mode handling.
	// one-shot（RunSubAgent）已废弃：所有 SubAgent 默认创建/复用 interactive
	// session，持久化到 DB（channel="agent"），保证 Web/CLI 任何时候打开任何
	// 代理都能看到完整历史（one-shot 用随机 instance 且跑完即销毁，历史不可见，
	// 直到新的 SSE 事件到达才恢复 —— 用户报告的问题根因）。
	{
		im, ok := ctx.Manager.(InteractiveSubAgentManager)
		if !ok {
			return nil, fmt.Errorf("interactive mode not supported by current agent")
		}

		switch params.Action {
		case "unload":
			if err := im.UnloadInteractive(ctx, params.Role, params.Instance); err != nil {
				return nil, err
			}
			// Unregister scoped AgentChannel from Dispatcher
			agentChName := scopedAgentChannelName(ctx, params.Role, params.Instance)
			if ctx.UnregisterAgentChannel != nil {
				ctx.UnregisterAgentChannel(agentChName)
			}
			return NewResult(fmt.Sprintf("%sInteractive session for role %q unloaded successfully.", roleNote, params.Role)), nil

		case "send":
			if params.Task == "" {
				return nil, fmt.Errorf("task is required for action=\"send\"")
			}
			result, err := im.SendInteractive(ctx, params.Task, params.Role, appendRoleRules(ctx, role), role.AllowedTools, role.Capabilities, params.Instance, effectiveModel)
			if err != nil {
				return nil, fmt.Errorf("interactive send failed: %w", err)
			}
			return NewResult(roleNote + result), nil

		case "inspect":
			tailCount := params.Tail
			if tailCount <= 0 {
				tailCount = 5
			}
			result, err := im.InspectInteractive(ctx, params.Role, params.Instance, tailCount)
			if err != nil {
				return nil, fmt.Errorf("inspect failed: %w", err)
			}
			return NewResult(roleNote + result), nil

		case "interrupt":
			if err := im.InterruptInteractive(ctx, params.Role, params.Instance); err != nil {
				return nil, err
			}
			return NewResult(fmt.Sprintf("%sInteractive session for role %q (instance=%q) interrupted.", roleNote, params.Role, params.Instance)), nil

		default:
			// Propagate background flag via ToolContext metadata.
			// Default is background=true; explicit false blocks synchronously.
			if ctx.Metadata == nil {
				ctx.Metadata = make(map[string]string)
			}
			if background {
				ctx.Metadata["background"] = "true"
			} else {
				ctx.Metadata["background"] = "false"
			}
			// Propagate fork source via ToolContext metadata (same pattern as
			// background). Empty = no fork. Resolved by the agent layer in
			// SpawnInteractiveSession.
			ctx.Metadata["fork"] = params.Fork

			// Optional Git Worktree isolation: when isolation="worktree" in local
			// mode inside a git repository, give this parallel sub-agent its own
			// isolated worktree + branch so concurrent edits never clobber files.
			// On non-git workspaces or minimal OS (e.g. RISC-V OS without git),
			// CreateSubAgentWorktree returns (nil, nil) and falls back cleanly.
			spawnCtx := ctx
			var worktreeNote string
			if strings.EqualFold(strings.TrimSpace(params.Isolation), "worktree") && !shouldUseSandbox(ctx) {
				baseDir := ctx.CurrentDir
				if baseDir == "" {
					baseDir = ctx.WorkspaceRoot
				}
				if baseDir == "" {
					baseDir = ctx.WorkingDir
				}
				wt, wtErr := CreateSubAgentWorktree(ctx.Ctx, baseDir, params.Instance)
				if wtErr != nil {
					worktreeNote = fmt.Sprintf("[worktree isolation skipped: %v; running in shared workspace]\n", wtErr)
				} else if wt != nil {
					copied := *ctx
					copied.WorkingDir = wt.WorktreePath
					copied.WorkspaceRoot = wt.WorktreePath
					copied.CurrentDir = wt.WorktreePath
					if ctx.Metadata != nil {
						copied.Metadata = make(map[string]string, len(ctx.Metadata)+2)
						for k, v := range ctx.Metadata {
							copied.Metadata[k] = v
						}
					} else {
						copied.Metadata = make(map[string]string, 2)
					}
					copied.Metadata["worktree_path"] = wt.WorktreePath
					copied.Metadata["worktree_branch"] = wt.BranchName
					spawnCtx = &copied
					worktreeNote = fmt.Sprintf("[isolated git worktree: %s (branch %s)]\n", wt.WorktreePath, wt.BranchName)
				}
			}

			// action="" + interactive=true → spawn/reuse
			result, err := im.SpawnInteractive(spawnCtx, params.Task, params.Role, appendRoleRules(spawnCtx, role), role.AllowedTools, role.Capabilities, params.Instance, effectiveModel)
			if err != nil {
				return nil, fmt.Errorf("interactive spawn failed: %w", err)
			}
			roleNote = worktreeNote + roleNote
			// Register session-scoped AgentChannel in Dispatcher so two sessions
			// spawning the same (role, instance) never overwrite/hijack each other.
			agentChName := scopedAgentChannelName(ctx, params.Role, params.Instance)
			if ctx.RegisterAgentChannel != nil {
				baseCtx := *ctx
				if ctx.Metadata != nil {
					baseCtx.Metadata = make(map[string]string, len(ctx.Metadata))
					for k, v := range ctx.Metadata {
						baseCtx.Metadata[k] = v
					}
				}
				sendFn := func(sendCtx context.Context, task string) (string, error) {
					// Copy ToolContext instead of mutating shared ctx.Ctx so
					// concurrent SendMessage calls never race.
					callCtx := baseCtx
					if baseCtx.Metadata != nil {
						callCtx.Metadata = make(map[string]string, len(baseCtx.Metadata))
						for k, v := range baseCtx.Metadata {
							callCtx.Metadata[k] = v
						}
					}
					callCtx.Ctx = sendCtx
					return im.SendInteractive(&callCtx, task, params.Role, appendRoleRules(&callCtx, role), role.AllowedTools, role.Capabilities, params.Instance, effectiveModel)
				}
				if regErr := ctx.RegisterAgentChannel(agentChName, sendFn); regErr != nil {
					// Non-fatal: SubAgent works, but SendMessage routing won't work
					result += fmt.Sprintf("\n\nWarning: AgentChannel registration failed: %v", regErr)
				}
			}
			return NewResult(roleNote + result), nil
		}
	}
}

// scopedAgentChannelName scopes Dispatcher AgentChannel registration to the
// owning root session so two independent sessions spawning the same
// (role, instance) never overwrite or hijack each other's channel.
func scopedAgentChannelName(ctx *ToolContext, role, instance string) string {
	if ctx != nil {
		root := strings.TrimSpace(ctx.RootSessionKey)
		if root == "" && ctx.Channel != "" && ctx.ChatID != "" {
			root = sessionaddr.Key(ctx.Channel, ctx.ChatID)
		}
		if root != "" {
			if instance != "" {
				return sessionaddr.Agent(root + "/" + role + ":" + instance)
			}
			return sessionaddr.Agent(root + "/" + role)
		}
	}
	return sessionaddr.Agent(role + "/" + instance)
}
