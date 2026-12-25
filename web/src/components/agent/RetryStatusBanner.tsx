/**
 * RetryStatusBanner — Flagship live backoff countdown indicator for LLM API retries.
 *
 * Renders inline during `phase === 'retrying'` with:
 *   - Subtle amber status pulse dot + RefreshCw icon
 *   - Concise error summary (e.g. "429 限流", "连接超时", "HTTP 502")
 *   - Attempt counter ("第 N/M 次重试")
 *   - Live ticking countdown derived from server wall-clock `retryAtMs`
 *     (stays accurate across background tab throttling and SSE reconnects)
 *   - Optional click-to-expand raw upstream error detail
 */
import { memo, useEffect, useState } from 'react'
import { ChevronRight, RefreshCw } from 'lucide-react'

import { cn } from '@/lib/utils'
import type { RetryStatusInfo } from '@/types/shared'

interface RetryStatusBannerProps {
  retry: RetryStatusInfo
  className?: string
}

function formatCountdown(remainingMs: number): string {
  if (remainingMs <= 0) return '正在发起重试…'
  const sec = remainingMs / 1000
  if (sec < 10) return `${sec.toFixed(1)}s 后重试`
  return `${Math.ceil(sec)}s 后重试`
}

export const RetryStatusBanner = memo(function RetryStatusBanner({
  retry,
  className,
}: RetryStatusBannerProps) {
  const [nowMs, setNowMs] = useState(() => Date.now())
  const [expanded, setExpanded] = useState(false)

  useEffect(() => {
    setNowMs(Date.now())
    if (retry.retryAtMs <= Date.now()) return
    const timer = window.setInterval(() => {
      const now = Date.now()
      setNowMs(now)
      if (now >= retry.retryAtMs) {
        window.clearInterval(timer)
      }
    }, 200)
    return () => window.clearInterval(timer)
  }, [retry.retryAtMs, retry.attempt])

  const remainingMs = Math.max(0, retry.retryAtMs - nowMs)
  const hasDetail = Boolean(retry.error && retry.error.trim() !== '' && retry.error !== retry.reason)

  return (
    <div
      data-testid="retry-status-banner"
      className={cn(
        'my-1.5 overflow-hidden rounded-[10px] border border-amber-500/30 bg-bg-secondary/90 dark:border-amber-500/25 dark:bg-bg-secondary/70',
        className,
      )}
    >
      <div
        role={hasDetail ? 'button' : undefined}
        tabIndex={hasDetail ? 0 : undefined}
        aria-expanded={hasDetail ? expanded : undefined}
        onClick={hasDetail ? () => setExpanded((v) => !v) : undefined}
        onKeyDown={
          hasDetail
            ? (e) => {
                if (e.key === 'Enter' || e.key === ' ') {
                  e.preventDefault()
                  setExpanded((v) => !v)
                }
              }
            : undefined
        }
        className={cn(
          'flex items-center gap-2.5 px-3 py-2 text-left transition-colors',
          hasDetail && 'cursor-pointer select-none hover:bg-bg-hover/40',
        )}
      >
        <RefreshCw
          size={13.5}
          strokeWidth={1.85}
          className="shrink-0 animate-spin text-amber-500 dark:text-amber-400"
          style={{ animationDuration: '2.2s' }}
          aria-hidden="true"
        />

        <div className="flex min-w-0 flex-1 items-baseline gap-2">
          <span className="shrink-0 text-[12.5px] font-medium text-text-primary">
            API 重试 {retry.attempt}/{retry.maxAttempts}
          </span>
          {retry.reason && (
            <span className="min-w-0 truncate text-[12px] text-text-secondary" title={retry.reason}>
              {retry.reason}
            </span>
          )}
        </div>

        <div className="flex shrink-0 items-center gap-2 text-[11.5px] tabular-nums">
          <span
            data-testid="retry-countdown"
            className="inline-flex items-center gap-1.5 font-medium text-amber-600 dark:text-amber-400"
          >
            <span className="size-[5px] shrink-0 animate-pulse rounded-full bg-amber-500" aria-hidden="true" />
            <span>{formatCountdown(remainingMs)}</span>
          </span>
          {hasDetail && (
            <ChevronRight
              size={13}
              strokeWidth={1.75}
              aria-hidden="true"
              className={cn('text-text-muted transition-transform duration-150', expanded && 'rotate-90')}
            />
          )}
        </div>
      </div>

      {expanded && hasDetail && (
        <div className="border-t border-border/50 px-3 py-2">
          <pre className="max-h-[180px] overflow-auto whitespace-pre-wrap break-words rounded-lg border border-border/55 bg-bg-tertiary/55 px-2.5 py-1.5 font-mono text-[11.5px] leading-relaxed text-text-secondary dark:bg-bg-primary/55">
            {retry.error}
          </pre>
        </div>
      )}
    </div>
  )
})
