/**
 * ArtifactPanel — Flagship Multi-Type Artifact Viewer with Unified Inline
 * Review Comments (text selection, line ranges, image spatial pins) and
 * Proceed / Diff v1->v2 review bar.
 */
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  Bot,
  Check,
  Code2,
  Download,
  Eye,
  FileCode2,
  FileText,
  GitCompare,
  Loader2,
  Maximize2,
  MessageSquarePlus,
  Minimize2,
  Music,
  Pencil,
  Send,
  Trash2,
  X,
} from 'lucide-react'
import { toast } from 'sonner'

import { MarkdownRenderer } from '@/components/agent/MarkdownRenderer'
import { annotationSelection } from '@/components/agent/MessageAnnotations'
import {
  artifactContentUrl,
  createReviewComment,
  deleteReviewComment,
  fetchArtifactDetail,
  fetchArtifactText,
  proceedArtifact,
  submitReviewComments,
  updateReviewComment,
} from '@/interactions/api'
import {
  applyArtifactUpdatedEvent,
  applyReviewCommentsUpdatedEvent,
  commentTargetKey,
  refreshTargetComments,
  useInteractionsStore,
} from '@/interactions/store'
import type {
  ArtifactRevision,
  ReviewComment,
  ReviewCommentAnchor,
  ReviewCommentAnchorType,
  SessionArtifact,
} from '@/interactions/types'
import { cn } from '@/lib/utils'
import {
  dispatchToggleFocusReadingMode,
  isFocusReadingMode,
  subscribeFocusReadingChanged,
} from '@/lib/sessionEvents'
import type { PanelProps } from '@/workspace/panels/types'

interface PendingDraftAnchor {
  anchorType: ReviewCommentAnchorType
  anchor: ReviewCommentAnchor
  label: string
}

function formatRelTime(ns: number): string {
  if (!ns) return ''
  const diffSec = Math.max(0, Math.floor((Date.now() - ns / 1e6) / 1000))
  if (diffSec < 60) return 'just now'
  if (diffSec < 3600) return `${Math.floor(diffSec / 60)}m ago`
  if (diffSec < 86400) return `${Math.floor(diffSec / 3600)}h ago`
  return `${Math.floor(diffSec / 86400)}d ago`
}

function parseCSVRows(raw: string, delimiter: string): string[][] {
  const lines = raw.replace(/\r\n/g, '\n').split('\n').filter((l) => l.length > 0)
  return lines.slice(0, 500).map((line) => {
    const cells: string[] = []
    let cur = ''
    let inQuotes = false
    for (let i = 0; i < line.length; i++) {
      const ch = line[i]
      if (ch === '"') {
        if (inQuotes && line[i + 1] === '"') {
          cur += '"'
          i++
        } else {
          inQuotes = !inQuotes
        }
      } else if (ch === delimiter && !inQuotes) {
        cells.push(cur)
        cur = ''
      } else {
        cur += ch
      }
    }
    cells.push(cur)
    return cells
  })
}

function computeSimpleLineDiff(before: string, after: string): Array<{ kind: 'ctx' | 'add' | 'del'; text: string }> {
  const a = before.split('\n')
  const b = after.split('\n')
  const out: Array<{ kind: 'ctx' | 'add' | 'del'; text: string }> = []
  let i = 0
  let j = 0
  while (i < a.length || j < b.length) {
    if (i < a.length && j < b.length && a[i] === b[j]) {
      out.push({ kind: 'ctx', text: a[i] })
      i++
      j++
    } else if (j < b.length && (i >= a.length || b.slice(j + 1, j + 8).indexOf(a[i]) >= 0)) {
      out.push({ kind: 'add', text: b[j] })
      j++
    } else if (i < a.length) {
      out.push({ kind: 'del', text: a[i] })
      i++
    }
  }
  return out
}

export function ArtifactPanel({ params }: PanelProps) {
  const artifactId = params.artifactId ?? ''
  const store = useInteractionsStore()

  const [artifact, setArtifact] = useState<SessionArtifact | null>(null)
  const [revisions, setRevisions] = useState<ArtifactRevision[]>([])
  const [textContent, setTextContent] = useState<string>('')
  const [prevTextContent, setPrevTextContent] = useState<string | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)

  const [htmlMode, setHtmlMode] = useState<'preview' | 'source'>('preview')
  const [diffMode, setDiffMode] = useState(false)
  const [submitting, setSubmitting] = useState(false)
  const [proceeding, setProceeding] = useState(false)

  // Responsive comments rail:
  //  - NEVER auto-open an empty comments rail (0 comments -> full-width canvas!).
  //  - Auto-open side-by-side on wide screens (>= 760px) ONLY when comments exist,
  //    and always allow the user to toggle open/closed via the topbar button.
  const [panelEl, setPanelEl] = useState<HTMLDivElement | null>(null)
  const [panelWidth, setPanelWidth] = useState(0)
  const isWidePanel = panelWidth >= 760
  const isCompactBar = panelWidth > 0 && panelWidth < 520
  const [commentsPref, setCommentsPref] = useState<'auto' | 'open' | 'closed'>('auto')
  const [focusMode, setFocusMode] = useState(isFocusReadingMode)

  useEffect(() => subscribeFocusReadingChanged(setFocusMode), [])

  useEffect(() => {
    if (!panelEl || typeof ResizeObserver === 'undefined') return
    const check = () => setPanelWidth(panelEl.clientWidth)
    check()
    const ro = new ResizeObserver(check)
    ro.observe(panelEl)
    return () => ro.disconnect()
  }, [panelEl])

  // Floating selection pill for Markdown text-quote comments
  const bodyRef = useRef<HTMLDivElement>(null)
  const [selPill, setSelPill] = useState<{
    quote: string
    startOffset: number
    endOffset: number
    x: number
    y: number
  } | null>(null)

  // Active inline comment composer
  const [draftAnchor, setDraftAnchor] = useState<PendingDraftAnchor | null>(null)
  const [draftBody, setDraftBody] = useState('')
  const [savingDraft, setSavingDraft] = useState(false)

  // Editing an existing comment
  const [editingId, setEditingId] = useState<string | null>(null)
  const [editingBody, setEditingBody] = useState('')

  // Keep artifact synced with SSE store updates (e.g. v1 -> v2 live upgrade)
  const storeArtifact = useMemo(() => {
    for (const list of Object.values(store.artifactsBySession)) {
      const found = list.find((a) => a.id === artifactId)
      if (found) return found
    }
    return null
  }, [store.artifactsBySession, artifactId])

  const effectiveArtifact = storeArtifact ?? artifact
  const comments: ReviewComment[] = useMemo(() => {
    if (!artifactId) return []
    return store.commentsByTarget[commentTargetKey('artifact', artifactId)] ?? []
  }, [store.commentsByTarget, artifactId])

  const draftComments = useMemo(
    () => comments.filter((c) => c.status === 'draft'),
    [comments],
  )
  const submittedComments = useMemo(
    () => comments.filter((c) => c.status !== 'draft'),
    [comments],
  )

  // Initial + version-change loader
  const versionKey = storeArtifact?.version ?? 0
  useEffect(() => {
    if (!artifactId) {
      setLoading(false)
      setError('Missing artifact ID')
      return
    }
    let cancelled = false
    setLoading(true)
    setError(null)
    void fetchArtifactDetail(artifactId)
      .then(async (detail) => {
        if (cancelled) return
        setArtifact(detail.artifact)
        setRevisions(detail.revisions ?? [])
        applyArtifactUpdatedEvent(detail.artifact.channel, detail.artifact.chat_id, detail.artifact)
        void refreshTargetComments(detail.artifact.channel, detail.artifact.chat_id, 'artifact', detail.artifact.id)
        if (['markdown', 'html', 'code', 'csv'].includes(detail.artifact.kind)) {
          const txt = await fetchArtifactText(detail.artifact.id, detail.artifact.version)
          if (!cancelled) setTextContent(txt)
        }
      })
      .catch((err) => {
        if (!cancelled) setError(err instanceof Error ? err.message : 'Failed to load artifact')
      })
      .finally(() => {
        if (!cancelled) setLoading(false)
      })
    return () => {
      cancelled = true
    }
  }, [artifactId, versionKey])

  // Load previous revision text when user toggles Diff v(N-1)->vN
  useEffect(() => {
    if (!diffMode || !effectiveArtifact || effectiveArtifact.version <= 1) {
      setPrevTextContent(null)
      return
    }
    let cancelled = false
    void fetchArtifactText(effectiveArtifact.id, effectiveArtifact.version - 1)
      .then((txt) => {
        if (!cancelled) setPrevTextContent(txt)
      })
      .catch(() => {
        if (!cancelled) setPrevTextContent(null)
      })
    return () => {
      cancelled = true
    }
  }, [diffMode, effectiveArtifact])

  // Text selection listener inside Markdown body
  const handleBodyMouseUp = useCallback(() => {
    const el = bodyRef.current
    if (!el) return
    const snap = annotationSelection(el)
    if (!snap || !snap.quote.trim()) {
      setSelPill(null)
      return
    }
    const sel = window.getSelection()
    if (!sel || sel.rangeCount !== 1) return
    const rect = sel.getRangeAt(0).getBoundingClientRect()
    const containerRect = el.getBoundingClientRect()
    setSelPill({
      quote: snap.quote.trim(),
      startOffset: snap.startOffset,
      endOffset: snap.endOffset,
      x: Math.max(12, Math.min(rect.left - containerRect.left + rect.width / 2, containerRect.width - 140)),
      y: Math.max(8, rect.top - containerRect.top - 38),
    })
  }, [])

  const handleSaveComment = useCallback(async () => {
    if (!effectiveArtifact || !draftAnchor || !draftBody.trim()) return
    setSavingDraft(true)
    try {
      const res = await createReviewComment({
        channel: effectiveArtifact.channel,
        chat_id: effectiveArtifact.chat_id,
        target_type: 'artifact',
        target_id: effectiveArtifact.id,
        target_version: effectiveArtifact.version,
        file_path: effectiveArtifact.file_name,
        anchor_type: draftAnchor.anchorType,
        anchor: draftAnchor.anchor,
        body: draftBody.trim(),
      })
      applyReviewCommentsUpdatedEvent(effectiveArtifact.channel, effectiveArtifact.chat_id, {
        action: 'created',
        target_type: 'artifact',
        target_id: effectiveArtifact.id,
        comment: res.comment,
      })
      setDraftAnchor(null)
      setDraftBody('')
      setSelPill(null)
      toast.success('已添加批注草稿')
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '添加批注失败')
    } finally {
      setSavingDraft(false)
    }
  }, [effectiveArtifact, draftAnchor, draftBody])

  const handleUpdateComment = useCallback(async (id: string) => {
    if (!effectiveArtifact || !editingBody.trim()) return
    try {
      const res = await updateReviewComment(id, { body: editingBody.trim() })
      applyReviewCommentsUpdatedEvent(effectiveArtifact.channel, effectiveArtifact.chat_id, {
        action: 'updated',
        target_type: 'artifact',
        target_id: effectiveArtifact.id,
        comment: res.comment,
      })
      setEditingId(null)
      setEditingBody('')
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '更新失败')
    }
  }, [effectiveArtifact, editingBody])

  const handleDeleteComment = useCallback(async (id: string) => {
    if (!effectiveArtifact) return
    try {
      await deleteReviewComment(id)
      applyReviewCommentsUpdatedEvent(effectiveArtifact.channel, effectiveArtifact.chat_id, {
        action: 'deleted',
        target_type: 'artifact',
        target_id: effectiveArtifact.id,
        comment_id: id,
      })
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '删除失败')
    }
  }, [effectiveArtifact])

  const handleSubmitComments = useCallback(async () => {
    if (!effectiveArtifact || draftComments.length === 0) return
    setSubmitting(true)
    try {
      const res = await submitReviewComments({
        channel: effectiveArtifact.channel,
        chat_id: effectiveArtifact.chat_id,
        target_type: 'artifact',
        target_id: effectiveArtifact.id,
      })
      applyReviewCommentsUpdatedEvent(effectiveArtifact.channel, effectiveArtifact.chat_id, {
        action: 'submitted',
        target_type: 'artifact',
        target_id: effectiveArtifact.id,
        batch_id: res.batch_id,
        submitted: res.submitted,
      })
      if (res.dispatched === false) {
        toast.warning(
          res.dispatch_error
            ? `已保存 ${res.submitted.length} 条批注，但投递给 Agent 失败：${res.dispatch_error}`
            : `已保存 ${res.submitted.length} 条批注，但未能自动投递给 Agent`,
        )
      } else {
        toast.success(`已发送 ${res.submitted.length} 条批注给 Agent`)
      }
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '发送批注失败')
    } finally {
      setSubmitting(false)
    }
  }, [effectiveArtifact, draftComments.length])

  const handleProceed = useCallback(async () => {
    if (!effectiveArtifact) return
    setProceeding(true)
    try {
      const res = await proceedArtifact(effectiveArtifact.id)
      applyArtifactUpdatedEvent(effectiveArtifact.channel, effectiveArtifact.chat_id, res.artifact)
      if (res.submitted?.length) {
        applyReviewCommentsUpdatedEvent(effectiveArtifact.channel, effectiveArtifact.chat_id, {
          action: 'submitted',
          target_type: 'artifact',
          target_id: effectiveArtifact.id,
          submitted: res.submitted,
        })
      }
      if (res.dispatched === false) {
        toast.warning(
          res.dispatch_error
            ? `已确认状态，但唤醒 Agent 失败：${res.dispatch_error}`
            : '已确认状态，但未能自动唤醒 Agent',
        )
      } else {
        toast.success('已确认执行（Proceed）')
      }
    } catch (err) {
      toast.error(err instanceof Error ? err.message : 'Proceed 失败')
    } finally {
      setProceeding(false)
    }
  }, [effectiveArtifact])

  const handleImageClick = useCallback((e: React.MouseEvent<HTMLDivElement>) => {
    const rect = e.currentTarget.getBoundingClientRect()
    const x = Math.max(0, Math.min(1, (e.clientX - rect.left) / rect.width))
    const y = Math.max(0, Math.min(1, (e.clientY - rect.top) / rect.height))
    setDraftAnchor({
      anchorType: 'image_pin',
      anchor: { x: Number(x.toFixed(4)), y: Number(y.toFixed(4)) },
      label: `Pin (${(x * 100).toFixed(0)}%, ${(y * 100).toFixed(0)}%)`,
    })
  }, [])

  const imagePins = useMemo(
    () => comments.filter((c) => c.anchor_type === 'image_pin' && typeof c.anchor?.x === 'number' && typeof c.anchor?.y === 'number'),
    [comments],
  )

  const diffLines = useMemo(() => {
    if (!diffMode || prevTextContent === null) return []
    return computeSimpleLineDiff(prevTextContent, textContent)
  }, [diffMode, prevTextContent, textContent])

  if (loading) {
    return (
      <div className="flex h-full items-center justify-center bg-bg-primary text-text-muted">
        <Loader2 className="size-4 animate-spin" />
      </div>
    )
  }

  if (error || !effectiveArtifact) {
    return (
      <div className="flex h-full flex-col items-center justify-center gap-2 bg-bg-primary p-6 text-xs text-text-muted">
        <FileText className="size-6 opacity-40" />
        <span>{error || 'Artifact not found'}</span>
      </div>
    )
  }

  const contentSrc = artifactContentUrl(effectiveArtifact.id, { version: effectiveArtifact.version })
  const downloadHref = artifactContentUrl(effectiveArtifact.id, { version: effectiveArtifact.version, download: true })
  const isTextLike = ['markdown', 'html', 'code', 'csv'].includes(effectiveArtifact.kind)
  const showCommentsRail =
    Boolean(draftAnchor) ||
    commentsPref === 'open' ||
    (commentsPref === 'auto' && isWidePanel && comments.length > 0)
  const isFullBleedHtml = !diffMode && effectiveArtifact.kind === 'html' && htmlMode === 'preview'
  const htmlPreviewDoc =
    effectiveArtifact.kind !== 'html'
      ? ''
      : effectiveArtifact.mime_type === 'image/svg+xml' || effectiveArtifact.file_name.toLowerCase().endsWith('.svg')
        ? `<!doctype html><html><body style="margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;background:transparent;">${textContent}</body></html>`
        : textContent

  return (
    <div ref={setPanelEl} data-testid="artifact-panel" className="flex h-full flex-col bg-bg-primary text-text-primary">
      {/* Single Unified 40px Editorial Review Toolbar (never repeats Tab title, never wraps) */}
      <div className="flex h-10 shrink-0 flex-nowrap items-center justify-between gap-2 border-b border-border/70 bg-bg-secondary/45 px-3.5">
        <div className="flex min-w-0 items-center gap-2 overflow-hidden">
          <span className="shrink-0 rounded-md bg-text-primary/[0.07] px-1.5 py-0.5 font-mono text-[10.5px] font-semibold text-text-secondary">
            v{effectiveArtifact.version}
          </span>
          {effectiveArtifact.origin_agent && (
            <span
              data-testid="artifact-origin-agent"
              title={`由子代理 ${effectiveArtifact.origin_agent} 生成`}
              className="inline-flex shrink-0 items-center gap-1 rounded-md border border-indigo-500/25 bg-indigo-500/10 px-1.5 py-0.5 font-mono text-[10px] font-medium text-indigo-600 dark:text-indigo-300"
            >
              <Bot className="size-2.5" />
              <span>{effectiveArtifact.origin_agent}</span>
            </span>
          )}
          {!isCompactBar && (
            <span className="shrink-0 text-[11px] text-text-muted">
              {formatRelTime(effectiveArtifact.updated_at_ns)}
            </span>
          )}
          {revisions.length > 1 && isTextLike && (
            <button
              type="button"
              data-testid="artifact-diff-toggle"
              onClick={() => setDiffMode((v) => !v)}
              title={`对比 v${effectiveArtifact.version - 1} → v${effectiveArtifact.version}`}
              className={cn(
                'inline-flex shrink-0 cursor-pointer items-center gap-1 rounded-md border px-2 py-0.5 text-[11px] font-medium transition-colors',
                diffMode
                  ? 'border-indigo-500/40 bg-indigo-500/12 text-indigo-600 dark:text-indigo-300'
                  : 'border-border/70 bg-bg-primary/70 text-text-secondary hover:text-text-primary',
              )}
            >
              <GitCompare className="size-3" />
              <span>Diff</span>
            </button>
          )}
          {effectiveArtifact.kind === 'html' && !diffMode && (
            <div className="inline-flex shrink-0 rounded-md border border-border/70 bg-bg-primary p-0.5 text-[11px]">
              <button
                type="button"
                onClick={() => setHtmlMode('preview')}
                className={cn(
                  'inline-flex cursor-pointer items-center gap-1 rounded px-1.5 py-0.5 font-medium',
                  htmlMode === 'preview' ? 'bg-text-primary/[0.08] text-text-primary' : 'text-text-muted',
                )}
              >
                <Eye className="size-3" />
                Preview
              </button>
              <button
                type="button"
                onClick={() => setHtmlMode('source')}
                className={cn(
                  'inline-flex cursor-pointer items-center gap-1 rounded px-1.5 py-0.5 font-medium',
                  htmlMode === 'source' ? 'bg-text-primary/[0.08] text-text-primary' : 'text-text-muted',
                )}
              >
                <Code2 className="size-3" />
                Source
              </button>
            </div>
          )}
        </div>

        <div className="flex shrink-0 items-center gap-1.5">
          <button
            type="button"
            data-testid="artifact-comments-toggle"
            onClick={() => setCommentsPref(showCommentsRail ? 'closed' : 'open')}
            title={showCommentsRail ? '收起批注栏' : '打开批注栏'}
            className={cn(
              'inline-flex cursor-pointer items-center gap-1 rounded-lg border px-2 py-1 text-[11px] font-medium transition-colors',
              showCommentsRail
                ? 'border-app-accent/50 bg-app-accent/12 text-app-accent'
                : 'border-border/75 bg-bg-primary/70 text-text-secondary hover:text-text-primary',
            )}
          >
            <MessageSquarePlus className="size-3" />
            <span>
              {comments.length > 0
                ? (isCompactBar ? comments.length : `批注 (${comments.length})`)
                : (isCompactBar ? '' : '批注')}
            </span>
          </button>
          {draftComments.length > 0 && (
            <button
              type="button"
              data-testid="artifact-send-comments"
              disabled={submitting}
              onClick={() => void handleSubmitComments()}
              className="inline-flex cursor-pointer items-center gap-1 rounded-lg border border-amber-500/35 bg-amber-500/12 px-2 py-1 text-[11px] font-medium text-amber-700 transition-colors hover:bg-amber-500/20 disabled:opacity-50 dark:text-amber-300"
            >
              {submitting ? <Loader2 className="size-3 animate-spin" /> : <Send className="size-3" />}
              <span>{isCompactBar ? `发送 (${draftComments.length})` : `发送 ${draftComments.length} 条批注`}</span>
            </button>
          )}
          {(effectiveArtifact.request_feedback || effectiveArtifact.review_status === 'waiting') && (
            <button
              type="button"
              data-testid="artifact-proceed-btn"
              disabled={proceeding}
              onClick={() => void handleProceed()}
              className={cn(
                'inline-flex cursor-pointer items-center gap-1 rounded-lg px-2.5 py-1 text-[11px] font-medium transition-colors disabled:opacity-50',
                effectiveArtifact.review_status === 'proceeded'
                  ? 'border border-emerald-500/35 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300'
                  : 'bg-app-accent text-white hover:opacity-90',
              )}
            >
              {proceeding ? <Loader2 className="size-3 animate-spin" /> : <Check className="size-3" />}
              <span>{effectiveArtifact.review_status === 'proceeded' ? '已确认' : 'Proceed'}</span>
            </button>
          )}
          <button
            type="button"
            data-testid="artifact-focus-toggle"
            title={focusMode ? '退出专注阅读' : '专注阅读模式 (收起侧栏)'}
            onClick={() => dispatchToggleFocusReadingMode()}
            className={cn(
              'inline-flex size-6.5 cursor-pointer items-center justify-center rounded-lg transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary',
              focusMode ? 'bg-app-accent/15 text-app-accent' : 'text-text-muted',
            )}
          >
            {focusMode ? <Minimize2 className="size-3.5" /> : <Maximize2 className="size-3.5" />}
          </button>
          <a
            href={downloadHref}
            download={effectiveArtifact.file_name}
            title="下载文件"
            className="inline-flex size-6.5 items-center justify-center rounded-lg text-text-muted transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
          >
            <Download className="size-3.5" />
          </a>
        </div>
      </div>

      {/* Main Split: Document Canvas + Responsive Margin Comments Rail */}
      <div className="relative flex min-h-0 flex-1 overflow-hidden">
        {/* Document / Media Canvas */}
        <div
          className={cn(
            'relative min-w-0 flex-1 overflow-y-auto',
            isFullBleedHtml ? 'overflow-hidden p-0' : 'px-6 py-5',
          )}
        >
          {diffMode ? (
            <div data-testid="artifact-diff-view" className="overflow-x-auto rounded-lg border border-border/70 bg-bg-secondary/25 py-2 font-mono text-[12px]">
              {diffLines.map((dl, idx) => (
                <div
                  key={idx}
                  className={cn(
                    'flex px-3 py-0.5 leading-[1.55] whitespace-pre-wrap break-all',
                    dl.kind === 'add' && 'border-l-2 border-emerald-500/75 bg-emerald-500/12 text-text-primary',
                    dl.kind === 'del' && 'border-l-2 border-rose-500/75 bg-rose-500/12 text-text-muted line-through',
                    dl.kind === 'ctx' && 'border-l-2 border-transparent text-text-secondary',
                  )}
                >
                  <span className="w-5 shrink-0 select-none opacity-60">
                    {dl.kind === 'add' ? '+' : dl.kind === 'del' ? '-' : ' '}
                  </span>
                  <span className="min-w-0 flex-1">{dl.text}</span>
                </div>
              ))}
            </div>
          ) : effectiveArtifact.kind === 'markdown' ? (
            <div
              ref={bodyRef}
              onMouseUp={handleBodyMouseUp}
              data-testid="artifact-markdown-body"
              className="relative mx-auto max-w-3xl"
            >
              {selPill && (
                <button
                  type="button"
                  data-testid="artifact-add-selection-comment"
                  style={{ left: selPill.x, top: selPill.y }}
                  onMouseDown={(e) => e.preventDefault()}
                  onClick={() => {
                    setDraftAnchor({
                      anchorType: 'text_quote',
                      anchor: {
                        quote: selPill.quote,
                        start_offset: selPill.startOffset,
                        end_offset: selPill.endOffset,
                      },
                      label: `“${selPill.quote.slice(0, 42)}${selPill.quote.length > 42 ? '…' : ''}”`,
                    })
                    setSelPill(null)
                  }}
                  className="absolute z-30 inline-flex cursor-pointer items-center gap-1.5 rounded-full bg-zinc-900 px-2.5 py-1 text-[11px] font-medium text-white shadow-lg transition-transform hover:scale-105 dark:bg-zinc-100 dark:text-zinc-900"
                >
                  <MessageSquarePlus className="size-3" />
                  <span>Add Comment</span>
                </button>
              )}
              <MarkdownRenderer content={textContent} noDebounce />
            </div>
          ) : effectiveArtifact.kind === 'image' ? (
            <div className="flex flex-col items-center gap-2">
              <p className="text-[11px] text-text-muted">点击图片任意位置可放置空间批注针</p>
              <div
                onClick={handleImageClick}
                data-testid="artifact-image-canvas"
                className="relative inline-block max-w-full cursor-crosshair overflow-hidden rounded-xl border border-border/70 bg-bg-secondary/30 shadow-sm"
              >
                <img
                  src={contentSrc}
                  alt={effectiveArtifact.title}
                  className="block max-h-[72vh] max-w-full object-contain select-none"
                  draggable={false}
                />
                {imagePins.map((pin, idx) => (
                  <div
                    key={pin.id}
                    title={pin.body}
                    style={{
                      left: `${(pin.anchor.x ?? 0) * 100}%`,
                      top: `${(pin.anchor.y ?? 0) * 100}%`,
                    }}
                    className={cn(
                      'absolute -translate-x-1/2 -translate-y-1/2 flex size-6 items-center justify-center rounded-full text-[11px] font-bold text-white shadow-md ring-2 ring-white',
                      pin.status === 'draft' ? 'bg-indigo-600' : 'bg-emerald-600',
                    )}
                  >
                    {idx + 1}
                  </div>
                ))}
              </div>
            </div>
          ) : effectiveArtifact.kind === 'html' ? (
            htmlMode === 'preview' ? (
              <iframe
                data-testid="artifact-html-iframe"
                title={effectiveArtifact.title}
                srcDoc={htmlPreviewDoc}
                sandbox="allow-scripts"
                className="block h-full w-full border-0 bg-transparent"
              />
            ) : (
              <CodeLinesWithComments
                text={textContent}
                onSelectLine={(lineNum, lineText) =>
                  setDraftAnchor({
                    anchorType: 'line_range',
                    anchor: { line_start: lineNum, line_end: lineNum, snippet: lineText },
                    label: `Line ${lineNum}`,
                  })
                }
              />
            )
          ) : effectiveArtifact.kind === 'csv' ? (
            <CsvTableView
              text={textContent}
              delimiter={effectiveArtifact.file_name.endsWith('.tsv') ? '\t' : ','}
              onSelectRow={(rowIdx, preview) =>
                setDraftAnchor({
                  anchorType: 'line_range',
                  anchor: { line_start: rowIdx + 1, line_end: rowIdx + 1, snippet: preview },
                  label: `Row ${rowIdx + 1}`,
                })
              }
            />
          ) : effectiveArtifact.kind === 'code' ? (
            <CodeLinesWithComments
              text={textContent}
              onSelectLine={(lineNum, lineText) =>
                setDraftAnchor({
                  anchorType: 'line_range',
                  anchor: { line_start: lineNum, line_end: lineNum, snippet: lineText },
                  label: `Line ${lineNum}`,
                })
              }
            />
          ) : effectiveArtifact.kind === 'pdf' ? (
            <object
              data={contentSrc}
              type="application/pdf"
              className="h-full min-h-[72vh] w-full rounded-lg border border-border/70"
            >
              <a href={downloadHref} className="text-xs text-app-accent underline">
                下载 PDF ({effectiveArtifact.file_name})
              </a>
            </object>
          ) : effectiveArtifact.kind === 'audio' ? (
            <div className="flex flex-col items-center justify-center gap-4 py-12">
              <Music className="size-10 text-amber-500/80" />
              <audio controls src={contentSrc} className="w-full max-w-md" />
            </div>
          ) : effectiveArtifact.kind === 'video' ? (
            <div className="flex justify-center">
              <video controls src={contentSrc} className="max-h-[72vh] max-w-full rounded-xl border border-border/70" />
            </div>
          ) : (
            <div className="flex flex-col items-center justify-center gap-3 py-12 text-xs text-text-muted">
              <FileCode2 className="size-8 opacity-50" />
              <span>{effectiveArtifact.file_name} ({(effectiveArtifact.size_bytes / 1024).toFixed(1)} KB)</span>
              <a
                href={downloadHref}
                download={effectiveArtifact.file_name}
                className="rounded-lg border border-border px-3 py-1.5 text-text-primary hover:bg-bg-tertiary"
              >
                下载文件
              </a>
            </div>
          )}
        </div>

        {/* Right Margin Comment Rail (hidden when 0 comments; side-by-side when wide, slide-over when narrow) */}
        {showCommentsRail && (
        <aside
          data-testid="artifact-comments-rail"
          className={cn(
            'flex shrink-0 flex-col border-l border-border/70 bg-bg-secondary/95 backdrop-blur-md',
            isWidePanel
              ? 'w-[260px] bg-bg-secondary/25'
              : 'absolute top-0 right-0 bottom-0 z-30 w-[268px] shadow-2xl',
          )}
        >
          <div className="flex items-center justify-between border-b border-border/50 px-3 py-2">
            <span className="text-[11px] font-semibold tracking-wide text-text-muted uppercase">
              批注 ({comments.length})
            </span>
            <div className="flex items-center gap-1">
              <button
                type="button"
                data-testid="artifact-add-doc-comment"
                onClick={() =>
                  setDraftAnchor({
                    anchorType: 'document',
                    anchor: {},
                    label: '整体批注',
                  })
                }
                className="inline-flex cursor-pointer items-center gap-1 rounded-md px-1.5 py-0.5 text-[11px] font-medium text-text-secondary hover:bg-text-primary/[0.06] hover:text-text-primary"
              >
                <MessageSquarePlus className="size-3" />
                <span>添加</span>
              </button>
              <button
                type="button"
                title="收起批注栏"
                onClick={() => {
                  setDraftAnchor(null)
                  setCommentsPref('closed')
                }}
                className="cursor-pointer rounded p-0.5 text-text-muted hover:text-text-primary"
              >
                <X className="size-3.5" />
              </button>
            </div>
          </div>

          <div className="flex-1 space-y-2.5 overflow-y-auto p-3">
            {/* Active Composer */}
            {draftAnchor && (
              <div
                data-testid="artifact-comment-composer"
                className="rounded-xl border border-app-accent/45 bg-bg-primary p-2.5 shadow-sm"
              >
                <div className="mb-1.5 flex items-center justify-between gap-1 text-[10.5px] font-medium text-text-muted">
                  <span className="truncate">{draftAnchor.label}</span>
                  <button
                    type="button"
                    onClick={() => {
                      setDraftAnchor(null)
                      setDraftBody('')
                    }}
                    className="cursor-pointer rounded p-0.5 hover:bg-bg-tertiary hover:text-text-primary"
                  >
                    <X className="size-3" />
                  </button>
                </div>
                <textarea
                  autoFocus
                  rows={3}
                  value={draftBody}
                  onChange={(e) => setDraftBody(e.target.value)}
                  onKeyDown={(e) => {
                    if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
                      e.preventDefault()
                      void handleSaveComment()
                    }
                  }}
                  placeholder="输入批注意见… (⌘↵ 保存草稿)"
                  className="w-full resize-none rounded-lg border border-border/70 bg-bg-secondary/35 px-2 py-1.5 text-[12px] text-text-primary placeholder:text-text-muted/70 focus:border-app-accent focus:outline-none"
                />
                <div className="mt-1.5 flex justify-end gap-1.5">
                  <button
                    type="button"
                    onClick={() => {
                      setDraftAnchor(null)
                      setDraftBody('')
                    }}
                    className="cursor-pointer rounded-md px-2 py-1 text-[11px] text-text-muted hover:text-text-primary"
                  >
                    取消
                  </button>
                  <button
                    type="button"
                    data-testid="artifact-comment-save"
                    disabled={savingDraft || !draftBody.trim()}
                    onClick={() => void handleSaveComment()}
                    className="inline-flex cursor-pointer items-center gap-1 rounded-md bg-app-accent px-2.5 py-1 text-[11px] font-medium text-white disabled:opacity-45"
                  >
                    {savingDraft && <Loader2 className="size-3 animate-spin" />}
                    <span>保存草稿</span>
                  </button>
                </div>
              </div>
            )}

            {comments.length === 0 && !draftAnchor && (
              <p className="py-6 text-center text-[11.5px] leading-relaxed text-text-muted">
                {effectiveArtifact.kind === 'markdown'
                  ? '选中正文任意文字，或点击上方「添加」写批注。'
                  : effectiveArtifact.kind === 'image'
                    ? '点击图片任意位置放置空间批注针。'
                    : '点击行号或上方「添加」写批注，再统一发给 Agent。'}
              </p>
            )}

            {[...draftComments, ...submittedComments].map((c) => {
              const isDraft = c.status === 'draft'
              const isEditing = editingId === c.id
              return (
                <div
                  key={c.id}
                  data-testid={`artifact-comment-${c.id}`}
                  className={cn(
                    'rounded-xl border p-2.5 text-[12px] transition-colors',
                    isDraft
                      ? 'border-amber-500/35 bg-bg-primary shadow-xs'
                      : 'border-border/60 bg-bg-primary/60 opacity-80',
                  )}
                >
                  <div className="mb-1 flex items-center justify-between gap-1">
                    <span className="truncate font-mono text-[10px] text-text-muted">
                      {c.anchor_type === 'text_quote' && c.anchor?.quote
                        ? `“${c.anchor.quote.slice(0, 26)}${c.anchor.quote.length > 26 ? '…' : ''}”`
                        : c.anchor_type === 'line_range' && c.anchor?.line_start
                          ? `Line ${c.anchor.line_start}`
                          : c.anchor_type === 'image_pin' && typeof c.anchor?.x === 'number'
                            ? `Pin (${Math.round(c.anchor.x * 100)}%, ${Math.round((c.anchor.y ?? 0) * 100)}%)`
                            : '整体意见'}
                    </span>
                    <div className="flex shrink-0 items-center gap-1">
                      <span
                        className={cn(
                          'rounded px-1 py-px text-[9.5px] font-medium',
                          isDraft
                            ? 'bg-amber-500/15 text-amber-700 dark:text-amber-300'
                            : 'bg-emerald-500/15 text-emerald-700 dark:text-emerald-300',
                        )}
                      >
                        {isDraft ? 'Draft' : 'Sent'}
                      </span>
                      {isDraft && !isEditing && (
                        <>
                          <button
                            type="button"
                            onClick={() => {
                              setEditingId(c.id)
                              setEditingBody(c.body)
                            }}
                            className="cursor-pointer rounded p-0.5 text-text-muted hover:text-text-primary"
                          >
                            <Pencil className="size-3" />
                          </button>
                          <button
                            type="button"
                            onClick={() => void handleDeleteComment(c.id)}
                            className="cursor-pointer rounded p-0.5 text-text-muted hover:text-rose-500"
                          >
                            <Trash2 className="size-3" />
                          </button>
                        </>
                      )}
                    </div>
                  </div>
                  {isEditing ? (
                    <div className="space-y-1.5">
                      <textarea
                        rows={2}
                        value={editingBody}
                        onChange={(e) => setEditingBody(e.target.value)}
                        className="w-full resize-none rounded border border-border bg-bg-secondary/40 px-1.5 py-1 text-[11.5px] focus:outline-none"
                      />
                      <div className="flex justify-end gap-1">
                        <button
                          type="button"
                          onClick={() => setEditingId(null)}
                          className="cursor-pointer px-1.5 py-0.5 text-[10.5px] text-text-muted"
                        >
                          取消
                        </button>
                        <button
                          type="button"
                          onClick={() => void handleUpdateComment(c.id)}
                          className="cursor-pointer rounded bg-app-accent px-2 py-0.5 text-[10.5px] text-white"
                        >
                          保存
                        </button>
                      </div>
                    </div>
                  ) : (
                    <p className="whitespace-pre-wrap leading-relaxed text-text-primary">{c.body}</p>
                  )}
                </div>
              )
            })}
          </div>
        </aside>
        )}
      </div>
    </div>
  )
}

function CodeLinesWithComments({
  text,
  onSelectLine,
}: {
  text: string
  onSelectLine: (lineNum: number, lineText: string) => void
}) {
  const lines = useMemo(() => text.split('\n'), [text])
  return (
    <div className="overflow-x-auto rounded-lg border border-border/70 bg-bg-secondary/20 py-2 font-mono text-[12px]">
      {lines.map((line, i) => (
        <div
          key={i}
          className="group flex items-start px-2 leading-[1.6] hover:bg-text-primary/[0.035]"
        >
          <button
            type="button"
            title={`评论第 ${i + 1} 行`}
            onClick={() => onSelectLine(i + 1, line)}
            className="mr-1.5 mt-0.5 flex size-4 shrink-0 cursor-pointer items-center justify-center rounded bg-app-accent text-[11px] font-bold text-white opacity-0 transition-opacity group-hover:opacity-100"
          >
            +
          </button>
          <span className="w-10 shrink-0 select-none pr-3 text-right text-[11px] text-text-muted/60">
            {i + 1}
          </span>
          <span className="min-w-0 flex-1 whitespace-pre">{line}</span>
        </div>
      ))}
    </div>
  )
}

function CsvTableView({
  text,
  delimiter,
  onSelectRow,
}: {
  text: string
  delimiter: string
  onSelectRow: (rowIdx: number, preview: string) => void
}) {
  const rows = useMemo(() => parseCSVRows(text, delimiter), [text, delimiter])
  if (rows.length === 0) return <p className="text-xs text-text-muted">Empty table</p>
  const [header, ...body] = rows
  return (
    <div className="overflow-auto rounded-lg border border-border/70">
      <table className="w-full border-collapse text-left font-mono text-[11.5px]">
        <thead className="sticky top-0 bg-bg-secondary">
          <tr>
            <th className="w-10 border-b border-border/70 px-2 py-1.5 text-right text-text-muted">#</th>
            {header.map((cell, ci) => (
              <th key={ci} className="border-b border-border/70 px-3 py-1.5 font-semibold text-text-primary">
                {cell}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {body.map((row, ri) => (
            <tr
              key={ri}
              onClick={() => onSelectRow(ri + 1, row.join(' | '))}
              className="cursor-pointer border-b border-border/40 hover:bg-text-primary/[0.03]"
            >
              <td className="px-2 py-1 text-right text-text-muted/65">{ri + 1}</td>
              {row.map((cell, ci) => (
                <td key={ci} className="px-3 py-1 text-text-secondary">
                  {cell}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}
