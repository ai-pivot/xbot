import { fireEvent, screen } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import '@testing-library/jest-dom'

import { renderWithProviders } from '@/test-utils'
import { DynamicIsland, formatIslandElapsed } from './DynamicIsland'
import { FoldedToolGroup, extractToolDiffStats } from '@/components/agent/FoldedToolGroup'
import type { SessionInfo, WebToolProgress } from '@/types/shared'

const mocks = vi.hoisted(() => ({
  bgTasks: [] as Array<{ id: string; command: string; status: string; startedAt: string; exitCode: number }>,
  sessions: [] as SessionInfo[],
  activeSession: { channel: 'web', chatID: 'chat-1' } as { channel: string; chatID: string } | null,
}))

vi.mock('@/hooks/useWSConnection', () => ({
  useWSConnection: () => ({
    connected: true,
    onConnectionChange: () => () => {},
    send: vi.fn(),
    rpc: vi.fn(),
    onMessage: () => () => {},
    onSession: () => () => {},
    onProgress: () => () => {},
  }),
}))

vi.mock('@/hooks/useSessionStore', () => ({
  useSessionStore: () => ({
    activeSession: mocks.activeSession,
    activeChannel: 'web',
    sessions: mocks.sessions,
    projects: [],
    archivedCount: 0,
    subAgents: [],
    createSession: vi.fn(),
    switchSession: vi.fn(),
    deleteSession: vi.fn(),
    renameSession: vi.fn(),
    archiveSession: vi.fn(),
    forkSession: vi.fn(),
    refresh: vi.fn(),
  }),
}))

vi.mock('@/hooks/useTasks', () => ({
  useTasks: () => ({
    cronTasks: [],
    bgTasks: mocks.bgTasks,
    loading: false,
    error: null,
    refresh: vi.fn(),
    killBgTask: vi.fn(),
    removeCronTask: vi.fn(),
  }),
}))

describe('DynamicIsland (V4 Precision)', () => {
  beforeEach(() => {
    mocks.bgTasks = []
    mocks.sessions = [
      {
        channel: 'web',
        chatID: 'chat-1',
        label: 'Main',
        running: false,
        lastActive: '2026-12-07T00:00:00Z',
        preview: '',
        status: 'idle',
        isCurrent: true,
      },
    ]
    mocks.activeSession = { channel: 'web', chatID: 'chat-1' }
  })

  it('hides gracefully when idle or only foreground reply is running', () => {
    mocks.sessions[0] = { ...mocks.sessions[0], running: true, status: 'running' }
    renderWithProviders(<DynamicIsland onOpenTasks={vi.fn()} />)
    expect(screen.queryByTestId('dynamic-island')).not.toBeInTheDocument()
  })

  it('shows command name when a single background task is running', () => {
    mocks.bgTasks = [
      {
        id: 'bg-1',
        command: 'npm run dev',
        status: 'running',
        startedAt: new Date(Date.now() - 8_000).toISOString(),
        exitCode: 0,
      },
    ]
    renderWithProviders(<DynamicIsland onOpenTasks={vi.fn()} />)
    const island = screen.getByTestId('dynamic-island')
    expect(island.textContent).toContain('npm run dev')
  })

  it('shows running background task + subagent count and opens tasks panel on click', () => {
    mocks.bgTasks = [
      {
        id: 'bg-1',
        command: 'npm test',
        status: 'running',
        startedAt: new Date(Date.now() - 14_000).toISOString(),
        exitCode: 0,
      },
    ]
    mocks.sessions = [
      {
        channel: 'web',
        chatID: 'chat-1',
        label: 'Main',
        running: false,
        lastActive: '2026-12-07T00:00:00Z',
        preview: '',
        status: 'idle',
        isCurrent: true,
        children: [
          {
            channel: 'web',
            chatID: 'sub-1',
            label: 'explore',
            running: true,
            status: 'running',
            role: 'explore',
            lastActive: '2026-12-07T00:00:00Z',
            preview: '',
            isCurrent: false,
          },
        ],
      },
    ]
    const onOpenTasks = vi.fn()
    renderWithProviders(<DynamicIsland onOpenTasks={onOpenTasks} />)
    const island = screen.getByTestId('dynamic-island')
    expect(island).toBeInTheDocument()
    expect(island.textContent).toContain('2')
    expect(screen.getByTestId('dynamic-island-elapsed').textContent).toMatch(/^\d+s$/)

    fireEvent.click(island)
    expect(onOpenTasks).toHaveBeenCalledTimes(1)
  })

  it('formats elapsed seconds cleanly', () => {
    expect(formatIslandElapsed(0)).toBe('0s')
    expect(formatIslandElapsed(14)).toBe('14s')
    expect(formatIslandElapsed(60)).toBe('1m')
    expect(formatIslandElapsed(84)).toBe('1m 24s')
  })
})

describe('FoldedToolGroup V4 Precision (timeline rail + inline diff stats)', () => {
  const makeTool = (over: Partial<WebToolProgress>): WebToolProgress => ({
    name: 'Shell',
    label: 'Shell: echo hi',
    status: 'done',
    elapsedMs: 120,
    summary: '',
    detail: '',
    args: '',
    toolHints: '',
    ...over,
  })

  it('extracts +N -M diff stats from ApplyPatch unified diff toolHints', () => {
    const tool = makeTool({
      name: 'ApplyPatch',
      label: 'ApplyPatch: docs/ONCALL.md',
      toolHints: '```diff\n--- a/docs/ONCALL.md\n+++ b/docs/ONCALL.md\n@@ -1,2 +1,4 @@\n ctx\n-old line\n+new line 1\n+new line 2\n+new line 3\n```',
    })
    expect(extractToolDiffStats(tool)).toEqual({ adds: 3, dels: 1 })
  })

  it('renders 1px timeline rail with semantic status node and inline +N -M badges', () => {
    const tools: WebToolProgress[] = [
      makeTool({
        name: 'ApplyPatch',
        label: 'ApplyPatch: docs/ONCALL.md',
        status: 'done',
        toolHints: '```diff\n--- a/docs/ONCALL.md\n+++ b/docs/ONCALL.md\n@@ -1,2 +1,3 @@\n-old\n+new1\n+new2\n```',
      }),
      makeTool({
        name: 'Shell',
        label: 'Shell: check-backup.sh',
        status: 'error',
      }),
    ]
    renderWithProviders(<FoldedToolGroup tools={tools} />)
    expect(screen.getByTestId('tool-timeline-rail')).toBeInTheDocument()
    expect(screen.getByTestId('tool-timeline-node')).toHaveAttribute('data-node-status', 'error')
    expect(screen.getByTestId('tool-pill-diff-adds')).toHaveTextContent('+2')
    expect(screen.getByTestId('tool-pill-diff-dels')).toHaveTextContent('-1')
  })
})
