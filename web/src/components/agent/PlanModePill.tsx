import { useCallback, useEffect, useState } from 'react'
import { Compass } from 'lucide-react'
import { toast } from 'sonner'

import { backendFetch } from '@/lib/api'
import { cn } from '@/lib/utils'

export type SessionExecutionMode = 'normal' | 'plan' | 'autonomous'

export function PlanModePill({
  channel,
  chatID,
}: {
  channel: string
  chatID: string
}) {
  const [mode, setMode] = useState<SessionExecutionMode>('normal')
  const [busy, setBusy] = useState(false)

  useEffect(() => {
    if (!chatID) return
    let cancelled = false
    const qs = new URLSearchParams({ channel: channel || 'web', chat_id: chatID })
    void backendFetch(`/api/session/mode?${qs.toString()}`, { credentials: 'include' })
      .then(async (res) => {
        if (!res.ok) return
        const data = (await res.json()) as { mode?: SessionExecutionMode }
        if (!cancelled && data?.mode) setMode(data.mode)
      })
      .catch(() => {
        // Ignore transient fetch errors
      })
    return () => {
      cancelled = true
    }
  }, [channel, chatID])

  const toggle = useCallback(async () => {
    if (!chatID || busy) return
    const next: SessionExecutionMode = mode === 'plan' ? 'normal' : 'plan'
    setBusy(true)
    try {
      const res = await backendFetch('/api/session/mode', {
        method: 'POST',
        credentials: 'include',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ channel: channel || 'web', chat_id: chatID, mode: next }),
      })
      if (!res.ok) throw new Error(`HTTP ${res.status}`)
      setMode(next)
      toast.success(next === 'plan' ? '已开启 Plan Mode（只读规划）' : '已退出 Plan Mode（恢复正常编辑）')
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '切换模式失败')
    } finally {
      setBusy(false)
    }
  }, [busy, channel, chatID, mode])

  const isPlan = mode === 'plan'

  return (
    <button
      type="button"
      data-testid="plan-mode-pill"
      disabled={busy}
      onClick={() => void toggle()}
      title={isPlan ? 'Plan Mode 已开启（只读规划，点击恢复正常编辑）' : '点击进入 Plan Mode（只读规划）'}
      className={cn(
        'inline-flex h-7 shrink-0 cursor-pointer items-center gap-1 rounded-lg border px-2 text-[11px] font-medium transition-all disabled:opacity-50',
        isPlan
          ? 'border-indigo-500/45 bg-indigo-500/14 text-indigo-600 shadow-2xs dark:text-indigo-300'
          : 'border-transparent text-text-muted hover:border-border-subtle hover:bg-bg-tertiary/75 hover:text-text-primary',
      )}
    >
      <Compass className="size-3.5 shrink-0" />
      <span>Plan</span>
    </button>
  )
}
