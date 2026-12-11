/**
 * TelemetryRadarPopover — 实时遥测与因果时间线探针浮层。
 *
 * 从 ContextRing 点击展开，集中呈现三个原本不可见的底层不变量：
 *   1. Context Saturation（精确 token 饱和度与余量条）
 *   2. SSE Stream Continuity（Server Epoch 指纹与 Last Seq 断点游标）
 *   3. Causal Spine（/api/timeline 权威单调 #seq 块列表与详情下钻）
 */
import { useEffect, useMemo, useState } from 'react'
import { Activity, ChevronRight, Layers, Lock, RefreshCw } from 'lucide-react'

import {
  fetchTimeline,
  fetchTimelineDetail,
  type TimelineBlock,
} from '@/components/agent/api'
import { CONTEXT_SEGMENTS, formatTokensAsK } from '@/components/agent/ContextRing'
import { cn } from '@/lib/utils'
import { getLastSeq, getServerEpoch, sessionCacheKey } from '@/lib/webCache'
import type { ContextBreakdown } from '@/types/shared'

interface TelemetryRadarPopoverProps {
  channel: string
  chatID: string
  open: boolean
  available: boolean
  promptTokens: number
  maxContext: number
  usagePercent: number | null
  breakdown?: ContextBreakdown | null
  updatedAt?: number | null
  onRefreshContext?: () => void
}

function summarizeTimelineBlock(block: TimelineBlock): string {
  try {
    const parsed = JSON.parse(block.summary_json) as Record<string, unknown>
    for (const key of ['content', 'summary', 'text', 'reasoning', 'tool_name']) {
      const val = parsed[key]
      if (typeof val === 'string' && val.trim() !== '') {
        return val.trim().replace(/\s+/g, ' ').slice(0, 96)
      }
    }
  } catch {
    /* fallback to raw summary text */
  }
  return block.summary_json.slice(0, 96) || block.block_kind
}

function blockKindStyle(kind: string): { label: string; cls: string } {
  switch (kind) {
    case 'user_msg':
      return { label: 'USER', cls: 'bg-sky-500/15 text-sky-400 border-sky-500/30' }
    case 'assistant_iter':
      return { label: 'ITER', cls: 'bg-accent/15 text-accent border-accent/30' }
    case 'assistant_reply':
      return { label: 'REPLY', cls: 'bg-emerald-500/15 text-emerald-400 border-emerald-500/30' }
    case 'compaction':
      return { label: 'COMPACT', cls: 'bg-amber-500/15 text-amber-400 border-amber-500/30' }
    case 'command':
      return { label: 'CMD', cls: 'bg-violet-500/15 text-violet-400 border-violet-500/30' }
    default:
      return { label: kind.toUpperCase(), cls: 'bg-bg-tertiary text-text-muted border-border' }
  }
}

export function TelemetryRadarPopover({
  channel,
  chatID,
  open,
  available,
  promptTokens,
  maxContext,
  usagePercent,
  breakdown,
  updatedAt,
  onRefreshContext,
}: TelemetryRadarPopoverProps) {
  const [blocks, setBlocks] = useState<TimelineBlock[]>([])
  const [headSeq, setHeadSeq] = useState(0)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [selectedSeq, setSelectedSeq] = useState<number | null>(null)
  const [detailBlock, setDetailBlock] = useState<TimelineBlock | null>(null)
  const [detailLoading, setDetailLoading] = useState(false)
  const [refreshTick, setRefreshTick] = useState(0)

  const cacheKey = sessionCacheKey(channel, chatID)
  const cachedEpoch = open ? getServerEpoch(cacheKey) : ''
  const [liveEpoch, setLiveEpoch] = useState('')
  const lastSeq = open ? getLastSeq(cacheKey) : 0
  const epochDisplay = (liveEpoch || cachedEpoch) ? (liveEpoch || cachedEpoch).slice(0, 8) : 'SYNCING'

  useEffect(() => {
    if (!open || !chatID) return
    let cancelled = false
    setLoading(true)
    setError(null)
    void fetchTimeline(channel, chatID, { limit: 8 })
      .then((res) => {
        if (cancelled) return
        setBlocks(res.blocks)
        setHeadSeq(res.head_seq)
        if (res.server_epoch) setLiveEpoch(res.server_epoch)
      })
      .catch((e: unknown) => {
        if (cancelled) return
        setError(e instanceof Error ? e.message : 'Telemetry fetch failed')
      })
      .finally(() => {
        if (!cancelled) setLoading(false)
      })
    return () => {
      cancelled = true
    }
  }, [open, channel, chatID, refreshTick])

  const handleInspectSeq = (seq: number) => {
    if (selectedSeq === seq) {
      setSelectedSeq(null)
      setDetailBlock(null)
      return
    }
    setSelectedSeq(seq)
    setDetailLoading(true)
    void fetchTimelineDetail(channel, chatID, seq)
      .then((res) => {
        setDetailBlock(res.block)
      })
      .catch(() => {
        setDetailBlock(null)
      })
      .finally(() => {
        setDetailLoading(false)
      })
  }

  const pct = available && usagePercent !== null && Number.isFinite(usagePercent)
    ? Math.max(0, usagePercent)
    : 0
  const clampedPct = Math.min(100, pct)
  const status =
    pct >= 80
      ? { label: 'CRITICAL', cls: 'border-destructive/40 bg-destructive/15 text-destructive' }
      : pct >= 65
        ? { label: 'ELEVATED', cls: 'border-amber-500/40 bg-amber-500/15 text-amber-400' }
        : { label: 'NOMINAL', cls: 'border-emerald-500/40 bg-emerald-500/15 text-emerald-400' }
  const headroom = Math.max(0, maxContext - promptTokens)

  const orderedBlocks = useMemo(
    () => [...blocks].sort((a, b) => b.seq - a.seq),
    [blocks],
  )

  return (
    <div
      data-testid="telemetry-radar-popover"
      className="w-[min(340px,calc(100vw-48px))] max-h-[70vh] space-y-3 overflow-y-auto text-xs"
    >
      {/* Header */}
      <div className="flex items-center justify-between border-b border-border/70 pb-2">
        <div className="flex items-center gap-1.5">
          <Activity className="size-3.5 text-accent" />
          <span className="font-mono text-[11px] font-semibold tracking-wider text-text-primary">
            CAUSAL TELEMETRY RADAR
          </span>
        </div>
        <button
          type="button"
          onClick={() => {
            setRefreshTick((v) => v + 1)
            onRefreshContext?.()
          }}
          aria-label="Refresh telemetry"
          className="rounded p-1 text-text-muted transition-colors hover:bg-bg-tertiary hover:text-text-primary"
        >
          <RefreshCw className={cn('size-3', loading && 'animate-spin')} />
        </button>
      </div>

      {/* 1. Context Composition & Saturation Gauge */}
      <div className="space-y-2 rounded-lg border border-border/70 bg-bg-secondary/70 p-2.5">
        <div className="flex items-center justify-between">
          <span className="font-mono text-[10px] uppercase tracking-wider text-text-muted">
            Context Composition
          </span>
          <div className="flex items-center gap-1.5">
            {breakdown && breakdown.message_count > 0 && (
              <span className="font-mono text-[9.5px] tabular-nums text-text-muted">
                {breakdown.message_count} msgs
              </span>
            )}
            <span className={cn('rounded border px-1.5 py-px font-mono text-[9px] font-semibold', status.cls)}>
              {status.label}
            </span>
          </div>
        </div>
        {/* Stacked multi-color composition bar */}
        <div className="flex h-2.5 w-full overflow-hidden rounded-full bg-bg-tertiary">
          {breakdown && promptTokens > 0 && maxContext > 0 ? (
            CONTEXT_SEGMENTS.map((seg) => {
              const val = Math.max(0, breakdown[seg.key])
              if (val <= 0) return null
              const totalB =
                Math.max(0, breakdown.system) +
                Math.max(0, breakdown.user) +
                Math.max(0, breakdown.assistant) +
                Math.max(0, breakdown.thinking) +
                Math.max(0, breakdown.tools)
              const widthPct = totalB > 0 ? (val / totalB) * clampedPct : 0
              if (widthPct <= 0) return null
              return (
                <div
                  key={seg.key}
                  data-testid={`context-bar-seg-${seg.key}`}
                  title={`${seg.label}: ${formatTokensAsK(val)}`}
                  style={{ width: `${widthPct}%`, backgroundColor: seg.color }}
                  className="h-full transition-[width] duration-300"
                />
              )
            })
          ) : (
            <div
              className={cn(
                'h-full rounded-full transition-all duration-300',
                pct >= 80 ? 'bg-destructive' : pct >= 65 ? 'bg-amber-400' : 'bg-accent',
              )}
              style={{ width: `${clampedPct}%` }}
            />
          )}
        </div>
        {/* Detailed 5-category breakdown table */}
        {breakdown && promptTokens > 0 && (
          <div data-testid="context-breakdown-list" className="grid grid-cols-1 gap-1 pt-0.5">
            {CONTEXT_SEGMENTS.map((seg) => {
              const val = Math.max(0, breakdown[seg.key])
              const share = promptTokens > 0 ? (val / promptTokens) * 100 : 0
              return (
                <div key={seg.key} className="flex items-center justify-between text-[10.5px]">
                  <span className="flex items-center gap-1.5 text-text-secondary">
                    <span className={cn('size-2 shrink-0 rounded-full', seg.dotClass)} />
                    <span>{seg.label}</span>
                  </span>
                  <span className="font-mono tabular-nums text-text-primary">
                    {formatTokensAsK(val)}
                    <span className="ml-1.5 text-[9.5px] text-text-muted">
                      {share >= 0.1 ? `${share.toFixed(1)}%` : '0%'}
                    </span>
                  </span>
                </div>
              )
            })}
          </div>
        )}
        <div className="flex items-center justify-between border-t border-border/50 pt-1.5 font-mono text-[10px] tabular-nums text-text-secondary">
          <span>
            {available ? `${formatTokensAsK(promptTokens)} / ${maxContext > 0 ? formatTokensAsK(maxContext) : '—'}` : 'Pending telemetry'}
          </span>
          <span className="text-text-muted">
            {maxContext > 0 ? `剩余 ${formatTokensAsK(headroom)}` : '—'}
            {updatedAt ? ` · ${new Date(updatedAt).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' })}` : ''}
          </span>
        </div>
      </div>

      {/* 2. SSE Stream Continuity Lock */}
      <div className="grid grid-cols-2 gap-2">
        <div className="rounded-lg border border-border/70 bg-bg-secondary/70 px-2.5 py-2">
          <div className="flex items-center gap-1 font-mono text-[9.5px] uppercase tracking-wider text-text-muted">
            <Lock className="size-2.5 text-emerald-400" />
            <span>SERVER EPOCH</span>
          </div>
          <div className="mt-1 flex items-center gap-1.5 font-mono text-[11px] font-semibold text-text-primary">
            <span className="size-1.5 rounded-full bg-emerald-400" />
            <span>{epochDisplay}</span>
          </div>
        </div>
        <div className="rounded-lg border border-border/70 bg-bg-secondary/70 px-2.5 py-2">
          <div className="flex items-center gap-1 font-mono text-[9.5px] uppercase tracking-wider text-text-muted">
            <Layers className="size-2.5 text-accent" />
            <span>LAST SEQ / HEAD</span>
          </div>
          <div className="mt-1 font-mono text-[11px] font-semibold tabular-nums text-text-primary">
            #{lastSeq} <span className="font-normal text-text-muted">/ #{headSeq}</span>
          </div>
        </div>
      </div>

      {/* 3. Canonical Timeline Spine */}
      <div className="space-y-1.5">
        <div className="flex items-center justify-between font-mono text-[10px] uppercase tracking-wider text-text-muted">
          <span>Causal Timeline Spine</span>
          <span>{blocks.length} blocks</span>
        </div>
        {error ? (
          <p className="rounded border border-destructive/30 bg-destructive/10 px-2 py-1.5 text-[11px] text-destructive">
            {error}
          </p>
        ) : orderedBlocks.length === 0 ? (
          <p className="rounded border border-border/60 bg-bg-secondary/40 px-2.5 py-2 font-mono text-[10.5px] text-text-muted">
            {loading ? 'Scanning session_timeline…' : 'No timeline blocks yet'}
          </p>
        ) : (
          <ul className="max-h-48 space-y-1 overflow-y-auto pr-0.5">
            {orderedBlocks.map((b) => {
              const badge = blockKindStyle(b.block_kind)
              const active = selectedSeq === b.seq
              return (
                <li key={b.seq} className="rounded-md border border-border/60 bg-bg-secondary/60">
                  <button
                    type="button"
                    onClick={() => handleInspectSeq(b.seq)}
                    className="flex w-full items-center gap-1.5 px-2 py-1 text-left transition-colors hover:bg-bg-tertiary/70"
                  >
                    <span className="shrink-0 font-mono text-[10px] font-semibold tabular-nums text-accent">
                      #{b.seq}
                    </span>
                    <span className={cn('shrink-0 rounded border px-1 py-px font-mono text-[9px]', badge.cls)}>
                      {badge.label}
                    </span>
                    {(b.turn_id || b.iteration) && (
                      <span className="shrink-0 font-mono text-[9px] text-text-muted">
                        {b.turn_id ? `T${b.turn_id}` : ''}
                        {b.iteration ? `·I${b.iteration}` : ''}
                      </span>
                    )}
                    <span className="min-w-0 flex-1 truncate text-[10.5px] text-text-secondary">
                      {summarizeTimelineBlock(b)}
                    </span>
                    <ChevronRight
                      className={cn(
                        'size-3 shrink-0 text-text-muted transition-transform',
                        active && 'rotate-90 text-accent',
                      )}
                    />
                  </button>
                  {active && (
                    <div className="border-t border-border/60 bg-bg-primary/80 px-2 py-1.5 font-mono text-[10px] text-text-secondary">
                      {detailLoading ? (
                        <span className="text-text-muted">Loading block detail…</span>
                      ) : (
                        <pre className="max-h-28 overflow-auto whitespace-pre-wrap break-all">
                          {detailBlock?.detail_json || detailBlock?.summary_json || b.summary_json}
                        </pre>
                      )}
                    </div>
                  )}
                </li>
              )
            })}
          </ul>
        )}
      </div>
    </div>
  )
}
