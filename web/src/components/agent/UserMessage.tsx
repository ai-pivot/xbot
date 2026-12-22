/**
 * UserMessage — renders one committed user message (Spec 4 §3.5, Spec C §2).
 *
 * Right-aligned bubble. Content is rendered through the same MarkdownRenderer
 * as Agent output (no pre-wrap wrapper), ensuring identical markdown rendering.
 *
 * Rewind is now inline-edit mode (Spec C §2):
 *   - Pencil icon instead of RotateCcw
 *   - Click → message becomes an editable textarea (full-width, like MessageInput)
 *   - Confirm (Check) → calls onRewind with edited content
 *   - Cancel (X) → restores original message
 *   - Only one message can be edited at a time (editingMessageId prop)
 *   - Edit container inherits the display height as min-height to prevent jitter
 */
import { memo, useEffect, useMemo, useRef, useState } from 'react'
import { Archive, Check, ChevronRight, Clock, Copy, Loader2, Pencil, X } from 'lucide-react'

import { CopyTarget } from './MessageActions'
import type { ChatMessage } from '@/types/shared'
import { HandoffDocumentView, HandoffReaderModal } from './HandoffDocumentView'
import { parseHandoffDocument } from './handoffParser'
import { MarkdownRenderer } from './MarkdownRenderer'
import { parseResponseAnnotations, ResponseAnnotations } from './ResponseAnnotations'
import { Button } from '@/components/ui/button'
import { useI18n } from '@/providers/i18n'
import { useSendKeyMode, isSendKey } from '@/hooks/useSendKeyMode'
import { useIsTouch } from '@/hooks/useIsMobile'
import { cn } from '@/lib/utils'

interface UserMessageProps {
  content: string
  /** Rewind callback — now receives the edited content string. */
  onRewind?: (editedContent: string) => void
  /** Whether this message is currently being edited. */
  isEditing?: boolean
  /** Callback to enter edit mode (sets editingMessageId). */
  onStartEdit?: () => void
  /** Callback to exit edit mode (clears editingMessageId). */
  onEndEdit?: () => void
  /** Whether editing is disabled (another message is being edited). */
  editDisabled?: boolean
  /** True while the message is being sent (shows a spinner). */
  sending?: boolean
  /** True when the message was admitted while the chat was already busy —
   *  it is queued and will be processed after the current turn completes. */
  queued?: boolean
  /** True when injected by bg notification (renders 🔔 badge + muted style). */
  isNotification?: boolean
}

export const UserMessage = memo(function UserMessage({
  content,
  onRewind,
  isEditing = false,
  onStartEdit,
  onEndEdit,
  editDisabled = false,
  sending = false,
  queued = false,
  isNotification = false,
}: UserMessageProps) {
  const { t } = useI18n()
  const { mode: sendKeyMode } = useSendKeyMode()
  const isTouch = useIsTouch()
  const [editValue, setEditValue] = useState(content)
  const editRef = useRef<HTMLTextAreaElement>(null)
  const displayRef = useRef<HTMLDivElement>(null)
  const [editMinHeight, setEditMinHeight] = useState<number | null>(null)
  const [copied, setCopied] = useState(false)
  const annotatedMessage = useMemo(() => isNotification ? null : parseResponseAnnotations(content), [content, isNotification])

  // "已复制"提示 1200ms 后自动消失 —— 定时器必须由组件自己持有、卸载时清掉。
  // 2026-10-30 回归：原先裸调 `window.setTimeout(() => setCopied(false), 1200)`，
  // 组件在 1200ms 内卸载（虚拟滚动回收旧消息 / 切会话）后回调仍在跑；
  // 测试环境 teardown 之后 jsdom 的 `window` 已销毁 ⇒ 回调里访问 window 抛
  // `ReferenceError: window is not defined` 的**未捕获异常**：用例全过但 vitest
  // 退出码非 0，把所有人的 pre-commit 一起拦下。
  const copyResetTimer = useRef<ReturnType<typeof setTimeout> | null>(null)
  // 剪贴板 `writeText` 是 promise：组件可能在 resolve 之前就卸载了，
  // 那种情况下不许再 setState、也不许再起 timer（否则等于把泄漏换个入口）。
  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      if (copyResetTimer.current !== null) {
        clearTimeout(copyResetTimer.current)
        copyResetTimer.current = null
      }
    }
  }, [])

  // 复制这条 user 消息（2026-09-16 用户报告：手机上没有任何复制 user msg 的入口）。
  // 触屏上"长按"会被原生文本选择抢走手势（同一版也修了 useLongPress 的抖动误判），
  // 但可靠的做法是给一个**看得见、点得到**的按钮：isTouch 时常显 + 44px 命中区。
  const handleCopy = () => {
    const text = content ?? ''
    const clip = navigator.clipboard
    if (!text || !clip?.writeText) return
    void clip.writeText(text).then(
      () => {
        if (!mountedRef.current) return
        setCopied(true)
        // 连点时先清旧 timer 再起新的：任何时刻最多只有一个待触发的复位定时器。
        if (copyResetTimer.current !== null) clearTimeout(copyResetTimer.current)
        copyResetTimer.current = setTimeout(() => {
          copyResetTimer.current = null
          setCopied(false)
        }, 1200)
      },
      () => {
        /* 无剪贴板权限（非安全上下文）时静默 */
      },
    )
  }

  const [handoffModalOpen, setHandoffModalOpen] = useState(false)

  // Compact-marker messages ("[Compacted context]\n<summary>") are rendered as
  // a collapsed placeholder so the potentially-huge summary never dominates the
  // visible history or visually overlaps the messages that follow it. The full
  // handoff document stays available via the toggle and full-screen reader.
  const compactDoc = useMemo(() => {
    const trimmed = content.trimStart()
    if (!trimmed.startsWith('[Compacted context]')) return null
    return parseHandoffDocument(content)
  }, [content])

  // Capture display height before entering edit mode to prevent height jitter.
  // CLAMPED to the textarea's own cap (300px + container padding): a tall
  // rendered message (long pasted content) used to set minHeight to its FULL
  // display height, while the auto-resizing textarea inside caps at 300px —
  // the edit box became extremely tall with the editable text squeezed into
  // the top strip (user-reported bug).
  const EDIT_BOX_MAX = 318 // 300 (textarea cap) + py-2×2 (16) + border×2 (2)
  const handleStartEdit = () => {
    const el = displayRef.current
    if (el) {
      setEditMinHeight(Math.min(el.offsetHeight, EDIT_BOX_MAX))
    }
    onStartEdit?.()
  }

  // Reset edit value when entering edit mode
  useEffect(() => {
    if (isEditing) {
      setEditValue(content)
      // Focus and move cursor to end
      requestAnimationFrame(() => {
        const el = editRef.current
        if (el) {
          el.focus()
          el.setSelectionRange(el.value.length, el.value.length)
        }
      })
    }
  }, [isEditing, content])

  // Auto-resize the edit textarea
  useEffect(() => {
    if (!isEditing) return
    const el = editRef.current
    if (!el) return
    el.style.height = 'auto'
    el.style.height = `${Math.min(el.scrollHeight, 300)}px`
  }, [isEditing, editValue])

  const handleConfirm = () => {
    const edited = editValue.trim()
    if (!edited) {
      onEndEdit?.()
      return
    }
    // Rewind even when content is unchanged — the user confirmed the rewind
    // action by clicking Check, not Cancel (X).
    onRewind?.(edited)
  }

  const handleCancel = () => {
    setEditValue(content)
    onEndEdit?.()
  }

  const handleKeyDown = (e: React.KeyboardEvent<HTMLTextAreaElement>) => {
    if (isSendKey(e, sendKeyMode)) {
      e.preventDefault()
      handleConfirm()
    }
    if (e.key === 'Escape') {
      e.preventDefault()
      handleCancel()
    }
  }

  if (isEditing) {
    return (
      <div className="px-1">
        <div className="flex w-full flex-col items-end gap-1">
          <div
            className="w-full rounded-lg border border-accent/60 bg-bg-elevated px-3.5 py-2 shadow-[var(--shadow-md),var(--ring-accent-soft)]"
            style={{ minHeight: editMinHeight ?? undefined }}
          >
            <textarea
              ref={editRef}
              value={editValue}
              onChange={(e) => setEditValue(e.target.value)}
              onKeyDown={handleKeyDown}
              className="w-full resize-none bg-transparent text-sm text-text-primary focus:outline-none"
              style={{ minHeight: '52px' }}
            />
          </div>
          <div className="flex items-center gap-1">
            <Button
              type="button"
              variant="ghost"
              size="icon-xs"
              aria-label={t('agent.confirmEdit')}
              onClick={handleConfirm}
              className="size-6 text-accent hover:bg-accent/10"
            >
              <Check className="size-3.5" />
            </Button>
            <Button
              type="button"
              variant="ghost"
              size="icon-xs"
              aria-label={t('agent.cancelEdit')}
              onClick={handleCancel}
              className="size-6 hover:bg-destructive/10 hover:text-destructive"
            >
              <X className="size-3.5" />
            </Button>
          </div>
        </div>
      </div>
    )
  }

  if (compactDoc) {
    return (
      <div className="flex justify-center px-1 py-1">
        <details className="group w-full max-w-[92%] rounded-xl border border-dashed border-border bg-bg-secondary/90 px-3 py-2">
          <summary className="flex cursor-pointer select-none items-center gap-1.5 text-xs text-text-muted">
            <ChevronRight className="size-3 shrink-0 transition-transform group-open:rotate-90" />
            <Archive className="size-3.5 shrink-0 text-accent/80" />
            <span className="font-medium text-text-secondary">{t('agent.compacted')}</span>
            {compactDoc.isHandoff && (
              <span className="rounded-full border border-accent/30 bg-accent/10 px-1.5 py-px font-mono text-[9px] font-semibold uppercase tracking-wider text-accent">
                Handoff
              </span>
            )}
            <span className="text-text-muted/60">·</span>
            <span className="truncate font-mono text-[11px]">{compactDoc.title}</span>
          </summary>
          {compactDoc.rawBody && (
            <div className="mt-2.5">
              <HandoffDocumentView
                doc={compactDoc}
                anchorLabel="SESSION CHECKPOINT"
                onOpenModal={() => setHandoffModalOpen(true)}
              />
            </div>
          )}
        </details>
        {compactDoc.rawBody && (
          <HandoffReaderModal
            open={handoffModalOpen}
            doc={compactDoc}
            anchorLabel="SESSION CHECKPOINT"
            onClose={() => setHandoffModalOpen(false)}
          />
        )}
      </div>
    )
  }

  return (
    <div className="flex justify-end px-1">
      <div className="group flex min-w-0 max-w-[85%] flex-col items-end gap-1">
        {isNotification && (
          <span className="text-xs text-text-muted">🔔 Notification</span>
        )}
        {/* ⚠️ `max-w-full` 必须挂在**这个**包裹层上（它是列 flex 容器里的 flex 子项，
            宽度由 fit-content 决定 ⇒ 气泡自己的 `max-w-full` 是相对它算的）。
            子项是"内容定宽"时气泡的 `max-w-full` 等于虚空约束（100% 的内容宽度），
            2026-09-20 P0 通知气泡溢出正是这条链断在这里。 */}
        <CopyTarget
          kind="message"
          className="max-w-full"
          message={{ role: 'user', content } as unknown as ChatMessage}
        >
        <div
          ref={displayRef}
          data-testid="user-bubble"
          className={cn(
            // 2026-09-16 用户报告：手机上 user msg 宽度会超出屏幕。
            // 三层约束：气泡自身不许超出（min-w-0/max-w-full）、长 token 必须可断
            // （wrap-anywhere，见下）、Markdown 产出的任意宽子元素（宽表格/图片/pre/长 URL）
            // 也不许超出（[&_*]:max-w-full）——超宽的它们各自滚动，而不是把气泡撑出屏幕。
            //
            // ⚠️ 2026-09-20（P0 通知气泡越界）：必须是 `wrap-anywhere`（overflow-wrap: anywhere），
            // **不能**用 `break-words`（overflow-wrap: break-word）。`break-word` 在**布局时**会
            // 断长词，但按规范**不参与 intrinsic size（min-content）计算**；而本气泡的宽度由
            // 「列 flex 容器（items-end ⇒ 子项不 stretch）+ CopyTarget 这个 flex 子项的
            // fit-content」决定 —— fit-content = max(min-content, min(可用宽度, max-content))，
            // min-content 被最长不可断 token 顶到 620px ⇒ 子项比容器（85% = 297px）还宽，
            // 气泡再 `max-w-full`（=100% 的父项）也只好跟着 620px ⇒ 手机上左右两端被裁。
            // `anywhere` 才会把软换行机会计入 min-content ⇒ min-content 收缩 ⇒ 整条链正常收敛。
            // （同一个道理的先例：tiptap composer 的 `.ProseMirror.xbot-editor{}` 用 anywhere。）
            'relative min-w-0 max-w-full wrap-anywhere [&_*]:max-w-full rounded-[16px] rounded-br-[4px] px-4 py-2.5',
            // 触屏：禁用原生文本选择与 iOS 长按 callout —— 长按归我们的复制菜单，且原生
            // 蓝色选中控件在虚拟滚动容器里位置不受我们控制（用户 2026-09-16 报告「位置根本不对」）。
            isTouch ? 'select-none [-webkit-touch-callout:none]' : '',
            isNotification
              ? 'border border-border bg-bg-secondary text-text-muted shadow-[var(--shadow-sm)]'
              : 'v4-user-bubble border',
          )}
        >
          {isNotification ? (
            /* 系统通知是机器文本（后台任务命令 + 输出），**必须原样呈现**：
               曾用 MarkdownRenderer，命令里成对的 `$`（如 `echo A=$?; … $D/x`）被 remark-math
               当数学公式交给 KaTeX，而 KaTeX 的 .katex-html 是 white-space:nowrap ⇒ 内容不换行，
               盒子被 max-w-full 限住也没用 ⇒ 手机上整页横向溢出。机器文本不走 markdown 解析。 */
            <div className="whitespace-pre-wrap wrap-anywhere">{content}</div>
          ) : (
            <>
              {annotatedMessage && (
                <div className={annotatedMessage.body ? 'mb-2' : undefined}>
                  <ResponseAnnotations annotations={annotatedMessage.annotations} />
                </div>
              )}
              {(!annotatedMessage || annotatedMessage.body) && (
                <MarkdownRenderer content={(annotatedMessage ? annotatedMessage.body : content) || ' '} />
              )}
            </>
          )}
          {sending && (
            <div className="mt-1.5 flex items-center gap-1.5 text-xs text-text-muted">
              <Loader2 className="size-3 animate-spin" />
              <span>{t('agent.sending')}</span>
            </div>
          )}
          {!sending && queued && (
            <div className="mt-1.5 flex items-center gap-1.5 text-xs text-text-muted">
              <Clock className="size-3" />
              <span>{t('agent.queued')}</span>
            </div>
          )}
        </div>
        </CopyTarget>
        <div className="flex items-center gap-0.5 transition-opacity duration-150">
          <Button
            type="button"
            variant="ghost"
            size="icon-xs"
            aria-label={copied ? t('agent.tool.copied') : t('agent.tool.copy')}
            title={copied ? t('agent.tool.copied') : t('agent.tool.copy')}
            onClick={handleCopy}
            className={cn(
              'rounded-lg transition-all',
              // 触屏：常显 + 44px 命中区（hover 不存在，hover 显形的小按钮手机上点不到）。
              isTouch ? 'h-9 w-9 opacity-100' : 'h-6 w-6 opacity-45 group-hover:opacity-85 hover:opacity-100',
              copied && 'text-success',
            )}
          >
            {copied ? <Check className="size-3.5" /> : <Copy className="size-3.5" />}
          </Button>
          {onRewind && onStartEdit && (
            <Button
              type="button"
              variant="ghost"
              size="icon-xs"
              aria-label={t('agent.editAndRewind')}
              title={t('agent.editAndRewind')}
              disabled={editDisabled}
              className={cn(
                'rounded-lg transition-all',
                // 触屏：常显 + 44px 命中区（hover 不存在，半透明小按钮难命中）。
                isTouch ? 'h-9 w-9 opacity-100' : 'h-6 w-6',
                editDisabled
                  ? 'opacity-20 cursor-not-allowed'
                  : isTouch ? undefined : 'opacity-45 group-hover:opacity-85 hover:opacity-100',
              )}
              onClick={handleStartEdit}
            >
              <Pencil className="size-3.5" />
            </Button>
          )}
        </div>
      </div>
    </div>
  )
})
