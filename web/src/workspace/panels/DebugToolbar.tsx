import { useEffect, useState } from 'react'
import { FileDown, Loader2, MoreHorizontal, Radio } from 'lucide-react'

import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from '@/components/ui/tooltip'
import { useSSERecorder } from '@/hooks/useSSERecorder'
import { useWSConnection } from '@/hooks/useWSConnection'
import { cn } from '@/lib/utils'
import { useI18n } from '@/providers/i18n'
import type { WSConnection } from '@/types/ws'

// Active visible AgentPanel registers a snapshot reader so topbar REC dumps full
// client state cleanly without rendering floating debug chrome on the canvas.
let activeSnapshotGetter: (() => unknown) | null = null

export function registerDebugSnapshotGetter(getter: (() => unknown) | null): () => void {
  activeSnapshotGetter = getter
  return () => {
    if (activeSnapshotGetter === getter) {
      activeSnapshotGetter = null
    }
  }
}

function readActiveDebugSnapshot(): unknown {
  return activeSnapshotGetter?.()
}

export interface DebugToolbarProps {
  ws?: WSConnection
  getStateSnapshot?: () => unknown
}

/**
 * Topbar developer overflow menu (`⋯`) + conditional active status badges.
 *
 * Replaces the former floating top-right `REC | DUMP LLM` pill over the chat
 * area. When neither REC nor DUMP LLM is active, only the quiet `⋯` icon is
 * rendered; `● REC` / `DUMP ON` badges appear in the top bar only when turned on.
 */
export function DebugToolbar({ ws: wsProp, getStateSnapshot }: DebugToolbarProps = {}) {
  const ctxWs = useWSConnection()
  const ws = wsProp ?? ctxWs
  const { t } = useI18n()
  const [menuOpen, setMenuOpen] = useState(false)
  const snapshotReader = getStateSnapshot ?? readActiveDebugSnapshot
  const { recording, count, start, stop } = useSSERecorder(ws, snapshotReader)
  const [llmDumpOn, setLlmDumpOn] = useState<boolean | null>(null)
  const [llmDumpBusy, setLlmDumpBusy] = useState(false)

  useEffect(() => {
    if (typeof ws?.rpc !== 'function') {
      setLlmDumpOn(false)
      return
    }
    let cancelled = false
    Promise.resolve(ws.rpc<{ enabled?: boolean }>('llm_dump_reqs', {}))
      .then((r) => {
        if (!cancelled) setLlmDumpOn(Boolean(r?.enabled))
      })
      .catch(() => {
        if (!cancelled) setLlmDumpOn(false)
      })
    return () => {
      cancelled = true
    }
  }, [ws])

  const toggleLlmDump = async () => {
    if (llmDumpBusy || llmDumpOn === null || typeof ws?.rpc !== 'function') return
    setLlmDumpBusy(true)
    try {
      const r = await ws.rpc<{ enabled?: boolean }>('llm_dump_reqs', { enabled: !llmDumpOn })
      setLlmDumpOn(Boolean(r?.enabled))
    } catch {
      // keep previous state on RPC error
    } finally {
      setLlmDumpBusy(false)
    }
  }

  const llmDumpActive = llmDumpOn === true
  const recActive = recording || count > 0

  return (
    <TooltipProvider delayDuration={180}>
      <div className="flex shrink-0 items-center gap-1.5">
        {/* Conditional active status badges — hidden when both are off */}
        {recActive && (
          <Tooltip>
            <TooltipTrigger asChild>
              <button
                type="button"
                data-testid="topbar-rec-badge"
                onClick={stop}
                aria-label={t('panel.debugRecStop')}
                className="flex h-6 cursor-pointer items-center gap-1 rounded-full bg-rose-500/12 px-2 font-mono text-[10.5px] font-medium text-rose-500 transition-colors hover:bg-rose-500/20"
              >
                <span className="size-1.5 animate-pulse rounded-full bg-rose-500" />
                <span>{count > 0 ? `REC · ${count}` : 'REC'}</span>
              </button>
            </TooltipTrigger>
            <TooltipContent side="bottom" sideOffset={6}>
              {t('panel.debugRecStop')}
            </TooltipContent>
          </Tooltip>
        )}

        {llmDumpActive && (
          <Tooltip>
            <TooltipTrigger asChild>
              <button
                type="button"
                data-testid="topbar-dump-badge"
                disabled={llmDumpBusy}
                onClick={() => void toggleLlmDump()}
                aria-label={t('panel.debugDumpLlm')}
                className="flex h-6 cursor-pointer items-center gap-1 rounded-full bg-amber-500/14 px-2 font-mono text-[10.5px] font-medium text-amber-600 transition-colors hover:bg-amber-500/22 dark:text-amber-400"
              >
                <span className="size-1.5 rounded-full bg-amber-500" />
                <span>DUMP ON</span>
              </button>
            </TooltipTrigger>
            <TooltipContent side="bottom" sideOffset={6}>
              {t('panel.debugDumpLlm')}
            </TooltipContent>
          </Tooltip>
        )}

        {/* Compact topbar developer overflow menu */}
        <Popover open={menuOpen} onOpenChange={setMenuOpen}>
          <Tooltip>
            <TooltipTrigger asChild>
              <PopoverTrigger asChild>
                <button
                  type="button"
                  data-testid="topbar-more-menu"
                  aria-label={t('panel.debugOverflowMenu')}
                  className={cn(
                    'flex size-7 shrink-0 cursor-pointer items-center justify-center rounded-lg text-text-secondary transition-colors hover:bg-bg-tertiary/70 hover:text-text-primary active:scale-95 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-app-accent/50',
                    menuOpen && 'bg-bg-tertiary/80 text-text-primary',
                  )}
                >
                  <MoreHorizontal className="size-3.5" />
                </button>
              </PopoverTrigger>
            </TooltipTrigger>
            <TooltipContent side="bottom" sideOffset={6}>
              {t('panel.debugOverflowMenu')}
            </TooltipContent>
          </Tooltip>

          <PopoverContent
            align="end"
            sideOffset={6}
            className="w-52 rounded-[14px] border border-border-strong/85 bg-bg-elevated/96 p-1.5 text-text-primary shadow-[var(--shadow-elevated)] backdrop-blur-2xl"
          >
            <div className="px-2 py-1 text-[10px] font-semibold tracking-wider text-text-muted uppercase">
              {t('panel.debugOverflowTitle')}
            </div>
            <button
              type="button"
              data-testid="debug-menu-rec"
              onClick={() => {
                if (recActive) stop()
                else start()
                setMenuOpen(false)
              }}
              className={cn(
                'flex w-full cursor-pointer items-center justify-between rounded-lg px-2 py-1.5 text-left text-[12px] transition-colors hover:bg-text-primary/[0.06]',
                recActive ? 'font-medium text-rose-500' : 'text-text-secondary',
              )}
            >
              <span className="flex items-center gap-2">
                <Radio className="size-3.5" />
                <span>{recActive ? `STOP (${count})` : 'REC'}</span>
              </span>
              <span className={cn('size-1.5 rounded-full', recActive ? 'animate-pulse bg-rose-500' : 'bg-transparent')} />
            </button>

            <button
              type="button"
              data-testid="debug-menu-dump-llm"
              disabled={llmDumpBusy || llmDumpOn === null}
              onClick={() => {
                void toggleLlmDump()
                setMenuOpen(false)
              }}
              className={cn(
                'flex w-full cursor-pointer items-center justify-between rounded-lg px-2 py-1.5 text-left text-[12px] transition-colors hover:bg-text-primary/[0.06] disabled:opacity-50',
                llmDumpActive ? 'font-medium text-amber-600 dark:text-amber-400' : 'text-text-secondary',
              )}
            >
              <span className="flex items-center gap-2">
                {llmDumpBusy ? <Loader2 className="size-3.5 animate-spin" /> : <FileDown className="size-3.5" />}
                <span>{llmDumpActive ? 'DUMP ON' : 'DUMP LLM'}</span>
              </span>
              <span className={cn('size-1.5 rounded-full', llmDumpActive ? 'bg-amber-500' : 'bg-transparent')} />
            </button>
          </PopoverContent>
        </Popover>
      </div>
    </TooltipProvider>
  )
}
