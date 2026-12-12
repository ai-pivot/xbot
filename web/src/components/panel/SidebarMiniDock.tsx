import { useMemo, useState, type ReactNode } from 'react'
import { motion } from 'framer-motion'
import { useActiveConcurrencyCount } from '@/lib/bgTaskLiveStore'
import {
  Brain,
  FolderTree,
  History,
  Info,
  ListChecks,
  MessageSquare,
  MoreHorizontal,
  Settings,
  Sparkles,
  TerminalSquare,
  type LucideIcon,
} from 'lucide-react'

import { usePanelDock } from './PanelLayout'
import { pluginIcon } from '@/plugin-runtime/pluginIcons'
import type { PanelBadge, PanelDefinition } from '@/plugin-api'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { dispatchOpenSessionTimeMachine } from '@/lib/sessionEvents'
import { commands } from '@/lib/commandRouter'
import { useI18n } from '@/providers/i18n'
import { cn } from '@/lib/utils'

const PRIMARY_DOCK_IDS = ['core.sessions', 'core.files', 'core.tasks', 'core.terminal'] as const

const PRIMARY_FALLBACK_META: Record<
  (typeof PRIMARY_DOCK_IDS)[number],
  { Icon: LucideIcon; labelKey: string }
> = {
  'core.sessions': { Icon: MessageSquare, labelKey: 'session.dockSessions' },
  'core.files': { Icon: FolderTree, labelKey: 'session.dockFiles' },
  'core.tasks': { Icon: ListChecks, labelKey: 'sidebar.tasks' },
  'core.terminal': { Icon: TerminalSquare, labelKey: 'session.dockTerminal' },
}

interface WorkspaceMenuItem {
  id: string
  title: string
  shortcut?: string
  badge?: PanelBadge | null
  Icon: LucideIcon
  onSelect: () => void
}

function isPureRailBadge(def: PanelDefinition): boolean {
  return Boolean(
    def.badgeRender &&
      (def.location?.zone === 'top' || def.location?.zone === 'bottom'),
  )
}

function resolveBentoIcon(def: PanelDefinition): LucideIcon {
  if (def.id === 'core.memory') return Brain
  if (def.id === 'core.tasks') return ListChecks
  if (def.id === 'core.info') return Info
  return pluginIcon(def.icon)
}

export interface SidebarMiniDockProps {
  /** Distinct Framer Motion layoutId namespace ('main' | 'peek') to avoid cross-instance shared layout jumps. */
  scope?: 'main' | 'peek'
  /** Optional notification when Bento popover open state changes (keeps EdgePeekDrawer open while interacting). */
  onPopoverOpenChange?: (open: boolean) => void
}

export function SidebarMiniDock({
  scope = 'main',
  onPopoverOpenChange,
}: SidebarMiniDockProps): ReactNode {
  const { t } = useI18n()
  const dock = usePanelDock()
  const activeTaskCount = useActiveConcurrencyCount()
  const [bentoOpen, setBentoOpen] = useState(false)

  const handleBentoOpenChange = (next: boolean) => {
    setBentoOpen(next)
    onPopoverOpenChange?.(next)
  }

  const sideIds = dock.zoneIds('side')
  const expandedSideIds = sideIds.filter((pid) => !dock.entryOf(pid).collapsed)
  const activePanelId =
    expandedSideIds.length === 1
      ? expandedSideIds[0]
      : expandedSideIds.includes('core.sessions')
        ? 'core.sessions'
        : (expandedSideIds[0] ?? null)

  const primarySet = useMemo(() => new Set<string>(PRIMARY_DOCK_IDS), [])

  const secondaryPanelDefs = useMemo(
    () =>
      dock.defs.filter(
        (d) => !primarySet.has(d.id) && !isPureRailBadge(d),
      ),
    [dock.defs, primarySet],
  )

  const isSecondaryActive = Boolean(
    activePanelId && !primarySet.has(activePanelId),
  )

  const bentoTiles = useMemo<WorkspaceMenuItem[]>(() => {
    const panelTiles: WorkspaceMenuItem[] = secondaryPanelDefs.map((def) => ({
      id: def.id,
      title: def.labelKey ? t(def.labelKey) : def.title,
      badge: def.badges?.() ?? null,
      Icon: resolveBentoIcon(def),
      onSelect: () => {
        dock.focusPanel(def.id)
        handleBentoOpenChange(false)
      },
    }))

    const utilityFallbacks: WorkspaceMenuItem[] = [
      {
        id: 'util.timeMachine',
        title: t('session.timeMachineTitle'),
        shortcut: '⌘⇧F',
        Icon: History,
        onSelect: () => {
          handleBentoOpenChange(false)
          dispatchOpenSessionTimeMachine()
        },
      },
      {
        id: 'util.spotlight',
        title: t('palette.title'),
        shortcut: '⌘K',
        Icon: Sparkles,
        onSelect: () => {
          handleBentoOpenChange(false)
          void commands.execute('commandPalette.open')
        },
      },
      {
        id: 'util.settings',
        title: t('settings.title'),
        Icon: Settings,
        onSelect: () => {
          handleBentoOpenChange(false)
          void commands.execute('settings.open')
        },
      },
    ]

    const combined = [...panelTiles]
    for (const util of utilityFallbacks) {
      if (combined.length >= 6) break
      combined.push(util)
    }
    return combined
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [secondaryPanelDefs, dock, t])

  return (
    <div
      data-testid={scope === 'main' ? 'sidebar-mini-dock' : `sidebar-mini-dock-${scope}`}
      className="shrink-0 border-t border-border-subtle bg-bg-secondary px-2 py-1.5"
    >
      <div
        className="flex h-8 items-center justify-between gap-1"
      >
        {PRIMARY_DOCK_IDS.map((id) => {
          const def = dock.defs.find((d) => d.id === id)
          const fallback = PRIMARY_FALLBACK_META[id]
          const Icon = def ? pluginIcon(def.icon) : fallback.Icon
          const label = def?.labelKey
            ? t(def.labelKey)
            : def?.title ?? t(fallback.labelKey)
          const badge =
            id === 'core.tasks' && activeTaskCount > 0
              ? { text: String(activeTaskCount), color: 'var(--accent)' }
              : (def?.badges?.() ?? null)
          const isActive = activePanelId === id

          return (
            <button
              key={id}
              type="button"
              data-activity-item={id}
              data-mini-dock-item={id}
              aria-label={label}
              title={label}
              aria-pressed={isActive}
              onClick={() => dock.focusPanel(id)}
              className={cn(
                'relative flex h-7 flex-1 cursor-pointer items-center justify-center rounded-lg transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/45',
                isActive
                  ? 'text-accent'
                  : 'text-text-muted hover:bg-bg-tertiary/65 hover:text-text-primary',
              )}
            >
              {isActive && (
                <motion.span
                  layoutId={`mini-dock-pill-${scope}`}
                  transition={{ type: 'spring', stiffness: 460, damping: 34 }}
                  className="pointer-events-none absolute inset-0 rounded-lg bg-text-primary/[0.07]"
                />
              )}
              <Icon className="relative z-10 size-4" />
              {badge ? (
                <span
                  className="pointer-events-none absolute -top-0.5 right-1 z-10 max-w-[26px] truncate rounded-full px-1 text-[8px] font-semibold leading-3 tabular-nums"
                  style={{
                    background: `color-mix(in srgb, ${badge.color} 22%, var(--bg-elevated))`,
                    color: badge.color,
                  }}
                >
                  {badge.text}
                </span>
              ) : null}
            </button>
          )
        })}

        <div className="mx-0.5 h-4 w-px shrink-0 bg-border-subtle" aria-hidden="true" />

        <Popover open={bentoOpen} onOpenChange={handleBentoOpenChange}>
          <PopoverTrigger asChild>
            <button
              type="button"
              data-testid={scope === 'main' ? 'bento-launcher-trigger' : `bento-launcher-trigger-${scope}`}
              aria-label={t('session.dockToolbox')}
              title={t('session.bentoTitle')}
              aria-expanded={bentoOpen}
              className={cn(
                'relative flex h-7 shrink-0 cursor-pointer items-center gap-1 rounded-lg px-2 text-[11.5px] font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/45 active:scale-95',
                bentoOpen || isSecondaryActive
                  ? 'bg-text-primary/[0.08] text-accent'
                  : 'text-text-muted hover:bg-bg-tertiary/65 hover:text-text-primary',
              )}
            >
              <MoreHorizontal className="size-3.5 shrink-0" />
              <span className="hidden min-[240px]:inline">{t('session.dockToolbox')}</span>
            </button>
          </PopoverTrigger>

          <PopoverContent
            data-testid="bento-launcher-popover"
            side="top"
            align="end"
            sideOffset={8}
            className="w-[224px] rounded-xl border border-border-subtle bg-bg-elevated p-1.5 shadow-[var(--shadow-elevated)]"
          >
            <div className="px-2.5 pb-1.5 pt-1 text-[10.5px] font-medium text-text-muted">
              {t('session.bentoTitle')}
            </div>

            <div className="flex flex-col gap-0.5">
              {bentoTiles.map((tile) => {
                const TileIcon = tile.Icon
                const isTileActive = activePanelId === tile.id
                return (
                  <button
                    key={tile.id}
                    type="button"
                    data-bento-item={tile.id}
                    onClick={tile.onSelect}
                    className={cn(
                      'group flex h-8 w-full cursor-pointer items-center gap-2.5 rounded-lg px-2.5 text-left text-[12.5px] transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/45',
                      isTileActive
                        ? 'bg-text-primary/[0.07] font-medium text-accent'
                        : 'text-text-primary hover:bg-text-primary/[0.05]',
                    )}
                  >
                    <TileIcon
                      className={cn(
                        'size-3.5 shrink-0 transition-colors',
                        isTileActive ? 'text-accent' : 'text-text-muted group-hover:text-text-secondary',
                      )}
                    />
                    <span className="min-w-0 flex-1 truncate">{tile.title}</span>
                    {tile.badge ? (
                      <span
                        className="max-w-[48px] shrink-0 truncate rounded-full px-1.5 py-0.5 text-[9.5px] font-semibold tabular-nums"
                        style={{
                          background: `color-mix(in srgb, ${tile.badge.color} 18%, transparent)`,
                          color: tile.badge.color,
                        }}
                      >
                        {tile.badge.text}
                      </span>
                    ) : tile.shortcut ? (
                      <kbd className="shrink-0 font-mono text-[10px] text-text-muted">
                        {tile.shortcut}
                      </kbd>
                    ) : null}
                  </button>
                )
              })}
            </div>
          </PopoverContent>
        </Popover>
      </div>
    </div>
  )
}
