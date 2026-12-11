/**
 * Aggregated context value bridged from the outer React tree into the
 * isolated dockview panel/tab roots.
 *
 * dockview v7 mounts each panel/tab renderer on a detached DOM element with
 * its own React root, so those subtrees do NOT inherit the app's Context
 * providers. We bridge all needed values through a single `DockviewContext`
 * so panels read from one typed source via `useDockviewContext()`.
 */
import { createContext, useContext } from 'react'

import type { ThemeContextValue } from '@/types/theme'
import type { I18nContextValue } from '@/providers/i18n'
import type { WSConnection } from '@/types/ws'
import type { CwdContextValue } from '@/providers/CwdProvider'
import type { AuthContextValue } from '@/providers/AuthProvider'
import type { SessionStore } from '@/hooks/useSessionStore'
import type { RightSidebarControl } from '@/components/sidebar/RightSidebarControl'
import type { TabManager } from '@/hooks/useTabManager'
import type { PluginRuntime } from '@/plugin-runtime'
import type { WorkspaceActions } from '@/workspace/workspaceActions'

export interface DockviewContextValue {
  theme: ThemeContextValue
  i18n: I18nContextValue
  ws: WSConnection
  cwd: CwdContextValue
  auth: AuthContextValue
  sessionStore: SessionStore
  rightSidebar: RightSidebarControl
  /** 布局 v2：TabManager 引用（侧栏「面板」区打开的 panel tab 需要它操作
   *  文件/终端等；AgentPanel/插件 openPanel 已由 AppShell 转成 openTab）。 */
  tabManager?: TabManager
  /** PluginRuntime（插件注册表/迭代 UI 注入点）。Dockview 面板在隔离
   *  React root，必须经此桥接，否则 IterationSlot/usePluginRuntime
   *  在电脑端返回 null —— 插件迭代指标只在手机端渲染。 */
  pluginRuntime: PluginRuntime | null
  openTab?: TabManager['openTab']
  workspaceActions?: WorkspaceActions
}

export const DockviewContext = createContext<DockviewContextValue | null>(null)

/**
 * Read the aggregated dockview context. Throws if used outside a
 * `DockviewContext.Provider` (i.e. outside a dockview panel/tab root).
 */
export function useDockviewContext(): DockviewContextValue {
  const ctx = useContext(DockviewContext)
  if (!ctx) throw new Error('useDockviewContext must be used within DockviewContext.Provider')
  return ctx
}
