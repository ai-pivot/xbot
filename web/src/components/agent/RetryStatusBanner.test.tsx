import { act, fireEvent, render, screen } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { RetryStatusBanner } from './RetryStatusBanner'
import { SystemEventCard } from './SystemEventCard'
import { normalizeNotificationEnvelope, isHiddenNotificationEnvelope } from './normalize'
import { reduce } from '@/chat/reduce'
import { initialChatState, EMPTY_LIVE, iterNum, turnID, eventSeq, type ChatState } from '@/chat/types'
import { liveProgressFromState } from '@/chat/integrate'
import { normalizeEvent } from '@/chat/normalize'

describe('RetryStatusBanner', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-12-25T20:00:00.000Z'))
  })

  afterEach(() => {
    vi.useRealTimers()
  })

  it('displays attempt count, reason, live countdown, and transitions to retrying when countdown reaches 0', () => {
    const now = Date.now()
    render(
      <RetryStatusBanner
        retry={{
          attempt: 2,
          maxAttempts: 5,
          reason: '429 触发限流',
          error: 'HTTP 429 Too Many Requests: Retry-After: 4',
          delayMs: 4000,
          retryAtMs: now + 4000,
        }}
      />,
    )

    expect(screen.getByText('API 重试 2/5')).toBeTruthy()
    expect(screen.getByText('429 触发限流')).toBeTruthy()
    expect(screen.getByTestId('retry-countdown').textContent).toContain('4.0s 后重试')

    act(() => {
      vi.advanceTimersByTime(1600)
    })
    expect(screen.getByTestId('retry-countdown').textContent).toContain('2.4s 后重试')

    act(() => {
      vi.advanceTimersByTime(3000)
    })
    expect(screen.getByTestId('retry-countdown').textContent).toContain('正在发起重试…')

    // Click to expand raw error detail
    fireEvent.click(screen.getByText('API 重试 2/5'))
    expect(screen.getByText(/HTTP 429 Too Many Requests/)).toBeTruthy()
  })
})

describe('Hidden system_reminder / dynamic_context envelopes & new SystemEventCard kinds', () => {
  it('hides system_reminder and dynamic_context notifications completely (renders null)', () => {
    const remEnv = normalizeNotificationEnvelope({
      schema: 'xbot.notification/v1',
      hidden: true,
      items: [{ kind: 'system_reminder', title: '系统提醒' }],
    })
    expect(remEnv).toBeDefined()
    expect(isHiddenNotificationEnvelope(remEnv)).toBe(true)

    const { container } = render(<SystemEventCard envelope={remEnv} />)
    expect(container.firstChild).toBeNull()

    // Even if hidden flag is omitted, system_reminder kind alone is treated as hidden.
    const implicitRem = normalizeNotificationEnvelope({
      schema: 'xbot.notification/v1',
      items: [{ kind: 'dynamic_context', message: '/tmp/work' }],
    })
    expect(isHiddenNotificationEnvelope(implicitRem)).toBe(true)
    const { container: c2 } = render(<SystemEventCard envelope={implicitRem} />)
    expect(c2.firstChild).toBeNull()
  })

  it('drops hidden notification_injected events in chat/normalize', () => {
    const evs = normalizeEvent({
      type: 'progress_structured',
      progress: {
        phase: 'notification_injected',
        turn_id: 1,
        iteration: 1,
        notification_injected: {
          iteration: 1,
          notification: {
            schema: 'xbot.notification/v1',
            hidden: true,
            items: [{ kind: 'system_reminder' }],
          },
        },
      },
    }, 'chat-1')
    expect(evs).toBeNull()
  })

  it('renders llm_error, truncated, and auto_retry as flagship SystemEventCards', () => {
    const { rerender } = render(
      <SystemEventCard
        envelope={{
          schema: 'xbot.notification/v1',
          items: [{ kind: 'llm_error', title: 'LLM 请求失败', message: 'HTTP 502', error: 'upstream 502 bad gateway' }],
        }}
      />,
    )
    expect(screen.getByText('LLM 请求失败')).toBeTruthy()
    expect(screen.getByText('HTTP 502')).toBeTruthy()

    rerender(
      <SystemEventCard
        envelope={{
          schema: 'xbot.notification/v1',
          items: [{ kind: 'auto_retry', title: '输出触顶，自动续跑（第 1/2 次）', message: 'continue' }],
        }}
      />,
    )
    expect(screen.getByText('输出触顶，自动续跑（第 1/2 次）')).toBeTruthy()

    rerender(
      <SystemEventCard
        envelope={{
          schema: 'xbot.notification/v1',
          items: [{ kind: 'truncated', title: '输出达到长度上限', message: 'max_output_tokens reached' }],
        }}
      />,
    )
    expect(screen.getByText('输出达到长度上限')).toBeTruthy()
  })

  it('propagates live retry status through reduce() and clears it when stream tokens arrive', () => {
    const tid = turnID(1)
    let state: ChatState = {
      ...initialChatState('chat-1'),
      activeTurn: tid,
      turns: new Map([[tid, { id: tid, user: null, phase: { kind: 'live' as const, data: EMPTY_LIVE }, requestID: null }]]),
    }
    const retryEvents = normalizeEvent({
      type: 'progress_structured',
      progress: {
        turn_id: 1,
        iteration: 1,
        seq: 10,
        phase: 'retrying',
        retry: {
          attempt: 1,
          max_attempts: 5,
          reason: '连接超时',
          delay_ms: 2000,
          retry_at_ms: 1798200002000,
        },
      },
    }, 'chat-1')
    expect(retryEvents).not.toBeNull()
    for (const ev of retryEvents!) {
      state = reduce(state, ev)
    }
    const live1 = liveProgressFromState(state)
    expect(live1.phase).toBe('retrying')
    expect(live1.retry?.attempt).toBe(1)
    expect(live1.retry?.maxAttempts).toBe(5)
    expect(live1.retry?.reason).toBe('连接超时')

    // Stream token arrives -> retry banner clears immediately and phase returns to thinking
    state = reduce(state, {
      type: 'stream',
      turnID: tid,
      seq: eventSeq(11),
      iteration: iterNum(1),
      content: 'recovered',
      contentDelta: undefined,
      reasoning: undefined,
      reasoningDelta: undefined,
      genui: undefined,
      streamingTools: undefined,
      streamStats: undefined,
    })
    const live2 = liveProgressFromState(state)
    expect(live2.retry).toBeNull()
    expect(live2.phase).toBe('thinking')
  })
})
