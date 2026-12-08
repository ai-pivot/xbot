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
  ChevronRight,
  Copy,
  FileCode2,
  FileDiff,
  ThumbsDown,
  ThumbsUp,
} from 'lucide-react'
import type { ChatMessage } from '@/types/shared'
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
}: TurnFooterProps) {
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
      </div>
    </div>
  )
})
