/**
 * AssistantMessage — renders one assistant message.
 *
 * 渲染模型（用户要求，2026-09-12）：**只有一个格式** —— 每个迭代独立渲染
 * （TurnBody → IterationGroup），迭代内每个工具一个独立 pill（点击展开该工具
 * 详情）。折叠级别（CollapseLevel）/跨迭代合并工具（mergeTools）/「已处理 N 次
 * 迭代」摘要行已【彻底删除】，不允许再出现任何"气泡之外"的形态。
 *
 * Streaming state: 流式时 TurnBody 追加 LiveIteration 渲染进行中迭代。
 */
import { memo } from 'react'
import { Loader2 } from 'lucide-react'

import { MarkdownRenderer } from './MarkdownRenderer'
import { HumanErrorNotice, classifyError } from './HumanError'
import { CopyTarget } from './MessageActions'
import { RegionsDivider } from './RegionsDivider'
import { TurnBody } from './TurnBody'
import { TurnFooter } from './TurnFooter'
import { TurnIDContext } from './RegionActionsContext'
import { useRegionWindow } from '@/hooks/useRegionWindow'
import { useI18n } from '@/providers/i18n'
import type { ChatMessage, LiveProgress } from '@/types/agent'
import type { LineageNode, RewindSibling, TurnBranchPoint } from '@/types/shared'

interface AssistantMessageProps {
  message: ChatMessage
  /** Live progress for a streaming message; omitted for committed history. */
  progress?: LiveProgress | null
  /** 迭代块高度/冻结裁决的作用域（会话身份 + 布局宽度）—— 透传给 TurnBody。 */
  heightScope?: string
  /** Preceding user prompt text for TurnFooter ("For Turn ..." pill & DPO feedback). */
  promptText?: string
  branchPoint?: TurnBranchPoint
  onSwitchBranch?: (targetTenantID: number) => void
  onOpenBranchSnapshot?: (sib: RewindSibling, turnID: number) => void
  onRenameBranch?: (targetTenantID: number, label: string) => void | Promise<void>
  onPromoteBranch?: (sib: RewindSibling) => void | Promise<void>
  onDeleteBranch?: (targetTenantID: number) => void | Promise<void>
  onOpenFork?: (node: LineageNode, split?: boolean) => void
}

function AssistantMessageImpl({
  message,
  progress,
  heightScope,
  promptText,
  branchPoint,
  onSwitchBranch,
  onOpenBranchSnapshot,
  onRenameBranch,
  onPromoteBranch,
  onDeleteBranch,
  onOpenFork,
}: AssistantMessageProps) {
  const { t } = useI18n()
  // ── Single source of truth ──────────────────────────────────────────
  // When a LIVE progress snapshot exists (phase != "done"), the snapshot is
  // the sole authority for the active turn:
  //   - Completed iterations ← progress.iterationHistory (snapshot only,
  //     NEVER message.iterations from DB — those overlap with completedTools)
  //   - Current in-flight iteration ← LiveIteration (rendered by TurnBody
  //     via liveProgress, with SweepText animation + running indicator)
  //
  // When no live progress exists (phase="done" or null), DB history's
  // message.iterations is authoritative — no transformation needed.
  const hasLiveProgress = progress != null && progress.phase !== 'done'

  // Completed iterations: snapshot when live, DB when not.
  // When live, prefer progress.iterationHistory (real-time SSE data). But
  // if it's empty (e.g. turnCommittedRef blocked initialProgress hydration
  // after session switch — store wasn't hydrated), fall back to
  // message.iterations (DB data) so the user sees completed iterations
  // instead of an empty assistant message with only the live iteration.
  const progressIters = progress?.iterationHistory ?? []
  const dbIters = message.iterations ?? []
  const iterations = hasLiveProgress
    ? (progressIters.length > 0 ? progressIters : dbIters)
    : dbIters

  // LiveIteration renders the current in-flight iteration. It has its own
  // tool filtering (by iteration number) so it won't duplicate completed
  // iterations. Pass the real progress when live, null when done.
  const liveProgress: LiveProgress | null = hasLiveProgress ? progress : null

  const isStreaming = message.isPartial || hasLiveProgress
  // frozen（cancel）：live 行 isPartial=true 永远使 isStreaming=true → content
  // 永远走 TurnBody/LiveIteration（progress），但 progress 在 frozen 时
  // streamContent 可能为空 → 'partial reply' 不渲染（"已渲染内容永不消失"
  // 被破坏，用户报告：cancel 后 live 内容消失）。frozen live 必须用
  // message.content（MessageStore slot.live.content 保留的累积文本）。
  const isFrozenLive = message.isPartial && progress?.phase === 'frozen'

  // "思考中"占位符的唯一渲染点是 LiveIteration（TurnBody 内部，live 行）：
  // 第一迭代（无 iterationHistory 前置）+ 无可见内容 + streaming 时渲染。
  // 本组件【不再】渲染第二个 ShimmerThinking —— 双渲染根治（用户报告
  // "切换会话后渲染两个思考中"）：LiveIteration 的空内容分支条件与这里的
  // showThinkingIndicator 几乎完全重叠，修复 LiveIteration 首迭代渲染后两者
  // 同时渲染（.sweep-text ×2）。phase guard（isThinkingPhase）的差异留给
  // LiveIteration 内部处理（tool_exec + 无内容 + streaming 短暂显示占位符
  // 比完全空白好 —— 用户报的"切换会话后 agent 消息空白"形态）。
  const emptyResponse = isEmptyResponseContent(message.content)
  // "一个 iter 的内容只能渲染在 iter 内"（禁止任何字符串比较/内容判断 hack）：
  // - 行有迭代（iterations 非空，结构判断）：内容（含最终输出的 content）由
  //   TurnBody/IterationGroup 在迭代内渲染，message.content 是最终回复的权威
  //   副本（copy/actions/rewind 用），迭代块外不重复渲染 —— 无论迭代 content
  //   是否与 message.content 相同，都只在迭代内渲染一次。
  // - 行无迭代：message.content 是唯一内容源 → 渲染（最终回复）。
  // - turn-live（isPartial）行：LiveIteration 在迭代内渲染 progress 内容
  //   （liveHasContent）→ 不渲染；progress 空（frozen 后 reset）→ message.content
  //   渲染（"已渲染内容永不消失"—— MessageStore slot.live.content 保留的累积文本）。
  const hasIterations = iterations.length > 0
  const liveHasContent = hasLiveProgress && Boolean(progress?.streamContent || progress?.content)
  const finalContent = !emptyResponse && !hasIterations && !liveHasContent
    ? message.content
    : ''
  // 后端/模型服务的原始报错（`dial tcp … connection refused #1…#5`）不能直接印给
  // 用户：翻成「发生了什么 + 重试 + 默认折叠的技术详情」。只有整段就是报错时才拦。
  const humanError = finalContent ? classifyError(finalContent) : null
  const emptyResponseWarning = emptyResponse ? t('agent.emptyResponseWarning') : ''

  // ── 展示区域窗口（D1）：`regions_before > 0` ⇒ 行顶渲染分隔条 + IO 哨兵 ──
  // beforeIteration = 段请求游标：
  //   · 无洞 = 已加载窗口的最小迭代号（后端保证窗口是连续区间 [a..N]）。
  //   · 有洞（2026-10-02 P0：熄屏恢复 × 折叠窗口——本地熄屏前的低号迭代 [1..40]
  //     与恢复 reload 的折叠窗口 [52..90] union 后在 41..51 产生洞）= **洞上边界**
  //     （52）——段请求必须从这里取回 [b..51] 填洞；用最低号（1）会请求到空段、
  //     洞永远填不上。gapTop 同时驱动 useRegionWindow 的**自动追赶**（不等 IO：
  //     用户在底部看 live、分隔条不在视口；不追赶则 contiguous 在洞处截断 ⇒ 历史
  //     冻结在熄屏时刻 + 完成的 tool 从 activeTools 清除后落在截断区外 =「消失」）。
  const windowFirstIteration = iterations.length > 0 ? iterations[0].iteration : undefined
  let gapTop: number | undefined
  for (let i = 1; i < iterations.length; i++) {
    if (iterations[i].iteration > iterations[i - 1].iteration + 1) {
      gapTop = iterations[i].iteration
      break
    }
  }
  const regionWindow = useRegionWindow({
    turnID: message.turnID,
    regionsBefore: message.regionsBefore,
    beforeIteration: gapTop ?? windowFirstIteration,
    gapTop,
  })

  // Action bar shown for completed (non-streaming) messages with content.

  return (
    <CopyTarget
      kind="message"
      message={message}
      className="group/msg relative pr-1"
      annotationSource={!isStreaming && finalContent && !message.displayOnly ? { turnID: message.turnID || undefined, messageID: message.dbID } : undefined}>
      {/* turn 身份供组件树深处消费（浮层详情的 (turnID, iteration) 寻址）——
          不逐层透传 props（会击穿 TurnBody/CommittedTurn 的 memo）。 */}
      <TurnIDContext.Provider value={message.turnID}>
        {regionWindow.enabled && (
          <RegionsDivider
            count={message.regionsBefore ?? 0}
            status={regionWindow.status}
            onRetry={regionWindow.retry}
            sentinelRef={regionWindow.sentinelRef}
          />
        )}
        <TurnBody
          iterations={iterations}
          compactions={
            hasLiveProgress && (progress.compactions?.length ?? 0) > 0
              ? progress.compactions
              : message.compactions
          }
          liveProgress={liveProgress}
          turnID={message.turnID}
          heightScope={heightScope}
        />
        {(!isStreaming || isFrozenLive) && finalContent && (
          humanError ? (
            <HumanErrorNotice error={humanError} />
          ) : (
            <div data-annotation-body={!isStreaming && !message.displayOnly ? '' : undefined}>
              <MarkdownRenderer content={finalContent} noDebounce />
            </div>
          )
        )}
        {!isStreaming && emptyResponseWarning && (
          <LLMEmptyResponseWarning text={emptyResponseWarning} />
        )}
        {!isStreaming && !finalContent && !emptyResponseWarning && iterations.length === 0 && !showProgress(progress) && (
          <span className="text-sm text-text-muted">{t('agent.emptyAssistant')}</span>
        )}
        {message.displayOnly && (
          <span className="mt-1 inline-block rounded bg-bg-tertiary px-1.5 py-0.5 text-[11px] text-text-muted">
            {t('agent.displayOnly')}
          </span>
        )}
        {isStreaming && liveProgress?.phase === 'compressing' && (
          <div className="mt-2 flex items-center gap-2 text-xs text-text-muted">
            <Loader2 className="size-3.5 animate-spin" />
            <span>{t('agent.compressing')}</span>
          </div>
        )}
        {!isStreaming && !message.displayOnly && (finalContent || iterations.length > 0) && (
          <TurnFooter
            message={message}
            promptText={promptText}
            branchPoint={branchPoint}
            onSwitchBranch={onSwitchBranch}
            onOpenBranchSnapshot={onOpenBranchSnapshot}
            onRenameBranch={onRenameBranch}
            onPromoteBranch={onPromoteBranch}
            onDeleteBranch={onDeleteBranch}
            onOpenFork={onOpenFork}
          />
        )}
      </TurnIDContext.Provider>
    </CopyTarget>
  )
}

function isEmptyResponseContent(content: string): boolean {
  return content.trim() === '(empty response)'
}

function LLMEmptyResponseWarning({ text }: { text: string }) {
  return (
    <div className="rounded border border-status-error/40 bg-status-error/10 px-2 py-1 text-sm text-status-error">
      {text}
    </div>
  )
}

/** Check if a progress snapshot has any visible content. */
function showProgress(progress?: LiveProgress | null): boolean {
  if (!progress) return false
  return Boolean(
    progress.streaming ||
      progress.activeTools.length ||
      progress.completedTools.length ||
      progress.subAgents.length ||
      progress.reasoningStreamContent ||
      progress.iteration
  )
}


export const AssistantMessage = memo(AssistantMessageImpl)
