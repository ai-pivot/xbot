/**
 * Shared domain types (Spec 1 设计系统基础).
 *
 * Pure data types consumed across specs. Stateful interfaces (WSConnection,
 * TabManager, SessionStore) are defined in Spec 2; keep them out of here.
 */

import type { StructuredMessage } from '@/structured/types'
import type { AskCard, ReviewCommentEvent, SessionArtifact } from '@/interactions/types'

export type Theme = 'dark' | 'light'
export type Locale = 'zh-CN' | 'en' | 'ja'
export type TabType = 'agent' | 'file' | 'terminal' | 'background' | 'plugin' | 'diff' | 'panel' | 'review' | 'artifact'
export type SessionStatus = 'running' | 'waiting_input' | 'pending' | 'idle' | 'unread' | 'error'
export type SessionCategory = 'time' | 'status' | 'path'

export interface Tab {
  id: string
  type: TabType
  title: string
  icon?: string
  closable: boolean
  data?: TabData
}

export interface TabData {
  /** 布局 v2：侧栏「面板」区打开的 dockview 面板 id（files/search/info/tasks/terminal）。 */
  panelId?: string
  filePath?: string
  /** Session channel for agent tabs (web/cli/feishu/...). */
  channel?: string
  content?: string
  language?: string
  previewMode?: boolean
  /** Frontend terminal id (TerminalSession.id) for terminal tabs. */
  terminalId?: string
  /** SubAgent role (for agent tabs viewing a SubAgent conversation). */
  subAgentRole?: string
  /** SubAgent instance (for agent tabs viewing a SubAgent conversation). */
  subAgentInstance?: string
  /** Parent chatID for SubAgent tabs. */
  parentChatID?: string
  /** Parent channel for SubAgent tabs. */
  parentChannel?: string
  /** Full persisted agent tenant chatID for historical SubAgent tabs. */
  agentChatID?: string
  /** Background task id for background-output tabs. */
  taskID?: string
  /** Background task command for tab title/content. */
  command?: string
  /** Session channel for background task RPCs. */
  taskChannel?: string
  /** Session chatID for background task RPCs. */
  taskChatID?: string
  /** Plugin view id（container='main' 的插件主视图 tab，= view.id）。 */
  viewId?: string
  /** Plugin id（配合 viewId 定位要渲染的插件视图）。 */
  pluginId?: string
  /** 插件 view tab 去重逻辑键（ctx.ui.openViewTab 传入；缺省按 viewId 去重）。 */
  viewKey?: string
  /** 传给插件 view 组件的参数（作为 props，如 { path, commit }）。 */
  viewParams?: Record<string, unknown>
  /** 插件编辑器控制 id（editorRegistry 派生；panel attach 用）。 */
  editorId?: string
  /** 打开后跳转行（openFileTab opts.line）。 */
  initialLine?: number
  /** 打开后高亮行范围（openFileTab opts.highlight）。 */
  initialHighlight?: { startLine: number; endLine?: number }
  /** 覆盖语法高亮语言（openFileTab opts.language）。 */
  fileLanguage?: string
  /** 覆盖初始视图（openFileTab opts.viewMode）。 */
  fileViewMode?: 'editor' | 'preview'
  /** 单调递增值：重复打开同一文件新行号时强制 FilePanel 重新定位并触发高亮动画。 */
  revealNonce?: number
  /** 原生 diff tab 去重逻辑键（ctx.ui.openDiffTab 传入）。 */
  diffKey?: string
  /** diff 旧内容（左/上侧）。 */
  original?: string
  /** diff 新内容（右/下侧）。 */
  modified?: string
  /** diff 文件路径（语言推断 + 图标）。 */
  diffPath?: string
  /** diff 范围标注（如 "commit abc1234" / "工作区"）。 */
  diffScope?: string
  /** Turn Review 面板数据（右侧并排审查本轮所有改动文件）。 */
  reviewTurnLabel?: string
  reviewChannel?: string
  reviewChatID?: string
  reviewTurnID?: number
  reviewFiles?: unknown[]
  reviewTotalAdded?: number
  reviewTotalRemoved?: number
  reviewFocusPath?: string
  /** Right-split companion panel for viewing a parent/side/fork session alongside the main pane. */
  splitCompanion?: boolean
  /** Read-only timeline snapshot tenant ID for comparing an archived rewind branch in a split pane. */
  snapshotTenantID?: number
  /** Human-readable label shown in the read-only snapshot banner. */
  snapshotLabel?: string
  /** Divergence turn ID shown in the read-only snapshot banner. */
  snapshotTurnID?: number
  /** Artifact tab payload. */
  artifactId?: string
  artifactChannel?: string
  artifactChatID?: string
}

export interface SessionInfo {
  chatID: string
  channel: string
  label: string
  /** First user prompt excerpt stored in session_catalog. */
  firstPrompt?: string
  /** Current persisted working directory returned by the session API. */
  workDir?: string
  /** Bound LLM model name if known. */
  model?: string
  lastActive: string
  /** Monotonic nanosecond epoch for drift-free Keyset sorting & pagination. */
  lastActiveNs?: number
  /** RFC3339 creation timestamp from the backend. */
  createdAt?: string
  /** Monotonic nanosecond creation timestamp. */
  createdAtNs?: number
  /** User-defined sort order (0 = unset, higher = later). Highest sort priority. */
  sortOrder?: number
  /** Server-persisted pin state from session_catalog. */
  pinned?: boolean
  /** Non-zero Unix nanoseconds when archived; 0/undefined when active. */
  archivedAt?: number
  /** Persisted message count from session_catalog. */
  messageCount?: number
  preview: string
  status: SessionStatus
  isCurrent: boolean
  /** Session type: "main" for user↔agent, "agent" for SubAgent↔agent. */
  type?: 'main' | 'agent'
  /** TUI-compatible full interactive SubAgent key: <parent-channel>:<parent-chat-id>/<role>[:instance]. */
  fullKey?: string
  /** SubAgent role name (only for type === 'agent'). */
  role?: string
  /** SubAgent instance ID (only for type === 'agent'). */
  instance?: string
  /** Parent session chatID (only for type === 'agent'; links SubAgent to its parent). */
  parentChatID?: string
  /** Parent session channel (only for type === 'agent'). */
  parentChannel?: string
  /** Number of active terminals for this session (from terminal store). */
  terminalCount?: number
  /** True when the SubAgent is currently running. */
  running?: boolean
  /** True when the SubAgent row comes from a persisted agent tenant, not live interactive memory. */
  historical?: boolean
  /** Full persisted agent tenant chatID for historical SubAgent rows. */
  agentChatID?: string
  /** True for Web-only parent rows synthesized from SubAgent tenants. */
  synthetic?: boolean
  /** Backend-attached SubAgent children. Web renders this tree directly. */
  children?: SessionInfo[]
  /** Pointer-DAG parent chatID for forked/rewound main sessions (distinct from SubAgent parentChatID). */
  forkParentChatID?: string
  /** Pointer-DAG parent channel for forked/rewound main sessions. */
  forkParentChannel?: string
  /** Inclusive parent history_id cutoff inherited by this pointer fork/side/rewind. */
  forkUpToHistoryID?: number
  /** Parent turn index at which this pointer fork diverged. */
  forkTurnID?: number
  /** Pointer fork mode ('fork' | 'side' | 'rewind'). */
  forkKind?: string
  /** Root tenant id of the session lineage DAG. */
  lineageRootID?: number
  /** Depth in the pointer DAG (0 = root). */
  lineageDepth?: number
}

export interface SessionSelector {
  channel: string
  chatID: string
}

/** Authoritative context-usage snapshot returned by get_context_usage. */
export interface ContextBreakdown {
  system: number
  user: number
  assistant: number
  thinking: number
  tools: number
  message_count: number
}

export interface ContextUsage {
  available: boolean
  prompt_tokens: number
  completion_tokens: number
  max_context_tokens: number
  usage_percent: number | null
  model: string
  subscription_id: string
  subscription_name: string
  breakdown?: ContextBreakdown | null
  updated_at?: number
}

/* ---------------------------------------------------------------------------
 * Realtime event envelopes shared by SSE and the Go transport protocol.
 * Added in Spec 2 (布局壳 + Dockview); these are pure data shapes shared by
 * the WS connection layer (useWSConnection) and consumers.
 * ------------------------------------------------------------------------- */

/** Server → Web SSE event types. */
export type WSMessageType =
  | 'text'
  | 'progress_structured'
  | 'stream_content'
  | 'rpc_response'
  | 'ask_user'
  // AskUser 解除广播（answered/cancelled/rewound/cleared）——收到后客户端必须
  // 删除本地缓存的 prompt（服务端是唯一权威，多 channel/tab 同步）。
  | 'ask_user_resolved'
  // 结构化消息（ask_user/report/decision/answer/event）——跨端同步依赖它：
  // 后端 isSSEEventType 与这里的运行时白名单必须同时包含，否则编译通过但永远收不到。
  | 'structured_message'
  | 'session'
  | 'user_echo'
  | 'inject_user'
  | 'card'
  | 'plugin_widgets'
  | 'web_widgets'
  | 'runner_status'
  | 'sync_progress'
  | 'genui'
  | 'replay_gap'
  | 'resync_required'
  | 'compaction'
  | 'structured_deleted'
  | 'ask_updated'
  | 'artifact_updated'
  | 'review_comments_updated'
  | '__pong__'

/** Client operations mapped to REST endpoints by the connection adapter. */
export type WSClientMessageType =
  | 'message'
  | 'cancel'
  | 'rpc'
  | 'subscribe'
  | 'sync'
  | 'ask_user_response'
  | 'tui_control_resp'

/** Known `cancel_reason` values on an ask_user_resolved event.
 *  Open set on purpose (`string & {}`): a newer server may send a reason this
 *  bundle does not know yet — the UI must fall back to the generic
 *  "cancelled" copy instead of rendering an empty tip. */
export type AskUserCancelReason = 'ttl_expired' | (string & {})

/** Generic server → client envelope. Fields are optional because different
 *  message types populate different subsets. */
export interface WSMessage {
  type: WSMessageType | string
  id?: string
  seq?: number
  /** Server process epoch stamped on SSE frames to detect server restarts cleanly. */
  epoch?: string
  content?: string
  original_content?: string
  ts?: number
  /** bg_task_output: which task this delta belongs to */
  task_id?: string
  progress?: ProgressEvent | null
  progress_history?: string
  channel?: string
  chat_id?: string
  sender_id?: string
  sender_name?: string
  chat_type?: string
  session_reset?: boolean
  cancelled?: boolean
  /** TurnID from the backend — associates this reply with its user message. */
  turn_id?: number
  metadata?: Record<string, string>
  result?: unknown
  error?: string
  session?: SessionEvent | null
  /** ask_user_resolved: why the prompt stopped being pending —
   *  "answered" | "cancelled" | "rewound" | "cleared". */
  reason?: string
  /** ask_user_resolved: the request id of the prompt that stopped being
   *  pending — the client-side idempotency key (wire key of
   *  protocol.AskUserResolvedEvent.RequestID). */
  request_id?: string
  /** ask_user_resolved: WHY it was cancelled, only meaningful when
   *  `reason === 'cancelled'` (wire key of
   *  protocol.AskUserResolvedEvent.CancelReason, see protocol/events.go).
   *  - "ttl_expired" → the server reclaimed the prompt after the pending TTL
   *    (nobody answered in time);
   *  - absent       → the user cancelled it (/cancel, Stop) — the active path
   *    never sets this field.
   *  Unknown values (forward compat) must degrade to the "cancelled" copy,
   *  never to a blank tip: see `askUserResolvedTipKey`. */
  cancel_reason?: AskUserCancelReason
  /** Session queue snapshot (Staging Tray data source). Full-snapshot semantics —
   *  frontends replace, never merge. */
  queue_state?: QueueStatePayload | null
  structured?: StructuredMessage | null
  structured_deleted_ids?: number[]
  compaction?: {
    turn_id?: number
    after_iteration: number
    content?: string
    timestamp?: number
  } | null
  ask_card?: AskCard | null
  artifact?: SessionArtifact | null
  artifact_deleted_id?: string
  review_comment_event?: ReviewCommentEvent | null
}

/** Pending queue item (mirrors protocol.QueueItemPayload). */
export interface QueueItemPayload {
  msg_id: string
  turn_id: number
  /** FULL content — the interject path re-sends it on cancel+resend (preview is truncated). */
  content: string
  preview: string
  source: string // user | notification | answer | resume | command
  enqueued_at: number
}

/** Full queue snapshot for a session (mirrors protocol.QueueStatePayload). */
export interface QueueStatePayload {
  channel: string
  chat_id: string
  items: QueueItemPayload[]
}

/** Client → server envelope. */
export interface WSClientMessage {
  type: WSClientMessageType
  content?: string
  file_ids?: string[]
  file_names?: string[]
  file_sizes?: number[]
  upload_keys?: string[]
  file_mimes?: string[]
  channel?: string
  chat_id?: string
  sender_id?: string
  sender_name?: string
  chat_type?: string
  id?: string
  method?: string
  params?: unknown
  /** ask_user_response payload: answers keyed by question index. */
  answers?: Record<string, string>
  /** ask_user_response: true to cancel the prompt. */
  cancelled?: boolean
  /** ⚡ interject: deliver into the active turn as a synthetic tool (no new
   *  turn, no queueing). Ignored when the session is idle (degrades to normal send). */
  interrupt?: boolean
  /** sync: last event seq the client has processed (from history API last_seq).
   *  Omitted or 0 = full replay (backward compatible). */
  last_seq?: number
}

/** Progress event (mirrors Go protocol/events.go ProgressEvent). */
export interface ProgressEvent {
  iteration?: number
  content?: string
  reasoning?: string
  tool_calls?: unknown[]
  elapsed_wall?: number
  chat_id?: string
  seq?: number
  phase?: string
  thinking?: string
  stream_content?: string
  /** Streaming HTML from display_html tool arguments (stream-only, like stream_content). */
  genui_content?: string
  cwd?: string
  // Extended fields present in the backend payload (events.go ActiveTools /
  // CompletedTools / IterationHistory / ReasoningStreamContent / Questions /
  // RequestID). Typed as unknown[] / unknown so consumers normalize them.
  active_tools?: unknown[]
  completed_tools?: unknown[]
  iteration_history?: unknown[]
  compactions?: { after_iteration: number; content?: string; timestamp?: string }[]
  reasoning_stream_content?: string
  questions?: unknown[]
  request_id?: string
  /** Tools detected during LLM streaming (status="generating"), before
   *  arguments finish generating. Sent via stream_content events. */
  streaming_tools?: unknown[]
  /** Tool hints from plugins (PostToolUse hook). */
  tool_hints?: string
  diff_adds?: number
  diff_dels?: number
  /** TODO list from TodoWrite tool (mirrors Go protocol.ProgressEvent.Todos). */
  todos?: TodoItem[]
  /** Active goal (mirrors Go protocol.ProgressEvent.Goal). */
  goal?: GoalInfo | null
  /** Server signals the client to reload from DB — the incremental iteration
   *  gap is too large to transfer (GetActiveProgress gap-too-large guard).
   *  Consumer (restoreActiveProgress) treats it like replay_gap → reload. */
  resync_required?: boolean
  /** Structured SubAgent progress tree (mirrors Go protocol.SubAgentInfo). */
  sub_agents?: unknown[]
  /** TurnID from the backend — uniquely identifies the agent turn. */
  turn_id?: number
  /** 该 live turn 更早未下发的展示区域数（P1 折叠视图：GetActiveProgressFolded 的
   * FetchAll 快照对已完成迭代做区域窗口化后的显式声明 —— 与 HistoryMessage.regions_before
   * 同语义：可取回窗口声明，非 gap；前端经 snapshotToLive 透传到 LiveSnapshot.regionsBefore，
   * busy 恢复的 live 行顶部渲染「更早区域」分隔条）。omitempty：0/全量快照不出现。 */
  iteration_regions_before?: number
  /** Turn start info (only on phase=turn_started events). */
  turn_start?: TurnStartInfo
  /** Mid-turn notification event (only on phase=notification_injected events). */
  notification_injected?: NotificationInjectedInfo
  /** Mid-turn notifications attached to an iteration_history entry. */
  notifications?: NotificationEnvelope[]
  /** Live LLM API retry backoff state (phase == "retrying"). */
  retry?: RetryStatusWire
  [key: string]: unknown
}

/** Raw wire shape of protocol.RetryStatus. */
export interface RetryStatusWire {
  attempt: number
  max_attempts: number
  reason: string
  error?: string
  delay_ms: number
  retry_at_ms: number
}

/** Normalized client-side retry state. */
export interface RetryStatusInfo {
  readonly attempt: number
  readonly maxAttempts: number
  readonly reason: string
  readonly error?: string
  readonly delayMs: number
  readonly retryAtMs: number
}

/** Structured notification kind (mirrors Go protocol.NotificationKind). */
export type NotificationKind =
  | 'bg_task'
  | 'subagent'
  | 'cron'
  | 'interrupt'
  | 'async'
  | 'delivered'
  | 'structured'
  | 'pre_turn_end'
  | 'loop'
  | 'cancel'
  | 'restart'
  | 'system_reminder'
  | 'dynamic_context'
  | 'auto_retry'
  | 'llm_error'
  | 'truncated'
  | 'compaction'
  | 'ask_answer'

/** One structured event inside a NotificationEnvelope (mirrors protocol.NotificationItem). */
export interface NotificationItem {
  kind: NotificationKind
  id?: string
  title?: string
  task?: string
  role?: string
  instance?: string
  status?: string
  exit_code?: number
  elapsed_ms?: number
  source?: string
  message?: string
  output?: string
  error?: string
  selected?: string[]
  note?: string
  mode?: string
}

/** Canonical structured payload stored in record_data and delivered via SSE/REST. */
export interface NotificationEnvelope {
  schema: string
  hidden?: boolean
  items: NotificationItem[]
}

/** Mid-turn notification event payload on ProgressEvent (phase == "notification_injected"). */
export interface NotificationInjectedInfo {
  iteration: number
  history_id?: number
  content?: string
  notification: NotificationEnvelope
}

/** Turn start info (mirrors Go protocol.TurnStartInfo). */
export interface TurnStartInfo {
  trigger?: 'user' | 'notification' | 'resume'
  content?: string
  request_id?: string
  sender_name?: string
  notification?: NotificationEnvelope
}

/** Session event (mirrors Go protocol/events.go SessionEvent). */
export interface SessionEvent {
  channel?: string
  chat_id?: string
  session_key?: string
  action?: string
  label?: string
  role?: string
  instance?: string
  parent_id?: string
  /** subagent_stopped with removed=true — the session was DESTROYED (TTL
   * eviction / unload / spawn-failure cleanup): delete the sidebar row instead
   * of parking it as idle (the DB tenant is cascade-deleted). */
  removed?: boolean
}

/* ---------------------------------------------------------------------------
 * Streaming data model (Spec 3 — 流式数据模型与 Store 重写).
 *
 * These types are the shared contract for Spec 4 (Agent workspace) and
 * Spec 5 (history / persistence). ProgressStore owns a ProgressSnapshot;
 * useProgressStream derives a live ChatMessage from it; useChatMessages
 * owns the committed ChatMessage[] list.
 * ------------------------------------------------------------------------- */

/** Tool call progress status. */
export type ToolStatus = 'pending' | 'generating' | 'running' | 'done' | 'error'

/** Goal info (mirrors Go protocol.GoalInfo). */
export interface GoalInfo {
  objective: string
  status: string // "active" | "completed"
  summary?: string
}

/** TODO item — mirrors Go protocol.TodoItem (json: text, status). v2: status-only (done field removed).
 * No `id`: the array order the agent sends IS the display order. */
export interface TodoItem {
  text: string
  /** "pending" | "doing" | "done"（必填——LLM 必须显式标记状态） */
  status: string
}

/**
 * Backward compat: 老后端发 {done: boolean}（无 status 字段）；新后端发 {status: string}。
 * 在数据边界（normalize/integrate/useProgressStream）统一转换——前端内部只用 status。
 */
export function todoStatusOf(t: { status?: string; done?: boolean }): string {
  if (typeof t.status === 'string' && t.status) return t.status
  if (t.done === true) return 'done'
  return 'pending'
}

/** SubAgent progress node — mirrors Go protocol.SubAgentInfo. */
export interface WebSubAgentProgress {
  role: string
  instance?: string
  sessionKey?: string
  status: string
  desc?: string
  children?: WebSubAgentProgress[]
  /** Spawn iteration of the main agent — background subagents outlive it and
   * render under their ORIGINAL iteration, never the newest one. */
  iteration?: number
}

/** Tool call progress — normalized from WS progress events or history. */
export interface WebToolProgress {
  name: string
  label: string
  status: ToolStatus
  elapsedMs: number
  summary: string
  detail: string
  args: string
  toolHints: string
  /** Precomputed +A/-R line counts from backend (preserved even on folded history). */
  diffAdds?: number
  diffDels?: number
  /** Accumulated argument character count while status === 'generating' (from protocol.ToolProgress.gen_chars). */
  genChars?: number
  /** Iteration number this tool belongs to (from server). Used to filter
   * cross-iteration tool pollution — completedTools should only contain
   * tools from the CURRENT iteration, not all iterations. */
  iteration?: number
  /** UI capability mode from the tool's UIDecl metadata (e.g. "genui").
   * Frontend renders via GenUIBlock — metadata-driven, never tool-name-driven.
   * (see docs/agent/genui-plugin-design.md §9) */
  uiMode?: string
  /** LLM tool_call id — stable per-call identity. Present on ActiveTools
   * entries; used by the promote-to-background RPC to target the exact
   * running shell. Empty on legacy/history events. */
  callID?: string
  /** Global libraries the UI needs (echarts/three/motion). */
  uiLibs?: string[]
  /** Top-level panel declaration (from UIDecl.Surface) — the UI result renders
   * as a fancy top-level panel (header + collapse + fullscreen) instead of
   * being folded into the normal tool list. */
  surface?: UISurface
}

/** Top-level panel declaration (mirrors protocol.UISurface / tools.UISurface). */
export interface UISurface {
  kind?: string
  title?: string
  collapsible?: boolean
  fullscreen?: boolean
  defaultOpen?: boolean
}

/** Iteration snapshot — one completed iteration's reasoning + tools + text output. */
export interface WebIteration {
  iteration: number
  /** 迭代的文本输出（最终回复 = 最终 iter 的 content）。thinking 字段已彻底删除。 */
  content: string
  reasoning: string
  tools: WebToolProgress[]
  toolCount: number
  /** Wall-clock duration (ms), optional — not always available from snapshots. */
  elapsedMs?: number
  /** 该迭代生成的 completion tokens（per-iteration，非累计）。 */
  tokens?: number
  /** 该迭代 LLM 首 token 延迟（ms）。 */
  ttftMs?: number
  /** 该迭代平均生成速度（tokens/sec）。 */
  tokensPerSec?: number
  /** 该迭代工具总耗时（ms） —— 由 tools 的 elapsedMs 求和。 */
  toolMs?: number
  /** 该迭代 spawn 的 SubAgent 树（迭代边界冻结）。后台 SubAgent 的进度
   * 归属到原迭代渲染，不漂移到最新迭代。 */
  subAgents?: WebSubAgentProgress[]
  /** Mid-turn system/async notifications injected at this iteration boundary. */
  notifications?: NotificationEnvelope[]
  /**
   * 该迭代的**工具详情**（summary/args/detail/tool_hints）未随历史载荷下发
   * （后端 `tools_folded`；缺省 false = 完整）。
   *
   * pill 渲染所需的**轻字段完整**（name/label/status/elapsedMs/exitCode/callID/
   * uiMode/uiLibs/surface + tools 数组长度）⇒ 默认视图（pills 全渲染、`+N` 溢出、
   * 失败 chip、复制菜单）与全量视图像素级一致。
   *
   * 浮层（LazyPillPopover → ToolPopoverDetail）打开时经 `POST /api/iteration_detail`
   * 按 `(turnID, iteration)` 拉取完整数据，再经 `mergeIterations` **同号覆盖**
   * —— 迭代号不变（不产生新洞/新块），轻字段永不覆盖已加载的完整数据。
   */
  toolsFolded?: boolean
}

/**
 * WebCompaction — 一个在 turn **内部**发生的上下文压缩点。
 *
 * 压缩由后端在 LLM 请求**之前**触发（agent.maybeCompress）⇒ 恒在**迭代边界** ⇒
 * 渲染在「迭代 AfterIteration 与 AfterIteration+1 之间」，与迭代同级（Cursor 式
 * "context summarized"）。AfterIteration=0 表示在第一个迭代之前。
 *
 * 老数据（无结构化迭代 / 无时间戳）无法定位 ⇒ 压缩以独立的 standalone 行渲染
 * （见 ChatMessage.standalone），不进此字段 —— 基本兼容。
 */
export interface WebCompaction {
  /** 压缩发生在该迭代号**之后**（0 = 第一个迭代之前）。 */
  afterIteration: number
  /** "[Compacted context]\n\n<summary>" 摘要正文（前端可展开查看）。 */
  content?: string
  /** 压缩记录时刻（compress record created_at）。 */
  timestamp?: string
}

/**
 * ProgressStore snapshot — the complete live state of an in-flight agent turn.
 *
 * Stream-only fields (`streamContent`, `reasoningStreamContent`, `streamingTools`)
 * are accumulated by stream_content events and preserved (carry-forward) when
 * structured events arrive. Structured fields (`phase`, `iteration`, `activeTools`,
 * `completedTools`) are replaced by progress_structured events.
 */
export interface ProgressSnapshot {
  /** Monotonic semantic progress-log ID from protocol.ProgressEvent.Seq. */
  eventSeq: number
  phase: string
  iteration: number
  streamContent: string
  reasoningStreamContent: string
  /** Structured content from progress_structured events — fallback for
   * text output when streamContent is empty (server may send text via
   * structured events instead of stream_content). */
  content: string
  streaming: boolean
  activeTools: WebToolProgress[]
  completedTools: WebToolProgress[]
  iterationHistory: WebIteration[]
  compactions?: WebCompaction[]
  streamingTools: WebToolProgress[]
  /** 折叠视图窗口声明（后端 iteration_regions_before）：该 live turn 更早未下发的
   * 展示区域数。0/缺省 = 快照完整（增量路径不折叠，恒缺省）。busy 恢复的 live 行
   * 顶部据此渲染「更早区域」分隔条（与 committed 行的 regionsBefore 同语义）。 */
  iterationRegionsBefore?: number
  /** Streaming HTML from display_html tool (stream-only, like streamContent). */
  genuiContent: string
  lastIter: number
  lastReasoning: string
  /** TODO list (from TodoWrite tool, carried forward when not present in events). */
  todos: TodoItem[]
  /** Active goal (from /goal command, carried forward when not present). */
  goal: GoalInfo | null
  /** Structured SubAgent progress tree, carried forward while active. */
  subAgents: WebSubAgentProgress[]
  /** Token usage from the last LLM API response (mirrors protocol.TokenUsage). */
  tokenUsage: TokenUsageInfo | null
  /** Live stream timing (TTFT/tokens-per-sec) from the latest LLM stream. */
  streamStats?: StreamStatsInfo | null
  /** Live LLM API retry backoff state (null when not retrying). */
  retry?: RetryStatusInfo | null
  /** TurnID of the active turn (0 = untracked). Used by liveMessage to match
   *  committed history messages from the same turn, preventing duplicate
   *  rendering when IncrementalPersist commits mid-turn messages that reload
   *  fetches as history while the live store still has the same data. */
  turnID: number
}

/** Token usage info (mirrors protocol.TokenUsage). */
export interface TokenUsageInfo {
  promptTokens: number
  completionTokens: number
  totalTokens: number
}

/** Live stream timing (mirrors protocol.StreamStats). */
export interface StreamStatsInfo {
  ttftMs: number
  tpotMs: number
  tokensPerSec: number
  totalMs: number
  chunks: number
}

/** Empty snapshot — the idle state. */
export const EMPTY_PROGRESS_SNAPSHOT: ProgressSnapshot = {
  eventSeq: 0,
  phase: '',
  iteration: 0,
  streamContent: '',
  reasoningStreamContent: '',
  content: '',
  streaming: false,
  activeTools: [],
  completedTools: [],
  iterationHistory: [],
  compactions: [],
  streamingTools: [],
  genuiContent: '',
  lastIter: 0,
  lastReasoning: '',
  todos: [],
  goal: null,
  subAgents: [],
  tokenUsage: null,
  streamStats: null,
  retry: null,
  turnID: 0,
}

/** Chat message role. */
export type ChatMessageRole = 'user' | 'assistant' | 'system'

/**
 * Committed chat message — the shape all rendering components consume.
 * `assistant` messages carry `iterations` (parsed from history `detail` JSON).
 * Live streaming messages use `isPartial: true` and `turnID: 0`.
 */
export interface ChangedFileStat {
  path: string
  added: number
  removed: number
}

export interface TurnArtifactRef {
  id?: string
  slug?: string
  title?: string
  summary?: string
  file_name?: string
  kind?: string
  version?: number
  request_feedback?: boolean
}

export interface ChatMessage {
  id: string
  role: ChatMessageRole
  content: string
  iterations: WebIteration[]
  /** 后端按 turn 尾部截断迭代上报的丢弃数量（历史响应有界化）—— 渲染「更早的 N 个迭代」，不静默缺块。 */
  iterationsTruncated?: number
  /**
   * 该 turn **更早未下发的展示区域数**（后端 `regions_before`；>0 时 turn 顶部
   * 渲染「更早区域」分隔条 + IO 哨兵，经 `POST /api/regions` 整段取回）。
   *
   * 展示区域 = 前端渲染块（`mergeToolRuns` 输出块；折叠的工具组算 **1** 个区域）。
   * 它是服务端**显式声明的可取回窗口**，**不是洞** —— 不触发 gap reload；
   * 段取回后归零（分隔条消失）。
   */
  regionsBefore?: number
  /** Compact per-file diff summary carried on folded history turns so TurnFooter Review cards survive session switches. */
  changedFiles?: ChangedFileStat[]
  /** Compact WriteArtifact deliverable refs carried on folded history turns so TurnFooter Artifact cards survive session switches. */
  artifacts?: TurnArtifactRef[]
  /** turn **内部**发生过的上下文压缩点（压缩在迭代边界触发 ⇒ 渲染在迭代之间、
   *  与迭代同级；Cursor 式 "context summarized"）。老数据无法定位迭代位置时，
   *  压缩以独立的 standalone 行渲染（`standalone` + `anchorTurnID`），不进此字段。 */
  compactions?: WebCompaction[]
  timestamp: string
  isPartial: boolean
  /** live 槽位区分：frozen 行（cancel / idle 兜底定格）也 isPartial=true，但它
   *  **不是** live 行 —— 不得占用 liveProgress 槽位、不得抑制 busy 占位符。
   *  不变量（用户 2026-09-19）：「输入框是 cancel（busy）⇒ 上面必须能看到进行中
   *  信号」；frozen 行冒充 live 行会让 busy 时看起来像 idle（不变量被破坏）。 */
  frozen?: boolean
  turnID: number
  displayOnly?: boolean
  /** True when loaded from persisted backend history, not an optimistic echo. */
  persisted?: boolean
  /** True while the message is being sent (optimistic, before echo/busy). */
  sending?: boolean
  /** True when the send was admitted but the chat was already busy — the
   *  message is queued and will be handled after the current turn completes.
   *  Cleared when turn_started arrives for this message. */
  queued?: boolean
  /** True when injected by bg notification (not typed by user). Renders SystemEventCard. */
  isNotification?: boolean
  /** Structured notification envelope for SystemEventCard rendering. */
  notification?: NotificationEnvelope
  /** SSE sequence for live committed rows, used to reconcile them with history. */
  eventSeq?: number
  /**
   * 显式「无 turn」标记 —— 仅命令回复（`!cmd`/slash 的 standalone 段）设置。
   * `bindTurnIDs` 见到它就跳过 turn 绑定：standalone 行**按构造不属于任何 turn**，
   * 若被绑到"最近的前一个 turn"会与 live 行撞虚拟列表 key（`turn-N-assistant`）→
   * 尺寸缓存/高度记忆串味 → 总高翻倍、命令输出被推到可视区之上（CI 真实 Chromium
   * 实证 `wrapperHeight=17320px`＝8660×2、`cmdInViewport=false`）。
   * 标记后 turnID 保持 0，虚拟键回落 `row.id`（`cmd-N`，唯一）。
   */
  standalone?: boolean
  /**
   * 命令行的「时间锚点」= 该行到达时已知的最大 turn id（0 = 尚无 turn）。
   * `sortTurnKey` 用它把命令内容插回**它发生的那一刻**（anchor+0.5 ⇒ 在该 turn
   * 之后、下一个 turn 之前）：无锚点时 turn-less 行一律沉底 ⇒ 后到的 turn 长在
   * 它们上面（用户报告「所有 !cmd 内容固定挂在会话底部」）。turnID 仍保持 0
   * （虚拟键回落 `row.id`，绝不与 turn 行撞键）。
   */
  anchorTurnID?: number
  /** Stable logical-send ID used to correlate optimistic rows with echoes. */
  requestID?: string
  /** DB auto-increment id from session_messages table. Used for rewind. */
  dbID?: number
}

/* ---------------------------------------------------------------------------
 * LLM Subscription & Model Management types (Spec D — LLM 配置设计).
 *
 * These mirror the Go protocol.Subscription / protocol.PerModelConfig /
 * protocol.ModelEntry structs (serverapp/rpc_table.go + protocol/events.go).
 * JSON field names match the backend serialization exactly.
 * ------------------------------------------------------------------------- */

/** Per-model override config (mirrors protocol.PerModelConfig). */
export interface PerModelConfig {
  max_output_tokens: number
  max_context: number
  api_type: string
  enabled: boolean
  /** Vision (multimodal image input) switch — PURELY MANUAL, no built-in
   * model-name whitelist. When true, image references in user messages are
   * resolved into base64 content parts; when false (default), they degrade
   * to text placeholders so non-vision models never receive image parts. */
  vision?: boolean
  /** OpenAI image_url.detail hint: "low" | "high" | "" (auto). */
  vision_detail?: string
}

/** LLM subscription (mirrors protocol.Subscription JSON serialization). */
export interface Subscription {
  id: string
  name: string
  provider: string
  base_url: string
  api_key: string
  model: string
  max_output_tokens: number
  max_context: number
  api_type: string
  thinking_mode: string
  per_model_configs: Record<string, PerModelConfig>
  active: boolean
  enabled: boolean
  is_system: boolean
}

/** Selectable model paired with its subscription (mirrors protocol.ModelEntry). */
export interface ModelEntry {
  sub_id: string
  sub_name: string
  model: string
  status: 'normal' | 'offline' | 'disabled'
  /** Manual per-model vision switch (NO builtin whitelist — set in the model
   * editor). True → uploaded/injected images send as multimodal input. */
  vision?: boolean
}

// ---------------------------------------------------------------------------
// Plugin Web Widget types (Web Plugin System — web_widgets / web_ui protocol).
// ---------------------------------------------------------------------------

/**
 * A structured styled text segment for plugin widget zones. Mirrors
 * plugin.WebWidgetSpan (plugin/web_widget.go). Style values match StyleClass
 * constants: normal|dim|accent|success|warning|error|info|muted.
 */
export interface WebWidgetSpan {
  text: string
  style?: string
  icon?: string
  href?: string
}

/** Maps a widget zone name (status_bar_left, info_bar, ...) to its spans. */
export type WebWidgetZones = Record<string, WebWidgetSpan[]>

/** A declarative web UI component (web_ui protocol, phase 2). */
export interface WebUIComponentDecl {
  widget_id: string
  title?: string
  slot: string
  refresh?: string
  triggers?: string[]
  /** Declarative component: { type: 'badge'|'progress'|..., props: {...} }. */
  component?: { type: string; props: Record<string, unknown> }
  /** Free-form source code mode (code: TSX/JS) or external URL (custom). */
  code?: string
  src?: string
}

/** Full payload of a web_widgets message. */
export interface WebWidgetsPayload {
  zones?: WebWidgetZones
  components?: WebUIComponentDecl[]
  revision?: number
}

// ---------------------------------------------------------------------------
// Pointer-DAG Lineage, Side Question (/btw) & Non-Destructive Rewind types.
// ---------------------------------------------------------------------------

export interface ChatForkResponse {
  chat_id: string
  channel: string
  mode: string
  fork_upto_history_id: number
  fork_turn_id: number
  lineage_root_id: number
  parent_channel?: string
  parent_chat_id?: string
}

export interface LineageNode {
  tenant_id: number
  channel: string
  chat_id: string
  label: string
  custom_label?: string
  parent_tenant_id?: number
  parent_channel?: string
  parent_chat_id?: string
  fork_upto_history_id?: number
  fork_turn_id?: number
  fork_kind?: string
  visibility: string
  lineage_root_id?: number
  lineage_depth?: number
  preview?: string
  first_user_text?: string
  first_assistant_text?: string
  own_turn_count?: number
  has_reply?: boolean
  last_active_ns?: number
  running?: boolean
  is_current?: boolean
  deleted?: boolean
}

export interface RewindSibling {
  tenant_id: number
  chat_id: string
  label: string
  custom_label?: string
  preview?: string
  first_user_text?: string
  first_assistant_text?: string
  own_turn_count?: number
  has_reply?: boolean
  last_active_ns?: number
  active: boolean
}

export interface TurnBranchPoint {
  turn_id: number
  rewind_siblings?: RewindSibling[]
  forks?: LineageNode[]
}

export interface ChatLineageResponse {
  root_id: number
  current?: LineageNode
  parent_label?: string
  nodes: LineageNode[]
  side_sessions?: LineageNode[]
  branch_points?: Record<number, TurnBranchPoint>
}

export interface SessionLineageMeta {
  forkUpToHistoryID?: number
  forkTurnID?: number
  parentChannel?: string
  parentChatID?: string
  parentLabel?: string
  forkKind?: string
  visibility?: string
}
