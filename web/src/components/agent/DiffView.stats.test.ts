import { describe, expect, it } from 'vitest'

import { extractToolDiffStats } from './FoldedToolGroup'
import { parseStructuredDiffHints, parseUnifiedDiff } from './DiffView'
import type { WebToolProgress } from '@/types/shared'

describe('DiffView & pill diff stats consistency', () => {
  it('uses authoritative pre-truncation stats from StructuredDiffHints', () => {
    const hints = JSON.stringify({
      kind: 'diff',
      diff: '--- a/app.tsx\n+++ b/app.tsx\n@@ -1,500 +1,480 @@\n-old1\n+new1\n... (300 more lines truncated)',
      files: ['/app.tsx'],
      adds: 210,
      dels: 230,
      file_stats: [{ path: '/app.tsx', adds: 210, dels: 230 }],
    })

    const structured = parseStructuredDiffHints(hints)
    expect(structured?.adds).toBe(210)
    expect(structured?.dels).toBe(230)
    expect(structured?.fileStats).toEqual([{ path: '/app.tsx', adds: 210, dels: 230 }])

    const parsedFiles = parseUnifiedDiff(structured!.diff, structured!.files, structured!.fileStats)
    expect(parsedFiles).toHaveLength(1)
    expect(parsedFiles[0].adds).toBe(210)
    expect(parsedFiles[0].dels).toBe(230)

    const tool: WebToolProgress = {
      name: 'ApplyPatch',
      label: 'ApplyPatch',
      status: 'done',
      elapsedMs: 4,
      summary: '',
      detail: '',
      args: '',
      toolHints: hints,
    }
    expect(extractToolDiffStats(tool)).toEqual({ adds: 210, dels: 230 })
  })

  it('recovers exact counts for legacy truncated pure-del / pure-add diffs so pill and cards agree', () => {
    const legacyHints = JSON.stringify({
      kind: 'diff',
      diff: [
        '--- a/home/smith/page.tsx',
        '+++ b/home/smith/page.tsx',
        '@@ -1,548 +0,0 @@',
        '-line1',
        '-line2',
        '... (351 more lines truncated)',
        '--- a/home/smith/page.tsx',
        '+++ b/home/smith/page.tsx',
        '@@ -0,0 +1,523 @@',
        '+line1',
        '+line2',
        '... (326 more lines truncated)',
      ].join('\n'),
      files: ['/home/smith/page.tsx'],
    })

    const structured = parseStructuredDiffHints(legacyHints)!
    const files = parseUnifiedDiff(structured.diff, structured.files)
    expect(files).toHaveLength(2)
    expect(files[0].adds).toBe(0)
    expect(files[0].dels).toBe(548)
    expect(files[1].adds).toBe(523)
    expect(files[1].dels).toBe(0)

    // Even if an old backend stamped stale diffAdds=523, diffDels=0 on the tool,
    // unfolded toolHints yields the exact matching (+523, -548) for the pill.
    const tool: WebToolProgress = {
      name: 'ApplyPatch',
      label: 'ApplyPatch',
      status: 'done',
      elapsedMs: 4,
      summary: '',
      detail: '',
      args: '',
      toolHints: legacyHints,
      diffAdds: 523,
      diffDels: 0,
    }
    expect(extractToolDiffStats(tool)).toEqual({ adds: 523, dels: 548 })
  })
})
