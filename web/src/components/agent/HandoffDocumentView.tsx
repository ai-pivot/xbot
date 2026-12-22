/**
 * HandoffDocumentView — flagship structured & raw Markdown reader for
 * Compaction v3 `# Session Handoff` checkpoints (and legacy summaries).
 *
 * Used both inline inside `CompactionDivider` and inside its full-screen
 * reader modal so users can inspect every handoff section, epistemic status
 * tag, modified/read/searched file ledger, host-verified live runtime state,
 * and offload recall handle effortlessly.
 */
import { useEffect, useRef, useState } from 'react'
import { createPortal } from 'react-dom'
import {
  AlertTriangle,
  ArrowRightCircle,
  Check,
  CheckCircle2,
  Circle,
  Clock,
  Code2,
  Copy,
  FileCode2,
  FilePenLine,
  FileText,
  FolderOpen,
  LayoutList,
  ListChecks,
  Maximize2,
  OctagonAlert,
  PauseCircle,
  Scale,
  Search,
  ShieldCheck,
  Sparkles,
  Target,
  X,
  type LucideIcon,
} from 'lucide-react'

import { MarkdownRenderer } from '@/components/agent/MarkdownRenderer'
import {
  type HandoffItemTag,
  type HandoffSection,
  type HandoffSectionKind,
  type ParsedHandoff,
} from '@/components/agent/handoffParser'
import { cn } from '@/lib/utils'

interface SectionVisual {
  icon: LucideIcon
  label: string
  accentText: string
  accentBorder: string
  accentBg: string
}

const SECTION_VISUALS: Record<HandoffSectionKind, SectionVisual> = {
  goal: {
    icon: Target,
    label: 'Goal & Requests',
    accentText: 'text-accent',
    accentBorder: 'border-accent/30',
    accentBg: 'bg-accent/8',
  },
  constraints: {
    icon: Scale,
    label: 'Constraints & Decisions',
    accentText: 'text-amber-600 dark:text-amber-400',
    accentBorder: 'border-amber-500/25',
    accentBg: 'bg-amber-500/8',
  },
  progress: {
    icon: ListChecks,
    label: 'Progress & Status',
    accentText: 'text-emerald-600 dark:text-emerald-400',
    accentBorder: 'border-emerald-500/25',
    accentBg: 'bg-emerald-500/8',
  },
  files: {
    icon: FileCode2,
    label: 'Files & Codebase Context',
    accentText: 'text-sky-600 dark:text-sky-400',
    accentBorder: 'border-sky-500/25',
    accentBg: 'bg-sky-500/8',
  },
  next: {
    icon: ArrowRightCircle,
    label: 'Next Actions',
    accentText: 'text-violet-600 dark:text-violet-400',
    accentBorder: 'border-violet-500/25',
    accentBg: 'bg-violet-500/8',
  },
  runtime: {
    icon: ShieldCheck,
    label: 'Live Runtime State (Host-Verified)',
    accentText: 'text-teal-600 dark:text-teal-400',
    accentBorder: 'border-teal-500/30',
    accentBg: 'bg-teal-500/8',
  },
  other: {
    icon: FileText,
    label: 'Details',
    accentText: 'text-text-secondary',
    accentBorder: 'border-border/70',
    accentBg: 'bg-bg-tertiary/50',
  },
}

interface TagBadgeStyle {
  label: string
  icon: LucideIcon
  className: string
}

const TAG_BADGES: Record<Exclude<HandoffItemTag, ''>, TagBadgeStyle> = {
  'done/verified': {
    label: 'verified',
    icon: CheckCircle2,
    className:
      'border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300',
  },
  'done/unverified': {
    label: 'unverified',
    icon: AlertTriangle,
    className:
      'border-amber-500/35 bg-amber-500/10 text-amber-700 dark:text-amber-300',
  },
  'in-progress': {
    label: 'in-progress',
    icon: Clock,
    className: 'border-accent/35 bg-accent/10 text-accent',
  },
  blocked: {
    label: 'blocked',
    icon: OctagonAlert,
    className: 'border-rose-500/35 bg-rose-500/10 text-rose-700 dark:text-rose-300',
  },
  paused: {
    label: 'paused',
    icon: PauseCircle,
    className: 'border-border bg-bg-tertiary text-text-muted',
  },
  pending: {
    label: 'pending',
    icon: Circle,
    className: 'border-border bg-bg-tertiary/70 text-text-muted',
  },
  modified: {
    label: 'modified',
    icon: FilePenLine,
    className:
      'border-amber-500/30 bg-amber-500/10 text-amber-700 dark:text-amber-300',
  },
  read: {
    label: 'read',
    icon: FileText,
    className: 'border-sky-500/30 bg-sky-500/10 text-sky-700 dark:text-sky-300',
  },
  searched: {
    label: 'searched',
    icon: Search,
    className:
      'border-violet-500/30 bg-violet-500/10 text-violet-700 dark:text-violet-300',
  },
}

function SectionCard({
  section,
  compact,
}: {
  section: HandoffSection
  compact: boolean
}) {
  const visual = SECTION_VISUALS[section.kind]
  const Icon = visual.icon
  const isEmpty = section.items.length === 0 && !section.body

  return (
    <section
      id={`handoff-sec-${section.id}`}
      data-testid={`handoff-section-${section.kind}`}
      className={cn(
        'overflow-hidden rounded-lg border bg-bg-primary/60',
        visual.accentBorder,
      )}
    >
      <div
        className={cn(
          'flex items-center justify-between gap-2 border-b border-border/50 px-3 py-1.5',
          visual.accentBg,
        )}
      >
        <div className="flex min-w-0 items-center gap-1.5">
          <Icon className={cn('size-3.5 shrink-0', visual.accentText)} />
          <h4 className="truncate text-[11.5px] font-semibold tracking-tight text-text-primary">
            {section.heading}
          </h4>
          {section.kind === 'runtime' && (
            <span className="shrink-0 rounded-full border border-teal-500/30 bg-teal-500/10 px-1.5 py-px font-mono text-[9px] font-medium uppercase tracking-wider text-teal-700 dark:text-teal-300">
              Host-Verified
            </span>
          )}
        </div>
        {section.items.length > 0 && (
          <span className="shrink-0 font-mono text-[10px] tabular-nums text-text-muted">
            {section.items.length}
          </span>
        )}
      </div>

      <div className={cn('px-3 py-2', compact ? 'text-xs' : 'text-[13px]')}>
        {isEmpty ? (
          <span className="font-mono text-[11px] italic text-text-muted">(none)</span>
        ) : section.items.length > 0 ? (
          <ul className="flex flex-col gap-1.5">
            {section.items.map((item, idx) => {
              const badge = item.tag ? TAG_BADGES[item.tag] : null
              const BadgeIcon = badge?.icon
              return (
                <li
                  key={`${section.id}-${idx}`}
                  className={cn(
                    'flex items-start gap-2 leading-relaxed text-text-secondary',
                    item.indent === 1 && 'pl-4',
                    item.indent >= 2 && 'pl-8',
                  )}
                >
                  {badge && BadgeIcon ? (
                    <span
                      className={cn(
                        'mt-0.5 inline-flex shrink-0 items-center gap-1 rounded border px-1.5 py-px font-mono text-[9.5px] font-medium leading-tight',
                        badge.className,
                      )}
                    >
                      <BadgeIcon className="size-2.5" />
                      {badge.label}
                    </span>
                  ) : (
                    <span className="mt-2 size-1 shrink-0 rounded-full bg-text-muted/60" />
                  )}
                  <div className="min-w-0 flex-1 break-words [&_p]:my-0">
                    <MarkdownRenderer content={item.text} noDebounce />
                  </div>
                </li>
              )
            })}
          </ul>
        ) : (
          <div className="text-text-secondary">
            <MarkdownRenderer content={section.body} noDebounce />
          </div>
        )}
      </div>
    </section>
  )
}

function TelemetryRibbon({ doc }: { doc: ParsedHandoff }) {
  const { stats } = doc
  const pills: { key: string; label: string; className: string }[] = []
  if (stats.verified > 0) {
    pills.push({
      key: 'verified',
      label: `✓ ${stats.verified} verified`,
      className:
        'border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300',
    })
  }
  if (stats.inProgress > 0) {
    pills.push({
      key: 'inProgress',
      label: `● ${stats.inProgress} in-progress`,
      className: 'border-accent/30 bg-accent/10 text-accent',
    })
  }
  if (stats.unverified > 0) {
    pills.push({
      key: 'unverified',
      label: `▲ ${stats.unverified} unverified`,
      className:
        'border-amber-500/30 bg-amber-500/10 text-amber-700 dark:text-amber-300',
    })
  }
  if (stats.blocked > 0) {
    pills.push({
      key: 'blocked',
      label: `✕ ${stats.blocked} blocked`,
      className: 'border-rose-500/30 bg-rose-500/10 text-rose-700 dark:text-rose-300',
    })
  }
  if (stats.modified > 0) {
    pills.push({
      key: 'modified',
      label: `✎ ${stats.modified} modified`,
      className:
        'border-sky-500/30 bg-sky-500/10 text-sky-700 dark:text-sky-300',
    })
  }
  if (stats.offloads > 0) {
    pills.push({
      key: 'offloads',
      label: `📂 ${stats.offloads} offload${stats.offloads > 1 ? 's' : ''}`,
      className:
        'border-violet-500/30 bg-violet-500/10 text-violet-700 dark:text-violet-300',
    })
  }

  if (pills.length === 0 && !doc.filePath) return null

  return (
    <div className="flex flex-wrap items-center gap-1.5 border-b border-border/60 bg-bg-primary/40 px-3 py-1.5">
      {doc.filePath && <FilePathChip filePath={doc.filePath} fileName={doc.fileName} />}
      {pills.map((p) => (
        <span
          key={p.key}
          className={cn(
            'inline-flex items-center rounded-full border px-2 py-px font-mono text-[10px] font-medium',
            p.className,
          )}
        >
          {p.label}
        </span>
      ))}
    </div>
  )
}

function FilePathChip({ filePath, fileName }: { filePath: string; fileName: string }) {
  const [copiedPath, setCopiedPath] = useState(false)

  const handleCopyPath = () => {
    if (typeof navigator === 'undefined' || !navigator.clipboard) return
    void navigator.clipboard.writeText(filePath)
    setCopiedPath(true)
    window.setTimeout(() => setCopiedPath(false), 1400)
  }

  return (
    <button
      type="button"
      onClick={handleCopyPath}
      title={filePath}
      data-testid="handoff-filepath-chip"
      className="inline-flex max-w-full items-center gap-1 rounded-full border border-border/80 bg-bg-secondary px-2 py-px font-mono text-[10px] text-text-secondary transition-colors hover:border-accent/50 hover:text-text-primary"
    >
      <FolderOpen className="size-3 shrink-0 text-accent/80" />
      <span className="truncate max-w-[220px]">{fileName}</span>
      {copiedPath ? (
        <Check className="size-2.5 shrink-0 text-emerald-500" />
      ) : (
        <Copy className="size-2.5 shrink-0 opacity-60" />
      )}
    </button>
  )
}

export interface HandoffDocumentViewProps {
  doc: ParsedHandoff
  anchorLabel: string
  timeLabel?: string
  /** Whether rendered inside the full-screen modal reader. */
  modal?: boolean
  onOpenModal?: () => void
  onCloseModal?: () => void
}

export function HandoffDocumentView({
  doc,
  anchorLabel,
  timeLabel,
  modal = false,
  onOpenModal,
  onCloseModal,
}: HandoffDocumentViewProps) {
  const [viewMode, setViewMode] = useState<'structured' | 'raw'>(
    doc.isHandoff ? 'structured' : 'raw',
  )
  const [copied, setCopied] = useState(false)

  const handleCopy = () => {
    if (!doc.rawBody || typeof navigator === 'undefined' || !navigator.clipboard) return
    void navigator.clipboard.writeText(doc.rawBody)
    setCopied(true)
    window.setTimeout(() => setCopied(false), 1500)
  }

  return (
    <div
      className={cn(
        'flex flex-col overflow-hidden border bg-bg-secondary/95 shadow-sm backdrop-blur-md',
        modal
          ? 'h-[min(86vh,860px)] w-[min(92vw,920px)] rounded-2xl border-accent/35 shadow-2xl'
          : 'rounded-xl border-accent/30',
      )}
      data-testid={modal ? 'handoff-modal-card' : 'handoff-inline-card'}
    >
      {/* Top Toolbar */}
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border/70 bg-bg-tertiary/55 px-3 py-2 text-[10.5px]">
        <div className="flex min-w-0 items-center gap-2">
          <span className="flex items-center gap-1.5 font-mono font-semibold uppercase tracking-wider text-accent">
            {doc.isHandoff ? (
              <FileText className="size-3.5" />
            ) : (
              <Sparkles className="size-3.5" />
            )}
            {doc.isHandoff ? 'SESSION HANDOFF' : 'CAUSAL ANCHOR'} ·{' '}
          </span>
          <span className="rounded bg-bg-secondary/90 px-1.5 py-px font-mono text-[9.5px] text-text-secondary">
            {anchorLabel}
          </span>
          {timeLabel && (
            <span className="hidden font-mono text-[9.5px] tabular-nums text-text-muted sm:inline">
              {timeLabel}
            </span>
          )}
        </div>

        <div className="flex items-center gap-1.5">
          {doc.isHandoff && (
            <div
              className="inline-flex items-center rounded-md border border-border/70 bg-bg-secondary/90 p-0.5"
              role="tablist"
              aria-label="Handoff view mode"
            >
              <button
                type="button"
                role="tab"
                aria-selected={viewMode === 'structured'}
                onClick={() => setViewMode('structured')}
                className={cn(
                  'inline-flex items-center gap-1 rounded px-1.5 py-0.5 font-mono text-[10px] transition-colors',
                  viewMode === 'structured'
                    ? 'bg-accent/15 font-medium text-accent'
                    : 'text-text-muted hover:text-text-primary',
                )}
              >
                <LayoutList className="size-3" />
                <span>Structured</span>
              </button>
              <button
                type="button"
                role="tab"
                aria-selected={viewMode === 'raw'}
                onClick={() => setViewMode('raw')}
                className={cn(
                  'inline-flex items-center gap-1 rounded px-1.5 py-0.5 font-mono text-[10px] transition-colors',
                  viewMode === 'raw'
                    ? 'bg-accent/15 font-medium text-accent'
                    : 'text-text-muted hover:text-text-primary',
                )}
              >
                <Code2 className="size-3" />
                <span>Markdown</span>
              </button>
            </div>
          )}

          <button
            type="button"
            onClick={handleCopy}
            className="inline-flex items-center gap-1 rounded-md border border-transparent px-1.5 py-1 font-mono text-[10px] text-text-muted transition-colors hover:border-border/60 hover:bg-bg-secondary hover:text-text-primary"
          >
            {copied ? (
              <Check className="size-3 text-emerald-500" />
            ) : (
              <Copy className="size-3" />
            )}
            <span>{copied ? 'Copied' : 'Copy'}</span>
          </button>

          {!modal && onOpenModal && (
            <button
              type="button"
              onClick={onOpenModal}
              title="Open full Handoff reader"
              aria-label="Open full Handoff reader"
              data-testid="handoff-expand-modal-btn"
              className="inline-flex items-center gap-1 rounded-md border border-border/60 bg-bg-secondary/80 px-1.5 py-1 font-mono text-[10px] text-text-secondary transition-colors hover:border-accent/50 hover:text-accent"
            >
              <Maximize2 className="size-3" />
              <span className="hidden sm:inline">Full view</span>
            </button>
          )}

          {modal && onCloseModal && (
            <button
              type="button"
              onClick={onCloseModal}
              aria-label="Close handoff reader"
              className="inline-flex size-6 items-center justify-center rounded-md text-text-muted transition-colors hover:bg-bg-secondary hover:text-text-primary"
            >
              <X className="size-4" />
            </button>
          )}
        </div>
      </div>

      {/* Telemetry & File Path Ribbon */}
      {doc.isHandoff && <TelemetryRibbon doc={doc} />}

      {/* Section Quick-Jump Bar in Modal Structured View */}
      {modal && doc.isHandoff && viewMode === 'structured' && doc.sections.length > 1 && (
        <div className="flex flex-wrap items-center gap-1 border-b border-border/50 bg-bg-tertiary/25 px-3 py-1.5">
          {doc.sections.map((sec) => {
            const v = SECTION_VISUALS[sec.kind]
            return (
              <a
                key={sec.id}
                href={`#handoff-sec-${sec.id}`}
                className="inline-flex items-center gap-1 rounded-md px-2 py-0.5 text-[10.5px] text-text-muted transition-colors hover:bg-bg-secondary hover:text-text-primary"
              >
                <span className={cn('size-1.5 rounded-full bg-current', v.accentText)} />
                <span>{sec.heading}</span>
              </a>
            )
          })}
        </div>
      )}

      {/* Main Scrollable Body */}
      <div
        className={cn(
          'overflow-y-auto overscroll-contain p-3',
          modal ? 'flex-1' : 'max-h-[46vh]',
        )}
      >
        {doc.isHandoff && viewMode === 'structured' ? (
          <div className="flex flex-col gap-2.5">
            {doc.sections.map((sec) => (
              <SectionCard key={sec.id} section={sec} compact={!modal} />
            ))}
          </div>
        ) : (
          <div className="text-xs text-text-secondary">
            <MarkdownRenderer content={doc.rawBody} noDebounce />
          </div>
        )}
      </div>
    </div>
  )
}

export function HandoffReaderModal({
  open,
  doc,
  anchorLabel,
  timeLabel,
  onClose,
}: {
  open: boolean
  doc: ParsedHandoff
  anchorLabel: string
  timeLabel?: string
  onClose: () => void
}) {
  const dialogRef = useRef<HTMLDivElement | null>(null)

  useEffect(() => {
    if (open) {
      dialogRef.current?.focus()
    }
  }, [open])

  if (!open || typeof document === 'undefined') return null

  return createPortal(
    <div
      ref={dialogRef}
      tabIndex={-1}
      role="dialog"
      aria-modal="true"
      aria-label="Session Handoff Document"
      className="fixed inset-0 z-[90] flex items-center justify-center bg-black/55 p-4 backdrop-blur-sm focus:outline-none"
      onKeyDown={(e) => {
        if (e.key === 'Escape') {
          e.stopPropagation()
          onClose()
        }
      }}
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose()
      }}
    >
      <HandoffDocumentView
        doc={doc}
        anchorLabel={anchorLabel}
        timeLabel={timeLabel}
        modal
        onCloseModal={onClose}
      />
    </div>,
    document.body,
  )
}
