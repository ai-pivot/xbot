import { beforeEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, screen } from '@testing-library/react'
import '@testing-library/jest-dom'

import { renderWithProviders } from '@/test-utils'
import { recordBgTaskDelta } from '@/lib/bgTaskLiveStore'
import { WorkspaceActionsContext, type WorkspaceActions } from '@/workspace/workspaceActions'
import type { TabManager } from '@/hooks/useTabManager'
import type { BgTask } from '@/hooks/useTasks'
import type { SessionInfo } from '@/types/shared'
import { MissionStrip } from './MissionStrip'

let mockBgTasks: BgTask[] = []
let mockSessions: SessionInfo[] = []
const mockKillBgTask = vi.fn().mockResolvedValue(undefined)

vi.mock('@/hooks/useWSConnection', () => ({
  useWSConnection: () => ({ connected: true, rpc: vi.fn() }),
}))

vi.mock('@/hooks/useTasks', () => ({
  useTasks: () => ({
    cronTasks: [],
    bgTasks: mockBgTasks,
    allBgTasks: mockBgTasks,
    loading: false,
    error: null,
    refresh: vi.fn(),
    killBgTask: mockKillBgTask,
    removeCronTask: vi.fn(),
  }),
}))

vi.mock('@/hooks/useSessionStore', () => ({
  useSessionStore: () => ({
    sessions: mockSessions,
    activeSession: { channel: 'web', chatID: 'chat-1' },
    refresh: vi.fn(),
  }),
}))

describe('MissionStrip & Live Peek Deck', () => {
  beforeEach(() => {
    mockBgTasks = []
    mockSessions = []
    mockKillBgTask.mockClear()
  })

  it('renders nothing when no background tasks or active sub-agents exist', () => {
    const fakeWs = { connected: true, rpc: vi.fn() } as never
    renderWithProviders(<MissionStrip channel="web" chatID="chat-1" ws={fakeWs} sessions={[]} />)
    expect(screen.queryByTestId('mission-strip')).toBeNull()
  })

  it('streams live 1-line ticker, shows 2-line preview in Peek Deck, and opens bg task & sub-agent in right split by default', () => {
    mockBgTasks = [
      {
        id: 'bg-42',
        command: 'pytest tests/train',
        status: 'running',
        startedAt: new Date(Date.now() - 15_000).toISOString(),
        exitCode: -1,
      },
    ]
    mockSessions = [
      {
        channel: 'web',
        chatID: 'chat-1',
        label: 'Main',
        preview: '',
        status: 'idle',
        lastActive: '',
        isCurrent: true,
        messageCount: 3,
        children: [
          {
            channel: 'agent',
            chatID: 'agent:web:chat-1/Reviewer:1',
            fullKey: 'agent:web:chat-1/Reviewer:1',
            role: 'Reviewer',
            instance: '1',
            parentChannel: 'web',
            parentChatID: 'chat-1',
            label: 'Reviewer',
            lastActive: '',
            isCurrent: false,
            preview: 'Executing Grep in channel/web',
            messageCount: 2,
            running: true,
            status: 'running',
          },
        ],
      },
    ]

    const openBackgroundTask = vi.fn(() => true)
    const actions: WorkspaceActions = {
      hasOpener: true,
      openFile: vi.fn(() => true),
      openDiff: vi.fn(() => true),
      openReview: vi.fn(() => true),
      openBackgroundTask,
    }
    const openTab = vi.fn(() => 'tab-sub-1')
    const splitRight = vi.fn()
    const tabManager = { openTab, splitRight } as unknown as TabManager

    const fakeWs = { connected: true, rpc: vi.fn() } as never
    renderWithProviders(
      <WorkspaceActionsContext.Provider value={actions}>
        <MissionStrip channel="web" chatID="chat-1" ws={fakeWs} sessions={mockSessions} tabManager={tabManager} />
      </WorkspaceActionsContext.Provider>,
    )

    // Push live output delta -> ticker updates immediately without polling
    act(() => {
      recordBgTaskDelta('bg-42', 'step 18/30 loss=0.312\nstep 19/30 loss=0.298\n')
    })

    const strip = screen.getByTestId('mission-strip')
    expect(screen.getByTestId('mission-strip-bg-badge')).toHaveTextContent('1 后台')
    expect(screen.getByTestId('mission-strip-subagent-badge')).toHaveTextContent('1 子代理')
    expect(screen.getByTestId('mission-strip-ticker')).toHaveTextContent('step 19/30 loss=0.298')

    // Open Live Peek Deck
    fireEvent.click(strip)
    expect(screen.getByTestId('mission-peek-deck')).toBeInTheDocument()
    const liveTail = screen.getByTestId('mission-bgtask-live-tail')
    expect(liveTail).toHaveTextContent('step 18/30 loss=0.312')
    expect(liveTail).toHaveTextContent('step 19/30 loss=0.298')

    // Clicking background task card opens right split by default (split: true)
    fireEvent.click(screen.getByTestId('mission-bgtask-card'))
    expect(openBackgroundTask).toHaveBeenCalledWith(
      expect.objectContaining({
        taskID: 'bg-42',
        command: 'pytest tests/train',
        channel: 'web',
        chatID: 'chat-1',
        split: true,
      }),
    )

    // Re-open deck and click sub-agent card -> opens tab AND splits right
    fireEvent.click(screen.getByTestId('mission-strip'))
    fireEvent.click(screen.getByTestId('mission-subagent-card'))
    expect(openTab).toHaveBeenCalledWith(
      expect.objectContaining({
        type: 'agent',
        title: 'Reviewer/1',
      }),
    )
    expect(splitRight).toHaveBeenCalledWith('tab-sub-1')
  })
})
