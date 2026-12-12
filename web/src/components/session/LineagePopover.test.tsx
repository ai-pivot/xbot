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

vi.mock('@/components/agent/api', () => ({
  fetchChatLineage: vi.fn(async () => ({ root_id: 0, nodes: [] })),
  promoteSideSession: (...args: unknown[]) => mockPromoteSideSession(...(args as [])),
  switchRewindBranch: (...args: unknown[]) => mockSwitchRewindBranch(...(args as [])),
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
})
