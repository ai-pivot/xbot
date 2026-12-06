import { useState } from 'react'
import { cn } from '@/lib/utils'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { Tooltip, TooltipTrigger, TooltipContent } from '@/components/ui/tooltip'
import { useI18n } from '@/providers/i18n'
import { TelemetryRadarPopover } from './TelemetryRadarPopover'

interface ContextRingProps {
  available: boolean
  promptTokens: number
  maxContext: number
  usagePercent: number | null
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
  channel,
  chatID,
}: ContextRingProps) {
  const { t } = useI18n()
  const [open, setOpen] = useState(false)
  const hasUsage = available && usagePercent !== null && Number.isFinite(usagePercent)
  const drawnPercent = hasUsage ? Math.min(100, Math.max(0, usagePercent)) : 0
  const high = hasUsage && usagePercent >= 80
  const interactive = Boolean(channel && chatID)
  const label = hasUsage
    ? t('agent.contextUsage', {
        percent: formatUsagePercent(usagePercent),
        used: formatTokensAsK(promptTokens),
        available: formatTokensAsK(maxContext),
      })
    : t('agent.contextUsageUnknown', {
        available: maxContext > 0 ? formatTokensAsK(maxContext) : '—',
      })

  const ringSpan = (
    <span
      role="img"
      tabIndex={0}
      aria-label={label}
      data-testid="context-ring"
      onKeyDown={
        interactive
          ? (e) => {
              if (e.key === 'Enter' || e.key === ' ') {
                e.preventDefault()
                setOpen((v) => !v)
              }
            }
          : undefined
      }
      className={cn(
        'flex size-7 shrink-0 items-center justify-center rounded-md text-text-muted outline-none hover:bg-bg-tertiary focus-visible:ring-1 focus-visible:ring-accent/50',
        interactive && 'cursor-pointer',
      )}
    >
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
        {hasUsage ? (
          <circle
            cx="10"
            cy="10"
            r="7.5"
            fill="none"
            pathLength="100"
            stroke="currentColor"
            strokeWidth="2"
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
    </span>
  )

  if (!interactive) {
    return (
      <Tooltip>
        <TooltipTrigger asChild>{ringSpan}</TooltipTrigger>
        <TooltipContent side="top" sideOffset={6} className="font-mono">
          {label}
        </TooltipContent>
      </Tooltip>
    )
  }

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <Tooltip>
        <PopoverTrigger asChild>
          <TooltipTrigger asChild>{ringSpan}</TooltipTrigger>
        </PopoverTrigger>
        <TooltipContent side="top" sideOffset={6} className="font-mono">
          {label}
        </TooltipContent>
      </Tooltip>
      <PopoverContent side="top" align="end" sideOffset={8} className="w-auto p-3">
        <TelemetryRadarPopover
          channel={channel!}
          chatID={chatID!}
          open={open}
          available={available}
          promptTokens={promptTokens}
          maxContext={maxContext}
          usagePercent={usagePercent}
        />
      </PopoverContent>
    </Popover>
  )
}
