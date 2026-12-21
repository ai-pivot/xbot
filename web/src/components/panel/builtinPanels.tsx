/**
 * builtinPanels —— 布局 v4 内置面板（source='core'）。
 *
 * 六个 core.* 面板注册进 panelRegistry，与插件面板共用 PanelChrome 外壳：
 *  - core.sessions：SessionList + SessionSearch 主体，docked flex-1 占满剩余
 *  - core.files / core.info / core.tasks：原右栏面板迁入
 *  - core.terminal：TerminalList + useTerminal（仅面板 body 渲染时挂载，
 *    初始 collapsed=true 不触发后端请求——与原 LeftTerminalPanel 同语义）
 *
 * 需要 hooks 的 render 主体在模块级组件里实现（render 回调只返回元素，
 * 不在回调里调 hooks——组件身份稳定，状态不随重渲染丢失）。
 */
import { useCallback, useMemo, useRef, useState } from 'react'

import { panelRegistry, type PanelDefinition, type PanelRenderContext } from '@/plugin-runtime/panelRegistry'
import { FileExplorer } from '@/components/sidebar/FileExplorer'
import { SessionInfo as SessionInfoPanel } from '@/components/sidebar/SessionInfo'
import { TasksPanel } from '@/components/sidebar/TasksPanel'
import { TerminalList } from '@/components/sidebar/TerminalList'
import { useTerminal } from '@/hooks/useTerminal'
import { useSessionStore } from '@/hooks/useSessionStore'
import { useGlobalPendingAsks } from '@/interactions/store'
import { SessionList } from '@/components/session/SessionList'
import { ChannelPicker } from '@/components/session/ChannelPicker'
import { SessionSearch, SessionSearchToggle } from '@/components/session/SessionSearch'
import { SessionFilterMenu, SessionViewBar } from '@/components/session/SessionViewBar'
import { useSessionSelection } from '@/hooks/useSessionSelection'
import { SessionBatchActions, SessionMultiSelectButton } from '@/components/session/SessionBatchActions'
import { NewSessionDialog } from '@/components/session/NewSessionDialog'
import { XbotLogo } from '@/components/brand/XbotLogo'
import { openAgentSessionTab } from '@/lib/sessionTabs'
import {
  groupSessions,
  isSubAgentSession,
  parseAgentChatID,
  sameSession,
  sortSessions,
} from '@/lib/session-grouping'
import { MemoryPanel } from '@/memory/MemoryPanel'
import { useI18n } from '@/providers/i18n'
import type { SessionInfo, SessionSelector } from '@/types/shared'
import type { ExportFormat } from '@/components/agent/api'
import { downloadSession } from '@/components/agent/api'

/** core.sessions：SessionList + SessionSearch 主体（docked flex-1）。 */
export function CoreSessionsPanel({ ctx }: { ctx: PanelRenderContext }) {
  const { t } = useI18n()
  const store = useSessionStore()
  const globalPendingAsks = useGlobalPendingAsks(true)
  const pendingAskIds = useMemo(() => {
    const ids = new Set<string>()
    for (const key of Object.keys(store.askUserPrompts ?? {})) {
      ids.add(key)
    }
    for (const ask of globalPendingAsks) {
      ids.add(`${ask.channel || 'web'}:${ask.chat_id}`)
    }
    return ids
  }, [store.askUserPrompts, globalPendingAsks])
  const tabManager = ctx.tabManager
  const [search, setSearch] = useState('')
  const [searchOpen, setSearchOpen] = useState(false)
  const [activeOnly, setActiveOnly] = useState(false)
  const [newOpen, setNewOpen] = useState(false)
  /** 搜索输入框 ref：开关按钮点击手势内同步 focus（手机软键盘要手势同任务）。 */
  const searchInputRef = useRef<HTMLInputElement | null>(null)

  // 会话搜索默认隐藏（低频操作，常驻输入框白占一行）；收起时一并清空查询——
  // 隐藏着的过滤条件会让列表"莫名其妙变短"。按钮与「新建会话」同排。
  const closeSearch = useCallback(() => {
    setSearchOpen(false)
    setSearch('')
  }, [])
  const toggleSearch = useCallback(() => {
    if (searchOpen) {
      closeSearch()
      return
    }
    // ⚠️ 必须在手势内同步 focus：手机浏览器只在用户手势的同一次任务里打开软键盘，
    // SessionSearch 的 useEffect 异步 focus 只会拿到光标、拿不到键盘。
    searchInputRef.current?.focus()
    setSearchOpen(true)
  }, [searchOpen, closeSearch])

  const filteredSessions = useMemo(() => {
    let list = store.sessions
    if (store.activeChannel) {
      list = list.filter((s) =>
        s.channel === store.activeChannel ||
        s.parentChannel === store.activeChannel ||
        (s.children || []).some((c) => c.parentChannel === store.activeChannel),
      )
    }
    if (activeOnly) {
      list = list.filter(
        (s) =>
          s.status === 'running' ||
          s.running ||
          pendingAskIds.has(`${s.channel || 'web'}:${s.chatID}`) ||
          pendingAskIds.has(s.chatID) ||
          store.unreadIds.includes(s.chatID),
      )
    }
    return list
  }, [store.sessions, store.activeChannel, store.unreadIds, activeOnly, pendingAskIds])

  const filteredGroups = useMemo(
    () => groupSessions(filteredSessions, 'time', store.starredIds),
    [filteredSessions, store.starredIds],
  )
  const filteredSorted = useMemo(
    () => sortSessions(filteredSessions, store.starredIds),
    [filteredSessions, store.starredIds],
  )

  const selection = useSessionSelection(filteredSessions, store, search)

  const { sessions, subAgents, activateSession } = store

  // 主会话点击：desktop 打开/聚焦 agent tab（session-per-tab）+ 侧栏高亮。
  const handleSelect = useCallback(
    (id: string, channel: string) => {
      const selector = { channel: channel || 'web', chatID: id }
      const matched = findSessionInTree(sessions, selector) ?? subAgents.find((sa) => sameSession(sa, selector))
      if (matched && isSubAgentSession(matched)) {
        const fullKey = matched.fullKey || matched.agentChatID || matched.chatID
        const parsed = parseAgentChatID(fullKey)
        tabManager.openTab({
          type: 'agent',
          title: matched.role
            ? matched.instance ? `${matched.role}/${matched.instance}` : matched.role
            : (matched.label || fullKey),
          icon: 'bot',
          closable: true,
          data: {
            subAgentRole: parsed?.role || matched.role,
            subAgentInstance: parsed?.instance || matched.instance,
            parentChatID: parsed?.parentChatID || matched.parentChatID,
            parentChannel: parsed?.parentChannel || matched.parentChannel,
            agentChatID: fullKey,
          },
        })
        return
      }
      const session = matched ?? sessions.find((s) => s.chatID === id && s.channel === (channel || 'web'))
      tabManager.openTab({
        type: 'agent',
        title: session?.label ?? id,
        icon: 'bot',
        closable: true,
        data: { filePath: id, channel: channel || 'web' },
      })
      activateSession(id, channel)
    },
    [sessions, subAgents, activateSession, tabManager],
  )

  const handleExport = useCallback(async (session: SessionInfo, format: ExportFormat) => {
    const selector: SessionSelector = { channel: session.channel || 'web', chatID: session.chatID }
    try {
      await downloadSession(selector, format)
    } catch (err) {
      console.error('export session failed:', err)
    }
  }, [])

  return (
    <div className="flex h-full min-h-0 flex-col bg-bg-secondary" onKeyDown={selection.onKeyDown}>
      {/* V4 Precision 侧边栏双行头：Row 1 严格左对齐品牌 + 右侧搜索/新建；Row 2 渠道 + 多选/筛选 */}
      <div className="shrink-0" data-testid="session-list-toolbar">
        <div className="relative flex h-11 items-center justify-between gap-2 px-3">
          <div
            aria-hidden={!searchOpen}
            className={
              searchOpen
                ? 'flex min-w-0 flex-1 items-center gap-1.5'
                : 'pointer-events-none absolute left-0 top-0 h-0 w-0 overflow-hidden opacity-0'
            }
          >
            <SessionSearch
              value={search}
              onChange={setSearch}
              open={searchOpen}
              onClose={closeSearch}
              inputRef={searchInputRef}
              className="flex-1"
            />
          </div>
          {!searchOpen && (
            <div className="flex min-w-0 items-center gap-2 text-text-primary">
              <XbotLogo size={21} className="shrink-0" />
              <span
                data-testid="panel-title"
                className="shrink-0 text-[15px] font-semibold tracking-[-0.02em] text-text-primary"
              >
                xbot
              </span>
            </div>
          )}
          <div className="flex shrink-0 items-center gap-1">
            <SessionSearchToggle open={searchOpen} onToggle={toggleSearch} />
            {!searchOpen && (
              <button
                type="button"
                onClick={() => setNewOpen(true)}
                title={t('session.newSession')}
                aria-label={t('session.newSession')}
                data-testid="sidebar-new-session-btn"
                className="flex h-7 shrink-0 cursor-pointer items-center gap-1 whitespace-nowrap rounded-full border border-border bg-bg-elevated px-2.5 text-[11.5px] font-medium text-text-primary shadow-[0_1px_2px_rgba(15,23,42,0.05)] transition-colors hover:border-border-strong hover:bg-bg-tertiary/60 active:scale-95 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-app-accent/50"
              >
                <svg className="size-3 shrink-0 text-accent" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.4" strokeLinecap="round" strokeLinejoin="round"><path d="M12 5v14M5 12h14" /></svg>
                <span className="leading-none">{t('session.newSession')}</span>
              </button>
            )}
          </div>
        </div>

        {/* Row 2: 渠道筛选 + 多选/过滤工具条（独立一行，严格左对齐） */}
        <div className="flex h-8 items-center justify-between gap-2 border-b border-border/60 px-3 pb-1">
          <ChannelPicker className="max-w-[8.5rem]" />
          <div className="flex shrink-0 items-center gap-0.5">
            <button
              type="button"
              data-testid="sidebar-active-filter-btn"
              onClick={() => setActiveOnly((v) => !v)}
              title={activeOnly ? '显示全部会话' : '仅看运行中或待处理会话'}
              className={
                activeOnly
                  ? 'mr-0.5 rounded-full border border-accent/40 bg-accent/14 px-2 py-0.5 text-[10.5px] font-medium text-accent transition-colors'
                  : 'mr-0.5 rounded-full border border-transparent px-2 py-0.5 text-[10.5px] text-text-muted transition-colors hover:bg-bg-tertiary/70 hover:text-text-primary'
              }
            >
              活跃
            </button>
            <SessionMultiSelectButton selection={selection} />
            <SessionFilterMenu
              groupKeys={filteredGroups.map((g) => g.key)}
              multiSelectMode={selection.mode}
              onToggleMultiSelect={selection.toggleMode}
            />
          </div>
        </div>
      </div>

      {/* 仅在激活项目/归档过滤时显示可清除提示条；默认占 0px */}
      <SessionViewBar groupKeys={filteredGroups.map((g) => g.key)} />
      <div className="min-h-0 flex-1">
        {store.loading ? (
          <div className="flex h-full items-center justify-center px-4 text-xs text-text-muted">{t('common.loading')}</div>
        ) : filteredSessions.length === 0 && store.activeChannel ? (
          <div className="flex h-full items-center justify-center px-4 text-center text-xs text-text-muted">
            {t('session.noSessionsForChannel')}
          </div>
        ) : (
          <SessionList
            sessions={filteredSessions}
            groups={filteredGroups}
            sortedSessions={filteredSorted}
            category="time"
            collapsedGroups={store.collapsedGroups}
            onToggleGroup={store.toggleGroupCollapsed}
            starredIds={store.starredIds}
            unreadIds={store.unreadIds}
            pendingAskIds={pendingAskIds}
            activeSession={store.activeSession}
            search={search}
            subAgents={store.subAgents}
            onSelect={handleSelect}
            onToggleStar={store.toggleStar}
            onRename={store.renameSession}
            onDelete={store.deleteSession}
            onFork={async (id, channel, label) => {
              const newID = await store.forkSession(id, channel, label)
              if (newID) {
                // Desktop: open the forked session's agent tab (same flow as
                // handleSelect). forkSession already switched the store
                // (switchSession path); the tab completes the desktop switch.
                tabManager.openTab({
                  type: 'agent',
                  title: label,
                  icon: 'bot',
                  closable: true,
                  data: { filePath: newID, channel: 'web' },
                })
              }
              return newID
            }}
            onExport={handleExport}
            onArchive={store.archiveSession}
            multiSelectMode={selection.mode}
            selectedIds={selection.ids}
            onToggleSelect={selection.toggle}
            onReorder={store.reorderSessions}
            hasMore={store.hasMore}
            onLoadMore={store.loadMore}
          />
        )}
      </div>
      <SessionBatchActions selection={selection} store={store} />
      <NewSessionDialog
        open={newOpen}
        onOpenChange={setNewOpen}
        onCreate={async (label, workPath) => {
          const newID = await store.createSession(label, workPath)
          // 创建 = 切换到新会话。store.createSession 已经走了完整 switchSession
          // （store activeSession + 后端 /switch，侧栏因此高亮），但 desktop 主区
          // 的会话身份来自 tab 自己的 params.sessionId —— 必须再为新会话打开/聚焦
          // agent tab，否则用户看到「侧栏高亮了、窗口没切」，要再点一次才切过去
          // （fork / 会话列表点击都补了这一步，只有「新建会话」漏了）。
          if (newID) openAgentSessionTab(tabManager, newID, 'web', label)
          return newID
        }}
      />
    </div>
  )
}

function findSessionInTree(sessions: SessionInfo[], selector: SessionSelector): SessionInfo | null {
  for (const session of sessions) {
    if (sameSession(session, selector)) return session
    const child = findSessionInTree(session.children || [], selector)
    if (child) return child
  }
  return null
}

/** core.terminal：仅 body 渲染时挂载 useTerminal（避免无条件后端请求）。 */
function CoreTerminalPanel({ ctx }: { ctx: PanelRenderContext }) {
  const terminalManager = useTerminal(ctx.tabManager)
  return <TerminalList terminalManager={terminalManager} />
}

const BUILTIN_PANELS: PanelDefinition[] = [
  {
    id: 'core.sessions',
    title: '会话',
    labelKey: 'sidebar.sessions',
    icon: 'message',
    defaultSlot: 'left',
    defaultMode: 'docked',
    framelessHeader: true,
    render: (ctx) => <CoreSessionsPanel ctx={ctx} />,
    source: 'core',
  },
  {
    id: 'core.files',
    title: '文件',
    labelKey: 'sidebar.files',
    icon: 'files',
    defaultSlot: 'left',
    defaultMode: 'docked',
    render: (ctx) => <FileExplorer tabManager={ctx.tabManager} />,
    source: 'core',
  },
  {
    id: 'core.info',
    title: '信息',
    labelKey: 'sidebar.info',
    icon: 'info',
    defaultSlot: 'left',
    defaultMode: 'docked',
    render: (ctx) => <SessionInfoPanel tabManager={ctx.tabManager} />,
    source: 'core',
  },
  {
    id: 'core.memory',
    // 长期记忆面板：之前只能靠 memory_* 工具从对话里看，UI 上看不到注入到上下文
    // 的内容，也删不掉垃圾行（实测有 importance=24440 的乱码条目霸榜）。
    // 图标必须与「信息」面板区分（曾复用 info ⇒ 侧栏出现两个一样的 ⓘ）。
    title: '记忆',
    labelKey: 'sidebar.memory',
    icon: 'brain',
    defaultSlot: 'left',
    defaultMode: 'docked',
    render: () => <MemoryPanel />,
    source: 'core',
  },
  {
    id: 'core.tasks',
    title: '任务',
    labelKey: 'sidebar.tasks',
    icon: 'tasks',
    defaultSlot: 'left',
    defaultMode: 'docked',
    render: (ctx) => <TasksPanel tabManager={ctx.tabManager} />,
    source: 'core',
  },
  {
    id: 'core.terminal',
    title: '终端',
    labelKey: 'sidebar.terminal',
    icon: 'terminal',
    defaultSlot: 'left',
    defaultMode: 'docked',
    render: (ctx) => <CoreTerminalPanel ctx={ctx} />,
    source: 'core',
  },
]

/** 注册全部内置面板（AppShell 挂载时调用；幂等——同 id 覆盖）。 */
export function registerBuiltinPanels(): void {
  for (const def of BUILTIN_PANELS) panelRegistry.registerPanel(def)
}
