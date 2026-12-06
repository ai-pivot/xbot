import { act, fireEvent, screen, waitFor } from '@testing-library/react'
import '@testing-library/jest-dom/vitest'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import { SessionTimeMachine } from './SessionTimeMachine'
import i18n from '@/i18n'
import { SessionStoreContext } from '@/hooks/useSessionStore'
import type { TabManager } from '@/hooks/useTabManager'
import {
  dispatchOpenSessionTimeMachine,
  subscribeFocusSessionTurn,
} from '@/lib/sessionEvents'
import { renderWithProviders } from '@/test-utils'

const apiMocks = vi.hoisted(() => ({
  listSessionsCatalog: vi.fn(),
  searchSessionsHistory: vi.fn(),
  peekSessionTurn: vi.fn(),
}))

vi.mock('./api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('./api')>()
  return {
    ...actual,
    listSessionsCatalog: apiMocks.listSessionsCatalog,
    searchSessionsHistory: apiMocks.searchSessionsHistory,
    peekSessionTurn: apiMocks.peekSessionTurn,
  }
})

function makeTabManager(): TabManager {
  return {
    tabs: [],
    activeTabId: null,
    openTab: vi.fn(() => 'tab-1'),
    closeTab: vi.fn(),
    groupTabsOf: () => [],
    closeTabsInGroup: vi.fn(),
    setActiveTab: vi.fn(),
    splitRight: vi.fn(),
    resetWorkGroup: vi.fn(),
    bindApi: vi.fn(),
    getLayoutJSON: () => null,
    applyLayoutJSON: vi.fn(),
    getWorkLayoutJSON: () => null,
  }
}

describe('SessionTimeMachine', () => {
  beforeEach(async () => {
    await i18n.changeLanguage('zh-CN')
    vi.clearAllMocks()
    apiMocks.listSessionsCatalog.mockResolvedValue({
      sessions: [],
      has_more: false,
      archived_count: 0,
    })
  })

  it('opens via dispatchOpenSessionTimeMachine, runs Deep Search, previews Turn #18, and jumps to turn', async () => {
    apiMocks.searchSessionsHistory.mockImplementation(async (req: { query: string; deep?: boolean }) => ({
      hits: [
        {
          session: {
            chat_id: 'chat-oct',
            channel: 'web',
            label: '十月 DeepGEMM 架构排障',
            work_dir: '/home/smith/src/xbot-exp',
            model: 'claude-sonnet-4-5',
            last_active: '2026-10-18T10:00:00Z',
            archived_at: 1700000000,
          },
          matched_in: req.deep ? 'message' : 'label',
          snippet: '发现 lora_delta_mma.cuh 在 JIT 编译期缺失导致报错',
          turn_id: req.deep ? 18 : 0,
          message_id: req.deep ? 108 : 0,
        },
      ],
      deep_scanned: req.deep ? 42 : 0,
    }))

    apiMocks.peekSessionTurn.mockResolvedValue({
      session: {
        chat_id: 'chat-oct',
        channel: 'web',
        label: '十月 DeepGEMM 架构排障',
        last_active: '2026-10-18T10:00:00Z',
      },
      turn_id: 18,
      messages: [
        {
          id: 107,
          role: 'user',
          turn_id: 18,
          content: '为什么运行时报 input.is_open() failed?',
          matched: false,
        },
        {
          id: 108,
          role: 'assistant',
          turn_id: 18,
          content: '根因是 include/epilogue/lora_delta_mma.cuh 没有随源码树完整同步。',
          matched: true,
        },
      ],
    })

    const activateSession = vi.fn()
    const tabManager = makeTabManager()
    const focusEvents: Array<{ channel: string; chatID: string; turnID: number }> = []
    const unsub = subscribeFocusSessionTurn((ev) => focusEvents.push(ev))

    renderWithProviders(
      <SessionStoreContext.Provider
        value={
          {
            sessions: [],
            projects: [{ work_dir: '/home/smith/src/xbot-exp', count: 12 }],
            activateSession,
            forkSession: vi.fn(),
            archiveSession: vi.fn(),
          } as never
        }
      >
        <SessionTimeMachine tabManager={tabManager} />
      </SessionStoreContext.Provider>,
    )

    // Initially closed
    expect(screen.queryByTestId('session-time-machine-dialog')).toBeNull()

    // Open programmatically with Deep Search enabled
    act(() => {
      dispatchOpenSessionTimeMachine({ initialQuery: 'lora_delta_mma', deep: true })
    })

    const dialog = await screen.findByTestId('session-time-machine-dialog')
    expect(dialog).toBeInTheDocument()

    // Verify searchSessionsHistory was called with deep=true and include_archived=true
    await waitFor(() => {
      expect(apiMocks.searchSessionsHistory).toHaveBeenCalledWith(
        expect.objectContaining({
          query: 'lora_delta_mma',
          deep: true,
          include_archived: true,
        }),
        expect.any(AbortSignal),
      )
    })

    // Hit rendered with Turn #18 badge & Peek pane displays matched turn
    expect(await screen.findByTestId('time-machine-hit')).toBeInTheDocument()
    const matchedTurnCard = await screen.findByTestId('time-machine-peek-matched-turn')
    expect(matchedTurnCard).toHaveTextContent('lora_delta_mma.cuh')
    expect(apiMocks.peekSessionTurn).toHaveBeenCalledWith(
      expect.objectContaining({
        channel: 'web',
        chat_id: 'chat-oct',
        turn_id: 18,
      }),
      expect.any(AbortSignal),
    )

    // Click Jump CTA -> activates session, opens tab, dispatches focus event for Turn #18, closes modal
    const jumpBtn = screen.getByTestId('time-machine-jump-btn')
    expect(jumpBtn).toHaveTextContent('18')
    fireEvent.click(jumpBtn)

    expect(activateSession).toHaveBeenCalledWith('chat-oct', 'web')
    expect(tabManager.openTab).toHaveBeenCalled()
    expect(focusEvents).toEqual([
      expect.objectContaining({
        channel: 'web',
        chatID: 'chat-oct',
        turnID: 18,
      }),
    ])
    await waitFor(() => {
      expect(screen.queryByTestId('session-time-machine-dialog')).toBeNull()
    })
    unsub()
  })
})
