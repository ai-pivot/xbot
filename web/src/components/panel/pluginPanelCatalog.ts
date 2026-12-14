import { Brain, Info, ListChecks, type LucideIcon } from 'lucide-react'

import type { PanelDefinition } from '@/plugin-api'
import { pluginIcon } from '@/plugin-runtime/pluginIcons'

/** Primary built-in views already exposed via dedicated top-level UI. */
const PRIMARY_PANEL_IDS = new Set([
  'core.sessions',
  'core.files',
  'core.tasks',
  'core.terminal',
])

function isPureRailBadge(def: PanelDefinition): boolean {
  return Boolean(
    def.badgeRender &&
      (def.location?.zone === 'top' || def.location?.zone === 'bottom'),
  )
}

/**
 * Returns all secondary built-in panels (e.g. Memory, Session Info) and every
 * registered plugin panel (e.g. Git, Plugin Manager, Marketplace, Skill Manager,
 * Session Stats, third-party plugins) that should be launchable from the
 * Plugins popover and RightContextDrawer.
 *
 * Plugin panels (`source !== 'core'`) are listed first so installed extensions
 * are immediately visible, followed by secondary built-in tools.
 */
export function listSecondaryPluginPanels(defs: readonly PanelDefinition[]): PanelDefinition[] {
  const plugins: PanelDefinition[] = []
  const builtinSecondary: PanelDefinition[] = []
  for (const def of defs) {
    if (PRIMARY_PANEL_IDS.has(def.id) || isPureRailBadge(def)) continue
    if (def.source && def.source !== 'core') {
      plugins.push(def)
    } else {
      builtinSecondary.push(def)
    }
  }
  return [...plugins, ...builtinSecondary]
}

export function resolveSecondaryPanelIcon(def: PanelDefinition): LucideIcon {
  if (def.id === 'core.memory') return Brain
  if (def.id === 'core.tasks') return ListChecks
  if (def.id === 'core.info') return Info
  return pluginIcon(def.icon)
}
