import { useState } from 'react'
import { ArrowUpLeft, Columns2, GitFork } from 'lucide-react'

import { useI18n } from '@/providers/i18n'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from '@/components/ui/tooltip'
import type { SessionLineageMeta } from '@/types/shared'

export interface InheritedHorizonDividerProps {
  lineageMeta: SessionLineageMeta
  onOpenParent?: (split?: boolean) => void
}

/**
 * Minimalist horizontal divider marking where read-only inherited parent prefix
 * ends and this branch's own turns begin. Renders only hairline + `[GitFork #turn]`
 * at rest; full parent identity & jump/split actions live in click Popover.
 */
export function InheritedHorizonDivider({ lineageMeta, onOpenParent }: InheritedHorizonDividerProps) {
  const { locale } = useI18n()
  const isZh = (locale ?? 'zh-CN').startsWith('zh')
  const [open, setOpen] = useState(false)

  const turn = lineageMeta.forkTurnID ?? 0
  const parentTitle = lineageMeta.parentLabel || lineageMeta.parentChatID || '#root'

  return (
    <TooltipProvider delayDuration={180}>
      <div
        data-testid="inherited-horizon-divider"
        className="my-3 flex select-none items-center gap-3 px-2"
      >
        <div className="h-px flex-1 bg-gradient-to-r from-transparent via-border-strong/70 to-border-strong/70" />
        <Popover open={open} onOpenChange={setOpen}>
          <Tooltip>
            <TooltipTrigger asChild>
              <PopoverTrigger asChild>
                <button
                  type="button"
                  className="inline-flex cursor-pointer items-center gap-1 rounded-full border border-border/75 bg-bg-elevated/90 px-2 py-0.5 font-mono text-[10.5px] tabular-nums text-text-muted shadow-xs transition-colors hover:border-border-strong hover:text-text-primary"
                >
                  <GitFork className="size-3 text-accent/85" />
                  <span>#{turn}</span>
                </button>
              </PopoverTrigger>
            </TooltipTrigger>
            <TooltipContent side="top" sideOffset={6}>
              {isZh
                ? `继承自「${parentTitle}」第 ${turn} 轮之前的只读上下文（点击查看）`
                : `Inherited prefix from ${parentTitle} #${turn}`}
            </TooltipContent>
          </Tooltip>

          <PopoverContent align="center" sideOffset={6} className="w-60 p-2">
            <div className="flex flex-col gap-1.5">
              <div className="flex items-center justify-between gap-2 px-1">
                <span className="truncate text-xs font-medium text-text-primary">{parentTitle}</span>
                <span className="shrink-0 font-mono text-[10.5px] tabular-nums text-text-muted">#{turn}</span>
              </div>
              {onOpenParent && lineageMeta.parentChatID && (
                <div className="flex items-center gap-1 pt-0.5">
                  <button
                    type="button"
                    onClick={() => {
                      setOpen(false)
                      onOpenParent(false)
                    }}
                    className="inline-flex flex-1 cursor-pointer items-center justify-center gap-1.5 rounded-lg border border-border/70 px-2 py-1 text-[11px] text-text-secondary transition-colors hover:bg-bg-tertiary hover:text-text-primary"
                  >
                    <ArrowUpLeft className="size-3" />
                    <span>{isZh ? '跳转父会话' : 'Switch'}</span>
                  </button>
                  <button
                    type="button"
                    onClick={() => {
                      setOpen(false)
                      onOpenParent(true)
                    }}
                    className="inline-flex flex-1 cursor-pointer items-center justify-center gap-1.5 rounded-lg border border-border/70 px-2 py-1 text-[11px] text-text-secondary transition-colors hover:bg-bg-tertiary hover:text-text-primary"
                  >
                    <Columns2 className="size-3" />
                    <span>{isZh ? '分屏对照' : 'Split'}</span>
                  </button>
                </div>
              )}
            </div>
          </PopoverContent>
        </Popover>
        <div className="h-px flex-1 bg-gradient-to-l from-transparent via-border-strong/70 to-border-strong/70" />
      </div>
    </TooltipProvider>
  )
}
