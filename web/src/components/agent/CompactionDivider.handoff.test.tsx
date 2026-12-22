import { fireEvent, screen } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import '@testing-library/jest-dom'

import { CompactionDivider } from './CompactionDivider'
import { parseHandoffDocument } from './handoffParser'
import { renderWithProviders } from '@/test-utils'

const SAMPLE_HANDOFF = `[Compacted context]

# Session Handoff

> Handoff file: /home/smith/.xbot/handoffs/42/web_chat_1-2026-12-22T11-00-00Z-abc123.md
> Session: web:chat_1
> Created: 2026-12-22T11:00:00Z
> Self-contained: the complete handoff document is embedded verbatim below; replay does not depend on the file surviving.

## Goal & Requests
- Ship Compaction v3 file-handoff engine with deterministic host anchor.

## Constraints & Decisions
- Keep CompressionThreshold at 0.90 (output tokens already reserved).
- Ruled out summaryImage rasterization (drops coding accuracy by 0.05).

## Progress & Status
- [done/verified] Deleted all Mask logic and recall_masked tool.
- [done/unverified] Added HandoffDocumentView reader component.
- [in-progress] Wiring HarmonyOS HandoffSheet.
- [blocked] Waiting for device test on Mate 70.

## Files & Codebase Context
- [modified] agent/compress.go — token-budgeted tail + fail-closed retry
- [read] agent/engine_run.go — maybeCompress threshold math
- [searched] recall_masked across repo — confirmed 0 remaining matches

## Next Actions
- Build and restart xbot-server and run verify-deploy.sh.

## Live Runtime State (Host-Verified)
- **CWD**: \`/home/smith/src/xbot-exp\`
- **Active Offload Recall Handles**:
  - 📂 [offload:ol_cafebabe] Read(big.log) — 50KB build output`

describe('handoffParser & CompactionDivider Handoff rendering', () => {
  it('parses metadata, all 6 sections, epistemic/file tags, and offload handles', () => {
    const doc = parseHandoffDocument(SAMPLE_HANDOFF)
    expect(doc.isHandoff).toBe(true)
    expect(doc.fileName).toBe('web_chat_1-2026-12-22T11-00-00Z-abc123.md')
    expect(doc.sessionId).toBe('web:chat_1')
    expect(doc.selfContained).toBe(true)
    expect(doc.sections.map((s) => s.kind)).toEqual([
      'goal',
      'constraints',
      'progress',
      'files',
      'next',
      'runtime',
    ])
    expect(doc.stats.verified).toBe(1)
    expect(doc.stats.unverified).toBe(1)
    expect(doc.stats.inProgress).toBe(1)
    expect(doc.stats.blocked).toBe(1)
    expect(doc.stats.modified).toBe(1)
    expect(doc.stats.read).toBe(1)
    expect(doc.stats.searched).toBe(1)
    expect(doc.stats.offloads).toBe(1)
  })

  it('renders Handoff badge, structured sections, raw markdown toggle, and full-screen modal', () => {
    renderWithProviders(
      <CompactionDivider
        compaction={{
          afterIteration: 7,
          content: SAMPLE_HANDOFF,
          timestamp: '2026-12-22T11:00:00Z',
        }}
      />,
    )

    // Capsule shows Handoff badge & quick modal trigger
    expect(screen.getByText('Handoff')).toBeInTheDocument()
    expect(screen.getByTestId('compaction-quick-modal-btn')).toBeInTheDocument()

    // Expand inline card
    const toggleBtn = screen.getByRole('button', { expanded: false })
    fireEvent.click(toggleBtn)

    expect(screen.getByTestId('handoff-inline-card')).toBeInTheDocument()
    expect(screen.getByTestId('handoff-section-goal')).toBeInTheDocument()
    expect(screen.getByTestId('handoff-section-progress')).toBeInTheDocument()
    expect(screen.getByTestId('handoff-section-runtime')).toBeInTheDocument()
    expect(screen.getByTestId('handoff-filepath-chip')).toHaveTextContent(
      'web_chat_1-2026-12-22T11-00-00Z-abc123.md',
    )
    expect(screen.getByText('Host-Verified')).toBeInTheDocument()

    // Switch to Raw Markdown tab
    fireEvent.click(screen.getByRole('tab', { name: /Markdown/i }))
    expect(screen.queryByTestId('handoff-section-goal')).not.toBeInTheDocument()

    // Switch back to Structured and open full-screen modal reader
    fireEvent.click(screen.getByRole('tab', { name: /Structured/i }))
    fireEvent.click(screen.getByTestId('handoff-expand-modal-btn'))
    expect(screen.getByRole('dialog', { name: 'Session Handoff Document' })).toBeInTheDocument()
    expect(screen.getByTestId('handoff-modal-card')).toBeInTheDocument()

    // Escape closes modal
    fireEvent.keyDown(screen.getByRole('dialog', { name: 'Session Handoff Document' }), { key: 'Escape' })
    expect(screen.queryByTestId('handoff-modal-card')).not.toBeInTheDocument()
  })

  it('falls back cleanly for legacy non-handoff compaction summaries', () => {
    const legacy = '[Compacted context]\n\n### Task Summary\nOld summary text.'
    const doc = parseHandoffDocument(legacy)
    expect(doc.isHandoff).toBe(false)

    renderWithProviders(
      <CompactionDivider compaction={{ afterIteration: 2, content: legacy }} />,
    )
    expect(screen.queryByText('Handoff')).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { expanded: false }))
    expect(screen.getByText(/Old summary text/)).toBeInTheDocument()
  })
})
