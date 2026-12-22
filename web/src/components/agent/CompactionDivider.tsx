/**
 * CompactionDivider — turn 内部的「因果交接」胶囊分隔器。
 *
 * 将上下文压缩点视觉化为带有因果坐标、Handoff 状态遥测、正文规模与 24h 时间戳的精密胶囊：
 * - 点击展开结构化 Handoff 检查点卡片（支持 Structured / Raw Markdown 切换、一键复制与全屏阅读器）。
 * - 兼容旧版 `[Compacted context]` 摘要与新版 Compaction v3 `# Session Handoff` 文档。
 */
import { memo, useMemo, useState } from 'react'
import { Archive, ChevronDown, FileText, Maximize2 } from 'lucide-react'

import {
  HandoffDocumentView,
  HandoffReaderModal,
} from '@/components/agent/HandoffDocumentView'
import { parseHandoffDocument } from '@/components/agent/handoffParser'
import { cn } from '@/lib/utils'
import { useI18n } from '@/providers/i18n'
import type { WebCompaction } from '@/types/shared'

function formatCompactTime(ts?: string): string {
  if (!ts) return ''
  const d = new Date(ts)
  if (Number.isNaN(d.getTime())) return ''
  return d.toLocaleTimeString('zh-CN', {
    hour12: false,
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  })
}

function formatDensity(chars: number): string {
  if (chars <= 0) return ''
  if (chars >= 1000) return `Σ ${(chars / 1000).toFixed(1)}k`
  return `Σ ${chars}c`
}

export function CompactionDivider({ compaction }: { compaction: WebCompaction }) {
  const { t } = useI18n()
  const [open, setOpen] = useState(false)
  const [modalOpen, setModalOpen] = useState(false)

  const doc = useMemo(() => parseHandoffDocument(compaction.content), [compaction.content])
  const body = doc.rawBody

  const coordBadge =
    compaction.afterIteration > 0 ? `ITER #${compaction.afterIteration}` : 'TURN HEAD'
  const anchorLabel =
    compaction.afterIteration > 0
      ? `AFTER ITER #${compaction.afterIteration}`
      : 'TURN HEAD'
  const densityBadge = useMemo(() => formatDensity(body.length), [body.length])
  const timeBadge = useMemo(() => formatCompactTime(compaction.timestamp), [compaction.timestamp])

  return (
    <div className="flex flex-col gap-1.5 py-1.5" data-testid="compaction-divider">
      <div className="flex items-center gap-2">
        <span className="h-px flex-1 bg-gradient-to-r from-transparent via-border to-accent/35" />
        <div className="flex shrink-0 items-center gap-1">
          <button
            type="button"
            onClick={() => setOpen((v) => !v)}
            aria-expanded={open}
            className={cn(
              'group flex shrink-0 items-center gap-1.5 rounded-full border border-dashed px-2.5 py-0.5 text-[11px] backdrop-blur-md transition-all',
              open
                ? 'border-accent/60 bg-accent/10 text-text-primary shadow-[0_0_0_1px_color-mix(in_srgb,var(--accent)_22%,transparent)]'
                : 'border-border/80 bg-bg-secondary/85 text-text-muted hover:border-accent/45 hover:bg-bg-elevated/90 hover:text-text-secondary hover:shadow-[0_0_0_1px_color-mix(in_srgb,var(--accent)_14%,transparent)]',
            )}
          >
            {doc.isHandoff ? (
              <FileText className="size-3 text-accent" />
            ) : (
              <Archive className="size-3 text-accent/80" />
            )}
            <span className="font-medium">{t('agent.compacted')}</span>
            {doc.isHandoff && (
              <span className="rounded-full border border-accent/30 bg-accent/10 px-1.5 py-px font-mono text-[9px] font-semibold uppercase tracking-wider text-accent">
                Handoff
              </span>
            )}
            <span className="rounded bg-bg-tertiary/90 px-1.5 py-px font-mono text-[9.5px] tracking-tight text-accent">
              {coordBadge}
            </span>
            {doc.isHandoff && doc.stats.verified > 0 && (
              <span className="hidden font-mono text-[9.5px] text-emerald-600 dark:text-emerald-400 sm:inline">
                ✓{doc.stats.verified}
              </span>
            )}
            {doc.isHandoff && doc.stats.blocked > 0 && (
              <span className="hidden font-mono text-[9.5px] text-rose-600 dark:text-rose-400 sm:inline">
                ✕{doc.stats.blocked}
              </span>
            )}
            {densityBadge && (
              <span className="hidden font-mono text-[9.5px] text-text-muted sm:inline">
                {densityBadge}
              </span>
            )}
            {timeBadge && (
              <span className="hidden font-mono text-[9.5px] tabular-nums text-text-muted md:inline">
                {timeBadge}
              </span>
            )}
            {body && (
              <ChevronDown className={cn('size-3 transition-transform', open && 'rotate-180')} />
            )}
          </button>

          {doc.isHandoff && body && (
            <button
              type="button"
              onClick={() => setModalOpen(true)}
              title="Open full Handoff document"
              aria-label="Open full Handoff document"
              data-testid="compaction-quick-modal-btn"
              className="inline-flex size-6 items-center justify-center rounded-full border border-border/70 bg-bg-secondary/85 text-text-muted transition-colors hover:border-accent/50 hover:text-accent"
            >
              <Maximize2 className="size-3" />
            </button>
          )}
        </div>
        <span className="h-px flex-1 bg-gradient-to-l from-transparent via-border to-accent/35" />
      </div>

      {open && body && (
        <HandoffDocumentView
          doc={doc}
          anchorLabel={anchorLabel}
          timeLabel={timeBadge}
          onOpenModal={() => setModalOpen(true)}
        />
      )}

      {body && (
        <HandoffReaderModal
          open={modalOpen}
          doc={doc}
          anchorLabel={anchorLabel}
          timeLabel={timeBadge}
          onClose={() => setModalOpen(false)}
        />
      )}
    </div>
  )
}

export const MemoCompactionDivider = memo(CompactionDivider)
