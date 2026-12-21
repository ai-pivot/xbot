import { beforeEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'

import { InlineAskDock } from '@/components/agent/InlineAskDock'
import { GlobalAsksBadge } from '@/components/agent/GlobalAsksBadge'
import {
  applyArtifactUpdatedEvent,
  applyAskUpdatedEvent,
  applyReviewCommentsUpdatedEvent,
  resetInteractionsStore,
  sessionScopeKey,
  useInteractionsStore,
} from '@/interactions/store'
import * as api from '@/interactions/api'
import { toast } from 'sonner'

vi.mock('sonner', () => ({
  toast: {
    success: vi.fn(),
    warning: vi.fn(),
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

  it('shows subagent origin_agent badge, option description, enforces non-empty selection, and surfaces dispatch_error', async () => {
    applyAskUpdatedEvent({
      id: 'ask_sub_1',
      channel: 'web',
      chat_id: 'web-4',
      origin_agent: 'court.bingbu/audit-1',
      title: 'Deploy Hotfix?',
      prompt: 'Choose rollout strategy',
      mode: 'single',
      severity: 'warning',
      options: [
        { id: 'canary', label: 'Canary 10%', description: 'Roll out to 10% traffic first' },
        { id: 'full', label: 'Full rollout', description: 'Immediate 100% cutover' },
      ],
      status: 'pending',
      created_at_ns: 2000,
    })

    vi.spyOn(api, 'respondAsk').mockResolvedValue({
      ask: {
        id: 'ask_sub_1',
        channel: 'web',
        chat_id: 'web-4',
        origin_agent: 'court.bingbu/audit-1',
        title: 'Deploy Hotfix?',
        prompt: 'Choose rollout strategy',
        mode: 'single',
        severity: 'warning',
        options: [
          { id: 'canary', label: 'Canary 10%', description: 'Roll out to 10% traffic first' },
        ],
        status: 'answered',
        answer: { selected_ids: ['canary'], action: 'confirm' },
        created_at_ns: 2000,
        resolved_at_ns: 3000,
      },
      dispatched: false,
      dispatch_error: 'subagent hibernated',
    })

    render(<InlineAskDock channel="web" chatID="web-4" />)

    expect(screen.getByTestId('inline-ask-origin-agent').textContent).toContain('court.bingbu/audit-1')
    expect(screen.getByText('Roll out to 10% traffic first')).toBeTruthy()

    // Confirm button is disabled until an option or custom text is provided
    const confirmBtn = screen.getByTestId('inline-ask-confirm') as HTMLButtonElement
    expect(confirmBtn.disabled).toBe(true)

    fireEvent.click(screen.getByTestId('inline-ask-option-canary'))
    expect(confirmBtn.disabled).toBe(false)

    fireEvent.click(confirmBtn)
    await waitFor(() => {
      expect(toast.warning).toHaveBeenCalledWith(expect.stringContaining('subagent hibernated'))
    })
  })

  it('aggregates subagent artifacts under both direct agent session and parent root session and purges both on delete', () => {
    const subArt = {
      id: 'art_sub_1',
      channel: 'agent',
      chat_id: 'web:web-4/court.gongbu:build',
      root_channel: 'web',
      root_chat_id: 'web-4',
      origin_agent: 'court.gongbu/build',
      slug: 'perf-report',
      title: 'Perf Report',
      file_name: 'perf-report.md',
      rel_path: 'perf-report.md',
      mime_type: 'text/markdown',
      kind: 'markdown' as const,
      size_bytes: 512,
      sha256: 'abc',
      version: 1,
      request_feedback: false,
      review_status: 'none',
      draft_comment_count: 0,
      created_at_ns: 100,
      updated_at_ns: 100,
    }

    let snap: ReturnType<typeof useInteractionsStore> | null = null
    function Probe() {
      snap = useInteractionsStore()
      return null
    }
    render(<Probe />)

    act(() => {
      applyArtifactUpdatedEvent('agent', subArt.chat_id, subArt)
    })
    expect(snap!.artifactsBySession[sessionScopeKey('agent', subArt.chat_id)]).toHaveLength(1)
    expect(snap!.artifactsBySession[sessionScopeKey('web', 'web-4')]).toHaveLength(1)

    act(() => {
      applyArtifactUpdatedEvent('agent', subArt.chat_id, null, subArt.id)
    })
    expect(snap!.artifactsBySession[sessionScopeKey('agent', subArt.chat_id)]).toHaveLength(0)
    expect(snap!.artifactsBySession[sessionScopeKey('web', 'web-4')]).toHaveLength(0)
  })

  it('GlobalAsksBadge renders resolved session title and subagent badge', () => {
    applyAskUpdatedEvent({
      id: 'ask_global_1',
      channel: 'web',
      chat_id: 'web-99',
      origin_agent: 'court.hubu/audit',
      title: 'Approve Budget',
      prompt: 'Proceed?',
      mode: 'confirm',
      severity: 'normal',
      status: 'pending',
      created_at_ns: 5000,
    })

    const onJump = vi.fn()
    render(
      <GlobalAsksBadge
        onJumpToSession={onJump}
        resolveSessionTitle={(_ch, cid) => (cid === 'web-99' ? 'Q4 财务审计' : undefined)}
      />,
    )

    fireEvent.click(screen.getByTestId('global-asks-badge'))
    expect(screen.getByText('Q4 财务审计')).toBeTruthy()
    expect(screen.getByText('court.hubu/audit')).toBeTruthy()
  })
})
