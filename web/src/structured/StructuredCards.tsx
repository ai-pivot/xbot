/**
 * StructuredCards —— 结构化消息卡片/行渲染器。
 *
 * 统一行头（每行必有）：`HH:mm:ss` 本地时间（zh-CN，24h）+ kind 徽标 + 发送者。
 *   ask_user → 琥珀「提问」卡（单选/多选/自定义/取消；等待=脉冲、已回答/已取消=禁用）
 *   report   → 紫色「汇报」卡（结论 + evidence 路径 + 准/驳/改）
 *   decision → 绿色实心「决策」卡（准/驳/改 + 理由）
 *   answer   → 绿色描边「回答」卡
 *   event / text / command → 32–36px 紧凑单行（摘要超长省略）
 *
 * 安全：全部走 React 文本节点（不做 dangerouslySetInnerHTML）。
 */
import { useEffect, useMemo, useRef, useState } from 'react'

import { MarkdownRenderer } from '@/components/agent/MarkdownRenderer'
import { useWorkspaceActions } from '@/workspace/workspaceActions'
import { ExternalLink } from 'lucide-react'

import type {
  AskOption,
  AskPayload,
  AskQuestion,
  DecisionPayload,
  ReportPayload,
  StructuredAnswerInput,
  StructuredKind,
  StructuredMessage,
} from './types'

const FOLD_LIMIT = 2000

/** 本地时间 HH:mm:ss（zh-CN 24 小时制，不用美式 12h AM/PM）。 */
export function formatClock(iso: string): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return '--:--:--'
  return d.toLocaleTimeString('zh-CN', {
    hour12: false,
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  })
}

/** 发送者展示名（agent 行可能只有 id）。 */
export function formatSender(m: StructuredMessage): string {
  return m.sender?.name || m.sender?.id || '系统'
}

interface KindMeta {
  label: string
  badge: string
}

/** kind 区色：徽标底色 + 文字色（深色主题单独提亮）。 */
export const KIND_META: Record<StructuredKind, KindMeta> = {
  ask_user: {
    label: '提问',
    badge: 'border-amber-500/40 bg-amber-500/15 text-amber-700 dark:text-amber-300',
  },
  report: {
    label: '汇报',
    badge: 'border-violet-500/40 bg-violet-500/15 text-violet-700 dark:text-violet-300',
  },
  decision: {
    label: '决策',
    badge: 'border-emerald-600 bg-emerald-600 text-white dark:border-emerald-400 dark:bg-emerald-500 dark:text-emerald-950',
  },
  answer: {
    label: '回答',
    badge: 'border-emerald-500/60 bg-transparent text-emerald-700 dark:text-emerald-300',
  },
  event: {
    label: '事件',
    badge: 'border-slate-400/40 bg-slate-500/15 text-slate-600 dark:text-slate-300',
  },
  text: {
    label: '消息',
    badge: 'border-sky-500/40 bg-sky-500/15 text-sky-700 dark:text-sky-300',
  },
  command: {
    label: '指令',
    badge: 'border-indigo-500/40 bg-indigo-500/15 text-indigo-700 dark:text-indigo-300',
  },
}

const COMPACT_KINDS: StructuredKind[] = ['event', 'text', 'command']

/** 紧凑行（event/text/command）判定：流层用它决定行距。 */
export function isCompactKind(kind: StructuredKind): boolean {
  return COMPACT_KINDS.includes(kind)
}

/** 行内容摘要：text 优先，其次按 kind 从 payload 派生。 */
export function messageSummary(m: StructuredMessage): string {
  if (m.text) return m.text
  const payload = (m.payload ?? {}) as Record<string, unknown>
  if (m.kind === 'report' && typeof payload.summary === 'string') return payload.summary
  if (m.kind === 'ask_user') {
    const questions = (payload.questions ?? []) as AskQuestion[]
    if (questions[0]?.question) return questions[0].question
  }
  if (m.kind === 'event' && typeof payload.message === 'string') return payload.message
  if (typeof payload.text === 'string') return payload.text
  return ''
}

function KindBadge({ kind }: { kind: StructuredKind }) {
  const meta = KIND_META[kind] ?? KIND_META.event
  return (
    <span
      data-testid="kind-badge"
      className={`shrink-0 rounded border px-1.5 py-[1px] text-[11px] font-semibold leading-4 ${meta.badge}`}
    >
      {meta.label}
    </span>
  )
}

function RowMeta({ message, state }: { message: StructuredMessage; state?: string }) {
  return (
    <div className="flex min-w-0 items-center gap-2 text-[12.5px]">
      <KindBadge kind={message.kind} />
      <span className="min-w-0 truncate font-semibold text-text-primary">
        {formatSender(message)}
      </span>
      {message.correlation_id ? (
        <code
          data-testid="row-correlation-id"
          className="hidden shrink-0 rounded-md bg-bg-tertiary px-1.5 py-0.5 font-mono text-[10.5px] text-text-muted sm:inline"
          title={message.correlation_id}
        >
          {message.correlation_id.length > 14 ? message.correlation_id.slice(0, 14) : message.correlation_id}
        </code>
      ) : null}
      <time
        dateTime={message.created_at}
        data-testid="row-time"
        className="ml-auto shrink-0 font-mono text-[11px] tabular-nums text-text-muted"
      >
        {formatClock(message.created_at)}
      </time>
      {state ? (
        <span className="inline-flex shrink-0 items-center gap-1 rounded-full bg-bg-tertiary/80 px-2 py-0.5 text-[11px] font-medium text-text-secondary">
          {state === '等待处理' && <span aria-hidden className="size-1.5 rounded-full bg-amber-500" />}
          {state}
        </span>
      ) : null}
    </div>
  )
}

/**
 * ask_user 的「背景」块（2026-10-22）：`message.text` 承载的是**提问的完整背景**
 * —— 触发原因、关键事实/数字/路径、每个选项的后果、不选的后果。它必须显示在
 * 问题**上方**，并且和问题视觉上分开（否则读者会把背景当成问题的一部分）。
 *
 * 长文本默认折叠到 ~6 行（`line-clamp-6`），点「展开」看全文；是否真的溢出用
 * `scrollHeight > clientHeight` 实测，而不是猜字数。
 */
function AskContextBlock({ text, questions }: { text: string; questions: AskQuestion[] }) {
  const [expanded, setExpanded] = useState(false)
  const [overflowing, setOverflowing] = useState(false)
  const ref = useRef<HTMLParagraphElement | null>(null)

  useEffect(() => {
    if (expanded) return // 展开后不再改变"是否溢出"的结论（否则按钮会消失）
    const el = ref.current
    if (!el || typeof el.scrollHeight !== 'number') return
    setOverflowing(el.scrollHeight - el.clientHeight > 2)
  }, [text, expanded])

  // 「没有背景」的两种形态：① 压根没填；② 服务端把问题原文回落成了 message.text
  //（structuredContent 的 ask_user 分支在 text 为空时会用问题拼正文）—— 那等于没有
  // 背景，同样必须明说，不能假装有。
  const body = text.trim()
  const questionText = questions.map((q) => (q.question ?? '').trim()).filter(Boolean).join('\n')
  const noBackground = body === '' || body === questionText || (questions.length === 1 && body === (questions[0].question ?? '').trim())

  if (noBackground) {
    // 后端已强制要求 message 承载背景；历史行 / 第三方调用方可能仍缺失 —— 明说，不静默。
    return (
      <div
        data-testid="ask-user-missing-context"
        className="mb-2 rounded-lg border border-amber-500/50 bg-amber-500/10 px-2.5 py-1.5 text-[12px] leading-5 text-amber-700 dark:text-amber-300"
      >
        ⚠️ 该提问缺少上下文（发问方未填写背景），可直接向它追问
      </div>
    )
  }

  return (
    <div
      data-testid="ask-user-context"
      className="mb-3 rounded-xl bg-amber-500/[0.06] px-3.5 py-2.5"
    >
      <p className="mb-1 text-[11px] font-semibold tracking-wide text-amber-700/90 dark:text-amber-300">
        背景与依据
      </p>
      {/* 背景正文走 markdown 渲染：发问方写的是 markdown（**加粗**、列表、代码），
          按纯文本渲染会把 ** 原样显示出来（2026-11-11 用户反馈）。
          ref 挂在外层 div 上，line-clamp 折叠与 overflow 检测都还在。 */}
      <div
        ref={ref}
        data-testid="ask-user-context-text"
        className={`break-words text-[13px] leading-relaxed text-text-primary ${
          expanded ? '' : 'line-clamp-6'
        }`}
      >
        <MarkdownRenderer content={body} noDebounce />
      </div>
      {overflowing || expanded ? (
        <button
          type="button"
          data-testid="ask-user-context-toggle"
          className="mt-1 text-[12px] text-amber-700 hover:underline dark:text-amber-300"
          onClick={() => setExpanded((v) => !v)}
        >
          {expanded ? '收起背景' : '展开背景全文'}
        </button>
      ) : null}
    </div>
  )
}

export function LongText({ text }: { text: string }) {
  const [expanded, setExpanded] = useState(false)
  if (!text) return null
  // 短文本：直接按 Markdown 渲染（表格/列表/代码块/加粗都能显示）。
  // 2026-11-04 用户要求：结构化消息正文必须是 Markdown —— 首辅的汇报里带
  // 表格、代码块、三级标题，按纯文本渲染全成了乱码般的符号堆。
  if (text.length <= FOLD_LIMIT) {
    return (
      <div data-testid="structured-longtext">
        <MarkdownRenderer content={text} />
      </div>
    )
  }
  // 长文本：折叠态只给纯文本切片（截断的 Markdown 会渲染出破损结构），
  // 展开后走完整 Markdown。
  return (
    <div data-testid="structured-longtext">
      {expanded ? (
        <MarkdownRenderer content={text} />
      ) : (
        <p className="whitespace-pre-wrap break-words text-sm leading-relaxed">
          {`${text.slice(0, FOLD_LIMIT)}…`}
        </p>
      )}
      <button
        type="button"
        className="mt-1 text-[13px] text-sky-600 hover:underline dark:text-sky-400"
        onClick={() => setExpanded((v) => !v)}
      >
        {expanded ? '收起' : `展开（共 ${text.length} 字）`}
      </button>
    </div>
  )
}

// V3 纸面卡片外壳：克制白底 + 3px 左侧语义导条 + 柔和阴影，零框套框。
function CardShell({
  message,
  tone,
  state,
  children,
  testId,
}: {
  message: StructuredMessage
  tone: 'amber' | 'violet' | 'emerald'
  state?: string
  children: React.ReactNode
  testId: string
}) {
  const palette = {
    amber: 'border-border border-l-[3px] border-l-amber-500 bg-bg-elevated',
    violet: 'border-border border-l-[3px] border-l-violet-500 bg-bg-elevated',
    emerald: 'border-border border-l-[3px] border-l-emerald-500 bg-bg-elevated',
  }[tone]
  return (
    <section
      data-testid={testId}
      className={`rounded-2xl border ${palette} px-4 py-3.5 shadow-[var(--shadow-md)]`}
    >
      <RowMeta message={message} state={state} />
      <div className="mt-3">{children}</div>
    </section>
  )
}

/** 紧凑行：event/text/command。固定 34px 行高，摘要单行省略。 */
export function CompactRow({ message }: { message: StructuredMessage }) {
  const summary = messageSummary(message)
  return (
    <div
      data-testid={`${message.kind}-row`}
      className="flex h-[34px] items-center gap-2 rounded-lg px-2 text-[13px] transition-colors hover:bg-bg-tertiary/55"
    >
      <time
        dateTime={message.created_at}
        data-testid="row-time"
        className="shrink-0 font-mono text-[11px] tabular-nums text-text-muted"
      >
        {formatClock(message.created_at)}
      </time>
      <KindBadge kind={message.kind} />
      <span className="max-w-[128px] shrink-0 truncate text-text-secondary">
        {formatSender(message)}
      </span>
      <span
        data-testid="row-summary"
        className="min-w-0 flex-1 truncate text-text-primary"
        title={summary}
      >
        {summary}
      </span>
    </div>
  )
}

export type AnswerFn = (
  correlationId: string,
  answers: StructuredAnswerInput[],
  cancelled: boolean,
) => Promise<void>

export type DecideFn = (
  target: StructuredMessage,
  verdict: 'approve' | 'reject' | 'modify',
  comments?: string,
) => Promise<void>

export function AskUserCard({
  message,
  onAnswer,
}: {
  message: StructuredMessage
  onAnswer: AnswerFn
}) {
  const payload = (message.payload ?? {}) as Partial<AskPayload>
  const questions: AskQuestion[] = Array.isArray(payload.questions) ? payload.questions : []
  const [selected, setSelected] = useState<Record<string, string[]>>({})
  const [custom, setCustom] = useState<Record<string, string>>({})
  const [submitting, setSubmitting] = useState(false)
  const [err, setErr] = useState<string | null>(null)

  const done = message.answered || message.cancelled

  // 空载荷防线（旧 AskUserPanel 的 `questions 为空 ⇒ 不渲染` 契约搬到新组件）：
  // 一条 ask_user 行但没有任何问题（服务端历史脏数据 / 通用 mock 把 RPC 回成
  // `{ok:true}` 的现场）不得伪造一张"没问题却带提交按钮"的空卡片。
  // 组件测试：StructuredCards.test.tsx「renders nothing when the payload has no questions」；
  // E2E：askuser-empty-payload.spec.ts ①。
  if (questions.length === 0) return null

  const toggle = (q: AskQuestion, optionId: string) => {
    if (done) return
    setSelected((prev) => {
      const cur = prev[q.id] ?? []
      if (q.multi_select) {
        return {
          ...prev,
          [q.id]: cur.includes(optionId) ? cur.filter((x) => x !== optionId) : [...cur, optionId],
        }
      }
      return { ...prev, [q.id]: [optionId] }
    })
  }

  const submit = async () => {
    if (done || submitting) return
    const answers: StructuredAnswerInput[] = questions.map((q) => ({
      question_id: q.id,
      option_ids: selected[q.id] ?? [],
      ...(custom[q.id] ? { text: custom[q.id] } : {}),
    }))
    setSubmitting(true)
    setErr(null)
    try {
      await onAnswer(message.correlation_id ?? '', answers, false)
    } catch (e) {
      setErr(e instanceof Error ? e.message : '提交失败')
    } finally {
      setSubmitting(false)
    }
  }

  const cancel = async () => {
    if (done || submitting) return
    setSubmitting(true)
    setErr(null)
    try {
      await onAnswer(message.correlation_id ?? '', [], true)
    } catch (e) {
      setErr(e instanceof Error ? e.message : '取消失败')
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <CardShell
      message={message}
      tone="amber"
      state={message.cancelled ? '已取消' : message.answered ? '已回答' : '等待处理'}
      testId="ask-user-card"
    >
      {/* 背景在问题**上方**且视觉分区（用户要求：先看懂背景，再回答问题） */}
      <AskContextBlock text={message.text ?? ''} questions={questions} />
      {/* V3: 彻底移除整块 animate-pulse 闪烁，保持选项清晰稳重可读 */}
      <div>
        {questions.map((q) => {
          const chosen = selected[q.id] ?? []
          return (
            <div key={q.id} className="mb-3.5 last:mb-0">
              <p className="mb-2 text-[14px] font-semibold text-text-primary">{q.question}</p>
              <div className="flex flex-col gap-1.5">
                {(q.options ?? []).map((raw, optIdx) => {
                  const opt: AskOption =
                    typeof raw === 'string'
                      ? { id: raw, label: raw }
                      : {
                          ...raw,
                          id: raw?.id ?? `opt-${optIdx}`,
                          label: raw?.label ?? raw?.id ?? `选项 ${optIdx + 1}`,
                        }
                  const active = chosen.includes(opt.id)
                  return (
                    <label
                      key={opt.id}
                      className={`flex cursor-pointer items-start gap-2.5 rounded-xl border px-3 py-2 text-[13.5px] transition-colors ${
                        active
                          ? 'border-accent bg-accent/[0.07] text-text-primary'
                          : 'border-border-subtle bg-bg-primary/70 text-text-primary hover:border-border-strong hover:bg-bg-tertiary/45'
                      } ${done ? 'cursor-not-allowed opacity-60' : ''}`}
                    >
                      <input
                        type={q.multi_select ? 'checkbox' : 'radio'}
                        name={`q-${message.message_id}-${q.id}`}
                        checked={active}
                        disabled={done}
                        onChange={() => toggle(q, opt.id)}
                        className="mt-1 accent-[var(--accent)]"
                      />
                      <span className="min-w-0 flex-1">
                        <span className="block font-medium leading-snug">{opt.label}</span>
                        {opt.description ? (
                          <span className="mt-0.5 block text-[12px] leading-snug text-text-secondary">
                            {opt.description}
                          </span>
                        ) : null}
                      </span>
                      <kbd className="mt-0.5 hidden shrink-0 rounded bg-bg-tertiary px-1.5 py-0.5 font-mono text-[10.5px] text-text-muted sm:inline">
                        {optIdx + 1}
                      </kbd>
                    </label>
                  )
                })}
                {q.allow_other ? (
                  <input
                    type="text"
                    aria-label={`自定义回答 ${q.id}`}
                    value={custom[q.id] ?? ''}
                    disabled={done}
                    onChange={(e) => setCustom((prev) => ({ ...prev, [q.id]: e.target.value }))}
                    placeholder="补充说明（可选，将连同问题语义一并结构化回传）…"
                    className="mt-0.5 rounded-xl border border-border bg-bg-primary px-3 py-2 text-[13px] text-text-primary placeholder:text-text-muted outline-none transition-colors focus:border-accent disabled:opacity-60"
                  />
                ) : null}
              </div>
            </div>
          )
        })}
      </div>
      {payload.context_refs?.length ? (
        <p className="mt-2 text-[12px] text-text-muted">
          依据：{payload.context_refs.join(' · ')}
        </p>
      ) : null}
      {err ? <p className="mt-2 text-[12.5px] text-destructive">{err}</p> : null}
      <div className="mt-3 flex items-center gap-2">
        <button
          type="button"
          data-testid="ask-user-submit"
          disabled={done || submitting}
          onClick={() => void submit()}
          className="cursor-pointer rounded-lg bg-text-primary px-3.5 py-1.5 text-xs font-medium text-bg-primary transition-opacity hover:opacity-90 disabled:opacity-50"
        >
          {submitting ? '提交中…' : '提交回答'}
        </button>
        {payload.allow_cancel !== false ? (
          <button
            type="button"
            data-testid="ask-user-cancel"
            disabled={done || submitting}
            onClick={() => void cancel()}
            className="cursor-pointer rounded-lg px-3 py-1.5 text-xs font-medium text-text-secondary transition-colors hover:bg-bg-tertiary hover:text-text-primary disabled:opacity-50"
          >
            取消
          </button>
        ) : null}
        {done ? (
          <span className="text-[12px] text-text-muted">该问题已关闭</span>
        ) : null}
      </div>
    </CardShell>
  )
}

export function ReportCard({
  message,
  onDecide,
}: {
  message: StructuredMessage
  onDecide: DecideFn
}) {
  const payload = (message.payload ?? {}) as Partial<ReportPayload>
  const workspace = useWorkspaceActions()
  const decision = (message.payload?.decision ?? null) as DecisionPayload | null
  const [comments, setComments] = useState('')
  const [modifyOpen, setModifyOpen] = useState(false)
  const [submitting, setSubmitting] = useState(false)
  const [err, setErr] = useState<string | null>(null)

  const act = async (verdict: 'approve' | 'reject' | 'modify') => {
    if (decision || submitting) return
    setSubmitting(true)
    setErr(null)
    try {
      await onDecide(message, verdict, verdict === 'modify' ? comments : comments || undefined)
    } catch (e) {
      setErr(e instanceof Error ? e.message : '决策失败')
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <CardShell
      message={message}
      tone="violet"
      state={message.answered ? '已决策' : '待决策'}
      testId="report-card"
    >
      <LongText text={payload.summary ?? message.text} />
      {payload.evidence?.length ? (
        <ul className="mt-2 space-y-0.5">
          {payload.evidence.map((ev, i) => (
            <li key={`${ev.path}-${i}`} className="flex items-center gap-1.5 text-[13px]">
              <span className="shrink-0 text-slate-500 dark:text-slate-400">证据</span>
              <button
                type="button"
                data-testid="report-evidence-link"
                onClick={(e) => workspace.openFile(ev.path, { split: e.metaKey || e.ctrlKey })}
                className="group inline-flex min-w-0 cursor-pointer items-center gap-1 rounded-md border border-border-subtle bg-bg-tertiary/65 px-1.5 py-px text-left text-text-secondary transition-colors hover:border-violet-400/50 hover:bg-violet-500/15 hover:text-violet-700 dark:hover:text-violet-300"
              >
                <code className="break-all font-mono">{ev.path}</code>
                <ExternalLink className="size-3 shrink-0 opacity-50 transition-opacity group-hover:opacity-100" />
              </button>
            </li>
          ))}
        </ul>
      ) : null}
      {payload.state_ref ? (
        <p className="mt-1 text-[13px] text-slate-500 dark:text-slate-400">
          事实源：{payload.state_ref}
        </p>
      ) : null}
      {decision ? (
        <div className="mt-2 rounded-lg bg-emerald-500/15 px-2.5 py-1.5 text-[13px]">
          <span className="font-semibold">
            {decision.verdict === 'approve' ? '准' : decision.verdict === 'reject' ? '驳' : '改'}
          </span>
          {decision.comments ? (
            <span className="ml-1 text-slate-700 dark:text-slate-200">{decision.comments}</span>
          ) : null}
        </div>
      ) : (
        <>
          {modifyOpen ? (
            <input
              type="text"
              aria-label="修改意见"
              value={comments}
              onChange={(e) => setComments(e.target.value)}
              placeholder="修改意见…"
              className="mt-2 w-full rounded-lg border border-violet-300/50 bg-white/70 px-2.5 py-1.5 text-sm outline-none focus:border-violet-500 dark:border-violet-500/30 dark:bg-slate-900/60"
            />
          ) : null}
          {err ? <p className="mt-1 text-[13px] text-red-500">{err}</p> : null}
          <div className="mt-2 flex items-center gap-2">
            <button
              type="button"
              data-testid="report-approve"
              disabled={submitting}
              onClick={() => void act('approve')}
              className="cursor-pointer rounded-lg border border-emerald-500/40 bg-emerald-500/15 px-3 py-1 text-xs font-semibold text-emerald-700 transition-colors hover:bg-emerald-500/25 disabled:opacity-50 dark:text-emerald-300"
            >
              准
            </button>
            <button
              type="button"
              data-testid="report-reject"
              disabled={submitting}
              onClick={() => void act('reject')}
              className="cursor-pointer rounded-lg border border-red-500/40 bg-red-500/15 px-3 py-1 text-xs font-semibold text-red-700 transition-colors hover:bg-red-500/25 disabled:opacity-50 dark:text-red-300"
            >
              驳
            </button>
            <button
              type="button"
              data-testid="report-modify"
              disabled={submitting}
              onClick={() => (modifyOpen ? void act('modify') : setModifyOpen(true))}
              className="cursor-pointer rounded-lg border border-violet-500/40 bg-violet-500/12 px-3 py-1 text-xs font-semibold text-violet-700 transition-colors hover:bg-violet-500/22 disabled:opacity-50 dark:text-violet-300"
            >
              改
            </button>
          </div>
        </>
      )}
    </CardShell>
  )
}

export function DecisionCard({ message }: { message: StructuredMessage }) {
  const payload = (message.payload ?? {}) as Partial<DecisionPayload>
  const label =
    payload.verdict === 'approve'
      ? '准'
      : payload.verdict === 'reject'
        ? '驳'
        : payload.verdict === 'modify'
          ? '改'
          : payload.verdict
  return (
    <CardShell message={message} tone="emerald" state={String(label ?? '')} testId="decision-card">
      <LongText text={message.text} />
      {payload.comments ? (
        <p className="mt-1 text-[13px] text-slate-600 dark:text-slate-300">
          理由：{payload.comments}
        </p>
      ) : null}
    </CardShell>
  )
}

export function AnswerCard({ message }: { message: StructuredMessage }) {
  return (
    <CardShell
      message={message}
      tone="emerald"
      state={message.cancelled ? '已取消' : '已回答'}
      testId="answer-card"
    >
      <LongText text={message.text} />
    </CardShell>
  )
}

export function StructuredCard({
  message,
  onAnswer,
  onDecide,
}: {
  message: StructuredMessage
  onAnswer: AnswerFn
  onDecide: DecideFn
}) {
  const content = useMemo(() => {
    switch (message.kind) {
      case 'ask_user':
        return <AskUserCard message={message} onAnswer={onAnswer} />
      case 'report':
        return <ReportCard message={message} onDecide={onDecide} />
      case 'decision':
        return <DecisionCard message={message} />
      case 'answer':
        return <AnswerCard message={message} />
      default:
        return <CompactRow message={message} />
    }
  }, [message, onAnswer, onDecide])
  return <div data-message-id={message.message_id}>{content}</div>
}
