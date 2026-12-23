/**
 * useAgentChatState — AgentPanel 的新状态机接线（M4 切换的核心）。
 *
 * 单一事实源：ChatStore（web/src/chat/ 状态机）。
 *   - 全部 SSE 消息 → normalizeEvent → dispatch
 *   - useChatMessages 的 DB 历史（chat.messages）→ history_replaced
 *   - 渲染输出：rows（ChatMessage[] 适配）+ liveProgress（快照适配）
 *
 * useChatMessages 保留职责（REST 面，非渲染）：sendMessage/cancel/upload/
 * reload/loadMore/rewind 支持。其 messages 输出只作为 history 映射的输入。
 */

import {useCallback, useEffect, useMemo, useRef, useSyncExternalStore } from 'react'
import { dispatchAgentIdle, subscribeAgentIdle } from '@/lib/sessionEvents'
import type { ChatMessage, GoalInfo, ProgressSnapshot, QueueItemPayload, TodoItem, WebIteration } from '@/types/shared'
import type { WSConnection } from '@/hooks/useWSConnection'
import { deriveRows } from './derive'
import { historyToReplaced, liveProgressFromState, rowsToChatMessages } from './integrate'
import { normalizeEvent } from './normalize'
import { ChatStore } from './store'
import { initialChatState, type DomainEvent } from './types'

/** chatID 归一（事件可能带 channel 前缀）—— 只比裸 chatID。
 *
 * 与 `chat/normalize.ts` 的 stripChannel 保持同一套规则：先剥掉逻辑前缀
 * `agent:`（子代理会话的地址形如 `agent:web:web-4/role:inst`），再剥一层物理
 * channel 前缀。只剥一层会让
 *   `agent:web:web-4/court.shoufu:main` → `web:web-4/court.shoufu:main`
 * 与
 *   `web:web-4/court.shoufu:main`       → `web-4/court.shoufu:main`
 * 不相等 ⇒ 子代理的 session(idle) 收不到 ⇒ 面板永久 busy（2026-11-04 P0）。
 */
function splitProgressIdentity(v: string): { channel?: string; chatID: string } {
  const s = v.trim()
  if (s.startsWith('agent:')) {
    return { channel: 'agent', chatID: s.slice('agent:'.length) }
  }
  const i = s.indexOf(':')
  if (i > 0) {
    return { channel: s.slice(0, i), chatID: s.slice(i + 1) }
  }
  return { chatID: s }
}

function bareChatID(v: string): string {
  let s = v.trim()
  while (s.startsWith('agent:')) s = s.slice('agent:'.length)
  const i = s.indexOf(':')
  return i >= 0 ? s.slice(i + 1) : s
}

export interface UseAgentChatStateArgs {
  /** 事件归属的 chat（SSE chat_id 匹配用，支持带/不带 channel 前缀）。 */
  readonly progressChatID: string | null
  readonly ws: WSConnection
  /** DB 历史输入（useChatMessages 的 messages —— 变化即 dispatch history_replaced）。 */
  readonly historyMessages: readonly ChatMessage[]
  readonly historyReady: boolean
  /** messages 的属主（useChatMessages.resolvedChatID，fetch 成功才设置）。
   *  与 historyChatID 不符时【跳过 dispatch】—— 切会话窗口期 messages 还是
   *  旧会话的，灌进新 store 会被 merge 保留（跨会话污染根因）。 */
  readonly historyOwner: string | null
  /** 期望属主（AgentPanel 的 chatID）。 */
  readonly historyChatID: string | null
  readonly initialProgress: unknown
  /** 会话切换时重置（chatKey 变化）。 */
  readonly resetKey: string
  /** 会话 running（**服务端 reconcile 后的权威**：session-tree/status REST 对账 +
   *  SSE session）—— turn 的 live-ness 服从它（不变量：输入框 = cancel ⇒ 上面必须
   *  显示进行中信号）。见 `chat/types.ts` 的 `session_running` 事件。 */
  readonly sessionRunning: boolean
  /** Optional throttle (ms) for pure `stream` notifications (e.g. inactive split pane or sibling scrolling). */
  readonly streamThrottleMs?: number
  /** Optional throttle (ms) for pure `streamingTools`-only gen_chars bursts (default 80ms). */
  readonly toolStreamThrottleMs?: number
}

export interface AgentChatState {
  readonly messages: ChatMessage[]
  readonly liveProgress: ProgressSnapshot
  readonly busyFallback: boolean
  readonly tokenPrompt: number | null
  /** **会话重载信号**（单调计数器）：出现「无法追赶的 gap」时自增（见 chat/types.ts）。
   *  `AgentPanel` 据此 `markHistoryStale` + `reset` + `reload`（重载该会话）。 */
  readonly gapReloadToken: number
  /**
   * 触发该计数的**缺口形状**（`unreachableGapSig` / `liveAheadGapSig` 之一）。
   * ⛔ `AgentPanel` 的**去重键必须用「形状」而不是只比 token 数值**：`reset()` 会把
   * token 归零，而 reset 之后的权威 hydration 可能重新算出**同一形状** ⇒ 只比数值会
   * 把「归零」当成新 gap、把「同一形状再现」当成新 gap ⇒ reset+reload 自激循环。
   * 空串 = 当前没有 gap 形状。
   */
  readonly gapReloadSig: string
  /** 「无法追赶的洞」形状签名（'' = 无）—— 与 `gapReloadSig` 同源，供诊断/测试。 */
  readonly unreachableGapSig: string
  /** 「live 明显领先于已持有窗口」形状签名（'' = 无）。 */
  readonly liveAheadGapSig: string
  /** 排队中的消息（queue_state SSE 事件 → Staging Tray 数据源）。 */
  readonly queue: readonly QueueItemPayload[]
  /** 全量替换排队快照（queue_state 事件 / 恢复时重建 Staging Tray）。 */
  readonly hydrateQueue: (items: readonly QueueItemPayload[]) => void
  /** 会话级字段（goal / todos）的本地水合 —— get_goal 等 RPC 的兜底结果写进状态机
   *（单一数据源），组件不保留 shadow state。undefined = 不改该字段。 */
  readonly hydrateSessionFields: (fields: {
    todos?: readonly TodoItem[]
    goal?: GoalInfo | null
  }) => void
  readonly reset: () => void
  /** 乐观发送：立即 dispatch user_sent（pendingUsers 渲染 sending 行，
   *  零等待 —— 不等 REST/echo）。返回 requestID 供调用方注入 REST 请求，
   *  使 echo/turn_started 能按 requestID 精确去重/绑定（V2 语义）。 */
  readonly sendUser: (content: string, requestID: string | null) => void
  /** REST 发送成功：清 sending（成功即非发送中）、回填 queued/turnHint。 */
  readonly ackUser: (requestID: string, turnHint?: number, queued?: boolean, command?: boolean) => void
  /** REST 发送失败：移除乐观行（对齐旧 removeById 语义）。 */
  readonly failUser: (requestID: string) => void
  /** 暂停 React 通知（面板不可见 —— display:none / 桌面 tab 切走）。
   *  dispatch 照常（状态机数据流完整），仅挂起 rAF 通知。 */
  readonly pauseRender: () => void
  /** 恢复通知：pending 期间有更新时一次 flush（一帧全量）。 */
  readonly resumeRender: () => void
  /** 权威 idle（agent-idle 事件）：清 activeTurn —— 否则 busyFallback 会永久卡
   *  busy（用户 2026-09-18 P0：后端 idle、前端渲染 busy，直到刷新）。 */
  readonly sessionIdle: () => void
  /**
   * 服务端**区域段 / 迭代详情**到达 → 状态机 union（`iterations_loaded`）。
   *
   * 两条端点共用（D1 线的契约，签名不可改）：
   *   - 区域段（`POST /api/regions`）：`iterations` = 更旧方向的整段（轻字段形态），
   *     `regionsBefore` = 仍剩更早区域数（0 = 该 turn 到顶，分隔条消失）。
   *   - 迭代详情（`POST /api/iteration_detail`）：`iterations` = 单个**完整**迭代，
   *     `regionsBefore` **缺省 = 不变**。
   *
   * union 语义（mergeIterations 四象限）：同号完整覆盖轻字段、**轻字段永不覆盖
   * 已加载的完整数据**；不触碰 activeTurn/lastSeq/gapReloadToken（区域段是显式
   * 可取回窗口，不是 gap ⇒ 不触发会话重载）。
   */
  readonly dispatchIterationsLoaded: (ev: {
    turnID: number
    iterations: WebIteration[]
    regionsBefore?: number
  }) => void
}

export function useAgentChatState(args: UseAgentChatStateArgs): AgentChatState {
  const {
    progressChatID,
    ws,
    historyMessages,
    historyReady,
    historyOwner,
    historyChatID,
    initialProgress,
    resetKey,
    sessionRunning,
    streamThrottleMs = 0,
    toolStreamThrottleMs = 80,
  } = args

  // per-chat store（ref 式切换 —— 渲染期只做幂等 ref 变更，无 setState/dispose，
  // 避免 render-phase update 的时序陷阱；key 变化 = 丢弃旧实例换新空 store）。
  const boxRef = useRef<{ key: string; store: ChatStore } | null>(null)
  if (boxRef.current === null || boxRef.current.key !== resetKey) {
    boxRef.current?.store.dispose()
    boxRef.current = { key: resetKey, store: new ChatStore(progressChatID ?? 'none') }
  }
  const store = boxRef.current.store
  useEffect(() => {
    store.setStreamThrottleMs(streamThrottleMs, toolStreamThrottleMs)
  }, [store, streamThrottleMs, toolStreamThrottleMs])
  const state = useSyncExternalStore(store.subscribe, store.getSnapshot, store.getSnapshot)

  // rows 缓存：state 引用不变 → 不重算（immutable 保证）。
  const rows = useMemo(() => deriveRows(state), [state])
  const messages = useMemo(() => rowsToChatMessages(rows), [rows])
  const liveProgress = useMemo(() => liveProgressFromState(state), [state])

  // SSE 订阅：全部消息喂状态机（normalizeEvent 内部完成 chat 过滤 + 非法丢弃）。
  // 一条 raw 可能产出多个事件（结构化 + 流式载荷并存 → [stream, iteration]）。
  // 附轻量诊断（window.__xbotChatDiag）：记录事件类型→状态机去向，下次问题
  // 报告自带现场（无需用户配合抓包）。
  useEffect(() => {
    if (!progressChatID) return
    const off = ws.onMessage((raw: unknown) => {
      const evs = normalizeEvent(raw, progressChatID)
      if (evs === null || evs.length === 0) {
        chatDiag(`drop:${diagDropReason(raw)}`, null, store)
        return
      }
      const identity = splitProgressIdentity(progressChatID)
      for (const ev of evs) {
        chatDiag(ev.type, ev, store)
        store.dispatch(ev)
        // PhaseDone / non-empty text_final arrive before backend post-turn
        // teardown emits session(idle). Notify useSessionStore immediately so
        // the composer/sidebar never stalls in busy after the reply finishes.
        // Skip empty text_final (WaitingUser pause envelope) and commandReply.
        if (
          identity.chatID &&
          (ev.type === 'phase_done' ||
            (ev.type === 'text_final' && !ev.commandReply && (ev.content !== '' || ev.cancelled === true)))
        ) {
          dispatchAgentIdle(identity.chatID, identity.channel)
        }
      }
    })
    return off
  }, [progressChatID, store, ws])

  // history 映射：messages/initialProgress 变化（reload/loadMore/hydration）→
  // history_replaced（DB 权威，merge 语义）。双重 gate：
  //  1. historyReady（fetchHistory 完成）
  //  2. 属主匹配（resolvedChatID === chatID）—— 切会话窗口期 resolvedChatID
  //     还是旧会话（fetch 成功才更新），旧 messages 不得灌入新 store（merge
  //     会保留它们 → 跨会话污染）。
  useEffect(() => {
    if (!historyReady) return
    if (historyChatID === null) return
    if (historyOwner === null || historyOwner !== historyChatID) return
    const ev = historyToReplaced(historyMessages, initialProgress)
    // 诊断：history_replaced 是 reload/恢复链路的关键事件（active 快照合并、
    // step 3.5 live/snapshot union 都在这里）—— 此前 chatDiag 只记录 SSE 事件，
    // reload 是否到达状态机是排障盲区（切 tab 双渲染排查实录）。
    chatDiag('history_replaced', ev, store)
    store.dispatch(ev)
  }, [historyReady, historyMessages, initialProgress, progressChatID, store, historyOwner, historyChatID])

  // token 提示（会话上下文刷新由 AgentPanel 的 sessionContext 负责，这里只透出）。
  const tokenPrompt = liveProgress.tokenUsage && liveProgress.tokenUsage.promptTokens > 0
    ? liveProgress.tokenUsage.promptTokens
    : null

  // 渲染暂停（面板不可见时挂起 React 通知 —— MobileAppShell display:none 切换视图 /
  // 桌面 tab 切走）。dispatch 照常（状态机数据流完整，SSE 事件不丢），仅 rAF 通知
  // 暂停；resume 时一次 flush（useSyncExternalStore 读最新 state，与持续渲染的
  // 最终态一致）。IntersectionObserver 检测 display:none（无渲染盒 → 0 交叉）。
  const pauseRender = useMemo(() => () => store.pause(), [store])
  const resumeRender = useMemo(() => () => store.resume(), [store])

  const reset = useMemo(
    () => () => {
      store.hydrate(initialChatState(progressChatID ?? 'none'))
    },
    [store, progressChatID],
  )

  // 乐观发送：立即进状态机 pendingUsers（deriveRows 底部渲染 sending 行）。
  // 同步 dispatch（不经 rAF 的 send 路径无需等待）—— 用户报告："user msg
  // 发送出去就应该渲染发送中，而不是过一会才出现"（等 echo 的旧路径已废）。
  const sendUser = useMemo(
    () => (content: string, requestID: string | null) => {
      const text = content.trim()
      if (text === '') return
      store.dispatch({
        type: 'user_sent',
        row: {
          id: `local-${Date.now()}-${++localSeq}`,
          content: text as never,
          timestamp: new Date().toISOString(),
          isNotification: false,
          queued: false,
          sending: true,
          requestID,
          turnHint: undefined,
          dbID: undefined,
        },
      })
    },
    [store],
  )

  // REST 成功 ack：清 sending（用户报告："已经成功了还显示发送中"——
  // 旧行只在 echo/turn_started 到达时才清，REST 几百 ms 就完成却无人清）。
  const ackUser = useMemo(
    () => (requestID: string, turnHint?: number, queued?: boolean, command?: boolean) => {
      store.dispatch({ type: 'user_ack', requestID, dbID: 0, turnHint, queued, command })
    },
    [store],
  )

  // REST 失败：移除乐观行（对齐旧 removeById）。
  const failUser = useMemo(
    () => (requestID: string) => {
      store.dispatch({ type: 'user_fail', requestID })
    },
    [store],
  )

  // Queue state hydration (refresh/reconnect): SSE queue_state events only
  // fire on enqueue/dequeue — page refresh has no events to restore the
  // StagingTray. AgentPanel calls this on mount/chatID-change with the
  // /api/queue/list snapshot.
  const hydrateQueue = useMemo(
    () => (items: readonly QueueItemPayload[]) => {
      store.dispatch({ type: 'queue_state', queue: items })
    },
    [store],
  )

  // hydrateSessionFields：get_goal 等 RPC 的**本地水合**通道 —— 会话级字段
  // （goal/todos）只走状态机（单一数据源），组件不再保留 shadow state。
  const hydrateSessionFields = useMemo(
    () =>
      (fields: { todos?: readonly TodoItem[]; goal?: GoalInfo | null }) => {
        store.dispatch({ type: 'session_fields', todos: fields.todos, goal: fields.goal })
      },
    [store],
  )

  // 区域段 / 迭代详情到达（D1 线的取回通路）⇒ 状态机 union。useCallback 稳定引用
  // （D1 线的组件按此契约消费，签名一字不差）。dispatch 是同步 reduce；无变化 ⇒
  // store 零通知（幂等重放零渲染）。
  const dispatchIterationsLoaded = useCallback(
    (ev: { turnID: number; iterations: WebIteration[]; regionsBefore?: number }): void => {
      store.dispatch({
        type: 'iterations_loaded',
        turnID: ev.turnID,
        iterations: ev.iterations,
        regionsBefore: ev.regionsBefore,
      })
    },
    [store],
  )

  // 权威 idle（agent-idle，按本面板自己的 chatID 过滤）⇒ 清 activeTurn。
  const sessionIdle = useCallback((): void => {
    store.dispatch({ type: 'session_idle' })
  }, [store])
  useEffect(() => {
    if (!progressChatID) return
    return subscribeAgentIdle((d) => {
      if (bareChatID(d.chatID) === bareChatID(progressChatID)) sessionIdle()
    })
  }, [progressChatID, sessionIdle])

  // 会话 running（服务端 reconcile 权威）⇒ 状态机。不变量（用户 2026-09-19）：
  // 「输入框 = cancel ⇒ 上面必须显示进行中信号」；composer 的 cancel 已包含
  // `currentSession.running`，所以 turn 的 live-ness 必须服从同一个权威 ——
  // running=true 时把最新未 finalize 的 turn 提回 live，running=false 时定格
  // （内容保留）。每次变化都 dispatch（幂等：值未变 ⇒ 状态机返回原引用）。
  useEffect(() => {
    if (!progressChatID) return
    store.dispatch({ type: 'session_running', running: sessionRunning })
  }, [progressChatID, sessionRunning, store])

  return {
    messages,
    liveProgress,
    sessionIdle,
    dispatchIterationsLoaded,
  // busyFallback：live turn 仍在产出（`progressSnapshot.streaming`）—— 不再用
  // `activeTurn !== null`：权威 idle 现在只停 streaming、保留 activeTurn（为了不丢
  // 后续同迭代事件）⇒ 用 activeTurn 会永久卡 busy。`streaming` 覆盖 REST ack
  // 到 session(busy) 之间的窗口（turn_started 建的 EMPTY_LIVE streaming=true）。
  busyFallback: state.activeTurn !== null && liveProgress.streaming,
    tokenPrompt,
    queue: state.queue,
    /** **会话重载信号**：出现「无法追赶的 gap」时自增（见 chat/types.ts）。 */
    gapReloadToken: state.gapReloadToken,
    // 缺口**形状**（去重键）：token 会被 reset() 归零，只比数值会把「归零」/「同形状再现」
    // 误判成新 gap ⇒ reset+reload 自激。AgentPanel 必须用 (key, sig) 去重。
    gapReloadSig: state.liveAheadGapSig !== '' ? state.liveAheadGapSig : state.unreachableGapSig,
    unreachableGapSig: state.unreachableGapSig,
    liveAheadGapSig: state.liveAheadGapSig,
    reset,
    sendUser,
    ackUser,
    failUser,
    hydrateQueue,
    hydrateSessionFields,
    pauseRender,
    resumeRender,
  }
}

let localSeq = 0

// ─── 轻量诊断（window.__xbotChatDiag） ────────────────────────
// ring buffer（最近 200 条）：事件类型 → 状态机去向。排障时控制台直接读
// window.__xbotChatDiag.dump()。零配置常开（每条 ~40B，无字符串大对象）。

interface DiagEntry {
  t: number
  ev: string
  turn: number | null
  active: number | null
  live: boolean
}

const diagBuf: DiagEntry[] = []
const diagGlobal = {
  dump(): DiagEntry[] {
    return diagBuf.slice(-50)
  },
  counts(): Record<string, number> {
    const c: Record<string, number> = {}
    for (const e of diagBuf) c[e.ev] = (c[e.ev] ?? 0) + 1
    return c
  },
}
if (typeof window !== 'undefined') {
  ;(window as unknown as { __xbotChatDiag?: typeof diagGlobal }).__xbotChatDiag = diagGlobal
}

function chatDiag(rec: string, ev: DomainEvent | null, store: ChatStore): void {
  if (diagBuf.length >= 200) diagBuf.shift()
  const s = store.getSnapshot()
  const active = s.activeTurn
  const at = active !== null ? s.turns.get(active) : undefined
  diagBuf.push({
    t: Date.now(),
    ev: rec,
    turn: ev !== null && 'turnID' in ev && ev.turnID !== null ? Number(ev.turnID) : null,
    active: active !== null ? Number(active) : null,
    live: at?.phase.kind === 'live',
  })
}

function diagDropReason(raw: unknown): string {
  const env = raw as { type?: unknown; progress?: { turn_id?: unknown; chat_id?: unknown }; chat_id?: unknown } | null
  if (!env || typeof env !== 'object') return 'not-object'
  const ty = typeof env.type === 'string' ? env.type : `unknown(${JSON.stringify(env.type)?.slice(0, 20)})`
  const prog = env.progress as { turn_id?: unknown; chat_id?: unknown } | undefined
  const chat = typeof env.chat_id === 'string' ? env.chat_id : typeof prog?.chat_id === 'string' ? prog.chat_id : '?'
  const tid = typeof prog?.turn_id === 'number' ? prog.turn_id : '?'
  return `${ty}[chat=${chat},turn=${tid}]`
}
