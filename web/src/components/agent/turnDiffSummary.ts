/**
 * turnDiffSummary — Aggregates all file edits (unified diffs) across an
 * assistant turn's iterations into a deduplicated per-file summary for the
 * AGY-style "N files changed +A -R > [Review]" card and the side-by-side
 * Review Dockview panel.
 */
import type { ChangedFileStat, WebIteration, WebToolProgress } from '@/types/shared'
import {
  codexPatchToUnifiedDiff,
  extractDiffSource,
  parseStructuredDiffHints,
  parseUnifiedDiff,
  type DiffFile,
} from './DiffView'

export interface TurnChangedFile {
  /** Normalized file path (used for deep-linking & editor open). */
  path: string
  /** Display path with cwd prefix stripped when available. */
  displayPath: string
  /** Basename, e.g. "MarkdownRenderer.tsx". */
  fileName: string
  /** Parent directory path, e.g. "src/xbot-exp/web/src/components/agent". */
  dirPath: string
  added: number
  removed: number
  /** Unified diff text for this file (ready for DiffView). */
  diff: string
}

export interface TurnDiffSummary {
  files: TurnChangedFile[]
  totalAdded: number
  totalRemoved: number
}

function splitPathParts(displayPath: string): { fileName: string; dirPath: string } {
  const cleaned = displayPath.replace(/\\/g, '/').replace(/\/+$/, '')
  const idx = cleaned.lastIndexOf('/')
  if (idx < 0) return { fileName: cleaned || 'untitled', dirPath: '' }
  return {
    fileName: cleaned.slice(idx + 1) || cleaned,
    dirPath: cleaned.slice(0, idx),
  }
}

function stripCwd(rawPath: string, cwd?: string | null): string {
  if (!cwd) return rawPath
  const normCwd = cwd.replace(/\/+$/, '')
  if (!normCwd || normCwd === '/') return rawPath
  if (rawPath.startsWith(`${normCwd}/`)) {
    return rawPath.slice(normCwd.length + 1)
  }
  return rawPath
}

function rebuildFileDiffText(file: DiffFile): string {
  const lines: string[] = []
  const path = file.path || 'file'
  lines.push(`--- a/${path}`)
  lines.push(`+++ b/${path}`)
  for (const dl of file.lines) {
    if (dl.kind === 'hunk') {
      lines.push(dl.text)
    } else if (dl.kind === 'add') {
      lines.push(`+${dl.text}`)
    } else if (dl.kind === 'del') {
      lines.push(`-${dl.text}`)
    } else if (dl.kind === 'ctx') {
      lines.push(` ${dl.text}`)
    } else {
      lines.push(dl.text)
    }
  }
  return lines.join('\n')
}

function extractToolDiffFiles(tool: WebToolProgress): DiffFile[] {
  const hints = tool.toolHints ?? ''
  if (hints) {
    const structured = parseStructuredDiffHints(hints)
    const src = structured ? structured.diff : extractDiffSource(hints)
    if (src) {
      return parseUnifiedDiff(src, structured?.files)
    }
  }
  const detail = tool.detail ?? ''
  if (detail) {
    const src = extractDiffSource(detail)
    if (src) {
      return parseUnifiedDiff(src)
    }
  }
  // Fallback: Codex CLI patch embedded in args (`*** Begin Patch ...`)
  const args = tool.args ?? ''
  if (args.includes('*** Begin Patch')) {
    const unified = codexPatchToUnifiedDiff(args)
    if (unified) return parseUnifiedDiff(unified)
  }
  return []
}

/**
 * Aggregate all unified diffs emitted by tools across a turn's iterations.
 * Multiple edits to the same file are merged in chronological order.
 */
export function aggregateTurnDiffs(
  iterations: readonly WebIteration[] | undefined,
  cwd?: string | null,
  fallbackChangedFiles?: readonly ChangedFileStat[] | undefined,
): TurnDiffSummary {
  const byPath = new Map<string, { path: string; added: number; removed: number; chunks: string[] }>()

  if (iterations && iterations.length > 0) {
    for (const iter of iterations) {
      for (const tool of iter.tools ?? []) {
        const parsedFiles = extractToolDiffFiles(tool)
        for (const df of parsedFiles) {
          const key = (df.path || '').trim()
          if (!key) continue
          if (df.adds === 0 && df.dels === 0 && df.lines.length === 0) continue
          const chunk = rebuildFileDiffText(df)
          const existing = byPath.get(key)
          if (existing) {
            existing.added += df.adds
            existing.removed += df.dels
            existing.chunks.push(chunk)
          } else {
            byPath.set(key, {
              path: key,
              added: df.adds,
              removed: df.dels,
              chunks: [chunk],
            })
          }
        }
      }
    }
  }

  // Folded historical turns omit toolHints to keep history payloads small;
  // fall back to the compact changed_files summary from the backend so the
  // Review card stays visible across session switches & page reloads.
  if (byPath.size === 0 && fallbackChangedFiles && fallbackChangedFiles.length > 0) {
    for (const f of fallbackChangedFiles) {
      const key = (f.path || '').trim()
      if (!key) continue
      byPath.set(key, {
        path: key,
        added: f.added,
        removed: f.removed,
        chunks: [],
      })
    }
  }

  if (byPath.size === 0) {
    return { files: [], totalAdded: 0, totalRemoved: 0 }
  }

  const files: TurnChangedFile[] = []
  let totalAdded = 0
  let totalRemoved = 0

  for (const entry of byPath.values()) {
    const displayPath = stripCwd(entry.path, cwd)
    const { fileName, dirPath } = splitPathParts(displayPath)
    files.push({
      path: entry.path,
      displayPath,
      fileName,
      dirPath,
      added: entry.added,
      removed: entry.removed,
      diff: entry.chunks.join('\n'),
    })
    totalAdded += entry.added
    totalRemoved += entry.removed
  }

  return { files, totalAdded, totalRemoved }
}
