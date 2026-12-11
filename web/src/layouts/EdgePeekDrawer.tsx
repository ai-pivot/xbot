import { useCallback, useEffect, useRef, useState, type ReactNode } from 'react'
import { PanelLeftOpen } from 'lucide-react'

import { PanelDock } from '@/components/panel/PanelLayout'
import { SidebarMiniDock } from '@/components/panel/SidebarMiniDock'
import { AntigravityGlyph } from '@/components/brand/AntigravityGlyph'
import { useI18n } from '@/providers/i18n'
import { cn } from '@/lib/utils'

export interface EdgePeekDrawerProps {
  /** Preferred width matching the user's configured sidebar width. */
  width: number
  /** Callback to permanently expand the sidebar out of Zen Mode (⌘B). */
  onExpandSidebar: () => void
}

/**
 * EdgePeekDrawer — Zen Mode (⌘B) floating frosted glass sidebar drawer.
 *
 * Mounted ONLY when `sidebarCollapsed === true` so `<PanelDock />` always has
 * a single active owner in the tree. Uses pure compositor `translate3d` so
 * hovering the left 12px screen edge reveals the full Chrono-Stream & Mini-Dock
 * at 60fps with zero re-mount or network re-fetch.
 */
export function EdgePeekDrawer({
  width,
  onExpandSidebar,
}: EdgePeekDrawerProps): ReactNode {
  const { t } = useI18n()
  const [peeking, setPeeking] = useState(false)
  const [hasPeeked, setHasPeeked] = useState(false)
  const [popoverPinned, setPopoverPinned] = useState(false)
  const closeTimerRef = useRef<number | null>(null)

  const clearCloseTimer = useCallback(() => {
    if (closeTimerRef.current !== null) {
      window.clearTimeout(closeTimerRef.current)
      closeTimerRef.current = null
    }
  }, [])

  const openPeek = useCallback(() => {
    clearCloseTimer()
    setHasPeeked(true)
    setPeeking(true)
  }, [clearCloseTimer])

  const scheduleClosePeek = useCallback(() => {
    clearCloseTimer()
    closeTimerRef.current = window.setTimeout(() => {
      setPeeking(false)
      closeTimerRef.current = null
    }, 180)
  }, [clearCloseTimer])

  useEffect(() => () => clearCloseTimer(), [clearCloseTimer])

  useEffect(() => {
    if (!peeking && !popoverPinned) return
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !popoverPinned) {
        setPeeking(false)
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [peeking, popoverPinned])

  const isVisible = peeking || popoverPinned
  const drawerWidth = Math.max(256, Math.min(360, width))

  return (
    <>
      {/* Left 12px invisible hover sensor strip */}
      <div
        data-testid="edge-peek-trigger"
        aria-label={t('session.edgePeekHint')}
        onMouseEnter={openPeek}
        onMouseLeave={scheduleClosePeek}
        className="fixed inset-y-0 left-0 z-30 w-3"
      />

      {/* Floating glass drawer — compositor-only translate3d */}
      <aside
        data-testid="edge-peek-drawer"
        data-peek-open={isVisible ? 'true' : 'false'}
        onMouseEnter={openPeek}
        onMouseLeave={scheduleClosePeek}
        style={{
          width: drawerWidth,
          transform: isVisible
            ? 'translate3d(0, 0, 0)'
            : 'translate3d(calc(-100% - 20px), 0, 0)',
        }}
        className={cn(
          'fixed top-2.5 bottom-2.5 left-2.5 z-40 flex flex-col overflow-hidden rounded-2xl border border-border-strong/80 bg-bg-secondary shadow-[var(--shadow-elevated)] [contain:layout_style_paint] transition-transform duration-200 ease-[cubic-bezier(0.22,1,0.36,1)] will-change-transform',
          isVisible ? 'pointer-events-auto' : 'pointer-events-none',
        )}
      >
        <div className="flex h-9 shrink-0 items-center justify-between border-b border-border-subtle/70 px-3">
          <div className="flex items-center gap-2">
            <AntigravityGlyph size="sm" />
            <span className="font-mono text-[10px] font-medium tracking-[0.12em] text-text-muted uppercase">
              ZEN PEEK
            </span>
          </div>
          <button
            type="button"
            data-testid="edge-peek-pin-open"
            aria-label={t('session.zenModeToggle')}
            title={t('session.zenModeToggle')}
            onClick={onExpandSidebar}
            className="flex cursor-pointer items-center gap-1 rounded-lg border border-border-subtle bg-bg-secondary/70 px-2 py-1 text-[11px] text-text-secondary transition-spring hover:border-border-strong hover:bg-bg-tertiary hover:text-text-primary active:scale-95"
          >
            <PanelLeftOpen className="size-3.5 text-accent" />
            <kbd className="font-mono text-[9.5px] text-text-muted">⌘B</kbd>
          </button>
        </div>

        {hasPeeked && (
          <>
            <PanelDock />
            <SidebarMiniDock scope="peek" onPopoverOpenChange={setPopoverPinned} />
          </>
        )}
      </aside>
    </>
  )
}
