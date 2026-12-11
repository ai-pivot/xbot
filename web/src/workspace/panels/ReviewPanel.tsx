/**
 * ReviewPanel — Side-by-side (desktop) / Bottom-sheet (mobile) Turn Diff Review
 * panel (AGY-style).
 *
 * Features:
 *   - Lazily fetches full-file before/after context from GET /api/turn-diff
 *     (powered by read-only shadow.git checkpoints with workspace disk fallback).
 *   - Automatically collapses unchanged regions between hunks into interactive
 *     `+N more lines` / `+10` expandable gaps so users can inspect arbitrary
 *     surrounding context without leaving Review.
 *   - Clicking the Split Diff icon opens the full before/after file in Monaco DiffPanel.
 */
import { memo, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  ChevronDown,
  ChevronRight,
  Columns2,
  ExternalLink,
  FileCode2,
  FileDiff,
  ChevronsDownUp,
  ChevronsUpDown,
} from 'lucide-react'
import type { PanelProps } from '@/workspace/panels/types'
import {
  DiffView,
  firstChangedLine,
  parseUnifiedDiff,
  reconstructDiffSides,
  type DiffFile,
  type DiffLine,
} from '@/components/agent/DiffView'
import type { TurnChangedFile } from '@/components/agent/turnDiffSummary'
import { backendFetch } from '@/lib/api'
import { useWorkspaceActions } from '@/workspace/workspaceActions'

export interface TurnFileContextPayload {
  available: boolean
  source?: 'shadow_git' | 'workspace_disk'
  path?: string
  before?: string
  after?: string
  diff?: string
  truncated?: boolean
  binary?: boolean
}

const CONTEXT_CACHE_MAX = 50
const contextCache = new Map<string, TurnFileContextPayload>()

function setBoundedCache(key: string, val: TurnFileContextPayload): void {
  if (contextCache.size >= CONTEXT_CACHE_MAX) {
    const oldest = contextCache.keys().next().value
    if (oldest !== undefined) contextCache.delete(oldest)
  }
  contextCache.set(key, val)
}

interface ParsedHunk {
  newStart: number
  newEnd: number
  lines: DiffLine[]
}

function splitDiffIntoHunks(file: DiffFile): ParsedHunk[] {
  const hunks: ParsedHunk[] = []
  let current: ParsedHunk | null = null

  for (const dl of file.lines) {
    if (dl.kind === 'hunk') {
      if (current) hunks.push(current)
      // Parse `@@ -oldStart,oldLen +newStart,newLen @@`
      const m = /\+(\d+)(?:,(\d+))?/.exec(dl.text)
      const ns = m ? Number(m[1]) : 1
      current = { newStart: ns, newEnd: ns - 1, lines: [] }
      continue
    }
    if (!current) {
      current = { newStart: dl.newNum ?? 1, newEnd: (dl.newNum ?? 1) - 1, lines: [] }
    }
    current.lines.push(dl)
    if (dl.newNum !== undefined) {
      if (current.newEnd < current.newStart) current.newStart = dl.newNum
      if (dl.newNum > current.newEnd) current.newEnd = dl.newNum
    }
  }
  if (current && current.lines.length > 0) hunks.push(current)
  return hunks
}

interface GapExpandState {
  /** Extra lines revealed from the top of the gap (extending downward from upper hunk). */
  top: number
  /** Extra lines revealed from the bottom of the gap (extending upward from lower hunk). */
  bottom: number
  /** Expand entire gap. */
  all?: boolean
}

const ExpandableGapBar = memo(function ExpandableGapBar({
  remaining,
  canExpandDown,
  canExpandUp,
  onExpandDown,
  onExpandUp,
  onExpandAll,
}: {
  remaining: number
  canExpandDown: boolean
  canExpandUp: boolean
  onExpandDown: () => void
  onExpandUp: () => void
  onExpandAll: () => void
}) {
  return (
    <div
      data-testid="review-gap-bar"
      className="flex items-center justify-center gap-2 border-y border-border/50 bg-bg-secondary/60 px-2 py-1 font-mono text-[11px] text-text-muted select-none"
    >
      <button
        type="button"
        onClick={onExpandAll}
        className="rounded-md border border-border/70 bg-bg-primary/70 px-2.5 py-0.5 text-[11px] text-text-secondary transition-colors hover:border-border hover:bg-bg-tertiary hover:text-text-primary"
      >
        +{remaining} more {remaining === 1 ? 'line' : 'lines'}
      </button>
      <div className="flex items-center gap-1">
        {canExpandDown && (
          <button
            type="button"
            data-testid="review-gap-expand-down"
            onClick={onExpandDown}
            title="向下展开 10 行"
            className="rounded border border-border/70 bg-bg-primary/60 px-1.5 py-0.5 text-[10.5px] text-text-secondary transition-colors hover:bg-bg-tertiary hover:text-text-primary"
          >
            +10 ↓
          </button>
        )}
        {canExpandUp && (
          <button
            type="button"
            data-testid="review-gap-expand-up"
            onClick={onExpandUp}
            title="向上展开 10 行"
            className="rounded border border-border/70 bg-bg-primary/60 px-1.5 py-0.5 text-[10.5px] text-text-secondary transition-colors hover:bg-bg-tertiary hover:text-text-primary"
          >
            +10 ↑
          </button>
        )}
      </div>
    </div>
  )
})

const ContextCodeLine = memo(function ContextCodeLine({
  lineNum,
  text,
}: {
  lineNum: number
  text: string
}) {
  return (
    <div className="flex bg-transparent font-mono text-[12px] leading-[1.55]">
      <span className="w-11 shrink-0 select-none pr-2 text-right text-[11px] text-text-muted/55">
        {lineNum}
      </span>
      <span className="w-4 shrink-0 select-none text-center text-text-muted/40"> </span>
      <span className="min-w-0 flex-1 whitespace-pre-wrap break-all pr-3 text-text-secondary/90">
        {text}
      </span>
    </div>
  )
})

const HunkCodeLine = memo(function HunkCodeLine({ dl }: { dl: DiffLine }) {
  const isAdd = dl.kind === 'add'
  const isDel = dl.kind === 'del'
  const rowCls = isAdd
    ? 'bg-emerald-500/12 border-l-2 border-emerald-500/75'
    : isDel
      ? 'bg-rose-500/12 border-l-2 border-rose-500/75'
      : 'border-l-2 border-transparent'
  const marker = isAdd ? '+' : isDel ? '-' : ' '
  const markerCls = isAdd
    ? 'text-emerald-600 dark:text-emerald-400'
    : isDel
      ? 'text-rose-600 dark:text-rose-400'
      : 'text-text-muted/40'
  const num = isDel ? dl.oldNum : (dl.newNum ?? dl.oldNum)

  return (
    <div className={`flex font-mono text-[12px] leading-[1.55] ${rowCls}`}>
      <span className="w-11 shrink-0 select-none pr-2 text-right text-[11px] text-text-muted/55">
        {num ?? ''}
      </span>
      <span className={`w-4 shrink-0 select-none text-center ${markerCls}`}>
        {marker}
      </span>
      <span className="min-w-0 flex-1 whitespace-pre-wrap break-all pr-3 text-text-primary">
        {dl.text}
      </span>
    </div>
  )
})

function ExpandableReviewDiff({
  file,
  contextPayload,
}: {
  file: TurnChangedFile
  contextPayload?: TurnFileContextPayload
}) {
  const effectiveDiff = contextPayload?.diff || file.diff
  const parsed = useMemo(
    () => parseUnifiedDiff(effectiveDiff, [file.path]),
    [effectiveDiff, file.path],
  )
  const afterLines = useMemo(() => {
    if (!contextPayload?.available || contextPayload.binary || !contextPayload.after) {
      return null
    }
    return contextPayload.after.split('\n')
  }, [contextPayload])

  const hunks = useMemo(() => {
    const first = parsed[0]
    if (!first) return []
    return splitDiffIntoHunks(first)
  }, [parsed])

  const [gaps, setGaps] = useState<Record<string, GapExpandState>>({})

  const expandGap = useCallback((gapKey: string, mode: 'down' | 'up' | 'all') => {
    setGaps((prev) => {
      const cur = prev[gapKey] ?? { top: 0, bottom: 0 }
      if (mode === 'all') return { ...prev, [gapKey]: { ...cur, all: true } }
      if (mode === 'down') return { ...prev, [gapKey]: { ...cur, top: cur.top + 10 } }
      return { ...prev, [gapKey]: { ...cur, bottom: cur.bottom + 10 } }
    })
  }, [])

  // Fallback to standard DiffView when we don't have full file lines yet.
  if (!effectiveDiff && !contextPayload) {
    return (
      <div className="px-3 py-4 text-center text-xs text-text-muted">
        正在加载改动详情…
      </div>
    )
  }
  if (!afterLines || hunks.length === 0) {
    return (
      <DiffView
        diff={effectiveDiff}
        knownPaths={[file.path]}
        maxHeight={1200}
      />
    )
  }

  const totalFileLines = afterLines.length

  const renderGap = (
    gapKey: string,
    startLine: number,
    endLine: number,
    canExpandDown: boolean,
    canExpandUp: boolean,
  ) => {
    if (endLine < startLine) return null
    const total = endLine - startLine + 1
    const st = gaps[gapKey] ?? { top: 0, bottom: 0 }

    // If gap is tiny (<= 3 lines) or fully expanded, show all lines inline.
    if (st.all || total <= 3 || st.top + st.bottom >= total) {
      const rows = []
      for (let ln = startLine; ln <= endLine; ln++) {
        rows.push(
          <ContextCodeLine key={`${gapKey}-${ln}`} lineNum={ln} text={afterLines[ln - 1] ?? ''} />,
        )
      }
      return <>{rows}</>
    }

    const topEnd = startLine + st.top - 1
    const bottomStart = endLine - st.bottom + 1
    const remaining = bottomStart - topEnd - 1

    const topRows = []
    for (let ln = startLine; ln <= topEnd; ln++) {
      topRows.push(
        <ContextCodeLine key={`${gapKey}-t-${ln}`} lineNum={ln} text={afterLines[ln - 1] ?? ''} />,
      )
    }
    const bottomRows = []
    for (let ln = bottomStart; ln <= endLine; ln++) {
      bottomRows.push(
        <ContextCodeLine key={`${gapKey}-b-${ln}`} lineNum={ln} text={afterLines[ln - 1] ?? ''} />,
      )
    }

    return (
      <>
        {topRows}
        <ExpandableGapBar
          remaining={remaining}
          canExpandDown={canExpandDown}
          canExpandUp={canExpandUp}
          onExpandDown={() => expandGap(gapKey, 'down')}
          onExpandUp={() => expandGap(gapKey, 'up')}
          onExpandAll={() => expandGap(gapKey, 'all')}
        />
        {bottomRows}
      </>
    )
  }

  return (
    <div data-testid="review-expandable-diff" className="overflow-x-auto py-1">
      {/* Leading unchanged gap before first hunk */}
      {renderGap('lead', 1, hunks[0].newStart - 1, false, true)}

      {hunks.map((hunk, idx) => {
        const nextHunk = hunks[idx + 1]
        return (
          <div key={`hunk-${idx}`}>
            {hunk.lines.map((dl, li) => (
              <HunkCodeLine key={`h-${idx}-${li}`} dl={dl} />
            ))}
            {nextHunk &&
              renderGap(
                `mid-${idx}`,
                hunk.newEnd + 1,
                nextHunk.newStart - 1,
                true,
                true,
              )}
          </div>
        )
      })}

      {/* Trailing unchanged gap after last hunk */}
      {renderGap(
        'trail',
        hunks[hunks.length - 1].newEnd + 1,
        totalFileLines,
        true,
        false,
      )}
    </div>
  )
}

export interface ReviewPanelContentProps {
  turnLabel?: string
  channel?: string
  chatID?: string
  turnID?: number
  files: TurnChangedFile[]
  totalAdded: number
  totalRemoved: number
  focusPath?: string
  revealNonce?: number
}

export function ReviewPanelContent({
  turnLabel,
  channel,
  chatID,
  turnID,
  files,
  totalAdded,
  totalRemoved,
  focusPath,
  revealNonce,
}: ReviewPanelContentProps) {
  const wsActions = useWorkspaceActions()
  const [collapsed, setCollapsed] = useState<Record<string, boolean>>({})
  const [highlightedPath, setHighlightedPath] = useState<string | null>(null)
  const [contexts, setContexts] = useState<Record<string, TurnFileContextPayload>>({})
  const sectionRefs = useRef<Map<string, HTMLElement>>(new Map())

  // Lazily fetch full-file context for expanded files from GET /api/turn-diff
  useEffect(() => {
    if (!chatID || files.length === 0) return
    let cancelled = false

    for (const file of files) {
      if (collapsed[file.path]) continue
      const cacheKey = `${channel || 'web'}:${chatID}:${turnID ?? 0}:${file.path}`
      const cached = contextCache.get(cacheKey)
      if (cached) {
        setContexts((prev) => (prev[file.path] ? prev : { ...prev, [file.path]: cached }))
        continue
      }
      const params = new URLSearchParams({
        channel: channel || 'web',
        chat_id: chatID,
        path: file.path,
      })
      if (turnID && turnID > 0) params.set('turn_id', String(turnID))

      void backendFetch(`/api/turn-diff?${params.toString()}`, { credentials: 'include' })
        .then(async (res) => {
          if (!res.ok) return
          const raw = (await res.json()) as { ok?: boolean; data?: TurnFileContextPayload } & TurnFileContextPayload
          const payload: TurnFileContextPayload =
            raw && typeof raw === 'object' && 'data' in raw && raw.data
              ? raw.data
              : raw
          setBoundedCache(cacheKey, payload)
          if (!cancelled) {
            setContexts((prev) => ({ ...prev, [file.path]: payload }))
          }
        })
        .catch(() => {
          // Graceful fallback to tool-hint diff
        })
    }

    return () => {
      cancelled = true
    }
  }, [channel, chatID, turnID, files, collapsed])

  const allCollapsed = useMemo(
    () => files.length > 0 && files.every((f) => collapsed[f.path]),
    [files, collapsed],
  )

  const toggleAll = useCallback(() => {
    if (allCollapsed) {
      setCollapsed({})
    } else {
      const next: Record<string, boolean> = {}
      for (const f of files) next[f.path] = true
      setCollapsed(next)
    }
  }, [allCollapsed, files])

  const toggleFile = useCallback((path: string) => {
    setCollapsed((prev) => ({ ...prev, [path]: !prev[path] }))
  }, [])

  // Scroll to focused file when clicked from the left transcript card.
  useEffect(() => {
    if (!focusPath) return
    setCollapsed((prev) => (prev[focusPath] ? { ...prev, [focusPath]: false } : prev))
    const el = sectionRefs.current.get(focusPath)
    if (el && typeof el.scrollIntoView === 'function') {
      requestAnimationFrame(() => {
        el.scrollIntoView({ behavior: 'smooth', block: 'start' })
      })
    }
    setHighlightedPath(focusPath)
    const timer = window.setTimeout(() => {
      setHighlightedPath((cur) => (cur === focusPath ? null : cur))
    }, 1500)
    return () => window.clearTimeout(timer)
  }, [focusPath, revealNonce])

  const openMonacoSplit = useCallback(
    (file: TurnChangedFile) => {
      const ctx = contexts[file.path]
      if (ctx?.available && ctx.source === 'shadow_git' && !ctx.binary && (ctx.before || ctx.after)) {
        wsActions.openDiff({
          path: file.path,
          original: ctx.before ?? '',
          modified: ctx.after ?? '',
          diffKey: `review-full:${turnID ?? 0}:${file.path}`,
          scope: turnLabel ? `Review · ${turnLabel.slice(0, 24)}` : 'Review',
          split: false,
        })
        return
      }
      const parsed = parseUnifiedDiff(file.diff, [file.path])
      const first = parsed[0]
      if (!first) return
      const { original, modified } = reconstructDiffSides(first)
      wsActions.openDiff({
        path: file.path,
        original,
        modified,
        diffKey: `review-split:${file.path}:${original.length}:${modified.length}`,
        scope: turnLabel ? `Review · ${turnLabel.slice(0, 24)}` : 'Review',
        split: false,
      })
    },
    [contexts, turnID, wsActions, turnLabel],
  )

  const openEditorFile = useCallback(
    (file: TurnChangedFile) => {
      const parsed = parseUnifiedDiff(file.diff, [file.path])
      const loc = parsed[0] ? firstChangedLine(parsed[0]) : undefined
      wsActions.openFile(file.path, {
        line: loc?.startLine,
        endLine: loc?.endLine,
        split: false,
      })
    },
    [wsActions],
  )

  if (files.length === 0) {
    return (
      <div
        data-testid="review-panel-empty"
        className="flex h-full flex-col items-center justify-center gap-2 bg-bg-primary p-6 text-center text-xs text-text-muted"
      >
        <FileDiff className="size-6 opacity-50" />
        <span>当前轮次没有文件改动记录</span>
      </div>
    )
  }

  return (
    <div
      data-testid="review-panel"
      className="flex h-full flex-col bg-bg-primary text-text-primary"
    >
      {/* Top context strip — "For Turn [turnLabel]" + summary stats + fold all */}
      <div className="flex shrink-0 items-center justify-between gap-2 border-b border-border/60 bg-bg-secondary/40 px-3 py-2">
        <div className="flex min-w-0 items-center gap-2">
          <span className="shrink-0 rounded-md bg-bg-tertiary px-1.5 py-0.5 text-[11px] font-medium text-text-secondary">
            For Turn
          </span>
          {turnLabel ? (
            <span
              className="truncate text-xs text-text-primary/90"
              title={turnLabel}
            >
              {turnLabel}
            </span>
          ) : (
            <span className="text-xs text-text-muted">
              {files.length} {files.length === 1 ? 'file' : 'files'} changed
            </span>
          )}
        </div>
        <div className="flex shrink-0 items-center gap-2 font-mono text-[11px]">
          <span className="text-text-muted">
            {files.length} {files.length === 1 ? 'file' : 'files'}
          </span>
          <span className="text-emerald-600 dark:text-emerald-400">+{totalAdded}</span>
          <span className="text-rose-600 dark:text-rose-400">-{totalRemoved}</span>
          <button
            type="button"
            onClick={toggleAll}
            title={allCollapsed ? '展开全部文件' : '折叠全部文件'}
            className="ml-1 inline-flex size-6 items-center justify-center rounded text-text-muted transition-colors hover:bg-bg-tertiary hover:text-text-primary"
          >
            {allCollapsed ? (
              <ChevronsUpDown className="size-3.5" />
            ) : (
              <ChevronsDownUp className="size-3.5" />
            )}
          </button>
        </div>
      </div>

      {/* Scrollable stacked diffs for all files in the turn */}
      <div className="flex-1 space-y-3 overflow-y-auto p-3">
        {files.map((file) => {
          const isCollapsed = !!collapsed[file.path]
          const isHighlighted = highlightedPath === file.path
          const ctx = contexts[file.path]
          return (
            <section
              key={file.path}
              data-testid="review-file-section"
              data-file-path={file.path}
              ref={(el) => {
                if (el) sectionRefs.current.set(file.path, el)
                else sectionRefs.current.delete(file.path)
              }}
              className={`overflow-hidden rounded-lg border transition-colors ${
                isHighlighted
                  ? 'border-accent/70 ring-1 ring-accent/30'
                  : 'border-border/70'
              } bg-bg-secondary/20`}
            >
              {/* Per-file header */}
              <div className="group/revfile flex items-center justify-between gap-2 border-b border-border/50 bg-bg-secondary/50 px-2.5 py-1.5">
                <button
                  type="button"
                  onClick={() => toggleFile(file.path)}
                  className="flex min-w-0 flex-1 items-center gap-1.5 text-left"
                >
                  {isCollapsed ? (
                    <ChevronRight className="size-3.5 shrink-0 text-text-muted" />
                  ) : (
                    <ChevronDown className="size-3.5 shrink-0 text-text-muted" />
                  )}
                  <FileCode2 className="size-3.5 shrink-0 text-accent/80" />
                  <span className="shrink-0 text-xs font-medium text-text-primary">
                    {file.fileName}
                  </span>
                  {file.dirPath && (
                    <span
                      className="truncate text-[11px] text-text-muted"
                      title={file.displayPath}
                    >
                      {file.dirPath}
                    </span>
                  )}
                </button>

                <div className="flex shrink-0 items-center gap-2">
                  <span className="font-mono text-[11px]">
                    <span className="text-emerald-600 dark:text-emerald-400">
                      +{file.added}
                    </span>{' '}
                    <span className="text-rose-600 dark:text-rose-400">
                      -{file.removed}
                    </span>
                  </span>
                  {wsActions.hasOpener && (
                    <div className="flex items-center gap-0.5 opacity-60 transition-opacity group-hover/revfile:opacity-100">
                      <button
                        type="button"
                        onClick={() => openEditorFile(file)}
                        title="在编辑器中打开文件"
                        className="inline-flex size-6 items-center justify-center rounded text-text-muted hover:bg-bg-tertiary hover:text-text-primary"
                      >
                        <ExternalLink className="size-3" />
                      </button>
                      <button
                        type="button"
                        onClick={() => openMonacoSplit(file)}
                        title={
                          ctx?.source === 'shadow_git'
                            ? '在 Monaco 并排对比完整文件'
                            : '在 Monaco 并排对比中打开'
                        }
                        className="inline-flex size-6 items-center justify-center rounded text-text-muted hover:bg-bg-tertiary hover:text-text-primary"
                      >
                        <Columns2 className="size-3" />
                      </button>
                    </div>
                  )}
                </div>
              </div>

              {/* Expandable unified diff body with collapsible unchanged gaps */}
              {!isCollapsed && (
                <div className="p-0">
                  <ExpandableReviewDiff file={file} contextPayload={ctx} />
                </div>
              )}
            </section>
          )
        })}
      </div>
    </div>
  )
}

export function ReviewPanel({ params }: PanelProps) {
  return (
    <ReviewPanelContent
      turnLabel={params.reviewTurnLabel}
      channel={params.reviewChannel}
      chatID={params.reviewChatID}
      turnID={params.reviewTurnID}
      files={(params.reviewFiles as TurnChangedFile[] | undefined) ?? []}
      totalAdded={params.reviewTotalAdded ?? 0}
      totalRemoved={params.reviewTotalRemoved ?? 0}
      focusPath={params.reviewFocusPath}
      revealNonce={params.revealNonce}
    />
  )
}
