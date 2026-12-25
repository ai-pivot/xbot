/**
 * integrate.ts — 新状态机 ↔ 现有渲染组件的适配层（M4 切换的唯一边界）。
 *
 * 职责：
 *   - historyToReplaced：useChatMessages 的 DB 历史（ChatMessage[]）→ history_replaced
 *   - rowsToChatMessages：deriveRows 的 Row[] → ChatMessage[]（MessageList 现有 props）
 *   - liveProgressFromState：ChatState → ProgressSnapshot 兼容对象（liveProgress prop）
 *
 * 这是 Row 判别联合 → ChatMessage 的受控映射（纯函数）：live/frozen 行
 * isPartial=true（MessageList 的 V5/V8 语义），committed isPartial=false。
 * 旧三文件删除后此文件是唯一保留的形状转换点。
 */

import {
  historyProgressToLive,
  normalizeWebIteration,
} from '@/components/agent/normalize'
import {
  EMPTY_PROGRESS_SNAPSHOT,
  type ChatMessage,
  type ProgressSnapshot,
  type TodoItem,
  type WebCompaction,
  type WebIteration,
  type WebSubAgentProgress,
  type WebToolProgress,
} from '@/types/shared'
import { commitViaFold, commitViaText, iterNum, nonEmptyArr, nonEmptyStr, turnID as mkTurnID, type ChatState, type DomainEvent, type LegacyRow, type LiveSnapshot, type Turn } from './types'
import type { Row } from './derive'

// ─── history → history_replaced ───────────────────────────────

/** 压缩标记行（`[Compacted context]\n\n<summary>`）—— 见 agent/compress.go。 */
function isCompactMarkerRow(m: Pick<ChatMessage, 'role' | 'content'>): boolean {
  return m.role === 'user' && m.content.trimStart().startsWith('[Compacted context]')
}

export function historyToReplaced(
  messages: readonly ChatMessage[],
  initialProgress: unknown,
): DomainEvent {
  const legacy: LegacyRow[] = []
  // 命令行（`!cmd`）落库行（standalone + 锚点）—— 见 HistoryRecordCommand。
  const standalone: LegacyRow[] = []
  const byTurn = new Map<number, { user: ChatMessage | null; assistants: ChatMessage[] }>()
  // 「走到这一行时已知的最新 turn」—— 压缩标记回落为 standalone 时的锚点。
  let seenTurnID = 0

  for (const m of messages) {
    if (m.role === 'system') continue
    // ⚠️ useChatMessages 的 store（旧 MessageStore）仍在运行 —— 它往 messages
    // 数组里写乐观行/echo 行/patchUser 行。这些行与状态机的 pendingUsers/
    // turns.user 重复（双渲染根因）。过滤策略：
    // - 无 dbID 的行（乐观/echo 副本）一律跳过 —— 渲染源是状态机
    // - 有 dbID 的行（DB 权威历史）放行进 turns/legacy
    if (m.dbID === undefined) continue
    if (m.standalone === true) {
      // 命令行（`!cmd` / slash）落库行：**无 turn 的独立行** ⇒ 进 standalone 段并带
      // 时间锚点（后端转换时按行序算出）—— 与实时渲染同一条路径：turnID 保持 0，
      // sortTurnKey 按 anchor+0.5 插回原位；锚点无效则沉底（绝不排到列表顶部）。
      // 压缩标记的 standalone 回落形态也走这里（后端给的 AnchorTurnID 权威——
      // 绝不覆盖成前端自己推的 seenTurnID）。
      const anchor = m.anchorTurnID ?? 0
      if (anchor > seenTurnID) seenTurnID = anchor
      standalone.push({
        id: m.id,
        role: m.role === 'user' ? 'user' : 'assistant',
        content: m.content,
        iterations: m.iterations,
        iterationsTruncated: m.iterationsTruncated ?? 0,
        timestamp: m.timestamp,
        dbID: m.dbID,
        isNotification: m.isNotification === true || m.notification !== undefined,
        notification: m.notification,
        standalone: true,
        anchorTurnID: anchor,
      })
      continue
    }
    // ⛔ 域不变量（P0 2026-09-26）：压缩标记（`[Compacted context]`）**永远不是
    // 某个 turn 的 user 消息** —— 若让它进入下面的 turn user 槽位，「每 turn 只取
    // 第一条 user」会让它（id 更小、先到）顶掉用户真实消息。
    // 新后端把它作为 turn 的 `compactions` 下发（走上面的 compactions 通道）；
    // 但**旧后端 / 存量数据**仍可能把它绑到后续 turn（deriveTurnIDs 的历史 bug），
    // 部署也存在前/后端不同步的窗口 ⇒ 这里兜住：路由到 standalone 段
    // （锚点 = 走到它时已知的最新 turn）。
    if (isCompactMarkerRow(m)) {
      standalone.push({
        id: m.id,
        role: 'user',
        content: m.content,
        iterations: [],
        iterationsTruncated: 0,
        timestamp: m.timestamp,
        dbID: m.dbID,
        standalone: true,
        anchorTurnID: seenTurnID,
      })
      continue
    }
    if (!m.turnID || m.turnID <= 0) {
      legacy.push({
        id: m.id,
        role: m.role === 'user' ? 'user' : 'assistant',
        content: m.content,
        iterations: m.iterations,
        iterationsTruncated: m.iterationsTruncated ?? 0,
        timestamp: m.timestamp,
        dbID: m.dbID,
        isNotification: m.isNotification === true || m.notification !== undefined,
        notification: m.notification,
      })
      continue
    }
    if (m.turnID > seenTurnID) seenTurnID = m.turnID
    let slot = byTurn.get(m.turnID)
    if (!slot) {
      slot = { user: null, assistants: [] }
      byTurn.set(m.turnID, slot)
    }
    if (m.role === 'user' && !slot.user) slot.user = m
    else if (m.role === 'assistant') slot.assistants.push(m)
  }

  const turns: Turn[] = []
  for (const [tid, slot] of byTurn) {
    const id = mkTurnID(tid)
    const user = slot.user
      ? {
          id: slot.user.id,
          content: nonEmptyStr(slot.user.content) ?? ('' as never),
          timestamp: slot.user.timestamp,
          isNotification: slot.user.isNotification === true || slot.user.notification !== undefined,
          notification: slot.user.notification,
          queued: false,
          sending: false,
          requestID: slot.user.requestID ?? null,
          turnHint: undefined,
          dbID: slot.user.dbID,
        }
      : null
    // 多个 assistant 行（异常历史）合并：iterations 连接，content 取最后非空。
    const iterations = slot.assistants.flatMap((a) => a.iterations ?? [])
    const lastContent = [...slot.assistants].reverse().find((a) => a.content !== '')?.content ?? ''
    // turn 内的压缩点（迭代之间内联渲染）；无则 undefined（不留空数组引用）。
    const compactionsRaw = slot.assistants.flatMap((a) => a.compactions ?? [])
    const compactions = compactionsRaw.length > 0 ? compactionsRaw : undefined
    // 后端按 turn 尾部截断迭代（历史响应有界化）⇒ 丢弃数量必须透传到渲染层，
    // 由 AssistantMessage 显示「更早的 N 个迭代」，绝不静默缺块。
    const itsTruncated = slot.assistants.reduce((n, a) => n + (a.iterationsTruncated ?? 0), 0)
    // 该 turn 更早未下发的展示区域数（`regions_before`）—— 取 **max** 而非 sum：
    // 它是**turn 级**权威计数，一个 turn 的多个 assistant 行（异常历史/压缩快照）
    // 各自携带同一个 turn 级数字，相加会翻倍（服务端每个 turn 只算一次区域数）。
    const regionsBeforeRaw = slot.assistants.reduce((n, a) => Math.max(n, a.regionsBefore ?? 0), 0)
    const regionsBefore = regionsBeforeRaw > 0 ? regionsBeforeRaw : undefined
    const changedFiles = slot.assistants.find((a) => a.changedFiles && a.changedFiles.length > 0)?.changedFiles
    const artifacts = slot.assistants.find((a) => a.artifacts && a.artifacts.length > 0)?.artifacts
    const assistantDBID = slot.assistants.reduce((mx, a) => (a.dbID && a.dbID > mx ? a.dbID : mx), 0) || undefined
    const nonEmptyIts = nonEmptyArr(iterations)
    const payload =
      nonEmptyIts !== null
        ? commitViaFold(nonEmptyIts, lastContent, itsTruncated, compactions, regionsBefore, changedFiles, assistantDBID, artifacts)
        : nonEmptyStr(lastContent) !== null
          ? commitViaText(nonEmptyStr(lastContent)!, [], compactions, regionsBefore, changedFiles, assistantDBID, artifacts)
          : null
    turns.push({
      id,
      user,
      phase: payload
        ? { kind: 'committed', payload }
        : // 无产出 assistant 行：frozen 空壳（derive 跳过渲染，user 行保留）。
          { kind: 'frozen', data: { ...EMPTY_SNAPSHOT } },
      requestID: user?.requestID ?? null,
    })
  }

  // active：DB 权威的 in-flight turn（刷新恢复 live）。
  // ⚠️ phase=done 的快照不恢复 —— turn 已结束（text/idle 兜底会收尾，
  // 或 DB 行已 commit）；恢复成 live 会让后续事件错挂（切回会话后
  // "看不到新进度"的帮凶之一）。
  let active: { turnID: ReturnType<typeof mkTurnID>; snapshot: LiveSnapshot } | null = null
  const hpRaw = initialProgress as { turn_id?: number; phase?: string; iteration?: number; stream_content?: string; content?: string; reasoning_stream_content?: string; iteration_history?: unknown[]; active_tools?: unknown[]; streaming?: boolean; todos?: unknown } | null
  // ⛔ 快照迭代**不截断**（用户 2026-09-21：「不能有任何 gap，任何 gap 都是破坏线性一致性」）。
  // 见 normalize.ts 顶部说明：两侧各截一次 ⇒ 两个不相邻窗口 ⇒ 拼接出 gap ⇒ 渲染只能在 gap
  // 处截断（"历史停在旧位置 / 中间迭代不见"），而且取不回来。体积/渲染性能归渲染层，不丢数据。
  const hp = hpRaw
  if (
    hp &&
    typeof hp.turn_id === 'number' &&
    hp.turn_id > 0 &&
    hp.phase !== 'done' &&
    hp.phase !== 'frozen'
  ) {
    const live = historyProgressToLive(hp as never)
    active = { turnID: mkTurnID(hp.turn_id), snapshot: snapshotToLive(live) }
  }
  // 会话级 todos：快照（含 phase=done）携带的 todos 必须提取 —— turn 已结束
  // 但 todos 存活渲染（E2E："todos survive after turn completes / session
  // switch"；active 分支排除 done 会让 todos 随之丢失 —— 14 个 E2E 失败的
  // 共同根因之一）。
  const snapshotTodos: TodoItem[] = Array.isArray(hp?.todos)
    ? (hp.todos as { id?: unknown; text?: unknown; done?: unknown; status?: unknown }[]).map((t) => ({
        id: typeof t.id === 'number' ? t.id : 0,
        text: typeof t.text === 'string' ? t.text : '',
        // 新格式优先；老数据兼容 done: true → "done"
        status: typeof t.status === 'string' && t.status
          ? t.status
          : t.done === true ? 'done' : 'pending',
      }))
    : []

  return { type: 'history_replaced', legacy, turns, standalone, active, lastSeq: null, todos: snapshotTodos }
}

function snapshotToLive(live: ProgressSnapshot): LiveSnapshot {
  return {
    iter: iterNum(Math.max(1, live.iteration || live.lastIter || 1)),
    streaming: live.streaming,
    progressPhase: live.phase || (live.streaming ? 'thinking' : 'tool_exec'),
    content: live.streamContent || live.content || '',
    reasoning: live.reasoningStreamContent || '',
    iterations: live.iterationHistory ?? [],
    compactions: live.compactions,
    retry: live.retry ?? null,
    // busy 快照折叠视图的区域窗口声明（live 闭环）—— live/frozen 行顶部的
    // 「更早区域」分隔条数据源（与 committed 的 payload.regionsBefore 同语义）。
    regionsBefore: live.iterationRegionsBefore,
    activeTools: live.activeTools ?? [],
    streamingTools: live.streamingTools ?? [],
    genui: live.genuiContent ?? '',
    subAgents: live.subAgents ?? [],
    todos: live.todos ?? [],
    tokenUsage: live.tokenUsage ?? null,
    streamStats: live.streamStats ?? null,
  }
}

const EMPTY_SNAPSHOT: LiveSnapshot = {
  iter: iterNum(1),
  streaming: false,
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
}

// ─── rows → ChatMessage[]（渲染数据源） ────────────────────────

/**
 * Row → ChatMessage 的**对象恒等 memo**（长 turn 卡顿回归的根因修复）。
 *
 * PERF 不变量：Row 引用不变 ⇒ 输出 ChatMessage 必须恒等。
 * MessageList 的 `MessageItem`（memo）以 `message` 引用为边界；每帧新建对象会让
 * **全部可见行**逐帧重渲染 —— 而每个 assistant 行内部又是该 turn 的整棵迭代树，
 * 于是流式帧代价重新变成 O(turn 迭代数)。旧 MessageStore.toRows() 对未变更行
 * 直接 `rows.push(slot.assistant)`（对象恒等），本 memo 是新状态机管线上的等价保证。
 *
 * ⚠️ 配套契约：派生出的 ChatMessage 视为**只读**（渲染层不得就地 mutate）——
 * bindTurnIDs/orderMessageRows 需要改动时都先拷贝对象。
 */
const msgByRow = new WeakMap<Row, ChatMessage>()

export function rowsToChatMessages(rows: readonly Row[]): ChatMessage[] {
  const out: ChatMessage[] = []
  for (const r of rows) {
    let msg = msgByRow.get(r)
    if (msg === undefined) {
      msg = rowToChatMessage(r)
      msgByRow.set(r, msg)
    }
    out.push(msg)
  }
  return out
}

function rowToChatMessage(r: Row): ChatMessage {
  switch (r.kind) {
    case 'user':
      return {
        id: r.id,
        role: 'user',
        content: r.content,
        iterations: [],
        timestamp: r.timestamp,
        isPartial: false,
        // pendingUsers 行的 turnID 是 MAX_SAFE_INTEGER（deriveRows 排序用）——
        // 保持原值不改为 0：MessageList 按 turnID 排序时大值在底部（发送中
        // 行出现在最后，与 deriveRows 的排列一致）。改为 0 会让它排到所有
        // turn 前面（0 最小）→ 发送中行出现在最上方，发送完毕绑定真实
        // turnID 后"瞬移"回底部（用户报告的闪烁）。
        turnID: r.turnID,
        persisted: r.turnID !== Number.MAX_SAFE_INTEGER,
        isNotification: r.isNotification,
        notification: r.notification,
        queued: r.queued,
        sending: r.sending,
        dbID: r.dbID,
        // 命令行（turn-less）的时间锚点必须透传到渲染层 —— `sortTurnKey` 据此把它
        // 插回所属 turn 之后（否则与 turns 的排列顺序相反、固定沉底）。
        anchorTurnID: r.anchorTurnID,
        // 「无 turn」标记同样必须透传：命令输入行也是 turn-less，缺了它
        // `bindTurnIDs` 会把它绑到最近的**后续** turn（渲染到自己的输出之后）。
        standalone: r.standalone,
      }
    case 'live':
      return {
        id: r.id,
        role: 'assistant',
        content: r.content,
        // 透传引用（不拷贝）：iterations 的引用稳定性是 TurnBody→CommittedTurn
        // memo 生效的前提（详见 rowsToChatMessages 的 memo 契约）。
        iterations: r.iterations as WebIteration[],
        compactions: r.compactions as WebCompaction[] | undefined,
        iterationsTruncated: r.iterationsTruncated ?? 0,
        timestamp: '',
        isPartial: true,
        turnID: r.turnID,
        regionsBefore: r.regionsBefore,
      }
    case 'frozen':
      return {
        id: r.id,
        role: 'assistant',
        content: r.content,
        iterations: r.iterations as WebIteration[],
        compactions: r.compactions as WebCompaction[] | undefined,
        iterationsTruncated: r.iterationsTruncated ?? 0,
        timestamp: '',
        isPartial: true,
        // frozen ≠ live：见 ChatMessage.frozen 的注释（不变量：busy ⇒ 必须有
        // 进行中信号；frozen 行不得占用 live 槽位 / 抑制 busy 占位符）。
        frozen: true,
        turnID: r.turnID,
        regionsBefore: r.regionsBefore,
      }
    case 'committed':
      return {
        id: r.id,
        role: 'assistant',
        content: r.content,
        iterations: r.iterations as WebIteration[],
        // turn 内压缩点（迭代之间内联渲染）——透传引用（memo 契约同上）。
        compactions: r.compactions as WebCompaction[] | undefined,
        iterationsTruncated: r.iterationsTruncated ?? 0,
        timestamp: '',
        isPartial: false,
        turnID: r.turnID,
        persisted: true,
        regionsBefore: r.regionsBefore,
        changedFiles: r.changedFiles ? [...r.changedFiles] : undefined,
        artifacts: r.artifacts ? [...r.artifacts] : undefined,
        // 命令回复（standalone 段）的「无 turn」标记必须透传到渲染层 ——
        // `bindTurnIDs` 据此跳过绑定，避免与 live 行撞虚拟列表 key（CI 实证尺寸缓存
        // 串味 → 总高翻倍 → 命令输出被推到可视区之上）。
        standalone: r.standalone,
        anchorTurnID: r.anchorTurnID,
        dbID: r.dbID,
      }
  }
}

// ─── ChatState → liveProgress（ProgressSnapshot 兼容） ────────

/**
 * MessageList 的 liveProgress 消费面（LiveIteration/AssistantMessage）：
 * streaming/phase/lastIter/iterationHistory/activeTools/completedTools/
 * streamingTools/streamContent/reasoningStreamContent/genuiContent/todos/
 * tokenUsage/turnID。
 * completedTools=[]：已完成工具由 iterations 携带（TurnBody 渲染）——
 * 与 committed 路径同构，避免双源。
 */
export function liveProgressFromState(s: ChatState): ProgressSnapshot {
  const activeTurn = s.activeTurn
  // 会话级 todos：无 active turn（turn 已结束）时也返回 todos —— todos 在
  // turn 生命周期外存活（E2E："todos survive after turn completes / text
  // event / session switch"）。其余字段在无 live 时空。
  // ⚠️ 不拷贝：todos 的引用稳定性是 TodoPullOut 等消费方 memo 的前提（同
  // iterationHistory —— 见下方注释）。
  const todos = s.todos as TodoItem[]
  // 会话级 goal：与 todos 同语义 —— turn 结束后仍存活（GoalBanner 读
  // liveProgress.goal；agent set_goal_complete 后 banner 实时切换到 completed
  // 样式，不依赖 get_goal RPC 的 session 切换重取）。
  const goal = s.goal
  if (activeTurn === null) return { ...EMPTY_PROGRESS_SNAPSHOT, todos, goal }
  const t = s.turns.get(activeTurn)
  if (!t || t.phase.kind !== 'live') return { ...EMPTY_PROGRESS_SNAPSHOT, todos, goal }
  const d = t.phase.data
  return {
    ...EMPTY_PROGRESS_SNAPSHOT,
    eventSeq: s.lastSeq !== null ? s.lastSeq : 0,
    phase: d.progressPhase || (d.streaming ? 'thinking' : 'tool_exec'),
    iteration: d.iter,
    lastIter: d.iter,
    streamContent: d.content,
    reasoningStreamContent: d.reasoning,
    content: d.iterations.length > 0 ? '' : d.content,
    streaming: d.streaming,
    // ⚠️ PERF 不变量（长 turn 卡顿回归的根因修复）：这里的数组必须**透传
    // reduce 的引用**，绝不 `[...]` 拷贝。每个流式帧 state 都是新引用 → 本
    // 函数每帧执行；拷贝会让 LiveIteration 的字段级 useMemo、TurnBody 的
    // `useMemo([iterations])` → CommittedTurn（memo）逐帧全部失效，流式帧
    // 代价变成 O(turn 迭代数)。reduce 的 stream case 对这些字段是 `...prev`
    // 透传（引用天然稳定）—— 在渲染边界的最后一米把它拷坏正是回归本身。
    // 只读契约：消费方（LiveIteration/AssistantMessage/TurnBody）不得 mutate。
    activeTools: d.activeTools as WebToolProgress[],
    completedTools: [],
    streamingTools: d.streamingTools as WebToolProgress[],
    iterationHistory: d.iterations as WebIteration[],
    compactions: d.compactions as WebCompaction[] | undefined,
    genuiContent: d.genui,
    // todos 统一读会话级（iteration/phase_done 事件同步写入；live data 的
    // todos 仅作 hydration union 的中间态）。
    todos,
    goal,
    subAgents: d.subAgents as WebSubAgentProgress[],
    tokenUsage: d.tokenUsage,
    streamStats: d.streamStats,
    retry: d.retry ?? null,
    turnID: t.id,
  }
}

/** normalize 历史迭代（供 integrate 消费方复用）。 */
export { normalizeWebIteration }
