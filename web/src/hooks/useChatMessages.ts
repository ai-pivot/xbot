/**
 * useChatMessages — owns the committed chat message list for one Agent panel
 * (Spec 3/4 §3.8, §3.7).
 *
 * Responsibilities:
 *   - load history via /api/history and normalize rows into ChatMessage[]
 *     (parsing the pre-parsed `iterations` into WebIteration snapshots)
 *   - expose send / cancel / upload through the REST connection adapter
 *   - append a committed assistant message when useProgressStream finalizes a
 *     run (onAssistantComplete), and echo user messages on send
 *   - dedup messages by (turnID, role) when turnID > 0 — prevents duplicate
 *     messages from PhaseDone + handleAgentMessage racing
 *
 * The hook does NOT own live streaming — that lives in useProgressStream. The
 * split keeps the high-frequency token stream out of the committed-list state
 * so the virtualized list only re-renders on real list changes (load / send /
 * finalize), never per token.
 */
import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react'
import { toast } from 'sonner'

import {
  fetchHistory,
  uploadFile,
  type HistMsg,
  type HistProgress,
  type UploadResponse,
} from '@/components/agent/api'
import { normalizeNotificationEnvelope, normalizeWebIteration } from '@/components/agent/normalize'
import { MessageStore } from '@/components/agent/messageStore'
import { assertIterationContinuity } from '@/components/agent/progressStore'
import { postAPI } from '@/lib/api'
import { getProgressGeneration, getServerEpoch, resetLastSeq, sessionCacheKey, setServerEpoch } from '@/lib/webCache'
import { matchesChatID } from '@/hooks/useProgressStream'
import type { SessionLineageMeta } from '@/types/shared'
import type { WSConnection } from '@/types/ws'
import type { ChatMessage, WebIteration } from '@/types/shared'
import type { WSMessage } from '@/types/shared'
import i18n from '@/i18n'

interface UseChatMessagesOptions {
  /** Chat ID this list tracks. */
  chatID: string | null
  /** Channel this list tracks. */
  channel?: string
  /** If true, history is (re)loaded whenever chatID changes. */
  enabled?: boolean
  /** 递增即触发一次 history 重拉（收件箱处置卡片后由 store bump）。 */
  historyEpoch?: number
  /** The REST + SSE connection (injected from DockviewContext for isolated roots). */
  ws: WSConnection
  /** Whether this panel should consume live WS events. History RPC loading remains enabled separately. */
  liveEventsEnabled?: boolean
  /** SubAgent role — when set, loads SubAgent messages via get_session_messages RPC. */
  subAgentRole?: string
  /** SubAgent instance ID (required when subAgentRole is set). */
  subAgentInstance?: string
  /** Parent chatID for SubAgent message loading. */
  parentChatID?: string
  /** Full persisted agent tenant chatID for historical SubAgent tabs. */
  agentChatID?: string
  /** Read-only timeline snapshot tenant ID (for comparing an archived rewind branch). */
  snapshotTenantID?: number
  /** Called when a message is successfully sent (for optimistic busy trigger). */
  /** REST 发送成功。携带 requestID + 服务端响应（turn_id/queued）供调用方
   *  ack 状态机乐观行（清 sending —— 成功即非发送中）。 */
  onSendSuccess?: (info?: { requestID: string; turnID?: number; queued?: boolean; command?: boolean }) => void
  /** REST 发送失败（乐观行需移除）。 */
  onSendFail?: (requestID: string) => void
  /** Called when cancel is successfully sent (for optimistic idle trigger). */
  onCancelSuccess?: () => void
  /** 外部共享 MessageStore（方案 A Step 3：与 useProgressStream 共享同一实例）。
   *  不传则内部自建。 */
  messageStore?: MessageStore
}

export interface UseChatMessagesResult {
  messages: ChatMessage[]
  loading: boolean
  /** 当前会话的 history（fetchHistory committed）是否已 ready。切换会话/首次
   *  加载时为 false（live 延迟写入，与 history 一起渲染）；同会话 reload
   *  （resync_required/replay_gap）保持 true（已渲染 live 不得消失）。 */
  historyReady: boolean
  /** 把当前会话标记为「history 未就绪」—— 用于**一次新的会话激活**（切 tab / 面板
   *  重新可见进入该会话）：面板里保存的是上一时刻的快照，必须先回到 loading，等
   *  DB 权威历史落地再渲染（用户判据：会话只要开始切换就应该渲染 loading）。
   *  ⛔ 只用于"新激活"，绝不可用于同会话的后台 reload（resync/compaction）——
   *  那条路径重置会让已渲染的 live 消失。 */
  markHistoryStale: () => void
  error: string | null
  /** Active progress snapshot from history (for resuming a busy session). */
  initialProgress: HistProgress | null
  /** The chat_id reported by the most recent history load (server's active chat). */
  resolvedChatID: string | null
  /** Reload history for the current chatID. Resolves to the fresh rows (with
   *  dbID) or null when superseded/failed — rewind resolves a missing dbID
   *  from them. */
  reload: () => Promise<ChatMessage[] | null>
  /** Send a user message (+ optional uploaded file references).
   *  interrupt=true: ⚡ interject — deliver into the active turn as a synthetic
   *  tool (no new turn, no queueing). The frontend shows a toast instead of an
   *  optimistic user row; the message appears inside the turn's tool timeline. */
  sendMessage: (content: string, attachments?: Attachments, requestID?: string, interrupt?: boolean) => Promise<boolean>
  /** Cancel the running agent (sends a `cancel` WS message). */
  cancel: () => void
  /** True while cancel is in flight (shows spinner on cancel button). */
  cancelling: boolean
  /** Upload a file; returns the server upload metadata for sending with a message.
   * onProgress streams (loaded, total) byte counters for per-file upload progress. */
  upload: (file: File, onProgress?: (loaded: number, total: number) => void) => Promise<UploadResponse>
  /** Clear committed messages immediately, used for TUI-style /new reset. */
  clearMessages: () => void
  /** Load older messages (scroll-up pagination). Returns false when no more. */
  loadMore: () => Promise<boolean>
  /** Load newer messages (scroll-down pagination when viewing a historical jump window). */
  loadNewer: () => Promise<boolean>
  /** Jump to a localized history window centered on a target turn (random-access). */
  jumpToHistory: (target: { turnID: number; dbID?: number }) => Promise<boolean>
  /** True if there are older messages available to load. */
  hasMore: boolean
  /** True when viewing a historical jump window with newer messages after it. */
  hasNewer: boolean
  /** True while loadMore is fetching. */
  loadingMore: boolean
  /** True while loadNewer is fetching. */
  loadingNewer: boolean
  /** Pointer-DAG inherited horizon metadata for the loaded session. */
  lineageMeta: SessionLineageMeta | null
  /** Cancel a queued message by msg_id (REST RPC queue_cancel). */
  cancelQueued: (msgID: string) => void
  /** Convert a queued message to an interjection: cancel it from the queue,
   *  then re-send as an interrupt (injects into the active turn). */
  interjectQueued: (msgID: string, content: string) => void
}

/** File references resolved from an upload, ready to attach to a message. */
export interface Attachments {
  uploadKeys: string[]
  fileNames: string[]
  fileSizes: number[]
  fileMimes: string[]
}

/**
 * Parse raw history rows into ChatMessage[], porting master's defensive logic:
 *
 * 1. Skip display_only messages (cron results, [interrupted] markers).
 * 2. Parse `detail` JSON into WebIteration[] for each message.
 * 3. Tool_calls fallback: if NO message in the entire history has a non-empty
 *    detail, synthesize iteration history from tool_calls — preserves tool
 *    visibility for cancelled/unsaved runs (master ChatPage.tsx:607-623).
 * 4. Compression tool summary stripping: clear content of assistant messages
 *    that are >500 chars, start with `- **ToolName**:`, and have no
 *    tool_calls/detail — these are LLM-context compression artifacts (master
 *    ChatPage.tsx:638-646).
 * 5. Broader empty filter: skip assistant messages with no content AND no
 *    iterations (master ChatPage.tsx:654).
 * 6. Merge consecutive tool_calls-only fallback messages into one message
 *    with sequential iteration numbers (master ChatPage.tsx:656-663).
 *
 * @param batchTag 批判别符（loadMore 的 beforeId cursor）。id-less + seq-less
 * 行的合成 id（`hist-*`）必须批间唯一：每批的 index i 从 0 重来，loadMore 的
 * exact-dup 过滤（existingIds）会把第二批的同名 `hist-${i}` 全判为重复 →
 * hasMore=false 分页截断（更老的消息永远加载不出来，尽管第二批是新数据）。
 * reload（replace 语义，单批）不传 —— 默认 `hist-${i}` 向后兼容。
 */
function parseHistoryMessages(rows: HistMsg[], batchTag?: number): ChatMessage[] {
  // Normalize each row from the WS RPC format (protocol.HistoryMessage).
  // Iterations are already pre-parsed by the backend (no detail JSON to parse).
  const normalized: ChatMessage[] = []
  // Replay-derived rows can share the same DB id (compress snapshots fall back
  // to the compress record's HistoryID for every snapshot message). The
  // virtualized MessageList keys rows by id — duplicate ids corrupt row-height
  // measurement and make an expanded <details> (e.g. [Compacted context])
  // overlap the rows below it. Make every row id unique with a -N suffix.
  const idCounts = new Map<string, number>()
  for (let i = 0; i < rows.length; i++) {
    const m = rows[i]

    // Iterations come pre-parsed from the WS RPC (protocol.HistoryIteration[]).
    const iterations: WebIteration[] = Array.isArray(m.iterations)
      ? (m.iterations.map(normalizeWebIteration).filter(Boolean) as WebIteration[])
      : []

    // Detect non-sequential iteration numbers (e.g. 1 → 148 gap) — indicates
    // lost iteration history, typically from a backend restart + cancel.
    if (iterations.length > 1) {
      assertIterationContinuity(iterations)
    }

    const content = m.content ?? ''

    // Broader empty filter: skip assistant messages with no content AND no
    // iterations (catches all empty shells).
    if (
      m.role === 'assistant' &&
      (!content || content.trim() === '') &&
      iterations.length === 0
    ) {
      continue
    }

    // Loop2 F4：合成 id 批间唯一 —— loadMore 传 batchTag（beforeId cursor），
    // 无 id 无 seq 行（E2E mock/旧 fixture）的 `hist-${batchTag}-${i}` 跨批
    // 唯一（`hist-${i}` 每批从 0 重来 → 跨批冲突 → loadMore 误判重 → 截断）。
    const baseId = m.id != null
      ? `db-${m.id}`
      : (m.seq != null
          ? `seq-${m.seq}`
          : batchTag != null ? `hist-${batchTag}-${i}` : `hist-${i}`)
    const seen = idCounts.get(baseId) ?? 0
    idCounts.set(baseId, seen + 1)
    const id = seen === 0 ? baseId : `${baseId}-${seen}`

    // `turn_user`：后端对「只下发了尾部区域窗口」（regions_before>0）的 turn **不把
    // user 行放进消息流**（否则任何照着数组渲染的消费者都会把 user msg 渲染在一个尚未
    // 加载的缺口上方 —— 消息不连续零容忍，用户 2026-10-11），改挂在 assistant 行上。
    // 这里在**边缘**还原成常规 user 行：下游（derive / reload 启发式 / rewind）全部
    // 零改动；是否渲染仍由 derive 的「窗口未覆盖迭代 1 ⇒ user 行不渲染」规则决定。
    if (m.turn_user && m.turn_user.role === 'user' && typeof m.turn_user.content === 'string') {
      const tu = m.turn_user
      const tuNotif = normalizeNotificationEnvelope(tu.notification)
      normalized.push({
        id: `turn-user-${tu.id ?? m.id ?? i}`,
        role: 'user',
        content: tu.content,
        iterations: [],
        timestamp: tu.timestamp ?? '',
        isPartial: false,
        turnID: typeof tu.turn_id === 'number' ? tu.turn_id : (typeof m.turn_id === 'number' ? m.turn_id : 0),
        displayOnly: false,
        persisted: true,
        isNotification: tu.is_notification === true || tuNotif !== undefined,
        notification: tuNotif,
        // ⚠️ dbID 必须取 **user 行自己**的 id —— 绝不能回落成 assistant 行的 id，
        // 否则 rewind 会把这条 user msg 回滚到 assistant 行上（CR 抓到的 bug）。
        dbID: typeof tu.id === 'number' ? tu.id : undefined,
      })
    }

    const rowNotif = normalizeNotificationEnvelope(m.notification)
    normalized.push({
      id,
      role: (m.role === 'user' ? 'user' : 'assistant') as ChatMessage['role'],
      content,
      iterations,
      timestamp: m.timestamp ?? '',
      isPartial: false,
      turnID: typeof m.turn_id === 'number' ? m.turn_id : 0,
      displayOnly: false,
      persisted: true,
      isNotification: m.is_notification === true || rowNotif !== undefined,
      notification: rowNotif,
      eventSeq: m.seq,
      // dbID fallback：真实 DB 消息有 id（auto-increment）。E2E mock / 旧格式
      // 消息可能没有 id —— 用 index+1 生成 synthetic dbID，使 historyToReplaced
      // 的 dbID===undefined 过滤（防乐观/echo 副本双渲染）不会误杀 DB 历史。
      // 乐观/echo 副本不经过 parseHistoryMessages（store.setUser 直接写入），
      // 仍 dbID=undefined 被过滤 —— 不重新引入双行 bug。
      dbID: m.id ?? (i + 1),
      // 命令行（`!cmd`）落库行：standalone（无 turn 独立行）+ 时间锚点（后端按行序
      // 算出）。渲染层据此走 standalone 路径插回原位 —— 刷新后仍在、顺序一致。
      standalone: m.standalone === true,
      anchorTurnID: typeof m.anchor_turn_id === 'number' ? m.anchor_turn_id : undefined,
      // 该行（turn）更早未下发的展示区域数（后端 `regions_before`）—— D1 线据此在
      // turn 顶部渲染「更早区域」分隔条。0/缺省 = 该 turn 已完整下发（omitempty ⇒
      // 后端不携带该键即 0）；>0 才透传（渲染层判 `>0`，不给 0 造键）。
      regionsBefore:
        typeof m.regions_before === 'number' && m.regions_before > 0 ? m.regions_before : undefined,
      changedFiles:
        Array.isArray(m.changed_files) && m.changed_files.length > 0
          ? m.changed_files
              .filter((f) => f && typeof f.path === 'string' && f.path !== '')
              .map((f) => ({
                path: f.path,
                added: typeof f.added === 'number' ? f.added : 0,
                removed: typeof f.removed === 'number' ? f.removed : 0,
              }))
          : undefined,
      artifacts:
        Array.isArray(m.artifacts) && m.artifacts.length > 0
          ? m.artifacts
              .filter((a) => a && Boolean(a.id || a.slug || a.file_name || a.title))
              .map((a) => ({
                id: typeof a.id === 'string' ? a.id : undefined,
                slug: typeof a.slug === 'string' ? a.slug : undefined,
                title: typeof a.title === 'string' ? a.title : undefined,
                summary: typeof a.summary === 'string' ? a.summary : undefined,
                file_name: typeof a.file_name === 'string' ? a.file_name : undefined,
                kind: typeof a.kind === 'string' ? a.kind : undefined,
                version: typeof a.version === 'number' ? a.version : undefined,
                request_feedback: a.request_feedback === true ? true : undefined,
              }))
          : undefined,
      // turn 内压缩点（迭代之间内联渲染）—— 后端转成 `compactions`。
      compactions: Array.isArray(m.compactions)
        ? m.compactions
            .filter((c) => c && typeof c.after_iteration === 'number')
            .map((c) => ({
              afterIteration: typeof c.after_iteration === 'number' ? c.after_iteration : 0,
              content: typeof c.content === 'string' ? c.content : undefined,
              timestamp: typeof c.timestamp === 'string' ? c.timestamp : undefined,
            }))
        : undefined,
    })
  }

  // History messages have unique DB IDs — no dedup needed.
  // dedupMessages is only used in the live append path (appendAssistant)
  // to catch duplicate onAssistantComplete calls from reconnect replay.
  return normalized
}

let echoSeq = 0

function newMessageRequestID(): string {
  const id = globalThis.crypto?.randomUUID?.()
  return id ? id.replaceAll('-', '') : `web-${Date.now()}-${echoSeq++}`
}

/** SubAgent message from get_session_messages RPC (agent.SessionMessage). */
interface SubAgentMsg {
  role: string
  content: string
}

interface AgentSessionDump {
  messages?: SubAgentMsg[]
  iterations?: unknown[]
}



function messageCacheKey(
  channel: string,
  chatID: string | null,
  subAgentRole?: string,
  subAgentInstance?: string,
  agentChatID?: string,
): string {
  const key = sessionCacheKey(channel, chatID ?? 'current')
  if (!subAgentRole && !agentChatID) return key
  return `${key}:${subAgentRole ?? ''}:${subAgentInstance ?? ''}:${agentChatID ?? ''}`
}



/** Parse SubAgent messages (simple role/content) into ChatMessage[]. */
function parseSubAgentMessages(rows: SubAgentMsg[], rawIterations?: unknown[]): ChatMessage[] {
  const iterations = Array.isArray(rawIterations)
    ? (rawIterations.map(normalizeWebIteration).filter(Boolean) as WebIteration[])
    : []
  const messages: ChatMessage[] = rows
    .filter((m) => m.content && m.content.trim())
    .map((m, i) => ({
      id: `sub-${i}`,
      role: (m.role === 'user' ? 'user' : 'assistant') as ChatMessage['role'],
      content: m.content,
      iterations: [],
      timestamp: '',
      isPartial: false,
      turnID: 0,
      displayOnly: false,
      persisted: true,
    }))
  if (iterations.length === 0) return messages
  const lastAssistant = messages.findLastIndex((m) => m.role === 'assistant')
  if (lastAssistant >= 0) {
    const next = [...messages]
    next[lastAssistant] = { ...next[lastAssistant], iterations }
    return next
  }
  return [
    ...messages,
    {
      id: 'sub-iterations',
      role: 'assistant',
      content: '',
      iterations,
      timestamp: '',
      isPartial: false,
      turnID: 0,
      displayOnly: false,
      persisted: true,
    },
  ]
}

export function useChatMessages({
  chatID,
  channel = 'web',
  enabled = true,
  ws,
  liveEventsEnabled = true,
  subAgentRole,
  subAgentInstance,
  parentChatID,
  agentChatID,
  snapshotTenantID,
  onSendSuccess,
  onSendFail,
  onCancelSuccess,
  messageStore,
  historyEpoch = 0,
}: UseChatMessagesOptions): UseChatMessagesResult {
  const [messages, setMessages] = useState<ChatMessage[]>([])
  const [loading, setLoading] = useState(false)
  // historyReady：当前会话 history 是否已 ready。**派生状态**（不是可写 state）：
  // readyHistoryKey 记录「哪个会话的 history 已经就绪」，historyReady 由它与当前
  // session key 是否相等推导。
  //
  // ⛔ 为什么必须是派生（2026-09-18 用户报告「切换会话会闪烁一瞬间错误布局」）：
  // 旧实现是 `useState(false)` + 在 **异步 reload() 回调里** `setHistoryReady(false)`。
  // 切会话时那一帧：chatID 已切（`activeMessageCacheKey` 变了、store 已在渲染期清空
  // ⇒ messages=[]），但 historyReady **仍是上一会话的 true**（setState 还没跑）⇒
  // `showLoadingScreen` 为 false ⇒ 渲染「空 MessageList + 输入框」（没有 loading、
  // 消息区空白）⇒ 下一帧才翻成 loading ⇒ 再下一帧才是内容。派生状态让它在
  // **同一次渲染**里就随 key 翻转，窗口为 0。
  const [readyHistoryKey, setReadyHistoryKey] = useState<string | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [initialProgress, setInitialProgress] = useState<HistProgress | null>(null)
  const [resolvedChatID, setResolvedChatID] = useState<string | null>(null)
  const [lineageMeta, setLineageMeta] = useState<SessionLineageMeta | null>(null)
  const [hasMore, setHasMore] = useState(false)
  const [hasNewer, setHasNewer] = useState(false)
  const hasNewerRef = useRef(false)
  hasNewerRef.current = hasNewer
  const [loadingMore, setLoadingMore] = useState(false)
  const [loadingNewer, setLoadingNewer] = useState(false)
  const loadingMoreInFlightRef = useRef(false)
  const loadingNewerInFlightRef = useRef(false)
  const oldestIdRef = useRef<number | null>(null)
  const newestIdRef = useRef<number | null>(null)

  const chatIDRef = useRef(chatID)
  chatIDRef.current = chatID
  const baseMessageCacheKey = messageCacheKey(
    channel,
    chatID,
    subAgentRole,
    subAgentInstance,
    agentChatID,
  )
  const activeMessageCacheKey = snapshotTenantID && snapshotTenantID > 0
    ? `${baseMessageCacheKey}:snap:${snapshotTenantID}`
    : baseMessageCacheKey
  const activeMessageCacheKeyRef = useRef(activeMessageCacheKey)
  activeMessageCacheKeyRef.current = activeMessageCacheKey
  // 派生：本会话的 history 是否已就绪（见上方注释 —— 必须同帧随 key 翻转，
  // 不能在异步 reload 回调里 setState，否则切会话会闪一帧空列表）。
  const historyReady = readyHistoryKey === activeMessageCacheKey
  const lastReloadKeyRef = useRef<string | null>(null)

  // Generation counter to discard stale async fetches when the user rapidly
  // switches sessions (prevents session A's history from overwriting session
  // B's after a quick switch — Spec 5 §2.1).
  const reloadGenRef = useRef(0)
  const messageMutationGenRef = useRef(0)
  const destructiveMutationGenRef = useRef(0)
  const messagesRef = useRef(messages)
  messagesRef.current = messages

  // ── MessageStore（方案 A）：committed 消息的唯一容器 ──
  // 每 turn 恰好 1 user + 1 assistant 槽位，live 由 useProgressStream 写入
  // （Step 3 接入）。唯一性由 Map 结构保证 —— 渲染层零去重。
  const storeRef = useRef<MessageStore | null>(null)
  if (storeRef.current === null) {
    storeRef.current = messageStore ?? new MessageStore()
  }
  const store = storeRef.current
  /** 从 store 同步 messages state + messagesRef（所有写操作后的统一出口）。 */
  const syncMessages = useCallback(() => {
    const rows = store.toRows()
    messagesRef.current = rows
    setMessages(rows)
  }, [store])
  // markHistoryStale：把当前会话标记为「history 未就绪」（见 UseChatMessagesResult
  // 的接口注释）—— 用于**一次新的会话激活**（切 tab 进入该面板 / 面板重新可见）。
  // 只重置 readyHistoryKey（渲染层据此显示 loading），**不动** store/messages：
  // 历史落地前的保留内容不进渲染，避免"先画旧快照、再被后台对账改写"的一帧错误。
  const markHistoryStale = useCallback(() => setReadyHistoryKey(null), [])
  // session 切换：清空 store（新会话从零开始，由 reload mergeHistory 重建）
  const prevStoreChatIDRef = useRef(chatID)
  if (prevStoreChatIDRef.current !== chatID) {
    prevStoreChatIDRef.current = chatID
    store.clear()
  }
  // 订阅 store 变化：useProgressStream 写 live（共享 store）时触发 syncMessages，
  // 使 chat.messages 包含 live 行（渲染层读 store.toRows() 的行）。每帧更新
  // （live 高频）；不使用 committedVersion gate —— 那样 messages 不含 live，
  // MessageList 需 useSyncExternalStore 订阅 store（对高频流式写触发 re-render
  // 循环，E2E 失败）。
  useEffect(() => {
    return store.subscribe(() => {
      syncMessages()
    })
  }, [store, syncMessages])


  // 见下方「收件箱处理完 → 重拉历史」的说明。
  // 用 window 自定义事件而不是 zustand：只有"当前挂着的会话面板"需要响应，
  // 不引入新的全局 store 生命周期。
  // Hold ws in a ref — its methods delegate to a stable MultiSSEManager instance,
  // so we don't need ws in the reload deps. Including ws would cause an infinite
  // loop: connected changes → ws identity changes → reload changes → useEffect
  // fires → ws.setLastSeq → restartSource → connected changes → ...
  const wsRef = useRef(ws)
  wsRef.current = ws
  const onSendSuccessRef = useRef(onSendSuccess)
  onSendSuccessRef.current = onSendSuccess
  const onSendFailRef = useRef(onSendFail)
  onSendFailRef.current = onSendFail

  const reload = useCallback(async () => {
    const w = wsRef.current
    const gen = ++reloadGenRef.current
    const mutationGen = messageMutationGenRef.current
    const destructiveMutationGen = destructiveMutationGenRef.current
    const progressCacheKey = chatID ? sessionCacheKey(channel, chatID) : null
    const progressGen = progressCacheKey ? getProgressGeneration(progressCacheKey) : null
    const requestIsSuperseded = () => gen !== reloadGenRef.current
    const requestHasMessageMutation = () => mutationGen !== messageMutationGenRef.current
    const requestHasDestructiveMutation = () => (
      destructiveMutationGen !== destructiveMutationGenRef.current
    )
    const reloadKey = activeMessageCacheKey
    const sameTarget = lastReloadKeyRef.current === reloadKey
    // Session switch: NO render cache — the DB history is the single authority.
    // A cached message list can be stale (progress/turn updates since write) and
    // re-renders old/duplicated turns (user report: "全是缓存的错误" — turn 重复、
    // 思考中卡死、进度跳变). Always blank and refetch.
    if (!sameTarget) {
      store.clear()
      messagesRef.current = []
      setMessages([])
      setHasMore(false)
      setHasNewer(false)
      oldestIdRef.current = null
      newestIdRef.current = null
      setLoading(true)
      // 切换会话/首次加载：history 未 ready —— live 延迟写入 MessageStore，
      // 与 history（fetchHistory committed）一起渲染（用户要求：live progress
      // 不得先于 history 渲染）。同会话 reload 不重置（已渲染 live 不得消失）。
      // 注：historyReady 现在是派生状态（readyHistoryKey === activeMessageCacheKey），
      // 会话一换它**同帧**即为 false —— 这里无需（也不应）再 setState。
    }
    setError(null)
    lastReloadKeyRef.current = reloadKey
    if (!sameTarget) setInitialProgress(null)
    if (!sameTarget) setLineageMeta(null)
    try {
      // SubAgent 会话通过 fullKey（agentChatID）打开时，它是一个真实的
      // "agent" tenant session —— 与主 agent 走完全相同的 fetchHistory 路径
      // （DB get_history + get_active_progress），保证任何时候打开任何代理
      // 都能看到完整历史。绝不能走 get_agent_session_dump（内存
      // interactiveSubAgents registry）：已完成/oneshot 的子代理不在该
      // registry 中，直到新的 SSE 事件到达前历史完全不可见（用户报告）。
      if (!agentChatID && subAgentRole && parentChatID) {
        const dump = await w.rpc<AgentSessionDump>('get_agent_session_dump', {
          channel,
          chat_id: parentChatID,
          role: subAgentRole,
          instance: subAgentInstance ?? '',
        })
        if (requestIsSuperseded() || requestHasDestructiveMutation()) return null
        const dumpMessages = Array.isArray(dump?.messages) ? dump.messages : []
        const dumpIterations = Array.isArray(dump?.iterations) ? dump.iterations : []
        if (dumpMessages.length > 0 || dumpIterations.length > 0) {
          const parsed = parseSubAgentMessages(dumpMessages, dump?.iterations)
          // SubAgent dump 是完整权威列表 → 替换语义
          store.clear()
          store.mergeHistory(parsed)
          syncMessages()
          setInitialProgress(null)
          setReadyHistoryKey(reloadKey)
          return parsed
        }
        const msgs = await w.rpc<SubAgentMsg[]>('get_session_messages', {
          channel,
          chat_id: parentChatID,
          role: subAgentRole,
          instance: subAgentInstance ?? '',
        })
        if (requestIsSuperseded() || requestHasDestructiveMutation()) return null
        const parsed = parseSubAgentMessages(Array.isArray(msgs) ? msgs : [])
        store.clear()
        store.mergeHistory(parsed)
        syncMessages()
        setInitialProgress(null)
        setReadyHistoryKey(reloadKey)
        return parsed
      }
      // Normal mode: load via Web history snapshot (paginated: last 100 messages).
      const data = await fetchHistory(
        w,
        chatID ? { channel, chatID } : null,
        snapshotTenantID && snapshotTenantID > 0 ? { limit: 100, snapshotTenantID } : { limit: 100 },
      )
      if (requestIsSuperseded() || requestHasDestructiveMutation()) return null
      const mutated = requestHasMessageMutation()
      // Store last_seq for SSE deduplication and reconnect replay.
      const cursorChatID = data.chat_id ?? chatID
      const cursorChannel = data.channel ?? channel
      const cursorCacheKey = cursorChatID ? sessionCacheKey(cursorChannel, cursorChatID) : null
      if (cursorCacheKey && typeof data.server_epoch === 'string' && data.server_epoch !== '') {
        const prevEpoch = getServerEpoch(cursorCacheKey)
        if (prevEpoch && prevEpoch !== data.server_epoch) {
          resetLastSeq(cursorCacheKey)
        }
        setServerEpoch(cursorCacheKey, data.server_epoch)
      }
      const progressChanged = Boolean(
        cursorCacheKey &&
        progressCacheKey &&
        progressGen !== null &&
        cursorCacheKey === progressCacheKey &&
        getProgressGeneration(cursorCacheKey) !== progressGen,
      )
      if (typeof data.last_seq === 'number' && cursorChatID && !progressChanged && !mutated) {
        w.setLastSeq(cursorChatID, data.last_seq, cursorChannel)
      }
      const rows = data.messages ?? []
      const parsed = parseHistoryMessages(rows)
      // destructive（rewind/cancel）：DB 快照重建（丢弃本地提交）；否则
      // mergeHistory 保留 store 已有 slot（进行中 turn 的 live/提交/乐观 user）
      // 并回填 DB 字段 —— store 的槽位结构天然保证 persisted user / notification
      // 在竞态 reload 时不消失（等价于现有 reconcile 的保护规则）。
      // 注意：这里曾经有一个 `if (requestHasDestructiveMutation()) { store.clear() }`
      // 分支，它是【不可达死代码】—— 同一条件下 :460 的 guard 已经 return null，
      // 而 :460 与这里之间全是同步代码，表达式必然同值。相关保护（乐观 user 行
      // 不因 reload 消失）由 messageStore.mergeHistory 的 slot 删除条件承担。
      store.mergeHistory(parsed, { replace: true, watermark: data.last_seq ?? 0 })
      syncMessages()
      // Track pagination cursor.
      setHasMore(Boolean(data.has_more))
      setHasNewer(false)
      oldestIdRef.current = data.oldest_id ?? null
      newestIdRef.current = messagesRef.current.reduce((mx, m) => (m.dbID && m.dbID > mx ? m.dbID : mx), 0) || null
      // Always restore active_progress — it contains the COMPLETE iterationHistory
      // from the server. Don't skip it when progressChanged (SSE delta arrived
      // during reload) — that's exactly when we need the full snapshot most,
      // because the delta only has 0-1 iterations while the server has all.
      setInitialProgress(data.active_progress ?? null)
      if (
        data.fork_upto_history_id ||
        data.parent_chat_id ||
        data.fork_kind ||
        data.visibility
      ) {
        setLineageMeta({
          forkUpToHistoryID: data.fork_upto_history_id,
          forkTurnID: data.fork_turn_id,
          parentChannel: data.parent_channel,
          parentChatID: data.parent_chat_id,
          parentLabel: data.parent_label,
          forkKind: data.fork_kind,
          visibility: data.visibility,
        })
      } else {
        setLineageMeta(null)
      }
      if (data.chat_id) setResolvedChatID(data.chat_id)
      // history ready：committed（mergeHistory）已写入、hydration（initialProgress）
      // 已触发 —— 之后的 SSE live 事件恢复写入 MessageStore，与 history 一起渲染。
      // 用本请求捕获的 reloadKey（不是 activeMessageCacheKey）：迟到完成的旧会话
      // 请求只会把「它自己」标为 ready，不会把新会话误标为 ready。
      setReadyHistoryKey(reloadKey)
      return messagesRef.current // syncMessages 已更新为 store.toRows()（含 dbID）
    } catch (e) {
      if (requestIsSuperseded() || requestHasDestructiveMutation()) return null
      setError(e instanceof Error ? e.message : String(e))
      if (!sameTarget && !requestHasMessageMutation()) {
        messagesRef.current = []
        setMessages([])
      }
      setInitialProgress(null)
      // 加载失败也放行 live（否则 live 永不渲染 —— 卡死）；history 下次 reload 重试。
      setReadyHistoryKey(reloadKey)
      return null
    } finally {
      if (gen === reloadGenRef.current) setLoading(false)
    }
  }, [channel, chatID, subAgentRole, subAgentInstance, parentChatID, agentChatID, snapshotTenantID, activeMessageCacheKey, store, syncMessages])

  // Load older messages (scroll-up pagination).
  const loadMore = useCallback(async (): Promise<boolean> => {
    if (loadingMoreInFlightRef.current || loadingMore || !hasMore || !oldestIdRef.current) return false
    // 🔴 子代理面板（agentChatID 为空、subAgentRole 存在）的 loadMore 修复（2026-10-06 P0）：
    // AgentPanel 传给本 hook 的 chatID = parentChatID（父会话 ID）—— reload() 走
    // get_agent_session_dump 拉子代理专属数据，但 loadMore 的 fetchHistory(chatID)
    // 会向 DB 请求【父会话】的历史 ⇒ 主代理的 iter 混进子代理面板（用户报告
    // 「加载更多的时候会加载主代理的 iter」）。子代理 dump 是完整权威列表（替换
    // 语义，不分页）⇒ 本路径根本不应该有"加载更多"。
    if (!agentChatID && subAgentRole && parentChatID) {
      setHasMore(false)
      return false
    }
    const w = wsRef.current
    if (!w) return false
    loadingMoreInFlightRef.current = true
    setLoadingMore(true)
    try {
      // Loop2 F4：本批的 beforeId cursor（fetch 前捕获）作批判别符 —— id-less
      // 行的合成 id（`hist-{beforeId}-{i}`）批间唯一，否则每批 i 从 0 重来 →
      // 第二批的 `hist-0` 与第一批冲突，下方 existingIds 把新数据全判为
      // 重复 → hasMore=false 分页截断（更老的消息永远加载不出来）。
      const beforeId = oldestIdRef.current
      const data = await fetchHistory(
        w,
        chatID ? { channel, chatID } : null,
        snapshotTenantID && snapshotTenantID > 0 ? { limit: 100, beforeId, snapshotTenantID } : { limit: 100, beforeId },
      )
      const rows = data.messages ?? []
      if (rows.length === 0) {
        setHasMore(false)
        return false
      }
      const parsed = parseHistoryMessages(rows, beforeId)
      // Merge new messages with existing ones using dedupMessages, which
      // handles turnID:role-based MERGE (not DROP): when the batch boundary
      // splits a turn, batch 1 (newer) has the final assistant with Detail
      // iterations, batch 2 (older, from loadMore) has the tool_summary with
      // early iterations from flushPending. dedupMessages unions their
      // iterations by iteration number, preserving both sets of data.
      const prev = messagesRef.current
      const existingIds = new Set(prev.map((m) => m.id))
      // First pass: drop exact ID duplicates (same DB row returned by server)
      const noExactDups = parsed.filter((m) => !existingIds.has(m.id))
      // If the server returned only rows we already have (by ID), there is
      // genuinely no more data — stop pagination. This is the ONLY correct
      // stop condition: the server's has_more is authoritative for whether
      // MORE rows exist beyond this batch, but if all returned rows are
      // duplicates, we've reached the end.
      //
      // Do NOT use next.length === prev.length as a stop condition: when an
      // entire batch merges by turnID:role without adding new message slots
      // (e.g. a super-long turn spanning 3+ batches where the middle batch
      // has only same-turn assistant/tool messages), next.length stays the
      // same but the server still has more data (the turn's user message and
      // earlier turns). Stopping here would permanently break pagination.
      if (noExactDups.length === 0) {
        setHasMore(false)
        return false
      }
      // Second pass: merge by turnID:role — store.mergeHistory 内置迭代 union
      // （batch 边界拆 turn 时保留两侧迭代数据，等价原 dedupMessages 语义）
      store.mergeHistory(noExactDups)
      syncMessages()
      setHasMore(Boolean(data.has_more))
      oldestIdRef.current = data.oldest_id ?? null
      return true
    } catch {
      return false
    } finally {
      loadingMoreInFlightRef.current = false
      setLoadingMore(false)
    }
  }, [loadingMore, hasMore, channel, chatID, subAgentRole, parentChatID, agentChatID, snapshotTenantID, store, syncMessages])

  // Load newer messages (scroll-down pagination when viewing a historical jump window).
  const loadNewer = useCallback(async (): Promise<boolean> => {
    if (loadingNewerInFlightRef.current || loadingNewer || !hasNewer || !newestIdRef.current) return false
    if (!chatID || (!agentChatID && subAgentRole && parentChatID)) {
      setHasNewer(false)
      return false
    }
    const w = wsRef.current
    if (!w) return false
    loadingNewerInFlightRef.current = true
    setLoadingNewer(true)
    try {
      const afterId = newestIdRef.current
      const data = await fetchHistory(w, { channel, chatID }, { limit: 60, afterId })
      const rows = data.messages ?? []
      if (rows.length === 0) {
        setHasNewer(false)
        return false
      }
      const parsed = parseHistoryMessages(rows, afterId)
      const prev = messagesRef.current
      const existingIds = new Set(prev.map((m) => m.id))
      const noExactDups = parsed.filter((m) => !existingIds.has(m.id))
      const maxBatchDBID = parsed.reduce((mx, m) => (m.dbID && m.dbID > mx ? m.dbID : mx), 0)
      if (noExactDups.length === 0 && maxBatchDBID <= afterId) {
        setHasNewer(false)
        return false
      }
      if (noExactDups.length > 0) {
        store.mergeHistory(noExactDups)
        syncMessages()
      }
      if (maxBatchDBID > afterId) {
        newestIdRef.current = maxBatchDBID
      }
      setHasNewer(Boolean(data.has_newer))
      return true
    } catch {
      return false
    } finally {
      loadingNewerInFlightRef.current = false
      setLoadingNewer(false)
    }
  }, [loadingNewer, hasNewer, channel, chatID, subAgentRole, parentChatID, agentChatID, store, syncMessages])

  // Direct localized window jump: fetch ONLY a 40-message window centered around
  // a distant historical turn (1 HTTP request, zero intermediate pages loaded).
  const jumpToHistory = useCallback(async (target: { turnID: number; dbID?: number }): Promise<boolean> => {
    if (!chatID || (!agentChatID && subAgentRole && parentChatID)) return false
    const w = wsRef.current
    if (!w) return false
    setLoadingMore(true)
    try {
      const data = await fetchHistory(w, { channel, chatID }, {
        limit: 40,
        aroundId: target.dbID && target.dbID > 0 ? target.dbID : undefined,
        aroundTurnId: target.turnID > 0 ? target.turnID : undefined,
      })
      const rows = data.messages ?? []
      if (rows.length === 0) return false
      const parsed = parseHistoryMessages(rows, target.dbID ?? target.turnID)
      messageMutationGenRef.current += 1
      destructiveMutationGenRef.current += 1
      store.clear()
      store.mergeHistory(parsed)
      syncMessages()
      setInitialProgress(null)
      setHasMore(Boolean(data.has_more))
      setHasNewer(Boolean(data.has_newer))
      oldestIdRef.current = data.oldest_id ?? null
      newestIdRef.current = parsed.reduce((mx, m) => (m.dbID && m.dbID > mx ? m.dbID : mx), 0) || null
      return true
    } catch {
      return false
    } finally {
      setLoadingMore(false)
    }
  }, [channel, chatID, subAgentRole, parentChatID, agentChatID, store, syncMessages])

  // Load history when the chatID changes, on first enable, **or when historyEpoch
  // 递增**（收件箱里处置过卡片 ⇒ 本会话的回答/决策行已落库，但前端还是旧快照）。
  // 路由从 /structured 切回来时 enabled/chatID/reload 都不变，所以必须显式给一个
  // epoch 依赖，否则用户得手动刷新才能看到正确状态（2026-11-11 实测）。
  useLayoutEffect(() => {
    if (!enabled) return
    void reload()
  }, [enabled, chatID, reload, historyEpoch])


  // Echo back user messages the server re-serializes (e.g. with file info).
  // The server sends both `content` (with file markdown) and `original_content`
  // (raw text). We use `content` to preserve file rendering, and replace the
  // optimistic message we inserted in `sendMessage` rather than appending a
  // duplicate.
  //
  // Spec 5 §2.4 — match by chatID and stable request ID. Legacy echoes without
  // an ID fall back to exact original content within a 5-second window.
  useEffect(() => {
    if (!liveEventsEnabled) return
    if (!chatID) return
    const listenerChatID = chatID
    const listenerCacheKey = activeMessageCacheKey
    const off = ws.onMessage((msg: WSMessage) => {
      if (activeMessageCacheKeyRef.current !== listenerCacheKey) return
      // replay_gap: SSE reconnect detected real data loss (TurnID changed,
      // turn ended during gap, or large iteration gap). Reload from DB to pick
      // up lost committed messages. When force_reload=true (large gap or
      // cross-turn), show a loading spinner during reload — the UI is too
      // stale to render incrementally.
      if (msg.type === 'replay_gap') {
        if (hasNewerRef.current) return
        if (msg.metadata?.force_reload === 'true') {
          setLoading(true)
        }
        void reload()
        return
      }
      // resync_required: the backend's SSE ring buffer evicted events the
      // client missed (disconnect lasted longer than the buffer window, or
      // the buffer overflowed with high-frequency stream events). The events
      // (including progress_structured with iterationHistory deltas) are
      // PERMANENTLY LOST — no seq replay can recover them. Must reload from
      // DB to restore the authoritative iteration history; otherwise the
      // live message keeps an incomplete iteration list (漏 iter).
      if (msg.type === 'resync_required') {
        if (hasNewerRef.current) return
        setLoading(true)
        void reload()
        return
      }
      // HistoryCompacted (progress_structured 的 history_compacted 字段): the
      // backend replaced the active context with the compaction snapshot
      // ([Compacted context] + tail). The compacted user row only exists in
      // DB — without a reload the row does not render until the next session
      // switch / refresh (user report: "compacted context 有时不渲染 — 压缩后
      // 当前会话看不到压缩行"). The old handler lived in useProgressStream
      // (onHistoryCompacted → reload) which became dead code after the M4
      // dual-track removal — rewire here, same pattern as resync_required.
      if (msg.type === 'progress_structured' && msg.progress?.history_compacted) {
        if (hasNewerRef.current) return
        void reload()
        return
      }
      if (!matchesChatID(msg, listenerChatID, channel)) return
      if (msg.type !== 'user_echo' && msg.type !== 'inject_user') return
      const content = msg.content ?? msg.original_content ?? ''
      if (!content) return
      const requestID = msg.id
      const id = `echo-${msg.ts ?? Date.now()}-${echoSeq++}`
      const ts = msg.ts ? new Date(msg.ts * 1000).toISOString() : new Date().toISOString()
      // F#5：副作用移出 setMessages updater —— updater 必须是纯函数（React
      // StrictMode 双执行会让 messageMutationGenRef 双递增 → reload 的 mutated
      // 检测误触发 → SSE 重连 last_event_id 水位回退）。store 是外部状态机
      // （单一数据源），setMessages 只是镜像同步（syncMessages 内部完成）——
      // 这段逻辑在 listener 回调体内执行恰好一次，不需要 updater。上方 line 578
      // 的 cache key 检查已覆盖本路径（同步回调，无竞态窗口）。
      messageMutationGenRef.current += 1
      const newMsg: ChatMessage = {
        id,
        role: 'user',
        content,
        iterations: [],
        timestamp: ts,
        isPartial: false,
        turnID: msg.turn_id ?? 0,
        persisted: true,
        eventSeq: msg.seq,
        requestID,
      }
      // 有 optimistic（同 requestID, persisted=false）→ 原地替换（保留 id，
      // TanStack Virtual key 稳定）；已 persisted → SSE replay 跳过。
      if (requestID) {
        const existing = store.findUserByRequestID(requestID)
        if (existing) {
          if (existing.persisted) return
          store.patchUserById(existing.id, { ...newMsg, id: existing.id })
          syncMessages()
          return
        }
      }
      store.setUser(msg.turn_id ?? 0, newMsg)
      syncMessages()
    })
    return off
  }, [ws, chatID, channel, activeMessageCacheKey, liveEventsEnabled, reload, store, syncMessages])

  const sendMessage = useCallback(
    async (content: string, attachments?: Attachments, requestID?: string, interrupt?: boolean): Promise<boolean> => {
      const text = content.trim()
      if (!text && !attachments?.uploadKeys.length) return false
      // 注入的 requestID（AgentPanel 经 agentChat.sendUser 生成的乐观行 ID）：
      // REST 请求 id = 状态机 pendingUser.requestID → user_echo/turn_started
      // 按 requestID 精确去重/绑定（否则两套 id 并存 → 双行）。
      const rid = requestID ?? newMessageRequestID()
      // ⚡ interrupt=true：不渲染乐观 user 行 —— 插话注入活跃 turn 的工具时间线，
      // 不产生新的 user 消息行。REST 响应 interrupted=true 时显示 toast（后续 SSE
      // 的 user_interrupt 工具会出现在 turn 内）。
      if (interrupt) {
        return ws.send({
          type: 'message',
          id: rid,
          channel,
          chat_id: chatIDRef.current ?? undefined,
          content: text,
          upload_keys: attachments?.uploadKeys,
          file_names: attachments?.fileNames,
          file_sizes: attachments?.fileSizes,
          file_mimes: attachments?.fileMimes,
          interrupt: true,
        })
          .then((resp) => {
            if (resp?.interrupted) {
              toast.success(i18n.t('agent.interjectDelivered'))
            } else {
              // Server degraded to normal send (idle session) — treat as
              // a regular message. onSendSuccess triggers agentChat.ackUser
              // which is a no-op when no pendingUser exists (we skipped
              // optimistic rendering), and the turn_started/user_echo will
              // arrive via SSE to render the message normally.
              onSendSuccessRef.current?.({ requestID: rid, turnID: resp?.turn_id ?? undefined, queued: resp?.queued === true, command: resp?.command === true })
            }
            return true
          })
          .catch((error: unknown) => {
            onSendFailRef.current?.(rid)
            toast.error(error instanceof Error ? error.message : 'message send failed')
            return false
          })
      }
      // Optimistic rendering: show the user message immediately.
      // No "sending" spinner — the REST response is typically <200ms, and
      // the spinner's height change (appear → disappear) causes the user
      // message bubble to resize, which triggers TanStack Virtual remeasurement
      // → scroll correction → visible jitter. The message appearing is enough
      // feedback; the busy state (from onSendSuccess) provides the rest.
      const resetCommand = text === '/new' && !attachments?.uploadKeys.length
      let optimisticID: string | null = null
      if (!resetCommand) {
        const id = `user-${Date.now()}-${echoSeq++}`
        optimisticID = id
        const newMsg: ChatMessage = {
          id,
          role: 'user',
          content: text,
          iterations: [],
          timestamp: new Date().toISOString(),
          isPartial: false,
          turnID: 0,
          persisted: false,
          requestID: rid,
          sending: true,
        }
        messageMutationGenRef.current += 1
        store.setUser(0, newMsg)
        syncMessages()
        // Pin to bottom immediately — the user just sent a message, they expect
        // to see it at the bottom. This survives all subsequent state updates
        // (user_echo replacement, busy placeholder, turn_started) because
        // stickToBottomRef is a ref, not state — it doesn't trigger re-render.
        // The MessageList's useEffect detects the new optimistic user row
        // (persisted=false) and calls resumeFollowing() + scheduleFollow().
      }
      return ws.send({
        type: 'message',
        id: rid,
        channel,
        chat_id: chatIDRef.current ?? undefined,
        content: text,
        upload_keys: attachments?.uploadKeys,
        file_names: attachments?.fileNames,
        file_sizes: attachments?.fileSizes,
        file_mimes: attachments?.fileMimes,
      })
        .then((resp) => {
          // Call onSendSuccess BEFORE setMessages so the busy placeholder
          // appears in the same render cycle as the message update. Otherwise
          // (onSendSuccess after setMessages) there are two separate renders:
          // 1) message update (no height change since no spinner)
          // 2) busy placeholder appears (height increases)
          // Two renders with different scroll heights = visible jitter.
          // Calling onSendSuccess first lets both updates land in the same
          // React batch (React 18 automatic batching for promises).
          onSendSuccessRef.current?.({ requestID: rid, turnID: resp?.turn_id ?? undefined, queued: resp?.queued === true, command: resp?.command === true })
          if (optimisticID && resp) {
            const sentID = optimisticID
            const respTurnID = resp.turn_id
            const respQueued = resp.queued === true
            const msgID = resp.message_id
            const serverTs = resp.timestamp
            const serverTimestamp = serverTs != null ? new Date(serverTs).toISOString() : undefined
            messageMutationGenRef.current += 1
            store.patchUserById(sentID, {
              // ⚠️ 命令消息（`!cmd` / slash）**不落库**：后端命令分发不走
              // processMessage，响应里 message_id=0 且**没有 turn_id**。此时绝不能
              // 标记 persisted=true —— 那样它会被 M4 当作 DB 行（legacy 段，渲染在
              // 会话**顶部**），而乐观 pending 行被过滤掉 → 用户看到的是"消息直接
              // 消失"（实际被挪到顶部）。用"真的落库了"作为判据。
              persisted: (msgID ?? 0) > 0 || (respTurnID ?? 0) > 0,
              sending: false,
              ...(msgID ? { dbID: msgID } : {}),
              ...(serverTimestamp ? { timestamp: serverTimestamp } : {}),
              ...(respTurnID && respTurnID > 0 ? { turnID: respTurnID } : {}),
              ...(respQueued ? { queued: true } : {}),
            })
            syncMessages()
          }
          return true
        })
        .catch((error: unknown) => {
          // Remove the optimistic message on send failure
          if (optimisticID) {
            const failedID = optimisticID
            messageMutationGenRef.current += 1
            store.removeById(failedID)
            syncMessages()
          }
          // 状态机乐观行同步移除。
          onSendFailRef.current?.(rid)
          toast.error(error instanceof Error ? error.message : 'message send failed')
          return false
        })
    },
    [ws, channel, store, syncMessages],
  )

  const [cancelling, setCancelling] = useState(false)

  const cancel = useCallback(() => {
    setCancelling(true)
    void ws.send({ type: 'cancel', channel, chat_id: chatIDRef.current ?? undefined })
      .then(() => {
        setCancelling(false)
        onCancelSuccess?.()
      })
      .catch((error: unknown) => {
        setCancelling(false)
        toast.error(error instanceof Error ? error.message : 'cancel failed')
      })
  }, [ws, channel, onCancelSuccess])

  const upload = useCallback(async (file: File, onProgress?: (loaded: number, total: number) => void) => uploadFile(file, onProgress), [])

  // ── 队列操作（Staging Tray 回调）──
  // cancelQueued: REST POST /api/queue/cancel. Returns 200 even when the message
  // is already being processed (already_processing=true) — the user's intent
  // (remove from queue) is already satisfied. The StagingTray's leavingIDs
  // animation handles optimistic removal before the REST call completes.
  const cancelQueued = useCallback((msgID: string) => {
    void postAPI('/api/queue/cancel', { channel, chat_id: chatIDRef.current ?? undefined, msg_id: msgID })
      .catch((e: unknown) => {
        toast.error(e instanceof Error ? e.message : i18n.t('agent.cancelQueuedFailed'))
      })
  }, [channel, chatIDRef])

  const interjectQueued = useCallback((msgID: string, content: string) => {
    // 1. 先从队列移除（REST POST /api/queue/cancel）
    void postAPI('/api/queue/cancel', { channel, chat_id: chatIDRef.current ?? undefined, msg_id: msgID })
      .then(() => {
        // 2. 以 interrupt=true 重发内容（注入活跃 turn）
        void ws.send({
          type: 'message',
          id: newMessageRequestID(),
          channel,
          chat_id: chatIDRef.current ?? undefined,
          content,
          interrupt: true,
        })
          .then((resp) => {
            if (resp?.interrupted) {
              toast.success(i18n.t('agent.interjectSent'))
            }
          })
          .catch((e: unknown) => {
            toast.error(e instanceof Error ? e.message : i18n.t('agent.interjectFailed'))
          })
      })
      .catch((e: unknown) => {
        toast.error(e instanceof Error ? e.message : 'cancel queued message failed')
      })
  }, [ws, channel, chatIDRef])

  const clearMessages = useCallback(() => {
    messageMutationGenRef.current += 1
    destructiveMutationGenRef.current += 1
    store.clear()
    messagesRef.current = []
    setMessages([])
    setInitialProgress(null)
  }, [store])

  // ── SSE replay gap → reload message list ──
  // When SSE disconnects and reconnects, the existing seq-gap detection in
  // sseConnection calls restoreActiveProgress. If that recovery detects a real
  // data loss (TurnID changed or turn ended during the gap), it dispatches a
  // `replay_gap` message. Only THEN do we reload — SSE event gaps are normal
  // (stateless coalescing, buffer drops), but TurnID/IterationID jumps indicate
  // committed messages (reply, notification) were lost and must be refetched.
  // Integrated into the user_echo listener to avoid registering a second
  // onMessage handler (which would interfere with test handler capture).

  // Render from local state directly — no cross-session cache logic.
  // The panel always shows its own messages; reload fetches fresh history.
  return {
    messages,
    loading,
    historyReady,
    markHistoryStale,
    error,
    initialProgress,
    resolvedChatID,
    reload,
    sendMessage,
    cancel,
    cancelling,
    upload,
    clearMessages,
    loadMore,
    loadNewer,
    jumpToHistory,
    hasMore,
    hasNewer,
    loadingMore,
    loadingNewer,
    lineageMeta,
    cancelQueued,
    interjectQueued,
  }
}

// historyProgressToLive has moved to @/components/agent/normalize so useChatMessages
// does not duplicate the normalization logic. Re-export for any existing callers.
export { historyProgressToLive } from '@/components/agent/normalize'
