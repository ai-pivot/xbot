/**
 * Mobile drawer open & scroll performance regression tests (2026-12-07).
 *
 * Root causes of severe lag when opening the mobile session drawer:
 *   1. SessionList initialized viewportHeight=0 and fell back to rendering ALL rows
 *      (100-450+ sessions) on Frame 1 before useEffect measured clientHeight.
 *   2. SessionItem rendered `backdrop-blur-md` on EVERY visible touch row, spawning
 *      hundreds of simultaneous mobile GPU backdrop-filter compositor layers.
 *   3. SheetOverlay ran full-screen animated `backdrop-blur-sm` over the live chat
 *      DOM for 500ms while sliding the drawer in.
 */
import { describe, expect, it, vi } from 'vitest'

import { renderWithProviders } from '@/test-utils'
import { groupSessions, sortSessions } from '@/lib/session-grouping'
import type { SessionInfo } from '@/types/shared'
import { SessionList } from './SessionList'
import sessionItemSrc from './SessionItem.tsx?raw'
import sheetSrc from '@/components/ui/sheet.tsx?raw'

function makeSessions(count: number): SessionInfo[] {
  const now = Date.now()
  return Array.from({ length: count }, (_, i) => ({
    chatID: `chat-${i}`,
    channel: 'web',
    label: `Session ${i}`,
    preview: `Preview ${i}`,
    lastActive: new Date(now - i * 3600_000).toISOString(),
    createdAt: new Date(now - i * 3600_000).toISOString(),
    status: 'idle' as const,
    isCurrent: i === 0,
  }))
}

describe('Mobile sidebar drawer performance guards', () => {
  it('caps Frame-1 mounted rows when opening with 120 sessions before viewport measurement', () => {
    const sessions = makeSessions(120)
    const groups = groupSessions(sessions, 'time', [])
    const sorted = sortSessions(sessions, [])

    const { container } = renderWithProviders(
      <SessionList
        sessions={sessions}
        groups={groups}
        sortedSessions={sorted}
        category="time"
        collapsedGroups={new Set()}
        onToggleGroup={vi.fn()}
        starredIds={[]}
        unreadIds={[]}
        activeSession={{ channel: 'web', chatID: 'chat-0' }}
        search=""
        subAgents={[]}
        onSelect={vi.fn()}
        onToggleStar={vi.fn()}
        onRename={vi.fn().mockResolvedValue(true)}
        onDelete={vi.fn().mockResolvedValue(true)}
      />,
    )

    const mountedRows = container.querySelectorAll('[data-session-row]').length
    expect(mountedRows).toBeGreaterThan(0)
    expect(mountedRows).toBeLessThanOrEqual(30)
  })

  it('never applies expensive per-row backdrop-blur inside SessionItem', () => {
    expect(sessionItemSrc).not.toMatch(/backdrop-blur/)
  })

  it('SheetOverlay avoids full-screen animated backdrop-blur and SheetContent avoids 500ms sluggish open', () => {
    expect(sheetSrc).not.toMatch(/backdrop-blur/)
    expect(sheetSrc).not.toMatch(/duration-500/)
  })
})
