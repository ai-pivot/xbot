import { createElement, type ReactNode } from 'react'
import { act, renderHook } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { reduce } from './reduce'
import { commitViaFold, eventSeq, initialChatState, iterNum, turnID } from './types'
import { liveProgressFromState } from './integrate'
import type { Turn } from './types'
import type { SessionEvent, WebIteration } from '@/types/shared'

const { postAPIMock } = vi.hoisted(() => ({
  postAPIMock: vi.fn(),
}))

vi.mock('@/lib/api', () => ({
  postAPI: postAPIMock,
}))

import { SSEConnectionImpl } from '@/providers/sseConnection'
import { WSContext } from '@/providers/WSProvider'
import { clearWebCaches } from '@/lib/webCache'
import { SessionStoreProvider, useSessionStore } from '@/hooks/useSessionStore'
import type { WSConnection } from '@/types/ws'

class MockEventSource {
  static instances: MockEventSource[] = []
  url: string
  readyState = 0
  onopen: (() => void) | null = null
  onerror: (() => void) | null = null
  private listeners = new Map<string, Array<(e: MessageEvent<string>) => void>>()

  constructor(url: string) {
    this.url = url
    MockEventSource.instances.push(this)
  }

  addEventListener(type: string, cb: (e: MessageEvent<string>) => void) {
    const arr = this.listeners.get(type) ?? []
    arr.push(cb)
    this.listeners.set(type, arr)
  }

  open() {
    this.readyState = 1
    this.onopen?.()
  }

  fail() {
    this.onerror?.()
  }

  emit(type: string, payload: unknown) {
    const ev = { data: JSON.stringify(payload) } as MessageEvent<string>
    for (const cb of this.listeners.get(type) ?? []) cb(ev)
  }

  close() {
    this.readyState = 2
  }
}

describe('P0: Reconnect must NOT leave already-idle sessions stuck busy', () => {
  const origEventSource = globalThis.EventSource

  beforeEach(() => {
    MockEventSource.instances = []
    postAPIMock.mockReset()
    clearWebCaches()
    ;(globalThis as unknown as { EventSource: unknown }).EventSource = MockEventSource
  })

  afterEach(() => {
    vi.useRealTimers()
    ;(globalThis as unknown as { EventSource: unknown }).EventSource = origEventSource
  })

  it('SSE reconnect runs get_active_progress and dispatches agent-idle even when unrelated events or stale session(busy) arrive during grace window', async () => {
    vi.useFakeTimers()
    postAPIMock.mockImplementation(async (endpoint: string) => {
      if (endpoint === '/api/rpc') return null // Server says: NO active turn (idle!)
      return {}
    })

    const idleEvents: Array<{ chatID?: string; channel?: string }> = []
    const onIdle = (e: Event) => idleEvents.push((e as CustomEvent).detail)
    window.addEventListener('agent-idle', onIdle)

    const conn = new SSEConnectionImpl()
    try {
      conn.subscribe('chat-idle')
      const source = MockEventSource.instances[0]
      source.open()
      source.fail()
      // Reconnect opens
      source.open()

      // Unrelated global events + another chat's session event + stale replayed session(busy)
      // Previously ANY of these incremented eventsSinceOpen > 0 and suppressed restoreActiveProgress!
      source.emit('runner_status', { type: 'runner_status', status: 'online' })
      source.emit('session', { type: 'session', session: { channel: 'web', chat_id: 'other-chat', action: 'busy' } })
      source.emit('session', { type: 'session', session: { channel: 'web', chat_id: 'chat-idle', action: 'busy' } })

      await vi.advanceTimersByTimeAsync(1_100)

      expect(postAPIMock).toHaveBeenCalledWith('/api/rpc', {
        method: 'get_active_progress',
        params: { channel: 'web', chat_id: 'chat-idle', from_iteration: 0 },
      })
      expect(idleEvents).toContainEqual({ chatID: 'chat-idle', channel: 'web' })
    } finally {
      window.removeEventListener('agent-idle', onIdle)
      conn.dispose()
    }
  })

  it('useSessionStore automatically converges a stale/replayed busy intent to HTTP idle once the 15s trust window expires', async () => {
    vi.useFakeTimers()
    let sessionHandler: ((ev: SessionEvent) => void) | null = null
    const wsMock = {
      connected: true,
      chatID: 'chat-1',
      channel: 'web',
      send: vi.fn(),
      subscribe: vi.fn(),
      disconnect: vi.fn(),
      addSubscription: vi.fn(),
      removeSubscription: vi.fn(),
      rpc: vi.fn(),
      setLastSeq: vi.fn(),
      onMessage: vi.fn(() => () => {}),
      onSession: vi.fn((cb: (ev: SessionEvent) => void) => {
        sessionHandler = cb
        return () => {
          sessionHandler = null
        }
      }),
      onProgress: vi.fn(() => () => {}),
      onConnectionChange: vi.fn(() => () => {}),
    } as unknown as WSConnection

    // Server HTTP truth: chat-1 is ALREADY idle (running: false)
    postAPIMock.mockImplementation(async (endpoint: string) => {
      if (endpoint === '/api/sessions/list') {
        return {
          sessions: [
            {
              channel: 'web',
              chat_id: 'chat-1',
              label: 'Chat 1',
              status: 'idle',
              running: false,
            },
          ],
          has_more: false,
        }
      }
      return {}
    })

    const wrapper = ({ children }: { children: ReactNode }) =>
      createElement(
        WSContext.Provider,
        { value: wsMock },
        createElement(SessionStoreProvider, null, children),
      )

    const { result, unmount } = renderHook(() => useSessionStore(), { wrapper })
    try {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(50)
      })
      expect(result.current.sessions[0]?.running).toBe(false)

      // Stale/replayed session(busy) arrives right around reconnect
      act(() => {
        sessionHandler?.({ channel: 'web', chat_id: 'chat-1', action: 'busy' })
      })
      expect(result.current.sessions[0]?.running).toBe(true)

      // Immediate sessions-resync refresh runs inside the 15s trust window:
      // restart-race protection keeps running=true briefly, AND schedules
      // the one-shot convergence timer for right after 15s.
      act(() => {
        window.dispatchEvent(new CustomEvent('sessions-resync'))
      })
      await act(async () => {
        await vi.advanceTimersByTimeAsync(400)
      })
      expect(result.current.sessions[0]?.running).toBe(true)

      // Advance past the 15s trust window — WITHOUT any periodic poll or new SSE
      // events, the scheduled convergence refresh MUST run and converge to HTTP idle!
      await act(async () => {
        await vi.advanceTimersByTimeAsync(15_200)
      })
      expect(result.current.sessions[0]?.running).toBe(false)
      expect(result.current.sessions[0]?.status).toBe('idle')
    } finally {
      unmount()
    }
  })

  it('reduce: session_running(false) stops stale streaming even when s.sessionRunning was already false', () => {
    const T1 = turnID(1)
    let s = initialChatState('web:chat-1')
    expect(s.sessionRunning).toBe(false)

    // Replayed turn_started + stream arrives while sessionRunning is already false
    s = reduce(s, { type: 'turn_started', turnID: T1, requestID: null, trigger: 'user', content: null })
    s = reduce(s, {
      type: 'stream',
      turnID: T1,
      seq: eventSeq(2),
      iteration: iterNum(1),
      content: 'partial',
      reasoning: undefined,
      streamingTools: undefined,
      genui: undefined,
      streamStats: undefined,
    })
    expect(liveProgressFromState(s).streaming).toBe(true)

    // Reconciled session_running(false) MUST clear streaming=false (previously skipped because false === false!)
    s = reduce(s, { type: 'session_running', running: false })
    expect(liveProgressFromState(s).streaming).toBe(false)
  })

  it('reduce: history_replaced stops stale streaming and absorbs final DB content when DB finalized the turn with active=null and sessionRunning=false', () => {
    const T5 = turnID(5)
    const mkIter = (n: number, c: string): WebIteration => ({
      iteration: n,
      content: c,
      reasoning: '',
      tools: [],
      toolCount: 0,
    })

    let s = initialChatState('web:chat-1')
    s = reduce(s, { type: 'turn_started', turnID: T5, requestID: null, trigger: 'user', content: null })
    s = reduce(s, {
      type: 'iteration',
      turnID: T5,
      phase: 'tool_exec',
      iter: iterNum(2),
      seq: eventSeq(5),
      content: 'working...',
      reasoning: '',
      activeTools: [],
      completedTools: [],
      iterationsDelta: [mkIter(1, 'step 1'), mkIter(2, 'step 2')],
      todos: undefined,
      goal: undefined,
      subAgents: undefined,
      tokenUsage: undefined,
      streamStats: undefined,
    })
    expect(s.activeTurn).toBe(T5)
    expect(liveProgressFromState(s).streaming).toBe(true)

    // Turn finished while disconnected; reload returns committed T5 with final answer & active: null
    const dbTurn: Turn = {
      id: T5,
      user: null,
      phase: {
        kind: 'committed',
        payload: commitViaFold([mkIter(1, 'step 1'), mkIter(2, 'step 2'), mkIter(3, 'step 3')] as never, 'All done!'),
      },
      requestID: null,
    }
    s = reduce(s, {
      type: 'history_replaced',
      legacy: [],
      turns: [dbTurn],
      active: null,
      lastSeq: null,
      todos: [],
    })

    // Must stop streaming (so AgentPanel busy === false / IDLE) while preserving
    // live-wins union semantics & final DB reply text.
    expect(liveProgressFromState(s).streaming).toBe(false)
    const finalized = s.turns.get(T5)
    expect(finalized?.phase.kind).toBe('live')
    if (finalized?.phase.kind === 'live') {
      expect(finalized.phase.data.streaming).toBe(false)
      expect(finalized.phase.data.content).toBe('All done!')
      expect(finalized.phase.data.iterations.map((i) => i.iteration)).toEqual([1, 2, 3])
    }
  })
})
