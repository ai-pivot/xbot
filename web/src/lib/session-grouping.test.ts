/**
 * Unit tests for Chrono-Stream grouping & sorting helpers.
 */
import { describe, expect, it } from 'vitest'
import {
  DEFAULT_SESSION_CATEGORY,
  SESSION_CATEGORIES,
  collapseKey,
  groupSessions,
  isSessionCategory,
  isSubAgentSession,
  parseAgentChatID,
  parseMonthBucketKey,
  sessionKey,
  sortSessions,
  type SessionGroup,
} from '@/lib/session-grouping'
import type { SessionInfo } from '@/types/shared'

function mk(p: Partial<SessionInfo> & { chatID: string }): SessionInfo {
  return {
    chatID: p.chatID,
    channel: p.channel ?? 'web',
    label: p.label ?? p.chatID,
    lastActive: p.lastActive ?? '2026-06-26T10:00:00Z',
    lastActiveNs: p.lastActiveNs,
    createdAt: p.createdAt,
    sortOrder: p.sortOrder,
    pinned: p.pinned,
    preview: p.preview ?? '',
    status: p.status ?? 'idle',
    isCurrent: p.isCurrent ?? false,
    type: p.type,
    running: p.running,
    parentChatID: p.parentChatID,
    parentChannel: p.parentChannel,
    children: p.children,
  }
}

describe('sortSessions', () => {
  it('puts starred/pinned first, then sorts by lastActive DESC (newest active first)', () => {
    const sessions = [
      mk({ chatID: 'older-starred', lastActive: '2026-06-26T08:00:00Z' }),
      mk({ chatID: 'newest', lastActive: '2026-06-26T11:00:00Z' }),
      mk({ chatID: 'oldest', lastActive: '2026-06-26T07:00:00Z' }),
      mk({ chatID: 'server-pinned', lastActive: '2026-06-26T06:00:00Z', pinned: true }),
    ]
    const sorted = sortSessions(sessions, [sessionKey(sessions[0])])
    expect(sorted.map((s) => s.chatID)).toEqual([
      'older-starred',
      'server-pinned',
      'newest',
      'oldest',
    ])
  })

  it('sorts purely by lastActive descending when unpinned and unstarred', () => {
    const sessions = [
      mk({ chatID: 'a', lastActive: '2026-06-01T00:00:00Z', createdAt: '2026-06-05T00:00:00Z' }),
      mk({ chatID: 'b', lastActive: '2026-06-10T00:00:00Z', createdAt: '2026-05-01T00:00:00Z' }),
      mk({ chatID: 'c', lastActive: '2026-05-30T00:00:00Z', createdAt: '2026-06-09T00:00:00Z' }),
    ]
    const sorted = sortSessions(sessions, [])
    // An old session ('b') woken up recently MUST float to the top above newer-created idle sessions!
    expect(sorted.map((s) => s.chatID)).toEqual(['b', 'a', 'c'])
  })

  it('sortOrder (custom) takes priority over lastActive', () => {
    const sessions = [
      mk({ chatID: 'a', lastActive: '2026-06-10T00:00:00Z', sortOrder: 3 }),
      mk({ chatID: 'b', lastActive: '2026-06-01T00:00:00Z', sortOrder: 1 }),
      mk({ chatID: 'c', lastActive: '2026-06-05T00:00:00Z', sortOrder: 2 }),
    ]
    const sorted = sortSessions(sessions, [])
    expect(sorted.map((s) => s.chatID)).toEqual(['b', 'c', 'a'])
  })

  it('sortOrder=0 (unset) falls back to lastActive descending', () => {
    const sessions = [
      mk({ chatID: 'a', lastActive: '2026-06-02T00:00:00Z', sortOrder: 0 }),
      mk({ chatID: 'b', lastActive: '2026-06-09T00:00:00Z', sortOrder: 0 }),
      mk({ chatID: 'c', lastActive: '2026-06-01T00:00:00Z', sortOrder: 2 }),
    ]
    const sorted = sortSessions(sessions, [])
    expect(sorted.map((s) => s.chatID)).toEqual(['c', 'b', 'a'])
  })
})

describe('groupSessions (Chrono-Stream)', () => {
  it('orders Chrono-Stream horizons live → pinned → today → yesterday → last7d → last30d → month:YYYY-MM desc', () => {
    const now = new Date('2026-12-06T15:00:00Z')
    const startOfToday = new Date(now)
    startOfToday.setHours(0, 0, 0, 0)

    const sessions = [
      mk({ chatID: 'sep', lastActive: '2026-09-15T10:00:00Z' }),
      mk({ chatID: 'oct', lastActive: '2026-10-20T10:00:00Z' }),
      mk({ chatID: 'd20', lastActive: new Date(startOfToday.getTime() - 20 * 86_400_000).toISOString() }),
      mk({ chatID: 'd4', lastActive: new Date(startOfToday.getTime() - 4 * 86_400_000).toISOString() }),
      mk({ chatID: 'yest', lastActive: new Date(startOfToday.getTime() - 12 * 3_600_000).toISOString() }),
      mk({ chatID: 'tod', lastActive: new Date(startOfToday.getTime() + 60_000).toISOString() }),
      mk({ chatID: 'pin1', lastActive: '2026-08-01T00:00:00Z', pinned: true }),
      mk({ chatID: 'run1', lastActive: '2026-07-01T00:00:00Z', status: 'running', running: true }),
    ]

    const groups = groupSessions(sessions, 'time', [], now) as SessionGroup[]
    expect(groups.map((g) => g.key)).toEqual([
      'live',
      'pinned',
      'today',
      'yesterday',
      'last7d',
      'last30d',
      'month:2026-10',
      'month:2026-09',
    ])
    expect(parseMonthBucketKey('month:2026-10')).toEqual({ year: '2026', month: '10' })
    expect(parseMonthBucketKey('today')).toBeNull()
  })

  it("'status' groups in fixed order running→idle→error and skips empties", () => {
    const sessions = [
      mk({ chatID: 'a', status: 'idle' }),
      mk({ chatID: 'b', status: 'running' }),
      mk({ chatID: 'c', status: 'error' }),
    ]
    const groups = groupSessions(sessions, 'status', [])
    expect(groups.map((g) => g.key)).toEqual(['running', 'idle', 'error'])
  })

  it('starred items float to the top within status/path groups too', () => {
    const sessions = [
      mk({ chatID: 'a', lastActive: '2026-06-26T08:00:00Z', status: 'idle' }),
      mk({ chatID: 'b', lastActive: '2026-06-26T09:00:00Z', status: 'idle' }),
    ]
    const groups = groupSessions(sessions, 'status', [sessionKey(sessions[0])])
    expect(groups[0].sessions.map((s) => s.chatID)).toEqual(['a', 'b'])
  })

  it('sessionKey includes channel to distinguish matching chat IDs', () => {
    expect(sessionKey(mk({ chatID: 'same', channel: 'web' }))).toBe('web:same')
    expect(sessionKey(mk({ chatID: 'same', channel: 'cli' }))).toBe('cli:same')
  })

  it('filters SubAgent sessions out of main groups', () => {
    const sessions = [
      mk({ chatID: 'parent', channel: 'cli' }),
      mk({ chatID: 'agent-parent/review/1', channel: 'cli', type: 'agent', parentChatID: 'parent' }),
      mk({ chatID: 'cli:parent/review:1', channel: 'agent' }),
    ]
    expect(sessions.slice(1).every(isSubAgentSession)).toBe(true)
    expect(groupSessions(sessions, 'time', [])[0].sessions.map((s) => s.chatID)).toEqual(['parent'])
  })

  it('treats historical agent tenant rows as SubAgent sessions', () => {
    const historical = mk({
      chatID: 'cli:/repo:Agent-main/review:oneshot-1',
      channel: 'agent',
      type: 'agent',
      parentChatID: '/repo:Agent-main',
      parentChannel: 'cli',
    })
    expect(isSubAgentSession(historical)).toBe(true)
    expect(sortSessions([mk({ chatID: '/repo:Agent-main', channel: 'cli' }), historical], []))
      .toHaveLength(1)
  })

  it('treats agent channel or parentChatID rows as SubAgent sessions even without type', () => {
    expect(isSubAgentSession(mk({ chatID: 'cli:/repo:Agent-main/review:1', channel: 'agent' })))
      .toBe(true)
    expect(isSubAgentSession(mk({ chatID: 'review:1', channel: 'cli', parentChatID: '/repo:Agent-main' })))
      .toBe(true)
  })

  it('treats TUI full-key rows as SubAgent sessions even without normalized fields', () => {
    const fullKeyOnly = mk({
      chatID: 'cli:/repo:Agent-main/review:1',
      channel: 'cli',
      label: 'default',
    })

    expect(isSubAgentSession(fullKeyOnly)).toBe(true)
    expect(sortSessions([mk({ chatID: '/repo:Agent-main', channel: 'cli' }), fullKeyOnly], []))
      .toHaveLength(1)
  })

  it('does not classify ordinary CLI path sessions as SubAgent rows', () => {
    const ordinary = mk({
      chatID: '/vePFS-Mindverse/user/intern/yihang:Agent-warm-stone',
      channel: 'cli',
    })

    expect(isSubAgentSession(ordinary)).toBe(false)
    expect(sortSessions([ordinary], []).map((s) => s.chatID)).toEqual([ordinary.chatID])
  })

  it('parses TUI SubAgent tenant keys without confusing CLI main chat names', () => {
    expect(parseAgentChatID('cli:/repo:Agent-main/review:1')).toEqual({
      parentChannel: 'cli',
      parentChatID: '/repo:Agent-main',
      role: 'review',
      instance: '1',
    })
    expect(parseAgentChatID('web:chat_123/explore')).toEqual({
      parentChannel: 'web',
      parentChatID: 'chat_123',
      role: 'explore',
      instance: '',
    })
    expect(parseAgentChatID('/vePFS-Mindverse/user/intern/yihang:Agent-warm-stone')).toBeNull()
  })
})

describe('path grouping', () => {
  it('groups CLI sessions by full workDir', () => {
    const sessions = [
      mk({ chatID: '/home/user/project1:session-a', channel: 'cli' }),
      mk({ chatID: '/home/user/project1:session-b', channel: 'cli' }),
      mk({ chatID: '/home/user/project2:session-c', channel: 'cli' }),
    ]
    const groups = groupSessions(sessions, 'path', [])
    expect(groups).toHaveLength(2)
    expect(groups.find((g) => g.key === '/home/user/project1')?.sessions).toHaveLength(2)
    expect(groups.find((g) => g.key === '/home/user/project2')?.sessions).toHaveLength(1)
  })

  it('groups sessions without a persisted workDir into the unset bucket', () => {
    const sessions = [
      mk({ chatID: 'web-session-1', channel: 'web' }),
      mk({ chatID: 'web-session-2', channel: 'web' }),
    ]
    const groups = groupSessions(sessions, 'path', [])
    expect(groups).toHaveLength(1)
    expect(groups[0].key).toBe('__unset__')
  })

  it('subAgent sessions inherit parent path group', () => {
    const parent = mk({ chatID: '/home/user/project1:session-a', channel: 'cli' })
    const child = mk({
      chatID: 'cli:/home/user/project1:session-a/review:1',
      channel: 'agent',
      type: 'agent',
      parentChannel: 'cli',
      parentChatID: '/home/user/project1:session-a',
    })
    const groups = groupSessions([parent, child], 'path', [])
    expect(groups).toHaveLength(1)
    expect(groups[0].key).toBe('/home/user/project1')
    expect(groups[0].sessions.map((s) => s.chatID)).toEqual(['/home/user/project1:session-a'])
  })
})

describe('category & collapse helpers (Chrono-Stream default)', () => {
  it('exposes time (Chrono-Stream) as the default category and lists it first', () => {
    expect(DEFAULT_SESSION_CATEGORY).toBe('time')
    expect(SESSION_CATEGORIES).toEqual(['time', 'path', 'status'])
  })

  it('narrows stored values to known categories', () => {
    expect(isSessionCategory('path')).toBe(true)
    expect(isSessionCategory('status')).toBe(true)
    expect(isSessionCategory('time')).toBe(true)
    expect(isSessionCategory('bogus')).toBe(false)
    expect(isSessionCategory(null)).toBe(false)
    expect(isSessionCategory(undefined)).toBe(false)
  })

  it('scopes the collapse key by category', () => {
    expect(collapseKey('path', '/home/user/repo')).toBe('path:/home/user/repo')
    expect(collapseKey('time', 'month:2026-10')).toBe('time:month:2026-10')
    expect(collapseKey('path', 'today')).not.toBe(collapseKey('time', 'today'))
  })
})
