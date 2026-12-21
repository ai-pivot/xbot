/**
 * CommandPalette — 全局 Omni-Spotlight 命令与文件速跳面板 (⌘K / ⌘P)。
 *
 * 支持：
 *   - `file.ext:line` / `file.ext:start-end` 精确跳转行号 + Monaco 光束聚焦
 *   - 工作区文件树 + 后端 `/api/fs/search` 深层文件实时模糊匹配
 *   - `Enter` 在当前工作区打开，`⌘/Ctrl+Enter` 直接右侧分屏打开 (Split Right)
 *   - 已打开标签页、会话快速切换、以及所有 `commands` 命令动作
 */
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { AnimatePresence, motion, useReducedMotion } from 'framer-motion'
import {
  Bot,
  Columns2,
  Command as CommandIcon,
  FileText,
  FolderGit2,
  History,
  Layers,
  Search,
  Sparkles,
} from 'lucide-react'

import {
  searchSessionsHistory,
  type SessionSearchHitDTO,
} from '@/components/session/api'
import { searchFiles } from '@/hooks/useFileSystem'
import { useFileTree } from '@/hooks/useFileTree'
import { useSessionStore } from '@/hooks/useSessionStore'
import type { TabManager } from '@/hooks/useTabManager'
import { commands } from '@/lib/commandRouter'
import { isSubAgentSession } from '@/lib/session-grouping'
import { dispatchOpenSessionTimeMachine } from '@/lib/sessionEvents'
import { openAgentSessionTab } from '@/lib/sessionTabs'
import { cn } from '@/lib/utils'
import { useCwd } from '@/providers/CwdProvider'
import { useI18n } from '@/providers/i18n'
import { detectInlineFileLink, useWorkspaceActions } from '@/workspace/workspaceActions'

export type PaletteMode = 'all' | 'files'

export interface CommandPaletteProps {
  open: boolean
  mode: PaletteMode
  onOpenChange: (open: boolean) => void
  onModeChange: (mode: PaletteMode) => void
  tabManager: TabManager
}

type PaletteGroup = 'tabs' | 'files' | 'commands' | 'sessions'

interface PaletteItem {
  id: string
  group: PaletteGroup
  title: string
  subtitle?: string
  badge?: string
  isFile?: boolean
  keywords: string
  execute: (split: boolean) => void
}

/** 解析 `path/foo.ts:42` 或 `foo.ts:42-50` 语法，拆出过滤词与目标行号。 */
export function parsePaletteQuery(raw: string): {
  text: string
  line?: number
  endLine?: number
  commandOnly: boolean
} {
  const trimmed = raw.trim()
  if (trimmed.startsWith('>')) {
    return { text: trimmed.slice(1).trim(), commandOnly: true }
  }
  const m = /^(.+?):(\d+)(?:-(\d+))?$/.exec(trimmed)
  if (m && m[1].trim()) {
    const line = Number(m[2])
    const endLine = m[3] ? Number(m[3]) : undefined
    return {
      text: m[1].trim(),
      line: Number.isFinite(line) && line > 0 ? line : undefined,
      endLine: endLine !== undefined && endLine >= line ? endLine : undefined,
      commandOnly: false,
    }
  }
  return { text: trimmed, commandOnly: false }
}

function stripCwd(path: string, cwd: string | null): string {
  if (!cwd) return path
  const clean = cwd.replace(/\/+$/, '')
  if (clean && clean !== '/' && path.startsWith(`${clean}/`)) {
    return path.slice(clean.length + 1)
  }
  return path
}

export function CommandPalette({
  open,
  mode,
  onOpenChange,
  onModeChange,
  tabManager,
}: CommandPaletteProps) {
  const { t } = useI18n()
  const prefersReduced = useReducedMotion()
  const cwd = useCwd()
  const { flatFiles } = useFileTree()
  const sessionStore = useSessionStore()
  const workspace = useWorkspaceActions()

  const [query, setQuery] = useState('')
  const [selectedIndex, setSelectedIndex] = useState(0)
  const [remoteFiles, setRemoteFiles] = useState<Array<{ path: string; name: string }>>([])
  const [remoteSessions, setRemoteSessions] = useState<SessionSearchHitDTO[]>([])
  const inputRef = useRef<HTMLInputElement>(null)
  const listRef = useRef<HTMLDivElement>(null)

  const parsed = useMemo(() => parsePaletteQuery(query), [query])

  // 打开时清空上次搜索并聚焦输入框
  useEffect(() => {
    if (!open) return
    setQuery('')
    setSelectedIndex(0)
    setRemoteFiles([])
    setRemoteSessions([])
    const timer = setTimeout(() => inputRef.current?.focus(), 10)
    return () => clearTimeout(timer)
  }, [open, mode])

  // 当输入文件搜索词且存在 cwd 时，120ms 防抖请求后端 /api/fs/search 获取深层文件
  useEffect(() => {
    if (!open || parsed.commandOnly || !parsed.text || !cwd.cwd) {
      setRemoteFiles([])
      return
    }
    const controller = new AbortController()
    const timer = setTimeout(() => {
      void searchFiles(parsed.text, cwd.cwd!, 40, controller.signal)
        .then((entries) => {
          if (controller.signal.aborted) return
          setRemoteFiles(
            entries
              .filter((e) => !e.isDir)
              .map((e) => ({ path: e.path, name: e.name })),
          )
        })
        .catch(() => {
          /* ignore network/abort in offline unit tests */
        })
    }, 120)
    return () => {
      clearTimeout(timer)
      controller.abort()
    }
  }, [open, parsed.commandOnly, parsed.text, cwd.cwd])

  // 当输入搜索词且非纯文件模式时，120ms 防抖查询后端 session_catalog_fts 召回全量历史会话（含未加载冷页与已归档会话）
  useEffect(() => {
    const filesOnly = mode === 'files' && !parsed.commandOnly
    if (!open || filesOnly || parsed.commandOnly || parsed.text.length < 2) {
      setRemoteSessions([])
      return
    }
    const controller = new AbortController()
    const timer = setTimeout(() => {
      void searchSessionsHistory(
        {
          query: parsed.text,
          deep: false,
          include_archived: true,
          limit: 25,
        },
        controller.signal,
      )
        .then((res) => {
          if (controller.signal.aborted) return
          setRemoteSessions(res.hits ?? [])
        })
        .catch(() => {
          /* ignore network/abort in offline unit tests */
        })
    }, 120)
    return () => {
      clearTimeout(timer)
      controller.abort()
    }
  }, [open, mode, parsed.commandOnly, parsed.text])

  const closePalette = useCallback(() => onOpenChange(false), [onOpenChange])

  const items = useMemo<PaletteItem[]>(() => {
    if (!open) return []
    const needle = parsed.text.toLowerCase()
    const filesOnly = mode === 'files' && !parsed.commandOnly
    const list: PaletteItem[] = []
    const seenPaths = new Set<string>()

    const addFileItem = (rawPath: string, displayName?: string, subtitle?: string) => {
      const rel = stripCwd(rawPath, cwd.cwd)
      if (!rel || seenPaths.has(rel)) return
      seenPaths.add(rel)
      const name = displayName || (rel.split('/').pop() ?? rel)
      list.push({
        id: `file:${rel}`,
        group: 'files',
        title: parsed.line ? `${name}:${parsed.line}${parsed.endLine ? `-${parsed.endLine}` : ''}` : name,
        subtitle: subtitle ?? rel,
        isFile: true,
        keywords: `${name} ${rel}`.toLowerCase(),
        execute: (split) => {
          workspace.openFile(rawPath, {
            line: parsed.line,
            endLine: parsed.endLine,
            split,
          })
          closePalette()
        },
      })
    }

    // 1. 已打开标签页（优先当前工作区已挂载的文件或面板）
    if (!parsed.commandOnly) {
      for (const tab of tabManager.tabs) {
        if (filesOnly && tab.type !== 'file') continue
        if (tab.type === 'file' && tab.data?.filePath) {
          seenPaths.add(stripCwd(tab.data.filePath, cwd.cwd))
        }
        list.push({
          id: `tab:${tab.id}`,
          group: 'tabs',
          title: tab.type === 'file' && parsed.line ? `${tab.title}:${parsed.line}` : tab.title,
          subtitle: tab.data?.filePath ?? tab.type,
          badge: tab.type,
          isFile: tab.type === 'file',
          keywords: `${tab.title} ${tab.data?.filePath ?? ''} ${tab.type}`.toLowerCase(),
          execute: (split) => {
            if (tab.type === 'file' && tab.data?.filePath) {
              workspace.openFile(tab.data.filePath, {
                line: parsed.line,
                endLine: parsed.endLine,
                split,
              })
            } else {
              tabManager.setActiveTab(tab.id)
              if (split) tabManager.splitRight(tab.id)
            }
            closePalette()
          },
        })
      }
    }

    // 2. 工作区文件（flatFiles + remote /api/fs/search）
    if (!parsed.commandOnly) {
      for (const f of flatFiles) {
        addFileItem(f.path, f.name)
      }
      for (const rf of remoteFiles) {
        addFileItem(rf.path, rf.name)
      }
      // 如果用户输入了真实文件路径（含扩展名如 src/foo.ts:12）但尚未出现在树/搜索结果中，提供直达项
      if (parsed.text) {
        const direct = detectInlineFileLink(query.trim())
        if (direct && !seenPaths.has(direct.filePath)) {
          addFileItem(direct.filePath, undefined, direct.filePath)
        }
      }
    }

    // 3. 全局命令与面板快捷键（内置会话时光机入口 + commandRouter 注册项）
    if (!filesOnly) {
      const tmTitle = t('session.timeMachineTitle')
      list.push({
        id: 'cmd:session.timeMachine',
        group: 'commands',
        title: tmTitle,
        subtitle: t('session.timeMachineDeepHint'),
        badge: '⌘⇧F',
        keywords: `${tmTitle} time machine history search 时光机 历史会话 全文搜索`.toLowerCase(),
        execute: () => {
          closePalette()
          dispatchOpenSessionTimeMachine({ initialQuery: parsed.commandOnly ? '' : parsed.text })
        },
      })
      for (const cmd of commands.list()) {
        // Already added above with richer search keywords & initialQuery wiring
        if (cmd.id === 'session.timeMachine') continue
        const title = cmd.titleKey ? t(cmd.titleKey) : (cmd.title ?? cmd.id)
        list.push({
          id: `cmd:${cmd.id}`,
          group: 'commands',
          title,
          subtitle: cmd.id,
          badge: cmd.keybinding,
          keywords: `${title} ${cmd.id} ${cmd.category ?? ''}`.toLowerCase(),
          execute: () => {
            closePalette()
            void commands.execute(cmd.id)
          },
        })
      }
    }

    // 4. 全量会话切换（不再截断前 15 条，并融合后端 FTS5 全量历史与已归档会话召回）
    if (!filesOnly && !parsed.commandOnly) {
      const seenSessions = new Set<string>()
      for (const s of sessionStore.sessions) {
        if (s.synthetic || isSubAgentSession(s)) continue
        const ch = s.channel || 'web'
        const key = `${ch}:${s.chatID}`
        if (seenSessions.has(key)) continue
        seenSessions.add(key)
        const title = s.label || s.chatID
        list.push({
          id: `session:${key}`,
          group: 'sessions',
          title,
          subtitle: s.workDir || `${ch} · ${s.chatID}`,
          badge: s.status === 'running' ? 'live' : ch,
          keywords: `${title} ${s.chatID} ${s.workDir ?? ''} ${s.firstPrompt ?? ''} ${s.preview ?? ''}`.toLowerCase(),
          execute: () => {
            sessionStore.activateSession(s.chatID, ch)
            openAgentSessionTab(tabManager, s.chatID, ch, title)
            closePalette()
          },
        })
      }
      for (const hit of remoteSessions) {
        const s = hit.session
        const ch = s.channel || 'web'
        const key = `${ch}:${s.chat_id}`
        if (seenSessions.has(key)) continue
        seenSessions.add(key)
        const title = s.label || s.chat_id
        list.push({
          id: `session:${key}`,
          group: 'sessions',
          title,
          subtitle: hit.snippet || s.work_dir || `${ch} · ${s.chat_id}`,
          badge: (s.archived_at ?? 0) > 0 ? t('session.archive') : ch,
          keywords: `${title} ${s.chat_id} ${s.work_dir ?? ''} ${hit.snippet ?? ''} ${parsed.text}`.toLowerCase(),
          execute: () => {
            sessionStore.activateSession(s.chat_id, ch)
            openAgentSessionTab(tabManager, s.chat_id, ch, title)
            closePalette()
          },
        })
      }
    }

    if (!needle) return list.slice(0, 40)

    const scored = list
      .map((item) => {
        const lowerTitle = item.title.toLowerCase()
        let score = -1
        if (lowerTitle === needle) score = 100
        else if (lowerTitle.startsWith(needle)) score = 80
        else if (lowerTitle.includes(needle)) score = 60
        else if (item.keywords.includes(needle)) score = 40
        else {
          // 顺序子序列模糊匹配（如 "ttr" → "ToolRender.tsx"）
          let qi = 0
          for (let i = 0; i < item.keywords.length && qi < needle.length; i++) {
            if (item.keywords[i] === needle[qi]) qi++
          }
          if (qi === needle.length) score = 20
        }
        return { item, score }
      })
      .filter((x) => x.score > 0)
      .sort((a, b) => b.score - a.score)

    return scored.slice(0, 40).map((x) => x.item)
  }, [
    open,
    query,
    parsed.text,
    parsed.line,
    parsed.endLine,
    parsed.commandOnly,
    mode,
    cwd.cwd,
    tabManager,
    flatFiles,
    remoteFiles,
    remoteSessions,
    sessionStore,
    workspace,
    t,
    closePalette,
  ])

  useEffect(() => {
    setSelectedIndex((prev) => {
      if (items.length === 0) return 0
      return prev >= items.length ? 0 : prev
    })
  }, [items.length])

  const groupLabel = useCallback(
    (g: PaletteGroup): string => {
      switch (g) {
        case 'tabs':
          return t('palette.groupTabs')
        case 'files':
          return t('palette.groupFiles')
        case 'commands':
          return t('palette.groupCommands')
        case 'sessions':
          return t('palette.groupSessions')
      }
    },
    [t],
  )

  const handleKeyDown = (e: React.KeyboardEvent<HTMLInputElement>) => {
    if (e.key === 'Escape') {
      e.preventDefault()
      closePalette()
      return
    }
    if (e.key === 'ArrowDown') {
      e.preventDefault()
      if (items.length > 0) setSelectedIndex((i) => (i + 1) % items.length)
      return
    }
    if (e.key === 'ArrowUp') {
      e.preventDefault()
      if (items.length > 0) setSelectedIndex((i) => (i - 1 + items.length) % items.length)
      return
    }
    if (e.key === 'Enter' && items[selectedIndex]) {
      e.preventDefault()
      items[selectedIndex].execute(e.metaKey || e.ctrlKey)
    }
  }

  return (
    <AnimatePresence>
      {open && (
        <motion.div
          key="palette-backdrop"
          data-testid="command-palette-backdrop"
          initial={{ opacity: 0 }}
          animate={{ opacity: 1 }}
          exit={{ opacity: 0 }}
          transition={{ duration: prefersReduced ? 0.05 : 0.14 }}
          onClick={closePalette}
          className="fixed inset-0 z-50 flex items-start justify-center bg-black/45 px-4 pt-[12vh] backdrop-blur-sm"
        >
          <motion.div
            key="palette-dialog"
            role="dialog"
            aria-modal="true"
            aria-label={t('palette.title')}
            data-testid="command-palette-dialog"
            initial={prefersReduced ? { opacity: 0 } : { opacity: 0, scale: 0.96, y: -10 }}
            animate={prefersReduced ? { opacity: 1 } : { opacity: 1, scale: 1, y: 0 }}
            exit={prefersReduced ? { opacity: 0 } : { opacity: 0, scale: 0.97, y: -6 }}
            transition={prefersReduced ? { duration: 0.05 } : { type: 'spring', stiffness: 440, damping: 32 }}
            onClick={(e) => e.stopPropagation()}
            className="w-full max-w-[600px] overflow-hidden rounded-2xl border border-border-strong/70 bg-bg-elevated/95 text-text-primary shadow-[var(--shadow-elevated)] backdrop-blur-2xl"
          >
            {/* Top specular rim + input row */}
            <div className="flex items-center gap-2.5 border-b border-border-subtle px-4 py-3">
              <Search className="size-4 shrink-0 text-accent" />
              <input
                ref={inputRef}
                data-testid="command-palette-input"
                type="text"
                value={query}
                onChange={(e) => {
                  setQuery(e.target.value)
                  setSelectedIndex(0)
                }}
                onKeyDown={handleKeyDown}
                placeholder={mode === 'files' ? t('palette.placeholderFiles') : t('palette.placeholderAll')}
                className="min-w-0 flex-1 bg-transparent text-[13.5px] text-text-primary outline-none placeholder:text-text-muted"
              />
              <div className="flex shrink-0 items-center rounded-lg border border-border-subtle bg-bg-secondary p-0.5 text-[10.5px]">
                <button
                  type="button"
                  onClick={() => onModeChange('all')}
                  className={cn(
                    'cursor-pointer rounded-md px-2 py-0.5 font-medium transition-colors',
                    mode === 'all' ? 'bg-bg-elevated text-accent shadow-xs' : 'text-text-muted hover:text-text-primary',
                  )}
                >
                  ⌘K
                </button>
                <button
                  type="button"
                  onClick={() => onModeChange('files')}
                  className={cn(
                    'cursor-pointer rounded-md px-2 py-0.5 font-medium transition-colors',
                    mode === 'files' ? 'bg-bg-elevated text-accent shadow-xs' : 'text-text-muted hover:text-text-primary',
                  )}
                >
                  ⌘P
                </button>
              </div>
            </div>

            {/* Results list */}
            <div ref={listRef} className="max-h-[min(52vh,400px)] overflow-y-auto p-1.5">
              {items.length === 0 ? (
                <div className="flex flex-col items-center justify-center gap-1.5 py-10 text-xs text-text-muted">
                  <Sparkles className="size-4 text-text-muted/60" />
                  <span>{t('palette.empty')}</span>
                </div>
              ) : (
                items.map((item, index) => {
                  const active = index === selectedIndex
                  const prevGroup = index > 0 ? items[index - 1].group : null
                  const showHeader = item.group !== prevGroup
                  return (
                    <div key={item.id}>
                      {showHeader && (
                        <div className="px-2.5 pb-1 pt-2 text-[10px] font-semibold uppercase tracking-wider text-text-muted">
                          {groupLabel(item.group)}
                        </div>
                      )}
                      <button
                        type="button"
                        data-testid="command-palette-item"
                        data-active={active ? 'true' : 'false'}
                        onMouseEnter={() => setSelectedIndex(index)}
                        onClick={(e) => item.execute(e.metaKey || e.ctrlKey)}
                        className="relative flex w-full cursor-pointer items-center gap-2.5 rounded-xl px-2.5 py-2 text-left text-xs outline-none"
                      >
                        {active && (
                          <motion.span
                            layoutId={prefersReduced ? undefined : 'palette-active-highlight'}
                            transition={{ type: 'spring', stiffness: 520, damping: 36 }}
                            className="pointer-events-none absolute inset-0 rounded-xl border border-accent/30 bg-accent/10"
                          />
                        )}
                        <span className={cn('relative z-[1] flex size-6 shrink-0 items-center justify-center rounded-lg border border-border-subtle bg-bg-secondary', active && 'border-accent/40 text-accent')}>
                          {item.group === 'files' ? (
                            <FileText className="size-3.5" />
                          ) : item.group === 'tabs' ? (
                            <Layers className="size-3.5" />
                          ) : item.group === 'sessions' ? (
                            <Bot className="size-3.5" />
                          ) : item.id === 'cmd:session.timeMachine' ? (
                            <History className="size-3.5" />
                          ) : item.id.includes('session') ? (
                            <FolderGit2 className="size-3.5" />
                          ) : (
                            <CommandIcon className="size-3.5" />
                          )}
                        </span>
                        <div className="relative z-[1] flex min-w-0 flex-1 flex-col">
                          <span className="truncate font-medium text-text-primary">{item.title}</span>
                          {item.subtitle && item.subtitle !== item.title && (
                            <span className="truncate font-mono text-[10.5px] text-text-muted">
                              {item.subtitle}
                            </span>
                          )}
                        </div>
                        <div className="relative z-[1] flex shrink-0 items-center gap-1.5">
                          {item.badge && (
                            <span className="rounded-md border border-border-subtle bg-bg-secondary px-1.5 py-0.5 font-mono text-[10px] text-text-muted">
                              {item.badge}
                            </span>
                          )}
                          {item.isFile && (
                            <span
                              role="button"
                              tabIndex={-1}
                              title={t('agent.tool.splitRight')}
                              onClick={(e) => {
                                e.stopPropagation()
                                item.execute(true)
                              }}
                              className="flex size-5 items-center justify-center rounded-md text-text-muted transition-colors hover:bg-accent/15 hover:text-accent"
                            >
                              <Columns2 className="size-3" />
                            </span>
                          )}
                        </div>
                      </button>
                    </div>
                  )
                })
              )}
            </div>

            {/* Footer kbd legend */}
            <div className="flex items-center justify-between border-t border-border-subtle bg-bg-secondary/60 px-4 py-2 text-[10.5px] text-text-muted">
              <div className="flex items-center gap-3">
                <span className="flex items-center gap-1">
                  <kbd className="rounded border border-border bg-bg-primary px-1 font-mono text-[9.5px]">↑↓</kbd>
                </span>
                <span className="flex items-center gap-1">
                  <kbd className="rounded border border-border bg-bg-primary px-1 font-mono text-[9.5px]">↵</kbd>
                  <span>{t('agent.tool.openFile')}</span>
                </span>
                <span className="flex items-center gap-1">
                  <kbd className="rounded border border-border bg-bg-primary px-1 font-mono text-[9.5px]">⌘↵</kbd>
                  <span>{t('palette.splitHint')}</span>
                </span>
              </div>
              <kbd className="rounded border border-border bg-bg-primary px-1.5 font-mono text-[9.5px]">Esc</kbd>
            </div>
          </motion.div>
        </motion.div>
      )}
    </AnimatePresence>
  )
}
