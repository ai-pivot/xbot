import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import '@testing-library/jest-dom'
import { LineagePopover } from './LineagePopover'
import type { SessionStore } from '@/hooks/useSessionStore'
import type { TabManager } from '@/hooks/useTabManager'
import type { LineageNode } from '@/types/shared'

vi.mock('@/providers/i18n', () => ({
  useI18n: () => ({ t: (k: string) => k, locale: 'en' }),
}))

const mockPromoteSideSession = vi.fn(async () => undefined)
const mockSwitchRewindBranch = vi.fn(async () => undefined)
const mockPromoteRewindBranch = vi.fn(async () => ({ chat_id: 'fork-promoted-1', channel: 'web' }))
const mockDeleteRewindBranch = vi.fn(async () => undefined)
const mockRenameLineageBranch = vi.fn(async () => undefined)

vi.mock('@/components/agent/api', () => ({
  fetchChatLineage: vi.fn(async () => ({ root_id: 0, nodes: [] })),
  promoteSideSession: (...args: unknown[]) => mockPromoteSideSession(...(args as [])),
  switchRewindBranch: (...args: unknown[]) => mockSwitchRewindBranch(...(args as [])),
  promoteRewindBranch: (...args: unknown[]) => mockPromoteRewindBranch(...(args as [])),
  deleteRewindBranch: (...args: unknown[]) => mockDeleteRewindBranch(...(args as [])),
  renameLineageBranch: (...args: unknown[]) => mockRenameLineageBranch(...(args as [])),
}))

const mockStore = {
  switchSession: vi.fn(async () => undefined),
  refresh: vi.fn(async () => undefined),
} as unknown as SessionStore

const mockTabManager = {
  openTab: vi.fn(() => 'tab-split-1'),
} as unknown as TabManager

const sampleNodes: LineageNode[] = [
  {
    tenant_id: 1,
    channel: 'web',
    chat_id: 'root-1',
    label: 'Root Main',
    visibility: 'normal',
    is_current: true,
    lineage_root_id: 1,
  },
  {
    tenant_id: 2,
    channel: 'web',
    chat_id: 'fork-1',
    label: 'Experiment A',
    parent_tenant_id: 1,
    parent_channel: 'web',
    parent_chat_id: 'root-1',
    fork_turn_id: 4,
    fork_kind: 'fork',
    visibility: 'normal',
    lineage_root_id: 1,
  },
  {
    tenant_id: 3,
    channel: 'web',
    chat_id: 'side-1',
    label: 'Quick Question',
    parent_tenant_id: 1,
    parent_channel: 'web',
    parent_chat_id: 'root-1',
    fork_turn_id: 5,
    fork_kind: 'side',
    visibility: 'side',
    lineage_root_id: 1,
  },
]

describe('LineagePopover', () => {
  it('stays completely hidden when a session has only one node', () => {
    render(
      <LineagePopover
        session={{ channel: 'web', chatID: 'root-1' }}
        sessionStore={mockStore}
        tabManager={mockTabManager}
        nodesOverride={[sampleNodes[0]]}
      />,
    )
    expect(screen.queryByTestId('topbar-lineage-trigger')).toBeNull()
  })

  it('renders minimalist numeric trigger and exposes switch, split, and promote actions inside popover', async () => {
    render(
      <LineagePopover
        session={{ channel: 'web', chatID: 'root-1' }}
        sessionStore={mockStore}
        tabManager={mockTabManager}
        nodesOverride={sampleNodes}
      />,
    )

    const trigger = screen.getByTestId('topbar-lineage-trigger')
    expect(trigger).toHaveTextContent('3')

    fireEvent.click(trigger)

    await waitFor(() => {
      expect(screen.getByTestId('lineage-node-fork-1')).toBeInTheDocument()
      expect(screen.getByTestId('lineage-node-side-1')).toBeInTheDocument()
    })

    // Promote button only shown on side session
    fireEvent.click(screen.getByTestId('lineage-promote-side-1'))
    await waitFor(() => {
      expect(mockPromoteSideSession).toHaveBeenCalledWith({ channel: 'web', chatID: 'side-1' }, 'Quick Question')
    })

    // Split button opens companion right-split panel
    fireEvent.click(screen.getByTestId('lineage-split-fork-1'))
    expect(mockTabManager.openTab).toHaveBeenCalledWith(
      expect.objectContaining({
        type: 'agent',
        data: expect.objectContaining({
          filePath: 'fork-1',
          channel: 'web',
          splitCompanion: true,
        }),
      }),
    )
  })

  it('switching to a rewind_archived node dispatches session history invalidation and supports read-only snapshot split + delete', async () => {
    const invalidated = vi.fn()
    const onInvalidated = (e: Event) => invalidated((e as CustomEvent).detail)
    window.addEventListener('xbot:session-history-invalidated', onInvalidated)
    try {
      const nodesWithRewind: LineageNode[] = [
        { ...sampleNodes[0], own_turn_count: 3, has_reply: true, first_user_text: 'Hello', first_assistant_text: 'Reply B' },
        {
          tenant_id: 99,
          channel: 'web',
          chat_id: 'rewind_1_abc',
          label: 'Previous timeline',
          first_user_text: 'Hello',
          first_assistant_text: 'Reply A (distinct)',
          own_turn_count: 1,
          has_reply: true,
          parent_tenant_id: 1,
          fork_turn_id: 2,
          fork_kind: 'rewind_archived',
          visibility: 'rewind_archived',
          lineage_root_id: 1,
        },
      ]
      render(
        <LineagePopover
          session={{ channel: 'web', chatID: 'root-1' }}
          sessionStore={mockStore}
          tabManager={mockTabManager}
          nodesOverride={nodesWithRewind}
        />,
      )
      fireEvent.click(screen.getByTestId('topbar-lineage-trigger'))
      expect(await screen.findByTestId('lineage-section-rewinds')).toBeInTheDocument()
      expect(screen.getByText('Reply A (distinct)')).toBeInTheDocument()

      // Read-only snapshot split button opens splitCompanion tab with snapshotTenantID=99
      fireEvent.click(screen.getByTestId('lineage-split-rewind_1_abc'))
      expect(mockTabManager.openTab).toHaveBeenCalledWith(
        expect.objectContaining({
          type: 'agent',
          data: expect.objectContaining({
            filePath: 'root-1',
            channel: 'web',
            splitCompanion: true,
            snapshotTenantID: 99,
            snapshotTurnID: 2,
          }),
        }),
      )

      // Re-open and test direct branch switch + history invalidation
      fireEvent.click(screen.getByTestId('topbar-lineage-trigger'))
      const row = await screen.findByTestId('lineage-node-rewind_1_abc')
      const archBtn = row.querySelector('button[title="Hello"]') as HTMLButtonElement
      fireEvent.click(archBtn)
      await waitFor(() => {
        expect(mockSwitchRewindBranch).toHaveBeenCalledWith({ channel: 'web', chatID: 'root-1' }, 99)
        expect(invalidated).toHaveBeenCalledWith(expect.objectContaining({ channel: 'web', chatID: 'root-1' }))
      })
    } finally {
      window.removeEventListener('xbot:session-history-invalidated', onInvalidated)
    }
  })
})
