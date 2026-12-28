/**
 * scrollActivity — lightweight shared external-scroll & UI-motion yield gate.
 *
 * 1. External scroll: when the user wheels/scrolls inside one Dockview pane
 *    (e.g. Monaco DiffPanel or FilePanel on the right), a sibling streaming
 *    AgentPanel on the left defers non-urgent stream commits so the main thread
 *    dedicates its 16.6ms frame budget to 60/120fps scrolling.
 * 2. UI motion: when the user opens/closes sidebars, drawers, popovers, dialogs,
 *    or any other structural CSS transition outside the streaming chat, active
 *    streaming AgentPanels yield the main thread for the transition window so
 *    animations never stutter against heavy Markdown/React streaming commits.
 *
 * Uses single passive capture listeners on `window`, mounted only while at
 * least one panel is subscribed. Zero DOM reads, zero layout impact.
 */

const IDLE_RELEASE_MS = 240
const DEFAULT_UI_MOTION_MS = 280

/** CSS properties whose transitions represent real visual motion (drawers,
 *  popovers, dialogs, accordions) rather than tiny button hover color fades. */
const MOTION_TRANSITION_PROPS = new Set([
  'transform',
  'opacity',
  'width',
  'height',
  'grid-template-rows',
  'max-height',
  'clip-path',
])

interface Subscriber {
  getOwnRoot: () => HTMLElement | null
  onChange: (externalScrolling: boolean) => void
  active: boolean
  timer: ReturnType<typeof setTimeout> | null
}

const subscribers = new Set<Subscriber>()
let listenersAttached = false

function isInsideRoot(target: EventTarget | null, root: HTMLElement | null): boolean {
  if (!root || !target) return false
  if (target === root) return true
  if (typeof Node !== 'undefined' && target instanceof Node) {
    return root.contains(target)
  }
  return false
}

function handleGlobalScrollEvent(ev: Event): void {
  const target = ev.target
  for (const sub of subscribers) {
    const root = sub.getOwnRoot()
    if (!root) continue
    // Ignore scrolls inside this panel's own subtree (user scrolling the chat itself)
    // or non-element targets like `document`/`window` unless clearly outside.
    if (isInsideRoot(target, root)) {
      if (sub.active) {
        sub.active = false
        if (sub.timer !== null) {
          clearTimeout(sub.timer)
          sub.timer = null
        }
        sub.onChange(false)
      }
      continue
    }
    if (!sub.active) {
      sub.active = true
      sub.onChange(true)
    }
    if (sub.timer !== null) clearTimeout(sub.timer)
    sub.timer = setTimeout(() => {
      sub.timer = null
      if (sub.active) {
        sub.active = false
        sub.onChange(false)
      }
    }, IDLE_RELEASE_MS)
  }
}

function attachGlobalListeners(): void {
  if (listenersAttached || typeof window === 'undefined') return
  listenersAttached = true
  window.addEventListener('wheel', handleGlobalScrollEvent, { passive: true, capture: true })
  window.addEventListener('scroll', handleGlobalScrollEvent, { passive: true, capture: true })
  window.addEventListener('touchmove', handleGlobalScrollEvent, { passive: true, capture: true })
}

function detachGlobalListenersIfEmpty(): void {
  if (!listenersAttached || subscribers.size > 0 || typeof window === 'undefined') return
  listenersAttached = false
  window.removeEventListener('wheel', handleGlobalScrollEvent, { capture: true })
  window.removeEventListener('scroll', handleGlobalScrollEvent, { capture: true })
  window.removeEventListener('touchmove', handleGlobalScrollEvent, { capture: true })
}

/**
 * Subscribe to external scroll activity (wheel / scroll / touchmove occurring
 * outside `getOwnRoot()`). Fires `onChange(true)` immediately on the first
 * external scroll event and `onChange(false)` after 240ms of scroll stillness
 * (or immediately if the user scrolls inside `getOwnRoot()`).
 */
export function subscribeExternalScroll(
  getOwnRoot: () => HTMLElement | null,
  onChange: (externalScrolling: boolean) => void,
): () => void {
  const sub: Subscriber = {
    getOwnRoot,
    onChange,
    active: false,
    timer: null,
  }
  subscribers.add(sub)
  attachGlobalListeners()
  return () => {
    if (sub.timer !== null) {
      clearTimeout(sub.timer)
      sub.timer = null
    }
    subscribers.delete(sub)
    detachGlobalListenersIfEmpty()
  }
}

// ── Global UI Motion Yield Gate ─────────────────────────────────────────────
type MotionListener = (active: boolean) => void
const motionListeners = new Set<MotionListener>()
let motionActive = false
let motionReleaseTimer: ReturnType<typeof setTimeout> | null = null
let motionReleaseAt = 0
let motionListenerAttached = false

function setMotionActive(next: boolean): void {
  if (motionActive === next) return
  motionActive = next
  for (const fn of motionListeners) fn(next)
}

function handleGlobalTransitionRun(ev: Event): void {
  const prop = (ev as TransitionEvent).propertyName
  if (!prop || !MOTION_TRANSITION_PROPS.has(prop)) return
  const target = ev.target
  if (target instanceof Element && target.closest('[data-agent-stream-root]')) {
    return
  }
  notifyUIMotion(DEFAULT_UI_MOTION_MS)
}

function attachMotionListener(): void {
  if (motionListenerAttached || typeof window === 'undefined') return
  motionListenerAttached = true
  window.addEventListener('transitionrun', handleGlobalTransitionRun, { passive: true, capture: true })
}

function detachMotionListenerIfEmpty(): void {
  if (!motionListenerAttached || motionListeners.size > 0 || typeof window === 'undefined') return
  motionListenerAttached = false
  window.removeEventListener('transitionrun', handleGlobalTransitionRun, { capture: true })
}

/**
 * Signal that a UI animation (drawer slide, sidebar toggle, modal/popover open)
 * is running so busy streaming AgentPanels yield the main thread for `durationMs`.
 */
export function notifyUIMotion(durationMs = DEFAULT_UI_MOTION_MS): void {
  const clamped = Math.max(80, Math.min(800, durationMs))
  const targetUntil = Date.now() + clamped
  setMotionActive(true)
  if (motionReleaseTimer !== null && targetUntil <= motionReleaseAt) return
  if (motionReleaseTimer !== null) clearTimeout(motionReleaseTimer)
  motionReleaseAt = targetUntil
  motionReleaseTimer = setTimeout(() => {
    motionReleaseTimer = null
    motionReleaseAt = 0
    setMotionActive(false)
  }, clamped)
}

/**
 * Subscribe to global UI motion windows (explicit `notifyUIMotion` calls and
 * passive `transitionrun` events outside `[data-agent-stream-root]`).
 */
export function subscribeUIMotion(onChange: MotionListener): () => void {
  motionListeners.add(onChange)
  attachMotionListener()
  if (motionActive) onChange(true)
  return () => {
    motionListeners.delete(onChange)
    detachMotionListenerIfEmpty()
  }
}
