import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, waitFor } from '@testing-library/react'
import { TurnFooter, formatRelativeTime } from './TurnFooter'
import { aggregateTurnDiffs } from './turnDiffSummary'
import { _resetFeedbackStoreForTests } from './feedbackStore'
import { ToolSessionContext } from './ToolSessionContext'
import { WorkspaceActionsContext, type WorkspaceActions } from '@/workspace/workspaceActions'
import { CwdContext } from '@/providers/CwdProvider'
import type { ChatMessage, WebIteration, WebToolProgress } from '@/types/shared'

function makeTool(over: Partial<WebToolProgress>): WebToolProgress {
  return {
    name: 'FileReplace',
    label: 'edit',
    status: 'done',
    elapsedMs: 10,
    summary: '',
    detail: '',
    args: '',
    toolHints: '',
    ...over,
  }
}

function makeMsg(over: Partial<ChatMessage> = {}): ChatMessage {
  return {
    id: 'msg-1',
    role: 'assistant',
    content: 'Here is the fix.',
    iterations: [],
    timestamp: new Date(Date.now() - 4 * 60_000).toISOString(),
    isPartial: false,
    turnID: 17,
    ...over,
  }
}

const DIFF_A = [
  '```diff',
  '--- a/workspace/src/foo.ts',
  '+++ b/workspace/src/foo.ts',
  '@@ -1,2 +1,3 @@',
  ' const a = 1',
  '-const b = 2',
  '+const b = 3',
  '+const c = 4',
  '```',
].join('\n')

const DIFF_B = [
  '```diff',
  '--- a/workspace/src/bar.ts',
  '+++ b/workspace/src/bar.ts',
  '@@ -1 +1,3 @@',
  ' export const x = 1',
  '+export const y = 2',
  '+export const z = 3',
  '```',
].join('\n')

const DIFF_A_SECOND = [
  '```diff',
  '--- a/workspace/src/foo.ts',
  '+++ b/workspace/src/foo.ts',
  '@@ -5 +5,2 @@',
  ' const d = 5',
  '+const e = 6',
  '```',
].join('\n')

describe('aggregateTurnDiffs', () => {
  it('merges multiple edits to the same file and strips cwd prefix', () => {
    const iterations: WebIteration[] = [
      {
        iteration: 1,
        content: '',
        reasoning: '',
        toolCount: 2,
        tools: [
          makeTool({ label: 'edit foo', toolHints: DIFF_A }),
          makeTool({ label: 'edit bar', toolHints: DIFF_B }),
        ],
      },
      {
        iteration: 2,
        content: '',
        reasoning: '',
        toolCount: 1,
        tools: [
          makeTool({ label: 'edit foo again', toolHints: DIFF_A_SECOND }),
        ],
      },
    ]

    const summary = aggregateTurnDiffs(iterations, 'workspace')
    expect(summary.files).toHaveLength(2)
    expect(summary.files[0]).toMatchObject({
      path: 'workspace/src/foo.ts',
      displayPath: 'src/foo.ts',
      fileName: 'foo.ts',
      dirPath: 'src',
      added: 3,
      removed: 1,
    })
    expect(summary.files[1]).toMatchObject({
      path: 'workspace/src/bar.ts',
      displayPath: 'src/bar.ts',
      fileName: 'bar.ts',
      dirPath: 'src',
      added: 2,
      removed: 0,
    })
    expect(summary.totalAdded).toBe(5)
    expect(summary.totalRemoved).toBe(1)
  })
})

describe('formatRelativeTime', () => {
  it('formats seconds, minutes, hours, and days', () => {
    const now = Date.UTC(2026, 11, 7, 18, 0, 0)
    expect(formatRelativeTime(new Date(now - 10_000).toISOString(), now)).toBe('刚刚')
    expect(formatRelativeTime(new Date(now - 4 * 60_000).toISOString(), now)).toBe('4m ago')
    expect(formatRelativeTime(new Date(now - 3 * 3600_000).toISOString(), now)).toBe('3h ago')
    expect(formatRelativeTime(new Date(now - 2 * 86400_000).toISOString(), now)).toBe('2d ago')
  })
})

describe('TurnFooter', () => {
  const openReview = vi.fn(() => true)
  const wsActions: WorkspaceActions = {
    hasOpener: true,
    openFile: vi.fn(() => true),
    openDiff: vi.fn(() => true),
    openReview,
    openBackgroundTask: vi.fn(() => true),
  }

  let fetchSpy: ReturnType<typeof vi.spyOn>

  beforeEach(() => {
    _resetFeedbackStoreForTests()
    openReview.mockClear()
    fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
      if (url.startsWith('/api/feedback') && (!init?.method || init.method === 'GET')) {
        return new Response(JSON.stringify({ ratings: {} }), { status: 200 })
      }
      if (url === '/api/feedback' && init?.method === 'POST') {
        return new Response(JSON.stringify({ ok: true }), { status: 200 })
      }
      return new Response('{}', { status: 404 })
    })
  })

  afterEach(() => {
    fetchSpy.mockRestore()
  })

  function renderFooter(message: ChatMessage, promptText = 'fix the jump') {
    return render(
      <CwdContext.Provider value={{ cwd: 'workspace', setCwd: vi.fn(), loading: false, resetCwd: vi.fn() } as never}>
        <ToolSessionContext.Provider value={{ channel: 'web', chatID: 'chat-42' }}>
          <WorkspaceActionsContext.Provider value={wsActions}>
            <TurnFooter message={message} promptText={promptText} />
          </WorkspaceActionsContext.Provider>
        </ToolSessionContext.Provider>
      </CwdContext.Provider>,
    )
  }

  it('renders changed files card, expands list, and opens split Review panel on click', () => {
    const msg = makeMsg({
      iterations: [
        {
          iteration: 1,
          content: '',
          reasoning: '',
          toolCount: 2,
          tools: [
            makeTool({ label: 'edit foo', toolHints: DIFF_A }),
            makeTool({ label: 'edit bar', toolHints: DIFF_B }),
          ],
        },
      ],
    })

    renderFooter(msg, '请修复高度跳变')

    const card = screen.getByTestId('turn-changed-files')
    expect(card.textContent).toContain('2 files changed')
    expect(card.textContent).toContain('+4')
    expect(card.textContent).toContain('-1')

    // Click Review button directly
    fireEvent.click(screen.getByTestId('turn-review-btn'))
    expect(openReview).toHaveBeenCalledWith(
      expect.objectContaining({
        turnLabel: '请修复高度跳变',
        totalAdded: 4,
        totalRemoved: 1,
        split: true,
      }),
    )

    // Expand file list and click specific file
    fireEvent.click(screen.getByTestId('turn-changed-files-toggle'))
    const rows = screen.getAllByTestId('turn-changed-file-row')
    expect(rows).toHaveLength(2)
    fireEvent.click(rows[1])
    expect(openReview).toHaveBeenLastCalledWith(
      expect.objectContaining({
        focusPath: 'workspace/src/bar.ts',
        split: true,
      }),
    )
  })

  it('persists thumbs-up and toggles off via POST /api/feedback', async () => {
    renderFooter(makeMsg(), 'fix bug')

    const upBtn = screen.getByTestId('turn-thumbs-up')
    fireEvent.click(upBtn)
    expect(upBtn.getAttribute('aria-pressed')).toBe('true')

    await waitFor(() => {
      const postCalls = fetchSpy.mock.calls.filter(
        ([u, init]: [unknown, RequestInit | undefined]) => u === '/api/feedback' && init?.method === 'POST',
      )
      expect(postCalls.length).toBe(1)
      const body = JSON.parse(String(postCalls[0][1]?.body))
      expect(body).toMatchObject({
        channel: 'web',
        chat_id: 'chat-42',
        turn_id: 17,
        message_id: 'msg-1',
        rating: 1,
        prompt_text: 'fix bug',
        reply_text: 'Here is the fix.',
      })
    })

    // Second click toggles back to 0 (delete)
    fireEvent.click(upBtn)
    expect(upBtn.getAttribute('aria-pressed')).toBe('false')
    await waitFor(() => {
      const postCalls = fetchSpy.mock.calls.filter(
        ([u, init]: [unknown, RequestInit | undefined]) => u === '/api/feedback' && init?.method === 'POST',
      )
      expect(postCalls.length).toBe(2)
      const body = JSON.parse(String(postCalls[1][1]?.body))
      expect(body.rating).toBe(0)
    })
  })
})
