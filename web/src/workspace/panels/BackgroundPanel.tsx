import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { ArrowDownToLine, Check, ChevronDown, Copy, Loader2, Square } from 'lucide-react'
import { Terminal as XTerm } from '@xterm/xterm'
import { FitAddon } from '@xterm/addon-fit'
import '@xterm/xterm/css/xterm.css'
import { toast } from 'sonner'

import { fetchBackgroundTasks } from '@/components/agent/api'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { useActiveSSESubscription } from '@/hooks/useActiveSSESubscription'
import type { BgTask } from '@/hooks/useTasks'
import { seedBgTaskSnapshot } from '@/lib/bgTaskLiveStore'
import { cn } from '@/lib/utils'
import type { PanelProps } from '@/workspace/panels/types'
import { useDockviewContext } from '@/workspace/types'

const RUNNING_POLL_MS = 2_000
const IDLE_POLL_MS = 15_000

// Unified with index.css --editor-bg (#0b0d13 dark / #f6f5f0 warm editorial paper)
// so the 38px header and xterm viewport form a single seamless monolithic canvas.
const DARK_XTERM_THEME = {
  background: '#0b0d13',
  foreground: '#e2e8f0',
  cursor: '#5b8def',
  selectionBackground: 'rgba(91, 141, 239, 0.26)',
  black: '#475569',
  red: '#f87171',
  green: '#34d399',
  yellow: '#fbbf24',
  blue: '#60a5fa',
  magenta: '#c084fc',
  cyan: '#22d3ee',
  white: '#cbd5e1',
  brightBlack: '#64748b',
  brightRed: '#fca5a5',
  brightGreen: '#6ee7b7',
  brightYellow: '#fde047',
  brightBlue: '#93c5fd',
  brightMagenta: '#d8b4fe',
  brightCyan: '#67e8f9',
  brightWhite: '#f8fafc',
}

const LIGHT_XTERM_THEME = {
  background: '#f6f5f0',
  foreground: '#1c1917',
  cursor: '#2563eb',
  selectionBackground: 'rgba(37, 99, 235, 0.16)',
  black: '#292524',
  red: '#dc2626',
  green: '#059669',
  yellow: '#d97706',
  blue: '#2563eb',
  magenta: '#7c3aed',
  cyan: '#0891b2',
  white: '#78716c',
  brightBlack: '#57534e',
  brightRed: '#ef4444',
  brightGreen: '#10b981',
  brightYellow: '#f59e0b',
  brightBlue: '#3b82f6',
  brightMagenta: '#8b5cf6',
  brightCyan: '#06b6d4',
  brightWhite: '#1c1917',
}

function formatDurationSec(sec: number): string {
  const s = Math.max(0, Math.floor(sec))
  if (s < 60) return `${s}s`
  const m = Math.floor(s / 60)
  const r = s % 60
  return `${m}:${String(r).padStart(2, '0')}`
}

export function BackgroundPanel({ params }: PanelProps) {
  const { ws, theme: themeCtx } = useDockviewContext()
  const { theme } = themeCtx
  const [selectedTaskID, setSelectedTaskID] = useState<string>(params.taskID ?? '')
  const [switcherOpen, setSwitcherOpen] = useState(false)
  const [allTasks, setAllTasks] = useState<BgTask[]>([])
  const [task, setTask] = useState<BgTask | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [container, setContainer] = useState<HTMLDivElement | null>(null)
  const [following, setFollowing] = useState(true)
  const [copiedCmd, setCopiedCmd] = useState(false)
  const [nowMs, setNowMs] = useState(() => Date.now())

  const termRef = useRef<XTerm | null>(null)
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

  // Keep the session's SSE stream subscribed as long as this BackgroundPanel is mounted.
  useActiveSSESubscription({
    ws,
    chatID: chatID || null,
    channel,
    active: Boolean(chatID && typeof ws?.addSubscription === 'function'),
  })

  const output = task?.output || ''
  const running = task?.status === 'running' || task?.status === 'started'
  const isDark = theme === 'dark'
  const surfaceBg = isDark ? DARK_XTERM_THEME.background : LIGHT_XTERM_THEME.background
  const title = useMemo(
    () => task?.command || params.command || taskID || 'Background task',
    [params.command, task?.command, taskID],
  )

  useEffect(() => {
    return () => {
      if (copyTimerRef.current !== null) window.clearTimeout(copyTimerRef.current)
    }
  }, [])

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

  useEffect(() => {
    if (!container) return
    const term = new XTerm({
      fontSize: 12.5,
      lineHeight: 1.42,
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

  useEffect(() => {
    if (lastTaskIdRef.current !== taskID) {
      lastTaskIdRef.current = taskID
      lastLenRef.current = 0
      followRef.current = true
      setFollowing(true)
      termRef.current?.reset()
    }
  }, [taskID])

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
    if (task.error || task.status === 'error' || ((task.status === 'completed' || task.status === 'done') && task.exitCode !== 0)) {
      return 'error'
    }
    return 'done'
  }, [running, task])

  const statusMeta = useMemo(() => {
    if (running) return elapsedLabel || 'running'
    if (!task) return loading ? '…' : 'not found'
    if (task.status === 'killed') return elapsedLabel ? `killed · ${elapsedLabel}` : 'killed'
    const code = task.exitCode >= 0 ? `exit ${task.exitCode}` : task.status
    return elapsedLabel ? `${code} · ${elapsedLabel}` : code
  }, [elapsedLabel, loading, running, task])

  const currentIndex = useMemo(() => {
    const idx = allTasks.findIndex((x) => x.id === taskID)
    return idx >= 0 ? idx + 1 : 1
  }, [allTasks, taskID])

  return (
    <div className="flex h-full min-h-0 flex-col" style={{ backgroundColor: surfaceBg }}>
      {/* Single-Row 34px Monolithic Terminal Status & Command Subbar */}
      <header
        className="flex h-[34px] shrink-0 items-center gap-2 border-b border-border/70 px-3.5"
        style={{ backgroundColor: surfaceBg }}
      >
        {/* Precision status indicator + live tabular duration */}
        <span
          aria-hidden
          className={cn(
            'size-1.5 shrink-0 rounded-full',
            statusTone === 'running' && 'bg-emerald-400 animate-pulse',
            statusTone === 'done' && 'bg-emerald-500/80',
            (statusTone === 'error' || statusTone === 'killed') && 'bg-rose-500',
            statusTone === 'unknown' && 'bg-text-muted/40',
          )}
        />
        <span
          data-testid="bg-panel-status"
          className={cn(
            'shrink-0 font-mono text-[11px] tabular-nums',
            statusTone === 'error' || statusTone === 'killed'
              ? 'text-rose-500/90'
              : 'text-text-secondary',
          )}
        >
          {running ? (elapsedLabel ? `running · ${elapsedLabel}` : 'running') : statusMeta}
        </span>

        <span className="h-3 w-px shrink-0 bg-border" aria-hidden />

        {/* Quiet command prompt line */}
        <span className="shrink-0 font-mono text-[11px] text-text-muted/55 select-none" aria-hidden>$</span>
        <code
          title={title}
          className="min-w-0 flex-1 truncate font-mono text-[11.5px] text-text-muted transition-colors hover:text-text-secondary"
        >
          {title}
        </code>

        {/* Custom minimalist task switcher (replaces browser-native <select>) */}
        {allTasks.length > 1 && (
          <Popover open={switcherOpen} onOpenChange={setSwitcherOpen}>
            <PopoverTrigger asChild>
              <button
                type="button"
                aria-label="Switch background task"
                className="inline-flex h-6 shrink-0 cursor-pointer items-center gap-1 rounded-md px-1.5 font-mono text-[11px] tabular-nums text-text-muted transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
              >
                <span>{currentIndex}/{allTasks.length}</span>
                <ChevronDown className="size-3" />
              </button>
            </PopoverTrigger>
            <PopoverContent
              align="end"
              sideOffset={6}
              className="w-[min(340px,calc(100vw-2rem))] rounded-[14px] border border-border-strong/85 bg-bg-elevated/96 p-1.5 text-text-primary shadow-[var(--shadow-elevated)] backdrop-blur-2xl"
            >
              <div className="flex flex-col gap-0.5">
                {allTasks.map((tItem) => {
                  const isRun = tItem.status === 'running' || tItem.status === 'started'
                  const isSel = tItem.id === taskID
                  const ok = !tItem.error && tItem.exitCode === 0
                  return (
                    <button
                      key={tItem.id}
                      type="button"
                      onClick={() => {
                        setSelectedTaskID(tItem.id)
                        setSwitcherOpen(false)
                      }}
                      className={cn(
                        'flex w-full cursor-pointer items-center gap-2 rounded-lg px-2.5 py-1.5 text-left transition-colors',
                        isSel
                          ? 'bg-text-primary/[0.08] text-text-primary'
                          : 'text-text-secondary hover:bg-text-primary/[0.045]',
                      )}
                    >
                      <span
                        className={cn(
                          'size-1.5 shrink-0 rounded-full',
                          isRun ? 'bg-emerald-400 animate-pulse' : ok ? 'bg-emerald-500/75' : 'bg-rose-500/85',
                        )}
                      />
                      <span className="min-w-0 flex-1 truncate font-mono text-[11.5px]">
                        {tItem.command || tItem.id}
                      </span>
                      {!isRun && (
                        <span className="shrink-0 font-mono text-[10px] text-text-muted">
                          {tItem.status === 'killed' ? 'killed' : `exit ${tItem.exitCode}`}
                        </span>
                      )}
                    </button>
                  )
                })}
              </div>
            </PopoverContent>
          </Popover>
        )}

        <span className="h-3 w-px shrink-0 bg-border" aria-hidden />

        {/* Sleek ghost icon controls */}
        <div className="flex shrink-0 items-center gap-0.5">
          <button
            type="button"
            onClick={copyCommand}
            aria-label="Copy command"
            title="Copy command"
            className="flex size-6 cursor-pointer items-center justify-center rounded-md text-text-muted transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
          >
            {copiedCmd ? <Check className="size-3.5 text-emerald-500" /> : <Copy className="size-3.5" />}
          </button>
          <button
            type="button"
            onClick={toggleFollow}
            aria-label="Follow latest output"
            title={following ? 'Auto-following output' : 'Resume auto-follow'}
            className={cn(
              'flex size-6 cursor-pointer items-center justify-center rounded-md transition-colors',
              following
                ? 'bg-text-primary/[0.08] text-text-primary'
                : 'text-text-muted/65 hover:bg-text-primary/[0.06] hover:text-text-primary',
            )}
          >
            <ArrowDownToLine className="size-3.5" />
          </button>
          {running && (
            <button
              type="button"
              aria-label="kill background task"
              title="Stop task"
              onClick={() => void kill()}
              className="flex size-6 cursor-pointer items-center justify-center rounded-md text-text-muted transition-colors hover:bg-rose-500/15 hover:text-rose-500"
            >
              <Square className="size-2.5 fill-current" />
            </button>
          )}
        </div>
      </header>

      {error ? (
        <div className="flex flex-1 items-center justify-center px-6 text-sm text-status-error">{error}</div>
      ) : loading && !task ? (
        <div className="flex flex-1 items-center justify-center gap-2 text-xs text-text-muted">
          <Loader2 className="size-3.5 animate-spin" />
          <span>Connecting…</span>
        </div>
      ) : (
        <div
          ref={setContainer}
          className="min-h-0 flex-1 overflow-hidden px-3.5 py-2.5"
          style={{ backgroundColor: surfaceBg }}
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
