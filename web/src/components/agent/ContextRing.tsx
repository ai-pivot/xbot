import { useState } from 'react'
import { cn } from '@/lib/utils'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { Tooltip, TooltipTrigger, TooltipContent } from '@/components/ui/tooltip'
import { useIsTouch } from '@/hooks/useIsMobile'
import { useI18n } from '@/providers/i18n'
import type { ContextBreakdown } from '@/types/shared'
import { TelemetryRadarPopover } from './TelemetryRadarPopover'

export interface ContextSegmentMeta {
  key: keyof Omit<ContextBreakdown, 'message_count'>
  label: string
  color: string
  dotClass: string
}

export const CONTEXT_SEGMENTS: ContextSegmentMeta[] = [
  { key: 'system', label: '系统 / 工具定义', color: '#6366f1', dotClass: 'bg-indigo-500' },
  { key: 'user', label: '用户消息', color: '#3b82f6', dotClass: 'bg-blue-500' },
  { key: 'assistant', label: '助手回复', color: '#10b981', dotClass: 'bg-emerald-500' },
  { key: 'thinking', label: '思考推理', color: '#8b5cf6', dotClass: 'bg-violet-500' },
  { key: 'tools', label: '工具调用与输出', color: '#f59e0b', dotClass: 'bg-amber-500' },
]

interface ContextRingProps {
  available: boolean
  promptTokens: number
  maxContext: number
  usagePercent: number | null
  breakdown?: ContextBreakdown | null
  updatedAt?: number | null
  onRefresh?: () => void
  channel?: string
  chatID?: string
}

export function formatTokensAsK(tokens: number): string {
  const value = Math.max(0, tokens) / 1000
  if (Number.isInteger(value)) return `${value}K`
  return `${value.toFixed(1).replace(/\.0$/, '')}K`
}

function formatUsagePercent(percent: number): string {
  return Number(percent.toFixed(3)).toString()
}

export function ContextRing({
  available,
  promptTokens,
  maxContext,
  usagePercent,
  breakdown,
  updatedAt,
  onRefresh,
  channel,
  chatID,
}: ContextRingProps) {
  const { t } = useI18n()
  const isTouch = useIsTouch()
  const [open, setOpen] = useState(false)
  const hasUsage = available && usagePercent !== null && Number.isFinite(usagePercent)
  const drawnPercent = hasUsage ? Math.min(100, Math.max(0, usagePercent)) : 0
  const high = hasUsage && usagePercent >= 80
  const interactive = Boolean(channel && chatID)

  const handleOpenChange = (next: boolean) => {
    setOpen(next)
    if (next && onRefresh) {
      onRefresh()
    }
  }

  // Build multi-color SVG arc segments proportional to maxContext (capped at 100%).
  const ringSegments: Array<{ key: string; color: string; pct: number; offset: number }> = []
  if (hasUsage && breakdown && maxContext > 0) {
    const totalBreakdown =
      Math.max(0, breakdown.system) +
      Math.max(0, breakdown.user) +
      Math.max(0, breakdown.assistant) +
      Math.max(0, breakdown.thinking) +
      Math.max(0, breakdown.tools)
    if (totalBreakdown > 0) {
      let cursor = 0
      for (const seg of CONTEXT_SEGMENTS) {
        const val = Math.max(0, breakdown[seg.key])
        if (val <= 0) continue
        const segPct = (val / totalBreakdown) * drawnPercent
        if (segPct < 0.4) continue
        ringSegments.push({ key: seg.key, color: seg.color, pct: segPct, offset: cursor })
        cursor += segPct
      }
    }
  }
  const label = hasUsage
    ? t('agent.contextUsage', {
        percent: formatUsagePercent(usagePercent),
        used: formatTokensAsK(promptTokens),
        available: formatTokensAsK(maxContext),
      })
    : t('agent.contextUsageUnknown', {
        available: maxContext > 0 ? formatTokensAsK(maxContext) : '—',
      })

  const ringSvg = (
    <svg viewBox="0 0 20 20" className="size-5" aria-hidden="true">
      <circle
        cx="10"
        cy="10"
        r="7.5"
        fill="none"
        stroke="currentColor"
        strokeWidth="2"
        opacity="0.22"
      />
      {hasUsage && ringSegments.length > 0 ? (
        ringSegments.map((seg) => (
          <circle
            key={seg.key}
            data-testid={`context-ring-seg-${seg.key}`}
            cx="10"
            cy="10"
            r="7.5"
            fill="none"
            pathLength="100"
            stroke={seg.color}
            strokeWidth="2.4"
            strokeLinecap="butt"
            strokeDasharray={`${seg.pct} ${100 - seg.pct}`}
            strokeDashoffset={-seg.offset}
            transform="rotate(-90 10 10)"
            className="transition-[stroke-dasharray,stroke-dashoffset] duration-300"
          />
        ))
      ) : hasUsage ? (
        <circle
          cx="10"
          cy="10"
          r="7.5"
          fill="none"
          pathLength="100"
          stroke="currentColor"
          strokeWidth="2.2"
          strokeLinecap="round"
          strokeDasharray="100"
          strokeDashoffset={100 - drawnPercent}
          transform="rotate(-90 10 10)"
          className={cn(
            'transition-[stroke-dashoffset,color] duration-300',
            high ? 'text-status-error' : 'text-accent',
          )}
        />
      ) : null}
    </svg>
  )

  if (!interactive) {
    return (
      <Tooltip>
        <TooltipTrigger asChild>
          <span
            role="img"
            tabIndex={0}
            aria-label={label}
            data-testid="context-ring"
            className="flex size-7 shrink-0 items-center justify-center rounded-md text-text-muted outline-none hover:bg-bg-tertiary focus-visible:ring-1 focus-visible:ring-accent/50"
          >
            {ringSvg}
          </span>
        </TooltipTrigger>
        <TooltipContent side="top" sideOffset={6} className="font-mono">
          {label}
        </TooltipContent>
      </Tooltip>
    )
  }

  const interactiveButton = (
    <button
      type="button"
      aria-label={label}
      data-testid="context-ring"
      className="flex size-7 shrink-0 cursor-pointer items-center justify-center rounded-md text-text-muted outline-none hover:bg-bg-tertiary focus-visible:ring-1 focus-visible:ring-accent/50"
    >
      {ringSvg}
    </button>
  )

  return (
    <Popover open={open} onOpenChange={handleOpenChange}>
      {isTouch ? (
        // On touch devices, Tooltip itself renders a click-toggled Popover;
        // nesting two PopoverTriggers on the same element causes the tooltip
        // to intercept the tap and prevent TelemetryRadarPopover from opening.
        <PopoverTrigger asChild>{interactiveButton}</PopoverTrigger>
      ) : (
        <Tooltip>
          <PopoverTrigger asChild>
            <TooltipTrigger asChild>{interactiveButton}</TooltipTrigger>
          </PopoverTrigger>
          <TooltipContent side="top" sideOffset={6} className="font-mono">
            {label}
          </TooltipContent>
        </Tooltip>
      )}
      <PopoverContent
        side="top"
        align="end"
        sideOffset={8}
        collisionPadding={12}
        className="w-auto max-w-[calc(100vw-24px)] p-3"
      >
        <TelemetryRadarPopover
          channel={channel!}
          chatID={chatID!}
          open={open}
          available={available}
          promptTokens={promptTokens}
          maxContext={maxContext}
          usagePercent={usagePercent}
          breakdown={breakdown}
          updatedAt={updatedAt}
          onRefreshContext={onRefresh}
        />
      </PopoverContent>
    </Popover>
  )
}
