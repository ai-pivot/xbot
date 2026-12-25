package protocol

import "time"

// ToolCallSnapshot is a per-tool-call snapshot in progress events.
type ToolCallSnapshot struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Args    string `json:"args"`
	Status  string `json:"status"`
	Elapsed int64  `json:"elapsed"`
}

// TodoItem represents a TODO item for CLI display.
// No ID: the list is replaced wholesale on every todo_write and the array
// order IS the display order, so a per-item key carries no meaning.
type TodoItem struct {
	Text   string `json:"text"`
	Status string `json:"status"` // "pending" | "doing" | "done"
}

// GoalInfo carries the active goal state for a session.
// Included in ProgressEvent so the frontend can display/modify the goal.
type GoalInfo struct {
	Objective string `json:"objective"`         // the goal text ("" + Status=cleared is the explicit clear marker — survives the frontend's three-state goal parsing)
	Status    string `json:"status"`            // "active" | "completed" | "cleared"
	Summary   string `json:"summary,omitempty"` // set by set_goal_complete tool
}

// GoalStatusCleared is the wire-protocol clear marker: ClearGoal pushes
// GoalInfo{Objective: "", Status: cleared} because Goal=nil is invisible to
// the frontend (ProgressEvent.Goal has json:"goal,omitempty" — a nil goal
// drops the field entirely, indistinguishable from "event not carrying goal").
const GoalStatusCleared = "cleared"

// ToolProgress represents a single tool's execution progress.
type ToolProgress struct {
	Name      string `json:"name,omitempty"`
	Label     string `json:"label,omitempty"`
	Status    string `json:"status,omitempty"`
	Elapsed   int64  `json:"elapsed_ms,omitempty"`
	Iteration int    `json:"iteration,omitempty"`
	Summary   string `json:"summary,omitempty"`
	Detail    string `json:"detail,omitempty"`
	Args      string `json:"args,omitempty"`
	ToolHints string `json:"tool_hints,omitempty"`
	// DiffAdds / DiffDels carry compact +A -R line counts for edit/patch tools so
	// collapsed pills (including folded history turns where Detail/Args are stripped)
	// can show inline +N -M badges before expanding.
	DiffAdds  int       `json:"diff_adds,omitempty"`
	DiffDels  int       `json:"diff_dels,omitempty"`
	StartedAt time.Time `json:"started_at,omitempty"`
	// UIMode is the tool's UI capability mode (from UIDecl, e.g. "genui").
	// Populated by the engine from the tool's metadata so the frontend renders
	// the tool's output via the fancy GenUI runtime — metadata-driven, never
	// tool-name-driven (see docs/agent/genui-plugin-design.md §9).
	UIMode string `json:"ui_mode,omitempty"`
	// UILibs lists the global libraries the UI needs (echarts/three/motion).
	UILibs []string `json:"ui_libs,omitempty"`
	// UISurface declares a UI result's "top-level panel" presentation (fancy
	// header + collapsible + fullscreen). Mirrors tools.UISurface — duplicated
	// here because tools imports protocol (protocol must NOT import tools back,
	// or it would cycle). engine_wire copies tools.UIDecl.Surface into this.
	UISurface *UISurface `json:"ui_surface,omitempty"`
	// GenChars is the accumulated argument character count for generating tools
	// (Status="generating"). Populated from streaming tool call deltas — shows
	// real-time progress of argument generation (e.g. "42 chars").
	GenChars int `json:"gen_chars,omitempty"`
	// CallID is the LLM tool_call id (stable per-call identity). The engine
	// stamps it on ActiveTools entries so the frontend can correlate a running
	// tool card with server-side execution state (e.g. the promote-to-background
	// RPC targets the exact foreground shell by session + call id).
	CallID string `json:"call_id,omitempty"`
	// ProviderCallID is the id the model provider used for this tool call. It
	// is a FIELD, never an identity: CallID is assigned by the server before the
	// tool first appears anywhere (P2/P3′) and never changes — so the generating
	// entry (index-keyed, provider id not yet complete) and the executing entry
	// share one identity. Additive: old clients ignore it.
	ProviderCallID string `json:"provider_call_id,omitempty"`
}

// UISurface is the wire form of tools.UISurface (mirror to break the
// tools↔protocol import cycle). It declares that a UI result should render as a
// top-level panel: a title bar (summary title + collapse + fullscreen buttons)
// wrapping the content, default-open, manually collapsible and fullscreenable.
type UISurface struct {
	Kind        string `json:"kind,omitempty"`
	Title       string `json:"title,omitempty"`
	Collapsible bool   `json:"collapsible,omitempty"`
	Fullscreen  bool   `json:"fullscreen,omitempty"`
	DefaultOpen bool   `json:"default_open,omitempty"`
}

// SubAgentInfo represents a sub-agent's structured progress status.
type SubAgentInfo struct {
	Role       string         `json:"role"`
	Instance   string         `json:"instance,omitempty"`
	SessionKey string         `json:"session_key,omitempty"`
	Status     string         `json:"status"`
	Desc       string         `json:"desc,omitempty"`
	Children   []SubAgentInfo `json:"children,omitempty"`
	// Iteration 是 spawn 该 SubAgent 的主 Agent 迭代号。后台 SubAgent 跨迭代
	// 存活，前端按此字段把进度归属到原迭代渲染，而非最新迭代。
	Iteration int `json:"iteration,omitempty"`
}

// TokenUsage represents a token usage snapshot.
type TokenUsage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
	CacheHitTokens   int64 `json:"cache_hit_tokens,omitempty"`
	MaxOutputTokens  int64 `json:"max_output_tokens,omitempty"`
}

// AskUserQuestion represents a single question in the AskUser flow.
type AskUserQuestion struct {
	Question    string   `json:"question"`
	Options     []string `json:"options,omitempty"`
	MultiSelect bool     `json:"multi_select,omitempty"` // options may be multi-selected
	AllowOther  bool     `json:"allow_other,omitempty"`  // free-text "other" input allowed alongside options
}

// ProgressEvent is the comprehensive structured progress payload.
// It serves both as a per-iteration event and as the full progress snapshot.
// This is the single source of truth for all progress data across local CLI,
// remote CLI (WebSocket), and Web channel — no separate WsProgressPayload needed.
type ProgressEvent struct {
	// Basic iteration info
	Iteration   int                `json:"iteration"`
	Content     string             `json:"content,omitempty"`
	Reasoning   string             `json:"reasoning,omitempty"`
	ToolCalls   []ToolCallSnapshot `json:"tool_calls,omitempty"`
	ElapsedWall int64              `json:"elapsed_wall"`

	// Extended fields
	ChatID         string            `json:"chat_id,omitempty"`
	Seq            uint64            `json:"seq,omitempty"`
	Phase          string            `json:"phase,omitempty"`
	ActiveTools    []ToolProgress    `json:"active_tools,omitempty"`
	CompletedTools []ToolProgress    `json:"completed_tools,omitempty"`
	SubAgents      []SubAgentInfo    `json:"sub_agents,omitempty"`
	Todos          []TodoItem        `json:"todos"`
	Goal           *GoalInfo         `json:"goal,omitempty"`
	TokenUsage     *TokenUsage       `json:"token_usage,omitempty"`
	Questions      []AskUserQuestion `json:"questions,omitempty"`
	RequestID      string            `json:"request_id,omitempty"`
	StreamContent  string            `json:"stream_content,omitempty"`
	// StreamDelta carries the INCREMENTAL text since the last stream_content
	// event (bandwidth optimization: pushing the full cumulative text every
	// token is O(n²); delta pushes are O(n) with the iteration-end checkpoint
	// (StreamContent set) providing the alignment/repair point). Frontend
	// appends delta to its accumulated streamContent; when StreamContent is set
	// (checkpoint) it REPLACES the accumulated text. Stream-only field — must
	// NOT enter structured snapshots.
	StreamDelta            string `json:"stream_delta,omitempty"`
	ReasoningStreamContent string `json:"reasoning_stream_content,omitempty"`
	// ReasoningStreamDelta — same delta/checkpoint scheme as StreamDelta.
	ReasoningStreamDelta string `json:"reasoning_stream_delta,omitempty"`
	// GenUIContent carries streaming HTML from display_html tool arguments.
	// Stream-only field like StreamContent — must NOT enter structured snapshots.
	GenUIContent string `json:"genui_content,omitempty"`
	// Tools is the NORMALIZED single tool array (P3): the current iteration's
	// complete tool set, each entry carrying call_id + iteration + status.
	// Only tools of the iteration in Iteration are included — the server
	// filters, so clients no longer need to filter stale entries themselves.
	// Additive: ActiveTools/CompletedTools/StreamingTools are still sent
	// (dual-write) so existing web/mobile clients keep working unchanged.
	Tools []ToolProgress `json:"tools,omitempty"`
	// StreamingTools carries tool names detected during LLM streaming,
	// before arguments finish generating. Each entry has Status="generating".	// This is a stream-only field (like StreamContent) — it must NOT enter
	// snapshotIterationChange or any structured snapshot path.
	StreamingTools []ToolProgress `json:"streaming_tools,omitempty"`
	// StreamTokens carries incremental completion token count during LLM streaming.
	// Populated from Anthropic's message_delta usage events (OpenAI/DeepSeek only
	// provide usage at stream end). When >0, TUI displays token count instead of
	// char count for streaming progress.
	StreamTokens     int64               `json:"stream_tokens,omitempty"`
	StreamStats      *StreamStats        `json:"stream_stats,omitempty"`
	IterationHistory []ProgressEvent     `json:"iteration_history,omitempty"`
	Compactions      []HistoryCompaction `json:"compactions,omitempty"`
	HistoryCompacted bool                `json:"history_compacted,omitempty"`
	CWD              string              `json:"cwd,omitempty"`

	// ResyncRequired signals the client to reload from DB instead of consuming
	// a huge incremental iterationHistory. Set by GetActiveProgress when the
	// gap between the caller's from_iteration watermark and the server's
	// current iteration is too large (SSE gap / reconnect after long absence) —
	// transferring dozens of iterations is wasteful and error-prone; the DB is
	// authoritative and the client already knows how to reload (replay_gap).
	ResyncRequired bool `json:"resync_required,omitempty"`

	// TurnID uniquely identifies the agent turn that produced this event.
	// Assigned by chatProcessLoop (per-session monotonic counter) and carried
	// through RunConfig → StructuredProgress → every progress event. The
	// frontend uses TurnID to associate a user message with its assistant
	// response, eliminating arrival-order races (especially between
	// bg-notification-injected user messages and user-typed messages).
	TurnID               uint64                    `json:"turn_id,omitempty"`
	TurnStart            *TurnStartInfo            `json:"turn_start,omitempty"`            // only on turn_started events
	NotificationInjected *NotificationInjectedInfo `json:"notification_injected,omitempty"` // only on notification_injected events
	Notifications        []NotificationEnvelope    `json:"notifications,omitempty"`         // inline mid-turn notifications anchored to this iteration
	Retry                *RetryStatus              `json:"retry,omitempty"`                 // live LLM API retry state (attempt, reason, next retry countdown)

	// IterationRegionsBefore = 该快照（turn）**更早未下发**的展示区域数（0 = 已完整下发）。
	// 区域 = 前端渲染块（与 mergeToolRuns 同构，唯一规范见 channel/region_view.go）——
	// 折叠的工具组算 1 个区域。与 HistoryMessage.RegionsBefore 同义、同一条不变量：
	// 它是「可取回窗口」的**显式声明**（前端经 POST /api/regions 向更旧方向整段取回，
	// 段边界对齐区域 ⇒ 永不劈开工具组），**不是 gap** —— 窗口内迭代号连续无洞。
	// 只有折叠视图（Agent.GetActiveProgressFolded，REST 历史路径的 active_progress）
	// 会填该字段；GetActiveProgress 的既有调用面（SSE/CLI/RPC）恒为 0。
	// omitempty ⇒ 旧客户端忽略、未窗口化时 JSON 里不出现该键。
	IterationRegionsBefore int `json:"iteration_regions_before,omitempty"`

	// ToolsFolded = iteration_history 元素的工具详情载荷（summary/args/detail/
	// tool_hints）已按折叠视图省略（GenUI 工具豁免：ui_mode 非空 ⇒ 全量保留）。
	// 与 HistoryIteration.ToolsFolded **同义、同 JSON 键**（tools_folded）：前端
	// normalizeWebIteration（web/src/components/agent/normalize.ts:56）对历史行与
	// active_progress 两条链路共用一份解析 ⇒ 轻字段永不冒充「完整」（D3 条件①：
	// 折叠必须带标记，前端才知道要按 (turn_id, iteration) 拉详情）。
	// omitempty ⇒ 未折叠路径（CLI/SSE 的 live 元素）JSON 逐字节不变。
	ToolsFolded bool `json:"tools_folded,omitempty"`
}

// HistoryTurnOutline is a lightweight summary of one user turn for the chat
// scrubber / jump-to-turn outline (POST /api/history/outline).
type HistoryTurnOutline struct {
	Seq           int    `json:"seq"`
	TurnID        uint64 `json:"turn_id"`
	DBID          int64  `json:"db_id"`
	UserText      string `json:"user_text"`
	AssistantText string `json:"assistant_text,omitempty"`
	Timestamp     string `json:"timestamp"`
}

// StreamStats holds timing statistics for a single LLM streaming response.
// Mirrors llm.StreamStats — duplicated here to avoid circular import
// (protocol ← llm would create a cycle).
type StreamStats struct {
	TTFTMs        int64 `json:"ttft_ms,omitempty"`         // Time to first token (ms)
	TPOTMs        int64 `json:"tpot_ms,omitempty"`         // True TPOT (ms) — model generation rate
	SSEIntervalMs int64 `json:"sse_interval_ms,omitempty"` // SSE chunk interval (ms) — includes network latency
	TokensPerSec  int64 `json:"tokens_per_sec,omitempty"`  // Average generation speed (tokens/sec)
	TotalMs       int64 `json:"total_ms,omitempty"`        // Total stream duration (ms)
	Chunks        int64 `json:"chunks,omitempty"`          // Number of chunks received
}

// RetryStatus describes an in-flight LLM API retry backoff window so clients
// can render attempt progress and a live countdown until the next attempt.
type RetryStatus struct {
	Attempt     int    `json:"attempt"`         // 1-based failed attempt / current retry number (e.g. 1 = retrying #1 of MaxAttempts)
	MaxAttempts int    `json:"max_attempts"`    // maximum attempts configured
	Reason      string `json:"reason"`          // concise human summary (e.g. "429 限流", "连接超时")
	Error       string `json:"error,omitempty"` // detailed upstream error string
	DelayMS     int64  `json:"delay_ms"`        // backoff wait duration before next attempt (ms)
	RetryAtMS   int64  `json:"retry_at_ms"`     // unix epoch ms when next attempt is scheduled
}

// TurnStartInfo carries the user message that triggered a turn. Only set when
// Phase == "turn_started". This replaces the old InjectUserMessage side-channel:
// the notification user message is now delivered atomically with the TurnID
// through the unified progress stream.
type TurnStartInfo struct {
	Trigger      string                `json:"trigger"`              // "user" | "notification" | "resume"
	Content      string                `json:"content,omitempty"`    // user message text (for notification display)
	RequestID    string                `json:"request_id,omitempty"` // for user-typed: match optimistic message
	SenderName   string                `json:"sender_name,omitempty"`
	Notification *NotificationEnvelope `json:"notification,omitempty"` // structured notification payload when trigger=="notification"
}

func (ProgressEvent) EventType() string { return "progress" }
func (ProgressEvent) EventVersion() int { return 1 }

// HistoryIteration represents a completed iteration in history.
type HistoryIteration struct {
	Iteration     int                    `json:"iteration"`
	Content       string                 `json:"content,omitempty"`
	Reasoning     string                 `json:"reasoning,omitempty"`
	Tools         []ToolProgress         `json:"tools,omitempty"`
	Notifications []NotificationEnvelope `json:"notifications,omitempty"`
	ElapsedWall   int64                  `json:"elapsed_wall"`
	// Per-iteration LLM metrics (from iteration_history table — v57+).
	Tokens       int64 `json:"tokens,omitempty"`         // completion tokens this iteration
	TTFTMs       int64 `json:"ttft_ms,omitempty"`        // time to first token
	TokensPerSec int64 `json:"tokens_per_sec,omitempty"` // generation speed
	TotalMs      int64 `json:"total_ms,omitempty"`       // stream duration
	// ToolsFolded = 该迭代的工具详情载荷（summary/args/detail/tool_hints）已按折叠视图省略。
	// pill 轻字段（name/label/status/elapsed_ms/call_id/ui_mode/ui_libs/ui_surface/iteration）
	// 全部保留——默认渲染与现状像素级一致。浮层打开时经 POST /api/iteration_detail
	// 按 (turn_id, iteration) 拉取完整数据，前端 mergeIterations 同号覆盖、迭代号不变。
	// GenUI-only 迭代（所有工具 uiMode 非空）不瘦身、不打标。
	ToolsFolded bool `json:"tools_folded,omitempty"`
}

// HistoryToolCall preserves the raw assistant tool-call relation in the
// append-only history projection.
type HistoryToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// HistoryMessage represents a message in session history.
// ChangedFileStat is a compact per-file diff summary (path + line counts, zero
// diff body) carried on folded HistoryMessage responses so turn Review cards
// survive session switches and page reloads without bloating history payloads.
type ChangedFileStat struct {
	Path    string `json:"path"`
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
}

// TurnArtifactRef is a compact summary of a WriteArtifact deliverable published
// during a turn, carried on folded HistoryMessage responses so turn-bottom
// Artifact deliverable cards survive session switches and reloads.
type TurnArtifactRef struct {
	ID              string `json:"id,omitempty"`
	Slug            string `json:"slug,omitempty"`
	Title           string `json:"title,omitempty"`
	Summary         string `json:"summary,omitempty"`
	FileName        string `json:"file_name,omitempty"`
	Kind            string `json:"kind,omitempty"`
	Version         int    `json:"version,omitempty"`
	RequestFeedback bool   `json:"request_feedback,omitempty"`
}

type HistoryMessage struct {
	ID               int64              `json:"id,omitempty"`         // DB auto-increment id (stable history node)
	HistoryID        int64              `json:"history_id,omitempty"` // alias of ID for append-only rewind (kept for client compat)
	Role             string             `json:"role"`
	Content          string             `json:"content"`
	ReasoningContent string             `json:"reasoning_content,omitempty"`
	ToolCallID       string             `json:"tool_call_id,omitempty"`
	ToolName         string             `json:"tool_name,omitempty"`
	ToolArguments    string             `json:"tool_arguments,omitempty"`
	ToolCalls        []HistoryToolCall  `json:"tool_calls,omitempty"`
	Timestamp        time.Time          `json:"timestamp"`
	TurnID           uint64             `json:"turn_id,omitempty"`
	Iterations       []HistoryIteration `json:"iterations,omitempty"`
	// IterationsTruncated = how many EARLIER iterations of this turn were dropped
	// from Iterations to bound the payload size. A busy turn can hold 1,600+
	// iterations / ~3.6 MB (measured 2026-09-15) and the history response had no
	// cap, so load time grew linearly with the turn's iteration count. Only the
	// TAIL is sent; this counter lets the client render "更早的 N 个迭代" (and
	// lazy-load them) instead of the data silently disappearing.
	IterationsTruncated int `json:"iterations_truncated,omitempty"`
	// RegionsBefore = 该 turn 更早未下发的展示区域数（0 = 已完整下发）。
	// 区域 = 前端渲染块（与 mergeToolRuns 同构判定；折叠的工具组算 1 个）。
	// 这是「可取回窗口」的显式声明，绝不构成 gap：前端经 POST /api/regions
	// 向更旧方向整段取回（段边界对齐区域，永不劈开工具组）。
	RegionsBefore int `json:"regions_before,omitempty"`
	// ChangedFiles = 折叠历史视图的轻量文件改动汇总（仅 path + added/removed，零 diff 正文），
	// 让切会话/刷新后每轮底部的 "N files changed +A -R > [Review]" 卡片始终可见；
	// 点击 Review 时再经 GET /api/turn-diff 按需拉取完整 diff 与上下文。
	ChangedFiles []ChangedFileStat `json:"changed_files,omitempty"`
	// Artifacts = 折叠历史视图的轻量 Artifact 交付物汇总（仅元信息，零正文），
	// 让切会话/刷新后每轮底部的 Artifact 卡片始终可见并可一键打开分屏。
	Artifacts       []TurnArtifactRef     `json:"artifacts,omitempty"`
	RecordType      string                `json:"record_type,omitempty"`
	TargetHistoryID int64                 `json:"target_history_id,omitempty"`
	CompactedBy     int64                 `json:"compacted_by,omitempty"`
	Compression     *HistoryCompression   `json:"compression,omitempty"`
	DisplayOnly     bool                  `json:"display_only,omitempty"`
	Iteration       int                   `json:"iteration,omitempty"`
	IsNotification  bool                  `json:"is_notification,omitempty"`
	Notification    *NotificationEnvelope `json:"notification,omitempty"`
	// Standalone = 无 turn 的独立行（命令行 `!cmd` 的输入/输出）：前端跳过 bindTurnIDs
	// 绑定，改按 AnchorTurnID 插回"它发生的那一刻"（与实时渲染同一条 standalone 路径）。
	// 落库形态见 storage.HistoryRecordCommand（display_only=1 + record_type='command'，
	// 永不进 LLM 上下文）。
	Standalone bool `json:"standalone,omitempty"`
	// AnchorTurnID = 该 standalone 行所属的时间锚点：转换时"走到这一行时已知的最新 turn"。
	// 前端按 anchor+0.5 排序 ⇒ 落在该 turn 的所有行之后、下一个 turn 之前（0 = 无锚点，
	// 前端回落沉底 —— 绝不排到列表顶部）。
	AnchorTurnID uint64 `json:"anchor_turn_id,omitempty"`
	// Compactions = 该 turn **内部**发生过的上下文压缩点（压缩发生在迭代边界 ⇒
	// 渲染在迭代之间、与迭代同级，Cursor 式 "context summarized"）。为空 = 该 turn
	// 没有压缩。老数据（无结构化迭代、无法定位迭代位置）回落为独立的 standalone
	// 标记行（见 Standalone/AnchorTurnID）。
	Compactions []HistoryCompaction `json:"compactions,omitempty"`
	// TurnUser = 该 turn 的 user 行 —— **仅当**该 turn 只下发了尾部区域窗口
	// （`RegionsBefore > 0`）时，转换层把它**从消息流里摘出来**挂在这里。
	//
	// ⛔ 消息不连续零容忍（用户 2026-10-11）：接口层**绝不**把这条 user 行放进消息流
	// —— 否则任何「照着数组渲染」的消费者都会把它渲染在一个**尚未加载的缺口**上方
	// （`user msg → 跳 y 条 → iter`，被点名禁止的形态）。客户端在边缘把它还原成常规
	// user 行，是否渲染由「窗口未覆盖迭代 1 ⇒ 不渲染 user 行」的规则决定。
	// 全量视图（CLI/RPC，foldView=false）恒为 nil ⇒ 载荷逐字节不变（R5）。
	TurnUser *HistoryMessage `json:"turn_user,omitempty"`
}

// HistoryCompaction marks one context compaction that happened DURING a turn.
// The compaction is triggered before an LLM request (agent.maybeCompress), i.e.
// at an iteration boundary — so it renders inline between iterations, at the
// same level as an iteration, instead of as a between-turns row.
type HistoryCompaction struct {
	// AfterIteration = the compaction happened AFTER this iteration number of
	// the owning turn (0 = before the turn's first iteration).
	AfterIteration int `json:"after_iteration"`
	// Content = the "[Compacted context]\n\n<summary>" body (expandable in UI).
	Content string `json:"content,omitempty"`
	// Timestamp = when the compaction was recorded (compress record created_at).
	Timestamp time.Time `json:"timestamp,omitempty"`
}

// HistoryCompression describes the original DB nodes replaced by one
// append-only compression record. SourceHistoryIDs remain in the same history
// response so clients can expand them or rewind to an original user turn.
type HistoryCompression struct {
	StartHistoryID   int64   `json:"start_history_id,omitempty"`
	EndHistoryID     int64   `json:"end_history_id,omitempty"`
	SourceHistoryIDs []int64 `json:"source_history_ids,omitempty"`
}

// Subscription represents an LLM subscription for display/selection.
type Subscription struct {
	ID              string                    `json:"id"`
	Name            string                    `json:"name"`
	Provider        string                    `json:"provider"`
	BaseURL         string                    `json:"base_url"`
	APIKey          string                    `json:"api_key"`
	Model           string                    `json:"model"`
	MaxOutputTokens int                       `json:"max_output_tokens,omitempty"`
	MaxContext      int                       `json:"max_context,omitempty"` // subscription-level max context (0 = use default)
	ThinkingMode    string                    `json:"thinking_mode,omitempty"`
	APIType         string                    `json:"api_type,omitempty"` // "chat_completions" (default) | "responses"
	PerModelConfigs map[string]PerModelConfig `json:"per_model_configs,omitempty"`
	Active          bool                      `json:"active"`
	// Enabled is the subscription-level enabled flag (v40). A disabled subscription
	// stops contributing models to the picker; credentials are preserved. Populated
	// from user_llm_subscriptions.enabled by listSubscriptions/mergeSubscriptionModels.
	Enabled bool `json:"enabled,omitempty"`
}

// PerModelConfig stores per-model token overrides within a subscription.
type PerModelConfig struct {
	MaxOutputTokens int    `json:"max_output_tokens,omitempty"` // 0 = use subscription default
	MaxContext      int    `json:"max_context,omitempty"`       // 0 = use subscription default
	APIType         string `json:"api_type,omitempty"`          // "" = use subscription default
	// Enabled is a read-side projection of subscription_models.enabled, populated by
	// mergeSubscriptionModels so the UI can show/toggle per-model enabled state. It is
	// NOT authoritative on writes — enabled is managed by the set_model_enabled RPC.
	Enabled bool `json:"enabled,omitempty"`
	// Vision marks the model as accepting image (multimodal) input. Purely manual
	// configuration — NO built-in model-name whitelist; the operator enables it per
	// model in the model editor (web LLM console / CLI Ctrl+N E panel). When false
	// (default), image references in user messages degrade to text placeholders
	// instead of image content parts, so non-vision models never receive a 400.
	Vision bool `json:"vision,omitempty"`
	// VisionDetail is the OpenAI image_url.detail hint ("low" | "high" | "" = auto).
	// Applies to OpenAI-compatible vision requests; Anthropic ignores it.
	VisionDetail string `json:"vision_detail,omitempty"`
}

// ContextBreakdown describes how the active context window is distributed across
// semantic categories (normalized to the authoritative API prompt_tokens total).
type ContextBreakdown struct {
	System       int64 `json:"system"`
	User         int64 `json:"user"`
	Assistant    int64 `json:"assistant"`
	Thinking     int64 `json:"thinking"`
	Tools        int64 `json:"tools"`
	MessageCount int   `json:"message_count"`
}

// ContextUsage is the authoritative context snapshot for one session.
// UsagePercent is nil until the model API has returned an exact prompt token
// count. It is intentionally not capped at 100.
type ContextUsage struct {
	Available        bool              `json:"available"`
	PromptTokens     int64             `json:"prompt_tokens"`
	CompletionTokens int64             `json:"completion_tokens"`
	MaxContextTokens int               `json:"max_context_tokens"`
	UsagePercent     *float64          `json:"usage_percent"`
	Model            string            `json:"model"`
	SubscriptionID   string            `json:"subscription_id"`
	SubscriptionName string            `json:"subscription_name"`
	Breakdown        *ContextBreakdown `json:"breakdown,omitempty"`
	UpdatedAt        int64             `json:"updated_at,omitempty"`
}

// ModelEntry is a selectable model paired with the subscription that provides it.
// Used by the model picker (ListAllModelEntries) so the UI can show "订阅名 · 模型名"
// and disambiguate models served by different subscriptions. System-default models
// (not owned by any user subscription) carry empty SubID/SubName.
//
// The list is DB-driven: it unions sub.CachedModels (fetched) + sub.Model +
// subscription_models rows (manually added / param overrides). Status reflects
// per-(SubID,Model) availability:
//   - "normal": present in CachedModels (or it's sub.Model) and enabled → fetched & usable
//   - "offline": has a subscription_models record but NOT fetched, and enabled →
//     manually added; still selectable (anything not disabled is selectable)
//   - "disabled": subscription_models.enabled=0 → rendered greyed, not selectable;
//     press ctrl+e to re-enable
type ModelEntry struct {
	SubID   string `json:"sub_id,omitempty"`
	SubName string `json:"sub_name,omitempty"`
	Model   string `json:"model"`
	Status  string `json:"status"` // normal | offline | disabled
	// Vision marks the model's manual multimodal switch (subscription_models.
	// vision — NO built-in model-name whitelist). Purely informational for
	// pickers/badges; the LLM layer reads the same column at client build.
	Vision bool `json:"vision,omitempty"`
}

type OutboundEvent struct {
	Channel   string            `json:"channel"`
	ChatID    string            `json:"chat_id"`
	Content   string            `json:"content"`
	IsPartial bool              `json:"is_partial"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

func (OutboundEvent) EventType() string { return "outbound" }
func (OutboundEvent) EventVersion() int { return 1 }

type InjectUserEvent struct {
	ChatID  string `json:"chat_id"`
	Content string `json:"content"`
}

func (InjectUserEvent) EventType() string { return "inject_user" }
func (InjectUserEvent) EventVersion() int { return 1 }

type ConnStateEvent struct {
	State string `json:"state"`
}

func (ConnStateEvent) EventType() string { return "conn_state" }
func (ConnStateEvent) EventVersion() int { return 1 }

type ReconnectEvent struct{}

func (ReconnectEvent) EventType() string { return "reconnect" }
func (ReconnectEvent) EventVersion() int { return 1 }

type PluginWidgetEvent struct {
	ChatID string            `json:"chat_id"`
	Zones  map[string]string `json:"zones"`
}

func (PluginWidgetEvent) EventType() string { return "plugin_widget" }
func (PluginWidgetEvent) EventVersion() int { return 1 }

type TUIControlEvent struct {
	Action  string                                    `json:"action"`
	Params  map[string]string                         `json:"params"`
	Respond func(result map[string]string, err error) `json:"-"`
}

func (TUIControlEvent) EventType() string { return "tui_control" }
func (TUIControlEvent) EventVersion() int { return 1 }

type AskUserEvent struct {
	Channel   string `json:"channel"`
	ChatID    string `json:"chat_id"`
	Questions string `json:"questions"`
	RequestID string `json:"request_id,omitempty"`
}

func (AskUserEvent) EventType() string { return "ask_user" }
func (AskUserEvent) EventVersion() int { return 1 }

// AskUserResolvedEvent is emitted when an AskUser prompt stops being pending —
// answered, cancelled, rewound, or cleared. Clients MUST drop any locally
// cached prompt for this (channel, chat_id) when they see it.
//
// Why this exists (2026-09-16 user report:「askuser 有时候走前端缓存，不该弹的
// 时候弹出」): pending AskUser state had *three* independent client-side caches
// (web askUserPrompts store / CLI ~/.xbot/pending_askuser/*.json / Feishu
// in-process card map) and no server→client invalidation, so answering in one
// channel or tab left stale prompts alive in the others. The single authority
// is the PERSISTED session state (session_messages ask_question/ask_answer
// control records folded by Replay) — every client cache is only a hint that
// this event (and a reconnect-time reconcile) invalidates.
type AskUserResolvedEvent struct {
	Channel   string `json:"channel"`
	ChatID    string `json:"chat_id"`
	RequestID string `json:"request_id,omitempty"`
	// Reason: "answered" | "cancelled" | "rewound" | "cleared".
	//
	// CancelReason 只在 Reason=="cancelled" 时有意义，给出**为什么**被取消：
	// "ttl_expired" = 超过 pendingAskUserTTL 没人答，服务端主动收回（D-03）。
	// 用户主动 /cancel 不填此字段。前端与 CLI 用它可以区分"我取消的"与"超时关掉的"。
	Reason       string `json:"reason"`
	CancelReason string `json:"cancel_reason,omitempty"`
}

func (AskUserResolvedEvent) EventType() string { return "ask_user_resolved" }
func (AskUserResolvedEvent) EventVersion() int { return 1 }

// SessionEvent represents a session state change pushed from server to client.
// Covers busy/idle transitions, session lifecycle (create/delete/rename),
// and SubAgent lifecycle (started/stopped).
// Action values: "busy", "idle", "created", "deleted", "renamed",
// "subagent_started", "subagent_stopped", "history_rewound".
type SessionEvent struct {
	Channel         string `json:"channel"`
	ChatID          string `json:"chat_id"`
	Action          string `json:"action"`
	Label           string `json:"label,omitempty"`
	Role            string `json:"role,omitempty"`
	Instance        string `json:"instance,omitempty"`
	SessionKey      string `json:"session_key,omitempty"`
	ParentID        string `json:"parent_id,omitempty"`
	TargetHistoryID int64  `json:"target_history_id,omitempty"`
	// SenderID is the session OWNER's user id (for user-scoped fan-out filtering
	// in the web hub — CR#5: broadcastSessionStateToWebClients delivers sidebar
	// events only to the owner's clients; empty = no filtering (CLI/agent-channel
	// events, legacy emitters).
	SenderID string `json:"sender_id,omitempty"`
	// Removed marks a subagent_stopped event as a full session REMOVAL
	// (destroyInteractiveSession: TTL eviction, unload, spawn-failure cleanup).
	// The frontend deletes the sidebar row instead of parking it as idle —
	// the DB tenant is cascade-deleted, so an idle row would linger until the
	// next tree refresh ("subagent 被卸载了却还显示"). Natural completion keeps
	// the interactive session and emits removed=false (absent).
	Removed bool `json:"removed,omitempty"`
}

func (SessionEvent) EventType() string { return "session" }
func (SessionEvent) EventVersion() int { return 1 }
