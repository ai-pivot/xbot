/**
 * RollingNumber — compact mechanical-odometer rolling counter for live metrics
 * (e.g., streaming tool argument character count).
 *
 * Design notes:
 *  - Right-aligned digit slots (`pos = len - 1 - i`) so growing from 99 → 100
 *    keeps existing ones/tens columns in place while sliding in the new
 *    hundreds digit cleanly.
 *  - Uses `data-prev` + CSS `::before` pseudo-element for the outgoing digit
 *    instead of mounting all 0–9 reels in the DOM. That keeps `textContent`
 *    100% exact (`"142"`, never `"0123456789"`), avoids copy-paste/SR noise,
 *    and renders only 1 DOM node per digit.
 *  - Leading + trailing throttle (default 110ms) coalesces ultra-fast SSE bursts
 *    so each 165ms roll animation visibly completes rather than resetting on
 *    every 20ms chunk.
 */
import { memo, useEffect, useRef, useState } from 'react'

import { cn } from '@/lib/utils'

interface DigitSlot {
  /** Position from right (0 = ones, 1 = tens, ...). */
  pos: number
  curr: string
  prev: string | null
  /** Monotonic per-slot animation epoch; bumps only when this digit changes. */
  epoch: number
  direction: 'up' | 'down'
}

interface RollingState {
  value: number
  slots: DigitSlot[]
}

function normalizeValue(value: number): number {
  if (!Number.isFinite(value)) return 0
  return Math.max(0, Math.floor(value))
}

function makeInitialState(value: number): RollingState {
  const str = String(value)
  const slots: DigitSlot[] = []
  for (let i = 0; i < str.length; i++) {
    slots.push({
      pos: str.length - 1 - i,
      curr: str[i],
      prev: '',
      epoch: 1,
      direction: 'up',
    })
  }
  return { value, slots }
}

function stepRollingState(state: RollingState, nextValue: number): RollingState {
  if (nextValue === state.value) return state
  const direction: 'up' | 'down' = nextValue > state.value ? 'up' : 'down'
  const prevByPos = new Map<number, DigitSlot>()
  for (const s of state.slots) prevByPos.set(s.pos, s)

  const str = String(nextValue)
  const slots: DigitSlot[] = []
  for (let i = 0; i < str.length; i++) {
    const pos = str.length - 1 - i
    const curr = str[i]
    const old = prevByPos.get(pos)
    if (!old) {
      slots.push({ pos, curr, prev: '', epoch: 1, direction })
    } else if (old.curr === curr) {
      slots.push(old)
    } else {
      slots.push({ pos, curr, prev: old.curr, epoch: old.epoch + 1, direction })
    }
  }
  return { value: nextValue, slots }
}

export interface RollingNumberProps {
  /** Non-negative integer value to display with vertical digit rolling. */
  value: number
  /**
   * Minimum interval (ms) between visual roll steps (leading + trailing).
   * Set to 0 to roll on every prop update immediately. Default 110ms.
   */
  throttleMs?: number
  className?: string
}

export const RollingNumber = memo(function RollingNumber({
  value,
  throttleMs = 110,
  className,
}: RollingNumberProps) {
  const target = normalizeValue(value)
  const [state, setState] = useState<RollingState>(() => makeInitialState(target))
  const lastCommitAtRef = useRef<number>(-Infinity)
  const pendingRef = useRef<number>(target)
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null)

  useEffect(() => {
    pendingRef.current = target
    const clearTimer = () => {
      if (timerRef.current !== null) {
        clearTimeout(timerRef.current)
        timerRef.current = null
      }
    }

    if (throttleMs <= 0) {
      clearTimer()
      lastCommitAtRef.current = performance.now()
      setState((prev) => stepRollingState(prev, target))
      return
    }

    const now = performance.now()
    const elapsed = now - lastCommitAtRef.current
    if (elapsed >= throttleMs) {
      clearTimer()
      lastCommitAtRef.current = now
      setState((prev) => stepRollingState(prev, target))
      return
    }

    if (timerRef.current === null) {
      timerRef.current = setTimeout(() => {
        timerRef.current = null
        lastCommitAtRef.current = performance.now()
        setState((prev) => stepRollingState(prev, pendingRef.current))
      }, Math.max(0, throttleMs - elapsed))
    }
  }, [target, throttleMs])

  useEffect(() => {
    return () => {
      if (timerRef.current !== null) {
        clearTimeout(timerRef.current)
        timerRef.current = null
      }
    }
  }, [])

  return (
    <span
      data-testid="rolling-number"
      data-value={state.value}
      className={cn('rolling-number', className)}
    >
      {state.slots.map((slot) => (
        <span key={slot.pos} data-slot-pos={slot.pos} className="rolling-number__slot">
          <span
            key={slot.epoch}
            data-prev={slot.prev ?? undefined}
            data-epoch={slot.epoch}
            className={
              slot.epoch > 0
                ? slot.direction === 'down'
                  ? 'rolling-number__digit rolling-number__digit--down'
                  : 'rolling-number__digit rolling-number__digit--up'
                : 'rolling-number__digit'
            }
          >
            {slot.curr}
          </span>
        </span>
      ))}
    </span>
  )
})
