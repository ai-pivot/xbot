/**
 * TurnFooter — AGY-style completed-turn footer rendered inline beneath an
 * AssistantMessage:
 *   1. TurnChangedFilesCard: `N files changed +A -R >` + `[Review]` pill button.
 *      Expanding reveals each modified file (`fileName`, muted `dirPath`, `+A -R`);
 *      clicking `Review` or any file opens the right-side split `Review` Dockview panel
 *      so the user can read the transcript on the left and review diffs on the right.
 *   2. Static Action & Timestamp row: `[Copy] [👍] [👎] 4m ago` (never a floating
 *      overlay; thumbs up/down persist to SQLite via /api/feedback for DPO/RL).
 */
import { memo, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  Check,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  Columns2,
  Copy,
  FileCode2,
  FileDiff,
  GitFork,
  ThumbsDown,
  ThumbsUp,
} from 'lucide-react'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from '@/components/ui/tooltip'
import { useI18n } from '@/providers/i18n'
import type { ChatMessage, LineageNode, TurnBranchPoint } from '@/types/shared'
import { useCwd } from '@/providers/CwdProvider'
import { useWorkspaceActions } from '@/workspace/workspaceActions'
import { resolveCopyText } from './MessageActions'
import { useToolSession } from './ToolSessionContext'
import { aggregateTurnDiffs } from './turnDiffSummary'
import {
  submitMessageFeedback,
  useMessageRating,
  type FeedbackRating,
} from './feedbackStore'

export interface TurnFooterProps {
  message: ChatMessage
  /** Preceding user prompt excerpt for "For Turn ..." header & DPO feedback storage. */
  promptText?: string
  /** Optional rewind siblings & child forks anchored at this turn. */
  branchPoint?: TurnBranchPoint
  onSwitchBranch?: (targetTenantID: number) => void
  onOpenFork?: (node: LineageNode, split?: boolean) => void
}

/** Format an ISO timestamp as compact relative time ("刚刚", "4m ago", "2h ago", "3d ago"). */
export function formatRelativeTime(iso: string | undefined, nowMs = Date.now()): string {
  if (!iso) return ''
  const parsed = Date.parse(iso)
  if (!Number.isFinite(parsed)) return ''
  const diffSec = Math.max(0, Math.floor((nowMs - parsed) / 1000))
  if (diffSec < 45) return '刚刚'
  const diffMin = Math.floor(diffSec / 60)
  if (diffMin < 60) return `${diffMin}m ago`
  const diffHr = Math.floor(diffMin / 60)
  if (diffHr < 24) return `${diffHr}h ago`
  const diffDay = Math.floor(diffHr / 24)
  if (diffDay < 30) return `${diffDay}d ago`
  const d = new Date(parsed)
  return `${d.getMonth() + 1}/${d.getDate()}`
}

function formatAbsoluteTime(iso: string | undefined): string {
  if (!iso) return ''
  const parsed = Date.parse(iso)
  if (!Number.isFinite(parsed)) return ''
  try {
    return new Date(parsed).toLocaleString()
  } catch {
    return iso
  }
}

export const TurnFooter = memo(function TurnFooter({
  message,
  promptText,
  branchPoint,
  onSwitchBranch,
  onOpenFork,
}: TurnFooterProps) {
  const { locale } = useI18n()
  const isZh = (locale ?? 'zh-CN').startsWith('zh')
  const [forksOpen, setForksOpen] = useState(false)
  const { cwd } = useCwd()
  const { channel, chatID } = useToolSession()
  const wsActions = useWorkspaceActions()

  const diffSummary = useMemo(
    () => aggregateTurnDiffs(message.iterations, cwd, message.changedFiles),
    [message.iterations, cwd, message.changedFiles],
  )
  const [filesExpanded, setFilesExpanded] = useState(false)
  const [copied, setCopied] = useState(false)
  const copyTimerRef = useRef<number | null>(null)
  const [nowMs, setNowMs] = useState(() => Date.now())

  const rating = useMessageRating(channel, chatID, message.id)
  const replyText = useMemo(() => resolveCopyText(message), [message])

  // Refresh relative timestamp once per minute while mounted.
  useEffect(() => {
    if (!message.timestamp) return
    const id = window.setInterval(() => setNowMs(Date.now()), 60_000)
    return () => window.clearInterval(id)
  }, [message.timestamp])

  useEffect(() => {
    return () => {
      if (copyTimerRef.current !== null) window.clearTimeout(copyTimerRef.current)
    }
  }, [])

  const handleCopy = useCallback(() => {
    if (!replyText) return
    if (navigator.clipboard?.writeText) {
      void navigator.clipboard.writeText(replyText)
    }
    setCopied(true)
    if (copyTimerRef.current !== null) window.clearTimeout(copyTimerRef.current)
    copyTimerRef.current = window.setTimeout(() => setCopied(false), 1600)
  }, [replyText])

  const handleRate = useCallback(
    (target: 1 | -1) => {
      if (!chatID) return
      const next: FeedbackRating = rating === target ? 0 : target
      void submitMessageFeedback({
        channel,
        chatID,
        turnID: message.turnID,
        messageID: message.id,
        rating: next,
        promptText,
        replyText,
      })
    },
    [channel, chatID, message.id, message.turnID, promptText, rating, replyText],
  )

  const handleOpenReview = useCallback(
    (focusPath?: string) => {
      if (diffSummary.files.length === 0) return
      wsActions.openReview({
        turnLabel: promptText?.trim().slice(0, 80) || undefined,
        channel,
        chatID: chatID ?? undefined,
        turnID: message.turnID,
        files: diffSummary.files,
        totalAdded: diffSummary.totalAdded,
        totalRemoved: diffSummary.totalRemoved,
        focusPath,
        split: true,
      })
    },
    [channel, chatID, diffSummary, message.turnID, promptText, wsActions],
  )

  const relTime = useMemo(
    () => formatRelativeTime(message.timestamp, nowMs),
    [message.timestamp, nowMs],
  )
  const absTime = useMemo(
    () => formatAbsoluteTime(message.timestamp),
    [message.timestamp],
  )

  return (
    <div data-testid="turn-footer" className="mt-3 space-y-2.5 select-none">
      {/* 1. Changed Files Summary Card (`N files changed +A -R > [Review]`) */}
      {diffSummary.files.length > 0 && (
        <div
          data-testid="turn-changed-files"
          className="overflow-hidden rounded-xl border border-border/75 bg-bg-secondary/35 transition-colors"
        >
          <div className="flex items-center justify-between gap-2 px-3.5 py-2">
            <button
              type="button"
              data-testid="turn-changed-files-toggle"
              aria-expanded={filesExpanded}
              onClick={() => setFilesExpanded((v) => !v)}
              className="flex min-w-0 flex-1 items-center gap-2 text-left text-[13px] text-text-primary/90 transition-colors hover:text-text-primary"
            >
              <span className="font-medium">
                {diffSummary.files.length}{' '}
                {diffSummary.files.length === 1 ? 'file' : 'files'} changed
              </span>
              <span className="font-mono text-xs">
                <span className="text-emerald-600 dark:text-emerald-400">
                  +{diffSummary.totalAdded}
                </span>{' '}
                <span className="text-rose-600 dark:text-rose-400">
                  -{diffSummary.totalRemoved}
                </span>
              </span>
              {filesExpanded ? (
                <ChevronDown className="size-3.5 shrink-0 text-text-muted" />
              ) : (
                <ChevronRight className="size-3.5 shrink-0 text-text-muted" />
              )}
            </button>

            <button
              type="button"
              data-testid="turn-review-btn"
              onClick={() => handleOpenReview()}
              className="inline-flex shrink-0 items-center gap-1.5 rounded-lg border border-border/80 bg-bg-primary/70 px-2.5 py-1 text-xs font-medium text-text-primary transition-colors hover:border-border hover:bg-bg-tertiary"
            >
              <FileDiff className="size-3.5 text-text-secondary" />
              <span>Review</span>
            </button>
          </div>

          {filesExpanded && (
            <div
              data-testid="turn-changed-files-list"
              className="border-t border-border/50 px-2 py-1.5"
            >
              {diffSummary.files.map((file) => (
                <button
                  key={file.path}
                  type="button"
                  data-testid="turn-changed-file-row"
                  onClick={() => handleOpenReview(file.path)}
                  className="flex w-full items-center justify-between gap-3 rounded-lg px-2 py-1.5 text-left transition-colors hover:bg-bg-tertiary/70"
                >
                  <div className="flex min-w-0 flex-1 items-center gap-2">
                    <FileCode2 className="size-3.5 shrink-0 text-accent/80" />
                    <span className="shrink-0 text-xs font-medium text-text-primary">
                      {file.fileName}
                    </span>
                    {file.dirPath && (
                      <span
                        className="truncate text-[11px] text-text-muted"
                        title={file.displayPath}
                      >
                        {file.dirPath}
                      </span>
                    )}
                  </div>
                  <span className="shrink-0 font-mono text-[11px]">
                    <span className="text-emerald-600 dark:text-emerald-400">
                      +{file.added}
                    </span>{' '}
                    <span className="text-rose-600 dark:text-rose-400">
                      -{file.removed}
                    </span>
                  </span>
                </button>
              ))}
            </div>
          )}
        </div>
      )}

      {/* 2. Static inline action & relative timestamp row */}
      <div className="flex items-center gap-1 text-text-muted">
        {replyText && (
          <button
            type="button"
            data-testid="turn-copy-btn"
            onClick={handleCopy}
            title={copied ? '已复制' : '复制回复'}
            aria-label={copied ? '已复制' : '复制回复'}
            className="inline-flex size-7 items-center justify-center rounded-md transition-colors hover:bg-bg-tertiary/80 hover:text-text-primary"
          >
            {copied ? (
              <Check className="size-3.5 text-emerald-500" />
            ) : (
              <Copy className="size-3.5" />
            )}
          </button>
        )}

        {chatID && (
          <>
            <button
              type="button"
              data-testid="turn-thumbs-up"
              aria-pressed={rating === 1}
              onClick={() => handleRate(1)}
              title="有帮助 (Thumbs up)"
              aria-label="有帮助"
              className={`inline-flex size-7 items-center justify-center rounded-md transition-colors hover:bg-bg-tertiary/80 ${
                rating === 1
                  ? 'text-emerald-600 dark:text-emerald-400'
                  : 'hover:text-text-primary'
              }`}
            >
              <ThumbsUp className="size-3.5" />
            </button>
            <button
              type="button"
              data-testid="turn-thumbs-down"
              aria-pressed={rating === -1}
              onClick={() => handleRate(-1)}
              title="需改进 (Thumbs down)"
              aria-label="需改进"
              className={`inline-flex size-7 items-center justify-center rounded-md transition-colors hover:bg-bg-tertiary/80 ${
                rating === -1
                  ? 'text-rose-600 dark:text-rose-400'
                  : 'hover:text-text-primary'
              }`}
            >
              <ThumbsDown className="size-3.5" />
            </button>
          </>
        )}

        {relTime && (
          <span
            data-testid="turn-timestamp"
            title={absTime}
            className="ml-1 text-xs text-text-muted/85"
          >
            {relTime}
          </span>
        )}

        {(branchPoint?.rewind_siblings?.length ?? 0) > 1 && onSwitchBranch && (() => {
          const sibs = branchPoint!.rewind_siblings!
          const curIdx = Math.max(0, sibs.findIndex((s) => s.active))
          const prevSib = sibs[(curIdx - 1 + sibs.length) % sibs.length]
          const nextSib = sibs[(curIdx + 1) % sibs.length]
          return (
            <TooltipProvider delayDuration={180}>
              <Tooltip>
                <TooltipTrigger asChild>
                  <div
                    data-testid="turn-branch-stepper"
                    className="ml-1 inline-flex h-5 items-center rounded-md border border-border/60 bg-bg-tertiary/45 px-0.5 font-mono text-[10.5px] tabular-nums text-text-muted"
                  >
                    <button
                      type="button"
                      aria-label={isZh ? '上一分支' : 'Previous branch'}
                      onClick={() => prevSib && onSwitchBranch(prevSib.tenant_id)}
                      className="inline-flex size-4 cursor-pointer items-center justify-center rounded hover:bg-bg-tertiary hover:text-text-primary"
                    >
                      <ChevronLeft className="size-3" />
                    </button>
                    <span className="px-0.5 select-none">{curIdx + 1}/{sibs.length}</span>
                    <button
                      type="button"
                      aria-label={isZh ? '下一分支' : 'Next branch'}
                      onClick={() => nextSib && onSwitchBranch(nextSib.tenant_id)}
                      className="inline-flex size-4 cursor-pointer items-center justify-center rounded hover:bg-bg-tertiary hover:text-text-primary"
                    >
                      <ChevronRight className="size-3" />
                    </button>
                  </div>
                </TooltipTrigger>
                <TooltipContent side="top" sideOffset={6}>
                  {isZh
                    ? `此处有 ${sibs.length} 条回退历史时间线，点击 ‹ › 切换（非破坏性）`
                    : `${sibs.length} non-destructive rewind timelines`}
                </TooltipContent>
              </Tooltip>
            </TooltipProvider>
          )
        })()}

        {(branchPoint?.forks?.length ?? 0) > 0 && (
          <TooltipProvider delayDuration={180}>
            <Popover open={forksOpen} onOpenChange={setForksOpen}>
              <Tooltip>
                <TooltipTrigger asChild>
                  <PopoverTrigger asChild>
                    <button
                      type="button"
                      data-testid="turn-forks-chip"
                      className="ml-1 inline-flex h-5 cursor-pointer items-center gap-1 rounded-md border border-border/60 bg-bg-tertiary/45 px-1.5 font-mono text-[10.5px] tabular-nums text-text-muted transition-colors hover:border-border-strong hover:text-text-primary"
                    >
                      <GitFork className="size-2.5 text-accent" />
                      <span>{branchPoint!.forks!.length}</span>
                    </button>
                  </PopoverTrigger>
                </TooltipTrigger>
                <TooltipContent side="top" sideOffset={6}>
                  {isZh
                    ? `${branchPoint!.forks!.length} 个由此轮分叉出的独立/旁白会话`
                    : `${branchPoint!.forks!.length} branched sessions from this turn`}
                </TooltipContent>
              </Tooltip>
              <PopoverContent align="start" sideOffset={6} className="w-64 p-1.5">
                <div className="flex max-h-56 flex-col gap-0.5 overflow-y-auto">
                  {branchPoint!.forks!.map((f) => (
                    <div
                      key={`${f.channel}:${f.chat_id}`}
                      className="group flex items-center gap-1.5 rounded-lg px-2 py-1 text-xs hover:bg-bg-tertiary/75"
                    >
                      <span className="shrink-0 font-mono text-[10px] text-accent">
                        {f.visibility === 'side' ? '?' : '○'}
                      </span>
                      <button
                        type="button"
                        onClick={() => {
                          setForksOpen(false)
                          onOpenFork?.(f, false)
                        }}
                        className="min-w-0 flex-1 cursor-pointer truncate text-left text-text-secondary hover:text-text-primary"
                      >
                        {f.label || f.preview || f.chat_id.slice(0, 12)}
                      </button>
                      {f.visibility !== 'rewind_archived' && (
                        <button
                          type="button"
                          title={isZh ? '右侧分屏对照' : 'Open in right split'}
                          onClick={() => {
                            setForksOpen(false)
                            onOpenFork?.(f, true)
                          }}
                          className="inline-flex size-5 shrink-0 cursor-pointer items-center justify-center rounded text-text-muted opacity-70 hover:bg-bg-elevated hover:text-text-primary group-hover:opacity-100"
                        >
                          <Columns2 className="size-3" />
                        </button>
                      )}
                    </div>
                  ))}
                </div>
              </PopoverContent>
            </Popover>
          </TooltipProvider>
        )}
      </div>
    </div>
  )
})
