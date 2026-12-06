import { useMemo, useState, type ReactNode } from 'react'
import { motion } from 'framer-motion'
import {
  Brain,
  FolderTree,
  History,
  Info,
  LayoutGrid,
  ListChecks,
  MessageSquare,
  Search,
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

const PRIMARY_DOCK_IDS = ['core.sessions', 'core.files', 'core.search', 'core.terminal'] as const

const PRIMARY_FALLBACK_META: Record<
  (typeof PRIMARY_DOCK_IDS)[number],
  { Icon: LucideIcon; labelKey: string }
> = {
  'core.sessions': { Icon: MessageSquare, labelKey: 'session.dockSessions' },
  'core.files': { Icon: FolderTree, labelKey: 'session.dockFiles' },
  'core.search': { Icon: Search, labelKey: 'session.dockSearch' },
  'core.terminal': { Icon: TerminalSquare, labelKey: 'session.dockTerminal' },
}

const BENTO_PALETTE = [
  '#8b5cf6', // violet
  '#f59e0b', // amber
  '#06b6d4', // cyan
  '#10b981', // emerald
  '#f43f5e', // rose
  '#3b82f6', // sky/blue
] as const

interface BentoTileItem {
  id: string
  title: string
  subtitle?: string
  shortcut?: string
  badge?: PanelBadge | null
  tint: string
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

  const bentoTiles = useMemo<BentoTileItem[]>(() => {
    const panelTiles: BentoTileItem[] = secondaryPanelDefs.map((def, idx) => ({
      id: def.id,
      title: def.labelKey ? t(def.labelKey) : def.title,
      badge: def.badges?.() ?? null,
      tint: BENTO_PALETTE[idx % BENTO_PALETTE.length]!,
      Icon: resolveBentoIcon(def),
      onSelect: () => {
        dock.focusPanel(def.id)
        handleBentoOpenChange(false)
      },
    }))

    const utilityFallbacks: BentoTileItem[] = [
      {
        id: 'util.timeMachine',
        title: t('session.timeMachineTitle'),
        shortcut: '⌘⇧F',
        tint: '#6366f1',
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
        tint: '#10b981',
        Icon: Sparkles,
        onSelect: () => {
          handleBentoOpenChange(false)
          void commands.execute('commandPalette.open')
        },
      },
      {
        id: 'util.settings',
        title: t('settings.title'),
        tint: '#ec4899',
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
      className="shrink-0 px-2.5 pt-1.5 pb-2"
    >
      <div
        className="flex h-10 items-center justify-between gap-1 rounded-xl border border-border-subtle/80 bg-bg-elevated/78 px-1.5 shadow-[var(--shadow-sm)] backdrop-blur-xl"
      >
        {PRIMARY_DOCK_IDS.map((id) => {
          const def = dock.defs.find((d) => d.id === id)
          const fallback = PRIMARY_FALLBACK_META[id]
          const Icon = def ? pluginIcon(def.icon) : fallback.Icon
          const label = def?.labelKey
            ? t(def.labelKey)
            : def?.title ?? t(fallback.labelKey)
          const badge = def?.badges?.() ?? null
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
                  className="pointer-events-none absolute inset-0 rounded-lg border border-accent/28 bg-accent/12 shadow-[inset_0_1px_0_rgba(255,255,255,0.08)]"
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
                'relative flex h-7 shrink-0 cursor-pointer items-center gap-1 rounded-lg px-2 text-[11px] font-medium transition-spring focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/45 active:scale-95',
                bentoOpen || isSecondaryActive
                  ? 'border border-accent/30 bg-accent/14 text-accent'
                  : 'text-text-secondary hover:bg-bg-tertiary/70 hover:text-text-primary',
              )}
            >
              <LayoutGrid className="size-3.5 shrink-0" />
              <span className="hidden min-[240px]:inline">{t('session.dockToolbox')}</span>
            </button>
          </PopoverTrigger>

          <PopoverContent
            data-testid="bento-launcher-popover"
            side="top"
            align="start"
            sideOffset={10}
            className="w-[276px] rounded-2xl border border-border-strong/80 bg-bg-elevated/96 p-3 shadow-[var(--shadow-elevated)] backdrop-blur-2xl"
          >
            <div className="mb-2.5 flex items-center justify-between px-0.5">
              <div>
                <div className="text-xs font-semibold tracking-tight text-text-primary">
                  {t('session.bentoTitle')}
                </div>
                <div className="text-[10.5px] text-text-muted">
                  {t('session.bentoSubtitle')}
                </div>
              </div>
              <span className="rounded-full border border-accent/25 bg-accent/10 px-1.5 py-0.5 font-mono text-[9.5px] font-medium text-accent">
                BENTO
              </span>
            </div>

            <div className="grid grid-cols-2 gap-2">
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
                      'group flex cursor-pointer flex-col items-start gap-2 rounded-xl border p-2.5 text-left transition-spring hover:-translate-y-0.5 active:scale-[0.98] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/45',
                      isTileActive
                        ? 'border-accent/45 bg-accent/10 shadow-[var(--shadow-sm)]'
                        : 'border-border-subtle/85 bg-bg-secondary/65 hover:border-border-strong hover:bg-bg-tertiary/75 hover:shadow-[var(--shadow-sm)]',
                    )}
                  >
                    <div className="flex w-full items-center justify-between gap-1">
                      <span
                        className="flex size-7 items-center justify-center rounded-lg border transition-transform duration-150 group-hover:scale-105"
                        style={{
                          background: `color-mix(in srgb, ${tile.tint} 14%, transparent)`,
                          borderColor: `color-mix(in srgb, ${tile.tint} 28%, transparent)`,
                          color: tile.tint,
                        }}
                      >
                        <TileIcon className="size-3.5" />
                      </span>
                      {tile.badge ? (
                        <span
                          className="max-w-[48px] truncate rounded-full px-1.5 py-0.5 text-[9px] font-semibold tabular-nums"
                          style={{
                            background: `color-mix(in srgb, ${tile.badge.color} 20%, transparent)`,
                            color: tile.badge.color,
                          }}
                        >
                          {tile.badge.text}
                        </span>
                      ) : tile.shortcut ? (
                        <kbd className="rounded border border-border bg-bg-primary/80 px-1 py-0.5 font-mono text-[9px] text-text-muted">
                          {tile.shortcut}
                        </kbd>
                      ) : null}
                    </div>
                    <span className="w-full truncate text-xs font-medium text-text-primary">
                      {tile.title}
                    </span>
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
