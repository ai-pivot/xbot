/**
 * FoldedToolGroup — tool call display with merged groups and status colors.
 *
 * 折叠行（pill 行）+ Popover 浮层（性能根治）：原地 AnimatedCollapse 展开会
 * 逐帧改变行高 → MessageList 虚拟列表 measureElement/ResizeObserver 逐帧
 * relayout，且展开瞬间挂载全部工具 fancy DOM —— 两者叠加导致展开/关闭卡死。
 * 改为 Popover 后：折叠行高度恒定（虚拟列表零 relayout），浮层经 Portal
 * 渲染在 document.body（脱离虚拟列表布局树），且浮层内容仅 open 时挂载。
 *
 * Folded row:  [pill] [pill] …（>8 工具时前 7 pill + "+N" 徽标；每个 pill 独立
 *              浮窗 = 该工具详情）。行本身不是 trigger（无 ▸ 箭头）。
 * Popover:     单工具详情（summary + 参数 + fancy 渲染 ToolCard）。
 *
 * 唯一形态（2026-09-12）：每个工具一个 pill。折叠级别 / 合并工具 / 独立展开行
 * 等"气泡之外"的形态已彻底删除。
 * GenUI 工具（uiMode）永不折叠，直接渲染为顶层卡片。
 */
import { memo, useCallback, useEffect, useMemo, useState, type ReactNode } from 'react'

import { AnsiText } from './AnsiText'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { ArgsView } from './ToolCallBlock'
import { RollingNumber } from './RollingNumber'
import { SweepText } from './SweepText'
import { ToolRender, extractApplyPatchPaths, primaryFilePathOfTool } from './ToolRender'
import { codexPatchToUnifiedDiff, extractDiffSource, parseStructuredDiffHints, parseUnifiedDiff, reconstructDiffSides } from './DiffView'
import { extractToolFilePath, FileLangLogo, getFileLangMeta } from './FileLangLogo'
import { getToolIcon } from './toolIcons'
import { useWorkspaceActions } from '@/workspace/workspaceActions'
import { useSessionArtifactsState } from '@/interactions/store'
import { useToolSession } from './ToolSessionContext'
import { formatWriteArtifactPillParam, parseWriteArtifactTool } from './turnArtifactSummary'
import { isToolInProgress } from './statusVisual'
import { syntheticShortName, syntheticSubject } from './SyntheticToolCard'
import { useI18n } from '@/providers/i18n'
import { useRegionActions, useTurnID } from './RegionActionsContext'
import { syntheticKindOf } from './SyntheticToolCard'
import { CATEGORY_COLOR, syntheticKindColor, toolCategory } from './toolVisuals'

import { Check, Columns2, ExternalLink, FileDiff, Loader2, Minus, RefreshCw, X } from 'lucide-react'
import type { WebToolProgress } from '@/types/shared'
import i18n from '@/i18n'

/** Max param preview length in folded row. */
const MAX_PARAM_LEN = 25

/** Inline pill cap: more than 8 tools → first 7 pills + "+N" badge. */
const PILL_INLINE_MAX = 8
const PILL_INLINE_HEAD = 7

/** 合并组 pill 行容器（div——行本身不是 trigger，pill 各自独立 Popover）。 */
// ⚠️ 不能带 `w-full`：pill 行是 `flex-col` 里的**兄弟**，`w-full` 会让它另起一行，
// 于是 `N 失败` chip 孤零零占一行（用户 2026-09-15：「失败单独一行也很丑」）。
// `min-w-0 flex-1` 让它占据剩余宽度（pills 才能在其中 wrap），chip 与它同行。
const ROW_ROW_CLASS = 'flex min-w-0 flex-1 flex-wrap items-center gap-2 px-0.5 py-1 text-xs'

/** 浮层样式：通透毛玻璃浮层 + 高阶阴影 + 细腻边框；宽 430px、内部滚动。
 *  覆盖 ui/popover 默认的 w-72/rounded-md/bg-popover/p-4/shadow-md。 */
const POPOVER_CLASS =
  'w-[430px] max-w-[min(calc(100vw-2rem),calc(var(--radix-popover-content-available-width,100vw)-16px))] max-h-[min(60vh,480px,calc(var(--radix-popover-content-available-height,80vh)-16px))] overflow-y-auto overscroll-contain rounded-2xl border border-border-strong/60 bg-bg-elevated/95 p-3 text-text-primary shadow-[var(--shadow-elevated)] backdrop-blur-xl'

interface FoldedToolGroupProps {
  tools: WebToolProgress[]
  /**
   * 迭代级折叠标记（`WebIteration.toolsFolded`）—— true ⇒ 工具详情
   * （summary/args/detail/toolHints）未随历史下发，浮层打开时按
   * `(turnID, iteration)` 拉完整数据（D1 §3.3）。
   */
  toolsFolded?: boolean
  /**
   * 折叠块的**头部**迭代号（`mergeToolRuns` 保留 head 迭代号）——
   * 工具自带 `iteration` 时以工具自己的编号为准（吸收进本块的纯工具迭代）。
   */
  iterationNumber?: number
}

/** Tool names that may carry unified diff or Codex patch stats for inline `+N -M` pill badges. */
const DIFF_STAT_TOOLS = new Set(['ApplyPatch', 'Edit', 'FileReplace', 'FileCreate'])

/**
 * Extract compact `+N -M` line counts from an edit/patch tool's diff source
 * (`toolHints`, `detail`, or Codex patch in `args`). Returns null when unavailable
 * or when both counts are zero.
 */
export function extractToolDiffStats(tool: WebToolProgress): { adds: number; dels: number } | null {
  if (!DIFF_STAT_TOOLS.has(tool.name)) return null
  // Prefer authoritative toolHints whenever present so pill badge and DiffView
  // popover always agree 100% (including legacy truncated diffs).
  if (tool.toolHints) {
    const structured = parseStructuredDiffHints(tool.toolHints)
    if (structured && ((structured.adds ?? 0) > 0 || (structured.dels ?? 0) > 0)) {
      return { adds: structured.adds ?? 0, dels: structured.dels ?? 0 }
    }
    const src = structured ? structured.diff : extractDiffSource(tool.toolHints)
    if (src) {
      const files = parseUnifiedDiff(src, structured?.files, structured?.fileStats)
      let adds = 0
      let dels = 0
      for (const f of files) {
        adds += f.adds
        dels += f.dels
      }
      if (adds > 0 || dels > 0) return { adds, dels }
    }
  }
  if ((tool.diffAdds ?? 0) > 0 || (tool.diffDels ?? 0) > 0) {
    return { adds: tool.diffAdds ?? 0, dels: tool.diffDels ?? 0 }
  }
  const sources: string[] = []
  if (tool.detail) {
    const src = extractDiffSource(tool.detail)
    if (src) sources.push(src)
  }
  if (sources.length === 0 && tool.args) {
    let rawPatch = ''
    if (tool.args.includes('*** Begin Patch')) {
      try {
        const parsed = JSON.parse(tool.args) as Record<string, unknown>
        const candidate = parsed.input ?? parsed.patch
        if (typeof candidate === 'string') rawPatch = candidate
      } catch {
        rawPatch = tool.args
      }
      if (rawPatch.includes('*** Begin Patch')) {
        const unified = codexPatchToUnifiedDiff(rawPatch)
        if (unified) sources.push(unified)
      }
    } else {
      try {
        const parsed = JSON.parse(tool.args) as Record<string, unknown>
        const countLines = (s: string): number => (s ? s.replace(/\n$/, '').split('\n').length : 0)
        if (tool.name === 'FileCreate' && typeof parsed.content === 'string' && parsed.content.length > 0) {
          return { adds: countLines(parsed.content), dels: 0 }
        }
        if (typeof parsed.old_string === 'string' || typeof parsed.new_string === 'string') {
          const a = typeof parsed.new_string === 'string' ? countLines(parsed.new_string) : 0
          const d = typeof parsed.old_string === 'string' ? countLines(parsed.old_string) : 0
          if (a > 0 || d > 0) return { adds: a, dels: d }
        }
      } catch {
        // non-JSON args
      }
    }
  }
  if (sources.length === 0) return null
  let adds = 0
  let dels = 0
  for (const src of sources) {
    const files = parseUnifiedDiff(src)
    for (const f of files) {
      adds += f.adds
      dels += f.dels
    }
  }
  return adds > 0 || dels > 0 ? { adds, dels } : null
}

/** Extract a short parameter hint from the tool label (text after ": "). */
function toolParam(tool: WebToolProgress): string {
  if (tool.name === 'WriteArtifact') {
    const clean = formatWriteArtifactPillParam(tool)
    if (clean) return clean
  }
  if (tool.name === 'ApplyPatch') {
    const paths = extractApplyPatchPaths(tool)
    if (paths.length > 0) {
      const firstBase = paths[0].split('/').pop() || paths[0]
      return paths.length > 1 ? `${firstBase} +${paths.length - 1}` : paths[0]
    }
  }
  const label = tool.label || ''
  const idx = label.indexOf(': ')
  if (idx >= 0) {
    const rest = label.slice(idx + 2)
    // Never leak raw HTML/Markdown JSON payload into WriteArtifact pill
    if (tool.name === 'WriteArtifact' && rest.trimStart().startsWith('{')) return ''
    return rest
  }
  return ''
}

/** Truncate to N chars with ellipsis. */
/**
 * 参数美化（用户要求「长 JSON 参数简化」）：`{"task_id": ["3f8f492a"]}` → `task_id: 3f8f492a`。
 * 非 JSON / 解析失败 / 嵌套对象一律回落原文（不猜、不丢信息）。
 */
function formatParam(raw: string): string {
  const text = raw.trim()
  if (!text.startsWith('{') || !text.endsWith('}')) return raw
  try {
    const obj = JSON.parse(text) as Record<string, unknown>
    const parts: string[] = []
    for (const [k, v] of Object.entries(obj)) {
      if (Array.isArray(v)) {
        parts.push(`${k}: ${v.join(', ')}`)
      } else if (v === null || typeof v === 'object') {
        continue // 嵌套对象不做花哨展开（不猜、不丢信息）
      } else {
        parts.push(`${k}: ${String(v)}`)
      }
      if (parts.length >= 2) break
    }
    return parts.length > 0 ? parts.join(' · ') : raw
  } catch {
    return raw
  }
}

function truncate(text: string, max: number): string {
  if (text.length <= max) return text
  return text.slice(0, max) + '…'
}

/** Determine the tool status for color purposes. */
type ToolStatusColor = 'normal' | 'all-failed' | 'running'

/** Check if a tool's status indicates failure. */
function isFailed(status: string): boolean {
  return status === 'error'
}

/** CSS color for a status color. */
function statusColorVar(status: ToolStatusColor): string {
  switch (status) {
    case 'all-failed':
      return 'var(--destructive)'
    case 'running':
      return 'var(--accent)'
    default:
      return 'var(--text-muted)' // gray = normal
  }
}

/** i18n translate signature (subset of I18nContextValue['t']). */
type T = (key: string, params?: Record<string, string | number>) => string

/** Get display name from tool label.
 *  For generating tools, always use tool.name — the label is still streaming
 *  (e.g. "思考中…" placeholder) and parsing it would cause name flicker.
 *  Injected (synthetic) notification tools NEVER show their internal snake_case
 *  name (`bg_subagent_completed`) — a localized short name is used instead. */
function displayName(tool: WebToolProgress, t?: T): string {
  const name = tool.name || 'tool'
  const synthetic = syntheticShortName(tool, t)
  if (synthetic) return synthetic
  if (tool.status === 'generating') return name
  const label = tool.label || name
  return label.includes(': ') ? label.slice(0, label.indexOf(': ')) : name
}

/** SubAgent progress is rendered by SubAgentProgressTree as its own card. */
function isSubAgentToolName(name: string): boolean {
  const normalized = name.trim().toLowerCase().replaceAll('_', '')
  return normalized === 'subagent'
}

function isSubAgentTool(tool: WebToolProgress): boolean {
  return isSubAgentToolName(tool.name)
}

/** Get single tool status color. */
function singleStatus(tool: WebToolProgress): ToolStatusColor {
  return isFailed(tool.status) ? 'all-failed' : isToolInProgress(tool.status) ? 'running' : 'normal'
}

/** Render a single Lucide tool icon at 16px with status color. */
function ToolIcon({ name, status }: { name: string; status: ToolStatusColor }) {
  const Icon = getToolIcon(name) as React.ComponentType<{ className?: string; style?: React.CSSProperties }>
  return <Icon className="tool-icon-single shrink-0" style={{ color: statusColorVar(status) }} />
}

/**
 * 工具 pill 视觉语言（用户 2026-09-15 定稿）：
 *   · 分类色用于**图标 + 工具名**（9 套，见 toolVisuals）；状态色与分类色**解耦**；
 *   · 成功安静（描边绿勾、无标签）/ 失败吵闹（红底+红边+左红条+实心红叉+「失败」+exit N）/
 *     终止灰虚线「已终止」/ 进行中分类色脉动「执行中」/ 排队空心灰点「排队」；
 *   · 假工具（注入型）：**虚线 + kind 头像 + 「系统」角标**，第二段是主语（task_id / role·instance）。
 */
function toolPill(tool: WebToolProgress, t?: T): ReactNode {
  const status = singleStatus(tool)
    const failed = status === 'all-failed'
  const raw = (tool.status || '').toLowerCase()
  const killed = raw === 'killed' || raw === 'aborted' || raw === 'cancelled'
  const pending = raw === 'pending'
  const generating = raw === 'generating'
  const synName = syntheticShortName(tool, t)
  const isSyn = synName !== null
  const kind = isSyn ? syntheticKindOf(tool) : ''
  const hue = isSyn ? syntheticKindColor(kind) : CATEGORY_COLOR[toolCategory(tool.name)]
  const errColor = 'var(--destructive, #ef4444)'
  const name = synName ?? displayName(tool, t)
  const rawParam = isSyn ? syntheticSubject(tool) : toolParam(tool)
  const param = rawParam && rawParam.toLowerCase() !== name.toLowerCase() ? rawParam : ''
  const exit = (tool as unknown as { exitCode?: number }).exitCode
  const label = name + (param ? ' ' + truncate(formatParam(param), MAX_PARAM_LEN) : '')
  // ⚠️ 精确按 raw status 分支：`singleStatus` 把 pending/generating 也算 running，
  // 用它会让排队/生成中也显示「执行中」。
  const executing = raw === 'running' || raw === 'executing'
  // ⚠️ 一律走 i18n（此前硬编码中文 ⇒ en/ja 用户看到中文）
  // ⚠️ 用 **i18n 实例**而非 `t` prop：pill 渲染在多个路径（folded / expanded / 浮层）里，
  // prop 未必透传（此前 expanded 路径 t=undefined ⇒ 落到英文兜底）。实例永远可用且语言一致。
  const tr = (key: string, fallback: string, opts?: Record<string, unknown>): string =>
    i18n.t(`agent.tool.${key}`, { ...opts, defaultValue: fallback }) as string
  const statusText = failed
    ? tr('statusFailed', 'Failed')
    : killed
      ? tr('statusKilled', 'Stopped')
      : pending
        ? tr('statusPending', 'Queued')
        : generating
          ? tr('statusGenerating', 'Generating')
          : executing
            ? tr('statusRunning', 'Running')
            : ''
  const statusFg = failed ? errColor : killed || pending ? 'var(--text-muted)' : hue
  const statusBg = failed
    ? `color-mix(in srgb, ${errColor} 12%, transparent)`
    : killed || pending
      ? 'color-mix(in srgb, var(--text-muted) 14%, transparent)'
      : `color-mix(in srgb, ${hue} 14%, transparent)`
  const border = failed
    ? `1px solid color-mix(in srgb, ${errColor} 30%, transparent)`
    : isSyn
      ? `1px dashed color-mix(in srgb, ${hue} 38%, transparent)`
      : killed
        ? '1px solid color-mix(in srgb, var(--border-subtle) 85%, transparent)'
        : '1px solid var(--border-subtle)'
  const bg = failed
    ? `color-mix(in srgb, ${errColor} 5%, var(--bg-elevated))`
    : 'var(--bg-elevated)'
  const iconWellBg = failed
    ? `color-mix(in srgb, ${errColor} 12%, transparent)`
    : killed || pending
      ? 'color-mix(in srgb, var(--text-muted) 10%, transparent)'
      : `color-mix(in srgb, ${hue} 11%, transparent)`
  const nameColor = failed
    ? 'color-mix(in srgb, var(--destructive) 85%, var(--text-primary))'
    : 'var(--text-primary)'
  const doneOk = !failed && !killed && !pending && !executing && !generating
  const genChars = generating && typeof tool.genChars === 'number' && tool.genChars > 0 ? tool.genChars : 0
  const diffStats = isSyn ? null : extractToolDiffStats(tool)
  const filePath = isSyn ? '' : extractToolFilePath(tool)
  const fileMeta = filePath ? getFileLangMeta(filePath) : null
  const effectiveIconWellBg = !failed && !killed && !pending && !executing && !generating && fileMeta
    ? fileMeta.bg
    : iconWellBg
  return (
    <span
      data-tool-name={tool.name}
      data-tool-status={failed ? 'error' : killed ? 'killed' : pending ? 'pending' : executing || generating ? 'running' : 'done'}
      className="tool-pill inline-flex h-[28px] min-w-0 max-w-full items-center gap-1.5 overflow-hidden rounded-[8px] px-1.5 pr-2 text-[11.5px] leading-[28px] shadow-[0_1px_2px_rgba(0,0,0,0.03)] transition-[border-color,background-color,box-shadow] duration-150 hover:border-border-strong hover:shadow-[var(--shadow-sm)]"
      style={{ border, background: bg, ['--pill-hue' as string]: hue } as React.CSSProperties}
    >
      {/* 精致图标微容器（Editorial V3 + Antigravity 语言徽标）：文件类工具优先展示对应语言 Logo（Python/Rust/Go/TS 等）。 */}
      <span
        aria-hidden
        data-testid="tool-pill-icon"
        data-file-lang={fileMeta?.id}
        className="flex size-[18px] shrink-0 items-center justify-center rounded-[5px]"
        style={{ background: effectiveIconWellBg }}
      >
        {failed ? (
          <X className="size-3" strokeWidth={2.5} style={{ color: errColor }} />
        ) : killed ? (
          <Minus className="size-3 text-text-muted" strokeWidth={2.5} />
        ) : executing || generating ? (
          <span className="size-1.5 rounded-full bg-accent" style={{ animation: 'pulse-blue 1.2s infinite' }} />
        ) : pending ? (
          <span className="size-1.5 rounded-full border border-text-muted" />
        ) : isSyn ? (
          <span className="size-1.5 rounded-full bg-accent/70" />
        ) : fileMeta ? (
          <FileLangLogo meta={fileMeta} />
        ) : (() => {
          const Icon = getToolIcon(tool.name) as React.ComponentType<{ className?: string; style?: React.CSSProperties }>
          return <Icon className="size-3" style={{ color: hue }} />
        })()}
      </span>
      {((executing || (tool as { streaming?: boolean }).streaming === true) && !isSubAgentTool(tool))
        ? <SweepText text={label} color={nameColor} className={`min-w-0 truncate ${isSyn ? 'font-medium' : 'font-mono font-medium'}`} />
        : isSyn
          ? (
            <>
              <span data-testid="tool-pill-name" className="min-w-0 shrink truncate font-medium" style={{ color: nameColor }}>{name}</span>
              {param && (
                <span className="min-w-0 truncate font-mono text-[11px] text-text-muted" style={{ flexShrink: 1000 }}>
                  {truncate(formatParam(param), MAX_PARAM_LEN)}
                </span>
              )}
            </>
          )
          : (
            <>
              <span data-testid="tool-pill-name" className="min-w-0 truncate font-mono font-medium" style={{ color: nameColor, flexShrink: 1 }}>{name}</span>
              {param && (
                <span className="min-w-0 truncate font-mono text-[11px] text-text-muted" style={{ flexShrink: 1000 }}>
                  {truncate(formatParam(param), MAX_PARAM_LEN)}
                </span>
              )}
            </>
          )}
      {diffStats && (
        <span data-testid="tool-pill-diff-stats" className="inline-flex shrink-0 items-center gap-1 font-mono text-[10.5px] font-semibold tabular-nums leading-none">
          {diffStats.adds > 0 && (
            <span data-testid="tool-pill-diff-adds" className="text-emerald-600 dark:text-emerald-400">
              +{diffStats.adds}
            </span>
          )}
          {diffStats.dels > 0 && (
            <span data-testid="tool-pill-diff-dels" className="text-rose-600 dark:text-rose-400">
              -{diffStats.dels}
            </span>
          )}
        </span>
      )}
      {doneOk && !isSyn && (
        <Check aria-hidden className="tool-pill-check size-2.5 shrink-0 text-emerald-600/75 dark:text-emerald-400/75" strokeWidth={2.5} />
      )}
      {isSyn && (
        <span aria-hidden className="shrink-0 rounded bg-text-primary/[0.05] px-1 text-[9.5px] font-medium leading-4 text-text-muted">{tr('syntheticBadge', 'System')}</span>
      )}
      {statusText && (
        <span
          aria-hidden
          data-testid="tool-pill-status"
          className="inline-flex shrink-0 items-center gap-1 rounded-[5px] px-1.5 py-px text-[9.5px] font-medium leading-4"
          style={{ color: statusFg, background: statusBg }}
        >
          {failed && exit !== undefined ? (
            `${statusText} · exit ${exit}`
          ) : genChars > 0 ? (
            <>
              <span>{statusText}</span>
              <span
                data-testid="tool-pill-gen-chars"
                className="inline-flex items-center gap-0.5 font-mono tabular-nums"
              >
                <RollingNumber value={genChars} />
                <span className="font-sans opacity-80">{tr('genCharsUnit', 'chars')}</span>
              </span>
            </>
          ) : (
            statusText
          )}
        </span>
      )}
    </span>
  )
}

/** 耗时格式化（浮层行右侧）。 */
function formatElapsed(ms: number): string {
  return ms >= 1000 ? (ms / 1000).toFixed(1) + 's' : `${Math.round(ms)}ms`
}

/**
 * 单工具浮窗内容（用户要求信息齐全）：状态 header + summary + 统一参数块 + 完整渲染。
 * 参数由 ArgsView（hljs JSON 高亮）统一渲染——专用渲染器（Shell/Read 等）不展示
 * args JSON，fallback ToolCallBlock 由 hideArgs 抑制，全工具恰好一份参数块。
 *
 * D1（详情按需）：`toolsFolded` 迭代的工具详情未随历史下发 ⇒ 浮层打开时先发
 * `fetchIterationDetail`。**浮层瞬间即可渲染**（标题/状态/工具名/耗时来自轻字段
 * ——无感验收 G2），只有详情区显示小骨架；失败显示重试（不静默）。
 */
function ToolPopoverDetail({
  tool,
  toolsFolded,
  iterationNumber,
  onClose,
}: {
  tool: WebToolProgress
  toolsFolded?: boolean
  iterationNumber?: number
  onClose?: () => void
}) {
  const { t, locale } = useI18n()
  const isZh = (locale ?? 'zh-CN').startsWith('zh')
  const workspace = useWorkspaceActions()
  const { channel, chatID } = useToolSession()
  const isWriteArtifact = tool.name === 'WriteArtifact'
  const { items: sessionArtifacts } = useSessionArtifactsState(
    channel,
    chatID ?? undefined,
    isWriteArtifact,
  )
  const artifactTarget = useMemo(() => {
    if (!isWriteArtifact) return null
    const parsed = parseWriteArtifactTool(tool)
    if (!parsed) return null
    const live =
      (parsed.id ? sessionArtifacts.find((a) => a.id === parsed.id) : undefined) ??
      (parsed.slug ? sessionArtifacts.find((a) => a.slug === parsed.slug) : undefined) ??
      (parsed.title ? sessionArtifacts.find((a) => a.title === parsed.title) : undefined)
    const id = live?.id || parsed.id || ''
    if (!id) return null
    return {
      id,
      title: live?.title || parsed.title || parsed.file_name || 'Artifact',
    }
  }, [isWriteArtifact, tool, sessionArtifacts])
  const filePath = useMemo(() => primaryFilePathOfTool(tool), [tool])
  const primaryDiffFile = useMemo(() => {
    if (!tool.toolHints) return null
    if (tool.name !== 'ApplyPatch' && tool.name !== 'FileCreate' && tool.name !== 'FileReplace') return null
    const src = extractDiffSource(tool.toolHints)
    if (!src) return null
    const known = tool.name === 'ApplyPatch' ? extractApplyPatchPaths(tool) : (filePath ? [filePath] : undefined)
    return parseUnifiedDiff(src, known)[0] ?? null
  }, [tool, filePath])
  const status = singleStatus(tool)
  const color = statusColorVar(status)
  const running = status === 'running'
  const failed = status === 'all-failed'
  // 注入型工具：本地化名字（正文字体，等宽渲染 CJK 很怪）+ subject chip
  const shownName = displayName(tool, t)
  const rawSubject = syntheticShortName(tool, t) ? syntheticSubject(tool) : ''
  // 不给与标题重复的 subject（否则标题行出现「插话 💬 插话」这种看起来像 bug 的重复）
  const subject = rawSubject && rawSubject.toLowerCase() !== shownName.toLowerCase() ? rawSubject : ''
  const isSynthetic = syntheticShortName(tool, t) !== null
  const gate = useIterationDetailGate(toolsFolded === true, iterationNumber)
  // 头部（标题/状态/工具名/耗时）：全部来自**轻字段** ⇒ 浮层打开瞬间即可渲染。
  const isShellTool = tool.name === 'Shell'
  const [showShellArgs, setShowShellArgs] = useState(false)

  const header = (
    <div className="flex items-center gap-2 border-b border-border-subtle pb-2 text-xs">
      {running
        ? <span className="size-1.5 shrink-0 rounded-full" style={{ background: color, animation: 'pulse-blue 1.2s infinite' }} />
        : failed
          ? <X className="shrink-0" size={11} strokeWidth={3} style={{ color }} />
          : <Check className="shrink-0" size={11} strokeWidth={3} style={{ color }} />}
      <span data-tool-name={tool.name} className="shrink-0 text-[11.5px] font-semibold" style={{ color }}>{shownName}</span>
      {subject && (
        <code className="truncate rounded-md bg-bg-tertiary/70 px-1.5 py-0.5 font-mono text-[10px] text-text-muted">
          {subject}
        </code>
      )}
      <div className="ml-auto flex shrink-0 items-center gap-1">
        {artifactTarget && (
          <button
            type="button"
            data-testid="popover-open-artifact"
            title={isZh ? '在右侧分屏打开 Artifact' : 'Open Artifact in split pane'}
            onClick={() => {
              workspace.openArtifact?.({
                artifactId: artifactTarget.id,
                title: artifactTarget.title,
                channel,
                chatID: chatID ?? undefined,
                split: true,
              })
              onClose?.()
            }}
            className="inline-flex cursor-pointer items-center gap-1 rounded-md border border-border-subtle bg-bg-secondary px-1.5 py-0.5 text-[10px] font-medium text-text-secondary transition-colors hover:border-accent/50 hover:text-accent"
          >
            <Columns2 className="size-2.5" />
            <span>{isZh ? '打开 Artifact' : 'Open Artifact'}</span>
          </button>
        )}
        {filePath && (
          <>
            <button
              type="button"
              data-testid="popover-open-file"
              title={t('agent.tool.openFile')}
              onClick={() => {
                workspace.openFile(filePath)
                onClose?.()
              }}
              className="inline-flex cursor-pointer items-center gap-1 rounded-md border border-border-subtle bg-bg-secondary px-1.5 py-0.5 text-[10px] font-medium text-text-secondary transition-colors hover:border-accent/50 hover:text-accent"
            >
              <ExternalLink className="size-2.5" />
              <span>{t('agent.tool.openFile')}</span>
            </button>
            <button
              type="button"
              data-testid="popover-split-file"
              title={t('agent.tool.splitRight')}
              aria-label={t('agent.tool.splitRight')}
              onClick={() => {
                workspace.openFile(filePath, { split: true })
                onClose?.()
              }}
              className="inline-flex cursor-pointer items-center gap-1 rounded-md border border-border-subtle bg-bg-secondary px-1.5 py-0.5 text-[10px] font-medium text-text-secondary transition-colors hover:border-accent/50 hover:text-accent"
            >
              <Columns2 className="size-2.5" />
            </button>
            {primaryDiffFile && (
              <button
                type="button"
                data-testid="popover-open-diff"
                title={t('agent.tool.openDiff')}
                aria-label={t('agent.tool.openDiff')}
                onClick={(e) => {
                  const sides = reconstructDiffSides(primaryDiffFile)
                  workspace.openDiff({
                    path: primaryDiffFile.path || filePath,
                    original: sides.original,
                    modified: sides.modified,
                    diffKey: `tool-diff:${primaryDiffFile.path || filePath}:${primaryDiffFile.adds}:${primaryDiffFile.dels}`,
                    split: e.metaKey || e.ctrlKey,
                  })
                  onClose?.()
                }}
                className="inline-flex cursor-pointer items-center gap-1 rounded-md border border-border-subtle bg-bg-secondary px-1.5 py-0.5 text-[10px] font-medium text-text-secondary transition-colors hover:border-accent/50 hover:text-accent"
              >
                <FileDiff className="size-2.5" />
              </button>
            )}
          </>
        )}
        {isShellTool && tool.args && (
          <button
            type="button"
            data-testid="popover-toggle-shell-args"
            aria-expanded={showShellArgs}
            onClick={() => setShowShellArgs((v) => !v)}
            className="inline-flex cursor-pointer items-center gap-1 rounded-md border border-border-subtle bg-bg-secondary px-1.5 py-0.5 font-mono text-[10px] font-medium text-text-muted transition-colors hover:border-accent/50 hover:text-text-primary"
          >
            <span>{'{ }'}</span>
            <span>{t('agent.args')}</span>
          </button>
        )}
        {tool.status === 'generating' && (tool.genChars ?? 0) > 0 && (
          <span
            data-testid="popover-gen-chars"
            className="inline-flex shrink-0 items-center gap-1 pl-1 text-[10px] font-medium text-text-muted"
          >
            <span>{t('agent.tool.statusGenerating')}</span>
            <span className="inline-flex items-center gap-0.5 font-mono tabular-nums text-text-secondary">
              <RollingNumber value={tool.genChars!} />
              <span className="font-sans text-[9.5px] opacity-80">{t('agent.tool.genCharsUnit')}</span>
            </span>
          </span>
        )}
        {tool.elapsedMs > 0 && (
          <span className="shrink-0 pl-1 text-[10px] tabular-nums text-text-muted">{formatElapsed(tool.elapsedMs)}</span>
        )}
      </div>
    </div>
  )
  // 详情区（summary / 参数 / fancy 渲染）——`toolsFolded` 时这些字段尚未下发。
  const showArgsBlock = Boolean(
    tool.args && tool.name !== 'ApplyPatch' && (!isShellTool || showShellArgs),
  )
  const detailBody = (
    <>
      {/* summary 与 detail 输出同文时不重复显示（如 task_kill 的确认文本）。
          ANSI 渲染：Shell 等工具的 summary 取自命令输出首行，携带 SGR 颜色码
          （vitest/ls 等）——用 AnsiText 渲染成彩色，而非 raw 转义序列泄漏。 */}
      {tool.summary && tool.summary !== tool.detail ? <p className="text-[11.5px] leading-relaxed text-text-secondary"><AnsiText text={tool.summary} /></p> : null}
      {showArgsBlock ? (
        <div>
          <div className="mb-1 text-[9.5px] font-semibold uppercase tracking-wider text-text-muted">{t('agent.args')}</div>
          <div className="max-h-[150px] overflow-y-auto rounded-lg border border-border-subtle bg-bg-primary/65">
            <ArgsView args={tool.args} />
          </div>
        </div>
      ) : null}
      <ToolRender tool={tool} hideArgs />
    </>
  )
  return (
    <div className="flex flex-col gap-2">
      {/* 注入型工具（bg task / 子代理 / 插话…）：卡片自带标题、状态、退出码、耗时、
          承接说明与全部内容 —— 弹层的通用头部与 summary 行只会把同样的信息再重复两遍
          （很吵），所以这里只渲染卡片本身（无独立 header）。 */}
      {!isSynthetic && header}
      {/* 详情未下发（`toolsFolded`）⇒ 详情区小骨架 / 失败重试；成功 hydrate 后
          `toolsFolded` 翻 false（完整迭代同号覆盖）⇒ `gated` 翻 false ⇒ 直接渲染详情。 */}
      {gate.gated && gate.status !== 'idle' ? (
        gate.status === 'error'
          ? <ToolDetailRetry onRetry={gate.retry} />
          : <ToolDetailSkeleton />
      ) : isSynthetic ? <ToolRender tool={tool} hideArgs /> : detailBody}
    </div>
  )
}

/** `toolsFolded` 迭代的浮层详情 hydration（D1 §3.3）。
 *
 *  挂载即发一次请求（in-flight 去重由 RegionActions 侧按 `(turnID, iteration)` 保证）
 *  → 成功时 `iterations_loaded` **同号覆盖** ⇒ 本组件以完整迭代重渲染
 *  （`folded` 随之翻 false ⇒ `gated`=false ⇒ 直接渲染详情）；失败 ⇒ 重试态
 *  （点击重试，绝不静默）。
 *  ⚠️ 失败**不自动重试**：effect 的依赖里没有 `status` ⇒ 不会形成请求循环。
 *  ⚠️ `turnID` 来自 `TurnIDContext`（AssistantMessage 提供）——不逐层透传 props。 */
function useIterationDetailGate(
  folded: boolean,
  iterationNumber?: number,
): { gated: boolean; status: 'loading' | 'idle' | 'error'; retry: () => void } {
  const actions = useRegionActions()
  const turnID = useTurnID()
  const iteration = iterationNumber ?? 0
  const gated = folded && turnID > 0 && iteration > 0
  // 首帧即 loading（effect 在 paint 之后才跑）——避免"空详情闪一帧"
  const [status, setStatus] = useState<'loading' | 'idle' | 'error'>(gated ? 'loading' : 'idle')
  const run = useCallback(() => {
    if (!gated) return
    setStatus('loading')
    void actions.loadIterationDetail(turnID, iteration).then((ok) => {
      setStatus(ok ? 'idle' : 'error')
    })
  }, [actions, gated, turnID, iteration])
  useEffect(() => {
    run()
  }, [run])
  return { gated, status: gated ? status : 'idle', retry: run }
}

/** 详情区骨架（极短加载态；弱网下可见）。 */
function ToolDetailSkeleton() {
  const { t } = useI18n()
  return (
    <div data-testid="tool-detail-skeleton" className="flex flex-col gap-1.5" aria-busy>
      <div className="flex items-center gap-1.5 text-[11px] text-text-muted">
        <Loader2 aria-hidden className="size-3 animate-spin" />
        <span>{t('agent.regions.detailLoading')}</span>
      </div>
      <div className="h-3 w-3/4 animate-pulse rounded bg-bg-tertiary/60" />
      <div className="h-3 w-1/2 animate-pulse rounded bg-bg-tertiary/40" />
    </div>
  )
}

/** 详情加载失败（不静默：显式重试）。 */
function ToolDetailRetry({ onRetry }: { onRetry: () => void }) {
  const { t } = useI18n()
  return (
    <button
      type="button"
      data-testid="tool-detail-retry"
      onClick={onRetry}
      className="flex w-fit items-center gap-1.5 rounded px-1.5 py-1 text-[11px] text-text-muted transition-colors hover:bg-bg-hover hover:text-text-secondary"
    >
      <RefreshCw aria-hidden className="size-3" />
      <span>{t('agent.regions.detailRetry')}</span>
    </button>
  )
}

/** 懒挂 Popover 的 pill：未点击前只是 <span>（零 Radix 实例）。
 *
 *  PERF（Trace-20260912T100816）：每个工具 pill 都挂一个 Radix `Popover`
 *  （Presence/useControllableState/useId + PopoverTrigger asChild → Slot →
 *  cloneElement），长 turn 里成百上千个实例的创建/reconcile 占了可观 CPU
 *  （radix 机制 ~6.6% + Slot/cloneElement 4.5%），而浮层只在**点击时**才需要。
 *  懒挂后：关闭态零 radix 成本，点击才创建（行为等价：点 pill 弹详情）。 */
function LazyPillPopover({
  children,
  content,
  testId,
  toolName,
  quickFilePath,
}: {
  children: ReactNode
  content: ReactNode | ((close: () => void) => ReactNode)
  testId: string
  /** 内部工具名（稳定标识）：E2E/测试按它定位，绝不依赖可见文案（会随 i18n 变化）。 */
  toolName?: string
  /** 若是文件类工具，Cmd/Ctrl+Click pill 直接在右侧分屏打开文件，不弹浮窗。 */
  quickFilePath?: string | null
}) {
  const [open, setOpen] = useState(false)
  const workspace = useWorkspaceActions()
  const close = useCallback(() => setOpen(false), [])
  const resolvedContent = typeof content === 'function' ? content(close) : content
  if (!open) {
    return (
      <span
        data-testid={testId}
        data-tool-name={toolName}
        role="button"
        tabIndex={0}
        onClick={(e) => {
          if (quickFilePath && (e.metaKey || e.ctrlKey)) {
            e.preventDefault()
            e.stopPropagation()
            workspace.openFile(quickFilePath, { split: true })
            return
          }
          setOpen(true)
        }}
        onKeyDown={(e) => {
          if (e.key === 'Enter' || e.key === ' ') {
            e.preventDefault()
            if (quickFilePath && (e.metaKey || e.ctrlKey)) {
              workspace.openFile(quickFilePath, { split: true })
              return
            }
            setOpen(true)
          }
        }}
        className="inline-flex min-w-0 cursor-pointer items-center transition-opacity hover:opacity-90"
        // ⚠️ 上限**必须是不含百分比**的确定值：wrapper 的包含块是 flex item（内容尺寸 = indefinite），
        // 百分比（`50%`）在里面无法解析 ⇒ Chrome 把整个 `min()` 当作 `none` ⇒ **上限等于没有**
        // （2026-09-15 真机仍一行一个的根因；`50vw` 是视口单位，永远可解析）。
        style={{ maxWidth: 'calc(50% - 6px)' /* 容器相对：任何面板宽度都一行 ≥2 个（50vw 在窄面板里会退化成一行一个） */ }}
      >
        {children}
      </span>
    )
  }
  return (
    <Popover open onOpenChange={(o) => { if (!o) setOpen(false) }}>
      <PopoverTrigger asChild>
        <span data-testid={testId} data-tool-name={toolName} className="inline-flex min-w-0 cursor-pointer items-center transition-opacity hover:opacity-90" style={{ maxWidth: 'calc(50% - 6px)' /* 容器相对：任何面板宽度都一行 ≥2 个（50vw 在窄面板里会退化成一行一个） */ }}>
          {children}
        </span>
      </PopoverTrigger>
      <PopoverContent align="start" className={POPOVER_CLASS}>
        {resolvedContent}
      </PopoverContent>
    </Popover>
  )
}

/** 折叠行 pill 列表：≤8 全量；>8 显示前 7 pill + "+N" 徽标。
 *  点哪个 pill 弹哪个工具的浮窗（summary + 参数 + 渲染）——互不混叠；
 *  "+N" 弹溢出工具的全量列表。
 *  ⚠️ `toolsFolded` / `iterationNumber` 只影响**浮层打开时**的详情按需取回，
 *  不影响 pill 行本身（默认视图零差异）。 */
const MergedPills = memo(function MergedPills({
  tools,
  toolsFolded,
  iterationNumber,
}: {
  tools: WebToolProgress[]
  toolsFolded?: boolean
  iterationNumber?: number
}) {
  const { t } = useI18n()
  const overflow = tools.length > PILL_INLINE_MAX
  const shown = overflow ? tools.slice(0, PILL_INLINE_HEAD) : tools
  return (
    <span data-testid="merged-pills" className="flex w-full min-w-0 flex-wrap items-center gap-1.5">
      {shown.map((tool, i) => (
        <LazyPillPopover
          key={`${tool.name}-${i}`}
          testId="tool-pill"
          toolName={tool.name}
          quickFilePath={primaryFilePathOfTool(tool)}
          content={(close) => (
            <ToolPopoverDetail
              tool={tool}
              toolsFolded={toolsFolded}
              iterationNumber={tool.iteration ?? iterationNumber}
              onClose={close}
            />
          )}
        >
          {toolPill(tool, t)}
        </LazyPillPopover>
      ))}
      {overflow && <OverflowPillsMenu tools={tools} toolsFolded={toolsFolded} iterationNumber={iterationNumber} />}
    </span>
  )
})

/** "+N" 溢出菜单：被收纳工具的全量列表（点击条目展开该工具卡片）。 */
function OverflowPillsMenu({
  tools,
  toolsFolded,
  iterationNumber,
}: {
  tools: WebToolProgress[]
  toolsFolded?: boolean
  iterationNumber?: number
}) {
  const hidden = tools.slice(PILL_INLINE_HEAD)
  return (
    <LazyPillPopover
      testId="tool-pill-more"
      toolName="__overflow__"
      content={<ToolPopoverContent tools={hidden} toolsFolded={toolsFolded} iterationNumber={iterationNumber} />}
    >
      <span className="inline-flex h-[26px] shrink-0 cursor-pointer items-center rounded-[7px] border border-border-subtle bg-bg-secondary px-2 text-[11px] font-medium tabular-nums text-text-muted transition-colors duration-150 hover:border-border-strong hover:bg-bg-elevated hover:text-text-primary">
        {i18n.t('agent.tool.overflowBadge', { count: hidden.length, defaultValue: `+${hidden.length}` }) as string}
      </span>
    </LazyPillPopover>
  )
}

/**
 * 浮层内容：全量工具列表。每条 = 状态图标 + name + label（单行 truncate）+ 耗时；
 * 点击一条展开该工具完整 fancy 渲染（ToolCard —— 与原地展开版同一组件）。
 * 浮层在 Portal 内，内部展开的行高变化不进入虚拟列表布局树（零 relayout）。
 *
 * D1：展开的行同样走详情 gate（`toolsFolded` 时 ToolCard 读的是轻字段 ⇒
 * 不 gate 会渲染出**空输出**，破坏"无感"）。
 */
function ToolPopoverContent({
  tools,
  toolsFolded,
  iterationNumber,
}: {
  tools: WebToolProgress[]
  toolsFolded?: boolean
  iterationNumber?: number
}) {
  const { t } = useI18n()
  const [sel, setSel] = useState<number | null>(null)
  return (
    <div className="relative flex flex-col">
      {tools.length > 1 && (
        <span
          aria-hidden
          className="pointer-events-none absolute left-[11px] top-3 bottom-3 w-px bg-border-strong/70"
        />
      )}
      {tools.map((tool, i) => {
        const status = singleStatus(tool)
        const running = status === 'running'
        const failed = status === 'all-failed'
        const c = running
          ? 'var(--accent)'
          : failed
            ? 'var(--destructive)'
            : 'var(--success, #10b981)'
        const active = sel === i
        const rowDiff = extractToolDiffStats(tool)
        return (
          <div key={`${tool.name}-${tool.label}-${i}`} className="relative">
            <button
              type="button"
              data-testid="tool-row"
              aria-expanded={active}
              onClick={() => setSel(active ? null : i)}
              className="flex w-full items-center gap-2 rounded-lg px-2 py-1.5 text-left text-xs transition-colors hover:bg-bg-hover"
            >
              <span
                aria-hidden
                className="relative z-10 size-[7px] shrink-0 rounded-full ring-2 ring-bg-elevated"
                style={{
                  background: c,
                  ...(running ? { animation: 'v4TimelinePulse 1.5s ease-in-out infinite' } : undefined),
                }}
              />
              <span className="shrink-0 font-mono text-[11px] font-medium" style={{ color: c }}>{displayName(tool, t)}</span>
              <span className="min-w-0 flex-1 truncate text-[11px] text-text-muted">{tool.label}</span>
              {rowDiff && (
                <span className="inline-flex shrink-0 items-center gap-1 font-mono text-[10px] font-semibold tabular-nums">
                  {rowDiff.adds > 0 && <span className="text-emerald-600 dark:text-emerald-400">+{rowDiff.adds}</span>}
                  {rowDiff.dels > 0 && <span className="text-rose-600 dark:text-rose-400">-{rowDiff.dels}</span>}
                </span>
              )}
              {tool.status === 'generating' && (tool.genChars ?? 0) > 0 && (
                <span className="inline-flex shrink-0 items-center gap-0.5 font-mono text-[10px] tabular-nums text-text-muted">
                  <RollingNumber value={tool.genChars!} />
                  <span className="font-sans opacity-80">{t('agent.tool.genCharsUnit')}</span>
                </span>
              )}
              {tool.elapsedMs > 0 && (
                <span className="shrink-0 text-[10px] tabular-nums text-text-muted">{formatElapsed(tool.elapsedMs)}</span>
              )}
            </button>
            {active && (
              <div className="pl-5 pr-2 pb-2">
                <ToolCardGated
                  tool={tool}
                  toolsFolded={toolsFolded}
                  iterationNumber={tool.iteration ?? iterationNumber}
                />
              </div>
            )}
          </div>
        )
      })}
    </div>
  )
}

/** `toolsFolded` 迭代的**展开卡片**（"+N" 溢出菜单内的行展开）：
 *  详情未下发 ⇒ 先骨架（并触发 hydrate）/ 失败重试；否则直接渲染 ToolCard。 */
function ToolCardGated({
  tool,
  toolsFolded,
  iterationNumber,
}: {
  tool: WebToolProgress
  toolsFolded?: boolean
  iterationNumber?: number
}) {
  const gate = useIterationDetailGate(toolsFolded === true, iterationNumber)
  if (gate.gated) {
    if (gate.status === 'error') return <ToolDetailRetry onRetry={gate.retry} />
    if (gate.status === 'loading') return <ToolDetailSkeleton />
  }
  return <ToolCard tool={tool} />
}

/** Expanded tool card: [icon] name + input + output */
function ToolCard({ tool }: { tool: WebToolProgress }) {
  const { t } = useI18n()
  const name = tool.name || 'tool'

  // GenUI tool: no card chrome, just render the GenUI directly.
  if (tool.uiMode) {
    return <ToolRender tool={tool} />
  }

  const status = singleStatus(tool)
  const color = statusColorVar(status)
  const dn = displayName(tool, t)
  const showSweep = status === 'running' && !isSubAgentTool(tool)

  return (
    <div className="rounded-md border border-border/50 bg-bg-tertiary/30 p-2">
      {/* Card header: icon + name */}
      <div className="mb-1.5 flex items-center gap-1.5" style={{ color }}>
        <ToolIcon name={name} status={status} />
        {showSweep
          ? <SweepText text={dn} color={color} className="font-mono text-xs font-medium" />
          : <span className="font-mono text-xs font-medium">{dn}</span>}
      </div>
      {/* Tool input + output */}
      <ToolRender tool={tool} />
    </div>
  )
}

export const FoldedToolGroup = memo(function FoldedToolGroup({
  tools,
  toolsFolded,
  iterationNumber,
}: FoldedToolGroupProps) {
  // GenUI 工具永不折叠（metadata 驱动）；non-GenUI 才进入 pill 行/浮层。
  // useMemo 必须在 early return 之前（hooks 规则）；tools 为空时结果为空数组，
  // 随后 return null。
  const { genuiTools, otherTools } = useMemo(
    () => ({ genuiTools: tools.filter((t) => t.uiMode), otherTools: tools.filter((t) => !t.uiMode) }),
    [tools],
  )
  // pill 行 JSX：依赖 tools 引用（otherTools 由上方 useMemo 派生，引用稳定）——
  // tools 不变时 pill 行 re-render 零重建（pill 浮窗开合由 radix/懒挂管理）。
  const pillsRow = useMemo(
    () => <MergedPills tools={otherTools} toolsFolded={toolsFolded} iterationNumber={iterationNumber} />,
    [otherTools, toolsFolded, iterationNumber],
  )

  // 行级失败告警与语义时间线节点：cobalt 运行中 / rose 失败 / emerald 完成。
  const failedCount = useMemo(() => otherTools.filter((x) => isFailed(x.status)).length, [otherTools])
  const hasRunning = useMemo(() => otherTools.some((x) => isToolInProgress(x.status)), [otherTools])
  const groupNodeStatus: 'running' | 'error' | 'done' = hasRunning ? 'running' : failedCount > 0 ? 'error' : 'done'

  if (!tools.length) return null

  const genuiElements = genuiTools.map((tool, i) => (
    <ToolCard key={`genui-${tool.label}-${i}`} tool={tool} />
  ))

  // If only GenUI tools, just render them
  if (otherTools.length === 0) {
    return (
      <div className="flex flex-col gap-1.5">
        {genuiElements}
      </div>
    )
  }

  // V4 Precision 1px Timeline Rail: 垂直 1px 细轨 + 语义状态节点串联工具胶囊行，
  // 每个 pill 独立浮窗（该工具 summary+参数+fancy 渲染），+N 徽标弹溢出列表。
  return (
    <div
      className="flex flex-col gap-1.5"
      data-testid={failedCount > 0 ? 'tool-group-failed' : undefined}
      data-failed-count={failedCount > 0 ? failedCount : undefined}
      title={failedCount > 0 ? (i18n.t('agent.tool.groupFailed', { count: failedCount, defaultValue: '{{count}} failed' }) as string) : undefined}
      aria-label={failedCount > 0 ? (i18n.t('agent.tool.groupFailed', { count: failedCount, defaultValue: '{{count}} failed' }) as string) : undefined}
    >
      {genuiElements}
      <div
        data-testid="tool-timeline-rail"
        data-rail-single={otherTools.length === 1 ? 'true' : undefined}
        className="v4-timeline-rail flex min-w-0 flex-wrap items-start gap-1.5 rounded-md"
        style={
          failedCount > 0
            ? ({
                '--v4-rail-color': 'color-mix(in srgb, var(--destructive) 52%, transparent)',
                backgroundImage:
                  'linear-gradient(90deg, color-mix(in srgb, var(--destructive) 6%, transparent), transparent 48%)',
              } as React.CSSProperties)
            : hasRunning
              ? ({
                  '--v4-rail-color': 'color-mix(in srgb, var(--accent) 42%, transparent)',
                } as React.CSSProperties)
              : undefined
        }
      >
        <span
          aria-hidden
          data-testid="tool-timeline-node"
          data-node-status={groupNodeStatus}
          className="v4-timeline-node"
        />
        <div data-testid="tool-pill-row" className={ROW_ROW_CLASS}>{pillsRow}</div>
      </div>
    </div>
  )
})
