/**
 * MobileReviewSheet — Smooth animated, drag-to-dismiss bottom sheet for Turn
 * Review on mobile.
 *
 * - Slides up smoothly from bottom (`translate3d(0, 100%, 0)` → `0`) on open.
 * - Top drag handle & header support real 1:1 pointer/touch pull-down gesture:
 *   releasing past 90px or with a quick downward flick slides it shut;
 *   releasing above threshold springs back cleanly.
 * - Tapping the backdrop or `×` button slides down smoothly and dismisses in 1 tap.
 */
import { lazy, Suspense, useCallback, useEffect, useRef, useState } from 'react'
import { FileDiff, Loader2, X } from 'lucide-react'
import type { PanelProps } from '@/workspace/panels/types'

const ReviewPanel = lazy(() =>
  import('@/workspace/panels/ReviewPanel').then((m) => ({ default: m.ReviewPanel })),
)

export interface MobileReviewSheetProps {
  title: string
  turnLabel?: string
  channel?: string
  chatID?: string
  turnID?: number
  files: unknown[]
  totalAdded: number
  totalRemoved: number
  focusPath?: string
  revealNonce?: number
  closeLabel: string
  onClose: () => void
}

const DISMISS_DISTANCE_PX = 90
const DISMISS_VELOCITY_PX_PER_MS = 0.45
const CLOSE_ANIMATION_MS = 220

export function MobileReviewSheet({
  title,
  turnLabel,
  channel,
  chatID,
  turnID,
  files,
  totalAdded,
  totalRemoved,
  focusPath,
  revealNonce,
  closeLabel,
  onClose,
}: MobileReviewSheetProps) {
  const [entered, setEntered] = useState(false)
  const [closing, setClosing] = useState(false)
  const [dragY, setDragY] = useState(0)
  const [dragging, setDragging] = useState(false)

  const dragStartYRef = useRef(0)
  const dragStartTimeRef = useRef(0)
  const closeTimerRef = useRef<number | null>(null)

  // Trigger smooth slide-up on next paint frame after mount.
  useEffect(() => {
    const raf = requestAnimationFrame(() => setEntered(true))
    return () => {
      cancelAnimationFrame(raf)
      if (closeTimerRef.current !== null) window.clearTimeout(closeTimerRef.current)
    }
  }, [])

  const triggerClose = useCallback(() => {
    if (closing) return
    setClosing(true)
    setDragging(false)
    setDragY(0)
    closeTimerRef.current = window.setTimeout(() => {
      onClose()
    }, CLOSE_ANIMATION_MS)
  }, [closing, onClose])

  const handlePointerDown = useCallback((e: React.PointerEvent<HTMLDivElement>) => {
    // Don't hijack clicks on the close button itself.
    if ((e.target as HTMLElement).closest('button')) return
    e.currentTarget.setPointerCapture?.(e.pointerId)
    dragStartYRef.current = e.clientY
    dragStartTimeRef.current = performance.now()
    setDragging(true)
    setDragY(0)
  }, [])

  const handlePointerMove = useCallback(
    (e: React.PointerEvent<HTMLDivElement>) => {
      if (!dragging) return
      const delta = Math.max(0, e.clientY - dragStartYRef.current)
      setDragY(delta)
    },
    [dragging],
  )

  const finishDrag = useCallback(
    (e: React.PointerEvent<HTMLDivElement>) => {
      if (!dragging) return
      const delta = Math.max(0, e.clientY - dragStartYRef.current)
      const elapsed = Math.max(1, performance.now() - dragStartTimeRef.current)
      const velocity = delta / elapsed
      setDragging(false)
      if (delta >= DISMISS_DISTANCE_PX || velocity >= DISMISS_VELOCITY_PX_PER_MS) {
        triggerClose()
      } else {
        setDragY(0)
      }
    },
    [dragging, triggerClose],
  )

  const isVisible = entered && !closing
  const backdropOpacity = isVisible
    ? Math.max(0.08, 1 - dragY / 360)
    : 0
  const sheetTransform = !isVisible
    ? 'translate3d(0, 100%, 0)'
    : `translate3d(0, ${dragY}px, 0)`

  return (
    <div
      data-testid="mobile-review-sheet"
      className="fixed inset-0 z-50 flex flex-col justify-end"
    >
      <div
        data-testid="mobile-review-backdrop"
        onClick={triggerClose}
        style={{ opacity: backdropOpacity }}
        className={`absolute inset-0 bg-black/50 backdrop-blur-[2px] ${
          dragging ? '' : 'transition-opacity duration-220 ease-[cubic-bezier(0.22,1,0.36,1)]'
        }`}
      />
      <section
        role="dialog"
        aria-modal="true"
        aria-label="Review"
        style={{
          paddingBottom: 'var(--safe-area-bottom)',
          transform: sheetTransform,
        }}
        className={`relative z-10 flex h-[88dvh] w-full flex-col overflow-hidden rounded-t-2xl border-t border-border bg-bg-primary shadow-2xl will-change-transform ${
          dragging ? '' : 'transition-transform duration-240 ease-[cubic-bezier(0.22,1,0.36,1)]'
        }`}
      >
        {/* Interactive drag handle + compact header */}
        <div
          data-testid="mobile-review-drag-handle"
          onPointerDown={handlePointerDown}
          onPointerMove={handlePointerMove}
          onPointerUp={finishDrag}
          onPointerCancel={finishDrag}
          className="flex shrink-0 touch-none select-none flex-col border-b border-border/70 bg-bg-secondary/70 cursor-grab active:cursor-grabbing"
        >
          <div className="flex justify-center pt-2.5 pb-1.5">
            <span className="h-1 w-10 rounded-full bg-text-muted/40" />
          </div>
          <div className="flex items-center justify-between px-3 pb-2">
            <div className="flex items-center gap-1.5 text-sm font-medium text-text-primary">
              <FileDiff className="size-4 text-accent" />
              <span>Review</span>
            </div>
            <button
              type="button"
              data-testid="mobile-review-close"
              onClick={triggerClose}
              aria-label={closeLabel}
              className="inline-flex size-8 items-center justify-center rounded-full text-text-muted transition-colors active:bg-bg-tertiary hover:text-text-primary"
            >
              <X className="size-4" />
            </button>
          </div>
        </div>

        <div className="min-h-0 flex-1 overflow-hidden">
          <Suspense
            fallback={
              <div className="flex h-full items-center justify-center">
                <Loader2 className="size-6 animate-spin text-muted-foreground" />
              </div>
            }
          >
            <ReviewPanel
              params={{
                tabId: 'mobile-review',
                type: 'review',
                title,
                icon: 'file-diff',
                closable: true,
                active: true,
                reviewTurnLabel: turnLabel,
                reviewChannel: channel,
                reviewChatID: chatID,
                reviewTurnID: turnID,
                reviewFiles: files,
                reviewTotalAdded: totalAdded,
                reviewTotalRemoved: totalRemoved,
                reviewFocusPath: focusPath,
                revealNonce,
              }}
              api={{} as PanelProps['api']}
              containerApi={{} as PanelProps['containerApi']}
            />
          </Suspense>
        </div>
      </section>
    </div>
  )
}
