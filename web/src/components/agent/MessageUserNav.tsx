/**
 * MessageUserNav — Antigravity-style vertical dot-rail turn scrubber with
 * smart date folding and full-history jump (loaded + unloaded turns).
 *
 * - Desktop (`sm+`): sleek right-edge vertical dot rail. Recent / today's turns
 *   render as individual dots; earlier dates with multiple turns intelligently
 *   fold into compact date-cluster pills (hover to preview & pick any turn, or
 *   click to expand that day inline).
 * - Hovering any dot floats an editorial preview card (bold user prompt, muted
 *   assistant preview, "seq / total", and formatted timestamp).
 * - Clicking a loaded turn scrolls immediately; clicking an unloaded turn from
 *   the server outline triggers progressive older-page loading & jumps right to it.
 * - Compact outline button (`data-testid="message-user-nav"`) remains available
 *   for touch/mobile and quick keyboard/test access.
 */
import { memo, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { Calendar, ChevronRight, ListTree } from 'lucide-react'
import { cn } from '@/lib/utils'
import { fetchHistoryOutline, type HistoryTurnOutline } from './api'
import type { ChatMessage } from '@/types/agent'
import type { SessionSelector } from '@/types/shared'

const PREVIEW_HIDE_DELAY = 220
/** 可视首行 + 容差内视为 active（虚拟列表 overscan 不精确，容差防抖动）。 */
const ACTIVE_ANCHOR_ROWS = 2
/** 超过此轮数时，将更早日期（非最近一天）的多轮对话智能折叠成日期胶囊。 */
const SMART_FOLD_TURN_THRESHOLD = 16

export interface ScrubberTurn {
  /** 1-based global turn sequence number. */
  seq: number
  /** Server turn_id (0 if legacy/unstructured). */
  turnID: number
  /** Row index inside currently loaded `rows`, or -1 if not yet loaded. */
  rowIndex: number
  userText: string
  assistantText: string
  timestamp: string
  /** Local YYYY-MM-DD key, or '' if no timestamp. */
  dateKey: string
}

export type RailNode =
  | { kind: 'turn'; turn: ScrubberTurn }
  | { kind: 'date-cluster'; dateKey: string; label: string; turns: ScrubberTurn[] }

function toLocalDateKey(iso: string): string {
  if (!iso) return ''
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  const y = d.getFullYear()
  const m = String(d.getMonth() + 1).padStart(2, '0')
  const day = String(d.getDate()).padStart(2, '0')
  return `${y}-${m}-${day}`
}

function formatDateHeading(dateKey: string): string {
  if (!dateKey) return '更早'
  const today = toLocalDateKey(new Date().toISOString())
  if (dateKey === today) return '今天'
  const yesterday = toLocalDateKey(new Date(Date.now() - 86_400_000).toISOString())
  if (dateKey === yesterday) return '昨天'
  const parts = dateKey.split('-')
  if (parts.length !== 3) return dateKey
  const nowYear = String(new Date().getFullYear())
  const month = Number(parts[1])
  const day = Number(parts[2])
  return parts[0] === nowYear ? `${month}月${day}日` : `${parts[0]}年${month}月${day}日`
}

function formatTurnTimestamp(iso: string): string {
  if (!iso) return ''
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  const dateKey = toLocalDateKey(iso)
  const heading = formatDateHeading(dateKey)
  const hh = String(d.getHours()).padStart(2, '0')
  const mm = String(d.getMinutes()).padStart(2, '0')
  return `${heading} ${hh}:${mm}`
}

/** Build smart-folded rail nodes: latest day stays expanded as individual dots;
 *  earlier dates with >= 2 turns fold into compact date-cluster pills unless
 *  explicitly expanded by the user. */
export function buildSmartRailNodes(
  turns: readonly ScrubberTurn[],
  expandedDates: ReadonlySet<string>,
): RailNode[] {
  if (turns.length === 0) return []
  if (turns.length <= SMART_FOLD_TURN_THRESHOLD) {
    return turns.map((turn) => ({ kind: 'turn', turn }))
  }
  const latestDateKey = turns[turns.length - 1]?.dateKey ?? ''
  const nodes: RailNode[] = []
  let i = 0
  while (i < turns.length) {
    const dk = turns[i].dateKey
    let j = i + 1
    while (j < turns.length && turns[j].dateKey === dk) j++
    const group = turns.slice(i, j)
    const shouldFold =
      dk !== '' &&
      dk !== latestDateKey &&
      group.length >= 2 &&
      !expandedDates.has(dk)
    if (shouldFold) {
      nodes.push({
        kind: 'date-cluster',
        dateKey: dk,
        label: formatDateHeading(dk),
        turns: group,
      })
    } else {
      for (const turn of group) nodes.push({ kind: 'turn', turn })
    }
    i = j
  }
  return nodes
}

/** Extract loaded turn previews from in-memory `rows`. */
function extractLoadedTurns(rows: ChatMessage[], userRowIndexes: number[]): ScrubberTurn[] {
  return userRowIndexes.map((rowIndex, k) => {
    const nextUserRow = k + 1 < userRowIndexes.length ? userRowIndexes[k + 1] : rows.length
    const userRow = rows[rowIndex]
    let assistantText = ''
    for (let i = rowIndex + 1; i < nextUserRow && i < rows.length; i++) {
      if (rows[i].role === 'assistant' && rows[i].content) {
        assistantText = rows[i].content
        break
      }
    }
    const ts = userRow?.timestamp ?? ''
    return {
      seq: k + 1,
      turnID: userRow?.turnID ?? 0,
      rowIndex,
      userText: userRow?.content ?? '',
      assistantText,
      timestamp: ts,
      dateKey: toLocalDateKey(ts),
    }
  })
}

interface Props {
  rows: ChatMessage[]
  /** user turn 行号索引（升序，来自 MessageList 的 userMessageIndices）。 */
  userRowIndexes: number[]
  /** virtualizer 可视首行（active 跟随锚点）。 */
  visibleStart: number
  /** 跳转已加载行回调（pauseFollowing + scrollToIndex(rowIndex, align start)）。 */
  onNavigate: (rowIndex: number) => void
  /** 跳转未加载历史轮次（触发渐进加载并定位到 turnID）。 */
  onJumpToTurn?: (turnID: number) => void
  /** 当前会话标识（提供时自动拉取全量会话大纲，支持跳转未加载历史）。 */
  session?: SessionSelector | null
}

type HoveredTarget =
  | { kind: 'turn'; turn: ScrubberTurn; anchorY: number }
  | { kind: 'cluster'; dateKey: string; label: string; turns: ScrubberTurn[]; anchorY: number }

export const MessageUserNav = memo(function MessageUserNav({
  rows,
  userRowIndexes,
  visibleStart,
  onNavigate,
  onJumpToTurn,
  session = null,
}: Props) {
  const hideTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const panelRef = useRef<HTMLDivElement>(null)
  const itemRefs = useRef(new Map<number, HTMLButtonElement>())
  const rootRef = useRef<HTMLDivElement>(null)
  const railRef = useRef<HTMLDivElement>(null)

  const [open, setOpen] = useState(false)
  const [hoveredTarget, setHoveredTarget] = useState<HoveredTarget | null>(null)
  const [expandedDates, setExpandedDates] = useState<Set<string>>(() => new Set())
  const [remoteOutline, setRemoteOutline] = useState<{
    sessionKey: string
    turns: HistoryTurnOutline[]
    total: number
  } | null>(null)

  const sessionKey = session?.channel && session?.chatID ? `${session.channel}:${session.chatID}` : ''

  // Fetch lightweight full-session turn outline whenever session changes or
  // user turn count grows (e.g. after sending a new message).
  const loadedUserCount = userRowIndexes.length
  useEffect(() => {
    if (!session?.channel || !session?.chatID) return
    let cancelled = false
    const key = `${session.channel}:${session.chatID}`
    void fetchHistoryOutline(session, 200)
      .then((res) => {
        if (cancelled) return
        setRemoteOutline({ sessionKey: key, turns: res.turns, total: res.total })
      })
      .catch(() => {
        // Offline / unsupported backend — fall back seamlessly to loaded turns.
      })
    return () => {
      cancelled = true
    }
  }, [session, loadedUserCount])

  // Loaded turns (always up-to-date for live & in-memory messages).
  const loadedTurns = useMemo(
    () => extractLoadedTurns(rows, userRowIndexes),
    [rows, userRowIndexes],
  )

  // Merge remote full-session outline with loaded turns so unloaded history is
  // visible & clickable while loaded turns keep exact `rowIndex` + live previews.
  const allTurns = useMemo<ScrubberTurn[]>(() => {
    if (!remoteOutline || remoteOutline.sessionKey !== sessionKey || remoteOutline.turns.length === 0) {
      return loadedTurns
    }
    const loadedByTurnID = new Map<number, ScrubberTurn>()
    for (const lt of loadedTurns) {
      if (lt.turnID > 0) loadedByTurnID.set(lt.turnID, lt)
    }
    const seenTurnIDs = new Set<number>()
    const merged: ScrubberTurn[] = remoteOutline.turns.map((rt) => {
      const hit = rt.turn_id > 0 ? loadedByTurnID.get(rt.turn_id) : undefined
      if (rt.turn_id > 0) seenTurnIDs.add(rt.turn_id)
      const ts = hit?.timestamp || rt.timestamp || ''
      return {
        seq: rt.seq,
        turnID: rt.turn_id,
        rowIndex: hit ? hit.rowIndex : -1,
        userText: hit?.userText || rt.user_text || '',
        assistantText: hit?.assistantText || rt.assistant_text || '',
        timestamp: ts,
        dateKey: toLocalDateKey(ts),
      }
    })
    // Append any brand-new optimistic/live loaded turns not yet reflected in remoteOutline.
    let maxSeq = merged.length > 0 ? merged[merged.length - 1].seq : 0
    for (const lt of loadedTurns) {
      if (lt.turnID > 0 && seenTurnIDs.has(lt.turnID)) continue
      if (lt.turnID === 0 && merged.some((m) => m.userText === lt.userText && m.timestamp === lt.timestamp)) continue
      maxSeq += 1
      merged.push({ ...lt, seq: maxSeq })
    }
    return merged
  }, [remoteOutline, sessionKey, loadedTurns])

  const totalCount = useMemo(() => {
    if (remoteOutline && remoteOutline.sessionKey === sessionKey && remoteOutline.total > allTurns.length) {
      return remoteOutline.total
    }
    return allTurns.length
  }, [remoteOutline, sessionKey, allTurns.length])

  // Active turn seq: latest loaded turn at or before visibleStart + tolerance.
  const activeSeq = useMemo(() => {
    let activeRowIdx = -1
    for (const idx of userRowIndexes) {
      if (idx <= visibleStart + ACTIVE_ANCHOR_ROWS) activeRowIdx = idx
      else break
    }
    if (activeRowIdx < 0) return 0
    const found = allTurns.find((t) => t.rowIndex === activeRowIdx)
    return found?.seq ?? 0
  }, [userRowIndexes, visibleStart, allTurns])

  const railNodes = useMemo(
    () => buildSmartRailNodes(allTurns, expandedDates),
    [allTurns, expandedDates],
  )

  const cancelHide = useCallback(() => {
    if (hideTimerRef.current) {
      clearTimeout(hideTimerRef.current)
      hideTimerRef.current = null
    }
  }, [])

  const scheduleHide = useCallback(() => {
    cancelHide()
    hideTimerRef.current = setTimeout(() => {
      hideTimerRef.current = null
      setHoveredTarget(null)
    }, PREVIEW_HIDE_DELAY)
  }, [cancelHide])

  useEffect(() => () => cancelHide(), [cancelHide])

  useEffect(() => {
    if (!open) return
    const onPointerDown = (e: PointerEvent) => {
      if (rootRef.current && !rootRef.current.contains(e.target as Node)) {
        setOpen(false)
      }
    }
    document.addEventListener('pointerdown', onPointerDown)
    return () => document.removeEventListener('pointerdown', onPointerDown)
  }, [open])

  // Auto-scroll full outline panel to active item when opened.
  useEffect(() => {
    if (!open || activeSeq <= 0) return
    const panel = panelRef.current
    const item = itemRefs.current.get(activeSeq)
    if (!panel || !item) return
    const target = item.offsetTop - (panel.clientHeight - item.offsetHeight) / 2
    panel.scrollTop = Math.max(0, target)
  }, [open, activeSeq])

  const handleSelectTurn = useCallback(
    (turn: ScrubberTurn) => {
      if (turn.rowIndex >= 0) {
        onNavigate(turn.rowIndex)
      } else if (turn.turnID > 0 && onJumpToTurn) {
        onJumpToTurn(turn.turnID)
      }
      setOpen(false)
      setHoveredTarget(null)
    },
    [onNavigate, onJumpToTurn],
  )

  const toggleDateExpanded = useCallback((dateKey: string) => {
    setExpandedDates((prev) => {
      const next = new Set(prev)
      if (next.has(dateKey)) next.delete(dateKey)
      else next.add(dateKey)
      return next
    })
  }, [])

  const computeAnchorY = useCallback((el: HTMLElement): number => {
    const railRect = railRef.current?.getBoundingClientRect()
    const elRect = el.getBoundingClientRect()
    if (!railRect) return 0
    return elRect.top - railRect.top + elRect.height / 2
  }, [])

  if (allTurns.length < 2) return null

  return (
    <div ref={rootRef} className="pointer-events-none absolute inset-y-0 right-0 z-10 flex flex-col items-end">
      {/* Compact outline button (top-right, touch/mobile + quick full-list access) */}
      <div className="pointer-events-auto relative mr-2.5 mt-2">
        <button
          type="button"
          data-testid="message-user-nav"
          aria-label="用户消息导航"
          title="历史消息导航"
          onClick={() => setOpen((v) => !v)}
          className={cn(
            'flex size-7 cursor-pointer items-center justify-center rounded-lg border border-transparent text-text-muted transition-colors',
            open
              ? 'border-border-subtle bg-bg-elevated text-text-primary shadow-[var(--shadow-sm)]'
              : 'opacity-50 hover:border-border-subtle hover:bg-bg-elevated/90 hover:text-text-primary hover:opacity-100',
          )}
        >
          <ListTree className="size-3.5" />
        </button>

        {open && (
          <div
            ref={panelRef}
            data-testid="message-user-nav-panel"
            className="absolute right-0 top-9 z-20 max-h-[62vh] w-[min(21rem,calc(100vw-1.5rem))] overflow-y-auto rounded-xl border border-border-subtle bg-bg-elevated p-1.5 shadow-[var(--shadow-elevated)]"
          >
            <div className="flex items-center justify-between px-2.5 pb-1.5 pt-1 text-[10.5px] font-medium text-text-muted">
              <span>对话大纲</span>
              <span className="tabular-nums">{totalCount} 轮</span>
            </div>
            {allTurns.map((turn, idx) => {
              const prevDate = idx > 0 ? allTurns[idx - 1].dateKey : ''
              const showDateDivider = turn.dateKey !== '' && turn.dateKey !== prevDate
              const isActive = activeSeq === turn.seq
              return (
                <div key={`${turn.seq}-${turn.turnID}`}>
                  {showDateDivider && (
                    <div className="mt-1.5 flex items-center gap-1.5 px-2.5 py-1 text-[10px] font-medium text-text-muted/80">
                      <Calendar className="size-2.5 shrink-0" />
                      <span>{formatDateHeading(turn.dateKey)}</span>
                    </div>
                  )}
                  <button
                    type="button"
                    data-user-nav-item={turn.seq}
                    data-active={isActive ? '' : undefined}
                    ref={(el) => {
                      if (el) itemRefs.current.set(turn.seq, el)
                      else itemRefs.current.delete(turn.seq)
                    }}
                    onClick={() => handleSelectTurn(turn)}
                    className={cn(
                      'block w-full cursor-pointer rounded-lg px-2.5 py-2 text-left transition-colors',
                      isActive ? 'bg-text-primary/[0.07]' : 'hover:bg-text-primary/[0.04]',
                    )}
                  >
                    <div className="flex items-baseline gap-1.5">
                      <span className="font-mono text-[10px] tabular-nums text-text-muted">
                        {String(turn.seq).padStart(2, '0')}
                      </span>
                      <span className="line-clamp-2 min-w-0 flex-1 break-all text-[12px] font-medium text-text-primary">
                        {turn.userText || '(empty)'}
                      </span>
                    </div>
                    {turn.assistantText && (
                      <p className="mt-0.5 line-clamp-1 pl-5 text-[10.5px] text-text-muted">
                        {turn.assistantText}
                      </p>
                    )}
                  </button>
                </div>
              )
            })}
          </div>
        )}
      </div>

      {/* Antigravity-style vertical dot rail (desktop sm+) */}
      <div
        ref={railRef}
        data-testid="turn-dot-rail"
        className="pointer-events-auto relative my-auto mr-2.5 hidden max-h-[68vh] flex-col items-center justify-center py-2 sm:flex"
        onMouseLeave={scheduleHide}
      >
        <div className="flex max-h-[64vh] flex-col items-center gap-1 overflow-y-auto px-1 py-1 [scrollbar-width:none] [&::-webkit-scrollbar]:hidden">
          {railNodes.map((node) => {
            if (node.kind === 'date-cluster') {
              const containsActive = node.turns.some((t) => t.seq === activeSeq)
              const isHovered = hoveredTarget?.kind === 'cluster' && hoveredTarget.dateKey === node.dateKey
              return (
                <button
                  key={`cluster-${node.dateKey}`}
                  type="button"
                  data-testid={`dot-rail-cluster-${node.dateKey}`}
                  aria-label={`${node.label} (${node.turns.length} 轮)`}
                  onMouseEnter={(e) => {
                    cancelHide()
                    setHoveredTarget({
                      kind: 'cluster',
                      dateKey: node.dateKey,
                      label: node.label,
                      turns: node.turns,
                      anchorY: computeAnchorY(e.currentTarget),
                    })
                  }}
                  onClick={() => toggleDateExpanded(node.dateKey)}
                  className="group flex h-4 w-4 shrink-0 cursor-pointer items-center justify-center rounded-sm focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-accent/50"
                >
                  <span
                    className={cn(
                      'block w-[4px] rounded-full transition-all duration-150',
                      containsActive || isHovered
                        ? 'h-3.5 bg-text-primary'
                        : 'h-2.5 bg-text-muted/35 group-hover:h-3 group-hover:bg-text-secondary',
                    )}
                  />
                </button>
              )
            }

            const { turn } = node
            const isActive = activeSeq === turn.seq
            const isHovered = hoveredTarget?.kind === 'turn' && hoveredTarget.turn.seq === turn.seq
            const isUnloaded = turn.rowIndex < 0
            return (
              <button
                key={`dot-${turn.seq}-${turn.turnID}`}
                type="button"
                data-dot-rail-turn={turn.seq}
                data-active={isActive ? '' : undefined}
                aria-label={`跳转到第 ${turn.seq} 轮`}
                onMouseEnter={(e) => {
                  cancelHide()
                  setHoveredTarget({
                    kind: 'turn',
                    turn,
                    anchorY: computeAnchorY(e.currentTarget),
                  })
                }}
                onClick={() => handleSelectTurn(turn)}
                className="group flex size-3.5 shrink-0 cursor-pointer items-center justify-center rounded-sm focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-accent/50"
              >
                <span
                  className={cn(
                    'block rounded-full transition-all duration-150',
                    isActive
                      ? 'size-[7px] bg-text-primary shadow-[0_0_0_2px_var(--bg-primary)]'
                      : isHovered
                        ? 'size-[6px] bg-text-primary/80'
                        : isUnloaded
                          ? 'size-[4.5px] bg-text-muted/25 group-hover:size-[6px] group-hover:bg-text-secondary'
                          : 'size-[5px] bg-text-muted/40 group-hover:size-[6px] group-hover:bg-text-secondary',
                  )}
                />
              </button>
            )
          })}
        </div>

        {/* Floating Antigravity editorial preview card to the left of the rail */}
        {hoveredTarget && !open && (
          <div
            data-testid="dot-rail-preview"
            onMouseEnter={cancelHide}
            onMouseLeave={scheduleHide}
            style={{
              top: `${Math.max(0, hoveredTarget.anchorY)}px`,
              transform: 'translateY(-50%)',
            }}
            className="absolute right-7 z-30 w-[308px] rounded-xl border border-border-subtle bg-bg-elevated p-3.5 shadow-[var(--shadow-elevated)]"
          >
            {hoveredTarget.kind === 'turn' ? (
              <button
                type="button"
                onClick={() => handleSelectTurn(hoveredTarget.turn)}
                className="block w-full cursor-pointer text-left"
              >
                <div className="line-clamp-2 text-[13px] font-semibold leading-snug text-text-primary">
                  {hoveredTarget.turn.userText || '(empty)'}
                </div>
                {hoveredTarget.turn.assistantText && (
                  <p className="mt-1.5 line-clamp-3 text-[12px] leading-relaxed text-text-secondary">
                    {hoveredTarget.turn.assistantText}
                  </p>
                )}
                <div className="mt-2.5 flex items-center justify-between border-t border-border-subtle/70 pt-2 text-[11px] tabular-nums text-text-muted">
                  <span className="flex items-center gap-1.5">
                    <span>
                      {hoveredTarget.turn.seq} / {totalCount}
                    </span>
                    {hoveredTarget.turn.rowIndex < 0 && (
                      <span className="rounded bg-text-primary/[0.06] px-1 py-px text-[10px] text-text-secondary">
                        点击加载
                      </span>
                    )}
                  </span>
                  <span>{formatTurnTimestamp(hoveredTarget.turn.timestamp)}</span>
                </div>
              </button>
            ) : (
              <div>
                <div className="mb-2 flex items-center justify-between border-b border-border-subtle/70 pb-2">
                  <div className="flex items-center gap-1.5 text-[12px] font-semibold text-text-primary">
                    <Calendar className="size-3.5 text-text-muted" />
                    <span>{hoveredTarget.label}</span>
                    <span className="font-normal text-text-muted">· {hoveredTarget.turns.length} 轮</span>
                  </div>
                  <button
                    type="button"
                    onClick={() => toggleDateExpanded(hoveredTarget.dateKey)}
                    className="inline-flex cursor-pointer items-center gap-0.5 rounded-md px-1.5 py-0.5 text-[10.5px] font-medium text-text-secondary transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
                  >
                    <span>展开</span>
                    <ChevronRight className="size-3" />
                  </button>
                </div>
                <div className="flex max-h-[220px] flex-col gap-0.5 overflow-y-auto">
                  {hoveredTarget.turns.map((t) => (
                    <button
                      key={t.seq}
                      type="button"
                      onClick={() => handleSelectTurn(t)}
                      className="flex w-full cursor-pointer items-baseline gap-2 rounded-lg px-2 py-1.5 text-left transition-colors hover:bg-text-primary/[0.05]"
                    >
                      <span className="shrink-0 font-mono text-[10px] tabular-nums text-text-muted">
                        {String(t.seq).padStart(2, '0')}
                      </span>
                      <span className="min-w-0 flex-1 truncate text-[12px] text-text-primary">
                        {t.userText || '(empty)'}
                      </span>
                      <span className="shrink-0 font-mono text-[10px] tabular-nums text-text-muted">
                        {t.timestamp ? formatTurnTimestamp(t.timestamp).split(' ').pop() : ''}
                      </span>
                    </button>
                  ))}
                </div>
              </div>
            )}
          </div>
        )}
      </div>
    </div>
  )
})
