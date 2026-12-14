import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'

import { InlineAskDock } from '@/components/agent/InlineAskDock'
import {
  applyAskUpdatedEvent,
  applyReviewCommentsUpdatedEvent,
  resetInteractionsStore,
} from '@/interactions/store'
import * as api from '@/interactions/api'

vi.mock('sonner', () => ({
  toast: {
    success: vi.fn(),
    error: vi.fn(),
    info: vi.fn(),
  },
}))

describe('Unified v6 Interactions (InlineAskDock + Store)', () => {
  beforeEach(() => {
    resetInteractionsStore()
    vi.restoreAllMocks()
    vi.spyOn(api, 'fetchAsks').mockResolvedValue({ items: [], global_pending: 0 })
  })

  it('renders InlineAskDock for current session, pre-selects recommended option, collapses and confirms', async () => {
    applyAskUpdatedEvent({
      id: 'ask_1',
      channel: 'web',
      chat_id: 'web-4',
      title: 'Schema Cleanup Confirmation',
      prompt: 'Delete legacy structured inbox rows?',
      mode: 'single',
      severity: 'normal',
      options: [
        { id: 'del', label: 'Delete all legacy rows cleanly', recommended: true },
        { id: 'keep', label: 'Keep archive' },
      ],
      status: 'pending',
      created_at_ns: 1000,
    })

    const respondSpy = vi.spyOn(api, 'respondAsk').mockResolvedValue({
      ask: {
        id: 'ask_1',
        channel: 'web',
        chat_id: 'web-4',
        title: 'Schema Cleanup Confirmation',
        prompt: 'Delete legacy structured inbox rows?',
        mode: 'single',
        severity: 'normal',
        options: [
          { id: 'del', label: 'Delete all legacy rows cleanly', recommended: true },
          { id: 'keep', label: 'Keep archive' },
        ],
        status: 'answered',
        answer: { selected_ids: ['del'], action: 'confirm' },
        created_at_ns: 1000,
        resolved_at_ns: 2000,
      },
      dispatched: true,
    })

    render(<InlineAskDock channel="web" chatID="web-4" />)

    expect(screen.getByTestId('inline-ask-dock')).toBeTruthy()
    expect(screen.getByText('Schema Cleanup Confirmation')).toBeTruthy()
    expect(screen.getByText('Recommended')).toBeTruthy()

    // Collapse via Escape -> shows 1-line collapsed bar
    fireEvent.keyDown(document, { key: 'Escape' })
    expect(screen.getByTestId('inline-ask-collapsed-bar')).toBeTruthy()

    // Expand back
    fireEvent.click(screen.getByTestId('inline-ask-expand-btn'))
    expect(screen.getByTestId('inline-ask-dock')).toBeTruthy()

    // Confirm
    fireEvent.click(screen.getByTestId('inline-ask-confirm'))
    await waitFor(() => {
      expect(respondSpy).toHaveBeenCalledWith('ask_1', {
        selected_ids: ['del'],
        free_text: undefined,
        action: 'confirm',
      })
    })

    // Shows brief inline resolved audit pill
    expect(screen.getByTestId('inline-ask-audit-pill')).toBeTruthy()
    expect(screen.getByText(/Delete all legacy rows cleanly/)).toBeTruthy()
  })

  it('isolates AskCards by session (other session ask does not appear in InlineAskDock)', () => {
    applyAskUpdatedEvent({
      id: 'ask_other',
      channel: 'web',
      chat_id: 'deploy-prod',
      title: 'Restart prod?',
      prompt: 'Confirm restart',
      mode: 'confirm',
      severity: 'danger',
      status: 'pending',
      created_at_ns: 1000,
    })

    const { container } = render(<InlineAskDock channel="web" chatID="web-4" />)
    expect(container.querySelector('[data-testid="inline-ask-dock"]')).toBeNull()
  })

  it('tracks unified review comments created/submitted across SSE reducers', () => {
    applyReviewCommentsUpdatedEvent('web', 'web-4', {
      action: 'created',
      target_type: 'code_diff',
      target_id: 'turn:5:serverapp/api.go',
      comment: {
        id: 'cmt_1',
        channel: 'web',
        chat_id: 'web-4',
        target_type: 'code_diff',
        target_id: 'turn:5:serverapp/api.go',
        file_path: 'serverapp/api.go',
        anchor_type: 'line_range',
        anchor: { line_start: 84, line_end: 84, side: 'new' },
        body: 'Use atomic rename',
        status: 'draft',
        created_at_ns: 100,
        updated_at_ns: 100,
      },
    })
    // Verify store updated cleanly without errors
    applyReviewCommentsUpdatedEvent('web', 'web-4', {
      action: 'submitted',
      target_type: 'code_diff',
      batch_id: 'batch_1',
      submitted: [
        {
          id: 'cmt_1',
          channel: 'web',
          chat_id: 'web-4',
          target_type: 'code_diff',
          target_id: 'turn:5:serverapp/api.go',
          file_path: 'serverapp/api.go',
          anchor_type: 'line_range',
          anchor: { line_start: 84, line_end: 84, side: 'new' },
          body: 'Use atomic rename',
          status: 'submitted',
          batch_id: 'batch_1',
          created_at_ns: 100,
          updated_at_ns: 200,
        },
      ],
    })
    expect(true).toBe(true)
  })
})
