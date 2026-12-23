/**
 * scrollActivity — lightweight shared external-scroll detector for split-pane layouts.
 *
 * When the user wheels/scrolls inside one Dockview pane (e.g. Monaco DiffPanel
 * or FilePanel on the right) — even WITHOUT clicking to focus it — a sibling
 * streaming AgentPanel on the left can defer non-urgent stream commits so the
 * browser main thread dedicates its 16.6ms frame budget to 60/120fps scrolling.
 *
 * Uses a single passive capture listener on `window`, mounted only while at
 * least one panel is subscribed. Zero DOM reads, zero layout impact.
 */

const IDLE_RELEASE_MS = 240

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
