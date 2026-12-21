import { backendFetch } from '@/lib/api'
/**
 * useProgressStream — subscribes a ProgressStore to the SSE event stream for one
 * chatID and exposes the live progress + streaming-preview message (Spec 3/4).
 *
 * Event mapping (see protocol/ws.go, channel/web/web.go):
 *   stream_content      → append to streamContent/reasoningStreamContent +
 *                         patch streamingTools (stream-only, no snapshot replace)
 *   progress_structured → applyStructuredEvent (carry-forward + iteration
 *                         snapshot + replace non-stream fields)
 *   text                → finalize: hand the full text to onAssistantComplete,
 *                         then reset the store for the next turn.
 *   session(HistoryCompacted) → onHistoryCompacted (reset + reload)
 *   session(idle)       → defensive finalize if stream content accumulated
 *                         without a trailing `text`.
 *
 * The hook returns:
 *   - `progressSnapshot`: throttled immutable ProgressSnapshot (useSyncExternalStore)
 *   - `liveMessage`: a transient assistant ChatMessage built from the snapshot,
 *     so the list can render it inline without waiting for finalization.
 *   - `isStreaming`: true while there is accumulated streaming content.
 *
 * `liveMessage` is derived from the same store snapshot (memoized), so it only
 * changes when the snapshot changes — i.e. at most once per frame.
 */
import { useEffect, useLayoutEffect, useMemo, useRef } from 'react'
import { useSyncExternalStore } from 'react'

import { ProgressStore, mergeIterations, normalizeWebSubAgents, normalizeWebTools } from '@/components/agent/progressStore'
import { MessageStore } from '@/components/agent/messageStore'
import {
  historyProgressToLive,
  normalizeWebIteration,
  parseWebIterations,
} from '@/components/agent/normalize'
import type { WSConnection } from '@/types/ws'
import { dispatchAgentIdle } from '@/lib/sessionEvents'
import type {
  ProgressSnapshot,
  WebIteration,
  ChatMessage,
  TodoItem,
  TokenUsageInfo,
  StreamStatsInfo,
} from '@/types/shared'
import { EMPTY_PROGRESS_SNAPSHOT, todoStatusOf } from '@/types/shared'
import type { HistProgress } from '@/components/agent/api'
import type { WSMessage, WebToolProgress, GoalInfo } from '@/types/shared'
import { sessionCacheKey } from '@/lib/webCache'

interface UseProgressStreamOptions {
  /** Chat ID this stream tracks (events for other chats are ignored). */
  chatID: string | null
  /** Channel this stream tracks. Progress events may qualify chat_id as channel:chatID. */
  channel?: string
  /** Called with the finalized assistant text when a `text` event arrives. */
  onAssistantComplete?: (finalText: string, iterations: WebIteration[], eventSeq?: number, turnID?: number, insertBeforeLastUser?: boolean) => void
  /** Called when the turn is cancelled (cancel ack). Should NOT re-render the
   *  message list — the user already sees the streamed content as-is.
   *  Only reset the live progress store. */
  onCancelComplete?: () => void
  /** Called when a bg notification / cron triggers a new turn — displays the injected user message. */
  onInjectUserMessage?: (content: string, turnID: number, isNotification: boolean) => void
  /** Called when turn_started arrives — the frontend should enter busy mode. */
  onTurnStarted?: (turnID: number, trigger: string) => void
  /** Called when the server signals HistoryCompacted (reset + reload). */
  onHistoryCompacted?: () => void
  /** Called when the server signals a slash-command session reset (/new). */
  onSessionReset?: () => void
  /**
   * Called when the live iterationHistory develops an internal id gap (an
   * iteration's delta was dropped on the wire — incremental data loss that no
   * later SSE snapshot can backfill). The caller should reload from DB.
   */
  onIterationGap?: () => void
  /**
   * Optional live-progress snapshot from history (active_progress). When the
   * tracked chat is busy (phase != done) this hydrates the store so a page
   * refresh resumes the progress panel instead of showing an empty stream.
   * Spec 4 §3.8.
   */
  initialProgress?: HistProgress | null
  /**
   * 历史（fetchHistory 的 committed messages）是否已 ready。切换会话 / 首次
   * 加载时 history 未 ready（loading=true），此时 SSE 的 live 事件必须延迟写入
   * MessageStore —— 否则 live 行先于 history 渲染（用户要求：必须两个数据都
   * 拿到后一起渲染）。history ready 后由 hydration（active_progress）+ 后续
   * SSE 恢复 live。
   */
  historyReady?: boolean
  /** The realtime connection (injected from DockviewContext for isolated roots). */
  ws: WSConnection
  /** Disable subscriptions for read-only panes such as SubAgent history tabs. */
  disabled?: boolean
  /** 共享 MessageStore（方案 A Step 3）：live 事件写入 MessageStore（渲染行由
   *  store.toRows() 输出含 live 行）；不传则仅用 progressStore（旧路径）。 */
  messageStore?: MessageStore
}

export interface UseProgressStreamResult {
  /** Throttled immutable progress snapshot. */
  progressSnapshot: ProgressSnapshot
  /** Transient streaming assistant message, or null when idle. */
  liveMessage: ChatMessage | null
  /** True while there is accumulated streaming content. */
  isStreaming: boolean
  /** Full internal ProgressStore state (un-throttled current + lastTurnID) —
   *  for the REC developer tool's 100%-frontend-reconstruction state dump. */
  dumpFullState: () => { current: ProgressSnapshot; lastTurnID: number }
  /** Reset the progress store (clear live message + iterations). */
  resetProgress: () => void
}

/**
 * 3-layer chatID check: some messages carry chat_id at the top level (text),
 * some in msg.session.chat_id (session events), and some in msg.progress.chat_id
 * with a "web:" prefix (stream_content, progress_structured). Strip the prefix
 * and compare.
 *
 * If the message carries NO chat_id in any layer, it passes through (legacy
 * behavior — early events may not carry chat_id).
 */
export function matchesChatID(msg: WSMessage, targetChatID: string, targetChannel = 'web'): boolean {
  // If no chat_id anywhere, don't filter (legacy behavior)
  if (!msg.chat_id && !msg.session?.chat_id && !msg.progress?.chat_id) {
    return true
  }
  // Layer 1: top-level chat_id
  if (msg.chat_id === targetChatID) return true
  if (msg.chat_id === `${targetChannel}:${targetChatID}`) return true
  // Layer 2: session.chat_id
  if (msg.session?.chat_id === targetChatID) return true
  if (msg.session?.chat_id === `${targetChannel}:${targetChatID}`) return true
  // Layer 3: progress.chat_id may be bare or channel-qualified.
  if (msg.progress?.chat_id) {
    const progressChatID = String(msg.progress.chat_id)
    if (progressChatID === targetChatID || progressChatID === `${targetChannel}:${targetChatID}`) return true
  }
  return false
}

export function useProgressStream({
  chatID,
  channel = 'web',
  onAssistantComplete,
  onCancelComplete,
  onHistoryCompacted,
  onInjectUserMessage,
  onTurnStarted,
  onSessionReset,
  onIterationGap,
  initialProgress,
  ws,
  messageStore,
  disabled = false,
  historyReady = true,
}: UseProgressStreamOptions): UseProgressStreamResult {
  const storeRef = useRef<ProgressStore | null>(null)
  if (storeRef.current === null) {
    storeRef.current = new ProgressStore()
  }
  const store = storeRef.current

  // historyReady gate：history（fetchHistory committed）未 ready 时，SSE live
  // 事件延迟写入 MessageStore（避免 live 先于 history 渲染）。ref 化避免
  // onMessage handler 重订阅。
  const historyReadyRef = useRef(historyReady)
  historyReadyRef.current = historyReady

  // Keep the latest callbacks in refs so the effect's handlers don't re-subscribe
  // whenever the parent re-renders.
  const completeRef = useRef(onAssistantComplete)
  completeRef.current = onAssistantComplete
  const cancelCompleteRef = useRef(onCancelComplete)
  cancelCompleteRef.current = onCancelComplete
  const compactedRef = useRef(onHistoryCompacted)
  compactedRef.current = onHistoryCompacted
  const resetRef = useRef(onSessionReset)
  resetRef.current = onSessionReset
  const injectRef = useRef(onInjectUserMessage)
  injectRef.current = onInjectUserMessage
  const turnStartedRef = useRef(onTurnStarted)
  turnStartedRef.current = onTurnStarted
  const iterationGapRef = useRef(onIterationGap)
  iterationGapRef.current = onIterationGap
  // One-shot per store-lifetime: iterationHistory gap (incremental delta lost)
  // fires reload once; reset only when the history becomes contiguous again.
  const iterationGapFiredRef = useRef(false)
  // True right after a session switch (chatID changed → store.fullReset). The
  // store is BLANK at that moment and the server's active_progress is the ONLY
  // source of the session's full iterationHistory — the storeActive guard must
  // NOT block the first hydration replace, or the pre-switch iterations stay
  // lost forever (user report: "来回切换会话后迭代消失"). Cleared after the
  // first successful replace.
  const sessionSwitchedRef = useRef(false)

  // Guard against multiple onAssistantComplete calls per turn.
  // Reset to false when new streaming begins (stream_content arrives).
  const finalizedRef = useRef(false)
  // 最后一次 finalize 的 turnID：text/cancel 时记录。finalized guard 用它区分
  // 旧 turn（turn_id <= finalizedTurnID，迟到事件丢弃）与新 turn（turn_id 更大，
  // 放行 —— 用户场景：cancel 后新 turn 的 progress_structured 不能被
  // finalized 状态阻塞，否则 live 永不渲染卡"思考中"）。
  const finalizedTurnIDRef = useRef(0)
  // Set when commitLiveProgressAndReset commits old turn's content (turn_started
  // with hadVisibleProgress=true). Prevents initialProgress hydration from
  // re-introducing old turn's iterationHistory into the new turn's store.
  // Cleared when the first structured event of the new turn arrives (stream_content
  // or progress_structured with phase != done).
  const turnCommittedRef = useRef(false)
  // Set when PhaseDone is received. Prevents session(idle) from defensively
  // finalizing — PhaseDone means the turn ended, and the text event (normal
  // or cancel ack) is the authoritative finalizer. Without this, if
  // session(idle) arrives before text(cancelled), the defensive finalize
  // commits stale streamContent that the backend already persisted to DB →
  // duplicate message on history reload.
  const phaseDoneRef = useRef(false)
  const prevProgressCacheKeyRef = useRef<string | null>(null)

  // Track chatID inside the handlers via ref so we don't tear down the store on
  // every chat switch (we just reset it).
  const chatIDRef = useRef(chatID)
  chatIDRef.current = chatID

  // ── Cross-session global state pollution guard ──
  // store (ProgressStore) is a useRef created ONCE — it survives chatID changes
  // (AgentPanel does NOT remount useProgressStream on session switch; there is
  // no key on the hook). The OLD session's lastIter/iterationHistory/lastTurnID
  // and the finalized/phaseDone/turnCommitted refs stay behind and POISON the
  // NEW session's event handling: iterations mis-judged as regressed, late
  // events dropped by the finalized/phaseDone guards, iterationHistory mixed
  // with the old session — the new session's turn vanishes (user report:
  // "怀疑和不同 session 之间全局状态污染有关"; only a full page refresh,
  // which rebuilds everything, clears it). Reset everything on chat switch.
  // fullReset() clears lastTurnID + lastIter + all iteration state so the
  // hydration effect can restore the new session cleanly.
  const prevChatIDRef = useRef(chatID)
  useEffect(() => {
    if (prevChatIDRef.current !== chatID) {
      prevChatIDRef.current = chatID
      store.fullReset()
      finalizedRef.current = false
      phaseDoneRef.current = false
      turnCommittedRef.current = false
      // ⚠️ 必须重置 finalizedTurnIDRef —— turn_id 是【每会话独立】计数器
      // （agent.go ss.turnIDSeq，DB 恢复）。会话 A 的 turn_id 可能已到 50，
      // 切到会话 B（turn_id 从 1 开始）后若不重置，残留 50 会让会话 B 的
      // 所有事件（turn_id <= 50）被 stream_content/progress_structured 分支
      // 的 finalizedTurnID 检查无条件丢弃 → SSE 持续到达但前端永不更新
      // （用户报告："切换会话后卡死，dev tool SSE 一直更新进度，思考内容
      // 输出一半后卡死。gap 检测不生效"——事件根本没进 store，迭代号从不
      // 前进，gap 永不触发）。
      if (finalizedTurnIDRef) finalizedTurnIDRef.current = 0
    }
  }, [chatID, store])

  // ── RENDER_LOSS diagnostic ──
  // Catch the "already-rendered content vanished during streaming" bug class
  // (turn-vanish reports) at the exact mutation: any streaming turn whose
  // iterationHistory or lastIter drops to zero means already-rendered
  // iterations disappeared from the live row. This MUST never happen — the log
  // pinpoints the corrupting event so the root cause can be fixed at the source
  // instead of patching symptoms. Non-streaming (turn ended) is excluded — the
  // committed reply replaces the live row legitimately.
  useEffect(() => {
    let prevIterCount = store.getSnapshot().iterationHistory.length
    let prevLastIter = store.getSnapshot().lastIter
    return store.subscribe(() => {
      const s = store.getSnapshot()
      if (s.streaming) {
        if (prevIterCount > 0 && s.iterationHistory.length === 0) {
          console.error('[RENDER_LOSS] iterationHistory cleared during streaming', {
            prev: prevIterCount,
            lastIter: s.lastIter,
            phase: s.phase,
            turnID: s.turnID,
            chatID,
          })
        }
        if (prevLastIter > 0 && s.lastIter === 0) {
          console.error('[RENDER_LOSS] lastIter reset during streaming', {
            prev: prevLastIter,
            phase: s.phase,
            turnID: s.turnID,
            chatID,
          })
        }
      }
      prevIterCount = s.iterationHistory.length
      prevLastIter = s.lastIter
    })
  }, [store, chatID])

  const progressCacheKey = chatID ? sessionCacheKey(channel, chatID) : null

  const progressSnapshot = useSyncExternalStore(
    store.subscribe,
    store.getSnapshot,
    store.getSnapshot,
  )

  // Switch immediately to this chat's in-memory snapshot while history refreshes.
  useLayoutEffect(() => {
    finalizedRef.current = false
    phaseDoneRef.current = false
    // Full reset on chatID change (including todos — different session).
    // On non-chatID triggers (disabled toggle), preserve todos via reset().
    if (progressCacheKey !== prevProgressCacheKeyRef.current) {
      const prevKey = prevProgressCacheKeyRef.current
      prevProgressCacheKeyRef.current = progressCacheKey
      // Session switch: the store is blanked and the server's active_progress
      // is the ONLY source of the session's full iterationHistory. Let the
      // first hydration replace run even if new SSE events make the store
      // look active — otherwise pre-switch iterations are lost forever
      // ("来回切换会话后迭代消失"). Only when switching (prevKey was set);
      // first mount must NOT bypass the storeActive guard.
      if (prevKey !== null) {
        sessionSwitchedRef.current = true
      }
      // No snapshot cache — the server's active_progress (via reload) is the
      // single authority for the session's todos/iterations. A cached snapshot
      // can be stale and re-render wrong progress (user report: "全是缓存的错误"
      // — 思考中卡死、进度跳变). Always full-reset and let hydration restore.
      store.fullReset()
      // ⚠️ 必须重置 finalizedTurnIDRef（同 useEffect 的 chatID 分支）：turn_id
      // 每会话独立，旧会话残留的 turn_id 会拦截新会话所有事件（SSE 更新但
      // 前端卡死）。
      if (finalizedTurnIDRef) finalizedTurnIDRef.current = 0
    } else {
      // CRITICAL: NEVER wipe a turn that is actively streaming. This branch
      // fires when `disabled` toggles (SSE subscription/connection state flips)
      // while the chatKey is unchanged. The OLD code called store.reset()
      // unconditionally — a mid-turn disabled flake (subscribe toggling during
      // reconnect, session-status jitter) BLANKED the entire live store →
      // liveMessage null → the whole live turn vanished from the DOM for the
      // duration (user report: [RENDER_LOSS_ROWS] rowsLen:0, liveMessageId:
      // null, busy:true). The live store is driven by SSE events and has its
      // own lifecycle — a subscription-state toggle must not wipe it. Only
      // reset when the store is genuinely idle (turn over: streaming=false and
      // no active/running phase), mirroring the hydration-effect guard.
      const snap = store.getSnapshot()
      const storeActive =
        snap.streaming ||
        snap.phase === 'thinking' ||
        snap.phase === 'tool_exec' ||
        snap.phase === 'running' ||
        snap.phase === 'frozen'
      if (!storeActive) store.reset()
    }
    if (disabled) {
      return
    }
  }, [store, progressCacheKey, disabled])

  // Hydrate from history when initialProgress changes (after reload completes).
  // Separated from the reset effect so that a chatID change does NOT hydrate
  // with the stale initialProgress from the previous session — only the new
  // session's data triggers hydration (Spec 5 §2.7).
  useEffect(() => {
    if (disabled) return
    const snap = store.getSnapshot()
    // CRITICAL: NEVER wipe a turn that is actively streaming. reload() may
    // complete mid-turn with active_progress=null (rewind cleared the server
    // snapshot, or the fetch raced the snapshot registration, or the reload was
    // triggered by an SSE seq gap). Resetting here makes the ENTIRE live turn
    // vanish from the DOM (user report: "agent turn 消失" — the turn's rows
    // disappear completely, not a blank area) until the next SSE event refills
    // the store. If SSE is still pushing events (streaming=true or an active
    // phase), the reload snapshot is STALE — let the live events drive. Only
    // reset when the store is genuinely idle (turn over: streaming=false and
    // no active/running phase).
    const storeActive =
      snap.streaming ||
      snap.phase === 'thinking' ||
      snap.phase === 'tool_exec' ||
      snap.phase === 'running' ||
      snap.phase === 'frozen'
    if (!initialProgress || !initialProgress.phase) {
      if (hasVisibleProgress(snap) && !storeActive) store.reset()
      return
    }
    if (initialProgress.phase === 'done') {
      // Turn ended. Clear progress but restore todos from server so they
      // survive session switch (todos persist across turns in the todoManager).
      finalizedRef.current = false
      if (hasVisibleProgress(snap) && !storeActive) store.reset()
      // Unconditionally replace todos when the server explicitly returned an
      // array — INCLUDING an empty one. GetActiveProgress returns
      // `{phase:'done', todos}` after a turn (turn-end cleanupTodos clears the
      // list, so todos: [] means "cleared"). With the old `todos.length > 0`
      // guard, an empty list was treated as "no data → keep existing",
      // resurrecting stale todos on every session switch/refresh — the
      // frontend diverged from the server's authoritative state.
      if (Array.isArray(initialProgress.todos)) {
        // Use setStructuredTools, NOT replace: ProgressStore.replace strips
        // `todos` from its input (todos are managed separately to avoid
        // historyProgressToLive's todos:[] overwriting cached todos).
        // setStructuredTools applies todos via its dedicated todos path
        // (see the phase==='done' contract in progressStore.ts setStructuredTools).
        store.setStructuredTools({ todos: initialProgress.todos as TodoItem[] })
      }
      // Also hydrate goal from the active_progress snapshot.
      if (initialProgress.goal !== undefined) {
        const g = initialProgress.goal as Record<string, unknown> | null
        if (g) {
          store.setStructuredTools({
            goal: {
              objective: typeof g.objective === 'string' ? g.objective : '',
              status: typeof g.status === 'string' ? g.status : 'active',
              summary: typeof g.summary === 'string' ? g.summary : undefined,
            },
          })
        } else {
          store.setStructuredTools({ goal: null })
        }
      }
      return
    }
    // Don't re-hydrate after finalization — the turn is over, and the
    // server's active_progress may be stale (not yet cleaned up). Only
    // hydrate if we haven't started receiving live events for this turn
    // (finalizedRef is false AND store is empty = fresh load/reconnect).
    if (finalizedRef.current) return
    // turnCommittedRef: turn_started committed old turn's live content.
    // reload()'s active_progress may still carry old turn's iterationHistory
    // (server hasn't cleaned up). Block hydration until the new turn's first
    // structured event arrives (which clears turnCommittedRef).
    if (turnCommittedRef.current) return
    // After turn_started set store.lastTurnID, a reload's active_progress may
    // still carry the PREVIOUS turn's data (server hasn't cleaned up yet).
    // Hydrating with it would re-introduce old iterationHistory → cross-turn
    // leak (new turn's iterations append to old). Skip if TurnID mismatches.
    if (store.lastTurnID > 0 && initialProgress.turn_id !== store.lastTurnID) {
      return
    }
    const live = historyProgressToLive(initialProgress)
    // initialProgress comes from the server's authoritative active_progress
    // (fetched via reload). Always replace — the cache-restored snapshot
    // (from the reset effect) may have a higher eventSeq (updated by live SSE
    // events), which would block the server's authoritative data and cause
    // incomplete iteration recovery on session switch.
    //
    // CRITICAL: NEVER overwrite a store that is actively streaming. reload()
    // completes mid-turn (resync_required / replay_gap / seq-gap reload while
    // the agent is still streaming), and the server snapshot can be STALE or
    // LACONIC vs. the live SSE-driven store: (a) from_iteration delta filtering
    // returns only NEW iterations, (b) an iteration-boundary snapshot has its
    // visible fields cleared by historyProgressToLive (content/completedTools
    // dropped to avoid duplication), (c) the server snapshot simply lags the
    // SSE events. Replacing a streaming store with it leaves the store with no
    // visible fields → liveMessage null → the ENTIRE live turn vanishes from
    // the DOM (rowsLen:0 — same bug class as the reset guards above; user
    // report: "回复显示到一半突然消失"). Let SSE events drive; only hydrate a
    // genuinely idle store. Mirrors the storeActive guard used for reset().
    //
    // EXCEPTION: when iterationHistory has an INTERNAL jump (delta lost —
    // unambiguous loss), allow the replace even while streaming: the reload was
    // triggered BY that gap (onIterationGap), and the server snapshot carries
    // the authoritative full iterationHistory — replacing repairs the broken
    // history. Without this exception the gap never healed and onIterationGap
    // re-fired every event → reload loop → "turn 消失维持一个完整的迭代".
    // storeActive guard 只保护 progressStore（避免覆盖正在流式的 live state）。
    // MessageStore 的 live 写入不受此 guard 影响 —— 切换会话时 progressStore
    // 可能有旧数据（storeActive=true），但 MessageStore 是空的（session 切换
    // clear 了），必须写入 hydration 的 live 否则 live 行不渲染（用户报告：
    // 切换会话后不显示"思考中"，刷新后正常）。
    const skipProgressStore = storeActive && !sessionSwitchedRef.current && !store.hasIterationGapNow()
    if (live.phase) {
      if (!skipProgressStore) {
        store.replace(live)
        sessionSwitchedRef.current = false
      }
      // Ensure turnID is tracked for same-turn dedup (MessageList uses
      // liveMessage.turnID to match committed history messages).
      if (live.turnID > 0) {
        store.lastTurnID = live.turnID
      }
      // MessageStore 同步（方案 A）：hydration 的 live（active_progress）必须
      // 写入共享 MessageStore，否则 chat.messages（store.toRows()）不含 live
      // 行 → MessageList 不渲染 assistant（切换会话后 turn 消失，用户报告）。
      // 不受 storeActive guard 影响（MessageStore 独立于 progressStore）。
      // 但必须加 hasLive guard：turn 运行中（MessageStore 已有该 turn 的 live，
      // 由 SSE writeLiveToMessageStore 写入的最新状态）时，reload 的
      // active_progress 快照可能滞后/为空 —— 覆盖会清空进行中 turn 的已完成
      // 迭代（用户报告："迭代到一半 history 突然只剩 live iter，高度变低触发
      // load more"）。只有 MessageStore 无该 turn live（切换会话 / 首屏加载）
      // 时才写入 hydration 快照。ProgressStore 侧已有 storeActive guard 保护，
      // 这里补齐 MessageStore 侧的同等保护。
      if (messageStore && live.turnID > 0 && !messageStore.hasLive(live.turnID)) {
        messageStore.updateLive(live.turnID, {
          eventSeq: typeof live.eventSeq === 'number' ? live.eventSeq : 0,
          phase: live.phase,
          content: live.streamContent || live.content || '',
          reasoningStreamContent: live.reasoningStreamContent || '',
          iterations: live.iterationHistory ?? [],
          activeTools: live.activeTools ?? [],
          completedTools: live.completedTools ?? [],
          streamingTools: live.streamingTools ?? [],
          lastIter: typeof live.lastIter === 'number' ? live.lastIter : 0,
        })
      }
    }
  }, [store, initialProgress, disabled, progressCacheKey, messageStore])

  // V3: historyReady false→true 时补写 gate 期间被丢弃的 live（缓冲回放）。
  // historyReady gate（writeLiveToMessageStore 开头 return）丢弃的是 MessageStore
  // 写入；ProgressStore 一直累积。若 turn 在 fetch 后、ready 前开始且
  // active_progress=null（hydration 无兜底），gate 期间到达的早期迭代是增量
  // delta —— 丢弃后无其他来源可补（onIterationGap 只查内部 gap，不覆盖
  // "从未收到"）。ready 后立即用 ProgressStore 当前快照同步一次 MessageStore
  // （等效 hydration），早期迭代不丢失。仅当 MessageStore 尚无该 turn 的 live
  // 时补写（有 live = 后续 SSE 已接管，快照可能滞后，不能覆盖）。
  useEffect(() => {
    if (!historyReady || !messageStore || disabled) return
    if (store.lastTurnID <= 0) return
    const cur = store.dumpFullState().current
    if (!hasVisibleProgress(cur)) return
    if (messageStore.hasLive(store.lastTurnID)) return
    writeLiveToMessageStore(messageStore, store, { turn_id: store.lastTurnID, seq: cur.eventSeq }, true)
  }, [historyReady, messageStore, disabled, store])

  // Dispose on unmount.
  useEffect(() => {
    return () => {
      store.dispose()
      storeRef.current = null
    }
  }, [store])

  // Subscribe to SSE messages.
  // ws is held in a ref — its onMessage delegates to a stable MultiSSEManager
  // instance, so we don't need ws in the effect deps. Including ws would cause
  // the handler to be unregistered and re-registered on every connection state
  // change (connected/disconnected), creating a window where new SSE connections
  // created by useActiveSSESubscription don't have the handler yet — missing
  // progress_structured events (including TodoWrite updates).
  const wsRef = useRef(ws)
  wsRef.current = ws
  useEffect(() => {
    if (disabled) return
    const offMessage = wsRef.current.onMessage((msg: WSMessage) => {
      // 3-layer chatID filtering.
      if (chatIDRef.current && !matchesChatID(msg, chatIDRef.current, channel)) {
        return
      }
      handleProgressMessage(msg, store, completeRef, compactedRef, resetRef, finalizedRef, finalizedTurnIDRef, phaseDoneRef, injectRef, turnStartedRef, cancelCompleteRef, turnCommittedRef, iterationGapRef, iterationGapFiredRef, messageStore, historyReadyRef.current, chatIDRef.current ?? msg.chat_id ?? '', channel)
    })
    return offMessage
  }, [store, disabled, channel, messageStore])

  // Derive a transient streaming message from the snapshot. Only the snapshot's
  // streamContent/streaming drives this, so it updates at frame rate (not per token).
  const liveMessage = useMemo<ChatMessage | null>(() => {
    const snap = progressSnapshot
    if (!hasVisibleProgress(snap)) return null
    if (snap.phase === 'done') return null
    // 'frozen' phase: turn is over (cancel/commit). Keep the live message
    // visible with its real turnID so buildMessageRows inserts it at the
    // correct position (above the newest user msg if the turn was cancelled).
    // The committed message (from appendAssistant in flushSync) will replace
    // it on the next render — but until then, the user sees the content
    // they were looking at (no disappearing content).
    //
    // SSE reconnect duplicate fix: when restoreActiveProgress repopulates
    // snap.iterationHistory during a reconnect, the frozen liveMessage would
    // duplicate the committed message's iterations. To prevent this,
    // buildMessageRows' turnExists check dedupes by turnID — if the
    // committed message (same turnID) is already in the messages array,
    // the frozen live row is NOT rendered (turnExists=true → insert at old
    // turn position, but the committed message at that position takes
    // precedence in the virtual list by key).
    // turnID: snapshot's authoritative turn, falling back to store.lastTurnID
    // ONLY for the frozen (cancelled) phase — a frozen live row must render
    // inside its own turn (above the next user msg). A STREAMING live with
    // snap.turnID=0 (turn_started lost to SSE coalescing) must NOT fall back:
    // store.lastTurnID is the PREVIOUS turn, and buildMessageRows' same-turn
    // merge would absorb the streaming live into the old committed assistant —
    // the turn "vanishes" mid-stream (user report). turnID=0 sorts the live to
    // the bottom (it IS the newest content).
    const tid = snap.turnID || (snap.phase === 'frozen' ? store.lastTurnID : 0) || 0
    return {
      id: `turn-${tid}-live`,
      role: 'assistant',
      content: snap.streamContent || snap.content || '',
      iterations: snap.iterationHistory,
      timestamp: new Date().toISOString(),
      isPartial: true,
      turnID: tid,
    }
  }, [progressSnapshot, store.lastTurnID])

  return {
    progressSnapshot: progressSnapshot ?? EMPTY_PROGRESS_SNAPSHOT,
    liveMessage,
    isStreaming: hasVisibleProgress(progressSnapshot),
    /** Full internal ProgressStore state (un-throttled current + lastTurnID) —
     *  for the REC developer tool's 100%-frontend-reconstruction state dump.
     *  current.lastIter is the real iteration watermark (snapshot-level field
     *  advanced by structured events); lastTurnID is the only store-level field
     *  not derivable from the snapshot. */
    dumpFullState: () => store.dumpFullState(),
    resetProgress: () => {
      finalizedRef.current = true
      if (finalizedTurnIDRef) finalizedTurnIDRef.current = store.lastTurnID
      phaseDoneRef.current = false
      // NORMAL COMPLETION (text event): the committed message was already
      // added by appendAssistant inside the SAME flushSync — clear the live
      // store so the live row is NOT rendered again (final-iteration
      // duplicate: live + committed both showed the same reply when the
      // committed message's turnID didn't match the live turnID).
      // Cancel does NOT call this — text(cancelled) uses store.freeze() and
      // keeps the frozen live visible (user requirement: already-rendered
      // content never disappears). Cf81be66 made this a no-op to avoid
      // freeze()-induced flicker; that is obsolete since f4c43a45 — the
      // frozen-phase null check in liveMessage was removed, and reset()
      // inside flushSync renders committed + cleared-live atomically.
      // ⚠️ ALWAYS reset here, even for a frozen (cancelled) store: the frozen
      // content is committed BEFORE this callback runs (commitLiveProgressAndReset
      // folds the frozen in-flight iteration into the committed message), so
      // the frozen snapshot is NOT the only copy of the data anymore. Keeping
      // it would leak the previous turn's iterations into the NEXT turn's live
      // (user report: 发新消息后上个 turn 的 agent 迭代在新 user msg 后重复
      // 渲染 —— resetProgress frozen 检查导致 ProgressStore 残留 frozen 状态，
      // turn N+1 的 live 渲染了 turn N 的迭代).
      store.reset()
    },
  }
}

export function hasVisibleProgress(snap: ProgressSnapshot): boolean {
  return Boolean(
    snap.streamContent ||
      snap.content ||
      snap.reasoningStreamContent ||
      snap.activeTools.length ||
      snap.completedTools.length ||
      snap.streamingTools.length ||
      snap.iterationHistory.length ||
      // Iteration-boundary instant: the previous iteration's active/completed
      // tools were JUST cleared (a new iteration started — the clearing event
      // is often a phase:undefined stream delta which carries NO
      // iteration_history), but the new iteration's iterationHistory delta has
      // not arrived yet. Every visible field is momentarily empty → without
      // this guard the live row VANISHES for a frame (user report: "agent
      // turn 消失然后又出现"). Already-rendered content must never disappear:
      // as long as the turn has made progress (lastIter > 0) the live row
      // stays. Turn end (text event) resets the store (lastIter=0), and the
      // pre-iteration "thinking" phase has lastIter=0 — both unaffected.
      snap.lastIter > 0 ||
      snap.lastReasoning ||
      snap.subAgents.length,
  )
}

// dedupToolsByName removes duplicate tools (by name) from an array — used when
// folding the frozen/cancelled iteration's tools from multiple live arrays
// (activeTools ∪ completedTools ∪ streamingTools may overlap).
function dedupToolsByName(tools: WebToolProgress[]): WebToolProgress[] {
  const seen = new Set<string>()
  const out: WebToolProgress[] = []
  for (const t of tools) {
    if (!t || !t.name || seen.has(t.name)) continue
    seen.add(t.name)
    out.push(t)
  }
  return out
}

/**
 * Commit any uncommitted live progress content to the committed message list,
 * then reset the store. Used when a new turn begins but the previous turn's
 * text event was lost (SSE coalescing/disconnect): the live content is the
 * ONLY display of the old turn's reply — wiping it without committing makes
 * the content vanish from the UI in one frame (flicker) AND loses it until a
 * history reload. Commit-then-reset hands the content over atomically: the
 * message stays visible at the same position, just re-parented from the live
 * stream to the committed list. No-op (plain reset) when nothing is visible.
 */
function commitLiveProgressAndReset(
  store: ProgressStore,
  complete: ((finalText: string, iterations: WebIteration[], eventSeq?: number, turnID?: number, insertBeforeLastUser?: boolean) => void) | undefined,
  messageStore?: MessageStore,
): void {
  const snap = store.getSnapshot()
  if (hasVisibleProgress(snap)) {
    const text = snap.streamContent || snap.content || ''
    const liveReasoning = snap.reasoningStreamContent || snap.lastReasoning || ''
    let iters = snap.iterationHistory
    // Include the CURRENT iteration's IN-FLIGHT tools (activeTools only) —
    // but ONLY when there is no iteration history yet: a cancelled turn whose
    // tool was still RUNNING at cancel time lived in activeTools and was
    // visible in the live UI ("user msg1 iter1(cancelled) user msg2" lost
    // iter1 until a reload backfilled it from DB). When iterationHistory is
    // non-empty the finished tools are already recorded there — folding a
    // stale activeTools residue (e.g. a previous turn's tools that PhaseDone
    // did not clear) would leak them into this commit (cross-turn leak).
    // Include the CURRENT iteration's IN-FLIGHT tools (activeTools with
    // status running/generating) — but ONLY when there is no iteration
    // history yet: a cancelled turn whose tool was still RUNNING at cancel
    // time lived in activeTools and was visible in the live UI ("user msg1
    // iter1(cancelled) user msg2" lost iter1 until a reload backfilled it).
    // DONE/COMPLETED tools are NOT folded — they are already recorded in the
    // iteration history / progress_history, and a stale activeTools residue
    // (PhaseDone does not clear it until the text event) would leak the
    // PREVIOUS turn's tools into this commit (cross-turn leak, Bug 2).
    const liveTools: WebToolProgress[] = iters.length === 0
      ? snap.activeTools.filter(
          (t) => t && t.name && (t.status === 'running' || t.status === 'generating'),
        )
      : []
    if (liveTools.length > 0) {
      if (iters.length === 0) {
        iters = [{ iteration: 1, content: '', reasoning: liveReasoning, tools: liveTools, toolCount: liveTools.length }]
      } else {
        const last = iters[iters.length - 1]
        iters = [
          ...iters.slice(0, iters.length - 1),
          { ...last, tools: [...(last.tools ?? []), ...liveTools], toolCount: (last.toolCount ?? 0) + liveTools.length },
        ]
      }
    }
    if (liveReasoning) {
      if (iters.length === 0) {
        iters = [{ iteration: 1, content: '', reasoning: liveReasoning, tools: [], toolCount: 0 }]
      } else if (liveReasoning.length > (iters[iters.length - 1].reasoning || '').length) {
        iters = iters.map((it, i) =>
          i === iters.length - 1 ? { ...it, reasoning: liveReasoning } : it
        )
      }
    }
    if (text || iters.length > 0) {
      let commitText = text
      let commitIters = iters
      // ── FROZEN (cancelled turn) — fold the in-flight iteration (k+1) into a
      // COMPLETE new entry. It is NOT in iterationHistory (it only lives in the
      // live snapshot: content/reasoning + tools — freeze() marks the tools
      // error, so the running/generating filter above never catches them).
      // Without this the committed message drops the latest iteration entirely
      // (user report: cancel 后发新 user msg 最新 iter 瞬间消失).
      if (snap.phase === 'frozen') {
        // ⛔ 编号必须用**规范当前迭代**（snap.lastIter / snap.iteration —— 引擎的
        // 迭代计数器），**绝不 maxIter+1**。
        //
        // 旧实现把当前迭代的流文本（text / liveReasoning）复制到一个自造的
        // 新号上：当前迭代本身已经有条目（iterationHistory 里就有一条，或上面
        // 721-729 已把 liveReasoning 折进末迭代）⇒ 同一个物理迭代被物化成 N 与
        // N+1 两条、reasoning 一字不差渲染两遍（用户 2026-09-17 截图：AskUser
        // 弹窗上下各一个 `Thought 4930 chars`）。
        // 现在：同号合并（工具按 name+label 去重，content/reasoning 仅在空时补），
        // 无该号才补建。
        const maxIter = commitIters.reduce((m, it) => Math.max(m, it.iteration), 0)
        const inFlightTools: WebToolProgress[] = dedupToolsByName([
          ...snap.activeTools,
          ...snap.completedTools,
          ...snap.streamingTools,
        ])
        const target = Math.max(snap.lastIter || 0, snap.iteration || 0) || maxIter
        const idx = commitIters.findIndex((it) => it.iteration === target)
        if (idx >= 0) {
          const existing = commitIters[idx]
          const seen = new Set((existing.tools ?? []).map((t) => `${t.name}\u0000${t.label ?? ''}`))
          const added = inFlightTools.filter((t) => !seen.has(`${t.name}\u0000${t.label ?? ''}`))
          commitIters = commitIters.map((it, i) =>
            i === idx
              ? {
                  ...it,
                  content: it.content || text,
                  reasoning: it.reasoning || liveReasoning,
                  tools: [...(it.tools ?? []), ...added],
                  toolCount: (it.toolCount ?? 0) + added.length,
                }
              : it,
          )
        } else {
          commitIters = [
            ...commitIters,
            {
              iteration: target,
              content: text,
              reasoning: liveReasoning,
              tools: inFlightTools,
              toolCount: inFlightTools.length,
            },
          ]
        }
        commitText = ''
      } else if (text && commitIters.length === 0) {
        // v55 rendering: when a message HAS iterations, the top-level content is
        // NOT rendered — content must live inside an iteration. This is the
        // fallback for turn_started-lost commits AND the AskUser WaitingUser
        // case: there iterationHistory is EMPTY (no next iteration triggered
        // attachIterationDelta, so the completed iteration's delta never reached
        // the frontend) — the iteration's text/reasoning live only in
        // snap.content / snap.reasoning and MUST be folded here or they vanish
        // after the turn commits (user report: "askuser 渲染后迭代的 content 和
        // reasoning 消失").
        commitIters = [{ iteration: 1, content: text, reasoning: liveReasoning, tools: [], toolCount: 0 }]
        commitText = ''
      } else if (text && commitIters.length > 0 && !commitIters[commitIters.length - 1].content) {
        commitIters = commitIters.map((it, i) =>
          i === commitIters.length - 1 ? { ...it, content: text } : it
        )
        commitText = ''
      }
      // 用 MessageStore 中实际 live 的 turnID 对齐 commit 目标 —— ProgressStore
      // lastTurnID 可能过时（turn_started 在 SSE 上丢失时停留在旧值），而
      // MessageStore 的 live（含 frozen cancel live）由事件 turn_id 写入正确
      // slot。若用过时的 lastTurnID commit，被 cancel 的 turn 内容会同时落在
      // 旧 slot（lastTurnID）和 live slot → 重复渲染（用户报告："cancel 一个
      // 消息后发新 user msg，被 cancel 的 turn 的 live progress 在 user msg
      // 后重复渲染"）。liveTurnIDWithContent() 优先返回 frozen live 的 turnID
      // （cancel 内容已渲染的 turn 归属必须与 commit 目标一致）。
      let commitTurnID = store.lastTurnID
      if (messageStore) {
        const liveTurn = messageStore.liveTurnIDWithContent()
        if (liveTurn > 0) commitTurnID = liveTurn
      }
      complete?.(commitText, commitIters, undefined, commitTurnID, true)
    }
  }
  // After committing: reset the iteration state for a NORMAL new turn / session
  // switch — the already-rendered content is now in the committed message
  // (appendAssistant in flushSync; buildMessageRows' hasCommitted skips the
  // live row), so resetting only clears the live iteration counters. This is
  // REQUIRED: without it the previous turn's lastIter (e.g. 48) stays, and the
  // new turn's iteration (e.g. 29) is dropped by setStructuredTools'
  // iteration-regression guard — the new turn's live NEVER updates → the turn
  // vanishes (user report: ITER_ID_INVARIANT_VIOLATION prev:48 next:29
  // phase:'tool_exec' when switching sessions).
  // frozen (cancelled) phase does NOT reset — the already-rendered cancel
  // content stays visible (user requirement; cancel itself goes through
  // store.freeze() in text(cancelled), but a turn_id change on top of a frozen
  // live must preserve it).
  if (snap.phase !== 'frozen') {
    store.reset()
  }
}

/** Dispatch one WSMessage into the progress store. Shared with history hydration. */
/**
 * 把 progressStore 的最新 live 状态镜像到 MessageStore（方案 A Step 3）。
 * MessageStore 的 live 行供渲染（store.toRows() 输出），progressStore 的
 * ProgressSnapshot 供 liveProgress/context bar。两者并行，事件后同步。
 */
function writeLiveToMessageStore(
  ms: MessageStore | undefined,
  store: ProgressStore,
  p: { turn_id?: number; seq?: number },
  historyReady = true,
): void {
  if (!ms) return
  // historyReady gate：history（fetchHistory committed）未 ready 时延迟 live
  // 写入 —— 否则切换会话/首屏加载时 SSE live 事件先于 history 渲染（只有
  // turn-N-live 行，没有完整的 committed 历史，用户报告："很多时候 live
  // progress 先于 history 渲染"，要求必须两个数据都拿到后一起渲染）。
  // ProgressStore 正常更新（gate 只拦 MessageStore 渲染层）；history ready 后
  // 由 hydration（active_progress）+ 后续 SSE 事件恢复 live。
  if (!historyReady) return
  let turnID = typeof p.turn_id === 'number' && p.turn_id > 0 ? p.turn_id : store.lastTurnID
  if (turnID <= 0) {
    // 早期流事件（stream_content 无 turn_id + 无 turn_started）：方案 A 前 live
    // 由 progressStore 派生（无 turn_id 也能渲染）；现在 live 在 MessageStore，
    // 需要归属。归到 turn 1（首个 turn 的流）；后续带 turn_id 的事件（turn_started/
    // progress_structured）会修正 slot 归属。
    turnID = 1
  }
  const cur = store.dumpFullState().current
  // cur is AUTHORITATIVE — ProgressStore.mutate is synchronous, so by the
  // time writeLiveToMessageStore runs, setStructuredTools has already applied
  // its changes (including the iteration-commit clearing of the stream
  // fields). The old `|| prevLive?.content || ''` fallbacks RESURRECTED the
  // previous iteration's stream text into the live area after the store
  // cleared it — the same reasoning/text then rendered BOTH in the committed
  // fold and the live fold until the iteration-advance event arrived (the
  // per-iteration-completion flicker). updateLive's own iterations-union
  // still protects against losing completed iterations.
  ms.updateLive(turnID, {
    eventSeq: cur.eventSeq,
    phase: cur.phase,
    content: cur.streamContent || cur.content || '',
    reasoningStreamContent: cur.reasoningStreamContent || '',
    iterations: cur.iterationHistory,
    activeTools: cur.activeTools,
    completedTools: cur.completedTools,
    streamingTools: cur.streamingTools,
    lastIter: cur.lastIter,
  })
  // cancel（frozen phase）：MessageStore 冻结 live —— 已渲染内容永不消失
  // （toRows 里 assistant + frozen live 合并渲染）
  if (cur.phase === 'frozen') {
    ms.freeze(turnID)
  }
}

function handleProgressMessage(
  msg: WSMessage,
  store: ProgressStore,
  completeRef: React.MutableRefObject<UseProgressStreamOptions['onAssistantComplete']>,
  compactedRef: React.MutableRefObject<UseProgressStreamOptions['onHistoryCompacted']>,
  resetRef: React.MutableRefObject<UseProgressStreamOptions['onSessionReset']>,
  finalizedRef?: React.MutableRefObject<boolean>,
  finalizedTurnIDRef?: React.MutableRefObject<number>,
  phaseDoneRef?: React.MutableRefObject<boolean>,
  injectRef?: React.MutableRefObject<UseProgressStreamOptions['onInjectUserMessage']>,
  turnStartedRef?: React.MutableRefObject<UseProgressStreamOptions['onTurnStarted']>,
  cancelCompleteRef?: React.MutableRefObject<UseProgressStreamOptions['onCancelComplete']>,
  turnCommittedRef?: React.MutableRefObject<boolean>,
  iterationGapRef?: React.MutableRefObject<UseProgressStreamOptions['onIterationGap']>,
  iterationGapFiredRef?: React.MutableRefObject<boolean>,
  messageStore?: MessageStore,
  historyReady = true,
  /** The panel's OWN session identity — every agent-idle dispatch MUST carry it
   * (dispatchAgentIdle enforces non-empty). The old identity-less dispatch hit
   * useSessionStore's "clear the ACTIVE session" fallback and corrupted OTHER
   * sessions' state (cancel A → busy B idled). */
  ownChatID: string = '',
  ownChannel: string = 'web',
): void {
  switch (msg.type) {
    case 'stream_content': {
      // stream_content carries content deltas in progress.stream_content /
      // progress.reasoning_stream_content (channel/web/web.go SendStreamContent).
      // Also carries streaming_tools (generating status, for tool name detection).
      const p = msg.progress
      if (!p) return

      // 旧 turn 的迟到 stream_content（turn_id <= finalizedTurnID）必须丢弃 ——
      // 否则它重新填充 ProgressStore.streamContent 并 writeLiveToMessageStore 写
      // 旧 turn slot，把已完成的 assistant 复活成 live 行（用户报告："发 user2
      // 之后变成 user1 agent1 user2 agent2(processing) agent1"——agent1 在最后
      // 重复渲染）。与 progress_structured 分支的 finalizedTurnID 检查一致。
      const streamTurnID = typeof p.turn_id === 'number' && p.turn_id > 0 ? p.turn_id : 0
      const finalizedTurn = finalizedTurnIDRef?.current ?? 0
      if (finalizedTurn > 0 && streamTurnID > 0 && streamTurnID <= finalizedTurn) {
        return
      }

      // If the turn is already finalized (cancel ack or text event arrived),
      // discard late stream_content — it reopens the store and re-displays
      // generating tools / streaming text that the user already saw cancelled.
      // MUST be AFTER the turn_id check: cancel ack 设置 finalizedRef=true 后，
      // 若 turn_started 丢失（SSE gap），新 turn（turn_id > finalizedTurn）的
      // stream_content 必须放行 —— 否则前端进度卡死（用户报告："sse在dev tool里
      // 显示一直更新，但是web前端进度卡死"）。只有 turn_id=0（无归属）或旧 turn
      // （已被上面 turn_id 检查拦截）才受 finalized/phaseDone 限制。
      if (finalizedRef?.current && streamTurnID === 0) return
      // If PhaseDone already fired, the turn is ending — the text event or
      // cancel ack will arrive next with the final content. Late stream_content
      // is stale and would re-set streamingTools, causing iteration duplication
      // (the generating tool renders alongside the same iteration's "done" entry
      // in iterationHistory). 同样只在 turn_id=0 时生效（新 turn 放行）。
      if (phaseDoneRef?.current && streamTurnID === 0) return

      // New turn's first stream event — clear turnCommittedRef (set by
      // turn_started when it committed old turn's live content). This
      // unblocks initialProgress hydration for future reloads.
      if (turnCommittedRef) turnCommittedRef.current = false

      // Set cumulative text (stream-only, does not replace the snapshot).
      // Delta pushes (bandwidth optimization: O(n) total per iteration)
      // APPEND to the accumulated text; checkpoint pushes (iteration-end
      // realignment / legacy full-push) REPLACE via setStreamContent.
      if (p.stream_delta) {
        store.appendStreamContent(String(p.stream_delta))
      } else if (p.stream_content) {
        store.setStreamContent(String(p.stream_content))
      }
      if (p.reasoning_stream_delta) {
        store.appendReasoningContent(String(p.reasoning_stream_delta))
      } else if (p.reasoning_stream_content) {
        store.setReasoningContent(String(p.reasoning_stream_content))
      }
      // GenUI streaming HTML (from display_html tool arguments)
      if (p.genui_content) store.setGenUIContent(p.genui_content)
      // Live stream timing (TTFT / tokens_per_sec) carried on stateless stream_content frames
      let streamStatsPatch: StreamStatsInfo | undefined
      const rawStreamSS = p.stream_stats as Record<string, unknown> | undefined
      if (rawStreamSS && typeof rawStreamSS === 'object') {
        const ttftMs = typeof rawStreamSS.ttft_ms === 'number' ? rawStreamSS.ttft_ms : 0
        const tokensPerSec = typeof rawStreamSS.tokens_per_sec === 'number' ? rawStreamSS.tokens_per_sec : 0
        if (ttftMs > 0 || tokensPerSec > 0) {
          streamStatsPatch = {
            ttftMs,
            tpotMs: typeof rawStreamSS.tpot_ms === 'number' ? rawStreamSS.tpot_ms : 0,
            tokensPerSec,
            totalMs: typeof rawStreamSS.total_ms === 'number' ? rawStreamSS.total_ms : 0,
            chunks: typeof rawStreamSS.chunks === 'number' ? rawStreamSS.chunks : 0,
          }
        }
      }
      // Streaming tools (generating status) — patch only, no snapshot replace
      let streamingToolsPatch: WebToolProgress[] | undefined
      if (p.streaming_tools) {
        // Iteration regression guard (mirrors setStructuredTools): the backend
        // stamps the event's CURRENT iteration (getActiveIteration). A stale
        // event from a completed iteration (SSE catchup gap replay / reorder)
        // carries iteration < store.lastIter and must NOT overwrite the current
        // iteration's streamingTools — otherwise the old generating tool renders
        // on the newest iteration until the real tool appears (user report:
        // "过去的 generating 状态错误的在最新迭代上渲染").
        const streamIter = typeof p.iteration === 'number' ? p.iteration : 0
        const staleIteration = streamIter > 0 && store.lastIter > 0 && streamIter < store.lastIter
        if (!staleIteration) {
          streamingToolsPatch = normalizeWebTools(p.streaming_tools as unknown[])
        }
      }
      if (streamingToolsPatch || streamStatsPatch) {
        store.setStreamOnlyFields({
          ...(streamingToolsPatch ? { streamingTools: streamingToolsPatch } : {}),
          ...(streamStatsPatch ? { streamStats: streamStatsPatch } : {}),
        })
      }
      // MessageStore live 同步（方案 A Step 3）
      writeLiveToMessageStore(messageStore, store, p, historyReady)
      return
    }

    case 'progress_structured':
    case 'sync_progress': {
      const p = msg.progress
      if (!p) return
      // turn_started: a new agent turn is beginning. This replaces the old
      // inject_user side-channel — the notification user message is delivered
      // atomically with the TurnID through the progress stream.
      if (p.phase === 'turn_started') {
        // ── Stale turn_started guard ──
        // SSE replay can deliver a stale turn_started (turnID=9) after the
        // store has already advanced to turnID=10. Without this guard, the
        // stale event resets finalizedRef=false, phaseDoneRef=false, and
        // store.lastTurnID=9 — corrupting the current turn's state and
        // potentially causing duplicate onAssistantComplete calls.
        if (p.turn_id && p.turn_id > 0 && store.lastTurnID > 0 && p.turn_id < store.lastTurnID) {
          console.error('[TURN_ID_INVARIANT_VIOLATION] Stale turn_started dropped', {
            prev: store.lastTurnID,
            stale: p.turn_id,
            chatID: p.chat_id,
          })
          return
        }
        // ── Duplicate turn_started for the CURRENT turn guard ──
        // A turn_started with turn_id === store.lastTurnID (and NOT a resume)
        // is a duplicate/spurious re-emission (SSE reconnect replay of the same
        // turn, a notification turn_started arriving twice, or the backend
        // re-sending it). The turn is ALREADY active — running the commit path
        // again clears the live row (lastIter=0) AND sets finalizedRef=true,
        // which then DROPS every subsequent iteration (the live turn vanishes
        // permanently — user report: "最新 turn 不断消失又出现"). Ignore it.
        // AskUser resume (trigger='resume') legitimately reuses the same TurnID
        // (continuation of the same turn) and must NOT be ignored.
        if (p.turn_id && p.turn_id > 0 && p.turn_id === store.lastTurnID && p.turn_start?.trigger !== 'resume') {
          console.warn('[TURN_STARTED_DUP] Duplicate turn_started for active turn ignored', {
            turnID: p.turn_id,
            chatID: p.chat_id,
            trigger: p.turn_start?.trigger,
          })
          return
        }
        // ── Consistency check: TurnID must be strictly monotonic ──
        // AskUser answer (trigger=resume) reuses the same TurnID as the original
        // turn — turnID == lastTurnID is expected and NOT a violation.
        if (store.lastTurnID > 0 && p.turn_id && p.turn_id > 0 && p.turn_id !== store.lastTurnID) {
          if (p.turn_id <= store.lastTurnID) {
            console.error('[TURN_ID_INVARIANT_VIOLATION] TurnID must be strictly increasing', {
              prev: store.lastTurnID,
              next: p.turn_id,
              delta: p.turn_id - store.lastTurnID,
              chatID: p.chat_id,
              trigger: p.turn_start?.trigger,
            })
          } else if (p.turn_id !== store.lastTurnID + 1) {
            console.warn('[TURN_ID_GAP] TurnID jumped — intermediate turn(s) may have been lost', {
              prev: store.lastTurnID,
              next: p.turn_id,
              gap: p.turn_id - store.lastTurnID - 1,
              chatID: p.chat_id,
            })
          }
        }
        // NOTE: store.lastTurnID is NOT updated here — it must remain the OLD
        // value (previous turn's ID) so that commitLiveProgressAndReset commits
        // the old turn's live content to the CORRECT slot (store.lastTurnID).
        // Updating it before the commit would hand the committed assistant the
        // NEW turn's ID, re-rendering the old turn below the new user msg.
        // store.lastTurnID is updated AFTER the commit, below.
        const ts = p.turn_start
        // For "resume" trigger (InjectInboundResume — NOT AskUser answer),
        // preserve iterationHistory — the answer is a CONTINUATION of the
        // same turn, not a new turn. Only clear streaming state so the new
        // iteration starts clean, but previous iterations survive.
        // AskUser answer now uses trigger="user" (new turn, new turnID) —
        // it goes through the else branch (commitLiveProgressAndReset).
        if (ts?.trigger === 'resume') {
          store.resetStreamingState()
          if (finalizedRef) finalizedRef.current = false
          // AskUser 续跑（同 turnID）：旧 finalized 状态作废 —— 重置
          // finalizedTurnID，放行同 turn 的后续 text（否则 1 <= 1 被误杀）。
          if (finalizedTurnIDRef) finalizedTurnIDRef.current = 0
        } else {
          // Capture whether the store has visible progress BEFORE the commit.
          // If it does, commitLiveProgressAndReset will call onAssistantComplete
          // → resetProgress → finalizedRef = true.
          const hadVisibleProgress = hasVisibleProgress(store.getSnapshot())
          // Capture whether the store's live has SUBSTANTIVE content (text /
          // streamContent / content) BEFORE the commit. This distinguishes
          // two cases:
          //   1. store has content (streaming reply arrived) → commit is
          //      COMPLETE → finalizedTurnIDRef can be set → a late text for
          //      this turn is a DUPLICATE and is dropped.
          //   2. store has iterations/tools but NO content (v55: the final
          //      reply lives ONLY in the text event's content/progress_history,
          //      and that text is LATE — SSE lag/coalescing) → commit is
          //      INCOMPLETE → finalizedTurnIDRef must NOT be set → the late
          //      text is the AUTHORITATIVE finalizer and must be allowed to
          //      commit (MessageStore.commitAssistant idempotently overwrites
          //      the slot by turnID — no duplicate row).
          // Without case 2, sending a new user msg after a turn whose text
          // arrived late permanently loses the last iteration's content
          // (user report: "发送 user msg 之后，上一个 agent turn 最后一个迭代
          // 的 content 消失，刷新后正常" — refresh recovers from DB).
          const snapBefore = store.getSnapshot()
          const hadSubstantiveContent = !!snapBefore.streamContent || !!snapBefore.content
          commitLiveProgressAndReset(store, completeRef?.current, messageStore)
          store.lastIter = 0
          // 旧 turn（lastTurnID，turn_started 尚未更新）的 live 已 commit（finalize）。
          // 记录 finalizedTurnID：旧 turn 的迟到 text/progress_structured 据此丢弃
          // （防重复），新 turn（turn_id 更大）放行。
          // ⚠️ 只在 commit 内容【完整】（store 有实质 content）时设置 —— 否则
          // 迟到 text（权威 finalizer）会被拦截，最后迭代 content 永久丢失。
          if (finalizedTurnIDRef && store.lastTurnID > 0 && hadSubstantiveContent) {
            finalizedTurnIDRef.current = store.lastTurnID
          }
          // turn_started 是权威的新 turn 边界：无条件重置 finalizedRef=false，
          // 允许新 turn 的所有事件（progress_structured/stream_content）正常处理。
          // 旧 turn 的迟到 text 由 MessageStore 的 slot 唯一性保证幂等覆盖
          // （同 turnID 覆盖，不产生第二行），不需要 finalizedRef 防重复。
          // ⚠️ 不能在这里设 finalizedRef=true：cancel 后 store 有 frozen live
          // （hadVisibleProgress=true），旧逻辑设 true 会让新 turn 的所有
          // progress_structured 被 finalized guard 丢弃 → live 永不渲染 →
          // 前端卡"思考中"（用户报告：cancel 后发新消息，SSE 已出现但不渲染）。
          if (finalizedRef) finalizedRef.current = false
          // Block initialProgress hydration from re-introducing old turn's
          // iterationHistory. reload()'s active_progress may still carry
          // the old turn's data (server hasn't cleaned up yet). Without
          // this flag, session(busy) resets finalizedRef=false, then
          // initialProgress hydration calls store.replace() with old
          // iterationHistory → cross-turn iteration leak.
          if (hadVisibleProgress) {
            if (turnCommittedRef) turnCommittedRef.current = true
          }
        }
        if (ts && (ts.trigger === 'notification' || ts.trigger === 'resume') && ts.content && p.turn_id) {
          injectRef?.current?.(ts.content, p.turn_id, ts.trigger === 'notification')
        }
        // Signal the frontend to enter busy mode. This is critical for
        // notification/resume turns where session(busy) may be lost or delayed
        // (SSE coalescing) — without this, the input box stays in send mode.
        if (p.turn_id) {
          turnStartedRef?.current?.(p.turn_id, ts?.trigger ?? 'user')
          store.lastTurnID = p.turn_id
          // MessageStore：新 turn 开始（AskUser resume 保留 iterations）。
          // V2：传 TurnStartInfo.RequestID（JSON tag `request_id`，protocol/
          // events.go:155）—— beginTurn 的 bindUser 按 requestID 精确绑定乐观
          // user（快速连发 + REST 慢不绑错）。
          messageStore?.beginTurn(p.turn_id, {
            resume: ts?.trigger === 'resume',
            requestID: ts?.request_id,
          })
        }
        // Reset phaseDone guard for the new turn. finalizedRef was already
        // handled above (kept true if commit happened, reset to false otherwise).
        // For the resume case, finalizedRef is reset to false (the AskUser
        // answer is a continuation — text event is expected).
        if (phaseDoneRef) phaseDoneRef.current = false
        return
      }
      if (p.phase === 'done') {
        // PhaseDone: the turn is over. Mark it so session(idle) doesn't
        // defensively finalize — the text event (normal or cancel ack) is
        // the authoritative finalizer.
        //
        // Stale PhaseDone guard: when switching to a busy session, the store
        // is hydrated from initialProgress (e.g. seq=8 with activeTools).
        // SSE replay may then deliver a stale PhaseDone (seq=5) from the
        // PREVIOUS turn. Without this guard, phaseDoneRef is set to true and
        // agent-idle is dispatched — clearing the busy state and making the
        // running tool disappear. Skip stale PhaseDone entirely (only
        // preserve todos if present).
        const seq = typeof p.seq === 'number' ? p.seq : undefined
        if (seq !== undefined && seq > 0 && seq <= store.getSnapshot().eventSeq) {
          // Stale PhaseDone — preserve todos only, skip everything else.
          if (Array.isArray(p.todos) && p.todos.length > 0) {
            store.setStructuredTools({ eventSeq: seq, todos: p.todos.map((t) => ({
              text: typeof t.text === 'string' ? t.text : '',
              status: todoStatusOf(t),
            })) })
          }
          return
        }
        if (phaseDoneRef) phaseDoneRef.current = true
        // PhaseDone 是 turn 结束的权威信号：记录当前 turn 为 finalized，让同 turn
        // 的迟到 progress_structured（turn_id <= finalizedTurnID）被上面 guard 的
        // turn_id 检查拦截（防 busy ghost），同时新 turn（turn_id 更大）放行。
        // 若只设 phaseDoneRef 不设 finalizedTurnIDRef，同 turn 迟到事件（turn_id
        // > 0）会绕过 turn_id 检查、被 phaseDoneRef guard 无条件拦截（旧行为）
        // —— 但 cancel 场景下 phaseDoneRef 可能由 cancel ack 设置而 turn 未真正
        // done，导致新 turn 事件也被拦（SSE 卡死）。设置 finalizedTurnIDRef 让
        // turn_id 检查成为第一道闸（精确区分新旧 turn），phaseDoneRef 只兜底
        // turn_id=0 的事件。
        if (finalizedTurnIDRef && (p.turn_id ?? store.lastTurnID) > 0) {
          finalizedTurnIDRef.current = p.turn_id ?? store.lastTurnID
        }
        // Dispatch agent-idle so the sidebar clears the busy indicator.
        // chatID is the panel's OWN session (this hook only processes its own
        // connection's events) — NEVER identity-less: an agent-idle without
        // chatID used to hit useSessionStore's "clear the ACTIVE session"
        // fallback, so a BACKGROUND session's PhaseDone (inner payload carries
        // no chat_id) idled whatever the user was viewing — cancelling session
        // A broke every busy session's state ("cancel 一个 session 导致所有
        // busy 的 session 状态异常"). dispatchAgentIdle enforces the identity.
        dispatchAgentIdle(ownChatID, ownChannel)
        // PhaseDone: the turn is over. Stop streaming animations AND clear the
        // busy fallback signal (progressSnapshot.streaming) — without this, the
        // AgentPanel busy fallback (streaming && phase !== 'done') keeps showing
        // "思考中…" until the text event arrives. DO NOT reset the store: tools
        // and iterations stay visible until the text event commits atomically.
        store.stopStreaming()
        // ── Final-reply loss guard (root cause of "某个迭代结束 agent turn 消失了") ──
        // The complete reply travels ONLY in the text event (authoritative
        // finalizer). On a stateless SSE stream that event can be dropped
        // (sendCh coalescing / reconnect gap). When it is lost, the store keeps
        // only the iteration records — streamContent was cleared at the last
        // iteration boundary and no new text arrived — so liveMessage stays
        // non-null (RENDER_LOSS_ROWS stays silent!) but renders EMPTY: the
        // user sees the turn's reply "vanish". Detect it here: visible progress
        // with NO accumulated reply text → the text event was likely lost →
        // reload from DB (authoritative complete reply). The committed reply
        // then merges with the live row via buildMessageRows' same-turn merge.
        const doneSnap = store.getSnapshot()
        if (hasVisibleProgress(doneSnap) && !doneSnap.streamContent && !doneSnap.content) {
          iterationGapRef?.current?.()
        }
        // Update todos if the PhaseDone event carries them. Do NOT clear
        // tools here — clearing causes a 4-5s gap where tools disappear
        // between PhaseDone and the text event. The text event (or cancel
        // ack) calls store.reset() which clears everything atomically.
        let doneTodos: TodoItem[] | undefined
        if (Array.isArray(p.todos)) {
          // Unconditionally apply todos, INCLUDING an empty array. The server
          // sends todos: [] when the list was cleared (todo_write([]) or
          // turn-end cleanupTodos) — the frontend must learn the list is now
          // empty, otherwise stale items survive until the next event/refresh.
          doneTodos = p.todos.map((t) => ({
            text: typeof t.text === 'string' ? t.text : '',
            status: todoStatusOf(t),
          }))
        }
        if (doneTodos !== undefined) {
          store.setStructuredTools({ eventSeq: typeof p.seq === 'number' ? p.seq : undefined, todos: doneTodos })
        }
        // ⚠️ PhaseDone 必须把后端附带的 iteration_history（最后一个迭代快照）
        // 写入 store —— 否则最后 iter 消失再出现（闪烁）：
        //   · attachIterationDelta 只在【推进到下一迭代】时记录前一个迭代；
        //     最后一个迭代没有"下一迭代"，从不通过普通事件进入 history。
        //   · 后端在 PhaseDone 时 recordFinalIteration 补记并 attach 到
        //     p.iteration_history（engine_wire.go:1908-1918）。
        //   · 若不传入，最后迭代从未进入 store.iterationHistory → live 消失；
        //     text 事件才从 progress_history 重建 → 闪烁（用户报告："最后一个
        //     iter 结束之后消失再出现造成闪烁，iter 产生了就不要消失"）。
        // ⚠️⚠️ 必须走 normalizeWebIteration（与普通结构化事件 line 1271 一致）：
        //   后端 Go nil slice 序列化为 JSON null（tools/todos 可能为 null）。
        //   raw 直塞 store（`as WebIteration[]` 类型断言骗过 tsc）会让渲染层
        //   `.tools.map()` 抛 TypeError → React 整树卸载 → 整个页面 DOM 消失
        //   （用户报告："cancel 或 turn 结束，整个 web 页面所有 dom 消失"）。
        if (Array.isArray(p.iteration_history) && p.iteration_history.length > 0) {
          const doneIterHistory = p.iteration_history
            .map(normalizeWebIteration)
            .filter(Boolean) as WebIteration[]
          if (doneIterHistory.length > 0) {
            store.setStructuredTools({
              eventSeq: typeof p.seq === 'number' ? p.seq : undefined,
              iterationHistory: doneIterHistory,
            })
            // 同步 MessageStore live（方案 A Step 3）—— 普通结构化事件在事件末尾
            // 调 writeLiveToMessageStore，PhaseDone 分支若不同步，最后迭代只存在于
            // ProgressStore，MessageStore 的 live 行缺它 → 渲染消失 → 闪烁。
            writeLiveToMessageStore(messageStore, store, p, historyReady)
          }
        }
        return
      }
      // Do NOT reset finalizedRef here. A non-done structured event may be a
      // stale replay from a cancelled/ended turn (SSE reconnect recovery). 
      // Resetting would allow a subsequent session(idle) to re-finalize and
      // append stale content as a duplicate message. finalizedRef is reset
      // only on stream_content (genuine new LLM output) or session(busy) on a
      // clean store (genuine new turn).
      
      // Guard: if the turn is already finalized (text event or cancel ack
      // arrived), discard late progress_structured events. They would write
      // new state into the already-reset store, making liveMessage reappear
      // ("思考中…" spinner below the committed reply). This mirrors master's
      // turnDoneRef guard.
      // 只丢弃旧 turn（turn_id <= finalizedTurnID）的迟到事件；新 turn（turn_id
      // 更大）放行 —— 否则 cancel 后新 turn 的 progress_structured 被 finalized
      // 状态阻塞，live 永不渲染（用户报告：cancel 后发新消息卡"思考中"）。
      if (!p.history_compacted && p.phase !== 'done') {
        const evTurnID = typeof p.turn_id === 'number' && p.turn_id > 0 ? p.turn_id : 0
        const finalizedTurn = finalizedTurnIDRef?.current ?? 0
        if (finalizedTurn > 0 && evTurnID > 0 && evTurnID <= finalizedTurn) {
          return // 旧 turn 的迟到 progress_structured —— 丢弃
        }
        if (finalizedRef?.current && evTurnID === 0) {
          return // turn_id 缺失 + finalized（兼容旧逻辑：无 turn_id 事件）
        }
        // PhaseDone 已到（turn 结束，等 text/cancel ack）：同 turn 的非 done
        // progress_structured 是迟到事件，只保留 todos（monotonic），不覆盖
        // phase/streaming/content/tools —— 否则 setStructuredTools 的
        // `streaming = phase !== 'done'` 会把 streaming 设回 true，覆盖 PhaseDone
        // 的 stopStreaming，导致 busy 残留（输入框 idle 但"思考中…"还在）。
        // 与 stream_content 分支的 `if (phaseDoneRef?.current) return` 保持一致：
        // PhaseDone 之后的合法事件只有 text（final reply）/ cancel ack /
        // session(idle)，任何 progress_structured 都是迟到重放。
        // ⚠️ 必须带 evTurnID===0 条件：cancel ack 设置 phaseDoneRef=true 后，
        // 若 turn_started 丢失（SSE gap），新 turn（evTurnID > finalizedTurn，
        // 已在上面通过 finalizedTurnID 检查）的 progress_structured 必须放行
        // —— 否则新 turn 的迭代/工具永不渲染（用户报告："sse在dev tool里显示
        // 一直更新，但是web前端进度卡死"）。只有 turn_id=0（无归属）的迟到
        // 事件才受 phaseDoneRef 限制。
        if (phaseDoneRef?.current && evTurnID === 0) {
          if (Array.isArray(p.todos)) {
            store.setStructuredTools({
              eventSeq: typeof p.seq === 'number' ? p.seq : undefined,
              todos: p.todos.map((t) => ({
                text: typeof t.text === 'string' ? t.text : '',
                status: todoStatusOf(t),
              })),
            })
          }
          return
        }
      }

      // New turn's first structured event — clear turnCommittedRef.
      if (turnCommittedRef) turnCommittedRef.current = false

      if (p.history_compacted) {
        store.reset()
        compactedRef.current?.()
        return
      }

      // Normalize tools from the structured event
      const active = normalizeWebTools(p.active_tools)
      const completed = normalizeWebTools(p.completed_tools)
      const iteration = typeof p.iteration === 'number' ? p.iteration : undefined
      const phase = typeof p.phase === 'string' ? p.phase : undefined
      const reasoning = typeof p.reasoning === 'string' ? p.reasoning : undefined
      const content = typeof p.content === 'string' ? p.content : undefined

      // Iteration history (live, from the structured event)
      let iterHistory: WebIteration[] | undefined
      if (Array.isArray(p.iteration_history)) {
        iterHistory = p.iteration_history
          .map(normalizeWebIteration)
          .filter(Boolean) as WebIteration[]
      }

      // TODO list (from TodoWrite tool)
      // p.todos is the raw array from the server. We must distinguish:
      //  - Array with items → map to TodoItem[]
      //  - Empty array [] → explicitly cleared by todo_write([]) → pass []
      //    so setStructuredTools updates draft.todos = []
      //  - undefined/null → not present in event → carry-forward (undefined)
      let todos: TodoItem[] | undefined
      if (Array.isArray(p.todos)) {
        todos = p.todos.map((t) => ({
          text: typeof t.text === 'string' ? t.text : '',
          status: todoStatusOf(t),
        }))
      }
      // Goal (from /goal command, injected into progress events by the backend)
      let goal: GoalInfo | null | undefined
      if (p.goal !== undefined && p.goal !== null) {
        const g = p.goal as unknown as Record<string, unknown>
        goal = {
          objective: typeof g.objective === 'string' ? g.objective : '',
          status: typeof g.status === 'string' ? g.status : 'active',
          summary: typeof g.summary === 'string' ? g.summary : undefined,
        }
      } else if (p.goal === null) {
        goal = null
      }
      const subAgents = Array.isArray(p.sub_agents)
        ? normalizeWebSubAgents(p.sub_agents as unknown[])
        : undefined

      // Token usage (from protocol.TokenUsage, carried forward when absent)
      let tokenUsage: TokenUsageInfo | undefined
      const rawTU = p.token_usage as Record<string, unknown> | undefined
      if (rawTU && typeof rawTU === 'object') {
        tokenUsage = {
          promptTokens: typeof rawTU.prompt_tokens === 'number' ? rawTU.prompt_tokens : 0,
          completionTokens: typeof rawTU.completion_tokens === 'number' ? rawTU.completion_tokens : 0,
          totalTokens: typeof rawTU.total_tokens === 'number' ? rawTU.total_tokens : 0,
        }
      }

      // Stream timing (protocol.StreamStats): TTFT / TPOT / tokens-per-sec.
      // The backend emits this per LLM call — it is the source of the live
      // "current tokens/sec" indicator and the per-iteration TTFT.
      let streamStats: StreamStatsInfo | undefined
      const rawSS = p.stream_stats as Record<string, unknown> | undefined
      if (rawSS && typeof rawSS === 'object') {
        streamStats = {
          ttftMs: typeof rawSS.ttft_ms === 'number' ? rawSS.ttft_ms : 0,
          tpotMs: typeof rawSS.tpot_ms === 'number' ? rawSS.tpot_ms : 0,
          tokensPerSec: typeof rawSS.tokens_per_sec === 'number' ? rawSS.tokens_per_sec : 0,
          totalMs: typeof rawSS.total_ms === 'number' ? rawSS.total_ms : 0,
          chunks: typeof rawSS.chunks === 'number' ? rawSS.chunks : 0,
        }
      }

      // Stream fields may also arrive inside structured events (the Web
      // channel forwards all ProgressEvents as type=progress_structured,
      // including stream callbacks' reasoning_stream_content / stream_content).
      // Handle them here so reasoning/content stay live — and BEFORE the seq
      // check (stream deltas are cumulative, not ordered by seq).
      //
      // DUPLICATE PREVENTION: when a structured event ALSO carries `content`
      // (structured snapshot) the same text would end up in BOTH
      // `content` (via setStructuredTools) AND `streamContent` (via
      // appendStreamContent) → TurnBody renders iterations.content + LiveIteration
      // renders streamContent → same text twice. When `content` is present,
      // RESET streamContent to it (replace, not append) so there's a single
      // source of truth. Same for reasoning.
      if (p.reasoning_stream_content) {
        if (p.reasoning !== undefined) {
          store.setReasoningContent(p.reasoning_stream_content)
        } else {
          store.appendReasoningContent(p.reasoning_stream_content)
        }
      }
      if (p.stream_content) {
        if (p.content !== undefined) {
          store.setStreamContent(String(p.stream_content))
        } else {
          store.appendStreamContent(String(p.stream_content))
        }
      }
      if (p.genui_content) store.setGenUIContent(p.genui_content)
      if (p.streaming_tools) {
        store.setStreamOnlyFields({
          streamingTools: normalizeWebTools(p.streaming_tools as unknown[]),
        })
      }

      // ── Consistency check: iteration must advance by exactly 1 within a turn ──
      // Iterations are 1-based: 0 = uninitialized, 1 = first iteration.
      // STRUCTURED events only (phase set). phase:undefined events are stream
      // deltas (stream_content/reasoning forwarded by the Web channel) carrying
      // the backend's CURRENT iteration — legitimately 1 while reasoning
      // streams before the loop starts, or LAGGING a prior iteration's deltas
      // (iter 2 stream text arriving after the snapshot advanced to 4).
      // Comparing them against lastIter false-alarms ITER_ID_INVARIANT_VIOLATION
      // (prev=4 next=2) on every such event and carries no iteration-order
      // semantics — skip the check entirely.
      if (phase !== undefined && iteration !== undefined && iteration >= 1) {
        if (store.lastIter >= 1 && iteration < store.lastIter) {
          console.error('[ITER_ID_INVARIANT_VIOLATION] iteration went backwards', {
            prev: store.lastIter,
            next: iteration,
            turnID: store.lastTurnID,
            chatID: p.chat_id,
            phase,
          })
        } else if (store.lastIter >= 1 && iteration !== store.lastIter + 1 && iteration > store.lastIter) {
          console.warn('[ITER_ID_GAP] iteration jumped — intermediate iteration(s) may have been lost', {
            prev: store.lastIter,
            next: iteration,
            gap: iteration - store.lastIter - 1,
            turnID: store.lastTurnID,
            chatID: p.chat_id,
          })
        }
        if (iteration > store.lastIter) {
          store.lastIter = iteration
        }
      }
      // Track TurnID from structured events (covers SSE reconnect recovery via
      // restoreActiveProgress, which dispatches a snapshot with TurnID but not
      // turn_started phase). Without this, lastTurnID stays stale after reconnect.
      if (p.turn_id && p.turn_id > 0 && p.turn_id !== store.lastTurnID) {
        // Fallback: turn_started was lost (SSE drop). Clear stale data so the
        // new turn's iterations don't append to the old turn's iterationHistory.
        // (turn_started normally handles this, but SSE can coalesce/drop it.)
        // Commit-then-reset: the old turn's text event may ALSO have been lost,
        // so the live content is the only display of the old reply — wiping it
        // directly makes it vanish in one frame (flicker). Hand it to the
        // committed message list first, then reset cleanly.
        if (store.lastTurnID > 0 && hasVisibleProgress(store.getSnapshot())) {
          commitLiveProgressAndReset(store, completeRef?.current, messageStore)
        }
        store.lastTurnID = p.turn_id
        // V4: turn_started 丢失时必须补 messageStore.beginTurn —— 否则乐观 user
        // 永不绑定（保持 turnID=0 → sortKey 归 MAX_SAFE_INTEGER 渲染到底部，而
        // 该 turn 的 assistant 行按真实 turnID 排中间 → user 出现在 assistant
        // 之后，违反 R2）。beginTurn 内部 commitStaleLives 已跳过已被 commit 的
        // 旧 turn（commitLiveProgressAndReset 清掉了非 frozen live），安全幂等。
        // 无 ts（turn_started 丢失）→ 无法取 requestID → beginTurn 走 last-pending
        // fallback（与 turn_started 分支语义一致，绑定触发本 turn 的乐观 user）。
        messageStore?.beginTurn(p.turn_id)
        if (turnStartedRef?.current) {
          turnStartedRef.current(p.turn_id, 'user')
        }
      }

      // Web channel forwards stream_content events as progress_structured
      // (type is normalized to progress_structured on the wire) — handle the
      // delta/checkpoint stream fields here too, mirroring the stream_content
      // branch. Without this, Web clients NEVER render streaming content
      // (only tool events; content/reasoning appear only as structured
      // snapshots after the tool completes — user report: "前端不再渲染
      // reason 和 content 的 stream 事件").
      if (p.stream_delta) {
        store.appendStreamContent(String(p.stream_delta))
      } else if (p.stream_content) {
        store.setStreamContent(String(p.stream_content))
      }
      if (p.reasoning_stream_delta) {
        store.appendReasoningContent(String(p.reasoning_stream_delta))
      } else if (p.reasoning_stream_content) {
        store.setReasoningContent(String(p.reasoning_stream_content))
      }

      // Apply structured event with carry-forward (stream-only fields preserved)
      store.setStructuredTools({
        eventSeq: typeof p.seq === 'number' ? p.seq : undefined,
        phase,
        iteration,
        content,
        activeTools: active.length ? active : undefined,
        completedTools: completed.length ? completed : undefined,
        reasoning,
        iterationHistory: iterHistory,
        todos,
        goal,
        subAgents,
        tokenUsage,
        streamStats,
        turnID: typeof p.turn_id === 'number' && p.turn_id > 0 ? p.turn_id : undefined,
      })
      // MessageStore live 同步（方案 A Step 3）
      writeLiveToMessageStore(messageStore, store, p, historyReady)
      // ── Iteration-id gap → REAL incremental data loss → reload ──
      // iterationHistory is an incremental delta feed (0-1 entries per push):
      // an internal id jump (1→3 missing 2) means an iteration's delta was
      // dropped on the wire and NO later SSE snapshot can backfill it —
      // snapshots carry only NEW iterations. continuousIterations hides the
      // broken tail at RENDER time only; the DB is authoritative. One-shot:
      // fire reload once per broken history, re-arm when the history becomes
      // contiguous again (the reload's active_progress backfill repairs it).
      // hasIterationGapNow() reads the SYNCHRONOUS current (getSnapshot is
      // RAF-throttled and would lag one event).
      if (store.hasIterationGapNow()) {
        if (iterationGapFiredRef && !iterationGapFiredRef.current) {
          iterationGapFiredRef.current = true
          iterationGapRef?.current?.()
        }
      } else if (iterationGapFiredRef) {
        iterationGapFiredRef.current = false
      }
      return
    }

    case 'text': {
      if (msg.session_reset || msg.metadata?.session_reset === 'true') {
        if (finalizedRef) finalizedRef.current = true
        if (finalizedTurnIDRef) finalizedTurnIDRef.current = store.lastTurnID
        store.reset()
        resetRef.current?.()
        return
      }
      // Cancel ack: the turn was cancelled. Keep the live progress as-is —
      // whatever the user sees at cancel time stays. Do NOT reset the store
      // or commit a new message. The live message (with active tools, stream
      // content) remains visible. The persisted [interrupted] message (with
      // Detail + user_cancelled) will be fetched on the next history reload
      // (session switch or page refresh).
      if (msg.cancelled) {
        if (finalizedRef) finalizedRef.current = true
        if (finalizedTurnIDRef) finalizedTurnIDRef.current = msg.turn_id ?? store.lastTurnID
        if (phaseDoneRef) phaseDoneRef.current = true
        // cancel ack 只带 cancelled=true（不传迭代大数据）。
        // 进行中迭代（tool executing 中断）通过前端已有的 SSE gap 恢复机制
        // 获取：detect 迭代 gap → get_active_progress（from_iteration）请求 →
        // 后端返回进行中迭代（lastProgressSnapshot 保留 ActiveTools）。
        // Freeze: mark all in-progress tools as error, stop streaming/reasoning animations.
        // Do NOT reset the store — frozen content stays visible until the next turn.
        store.freeze()
        // 同步 freeze MessageStore 的 live —— 否则下一个 beginTurn 的
        // commitStaleLives 把它 commit 成 seq-*-stale，覆盖 commitLiveProgressAndReset
        // 已 commit 的 assistant（cancel 后发消息 → 内容被 stale 行污染/重复）。
        if (messageStore) {
          const liveTurn = messageStore.liveTurnIDWithContent()
          if (liveTurn > 0) messageStore.freeze(liveTurn)
        }
        cancelCompleteRef?.current?.()
        // Do NOT dispatch agent-idle here — it would trigger the session(idle)
        // handler's defensive finalize, which calls completeRef + store.reset(),
        // wiping the frozen content. The backend's session(idle) SSE event
        // will arrive separately and be ignored (finalizedRef=true + phase=frozen).
        return
      }
      // Final assistant message: commit then clear the live stream.
      // Guard against duplicate onAssistantComplete within the same turn
      // (e.g. text + session(idle) arriving before RAF flushes).
      // 按 turnID 区分：旧 turn（turn_id <= finalizedTurnID）的迟到 text 丢弃
      // （防重复）；新 turn 的 text 放行（turn_started 已重置 finalizedRef）。
      // turn_id lives in msg.turn_id (number) for most events, but the final
      // reply's text event carries it in metadata.turn_id (string) because the
      // WSMessage top-level turn_id field is omitempty and absent when 0.
      // Fall back to metadata.turn_id so the reply is committed to the CORRECT
      // turn — committing to turn 0 leaves the real turn's live shell behind
      // (empty DOM) and commitStaleLives then re-commits the same reply as a
      // `seq-*-stale` duplicate.
      const metaTurnID = Number(msg.metadata?.turn_id ?? '')
      const textTurnID = msg.turn_id && msg.turn_id > 0 ? msg.turn_id : (metaTurnID > 0 ? metaTurnID : 0)
      const finalizedTurnID = finalizedTurnIDRef?.current ?? 0
      // 迟到 text（turn_id 完全缺失）在 cancel frozen 状态下 → 丢弃。否则
      // commitTurnID=undefined → commitAssistant(0) 产生 turnID=0 幽灵行
      // （seq-600180，iterCount=88）—— cancel 后发消息时它排到 live 行之后，
      // thinking consistency check 100% 触发（用户报告："思考中下方出现
      // turnID=null 的 committed assistant"）。cancel 后 ProgressStore 保持
      // frozen 直到新 turn 的第一个 structured 事件；此窗口内的 turn_id=0
      // text 是 cancel 的 turn 的迟到 reply。
      const snapNow = store.getSnapshot()
      if (textTurnID === 0 && snapNow.phase === 'frozen') return
      // turn_id 缺失但非 frozen（新 turn 已推进）：fallback 到当前 lastTurnID
      // （避免 commit 到 0 —— 幽灵行）。正常 text 事件总带 turn_id 或
      // metadata.turn_id，此 fallback 只兜底异常/迟到事件。
      const effTextTurnID = textTurnID > 0 ? textTurnID : (store.lastTurnID > 0 ? store.lastTurnID : 0)
      // commitTurnID keeps the original undefined semantics for callers when no
      // turn_id exists anywhere (bang/slash commands), but falls back to
      // metadata.turn_id for the final reply (whose top-level turn_id is absent).
      const commitTurnID = effTextTurnID > 0 ? effTextTurnID : undefined
      // 旧 turn（turn_id <= finalizedTurnID）的迟到 text 丢弃（防重复）。
      // 是否拦截由 finalizedTurnIDRef 决定：turn_started 提前 commit 时只在
      // commit 内容【完整】（store 有 content）才设 finalizedTurnIDRef ——
      // 完整 commit 后迟到 text 是重复；不完整（content 空，权威值还在迟到
      // text 里）不设，放行幂等覆盖（见 turn_started 分支）。
      if (effTextTurnID > 0 && finalizedTurnID > 0 && effTextTurnID <= finalizedTurnID) return
      if (finalizedRef?.current && effTextTurnID === 0) return
      if (finalizedRef) finalizedRef.current = true
      if (finalizedTurnIDRef) finalizedTurnIDRef.current = effTextTurnID || store.lastTurnID
      const finalText = msg.content ?? ''
      const parsedIterations = parseWebIterations(msg.progress_history)
      const snap = store.getSnapshot()
      // Merge live + server iterations: the live snapshot (from SSE deltas)
      // may have GAPS if SSE dropped/coalesced some delta events. The server's
      // parsedIterations (from progress_history in the text event) has ALL
      // iterations. Merging them fills any gaps in the live snapshot while
      // preserving live-only data (e.g. streamed reasoning that structured
      // events didn't carry). Without this merge, continuousIterations would
      // truncate at the gap, hiding hundreds of iterations from the user.
      const iterations = mergeIterations(snap.iterationHistory, parsedIterations)
      // Merge live reasoningStreamContent into the last iteration's reasoning.
      // The streamed reasoning (from reasoning_stream_content events) is in
      // snap.reasoningStreamContent, but the iteration snapshot's reasoning
      // field may be empty (structured events don't always carry reasoning).
      // After store.reset(), reasoningStreamContent is gone — if we don't
      // merge it here, the committed message loses all reasoning.
      const liveReasoning = snap.reasoningStreamContent || snap.lastReasoning || ''
      let mergedIterations = iterations
      // v55: 最终回复 = 最终 iter 的 content（msg 不携带 content，msg 是 iter 集合）。
      // text 事件顶层 content（finalText）是最终回复的权威来源（handleRunOutput 的
      // finalContent）。后端 progress_history 最后迭代 content 可能为空或为旧格式
      // thinking fallback（如 "Searching"）—— 渲染层 hasIterations=true 时不渲染
      // message.content，若 finalText 不合并进最后迭代，最终回复丢失（v55 回归：
      // notification E2E "Done processing notification." 断言失败）。结构保证：
      // finalText 非空即作为最后迭代的权威 content（非字符串比较 hack —— 顶层
      // content 是最终回复的唯一权威值）。
      if (finalText && mergedIterations.length > 0) {
        const lastIdx = mergedIterations.length - 1
        mergedIterations = mergedIterations.map((it, i) =>
          i === lastIdx ? { ...it, content: finalText } : it
        )
      }
      if (liveReasoning) {
        if (mergedIterations.length === 0) {
          // No iterations at all — create a synthetic one to carry the reasoning.
          mergedIterations = [{ iteration: 1, content: '', reasoning: liveReasoning, tools: [], toolCount: 0 }]
        } else {
          const lastIter = mergedIterations[mergedIterations.length - 1]
          // Always use live streamed reasoning if it's longer than what the
          // structured event provided (or if the iteration's reasoning is empty).
          if (liveReasoning.length > (lastIter.reasoning || '').length) {
            mergedIterations = mergedIterations.map((it, i) =>
              i === mergedIterations.length - 1 ? { ...it, reasoning: liveReasoning } : it
            )
          }
        }
      }
      completeRef.current?.(finalText, mergedIterations, msg.seq, commitTurnID)
      // onAssistantComplete calls store.reset() synchronously inside flushSync.
      // Fallback: if onAssistantComplete did not reset (e.g., not set), reset here.
      // The reset is idempotent — if onAssistantComplete already cleared the
      // store, hasVisibleProgress returns false and no double-reset occurs.
      if (hasVisibleProgress(store.getSnapshot())) store.reset()
      // Dispatch agent-idle so useSessionStore clears the busy state.
      // PhaseDone normally handles this, but bang commands and slash commands
      // bypass Run() and never send PhaseDone.
      // Identity is REQUIRED: msg.chat_id falls back to the panel's own chatID
      // (this hook only processes its own connection's events) — an
      // identity-less dispatch used to hit useSessionStore's "clear the ACTIVE
      // session" fallback and corrupt other sessions' state.
      dispatchAgentIdle(msg.chat_id ?? ownChatID, msg.channel ?? ownChannel)
      return
    }

    case 'genui': {
      // Render check: frontend compiles TSX with sucrase + React renderToString,
      // reports result back via render_check_result RPC. Generic — any plugin
      // can use render_check=true metadata to request frontend compilation validation.
      const md = (msg as unknown as Record<string, unknown>).metadata as Record<string, string> | undefined
      if (md?.render_check === 'true' && md.check_id) {
        const code = msg.content || ''
        Promise.all([
          import('sucrase'),
          import('react'),
          import('react-dom/server'),
        ]).then(([{ transform }, React, { renderToString }]) => {
          let success = true
          let error = ''
          try {
            // Same transform as SandboxedUI: strip export/import, compile TSX
            const clean = code.trim()
            let js = transform(clean, {
              transforms: ['typescript', 'jsx'],
              jsxRuntime: 'classic',
              production: true,
            }).code
            // Strip export/import (same as SandboxedUI) — must reassign, not chain
            js = js
              .replace(/^\s*import\s+.*$/gm, '')
              .replace(/\bexport\s+default\s+/g, '')
              .replace(/\bexport\s+(?!default\b)/g, '')
            // Phase 1: syntax check (catches JS syntax errors)
            const fn = new Function(js)
            // Phase 2: React render check (catches JSX children errors like
            // "Unexpected token when processing JSX children" — sucrase compiles
            // fine but React's reconciler rejects the element tree)
            const App = fn()
            if (typeof App === 'function') {
              renderToString(React.createElement(App))
            }
          } catch (e) {
            success = false
            error = e instanceof Error ? e.message : String(e)
          }
          // Report result back to backend
          backendFetch('/api/rpc', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              method: 'render_check_result',
              params: { check_id: md.check_id, success, error },
            }),
          }).catch(() => {})
        }).catch(() => {
          // sucrase/react import failed — report success (don't block)
          backendFetch('/api/rpc', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              method: 'render_check_result',
              params: { check_id: md.check_id, success: true, error: '' },
            }),
          }).catch(() => {})
        })
        return
      }
      // Normal genui: final complete code from display_html tool
      if (msg.content) store.setGenUIContent(msg.content)
      return
    }

    case 'session': {
      const action = msg.session?.action

      if (action === 'busy') {
        const snap = store.getSnapshot()
        // A new busy event means the turn is (re)starting. Reset the finalize
        // guards so stream_content events are NOT blocked. Without this, after
        // a PhaseDone (phaseDoneRef=true) or cancel (finalizedRef=true), all
        // subsequent stream_content events are silently dropped — the UI
        // freezes ("busy 时不更新"). With the new backend, turn_started handles
        // this; with the old backend (no turn_started), session(busy) is the
        // only reset point.
        if (finalizedRef) finalizedRef.current = false
        if (phaseDoneRef) phaseDoneRef.current = false
        // If we're already mid-stream, don't disrupt — a synthetic busy from
        // recovery must not wipe cumulative streamContent (causes typer restart).
        if (snap.streamContent || snap.reasoningStreamContent) {
          return
        }
        // If we have active tools (in-flight tool execution), don't disrupt —
        // a synthetic busy from SSE reconnect (restoreActiveProgress) must not
        // wipe activeTools via resetStreamingState(). This happens on page
        // refresh when the agent is mid-tool-execution: history hydrates
        // activeTools, then session(busy) arrives and would clear them.
        // BUT: clear stale streamingTools (generating tools from the previous
        // turn) to prevent iteration duplication — the generating tool would
        // render alongside the same iteration's "done" entry in iterationHistory.
        if (snap.activeTools.length > 0) {
          store.setStreamOnlyFields({ streamingTools: [] })
          return
        }
        // On a clean store (no visible progress), this is a genuine new turn.
        // Reset the finalize guard so a subsequent text event can complete.
        // This is safe because a clean store means no in-flight content to
        // protect — a recovery busy on a clean store is indistinguishable
        // from a genuine new turn, and both should allow finalization.
        if (!hasVisibleProgress(snap)) {
          if (finalizedRef) finalizedRef.current = false
          return
        }
        // Dirty store with no stream content and no active tools — clear
        // stale tool state (e.g. completed tools from a previous turn).
        store.resetStreamingState()
        return
      }

      // HistoryCompacted: reset store and trigger reload
      if (action === 'HistoryCompacted') {
        store.reset()
        compactedRef.current?.()
        return
      }

      // On idle, the turn is OVER. Clear all progress state.
      // If finalizedRef=true, onAssistantComplete already committed the content
      // via flushSync (appendAssistant + resetProgress). The store's
      // iterationHistory is now redundant — the committed message has its own
      // copy. A full reset() clears activeTools/completedTools/streamingTools
      // and iterationHistory, making liveMessage null (clean transition to
      // the committed row).
      // If finalizedRef=false AND phaseDoneRef=false (defensive finalize — no
      // text event arrived), commit the accumulated content first, then reset.
      // If phaseDoneRef=true, the turn ended via PhaseDone — the text event
      // (normal or cancel ack) is the authoritative finalizer. Skip defensive
      // finalize to avoid committing content the backend already persisted.
      if (action === 'idle') {
        // idle is one of the AUTHORITATIVE turn-end signals. Streaming must stop
        // regardless of what happens below — even when there is no visible
        // progress to reset (e.g. a turn that started with phase='thinking' sets
        // streaming=true, then ends abnormally with both PhaseDone and text lost:
        // hasVisibleProgress=false → no reset → streaming stays true → busy ghost
        // "思考中…" lingers after the input box went idle). stopStreaming is a
        // no-op on frozen (already false) and on PhaseDone (already stopped).
        store.stopStreaming()
        // Clear empty MessageStore lives: a turn that started with thinking but
        // produced nothing (PhaseDone/text both lost) leaves an EMPTY live shell
        // in MessageStore → toRows() emits an isPartial assistant row whose first
        // line renders "思考中…" (AssistantMessage misreads it as thinking phase)
        // even though the turn is idle. Non-empty lives are preserved for the
        // defensive-finalize path below; frozen lives stay (cancel content).
        messageStore?.clearEmptyLives()
        if (finalizedRef?.current || phaseDoneRef?.current) {
          // If the store is frozen (cancel), DON'T reset — frozen content
          // must stay visible. Only reset for normal finalize (text event
          // committed the message, store content is now redundant).
          if (store.getSnapshot().phase === 'frozen') {
            if (phaseDoneRef) phaseDoneRef.current = false
            return
          }
          // If PhaseDone fired but no text event yet (cancel ack pending),
          // DON'T reset — the cancel ack needs store.streamContent to commit.
          // Only reset if finalizedRef=true (text event already committed).
          if (phaseDoneRef?.current && !finalizedRef?.current) {
            // PhaseDone without text — wait for text/cancel ack
            return
          }
          if (hasVisibleProgress(store.getSnapshot())) {
            store.reset()
          }
          if (phaseDoneRef) phaseDoneRef.current = false
          return
        }
        const snap = store.getSnapshot()
        if (hasVisibleProgress(snap)) {
          if (finalizedRef) finalizedRef.current = true
          const text = snap.streamContent
          const liveReasoning = snap.reasoningStreamContent || snap.lastReasoning || ''
          let iters = snap.iterationHistory
          if (liveReasoning) {
            if (iters.length === 0) {
              iters = [{ iteration: 1, content: '', reasoning: liveReasoning, tools: [], toolCount: 0 }]
            } else if (liveReasoning.length > (iters[iters.length - 1].reasoning || '').length) {
              iters = iters.map((it, i) =>
                i === iters.length - 1 ? { ...it, reasoning: liveReasoning } : it
              )
            }
          }
          completeRef.current?.(text, iters, msg.seq, msg.turn_id)
          store.reset()
        }
      }
      return
    }

    case 'ask_user': {
      // WaitingUser: the turn is paused for user input, NOT streaming.
      // Without this, progress.streaming stays true (no PhaseDone arrives
      // for WaitingUser) and AssistantMessage renders "思考中…" above the
      // AskUser panel — an empty spinner with no content.
      store.stopStreaming()
      // ⚠️ 不再 clearEmptyLives()：WaitingUser 的 committed 占位是**空 assistant**
      // （v55：正文存 iteration_history），而 live 才是已渲染 CoT 的载体 —— 清掉
      // 它们会让「AskUser 出现后已渲染的 CoT 消失」（用户 2026-09-17 报告）。
      // 空壳清理只归 session(idle) 那条路径。
      return
    }

    default:
      return
  }
}
