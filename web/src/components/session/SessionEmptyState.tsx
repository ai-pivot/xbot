/**
 * SessionEmptyState — shown when the (filtered) session list has no rows.
 *
 * Distinguishes "no sessions at all" from "no search match" so the user gets
 * an actionable hint — including a 1-click jump into the Session Time Machine
 * full-text Deep Search when a local filter finds nothing.
 */
import { History, Inbox, Search } from 'lucide-react'

import { dispatchOpenSessionTimeMachine } from '@/lib/sessionEvents'
import { useI18n } from '@/providers/i18n'

interface SessionEmptyStateProps {
  /** True when there are zero sessions (vs. a search that matched nothing). */
  emptyList: boolean
  /** Current search query so the user can escalate into Deep Search in 1 click. */
  searchQuery?: string
}

export function SessionEmptyState({ emptyList, searchQuery }: SessionEmptyStateProps) {
  const { t } = useI18n()
  return (
    <div
      className="flex h-full flex-col items-center justify-center gap-3 px-6 text-center"
      style={{ color: 'var(--text-muted)' }}
    >
      <div className="flex size-12 items-center justify-center rounded-2xl bg-bg-tertiary/40 ring-1 ring-border/40">
        {emptyList ? <Inbox className="size-5 opacity-50" /> : <Search className="size-5 opacity-50" />}
      </div>
      <p className="max-w-[220px] text-xs leading-relaxed opacity-80">
        {emptyList ? t('session.empty') : t('session.noResults')}
      </p>
      {!emptyList && searchQuery?.trim() && (
        <button
          type="button"
          onClick={() => dispatchOpenSessionTimeMachine({ initialQuery: searchQuery.trim(), deep: true })}
          className="inline-flex items-center gap-1.5 rounded-full border border-accent/35 bg-accent/10 px-3 py-1 text-[11px] font-medium text-accent transition-colors hover:bg-accent/18"
        >
          <History className="size-3.5" />
          <span>{t('session.timeMachineDeep')}</span>
        </button>
      )}
    </div>
  )
}
