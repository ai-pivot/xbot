import { postAPI } from '@/lib/api'
import { backendStreamUrl } from '@/lib/appUrl'
import { recordBgTaskDelta } from '@/lib/bgTaskLiveStore'
import {
  bumpProgressGeneration,
  clearProgressSnapshot,
  getLastIteration,
  getLastSeq,
  getLastTurnID,
  getServerEpoch,
  hasLastSeq,
  progressSnapshotCache,
  resetLastIteration,
  resetLastSeq,
  sessionCacheKey,
  setLastIteration,
  setLastSeq,
  setLastTurnID,
  setServerEpoch,
} from '@/lib/webCache'
import type {
  ProgressEvent,
  SessionEvent,
  WSClientMessage,
  WSMessage,
} from '@/types/shared'
import type { WSConnection, SendMessageResponse } from '@/types/ws'

const STATUS_POLL_MS = 5_000
const REPLAY_GRACE_MS = 1_000
const SEND_RETRY_DELAYS_MS = [1_000, 2_000]
// Half-open connection detection. The server sends an SSE `heartbeat` event
// every 15s (sseHeartbeatInterval). If no event arrives for 3 heartbeat periods
// (45s) while the connection "should" be alive, the connection is considered
// dead (server stuck / silent network cut) → mark disconnected, start REST
// polling, and reconnect. 45s = 3 missed heartbeats — resilient to jitter.
const STALE_CONNECTION_MS = 45_000
const WATCHDOG_CHECK_MS = 15_000

export const SSE_EVENT_TYPES = [
  'text',
  'progress_structured',
  'stream_content',
  'ask_user',
  // AskUser 解除（answered/cancelled/rewound/cleared）——后端在 pending 解除时
  // 广播给该会话所有客户端；客户端必须删除本地缓存的 prompt。⚠️ 必须进白名单，
  // 否则 EventSource 不注册 addEventListener → 收不到 → 跨 channel/tab 的陈旧
  // prompt 永远清不掉（"有时候走前端缓存，不该弹的时候弹出"）。
  'ask_user_resolved',
  'card',
  'user_echo',
  'inject_user',
  'plugin_widgets',
  'web_widgets',
  'session',
  'runner_status',
  'sync_progress',
  'resync_required',
  'bg_task_output',
  'genui',
  'done',
  'final',
  'group.message',
  'heartbeat',
  // 插件热重载/卸载 - 后端经 SSE 广播 web_plugin_init / web_plugin_deactivate /
  // web_plugin_event / web_plugin_push / web_plugin_rpc。⚠️ 必须进白名单，否则
  // EventSource 不注册 addEventListener → 收不到 → 插件热重载/事件桥完全失效。
  'web_plugin_init',
  'web_plugin_deactivate',
  'web_plugin_config_changed',
  'web_plugin_event',
  'web_plugin_push',
  'web_plugin_rpc',
  'queue_state',
  'compaction',
  'structured_deleted',
  // 结构化消息（ask_user/report/decision/answer/event）——跨端同步依赖它。
  // ⚠️ 必须与后端 isSSEEventType 同时包含：缺任一侧都会「编译通过但收不到」。
  'structured_message',
  // Unified v6 interactions: Ask + Multi-Type Artifact + ReviewComments
  'ask_updated',
  'artifact_updated',
  'review_comments_updated',
] as const

type Handler<T> = (payload: T) => void

/** One native EventSource for the active chat plus REST for client-to-server calls. */
export class SSEConnectionImpl implements WSConnection {
  private source: EventSource | null = null
  private _connected = false
  private _chatID: string | null = null
  private _channel = 'web'
  private disposed = false
  private reconnecting = false
  private eventsSinceOpen = 0
  /** True only when THIS chat has received a terminal or resync event since
   *  the current EventSource opened. Unrelated global broadcasts (runner_status,
   *  other sessions' session events, widgets) or stale non-terminal replays must
   *  NOT suppress post-reconnect `restoreActiveProgress` reconciliation — otherwise
   *  an already-idle session whose idle/text event was missed stays stuck busy. */
  private terminalOrResyncSinceOpen = false
  private pollTimer: ReturnType<typeof setInterval> | null = null
  private pollRequestToken: object | null = null
  private replayTimer: ReturnType<typeof setTimeout> | null = null
  private sessionVersion = 0
  /** restoreActiveProgress 的请求代际（切换会话后丢弃迟到的恢复结果）。 */
  private recoveryRequestVersion = 0
  // Half-open connection watchdog: the browser EventSource does NOT fire
  // onerror when the server dies / network cuts without a TCP reset — the
  // connection "looks" alive but no data (incl. heartbeats) arrives, so the
  // stream freezes with no reconnect banner. We track the last time ANY SSE
  // event (incl. the server's 15s heartbeat) arrived and declare the
  // connection dead when it goes silent for STALE_CONNECTION_MS.
  private lastActivityAt = 0
  private watchdogTimer: ReturnType<typeof setInterval> | null = null
  // Prevents concurrent restoreActiveProgress calls and the self-perpetuating
  // loop: restoreActiveProgress dispatches a progress_structured event that may
  // carry a seq gap, which would trigger restoreActiveProgress again → infinite
  // RPC storm. Only one recovery is in-flight at a time; subsequent gap
  // detections are no-ops while it runs.
  private recoveryInProgress = false

  private messageHandlers = new Set<Handler<WSMessage>>()
  private sessionHandlers = new Set<Handler<SessionEvent>>()
  private progressHandlers = new Set<Handler<ProgressEvent>>()
  private connHandlers = new Set<Handler<boolean>>()

  get connected(): boolean {
    return this._connected
  }

  get chatID(): string | null {
    return this._chatID
  }

  get channel(): string | null {
    return this._chatID ? this._channel : null
  }

  setLastSeq(chatID: string, seq: number, channel = this._channel): void {
    const cacheKey = sessionCacheKey(channel, chatID)
    if (!chatID) return
    const hadCursor = hasLastSeq(cacheKey)
    const previousSeq = getLastSeq(cacheKey)
    setLastSeq(cacheKey, seq)
    // Only restart if the source is OPEN (readyState === 1). If it's still
    // CONNECTING (readyState === 0), the connecting EventSource already read
    // the cursor from cache at connect() time — restarting would close it
    // and create a duplicate connection. The cursor is already persisted;
    // when events arrive, handleEvent updates lastSentSeq naturally.
    if (
      (!hadCursor || seq > previousSeq) &&
      this._chatID === chatID &&
      this._channel === channel &&
      this.source &&
      this.source.readyState === 1
    ) this.restartSource()
  }

  async send(msg: WSClientMessage): Promise<SendMessageResponse | undefined> {
    switch (msg.type) {
      case 'message':
        return this.sendMessageWithRetry(msg)
      case 'cancel':
        await postAPI('/api/cancel', sessionBody(msg))
        return
      case 'ask_user_response':
        await postAPI('/api/ask_user/respond', {
          ...sessionBody(msg),
          answers: msg.answers,
          cancelled: msg.cancelled,
        })
        return
      default:
        throw new Error(`unsupported REST message type: ${msg.type}`)
    }
  }

  subscribe(chatID: string, channel = 'web'): void {
    if (this.disposed) return
    if (this._chatID === chatID && this._channel === channel && this.source) return
    this.disconnect()
    this._chatID = chatID
    this._channel = channel
    this.connect()
  }

  disconnect(): void {
    this.sessionVersion += 1
    this.clearPoll()
    this.clearReplayTimer()
    this.clearWatchdog()
    if (this.source) {
      this.source.close()
      this.source = null
    }
    this.reconnecting = false
    this.eventsSinceOpen = 0
    this._chatID = null
    this._channel = 'web'
    this.setConnected(false)
  }

  rpc<T = unknown>(method: string, params?: unknown): Promise<T> {
    return postAPI<T>('/api/rpc', { method, params: params ?? {} })
  }

  onMessage = (handler: Handler<WSMessage>) => this.subscribeHandler(this.messageHandlers, handler)
  onSession = (handler: Handler<SessionEvent>) => this.subscribeHandler(this.sessionHandlers, handler)
  onProgress = (handler: Handler<ProgressEvent>) => this.subscribeHandler(this.progressHandlers, handler)
  onConnectionChange = (handler: Handler<boolean>) => this.subscribeHandler(this.connHandlers, handler)

  dispose(): void {
    this.disposed = true
    this.disconnect()
    this.messageHandlers.clear()
    this.sessionHandlers.clear()
    this.progressHandlers.clear()
    this.connHandlers.clear()
  }

  private connect(): void {
    const chatID = this._chatID
    const channel = this._channel
    if (this.disposed || !chatID || typeof EventSource === 'undefined') return

    const params = new URLSearchParams({ chat_id: chatID, channel })
    const cacheKey = sessionCacheKey(channel, chatID)
    const lastSeq = getLastSeq(cacheKey)
    if (hasLastSeq(cacheKey)) {
      params.set('last_event_id', String(lastSeq))
      const epoch = getServerEpoch(cacheKey)
      if (epoch) {
        params.set('epoch', epoch)
      }
    }

    let source: EventSource
    try {
      source = new EventSource(backendStreamUrl(`/api/sse?${params.toString()}`))
    } catch {
      this.startPolling()
      return
    }
    this.source = source
    for (const eventType of SSE_EVENT_TYPES) {
      source.addEventListener(eventType, (event) => {
        if (this.source !== source) return
        this.handleEvent(eventType, event as MessageEvent<string>)
      })
    }
    source.onopen = () => {
      if (this.source !== source) return
      const resumed = this.reconnecting
      this.reconnecting = false
      this.eventsSinceOpen = 0
      this.terminalOrResyncSinceOpen = false
      this.clearPoll()
      this.lastActivityAt = Date.now()
      this.startWatchdog()
      this.setConnected(true)
      if (resumed) {
        this.scheduleReplayFallback(source, channel, chatID)
        // Reconnect: events during the disconnect window were lost (only events
        // still inside the ring buffer are replayed; evicted ones are gone
        // forever). Sidebar session state (busy/idle/subagent lifecycle for ANY
        // session, not just this connection's) may be stale — signal the
        // session store to reconcile against HTTP truth.
        this.dispatchSessionsResync()
      }
    }
    source.onerror = () => {
      if (this.source !== source) return
      this.reconnecting = true
      this.setConnected(false)
      this.startPolling()
      // Start the half-open watchdog even if the connection NEVER opened.
      // The watchdog is normally started in onopen; if the first connect() fails
      // (server unreachable / network switch before the first open), onopen never
      // fires, so the watchdog is never armed. The native EventSource retry can
      // then stall (background tab / browser gave up after repeated failures),
      // leaving readyState stuck at CONNECTING(0) forever — the REST poll's
      // `readyState === 2` check never fires (EventSource does not self-close),
      // so the UI stays on "Reconnecting…" with no active reconnect. Arming the
      // watchdog here forces a fresh connect() every WATCHDOG_CHECK_MS until an
      // open succeeds (onopen clears/restarts the watchdog and stops the cycle).
      this.startWatchdog()
    }
  }

  private restartSource(): void {
    this.sessionVersion += 1
    this.clearPoll()
    this.clearReplayTimer()
    this.source?.close()
    this.source = null
    // Preserve `this.reconnecting` if we were already recovering from a drop —
    // wiping it caused `onopen` to see `resumed = false` and skip both
    // `scheduleReplayFallback` and `dispatchSessionsResync`.
    this.eventsSinceOpen = 0
    this.terminalOrResyncSinceOpen = false
    // Don't set connected=false — we're immediately reconnecting via connect().
    // setConnected(false) causes ws identity to change, triggering a re-render
    // flash across all hooks that depend on ws.connected (useSessionContext,
    // useLLMSettings, etc.). The onerror handler will set connected=false if
    // the reconnection fails.
    this.connect()
  }

  private handleEvent(eventType: string, event: MessageEvent<string>): void {
    // Any SSE event (including the 15s server heartbeat) proves the connection
    // is alive — refresh the half-open watchdog timestamp.
    this.lastActivityAt = Date.now()
    let msg: WSMessage
    try {
      msg = JSON.parse(event.data) as WSMessage
    } catch {
      return
    }
    msg.type = eventType
    // Heartbeat is a pure liveness signal — it proves the connection is alive
    // (refreshing lastActivityAt above) but carries no payload. Do NOT dispatch
    // it to business handlers (they'd re-render / reload for every 15s tick).
    if (msg.type === 'heartbeat') return
    // 控制面广播消息（web_plugin_config_changed / web_plugin_init 等）无
    // eventStream 序号 —— 后端 SSE 无 id: 行写出，JSON 无 seq 字段（omitempty）。
    // event.lastEventId 是上一个业务事件的残留（SSE 规范：lastEventId 只被
    // 有 id 的事件推进），绝不能继承为控制消息的 seq —— 否则进入业务 dedup
    // （seq === previousSeq → return）被静默丢弃，或污染 lastSeq 水位。
    // seq 归 0 → 下方 `seq > 0` gate 跳过 dedup/水位推进，直接 dispatch。
    // 业务消息的 seq 总是 > 0（ring buffer 分配），msg.seq === undefined ⇔ 控制消息。
    const seq = typeof msg.seq === 'number' ? msg.seq : 0
    const chatID = this._chatID
    const channel = this._channel
    const cacheKey = chatID ? sessionCacheKey(channel, chatID) : null
    const prevEpoch = cacheKey ? getServerEpoch(cacheKey) : ''
    const incomingEpoch = typeof msg.epoch === 'string' ? msg.epoch : ''
    const epochChanged = Boolean(prevEpoch && incomingEpoch && prevEpoch !== incomingEpoch)
    if (cacheKey && epochChanged) {
      resetLastSeq(cacheKey)
      resetLastIteration(cacheKey)
    }
    if (cacheKey && incomingEpoch !== '') {
      setServerEpoch(cacheKey, incomingEpoch)
    }
    let replayGap = false
    // Gap CROSSED an iteration boundary → an iteration's completion delta may
    // have been lost in the gap. This is the ONLY real-data-loss case for
    // iterations: iterationHistory is an incremental delta feed and no later
    // SSE snapshot carries lost iterations. Reload from DB immediately.
    let crossedIteration = false
    if (cacheKey && seq > 0) {
      let previousSeq = getLastSeq(cacheKey)
      if (seq < previousSeq) {
        resetLastSeq(cacheKey)
        resetLastIteration(cacheKey)
        previousSeq = 0
      } else if (seq === previousSeq) {
        // resync_required 是控制事件（ring-buffer eviction / forceResync 恢复指令），
        // 不能参与业务 seq 去重。触发场景：切换会话时 reload 完成 → setLastSeq
        // 写入缓存 Y → restartSource → 新连接带 last_event_id=Y → 服务器
        // forceResync（stream 恰好暂停）→ writeSSEResyncRequired 写 id=lastSentSeq=Y
        // （== 前端缓存）。旧代码在此处 return 静默丢弃，useChatMessages 不 reload，
        // publishSSEFallbacks 又未合成 → 前端永久收不到新事件（用户报告：隔壁会话
        // cancel 后切回，SSE 停止推送，不刷新永远卡死）。resync_required 必须始终
        // dispatch（触发 useChatMessages reload 从 DB 恢复）。
        if (msg.type !== 'resync_required') return
      }
      // Track the last progress_structured iteration id for cross-iteration
      // gap detection (stateless events don't carry iterations).
      const isStateless = msg.type === 'stream_content'
        || msg.type === 'sync_progress'
        || msg.type === 'runner_status'
      if (seq > previousSeq + 1) {
        // Only trigger recovery for stateful events. Stateless events
        // (stream_content, sync_progress, runner_status) are coalesced by the
        // Hub — the server assigns a seq to each event but only delivers the
        // latest. A seq gap on a stateless event is normal coalescing
        // (intermediate values were merged), NOT a lost event. Triggering
        // restoreActiveProgress here caused an RPC storm: LLM streams at
        // ~20 tokens/sec, each coalesced stream_content triggered a
        // get_active_progress RPC.
        if (!isStateless) {
          replayGap = true
          if (msg.type === 'progress_structured') {
            const curIter = typeof msg.progress?.iteration === 'number' ? msg.progress.iteration : 0
            const prevIter = getLastIteration(cacheKey)
            if (prevIter > 0 && curIter > prevIter) {
              crossedIteration = true
            }
          }
        }
      }
      msg.seq = seq
      setLastSeq(cacheKey, seq)
      if (msg.type === 'progress_structured' && typeof msg.progress?.iteration === 'number' && msg.progress.iteration > 0) {
        setLastIteration(cacheKey, msg.progress.iteration)
      }
      // Track last known TurnID — survives terminal events (unlike progressSnapshotCache).
      // Used by restoreActiveProgress to detect cross-turn gaps after long screen-off.
      if (msg.type === 'progress_structured' && typeof msg.progress?.turn_id === 'number' && (msg.progress.turn_id as number) > 0) {
        setLastTurnID(cacheKey, msg.progress.turn_id as number)
      }
    }
    if (cacheKey && msg.type === 'resync_required') {
      const rawBaseline = msg.metadata?.baseline_seq
      if (epochChanged || rawBaseline !== undefined) {
        resetLastSeq(cacheKey)
        resetLastIteration(cacheKey)
        if (rawBaseline !== undefined) {
          const baseline = Number(rawBaseline)
          if (Number.isInteger(baseline) && baseline >= 0) {
            setLastSeq(cacheKey, baseline)
          }
        }
      }
    }
    this.eventsSinceOpen += 1
    if (chatID && isTerminalOrResyncForChat(msg, channel, chatID)) {
      this.terminalOrResyncSinceOpen = true
    }
    if (cacheKey && isProgressLifecycleEvent(msg)) {
      // 生命周期事件 ⇒ 前进一个 generation（useChatMessages 的 reload 竞态判定读它）。
      // ⚠️ 不再维护"恢复快照是否过期"的 progressVersion 比对：过期判定收口到状态机
      // 的 I5 判据（见 restoreActiveProgress 的注释，2026-09-20 用户报告的根因）。
      bumpProgressGeneration(cacheKey)
    }
    this.dispatch(msg)
    if (msg.type === 'resync_required') {
      // Ring-buffer eviction: events beyond the replay window were permanently
      // lost (progress deltas AND session busy/idle/subagent lifecycle for ANY
      // session). useChatMessages reloads this session's messages from DB (the
      // replay_gap handler); the SIDEBAR needs the same reconciliation — signal
      // the session store to clear stale executing timestamps and refresh the
      // session tree from HTTP truth.
      this.dispatchSessionsResync()
    }
    if (chatID && replayGap) {
      // Stateful seq gap = events were DROPPED in-connection (sendCh
      // backpressure during a write stall; stateless events coalesce but
      // stateful ones don't — a gap means real loss). The drop may include
      // session busy/idle events (the sidebar's real-time state source).
      // Real-time event-driven correction — the poll replacement: the gap
      // itself is the trigger (the next delivered event's seq jumped), no
      // timer. The store's debounced refresh reconciles the sidebar from HTTP.
      this.dispatchSessionsResync()
      if (crossedIteration) {
        // Gap crossed an iteration boundary (e.g. iteration 3's events, then a
        // seq gap, then iteration 4's events). Iteration 3's COMPLETION delta
        // may be lost — no later snapshot backfills it, so the DB is
        // authoritative. Reload immediately (force_reload shows a spinner);
        // restoreActiveProgress is skipped — its recovery snapshot cannot
        // repair a lost delta and would race the reload.
        this.dispatch({ type: 'replay_gap', chat_id: `${channel}:${chatID}`, metadata: { force_reload: 'true' } })
      } else {
        // Gap on the SAME iteration: lost events were snapshots (reasoning /
        // tool updates) — the recovery snapshot below covers them. No reload.
        void this.restoreActiveProgress(channel, chatID)
      }
    }
  }

  private dispatch(msg: WSMessage): void {
    // Stamp chat_id if missing — the SSEConnectionImpl knows its own chatID.
    // Without this, events that arrive without chat_id in the JSON payload
    // (many stream_content/progress events are stateless) pass through
    // normalizeEvent's chat filter (if (msgChat && ...) — falsy = no filter)
    // and are processed by ALL AgentPanels → cross-session pollution (busy
    // tab's live progress renders in idle tabs).
    if (!msg.chat_id && this._chatID) {
      msg.chat_id = this._chatID
    }
    // Stamp channel for the SAME reason: consumers key per-session state by
    // "<channel>:<chatID>" (e.g. the cached AskUser prompt). Server-side
    // server→client envelopes do NOT always carry it — the SSE reconnect
    // fallback for a pending AskUser publishes ChatID only (no Channel), and
    // the client then had to GUESS the channel (connection channel → active
    // session → default). Any mismatch silently stored the prompt under a key
    // nothing reads ⇒ the AskUser panel never appears while the ask is pending
    // (2026-09-20 incident). The connection knows its own (channel, chatID):
    // stamp it, never guess.
    if (!msg.channel && this._channel) {
      msg.channel = this._channel
    }
    if (this._chatID) {
      const cacheKey = sessionCacheKey(this._channel, this._chatID)
      if (isTerminalProgressEvent(msg)) {
        clearProgressSnapshot(cacheKey)
      } else if (msg.type === 'progress_structured' && msg.progress) {
        progressSnapshotCache.set(cacheKey, msg.progress)
      }
    }
    if (msg.type === 'session' && msg.session) {
      this.sessionHandlers.forEach((handler) => handler(msg.session!))
    }
    if ((msg.type === 'progress_structured' || msg.type === 'stream_content' || msg.type === 'sync_progress') && msg.progress) {
      this.progressHandlers.forEach((handler) => handler(msg.progress!))
    }
    // Background task output & lifecycle push (SSE): real-time output deltas
    // and start/finish status transitions for BackgroundPanel, MissionStrip, and useTasks.
    if (msg.type === 'bg_task_output' && msg.task_id) {
      if (msg.content) {
        recordBgTaskDelta(msg.task_id, msg.content)
        window.dispatchEvent(new CustomEvent('bg-task-output', {
          detail: { taskID: msg.task_id, delta: msg.content, chatID: msg.chat_id, channel: msg.channel },
        }))
      }
      if (msg.metadata?.status) {
        window.dispatchEvent(new CustomEvent('bg-task-lifecycle', {
          detail: {
            taskID: msg.task_id,
            status: msg.metadata.status,
            command: msg.metadata.command,
            chatID: msg.chat_id,
            channel: msg.channel,
          },
        }))
      }
    }
    this.messageHandlers.forEach((handler) => handler(msg))
  }

  /** Signal the session store to reconcile sidebar state against HTTP truth
   * (clear executing timestamps + session-tree refresh). Emitted when events
   * were provably lost: SSE reconnect, resync_required (ring eviction), and
   * active-progress recovery gaps. The store debounces (300ms) — several
   * connections (dockview tabs) may dispatch within the same window. */
  private dispatchSessionsResync(): void {
    if (typeof window === 'undefined') return
    window.dispatchEvent(new CustomEvent('sessions-resync'))
  }

  private async sendMessageWithRetry(msg: WSClientMessage): Promise<SendMessageResponse> {
    const requestID = msg.id || newMessageRequestID()
    const body = {
      id: requestID,
      content: msg.content ?? '',
      file_ids: msg.file_ids,
      file_names: msg.file_names,
      file_sizes: msg.file_sizes,
      upload_keys: msg.upload_keys,
      file_mimes: msg.file_mimes,
      interrupt: msg.interrupt,
      ...sessionBody(msg),
    }
    for (let attempt = 0; attempt <= SEND_RETRY_DELAYS_MS.length; attempt += 1) {
      try {
        const result = await postAPI<SendMessageResponse>('/api/message', body)
        return result
      } catch (error) {
        if (attempt === SEND_RETRY_DELAYS_MS.length) throw error
        await delay(SEND_RETRY_DELAYS_MS[attempt])
      }
    }
    throw new Error('send: exhausted retries') // unreachable — loop always returns or throws
  }

  private scheduleReplayFallback(source: EventSource, channel: string, chatID: string): void {
    this.clearReplayTimer()
    this.replayTimer = setTimeout(() => {
      this.replayTimer = null
      if (
        this.source !== source ||
        this._channel !== channel ||
        this._chatID !== chatID ||
        this.terminalOrResyncSinceOpen
      ) return
      void this.restoreActiveProgress(channel, chatID)
    }, REPLAY_GRACE_MS)
  }

  private async restoreActiveProgress(channel: string, chatID: string): Promise<void> {
    if (this.recoveryInProgress) return
    this.recoveryInProgress = true
    const sessionVersion = this.sessionVersion
    const recoveryRequestVersion = ++this.recoveryRequestVersion
    const cacheKey = sessionCacheKey(channel, chatID)
    // Snapshot the cached progress BEFORE recovery to detect TurnID changes.
    const cachedProgress = cacheKey ? progressSnapshotCache.get(cacheKey) : undefined
    try {
      // Request iterations NEWER than our local watermark. SSE may have been
      // disconnected while the agent advanced many iterations — we need the
      // delta (iteration > localWatermark) to fill the gap, otherwise the
      // rendered iteration history is non-linear (missing middle iterations).
      //
      // Watermark = the last COMPLETED iteration we already have. Using
      // cachedProgress.iteration (current in-progress iteration) would skip
      // a just-completed iteration with the same number. Derive from
      // iteration_history's last entry; fall back to 0 (all iterations).
      //
      // CRITICAL: use the last entry's iteration number MINUS 1, not the
      // last entry itself. The last entry in iteration_history is the LAST
      // COMPLETED iteration — but the backend's from_iteration filter is
      // `iteration > from_iteration` (exclusive). If we pass the last
      // completed iteration as from_iteration, the backend returns only
      // iterations AFTER it — but the last completed iteration's delta may
      // have been lost during the SSE gap. Using last-1 ensures the last
      // completed iteration is re-fetched (deduped by appendIterations).
      // This fixes "SSE reconnect sometimes loses 1-2 iterations" — the
      // watermark was too high, skipping the last 1-2 completed iterations
      // whose deltas were lost during the disconnect.
      let fromIteration = 0
      if (cachedProgress) {
        const hist = cachedProgress.iteration_history
        if (Array.isArray(hist) && hist.length > 0) {
          const last = hist[hist.length - 1] as { iteration?: number } | undefined
          if (typeof last?.iteration === 'number' && last.iteration > 0) {
            // Use last - 1 to re-fetch the last completed iteration (in case
            // its delta was lost during SSE gap). appendIterations dedups by
            // iteration number, so re-fetching is safe.
            fromIteration = Math.max(0, last.iteration - 1)
          }
        }
      }
      const progress = await this.rpc<ProgressEvent | null>('get_active_progress', {
        channel,
        chat_id: chatID,
        from_iteration: fromIteration,
      })
      if (
        this._channel !== channel ||
        this._chatID !== chatID ||
        this.sessionVersion !== sessionVersion ||
        this.recoveryRequestVersion !== recoveryRequestVersion
      ) return

      // ── Turn ended on the server (or get_active_progress returned null) ──
      // The committed reply (text event) may have been lost during the SSE
      // gap; the DB is authoritative. ALWAYS reload from DB so the complete
      // turn (user + assistant) renders. (Deliberately unconditional: an
      // earlier version gated it on a progressVersion snapshot and silently
      // skipped the reload whenever any event arrived during the RPC — the
      // in-progress turn then "vanished" until a manual refresh.)
      if (!progress || progress.phase === 'done') {
        // Turn ended: dispatch agent-idle so useSessionStore clears the
        // session's busy state. The session(idle) SSE event may have been
        // LOST during the gap — ring buffer evicted it on resync, or the
        // disconnect window dropped it — leaving executingSessionsRef with a
        // stale busy key that mergeStatus forces into running FOREVER (the
        // "stuck busy after returning from settings/background on mobile"
        // bug: the reply renders via reload, but the busy indicator never
        // clears). This branch is the AUTHORITATIVE turn-ended signal
        // (get_active_progress said done/null). agent-idle is the
        // useSessionStore-only channel — it clears running WITHOUT touching
        // the live store (unlike session(idle), which would clear the live
        // store and cause rendered iterations to vanish — see the 449 test).
        if (typeof window !== 'undefined') {
          window.dispatchEvent(new CustomEvent('agent-idle', {
            detail: { chatID, channel },
          }))
        }
        // The disconnect window may also have lost session state for OTHER
        // sessions (the current session's busy is corrected by agent-idle
        // above; busy/idle changes for background sessions never reached this
        // client). Reconcile the whole sidebar against HTTP truth.
        this.dispatchSessionsResync()
        // Turn ended on server (or no active progress). Do NOT dispatch
        // replay_gap — it triggers useChatMessages.reload() → history_replaced
        // on every tab switch (restoreActiveProgress runs when SSE reconnects
        // after visibility change). This was the root cause of "live iter
        // disappears when switching tabs after refresh" — reload() clears
        // chat.messages mid-fetch, corrupting the state machine.
        //
        // Do NOT dispatch session(idle) either — it clears the live store
        // (liveMessage returns null), causing rendered iterations to vanish.
        //
        // Instead: dispatch nothing (EXCEPT the agent-idle window event above
        // — useSessionStore-only). Recovery is handled by:
        //   1. SSE last_event_id replay (server replays missed text/session events)
        //   2. activateSession's refresh() (updates sidebar busy state)
        //   3. useChatMessages initial history fetch (committed messages already loaded)
        //   4. resync_required (if ring buffer evicted events → replay_gap with
        //      force_reload, which IS needed for real data loss)
        return
      }
      // Gap-too-large guard: the incremental iteration gap between our
      // watermark and the server's current iteration exceeds the transfer
      // threshold — the server signals resync instead of shipping dozens of
      // iteration-history entries. Reload from DB (authoritative), same as
      // replay_gap. Do NOT dispatch progress_structured with the resync
      // snapshot (its iterationHistory is intentionally nil).
      if (progress.resync_required) {
        this.dispatch({ type: 'replay_gap', chat_id: `${channel}:${chatID}` })
        return
      }
      // ⛔ 不能因 progressVersion 变化而**静默丢弃**快照（用户 2026-09-20 报告：
      // 「熄屏后新迭代 live 时会渲染、完成即消失，历史卡死在熄屏前的进度」+
      //  「catch up 失败应该直接 session reload，我怀疑是现在静默失败」）。
      // 断连窗口里丢掉的迭代**只能**靠这份快照或 DB reload 补齐 —— 新事件不会
      // 重放它们（流式帧只带当前迭代的全量文本，结构化事件只带 0-1 条 delta）。
      // 旧实现 `if (this.progressVersion !== progressVersion) return` 在
      // **流式期间几乎恒成立**（每个结构化事件都 bump progressVersion）⇒ 快照
      // 被静默扔掉 ⇒ 迭代永久缺失（消息越长/事件越密越必然）。
      // 安全性：快照走 normalize → `iteration` case，由 I5 的「seq ≤ 水位**且**
      // 无新信息才丢弃」判据去重（携带缺失迭代 ⇒ 应用；纯重放 ⇒ 丢弃），且
      // 迭代是 append-only union、content 非空优先 ⇒ 应用过期快照不会回退。
      bumpProgressGeneration(cacheKey)

      // ── Detect real data loss: TurnID changed or iteration advanced in gap ──
      // SSE event gaps are normal (stateless coalescing, buffer drops) and the
      // recovery snapshot below covers most of them — progress_structured is a
      // SNAPSHOT, later events supersede earlier ones.
      //
      // **Two-source turn ID comparison** (2026-09-18 P0 线性一致性修复):
      // `cachedProgress` (progressSnapshotCache) is cleared by terminal events
      // (text/phase_done) — after a long screen-off, it's null even if the
      // previous turn was valid. `lastTurnIDCache` is NOT cleared by terminal
      // events and survives turn completion. We check BOTH: cachedProgress for
      // the common case (snapshot still alive), lastTurnIDCache for the
      // long-gap case (snapshot was cleared by the previous turn's terminal
      // event while the user was away).
      const cachedTurnID = cachedProgress && typeof cachedProgress.turn_id === 'number'
        ? cachedProgress.turn_id
        : (cacheKey ? getLastTurnID(cacheKey) : 0)
      const serverTurnID = progress && typeof progress.turn_id === 'number' ? progress.turn_id : 0
      const turnIDChanged = cachedTurnID > 0 && serverTurnID > 0 && cachedTurnID !== serverTurnID
      const sameTurn = cachedTurnID > 0 && serverTurnID > 0 && cachedTurnID === serverTurnID

      // Iteration gap: same turn, server advanced iterations.
      // ≤100 → catch-up (the from_iteration fetch above already covers this;
      //   the recovery snapshot dispatches the delta — appendIterations merges).
      // >100 → force reload from DB (too many iterations lost for incremental
      //   recovery to be reliable).
      const cachedIter = cachedProgress?.iteration ?? (cacheKey ? getLastIteration(cacheKey) : 0)
      const newIter = progress?.iteration ?? 0
      const iterationGap = sameTurn && cachedIter > 0 && newIter > 0 && newIter > cachedIter
      const iterationGapSize = iterationGap ? newIter - cachedIter : 0
      const MAX_CATCH_UP_ITERATIONS = 100

      if (turnIDChanged) {
        // Turn gap: the server is on a different turn — the previous turn's
        // committed message (text event) may have been lost during the SSE
        // disconnect window. Force reload from DB (authoritative).
        this.dispatch({ type: 'replay_gap', chat_id: `${channel}:${chatID}`, metadata: { force_reload: 'true' } })
        this.dispatchSessionsResync()
        return
      }
      if (iterationGap && iterationGapSize > MAX_CATCH_UP_ITERATIONS) {
        // Same turn but iteration gap too large (>100): incremental recovery
        // is unreliable — reload from DB.
        this.dispatch({ type: 'replay_gap', chat_id: `${channel}:${chatID}`, metadata: { force_reload: 'true' } })
        this.dispatchSessionsResync()
        return
      }
      // iterationGap ≤ 100: fall through — the recovery snapshot (dispatched
      // below) carries the missing iterations via from_iteration delta. The
      // store's appendIterations merges them in (deduped by iteration number).
      // No reload needed — this is the "catch-up" path.

      // Recovery snapshot — carry its seq so setStructuredTools can apply the
      // stale watermark check (an old snapshot must not roll back a newer
      // live state that SSE already delivered during the reconnect window).
      this.dispatch({
        type: 'progress_structured',
        chat_id: chatID,
        progress,
      })
      // Dispatch busy so the sidebar shows running state after SSE reconnect.
      // Without this, a busy event lost during the SSE gap leaves the sidebar
      // stuck on idle until the next refresh.
      this.dispatch({
        type: 'session',
        session: { channel, chat_id: chatID, action: 'busy' },
      })
    } catch (err) {
      // ⛔ 绝不能静默失败（用户 2026-09-20 报告 + 明确要求：
      // 「catch up 失败应该直接 session reload，我怀疑是现在静默失败导致 bug」）。
      // 本会话在断连窗口丢掉的迭代**没有第二个来源**（新事件不会重放它们），
      // 静默 return 会让界面永久停在旧进度、且 live 与已渲染迭代互相矛盾。
      // 降级为全量 DB reload（权威），并留下可诊断的日志（不再无声无息）。
      console.warn('[SSE] active-progress recovery failed — falling back to DB reload', {
        channel,
        chatID,
        err,
      })
      this.dispatch({
        type: 'replay_gap',
        chat_id: `${channel}:${chatID}`,
        metadata: { force_reload: 'true' },
      })
      this.dispatchSessionsResync()
    } finally {
      this.recoveryInProgress = false
    }
  }

  private startPolling(): void {
    if (this.pollTimer || !this._chatID) return
    this.pollTimer = setInterval(() => {
      void this.pollSessionStatus()
    }, STATUS_POLL_MS)
  }

  private async pollSessionStatus(): Promise<void> {
    if (this.pollRequestToken || !this._chatID) return
    const token = {}
    const chatID = this._chatID
    const channel = this._channel
    const source = this.source
    this.pollRequestToken = token
    try {
      await postAPI('/api/session/status', { channel, chat_id: chatID })
      if (
        this._chatID !== chatID ||
        this._channel !== channel ||
        this._connected ||
        this.source !== source
      ) return
      if (!source || source.readyState === 2) {
        source?.close()
        this.source = null
        this.connect()
      }
    } catch {
      // Continue polling until the native EventSource reconnects.
    } finally {
      if (this.pollRequestToken === token) this.pollRequestToken = null
    }
  }

  private clearPoll(): void {
    if (this.pollTimer) {
      clearInterval(this.pollTimer)
      this.pollTimer = null
    }
    this.pollRequestToken = null
  }

  /**
   * Half-open connection watchdog. The browser EventSource does NOT fire
   * onerror when the server dies / network cuts without a TCP reset — events
   * (incl. the 15s heartbeat) simply stop arriving and the stream freezes with
   * no reconnect banner. Every 15s we check whether any SSE event arrived in
   * the last 45s (3 heartbeat periods); if not, declare the connection dead:
   * mark disconnected (shows "Reconnecting…"), start REST polling, and force a
   * reconnect. The next heartbeat/event refreshes lastActivityAt, so a healthy
   * connection never trips this.
   */
  private startWatchdog(): void {
    this.clearWatchdog()
    this.watchdogTimer = setInterval(() => {
      this.checkStaleConnection()
    }, WATCHDOG_CHECK_MS)
  }

  private checkStaleConnection(): void {
    if (this.disposed || !this.source) return
    const staleFor = Date.now() - this.lastActivityAt
    if (staleFor < STALE_CONNECTION_MS) return
    // Connection is half-open: no event (incl. heartbeat) for 45s while we
    // thought it was alive. Force the disconnect path.
    console.warn(`[SSE_STALE] No SSE event for ${Math.round(staleFor / 1000)}s — declaring connection dead and reconnecting`, {
      chatID: this._chatID,
      channel: this._channel,
      readyState: this.source.readyState,
    })
    const source = this.source
    this.reconnecting = true
    this.setConnected(false)
    this.startPolling()
    if (source && source.readyState !== 2) {
      source.close()
    }
    this.source = null
    this.connect()
  }

  private clearWatchdog(): void {
    if (this.watchdogTimer) {
      clearInterval(this.watchdogTimer)
      this.watchdogTimer = null
    }
  }

  private clearReplayTimer(): void {
    if (!this.replayTimer) return
    clearTimeout(this.replayTimer)
    this.replayTimer = null
  }

  private setConnected(value: boolean): void {
    if (this._connected === value) return
    this._connected = value
    this.connHandlers.forEach((handler) => handler(value))
  }

  private subscribeHandler<T>(handlers: Set<Handler<T>>, handler: Handler<T>): () => void {
    handlers.add(handler)
    return () => handlers.delete(handler)
  }

  // Stubs for WSConnection interface methods implemented by MultiSSEManager wrapper.
  // SSEConnectionImpl itself manages a single connection; multi-subscription
  // logic lives in MultiSSEManager.
  addSubscription(_chatID: string, _channel: string): string {
    throw new Error('Use MultiSSEManager.addSubscription for multi-connection support')
  }
  removeSubscription(_id: string): void {
    throw new Error('Use MultiSSEManager.removeSubscription for multi-connection support')
  }
}

/**
 * MultiSSEManager — manages multiple SSE connections for concurrent Agent panels.
 *
 * The Web UI opens multiple Agent panels simultaneously (main Agent + SubAgent
 * tabs). Each panel needs its own SSE stream to receive live progress events.
 * The old design used a single EventSource that was "handed off" to the active
 * panel — switching tabs disconnected the non-active panel's stream, freezing
 * its progress display.
 *
 * MultiSSEManager creates one SSEConnectionImpl per (chatID, channel) pair.
 * All SSE connections share the same message/session/progress/connection
 * handlers, so consumers that call `ws.onMessage()` receive events from all
 * connections. Event routing is done via the existing `matchesChatID` 3-layer
 * filter in useProgressStream.
 *
 * The "primary" connection (legacy `subscribe`/`disconnect`/`chatID`/`channel`)
 * is kept for backward compatibility — used by useSessionStore for ask_user
 * routing and by TerminalPanel for its own SSE lifecycle.
 */
export class MultiSSEManager implements WSConnection {
  private primary: SSEConnectionImpl
  private extra = new Map<string, SSEConnectionImpl>()
  private disposed = false
  // primary 引用计数（split view）：两个 AgentPanel 同 chatID 各得 'primary'
  // 订阅，关一个 removeSubscription('primary') 直接 disconnect 会断掉存活
  // 面板的 SSE。计数归零才真正 disconnect。legacy subscribe()/disconnect()
  // 不走计数（直通 primary 的单订阅语义，与旧实现一致）。
  private primaryRefs = 0

  // Track registered handlers so new connections can be subscribed to them.
  private messageHandlers = new Set<Handler<WSMessage>>()
  private sessionHandlers = new Set<Handler<SessionEvent>>()
  private progressHandlers = new Set<Handler<ProgressEvent>>()
  private connHandlers = new Set<Handler<boolean>>()

  // Aggregate connection state: true if ANY connection (primary or extra)
  // is connected. When a split-view panel is closed, its SSE disconnects —
  // but other panels' SSE may still be alive. The aggregate prevents the
  // "reconnecting" banner from showing on surviving panels.
  private aggregateConnected = false

  constructor() {
    this.primary = new SSEConnectionImpl()
    // Track primary's connection state changes → recompute aggregate.
    this.primary.onConnectionChange(() => this.recomputeConnected())
  }

  get connected(): boolean {
    return this.aggregateConnected
  }

  /** Recompute the aggregate connection state from all active connections. */
  private recomputeConnected(): void {
    const next = this.primary.connected || Array.from(this.extra.values()).some((c) => c.connected)
    if (next !== this.aggregateConnected) {
      this.aggregateConnected = next
      this.connHandlers.forEach((h) => h(next))
    }
  }

  get chatID(): string | null {
    return this.primary.chatID
  }

  get channel(): string | null {
    return this.primary.channel
  }

  /** Legacy single-subscribe — delegates to the primary connection. */
  subscribe(chatID: string, channel = 'web'): void {
    this.primary.subscribe(chatID, channel)
  }

  /** Legacy single-disconnect — delegates to the primary connection. */
  disconnect(): void {
    this.primary.disconnect()
  }

  /**
   * Add a persistent SSE subscription for a chatID+channel.
   * If the primary connection already targets this (chatID, channel), no extra
   * connection is created — the primary is reused.
   * Returns a subscription ID for later removal.
   */
  addSubscription(chatID: string, channel: string): string {
    if (this.disposed) return ''

    // If the primary connection is idle (no chatID), use it as the primary sub.
    if (!this.primary.chatID && !this.primary.channel) {
      this.primary.subscribe(chatID, channel)
      this.primaryRefs = 1
      return 'primary'
    }

    // If the primary already targets this pair, return it.
    if (this.primary.chatID === chatID && this.primary.channel === channel) {
      this.primaryRefs += 1
      return 'primary'
    }

    // Check if an extra connection already exists for this pair.
    const key = `${channel}:${chatID}`
    if (this.extra.has(key)) {
      return key
    }

    // Create a new SSE connection for this pair.
    const conn = new SSEConnectionImpl()
    // Subscribe the new connection to all existing handlers before connecting.
    for (const h of this.messageHandlers) conn.onMessage(h)
    for (const h of this.sessionHandlers) conn.onSession(h)
    for (const h of this.progressHandlers) conn.onProgress(h)
    // Track this connection's state for aggregate recompute (NOT direct
    // connHandlers — the aggregate prevents a single connection's disconnect
    // from showing "reconnecting" on all panels).
    conn.onConnectionChange(() => this.recomputeConnected())
    conn.subscribe(chatID, channel)
    this.extra.set(key, conn)
    return key
  }

  /** Remove a persistent SSE subscription by its ID. */
  removeSubscription(id: string): void {
    if (id === 'primary') {
      // 引用计数归零才 disconnect（split view 多面板共享 primary，关一个
      // 不能断掉存活面板的连接）。idle→subscribe 首次 + 复用各 +1，
      // 计数到 0 说明没有存活面板再用 primary —— 断开回 idle 供下次复用。
      this.primaryRefs -= 1
      if (this.primaryRefs > 0) return
      if (this.primaryRefs < 0) this.primaryRefs = 0
      // Disconnect the primary connection back to idle state so it can be
      // reused by the next addSubscription call. Without this, the primary
      // SSE connection stays open after the panel closes, leaking resources.
      this.primary.disconnect()
      this.recomputeConnected()
      return
    }
    const conn = this.extra.get(id)
    if (conn) {
      conn.dispose()
      this.extra.delete(id)
      this.recomputeConnected()
    }
  }

  async send(msg: WSClientMessage): Promise<SendMessageResponse | undefined> {
    return this.primary.send(msg)
  }

  rpc<T = unknown>(method: string, params?: unknown): Promise<T> {
    return this.primary.rpc(method, params)
  }

  setLastSeq(chatID: string, seq: number, channel?: string): void {
    this.primary.setLastSeq(chatID, seq, channel)
  }

  onMessage = (handler: Handler<WSMessage>): (() => void) => {
    this.messageHandlers.add(handler)
    const unsubPrimary = this.primary.onMessage(handler)
    const unsubs: (() => void)[] = [unsubPrimary]
    for (const conn of this.extra.values()) {
      unsubs.push(conn.onMessage(handler))
    }
    return () => {
      this.messageHandlers.delete(handler)
      unsubs.forEach((u) => u())
    }
  }

  onSession = (handler: Handler<SessionEvent>): (() => void) => {
    this.sessionHandlers.add(handler)
    const unsubPrimary = this.primary.onSession(handler)
    const unsubs: (() => void)[] = [unsubPrimary]
    for (const conn of this.extra.values()) {
      unsubs.push(conn.onSession(handler))
    }
    return () => {
      this.sessionHandlers.delete(handler)
      unsubs.forEach((u) => u())
    }
  }

  onProgress = (handler: Handler<ProgressEvent>): (() => void) => {
    this.progressHandlers.add(handler)
    const unsubPrimary = this.primary.onProgress(handler)
    const unsubs: (() => void)[] = [unsubPrimary]
    for (const conn of this.extra.values()) {
      unsubs.push(conn.onProgress(handler))
    }
    return () => {
      this.progressHandlers.delete(handler)
      unsubs.forEach((u) => u())
    }
  }

  onConnectionChange = (handler: Handler<boolean>): (() => void) => {
    this.connHandlers.add(handler)
    // Fire immediately with the current aggregate state so the new subscriber
    // doesn't have to wait for the next state change to sync.
    handler(this.aggregateConnected)
    // No per-connection subscription needed — the constructor and
    // addSubscription already subscribe to recomputeConnected, which fires
    // all connHandlers when the aggregate state changes.
    return () => {
      this.connHandlers.delete(handler)
    }
  }

  dispose(): void {
    if (this.disposed) return
    this.disposed = true
    this.primary.dispose()
    for (const conn of this.extra.values()) {
      conn.dispose()
    }
    this.extra.clear()
    this.messageHandlers.clear()
    this.sessionHandlers.clear()
    this.progressHandlers.clear()
    this.connHandlers.clear()
  }
}

function sessionBody(msg: WSClientMessage): { channel?: string; chat_id?: string } {
  return { channel: msg.channel, chat_id: msg.chat_id }
}

function delay(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms))
}

function newMessageRequestID(): string {
  const id = globalThis.crypto?.randomUUID?.()
  return id ? id.replaceAll('-', '') : `web-${Date.now()}-${Math.random().toString(36).slice(2)}`
}

function isProgressLifecycleEvent(msg: WSMessage): boolean {
  if (
    msg.type === 'progress_structured' ||
    msg.type === 'sync_progress' ||
    msg.type === 'text'
  ) return true
  if (msg.type !== 'session') return false
  return ['busy', 'idle', 'deleted', 'HistoryCompacted'].includes(msg.session?.action ?? '')
}

function isTerminalProgressEvent(msg: WSMessage): boolean {
  if (msg.type === 'text') return true
  if (msg.progress?.phase === 'done') return true
  if (msg.type !== 'session') return false
  return ['busy', 'idle', 'deleted', 'HistoryCompacted'].includes(msg.session?.action ?? '')
}

function isTerminalOrResyncForChat(msg: WSMessage, channel: string, chatID: string): boolean {
  if (msg.type === 'resync_required') return true
  if (msg.type === 'text') {
    if (!msg.chat_id || msg.chat_id === chatID || msg.chat_id === `${channel}:${chatID}`) return true
    return false
  }
  if (msg.type === 'progress_structured' && msg.progress?.phase === 'done') {
    const pChat = msg.progress.chat_id || msg.chat_id
    if (!pChat || pChat === chatID || pChat === `${channel}:${chatID}`) return true
    return false
  }
  if (msg.type === 'session') {
    const action = msg.session?.action ?? ''
    if (action !== 'idle' && action !== 'deleted') return false
    const evChat = msg.session?.chat_id || msg.chat_id
    const evChannel = msg.session?.channel || msg.channel || channel
    return Boolean(evChat) && evChat === chatID && evChannel === channel
  }
  return false
}
