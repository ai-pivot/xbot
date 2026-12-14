/**
 * RightContextDrawer — XBot v5 collapsible right-hand context inspector.
 *
 * Uses the exact same 120fps zero-reflow architecture as the left sidebar:
 * outer clipping container transitions `width: 0 <-> rightWidth`
 * (`220ms cubic-bezier(0.22,1,0.36,1)`, `transition-none` during pointer drag)
 * while the inner fixed-width `<aside>` animates `translate3d(12px <-> 0)`
 * and `opacity`.
 *
 * Sections:
 *  - Filter input + Quick Launchers (Files, Terminal, Time Machine) with
 *    toggleable inline FileExplorer / TerminalList sub-views
 *  - Subagents: active + 15s grace window by default; "See all" expands
 *    paginated GET /api/agents with [Active] / [All] filter + "Load more"
 *  - Background Tasks: running (live output tail + Stop) + 15s grace window
 *    + freshly-restarted `interrupted` tasks by default; "See all" expands
 *    paginated POST /api/tasks/list history + "Load more"
 *  - Scheduled (Cron): rendered only when cronTasks.length > 0
 *  - Session Lineage: rendered only when lineage.nodes.length > 1
 */
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  AlarmClock,
  ArrowLeft,
  Bot,
  Check,
  Clock,
  Columns2,
  FolderTree,
  GitBranch,
  History,
  Loader2,
  Search,
  Square,
  Terminal,
  Trash2,
  X,
  Zap,
} from 'lucide-react'

import {
  fetchSessionAgents,
  fetchTasksList,
  switchRewindBranch,
  type SessionAgentItem,
} from '@/components/agent/api'
import { useOptionalPanelDock } from '@/components/panel/PanelLayout'
import { listSecondaryPluginPanels, resolveSecondaryPanelIcon } from '@/components/panel/pluginPanelCatalog'
import {
  branchDisplayTitle,
  branchReplySummary,
  formatBranchRelativeTime,
  formatBranchTurnDelta,
} from '@/components/session/branchDigest'
import { flattenSubAgentTreeWithDepth } from '@/components/session/session-tree'
import { FileExplorer } from '@/components/sidebar/FileExplorer'
import { TerminalList } from '@/components/sidebar/TerminalList'
import {
  BgTaskIcon,
  findSessionNode,
  isActiveSubAgent,
  subAgentTitle,
} from '@/components/sidebar/TasksPanel'
import { sessionForFocusedAgent } from '@/components/sidebar/session-scope'
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from '@/components/ui/tooltip'
import { useSessionLineage } from '@/hooks/useSessionLineage'
import { useSessionStore } from '@/hooks/useSessionStore'
import { isRunningBgTask, normalizeBgTask, useTasks, type BgTask } from '@/hooks/useTasks'
import { useTerminal } from '@/hooks/useTerminal'
import { useWSConnection } from '@/hooks/useWSConnection'
import { useBgTaskLiveTails } from '@/lib/bgTaskLiveStore'
import { parseAgentChatID } from '@/lib/session-grouping'
import {
  dispatchOpenSessionTimeMachine,
  dispatchSessionHistoryInvalidated,
  notifyLineageChanged,
} from '@/lib/sessionEvents'
import { openAgentSessionTab } from '@/lib/sessionTabs'
import { cn } from '@/lib/utils'
import { useI18n } from '@/providers/i18n'
import type { TabManager } from '@/hooks/useTabManager'
import type { SessionInfo, SessionSelector } from '@/types/shared'

export const GRACE_WINDOW_MS = 15_000
const INTERRUPTED_SURFACE_WINDOW_MS = 30 * 60_000
const PAGE_LIMIT = 20

export type RightDrawerView = 'overview' | 'files' | 'terminal' | `panel:${string}`

export interface RightContextDrawerProps {
  open: boolean
  width: number
  isResizing: boolean
  onResizeStart: (e: React.PointerEvent) => void
  onClose: () => void
  tabManager: TabManager
  activeView: RightDrawerView
  onChangeView: (view: RightDrawerView) => void
}

interface SubAgentEntry {
  key: string
  role: string
  instance: string
  title: string
  parentChannel: string
  parentChatID: string
  agentChatID: string
  status: string
  active: boolean
  preview?: string
  updatedAt?: string
  depth?: number
}

export function RightContextDrawer({
  open,
  width,
  isResizing,
  onResizeStart,
  tabManager,
  activeView,
  onChangeView,
}: RightContextDrawerProps) {
  const { t } = useI18n()
  const ws = useWSConnection()
  const sessionStore = useSessionStore()
  const terminalManager = useTerminal(tabManager)

  const taskSession = useMemo(
    () => (open ? sessionForFocusedAgent(tabManager, sessionStore.activeSession) : null),
    [open, tabManager, sessionStore.activeSession],
  )
  const {
    cronTasks,
    bgTasks,
    allBgTasks,
    killBgTask,
    removeCronTask,
  } = useTasks(ws, taskSession)
  const { lineage } = useSessionLineage(taskSession)
  const dock = useOptionalPanelDock()
  const secondaryPanels = useMemo(
    () => listSecondaryPluginPanels(dock?.defs ?? []),
    [dock?.defs],
  )
  const activePluginPanelId = activeView.startsWith('panel:') ? activeView.slice('panel:'.length) : null
  const activePluginPanel = useMemo(
    () => (activePluginPanelId ? (dock?.defs.find((d) => d.id === activePluginPanelId) ?? null) : null),
    [activePluginPanelId, dock?.defs],
  )
  const liveTails = useBgTaskLiveTails()

  const [filterQuery, setFilterQuery] = useState('')
  const [nowMs, setNowMs] = useState(() => Date.now())

  // ── 15s recently-finished grace tracking ──────────────────────────────────
  const subagentGraceRef = useRef<Map<string, number>>(new Map())
  const prevActiveSubagentsRef = useRef<Set<string>>(new Set())
  const bgGraceRef = useRef<Map<string, number>>(new Map())
  const prevRunningBgRef = useRef<Set<string>>(new Set())

  // ── Subagents "See all" paginated drawer state ────────────────────────────
  const [subagentsExpanded, setSubagentsExpanded] = useState(false)
  const [agentFilter, setAgentFilter] = useState<'all' | 'active'>('all')
  const [pagedAgents, setPagedAgents] = useState<SessionAgentItem[]>([])
  const [agentsNextCursor, setAgentsNextCursor] = useState<string | undefined>()
  const [agentsHasMore, setAgentsHasMore] = useState(false)
  const [agentsLoading, setAgentsLoading] = useState(false)
  const [agentsLoadingMore, setAgentsLoadingMore] = useState(false)

  // ── Background Tasks "See all" paginated drawer state ─────────────────────
  const [tasksExpanded, setTasksExpanded] = useState(false)
  const [historyTasks, setHistoryTasks] = useState<BgTask[]>([])
  const [tasksNextCursor, setTasksNextCursor] = useState<string | undefined>()
  const [tasksHasMore, setTasksHasMore] = useState(false)
  const [tasksLoading, setTasksLoading] = useState(false)
  const [tasksLoadingMore, setTasksLoadingMore] = useState(false)

  const sessionKey = taskSession ? `${taskSession.channel}:${taskSession.chatID}` : ''

  // Reset expanded history lists when switching active session
  useEffect(() => {
    setPagedAgents([])
    setAgentsNextCursor(undefined)
    setAgentsHasMore(false)
    setHistoryTasks([])
    setTasksNextCursor(undefined)
    setTasksHasMore(false)
  }, [sessionKey])

  // Derive current session's live subagents from the session tree (preserving tree depth)
  const treeSubAgents = useMemo<SubAgentEntry[]>(() => {
    if (!open || !taskSession) return []
    const activeNode = findSessionNode(sessionStore.sessions, taskSession)
    if (!activeNode) return []
    const children = activeNode.children ?? []
    if (children.length === 0) return []
    const all = flattenSubAgentTreeWithDepth([{ ...activeNode, children }])
    return all.map(({ session: agent, depth }) => ({
      ...toSubAgentEntryFromTree(agent, taskSession),
      depth,
    }))
  }, [open, sessionStore.sessions, taskSession])

  // Update 15s grace window deadlines when subagents or bg tasks transition to finished
  useEffect(() => {
    if (!open) return
    const now = Date.now()
    const nextActiveAgents = new Set<string>()
    for (const a of treeSubAgents) {
      if (a.active) {
        nextActiveAgents.add(a.key)
        subagentGraceRef.current.delete(a.key)
      } else {
        if (prevActiveSubagentsRef.current.has(a.key)) {
          subagentGraceRef.current.set(a.key, now + GRACE_WINDOW_MS)
        } else if (a.updatedAt) {
          const updatedMs = Date.parse(a.updatedAt)
          if (!Number.isNaN(updatedMs) && now - updatedMs >= 0 && now - updatedMs < GRACE_WINDOW_MS) {
            const existing = subagentGraceRef.current.get(a.key) ?? 0
            subagentGraceRef.current.set(a.key, Math.max(existing, updatedMs + GRACE_WINDOW_MS))
          }
        }
      }
    }
    prevActiveSubagentsRef.current = nextActiveAgents

    const nextRunningBg = new Set<string>()
    for (const task of allBgTasks) {
      if (isRunningBgTask(task)) {
        nextRunningBg.add(task.id)
        bgGraceRef.current.delete(task.id)
      } else {
        if (prevRunningBgRef.current.has(task.id)) {
          bgGraceRef.current.set(task.id, now + GRACE_WINDOW_MS)
        } else if (task.finishedAt) {
          const finMs = Date.parse(task.finishedAt)
          if (!Number.isNaN(finMs) && now - finMs >= 0 && now - finMs < GRACE_WINDOW_MS) {
            const existing = bgGraceRef.current.get(task.id) ?? 0
            bgGraceRef.current.set(task.id, Math.max(existing, finMs + GRACE_WINDOW_MS))
          }
        }
      }
    }
    prevRunningBgRef.current = nextRunningBg

    // Prune expired entries & schedule single next expiry timer
    let earliestExpiry = Infinity
    for (const [k, exp] of subagentGraceRef.current) {
      if (exp <= now) subagentGraceRef.current.delete(k)
      else if (exp < earliestExpiry) earliestExpiry = exp
    }
    for (const [k, exp] of bgGraceRef.current) {
      if (exp <= now) bgGraceRef.current.delete(k)
      else if (exp < earliestExpiry) earliestExpiry = exp
    }
    if (Number.isFinite(earliestExpiry)) {
      const delay = Math.max(50, earliestExpiry - now + 20)
      const timer = window.setTimeout(() => setNowMs(Date.now()), delay)
      return () => window.clearTimeout(timer)
    }
  }, [open, treeSubAgents, allBgTasks, nowMs])

  // Load paginated subagents when "See all" is expanded
  const loadAgentsPage = useCallback(async (cursor?: string) => {
    if (!open || !taskSession) return
    const append = Boolean(cursor)
    if (append) setAgentsLoadingMore(true)
    else setAgentsLoading(true)
    try {
      const resp = await fetchSessionAgents({
        parentChannel: taskSession.channel,
        parentChatID: taskSession.chatID,
        status: agentFilter,
        includeUnloaded: true,
        limit: PAGE_LIMIT,
        cursor,
      })
      const items = resp.items ?? []
      setPagedAgents((prev) => (append ? dedupeAgents([...prev, ...items]) : items))
      setAgentsNextCursor(resp.next_cursor)
      setAgentsHasMore(Boolean(resp.has_more && resp.next_cursor))
    } catch {
      if (!append) {
        setPagedAgents([])
        setAgentsHasMore(false)
      }
    } finally {
      setAgentsLoading(false)
      setAgentsLoadingMore(false)
    }
  }, [agentFilter, open, taskSession])

  useEffect(() => {
    if (open && subagentsExpanded && taskSession) {
      void loadAgentsPage()
    }
  }, [open, subagentsExpanded, agentFilter, sessionKey, loadAgentsPage, taskSession])

  // Load paginated background task history when "See all" is expanded
  const loadTasksHistoryPage = useCallback(async (cursor?: string) => {
    if (!open || !taskSession) return
    const append = Boolean(cursor)
    if (append) setTasksLoadingMore(true)
    else setTasksLoading(true)
    try {
      const resp = await fetchTasksList<unknown>(taskSession, {
        status: 'history',
        limit: PAGE_LIMIT,
        cursor,
        include_output: false,
      })
      const raw = resp.history_tasks ?? resp.background_tasks ?? []
      const normalized = raw.map(normalizeBgTask).filter((item) => !isRunningBgTask(item))
      setHistoryTasks((prev) => (append ? dedupeTasks([...prev, ...normalized]) : normalized))
      setTasksNextCursor(resp.next_cursor)
      setTasksHasMore(Boolean(resp.has_more && resp.next_cursor))
    } catch {
      if (!append) {
        setHistoryTasks([])
        setTasksHasMore(false)
      }
    } finally {
      setTasksLoading(false)
      setTasksLoadingMore(false)
    }
  }, [open, taskSession])

  useEffect(() => {
    if (open && tasksExpanded && taskSession) {
      void loadTasksHistoryPage()
    }
  }, [open, tasksExpanded, sessionKey, loadTasksHistoryPage, taskSession])

  const query = filterQuery.trim().toLowerCase()

  const activeOrGraceSubAgents = useMemo(() => {
    return treeSubAgents.filter((a) => {
      if (a.active) return true
      const exp = subagentGraceRef.current.get(a.key)
      if (exp !== undefined && exp > nowMs) return true
      if (a.updatedAt) {
        const ts = Date.parse(a.updatedAt)
        if (!Number.isNaN(ts) && nowMs - ts >= 0 && nowMs - ts < GRACE_WINDOW_MS) return true
      }
      return false
    })
  }, [treeSubAgents, nowMs])

  const visibleDefaultSubAgents = useMemo(() => {
    if (!query) return activeOrGraceSubAgents
    return activeOrGraceSubAgents.filter((a) =>
      `${a.title} ${a.preview ?? ''}`.toLowerCase().includes(query),
    )
  }, [activeOrGraceSubAgents, query])

  const visibleAllSubAgents = useMemo<SubAgentEntry[]>(() => {
    const fromApi = pagedAgents.map((item) => toSubAgentEntryFromAPI(item, taskSession))
    const mergedMap = new Map<string, SubAgentEntry>()
    for (const entry of fromApi) mergedMap.set(entry.key, entry)
    if (fromApi.length === 0) {
      for (const entry of treeSubAgents) mergedMap.set(entry.key, entry)
    }
    const list = Array.from(mergedMap.values()).filter((entry) =>
      agentFilter === 'active' ? entry.active : true,
    )
    if (!query) return list
    return list.filter((a) => `${a.title} ${a.preview ?? ''}`.toLowerCase().includes(query))
  }, [agentFilter, pagedAgents, query, taskSession, treeSubAgents])

  const defaultBgTasks = useMemo(() => {
    const list = allBgTasks.filter((task) => {
      if (isRunningBgTask(task)) return true
      if (task.status === 'interrupted') {
        const ts = Date.parse(task.finishedAt || task.startedAt || '')
        return Number.isNaN(ts) || nowMs - ts <= INTERRUPTED_SURFACE_WINDOW_MS
      }
      const exp = bgGraceRef.current.get(task.id)
      if (exp !== undefined && exp > nowMs) return true
      if (task.finishedAt) {
        const fin = Date.parse(task.finishedAt)
        if (!Number.isNaN(fin) && nowMs - fin >= 0 && nowMs - fin < GRACE_WINDOW_MS) return true
      }
      return false
    })
    if (!query) return list
    return list.filter((task) => `${task.command} ${task.outputPreview ?? ''}`.toLowerCase().includes(query))
  }, [allBgTasks, nowMs, query])

  const visibleHistoryTasks = useMemo(() => {
    const activeIds = new Set(defaultBgTasks.map((tItem) => tItem.id))
    const source = (historyTasks.length > 0
      ? historyTasks
      : allBgTasks.filter((tItem) => !isRunningBgTask(tItem))
    ).filter((tItem) => !activeIds.has(tItem.id))
    if (!query) return source
    return source.filter((task) => `${task.command} ${task.error ?? ''}`.toLowerCase().includes(query))
  }, [allBgTasks, defaultBgTasks, historyTasks, query])

  const visibleCronTasks = useMemo(() => {
    if (!query) return cronTasks
    return cronTasks.filter((c) => `${c.message} ${c.cronExpr ?? ''}`.toLowerCase().includes(query))
  }, [cronTasks, query])

  const openSubAgentSplit = useCallback((agent: SubAgentEntry) => {
    const target = {
      subAgentRole: agent.role,
      subAgentInstance: agent.instance,
      parentChatID: agent.parentChatID,
      parentChannel: agent.parentChannel,
      agentChatID: agent.agentChatID,
    }
    const tabId = tabManager.openTab({
      type: 'agent',
      title: agent.title,
      icon: 'bot',
      closable: true,
      data: target,
    })
    if (tabId) tabManager.splitRight?.(tabId)
  }, [tabManager])

  const openBgTaskSplit = useCallback((task: BgTask) => {
    if (!taskSession) return
    const tabId = tabManager.openTab({
      type: 'background',
      title: task.command || task.id,
      icon: 'background',
      closable: true,
      data: {
        taskID: task.id,
        command: task.command,
        taskChannel: taskSession.channel,
        taskChatID: taskSession.chatID,
      },
    })
    if (tabId) tabManager.splitRight?.(tabId)
  }, [tabManager, taskSession])

  const filteredSecondaryPanels = useMemo(() => {
    const q = filterQuery.trim().toLowerCase()
    if (!q) return secondaryPanels
    return secondaryPanels.filter((def) => {
      const label = (def.labelKey ? t(def.labelKey) : def.title).toLowerCase()
      return label.includes(q) || def.id.toLowerCase().includes(q)
    })
  }, [secondaryPanels, filterQuery, t])

  const hasSubagentsRunningCount = useMemo(
    () => treeSubAgents.filter((a) => a.active).length,
    [treeSubAgents],
  )
  const hasLineageNodes = (lineage.nodes?.length ?? 0) > 1
  const hasCronTasks = visibleCronTasks.length > 0

  return (
    <TooltipProvider delayDuration={180}>
      <div
        data-testid="right-context-drawer-clip"
        className={cn(
          'relative h-full shrink-0 overflow-hidden',
          isResizing
            ? 'transition-none'
            : 'transition-[width] duration-[220ms] ease-[cubic-bezier(0.22,1,0.36,1)]',
        )}
        style={{ width: open ? width : 0 }}
      >
        <aside
          data-testid="right-context-drawer"
          data-open={open ? 'true' : 'false'}
          aria-hidden={!open}
          style={{ width }}
          className={cn(
            'relative flex h-full flex-col overflow-hidden border-l border-border bg-bg-secondary will-change-[transform,opacity]',
            isResizing
              ? 'transition-none'
              : 'transition-[transform,opacity] duration-[220ms] ease-[cubic-bezier(0.22,1,0.36,1)]',
            open ? 'pointer-events-auto translate-x-0 opacity-100' : 'pointer-events-none translate-x-3 opacity-0',
          )}
        >
          {/* Left-edge drag resize handle */}
          <div
            role="separator"
            aria-orientation="vertical"
            aria-label={t('drawer.resizeAria')}
            onPointerDown={onResizeStart}
            className="absolute top-3 bottom-3 left-0 z-20 w-1.5 cursor-col-resize rounded-full bg-transparent transition-colors hover:bg-app-accent/45"
          />

          {/* Sub-view header bar when inspecting Files, Terminal, or a Plugin/Tool panel inline */}
          {activeView !== 'overview' ? (
            <div className="flex h-11 shrink-0 items-center justify-between gap-2 border-b border-border/70 px-3">
              <button
                type="button"
                data-testid="right-drawer-back-overview"
                onClick={() => onChangeView('overview')}
                className="inline-flex min-w-0 cursor-pointer items-center gap-1.5 rounded-lg px-2 py-1 text-[12px] font-medium text-text-secondary transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
              >
                <ArrowLeft className="size-3.5 shrink-0" />
                <span className="truncate">
                  {activeView === 'files'
                    ? t('sidebar.files')
                    : activeView === 'terminal'
                      ? t('sidebar.terminal')
                      : activePluginPanel
                        ? (activePluginPanel.labelKey ? t(activePluginPanel.labelKey) : activePluginPanel.title)
                        : t('drawer.plugins')}
                </span>
              </button>
              <div className="flex shrink-0 items-center gap-1">
                {activePluginPanel?.headerExtra ? (
                  <div className="flex items-center">
                    {activePluginPanel.headerExtra({ tabManager })}
                  </div>
                ) : null}
                <button
                  type="button"
                  onClick={() => onChangeView('overview')}
                  aria-label={t('common.close')}
                  className="flex size-6 cursor-pointer items-center justify-center rounded-md text-text-muted transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
                >
                  <X className="size-3.5" />
                </button>
              </div>
            </div>
          ) : null}

          {activeView === 'files' && open ? (
            <div className="min-h-0 flex-1 overflow-hidden">
              <FileExplorer tabManager={tabManager} />
            </div>
          ) : activeView === 'terminal' && open ? (
            <div className="min-h-0 flex-1 overflow-hidden">
              <TerminalList terminalManager={terminalManager} />
            </div>
          ) : activePluginPanel && open ? (
            <div
              data-testid={`right-drawer-plugin-body-${activePluginPanel.id}`}
              className="flex min-h-0 flex-1 flex-col overflow-y-auto overflow-x-hidden"
            >
              {activePluginPanel.render({ tabManager })}
            </div>
          ) : (
            <div className="flex min-h-0 flex-1 flex-col overflow-y-auto overflow-x-hidden px-3 py-3">
              {/* Filter / Quick Search Input */}
              <div className="relative mb-3">
                <Search className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-text-muted" />
                <input
                  type="text"
                  data-testid="right-drawer-filter"
                  value={filterQuery}
                  onChange={(e) => setFilterQuery(e.target.value)}
                  placeholder={t('drawer.searchPlaceholder')}
                  className="h-8 w-full rounded-lg border border-border-subtle/80 bg-bg-primary/65 pr-7 pl-8 text-[12px] text-text-primary placeholder:text-text-muted/75 focus:border-border-strong focus:outline-none"
                />
                {filterQuery && (
                  <button
                    type="button"
                    aria-label={t('common.cancel')}
                    onClick={() => setFilterQuery('')}
                    className="absolute top-1/2 right-2 -translate-y-1/2 text-text-muted hover:text-text-primary"
                  >
                    <X className="size-3" />
                  </button>
                )}
              </div>

              {/* Quick Launchers */}
              <div className="mb-4 flex flex-col gap-0.5">
                <button
                  type="button"
                  data-testid="drawer-quick-files"
                  onClick={() => onChangeView('files')}
                  className="flex w-full cursor-pointer items-center gap-2.5 rounded-lg px-2 py-1.5 text-left text-[12.5px] font-medium text-text-secondary transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
                >
                  <FolderTree className="size-3.5 shrink-0 text-text-muted" />
                  <span className="truncate">{t('sidebar.files')}</span>
                </button>
                <button
                  type="button"
                  data-testid="drawer-quick-terminal"
                  onClick={() => onChangeView('terminal')}
                  className="flex w-full cursor-pointer items-center gap-2.5 rounded-lg px-2 py-1.5 text-left text-[12.5px] font-medium text-text-secondary transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
                >
                  <Terminal className="size-3.5 shrink-0 text-text-muted" />
                  <span className="truncate">{t('sidebar.terminal')}</span>
                </button>
                <button
                  type="button"
                  data-testid="drawer-quick-timemachine"
                  onClick={() => dispatchOpenSessionTimeMachine()}
                  className="flex w-full cursor-pointer items-center gap-2.5 rounded-lg px-2 py-1.5 text-left text-[12.5px] font-medium text-text-secondary transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
                >
                  <History className="size-3.5 shrink-0 text-text-muted" />
                  <span className="truncate">{t('session.timeMachineTrigger')}</span>
                </button>
              </div>

              <div className="mb-3 h-px bg-border/60" />

              {/* Subagents Section */}
              <section data-testid="drawer-section-subagents" className="mb-4 flex flex-col gap-1.5">
                <div className="flex items-center justify-between px-1">
                  <div className="flex items-center gap-1.5">
                    <h3 className="text-[11px] font-semibold tracking-wide text-text-muted uppercase">
                      {t('sidebar.tasksSubAgents')}
                    </h3>
                    {hasSubagentsRunningCount > 0 && (
                      <span
                        data-testid="drawer-subagents-count"
                        className="rounded-full bg-text-primary/[0.07] px-1.5 py-px font-mono text-[10px] tabular-nums text-text-secondary"
                      >
                        {hasSubagentsRunningCount}
                      </span>
                    )}
                  </div>
                  <button
                    type="button"
                    data-testid="right-drawer-subagents-see-all"
                    onClick={() => setSubagentsExpanded((v) => !v)}
                    className="cursor-pointer rounded px-1.5 py-0.5 text-[11px] font-medium text-text-muted transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
                  >
                    {subagentsExpanded ? t('drawer.hideAll') : t('drawer.seeAll')}
                  </button>
                </div>

                {!subagentsExpanded ? (
                  visibleDefaultSubAgents.length > 0 ? (
                    <div className="flex flex-col gap-1">
                      {visibleDefaultSubAgents.map((agent) => (
                        <SubAgentRow key={agent.key} agent={agent} onOpen={() => openSubAgentSplit(agent)} />
                      ))}
                    </div>
                  ) : null
                ) : (
                  <div data-testid="drawer-subagents-history" className="flex flex-col gap-1.5">
                    <div className="flex items-center gap-1 px-1">
                      <button
                        type="button"
                        data-testid="subagents-filter-all"
                        onClick={() => setAgentFilter('all')}
                        className={cn(
                          'cursor-pointer rounded-md px-2 py-0.5 text-[11px] font-medium transition-colors',
                          agentFilter === 'all'
                            ? 'bg-text-primary/[0.08] text-text-primary'
                            : 'text-text-muted hover:text-text-primary',
                        )}
                      >
                        {t('drawer.filterAll')}
                      </button>
                      <button
                        type="button"
                        data-testid="subagents-filter-active"
                        onClick={() => setAgentFilter('active')}
                        className={cn(
                          'cursor-pointer rounded-md px-2 py-0.5 text-[11px] font-medium transition-colors',
                          agentFilter === 'active'
                            ? 'bg-text-primary/[0.08] text-text-primary'
                            : 'text-text-muted hover:text-text-primary',
                        )}
                      >
                        {t('drawer.filterActive')}
                      </button>
                    </div>
                    {agentsLoading ? (
                      <div className="flex items-center justify-center py-3">
                        <Loader2 className="size-3.5 animate-spin text-text-muted" />
                      </div>
                    ) : (
                      <>
                        {visibleAllSubAgents.map((agent) => (
                          <SubAgentRow key={agent.key} agent={agent} onOpen={() => openSubAgentSplit(agent)} />
                        ))}
                        {agentsHasMore && (
                          <button
                            type="button"
                            data-testid="subagents-load-more"
                            disabled={agentsLoadingMore}
                            onClick={() => void loadAgentsPage(agentsNextCursor)}
                            className="mt-0.5 flex w-full cursor-pointer items-center justify-center gap-1.5 rounded-lg border border-border-subtle/70 py-1 text-[11.5px] font-medium text-text-secondary transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary disabled:opacity-50"
                          >
                            {agentsLoadingMore && <Loader2 className="size-3 animate-spin" />}
                            <span>{t('sidebar.loadMore')}</span>
                          </button>
                        )}
                      </>
                    )}
                  </div>
                )}
              </section>

              {/* Background Tasks Section */}
              <section data-testid="drawer-section-tasks" className="mb-4 flex flex-col gap-1.5">
                <div className="flex items-center justify-between px-1">
                  <div className="flex items-center gap-1.5">
                    <h3 className="text-[11px] font-semibold tracking-wide text-text-muted uppercase">
                      {t('sidebar.tasksBg')}
                    </h3>
                    {bgTasks.length > 0 && (
                      <span
                        data-testid="drawer-tasks-count"
                        className="rounded-full bg-text-primary/[0.07] px-1.5 py-px font-mono text-[10px] tabular-nums text-text-secondary"
                      >
                        {bgTasks.length}
                      </span>
                    )}
                  </div>
                  <button
                    type="button"
                    data-testid="right-drawer-tasks-see-all"
                    onClick={() => setTasksExpanded((v) => !v)}
                    className="cursor-pointer rounded px-1.5 py-0.5 text-[11px] font-medium text-text-muted transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
                  >
                    {tasksExpanded ? t('drawer.hideAll') : t('drawer.seeAll')}
                  </button>
                </div>

                {/* Default active + 15s grace + freshly-restarted interrupted */}
                {defaultBgTasks.length > 0 && (
                  <div className="flex flex-col gap-1">
                    {defaultBgTasks.map((task) => {
                      const running = isRunningBgTask(task)
                      const liveLine = liveTails.get(task.id)?.lastLine || task.outputPreview
                      return (
                        <div
                          key={task.id}
                          data-testid={`drawer-bg-task-${task.id}`}
                          className="group flex items-start gap-2 rounded-lg bg-bg-tertiary/70 px-2.5 py-1.5 transition-colors hover:bg-text-primary/[0.06]"
                        >
                          <BgTaskIcon task={task} />
                          <button
                            type="button"
                            onClick={() => openBgTaskSplit(task)}
                            className="min-w-0 flex-1 cursor-pointer text-left"
                          >
                            <p className="truncate font-mono text-[11.5px] font-medium text-text-primary">
                              {task.command}
                            </p>
                            {running && liveLine ? (
                              <p className="mt-0.5 truncate font-mono text-[10.5px] text-text-muted">
                                {liveLine}
                              </p>
                            ) : (
                              <p className={cn(
                                'mt-0.5 truncate text-[10.5px]',
                                task.status === 'interrupted' ? 'text-amber-500' : 'text-text-muted',
                              )}>
                                {task.status === 'interrupted'
                                  ? 'interrupted'
                                  : task.error
                                    ? task.error
                                    : running
                                      ? 'running'
                                      : `exit ${task.exitCode}`}
                              </p>
                            )}
                          </button>
                          {running && (
                            <Tooltip>
                              <TooltipTrigger asChild>
                                <button
                                  type="button"
                                  aria-label={t('drawer.stopTask')}
                                  onClick={() => void killBgTask(task.id)}
                                  className="mt-0.5 flex size-5 shrink-0 cursor-pointer items-center justify-center rounded text-text-muted opacity-0 transition-opacity group-hover:opacity-100 hover:bg-rose-500/15 hover:text-rose-500 focus:opacity-100"
                                >
                                  <Square className="size-3 fill-current" />
                                </button>
                              </TooltipTrigger>
                              <TooltipContent side="left" sideOffset={4}>
                                {t('drawer.stopTask')}
                              </TooltipContent>
                            </Tooltip>
                          )}
                        </div>
                      )
                    })}
                  </div>
                )}

                {/* Paginated Background Task History */}
                {tasksExpanded && (
                  <div data-testid="drawer-tasks-history" className="mt-1 flex flex-col gap-1">
                    {tasksLoading ? (
                      <div className="flex items-center justify-center py-3">
                        <Loader2 className="size-3.5 animate-spin text-text-muted" />
                      </div>
                    ) : (
                      <>
                        {visibleHistoryTasks.map((task) => {
                          const interrupted = task.status === 'interrupted'
                          const ok = !task.error && !interrupted && task.status !== 'killed' && task.status !== 'error' && task.exitCode === 0
                          return (
                            <button
                              key={`hist:${task.id}`}
                              type="button"
                              data-testid={`drawer-bg-history-${task.id}`}
                              onClick={() => openBgTaskSplit(task)}
                              className="flex w-full cursor-pointer items-start gap-2 rounded-lg px-2 py-1.5 text-left transition-colors hover:bg-text-primary/[0.06]"
                            >
                              {interrupted ? (
                                <Zap className="mt-0.5 size-3.5 shrink-0 text-amber-500" />
                              ) : ok ? (
                                <Check className="mt-0.5 size-3.5 shrink-0 text-emerald-500" />
                              ) : (
                                <X className="mt-0.5 size-3.5 shrink-0 text-rose-500" />
                              )}
                              <div className="min-w-0 flex-1">
                                <p className="truncate font-mono text-[11.5px] text-text-primary">
                                  {task.command}
                                </p>
                                <p className="mt-0.5 truncate font-mono text-[10.5px] text-text-muted">
                                  {interrupted
                                    ? 'interrupted'
                                    : task.status === 'killed'
                                      ? 'killed'
                                      : `exit ${task.exitCode}`}
                                  {task.finishedAt ? ` · ${formatCompactTime(task.finishedAt)}` : ''}
                                </p>
                              </div>
                            </button>
                          )
                        })}
                        {tasksHasMore && (
                          <button
                            type="button"
                            data-testid="tasks-load-more"
                            disabled={tasksLoadingMore}
                            onClick={() => void loadTasksHistoryPage(tasksNextCursor)}
                            className="mt-0.5 flex w-full cursor-pointer items-center justify-center gap-1.5 rounded-lg border border-border-subtle/70 py-1 text-[11.5px] font-medium text-text-secondary transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary disabled:opacity-50"
                          >
                            {tasksLoadingMore && <Loader2 className="size-3 animate-spin" />}
                            <span>{t('sidebar.loadMore')}</span>
                          </button>
                        )}
                      </>
                    )}
                  </div>
                )}
              </section>

              {/* Conditional Scheduled (Cron) — hidden when 0 */}
              {hasCronTasks && (
                <section data-testid="drawer-section-cron" className="mb-4 flex flex-col gap-1.5">
                  <div className="flex items-center justify-between px-1">
                    <h3 className="text-[11px] font-semibold tracking-wide text-text-muted uppercase">
                      {t('sidebar.tasksCron')}
                    </h3>
                    <span className="rounded-full bg-text-primary/[0.07] px-1.5 py-px font-mono text-[10px] tabular-nums text-text-secondary">
                      {visibleCronTasks.length}
                    </span>
                  </div>
                  <div className="flex flex-col gap-1">
                    {visibleCronTasks.map((task) => {
                      const schedule = task.cronExpr
                        || (task.everySeconds ? `every ${task.everySeconds}s` : '')
                        || task.at
                        || (task.delaySeconds ? `delay ${task.delaySeconds}s` : '')
                      return (
                        <div
                          key={task.id}
                          className="flex items-start gap-2 rounded-lg bg-bg-tertiary/70 px-2.5 py-1.5"
                        >
                          <AlarmClock className="mt-0.5 size-3.5 shrink-0 text-text-muted" />
                          <div className="min-w-0 flex-1">
                            <p className="truncate text-[12px] text-text-primary">{task.message}</p>
                            {schedule && (
                              <p className="mt-0.5 flex items-center gap-1 truncate font-mono text-[10.5px] text-text-muted">
                                <Clock className="size-2.5 shrink-0" />
                                {schedule}
                              </p>
                            )}
                          </div>
                          <Tooltip>
                            <TooltipTrigger asChild>
                              <button
                                type="button"
                                aria-label={t('common.delete')}
                                onClick={() => void removeCronTask(task.id)}
                                className="flex size-5 shrink-0 cursor-pointer items-center justify-center rounded text-text-muted hover:bg-rose-500/10 hover:text-rose-500"
                              >
                                <Trash2 className="size-3" />
                              </button>
                            </TooltipTrigger>
                            <TooltipContent side="left" sideOffset={4}>
                              {t('common.delete')}
                            </TooltipContent>
                          </Tooltip>
                        </div>
                      )
                    })}
                  </div>
                </section>
              )}

              {/* Conditional Session Lineage — hidden when <= 1 node */}
              {hasLineageNodes && (
                <section data-testid="drawer-section-lineage" className="mb-2 flex flex-col gap-1.5">
                  <div className="flex items-center justify-between px-1">
                    <h3 className="text-[11px] font-semibold tracking-wide text-text-muted uppercase">
                      {t('drawer.lineage')}
                    </h3>
                    <span className="rounded-full bg-text-primary/[0.07] px-1.5 py-px font-mono text-[10px] tabular-nums text-text-secondary">
                      {lineage.nodes.length}
                    </span>
                  </div>
                  <div className="flex flex-col gap-1">
                    {lineage.nodes.map((node) => {
                      const isCurrent = node.chat_id === lineage.current?.chat_id
                      const isArch = node.visibility === 'rewind_archived'
                      const isSide = node.visibility === 'side'
                      const isZhLocale = (t('drawer.lineage') || '').includes('谱系')
                      const label = isArch ? branchDisplayTitle(node) : (node.label || branchDisplayTitle(node))
                      const reply = branchReplySummary(node, isZhLocale)
                      const delta = formatBranchTurnDelta(node.own_turn_count, isZhLocale)
                      const rel = formatBranchRelativeTime(node.last_active_ns, isZhLocale)
                      const incomplete = (node.own_turn_count ?? 0) > 0 && node.has_reply === false
                      return (
                        <div
                          key={`${node.tenant_id}:${node.chat_id}`}
                          className={cn(
                            'group rounded-lg px-2 py-1.5 text-left text-[12px] transition-colors',
                            isCurrent
                              ? 'bg-text-primary/[0.065] font-medium text-text-primary'
                              : 'text-text-secondary hover:bg-text-primary/[0.05] hover:text-text-primary',
                          )}
                        >
                          <div className="flex items-center gap-1.5">
                            {isArch ? (
                              <History className="size-3.5 shrink-0 text-amber-500" />
                            ) : (
                              <GitBranch className={cn('size-3.5 shrink-0', isSide ? 'text-indigo-400' : 'text-text-muted')} />
                            )}
                            <button
                              type="button"
                              onClick={() => {
                                if (isArch) {
                                  if (!taskSession?.chatID) return
                                  const ch = taskSession.channel || 'web'
                                  const cid = taskSession.chatID
                                  void switchRewindBranch({ channel: ch, chatID: cid }, node.tenant_id)
                                    .then(() => {
                                      dispatchSessionHistoryInvalidated(ch, cid)
                                      notifyLineageChanged()
                                    })
                                    .catch(() => undefined)
                                  return
                                }
                                openAgentSessionTab(tabManager, node.chat_id, node.channel || 'web', label)
                                void sessionStore.switchSession(node.chat_id, node.channel || 'web')
                              }}
                              className="min-w-0 flex-1 cursor-pointer truncate text-left"
                              title={label}
                            >
                              {label}
                            </button>
                            {node.fork_turn_id ? (
                              <span className="shrink-0 font-mono text-[9.5px] tabular-nums text-text-muted/75">
                                #{node.fork_turn_id}
                              </span>
                            ) : null}
                            {(node.own_turn_count ?? 0) > 0 && (
                              <span className="shrink-0 rounded bg-text-primary/[0.06] px-1 py-px font-mono text-[9.5px] tabular-nums text-text-muted">
                                {delta}
                              </span>
                            )}
                            {incomplete && (
                              <span className="shrink-0 rounded bg-amber-500/15 px-1 py-px text-[9.5px] text-amber-600 dark:text-amber-400">
                                {isZhLocale ? '未回复' : 'No reply'}
                              </span>
                            )}
                            {!isCurrent && (
                              <button
                                type="button"
                                title={isArch ? (isZhLocale ? '右侧只读快照对照' : 'Compare in read-only right split') : (isZhLocale ? '右侧分屏对照' : 'Open in right split')}
                                onClick={() => {
                                  if (isArch) {
                                    if (!taskSession?.chatID) return
                                    tabManager.openTab({
                                      type: 'agent',
                                      title: `${label} (${isZhLocale ? '快照' : 'Snapshot'})`,
                                      icon: 'history',
                                      closable: true,
                                      data: {
                                        filePath: taskSession.chatID,
                                        channel: taskSession.channel || 'web',
                                        splitCompanion: true,
                                        snapshotTenantID: node.tenant_id,
                                        snapshotLabel: label,
                                        snapshotTurnID: node.fork_turn_id,
                                      },
                                    })
                                    return
                                  }
                                  tabManager.openTab({
                                    type: 'agent',
                                    title: label,
                                    icon: 'bot',
                                    closable: true,
                                    data: {
                                      filePath: node.chat_id,
                                      channel: node.channel || 'web',
                                      splitCompanion: true,
                                    },
                                  })
                                }}
                                className="inline-flex size-5 shrink-0 cursor-pointer items-center justify-center rounded text-text-muted opacity-70 hover:bg-bg-elevated hover:text-text-primary group-hover:opacity-100"
                              >
                                <Columns2 className="size-3" />
                              </button>
                            )}
                          </div>
                          {(reply || rel) && (
                            <div className="mt-0.5 flex items-center justify-between gap-2 pl-5 text-[10.5px] text-text-muted/80">
                              <span className="min-w-0 flex-1 truncate">{reply}</span>
                              {rel && <span className="shrink-0 font-mono text-[9.5px] tabular-nums">{rel}</span>}
                            </div>
                          )}
                        </div>
                      )
                    })}
                  </div>
                </section>
              )}

              {/* Registered Plugin & Secondary Tool Panels */}
              {filteredSecondaryPanels.length > 0 && (
                <section data-testid="drawer-section-plugins" className="mb-2 flex flex-col gap-1.5">
                  <div className="flex items-center justify-between px-1">
                    <h3 className="text-[11px] font-semibold tracking-wide text-text-muted uppercase">
                      {t('drawer.pluginsSection')}
                    </h3>
                    <span className="rounded-full bg-text-primary/[0.07] px-1.5 py-px font-mono text-[10px] tabular-nums text-text-secondary">
                      {filteredSecondaryPanels.length}
                    </span>
                  </div>
                  <div className="flex flex-col gap-0.5">
                    {filteredSecondaryPanels.map((def) => {
                      const Icon = resolveSecondaryPanelIcon(def)
                      const label = def.labelKey ? t(def.labelKey) : def.title
                      const badge = def.badges?.() ?? null
                      return (
                        <button
                          key={def.id}
                          type="button"
                          data-testid={`drawer-plugin-item-${def.id}`}
                          onClick={() => onChangeView(`panel:${def.id}`)}
                          className="flex w-full cursor-pointer items-center gap-2 rounded-lg px-2 py-1.5 text-left text-[12px] text-text-secondary transition-colors hover:bg-text-primary/[0.05] hover:text-text-primary"
                        >
                          <Icon className="size-3.5 shrink-0 text-text-muted" />
                          <span className="min-w-0 flex-1 truncate">{label}</span>
                          {badge ? (
                            <span
                              className="shrink-0 rounded-full px-1.5 py-px font-mono text-[9.5px] font-semibold tabular-nums"
                              style={{
                                background: `color-mix(in srgb, ${badge.color} 18%, transparent)`,
                                color: badge.color,
                              }}
                            >
                              {badge.text}
                            </span>
                          ) : null}
                        </button>
                      )
                    })}
                  </div>
                </section>
              )}
            </div>
          )}
        </aside>
      </div>
    </TooltipProvider>
  )
}

function SubAgentRow({
  agent,
  onOpen,
}: {
  agent: SubAgentEntry
  onOpen: () => void
}) {
  const depth = Math.min(agent.depth ?? 0, 4)
  return (
    <button
      type="button"
      data-testid={`drawer-subagent-${agent.agentChatID}`}
      data-depth={depth}
      onClick={onOpen}
      style={depth > 0 ? { paddingLeft: `calc(0.625rem + ${depth * 0.85}rem)` } : undefined}
      className="group relative flex w-full cursor-pointer items-start gap-2 rounded-lg bg-bg-tertiary/70 px-2.5 py-1.5 text-left transition-colors hover:bg-text-primary/[0.06]"
    >
      {depth > 0 && (
        <svg
          aria-hidden
          viewBox="0 0 16 16"
          fill="none"
          className="mt-0.5 -ml-1 size-3 shrink-0 text-text-muted/65"
        >
          <path
            d="M4 1.5v7.5a4 4 0 0 0 4 4h6"
            stroke="currentColor"
            strokeWidth="1.4"
            strokeLinecap="round"
          />
        </svg>
      )}
      <span
        aria-hidden
        className={cn(
          'mt-1.5 size-1.5 shrink-0 rounded-full',
          agent.active ? 'animate-pulse bg-emerald-500' : 'bg-text-muted/40',
        )}
      />
      <Bot className="mt-0.5 size-3.5 shrink-0 text-text-muted" />
      <div className="min-w-0 flex-1">
        <p className="truncate text-[12px] font-medium text-text-primary">{agent.title}</p>
        <p className="mt-0.5 truncate text-[10.5px] text-text-muted">
          {agent.preview || agent.status || (agent.active ? 'running' : 'idle')}
        </p>
      </div>
      <Columns2 className="mt-0.5 size-3 shrink-0 text-text-muted opacity-0 transition-opacity group-hover:opacity-100" />
    </button>
  )
}

function toSubAgentEntryFromTree(agent: SessionInfo, fallbackParent: SessionSelector): SubAgentEntry {
  const fullKey = agent.fullKey || agent.agentChatID || agent.chatID
  return {
    key: fullKey,
    role: agent.role || parseAgentChatID(fullKey)?.role || 'subagent',
    instance: agent.instance || parseAgentChatID(fullKey)?.instance || '',
    title: subAgentTitle(agent),
    parentChannel: agent.parentChannel || fallbackParent.channel,
    parentChatID: agent.parentChatID || fallbackParent.chatID,
    agentChatID: fullKey,
    status: agent.status || (agent.running ? 'running' : 'idle'),
    active: isActiveSubAgent(agent),
    preview: agent.preview,
    updatedAt: agent.lastActive || agent.createdAt,
  }
}

function toSubAgentEntryFromAPI(item: SessionAgentItem, fallbackParent: SessionSelector | null): SubAgentEntry {
  const active = item.status === 'running' || item.status === 'waiting_input' || item.status === 'pending'
  return {
    key: item.agent_key,
    role: item.role_name,
    instance: item.instance,
    title: item.instance ? `${item.role_name}/${item.instance}` : item.role_name,
    parentChannel: item.parent_channel || fallbackParent?.channel || 'web',
    parentChatID: item.parent_chat_id || fallbackParent?.chatID || '',
    agentChatID: item.agent_key,
    status: item.status,
    active,
    preview: item.task || item.last_reply,
    updatedAt: item.updated_at || item.last_reply_at,
  }
}

function dedupeAgents(items: SessionAgentItem[]): SessionAgentItem[] {
  const map = new Map<string, SessionAgentItem>()
  for (const item of items) {
    if (item.agent_key) map.set(item.agent_key, item)
  }
  return Array.from(map.values())
}

function dedupeTasks(items: BgTask[]): BgTask[] {
  const map = new Map<string, BgTask>()
  for (const item of items) {
    if (item.id) map.set(item.id, item)
  }
  return Array.from(map.values())
}

function formatCompactTime(iso: string): string {
  const ms = Date.parse(iso)
  if (Number.isNaN(ms)) return ''
  try {
    return new Date(ms).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })
  } catch {
    return ''
  }
}
