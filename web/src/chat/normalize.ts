/**
 * ⛔ 迭代历史**不许在客户端截断**（用户 2026-09-21 定稿：「不能有任何 gap，任何 gap 都是
 * 破坏线性一致性」/「为什么我的 iter 还是缺」）。
 *
 * 服务端已不再按 turn 截断（BoundHistoryIterations / maxActiveSnapshotIterations 已删除）；
 * 客户端**也不许**再截一次 —— 两侧各截一次会让"本地窗口"与"权威窗口"不相邻 ⇒ 拼接出 gap ⇒
 * 渲染层只能在 gap 处截断（用户看到的历史停在旧位置 / 中间迭代不见），而且取不回来。
 *
 * 体积与渲染性能由**渲染层**解决（`TurnBody` 迭代级窗口化：只挂载视口附近的块 + contain，
 * 代价与迭代数解耦），不得丢数据。
 */

/**
 * normalize.ts — raw SSE/WS JSON → DomainEvent 的唯一入口（I6 保证点）。
 *
 * 职责（全项目唯一的 null/格式处理点）：
 *   - Go nil slice 序列化的 JSON null → []（Bug 4 根治：null.tools 进渲染层）
 *   - snake_case → 判别联合字段
 *   - 数值校验（turn_id/iteration/seq）
 *   - 非法事件 → null（调用方丢弃，状态机零污染）
 *
 * normalize 之后的世界里不存在 null 数组字段 —— 类型未声明 null 即不存在。
 * 渲染层与 reducer 永远不再做格式防御（也禁止 `as`，ESLint no-as）。
 */

import {
  isHiddenNotificationEnvelope,
  normalizeNotificationEnvelope,
  normalizeRetryStatus,
  normalizeWebCompactions,
  normalizeWebIteration,
  parseWebIterations,
} from '@/components/agent/normalize'
import {
  normalizeWebSubAgents,
  normalizeWebTools,
} from '@/components/agent/progressStore'
import type { GoalInfo, QueueItemPayload, TodoItem, WebIteration } from '@/types/shared'
import {
  eventSeq,
  iterNum,
  nonEmptyStr,
  turnID,
  type DomainEvent,
  type LiveSnapshot,
} from './types'

function asRecord(v: unknown): Record<string, unknown> | null {
  return v && typeof v === 'object' && !Array.isArray(v) ? (v as Record<string, unknown>) : null
}

function optStr(v: unknown): string | undefined {
  return typeof v === 'string' ? v : undefined
}

function optTurnID(v: unknown): number | null {
  return typeof v === 'number' && Number.isInteger(v) && v > 0 ? v : null
}

function optTodos(v: unknown): TodoItem[] | undefined {
  if (!Array.isArray(v)) return undefined
  return v.map((t) => {
    const r = asRecord(t)
    return {
      id: typeof r?.id === 'number' ? r.id : 0,
      text: typeof r?.text === 'string' ? r.text : '',
      // 新格式 status 必填；老数据兼容 done: true → "done"
      status: typeof r?.status === 'string' && r.status
        ? r.status
        : r?.done === true ? 'done' : 'pending',
    }
  })
}

/**
 * optGoal — progress 载荷的 goal 字段（protocol.ProgressEvent.Goal，engine 的
 * refreshStructuredTodos 每个 iteration 刷新 + set_goal_complete 工具完成后
 * emitGoalProgress 直发）。三态语义（xbotgh CR 🔴 goal 清除链路）：
 *  - undefined = "事件未携带 goal"（ProgressEvent.Goal 带 omitempty，字段整体消失）→ 保持状态不覆盖
 *  - null      = "显式清除标记"（后端 ClearGoal 推 {objective:"", status:"cleared"}——
 *               nil Goal 经 omitempty 序列化后字段消失，前端无法与"未携带"区分，因此用
 *               空 objective 的 cleared 标记表达"目标已删除"）→ 写入 s.goal = null
 *  - GoalInfo  = 目标状态（active/completed）→ 写入 s.goal
 * 目标是会话级状态，banner 靠它实时更新。
 */
function optGoal(v: unknown): GoalInfo | null | undefined {
  const r = asRecord(v)
  if (!r || typeof r.objective !== 'string') return undefined
  // 显式清除标记：ClearGoal 推送（objective:"" 的 cleared 状态）
  if (r.objective === '' || r.status === 'cleared') return null
  if (!r.objective) return undefined
  return {
    objective: r.objective,
    status: typeof r.status === 'string' && r.status ? r.status : 'active',
    summary: typeof r.summary === 'string' && r.summary ? r.summary : undefined,
  }
}

/**
 * extractEventChatID — 从一条 raw WS/SSE 消息提取其归属的 chat_id（单一来源）。
 *
 * chat_id 的位置因事件类型而异：
 *   - 顶层 `chat_id`（progress/stream/text/user_echo —— 后端构造 WSMessage 时
 *     设置顶层 ChatID）
 *   - 嵌套 `session.chat_id`（session 事件 —— 历史上 SendSessionState 只填
 *     Session 字段，顶层留空）
 *   - 嵌套 `progress.chat_id`（部分 progress 事件）
 *   - 全部缺省（queue_state 等控制消息）→ 返回 undefined（调用方按"无归属"
 *     处理 —— legacy 行为：不过滤，依赖路由层保证）
 *
 * ⚠️ 必须与 useProgressStream 的 matchesChatID 保持同一提取视图：同一 SSE
 * 连接上有两个 chat 过滤器（matchesChatID 守 useProgressStream/
 * useChatMessages；normalizeEvent 守 ChatStore）。历史 bug（2026-09 "cancel
 * 右边，左边立刻变 idle view"）：normalizeEvent 只查顶层，session 事件的
 * 嵌套 chat_id 被漏掉 —— user 级 fan-out（broadcastSessionStateToWebClients）
 * 把 session B 的 idle（seq=0）送达 session A 的连接 → A 的 ChatStore
 * reduce session case 冻结/删除 A 自己的 live turn。修复后两层都做三层提取。
 */
export function extractEventChatID(env: Record<string, unknown>): string | undefined {
  return (
    optStr(env.chat_id) ??
    optStr(asRecord(env.session)?.chat_id) ??
    optStr(asRecord(env.progress)?.chat_id)
  )
}

/**
 * normalizeEvent — 把一条 raw WS/SSE 消息规范化为 DomainEvent。
 * 返回 null 表示事件非法或不属于本 chat（调用方直接丢弃）。
 *
 * 支持的 raw type：
 *   progress_structured → turn_started / iteration / phase_done / stream（按 phase + 载荷分流）
 *   stream_content      → stream
 *   text                → text_final
 *   session             → session
 *   user_echo/inject_user → user_echo
 *
 * 返回【事件数组】：一条 progress_structured 可能同时携带结构化载荷与流式
 * 载荷（旧前端在同一 handler 里两者都处理 —— get_active_progress 合并
 * streamState 的快照就是 stream_content/genui_content 与 active_tools 并存）。
 * 此时产出 [stream, structured] 两个事件（stream 先应用）。null/空数组 = 丢弃。
 */
export function normalizeEvent(raw: unknown, chatID: string): readonly DomainEvent[] | null {
  const env = asRecord(raw)
  if (!env) return null

  // chat 过滤（ChatStore 的唯一会话边界）：消息归属的 chat_id 与本面板不符 →
  // 丢弃。user 级 fan-out 会把其他 session 的 session 事件送达本连接（侧边栏
  // 需要它们，ChatStore 不需要）。双剥 channel 前缀（本地可能带 "web:" 前缀
  // 而远端 bare，或反之 —— 两个方向都兼容）。无归属标识（undefined）→ 通过
  //（legacy 控制消息，路由层已保证送达目标）。
  const msgChat = extractEventChatID(env)
  if (msgChat && stripChannel(msgChat) !== stripChannel(chatID)) return null

  switch (typeof env.type === 'string' ? env.type : '') {
    case 'progress_structured':
      return normalizeProgress(env)
    case 'stream_content':
      return normalizeStream(env)
    case 'text':
      return normalizeText(env)
    case 'compaction':
      return normalizeCompaction(env)
    case 'session':
      return normalizeSession(env)
    case 'user_echo':
    case 'inject_user':
      return normalizeUserEcho(env)
    case 'queue_state': {
      const qs = asRecord(env.queue_state)
      const items = qs && Array.isArray(qs.items) ? qs.items as QueueItemPayload[] : []
      return [{ type: 'queue_state', queue: items }]
    }
    default:
      return null
  }
}

/** channel 前缀剥离（"web:chat-1" vs "chat-1" 兼容）。 */
// stripChannel 把会话 key 归一到「裸 chatID」，用于跨来源比较。
//
// ⛔ 2026-11-04 P0（用户实测：子代理窗口只有 user 消息，没有任何 streaming 进度，
// 主代理窗口正常）：子代理的进度事件里 `payload.ChatID` 是**逻辑地址**，形如
// `agent:web:web-4/court.shoufu:main`（后端 wireSubAgentProgress 的
// `agentProgressKey := "agent:" + key`）；而面板传进来的 progressChatID 是
// **物理会话 key** `web:web-4/court.shoufu:main`。
// 旧实现只剥**一层**前缀 ⇒ 前者得 `web:web-4/court.shoufu:main`、后者得
// `web-4/court.shoufu:main` ⇒ 永远不等 ⇒ normalizeEvent 在 chat 过滤处
// `return null`，把子代理的**全部**进度事件静默丢掉（SSE 明明收到了）。
// 修法：先反复剥 `agent:`（虚拟通道前缀），再按原规则剥一层物理前缀。
function stripChannel(chatID: string): string {
  let s = chatID.trim()
  // "agent:" 是逻辑包装，可能套在物理前缀外面（甚至多层，防御性处理）。
  while (s.startsWith('agent:')) s = s.slice('agent:'.length)
  const i = s.indexOf(':')
  return i >= 0 ? s.slice(i + 1) : s
}

// ─── progress_structured → turn_started / iteration / phase_done / stream ──

/** progress 载荷是否携带流式字段（stream/genui/streamingTools）。 */
function hasStreamPayload(p: Record<string, unknown>): boolean {
  return (
    p.stream_content !== undefined ||
    p.stream_delta !== undefined ||
    p.reasoning_stream_content !== undefined ||
    p.reasoning_stream_delta !== undefined ||
    p.genui_content !== undefined ||
    p.streaming_tools !== undefined
  )
}

/** 从 progress 载荷构造 stream 事件。 */
function streamEventFrom(
  p: Record<string, unknown>,
  turn: number | null,
  seq: ReturnType<typeof eventSeq> | null,
): DomainEvent {
  return {
    type: 'stream',
    turnID: turn !== null ? turnID(turn) : null,
    seq,
    iteration: typeof p.iteration === 'number' && p.iteration >= 1 ? iterNum(p.iteration) : null,
    content: optStr(p.stream_content),
    contentDelta: optStr(p.stream_delta),
    reasoning: optStr(p.reasoning_stream_content),
    reasoningDelta: optStr(p.reasoning_stream_delta),
    streamingTools: Array.isArray(p.streaming_tools)
      ? normalizeWebTools(p.streaming_tools)
      : undefined,
    genui: optStr(p.genui_content),
    streamStats: parseStreamStats(p),
  }
}

/** 从 progress 载荷解析 stream_stats（tokens/sec / TTFT）。 */
function parseStreamStats(
  p: Record<string, unknown>,
): NonNullable<LiveSnapshot['streamStats']> | undefined {
  const rawSS = asRecord(p.stream_stats)
  if (!rawSS) return undefined
  const tokensPerSec = typeof rawSS.tokens_per_sec === 'number' ? rawSS.tokens_per_sec : 0
  const ttftMs = typeof rawSS.ttft_ms === 'number' ? rawSS.ttft_ms : 0
  // 完全无数据（后端未带 stream_stats 或全零）→ undefined，不覆盖 live。
  if (tokensPerSec <= 0 && ttftMs <= 0) return undefined
  return {
    ttftMs,
    tpotMs: typeof rawSS.tpot_ms === 'number' ? rawSS.tpot_ms : 0,
    tokensPerSec,
    totalMs: typeof rawSS.total_ms === 'number' ? rawSS.total_ms : 0,
    chunks: typeof rawSS.chunks === 'number' ? rawSS.chunks : 0,
  }
}

function normalizeProgress(env: Record<string, unknown>): readonly DomainEvent[] | null {
  const p = asRecord(env.progress)
  if (!p) return null

  const turn = optTurnID(p.turn_id)
  const phase = typeof p.phase === 'string' ? p.phase : ''
  const seq = typeof p.seq === 'number' ? eventSeq(p.seq) : null
  const streamPayload = hasStreamPayload(p)

  // ── turn_started ──
  if (phase === 'turn_started') {
    if (!turn) return null
    const ts = asRecord(p.turn_start)
    const rawTrigger = optStr(ts?.trigger)
    const trigger: 'user' | 'resume' | 'notification' =
      rawTrigger === 'resume' ? 'resume' : rawTrigger === 'notification' ? 'notification' : 'user'
    const notification = normalizeNotificationEnvelope(ts?.notification)
    return [{
      type: 'turn_started',
      turnID: turnID(turn),
      requestID: optStr(ts?.request_id) ?? null,
      trigger,
      content: optStr(ts?.content) ?? null,
      notification,
    }]
  }

  // ── notification_injected (mid-turn inline system event) ──
  if (phase === 'notification_injected') {
    const ni = asRecord(p.notification_injected)
    const notification = normalizeNotificationEnvelope(ni?.notification)
    if (!notification || isHiddenNotificationEnvelope(notification)) return null
    const iteration =
      typeof ni?.iteration === 'number' && Number.isInteger(ni.iteration) && ni.iteration > 0
        ? ni.iteration
        : typeof p.iteration === 'number' && Number.isInteger(p.iteration) && p.iteration > 0
          ? p.iteration
          : 1
    return [{
      type: 'notification_injected',
      turnID: turn !== null ? turnID(turn) : null,
      seq,
      iteration,
      notification,
    }]
  }

  // ── 纯流式帧（打字机/genui 流）──
  // ⚠️ Web channel 把【所有】ProgressEvent 转发为 type='progress_structured'
  // （旧 useProgressStream 注释："the Web channel forwards ALL ProgressEvents
  // as type=progress_structured, including stream callbacks"）—— 不存在独立的
  // 'stream_content' 消息类型！打字机帧 = progress_structured + phase='' +
  // stream_content/reasoning_stream_content/genui_content 字段。必须在
  // iteration fallback 之前分流：否则被误判为 iteration 事件，流式字段被完全
  // 忽略 → 打字机死掉 / GenUI 流式预览不渲染（E2E genui-render 复现）。
  if (phase === '' && streamPayload) {
    return [streamEventFrom(p, turn, seq)]
  }

  // ── phase_done（PhaseDone：turn 结束，text/cancel ack 随后到） ──
  if (phase === 'done') {
    // seq 缺失（E2E mock 省略）宽容：事件照常产出（reduce 的 I5 对 null seq
    // 不推进基准）。真实后端 ProgressEvent 总带 seq。
    // turn 缺失（turn_id=0）也照常产出 —— todos 是会话级状态，不因 turn 缺失
    // 而丢弃（turnID 置 null，reduce 回退 activeTurn）。
    // 后端 recordFinalIteration attach 的最后迭代快照（可能 null/缺失）。
    const rawHist = Array.isArray(p.iteration_history) ? p.iteration_history : []
    const normalized = dedupeIterationsByNumber(
      rawHist.map(normalizeWebIteration).filter((x): x is NonNullable<typeof x> => x !== null),
    )
    const finalIteration = normalized.length > 0 ? normalized[normalized.length - 1] : null
    const done: DomainEvent = {
      type: 'phase_done',
      turnID: turn !== null ? turnID(turn) : null,
      seq,
      finalIteration,
      todos: optTodos(p.todos),
      goal: optGoal(p.goal),
    }
    // 快照合并场景：done + 流式载荷并存 → stream 先应用（收尾定格流式文本）。
    return streamPayload ? [streamEventFrom(p, turn, seq), done] : [done]
  }

  // ── iteration（普通结构化事件：thinking / tool_exec / …） ──
  // seq 缺失（E2E mock 省略）宽容：事件照常产出（reduce 的 I5 对 null seq
  // 不推进基准 —— `ev.seq <= s.lastSeq` 对 null 恒 false，不误杀）。
  // turn 缺失（turn_id=0）也照常产出 —— todos 是会话级，不因 turn 缺失丢弃。
  const rawDelta = Array.isArray(p.iteration_history) ? p.iteration_history : []
  // token_usage（ContextRing/会话上下文刷新）。
  const rawTU = asRecord(p.token_usage)
  const tokenUsage =
    rawTU && typeof rawTU.prompt_tokens === 'number'
      ? {
          promptTokens: rawTU.prompt_tokens,
          completionTokens: typeof rawTU.completion_tokens === 'number' ? rawTU.completion_tokens : 0,
          totalTokens: typeof rawTU.total_tokens === 'number' ? rawTU.total_tokens : 0,
        }
      : undefined
  // stream_stats（实时流式时序：TTFT/tokens-per-sec）—— iteration 事件携带，
  // reduce 写入 live，liveProgressFromState 输出到 ProgressSnapshot.streamStats。
  const rawSS = asRecord(p.stream_stats)
  const streamStats =
    rawSS && (typeof rawSS.tokens_per_sec === 'number' || typeof rawSS.ttft_ms === 'number')
      ? {
          ttftMs: typeof rawSS.ttft_ms === 'number' ? rawSS.ttft_ms : 0,
          tpotMs: typeof rawSS.tpot_ms === 'number' ? rawSS.tpot_ms : 0,
          tokensPerSec: typeof rawSS.tokens_per_sec === 'number' ? rawSS.tokens_per_sec : 0,
          totalMs: typeof rawSS.total_ms === 'number' ? rawSS.total_ms : 0,
          chunks: typeof rawSS.chunks === 'number' ? rawSS.chunks : 0,
        }
      : undefined
  const iter: DomainEvent = {
    type: 'iteration',
    turnID: turn !== null ? turnID(turn) : null,
    phase: optStr(p.phase),
    // ⛔ 缺失 ≠ 迭代 1（伪造 1 会覆盖第 1 迭代）；null ⇒ reducer 保留 prev.iter。
    iter: typeof p.iteration === 'number' && p.iteration >= 1 ? iterNum(p.iteration) : null,
    seq,
    content: optStr(p.content),
    reasoning: optStr(p.reasoning),
    // Go nil slice → JSON null → []（I6：normalize 之后无 null 数组）
    activeTools: normalizeWebTools(Array.isArray(p.active_tools) ? p.active_tools : []),
    completedTools: normalizeWebTools(Array.isArray(p.completed_tools) ? p.completed_tools : []),
    iterationsDelta: dedupeIterationsByNumber(
      rawDelta.map(normalizeWebIteration).filter((x): x is NonNullable<typeof x> => x !== null),
    ),
    compactions: Array.isArray(p.compactions) ? normalizeWebCompactions(p.compactions) : undefined,
    todos: optTodos(p.todos),
    goal: optGoal(p.goal),
    subAgents: Array.isArray(p.sub_agents)
      ? normalizeWebSubAgents(p.sub_agents as unknown[])
      : undefined,
    tokenUsage,
    streamStats,
    retry: normalizeRetryStatus(p.retry),
  }
  // 快照合并场景（get_active_progress mergeStreamState）：结构化 + 流式载荷
  // 并存 → [stream, iteration]（stream 先应用；iteration 的 content 存在时
  // 覆盖 stream 文本 —— 旧 DUPLICATE PREVENTION 语义）。
  return streamPayload ? [streamEventFrom(p, turn, seq), iter] : [iter]
}

// ─── compaction → turn_compacted ──

function normalizeCompaction(env: Record<string, unknown>): readonly DomainEvent[] | null {
  const c = asRecord(env.compaction)
  if (!c || typeof c.after_iteration !== 'number' || !Number.isFinite(c.after_iteration)) return null
  const turn = optTurnID(c.turn_id ?? env.turn_id)
  const seq = typeof env.seq === 'number' ? eventSeq(env.seq) : null
  const rawTs =
    typeof c.timestamp === 'number' && Number.isFinite(c.timestamp) && c.timestamp > 0
      ? c.timestamp
      : typeof env.ts === 'number' && Number.isFinite(env.ts) && env.ts > 0
        ? env.ts
        : 0
  const timestamp = rawTs > 0 ? new Date(rawTs < 1e12 ? rawTs * 1000 : rawTs).toISOString() : undefined
  return [
    {
      type: 'turn_compacted',
      seq,
      turnID: turn !== null ? turnID(turn) : null,
      compaction: {
        afterIteration: c.after_iteration,
        content: optStr(c.content),
        timestamp,
      },
    },
  ]
}

// ─── stream_content → stream ──

function normalizeStream(env: Record<string, unknown>): readonly DomainEvent[] | null {
  const p = asRecord(env.progress)
  if (!p) return null
  // turn_id 缺失（已知后端 gap：部分 stream 事件无 turn_id）不丢弃 ——
  // 透传 null，reduce 回退 activeTurn。旧前端对 stream 事件同样无 turn_id
  // 要求（打字机依赖此宽容性）。
  const turn = optTurnID(p.turn_id)
  return [
    {
      type: 'stream',
      turnID: turn !== null ? turnID(turn) : null,
      seq: typeof p.seq === 'number' ? eventSeq(p.seq) : null,
      iteration: typeof p.iteration === 'number' && p.iteration >= 1 ? iterNum(p.iteration) : null,
      content: optStr(p.stream_content),
      contentDelta: optStr(p.stream_delta),
      reasoning: optStr(p.reasoning_stream_content),
      reasoningDelta: optStr(p.reasoning_stream_delta),
      streamingTools: Array.isArray(p.streaming_tools)
        ? normalizeWebTools(p.streaming_tools)
        : undefined,
      genui: optStr(p.genui_content),
      streamStats: parseStreamStats(p),
    },
  ]
}

// ─── text → text_final ──

function normalizeText(env: Record<string, unknown>): readonly DomainEvent[] | null {
  // turn_id 的两处来源：顶层（WSMessage.TurnID，omitempty —— 0 时缺省）与
  // metadata.turn_id（sendMessage 给最终回复显式带上的权威值）。命令回复
  // （`!cmd` / slash）**两处都没有** —— 那是"无 turn"的唯一合法形态
  // （reduce 把它渲染为 legacy 独立行）。
  const meta = asRecord(env.metadata)
  const metaTurn = optTurnID(meta?.turn_id)
  const turn = optTurnID(env.turn_id) ?? metaTurn
  // 后端 `markCommandReply` / `sendCommandReply` 显式打标（字符串 'true'，兼容布尔值）——
  // **只有**它代表「无 turn 的独立命令回复」（CR 2026-09-21 P1-1）。
  const commandReply = meta?.command_reply === 'true' || meta?.command_reply === true
  const content = typeof env.content === 'string' ? env.content : ''
  const progressHistory = parseWebIterations(optStr(env.progress_history))
  return [
    {
      type: 'text_final',
      commandReply,
      turnID: turn !== null ? turnID(turn) : null,
      content: nonEmptyStr(content),
      progressHistory,
      cancelled: env.cancelled === true,
    },
  ]
}

// ─── session → session ──

function normalizeSession(env: Record<string, unknown>): readonly DomainEvent[] | null {
  const s = asRecord(env.session)
  const action = optStr(s?.action)
  if (action !== 'busy' && action !== 'idle') return null
  return [{ type: 'session', busy: action === 'busy' }]
}

// ─── user_echo / inject_user → user_echo ──

// F#9：同毫秒两条 echo（后端连续注入）→ Date.now() 相同 → id 碰撞 →
// React key 重复 + TanStack Virtual 高度测量串行。echoSeq 单调后缀保证唯一
//（与 useChatMessages.ts 乐观行 id 的既有模式一致）。
let echoSeq = 0

function normalizeUserEcho(env: Record<string, unknown>): readonly DomainEvent[] | null {
  // F#10：nonEmptyStr smart constructor 直接产出 NonEmptyS（原 gate +
  // `as never` 绕过 branded 类型 —— no-as 规则）。'' → null（非法，丢弃）。
  const content = nonEmptyStr(typeof env.content === 'string' ? env.content : '')
  if (content === null) return null
  const turn = optTurnID(env.turn_id)
  // ⚠️ requestID 字段兼容（双 user 行 + 双思考中根因）：后端 web_inbound.go
  // 把 requestID 序列化到 WSMessage.ID（json:"id"），不带 request_id 字段。
  // 旧代码只读 env.request_id → 永远 null → reduce 的幂等检查全部跳过 →
  // echo 无条件追加进 pendingUsers → 同一 user 在 turns[].user 和 pending
  // 各一份（双 user 行；第二个"思考中"是底部 busy placeholder，px-3 缩进
  // 多空格 —— 用户报告）。大部分时候 useChatMessages 的 echo 处理（读 msg.id，
  // 字段正确）触发 history_replaced → step5 按 turnHint 清理兜底；但 REST ack
  // 先到把 MessageStore 行标 persisted 时该兜底跳过 → 偶发双行。requestID
  // 正确解析后幂等在 reduce 层结构生效，不依赖任何兜底。
  const requestID = optStr(env.request_id) ?? optStr(env.id) ?? null
  const notification = normalizeNotificationEnvelope(env.notification)
  return [{
    type: 'user_echo',
    row: {
      id: `echo-${turn ?? 'x'}-${Date.now()}-${echoSeq++}`,
      content,
      timestamp: new Date().toISOString(),
      isNotification: env.is_notification === true || notification !== undefined,
      notification,
      queued: false,
      sending: false,
      requestID,
      turnHint: turn ?? undefined,
      dbID: undefined,
    },
  },
  ]
}

// ─── 本地事件构造器（非 SSE —— UI 侧直接构造已规范化的 DomainEvent） ──
// F#8：userSentEvent/historyReplacedEvent 已删除 —— grep 全项目零引用
//（useAgentChatState 直接内联构造 DomainEvent，不经过这两个包装）。

/**
 * 按 iteration 号去重（**渲染层防线**）。
 *
 * 场景（用户 2026-09-17）：等待用户回答（WaitingUser）期间，同一个 turn 的
 * assistant 会同时存在「committed 占位行（正文空、迭代来自 iteration_history）」
 * 与「live（流式/进行中迭代）」两种表示，刷新后两路都可能喂进渲染层 ⇒
 * 判据只用 **O(1) 的非空性 + 完整度**，⛔ 不做全文字符串比较：
 *   · 有正文/思考的一条**永不**被同号空壳覆盖；
 *   · 两条都有或都没有正文 ⇒ 后者胜（事件内后者 = 更晚到达的增量）；
 *   · 完整字段（`toolsFolded !== true`）不被轻字段覆盖。
 */
export function dedupeIterationsByNumber(iters: readonly WebIteration[]): WebIteration[] {
  if (iters.length <= 1) return iters as WebIteration[]
  const byNum = new Map<number, WebIteration>()
  for (const it of iters) {
    const prev = byNum.get(it.iteration)
    if (!prev) {
      byNum.set(it.iteration, it)
      continue
    }
    const prevFolded = prev.toolsFolded === true
    const curFolded = it.toolsFolded === true
    const prevHas = (prev.content ?? '').length > 0 || (prev.reasoning ?? '').length > 0
    const curHas = (it.content ?? '').length > 0 || (it.reasoning ?? '').length > 0
    if (curHas && !prevHas) {
      byNum.set(it.iteration, it)
      continue
    }
    if (!curHas && prevHas) {
      continue
    }
    if (prevFolded && !curFolded) {
      byNum.set(it.iteration, it)
    } else if (!prevFolded && curFolded) {
      // keep prev
    } else {
      byNum.set(it.iteration, it)
    }
  }
  return [...byNum.values()].sort((a, b) => a.iteration - b.iteration)
}
