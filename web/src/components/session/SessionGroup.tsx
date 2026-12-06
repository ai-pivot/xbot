/**
 * SessionGroup — titled collapsible horizon bucket in Chrono-Stream / Projects / Status.
 */
import { ChevronRight } from 'lucide-react'
import { cn } from '@/lib/utils'
import { useI18n } from '@/providers/i18n'
import { parseMonthBucketKey, sameSession, sessionKey } from '@/lib/session-grouping'
import type { SessionCategory, SessionInfo, SessionSelector } from '@/types/shared'
import type { ExportFormat } from '@/components/agent/api'
import { SessionItem } from './SessionItem'
import { childrenForParent } from './session-tree'
import { AnimatedCollapse } from '@/components/ui/animated-collapse'

export function SessionGroupHeaderButton({
  groupKey,
  category,
  count,
  open,
  onToggle,
}: {
  groupKey: string
  category: SessionCategory
  count: number
  open: boolean
  onToggle: () => void
}) {
  const { t } = useI18n()
  const title = formatSessionGroupTitle(groupKey, category, t)
  const isLive = category === 'time' && groupKey === 'live'

  return (
    <button
      type="button"
      data-group-header={groupKey}
      onClick={onToggle}
      aria-expanded={open}
      className="flex w-full items-center gap-1.5 rounded-lg px-2 py-1.5 text-[10.5px] font-semibold uppercase tracking-wider transition-colors hover:bg-bg-tertiary/45 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-app-accent/50"
      style={{ color: isLive ? 'var(--status-running)' : 'var(--text-muted)' }}
    >
      <ChevronRight className={cn('size-3 shrink-0 transition-transform duration-200', open && 'rotate-90')} />
      {isLive && (
        <span
          aria-hidden
          className="size-1.5 shrink-0 rounded-full animate-pulse"
          style={{ backgroundColor: 'var(--status-running)' }}
        />
      )}
      <span
        className="truncate"
        title={category === 'path' && groupKey !== '__unset__' ? groupKey : undefined}
      >
        {title}
      </span>
      <span
        className="ml-auto rounded-full bg-bg-tertiary/80 px-1.5 py-px text-[9.5px] font-medium tabular-nums"
        style={{ color: 'var(--text-muted)' }}
      >
        {count}
      </span>
    </button>
  )
}

interface SessionGroupProps {
  groupKey: string
  category: SessionCategory
  sessions: SessionInfo[]
  open: boolean
  onToggle: () => void
  starredIds: string[]
  unreadIds: string[]
  activeSession: SessionSelector | null
  onSelect: (id: string, channel: string) => void
  onToggleStar: (id: string) => void
  onRename: (session: SessionInfo) => void
  onDelete: (session: SessionInfo) => void
  onFork?: (session: SessionInfo) => void
  onArchive?: (session: SessionInfo, archived: boolean) => void
  onExport?: (session: SessionInfo, format: ExportFormat) => void
  onExportOptions?: (session: SessionInfo) => void
  multiSelectMode?: boolean
  selectedIds?: Set<string>
  pendingAskIds?: Set<string>
  onToggleSelect?: (key: string, shiftKey: boolean) => void
  onDragStartItem?: (key: string) => void
  onDropItem?: (targetKey: string) => void
}

export function SessionGroup({
  groupKey,
  category,
  sessions,
  open,
  onToggle,
  starredIds,
  unreadIds,
  activeSession,
  onSelect,
  onToggleStar,
  onRename,
  onDelete,
  onFork,
  onArchive,
  onExport,
  onExportOptions,
  multiSelectMode = false,
  selectedIds,
  pendingAskIds,
  onToggleSelect,
  onDragStartItem,
  onDropItem,
}: SessionGroupProps) {
  const starred = new Set(starredIds)
  const unreadSet = new Set(unreadIds)

  return (
    <section className="flex flex-col">
      <SessionGroupHeaderButton
        groupKey={groupKey}
        category={category}
        count={sessions.length}
        open={open}
        onToggle={onToggle}
      />
      <AnimatedCollapse open={open} lazy>
        <div className="flex flex-col gap-0.5">
          {sessions.map((s) => (
            <div key={sessionKey(s)} className="flex flex-col gap-0.5">
              <SessionItem
                session={s}
                starred={starred.has(sessionKey(s))}
                unread={unreadSet.has(sessionKey(s))}
                pendingAsk={pendingAskIds?.has(sessionKey(s)) ?? false}
                active={sameSession(activeSession, s)}
                onSelect={(id) => onSelect(id, s.channel)}
                onToggleStar={onToggleStar}
                onRename={onRename}
                onDelete={onDelete}
                onFork={onFork}
                onArchive={onArchive}
                onExport={onExport}
                onExportOptions={onExportOptions}
                multiSelectMode={multiSelectMode}
                selected={selectedIds?.has(sessionKey(s)) ?? false}
                onToggleSelect={onToggleSelect}
                onDragStartItem={onDragStartItem}
                onDropItem={onDropItem}
              />
              {childrenForParent(s)
                .filter(isVisibleSubAgentRow)
                .map((sa) => (
                  <SubAgentTreeItem
                    multiSelectMode={multiSelectMode}
                    key={sessionKey(sa)}
                    session={sa}
                    activeSession={activeSession}
                    depth={1}
                    onSelect={(id, channel) => onSelect(id, channel)}
                    onRename={onRename}
                    onDelete={onDelete}
                  />
                ))}
            </div>
          ))}
        </div>
      </AnimatedCollapse>
    </section>
  )
}

function SubAgentTreeItem({
  multiSelectMode,
  session,
  activeSession,
  depth,
  onSelect,
  onRename,
  onDelete,
}: {
  multiSelectMode: boolean
  session: SessionInfo
  activeSession: SessionSelector | null
  depth: number
  onSelect: (id: string, channel: string) => void
  onRename: (session: SessionInfo) => void
  onDelete: (session: SessionInfo) => void
}) {
  return (
    <>
      <SessionItem
        session={session}
        starred={false}
        unread={false}
        active={sameSession(activeSession, session)}
        isSubAgent
        multiSelectMode={multiSelectMode}
        depth={depth}
        onSelect={(id) => onSelect(id, session.channel)}
        onToggleStar={() => undefined}
        onRename={onRename}
        onDelete={onDelete}
      />
      {childrenForParent(session)
        .filter(isVisibleSubAgentRow)
        .map((child) => (
          <SubAgentTreeItem
            multiSelectMode={multiSelectMode}
            key={sessionKey(child)}
            session={child}
            activeSession={activeSession}
            depth={depth + 1}
            onSelect={onSelect}
            onRename={onRename}
            onDelete={onDelete}
          />
        ))}
    </>
  )
}

function isVisibleSubAgentRow(session: SessionInfo): boolean {
  return session.historical !== true
}

export function formatSessionGroupTitle(
  key: string,
  category: SessionCategory,
  t: (k: string, p?: Record<string, string | number>) => string,
): string {
  switch (category) {
    case 'time': {
      const month = parseMonthBucketKey(key)
      if (month) {
        return t('time.monthFormat', { year: month.year, month: month.month })
      }
      return t(`time.${key}`)
    }
    case 'status':
      return t(`session.status.${statusKey(key)}`)
    case 'path':
      return key === '__unset__' ? t('session.unsetWorkPath') : basename(key)
  }
}

export function basename(path: string): string {
  if (path === '/' || /^[A-Za-z]:[\\/]$/.test(path)) return path
  const slash = Math.max(path.lastIndexOf('/'), path.lastIndexOf('\\'))
  return slash >= 0 ? path.slice(slash + 1) : path
}

function statusKey(s: string): 'running' | 'waiting' | 'pending' | 'unread' | 'idle' | 'error' {
  if (s === 'waiting_input') return 'waiting'
  return s as 'running' | 'pending' | 'unread' | 'idle' | 'error'
}
