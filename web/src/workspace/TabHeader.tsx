/**
 * TabHeader — dockview tab header, "rounded pill block" design (布局 v2):
 *   - Tab bar background is var(--bg-secondary) (owned by index.css `.dv-tab`
 *     is transparent, so the bar shows through); each tab is a rounded-lg block.
 *   - Active tab: bg = var(--bg-primary) + 1px var(--border) border,
 *     text = var(--text-primary), icon = var(--accent), close × always visible.
 *   - Inactive tab: transparent bg + var(--text-muted) text; close × appears
 *     on hover only (always visible on touch devices — no hover there).
 */
import type { ComponentType, SVGProps } from 'react'
import { X, Bot, FileText, SquareTerminal, ListVideo, Box, FileDiff, Folder, Columns2 } from 'lucide-react'
import type { DockviewPanelApi } from 'dockview'
import type { PanelParams } from '@/types/tab'
import { cn } from '@/lib/utils'
import { useIsTouch } from '@/hooks/useIsMobile'
import { useDockviewContext } from '@/workspace/types'
import { useI18n } from '@/providers/i18n'
import {
  ContextMenu,
  ContextMenuContent,
  ContextMenuItem,
  ContextMenuSeparator,
} from '@/components/ui/context-menu'
import { TouchContextMenuTrigger } from '@/components/ui/TouchContextMenuTrigger'

type IconComponent = ComponentType<SVGProps<SVGSVGElement> & { size?: number | string }>

const ICONS: Record<string, IconComponent> = {
  bot: Bot,
  file: FileText,
  terminal: SquareTerminal,
  background: ListVideo,
}

const TYPE_ICONS: Record<PanelParams['type'], IconComponent> = {
  agent: Bot,
  file: FileText,
  terminal: SquareTerminal,
  background: ListVideo,
  plugin: Box,
  diff: FileDiff,
  review: FileDiff,
  artifact: FileText,
  panel: Folder,
}

export interface TabHeaderProps {
  params: PanelParams
  api: DockviewPanelApi
  isActive: boolean
  onActivate: () => void
}

export function TabHeader({ params, api, isActive, onActivate }: TabHeaderProps) {
  const isTouch = useIsTouch()
  const { t } = useI18n()
  const ctx = useDockviewContext()
  const tabManager = ctx.tabManager
  const Icon = (params.icon ? ICONS[params.icon] : null) ?? TYPE_ICONS[params.type]
  const fullTitle = params.type === 'file' ? (params.filePath || params.title) : params.title

  // 右键菜单 disable 态：同 group 的可关 tab 分布（TabManager 是 dockview 状态
  // 的镜像——tabs 变化时 ctx 更新触发 panel.update → 本组件 re-render）。
  const groupTabs = tabManager?.groupTabsOf(params.tabId) ?? []
  const selfIdx = groupTabs.findIndex((tab) => tab.tabId === params.tabId)
  const hasClosableLeft = selfIdx > 0 && groupTabs.slice(0, selfIdx).some((tab) => tab.closable)
  const hasClosableRight = selfIdx >= 0 && groupTabs.slice(selfIdx + 1).some((tab) => tab.closable)
  const hasClosableOther = groupTabs.some((tab, i) => i !== selfIdx && tab.closable)
  const hasClosableAny = groupTabs.some((tab) => tab.closable)

  return (
    <ContextMenu>
      <TouchContextMenuTrigger asChild>
        <div
          data-tab-type={params.type}
          className={cn(
            'group relative flex h-[28px] w-full min-w-0 cursor-pointer select-none items-center gap-1.5',
            'rounded-lg px-2.5 text-[12px] transition-all duration-150',
            isActive
              ? 'bg-bg-elevated font-medium text-text-primary shadow-[var(--shadow-sm)]'
              : 'bg-transparent text-text-muted hover:bg-bg-tertiary/55 hover:text-text-secondary',
          )}
          title={fullTitle}
          role="tab"
          aria-selected={isActive}
          tabIndex={isActive ? 0 : -1}
          onMouseDown={(e) => {
            if (e.button === 1) {
              if (params.closable) {
                e.preventDefault()
                api.close()
              } else {
                e.preventDefault()
              }
            }
          }}
          onClick={(e) => {
            e.stopPropagation()
            onActivate()
          }}
          onKeyDown={(e) => {
            if (e.key === 'Enter' || e.key === ' ') {
              e.preventDefault()
              onActivate()
            }
          }}
        >
          {isActive && (
            <span
              aria-hidden
              className="pointer-events-none absolute inset-x-3 -bottom-px h-[2px] rounded-full transition-opacity duration-200"
              style={{
                background: 'color-mix(in srgb, var(--accent) 90%, transparent)',
                boxShadow: '0 0 10px color-mix(in srgb, var(--accent) 55%, transparent)',
              }}
            />
          )}
          <Icon aria-hidden className={cn('size-3.5 shrink-0 transition-colors', isActive ? 'text-accent' : 'text-text-muted group-hover:text-text-secondary')} />
          <span className="min-w-0 flex-1 truncate leading-none">{params.title}</span>
          {params.closable && tabManager && (
            <button
              type="button"
              data-testid="tab-split-right"
              aria-label={t('tabs.splitRight')}
              title={t('tabs.splitRight')}
              className={cn(
                'flex size-[18px] shrink-0 items-center justify-center rounded-md text-text-muted',
                'transition-[color,background-color,opacity] duration-150 hover:bg-bg-tertiary hover:text-accent',
                'focus-visible:opacity-100 focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-accent',
                isActive ? 'opacity-70 hover:opacity-100' : 'opacity-0 group-hover:opacity-100',
              )}
              onClick={(e) => {
                e.stopPropagation()
                tabManager.splitRight(params.tabId)
              }}
            >
              <Columns2 aria-hidden className="size-3" />
            </button>
          )}
          {params.closable && (
            <button
              type="button"
              aria-label={t('common.close')}
              className={cn(
                'ml-0.5 flex size-[18px] shrink-0 items-center justify-center rounded-md text-text-muted',
                'transition-[color,background-color,opacity] duration-150 hover:bg-bg-tertiary hover:text-text-primary',
                'focus-visible:opacity-100 focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-accent',
                isActive || isTouch ? 'opacity-80 hover:opacity-100' : 'opacity-0 group-hover:opacity-100',
              )}
              onClick={(e) => {
                e.stopPropagation()
                api.close()
              }}
            >
              <X aria-hidden className="size-3" />
            </button>
          )}
        </div>
      </TouchContextMenuTrigger>
      <ContextMenuContent>
        <ContextMenuItem
          disabled={!tabManager}
          onSelect={() => tabManager?.splitRight(params.tabId)}
        >
          {t('tabs.splitRight')}
        </ContextMenuItem>
        <ContextMenuItem
          disabled={!params.closable}
          onSelect={() => tabManager?.closeTab(params.tabId)}
        >
          {t('tabs.close')}
        </ContextMenuItem>
        <ContextMenuSeparator />
        <ContextMenuItem
          disabled={!hasClosableLeft}
          onSelect={() => tabManager?.closeTabsInGroup(params.tabId, 'left')}
        >
          {t('tabs.closeLeft')}
        </ContextMenuItem>
        <ContextMenuItem
          disabled={!hasClosableRight}
          onSelect={() => tabManager?.closeTabsInGroup(params.tabId, 'right')}
        >
          {t('tabs.closeRight')}
        </ContextMenuItem>
        <ContextMenuItem
          disabled={!hasClosableOther}
          onSelect={() => tabManager?.closeTabsInGroup(params.tabId, 'others')}
        >
          {t('tabs.closeOthers')}
        </ContextMenuItem>
        <ContextMenuItem
          disabled={!hasClosableAny}
          onSelect={() => tabManager?.closeTabsInGroup(params.tabId, 'all')}
        >
          {t('tabs.closeAll')}
        </ContextMenuItem>
      </ContextMenuContent>
    </ContextMenu>
  )
}
