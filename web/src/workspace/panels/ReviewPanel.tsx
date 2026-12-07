/**
 * ReviewPanel — Side-by-side Turn Diff Review Dockview panel (AGY-style).
 *
 * Mounted in the right Dockview split pane so users can read the conversation
 * transcript on the left while reviewing all file diffs for a turn on the right.
 * Clicking any file in the transcript's "N files changed" card focuses this
 * panel and scrolls straight to that file's diff section.
 */
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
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
} from '@/components/agent/DiffView'
import type { TurnChangedFile } from '@/components/agent/turnDiffSummary'
import { useWorkspaceActions } from '@/workspace/workspaceActions'

export interface ReviewPanelContentProps {
  turnLabel?: string
  files: TurnChangedFile[]
  totalAdded: number
  totalRemoved: number
  focusPath?: string
  revealNonce?: number
}

export function ReviewPanelContent({
  turnLabel,
  files,
  totalAdded,
  totalRemoved,
  focusPath,
  revealNonce,
}: ReviewPanelContentProps) {
  const wsActions = useWorkspaceActions()
  const [collapsed, setCollapsed] = useState<Record<string, boolean>>({})
  const [highlightedPath, setHighlightedPath] = useState<string | null>(null)
  const sectionRefs = useRef<Map<string, HTMLElement>>(new Map())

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
    [wsActions, turnLabel],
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
                        title="在 Monaco 并排对比中打开"
                        className="inline-flex size-6 items-center justify-center rounded text-text-muted hover:bg-bg-tertiary hover:text-text-primary"
                      >
                        <Columns2 className="size-3" />
                      </button>
                    </div>
                  )}
                </div>
              </div>

              {/* Unified diff body */}
              {!isCollapsed && (
                <div className="p-0">
                  <DiffView
                    diff={file.diff}
                    knownPaths={[file.path]}
                    maxHeight={1200}
                  />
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
      files={(params.reviewFiles as TurnChangedFile[] | undefined) ?? []}
      totalAdded={params.reviewTotalAdded ?? 0}
      totalRemoved={params.reviewTotalRemoved ?? 0}
      focusPath={params.reviewFocusPath}
      revealNonce={params.revealNonce}
    />
  )
}
