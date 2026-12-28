/**
 * AppShell — 布局 v4「一切皆面板」。
 *
 *   PanelDock (200–460px, collapsible) · Dockview workspace (flex-1) · FloatingLayer
 *
 * 左栏 = PanelDock（docked 面板堆叠：会话/文件/搜索/信息/任务/终端/插件面板，
 * 统一经 panelRegistry 注册 + PanelChrome 外壳）；floating 面板渲染在根容器的
 * FloatingLayer（absolute inset-0，非 body portal）。原 SessionSidebar 容器与
 * 「会话|面板」segmented 已删——面板开 tab 的 dockview 入口一并移除（panel
 * 布局 v5：原 header 中列「模型 pill + think pill」删除（将来由居中插件实现），
 * 改嵌引擎路 TopRail（min-w-0 flex-1，插件徽章只在 rail 内排布，绝不推挤内置
 * 元素）；底部状态栏行 = SWUpdateButton + BottomRailBadges + 设置。
 * header（☰ + 连接点 + 会话名 / TopRail / 上下文环 + ⚙）承担折叠与设置入口。
 */
import { Suspense, lazy, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { Loader2, PanelLeft, Search, Settings } from 'lucide-react'

import { PanelDockProvider, PanelDock } from '@/components/panel/PanelLayout'
import { TopRail, BottomRailBadges } from '@/components/panel/rails'
import { registerBuiltinPanels } from '@/components/panel/builtinPanels'
import { SessionTimeMachine } from '@/components/session/SessionTimeMachine'
import { ShortcutsCheatsheetDialog } from '@/components/workspace/ShortcutsCheatsheetDialog'
import { LineagePopover } from '@/components/session/LineagePopover'
import { EdgePeekDrawer } from '@/layouts/EdgePeekDrawer'
import { RightContextDrawer, type RightDrawerView } from '@/components/sidebar/RightContextDrawer'
import { RightDrawerOverviewPopover } from '@/components/sidebar/RightDrawerOverviewPopover'
import { GlobalAsksBadge } from '@/components/agent/GlobalAsksBadge'
import { DebugToolbar } from '@/workspace/panels/DebugToolbar'
import {
  dispatchOpenSessionTimeMachine,
  setFocusReadingModeState,
  subscribeToggleFocusReadingMode,
} from '@/lib/sessionEvents'
import type { SidebarPanel } from '@/components/sidebar/RightSidebar'
import { RightSidebarControlContext } from '@/components/sidebar/RightSidebarControl'
import { AmbienceBackground } from '@/ambience/AmbienceRoot'
import { DockviewContainer } from '@/workspace/DockviewContainer'
import { MobileAppShell } from '@/layouts/MobileAppShell'
import { useIsMobile } from '@/hooks/useIsMobile'
import { useTabManager } from '@/hooks/useTabManager'
import { useKeyboardInset } from '@/hooks/useKeyboardInset'
import { useNewSessionShortcut } from '@/hooks/useNewSessionShortcut'

import { registerEditorTabOpener } from '@/plugin-runtime/editorTabs'
import {
  flushPluginViewRequest,
  onPluginViewRequest,
  parsePluginViewQuery,
  requestOpenPluginView,
} from '@/plugin-runtime/pluginViewRequest'
// 宿主深链：`?xbot_panel=<id>` ⇒ 直达内置面板（原生壳「终端/文件/任务」入口用；纯解析在 panelRequest）
import { parsePanelQuery } from '@/workspace/panelRequest'

/**
 * `window.__xbotOpenPluginView` 的形状 —— 宿主（鸿蒙原生壳 / 外部自动化）用它打开
 * **任意**插件视图（零插件特判；见 pluginViewRequest.ts）。
 */
type PluginViewHook = (
  viewId: string,
  key?: string,
  params?: Record<string, unknown>,
  title?: string,
) => void
import { pushMobileWorkView } from '@/workspace/mobileWorkView'
import { useSessionStore } from '@/hooks/useSessionStore'
import { useWSConnection } from '@/hooks/useWSConnection'
import { useCwd } from '@/providers/CwdProvider'
import {
  WorkspaceActionsContext,
  createTabWorkspaceActionHandler,
  registerWorkspaceActionHandler,
} from '@/workspace/workspaceActions'
import { useI18n } from '@/providers/i18n'
import { cn } from '@/lib/utils'
import { useLayoutPersistence } from '@/hooks/useLayoutPersistence'
import { notifyUIMotion } from '@/lib/scrollActivity'
import { syncSettingToServer, SETTINGS_SYNCED_EVENT } from '@/lib/userSettings'
import { commands } from '@/lib/commandRouter'
import { openAgentSessionTab } from '@/lib/sessionTabs'
import type { SettingsCategory } from '@/components/settings/SettingsDialog'
import { UpdateReminder } from '@/components/UpdateReminder'
import { CommandPalette, type PaletteMode } from '@/components/workspace/CommandPalette'
import { WorkspaceBootSequence } from '@/components/workspace/WorkspaceBootSequence'

// 内置面板（core.*）注册——模块级幂等调用（同 id 覆盖，与
// registerBuiltinLayoutItems 在 App.tsx 模块级注册的模式一致）。
registerBuiltinPanels()

// SettingsDialog is only needed when the user opens settings — lazy-load it
// so its code (form components, etc.) is not on the initial render path.
const SWUpdateButton = lazy(() => import('@/components/SWUpdateButton').then(m => ({ default: m.SWUpdateButton })))
const SettingsDialog = lazy(() =>
  import('@/components/settings/SettingsDialog').then(m => ({ default: m.SettingsDialog })))

const MIN_LEFT_WIDTH = 200
const MAX_LEFT_WIDTH = 460
const LEFT_RATIO = 0.22
const LEFT_WIDTH_KEY = 'xbot:leftSidebarWidth'
const LEFT_COLLAPSED_KEY = 'xbot:leftSidebarCollapsed'

const MIN_RIGHT_WIDTH = 240
const MAX_RIGHT_WIDTH = 460
const DEFAULT_RIGHT_WIDTH = 300
const RIGHT_WIDTH_KEY = 'xbot:rightDrawerWidth'
const RIGHT_OPEN_KEY = 'xbot:rightDrawerOpen'

export function AppShell() {
  const isMobile = useIsMobile()
  const { t } = useI18n()
  const tabManager = useTabManager()
  const ws = useWSConnection()
  const cwd = useCwd()
  const cwdRef = useRef(cwd.cwd)
  cwdRef.current = cwd.cwd
  const [connected, setConnected] = useState(ws.connected)
  const sessionStore = useSessionStore()
  // WSProvider keeps its context value stable, so connection changes do not
  // re-render the shell unless we subscribe to the connection itself.
  useEffect(() => {
    setConnected(ws.connected)
    return ws.onConnectionChange(setConnected)
  }, [ws])
  // 软键盘补偿（安卓平板跑桌面布局 + 软键盘时输入框同样会被盖住）：
  // 详见 MobileAppShell 同款注释。桌面无软键盘 ⇒ 恒 0，零副作用。
  const keyboardInset = useKeyboardInset()
  const [leftWidth, setLeftWidth] = useState(() => {
    const stored = localStorage.getItem(LEFT_WIDTH_KEY)
    if (stored) {
      const w = Number(stored)
      if (!Number.isNaN(w)) return clampLeftWidth(w)
    }
    return adaptiveLeftWidth()
  })
  const [settingsOpen, setSettingsOpen] = useState(false)
  const [paletteOpen, setPaletteOpen] = useState(false)
  const [paletteMode, setPaletteMode] = useState<PaletteMode>('all')
  const [shortcutsOpen, setShortcutsOpen] = useState(false)
  const [bootReplayNonce, setBootReplayNonce] = useState(0)
  const [focusReadingMode, setFocusReadingMode] = useState(false)
  const prevWorkTabCountRef = useRef(0)

  const activeSessionTitle = useMemo(() => {
    const active = sessionStore.activeSession
    if (!active?.chatID) return ''
    const matched = sessionStore.sessions.find(
      (s) => s.chatID === active.chatID && (s.channel || 'web') === (active.channel || 'web'),
    )
    return matched?.label || active.chatID
  }, [sessionStore.activeSession, sessionStore.sessions])
  // 命令路由指定的设置分类（xbot://settings.open?section=llm）。
  const [settingsSection, setSettingsSection] = useState<SettingsCategory | undefined>()
  const [sidebarCollapsed, setSidebarCollapsed] = useState(() => {
    try {
      return localStorage.getItem(LEFT_COLLAPSED_KEY) === '1'
    } catch {
      return false
    }
  })
  const [leftResizing, setLeftResizing] = useState(false)
  const leftDragging = useRef(false)
  const leftUserSized = useRef(localStorage.getItem(LEFT_WIDTH_KEY) !== null)
  const leftWidthRef = useRef(leftWidth)

  const [rightDrawerOpen, setRightDrawerOpen] = useState(() => {
    try {
      return localStorage.getItem(RIGHT_OPEN_KEY) === '1'
    } catch {
      return false
    }
  })
  const [rightWidth, setRightWidth] = useState(() => {
    try {
      const stored = localStorage.getItem(RIGHT_WIDTH_KEY)
      if (stored) {
        const w = Number(stored)
        if (!Number.isNaN(w)) return clampRightWidth(w)
      }
    } catch {
      /* ignore */
    }
    return DEFAULT_RIGHT_WIDTH
  })
  const [rightResizing, setRightResizing] = useState(false)
  const [rightDrawerView, setRightDrawerView] = useState<RightDrawerView>('overview')
  const rightDragging = useRef(false)
  const rightWidthRef = useRef(rightWidth)

  useEffect(() => {
    try {
      localStorage.setItem(RIGHT_OPEN_KEY, rightDrawerOpen ? '1' : '0')
    } catch {
      /* storage unavailable */
    }
  }, [rightDrawerOpen])

  // Adaptive 3-Column rule: when a split work tab (Artifact/Review/Diff/File/etc.)
  // opens on screens < 1680px, automatically tuck away RightContextDrawer (+300px).
  useEffect(() => {
    const workCount = tabManager.tabs.filter(
      (tab) => tab.type !== 'agent' || Boolean(tab.data?.splitCompanion),
    ).length
    if (
      workCount > prevWorkTabCountRef.current &&
      typeof window !== 'undefined' &&
      window.innerWidth < 1680
    ) {
      setRightDrawerOpen(false)
    }
    prevWorkTabCountRef.current = workCount
  }, [tabManager.tabs])

  // Focus Reading Mode (⤢): collapses both sidebars for distraction-free review
  useEffect(() => {
    return subscribeToggleFocusReadingMode(() => {
      setFocusReadingMode((prev) => {
        const next = !prev
        setFocusReadingModeState(next)
        if (next) {
          setSidebarCollapsed(true)
          setRightDrawerOpen(false)
        } else {
          setSidebarCollapsed(false)
        }
        return next
      })
    })
  }, [])

  // 侧栏收起状态持久化（刷新后保持）——收起时 ActivityBar 常驻，点任意图标即展开。
  useEffect(() => {
    try {
      localStorage.setItem(LEFT_COLLAPSED_KEY, sidebarCollapsed ? '1' : '0')
    } catch {
      /* storage unavailable */
    }
  }, [sidebarCollapsed])

  // Persist and restore tab layout per session (Child 5 §3).
  useLayoutPersistence(tabManager, sessionStore)

  // ── 通用命令注册（commandRouter）──────────────────────────────────────
  // 让任何 UI（引导卡、插件、深链 `xbot://settings.open?section=llm`）都能
  // 直接唤起宿主面板，而不是写一句「点击右下角齿轮」让用户自己找。
  useEffect(
    () =>
      commands.registerAll([
        {
          id: 'settings.open',
          titleKey: 'settings.title',
          category: 'navigation',
          handler: (args) => {
            setSettingsSection(args.section as SettingsCategory | undefined)
            setSettingsOpen(true)
          },
        },
        {
          id: 'sidebar.toggle',
          titleKey: 'sidebar.toggle',
          category: 'navigation',
          handler: () => setSidebarCollapsed((v) => !v),
        },
        {
          id: 'session.new',
          titleKey: 'sidebar.newSession',
          category: 'sessions',
          handler: async () => {
            const id = await sessionStore.createSession()
            // desktop：创建后把新会话切到主编辑区（与侧栏点击 / fork 同一处理
            // —— 主区身份在 tab 的 sessionId 上，光改 activeSession 看不到切换）。
            if (id && !isMobile) openAgentSessionTab(tabManager, id)
          },
        },
        {
          id: 'input.focus',
          titleKey: 'agent.focusInput',
          category: 'agent',
          handler: () => {
            document.querySelector<HTMLElement>('[contenteditable="true"], textarea')?.focus()
          },
        },
        {
          id: 'commandPalette.open',
          titleKey: 'palette.title',
          category: 'navigation',
          keybinding: 'ctrl+k',
          handler: () => {
            setPaletteMode('all')
            setPaletteOpen(true)
          },
        },
        {
          id: 'commandPalette.files',
          titleKey: 'palette.placeholderFiles',
          category: 'navigation',
          keybinding: 'ctrl+p',
          handler: () => {
            setPaletteMode('files')
            setPaletteOpen(true)
          },
        },
        {
          id: 'workspace.replayBoot',
          titleKey: 'palette.replayBoot',
          category: 'navigation',
          handler: () => setBootReplayNonce((n) => n + 1),
        },
        {
          id: 'session.timeMachine',
          titleKey: 'session.timeMachineTitle',
          category: 'sessions',
          keybinding: 'ctrl+shift+f',
          handler: () => dispatchOpenSessionTimeMachine(),
        },
      ]),
    [sessionStore, tabManager, isMobile],
  )

  useNewSessionShortcut(() => commands.execute('session.new'), !isMobile)

  // 全局快捷键：Cmd/Ctrl+K (全部)、Cmd/Ctrl+P (快速跳文件)、Cmd/Ctrl+B (Zen 专注模式)
  useEffect(() => {
    if (isMobile) return
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.repeat || e.isComposing) return
      if (!(e.metaKey || e.ctrlKey) || e.altKey || e.shiftKey) return
      const key = e.key.toLowerCase()
      if (key === 'k') {
        // Reserve ⌘K / Ctrl+K globally for Command Palette even when composer
        // has focus (inline Markdown link edit lives on ⌘⇧K / selection toolbar).
        e.preventDefault()
        notifyUIMotion(300)
        setPaletteMode('all')
        setPaletteOpen((prev) => !prev)
      } else if (key === ',') {
        e.preventDefault()
        notifyUIMotion(300)
        setSettingsOpen((prev) => !prev)
      } else if (key === '/') {
        e.preventDefault()
        notifyUIMotion(300)
        setShortcutsOpen((prev) => !prev)
      } else if (key === 'p') {
        e.preventDefault()
        notifyUIMotion(300)
        setPaletteMode('files')
        setPaletteOpen(true)
      } else if (key === 'b') {
        const inRichEditor = Boolean(document.activeElement?.closest('.ProseMirror'))
        const hasSelection = window.getSelection()?.isCollapsed === false
        if (inRichEditor && hasSelection) return
        e.preventDefault()
        notifyUIMotion(300)
        setSidebarCollapsed((prev) => !prev)
      } else if (key === 'j') {
        e.preventDefault()
        notifyUIMotion(300)
        setRightDrawerOpen((prev) => !prev)
      }
    }
    window.addEventListener('keydown', onKeyDown, true)
    return () => window.removeEventListener('keydown', onKeyDown, true)
  }, [isMobile])

  // 桥接插件 editor-view API：PluginUI.openViewTab/openFileTab（React 树外）
  // 经模块级注册器走到 tabManager.openTab（VSCode webviewPanel 语义）。
  // 手机端没有 Dockview workspace——openTab 会进 pending 队列静默丢失，
  // 改路由到全屏工作视图（MobileAppShell 的 'work' 视图渲染）。
  useEffect(() => {
    registerEditorTabOpener((input) => {
      const { type, title, icon, closable, data } = input
      if (isMobile) {
        if (type === 'file' && data?.filePath) {
          const d = data as {
            editorId?: string
            initialLine?: number
            initialHighlight?: { startLine: number; endLine?: number }
            fileLanguage?: string
            fileViewMode?: 'editor' | 'preview'
          }
          pushMobileWorkView({
            kind: 'file',
            title,
            filePath: data.filePath as string,
            editorId: d.editorId,
            initialLine: d.initialLine,
            initialHighlight: d.initialHighlight,
            fileLanguage: d.fileLanguage,
            fileViewMode: d.fileViewMode,
          })
        } else if (type === 'plugin' && data?.viewId) {
          const d = data as {
            viewId: string
            viewKey?: string
            viewParams?: Record<string, unknown>
          }
          pushMobileWorkView({
            kind: 'plugin',
            title,
            viewId: d.viewId,
            viewKey: d.viewKey,
            viewParams: d.viewParams,
          })
        } else if (type === 'diff') {
          const d = data as {
            diffKey?: string
            original?: string
            modified?: string
            diffPath?: string
            diffScope?: string
          }
          pushMobileWorkView({
            kind: 'diff',
            title,
            diffKey: d.diffKey,
            original: d.original ?? '',
            modified: d.modified ?? '',
            diffPath: d.diffPath,
            diffScope: d.diffScope,
          })
        }
        return ''
      }
      return tabManager.openTab({
        type,
        title,
        icon,
        closable: closable ?? true,
        data: data as never,
      })
    })
    // ── 宿主可触发的「打开任意插件视图」：**零插件特判** ─────────────────────────
    // 为什么在这里：插件 view 没有静态 URL（只能经 ctx.ui.openViewTab），而原生壳/外部宿主
    // 不在 React 树内 ⇒ 以前点插件只能落到通用根页。这两个入口把"打开任意插件视图"变成
    // 宿主可调用的一件事，数据全部来自插件自己声明的 view 贡献点 ⇒ **以后任何新插件**
    // （内置/第三方）都自动可打开，宿主零改动。
    //   ① URL 深链：`?xbot_view=<viewId>[&xbot_view_key=…][&xbot_view_params=<json>][&xbot_view_title=…]`
    //   ② JS 钩子：`window.__xbotOpenPluginView(viewId, key, params, title)`
    const boot = parsePluginViewQuery(window.location.search)
    if (boot) requestOpenPluginView(boot)
    const offReq = onPluginViewRequest(() => {
      flushPluginViewRequest()
    })
    flushPluginViewRequest()
    const w = window as unknown as { __xbotOpenPluginView?: PluginViewHook }
    w.__xbotOpenPluginView = (viewId, key, params, title) => {
      requestOpenPluginView({ viewId, title: title ?? viewId, key, params })
      flushPluginViewRequest()
    }
    return () => {
      offReq()
      delete w.__xbotOpenPluginView
      registerEditorTabOpener(null)
    }
  }, [tabManager, isMobile])

  // 统一工作区深链操作（Agent 工具卡片/Diff/Grep/Markdown/命令面板 → 打开/分屏编辑器或 Diff）
  const workspaceActionsValue = useMemo(
    () =>
      createTabWorkspaceActionHandler({
        openTab: tabManager.openTab,
        splitRight: tabManager.splitRight,
        getCwd: () => cwdRef.current,
        isMobile,
        onSplitOpened: () => {
          if (typeof window !== 'undefined' && window.innerWidth < 1680) {
            setRightDrawerOpen(false)
          }
        },
      }),
    [tabManager.openTab, tabManager.splitRight, isMobile],
  )
  useEffect(() => {
    registerWorkspaceActionHandler(workspaceActionsValue)
    return () => registerWorkspaceActionHandler(null)
  }, [workspaceActionsValue])

  // 布局 v4：openPanel 展开对应 core.* 面板（停靠/浮动归 PanelLayout 持有，
  // 经轻量事件请求展开——面板已展开时 no-op）。
  const openPanel = useCallback((panel: SidebarPanel) => {
    setRightDrawerOpen(true)
    if (panel === 'files') {
      setRightDrawerView('files')
    } else if (panel === 'terminal') {
      setRightDrawerView('terminal')
    } else if (panel === 'memory' || panel === 'info') {
      setRightDrawerView(`panel:core.${panel}`)
    } else {
      setRightDrawerView('overview')
    }
    window.dispatchEvent(new CustomEvent('xbot:panel-request', { detail: { id: `core.${panel}` } }))
  }, [])
  // Memoize so the context value is stable — prevents DockviewContainer's
  // ctxValue from changing on every AppShell render (e.g. sidebar toggle),
  // which would force panel.update() on ALL dockview panels.
  const rightSidebarControl = useMemo(() => ({ openPanel }), [openPanel])
  // 宿主深链：`?xbot_panel=<id>` ⇒ 桌面端展开对应 `core.*` 面板（原生壳「终端/文件/任务」入口用）。
  // ⛔ 子组件（PanelLayout）的 effect 先于父组件跑 ⇒ 此处派发时 `xbot:panel-request` 监听已就位。
  // 移动端不在这里处理（`MobileAppShell` 自己读同一个参数落 `detail` 视图）。
  useEffect(() => {
    if (isMobile) return
    const panel = parsePanelQuery(window.location.search)
    if (panel) {
      openPanel(panel)
    }
  }, [isMobile, openPanel])

  // ── header 状态条数据 ──


  // 会话名：activeSession 只带 channel/chatID，label 从会话列表匹配。

    // 布局 v4：插件面板已由 panelRegistry 统一渲染（view 贡献点自动注册，
  // 经 PanelDock/FloatingLayer 展示）——无需单独的 openTab 入口。

  const onLeftResizeStart = useCallback((e: React.PointerEvent) => {
    e.preventDefault()
    leftDragging.current = true
    setLeftResizing(true)
    document.body.style.userSelect = 'none'
  }, [])

  const onRightResizeStart = useCallback((e: React.PointerEvent) => {
    e.preventDefault()
    rightDragging.current = true
    setRightResizing(true)
    document.body.style.userSelect = 'none'
  }, [])

  useEffect(() => {
    const onMove = (e: PointerEvent) => {
      if (leftDragging.current) {
        leftUserSized.current = true
        const next = clampLeftWidth(e.clientX - 8)
        leftWidthRef.current = Math.round(next)
        setLeftWidth(leftWidthRef.current)
      }
      if (rightDragging.current) {
        const next = clampRightWidth(window.innerWidth - e.clientX)
        rightWidthRef.current = Math.round(next)
        setRightWidth(rightWidthRef.current)
      }
    }
    const onUp = () => {
      if (leftDragging.current) {
        leftDragging.current = false
        setLeftResizing(false)
        document.body.style.userSelect = ''
        const w = leftWidthRef.current
        localStorage.setItem(LEFT_WIDTH_KEY, String(w))
        syncSettingToServer(LEFT_WIDTH_KEY, String(w))
      }
      if (rightDragging.current) {
        rightDragging.current = false
        setRightResizing(false)
        document.body.style.userSelect = ''
        localStorage.setItem(RIGHT_WIDTH_KEY, String(rightWidthRef.current))
      }
    }
    window.addEventListener('pointermove', onMove)
    window.addEventListener('pointerup', onUp)
    return () => {
      window.removeEventListener('pointermove', onMove)
      window.removeEventListener('pointerup', onUp)
    }
  }, [])

  useEffect(() => {
    const onResize = () => {
      setLeftWidth((current) => leftUserSized.current ? clampLeftWidth(current) : adaptiveLeftWidth())
    }
    window.addEventListener('resize', onResize)
    return () => window.removeEventListener('resize', onResize)
  }, [])

  // Re-read sidebar width from localStorage when server sync updates the value.
  useEffect(() => {
    const handler = () => {
      const stored = localStorage.getItem(LEFT_WIDTH_KEY)
      if (stored) {
        const w = Number(stored)
        if (!Number.isNaN(w)) {
          leftUserSized.current = true
          setLeftWidth(clampLeftWidth(w))
        }
      }
    }
    window.addEventListener(SETTINGS_SYNCED_EVENT, handler)
    return () => window.removeEventListener(SETTINGS_SYNCED_EVENT, handler)
  }, [])

  if (isMobile) return <MobileAppShell />

  return (
    <WorkspaceActionsContext.Provider value={workspaceActionsValue}>
    <PanelDockProvider tabManager={tabManager}>
      {/* fixed inset-0 — same iOS PWA standalone full-bleed guarantee as
          MobileAppShell (100dvh/height:100% stop at the safe area there). */}
      <div
        className="fixed inset-0 flex flex-col overflow-clip bg-[var(--canvas-outer)] text-text-primary"
        style={keyboardInset > 0 ? { paddingBottom: `${keyboardInset}px` } : undefined}
      >
      {/* Ambience 壁纸层（z:0，pointer-events:none）——第一子元素 */}
      <AmbienceBackground />

      {/* V3 Warm Editorial Layout: 120fps zero-reflow persistent sidebars + borderless studio stage */}
      <div className="relative z-10 flex min-h-0 flex-1">
        <div
          data-testid="studio-sidebar-clip"
          style={{ width: sidebarCollapsed ? 0 : leftWidth }}
          className="relative h-full shrink-0 overflow-hidden"
        >
          <aside
            data-testid="studio-sidebar"
            data-collapsed={sidebarCollapsed ? 'true' : 'false'}
            aria-hidden={sidebarCollapsed}
            className={cn(
              'relative flex h-full flex-col overflow-hidden border-r border-border bg-bg-secondary will-change-[transform,opacity]',
              leftResizing
                ? 'transition-none'
                : 'transition-[transform,opacity] duration-[200ms] ease-[cubic-bezier(0.22,1,0.36,1)]',
              sidebarCollapsed ? 'pointer-events-none -translate-x-5 opacity-0' : 'pointer-events-auto translate-x-0 opacity-100',
            )}
            style={{ width: leftWidth, contain: 'layout style paint' }}
          >
            <PanelDock />
            <div
              data-testid="studio-sidebar-footer"
              className="flex h-10 shrink-0 items-center justify-between border-t border-border/55 px-3"
            >
              <button
                type="button"
                data-testid="sidebar-settings-trigger"
                aria-label={t('layout.openSettings')}
                title={t('settings.title')}
                onClick={() => setSettingsOpen(true)}
                className="flex cursor-pointer items-center gap-2 rounded-lg px-2 py-1 text-[12px] font-medium text-text-secondary transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary active:scale-95"
              >
                <Settings className="size-3.5 text-text-muted" />
                <span>{t('settings.title')}</span>
              </button>
            </div>
            <div
              role="separator"
              aria-orientation="vertical"
              aria-label="Resize sessions sidebar"
              onPointerDown={onLeftResizeStart}
              className="absolute top-3 right-0 bottom-3 w-1.5 cursor-col-resize rounded-full bg-transparent transition-colors hover:bg-app-accent/45"
            />
          </aside>
        </div>

        {sidebarCollapsed && (
          <EdgePeekDrawer
            width={leftWidth}
            onExpandSidebar={() => {
              notifyUIMotion(300)
              setSidebarCollapsed(false)
            }}
          />
        )}

        <RightSidebarControlContext.Provider value={rightSidebarControl}>
          <main
            data-testid="studio-main-island"
            style={{ contain: 'layout style' }}
            className="relative flex h-full min-w-0 flex-1 flex-col overflow-hidden bg-bg-primary"
          >
            {/* V4 Precision 单行顶栏（44px）：Zen 折叠 + 会话标题 + TopRail + 右侧操作（并发态势已迁至输入框上方 MissionStrip） */}
            <div
              data-testid="studio-top-bar"
              className="relative flex h-11 min-w-0 shrink-0 items-center gap-2.5 border-b border-border/80 bg-bg-primary px-4 text-[12px]"
            >
              <button
                type="button"
                data-testid="zen-mode-toggle"
                aria-label={t('sidebar.toggle')}
                title={t('session.zenModeToggle')}
                onClick={() => {
                  notifyUIMotion(300)
                  setSidebarCollapsed((v) => !v)
                  if (focusReadingMode) {
                    setFocusReadingMode(false)
                    setFocusReadingModeState(false)
                  }
                }}
                className="flex size-7 shrink-0 cursor-pointer items-center justify-center rounded-lg text-text-secondary transition-colors hover:bg-bg-tertiary/70 hover:text-text-primary active:scale-95 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-app-accent/50"
              >
                <PanelLeft className="size-4" />
              </button>
              {focusReadingMode && sidebarCollapsed && (
                <button
                  type="button"
                  data-testid="focus-restore-sidebar-pill"
                  onClick={() => {
                    setFocusReadingMode(false)
                    setFocusReadingModeState(false)
                    setSidebarCollapsed(false)
                  }}
                  className="inline-flex h-6.5 shrink-0 cursor-pointer items-center gap-1 rounded-md border border-border/80 bg-bg-secondary/80 px-2 text-[11px] font-medium text-text-secondary transition-colors hover:text-text-primary"
                >
                  <span>恢复侧栏</span>
                </button>
              )}
              {activeSessionTitle && (
                <span
                  data-testid="studio-active-session-title"
                  className="min-w-0 max-w-[220px] shrink truncate text-[14px] font-semibold tracking-tight text-text-primary"
                  title={activeSessionTitle}
                >
                  {activeSessionTitle}
                </span>
              )}
              <LineagePopover
                session={sessionStore.activeSession}
                sessionStore={sessionStore}
                tabManager={tabManager}
              />
              <span
                className="flex shrink-0 items-center gap-1.5 whitespace-nowrap"
                title={connected ? t('layout.connected') : t('layout.connecting')}
              >
                <span
                  className={
                    connected
                      ? 'size-1.5 shrink-0 rounded-full bg-emerald-500'
                      : 'size-1.5 shrink-0 animate-pulse rounded-full bg-amber-500'
                  }
                />
                <span
                  className={
                    activeSessionTitle
                      ? 'sr-only'
                      : 'text-[11px] font-medium text-text-muted'
                  }
                >
                  {connected ? t('layout.connected') : t('layout.connecting')}
                </span>
              </span>
              <UpdateReminder
                onOpenSettings={() => {
                  setSettingsSection('about')
                  setSettingsOpen(true)
                }}
              />
              <TopRail className="min-w-0 flex-1" />
              <BottomRailBadges className="min-w-0 max-w-[200px] shrink" />
              <Suspense fallback={null}>
                <SWUpdateButton />
              </Suspense>
              <DebugToolbar />
              <GlobalAsksBadge
                resolveSessionTitle={(ch, cid) => {
                  const match = sessionStore.sessions.find(
                    (s) => s.chatID === cid && (s.channel || 'web') === (ch || 'web'),
                  )
                  return match?.label || undefined
                }}
                onJumpToSession={(ch, cid) => {
                  openAgentSessionTab(tabManager, cid, ch)
                  void sessionStore.switchSession(cid, ch)
                }}
              />
              <button
                type="button"
                data-testid="command-palette-trigger"
                aria-label={t('palette.title')}
                title={`${t('palette.title')} (⌘K / ⌘P)`}
                onClick={() => {
                  notifyUIMotion(300)
                  setPaletteMode('all')
                  setPaletteOpen(true)
                }}
                className="flex h-7 shrink-0 cursor-pointer items-center gap-1.5 rounded-lg bg-text-primary/[0.045] px-2.5 text-[11.5px] text-text-secondary transition-colors hover:bg-text-primary/[0.08] hover:text-text-primary active:scale-95 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-app-accent/50"
              >
                <Search className="size-3 text-text-muted" />
                <span className="hidden sm:inline">{t('palette.trigger')}</span>
                <kbd className="font-mono text-[10px] text-text-muted">
                  ⌘K
                </kbd>
              </button>
              <RightDrawerOverviewPopover
                drawerOpen={rightDrawerOpen}
                onToggleDrawer={() => {
                  notifyUIMotion(300)
                  setRightDrawerOpen((v) => !v)
                }}
                onOpenDrawerView={(view) => {
                  notifyUIMotion(300)
                  setRightDrawerView(view)
                  setRightDrawerOpen(true)
                }}
                tabManager={tabManager}
              />
            </div>

            <DockviewContainer tabManager={tabManager} />
          </main>
          <RightContextDrawer
            open={rightDrawerOpen}
            width={rightWidth}
            isResizing={rightResizing}
            onResizeStart={onRightResizeStart}
            onClose={() => {
              notifyUIMotion(300)
              setRightDrawerOpen(false)
            }}
            tabManager={tabManager}
            activeView={rightDrawerView}
            onChangeView={setRightDrawerView}
          />
        </RightSidebarControlContext.Provider>
      </div>

      {/* Settings dialog — slides in from the right (Spec 7 Sheet). */}
      <Suspense fallback={<div className="flex h-full items-center justify-center"><Loader2 className="size-6 animate-spin text-muted-foreground" /></div>}>
        <SettingsDialog
          open={settingsOpen}
          onOpenChange={setSettingsOpen}
          initialSection={settingsSection}
        />
      </Suspense>
      <CommandPalette
        open={paletteOpen}
        mode={paletteMode}
        onOpenChange={setPaletteOpen}
        onModeChange={setPaletteMode}
        tabManager={tabManager}
      />
      <SessionTimeMachine tabManager={tabManager} />
      <ShortcutsCheatsheetDialog open={shortcutsOpen} onOpenChange={setShortcutsOpen} />
      <WorkspaceBootSequence replayNonce={bootReplayNonce} />
      </div>
    </PanelDockProvider>
    </WorkspaceActionsContext.Provider>
  )
}

function adaptiveLeftWidth(): number {
  if (typeof window === 'undefined') return 260
  return clampLeftWidth(window.innerWidth * LEFT_RATIO)
}

function clampLeftWidth(width: number): number {
  const viewportMax = typeof window === 'undefined' ? MAX_LEFT_WIDTH : Math.max(MIN_LEFT_WIDTH, Math.min(MAX_LEFT_WIDTH, window.innerWidth * 0.36))
  return Math.round(Math.max(MIN_LEFT_WIDTH, Math.min(viewportMax, width)))
}

function clampRightWidth(width: number): number {
  const viewportMax = typeof window === 'undefined' ? MAX_RIGHT_WIDTH : Math.max(MIN_RIGHT_WIDTH, Math.min(MAX_RIGHT_WIDTH, window.innerWidth * 0.4))
  return Math.round(Math.max(MIN_RIGHT_WIDTH, Math.min(viewportMax, width)))
}
