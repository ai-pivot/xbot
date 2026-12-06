/**
 * SessionItem — a single chatroom row in the session list.
 *
 * Single-line layout: [status dot] + title + relative time.
 * No left decoration bar; active session uses background highlight.
 *
 * SubAgent mode (Child 5): when isSubAgent is true, the item is indented,
 * shows a Bot icon instead of the status dot, and hides the star/time.
 */
import { useState } from 'react'
import { Star, Pencil, Trash2, Bot, GitBranch, Loader2, ExternalLink, Check, Download, GitFork } from 'lucide-react'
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
import { dispatchSessionShortcut, openSessionInBrowserTab, sessionShortcutAction, sessionShortcutLabel } from './session-shortcuts'
import { useSessionShortcuts } from '@/hooks/useSessionShortcuts'

interface SessionItemProps {
  session: SessionInfo
  starred: boolean
  unread: boolean
  active: boolean
  /** True for SubAgent items (indented, bot icon, read-only). */
  isSubAgent?: boolean
  depth?: number
  onSelect: (id: string) => void
  onToggleStar: (id: string) => void
  onRename: (session: SessionInfo) => void
  onDelete: (session: SessionInfo) => void
  /** Fork the session: copy its conversation context into a new session. */
  onFork?: (session: SessionInfo) => void
  /** Export the session in the given format. */
  onExport?: (session: SessionInfo, format: ExportFormat) => void
  onExportOptions?: (session: SessionInfo) => void
  /** Multi-select mode: show checkbox, click toggles selection. */
  multiSelectMode?: boolean
  /**
   * D-04：该会话是否有一条**待答提问**（可能来自别的会话 —— 用户此刻不在它上面）。
   * 由侧栏从 store 的 askUserPrompts 派生后传下来；为 true 时渲染角标，
   * 否则「切走之后有提问等我处理」这件事在界面上完全不可见。
   */
  pendingAsk?: boolean
  /** Whether this item is currently selected in multi-select mode. */
  selected?: boolean
  /** Toggle selection (key, shiftKey) — shiftKey enables range select. */
  onToggleSelect?: (key: string, shiftKey: boolean) => void
  /** Drag-and-drop reorder: called when this item is dragged over another. */
  onDragStartItem?: (key: string) => void
  onDropItem?: (targetKey: string) => void
}

const STATUS_COLOR: Record<SessionStatus, string> = {
  running: 'var(--status-running)',
  waiting_input: 'var(--status-waiting)',
  pending: 'var(--status-waiting)',
  idle: 'var(--status-idle)',
  unread: 'var(--status-waiting)',
  error: 'var(--status-error)',
}

export function SessionItem({
  session,
  starred,
  unread,
  active,
  isSubAgent,
  depth = isSubAgent ? 1 : 0,
  onSelect,
  onToggleStar,
  onRename,
  onDelete,
  onFork,
  onExport,
  onExportOptions,
  multiSelectMode = false,
  selected = false,
  pendingAsk = false,
  onToggleSelect,
  onDragStartItem,
  onDropItem,
}: SessionItemProps) {
  const { t } = useI18n()
  const isMobile = useIsMobile()
  const { bindings } = useSessionShortcuts()
  const shortcutLabel = (action: Parameters<typeof sessionShortcutLabel>[0]) => {
    if (isMobile) return null
    const label = sessionShortcutLabel(action, navigator.platform, bindings)
    return label ? <ContextMenuShortcut className="shrink-0 tracking-normal" aria-hidden>{label}</ContextMenuShortcut> : null
  }
  const isTouch = useIsTouch()
  const [menuOpen, setMenuOpen] = useState(false)
  const [exportMenuOpen, setExportMenuOpen] = useState(false)
  const key = sessionKey(session)
  const title = isSubAgent ? subAgentTitle(session) : (session.label || session.chatID)
  // waiting_input (AskUser pending) and running are mutually exclusive: the
  // turn is PAUSED. A stale running flag (backend row / carried local state)
  // must never light the spinner while the waiting dot is the truth.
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
    if (dispatchSessionShortcut(event.nativeEvent, {
      ...shortcutHandlers,
      export: editable && onExport ? () => setExportMenuOpen(true) : undefined,
    }, bindings)) {
      event.preventDefault()
      event.stopPropagation()
      if (action !== 'export') setMenuOpen(false)
    }
  }

  const row = (
    <div
      role={multiSelectMode && !isSubAgent && !session.synthetic ? "checkbox" : "button"}
      aria-checked={multiSelectMode && !isSubAgent && !session.synthetic ? selected : undefined}
      aria-label={multiSelectMode ? title : undefined}
      data-session-row={key}
      tabIndex={0}
      draggable={!isSubAgent && !multiSelectMode && !session.synthetic && !!onDragStartItem}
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
        if (multiSelectMode && e.shiftKey) { e.preventDefault(); e.currentTarget.focus() }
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
        'group relative flex w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-left transition-spring active:scale-[0.985] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-app-accent/50',
        active && !multiSelectMode ? '' : !session.synthetic && 'hover:bg-bg-tertiary/55',
        session.synthetic && 'cursor-default opacity-80',
        selected && 'bg-accent/15 ring-1 ring-accent/40',
      )}
      style={{
        ...(isSubAgent ? { marginLeft: `${depth}rem` } : {}),
        // 布局 v2 / Antigravity Obsidian：active 会话 = 悬浮石墨胶囊 + 微弱顶部反光 + 克制强调色边框；
        ...(active && !multiSelectMode
          ? {
              background:
                'color-mix(in srgb, var(--bg-tertiary) 88%, var(--accent) 12%)',
              boxShadow:
                'inset 0 1px 0 rgba(255, 255, 255, 0.06), inset 0 0 0 1px color-mix(in srgb, var(--accent) 26%, var(--border-strong)), var(--shadow-sm)',
            }
          : undefined),
        ...(unread && !isSubAgent && !active ? {
          backgroundColor: 'color-mix(in srgb, var(--accent) 8%, transparent)',
          boxShadow: 'inset 2px 0 0 var(--accent), inset 0 0 0 1px color-mix(in srgb, var(--accent) 16%, transparent)',
        } : {}),
      }}
    >
      {multiSelectMode && !isSubAgent && !session.synthetic ? (
        /* Multi-select checkbox */
        <span
          className={cn(
            'flex size-3.5 shrink-0 items-center justify-center rounded border transition-colors',
            selected
              ? 'border-accent bg-accent text-white'
              : 'border-border-muted bg-transparent',
          )}
          aria-hidden
        >
          {selected && <Check className="size-2.5" strokeWidth={3} />}
        </span>
      ) : executing ? (
        <Loader2
          className="size-2.5 shrink-0 animate-spin"
          style={{ color: isSubAgent ? 'var(--accent)' : 'var(--status-running)' }}
          aria-label={t(`session.status.${session.status === 'pending' ? 'pending' : 'running'}`)}
        />
      ) : isSubAgent ? (
        <Bot
          className="size-3.5 shrink-0"
          style={{ color: 'var(--text-muted)' }}
        />
      ) : session.synthetic ? (
        <GitBranch className="size-3.5 shrink-0" style={{ color: 'var(--text-muted)' }} />
      ) : (
        /* Other statuses: static colored dot（active idle / running 带微弱星光晕） */
        <span
          className={`size-2 shrink-0 rounded-full ${session.status === 'running' ? 'animate-pulse' : ''}`}
          style={{
            backgroundColor:
              active && !multiSelectMode && session.status === 'idle'
                ? 'var(--accent)'
                : STATUS_COLOR[session.status],
            ...(session.status === 'running'
              ? { boxShadow: `0 0 8px 0 ${STATUS_COLOR[session.status]}` }
              : active && !multiSelectMode && session.status === 'idle'
                ? { boxShadow: '0 0 6px 0 color-mix(in srgb, var(--accent) 60%, transparent)' }
                : {}),
          }}
          title={t(`session.status.${session.status === 'waiting_input' ? 'waiting' : session.status}`)}
          aria-hidden
        />
      )}

      {/* Star toggle (hover/starred) — hidden for SubAgents and multi-select */}
      {!isSubAgent && !session.synthetic && !multiSelectMode && (
        <button
          type="button"
          aria-label={starred ? t('session.unstar') : t('session.star')}
          onClick={(e) => {
            e.stopPropagation()
            onToggleStar(key)
          }}
          className={cn(
            'shrink-0 rounded p-0.5 transition-spring',
            starred ? 'opacity-100' : isTouch ? 'opacity-60' : 'opacity-0 group-hover:opacity-100',
          )}
          style={starred ? { color: '#e6a700' } : { color: 'var(--text-muted)' }}
        >
          <Star className="size-3.5" fill={starred ? 'currentColor' : 'none'} />
        </button>
      )}

      {/* Title */}
      <span
        className={cn('min-w-0 flex-1 truncate text-xs', unread && !isSubAgent ? 'font-semibold' : 'font-medium')}
        style={{
          color: isSubAgent || session.synthetic
            ? 'var(--text-secondary)'
            : unread
              ? 'var(--accent)'
              : 'var(--text-primary)',
        }}
        title={title}
      >
        {title}
      </span>

      {/* D-04：跨会话待处理角标 —— 会话 A 有提问等你答、你却停在 B 时，
          这是界面上唯一的提示（此前 askUserPrompts 只在当前会话的面板里用，
          切走之后就彻底不可见）。 */}
      {pendingAsk && !isSubAgent && !session.synthetic && (
        <span
          data-testid="session-pending-badge"
          role="status"
          aria-label={`有待处理提问：${title}`}
          title={t('session.pendingAskBadge')}
          className="shrink-0 rounded-full px-1.5 py-px text-[10px] font-semibold tabular-nums"
          style={{ backgroundColor: 'var(--status-waiting)', color: 'var(--bg-primary)' }}
        >
          ?
        </span>
      )}

      {/* Relative time — hidden for SubAgents */}
      {!isSubAgent && !session.synthetic && (
        <span className="shrink-0 text-[10px] tabular-nums" style={{ color: 'var(--text-muted)' }}>
          {relativeTime(session.lastActive, t)}
        </span>
      )}
    </div>
  )

  // In multi-select mode, no context menu — just the row
  if (multiSelectMode) return row

  // SubAgent items: context menu with only "open in tab"
  if (isSubAgent || session.synthetic) {
    return (
     <ContextMenu open={menuOpen} onOpenChange={setMenuOpen}>
       <TouchContextMenuTrigger asChild>{row}</TouchContextMenuTrigger>
       <ContextMenuContent className="data-[state=open]:animate-none data-[state=closed]:animate-none" onKeyDown={onMenuKeyDown}>
          <ContextMenuItem onSelect={openInBrowserTab}>
            <ExternalLink className="size-4" />
            {t('session.openInTab')}
            {shortcutLabel('openInBrowserTab')}
          </ContextMenuItem>
       </ContextMenuContent>
     </ContextMenu>
  )
  }

  return (
     <ContextMenu open={menuOpen} onOpenChange={(open) => { setMenuOpen(open); if (!open) setExportMenuOpen(false) }}>
       <TouchContextMenuTrigger asChild>{row}</TouchContextMenuTrigger>
       <ContextMenuContent className="data-[state=open]:animate-none data-[state=closed]:animate-none" onKeyDown={onMenuKeyDown}>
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
      </ContextMenuContent>
    </ContextMenu>
  )
}

function subAgentTitle(session: SessionInfo): string {
  if (session.role) return session.instance ? `${session.role}/${session.instance}` : session.role
  const raw = (session.label || '').trim()
  if (raw && raw !== 'default' && raw !== '默认会话') return session.label
  const parsed = parseAgentChatID(session.fullKey || session.agentChatID || session.chatID)
  if (parsed?.role) return parsed.instance ? `${parsed.role}/${parsed.instance}` : parsed.role
  return session.agentChatID || session.fullKey || session.chatID || 'SubAgent'
}

function relativeTime(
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
