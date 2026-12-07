import { fireEvent, screen, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import '@testing-library/jest-dom'

import { clearWebCaches, sessionCacheKey, setLastSeq, setServerEpoch } from '@/lib/webCache'

import { renderWithProviders } from '@/test-utils'
import { TooltipProvider } from '@/components/ui/tooltip'
import { ContextRing, formatTokensAsK } from './ContextRing'
import { thinkingModeLabel, thinkingModeToStep, thinkingStepToMode } from './ThinkingModeControl'
import { TodoPullOut } from './TodoPullOut'

describe('composer controls', () => {
  it('formats context usage in K and exposes percentage plus used/available values', () => {
    expect(formatTokensAsK(0)).toBe('0K')
    expect(formatTokensAsK(1250)).toBe('1.3K')
    renderWithProviders(
      <TooltipProvider>
        <ContextRing
          available
          promptTokens={160_000}
          maxContext={200_000}
          usagePercent={80}
        />
      </TooltipProvider>,
    )
    const ring = screen.getByTestId('context-ring')
    expect(ring).toHaveAccessibleName('80% · 160K / 200K')
    expect(ring.querySelector('circle:last-child')).toHaveClass('text-status-error')
  })

  it('shows an empty neutral ring while usage is unknown', () => {
    renderWithProviders(
      <TooltipProvider>
        <ContextRing
          available={false}
          promptTokens={0}
          maxContext={200_000}
          usagePercent={null}
        />
      </TooltipProvider>,
    )

    const ring = screen.getByTestId('context-ring')
    expect(ring).toHaveAccessibleName('Unknown / 200K')
    expect(ring.querySelectorAll('circle')).toHaveLength(1)
  })

  it('keeps the real over-limit percentage while capping the drawn ring', () => {
    renderWithProviders(
      <TooltipProvider>
        <ContextRing
          available
          promptTokens={250_000}
          maxContext={200_000}
          usagePercent={125}
        />
      </TooltipProvider>,
    )

    const ring = screen.getByTestId('context-ring')
    expect(ring).toHaveAccessibleName('125% · 250K / 200K')
    expect(ring.querySelector('circle:last-child')).toHaveAttribute('stroke-dashoffset', '0')
  })

  it('maps all four think positions and preserves the legacy enabled value', () => {
    expect([0, 1, 2, 3].map(thinkingStepToMode)).toEqual(['disabled', '', 'think', 'think-max'])
    expect(thinkingModeToStep('enabled')).toBe(2)
    expect(thinkingModeLabel('enabled')).toBe('think+')
    expect(thinkingModeLabel('think-max')).toBe('think++')
  })

  it('shows only the compact TODO toolbar until expanded, then folds without unmounting', () => {
    renderWithProviders(
      <TodoPullOut
        todoState={{
          todos: [
            { text: 'done task', status: "done" },
            { text: 'current task', status: "pending" },
          ],
          doneCount: 1,
          total: 2,
          currentTask: { text: 'current task', status: "pending" },
        }}
      />,
    )

    const button = screen.getByRole('button')
    expect(button).toHaveAttribute('aria-expanded', 'false')
    expect(button).toHaveTextContent('current task')
    expect(screen.getByText('done task').closest('.fold-container')).toHaveAttribute('data-state', 'closed')

    fireEvent.click(button)
    expect(button).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByText('done task')).toBeInTheDocument()
    expect(screen.getByText('done task').closest('.fold-container')).toHaveAttribute('data-state', 'open')

    fireEvent.click(button)
    expect(button).toHaveAttribute('aria-expanded', 'false')
    expect(screen.getByText('done task').closest('[aria-hidden]')).toHaveAttribute('aria-hidden', 'true')
  })
})

describe('telemetry radar popover', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
    clearWebCaches()
  })

  it('opens TelemetryRadarPopover on ContextRing click with epoch, seq, and /api/timeline blocks', async () => {
    clearWebCaches()
    const key = sessionCacheKey('web', 'chat_radar')
    setServerEpoch(key, 'ep99887766')
    setLastSeq(key, 17)

    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url.startsWith('/api/timeline/detail')) {
        return new Response(JSON.stringify({
          ok: true,
          data: {
            block: {
              seq: 42,
              turn_id: 7,
              iteration: 3,
              block_kind: 'compaction',
              summary_json: '{"summary":"Compressed context after iter 3"}',
              detail_json: '{"full":"Detailed compaction block #42"}',
              created_at: '2026-12-06T05:00:00Z',
            },
            server_epoch: 'ep99887766',
          },
          error: null,
        }), { status: 200, headers: { 'Content-Type': 'application/json' } })
      }
      return new Response(JSON.stringify({
        ok: true,
        data: {
          blocks: [
            {
              seq: 42,
              turn_id: 7,
              iteration: 3,
              block_kind: 'compaction',
              summary_json: '{"summary":"Compressed context after iter 3"}',
              created_at: '2026-12-06T05:00:00Z',
            },
          ],
          has_more: false,
          head_seq: 42,
          server_epoch: 'ep99887766',
        },
        error: null,
      }), { status: 200, headers: { 'Content-Type': 'application/json' } })
    }))

    renderWithProviders(
      <TooltipProvider>
        <ContextRing
          available
          promptTokens={90_000}
          maxContext={200_000}
          usagePercent={45}
          channel="web"
          chatID="chat_radar"
        />
      </TooltipProvider>,
    )

    fireEvent.click(screen.getByTestId('context-ring'))
    const radar = await screen.findByTestId('telemetry-radar-popover')
    expect(radar).toHaveTextContent('SERVER EPOCH')
    expect(radar).toHaveTextContent('ep998877')
    expect(radar).toHaveTextContent('#17')
    const blockBtn = await screen.findByText('Compressed context after iter 3')
    fireEvent.click(blockBtn)
    await waitFor(() => expect(radar).toHaveTextContent('Detailed compaction block #42'))
  })

  it('opens TelemetryRadarPopover on touch devices without nested Tooltip Popover conflict', async () => {
    const origMatchMedia = window.matchMedia
    window.matchMedia = vi.fn().mockImplementation((query: string) => ({
      matches: query.includes('pointer: coarse') || query.includes('hover: none'),
      media: query,
      onchange: null,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      addListener: vi.fn(),
      removeListener: vi.fn(),
      dispatchEvent: vi.fn(),
    })) as unknown as typeof window.matchMedia

    vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({
      ok: true,
      result: { blocks: [], has_more: false, head_seq: 1, server_epoch: 'ep11223344' },
      error: null,
    }), { status: 200, headers: { 'Content-Type': 'application/json' } })))

    try {
      renderWithProviders(
        <TooltipProvider>
          <ContextRing
            available
            promptTokens={64_000}
            maxContext={200_000}
            usagePercent={32}
            channel="web"
            chatID="chat_touch"
          />
        </TooltipProvider>,
      )

      fireEvent.click(screen.getByTestId('context-ring'))
      const radar = await screen.findByTestId('telemetry-radar-popover')
      expect(radar).toHaveTextContent('CAUSAL TELEMETRY RADAR')
    } finally {
      window.matchMedia = origMatchMedia
    }
  })
})
