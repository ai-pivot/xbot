import { describe, expect, it } from 'vitest'

import { normalizeEvent } from './normalize'
import { reduce } from './reduce'
import { deriveRows } from './derive'
import { rowsToChatMessages } from './integrate'
import { initialChatState } from './types'
import type { NotificationEnvelope } from '@/types/shared'

describe('Unified notification SSE pipeline', () => {
  it('propagates turn_started notification envelope and mid-turn notification_injected onto iteration', () => {
    const idleEnv: NotificationEnvelope = {
      schema: 'xbot.notification/v1',
      items: [{ kind: 'cron', id: 'c1', title: '定时任务', message: 'health check' }],
    }
    const midEnv: NotificationEnvelope = {
      schema: 'xbot.notification/v1',
      items: [
        {
          kind: 'bg_task',
          id: 'bg-1',
          title: '后台任务完成',
          task: 'go test ./...',
          status: 'done',
          exit_code: 0,
          elapsed_ms: 1500,
        },
      ],
    }

    let state = initialChatState('web-4')
    const startEvents = normalizeEvent(
      {
        type: 'progress_structured',
        chat_id: 'web:web-4',
        progress: {
          phase: 'turn_started',
          turn_id: 42,
          turn_start: {
            trigger: 'notification',
            content: '<task-notification type="cron" id="c1">health check</task-notification>',
            notification: idleEnv,
          },
        },
      },
      'web-4',
    )
    expect(startEvents).toHaveLength(1)
    for (const ev of startEvents ?? []) state = reduce(state, ev)

    const injectedEvents = normalizeEvent(
      {
        type: 'progress_structured',
        chat_id: 'web:web-4',
        progress: {
          phase: 'notification_injected',
          turn_id: 42,
          iteration: 1,
          seq: 5,
          notification_injected: {
            iteration: 1,
            notification: midEnv,
          },
        },
      },
      'web-4',
    )
    expect(injectedEvents).toHaveLength(1)
    for (const ev of injectedEvents ?? []) state = reduce(state, ev)

    // Duplicate replay of same notification_injected must be idempotent.
    for (const ev of injectedEvents ?? []) state = reduce(state, ev)

    const rows = deriveRows(state)
    const msgs = rowsToChatMessages(rows)
    expect(msgs).toHaveLength(2)
    expect(msgs[0].role).toBe('user')
    expect(msgs[0].isNotification).toBe(true)
    expect(msgs[0].notification?.items[0].kind).toBe('cron')

    expect(msgs[1].role).toBe('assistant')
    expect(msgs[1].iterations).toHaveLength(1)
    expect(msgs[1].iterations[0].notifications).toHaveLength(1)
    expect(msgs[1].iterations[0].notifications?.[0].items[0].id).toBe('bg-1')
  })
})
