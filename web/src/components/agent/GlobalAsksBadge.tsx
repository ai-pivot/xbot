/**
 * GlobalAsksBadge — Calm topbar pill displaying cross-session pending AskCards.
 * Hidden completely when count === 0. Clicking opens a clean popover listing
 * every pending Ask across all sessions with one-click jump.
 */
import { ArrowRight } from 'lucide-react'
import { Popover as PopoverPrimitive } from 'radix-ui'

import { useGlobalPendingAsks } from '@/interactions/store'

export interface GlobalAsksBadgeProps {
  onJumpToSession: (channel: string, chatID: string) => void
}

export function GlobalAsksBadge({ onJumpToSession }: GlobalAsksBadgeProps) {
  const pending = useGlobalPendingAsks(true)
  if (pending.length === 0) return null

  return (
    <PopoverPrimitive.Root>
      <PopoverPrimitive.Trigger asChild>
        <button
          type="button"
          data-testid="global-asks-badge"
          className="inline-flex h-7 shrink-0 cursor-pointer items-center gap-1.5 rounded-lg border border-amber-500/35 bg-amber-500/12 px-2.5 text-[11.5px] font-medium text-amber-700 transition-colors hover:bg-amber-500/20 dark:text-amber-300"
        >
          <span className="size-1.5 rounded-full bg-amber-500" />
          <span className="tabular-nums">{pending.length} 待处理</span>
        </button>
      </PopoverPrimitive.Trigger>
      <PopoverPrimitive.Portal>
        <PopoverPrimitive.Content
          align="end"
          sideOffset={6}
          data-testid="global-asks-popover"
          className="z-50 w-72 overflow-hidden rounded-xl border border-border/90 bg-bg-elevated p-1.5 shadow-xl"
        >
          <div className="px-2 py-1 text-[10.5px] font-semibold tracking-wide text-text-muted uppercase">
            待决策事项 ({pending.length})
          </div>
          <div className="max-h-64 space-y-0.5 overflow-y-auto">
            {pending.map((ask) => (
              <PopoverPrimitive.Close asChild key={ask.id}>
                <button
                  type="button"
                  onClick={() => onJumpToSession(ask.channel, ask.chat_id)}
                  className="flex w-full cursor-pointer items-center justify-between gap-2 rounded-lg px-2 py-1.5 text-left transition-colors hover:bg-text-primary/[0.06]"
                >
                  <div className="min-w-0 flex-1">
                    <div className="truncate text-[12px] font-medium text-text-primary">
                      {ask.title}
                    </div>
                    <div className="truncate font-mono text-[10.5px] text-text-muted">
                      {ask.chat_id}
                    </div>
                  </div>
                  <ArrowRight className="size-3.5 shrink-0 text-text-muted" />
                </button>
              </PopoverPrimitive.Close>
            ))}
          </div>
        </PopoverPrimitive.Content>
      </PopoverPrimitive.Portal>
    </PopoverPrimitive.Root>
  )
}
