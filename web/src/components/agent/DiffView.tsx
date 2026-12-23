/**
 * DiffView — GitHub-style unified diff renderer.
 *
 * Parses a unified diff (the ```diff block carried in ToolHints for
 * FileCreate/FileReplace) and renders it with:
 *   - file headers (--- a/… / +++ b/…) collapsed into a single path line
 *   - hunk headers (@@ -l,c +l,c @@) as accent badges
 *   - +/-/context lines with red/green backgrounds and old/new line numbers
 *
 * Pure/deterministic parsing — exported for unit tests.
 */
import { memo, useMemo } from 'react'
import { Columns2, ExternalLink, FileDiff } from 'lucide-react'
import { useI18n } from '@/providers/i18n'
import { useWorkspaceActions } from '@/workspace/workspaceActions'

/** One parsed diff line. */
export interface DiffLine {
  kind: 'add' | 'del' | 'ctx' | 'hunk' | 'meta' | 'plain'
  /** Line content WITHOUT the leading +/-/space marker. */
  text: string
  /** 1-based old-file line number (del/ctx lines). */
  oldNum?: number
  /** 1-based new-file line number (add/ctx lines). */
  newNum?: number
}

export interface DiffFile {
  /** Path shown in the header (from ---/+++ lines). */
  path: string
  lines: DiffLine[]
  adds: number
  dels: number
}

/** 找到 DiffFile 中首个实际变更行范围，用于点击打开文件时精确定位与激光线高亮。 */
export function firstChangedLine(file: DiffFile): { startLine: number; endLine?: number } | undefined {
  let start: number | undefined
  let end: number | undefined
  for (const line of file.lines) {
    if (line.kind === 'add' && line.newNum !== undefined) {
      if (start === undefined) {
        start = line.newNum
        end = line.newNum
      } else if (end !== undefined && line.newNum === end + 1) {
        end = line.newNum
      } else {
        break
      }
    } else if (start !== undefined) {
      break
    }
  }
  if (start !== undefined) {
    return { startLine: start, ...(end && end > start ? { endLine: end } : {}) }
  }
  const fallback = file.lines.find((l) => l.newNum !== undefined)?.newNum
  return fallback !== undefined ? { startLine: fallback } : undefined
}

/** 从 unified diff hunk 重建前后文本，用于一键打开 Monaco 并排 DiffPanel 对比。 */
export function reconstructDiffSides(file: DiffFile): { original: string; modified: string } {
  const origLines: string[] = []
  const modLines: string[] = []
  for (const line of file.lines) {
    if (line.kind === 'ctx') {
      origLines.push(line.text)
      modLines.push(line.text)
    } else if (line.kind === 'del') {
      origLines.push(line.text)
    } else if (line.kind === 'add') {
      modLines.push(line.text)
    } else if (line.kind === 'hunk' && (origLines.length > 0 || modLines.length > 0)) {
      origLines.push('···')
      modLines.push('···')
    }
  }
  return { original: origLines.join('\n'), modified: modLines.join('\n') }
}

/** 将 Codex CLI 格式 patch (`*** Begin Patch ...`) 转为 unified diff 以支持流式实时 Diff 渲染。 */
export function codexPatchToUnifiedDiff(patchText: string): string {
  const out: string[] = []
  let curFile = ''
  let mode: 'add' | 'update' | 'delete' | null = null
  for (const raw of patchText.split('\n')) {
    if (raw === '*** Begin Patch' || raw === '*** End Patch') continue
    if (raw.startsWith('*** Add File: ')) {
      curFile = raw.slice('*** Add File: '.length).trim()
      mode = 'add'
      out.push(`--- /dev/null`, `+++ b/${curFile}`, '@@ -0,0 +1,1 @@')
      continue
    }
    if (raw.startsWith('*** Update File: ')) {
      curFile = raw.slice('*** Update File: '.length).trim()
      mode = 'update'
      out.push(`--- a/${curFile}`, `+++ b/${curFile}`)
      continue
    }
    if (raw.startsWith('*** Move to: ')) {
      const moved = raw.slice('*** Move to: '.length).trim()
      if (moved) {
        curFile = moved
        if (out.length > 0 && out[out.length - 1].startsWith('+++ b/')) {
          out[out.length - 1] = `+++ b/${moved}`
        }
      }
      continue
    }
    if (raw.startsWith('*** Delete File: ')) {
      curFile = raw.slice('*** Delete File: '.length).trim()
      mode = 'delete'
      out.push(`--- a/${curFile}`, `+++ b/${curFile}`, '@@ -1,1 +0,0 @@')
      continue
    }
    if (raw.startsWith('@@')) {
      const hasRange = /^@@ -\d+/.test(raw)
      out.push(hasRange ? raw : `@@ -1,1 +1,1 @@ ${raw.slice(2).trim()}`.trimEnd())
      continue
    }
    if (mode === 'add' && !raw.startsWith('+')) {
      out.push(`+${raw}`)
    } else if (mode === 'delete' && !raw.startsWith('-')) {
      out.push(`-${raw}`)
    } else {
      out.push(raw)
    }
  }
  return out.join('\n')
}

export interface DiffFileStat {
  path: string
  adds: number
  dels: number
}

export interface StructuredDiffHints {
  diff: string
  files: string[]
  adds?: number
  dels?: number
  fileStats?: DiffFileStat[]
}

/** Parse structured JSON diff hints (`{"kind":"diff","diff":...,"files":[...],"adds":...,"dels":...,"file_stats":[...]}`). */
export function parseStructuredDiffHints(hints: string): StructuredDiffHints | null {
  const trimmed = hints.trim()
  if (!trimmed.startsWith('{')) return null
  try {
    const parsed = JSON.parse(trimmed) as {
      kind?: unknown
      diff?: unknown
      files?: unknown
      adds?: unknown
      dels?: unknown
      file_stats?: unknown
    }
    if (parsed.kind === 'diff' && typeof parsed.diff === 'string') {
      const files = Array.isArray(parsed.files)
        ? parsed.files.filter((f): f is string => typeof f === 'string' && f.trim().length > 0)
        : []
      const fileStats = Array.isArray(parsed.file_stats)
        ? parsed.file_stats
            .filter(
              (s): s is Record<string, unknown> =>
                Boolean(s) && typeof s === 'object' && typeof (s as Record<string, unknown>).path === 'string',
            )
            .map((s) => ({
              path: String(s.path),
              adds: typeof s.adds === 'number' && s.adds > 0 ? s.adds : 0,
              dels: typeof s.dels === 'number' && s.dels > 0 ? s.dels : 0,
            }))
        : undefined
      const adds = typeof parsed.adds === 'number' && parsed.adds > 0 ? parsed.adds : undefined
      const dels = typeof parsed.dels === 'number' && parsed.dels > 0 ? parsed.dels : undefined
      return {
        diff: parsed.diff,
        files,
        ...(adds !== undefined ? { adds } : {}),
        ...(dels !== undefined ? { dels } : {}),
        ...(fileStats && fileStats.length > 0 ? { fileStats } : {}),
      }
    }
  } catch {
    // Not JSON — fall through to legacy markdown fence parser.
  }
  return null
}

/** Extract the diff source from a ToolHints string.
 *  Supports both:
 *    1. Structured JSON hints: `{"kind":"diff","diff":"...","files":[...]}`
 *    2. Legacy markdown fence: "```diff\n<diff>\n```" (outermost closing fence
 *       so diffs of Markdown files containing inner triple-backticks never truncate). */
export function extractDiffSource(hints: string): string {
  const structured = parseStructuredDiffHints(hints)
  if (structured) return structured.diff
  const openIdx = hints.indexOf('```diff\n')
  if (openIdx >= 0) {
    const start = openIdx + '```diff\n'.length
    const trimmedEnd = hints.trimEnd()
    if (trimmedEnd.endsWith('```')) {
      return trimmedEnd.slice(start, trimmedEnd.length - '```'.length)
    }
    return hints.slice(start)
  }
  return hints
}

const UNIX_ROOT_PREFIX_RE = /^(?:home|Users|etc|opt|var|tmp|usr|root|srv|nvme|mnt|data)\//

/** Restore leading `/` stripped by `computeUnifiedDiff` (`a/home/...` → `/home/...`). */
export function normalizeDiffPath(rawPath: string, knownPaths?: readonly string[]): string {
  const p = rawPath.replace(/^b\//, '').trim()
  if (!p || p.startsWith('/')) return p
  if (knownPaths) {
    for (const kp of knownPaths) {
      if (kp.startsWith('/') && kp.replace(/^\/+/, '') === p) return kp
    }
  }
  if (UNIX_ROOT_PREFIX_RE.test(p)) return `/${p}`
  return p
}

function parseHunkSpan(startStr: string, countStr?: string): number {
  if (countStr !== undefined) return parseInt(countStr, 10)
  return startStr === '0' ? 0 : 1
}

/** Parse a unified diff into per-file groups, applying authoritative pre-truncation
 *  stats when available and recovering exact counts for legacy truncated pure-add /
 *  pure-del hunks (e.g. `@@ -0,0 +1,523 @@` + `... (N more lines truncated)`). */
export function parseUnifiedDiff(
  diff: string,
  knownPaths?: readonly string[],
  fileStats?: readonly DiffFileStat[],
): DiffFile[] {
  interface InternalDiffFile extends DiffFile {
    hunkCount: number
    singleOldCount: number
    singleNewCount: number
    hasTruncateLine: boolean
  }

  const files: InternalDiffFile[] = []
  let current: InternalDiffFile | null = null
  let oldLine = 0
  let newLine = 0

  const ensureCurrent = (): InternalDiffFile => {
    if (!current) {
      current = {
        path: '',
        lines: [],
        adds: 0,
        dels: 0,
        hunkCount: 0,
        singleOldCount: 0,
        singleNewCount: 0,
        hasTruncateLine: false,
      }
      files.push(current)
    }
    return current
  }

  const pushLine = (line: DiffLine) => {
    const cur = ensureCurrent()
    cur.lines.push(line)
    if (line.kind === 'add') cur.adds++
    if (line.kind === 'del') cur.dels++
  }

  for (const raw of diff.split('\n')) {
    if (raw.startsWith('+++ ')) {
      // Start of a new file section — "+++ b/path" (restore leading / for abs paths).
      const p = normalizeDiffPath(raw.slice(4), knownPaths)
      current = {
        path: p,
        lines: [],
        adds: 0,
        dels: 0,
        hunkCount: 0,
        singleOldCount: 0,
        singleNewCount: 0,
        hasTruncateLine: false,
      }
      files.push(current)
      continue
    }
    if (raw.startsWith('--- ') || raw.startsWith('diff ') || raw.startsWith('index ')) {
      // "--- a/path" and git metadata — path is taken from the +++ line.
      continue
    }
    if (raw.startsWith('@@')) {
      const m = /^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@/.exec(raw)
      const cur = ensureCurrent()
      cur.hunkCount++
      if (m) {
        oldLine = parseInt(m[1], 10)
        newLine = parseInt(m[3], 10)
        if (cur.hunkCount === 1) {
          cur.singleOldCount = parseHunkSpan(m[1], m[2])
          cur.singleNewCount = parseHunkSpan(m[3], m[4])
        }
      }
      pushLine({ kind: 'hunk', text: raw })
      continue
    }
    if (raw.startsWith('... (') && raw.endsWith('more lines truncated)')) {
      ensureCurrent().hasTruncateLine = true
      pushLine({ kind: 'plain', text: raw })
      continue
    }
    if (raw.startsWith('+')) {
      pushLine({ kind: 'add', text: raw.slice(1), newNum: newLine++ })
    } else if (raw.startsWith('-')) {
      pushLine({ kind: 'del', text: raw.slice(1), oldNum: oldLine++ })
    } else if (raw.startsWith(' ') || raw === '') {
      if (raw === '' && !current) continue // leading blank lines before the diff body
      pushLine({ kind: 'ctx', text: raw.slice(1), oldNum: oldLine++, newNum: newLine++ })
    } else {
      pushLine({ kind: 'plain', text: raw })
    }
  }

  const nonEmpty = files.filter((f) => f.lines.length > 0)
  const statByPath = new Map<string, DiffFileStat>()
  if (fileStats) {
    for (const st of fileStats) {
      statByPath.set(normalizeDiffPath(st.path, knownPaths), st)
    }
  }

  return nonEmpty.map((f, idx) => {
    let adds = f.adds
    let dels = f.dels
    const matchedStat =
      (fileStats && fileStats.length === nonEmpty.length ? fileStats[idx] : undefined) ??
      statByPath.get(f.path)
    if (matchedStat && (matchedStat.adds > 0 || matchedStat.dels > 0)) {
      adds = matchedStat.adds
      dels = matchedStat.dels
    } else if (f.hasTruncateLine && f.hunkCount === 1) {
      if (f.singleOldCount === 0 && f.singleNewCount > adds && dels === 0) {
        adds = f.singleNewCount
      } else if (f.singleNewCount === 0 && f.singleOldCount > dels && adds === 0) {
        dels = f.singleOldCount
      }
    }
    return { path: f.path, lines: f.lines, adds, dels }
  })
}

const ADD_TEXT = 'text-green-700 dark:text-green-400'
const ADD_BG = 'bg-green-500/10'
const DEL_TEXT = 'text-red-700 dark:text-red-400'
const DEL_BG = 'bg-red-500/10'

function LineNumbers({
  line,
  onJumpLine,
  jumpTitle,
}: {
  line: DiffLine
  onJumpLine?: (lineNum: number, split: boolean) => void
  jumpTitle?: string
}) {
  const target = line.newNum ?? line.oldNum
  if (onJumpLine && target !== undefined) {
    return (
      <button
        type="button"
        data-testid="diff-line-jump"
        title={jumpTitle}
        onClick={(e) => {
          e.stopPropagation()
          onJumpLine(target, e.metaKey || e.ctrlKey)
        }}
        className="flex shrink-0 cursor-pointer select-none transition-colors hover:bg-accent/15 hover:text-accent"
      >
        <span className="w-9 shrink-0 pr-1.5 text-right font-mono text-[10px] leading-5 text-text-muted/70">
          {line.oldNum ?? ''}
        </span>
        <span className="w-9 shrink-0 pr-1.5 text-right font-mono text-[10px] leading-5 text-text-muted/70">
          {line.newNum ?? ''}
        </span>
      </button>
    )
  }
  return (
    <>
      <span className="w-9 shrink-0 select-none pr-1.5 text-right font-mono text-[10px] leading-5 text-text-muted/70">
        {line.oldNum ?? ''}
      </span>
      <span className="w-9 shrink-0 select-none pr-1.5 text-right font-mono text-[10px] leading-5 text-text-muted/70">
        {line.newNum ?? ''}
      </span>
    </>
  )
}

function DiffLineRow({
  line,
  onJumpLine,
  jumpTitle,
}: {
  line: DiffLine
  onJumpLine?: (lineNum: number, split: boolean) => void
  jumpTitle?: string
}) {
  if (line.kind === 'hunk') {
    const hunkMatch = /@@ -\d+(?:,\d+)? \+(\d+)/.exec(line.text)
    const hunkLine = hunkMatch ? parseInt(hunkMatch[1], 10) : undefined
    return (
      <div
        onClick={(e) => {
          if (onJumpLine && hunkLine) {
            onJumpLine(hunkLine, e.metaKey || e.ctrlKey)
          }
        }}
        className={`flex items-center gap-2 bg-accent/10 px-2 py-0.5 font-mono text-[11px] text-accent ${
          onJumpLine && hunkLine ? 'cursor-pointer transition-colors hover:bg-accent/15' : ''
        }`}
      >
        <span className="shrink-0">{line.text.slice(0, line.text.indexOf('@@', 2) + 2)}</span>
        {line.text.slice(line.text.indexOf('@@', 2) + 2).trim() && (
          <span className="truncate text-text-muted">{line.text.slice(line.text.indexOf('@@', 2) + 2).trim()}</span>
        )}
      </div>
    )
  }
  const marker =
    line.kind === 'add' ? '+' : line.kind === 'del' ? '-' : ' '
  const contentCls =
    line.kind === 'add' ? ADD_TEXT : line.kind === 'del' ? DEL_TEXT : 'text-text-secondary'
  const bgCls = line.kind === 'add' ? ADD_BG : line.kind === 'del' ? DEL_BG : ''
  const target = line.newNum ?? line.oldNum
  return (
    <div
      className={`group/diffrow flex ${bgCls} ${onJumpLine && target !== undefined ? 'cursor-pointer hover:brightness-95 dark:hover:brightness-110' : ''}`}
      onClick={(e) => {
        if (!onJumpLine || target === undefined) return
        if (typeof window !== 'undefined' && window.getSelection()?.toString()) return
        onJumpLine(target, e.metaKey || e.ctrlKey)
      }}
    >
      <LineNumbers line={line} onJumpLine={onJumpLine} jumpTitle={jumpTitle} />
      <span className={`w-3 shrink-0 select-none font-mono text-[12px] leading-5 ${contentCls}`}>{marker}</span>
      {/* No overflow/min-w-0 here: the line must NOT scroll on its own. Long
       *  lines stay unwrapped (whitespace-pre) and the flex item's default
       *  min-width:auto keeps the row at content width — the WHOLE diff card
       *  (overflow-auto on the root) scrolls horizontally as one unit. */}
      <pre className={`whitespace-pre font-mono text-[12px] leading-5 ${contentCls}`}>{line.text || ' '}</pre>
    </div>
  )
}

interface DiffViewProps {
  /** Raw unified diff text (NOT the full markdown hints — use extractDiffSource). */
  diff: string
  /** Optional original file paths (e.g. from ApplyPatch args) to restore absolute leading `/`. */
  knownPaths?: readonly string[]
  /** Optional authoritative pre-truncation per-file line counts from StructuredDiffHints. */
  fileStats?: readonly DiffFileStat[]
  /** Max rendered body height before scrolling. */
  maxHeight?: number
}

export const DiffView = memo(function DiffView({ diff, knownPaths, fileStats, maxHeight = 320 }: DiffViewProps) {
  const { t } = useI18n()
  const workspace = useWorkspaceActions()
  const files = useMemo(() => parseUnifiedDiff(diff, knownPaths, fileStats), [diff, knownPaths, fileStats])
  if (files.length === 0) return null
  const totalAdds = files.reduce((s, f) => s + f.adds, 0)
  const totalDels = files.reduce((s, f) => s + f.dels, 0)

  return (
    <div
      className="overflow-hidden rounded-md"
      style={{ border: '1px solid var(--border)' }}
    >
      {files.map((f, fi) => {
        const target = firstChangedLine(f)
        const jump = (lineNum: number, split: boolean) => {
          if (!f.path) return
          workspace.openFile(f.path, { line: lineNum, split })
        }
        return (
          <div key={fi} style={fi > 0 ? { borderTop: '1px solid var(--border)' } : undefined}>
            {/* File header lives OUTSIDE the horizontal scroller so it NEVER scrolls left/right. */}
            <div
              className="flex items-center gap-2 px-2 py-1"
              style={{ backgroundColor: 'var(--bg-secondary)', borderBottom: '1px solid var(--border)' }}
            >
              {f.path ? (
                <button
                  type="button"
                  data-testid="diff-open-file"
                  title={t('agent.tool.openFile')}
                  onClick={(e) => {
                    workspace.openFile(f.path, {
                      line: target?.startLine,
                      endLine: target?.endLine,
                      split: e.metaKey || e.ctrlKey,
                    })
                  }}
                  className="min-w-0 flex-1 cursor-pointer truncate text-left font-mono text-[11px] text-text-primary transition-colors hover:text-accent hover:underline"
                >
                  {f.path}
                </button>
              ) : (
                <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-text-primary">{f.path}</span>
              )}
              <span className={`shrink-0 font-mono text-[10px] ${ADD_TEXT}`}>+{f.adds}</span>
              <span className={`shrink-0 font-mono text-[10px] ${DEL_TEXT}`}>−{f.dels}</span>
              {f.path && (
                <span className="flex shrink-0 items-center gap-0.5 pl-1">
                  <button
                    type="button"
                    data-testid="diff-action-open"
                    title={t('agent.tool.openFile')}
                    aria-label={t('agent.tool.openFile')}
                    onClick={() =>
                      workspace.openFile(f.path, {
                        line: target?.startLine,
                        endLine: target?.endLine,
                      })
                    }
                    className="flex size-5 cursor-pointer items-center justify-center rounded text-text-muted transition-colors hover:bg-bg-hover hover:text-accent"
                  >
                    <ExternalLink className="size-3" />
                  </button>
                  <button
                    type="button"
                    data-testid="diff-action-split"
                    title={t('agent.tool.splitRight')}
                    aria-label={t('agent.tool.splitRight')}
                    onClick={() =>
                      workspace.openFile(f.path, {
                        line: target?.startLine,
                        endLine: target?.endLine,
                        split: true,
                      })
                    }
                    className="flex size-5 cursor-pointer items-center justify-center rounded text-text-muted transition-colors hover:bg-bg-hover hover:text-accent"
                  >
                    <Columns2 className="size-3" />
                  </button>
                  <button
                    type="button"
                    data-testid="diff-action-monaco-diff"
                    title={t('agent.tool.openDiff')}
                    aria-label={t('agent.tool.openDiff')}
                    onClick={(e) => {
                      const sides = reconstructDiffSides(f)
                      workspace.openDiff({
                        path: f.path,
                        original: sides.original,
                        modified: sides.modified,
                        diffKey: `tool-diff:${f.path}:${f.adds}:${f.dels}`,
                        split: e.metaKey || e.ctrlKey,
                      })
                    }}
                    className="flex size-5 cursor-pointer items-center justify-center rounded text-text-muted transition-colors hover:bg-bg-hover hover:text-accent"
                  >
                    <FileDiff className="size-3" />
                  </button>
                </span>
              )}
            </div>
            <div className="overflow-auto" style={{ maxHeight }}>
              <div className="min-w-max">
                {f.lines.map((line, li) => (
                  <DiffLineRow
                    key={li}
                    line={line}
                    onJumpLine={f.path ? jump : undefined}
                    jumpTitle={t('agent.tool.openFile')}
                  />
                ))}
              </div>
            </div>
          </div>
        )
      })}
      {files.length > 1 && (
        <div
          className="flex items-center gap-2 px-2 py-0.5 font-mono text-[10px]"
          style={{ backgroundColor: 'var(--bg-secondary)', borderTop: '1px solid var(--border)' }}
        >
          <span className="text-text-muted">{files.length} files</span>
          <span className={ADD_TEXT}>+{totalAdds}</span>
          <span className={DEL_TEXT}>−{totalDels}</span>
        </div>
      )}
    </div>
  )
})
