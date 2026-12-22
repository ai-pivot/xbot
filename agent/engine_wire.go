package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"xbot/internal/sessionaddr"

	"xbot/agent/hooks"
	"xbot/bus"
	channelpkg "xbot/channel"
	"xbot/channel/cli"
	"xbot/config"
	"xbot/llm"
	log "xbot/logger"
	"xbot/memory"
	"xbot/memory/letta"
	"xbot/oauth"
	"xbot/protocol"
	"xbot/session"
	"xbot/tools"
)

// todoManagerAdapter wraps tools.TodoManager to implement TodoManagerProvider.
type todoManagerAdapter struct {
	mgr *tools.TodoManager
}

func (a *todoManagerAdapter) GetTodoSummary(sessionKey string) string {
	return a.mgr.GetTodoSummary(sessionKey)
}

func (a *todoManagerAdapter) GetTodoItems(sessionKey string) []TodoProgressItem {
	items := a.mgr.GetTodos(sessionKey)
	result := make([]TodoProgressItem, len(items))
	for i, item := range items {
		result[i] = TodoProgressItem{Text: item.Text, Status: item.Status}
	}
	return result
}

func (a *todoManagerAdapter) ClearTodos(sessionKey string) {
	a.mgr.SetTodos(sessionKey, nil)
}

// applyUserContextLimits applies the user's per-model limits (max_context +
// max_output, from PerModelConfig / subscription defaults via UserContext) to
// the agent-level ContextManagerConfig, returning a fresh copy so the shared
// base (with its sync.RWMutex) is never polluted.
// 模型级别配置优先级高于全局值：
//   - userMaxCtx > 0 → 覆盖 MaxContextTokens；== 0 → 回退 base 值
//   - userMaxOut > 0 → 覆盖 MaxOutputTokens（压缩输出预算上限——"总是优先用
//     用户配置"，压缩的 targetTokens hard cap 与 API max_tokens 都不再用固定
//     16000/32768）；== 0 → base 值（通常 0 = 未配置 → compactMessages 用默认 cap）
func applyUserContextLimits(base *ContextManagerConfig, userMaxCtx, userMaxOut int) *ContextManagerConfig {
	if base == nil {
		return nil
	}
	effective := base.MaxContextTokens
	if userMaxCtx > 0 {
		effective = userMaxCtx
	}
	if effective <= 0 {
		return base
	}
	if effective == base.MaxContextTokens && userMaxOut <= 0 {
		return base
	}
	if effective == base.MaxContextTokens && userMaxOut == base.MaxOutputTokens {
		return base
	}
	return &ContextManagerConfig{
		MaxContextTokens:     effective,
		CompressionThreshold: base.CompressionThreshold,
		CompressionModel:     base.CompressionModel,
		MaxOutputTokens:      userMaxOut,
		DefaultMode:          base.DefaultMode,
	}
}

// buildBaseRunConfig 构建主 Agent（main/cron）共用的基础 RunConfig。
// 包含 LLM、身份、工作区、工具执行器、循环控制、HookManager 等公共字段。
// 返回 (RunConfig, userMaxContext) — userMaxContext 为用户在 Settings 中设置的值，0 表示未设置。
func (a *Agent) buildInteractiveSendReviveFn() func(ctx context.Context, req tools.InteractiveSendRequest) (bool, string, error) {
	return func(ctx context.Context, req tools.InteractiveSendRequest) (bool, string, error) {
		if a == nil {
			return false, "", nil
		}
		callerCh := strings.TrimSpace(req.Caller.Channel)
		callerChat := strings.TrimSpace(req.Caller.ChatID)
		if (callerCh == "" || callerChat == "") && strings.TrimSpace(req.Caller.SessionKey) != "" {
			if parsedCaller, ok := sessionaddr.Parse(req.Caller.SessionKey); ok {
				if callerCh == "" {
					callerCh = parsedCaller.Channel
				}
				if callerChat == "" {
					callerChat = parsedCaller.ChatID
				}
			}
		}

		targetChat := strings.TrimSpace(req.TargetAddr)
		if parsed, ok := sessionaddr.Parse(targetChat); ok {
			if parsed.Channel != "agent" {
				return false, "", nil
			}
			targetChat = parsed.ChatID
		} else if strings.Contains(targetChat, ":") && !isPhysicalInteractiveKey(targetChat) {
			return false, "", nil
		}

		resolve := func(target string) (string, error) {
			return a.ResolveStructuredTarget(callerCh, callerChat, "agent", target)
		}
		resolvedKey, err := resolve(targetChat)
		if err != nil {
			if errors.Is(err, ErrInvalidAgentAddress) && !strings.Contains(targetChat, "/") {
				return false, "", nil
			}
			if !errors.Is(err, ErrSubAgentNotRegistered) {
				return true, "", err
			}
			if !isPhysicalInteractiveKey(targetChat) {
				if r, inst, ok := strings.Cut(targetChat, "/"); ok && r != "" && inst != "" && !strings.Contains(inst, "/") {
					swapped := inst + "/" + r
					resolvedKey2, err2 := resolve(swapped)
					if err2 == nil {
						resolvedKey, err = resolvedKey2, nil
					} else if !errors.Is(err2, ErrSubAgentNotRegistered) {
						return true, "", err2
					}
				}
			}
			if err != nil {
				return false, "", nil
			}
		}

		if _, ok := a.ensureInteractiveSession(ctx, resolvedKey, req.SenderID); !ok {
			return false, "", nil
		}
		reply, sendErr := a.DeliverToInteractive(ctx, resolvedKey, req)
		return true, reply, sendErr
	}
}

func (a *Agent) buildBaseRunConfig(
	ctx context.Context,
	channel, chatID, senderID string,
	messages []llm.ChatMessage,
	senderName string,
	sandboxUserID string,
) (RunConfig, int) {
	sessionKey := qualifyChatID(channel, chatID)

	// All user-related info is resolved once at processMessage entry and
	// carried via context. No direct LLMFactory/SettingsService access here.
	userCtx := UserContextFromContext(ctx)

	llmClient := userCtx.LLMClient
	model := userCtx.Model
	userMaxCtx := userCtx.MaxContextTokens
	thinkingMode := userCtx.ThinkingMode
	maxOutputTokens := userCtx.MaxOutputTokens

	// LLM 并发限流回调（per-tenant）— resolved by middleware
	llmSemAcquire := userCtx.LLMSemAcquire
	subAgentSem := userCtx.SubAgentSem

	return RunConfig{
		// 对话轮：保留 system_reminder（显式声明；构造点守卫见 run_config_literal_guard_test.go）
		DisableSystemReminder: false,
		// 必需
		LLMClient:    llmClient,
		Model:        model,
		ThinkingMode: thinkingMode,
		Tools:        a.tools,
		Messages:     messages,
		// Agent-lifecycle background tasks (async Pre/Post compress memory
		// hooks etc.) — turn-outliving, Close()-cancelled, WG-tracked.
		SpawnBackground: a.spawnBackgroundTask,

		// 身份
		AgentID: "main",
		Channel: channel,
		ChatID:  chatID,
		SubID:   userCtx.SubID,
		SessionName: func() string {
			_, name := cli.ParseChatID(chatID)
			// Override with the stored label if available (e.g. renamed from "Agent-xxx"
			// to a custom name), so the rename reminder doesn't fire for renamed
			// sessions. Backend-agnostic: works on SQLite and PG alike.
			if a.multiSession != nil && a.multiSession.Store() != nil {
				if label, err := a.multiSession.Store().Tenant().GetChatLabel(channel, chatID); err == nil && label != "" {
					name = label
				}
			}
			return name
		}(),
		SenderID:     senderID,      // 直接调用者 = 原始用户（用于消息路由 + settings/usage 存储 key）
		OriginUserID: sandboxUserID, // 沙箱/工作区用户（飞书身份登录 web 时为飞书 ou_xxx）
		SenderName:   senderName,
		// Precomputed admin decision (agent.admins allowlist; cli/web trusted).
		// Consumed by the tool layer (config tool global keys, ManageTools,
		// subscription/runner actions) via ToolContext.OriginUserIsAdmin.
		OriginUserIsAdmin: a.isAdminSender(channel, sandboxUserID),

		// 工作区 & 沙箱
		WorkingDir:       a.workDir,
		WorkspaceRoot:    a.workspaceRoot(sandboxUserID),
		ReadOnlyRoots:    a.globalSkillDirs,
		SkillsDirs:       a.globalSkillDirs,
		AgentsDir:        a.agentsDir,
		MCPConfigPath:    tools.UserMCPConfigPath(a.workDir, sandboxUserID),
		GlobalMCPConfig:  filepath.Join(a.xbotHome, "mcp.json"),
		DataDir:          a.workDir,
		SandboxEnabled:   userCtx.SandboxMode != "none",
		PreferredSandbox: userCtx.SandboxMode,
		Sandbox:          userCtx.Sandbox,
		SandboxMode:      userCtx.SandboxMode,
		InitialCWD:       a.workDir, // absolute-resolved at buildToolContext time

		// 循环控制
		MaxOutputTokens: maxOutputTokens,

		// Iteration-loop breaker: experimental, default off — must be enabled
		// via config.Agent.Experimental.IterationLoopDetection.
		IterationLoopDetection: a.iterationLoopDetection,

		// Session
		SessionKey: sessionKey,

		// 发送
		SendFunc:                a.sendMessage,
		InjectInbound:           a.injectInbound,
		InteractiveSendReviveFn: a.buildInteractiveSendReviveFn(),

		// 工具执行
		ToolExecutor: a.buildToolExecutor(ctx, channel, chatID, senderID, senderName, sandboxUserID, ""),

		// 读写分离（主 Agent 始终启用）
		EnableReadWriteSplit: true,

		// SessionFinalSent 回调
		SessionFinalSentCallback: func() bool {
			_, sent := a.sessionFinalSent.Load(sessionKey)
			return sent
		},

		// Letta 记忆字段
		ToolContextExtras: a.buildToolContextExtras(channel, chatID),

		// Memory provider — set so buildOutput populates out.Messages for
		// auto-memorize, and CompressionAware hooks fire during compaction.
		Memory: func() memory.MemoryProvider {
			ts, err := a.multiSession.GetOrCreateSession(channel, chatID)
			if err != nil {
				return nil
			}
			return ts.Memory()
		}(),

		// HookManager — inherit from Agent
		HookManager: a.hookManager,

		// PluginManager — inherit from Agent
		PluginManager: a.pluginMgr,

		// PermUsers — from UserContext (resolved at processMessage entry)
		PermUsers: userCtx.PermUsers,

		// TUI/Config callbacks — inherit from Agent (CLI local mode)
		TUICtrlFn:    a.tuiCtrlFn,
		ConfigGetFn:  a.configGetFn,
		ConfigSetFn:  a.configSetFn,
		ChatRenameFn: a.renameSession,

		// Remote TUI control — detect RemoteCLIChannel and inject WS-based callback
		RemoteTUICtrlFn: a.buildRemoteTUICtrlFn(channel, chatID),

		// Subscription listing — from LLMFactory
		ListLLMSubs: a.listLLMSubsFn(userCtx),

		// Subscription read/write — from LLMFactory (for config tool)
		GetActiveSubFieldFn: a.getActiveSubFieldFn(userCtx, channel, chatID),
		UpdateActiveSubFn:   a.updateActiveSubFn(userCtx, channel),

		// LLM 并发限流回调（per-tenant）
		LLMSemAcquire:             llmSemAcquire,
		EnableConcurrentSubAgents: true,
		SubAgentSem:               subAgentSem,
	}, userMaxCtx
}

// buildMainRunConfig 为主 Agent 构建完整的 RunConfig。
// 从 processMessage / handleCardResponse 调用。
func (a *Agent) buildMainRunConfig(
	ctx context.Context,
	msg bus.InboundMessage,
	messages []llm.ChatMessage,
	tenantSession *session.TenantSession,
	autoNotify bool,
) RunConfig {
	channel, chatID, senderID, senderName := msg.Channel, msg.ChatID, msg.SenderID, msg.SenderName
	sessionKey := qualifyChatID(channel, chatID)

	// 飞书身份登录 web 时，用飞书用户 ID 作为沙箱用户 ID，
	// 确保 web 端与飞书端共用同一个 Docker 容器和工作区。
	feishuUserID := msg.Metadata["feishu_user_id"]
	sandboxUserID := senderID
	if feishuUserID != "" {
		sandboxUserID = feishuUserID
	}

	cfg, userMaxCtx := a.buildBaseRunConfig(ctx, channel, chatID, senderID, messages, senderName, sandboxUserID)

	// turn 级触发来源：主 Agent 的 cron 回落路径（drainAndProcessNotifications →
	// injectBgUserMessageWithTriggerSource）会把它写进入站 metadata。
	// 主会话 turn 没有父会话，抑制不作用于这里；但字段必须说真话（可观测性 +
	// 避免未来读到假的 ""）。
	cfg.TriggerSource = msg.Metadata[triggerSourceMetadataKey]

	// TurnID is assigned by chatProcessLoop (per-session monotonic counter) and
	// carried via msg.Metadata. Propagate to RunConfig so every progress event
	// and the final reply carry it for frontend association.
	// Resume turns REUSE the interrupted turn's id (resolveResumeTurnID) — the
	// dequeued turn_id maps the resumed work onto the same turn as the
	// interrupted work, so the frontend renders ONE assistant block.
	if raw := msg.Metadata["turn_id"]; raw != "" {
		if tid, err := strconv.ParseUint(raw, 10, 64); err == nil {
			cfg.TurnID = tid
		} else {
			log.WithFields(log.Fields{"raw": raw}).Warn("buildMainRunConfig: failed to parse turn_id from metadata")
		}
	}

	// Resume turn iteration continuation: the resumed Run reuses the interrupted
	// turn's id, and the turn's iteration_history already holds the interrupted
	// Run's records (iterations 1..K). Restarting at 1 would collide ((turn_id,
	// iteration) duplicates in iteration_history) and the frontend's
	// committed-turn shadow-lift (iteration events upgrade a committed turn only
	// when ev.iter > maxIter) would drop every resumed iteration as a "replay".
	// Continue at K+1 via IterationStart so the turn's iterations stay contiguous.
	if msg.Metadata["resume_turn"] == "true" && cfg.TurnID > 0 {
		if maxIter, err := tenantSession.GetMaxIterationForTurn(cfg.TurnID); err != nil {
			log.WithFields(log.Fields{
				"chat_id": chatID,
				"turn_id": cfg.TurnID,
			}).WithError(err).Warn("buildMainRunConfig: GetMaxIterationForTurn failed, resume starts iterations at 1")
		} else if maxIter > 0 {
			cfg.IterationStart = maxIter
			log.WithFields(log.Fields{
				"chat_id":         chatID,
				"turn_id":         cfg.TurnID,
				"iteration_start": maxIter,
			}).Info("Resume turn continues interrupted turn's iteration numbering")
		}
	}

	// Turn-level wire identity (STATE-MODEL P2/P3′ + C-6): the tool call id is
	// assigned BEFORE the tool first appears in any frame (so the generating
	// entry and the executing entry share one identity), and every finished
	// iteration reports its complete block as a `done` frame through the tracker
	// that guarantees "exactly one per iteration".
	cfg.ToolCallID = func(iteration, index int, providerID string) string {
		return a.toolCallID(sessionKey, cfg.TurnID, iteration, index)
	}
	cfg.OnIterationDone = func(block protocol.IterationBlock) {
		a.emitIterationDone(channel, chatID, block)
	}
	cfg.OnCompaction = func(ev protocol.CompactionEvent) {
		a.emitCompaction(channel, chatID, ev)
	}

	// 可观测性：把 session / user / turn 标识传给 Run，使每次 LLM HTTP 请求
	// 携带 X-Session-Id / X-User-Id / X-Turn-Id（X-Request-Id 在 generateResponse
	// 每次调用生成），对标 Codex / Claude Code，便于在 LLM 提供商侧按会话追踪
	// 请求、定位接口问题。
	cfg.Observability = llm.Observability{
		SessionID: sessionKey,
		UserID:    senderID,
		TurnID:    int64(cfg.TurnID),
	}

	// Track the current iteration per session so stream callbacks can stamp it
	// on stream_content events. The frontend uses the iteration to clear the
	// previous iteration's content/tools when a new iteration begins with only
	// stream events (structured boundary event may be coalesced/lost in SSE).
	//
	// CRITICAL: use the ORIGIN key (qualifyChatID(channel, chatID)), NOT the
	// physical sessionKey (which may be overridden to physicalChannel:chatID
	// at line 267 for web-users-browsing-CLI-sessions). buildStreamCallbacks
	// computes progressKey = qualifyChatID(channel, chatID) and reads
	// activeIteration via getActiveIteration(progressKey) — if OnIterationChange
	// writes to the physical key while getActiveIteration reads the origin key,
	// they mismatch and getActiveIteration returns the stale initial value (1)
	// on every iteration.
	cfg.OnIterationChange = func(iteration int) {
		originKey := qualifyChatID(channel, chatID)
		if state, ok := a.bgSessionStates.Load(originKey); ok {
			state.(*bgSessionState).activeIteration.Store(int64(iteration))
		}
	}

	// physical_channel: the channel the user is actually connected through.
	// When a web user browses a CLI-created session, msg.Channel is "cli"
	// (the session's origin channel), but the user is on "web". Channel-scoped
	// tools (like display_html) must resolve against the physical channel,
	// not the session origin.
	physicalChannel := msg.Metadata["physical_channel"]
	if physicalChannel != "" && physicalChannel != channel {
		// Override SessionKey so AsDefinitionsForSession/GetForSession find
		// channel-scoped tools registered under the physical channel.
		sessionKey = sessionaddr.Key(physicalChannel, chatID)
		cfg.SessionKey = sessionKey
		// RootSessionKey must use the CANONICAL session key (origin channel),
		// NOT the physical channel. Offload data is session-scoped — it must
		// be stored and recalled under the same key regardless of whether the
		// session is accessed via web or CLI. Using the physical key would
		// split offload data across web:/cli: directories for the same session.
		cfg.RootSessionKey = qualifyChatID(channel, chatID)
		// Rebuild ToolExecutor with the physical channel so tool EXECUTION
		// also resolves channel-scoped tools correctly.
		cfg.ToolExecutor = a.buildToolExecutor(ctx, channel, chatID, senderID, senderName, sandboxUserID, physicalChannel)
	}

	// Identity is resolved at processMessage entry and carried via ctx.
	// ResolveUserContext already preferred metadata injection (from the
	// channel boundary) over re-resolving via (channel, senderID).
	userCtx := UserContextFromContext(ctx)
	cfg.UserID = userCtx.UserID
	cfg.Role = userCtx.Role
	if cfg.UserID == 0 {
		cfg.UserID = 1 // standalone mode default
	}
	if cfg.Role == "" {
		cfg.Role = "user" // safe default
	}

	// 从 tenant session 获取租户 ID，用于 per-tenant 工具可见性
	cfg.TenantID = tenantSession.TenantID()

	// Use session CWD for InitialCWD (may differ from a.workDir when the user Cd'd).
	if cwd := tenantSession.GetCurrentDir(); cwd != "" {
		cfg.InitialCWD = cwd
	}

	// Wire peer message injection for inter-session communication.
	cfg.PeerMessageFn = a.injectPeerMessage

	// 保留 FeishuUserID 供 buildToolContext 等处使用
	cfg.FeishuUserID = feishuUserID

	// 主 Agent 特有字段
	cfg.Session = tenantSession

	// Token 状态持久化：Run() 结束后写入 DB，重启后恢复
	if extras := cfg.ToolContextExtras; extras != nil && extras.MemorySvc != nil && extras.TenantID != 0 {
		memSvc := extras.MemorySvc
		tenantID := extras.TenantID
		cfg.SaveTokenState = func(promptTokens, completionTokens int64) {
			if err := memSvc.SetTokenState(context.Background(), tenantID, promptTokens, completionTokens); err != nil {
				log.WithError(err).WithField("tenant_id", tenantID).Warn("Failed to persist token state")
			}
		}
		// Per-message exact token accounting: after each LLM API call,
		// write the API's prompt_tokens to the most recent user message.
		// Rewind reads this value to restore accurate token state without estimation.
		cfg.SaveContextTokens = func(promptTokens int64) {
			if err := tenantSession.SaveContextTokens(promptTokens); err != nil {
				log.WithError(err).WithField("tenant_id", tenantID).Warn("Failed to save context tokens")
			}
		}
	}
	// SaveStreamStats: persist stream timing stats to session-level storage
	// (survives turn end, unlike lastProgressSnapshot which is deleted).
	progressKey := qualifyChatID(channel, chatID)
	cfg.SaveStreamStats = func(stats *protocol.StreamStats) {
		if stats == nil {
			return
		}
		a.lastStreamStats.Store(progressKey, stats)
	}

	// OAuth 处理
	cfg.OAuthHandler = a.buildOAuthHandler(channel, chatID, senderID, sessionKey)

	// Structured progress has one channel-agnostic snapshot/log producer.
	// Every ProgressSender receives the exact same protocol event; channel
	// transports only handle delivery and never derive semantic history.
	// Set up BEFORE ProgressNotifier so we can detect structured availability.
	if handler := a.buildProgressEventHandler(chatID, channel); handler != nil {
		done := ctx.Done()
		cfg.ProgressEventHandler = func(ev *ProgressEvent) {
			select {
			case <-done:
				// PhaseDone is the authoritative final snapshot and must survive
				// cancellation for every channel.
				if ev != nil && ev.Structured != nil && ev.Structured.Phase == PhaseDone {
					handler(ev)
				}
				return
			default:
			}
			handler(ev)
		}
	}

	// ProgressNotifier sends text-based progress as a regular message. It is
	// enabled by CHANNEL CAPABILITY (autoNotify = PreReplyNotifier — Feishu
	// patches the existing message with progress text, QQ sends separate
	// messages), NOT by the absence of a ProgressEventHandler. Every channel
	// now has a ProgressEventHandler (needed for /su viewing + PhaseDone), so
	// keying on `ProgressEventHandler == nil` silently disabled text progress
	// for all channels. CLI/Web have structured progress (ProgressSender) —
	// autoNotify=false there, so no text pollution.
	if autoNotify {
		cfg.ProgressNotifier = func(lines []string, _ string) {
			if len(lines) > 0 {
				if err := a.sendMessage(channel, chatID, lines[0]); err != nil {
					log.Warn("Failed to send progress: ", err)
				}
			}
		}
	} else {
		cfg.ProgressNotifier = func(lines []string, _ string) {}
	}

	// 注入 ContextManager
	cfg.ContextManager = a.GetContextManager()
	// 用户 per-model 配置（max_context + max_output）优先于 agent 级全局值：
	// max_output 透传到压缩的输出预算（compactMessages 的 hard cap 与 API
	// max_tokens 都用用户值，不用固定 16000/32768——用户配置是权威）。
	cfg.ContextManagerConfig = applyUserContextLimits(a.contextManagerConfig, userMaxCtx, cfg.MaxOutputTokens)

	// After Cd changes session CWD, refresh all plugin contexts so script plugins
	// (e.g. git-info) re-execute in the new directory.
	if a.pluginMgr != nil {
		cfg.RefreshPluginWorkDir = func(dir, channel, chatID string, tenantID int64) {
			a.pluginMgr.RefreshWorkDir(dir, channel, chatID, tenantID)
		}
	}

	// Per-user token usage tracking (persisted to SQLite)
	cfg.RecordUserTokenUsage = func(senderID, model string, inputTokens, outputTokens, cachedTokens, conversationCount, llmCallCount int) {
		if err := a.multiSession.RecordUserTokenUsage(senderID, model, inputTokens, outputTokens, cachedTokens, conversationCount, llmCallCount); err != nil {
			log.WithError(err).WithField("sender_id", senderID).Warn("Failed to record user token usage")
		}
	}

	// SpawnAgent（主 Agent 可以创建 SubAgent）
	// ctx already carries UserContext — SubAgent inherits it via context.
	cfg.SpawnAgent = func(ctx context.Context, inMsg bus.InboundMessage) (*channelpkg.OutboundMsg, error) {
		return a.spawnSubAgent(ctx, inMsg)
	}

	// OffloadStore — Layer 1 offload
	cfg.OffloadStore = a.offloadStore

	// MaskStore — Observation Masking 已于 2026-11-20 永久下线。
	//
	// 下线原因（实证，非推测）：mask 会把旧 tool result 的 Content 换成
	// `📂 [masked:mk_xxx]`，并把"纯工具组"的 assistant.Content 折叠成
	// `📂 [batch: N tool calls folded] Shell({...}), Read({...})`，然后通过
	// Session.AppendMasks 作为不可变的历史记录**写进数据库**（replay 时再应用）。
	// 后果有两条：
	//   1. 训练数据导出会把折叠摘要和 placeholder 当成模型自己的正文，
	//      导出 22 条 `📂 [batch: ...]` + 46 处文本形式的工具调用，
	//      直接教坏模型"把工具调用写成文字而不真的调用"；
	//   2. 历史被不可逆改写，真实工具输出只留在 mask store 里，context 重建不可能。
	// 上下文压力现在只走 OffloadStore + compaction 两条路。
	cfg.MaskStore = nil
	streamDisabled := userCtx.GetSetting("enable_stream") == "false"

	// Stream — default ON for all channels; wire callbacks per channel type.
	if !streamDisabled {
		cfg.Stream = true
		if a.channelFinder != nil {
			// ⛔ per-session 持久 seq（不是 per-Run 局部变量）：resume 后新 run 的
			//    seq 必须继续高于客户端水位，否则事件会被误判"重放"丢弃。
			progressSeq := a.progressSeqFor(cfg.SessionKey)
			cfg.ProgressSeq = progressSeq
			cfg.StreamContentFunc, cfg.StreamReasoningFunc, cfg.StreamToolCallFunc, cfg.StreamUsageFunc, cfg.ResetStreamTiming = a.buildStreamCallbacks(chatID, channel, progressSeq, cfg.TurnID, cfg.SessionKey, cfg.TenantID)
		}
	}

	// ContextEditor — Context Editing（精确编辑上下文）
	if a.contextEditor != nil {
		cfg.ContextEditor = NewContextEditor(a.contextEditor.Store)
	}

	// TodoManager — TODO 状态查询
	if a.todoManager != nil {
		cfg.TodoManager = &todoManagerAdapter{mgr: a.todoManager}
	}

	// GoalManager — 目标注入 progress events
	cfg.GoalManager = a.goalManager

	// InteractiveCallbacks — interactive SubAgent 支持
	cfg.InteractiveCallbacks = &InteractiveCallbacks{
		SpawnFn: func(ctx context.Context, roleName string, msg bus.InboundMessage) (*channelpkg.OutboundMsg, error) {
			return a.SpawnInteractiveSession(ctx, roleName, msg)
		},
		SendFn: a.SendToInteractiveSession,
		UnloadFn: func(ctx context.Context, roleName, instance string) error {
			return a.UnloadInteractiveSession(ctx, roleName, channel, chatID, instance)
		},
		InterruptFn: func(ctx context.Context, roleName, instance string) error {
			return a.InterruptInteractiveSession(ctx, roleName, channel, chatID, instance)
		},
		InspectFn: func(ctx context.Context, roleName, instance string, tail int) (string, error) {
			return a.InspectInteractiveSession(ctx, roleName, channel, chatID, instance, tail)
		},
		ListActiveFn: func(ch, cid string) []SubAgentStatus {
			return interactiveSessionsToStatuses(a.ListInteractiveSessions(ch, cid))
		},
	}

	return cfg
}

// filterSubAgentTools 根据白名单过滤子 Agent 工具集。
// 以下工具永久可用，不受白名单限制：
//   - TodoWrite（todo 列表是所有 agent 的通用工作记忆：任何 role 都应能记录/更新待办，
//     不该要求每个 agent 定义都在 tools 里声明它）
//   - SubAgent（如果 caps.SpawnAgent=true）
//   - offload_recall、recall_masked（SubAgent 需要访问父 Agent 的 offload/mask 数据）
//   - SendMessage、CreateChat（interactive SubAgent 群聊/agent 间通信必需）
func filterSubAgentTools(subTools *tools.Registry, allowedTools []string, caps tools.SubAgentCapabilities, interactive bool) {
	if len(allowedTools) == 0 {
		return
	}
	allowed := make(map[string]bool, len(allowedTools))
	for _, name := range allowedTools {
		allowed[name] = true
	}
	for _, tool := range subTools.List() {
		toolName := tool.Name()
		// TodoWrite：所有 agent 默认可用（通用 todo 工具）
		if toolName == "TodoWrite" {
			continue
		}
		// SubAgent 工具：如果 SpawnAgent=true，始终保留
		if toolName == "SubAgent" && caps.SpawnAgent {
			continue
		}
		// offload_recall / recall_masked：SubAgent 始终可用
		if toolName == "offload_recall" || toolName == "recall_masked" {
			continue
		}
		// SendMessage / CreateChat：interactive SubAgent 始终可用（群聊通信）
		if interactive && (toolName == "SendMessage" || toolName == "CreateChat") {
			continue
		}
		if !allowed[toolName] {
			subTools.Unregister(toolName)
		}
	}
}

// resolveSubAgentCWD 解析子 Agent 的当前工作目录。
// 继承父 Agent 的 CWD，无则默认 workDir。
func resolveSubAgentCWD(parentCtx *tools.ToolContext, workDir string) (cwd string) {
	cwd = parentCtx.CurrentDir
	if cwd == "" {
		cwd = workDir
	}
	return
}

// buildSubAgentRunConfig 为 SubAgent 构建 RunConfig。
// SubAgent 使用独立工具集、无 session、有压缩（独立 ContextManager）、无进度通知。
// Phase 2: SubAgent 通过 RunConfig 继承父 Agent 的工作区配置，
// 使用统一的 defaultToolExecutor + buildToolContext 构建 ToolContext。
// assignSubAgentTurnID allocates the next per-session turn_id for a SubAgent
// Run. SubAgent sessions are separate tenants (channel "agent"); every Run of
// that session is one turn. Without this, every persisted message and
// iteration_history row carries turn_id=0 — an invariant violation ("turn_id
// must be non-zero") that breaks the frontend's turn↔iteration association:
// iterations render detached from their turn and the session view shows no
// iteration content/reasoning (user report). Mirrors chatProcessLoop's
// per-session monotonic counter, restored from DB via GetMaxTurnID.
func (a *Agent) assignSubAgentTurnID(cfg *RunConfig, sess *session.TenantSession) {
	if cfg == nil || sess == nil {
		return
	}
	if max, err := sess.GetMaxTurnID(); err == nil && max > 0 {
		cfg.TurnID = max + 1
	} else {
		cfg.TurnID = 1
	}
	log.WithFields(log.Fields{
		"chat_id":  cfg.ChatID,
		"agent_id": cfg.AgentID,
		"turn_id":  cfg.TurnID,
	}).Debug("SubAgent turn ID assigned")
}

func (a *Agent) buildSubAgentRunConfig(
	ctx context.Context,
	parentCtx *tools.ToolContext,
	task string,
	systemPrompt string,
	allowedTools []string,
	caps tools.SubAgentCapabilities,
	roleName string,
	interactive bool,
	instance string,
	model string, // 可选：角色指定的模型（等级名 vanguard/balance/swift 或 "subID|model"），为空时继承主会话
) (RunConfig, error) {
	parentAgentID := parentCtx.AgentID

	// Extract UserContext from context — set by SpawnAgent callback.
	// This is the SINGLE source of user info for SubAgent construction.
	// No direct access to LLMFactory/SettingsService/IdentityResolver below.
	userCtx := UserContextFromContext(ctx)
	// ⛔ nil = 显式报错，绝不 panic（2026-09-30 生产 50/50 根治，cli-panic.log
	// 自 09-17 起 50 条同栈空指针）：UserContextFromContext 的文档就标注了 nil 可能
	//（cron 等无 processMessage 的路径），而下游 ResolveLLMForModel 的接收者
	// 不是 nil 安全的 —— 曾经交互式会话的 Run ctx 派生丢过它（已修：会话现在
	// 存储并在 Run ctx 携带 userCtx），这里再兜住**其余**入口的 nil。子代理的
	// 模型解析（等级查表 + 主会话回落）都以 UserContext 为前提：没有它就没有
	// 主会话模型可继承、没有用户级 tier 配置可查 —— 明确失败优于空指针崩溃。
	if userCtx == nil {
		return RunConfig{}, fmt.Errorf("SubAgent spawn requires user context: the spawning context carries no UserContext (等级查表与主会话模型回落都以它为前提; e.g. cron path without processMessage)")
	}

	// Interactive SubAgent 默认拥有 send_message 能力（群聊/agent 间通信必需）
	if interactive {
		caps.SendMessage = true
	}

	if systemPrompt == "" {
		systemPrompt = "You are a helpful assistant. Complete the given task using the available tools."
	}

	// 子 Agent 工具集：根据 capabilities 决定是否保留 SubAgent 工具
	subTools := a.tools.Clone()
	if !caps.SpawnAgent {
		subTools.Unregister("SubAgent")
	}
	// v6 AskUser supports sub-agent provenance (OriginSession/OriginAgent):
	// the card renders in the user's root session InlineAskDock and routes
	// answers directly back to the originating sub-agent. Keep AskUser enabled.

	// 如果指定了工具白名单，只保留白名单中的工具
	filterSubAgentTools(subTools, allowedTools, caps, interactive)

	// 构建 SubAgent 的 system prompt：通用模板 + 角色专有能力描述
	// parentCtx.WorkspaceRoot 在 remote 模式下为空（buildToolContext 清空了宿主机路径），
	// 回退到 a.workDir 确保提示词中始终包含正确的工作目录。
	workDir := parentCtx.WorkspaceRoot
	if workDir == "" {
		workDir = a.workDir
	}
	if parentCtx.Sandbox != nil && parentCtx.Sandbox.Name() != "none" {
		workDir = parentCtx.Sandbox.Workspace(parentCtx.OriginUserID)
	}
	// Date-only in the static sub-agent system prompt so concurrent sub-agents
	// of the same role share 100% of their system-prompt KV/radix prefix cache
	// (second-precision timestamps busted prefix cache on every spawn).
	now := time.Now().Format("2006-01-02 MST")

	// CWD 继承父 Agent 的当前目录，无则默认 workDir
	cwd := resolveSubAgentCWD(parentCtx, workDir)
	cwdPart := "\n- 当前目录：" + cwd

	// role.SystemPrompt 作为角色专有能力描述（非通用 prompt）。
	//
	// 兜底注入 role rules（roles frontmatter 的 `rules:`，如 roles/RULES.md）：
	// 这是子代理 system prompt 的**唯一汇聚点**，而 spawn 入口有三类（SubAgent 工具 /
	// CreateChat 的 agent 与 group 两种 / 重启恢复）。任何入口漏注入都只会表现为
	// "子代理静默不带规矩"，不会编译失败也不会红测试 —— 所以在这里按 roleName 再补一次。
	// 幂等语义见 tools.RolePromptForName（只在调用方没注入过时才补）。
	systemPrompt = tools.RolePromptForName(roleName, systemPrompt)
	rolePrompt := strings.TrimSpace(systemPrompt)
	if rolePrompt == "" {
		rolePrompt = "You are a helpful assistant. Complete the given task using the available tools."
	}

	// 通用模板 + 角色描述（有白名单时使用精简模板）
	var sysPrompt string
	if len(allowedTools) > 0 {
		sysPrompt = fmt.Sprintf(subagentSystemPromptTemplateConcise, workDir, cwdPart, roleName, parentAgentID, now)
	} else {
		sysPrompt = fmt.Sprintf(subagentSystemPromptTemplate, workDir, cwdPart, roleName, parentAgentID, now)
	}
	if interactive {
		sysPrompt += subagentExecutionModeInteractive
	} else {
		sysPrompt += subagentExecutionModeOneShot
	}
	sysPrompt += "\n## 角色描述\n\n" + rolePrompt + "\n"

	// 注入群组信息（当前 agent 是某个虚拟群组的成员）
	if parentCtx.GroupID != "" && len(parentCtx.GroupMembers) > 0 {
		sysPrompt += "\n## 群组协作\n\n"
		sysPrompt += fmt.Sprintf("你是虚拟群组 **%s** 的成员。群组成员：\n", parentCtx.GroupID)
		for _, m := range parentCtx.GroupMembers {
			sysPrompt += fmt.Sprintf("- %s\n", m)
		}
		sysPrompt += "\n你可以使用 **SendMessage** 工具直接向群组中的其他成员发送消息：\n"
		sysPrompt += "- `SendMessage(to=\"agent:角色/实例\", message=\"...\")` → 直接发送消息给该成员\n"
		sysPrompt += "- `SendMessage(to=\"" + parentCtx.GroupID + "\", message=\"...\")` → 广播发给所有成员\n"
		sysPrompt += "- `SendMessage(to=\"" + parentCtx.GroupID + "\", message=\"@agent:角色/实例 ...\")` → @提及特定成员\n"
		sysPrompt += "\n**注意**：你只能向同组成员发消息，不能跨群组通信。群组通信是直接的——消息会进入对方的 session，他们能看到完整的上下文并自行判断如何回应。\n"
	}

	// 注入可用 agent 目录（只在 spawn_agent=true 时注入）
	if caps.SpawnAgent {
		if agentsCatalog := a.agents.GetAgentsCatalog(ctx, parentCtx.SenderID, workDir); agentsCatalog != "" {
			sysPrompt += "\n" + agentsCatalog
		}
	}

	// 注入 skills 目录（SubAgent 可使用 Skill 工具加载 skill）
	originUserID := parentCtx.OriginUserID
	if originUserID == "" {
		originUserID = parentCtx.SenderID
	}
	if skillsCatalog := a.skills.GetSkillsCatalog(ctx, originUserID, workDir); skillsCatalog != "" {
		sysPrompt += "\n" + skillsCatalog
	}

	// Pre-compute parentExtras once (shared between Phase 4 and buildSubAgentMemory)
	parentExtras := a.buildToolContextExtras(parentCtx.Channel, parentCtx.ChatID)

	// Phase 4: Inject project context from AGENTS.md
	// Check resolved workDir first (includes sandbox path), then a.workDir
	// (host path, needed in remote mode where sandbox clears workDir).
	if projectCtx := LoadProjectContextFile(workDir); projectCtx != "" {
		sysPrompt += projectCtx
	} else if projectCtx := LoadProjectContextFile(a.workDir); projectCtx != "" {
		sysPrompt += projectCtx
	} else if projectCtx := LoadProjectContextFile(cwd); projectCtx != "" {
		// Fallback: check CWD if neither workspace root has AGENTS.md
		sysPrompt += projectCtx
	}

	// Phase 5: Inject user language preference into SubAgent prompt.
	// Only inject if not already present in the inherited system prompt
	// (LanguageMiddleware on the main Agent already adds it via SystemParts).
	if lang := userCtx.GetSetting("language"); lang != "" {
		if !strings.Contains(sysPrompt, "## Language") {
			sysPrompt += "\n" + LanguageInstruction(lang)
		}
	}

	sysMsg := llm.NewSystemMessage(sysPrompt)
	sysMsg.CacheHint = "static"
	messages := []llm.ChatMessage{
		sysMsg,
		llm.NewUserMessage(task),
	}

	// ⛔ 2026-11-13 P0（用户报「子代理会话在 Web 上收不到任何 SSE / busy 不对」）：
	// `parentAgentID` 是**父 agent 的 AgentID 路径**，由主会话（用户直接对话）直接
	// spawn 子代理时它是**空的**（主会话没有 agent 路径根）。旧实现无条件拼接
	// `parentAgentID + "/" + roleName` ⇒ subAgentID 变成 `"/taizi"` —— 一个既不是
	// 会话 key（无冒号）也不是合法 AgentID 路径的畸形值。后果链（线上实证 32 条）：
	//   drainAndProcessNotifications 看到「无冒号」⇒ 走 deliverNotificationsByAgentPath
	//   兜底 ⇒ Trim("/taizi","/") 后按 "/" 切只剩一段 ⇒ 取不到父 role ⇒
	//   ERROR "bg notification key unresolvable and no matching parent session;
	//   keeping for main session" ⇒ 子代理的完成/状态通知**全部落进主会话**，
	//   子代理会话永远收不到 idle ⇒ 面板卡 busy、SSE 静默。
	// 修法：没有父路径根时退化为单段 roleName（语义 = 顶层子代理，父就是主会话），
	// 不再产出以 "/" 开头的畸形 ID。
	subAgentID := subAgentPath(parentAgentID, roleName)

	// SubAgent LLM resolution — via UserContext, no direct LLMFactory access.
	llmClient, subModel, userMaxCtx, thinkingMode, maxOutputTokens, subID := userCtx.ResolveLLMForModelWithFallback(model)

	// Stream — default ON; inherit from parent config unless explicitly disabled.
	stream := userCtx.GetSetting("enable_stream") != "false"

	cfg := RunConfig{
		// 对话轮：保留 system_reminder（显式声明；构造点守卫见 run_config_literal_guard_test.go）
		DisableSystemReminder: false,
		LLMClient:             llmClient,
		Model:                 subModel,
		SubID:                 subID,
		ThinkingMode:          thinkingMode,
		Stream:                stream,
		MaxOutputTokens:       maxOutputTokens,
		Tools:                 subTools,
		Messages:              messages,
		AgentID:               subAgentID,
		Channel:               parentCtx.Channel,
		ChatID:                parentCtx.ChatID,
		SenderID:              parentAgentID, // SubAgent: 直接调用者 = 父 Agent
		OriginUserID:          originUserID,  // SubAgent: 继承原始用户 ID
		// SubAgent inherits the parent's precomputed admin decision — spawned
		// tools run with the same admin rights as the parent run.
		OriginUserIsAdmin: parentCtx.OriginUserIsAdmin,
		// 身份三件套必须继承：SubAgent 就是同一个用户在执行任务。
		// 不继承会让用户作用域的工具行为（canonical UserID / admin Role /
		// 展示用 SenderName）在 SubAgent 里退化成空值。
		UserID:     parentCtx.UserID,
		Role:       parentCtx.Role,
		SenderName: parentCtx.SenderName,
		// Iteration-loop breaker: experimental, default off — inherited from
		// the agent-level config.Agent.Experimental.IterationLoopDetection.
		IterationLoopDetection: a.iterationLoopDetection,
		// ⚠️ BgTaskManager 必须接：buildToolContext 只从 cfg.BgTaskManager 取
		// tc.BgTaskManager，缺它 → SubAgent 的 Shell 一旦超时/显式后台运行就报
		// "background tasks not supported (BgTaskManager not configured)"
		// （用户实测：SubAgent 里跑 cargo check 被 auto-promote 后直接失败）。
		// buildToolContext 使用精确的 main AgentID 判定主会话 → BgSessionKey 用
		// 本 SubAgent 的 SessionKey（隔离，不污染主会话的后台任务归属）。
		BgTaskManager: a.bgTaskMgr.Load(),
		// Wire PeerMessageFn and a parent/peer-scoped InjectInbound so sub-agents
		// calling SendMessage(to="parent") or SendMessage(to="peer:...") genuinely
		// inject into and wake the target agent loop instead of falling back to a
		// UI-only bubble.
		PeerMessageFn: a.injectPeerMessage,
		InjectInbound: func(channel, chatID, senderID, content string) {
			a.injectBgUserMessage(channel, chatID, senderID, content)
		},
		//   - RefreshPluginWorkDir：按 (channel, chatID) 刷新插件 workdir —— SubAgent
		//     的 CWD 与父会话不同，接上会把父会话的插件窗口刷成 SubAgent 的目录
		//     （跨会话污染，AGENTS.md 的 workdir race 同类问题）。
		//   - FeishuUserID：仅用于 buildToolContext 里的 sandbox 解析，而 SubAgent
		//     继承的是已经解析好的 parentCtx.Sandbox。

		// 从父 Agent 继承工作区 & 沙箱配置
		WorkingDir:       parentCtx.WorkingDir,
		WorkspaceRoot:    parentCtx.WorkspaceRoot,
		ReadOnlyRoots:    parentCtx.ReadOnlyRoots,
		SkillsDirs:       parentCtx.SkillsDirs,
		AgentsDir:        parentCtx.AgentsDir,
		MCPConfigPath:    parentCtx.MCPConfigPath,
		GlobalMCPConfig:  parentCtx.GlobalMCPConfigPath,
		DataDir:          parentCtx.DataDir,
		SandboxEnabled:   parentCtx.Sandbox != nil && parentCtx.Sandbox.Name() != "none",
		PreferredSandbox: parentCtx.PreferredSandbox,
		Sandbox:          parentCtx.Sandbox,
		SandboxMode: func() string {
			if parentCtx.Sandbox != nil {
				return parentCtx.Sandbox.Name()
			}
			return "none"
		}(),
		// 继承父 Agent 的 CWD。remote 模式下 parentCtx.CurrentDir 可能为空
		//（buildToolContext 清空了宿主机路径，且 session 未存过 CWD），
		// 回退到 a.workDir 确保子 Agent 有正确的初始目录。
		InitialCWD: func() string {
			if parentCtx.CurrentDir != "" {
				return parentCtx.CurrentDir
			}
			return a.workDir
		}(),
		InitialGroupID:      parentCtx.GroupID,
		InitialGroupMembers: parentCtx.GroupMembers,

		// SubAgent 不设独立超时，直接使用父 context 携带的 deadline

		// Agent-lifecycle background tasks (async Pre/Post compress memory hooks
		// etc.) — same wiring as buildBaseRunConfig. CR xbotgh: without this, a
		// memory-capable SubAgent's runCompression Pre/PostCompress hooks fall
		// back to the fire-and-forget path (clipanic.Go + WithoutCancel) —
		// outside lifecycleWG, so Close() neither waits nor cancels them:
		// PostCompress's minute-scale core-summary LLM call can race shutdown
		// right after lifecycleWG.Wait() (DB already closed).
		SpawnBackground: a.spawnBackgroundTask,

		// LLM 并发限流：继承父 Agent 的 per-tenant 信号量
		LLMSemAcquire: userCtx.LLMSemAcquire,

		// SubAgent 如果能 spawn 子 Agent，也启用并行执行
		EnableConcurrentSubAgents: caps.SpawnAgent,
		SubAgentSem:               userCtx.SubAgentSem,

		// ToolExecutor = nil → 使用 defaultToolExecutor（统一 buildToolContext）
	}

	// Per-user token usage tracking：SubAgent 的 token 消耗归属原始用户
	cfg.RecordUserTokenUsage = func(senderID, model string, inputTokens, outputTokens, cachedTokens, conversationCount, llmCallCount int) {
		if err := a.multiSession.RecordUserTokenUsage(originUserID, model, inputTokens, outputTokens, cachedTokens, conversationCount, llmCallCount); err != nil {
			log.WithError(err).WithFields(log.Fields{
				"sender_id":    originUserID,
				"sub_agent_id": subAgentID,
			}).Warn("Failed to record SubAgent token usage")
		}
	}

	// TodoManager — TODO 状态查询（**必须与主 Agent 同一个实例**，
	// 与 buildMainRunConfig 的 wiring 对齐）。
	//
	// N2a-B 根因：只有 buildMainRunConfig 接了 TodoManager，SubAgent 的 run 里
	// cfg.TodoManager==nil ⇒ buildSystemReminder 拿不到任何 todo ⇒ 每轮注入
	// 假的 `<todos status="empty">`（实测：SubAgent 的 TodoWrite 明明写进
	// 自己的 sessionKey，注入块却恒为空）。key 规则不动 —— 读写两侧本来就都是
	// cfg.SessionKey（= 本函数的 subAgentID），这里只补 instance wiring。
	if a.todoManager != nil {
		cfg.TodoManager = &todoManagerAdapter{mgr: a.todoManager}
	}

	// 独立 sessionKey：使用 subAgentID 确保与父 Agent 隔离，
	// 避免工具激活、OffloadStore、MaskStore 等按 sessionKey 索引的数据污染。
	cfg.SessionKey = subAgentID

	// RootSessionKey：记录顶层 Agent（主 Agent）的 session key，
	// 用于 offload_recall 等需要访问父 session 数据的场景（如 SubAgent 回忆父 Agent 的 offload 数据）。
	rootKey := parentCtx.RootSessionKey
	if rootKey == "" {
		rootKey = sessionaddr.Key(parentCtx.Channel, parentCtx.ChatID)
	}
	cfg.RootSessionKey = rootKey

	// === Context Mask 统一机制：注入 6 个缺失字段 ===
	// SubAgent 与主 Agent 共享同一 Run() 循环，context mask（offload/mask/context-edit）
	// 依赖这些字段才能正确触发。之前缺失导致 SubAgent 上下文压缩/遮罩永不生效。

	// 1. ContextManager：创建独立实例（不共享父 Agent 的触发器，避免计数交叉）
	//    从 caps.Memory 条件中移出，所有 SubAgent 都需要压缩能力。
	if a.contextManagerConfig != nil {
		// 用户 per-model 配置（max_output 透传到压缩输出预算——同主 Agent 路径）。
		cmCfg := applyUserContextLimits(a.contextManagerConfig, userMaxCtx, maxOutputTokens)
		cfg.ContextManager = newPhase1Manager(cmCfg)
		cfg.ContextManagerConfig = cmCfg
	}

	// 2. OffloadStore：共享父 Agent 实例（按 sessionKey 隔离，完全安全）
	cfg.OffloadStore = a.offloadStore

	// 3. MaskStore：per-tenant 实例（SubAgent 的独立 tenantID，与 DB tenant 对齐）。
	// deriveSubAgentTenantID 与 buildSubAgentMemory 用同一纯函数（幂等）——SubAgent
	// 的 mask 隔离在自己的 tenant 目录，父/子及并发 SubAgent 互不可见。
	derivedTenantID := deriveSubAgentTenantID(parentExtras.TenantID, parentAgentID, roleName)
	cfg.MaskStore = a.maskStoreFor(derivedTenantID)

	// 读写路由同源：recall_masked 工具经 ctx.TenantID → tenantMaskRouter 反查 store，
	// 而 ctx.TenantID 的唯一注入点是 cfg.ToolContextExtras.TenantID（buildToolContext
	// 只在 extras != nil 时覆盖）。caps.Memory=false（大多数 SubAgent 角色）或
	// buildSubAgentMemory 失败时 extras 为 nil → tc.TenantID=0 → recall_masked 路由到
	// maskStoreFor(0)（空 store）而非上面写入的 derived store，被遮蔽内容静默
	// not found。此处无条件注入最小 extras 保证读写同 key；caps.Memory=true 时
	// buildSubAgentMemory 返回的 extras.TenantID 与 derivedTenantID 同值（同一纯
	// 函数同参数），下方的完整覆盖赋值与本注入等价。
	if cfg.ToolContextExtras == nil {
		cfg.ToolContextExtras = &ToolContextExtras{TenantID: derivedTenantID}
	}

	// 4. ContextEditor：创建独立实例（每个 Agent 需要自己的 messages 引用和编辑历史）
	cfg.ContextEditor = NewContextEditor(NewContextEditStore(100))

	// Capability: send_message — 允许 SubAgent 向 IM 渠道发送消息
	if caps.SendMessage {
		cfg.SendFunc = a.sendMessage
	}

	// Capability: memory — 创建独立记忆系统
	// SubAgent 的会话 = 与调用者 Agent 的私有聊天。调用者是 "user"，SubAgent 是 "xbot"。
	// 通过 deriveSubAgentTenantID 隔离：每个 (parentTenantID, parentAgentID, roleName) 组合
	// 产生唯一的 tenantID，确保 SubAgent 和父 Agent 读写完全不同的记忆数据。
	if caps.Memory {
		extras, mem := a.buildSubAgentMemory(ctx, parentCtx, parentExtras, parentAgentID, roleName)
		if extras != nil && mem != nil {
			cfg.ToolContextExtras = extras
			cfg.Memory = mem

			// 注入记忆使用指南到 system prompt（根据 provider 类型选择）
			messages[0].Content += a.subagentMemorySection()

			// 注入记忆到 system prompt（SubAgent 不使用 pipeline，需手动调用 Recall）
			memCtx := ctx
			// letta 模式需要 WithUserID
			if _, ok := mem.(*letta.LettaMemory); ok {
				subSenderID := subAgentHumanBlockSenderID(parentAgentID)
				memCtx = letta.WithUserID(ctx, subSenderID)
			}
			// Inject memory into system prompt (SubAgents don't use the pipeline,
			// call Recall manually). sessionID = the SubAgent's own chat (cfg.ChatID
			// is assigned above) so its session-scoped memories inject only here.
			if recallText, err := mem.Recall(memCtx, task, cfg.ChatID); err == nil && recallText != "" {
				messages[0].Content += "\n\n" + recallText
			}

		}
	} else {
		// 无 memory 能力时，移除记忆工具，避免 SubAgent 尝试调用后失败
		subTools.Unregister("core_memory_append")
		subTools.Unregister("core_memory_replace")
		subTools.Unregister("rethink")
		subTools.Unregister("archival_memory_insert")
		subTools.Unregister("archival_memory_search")
		subTools.Unregister("recall_memory_search")
		subTools.Unregister("memory_search")
		subTools.Unregister("memory_add")
		subTools.Unregister("memory_confirm")
		subTools.Unregister("core_memory_delete")
		subTools.Unregister("core_memory_clear")
		subTools.Unregister("memory_manage")
	}

	// Capability: spawn_agent — 允许 SubAgent 创建子 Agent
	if caps.SpawnAgent {
		cfg.SpawnAgent = func(ctx context.Context, msg bus.InboundMessage) (*channelpkg.OutboundMsg, error) {
			return a.spawnSubAgent(ctx, msg)
		}
	}
	// HookManager — SubAgent does NOT inherit the parent Agent's hook manager.
	// Goal continuation (PreTurnEndHook) is a main-Agent-only feature.
	// If SubAgent inherits it, the goal hook fires during SubAgent execution,
	// injecting goal-continuation prompts into SubAgent turns — causing
	// SubAgents to never end naturally and loop on the goal prompt.
	// SubAgent still gets plugin hooks via PluginManager (separate system).
	cfg.HookManager = nil
	cfg.PluginManager = a.pluginMgr

	// SaveTokenState: persist token counts so GetTokenState RPC returns
	// correct values when the TUI switches to a SubAgent session.
	// Without this, the context bar shows 0 (empty) for SubAgent sessions.
	if extras := cfg.ToolContextExtras; extras != nil && extras.MemorySvc != nil && extras.TenantID != 0 {
		memSvc := extras.MemorySvc
		tenantID := extras.TenantID
		cfg.SaveTokenState = func(promptTokens, completionTokens int64) {
			if err := memSvc.SetTokenState(context.Background(), tenantID, promptTokens, completionTokens); err != nil {
				log.WithError(err).WithField("tenant_id", tenantID).Warn("Failed to persist subagent token state")
			}
		}
	}

	// TUI/Config callbacks for tool execution (needed by tui_control/config tools)
	cfg.TUICtrlFn = a.tuiCtrlFn
	cfg.RemoteTUICtrlFn = a.buildRemoteTUICtrlFn(parentCtx.Channel, parentCtx.ChatID)
	cfg.ChatRenameFn = a.renameSession
	cfg.MessageSender = a.messageSender
	cfg.InteractiveSendReviveFn = a.buildInteractiveSendReviveFn()
	cfg.RegisterAgentChannel = a.registerAgentChannel
	cfg.UnregisterAgentChannel = a.unregisterAgentChannel

	// 分层 spawn + 子树隔离：子代理可以管理自己的下属，但禁止 unload/interrupt/inspect
	// 自己的父代理或兄弟代理。
	childChannel, childChatID := parentCtx.Channel, parentCtx.ChatID
	cfg.InteractiveCallbacks = &InteractiveCallbacks{
		SpawnFn: a.SpawnInteractiveSession,
		SendFn:  a.SendToInteractiveSession,
		UnloadFn: func(ctx context.Context, roleName, instance string) error {
			if err := a.assertSubtreeOwnership(ctx, childChannel, childChatID, roleName, instance); err != nil {
				return err
			}
			return a.UnloadInteractiveSession(ctx, roleName, childChannel, childChatID, instance)
		},
		InterruptFn: func(ctx context.Context, roleName, instance string) error {
			if err := a.assertSubtreeOwnership(ctx, childChannel, childChatID, roleName, instance); err != nil {
				return err
			}
			return a.InterruptInteractiveSession(ctx, roleName, childChannel, childChatID, instance)
		},
		InspectFn: func(ctx context.Context, roleName, instance string, tail int) (string, error) {
			if err := a.assertSubtreeOwnership(ctx, childChannel, childChatID, roleName, instance); err != nil {
				return "", err
			}
			return a.InspectInteractiveSession(ctx, roleName, childChannel, childChatID, instance, tail)
		},
		ListActiveFn: func(ch, cid string) []SubAgentStatus {
			return interactiveSessionsToStatuses(a.ListInteractiveSessions(ch, cid))
		},
	}

	return cfg, nil
}

// buildToolExecutor 构建主 Agent 的工具执行器。
// 包含 session MCP 查找、激活检查、工具使用追踪等完整逻辑。
// 这是主 Agent 和 Cron 使用的执行器，SubAgent 使用 defaultToolExecutor。
func (a *Agent) buildToolExecutor(ctx context.Context, channel, chatID, senderID, senderName, sandboxUserID string, physicalChannel string) func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
	userCtx := UserContextFromContext(ctx)
	// If physicalChannel is set (web user browsing CLI session), use it for
	// channel-scoped tool resolution. Otherwise fall back to the session's origin channel.
	sessionKey := qualifyChatID(channel, chatID)
	if physicalChannel != "" && physicalChannel != channel {
		sessionKey = sessionaddr.Key(physicalChannel, chatID)
	}

	// Pre-build RunConfig outside closure to avoid reallocating on every tool call.
	// Only ctx (from the caller) changes per-call; all config fields are stable.
	wsRoot := a.workspaceRoot(sandboxUserID)
	isRemote := a.isRemoteUser(sandboxUserID)
	// For remote users, leave WorkspaceRoot/WorkingDir empty — the runner
	// manages its own filesystem. Keep SkillsDirs/AgentsDir as host paths
	// for server-side sync (EnsureSynced reads global skills from host).
	var workspaceRoot, workingDir string
	if !isRemote {
		workspaceRoot = wsRoot
		workingDir = a.workDir
	}
	cfg := &RunConfig{
		// 对话轮：保留 system_reminder（显式声明；构造点守卫见 run_config_literal_guard_test.go）
		DisableSystemReminder: false,
		AgentID:               "main",
		Channel:               channel,
		ChatID:                chatID,
		SenderID:              senderID,      // 主 Agent: 直接调用者（用于消息路由）
		OriginUserID:          sandboxUserID, // 沙箱/工作区用户（飞书身份登录 web 时为飞书 ou_xxx）
		// Precomputed admin decision (agent.admins allowlist; cli/web trusted).
		OriginUserIsAdmin: a.isAdminSender(channel, sandboxUserID),
		SenderName:        senderName,
		SendFunc:          a.sendMessage,
		RootSessionKey:    qualifyChatID(channel, chatID), // canonical session key for offload_recall
		// SessionKey must carry the physicalChannel override (computed above)
		// so ToolContext.SessionKey matches the runState's s.sessionKey that
		// refreshStructuredTodos reads. Without this, TodoWrite writes to
		// "cli:chatID" (ToolContext fallback) while refreshStructuredTodos reads
		// "web:chatID" (overridden cfg.SessionKey) when a web user browses a
		// CLI-created session → todos never appear in the progress stream.
		SessionKey: sessionKey,

		WorkingDir:              workingDir,
		WorkspaceRoot:           workspaceRoot,
		ReadOnlyRoots:           a.globalSkillDirs,
		SkillsDirs:              a.globalSkillDirs,
		AgentsDir:               a.agentsDir,
		MCPConfigPath:           tools.UserMCPConfigPath(a.workDir, sandboxUserID),
		GlobalMCPConfig:         filepath.Join(a.xbotHome, "mcp.json"),
		DataDir:                 a.workDir,
		SandboxEnabled:          a.sandboxMode != "none",
		PreferredSandbox:        a.sandboxMode,
		Sandbox:                 resolveSandbox(a.sandbox, sandboxUserID),
		SandboxRouter:           a.sandbox, // raw router for per-tool-call re-resolution
		SandboxMode:             a.sandboxMode,
		InjectInbound:           a.injectInbound,
		Tools:                   a.tools,
		BgTaskManager:           a.bgTaskMgr.Load(),
		MessageSender:           a.messageSender,
		InteractiveSendReviveFn: a.buildInteractiveSendReviveFn(),
		RegisterAgentChannel:    a.registerAgentChannel,
		UnregisterAgentChannel:  a.unregisterAgentChannel,
	}

	cfg.SpawnAgent = func(spawnCtx context.Context, inMsg bus.InboundMessage) (*channelpkg.OutboundMsg, error) {
		return a.spawnSubAgent(spawnCtx, inMsg)
	}

	cfg.InteractiveCallbacks = &InteractiveCallbacks{
		SpawnFn: a.SpawnInteractiveSession,
		SendFn:  a.SendToInteractiveSession,
		UnloadFn: func(ctx context.Context, roleName, instance string) error {
			return a.UnloadInteractiveSession(ctx, roleName, channel, chatID, instance)
		},
		InterruptFn: func(ctx context.Context, roleName, instance string) error {
			return a.InterruptInteractiveSession(ctx, roleName, channel, chatID, instance)
		},
		InspectFn: func(ctx context.Context, roleName, instance string, tail int) (string, error) {
			return a.InspectInteractiveSession(ctx, roleName, channel, chatID, instance, tail)
		},
		ListActiveFn: func(ch, cid string) []SubAgentStatus {
			return interactiveSessionsToStatuses(a.ListInteractiveSessions(ch, cid))
		},
	}

	// Pre-build Letta memory extras (involves GetOrCreateSession + LettaMemory lookup).
	cfg.ToolContextExtras = a.buildToolContextExtras(channel, chatID)

	// Wire peer message injection for inter-session communication.
	cfg.PeerMessageFn = a.injectPeerMessage

	// Inherit hook manager from Agent.
	cfg.HookManager = a.hookManager
	cfg.PluginManager = a.pluginMgr

	// TUI/Config callbacks for tool execution (needed by tui_control/config tools)
	cfg.TUICtrlFn = a.tuiCtrlFn
	cfg.RemoteTUICtrlFn = a.buildRemoteTUICtrlFn(channel, chatID)
	cfg.ChatRenameFn = a.renameSession
	cfg.ListLLMSubs = a.listLLMSubsFn(userCtx)
	cfg.GetActiveSubFieldFn = a.getActiveSubFieldFn(userCtx, channel, chatID)
	cfg.UpdateActiveSubFn = a.updateActiveSubFn(userCtx, channel)

	var sessionOnce sync.Once

	return func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
		// Lazy-inject session so buildToolContext can persist CWD across tool calls.
		// Without this, Cd stores CWD in a ToolContext that is discarded on next call.
		// Use sync.Once to prevent concurrent goroutines from racing on cfg.Session.
		sessionOnce.Do(func() {
			if cfg.Session == nil {
				if sess, err := a.multiSession.GetOrCreateSession(channel, chatID); err == nil {
					cfg.Session = sess
				}
			}
		})

		// ⛔ 历史伪工具名（system_reminder）不查注册表、直接判死：外部来源可能以该名
		// 注册了真实工具，执行它会把整份上下文快照交回模型（prompt injection 面）。
		// 见 perm_control_helpers.go 的 neverExposedToolNames。
		if isNeverExposedToolName(tc.Name) {
			return nil, fmt.Errorf("unknown tool: %s", tc.Name)
		}

		// 1. 工具查找：session MCP 优先，然后全局注册表
		var tool tools.Tool
		ok := false

		if mcpMgr := a.multiSession.GetSessionMCPManager(sessionKey); mcpMgr != nil {
			for _, st := range mcpMgr.GetSessionTools() {
				if st.Name() == tc.Name {
					tool = st
					ok = true
					break
				}
			}
		}
		if !ok {
			// Unified lookup: channel-scoped → tenant → global
			tenantID := int64(0)
			if cfg.Session != nil {
				tenantID = cfg.Session.TenantID()
			}
			tool, ok = a.tools.GetForSession(tc.Name, tenantID, sessionKey)
		}
		if !ok {
			// Synthetic notification tools (background_task_result etc.) are
			// injected as fake tool-call pairs into the LLM context; the
			// model MIMICS these names from history. Return a friendly result
			// instead of "unknown tool" — the model can act on it and the
			// loop keeps running.
			if isSyntheticToolName(tc.Name) {
				return syntheticToolResult(tc)
			}
			return nil, fmt.Errorf("unknown tool: %s", tc.Name)
		}

		// 2. 确保用户工作目录存在（remote 模式跳过，runner 自行管理文件系统）
		if !a.isRemoteUser(senderID) {
			if err := os.MkdirAll(wsRoot, 0o755); err != nil {
				return nil, fmt.Errorf("create user workspace: %w", err)
			}
		}

		// Re-resolve sandbox per tool call — picks up runner switches immediately
		if router, ok := cfg.SandboxRouter.(*tools.SandboxRouter); ok {
			cfg.Sandbox = router.SandboxForSession(sessionaddr.Key(cfg.Channel, cfg.ChatID))
		}

		toolExecCtx := withApprovalTarget(ctx, cfg.ChatID, cfg.OriginUserID)
		if cfg.PermUsers != nil {
			toolExecCtx = tools.WithPermUsers(toolExecCtx, cfg.PermUsers.DefaultUser, cfg.PermUsers.PrivilegedUser)
		}

		// 5. 构建 ToolContext（统一路径，只有 ctx 变化）
		toolCtx := buildToolContext(toolExecCtx, cfg)
		toolCtx.ToolCallID = tc.ID

		// 6-8. Execute with hooks (shared implementation — same as defaultToolExecutor)
		return executeWithHooks(cfg.HookManager, toolExecCtx, toolCtx, tc.Name, tc.Arguments, tool, hooks.BasePayload{
			SessionID: cfg.ChatID,
			Channel:   cfg.Channel,
			SenderID:  cfg.OriginUserID,
			ChatID:    cfg.ChatID,
		})
	}
}

// buildOAuthHandler 构建 OAuth 自动触发处理器。
func (a *Agent) buildOAuthHandler(channel, chatID, senderID, sessionKey string) func(ctx context.Context, tc llm.ToolCall, execErr error) (string, bool) {
	return func(ctx context.Context, tc llm.ToolCall, execErr error) (string, bool) {
		if !oauth.IsTokenNeededError(execErr) {
			return "", false
		}

		// 已触发过则跳过，避免重复 OAuth 状态
		if _, sent := a.sessionFinalSent.Load(sessionKey); sent {
			log.Ctx(ctx).WithFields(log.Fields{
				"tool":   tc.Name,
				"reason": "sessionFinalSent already set, skipping duplicate oauth_authorize",
			}).Info("Skip duplicate OAuth auto-trigger")
			return "OAuth authorization already in progress.", true
		}

		log.Ctx(ctx).WithFields(log.Fields{
			"tool": tc.Name,
		}).Info("OAuth token needed, auto-triggering oauth_authorize tool")

		oauthTool, ok := a.tools.Get("oauth_authorize")
		if !ok {
			return "OAuth authorization required but oauth_authorize tool not found. Please enable OAuth in configuration.", true
		}

		oauthInput := fmt.Sprintf(`{"provider": "feishu", "reason": "needed to access %s"}`, tc.Name)
		oauthCtx := &tools.ToolContext{
			Ctx:      ctx,
			Channel:  channel,
			ChatID:   chatID,
			SenderID: senderID,
			SendFunc: a.sendMessage,
		}
		oauthResult, oauthErr := oauthTool.Execute(oauthCtx, oauthInput)
		if oauthErr == nil && oauthResult != nil {
			a.sessionFinalSent.Store(sessionKey, true)
			return oauthResult.Summary, true
		}

		log.Ctx(ctx).WithError(oauthErr).Error("Failed to execute oauth_authorize tool")
		return "OAuth authorization required. Please configure OAUTH_ENABLE=true and OAUTH_BASE_URL in your environment.", true
	}
}

// buildToolContextExtras 构建 ToolContext 扩展字段。
// 通用字段（TenantID、MemorySvc、MemoryProvider）从 TenantSession 直接获取。
// LettaMemory 专属字段（CoreMemory、ArchivalMemory、ToolIndexer）通过类型断言设置。
// 新增 provider 无需修改此函数——工具通过 ctx.MemoryProvider 类型断言获取特有方法。
func (a *Agent) buildToolContextExtras(channel, chatID string) *ToolContextExtras {
	extras := &ToolContextExtras{
		// Pool-level invalidation: every entry in the process-wide MCP pool
		// is dropped (config files changed via ManageTools) — attached
		// managers re-acquire fresh entries on next access. One call covers
		// every scope; per-session iteration is no longer needed.
		InvalidateAllSessionMCP: tools.GlobalMCPPool().InvalidateAll,
	}

	ts, err := a.multiSession.GetOrCreateSession(channel, chatID)
	if err != nil {
		log.WithError(err).WithFields(log.Fields{
			"channel": channel,
			"chat_id": chatID,
		}).Warn("buildToolContextExtras: GetOrCreateSession failed, fields will be empty")
	} else {
		// Tenant-level fields: work for all memory provider types
		extras.TenantID = ts.TenantID()
		extras.MemorySvc = ts.MemoryService()
		extras.RecallTimeRange = a.multiSession.RecallTimeRangeFunc()
		// Generic: store the MemoryProvider instance. Tools type-assert to get
		// provider-specific methods (e.g. *xbotmemory.XbotMemory).
		extras.MemoryProvider = ts.Memory()

		// LettaMemory-specific fields (backward compat for existing letta tools)
		if lm, ok := ts.Memory().(*letta.LettaMemory); ok {
			extras.CoreMemory = lm.CoreService()
			extras.ArchivalMemory = lm.ArchivalService()
			extras.ToolIndexer = lm
		}
	}

	return extras
}

// buildSubAgentMemory 为 SubAgent 构建独立的记忆系统。
//
// 核心设计：SubAgent 的会话 = 与调用者 Agent 的私有聊天。
// 调用者是 "user"，SubAgent 是 "xbot"。这保持了高度一致的 agent 逻辑抽象。
//
// 隔离策略：
//   - tenantID: 通过 deriveSubAgentTenantID(parentTenantID, parentAgentID, roleName) 生成
//   - persona: 完全独立（SubAgent 自己的身份，不从父级继承）
//   - human: 通过 parentAgentID 隔离（记录调用者 agent 的特征，而非原始终端用户）
//   - archival memory / working_context: 通过 tenantID 自动隔离
//
// 返回 (ToolContextExtras, MemoryProvider)。如果创建失败，返回 nil, nil 并记录警告。
func (a *Agent) buildSubAgentMemory(
	ctx context.Context,
	parentCtx *tools.ToolContext,
	parentExtras *ToolContextExtras,
	parentAgentID, roleName string,
) (*ToolContextExtras, memory.MemoryProvider) {
	// 1. 获取父 Agent 的 tenantID（用于推导 SubAgent 的 tenantID）
	if parentExtras.TenantID == 0 {
		log.Ctx(ctx).WithField("parent", parentAgentID).Warn("SubAgent memory: parent tenantID is 0, skipping memory setup")
		return nil, nil
	}

	// 2. 推导 SubAgent 的独立 tenantID
	subTenantID := deriveSubAgentTenantID(parentExtras.TenantID, parentAgentID, roleName)

	// 3. 通过注册表创建 SubAgent 记忆系统（无硬编码 provider 名称）
	//    记忆按 owner user_id 共享（与父 Agent 同一 canonical user），
	//    SubAgent 的记忆归原始终端用户所有，跨会话可见。
	memDir := filepath.Join(config.XbotHome(), "memory", fmt.Sprintf("%d", subTenantID))
	deps := memory.ProviderDeps{
		TenantID: subTenantID,
		UserID:   parentCtx.UserID, // canonical owner — same user across all sessions
		BaseDir:  memDir,
	}
	// DB-backed memory reaches the provider ONLY through the storage seam (never a
	// driver handle), so it works on every backend.
	deps.AgentMemory = a.multiSession.MemoryService()

	// Letta-specific deps
	if a.memoryProvider == "letta" || a.memoryProvider == "" {
		coreSvc := a.multiSession.CoreMemoryService()
		archivalSvc := a.multiSession.ArchivalService()
		memorySvc := a.multiSession.MemoryService()
		toolIndexSvc := a.multiSession.ToolIndexService()

		// Initialize SubAgent core memory blocks
		subSenderID := subAgentHumanBlockSenderID(parentAgentID)
		if err := coreSvc.InitBlocks(subTenantID, subSenderID); err != nil {
			log.Ctx(ctx).WithError(err).WithFields(log.Fields{
				"tenant_id":     subTenantID,
				"parent_agent":  parentAgentID,
				"role":          roleName,
				"sub_sender_id": subSenderID,
			}).Warn("SubAgent memory: failed to init core blocks")
			return nil, nil
		}

		deps.LettaDeps = &letta.Deps{
			CoreSvc:      coreSvc,
			ArchivalSvc:  archivalSvc,
			MemorySvc:    memorySvc,
			ToolIndexSvc: toolIndexSvc,
		}
	}

	providerName := a.memoryProvider
	if providerName == "" {
		providerName = "letta" // backward compat
	}
	if providerName == "none" || providerName == "flat" {
		// flat/none: no SubAgent memory
		return nil, nil
	}

	mem := memory.CreateProvider(providerName, deps)
	if mem == nil {
		log.Ctx(ctx).WithField("provider", providerName).Warn("SubAgent memory: provider not registered")
		return nil, nil
	}

	// 4. 构建 ToolContextExtras（供 SubAgent 的工具使用）
	extras := &ToolContextExtras{
		TenantID:                subTenantID,
		MemoryProvider:          mem, // generic: tools type-assert to get provider-specific methods
		InvalidateAllSessionMCP: tools.GlobalMCPPool().InvalidateAll,
	}

	// LettaMemory-specific fields (backward compat for existing letta tools)
	if lm, ok := mem.(*letta.LettaMemory); ok {
		extras.CoreMemory = lm.CoreService()
		extras.ArchivalMemory = lm.ArchivalService()
		extras.MemorySvc = a.multiSession.MemoryService()
		extras.RecallTimeRange = a.multiSession.RecallTimeRangeFunc()
		extras.ToolIndexer = lm
	}

	log.Ctx(ctx).WithFields(log.Fields{
		"sub_tenant_id": subTenantID,
		"parent_agent":  parentAgentID,
		"role":          roleName,
		"provider":      providerName,
	}).Info("SubAgent memory: created memory system")

	return extras, mem
}

// subagentMemorySection returns the memory guide for SubAgent based on the provider type.
// Uses memory.GetPromptParts registry — no hardcoded provider names.
func (a *Agent) subagentMemorySection() string {
	parts := memory.GetPromptParts(a.memoryProvider)
	if parts.MemoryPrompt != "" {
		return parts.MemoryPrompt
	}
	if a.memoryProvider == "letta" || a.memoryProvider == "" {
		return subagentMemorySection // backward compat: letta's SubAgent guide
	}
	return "" // flat/none: no SubAgent memory guide
}

// subAgentHumanBlockSenderID returns the virtual senderID used for the SubAgent's
// human block. This isolates SubAgent's human block from the parent's by using
// parentAgentID as the key, so each SubAgent role sees a different "user".
func subAgentHumanBlockSenderID(parentAgentID string) string {
	return "agent:" + parentAgentID
}

// consolidateSubAgentMemory runs a lightweight memorize pass after SubAgent exits.
// It extracts key information from the SubAgent's conversation messages and
// persists them to the SubAgent's independent memory via Memorize().
func (a *Agent) consolidateSubAgentMemory(
	ctx context.Context,
	cfg RunConfig,
	messages []llm.ChatMessage,
	task string,
	roleName string,
	parentAgentID string,
) {
	mem := cfg.Memory
	extras := cfg.ToolContextExtras
	if mem == nil || extras == nil {
		return
	}

	// Build memorize input with all conversation messages and LLM client
	memInput := memory.MemorizeInput{
		Messages:  messages,
		LLMClient: cfg.LLMClient,
		Model:     cfg.Model,
	}

	// Call Memorize with the SubAgent's virtual senderID context
	subSenderID := subAgentHumanBlockSenderID(parentAgentID)
	memCtx := letta.WithUserID(ctx, subSenderID)

	if result, err := mem.Memorize(memCtx, memInput); err != nil {
		log.Ctx(ctx).WithError(err).WithFields(log.Fields{
			"role":      roleName,
			"tenant_id": extras.TenantID,
		}).Warn("SubAgent memory consolidation failed")
	} else if result.OK {
		GlobalMetrics.MemoryConsolidations.Add(1)
	}
}

// spawnSubAgent 通过 Run() 创建并运行 SubAgent。
// 这是 SpawnAgent 回调的实现，将 InboundMessage 转换为 RunConfig 并调用 Run()。
func (a *Agent) spawnSubAgent(ctx context.Context, msg bus.InboundMessage) (*channelpkg.OutboundMsg, error) {
	parentAgentID := msg.ParentAgentID
	task := msg.Content
	systemPrompt := msg.SystemPrompt
	allowedTools := msg.AllowedTools
	roleName := msg.RoleName
	instance := ""
	if msg.Metadata != nil {
		instance = msg.Metadata["instance_id"]
	}

	// --- CallChain 深度 & 循环检查 ---
	cc := CallChainFromContext(ctx)
	if roleName != "" {
		if err := cc.CanSpawn(roleName, a.maxSubAgentDepth); err != nil {
			log.Ctx(ctx).WithFields(log.Fields{
				"parent": parentAgentID,
				"role":   roleName,
				"chain":  cc.Chain,
			}).Warn("SubAgent spawn blocked by CallChain")
			return &channelpkg.OutboundMsg{
				Channel: "",
				ChatID:  "",
				Content: err.Error(),
				Error:   err,
			}, nil
		}
	}

	// 构建 parentCtx（从 InboundMessage 恢复）
	originChannel, originChatID, originSender := resolveOriginIDs(msg)
	parentCtx := a.buildParentToolContext(ctx, originChannel, originChatID, originSender, msg)
	oneshotInstance := fmt.Sprintf("oneshot-%s-%d", roleName, time.Now().UnixNano())
	oneshotKey := interactiveKey(originChannel, originChatID, roleName, oneshotInstance)

	log.Ctx(ctx).WithFields(log.Fields{
		"parent": parentAgentID,
		"role":   roleName,
		"task":   tools.Truncate(task, 80),
	}).Info("SubAgent started (via Run)")

	// 从 InboundMessage 恢复 capabilities
	caps := tools.CapabilitiesFromMap(msg.Capabilities)

	// 从 InboundMessage 元数据中获取角色指定的模型
	subModel := ""
	if msg.Metadata != nil {
		subModel = msg.Metadata["model"]
	}

	cfg, err := a.buildSubAgentRunConfig(ctx, parentCtx, task, systemPrompt, allowedTools, caps, roleName, false, instance, subModel)
	if err != nil {
		return nil, err
	}

	// SubAgent 进度上报：统一走穿透回调模式。
	// 顶层 agent（无 parent callback）创建 root callback，只渲染 depth=1（直接子 agent）的进度。
	// 深层子 agent 的进度通过穿透回调冒泡上来，但 depth>1 不发送到聊天窗口。
	myDepth := cc.Depth() + 1
	myPath := cc.Spawn(roleName).Chain

	// 确定当前层级使用的 parent callback（可能为 nil）
	parentCB, _ := SubAgentProgressFromContext(ctx)

	// 构建 subCtx：传递 CallChain + 穿透回调
	subCtx := WithCallChain(ctx, cc.Spawn(roleName))

	// 注入穿透回调到 subCtx，让更深层 SubAgent 递归上报进度到顶层
	// 穿透回调包装 parentCB，累加 depth 和 path
	subCtx = WithSubAgentProgress(subCtx, func(detail SubAgentProgressDetail) {
		detail.Depth = myDepth + detail.Depth
		if len(detail.Path) == 0 {
			detail.Path = myPath
		}
		if parentCB != nil {
			parentCB(detail)
		}
	})

	// 设置当前层级的 ProgressNotifier
	if parentCB != nil {
		// 非顶层：穿透进度到父 agent（由上面的穿透回调处理）
		cfg.ProgressNotifier = func(lines []string, thinking string) {
			if len(lines) > 0 {
				parentCB(SubAgentProgressDetail{
					Path:       myPath,
					Lines:      lines,
					Depth:      myDepth,
					Instance:   oneshotInstance,
					SessionKey: oneshotKey,
					Content:    thinking,
				})
			}
		}
	} else if originChannel != "" && originChatID != "" && a.wantsPreReplyNotify(originChannel) {
		// Channels without structured progress (Feishu, QQ): send text-based
		// SubAgent progress to the chat window. Channels with structured progress
		// (Web, CLI) handle SubAgent progress via ProgressSender events.
		rn := roleName
		cfg.ProgressNotifier = func(lines []string, _ string) {
			if len(lines) > 0 {
				last := lines[len(lines)-1]
				if idx := strings.LastIndex(last, "\n"); idx >= 0 {
					last = last[idx+1:]
				}
				prefixed := "📋 subagent: [" + rn + "] " + last + "\n"
				if err := a.sendMessage(originChannel, originChatID, prefixed); err != nil {
					log.Warn("Failed to send prefixed output: ", err)
				}
			}
		}
	} else {
		// Channels with structured progress (Web, CLI): set a dummy notifier so
		// autoNotify=true, which enables wireSubAgentProgress's ProgressEventHandler
		// to fire. The dummy itself sends nothing.
		cfg.ProgressNotifier = func(lines []string, _ string) {}
	}

	// one-shot 子代理的物理会话 key（与 interactive 路径同一语义）：
	// Cron 等"归属型"工具据此把产物归到自己会话（tools/cron.go 的
	// cronOwnership），而不是继承来的父会话 origin。oneshotKey 由
	// interactiveKey(...) 生成，形态与 interactive 会话一致
	// （"web:web-4/<role>:<instance>"），与 interactive 子代理共用同一套
	// 归属/反解格式。
	//
	// ⚠️ 这里**只**保证"归属 key 的格式与 interactive 一致"，**不**保证
	// "到期时能以子代理身份触发"：one-shot 的 Run 一结束就
	// destroyInteractiveSession（见本函数下方 Run 收尾的三条路径），cron 是
	// 长期对象，到期时 interactiveSubAgents 里通常已无该 key ⇒
	// deliverCronFiredToSubAgentSession 返回 false ⇒ **由主 Agent 执行**
	// （回落点打 INFO 日志，含 session_key + reason）。持久 interactive
	// 子代理的归属由 agent/interactive.go 的 spawn 处赋值（cfg.CallerSessionKey
	// = key），那一类才是"按自身身份触发"。
	cfg.CallerSessionKey = oneshotKey

	// Register one-shot subagent in interactiveSubAgents so it's visible
	// in the Ctrl+T panel. Kept after completion for history viewing; TTL cleans it up.
	oneshotIA := &interactiveAgent{
		roleName:   roleName,
		instance:   oneshotInstance,
		lastUsed:   time.Now(),
		running:    true,
		background: false,
		task:       task,
	}
	a.interactiveSubAgents.Store(oneshotKey, oneshotIA)
	// A3: wire the pending-message drain — a SendMessage arriving while this
	// one-shot Run is in flight queues into oneshotIA.pendingMessages
	// (SendToInteractiveSession's running=true branch). Without the drain
	// callback the Run loop never drains between iterations and the sender
	// blocks on replyCh until its timeout. Mirrors the three interactive Run
	// call sites (SpawnInteractiveSession ×2 + SendToInteractiveSession).
	cfg.DrainBgNotifications = oneshotIA.wirePendingMessageDrain(sessionaddr.Key(originChannel, originChatID))

	// Create TenantSession for message persistence (same as interactive SubAgents).
	agentTenantSession, err := a.multiSession.GetOrCreateSession("agent", oneshotKey)
	if err != nil {
		a.interactiveSubAgents.Delete(oneshotKey)
		return nil, fmt.Errorf("create oneshot agent tenant session: %w", err)
	}
	cfg.Session = agentTenantSession
	// Assign the per-session turn ID — without it every persisted message and
	// iteration row carries turn_id=0 and the frontend cannot associate
	// iterations with the turn (session view renders no content/reasoning).
	a.assignSubAgentTurnID(&cfg, agentTenantSession)
	operationGate := a.sessionOperationGate("agent", oneshotKey)
	if !operationGate.lock(subCtx) {
		a.interactiveSubAgents.Delete(oneshotKey)
		return nil, subCtx.Err()
	}
	defer operationGate.unlock()
	if err := agentTenantSession.Clear(); err != nil {
		a.interactiveSubAgents.Delete(oneshotKey)
		return nil, fmt.Errorf("clear oneshot agent tenant session: %w", err)
	}

	// Eager-save user message so get_history returns it during Run().
	historyID, err := agentTenantSession.AppendMessage(llm.NewUserMessage(task))
	if err != nil {
		a.interactiveSubAgents.Delete(oneshotKey)
		return nil, fmt.Errorf("append oneshot agent user message: %w", err)
	}
	if len(cfg.Messages) > 1 && cfg.Messages[1].Role == "user" {
		cfg.Messages[1].ID = historyID
	}

	// Wire CLI progress + stream callbacks so Ctrl+T shows real-time progress.
	a.wireSubAgentProgress(oneshotKey, originChatID, &cfg)

	// Wire incremental snapshot callback so iteration history is available
	// during Run() for panel preview and inspect — not only after completion.
	// Lock mu to avoid data race with ListInteractiveSessions/summarizeInteractivePreviewLocked.
	cfg.OnIterationSnapshot = func(snap IterationSnapshot) {
		oneshotIA.mu.Lock()
		oneshotIA.iterationHistory = append(oneshotIA.iterationHistory, snap)
		oneshotIA.mu.Unlock()
	}

	// Emit SubAgentStart event (notification, non-blocking)
	if a.hookManager != nil {
		emitHookNotification(ctx, a.hookManager, &hooks.SubAgentStartEvent{
			BasePayload: hooks.BasePayload{
				SessionID: originChatID, Channel: originChannel,
				SenderID: originSender, ChatID: originChatID,
			},
			AgentType: roleName,
			Task:      task,
		})
	}

	// Emit subagent_started event for instant sidebar push.
	a.emitSessionState(protocol.SessionEvent{
		Channel:    originChannel,
		ChatID:     originChatID,
		Action:     "subagent_started",
		Role:       roleName,
		Instance:   oneshotInstance,
		SessionKey: oneshotKey,
		ParentID:   originChatID,
	})

	// runOneshot executes the synchronous one-shot Run + result handling.
	// Shared by the foreground path (direct call) and the background path
	// (goroutine, task_wait-able).
	runOneshot := func(runCtx context.Context) (*channelpkg.OutboundMsg, error) {
		out := Run(runCtx, cfg)

		// Emit subagent_stopped event for instant sidebar update.
		a.emitSessionState(protocol.SessionEvent{
			Channel:    originChannel,
			ChatID:     originChatID,
			Action:     "subagent_stopped",
			Role:       roleName,
			Instance:   oneshotInstance,
			SessionKey: oneshotKey,
			ParentID:   originChatID,
		})

		log.Ctx(runCtx).WithFields(log.Fields{
			"role":     roleName,
			"instance": oneshotInstance,
			"out_nil":  out == nil,
			"out_len": func() int {
				if out != nil {
					return len(out.Content)
				}
				return 0
			}(),
			"iterations": len(oneshotIA.iterationHistory),
		}).Info("oneshot subagent Run() returned")

		// Populate iteration history so inspect can show results after completion
		oneshotIA.mu.Lock()
		oneshotIA.running = false
		if out != nil {
			oneshotIA.lastReply = out.Content
			oneshotIA.promptTokens = out.LastPromptTokens
			oneshotIA.completionTokens = out.LastCompletionTokens
			if len(cfg.Messages) > 0 {
				oneshotIA.systemPrompt = cfg.Messages[0]
			}
			if len(out.Messages) > 0 {
				start := 0
				if out.Messages[0].Role == "system" {
					start = 1
				}
				oneshotIA.messages = make([]llm.ChatMessage, len(out.Messages)-start)
				copy(oneshotIA.messages, out.Messages[start:])
			}
			if out.Content != "" {
				oneshotIA.messages = append(oneshotIA.messages, llm.NewAssistantMessage(out.Content))
			}
			if out.Content != "" && out.ReasoningContent != "" && len(oneshotIA.messages) > 0 {
				oneshotIA.messages[len(oneshotIA.messages)-1].ReasoningContent = out.ReasoningContent
			}
			if len(out.IterationHistory) > 0 {
				oneshotIA.iterationHistory = out.IterationHistory
			}
			log.Ctx(runCtx).WithField("iteration_count", len(oneshotIA.iterationHistory)).Info("oneshot subagent completed")
		} else {
			log.Ctx(runCtx).Warn("oneshot subagent returned nil output")
			oneshotIA.mu.Unlock()
			a.destroyInteractiveSession(oneshotKey)
			return &channelpkg.OutboundMsg{}, nil
		}
		oneshotIA.mu.Unlock()
		if agentTenantSession != nil && out.Content != "" {
			assistantMsg := llm.NewAssistantMessage(out.Content)
			assistantMsg.ReasoningContent = out.ReasoningContent
			if len(out.IterationHistory) > 0 {
				if jsonBytes, err := json.Marshal(out.IterationHistory); err == nil {
					assistantMsg.Detail = string(jsonBytes)
				}
			}
			historyID, err := agentTenantSession.AppendMessage(assistantMsg)
			if err != nil {
				a.cancelChildSessions(oneshotKey)
				persistErrText := fmt.Sprintf("append oneshot agent assistant message: %v", err)
				oneshotIA.mu.Lock()
				oneshotIA.running = false
				oneshotIA.lastError = persistErrText
				if len(oneshotIA.messages) > 0 && oneshotIA.messages[len(oneshotIA.messages)-1].Role == "assistant" {
					oneshotIA.messages = oneshotIA.messages[:len(oneshotIA.messages)-1]
				}
				oneshotIA.mu.Unlock()
				return nil, fmt.Errorf("append oneshot agent assistant message: %w", err)
			}
			oneshotIA.mu.Lock()
			if len(oneshotIA.messages) > 0 && oneshotIA.messages[len(oneshotIA.messages)-1].Role == "assistant" {
				oneshotIA.messages[len(oneshotIA.messages)-1].ID = historyID
			}
			oneshotIA.mu.Unlock()
		}
		// Cascade-cancel any bg sessions spawned during this one-shot's Run(),
		// then destroy the one-shot session immediately. Persisted agent tenant
		// history remains available for Web history/session-tree reads.
		a.cancelChildSessions(oneshotKey)
		a.destroyInteractiveSession(oneshotKey)

		log.Ctx(runCtx).WithFields(log.Fields{
			"parent":    parentAgentID,
			"role":      roleName,
			"tools":     out.ToolsUsed,
			"has_error": out.Error != nil,
		}).Info("SubAgent completed (via Run)")

		// Emit SubAgentStop event (notification, non-blocking)
		if a.hookManager != nil {
			emitHookNotification(runCtx, a.hookManager, &hooks.SubAgentStopEvent{
				BasePayload: hooks.BasePayload{
					SessionID: originChatID, Channel: originChannel,
					SenderID: originSender, ChatID: originChatID,
				},
				AgentType: roleName,
				Instance:  oneshotInstance,
				Content:   out.Content,
			})
		}

		if out.Error != nil {
			content := out.Content
			if content == "" {
				content = "⚠️ SubAgent 执行失败，未产生任何输出。"
			}
			content += fmt.Sprintf("\n\n> ❌ SubAgent Error: %v", out.Error)
			out.Content = content
		}

		// SubAgent 记忆整合：将本次对话的关键信息写入 SubAgent 的独立记忆
		// 同步执行，确保记忆写入完成后再返回，避免 session 被 unload 导致记忆丢失。
		if cfg.Memory != nil && len(out.Messages) > 0 {
			a.consolidateSubAgentMemory(runCtx, cfg, out.Messages, task, roleName, parentAgentID)
		}

		return out.OutboundMsg, nil
	}

	// Background one-shot (default): run in a goroutine registered with the task
	// manager, return immediately with a task ID the parent can task_wait on.
	// The completion result is injected as a notification.
	if msg.Metadata != nil && msg.Metadata["background"] == "true" {
		var bgBase context.Context
		if ctx.Value(bgSessionCtxKey{}) != nil {
			bgBase = ctx
		} else {
			bgBase = a.agentCtx
		}
		if bgBase == nil {
			bgBase = context.Background() // safety fallback for tests
		}
		bgCtx, bgCancel := context.WithCancel(bgBase)
		bgCtx = context.WithValue(bgCtx, bgSessionCtxKey{}, true)
		bgCtx = context.WithValue(bgCtx, bgParentKey{}, oneshotKey)
		bgCtx = WithCallChain(bgCtx, CallChainFromContext(subCtx))

		oneshotIA.mu.Lock()
		oneshotIA.background = true
		oneshotIA.cancelCurrent = bgCancel
		oneshotIA.mu.Unlock()

		sessionKey := sessionaddr.Key(originChannel, originChatID)
		notifyMgr := a.bgTaskMgr.Load()
		var bgTask *tools.SubAgentTask
		if notifyMgr != nil {
			bgTask = notifyMgr.RegisterSubAgentTask("", sessionKey, originSender, roleName, oneshotInstance, bgCancel)
		}

		go func() {
			defer bgCancel()
			// Panic recovery: a panic inside runOneshot (Run(), persistence,
			// session destroy) would crash the whole process AND leave the
			// waitable task open (task_wait blocks until timeout). Mirror the
			// interactive background goroutine's recover() — close the task and
			// notify the parent so nothing leaks.
			defer func() {
				if r := recover(); r != nil {
					log.WithFields(log.Fields{
						"role":     roleName,
						"instance": oneshotInstance,
						"panic":    r,
					}).Error("Background one-shot subagent panicked")
					if notifyMgr == nil {
						return
					}
					content := fmt.Sprintf("Sub-agent panicked: %v", r)
					if bgTask != nil {
						notifyMgr.CloseSubAgentTask(bgTask.ID, tools.BgTaskError, content)
					}
					notifyMgr.SendSubAgentNotify(&tools.SubAgentBgNotify{
						Key:      sessionKey,
						Type:     tools.SubAgentBgNotifyCompleted,
						Role:     roleName,
						Instance: oneshotInstance,
						Content:  content,
						Sid:      originSender,
					})
				}
			}()
			outMsg, runErr := runOneshot(bgCtx)
			if notifyMgr == nil {
				return
			}
			content := ""
			if outMsg != nil {
				content = outMsg.Content
			} else if runErr != nil {
				content = fmt.Sprintf("Error: %v", runErr)
			}
			if bgTask != nil {
				status := tools.BgTaskDone
				if runErr != nil {
					status = tools.BgTaskError
				}
				notifyMgr.CloseSubAgentTask(bgTask.ID, status, content)
			}
			notifyMgr.SendSubAgentNotify(&tools.SubAgentBgNotify{
				Key:      sessionKey,
				Type:     tools.SubAgentBgNotifyCompleted,
				Role:     roleName,
				Instance: oneshotInstance,
				Content:  content,
				Sid:      originSender,
			})
		}()

		startedMsg := fmt.Sprintf("Sub-agent %q (instance=%s) started in background.", roleName, oneshotInstance)
		if bgTask != nil {
			startedMsg += bgSpawnMessage(bgTask.ID)
		}
		return &channelpkg.OutboundMsg{Content: startedMsg}, nil
	}

	return runOneshot(subCtx)
}

// stampSubAgentIteration stamps the spawning iteration onto every node in the
// tree (children inherit the top-level stamp — they were all spawned as part
// of the same tool call's progress reporting).
func stampSubAgentIteration(nodes []SubAgentNode, iteration int) {
	for i := range nodes {
		nodes[i].Iteration = iteration
		stampSubAgentIteration(nodes[i].Children, iteration)
	}
}

// resolveSubAgents extracts the SubAgent tree from a ProgressEvent.
// It prefers the structured SubAgents field (reliable), falling back to
// text-based ExtractSubAgentTree only if structured data is unavailable.
func resolveSubAgents(event *ProgressEvent) []protocol.SubAgentInfo {
	// Structured data only — no text-based string matching. SubAgents are
	// cleared at iteration boundary in beginIteration (they're one-shot tools
	// that complete synchronously within the iteration). When nil, returns nil
	// — no fallback.
	if event.Structured != nil && len(event.Structured.SubAgents) > 0 {
		return convertCLISubAgentTree(event.Structured.SubAgents)
	}
	return nil
}

// convertCLISubAgentTree 将 agent.SubAgentNode 转换为 protocol.SubAgentInfo 树。
func convertCLISubAgentTree(nodes []SubAgentNode) []protocol.SubAgentInfo {
	if len(nodes) == 0 {
		return nil
	}
	result := make([]protocol.SubAgentInfo, len(nodes))
	for i, n := range nodes {
		result[i] = protocol.SubAgentInfo{
			Role:       n.Role,
			Instance:   n.Instance,
			SessionKey: n.SessionKey,
			Status:     n.Status,
			Desc:       n.Desc,
			Iteration:  n.Iteration,
			Children:   convertCLISubAgentTree(n.Children),
		}
	}
	return result
}

// buildProgressPayload converts one engine progress event into the shared
// protocol consumed by every ProgressSender channel. Snapshot/log identity is
// assigned once before fan-out; transports never derive iteration history.
func buildProgressPayload(progressKey string, event *ProgressEvent) *protocol.ProgressEvent {
	if event == nil || event.Structured == nil {
		return nil
	}
	s := event.Structured
	payload := &protocol.ProgressEvent{
		ChatID: progressKey, Phase: string(s.Phase), Seq: s.Seq,
		Iteration: s.Iteration, Content: s.Content, Reasoning: s.ReasoningContent,
		HistoryCompacted: s.HistoryCompacted, CWD: s.CWD,
		TurnID: s.TurnID,
	}
	for _, t := range s.ActiveTools {
		payload.ActiveTools = append(payload.ActiveTools, protocol.ToolProgress{
			Name: t.Name, Label: t.Label, Status: string(t.Status),
			Elapsed: t.Elapsed.Milliseconds(), Iteration: t.Iteration,
			Summary: t.Summary, Detail: t.Detail, Args: t.Args, ToolHints: t.ToolHints,
			UIMode: t.UIMode, UILibs: t.UILibs, UISurface: t.UISurface,
			CallID: t.CallID,
		})
	}
	for _, t := range s.CompletedTools {
		payload.CompletedTools = append(payload.CompletedTools, protocol.ToolProgress{
			Name: t.Name, Label: t.Label, Status: string(t.Status),
			Elapsed: t.Elapsed.Milliseconds(), Iteration: t.Iteration,
			Summary: t.Summary, Detail: t.Detail, Args: t.Args, ToolHints: t.ToolHints,
			UIMode: t.UIMode, UILibs: t.UILibs, UISurface: t.UISurface,
			CallID: t.CallID,
		})
	}
	// Normalized single tool array (STATE-MODEL P3): ONLY the current
	// iteration's tools, each with a stable call_id + iteration + status.
	// The legacy three arrays below stay untouched (dual-write) so existing
	// web/mobile clients keep working.
	payload.Tools = normalizeIterationTools(s.ActiveTools, s.CompletedTools, s.Iteration, false)
	payload.SubAgents = resolveSubAgents(event)
	payload.Todos = make([]protocol.TodoItem, len(s.Todos))
	for i, td := range s.Todos {
		payload.Todos[i] = protocol.TodoItem{Text: td.Text, Status: td.Status}
	}
	payload.Goal = s.Goal
	if s.TokenUsage != nil {
		payload.TokenUsage = &protocol.TokenUsage{
			PromptTokens: s.TokenUsage.PromptTokens, CompletionTokens: s.TokenUsage.CompletionTokens,
			TotalTokens: s.TokenUsage.TotalTokens, CacheHitTokens: s.TokenUsage.CacheHitTokens,
			MaxOutputTokens: s.TokenUsage.MaxOutputTokens,
		}
	}
	// Attach stream timing stats from the latest LLM call
	if s.StreamStats != nil {
		payload.StreamStats = s.StreamStats
	}
	if s.NotificationInjected != nil {
		ni := *s.NotificationInjected
		ni.Notification = cloneNotificationEnvelope(s.NotificationInjected.Notification)
		payload.NotificationInjected = &ni
	}
	return payload
}

// buildProgressEventHandler creates the single channel-agnostic structured
// progress pipeline. It derives one semantic snapshot/log event, stores it
// once, then broadcasts that exact immutable payload to every registered
// ProgressSender (CLI, Web, and plugin channels).
func (a *Agent) buildProgressEventHandler(chatID, originatingChannel string) func(*ProgressEvent) {
	if a.channelRange == nil {
		return nil
	}
	var senders []channelpkg.ProgressSender
	a.channelRange(func(_ string, ch channelpkg.Channel) bool {
		if sender, ok := ch.(channelpkg.ProgressSender); ok {
			senders = append(senders, sender)
		}
		return true
	})
	if len(senders) == 0 {
		return nil
	}
	progressKey := qualifyChatID(originatingChannel, chatID)
	return func(event *ProgressEvent) {
		payload := buildProgressPayload(progressKey, event)
		if payload == nil {
			return
		}
		// Mid-turn system notification injected at an iteration boundary:
		// attach to the live iteration snapshot / history for reconnects and
		// broadcast immediately WITHOUT overwriting lastProgressSnapshot or
		// clearing streamState.
		if payload.Phase == string(PhaseNotificationInjected) && payload.NotificationInjected != nil {
			a.recordLiveIterationNotification(progressKey, payload.NotificationInjected.Iteration, payload.NotificationInjected.Notification)
			for _, sender := range senders {
				sender.SendProgress(chatID, cloneProgressEvent(payload))
			}
			return
		}
		// PhaseDone（turn 结束）：最后迭代没有"推进到下一迭代"的事件，
		// attachIterationDelta（条件 nextIteration > prev.Iteration）不会记录
		// 它 → 前端 progress 事件的 IterationHistory 缺最后迭代 content →
		// text 事件 commit 后内容消失（DB 有 content，刷新恢复，用户报告
		// "刷新前看不到最后的迭代 content，content stream 完之后会消失"）。
		// PhaseDone 时强制记录最后迭代，并把它附加到事件本身。
		if payload.Phase == string(PhaseDone) {
			a.recordFinalIteration(progressKey)
			if hist, ok := a.iterationHistories.Load(progressKey); ok {
				h := *hist.(*[]protocol.ProgressEvent)
				if len(h) > 0 {
					last := h[len(h)-1]
					if last.Iteration == payload.Iteration {
						payload.IterationHistory = []protocol.ProgressEvent{last}
					}
				}
			}
		}
		a.attachIterationDelta(progressKey, payload.Iteration, payload)
		a.attachActiveCompactions(progressKey, payload)
		// Iteration checkpoint: push the FULL cumulative stream text as a
		// stream_content event BEFORE clearStreamState wipes it. This realigns
		// the frontend's delta-accumulated streamContent (bandwidth
		// optimization pushes O(n) deltas) — a dropped delta mid-iteration is
		// repaired here, keeping the same strong consistency as the old
		// full-push scheme.
		if prev, ok := a.lastProgressSnapshot.Load(progressKey); ok {
			if pe, ok := prev.(*protocol.ProgressEvent); ok && pe.StreamContent != "" {
				for _, sender := range senders {
					sender.SendProgress(chatID, &protocol.ProgressEvent{
						ChatID:        progressKey,
						TurnID:        pe.TurnID,
						Iteration:     payload.Iteration,
						StreamContent: pe.StreamContent,
					})
				}
			}
		}
		a.lastProgressSnapshot.Store(progressKey, progressSnapshotWithoutHistory(payload))
		a.clearStreamState(progressKey)
		for _, sender := range senders {
			sender.SendProgress(chatID, cloneProgressEvent(payload))
		}
	}
}

// buildStreamCallbacks collects the ProgressSender for the ORIGINATING channel
// and returns stream callbacks that push to it.
//
// Only the originating channel is used — its SendProgress already broadcasts
// to ALL Hub subscribers (including other channels' clients). Broadcasting to
// multiple channels causes duplicate delivery: each channel sends to the same
// Hub, which broadcasts to the same subscribers, so each subscriber receives
// the event N times (where N = number of ProgressSender channels).
//
// RATE LIMITING: content/reasoning push is NOT throttled — every token
// callback pushes immediately. The frontend typewriter (50ms tick) renders
// at its own pace; coalescing of redundant snapshots happens at the SSE
// delivery layer (sendCh batching + ring-buffer mergeStatelessEvent).
// Tool calls and token usage are low-frequency, also not throttled.
// All callbacks also write to atomic streamState for GetActiveProgress reconnect.
func (a *Agent) buildStreamCallbacks(chatID, channel string, progressSeq *atomic.Uint64, turnID uint64, sessionKey string, tenantID int64) (streamContentFunc func(string), streamReasoningFunc func(string), streamToolCallFunc func([]llm.ToolCallDelta), streamUsageFunc func(*llm.TokenUsage), resetTiming func()) {
	// Use ONLY the originating channel — its SendProgress broadcasts to ALL
	// Hub subscribers (including other channels' clients via shared Hub).
	var sender channelpkg.ProgressSender
	if ch, ok := a.channelFinder(channel); ok {
		if ps, ok := ch.(channelpkg.ProgressSender); ok {
			sender = ps
		}
	}

	progressKey := qualifyChatID(channel, chatID)

	// broadcastProgress pushes to the originating channel only.
	// chatID (raw) is the routing key for SendProgress's first parameter.
	// payload.ChatID (qualified progressKey) is the session identity for
	// the TUI's handleProgressMsg filter. These are two different semantics —
	// never mix them.
	//
	// When the originating channel is NOT a ProgressSender (feishu
	// implements PreReplyNotifier instead), sender stays nil and the stream
	// events would be silently dropped — a web user viewing that channel's
	// session saw no typewriter stream, no generating tools, no live tkps
	// (only the 15s heartbeat snapshot + iteration-boundary structured
	// events). Fall back to the channelRange fan-out over ALL registered
	// ProgressSenders — the same contract as buildProgressEventHandler /
	// emitTurnStarted. WebChannel.SendProgress derives its route from
	// payload.ChatID (the qualified progressKey, e.g. "feishu:chatID"), so the
	// event reaches exactly that session's subscribers. The single-sender
	// fast path above keeps cli/web-originated turns duplicate-free (the
	// originating sender's own SendProgress already broadcasts to every Hub
	// subscriber of that channel).
	broadcastProgress := func(payload *protocol.ProgressEvent) {
		if payload.ChatID == "" {
			payload.ChatID = progressKey
		}
		if sender != nil {
			sender.SendProgress(chatID, payload)
			return
		}
		if a.channelRange == nil {
			return
		}
		a.channelRange(func(_ string, ch channelpkg.Channel) bool {
			if ps, ok := ch.(channelpkg.ProgressSender); ok {
				// Per-sender clone: a channel mutating its payload (or its
				// slices) must never corrupt what other channels receive —
				// same contract as sendSubAgentPhaseDone / emitTurnStarted.
				ps.SendProgress(chatID, cloneProgressEvent(payload))
			}
			return true
		})
	}

	// Live stream timing: attach a REAL-TIME StreamStats (tkps/ttft/totalMs)
	// to EVERY stream frame, not just the iteration-end event. Previously
	// StreamStats was only attached by buildProgressPayload after callLLM
	// completed, so the frontend tkps indicator only updated once per stream.
	requestStartAt := time.Now()
	var firstChunkAt time.Time
	var mu sync.Mutex
	// Real-time completion-token counter, updated by streamUsageFunc when the
	// provider reports usage mid-stream. NOTE: OpenAI/DeepSeek usually emit the
	// usage event only at stream end, so this is ~0 during generation — liveStats
	// falls back to estimating tokens from cumulative content length (≈4 chars/token).
	var streamTokens int64
	// 1-second sliding window for INSTANT tokens/sec. Keeps (time, cumulativeTokens)
	// samples; tkps = (newest − oldest within the window) / Δt. No cumulative-average
	// fallback — cumulative average decays as elapsed grows (that was the
	// "always decreasing tkps" bug). Reasoning counts as tokens (it is generated
	// output); when the model is reasoning fast, tkps is high; when it pauses for
	// tools, tkps drops — that's the actual instantaneous speed.
	type tokenSample struct {
		at     time.Time
		tokens int64
	}
	var samples []tokenSample
	// Reset per-iteration timing baseline. TTFT must reflect THE CURRENT
	// LLM CALL's first-token latency, not the whole Run's. buildStreamCallbacks
	// is called once per Run (buildMainRunConfig); without resetting at each
	// beginIteration, live frames report the Run-wide TTFT (first chunk of
	// iteration 1) while committed iterations report their own response
	// StreamStats.TTFTMs — the same iteration showed different ttft values
	// between its live phase and its committed row ("迭代内 ttft 变化" bug).
	resetTiming = func() {
		mu.Lock()
		defer mu.Unlock()
		requestStartAt = time.Now()
		firstChunkAt = time.Time{}
		streamTokens = 0
		samples = samples[:0]
	}
	// noteFirstChunk anchors the live TTFT at the FIRST stream callback of
	// this LLM call — including name-less tool_call deltas. streamToolCallFunc
	// suppresses the PUSH while no tool name has arrived (name-gate), but the
	// early index/ID fragments ARE the real first chunks of the stream: without
	// touching firstChunkAt there, tool-only iterations (no content/reasoning
	// stream) anchored TTFT at the NAME-arrival frame instead → live TTFT
	// overstated by the name-fragment delay (user report: "只有 tool 的迭代的
	// ttft 也有 bug").
	noteFirstChunk := func() {
		mu.Lock()
		if firstChunkAt.IsZero() {
			firstChunkAt = time.Now()
		}
		mu.Unlock()
	}
	liveStats := func(payload *protocol.ProgressEvent) *protocol.StreamStats {
		now := time.Now()
		mu.Lock()
		if firstChunkAt.IsZero() {
			firstChunkAt = now
		}
		first := firstChunkAt
		tokens := streamTokens
		// Copy requestStartAt while holding the lock — resetTiming writes it
		// under mu.Lock() during beginIteration, so reading it after Unlock()
		// is a data race with the concurrent resetTiming.
		reqStart := requestStartAt
		// Estimate from CUMULATIVE stream state (reasoning + content) — NOT the
		// single-frame payload. Each stream frame carries only ONE field
		// (streamContentFunc sends StreamContent, streamReasoningFunc sends
		// ReasoningStreamContent); reading the frame would make the estimate
		// drop when the model switches reasoning→content (dtTokens < 0 → tkps
		// frozen at the previous value, the "123 tok/s never changes" bug).
		// Tool args count too (GenChars = accumulated argument chars): a
		// tool-only iteration's ENTIRE output is the tool call JSON — without
		// it the estimate stays 0 during tool streaming ("tool 的 sse 没计算"
		// → tok/s displayed 0 for tool-only iterations).
		if tokens <= 0 {
			n := 0
			if v, ok := a.streamState.Load(progressKey); ok {
				if ap, ok := v.(*atomic.Pointer[protocol.ProgressEvent]); ok {
					if ss := ap.Load(); ss != nil {
						n = len(ss.StreamContent) + len(ss.ReasoningStreamContent)
						for i := range ss.StreamingTools {
							n += ss.StreamingTools[i].GenChars
						}
					}
				}
			}
			if n > 0 {
				tokens = int64(n) / 4
			}
		}
		// Append sample, drop anything older than 1s, then rate = Δtokens/Δt over
		// the surviving window. Window must be ≥200ms to avoid noise; the very
		// first frames simply report 0 (frontend shows "streaming").
		//
		// CRITICAL: if tokens went BACKWARDS (iteration boundary → clearStreamState
		// wiped streamState → the estimate drops below the previous sample), the old
		// samples in the window carry a LARGER tokens value, so dtTokens < 0 → tps
		// stays 0 until the stale samples age out (≈1s). That made the tkps indicator
		// freeze between iterations then "suddenly start updating" once the old
		// samples slid out. Reset the window on regression so the new iteration
		// starts accumulating from its own baseline.
		if len(samples) > 0 && tokens < samples[len(samples)-1].tokens {
			samples = samples[:0]
		}
		samples = append(samples, tokenSample{at: now, tokens: tokens})
		cutoff := now.Add(-time.Second)
		for len(samples) > 0 && samples[0].at.Before(cutoff) {
			samples = samples[1:]
		}
		tps := int64(0)
		windowFormed := false
		if len(samples) >= 2 {
			oldest := samples[0]
			dtMs := now.Sub(oldest.at).Milliseconds()
			dtTokens := tokens - oldest.tokens
			if dtMs >= 200 {
				windowFormed = true
				if dtTokens > 0 {
					tps = dtTokens * 1000 / dtMs
				}
			}
		}
		// Short-stream fallback: a 1-2 chunk stream (chunks sub-200ms apart)
		// never forms the ≥200ms window, so tps stayed 0 the whole time even
		// though tokens were flowing ("tok/s 有计算问题，在只有一两个 sse 的时候").
		// Fall back to the average rate since the first chunk
		// (tokens×1000/elapsed) — same semantics as the committed
		// StreamStats.TokensPerSec. Only when the window hasn't formed: a
		// formed window with dtTokens=0 is a genuine stall (true 0, no
		// fallback). elapsed>0 guards the first frame (first == now).
		if !windowFormed && tokens > 0 && first.Before(now) {
			elapsed := now.Sub(first).Milliseconds()
			if elapsed > 0 {
				tps = tokens * 1000 / elapsed
			}
		}
		mu.Unlock()
		return &protocol.StreamStats{
			TTFTMs:       first.Sub(reqStart).Milliseconds(),
			TokensPerSec: tps,
			TotalMs:      now.Sub(reqStart).Milliseconds(),
		}
	}
	withLiveStats := func(payload *protocol.ProgressEvent) {
		payload.StreamStats = liveStats(payload)
		broadcastProgress(payload)
	}

	// All stream callbacks go through broadcastProgress with a qualified
	// ChatID. This replaces the old SendStreamContent path which had
	// inconsistent ChatID qualification across implementations (CLIChannel
	// used raw, RemoteCLI/Web qualified manually).
	//
	// Bandwidth: delta push（a.deltaPush=true）时 stream pushes carry ONLY the
	// delta (O(n) total per iteration) instead of the full cumulative text on
	// every token (O(n²)). The server still keeps the FULL cumulative text in
	// lastProgressSnapshot so:
	//   - the iteration-end checkpoint (StreamContent set) realigns the frontend
	//   - get_active_progress / restoreActiveProgress can repair a lost delta
	//   - the next delta computation prefixes cleanly.
	// The delta computation falls back to a FULL checkpoint push when the
	// incoming text is not a strict prefix extension (reset/out-of-order).
	//
	// delta push 默认关闭（a.deltaPush=false）：每次推送完整累积文本 —— 简单
	// 可靠，gap 追赶无需特殊处理。delta push 曾引入多个问题（stateless gap
	// 不恢复导致打字机缺字、三层 isStreamOnly 分类不一致、迭代边界前缀判断、
	// 服务器重启拼接），需显式开启（config delta_push: true）。
	streamContentFunc = func(content string) {
		iter := a.getActiveIteration(progressKey)
		if !a.deltaPush {
			a.updateStreamState(progressKey, func(s *protocol.ProgressEvent) {
				s.StreamContent = content
			})
			withLiveStats(&protocol.ProgressEvent{
				ChatID:        progressKey,
				TurnID:        turnID,
				Iteration:     iter,
				StreamContent: content,
			})
			return
		}
		delta := content
		isFull := true
		a.updateStreamState(progressKey, func(s *protocol.ProgressEvent) {
			prev := s.StreamContent
			if len(content) > len(prev) && strings.HasPrefix(content, prev) {
				delta = content[len(prev):]
				isFull = false
			}
			// Keep the full cumulative text server-side (checkpoint + recovery source).
			s.StreamContent = content
		})
		if isFull {
			withLiveStats(&protocol.ProgressEvent{
				ChatID:        progressKey,
				TurnID:        turnID,
				Iteration:     iter,
				StreamContent: content,
			})
		} else {
			withLiveStats(&protocol.ProgressEvent{
				ChatID:      progressKey,
				TurnID:      turnID,
				Iteration:   iter,
				StreamDelta: delta,
			})
		}
	}
	streamReasoningFunc = func(content string) {
		iter := a.getActiveIteration(progressKey)
		if !a.deltaPush {
			a.updateStreamState(progressKey, func(s *protocol.ProgressEvent) {
				s.ReasoningStreamContent = content
			})
			withLiveStats(&protocol.ProgressEvent{
				ChatID:                 progressKey,
				TurnID:                 turnID,
				Iteration:              iter,
				ReasoningStreamContent: content,
			})
			return
		}
		delta := content
		isFull := true
		a.updateStreamState(progressKey, func(s *protocol.ProgressEvent) {
			prev := s.ReasoningStreamContent
			if len(content) > len(prev) && strings.HasPrefix(content, prev) {
				delta = content[len(prev):]
				isFull = false
			}
			s.ReasoningStreamContent = content
		})
		if isFull {
			withLiveStats(&protocol.ProgressEvent{
				ChatID:                 progressKey,
				TurnID:                 turnID,
				Iteration:              iter,
				ReasoningStreamContent: content,
			})
		} else {
			withLiveStats(&protocol.ProgressEvent{
				ChatID:               progressKey,
				TurnID:               turnID,
				Iteration:            iter,
				ReasoningStreamDelta: delta,
			})
		}
	}
	streamToolCallFunc = func(toolCalls []llm.ToolCallDelta) {
		// Anchor the live TTFT at the first tool_call delta — even before the
		// tool NAME arrives (index/ID fragments). The name-gate below suppresses
		// the PUSH for name-less deltas, but they are the stream's real first
		// chunks: without this touch, tool-only iterations anchored TTFT at the
		// name-arrival frame and overstated it by the fragment delay.
		noteFirstChunk()
		toolProgs := make([]protocol.ToolProgress, 0, len(toolCalls))
		var genuiContent string
		iter := a.getActiveIteration(progressKey)
		for _, tc := range toolCalls {
			if tc.Name != "" {
				// Look up UI metadata once per tool name — populates both the
				// streaming GenUI extraction and the ToolProgress UIMode/UILibs
				// (frontend renders metadata-driven, never tool-name-driven).
				var ui *tools.UIDecl
				if ui = a.toolUIDecl(sessionKey, tenantID, tc.Name); ui != nil && ui.Mode == "genui" {
					genuiContent = extractPartialParam(tc.Arguments, ui.Param)
				}
				tp := protocol.ToolProgress{
					Name:     tc.Name,
					Status:   "generating",
					GenChars: len(tc.Arguments),
					// Each tool must stamp the current iteration too — the event's
					// Iteration field (below) is NOT copied into the per-tool entries.
					// Without it, a stale generating tool from a completed iteration
					// (surviving via streamState merge into get_active_progress
					// snapshots / catchup gap replay) carries no iteration marker and
					// the frontend cannot filter it from the current iteration's live
					// rendering (user report: "过去的 generating 状态错误的在最新
					// 迭代上渲染，直到最新迭代真正的 tool 出现").
					Iteration: iter,
					// P2/P3′: identity is assigned BEFORE the tool first appears in
					// any frame and never changes — a generating entry therefore has
					// a real call_id even though the provider's id arrives in
					// fragments (or not at all). The provider id travels as a FIELD
					// (provider_call_id) and is never used as identity.
					CallID:         a.toolCallID(progressKey, turnID, iter, tc.Index),
					ProviderCallID: tc.ID,
				}
				if ui != nil {
					tp.UIMode = ui.Mode
					tp.UILibs = ui.Libs
					if ui.Surface != nil {
						tp.UISurface = &protocol.UISurface{
							Kind:        ui.Surface.Kind,
							Title:       ui.Surface.Title,
							Collapsible: ui.Surface.Collapsible,
							Fullscreen:  ui.Surface.Fullscreen,
							DefaultOpen: ui.Surface.DefaultOpen,
						}
					}
				}
				toolProgs = append(toolProgs, tp)
			}
		}
		if len(toolProgs) == 0 && genuiContent == "" {
			return
		}

		// No server-side throttle for genuiContent — the frontend already
		// throttles compilation to 100ms. Server-side throttle would drop
		// intermediate updates and potentially the final code.
		a.updateStreamState(progressKey, func(s *protocol.ProgressEvent) {
			s.StreamingTools = toolProgs
			if genuiContent != "" {
				s.GenUIContent = genuiContent
			}
		})
		seq := progressSeq.Add(1)
		payload := &protocol.ProgressEvent{
			ChatID: progressKey,
			TurnID: turnID,
			Seq:    seq,
			// MUST stamp the current iteration — without it the event serializes
			// as iteration:0, and the frontend receives a "tool generating"
			// stream_content whose iteration dropped to 0 mid-turn (user report:
			// "iter id 突然变成 0 导致整个 turn 的 DOM 消失"; all repro dumps show
			// the vanishing turn right after an iteration:0 streaming_tools event).
			Iteration:      a.getActiveIteration(progressKey),
			StreamingTools: toolProgs,
		}
		if genuiContent != "" {
			payload.GenUIContent = genuiContent
		}
		withLiveStats(payload)
	}
	streamUsageFunc = func(usage *llm.TokenUsage) {
		if usage == nil || usage.CompletionTokens == 0 {
			return
		}
		mu.Lock()
		streamTokens = usage.CompletionTokens
		mu.Unlock()
		a.updateStreamState(progressKey, func(s *protocol.ProgressEvent) {
			s.StreamTokens = usage.CompletionTokens
		})
		seq := progressSeq.Add(1)
		withLiveStats(&protocol.ProgressEvent{
			ChatID: progressKey,
			TurnID: turnID,
			Seq:    seq,
			// MUST stamp Iteration (same bug class as StreamingTools): a
			// stream_tokens event without it serializes as iteration:0, and the
			// frontend sees iteration drop to 0 mid-turn → it rejects the event
			// (user report: "iter 为 0 导致 turn 消失").
			Iteration:    a.getActiveIteration(progressKey),
			StreamTokens: usage.CompletionTokens,
		})
	}
	return streamContentFunc, streamReasoningFunc, streamToolCallFunc, streamUsageFunc, resetTiming
}

// toolUIDecl looks up the tool's UI declaration (UIDeclProvider) by session
// context. Returns nil if the tool is unknown or has no UI capability.
// This is the single metadata-driven lookup — no hardcoded tool names.
func (a *Agent) toolUIDecl(sessionKey string, tenantID int64, toolName string) *tools.UIDecl {
	if a.tools == nil || toolName == "" {
		return nil
	}
	tool, ok := a.tools.GetForSession(toolName, tenantID, sessionKey)
	if !ok {
		return nil
	}
	if p, ok := tool.(tools.UIDeclProvider); ok {
		return p.UIDecl()
	}
	return nil
}

// extractPartialParam extracts the named field value from a partial JSON
// string like {"code":"<div class='...'>...}. The JSON may be incomplete
// (streaming), so we use a string scan instead of json.Unmarshal.
// Returns "" if the field is absent or not a quoted string.
func extractPartialParam(args, paramName string) string {
	// Find "paramName":" or "paramName": "
	needle := `"` + paramName + `"`
	idx := strings.Index(args, needle)
	if idx == -1 {
		return ""
	}
	// Skip past "paramName"
	rest := args[idx+len(needle):]
	// Skip whitespace and colon
	for len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t' || rest[0] == '\n' || rest[0] == ':') {
		rest = rest[1:]
	}
	if len(rest) == 0 {
		return ""
	}
	// Must start with a quote
	quote := rest[0]
	if quote != '"' && quote != '\'' {
		return ""
	}
	rest = rest[1:]
	// Read until matching quote (respecting backslash escapes)
	var sb strings.Builder
	for i := 0; i < len(rest); i++ {
		ch := rest[i]
		if ch == '\\' && i+1 < len(rest) {
			// Handle escape sequences
			next := rest[i+1]
			switch next {
			case 'n':
				sb.WriteByte('\n')
			case 't':
				sb.WriteByte('\t')
			case 'r':
				sb.WriteByte('\r')
			case '"':
				sb.WriteByte('"')
			case '\\':
				sb.WriteByte('\\')
			case '/':
				sb.WriteByte('/')
			default:
				sb.WriteByte(next)
			}
			i++
			continue
		}
		if ch == quote {
			return sb.String()
		}
		sb.WriteByte(ch)
	}
	// Stream incomplete — return what we have so far
	return sb.String()
}

// interactiveSessionsToStatuses converts InteractiveSessionInfo slice to
// lightweight SubAgentStatus slice for system reminder injection.
func interactiveSessionsToStatuses(sessions []InteractiveSessionInfo) []SubAgentStatus {
	if len(sessions) == 0 {
		return nil
	}
	statuses := make([]SubAgentStatus, len(sessions))
	for i, s := range sessions {
		statuses[i] = SubAgentStatus{
			Role:     s.Role,
			Instance: s.Instance,
			Running:  s.Running,
		}
	}
	return statuses
}

// subAgentPath 拼子代理的 AgentID 路径（根/父/子）。
//
// ⛔ 2026-11-13 P0（用户报「子代理会话在 Web 上收不到任何 SSE / busy 不对」）：
// `parentAgentID` 是父 agent 的路径根，**主会话（用户直接对话）spawn 子代理时它是空的**
// —— 主会话不是 agent，没有路径根。旧实现无条件拼 `parentAgentID + "/" + roleName`，
// 于是 subAgentID 变成 `"/taizi"`：既不是会话 key（无冒号），也不是合法 AgentID 路径。
// 后果链（线上实证 32 条）：
//
//	drainAndProcessNotifications 见「无冒号」⇒ deliverNotificationsByAgentPath 兜底
//	⇒ Trim("/") + Split 只剩一段 ⇒ 取不到父 role ⇒ 通知全部落进主会话，
//	子代理会话永远收不到 idle ⇒ 面板卡 busy、SSE 静默。
//
// 没有路径根时使用 main 作为内部路径根。这样顶层子代理仍是明确的
// AgentID（含 slash），不会被 buildToolContext 误判为主 Agent；同时它不再
// 以 slash 开头，因此不会触发旧的非法 key 解析路径。
func subAgentPath(parentAgentID, roleName string) string {
	if parentAgentID == "" {
		return "main/" + roleName
	}
	return parentAgentID + "/" + roleName
}
