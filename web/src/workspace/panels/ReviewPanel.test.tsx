import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, waitFor } from '@testing-library/react'
import { ReviewPanelContent } from './ReviewPanel'
import { MobileReviewSheet } from './MobileReviewSheet'
import { WorkspaceActionsContext, type WorkspaceActions } from '@/workspace/workspaceActions'

const mockWsActions: WorkspaceActions = {
  hasOpener: true,
  openFile: vi.fn(() => true),
  openDiff: vi.fn(() => true),
  openReview: vi.fn(() => true),
  openBackgroundTask: vi.fn(() => true),
}

describe('ReviewPanelContent full-context expansion', () => {
  let fetchSpy: ReturnType<typeof vi.spyOn>

  beforeEach(() => {
    const fullLines = Array.from({ length: 60 }, (_, i) => `line ${i + 1} content`)
    fullLines[3] = 'line 4 UPDATED'

    fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => {
      // Exact server writeJSON envelope: { ok: true, data: { available, after, ... } }
      return new Response(
        JSON.stringify({
          ok: true,
          data: {
            available: true,
            source: 'workspace_disk',
            path: '/home/smith/demo.md',
            after: fullLines.join('\n'),
          },
          error: null,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      )
    })
  })

  afterEach(() => {
    fetchSpy.mockRestore()
  })

  it('unwraps { ok, data } envelope and renders expandable +N more lines / +10 gap controls', async () => {
    const diff = [
      '--- a/home/smith/demo.md',
      '+++ b/home/smith/demo.md',
      '@@ -1,6 +1,6 @@',
      ' line 1 content',
      ' line 2 content',
      ' line 3 content',
      '-line 4 old',
      '+line 4 UPDATED',
      ' line 5 content',
      ' line 6 content',
    ].join('\n')

    render(
      <WorkspaceActionsContext.Provider value={mockWsActions}>
        <ReviewPanelContent
          turnLabel="测试修改"
          channel="web"
          chatID="chat-test-1"
          turnID={9}
          totalAdded={1}
          totalRemoved={1}
          files={[
            {
              path: '/home/smith/demo.md',
              displayPath: 'demo.md',
              fileName: 'demo.md',
              dirPath: '',
              added: 1,
              removed: 1,
              diff,
            },
          ]}
        />
      </WorkspaceActionsContext.Provider>,
    )

    // Wait for /api/turn-diff fetch to upgrade into ExpandableReviewDiff
    const expandable = await screen.findByTestId('review-expandable-diff')
    expect(expandable.textContent).toContain('+54 more lines')

    // Click +10 ↓ to reveal 10 more lines downward
    fireEvent.click(screen.getByTestId('review-gap-expand-down'))
    await waitFor(() => {
      expect(expandable.textContent).toContain('line 16 content')
      expect(expandable.textContent).toContain('+44 more lines')
    })
  })
})

describe('MobileReviewSheet drag-to-dismiss', () => {
  it('calls onClose after dragging the handle downward past threshold', async () => {
    const onClose = vi.fn()
    render(
      <WorkspaceActionsContext.Provider value={mockWsActions}>
        <MobileReviewSheet
          title="Review"
          files={[]}
          totalAdded={0}
          totalRemoved={0}
          closeLabel="Close"
          onClose={onClose}
        />
      </WorkspaceActionsContext.Provider>,
    )

    const handle = screen.getByTestId('mobile-review-drag-handle')
    fireEvent.pointerDown(handle, { pointerId: 1, clientY: 100 })
    fireEvent.pointerMove(handle, { pointerId: 1, clientY: 260 })
    fireEvent.pointerUp(handle, { pointerId: 1, clientY: 260 })

    await waitFor(() => expect(onClose).toHaveBeenCalledTimes(1), { timeout: 1000 })
  })
})
