import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import '@testing-library/jest-dom'

const mocks = vi.hoisted(() => ({
  sessions: [] as Array<Record<string, unknown>>,
  activeSession: { channel: 'web', chatID: 'chat-main' } as { channel: string; chatID: string } | null,
  switchSession: vi.fn(),
  rpc: vi.fn().mockResolvedValue({}),
  openTab: vi.fn(() => 'tab-new'),
  splitRight: vi.fn(),
}))

vi.mock('@/hooks/useIsMobile', () => ({ useIsMobile: () => false, useIsTouch: () => false }))
vi.mock('@/hooks/useSessionStore', () => ({
  useSessionStore: () => ({
    activeSession: mocks.activeSession,
    sessions: mocks.sessions,
    switchSession: mocks.switchSession,
    refresh: vi.fn(),
  }),
}))
vi.mock('@/hooks/useWSConnection', () => ({
  useWSConnection: () => ({
    connected: true,
    rpc: mocks.rpc,
    send: vi.fn(),
    onConnectionChange: vi.fn(() => vi.fn()),
    onMessage: vi.fn(() => vi.fn()),
    onSession: vi.fn(() => vi.fn()),
    onProgress: vi.fn(() => vi.fn()),
  }),
}))
vi.mock('@/hooks/useTerminal', () => ({
  useTerminal: () => ({
    terminals: [],
    createTerminal: vi.fn(),
    closeTerminal: vi.fn(),
    focusTerminal: vi.fn(),
  }),
}))
vi.mock('@/components/sidebar/FileExplorer', () => ({
  FileExplorer: () => <div data-testid="inline-file-explorer">FileExplorer</div>,
}))
vi.mock('@/components/sidebar/TerminalList', () => ({
  TerminalList: () => <div data-testid="inline-terminal-list">TerminalList</div>,
}))

import { PanelDockProvider } from '@/components/panel/PanelLayout'
import { panelRegistry } from '@/plugin-runtime/panelRegistry'
import { RightContextDrawer } from './RightContextDrawer'
import type { TabManager } from '@/hooks/useTabManager'

function makeTabManager(): TabManager {
  return {
    tabs: [],
    activeTabId: null,
    openTab: mocks.openTab,
    closeTab: vi.fn(),
    setActiveTab: vi.fn(),
    splitRight: mocks.splitRight,
    resetWorkGroup: vi.fn(),
    bindApi: vi.fn(),
  } as unknown as TabManager
}

describe('RightContextDrawer', () => {
  beforeEach(() => {
    mocks.openTab.mockClear()
    mocks.splitRight.mockClear()
    mocks.switchSession.mockClear()
    mocks.rpc.mockClear()
    mocks.sessions = [
      {
        chatID: 'chat-main',
        channel: 'web',
        label: 'Main',
        lastActive: new Date().toISOString(),
        preview: '',
        status: 'idle',
        isCurrent: true,
        children: [],
      },
    ]
  })

  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  it('shows zero list rows when no subagents/tasks are active, hides empty Cron/Lineage, and expands paginated See all lists', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      if (url === '/api/cron/list') {
        return new Response(JSON.stringify({ ok: true, data: { tasks: [] }, error: null }), { status: 200 })
      }
      if (url === '/api/tasks/list') {
        const body = JSON.parse(String(init?.body ?? '{}')) as { status?: string; cursor?: string }
        if (body.status === 'history') {
          if (body.cursor === 'task-page-2') {
            return new Response(JSON.stringify({
              ok: true,
              data: {
                background_tasks: [],
                history_tasks: [{ id: 'bg-hist-2', command: 'cargo test', status: 'error', started_at: '2026-12-13T09:00:00Z', finished_at: '2026-12-13T09:01:00Z', exit_code: 1 }],
                has_more: false,
              },
              error: null,
            }), { status: 200 })
          }
          return new Response(JSON.stringify({
            ok: true,
            data: {
              background_tasks: [],
              history_tasks: [
                { id: 'bg-int-1', command: 'dev server', status: 'interrupted', started_at: new Date().toISOString(), exit_code: -1 },
                { id: 'bg-hist-1', command: 'npm run build', status: 'done', started_at: '2026-12-13T10:00:00Z', finished_at: '2026-12-13T10:01:00Z', exit_code: 0 },
              ],
              has_more: true,
              next_cursor: 'task-page-2',
            },
            error: null,
          }), { status: 200 })
        }
        return new Response(JSON.stringify({
          ok: true,
          data: {
            background_tasks: [{ id: 'bg-int-1', command: 'dev server', status: 'interrupted', started_at: new Date().toISOString(), exit_code: -1 }],
            running_tasks: [],
            history_tasks: [{ id: 'bg-int-1', command: 'dev server', status: 'interrupted', started_at: new Date().toISOString(), exit_code: -1 }],
          },
          error: null,
        }), { status: 200 })
      }
      if (url.startsWith('/api/agents')) {
        if (url.includes('cursor=ag-page-2')) {
          return new Response(JSON.stringify({
            ok: true,
            data: {
              items: [{ agent_key: 'web:chat-main/tester:2', role_name: 'tester', instance: '2', status: 'idle', updated_at: '2026-12-13T08:00:00Z', task: 'Run integration' }],
              total: 2,
              has_more: false,
              include_unloaded: true,
            },
            error: null,
          }), { status: 200 })
        }
        return new Response(JSON.stringify({
          ok: true,
          data: {
            items: [{ agent_key: 'web:chat-main/research:1', role_name: 'research', instance: '1', status: 'idle', updated_at: '2026-12-13T09:00:00Z', task: 'Survey API' }],
            total: 2,
            has_more: true,
            next_cursor: 'ag-page-2',
            include_unloaded: true,
          },
          error: null,
        }), { status: 200 })
      }
      if (url.startsWith('/api/chats/lineage')) {
        return new Response(JSON.stringify({ ok: true, data: { root_id: 1, nodes: [{ chat_id: 'chat-main' }], side_sessions: [], branch_points: {} }, error: null }), { status: 200 })
      }
      return new Response(JSON.stringify({ ok: true, data: null, error: null }), { status: 200 })
    })
    vi.stubGlobal('fetch', fetchMock)

    const onChangeView = vi.fn()
    render(
      <RightContextDrawer
        open
        width={300}
        isResizing={false}
        onResizeStart={vi.fn()}
        onClose={vi.fn()}
        tabManager={makeTabManager()}
        activeView="overview"
        onChangeView={onChangeView}
      />,
    )

    // Empty cron & single-node lineage are omitted (no `—` blocks)
    expect(screen.queryByTestId('drawer-section-cron')).toBeNull()
    expect(screen.queryByTestId('drawer-section-lineage')).toBeNull()
    expect(screen.queryByTestId('drawer-subagent-web:chat-main/research:1')).toBeNull()

    // Interrupted task surfaces in default Background Tasks view
    await waitFor(() => expect(screen.getByTestId('drawer-bg-task-bg-int-1')).toBeInTheDocument())
    expect(screen.getByTestId('drawer-bg-task-bg-int-1')).toHaveTextContent('interrupted')

    // Click Subagents "See all" -> queries /api/agents and allows Load more + split open
    fireEvent.click(screen.getByTestId('right-drawer-subagents-see-all'))
    await waitFor(() => expect(screen.getByTestId('drawer-subagent-web:chat-main/research:1')).toBeInTheDocument())
    expect(screen.getByTestId('subagents-filter-active')).toBeInTheDocument()
    fireEvent.click(screen.getByTestId('subagents-load-more'))
    await waitFor(() => expect(screen.getByTestId('drawer-subagent-web:chat-main/tester:2')).toBeInTheDocument())

    fireEvent.click(screen.getByTestId('drawer-subagent-web:chat-main/research:1'))
    expect(mocks.openTab).toHaveBeenCalledWith(expect.objectContaining({ type: 'agent', title: 'research/1' }))
    expect(mocks.splitRight).toHaveBeenCalledWith('tab-new')

    // Click Background Tasks "See all" -> queries paginated history + Load more, deduplicating active/interrupted items already surfaced above
    fireEvent.click(screen.getByTestId('right-drawer-tasks-see-all'))
    await waitFor(() => expect(screen.getByTestId('drawer-bg-history-bg-hist-1')).toBeInTheDocument())
    expect(screen.queryByTestId('drawer-bg-history-bg-int-1')).toBeNull()
    fireEvent.click(screen.getByTestId('tasks-load-more'))
    await waitFor(() => expect(screen.getByTestId('drawer-bg-history-bg-hist-2')).toBeInTheDocument())

    // Quick launchers switch view cleanly
    fireEvent.click(screen.getByTestId('drawer-quick-files'))
    expect(onChangeView).toHaveBeenCalledWith('files')
    fireEvent.click(screen.getByTestId('drawer-quick-terminal'))
    expect(onChangeView).toHaveBeenCalledWith('terminal')
  })

  it('keeps recently-finished subagents visible for the 15s grace window then hides them', async () => {
    vi.useFakeTimers()
    const now = new Date('2026-12-13T12:00:00.000Z').getTime()
    vi.setSystemTime(now)

    vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ ok: true, data: { tasks: [], background_tasks: [], nodes: [] }, error: null }), { status: 200 })))

    mocks.sessions = [
      {
        chatID: 'chat-main',
        channel: 'web',
        label: 'Main',
        lastActive: new Date(now).toISOString(),
        preview: '',
        status: 'idle',
        isCurrent: true,
        children: [{
          chatID: 'web:chat-main/coder:1',
          channel: 'agent',
          fullKey: 'web:chat-main/coder:1',
          role: 'coder',
          instance: '1',
          label: 'coder/1',
          lastActive: new Date(now).toISOString(),
          preview: 'Working',
          status: 'running',
          running: true,
          type: 'agent',
          isCurrent: false,
        }],
      },
    ]

    const { rerender } = render(
      <RightContextDrawer
        open
        width={300}
        isResizing={false}
        onResizeStart={vi.fn()}
        onClose={vi.fn()}
        tabManager={makeTabManager()}
        activeView="overview"
        onChangeView={vi.fn()}
      />,
    )

    expect(screen.getByTestId('drawer-subagent-web:chat-main/coder:1')).toBeInTheDocument()

    // Subagent transitions to idle -> remains visible inside 15s grace window
    mocks.sessions = [
      {
        chatID: 'chat-main',
        channel: 'web',
        label: 'Main',
        lastActive: new Date(now).toISOString(),
        preview: '',
        status: 'idle',
        isCurrent: true,
        children: [{
          chatID: 'web:chat-main/coder:1',
          channel: 'agent',
          fullKey: 'web:chat-main/coder:1',
          role: 'coder',
          instance: '1',
          label: 'coder/1',
          lastActive: new Date(now).toISOString(),
          preview: 'Finished cleanly',
          status: 'idle',
          running: false,
          type: 'agent',
          isCurrent: false,
        }],
      },
    ]
    rerender(
      <RightContextDrawer
        open
        width={300}
        isResizing={false}
        onResizeStart={vi.fn()}
        onClose={vi.fn()}
        tabManager={makeTabManager()}
        activeView="overview"
        onChangeView={vi.fn()}
      />,
    )
    expect(screen.getByTestId('drawer-subagent-web:chat-main/coder:1')).toBeInTheDocument()

    // Advance past 15s grace window -> vanishes cleanly
    await act(async () => {
      await vi.advanceTimersByTimeAsync(15_200)
    })
    expect(screen.queryByTestId('drawer-subagent-web:chat-main/coder:1')).toBeNull()
  })

  it('lists registered plugin panels in overview, filters them, and renders selected plugin inline', () => {
    panelRegistry.registerPanel({
      id: 'xbot.git-test.panel',
      title: 'Git Status',
      icon: 'git-branch',
      source: 'xbot.git-test',
      defaultSlot: 'left',
      defaultMode: 'docked',
      render: () => <div data-testid="mock-git-plugin-body">Git Working Tree</div>,
    })
    try {
      const onChangeView = vi.fn()
      const tm = makeTabManager()
      const { rerender } = render(
        <PanelDockProvider tabManager={tm}>
          <RightContextDrawer
            open
            width={300}
            isResizing={false}
            onResizeStart={vi.fn()}
            onClose={vi.fn()}
            tabManager={tm}
            activeView="overview"
            onChangeView={onChangeView}
          />
        </PanelDockProvider>,
      )

      expect(screen.getByTestId('drawer-section-plugins')).toBeInTheDocument()
      // Collapsed by default in v6 editorial drawer — clicking accordion reveals the plugin grid
      fireEvent.click(screen.getByTestId('drawer-plugins-accordion-toggle'))
      const btn = screen.getByTestId('drawer-plugin-item-xbot.git-test.panel')
      expect(btn).toHaveTextContent('Git Status')

      fireEvent.click(btn)
      expect(onChangeView).toHaveBeenCalledWith('panel:xbot.git-test.panel')

      rerender(
        <PanelDockProvider tabManager={tm}>
          <RightContextDrawer
            open
            width={300}
            isResizing={false}
            onResizeStart={vi.fn()}
            onClose={vi.fn()}
            tabManager={tm}
            activeView="panel:xbot.git-test.panel"
            onChangeView={onChangeView}
          />
        </PanelDockProvider>,
      )

      expect(screen.getByTestId('right-drawer-plugin-body-xbot.git-test.panel')).toBeInTheDocument()
      expect(screen.getByTestId('mock-git-plugin-body')).toHaveTextContent('Git Working Tree')

      fireEvent.click(screen.getByTestId('right-drawer-back-overview'))
      expect(onChangeView).toHaveBeenCalledWith('overview')
    } finally {
      panelRegistry.unregisterPanel('xbot.git-test.panel')
    }
  })
})
