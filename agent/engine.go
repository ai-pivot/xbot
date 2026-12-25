package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"xbot/internal/sessionaddr"

	"xbot/agent/hooks"
	"xbot/bus"
	"xbot/internal/textutil"
	"xbot/llm"
	"xbot/memory"
	"xbot/plugin"
	"xbot/protocol"
	"xbot/session"
	"xbot/storage"
	"xbot/storage/common"
	"xbot/storage/vectordb"
	"xbot/tools"

	channel "xbot/channel"
	log "xbot/logger"
)

// SubAgentProgressCallback is the type for SubAgent progress callback.
// It carries depth information for recursive SubAgent progress penetration.
type SubAgentProgressCallback func(detail SubAgentProgressDetail)

type subAgentProgressKey struct{}

// SubAgentProgressFromContext extracts the SubAgent progress callback from context.
func SubAgentProgressFromContext(ctx context.Context) (SubAgentProgressCallback, bool) {
	cb, ok := ctx.Value(subAgentProgressKey{}).(SubAgentProgressCallback)
	return cb, ok
}

// WithSubAgentProgress returns a new context with the SubAgent progress callback.
func WithSubAgentProgress(ctx context.Context, cb SubAgentProgressCallback) context.Context {
	return context.WithValue(ctx, subAgentProgressKey{}, cb)
}

// RunConfig 统一的 Agent 运行配置。
// 主 Agent 和 SubAgent 使用同一个 Run() 方法，差异通过配置注入。
type RunConfig struct {
	// === 必需 ===
	LLMClient    llm.LLM
	Model        string
	ThinkingMode string // 思考模式（如 "enabled", "auto"）
	Stream       bool   // 使用流式 API 调用 LLM（兼容 Copilot 等代理）
	Tools        *tools.Registry
	Messages     []llm.ChatMessage

	// === 身份（从 InboundMessage 提取） ===
	AgentID      string // "main", "main/code-reviewer"
	Channel      string // 原始 IM 渠道（用于 ToolContext）
	ChatID       string // 原始 IM 会话
	SenderID     string // 直接调用者 ID（SubAgent 场景下为父 Agent ID）
	OriginUserID string // 原始用户 ID（始终为终端用户，用于 LLM 配置、工作区路径等）
	SenderName   string
	FeishuUserID string // 非空表示通过飞书身份登录 web（用于 runner 路由）
	TenantID     int64  // 当前租户 ID（用于 per-tenant 工具可见性）
	UserID       int64  // Canonical user ID (from IdentityResolver, 0 in standalone mode)
	Role         string // User role ("admin" | "user", from IdentityResolver)
	// OriginUserIsAdmin is precomputed in buildMainRunConfig via
	// Agent.isAdminSender(channel, OriginUserID). It is the ONLY admin
	// decision consumed by the tool layer (config tool global keys,
	// ManageTools, subscription/runner actions) after the multi-user removal.
	OriginUserIsAdmin bool

	// TriggerSource 是本轮 Run 的**触发来源**（per-turn，禁止跨 turn 残留）：
	// "" = 用户 / 父代理等常规入站消息；triggerSourceCron = cron 定时任务。
	// 传递链路与判定语义见 agent/trigger_source.go —— 这里只保证它**每轮重算**。
	TriggerSource string

	// === 可观测性 ===
	// Observability carries tracing identifiers attached to every LLM HTTP
	// request (X-Session-Id / X-Request-Id / X-User-Id / X-Turn-Id / X-Trace-Id),
	// mirroring Codex / Claude Code so provider dashboards can attribute calls
	// to a session/turn for debugging. RequestID is generated per call in
	// generateResponse; the rest are filled here.
	Observability llm.Observability

	// === 工作区 & 沙箱 ===
	WorkingDir          string   // Agent 工作目录（宿主机）
	WorkspaceRoot       string   // 用户可读写工作区根目录（宿主机路径）
	ReadOnlyRoots       []string // 额外只读目录
	SkillsDirs          []string // 全局 skill 目录列表
	AgentsDir           string
	MCPConfigPath       string        // 用户 MCP 配置路径
	GlobalMCPConfig     string        // 全局 MCP 配置路径（只读）
	DataDir             string        // 数据持久化目录
	SandboxEnabled      bool          // 是否启用命令沙箱
	PreferredSandbox    string        // 沙箱类型（docker 优先）
	Sandbox             tools.Sandbox // 当前解析的 Sandbox（每次工具执行前从 SandboxRouter 重新解析）
	SandboxRouter       tools.Sandbox // 原始 SandboxRouter 引用（用于每次工具执行时重新解析 session 级 runner 绑定）
	SandboxMode         string        // 实际沙箱模式："none", "docker", "remote"
	InitialCWD          string        // 初始当前工作目录（宿主机路径，用于 SubAgent 继承父 Agent 的 CWD）
	InitialGroupID      string        // 群组 ID（SubAgent 继承，用于 SendMessage 跨群校验）
	InitialGroupMembers []string      // 群组成员列表（用于 system prompt 注入）

	// === 循环控制 ===
	MaxOutputTokens int // 0 = 使用 LLM client 默认值
	// MaxIterations 是**引擎内部一次性 Run**的硬上限（0 = 不限，主对话永远不设）。
	//
	// ⛔ 主对话（用户 turn）**绝不设上限**（用户 2026-10-14 明确要求：彻底移除
	// 迭代次数上限，见 TestRun_NoIterationCap）。本字段只为「工具型内部 Run」
	// 存在 —— 典型是上下文压缩（agent/compress.go 的 compactMessages）：它用
	// **空工具注册表**跑一次摘要调用，若模型幻觉出 tool_calls，引擎会把
	// "unknown tool: X" 当成工具结果回喂并继续下一轮（engine.go 的 defaultToolExecutor），
	// 而没有上限就永不返回 ⇒ 压缩把整个 turn 拖到 ctx deadline（表现为"卡在压缩"）。
	// 传 1 ⇒ 摘要只允许一次 LLM 调用，触顶即返回明确错误（压缩失败是**非致命**的，
	// 见 compress_failure_nonfatal_test.go），绝不无限空转。
	MaxIterations int
	// DisableSystemReminder 关闭 transient system_reminder fake tool pair 的注入。
	// 专供**内部一次性 Run**（当前唯一用户：上下文压缩摘要，agent/compress.go
	// 的 compressCfg）—— 这类调用不是「对话轮」，没有「这一轮用户说了什么」可
	// 提醒；更重要的是形状约束：压缩请求要求「最后一条消息 = 压缩指令（user）」，
	// 尾部接一对 assistant(tool_call)+tool 会直接破坏该契约（TestCompactMessages_*
	// 会红：last request message must be instruction）。
	//
	// 必须是**显式开关**：不用 MaxIterations>0 或 AgentID=="compressor" 隐式推断
	// —— 隐式条件会在将来新增内部 Run 时静默生效/失效，且无法表达「某个内部 Run
	// 仍要 reminder」的例外。
	DisableSystemReminder bool
	// IterationStart 偏移 Run 的迭代编号（resume 场景）：> 0 时首个迭代号是
	// IterationStart+1 而非 1。重启恢复的 Run（InjectInboundResume）复用被中断
	// turn 的 turn_id，而迭代号是 turn 域唯一的（iteration_history 按
	// (turn_id, iteration) 关联，前端按迭代号 advance/merge）——恢复 Run 的迭代
	// 必须续接被中断 Run 已持久化的最大迭代号，否则迭代号从 1 重新开始会与
	// 中断前的记录冲突（iteration_history 同 turn 重复迭代号 + 前端 committed
	// turn 的迭代遮蔽解除失败——ev.iter <= maxIter 被判重放丢弃）。0 = 正常
	// Run（迭代从 1 开始）。
	IterationStart int

	// === 可选能力（nil = 不启用） ===

	// Session 持久化（nil = 纯内存，不持久化）
	Session *session.TenantSession

	// SessionKey 工具激活的 session key（为空时从 Channel+ChatID 生成）
	SessionKey string

	// RootSessionKey 顶层 Agent 的 session key。
	// SubAgent 场景下指向主 Agent 的 session key，用于 offload_recall 等需要访问父 session 数据的场景。
	// 主 Agent 场景下为空（与 SessionKey 相同）。
	RootSessionKey string

	// SubID is the subscription ID used to build the LLM client.
	// For SubAgents, this is the subscription that owns cfg.Model.
	// Used by GetAgentSessionDump for TUI status bar display.
	SubID string

	// TurnID uniquely identifies this agent turn. Assigned by chatProcessLoop
	// (per-session monotonic counter) and propagated to StructuredProgress so
	// every progress event carries it. The frontend matches user messages to
	// assistant responses by TurnID. 0 = untracked (SubAgent, tests).
	TurnID uint64

	// ProgressNotifier 进度通知回调（text-based, 用于通知父 Agent）。
	// autoNotify 由 ProgressNotifier 或 ProgressEventHandler 的存在决定，
	// 两者独立：ProgressNotifier 不再是 ProgressEventHandler 的门控条件。
	ProgressNotifier func(lines []string, thinking string)

	// ProgressEventHandler 结构化进度事件回调（用于推送到 CLI/Web 等通道）。
	// 设置此字段即可启用 autoNotify，无需同时设置 ProgressNotifier。
	ProgressEventHandler func(event *ProgressEvent)

	// ContextManager 上下文管理器（nil = 不压缩）
	ContextManager ContextManager

	// ContextManagerConfig 上下文管理器配置（Phase 2 智能触发需要访问 MaxContextTokens 等）
	ContextManagerConfig *ContextManagerConfig

	// SendFunc 向 IM 渠道发送消息（nil = 不能发消息）
	SendFunc func(channel, chatID, content string, metadata ...map[string]string) error

	// InjectInbound 注入入站消息，触发 Agent 完整处理循环（nil = 不支持）
	InjectInbound func(channel, chatID, senderID, content string)

	// Memory 记忆提供者（nil = 无记忆）
	Memory memory.MemoryProvider

	// SpawnBackground runs fn as a background task that must OUTLIVE the current
	// Run's ctx (turn ctx dies at Run end — e.g. the async Pre/Post compress
	// hooks keep running after the compression turn finishes). The agent
	// implementation registers it on lifecycleWG and cancels its ctx when the
	// Agent closes so the task never touches a closed DB / released LLM client
	// (same pattern as the auto-memorize ConsolidateTurn goroutine).
	// nil → fire-and-forget fallback (clipanic.Go + context.WithoutCancel) —
	// tests and runs without the wiring.
	SpawnBackground func(name string, fn func(ctx context.Context))

	// ToolContextExtras Letta 记忆相关的 ToolContext 扩展字段
	ToolContextExtras *ToolContextExtras

	// SpawnAgent SubAgent 创建能力（nil = 不能创建子 Agent）
	// 输入输出都是统一消息：InboundMessage → OutboundMessage
	SpawnAgent func(ctx context.Context, msg bus.InboundMessage) (*channel.OutboundMsg, error)

	// OAuthHandler OAuth 自动触发处理器（nil = 不处理 OAuth）
	// 返回 (content, handled)：handled=true 时用 content 替换工具错误
	OAuthHandler func(ctx context.Context, tc llm.ToolCall, execErr error) (content string, handled bool)

	// ToolExecutor 工具执行函数。
	// 主 Agent 注入带 session MCP、激活检查、Letta memory 的完整版本；
	// SubAgent 使用 nil（defaultToolExecutor 从 cfg.Tools 查找并执行）。
	ToolExecutor func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error)

	// EnableReadWriteSplit 启用读写分离并行执行（默认 false = 全部串行）
	EnableReadWriteSplit bool

	// SessionFinalSentCallback 工具发送最终回复时的回调（如飞书卡片）。
	// 返回 true 表示已发送最终回复，后续进度通知应停止。
	SessionFinalSentCallback func() bool

	// InteractiveCallbacks Interactive SubAgent 回调（nil = 不支持 interactive）。
	// 主 Agent 与 interactive 子代理都注入（2026-10-22 起分层 spawn 需要）。
	InteractiveCallbacks *InteractiveCallbacks

	// CallerSessionKey 是**发起本 Run 的会话**的物理 key（interactive 子代理为
	// interactiveKey 全键，形如 "web:web-4/team.ops:main"；主会话为空）。
	//
	// 2026-10-22 审计 D-07：不能用 SessionKey 代替 —— 那是"工具激活键"，
	// 主会话为空串、子代理是 "<chatID>/<role>" 形态，都不是物理会话 key，
	// 拿它做自激判定等于没判（实测：删掉旧守卫后测试仍全绿）。
	CallerSessionKey string

	// HookManager tool execution hook manager (nil = no hooks).
	HookManager *hooks.Manager

	// PluginManager plugin manager (nil = no plugins).
	// Used by the engine to read plugin-generated tool hints after PostToolUse hooks.
	PluginManager *plugin.PluginManager

	// PermUsers is the resolved permission control config (from UserContext).
	// Used by visibleToolDefs in the engine loop to avoid direct settingsSvc access.
	PermUsers *PermUsersConfig

	// TUICtrlFn is called by tui_control tool to operate TUI (CLI channel only).
	TUICtrlFn func(action string, params map[string]string) (map[string]string, error)
	// ConfigGetFn is called by config tool to read settings.
	ConfigGetFn func(key string) (string, error)
	// ConfigSetFn is called by config tool to write settings.
	ConfigSetFn func(key, value string) (string, error)
	// ChatRenameFn is called by config tool to rename current chat session (session_name key).
	ChatRenameFn func(chatID, newName string) (oldName string, err error)

	// SessionName is the display name for the current session (derived from ChatID).
	// Used by BuildSystemReminder to detect auto-generated names needing rename.
	SessionName string

	// RemoteTUICtrlFn is set in buildMainRunConfig for remote CLI mode.
	// It sends TUI control requests to the remote CLI client via WS.
	RemoteTUICtrlFn func(action string, params map[string]string) (map[string]string, error)

	// ListLLMSubs returns all LLM subscriptions for the current user.
	ListLLMSubs func(channel, senderID string) []tools.SubscriptionInfo

	// UpdateActiveSubFn updates the active subscription for the current user.
	// Used by config tool's set action for subscription-scoped keys (llm_model, llm_provider, etc.).
	// Takes the target field key and new value, returns the old value.
	// Implementation routes to subscription manager (user_llm_subscriptions DB).
	UpdateActiveSubFn func(key, value string) (string, error)

	// GetActiveSubFieldFn reads a single field from the active subscription.
	// Used by config tool's get action for subscription-scoped keys.
	// Returns the field value (empty string if not set or no active subscription).
	GetActiveSubFieldFn func(key string) (string, error)

	// OffloadStore Layer 1 offload store（nil = 不启用）
	OffloadStore *OffloadStore

	// ContextEditor Context Editing 编辑器（nil = 不启用）
	ContextEditor *ContextEditor

	// TodoManager TODO 管理器（可选）
	TodoManager TodoManagerProvider

	// GoalManager 目标管理器（可选，用于注入 progress events）
	GoalManager *GoalManager

	// DrainBgNotifications is called between iterations to check for completed bg tasks
	// and bg subagent notifications. Returns notifications that should be injected
	// as tool results into the current Run loop.
	// Returns nil when no notifications are pending. Called on each iteration.
	DrainBgNotifications func() []tools.BgNotification

	// AcknowledgeBgNotifications confirms that the first count notifications
	// returned by DrainBgNotifications were durably persisted or intentionally
	// discarded. A failed injection must not acknowledge its notification.
	AcknowledgeBgNotifications func(count int)

	// LLMSemAcquire is called before each LLM call to acquire a per-tenant
	// concurrency slot. Returns a release function that must be called after
	// the LLM call completes. If nil, no concurrency limiting is applied.
	LLMSemAcquire func(context.Context) func()

	// RecordUserTokenUsage is called at the end of Run() to persist per-user
	// token usage (inputTokens, outputTokens, conversationCount, llmCallCount).
	// If nil, per-user tracking is skipped.
	RecordUserTokenUsage func(senderID, model string, inputTokens, outputTokens, cachedTokens, conversationCount, llmCallCount int)

	// EnableConcurrentSubAgents enables parallel execution of SubAgent tool calls.
	// When true, multiple SubAgent calls in the same iteration run concurrently,
	// bounded by SubAgentSem. Default false (backward compatible: sequential).
	EnableConcurrentSubAgents bool

	// SubAgentSem acquires a per-tenant semaphore slot for SubAgent execution.
	// It blocks until a slot is available and returns a release function.
	// If nil and EnableConcurrentSubAgents is true, no limit is applied.
	SubAgentSem func(context.Context) func()

	// LastPromptTokens is the prompt_tokens from the previous Run()'s last LLM call.
	// Restored from agent state or DB to avoid starting from 0 after restart.
	LastPromptTokens int64
	// LastCompletionTokens is the completion_tokens from the previous Run()'s last LLM call.
	LastCompletionTokens int64
	// SaveTokenState persists token counts after Run() completes.
	// Called with the final promptTokens and completionTokens values.
	// If nil, token counts are only kept in memory (lost on restart).
	SaveTokenState func(promptTokens, completionTokens int64)

	// SaveContextTokens records the exact API prompt_tokens on the most recent
	// user message in the session. Called after each LLM API call returns,
	// enabling rewind to restore precise token counts from DB.
	SaveContextTokens func(promptTokens int64)

	// SaveStreamStats stores the most recent LLM stream timing stats (TTFT,
	// TPOT, total duration, chunk count) for the session. Persists across
	// turns (unlike lastProgressSnapshot which is deleted on turn end).
	// Used by /info command to display timing even after the turn completes.
	SaveStreamStats func(stats *protocol.StreamStats)

	// BgTaskManager 后台任务管理器（nil = 不支持后台任务）
	BgTaskManager *tools.BackgroundTaskManager
	// MessageSender 允许 Agent 向任何 Channel 发消息（IM、Agent、Group）。
	// nil = 不启用（SubAgent 继承主 Agent 的 MessageSender）。
	MessageSender bus.MessageSender
	// InteractiveSendReviveFn resolves/revives interactive sub-agents and delivers/awaits replies.
	InteractiveSendReviveFn func(ctx context.Context, req tools.InteractiveSendRequest) (handled bool, reply string, err error)
	// RegisterAgentChannel registers an AgentChannel in the Dispatcher.
	RegisterAgentChannel func(name string, runFn bus.RunFn) error
	// UnregisterAgentChannel removes an AgentChannel from the Dispatcher.
	UnregisterAgentChannel func(name string)

	// OnIterationSnapshot is called after each iteration snapshot is created.
	// Used by background interactive sessions to incrementally expose iteration
	// history for real-time inspect, instead of waiting for Run() to finish.
	OnIterationSnapshot func(snap IterationSnapshot)

	// OnIterationChange is called at the start of each iteration (beginIteration)
	// with the new iteration number. The agent uses it to track the current
	// iteration per session so stream callbacks can stamp iteration on
	// stream_content events — without it the frontend cannot detect that a new
	// iteration started when only reasoning/content streams arrive (no
	// structured event), and keeps rendering the previous iteration's content.
	OnIterationChange func(iteration int)

	// ToolCallID assigns the STABLE server-side identity of a tool call before
	// it first appears in any frame (STATE-MODEL P2/P3′, contract C-8):
	// (iteration, tool index) → opaque id. Identity must never be the provider
	// id (it arrives late / in fragments); the provider id is carried as
	// ToolProgress.ProviderCallID instead. nil = leave CallID empty (tests,
	// internal one-shot runs that never publish frames).
	ToolCallID func(iteration, index int, providerID string) string

	// OnIterationDone is called with the COMPLETE block of every finished
	// iteration (before the run continues), exactly once per iteration. The
	// agent uses it to publish the `done` frame (STATE-MODEL §3.3 / C-6).
	// nil = do not publish turn-level frames.
	OnIterationDone func(block protocol.IterationBlock)

	// OnCompaction is called after a mid-turn context compaction is persisted.
	OnCompaction func(ev protocol.CompactionEvent)

	// ResetStreamTiming resets the live stream stats timing baseline
	// (requestStartAt / firstChunkAt / samples) right before EACH LLM request
	// is sent (callLLM: primary call + post-compression retry). The live TTFT
	// baseline must be the request-send moment — the same contract as the
	// llm-layer t0 (CollectStreamWithCallbackFrom) — so live frames and the
	// committed/DB TTFT (response.StreamStats) measure the SAME window. An
	// earlier baseline (iteration start) included the engine-side gap into
	// live TTFT only, and the displayed TTFT jumped the moment the call
	// returned ("tool 生成完毕后 ttft 突变成很小的数值" bug).
	ResetStreamTiming func()

	// StreamContentFunc is called with accumulated text content on each content delta
	// during LLM streaming. When set (and Stream=true), generateResponse uses
	// CollectStreamWithCallback instead of CollectStream. Nil by default (no streaming).
	StreamContentFunc func(content string)

	// StreamReasoningFunc is called with accumulated reasoning content on each
	// reasoning delta during LLM streaming. Nil by default (no reasoning streaming).
	StreamReasoningFunc func(content string)

	// StreamToolCallFunc is called with the current snapshot of tool call deltas
	// whenever a new tool name arrives in the stream (before arguments finish).
	// This enables early tool detection — the UI can show "✦ Read generating…"
	// immediately when the tool name is known, similar to Cursor.
	// Nil by default (no early tool detection).
	StreamToolCallFunc func(toolCalls []llm.ToolCallDelta)

	// StreamUsageFunc is called with incremental token usage during LLM streaming.
	// Anthropic provides output_tokens in message_delta events during streaming;
	// OpenAI/DeepSeek only provide usage at stream end. When available, the TUI
	// shows real-time token count (e.g. "42 tokens") instead of char count.
	StreamUsageFunc func(usage *llm.TokenUsage)

	// ProgressSeq is a per-Run monotonic counter shared between notifyProgress
	// and stream callbacks. Created by buildRunConfig, consumed by runState.
	ProgressSeq *atomic.Uint64

	// RefreshPluginWorkDir is called after Cd changes the working directory,
	// so script plugins (e.g. git-info) can re-execute in the new directory.
	// channel and chatID identify the session that triggered the change.
	// tenantID identifies the current tenant for multi-tenancy.
	RefreshPluginWorkDir func(dir, channel, chatID string, tenantID int64)
	// PeerMessageFn sends peer-to-peer messages between CLI sessions.
	// Used by SendMessage tool for busy/idle routing.
	PeerMessageFn func(targetSessionKey, message string) string
	// IterationLoopDetection enables the iteration-loop breaker (consecutive
	// identical iterations → duplicate tool calls replaced with a fake LOOP
	// DETECTED result, repeated loops force-terminate the Run). Experimental —
	// default false; set from config.Agent.Experimental.IterationLoopDetection.
	IterationLoopDetection bool
}

// TodoManagerProvider 提供 TODO 状态查询和清理
type TodoManagerProvider interface {
	GetTodoSummary(sessionKey string) string
	GetTodoItems(sessionKey string) []TodoProgressItem
	ClearTodos(sessionKey string)
}

// InteractiveCallbacks 主 Agent 提供给 buildToolContext 的 interactive 回调。
type InteractiveCallbacks struct {
	SpawnFn     func(ctx context.Context, roleName string, msg bus.InboundMessage) (*channel.OutboundMsg, error)
	SendFn      func(ctx context.Context, roleName string, msg bus.InboundMessage) (*channel.OutboundMsg, error)
	UnloadFn    func(ctx context.Context, roleName, instance string) error
	InterruptFn func(ctx context.Context, roleName, instance string) error
	InspectFn   func(ctx context.Context, roleName, instance string, tail int) (string, error)
	// ListActiveFn returns status of all active interactive SubAgents for the
	// current session. Used by BuildSystemReminder to inject SubAgent state
	// into the system prompt. Nil for SubAgents (they don't manage children).
	ListActiveFn func(channel, chatID string) []SubAgentStatus
}

// SubAgentStatus is a lightweight snapshot of an interactive SubAgent's state,
// used for system reminder injection so the parent agent knows which SubAgents
// are currently busy or idle.
type SubAgentStatus struct {
	Role     string `json:"role"`
	Instance string `json:"instance"`
	Running  bool   `json:"running"`
}

// ToolContextExtras Letta 记忆相关的 ToolContext 扩展字段。
// 仅包含 Letta memory 特有的字段，通用字段（InjectInbound、Registry 等）
// 已迁移到 RunConfig 中。
type ToolContextExtras struct {
	TenantID        int64
	CoreMemory      storage.MemoryStore
	ArchivalMemory  *vectordb.ArchivalService
	MemorySvc       storage.MemoryStore
	RecallTimeRange vectordb.RecallTimeRangeFunc
	ToolIndexer     memory.ToolIndexer
	// MemoryProvider is the generic memory provider instance.
	// Tools access provider-specific methods via type assertion:
	//   xm, ok := ctx.MemoryProvider.(*xbotmemory.XbotMemory)
	// This eliminates the need for provider-specific fields — adding a new
	// provider requires zero changes to ToolContext/ToolContextExtras/engine code.
	MemoryProvider          memory.MemoryProvider
	InvalidateAllSessionMCP func()
}

// readOnlyTools 只读工具集合，用于读写分离并行执行。
var readOnlyTools = map[string]bool{
	"Read": true, "Grep": true, "Glob": true,
	"WebSearch": true, "ChatHistory": true,
}

// RunOutput is the result of a Run() call.
// It extends OutboundMessage with internal messages needed for post-run processing
// (e.g., SubAgent memory consolidation).
type RunOutput struct {
	*channel.OutboundMsg
	// Messages contains the full conversation messages from the Run loop.
	// Only populated when Memory is set in RunConfig (used for memorize after exit).
	Messages []llm.ChatMessage
	// EngineMessages contains assistant+tool messages produced during the Run loop.
	// These are the messages appended to the original cfg.Messages during execution.
	// Used by processMessage to persist context when WaitingUser is true.
	EngineMessages []llm.ChatMessage
	// IterationHistory contains snapshots of completed iterations for UI display.
	IterationHistory []IterationSnapshot
	// LastPromptTokens is the prompt_tokens from the last LLM API call.
	// This is the authoritative token count for the full input (messages + tool defs).
	LastPromptTokens int64
	// LastCompletionTokens is the completion_tokens from the last LLM API call.
	LastCompletionTokens int64
	// LastCachedTokens is the cumulative cache-read input tokens observed during Run().
	LastCachedTokens int64
	// LastFinishReason is the finish_reason reported by the final LLM call.
	LastFinishReason llm.FinishReason
	// ReasoningContent is the final response's reasoning_content (thinking).
	// Required for DeepSeek thinking mode — must be persisted so it can be
	// passed back to the API in subsequent turns.
	ReasoningContent string
	// ReasoningItems are the Responses API reasoning items (id + encrypted_content
	// + summary/content). They must be replayed verbatim on later turns.
	ReasoningItems []llm.ReasoningItem
}

// IterationSnapshot captures the tool summary of a completed iteration.
type IterationSnapshot struct {
	Iteration int                     `json:"iteration"`
	Content   string                  `json:"content,omitempty"`
	Reasoning string                  `json:"reasoning,omitempty"`
	Tools     []IterationToolSnapshot `json:"tools"`
	// Token count generated by this iteration's LLM call (completion tokens,
	// per-iteration — not cumulative).
	Tokens int64 `json:"tokens,omitempty"`
	// Time to first token (ms) for this iteration's LLM stream.
	TTFTMs int64 `json:"ttft_ms,omitempty"`
	// Average generation speed (tokens/sec) for this iteration's LLM stream.
	TokensPerSec int64 `json:"tokens_per_sec,omitempty"`
	// Total stream duration (ms) for this iteration's LLM stream.
	TotalMs int64 `json:"total_ms,omitempty"`
	// Time per output token (ms) for this iteration's LLM stream (true TPOT —
	// model generation rate, excluding first-token latency).
	TPOTMs int64 `json:"tpot_ms,omitempty"`
	// InputTokens is the prompt tokens of this iteration's LLM call(s) (v59).
	// Enables per-session / per-model usage aggregation from iteration_history.
	InputTokens int64 `json:"input_tokens,omitempty"`
	// CachedTokens is the prompt-cache hit tokens of this iteration's LLM
	// call(s) (v59). Cache hit rate = CachedTokens / InputTokens.
	CachedTokens int64 `json:"cached_tokens,omitempty"`
	// Model is the LLM model used for this iteration (v59).
	Model string `json:"model,omitempty"`
	// SubscriptionID is the owning subscription of Model (v62,
	// model-subscription integration: the model never travels alone —
	// per-iteration usage aggregation is keyed by (subscription, model)).
	SubscriptionID string `json:"subscription_id,omitempty"`
	// TokenLogprobs 是本轮生成**逐 token** 的对数概率快照（2026-12-02，GRPO/RL 用）。
	// 只在 LLM 客户端开启 logprobs 时非空；omitempty 保证默认导出格式不变。
	// 读取方：训练数据构建/RL 训练直接从这里取 old_logprobs，
	// 因为 tool 结果是多轮交错的，token 级概率必须按轮对齐。
	TokenLogprobs []llm.TokenLogprob `json:"token_logprobs,omitempty"`
	// RoutedExperts 是本轮生成时每个 token 的 expert 路由决策快照
	// （2026-12-02，**Rollout Routing Replay / R3** 用）。
	//
	// base64 编码的 int32 数组（SGLang 约定），解码：
	//   np.frombuffer(pybase64.b64decode(s), dtype=np.int32)
	// 训练时 replay 这些 experts，避免参数更新导致 routing 漂移、
	// 使 old_logprob 与当前策略不一致。
	// 需要服务端 --enable-return-routed-experts + 客户端 XBOT_LLM_ROUTED_EXPERTS=1。
	RoutedExperts string `json:"routed_experts,omitempty"`
	// SubAgents spawned in this iteration, frozen at the iteration boundary.
	// Background subagents outlive the iteration — their LIVE progress stops at	// the boundary (the callback drops once the run moves on), and this frozen
	// tree is what renders "in the original iteration" on reload/live history.
	SubAgents []protocol.SubAgentInfo `json:"sub_agents,omitempty"`
}

// IterationToolSnapshot captures a single tool's execution result within an iteration.
type IterationToolSnapshot struct {
	Name      string `json:"name"`
	Label     string `json:"label,omitempty"`
	Status    string `json:"status"` // done | error
	ElapsedMS int64  `json:"elapsed_ms,omitempty"`
	Summary   string `json:"summary,omitempty"`
	Args      string `json:"args,omitempty"`
	Detail    string `json:"detail,omitempty"` // full tool detail (e.g. display_html code)
	// UIMode / UILibs persist the tool's UI capability so committed history
	// renders the GenUI card (was only ever on live ProgressEvent, never on the
	// committed iteration snapshot — history fell back to summary text).
	UIMode string   `json:"ui_mode,omitempty"`
	UILibs []string `json:"ui_libs,omitempty"`
	// UISurface carries the tool's top-level-panel declaration (UIDecl.Surface)
	// into the iteration snapshot → DB history → frontend (fancy panel header).
	UISurface *protocol.UISurface `json:"ui_surface,omitempty"`
	// ToolHints carries the markdown hint (built-in ```diff block from Edit
	// metadata, or plugin hints) so the web frontend can render a fancy diff
	// for committed iterations too, not just live progress.
	ToolHints string `json:"tool_hints,omitempty"`
	// CallID is the SERVER-assigned stable tool identity (STATE-MODEL P2/P3′),
	// identical to the id the live progress carried. Persisted so a committed
	// iteration and its live pill share one key (clients key tool rows by it).
	CallID string `json:"call_id,omitempty"`
	// ProviderCallID is the model provider's own tool_call id (a FIELD, never
	// an identity) — kept for diagnostics and for provider-side correlation.
	ProviderCallID string `json:"provider_call_id,omitempty"`
}

// readArgsHasOffsetOrLimit checks whether a Read tool call's JSON arguments contain
// offset > 0 or max_lines > 0. Used to skip offloading when the LLM intentionally
// narrowed the read range — offloading would replace actual content with a summary.
func readArgsHasOffsetOrLimit(argsJSON string) bool {
	var args struct {
		Offset   int `json:"offset"`
		MaxLines int `json:"max_lines"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return false
	}
	return args.Offset > 0 || args.MaxLines > 0
}

// Run 统一的 Agent 循环。
//
// 输入：RunConfig（从 InboundMessage 构建）
// 输出：*RunOutput（可直接发送到 IM 或返回给父 Agent）
//
// 主 Agent 和 SubAgent 使用同一个 Run()，差异通过 RunConfig 注入：
//   - 主 Agent: ToolExecutor=buildToolExecutor, ProgressNotifier=sendMessage, ContextManager=enabled, ...

// generateResponse calls the LLM, using streaming mode when available.
//
// When the client is a *RetryLLM, the streaming path uses GenerateStreamAndCollect
// which retries the entire stream cycle (connection + event collection), not just
// the SSE connection. This ensures mid-stream errors (disconnects, server 5xx
// during generation) are also retried with exponential backoff.
func generateResponse(ctx context.Context, client llm.LLM, model string, messages []llm.ChatMessage, tools []llm.ToolDefinition, thinkingMode string, stream bool, streamContentFn func(string), streamReasoningFn func(string), streamToolCallFn func([]llm.ToolCallDelta), streamUsageFn func(*llm.TokenUsage)) (*llm.LLMResponse, error) {
	// Stamp a per-call request id (retries of this call reuse it — RetryLLM
	// passes the same ctx) so provider logs show one logical request across
	// retry attempts. The transport attaches it as X-Request-Id.
	if o, ok := llm.ObservabilityFromContext(ctx); ok && o.RequestID == "" {
		o.RequestID = o.NextRequestID()
		ctx = llm.WithObservability(ctx, o)
	}
	if stream {
		if sc, ok := client.(llm.StreamingLLM); ok {
			// Prefer the retry-enabled full stream cycle when available.
			if rl, ok := client.(*llm.RetryLLM); ok {
				return rl.GenerateStreamAndCollect(ctx, model, messages, tools, thinkingMode, streamContentFn, streamReasoningFn, streamToolCallFn, streamUsageFn)
			}
			eventCh, err := sc.GenerateStream(ctx, model, messages, tools, thinkingMode)
			if err != nil {
				return nil, err
			}
			// Non-RetryLLM path: GenerateStream blocked until the SSE connection
			// was established (request already in flight). TTFT must be measured
			// from before the request was sent — same contract as
			// RetryLLM.GenerateStreamAndCollect's t0.
			t0 := time.Now()
			if streamContentFn != nil || streamReasoningFn != nil || streamToolCallFn != nil || streamUsageFn != nil {
				return llm.CollectStreamWithCallbackFrom(ctx, eventCh, t0, streamContentFn, streamReasoningFn, streamToolCallFn, streamUsageFn)
			}
			return llm.CollectStreamWithCallbackFrom(ctx, eventCh, t0, nil, nil, nil, nil)
		}
		// Fallback: client doesn't support streaming, use non-stream
	}
	return client.Generate(ctx, model, messages, tools, thinkingMode)
}

// Run 统一的 Agent 循环。
//
// 输入：RunConfig（从 InboundMessage 构建）
// 输出：*RunOutput（可直接发送到 IM 或返回给父 Agent）
//
// 主 Agent 和 SubAgent 使用同一个 Run()，差异通过 RunConfig 注入：
//   - 主 Agent: ToolExecutor=buildToolExecutor, ProgressNotifier=sendMessage, ContextManager=enabled, ...
//   - SubAgent: ToolExecutor=simpleExecutor, ProgressNotifier=nil, ContextManager=independent_phase1, ...
func Run(ctx context.Context, cfg RunConfig) *RunOutput {
	s := newRunState(cfg)
	s.runCtx = ctx

	// Inject observability identifiers into ctx so every LLM call
	// (generateResponse → transport) attaches X-Session-Id / X-Request-Id /
	// X-User-Id / X-Turn-Id headers to the HTTP request.
	if cfg.Observability.SessionID != "" {
		ctx = llm.WithObservability(ctx, cfg.Observability)
	}

	// Inject mutable SessionContext into context so plugin hooks can read
	// current model/token data. Updated after each LLM call and compression.
	maxCtx := 0
	if cfg.ContextManagerConfig != nil {
		maxCtx = cfg.ContextManagerConfig.MaxContextTokens
	}
	sessionCtx := &hooks.SessionContext{
		Model:      cfg.Model,
		MaxContext: int64(maxCtx),
	}
	ctx = hooks.WithSessionContext(ctx, sessionCtx)
	s.sessionCtx = sessionCtx

	// Setup structured progress tracking
	s.initProgress()

	// Ensure PhaseDone event is sent on exit
	if s.progressFinalizer != nil {
		defer s.progressFinalizer()
	}

	// Cleanup completed TODOs on exit.
	// IMPORTANT: registered AFTER progressFinalizer so it runs BEFORE the
	// finalizer (Go defer is LIFO). PhaseDone must carry the POST-cleanup
	// todos — if todos are fully completed, cleanupTodos clears them and
	// refreshStructuredTodos writes [] into structuredProgress.Todos, so the
	// finalizer's Clone() emits `todos: []` and the frontend clears its list.
	// With the old order (cleanup after finalizer) PhaseDone carried the
	// pre-cleanup "all done" list while the server memory was already empty —
	// the frontend kept stale todos indefinitely (inconsistent with server).
	defer s.cleanupTodos()
	// Cleanup completed background tasks on exit to prevent stale tasks from
	// accumulating indefinitely across multiple agent turns.
	defer s.cleanupBgTasks()

	// Sync ContextEditor reference
	s.messages = s.syncMessages(s.messages)

	// Record conversation metrics on exit
	defer s.recordMetrics()

	// Mark runDone FIRST on exit (Go defer is LIFO: registered AFTER
	// progressFinalizer and cleanupTodos so it runs BEFORE them). This ensures
	// background-subagent progress callbacks stop mutating structuredProgress or
	// emitting progress events before cleanupTodos / PhaseDone execute.
	defer s.runDone.Store(true)

	// Setup dynamic context injector for CWD change detection
	s.initDynamicInjector()

	// Wrap context with LLM retry notification
	retryNotifyCtx := s.setupRetryNotify(ctx)

	// Emit AgentStop event on exit (notification, non-blocking)
	if s.cfg.HookManager != nil {
		defer func() {
			emitHookNotification(ctx, s.cfg.HookManager, &hooks.AgentStopEvent{
				BasePayload: hooks.BasePayload{
					SessionID: s.cfg.ChatID, Channel: s.cfg.Channel,
					SenderID: s.cfg.OriginUserID, ChatID: s.cfg.ChatID,
				},
			})
		}()
	}

	// Emit UserPromptSubmit event (notification, non-blocking)
	if s.cfg.HookManager != nil {
		prompt := ""
		for i := len(s.messages) - 1; i >= 0; i-- {
			if s.messages[i].Role == "user" && !isSystemInjectedUserMessage(s.messages[i]) {
				prompt = s.messages[i].Content
				break
			}
		}
		emitHookNotification(ctx, s.cfg.HookManager, &hooks.UserPromptSubmitEvent{
			BasePayload: hooks.BasePayload{
				SessionID: s.cfg.ChatID, Channel: s.cfg.Channel,
				SenderID: s.cfg.OriginUserID, ChatID: s.cfg.ChatID,
			},
			Prompt: prompt,
		})
	}

	// --- Main loop ---
	log.Ctx(ctx).WithFields(log.Fields{
		"chat_id": s.cfg.ChatID,
	}).Debug("Run loop starting")
	// Iteration numbers are 1-based: the first iteration is 1, not 0.
	// This is the single source of truth — every downstream consumer
	// (Detail JSON, SSE progress events, snapshotCompletedIteration,
	// ConvertMessagesToHistory, reconstructIterationsFromMessages) uses
	// the same 1-based numbering. 0 is reserved for "uninitialized"
	// (structuredProgress.Iteration starts at 0 before beginIteration(1)).
	// Resume turns (iterStart > 0) continue the interrupted turn's numbering:
	// the first iteration is iterStart+1, keeping iteration_history (keyed by
	// (turn_id, iteration)) and the frontend's per-turn iteration advance/merge
	// contiguous across the restart boundary. See RunConfig.IterationStart.
	for n := 1; ; n++ {
		i := n + s.iterStart
		// ⛔ 内部一次性 Run 的硬上限（0 = 主对话，不限）：见 RunConfig.MaxIterations。
		// 必须在**调用 LLM 之前**判定 —— 计数语义是"允许执行多少次迭代"，
		// 触顶即返回明确错误（压缩侧把失败当非致命降级，绝不无限空转）。
		if s.cfg.MaxIterations > 0 && n > s.cfg.MaxIterations {
			out := s.buildOutput(&channel.OutboundMsg{
				Channel:   s.cfg.Channel,
				ChatID:    s.cfg.ChatID,
				Content:   s.lastAssistantContent(),
				ToolsUsed: s.toolsUsed,
			})
			out.Error = fmt.Errorf("internal Run iteration cap reached (%d iterations): the model kept requesting tool calls in a one-shot Run (empty tool registry) — aborting instead of looping until the ctx deadline", s.cfg.MaxIterations)
			log.Ctx(ctx).WithFields(log.Fields{
				"chat_id": s.cfg.ChatID,
				"agent":   s.cfg.AgentID,
				"cap":     s.cfg.MaxIterations,
			}).Warn("Internal Run hit its iteration cap — aborting (one-shot run, tools are not executable)")
			return out
		}
		log.Ctx(ctx).WithField("iteration", i).Debug("Run loop iteration start")
		// Check for cancellation before starting each iteration
		select {
		case <-ctx.Done():
			out := s.buildOutput(&channel.OutboundMsg{
				Channel: s.cfg.Channel,
				ChatID:  s.cfg.ChatID,
				Content: "Agent was cancelled.",
			})
			out.Error = ctx.Err()
			return out
		default:
		}

		s.beginIteration(i)
		if err := s.maybeCompress(ctx); err != nil {
			// maybeCompress 内部已把「压缩失败」降级为 warn + 继续（2026-09-15：
			// 压缩失败不再终止用户的 turn）。能走到这里只剩取消类错误
			// （ctx.Err()）——保持既有的中止语义。
			out := s.buildOutput(&channel.OutboundMsg{Channel: s.cfg.Channel, ChatID: s.cfg.ChatID, Content: "Agent was cancelled."})
			out.Error = fmt.Errorf("context compression interrupted: %w", err)
			return out
		}
		s.notifyThinking(i)

		if out := s.assertSystemMessages(ctx); out != nil {
			return out
		}

		response, err := s.callLLM(ctx, retryNotifyCtx, i)
		log.Ctx(ctx).WithFields(log.Fields{
			"iteration": i,
			"chat_id":   s.cfg.ChatID,
			"has_tools": response != nil && response.HasToolCalls(),
			"err":       err,
		}).Debug("callLLM returned")

		// If ctx was cancelled during LLM call, exit immediately
		if ctx.Err() != nil {
			out := s.buildOutput(&channel.OutboundMsg{
				Channel: s.cfg.Channel,
				ChatID:  s.cfg.ChatID,
				Content: "Agent was cancelled.",
			})
			out.Error = ctx.Err()
			return out
		}

		if out := s.handleLLMError(ctx, err, response, i); out != nil {
			return out
		}

		out, retry := s.handleFinalResponse(ctx, response)
		if retry {
			continue
		}
		if out != nil {
			// PreTurnEnd: bg notifications or hook handlers may request
			// continuation by injecting synthetic tool results, converting
			// this text-only response into a non-final iteration.
			if s.maybeContinueTurn(ctx, response, i) {
				continue
			}
			return out
		}

		s.recordAssistantMsg(ctx, response)

		results := s.executeToolCalls(ctx, response, i)

		// Always process tool results (preserves engine messages for session continuity)
		s.processToolResults(ctx, response, results)

		// Emit PostToolBatch event (notification, non-blocking)
		if s.cfg.HookManager != nil && len(response.ToolCalls) > 0 {
			batchResults := make([]hooks.ToolBatchResult, len(response.ToolCalls))
			for idx, tc := range response.ToolCalls {
				r := results[idx]
				batchResults[idx] = hooks.ToolBatchResult{
					ToolName: tc.Name,
					Success:  r.err == nil && (r.result == nil || !r.result.IsError),
					Elapsed:  r.elapsed,
				}
				if r.err != nil {
					batchResults[idx].Error = r.err.Error()
				} else if r.result != nil && r.result.IsError {
					batchResults[idx].Error = r.result.Summary
				}
			}
			emitHookNotification(ctx, s.cfg.HookManager, &hooks.PostToolBatchEvent{
				BasePayload: hooks.BasePayload{
					SessionID: s.cfg.ChatID, Channel: s.cfg.Channel,
					SenderID: s.cfg.OriginUserID, ChatID: s.cfg.ChatID,
				},
				ToolCount: len(response.ToolCalls),
				Results:   batchResults,
			})
		}

		// If ctx was cancelled during tool execution, exit after preserving results
		if ctx.Err() != nil {
			// Strip trailing unpaired tool_calls so they don't get persisted
			// to DB and cause API errors on the next Run.
			// Also strips invalid assistant messages (empty content + no tool_calls).
			s.messages = llm.SanitizeMessages(s.messages)
			out := s.buildOutput(&channel.OutboundMsg{
				Channel: s.cfg.Channel,
				ChatID:  s.cfg.ChatID,
				Content: "Agent was cancelled.",
			})
			out.Error = ctx.Err()
			return out
		}

		if out := s.postToolProcessing(ctx, response, i); out != nil {
			return out
		}

		// Force-stop after maxLoopBreaks consecutive loop-breaker
		// interceptions (turn-13 incident: 19 consecutive interceptions
		// burned ~10 minutes of tokens until the user interrupted manually).
		// The interception history (with escalating warnings) is already
		// persisted to session history by the iterations above.
		if s.loopFatal {
			// Persist the last two LLM request bodies for post-mortem diffing
			// (did the fake "LOOP DETECTED" tool results actually reach the
			// model? — the definitive answer for loop-incident diagnosis).
			if paths := llm.DumpLoopBodies("loopfatal"); len(paths) > 0 {
				log.WithFields(log.Fields{
					"paths":       paths,
					"loop_breaks": s.loopBreakCount,
					"session":     s.cfg.SessionKey,
				}).Warn("[LLM] loop incident: request bodies dumped to ~/.xbot/llm_dumps/")
			}
			out := s.buildOutput(&channel.OutboundMsg{
				Channel:   s.cfg.Channel,
				ChatID:    s.cfg.ChatID,
				Content:   fmt.Sprintf("⛔ 检测到无限循环：同一工具调用已连续重复 %d 次，已强制终止（防止 token 浪费与文件重复插入损坏）。请查看上一次真实执行的工具结果——任务很可能已经完成。", s.loopBreakCount),
				ToolsUsed: s.toolsUsed,
			})
			out.Error = fmt.Errorf("iteration loop: identical tool call repeated %d consecutive times", s.loopBreakCount)
			return out
		}
	}

}

// emitHookNotification emits a non-blocking notification hook event and logs any error.
func emitHookNotification(ctx context.Context, hookMgr *hooks.Manager, event hooks.Event) {
	if hookMgr == nil {
		return
	}
	if _, err := hookMgr.Emit(ctx, event); err != nil {
		log.Ctx(ctx).WithError(err).WithField("event", event.EventName()).Warn("Hook emit failed")
	}
}

// executeWithHooks wraps tool execution with pre/post hook calls via hooks.Manager.
// Both defaultToolExecutor (SubAgents) and buildToolExecutor (main Agent)
// MUST use this function to ensure hooks are called identically.
//
// The function:
//  1. Runs pre-tool hooks via Manager.Emit (PreToolUseEvent)
//  2. Executes the tool
//  3. Runs post-tool hooks via Manager.Emit (PostToolUseEvent or PostToolUseFailureEvent)
//
// toolExecCtx is the base context (with perm users etc. injected).
// toolCtx is the ToolContext (with WorkingDir resolved).
func executeWithHooks(
	hookMgr *hooks.Manager,
	toolExecCtx context.Context,
	toolCtx *tools.ToolContext,
	toolName, toolArgs string,
	tool tools.Tool,
	base hooks.BasePayload,
) (*tools.ToolResult, error) {
	// Parse toolArgs to map for event payload
	var toolInput map[string]any
	if strings.TrimSpace(toolArgs) != "" {
		if err := json.Unmarshal([]byte(toolArgs), &toolInput); err != nil {
			log.Ctx(toolExecCtx).WithError(err).WithField("tool", toolName).Debug("Failed to unmarshal tool arguments for hook payload")
		}
	}

	// Fill timestamp and CWD from context.
	base.Timestamp = time.Now().Format(time.RFC3339)
	if wd := tools.WorkingDirFromContext(toolExecCtx); wd != "" && base.CWD == "" {
		base.CWD = wd
	}

	// Pre-tool hooks via Manager.Emit
	var preHookContext string
	if hookMgr != nil {
		hookCtx := tools.WithWorkingDir(toolExecCtx, toolCtx.WorkingDir)
		preEvent := &hooks.PreToolUseEvent{
			BasePayload: base,
			ToolName_:   toolName,
			ToolInput_:  toolInput,
		}
		decision, err := hookMgr.Emit(hookCtx, preEvent)
		if err != nil {
			return nil, fmt.Errorf("pre-tool hook error for %q: %w", toolName, err)
		}
		switch decision.Action {
		case hooks.Deny:
			return nil, fmt.Errorf("pre-tool hook blocked %q: %s", toolName, decision.Reason)
		case hooks.Ask:
			// Fail-closed approval enforcement: a PreToolUse hook returning "ask"
			// must NEVER silently execute without user approval.
			state := hookMgr.ApprovalState()
			var handler tools.ApprovalHandler
			timeout := 5 * time.Minute
			if state != nil {
				handler = state.GetHandler()
				if state.Timeout > 0 {
					timeout = state.Timeout
				}
			}
			if handler == nil {
				reason := strings.TrimSpace(decision.Reason)
				if reason == "" {
					reason = "hook requested explicit approval"
				}
				return nil, fmt.Errorf("pre-tool hook requires approval for %q (%s), but no approval handler is available", toolName, reason)
			}
			approvalCtx, cancel := context.WithTimeout(hookCtx, timeout)
			req := tools.ApprovalRequest{
				ToolName: toolName,
				ToolArgs: toolArgs,
				Reason:   strings.TrimSpace(decision.Reason),
			}
			protocol.PopulateApprovalDetails(&req, toolName, toolArgs)
			appRes, appErr := handler.RequestApproval(approvalCtx, req)
			cancel()
			if appErr != nil {
				return nil, fmt.Errorf("approval request failed for %q: %w", toolName, appErr)
			}
			if !appRes.Approved {
				denyMsg := fmt.Sprintf("user denied execution of %q", toolName)
				if strings.TrimSpace(appRes.DenyReason) != "" {
					denyMsg += ": " + strings.TrimSpace(appRes.DenyReason)
				}
				return nil, fmt.Errorf("%s", denyMsg)
			}
		}
		if ctxText := strings.TrimSpace(decision.Context); ctxText != "" {
			preHookContext = ctxText
		}
		// If decision has UpdatedInput, re-serialize toolArgs
		if decision.UpdatedInput != nil {
			if updated, err := json.Marshal(decision.UpdatedInput); err == nil {
				toolArgs = string(updated)
			}
		}
	}

	start := time.Now()
	result, err := tool.Execute(toolCtx, toolArgs)
	elapsed := time.Since(start)

	// Post-tool hooks via Manager.Emit (always, even on error).
	// Microkernel seam: capture Decision.Context returned by PostToolUse plugins
	// (e.g., xbot-lsp diagnostics, linters) and append it to the tool result so
	// language/lint feedback flows cleanly without bloating the core binary.
	var postHookContext string
	if hookMgr != nil {
		hookCtx := tools.WithWorkingDir(toolExecCtx, toolCtx.WorkingDir)
		var postEvent hooks.Event
		if err != nil {
			postEvent = &hooks.PostToolUseFailureEvent{
				BasePayload: base,
				ToolName_:   toolName,
				ToolInput_:  toolInput,
				ToolError:   err.Error(),
			}
		} else {
			// Truncate tool output to prevent excessive memory usage in events.
			// Plugins that need full output should use dedicated tool result channels.
			toolOutput := ""
			if result != nil {
				toolOutput = result.Summary
				if result.Detail != "" {
					toolOutput = result.Detail
				}
			}
			const maxToolOutput = 8192
			if len(toolOutput) > maxToolOutput {
				toolOutput = textutil.TruncateBytesWithSuffix(toolOutput, maxToolOutput, "\n... (truncated)")
			}
			postEvent = &hooks.PostToolUseEvent{
				BasePayload:   base,
				ToolName_:     toolName,
				ToolInput_:    toolInput,
				ToolElapsedMs: elapsed.Milliseconds(),
				ToolOutput_:   toolOutput,
				ModifiedFiles: hooks.ExtractModifiedFiles(toolName, toolInput, toolCtx.WorkingDir),
			}
		}
		if postDec, postErr := hookMgr.Emit(hookCtx, postEvent); postErr != nil {
			log.Ctx(toolExecCtx).WithError(postErr).WithField("event", postEvent.EventName()).Warn("Hook emit failed")
		} else if ctxText := strings.TrimSpace(postDec.Context); ctxText != "" {
			postHookContext = ctxText
		}
	}

	if err == nil && result != nil && (preHookContext != "" || postHookContext != "") {
		appendHookContextToResult(result, preHookContext, postHookContext)
	}

	return result, err
}

const maxHookFeedbackBytes = 8192

func appendHookContextToResult(result *tools.ToolResult, preCtx, postCtx string) {
	var parts []string
	if preCtx != "" {
		parts = append(parts, preCtx)
	}
	if postCtx != "" {
		parts = append(parts, postCtx)
	}
	if len(parts) == 0 {
		return
	}
	combined := strings.Join(parts, "\n\n")
	if len(combined) > maxHookFeedbackBytes {
		combined = textutil.TruncateBytesWithSuffix(combined, maxHookFeedbackBytes, "\n... (hook feedback truncated)")
	}
	block := "\n\n<hook-feedback>\n" + combined + "\n</hook-feedback>"
	if result.Detail != "" {
		result.Detail += block
	} else {
		result.Summary += block
	}
}

// defaultToolExecutor creates the default tool executor (looks up from Registry and executes).
// Used for SubAgent and other scenarios that don't need session MCP / activation checks.
func defaultToolExecutor(cfg *RunConfig) func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
	return func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
		// ⛔ 历史伪工具名（system_reminder）：即便注册表被外部来源（插件 / 会话 MCP）
		// 塞了同名真实工具，也**绝不执行** —— 它会把整份上下文快照（user-msg + cwd +
		// todos + subagents + guidelines）交回给模型，等于给模型开了一条可自取的
		// prompt injection 通道。见 perm_control_helpers.go 的 neverExposedToolNames。
		if isNeverExposedToolName(tc.Name) {
			return nil, fmt.Errorf("unknown tool: %s", tc.Name)
		}
		tool, ok := cfg.Tools.GetForSession(tc.Name, cfg.TenantID, cfg.SessionKey)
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

		// Check for truncated args marker (set by SanitizeMessages Pass 2).
		// If the tool_call arguments were truncated by max_output_tokens,
		// return a precise error instead of executing with broken args.
		var argsCheck map[string]any
		if json.Unmarshal([]byte(tc.Arguments), &argsCheck) == nil {
			if _, truncated := argsCheck["_truncated"]; truncated {
				maxTokens := cfg.MaxOutputTokens
				if maxTokens == 0 {
					maxTokens = 32_768 // sync with config.DefaultMaxOutputTokens
				}
				return tools.NewErrorResult(fmt.Sprintf(
					"Error: tool call was truncated (output reached the max_output_tokens limit of %d tokens). "+
						"The arguments were incomplete and could not be executed. "+
						"Please split your work into smaller steps: write shorter file contents, "+
						"or break the task into multiple smaller tool calls.",
					maxTokens,
				)), nil
			}
		}

		// Re-resolve sandbox per tool call without mutating shared cfg (avoids
		// data race when multiple tools execute concurrently in the same iteration).
		toolCfg := cfg
		if router, ok := cfg.SandboxRouter.(*tools.SandboxRouter); ok {
			toolCfg.Sandbox = router.SandboxForSession(sessionaddr.Key(cfg.Channel, cfg.ChatID))
		}

		toolExecCtx := withApprovalTarget(ctx, cfg.ChatID, cfg.OriginUserID)
		if cfg.PermUsers != nil {
			toolExecCtx = tools.WithPermUsers(toolExecCtx, cfg.PermUsers.DefaultUser, cfg.PermUsers.PrivilegedUser)
		}
		toolCtx := buildToolContext(toolExecCtx, toolCfg)
		toolCtx.ToolCallID = tc.ID

		return executeWithHooks(cfg.HookManager, toolExecCtx, toolCtx, tc.Name, tc.Arguments, tool, hooks.BasePayload{
			SessionID: cfg.ChatID,
			Channel:   cfg.Channel,
			SenderID:  cfg.OriginUserID,
			ChatID:    cfg.ChatID,
		})
	}
}

// spawnAgentAdapter 将 SpawnAgent 函数适配为 SubAgentManager 接口。
// 核心职责：将 (task, prompt, tools) 函数签名转换为统一的 InboundMessage。
//
// 这使得 SubAgentTool 与 adapter 解耦：SubAgent 工具默认走 interactive
// 路径（SpawnInteractive），而 adapter 内部完成 string ↔ InboundMessage/
// OutboundMessage 转换。RunSubAgent（one-shot）仍保留作为 SubAgentManager
// 接口实现，但 SubAgent 工具已不再调用它 —— one-shot 用随机 instance 且
// 跑完即销毁，子代理历史在 Web/CLI 上不可见（用户报告的问题根因）。
type spawnAgentAdapter struct {
	spawnFn  func(ctx context.Context, msg bus.InboundMessage) (*channel.OutboundMsg, error)
	parentID string
	channel  string
	chatID   string
	senderID string

	// Interactive mode callbacks (nil = interactive not supported)
	interactiveSpawnFn     func(ctx context.Context, roleName string, msg bus.InboundMessage) (*channel.OutboundMsg, error)
	interactiveSendFn      func(ctx context.Context, roleName string, msg bus.InboundMessage) (*channel.OutboundMsg, error)
	interactiveUnloadFn    func(ctx context.Context, roleName, instance string) error
	interactiveInterruptFn func(ctx context.Context, roleName, instance string) error
	interactiveInspectFn   func(ctx context.Context, roleName, instance string, tail int) (string, error)
}

// RunSubAgent 实现 tools.SubAgentManager 接口。
func (a *spawnAgentAdapter) RunSubAgent(parentCtx *tools.ToolContext, task string, systemPrompt string, allowedTools []string, caps tools.SubAgentCapabilities, roleName, instance, model string) (string, error) {
	msg := a.buildMsg(parentCtx, task, roleName, systemPrompt, allowedTools, caps, false, instance, model)
	out, err := a.spawnFn(parentCtx.Ctx, msg)
	if err != nil {
		return "", err
	}
	if out.Error != nil {
		return out.Content, out.Error
	}
	return out.Content, nil
}

// SpawnInteractive 实现 InteractiveSubAgentManager.SpawnInteractive。
func (a *spawnAgentAdapter) SpawnInteractive(parentCtx *tools.ToolContext, task, roleName, systemPrompt string, allowedTools []string, caps tools.SubAgentCapabilities, instance, model string) (string, error) {
	if a.interactiveSpawnFn == nil {
		return "", fmt.Errorf("interactive mode not supported")
	}
	msg := a.buildMsg(parentCtx, task, roleName, systemPrompt, allowedTools, caps, true, instance, model)
	out, err := a.interactiveSpawnFn(parentCtx.Ctx, roleName, msg)
	if err != nil {
		return "", err
	}
	if out.Error != nil {
		return out.Content, out.Error
	}
	return out.Content, nil
}

// SendInteractive 实现 InteractiveSubAgentManager.SendInteractive。
func (a *spawnAgentAdapter) SendInteractive(parentCtx *tools.ToolContext, task, roleName, systemPrompt string, allowedTools []string, caps tools.SubAgentCapabilities, instance, model string) (string, error) {
	if a.interactiveSendFn == nil {
		return "", fmt.Errorf("interactive mode not supported")
	}
	msg := a.buildMsg(parentCtx, task, roleName, systemPrompt, allowedTools, caps, true, instance, model)
	out, err := a.interactiveSendFn(parentCtx.Ctx, roleName, msg)
	if err != nil {
		return "", err
	}
	if out.Error != nil {
		return out.Content, out.Error
	}
	return out.Content, nil
}

// UnloadInteractive 实现 InteractiveSubAgentManager.UnloadInteractive。
func (a *spawnAgentAdapter) UnloadInteractive(parentCtx *tools.ToolContext, roleName, instance string) error {
	if a.interactiveUnloadFn == nil {
		return fmt.Errorf("interactive mode not supported")
	}
	return a.interactiveUnloadFn(parentCtx.Ctx, roleName, instance)
}

// InspectInteractive 实现 InteractiveSubAgentManager.InspectInteractive。
func (a *spawnAgentAdapter) InspectInteractive(parentCtx *tools.ToolContext, roleName, instance string, tailCount int) (string, error) {
	if a.interactiveInspectFn == nil {
		return "", fmt.Errorf("interactive inspect not supported")
	}
	return a.interactiveInspectFn(parentCtx.Ctx, roleName, instance, tailCount)
}

// InterruptInteractive 实现 InteractiveSubAgentManager.InterruptInteractive。
func (a *spawnAgentAdapter) InterruptInteractive(parentCtx *tools.ToolContext, roleName, instance string) error {
	if a.interactiveInterruptFn == nil {
		return fmt.Errorf("interactive interrupt not supported")
	}
	return a.interactiveInterruptFn(parentCtx.Ctx, roleName, instance)
}

// buildMsg 构造 SubAgent InboundMessage。
func (a *spawnAgentAdapter) buildMsg(parentCtx *tools.ToolContext, task, roleName, systemPrompt string, allowedTools []string, caps tools.SubAgentCapabilities, interactive bool, instance, model string) bus.InboundMessage {
	metadata := map[string]string{
		"origin_channel": a.channel,
		"origin_chat_id": a.chatID,
		"origin_sender":  a.senderID,
	}
	if interactive {
		metadata["interactive"] = "true"
	}
	if instance != "" {
		metadata["instance_id"] = instance
	}
	// Propagate background flag from ToolContext metadata
	if parentCtx.Metadata != nil {
		if bg, ok := parentCtx.Metadata["background"]; ok {
			metadata["background"] = bg
		}
		if gid, ok := parentCtx.Metadata["group_id"]; ok && gid != "" {
			metadata["group_id"] = gid
		}
		if gms, ok := parentCtx.Metadata["group_members"]; ok && gms != "" {
			metadata["group_members"] = gms
		}
		// Propagate fork source (SubAgent fork feature): "me" or a session
		// reference. Resolved by SpawnInteractiveSession in the agent layer.
		if fk, ok := parentCtx.Metadata["fork"]; ok && fk != "" {
			metadata["fork"] = fk
		}
	}
	// Also propagate group from ToolContext fields (set by SpawnInteractive for group agents)
	if parentCtx.GroupID != "" {
		metadata["group_id"] = parentCtx.GroupID
		metadata["group_members"] = strings.Join(parentCtx.GroupMembers, ",")
	}
	// Propagate model override from SubAgent role definition
	if model != "" {
		metadata["model"] = model
	}
	// Propagate parent's CWD so SubAgent inherits working directory.
	// If CurrentDir is empty (parent never Cd'd), fall back to WorkingDir.
	parentCWD := parentCtx.CurrentDir
	if parentCWD == "" {
		parentCWD = parentCtx.WorkingDir
	}
	if parentCWD != "" {
		metadata["parent_cwd"] = parentCWD
	}

	return bus.InboundMessage{
		From: bus.NewIMAddress(a.channel, a.senderID),

		Channel:    bus.SchemeAgent,
		Content:    task,
		SenderID:   parentCtx.SenderID,
		SenderName: parentCtx.SenderName,
		ChatID:     a.chatID,
		ChatType:   "agent",
		Time:       time.Now(),

		ParentAgentID: a.parentID,
		RoleName:      roleName,
		SystemPrompt:  systemPrompt,
		AllowedTools:  allowedTools,
		Capabilities:  caps.ToMap(),
		Metadata:      metadata,
	}
}

// sandboxReadOnlyRoots 将 host 路径的 ReadOnlyRoots 转换为 sandbox 路径。
// 仅在 sandboxWorkDir 非空且与 WorkspaceRoot 不同时进行转换。
func sandboxReadOnlyRoots(hostRoots []string, sandboxWorkDir, workspaceRoot string) []string {
	if sandboxWorkDir == "" || sandboxWorkDir == workspaceRoot {
		return hostRoots
	}
	result := make([]string, 0, len(hostRoots))
	for _, ro := range hostRoots {
		if strings.HasPrefix(ro, workspaceRoot) {
			result = append(result, sandboxWorkDir+strings.TrimPrefix(ro, workspaceRoot))
		} else {
			result = append(result, ro)
		}
	}
	return result
}

// buildToolContext 统一构建 ToolContext。
// 从 RunConfig 中提取所有字段，主 Agent 和 SubAgent 使用同一个构建路径。
// resolveSandbox resolves the per-user sandbox instance if the global sandbox
// implements SandboxResolver (e.g., SandboxRouter). Falls back to the global instance.
func resolveSandbox(sandbox tools.Sandbox, sessionKey string) tools.Sandbox {
	if sandbox == nil {
		return nil
	}
	if resolver, ok := sandbox.(tools.SandboxResolver); ok {
		return resolver.SandboxForSession(sessionKey)
	}
	return sandbox
}

func buildToolContext(ctx context.Context, cfg *RunConfig) *tools.ToolContext {
	// Resolve per-user sandbox BEFORE building ToolContext.
	// For remote users, the resolved sandbox is RemoteSandbox (Name() == "remote").
	// If FeishuUserID is set (web login via Feishu identity), use it for routing
	// so the user gets the same runner as on the Feishu side.
	sandboxUserID := cfg.SenderID
	if cfg.FeishuUserID != "" {
		sandboxUserID = cfg.FeishuUserID
	}
	resolvedSandbox := resolveSandbox(cfg.Sandbox, sandboxUserID)
	isRemote := resolvedSandbox != nil && resolvedSandbox.Name() == "remote"

	// For remote users, leave WorkspaceRoot/WorkingDir empty — the runner
	// manages its own filesystem. Host paths must not leak into ToolContext
	// for remote users (they cause server-side directory creation and
	// confuse path resolution).
	var workspaceRoot, workingDir string
	if !isRemote {
		workspaceRoot = cfg.WorkspaceRoot
		workingDir = cfg.WorkingDir
	}

	tc := &tools.ToolContext{
		Ctx:              ctx,
		AgentID:          cfg.AgentID,
		Channel:          cfg.Channel,
		ChatID:           cfg.ChatID,
		SessionKey:       cfg.SessionKey,
		SenderID:         cfg.SenderID,
		OriginUserID:     cfg.OriginUserID,
		CallerSessionKey: cfg.CallerSessionKey, // 物理会话 key（D-07 自激守卫用）；与 SessionKey（工具激活键）不是一个东西，别合并
		SenderName:       cfg.SenderName,
		UserID:           cfg.UserID,
		Role:             cfg.Role,
		SendFunc:         cfg.SendFunc,
		RootSessionKey:   cfg.RootSessionKey,

		// 工作区 & 沙箱
		WorkingDir:           workingDir,
		WorkspaceRoot:        workspaceRoot,
		ReadOnlyRoots:        cfg.ReadOnlyRoots,
		SandboxReadOnlyRoots: sandboxReadOnlyRoots(cfg.ReadOnlyRoots, "", workspaceRoot),
		SkillsDirs:           cfg.SkillsDirs,
		AgentsDir:            cfg.AgentsDir,
		MCPConfigPath:        cfg.MCPConfigPath,
		GlobalMCPConfigPath:  cfg.GlobalMCPConfig,
		SandboxEnabled:       cfg.SandboxEnabled,
		PreferredSandbox:     cfg.PreferredSandbox,
		Sandbox:              resolvedSandbox,
		DataDir:              cfg.DataDir,
		PeerMessageFn:        cfg.PeerMessageFn,

		// 注入入站消息
		InjectInbound: cfg.InjectInbound,

		// 工具注册表
		Registry:           cfg.Tools,
		ContextEditHandler: cfg.ContextEditor,

		// 流式设置继承
		Stream: cfg.Stream,
	}
	if handler := tools.ContextEditHandlerFromContext(ctx); handler != nil {
		tc.ContextEditHandler = handler
	}

	// 注入 SpawnAgent（包装为 SubAgentManager 接口）
	if cfg.SpawnAgent != nil {
		// 使用 OriginUserID 构建 adapter（用于消息溯源）
		originUserID := cfg.OriginUserID
		if originUserID == "" {
			originUserID = cfg.SenderID // fallback：兼容旧数据
		}
		adapter := &spawnAgentAdapter{
			spawnFn:  cfg.SpawnAgent,
			parentID: cfg.AgentID,
			channel:  cfg.Channel,
			chatID:   cfg.ChatID,
			senderID: originUserID, // 使用原始用户 ID（用于消息溯源）
		}
		// 注入 Interactive callbacks（主 Agent 专有）
		if cb := cfg.InteractiveCallbacks; cb != nil {
			adapter.interactiveSpawnFn = cb.SpawnFn
			adapter.interactiveSendFn = cb.SendFn
			adapter.interactiveUnloadFn = cb.UnloadFn
			adapter.interactiveInterruptFn = cb.InterruptFn
			adapter.interactiveInspectFn = cb.InspectFn
		}
		tc.Manager = adapter
	}

	// 注入记忆字段（覆盖上面的默认值）
	if ext := cfg.ToolContextExtras; ext != nil {
		tc.TenantID = ext.TenantID
		tc.CoreMemory = ext.CoreMemory
		tc.ArchivalMemory = ext.ArchivalMemory
		tc.MemorySvc = ext.MemorySvc
		tc.RecallTimeRange = ext.RecallTimeRange
		tc.ToolIndexer = ext.ToolIndexer
		// Generic: store the MemoryProvider instance. Tools type-assert
		// to get provider-specific methods (e.g. *xbotmemory.XbotMemory).
		tc.MemoryProvider = ext.MemoryProvider
		if ext.InvalidateAllSessionMCP != nil {
			tc.InvalidateAllSessionMCP = ext.InvalidateAllSessionMCP
		}
	}

	// 注入 BgTaskManager 后台任务管理器
	if cfg.BgTaskManager != nil {
		tc.BgTaskManager = cfg.BgTaskManager
		// Use the exact owner assigned at spawn/restore, shared with TODO scope.
		// Role/AgentID paths are display/call-chain identities, not routing keys.
		tc.BgSessionKey = sessionaddr.Scope(cfg.AgentID, cfg.CallerSessionKey,
			cfg.SessionKey, cfg.RootSessionKey, cfg.Channel, cfg.ChatID)
		// Loud when a run still labels itself as the main agent although it owns
		// an interactive session: that degradation is what silently moved a
		// child's background tasks onto the parent session.
		if sessionaddr.DegradedIdentity(cfg.AgentID, cfg.CallerSessionKey) {
			log.WithFields(log.Fields{
				"agent_id":           cfg.AgentID,
				"caller_session_key": cfg.CallerSessionKey,
				"bg_session_key":     tc.BgSessionKey,
				"channel":            cfg.Channel,
				"chat_id":            cfg.ChatID,
			}).Error("DEGRADED SUBAGENT IDENTITY: interactive owner exists but AgentID says main — background tasks are still owned by the interactove session (never the root)")
		}
		log.WithFields(log.Fields{
			"agent_id":           cfg.AgentID,
			"caller_session_key": cfg.CallerSessionKey,
			"bg_session_key":     tc.BgSessionKey,
		}).Debug("tool context background-task owner resolved")
		// NOTE: OnComplete callback registration moved to Agent.bgNotifyLoop.
		// Engine no longer registers callbacks per-buildToolContext call.
	}

	// 注入 MessageSender（Dispatcher 引用，允许 Agent 向任何 Channel 发消息）
	tc.MessageSender = cfg.MessageSender
	tc.InteractiveSendReviveFn = cfg.InteractiveSendReviveFn
	// 注入调用链深度：SendMessage(to="user") 的权限判据（0=主会话，1=最上级 agent）。
	//
	// 取 len(Chain)-1：Chain[0] 是发起方自己（"main"），所以主会话 = 0 层。
	// 防御：链缺失但 AgentID != "main"（确定是子代理）时按 ≥2 处理 —— 宁可挡住
	// 也不能让一个链丢失的深层子代理拿到用户看板的写权限。
	{
		depth := len(CallChainFromContext(ctx).Chain) - 1
		if depth <= 0 && isSubAgentID(cfg.AgentID) {
			depth = 2
		}
		if depth < 0 {
			depth = 0
		}
		tc.AgentDepth = depth
	}
	// 注入 AgentChannel 注册/注销回调
	tc.RegisterAgentChannel = cfg.RegisterAgentChannel
	tc.UnregisterAgentChannel = cfg.UnregisterAgentChannel
	// 注入 ToolContext extras (memory, MCP, etc.)

	// 注入 session cwd（PWD 工具优化）
	if cfg.Session != nil {
		tc.CurrentDir = cfg.Session.GetCurrentDir()
		// Fallback: new session has empty CWD, use InitialCWD (inherited from parent).
		if tc.CurrentDir == "" && cfg.InitialCWD != "" {
			tc.CurrentDir = cfg.InitialCWD
		}
		// Final fallback: use WorkingDir if both session CWD and InitialCWD are empty
		if tc.CurrentDir == "" && cfg.WorkingDir != "" {
			tc.CurrentDir = cfg.WorkingDir
		}
		// Resolve relative CWD to absolute path
		if tc.CurrentDir != "" && !filepath.IsAbs(tc.CurrentDir) {
			if abs, err := filepath.Abs(tc.CurrentDir); err == nil {
				tc.CurrentDir = abs
			}
		}
		// Persist the resolved CWD to the session so that:
		// 1. Progress events carry the correct CWD (engine_run.go reads GetCurrentDir)
		// 2. webSessionCWD returns it via GetSession().GetCurrentDir()
		// 3. Subsequent turns load it via loadPersistedCWD
		// This is a no-op if the CWD was already persisted (SetCurrentDir is idempotent).
		if tc.CurrentDir != "" && tc.CurrentDir != cfg.Session.GetCurrentDir() {
			cfg.Session.SetCurrentDir(tc.CurrentDir)
		}
		tc.SetCurrentDir = func(dir string) {
			cfg.Session.SetCurrentDir(dir)
			if cfg.RefreshPluginWorkDir != nil {
				cfg.RefreshPluginWorkDir(dir, cfg.Channel, cfg.ChatID, tc.TenantID)
			}
		}
	} else {
		// No session — use InitialCWD for CWD persistence (SubAgent or sessionless mode).
		// SetCurrentDir must ALWAYS be set so Cd can persist CWD even when InitialCWD
		// starts empty (e.g., parent Agent never Cd'd before spawning SubAgent).
		cwd := cfg.InitialCWD
		if cwd != "" && cfg.Sandbox != nil && cfg.Sandbox.Name() != "none" && cfg.WorkspaceRoot != "" {
			sandboxWS := cfg.Sandbox.Workspace(cfg.OriginUserID)
			if sandboxWS != "" && strings.HasPrefix(cwd, cfg.WorkspaceRoot) {
				cwd = sandboxWS + cwd[len(cfg.WorkspaceRoot):]
			}
		}
		if cwd != "" {
			tc.CurrentDir = cwd
		}
		tc.SetCurrentDir = func(dir string) {
			cfg.InitialCWD = dir
		}
	}
	// Propagate group membership for cross-agent messaging
	if cfg.InitialGroupID != "" {
		tc.GroupID = cfg.InitialGroupID
		tc.GroupMembers = cfg.InitialGroupMembers
	}

	// Inject TUI/Config callbacks
	// TUI control: from Agent callback (CLI local mode) or remote WS (CLI remote mode)
	if cfg.TUICtrlFn != nil {
		tc.TUIControl = cfg.TUICtrlFn
	} else if cfg.RemoteTUICtrlFn != nil {
		tc.TUIControl = cfg.RemoteTUICtrlFn
	} else {
		log.WithFields(log.Fields{
			"channel":   cfg.Channel,
			"chat_id":   cfg.ChatID,
			"hasTUI":    cfg.TUICtrlFn != nil,
			"hasRemote": cfg.RemoteTUICtrlFn != nil,
		}).Debug("buildToolContext: no TUI control callback available")
	}

	// Inject reload callbacks for plugins and hooks (used by tui_control reload actions)
	if cfg.PluginManager != nil {
		pm := cfg.PluginManager
		tc.PluginReloader = func() error {
			return pm.ReloadAll(context.Background())
		}
	}
	if cfg.HookManager != nil {
		hm := cfg.HookManager
		tc.HooksReloader = hm.ReloadConfig
	}
	// Config read/write: routes to correct backend.
	// All user-system access goes through UserContext — no direct SettingsSvc/LLMFactory.
	uc := UserContextFromContext(ctx)
	if uc != nil && uc.SettingsSvc != nil {
		svc := uc.SettingsSvc
		tc.ConfigGet = func(key string) (string, error) {
			// Subscription-scoped keys: read from active subscription
			if channel.IsSubscriptionScopedSettingKey(key) {
				if cfg.GetActiveSubFieldFn != nil {
					if v, err := cfg.GetActiveSubFieldFn(key); err == nil && v != "" {
						return v, nil
					}
				}
				return "", nil
			}
			// SourceConfigJSON / SourceLLMConfig: read from config.json
			if def, ok := channel.GetSettingDef(key); ok {
				if def.Source == channel.SourceConfigJSON || def.Source == channel.SourceLLMConfig {
					return channel.ConfigValueBySource(key, def.Source), nil
				}
			}
			// SourceUserDB: read from user_settings DB.
			// Cross-channel keys (tavily_api_key) live in ONE canonical row so a
			// value saved from the Web settings tab is visible to CLI/Feishu
			// sessions too (otherwise the key is silently invisible outside the
			// channel that saved it).
			chName, sender := settingStorageKey(key, cfg.Channel, cfg.OriginUserID)
			vals, err := svc.GetSettings(chName, sender)
			if err == nil {
				if v, ok := vals[key]; ok && v != "" {
					return v, nil
				}
			}
			// Fallback: config.json for user-scoped keys with global defaults
			if cfgVal := channel.ConfigValueBySource(key, channel.SourceConfigJSON); cfgVal != "" {
				return cfgVal, nil
			}
			return "", nil
		}
		tc.ConfigSet = func(key, value string) (string, error) {
			// Subscription-scoped keys: write to active subscription via subscription manager
			if channel.IsSubscriptionScopedSettingKey(key) {
				if cfg.UpdateActiveSubFn == nil {
					return "", fmt.Errorf("config: subscription manager not available")
				}
				return cfg.UpdateActiveSubFn(key, value)
			}
			// All other keys: write to user_settings DB (canonical channel for
			// cross-channel keys — must match the read path above).
			chName, sender := settingStorageKey(key, cfg.Channel, cfg.OriginUserID)
			vals, err := svc.GetSettings(chName, sender)
			if err != nil {
				return "", err
			}
			oldVal := vals[key]
			if err := svc.SetSetting(chName, sender, key, value); err != nil {
				return "", err
			}
			return oldVal, nil
		}
	}
	// Chat rename: from ChatRenameFn (injected from CLI/server layer)
	tc.ChatRename = func(newName string) (string, error) {
		if cfg.ChatRenameFn == nil {
			return "", fmt.Errorf("chat rename not available")
		}
		return cfg.ChatRenameFn(cfg.ChatID, newName)
	}
	// Config list: from AllSettingDefs (always available, no RPC needed)
	tc.ConfigList = func() []tools.ConfigListItem {
		items := channel.AllConfigItemsForAI()
		// Only override SourceUserDB items with SettingsSvc values.
		// SourceConfigJSON and SourceLLMConfig values come from config.json
		// (set by configValueBySource) and must not be overwritten by stale DB data.
		// For SourceUserDB items without a DB value, try config.json as fallback.
		if uc != nil && uc.SettingsSvc != nil {
			vals, err := uc.SettingsSvc.GetSettings(cfg.Channel, cfg.OriginUserID)
			if err == nil {
				for i := range items {
					if items[i].Source == "user_db" {
						itemVals := vals
						// Cross-channel keys live in one canonical row; read that
						// row instead of the caller-channel map so the AI sees the
						// same value as every other channel.
						if canonical := channel.CanonicalChannelForSetting(items[i].Key); canonical != "" {
							if cv, cerr := uc.SettingsSvc.GetSettings(canonical, canonicalSettingsSender); cerr == nil {
								itemVals = cv
							}
						}
						if v, ok := itemVals[items[i].Key]; ok && v != "" {
							items[i].CurrentVal = channel.MaskConfigItemValue(items[i].Sensitive, v)
						} else if items[i].CurrentVal == "" {
							// Fallback: try config.json top-level key (e.g. tavily_api_key)
							if cfgVal := channel.ConfigValueBySource(items[i].Key, channel.SourceConfigJSON); cfgVal != "" {
								items[i].CurrentVal = channel.MaskConfigItemValue(items[i].Sensitive, cfgVal)
							}
						}
					}
				}
			}
		}
		return items
	}
	// Admin check: determines if user can modify global-scoped settings and
	// management tools (subscription/runner/MCP actions). Precomputed in
	// buildMainRunConfig via Agent.isAdminSender — trusted channels (cli/web
	// login) are always admin; feishu/qq senders only when allowlisted.
	tc.OriginUserIsAdmin = cfg.OriginUserIsAdmin
	tc.IsGlobalKey = channel.IsGlobalScopedSettingKey

	// Inject subscription listing
	tc.ListSubscriptions = func() []tools.SubscriptionInfo {
		if cfg.ListLLMSubs != nil {
			return cfg.ListLLMSubs(cfg.Channel, cfg.OriginUserID)
		}
		return nil
	}

	// Inject LLM model & subscription management closures (for config tool).
	// All access goes through UserContext — never directly to a.userSys.llmFactory.
	if uc != nil {
		// ── Model management ──
		tc.SelectModelFn = func(subID, model string) error {
			return uc.SelectModel(cfg.ChatID, subID, model)
		}
		tc.GetActiveModelFn = func() (string, string, error) {
			sub, model, err := uc.ResolveActiveSub(cfg.ChatID)
			if err != nil {
				return "", "", fmt.Errorf("no active subscription: %w", err)
			}
			if sub == nil {
				return "", "", fmt.Errorf("no active subscription for this session")
			}
			return sub.ID, model, nil
		}
		tc.ListModelsFn = func() []tools.ModelInfo {
			entries := uc.ListModels()
			result := make([]tools.ModelInfo, 0, len(entries))
			for _, e := range entries {
				result = append(result, tools.ModelInfo{
					SubID: e.SubID, SubName: e.SubName,
					Model: e.Model, Status: e.Status,
				})
			}
			return result
		}
		tc.RefreshModelsFn = func() []tools.ModelInfo {
			entries, _ := uc.RefreshModels()
			result := make([]tools.ModelInfo, 0, len(entries))
			for _, e := range entries {
				result = append(result, tools.ModelInfo{
					SubID: e.SubID, SubName: e.SubName,
					Model: e.Model, Status: e.Status,
				})
			}
			return result
		}
		// ── Per-model config & subscription CRUD ──
		if uc.SubSvc != nil {
			svc := uc.SubSvc

			tc.SetModelContextFn = func(subID, model string, maxContext int) error {
				if err := svc.SetModelMaxContext(subID, model, maxContext); err != nil {
					return err
				}
				uc.InvalidateLLM()
				return nil
			}
			tc.SetModelOutputFn = func(subID, model string, maxOutput int) error {
				if err := svc.SetModelMaxOutput(subID, model, maxOutput); err != nil {
					return err
				}
				uc.InvalidateLLM()
				return nil
			}
			tc.SetModelEnabledFn = func(subID, model string, enabled bool) error {
				if err := svc.SetModelEnabled(subID, model, enabled); err != nil {
					return err
				}
				uc.InvalidateLLM()
				return nil
			}
			tc.UpsertModelFn = func(subID, model string, maxContext, maxOutput int, apiType string) error {
				if err := svc.UpsertModel(subID, model, maxContext, maxOutput, "", apiType); err != nil {
					return err
				}
				uc.InvalidateLLM()
				return nil
			}
			tc.RemoveModelFn = func(subID, model string) error {
				if err := svc.RemoveModel(subID, model); err != nil {
					return err
				}
				uc.InvalidateLLM()
				return nil
			}
			tc.AddSubscriptionFn = func(params tools.SubscriptionCreateParams) (string, error) {
				sub := &common.LLMSubscription{
					Name:            params.Name,
					Provider:        params.Provider,
					BaseURL:         params.BaseURL,
					APIKey:          params.APIKey,
					Model:           params.Model,
					MaxOutputTokens: params.MaxOutputTokens,
					SenderID:        cfg.OriginUserID,
					IsDefault:       params.IsDefault,
				}
				if err := svc.Add(sub); err != nil {
					return "", err
				}
				uc.InvalidateLLM()
				return sub.ID, nil
			}
			tc.RemoveSubscriptionFn = func(subID string) error {
				if err := svc.Remove(subID); err != nil {
					return err
				}
				uc.InvalidateLLM()
				return nil
			}
			tc.UpdateSubscriptionFieldsFn = func(subID string, params tools.SubscriptionUpdateParams) error {
				// Get→modify→Update pattern preserves credentials (reads real DB values).
				sub, err := svc.Get(subID)
				if err != nil {
					return fmt.Errorf("subscription not found: %w", err)
				}
				if params.Name != "" {
					sub.Name = params.Name
				}
				if params.Provider != "" {
					sub.Provider = params.Provider
				}
				if params.BaseURL != "" {
					sub.BaseURL = params.BaseURL
				}
				if params.APIKey != "" {
					sub.APIKey = params.APIKey
				}
				if params.Model != "" {
					sub.Model = params.Model
				}
				if params.MaxOutputTokens > 0 {
					sub.MaxOutputTokens = params.MaxOutputTokens
				}
				if err := svc.Update(sub); err != nil {
					return err
				}
				uc.InvalidateLLM()
				return nil
			}
			tc.SetDefaultSubscriptionFn = func(subID string) error {
				if err := svc.SetDefault(subID); err != nil {
					return err
				}
				uc.InvalidateLLM()
				return nil
			}
			tc.SetSubscriptionEnabledFn = func(subID string, enabled bool) error {
				if err := svc.SetSubscriptionEnabled(subID, enabled); err != nil {
					return err
				}
				uc.InvalidateLLM()
				return nil
			}
			tc.RenameSubscriptionFn = func(subID, name string) error {
				if err := svc.Rename(subID, name); err != nil {
					return err
				}
				uc.InvalidateLLM()
				return nil
			}
		}
	}

	// Inject runner CRUD callbacks (for config tool).
	// Runner management requires a database — if not configured, callbacks return errors.
	if store := tools.GetRunnerStore(); store != nil {
		tc.RunnerCreate = func(name, mode, dockerImage, workspace, llmProvider, llmAPIKey, llmModel, llmBaseURL string) (string, error) {
			llm := tools.RunnerLLMSettings{
				Provider: llmProvider,
				APIKey:   llmAPIKey,
				Model:    llmModel,
				BaseURL:  llmBaseURL,
			}
			// Ensure remote sandbox is listening before creating a runner
			sb := tools.GetSandbox()
			if router, ok := sb.(*tools.SandboxRouter); ok {
				router.EnsureRemote()
			}
			token, err := store.Create(name, mode, dockerImage, workspace, llm)
			return token, err
		}
		tc.RunnerList = func() ([]tools.RunnerInfo, error) {
			runners, err := store.List()
			if err != nil {
				return nil, err
			}
			tools.PopulateRunnerOnlineStatus(runners)
			return runners, nil
		}
		tc.RunnerDelete = func(name string) error {
			return store.Delete(name)
		}
		tc.RunnerRename = func(oldName, newName string) error {
			return store.Rename(oldName, newName)
		}
	}

	return tc
}

// CallChain 调用链上下文，用于追踪 Agent 间调用关系和防止递归。
type CallChain struct {
	Chain []string // 调用链: ["main", "main/code-reviewer"]
}

// DefaultMaxSubAgentDepth 默认 SubAgent 最大嵌套**层数**。
//
// 语义：main → sub1 → sub2 → … 最多 maxDepth 层 SubAgent。调用链长度 = 层数 + 1
// （chain[0] 是发起方 "main" 自己），所以判断式是 `len(chain) > maxDepth`。
//
// ⚠️ **只校验深度，不校验角色重复**（用户决策 2026-09-16）：
// 主 agent 派 explore、该 explore 再派一个（不同 instance 的）explore 是合法用法，
// 不是循环调用。旧实现额外做了 "same role already in chain" 判定，把
// `main → explore → explore` 误判成环并直接拒绝（现场报错：
// `interactive spawn failed: circular SubAgent call: role "explore" already in chain [main main/explore]`）。
// 真正的自递归（A→A→A…）由深度上限兜住 —— 不需要角色判定，删除后行为更符合直觉。
const DefaultMaxSubAgentDepth = 5

type callChainKey struct{}

// CallChainFromContext 从 context 中提取调用链。
func CallChainFromContext(ctx context.Context) *CallChain {
	if cc, ok := ctx.Value(callChainKey{}).(*CallChain); ok {
		return cc
	}
	return &CallChain{Chain: []string{"main"}}
}

// WithCallChain 将调用链注入 context。
func WithCallChain(ctx context.Context, cc *CallChain) context.Context {
	return context.WithValue(ctx, callChainKey{}, cc)
}

// CanSpawn 检查是否可以创建指定角色的 SubAgent。
// 返回 nil 表示可以，返回 error 表示不可以（仅深度超限）。
// maxDepth 为最大允许嵌套层数，如果 <= 0 则使用默认值 DefaultMaxSubAgentDepth。
//
// 注意：targetRole 不参与判定（见 DefaultMaxSubAgentDepth 的说明 —— 同角色嵌套
// 是合法用法，不是循环调用）。
func (cc *CallChain) CanSpawn(targetRole string, maxDepth int) error {
	_ = targetRole // 角色不参与判定（保留参数以稳定调用方签名）
	if maxDepth <= 0 {
		maxDepth = DefaultMaxSubAgentDepth
	}
	if len(cc.Chain) > maxDepth {
		return fmt.Errorf("max SubAgent depth %d reached (chain: %v)", maxDepth, cc.Chain)
	}
	return nil
}

// Spawn 创建新的调用链（追加目标角色）。
func (cc *CallChain) Spawn(targetRole string) *CallChain {
	currentID := cc.Chain[len(cc.Chain)-1]
	newChain := make([]string, len(cc.Chain)+1)
	copy(newChain, cc.Chain)
	newChain[len(cc.Chain)] = currentID + "/" + targetRole
	return &CallChain{Chain: newChain}
}

// Depth 返回当前调用深度。
func (cc *CallChain) Depth() int {
	return len(cc.Chain)
}

// Current 返回当前 Agent ID。
func (cc *CallChain) Current() string {
	if len(cc.Chain) == 0 {
		return "main"
	}
	return cc.Chain[len(cc.Chain)-1]
}
