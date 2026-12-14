import { useMemo, useState } from 'react'
import { Blocks, ChevronRight } from 'lucide-react'

import { useOptionalPanelDock } from './PanelLayout'
import { listSecondaryPluginPanels, resolveSecondaryPanelIcon } from './pluginPanelCatalog'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { useI18n } from '@/providers/i18n'
import { cn } from '@/lib/utils'

export interface SidebarPluginsLauncherProps {
  /** Currently active plugin panel id inside RightContextDrawer (if any). */
  activePanelId?: string | null
  /** Open a registered plugin/tool panel inside the right context drawer. */
  onOpenPanel: (panelId: string) => void
}

/**
 * Minimalist footer popover trigger sitting beside Settings in the left sidebar.
 * Keeps rare-use plugin & tool panels completely out of the way at rest while
 * providing instant 1-click access to every registered plugin view (Git, Plugin
 * Manager, Marketplace, Skill Manager, Session Stats, Memory, Session Info, etc.).
 */
export function SidebarPluginsLauncher({
  activePanelId,
  onOpenPanel,
}: SidebarPluginsLauncherProps) {
  const { t } = useI18n()
  const dock = useOptionalPanelDock()
  const [open, setOpen] = useState(false)

  const panels = useMemo(
    () => listSecondaryPluginPanels(dock?.defs ?? []),
    [dock?.defs],
  )

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <button
          type="button"
          data-testid="sidebar-plugins-trigger"
          aria-label={t('drawer.plugins')}
          aria-expanded={open}
          title={t('drawer.pluginsSection')}
          className={cn(
            'flex cursor-pointer items-center gap-1.5 rounded-lg px-2 py-1 text-[12px] font-medium transition-colors active:scale-95',
            open || activePanelId
              ? 'bg-text-primary/[0.08] text-text-primary'
              : 'text-text-secondary hover:bg-text-primary/[0.06] hover:text-text-primary',
          )}
        >
          <Blocks className="size-3.5 text-text-muted" />
          <span>{t('drawer.plugins')}</span>
        </button>
      </PopoverTrigger>

      <PopoverContent
        data-testid="sidebar-plugins-popover"
        side="top"
        align="end"
        sideOffset={8}
        className="w-[232px] rounded-xl border border-border-subtle bg-bg-elevated p-1.5 shadow-[var(--shadow-elevated)]"
      >
        <div className="flex items-center justify-between px-2.5 pt-1 pb-1.5 text-[10.5px] font-medium text-text-muted">
          <span>{t('drawer.pluginsSection')}</span>
          {panels.length > 0 && (
            <span className="font-mono text-[10px] tabular-nums">{panels.length}</span>
          )}
        </div>

        {panels.length === 0 ? (
          <div className="px-2.5 py-3 text-center text-[11.5px] text-text-muted">
            {t('drawer.pluginsEmpty')}
          </div>
        ) : (
          <div className="flex max-h-[55vh] flex-col gap-0.5 overflow-y-auto">
            {panels.map((def) => {
              const Icon = resolveSecondaryPanelIcon(def)
              const label = def.labelKey ? t(def.labelKey) : def.title
              const badge = def.badges?.() ?? null
              const isActive = activePanelId === def.id
              return (
                <button
                  key={def.id}
                  type="button"
                  data-testid={`sidebar-plugin-item-${def.id}`}
                  onClick={() => {
                    onOpenPanel(def.id)
                    setOpen(false)
                  }}
                  className={cn(
                    'group flex w-full cursor-pointer items-center gap-2 rounded-lg px-2.5 py-1.5 text-left text-[12px] transition-colors',
                    isActive
                      ? 'bg-text-primary/[0.08] font-medium text-text-primary'
                      : 'text-text-secondary hover:bg-text-primary/[0.05] hover:text-text-primary',
                  )}
                >
                  <Icon className="size-3.5 shrink-0 text-text-muted group-hover:text-text-primary" />
                  <span className="min-w-0 flex-1 truncate">{label}</span>
                  {badge ? (
                    <span
                      className="shrink-0 rounded-full px-1.5 py-px font-mono text-[9.5px] font-semibold tabular-nums"
                      style={{
                        background: `color-mix(in srgb, ${badge.color} 18%, transparent)`,
                        color: badge.color,
                      }}
                    >
                      {badge.text}
                    </span>
                  ) : (
                    <ChevronRight className="size-3 shrink-0 text-text-muted/60 opacity-0 transition-opacity group-hover:opacity-100" />
                  )}
                </button>
              )
            })}
          </div>
        )}
      </PopoverContent>
    </Popover>
  )
}
