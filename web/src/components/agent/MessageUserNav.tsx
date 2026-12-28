/**
 * MessageUserNav — Antigravity-style paginated vertical dot-rail turn scrubber
 * with smart date folding, inline collapse, and full-history jump.
 *
 * - Desktop (`sm+`): sleek right-edge vertical dot rail with clean page controls
 *   (▲ / page / ▼ + wheel paging) when nodes exceed PAGE_SIZE.
 * - Smart date folding: latest day renders as individual dots; earlier dates
 *   with >= 2 turns fold into compact date-cluster pills. Expanding a date adds
 *   a subtle inline collapse cap + a "收起当日" button inside the preview card,
 *   and immediately clears the stale hover card so layout never glitches.
 * - Hovering any dot floats an editorial preview card clamped within the rail.
 * - Clicking a loaded turn scrolls immediately; clicking an unloaded turn from
 *   the server outline triggers progressive older-page loading & jumps right to it.
 */
import { memo, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { Calendar, ChevronDown, ChevronRight, ChevronUp, ListTree, Loader2, Minimize2 } from 'lucide-react'
import { cn } from '@/lib/utils'
import { fetchHistoryOutline, type HistoryTurnOutline } from './api'
import type { ChatMessage } from '@/types/agent'
import type { SessionSelector } from '@/types/shared'

const PREVIEW_HIDE_DELAY = 220
/** 超过此轮数时，将更早日期（非最近一天）的多轮对话智能折叠成日期胶囊。 */
const SMART_FOLD_TURN_THRESHOLD = 16
/** 侧边圆点轨每页最多显示的节点数，超出自动翻页（默认停在最新页）。 */
export const RAIL_PAGE_SIZE = 18

export interface ScrubberTurn {
  /** 1-based global turn sequence number. */
  seq: number
  /** Server turn_id (0 if legacy/unstructured). */
  turnID: number
  /** Server DB row id (used for dynamic cursor pagination and legacy jump fallback). */
  dbID: number
  /** Row index inside currently loaded `rows`, or -1 if not yet loaded. */
  rowIndex: number
  userText: string
  assistantText: string
  timestamp: string
  /** Local YYYY-MM-DD key, or '' if no timestamp. */
  dateKey: string
}

export type RailNode =
  | { kind: 'turn'; turn: ScrubberTurn; expandedDateKey?: string }
  | { kind: 'date-cluster'; dateKey: string; label: string; turns: ScrubberTurn[] }
  | { kind: 'date-collapse'; dateKey: string; label: string; count: number }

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
 *  explicitly expanded by the user (in which case a collapse cap is inserted). */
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
    const isFoldablePastDate = dk !== '' && dk !== latestDateKey && group.length >= 2
    if (isFoldablePastDate && !expandedDates.has(dk)) {
      nodes.push({
        kind: 'date-cluster',
        dateKey: dk,
        label: formatDateHeading(dk),
        turns: group,
      })
    } else if (isFoldablePastDate && expandedDates.has(dk)) {
      nodes.push({
        kind: 'date-collapse',
        dateKey: dk,
        label: formatDateHeading(dk),
        count: group.length,
      })
      for (const turn of group) {
        nodes.push({ kind: 'turn', turn, expandedDateKey: dk })
      }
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
      dbID: userRow?.dbID ?? 0,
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
  /** 跳转未加载历史轮次（触发渐进加载并定位到 turnID / dbID）。 */
  onJumpToTurn?: (target: { turnID: number; dbID?: number }) => void
  /** 当前会话标识（提供时自动拉取全量会话大纲，支持跳转未加载历史）。 */
  session?: SessionSelector | null
}

type HoveredTarget =
  | { kind: 'turn'; turn: ScrubberTurn; expandedDateKey?: string; anchorY: number }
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
  /** Manual page override (0-based, null = follow latest / active page). */
  const [manualPage, setManualPage] = useState<number | null>(null)
  const [remoteOutline, setRemoteOutline] = useState<{
    sessionKey: string
    turns: HistoryTurnOutline[]
    total: number
    hasMore: boolean
  } | null>(null)
  const [loadingOlderOutline, setLoadingOlderOutline] = useState(false)

  const sessionKey = session?.channel && session?.chatID ? `${session.channel}:${session.chatID}` : ''
  const sessionRef = useRef(session)
  sessionRef.current = session

  // Reset pagination & expanded dates when switching sessions.
  const prevSessionKeyRef = useRef(sessionKey)
  useEffect(() => {
    if (prevSessionKeyRef.current !== sessionKey) {
      prevSessionKeyRef.current = sessionKey
      setManualPage(null)
      setExpandedDates(new Set())
      setHoveredTarget(null)
      setLoadingOlderOutline(false)
    }
  }, [sessionKey])

  const loadedUserCount = userRowIndexes.length
  const latestLoadedTurnID = useMemo(() => {
    for (let i = rows.length - 1; i >= 0; i--) {
      const tid = rows[i]?.turnID ?? 0
      if (tid > 0 && tid < Number.MAX_SAFE_INTEGER) return tid
    }
    return 0
  }, [rows])
  useEffect(() => {
    const currentSession = sessionRef.current
    if (!sessionKey || !currentSession?.channel || !currentSession?.chatID) return
    let cancelled = false
    const key = sessionKey
    void fetchHistoryOutline(currentSession, { limit: 60 })
      .then((res) => {
        if (cancelled) return
        setRemoteOutline((prev) => {
          // Preserve any older pages already dynamically loaded for this same session.
          if (prev && prev.sessionKey === key && prev.turns.length > 0 && res.turns.length > 0) {
            const freshByID = new Map(res.turns.map((t) => [t.db_id, t]))
            const older = prev.turns.filter((t) => !freshByID.has(t.db_id) && t.db_id < res.turns[0].db_id)
            return {
              sessionKey: key,
              turns: [...older, ...res.turns],
              total: res.total,
              hasMore: older.length > 0 ? prev.hasMore : res.hasMore,
            }
          }
          return { sessionKey: key, turns: res.turns, total: res.total, hasMore: res.hasMore }
        })
      })
      .catch(() => {
        // Offline / unsupported backend — fall back seamlessly to loaded turns.
      })
    return () => {
      cancelled = true
    }
  }, [sessionKey, loadedUserCount, latestLoadedTurnID])

  const hasMoreOutline = Boolean(
    remoteOutline && remoteOutline.sessionKey === sessionKey && remoteOutline.hasMore,
  )

  const loadOlderOutline = useCallback(async () => {
    if (!session?.channel || !session?.chatID || loadingOlderOutline) return
    if (!remoteOutline || remoteOutline.sessionKey !== sessionKey || !remoteOutline.hasMore) return
    const oldestDBID = remoteOutline.turns[0]?.db_id ?? 0
    if (oldestDBID <= 0) return
    setLoadingOlderOutline(true)
    const key = sessionKey
    try {
      const res = await fetchHistoryOutline(session, { limit: 60, beforeID: oldestDBID })
      if (res.turns.length > 0) {
        setRemoteOutline((prev) => {
          if (!prev || prev.sessionKey !== key) return prev
          const existingIDs = new Set(prev.turns.map((t) => t.db_id))
          const freshOlder = res.turns.filter((t) => !existingIDs.has(t.db_id))
          return {
            sessionKey: key,
            turns: [...freshOlder, ...prev.turns],
            total: Math.max(prev.total, res.total),
            hasMore: res.hasMore,
          }
        })
        // Keep the user viewing the newly fetched older page (page 0).
        setManualPage(0)
      } else {
        setRemoteOutline((prev) => (prev && prev.sessionKey === key ? { ...prev, hasMore: false } : prev))
      }
    } catch {
      // Ignore transient network error; user can click prev again.
    } finally {
      setLoadingOlderOutline(false)
    }
  }, [session, sessionKey, remoteOutline, loadingOlderOutline])

  const loadedTurns = useMemo(
    () => extractLoadedTurns(rows, userRowIndexes),
    [rows, userRowIndexes],
  )

  // Map every loaded turnID -> best rowIndex in `rows` (preferring its user row,
  // falling back to its assistant row when the user row is folded away by
  // `RegionsBefore > 0` or omitted in an assistant-only / live-adopted turn).
  const loadedRowIndexByTurnID = useMemo(() => {
    const map = new Map<number, number>()
    for (let i = 0; i < rows.length; i++) {
      const r = rows[i]
      const tid = r?.turnID ?? 0
      if (tid <= 0 || tid >= Number.MAX_SAFE_INTEGER) continue
      if (r.role === 'user') {
        if (!map.has(tid) || rows[map.get(tid)!]?.role !== 'user') {
          map.set(tid, i)
        }
      } else if (!map.has(tid)) {
        map.set(tid, i)
      }
    }
    return map
  }, [rows])

  const allTurns = useMemo<ScrubberTurn[]>(() => {
    if (!remoteOutline || remoteOutline.sessionKey !== sessionKey || remoteOutline.turns.length === 0) {
      return loadedTurns
    }
    const loadedByTurnID = new Map<number, ScrubberTurn>()
    const loadedByDBID = new Map<number, ScrubberTurn>()
    for (const lt of loadedTurns) {
      if (lt.turnID > 0) loadedByTurnID.set(lt.turnID, lt)
      if (lt.dbID > 0) loadedByDBID.set(lt.dbID, lt)
    }
    const seenTurnIDs = new Set<number>()
    const seenDBIDs = new Set<number>()
    let maxRemoteTurnID = 0
    let maxRemoteDBID = 0
    const merged: ScrubberTurn[] = remoteOutline.turns.map((rt) => {
      const hitByDB = rt.db_id > 0 ? loadedByDBID.get(rt.db_id) : undefined
      const rawHitByTurn = rt.turn_id > 0 ? loadedByTurnID.get(rt.turn_id) : undefined
      const hitByTurn =
        rawHitByTurn && (rawHitByTurn.dbID === 0 || rt.db_id === 0 || rawHitByTurn.dbID === rt.db_id)
          ? rawHitByTurn
          : undefined
      const hit = hitByDB ?? hitByTurn
      const fallbackRowIndex = hit ? hit.rowIndex : (rt.turn_id > 0 ? (loadedRowIndexByTurnID.get(rt.turn_id) ?? -1) : -1)
      if (rt.turn_id > 0) {
        seenTurnIDs.add(rt.turn_id)
        if (rt.turn_id > maxRemoteTurnID) maxRemoteTurnID = rt.turn_id
      }
      if (rt.db_id > 0) {
        seenDBIDs.add(rt.db_id)
        if (rt.db_id > maxRemoteDBID) maxRemoteDBID = rt.db_id
      }
      const ts = rt.timestamp || hit?.timestamp || ''
      return {
        seq: rt.seq,
        turnID: rt.turn_id,
        dbID: rt.db_id,
        rowIndex: fallbackRowIndex,
        userText: rt.user_text || hit?.userText || '',
        assistantText: rt.assistant_text || hit?.assistantText || '',
        timestamp: ts,
        dateKey: toLocalDateKey(ts),
      }
    })
    // Only append genuinely NEWER live/optimistic turns beyond the remote outline tail;
    // NEVER append older jumped/paginated loaded turns at the tail (which caused seq > total).
    let maxSeq = merged.length > 0 ? merged[merged.length - 1].seq : 0
    for (const lt of loadedTurns) {
      if (lt.turnID > 0 && seenTurnIDs.has(lt.turnID)) continue
      if (lt.dbID > 0 && seenDBIDs.has(lt.dbID)) continue
      const isNewerStructured = lt.turnID > 0 && maxRemoteTurnID > 0 && lt.turnID > maxRemoteTurnID
      const isNewerByDB = lt.dbID > 0 && maxRemoteDBID > 0 && lt.dbID > maxRemoteDBID
      const isOptimisticLive = lt.turnID === 0 && lt.dbID === 0 && !merged.some((m) => m.userText === lt.userText && m.timestamp === lt.timestamp)
      if (!isNewerStructured && !isNewerByDB && !isOptimisticLive) continue
      maxSeq += 1
      merged.push({ ...lt, seq: maxSeq })
    }
    return merged
  }, [remoteOutline, sessionKey, loadedTurns, loadedRowIndexByTurnID])

  const totalCount = useMemo(() => {
    const tailSeq = allTurns.length > 0 ? allTurns[allTurns.length - 1].seq : 0
    const remoteTotal = remoteOutline && remoteOutline.sessionKey === sessionKey ? remoteOutline.total : 0
    return Math.max(remoteTotal, tailSeq, allTurns.length)
  }, [remoteOutline, sessionKey, allTurns])

  const activeSeq = useMemo(() => {
    if (rows.length === 0 || allTurns.length === 0) return 0
    const clampedStart = Math.max(0, Math.min(visibleStart, rows.length - 1))
    // Resolve active turn directly from the anchored viewport row (walking backward
    // across standalone/turnless rows). This stays accurate even when a loaded turn
    // has no user row in `rows` (e.g. folded `RegionsBefore > 0` long turns).
    for (let i = clampedStart; i >= 0; i--) {
      const r = rows[i]
      if (!r) continue
      const tid = r.turnID
      if (tid > 0 && tid < Number.MAX_SAFE_INTEGER) {
        let byTurn: ScrubberTurn | undefined
        for (const t of allTurns) {
          if (t.turnID !== tid) continue
          if (r.dbID && t.dbID === r.dbID) return t.seq
          byTurn = t
        }
        if (byTurn) return byTurn.seq
      }
      const byRow = allTurns.find((t) => t.rowIndex === i)
      if (byRow) return byRow.seq
    }
    return 0
  }, [rows, visibleStart, allTurns])

  // When the user scrolls to a different turn in the viewport, release any
  // previous manual rail page override so the dot rail tracks the active turn.
  const prevActiveSeqRef = useRef(activeSeq)
  useEffect(() => {
    if (activeSeq > 0 && prevActiveSeqRef.current !== activeSeq) {
      setManualPage(null)
    }
    prevActiveSeqRef.current = activeSeq
  }, [activeSeq])

  const railNodes = useMemo(
    () => buildSmartRailNodes(allTurns, expandedDates),
    [allTurns, expandedDates],
  )

  // Pagination: slice railNodes into pages of RAIL_PAGE_SIZE (latest page last).
  const totalPages = Math.max(1, Math.ceil(railNodes.length / RAIL_PAGE_SIZE))
  const activeNodePage = useMemo(() => {
    if (activeSeq <= 0) return totalPages - 1
    const idx = railNodes.findIndex((n) =>
      n.kind === 'turn'
        ? n.turn.seq === activeSeq
        : n.kind === 'date-cluster'
          ? n.turns.some((t) => t.seq === activeSeq)
          : false,
    )
    if (idx < 0) return totalPages - 1
    return Math.floor(idx / RAIL_PAGE_SIZE)
  }, [railNodes, activeSeq, totalPages])

  const currentPage = useMemo(() => {
    const raw = manualPage ?? activeNodePage
    return Math.max(0, Math.min(totalPages - 1, raw))
  }, [manualPage, activeNodePage, totalPages])

  const pagedNodes = useMemo(() => {
    const start = currentPage * RAIL_PAGE_SIZE
    return railNodes.slice(start, start + RAIL_PAGE_SIZE)
  }, [railNodes, currentPage])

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
      } else if ((turn.turnID > 0 || turn.dbID > 0) && onJumpToTurn) {
        onJumpToTurn({ turnID: turn.turnID, dbID: turn.dbID })
      }
      setOpen(false)
      setHoveredTarget(null)
    },
    [onNavigate, onJumpToTurn],
  )

  // Always clear hoveredTarget immediately when expanding/collapsing a date so
  // no stale floating preview card lingers at the old anchorY.
  const toggleDateExpanded = useCallback((dateKey: string) => {
    cancelHide()
    setHoveredTarget(null)
    setExpandedDates((prev) => {
      const next = new Set(prev)
      if (next.has(dateKey)) next.delete(dateKey)
      else next.add(dateKey)
      return next
    })
  }, [cancelHide])

  const goPage = useCallback(
    (delta: number) => {
      cancelHide()
      setHoveredTarget(null)
      if (delta < 0 && currentPage <= 0 && hasMoreOutline) {
        void loadOlderOutline()
        return
      }
      setManualPage((prev) => {
        const base = prev ?? activeNodePage
        return Math.max(0, Math.min(totalPages - 1, base + delta))
      })
    },
    [cancelHide, currentPage, hasMoreOutline, loadOlderOutline, activeNodePage, totalPages],
  )

  const computeAnchorY = useCallback((el: HTMLElement): number => {
    const railRect = railRef.current?.getBoundingClientRect()
    const elRect = el.getBoundingClientRect()
    if (!railRect) return 0
    const raw = elRect.top - railRect.top + elRect.height / 2
    // Clamp inside rail bounds so preview cards never clip off top/bottom edges.
    const pad = Math.min(56, railRect.height / 2)
    return Math.max(pad, Math.min(railRect.height - pad, raw))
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
          onClick={() => {
            setHoveredTarget(null)
            setOpen((v) => !v)
          }}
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
            {hasMoreOutline && (
              <button
                type="button"
                data-testid="outline-load-older"
                disabled={loadingOlderOutline}
                onClick={() => void loadOlderOutline()}
                className="mb-1 flex w-full cursor-pointer items-center justify-center gap-1.5 rounded-lg border border-border-subtle bg-bg-secondary/70 px-2.5 py-1.5 text-[11px] font-medium text-text-secondary transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary disabled:opacity-50"
              >
                {loadingOlderOutline && <Loader2 className="size-3 animate-spin" />}
                <span>{loadingOlderOutline ? '正在加载更早对话…' : '加载更早对话'}</span>
              </button>
            )}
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

      {/* Antigravity-style paginated vertical dot rail (desktop sm+) */}
      <div
        ref={railRef}
        data-testid="turn-dot-rail"
        className="pointer-events-auto relative my-auto mr-2.5 hidden flex-col items-center justify-center gap-1 py-2 sm:flex"
        onMouseLeave={scheduleHide}
        onWheel={(e) => {
          if (totalPages <= 1 && !hasMoreOutline) return
          if (Math.abs(e.deltaY) < 4) return
          e.preventDefault()
          goPage(e.deltaY > 0 ? 1 : -1)
        }}
      >
        {/* Previous (older) page button — also dynamically loads older outline pages */}
        {(totalPages > 1 || hasMoreOutline) && (
          <button
            type="button"
            data-testid="dot-rail-prev-page"
            aria-label={currentPage <= 0 && hasMoreOutline ? '加载更早轮次' : '上一页（更早轮次）'}
            title={currentPage <= 0 && hasMoreOutline ? '加载更早轮次' : '上一页（更早轮次）'}
            disabled={(currentPage <= 0 && !hasMoreOutline) || loadingOlderOutline}
            onClick={() => goPage(-1)}
            className="flex size-5 cursor-pointer items-center justify-center rounded-md text-text-muted transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary disabled:cursor-default disabled:opacity-25"
          >
            {loadingOlderOutline ? <Loader2 className="size-3 animate-spin" /> : <ChevronUp className="size-3" />}
          </button>
        )}

        <div className="flex flex-col items-center gap-1 px-1 py-0.5">
          {pagedNodes.map((node) => {
            if (node.kind === 'date-collapse') {
              return (
                <button
                  key={`collapse-${node.dateKey}`}
                  type="button"
                  data-testid={`dot-rail-collapse-${node.dateKey}`}
                  aria-label={`收起 ${node.label} (${node.count} 轮)`}
                  title={`点击收起 ${node.label} (${node.count} 轮)`}
                  onMouseEnter={() => {
                    cancelHide()
                    setHoveredTarget(null)
                  }}
                  onClick={() => toggleDateExpanded(node.dateKey)}
                  className="group flex h-4 w-5 shrink-0 cursor-pointer items-center justify-center rounded-sm text-text-muted transition-colors hover:bg-text-primary/[0.07] hover:text-text-primary focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-accent/50"
                >
                  <Minimize2 className="size-2.5" />
                </button>
              )
            }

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

            const { turn, expandedDateKey } = node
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
                    expandedDateKey,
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

        {/* Next (newer) page button + compact page indicator */}
        {(totalPages > 1 || hasMoreOutline) && (
          <>
            <button
              type="button"
              data-testid="dot-rail-next-page"
              aria-label="下一页（更新轮次）"
              title="下一页（更新轮次）"
              disabled={currentPage >= totalPages - 1}
              onClick={() => goPage(1)}
              className="flex size-5 cursor-pointer items-center justify-center rounded-md text-text-muted transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary disabled:cursor-default disabled:opacity-25"
            >
              <ChevronDown className="size-3" />
            </button>
            <span
              data-testid="dot-rail-page-indicator"
              className="select-none font-mono text-[9px] tabular-nums text-text-muted/75"
            >
              {hasMoreOutline ? '…' : ''}{currentPage + 1}/{totalPages}
            </span>
          </>
        )}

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
            className="absolute right-8 z-30 w-[308px] rounded-xl border border-border-subtle bg-bg-elevated p-3.5 shadow-[var(--shadow-elevated)]"
          >
            {hoveredTarget.kind === 'turn' ? (
              <div>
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
                </button>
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
                    {hoveredTarget.expandedDateKey && (
                      <button
                        type="button"
                        data-testid="dot-rail-preview-collapse"
                        onClick={() => toggleDateExpanded(hoveredTarget.expandedDateKey!)}
                        className="cursor-pointer rounded bg-text-primary/[0.06] px-1.5 py-px text-[10px] font-medium text-text-secondary transition-colors hover:bg-text-primary/[0.12] hover:text-text-primary"
                      >
                        收起当日
                      </button>
                    )}
                  </span>
                  <span>{formatTurnTimestamp(hoveredTarget.turn.timestamp)}</span>
                </div>
              </div>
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
                    data-testid="dot-rail-expand-date"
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
