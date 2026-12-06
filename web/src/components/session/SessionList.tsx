/**
 * SessionList — virtualized Chrono-Stream session list with singleton
 * ContextMenu, right-edge Time Scrubber, and drift-free pagination.
 */
import { useCallback, useEffect, useEffectEvent, useMemo, useRef, useState } from 'react'
import { useVirtualizer } from '@tanstack/react-virtual'
import { ScrollArea } from '@/components/ui/scroll-area'
import {
  ContextMenu,
  ContextMenuContent,
} from '@/components/ui/context-menu'
import { TouchContextMenuTrigger } from '@/components/ui/TouchContextMenuTrigger'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { cn } from '@/lib/utils'
import { useI18n } from '@/providers/i18n'
import type { SessionCategory, SessionInfo, SessionSelector } from '@/types/shared'
import type { ExportFormat } from '@/components/agent/api'
import { SessionGroupHeaderButton, formatSessionGroupTitle } from './SessionGroup'
import { SessionItem, SessionRowMenuItems } from './SessionItem'
import { SessionEmptyState } from './SessionEmptyState'
import {
  collapseKey,
  isSubAgentSession,
  parseMonthBucketKey,
  sameSession,
  sessionKey,
  sortSessions,
} from '@/lib/session-grouping'
import { childrenForParent, matchesSelfOrDescendant, isVisibleSubAgent } from './session-tree'
import { dispatchSessionShortcut, openSessionInBrowserTab, sessionShortcutAction } from './session-shortcuts'
import { useSessionShortcuts } from '@/hooks/useSessionShortcuts'
import { useIsMobile } from '@/hooks/useIsMobile'

interface SessionListProps {
  sessions: SessionInfo[]
  groups: { key: string; sessions: SessionInfo[] }[]
  sortedSessions: SessionInfo[]
  category: SessionCategory
  collapsedGroups: Set<string>
  onToggleGroup: (key: string) => void
  starredIds: string[]
  unreadIds: string[]
  pendingAskIds?: Set<string>
  activeSession: SessionSelector | null
  search: string
  subAgents: SessionInfo[]
  onSelect: (id: string, channel: string) => void
  onToggleStar: (id: string) => void
  onRename: (id: string, channel: string, label: string) => Promise<boolean>
  onDelete: (id: string, channel: string) => Promise<boolean>
  onFork?: (id: string, channel: string, label: string) => Promise<string | null>
  onArchive?: (id: string, channel: string, archived: boolean) => Promise<boolean>
  onExport?: (session: SessionInfo, format: ExportFormat) => void
  multiSelectMode?: boolean
  selectedIds?: Set<string>
  onToggleSelect?: (key: string, shiftKey: boolean) => void
  onReorder?: (channel: string, orderedIDs: string[]) => Promise<boolean>
  hasMore?: boolean
  onLoadMore?: () => void
}

type DialogState = { id: string; channel: string; label: string } | null

type FlatSessionRow =
  | {
      kind: 'header'
      key: string
      groupKey: string
      ck: string
      count: number
      open: boolean
    }
  | {
      kind: 'item'
      key: string
      session: SessionInfo
      isSubAgent: boolean
      depth: number
    }

function scrubberShortLabel(
  groupKey: string,
  t: (k: string, p?: Record<string, string | number>) => string,
): string {
  if (groupKey === 'live') return '●'
  if (groupKey === 'pinned') return '★'
  if (groupKey === 'today') return t('session.scrubberToday')
  if (groupKey === 'yesterday') return '1d'
  if (groupKey === 'last7d') return t('session.scrubber7d')
  if (groupKey === 'last30d') return t('session.scrubber30d')
  const month = parseMonthBucketKey(groupKey)
  if (month) return `${month.month}月`
  return '…'
}

export function SessionList({
  sessions,
  groups,
  sortedSessions,
  category,
  collapsedGroups,
  onToggleGroup,
  starredIds,
  unreadIds,
  activeSession,
  search,
  onSelect,
  onToggleStar,
  onRename,
  onDelete,
  onFork,
  onArchive,
  onExport,
  multiSelectMode = false,
  selectedIds,
  onToggleSelect,
  onReorder,
  hasMore = false,
  onLoadMore,
  pendingAskIds,
}: SessionListProps) {
  const { t } = useI18n()
  const isMobile = useIsMobile()
  const { bindings } = useSessionShortcuts()

  const [rename, setRename] = useState<DialogState>(null)
  const [del, setDelete] = useState<DialogState>(null)
  const [forkTarget, setForkTarget] = useState<DialogState>(null)
  const [exportTarget, setExportTarget] = useState<SessionInfo | null>(null)
  const [exportFormat, setExportFormat] = useState<ExportFormat>('native')
  const [renameDraft, setRenameDraft] = useState('')
  const [forkDraft, setForkDraft] = useState('')
  const [busy, setBusy] = useState(false)

  // Singleton ContextMenu state (1 Radix portal for the entire list).
  const [menuOpen, setMenuOpen] = useState(false)
  const [exportMenuOpen, setExportMenuOpen] = useState(false)
  const [contextTarget, setContextTarget] = useState<{ session: SessionInfo; isSubAgent: boolean } | null>(null)

  const renameInputRef = useRef<HTMLInputElement>(null)
  const forkInputRef = useRef<HTMLInputElement>(null)
  const exportSelectRef = useRef<HTMLSelectElement>(null)
  const deleteCancelRef = useRef<HTMLButtonElement>(null)
  const draggedKeyRef = useRef<string | null>(null)
  const sentinelRef = useRef<HTMLDivElement | null>(null)
  const scrollAreaRef = useRef<HTMLDivElement | null>(null)
  const [viewportEl, setViewportEl] = useState<HTMLElement | null>(null)
  const [viewportHeight, setViewportHeight] = useState(0)

  useEffect(() => {
    if (rename) renameInputRef.current?.focus()
    else if (forkTarget) forkInputRef.current?.focus()
    else if (exportTarget) exportSelectRef.current?.focus()
    else if (del) deleteCancelRef.current?.focus()
  }, [rename, forkTarget, exportTarget, del])

  const [isScrolling, setIsScrolling] = useState(false)
  const scrollDebounceRef = useRef<ReturnType<typeof setTimeout> | null>(null)

  useEffect(() => {
    const root = scrollAreaRef.current
    if (!root) return
    const vp = root.querySelector<HTMLElement>('[data-slot="scroll-area-viewport"]')
    if (!vp) return
    setViewportEl(vp)
    setViewportHeight(vp.clientHeight)

    const onScroll = () => {
      setIsScrolling(true)
      if (scrollDebounceRef.current) clearTimeout(scrollDebounceRef.current)
      scrollDebounceRef.current = setTimeout(() => setIsScrolling(false), 150)
    }
    vp.addEventListener('scroll', onScroll, { passive: true })

    let ro: ResizeObserver | null = null
    if (typeof ResizeObserver !== 'undefined') {
      ro = new ResizeObserver(() => setViewportHeight(vp.clientHeight))
      ro.observe(vp)
    }
    return () => {
      vp.removeEventListener('scroll', onScroll)
      ro?.disconnect()
    }
  }, [])

  const isActiveSynthetic = (s: SessionInfo) =>
    !s.synthetic ||
    (s.children || []).some(
      (c) => c.running || c.status === 'running' || c.status === 'pending' || c.status === 'waiting_input',
    )

  const mainSessions = useMemo(
    () => sessions.filter((s) => !isSubAgentSession(s) && isActiveSynthetic(s)),
    [sessions],
  )
  const mainSortedSessions = useMemo(
    () => sortedSessions.filter((s) => !isSubAgentSession(s) && isActiveSynthetic(s)),
    [sortedSessions],
  )
  const mainGroups = useMemo(
    () =>
      groups
        .map((g) => ({ ...g, sessions: g.sessions.filter((s) => !isSubAgentSession(s) && !s.synthetic) }))
        .filter((g) => g.sessions.length > 0),
    [groups],
  )

  const query = search.trim().toLowerCase()
  const matchesQuery = useCallback(
    (s: SessionInfo) =>
      s.label.toLowerCase().includes(query) ||
      s.preview.toLowerCase().includes(query) ||
      (s.firstPrompt || '').toLowerCase().includes(query) ||
      (s.workDir || '').toLowerCase().includes(query),
    [query],
  )

  const searchResults = useMemo(() => {
    if (!query) return mainSortedSessions
    const main = mainSessions.filter((s) => matchesQuery(s) || matchesSelfOrDescendant(s, matchesQuery))
    return sortSessions(main, starredIds)
  }, [query, mainSortedSessions, mainSessions, starredIds, matchesQuery])

  const searching = !!query
  const emptyList = mainSessions.length === 0
  const showEmpty = searching ? searchResults.length === 0 : emptyList

  const starredSet = useMemo(() => new Set(starredIds), [starredIds])
  const unreadSet = useMemo(() => new Set(unreadIds), [unreadIds])

  // Build flat row stream for virtualizer + unified rendering.
  const { flatRows, groupHeaderIndexByKey } = useMemo(() => {
    const rows: FlatSessionRow[] = []
    const headerIdx = new Map<string, number>()

    const pushDescendants = (parent: SessionInfo, depth: number, filterBySearch: boolean) => {
      const parentMatched = filterBySearch ? matchesQuery(parent) : true
      const kids = childrenForParent(parent)
        .filter(isVisibleSubAgent)
        .filter((child) => !filterBySearch || parentMatched || matchesSelfOrDescendant(child, matchesQuery))
      for (const child of kids) {
        rows.push({
          kind: 'item',
          key: `sub:${depth}:${sessionKey(child)}`,
          session: child,
          isSubAgent: true,
          depth,
        })
        pushDescendants(child, depth + 1, filterBySearch)
      }
    }

    if (searching) {
      for (const s of searchResults) {
        rows.push({
          kind: 'item',
          key: `main:${sessionKey(s)}`,
          session: s,
          isSubAgent: false,
          depth: 0,
        })
        pushDescendants(s, 1, true)
      }
    } else {
      for (const g of mainGroups) {
        const ck = collapseKey(category, g.key)
        const open = !collapsedGroups.has(ck)
        headerIdx.set(g.key, rows.length)
        rows.push({
          kind: 'header',
          key: `hdr:${ck}`,
          groupKey: g.key,
          ck,
          count: g.sessions.length,
          open,
        })
        if (open) {
          for (const s of g.sessions) {
            rows.push({
              kind: 'item',
              key: `main:${g.key}:${sessionKey(s)}`,
              session: s,
              isSubAgent: false,
              depth: 0,
            })
            pushDescendants(s, 1, false)
          }
        }
      }
    }
    return { flatRows: rows, groupHeaderIndexByKey: headerIdx }
  }, [searching, searchResults, mainGroups, category, collapsedGroups, matchesQuery])

  const shouldVirtualize = viewportHeight > 0 && flatRows.length > 40 && !multiSelectMode

  const virtualizer = useVirtualizer({
    count: shouldVirtualize ? flatRows.length : 0,
    getScrollElement: () => viewportEl,
    estimateSize: (index) => (flatRows[index]?.kind === 'header' ? 30 : 34),
    overscan: 12,
  })

  const virtualItems = shouldVirtualize ? virtualizer.getVirtualItems() : []
  const lastVirtualIndex = virtualItems.length > 0 ? virtualItems[virtualItems.length - 1]!.index : -1

  // Backend pagination via sentinel (non-virtualized) + tail proximity (virtualized).
  const onLoadMoreRef = useRef(onLoadMore)
  useEffect(() => {
    onLoadMoreRef.current = onLoadMore
  }, [onLoadMore])

  useEffect(() => {
    if (!shouldVirtualize || !hasMore || searching || lastVirtualIndex < 0) return
    if (lastVirtualIndex >= flatRows.length - 8) {
      onLoadMoreRef.current?.()
    }
  }, [shouldVirtualize, hasMore, searching, lastVirtualIndex, flatRows.length])

  useEffect(() => {
    if (shouldVirtualize) return
    const sentinel = sentinelRef.current
    if (!sentinel || !hasMore) return
    const observer = new IntersectionObserver(
      (entries) => {
        if (entries.some((e) => e.isIntersecting)) onLoadMoreRef.current?.()
      },
      {
        root: sentinel.closest('[data-slot="scroll-area-viewport"]') as Element | null,
        rootMargin: '120px',
      },
    )
    observer.observe(sentinel)
    return () => observer.disconnect()
  }, [hasMore, searching, shouldVirtualize])

  const openRename = useCallback((s: SessionInfo) => {
    setRename({ id: s.chatID, channel: s.channel, label: s.label || s.chatID })
    setRenameDraft(s.label)
  }, [])

  const openDelete = useCallback(
    (s: SessionInfo) => setDelete({ id: s.chatID, channel: s.channel, label: s.label || s.chatID }),
    [],
  )

  const openExport = useCallback((s: SessionInfo) => {
    setExportFormat('native')
    setExportTarget(s)
  }, [])

  const openFork = useCallback((session: SessionInfo) => {
    setForkTarget({ id: session.chatID, channel: session.channel, label: session.label || session.chatID })
    setForkDraft(`${session.label || session.chatID} fork`)
  }, [])

  const handleArchiveRow = useCallback(
    (session: SessionInfo, archived: boolean) => {
      if (!onArchive) return
      void onArchive(session.chatID, session.channel, archived)
    },
    [onArchive],
  )

  const handleContextTarget = useCallback((session: SessionInfo, isSubAgent: boolean) => {
    setContextTarget({ session, isSubAgent })
  }, [])

  const handleOpenRowMenu = useCallback((session: SessionInfo, isSubAgent: boolean, anchor: HTMLElement) => {
    setContextTarget({ session, isSubAgent })
    const rect = anchor.getBoundingClientRect()
    anchor.dispatchEvent(
      new MouseEvent('contextmenu', {
        bubbles: true,
        cancelable: true,
        clientX: rect.left,
        clientY: rect.bottom + 4,
      }),
    )
  }, [])

  const handleDragStart = (key: string) => {
    draggedKeyRef.current = key
  }
  const handleDrop = (targetKey: string) => {
    const draggedKey = draggedKeyRef.current
    draggedKeyRef.current = null
    if (!draggedKey || draggedKey === targetKey || !onReorder) return
    const ordered = mainSortedSessions.map(sessionKey)
    const fromIdx = ordered.indexOf(draggedKey)
    const toIdx = ordered.indexOf(targetKey)
    if (fromIdx < 0 || toIdx < 0) return
    ordered.splice(fromIdx, 1)
    ordered.splice(toIdx, 0, draggedKey)
    const keyToID = new Map(mainSortedSessions.map((s) => [sessionKey(s), s.chatID]))
    const orderedIDs = ordered.map((k) => keyToID.get(k)).filter((id): id is string => !!id)
    const channel = mainSortedSessions[0]?.channel || 'web'
    void onReorder(channel, orderedIDs)
  }
  const dndProps = onReorder ? { onDragStartItem: handleDragStart, onDropItem: handleDrop } : {}

  const submitRename = async () => {
    if (!rename || busy) return
    const label = renameDraft.trim()
    if (!label) return
    setBusy(true)
    const ok = await onRename(rename.id, rename.channel, label)
    setBusy(false)
    if (ok) setRename(null)
  }

  const submitDelete = async () => {
    if (!del || busy) return
    setBusy(true)
    await onDelete(del.id, del.channel)
    setBusy(false)
    setDelete(null)
  }

  const submitFork = async () => {
    if (!forkTarget || !onFork || busy) return
    const label = forkDraft.trim()
    if (!label) return
    setBusy(true)
    const newID = await onFork(forkTarget.id, forkTarget.channel, label)
    setBusy(false)
    if (newID) setForkTarget(null)
  }

  const submitExport = async () => {
    if (!exportTarget || !onExport || busy) return
    setBusy(true)
    try {
      await onExport(exportTarget, exportFormat)
      setExportTarget(null)
    } finally {
      setBusy(false)
    }
  }

  const handleShortcutKeyDown = useEffectEvent((event: KeyboardEvent) => {
    if (!sessionShortcutAction(event, bindings)) return
    if (multiSelectMode || busy || rename || del || forkTarget || exportTarget) return
    if (event.target instanceof Element && event.target.closest('[data-session-row]')) return
    if (
      document.querySelector(
        '[role="dialog"]:not([data-state="closed"]), [role="alertdialog"]:not([data-state="closed"]), [role="menu"]:not([data-state="closed"])',
      )
    ) {
      return
    }
    const root = scrollAreaRef.current
    if (!root || root.closest('[hidden], [aria-hidden="true"], [inert]')) return
    for (let el: HTMLElement | null = root; el; el = el.parentElement) {
      const style = getComputedStyle(el)
      if (style.display === 'none' || style.visibility === 'hidden') return
    }
    const target = sessions.find((s) => sameSession(activeSession, s))
    if (!target) return
    const editable = !target.synthetic && !isSubAgentSession(target)
    dispatchSessionShortcut(
      event,
      {
        openInBrowserTab: () => openSessionInBrowserTab(target),
        star: editable ? () => onToggleStar(sessionKey(target)) : undefined,
        rename: editable ? () => openRename(target) : undefined,
        fork: editable && onFork ? () => openFork(target) : undefined,
        export: editable && onExport ? () => openExport(target) : undefined,
        delete: editable ? () => openDelete(target) : undefined,
      },
      bindings,
    )
  })

  useEffect(() => {
    if (isMobile) return
    const onKeyDown = (event: KeyboardEvent) => handleShortcutKeyDown(event)
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [isMobile])

  const onSingletonMenuKeyDown = (event: React.KeyboardEvent) => {
    if (isMobile || !contextTarget) return
    const target = contextTarget.session
    const editable = !contextTarget.isSubAgent && !target.synthetic && !multiSelectMode
    const action = sessionShortcutAction(event.nativeEvent, bindings)
    if (
      dispatchSessionShortcut(
        event.nativeEvent,
        {
          openInBrowserTab: !multiSelectMode ? () => openSessionInBrowserTab(target) : undefined,
          star: editable ? () => onToggleStar(sessionKey(target)) : undefined,
          rename: editable ? () => openRename(target) : undefined,
          fork: editable && onFork ? () => openFork(target) : undefined,
          export: editable && onExport ? () => setExportMenuOpen(true) : undefined,
          delete: editable ? () => openDelete(target) : undefined,
        },
        bindings,
      )
    ) {
      event.preventDefault()
      event.stopPropagation()
      if (action !== 'export') setMenuOpen(false)
    }
  }

  const jumpToGroup = useCallback(
    (groupKey: string) => {
      const ck = collapseKey(category, groupKey)
      if (collapsedGroups.has(ck)) {
        onToggleGroup(ck)
      }
      const idx = groupHeaderIndexByKey.get(groupKey)
      if (shouldVirtualize && idx !== undefined) {
        virtualizer.scrollToIndex(idx, { align: 'start' })
        return
      }
      const root = scrollAreaRef.current
      const el = root?.querySelector<HTMLElement>(`[data-group-header="${CSS.escape(groupKey)}"]`)
      el?.scrollIntoView({ behavior: 'smooth', block: 'start' })
    },
    [category, collapsedGroups, onToggleGroup, groupHeaderIndexByKey, shouldVirtualize, virtualizer],
  )

  const renderFlatRow = (row: FlatSessionRow, virtualized: boolean) => {
    if (row.kind === 'header') {
      return (
        <SessionGroupHeaderButton
          key={row.key}
          groupKey={row.groupKey}
          category={category}
          count={row.count}
          open={row.open}
          onToggle={() => onToggleGroup(row.ck)}
        />
      )
    }
    const s = row.session
    const sKey = sessionKey(s)
    return (
      <SessionItem
        key={row.key}
        session={s}
        starred={!row.isSubAgent && starredSet.has(sKey)}
        unread={!row.isSubAgent && unreadSet.has(sKey)}
        pendingAsk={!row.isSubAgent && (pendingAskIds?.has(sKey) ?? false)}
        active={sameSession(activeSession, s)}
        isSubAgent={row.isSubAgent}
        depth={row.depth}
        onSelect={(id) => onSelect(id, s.channel)}
        onToggleStar={row.isSubAgent ? () => undefined : onToggleStar}
        onRename={openRename}
        onDelete={openDelete}
        onFork={!row.isSubAgent && onFork ? openFork : undefined}
        onArchive={!row.isSubAgent && onArchive ? handleArchiveRow : undefined}
        onExport={!row.isSubAgent ? onExport : undefined}
        onExportOptions={!row.isSubAgent && onExport ? openExport : undefined}
        multiSelectMode={multiSelectMode}
        selected={!row.isSubAgent && (selectedIds?.has(sKey) ?? false)}
        onToggleSelect={!row.isSubAgent ? onToggleSelect : undefined}
        disableRowContextMenu
        onContextTarget={handleContextTarget}
        onOpenRowMenu={handleOpenRowMenu}
        disableLayoutAnimation={virtualized}
        {...(!row.isSubAgent ? dndProps : {})}
      />
    )
  }

  const showScrubber = category === 'time' && !searching && !showEmpty && mainGroups.length >= 2

  const listBody = showEmpty ? (
    <SessionEmptyState emptyList={emptyList} searchQuery={search} />
  ) : shouldVirtualize ? (
    <div
      className={cn('relative w-full overflow-hidden p-1', showScrubber && 'pr-3.5')}
      style={{ height: `${virtualizer.getTotalSize()}px` }}
    >
      {virtualItems.map((vRow) => {
        const row = flatRows[vRow.index]
        if (!row) return null
        return (
          <div
            key={row.key}
            data-index={vRow.index}
            ref={virtualizer.measureElement}
            className="virt-row absolute top-0 left-1 pb-0.5"
            style={{
              transform: `translateY(${vRow.start}px)`,
              right: showScrubber ? '0.875rem' : '0.25rem',
            }}
          >
            {renderFlatRow(row, true)}
          </div>
        )
      })}
    </div>
  ) : (
    <div className={cn('flex w-full min-w-0 flex-1 flex-col gap-0.5 overflow-hidden p-1', showScrubber && 'pr-3.5')}>
      {flatRows.map((row) => renderFlatRow(row, false))}
      {hasMore && <div ref={sentinelRef} className="h-px" aria-hidden />}
    </div>
  )

  return (
    <div ref={scrollAreaRef} className={`relative flex h-full flex-col${isScrolling ? ' is-scrolling' : ''}`}>
      {multiSelectMode ? (
        <ScrollArea className="min-h-0 flex-1 [&_[data-slot=scroll-area-viewport]>div]:!block">{listBody}</ScrollArea>
      ) : (
        <ContextMenu
          open={menuOpen}
          onOpenChange={(open) => {
            setMenuOpen(open)
            if (!open) setExportMenuOpen(false)
          }}
        >
          <TouchContextMenuTrigger asChild>
            <div
              className="flex min-h-0 flex-1 flex-col"
              onContextMenuCapture={(e) => {
                if (!(e.target instanceof Element && e.target.closest('[data-session-row]'))) {
                  e.stopPropagation()
                }
              }}
            >
              <ScrollArea className="min-h-0 flex-1 [&_[data-slot=scroll-area-viewport]>div]:!block">{listBody}</ScrollArea>
            </div>
          </TouchContextMenuTrigger>
          {contextTarget && (
            <ContextMenuContent
              className="data-[state=open]:animate-none data-[state=closed]:animate-none"
              onKeyDown={onSingletonMenuKeyDown}
            >
              <SessionRowMenuItems
                session={contextTarget.session}
                starred={starredSet.has(sessionKey(contextTarget.session))}
                isSubAgent={contextTarget.isSubAgent}
                onToggleStar={onToggleStar}
                onRename={openRename}
                onDelete={openDelete}
                onFork={onFork ? openFork : undefined}
                onArchive={onArchive ? handleArchiveRow : undefined}
                onExport={onExport}
                exportMenuOpen={exportMenuOpen}
                setExportMenuOpen={setExportMenuOpen}
              />
            </ContextMenuContent>
          )}
        </ContextMenu>
      )}

      {/* Right-edge Chrono Time Scrubber: slim non-overlapping micro-ticks at rest, blooms into frosted labels on hover */}
      {showScrubber && (
        <nav
          aria-label="Timeline Scrubber"
          data-testid="chrono-time-scrubber"
          className="group/scrubber pointer-events-auto absolute top-2.5 right-0.5 z-20 flex flex-col items-end gap-1 rounded-xl px-0.5 py-1 transition-all duration-150 hover:border hover:border-border-strong/75 hover:bg-bg-elevated/95 hover:px-1.5 hover:py-1.5 hover:shadow-[var(--shadow-md)] hover:backdrop-blur-xl"
        >
          {mainGroups.slice(0, 8).map((g) => {
            const fullTitle = formatSessionGroupTitle(g.key, 'time', t)
            const tick = scrubberShortLabel(g.key, t)
            const isLive = g.key === 'live'
            const isPin = g.key === 'pinned'
            return (
              <button
                key={g.key}
                type="button"
                title={`${fullTitle} (${g.sessions.length})`}
                aria-label={fullTitle}
                onClick={() => jumpToGroup(g.key)}
                className={cn(
                  'flex cursor-pointer items-center justify-end rounded-md transition-colors hover:bg-accent/15 hover:text-accent',
                  isLive ? 'text-[var(--status-running)]' : isPin ? 'text-[#e6a700]' : 'text-text-muted',
                )}
              >
                <span
                  aria-hidden
                  className={cn(
                    'block h-[2px] w-1.5 rounded-full transition-opacity group-hover/scrubber:hidden',
                    isLive ? 'bg-[var(--status-running)]' : isPin ? 'bg-[#e6a700]/80' : 'bg-text-muted/45',
                  )}
                />
                <span className="hidden px-1 py-0.5 text-[9.5px] font-semibold leading-none tabular-nums group-hover/scrubber:inline">
                  {tick}
                </span>
              </button>
            )
          })}
        </nav>
      )}

      {/* Rename dialog */}
      <Dialog open={rename !== null} onOpenChange={(o) => !o && setRename(null)}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{t('common.rename')}</DialogTitle>
          </DialogHeader>
          <Input
            ref={renameInputRef}
            autoFocus
            value={renameDraft}
            onChange={(e) => setRenameDraft(e.target.value)}
            onKeyDown={(e) => {
              if (e.key !== 'Enter') return
              e.preventDefault()
              if (e.nativeEvent.isComposing || e.nativeEvent.keyCode === 229 || e.repeat) return
              void submitRename()
            }}
            aria-label={t('session.nameLabel')}
          />
          <DialogFooter>
            <Button variant="ghost" onClick={() => setRename(null)} disabled={busy}>
              {t('common.cancel')}
            </Button>
            <Button onClick={() => void submitRename()} disabled={busy || !renameDraft.trim()}>
              {t('common.save')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Fork dialog */}
      <Dialog open={forkTarget !== null} onOpenChange={(o) => !o && setForkTarget(null)}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{t('session.forkTitle')}</DialogTitle>
            <DialogDescription>{t('session.forkDesc', { name: forkTarget?.label ?? '' })}</DialogDescription>
          </DialogHeader>
          <Input
            ref={forkInputRef}
            autoFocus
            value={forkDraft}
            onChange={(e) => setForkDraft(e.target.value)}
            onKeyDown={(e) => {
              if (e.key !== 'Enter') return
              e.preventDefault()
              if (e.nativeEvent.isComposing || e.nativeEvent.keyCode === 229 || e.repeat) return
              void submitFork()
            }}
            aria-label={t('session.nameLabel')}
          />
          <DialogFooter>
            <Button variant="ghost" onClick={() => setForkTarget(null)} disabled={busy}>
              {t('common.cancel')}
            </Button>
            <Button onClick={() => void submitFork()} disabled={busy || !forkDraft.trim()}>
              {t('session.forkConfirm')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Export dialog */}
      <Dialog open={exportTarget !== null} onOpenChange={(open) => !open && setExportTarget(null)}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{t('session.export')}</DialogTitle>
            <DialogDescription className="break-words">
              {exportTarget?.label || exportTarget?.chatID}
            </DialogDescription>
          </DialogHeader>
          <select
            ref={exportSelectRef}
            autoFocus
            aria-label={t('session.export')}
            value={exportFormat}
            disabled={busy}
            onChange={(e) => setExportFormat(e.target.value as ExportFormat)}
            className="h-9 w-full rounded-md border border-border bg-bg-primary px-3 text-sm focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
          >
            <option value="native">{t('session.exportNative')}</option>
            <option value="openai">{t('session.exportOpenAI')}</option>
            <option value="codex">{t('session.exportCodex')}</option>
          </select>
          <DialogFooter>
            <Button variant="ghost" onClick={() => setExportTarget(null)} disabled={busy}>
              {t('common.cancel')}
            </Button>
            <Button onClick={() => void submitExport()} disabled={busy}>
              {t('session.export')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Delete confirmation */}
      <AlertDialog open={del !== null} onOpenChange={(o) => !o && setDelete(null)}>
        <AlertDialogContent
          className="sm:max-w-sm"
          onKeyDown={(e) => {
            if (e.key !== 'Enter') return
            e.preventDefault()
            e.stopPropagation()
            if (e.nativeEvent.isComposing || e.nativeEvent.keyCode === 229 || e.repeat || busy) return
            void submitDelete()
          }}
        >
          <AlertDialogHeader>
            <AlertDialogTitle>{t('session.deleteTitle')}</AlertDialogTitle>
            <AlertDialogDescription>
              {t('session.deleteConfirm', { name: del?.label ?? '' })}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel ref={deleteCancelRef} disabled={busy}>
              {t('common.cancel')}
            </AlertDialogCancel>
            <AlertDialogAction
              onClick={(e) => {
                e.preventDefault()
                void submitDelete()
              }}
              disabled={busy}
            >
              {t('common.delete')}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  )
}
