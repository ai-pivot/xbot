/**
 * InlineAskDock — Compact, calm v6.1 Ask + Approval dock mounted right above
 * the session composer.
 *
 * v6.1 Spatial De-Crowding improvements:
 *  - ~45% shorter expanded height (~175px vs 340px): linked artifact pill sits
 *    inline in the header row, single-line option rows with inline Recommended
 *    badge, and custom free-text box expands on demand via `+ 自定义` in footer.
 *  - Split-pane auto-yield: when a right split work tab (Artifact / Review / Diff)
 *    is open, defaults to the sleek 36px single-line bar so 85% of the chat
 *    viewport stays unobstructed while remaining 1 click away to expand.
 */
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  AlertTriangle,
  Bot,
  Check,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  FileText,
  HelpCircle,
  Loader2,
  Plus,
  ShieldAlert,
} from 'lucide-react'
import { toast } from 'sonner'

import { respondAsk } from '@/interactions/api'
import { applyAskUpdatedEvent, useGlobalPendingAsks, useInteractionsStore } from '@/interactions/store'
import type { AskCard } from '@/interactions/types'
import { cn } from '@/lib/utils'

export interface InlineAskDockProps {
  channel: string
  chatID: string
  /** When a split work pane (Artifact/Review/Diff) is open alongside chat,
   *  yield space by defaulting to the sleek 36px collapsed bar. */
  hasSplitWorkTab?: boolean
  onOpenArtifact?: (artifactId: string) => void
}

export function InlineAskDock({
  channel,
  chatID,
  hasSplitWorkTab = false,
  onOpenArtifact,
}: InlineAskDockProps) {
  const allPending = useGlobalPendingAsks(Boolean(chatID))
  const store = useInteractionsStore()

  const sessionAsks = useMemo(
    () => allPending.filter((a) => a.channel === (channel || 'web') && a.chat_id === chatID),
    [allPending, channel, chatID],
  )

  const recentResolved = useMemo(() => {
    const list = Object.values(store.resolvedAsksById).filter(
      (a) => a.channel === (channel || 'web') && a.chat_id === chatID && a.status === 'answered',
    )
    list.sort((a, b) => (b.resolved_at_ns ?? 0) - (a.resolved_at_ns ?? 0))
    return list[0] ?? null
  }, [store.resolvedAsksById, channel, chatID])

  const [index, setIndex] = useState(0)
  const [collapsed, setCollapsed] = useState(hasSplitWorkTab)
  const prevSplitRef = useRef(hasSplitWorkTab)
  const [selectedIds, setSelectedIds] = useState<string[]>([])
  const [freeText, setFreeText] = useState('')
  const [showCustomInput, setShowCustomInput] = useState(false)
  const [submitting, setSubmitting] = useState(false)
  const [dismissedAuditId, setDismissedAuditId] = useState<string | null>(null)

  // Auto-yield to collapsed 36px strip whenever user opens a split work pane
  useEffect(() => {
    if (hasSplitWorkTab && !prevSplitRef.current) {
      setCollapsed(true)
    }
    prevSplitRef.current = hasSplitWorkTab
  }, [hasSplitWorkTab])

  const clampedIndex = sessionAsks.length > 0 ? Math.min(index, sessionAsks.length - 1) : 0
  const activeCard: AskCard | null = sessionAsks[clampedIndex] ?? null

  useEffect(() => {
    if (!activeCard) {
      setSelectedIds([])
      setFreeText('')
      setShowCustomInput(false)
      return
    }
    const rec = (activeCard.options ?? []).find((o) => o.recommended)
    setSelectedIds(rec ? [rec.id] : [])
    setFreeText('')
    setShowCustomInput(activeCard.mode === 'text' || !(activeCard.options && activeCard.options.length > 0))
  }, [activeCard?.id]) // eslint-disable-line react-hooks/exhaustive-deps

  const toggleOption = useCallback(
    (optId: string) => {
      if (!activeCard) return
      if (activeCard.mode === 'multi') {
        setSelectedIds((prev) =>
          prev.includes(optId) ? prev.filter((id) => id !== optId) : [...prev, optId],
        )
      } else {
        setSelectedIds([optId])
      }
    },
    [activeCard],
  )

  const canConfirm = useMemo(() => {
    if (!activeCard) return false
    const opts = activeCard.options ?? []
    const hasText = freeText.trim().length > 0
    if (activeCard.mode === 'text') return hasText
    if (opts.length > 0 && (activeCard.mode === 'single' || activeCard.mode === 'multi')) {
      return selectedIds.length > 0 || hasText
    }
    return true
  }, [activeCard, selectedIds, freeText])

  const handleSubmit = useCallback(
    async (action: 'confirm' | 'dismiss') => {
      if (!activeCard || submitting) return
      if (action === 'confirm' && !canConfirm) {
        toast.info(activeCard.mode === 'text' ? '请输入回复内容后再确认' : '请先选择至少一个选项或填写自定义说明')
        return
      }
      setSubmitting(true)
      try {
        const res = await respondAsk(activeCard.id, {
          selected_ids: action === 'confirm' ? selectedIds : undefined,
          free_text: action === 'confirm' ? freeText.trim() || undefined : undefined,
          action,
        })
        applyAskUpdatedEvent(res.ask)
        if (action === 'dismiss') {
          toast.info('已忽略该确认项')
        } else if (res.dispatched === false) {
          toast.warning(
            res.dispatch_error
              ? `答案已保存，但投递给 Agent 失败：${res.dispatch_error}`
              : '答案已保存，但未能自动投递给 Agent，请检查会话状态',
          )
        }
      } catch (err) {
        toast.error(err instanceof Error ? err.message : '提交失败')
      } finally {
        setSubmitting(false)
      }
    },
    [activeCard, submitting, canConfirm, selectedIds, freeText],
  )

  useEffect(() => {
    if (!activeCard || collapsed) return
    const onKeyDown = (e: KeyboardEvent) => {
      const target = e.target as HTMLElement | null
      const inInput = target && (target.tagName === 'TEXTAREA' || target.tagName === 'INPUT')
      if (e.key === 'Escape') {
        setCollapsed(true)
        return
      }
      if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
        e.preventDefault()
        void handleSubmit('confirm')
        return
      }
      if (!inInput && /^[1-9]$/.test(e.key)) {
        const idx = Number(e.key) - 1
        const opt = activeCard.options?.[idx]
        if (opt) {
          e.preventDefault()
          toggleOption(opt.id)
        }
      }
    }
    document.addEventListener('keydown', onKeyDown)
    return () => document.removeEventListener('keydown', onKeyDown)
  }, [activeCard, collapsed, handleSubmit, toggleOption])

  if (!activeCard) {
    if (recentResolved && recentResolved.id !== dismissedAuditId) {
      const chosen = recentResolved.answer?.selected_ids?.length
        ? recentResolved.answer.selected_ids
            .map((id) => recentResolved.options?.find((o) => o.id === id)?.label ?? id)
            .join(', ')
        : recentResolved.answer?.free_text || 'Confirmed'
      return (
        <div
          data-testid="inline-ask-audit-pill"
          className="mx-auto mb-1.5 flex w-full max-w-3xl items-center justify-between gap-2 rounded-xl border border-emerald-500/25 bg-emerald-500/[0.06] px-3 py-1 text-[11.5px] text-text-secondary"
        >
          <div className="flex min-w-0 items-center gap-1.5">
            <Check className="size-3.5 shrink-0 text-emerald-600 dark:text-emerald-400" />
            <span className="font-medium text-text-primary">Decided</span>
            <span className="text-text-muted">·</span>
            <span className="truncate">{recentResolved.title}</span>
            <span className="text-text-muted">→</span>
            <span className="truncate font-medium text-text-primary">“{chosen}”</span>
          </div>
          <button
            type="button"
            onClick={() => setDismissedAuditId(recentResolved.id)}
            className="shrink-0 cursor-pointer text-[10.5px] text-text-muted hover:text-text-primary"
          >
            收起
          </button>
        </div>
      )
    }
    return null
  }

  if (collapsed) {
    return (
      <div
        data-testid="inline-ask-collapsed-bar"
        className="mx-auto mb-1.5 flex h-9 w-full max-w-3xl items-center justify-between gap-2 rounded-xl border border-amber-500/30 bg-bg-elevated px-3 shadow-xs"
      >
        <div className="flex min-w-0 items-center gap-2 text-[12px]">
          <span className="size-1.5 shrink-0 rounded-full bg-amber-500" />
          <span className="shrink-0 text-text-muted">待决策:</span>
          {activeCard.origin_agent && (
            <span
              data-testid="inline-ask-origin-agent"
              className="inline-flex shrink-0 items-center gap-1 rounded bg-indigo-500/12 px-1.5 py-px font-mono text-[10px] font-medium text-indigo-600 dark:text-indigo-300"
            >
              <Bot className="size-2.5" />
              {activeCard.origin_agent}
            </span>
          )}
          <span className="truncate font-medium text-text-primary">{activeCard.title}</span>
          {sessionAsks.length > 1 && (
            <span className="rounded-full bg-text-primary/[0.07] px-1.5 py-px font-mono text-[10px] text-text-muted">
              +{sessionAsks.length - 1}
            </span>
          )}
        </div>
        <button
          type="button"
          data-testid="inline-ask-expand-btn"
          onClick={() => setCollapsed(false)}
          className="shrink-0 cursor-pointer rounded-lg border border-border/80 bg-bg-primary px-2.5 py-0.5 text-[11px] font-medium text-text-primary transition-colors hover:bg-bg-tertiary"
        >
          展开
        </button>
      </div>
    )
  }

  const options = activeCard.options ?? []
  const isDanger = activeCard.severity === 'danger'
  const isWarning = activeCard.severity === 'warning'

  return (
    <div
      data-testid="inline-ask-dock"
      className={cn(
        'mx-auto mb-2 w-full max-w-3xl overflow-hidden rounded-xl border bg-bg-elevated shadow-md transition-all',
        isDanger
          ? 'border-rose-500/40 border-t-2 border-t-rose-500'
          : isWarning
            ? 'border-amber-500/40 border-t-2 border-t-amber-500'
            : 'border-border/90 border-t-2 border-t-app-accent',
      )}
    >
      {/* Compact merged single header row: title + inline artifact chip + pager + collapse */}
      <div className="flex items-center justify-between gap-2 px-3 pt-2.5 pb-1.5">
        <div className="flex min-w-0 items-center gap-1.5">
          {isDanger ? (
            <ShieldAlert className="size-3.5 shrink-0 text-rose-500" />
          ) : isWarning ? (
            <AlertTriangle className="size-3.5 shrink-0 text-amber-500" />
          ) : (
            <HelpCircle className="size-3.5 shrink-0 text-app-accent" />
          )}
          <h4 className="truncate text-[12.5px] font-semibold text-text-primary">
            {activeCard.title}
          </h4>
          {activeCard.origin_agent && (
            <span
              data-testid="inline-ask-origin-agent"
              title={`发起子代理: ${activeCard.origin_agent}`}
              className="inline-flex shrink-0 items-center gap-1 rounded-md border border-indigo-500/25 bg-indigo-500/10 px-1.5 py-px font-mono text-[10px] font-medium text-indigo-600 dark:text-indigo-300"
            >
              <Bot className="size-2.5" />
              <span>{activeCard.origin_agent}</span>
            </span>
          )}
        </div>
        <div className="flex shrink-0 items-center gap-1.5">
          {activeCard.artifact_id && onOpenArtifact && (
            <button
              type="button"
              onClick={() => onOpenArtifact(activeCard.artifact_id!)}
              className="inline-flex cursor-pointer items-center gap-1 rounded-md border border-border/75 bg-bg-secondary/70 px-1.5 py-0.5 text-[10.5px] font-medium text-text-secondary transition-colors hover:border-app-accent/45 hover:text-text-primary"
            >
              <FileText className="size-3 text-app-accent" />
              <span>Artifact ↗</span>
            </button>
          )}
          {sessionAsks.length > 1 && (
            <div className="flex items-center gap-0.5 rounded-md border border-border/70 bg-bg-primary/60 px-1 py-0.5 font-mono text-[10.5px] text-text-muted">
              <button
                type="button"
                disabled={clampedIndex <= 0}
                onClick={() => setIndex((i) => Math.max(0, i - 1))}
                className="cursor-pointer rounded p-0.5 hover:text-text-primary disabled:opacity-35"
              >
                <ChevronLeft className="size-3" />
              </button>
              <span className="px-0.5">
                {clampedIndex + 1}/{sessionAsks.length}
              </span>
              <button
                type="button"
                disabled={clampedIndex >= sessionAsks.length - 1}
                onClick={() => setIndex((i) => Math.min(sessionAsks.length - 1, i + 1))}
                className="cursor-pointer rounded p-0.5 hover:text-text-primary disabled:opacity-35"
              >
                <ChevronRight className="size-3" />
              </button>
            </div>
          )}
          <button
            type="button"
            title="折叠 (Esc)"
            onClick={() => setCollapsed(true)}
            className="flex size-5.5 cursor-pointer items-center justify-center rounded-md text-text-muted hover:bg-text-primary/[0.06] hover:text-text-primary"
          >
            <ChevronDown className="size-3.5" />
          </button>
        </div>
      </div>

      {/* Slim body */}
      <div className="px-3 pb-2">
        {activeCard.prompt && activeCard.prompt !== activeCard.title && (
          <p className="mb-1.5 text-[11.5px] leading-snug text-text-secondary">
            {activeCard.prompt}
          </p>
        )}

        {options.length > 0 && (
          <div className="space-y-1">
            {options.map((opt, idx) => {
              const selected = selectedIds.includes(opt.id)
              return (
                <button
                  key={opt.id}
                  type="button"
                  data-testid={`inline-ask-option-${opt.id}`}
                  onClick={() => toggleOption(opt.id)}
                  className={cn(
                    'flex w-full cursor-pointer items-center justify-between gap-2 rounded-lg border px-2.5 py-1.5 text-left text-[12px] transition-all',
                    selected
                      ? 'border-app-accent/55 bg-app-accent/[0.08] text-text-primary'
                      : 'border-border/70 bg-bg-primary/65 text-text-secondary hover:border-border-strong hover:text-text-primary',
                  )}
                >
                  <div className="flex min-w-0 items-start gap-2">
                    <span
                      className={cn(
                        'mt-0.5 flex size-4.5 shrink-0 items-center justify-center rounded border font-mono text-[10px]',
                        selected
                          ? 'border-app-accent/50 bg-app-accent/15 text-app-accent font-semibold'
                          : 'border-border/80 bg-bg-secondary text-text-muted',
                      )}
                    >
                      {idx + 1}
                    </span>
                    <div className="min-w-0 flex-1">
                      <div className="flex min-w-0 items-center gap-1.5">
                        <span className="truncate font-medium text-text-primary">{opt.label}</span>
                        {opt.recommended && (
                          <span className="shrink-0 rounded bg-emerald-500/12 px-1.5 py-px text-[9.5px] font-medium text-emerald-700 dark:text-emerald-300">
                            Recommended
                          </span>
                        )}
                      </div>
                      {opt.description && (
                        <p className="mt-0.5 text-[11px] leading-snug text-text-muted">
                          {opt.description}
                        </p>
                      )}
                    </div>
                  </div>
                  {selected && (
                    <span className="flex size-4 shrink-0 items-center justify-center rounded-full bg-app-accent text-white">
                      <Check className="size-2.5" />
                    </span>
                  )}
                </button>
              )
            })}
          </div>
        )}

        {showCustomInput && (
          <textarea
            rows={2}
            value={freeText}
            onChange={(e) => setFreeText(e.target.value)}
            placeholder="输入补充说明或自定义指令…"
            className="mt-1.5 w-full resize-none rounded-lg border border-border/80 bg-bg-primary px-2.5 py-1.5 text-[12px] text-text-primary placeholder:text-text-muted/70 focus:border-app-accent focus:outline-none"
          />
        )}
      </div>

      {/* Compact Footer */}
      <div className="flex items-center justify-between gap-2 border-t border-border/60 bg-bg-secondary/35 px-3 py-1.5">
        {options.length > 0 && !showCustomInput ? (
          <button
            type="button"
            onClick={() => setShowCustomInput(true)}
            className="inline-flex cursor-pointer items-center gap-1 rounded-md px-1.5 py-0.5 text-[11px] font-medium text-text-muted transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
          >
            <Plus className="size-3" />
            <span>自定义</span>
          </button>
        ) : (
          <span className="hidden text-[10px] text-text-muted sm:inline">
            1–{Math.max(1, options.length)} 选择 · ⌘↵ 确认 · Esc 暂缓
          </span>
        )}
        <div className="ml-auto flex items-center gap-1.5">
          <button
            type="button"
            data-testid="inline-ask-dismiss"
            disabled={submitting}
            onClick={() => void handleSubmit('dismiss')}
            className="cursor-pointer rounded-lg border border-border/80 bg-bg-primary px-2.5 py-0.5 text-[11.5px] font-medium text-text-secondary transition-colors hover:bg-bg-tertiary hover:text-text-primary disabled:opacity-45"
          >
            忽略
          </button>
          <button
            type="button"
            data-testid="inline-ask-confirm"
            disabled={submitting || !canConfirm}
            title={!canConfirm ? '请先选择选项或输入自定义内容' : undefined}
            onClick={() => void handleSubmit('confirm')}
            className="inline-flex cursor-pointer items-center gap-1 rounded-lg bg-app-accent px-3 py-0.5 text-[11.5px] font-medium text-white transition-opacity hover:opacity-90 disabled:cursor-not-allowed disabled:opacity-45"
          >
            {submitting && <Loader2 className="size-3 animate-spin" />}
            <span>确认 ⌘↵</span>
          </button>
        </div>
      </div>
    </div>
  )
}
