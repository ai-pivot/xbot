/**
 * SessionViewBar — 会话列表视图栏：
 *   1. 分类切换（时间 / 项目 / 状态）+「全部折叠/展开」+「会话时光机 (⌘⇧F)」入口
 *   2. 非破坏性过滤胶囊条（按项目过滤 / 已归档视图 / 一键收纳 30 天闲置）
 *
 * 桌面 `core.sessions` 面板与手机抽屉 **共用同一实现**。
 */
import { useState } from 'react'
import {
  Archive,
  Check,
  ChevronsDownUp,
  ChevronsUpDown,
  FolderGit2,
  History,
  Sparkles,
  X,
} from 'lucide-react'
import { toast } from 'sonner'

import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { cn } from '@/lib/utils'
import { dispatchOpenSessionTimeMachine } from '@/lib/sessionEvents'
import { useI18n } from '@/providers/i18n'
import { useSessionStore } from '@/hooks/useSessionStore'
import { SESSION_CATEGORIES, collapseKey } from '@/lib/session-grouping'
import type { SessionCategory } from '@/types/shared'

interface SessionViewBarProps {
  /** Group keys of the CURRENT category (used by 全部折叠/展开). */
  groupKeys: string[]
  className?: string
}

function labelForCategory(c: SessionCategory, t: (k: string) => string): string {
  switch (c) {
    case 'time':
      return t('session.byTime')
    case 'status':
      return t('session.byStatus')
    case 'path':
      return t('session.byPath')
  }
}

function projectBasename(workDir: string): string {
  const clean = workDir.replace(/[\\/]+$/, '')
  const parts = clean.split(/[\\/]/)
  return parts[parts.length - 1] || clean
}

export function SessionViewBar({ groupKeys, className }: SessionViewBarProps) {
  const { t } = useI18n()
  const store = useSessionStore()
  const [projectMenuOpen, setProjectMenuOpen] = useState(false)
  const [archivingIdle, setArchivingIdle] = useState(false)

  const keys = groupKeys.map((k) => collapseKey(store.category, k))
  const allCollapsed = keys.length > 0 && keys.every((k) => store.collapsedGroups.has(k))
  const toggleLabel = allCollapsed ? t('session.expandAllGroups') : t('session.collapseAllGroups')

  // Guard optional catalog fields so lightweight unit-test mocks never throw.
  const projects = store.projects ?? []
  const workDirFilter = store.workDirFilter ?? ''
  const archivedView = store.archivedView ?? 'exclude'
  const archivedCount = store.archivedCount ?? 0
  const hasFilterSupport =
    typeof store.setWorkDirFilter === 'function' && typeof store.setArchivedView === 'function'
  const showFilterStrip =
    hasFilterSupport &&
    (projects.length > 0 || workDirFilter !== '' || archivedCount > 0 || archivedView !== 'exclude')

  const handleBatchArchiveIdle = async () => {
    if (!store.batchArchiveIdleSessions || archivingIdle) return
    setArchivingIdle(true)
    try {
      const count = await store.batchArchiveIdleSessions(30)
      toast.success(t('session.batchArchiveDone', { count }))
    } finally {
      setArchivingIdle(false)
    }
  }

  return (
    <div className="flex shrink-0 flex-col">
      <div
        className={cn(
          'mx-2.5 my-1 flex shrink-0 items-center gap-0.5 rounded-lg border border-border-subtle bg-bg-primary/65 p-0.5',
          className,
        )}
        data-testid="session-view-bar"
      >
        {SESSION_CATEGORIES.map((c) => {
          const active = store.category === c
          return (
            <button
              key={c}
              type="button"
              onClick={() => store.setCategory(c)}
              aria-pressed={active}
              data-testid={`session-category-${c}`}
              className={cn(
                'min-w-0 flex-1 truncate rounded-md px-2 py-1 text-[11px] font-medium transition-colors',
                active
                  ? 'bg-bg-elevated text-text-primary shadow-[var(--shadow-sm)]'
                  : 'text-text-muted hover:text-text-secondary',
              )}
            >
              {labelForCategory(c, t)}
            </button>
          )
        })}
        <button
          type="button"
          onClick={() => dispatchOpenSessionTimeMachine()}
          title={t('session.timeMachineTrigger')}
          aria-label={t('session.timeMachineTrigger')}
          data-testid="session-time-machine-trigger"
          className="flex size-6 shrink-0 items-center justify-center rounded-md text-text-muted transition-colors hover:bg-accent/15 hover:text-accent"
        >
          <History className="size-3.5" />
        </button>
        {keys.length > 0 && (
          <button
            type="button"
            onClick={() => store.setGroupsCollapsed(keys, !allCollapsed)}
            title={toggleLabel}
            aria-label={toggleLabel}
            data-testid="session-collapse-all"
            className="flex size-6 shrink-0 items-center justify-center rounded-md text-text-muted transition-colors hover:bg-bg-tertiary/60 hover:text-text-primary"
          >
            {allCollapsed ? <ChevronsUpDown className="size-3.5" /> : <ChevronsDownUp className="size-3.5" />}
          </button>
        )}
      </div>

      {showFilterStrip && (
        <div
          data-testid="session-filter-strip"
          className="mx-2.5 mb-1 flex flex-wrap items-center gap-1"
        >
          {/* Project filter pill */}
          {(projects.length > 0 || workDirFilter !== '') && (
            <Popover open={projectMenuOpen} onOpenChange={setProjectMenuOpen}>
              <PopoverTrigger asChild>
                <button
                  type="button"
                  data-testid="session-project-filter-pill"
                  className={cn(
                    'inline-flex max-w-[11rem] items-center gap-1 rounded-full border px-2 py-0.5 text-[10.5px] font-medium transition-colors',
                    workDirFilter
                      ? 'border-accent/40 bg-accent/12 text-accent'
                      : 'border-border-subtle bg-bg-tertiary/45 text-text-muted hover:text-text-secondary',
                  )}
                >
                  <FolderGit2 className="size-3 shrink-0" />
                  <span className="truncate">
                    {workDirFilter ? projectBasename(workDirFilter) : t('session.allProjects')}
                  </span>
                  {workDirFilter && (
                    <span
                      role="button"
                      tabIndex={-1}
                      aria-label={t('common.clear')}
                      onClick={(e) => {
                        e.stopPropagation()
                        store.setWorkDirFilter?.('')
                      }}
                      className="ml-0.5 rounded-full p-0.5 hover:bg-accent/20"
                    >
                      <X className="size-2.5" />
                    </span>
                  )}
                </button>
              </PopoverTrigger>
              <PopoverContent align="start" sideOffset={4} className="w-56 p-1">
                <button
                  type="button"
                  onClick={() => {
                    store.setWorkDirFilter?.('')
                    setProjectMenuOpen(false)
                  }}
                  className={cn(
                    'flex w-full items-center justify-between gap-2 rounded-md px-2 py-1.5 text-left text-xs transition-colors hover:bg-accent/10',
                    !workDirFilter ? 'font-medium text-accent' : 'text-text-secondary',
                  )}
                >
                  <span>{t('session.allProjects')}</span>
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
                        setProjectMenuOpen(false)
                      }}
                      title={proj.workDir}
                      className={cn(
                        'flex w-full items-center justify-between gap-2 rounded-md px-2 py-1.5 text-left text-xs transition-colors hover:bg-accent/10',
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
              </PopoverContent>
            </Popover>
          )}

          {/* Archived view toggle pill */}
          {(archivedCount > 0 || archivedView !== 'exclude') && (
            <button
              type="button"
              data-testid="session-archive-filter-pill"
              onClick={() => store.setArchivedView?.(archivedView === 'only' ? 'exclude' : 'only')}
              className={cn(
                'inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[10.5px] font-medium transition-colors',
                archivedView === 'only'
                  ? 'border-accent/40 bg-accent/12 text-accent'
                  : 'border-border-subtle bg-bg-tertiary/45 text-text-muted hover:text-text-secondary',
              )}
            >
              <Archive className="size-3 shrink-0" />
              <span>{t('session.archivedFilter', { count: archivedCount })}</span>
            </button>
          )}

          {/* Tidy 30d idle sessions quick pill */}
          {archivedView === 'exclude' && store.batchArchiveIdleSessions && store.sessions.length >= 12 && (
            <button
              type="button"
              disabled={archivingIdle}
              onClick={() => void handleBatchArchiveIdle()}
              title={t('session.batchArchiveIdle')}
              className="inline-flex items-center gap-1 rounded-full border border-border-subtle bg-bg-tertiary/35 px-2 py-0.5 text-[10.5px] text-text-muted transition-colors hover:border-accent/35 hover:text-accent disabled:opacity-50"
            >
              <Sparkles className="size-2.5 shrink-0" />
              <span className="truncate">{t('session.batchArchiveIdle')}</span>
            </button>
          )}
        </div>
      )}
    </div>
  )
}
