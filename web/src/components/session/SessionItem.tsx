/**
 * SessionItem — tactile Chrono-Stream session row with Magnetic Active Pill,
 * 3-bar live equalizer, curved SubAgent tree connector, and hover quick-actions.
 */
import { memo, useState } from 'react'
import { motion } from 'framer-motion'
import {
  Star,
  Pencil,
  Trash2,
  Bot,
  GitBranch,
  Loader2,
  ExternalLink,
  Check,
  Download,
  GitFork,
  Archive,
  ArchiveRestore,
  MoreHorizontal,
} from 'lucide-react'
import {
  ContextMenu,
  ContextMenuContent,
  ContextMenuItem,
  ContextMenuSeparator,
  ContextMenuShortcut,
  ContextMenuSub,
  ContextMenuSubContent,
  ContextMenuSubTrigger,
} from '@/components/ui/context-menu'
import { TouchContextMenuTrigger } from '@/components/ui/TouchContextMenuTrigger'
import { cn } from '@/lib/utils'
import { useI18n } from '@/providers/i18n'
import i18n from '@/i18n'
import { useIsMobile, useIsTouch } from '@/hooks/useIsMobile'
import { parseAgentChatID, sessionKey } from '@/lib/session-grouping'
import type { SessionInfo, SessionStatus } from '@/types/shared'
import type { ExportFormat } from '@/components/agent/api'
import {
  dispatchSessionShortcut,
  openSessionInBrowserTab,
  sessionShortcutAction,
  sessionShortcutLabel,
} from './session-shortcuts'
import { useSessionShortcuts } from '@/hooks/useSessionShortcuts'

export interface SessionItemProps {
  session: SessionInfo
  starred: boolean
  unread: boolean
  active: boolean
  /** True for SubAgent items (indented, curved connector + bot icon). */
  isSubAgent?: boolean
  /** True for pointer-forked main sessions nested beneath a visible parent row. */
  isForkChild?: boolean
  depth?: number
  onSelect: (id: string) => void
  onToggleStar: (id: string) => void
  onRename: (session: SessionInfo) => void
  onDelete: (session: SessionInfo) => void
  onFork?: (session: SessionInfo) => void
  onArchive?: (session: SessionInfo, archived: boolean) => void
  onExport?: (session: SessionInfo, format: ExportFormat) => void
  onExportOptions?: (session: SessionInfo) => void
  multiSelectMode?: boolean
  pendingAsk?: boolean
  selected?: boolean
  onToggleSelect?: (key: string, shiftKey: boolean) => void
  onDragStartItem?: (key: string) => void
  onDropItem?: (targetKey: string) => void
  /**
   * When true, SessionList provides a single list-level Radix ContextMenu
   * instead of mounting a Radix ContextMenu tree per row.
   */
  disableRowContextMenu?: boolean
  /** Notifies the singleton ContextMenu owner which row was targeted. */
  onContextTarget?: (session: SessionInfo, isSubAgent: boolean) => void
  /** Opens the singleton ContextMenu via the row's quick-action "⋯" button. */
  onOpenRowMenu?: (session: SessionInfo, isSubAgent: boolean, anchor: HTMLElement) => void
  /** Hide redundant star icon inside the Pinned group (unpin stays in hover/context menu). */
  hideStarIcon?: boolean
  /** Disable shared-layout spring pill when virtualized rows recycle rapidly. */
  disableLayoutAnimation?: boolean
}

const STATUS_COLOR: Record<SessionStatus, string> = {
  running: 'var(--status-running)',
  waiting_input: 'var(--status-waiting)',
  pending: 'var(--status-waiting)',
  idle: 'var(--status-idle)',
  unread: 'var(--status-waiting)',
  error: 'var(--status-error)',
}

export function SessionRowMenuItems({
  session,
  starred,
  isSubAgent,
  onToggleStar,
  onRename,
  onDelete,
  onFork,
  onArchive,
  onExport,
  exportMenuOpen,
  setExportMenuOpen,
}: {
  session: SessionInfo
  starred: boolean
  isSubAgent?: boolean
  onToggleStar: (id: string) => void
  onRename: (session: SessionInfo) => void
  onDelete: (session: SessionInfo) => void
  onFork?: (session: SessionInfo) => void
  onArchive?: (session: SessionInfo, archived: boolean) => void
  onExport?: (session: SessionInfo, format: ExportFormat) => void
  exportMenuOpen: boolean
  setExportMenuOpen: (open: boolean) => void
}) {
  const { t } = useI18n()
  const isMobile = useIsMobile()
  const { bindings } = useSessionShortcuts()
  const key = sessionKey(session)
  const isArchived = (session.archivedAt ?? 0) > 0

  const shortcutLabel = (action: Parameters<typeof sessionShortcutLabel>[0]) => {
    if (isMobile) return null
    const label = sessionShortcutLabel(action, navigator.platform, bindings)
    return label ? (
      <ContextMenuShortcut className="shrink-0 tracking-normal" aria-hidden>
        {label}
      </ContextMenuShortcut>
    ) : null
  }

  const openInBrowserTab = () => openSessionInBrowserTab(session)

  if (isSubAgent || session.synthetic) {
    return (
      <ContextMenuItem onSelect={openInBrowserTab}>
        <ExternalLink className="size-4" />
        {t('session.openInTab')}
        {shortcutLabel('openInBrowserTab')}
      </ContextMenuItem>
    )
  }

  return (
    <>
      <ContextMenuItem onSelect={openInBrowserTab}>
        <ExternalLink className="size-4" />
        {t('session.openInTab')}
        {shortcutLabel('openInBrowserTab')}
      </ContextMenuItem>
      <ContextMenuItem onSelect={() => onToggleStar(key)}>
        <Star
          className="size-4"
          fill={starred ? 'currentColor' : 'none'}
          style={starred ? { color: '#e6a700' } : undefined}
        />
        {starred ? t('session.unstar') : t('session.star')}
        {shortcutLabel('star')}
      </ContextMenuItem>
      <ContextMenuItem onSelect={() => onRename(session)}>
        <Pencil className="size-4" />
        {t('common.rename')}
        {shortcutLabel('rename')}
      </ContextMenuItem>
      {onFork && !isSubAgent && (
        <ContextMenuItem onSelect={() => onFork(session)}>
          <GitFork className="size-4" />
          {t('session.fork')}
          {shortcutLabel('fork')}
        </ContextMenuItem>
      )}
      {onArchive && !isSubAgent && (
        <ContextMenuItem onSelect={() => onArchive(session, !isArchived)}>
          {isArchived ? <ArchiveRestore className="size-4" /> : <Archive className="size-4" />}
          {isArchived ? t('session.unarchive') : t('session.archive')}
        </ContextMenuItem>
      )}
      {onExport && (
        <ContextMenuSub open={exportMenuOpen} onOpenChange={setExportMenuOpen}>
          <ContextMenuSubTrigger>
            <Download className="size-4" />
            {t('session.export')}
            {shortcutLabel('export')}
          </ContextMenuSubTrigger>
          <ContextMenuSubContent>
            <ContextMenuItem onSelect={() => onExport(session, 'native')}>
              {t('session.exportNative')}
            </ContextMenuItem>
            <ContextMenuItem onSelect={() => onExport(session, 'openai')}>
              {t('session.exportOpenAI')}
            </ContextMenuItem>
            <ContextMenuItem onSelect={() => onExport(session, 'codex')}>
              {t('session.exportCodex')}
            </ContextMenuItem>
          </ContextMenuSubContent>
        </ContextMenuSub>
      )}
      <ContextMenuSeparator />
      <ContextMenuItem onSelect={() => onDelete(session)} variant="destructive">
        <Trash2 className="size-4" />
        {t('common.delete')}
        {shortcutLabel('delete')}
      </ContextMenuItem>
    </>
  )
}

export const SessionItem = memo(function SessionItem({
  session,
  starred,
  unread,
  active,
  isSubAgent,
  isForkChild,
  depth = isSubAgent ? 1 : 0,
  onSelect,
  onToggleStar,
  onRename,
  onDelete,
  onFork,
  onArchive,
  onExport,
  onExportOptions,
  multiSelectMode = false,
  selected = false,
  pendingAsk = false,
  onToggleSelect,
  onDragStartItem,
  onDropItem,
  disableRowContextMenu = false,
  onContextTarget,
  onOpenRowMenu,
  hideStarIcon = false,
  disableLayoutAnimation = false,
}: SessionItemProps) {
  const { t } = useI18n()
  const isMobile = useIsMobile()
  const isTouch = useIsTouch()
  const { bindings } = useSessionShortcuts()
  const [menuOpen, setMenuOpen] = useState(false)
  const [exportMenuOpen, setExportMenuOpen] = useState(false)

  const key = sessionKey(session)
  const isPinned = starred || session.pinned === true
  const isArchived = (session.archivedAt ?? 0) > 0
  const title = isSubAgent ? subAgentTitle(session) : (session.label || session.chatID)

  // waiting_input (AskUser pending) and running are mutually exclusive.
  const executing =
    session.status !== 'waiting_input' &&
    (session.running === true || session.status === 'running' || session.status === 'pending')

  const openInBrowserTab = () => openSessionInBrowserTab(session)
  const editable = !isSubAgent && !session.synthetic && !multiSelectMode
  const shortcutHandlers = {
    openInBrowserTab: !multiSelectMode ? openInBrowserTab : undefined,
    star: editable ? () => onToggleStar(key) : undefined,
    rename: editable ? () => onRename(session) : undefined,
    fork: editable && onFork ? () => onFork(session) : undefined,
    export: editable && onExportOptions ? () => onExportOptions(session) : undefined,
    delete: editable ? () => onDelete(session) : undefined,
  }

  const onMenuKeyDown = (event: React.KeyboardEvent) => {
    if (isMobile) return
    const action = sessionShortcutAction(event.nativeEvent, bindings)
    if (
      dispatchSessionShortcut(
        event.nativeEvent,
        {
          ...shortcutHandlers,
          export: editable && onExport ? () => setExportMenuOpen(true) : undefined,
        },
        bindings,
      )
    ) {
      event.preventDefault()
      event.stopPropagation()
      if (action !== 'export') setMenuOpen(false)
    }
  }

  const showStatusIndicator =
    executing ||
    isSubAgent ||
    session.synthetic ||
    session.status === 'waiting_input' ||
    session.status === 'error' ||
    unread

  const row = (
    <div
      role={multiSelectMode && !isSubAgent && !session.synthetic ? 'checkbox' : 'button'}
      aria-checked={multiSelectMode && !isSubAgent && !session.synthetic ? selected : undefined}
      aria-label={multiSelectMode ? title : undefined}
      data-session-row={key}
      tabIndex={0}
      draggable={!isSubAgent && !multiSelectMode && !session.synthetic && !!onDragStartItem}
      onContextMenuCapture={() => {
        onContextTarget?.(session, !!isSubAgent)
      }}
      onDragStart={(e) => {
        if (!onDragStartItem) return
        onDragStartItem(key)
        e.dataTransfer.effectAllowed = 'move'
      }}
      onDragOver={(e) => {
        if (!onDropItem) return
        e.preventDefault()
        e.dataTransfer.dropEffect = 'move'
      }}
      onDrop={(e) => {
        if (!onDropItem) return
        e.preventDefault()
        onDropItem(key)
      }}
      onMouseDown={(e) => {
        if (multiSelectMode && e.shiftKey) {
          e.preventDefault()
          e.currentTarget.focus()
        }
      }}
      onClick={(e) => {
        if (session.synthetic || (multiSelectMode && isSubAgent)) return
        if (multiSelectMode && onToggleSelect && !isSubAgent) {
          onToggleSelect(key, e.shiftKey)
        } else {
          onSelect(session.chatID)
        }
      }}
      onKeyDown={(e) => {
        if (!isMobile && dispatchSessionShortcut(e.nativeEvent, shortcutHandlers, bindings)) {
          e.preventDefault()
          e.stopPropagation()
          return
        }
        if (session.synthetic || (multiSelectMode && isSubAgent)) return
        if (multiSelectMode && (e.nativeEvent.isComposing || e.nativeEvent.keyCode === 229 || e.repeat)) return
        if (e.key === 'Enter' || e.key === ' ') {
          e.preventDefault()
          if (multiSelectMode && onToggleSelect && !isSubAgent) {
            onToggleSelect(key, e.shiftKey)
          } else {
            onSelect(session.chatID)
          }
        }
      }}
      className={cn(
        'group relative flex w-full items-center gap-2 rounded-[10px] py-2 pl-3.5 pr-2.5 text-left transition-[background-color,transform] duration-150 active:scale-[0.988] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-app-accent/50',
        active && !multiSelectMode ? '' : !session.synthetic && 'hover:bg-bg-tertiary/55',
        session.synthetic && 'cursor-default opacity-80',
        selected && 'bg-accent/15 ring-1 ring-accent/40',
      )}
      style={
        isSubAgent
          ? { marginLeft: `${depth}rem` }
          : isForkChild
            ? { marginLeft: `${Math.min(depth, 2) * 0.85}rem` }
            : undefined
      }
    >
      {/* V4 Precision Active Card — elevated porcelain card + 3px cobalt left indicator */}
      {active && !multiSelectMode && (
        disableLayoutAnimation || isMobile || isTouch ? (
          <div
            aria-hidden
            className="pointer-events-none absolute inset-0 rounded-[10px] border border-border-subtle/80 bg-bg-elevated"
            style={{ boxShadow: 'var(--shadow-sm)' }}
          >
            <span className="absolute left-1 top-2 bottom-2 w-[3px] rounded-full bg-accent" />
          </div>
        ) : (
          <motion.div
            layoutId="chrono-active-session-pill"
            aria-hidden
            transition={{ type: 'spring', stiffness: 460, damping: 36 }}
            className="pointer-events-none absolute inset-0 rounded-[10px] border border-border-subtle/80 bg-bg-elevated"
            style={{ boxShadow: 'var(--shadow-sm)' }}
          >
            <span className="absolute left-1 top-2 bottom-2 w-[3px] rounded-full bg-accent" />
          </motion.div>
        )
      )}

      {/* Curved ╰─ SVG connector for SubAgent & nested Fork child rows */}
      {(isSubAgent || isForkChild) && (
        <svg
          aria-hidden
          viewBox="0 0 16 16"
          fill="none"
          className={cn(
            'relative z-10 -ml-1 size-3.5 shrink-0',
            isForkChild ? 'text-accent/70' : 'text-text-muted/65',
          )}
        >
          <path
            d="M4 1.5v7.5a4 4 0 0 0 4 4h6"
            stroke="currentColor"
            strokeWidth="1.4"
            strokeLinecap="round"
          />
        </svg>
      )}

      {/* Left status slot: dotless when idle! */}
      {multiSelectMode && !isSubAgent && !session.synthetic ? (
        <span
          className={cn(
            'relative z-10 flex size-3.5 shrink-0 items-center justify-center rounded border transition-colors',
            selected ? 'border-accent bg-accent text-white' : 'border-border-muted bg-transparent',
          )}
          aria-hidden
        >
          {selected && <Check className="size-2.5" strokeWidth={3} />}
        </span>
      ) : executing ? (
        <span
          className="relative z-10 flex shrink-0 items-center gap-1"
          aria-label={t(`session.status.${session.status === 'pending' ? 'pending' : 'running'}`)}
        >
          <span className="flex h-3 items-end gap-[1.5px]" aria-hidden>
            <span
              className="w-[2px] rounded-full animate-pulse"
              style={{ height: '65%', backgroundColor: isSubAgent ? 'var(--accent)' : 'var(--status-running)' }}
            />
            <span
              className="w-[2px] rounded-full animate-pulse [animation-delay:150ms]"
              style={{ height: '100%', backgroundColor: isSubAgent ? 'var(--accent)' : 'var(--status-running)' }}
            />
            <span
              className="w-[2px] rounded-full animate-pulse [animation-delay:300ms]"
              style={{ height: '45%', backgroundColor: isSubAgent ? 'var(--accent)' : 'var(--status-running)' }}
            />
          </span>
          <Loader2
            className="size-2.5 shrink-0 animate-spin opacity-80"
            style={{ color: isSubAgent ? 'var(--accent)' : 'var(--status-running)' }}
          />
        </span>
      ) : isSubAgent ? (
        <Bot className="relative z-10 size-3.5 shrink-0" style={{ color: 'var(--text-muted)' }} />
      ) : session.synthetic ? (
        <GitBranch className="relative z-10 size-3.5 shrink-0" style={{ color: 'var(--text-muted)' }} />
      ) : showStatusIndicator ? (
        <span
          className="relative z-10 size-2 shrink-0 rounded-full"
          style={{
            backgroundColor: STATUS_COLOR[session.status],
            boxShadow:
              session.status === 'waiting_input'
                ? '0 0 8px 0 color-mix(in srgb, var(--status-waiting) 55%, transparent)'
                : undefined,
          }}
          title={t(`session.status.${session.status === 'waiting_input' ? 'waiting' : session.status}`)}
          aria-hidden
        />
      ) : unread && !active ? (
        <span
          data-testid="session-unread-dot"
          className="relative z-10 size-1.5 shrink-0 rounded-full bg-accent"
          aria-hidden
        />
      ) : null}

      {/* Persistent star indicator when pinned/starred (suppressed inside the Pinned group to avoid a wall of 17 yellow stars) */}
      {!isSubAgent && !session.synthetic && !multiSelectMode && isPinned && !hideStarIcon && (
        <button
          type="button"
          aria-label={t('session.unstar')}
          onClick={(e) => {
            e.stopPropagation()
            onToggleStar(key)
          }}
          className="relative z-10 shrink-0 rounded p-0.5 transition-transform hover:scale-110"
          style={{ color: '#e6a700' }}
        >
          <Star className="size-3" fill="currentColor" />
        </button>
      )}

      {/* Title */}
      <span
        className={cn(
          'relative z-10 min-w-0 flex-1 truncate text-[12.5px] leading-snug',
          active || (unread && !isSubAgent) ? 'font-medium' : 'font-normal',
        )}
        style={{
          color:
            isSubAgent || session.synthetic
              ? 'var(--text-secondary)'
              : active || unread
                ? 'var(--text-primary)'
                : 'var(--text-secondary)',
        }}
        title={title}
      >
        {title}
      </span>

      {/* D-04 pending AskUser badge */}
      {pendingAsk && !isSubAgent && !session.synthetic && (
        <span
          data-testid="session-pending-badge"
          role="status"
          aria-label={`有待处理提问：${title}`}
          title={t('session.pendingAskBadge')}
          className="relative z-10 shrink-0 rounded-full px-1.5 py-px text-[10px] font-semibold tabular-nums"
          style={{ backgroundColor: 'var(--status-waiting)', color: 'var(--bg-primary)' }}
        >
          ?
        </span>
      )}

      {/* Right slot: relative time at rest (with subtle #turn tag for fork rows); quick-action capsule on hover */}
      {!isSubAgent && !session.synthetic && !multiSelectMode && (
        <div className="relative z-10 flex shrink-0 items-center gap-1">
          {session.forkKind && (session.forkTurnID ?? 0) > 0 && (
            <span
              data-testid="session-fork-turn"
              className={cn(
                'font-mono text-[9.5px] tabular-nums text-text-muted/75 transition-opacity duration-150',
                !isTouch && 'group-hover:opacity-0',
              )}
            >
              #{session.forkTurnID}
            </span>
          )}
          <span
            className={cn(
              'text-[10px] tabular-nums transition-opacity duration-150',
              !isTouch && 'group-hover:opacity-0',
            )}
            style={{ color: 'var(--text-muted)' }}
          >
            {relativeTime(session.lastActive, t)}
          </span>

          {isTouch ? (
            onOpenRowMenu ? (
              <button
                type="button"
                aria-label={t('session.moreActions')}
                title={t('session.moreActions')}
                onClick={(e) => {
                  e.stopPropagation()
                  onOpenRowMenu(session, !!isSubAgent, e.currentTarget)
                }}
                className="ml-1 rounded p-1 text-text-muted active:bg-bg-tertiary active:text-text-primary"
              >
                <MoreHorizontal className="size-3.5" />
              </button>
            ) : null
          ) : (
            <div
              className="pointer-events-none absolute right-0 flex items-center gap-0.5 rounded-lg border border-border-subtle/80 bg-bg-elevated px-1 py-0.5 opacity-0 transition-opacity duration-150 group-hover:pointer-events-auto group-hover:opacity-100 focus-within:pointer-events-auto focus-within:opacity-100"
            >
              {!isPinned && (
                <button
                  type="button"
                  aria-label={t('session.star')}
                  title={t('session.star')}
                  onClick={(e) => {
                    e.stopPropagation()
                    onToggleStar(key)
                  }}
                  className="rounded p-0.5 text-text-muted transition-colors hover:bg-bg-tertiary hover:text-[#e6a700]"
                >
                  <Star className="size-3" />
                </button>
              )}
              {onArchive && (
                <button
                  type="button"
                  aria-label={isArchived ? t('session.unarchive') : t('session.archive')}
                  title={isArchived ? t('session.unarchive') : t('session.archive')}
                  onClick={(e) => {
                    e.stopPropagation()
                    onArchive(session, !isArchived)
                  }}
                  className="rounded p-0.5 text-text-muted transition-colors hover:bg-bg-tertiary hover:text-text-primary"
                >
                  {isArchived ? <ArchiveRestore className="size-3" /> : <Archive className="size-3" />}
                </button>
              )}
              {onFork && (
                <button
                  type="button"
                  aria-label={t('session.fork')}
                  title={t('session.fork')}
                  onClick={(e) => {
                    e.stopPropagation()
                    onFork(session)
                  }}
                  className="rounded p-0.5 text-text-muted transition-colors hover:bg-bg-tertiary hover:text-text-primary"
                >
                  <GitFork className="size-3" />
                </button>
              )}
              {onOpenRowMenu && (
                <button
                  type="button"
                  aria-label={t('session.moreActions')}
                  title={t('session.moreActions')}
                  onClick={(e) => {
                    e.stopPropagation()
                    onOpenRowMenu(session, !!isSubAgent, e.currentTarget)
                  }}
                  className="rounded p-0.5 text-text-muted transition-colors hover:bg-bg-tertiary hover:text-text-primary"
                >
                  <MoreHorizontal className="size-3" />
                </button>
              )}
            </div>
          )}
        </div>
      )}
    </div>
  )

  if (multiSelectMode || disableRowContextMenu) return row

  return (
    <ContextMenu
      open={menuOpen}
      onOpenChange={(open) => {
        setMenuOpen(open)
        if (!open) setExportMenuOpen(false)
      }}
    >
      <TouchContextMenuTrigger asChild>{row}</TouchContextMenuTrigger>
      <ContextMenuContent
        className="data-[state=open]:animate-none data-[state=closed]:animate-none"
        onKeyDown={onMenuKeyDown}
      >
        <SessionRowMenuItems
          session={session}
          starred={starred}
          isSubAgent={isSubAgent}
          onToggleStar={onToggleStar}
          onRename={onRename}
          onDelete={onDelete}
          onFork={onFork}
          onArchive={onArchive}
          onExport={onExport}
          exportMenuOpen={exportMenuOpen}
          setExportMenuOpen={setExportMenuOpen}
        />
      </ContextMenuContent>
    </ContextMenu>
  )
})

function subAgentTitle(session: SessionInfo): string {
  if (session.role) return session.instance ? `${session.role}/${session.instance}` : session.role
  const raw = (session.label || '').trim()
  if (raw && raw !== 'default' && raw !== '默认会话') return session.label
  const parsed = parseAgentChatID(session.fullKey || session.agentChatID || session.chatID)
  if (parsed?.role) return parsed.instance ? `${parsed.role}/${parsed.instance}` : parsed.role
  return session.agentChatID || session.fullKey || session.chatID || 'SubAgent'
}

export function relativeTime(
  lastActive: string,
  t: (k: string, params?: Record<string, string | number>) => string,
): string {
  const ts = Date.parse(lastActive)
  if (Number.isNaN(ts)) return ''
  const diff = Date.now() - ts
  const min = Math.floor(diff / 60_000)
  if (min < 1) return t('session.justNow')
  if (min < 60) return t('session.minutesAgo', { n: min })
  const hr = Math.floor(min / 60)
  if (hr < 24) return t('session.hoursAgo', { n: hr })
  const day = Math.floor(hr / 24)
  if (day < 30) return t('session.daysAgo', { n: day })
  return new Date(ts).toLocaleDateString(i18n.language || 'zh-CN')
}
