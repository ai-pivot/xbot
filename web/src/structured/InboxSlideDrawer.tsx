/**
 * InboxSlideDrawer — 非侵入式右侧滑出收件箱抽屉（V3）。
 *
 * 用户在对话中点击侧栏待拍板提示条即可直接在右侧打开抽屉完成提问作答/汇报批复，
 * 无需整页跳转到 `/structured` 丢失当前对话上下文；底部仍保留 `/structured` 独立全屏深链。
 */
import { useCallback, useEffect, useMemo } from 'react'
import { Link } from 'react-router-dom'

import { useSessionStore } from '@/hooks/useSessionStore'
import { Inbox } from './Inbox'
import { answerStructuredMessage, appendStructuredMessage } from './api'
import { refreshInbox } from './inboxStore'
import type { AnswerFn, DecideFn } from './StructuredCards'

export function InboxSlideDrawer({
  open,
  onClose,
}: {
  open: boolean
  onClose: () => void
}) {
  const { activeSession, bumpHistoryEpoch } = useSessionStore()
  const scope = useMemo(
    () => ({
      channel: activeSession?.channel ?? 'web',
      chat_id: activeSession?.chatID ?? '',
    }),
    [activeSession?.channel, activeSession?.chatID],
  )

  useEffect(() => {
    if (!open) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.preventDefault()
        onClose()
      }
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [open, onClose])

  const onAnswer = useCallback<AnswerFn>(
    async (correlationId, answers, cancelled) => {
      await answerStructuredMessage({
        correlation_id: correlationId,
        answers,
        cancelled,
        channel: scope.channel,
        chat_id: scope.chat_id,
      })
      bumpHistoryEpoch()
      void refreshInbox()
    },
    [scope, bumpHistoryEpoch],
  )

  const onDecide = useCallback<DecideFn>(
    async (target, verdict, comments) => {
      await appendStructuredMessage({
        kind: 'decision',
        reply_to: String(target.message_id),
        payload: {
          verdict,
          ...(comments ? { comment: comments } : {}),
        },
        channel: scope.channel,
        chat_id: scope.chat_id,
      })
      bumpHistoryEpoch()
      void refreshInbox()
    },
    [scope, bumpHistoryEpoch],
  )

  if (!open) return null

  const deepLink = scope.chat_id
    ? `/structured?channel=${encodeURIComponent(scope.channel)}&chat_id=${encodeURIComponent(scope.chat_id)}`
    : '/structured'

  return (
    <div
      data-testid="inbox-slide-drawer"
      className="fixed inset-0 z-40 flex justify-end"
      role="dialog"
      aria-label="收件箱抽屉"
    >
      <div
        aria-hidden
        onClick={onClose}
        className="flex-1 bg-black/15 backdrop-blur-[1px] transition-opacity"
      />
      <div className="flex h-full w-full max-w-[390px] flex-col border-l border-border bg-bg-elevated shadow-[var(--shadow-elevated)]">
        <div className="min-h-0 flex-1 [&>aside]:h-full [&>aside]:w-full [&>aside]:border-l-0 [&>aside]:bg-bg-elevated">
          <Inbox scope={scope} onAnswer={onAnswer} onDecide={onDecide} onClose={onClose} />
        </div>
        <div className="flex h-9 shrink-0 items-center justify-between border-t border-border-subtle bg-bg-elevated px-3.5 text-[11px] text-text-muted">
          <span>Esc 关闭抽屉</span>
          <Link
            to={deepLink}
            onClick={onClose}
            className="text-accent hover:underline"
          >
            在独立全屏页打开 (/structured) →
          </Link>
        </div>
      </div>
    </div>
  )
}
