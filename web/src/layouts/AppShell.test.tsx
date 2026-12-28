/**
 * AppShell layout regression tests.
 *
 * Bug: the plugin widget info bar (git plugin, `whitespace-nowrap` content)
 * squeezed the dockview workspace past the screen edge. Root cause: `<main>`
 * was a flex container with the DEFAULT row direction, so InfoBar (shrink-0,
 * content-sized width) and DockviewContainer (`h-full w-full` = 100% width)
 * sat side by side — combined width exceeded the container.
 *
 * Fix: main is now `flex flex-col` (InfoBar spans the full row width above the
 * workspace) and the dockview host uses `min-h-0 w-full flex-1` to fill the
 * remaining vertical space instead of `h-full w-full`.
 */
import { act, fireEvent, screen, waitFor } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import '@testing-library/jest-dom'

const sessionMocks = vi.hoisted(() => ({
  createSession: vi.fn().mockResolvedValue('new-session'),
  openTab: vi.fn(),
}))

vi.mock('@/hooks/useIsMobile', () => ({ useIsMobile: () => false, useIsTouch: () => false }))
vi.mock('@/hooks/useTabManager', () => ({
  useTabManager: () => ({
    tabs: [],
    activeTabId: null,
    openTab: sessionMocks.openTab,
    closeTab: vi.fn(),
    setActiveTab: vi.fn(),
    splitRight: vi.fn(),
    resetWorkGroup: vi.fn(),
    bindApi: vi.fn(),
  }),
}))
vi.mock('@/hooks/useSessionStore', () => ({
  useSessionStore: () => ({
    activeSession: null,
    activeChannel: null,
    sessions: [],
    projects: [],
    archivedCount: 0,
    subAgents: [],
    createSession: sessionMocks.createSession,
    switchSession: vi.fn(),
    deleteSession: vi.fn(),
    renameSession: vi.fn(),
    archiveSession: vi.fn(),
    forkSession: vi.fn(),
    refresh: vi.fn(),
  }),
}))
vi.mock('@/hooks/useLayoutPersistence', () => ({ useLayoutPersistence: () => {} }))
// DockviewContainer deps (DockviewContainer itself stays real — its host div
// carries the flex-1 fix under test).
vi.mock('@/hooks/useTheme', () => ({
  useTheme: () => ({ theme: 'dark', accentColor: '#3388BB', setAccentColor: vi.fn(), mdTheme: 'vscode-dark', setMdTheme: vi.fn() }),
}))
const connection = vi.hoisted(() => ({
  connected: true,
  listeners: new Set<(connected: boolean) => void>(),
}))
vi.mock('@/providers/WSProvider', () => {
  const ws = {
    get connected() { return connection.connected },
    onConnectionChange: (handler: (connected: boolean) => void) => {
      connection.listeners.add(handler)
      return () => connection.listeners.delete(handler)
    },
    send: vi.fn(), rpc: vi.fn(), onMessage: vi.fn(() => vi.fn()),
    onSession: vi.fn(() => vi.fn()), onProgress: vi.fn(() => vi.fn()),
  }
  return { useWSConnection: () => ws }
})
vi.mock('@/providers/CwdProvider', () => ({
  useCwd: () => ({ cwd: '/repo', loading: false }),
}))
vi.mock('@/hooks/useAuth', () => ({
  useAuth: () => ({ user: null, loading: false, login: vi.fn(), register: vi.fn(), logout: vi.fn(), refresh: vi.fn() }),
}))
// Heavy chrome mocked away; keep InfoBar + DockviewContainer real (they own the
// layout under test).
vi.mock('@/components/settings/SettingsDialog', () => ({
  SettingsDialog: ({ open, initialSection }: { open: boolean; initialSection?: string }) =>
    open ? <div role="dialog" data-section={initialSection}>Settings</div> : null,
}))
vi.mock('@/components/UpdateReminder', () => ({
  UpdateReminder: ({ onOpenSettings }: { onOpenSettings: () => void }) =>
    <button type="button" onClick={onOpenSettings}>New version</button>,
}))
// 布局测试不关心插件视图面板内容，但要记录挂载的 container 名——布局 v5 断言
// status_bar_right 容器已移除（被引擎路 TopRail 替代），info_bar 仍在（InfoBar 内部）。
const panelContainers = vi.hoisted(() => ({ list: [] as string[] }))
vi.mock('@/plugins/manager/PluginPanelContainer', () => ({
  PluginPanelContainer: ({ container }: { container: string }) => {
    panelContainers.list.push(container)
    return null
  },
}))
// 布局 v4：面板系统聚焦外——builtin 面板不注册（dock 空），PanelDock/
// FloatingLayer 用真实实现渲染空壳，测试聚焦 main flex-col 布局回归。
vi.mock('@/components/panel/builtinPanels', () => ({ registerBuiltinPanels: vi.fn() }))

import { renderWithProviders } from '@/test-utils'
import { panelRegistry } from '@/plugin-runtime/panelRegistry'
import { AppShell } from './AppShell'
import { PluginWidgetsContext } from '@/plugins/PluginWidgetProvider'

describe('AppShell workspace layout (info bar must not squeeze the dockview)', () => {
  it('clips the app viewport without making it an ancestor scroll container', () => {
    const { container } = renderWithProviders(<AppShell />)
    const viewport = container.querySelector('.fixed.inset-0')
    expect(viewport).toHaveClass('overflow-clip')
    expect(viewport).not.toHaveClass('overflow-hidden')
  })

  beforeEach(() => {
    sessionMocks.createSession.mockClear()
    sessionMocks.openTab.mockClear()
    localStorage.clear()
    panelContainers.list.length = 0
    connection.connected = true
    connection.listeners.clear()
  })

  it.each([{ ctrlKey: true }, { metaKey: true }])('creates and opens one session with the default new-session shortcut (%o)', async (modifier) => {
    renderWithProviders(<AppShell />)
    const event = new KeyboardEvent('keydown', { key: 'n', altKey: true, ...modifier, cancelable: true })
    fireEvent(window, event)
    await waitFor(() => expect(sessionMocks.createSession).toHaveBeenCalledOnce())
    await waitFor(() => expect(sessionMocks.openTab).toHaveBeenCalledWith(expect.objectContaining({ data: expect.objectContaining({ filePath: 'new-session' }) })))
    expect(event.defaultPrevented).toBe(true)
  })

  it('uses a configured function key without needing a visible session list or current session', async () => {
    localStorage.setItem('xbot-session-shortcuts', JSON.stringify({ newSession: 'f8' }))
    renderWithProviders(<AppShell />)
    const event = new KeyboardEvent('keydown', { key: 'F8', cancelable: true })
    fireEvent(window, event)
    await waitFor(() => expect(sessionMocks.createSession).toHaveBeenCalledOnce())
    await waitFor(() => expect(sessionMocks.openTab).toHaveBeenCalledWith(expect.objectContaining({ data: expect.objectContaining({ filePath: 'new-session' }) })))
    expect(event.defaultPrevented).toBe(true)
  })

  it('preserves the old open-in-tab custom binding for new-session creation', async () => {
    localStorage.setItem('xbot-session-shortcuts', JSON.stringify({ openInTab: 'f8' }))
    renderWithProviders(<AppShell />)
    fireEvent.keyDown(window, { key: 'F8' })
    await waitFor(() => expect(sessionMocks.createSession).toHaveBeenCalledOnce())
    await waitFor(() => expect(sessionMocks.openTab).toHaveBeenCalledWith(expect.objectContaining({ data: expect.objectContaining({ filePath: 'new-session' }) })))
  })

  it('does not keep a hidden hardcoded Ctrl+N shortcut when creation is disabled', () => {
    localStorage.setItem('xbot-session-shortcuts', JSON.stringify({ newSession: null }))
    renderWithProviders(<AppShell />)
    fireEvent.keyDown(window, { key: 'n', ctrlKey: true })
    fireEvent.keyDown(window, { key: 'n', ctrlKey: true, altKey: true })
    expect(sessionMocks.createSession).not.toHaveBeenCalled()
  })

  it('ignores repeated and composing shortcuts and removes the listener on unmount', () => {
    const { unmount } = renderWithProviders(<AppShell />)
    fireEvent.keyDown(window, { key: 'n', ctrlKey: true, altKey: true, repeat: true })
    fireEvent.keyDown(window, { key: 'n', ctrlKey: true, altKey: true, isComposing: true })
    expect(sessionMocks.createSession).not.toHaveBeenCalled()
    unmount()
    fireEvent.keyDown(window, { key: 'n', ctrlKey: true, altKey: true })
    expect(sessionMocks.createSession).not.toHaveBeenCalled()
  })

  it('renders Floating Studio Island with sleek top bar above dockview (flex column, never side by side)', () => {
    renderWithProviders(
      <PluginWidgetsContext.Provider
        value={{
          zones: { infoBar: [{ text: 'status: ready', style: 'info' }] },
          components: [],
          revision: 1,
        }}
      >
        <AppShell />
      </PluginWidgetsContext.Provider>,
    )

    const main = screen.getByTestId('studio-main-island')
    expect(main).toBeInTheDocument()
    expect(main.className).toContain('flex-col')
    expect(main.className).toContain('bg-bg-primary')

    // Order inside Main Stage: children[0] = studio-top-bar (h-11 shrink-0),
    // children[1] = DockviewContainer host (flex-1 min-h-0 w-full, never h-full).
    expect(main.children.length).toBe(2)
    const topBar = main.children[0] as HTMLElement
    const dockview = main.children[1] as HTMLElement

    expect(topBar).toHaveAttribute('data-testid', 'studio-top-bar')
    expect(topBar.className).toContain('flex')
    expect(topBar.className).toContain('shrink-0')
    expect(topBar.className).toContain('h-11')

    expect(dockview.className).toContain('flex-1')
    expect(dockview.className).toContain('min-h-0')
    expect(dockview.className).toContain('w-full')
    expect(dockview.className).not.toContain('h-full')

    // Persistent left sidebar with clean footer (Mini-Dock moved to RightContextDrawer).
    expect(screen.getByTestId('studio-sidebar')).toBeInTheDocument()
    expect(screen.getByTestId('studio-sidebar-footer')).toBeInTheDocument()
    expect(screen.queryByTestId('sidebar-mini-dock')).toBeNull()
    expect(screen.getByTestId('right-drawer-toggle')).toBeInTheDocument()
    expect(document.querySelector('nav.w-12')).toBeNull()
  })

  it('toggles Zen Mode via ⌘B / Ctrl+B with persistent sidebar and reveals EdgePeekDrawer on left-edge hover', async () => {
    renderWithProviders(<AppShell />)
    const sidebar = screen.getByTestId('studio-sidebar')
    const clip = screen.getByTestId('studio-sidebar-clip')
    expect(sidebar).toHaveAttribute('data-collapsed', 'false')
    expect(screen.queryByTestId('edge-peek-drawer')).toBeNull()

    // Collapse into Zen Mode via Ctrl+B -> outer clip shrinks to 0 without unmounting sidebar
    fireEvent.keyDown(window, { key: 'b', ctrlKey: true })
    expect(sidebar).toHaveAttribute('data-collapsed', 'true')
    expect(clip.style.width).toBe('0px')
    const drawer = screen.getByTestId('edge-peek-drawer')
    expect(drawer).toHaveAttribute('data-peek-open', 'false')

    // Hover left 12px edge sensor -> EdgePeekDrawer slides in
    fireEvent.mouseEnter(screen.getByTestId('edge-peek-trigger'))
    expect(drawer).toHaveAttribute('data-peek-open', 'true')

    // Click pin-open button inside EdgePeekDrawer -> restores main sidebar
    fireEvent.click(screen.getByTestId('edge-peek-pin-open'))
    expect(sidebar).toHaveAttribute('data-collapsed', 'false')
    expect(screen.queryByTestId('edge-peek-drawer')).toBeNull()
  })

  it('toggles RightContextDrawer via topbar toggle button and ⌘J / Ctrl+J', () => {
    renderWithProviders(<AppShell />)
    const drawer = screen.getByTestId('right-context-drawer')
    const clip = screen.getByTestId('right-context-drawer-clip')
    expect(drawer).toHaveAttribute('data-open', 'false')
    expect(clip.style.width).toBe('0px')

    fireEvent.click(screen.getByTestId('right-drawer-toggle'))
    expect(drawer).toHaveAttribute('data-open', 'true')
    expect(clip.style.width).toBe('300px')
    // Zero-reflow guarantee: clip wrappers must NOT animate CSS width across frames
    expect(clip.className).not.toContain('transition-[width]')
    expect(screen.getByTestId('studio-sidebar-clip').className).not.toContain('transition-[width]')

    fireEvent.keyDown(window, { key: 'j', ctrlKey: true })
    expect(drawer).toHaveAttribute('data-open', 'false')
    expect(clip.style.width).toBe('0px')
  })

  it('keeps REC and DUMP LLM tucked inside topbar overflow menu until active', async () => {
    renderWithProviders(<AppShell />)
    expect(screen.queryByTestId('topbar-rec-badge')).toBeNull()
    expect(screen.queryByTestId('topbar-dump-badge')).toBeNull()

    fireEvent.click(screen.getByTestId('topbar-more-menu'))
    expect(await screen.findByTestId('debug-menu-rec')).toBeInTheDocument()
    expect(screen.getByTestId('debug-menu-dump-llm')).toBeInTheDocument()
  })

  it('opens Session Time Machine from the RightContextDrawer History quick launcher', () => {
    renderWithProviders(<AppShell />)
    expect(screen.queryByTestId('session-time-machine-dialog')).toBeNull()
    fireEvent.click(screen.getByTestId('right-drawer-toggle'))
    fireEvent.click(screen.getByTestId('drawer-quick-timemachine'))
    expect(screen.getByTestId('session-time-machine-dialog')).toBeInTheDocument()
  })

  it('opens registered plugin panels inside RightContextDrawer without adding a left-footer plugin trigger', async () => {
    panelRegistry.registerPanel({
      id: 'xbot.demo-ext.panel',
      title: 'Demo Extension',
      icon: 'puzzle',
      source: 'xbot.demo-ext',
      defaultSlot: 'left',
      defaultMode: 'docked',
      render: () => <div data-testid="demo-ext-body">Extension Content</div>,
    })
    try {
      renderWithProviders(<AppShell />)
      expect(screen.queryByTestId('sidebar-plugins-trigger')).toBeNull()
      const drawer = screen.getByTestId('right-context-drawer')
      expect(drawer).toHaveAttribute('data-open', 'false')

      fireEvent.click(screen.getByTestId('right-drawer-toggle'))
      expect(drawer).toHaveAttribute('data-open', 'true')
      fireEvent.click(await screen.findByTestId('drawer-plugins-accordion-toggle'))
      const item = await screen.findByTestId('drawer-plugin-item-xbot.demo-ext.panel')
      expect(item).toHaveTextContent('Demo Extension')

      fireEvent.click(item)
      expect(screen.getByTestId('right-drawer-plugin-body-xbot.demo-ext.panel')).toBeInTheDocument()
      expect(screen.getByTestId('demo-ext-body')).toHaveTextContent('Extension Content')
    } finally {
      panelRegistry.unregisterPanel('xbot.demo-ext.panel')
    }
  })

  it('layout v5 header: no model pill / think pill, no status_bar_right container', () => {
    renderWithProviders(
      <PluginWidgetsContext.Provider value={{ zones: {}, components: [], revision: 0 }}>
        <AppShell />
      </PluginWidgetsContext.Provider>,
    )

    // 模型 pill（Popover 下拉）与 think pill 已整体移除（布局 v5：将来由
    // 居中插件实现，本期不留占位）。ctxUsage 上下文环保留。
    expect(screen.queryByTitle('切换模型')).not.toBeInTheDocument()
    expect(screen.queryByText(/think/)).not.toBeInTheDocument()
    expect(screen.queryByRole('img', { name: '上下文用量' })).not.toBeInTheDocument()

    // status_bar_right 插件容器已移除（被 TopRail 替代）；InfoBar 内部的
    // info_bar 容器不受影响。
    expect(panelContainers.list).not.toContain('status_bar_right')
    // info_bar panel container removed (InfoBar deleted from bottom bar)
  })

  it('opens Settings on the About update page from the reminder', async () => {
    renderWithProviders(<AppShell />)
    screen.getByRole('button', { name: 'New version' }).click()
    expect(await screen.findByRole('dialog')).toHaveAttribute('data-section', 'about')
  })

  it('keeps the connection indicator in sync with connection changes', () => {
    renderWithProviders(<AppShell />)
    const status = document.querySelector('[data-testid="studio-top-bar"] span[title]') as HTMLElement
    expect(status.title).toMatch(/已连接|Connected/)
    expect(status.firstElementChild?.className).toContain('bg-emerald-500')

    act(() => {
      connection.connected = false
      connection.listeners.forEach((listener) => listener(false))
    })
    expect(status.title).toMatch(/连接中|Connecting/)
    expect(status.firstElementChild?.className).toContain('bg-amber-500')

    act(() => {
      connection.connected = true
      connection.listeners.forEach((listener) => listener(true))
    })
    expect(status.title).toMatch(/已连接|Connected/)
    expect(status.firstElementChild?.className).toContain('bg-emerald-500')
  })
})
