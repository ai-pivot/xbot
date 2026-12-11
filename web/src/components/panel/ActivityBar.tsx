/**
 * ActivityBar —— 最左边缘的垂直图标列（VSCode Activity Bar 模型）。
 *
 * 交互（取代旧的下角 chip rail）：
 *  - 点击图标 → 左侧栏内容切换为该面板（独占：目标展开、其他折叠）→ 全高显示。
 *  - 当前独占的面板图标高亮 + 左边缘竖条指示（VSCode 同款反馈）。
 *  - 左侧栏折叠时点击 → 先展开左栏（onActivate 回调）。
 *
 * 旧模型的问题（用户三次否定）：图标长在侧栏底部，点击在同一区域展开 →
 * 用户看到"位置没变，只是内容换了"（"点击就回到侧边栏"）；或弹出 340×440
 * 小浮层（空间局促、遮挡、看着难受）。图标列独立在最左边缘后，点击的反馈
 * 明确落在它右边的栏上。
 */
import { useMemo, type ReactNode } from 'react'

import { usePanelDock } from './PanelLayout'
import { AntigravityGlyph } from '@/components/brand/AntigravityGlyph'
import { pluginIcon } from '@/plugin-runtime/pluginIcons'
import { useI18n } from '@/providers/i18n'

interface ActivityBarProps {
  /** 左侧栏是否收起（收起时点击图标 → 展开并显示该面板）。 */
  collapsed?: boolean
  /** 展开/收起左侧栏（点击已激活的图标时收起整栏）。 */
  onToggleCollapse?: () => void
}

export function ActivityBar({ collapsed, onToggleCollapse }: ActivityBarProps): ReactNode {
  const { t } = useI18n()
  const dock = usePanelDock()
  const { defs, entryOf } = dock

  // 图标来源：side / chip zone 的全部面板（会话 + 工具），按 defs 注册序。
  const items = useMemo(() => {
    const out: Array<{ id: string; title: string; icon: string; badge: { text: string; color: string } | null }> = []
    for (const def of defs) {
      // ⛔ 纯徽章面板（badgeRender + 声明 top/bottom）**永不出现在 ActivityBar**
      // —— 它没有面板主体（render 返回 null），点开是空白。2026-09-20 用户报
      // "runner 选择栏跑到侧边栏"：拖拽/钉选曾把它的 zone 改成 side ⇒ 这里保底。
      const declaredZone = def.location?.zone
      if (def.badgeRender != null && (declaredZone === 'top' || declaredZone === 'bottom')) continue
      const zone = entryOf(def.id).loc.zone
      if (zone !== 'side' && zone !== 'chip') continue
      out.push({
        id: def.id,
        title: def.labelKey ? t(def.labelKey) : def.title,
        icon: def.icon,
        badge: def.badges?.() ?? null,
      })
    }
    return out
  }, [defs, entryOf, t])

  // 当前"独占左栏"的面板 = 唯一展开的 side 面板（focusPanel 的产物）。
  // 侧栏收起时不高亮任何图标——面板虽展开但不可见，高亮会造成"图标激活但
  // 侧栏是空的"错觉（用户报"布局有问题"）。
  const sideIds = dock.zoneIds('side')
  const expandedSideIds = sideIds.filter((pid) => !dock.entryOf(pid).collapsed)
  const soloId = collapsed ? null : expandedSideIds.length === 1 ? expandedSideIds[0] : null

  return (
    <nav
      data-testid="activity-bar"
      aria-label={t('layout.activityBar')}
      className="flex h-full w-12 shrink-0 flex-col items-center gap-1 overflow-y-auto border-r py-2 backdrop-blur-md [scrollbar-width:none] [&::-webkit-scrollbar]:hidden"
      style={{ borderColor: 'var(--border-subtle)', background: 'var(--surface-glass)' }}
    >
      <div
        aria-hidden="true"
        className="mb-1 flex size-8 shrink-0 items-center justify-center rounded-xl border border-border-subtle bg-bg-tertiary/45 shadow-[var(--shadow-sm)]"
        style={{ boxShadow: 'inset 0 1px 0 rgba(255, 255, 255, 0.06), var(--shadow-sm)' }}
      >
        <AntigravityGlyph size="sm" animated={false} />
      </div>
      <div aria-hidden="true" className="mb-1 h-px w-5 shrink-0 bg-border-subtle" />
      {items.map((it) => {
        const Icon = pluginIcon(it.icon)
        const isActive = soloId === it.id
        return (
          <button
            key={it.id}
            type="button"
            data-activity-item={it.id}
            title={it.title}
            aria-label={it.title}
            aria-pressed={isActive}
            onClick={() => {
              // 侧栏收起 → 展开 + 显示该面板。
              if (collapsed) {
                onToggleCollapse?.()
                dock.focusPanel(it.id)
                return
              }
              // 点击【已激活】的图标 → 收起整个侧栏（VSCode 行为）。绝不能只折叠
              // 面板自己——那会留下 329px 的空白侧栏（用户报"布局有问题"）。
              if (isActive) {
                onToggleCollapse?.()
                return
              }
              dock.focusPanel(it.id)
            }}
            className="group relative flex size-9 shrink-0 items-center justify-center rounded-xl transition-spring hover:bg-bg-tertiary/75 active:scale-95 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-app-accent/50"
            style={
              isActive
                ? {
                    background: 'color-mix(in srgb, var(--accent) 14%, transparent)',
                    boxShadow: 'inset 0 1px 0 rgba(255, 255, 255, 0.08), inset 0 0 0 1px color-mix(in srgb, var(--accent) 28%, transparent), 0 0 14px -4px color-mix(in srgb, var(--accent) 45%, transparent)',
                  }
                : undefined
            }
          >
            {/* 激活指示条（精致 2.5px 圆角左侧指示条） */}
            {isActive ? (
              <span
                className="absolute -left-[6px] top-1/2 h-5 w-[2.5px] -translate-y-1/2 rounded-r-full"
                style={{
                  background: 'var(--accent)',
                  boxShadow: '0 0 8px 0 color-mix(in srgb, var(--accent) 65%, transparent)',
                }}
              />
            ) : null}
            <Icon
              className="size-[18px] transition-colors duration-150 group-hover:text-text-primary"
              style={{ color: isActive ? 'var(--accent)' : 'var(--text-secondary)' }}
            />
            {it.badge ? (
              <span
                className="absolute right-0.5 top-0.5 max-w-[28px] truncate rounded-full px-1 text-[8px] font-semibold leading-3"
                style={{
                  background: `color-mix(in srgb, ${it.badge.color} 22%, transparent)`,
                  color: it.badge.color,
                }}
              >
                {it.badge.text}
              </span>
            ) : null}
          </button>
        )
      })}
    </nav>
  )
}
