/**
 * HTTP API client for the Agent workspace (Spec 4).
 *
 * History and Web-only session metadata are fetched through Web REST APIs so
 * shared RPC contracts stay aligned with non-Web clients. File upload remains
 * a multipart POST.
 *
 * LLM subscription/model RPCs (Spec D) go through WSConnection.rpc → POST /api/rpc.
 */
import { backendUrl, getPreviewToken, previewEnabled } from '@/lib/previewConnection'
import type { WSConnection } from '@/types/ws'
import type {
  ChatForkResponse,
  ChatLineageResponse,
  ContextUsage,
  ModelEntry,
  NotificationEnvelope,
  PerModelConfig,
  ProgressEvent,
  SessionSelector,
  Subscription,
  TodoItem,
  WebIteration,
} from '@/types/shared'
import { createStoredZip, type ZipFile } from '@/lib/zipStore'
import { sessionKey } from '@/lib/session-grouping'
import { APIError, backendFetch, postAPI, readEnvelope } from '@/lib/api'
import { normalizeWebIteration } from '@/components/agent/normalize'

/** History message row (protocol.HistoryMessage). */
export interface HistMsg {
  history_id?: number
  role: string
  content: string
  reasoning_content?: string
  tool_call_id?: string
  tool_name?: string
  tool_arguments?: string
  tool_calls?: { id: string; name: string; arguments: string }[]
  /** 命令行（`!cmd` / slash）落库行：无 turn 的独立行（display_only=1 +
   *  record_type='command'）—— 前端走 standalone 路径渲染，永不进 LLM 上下文。 */
  standalone?: boolean
  /** 该 standalone 行的时间锚点（转换层按行序算出的"当时最新 turn"）：前端按
   *  anchor+0.5 插回原位（锚点无效则沉底，绝不排到列表顶部）。 */
  anchor_turn_id?: number
  timestamp?: string
  id?: number
  iterations?: unknown[]
  /** turn 内部发生过的压缩点（迭代边界；渲染在迭代之间，Cursor 式）——
   *  `after_iteration` = 压缩发生在该迭代之后。老数据无此字段（回落独立行）。 */
  compactions?: { after_iteration?: number; content?: string; timestamp?: string }[]
  /**
   * `turn_user`：该 turn 的 user 行 —— **仅当**该 turn 只下发了尾部区域窗口
   * （`regions_before > 0`）时，后端**把它从消息流里摘出来挂在这里**。
   *
   * ⛔ 消息不连续零容忍（用户 2026-10-11）：接口层**绝不**把这条 user 行放进消息流，
   * 免得任何「照着数组渲染」的消费者把它渲染在一个尚未加载的缺口上方
   * （`user msg → 跳 y 条 → iter`，被点名禁止）。客户端在**边缘**
   * （`parseHistoryMessages`）把它还原成常规 user 行 ⇒ 下游零改动；是否渲染仍由
   * `derive` 的「窗口未覆盖迭代 1 ⇒ 该 turn 的 user 行不渲染」规则决定。
   */
  turn_user?: HistMsg
  /** TurnID of the turn that produced this message. 0 = untracked (old data
   *  before v50 migration). Used by MessageList to dedup committed history
   *  against the live store's active turn. */
  turn_id?: number
  /**
   * 该 turn **更早未下发的展示区域数**（protocol.HistoryMessage.RegionsBefore）；
   * >0 = 该 turn 只下发了最后 K 个展示区域，更早的经 `POST /api/regions` 整段取回。
   * 展示区域 = `mergeToolRuns` 输出块（折叠的工具组算 1 个）；它是「可取回窗口」的
   * 显式声明，**不是洞**。omitempty ⇒ 缺省/0 = 该 turn 已完整下发。
   */
  regions_before?: number
  changed_files?: { path: string; added: number; removed: number }[]
  artifacts?: {
    id?: string
    slug?: string
    title?: string
    summary?: string
    file_name?: string
    kind?: string
    version?: number
    request_feedback?: boolean
  }[]
  /** SSE sequence number (present when the message was delivered via SSE
   *  before being persisted to DB). Used as a stable dedup key — no string
   *  matching needed. */
  seq?: number
  record_type?: string
  compacted_by?: number
  display_only?: boolean
  iteration?: number
  is_notification?: boolean
  notification?: NotificationEnvelope
  compression?: {
    start_history_id?: number
    end_history_id?: number
    source_history_ids?: number[]
  }
}

/** Raw active-progress snapshot (protocol.ProgressEvent). */
export type HistProgress = ProgressEvent

/** /api/history response. */
export interface HistoryResponse {
  messages?: HistMsg[]
  processing?: boolean
  active_progress?: HistProgress | null
  last_seq?: number
  server_epoch?: string
  chat_id?: string
  channel?: string
  has_more?: boolean
  has_newer?: boolean
  oldest_id?: number
  fork_upto_history_id?: number
  fork_turn_id?: number
  parent_channel?: string
  parent_chat_id?: string
  parent_label?: string
  fork_kind?: string
  visibility?: string
}

/** Canonical timeline block returned by POST /api/timeline and /api/timeline/detail. */
export interface TimelineBlock {
  seq: number
  turn_id?: number
  iteration?: number
  block_kind: string
  history_id?: number
  summary_json: string
  detail_json?: string
  created_at: string
}

export interface TimelinePageResponse {
  blocks: TimelineBlock[]
  has_more: boolean
  head_seq: number
  server_epoch?: string
}

export interface TimelineDetailResponse {
  block: TimelineBlock
  server_epoch?: string
}

export async function fetchTimeline(
  channel: string,
  chatID: string,
  opts?: { beforeSeq?: number; afterSeq?: number; limit?: number },
): Promise<TimelinePageResponse> {
  const data = await postAPI<Partial<TimelinePageResponse>>('/api/timeline', {
    channel,
    chat_id: chatID,
    ...(opts?.beforeSeq !== undefined ? { before_seq: opts.beforeSeq } : {}),
    ...(opts?.afterSeq !== undefined ? { after_seq: opts.afterSeq } : {}),
    ...(opts?.limit !== undefined ? { limit: opts.limit } : {}),
  })
  return {
    blocks: Array.isArray(data?.blocks) ? data.blocks : [],
    has_more: Boolean(data?.has_more),
    head_seq: typeof data?.head_seq === 'number' ? data.head_seq : 0,
    server_epoch: typeof data?.server_epoch === 'string' ? data.server_epoch : undefined,
  }
}

export async function fetchTimelineDetail(
  channel: string,
  chatID: string,
  seq: number,
): Promise<TimelineDetailResponse> {
  return postAPI<TimelineDetailResponse>('/api/timeline/detail', {
    channel,
    chat_id: chatID,
    seq,
  })
}

/** Upload response (channel/web/web_file.go handleCloudUpload). */
export interface UploadResponse {
  upload_key?: string
  name?: string
  size?: number
  mime?: string
  sha256?: string
  kind?: 'image' | 'video' | 'audio' | 'pdf' | 'file'
  duration_sec?: number
}

/** Fetch conversation history through the Web-only snapshot API.
 *  limit: max user turns (default 30, server-side default).
 *  beforeId: pagination cursor — return messages older than this id. */
export async function fetchHistory(
  _ws: WSConnection,
  session?: SessionSelector | null,
  opts?: { limit?: number; beforeId?: number; afterId?: number; aroundId?: number; aroundTurnId?: number; snapshotTenantID?: number },
): Promise<HistoryResponse> {
  return postAPI<HistoryResponse>('/api/history', {
    ...sessionBody(session),
    ...(opts?.limit ? { limit: opts.limit } : {}),
    ...(opts?.beforeId ? { before_id: opts.beforeId } : {}),
    ...(opts?.afterId ? { after_id: opts.afterId } : {}),
    ...(opts?.aroundId ? { around_id: opts.aroundId } : {}),
    ...(opts?.aroundTurnId ? { around_turn_id: opts.aroundTurnId } : {}),
    ...(opts?.snapshotTenantID ? { snapshot_tenant_id: opts.snapshotTenantID } : {}),
  })
}

export async function fetchCwd(session?: SessionSelector | null): Promise<{ dir?: string; todos?: TodoItem[] }> {
  const status = await postAPI<{ cwd?: string; todos?: TodoItem[] }>('/api/session/status', sessionBody(session))
  return { dir: status.cwd, todos: status.todos }
}

/* ---------------------------------------------------------------------------
 * 展示区域（region）分页 + 迭代详情按需取回（见 docs/plan-history-fold-windowing.md
 * §3.2 D2 / §3.3 D3）。
 *
 * 两个端点都返回 `{ok, data}` 信封（`writeJSON` 把扁平平铺成 data）—— 与
 * /api/history 完全同一条解析路径（`postAPI` 只还 `data`）。
 * ------------------------------------------------------------------------- */

/** /api/regions 的 data 形状（protocol.HistoryMessage 迭代数组 + 剩余计数）。 */
interface RegionsData {
  iterations?: unknown[]
  regions_before?: number
  changed_files?: { path: string; added: number; removed: number }[]
  artifacts?: {
    id?: string
    slug?: string
    title?: string
    summary?: string
    file_name?: string
    kind?: string
    version?: number
    request_feedback?: boolean
  }[]
}

/** 向**更旧**方向取一个展示区域段（段边界对齐 `mergeToolRuns` 区域 ⇒ 永不劈开工具组）。
 *
 *  @param beforeIteration 当前窗口**最早**迭代号（前端从已加载迭代读）—— 服务端返回
 *                         `iteration < before_iteration` 的整段。
 *  @param regionLimit     段内区域数上限（服务端另有硬上限）。
 *  @returns `iterations`：该段迭代（轻字段形态，经 `normalizeWebIteration` 归一 ——
 *           全项目迭代解析的唯一收口）；`regionsBefore`：仍剩更早区域数（0 = 该 turn 到顶）。
 */
export async function fetchRegions(
  _ws: WSConnection,
  opts: { channel: string; chatID: string; turnID: number; beforeIteration: number; regionLimit?: number },
): Promise<{ iterations: WebIteration[]; regionsBefore: number }> {
  const data = await postAPI<RegionsData>('/api/regions', {
    channel: opts.channel,
    chat_id: opts.chatID,
    turn_id: opts.turnID,
    before_iteration: opts.beforeIteration,
    region_limit: opts.regionLimit,
  })
  const raw = Array.isArray(data?.iterations) ? data.iterations : []
  return {
    iterations: raw.map(normalizeWebIteration).filter((x): x is WebIteration => x !== null),
    regionsBefore: typeof data?.regions_before === 'number' ? data.regions_before : 0,
  }
}

/** 取单个迭代的**完整**数据（浮层打开时调用；`toolsFolded` 迭代的详情 hydrate）。
 *
 *  响应 data = 一个完整 HistoryIteration 本体（与 `HistMsg.iterations[]` 元素同形状 ——
 *  `normalizeWebIteration` 的输入）；`toolsFolded` 为 false（详情字段齐全）。
 *  调用方拿它走 `iterations_loaded` 事件 → `mergeIterations` **同号覆盖**（迭代号不变）。
 *
 *  @returns null = 后端返回了无法解析的数据（调用方保持轻字段渲染，不炸浮层）。 */
export async function fetchIterationDetail(
  _ws: WSConnection,
  opts: { channel: string; chatID: string; turnID: number; iteration: number },
): Promise<WebIteration | null> {
  const data = await postAPI<unknown>('/api/iteration_detail', {
    channel: opts.channel,
    chat_id: opts.chatID,
    turn_id: opts.turnID,
    iteration: opts.iteration,
  })
  // 形状判别（不做静默兜底）：本体直接归一；若后端包一层 `{iteration: {...}}`
  // （字段名与迭代号同名 → 类型可判别）也接受，避免 envelope 漂移造成静默 null。
  const rec =
    data !== null && typeof data === 'object' && !Array.isArray(data) &&
    typeof (data as Record<string, unknown>).iteration === 'object'
      ? (data as Record<string, unknown>).iteration
      : data
  return normalizeWebIteration(rec)
}

export interface HistoryTurnOutline {
  seq: number
  turn_id: number
  db_id: number
  user_text: string
  assistant_text?: string
  timestamp: string
}

/** Fetch lightweight paginated user-turn outline across the session (supports dynamic older-page loading via beforeID). */
export async function fetchHistoryOutline(
  session: SessionSelector,
  opts: { limit?: number; beforeID?: number } = {},
): Promise<{ turns: HistoryTurnOutline[]; total: number; hasMore: boolean }> {
  const data = await postAPI<{ turns?: HistoryTurnOutline[]; total?: number; has_more?: boolean }>('/api/history/outline', {
    channel: session.channel,
    chat_id: session.chatID,
    limit: opts.limit ?? 60,
    ...(opts.beforeID && opts.beforeID > 0 ? { before_id: opts.beforeID } : {}),
  })
  return {
    turns: Array.isArray(data?.turns) ? data.turns : [],
    total: typeof data?.total === 'number' ? data.total : 0,
    hasMore: data?.has_more === true,
  }
}

export async function setCwd(session: SessionSelector, dir: string): Promise<{ dir?: string }> {
  await postAPI('/api/rpc', {
    method: 'set_cwd',
    // force=true：这是**显式用户动作**（新建会话弹窗 / 会话信息里改路径）——
    // 服务端必须原样采用传入路径，绝不能被既有 cwd 或自动推断值顶掉。
    // 2026-09-16 用户要求原话：「我传的是什么路径就得是什么路径，而不是给我转换」。
    params: { channel: session.channel, chat_id: session.chatID, dir, force: true },
  })
  return { dir }
}

/** Set a goal for the session (direct RPC, does not trigger a Run). */
export async function setGoal(session: SessionSelector, objective: string): Promise<void> {
  await postAPI('/api/rpc', {
    method: 'set_goal',
    params: { channel: session.channel, chat_id: session.chatID, objective },
  })
}

/** Replace the TODO list for the session (user edit: rename / toggle / delete).
 *  Direct RPC — does not trigger a Run. The backend persists the list and emits
 *  a progress event carrying it, so every client refreshes from one source. */
export async function updateTodos(
  session: SessionSelector,
  todos: { text: string; status: string }[],
): Promise<void> {
  await postAPI('/api/rpc', {
    method: 'set_todos',
    params: { channel: session.channel, chat_id: session.chatID, todos },
  })
}

/** Get the current goal for the session. */
export async function getGoal(session: SessionSelector): Promise<{ objective: string; status: string; summary?: string } | null> {
  return postAPI('/api/rpc', {
    method: 'get_goal',
    params: { channel: session.channel, chat_id: session.chatID },
  })
}

/**
 * Get the authoritative pending AskUser prompt for the session (null when no
 * prompt is pending). The RPC resolves through the same persisted
 * ask_question/ask_answer records the server uses for delivery admission, so it
 * is the DB authority — NOT a client cache. Used to hydrate the panel when the
 * live ask_user event was missed (the session had no SSE subscription while the
 * ask was published, the event was evicted from the replay ring, ...).
 */
export async function getPendingAskUser(session: SessionSelector): Promise<AskUserProgressPayload | null> {
  return postAPI('/api/rpc', {
    method: 'get_pending_ask_user',
    params: { channel: session.channel, chat_id: session.chatID },
  })
}

/** Server payload for a pending AskUser prompt (snake_case, wire contract). */
export interface AskUserProgressPayload {
  request_id?: string
  questions?: Array<{
    question?: string
    options?: string[]
    multi_select?: boolean
    allow_other?: boolean
  }>
}

/** Clear the goal for the session. */
export async function clearGoal(session: SessionSelector): Promise<void> {
  await postAPI('/api/rpc', {
    method: 'clear_goal',
    params: { channel: session.channel, chat_id: session.chatID },
  })
}

export async function fetchCronTasks<T>(session: SessionSelector): Promise<T[]> {
  const data = await postAPI<{ tasks?: T[] }>('/api/cron/list', sessionBody(session))
  return data.tasks ?? []
}

/** Delete a scheduled task owned by this session (Tasks panel ✕).
 *  Session-scoped server-side: a job belonging to another session reports
 *  removed=false instead of being deleted. */
export async function removeCronTask(session: SessionSelector, jobID: string): Promise<boolean> {
  const data = await postAPI<{ removed?: boolean }>('/api/cron/remove', {
    ...sessionBody(session),
    job_id: jobID,
  })
  return data.removed === true
}

export interface RawBgTask {
  id: string
  kind?: string
  command: string
  status: string
  started_at: string
  finished_at?: string
  exit_code: number
  error?: string
  output_preview?: string
  output?: string
  log_bytes?: number
}

export interface TasksListRequest {
  status?: 'all' | 'running' | 'history'
  limit?: number
  cursor?: string
  include_output?: boolean
}

export interface TasksListResponse<T = RawBgTask> {
  background_tasks: T[]
  running_tasks?: T[]
  history_tasks?: T[]
  total_history?: number
  has_more?: boolean
  next_cursor?: string
}

export interface TaskLogResponse {
  task_id: string
  command: string
  status: string
  exit_code: number
  error?: string
  content: string
  start_offset: number
  end_offset: number
  total_bytes: number
  has_more_before: boolean
}

export interface SessionAgentItem {
  agent_key: string
  parent_channel?: string
  parent_chat_id?: string
  role_name: string
  instance: string
  task?: string
  status: string
  updated_at: string
  last_reply_at?: string
  created_at?: string
  last_reply?: string
}

export interface AgentsListResponse {
  items: SessionAgentItem[]
  active_items?: SessionAgentItem[]
  active_count?: number
  total: number
  total_history?: number
  has_more?: boolean
  next_cursor?: string
  include_unloaded: boolean
}

async function getAPI<T>(endpoint: string, signal?: AbortSignal): Promise<T> {
  const response = await backendFetch(endpoint, {
    method: 'GET',
    headers: { Accept: 'application/json' },
    signal,
  })
  const envelope = await readEnvelope<T>(response)
  if (!response.ok || !envelope.ok) {
    const error = envelope.error
    throw new APIError(
      error?.message || `request failed with status ${response.status}`,
      error?.code || 'invalid_response',
      response.status,
    )
  }
  return envelope.data as T
}

export async function fetchTasksList<T = RawBgTask>(
  session: SessionSelector,
  opts?: TasksListRequest,
): Promise<TasksListResponse<T>> {
  const data = await postAPI<Partial<TasksListResponse<T>>>('/api/tasks/list', {
    ...sessionBody(session),
    ...(opts?.status ? { status: opts.status } : {}),
    ...(opts?.limit !== undefined ? { limit: opts.limit } : {}),
    ...(opts?.cursor ? { cursor: opts.cursor } : {}),
    ...(opts?.include_output !== undefined ? { include_output: opts.include_output } : {}),
  })
  return {
    background_tasks: data.background_tasks ?? [],
    running_tasks: data.running_tasks,
    history_tasks: data.history_tasks,
    total_history: data.total_history,
    has_more: data.has_more,
    next_cursor: data.next_cursor,
  }
}

export async function fetchBackgroundTasks<T>(session: SessionSelector): Promise<T[]> {
  const data = await postAPI<{ background_tasks?: T[] }>('/api/tasks/list', sessionBody(session))
  return data.background_tasks ?? []
}

export async function fetchTaskLog(
  session: SessionSelector,
  taskID: string,
  opts?: { tail?: number; beforeOffset?: number; signal?: AbortSignal },
): Promise<TaskLogResponse> {
  const qs = new URLSearchParams({
    channel: session.channel,
    chat_id: session.chatID,
    task_id: taskID,
    tail: String(opts?.tail ?? 131072),
  })
  if (opts?.beforeOffset !== undefined) {
    qs.set('before_offset', String(opts.beforeOffset))
  }
  return getAPI<TaskLogResponse>(`/api/tasks/log?${qs.toString()}`, opts?.signal)
}

export async function fetchSessionAgents(opts?: {
  parentChannel?: string
  parentChatID?: string
  status?: 'all' | 'active' | 'history'
  includeUnloaded?: boolean
  limit?: number
  cursor?: string
  signal?: AbortSignal
}): Promise<AgentsListResponse> {
  const qs = new URLSearchParams()
  if (opts?.parentChannel) qs.set('parent_channel', opts.parentChannel)
  if (opts?.parentChatID) qs.set('parent_chat_id', opts.parentChatID)
  if (opts?.status) qs.set('status', opts.status)
  if (opts?.includeUnloaded !== undefined) qs.set('include_unloaded', String(opts.includeUnloaded))
  if (opts?.limit !== undefined) qs.set('limit', String(opts.limit))
  if (opts?.cursor) qs.set('cursor', opts.cursor)
  const query = qs.toString()
  return getAPI<AgentsListResponse>(`/api/agents${query ? `?${query}` : ''}`, opts?.signal)
}

export async function fetchCommands<T>(): Promise<T[]> {
  const commands = await postAPI<Array<string | T>>('/api/rpc', {
    method: 'list_command_names',
    params: {},
  })
  return commands.map((command) => (typeof command === 'string' ? ({ name: command } as T) : command))
}

export async function fetchSessionSubscription(session: SessionSelector): Promise<Record<string, string>> {
  return postAPI<Record<string, string>>('/api/rpc', {
    method: 'get_session_subscription',
    params: sessionBody(session),
  })
}

export async function rewindHistory<T>(session: SessionSelector, historyID: number): Promise<T> {
  return postAPI<T>('/api/history/rewind', {
    channel: session.channel,
    chat_id: session.chatID,
    history_id: historyID,
  })
}

export async function forkChatSession(req: {
  sourceChannel: string
  sourceChatID: string
  label?: string
  uptoHistoryID?: number
  mode?: 'fork' | 'side'
}): Promise<ChatForkResponse> {
  return postAPI<ChatForkResponse>('/api/chats/fork', {
    source_channel: req.sourceChannel,
    source_chat_id: req.sourceChatID,
    label: req.label ?? '',
    ...(req.uptoHistoryID && req.uptoHistoryID > 0 ? { upto_history_id: req.uptoHistoryID } : {}),
    ...(req.mode ? { mode: req.mode } : {}),
  })
}

export async function promoteSideSession(session: SessionSelector, label?: string): Promise<void> {
  await postAPI<{ ok?: boolean }>('/api/chats/promote', {
    channel: session.channel,
    chat_id: session.chatID,
    ...(label ? { label } : {}),
  })
}

export async function fetchChatLineage(session: SessionSelector): Promise<ChatLineageResponse> {
  return postAPI<ChatLineageResponse>('/api/chats/lineage', {
    channel: session.channel,
    chat_id: session.chatID,
  })
}

export async function switchRewindBranch(session: SessionSelector, targetTenantID: number): Promise<void> {
  await postAPI<{ ok?: boolean }>('/api/chats/switch-branch', {
    channel: session.channel,
    chat_id: session.chatID,
    target_tenant_id: targetTenantID,
  })
}

export async function renameLineageBranch(session: SessionSelector, targetTenantID: number, label: string): Promise<void> {
  await postAPI<{ ok?: boolean }>('/api/chats/rename-branch', {
    channel: session.channel,
    chat_id: session.chatID,
    target_tenant_id: targetTenantID,
    label,
  })
}

export async function deleteRewindBranch(session: SessionSelector, targetTenantID: number): Promise<void> {
  await postAPI<{ ok?: boolean }>('/api/chats/delete-branch', {
    channel: session.channel,
    chat_id: session.chatID,
    target_tenant_id: targetTenantID,
  })
}

export async function promoteRewindBranch(
  session: SessionSelector,
  targetTenantID: number,
  label?: string,
): Promise<ChatForkResponse> {
  return postAPI<ChatForkResponse>('/api/chats/promote-branch', {
    channel: session.channel,
    chat_id: session.chatID,
    target_tenant_id: targetTenantID,
    ...(label ? { label } : {}),
  })
}

// ---------------------------------------------------------------------------
// Session import/export (xbot portable session format)
// ---------------------------------------------------------------------------

/** Portable session format for import/export (Codex-interoperable shape). */
export interface ExportedSession {
  id: string
  model?: string
  system_instructions?: string
  messages: ExportedMessage[]
  usage?: { input_tokens?: number; output_tokens?: number; total_tokens?: number }
  created_at?: string
  updated_at?: string
  /** Complete append-only history rows (xbot extension, lossless restore). */
  records?: ExportedRecord[]
}

export interface ExportedMessage {
  role: string
  content: string | Array<{ type: string; text?: string }>
  reasoning?: string
  detail?: string
  tool_calls?: Array<{ id: string; type: string; function: { name: string; arguments: string } }>
  tool_call_id?: string
  name?: string
  timestamp?: string
}

export interface ExportedRecord {
  history_id: number
  record_type: string
  target_history_id?: number
  record_data?: unknown
  role?: string
  content?: string
  tool_call_id?: string
  tool_name?: string
  tool_arguments?: string
  tool_calls?: unknown
  detail?: string
  reasoning?: string
  display_only?: boolean
  turn_id?: number
  created_at?: string
}

/** Export a session as portable JSON. Returns the full session object. */
export async function exportSession(session: SessionSelector): Promise<ExportedSession> {
  return postAPI<ExportedSession>('/api/rpc', {
    method: 'export_session',
    params: sessionBody(session),
  })
}

/** Export format options for downloadSession. */
export type ExportFormat = 'native' | 'openai' | 'codex' | 'benchmark' | 'multica'

// ---------------------------------------------------------------------------
// Benchmark JSONL format (HLE / mint-bench compatible).
// Mirrors protocol.DemoRecord — one JSON object per line.
// ---------------------------------------------------------------------------

export interface DemoPart {
  part_kind: string // user-prompt | thinking | text | tool-call | tool-return
  content: string
  tool_name: string
  tool_call_id: string
  args: string
}

export interface DemoMessage {
  kind: string // request | response
  parts: DemoPart[]
}

export interface DemoRecord {
  uuid: string
  question: string
  answer: string
  domain: string
  messages: DemoMessage[]
  correct: boolean
  judge_applied: boolean
}

/**
 * Export a session and trigger a browser download in the specified format.
 * - native: xbot portable JSON (full ExportedSession with records)
 * - openai: OpenAI Chat Completions request body ({model, messages:[...]})
 * - codex: Codex JSONL (one JSON object per line, Codex CLI session format)
 * - benchmark: HLE / mint-bench JSONL (one record per user turn, with
 *   uuid/question/answer/domain/messages/correct/judge_applied)
 */
export async function exportSessionFile(session: SessionSelector, format: ExportFormat = 'native'): Promise<{ filename: string; content: string; mime: string }> {
  let content: string
  let mime: string
  let ext: string

  if (format === 'benchmark') {
    // Benchmark JSONL comes from the dedicated RPC (per-turn records).
    const res = await postAPI<{ records?: DemoRecord[]; count?: number }>('/api/rpc', {
      method: 'export_session_jsonl',
      params: sessionBody(session),
    })
    const records = res.records ?? []
    content = records.map((r) => JSON.stringify(r)).join('\n') + (records.length ? '\n' : '')
    mime = 'application/x-jsonlines'
    ext = 'jsonl'
  } else {
    const data = await exportSession(session)
    switch (format) {
    case 'openai': {
      // Construct an OpenAI Chat Completions API request body.
      const messages: Array<Record<string, unknown>> = []
      if (data.system_instructions) {
        messages.push({ role: 'system', content: data.system_instructions })
      }
      for (const msg of data.messages) {
        const entry: Record<string, unknown> = { role: msg.role, content: typeof msg.content === 'string' ? msg.content : msg.content }
        if (msg.tool_calls?.length) {
          entry.tool_calls = msg.tool_calls
        }
        if (msg.tool_call_id) {
          entry.tool_call_id = msg.tool_call_id
        }
        if (msg.name) {
          entry.name = msg.name
        }
        messages.push(entry)
      }
      const requestBody = {
        model: data.model || 'gpt-4o',
        messages,
      }
      content = JSON.stringify(requestBody, null, 2)
      mime = 'application/json'
      ext = 'json'
      break
    }
    case 'codex': {
      // Codex JSONL: one JSON object per line. Each line is a message
      // in Codex CLI session format with type/role/content.
      const lines: string[] = []
      if (data.system_instructions) {
        lines.push(JSON.stringify({
          type: 'message',
          role: 'system',
          content: [{ type: 'input_text', text: data.system_instructions }],
        }))
      }
      for (const msg of data.messages) {
        const text = typeof msg.content === 'string' ? msg.content : JSON.stringify(msg.content)
        const contentPart = msg.role === 'assistant'
          ? { type: 'output_text', text }
          : { type: 'input_text', text }
        const entry: Record<string, unknown> = {
          type: 'message',
          role: msg.role,
          content: [contentPart],
        }
        if (msg.reasoning) {
          entry.reasoning = msg.reasoning
        }
        if (msg.tool_calls?.length) {
          entry.tool_calls = msg.tool_calls
        }
        if (msg.tool_call_id) {
          entry.tool_call_id = msg.tool_call_id
        }
        if (msg.name) {
          entry.name = msg.name
        }
        lines.push(JSON.stringify(entry))
      }
      content = lines.join('\n')
      mime = 'application/x-jsonlines'
      ext = 'jsonl'
      break
    }
    case 'multica': {
      // Multica JSONL: one JSON object per line, with parentId chain.
      // Format: {type, id, parentId, timestamp, message?: {role, content: [{type, text?}], ...}}
      // Types: session, model_change, thinking_level_change, message
      const lines: string[] = []
      // Session header
      lines.push(JSON.stringify({
        type: 'session',
        version: 3,
        id: data.id || crypto.randomUUID(),
        timestamp: data.created_at || new Date().toISOString(),
        cwd: '',
      }))
      // Model change
      if (data.model) {
        lines.push(JSON.stringify({
          type: 'model_change',
          id: crypto.randomUUID().slice(0, 8),
          parentId: null,
          timestamp: data.created_at || new Date().toISOString(),
          provider: 'macaronai',
          modelId: data.model,
        }))
      }
      // Messages with parentId chain
      let prevId: string | null = null
      for (const msg of data.messages) {
        const id = crypto.randomUUID().slice(0, 8)
        const ts = msg.timestamp || new Date().toISOString()
        // Build content parts in Multica format
        const contentParts: unknown[] = []
        // Reasoning → thinking part
        if (msg.reasoning) {
          contentParts.push({ type: 'thinking', thinking: msg.reasoning })
        }
        // Tool calls → toolCall parts
        if (msg.tool_calls?.length) {
          for (const tc of msg.tool_calls) {
            let args: unknown = tc.function.arguments
            try { args = JSON.parse(tc.function.arguments) } catch { /* keep string */ }
            contentParts.push({
              type: 'toolCall',
              id: tc.id,
              name: tc.function.name,
              arguments: args,
            })
          }
        }
        // Text content
        if (typeof msg.content === 'string' && msg.content) {
          contentParts.push({ type: 'text', text: msg.content })
        } else if (Array.isArray(msg.content)) {
          for (const part of msg.content) {
            if (part.type === 'text' && part.text) {
              contentParts.push({ type: 'text', text: part.text })
            }
          }
        }
        // Tool result
        if (msg.tool_call_id) {
          const entry: Record<string, unknown> = {
            type: 'message',
            id,
            parentId: prevId,
            timestamp: ts,
            message: {
              role: 'toolResult',
              toolCallId: msg.tool_call_id,
              toolName: msg.name || '',
              content: contentParts.length > 0 ? contentParts : [{ type: 'text', text: typeof msg.content === 'string' ? msg.content : '' }],
              isError: false,
              timestamp: Date.now(),
            },
          }
          lines.push(JSON.stringify(entry))
        } else {
          const entry: Record<string, unknown> = {
            type: 'message',
            id,
            parentId: prevId,
            timestamp: ts,
            message: {
              role: msg.role,
              content: contentParts.length > 0 ? contentParts : [{ type: 'text', text: typeof msg.content === 'string' ? msg.content : '' }],
              timestamp: Date.now(),
            },
          }
          lines.push(JSON.stringify(entry))
        }
        prevId = id
      }
      content = lines.join('\n') + '\n'
      mime = 'application/x-jsonlines'
      ext = 'jsonl'
      break
    }
    default: {
      // native: full xbot portable JSON
      content = JSON.stringify(data, null, 2)
      mime = 'application/json'
      ext = 'json'
      break
    }
    }
  }

  // Sanitize the session label for filename
  const label = (session.chatID || 'session').replace(/[^a-zA-Z0-9_-]/g, '_').slice(0, 60)
  const filename = `${label}.${ext}`
  return { filename, content, mime }
}

function downloadBlob(blob: Blob, filename: string): void {
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = filename
  document.body.appendChild(a)
  try { a.click() } finally {
    a.remove()
    setTimeout(() => URL.revokeObjectURL(url), 1000)
  }
}

export async function downloadSession(session: SessionSelector, format: ExportFormat = 'native'): Promise<void> {
  const file = await exportSessionFile(session, format)
  downloadBlob(new Blob([file.content], { type: `${file.mime};charset=utf-8` }), file.filename)
}

function sanitizeArchiveLabel(raw: string): string {
  let out = ''
  for (const ch of raw) {
    out += ch.charCodeAt(0) < 0x20 || '\\/:*?"<>|'.includes(ch) ? '_' : ch
  }
  return out.replace(/^\.+/, '_').slice(0, 80) || 'session'
}

/** Channel-qualified exports, one file per session, one ZIP download. Failures stay available for retry. */
export async function downloadSessionsArchive(sessions: Array<SessionSelector & { label?: string }>, format: ExportFormat): Promise<{ succeeded: string[]; failed: string[] }> {
  const files: ZipFile[] = []
  const succeeded: string[] = [], failed: string[] = []
  for (const [index, session] of sessions.entries()) {
    const key = sessionKey(session)
    try {
      const file = await exportSessionFile(session, format)
      const label = sanitizeArchiveLabel(session.label || session.chatID)
      const channel = session.channel.replace(/[^a-zA-Z0-9_-]/g, '_') || 'web'
      const extension = file.filename.split('.').pop()
      files.push({ name: `${String(index + 1).padStart(4, '0')}-${channel}-${label}.${extension}`, bytes: new TextEncoder().encode(file.content) })
      succeeded.push(key)
    } catch { failed.push(key) }
  }
  if (files.length) downloadBlob(new Blob([createStoredZip(files)], { type: 'application/zip' }), 'xbot-sessions.zip')
  return { succeeded, failed }
}

/** Import a portable session into an existing (or new) chat. */
export async function importSession(session: SessionSelector, data: ExportedSession): Promise<{ imported: number }> {
  return postAPI<{ imported: number }>('/api/rpc', {
    method: 'import_session',
    params: { channel: session.channel, chat_id: session.chatID, session: data },
  })
}

/** Continue an active interactive SubAgent without generic inbound routing. */
export async function continueInteractiveSession(ws: WSConnection, fullKey: string, content: string): Promise<void> {
  await ws.rpc('continue_interactive_session', { full_key: fullKey, content })
}

/** Upload a single file; returns the server-issued upload key + metadata.
 * XHR-based（fetch 无上传进度事件）——onProgress 收到 (loaded, total) 字节数，驱动
 * 粘贴/拖拽上传的 per-file 进度提示（"上传卡住 spin 很久"修复）。
 * 响应 envelope 与 postAPI 同语义（{ok, data, error}）。 */
export async function uploadFile(
  file: File,
  onProgress?: (loaded: number, total: number) => void,
): Promise<UploadResponse> {
  return new Promise<UploadResponse>((resolve, reject) => {
    const xhr = new XMLHttpRequest()
    if (previewEnabled() && !getPreviewToken()) {
      reject(new Error('preview-not-connected'))
      return
    }
    xhr.open('POST', backendUrl('/api/files/upload'))
    if (previewEnabled()) {
      xhr.withCredentials = false
      xhr.setRequestHeader('Authorization', `Bearer ${getPreviewToken()}`)
    }
    xhr.responseType = 'json'
    xhr.setRequestHeader('Accept', 'application/json')
    if (onProgress) {
      xhr.upload.onprogress = (e) => {
        if (e.lengthComputable) onProgress(e.loaded, e.total)
      }
    }
    xhr.onload = () => {
      const env = (xhr.response ?? {}) as {
        ok?: boolean
        data?: UploadResponse
        error?: { message?: string; code?: string }
      }
      if (xhr.status >= 200 && xhr.status < 300 && env.ok) {
        if (!env.data?.upload_key) {
          reject(new APIError('upload response missing upload_key', 'invalid_response', xhr.status))
          return
        }
        resolve(env.data)
        return
      }
      reject(new APIError(
        env.error?.message || `upload failed with status ${xhr.status}`,
        env.error?.code || 'invalid_response',
        xhr.status,
      ))
    }
    xhr.onerror = () => reject(new APIError('上传失败（网络错误）', 'network_error', 0))
    xhr.ontimeout = () => reject(new APIError('上传超时', 'timeout', 0))
    const form = new FormData()
    form.append('file', file)
    xhr.send(form)
  })
}

/** Install a single-plugin zip via multipart upload (no OSS round-trip). */
export async function installPluginFile(file: File): Promise<{ id: string; dir: string }> {
  const form = new FormData()
  form.append('file', file)
  return postAPI<{ id: string; dir: string }>('/api/plugin/install-file', form)
}

interface SessionStatusResponse<CronTask, BackgroundTask> {
  tasks?: CronTask[]
  background_tasks?: BackgroundTask[]
  token_usage?: Record<string, unknown>
  cwd?: string
}

export function fetchSessionStatus<CronTask = unknown, BackgroundTask = unknown>(
  session: SessionSelector,
): Promise<SessionStatusResponse<CronTask, BackgroundTask>> {
  return postAPI('/api/session/status', sessionBody(session))
}

function sessionBody(session?: SessionSelector | null): {
  channel?: string
  chat_id?: string
} {
  if (!session) return {}
  return { channel: session.channel, chat_id: session.chatID }
}

/* ---------------------------------------------------------------------------
 * LLM Subscription & Model Management RPCs (Spec D — LLM 配置设计).
 *
 * All calls go through WSConnection.rpc → POST /api/rpc. The backend resolves
 * sender_id from the auth context, so we never pass it in params.
 * ------------------------------------------------------------------------- */

// ── Subscription CRUD ──

export async function listSubscriptions(ws: WSConnection): Promise<Subscription[]> {
  return ws.rpc<Subscription[]>('list_subscriptions', {})
}

export async function addSubscription(
  ws: WSConnection,
  sub: {
    name: string
    provider: string
    base_url: string
    api_key: string
    model: string
    active?: boolean
    api_type?: string
  },
): Promise<void> {
  await ws.rpc('add_subscription', {
    sub: {
      id: '',
      name: sub.name,
      provider: sub.provider,
      base_url: sub.base_url,
      api_key: sub.api_key,
      model: sub.model,
      active: sub.active ?? false,
      max_output_tokens: 0,
      thinking_mode: '',
      api_type: sub.api_type ?? '',
    },
  })
}

export async function updateSubscription(
  ws: WSConnection,
  id: string,
  sub: {
    name: string
    provider: string
    base_url: string
    api_key: string
    model: string
    active?: boolean
    max_output_tokens?: number
    thinking_mode?: string
    api_type?: string
  },
): Promise<void> {
  await ws.rpc('update_subscription', {
    id,
    sub: {
      name: sub.name,
      provider: sub.provider,
      base_url: sub.base_url,
      api_key: sub.api_key,
      model: sub.model,
      active: sub.active ?? false,
      max_output_tokens: sub.max_output_tokens ?? 0,
      thinking_mode: sub.thinking_mode ?? '',
      api_type: sub.api_type ?? '',
    },
  })
}

export async function removeSubscription(ws: WSConnection, id: string): Promise<void> {
  await ws.rpc('remove_subscription', { id })
}

export async function renameSubscription(ws: WSConnection, id: string, name: string): Promise<void> {
  await ws.rpc('rename_subscription', { id, name })
}

export async function setDefaultSubscription(ws: WSConnection, id: string, chatID?: string): Promise<void> {
  await ws.rpc('set_default_subscription', { id, chat_id: chatID ?? '' })
}

export async function setSubscriptionEnabled(ws: WSConnection, subID: string, enabled: boolean): Promise<void> {
  await ws.rpc('set_subscription_enabled', { sub_id: subID, enabled })
}

// ── Model Management ──

export async function updatePerModelConfig(ws: WSConnection, id: string, model: string, config: PerModelConfig): Promise<void> {
  await ws.rpc('update_per_model_config', { id, model, config })
}

export async function setModelEnabled(ws: WSConnection, subID: string, model: string, enabled: boolean): Promise<void> {
  await ws.rpc('set_model_enabled', { sub_id: subID, model, enabled })
}

export async function removeModel(ws: WSConnection, subID: string, model: string): Promise<void> {
  await ws.rpc('remove_model', { sub_id: subID, model })
}

export async function upsertModel(ws: WSConnection, subID: string, model: string, maxContext = 0, maxOutput = 0, apiType = ''): Promise<void> {
  await ws.rpc('upsert_model', {
    sub_id: subID,
    model,
    max_context: maxContext,
    max_output: maxOutput,
    api_type: apiType,
  })
}

// ── Model Selection & Query ──

export async function selectModel(ws: WSConnection, channel: string, subID: string, model: string, chatID: string): Promise<void> {
  await ws.rpc('select_model', {
    sub_id: subID,
    model,
    chat_id: chatID,
    channel,
  })
}

export async function listAllModelEntries(ws: WSConnection): Promise<ModelEntry[]> {
  return ws.rpc<ModelEntry[]>('list_all_model_entries', {})
}

export async function refreshModelEntries(ws: WSConnection): Promise<ModelEntry[]> {
  return ws.rpc<ModelEntry[]>('refresh_model_entries', {})
}

export async function getSessionSubscription(ws: WSConnection, channel: string, chatID: string): Promise<{ subscription_id?: string; model?: string }> {
  return ws.rpc<{ subscription_id?: string; model?: string }>('get_session_subscription', {
    channel,
    chat_id: chatID,
  })
}

export async function getContextUsage(ws: WSConnection, channel: string, chatID: string): Promise<ContextUsage> {
  return ws.rpc<ContextUsage>('get_context_usage', {
    channel,
    chat_id: chatID,
  })
}

// ── User-Level Settings ──

export async function getUserThinkingMode(ws: WSConnection): Promise<string> {
  return ws.rpc<string>('get_user_thinking_mode', {})
}

export async function setUserThinkingMode(ws: WSConnection, mode: string): Promise<void> {
  await ws.rpc('set_user_thinking_mode', { mode })
}

export async function getLLMConcurrency(ws: WSConnection): Promise<number> {
  return ws.rpc<number>('get_llm_concurrency', {})
}

export async function setLLMConcurrency(ws: WSConnection, personal: number): Promise<void> {
  await ws.rpc('set_llm_concurrency', { personal })
}

// ── Tier Config (via generic settings RPC) ──

export async function getSettings(ws: WSConnection, namespace: string): Promise<Record<string, string>> {
  return ws.rpc<Record<string, string>>('get_settings', {
    namespace,
    sender_id: '',
  })
}

export async function setSetting(ws: WSConnection, namespace: string, key: string, value: string): Promise<void> {
  await ws.rpc('set_setting', { namespace, sender_id: '', key, value })
}

export interface WebSearchTestHit {
  title: string
  url: string
  snippet: string
  published_at?: string
  source: string
}

export interface WebSearchTestResponse {
  query: string
  hits: WebSearchTestHit[]
  providers_used: string[]
  fallback_errors?: string[]
  elapsed_ms: number
}

export async function testWebSearch(
  ws: WSConnection,
  params: { query?: string; provider?: string; searxng_url?: string } = {},
): Promise<WebSearchTestResponse> {
  return ws.rpc<WebSearchTestResponse>('test_web_search', params)
}

// ── Masked API Key Utility ──

/**
 * Check if an API key string is a masked value (contains '****').
 * Used to detect unchanged API keys from the server's masked response.
 * Per the Spec: "如果输入值与 masked 格式匹配，则保留原 key 不发送".
 */
export function isMaskedAPIKey(key: string): boolean {
  return key.includes('****')
}
