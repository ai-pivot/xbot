/**
 * TurnFooter — AGY-style completed-turn footer rendered inline beneath an
 * AssistantMessage:
 *   1. TurnChangedFilesCard: `N files changed +A -R >` + `[Review]` pill button.
 *      Expanding reveals each modified file (`fileName`, muted `dirPath`, `+A -R`);
 *      clicking `Review` or any file opens the right-side split `Review` Dockview panel
 *      so the user can read the transcript on the left and review diffs on the right.
 *   2. Static Action & Timestamp row: `[Copy] [👍] [👎] 4m ago` (never a floating
 *      overlay; thumbs up/down persist to SQLite via /api/feedback for DPO/RL).
 */
import { memo, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  ArrowUpRight,
  Check,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  Columns2,
  Copy,
  FileCode2,
  FileDiff,
  GitFork,
  Pencil,
  ThumbsDown,
  ThumbsUp,
  Trash2,
} from 'lucide-react'
import {
  branchDisplayTitle,
  branchReplySummary,
  formatBranchRelativeTime,
  formatBranchTurnDelta,
} from '@/components/session/branchDigest'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from '@/components/ui/tooltip'
import { useI18n } from '@/providers/i18n'
import type { ChatMessage, LineageNode, RewindSibling, TurnBranchPoint } from '@/types/shared'
import { useCwd } from '@/providers/CwdProvider'
import { useSessionArtifactsState } from '@/interactions/store'
import { useWorkspaceActions } from '@/workspace/workspaceActions'
import { resolveCopyText } from './MessageActions'
import { useToolSession } from './ToolSessionContext'
import { TurnArtifactCards } from './TurnArtifactCards'
import { aggregateTurnArtifacts } from './turnArtifactSummary'
import { aggregateTurnDiffs } from './turnDiffSummary'
import {
  submitMessageFeedback,
  useMessageRating,
  type FeedbackRating,
} from './feedbackStore'

export interface TurnFooterProps {
  message: ChatMessage
  /** Preceding user prompt excerpt for "For Turn ..." header & DPO feedback storage. */
  promptText?: string
  /** Optional rewind siblings & child forks anchored at this turn. */
  branchPoint?: TurnBranchPoint
  onSwitchBranch?: (targetTenantID: number) => void
  onOpenBranchSnapshot?: (sib: RewindSibling, turnID: number) => void
  onRenameBranch?: (targetTenantID: number, label: string) => void | Promise<void>
  onPromoteBranch?: (sib: RewindSibling) => void | Promise<void>
  onDeleteBranch?: (targetTenantID: number) => void | Promise<void>
  onOpenFork?: (node: LineageNode, split?: boolean) => void
}

/** Format an ISO timestamp as compact relative time ("刚刚", "4m ago", "2h ago", "3d ago"). */
export function formatRelativeTime(iso: string | undefined, nowMs = Date.now()): string {
  if (!iso) return ''
  const parsed = Date.parse(iso)
  if (!Number.isFinite(parsed)) return ''
  const diffSec = Math.max(0, Math.floor((nowMs - parsed) / 1000))
  if (diffSec < 45) return '刚刚'
  const diffMin = Math.floor(diffSec / 60)
  if (diffMin < 60) return `${diffMin}m ago`
  const diffHr = Math.floor(diffMin / 60)
  if (diffHr < 24) return `${diffHr}h ago`
  const diffDay = Math.floor(diffHr / 24)
  if (diffDay < 30) return `${diffDay}d ago`
  const d = new Date(parsed)
  return `${d.getMonth() + 1}/${d.getDate()}`
}

function formatAbsoluteTime(iso: string | undefined): string {
  if (!iso) return ''
  const parsed = Date.parse(iso)
  if (!Number.isFinite(parsed)) return ''
  try {
    return new Date(parsed).toLocaleString()
  } catch {
    return iso
  }
}

export const TurnFooter = memo(function TurnFooter({
  message,
  promptText,
  branchPoint,
  onSwitchBranch,
  onOpenBranchSnapshot,
  onRenameBranch,
  onPromoteBranch,
  onDeleteBranch,
  onOpenFork,
}: TurnFooterProps) {
  const { locale } = useI18n()
  const isZh = (locale ?? 'zh-CN').startsWith('zh')
  const [forksOpen, setForksOpen] = useState(false)
  const [pickerOpen, setPickerOpen] = useState(false)
  const [renamingTenantID, setRenamingTenantID] = useState<number | null>(null)
  const [renameDraft, setRenameDraft] = useState('')
  const { cwd } = useCwd()
  const { channel, chatID } = useToolSession()
  const wsActions = useWorkspaceActions()

  const diffSummary = useMemo(
    () => aggregateTurnDiffs(message.iterations, cwd, message.changedFiles),
    [message.iterations, cwd, message.changedFiles],
  )
  const hasRawArtifacts = useMemo(() => {
    if (message.artifacts && message.artifacts.length > 0) return true
    for (const iter of message.iterations ?? []) {
      for (const tool of iter.tools ?? []) {
        if (tool.name === 'WriteArtifact') return true
      }
    }
    return false
  }, [message.artifacts, message.iterations])
  const { items: liveArtifacts, loaded: liveArtifactsLoaded } = useSessionArtifactsState(
    channel,
    chatID ?? undefined,
    hasRawArtifacts,
  )
  const turnArtifacts = useMemo(
    () =>
      hasRawArtifacts
        ? aggregateTurnArtifacts(
            message.iterations,
            message.artifacts,
            liveArtifacts,
            liveArtifactsLoaded,
          )
        : [],
    [hasRawArtifacts, message.iterations, message.artifacts, liveArtifacts, liveArtifactsLoaded],
  )
  const [filesExpanded, setFilesExpanded] = useState(false)
  const [copied, setCopied] = useState(false)
  const copyTimerRef = useRef<number | null>(null)
  const [nowMs, setNowMs] = useState(() => Date.now())

  const rating = useMessageRating(channel, chatID, message.id)
  const replyText = useMemo(() => resolveCopyText(message), [message])

  // Refresh relative timestamp once per minute while mounted.
  useEffect(() => {
    if (!message.timestamp) return
    const id = window.setInterval(() => setNowMs(Date.now()), 60_000)
    return () => window.clearInterval(id)
  }, [message.timestamp])

  useEffect(() => {
    return () => {
      if (copyTimerRef.current !== null) window.clearTimeout(copyTimerRef.current)
    }
  }, [])

  const handleCopy = useCallback(() => {
    if (!replyText) return
    if (navigator.clipboard?.writeText) {
      void navigator.clipboard.writeText(replyText)
    }
    setCopied(true)
    if (copyTimerRef.current !== null) window.clearTimeout(copyTimerRef.current)
    copyTimerRef.current = window.setTimeout(() => setCopied(false), 1600)
  }, [replyText])

  const handleRate = useCallback(
    (target: 1 | -1) => {
      if (!chatID) return
      const next: FeedbackRating = rating === target ? 0 : target
      void submitMessageFeedback({
        channel,
        chatID,
        turnID: message.turnID,
        messageID: message.id,
        rating: next,
        promptText,
        replyText,
      })
    },
    [channel, chatID, message.id, message.turnID, promptText, rating, replyText],
  )

  const handleOpenReview = useCallback(
    (focusPath?: string) => {
      if (diffSummary.files.length === 0) return
      wsActions.openReview({
        turnLabel: promptText?.trim().slice(0, 80) || undefined,
        channel,
        chatID: chatID ?? undefined,
        turnID: message.turnID,
        files: diffSummary.files,
        totalAdded: diffSummary.totalAdded,
        totalRemoved: diffSummary.totalRemoved,
        focusPath,
        split: true,
      })
    },
    [channel, chatID, diffSummary, message.turnID, promptText, wsActions],
  )

  const relTime = useMemo(
    () => formatRelativeTime(message.timestamp, nowMs),
    [message.timestamp, nowMs],
  )
  const absTime = useMemo(
    () => formatAbsoluteTime(message.timestamp),
    [message.timestamp],
  )

  return (
    <div data-testid="turn-footer" className="mt-3 space-y-2.5 select-none">
      {/* 0. Published Artifact Deliverable Cards (above Changed Files Review card) */}
      {turnArtifacts.length > 0 && (
        <TurnArtifactCards
          artifacts={turnArtifacts}
          channel={channel}
          chatID={chatID ?? undefined}
          isZh={isZh}
        />
      )}

      {/* 1. Changed Files Summary Card (`N files changed +A -R > [Review]`) */}
      {diffSummary.files.length > 0 && (
        <div
          data-testid="turn-changed-files"
          className="overflow-hidden rounded-xl border border-border/75 bg-bg-secondary/35 transition-colors"
        >
          <div className="flex items-center justify-between gap-2 px-3.5 py-2">
            <button
              type="button"
              data-testid="turn-changed-files-toggle"
              aria-expanded={filesExpanded}
              onClick={() => setFilesExpanded((v) => !v)}
              className="flex min-w-0 flex-1 items-center gap-2 text-left text-[13px] text-text-primary/90 transition-colors hover:text-text-primary"
            >
              <span className="font-medium">
                {diffSummary.files.length}{' '}
                {diffSummary.files.length === 1 ? 'file' : 'files'} changed
              </span>
              <span className="font-mono text-xs">
                <span className="text-emerald-600 dark:text-emerald-400">
                  +{diffSummary.totalAdded}
                </span>{' '}
                <span className="text-rose-600 dark:text-rose-400">
                  -{diffSummary.totalRemoved}
                </span>
              </span>
              {filesExpanded ? (
                <ChevronDown className="size-3.5 shrink-0 text-text-muted" />
              ) : (
                <ChevronRight className="size-3.5 shrink-0 text-text-muted" />
              )}
            </button>

            <button
              type="button"
              data-testid="turn-review-btn"
              onClick={() => handleOpenReview()}
              className="inline-flex shrink-0 items-center gap-1.5 rounded-lg border border-border/80 bg-bg-primary/70 px-2.5 py-1 text-xs font-medium text-text-primary transition-colors hover:border-border hover:bg-bg-tertiary"
            >
              <FileDiff className="size-3.5 text-text-secondary" />
              <span>Review</span>
            </button>
          </div>

          {filesExpanded && (
            <div
              data-testid="turn-changed-files-list"
              className="border-t border-border/50 px-2 py-1.5"
            >
              {diffSummary.files.map((file) => (
                <button
                  key={file.path}
                  type="button"
                  data-testid="turn-changed-file-row"
                  onClick={() => handleOpenReview(file.path)}
                  className="flex w-full items-center justify-between gap-3 rounded-lg px-2 py-1.5 text-left transition-colors hover:bg-bg-tertiary/70"
                >
                  <div className="flex min-w-0 flex-1 items-center gap-2">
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
                  </div>
                  <span className="shrink-0 font-mono text-[11px]">
                    <span className="text-emerald-600 dark:text-emerald-400">
                      +{file.added}
                    </span>{' '}
                    <span className="text-rose-600 dark:text-rose-400">
                      -{file.removed}
                    </span>
                  </span>
                </button>
              ))}
            </div>
          )}
        </div>
      )}

      {/* 2. Static inline action & relative timestamp row */}
      <div className="flex items-center gap-1 text-text-muted">
        {replyText && (
          <button
            type="button"
            data-testid="turn-copy-btn"
            onClick={handleCopy}
            title={copied ? '已复制' : '复制回复'}
            aria-label={copied ? '已复制' : '复制回复'}
            className="inline-flex size-7 items-center justify-center rounded-md transition-colors hover:bg-bg-tertiary/80 hover:text-text-primary"
          >
            {copied ? (
              <Check className="size-3.5 text-emerald-500" />
            ) : (
              <Copy className="size-3.5" />
            )}
          </button>
        )}

        {chatID && (
          <>
            <button
              type="button"
              data-testid="turn-thumbs-up"
              aria-pressed={rating === 1}
              onClick={() => handleRate(1)}
              title="有帮助 (Thumbs up)"
              aria-label="有帮助"
              className={`inline-flex size-7 items-center justify-center rounded-md transition-colors hover:bg-bg-tertiary/80 ${
                rating === 1
                  ? 'text-emerald-600 dark:text-emerald-400'
                  : 'hover:text-text-primary'
              }`}
            >
              <ThumbsUp className="size-3.5" />
            </button>
            <button
              type="button"
              data-testid="turn-thumbs-down"
              aria-pressed={rating === -1}
              onClick={() => handleRate(-1)}
              title="需改进 (Thumbs down)"
              aria-label="需改进"
              className={`inline-flex size-7 items-center justify-center rounded-md transition-colors hover:bg-bg-tertiary/80 ${
                rating === -1
                  ? 'text-rose-600 dark:text-rose-400'
                  : 'hover:text-text-primary'
              }`}
            >
              <ThumbsDown className="size-3.5" />
            </button>
          </>
        )}

        {relTime && (
          <span
            data-testid="turn-timestamp"
            title={absTime}
            className="ml-1 text-xs text-text-muted/85"
          >
            {relTime}
          </span>
        )}

        {(branchPoint?.rewind_siblings?.length ?? 0) > 1 && onSwitchBranch && (() => {
          const sibs = branchPoint!.rewind_siblings!
          const curIdx = Math.max(0, sibs.findIndex((s) => s.active))
          const prevSib = sibs[(curIdx - 1 + sibs.length) % sibs.length]
          const nextSib = sibs[(curIdx + 1) % sibs.length]
          const splitTurn = branchPoint!.turn_id
          return (
            <TooltipProvider delayDuration={180}>
              <Popover
                open={pickerOpen}
                onOpenChange={(next) => {
                  setPickerOpen(next)
                  if (!next) setRenamingTenantID(null)
                }}
              >
                <div
                  data-testid="turn-branch-stepper"
                  className="ml-1 inline-flex h-5 items-center rounded-md border border-border/60 bg-bg-tertiary/45 px-0.5 font-mono text-[10.5px] tabular-nums text-text-muted"
                >
                  <button
                    type="button"
                    aria-label={isZh ? '上一分支' : 'Previous branch'}
                    onClick={() => prevSib && onSwitchBranch(prevSib.tenant_id)}
                    className="inline-flex size-4 cursor-pointer items-center justify-center rounded hover:bg-bg-tertiary hover:text-text-primary"
                  >
                    <ChevronLeft className="size-3" />
                  </button>
                  <Tooltip>
                    <TooltipTrigger asChild>
                      <PopoverTrigger asChild>
                        <button
                          type="button"
                          data-testid="turn-branch-picker-trigger"
                          aria-label={isZh ? '查看并对比所有回退分支' : 'Inspect all rewind timelines'}
                          className="cursor-pointer rounded px-1 select-none transition-colors hover:bg-bg-tertiary hover:text-text-primary"
                        >
                          {curIdx + 1}/{sibs.length}
                        </button>
                      </PopoverTrigger>
                    </TooltipTrigger>
                    <TooltipContent side="top" sideOffset={6}>
                      {isZh
                        ? `共 ${sibs.length} 条回退时间线 · 点击数字预览差异，‹ › 快速切换`
                        : `${sibs.length} rewind timelines · click index to compare`}
                    </TooltipContent>
                  </Tooltip>
                  <button
                    type="button"
                    aria-label={isZh ? '下一分支' : 'Next branch'}
                    onClick={() => nextSib && onSwitchBranch(nextSib.tenant_id)}
                    className="inline-flex size-4 cursor-pointer items-center justify-center rounded hover:bg-bg-tertiary hover:text-text-primary"
                  >
                    <ChevronRight className="size-3" />
                  </button>
                </div>

                <PopoverContent
                  data-testid="turn-branch-picker-popover"
                  align="start"
                  sideOffset={6}
                  className="w-[340px] p-1.5"
                >
                  <div className="flex items-center justify-between px-2 pt-1 pb-1.5 text-[10.5px] font-medium text-text-muted">
                    <span>{isZh ? `第 #${splitTurn} 轮后的时间线分支` : `Timelines after #${splitTurn}`}</span>
                    <span className="font-mono tabular-nums">{sibs.length}</span>
                  </div>
                  <div className="flex max-h-72 flex-col gap-1 overflow-y-auto">
                    {sibs.map((sib, idx) => {
                      const title = branchDisplayTitle(sib)
                      const reply = branchReplySummary(sib, isZh)
                      const delta = formatBranchTurnDelta(sib.own_turn_count, isZh)
                      const rel = formatBranchRelativeTime(sib.last_active_ns, isZh)
                      const incomplete = (sib.own_turn_count ?? 0) > 0 && sib.has_reply === false
                      const isRenaming = renamingTenantID === sib.tenant_id
                      const commitRename = () => {
                        const nextName = renameDraft.trim()
                        setRenamingTenantID(null)
                        if (onRenameBranch) {
                          void onRenameBranch(sib.tenant_id, nextName)
                        }
                      }
                      return (
                        <div
                          key={`${sib.tenant_id}:${sib.chat_id}`}
                          data-testid={`branch-picker-item-${sib.tenant_id}`}
                          className={`group rounded-lg border px-2.5 py-2 transition-colors ${
                            sib.active
                              ? 'border-accent/40 bg-accent/8'
                              : 'border-transparent hover:border-border/70 hover:bg-bg-tertiary/65'
                          }`}
                        >
                          <div className="flex items-center gap-1.5">
                            <span
                              className={`size-1.5 shrink-0 rounded-full ${
                                sib.active ? 'bg-accent' : 'bg-text-muted/45'
                              }`}
                            />
                            <span className="shrink-0 font-mono text-[10px] tabular-nums text-text-muted">
                              {idx + 1}/{sibs.length}
                            </span>
                            {isRenaming ? (
                              <input
                                type="text"
                                autoFocus
                                value={renameDraft}
                                onChange={(e) => setRenameDraft(e.target.value)}
                                onBlur={commitRename}
                                onKeyDown={(e) => {
                                  if (e.key === 'Enter') commitRename()
                                  if (e.key === 'Escape') setRenamingTenantID(null)
                                }}
                                placeholder={isZh ? '输入分支备注名…' : 'Branch name…'}
                                className="min-w-0 flex-1 rounded border border-border-strong bg-bg-primary px-1.5 py-0.5 text-[11.5px] text-text-primary focus:outline-none"
                              />
                            ) : (
                              <button
                                type="button"
                                disabled={sib.active}
                                onClick={() => {
                                  setPickerOpen(false)
                                  onSwitchBranch(sib.tenant_id)
                                }}
                                className={`min-w-0 flex-1 truncate text-left text-[12px] ${
                                  sib.active
                                    ? 'cursor-default font-medium text-text-primary'
                                    : 'cursor-pointer font-medium text-text-secondary hover:text-text-primary'
                                }`}
                                title={title}
                              >
                                {title}
                              </button>
                            )}
                            <span className="shrink-0 rounded bg-text-primary/[0.06] px-1 py-px font-mono text-[9.5px] tabular-nums text-text-muted">
                              {delta}
                            </span>
                            {incomplete && (
                              <span className="shrink-0 rounded bg-amber-500/15 px-1 py-px text-[9.5px] font-medium text-amber-600 dark:text-amber-400">
                                {isZh ? '未回复' : 'No reply'}
                              </span>
                            )}
                            {rel && (
                              <span className="shrink-0 font-mono text-[9.5px] tabular-nums text-text-muted/75">
                                {rel}
                              </span>
                            )}
                          </div>

                          <div className="mt-1 flex items-center justify-between gap-2 pl-3">
                            <p className="min-w-0 flex-1 truncate text-[11px] text-text-muted/85">
                              {reply || (sib.active ? (isZh ? '当前激活时间线' : 'Active timeline') : '')}
                            </p>
                            {!sib.active && !isRenaming && (
                              <div className="flex shrink-0 items-center gap-0.5 opacity-80 transition-opacity group-hover:opacity-100">
                                {onOpenBranchSnapshot && (
                                  <button
                                    type="button"
                                    data-testid={`branch-picker-split-${sib.tenant_id}`}
                                    title={isZh ? '右侧只读分屏对照' : 'Compare in read-only right split'}
                                    onClick={() => {
                                      setPickerOpen(false)
                                      onOpenBranchSnapshot(sib, splitTurn)
                                    }}
                                    className="inline-flex size-5 cursor-pointer items-center justify-center rounded text-text-muted hover:bg-bg-elevated hover:text-text-primary"
                                  >
                                    <Columns2 className="size-3" />
                                  </button>
                                )}
                                {onRenameBranch && (
                                  <button
                                    type="button"
                                    data-testid={`branch-picker-rename-${sib.tenant_id}`}
                                    title={isZh ? '重命名分支' : 'Rename branch'}
                                    onClick={() => {
                                      setRenameDraft(sib.custom_label || '')
                                      setRenamingTenantID(sib.tenant_id)
                                    }}
                                    className="inline-flex size-5 cursor-pointer items-center justify-center rounded text-text-muted hover:bg-bg-elevated hover:text-text-primary"
                                  >
                                    <Pencil className="size-3" />
                                  </button>
                                )}
                                {onPromoteBranch && (
                                  <button
                                    type="button"
                                    data-testid={`branch-picker-promote-${sib.tenant_id}`}
                                    title={isZh ? '提升为独立会话' : 'Promote to standalone fork'}
                                    onClick={() => {
                                      setPickerOpen(false)
                                      void onPromoteBranch(sib)
                                    }}
                                    className="inline-flex size-5 cursor-pointer items-center justify-center rounded text-text-muted hover:bg-bg-elevated hover:text-text-primary"
                                  >
                                    <ArrowUpRight className="size-3" />
                                  </button>
                                )}
                                {onDeleteBranch && (
                                  <button
                                    type="button"
                                    data-testid={`branch-picker-delete-${sib.tenant_id}`}
                                    title={isZh ? '删除此历史分支' : 'Delete archived branch'}
                                    onClick={() => {
                                      void onDeleteBranch(sib.tenant_id)
                                    }}
                                    className="inline-flex size-5 cursor-pointer items-center justify-center rounded text-text-muted hover:bg-status-error/15 hover:text-status-error"
                                  >
                                    <Trash2 className="size-3" />
                                  </button>
                                )}
                              </div>
                            )}
                          </div>
                        </div>
                      )
                    })}
                  </div>
                </PopoverContent>
              </Popover>
            </TooltipProvider>
          )
        })()}

        {(branchPoint?.forks?.length ?? 0) > 0 && (
          <TooltipProvider delayDuration={180}>
            <Popover open={forksOpen} onOpenChange={setForksOpen}>
              <Tooltip>
                <TooltipTrigger asChild>
                  <PopoverTrigger asChild>
                    <button
                      type="button"
                      data-testid="turn-forks-chip"
                      className="ml-1 inline-flex h-5 cursor-pointer items-center gap-1 rounded-md border border-border/60 bg-bg-tertiary/45 px-1.5 font-mono text-[10.5px] tabular-nums text-text-muted transition-colors hover:border-border-strong hover:text-text-primary"
                    >
                      <GitFork className="size-2.5 text-accent" />
                      <span>{branchPoint!.forks!.length}</span>
                    </button>
                  </PopoverTrigger>
                </TooltipTrigger>
                <TooltipContent side="top" sideOffset={6}>
                  {isZh
                    ? `${branchPoint!.forks!.length} 个由此轮分叉出的独立/旁白会话`
                    : `${branchPoint!.forks!.length} branched sessions from this turn`}
                </TooltipContent>
              </Tooltip>
              <PopoverContent align="start" sideOffset={6} className="w-76 p-1.5">
                <div className="flex max-h-60 flex-col gap-1 overflow-y-auto">
                  {branchPoint!.forks!.map((f) => {
                    const delta = formatBranchTurnDelta(f.own_turn_count, isZh)
                    const subtitle = f.first_user_text?.trim() || branchReplySummary(f, isZh)
                    return (
                      <div
                        key={`${f.channel}:${f.chat_id}`}
                        className="group rounded-lg px-2 py-1.5 text-xs hover:bg-bg-tertiary/75"
                      >
                        <div className="flex items-center gap-1.5">
                          <span className="shrink-0 font-mono text-[10px] text-accent">
                            {f.visibility === 'side' ? '?' : '○'}
                          </span>
                          <button
                            type="button"
                            onClick={() => {
                              setForksOpen(false)
                              onOpenFork?.(f, false)
                            }}
                            className="min-w-0 flex-1 cursor-pointer truncate text-left font-medium text-text-secondary hover:text-text-primary"
                          >
                            {f.label || branchDisplayTitle(f)}
                          </button>
                          <span className="shrink-0 rounded bg-text-primary/[0.06] px-1 py-px font-mono text-[9.5px] tabular-nums text-text-muted">
                            {delta}
                          </span>
                          {f.visibility !== 'rewind_archived' && (
                            <button
                              type="button"
                              title={isZh ? '右侧分屏对照' : 'Open in right split'}
                              onClick={() => {
                                setForksOpen(false)
                                onOpenFork?.(f, true)
                              }}
                              className="inline-flex size-5 shrink-0 cursor-pointer items-center justify-center rounded text-text-muted opacity-70 hover:bg-bg-elevated hover:text-text-primary group-hover:opacity-100"
                            >
                              <Columns2 className="size-3" />
                            </button>
                          )}
                        </div>
                        {subtitle && (
                          <p className="mt-0.5 truncate pl-4 text-[10.5px] text-text-muted/80">
                            {subtitle}
                          </p>
                        )}
                      </div>
                    )
                  })}
                </div>
              </PopoverContent>
            </Popover>
          </TooltipProvider>
        )}
      </div>
    </div>
  )
})
