/**
 * workspaceActions — Agent/Markdown/Structured Cards 与 Dockview 工作区的统一深链桥。
 *
 * 解决什么问题：
 *   - ToolRender / DiffView / FoldedToolGroup / MarkdownRenderer / StructuredCards
 *     位于消息流或独立路由中，需要一键打开或分屏打开编辑器 (FilePanel)、原生对比 (DiffPanel)、
 *     后台任务日志 (BackgroundPanel)。
 *   - `web/eslint.config.js` 严格禁止在 `components/agent/**` 内使用 `window.*Event*`，
 *     因此这里以 React Context + 模块级单例注册器（AppShell/MobileAppShell 绑定，
 *     与 editorTabs.ts 同一成熟模式）承载所有跨面板操作，零自定义 DOM 事件。
 */
import { createContext, useContext } from 'react'
import { editorIdForDiff, editorIdForFile } from '@/plugin-runtime/editorRegistry'
import type { Tab } from '@/types/shared'
import { postHostNav } from '@/workspace/hostBridge'
import { pushMobileWorkView } from '@/workspace/mobileWorkView'

export interface OpenWorkspaceFileOptions {
  line?: number
  endLine?: number
  /** 为 true 时打开后分屏到右侧编辑器组（或复用已有右侧工作组）。 */
  split?: boolean
  viewMode?: 'editor' | 'preview'
  language?: string
}

export interface OpenWorkspaceDiffOptions {
  title?: string
  path: string
  original: string
  modified: string
  diffKey?: string
  scope?: string
  split?: boolean
}

export interface OpenWorkspaceBgTaskOptions {
  taskID: string
  command?: string
  channel?: string
  chatID?: string
  split?: boolean
}

export interface OpenWorkspaceReviewOptions {
  turnLabel?: string
  channel?: string
  chatID?: string
  turnID?: number
  files: unknown[]
  totalAdded: number
  totalRemoved: number
  focusPath?: string
  /** 默认 true：在右侧分屏打开，方便边看左侧 transcript 边审 diff。 */
  split?: boolean
}

export interface OpenWorkspaceArtifactOptions {
  artifactId: string
  title?: string
  channel?: string
  chatID?: string
  /** 默认 true：在右侧分屏打开，方便边看左侧对话边阅览/批注 Artifact。 */
  split?: boolean
}

export interface ParsedFileDeepLink {
  filePath: string
  line?: number
  endLine?: number
}

export interface WorkspaceActions {
  /** Whether an interactive workspace host (AppShell / MobileAppShell / Structured nav) is active. */
  hasOpener: boolean
  openFile: (rawPath: string, opts?: OpenWorkspaceFileOptions) => boolean
  openDiff: (opts: OpenWorkspaceDiffOptions) => boolean
  openReview: (opts: OpenWorkspaceReviewOptions) => boolean
  openArtifact?: (opts: OpenWorkspaceArtifactOptions) => boolean
  openBackgroundTask: (opts: OpenWorkspaceBgTaskOptions) => boolean
}

const KNOWN_SOURCE_EXTS = new Set([
  'go', 'ts', 'tsx', 'mts', 'cts', 'js', 'jsx', 'mjs', 'cjs',
  'py', 'rs', 'rb', 'java', 'kt', 'swift', 'c', 'h', 'cpp', 'cc', 'cxx', 'hpp', 'cs',
  'sh', 'bash', 'zsh', 'fish', 'ps1',
  'json', 'jsonc', 'yaml', 'yml', 'toml', 'ini', 'conf', 'cfg',
  'md', 'markdown', 'mdx', 'txt', 'log', 'csv',
  'html', 'htm', 'css', 'scss', 'less', 'svg', 'xml',
  'sql', 'proto', 'graphql', 'gql', 'vue', 'svelte', 'php', 'pl', 'lua', 'r', 'dart', 'zig',
  'mod', 'sum', 'lock', 'env', 'dockerfile', 'makefile',
])

const NON_FILE_SCHEME_RE = /^(?:https?|mailto|javascript|data|tel|xbot):/i

function stripCwdPrefix(path: string, cwd?: string | null): string {
  if (!cwd) return path
  const normalizedCwd = cwd.replace(/\/+$/, '')
  if (!normalizedCwd || normalizedCwd === '/') return path
  if (path === normalizedCwd) return '.'
  if (path.startsWith(`${normalizedCwd}/`)) {
    return path.slice(normalizedCwd.length + 1)
  }
  return path
}

/**
 * 解析文件路径及可选行号范围：
 *   - `src/main.go`
 *   - `src/main.go:42` / `src/main.go:42:7` / `src/main.go:42-58`
 *   - `file:///workspace/src/main.go#L42-L58`
 * 对 http/https/mailto/xbot/api 路由等非本地文件输入返回 null。
 */
export function parseFileDeepLink(raw: string, cwd?: string | null): ParsedFileDeepLink | null {
  let s = raw.trim()
  if (!s || NON_FILE_SCHEME_RE.test(s)) return null
  if (s.startsWith('#') || s.startsWith('/api/') || s.startsWith('/s/')) return null

  if (s.startsWith('file://')) {
    s = s.slice(7)
    try {
      s = decodeURIComponent(s)
    } catch {
      /* keep raw slice when percent-encoding is malformed */
    }
    // Windows file:///C:/path → C:/path
    if (/^\/[A-Za-z]:[\\/]/.test(s)) {
      s = s.slice(1)
    }
  }

  let line: number | undefined
  let endLine: number | undefined

  // #L12 or #L12-L34 fragment
  const hashMatch = /#L(\d+)(?:-L?(\d+))?$/i.exec(s)
  if (hashMatch) {
    line = Number(hashMatch[1])
    if (hashMatch[2]) endLine = Number(hashMatch[2])
    s = s.slice(0, hashMatch.index)
  } else {
    // :line, :line:col, or :line-endLine suffix (avoid breaking Windows C:\)
    const colonMatch = /:(\d+)(?::(\d+)|-(\d+))?$/.exec(s)
    if (colonMatch) {
      const prefixLen = colonMatch.index
      // Guard against empty path before :N (e.g. ":12") or bare host:port without extension/slash
      if (prefixLen > 0) {
        line = Number(colonMatch[1])
        if (colonMatch[3]) endLine = Number(colonMatch[3])
        s = s.slice(0, prefixLen)
      }
    }
  }

  s = s.trim()
  if (!s || s === '.' || s === '..') return null
  if (s.startsWith('./')) s = s.slice(2)

  // Drop empty or invalid line numbers
  if (line !== undefined && (!Number.isFinite(line) || line < 1)) line = undefined
  if (endLine !== undefined && (line === undefined || !Number.isFinite(endLine) || endLine < line)) {
    endLine = undefined
  }

  const normalized = stripCwdPrefix(s, cwd)
  if (!normalized) return null

  return {
    filePath: normalized,
    ...(line !== undefined ? { line } : {}),
    ...(endLine !== undefined ? { endLine } : {}),
  }
}

/**
 * 严格判定 Markdown 行内代码是否像「可跳转的工作区文件引用」：
 * 避免把 `e.target`、`localhost:3000`、`v1.2.3`、`@scope/pkg`、`--flag` 误识别成文件。
 */
export function detectInlineFileLink(raw: string): ParsedFileDeepLink | null {
  const s = raw.trim()
  if (!s || s.length > 260) return null
  if (/[\s"'`<>()[\]{}|*?\\]/.test(s)) return null
  if (s.startsWith('-') || s.startsWith('$') || s.startsWith('@') || s.startsWith('..')) return null
  if (s.includes('..')) return null

  const parsed = parseFileDeepLink(s)
  if (!parsed) return null

  const p = parsed.filePath
  const base = p.split('/').pop() ?? p
  if (!base) return null

  const hasSlash = p.includes('/')
  const lowerBase = base.toLowerCase()
  const isSpecialName = lowerBase === 'dockerfile' || lowerBase === 'makefile'
  const dotIdx = base.lastIndexOf('.')
  const ext = dotIdx > 0 ? base.slice(dotIdx + 1).toLowerCase() : ''
  const hasKnownExt = isSpecialName || (ext !== '' && KNOWN_SOURCE_EXTS.has(ext))

  if (!hasKnownExt) return null
  // Require either a directory separator (path/to/file.ext) OR an explicit line/range (File.tsx:42)
  if (!hasSlash && parsed.line === undefined) return null

  return parsed
}

export type WorkspaceActionHandler = Omit<WorkspaceActions, 'hasOpener'>

type PendingWorkspaceAction =
  | { kind: 'file'; rawPath: string; opts?: OpenWorkspaceFileOptions }
  | { kind: 'diff'; opts: OpenWorkspaceDiffOptions }
  | { kind: 'review'; opts: OpenWorkspaceReviewOptions }
  | { kind: 'artifact'; opts: OpenWorkspaceArtifactOptions }
  | { kind: 'bg'; opts: OpenWorkspaceBgTaskOptions }

let activeHandler: WorkspaceActionHandler | null = null
let pendingAction: PendingWorkspaceAction | null = null
let structuredRouteNavigator: (() => void) | null = null
const handlerListeners = new Set<() => void>()

export function hasWorkspaceActionHandler(): boolean {
  return activeHandler !== null || structuredRouteNavigator !== null
}

export function subscribeWorkspaceHandler(listener: () => void): () => void {
  handlerListeners.add(listener)
  return () => handlerListeners.delete(listener)
}

export function setStructuredRouteNavigator(fn: (() => void) | null): void {
  structuredRouteNavigator = fn
  for (const l of handlerListeners) l()
}

export function registerWorkspaceActionHandler(handler: WorkspaceActionHandler | null): void {
  activeHandler = handler
  for (const l of handlerListeners) l()
  if (handler && pendingAction) {
    const queued = pendingAction
    pendingAction = null
    if (queued.kind === 'file') {
      handler.openFile(queued.rawPath, queued.opts)
    } else if (queued.kind === 'diff') {
      handler.openDiff(queued.opts)
    } else if (queued.kind === 'review') {
      handler.openReview(queued.opts)
    } else if (queued.kind === 'artifact') {
      handler.openArtifact?.(queued.opts)
    } else {
      handler.openBackgroundTask(queued.opts)
    }
  }
}

export function clearPendingWorkspaceAction(): void {
  pendingAction = null
}

function enqueueAndNavigate(action: PendingWorkspaceAction): boolean {
  if (!structuredRouteNavigator) return false
  pendingAction = action
  structuredRouteNavigator()
  return true
}

const DEFAULT_ACTIONS: WorkspaceActions = {
  get hasOpener() {
    return hasWorkspaceActionHandler()
  },
  openFile(rawPath, opts) {
    if (activeHandler) return activeHandler.openFile(rawPath, opts)
    return enqueueAndNavigate({ kind: 'file', rawPath, opts })
  },
  openDiff(opts) {
    if (activeHandler) return activeHandler.openDiff(opts)
    return enqueueAndNavigate({ kind: 'diff', opts })
  },
  openReview(opts) {
    if (activeHandler) return activeHandler.openReview(opts)
    return enqueueAndNavigate({ kind: 'review', opts })
  },
  openArtifact(opts) {
    if (activeHandler?.openArtifact) return activeHandler.openArtifact(opts)
    return enqueueAndNavigate({ kind: 'artifact', opts })
  },
  openBackgroundTask(opts) {
    if (activeHandler) return activeHandler.openBackgroundTask(opts)
    return enqueueAndNavigate({ kind: 'bg', opts })
  },
}

export const WorkspaceActionsContext = createContext<WorkspaceActions>(DEFAULT_ACTIONS)

export function useWorkspaceActions(): WorkspaceActions {
  return useContext(WorkspaceActionsContext)
}

export interface TabWorkspaceActionDeps {
  openTab: (tab: Omit<Tab, 'id'>) => string
  splitRight: (tabId: string) => void
  getCwd: () => string | null
  isMobile?: boolean
  /** Optional hook called after a tab is split to the right (e.g. auto-tuck right drawer on <1680px). */
  onSplitOpened?: () => void
}

function baseNameOf(filePath: string): string {
  const parts = filePath.split(/[\\/]/).filter(Boolean)
  return parts[parts.length - 1] ?? filePath
}

/**
 * 构建绑定到当前宿主（AppShell Dockview 或 MobileAppShell 全屏视图）的 WorkspaceActions 实现：
 * 处理原生宿主代理（hostBridge）、cwd 前缀归一化、文件跳行与高亮、右侧分屏、Monaco Diff、后台任务日志。
 */
export function createTabWorkspaceActionHandler({
  openTab,
  splitRight,
  getCwd,
  isMobile = false,
  onSplitOpened,
}: TabWorkspaceActionDeps): WorkspaceActions {
  return {
    hasOpener: true,
    openFile: (rawPath, opts) => {
      const parsed = parseFileDeepLink(rawPath, getCwd())
      if (!parsed) return false
      if (postHostNav({ kind: 'openFile', text: parsed.filePath })) {
        return true
      }
      const line = opts?.line ?? parsed.line
      const endLine = opts?.endLine ?? parsed.endLine
      const title = baseNameOf(parsed.filePath)
      const editorId = editorIdForFile(parsed.filePath)
      const highlight = line !== undefined ? { startLine: line, endLine } : undefined
      const viewMode = opts?.viewMode ?? (line !== undefined ? 'editor' : undefined)
      if (isMobile) {
        pushMobileWorkView({
          kind: 'file',
          title,
          filePath: parsed.filePath,
          editorId,
          initialLine: line,
          initialHighlight: highlight,
          fileLanguage: opts?.language,
          fileViewMode: viewMode,
        })
        return true
      }
      const tabId = openTab({
        type: 'file',
        title,
        icon: 'file',
        closable: true,
        data: {
          filePath: parsed.filePath,
          editorId,
          initialLine: line,
          initialHighlight: highlight,
          fileLanguage: opts?.language,
          fileViewMode: viewMode,
          revealNonce: Date.now() + Math.random(),
        },
      })
      if (opts?.split && tabId) {
        splitRight(tabId)
      }
      return true
    },
    openDiff: (opts) => {
      const path = opts.path.trim()
      if (!path && !opts.original && !opts.modified) return false
      const title = opts.title ?? `${baseNameOf(path || 'diff')} (Diff)`
      const diffKey = opts.diffKey ?? `tool-diff:${path}:${opts.original.length}:${opts.modified.length}`
      const editorId = editorIdForDiff(diffKey)
      if (isMobile) {
        pushMobileWorkView({
          kind: 'diff',
          title,
          diffKey,
          original: opts.original,
          modified: opts.modified,
          diffPath: path,
          diffScope: opts.scope,
          editorId,
        })
        return true
      }
      const tabId = openTab({
        type: 'diff',
        title,
        icon: 'file-diff',
        closable: true,
        data: {
          diffKey,
          original: opts.original,
          modified: opts.modified,
          diffPath: path,
          diffScope: opts.scope,
          editorId,
        },
      })
      if (opts.split && tabId) {
        splitRight(tabId)
      }
      return true
    },
    openReview: (opts) => {
      if (!opts.files || opts.files.length === 0) return false
      const revealNonce = Date.now() + Math.random()
      if (isMobile) {
        pushMobileWorkView({
          kind: 'review',
          title: 'Review',
          turnLabel: opts.turnLabel,
          channel: opts.channel,
          chatID: opts.chatID,
          turnID: opts.turnID,
          files: opts.files,
          totalAdded: opts.totalAdded,
          totalRemoved: opts.totalRemoved,
          focusPath: opts.focusPath,
          revealNonce,
        })
        return true
      }
      const tabId = openTab({
        type: 'review',
        title: 'Review',
        icon: 'file-diff',
        closable: true,
        data: {
          reviewTurnLabel: opts.turnLabel,
          reviewChannel: opts.channel,
          reviewChatID: opts.chatID,
          reviewTurnID: opts.turnID,
          reviewFiles: opts.files,
          reviewTotalAdded: opts.totalAdded,
          reviewTotalRemoved: opts.totalRemoved,
          reviewFocusPath: opts.focusPath,
          revealNonce,
        },
      })
      if ((opts.split ?? true) && tabId) {
        splitRight(tabId)
        onSplitOpened?.()
      }
      return true
    },
    openArtifact: (opts) => {
      if (!opts.artifactId) return false
      const title = opts.title?.trim() || 'Artifact'
      if (isMobile) {
        pushMobileWorkView({
          kind: 'artifact',
          title,
          artifactId: opts.artifactId,
          artifactChannel: opts.channel,
          artifactChatID: opts.chatID,
        })
        return true
      }
      const tabId = openTab({
        type: 'artifact',
        title,
        icon: 'file',
        closable: true,
        data: {
          artifactId: opts.artifactId,
          artifactChannel: opts.channel,
          artifactChatID: opts.chatID,
        },
      })
      if ((opts.split ?? true) && tabId) {
        splitRight(tabId)
        onSplitOpened?.()
      }
      return true
    },
    openBackgroundTask: (opts) => {
      if (!opts.taskID) return false
      const title = opts.command ? opts.command.slice(0, 32) : `Task ${opts.taskID}`
      if (isMobile) {
        pushMobileWorkView({
          kind: 'background',
          title,
          taskID: opts.taskID,
          command: opts.command,
          taskChannel: opts.channel,
          taskChatID: opts.chatID,
        })
        return true
      }
      const tabId = openTab({
        type: 'background',
        title,
        icon: 'background',
        closable: true,
        data: {
          taskID: opts.taskID,
          command: opts.command,
          taskChannel: opts.channel,
          taskChatID: opts.chatID,
        },
      })
      if ((opts.split ?? true) && tabId) {
        splitRight(tabId)
      }
      return true
    },
  }
}

export { DEFAULT_ACTIONS as workspaceActions }
