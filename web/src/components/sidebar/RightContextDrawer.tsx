/**
 * RightContextDrawer — XBot v6 Studio-Grade Context Drawer (Surpassing AGY).
 *
 * Design principles:
 *  - Borderless hairline editorial density (Warm Paper Light / Obsidian Dark)
 *  - Zero heavy grey card boxes; transparent rows with subtle hover tint
 *  - Compact top segmented Quick Launch strip (Files / Terminal / History / Review)
 *  - First-class `Artifacts` section with semantic file icons, review status & draft comment counts
 *  - Dynamic `Active` section (Subagents + Background Tasks) — auto-hidden when idle;
 *    full paginated history always accessible on demand
 *  - Minimalist vertical git-graph `Lineage` spine (single-line rows, hover split compare)
 *  - Collapsed single-line `Scheduled` accordion and pinned `Tools & Plugins` footer dock
 */
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  AlarmClock,
  ArrowLeft,
  Bot,
  Check,
  ChevronRight,
  Clock,
  Columns2,
  GitBranch,
  Loader2,
  Search,
  Square,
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
  formatBranchRelativeTime,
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
import { useSessionArtifacts } from '@/interactions/store'
import type { SessionArtifact } from '@/interactions/types'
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
import { ArtifactKindIcon } from '@/interactions/ArtifactKindIcon'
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

function formatArtifactBytes(bytes: number): string {
  if (!bytes || bytes < 1024) return `${bytes || 0} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`
}

export function RightContextDrawer({
  open,
  width,
  isResizing,
  onResizeStart,
  onClose,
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
  const sessionArtifacts = useSessionArtifacts(taskSession?.channel, taskSession?.chatID)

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

  // Accordion disclosure states (low-frequency sections collapsed by default for visual calm)
  const [artifactsExpanded, setArtifactsExpanded] = useState(false)
  const [cronExpanded, setCronExpanded] = useState(false)
  const [pluginsExpanded, setPluginsExpanded] = useState(false)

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

  useEffect(() => {
    setPagedAgents([])
    setAgentsNextCursor(undefined)
    setAgentsHasMore(false)
    setHistoryTasks([])
    setTasksNextCursor(undefined)
    setTasksHasMore(false)
  }, [sessionKey])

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

  const filteredArtifacts = useMemo(() => {
    if (!query) return sessionArtifacts
    return sessionArtifacts.filter((a) =>
      `${a.file_name} ${a.title} ${a.summary ?? ''} ${a.kind}`.toLowerCase().includes(query),
    )
  }, [sessionArtifacts, query])

  const visibleArtifacts = artifactsExpanded ? filteredArtifacts : filteredArtifacts.slice(0, 4)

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

  const filteredSecondaryPanels = useMemo(() => {
    if (!query) return secondaryPanels
    return secondaryPanels.filter((def) => {
      const label = (def.labelKey ? t(def.labelKey) : def.title).toLowerCase()
      return label.includes(query) || def.id.toLowerCase().includes(query)
    })
  }, [secondaryPanels, query, t])

  // Adaptive 3-Column rule: when opening a split work pane on screens < 1680px,
  // gracefully tuck the right context drawer away (+300px immediate breathing room).
  const autoTuckOnSplit = useCallback(() => {
    if (typeof window !== 'undefined' && window.innerWidth < 1680) {
      onClose()
    }
  }, [onClose])

  const openArtifactSplit = useCallback((art: SessionArtifact) => {
    const tabId = tabManager.openTab({
      type: 'artifact',
      title: art.title || art.file_name,
      icon: 'file',
      closable: true,
      data: {
        artifactId: art.id,
        artifactChannel: art.channel,
        artifactChatID: art.chat_id,
      },
    })
    if (tabId) tabManager.splitRight?.(tabId)
    autoTuckOnSplit()
  }, [tabManager, autoTuckOnSplit])

  const openSubAgentSplit = useCallback((agent: SubAgentEntry) => {
    const tabId = tabManager.openTab({
      type: 'agent',
      title: agent.title,
      icon: 'bot',
      closable: true,
      data: {
        subAgentRole: agent.role,
        subAgentInstance: agent.instance,
        parentChatID: agent.parentChatID,
        parentChannel: agent.parentChannel,
        agentChatID: agent.agentChatID,
      },
    })
    if (tabId) tabManager.splitRight?.(tabId)
    autoTuckOnSplit()
  }, [tabManager, autoTuckOnSplit])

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
    autoTuckOnSplit()
  }, [tabManager, taskSession, autoTuckOnSplit])

  const existingReviewTab = useMemo(
    () => tabManager.tabs.find((tab) => tab.type === 'review') ?? null,
    [tabManager.tabs],
  )

  const hasSubagentsRunningCount = useMemo(
    () => treeSubAgents.filter((a) => a.active).length,
    [treeSubAgents],
  )
  const hasActiveRunners = visibleDefaultSubAgents.length > 0 || defaultBgTasks.length > 0
  const hasLineageNodes = (lineage.nodes?.length ?? 0) > 1
  const hasCronTasks = visibleCronTasks.length > 0
  const effectiveCronOpen = cronExpanded || Boolean(query)
  const effectivePluginsOpen = pluginsExpanded || Boolean(query)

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
            'relative flex h-full flex-col overflow-hidden border-l border-border/80 bg-bg-secondary/95 will-change-[transform,opacity]',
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
            <div className="flex min-h-0 flex-1 flex-col overflow-hidden">
              {/* Top Sticky Search + Segmented Quick Launch Strip */}
              <div className="shrink-0 space-y-2.5 border-b border-border/60 px-3 pt-3 pb-2.5">
                <div className="relative">
                  <Search className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-text-muted/80" />
                  <input
                    type="text"
                    data-testid="right-drawer-filter"
                    value={filterQuery}
                    onChange={(e) => setFilterQuery(e.target.value)}
                    placeholder="搜索产物、文件、任务…"
                    className="h-8 w-full rounded-xl border border-border/75 bg-bg-primary/80 pr-9 pl-8 text-[12px] text-text-primary placeholder:text-text-muted/70 transition-colors focus:border-border-strong focus:bg-bg-primary focus:outline-none"
                  />
                  {filterQuery ? (
                    <button
                      type="button"
                      aria-label={t('common.cancel')}
                      onClick={() => setFilterQuery('')}
                      className="absolute top-1/2 right-2 -translate-y-1/2 cursor-pointer text-text-muted hover:text-text-primary"
                    >
                      <X className="size-3" />
                    </button>
                  ) : (
                    <kbd className="pointer-events-none absolute top-1/2 right-2.5 -translate-y-1/2 font-mono text-[10px] text-text-muted/65">
                      ⌘J
                    </kbd>
                  )}
                </div>

                {/* Compact Segmented Quick Launch Bar (saves ~85px vs stacked rows) */}
                <div
                  className={cn(
                    'grid gap-0.5 rounded-lg border border-border/70 bg-bg-primary/65 p-0.5 text-[11.5px] font-medium',
                    existingReviewTab ? 'grid-cols-4' : 'grid-cols-3',
                  )}
                >
                  {existingReviewTab && (
                    <button
                      type="button"
                      data-testid="drawer-quick-review"
                      onClick={() => tabManager.setActiveTab(existingReviewTab.id)}
                      className="cursor-pointer truncate rounded-md px-1.5 py-1 text-center text-text-primary transition-colors hover:bg-text-primary/[0.06]"
                    >
                      Review
                    </button>
                  )}
                  <button
                    type="button"
                    data-testid="drawer-quick-files"
                    onClick={() => onChangeView('files')}
                    className="cursor-pointer truncate rounded-md px-1.5 py-1 text-center text-text-secondary transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
                  >
                    {t('sidebar.files')}
                  </button>
                  <button
                    type="button"
                    data-testid="drawer-quick-terminal"
                    onClick={() => onChangeView('terminal')}
                    className="cursor-pointer truncate rounded-md px-1.5 py-1 text-center text-text-secondary transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
                  >
                    {t('sidebar.terminal')}
                  </button>
                  <button
                    type="button"
                    data-testid="drawer-quick-timemachine"
                    onClick={() => dispatchOpenSessionTimeMachine()}
                    className="cursor-pointer truncate rounded-md px-1.5 py-1 text-center text-text-secondary transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
                  >
                    History
                  </button>
                </div>
              </div>

              {/* Main Scrollable Hairline Body */}
              <div className="min-h-0 flex-1 divide-y divide-border/55 overflow-y-auto overflow-x-hidden px-3">
                {/* 1. First-Class Artifacts Section */}
                <section data-testid="drawer-section-artifacts" className="py-3">
                  <div className="mb-1.5 flex items-center justify-between px-1">
                    <div className="flex items-center gap-1.5">
                      <h3 className="text-[11.5px] font-semibold text-text-primary">
                        Artifacts
                      </h3>
                      {filteredArtifacts.length > 0 && (
                        <span
                          data-testid="drawer-artifacts-count"
                          className="font-mono text-[11px] tabular-nums text-text-muted"
                        >
                          {filteredArtifacts.length}
                        </span>
                      )}
                    </div>
                    {filteredArtifacts.length > 4 && (
                      <button
                        type="button"
                        onClick={() => setArtifactsExpanded((v) => !v)}
                        className="cursor-pointer text-[11px] font-medium text-text-muted transition-colors hover:text-text-primary"
                      >
                        {artifactsExpanded ? '收起' : 'See all ›'}
                      </button>
                    )}
                  </div>

                  {visibleArtifacts.length === 0 ? (
                    <p className="px-1 py-1 text-[11.5px] text-text-muted/70">
                      当前会话暂无产物
                    </p>
                  ) : (
                    <div className="space-y-0.5">
                      {visibleArtifacts.map((art) => (
                        <button
                          key={art.id}
                          type="button"
                          data-testid={`drawer-artifact-${art.id}`}
                          onClick={() => openArtifactSplit(art)}
                          className="group flex w-full cursor-pointer items-center gap-2 rounded-lg px-1.5 py-1.5 text-left transition-colors hover:bg-text-primary/[0.05]"
                        >
                          <ArtifactKindIcon kind={art.kind} className="shrink-0" />
                          <span
                            className="min-w-0 flex-1 truncate text-[12px] font-medium text-text-primary"
                            title={art.title && art.title !== art.file_name ? `${art.title} (${art.file_name})` : art.file_name}
                          >
                            {art.title || art.file_name}
                          </span>
                          {art.origin_agent && (
                            <span
                              title={`子代理: ${art.origin_agent}`}
                              className="max-w-[72px] shrink-0 truncate rounded bg-indigo-500/10 px-1 py-px font-mono text-[9.5px] text-indigo-600 dark:text-indigo-300"
                            >
                              {art.origin_agent}
                            </span>
                          )}
                          {art.draft_comment_count > 0 ? (
                            <span className="shrink-0 rounded-md bg-indigo-500/15 px-1.5 py-px font-mono text-[10px] font-semibold text-indigo-600 dark:text-indigo-300">
                              {art.draft_comment_count}
                            </span>
                          ) : art.review_status === 'waiting' ? (
                            <span className="flex shrink-0 items-center gap-1 text-[10.5px] text-amber-600 dark:text-amber-400">
                              <span className="size-1.5 rounded-full bg-amber-500" />
                              <span>v{art.version}</span>
                            </span>
                          ) : (
                            <span className="shrink-0 font-mono text-[10px] text-text-muted/75">
                              {art.kind === 'html' ? 'Interactive' : formatArtifactBytes(art.size_bytes)}
                            </span>
                          )}
                        </button>
                      ))}
                    </div>
                  )}
                </section>

                {/* 2. Dynamic Active Section (Running Subagents + BgTasks — auto-hidden when idle!) */}
                {(hasActiveRunners || subagentsExpanded || tasksExpanded) && (
                  <section data-testid="drawer-section-active" className="py-3">
                    <div className="mb-1.5 flex items-center justify-between px-1">
                      <div className="flex items-center gap-1.5">
                        <h3 className="text-[11.5px] font-semibold text-text-primary">
                          Active
                        </h3>
                        {(hasSubagentsRunningCount + bgTasks.length) > 0 && (
                          <span className="font-mono text-[11px] tabular-nums text-emerald-600 dark:text-emerald-400">
                            {hasSubagentsRunningCount + bgTasks.length}
                          </span>
                        )}
                      </div>
                      <div className="flex items-center gap-2 text-[10.5px] font-medium text-text-muted">
                        <button
                          type="button"
                          data-testid="right-drawer-subagents-see-all"
                          onClick={() => setSubagentsExpanded((v) => !v)}
                          className={cn(
                            'cursor-pointer transition-colors hover:text-text-primary',
                            subagentsExpanded && 'text-text-primary',
                          )}
                        >
                          {subagentsExpanded ? '收起代理' : '子代理'}
                        </button>
                        <button
                          type="button"
                          data-testid="right-drawer-tasks-see-all"
                          onClick={() => setTasksExpanded((v) => !v)}
                          className={cn(
                            'cursor-pointer transition-colors hover:text-text-primary',
                            tasksExpanded && 'text-text-primary',
                          )}
                        >
                          {tasksExpanded ? '收起命令' : '命令历史'}
                        </button>
                      </div>
                    </div>

                    {/* Active / grace Subagents (flat hairline rows) */}
                    {!subagentsExpanded && visibleDefaultSubAgents.length > 0 && (
                      <div data-testid="drawer-section-subagents" className="space-y-0.5">
                        {visibleDefaultSubAgents.map((agent) => (
                          <SubAgentRow key={agent.key} agent={agent} onOpen={() => openSubAgentSplit(agent)} />
                        ))}
                      </div>
                    )}

                    {/* Expanded Subagents History */}
                    {subagentsExpanded && (
                      <div data-testid="drawer-subagents-history" className="mb-2 space-y-1">
                        <div className="flex items-center gap-1 px-1">
                          <button
                            type="button"
                            data-testid="subagents-filter-all"
                            onClick={() => setAgentFilter('all')}
                            className={cn(
                              'cursor-pointer rounded-md px-2 py-0.5 text-[10.5px] font-medium transition-colors',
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
                              'cursor-pointer rounded-md px-2 py-0.5 text-[10.5px] font-medium transition-colors',
                              agentFilter === 'active'
                                ? 'bg-text-primary/[0.08] text-text-primary'
                                : 'text-text-muted hover:text-text-primary',
                            )}
                          >
                            {t('drawer.filterActive')}
                          </button>
                        </div>
                        {agentsLoading ? (
                          <div className="flex items-center justify-center py-2">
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
                                className="mt-1 flex w-full cursor-pointer items-center justify-center gap-1.5 rounded-lg border border-border/70 py-1 text-[11px] font-medium text-text-secondary hover:bg-text-primary/[0.05]"
                              >
                                {agentsLoadingMore && <Loader2 className="size-3 animate-spin" />}
                                <span>{t('sidebar.loadMore')}</span>
                              </button>
                            )}
                          </>
                        )}
                      </div>
                    )}

                    {/* Active / grace Background Tasks (borderless hairline rows!) */}
                    {defaultBgTasks.length > 0 && (
                      <div data-testid="drawer-section-tasks" className="mt-0.5 space-y-0.5">
                        {defaultBgTasks.map((task) => {
                          const running = isRunningBgTask(task)
                          const liveLine = liveTails.get(task.id)?.lastLine || task.outputPreview
                          return (
                            <div
                              key={task.id}
                              data-testid={`drawer-bg-task-${task.id}`}
                              className="group flex items-start gap-2 rounded-lg px-1.5 py-1.5 transition-colors hover:bg-text-primary/[0.05]"
                            >
                              {running ? (
                                <span className="mt-1.5 size-2 shrink-0 animate-pulse rounded-full bg-emerald-500 ring-2 ring-emerald-500/20" />
                              ) : (
                                <BgTaskIcon task={task} />
                              )}
                              <button
                                type="button"
                                onClick={() => openBgTaskSplit(task)}
                                className="min-w-0 flex-1 cursor-pointer text-left"
                              >
                                <p className="truncate font-mono text-[11.5px] font-medium text-text-primary">
                                  {task.command}
                                </p>
                                {(running && liveLine) ? (
                                  <p className="mt-0.5 truncate font-mono text-[10px] text-text-muted">
                                    {liveLine}
                                  </p>
                                ) : !running ? (
                                  <p className={cn(
                                    'mt-0.5 truncate text-[10px]',
                                    task.status === 'interrupted' ? 'text-amber-500' : 'text-text-muted',
                                  )}>
                                    {task.status === 'interrupted' ? 'interrupted' : task.error || `exit ${task.exitCode}`}
                                  </p>
                                ) : null}
                              </button>
                              {running && (
                                <Tooltip>
                                  <TooltipTrigger asChild>
                                    <button
                                      type="button"
                                      aria-label={t('drawer.stopTask')}
                                      onClick={() => void killBgTask(task.id)}
                                      className="mt-0.5 flex size-5 shrink-0 cursor-pointer items-center justify-center rounded text-text-muted opacity-55 transition-opacity group-hover:opacity-100 hover:bg-rose-500/15 hover:text-rose-500"
                                    >
                                      <Square className="size-2.5 fill-current" />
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

                    {/* Expanded Background Task History */}
                    {tasksExpanded && (
                      <div data-testid="drawer-tasks-history" className="mt-1 space-y-0.5">
                        {tasksLoading ? (
                          <div className="flex items-center justify-center py-2">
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
                                  className="flex w-full cursor-pointer items-center gap-2 rounded-lg px-1.5 py-1 text-left transition-colors hover:bg-text-primary/[0.05]"
                                >
                                  {interrupted ? (
                                    <Zap className="size-3 shrink-0 text-amber-500" />
                                  ) : ok ? (
                                    <Check className="size-3 shrink-0 text-emerald-500" />
                                  ) : (
                                    <X className="size-3 shrink-0 text-rose-500" />
                                  )}
                                  <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-text-secondary">
                                    {task.command}
                                  </span>
                                  {task.finishedAt && (
                                    <span className="shrink-0 font-mono text-[9.5px] text-text-muted/75">
                                      {formatCompactTime(task.finishedAt)}
                                    </span>
                                  )}
                                </button>
                              )
                            })}
                            {tasksHasMore && (
                              <button
                                type="button"
                                data-testid="tasks-load-more"
                                disabled={tasksLoadingMore}
                                onClick={() => void loadTasksHistoryPage(tasksNextCursor)}
                                className="mt-1 flex w-full cursor-pointer items-center justify-center gap-1.5 rounded-lg border border-border/70 py-1 text-[11px] font-medium text-text-secondary hover:bg-text-primary/[0.05]"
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
                )}

                {/* Quiet inline history links when idle so paginated history is still 1 click away */}
                {!hasActiveRunners && !subagentsExpanded && !tasksExpanded && (
                  <div className="flex items-center justify-between px-1 py-2 text-[11px] text-text-muted">
                    <span>运行历史</span>
                    <div className="flex items-center gap-2.5">
                      <button
                        type="button"
                        data-testid="right-drawer-subagents-see-all"
                        onClick={() => setSubagentsExpanded(true)}
                        className="cursor-pointer transition-colors hover:text-text-primary"
                      >
                        子代理 ›
                      </button>
                      <button
                        type="button"
                        data-testid="right-drawer-tasks-see-all"
                        onClick={() => setTasksExpanded(true)}
                        className="cursor-pointer transition-colors hover:text-text-primary"
                      >
                        后台命令 ›
                      </button>
                    </div>
                  </div>
                )}

                {/* 3. Minimalist Vertical Git-Graph Lineage */}
                {hasLineageNodes && (
                  <section data-testid="drawer-section-lineage" className="py-3">
                    <div className="mb-1.5 flex items-center justify-between px-1">
                      <div className="flex items-center gap-1.5">
                        <h3 className="text-[11.5px] font-semibold text-text-primary">
                          Lineage
                        </h3>
                        <span className="font-mono text-[11px] tabular-nums text-text-muted">
                          {lineage.nodes.length}
                        </span>
                      </div>
                    </div>
                    <div className="relative pl-3">
                      {/* 1px hairline vertical spine */}
                      <div className="pointer-events-none absolute top-2.5 bottom-2.5 left-[7px] w-px bg-border/80" />
                      <div className="space-y-0.5">
                        {lineage.nodes.map((node) => {
                          const isCurrent = node.chat_id === lineage.current?.chat_id
                          const isArch = node.visibility === 'rewind_archived'
                          const isZhLocale = (t('drawer.lineage') || '').includes('谱系')
                          const label = isArch ? branchDisplayTitle(node) : (node.label || branchDisplayTitle(node))
                          const rel = formatBranchRelativeTime(node.last_active_ns, isZhLocale)
                          return (
                            <div
                              key={`${node.tenant_id}:${node.chat_id}`}
                              className={cn(
                                'group relative flex items-center gap-1.5 rounded-lg px-2 py-1 text-[12px] transition-colors',
                                isCurrent
                                  ? 'bg-text-primary/[0.05] font-medium text-text-primary'
                                  : 'text-text-secondary hover:bg-text-primary/[0.045] hover:text-text-primary',
                              )}
                            >
                              {/* Spine node dot */}
                              <span
                                className={cn(
                                  'absolute -left-[8.5px] size-[7px] rounded-full border bg-bg-secondary',
                                  isCurrent
                                    ? 'border-app-accent bg-app-accent'
                                    : isArch
                                      ? 'border-amber-500/80'
                                      : 'border-text-muted/60',
                                )}
                              />
                              {isCurrent && (
                                <GitBranch className="size-3 shrink-0 text-text-muted" />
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
                                title={node.fork_turn_id ? `${label} (#${node.fork_turn_id})` : label}
                                className="min-w-0 flex-1 cursor-pointer truncate text-left"
                              >
                                {label}
                              </button>
                              {!isCurrent && (
                                <button
                                  type="button"
                                  title={isArch ? '右侧只读快照对照' : '右侧分屏对照'}
                                  onClick={() => {
                                    if (isArch) {
                                      if (!taskSession?.chatID) return
                                      tabManager.openTab({
                                        type: 'agent',
                                        title: `${label} (快照)`,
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
                                      autoTuckOnSplit()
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
                                    autoTuckOnSplit()
                                  }}
                                  className="inline-flex size-5 shrink-0 cursor-pointer items-center justify-center rounded text-text-muted opacity-0 transition-opacity group-hover:opacity-100 hover:bg-text-primary/[0.08] hover:text-text-primary"
                                >
                                  <Columns2 className="size-3" />
                                </button>
                              )}
                              {rel && (
                                <span className="shrink-0 font-mono text-[10px] tabular-nums text-text-muted/75">
                                  {rel}
                                </span>
                              )}
                            </div>
                          )
                        })}
                      </div>
                    </div>
                  </section>
                )}

                {/* 4. Scheduled (Cron) — Collapsed single-line accordion by default */}
                {hasCronTasks && (
                  <section data-testid="drawer-section-cron" className="py-2.5">
                    <button
                      type="button"
                      data-testid="drawer-cron-accordion-toggle"
                      onClick={() => setCronExpanded((v) => !v)}
                      className="flex w-full cursor-pointer items-center justify-between rounded-lg px-1 py-1 text-left transition-colors hover:bg-text-primary/[0.04]"
                    >
                      <span className="text-[12px] font-medium text-text-primary">
                        Scheduled{' '}
                        <span className="font-normal text-text-muted">
                          · {visibleCronTasks.length} active
                        </span>
                      </span>
                      <ChevronRight
                        className={cn(
                          'size-3.5 text-text-muted transition-transform duration-150',
                          effectiveCronOpen && 'rotate-90',
                        )}
                      />
                    </button>
                    {effectiveCronOpen && (
                      <div className="mt-1 space-y-0.5">
                        {visibleCronTasks.map((task) => {
                          const schedule = task.cronExpr
                            || (task.everySeconds ? `every ${task.everySeconds}s` : '')
                            || task.at
                            || (task.delaySeconds ? `delay ${task.delaySeconds}s` : '')
                          return (
                            <div
                              key={task.id}
                              className="group flex items-start gap-2 rounded-lg px-1.5 py-1.5 transition-colors hover:bg-text-primary/[0.045]"
                            >
                              <AlarmClock className="mt-0.5 size-3.5 shrink-0 text-text-muted" />
                              <div className="min-w-0 flex-1">
                                <p className="truncate text-[12px] text-text-primary">{task.message}</p>
                                {schedule && (
                                  <p className="mt-0.5 flex items-center gap-1 truncate font-mono text-[10px] text-text-muted">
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
                                    className="flex size-5 shrink-0 cursor-pointer items-center justify-center rounded text-text-muted opacity-0 transition-opacity group-hover:opacity-100 hover:bg-rose-500/10 hover:text-rose-500"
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
                    )}
                  </section>
                )}
              </div>

              {/* 5. Pinned Single-Line Footer Dock: Tools & Plugins (collapsed by default) */}
              {filteredSecondaryPanels.length > 0 && (
                <section
                  data-testid="drawer-section-plugins"
                  className="shrink-0 border-t border-border/70 bg-bg-secondary px-3 py-2"
                >
                  <button
                    type="button"
                    data-testid="drawer-plugins-accordion-toggle"
                    onClick={() => setPluginsExpanded((v) => !v)}
                    className="flex w-full cursor-pointer items-center justify-between rounded-lg px-1 py-1 text-left transition-colors hover:bg-text-primary/[0.05]"
                  >
                    <span className="text-[12px] font-medium text-text-primary">
                      Tools &amp; Plugins{' '}
                      <span className="font-mono text-[11px] font-normal text-text-muted">
                        · {filteredSecondaryPanels.length}
                      </span>
                    </span>
                    <ChevronRight
                      className={cn(
                        'size-3.5 text-text-muted transition-transform duration-150',
                        effectivePluginsOpen && 'rotate-90',
                      )}
                    />
                  </button>
                  {effectivePluginsOpen && (
                    <div className="mt-1.5 grid grid-cols-2 gap-1 pb-0.5">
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
                            className="flex cursor-pointer items-center gap-1.5 rounded-lg border border-border/60 bg-bg-primary/65 px-2 py-1.5 text-left text-[11.5px] text-text-secondary transition-colors hover:border-border-strong hover:bg-bg-primary hover:text-text-primary"
                          >
                            <Icon className="size-3.5 shrink-0 text-text-muted" />
                            <span className="min-w-0 flex-1 truncate">{label}</span>
                            {badge ? (
                              <span
                                className="shrink-0 rounded-full px-1 py-px font-mono text-[9px] font-semibold"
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
                  )}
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
      style={depth > 0 ? { paddingLeft: `calc(0.375rem + ${depth * 0.85}rem)` } : undefined}
      className="group relative flex w-full cursor-pointer items-start gap-2 rounded-lg px-1.5 py-1.5 text-left transition-colors hover:bg-text-primary/[0.05]"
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
        {agent.preview && (
          <p className="mt-0.5 truncate text-[10.5px] text-text-muted">
            {agent.preview}
          </p>
        )}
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
