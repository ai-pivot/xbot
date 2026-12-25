/**
 * MessageItem — the virtualized-list row renderer (Spec 4 §3.4).
 *
 * Dispatches by role to UserMessage / AssistantMessage. The component is
 * memoized with a stable props surface so the virtualizer can keep an item
 * mounted across scroll without re-rendering it. `liveProgress` is passed only
 * for the single streaming item; all others get a stable null.
 *
 * Spec C: UserMessage now carries inline-edit state (editingMessageId).
 */
import { memo } from 'react'

import { AssistantMessage } from './AssistantMessage'
import { isHiddenNotificationEnvelope } from './normalize'
import { SystemEventCard } from './SystemEventCard'
import { UserMessage } from './UserMessage'
import type { ChatMessage, LiveProgress } from '@/types/agent'
import type { LineageNode, RewindSibling, TurnBranchPoint } from '@/types/shared'

interface MessageItemProps {
  message: ChatMessage
  /** Live progress snapshot for the streaming assistant message, else null. */
  liveProgress?: LiveProgress | null
  /** Rewind callback — receives the edited content + the row it belongs to.
   *  ⚠️ 必须由调用方以稳定引用传入（row 由本组件回填）：inline 箭头会让
   *  memo 在**每个流式帧**失效 → 整个虚拟列表可见行全部重渲染
   *  （Trace-20260912T100816：每帧 O(可见行) 的 MessageItem/TurnBody 重入）。 */
  onRewind?: (editedContent: string, row: ChatMessage) => void
  /** Whether this specific message is currently being edited. */
  isEditing?: boolean
  /** Callback to start editing this message (receives the row id). */
  onStartEdit?: (rowId: string) => void
  /** Callback to end editing this message. */
  onEndEdit?: () => void
  /** Whether editing is disabled (another message is being edited). */
  editDisabled?: boolean
  /**
   * 迭代块高度/冻结裁决的作用域（会话身份 + 布局宽度，见 TurnBody）。
   * 必须由调用方传入：它决定"同一内容重挂载时能否复用先前实测高度"。
   */
  heightScope?: string
  /** Preceding user prompt text for completed assistant TurnFooter. */
  promptText?: string
  /** Turn branch point (rewind siblings + child forks) for completed assistant TurnFooter. */
  branchPoint?: TurnBranchPoint
  /** Switch non-destructive rewind timeline branch. */
  onSwitchBranch?: (targetTenantID: number) => void
  onOpenBranchSnapshot?: (sib: RewindSibling, turnID: number) => void
  onRenameBranch?: (targetTenantID: number, label: string) => void | Promise<void>
  onPromoteBranch?: (sib: RewindSibling) => void | Promise<void>
  onDeleteBranch?: (targetTenantID: number) => void | Promise<void>
  /** Navigate to or right-split a child fork session. */
  onOpenFork?: (node: LineageNode, split?: boolean) => void
}

export const MessageItem = memo(function MessageItem({
  message,
  liveProgress,
  onRewind,
  isEditing = false,
  onStartEdit,
  onEndEdit,
  editDisabled = false,
  heightScope,
  promptText,
  branchPoint,
  onSwitchBranch,
  onOpenBranchSnapshot,
  onRenameBranch,
  onPromoteBranch,
  onDeleteBranch,
  onOpenFork,
}: MessageItemProps) {
  if (message.role === 'user') {
    if (message.notification && isHiddenNotificationEnvelope(message.notification)) {
      return null
    }
    if (message.notification || message.isNotification) {
      return (
        <SystemEventCard
          envelope={message.notification}
          fallbackContent={message.content}
        />
      )
    }
    return (
      <UserMessage
        content={message.content}
        onRewind={onRewind ? (editedContent: string) => onRewind(editedContent, message) : undefined}
        isEditing={isEditing}
        onStartEdit={onStartEdit ? () => onStartEdit(message.id) : undefined}
        onEndEdit={onEndEdit}
        editDisabled={editDisabled}
        sending={message.sending}
        queued={message.queued}
        isNotification={false}
      />
    )
  }
  return (
    <AssistantMessage
      message={message}
      progress={liveProgress}
      heightScope={heightScope}
      promptText={promptText}
      branchPoint={branchPoint}
      onSwitchBranch={onSwitchBranch}
      onOpenBranchSnapshot={onOpenBranchSnapshot}
      onRenameBranch={onRenameBranch}
      onPromoteBranch={onPromoteBranch}
      onDeleteBranch={onDeleteBranch}
      onOpenFork={onOpenFork}
    />
  )
})
