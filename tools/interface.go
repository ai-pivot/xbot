package tools

import (
	"context"
	"time"

	"xbot/bus"
	"xbot/llm"
	"xbot/memory"
	"xbot/storage"
	"xbot/storage/vectordb"
)

// SessionMCPManagerProvider 会话 MCP 管理器提供者接口
type SessionMCPManagerProvider interface {
	GetSessionMCPManager(sessionKey string) *SessionMCPManager
}

// InteractiveSendRequest carries all routing, delivery, and optional reply-wait
// options when targeting an interactive sub-agent session.
type InteractiveSendRequest struct {
	Caller        CallerScope
	TargetAddr    string
	SenderID      string
	Content       string
	CorrelationID string
	WaitReply     bool
	Timeout       time.Duration
}

// ToolContext 工具执行上下文
type ToolContext struct {
	Ctx                     context.Context // 可取消的上下文，用于响应 stop 信号
	WorkingDir              string          // Agent 的工作目录
	WorkspaceRoot           string          // 当前用户可读写工作区根目录（宿主机路径）
	ReadOnlyRoots           []string        // 当前用户额外可读目录（只读）
	SandboxReadOnlyRoots    []string        // 当前用户额外可读目录（sandbox 路径，预转换）
	SkillsDirs              []string        // 全局 skill 目录列表（宿主机路径，同步源）
	AgentsDir               string
	MCPConfigPath           string                                                                     // 当前用户 MCP 配置路径
	GlobalMCPConfigPath     string                                                                     // 全局 MCP 配置路径（只读）
	SandboxEnabled          bool                                                                       // 是否启用命令沙箱
	PreferredSandbox        string                                                                     // 沙箱优先级（docker 优先）
	Sandbox                 Sandbox                                                                    // V4 新增：统一 Sandbox 接口实例
	AgentID                 string                                                                     // 当前 Agent 的 ID
	Manager                 SubAgentManager                                                            // Agent 管理器引用（用于创建 SubAgent）
	DataDir                 string                                                                     // 数据持久化目录
	Channel                 string                                                                     // 当前消息来源渠道
	ChatID                  string                                                                     // 当前消息来源会话
	SenderID                string                                                                     // 直接调用者 ID（SubAgent 场景下为父 Agent ID，主 Agent 场景下等于 OriginUserID）
	CallerSessionKey        string                                                                     // 发起本 Run 的会话物理 key（interactive=interactiveKey；主会话为空）
	OriginUserID            string                                                                     // 原始用户 ID（始终为终端用户，用于 LLM 配置、工作区路径等需要原始用户的场景）
	SenderName              string                                                                     // 当前消息发送者姓名
	UserID                  int64                                                                      // Canonical user ID (from IdentityResolver, 0 in standalone mode)
	Role                    string                                                                     // User role ("admin" | "user", from IdentityResolver)
	SendFunc                func(channel, chatID, content string, metadata ...map[string]string) error // 向 IM 渠道发送消息（不经过 Agent），返回错误
	InjectInbound           func(channel, chatID, senderID, content string)                            // 注入入站消息，触发 Agent 完整处理循环
	Registry                *Registry                                                                  // 工具注册表引用（用于动态注册工具）
	ContextEditHandler      ContextEditHandler                                                         // 当前 Run 的上下文编辑器
	InvalidateAllSessionMCP func()                                                                     // 使所有会话的 MCP 连接失效

	// Letta memory fields (nil when memory provider is not letta)
	TenantID        int64                        // 当前租户 ID
	CoreMemory      storage.MemoryStore          // 核心记忆存储（后端无关接口）
	ArchivalMemory  *vectordb.ArchivalService    // 归档记忆存储（chromem-go 向量数据库）
	MemorySvc       storage.MemoryStore          // 事件历史存储（用于 rethink 日志）
	RecallTimeRange vectordb.RecallTimeRangeFunc // 时间范围会话历史搜索
	ToolIndexer     memory.ToolIndexer           // 工具索引服务（Letta 模式下可用）

	// MemoryProvider is the generic memory provider instance.
	// Tools access provider-specific methods via type assertion:
	//   xm, ok := ctx.MemoryProvider.(*xbotmemory.XbotMemory)
	// This eliminates the need for provider-specific fields — adding a new
	// provider requires zero changes to ToolContext/engine code.
	MemoryProvider memory.MemoryProvider

	// SessionKey is the authoritative session key (may differ from
	// Channel:ChatID when physicalChannel overrides it). Used by TodoManager
	// and other session-scoped state to match notifyProgress's sessionKey.
	SessionKey string
	// RootSessionKey 顶层 Agent 的 session key。
	// SubAgent 场景下指向主 Agent 的 session（offload 文件存放在该 session 目录下），
	// 主 Agent 场景下为空（与 SessionKey 相同）。
	RootSessionKey string

	// PWD 工具优化：当前工作目录（可变，从 session 读取）
	CurrentDir    string           // 当前工作目录（优先级高于 WorkspaceRoot）
	SetCurrentDir func(dir string) // 更新 session 中的 cwd
	// PeerMessageFn sends a peer-to-peer message to another CLI session.
	// If target is busy: injects as fake tool result in current iteration.
	// If target is idle: injects as user message to start a new turn.
	// Returns a delivery status string.
	PeerMessageFn func(targetSessionKey, message string) string

	// Stream indicates whether the parent Agent is using streaming LLM calls.
	// SubAgents inherit this from the parent to ensure consistent behavior.
	Stream bool

	// Metadata holds ephemeral key-value pairs passed between tool and adapter layers.
	// Used e.g. to propagate background=true from SubAgent tool to spawn adapter.
	Metadata map[string]string

	// BgTaskManager 后台任务管理器（nil = 不支持后台任务）
	BgTaskManager *BackgroundTaskManager
	// SessionKey for task scoping (set by engine, not via RunConfig)
	BgSessionKey string
	// ToolCallID is the LLM tool_call id of the call currently being executed.
	// Set by the engine's tool executor per call; used by the foreground shell
	// promote-to-background registry to correlate a running tool with the
	// server-side execution handle (see tools/shell_promote.go).
	ToolCallID string
	// MessageSender allows sending messages to any Channel via Dispatcher.
	MessageSender bus.MessageSender
	// InteractiveSendReviveFn resolves/revives a persisted interactive sub-agent
	// session inside caller's session tree and delivers the message (and awaits
	// reply when WaitReply=true). Returns handled=false when not registered in
	// interactive registry so callers can fall through to Dispatcher.
	InteractiveSendReviveFn func(ctx context.Context, req InteractiveSendRequest) (handled bool, reply string, err error)
	// RegisterAgentChannel registers an AgentChannel in the Dispatcher.
	// Called by CreateChat/SubAgent after spawning a SubAgent.
	RegisterAgentChannel func(name string, runFn bus.RunFn) error
	// UnregisterAgentChannel removes an AgentChannel from the Dispatcher.
	// Called on unload/cleanup.
	UnregisterAgentChannel func(name string)

	// GroupID is set when this agent is a member of a virtual group (via CreateChat group).
	// It constrains SendMessage: agents can only message other members of the same group.
	GroupID string
	// GroupMembers lists all agent addresses in this agent's group (for system prompt injection).
	GroupMembers []string

	// TUIControl triggers TUI operations from tool goroutines (CLI channel only).
	// Returns result map and error. Actions: "switch", "close", "layout", "theme".
	TUIControl func(action string, params map[string]string) (map[string]string, error)

	// PluginReloader reloads all plugins. Returns error on failure.
	PluginReloader func() error
	// HooksReloader reloads hooks configuration. Returns error on failure.
	HooksReloader func() error

	// ConfigGet reads a configuration value by key (for config tool).
	ConfigGet func(key string) (string, error)

	// ConfigSet writes a configuration value and returns the previous value (for config tool).
	// The implementation routes to the correct backend based on SettingDef.Source:
	//   SourceUserDB        → user_settings DB (via SettingsSvc)
	//   SourceConfigJSON    → config.json (via SaveToFile)
	// Subscription-scoped keys (llm_model, max_output_tokens, etc.) are written via
	// the subscription manager to the user_llm_subscriptions DB.
	ConfigSet func(key, value string) (string, error)

	// ChatRename renames the current chat session (for config tool's session_name key).
	// Takes the new name, returns the old name.
	ChatRename func(newName string) (oldName string, err error)

	// ConfigList returns all known configuration items with AI metadata.
	// Injected from AllSettingDefs via buildToolContext.
	ConfigList func() []ConfigListItem

	// IsGlobalKey returns true if the setting key is global-scoped (shared config, admin-only).
	IsGlobalKey func(key string) bool

	// ListSubscriptions returns all LLM subscriptions for the current user.
	ListSubscriptions func() []SubscriptionInfo

	// ── LLM Model Management (for config tool) ──

	// SelectModel switches the current session's model (per-session, not user-level).
	SelectModelFn func(subID, model string) error

	// ListModels returns all available models across all subscriptions.
	ListModelsFn func() []ModelInfo

	// RefreshModels live-fetches /models from all enabled subscriptions.
	RefreshModelsFn func() []ModelInfo

	// GetActiveModel returns the current session's (subID, model).
	GetActiveModelFn func() (subID, model string, err error)

	// ── Per-Model Config (for config tool) ──

	// SetModelContext sets max_context for a specific (subID, model) pair.
	SetModelContextFn func(subID, model string, maxContext int) error

	// SetModelOutput sets max_output_tokens for a specific (subID, model) pair.
	SetModelOutputFn func(subID, model string, maxOutput int) error

	// SetModelEnabled enables/disables a specific model.
	SetModelEnabledFn func(subID, model string, enabled bool) error

	// UpsertModel registers a new model or updates its per-model config.
	UpsertModelFn func(subID, model string, maxContext, maxOutput int, apiType string) error

	// RemoveModel permanently deletes a model from subscription_models.
	RemoveModelFn func(subID, model string) error

	// ── Subscription CRUD (for config tool) ──

	// AddSubscription creates a new LLM subscription and returns its ID.
	AddSubscriptionFn func(params SubscriptionCreateParams) (string, error)

	// RemoveSubscription deletes a subscription by ID.
	RemoveSubscriptionFn func(subID string) error

	// UpdateSubscriptionFields updates specific fields on an existing subscription.
	// Only non-empty fields are updated; credentials are preserved (Get→modify→Update).
	UpdateSubscriptionFieldsFn func(subID string, params SubscriptionUpdateParams) error

	// SetDefaultSubscription sets the user-level default subscription.
	SetDefaultSubscriptionFn func(subID string) error

	// SetSubscriptionEnabled enables/disables a subscription.
	SetSubscriptionEnabledFn func(subID string, enabled bool) error

	// RenameSubscription renames a subscription.
	RenameSubscriptionFn func(subID, name string) error

	// ── Runner CRUD (for config tool) ──

	// RunnerCreate creates a new runner and returns the token.
	RunnerCreate func(name, mode, dockerImage, workspace, llmProvider, llmAPIKey, llmModel, llmBaseURL string) (token string, err error)

	// RunnerList returns all runners for the current user.
	RunnerList func() ([]RunnerInfo, error)

	// RunnerDelete deletes a runner by name.
	RunnerDelete func(name string) error

	// RunnerRename renames a runner.
	RunnerRename func(oldName, newName string) error

	// OriginUserIsAdmin is true when the end user has admin privileges.
	// Global-scoped settings should only be modified when this is true.
	OriginUserIsAdmin bool

	// AgentDepth 是调用方在 agent 调用链中的深度：
	//   0 = 主会话自身（用户直接对话的那个 agent）
	//   1 = 最上级 agent（由主会话直接 spawn 的子代理，如 court.shoufu）
	//  >=2 = 更深的子代理（孙级及以下）
	// 由 agent 侧的 buildToolContext 从 CallChainFromContext 注入（tools 不能 import
	// agent，否则成环）。SendMessage(to="user") 用它做权限判定。
	AgentDepth int
}

// ConfigListItem is a single configuration entry returned by config tool's "list" action.
type ConfigListItem struct {
	Key         string `json:"key"`
	Description string `json:"description"`
	Permission  string `json:"permission"`
	Scope       string `json:"scope"`
	ValidValues string `json:"valid_values,omitempty"`
	DefaultVal  string `json:"default_value,omitempty"`
	CurrentVal  string `json:"current_value,omitempty"`
	Sensitive   bool   `json:"sensitive,omitempty"`
	Source      string `json:"source,omitempty"` // "user_db" | "config_json" | "llm_config"
}

// SubscriptionInfo is a single LLM subscription entry.
type SubscriptionInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	IsDefault bool   `json:"is_default"`
}

// ModelInfo describes a selectable model for the config tool.
type ModelInfo struct {
	SubID   string `json:"sub_id"`
	SubName string `json:"sub_name"`
	Model   string `json:"model"`
	Status  string `json:"status"` // normal | offline | disabled
}

// SubscriptionCreateParams holds fields for creating a new subscription.
type SubscriptionCreateParams struct {
	Name            string `json:"name"`
	Provider        string `json:"provider"`
	BaseURL         string `json:"base_url"`
	APIKey          string `json:"api_key"`
	Model           string `json:"model"`
	MaxOutputTokens int    `json:"max_output_tokens"`
	IsDefault       bool   `json:"is_default"`
}

// SubscriptionUpdateParams holds fields for updating a subscription.
// Only non-empty/non-zero fields are updated.
type SubscriptionUpdateParams struct {
	Name            string `json:"name"`
	Provider        string `json:"provider"`
	BaseURL         string `json:"base_url"`
	APIKey          string `json:"api_key"`
	Model           string `json:"model"`
	MaxOutputTokens int    `json:"max_output_tokens"`
}

// SubAgentManager SubAgent 管理接口，避免循环依赖
type SubAgentManager interface {
	// RunSubAgent 创建并运行一个 SubAgent，返回最终响应文本
	// allowedTools 为工具白名单，为空时使用所有工具（除 SubAgent）
	// caps 声明 SubAgent 可获得的能力（memory、send_message 等）
	// model 为可选的模型覆盖，为空时继承主 Agent 模型
	// instance 为实例 ID，用于区分同 role 的不同 SubAgent（进度树显示）
	RunSubAgent(parentCtx *ToolContext, task string, systemPrompt string, allowedTools []string, caps SubAgentCapabilities, roleName, instance, model string) (string, error)
}

// --- Tool Registry ---

// ToolResult 工具执行结果
type ToolResult struct {
	Summary       string `json:"summary,omitempty"` // 精简结果，log用
	Detail        string `json:"detail,omitempty"`  // 详细内容
	Tips          string `json:"tips,omitempty"`    // 操作指引，帮助 LLM 理解下一步操作
	WaitingUser   bool   `json:"-"`                 // 控制字段：是否等待用户响应（不进入 LLM 上下文）
	StopAfterTool bool   `json:"-"`                 // 控制字段：本轮工具结果落库后立即安全停步（如 AskUser），防止模型继续执行高危工具
	IsError       bool   `json:"-"`                 // 控制字段：工具本身执行成功但底层操作失败（如 shell 非零退出码），影响进度图标
	// CompactRequested: control field — the compact_context tool sets this so the
	// engine triggers a context compression before the next LLM call (same path
	// as maybeCompress's threshold trigger, but agent-initiated: the model judged
	// the context too large / a phase completed and wants the handover now).
	// Registered ONLY when config agent.allow_self_compact is enabled.
	CompactRequested bool              `json:"-"`
	Metadata         map[string]string `json:"-"` // 额外元数据，传递到 OutboundMessage.Metadata
	// Images: multimodal image injections (view_image tool). The engine
	// appends them as a FOLLOW-UP USER MESSAGE carrying markdown references —
	// the only role multimodal content parts can ride on (OpenAI tool
	// messages are text-only). Refs resolve into base64 parts at
	// request-build time (llm.parseMultimodalContent) when the model's
	// vision switch is on; otherwise they degrade to text placeholders.
	Images []ImageInjection `json:"-"`
}

// ImageInjection is one image the engine appends to the conversation after a
// tool run. Ref is the STABLE reference (relative URL — "/api/files/viewimg/<uuid>"),
// never a data: URL (content stays ~100B; base64 is materialized per-request
// by the LLM layer). Label is the display/alt name.
type ImageInjection struct {
	Ref   string
	Label string
}

// NewResult 创建 Summary == Detail 的简单结果
func NewResult(content string) *ToolResult {
	return &ToolResult{Summary: content}
}

// NewErrorResult 创建表示底层操作失败的结果（如 shell 非零退出码）
// 区别于返回 error：工具本身执行成功（JSON 解析、沙箱启动等正常），但命令/操作失败
func NewErrorResult(content string) *ToolResult {
	return &ToolResult{Summary: content, IsError: true}
}

// NewResultWithUserResponse 创建结果并标记为等待用户响应
func NewResultWithUserResponse(summary string) *ToolResult {
	return &ToolResult{Summary: summary, WaitingUser: true}
}

// NewResultWithDetail 创建带详情的结果
func NewResultWithDetail(summary, detail string) *ToolResult {
	return &ToolResult{Summary: summary, Detail: detail}
}

// NewResultWithTips 创建带指引的结果
func NewResultWithTips(summary, tips string) *ToolResult {
	return &ToolResult{Summary: summary, Tips: tips}
}

func (r *ToolResult) WithDetail(detail string) *ToolResult {
	r.Detail = detail
	return r
}

func (r *ToolResult) WithTips(tips string) *ToolResult {
	r.Tips = tips
	return r
}

// Tool 工具接口
type Tool interface {
	llm.ToolDefinition
	Execute(ctx *ToolContext, input string) (*ToolResult, error)
}
