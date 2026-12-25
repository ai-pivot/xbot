/**
 * types.ts — 类型驱动状态机（TDSM）的核心类型层。
 *
 * 设计原则（docs/agent/web-rewrite-design.md §3）：
 *   非法状态不可表示（illegal states unrepresentable）。
 *   - Turn 的 live/frozen/committed 三态互斥由判别联合保证（取代
 *     live 槽 + committed 槽并存 + frozen 标志的 2-bits-3-态组合）。
 *   - committed 数据必可渲染：content 非空或 iterations 非空，
 *     由 CommittedPayload 判别联合 + NonEmpty 构造函数保证。
 *   - ID 类数值经 Brand 防混用；空数据经 NonEmpty 表达下界。
 *
 * 本文件是纯类型 + 唯一构造函数。全项目仅允许在此文件内使用 `as`
 * 断言（构造函数内部）——渲染层/reducer 一律禁止（ESLint no-as 规则管 辖）。
 */

import type { ChangedFileStat, GoalInfo, NotificationEnvelope, QueueItemPayload, RetryStatusInfo, TodoItem, TurnArtifactRef, WebCompaction, WebIteration, WebSubAgentProgress, WebToolProgress } from '@/types/shared'

// ─── Brand：ID 防混淆 ─────────────────────────────────────────

declare const __brand: unique symbol
type Brand<T, B extends string> = T & { readonly [__brand]: B }

/** Per-chat 单调 turn 序号（后端 chatProcessLoop 分配，DB 恢复）。 */
export type TurnID = Brand<number, 'TurnID'>
/** Per-turn 1-based 迭代号。0 永远表示"未初始化/未跟踪"。 */
export type IterNum = Brand<number, 'IterNum'>
/** Per-run 语义进度序号（protocol.ProgressEvent.Seq），单调递增。 */
export type EventSeq = Brand<number, 'EventSeq'>

export const turnID = (n: number): TurnID => (n > 0 ? (n as TurnID) : (1 as TurnID))
export const iterNum = (n: number): IterNum => (n >= 1 ? (n as IterNum) : (1 as IterNum))
export const eventSeq = (n: number): EventSeq => n as EventSeq

// ─── NonEmpty：非空下界（消灭"空数据渲染"类 bug） ─────────────

/** 非空字符串。构造后非空性永真（immutable）—— 拿到类型即拿到保证。 */
export type NonEmptyS = Brand<string, 'NonEmptyS'>

export function nonEmptyStr(s: string | null | undefined): NonEmptyS | null {
  if (typeof s !== 'string' || s.length === 0) return null
  return s as NonEmptyS
}

/** 非空只读数组。committed 渲染数据的下界保证。 */
export type NonEmpty<T> = readonly [T, ...T[]]

export function nonEmptyArr<T>(xs: readonly T[] | null | undefined): NonEmpty<T> | null {
  if (!Array.isArray(xs) || xs.length === 0) return null
  return xs as unknown as NonEmpty<T>
}

// ─── Live 快照（live / frozen 共享的数据形状） ────────────────

/** live 态的完整数据。frozen 是它的定格副本（cancel：数据全保留）。 */
export interface LiveSnapshot {
  /** 当前迭代号（1-based）。 */
  readonly iter: IterNum
  /** LLM 是否仍在产出（PhaseDone 置 false，数据不动）。 */
  readonly streaming: boolean
  /** 后端 structuredProgress.Phase 的透传（'thinking' / 'tool_exec' /
   *  'compressing' / …）。M4 重构时被丢掉——liveProgressFromState 只能硬编码
   *  派生 thinking|tool_exec，phase='compressing' 的压缩提示（MessageList/
   *  AssistantMessage 的 agent.compressing）永不渲染（用户报告"web 一直
   *  不渲染压缩提示"）。后端 runCompression 设置 Phase 后经 notifyProgress
   *  推送 structured 事件（链路通——Web 的 autoNotify=true：no-op
   *  ProgressNotifier 非 nil），前端三处断点：normalize 丢 p.phase、
   *  LiveSnapshot 无字段、liveProgressFromState 硬编码。此字段全链透传。
   *  可选：手写构造（hydration/test）缺省 → EMPTY_LIVE 的 'thinking' 初始值
   *  或 reduce 的 prev 保留。 */
  readonly progressPhase?: string
  /** 流式累积文本（后端全量推送 —— 覆盖语义，非 append）。 */
  readonly content: string
  /** 流式累积思考（覆盖语义）。 */
  readonly reasoning: string
  /** 已完成迭代（append-only —— I4：只增不删，dedup by iteration#）。 */
  readonly iterations: readonly WebIteration[]
  /** 进行中 turn 内已触发的上下文压缩点（SSE compaction / active_progress.compactions）。 */
  readonly compactions?: readonly WebCompaction[]
  /** 当前迭代的执行中工具。 */
  readonly activeTools: readonly WebToolProgress[]
  /** 流式检测中的工具（参数未生成完）。 */
  readonly streamingTools: readonly WebToolProgress[]
  /** GenUI 流式代码（元数据驱动，任何 ui.mode=genui 工具）。 */
  readonly genui: string
  /** SubAgent 进度树。 */
  readonly subAgents: readonly WebSubAgentProgress[]
  /** TODO 列表（monotonic 更新）。 */
  readonly todos: readonly TodoItem[]
  /** Token 用量（iteration 事件携带，ContextRing/会话上下文刷新用）。 */
  readonly tokenUsage: { readonly promptTokens: number; readonly completionTokens: number; readonly totalTokens: number } | null
  /** 实时流式时序（iteration 事件携带 stream_stats，TTFT/tokens-per-sec）。 */
  readonly streamStats: { readonly ttftMs: number; readonly tpotMs: number; readonly tokensPerSec: number; readonly totalMs: number; readonly chunks: number } | null
  /** 实时 LLM API 重试退避状态（phase === 'retrying'）。 */
  readonly retry?: RetryStatusInfo | null
  /** 该 live turn 更早未下发的展示区域数（busy 快照折叠视图的声明，经
   * snapshotToLive 从 ProgressSnapshot.iterationRegionsBefore 透传）。
   * >0 ⇒ live/frozen 行顶部渲染「更早区域」分隔条（与 committed 的
   * payload.regionsBefore 同语义、同一 IO 哨兵路径）；提交时随 commitViaFold
   * 第 5 参带进 committed payload（提交瞬间分隔条不消失）。 */
  readonly regionsBefore?: number
}

export const EMPTY_LIVE: LiveSnapshot = {
  iter: iterNum(1),
  streaming: true,
  progressPhase: 'thinking',
  content: '',
  reasoning: '',
  iterations: [],
  activeTools: [],
  streamingTools: [],
  genui: '',
  subAgents: [],
  todos: [],
  tokenUsage: null,
  streamStats: null,
  retry: null,
}

// ─── TurnPhase：三态判别联合（核心不变量 I1） ─────────────────

/**
 * 一个 turn 的生命周期。三态互斥 —— 由判别联合保证。
 *
 * 历史教训（design doc §1.2）：
 *   - ghost turn-N-live 行 = live 槽与 committed 槽并存（旧 MessageStore 双轨）
 *     → 新设计单槽位 + 判别联合，并存不可表示（T4）。
 *   - "iter 全消失只剩空壳" = committed 数据可为空
 *     → CommittedPayload 强制非空（I2）。
 */
export type TurnPhase =
  | { readonly kind: 'live'; readonly data: LiveSnapshot }
  | { readonly kind: 'frozen'; readonly data: LiveSnapshot }
  | { readonly kind: 'committed'; readonly payload: CommittedPayload }

/**
 * committed 的可渲染性 —— 类型层表达（I2）：
 *   via 'text'    ：权威 text 事件提交（content 非空必真）。
 *   via 'fold'    ：turn_started 提前固化 / cancel 定格（iterations 非空必真）。
 * 不存在 { content:"", iterations:[] } 的组合 —— 构造函数签名不接受。
 */
export type CommittedPayload =
  | { readonly via: 'text'; readonly content: NonEmptyS; readonly iterations: readonly WebIteration[]; readonly iterationsTruncated?: number; readonly compactions?: readonly WebCompaction[]; readonly regionsBefore?: number; readonly changedFiles?: readonly ChangedFileStat[]; readonly artifacts?: readonly TurnArtifactRef[]; readonly dbID?: number }
  | { readonly via: 'fold'; readonly iterations: NonEmpty<WebIteration>; readonly content: string; readonly iterationsTruncated?: number; readonly compactions?: readonly WebCompaction[]; readonly regionsBefore?: number; readonly changedFiles?: readonly ChangedFileStat[]; readonly artifacts?: readonly TurnArtifactRef[]; readonly dbID?: number }

/** 唯一合法的 committed 构造入口（reducer 内使用）。 */
export function commitViaText(
  content: NonEmptyS,
  iterations: readonly WebIteration[],
  compactions?: readonly WebCompaction[],
  regionsBefore?: number,
  changedFiles?: readonly ChangedFileStat[],
  dbID?: number,
  artifacts?: readonly TurnArtifactRef[],
): CommittedPayload {
  return { via: 'text', content, iterations, compactions, regionsBefore, changedFiles, artifacts, dbID }
}

/** fold 构造：iterations 必须非空（类型强制）；content 可为空字符串。 */
export function commitViaFold(
  iterations: NonEmpty<WebIteration>,
  content: string,
  iterationsTruncated = 0,
  compactions?: readonly WebCompaction[],
  regionsBefore?: number,
  changedFiles?: readonly ChangedFileStat[],
  dbID?: number,
  artifacts?: readonly TurnArtifactRef[],
): CommittedPayload {
  return { via: 'fold', iterations, content, iterationsTruncated, compactions, regionsBefore, changedFiles, artifacts, dbID }
}

// ─── Turn / ChatState ─────────────────────────────────────────

/** 乐观 user 行（发送瞬间创建，turn_started 后经 requestID 绑定进 turn）。 */
export interface UserRow {
  readonly id: string
  readonly content: NonEmptyS
  readonly timestamp: string
  readonly isNotification: boolean
  readonly notification?: NotificationEnvelope
  readonly queued: boolean
  readonly sending: boolean
  readonly requestID: string | null
  /** turn_id 提示（user_echo 在 turn_started 之前到达时用于绑定）。 */
  readonly turnHint: number | undefined
  readonly dbID: number | undefined
}

export interface Turn {
  readonly id: TurnID
  /** 触发本次 turn 的 user 行（乐观行绑定后移入；通知 turn 可为 null）。 */
  readonly user: UserRow | null
  readonly phase: TurnPhase
  /** turn_started 携带的 request_id —— 乐观 user 精确绑定（V2 语义）。 */
  readonly requestID: string | null
}

/** legacy 历史（无 turn_id，前缀段，只读 —— reload 全量替换）。 */
export interface LegacyRow {
  /** 后端按 turn 尾部截断迭代上报的丢弃数量（传入渲染层显示"更早的 N 个迭代"）。 */
  readonly iterationsTruncated?: number
  /**
   * 该行（turn）**更早未下发的展示区域数**（后端 `regions_before`）—— D1 线从
   * Row 消费：>0 时行顶渲染「更早区域」分隔条（+ IO 哨兵，`POST /api/regions` 取回）。
   * 展示区域 = `mergeToolRuns` 输出块（折叠的工具组算 1 个）；它是可取回窗口的显式
   * 声明，**不是洞**。缺省/0 = 该 turn 已完整下发。
   */
  readonly regionsBefore?: number
  readonly id: string
  readonly role: 'user' | 'assistant'
  readonly content: string
  readonly iterations: readonly WebIteration[]
  readonly timestamp: string
  readonly dbID: number | undefined
  readonly isNotification?: boolean
  readonly notification?: NotificationEnvelope
  /**
   * 显式「无 turn」标记 —— 仅 standalone 段（命令 `!cmd`/slash 的实时回复）设置。
   *
   * ⚠️ 为什么必须显式标记（CI 真实 Chromium 实证的尺寸缓存串味）：standalone 行是
   * assistant、若不加标记就与"缺 turn_id 的普通 assistant 行"无法区分，
   * `bindTurnIDs` 会把它绑到**最近的前一个 turn**（= 正在跑的那个）→ 它与 live 行的
   * 虚拟列表 key 完全相同（`turn-N-assistant`）→ `itemSizeCache`/heightMemory 被两行
   * 共用 ⇒ 总高翻倍（实测 `wrapperHeight=17320px`＝8660×2）、命令输出被推到可视区之上
   * （用户看到的仍是"没有输出"）。
   * 标记后 `turnID` 保持 0 ⇒ 虚拟键回落到 `row.id`（`cmd-N`，天然唯一）。
   */
  readonly standalone?: boolean
  /**
   * 命令行的「时间锚点」= 该行**到达时**已知的最大 turn id（0 = 尚无 turn）。
   * 用普通 number（不是品牌 TurnID）：它是**序数**而非 turn 身份，0 表示"无锚点"。
   *
   * 命令（`!cmd`/slash）由后端在 chatWorker 里并发执行：既没有 turn_id、也不落库，
   * 渲染层没有任何 turn 归属可用。若一律追加在 turns 之后（旧行为），后到的 turn
   * 会长在它们**上面**（顺序相反）、且命令输入渲染在自己输出**下面** —— 用户报告
   * 「所有 !cmd 内容固定挂在会话底部」。anchorTurnID 记录"它发生在哪个 turn 之后"，
   * derive 据此把它插回原位（锚点 turn 已不存在时回退为沉底）。
   */
  readonly anchorTurnID?: number
}

/**
 * 单 chat 的全部消息状态 —— 单一事实源。
 *
 * I1（槽位唯一）：turns 是 ReadonlyMap —— key 唯一由 Map 语义保证，
 *   live/committed 并存（ghost 行）不可表示。
 * I3（活动唯一）：activeTurn 是唯一的"当前 turn"指针 —— 取代旧设计的
 *   4 个 ref guard（finalizedRef/phaseDoneRef/turnCommittedRef/
 *   finalizedTurnIDRef，共 70 处引用）。
 */
export interface ChatState {
  readonly chatID: string
  readonly turns: ReadonlyMap<TurnID, Turn>
  readonly legacy: readonly LegacyRow[]
  /** 无 turn 归属的**实时**消息（命令回复 `!cmd`/slash —— 后端命令分发不分配
   *  turn）：与 legacy 同为 turn-less 行，但渲染位置不同 —— legacy 是 DB 历史
   *  前缀（derive 里排在 turns 之前），standalone 是"刚刚发生"的独立回复，
   *  必须排在 turns 之后（底部，用户视角的最新消息）。混用 legacy 会让命令
   *  输出跑到会话顶部（用户仍会觉得"没有输出"）。 */
  readonly standalone: readonly LegacyRow[]
  /** 唯一 live turn 的指针（I3）；null = 无活动 turn。 */
  readonly activeTurn: TurnID | null
  readonly lastSeq: EventSeq | null
  /** session busy/idle（侧边栏指示 + idle 清壳）。 */
  readonly busy: boolean
  /** 待绑定的乐观 user 队列（turn_started 之前存在 —— 发送瞬间创建）。 */
  readonly pendingUsers: readonly UserRow[]
  /** 会话级 todos —— turn 结束（text/idle）后存活（E2E 语义："todos survive
   *  after turn completes / text event / session switch"）。progress 事件
   * （iteration/phase_done）携带 todos 时更新；hydration（active_progress，
   * 含 phase=done 快照）回填。渲染层（liveProgressFromState）统一读此处。 */
  readonly todos: readonly TodoItem[]
  /** 会话级 goal —— progress 事件（iteration/phase_done，后端 refreshStructuredTodos
   * 每 iteration 刷新 + set_goal_complete 工具完成后 emitGoalProgress 直发）携带时
   * 更新。GoalBanner 实时性的唯一来源（"agent set_goal_complete 后前端样式不
   * 更新"根因：TDSM 此前丢弃 goal 字段，banner 只靠 session 切换时的 get_goal RPC）。 */
  readonly goal: GoalInfo | null
  /** 排队中的消息（Staging Tray 数据源）。queue_state SSE 事件全量替换。 */
  readonly queue: readonly QueueItemPayload[]
  /** 会话 running（**服务端 reconcile 后的权威**，来自 session-tree/status 的
   *  REST 对账 + SSE session 事件；AgentPanel 每次变化都 dispatch
   *  `session_running`）。turn 的 live-ness 必须服从它 —— 不变量（用户
   *  2026-09-19）：「输入框是 cancel ⇒ 上面必须显示进行中信号」。coarse 的
   *  `session(idle)`（不带 turn 身份、可能是回放/迟到事件）在 running=true 时
   *  **不得**冻结运行中的 turn；running=false 时才允许冻结（内容保留）。 */
  readonly sessionRunning: boolean
  /** **会话重载信号**（单调计数器）—— 出现**无法追赶的 gap** 时自增。
   *
   *  判据（`reduce.ts` 的 `hasUnreachableGap`）：本地迭代与权威窗口合并后仍有洞，
   *  而该洞**落在权威窗口之外**（服务端历史按 turn 尾部有界 ⇒ 那段再也取不回来）。
   *  此时本地视图与权威之间永久断裂（线性一致性被破坏），**不拼合、不遮掩**，而是
   *  让面板**重新加载该会话**（丢弃本地带洞的窗口 + 权威重载 + loading 屏）。
   *
   *  计数器（而非 bool）：`AgentPanel` 按值变化触发一次；同一"缺口形状"只触发一次
   *  ⇒ 不可能造成重载循环（0 = 从未发生）。 */
  readonly gapReloadToken: number
  /** 当前"无法追赶的缺口形状"签名（'' = 无）。形状不变 ⇒ 不重复触发重载。 */
  readonly unreachableGapSig: string
  /**
   * SSE **增量路径**（`iteration` / `stream` case）发现的「迭代丢失洞」签名（'' = 无）。
   *
   * 判据：到达的迭代号没有接上已持有窗口（`evNumber > maxHeld + 1`）⇒ 中间迭代的
   * 完成 delta 已在链路上丢失。iterationHistory 是增量 feed，**没有任何后续事件会
   * 回头补洞**（progressStore canonical 注释："a reload is required to restore the
   * missing iterations"）—— 本字段就是那个"该 reload 了"的信号载体：跳变时若签名
   * 变化则 `gapReloadToken` 自增（面板 reset + 权威 reload 补洞）。
   *
   * 与 `unreachableGapSig` 的分工：那个判「reload **之后**仍修不好的洞」（洞在
   * 权威窗口之外）；本字段判「增量路径上**正在产生**的洞」——DB 里一切都在，只需
   * 触发一次 reload。同一签名只自增一次（防重载风暴）；AgentPanel 的 reset 会把
   * 本字段连同本地带洞窗口一起清零。
   */
  readonly lostIterGapSig: string
  /**
   * 「**live 明显领先于已持有窗口**」签名（'' = 无）—— 2026-10-15 用户 P0：
   * 「切回 iter 很多的会话，历史停在 1000，实际最新 2000；live 2000 渲染在 1000 之后；
   * 2000 结束后又只剩 1-1000」。
   *
   * 与 `lostIterGapSig` 的**关键差别**（前者为何抓不到本例）：那条只在**事件**带着
   * 跳跃的迭代号到达时才判出（`ev > maxHeld + 1`）。而本例的脱节是在**一次
   * hydration/合并内部**形成的 —— 权威快照/本地窗口各带一段，union 之后 turn 的
   * 迭代计数器已到 N、`iterations` 只到 M ≪ N，**没有任何事件会带出跳跃**
   * ⇒ 旧判据恒不触发 ⇒ 界面永久停在旧迭代（渲染层用 `lastIter` 合成在飞块 ⇒
   * "2000 显示在 1000 之后"；turn 一结束合成块消失 ⇒ "又只剩 1-1000"）。
   *
   * 判据：`live.iter > maxHeldIteration(live.iterations) + LIVE_AHEAD_TOLERANCE`
   * （容差覆盖"在飞迭代尚未落进数组"的正常语义：此刻 `iter === maxHeld + 1`）。
   * 处理 = 与「无法追赶的 gap」同一条出口（用户定向："要么 catch up gap 要么直接
   * 清除 memo 重新拉 api 加载会话"）：`gapReloadToken` 自增 ⇒ 面板 `markHistoryStale`
   * + reset + 权威 reload（DB 窗口 union 补洞）。同一形状只自增一次（去重锚定洞下界）。
   */
  readonly liveAheadGapSig: string
}

export function initialChatState(chatID: string): ChatState {
  return { chatID, turns: new Map(), legacy: [], standalone: [], activeTurn: null, lastSeq: null, busy: false, pendingUsers: [], todos: [], goal: null, queue: [], sessionRunning: false, gapReloadToken: 0, unreachableGapSig: '', lostIterGapSig: '', liveAheadGapSig: '' }
}

// ─── DomainEvent：闭合的事件联合（normalize 之后的纯世界） ────

/**
 * 规范化后的事件。全部数组字段非 null（Go nil slice → [] 在 normalize
 * 一次性完成 —— I6）。reducer 对其穷尽 switch。
 */
export type DomainEvent =
  | {
      /** 权威 idle（SSE `session(idle)` / `agent-idle` 事件；后端说这个会话没在跑）。
       *  **必须**清 `activeTurn`：`busyFallback = activeTurn !== null` 是 AgentPanel
       *  busy 三路 OR 之一，缺少权威清除路径时会**永久卡 busy**（用户 2026-09-18 P0：
       *  后端 idle、前端渲染成 busy，只能整页刷新恢复）。
       *  **不丢内容**：活跃 turn 转 frozen（与 cancel 的 freeze 同语义）。 */
      readonly type: 'session_idle'
    }
  | {
      /** 会话 running 状态（**服务端 reconcile 后的权威**：`currentSession.running`，
       *  来自 session-tree/status 的 REST 对账，而非单条 SSE 事件）。
       *
       *  不变量（用户 2026-09-19 点名）：「输入框是 cancel（busy）⇒ 上面渲染的内容
       *  必须能看到进行中信号」。busy 的三路 OR 之一就是 `currentSession.running`；
       *  而 turn 的 live 与否此前**只**由事件驱动 —— 一条迟到/误传/重放的
       *  `session(idle)`（不带 turn 身份、可能是回放窗口里的旧事件）就能把运行中的
       *  turn 冻结并清 activeTurn ⇒ 两侧权威分叉：输入框仍 cancel，列表却像 idle。
       *
       *  **结构性修复**：让 running 成为 turn live-ness 的权威 —— running=true 时，
       *  最新的**未 finalize** turn 必须回到 live（内容/迭代全保留，streaming=true
       *  ⇒ 渲染出进行中信号）。`via:'text'` 的 committed（后端已发最终回复）是
       *  权威结束信号，**绝不**复活（否则已结束的 turn 会变成 busy 幽灵）。 */
      readonly type: 'session_running'
      readonly running: boolean
    }
  | {
      readonly type: 'turn_started'
      readonly turnID: TurnID
      readonly requestID: string | null
      readonly trigger: 'user' | 'resume' | 'notification'
      /** turn_start.content —— notification trigger 携带通知内容（后端
       * TurnStartInfo{Trigger, Content, RequestID}）。弱网下 inject_user WS
       * 消息可能丢失，turn_started 是通知内容的唯一载体 —— 必须用它构造
       * user 行，否则只显示"思考中"看不到通知（用户报告）。 */
      readonly content: string | null
      /** Structured notification payload when trigger === 'notification'. */
      readonly notification?: NotificationEnvelope
    }
  | {
      /** Mid-turn system notification injected at an iteration boundary (phase == 'notification_injected'). */
      readonly type: 'notification_injected'
      readonly turnID: TurnID | null
      readonly seq: EventSeq | null
      readonly iteration: number
      readonly notification: NotificationEnvelope
    }
  | {
      readonly type: 'iteration'
      /** null = turn_id 缺失/为 0（后端某些路径 cfg.TurnID=0）→ reduce 回退
       *  activeTurn（与 stream 事件一致）。todos 是会话级状态，不因 turn 缺失
       *  而丢弃。 */
      readonly turnID: TurnID | null
      /** 后端 structuredProgress.Phase 的透传（'thinking' / 'tool_exec' /
       *  'compressing' / …）。LiveSnapshot.progressPhase 的写入源 —— M4 重构
       *  时丢失导致 phase='compressing' 的压缩提示永不渲染（本次修复）。
       *  可选：未携带（旧事件/mock）= undefined，reduce 保留 prev。 */
      readonly phase?: string
      /**
       * 后端 structuredProgress 的迭代号。**null = 事件未携带**（不是"迭代 1"）。
       * 旧实现 `iterNum(p.iteration ?? 1)` 把缺失号伪造成 1 ⇒ 无号事件会覆盖/合并
       * 第 1 迭代（迭代内容跳变/同号重复）。缺失必须保留 prev.iter 且不参与 gap 判据。
       */
      readonly iter: IterNum | null
      /** null = 事件未携带 seq（E2E mock 省略）—— I5 基准不推进（无重放检测）。 */
      readonly seq: EventSeq | null
      readonly content: string | undefined
      readonly reasoning: string | undefined
      readonly activeTools: readonly WebToolProgress[]
      readonly completedTools: readonly WebToolProgress[]
      /** 本事件携带的已完成迭代增量（dedup by iteration#）。 */
      readonly iterationsDelta: readonly WebIteration[]
      /** 本事件携带的压缩点快照（active_progress recovery / progress_structured）。 */
      readonly compactions?: readonly WebCompaction[]
      readonly todos: readonly TodoItem[] | undefined
      /** 会话级 goal 三态（xbotgh CR 🔴 清除链路）：GoalInfo = 状态更新；null = 显式清除
       * （后端 ClearGoal 推 {objective:"",status:"cleared"} 标记——nil Goal 经 omitempty 字段消失，与"未携带"不可区分）；
       * undefined/缺省 = 事件未携带（保持状态不覆盖）。 */
      readonly goal?: GoalInfo | null
      readonly subAgents: readonly WebSubAgentProgress[] | undefined
      /** Token 用量（ContextRing/会话上下文刷新用）。 */
      readonly tokenUsage: NonNullable<LiveSnapshot['tokenUsage']> | undefined
      /** 实时流式时序（iteration 事件携带 stream_stats：TTFT/tokens-per-sec）。 */
      readonly streamStats: NonNullable<LiveSnapshot['streamStats']> | undefined
      /** 实时 LLM API 重试状态（phase === 'retrying' 时携带）。 */
      readonly retry?: RetryStatusInfo | null
    }
  | {
      readonly type: 'stream'
      /** null = 事件未携带 turn_id（已知后端 gap）→ reduce 回退 activeTurn。 */
      readonly turnID: TurnID | null
      readonly seq: EventSeq | null
      /** 后端 stamp 的迭代号（getActiveIteration）。迭代前进时 reduce 用它
       *  清空旧 content/reasoning —— 否则迭代 N+1 的 stream 到达时，若
       *  content 尚未产出，迭代 N 的旧 content 残留到新迭代（"老 content
       *  到新迭代"竞态，用户报告）。 */
      readonly iteration: IterNum | null
      /** 全量累积文本（覆盖语义 —— 后端 delta_push 默认关闭）。 */
      readonly content: string | undefined
      /** 增量文本（delta_push 开启时追加到当前迭代 content）。 */
      readonly contentDelta?: string | undefined
      readonly reasoning: string | undefined
      /** 增量思考文本（delta_push 开启时追加到当前迭代 reasoning）。 */
      readonly reasoningDelta?: string | undefined
      readonly streamingTools: readonly WebToolProgress[] | undefined
      readonly genui: string | undefined
      /** 实时流式时序（stream_stats：tokens/sec / TTFT）。每个 stream SSE
       *  帧都携带，live 据此实时更新 tkps。 */
      readonly streamStats: NonNullable<LiveSnapshot['streamStats']> | undefined
    }
  | {
      readonly type: 'phase_done'
      /** null = turn_id 缺失/为 0 → reduce 回退 activeTurn。 */
      readonly turnID: TurnID | null
      /** null = 事件未携带 seq（E2E mock 省略）—— I5 基准不推进。 */
      readonly seq: EventSeq | null
      /** 后端 recordFinalIteration 补记的最后迭代（normalize 后无 null 数组）。 */
      readonly finalIteration: WebIteration | null
      readonly todos: readonly TodoItem[] | undefined
      /** 会话级 goal 三态：GoalInfo = 状态更新；null = 显式清除（后端 ClearGoal cleared 标记）；
       * undefined/缺省 = 事件未携带（保持状态不覆盖）。 */
      readonly goal?: GoalInfo | null
    }
  | {
      readonly type: 'text_final'
      readonly turnID: TurnID | null
      readonly content: NonEmptyS | null
      readonly progressHistory: readonly WebIteration[]
      readonly cancelled: boolean
      /**
       * 后端**显式标记**的命令回复（`metadata.command_reply`，见 `agent.markCommandReply`）：
       * 只有它代表「无 turn 的独立命令输出」⇒ 渲染为 `standalone` 独立行。
       * 其余 `turnID === null` 的 text（后端 gap / 重启恢复丢 turn_id 的普通回复）
       * 必须按 master 语义并入 `activeTurn`（CR 2026-09-21 P1-1）。
       */
      readonly commandReply?: boolean
    }
  | {
      /** 服务端实时广播的 turn 内上下文压缩边界事件（MsgTypeCompaction）。 */
      readonly type: 'turn_compacted'
      readonly seq: EventSeq | null
      readonly turnID: TurnID | null
      readonly compaction: WebCompaction
    }
  | {
      /** 会话级字段的**本地水合**（非 SSE）：AgentPanel 用 get_goal RPC 兜底读取
       *  目标（会话切换 / 重启后 lastProgressSnapshot 为空、快照不携带 goal 的场景）。
       *
       *  走状态机（而非组件内 shadow state）—— 会话级状态单一数据源：goal 的
       *  显示、收敛判断（usePendingEdit 的 before 比较）都只读 progressSnapshot。
       *  旧实现把 RPC 结果写进组件 `goalOverride`，形成"快照 + shadow"双源：
       *  快照显式清除（null）时 `snapshot.goal ?? shadow` 会静默回退到过期的
       *  shadow 值（banner 显示已删除的目标）。
       *
       *  三态与 iteration/phase_done 一致：undefined = 不改（本事件不携带该字段）。 */
      readonly type: 'session_fields'
      readonly todos?: readonly TodoItem[]
      readonly goal?: GoalInfo | null
    }
  | {
      readonly type: 'session'
      readonly busy: boolean
    }
  | {
      readonly type: 'history_replaced'
      readonly legacy: readonly LegacyRow[]
      readonly turns: readonly Turn[]
      /** 无 turn 的独立行（命令行 `!cmd` 的输入/输出 —— 落库行，display_only=1）：
       *  带 anchorTurnID，渲染时按锚点插回原位（与实时渲染同一条路径）。
       *  可选：唯一生产者 historyToReplaced 总会给；手写事件（测试/旧路径）可省略。 */
      readonly standalone?: readonly LegacyRow[]
      readonly active: { readonly turnID: TurnID; readonly snapshot: LiveSnapshot } | null
      readonly lastSeq: EventSeq | null
      /** 会话级 todos（active_progress 快照携带 —— 含 phase=done 的快照，
       *  turn 已结束但 todos 存活渲染）。 */
      readonly todos: readonly TodoItem[]
    }
  | {
      /**
       * 服务端**区域段 / 迭代详情**到达（`POST /api/regions`、`POST /api/iteration_detail`
       * 的响应归一）。两条端点**共用**本事件：
       *
       * - 区域段（/api/regions）：`iterations` = 更旧方向的整段（轻字段形态，段边界
       *   对齐展示区域 ⇒ 永不劈开工具组），`regionsBefore` = 仍剩更早区域数（必给，
       *   0 = 该 turn 到顶，分隔条消失）。
       * - 迭代详情（/api/iteration_detail）：`iterations` = 单个**完整**迭代（详情字段
       *   齐全，`toolsFolded=false`），`regionsBefore` **缺省 = 不变**（详情 hydrate
       *   不动区域计数、不动迭代号）。
       *
       * `iterations` 与本地 `mergeIterations` union 合并（同号：完整数据覆盖轻字段
       * 数据；轻字段**永不**覆盖已加载的完整数据）—— 迭代号不变、不产生新洞。
       * 与 `text_final` 的 committed 增量分支同族：不触碰 `activeTurn` / `lastSeq` /
       * `gapReloadToken`（区域段是「显式可取回窗口」，不是 gap）。
       */
      readonly type: 'iterations_loaded'
      /** 目标 turn。缺失/0 = 事件无归属 ⇒ reduce 回退 `activeTurn`（与 stream/iteration 一致）。 */
      readonly turnID: number
      readonly iterations: readonly WebIteration[]
      /** 缺省 = 不变（详情端点）；给定 = 权威覆盖区域计数（区域段端点）。 */
      readonly regionsBefore?: number
    }
  | {
      /** 乐观 user 创建（本地事件，非 SSE）。 */
      readonly type: 'user_sent'
      readonly row: UserRow
    }
  | {
      /** 后端 queue-admission 的 user 回声（带权威 turn_id，可能先于 turn_started）。 */
      readonly type: 'user_echo'
      readonly row: UserRow
    }
  | {
      /** REST 发送成功（ack）：清除 sending，回填服务端信息。dbID=0 表示
       *  未知（user 行 DB id 由 agent loop 持久化后才有，history reload 回填）。 */
      readonly type: 'user_ack'
      readonly requestID: string
      readonly dbID: number
      /** 服务端分配的 turn_id（排队消息为 0/缺失）。 */
      readonly turnHint?: number
      /** 消息入队（chat 忙，排队等待执行）。 */
      readonly queued?: boolean
      /** 后端判定这条消息是**命令**（`!cmd`/slash —— 没有 turn 生命周期，
       *  响应里 turn_id 缺省）。来自 REST 响应的**显式** `command` 标记
       *  （与后端 `isCommandMessage` 同一判据）—— 判别式绝不从「turn_id 缺失」
       *  推断（CR 2026-09-21 P1-1 的教训）。 */
      readonly command?: boolean
    }
  | {
      /** REST 发送失败：移除乐观行（对齐旧 removeById 语义）。 */
      readonly type: 'user_fail'
      readonly requestID: string
    }
  | {
      /** 排队消息快照（queue_state SSE 事件 → Staging Tray 数据源）。
       *  全量替换语义：后端推送整个队列状态，前端直接替换。 */
      readonly type: 'queue_state'
      readonly queue: readonly QueueItemPayload[]
    }
