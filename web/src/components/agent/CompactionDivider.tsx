/**
 * CompactionDivider — turn 内部的「因果冷冻折叠」胶囊分隔器。
 *
 * 将上下文压缩点视觉化为带有因果坐标、正文规模与 24h 时间戳的精密遥测胶囊：
 * - Hover / Focus 时触发零点击 X-Ray 首行透视预览；
 * - Click 展开 Memory Crystal 抽屉，以完整 Markdown + 一键复制呈现摘要全文。
 */
import { memo, useEffect, useMemo, useRef, useState } from 'react'
import { Archive, Check, ChevronDown, Copy, Sparkles } from 'lucide-react'

import { MarkdownRenderer } from '@/components/agent/MarkdownRenderer'
import { cn } from '@/lib/utils'
import { useI18n } from '@/providers/i18n'
import type { WebCompaction } from '@/types/shared'

/** 把 "[Compacted context]\n\n<summary>" 拆成标题 + 正文。 */
function splitMarker(content: string | undefined): { title: string; body: string } {
  const c = content ?? ''
  const trimmed = c.trimStart()
  const firstLineEnd = trimmed.indexOf('\n')
  const title = firstLineEnd === -1 ? trimmed : trimmed.slice(0, firstLineEnd).trim()
  const body = firstLineEnd === -1 ? '' : trimmed.slice(firstLineEnd + 1).trim()
  return { title: title || '[Compacted context]', body }
}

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

function firstMeaningfulLine(body: string): string {
  for (const rawLine of body.split('\n')) {
    const cleaned = rawLine.trim().replace(/^[#>*\-\s`]+/, '').trim()
    if (cleaned.length > 0) return cleaned
  }
  return ''
}

function formatDensity(chars: number): string {
  if (chars <= 0) return ''
  if (chars >= 1000) return `Σ ${(chars / 1000).toFixed(1)}k`
  return `Σ ${chars}c`
}

export function CompactionDivider({ compaction }: { compaction: WebCompaction }) {
  const { t } = useI18n()
  const [open, setOpen] = useState(false)
  const [peeking, setPeeking] = useState(false)
  const [copied, setCopied] = useState(false)
  const copyTimerRef = useRef<number | null>(null)
  const { body } = splitMarker(compaction.content)

  const coordBadge =
    compaction.afterIteration > 0 ? `ITER #${compaction.afterIteration}` : 'TURN HEAD'
  const densityBadge = useMemo(() => formatDensity(body.length), [body.length])
  const timeBadge = useMemo(() => formatCompactTime(compaction.timestamp), [compaction.timestamp])
  const xrayLine = useMemo(() => (body ? firstMeaningfulLine(body) : ''), [body])

  useEffect(() => {
    return () => {
      if (copyTimerRef.current !== null) {
        window.clearTimeout(copyTimerRef.current)
      }
    }
  }, [])

  const handleCopy = () => {
    if (!body || typeof navigator === 'undefined' || !navigator.clipboard) return
    void navigator.clipboard.writeText(body)
    setCopied(true)
    if (copyTimerRef.current !== null) window.clearTimeout(copyTimerRef.current)
    copyTimerRef.current = window.setTimeout(() => {
      copyTimerRef.current = null
      setCopied(false)
    }, 1500)
  }

  return (
    <div className="flex flex-col gap-1.5 py-1.5" data-testid="compaction-divider">
      <div className="flex items-center gap-2">
        <span className="h-px flex-1 bg-gradient-to-r from-transparent via-border to-accent/35" />
        <button
          type="button"
          onClick={() => setOpen((v) => !v)}
          onMouseEnter={() => setPeeking(true)}
          onMouseLeave={() => setPeeking(false)}
          onFocus={() => setPeeking(true)}
          onBlur={() => setPeeking(false)}
          aria-expanded={open}
          className={cn(
            'group flex shrink-0 items-center gap-1.5 rounded-full border border-dashed px-2.5 py-0.5 text-[11px] backdrop-blur-md transition-all',
            open
              ? 'border-accent/60 bg-accent/10 text-text-primary shadow-[0_0_0_1px_color-mix(in_srgb,var(--accent)_22%,transparent)]'
              : 'border-border/80 bg-bg-secondary/85 text-text-muted hover:border-accent/45 hover:bg-bg-elevated/90 hover:text-text-secondary hover:shadow-[0_0_0_1px_color-mix(in_srgb,var(--accent)_14%,transparent)]',
          )}
        >
          <Archive className="size-3 text-accent/80" />
          <span className="font-medium">{t('agent.compacted')}</span>
          <span className="rounded bg-bg-tertiary/90 px-1.5 py-px font-mono text-[9.5px] tracking-tight text-accent">
            {coordBadge}
          </span>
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
        <span className="h-px flex-1 bg-gradient-to-l from-transparent via-border to-accent/35" />
      </div>

      {!open && peeking && xrayLine && (
        <div
          data-testid="compaction-xray-preview"
          className="mx-auto flex max-w-[92%] items-center gap-2 rounded-lg border border-accent/25 bg-bg-elevated/95 px-2.5 py-1 text-[11px] text-text-secondary shadow-sm backdrop-blur-md"
        >
          <span className="inline-flex shrink-0 items-center gap-1 rounded bg-accent/12 px-1.5 py-px font-mono text-[9px] font-semibold tracking-wider text-accent">
            <Sparkles className="size-2.5" />
            X-RAY
          </span>
          <span className="min-w-0 flex-1 line-clamp-1 font-mono text-[10.5px]">{xrayLine}</span>
        </div>
      )}

      {open && body && (
        <div className="overflow-hidden rounded-xl border border-accent/30 bg-bg-secondary/90 shadow-sm backdrop-blur-md">
          <div className="flex items-center justify-between border-b border-border/70 bg-bg-tertiary/45 px-3 py-1.5 text-[10px]">
            <span className="flex items-center gap-1.5 font-mono uppercase tracking-wider text-accent">
              <Sparkles className="size-3" />
              CAUSAL ANCHOR ·{' '}
              {compaction.afterIteration > 0
                ? `AFTER ITER #${compaction.afterIteration}`
                : 'TURN HEAD'}
            </span>
            <button
              type="button"
              onClick={handleCopy}
              className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 font-mono text-[10px] text-text-muted transition-colors hover:bg-bg-secondary hover:text-text-primary"
            >
              {copied ? <Check className="size-3 text-emerald-500" /> : <Copy className="size-3" />}
              <span>{copied ? 'Copied' : 'Copy'}</span>
            </button>
          </div>
          <div className="max-h-[40vh] overflow-y-auto overscroll-contain p-3 text-xs text-text-secondary">
            <MarkdownRenderer content={body} noDebounce />
          </div>
        </div>
      )}
    </div>
  )
}

export const MemoCompactionDivider = memo(CompactionDivider)
