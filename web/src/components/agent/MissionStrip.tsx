/**
 * MissionStrip — Concurrent Mission Strip + Live Peek Deck anchored directly
 * above the floating composer.
 *
 * Replaces the old top-center DynamicIsland with high-signal, zero-polling-lag
 * ambient telemetry right at the user's focal point:
 *  - Idle state: renders null (0px height, zero layout shift).
 *  - Collapsed 28px strip: live counts for running background tasks & active
 *    sub-agents + 1-line real-time output/action ticker + elapsed timer.
 *  - Expanded Live Peek Deck: viewport-clamped popover showing each active
 *    sub-agent (role, phase, preview, right-split open) and each background
 *    command (2-line real-time terminal tail, stop button, right-split open),
 *    plus recently completed commands within an 8s confirmation grace window.
 */
import { memo, useEffect, useMemo, useState } from 'react'
import { AlertTriangle, Bot, CheckCircle2, ChevronUp, Columns2, ListChecks, Square, TerminalSquare, Zap } from 'lucide-react'

import { flattenSubAgentTree } from '@/components/session/session-tree'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import type { TabManager } from '@/hooks/useTabManager'
import { useTasks, type BgTask } from '@/hooks/useTasks'
import { setActiveConcurrencyCount, useBgTaskLiveTails } from '@/lib/bgTaskLiveStore'
import { openMobileAgent } from '@/lib/mobileNav'
import { parseAgentChatID } from '@/lib/session-grouping'
import { cn } from '@/lib/utils'
import type { SessionInfo, SessionSelector } from '@/types/shared'
import type { WSConnection } from '@/types/ws'
import { useWorkspaceActions } from '@/workspace/workspaceActions'

const RECENT_FINISH_GRACE_MS = 10_000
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
  return `${String(m).padStart(2, '0')}:${String(rem).padStart(2, '0')}`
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
  const workspace = useWorkspaceActions()
  const liveTails = useBgTaskLiveTails()
  const [open, setOpen] = useState(false)
  const [nowMs, setNowMs] = useState(() => Date.now())

  const selector = useMemo<SessionSelector | null>(
    () => (chatID && ws ? { channel: channel || 'web', chatID } : null),
    [channel, chatID, ws],
  )
  const { bgTasks, allBgTasks, killBgTask } = useTasks((ws ?? ({} as WSConnection)), selector)

  const activeNode = useMemo(
    () => findSessionNode(sessions, selector),
    [sessions, selector],
  )

  const activeSubAgents = useMemo(() => {
    if (!activeNode?.children?.length) return []
    const all = flattenSubAgentTree([{ ...activeNode, children: activeNode.children }])
    return all.filter(isActiveSubAgent)
  }, [activeNode])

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

  // Keep sub-agent status fresh every 2s while active sub-agents are running.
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

  // Pick the highest-signal 1-line live ticker for the collapsed strip.
  const tickerText = useMemo(() => {
    if (waitingSubAgents.length > 0) {
      const w = waitingSubAgents[0]
      return `@${subAgentTitle(w)} · ${w.preview || '等待用户输入'}`
    }
    // Prefer the most recently updated background task live line.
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
      const shortCmd = (freshestTask.command || freshestTask.id).trim().replace(/\s+/g, ' ').slice(0, 28)
      return liveLine ? `${shortCmd} · ${liveLine}` : shortCmd
    }
    if (activeSubAgents.length > 0) {
      const a = activeSubAgents[0]
      return `@${subAgentTitle(a)} · ${a.preview || '执行中…'}`
    }
    if (recentlyFinishedBg.length > 0) {
      const done = recentlyFinishedBg[0]
      const code = done.exitCode === 0 ? '已完成 (exit 0)' : `退出 (${done.error || `exit ${done.exitCode}`})`
      return `${(done.command || done.id).trim().slice(0, 32)} · ${code}`
    }
    return ''
  }, [activeSubAgents, bgTasks, liveTails, recentlyFinishedBg, waitingSubAgents])

  if (!chatID || !shouldRender) return null

  const openBgInSplit = (task: BgTask, altKey = false) => {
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
    .slice(0, 3)

  return (
    <div
      data-testid="mission-strip-container"
      className={cn(
        'w-full',
        spotlight ? 'mx-auto max-w-2xl px-3 pt-1 sm:px-6' : 'mx-auto max-w-[828px] px-3 pt-1 sm:px-6',
      )}
    >
      <Popover open={open} onOpenChange={setOpen}>
        <PopoverTrigger asChild>
          <button
            type="button"
            data-testid="mission-strip"
            aria-expanded={open}
            className={cn(
              'group flex h-7 w-full cursor-pointer items-center gap-2 rounded-full border px-3 text-[11.5px] backdrop-blur-md transition-all duration-150',
              waitingSubAgents.length > 0
                ? 'border-amber-500/45 bg-amber-500/8 text-text-primary hover:border-amber-500/65'
                : hasRunning
                  ? 'border-border-strong/70 bg-bg-elevated/90 text-text-primary shadow-xs hover:border-accent/45 hover:bg-bg-elevated'
                  : 'border-emerald-500/35 bg-emerald-500/8 text-text-secondary hover:border-emerald-500/55',
            )}
          >
            {/* Left concurrency badges */}
            {bgTasks.length > 0 && (
              <span
                data-testid="mission-strip-bg-badge"
                className="inline-flex shrink-0 items-center gap-1 font-medium text-accent"
              >
                <span className="size-1.5 rounded-full bg-accent" style={{ animation: 'pulse-blue 1.2s infinite' }} />
                <Zap className="size-3" />
                <span>{bgTasks.length} 后台</span>
              </span>
            )}
            {bgTasks.length > 0 && activeSubAgents.length > 0 && (
              <span className="text-border-strong" aria-hidden>·</span>
            )}
            {activeSubAgents.length > 0 && (
              <span
                data-testid="mission-strip-subagent-badge"
                className={cn(
                  'inline-flex shrink-0 items-center gap-1 font-medium',
                  waitingSubAgents.length > 0 ? 'text-amber-600 dark:text-amber-400' : 'text-violet-600 dark:text-violet-400',
                )}
              >
                {waitingSubAgents.length > 0 ? (
                  <AlertTriangle className="size-3" />
                ) : (
                  <Bot className="size-3" />
                )}
                <span>
                  {waitingSubAgents.length > 0
                    ? `${waitingSubAgents.length} 待回复`
                    : `${activeSubAgents.length} 子代理`}
                </span>
              </span>
            )}
            {!hasRunning && recentlyFinishedBg.length > 0 && (
              <span className="inline-flex shrink-0 items-center gap-1 font-medium text-emerald-600 dark:text-emerald-400">
                <CheckCircle2 className="size-3" />
                <span>后台已完成</span>
              </span>
            )}

            {/* Center 1-line live telemetry ticker */}
            {tickerText && (
              <>
                <span className="h-3 w-px shrink-0 bg-border" aria-hidden />
                <span
                  data-testid="mission-strip-ticker"
                  className="min-w-0 flex-1 truncate text-left font-mono text-[11px] text-text-muted group-hover:text-text-secondary"
                >
                  {tickerText}
                </span>
              </>
            )}

            {/* Right elapsed timer & chevron */}
            <span className="ml-auto flex shrink-0 items-center gap-1.5">
              {elapsedSec !== null && hasRunning && (
                <span
                  data-testid="mission-strip-elapsed"
                  className="font-mono text-[10.5px] tabular-nums text-text-muted"
                >
                  {formatMissionElapsed(elapsedSec)}
                </span>
              )}
              <ChevronUp
                className={cn(
                  'size-3.5 text-text-muted transition-transform duration-150',
                  open && 'rotate-180 text-accent',
                )}
              />
            </span>
          </button>
        </PopoverTrigger>

        <PopoverContent
          side="top"
          align="start"
          sideOffset={8}
          data-testid="mission-peek-deck"
          className="w-[min(520px,calc(100vw-1.5rem))] max-h-[min(62vh,460px,calc(var(--radix-popover-content-available-height,75vh)-16px))] overflow-y-auto overscroll-contain rounded-2xl border border-border-strong/65 bg-bg-elevated/96 p-3 text-text-primary shadow-[var(--shadow-elevated)] backdrop-blur-xl"
        >
          <div className="mb-2.5 flex items-center justify-between border-b border-border-subtle pb-2">
            <span className="text-xs font-semibold tracking-tight text-text-primary">并发任务态势</span>
            {onOpenTasksPanel && (
              <button
                type="button"
                onClick={() => {
                  onOpenTasksPanel()
                  setOpen(false)
                }}
                className="inline-flex items-center gap-1 rounded-md px-2 py-0.5 text-[11px] text-text-muted transition-colors hover:bg-bg-tertiary hover:text-text-primary"
              >
                <ListChecks className="size-3" />
                <span>全部任务面板</span>
              </button>
            )}
          </div>

          <div className="flex flex-col gap-3">
            {/* Active Sub-Agents */}
            {activeSubAgents.length > 0 && (
              <div className="flex flex-col gap-1.5">
                <div className="text-[10px] font-semibold uppercase tracking-wider text-text-muted">
                  活跃子代理 ({activeSubAgents.length})
                </div>
                {activeSubAgents.map((agent) => {
                  const waiting = agent.status === 'waiting_input'
                  return (
                    <div
                      key={`${agent.channel}:${agent.chatID}`}
                      data-testid="mission-subagent-card"
                      onClick={(e) => openSubAgentInSplit(agent, e.altKey)}
                      role="button"
                      tabIndex={0}
                      onKeyDown={(e) => {
                        if (e.key === 'Enter' || e.key === ' ') {
                          e.preventDefault()
                          openSubAgentInSplit(agent, e.altKey)
                        }
                      }}
                      className={cn(
                        'group flex cursor-pointer items-start gap-2.5 rounded-xl border p-2.5 transition-colors',
                        waiting
                          ? 'border-amber-500/40 bg-amber-500/8 hover:bg-amber-500/14'
                          : 'border-border bg-bg-secondary/55 hover:border-accent/40 hover:bg-bg-tertiary/70',
                      )}
                    >
                      <span
                        className={cn(
                          'mt-1 size-2 shrink-0 rounded-full',
                          waiting ? 'animate-pulse bg-amber-500' : 'animate-pulse bg-violet-500',
                        )}
                      />
                      <div className="min-w-0 flex-1">
                        <div className="flex items-center gap-1.5">
                          <span className="truncate text-xs font-semibold text-text-primary">
                            @{subAgentTitle(agent)}
                          </span>
                          <span
                            className={cn(
                              'shrink-0 rounded px-1.5 py-px text-[9.5px] font-medium',
                              waiting
                                ? 'bg-amber-500/15 text-amber-600 dark:text-amber-400'
                                : 'bg-violet-500/14 text-violet-600 dark:text-violet-400',
                            )}
                          >
                            {waiting ? '等待回复' : '执行中'}
                          </span>
                        </div>
                        <p className="mt-0.5 truncate text-[11px] text-text-muted">
                          {agent.preview || (waiting ? '点击在右侧分屏回复该子代理' : '正在并行处理子任务…')}
                        </p>
                      </div>
                      <span className="inline-flex shrink-0 items-center gap-1 rounded-md border border-border-subtle bg-bg-primary px-1.5 py-0.5 text-[10px] font-medium text-text-secondary group-hover:border-accent/40 group-hover:text-accent">
                        <Columns2 className="size-2.5" />
                        <span>分屏</span>
                      </span>
                    </div>
                  )
                })}
              </div>
            )}

            {/* Running Background Commands */}
            {bgTasks.length > 0 && (
              <div className="flex flex-col gap-1.5">
                <div className="text-[10px] font-semibold uppercase tracking-wider text-text-muted">
                  后台命令 ({bgTasks.length})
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
                      className="group flex cursor-pointer flex-col gap-1.5 rounded-xl border border-border bg-bg-secondary/55 p-2.5 transition-colors hover:border-accent/45 hover:bg-bg-tertiary/65"
                    >
                      <div className="flex items-center gap-2">
                        <span className="size-2 shrink-0 rounded-full bg-accent" style={{ animation: 'pulse-blue 1.2s infinite' }} />
                        <TerminalSquare className="size-3.5 shrink-0 text-accent" />
                        <code className="min-w-0 flex-1 truncate font-mono text-[11.5px] font-medium text-text-primary">
                          {task.command || task.id}
                        </code>
                        {taskElapsed && (
                          <span className="shrink-0 font-mono text-[10.5px] tabular-nums text-text-muted">
                            {taskElapsed}
                          </span>
                        )}
                        <span className="inline-flex shrink-0 items-center gap-1 rounded-md border border-border-subtle bg-bg-primary px-1.5 py-0.5 text-[10px] font-medium text-text-secondary group-hover:border-accent/40 group-hover:text-accent">
                          <Columns2 className="size-2.5" />
                          <span>分屏</span>
                        </span>
                        <button
                          type="button"
                          aria-label="Stop background task"
                          title="停止后台命令"
                          onClick={(e) => {
                            e.stopPropagation()
                            void killBgTask(task.id)
                          }}
                          className="flex size-6 shrink-0 items-center justify-center rounded-md border border-rose-500/25 bg-rose-500/8 text-rose-500 transition-colors hover:bg-rose-500/20"
                        >
                          <Square className="size-2.5 fill-current" />
                        </button>
                      </div>

                      {tailLines.length > 0 && (
                        <div
                          data-testid="mission-bgtask-live-tail"
                          className="rounded-lg border border-border-subtle bg-bg-primary/85 px-2.5 py-1.5 font-mono text-[10.5px] leading-[1.4] text-text-secondary"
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

            {/* Recently completed commands for quick inspection */}
            {shownDoneTasks.length > 0 && (
              <div className="flex flex-col gap-1">
                <div className="text-[10px] font-semibold uppercase tracking-wider text-text-muted">
                  最近完成 ({shownDoneTasks.length})
                </div>
                {shownDoneTasks.map((task) => {
                  const ok = !task.error && task.exitCode === 0
                  return (
                    <button
                      key={task.id}
                      type="button"
                      onClick={(e) => openBgInSplit(task, e.altKey)}
                      className="flex w-full items-center gap-2 rounded-lg px-2 py-1.5 text-left text-xs transition-colors hover:bg-bg-tertiary"
                    >
                      <span className={cn('size-1.5 shrink-0 rounded-full', ok ? 'bg-emerald-500' : 'bg-rose-500')} />
                      <code className="min-w-0 flex-1 truncate font-mono text-[11px] text-text-secondary">
                        {task.command || task.id}
                      </code>
                      <span className={cn('shrink-0 font-mono text-[10px]', ok ? 'text-emerald-600 dark:text-emerald-400' : 'text-rose-600 dark:text-rose-400')}>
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
