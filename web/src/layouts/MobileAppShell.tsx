/**
 * MobileAppShell — 手机端外壳（聊天为主角的重新设计）。
 *
 * 布局原则：
 *   - 聊天（agent 视图）是默认主视图，全屏沉浸 —— 无常驻底部导航。
 *   - 导航收进顶栏：☰ 抽屉（会话列表）/ 返回按钮（工具页、终端、SubAgent）/
 *     顶栏布局项（新会话、工具、设置，slot 系统驱动）。
 *   - `mobile.bottom_nav` slot 按需渲染：仅当用户把布局项移入该 slot 时
 *     才出现底部导航条（新样式：pill active + 触摸反馈）。默认配置为空。
 *
 * 不变量：AgentPanel 始终挂载（display:none 切换视图）。条件渲染卸载会
 * 销毁 AgentPanel 的 MessageStore/ProgressStore（useRef 随组件卸载丢失），
 * 切回会话时重建空 store → 依赖 fetchHistory + hydration 恢复，API 竞态下
 * 迭代可能少。保持挂载则流式状态持续更新，切回立即显示完整历史。
 */
import { lazy, Suspense, useEffect, useMemo, useRef, useState } from 'react'
import { ArrowLeft, Bot, FileDiff, Files, Info, ListChecks, Loader2, Menu, Plus, Search, Settings, SquareTerminal, Wrench, X } from 'lucide-react'

import { AgentPanel } from '@/workspace/panels/AgentPanel'
const TerminalPanel = lazy(() =>
  import('@/workspace/panels/TerminalPanel').then(m => ({ default: m.TerminalPanel })))
const FilePanel = lazy(() =>
  import('@/workspace/panels/FilePanel').then(m => ({ default: m.FilePanel })))
const DiffPanel = lazy(() =>
  import('@/workspace/panels/DiffPanel').then(m => ({ default: m.DiffPanel })))
const ReviewPanel = lazy(() =>
  import('@/workspace/panels/ReviewPanel').then(m => ({ default: m.ReviewPanel })))
const BackgroundPanel = lazy(() =>
  import('@/workspace/panels/BackgroundPanel').then(m => ({ default: m.BackgroundPanel })))
import type { SessionInfo as SessionInfoType } from '@/types/shared'
import { SessionSidebar } from '@/components/session/SessionSidebar'
import { InfoBar } from '@/plugins/InfoBar'
import { PluginPanelContainer } from '@/plugins/manager/PluginPanelContainer'
import { AmbienceBackground } from '@/ambience/AmbienceRoot'
import { PluginView } from '@/plugin-runtime/PluginView'
import { registerMobileAgentOpener } from '@/lib/mobileNav'
import { usePluginViewPanels } from '@/plugin-runtime/usePluginViewPanels'
import { useKeyboardInset } from '@/hooks/useKeyboardInset'
import { pluginIcon } from '@/plugin-runtime/pluginIcons'
import { useLayoutItems } from '@/plugin-runtime/layoutRegistry'
import { BUILTIN_LAYOUT_ITEMS, type LayoutItem } from '@/plugin-runtime/layoutTypes'

const SettingsDialog = lazy(() =>
  import('@/components/settings/SettingsDialog').then(m => ({ default: m.SettingsDialog })))
import { Button } from '@/components/ui/button'
import { DockviewContext, type DockviewContextValue } from '@/workspace/types'
import { RightSidebarControlContext } from '@/components/sidebar/RightSidebarControl'
import { useAuth } from '@/hooks/useAuth'
import { useCwd } from '@/providers/CwdProvider'
import { useI18n } from '@/providers/i18n'
import { useSessionStore } from '@/hooks/useSessionStore'
import { useOptionalPluginRuntime } from '@/plugin-runtime'
import { useTabManager } from '@/hooks/useTabManager'
import { useTheme } from '@/hooks/useTheme'
import { useWSConnection } from '@/providers/WSProvider'
import { useTerminal } from '@/hooks/useTerminal'
import { closeMobileWorkView, pushMobileWorkView, useMobileWorkView, type MobileWorkView } from '@/workspace/mobileWorkView'
import { WorkspaceActionsContext, createTabWorkspaceActionHandler } from '@/workspace/workspaceActions'
// 宿主深链：`?xbot_panel=<id>` ⇒ 直达内置面板（原生壳「终端/文件/任务」入口用；纯解析在 panelRequest）
import { mobileViewForPanel, parsePanelQuery } from '@/workspace/panelRequest'
// 面板**本体**渲染（与宿主嵌入模式 `EmbedPanelShell` 共用同一份实现，⛔ 别在此另写 switch）
import { renderPanelBody, type PluginViewRef } from '@/workspace/panelRender'
// `PanelProps` 构造（与嵌入模式共用）
import { mobileTerminalProps } from '@/workspace/panelProps'
import { cn } from '@/lib/utils'
import type { SidebarPanel } from '@/components/sidebar/RightSidebar'
import type { PanelProps } from '@/workspace/panels/types'

type MobileView = 'agent' | 'detail' | 'terminal' | 'work'

const PANEL_BUTTONS: { panel: SidebarPanel; icon: typeof Files; labelKey: string }[] = [
  { panel: 'files', icon: Files, labelKey: 'sidebar.files' },
  { panel: 'search', icon: Search, labelKey: 'sidebar.search' },
  { panel: 'info', icon: Info, labelKey: 'sidebar.info' },
  { panel: 'tasks', icon: ListChecks, labelKey: 'sidebar.tasks' },
  { panel: 'terminal', icon: SquareTerminal, labelKey: 'sidebar.terminal' },
]

const mobilePanelProps: PanelProps = {
  params: {
    tabId: 'mobile-agent',
    type: 'agent',
    title: 'Agent',
    icon: 'bot',
    closable: false,
    active: true,
  },
  api: {} as PanelProps['api'],
  containerApi: {} as PanelProps['containerApi'],
}

export function MobileAppShell() {
  const tabManager = useTabManager()
  const sessionStore = useSessionStore()
  const theme = useTheme()
  const i18n = useI18n()
  const ws = useWSConnection()
  const cwd = useCwd()
  const auth = useAuth()
  const { t } = i18n
  // 软键盘补偿（2026-09-27 用户报告「安卓浏览器键盘盖住输入框」）：根容器
  // fixed inset-0 锚定【布局视口】，键盘弹出时布局视口底部正被键盘盖住。
  // index.html 已加 interactive-widget=resizes-content（新 Chrome/Firefox 直接
  // 缩小布局视口，此时本补偿量算出来是 0 —— 两机制天然互斥）；对不认识该
  // 参数的浏览器（iOS Safari / 老安卓 / 国产 WebView），用 visualViewport
  // 实测的键盘高度把内容区垫上去。桌面无软键盘 ⇒ 恒 0，零副作用。
  const keyboardInset = useKeyboardInset()
  const [drawerOpen, setDrawerOpen] = useState(false)
  // Keep SessionSidebar permanently mounted after first open (or idle warm-up)
  // so opening/closing the mobile drawer is a pure GPU translate3d transition
  // with ZERO React mount/unmount or virtualizer rebuild on the animation frame.
  const [drawerMounted, setDrawerMounted] = useState(false)
  useEffect(() => {
    if (drawerOpen) {
      setDrawerMounted(true)
      return
    }
    if (drawerMounted) return
    const timer = window.setTimeout(() => setDrawerMounted(true), 600)
    return () => window.clearTimeout(timer)
  }, [drawerOpen, drawerMounted])
  useEffect(() => {
    if (!drawerOpen) return
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setDrawerOpen(false)
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [drawerOpen])
  const [settingsOpen, setSettingsOpen] = useState(false)
  const [view, setView] = useState<MobileView>('agent')
  const [activePanel, setActivePanel] = useState<SidebarPanel>('info')
  const [activeTerminalId, setActiveTerminalId] = useState<string | null>(null)
  // SubAgent being viewed (mobile has no Dockview tab container — render the
  // AgentPanel in sub-agent mode directly, like a desktop tab).
  const [subAgentView, setSubAgentView] = useState<{
    subAgentRole?: string
    subAgentInstance?: string
    parentChatID?: string
    parentChannel?: string
    agentChatID?: string
  } | null>(null)

  const terminalManager = useTerminal(tabManager, (terminalId) => {
    setActiveTerminalId(terminalId)
    setView('terminal')
  })

  // 全屏工作视图（文件预览 / 插件动态视图）：手机端没有 Dockview，
  // openTab 的目标在这里以全屏页呈现（review 改为从下向上弹出的抽屉，不覆盖主视图）。
  const workView = useMobileWorkView()
  const workReturnViewRef = useRef<MobileView>('agent')
  useEffect(() => {
    if (workView && workView.kind !== 'review') {
      setView((prev) => {
        if (prev !== 'work') workReturnViewRef.current = prev
        return 'work'
      })
    }
  }, [workView])

  // 宿主深链：`?xbot_panel=<id>` ⇒ 直接落该内置面板（原生壳的「终端/文件/任务」入口用）。
  // ⛔ 白名单解析在 `workspace/panelRequest.ts`（未知 id ⇒ null ⇒ 保持默认视图，不渲染空壳）。
  useEffect(() => {
    const panel = parsePanelQuery(window.location.search)
    if (!panel) return
    const nextView = mobileViewForPanel(panel)
    if (!nextView) return
    setActivePanel(panel)
    setView(nextView)
  }, [])

  // 手机端无 Dockview——FileExplorer/FileSearch 等的 openTab(file/plugin)
  // 路由到全屏工作视图（其余类型维持原行为，如 SubAgent 专用机制）。
  const mobileTabManager = useMemo(() => ({
    ...tabManager,
    openTab: (input: Parameters<typeof tabManager.openTab>[0]): string => {
      if (input.type === 'file' && input.data?.filePath) {
        const d = input.data as {
          editorId?: string
          initialLine?: number
          initialHighlight?: { startLine: number; endLine?: number }
          fileLanguage?: string
          fileViewMode?: 'editor' | 'preview'
        }
        pushMobileWorkView({
          kind: 'file',
          title: input.title,
          filePath: input.data.filePath as string,
          editorId: d.editorId,
          initialLine: d.initialLine,
          initialHighlight: d.initialHighlight,
          fileLanguage: d.fileLanguage,
          fileViewMode: d.fileViewMode,
        })
        return ''
      }
      if (input.type === 'plugin' && input.data?.viewId) {
        const d = input.data as {
          viewId: string
          viewKey?: string
          viewParams?: Record<string, unknown>
        }
        pushMobileWorkView({
          kind: 'plugin',
          title: input.title,
          viewId: d.viewId,
          viewKey: d.viewKey,
          viewParams: d.viewParams,
        })
        return ''
      }
      if (input.type === 'diff') {
        const d = input.data as {
          diffKey?: string
          original?: string
          modified?: string
          diffPath?: string
          diffScope?: string
          editorId?: string
        }
        pushMobileWorkView({
          kind: 'diff',
          title: input.title,
          diffKey: d.diffKey,
          original: d.original ?? '',
          modified: d.modified ?? '',
          diffPath: d.diffPath,
          diffScope: d.diffScope,
          editorId: d.editorId,
        })
        return ''
      }
      if (input.type === 'background') {
        // TasksPanel 点击后台任务 → 全屏任务详情（BackgroundPanel）。手机端
        // 无 Dockview tab 容器（AgentPanel 直渲染，api=null）——透传原始 openTab
        // 只会进 pending 队列永不执行（点击无反应，进不了详情页）。
        const d = input.data as {
          taskID?: string
          command?: string
          taskChannel?: string
          taskChatID?: string
        }
        pushMobileWorkView({
          kind: 'background',
          title: input.title,
          taskID: d.taskID ?? '',
          command: d.command,
          taskChannel: d.taskChannel,
          taskChatID: d.taskChatID,
        })
        return ''
      }
      return tabManager.openTab(input)
    },
  }), [tabManager])

  // 布局定制：顶栏操作区由 slot 注册表驱动；bottom_nav 按需渲染（默认空）。
  const bottomNavItems = useLayoutItems('mobile.bottom_nav')
  const topBarItems = useLayoutItems('mobile.top_bar')

  const rightSidebar = useMemo(() => ({
    openPanel: (panel: SidebarPanel) => {
      setActivePanel(panel)
      setView('detail')
    },
  }), [])

  const pluginRuntime = useOptionalPluginRuntime()
  const cwdRef = useRef(cwd.cwd)
  cwdRef.current = cwd.cwd
  const workspaceActionsValue = useMemo(
    () =>
      createTabWorkspaceActionHandler({
        openTab: mobileTabManager.openTab,
        splitRight: mobileTabManager.splitRight,
        getCwd: () => cwdRef.current,
        isMobile: true,
      }),
    [mobileTabManager.openTab, mobileTabManager.splitRight],
  )

  const ctxValue = useMemo<DockviewContextValue>(() => ({
    theme,
    i18n,
    ws,
    cwd,
    auth,
    sessionStore,
    rightSidebar,
    pluginRuntime,
    workspaceActions: workspaceActionsValue,
  }), [auth, cwd, i18n, pluginRuntime, rightSidebar, sessionStore, theme, ws, workspaceActionsValue])

  const agentTitle = subAgentView
    ? (subAgentView.subAgentRole ?? 'SubAgent')
    : sessionStore.activeSession
      ? sessionStore.sessions.find((s) => s.chatID === sessionStore.activeSession?.chatID && s.channel === sessionStore.activeSession?.channel)?.label
        ?? sessionStore.activeSession.chatID
      : 'Agent'

  // 顶栏标题随视图切换：agent → 会话名 / detail → 工具 / terminal → 终端名 /
  // work → 工作视图标题（文件名 / 插件视图名）。
  const headerTitle = view === 'terminal'
    ? (terminalManager.terminals.find((tm) => tm.id === activeTerminalId)?.title ?? 'Terminal')
    : view === 'work'
      ? (workView?.title ?? '')
      : view === 'detail'
        ? t('agent.tools')
        : agentTitle

  // Mobile AgentPanel props: when viewing a SubAgent, pass the sub-agent params
  // so AgentPanel switches into SubAgent mode (get_session_messages + agent
  // SSE route); otherwise render the main active session.
  const agentPanelProps: PanelProps = subAgentView
    ? {
        params: {
          tabId: `mobile-subagent-${subAgentView.agentChatID ?? subAgentView.subAgentRole ?? 'x'}`,
          type: 'agent',
          title: subAgentView.subAgentRole ?? 'SubAgent',
          icon: 'bot',
          closable: true,
          active: true,
          subAgentRole: subAgentView.subAgentRole,
          subAgentInstance: subAgentView.subAgentInstance,
          parentChatID: subAgentView.parentChatID,
          parentChannel: subAgentView.parentChannel,
          agentChatID: subAgentView.agentChatID,
        },
        api: {} as PanelProps['api'],
        containerApi: {} as PanelProps['containerApi'],
      }
    : mobilePanelProps

  const createSession = async () => {
    const id = await sessionStore.createSession()
    if (id) {
      setDrawerOpen(false)
      setSubAgentView(null)
      setView('agent')
    }
  }

  const handleSubAgentSelect = (subAgent: SessionInfoType) => {
    setSubAgentView({
      subAgentRole: subAgent.role,
      subAgentInstance: subAgent.instance,
      parentChatID: subAgent.parentChatID,
      parentChannel: subAgent.parentChannel,
      agentChatID: subAgent.agentChatID,
    })
    setDrawerOpen(false)
    setView('agent')
  }

  // 面板（如 TasksPanel 的 SubAgent 行）在手机端没有 dockview tab 可开 —— 注册
  // opener 让它们请求宿主切到 agent 视图并选中该子代理（用户报告："手机端 task
  // view 里 subagent 无法点开交互"）。卸载时注销，桌面端 openMobileAgent 返回
  // false → 面板回退到 tabManager.openTab。
  useEffect(() => {
    registerMobileAgentOpener((target) => {
      setSubAgentView({
        subAgentRole: target.subAgentRole,
        subAgentInstance: target.subAgentInstance,
        parentChatID: target.parentChatID,
        parentChannel: target.parentChannel,
        agentChatID: target.agentChatID,
      })
      setDrawerOpen(false)
      setView('agent')
    })
    return () => registerMobileAgentOpener(null)
  }, [])

  // 顶栏左侧按钮：非 agent 视图 → 返回上一级；SubAgent 视图 → 返回主会话；
  // agent 视图 → ☰ 打开会话抽屉。
  const handleHeaderNav = () => {
    if (view === 'work') {
      // 工作视图 → 关闭并回到打开前的视图（从聊天点开则一步回聊天，从工具页点开则回工具页）。
      closeMobileWorkView()
      setView(workReturnViewRef.current)
    } else if (view === 'terminal') {
      setView('detail')
    } else if (view === 'detail') {
      setView('agent')
    } else if (subAgentView) {
      setSubAgentView(null)
    } else {
      setDrawerOpen(true)
    }
  }
  const headerNavLabel = view === 'agent' && !subAgentView ? t('sidebar.sessions') : t('common.back')

  return (
    <WorkspaceActionsContext.Provider value={workspaceActionsValue}>
    <DockviewContext.Provider value={ctxValue}>
      <RightSidebarControlContext.Provider value={rightSidebar}>
        {/* fixed inset-0 (NOT h-dvh / h-full): iOS PWA standalone stops BOTH
         *  100dvh AND the height:100% chain at the safe area (~34px above the
         *  screen edge) — a dead strip remained below the input box (user-
         *  reported 3×). Fixed positioning anchors to all four edges of the
         *  LAYOUT viewport, which DOES span the full screen under
         *  viewport-fit=cover. This is the community-verified iOS PWA
         *  full-bleed fix. */}
        <div
          className="fixed inset-0 flex flex-col overflow-clip bg-bg-primary text-text-primary"
          style={keyboardInset > 0 ? { paddingBottom: `${keyboardInset}px` } : undefined}
        >
          {/* Ambience 壁纸层（z:0）——第一子元素 */}
          <AmbienceBackground />
          {/* relative（定位元素）必须保留在 header/main/nav 上：壁纸层是
              absolute z-0 定位元素，CSS 层叠规则下 z-0 定位元素画在普通流
              元素之上——无 relative 的内容会被壁纸完全遮挡。 */}
          <header className="relative flex shrink-0 items-center gap-0.5 border-b border-border-subtle pr-1.5 backdrop-blur-md" style={{ background: 'var(--surface-glass)', paddingTop: 'var(--safe-area-top)', height: 'calc(3rem + var(--safe-area-top))' }}>
            <Button type="button" variant="ghost" size="icon" aria-label={headerNavLabel} onClick={handleHeaderNav}>
              {view === 'agent' && !subAgentView ? <Menu className="size-5" /> : <ArrowLeft className="size-5" />}
            </Button>
            <div className="min-w-0 flex-1 truncate px-1 text-[15px] font-semibold tracking-tight">{headerTitle}</div>
            <PluginPanelContainer container="status_bar_right" />
            {topBarItems.map((item) => renderTopBarItem(item, {
              view,
              activePanel,
              onCreateSession: () => void createSession(),
              onOpenSettings: () => setSettingsOpen(true),
              onSelectView: (v: MobileView) => setView(v),
              onOpenPanel: (panel: SidebarPanel) => { setActivePanel(panel); setView('detail') },
              t,
            }))}
          </header>

          <main className="relative min-h-0 flex-1 overflow-hidden">
            {/* Agent 面板始终挂载（display:none 切换视图）——见文件头不变量说明。 */}
            <div className="h-full" style={{ display: view === 'agent' ? undefined : 'none' }}>
              <AgentPanel {...agentPanelProps} />
            </div>
            {view === 'work' && workView ? (
              <div className="h-full">
                {workView.kind === 'file' ? (
                  <Suspense fallback={<div className="flex h-full items-center justify-center"><Loader2 className="size-6 animate-spin text-muted-foreground" /></div>}>
                    <FilePanel
                      params={{
                        tabId: `mobile-file-${workView.filePath}`,
                        type: 'file',
                        title: workView.title,
                        icon: 'file',
                        closable: true,
                        active: true,
                        filePath: workView.filePath,
                        editorId: workView.editorId,
                        initialLine: workView.initialLine,
                        initialHighlight: workView.initialHighlight,
                        fileLanguage: workView.fileLanguage,
                        fileViewMode: workView.fileViewMode,
                      }}
                      api={{} as PanelProps['api']}
                      containerApi={{} as PanelProps['containerApi']}
                    />
                  </Suspense>
                ) : workView.kind === 'diff' ? (
                  <Suspense fallback={<div className="flex h-full items-center justify-center"><Loader2 className="size-6 animate-spin text-muted-foreground" /></div>}>
                    <DiffPanel
                      params={{
                        tabId: `mobile-diff-${workView.diffKey ?? workView.title}`,
                        type: 'diff',
                        title: workView.title,
                        icon: 'file-diff',
                        closable: true,
                        active: true,
                        diffKey: workView.diffKey,
                        original: workView.original,
                        modified: workView.modified,
                        diffPath: workView.diffPath,
                        diffScope: workView.diffScope,
                        editorId: workView.editorId,
                      }}
                      api={{} as PanelProps['api']}
                      containerApi={{} as PanelProps['containerApi']}
                    />
                  </Suspense>
                ) : workView.kind === 'review' ? (
                  <Suspense fallback={<div className="flex h-full items-center justify-center"><Loader2 className="size-6 animate-spin text-muted-foreground" /></div>}>
                    <ReviewPanel
                      params={{
                        tabId: 'mobile-review',
                        type: 'review',
                        title: workView.title,
                        icon: 'file-diff',
                        closable: true,
                        active: true,
                        reviewTurnLabel: workView.turnLabel,
                        reviewChannel: workView.channel,
                        reviewChatID: workView.chatID,
                        reviewTurnID: workView.turnID,
                        reviewFiles: workView.files,
                        reviewTotalAdded: workView.totalAdded,
                        reviewTotalRemoved: workView.totalRemoved,
                        reviewFocusPath: workView.focusPath,
                        revealNonce: workView.revealNonce,
                      }}
                      api={{} as PanelProps['api']}
                      containerApi={{} as PanelProps['containerApi']}
                    />
                  </Suspense>
               ) : workView.kind === 'background' ? (
                  <Suspense fallback={<div className="flex h-full items-center justify-center"><Loader2 className="size-6 animate-spin text-muted-foreground" /></div>}>
                    <BackgroundPanel
                      params={{
                        tabId: `mobile-bg-${workView.taskID}`,
                        type: 'background',
                        title: workView.title,
                        icon: 'background',
                        closable: true,
                        active: true,
                        taskID: workView.taskID,
                        command: workView.command,
                        taskChannel: workView.taskChannel,
                        taskChatID: workView.taskChatID,
                      }}
                      api={{} as PanelProps['api']}
                      containerApi={{} as PanelProps['containerApi']}
                    />
                  </Suspense>
                ) : (
                  <MobilePluginWorkView view={workView} />
                )}
              </div>
            ) : view !== 'agent' && (
              view === 'terminal' && activeTerminalId ? (
                <div className="h-full">
                  <Suspense fallback={<div className="flex h-full items-center justify-center"><Loader2 className="size-6 animate-spin text-muted-foreground" /></div>}>
                    <TerminalPanel {...mobileTerminalProps(activeTerminalId)} />
                  </Suspense>
                </div>
              ) : (
              <MobileDetail
                activePanel={activePanel}
                onPanelChange={setActivePanel}
                tabManager={mobileTabManager}
                terminalManager={terminalManager}
              />
              )
            )}
          </main>

          {/* Status bar (InfoBar) — same position as desktop AppShell (bottom
           *  of main). Its height absorbs the iOS safe area, so the rounded
           *  screen corners clip THIS bar's background instead of the input
           *  box above, and the plugin status spans finally show on mobile. */}
          <InfoBar />

          {/* 按需底部导航：仅当用户把布局项移入 mobile.bottom_nav 时渲染。 */}
          {bottomNavItems.length > 0 && (
            <nav className="relative grid shrink-0 border-t border-border bg-bg-secondary" style={{ paddingBottom: 'var(--safe-area-bottom)', height: 'calc(3.5rem + var(--safe-area-bottom))', gridTemplateColumns: `repeat(${bottomNavItems.length}, minmax(0, 1fr))` }}>
              {bottomNavItems.map((item) => renderBottomNavItem(item, {
                view,
                activePanel,
                onSelect: (v: MobileView) => setView(v),
                onOpenPanel: (panel: SidebarPanel) => { setActivePanel(panel); setView('detail') },
                t,
              }))}
            </nav>
          )}

          {/* Mobile slide-up bottom sheet for Turn Review (1-tap dismiss back to chat) */}
          {workView?.kind === 'review' && (
            <div
              data-testid="mobile-review-sheet"
              className="fixed inset-0 z-50 flex flex-col justify-end"
            >
              <div
                data-testid="mobile-review-backdrop"
                onClick={closeMobileWorkView}
                className="absolute inset-0 bg-black/50 backdrop-blur-[2px]"
              />
              <section
                role="dialog"
                aria-modal="true"
                aria-label="Review"
                style={{ paddingBottom: 'var(--safe-area-bottom)' }}
                className="relative z-10 flex h-[88dvh] w-full flex-col overflow-hidden rounded-t-2xl border-t border-border bg-bg-primary shadow-2xl"
              >
                {/* Drag handle + compact header with 1-tap close */}
                <div className="flex shrink-0 flex-col border-b border-border/70 bg-bg-secondary/70">
                  <div
                    onClick={closeMobileWorkView}
                    className="flex justify-center pt-2 pb-1"
                  >
                    <span className="h-1 w-10 rounded-full bg-border" />
                  </div>
                  <div className="flex items-center justify-between px-3 pb-2">
                    <div className="flex items-center gap-1.5 text-sm font-medium text-text-primary">
                      <FileDiff className="size-4 text-accent" />
                      <span>Review</span>
                    </div>
                    <button
                      type="button"
                      data-testid="mobile-review-close"
                      onClick={closeMobileWorkView}
                      aria-label={t('common.close')}
                      className="inline-flex size-8 items-center justify-center rounded-full text-text-muted transition-colors active:bg-bg-tertiary hover:text-text-primary"
                    >
                      <X className="size-4" />
                    </button>
                  </div>
                </div>
                <div className="min-h-0 flex-1 overflow-hidden">
                  <Suspense fallback={<div className="flex h-full items-center justify-center"><Loader2 className="size-6 animate-spin text-muted-foreground" /></div>}>
                    <ReviewPanel
                      params={{
                        tabId: 'mobile-review',
                        type: 'review',
                        title: workView.title,
                        icon: 'file-diff',
                        closable: true,
                        active: true,
                        reviewTurnLabel: workView.turnLabel,
                        reviewChannel: workView.channel,
                        reviewChatID: workView.chatID,
                        reviewTurnID: workView.turnID,
                        reviewFiles: workView.files,
                        reviewTotalAdded: workView.totalAdded,
                        reviewTotalRemoved: workView.totalRemoved,
                        reviewFocusPath: workView.focusPath,
                        revealNonce: workView.revealNonce,
                      }}
                      api={{} as PanelProps['api']}
                      containerApi={{} as PanelProps['containerApi']}
                    />
                  </Suspense>
                </div>
              </section>
            </div>
          )}

          {/* Persistent GPU-composited mobile session drawer: pure translate3d + opacity, zero mount/unmount jank */}
          <div
            aria-hidden={!drawerOpen}
            className={cn(
              'fixed inset-0 z-50 transition-opacity duration-200 ease-[cubic-bezier(0.22,1,0.36,1)]',
              drawerOpen ? 'pointer-events-auto opacity-100' : 'pointer-events-none opacity-0',
            )}
          >
            <div
              onClick={() => setDrawerOpen(false)}
              className="absolute inset-0 bg-black/40"
            />
            <aside
              role="dialog"
              aria-modal={drawerOpen}
              aria-label={drawerOpen ? t('sidebar.sessions') : undefined}
              data-testid="mobile-session-drawer"
              data-open={drawerOpen ? 'true' : 'false'}
              style={{
                paddingTop: 'var(--safe-area-top)',
                transform: drawerOpen ? 'translate3d(0, 0, 0)' : 'translate3d(-100%, 0, 0)',
              }}
              className="absolute inset-y-0 left-0 flex h-full w-[86vw] max-w-[360px] flex-col border-r border-border bg-bg-secondary shadow-xl will-change-transform [contain:layout_style_paint] transition-transform duration-220 ease-[cubic-bezier(0.22,1,0.36,1)]"
            >
              {drawerMounted && (
                <SessionSidebar
                  tabManager={tabManager}
                  onSessionSelected={() => setDrawerOpen(false)}
                  onSubAgentSelect={handleSubAgentSelect}
                />
              )}
            </aside>
          </div>

          <Suspense fallback={null}>
            <SettingsDialog open={settingsOpen} onOpenChange={setSettingsOpen} />
          </Suspense>
        </div>
      </RightSidebarControlContext.Provider>
    </DockviewContext.Provider>
    </WorkspaceActionsContext.Provider>
  )
}

/**
 * 渲染按需底部导航的一个布局项（用户把项移入 mobile.bottom_nav 时出现）。
 * 内置项按 id 分派到对应视图/动作；插件 view 项打开工具页对应 tab。
 */
function renderBottomNavItem(item: LayoutItem, actions: {
  view: MobileView
  activePanel: SidebarPanel
  onSelect: (v: MobileView) => void
  onOpenPanel: (panel: SidebarPanel) => void
  t: (k: string) => string
}) {
  const { view, activePanel, onSelect, onOpenPanel, t } = actions
  const active =
    item.id === BUILTIN_LAYOUT_ITEMS.mobileTools
      ? view === 'detail' || view === 'terminal'
      : view === 'detail' && activePanel === (item.id as SidebarPanel)
  const Icon = iconForItem(item)
  const label = item.labelKey ? t(item.labelKey) : item.title

  const handleClick = () => {
    if (item.id === BUILTIN_LAYOUT_ITEMS.mobileTools) {
      onSelect('detail')
    } else {
      // 插件 view 项 → 打开工具页对应 tab。
      onOpenPanel(item.id as SidebarPanel)
    }
  }

  return (
    <button
      key={item.id}
      type="button"
      aria-label={label}
      aria-current={active ? 'page' : undefined}
      className="flex min-w-0 flex-col items-center justify-center gap-0.5 px-1 text-xs transition-transform active:scale-95"
      onClick={handleClick}
    >
      <span className={cn(
        'flex h-7 w-12 items-center justify-center rounded-full transition-colors',
        active && 'bg-accent/15',
      )}>
        {Icon ? <Icon className={cn('size-5', active && 'text-accent')} /> : null}
      </span>
      <span className={cn('w-full truncate text-center', active ? 'font-medium text-accent' : 'text-text-secondary')}>{label}</span>
    </button>
  )
}

/** 按布局项 id 解析 lucide 图标组件（内置项 + 插件 view 图标）。 */
function iconForItem(item: LayoutItem) {
  const icons: Record<string, typeof Bot> = {
    // mobileTools opens the AGGREGATE tools page (files/search/info/tasks/
    // terminal tabs) — NOT just a terminal. Wrench matches its "工具" label;
    // SquareTerminal here was misleading (it is the terminal PANEL's icon).
    [BUILTIN_LAYOUT_ITEMS.mobileTools]: Wrench,
    [BUILTIN_LAYOUT_ITEMS.mobileNewChat]: Plus,
    [BUILTIN_LAYOUT_ITEMS.mobileSettings]: Settings,
    [BUILTIN_LAYOUT_ITEMS.desktopSessions]: Menu,
    [BUILTIN_LAYOUT_ITEMS.desktopFiles]: Files,
    [BUILTIN_LAYOUT_ITEMS.desktopSearch]: Search,
    [BUILTIN_LAYOUT_ITEMS.desktopInfo]: Info,
    [BUILTIN_LAYOUT_ITEMS.desktopTasks]: ListChecks,
    [BUILTIN_LAYOUT_ITEMS.desktopTerminal]: SquareTerminal,
  }
  return icons[item.id] ?? (item.icon ? pluginIcon(item.icon) : null)
}

/**
 * 渲染顶栏操作区的一个布局项。内置 +/设置/工具 按 id 分派动作并带 active 态；
 * 插件 view 项打开工具页对应 tab。
 */
function renderTopBarItem(item: LayoutItem, actions: {
  view: MobileView
  activePanel: SidebarPanel
  onCreateSession: () => void
  onOpenSettings: () => void
  onSelectView: (v: MobileView) => void
  onOpenPanel: (panel: SidebarPanel) => void
  t: (k: string) => string
}) {
  const { view, activePanel, onCreateSession, onOpenSettings, onSelectView, onOpenPanel, t } = actions
  const Icon = iconForItem(item)
  const label = item.labelKey ? t(item.labelKey) : item.title

  const active =
    item.id === BUILTIN_LAYOUT_ITEMS.mobileTools
      ? view === 'detail' || view === 'terminal'
      : view === 'detail' && activePanel === (item.id as SidebarPanel)

  const handleClick = () => {
    switch (item.id) {
      case BUILTIN_LAYOUT_ITEMS.mobileNewChat:
        onCreateSession()
        break
      case BUILTIN_LAYOUT_ITEMS.mobileSettings:
        onOpenSettings()
        break
      case BUILTIN_LAYOUT_ITEMS.mobileTools:
        onSelectView('detail')
        break
      default:
        // 插件 view 项 → 打开工具页对应 tab。
        onOpenPanel(item.id as SidebarPanel)
        break
    }
  }

  return (
    <Button
      key={item.id}
      type="button"
      variant="ghost"
      size="icon"
      aria-label={label}
      aria-current={active ? 'page' : undefined}
      onClick={handleClick}
      className={active ? 'text-accent' : undefined}
    >
      {Icon ? <Icon className="size-5" /> : null}
    </Button>
  )
}

/**
 * 手机端插件动态工作视图：按 viewId 从 PluginRuntime 查 view 贡献点，
 * 经 PluginView 渲染（viewParams 作为 props 传给插件组件——与桌面端
 * DockviewContainer.renderPluginView 同一渲染链）。
 */
function MobilePluginWorkView({ view: w }: { view: Extract<MobileWorkView, { kind: 'plugin' }> }) {
  const { t } = useI18n()
  const runtime = useOptionalPluginRuntime()
  const [entry, setEntry] = useState<{ pluginId: string; view: import('@/plugin-api').ViewContribution } | null>(null)

  useEffect(() => {
    if (!runtime) {
      setEntry(null)
      return
    }
    const resolve = () => {
      setEntry(runtime.listAllViews().find(({ view }) => view.id === w.viewId) ?? null)
    }
    resolve()
    const unsubscribe = runtime.subscribeViews(resolve)
    return unsubscribe
  }, [runtime, w.viewId])

  if (!entry) {
    return (
      <div className="flex h-full flex-col items-center justify-center gap-2 p-4 text-center text-sm text-text-muted">
        <div>{t('workspace.viewUnavailable', { viewId: w.viewId })}</div>
        <div className="text-xs">{t('workspace.pluginInactive')}</div>
      </div>
    )
  }

  return (
    <PluginView
      pluginId={entry.pluginId}
      view={entry.view}
      panelParams={{ viewParams: w.viewParams, title: w.title, viewId: w.viewId, viewKey: w.viewKey }}
    />
  )
}

function MobileDetail({
  activePanel,
  onPanelChange,
  tabManager,
  terminalManager,
}: {
  activePanel: SidebarPanel
  onPanelChange: (panel: SidebarPanel) => void
  tabManager: ReturnType<typeof useTabManager>
  terminalManager: ReturnType<typeof useTerminal>
}) {
  const { t } = useI18n()
  const pluginPanels = usePluginViewPanels('right_sidebar')
  const pluginViewsMap = new Map<string, PluginViewRef>(
    pluginPanels.map((p) => [p.id, { pluginId: p.pluginId, view: p.view }]),
  )

  // 内置面板 tab + 插件 view tab（动态）：图标 + 文字 label，可横滚。
  const buttons = [
    ...PANEL_BUTTONS.map((p) => ({ panel: p.panel, icon: p.icon, label: t(p.labelKey) })),
    ...pluginPanels.map((p) => ({ panel: p.id, icon: pluginIcon(p.view.icon), label: p.title })),
  ]

  return (
    <div className="flex h-full min-h-0 flex-col">
      <div role="tablist" className="flex shrink-0 items-center gap-1 overflow-x-auto border-b border-border px-2 py-1.5 [scrollbar-width:none] [&::-webkit-scrollbar]:hidden">
        {buttons.map(({ panel, icon: Icon, label }) => {
          const active = activePanel === panel
          return (
            <button
              key={panel}
              type="button"
              role="tab"
              aria-selected={active}
              onClick={() => onPanelChange(panel)}
              className={cn(
                'flex h-9 shrink-0 select-none items-center gap-1.5 rounded-full px-3.5 text-sm font-medium transition-colors active:scale-95',
                active
                  ? 'bg-accent/15 text-accent'
                  : 'text-text-secondary active:bg-bg-tertiary',
              )}
            >
              <Icon className="size-4 shrink-0" />
              <span className="whitespace-nowrap">{label}</span>
            </button>
          )
        })}
      </div>
      <div className="min-h-0 flex-1 overflow-hidden">
        {renderPanelBody(activePanel, tabManager, pluginViewsMap, terminalManager)}
      </div>
    </div>
  )
}
