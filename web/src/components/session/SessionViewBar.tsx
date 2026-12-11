/**
 * SessionViewBar & SessionFilterMenu — V3 极简时间流会话过滤控件。
 *
 * 2026-12-06 V3 重构：
 *   - 砍掉冗余的「时间 / 项目 / 状态」三段分类栏（默认统一按时间流排序）；
 *   - 项目过滤、归档视图、收纳 30 天闲置、全部折叠/展开、会话时光机、多选管理
 *     统一收进顶栏的 `SessionFilterMenu`（SlidersHorizontal 图标弹出菜单）；
 *   - 仅在用户主动开启「按项目过滤」或「已归档视图」时，在列表顶部展示一条
 *     可一键清除的激活过滤提示，默认态占用 **0px** 垂直空间。
 */
import { useState } from 'react'
import {
  Archive,
  Check,
  CheckSquare,
  ChevronsDownUp,
  ChevronsUpDown,
  FolderGit2,
  History,
  SlidersHorizontal,
  Sparkles,
  X,
} from 'lucide-react'
import { toast } from 'sonner'

import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { cn } from '@/lib/utils'
import { dispatchOpenSessionTimeMachine } from '@/lib/sessionEvents'
import { useI18n } from '@/providers/i18n'
import { useSessionStore } from '@/hooks/useSessionStore'
import { collapseKey } from '@/lib/session-grouping'

interface SessionViewBarProps {
  /** Group keys of the CURRENT time-ordered view (used by 全部折叠/展开). */
  groupKeys: string[]
  className?: string
}

interface SessionFilterMenuProps {
  groupKeys: string[]
  multiSelectMode?: boolean
  onToggleMultiSelect?: () => void
  className?: string
}

function projectBasename(workDir: string): string {
  const clean = workDir.replace(/[\\/]+$/, '')
  const parts = clean.split(/[\\/]/)
  return parts[parts.length - 1] || clean
}

/**
 * Compact SlidersHorizontal popover button placed in the single 44px sidebar header.
 * Houses project filter, archive view, 30d idle cleanup, collapse-all, multi-select, and Time Machine.
 */
export function SessionFilterMenu({
  groupKeys,
  multiSelectMode = false,
  onToggleMultiSelect,
  className,
}: SessionFilterMenuProps) {
  const { t } = useI18n()
  const store = useSessionStore()
  const [open, setOpen] = useState(false)
  const [archivingIdle, setArchivingIdle] = useState(false)

  const keys = groupKeys.map((k) => collapseKey('time', k))
  const allCollapsed = keys.length > 0 && keys.every((k) => store.collapsedGroups.has(k))
  const toggleLabel = allCollapsed ? t('session.expandAllGroups') : t('session.collapseAllGroups')

  const projects = store.projects ?? []
  const workDirFilter = store.workDirFilter ?? ''
  const archivedView = store.archivedView ?? 'exclude'
  const archivedCount = store.archivedCount ?? 0
  const hasActiveFilter = workDirFilter !== '' || archivedView !== 'exclude'

  const handleBatchArchiveIdle = async () => {
    if (!store.batchArchiveIdleSessions || archivingIdle) return
    setArchivingIdle(true)
    try {
      const count = await store.batchArchiveIdleSessions(30)
      toast.success(t('session.batchArchiveDone', { count }))
      setOpen(false)
    } finally {
      setArchivingIdle(false)
    }
  }

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <button
          type="button"
          data-testid="session-filter-menu-trigger"
          aria-label={t('session.allProjects')}
          title={t('session.allProjects')}
          className={cn(
            'relative flex size-7 shrink-0 cursor-pointer items-center justify-center rounded-lg transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-app-accent/50',
            hasActiveFilter
              ? 'bg-accent/12 text-accent'
              : 'text-text-secondary hover:bg-bg-tertiary/70 hover:text-text-primary',
            className,
          )}
        >
          <SlidersHorizontal className="size-3.5" />
          {hasActiveFilter && (
            <span
              aria-hidden
              className="absolute top-1 right-1 size-1.5 rounded-full bg-accent"
            />
          )}
        </button>
      </PopoverTrigger>
      <PopoverContent align="end" sideOffset={6} className="w-60 p-1.5" data-testid="session-filter-popover">
        {/* Quick actions */}
        <div className="space-y-0.5">
          <button
            type="button"
            data-testid="session-time-machine-trigger"
            onClick={() => {
              setOpen(false)
              dispatchOpenSessionTimeMachine()
            }}
            className="flex w-full cursor-pointer items-center justify-between gap-2 rounded-md px-2 py-1.5 text-left text-xs text-text-secondary transition-colors hover:bg-bg-tertiary/70 hover:text-text-primary"
          >
            <span className="flex items-center gap-2">
              <History className="size-3.5 text-accent" />
              <span>{t('session.timeMachineTitle')}</span>
            </span>
            <kbd className="font-mono text-[10px] text-text-muted">⌘⇧F</kbd>
          </button>

          {keys.length > 0 && (
            <button
              type="button"
              data-testid="session-collapse-all"
              onClick={() => {
                store.setGroupsCollapsed(keys, !allCollapsed)
                setOpen(false)
              }}
              className="flex w-full cursor-pointer items-center gap-2 rounded-md px-2 py-1.5 text-left text-xs text-text-secondary transition-colors hover:bg-bg-tertiary/70 hover:text-text-primary"
            >
              {allCollapsed ? <ChevronsUpDown className="size-3.5" /> : <ChevronsDownUp className="size-3.5" />}
              <span>{toggleLabel}</span>
            </button>
          )}

          {onToggleMultiSelect && (
            <button
              type="button"
              data-testid="session-multiselect-menu-item"
              onClick={() => {
                onToggleMultiSelect()
                setOpen(false)
              }}
              className={cn(
                'flex w-full cursor-pointer items-center justify-between gap-2 rounded-md px-2 py-1.5 text-left text-xs transition-colors hover:bg-bg-tertiary/70',
                multiSelectMode ? 'font-medium text-accent' : 'text-text-secondary hover:text-text-primary',
              )}
            >
              <span className="flex items-center gap-2">
                <CheckSquare className="size-3.5" />
                <span>{t('session.multiSelect')}</span>
              </span>
              {multiSelectMode && <Check className="size-3.5 shrink-0" />}
            </button>
          )}

          {(archivedCount > 0 || archivedView !== 'exclude') && store.setArchivedView && (
            <button
              type="button"
              data-testid="session-archive-filter-pill"
              onClick={() => {
                store.setArchivedView?.(archivedView === 'only' ? 'exclude' : 'only')
                setOpen(false)
              }}
              className={cn(
                'flex w-full cursor-pointer items-center justify-between gap-2 rounded-md px-2 py-1.5 text-left text-xs transition-colors hover:bg-bg-tertiary/70',
                archivedView === 'only' ? 'font-medium text-accent' : 'text-text-secondary hover:text-text-primary',
              )}
            >
              <span className="flex items-center gap-2">
                <Archive className="size-3.5" />
                <span>{t('session.archivedFilter', { count: archivedCount })}</span>
              </span>
              {archivedView === 'only' && <Check className="size-3.5 shrink-0" />}
            </button>
          )}

          {archivedView === 'exclude' && store.batchArchiveIdleSessions && store.sessions.length >= 12 && (
            <button
              type="button"
              disabled={archivingIdle}
              onClick={() => void handleBatchArchiveIdle()}
              className="flex w-full cursor-pointer items-center gap-2 rounded-md px-2 py-1.5 text-left text-xs text-text-secondary transition-colors hover:bg-bg-tertiary/70 hover:text-text-primary disabled:opacity-50"
            >
              <Sparkles className="size-3.5 text-amber-500" />
              <span className="truncate">{t('session.batchArchiveIdle')}</span>
            </button>
          )}
        </div>

        {/* Project filter list */}
        {(projects.length > 0 || workDirFilter !== '') && store.setWorkDirFilter && (
          <div className="mt-1.5 border-t border-border-subtle pt-1.5">
            <div className="px-2 pb-1 text-[10.5px] font-medium text-text-muted">
              {t('session.byPath')}
            </div>
            <div className="max-h-44 space-y-0.5 overflow-y-auto">
              <button
                type="button"
                onClick={() => {
                  store.setWorkDirFilter?.('')
                  setOpen(false)
                }}
                className={cn(
                  'flex w-full cursor-pointer items-center justify-between gap-2 rounded-md px-2 py-1 text-left text-xs transition-colors hover:bg-bg-tertiary/70',
                  !workDirFilter ? 'font-medium text-accent' : 'text-text-secondary',
                )}
              >
                <span className="flex items-center gap-1.5">
                  <FolderGit2 className="size-3 shrink-0" />
                  <span>{t('session.allProjects')}</span>
                </span>
                {!workDirFilter && <Check className="size-3.5 shrink-0" />}
              </button>
              {projects.map((proj) => {
                const selected = workDirFilter === proj.workDir
                return (
                  <button
                    key={proj.workDir}
                    type="button"
                    onClick={() => {
                      store.setWorkDirFilter?.(proj.workDir)
                      setOpen(false)
                    }}
                    title={proj.workDir}
                    className={cn(
                      'flex w-full cursor-pointer items-center justify-between gap-2 rounded-md px-2 py-1 text-left text-xs transition-colors hover:bg-bg-tertiary/70',
                      selected ? 'font-medium text-accent' : 'text-text-secondary',
                    )}
                  >
                    <span className="min-w-0 flex-1 truncate">{projectBasename(proj.workDir)}</span>
                    <span className="shrink-0 rounded-full bg-bg-tertiary px-1.5 py-0.5 text-[10px] tabular-nums text-text-muted">
                      {proj.count}
                    </span>
                  </button>
                )
              })}
            </div>
          </div>
        )}
      </PopoverContent>
    </Popover>
  )
}

/**
 * Active-only filter bar: renders nothing (0px) in the default chronological state.
 * Only displays dismissible chips when a project or archived filter is actively applied.
 */
export function SessionViewBar({ className }: SessionViewBarProps) {
  const { t } = useI18n()
  const store = useSessionStore()

  const workDirFilter = store.workDirFilter ?? ''
  const archivedView = store.archivedView ?? 'exclude'
  const archivedCount = store.archivedCount ?? 0

  if (!workDirFilter && archivedView === 'exclude') {
    return null
  }

  return (
    <div
      data-testid="session-view-bar"
      className={cn('mx-2.5 mb-1.5 flex shrink-0 flex-wrap items-center gap-1.5', className)}
    >
      {workDirFilter && (
        <span
          data-testid="session-project-filter-pill"
          className="inline-flex max-w-[12rem] items-center gap-1 rounded-full bg-accent/10 px-2 py-0.5 text-[11px] font-medium text-accent"
        >
          <FolderGit2 className="size-3 shrink-0" />
          <span className="truncate">{projectBasename(workDirFilter)}</span>
          <button
            type="button"
            aria-label={t('common.clear')}
            onClick={() => store.setWorkDirFilter?.('')}
            className="ml-0.5 cursor-pointer rounded-full p-0.5 hover:bg-accent/20"
          >
            <X className="size-2.5" />
          </button>
        </span>
      )}
      {archivedView !== 'exclude' && (
        <button
          type="button"
          data-testid="session-archive-filter-pill"
          onClick={() => store.setArchivedView?.('exclude')}
          className="inline-flex cursor-pointer items-center gap-1 rounded-full bg-accent/10 px-2 py-0.5 text-[11px] font-medium text-accent hover:bg-accent/18"
        >
          <Archive className="size-3 shrink-0" />
          <span>{t('session.archivedFilter', { count: archivedCount })}</span>
          <X className="size-2.5" />
        </button>
      )}
    </div>
  )
}
