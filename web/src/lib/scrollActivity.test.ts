import { afterEach, describe, expect, it, vi } from 'vitest'

import { ChatStore } from '@/chat/store'
import { iterNum, turnID } from '@/chat/types'
import { frameScheduler } from '@/lib/frameScheduler'
import { notifyUIMotion, subscribeExternalScroll, subscribeUIMotion } from './scrollActivity'

describe('subscribeExternalScroll', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  it('activates when wheel/scroll fires outside the panel root and releases after idle', () => {
    vi.useFakeTimers()
    const ownRoot = document.createElement('div')
    const ownChild = document.createElement('div')
    ownRoot.appendChild(ownChild)
    const siblingPane = document.createElement('div')
    document.body.append(ownRoot, siblingPane)

    const states: boolean[] = []
    const unsub = subscribeExternalScroll(() => ownRoot, (v) => states.push(v))

    try {
      // Scrolling inside own pane does NOT trigger external scroll
      ownChild.dispatchEvent(new Event('wheel', { bubbles: true }))
      expect(states).toEqual([])

      // Scrolling in sibling pane immediately triggers external scroll
      siblingPane.dispatchEvent(new Event('wheel', { bubbles: true }))
      expect(states).toEqual([true])

      // Repeated wheel events extend the window without duplicate true emissions
      vi.advanceTimersByTime(150)
      siblingPane.dispatchEvent(new Event('wheel', { bubbles: true }))
      expect(states).toEqual([true])

      // Still active 150ms after second wheel
      vi.advanceTimersByTime(150)
      expect(states).toEqual([true])

      // Releases after 240ms of stillness
      vi.advanceTimersByTime(100)
      expect(states).toEqual([true, false])

      // Scrolling back inside own pane releases immediately
      siblingPane.dispatchEvent(new Event('wheel', { bubbles: true }))
      expect(states).toEqual([true, false, true])
      ownChild.dispatchEvent(new Event('wheel', { bubbles: true }))
      expect(states).toEqual([true, false, true, false])
    } finally {
      unsub()
      ownRoot.remove()
      siblingPane.remove()
    }
  })
})

describe('ChatStore split-pane stream throttling', () => {
  afterEach(() => {
    frameScheduler.reset()
    vi.useRealTimers()
  })

  it('throttles pure stream notifications when streamThrottleMs > 0 while flushing structural events immediately', () => {
    vi.useFakeTimers()
    let now = 1000
    const perfSpy = vi.spyOn(performance, 'now').mockImplementation(() => now)

    const store = new ChatStore('chat-split')
    const listener = vi.fn()
    store.subscribe(listener)
    store.setStreamThrottleMs(200, 80)

    try {
      // Turn start is structural → flushes immediately on next rAF
      store.dispatch({ type: 'turn_started', turnID: turnID(1), requestID: null, trigger: 'user', content: null })
      frameScheduler.flushNow()
      expect(listener).toHaveBeenCalledTimes(1)

      // Burst of pure stream events within 200ms window is deferred
      now = 1030
      store.dispatch({
        type: 'stream',
        turnID: turnID(1),
        seq: null,
        iteration: iterNum(1),
        content: 'hello',
        reasoning: undefined,
        streamingTools: undefined,
        genui: undefined,
        streamStats: undefined,
      })
      frameScheduler.flushNow()
      expect(listener).toHaveBeenCalledTimes(1)

      now = 1080
      store.dispatch({
        type: 'stream',
        turnID: turnID(1),
        seq: null,
        iteration: iterNum(1),
        content: 'hello world',
        reasoning: undefined,
        streamingTools: undefined,
        genui: undefined,
        streamStats: undefined,
      })
      frameScheduler.flushNow()
      expect(listener).toHaveBeenCalledTimes(1)

      // Trailing timer fires after 200ms window → coalesces into 1 notification with latest content
      now = 1210
      vi.advanceTimersByTime(200)
      frameScheduler.flushNow()
      expect(listener).toHaveBeenCalledTimes(2)
      const turn = store.getSnapshot().turns.get(turnID(1))
      expect(turn?.phase.kind === 'live' ? turn.phase.data.content : '').toBe('hello world')

      // Structural phase_done flushes immediately even inside the throttle window
      now = 1220
      store.dispatch({
        type: 'phase_done',
        turnID: turnID(1),
        seq: null,
        finalIteration: null,
        todos: undefined,
      })
      frameScheduler.flushNow()
      expect(listener).toHaveBeenCalledTimes(3)
    } finally {
      store.dispose()
      perfSpy.mockRestore()
    }
  })

  it('flushes deferred stream state immediately when throttle is cleared (user stops scrolling)', () => {
    vi.useFakeTimers()
    let now = 1000
    const perfSpy = vi.spyOn(performance, 'now').mockImplementation(() => now)

    const store = new ChatStore('chat-resume')
    const listener = vi.fn()
    store.subscribe(listener)
    store.setStreamThrottleMs(240, 80)

    try {
      store.dispatch({ type: 'turn_started', turnID: turnID(1), requestID: null, trigger: 'user', content: null })
      frameScheduler.flushNow()
      expect(listener).toHaveBeenCalledTimes(1)

      now = 1050
      store.dispatch({
        type: 'stream',
        turnID: turnID(1),
        seq: null,
        iteration: iterNum(1),
        content: 'caught up',
        reasoning: undefined,
        streamingTools: undefined,
        genui: undefined,
        streamStats: undefined,
      })
      frameScheduler.flushNow()
      expect(listener).toHaveBeenCalledTimes(1)

      // Clearing throttle immediately schedules flush
      now = 1060
      store.setStreamThrottleMs(0, 80)
      frameScheduler.flushNow()
      expect(listener).toHaveBeenCalledTimes(2)
    } finally {
      store.dispose()
      perfSpy.mockRestore()
    }
  })
})

describe('subscribeUIMotion / notifyUIMotion', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  it('activates on explicit notifyUIMotion and external transitionrun, ignores agent-internal transitions, and releases cleanly', () => {
    vi.useFakeTimers()
    const states: boolean[] = []
    const unsub = subscribeUIMotion((active) => states.push(active))

    const agentRoot = document.createElement('div')
    agentRoot.setAttribute('data-agent-stream-root', '')
    const agentChild = document.createElement('div')
    agentRoot.appendChild(agentChild)
    const externalDrawer = document.createElement('aside')
    document.body.append(agentRoot, externalDrawer)

    try {
      // Explicit UI motion signal activates synchronously and releases after window
      notifyUIMotion(250)
      expect(states).toEqual([true])
      vi.advanceTimersByTime(250)
      expect(states).toEqual([true, false])

      // Transition inside agent stream root does NOT self-throttle
      const innerEv = new Event('transitionrun', { bubbles: true })
      Object.defineProperty(innerEv, 'propertyName', { value: 'transform' })
      agentChild.dispatchEvent(innerEv)
      expect(states).toEqual([true, false])

      // Trivial color hover transition outside agent does NOT throttle
      const colorEv = new Event('transitionrun', { bubbles: true })
      Object.defineProperty(colorEv, 'propertyName', { value: 'color' })
      externalDrawer.dispatchEvent(colorEv)
      expect(states).toEqual([true, false])

      // Structural transform transition on external drawer DOES activate yield gate
      const drawerEv = new Event('transitionrun', { bubbles: true })
      Object.defineProperty(drawerEv, 'propertyName', { value: 'transform' })
      externalDrawer.dispatchEvent(drawerEv)
      expect(states).toEqual([true, false, true])

      vi.advanceTimersByTime(300)
      expect(states).toEqual([true, false, true, false])
    } finally {
      unsub()
      agentRoot.remove()
      externalDrawer.remove()
    }
  })
})
