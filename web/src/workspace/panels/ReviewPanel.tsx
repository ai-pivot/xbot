/**
 * ReviewPanel — Side-by-side (desktop) / Bottom-sheet (mobile) Turn Diff Review
 * panel with GitHub/Linear-grade line-level inline comments.
 *
 * Features:
 *   - Lazily fetches full-file before/after context from GET /api/turn-diff
 *     (powered by read-only shadow.git checkpoints with workspace disk fallback).
 *   - Automatically collapses unchanged regions between hunks into interactive
 *     `+N more lines` / `+10` expandable gaps so users can inspect arbitrary
 *     surrounding context without leaving Review.
 *   - Hover `+` gutter button on any diff/context line (Shift+Click for multi-line
 *     range) embeds an inline comment composer & thread card directly below the line.
 *   - Sticky top Batch Review bar submits all pending code comments to the Agent
 *     in one structured prompt with exact file paths, line ranges, and snippets.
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
  Loader2,
  Maximize2,
  Minimize2,
  Pencil,
  Send,
  Trash2,
} from 'lucide-react'
import { toast } from 'sonner'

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
import {
  createReviewComment,
  deleteReviewComment,
  submitReviewComments,
  updateReviewComment,
} from '@/interactions/api'
import {
  applyReviewCommentsUpdatedEvent,
  useCodeDiffComments,
} from '@/interactions/store'
import type { ReviewComment } from '@/interactions/types'
import { backendFetch } from '@/lib/api'
import {
  dispatchToggleFocusReadingMode,
  isFocusReadingMode,
  subscribeFocusReadingChanged,
} from '@/lib/sessionEvents'
import { cn } from '@/lib/utils'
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

interface ActiveLineComposer {
  filePath: string
  lineStart: number
  lineEnd: number
  side: 'old' | 'new' | 'context'
  snippet: string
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

function codeDiffTargetID(turnID: number | undefined, filePath: string): string {
  return `turn:${turnID ?? 0}:${filePath}`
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

function InlineCommentCard({
  comment,
  onEdit,
  onDelete,
}: {
  comment: ReviewComment
  onEdit: (id: string, nextBody: string) => Promise<void>
  onDelete: (id: string) => Promise<void>
}) {
  const [editing, setEditing] = useState(false)
  const [draft, setDraft] = useState(comment.body)
  const isDraft = comment.status === 'draft'
  const ls = comment.anchor?.line_start
  const le = comment.anchor?.line_end
  const lineLabel = ls ? (le && le > ls ? `Lines ${ls}–${le}` : `Line ${ls}`) : 'Line'

  return (
    <div
      data-testid={`review-inline-comment-${comment.id}`}
      className={cn(
        'mx-3 my-1.5 rounded-xl border border-l-2 bg-bg-elevated px-3 py-2 font-sans text-[12px] shadow-xs',
        isDraft
          ? 'border-border/80 border-l-app-accent'
          : 'border-border/60 border-l-emerald-500/75 opacity-80',
      )}
    >
      <div className="mb-1 flex items-center justify-between gap-2">
        <div className="flex min-w-0 items-center gap-1.5">
          <span className="font-mono text-[10.5px] font-medium text-text-secondary">
            {lineLabel} · {comment.file_path}
          </span>
          <span
            className={cn(
              'rounded px-1.5 py-px text-[9.5px] font-medium',
              isDraft
                ? 'bg-amber-500/15 text-amber-700 dark:text-amber-300'
                : 'bg-emerald-500/15 text-emerald-700 dark:text-emerald-300',
            )}
          >
            {isDraft ? 'Draft' : 'Sent'}
          </span>
        </div>
        {isDraft && !editing && (
          <div className="flex shrink-0 items-center gap-1">
            <button
              type="button"
              onClick={() => {
                setDraft(comment.body)
                setEditing(true)
              }}
              className="cursor-pointer rounded p-0.5 text-text-muted hover:bg-bg-tertiary hover:text-text-primary"
            >
              <Pencil className="size-3" />
            </button>
            <button
              type="button"
              onClick={() => void onDelete(comment.id)}
              className="cursor-pointer rounded p-0.5 text-text-muted hover:bg-rose-500/10 hover:text-rose-500"
            >
              <Trash2 className="size-3" />
            </button>
          </div>
        )}
      </div>
      {editing ? (
        <div className="space-y-1.5">
          <textarea
            rows={2}
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
            className="w-full resize-none rounded-lg border border-border bg-bg-primary px-2 py-1 text-[12px] text-text-primary focus:border-app-accent focus:outline-none"
          />
          <div className="flex justify-end gap-1.5">
            <button
              type="button"
              onClick={() => setEditing(false)}
              className="cursor-pointer rounded px-2 py-0.5 text-[11px] text-text-muted hover:text-text-primary"
            >
              取消
            </button>
            <button
              type="button"
              onClick={() => {
                if (!draft.trim()) return
                void onEdit(comment.id, draft.trim()).then(() => setEditing(false))
              }}
              className="cursor-pointer rounded bg-app-accent px-2.5 py-0.5 text-[11px] font-medium text-white"
            >
              保存
            </button>
          </div>
        </div>
      ) : (
        <p className="whitespace-pre-wrap leading-relaxed text-text-primary">{comment.body}</p>
      )}
    </div>
  )
}

function InlineLineComposerBox({
  composer,
  saving,
  onCancel,
  onSave,
}: {
  composer: ActiveLineComposer
  saving: boolean
  onCancel: () => void
  onSave: (body: string) => Promise<void>
}) {
  const [body, setBody] = useState('')
  const label =
    composer.lineEnd > composer.lineStart
      ? `Lines ${composer.lineStart}–${composer.lineEnd} selected`
      : `Line ${composer.lineStart}`

  return (
    <div
      data-testid="review-inline-composer"
      className="mx-3 my-2 rounded-xl border border-app-accent/60 bg-bg-elevated p-2.5 font-sans shadow-sm ring-1 ring-app-accent/20"
    >
      <div className="mb-1.5 flex items-center justify-between text-[11px] font-medium text-text-muted">
        <span className="font-mono">{label}</span>
        <span>Shift+点击行号可选中多行</span>
      </div>
      <textarea
        autoFocus
        rows={2}
        value={body}
        onChange={(e) => setBody(e.target.value)}
        onKeyDown={(e) => {
          if ((e.metaKey || e.ctrlKey) && e.key === 'Enter' && body.trim()) {
            e.preventDefault()
            void onSave(body.trim())
          } else if (e.key === 'Escape') {
            onCancel()
          }
        }}
        placeholder="输入代码 Review 批注… (⌘↵ 加入 Review)"
        className="w-full resize-none rounded-lg border border-border/80 bg-bg-primary px-2.5 py-1.5 text-[12px] text-text-primary placeholder:text-text-muted/70 focus:border-app-accent focus:outline-none"
      />
      <div className="mt-2 flex justify-end gap-1.5">
        <button
          type="button"
          onClick={onCancel}
          className="cursor-pointer rounded-lg border border-border/70 px-2.5 py-1 text-[11px] text-text-secondary hover:text-text-primary"
        >
          取消
        </button>
        <button
          type="button"
          data-testid="review-inline-composer-save"
          disabled={saving || !body.trim()}
          onClick={() => void onSave(body.trim())}
          className="inline-flex cursor-pointer items-center gap-1 rounded-lg bg-app-accent px-3 py-1 text-[11px] font-medium text-white disabled:opacity-45"
        >
          {saving && <Loader2 className="size-3 animate-spin" />}
          <span>Add to Review ⌘↵</span>
        </button>
      </div>
    </div>
  )
}

const ContextCodeLine = memo(function ContextCodeLine({
  lineNum,
  text,
  canComment,
  isSelected,
  onStartComment,
}: {
  lineNum: number
  text: string
  canComment?: boolean
  isSelected?: boolean
  onStartComment?: (e: React.MouseEvent, lineNum: number, side: 'context', text: string) => void
}) {
  return (
    <div
      className={cn(
        'group/cline flex font-mono text-[12px] leading-[1.55]',
        isSelected ? 'bg-app-accent/12' : 'bg-transparent hover:bg-text-primary/[0.025]',
      )}
    >
      <span className="relative flex w-12 shrink-0 select-none items-center justify-end pr-2 text-[11px] text-text-muted/55">
        {canComment && onStartComment && (
          <button
            type="button"
            data-testid={`review-gutter-add-${lineNum}`}
            title={`评论第 ${lineNum} 行 (Shift+点击选多行)`}
            onClick={(e) => onStartComment(e, lineNum, 'context', text)}
            className="absolute left-1 flex size-4 cursor-pointer items-center justify-center rounded-full bg-app-accent text-[11px] font-bold text-white opacity-0 shadow-xs transition-opacity group-hover/cline:opacity-100 focus:opacity-100"
          >
            +
          </button>
        )}
        {lineNum}
      </span>
      <span className="w-4 shrink-0 select-none text-center text-text-muted/40"> </span>
      <span className="min-w-0 flex-1 whitespace-pre-wrap break-all pr-3 text-text-secondary/90">
        {text}
      </span>
    </div>
  )
})

const HunkCodeLine = memo(function HunkCodeLine({
  dl,
  canComment,
  isSelected,
  onStartComment,
}: {
  dl: DiffLine
  canComment?: boolean
  isSelected?: boolean
  onStartComment?: (e: React.MouseEvent, lineNum: number, side: 'old' | 'new' | 'context', text: string) => void
}) {
  const isAdd = dl.kind === 'add'
  const isDel = dl.kind === 'del'
  const rowCls = isSelected
    ? 'bg-app-accent/15 border-l-2 border-app-accent'
    : isAdd
      ? 'bg-emerald-500/12 border-l-2 border-emerald-500/75'
      : isDel
        ? 'bg-rose-500/12 border-l-2 border-rose-500/75'
        : 'border-l-2 border-transparent hover:bg-text-primary/[0.025]'
  const marker = isAdd ? '+' : isDel ? '-' : ' '
  const markerCls = isAdd
    ? 'text-emerald-600 dark:text-emerald-400'
    : isDel
      ? 'text-rose-600 dark:text-rose-400'
      : 'text-text-muted/40'
  const num = isDel ? dl.oldNum : (dl.newNum ?? dl.oldNum)
  const side: 'old' | 'new' | 'context' = isDel ? 'old' : isAdd ? 'new' : 'context'

  return (
    <div className={`group/cline flex font-mono text-[12px] leading-[1.55] ${rowCls}`}>
      <span className="relative flex w-12 shrink-0 select-none items-center justify-end pr-2 text-[11px] text-text-muted/55">
        {canComment && num && onStartComment && (
          <button
            type="button"
            data-testid={`review-gutter-add-${num}`}
            title={`评论第 ${num} 行 (Shift+点击选多行)`}
            onClick={(e) => onStartComment(e, num, side, dl.text)}
            className="absolute left-1 flex size-4 cursor-pointer items-center justify-center rounded-full bg-app-accent text-[11px] font-bold text-white opacity-0 shadow-xs transition-opacity group-hover/cline:opacity-100 focus:opacity-100"
          >
            +
          </button>
        )}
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
  canComment,
  fileComments,
  activeComposer,
  savingComment,
  onStartComment,
  onCancelComment,
  onSaveComment,
  onEditComment,
  onDeleteComment,
}: {
  file: TurnChangedFile
  contextPayload?: TurnFileContextPayload
  canComment: boolean
  fileComments: ReviewComment[]
  activeComposer: ActiveLineComposer | null
  savingComment: boolean
  onStartComment: (e: React.MouseEvent, filePath: string, lineNum: number, side: 'old' | 'new' | 'context', text: string) => void
  onCancelComment: () => void
  onSaveComment: (body: string) => Promise<void>
  onEditComment: (id: string, body: string) => Promise<void>
  onDeleteComment: (id: string) => Promise<void>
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

  const commentsByEndLine = useMemo(() => {
    const map = new Map<number, ReviewComment[]>()
    for (const c of fileComments) {
      const endLine = c.anchor?.line_end || c.anchor?.line_start || 0
      if (endLine <= 0) continue
      const list = map.get(endLine) ?? []
      list.push(c)
      map.set(endLine, list)
    }
    return map
  }, [fileComments])

  const handleLineClick = useCallback(
    (e: React.MouseEvent, lineNum: number, side: 'old' | 'new' | 'context', text: string) => {
      onStartComment(e, file.path, lineNum, side, text)
    },
    [file.path, onStartComment],
  )

  const isLineSelected = (lineNum: number | undefined): boolean => {
    if (!lineNum || !activeComposer || activeComposer.filePath !== file.path) return false
    return lineNum >= activeComposer.lineStart && lineNum <= activeComposer.lineEnd
  }

  const renderAfterLineWidgets = (lineNum: number | undefined) => {
    if (!lineNum) return null
    const anchored = commentsByEndLine.get(lineNum) ?? []
    const showComposer =
      activeComposer &&
      activeComposer.filePath === file.path &&
      activeComposer.lineEnd === lineNum
    if (anchored.length === 0 && !showComposer) return null
    return (
      <>
        {anchored.map((c) => (
          <InlineCommentCard
            key={c.id}
            comment={c}
            onEdit={onEditComment}
            onDelete={onDeleteComment}
          />
        ))}
        {showComposer && (
          <InlineLineComposerBox
            composer={activeComposer}
            saving={savingComment}
            onCancel={onCancelComment}
            onSave={onSaveComment}
          />
        )}
      </>
    )
  }

  // Fallback to standard DiffView when we don't have full file lines yet.
  if (!effectiveDiff && !contextPayload) {
    return (
      <div className="px-3 py-4 text-center text-xs text-text-muted">
        正在加载改动详情…
      </div>
    )
  }
  if (!afterLines || hunks.length === 0) {
    if (hunks.length > 0 && canComment) {
      return (
        <div data-testid="review-expandable-diff" className="overflow-x-auto py-1">
          {hunks.map((hunk, idx) => (
            <div key={`hunk-${idx}`}>
              {hunk.lines.map((dl, li) => {
                const num = dl.kind === 'del' ? dl.oldNum : (dl.newNum ?? dl.oldNum)
                return (
                  <div key={`h-${idx}-${li}`}>
                    <HunkCodeLine
                      dl={dl}
                      canComment={canComment}
                      isSelected={isLineSelected(num)}
                      onStartComment={handleLineClick}
                    />
                    {renderAfterLineWidgets(num)}
                  </div>
                )
              })}
            </div>
          ))}
        </div>
      )
    }
    return (
      <DiffView
        diff={effectiveDiff}
        knownPaths={[file.path]}
        maxHeight={1200}
      />
    )
  }

  const totalFileLines = afterLines.length

  const renderContextRow = (key: string, ln: number) => (
    <div key={key}>
      <ContextCodeLine
        lineNum={ln}
        text={afterLines[ln - 1] ?? ''}
        canComment={canComment}
        isSelected={isLineSelected(ln)}
        onStartComment={handleLineClick}
      />
      {renderAfterLineWidgets(ln)}
    </div>
  )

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

    if (st.all || total <= 3 || st.top + st.bottom >= total) {
      const rows = []
      for (let ln = startLine; ln <= endLine; ln++) {
        rows.push(renderContextRow(`${gapKey}-${ln}`, ln))
      }
      return <>{rows}</>
    }

    const topEnd = startLine + st.top - 1
    const bottomStart = endLine - st.bottom + 1
    const remaining = bottomStart - topEnd - 1

    const topRows = []
    for (let ln = startLine; ln <= topEnd; ln++) {
      topRows.push(renderContextRow(`${gapKey}-t-${ln}`, ln))
    }
    const bottomRows = []
    for (let ln = bottomStart; ln <= endLine; ln++) {
      bottomRows.push(renderContextRow(`${gapKey}-b-${ln}`, ln))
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
      {renderGap('lead', 1, hunks[0].newStart - 1, false, true)}

      {hunks.map((hunk, idx) => {
        const nextHunk = hunks[idx + 1]
        return (
          <div key={`hunk-${idx}`}>
            {hunk.lines.map((dl, li) => {
              const num = dl.kind === 'del' ? dl.oldNum : (dl.newNum ?? dl.oldNum)
              return (
                <div key={`h-${idx}-${li}`}>
                  <HunkCodeLine
                    dl={dl}
                    canComment={canComment}
                    isSelected={isLineSelected(num)}
                    onStartComment={handleLineClick}
                  />
                  {renderAfterLineWidgets(num)}
                </div>
              )
            })}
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

  // Unified inline code-review comments
  const sessionComments = useCodeDiffComments(channel, chatID)
  const [activeComposer, setActiveComposer] = useState<ActiveLineComposer | null>(null)
  const [savingComment, setSavingComment] = useState(false)
  const [submittingBatch, setSubmittingBatch] = useState(false)
  const [focusMode, setFocusMode] = useState(isFocusReadingMode)

  useEffect(() => subscribeFocusReadingChanged(setFocusMode), [])

  const canComment = Boolean(chatID)

  const filePathsSet = useMemo(() => new Set(files.map((f) => f.path)), [files])
  const relevantComments = useMemo(
    () =>
      sessionComments.filter(
        (c) =>
          (c.file_path && filePathsSet.has(c.file_path)) &&
          (!turnID || !c.target_version || c.target_version === turnID),
      ),
    [sessionComments, filePathsSet, turnID],
  )
  const draftComments = useMemo(
    () => relevantComments.filter((c) => c.status === 'draft'),
    [relevantComments],
  )
  const draftCountByFile = useMemo(() => {
    const map = new Map<string, number>()
    for (const c of draftComments) {
      if (c.file_path) map.set(c.file_path, (map.get(c.file_path) ?? 0) + 1)
    }
    return map
  }, [draftComments])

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

  const scrollToFile = useCallback((path: string) => {
    setCollapsed((prev) => (prev[path] ? { ...prev, [path]: false } : prev))
    const el = sectionRefs.current.get(path)
    if (el && typeof el.scrollIntoView === 'function') {
      requestAnimationFrame(() => {
        el.scrollIntoView({ behavior: 'smooth', block: 'start' })
      })
    }
    setHighlightedPath(path)
    window.setTimeout(() => {
      setHighlightedPath((cur) => (cur === path ? null : cur))
    }, 1400)
  }, [])

  useEffect(() => {
    if (!focusPath) return
    scrollToFile(focusPath)
  }, [focusPath, revealNonce, scrollToFile])

  const handleStartComment = useCallback(
    (
      e: React.MouseEvent,
      filePath: string,
      lineNum: number,
      side: 'old' | 'new' | 'context',
      text: string,
    ) => {
      setActiveComposer((prev) => {
        if (e.shiftKey && prev && prev.filePath === filePath) {
          const lo = Math.min(prev.lineStart, lineNum)
          const hi = Math.max(prev.lineEnd, lineNum)
          return {
            filePath,
            lineStart: lo,
            lineEnd: hi,
            side,
            snippet: prev.snippet ? `${prev.snippet}\n${text}` : text,
          }
        }
        return {
          filePath,
          lineStart: lineNum,
          lineEnd: lineNum,
          side,
          snippet: text,
        }
      })
    },
    [],
  )

  const handleSaveComment = useCallback(
    async (body: string) => {
      if (!activeComposer || !chatID) return
      setSavingComment(true)
      try {
        const ch = channel || 'web'
        const targetID = codeDiffTargetID(turnID, activeComposer.filePath)
        const res = await createReviewComment({
          channel: ch,
          chat_id: chatID,
          target_type: 'code_diff',
          target_id: targetID,
          target_version: turnID ?? 0,
          file_path: activeComposer.filePath,
          anchor_type: 'line_range',
          anchor: {
            line_start: activeComposer.lineStart,
            line_end: activeComposer.lineEnd,
            side: activeComposer.side,
            snippet: activeComposer.snippet,
          },
          body,
        })
        applyReviewCommentsUpdatedEvent(ch, chatID, {
          action: 'created',
          target_type: 'code_diff',
          target_id: targetID,
          comment: res.comment,
        })
        setActiveComposer(null)
      } catch (err) {
        toast.error(err instanceof Error ? err.message : '保存批注失败')
      } finally {
        setSavingComment(false)
      }
    },
    [activeComposer, channel, chatID, turnID],
  )

  const handleEditComment = useCallback(
    async (id: string, body: string) => {
      if (!chatID) return
      const res = await updateReviewComment(id, { body })
      applyReviewCommentsUpdatedEvent(channel || 'web', chatID, {
        action: 'updated',
        target_type: 'code_diff',
        target_id: res.comment.target_id,
        comment: res.comment,
      })
    },
    [channel, chatID],
  )

  const handleDeleteComment = useCallback(
    async (id: string) => {
      if (!chatID) return
      await deleteReviewComment(id)
      applyReviewCommentsUpdatedEvent(channel || 'web', chatID, {
        action: 'deleted',
        target_type: 'code_diff',
        comment_id: id,
      })
    },
    [channel, chatID],
  )

  const handleSubmitReviewBatch = useCallback(async () => {
    if (!chatID || draftComments.length === 0) return
    setSubmittingBatch(true)
    try {
      const ch = channel || 'web'
      const res = await submitReviewComments({
        channel: ch,
        chat_id: chatID,
        target_type: 'code_diff',
        ids: draftComments.map((c) => c.id),
      })
      applyReviewCommentsUpdatedEvent(ch, chatID, {
        action: 'submitted',
        target_type: 'code_diff',
        batch_id: res.batch_id,
        submitted: res.submitted,
      })
      toast.success(`已发送 ${res.submitted.length} 条代码 Review 批注给 Agent`)
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '提交 Review 失败')
    } finally {
      setSubmittingBatch(false)
    }
  }, [channel, chatID, draftComments])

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
      {/* Top context strip — "For Turn" + summary stats + Batch Review Submit + fold all */}
      <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-border/60 bg-bg-secondary/40 px-3 py-2">
        <div className="flex min-w-0 items-center gap-2">
          <span className="shrink-0 rounded-md bg-bg-tertiary px-1.5 py-0.5 text-[11px] font-medium text-text-secondary">
            For Turn
          </span>
          {turnLabel ? (
            <span
              className="truncate text-xs font-medium text-text-primary/90"
              title={turnLabel}
            >
              {turnLabel}
            </span>
          ) : (
            <span className="text-xs text-text-muted">
              {files.length} {files.length === 1 ? 'file' : 'files'} changed
            </span>
          )}
          <span className="hidden font-mono text-[11px] text-text-muted sm:inline">
            <span className="text-emerald-600 dark:text-emerald-400">+{totalAdded}</span>{' '}
            <span className="text-rose-600 dark:text-rose-400">-{totalRemoved}</span>
          </span>
        </div>
        <div className="flex shrink-0 items-center gap-2 font-mono text-[11px]">
          {draftComments.length > 0 && (
            <>
              <span
                data-testid="review-pending-comments-pill"
                className="rounded-md border border-amber-500/35 bg-amber-500/12 px-2 py-0.5 font-sans text-[11px] font-medium text-amber-700 dark:text-amber-300"
              >
                {draftComments.length} pending
              </span>
              <button
                type="button"
                data-testid="review-send-batch-btn"
                disabled={submittingBatch}
                onClick={() => void handleSubmitReviewBatch()}
                className="inline-flex cursor-pointer items-center gap-1.5 rounded-lg bg-app-accent px-2.5 py-1 font-sans text-[11.5px] font-medium text-white transition-opacity hover:opacity-90 disabled:opacity-45"
              >
                {submittingBatch ? <Loader2 className="size-3 animate-spin" /> : <Send className="size-3" />}
                <span>Send Review ({draftComments.length})</span>
              </button>
            </>
          )}
          <button
            type="button"
            data-testid="review-focus-toggle"
            onClick={() => dispatchToggleFocusReadingMode()}
            title={focusMode ? '退出专注阅读' : '专注阅读模式 (收起侧栏)'}
            className={cn(
              'inline-flex size-6 cursor-pointer items-center justify-center rounded transition-colors hover:bg-bg-tertiary hover:text-text-primary',
              focusMode ? 'bg-app-accent/15 text-app-accent' : 'text-text-muted',
            )}
          >
            {focusMode ? <Minimize2 className="size-3.5" /> : <Maximize2 className="size-3.5" />}
          </button>
          <button
            type="button"
            onClick={toggleAll}
            title={allCollapsed ? '展开全部文件' : '折叠全部文件'}
            className="inline-flex size-6 cursor-pointer items-center justify-center rounded text-text-muted transition-colors hover:bg-bg-tertiary hover:text-text-primary"
          >
            {allCollapsed ? (
              <ChevronsUpDown className="size-3.5" />
            ) : (
              <ChevronsDownUp className="size-3.5" />
            )}
          </button>
        </div>
      </div>

      {/* Mini file jump strip with per-file draft comment counts */}
      {files.length > 1 && (
        <div className="flex shrink-0 items-center gap-1.5 overflow-x-auto border-b border-border/50 bg-bg-secondary/20 px-3 py-1.5">
          {files.map((file) => {
            const cnt = draftCountByFile.get(file.path) ?? 0
            return (
              <button
                key={file.path}
                type="button"
                onClick={() => scrollToFile(file.path)}
                className={cn(
                  'inline-flex shrink-0 cursor-pointer items-center gap-1.5 rounded-lg border px-2 py-1 text-[11px] transition-colors',
                  highlightedPath === file.path
                    ? 'border-app-accent/55 bg-app-accent/10 text-text-primary'
                    : 'border-border/70 bg-bg-primary/70 text-text-secondary hover:border-border-strong hover:text-text-primary',
                )}
              >
                <span className="font-mono font-medium">{file.fileName}</span>
                <span className="font-mono text-[10px]">
                  <span className="text-emerald-600 dark:text-emerald-400">+{file.added}</span>{' '}
                  <span className="text-rose-600 dark:text-rose-400">-{file.removed}</span>
                </span>
                {cnt > 0 && (
                  <span className="rounded bg-amber-500/20 px-1 py-px font-mono text-[9.5px] font-semibold text-amber-700 dark:text-amber-300">
                    {cnt}
                  </span>
                )}
              </button>
            )
          })}
        </div>
      )}

      {/* Scrollable stacked diffs for all files in the turn */}
      <div className="flex-1 space-y-3 overflow-y-auto p-3">
        {files.map((file) => {
          const isCollapsed = !!collapsed[file.path]
          const isHighlighted = highlightedPath === file.path
          const ctx = contexts[file.path]
          const fileComments = relevantComments.filter((c) => c.file_path === file.path)
          const fileDrafts = draftCountByFile.get(file.path) ?? 0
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
                  {fileDrafts > 0 && (
                    <span className="rounded bg-amber-500/18 px-1.5 py-px font-mono text-[10px] font-semibold text-amber-700 dark:text-amber-300">
                      {fileDrafts} 批注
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

              {/* Expandable unified diff body with line-level inline comments */}
              {!isCollapsed && (
                <div className="p-0">
                  <ExpandableReviewDiff
                    file={file}
                    contextPayload={ctx}
                    canComment={canComment}
                    fileComments={fileComments}
                    activeComposer={activeComposer}
                    savingComment={savingComment}
                    onStartComment={handleStartComment}
                    onCancelComment={() => setActiveComposer(null)}
                    onSaveComment={handleSaveComment}
                    onEditComment={handleEditComment}
                    onDeleteComment={handleDeleteComment}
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
