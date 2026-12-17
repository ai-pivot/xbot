import { describe, expect, it, vi, beforeEach } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import { WorkspaceActionsContext, type WorkspaceActions } from '@/workspace/workspaceActions'
import type { SessionArtifact } from '@/interactions/types'
import type { ChatMessage, WebIteration, WebToolProgress } from '@/types/shared'
import { aggregateTurnArtifacts, formatWriteArtifactPillParam } from './turnArtifactSummary'
import { TurnArtifactCards } from './TurnArtifactCards'
import { TurnFooter } from './TurnFooter'
import { ToolSessionContext } from './ToolSessionContext'
import { resetInteractionsStore, applyArtifactUpdatedEvent } from '@/interactions/store'

function makeTool(overrides: Partial<WebToolProgress> = {}): WebToolProgress {
  return {
    name: 'WriteArtifact',
    label: 'WriteArtifact',
    status: 'done',
    elapsedMs: 12,
    summary: '',
    detail: '',
    args: '',
    toolHints: '',
    ...overrides,
  }
}

function makeSessionArtifact(overrides: Partial<SessionArtifact> = {}): SessionArtifact {
  return {
    id: 'art-1',
    channel: 'web',
    chat_id: 'chat-1',
    slug: 'ferrite-prefill',
    title: 'Ferrite v2 Prefill — 混合调度凭什么没有气泡',
    summary: '6 块图完整拆解 DPA/CP=4 调度循环与实测气泡对照表',
    file_name: 'ferrite-prefill.html',
    rel_path: 'web/chat-1/ferrite-prefill.html',
    mime_type: 'text/html',
    kind: 'html',
    size_bytes: 28672,
    sha256: 'abc',
    version: 3,
    request_feedback: true,
    review_status: 'waiting',
    draft_comment_count: 2,
    created_at_ns: 1,
    updated_at_ns: 2,
    ...overrides,
  }
}

describe('turnArtifactSummary', () => {
  it('deduplicates repeated WriteArtifact calls in one turn and ignores failed/running ones', () => {
    const iterations: WebIteration[] = [
      {
        iteration: 1,
        content: '',
        reasoning: '',
        toolCount: 3,
        tools: [
          makeTool({
            label: 'WriteArtifact: {"content":"<!doctype html>..."}',
            status: 'done',
            args: JSON.stringify({
              slug: 'ferrite-prefill',
              title: 'Ferrite Prefill v1',
              summary: 'Initial draft',
              file_name: 'ferrite-prefill.html',
            }),
            summary:
              'Artifact published (id=art-1, slug=ferrite-prefill, file=ferrite-prefill.html, kind=html, version=v1, request_feedback=false).',
          }),
          makeTool({
            label: 'WriteArtifact: broken',
            status: 'error',
            args: JSON.stringify({ slug: 'broken', title: 'Broken', file_name: 'broken.md' }),
            summary: 'WriteArtifact failed: disk full',
          }),
          makeTool({
            label: 'WriteArtifact: streaming',
            status: 'running',
            args: JSON.stringify({ slug: 'in-flight', title: 'In Flight', file_name: 'wip.md' }),
          }),
        ],
      },
      {
        iteration: 2,
        content: '',
        reasoning: '',
        toolCount: 1,
        tools: [
          makeTool({
            label: 'WriteArtifact: Ferrite v2 Prefill',
            status: 'done',
            args: JSON.stringify({
              slug: 'ferrite-prefill',
              title: 'Ferrite v2 Prefill',
              summary: 'Updated to v3 with 6 panels',
              file_name: 'ferrite-prefill.html',
              request_feedback: true,
            }),
            summary:
              'Artifact published (id=art-1, slug=ferrite-prefill, file=ferrite-prefill.html, kind=html, version=v3, request_feedback=true).',
          }),
        ],
      },
    ]

    const resolved = aggregateTurnArtifacts(iterations)
    expect(resolved).toHaveLength(1)
    expect(resolved[0]).toMatchObject({
      id: 'art-1',
      slug: 'ferrite-prefill',
      title: 'Ferrite v2 Prefill',
      summary: 'Updated to v3 with 6 panels',
      kind: 'html',
      turnVersion: 3,
      latestVersion: 3,
      requestFeedback: true,
      reviewStatus: 'waiting',
      deleted: false,
    })
  })

  it('falls back to backend message.artifacts on folded historical turns and overlays live metadata', () => {
    const foldedIterations: WebIteration[] = [
      {
        iteration: 1,
        content: '',
        reasoning: '',
        toolCount: 1,
        toolsFolded: true,
        tools: [
          makeTool({
            label: 'WriteArtifact: Ferrite Prefill v1',
            status: 'done',
          }),
        ],
      },
    ]
    const fallback = [
      {
        id: 'art-1',
        slug: 'ferrite-prefill',
        title: 'Ferrite Prefill v1',
        summary: 'v1 diagram',
        file_name: 'ferrite-prefill.html',
        kind: 'html',
        version: 1,
        request_feedback: false,
      },
    ]
    const live = [makeSessionArtifact({ version: 3, review_status: 'proceeded', draft_comment_count: 1 })]

    const resolved = aggregateTurnArtifacts(foldedIterations, fallback, live, true)
    expect(resolved).toHaveLength(1)
    expect(resolved[0]).toMatchObject({
      id: 'art-1',
      title: 'Ferrite v2 Prefill — 混合调度凭什么没有气泡',
      turnVersion: 1,
      latestVersion: 3,
      reviewStatus: 'proceeded',
      draftCommentCount: 1,
      deleted: false,
    })
  })

  it('marks artifact deleted only when live session list has finished loading', () => {
    const fallback = [
      { id: 'art-gone', slug: 'gone', title: 'Gone Doc', file_name: 'gone.md', kind: 'markdown', version: 1 },
    ]
    const beforeLoaded = aggregateTurnArtifacts([], fallback, [], false)
    expect(beforeLoaded[0].deleted).toBe(false)

    const afterLoaded = aggregateTurnArtifacts([], fallback, [], true)
    expect(afterLoaded[0].deleted).toBe(true)
  })

  it('formatWriteArtifactPillParam strips raw JSON and formats clean title + version', () => {
    expect(
      formatWriteArtifactPillParam(
        makeTool({
          label: 'WriteArtifact: {"content":"<!doctype html>..."}',
          status: 'done',
        }),
      ),
    ).toBe('')

    expect(
      formatWriteArtifactPillParam(
        makeTool({
          label: 'WriteArtifact: {"content":"<!doctype html>..."}',
          status: 'done',
          args: JSON.stringify({ title: 'Ferrite v2 Prefill', file_name: 'ferrite.html' }),
          summary:
            'Artifact published (id=art-1, slug=ferrite, file=ferrite.html, kind=html, version=v3, request_feedback=false).',
        }),
      ),
    ).toBe('Ferrite v2 Prefill · v3')
  })
})

describe('TurnArtifactCards & TurnFooter integration', () => {
  const openArtifact = vi.fn(() => true)
  const wsActions: WorkspaceActions = {
    hasOpener: true,
    openFile: vi.fn(() => true),
    openDiff: vi.fn(() => true),
    openReview: vi.fn(() => true),
    openArtifact,
    openBackgroundTask: vi.fn(() => true),
  }

  beforeEach(() => {
    openArtifact.mockClear()
    resetInteractionsStore()
  })

  it('renders deliverable card with version, status, draft comments, and opens split pane on click', () => {
    render(
      <WorkspaceActionsContext.Provider value={wsActions}>
        <TurnArtifactCards
          channel="web"
          chatID="chat-1"
          isZh
          artifacts={[
            {
              key: 'art-1',
              id: 'art-1',
              slug: 'ferrite-prefill',
              title: 'Ferrite v2 Prefill — 混合调度',
              summary: '6 块图完整拆解 DPA/CP=4 调度循环',
              fileName: 'ferrite-prefill.html',
              kind: 'html',
              turnVersion: 1,
              latestVersion: 3,
              requestFeedback: true,
              reviewStatus: 'waiting',
              draftCommentCount: 2,
              deleted: false,
            },
          ]}
        />
      </WorkspaceActionsContext.Provider>,
    )

    expect(screen.getByTestId('turn-artifact-title').textContent).toContain('Ferrite v2 Prefill — 混合调度')
    expect(screen.getByTestId('turn-artifact-version').textContent).toContain('v1 · 最新 v3')
    expect(screen.getByTestId('turn-artifact-status-waiting').textContent).toContain('待确认')
    expect(screen.getByTestId('turn-artifact-draft-comments').textContent).toContain('2 批注')
    expect(screen.getByTestId('turn-artifact-summary').textContent).toContain('6 块图完整拆解 DPA/CP=4 调度循环')

    fireEvent.click(screen.getByTestId('turn-artifact-card'))
    expect(openArtifact).toHaveBeenCalledWith({
      artifactId: 'art-1',
      title: 'Ferrite v2 Prefill — 混合调度',
      channel: 'web',
      chatID: 'chat-1',
      split: true,
    })
  })

  it('disables deleted artifact card and renders TurnArtifactCards inside TurnFooter', () => {
    applyArtifactUpdatedEvent('web', 'chat-1', makeSessionArtifact({ review_status: 'proceeded', draft_comment_count: 0 }))

    const message: ChatMessage = {
      id: 'm-1',
      role: 'assistant',
      content: 'v3 图已出',
      iterations: [],
      artifacts: [
        {
          id: 'art-1',
          slug: 'ferrite-prefill',
          title: 'Ferrite v2 Prefill',
          summary: '6 块图',
          file_name: 'ferrite-prefill.html',
          kind: 'html',
          version: 3,
          request_feedback: true,
        },
      ],
      timestamp: new Date().toISOString(),
      isPartial: false,
      turnID: 12,
    }

    render(
      <WorkspaceActionsContext.Provider value={wsActions}>
        <ToolSessionContext.Provider value={{ channel: 'web', chatID: 'chat-1' }}>
          <TurnFooter message={message} />
        </ToolSessionContext.Provider>
      </WorkspaceActionsContext.Provider>,
    )

    expect(screen.getByTestId('turn-artifact-cards')).toBeTruthy()
    expect(screen.getByTestId('turn-artifact-status-proceeded').textContent).toMatch(/已确认|Proceeded/)
    fireEvent.click(screen.getByTestId('turn-artifact-card'))
    expect(openArtifact).toHaveBeenCalledTimes(1)
  })

  it('disables deleted artifact card and prevents openArtifact', () => {
    render(
      <WorkspaceActionsContext.Provider value={wsActions}>
        <TurnArtifactCards
          channel="web"
          chatID="chat-1"
          isZh
          artifacts={[
            {
              key: 'art-del',
              id: 'art-del',
              slug: 'deleted-doc',
              title: 'Deleted Doc',
              summary: '',
              fileName: 'deleted.md',
              kind: 'markdown',
              turnVersion: 1,
              latestVersion: 1,
              requestFeedback: false,
              reviewStatus: 'none',
              draftCommentCount: 0,
              deleted: true,
            },
          ]}
        />
      </WorkspaceActionsContext.Provider>,
    )

    const card = screen.getByTestId('turn-artifact-card') as HTMLButtonElement
    expect(card.disabled).toBe(true)
    fireEvent.click(card)
    expect(openArtifact).not.toHaveBeenCalled()
  })
})
