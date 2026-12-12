import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import '@testing-library/jest-dom'
import { SideQuestionDeck } from './SideQuestionDeck'
import type { LineageNode } from '@/types/shared'
import type { WSConnection } from '@/types/ws'

vi.mock('@/providers/i18n', () => ({
  useI18n: () => ({ t: (k: string) => k, locale: 'zh-CN' }),
}))

const mockForkChatSession = vi.fn(async () => ({
  chat_id: 'side-created-1',
  channel: 'web',
  mode: 'side',
  fork_upto_history_id: 24,
  fork_turn_id: 3,
  lineage_root_id: 1,
  parent_channel: 'web',
  parent_chat_id: 'chat-main',
}))
const mockPromoteSideSession = vi.fn(async () => undefined)

vi.mock('./api', () => ({
  forkChatSession: (...args: unknown[]) => mockForkChatSession(...(args as [])),
  promoteSideSession: (...args: unknown[]) => mockPromoteSideSession(...(args as [])),
}))

vi.mock('@/hooks/useActiveSSESubscription', () => ({
  useActiveSSESubscription: vi.fn(),
}))

const mockReload = vi.fn(async () => [])
const mockSendMessage = vi.fn(async () => true)
const mockCancel = vi.fn()

vi.mock('@/hooks/useChatMessages', () => ({
  useChatMessages: () => ({
    messages: [],
    loading: false,
    historyReady: true,
    markHistoryStale: vi.fn(),
    error: null,
    initialProgress: null,
    resolvedChatID: 'side-1',
    reload: mockReload,
    sendMessage: mockSendMessage,
    cancel: mockCancel,
    cancelling: false,
    upload: vi.fn(),
    clearMessages: vi.fn(),
    loadMore: vi.fn(async () => false),
    loadNewer: vi.fn(async () => false),
    jumpToHistory: vi.fn(async () => false),
    hasMore: false,
    hasNewer: false,
    loadingMore: false,
    loadingNewer: false,
    lineageMeta: null,
    cancelQueued: vi.fn(),
    interjectQueued: vi.fn(),
  }),
}))

const mockSendUser = vi.fn()
vi.mock('@/chat/useAgentChatState', () => ({
  useAgentChatState: () => ({
    messages: [
      {
        id: 'parent-msg',
        dbID: 5,
        role: 'user',
        content: 'inherited prompt should stay hidden',
        iterations: [],
        timestamp: '2026-12-12T10:00:00Z',
        isPartial: false,
        turnID: 1,
      },
      {
        id: 'side-q',
        dbID: 12,
        role: 'user',
        content: 'what flag enabled CUDA graph?',
        iterations: [],
        timestamp: '2026-12-12T10:01:00Z',
        isPartial: false,
        turnID: 2,
      },
    ],
    liveProgress: null,
    busyFallback: false,
    queue: [],
    sendUser: mockSendUser,
    ackUser: vi.fn(),
    failUser: vi.fn(),
    reset: vi.fn(),
    dispatchIterationsLoaded: vi.fn(),
    pauseRender: vi.fn(),
    resumeRender: vi.fn(),
    gapReloadToken: 0,
    gapReloadSig: '',
  }),
}))

const stubWS = {
  connected: true,
  send: vi.fn(async () => ({})),
  rpc: vi.fn(async () => ({})),
  onMessage: () => () => {},
  onConnectionChange: () => () => {},
  setLastSeq: vi.fn(),
} as unknown as WSConnection

const sideNodes: LineageNode[] = [
  {
    tenant_id: 11,
    channel: 'web',
    chat_id: 'side-1',
    label: 'Side Q1',
    parent_channel: 'web',
    parent_chat_id: 'chat-main',
    fork_upto_history_id: 10,
    fork_turn_id: 2,
    fork_kind: 'side',
    visibility: 'side',
    lineage_root_id: 1,
  },
  {
    tenant_id: 12,
    channel: 'web',
    chat_id: 'side-2',
    label: 'Side Q2',
    parent_channel: 'web',
    parent_chat_id: 'chat-main',
    fork_upto_history_id: 10,
    fork_turn_id: 2,
    fork_kind: 'side',
    visibility: 'side',
    lineage_root_id: 1,
  },
]

describe('SideQuestionDeck', () => {
  it('renders ultra-minimalist header without inline Chinese prose and filters inherited rows', () => {
    const { container } = render(
      <SideQuestionDeck
        open
        parentChannel="web"
        parentChatID="chat-main"
        ws={stubWS}
        sideSessions={sideNodes}
        selectedSideChatID="side-1"
        onSelectSide={vi.fn()}
        onClose={vi.fn()}
        onSplitSide={vi.fn()}
      />,
    )

    expect(screen.getByTestId('side-question-deck')).toBeInTheDocument()
    expect(screen.getByTestId('side-question-switcher')).toHaveTextContent('1/2')
    expect(screen.getByText('#2')).toBeInTheDocument()
    expect(screen.getByTestId('side-question-promote')).toBeInTheDocument()
    expect(screen.getByTestId('side-question-split')).toBeInTheDocument()
    expect(screen.getByTestId('side-question-new')).toBeInTheDocument()
    expect(screen.getByTestId('side-question-close')).toBeInTheDocument()

    // Inherited parent rows <= fork_upto_history_id (10) stay filtered out cleanly.
    expect(screen.queryByText('inherited prompt should stay hidden')).toBeNull()
    expect(screen.getByText('what flag enabled CUDA graph?')).toBeInTheDocument()

    // Inline DOM must remain ultra-minimalist (no inline Chinese labels at rest).
    const inlineText = container.textContent ?? ''
    expect(inlineText).not.toContain('旁白提问')
    expect(inlineText).not.toContain('提升为正式会话')
    expect(inlineText).not.toContain('只读共享前缀')
  })

  it('triggers promote and split actions via header icon buttons', async () => {
    const onPromoted = vi.fn()
    const onSplitSide = vi.fn()
    const onClose = vi.fn()

    render(
      <SideQuestionDeck
        open
        parentChannel="web"
        parentChatID="chat-main"
        ws={stubWS}
        sideSessions={sideNodes}
        selectedSideChatID="side-1"
        onSelectSide={vi.fn()}
        onClose={onClose}
        onSplitSide={onSplitSide}
        onPromoted={onPromoted}
      />,
    )

    fireEvent.click(screen.getByTestId('side-question-promote'))
    await waitFor(() => {
      expect(mockPromoteSideSession).toHaveBeenCalledWith({ channel: 'web', chatID: 'side-1' }, 'Side Q1')
      expect(onPromoted).toHaveBeenCalledWith('side-1')
    })

    fireEvent.click(screen.getByTestId('side-question-split'))
    expect(onSplitSide).toHaveBeenCalledWith(sideNodes[0])
    expect(onClose).toHaveBeenCalled()
  })

  it('lazily creates a pointer fork in mode=side on first send when creating new branch', async () => {
    mockForkChatSession.mockClear()
    const onSelectSide = vi.fn()

    render(
      <SideQuestionDeck
        open
        parentChannel="web"
        parentChatID="chat-main"
        ws={stubWS}
        sideSessions={sideNodes}
        selectedSideChatID="__new__"
        onSelectSide={onSelectSide}
        onClose={vi.fn()}
      />,
    )

    const input = screen.getByTestId('side-question-input')
    fireEvent.change(input, { target: { value: 'explain kv cache prefix' } })
    fireEvent.click(screen.getByTestId('side-question-send'))

    await waitFor(() => {
      expect(mockForkChatSession).toHaveBeenCalledWith(
        expect.objectContaining({
          sourceChannel: 'web',
          sourceChatID: 'chat-main',
          mode: 'side',
        }),
      )
      expect(onSelectSide).toHaveBeenCalledWith('side-created-1')
    })
  })
})
