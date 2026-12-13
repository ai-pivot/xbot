/**
 * useTasks — fetches Cron tasks and background Shell tasks via Web REST APIs.
 *
 * Refreshes every 30 seconds and on session switch.
 */
import { useCallback, useEffect, useRef, useState } from 'react'
import { fetchCronTasks, fetchTasksList, removeCronTask as removeCronTaskAPI } from '@/components/agent/api'
import { seedBgTaskSnapshot } from '@/lib/bgTaskLiveStore'
import type { WSConnection } from '@/types/ws'
import type { SessionSelector } from '@/types/shared'

/** Cron job (mirrors Go storage/sqlite/cron.go CronJob). */
export interface CronTask {
  id: string
  message: string
  channel: string
  chatID: string
  cronExpr?: string
  everySeconds?: number
  delaySeconds?: number
  at?: string
  createdAt?: string
  nextRun?: string
  oneShot?: boolean
}

/** Background shell task (mirrors Go serverapp/rpc_table.go bgTaskJSON). */
export interface BgTask {
  id: string
  kind?: string
  command: string
  status: string
  startedAt: string
  finishedAt?: string
  exitCode: number
  error?: string
  outputPreview?: string
  output?: string
  logBytes?: number
}

export interface TasksState {
  cronTasks: CronTask[]
  /** Currently running background tasks. */
  bgTasks: BgTask[]
  /** All background tasks in session (running + recently completed/failed) for MissionStrip & BackgroundPanel switcher. */
  allBgTasks: BgTask[]
  /** Paginated historical background tasks for RightContextDrawer "See all". */
  historyTasks: BgTask[]
  totalHistory: number
  hasMoreHistory: boolean
  loadingHistory: boolean
  loadMoreHistory: () => Promise<void>
  loading: boolean
  error: string | null
  refresh: () => void
  killBgTask: (taskID: string) => Promise<void>
  /** Delete a scheduled task owned by this session (Tasks panel ✕). */
  removeCronTask: (jobID: string) => Promise<void>
}

const REFRESH_INTERVAL_MS = 30_000
const DEFAULT_TASKS_LIMIT = 20

export function useTasks(ws: WSConnection, session: SessionSelector | null): TasksState {
  const [cronTasks, setCronTasks] = useState<CronTask[]>([])
  const [bgTasks, setBgTasks] = useState<BgTask[]>([])
  const [allBgTasks, setAllBgTasks] = useState<BgTask[]>([])
  const [historyTasks, setHistoryTasks] = useState<BgTask[]>([])
  const [totalHistory, setTotalHistory] = useState(0)
  const [hasMoreHistory, setHasMoreHistory] = useState(false)
  const [loadingHistory, setLoadingHistory] = useState(false)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)

  const sessionRef = useRef(session)
  sessionRef.current = session
  const sessionKeyForEffect = session ? `${session.channel}:${session.chatID}` : ''
  const lastSessionKeyRef = useRef<string | null>(null)
  const hasLoadedRef = useRef(false)
  const refreshSeqRef = useRef(0)
  const historyCursorRef = useRef<string | undefined>(undefined)
  const extraHistoryRef = useRef<BgTask[]>([])
  const bgTasksRef = useRef<BgTask[]>([])
  const historyTasksRef = useRef<BgTask[]>([])

  const refresh = useCallback(async () => {
    const current = sessionRef.current
    if (!current) return
    const seq = ++refreshSeqRef.current
    const sessionKey = `${current.channel}:${current.chatID}`
    const firstLoadForSession = lastSessionKeyRef.current !== sessionKey || !hasLoadedRef.current
    if (lastSessionKeyRef.current !== sessionKey) {
      setCronTasks([])
      setBgTasks([])
      setAllBgTasks([])
      setHistoryTasks([])
      setTotalHistory(0)
      setHasMoreHistory(false)
      historyCursorRef.current = undefined
      extraHistoryRef.current = []
      hasLoadedRef.current = false
    }
    lastSessionKeyRef.current = sessionKey
    setLoading(firstLoadForSession)
    setError(null)
    try {
      const [cron, tasksResp] = await Promise.all([
        fetchCronTasks<CronTask>(current),
        fetchTasksList<unknown>(current, { status: 'all', limit: DEFAULT_TASKS_LIMIT, include_output: false }),
      ])
      const latest = sessionRef.current
      if (seq !== refreshSeqRef.current || !latest || `${latest.channel}:${latest.chatID}` !== sessionKey) return
      setCronTasks(cron.map(normalizeCronTask))

      const combinedRaw = [
        ...(tasksResp.running_tasks ?? []),
        ...(tasksResp.history_tasks ?? []),
        ...(tasksResp.background_tasks ?? []),
      ]
      const normalizedAll = dedupeBgTasks(combinedRaw.map(normalizeBgTask))
      for (const item of normalizedAll) {
        if (item.output) seedBgTaskSnapshot(item.id, item.output)
      }
      const running = tasksResp.running_tasks
        ? dedupeBgTasks(tasksResp.running_tasks.map(normalizeBgTask))
        : normalizedAll.filter(isRunningBgTask)
      const firstPageHistory = tasksResp.history_tasks
        ? dedupeBgTasks(tasksResp.history_tasks.map(normalizeBgTask))
        : normalizedAll.filter((item) => !isRunningBgTask(item))

      const mergedHistory = dedupeBgTasks([...firstPageHistory, ...extraHistoryRef.current])
      bgTasksRef.current = running
      historyTasksRef.current = mergedHistory
      setBgTasks(running)
      setHistoryTasks(mergedHistory)
      setAllBgTasks(dedupeBgTasks([...running, ...mergedHistory]))
      setTotalHistory(tasksResp.total_history ?? mergedHistory.length)
      if (!extraHistoryRef.current.length) {
        historyCursorRef.current = tasksResp.next_cursor
        setHasMoreHistory(Boolean(tasksResp.has_more && tasksResp.next_cursor))
      }
      hasLoadedRef.current = true
    } catch (e) {
      if (seq !== refreshSeqRef.current) return
      setError(e instanceof Error ? e.message : 'fetch failed')
    } finally {
      if (seq === refreshSeqRef.current) setLoading(false)
    }
  }, [])

  const loadMoreHistory = useCallback(async () => {
    const current = sessionRef.current
    const cursor = historyCursorRef.current
    if (!current || !cursor || loadingHistory) return
    const sessionKey = `${current.channel}:${current.chatID}`
    setLoadingHistory(true)
    try {
      const resp = await fetchTasksList<unknown>(current, {
        status: 'history',
        limit: DEFAULT_TASKS_LIMIT,
        cursor,
        include_output: false,
      })
      const latest = sessionRef.current
      if (!latest || `${latest.channel}:${latest.chatID}` !== sessionKey) return
      const pageItems = (resp.history_tasks ?? resp.background_tasks ?? []).map(normalizeBgTask)
      const nextExtra = dedupeBgTasks([...extraHistoryRef.current, ...pageItems])
      extraHistoryRef.current = nextExtra
      historyCursorRef.current = resp.next_cursor
      setHasMoreHistory(Boolean(resp.has_more && resp.next_cursor))
      if (resp.total_history !== undefined) {
        setTotalHistory(resp.total_history)
      }
      const merged = dedupeBgTasks([...historyTasksRef.current, ...pageItems])
      historyTasksRef.current = merged
      setHistoryTasks(merged)
      setAllBgTasks(dedupeBgTasks([...bgTasksRef.current, ...merged]))
    } catch (e) {
      setError(e instanceof Error ? e.message : 'fetch failed')
    } finally {
      setLoadingHistory(false)
    }
  }, [loadingHistory])

  const killBgTask = useCallback(async (taskID: string) => {
    if (!taskID) return
    await ws.rpc('kill_bg_task', { task_id: taskID })
    await refresh()
  }, [refresh, ws])

  // Delete a scheduled task (Tasks panel ✕). Server is session-scoped: a job
  // owned by another session reports removed=false and stays put.
  const removeCronTask = useCallback(async (jobID: string) => {
    const current = sessionRef.current
    if (!jobID || !current) return
    await removeCronTaskAPI(current, jobID)
    await refresh()
  }, [refresh])

  // Refresh on mount + session switch.
  useEffect(() => {
    void refresh()
  }, [refresh, sessionKeyForEffect])

  // Auto-refresh every 30s.
  useEffect(() => {
    if (!sessionKeyForEffect) return
    const hasRunning = bgTasks.some((t) => t.status === 'running' || t.status === 'started')
    const timer = setInterval(() => void refresh(), hasRunning ? 2_000 : REFRESH_INTERVAL_MS)
    return () => clearInterval(timer)
  }, [bgTasks, refresh, sessionKeyForEffect])

  // Refresh immediately when a foreground shell is promoted to background
  // (dispatched by the Shell promote button) — without this, a freshly
  // promoted task only appears after the 30s poll tick. Same window-event
  // pattern as 'bg-task-output' (BackgroundPanel); the refresh carries its
  // own session/seq guards.
  useEffect(() => {
    const onRefresh = () => void refresh()
    window.addEventListener('bg-task-promoted', onRefresh)
    window.addEventListener('bg-task-lifecycle', onRefresh)
    return () => {
      window.removeEventListener('bg-task-promoted', onRefresh)
      window.removeEventListener('bg-task-lifecycle', onRefresh)
    }
  }, [refresh])

  return {
    cronTasks,
    bgTasks,
    allBgTasks,
    historyTasks,
    totalHistory,
    hasMoreHistory,
    loadingHistory,
    loadMoreHistory,
    loading,
    error,
    refresh,
    killBgTask,
    removeCronTask,
  }
}

export function isRunningBgTask(task: Pick<BgTask, 'status'>): boolean {
  return task.status === 'running' || task.status === 'started' || task.status === 'pending'
}

export function dedupeBgTasks(tasks: BgTask[]): BgTask[] {
  const map = new Map<string, BgTask>()
  for (const t of tasks) {
    if (!t.id) continue
    const prev = map.get(t.id)
    map.set(t.id, prev ? { ...prev, ...t, output: t.output ?? prev.output, outputPreview: t.outputPreview ?? prev.outputPreview } : t)
  }
  return Array.from(map.values())
}

export function normalizeBgTask(raw: unknown): BgTask {
  const r = (raw && typeof raw === 'object' ? raw : {}) as Record<string, unknown>
  return {
    id: stringField(r.id),
    kind: optionalString(r.kind),
    command: stringField(r.command),
    status: stringField(r.status),
    startedAt: stringField(r.startedAt ?? r.started_at),
    finishedAt: optionalString(r.finishedAt ?? r.finished_at),
    exitCode: numberField(r.exitCode ?? r.exit_code),
    error: optionalString(r.error),
    outputPreview: optionalString(r.outputPreview ?? r.output_preview),
    output: optionalString(r.output),
    logBytes: optionalNumber(r.logBytes ?? r.log_bytes),
  }
}

/**
 * Normalize a backend CronJob (Go storage/sqlite/cron.go, snake_case json
 * tags: cron_expr/every_seconds/delay_seconds/one_shot/...) into the
 * camelCase CronTask shape the UI consumes. Without this, task.cronExpr /
 * task.everySeconds / task.oneShot are all undefined — the bubble renders an
 * empty schedule line.
 */
function normalizeCronTask(raw: unknown): CronTask {
  const r = (raw && typeof raw === 'object' ? raw : {}) as Record<string, unknown>
  return {
    id: stringField(r.id),
    message: stringField(r.message),
    channel: stringField(r.channel),
    chatID: stringField(r.chatID ?? r.chat_id),
    cronExpr: optionalString(r.cronExpr ?? r.cron_expr),
    everySeconds: numberField(r.everySeconds ?? r.every_seconds),
    delaySeconds: numberField(r.delaySeconds ?? r.delay_seconds),
    at: optionalString(r.at),
    createdAt: optionalString(r.createdAt ?? r.created_at),
    nextRun: optionalString(r.nextRun ?? r.next_run),
    oneShot: Boolean(r.oneShot ?? r.one_shot),
  }
}

function stringField(v: unknown): string {
  return typeof v === 'string' ? v : ''
}

function optionalString(v: unknown): string | undefined {
  return typeof v === 'string' && v ? v : undefined
}

function numberField(v: unknown): number {
  return typeof v === 'number' && Number.isFinite(v) ? v : 0
}

function optionalNumber(v: unknown): number | undefined {
  return typeof v === 'number' && Number.isFinite(v) ? v : undefined
}
