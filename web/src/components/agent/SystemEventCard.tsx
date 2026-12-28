/**
 * SystemEventCard — Flagship Linear/Apple/Antigravity-grade card for unified
 * system & async notification events (bg tasks, subagents, cron, user
 * interjects, structured receipts, pre-turn hooks, cancel/restart markers).
 *
 * Design principles (user-approved flagship aesthetic):
 *   - 95% monochrome restraint: thin-stroke Lucide icons, 0.5px/1px hairline
 *     borders, zero rainbow pastel circles, zero thick colored left stripes,
 *     zero emoji.
 *   - Semantic color strictly scoped to tiny 5px status dots (emerald/rose/amber)
 *     and exit-code micro text.
 *   - Single-line collapsed by default; click to expand recessed monospace log
 *     well in place.
 *   - Multi-item batches render as a single inset-grouped ledger (`异步事件 · N`)
 *     with independent row expansion.
 *   - Single `interrupt` events render as a right-biased sleek neutral `补充`
 *     pill with full Markdown + native image support.
 */
import { memo, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  AlertTriangle,
  Ban,
  Bot,
  Check,
  CheckCircle2,
  CheckSquare,
  ChevronRight,
  Clock,
  Copy,
  ExternalLink,
  Mail,
  RefreshCw,
  RotateCcw,
  Scissors,
  Send,
  Sparkles,
  Terminal,
  Zap,
} from 'lucide-react'

import { MarkdownRenderer } from './MarkdownRenderer'
import { isHiddenNotificationEnvelope } from './normalize'
import { useToolSession } from './ToolSessionContext'
import { useWorkspaceActions } from '@/workspace/workspaceActions'
import { cn } from '@/lib/utils'
import type { NotificationEnvelope, NotificationItem, NotificationKind } from '@/types/shared'

interface SystemEventCardProps {
  envelope?: NotificationEnvelope
  /** Raw text fallback when rendering legacy isNotification rows without an envelope. */
  fallbackContent?: string
  /** Optional className for container positioning (e.g. inline inside TurnBody). */
  className?: string
}

type StatusTone = 'success' | 'error' | 'warning' | 'neutral'

const KIND_ICON: Record<NotificationKind, typeof Terminal> = {
  bg_task: Terminal,
  subagent: Bot,
  cron: Clock,
  interrupt: Zap,
  async: Mail,
  delivered: Send,
  structured: CheckSquare,
  pre_turn_end: Sparkles,
  loop: RotateCcw,
  cancel: Ban,
  restart: RotateCcw,
  system_reminder: Mail,
  dynamic_context: Mail,
  auto_retry: RefreshCw,
  llm_error: AlertTriangle,
  truncated: Scissors,
  compaction: Sparkles,
  ask_answer: CheckCircle2,
}

const DEFAULT_TITLES: Record<NotificationKind, string> = {
  bg_task: '后台任务',
  subagent: '子代理完成',
  cron: '定时任务',
  interrupt: '补充',
  async: '异步消息',
  delivered: '消息送达',
  structured: '交互回执',
  pre_turn_end: '继续检查',
  loop: '循环中断',
  cancel: '已取消',
  restart: '服务重启',
  system_reminder: '系统提醒',
  dynamic_context: '环境变更',
  auto_retry: '自动续跑',
  llm_error: 'LLM 请求失败',
  truncated: '输出达到长度上限',
  compaction: '上下文压缩',
  ask_answer: '已决策',
}

function formatDurationMs(ms?: number): string {
  if (typeof ms !== 'number' || !Number.isFinite(ms) || ms <= 0) return ''
  if (ms < 1000) return `${Math.round(ms)}ms`
  const sec = ms / 1000
  if (sec < 60) return `${sec.toFixed(sec < 10 ? 1 : 0)}s`
  const mins = Math.floor(sec / 60)
  const rem = Math.round(sec % 60)
  return rem > 0 ? `${mins}m ${rem}s` : `${mins}m`
}

function statusMeta(item: NotificationItem): { label: string; tone: StatusTone } {
  const raw = (item.status ?? '').toLowerCase()
  if (item.kind === 'cancel' || raw === 'cancelled') {
    return { label: '已取消', tone: 'neutral' }
  }
  if (item.kind === 'restart' || raw === 'restarting') {
    return { label: '重启暂停', tone: 'warning' }
  }
  if (item.kind === 'llm_error') {
    return { label: '失败', tone: 'error' }
  }
  if (item.kind === 'truncated') {
    return { label: '已截断', tone: 'warning' }
  }
  if (item.kind === 'auto_retry') {
    return { label: '已续跑', tone: 'warning' }
  }
  if (item.kind === 'loop') {
    return { label: '已拦截', tone: 'warning' }
  }
  if (raw === 'error' || raw === 'failed' || raw === 'killed' || (typeof item.exit_code === 'number' && item.exit_code !== 0)) {
    return { label: raw === 'killed' ? '已终止' : '失败', tone: 'error' }
  }
  if (raw === 'interrupted') {
    return { label: '已中断', tone: 'warning' }
  }
  if (raw === 'done' || raw === 'completed' || item.kind === 'bg_task' || item.kind === 'subagent') {
    return { label: '完成', tone: 'success' }
  }
  if (item.kind === 'cron') {
    return { label: '已触发', tone: 'neutral' }
  }
  return { label: '', tone: 'neutral' }
}

const DOT_CLASS: Record<StatusTone, string> = {
  success: 'bg-emerald-500',
  error: 'bg-rose-500',
  warning: 'bg-amber-500',
  neutral: 'bg-text-muted/60',
}

function firstLine(s?: string): string {
  if (!s) return ''
  const line = s.split('\n').find((l) => l.trim() !== '') ?? ''
  return line.trim()
}

function subjectOf(item: NotificationItem): string {
  if (item.kind === 'subagent' && item.role) {
    return item.instance ? `${item.role}/${item.instance}` : item.role
  }
  if (item.task) return firstLine(item.task)
  if (item.message) return firstLine(item.message)
  if (item.id) return item.id
  return ''
}

function bodyOf(item: NotificationItem): string {
  if (item.output) return item.output
  if (item.message) return item.message
  if (item.error) return item.error
  if (item.task) return item.task
  return ''
}

/** Parse fallback legacy notification content (including raw <task-notification> XML) into a clean NotificationEnvelope. */
function buildFallbackEnvelope(raw?: string): NotificationEnvelope {
  const text = (raw ?? '').trim()
  if (!text) {
    return { schema: 'xbot.notification/v1', items: [{ kind: 'async', title: '系统通知' }] }
  }
  const interjectMatch = text.match(/^<user-interject(?:\s+[^>]*)?>\s*([\s\S]*?)\s*<\/user-interject>$/)
  if (interjectMatch) {
    return {
      schema: 'xbot.notification/v1',
      items: [{ kind: 'interrupt', title: '补充', message: interjectMatch[1].trim() }],
    }
  }
  const blocks: NotificationItem[] = []
  const tagRe = /<task-notification\s+type="([^"]+)"(?:\s+id="([^"]*)")?[^>]*>\s*([\s\S]*?)\s*<\/task-notification>/g
  let match: RegExpExecArray | null
  while ((match = tagRe.exec(text)) !== null) {
    const rawType = match[1]
    const id = match[2] || undefined
    const body = match[3].trim()
    const kind: NotificationKind =
      rawType === 'bg_task' ||
      rawType === 'subagent' ||
      rawType === 'cron' ||
      rawType === 'interrupt' ||
      rawType === 'async' ||
      rawType === 'delivered' ||
      rawType === 'structured' ||
      rawType === 'pre_turn_end' ||
      rawType === 'loop' ||
      rawType === 'cancel' ||
      rawType === 'restart' ||
      rawType === 'auto_retry' ||
      rawType === 'llm_error' ||
      rawType === 'truncated'
        ? rawType
        : 'async'
    blocks.push({ kind, id, title: DEFAULT_TITLES[kind], message: body })
  }
  if (blocks.length > 0) {
    return { schema: 'xbot.notification/v1', items: blocks }
  }
  const isCron = text.startsWith('⏰')
  return {
    schema: 'xbot.notification/v1',
    items: [
      {
        kind: isCron ? 'cron' : 'async',
        title: isCron ? '定时任务' : '系统通知',
        message: text.replace(/^⏰\s*/, ''),
      },
    ],
  }
}

function CopyLogButton({ text }: { text: string }) {
  const [copied, setCopied] = useState(false)
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      if (timerRef.current !== null) {
        clearTimeout(timerRef.current)
        timerRef.current = null
      }
    }
  }, [])

  const handleCopy = useCallback(() => {
    const clip = navigator.clipboard
    if (!text || !clip?.writeText) return
    void clip.writeText(text).then(
      () => {
        if (!mountedRef.current) return
        setCopied(true)
        if (timerRef.current !== null) clearTimeout(timerRef.current)
        timerRef.current = setTimeout(() => {
          timerRef.current = null
          setCopied(false)
        }, 1200)
      },
      () => {
        /* ignore clipboard rejection */
      },
    )
  }, [text])

  return (
    <button
      type="button"
      onClick={handleCopy}
      aria-label={copied ? '已复制' : '复制内容'}
      title={copied ? '已复制' : '复制内容'}
      className="inline-flex size-6 items-center justify-center rounded-md border border-border/60 bg-bg-secondary/90 text-text-muted transition-colors hover:bg-bg-hover hover:text-text-primary"
    >
      {copied ? <Check size={12} strokeWidth={2} /> : <Copy size={12} strokeWidth={1.75} />}
    </button>
  )
}

/** Single collapsible event row inside either a standalone card or a grouped ledger. */
const SystemEventRow = memo(function SystemEventRow({
  item,
  grouped = false,
}: {
  item: NotificationItem
  grouped?: boolean
}) {
  const [open, setOpen] = useState(false)
  const session = useToolSession()
  const workspace = useWorkspaceActions()

  const Icon = KIND_ICON[item.kind] ?? Mail
  const title = item.title || DEFAULT_TITLES[item.kind] || '系统通知'
  const subject = subjectOf(item)
  const body = bodyOf(item)
  const hasDetails = Boolean(body || item.error || (item.task && item.task !== subject))
  const status = statusMeta(item)
  const elapsed = formatDurationMs(item.elapsed_ms)
  const isMonoOutput = item.kind === 'bg_task' || item.kind === 'loop'

  const handleOpenTask = useCallback(
    (e: React.MouseEvent) => {
      e.stopPropagation()
      if (!item.id) return
      workspace.openBackgroundTask({
        taskID: item.id,
        command: item.task || undefined,
        channel: session.channel,
        chatID: session.chatID ?? undefined,
        split: !e.altKey,
      })
    },
    [item.id, item.task, session.channel, session.chatID, workspace],
  )

  return (
    <div
      data-testid="system-event-row"
      data-event-kind={item.kind}
      className={cn(
        !grouped &&
          'overflow-hidden rounded-[10px] border border-border/75 bg-bg-secondary/90 dark:border-border/60 dark:bg-bg-secondary/70',
      )}
    >
      <div
        role={hasDetails ? 'button' : undefined}
        tabIndex={hasDetails ? 0 : undefined}
        aria-expanded={hasDetails ? open : undefined}
        onClick={hasDetails ? () => setOpen((v) => !v) : undefined}
        onKeyDown={
          hasDetails
            ? (e) => {
                if (e.key === 'Enter' || e.key === ' ') {
                  e.preventDefault()
                  setOpen((v) => !v)
                }
              }
            : undefined
        }
        className={cn(
          'flex items-center gap-2.5 px-3 py-2 text-left transition-colors',
          hasDetails && 'cursor-pointer select-none hover:bg-bg-hover/40',
        )}
      >
        <Icon size={14} strokeWidth={1.75} className="shrink-0 text-text-muted" aria-hidden="true" />

        <div className="flex min-w-0 flex-1 items-baseline gap-2">
          <span className="shrink-0 text-[12.5px] font-medium text-text-primary">{title}</span>
          {subject && (
            <span
              className={cn(
                'min-w-0 truncate text-[12px] text-text-secondary',
                (item.kind === 'bg_task' || item.kind === 'subagent') && 'font-mono text-[11.5px]',
              )}
              title={subject}
            >
              {subject}
            </span>
          )}
        </div>

        <div className="flex shrink-0 items-center gap-2 text-[11.5px] tabular-nums text-text-muted">
          {typeof item.exit_code === 'number' && (
            <span
              className={cn(
                'font-mono text-[11px]',
                item.exit_code === 0 ? 'text-text-muted' : 'text-rose-500 dark:text-rose-400',
              )}
            >
              exit {item.exit_code}
            </span>
          )}
          {elapsed && <span>{elapsed}</span>}
          {status.label && (
            <span className="inline-flex items-center gap-1.5 text-text-secondary">
              <span className={cn('size-[5px] shrink-0 rounded-full', DOT_CLASS[status.tone])} aria-hidden="true" />
              <span>{status.label}</span>
            </span>
          )}
          {item.kind === 'bg_task' && item.id && (
            <button
              type="button"
              data-testid="system-event-open-task"
              onClick={handleOpenTask}
              className="inline-flex cursor-pointer items-center gap-0.5 rounded px-1.5 py-0.5 text-[11px] font-medium text-text-secondary transition-colors hover:bg-bg-hover hover:text-text-primary"
            >
              <span>查看任务</span>
              <ExternalLink size={10} strokeWidth={1.75} aria-hidden="true" />
            </button>
          )}
          {hasDetails && (
            <ChevronRight
              size={13}
              strokeWidth={1.75}
              aria-hidden="true"
              className={cn('text-text-muted transition-transform duration-150', open && 'rotate-90')}
            />
          )}
        </div>
      </div>

      {open && hasDetails && (
        <div
          data-testid="system-event-details"
          className="border-t border-border/50 px-3 py-2.5"
        >
          {item.task && (item.kind === 'bg_task' || item.kind === 'subagent') && (
            <div className="mb-2 flex items-center justify-between gap-2 text-[11px] text-text-muted">
              <code className="min-w-0 truncate font-mono text-[11.5px] text-text-secondary">
                {item.kind === 'bg_task' ? `$ ${item.task}` : item.task}
              </code>
              {item.id && <span className="shrink-0 font-mono text-[10.5px] text-text-muted/80">#{item.id}</span>}
            </div>
          )}

          {item.error && (
            <div className="mb-2 rounded-lg border border-rose-500/25 bg-rose-500/[0.06] px-2.5 py-1.5 font-mono text-[11.5px] leading-relaxed text-rose-600 dark:text-rose-400">
              {item.error}
            </div>
          )}

          {body && (
            <div className="group/well relative rounded-lg border border-border/55 bg-bg-tertiary/55 dark:bg-bg-primary/55">
              <div className="absolute right-1.5 top-1.5 opacity-0 transition-opacity group-hover/well:opacity-100 focus-within:opacity-100">
                <CopyLogButton text={body} />
              </div>
              {isMonoOutput ? (
                <pre className="max-h-[320px] overflow-auto whitespace-pre-wrap break-words px-3 py-2 pr-9 font-mono text-[12px] leading-[1.6] text-text-secondary">
                  {body}
                </pre>
              ) : (
                <div className="max-h-[320px] overflow-auto px-3 py-2 pr-9 text-[12.5px] leading-relaxed text-text-secondary">
                  <MarkdownRenderer content={body} />
                </div>
              )}
            </div>
          )}
        </div>
      )}
    </div>
  )
})

/** Right-biased flagship structured decision receipt for confirmed AskUser answers (`kind === 'ask_answer'`). */
const AskAnswerCard = memo(function AskAnswerCard({ item }: { item: NotificationItem }) {
  const selected = item.selected?.filter((s) => s.trim() !== '') ?? []
  const note = (item.note ?? '').trim()
  const title = (item.title ?? '').trim()
  const isConfirmOnly = selected.length === 0 && note === ''
  const badgeLabel = isConfirmOnly ? '已确认' : '已决策'

  if (isConfirmOnly) {
    return (
      <div className="flex justify-end" data-testid="system-event-ask-answer">
        <div className="inline-flex max-w-[82%] items-center gap-2 rounded-xl border border-border/75 bg-bg-secondary/90 px-3 py-2 dark:border-border/60 dark:bg-bg-secondary/75">
          <span className="inline-flex shrink-0 items-center gap-1 rounded border border-emerald-500/25 bg-emerald-500/[0.08] px-1.5 py-0.5 text-[10.5px] font-medium leading-none text-emerald-700 dark:text-emerald-400">
            <CheckCircle2 size={10.5} strokeWidth={2} aria-hidden="true" />
            <span>{badgeLabel}</span>
          </span>
          {title && (
            <span className="min-w-0 truncate text-[12.5px] font-medium text-text-primary" title={title}>
              {title}
            </span>
          )}
        </div>
      </div>
    )
  }

  return (
    <div className="flex justify-end" data-testid="system-event-ask-answer">
      <div className="max-w-[82%] overflow-hidden rounded-xl border border-border/75 bg-bg-secondary/90 shadow-[0_1px_2px_rgba(0,0,0,0.03)] dark:border-border/60 dark:bg-bg-secondary/75">
        {/* Compact decision header */}
        <div className="flex items-center gap-2 border-b border-border/50 px-3 py-1.5">
          <span className="inline-flex shrink-0 items-center gap-1 rounded border border-emerald-500/25 bg-emerald-500/[0.08] px-1.5 py-0.5 text-[10.5px] font-medium leading-none text-emerald-700 dark:text-emerald-400">
            <CheckCircle2 size={10.5} strokeWidth={2} aria-hidden="true" />
            <span>{badgeLabel}</span>
          </span>
          {title && (
            <span className="min-w-0 truncate text-[11.5px] text-text-muted" title={title}>
              {title}
            </span>
          )}
        </div>

        {/* Structured answer body: selected chips + optional note */}
        <div className="space-y-2 px-3 py-2.5">
          {selected.length > 0 && (
            <div className="flex flex-wrap gap-1.5" data-testid="ask-answer-selected-list">
              {selected.map((label, idx) => (
                <span
                  key={`${label}-${idx}`}
                  data-testid="ask-answer-option-chip"
                  className="inline-flex items-center gap-1.5 rounded-lg border border-border/80 bg-bg-primary/95 px-2.5 py-1 text-[12.5px] font-medium leading-snug text-text-primary dark:bg-bg-primary/65"
                >
                  <Check size={12} strokeWidth={2.25} className="shrink-0 text-emerald-500" aria-hidden="true" />
                  <span>{label}</span>
                </span>
              ))}
            </div>
          )}

          {note && (
            <div
              data-testid="ask-answer-note"
              className={cn(
                selected.length > 0
                  ? 'border-l-2 border-border-strong/60 pl-2.5 text-[12.5px] leading-relaxed text-text-secondary'
                  : 'text-[13px] leading-relaxed text-text-primary',
              )}
            >
              <MarkdownRenderer content={note} />
            </div>
          )}
        </div>
      </div>
    </div>
  )
})

/** Right-biased sleek neutral pill for user interjections (`kind === 'interrupt'`). */
const InterjectPill = memo(function InterjectPill({ item }: { item: NotificationItem }) {
  const content = item.message || item.output || ''
  return (
    <div className="flex justify-end" data-testid="system-event-interject">
      <div className="max-w-[82%] rounded-xl border border-border/75 bg-bg-secondary/90 px-3 py-2 dark:border-border/60 dark:bg-bg-secondary/75">
        <div className="mb-1 flex items-center gap-1.5">
          <span className="inline-flex items-center gap-1 rounded border border-border/70 bg-bg-tertiary/75 px-1.5 py-0.5 text-[10.5px] font-medium leading-none text-text-secondary">
            <Zap size={10} strokeWidth={1.9} aria-hidden="true" />
            <span>补充</span>
          </span>
        </div>
        <div className="text-[13px] leading-relaxed text-text-primary">
          <MarkdownRenderer content={content} />
        </div>
      </div>
    </div>
  )
})

export const SystemEventCard = memo(function SystemEventCard({
  envelope,
  fallbackContent,
  className,
}: SystemEventCardProps) {
  const resolved = useMemo(
    () => (envelope && envelope.items.length > 0 ? envelope : buildFallbackEnvelope(fallbackContent)),
    [envelope, fallbackContent],
  )

  if (isHiddenNotificationEnvelope(resolved)) {
    return null
  }

  if (resolved.items.length === 1 && resolved.items[0].kind === 'ask_answer') {
    return (
      <div className={cn('my-1.5', className)} data-testid="system-event-card">
        <AskAnswerCard item={resolved.items[0]} />
      </div>
    )
  }

  if (resolved.items.length === 1 && resolved.items[0].kind === 'interrupt') {
    return (
      <div className={cn('my-1.5', className)} data-testid="system-event-card">
        <InterjectPill item={resolved.items[0]} />
      </div>
    )
  }

  if (resolved.items.length === 1) {
    return (
      <div className={cn('my-1.5', className)} data-testid="system-event-card">
        <SystemEventRow item={resolved.items[0]} />
      </div>
    )
  }

  return (
    <div className={cn('my-1.5', className)} data-testid="system-event-card">
      <div className="mb-1 px-0.5 text-[11px] font-medium tracking-wide text-text-muted">
        异步事件 · {resolved.items.length}
      </div>
      <div className="divide-y divide-border/50 overflow-hidden rounded-[10px] border border-border/75 bg-bg-secondary/90 dark:border-border/60 dark:bg-bg-secondary/70">
        {resolved.items.map((item, idx) => (
          <SystemEventRow key={`${item.kind}-${item.id ?? idx}`} item={item} grouped />
        ))}
      </div>
    </div>
  )
})
