/**
 * RightDrawerOverviewPopover — Featherweight floating Overview quick-peek
 * anchored to the topbar Right Drawer toggle when the drawer is collapsed
 * (surpassing AGY's collapsed Overview card).
 */
import { useMemo, useRef, useState } from 'react'
import { PanelRight } from 'lucide-react'

import { useSessionArtifacts } from '@/interactions/store'
import { useSessionStore } from '@/hooks/useSessionStore'
import { isRunningBgTask, useTasks } from '@/hooks/useTasks'
import { useWSConnection } from '@/hooks/useWSConnection'
import { dispatchOpenSessionTimeMachine } from '@/lib/sessionEvents'
import { cn } from '@/lib/utils'
import { useI18n } from '@/providers/i18n'
import { ArtifactKindIcon } from '@/interactions/ArtifactKindIcon'
import { findSessionNode } from '@/components/sidebar/TasksPanel'
import { flattenSubAgentTreeWithDepth } from '@/components/session/session-tree'
import type { TabManager } from '@/hooks/useTabManager'
import type { RightDrawerView } from '@/components/sidebar/RightContextDrawer'

export interface RightDrawerOverviewPopoverProps {
  drawerOpen: boolean
  onToggleDrawer: () => void
  onOpenDrawerView: (view: RightDrawerView) => void
  tabManager: TabManager
}

export function RightDrawerOverviewPopover({
  drawerOpen,
  onToggleDrawer,
  onOpenDrawerView,
  tabManager,
}: RightDrawerOverviewPopoverProps) {
  const { t } = useI18n()
  const ws = useWSConnection()
  const sessionStore = useSessionStore()
  const active = sessionStore.activeSession

  const [peekOpen, setPeekOpen] = useState(false)
  const closeTimerRef = useRef<number | null>(null)

  const artifacts = useSessionArtifacts(active?.channel, active?.chatID)
  const { bgTasks } = useTasks(ws, !drawerOpen ? active : null)

  const runningSubAgentsCount = useMemo(() => {
    if (!active) return 0
    const node = findSessionNode(sessionStore.sessions, active)
    if (!node?.children?.length) return 0
    return flattenSubAgentTreeWithDepth([{ ...node, children: node.children }]).filter(
      ({ session }) => session.running || session.status === 'running',
    ).length
  }, [active, sessionStore.sessions])

  const runningBgTasks = useMemo(
    () => bgTasks.filter((tItem) => isRunningBgTask(tItem)),
    [bgTasks],
  )
  const runningTotal = runningSubAgentsCount + runningBgTasks.length
  const waitingArtifactsCount = useMemo(
    () => artifacts.filter((a) => a.review_status === 'waiting' || a.draft_comment_count > 0).length,
    [artifacts],
  )

  const clearTimer = () => {
    if (closeTimerRef.current !== null) {
      window.clearTimeout(closeTimerRef.current)
      closeTimerRef.current = null
    }
  }

  const handleEnter = () => {
    if (drawerOpen) return
    clearTimer()
    setPeekOpen(true)
  }

  const handleLeave = () => {
    clearTimer()
    closeTimerRef.current = window.setTimeout(() => setPeekOpen(false), 160)
  }

  const openArtifactTab = (art: (typeof artifacts)[number]) => {
    setPeekOpen(false)
    tabManager.openTab({
      type: 'artifact',
      title: art.title || art.file_name,
      icon: 'file',
      closable: true,
      data: {
        artifactId: art.id,
        artifactChannel: art.channel,
        artifactChatID: art.chat_id,
      },
    })
  }

  return (
    <div
      className="relative shrink-0"
      onMouseEnter={handleEnter}
      onMouseLeave={handleLeave}
    >
      <button
        type="button"
        data-testid="right-drawer-toggle"
        aria-label={t('drawer.toggle')}
        aria-expanded={drawerOpen}
        title={`${t('drawer.toggle')} (⌘J)`}
        onClick={() => {
          setPeekOpen(false)
          onToggleDrawer()
        }}
        className={cn(
          'relative flex size-7 shrink-0 cursor-pointer items-center justify-center rounded-lg transition-colors hover:bg-bg-tertiary/70 hover:text-text-primary active:scale-95 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-app-accent/50',
          drawerOpen ? 'bg-text-primary/[0.08] text-text-primary' : 'text-text-secondary',
        )}
      >
        <PanelRight className="size-3.5" />
        {!drawerOpen && (runningTotal > 0 || waitingArtifactsCount > 0) && (
          <span
            className={cn(
              'absolute top-1 right-1 size-1.5 rounded-full',
              runningTotal > 0 ? 'animate-pulse bg-emerald-500' : 'bg-amber-500',
            )}
          />
        )}
      </button>

      {!drawerOpen && peekOpen && (
        <div
          data-testid="right-drawer-overview-popover"
          className="absolute top-full right-0 z-50 mt-1.5 w-[290px] overflow-hidden rounded-2xl border border-border/85 bg-bg-elevated/95 p-2.5 shadow-2xl backdrop-blur-md"
        >
          {/* Compact 4-segment quick launcher */}
          <div className="mb-2.5 grid grid-cols-3 gap-0.5 rounded-lg border border-border/75 bg-bg-secondary/70 p-0.5 text-[11.5px] font-medium">
            <button
              type="button"
              onClick={() => {
                setPeekOpen(false)
                onOpenDrawerView('files')
              }}
              className="cursor-pointer rounded-md px-2 py-1 text-text-secondary transition-colors hover:bg-bg-primary hover:text-text-primary"
            >
              {t('sidebar.files')}
            </button>
            <button
              type="button"
              onClick={() => {
                setPeekOpen(false)
                onOpenDrawerView('terminal')
              }}
              className="cursor-pointer rounded-md px-2 py-1 text-text-secondary transition-colors hover:bg-bg-primary hover:text-text-primary"
            >
              {t('sidebar.terminal')}
            </button>
            <button
              type="button"
              onClick={() => {
                setPeekOpen(false)
                dispatchOpenSessionTimeMachine()
              }}
              className="cursor-pointer rounded-md px-2 py-1 text-text-secondary transition-colors hover:bg-bg-primary hover:text-text-primary"
            >
              History
            </button>
          </div>

          {/* Artifacts preview */}
          <div className="mb-2">
            <div className="mb-1 flex items-center justify-between px-1 text-[11px] font-medium text-text-muted">
              <span>Artifacts ({artifacts.length})</span>
            </div>
            {artifacts.length === 0 ? (
              <p className="px-1.5 py-1 text-[11px] text-text-muted/75">暂无会话产物</p>
            ) : (
              <div className="space-y-0.5">
                {artifacts.slice(0, 3).map((art) => (
                  <button
                    key={art.id}
                    type="button"
                    onClick={() => openArtifactTab(art)}
                    className="flex w-full cursor-pointer items-center gap-2 rounded-lg px-1.5 py-1 text-left transition-colors hover:bg-text-primary/[0.05]"
                  >
                    <ArtifactKindIcon kind={art.kind} />
                    <span
                      className="min-w-0 flex-1 truncate text-[12px] text-text-primary"
                      title={art.title && art.title !== art.file_name ? `${art.title} (${art.file_name})` : art.file_name}
                    >
                      {art.title || art.file_name}
                    </span>
                    {art.origin_agent && (
                      <span className="max-w-[68px] shrink-0 truncate rounded bg-indigo-500/10 px-1 py-px font-mono text-[9.5px] text-indigo-600 dark:text-indigo-300">
                        {art.origin_agent}
                      </span>
                    )}
                    {art.draft_comment_count > 0 ? (
                      <span className="rounded bg-indigo-500/15 px-1.5 py-px font-mono text-[10px] font-semibold text-indigo-600 dark:text-indigo-300">
                        {art.draft_comment_count}
                      </span>
                    ) : art.review_status === 'waiting' ? (
                      <span className="size-1.5 shrink-0 rounded-full bg-amber-500" />
                    ) : null}
                  </button>
                ))}
              </div>
            )}
          </div>

          {/* Active running preview */}
          {runningTotal > 0 && (
            <div className="mb-2 border-t border-border/60 pt-2">
              <div className="mb-1 px-1 text-[11px] font-medium text-text-muted">
                Running ({runningTotal})
              </div>
              {runningBgTasks.slice(0, 2).map((task) => (
                <div
                  key={task.id}
                  className="flex items-center gap-2 rounded-lg px-1.5 py-1 text-[11.5px]"
                >
                  <span className="size-1.5 shrink-0 animate-pulse rounded-full bg-emerald-500" />
                  <span className="min-w-0 flex-1 truncate font-mono text-text-primary">
                    {task.command}
                  </span>
                </div>
              ))}
            </div>
          )}

          {/* Expand Drawer footer */}
          <button
            type="button"
            onClick={() => {
              setPeekOpen(false)
              onToggleDrawer()
            }}
            className="flex w-full cursor-pointer items-center justify-between border-t border-border/60 px-1.5 pt-2 text-[11.5px] font-medium text-text-secondary transition-colors hover:text-text-primary"
          >
            <span>展开侧边栏</span>
            <kbd className="font-mono text-[10px] text-text-muted">⌘J</kbd>
          </button>
        </div>
      )}
    </div>
  )
}
