/**
 * GlobalAsksBadge — Calm topbar pill displaying cross-session pending AskCards.
 * Hidden completely when count === 0. Clicking opens a clean popover listing
 * every pending Ask across all sessions with one-click jump.
 */
import { useState } from 'react'
import { ArrowRight, Bot, Check, Loader2, X } from 'lucide-react'
import { Popover as PopoverPrimitive } from 'radix-ui'
import { toast } from 'sonner'

import { respondAsk } from '@/interactions/api'
import { applyAskUpdatedEvent, useGlobalPendingAsks } from '@/interactions/store'
import type { AskCard } from '@/interactions/types'

export interface GlobalAsksBadgeProps {
  onJumpToSession: (channel: string, chatID: string) => void
  /** Optional resolver converting (channel, chatID) into a human-readable session title. */
  resolveSessionTitle?: (channel: string, chatID: string) => string | undefined
}

export function GlobalAsksBadge({ onJumpToSession, resolveSessionTitle }: GlobalAsksBadgeProps) {
  const pending = useGlobalPendingAsks(true)
  const [busyId, setBusyId] = useState<string | null>(null)

  if (pending.length === 0) return null

  const handleQuickRespond = async (
    ask: AskCard,
    action: 'confirm' | 'dismiss',
    selectedIds?: string[],
  ) => {
    if (busyId) return
    setBusyId(ask.id)
    try {
      const updated = await respondAsk(ask.id, {
        action,
        selected_ids: selectedIds,
      })
      applyAskUpdatedEvent(updated.ask)
      toast.success(action === 'dismiss' ? '已忽略该提问' : '已提交决策')
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '处理提问失败')
    } finally {
      setBusyId(null)
    }
  }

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
          className="z-50 w-80 overflow-hidden rounded-xl border border-border/90 bg-bg-elevated p-1.5 shadow-xl"
        >
          <div className="px-2 py-1 text-[10.5px] font-semibold tracking-wide text-text-muted uppercase">
            待决策事项 ({pending.length})
          </div>
          <div className="max-h-72 space-y-1 overflow-y-auto">
            {pending.map((ask) => {
              const sessionLabel = resolveSessionTitle?.(ask.channel, ask.chat_id) || ask.chat_id
              const isQuickConfirm = ask.mode === 'confirm' && (!ask.options || ask.options.length <= 2)
              const busy = busyId === ask.id
              return (
                <div
                  key={ask.id}
                  className="rounded-lg border border-transparent p-2 transition-colors hover:border-border/60 hover:bg-text-primary/[0.03]"
                >
                  <PopoverPrimitive.Close asChild>
                    <button
                      type="button"
                      onClick={() => onJumpToSession(ask.channel, ask.chat_id)}
                      className="flex w-full cursor-pointer items-center justify-between gap-2 text-left"
                    >
                      <div className="min-w-0 flex-1">
                        <div className="truncate text-[12px] font-medium text-text-primary">
                          {ask.title}
                        </div>
                        <div className="mt-0.5 flex items-center gap-1.5 text-[10.5px] text-text-muted">
                          <span className="truncate">{sessionLabel}</span>
                          {ask.origin_agent && (
                            <span className="inline-flex shrink-0 items-center gap-0.5 rounded bg-indigo-500/12 px-1 py-px font-mono text-[9.5px] text-indigo-600 dark:text-indigo-300">
                              <Bot className="size-2.5" />
                              {ask.origin_agent}
                            </span>
                          )}
                        </div>
                      </div>
                      <ArrowRight className="size-3.5 shrink-0 text-text-muted" />
                    </button>
                  </PopoverPrimitive.Close>
                  {/* Inline quick actions right inside Mission Control popover */}
                  <div className="mt-1.5 flex items-center justify-end gap-1">
                    {isQuickConfirm && (
                      <button
                        type="button"
                        disabled={busy}
                        onClick={() =>
                          void handleQuickRespond(ask, 'confirm', [
                            ask.options?.[0]?.id ?? 'confirm',
                          ])
                        }
                        className="inline-flex cursor-pointer items-center gap-1 rounded-md bg-app-accent px-2 py-0.5 text-[10.5px] font-medium text-white hover:opacity-90 disabled:opacity-50"
                      >
                        {busy ? <Loader2 className="size-2.5 animate-spin" /> : <Check className="size-2.5" />}
                        <span>{ask.options?.[0]?.label || '确认'}</span>
                      </button>
                    )}
                    <button
                      type="button"
                      disabled={busy}
                      onClick={() => void handleQuickRespond(ask, 'dismiss')}
                      className="inline-flex cursor-pointer items-center gap-0.5 rounded-md border border-border/70 px-1.5 py-0.5 text-[10.5px] text-text-muted hover:bg-bg-tertiary hover:text-text-primary disabled:opacity-50"
                    >
                      <X className="size-2.5" />
                      <span>忽略</span>
                    </button>
                  </div>
                </div>
              )
            })}
          </div>
        </PopoverPrimitive.Content>
      </PopoverPrimitive.Portal>
    </PopoverPrimitive.Root>
  )
}
