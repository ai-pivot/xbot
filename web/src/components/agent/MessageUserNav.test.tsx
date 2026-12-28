import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import '@testing-library/jest-dom'

import { buildSmartRailNodes, MessageUserNav, RAIL_PAGE_SIZE, type ScrubberTurn } from './MessageUserNav'
import { computeViewportAnchorRow } from './MessageList'
import * as api from './api'
import type { ChatMessage } from '@/types/agent'

function makeTurn(seq: number, dateKey: string, turnID = seq, rowIndex = seq - 1): ScrubberTurn {
  return {
    seq,
    turnID,
    dbID: seq * 10,
    rowIndex,
    userText: `Question ${seq}`,
    assistantText: `Answer ${seq}`,
    timestamp: `${dateKey}T10:00:00.000Z`,
    dateKey,
  }
}

describe('buildSmartRailNodes (smart date folding + inline collapse cap)', () => {
  it('folds earlier dates with >=2 turns into date clusters and inserts a collapse cap when expanded', () => {
    const turns: ScrubberTurn[] = [
      ...Array.from({ length: 10 }, (_, i) => makeTurn(i + 1, '2026-12-05')),
      ...Array.from({ length: 5 }, (_, i) => makeTurn(i + 11, '2026-12-06')),
      ...Array.from({ length: 5 }, (_, i) => makeTurn(i + 16, '2026-12-07')),
    ]

    const nodes = buildSmartRailNodes(turns, new Set())
    // 2026-12-05 (1 cluster) + 2026-12-06 (1 cluster) + 2026-12-07 (5 individual dots) = 7 nodes
    expect(nodes).toHaveLength(7)
    expect(nodes[0].kind).toBe('date-cluster')
    expect(nodes[1].kind).toBe('date-cluster')
    expect(nodes.slice(2).every((n) => n.kind === 'turn')).toBe(true)

    // Expanding 2026-12-06 inserts 1 date-collapse cap + its 5 dots = 12 nodes total
    const expanded = buildSmartRailNodes(turns, new Set(['2026-12-06']))
    expect(expanded).toHaveLength(12)
    expect(expanded[1]).toMatchObject({ kind: 'date-collapse', dateKey: '2026-12-06', count: 5 })
  })
})

describe('MessageUserNav Antigravity dot-rail, pagination, expand/collapse & unloaded jump', () => {
  afterEach(() => {
    vi.restoreAllMocks()
  })
  it('fetches full-session outline, shows hover preview card, jumps to unloaded turn, and dynamically loads older outline pages', async () => {
    const fetchSpy = vi.spyOn(api, 'fetchHistoryOutline')
      .mockResolvedValueOnce({
        total: 6,
        hasMore: true,
        turns: [
          { seq: 3, turn_id: 10, db_id: 30, user_text: 'Old unloaded turn', assistant_text: 'Old reply', timestamp: '2026-12-06T08:00:00Z' },
          { seq: 4, turn_id: 11, db_id: 40, user_text: 'Loaded turn A', assistant_text: 'Reply A', timestamp: '2026-12-07T09:00:00Z' },
          { seq: 5, turn_id: 12, db_id: 50, user_text: 'Loaded turn B', assistant_text: 'Reply B', timestamp: '2026-12-07T10:00:00Z' },
          { seq: 6, turn_id: 13, db_id: 60, user_text: 'Loaded turn C', assistant_text: 'Reply C', timestamp: '2026-12-07T11:00:00Z' },
        ],
      })
      .mockResolvedValueOnce({
        total: 6,
        hasMore: false,
        turns: [
          { seq: 1, turn_id: 8, db_id: 10, user_text: 'Earliest turn', assistant_text: 'Earliest reply', timestamp: '2026-12-05T08:00:00Z' },
          { seq: 2, turn_id: 9, db_id: 20, user_text: 'Second earliest', assistant_text: 'Reply 2', timestamp: '2026-12-05T09:00:00Z' },
        ],
      })

    const loadedRows: ChatMessage[] = [
      { id: 'u4', role: 'user', content: 'Loaded turn A', iterations: [], timestamp: '2026-12-07T09:00:00Z', isPartial: false, turnID: 11 },
      { id: 'a4', role: 'assistant', content: 'Reply A', iterations: [], timestamp: '2026-12-07T09:00:01Z', isPartial: false, turnID: 11 },
    ]
    const onNavigate = vi.fn()
    const onJumpToTurn = vi.fn()

    render(
      <MessageUserNav
        rows={loadedRows}
        userRowIndexes={[0]}
        visibleStart={0}
        onNavigate={onNavigate}
        onJumpToTurn={onJumpToTurn}
        session={{ channel: 'web', chatID: 'chat-1' }}
      />,
    )

    await waitFor(() => {
      expect(screen.getByTestId('turn-dot-rail')).toBeInTheDocument()
    })

    const unloadedDot = document.querySelector<HTMLElement>('[data-dot-rail-turn="3"]')!
    expect(unloadedDot).toBeInTheDocument()

    fireEvent.mouseEnter(unloadedDot)
    const preview = screen.getByTestId('dot-rail-preview')
    expect(preview).toHaveTextContent('Old unloaded turn')
    expect(preview).toHaveTextContent('Old reply')
    expect(preview).toHaveTextContent('3 / 6')

    fireEvent.click(unloadedDot)
    expect(onJumpToTurn).toHaveBeenCalledWith({ turnID: 10, dbID: 30 })
    expect(onNavigate).not.toHaveBeenCalled()

    // Clicking prev page at page 0 dynamically fetches older outline with beforeID=30
    expect(screen.getByTestId('dot-rail-page-indicator')).toHaveTextContent('…1/1')
    fireEvent.click(screen.getByTestId('dot-rail-prev-page'))
    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledWith({ channel: 'web', chatID: 'chat-1' }, { limit: 60, beforeID: 30 })
    })
    await waitFor(() => {
      expect(document.querySelector('[data-dot-rail-turn="1"]')).toBeInTheDocument()
    })
  })

  it('clears hover preview immediately on expand and lets user collapse the date back', () => {
    const rows: ChatMessage[] = []
    const userIndexes: number[] = []
    // 10 turns on 2026-12-06 + 10 turns on 2026-12-07 = 20 turns (> 16 fold threshold)
    for (let i = 0; i < 20; i++) {
      const date = i < 10 ? '2026-12-06' : '2026-12-07'
      userIndexes.push(rows.length)
      rows.push({
        id: `u-${i}`,
        role: 'user',
        content: `Msg ${i + 1}`,
        iterations: [],
        timestamp: `${date}T10:00:00.000Z`,
        isPartial: false,
        turnID: i + 1,
      })
    }

    render(
      <MessageUserNav
        rows={rows}
        userRowIndexes={userIndexes}
        visibleStart={0}
        onNavigate={vi.fn()}
      />,
    )

    const cluster = screen.getByTestId('dot-rail-cluster-2026-12-06')
    fireEvent.mouseEnter(cluster)
    expect(screen.getByTestId('dot-rail-preview')).toBeInTheDocument()

    // Click expand inside preview card -> hover preview closes immediately & collapse cap appears
    fireEvent.click(screen.getByTestId('dot-rail-expand-date'))
    expect(screen.queryByTestId('dot-rail-preview')).toBeNull()
    const collapseBtn = screen.getByTestId('dot-rail-collapse-2026-12-06')
    expect(collapseBtn).toBeInTheDocument()

    // Clicking collapse cap folds 2026-12-06 back into a single cluster
    fireEvent.click(collapseBtn)
    expect(screen.getByTestId('dot-rail-cluster-2026-12-06')).toBeInTheDocument()
    expect(screen.queryByTestId('dot-rail-collapse-2026-12-06')).toBeNull()
  })

  it('paginates rail nodes when total nodes exceed RAIL_PAGE_SIZE and supports prev/next buttons', () => {
    const total = RAIL_PAGE_SIZE + 8 // all on same day -> 26 individual dots -> 2 pages
    const rows: ChatMessage[] = []
    const userIndexes: number[] = []
    for (let i = 0; i < total; i++) {
      userIndexes.push(rows.length)
      rows.push({
        id: `u-${i}`,
        role: 'user',
        content: `Same day ${i + 1}`,
        iterations: [],
        timestamp: '2026-12-07T10:00:00.000Z',
        isPartial: false,
        turnID: i + 1,
      })
    }

    render(
      <MessageUserNav
        rows={rows}
        userRowIndexes={userIndexes}
        visibleStart={total - 1}
        onNavigate={vi.fn()}
      />,
    )

    // Starts on latest page (2/2)
    expect(screen.getByTestId('dot-rail-page-indicator')).toHaveTextContent('2/2')
    expect(document.querySelectorAll('[data-dot-rail-turn]').length).toBe(8)

    // Click prev page -> page 1/2 with RAIL_PAGE_SIZE dots
    fireEvent.click(screen.getByTestId('dot-rail-prev-page'))
    expect(screen.getByTestId('dot-rail-page-indicator')).toHaveTextContent('1/2')
    expect(document.querySelectorAll('[data-dot-rail-turn]').length).toBe(RAIL_PAGE_SIZE)
  })

  it('does NOT refetch outline when parent re-renders with a fresh session object of identical channel/chatID', async () => {
    const fetchSpy = vi.spyOn(api, 'fetchHistoryOutline').mockResolvedValue({
      total: 2,
      hasMore: false,
      turns: [
        { seq: 1, turn_id: 1, db_id: 1, user_text: 'A', assistant_text: 'a', timestamp: '2026-12-07T09:00:00Z' },
        { seq: 2, turn_id: 2, db_id: 2, user_text: 'B', assistant_text: 'b', timestamp: '2026-12-07T10:00:00Z' },
      ],
    })
    const rows: ChatMessage[] = [
      { id: 'u1', role: 'user', content: 'A', iterations: [], timestamp: '2026-12-07T09:00:00Z', isPartial: false, turnID: 1 },
      { id: 'u2', role: 'user', content: 'B', iterations: [], timestamp: '2026-12-07T10:00:00Z', isPartial: false, turnID: 2 },
    ]
    const { rerender } = render(
      <MessageUserNav
        rows={rows}
        userRowIndexes={[0, 1]}
        visibleStart={0}
        onNavigate={vi.fn()}
        session={{ channel: 'web', chatID: 'chat-stable' }}
      />,
    )
    await waitFor(() => expect(fetchSpy).toHaveBeenCalledTimes(1))

    // Simulate streaming frames re-rendering parent with fresh inline object literal
    rerender(
      <MessageUserNav
        rows={rows}
        userRowIndexes={[0, 1]}
        visibleStart={0}
        onNavigate={vi.fn()}
        session={{ channel: 'web', chatID: 'chat-stable' }}
      />,
    )
    await new Promise((r) => setTimeout(r, 20))
    expect(fetchSpy).toHaveBeenCalledTimes(1)
  })

  it('never appends older loaded turns after the remote outline tail (seq <= total invariant)', async () => {
    vi.spyOn(api, 'fetchHistoryOutline').mockResolvedValue({
      total: 100,
      hasMore: true,
      turns: [
        { seq: 99, turn_id: 99, db_id: 990, user_text: 'Turn 99', assistant_text: 'A99', timestamp: '2026-12-07T09:00:00Z' },
        { seq: 100, turn_id: 100, db_id: 1000, user_text: 'Turn 100', assistant_text: 'A100', timestamp: '2026-12-07T10:00:00Z' },
      ],
    })
    // Simulate viewing a jumped older historical window (turns 50, 51 — older than remoteOutline 99..100)
    const olderRows: ChatMessage[] = [
      { id: 'u50', role: 'user', content: 'Turn 50', iterations: [], timestamp: '2026-12-05T08:00:00Z', isPartial: false, turnID: 50, dbID: 500 },
      { id: 'u51', role: 'user', content: 'Turn 51', iterations: [], timestamp: '2026-12-05T09:00:00Z', isPartial: false, turnID: 51, dbID: 510 },
    ]
    render(
      <MessageUserNav
        rows={olderRows}
        userRowIndexes={[0, 1]}
        visibleStart={0}
        onNavigate={vi.fn()}
        session={{ channel: 'web', chatID: 'chat-jumped' }}
      />,
    )
    await waitFor(() => expect(document.querySelector('[data-dot-rail-turn="100"]')).toBeInTheDocument())
    // Must NOT create fake seq=101/102 out of older turns 50/51
    expect(document.querySelector('[data-dot-rail-turn="101"]')).toBeNull()
    expect(document.querySelector('[data-dot-rail-turn="102"]')).toBeNull()
  })

  it('computeViewportAnchorRow ignores overscan items above the viewport and pins to lastVisible at bottom', () => {
    // Simulate 10 overscan items (indices 0..9, y=0..1000) above viewportTop=1000,
    // plus visible items 10..15 (y=1000..1600) in a 600px viewport.
    const items = Array.from({ length: 16 }, (_, i) => ({
      index: i,
      start: i * 100,
      end: (i + 1) * 100,
    }))
    // Mid-list scroll: scrollTop=1020, contentOrigin=20 => viewportTop=1000, anchorY=1150 -> item 11 (NOT overscan item 0!)
    const mid = computeViewportAnchorRow(items, 1020, 600, 3000, 20)
    expect(mid?.start).toBe(11)
    expect(mid?.end).toBe(15)

    // Scrolled all the way to bottom: scrollTop=1020, clientHeight=600, scrollHeight=1620
    const bottom = computeViewportAnchorRow(items, 1020, 600, 1620, 20)
    expect(bottom?.start).toBe(15)
  })

  it('tracks active dot and treats folded assistant-only bottom turn (RegionsBefore > 0) as loaded instead of lagging on an earlier user row', async () => {
    vi.spyOn(api, 'fetchHistoryOutline').mockResolvedValue({
      total: 3,
      hasMore: false,
      turns: [
        { seq: 1, turn_id: 7047, db_id: 100, user_text: 'Turn 7047', assistant_text: 'Reply 7047', timestamp: '2026-12-28T04:11:00Z' },
        { seq: 2, turn_id: 7048, db_id: 200, user_text: 'Turn 7048', assistant_text: 'Reply 7048', timestamp: '2026-12-28T05:51:00Z' },
        { seq: 3, turn_id: 7049, db_id: 300, user_text: 'Turn 7049', assistant_text: 'Reply 7049', timestamp: '2026-12-28T06:38:00Z' },
      ],
    })
    // Turn 7049 has RegionsBefore > 0 so its user row was hidden by deriveRows/relocateIncompleteTurnUsers,
    // leaving only its assistant row at the bottom (index 2).
    const rows: ChatMessage[] = [
      { id: 'u7047', role: 'user', content: 'Turn 7047', iterations: [], timestamp: '2026-12-28T04:11:00Z', isPartial: false, turnID: 7047, dbID: 100 },
      { id: 'a7047', role: 'assistant', content: 'Reply 7047', iterations: [], timestamp: '2026-12-28T04:12:00Z', isPartial: false, turnID: 7047, dbID: 101 },
      { id: 'a7049', role: 'assistant', content: 'Reply 7049', iterations: [], timestamp: '2026-12-28T06:52:00Z', isPartial: false, turnID: 7049, dbID: 399, regionsBefore: 40 },
    ]
    const onNavigate = vi.fn()
    const onJumpToTurn = vi.fn()

    render(
      <MessageUserNav
        rows={rows}
        userRowIndexes={[0]}
        visibleStart={2}
        onNavigate={onNavigate}
        onJumpToTurn={onJumpToTurn}
        session={{ channel: 'web', chatID: 'web-4' }}
      />,
    )

    await waitFor(() => {
      expect(document.querySelector('[data-dot-rail-turn="3"]')).toHaveAttribute('data-active', '')
    })
    expect(document.querySelector('[data-dot-rail-turn="1"]')).not.toHaveAttribute('data-active')

    // Clicking dot 3 scrolls directly to row 2 instead of triggering a destructive jumpToHistory reload
    fireEvent.click(document.querySelector('[data-dot-rail-turn="3"]')!)
    expect(onNavigate).toHaveBeenCalledWith(2)
    expect(onJumpToTurn).not.toHaveBeenCalled()
  })
})
