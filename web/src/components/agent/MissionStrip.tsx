/**
 * MissionStrip — Quiet Architectural Concurrency Trigger + Floating Mission Deck
 * anchored directly above the composer.
 *
 * Visual & interaction craft:
 *  - Idle state: renders null (0px height, zero layout shift).
 *  - Collapsed trigger: hug-content, borderless typographic status line tucked
 *    at the left lip above the composer with directional specular shimmer
 *    ("1 task running" / "1 项后台运行中"), whisper-quiet 1-line live output
 *    stream preview, and tabular elapsed time.
 *  - Floating Mission Deck: compact obsidian/porcelain squircle card with 1px
 *    specular hairline rim, zero nested card borders, flat hoverable rows,
 *    inline live terminal tail, and progressive hover actions (Stop / Split).
 */
import { memo, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { ArrowUpRight, Check, Columns2, GitBranch, Square, Terminal, X } from 'lucide-react'

import { flattenSubAgentTreeWithDepth } from '@/components/session/session-tree'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import type { TabManager } from '@/hooks/useTabManager'
import { useTasks, type BgTask } from '@/hooks/useTasks'
import { setActiveConcurrencyCount, useBgTaskLiveTails } from '@/lib/bgTaskLiveStore'
import { openMobileAgent } from '@/lib/mobileNav'
import { parseAgentChatID } from '@/lib/session-grouping'
import { cn } from '@/lib/utils'
import { useI18n } from '@/providers/i18n'
import type { SessionInfo, SessionSelector } from '@/types/shared'
import type { WSConnection } from '@/types/ws'
import { useWorkspaceActions } from '@/workspace/workspaceActions'

const RECENT_FINISH_GRACE_MS = 8_000
const EMPTY_SESSIONS: SessionInfo[] = []

export interface MissionStripProps {
  channel: string
  chatID: string | null
  ws?: WSConnection
  sessions?: SessionInfo[]
  onRefreshSessions?: () => void
  tabManager?: TabManager
  onOpenTasksPanel?: () => void
  spotlight?: boolean
}

function findSessionNode(sessions: SessionInfo[], target: SessionSelector | null): SessionInfo | null {
  if (!target?.chatID) return null
  const channel = target.channel || 'web'
  const walk = (list: SessionInfo[]): SessionInfo | null => {
    for (const s of list) {
      if (s.chatID === target.chatID && (s.channel || 'web') === channel) return s
      if (s.children?.length) {
        const hit = walk(s.children)
        if (hit) return hit
      }
    }
    return null
  }
  return walk(sessions)
}

function isActiveSubAgent(agent: SessionInfo): boolean {
  return (
    agent.running === true ||
    agent.status === 'running' ||
    agent.status === 'waiting_input' ||
    agent.status === 'pending'
  )
}

function subAgentTitle(agent: SessionInfo): string {
  if (agent.role) return agent.instance ? `${agent.role}/${agent.instance}` : agent.role
  const raw = (agent.label || '').trim()
  if (raw && raw !== 'default' && raw !== '默认会话') return agent.label
  const parsed = parseAgentChatID(agent.fullKey || agent.agentChatID || agent.chatID)
  if (parsed?.role) return parsed.instance ? `${parsed.role}/${parsed.instance}` : parsed.role
  return agent.agentChatID || agent.fullKey || agent.chatID || 'SubAgent'
}

export function formatMissionElapsed(seconds: number): string {
  const s = Math.max(0, Math.floor(seconds))
  if (s < 60) return `${s}s`
  const m = Math.floor(s / 60)
  const rem = s % 60
  return `${m}:${String(rem).padStart(2, '0')}`
}

export const MissionStrip = memo(function MissionStrip({
  channel,
  chatID,
  ws,
  sessions = EMPTY_SESSIONS,
  onRefreshSessions,
  tabManager,
  onOpenTasksPanel,
  spotlight,
}: MissionStripProps) {
  const { locale } = useI18n()
  const isEn = (locale ?? 'zh-CN').startsWith('en')
  const workspace = useWorkspaceActions()
  const liveTails = useBgTaskLiveTails()
  const [open, setOpen] = useState(false)
  const [nowMs, setNowMs] = useState(() => Date.now())

  const hoverOpenTimerRef = useRef<number | null>(null)
  const hoverCloseTimerRef = useRef<number | null>(null)
  const hoverOpenedAtRef = useRef<number>(0)

  const clearHoverTimers = useCallback(() => {
    if (hoverOpenTimerRef.current !== null) {
      window.clearTimeout(hoverOpenTimerRef.current)
      hoverOpenTimerRef.current = null
    }
    if (hoverCloseTimerRef.current !== null) {
      window.clearTimeout(hoverCloseTimerRef.current)
      hoverCloseTimerRef.current = null
    }
  }, [])

  useEffect(() => clearHoverTimers, [clearHoverTimers])

  const handlePointerEnterZone = useCallback(() => {
    if (hoverCloseTimerRef.current !== null) {
      window.clearTimeout(hoverCloseTimerRef.current)
      hoverCloseTimerRef.current = null
    }
    if (!open && hoverOpenTimerRef.current === null) {
      hoverOpenTimerRef.current = window.setTimeout(() => {
        hoverOpenTimerRef.current = null
        hoverOpenedAtRef.current = Date.now()
        setOpen(true)
      }, 110)
    }
  }, [open])

  const handlePointerLeaveZone = useCallback(() => {
    if (hoverOpenTimerRef.current !== null) {
      window.clearTimeout(hoverOpenTimerRef.current)
      hoverOpenTimerRef.current = null
    }
    if (hoverCloseTimerRef.current === null) {
      hoverCloseTimerRef.current = window.setTimeout(() => {
        hoverCloseTimerRef.current = null
        setOpen(false)
      }, 180)
    }
  }, [])

  const selector = useMemo<SessionSelector | null>(
    () => (chatID && ws ? { channel: channel || 'web', chatID } : null),
    [channel, chatID, ws],
  )
  const { bgTasks, allBgTasks, killBgTask } = useTasks((ws ?? ({} as WSConnection)), selector)

  const activeNode = useMemo(
    () => findSessionNode(sessions, selector),
    [sessions, selector],
  )

  const activeSubAgentEntries = useMemo(() => {
    if (!activeNode?.children?.length) return []
    const all = flattenSubAgentTreeWithDepth([{ ...activeNode, children: activeNode.children }])
    return all.filter((entry) => isActiveSubAgent(entry.session))
  }, [activeNode])

  const activeSubAgents = useMemo(
    () => activeSubAgentEntries.map((entry) => entry.session),
    [activeSubAgentEntries],
  )

  const recentlyFinishedBg = useMemo(() => {
    return (allBgTasks ?? []).filter((task) => {
      if (task.status === 'running' || task.status === 'started' || task.status === 'pending') return false
      if (!task.finishedAt) return false
      const fin = Date.parse(task.finishedAt)
      return !Number.isNaN(fin) && nowMs - fin >= 0 && nowMs - fin <= RECENT_FINISH_GRACE_MS
    })
  }, [allBgTasks, nowMs])

  const hasRunning = bgTasks.length > 0 || activeSubAgents.length > 0
  const shouldRender = hasRunning || open || recentlyFinishedBg.length > 0

  useEffect(() => {
    setActiveConcurrencyCount(bgTasks.length + activeSubAgents.length)
  }, [activeSubAgents.length, bgTasks.length])

  useEffect(() => {
    if (!shouldRender) return
    setNowMs(Date.now())
    const timer = window.setInterval(() => setNowMs(Date.now()), 1000)
    return () => window.clearInterval(timer)
  }, [shouldRender])

  useEffect(() => {
    if (activeSubAgents.length === 0 || !onRefreshSessions) return
    const timer = window.setInterval(() => {
      void onRefreshSessions()
    }, 2_000)
    return () => window.clearInterval(timer)
  }, [activeSubAgents.length, onRefreshSessions])

  const earliestStartMs = useMemo(() => {
    let min = Number.POSITIVE_INFINITY
    for (const tItem of bgTasks) {
      if (!tItem.startedAt) continue
      const ms = Date.parse(tItem.startedAt)
      if (!Number.isNaN(ms) && ms < min) min = ms
    }
    return Number.isFinite(min) ? min : null
  }, [bgTasks])

  const waitingSubAgents = useMemo(
    () => activeSubAgents.filter((a) => a.status === 'waiting_input'),
    [activeSubAgents],
  )

  // Quiet flagship status phrase (e.g. "1 task running" / "1 项后台运行中")
  const statusSummary = useMemo(() => {
    const nBg = bgTasks.length
    const nSub = activeSubAgents.length
    const nWait = waitingSubAgents.length

    if (nWait > 0) {
      if (isEn) {
        const waitPart = `${nWait} ${nWait === 1 ? 'agent' : 'agents'} awaiting input`
        return nBg > 0 ? `${waitPart} · ${nBg} ${nBg === 1 ? 'task' : 'tasks'}` : waitPart
      }
      return nBg > 0 ? `${nWait} 个子代理待回复 · ${nBg} 项后台` : `${nWait} 个子代理待回复`
    }
    if (nBg > 0 && nSub > 0) {
      return isEn
        ? `${nBg} ${nBg === 1 ? 'task' : 'tasks'} · ${nSub} ${nSub === 1 ? 'agent' : 'agents'} running`
        : `${nBg} 项后台 · ${nSub} 个子代理运行中`
    }
    if (nBg > 0) {
      return isEn
        ? `${nBg} ${nBg === 1 ? 'task' : 'tasks'} running`
        : `${nBg} 项后台运行中`
    }
    if (nSub > 0) {
      return isEn
        ? `${nSub} ${nSub === 1 ? 'agent' : 'agents'} running`
        : `${nSub} 个子代理运行中`
    }
    if (recentlyFinishedBg.length > 0) {
      const done = recentlyFinishedBg[0]
      const ok = !done.error && done.exitCode === 0
      if (isEn) return ok ? 'Task completed' : `Task exited (${done.exitCode})`
      return ok ? '后台任务已完成' : `后台任务已退出 (${done.exitCode})`
    }
    return ''
  }, [activeSubAgents.length, bgTasks.length, isEn, recentlyFinishedBg, waitingSubAgents.length])

  // Single-line whisper-subtle live telemetry preview next to the status phrase.
  const tickerText = useMemo(() => {
    if (waitingSubAgents.length > 0) {
      const w = waitingSubAgents[0]
      return w.preview ? `${subAgentTitle(w)}: ${w.preview}` : subAgentTitle(w)
    }
    let freshestTask: BgTask | null = null
    let freshestTs = -1
    for (const task of bgTasks) {
      const entry = liveTails.get(task.id)
      const ts = entry?.updatedAt ?? 0
      if (ts > freshestTs) {
        freshestTs = ts
        freshestTask = task
      }
    }
    if (freshestTask) {
      const liveLine = liveTails.get(freshestTask.id)?.lastLine
      if (liveLine) return liveLine
      return (freshestTask.command || freshestTask.id).trim().replace(/\s+/g, ' ')
    }
    if (activeSubAgents.length > 0) {
      const a = activeSubAgents[0]
      return a.preview ? `${subAgentTitle(a)}: ${a.preview}` : subAgentTitle(a)
    }
    if (recentlyFinishedBg.length > 0) {
      const done = recentlyFinishedBg[0]
      return (done.command || done.id).trim().replace(/\s+/g, ' ')
    }
    return ''
  }, [activeSubAgents, bgTasks, liveTails, recentlyFinishedBg, waitingSubAgents])

  if (!chatID || !shouldRender) return null

  const openBgInSplit = (task: BgTask, altKey = false) => {
    clearHoverTimers()
    workspace.openBackgroundTask({
      taskID: task.id,
      command: task.command,
      channel: channel || 'web',
      chatID,
      split: !altKey,
    })
    setOpen(false)
  }

  const openSubAgentInSplit = (agent: SessionInfo, altKey = false) => {
    clearHoverTimers()
    const target = {
      subAgentRole: agent.role,
      subAgentInstance: agent.instance,
      parentChatID: agent.parentChatID,
      parentChannel: agent.parentChannel,
      agentChatID: agent.fullKey || agent.agentChatID,
    }
    if (openMobileAgent(target)) {
      setOpen(false)
      return
    }
    const tabId = tabManager?.openTab({
      type: 'agent',
      title: subAgentTitle(agent),
      icon: 'bot',
      closable: true,
      data: target,
    })
    if (!altKey && tabId) {
      tabManager?.splitRight?.(tabId)
    }
    setOpen(false)
  }

  const elapsedSec = earliestStartMs !== null ? Math.max(0, Math.floor((nowMs - earliestStartMs) / 1000)) : null
  const shownDoneTasks = (allBgTasks ?? [])
    .filter((x) => x.status !== 'running' && x.status !== 'started' && x.status !== 'pending')
    .slice(0, 2)
  const latestDoneOk = recentlyFinishedBg.length > 0 && !recentlyFinishedBg[0].error && recentlyFinishedBg[0].exitCode === 0

  return (
    <div
      data-testid="mission-strip-container"
      className={cn(
        'w-full',
        spotlight ? 'mx-auto max-w-2xl px-3 pt-1 sm:px-6' : 'mx-auto max-w-[828px] px-3 pt-1 sm:px-6',
      )}
    >
      <Popover
        open={open}
        onOpenChange={(next) => {
          // Guard against accidental immediate close when user hovers (which opens
          // after 110ms) and clicks within 320ms intending to open.
          if (!next && Date.now() - hoverOpenedAtRef.current < 320) {
            return
          }
          setOpen(next)
        }}
      >
        <PopoverTrigger asChild>
          <button
            type="button"
            data-testid="mission-strip"
            aria-expanded={open}
            onMouseEnter={handlePointerEnterZone}
            onMouseLeave={handlePointerLeaveZone}
            className={cn(
              'group ml-1.5 inline-flex h-7 max-w-full cursor-pointer items-center gap-2 rounded-lg px-2 text-left transition-opacity duration-150 select-none',
              'hover:opacity-95',
            )}
          >
            {waitingSubAgents.length > 0 && (
              <span className="size-1.5 shrink-0 rounded-full bg-amber-500 animate-pulse" aria-hidden />
            )}
            {!hasRunning && recentlyFinishedBg.length > 0 && (
              latestDoneOk
                ? <Check className="size-3.5 shrink-0 text-emerald-500" aria-hidden />
                : <X className="size-3.5 shrink-0 text-rose-500" aria-hidden />
            )}

            <span
              data-testid="mission-strip-status"
              className={cn(
                'shrink-0 text-[12.5px] font-medium tracking-[-0.01em]',
                waitingSubAgents.length > 0
                  ? 'text-amber-600 dark:text-amber-400'
                  : hasRunning
                    ? 'mission-shimmer'
                    : 'text-text-secondary',
              )}
            >
              {statusSummary}
            </span>

            {tickerText && (
              <>
                <span className="shrink-0 text-[11px] text-text-muted/45" aria-hidden>·</span>
                <span
                  data-testid="mission-strip-ticker"
                  className="min-w-0 max-w-[260px] truncate font-mono text-[11px] text-text-muted/80 transition-colors group-hover:text-text-secondary sm:max-w-[400px]"
                >
                  {tickerText}
                </span>
              </>
            )}

            {elapsedSec !== null && hasRunning && (
              <span
                data-testid="mission-strip-elapsed"
                className="shrink-0 font-mono text-[11px] tabular-nums text-text-muted/60"
              >
                {formatMissionElapsed(elapsedSec)}
              </span>
            )}
          </button>
        </PopoverTrigger>

        <PopoverContent
          side="top"
          align="start"
          sideOffset={6}
          data-testid="mission-peek-deck"
          onMouseEnter={handlePointerEnterZone}
          onMouseLeave={handlePointerLeaveZone}
          className={cn(
            'w-[min(410px,calc(100vw-1.5rem))] max-h-[min(58vh,420px,calc(var(--radix-popover-content-available-height,75vh)-16px))] overflow-y-auto overscroll-contain',
            'rounded-[16px] border border-border-strong/85 bg-bg-elevated/96 p-2 text-text-primary shadow-[var(--shadow-elevated)] backdrop-blur-2xl',
          )}
        >
          <div className="flex flex-col gap-2">
            {/* Running Background Tasks */}
            {bgTasks.length > 0 && (
              <div className="flex flex-col gap-0.5">
                <div className="flex items-center justify-between px-2.5 pt-1.5 pb-1">
                  <span className="text-[11.5px] font-medium tracking-[-0.01em] text-text-muted">
                    {isEn ? 'Background Tasks' : '后台任务'}
                  </span>
                  {onOpenTasksPanel && (
                    <button
                      type="button"
                      onClick={() => {
                        clearHoverTimers()
                        onOpenTasksPanel()
                        setOpen(false)
                      }}
                      className="inline-flex items-center gap-0.5 rounded-md px-1.5 py-0.5 text-[11px] text-text-muted/80 transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
                    >
                      <span>{isEn ? 'All' : '全部'}</span>
                      <ArrowUpRight className="size-3" />
                    </button>
                  )}
                </div>

                {bgTasks.map((task) => {
                  const tailLines = liveTails.get(task.id)?.lastTwoLines ?? []
                  const startMs = task.startedAt ? Date.parse(task.startedAt) : NaN
                  const taskElapsed = !Number.isNaN(startMs)
                    ? formatMissionElapsed((nowMs - startMs) / 1000)
                    : ''
                  return (
                    <div
                      key={task.id}
                      data-testid="mission-bgtask-card"
                      onClick={(e) => openBgInSplit(task, e.altKey)}
                      role="button"
                      tabIndex={0}
                      onKeyDown={(e) => {
                        if (e.key === 'Enter' || e.key === ' ') {
                          e.preventDefault()
                          openBgInSplit(task, e.altKey)
                        }
                      }}
                      className="group/row flex cursor-pointer flex-col gap-1 rounded-[10px] px-2.5 py-2 transition-colors duration-120 hover:bg-text-primary/[0.055]"
                    >
                      <div className="flex items-center gap-2.5">
                        <Terminal className="size-3.5 shrink-0 stroke-[2] text-text-muted transition-colors group-hover/row:text-text-secondary" />
                        <span className="min-w-0 flex-1 truncate font-mono text-[12.5px] text-text-primary">
                          {task.command || task.id}
                        </span>

                        {taskElapsed && (
                          <span className="shrink-0 font-mono text-[11px] tabular-nums text-text-muted/70 group-hover/row:hidden">
                            {taskElapsed}
                          </span>
                        )}

                        <span className="hidden shrink-0 items-center gap-0.5 group-hover/row:inline-flex">
                          <button
                            type="button"
                            aria-label="Stop background task"
                            title={isEn ? 'Stop task' : '停止命令'}
                            onClick={(e) => {
                              e.stopPropagation()
                              void killBgTask(task.id)
                            }}
                            className="flex size-5 items-center justify-center rounded-md text-text-muted transition-colors hover:bg-rose-500/15 hover:text-rose-500"
                          >
                            <Square className="size-2.5 fill-current" />
                          </button>
                          <span
                            aria-hidden
                            title={isEn ? 'Open in right split' : '右侧分屏查看'}
                            className="flex size-5 items-center justify-center rounded-md text-text-muted"
                          >
                            <Columns2 className="size-3" />
                          </span>
                        </span>
                      </div>

                      {tailLines.length > 0 && (
                        <div
                          data-testid="mission-bgtask-live-tail"
                          className="pl-6 font-mono text-[11px] leading-[1.45] text-text-muted/80"
                        >
                          {tailLines.map((ln, idx) => (
                            <div key={idx} className="truncate">
                              {ln}
                            </div>
                          ))}
                        </div>
                      )}
                    </div>
                  )
                })}
              </div>
            )}

            {/* Active Sub-Agents */}
            {activeSubAgents.length > 0 && (
              <div className="flex flex-col gap-0.5">
                <div className="flex items-center justify-between px-2.5 pt-1.5 pb-1">
                  <span className="text-[11.5px] font-medium tracking-[-0.01em] text-text-muted">
                    {isEn ? 'Active Agents' : '活跃子代理'}
                  </span>
                  {bgTasks.length === 0 && onOpenTasksPanel && (
                    <button
                      type="button"
                      onClick={() => {
                        clearHoverTimers()
                        onOpenTasksPanel()
                        setOpen(false)
                      }}
                      className="inline-flex items-center gap-0.5 rounded-md px-1.5 py-0.5 text-[11px] text-text-muted/80 transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
                    >
                      <span>{isEn ? 'All' : '全部'}</span>
                      <ArrowUpRight className="size-3" />
                    </button>
                  )}
                </div>

                {activeSubAgentEntries.map(({ session: agent, depth }) => {
                  const waiting = agent.status === 'waiting_input'
                  const indentDepth = Math.min(depth, 4)
                  return (
                    <div
                      key={`${agent.channel}:${agent.chatID}`}
                      data-testid="mission-subagent-card"
                      data-depth={indentDepth}
                      onClick={(e) => openSubAgentInSplit(agent, e.altKey)}
                      role="button"
                      tabIndex={0}
                      onKeyDown={(e) => {
                        if (e.key === 'Enter' || e.key === ' ') {
                          e.preventDefault()
                          openSubAgentInSplit(agent, e.altKey)
                        }
                      }}
                      style={indentDepth > 0 ? { paddingLeft: `calc(0.625rem + ${indentDepth * 0.85}rem)` } : undefined}
                      className="group/row flex cursor-pointer flex-col gap-0.5 rounded-[10px] px-2.5 py-2 transition-colors duration-120 hover:bg-text-primary/[0.055]"
                    >
                      <div className="flex items-center gap-2.5">
                        {indentDepth > 0 && (
                          <svg
                            aria-hidden
                            viewBox="0 0 16 16"
                            fill="none"
                            className="-ml-1 size-3 shrink-0 text-text-muted/65"
                          >
                            <path
                              d="M4 1.5v7.5a4 4 0 0 0 4 4h6"
                              stroke="currentColor"
                              strokeWidth="1.4"
                              strokeLinecap="round"
                            />
                          </svg>
                        )}
                        {waiting ? (
                          <span className="mx-1 size-1.5 shrink-0 rounded-full bg-amber-500 animate-pulse" />
                        ) : (
                          <GitBranch className="size-3.5 shrink-0 stroke-[1.9] text-text-muted transition-colors group-hover/row:text-text-secondary" />
                        )}
                        <span className="min-w-0 flex-1 truncate text-[12.5px] font-medium text-text-primary">
                          {subAgentTitle(agent)}
                        </span>
                        {waiting && (
                          <span className="shrink-0 text-[11px] font-medium text-amber-600 dark:text-amber-400">
                            {isEn ? 'Awaiting reply' : '待回复'}
                          </span>
                        )}
                        <Columns2 className="size-3 shrink-0 text-text-muted opacity-0 transition-opacity group-hover/row:opacity-100" />
                      </div>
                      <p className="truncate pl-6 text-[11.5px] text-text-muted/80">
                        {agent.preview || (waiting ? (isEn ? 'Click to reply in split view' : '点击在右侧分屏回复') : (isEn ? 'Working in background…' : '正在并行执行…'))}
                      </p>
                    </div>
                  )
                })}
              </div>
            )}

            {/* Recently Finished Background Tasks (shown discreetly) */}
            {shownDoneTasks.length > 0 && (
              <div className="flex flex-col gap-0.5">
                {bgTasks.length === 0 && activeSubAgents.length === 0 && (
                  <div className="px-2.5 pt-1.5 pb-1 text-[11.5px] font-medium tracking-[-0.01em] text-text-muted">
                    {isEn ? 'Recent Tasks' : '最近完成'}
                  </div>
                )}
                {shownDoneTasks.map((task) => {
                  const ok = !task.error && task.exitCode === 0
                  return (
                    <button
                      key={task.id}
                      type="button"
                      onClick={(e) => openBgInSplit(task, e.altKey)}
                      className="group/row flex w-full cursor-pointer items-center gap-2.5 rounded-[10px] px-2.5 py-1.5 text-left transition-colors hover:bg-text-primary/[0.055]"
                    >
                      {ok ? (
                        <Check className="size-3.5 shrink-0 text-emerald-500/85" />
                      ) : (
                        <X className="size-3.5 shrink-0 text-rose-500/85" />
                      )}
                      <span className="min-w-0 flex-1 truncate font-mono text-[12px] text-text-secondary">
                        {task.command || task.id}
                      </span>
                      <span className={cn('shrink-0 font-mono text-[10.5px] tabular-nums', ok ? 'text-text-muted/70' : 'text-rose-500/85')}>
                        {task.status === 'killed' ? 'killed' : `exit ${task.exitCode}`}
                      </span>
                    </button>
                  )
                })}
              </div>
            )}
          </div>
        </PopoverContent>
      </Popover>
    </div>
  )
})
