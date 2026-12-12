import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { ArrowDownToLine, Check, Copy, Loader2, Square, TerminalSquare } from 'lucide-react'
import { Terminal } from '@xterm/xterm'
import { FitAddon } from '@xterm/addon-fit'
import '@xterm/xterm/css/xterm.css'
import { toast } from 'sonner'

import { fetchBackgroundTasks } from '@/components/agent/api'
import { useActiveSSESubscription } from '@/hooks/useActiveSSESubscription'
import { seedBgTaskSnapshot } from '@/lib/bgTaskLiveStore'
import { cn } from '@/lib/utils'
import { useDockviewContext } from '@/workspace/types'
import type { PanelProps } from '@/workspace/panels/types'
import type { BgTask } from '@/hooks/useTasks'

const RUNNING_POLL_MS = 2_000
const IDLE_POLL_MS = 15_000

const DARK_XTERM_THEME = {
  background: '#0d1117',
  foreground: '#e6edf3',
  cursor: '#58a6ff',
  selectionBackground: 'rgba(56, 139, 253, 0.28)',
  black: '#484f58',
  red: '#ff7b72',
  green: '#3fb950',
  yellow: '#d29922',
  blue: '#58a6ff',
  magenta: '#bc8cff',
  cyan: '#39c5cf',
  white: '#b1bac4',
  brightBlack: '#6e7681',
  brightRed: '#ffa198',
  brightGreen: '#56d364',
  brightYellow: '#e3b341',
  brightBlue: '#79c0ff',
  brightMagenta: '#d2a8ff',
  brightCyan: '#56d4dd',
  brightWhite: '#ffffff',
}

const LIGHT_XTERM_THEME = {
  background: '#f8fafc',
  foreground: '#0f172a',
  cursor: '#2563eb',
  selectionBackground: 'rgba(37, 99, 235, 0.18)',
  black: '#1e293b',
  red: '#dc2626',
  green: '#16a34a',
  yellow: '#ca8a04',
  blue: '#2563eb',
  magenta: '#9333ea',
  cyan: '#0891b2',
  white: '#64748b',
  brightBlack: '#475569',
  brightRed: '#ef4444',
  brightGreen: '#22c55e',
  brightYellow: '#eab308',
  brightBlue: '#3b82f6',
  brightMagenta: '#a855f7',
  brightCyan: '#06b6d4',
  brightWhite: '#0f172a',
}

function formatDurationSec(sec: number): string {
  const s = Math.max(0, Math.floor(sec))
  if (s < 60) return `${s}s`
  const m = Math.floor(s / 60)
  const r = s % 60
  return `${String(m).padStart(2, '0')}:${String(r).padStart(2, '0')}`
}

export function BackgroundPanel({ params }: PanelProps) {
  const { ws, theme: themeCtx } = useDockviewContext()
  const { theme } = themeCtx
  const [selectedTaskID, setSelectedTaskID] = useState<string>(params.taskID ?? '')
  const [allTasks, setAllTasks] = useState<BgTask[]>([])
  const [task, setTask] = useState<BgTask | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [container, setContainer] = useState<HTMLDivElement | null>(null)
  const [following, setFollowing] = useState(true)
  const [copiedCmd, setCopiedCmd] = useState(false)
  const [nowMs, setNowMs] = useState(() => Date.now())

  const termRef = useRef<Terminal | null>(null)
  const lastLenRef = useRef(0)
  const lastTaskIdRef = useRef('')
  const followRef = useRef(true)
  const copyTimerRef = useRef<number | null>(null)

  useEffect(() => {
    if (params.taskID) setSelectedTaskID(params.taskID)
  }, [params.taskID])

  const taskID = selectedTaskID || params.taskID || ''
  const channel = params.taskChannel || 'web'
  const chatID = params.taskChatID || ''

  // CRITICAL FIX: Keep the session's SSE stream subscribed as long as this
  // BackgroundPanel is mounted! Previously, if AgentPanel was hidden/switched,
  // useActiveSSESubscription unsubscribed the session and bg_task_output died.
  useActiveSSESubscription({
    ws,
    chatID: chatID || null,
    channel,
    active: Boolean(chatID && typeof ws?.addSubscription === 'function'),
  })

  const output = task?.output || ''
  const running = task?.status === 'running' || task?.status === 'started'
  const isDark = theme === 'dark'
  const title = useMemo(
    () => task?.command || params.command || taskID || 'Background task',
    [params.command, task?.command, taskID],
  )

  useEffect(() => {
    return () => {
      if (copyTimerRef.current !== null) window.clearTimeout(copyTimerRef.current)
    }
  }, [])

  // Live 1s elapsed ticker while running.
  useEffect(() => {
    if (!running) return
    setNowMs(Date.now())
    const timer = window.setInterval(() => setNowMs(Date.now()), 1000)
    return () => window.clearInterval(timer)
  }, [running])

  const elapsedLabel = useMemo(() => {
    if (!task?.startedAt) return ''
    const start = Date.parse(task.startedAt)
    if (Number.isNaN(start)) return ''
    const end = !running && task.finishedAt ? Date.parse(task.finishedAt) : nowMs
    const endValid = Number.isNaN(end) ? nowMs : end
    return formatDurationSec((endValid - start) / 1000)
  }, [nowMs, running, task?.finishedAt, task?.startedAt])

  // Mount xterm instance once container exists.
  useEffect(() => {
    if (!container) return
    const term = new Terminal({
      fontSize: 12.5,
      lineHeight: 1.35,
      fontFamily: '"JetBrains Mono", Menlo, Monaco, "Courier New", monospace',
      cursorBlink: false,
      disableStdin: true,
      scrollback: 15000,
      convertEol: true,
      theme: isDark ? DARK_XTERM_THEME : LIGHT_XTERM_THEME,
    })
    const fitAddon = new FitAddon()
    term.loadAddon(fitAddon)
    term.open(container)
    try { fitAddon.fit() } catch { /* ignore */ }
    termRef.current = term
    lastLenRef.current = 0

    const disp = term.onScroll(() => {
      const atBottom = term.buffer.active.baseY + term.buffer.active.cursorY >= term.buffer.active.length - 2
      followRef.current = atBottom
      setFollowing(atBottom)
    })

    const resizeObserver = new ResizeObserver(() => {
      try { fitAddon.fit() } catch { /* ignore */ }
    })
    resizeObserver.observe(container)

    return () => {
      disp.dispose()
      resizeObserver.disconnect()
      term.dispose()
      termRef.current = null
      lastLenRef.current = 0
    }
  }, [container, isDark])

  // Reset terminal buffer when switching between sibling tasks in the switcher.
  useEffect(() => {
    if (lastTaskIdRef.current !== taskID) {
      lastTaskIdRef.current = taskID
      lastLenRef.current = 0
      followRef.current = true
      setFollowing(true)
      termRef.current?.reset()
    }
  }, [taskID])

  // Reconcile polled snapshot output with xterm buffer.
  useEffect(() => {
    const term = termRef.current
    if (!term || !output) return
    if (output.length < lastLenRef.current) {
      term.reset()
      term.write(output)
      lastLenRef.current = output.length
    } else if (output.length > lastLenRef.current) {
      term.write(output.slice(lastLenRef.current))
      lastLenRef.current = output.length
    } else {
      return
    }
    if (followRef.current) {
      term.scrollToBottom()
    }
  }, [output, container, isDark, taskID])

  const loadTasks = useCallback(async () => {
    if (!taskID || !chatID) {
      setLoading(false)
      return
    }
    try {
      const raw = await fetchBackgroundTasks<unknown>({ channel, chatID })
      const list = (raw ?? []).map(normalizeBgTask)
      for (const item of list) {
        if (item.output) seedBgTaskSnapshot(item.id, item.output)
      }
      setAllTasks(list)
      const found = list.find((item) => item.id === taskID) ?? null
      setTask(found)
      setError(null)
    } catch (e) {
      setError(e instanceof Error ? e.message : 'fetch failed')
    } finally {
      setLoading(false)
    }
  }, [channel, chatID, taskID])

  // Initial load + adaptive poll + zero-latency lifecycle refresh.
  useEffect(() => {
    void loadTasks()
    const intervalMs = running ? RUNNING_POLL_MS : IDLE_POLL_MS
    const timer = window.setInterval(() => void loadTasks(), intervalMs)
    const onLifecycle = () => void loadTasks()
    window.addEventListener('bg-task-lifecycle', onLifecycle)
    window.addEventListener('bg-task-promoted', onLifecycle)
    return () => {
      window.clearInterval(timer)
      window.removeEventListener('bg-task-lifecycle', onLifecycle)
      window.removeEventListener('bg-task-promoted', onLifecycle)
    }
  }, [loadTasks, running])

  // Real-time SSE bg_task_output delta push -> xterm.
  useEffect(() => {
    if (!taskID) return
    const onPush = (e: Event) => {
      const { taskID: pushTaskID, delta } = (e as CustomEvent<{ taskID: string; delta: string }>).detail
      if (pushTaskID !== taskID) return
      const term = termRef.current
      if (!term || !delta) return
      term.write(delta)
      lastLenRef.current += delta.length
      if (followRef.current) term.scrollToBottom()
    }
    window.addEventListener('bg-task-output', onPush)
    return () => window.removeEventListener('bg-task-output', onPush)
  }, [taskID])

  const kill = async () => {
    if (!taskID) return
    try {
      await ws.rpc('kill_bg_task', { task_id: taskID })
      void loadTasks()
    } catch (e) {
      toast.error(e instanceof Error ? e.message : 'failed to kill task')
    }
  }

  const copyCommand = () => {
    if (!title || typeof navigator === 'undefined' || !navigator.clipboard) return
    void navigator.clipboard.writeText(title)
    setCopiedCmd(true)
    if (copyTimerRef.current !== null) window.clearTimeout(copyTimerRef.current)
    copyTimerRef.current = window.setTimeout(() => {
      copyTimerRef.current = null
      setCopiedCmd(false)
    }, 1500)
  }

  const toggleFollow = () => {
    const next = !following
    followRef.current = next
    setFollowing(next)
    if (next) termRef.current?.scrollToBottom()
  }

  const statusTone = useMemo(() => {
    if (running) return 'running'
    if (!task) return 'unknown'
    if (task.status === 'killed') return 'killed'
    if (task.error || task.status === 'error' || (task.status === 'completed' || task.status === 'done') && task.exitCode !== 0) {
      return 'error'
    }
    return 'done'
  }, [running, task])

  const statusText = useMemo(() => {
    if (running) return elapsedLabel ? `RUNNING · ${elapsedLabel}` : 'RUNNING'
    if (!task) return loading ? 'LOADING' : 'NOT FOUND'
    if (task.status === 'killed') return 'KILLED'
    const code = task.exitCode >= 0 ? `EXIT ${task.exitCode}` : task.status.toUpperCase()
    return elapsedLabel ? `${code} · ${elapsedLabel}` : code
  }, [elapsedLabel, loading, running, task])

  return (
    <div className="flex h-full min-h-0 flex-col bg-bg-primary">
      {/* Precision Companion Console Toolbar */}
      <header className="flex shrink-0 flex-col gap-1.5 border-b border-border bg-bg-secondary/65 px-3 py-2">
        <div className="flex items-center gap-2">
          <span
            data-testid="bg-panel-status"
            className={cn(
              'inline-flex shrink-0 items-center gap-1.5 rounded-full px-2 py-0.5 font-mono text-[10.5px] font-semibold tracking-tight tabular-nums',
              statusTone === 'running' && 'bg-accent/14 text-accent',
              statusTone === 'done' && 'bg-emerald-500/14 text-emerald-600 dark:text-emerald-400',
              (statusTone === 'error' || statusTone === 'killed') && 'bg-rose-500/14 text-rose-600 dark:text-rose-400',
              statusTone === 'unknown' && 'bg-bg-tertiary text-text-muted',
            )}
          >
            {statusTone === 'running' && (
              <span className="size-1.5 rounded-full bg-accent" style={{ animation: 'pulse-blue 1.2s infinite' }} />
            )}
            {statusText}
          </span>

          {allTasks.length > 1 && (
            <select
              aria-label="Switch background task"
              value={taskID}
              onChange={(e) => setSelectedTaskID(e.target.value)}
              className="max-w-[180px] truncate rounded-md border border-border bg-bg-primary px-2 py-0.5 font-mono text-[11px] text-text-secondary outline-none focus:border-accent"
            >
              {allTasks.map((tItem) => {
                const isRun = tItem.status === 'running' || tItem.status === 'started'
                return (
                  <option key={tItem.id} value={tItem.id}>
                    {isRun ? '● ' : '○ '}{(tItem.command || tItem.id).slice(0, 36)}
                  </option>
                )
              })}
            </select>
          )}

          <div className="ml-auto flex shrink-0 items-center gap-1">
            <button
              type="button"
              onClick={toggleFollow}
              title="Auto-follow latest output"
              className={cn(
                'inline-flex h-6 items-center gap-1 rounded-md border px-2 text-[11px] font-medium transition-colors',
                following
                  ? 'border-accent/40 bg-accent/12 text-accent'
                  : 'border-border bg-bg-primary text-text-muted hover:bg-bg-tertiary hover:text-text-primary',
              )}
            >
              <ArrowDownToLine className="size-3" />
              <span>Follow</span>
            </button>
            {running && (
              <button
                type="button"
                aria-label="kill background task"
                onClick={() => void kill()}
                className="inline-flex h-6 items-center gap-1 rounded-md border border-rose-500/30 bg-rose-500/10 px-2 text-[11px] font-medium text-rose-600 transition-colors hover:bg-rose-500/20 dark:text-rose-400"
              >
                <Square className="size-3 fill-current" />
                <span>Stop</span>
              </button>
            )}
          </div>
        </div>

        <div className="flex items-center gap-1.5 rounded-lg border border-border-subtle bg-bg-primary/80 px-2.5 py-1">
          <TerminalSquare className="size-3.5 shrink-0 text-accent/80" />
          <code className="min-w-0 flex-1 truncate font-mono text-[11.5px] text-text-primary">{title}</code>
          <button
            type="button"
            onClick={copyCommand}
            aria-label="Copy command"
            className="flex size-5 shrink-0 items-center justify-center rounded text-text-muted transition-colors hover:bg-bg-tertiary hover:text-text-primary"
          >
            {copiedCmd ? <Check className="size-3 text-emerald-500" /> : <Copy className="size-3" />}
          </button>
        </div>
      </header>

      {error ? (
        <div className="flex flex-1 items-center justify-center px-6 text-sm text-status-error">{error}</div>
      ) : loading && !task ? (
        <div className="flex flex-1 items-center justify-center gap-2 text-sm text-text-muted">
          <Loader2 className="size-4 animate-spin" />
          Loading...
        </div>
      ) : (
        <div
          ref={setContainer}
          className="min-h-0 flex-1 overflow-hidden p-2"
          style={{ backgroundColor: isDark ? DARK_XTERM_THEME.background : LIGHT_XTERM_THEME.background }}
        />
      )}
    </div>
  )
}

function normalizeBgTask(raw: unknown): BgTask {
  const r = (raw && typeof raw === 'object' ? raw : {}) as Record<string, unknown>
  return {
    id: stringField(r.id),
    command: stringField(r.command),
    status: stringField(r.status),
    startedAt: stringField(r.startedAt ?? r.started_at),
    finishedAt: optionalString(r.finishedAt ?? r.finished_at),
    exitCode: numberField(r.exitCode ?? r.exit_code),
    error: optionalString(r.error),
    output: optionalString(r.output),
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
