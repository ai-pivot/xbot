import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import '@testing-library/jest-dom'

import { buildSmartRailNodes, MessageUserNav, type ScrubberTurn } from './MessageUserNav'
import * as api from './api'
import type { ChatMessage } from '@/types/agent'

function makeTurn(seq: number, dateKey: string, turnID = seq, rowIndex = seq - 1): ScrubberTurn {
  return {
    seq,
    turnID,
    rowIndex,
    userText: `Question ${seq}`,
    assistantText: `Answer ${seq}`,
    timestamp: `${dateKey}T10:00:00.000Z`,
    dateKey,
  }
}

describe('buildSmartRailNodes (smart date folding)', () => {
  it('folds earlier dates with >=2 turns into date clusters while keeping latest day expanded', () => {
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

    // Expanding 2026-12-06 expands its 5 dots inline
    const expanded = buildSmartRailNodes(turns, new Set(['2026-12-06']))
    expect(expanded).toHaveLength(11)
  })
})

describe('MessageUserNav Antigravity dot-rail & unloaded history jump', () => {
  it('fetches full-session outline, shows hover preview card, and jumps to unloaded turnID', async () => {
    vi.spyOn(api, 'fetchHistoryOutline').mockResolvedValue({
      total: 4,
      turns: [
        { seq: 1, turn_id: 10, db_id: 1, user_text: 'Old unloaded turn', assistant_text: 'Old reply', timestamp: '2026-12-06T08:00:00Z' },
        { seq: 2, turn_id: 11, db_id: 2, user_text: 'Loaded turn A', assistant_text: 'Reply A', timestamp: '2026-12-07T09:00:00Z' },
        { seq: 3, turn_id: 12, db_id: 3, user_text: 'Loaded turn B', assistant_text: 'Reply B', timestamp: '2026-12-07T10:00:00Z' },
        { seq: 4, turn_id: 13, db_id: 4, user_text: 'Loaded turn C', assistant_text: 'Reply C', timestamp: '2026-12-07T11:00:00Z' },
      ],
    })

    const loadedRows: ChatMessage[] = [
      { id: 'u2', role: 'user', content: 'Loaded turn A', iterations: [], timestamp: '2026-12-07T09:00:00Z', isPartial: false, turnID: 11 },
      { id: 'a2', role: 'assistant', content: 'Reply A', iterations: [], timestamp: '2026-12-07T09:00:01Z', isPartial: false, turnID: 11 },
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

    const unloadedDot = document.querySelector<HTMLElement>('[data-dot-rail-turn="1"]')!
    expect(unloadedDot).toBeInTheDocument()

    // Hovering dot reveals Antigravity preview card
    fireEvent.mouseEnter(unloadedDot)
    const preview = screen.getByTestId('dot-rail-preview')
    expect(preview).toHaveTextContent('Old unloaded turn')
    expect(preview).toHaveTextContent('Old reply')
    expect(preview).toHaveTextContent('1 / 4')

    // Clicking unloaded dot calls onJumpToTurn(10)
    fireEvent.click(unloadedDot)
    expect(onJumpToTurn).toHaveBeenCalledWith(10)
    expect(onNavigate).not.toHaveBeenCalled()
  })
})
