/**
 * useTypewriter — 60fps continuous exponential-glide typewriter hook.
 *
 * Algorithm:
 *   - Driven by a single shared requestAnimationFrame loop (60/120Hz) so all
 *     live instances (content + reasoning) batch into one React render per frame.
 *   - Continuous exponential decay: over dt seconds, advances by
 *       gap * (1 - exp(-DECAY_PER_SEC * dt))
 *     with DECAY_PER_SEC ≈ 8.1/s (equivalent to ~gap/3 per 50ms macroscopically,
 *     but spread smoothly across every 16.6ms display frame — zero 50ms sawtooth).
 *   - Fractional accumulator (`carry`) with a gentle minimum glide speed ensures
 *     small gaps and CJK text advance smoothly without ever dropping to 10fps
 *     or stalling between characters.
 */
import { useEffect, useLayoutEffect, useRef, useState } from 'react'

/** CJK range check — used only for gentle pace scaling (never frame skipping). */
function isCJK(r: number): boolean {
  return (
    (r >= 0x1100 && r <= 0x11ff) || // Hangul Jamo
    (r >= 0x2e80 && r <= 0x9fff) || // CJK radicals + Han
    (r >= 0xa000 && r <= 0xa4ff) || // Yi
    (r >= 0xac00 && r <= 0xd7af) || // Hangul syllables
    (r >= 0xf900 && r <= 0xfaff) || // CJK compatibility ideographs
    (r >= 0xff00 && r <= 0xffef)    // CJK compatibility forms
  )
}

// Continuous exponential decay rate: tightly tracks fast SSE streams (~8-15 char
// buffer behind live frontier) so turn completion never dumps a huge backlog.
const DECAY_PER_SEC = 13.5
// Smooth minimum glide speed (chars/sec) so short tails flow like liquid ink
const MIN_GLIDE_CHARS_PER_SEC = 48
const CJK_PACE_FACTOR = 0.85
const MAX_DT_SEC = 0.05

// ── Shared rAF driver: all useTypewriter instances tick on the SAME frame ──
const subscribers = new Set<(dtSec: number) => void>()
let rafId: number | null = null
let lastFrameMs = 0

function scheduleFrame() {
  if (rafId !== null) return
  lastFrameMs = performance.now()
  const step = (now: number) => {
    rafId = null
    if (subscribers.size === 0) return
    const rawDt = Math.max(0.004, (now - lastFrameMs) / 1000)
    lastFrameMs = now
    const dtSec = Math.min(rawDt, MAX_DT_SEC)
    for (const fn of subscribers) {
      try {
        fn(dtSec)
      } catch (err) {
        console.error('typewriter frame failed', err)
      }
    }
    if (subscribers.size > 0) {
      rafId = window.requestAnimationFrame(step)
    }
  }
  rafId = window.requestAnimationFrame(step)
}

function subscribe(fn: (dtSec: number) => void): () => void {
  subscribers.add(fn)
  scheduleFrame()
  return () => {
    subscribers.delete(fn)
    if (subscribers.size === 0 && rafId !== null) {
      window.cancelAnimationFrame(rafId)
      rafId = null
    }
  }
}

export interface TypewriterState {
  /** Number of visible Unicode code points. The rendered Markdown DOM is clipped to this count. */
  visibleChars: number
  /** True when the typewriter hasn't caught up to the full text. */
  isTyping: boolean
}

export function useTypewriter(fullText: string): TypewriterState {
  const [state, setState] = useState<{ visibleChars: number; isTyping: boolean }>({
    visibleChars: 0,
    isTyping: false,
  })
  const visibleRef = useRef(0)
  const carryRef = useRef(0)
  const fullTextRef = useRef('')

  // Cache the runes array — only rebuild when fullText changes.
  const runesRef = useRef<string[]>([])
  const runesTextRef = useRef('')

  fullTextRef.current = fullText

  // ── Reset on empty / shrink (new turn) ──
  useLayoutEffect(() => {
    if (!fullText) {
      runesRef.current = []
      runesTextRef.current = ''
      carryRef.current = 0
      if (visibleRef.current !== 0) {
        visibleRef.current = 0
        setState({ visibleChars: 0, isTyping: false })
      }
      return
    }
    if (runesTextRef.current !== fullText) {
      runesRef.current = Array.from(fullText)
      runesTextRef.current = fullText
    }
    if (runesRef.current.length < visibleRef.current) {
      visibleRef.current = 0
      carryRef.current = 0
      setState({ visibleChars: 0, isTyping: false })
    }
  }, [fullText])

  // Subscribe to the shared 60fps rAF loop ONLY while there is unrevealed backlog.
  // Once caught up (or when fullText is empty, e.g. during tool-arg generation or
  // shell execution), immediately unsubscribe so zero idle rAF callbacks burn the
  // main thread while the user scrolls a sibling split pane.
  useEffect(() => {
    if (!fullText) return
    if (runesTextRef.current !== fullText) {
      runesRef.current = Array.from(fullText)
      runesTextRef.current = fullText
    }
    if (visibleRef.current >= runesRef.current.length) return

    let active = true
    let unsub: (() => void) | null = null
    const tick = (dtSec: number) => {
      if (!active) return
      const text = fullTextRef.current
      if (!text) {
        active = false
        unsub?.()
        unsub = null
        return
      }
      if (runesTextRef.current !== text) {
        runesRef.current = Array.from(text)
        runesTextRef.current = text
      }
      const runes = runesRef.current
      const visible = visibleRef.current
      const gap = runes.length - visible
      if (gap <= 0) {
        carryRef.current = 0
        setState((prev) => (prev.isTyping ? { visibleChars: runes.length, isTyping: false } : prev))
        active = false
        unsub?.()
        unsub = null
        return
      }

      const nextIsCJK = visible < runes.length && isCJK(runes[visible].codePointAt(0) ?? 0)
      const expStep = gap * (1 - Math.exp(-DECAY_PER_SEC * dtSec))
      const glideStep = MIN_GLIDE_CHARS_PER_SEC * dtSec * (nextIsCJK ? CJK_PACE_FACTOR : 1)
      const rawStep = Math.max(expStep, glideStep)

      carryRef.current += rawStep
      const advance = Math.floor(carryRef.current)
      if (advance <= 0) return

      carryRef.current -= advance
      const newVisible = Math.min(visible + advance, runes.length)
      if (newVisible !== visible) {
        visibleRef.current = newVisible
        const stillTyping = newVisible < runes.length
        setState({
          visibleChars: newVisible,
          isTyping: stillTyping,
        })
        if (!stillTyping) {
          active = false
          unsub?.()
          unsub = null
        }
      }
    }

    unsub = subscribe(tick)
    return () => {
      active = false
      unsub?.()
      unsub = null
    }
  }, [fullText])

  return state
}
