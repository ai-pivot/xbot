/**
 * DynamicIsland — V4 Precision top-center floating status capsule.
 *
 * Appears only when background shell tasks, sub-agents, or the active agent
 * turn are running; hides completely when idle so the header stays serene.
 * Clicking opens the Tasks panel (expanding the sidebar if collapsed).
 */
import { useEffect, useMemo, useRef, useState } from 'react'
import { flattenSubAgentTree } from '@/components/session/session-tree'
import { useWSConnection } from '@/hooks/useWSConnection'
import { useSessionStore } from '@/hooks/useSessionStore'
import { useTasks } from '@/hooks/useTasks'
import { useI18n } from '@/providers/i18n'
import type { SessionInfo, SessionSelector } from '@/types/shared'

export interface DynamicIslandProps {
  onOpenTasks: () => void
}

function findSessionNode(
  sessions: SessionInfo[],
  target: SessionSelector | null,
): SessionInfo | null {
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

export function formatIslandElapsed(seconds: number): string {
  const s = Math.max(0, Math.floor(seconds))
  if (s < 60) return `${s}s`
  const m = Math.floor(s / 60)
  const rem = s % 60
  return rem > 0 ? `${m}m ${rem}s` : `${m}m`
}

export function DynamicIsland({ onOpenTasks }: DynamicIslandProps) {
  const { t } = useI18n()
  const ws = useWSConnection()
  const sessionStore = useSessionStore()
  const activeSession = sessionStore.activeSession
  const { bgTasks } = useTasks(ws, activeSession)

  const activeNode = useMemo(
    () => findSessionNode(sessionStore.sessions, activeSession),
    [sessionStore.sessions, activeSession],
  )

  const runningBgTasks = useMemo(
    () => bgTasks.filter((task) => task.status === 'running' || task.status === 'started'),
    [bgTasks],
  )

  const runningSubAgentsCount = useMemo(() => {
    if (!activeNode?.children?.length) return 0
    const all = flattenSubAgentTree([{ ...activeNode, children: activeNode.children }])
    return all.filter(
      (agent) =>
        agent.running === true ||
        agent.status === 'running' ||
        agent.status === 'waiting_input' ||
        agent.status === 'pending',
    ).length
  }, [activeNode])

  const bgCount = runningBgTasks.length + runningSubAgentsCount
  // Only show when real background shell tasks or sub-agents are running;
  // normal foreground replies already have inline streaming/timeline feedback.
  const isActive = bgCount > 0

  // Derive earliest known start timestamp from running background tasks; fall back
  // to the local wall-clock instant when the island became active.
  const earliestBgStartMs = useMemo(() => {
    let min = Number.POSITIVE_INFINITY
    for (const task of runningBgTasks) {
      if (!task.startedAt) continue
      const parsed = Date.parse(task.startedAt)
      if (!Number.isNaN(parsed) && parsed < min) min = parsed
    }
    return Number.isFinite(min) ? min : null
  }, [runningBgTasks])

  const activeSinceRef = useRef<number | null>(null)
  const [elapsedSec, setElapsedSec] = useState(0)

  useEffect(() => {
    if (!isActive) {
      activeSinceRef.current = null
      setElapsedSec(0)
      return
    }
    if (activeSinceRef.current === null) {
      activeSinceRef.current = Date.now()
    }
    const baseMs = earliestBgStartMs ?? activeSinceRef.current
    const update = () => {
      setElapsedSec(Math.max(0, Math.floor((Date.now() - baseMs) / 1000)))
    }
    update()
    const timer = setInterval(update, 1000)
    return () => clearInterval(timer)
  }, [isActive, earliestBgStartMs])

  if (!isActive) return null

  const singleBgCmd =
    bgCount === 1 && runningBgTasks.length === 1
      ? (runningBgTasks[0].command || '').trim().replace(/\s+/g, ' ')
      : ''
  const label =
    singleBgCmd.length > 0
      ? singleBgCmd.length > 26
        ? `${singleBgCmd.slice(0, 25)}…`
        : singleBgCmd
      : t('layout.dynamicIslandBgTasks', { count: bgCount })

  return (
    <button
      type="button"
      data-testid="dynamic-island"
      onClick={onOpenTasks}
      title={t('layout.dynamicIslandTitle')}
      aria-label={`${label} · ${formatIslandElapsed(elapsedSec)}`}
      className="v4-dynamic-island pointer-events-auto inline-flex h-7 max-w-[280px] shrink-0 cursor-pointer items-center gap-2 rounded-full px-3 text-[11.5px] font-medium tracking-tight transition-transform duration-150 hover:scale-[1.02] active:scale-[0.98] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60"
    >
      <span aria-hidden className="v4-island-dot size-1.5 shrink-0 rounded-full" />
      <span className="min-w-0 truncate">{label}</span>
      <span
        data-testid="dynamic-island-elapsed"
        className="shrink-0 font-mono text-[10.5px] tabular-nums text-text-muted"
      >
        {formatIslandElapsed(elapsedSec)}
      </span>
    </button>
  )
}
