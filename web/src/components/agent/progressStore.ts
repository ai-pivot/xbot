/**
 * External store for live Agent progress (Spec 3 — 流式数据模型与 Store 重写).
 *
 * Core design (mirrors TUI's progress state machine):
 *
 * 1. **stream-only patch** — stream_content events (phase==='' && iteration===0)
 *    only patch StreamContent/ReasoningStreamContent/StreamingTools to `current`,
 *    never replace the entire snapshot. This prevents the "text disappears on
 *    structured event arrival" bug.
 *
 * 2. **carry-forward** — when a structured event (progress_structured) arrives,
 *    stream-only fields (streamContent, reasoningStreamContent, streamingTools)
 *    are preserved from the current state; structured fields (phase, iteration,
 *    activeTools, completedTools) are replaced.
 *
 * 3. **semantic snapshot + log** — ProgressEvent.Seq is the monotonic log ID.
 *    IterationHistory is accepted only from the backend; the client never
 *    synthesizes completed iterations while advancing the current snapshot.
 *
 * 4. **tool dedup** — generating-status tools are never deduped (each call shows
 *    independently). running/done/error tools are deduped by name+label.
 *
 * Performance: requestAnimationFrame throttling coalesces many mutations into
 * at most one notify per frame. flush() produces a shallow-copied top-level
 * object so useSyncExternalStore's referential equality check detects changes.
 */
import {
  EMPTY_PROGRESS_SNAPSHOT,
  type ProgressSnapshot,
  type WebToolProgress,
  type WebIteration,
  type TodoItem,
  type WebSubAgentProgress,
  type TokenUsageInfo,
  type UISurface,
  type GoalInfo,
} from '@/types/shared'
import { frameScheduler } from '@/lib/frameScheduler'
import type { ProgressEvent, StreamStatsInfo } from '@/types/shared'

type Listener = () => void
type Mutator = (draft: ProgressSnapshot) => void

/**
 * Append new iterations (Delta Push: 0-1 entries) to iterationHistory,
 * deduplicating by iteration number, then SORT by iteration number so the
 * array is always ordered regardless of arrival order.
 *
 * Weak-network / reconnect recovery can deliver iterations out of order
 * (old iteration 1 arriving between new iterations 100 and 101). Appending
 * in arrival order produced [100, 1, 101] — a non-contiguous, mis-ordered
 * sequence that rendered iteration 1 inside iterations 100/101. Sorting
 * after the union keeps the array ordered; continuousIterations then
 * truncates at the first gap for linear consistency.
 */
function appendIterations(draft: ProgressSnapshot, incoming: WebIteration[]) {  if (incoming.length === 0) return
  // O(N+M) union + dedup via Map keyed by iteration number. Dedups BOTH the
  // incoming deltas AND any pre-existing duplicates in draft.iterationHistory
  // (a replayed/duplicated delta would otherwise leave [1,1,2,2,...], tripping
  // assertIterationContinuity's 1→1 check — a FALSE ITERATION_GAP report).
  const merged = new Map<number, WebIteration>()
  for (const iter of draft.iterationHistory) {
    merged.set(iter.iteration, iter)
  }
  for (const iter of incoming) {
    if (!merged.has(iter.iteration)) {
      merged.set(iter.iteration, iter)
    }
  }
  draft.iterationHistory = [...merged.values()].sort((a, b) => a.iteration - b.iteration)
  assertIterationContinuity(draft.iterationHistory)
}

/**
 * Assert that iteration numbers are strictly sequential (1, 2, 3, ...).
 * A gap (e.g. 1 → 148) indicates a bug — typically iteration history was lost
 * during a backend restart + cancel, or the DB Detail was incomplete.
 * Non-blocking: logs a console.error with diagnostic context.
 * Returns true when a gap is found (callers may trigger a DB reload — an
 * iterationHistory gap is REAL incremental data loss that no later SSE
 * snapshot can backfill).
 */
export function assertIterationContinuity(iters: WebIteration[]): boolean {
  if (iters.length < 2) return false
  for (let i = 1; i < iters.length; i++) {
    const prev = iters[i - 1].iteration
    const curr = iters[i].iteration
    if (curr === prev) {
      // Duplicate iteration record (e.g. double-write by a brief dual-server
      // window, or a replayed delta that bypassed dedup) — NOT a gap. Skip:
      // dedup happens at assignment/render time; a duplicate must never be
      // reported as LOST iteration history (false ITERATION_GAP alarm).
      continue
    }
    if (curr !== prev + 1) {
      console.error(
        `[ITERATION_GAP] Iteration continuity broken: ${prev} → ${curr} (expected ${prev + 1}). ` +
          `Total iterations: ${iters.length}. ` +
          `This indicates lost iteration history — check backend restart + cancel handling.`,
        { iterations: iters.map((it) => it.iteration) },
      )
      return true // report first gap only
    }
  }
  return false
}

/**
 * Report whether iterationHistory contains a NON-CONTIGUOUS jump
 * (adjacent entries whose iteration ids differ by more than 1).
 *
 * iterationHistory is an INCREMENTAL delta feed — a gap (1→3 missing 2) means
 * an iteration's delta was dropped on the wire and NO later SSE snapshot can
 * recover it (snapshots carry only NEW iterations). The rendering layer hides
 * the tail via continuousIterations, but that is NOT a fix: the DB is
 * authoritative and a reload is required to restore the missing iterations.
 * (A history starting at an offset like [5,6,7] is legitimately contiguous —
 * only internal jumps count.)
 */
export function hasIterationGap(iters: WebIteration[]): boolean {
  for (let i = 1; i < iters.length; i++) {
    if (iters[i].iteration === iters[i - 1].iteration) {
      // Duplicate record — not a gap (see assertIterationContinuity).
      continue
    }
    if (iters[i].iteration !== iters[i - 1].iteration + 1) return true
  }
  return false
}

/**
 * Return the longest CONTIGUOUS prefix of iterations, preserving the input
 * order.
 *
 * Linear-consistency guarantee: whatever is RENDERED must be a valid,
 * contiguous iteration sequence — a gap (e.g. 1 → 3, iteration 2's delta lost
 * on a weak network before restoreActiveProgress backfills it) would render
 * iteration 3 in place of 2, violating iteration order. Rendering only the
 * contiguous prefix keeps the visible history linear; the missing iterations
 * are backfilled by restoreActiveProgress (SSE seq-gap recovery) and the
 * hidden tail reappears once contiguous.
 *
 * NOTE: the input order is PRESERVED (no sorting). appendIterations already
 * appends in arrival order, which equals iteration order.
 * NOTE: does NOT require iteration 1 — history may contain only a subset
 * (earlier iterations compressed/merged into a previous message). A contiguous
 * sequence starting at any number (e.g. 12→13→14→...) is valid.
 */
export function continuousIterations(iters: WebIteration[]): WebIteration[] {
  if (iters.length < 2) return iters
  const out: WebIteration[] = [iters[0]]
  for (let i = 1; i < iters.length; i++) {
    const prev = out[out.length - 1]
    const curr = iters[i]
    if (curr.iteration === prev.iteration) {
      // Duplicate iteration record (dual-server double-write, replayed delta).
      // Skip — a duplicate is NOT a gap and must NOT truncate the rendered
      // prefix (otherwise [1,1,2,2,...,10] would render as just iteration 1:
      // "重启后之前的 iter 消失").
      continue
    }
    if (curr.iteration !== prev.iteration + 1) break
    out.push(curr)
  }
  return out
}

/**
 * live 区里是否还有「在飞的迭代」—— 判据：进行中迭代号**尚未**作为历史渲染过。
 *
 * ⛔ 为什么必须成对使用（用户 2026-09-20 报告：「思考中和思考 stream 明显不可能同时
 * 存在才对」——截图里上方一条已完成的「思考 15175 字」下方又出现「思考中…」）：
 * `iteration` 是后端当前迭代号；迭代边界（刚 commit 完迭代 N、N+1 的首个 delta 还没
 * 到）时它仍等于 N，而 N **已经**作为历史块渲染（TurnBody 的已提交迭代）——此时
 * 任何"思考中…"占位符都是自相矛盾的（同一个迭代既已完成又在思考）。
 * 两个占位符渲染点（LiveIteration 的空内容分支、MessageList 的 busy 占位符）互斥，
 * 必须共用**同一判据**，否则要么双渲染（矛盾）要么两者都没有（busy 无信号）。
 */
export function liveIterationInFlight(progress: {
  iteration: number
  iterationHistory: readonly { iteration: number }[]
}): boolean {
  if (progress.iterationHistory.length === 0) return true
  let maxCompleted = -1
  for (const it of progress.iterationHistory) {
    if (it.iteration > maxCompleted) maxCompleted = it.iteration
  }
  return progress.iteration > maxCompleted
}

// ── exported helpers (used by useProgressStream) ──────────────────────────

/** Detect a stream-only event: no phase/iteration, has stream fields. */
export function isStreamOnly(payload: ProgressEvent): boolean {
  const hasStreamFields =
    payload.stream_content !== undefined ||
    payload.reasoning_stream_content !== undefined ||
    payload.streaming_tools !== undefined
  if (!hasStreamFields) return false
  const noPhase = !payload.phase || payload.phase === ''
  const noIteration = !payload.iteration || payload.iteration === 0
  return noPhase && noIteration
}

/** Normalize a raw tool object (from WS event or history) into WebToolProgress. */
export function normalizeWebTool(raw: unknown): WebToolProgress | null {
  if (!raw || typeof raw !== 'object') return null
  const r = raw as Record<string, unknown>
  const uiLibs = Array.isArray(r.ui_libs) ? (r.ui_libs as unknown[]).map((l) => String(l)).filter(Boolean) : undefined
  return {
    name: typeof r.name === 'string' ? r.name : '',
    label: typeof r.label === 'string' ? r.label : '',
    status: (typeof r.status === 'string' ? r.status : 'running') as WebToolProgress['status'],
    elapsedMs: typeof r.elapsed_ms === 'number' ? r.elapsed_ms : 0,
    summary: typeof r.summary === 'string' ? r.summary : '',
    detail: typeof r.detail === 'string' ? r.detail : '',
    args: typeof r.args === 'string' ? r.args : '',
    toolHints: typeof r.tool_hints === 'string' ? r.tool_hints : '',
    diffAdds: typeof r.diff_adds === 'number' && r.diff_adds > 0 ? r.diff_adds : undefined,
    diffDels: typeof r.diff_dels === 'number' && r.diff_dels > 0 ? r.diff_dels : undefined,
    genChars: typeof r.gen_chars === 'number' && r.gen_chars > 0 ? r.gen_chars : undefined,
    iteration: typeof r.iteration === 'number' ? r.iteration : undefined,
    uiMode: typeof r.ui_mode === 'string' ? r.ui_mode : undefined,
    callID: typeof r.call_id === 'string' && r.call_id ? r.call_id : undefined,
    uiLibs: uiLibs && uiLibs.length > 0 ? uiLibs : undefined,
    surface: normalizeUISurface(r.ui_surface),
  }
}

function normalizeUISurface(raw: unknown): UISurface | undefined {
  if (!raw || typeof raw !== 'object') return undefined
  const s = raw as Record<string, unknown>
  return {
    kind: typeof s.kind === 'string' ? s.kind : undefined,
    title: typeof s.title === 'string' ? s.title : undefined,
    collapsible: typeof s.collapsible === 'boolean' ? s.collapsible : undefined,
    fullscreen: typeof s.fullscreen === 'boolean' ? s.fullscreen : undefined,
    defaultOpen: typeof s.default_open === 'boolean' ? s.default_open : undefined,
  }
}

function subAgentKey(node: WebSubAgentProgress): string {
  return `${node.role}:${node.instance ?? ''}`
}

// mergeSubAgentTrees — unified with TUI's cli_update_subagent.go mergeSubAgentTrees.
// Agents present in both trees are updated with new data (status, desc, children).
// Agents only in prev but NOT in next are dropped — the server stopped reporting
// them, meaning they completed. Keeping them causes zombie nodes that persist
// forever (the "explore card that never disappears" bug).
//
// Key rule: Role + ":" + Instance. Same-role different-instance agents are distinct.
function mergeSubAgentTrees(prev: WebSubAgentProgress[], next: WebSubAgentProgress[]): WebSubAgentProgress[] {
  if (prev.length === 0) return next
  if (next.length === 0) return [] // server stopped reporting all agents — they completed

  const newByKey = new Map(next.map((node) => [subAgentKey(node), node]))
  const result: WebSubAgentProgress[] = []

  // Start with all prev entries, updating those that have new data.
  // Entries NOT in new are skipped — the server stopped reporting them,
  // meaning they completed. No zombie preservation (unlike old web code).
  for (const p of prev) {
    const key = subAgentKey(p)
    const n = newByKey.get(key)
    if (n) {
      // Agent exists in both — merge: use new data but preserve previous
      // Desc when new is empty.
      const merged: WebSubAgentProgress = {
        ...n,
        desc: n.desc || p.desc,
        sessionKey: n.sessionKey || p.sessionKey,
        children: mergeSubAgentTrees(p.children ?? [], n.children ?? []),
      }
      // When parent is still active but its children list is empty in
      // the new update, preserve previous children as done.
      if ((n.children?.length ?? 0) === 0 && (p.children?.length ?? 0) > 0) {
        merged.children = markAllDone(p.children!)
      }
      result.push(merged)
      newByKey.delete(key)
    }
    // else: agent only in prev — server stopped reporting it → skip (completed)
  }

  // Add agents only in new
  for (const node of newByKey.values()) {
    result.push(node)
  }

  return result
}

function markAllDone(agents: WebSubAgentProgress[]): WebSubAgentProgress[] {
  return agents.map((a) => markDoneIfRunning(a))
}

function markDoneIfRunning(sa: WebSubAgentProgress): WebSubAgentProgress {
  const status = (sa.status === 'running' || sa.status === 'pending') ? 'done' : sa.status
  return {
    ...sa,
    status,
    children: (sa.children ?? []).map(markDoneIfRunning),
  }
}

/** Normalize an array of raw tool objects, filtering nulls. */
export function normalizeWebTools(raw: unknown[] | undefined): WebToolProgress[] {
  if (!raw || !Array.isArray(raw)) return []
  return raw.map(normalizeWebTool).filter(Boolean) as WebToolProgress[]
}

export function normalizeWebSubAgent(raw: unknown): WebSubAgentProgress | null {
  if (!raw || typeof raw !== 'object') return null
  const r = raw as Record<string, unknown>
  const role = typeof r.role === 'string' ? r.role : ''
  if (!role) return null
  const children = Array.isArray(r.children)
    ? (r.children.map(normalizeWebSubAgent).filter(Boolean) as WebSubAgentProgress[])
    : []
  return {
    role,
    instance: typeof r.instance === 'string' ? r.instance : undefined,
    sessionKey: typeof r.session_key === 'string' ? r.session_key : undefined,
    status: typeof r.status === 'string' ? r.status : '',
    desc: typeof r.desc === 'string' ? r.desc : undefined,
    children,
    iteration: typeof r.iteration === 'number' && r.iteration > 0 ? r.iteration : undefined,
  }
}

export function normalizeWebSubAgents(raw: unknown[] | undefined): WebSubAgentProgress[] {
  if (!Array.isArray(raw)) return []
  return raw.map(normalizeWebSubAgent).filter(Boolean) as WebSubAgentProgress[]
}

/**
 * Dedup tools by name+label.
 * generating-status tools are kept as-is (each call shows independently).
 * running/done/error tools with the same name+label are deduped (first wins).
 */
export function dedupTools(tools: WebToolProgress[]): WebToolProgress[] {
  // 状态优先级：**终态优先**。同一个工具可能同时出现在 activeTools（陈旧快照，仍是
  // running）与 completedTools（已 done/error）里 —— 旧的"先到先得"会让陈旧的 running
  // 赢，工具永远不转绿（用户 2026-09-14：「一个 iter 两个 tool，已完成还是渲染成进行中」）。
  const rank = (status: string): number =>
    status === 'error' ? 3 : status === 'done' ? 3
      : status === 'running' ? 2 : status === 'pending' ? 1 : 0
  const indexByKey = new Map<string, number>()
  const result: WebToolProgress[] = []
  for (const tool of tools) {
    if (tool.status === 'generating') {
      result.push(tool)
      continue
    }
    const key = `${tool.name}\x00${tool.label}`
    const idx = indexByKey.get(key)
    if (idx === undefined) {
      indexByKey.set(key, result.length)
      result.push(tool)
      continue
    }
    // 同键：保留状态更"终态"的那个（running 不会被 done/error 覆盖，反之会）
    if (rank(tool.status) > rank(result[idx].status)) result[idx] = tool
  }
  return result
}


/**
 * Merge two arrays of WebIteration by iteration number (union).
 * When both have the same iteration number, prefer the one with non-empty
 * thinking/content or more tools.
 */
export function mergeIterations(a: WebIteration[], b: WebIteration[]): WebIteration[] {
  if (a.length === 0) return b
  if (b.length === 0) return a
  const map = new Map<number, WebIteration>()
  for (const iter of a) map.set(iter.iteration, iter)
  for (const iter of b) {
    const existing = map.get(iter.iteration)
    if (!existing) {
      map.set(iter.iteration, iter)
    } else {
      // Prefer the one with non-empty content, or more tools
      const existingHasContent = (existing.content ?? '') !== '' || (existing.reasoning ?? '') !== ''
      const incomingHasContent = (iter.content ?? '') !== '' || (iter.reasoning ?? '') !== ''
      if (incomingHasContent && !existingHasContent) {
        map.set(iter.iteration, iter)
      } else if (existingHasContent && !incomingHasContent) {
        // Keep existing
      } else {
        // Merge tools (union by name+label)
        const toolMap = new Map<string, WebToolProgress>()
        for (const t of [...existing.tools, ...iter.tools]) {
          toolMap.set(`${t.name}\x00${t.label}`, t)
        }
        map.set(iter.iteration, {
          ...existing,
          tools: Array.from(toolMap.values()),
          toolCount: toolMap.size,
        })
      }
    }
  }
  return Array.from(map.values()).sort((x, y) => x.iteration - y.iteration)
}

// ── ProgressStore ──────────────────────────────────────────────────────────

export class ProgressStore {
  private current: ProgressSnapshot = { ...EMPTY_PROGRESS_SNAPSHOT }
  private snapshot: ProgressSnapshot = EMPTY_PROGRESS_SNAPSHOT
  private listeners = new Set<Listener>()
  /** 本帧是否已排通知（去重；等价旧 `rafHandle !== null`）。 */
  private notifyQueued = false
  /** 通知任务：注册到**共享**帧调度器 —— 与 chat store 的通知、滚动、几何测量
   *  同帧执行 ⇒ React 18 在同一 task 内自动批处理 ⇒ 每帧最多一次渲染
   *  （零掉帧重构，2026-09-18；layout 重算与 React 提交随之减半）。 */
  private readonly notifyTask = (): void => {
    this.notifyQueued = false
    this.flush()
  }
  /** 取消本帧待执行的通知 —— 语义与旧 `cancelAnimationFrame(rafHandle)` 完全一致：
   *  同步 reset/替换快照前调用，避免"陈旧快照"在下一帧被通知出去。 */
  private cancelPendingNotify(): void {
    frameScheduler.cancel(this.notifyTask)
    this.notifyQueued = false
  }
  private dirty = false
  private disposed = false
  /** Tracks the last seen TurnID for monotonicity assertions. 0 = untracked. */
  lastTurnID = 0
  /** Tracks the last seen iteration number within the current turn for continuity assertions.
   *  0 = uninitialized (no iteration seen yet). Iterations are 1-based. */
  lastIter = 0

  /** Subscribe to snapshot changes; returns an unsubscribe function. */
  subscribe = (listener: Listener): (() => void) => {
    this.listeners.add(listener)
    return () => {
      this.listeners.delete(listener)
    }
  }

  /** Current snapshot. Stable between notifies (same reference). */
  getSnapshot = (): ProgressSnapshot => this.snapshot

  /**
   * Full internal-state dump for the REC developer tool — enables 100%
   * frontend reconstruction. Unlike getSnapshot() (the RAF-throttled snapshot),
   * this returns the CURRENT (un-throttled) internal ProgressSnapshot — whose
   * `lastIter` is the real iteration watermark advanced by structured events —
   * PLUS the store-level `lastTurnID` (tracks across turns; reset() preserves
   * it, so it is the only store field not derivable from the snapshot).
   * JSON-serializable — safe to console.log into [SSE_DUMP_STATE_*].
   */
  dumpFullState(): { current: ProgressSnapshot; lastTurnID: number } {
    return {
      current: { ...this.current },
      lastTurnID: this.lastTurnID,
    }
  }

  /**
   * Synchronously report whether the CURRENT (not throttled) iterationHistory
   * has an iteration-id gap. Unlike getSnapshot() (RAF-throttled), this reads
   * this.current so callers can react immediately after setStructuredTools.
   *
   * ONLY the INTERNAL-jump signal is used ([1,2,4] missing 3): a delta arrived
   * for a LATER iteration while an earlier one is absent — an unambiguous loss.
   *
   * Deliberately NOT checked: the "trailing loss" heuristic
   * `last < lastIter - 1` (server advanced to N but history ends below N-1).
   * It is a FALSE-POSITIVE SOURCE that made the live turn vanish for a full
   * iteration: Delta Push attaches the completion delta to the ADVANCE event,
   * but a stream delta may still land a beat later (0-1 entries per push) and
   * legitimately-offset histories ([5,6,7] after compaction) are valid subsets
   * — both trip the heuristic. Each false positive fired onIterationGap →
   * reload, and the hydration storeActive guard skipped the repair replace →
   * the gap never healed → reload loop → "turn 消失维持一个完整的迭代".
   * The trailing-loss case is covered by handleEvent's "gap crossed an
   * iteration boundary → force reload" (SSEConnection) instead.
   */
  hasIterationGapNow(): boolean {
    return hasIterationGap(this.current.iterationHistory)
  }

  /** Apply a mutation under the hood; schedules a throttled notify. */
  mutate(mutator: Mutator): void {
    if (this.disposed) return
    mutator(this.current)
    this.dirty = true
    this.scheduleNotify()
  }

  /** Reset to idle (after a run completes or on errors). Synchronously flushes
   *  the snapshot so useSyncExternalStore immediately reads the empty state,
   *  preventing liveMessage and committed message from coexisting for a frame.
   *  Preserves todos — they are per-session state managed by TodoWrite tool,
   *  not per-turn streaming state. */
  reset(): void {
    if (this.disposed) return
    const todos = this.current.todos
    const goal = this.current.goal
    this.current = { ...EMPTY_PROGRESS_SNAPSHOT, todos, goal }
    // Synchronously update snapshot + cancel pending RAF — avoids a one-frame
    // window where liveMessage is still non-null after reset.
    this.snapshot = { ...EMPTY_PROGRESS_SNAPSHOT, todos, goal }
    this.dirty = false
    this.lastIter = 0
    // lastTurnID is NOT reset here — it tracks across turns for monotonicity.
    this.cancelPendingNotify()
    // Notify listeners immediately (synchronous) so React re-render sees empty snapshot.
    this.listeners.forEach((l) => l())
  }

  /** Full reset including todos — used on session switch. */
  fullReset(): void {
    if (this.disposed) return
    this.current = { ...EMPTY_PROGRESS_SNAPSHOT }
    this.snapshot = { ...EMPTY_PROGRESS_SNAPSHOT }
    this.dirty = false
    this.lastTurnID = 0
    this.lastIter = 0
    this.cancelPendingNotify()
    this.listeners.forEach((l) => l())
  }

  /** Atomic reset + replace — used on session switch to avoid two separate
   *  notifications (fullReset → listeners → React render, then replace →
   *  listeners → React render). Combines into one notification. */
  resetAndReplace(next: Partial<ProgressSnapshot>): void {
    if (this.disposed) return
    this.current = { ...EMPTY_PROGRESS_SNAPSHOT }
    // Apply replacement directly to current (no rAF — synchronous)
    const { completedTools: _ct, iterationHistory: _ih, eventSeq: _es, lastIter: _li, todos: _td, goal: _gl, ...rest } = next
    if (next.todos !== undefined) {
      this.current.todos = next.todos
    }
    if (next.goal !== undefined) {
      this.current.goal = next.goal
    }
    if (next.iterationHistory) {
      appendIterations(this.current, next.iterationHistory)
      const maxIter = this.current.iterationHistory.reduce((max, i) => Math.max(max, i.iteration), 0)
      if (maxIter > this.current.lastIter) this.current.lastIter = maxIter
    }
    if (next.completedTools) {
      const currentIter = next.iteration ?? this.current.iteration
      const filtered = currentIter > 0
        ? next.completedTools.filter((t) => t.iteration === undefined || t.iteration === currentIter)
        : next.completedTools
      this.current.completedTools = dedupTools(filtered)
    }
    // NOTE: eventSeq is deliberately NOT taken from the replaced snapshot.
    // eventSeq is the SSE progress.seq watermark — it must be driven ONLY by
    // live SSE events. active_progress.eventSeq is the SERVER's high watermark
    // (global progress counter) which can be far larger than the per-stream
    // progress.seq of subsequent events; taking the max here made every later
    // stream_content/progress_structured event (small progress.seq) look STALE
    // and get dropped → the store froze → the turn vanished (rowsLen=0,
    // observed right after a session switch with hydration replace).
    void _es
    Object.assign(this.current, rest)
    // Single snapshot + single notification
    this.snapshot = { ...this.current }
    this.dirty = false
    this.cancelPendingNotify()
    this.listeners.forEach((l) => l())
  }

  /** Reset only streaming fields, preserving iterationHistory, todos,
   *  AND in-flight stream text (streamContent/reasoningStreamContent/streaming).
   *
   *  streamContent/reasoningStreamContent are cumulative values that only grow
   *  within a turn. Clearing them mid-turn (e.g. on a synthetic session(busy)
   *  from SSE reconnect recovery) wipes the accumulated text, which causes the
   *  typewriter to reset to 0 and re-type the entire message ("来回 type").
   *  They are already cleared at genuine iteration boundaries
   *  (setStructuredTools) and on full reset(). */
  resetStreamingState(): void {
    if (this.disposed) return
    this.mutate((draft) => {
      draft.phase = ''
      draft.streamingTools = []
      draft.activeTools = []
      draft.completedTools = []
      draft.genuiContent = ''
      draft.lastReasoning = ''
      // Keep: iterationHistory, todos, subAgents, tokenUsage, iteration, lastIter,
      //       streamContent, reasoningStreamContent, content, streaming
    })
  }

  /** Freeze streaming — stop typewriter and animations, but keep ALL content
   *  visible as-is. Used on cancel: the user sees exactly what was on screen
   *  at the moment of cancel, with no re-render, no disappearance, no animation.
   *  The frozen state persists until the next turn's turn_started clears it.
   *
   *  Synchronously flushes the snapshot (like reset()) so session(idle) can
   *  immediately read phase='frozen' and skip the reset that would clear
   *  the frozen content. */
  freeze(): void {
    if (this.disposed) return
    this.mutate((draft) => {
      draft.streaming = false
      draft.phase = 'frozen'
      // Do NOT clear streamingTools — a generating tool (tool name already
      // detected, arguments still streaming) is part of the latest in-flight
      // iteration. User requirement: already-rendered content NEVER disappears
      // on cancel. Clearing it here made the newest (unfinished) iteration's
      // tool vanish at cancel time. Keep it, mark error (cancelled).
      // Mark all in-progress tools as error (cancelled)
      const markError = (tools: WebToolProgress[]) => {
        for (const t of tools) {
          if (t.status === 'running' || t.status === 'generating' || t.status === 'pending') {
            t.status = 'error'
          }
        }
      }
      markError(draft.activeTools)
      markError(draft.completedTools)
      markError(draft.streamingTools)
      // Also mark in-progress tools inside iteration history
      for (const iter of draft.iterationHistory) {
        markError(iter.tools)
      }
    })
    // Synchronously update snapshot so getSnapshot() returns 'frozen' immediately
    this.snapshot = { ...this.current }
    this.dirty = false
    this.cancelPendingNotify()
    this.listeners.forEach((l) => l())
  }

  /** Set streamed assistant text (cumulative value from stream_content events).
   *  The value is the FULL cumulative stream content (not a delta) — uses
   *  assignment, not append. */
  /** Append a stream delta (bandwidth optimization: backend pushes O(n) deltas;
   *  the iteration-end checkpoint uses setStreamContent to realign). */
  appendStreamContent(delta: string): void {
    if (!delta) return
    this.mutate((draft) => {
      draft.streamContent = (draft.streamContent || '') + delta
      draft.streaming = true
    })
  }

  /** Replace streamContent with the FULL cumulative text (checkpoint / legacy
   *  full-push events). Single source of truth for the accumulated text. */
  setStreamContent(content: string): void {
    if (!content) return
    this.mutate((draft) => {
      draft.streamContent = content
      draft.streaming = true
    })
  }

  /** Append a reasoning delta (same delta/checkpoint scheme as streamContent). */
  appendReasoningContent(delta: string): void {
    if (!delta) return
    this.mutate((draft) => {
      draft.reasoningStreamContent = (draft.reasoningStreamContent || '') + delta
      draft.streaming = true
    })
  }

  /** Replace reasoningStreamContent with the FULL cumulative text (checkpoint). */
  setReasoningContent(content: string): void {
    if (!content) return
    this.mutate((draft) => {
      draft.reasoningStreamContent = content
      draft.streaming = true
    })
  }

  /** Set streaming GenUI HTML content (from display_html tool arguments). */
  setGenUIContent(content: string): void {
    if (!content) return
    this.mutate((draft) => {
      draft.genuiContent = content
      draft.streaming = true
    })
  }

  /**
   * Apply stream-only fields (streaming_tools, streamStats) without replacing the snapshot.
   * Called for stream_content events that carry tool-name detection (generating) or live tok/s.
   */
  setStreamOnlyFields(opts: {
    streamingTools?: WebToolProgress[]
    streamStats?: StreamStatsInfo | null
  }): void {
    this.mutate((draft) => {
      if (opts.streamingTools) {
        draft.streamingTools = opts.streamingTools
      }
      if (opts.streamStats) {
        const prev = draft.streamStats
        const next = opts.streamStats
        draft.streamStats = {
          ttftMs: next.ttftMs > 0 ? next.ttftMs : (prev?.ttftMs ?? 0),
          tpotMs: next.tpotMs > 0 ? next.tpotMs : (prev?.tpotMs ?? 0),
          tokensPerSec: next.tokensPerSec > 0 ? next.tokensPerSec : (prev?.tokensPerSec ?? 0),
          totalMs: next.totalMs > 0 ? next.totalMs : (prev?.totalMs ?? 0),
          chunks: next.chunks > 0 ? next.chunks : (prev?.chunks ?? 0),
        }
      }
    })
  }

  /** Stop streaming animations (typewriter) but KEEP all content/tools visible.
   *  Used on PhaseDone: the turn is over, so busy fallbacks (progressSnapshot.
   *  streaming) must return false and the typewriter must stop — but tools and
   *  iterations stay rendered until the text event commits them atomically. */
  stopStreaming(): void {
    if (this.disposed) return
    this.mutate((draft) => {
      draft.streaming = false
    })
  }

  /**
   * Apply a structured progress event with carry-forward + iteration snapshot.
   *
   * Stream-only fields (streamContent, reasoningStreamContent, streamingTools)
   * are preserved from current state — NOT overwritten by this method.
   * Structured fields (phase, iteration, activeTools, completedTools) are replaced.
   */
  setStructuredTools(opts: {
    eventSeq?: number
    phase?: string
    iteration?: number
    content?: string
    activeTools?: WebToolProgress[]
    completedTools?: WebToolProgress[]
    reasoning?: string
    iterationHistory?: WebIteration[]
    streamingTools?: WebToolProgress[]
    todos?: TodoItem[]
    goal?: GoalInfo | null
    subAgents?: WebSubAgentProgress[]
    tokenUsage?: TokenUsageInfo | null
    streamStats?: StreamStatsInfo | null
    turnID?: number
  }): void {
    // ProgressEvent.Seq is the semantic log ID assigned before channel fan-out.
    // Replayed/duplicate events at or below the installed snapshot watermark
    // are no-ops — EXCEPT for iterationHistory. Recovery events (from
    // restoreActiveProgress) carry the same seq as the last event (they
    // come from lastProgressSnapshot), so the seq check would drop them
    // entirely — including their iterationHistory. We must still append
    // any new iterations before returning, otherwise lost iterations
    // (from dropped delta events) are permanently lost.
    //
    // Note: phase==='done' is handled by useProgressStream BEFORE calling
    // setStructuredTools (it only forwards eventSeq + todos, never phase).
    // So opts.phase === 'done' is never true here — no dead branch needed.
    //
    // STALE-WATERMARK SEMANTICS: an event at or below current.eventSeq is
    // OLDER than the installed live state. We append missing iterationHistory
    // and apply todos (both are monotonic / safe to merge), but we must NOT
    // overwrite phase/iteration/content/activeTools — those would ROLL BACK
    // a newer live state to an older snapshot. This was the linear-consistency
    // violation: after an SSE reconnect, restoreActiveProgress could deliver
    // a stale snapshot (seq=8) while the store had already advanced to
    // seq=10 via live events — the stale branch overwrote the newer state.
    if (opts.eventSeq !== undefined && opts.eventSeq <= this.current.eventSeq) {
      if (opts.todos !== undefined) {
        this.current.todos = opts.todos
      }
      if (opts.goal !== undefined) {
        this.current.goal = opts.goal
      }
      if (opts.iterationHistory && opts.iterationHistory.length > 0) {
        this.mutate((draft) => {
          appendIterations(draft, opts.iterationHistory!)
        })
      }
      return
    }

    // ── iteration-regression guard ──
    // phase:undefined stream deltas (stream_content / reasoning forwarded as
    // progress_structured by the Web channel) carry the backend's CURRENT
    // iteration (`getActiveIteration`), which can legitimately LAG the snapshot
    // — a prior iteration's stream text may still be arriving while the
    // snapshot already advanced (e.g. iter 4 active while a delayed iter-2
    // stream delta lands). They can also LEAD the structured stream (a tool's
    // stream text arrives with iteration=48 while the structured loop is at 29).
    // Applying such an event's activeTools/completedTools/iteration would ROLL
    // THE SNAPSHOT BACK to the older iteration, wiping the newest iteration's
    // tools/text — the "迭代到一半最新 turn 消失" report.
    // Compare against `lastIter` (the semantic watermark, advanced ONLY by
    // structured events) — NOT `draft.iteration` (a display value that stream
    // deltas can set ahead, e.g. 48, which would falsely regress the later
    // structured iteration 29 and drop it from iterationHistory).
    // Only append monotonic data (iterationHistory, todos); skip the rest.
    const regressed =
      opts.iteration !== undefined &&
      opts.iteration > 0 &&
      this.current.lastIter > 0 &&
      opts.iteration < this.current.lastIter
    if (regressed) {
      if (opts.todos !== undefined) this.current.todos = opts.todos
      if (opts.goal !== undefined) this.current.goal = opts.goal
      if (opts.iterationHistory && opts.iterationHistory.length > 0) {
        this.mutate((draft) => {
          appendIterations(draft, opts.iterationHistory!)
        })
      }
      return
    }

    this.mutate((draft) => {
      if (opts.eventSeq !== undefined) draft.eventSeq = opts.eventSeq
      if (opts.turnID !== undefined && opts.turnID > 0) draft.turnID = opts.turnID
      // ── semantic log watermark ──
      // IterationHistory from the backend is the only authoritative completed-
      // iteration log for every channel. The client must never synthesize a
      // second log entry while advancing the current snapshot: after reconnect,
      // the installed snapshot and replayed delta can overlap, and local
      // snapshotting would render the same tool group twice.
      // lastIter advances ONLY on STRUCTURED events (phase set). phase:undefined
      // stream deltas carry the backend's CURRENT iteration (getActiveIteration)
      // which can legitimately LEAD the structured stream (a tool's stream text
      // arrives with iteration=48 while the structured iteration loop is still
      // at 29). Advancing lastIter from a stream delta made the later structured
      // iteration (29 < 48) look REGRESSED and dropped it from iterationHistory
      // — the committed message then had only the early iterations and the
      // already-rendered iterations VANISHED on commit (user report: committed
      // with iter-range 1-1 after a 1-second turn vanish; ITER_ID_INVARIANT_
      // VIOLATION prev:48 next:29).
      if (opts.phase !== undefined && opts.iteration !== undefined && opts.iteration > draft.lastIter) {
        const hadPreviousIteration = draft.lastIter >= 1
        draft.lastIter = opts.iteration
        // Clear stream/structured fields from the previous iteration so the
        // new iteration starts clean. The completed iteration itself arrives
        // through opts.iterationHistory with its backend iteration watermark.
        if (hadPreviousIteration) {
          draft.streamContent = ''
          draft.reasoningStreamContent = ''
          draft.genuiContent = ''
          draft.content = ''
          draft.streamingTools = []
          // ALREADY-RENDERED CONTENT NEVER DISAPPEARS (user requirement).
          // Keep activeTools/completedTools across the iteration boundary —
          // the clearing event is often a phase:undefined stream delta that
          // carries NO iteration_history, so the previous iteration's tools
          // would vanish until the NEXT structured event appends the history
          // (an empty window that lasts as long as SSE is slow — user report:
          // "agent turn 消失然后又出现，sse 到的慢会有比较久的错误状态").
          // Mark running/generating tools as done (visually "completed", not
          // "still running" — no misleading state); the new iteration's
          // structured event replaces them (line: draft.activeTools = ...).
          for (const t of draft.activeTools) {
            if (t.status === 'running' || t.status === 'generating' || t.status === 'pending') {
              t.status = 'done'
            }
          }
          draft.subAgents = []
          draft.lastReasoning = ''
        }
      }

      // ── carry-forward: preserve stream-only fields within same iteration ──
      // streamContent, reasoningStreamContent are NOT overwritten here — they
      // are only modified by stream_content events. streamingTools is filtered
      // below to remove stale generating tools that have transitioned to active.

      // ── store structured content as fallback for streamContent ──
      // Server may send text via structured events (Content field) instead of
      // stream_content. Store it so LiveIteration can use it when streamContent
      // is empty — prevents text from disappearing mid-iteration.
      if (opts.content !== undefined) draft.content = opts.content

      // ── replace structured fields ──
      // Filter completedTools by current iteration to prevent cross-iteration
      // tool pollution. Server sends ALL completed tools across all iterations;
      // we only want the current iteration's tools (previous iterations are
      // already in iterationHistory).
      const currentIter = opts.iteration ?? draft.iteration
      if (opts.activeTools) draft.activeTools = dedupTools(opts.activeTools)
      if (opts.completedTools) {
        const filtered = currentIter > 0
          ? opts.completedTools.filter((t) => t.iteration === undefined || t.iteration === currentIter)
          : opts.completedTools
        draft.completedTools = dedupTools(filtered)
      }
      if (opts.iteration !== undefined) draft.iteration = opts.iteration

      // ── filter stale generating tools ──
      // A tool that was "generating" (from stream_content) may have transitioned
      // to "running"/"done" (in activeTools/completedTools). Filter it out of
      // streamingTools to prevent showing the same tool twice.
      // Mirrors TUI carryForwardProgressState (cli_update_progress.go:119-131).
      if (draft.streamingTools.length > 0 && (opts.activeTools || opts.completedTools)) {
        const activeNames = new Set<string>()
        for (const t of draft.activeTools) activeNames.add(t.name)
        for (const t of draft.completedTools) activeNames.add(t.name)
        draft.streamingTools = draft.streamingTools.filter(
          (t) => !activeNames.has(t.name),
        )
      }

      // ── phase + streaming ──
      if (opts.phase !== undefined) {
        draft.phase = opts.phase
        draft.streaming = opts.phase !== 'done'
      }

      // ── reasoning is a snapshot (non-incremental), replace lastReasoning ──
      if (opts.reasoning) {
        draft.lastReasoning = opts.reasoning
      }

      // ── streamingTools: update if provided ──
      if (opts.streamingTools) {
        draft.streamingTools = opts.streamingTools
      }

      // ── iterationHistory: Delta Push protocol — server sends only newly
      // completed iterations (0-1 entries). Must append with dedup by
      // iteration number, NOT replace. Replacing loses all prior iterations.
      if (opts.iterationHistory && opts.iterationHistory.length > 0) {
        const before = draft.iterationHistory.length
        appendIterations(draft, opts.iterationHistory)
        // If a new completed iteration was added, its tools are now in
        // iterationHistory (rendered via TurnBody). Clear completedTools
        // so LiveIteration doesn't render them again alongside the
        // iterationHistory entry — prevents tool doubling.
        if (draft.iterationHistory.length > before) {
          draft.completedTools = []
          // The iteration's STREAM fields must clear together with the
          // history append. The backend's "iteration completed" event keeps
          // iteration at N (the advance event that used to be the ONLY place
          // clearing these arrives LATER) — so between the two events the
          // same reasoning/text rendered BOTH in the committed fold and the
          // live fold: the per-iteration-completion flicker (user report:
          // "每次新的 iter 完成都要闪烁一下").
          // Guard: only clear when the live area BELONGS to the committed
          // iteration (draft.iteration <= appended max). A gap-repair delta
          // can carry older iterations while the live area is already
          // streaming a NEWER iteration — clearing there would wipe the
          // current iteration's content.
          const appendedMax = opts.iterationHistory.reduce((m, it) => Math.max(m, it.iteration), 0)
          if (draft.iteration <= appendedMax) {
            draft.streamContent = ''
            draft.reasoningStreamContent = ''
            draft.genuiContent = ''
            draft.content = ''
            draft.lastReasoning = ''
            draft.streamingTools = []
            draft.activeTools = []
          }
        }
      }

      // ── todos: always update when present (including empty arrays).
      //  undefined = event carries no todo data → carry-forward.
      //  [] = todo_write([]) explicitly cleared todos → update to empty.
      if (opts.todos !== undefined) {
        draft.todos = opts.todos
      }
      // ── goal: update when present (null = cleared, undefined = carry-forward).
      if (opts.goal !== undefined) {
        draft.goal = opts.goal
      }
      // subAgents: merge when non-empty, REPLACE when empty array (new iteration
      // cleared them). mergeSubAgentTrees would keep stale subAgents from a
      // previous iteration forever — the new iteration's SubAgent calls will
      // populate fresh nodes, but old ones must be cleared first.
      if (opts.subAgents !== undefined) {
        if (opts.subAgents.length === 0) {
          draft.subAgents = []
        } else {
          draft.subAgents = mergeSubAgentTrees(draft.subAgents, opts.subAgents)
        }
      }

      // ── tokenUsage: carry-forward when not present (mirrors TUI behavior).
      //  Only update when a non-null tokenUsage is provided; null means "no data"
      //  in this event, preserving the previous value.
      if (opts.tokenUsage !== undefined && opts.tokenUsage !== null) {
        draft.tokenUsage = opts.tokenUsage
      }
      // streamStats: live per-LLM-call timing (TTFT/tokens-per-sec). Carry-forward
      // like tokenUsage — only update when a non-null value is provided.
      if (opts.streamStats !== undefined && opts.streamStats !== null) {
        draft.streamStats = opts.streamStats
      }
    })
  }

  /** Set iteration history directly (from history hydration). */
  setIterationHistory(history: WebIteration[]): void {
    this.mutate((draft) => {
      draft.iterationHistory = history
    })
  }

  /** Replace the whole progress (e.g. from history active_progress).
   *  iterationHistory is MERGED by iteration number (union) — not replaced —
   *  so a stale server snapshot can't clobber iterations already in the store
   *  from live SSE events or cache restoration.
   *  completedTools is filtered by current iteration (same as setStructured) —
   *  the server sends ALL completed tools across iterations, but only the
   *  current iteration's tools belong here (old iterations are in
   *  iterationHistory). Without this filter, LiveIteration's iteration-based
   *  filter removes old tools AND they're not in iterationHistory → disappear.
   *  lastIter and eventSeq are client-side tracking fields — NOT overwritten
   *  by server data. lastIter is computed from the merged iterationHistory
   *  (max iteration), eventSeq takes the max of current and incoming. */
  replace(next: Partial<ProgressSnapshot>): void {
    this.mutate((draft) => {
      // Filter completedTools by current iteration (mirrors setStructured)
      if (next.completedTools) {
        const currentIter = next.iteration ?? draft.iteration
        const filtered = currentIter > 0
          ? next.completedTools.filter((t) => t.iteration === undefined || t.iteration === currentIter)
          : next.completedTools
        draft.completedTools = dedupTools(filtered)
      }
      // Merge iterationHistory by iteration number (union)
      if (next.iterationHistory) {
        appendIterations(draft, next.iterationHistory)
        // On hydrate, completed_tools from active_progress may include tools
        // from completed iterations that are now in iterationHistory. Exclude
        // them by iteration number — they're rendered via TurnBody, not LiveIteration.
        const completedIterSet = new Set<number>()
        for (const iter of draft.iterationHistory) {
          completedIterSet.add(iter.iteration)
        }
        if (completedIterSet.size > 0) {
          draft.completedTools = draft.completedTools.filter(
            (t) => (t.iteration === undefined || t.iteration === null) || !completedIterSet.has(t.iteration),
          )
        }
        // Recompute lastIter from merged history so the delta push protocol
        // continues correctly (next SSE event knows which iterations exist).
        const maxIter = draft.iterationHistory.reduce((max, i) => Math.max(max, i.iteration), 0)
        if (maxIter > draft.lastIter) draft.lastIter = maxIter
      }
      // Assign remaining fields, but NEVER downgrade client-side tracking:
      // - eventSeq: MUST NOT be taken from the replaced snapshot — eventSeq is
      //   the SSE progress.seq watermark (per-Run counter), driven ONLY by live
      //   SSE events. active_progress.seq is the OLD Run's counter (can reach
      //   thousands); the NEXT Run's ProgressSeq restarts at 1. Taking the max
      //   freezes the new Run's events (seq <= eventSeq → stale-watermark drop
      //   → the new turn never renders — AGENTS.md "progressStore.replace()
      //   绝不能抬高 eventSeq"). Mirrors resetAndReplace (:487-495).
      // - lastIter: already computed above from merged iterationHistory
      // - todos: preserve existing — historyProgressToLive returns todos:[] when
      //   the server omits the field, which would overwrite cached todos
      //   (restored by the session-switch cache). todos are managed by
      //   setStructuredTools or the explicit `phase==='done'` replace path,
      //   not by the general replace/Object.assign.
      const { completedTools: _ct, iterationHistory: _ih, eventSeq: _es, lastIter: _li, todos: _td, ...rest } = next
      void _es
      Object.assign(draft, rest)
    })
  }

  dispose(): void {
    this.disposed = true
    this.cancelPendingNotify()
    this.listeners.clear()
  }

  /* ── internals ── */

  private scheduleNotify(): void {
    if (this.notifyQueued) return // already scheduled this frame
    this.notifyQueued = true
    frameScheduler.schedule(this.notifyTask)
  }

  /** Build a fresh immutable snapshot (shallow-copied top-level) and notify.
   *  Structured arrays (activeTools, completedTools, iterationHistory, subAgents)
   *  are copied by reference from `current` — they are only reassigned in `current`
   *  when content actually changes (e.g. `draft.activeTools = dedupTools(...)`),
   *  so stream-only mutations naturally keep the same reference. This means
   *  downstream useMemo (liveMessage, buildMessageRows) skips recompute
   *  automatically when these arrays haven't changed — no manual flag needed. */
  private flush(): void {
    if (this.disposed || !this.dirty) return
    this.dirty = false
    this.snapshot = {
      eventSeq: this.current.eventSeq,
      phase: this.current.phase,
      iteration: this.current.iteration,
      streamContent: this.current.streamContent,
      content: this.current.content,
      reasoningStreamContent: this.current.reasoningStreamContent,
      streaming: this.current.streaming,
      activeTools: this.current.activeTools,
      completedTools: this.current.completedTools,
      iterationHistory: this.current.iterationHistory,
      streamingTools: this.current.streamingTools,
      genuiContent: this.current.genuiContent,
      lastIter: this.current.lastIter,
      lastReasoning: this.current.lastReasoning,
      todos: this.current.todos,
      goal: this.current.goal ?? null,
      subAgents: this.current.subAgents,
      tokenUsage: this.current.tokenUsage,
      streamStats: this.current.streamStats,
      turnID: this.current.turnID,
    }
    this.assertInvariants()
    this.listeners.forEach((l) => l())
  }

  /** Development-only invariant assertions — the SINGLE choke point where every
   *  state mutation lands (all mutators go through mutate → flush). Any
   *  event-sequence bug (iteration regression, iterationHistory cleared
   *  mid-stream, phase/streaming inconsistency, cross-session pollution) will
   *  be caught HERE at the exact moment the state corrupts — never blocks
   *  rendering, just logs the violation so the next bug report comes with the
   *  precise corruption point instead of a vanished turn. */
  private assertInvariants(): void {
    if (typeof import.meta !== 'undefined' && import.meta.env?.PROD) return
    const s = this.current
    // iterationHistory iteration numbers must be strictly increasing (no dupes,
    // no rollback). Gaps are allowed (incremental deltas may be lost).
    let prevIter = 0
    for (const iter of s.iterationHistory) {
      if (iter.iteration <= prevIter) {
        console.error('[STORE_INVARIANT] iterationHistory not monotonic', {
          prev: prevIter,
          next: iter.iteration,
          lastIter: s.lastIter,
          phase: s.phase,
        })
        break
      }
      prevIter = iter.iteration
    }
    // lastIter must be >= the max iteration recorded in iterationHistory.
    const maxIter = s.iterationHistory.reduce((m, i) => Math.max(m, i.iteration), 0)
    if (s.lastIter > 0 && maxIter > s.lastIter) {
      console.error('[STORE_INVARIANT] lastIter behind iterationHistory', {
        lastIter: s.lastIter,
        maxIter,
        phase: s.phase,
      })
    }
    // phase='done' implies the turn ended — must not still be streaming.
    if (s.phase === 'done' && s.streaming) {
      console.error('[STORE_INVARIANT] phase=done but streaming=true', {
        phase: s.phase,
        streaming: s.streaming,
        lastIter: s.lastIter,
      })
    }
  }
}

/** Create an isolated progress store. Caller owns its lifetime (dispose). */
export function createProgressStore(): ProgressStore {
  return new ProgressStore()
}
