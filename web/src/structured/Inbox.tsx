/**
 * Inbox —— 待处理战术审批台（用户看板卡片的唯一处理界面）。
 *
 * 数据来自共享 inboxStore 的 `GET /api/inbox`（kind ∈ {ask_user, report}、
 * answered=0、cancelled=0），支持实时 SSE 直写更新与零鼠标键盘和弦流：
 *   - J / ArrowDown、K / ArrowUp：切换聚焦卡（瞄准环高亮）
 *   - Enter：展开 / 收起当前聚焦卡
 *   - ⇧A / ⇧R / ⇧D：在已展开卡上快速执行 准 / 驳 / 忽略
 */
import { useCallback, useState, type KeyboardEvent as ReactKeyboardEvent } from 'react'

import { cn } from '@/lib/utils'
import { StructuredCard, KIND_META, formatSender, messageSummary, type AnswerFn, type DecideFn } from './StructuredCards'
import { useInboxBoard, type InboxScope } from './inboxStore'
import { useSessionStore } from '@/hooks/useSessionStore'
import type { InboxResolveAction, StructuredMessage } from './types'

/** 相对时间：刚刚 / N 分钟前 / N 小时前 / N 天前 / M月D日 HH:mm。 */
export function relativeTime(iso: string, now: number = Date.now()): string {
  const d = new Date(iso)
  const ts = d.getTime()
  if (Number.isNaN(ts)) return ''
  const diff = Math.max(0, now - ts)
  const min = Math.floor(diff / 60_000)
  if (min < 1) return '刚刚'
  if (min < 60) return `${min} 分钟前`
  const hours = Math.floor(min / 60)
  if (hours < 24) return `${hours} 小时前`
  const days = Math.floor(hours / 24)
  if (days < 7) return `${days} 天前`
  // 老条目回落到本地日期（手工拼，避免 zh-CN toLocaleString 输出 "9/1"）。
  const mm = String(d.getMonth() + 1)
  const dd = String(d.getDate())
  const hh = String(d.getHours()).padStart(2, '0')
  const mi = String(d.getMinutes()).padStart(2, '0')
  return `${mm}月${dd}日 ${hh}:${mi}`
}

const ACTIONS: { action: Exclude<InboxResolveAction, 'answer'>; label: string; keycap: string }[] = [
  { action: 'approve', label: '准', keycap: '⇧A' },
  { action: 'reject', label: '驳', keycap: '⇧R' },
  { action: 'dismiss', label: '忽略', keycap: '⇧D' },
]

function KindTag({ message }: { message: StructuredMessage }) {
  const meta = KIND_META[message.kind] ?? KIND_META.event
  return (
    <span className={`shrink-0 rounded border px-1 py-0.5 text-[10px] font-medium ${meta.badge}`}>
      {meta.label}
    </span>
  )
}

function isEditableTarget(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false
  if (target.isContentEditable) return true
  const tag = target.tagName
  return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT'
}

export function Inbox({
  scope,
  onAnswer,
  onDecide,
  onClose,
}: {
  scope: InboxScope
  onAnswer: AnswerFn
  onDecide: DecideFn
  onClose?: () => void
}) {
  const { items, unanswered, loading, error, refresh, resolve, deleteMany, markAllRead } =
    useInboxBoard(scope)
  // 处置/删除后本会话的 history 就过期了（回答/决策行已落库）—— bump 让挂着的
  // 会话面板重拉，否则从收件箱返回会看到旧状态、必须手动刷新。
  const { bumpHistoryEpoch } = useSessionStore()
  const [expanded, setExpanded] = useState<number | null>(null)
  const [focusedIdx, setFocusedIdx] = useState<number | null>(null)
  const [draft, setDraft] = useState<Record<number, string>>({})
  const [busy, setBusy] = useState<number | null>(null)
  const [bulkBusy, setBulkBusy] = useState(false)

  const activeFocusIdx =
    focusedIdx !== null && focusedIdx >= 0 && focusedIdx < items.length ? focusedIdx : null

  // 一键已读 = 逐条 dismiss（复用单条 CAS 语义，服务端保证幂等）。
  const markAll = async () => {
    if (bulkBusy || items.length === 0) return
    setBulkBusy(true)
    try {
      await markAllRead()
      bumpHistoryEpoch()
      setExpanded(null)
      setDraft({})
    } catch {
      /* store 已把错误写进 state.error */
    } finally {
      setBulkBusy(false)
    }
  }

  // 一键删除：不可恢复，必须二次确认。只删结构化行，不动普通聊天记录。
  const deleteAll = async () => {
    if (bulkBusy || items.length === 0) return
    const ok = window.confirm(
      `删除全部 ${items.length} 条收件箱条目？\n\n删除后不可恢复。只删结构化卡片（提问/汇报/决策/回答），不影响普通聊天记录。`,
    )
    if (!ok) return
    setBulkBusy(true)
    try {
      await deleteMany(items.map((it) => it.message_id))
      bumpHistoryEpoch()
      setExpanded(null)
      setDraft({})
    } catch {
      /* 同上 */
    } finally {
      setBulkBusy(false)
    }
  }

  const act = useCallback(
    async (messageId: number, action: InboxResolveAction) => {
      if (busy === messageId) return
      setBusy(messageId)
      try {
        await resolve(messageId, action, draft[messageId]?.trim() || undefined)
        bumpHistoryEpoch()
        // 成功后这条已被 store 移除；清掉草稿与展开态即可。
        setDraft((cur) => {
          const { [messageId]: _removed, ...rest } = cur
          return rest
        })
        setExpanded((cur) => (cur === messageId ? null : cur))
      } catch {
        /* store 已把错误写进 state.error，看板顶部会显示 */
      } finally {
        setBusy(null)
      }
    },
    [busy, resolve, draft, bumpHistoryEpoch],
  )

  // 单条删除：同样二次确认（不可恢复）。
  const deleteOne = async (messageId: number) => {
    if (busy === messageId || bulkBusy) return
    const ok = window.confirm('删除这条收件箱条目？删除后不可恢复（只删结构化卡片，不影响聊天记录）。')
    if (!ok) return
    setBusy(messageId)
    try {
      await deleteMany([messageId])
      bumpHistoryEpoch()
      setExpanded((cur) => (cur === messageId ? null : cur))
    } catch {
      /* store 已把错误写进 state.error */
    } finally {
      setBusy(null)
    }
  }

  const handleKeyDown = (e: ReactKeyboardEvent<HTMLElement>) => {
    if (isEditableTarget(e.target) || items.length === 0) return
    if (e.key === 'j' || e.key === 'ArrowDown') {
      e.preventDefault()
      setFocusedIdx((cur) => (cur === null || cur >= items.length - 1 ? 0 : cur + 1))
      return
    }
    if (e.key === 'k' || e.key === 'ArrowUp') {
      e.preventDefault()
      setFocusedIdx((cur) => (cur === null || cur <= 0 ? items.length - 1 : cur - 1))
      return
    }
    if (e.key === 'Enter' && !(e.target instanceof HTMLButtonElement)) {
      e.preventDefault()
      const target = items[activeFocusIdx ?? 0]
      if (target) {
        setFocusedIdx(activeFocusIdx ?? 0)
        setExpanded((cur) => (cur === target.message_id ? null : target.message_id))
      }
      return
    }
    if (e.shiftKey && expanded !== null) {
      const upper = e.key.toUpperCase()
      if (upper === 'A') {
        e.preventDefault()
        void act(expanded, 'approve')
      } else if (upper === 'R') {
        e.preventDefault()
        void act(expanded, 'reject')
      } else if (upper === 'D') {
        e.preventDefault()
        void act(expanded, 'dismiss')
      }
    }
  }

  return (
    // 窄屏（<768px）上下堆叠：340px 固定宽栏会把消息流挤到 230px 并裁字
    // （2026-10-24 390×844 实测）；桌面仍是右侧固定宽栏。
    <aside
      data-testid="inbox"
      tabIndex={-1}
      onKeyDown={handleKeyDown}
      className="flex min-h-0 w-full shrink-0 basis-[45%] flex-col border-t border-border-subtle bg-bg-secondary/90 outline-none md:h-full md:basis-auto md:w-[340px] md:border-l md:border-t-0"
    >
      <header className="space-y-1 border-b border-border-subtle px-3 py-2">
        <div className="flex items-center justify-between">
          <div className="flex items-center gap-2">
            <span className="text-sm font-semibold text-text-primary">收件箱</span>
            <span
              data-testid="inbox-badge"
              className="rounded-full bg-kind-ask-user px-1.5 py-0.5 text-[10px] font-bold text-bg-primary"
            >
              {unanswered}
            </span>
            <span className="inline-flex items-center gap-1 rounded-full border border-emerald-500/35 bg-emerald-500/10 px-1.5 py-px font-mono text-[9px] font-semibold tracking-wider text-emerald-500">
              <span className="size-1.5 animate-pulse rounded-full bg-emerald-500" />
              LIVE SSE
            </span>
          </div>
          <div className="flex items-center gap-2">
            <button
              type="button"
              data-testid="inbox-mark-all-read"
              onClick={() => void markAll()}
              disabled={bulkBusy || items.length === 0}
              className="text-[11px] text-app-accent hover:underline disabled:cursor-not-allowed disabled:opacity-40"
              title="把当前所有条目标记为已读（dismiss）"
            >
              全部已读
            </button>
            <button
              type="button"
              data-testid="inbox-delete-all"
              onClick={() => void deleteAll()}
              disabled={bulkBusy || items.length === 0}
              className="text-[11px] text-destructive hover:underline disabled:cursor-not-allowed disabled:opacity-40"
              title="删除当前所有条目（不可恢复，只删结构化卡片）"
            >
              全部删除
            </button>
            <button
              type="button"
              onClick={() => void refresh()}
              className="text-[11px] text-app-accent hover:underline"
            >
              刷新
            </button>
            {onClose ? (
              <button
                type="button"
                data-testid="inbox-drawer-close"
                aria-label="关闭收件箱"
                onClick={onClose}
                className="ml-1 cursor-pointer rounded-md px-1.5 py-0.5 text-xs text-text-muted transition-colors hover:bg-bg-tertiary hover:text-text-primary"
              >
                ✕
              </button>
            ) : null}
          </div>
        </div>
        <div className="flex items-center gap-2 font-mono text-[9.5px] text-text-muted">
          <span>J/K 巡航</span>
          <span>·</span>
          <span>⏎ 展开</span>
          <span>·</span>
          <span>⇧A/R/D 速批</span>
        </div>
      </header>
      <div className="min-h-0 flex-1 overflow-y-auto p-2">
        {error && items.length > 0 ? (
          <p data-testid="inbox-error" className="mb-1.5 rounded bg-destructive/10 px-2 py-1 text-[11px] text-destructive">
            {error}
          </p>
        ) : null}
        {loading && items.length === 0 ? (
          <p data-testid="inbox-loading" className="p-3 text-xs text-text-muted">
            加载中…
          </p>
        ) : error && items.length === 0 ? (
          <p data-testid="inbox-error" className="p-3 text-xs text-destructive">
            {error}
          </p>
        ) : items.length === 0 ? (
          <p data-testid="inbox-empty" className="p-3 text-xs text-text-secondary">
            没有待处理的消息。子代理的提问（ask_user）和汇报（report）会出现在这里。
          </p>
        ) : (
          <ul className="space-y-1.5">
            {items.map((m, idx) => {
              const isFocused = activeFocusIdx === idx
              const railClass =
                m.kind === 'report'
                  ? 'border-l-2 border-l-violet-400'
                  : 'border-l-2 border-l-amber-400'
              return (
                <li
                  key={m.message_id}
                  data-testid="inbox-item"
                  data-focused={isFocused ? 'true' : undefined}
                >
                  <button
                    type="button"
                    onClick={() => {
                      setFocusedIdx(idx)
                      setExpanded((cur) => (cur === m.message_id ? null : m.message_id))
                    }}
                    className={cn(
                      'w-full rounded-xl border border-border-subtle bg-bg-primary/75 px-2.5 py-2 text-left transition-all hover:border-border hover:bg-bg-tertiary/75',
                      railClass,
                      isFocused &&
                        'ring-1 ring-accent/70 shadow-[0_0_0_1px_color-mix(in_srgb,var(--accent)_25%,transparent)]',
                    )}
                  >
                    <div className="flex items-center justify-between gap-2">
                      <span className="flex min-w-0 items-center gap-1.5">
                        <KindTag message={m} />
                        <span className="truncate font-mono text-[12.5px] font-medium text-text-primary">
                          {formatSender(m)}
                        </span>
                      </span>
                      <span
                        className="shrink-0 font-mono text-[11px] tabular-nums text-text-muted"
                        title={`${m.created_at} · ${relativeTime(m.created_at)}`}
                      >
                        {relativeTime(m.created_at)}
                      </span>
                    </div>
                    <p className="mt-1 line-clamp-2 text-xs text-text-secondary">{messageSummary(m)}</p>
                    {m.correlation_id && (
                      <div className="mt-1 flex items-center gap-1 font-mono text-[9.5px] text-text-muted">
                        <span className="rounded bg-bg-tertiary/80 px-1 py-px">
                          corr:{m.correlation_id.slice(0, 12)}
                        </span>
                      </div>
                    )}
                  </button>
                  {expanded === m.message_id ? (
                    <div className="mt-1.5 space-y-2">
                      {(() => {
                        const rawQs = (m.payload as { questions?: unknown } | undefined)?.questions
                        const hasStructuredQuestions = m.kind === 'ask_user' && Array.isArray(rawQs) && rawQs.length > 0
                        if (hasStructuredQuestions) {
                          return (
                            <>
                              <StructuredCard message={m} onAnswer={onAnswer} onDecide={onDecide} />
                              <div className="flex justify-end">
                                <button
                                  type="button"
                                  data-testid="inbox-delete"
                                  disabled={busy === m.message_id || bulkBusy}
                                  onClick={() => void deleteOne(m.message_id)}
                                  className="cursor-pointer rounded px-1.5 py-0.5 text-[11px] text-destructive/80 hover:bg-destructive/10 hover:text-destructive disabled:opacity-50"
                                  title="删除这条（不可恢复）"
                                >
                                  删除此卡
                                </button>
                              </div>
                            </>
                          )
                        }
                        return (
                          <>
                            <div className="flex flex-wrap items-center gap-1.5">
                              {ACTIONS.map(({ action, label, keycap }) => (
                                <button
                                  key={action}
                                  type="button"
                                  data-testid={`inbox-${action}`}
                                  disabled={busy === m.message_id}
                                  onClick={() => void act(m.message_id, action)}
                                  className="inline-flex cursor-pointer items-center gap-1 rounded-md border border-border px-2 py-0.5 text-[11px] text-text-secondary transition-colors hover:bg-bg-tertiary disabled:opacity-50"
                                >
                                  <span>{label}</span>
                                  <kbd className="rounded bg-bg-tertiary px-1 font-mono text-[9px] text-text-muted">
                                    {keycap}
                                  </kbd>
                                </button>
                              ))}
                              <button
                                type="button"
                                data-testid="inbox-delete"
                                disabled={busy === m.message_id || bulkBusy}
                                onClick={() => void deleteOne(m.message_id)}
                                className="cursor-pointer rounded-md border border-destructive/30 px-2 py-0.5 text-[11px] text-destructive hover:bg-destructive/10 disabled:opacity-50"
                                title="删除这条（不可恢复）"
                              >
                                删除
                              </button>
                              {m.kind === 'ask_user' ? (
                                <>
                                  <input
                                    data-testid="inbox-answer-input"
                                    value={draft[m.message_id] ?? ''}
                                    onChange={(e) =>
                                      setDraft((cur) => ({ ...cur, [m.message_id]: e.target.value }))
                                    }
                                    placeholder="回答内容"
                                    className="min-w-0 flex-1 rounded-md border border-border bg-bg-primary px-2 py-0.5 text-[11px] text-text-primary"
                                  />
                                  <button
                                    type="button"
                                    data-testid="inbox-answer"
                                    disabled={busy === m.message_id}
                                    onClick={() => void act(m.message_id, 'answer')}
                                    className="cursor-pointer rounded-md border border-border px-2 py-0.5 text-[11px] text-text-secondary hover:bg-bg-tertiary disabled:opacity-50"
                                  >
                                    回答
                                  </button>
                                </>
                              ) : null}
                            </div>
                            <StructuredCard message={m} onAnswer={onAnswer} onDecide={onDecide} />
                          </>
                        )
                      })()}
                    </div>
                  ) : null}
                </li>
              )
            })}
          </ul>
        )}
      </div>
    </aside>
  )
}
