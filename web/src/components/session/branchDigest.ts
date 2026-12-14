import type { LineageNode, RewindSibling } from '@/types/shared'

type DigestLike = Pick<
  LineageNode | RewindSibling,
  'tenant_id' | 'chat_id' | 'label' | 'custom_label' | 'preview' | 'first_user_text' | 'first_assistant_text' | 'own_turn_count' | 'has_reply' | 'last_active_ns'
>

/**
 * Primary scannable title for a rewind/fork branch:
 * custom user label > first divergent prompt > label > preview > fallback #id.
 */
export function branchDisplayTitle(b: DigestLike): string {
  const custom = b.custom_label?.trim()
  if (custom) return custom
  const firstU = b.first_user_text?.trim()
  if (firstU) return firstU
  const lbl = b.label?.trim()
  if (lbl) return lbl
  const prev = b.preview?.trim()
  if (prev) return prev
  return `Branch #${b.tenant_id}`
}

/**
 * Secondary preview line that differentiates branches even when the user
 * re-sent the exact same prompt (e.g. two retries of "你好").
 */
export function branchReplySummary(b: DigestLike, isZh: boolean): string {
  const reply = b.first_assistant_text?.trim()
  if (reply) return reply
  const turns = b.own_turn_count ?? 0
  if (turns === 0) {
    return isZh ? '尚未发送新消息' : 'No new turns yet'
  }
  if (b.has_reply === false) {
    return isZh ? '未收到回复或已中断' : 'No reply / interrupted'
  }
  return ''
}

/** Compact relative timestamp from nanosecond unix epoch. */
export function formatBranchRelativeTime(ns: number | undefined, isZh: boolean): string {
  if (!ns || ns <= 0) return ''
  const ms = Math.floor(ns / 1_000_000)
  const diffSec = Math.max(0, Math.floor((Date.now() - ms) / 1000))
  if (diffSec < 60) return isZh ? '刚刚' : 'now'
  const diffMin = Math.floor(diffSec / 60)
  if (diffMin < 60) return isZh ? `${diffMin}m` : `${diffMin}m`
  const diffHr = Math.floor(diffMin / 60)
  if (diffHr < 24) return isZh ? `${diffHr}h` : `${diffHr}h`
  const diffDay = Math.floor(diffHr / 24)
  if (diffDay < 30) return isZh ? `${diffDay}d` : `${diffDay}d`
  const d = new Date(ms)
  return `${d.getMonth() + 1}/${d.getDate()}`
}

/** Turn delta badge text (e.g. "+3 轮" / "+3t"). */
export function formatBranchTurnDelta(ownTurns: number | undefined, isZh: boolean): string {
  const n = ownTurns ?? 0
  if (n <= 0) return isZh ? '空分支' : 'empty'
  return isZh ? `+${n} 轮` : `+${n}t`
}
