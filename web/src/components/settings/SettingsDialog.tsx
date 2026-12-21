/**
 * SettingsDialog — global settings panel container (Spec 7 §3.2).
 *
 * A centered dialog with category navigation and a scrollable content area.
 * The dialog is controlled (open / onOpenChange) so the launcher owns visibility.
 * The LLM panel mounts its hook
 * lazily (only when selected) so a disconnected server doesn't fire RPCs on
 * every panel open. The Account panel shows current username + logout button.
 */
import { useEffect, useMemo, useState } from 'react'
import { useNavigate } from 'react-router-dom'
import { Loader2, LogOut, Search } from 'lucide-react'

import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Button } from '@/components/ui/button'
import { useI18n } from '@/providers/i18n'
import { useAuth } from '@/hooks/useAuth'
import { useIsMobile } from '@/hooks/useIsMobile'
import { cn } from '@/lib/utils'

import { SettingsAppearance } from './SettingsAppearance'
import { SettingsInteraction } from './SettingsInteraction'
import { SettingsSessionShortcuts } from './SettingsSessionShortcuts'
import { SettingsGeneral } from './SettingsGeneral'
import { SettingsAgent } from './SettingsAgent'
import { SettingsChannels } from './SettingsChannels'
import { SettingsNotifications } from './SettingsNotifications'
import { SettingsStorage } from './SettingsStorage'
import { SettingsLLM } from './SettingsLLM'
import { SettingsWebUsers } from './SettingsWebUsers'
import { SettingsSection } from './SettingsSection'
import { SettingsAbout } from './SettingsAbout'
import { SettingsDeveloper } from './SettingsDeveloper'
import { SettingsLayout } from './SettingsLayout'
import { SettingsPlugins } from './SettingsPlugins'
import { SettingsTools } from './SettingsTools'
import { SettingsSearch } from './SettingsSearch'
import { useLLMSettings } from '@/hooks/useLLMSettings'

type Category = 'appearance' | 'interaction' | 'shortcuts' | 'language' | 'agent' | 'tools' | 'search' | 'llm' | 'channels' | 'notifications' | 'storage' | 'account' | 'webusers' | 'developer' | 'layout' | 'plugins' | 'about'

/** 设置分类（供命令路由 `xbot://settings.open?section=llm` 使用）。 */
export type SettingsCategory = Category

interface SettingsDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  /** 打开时直接激活的分类（命令路由 / 引导卡直达）。 */
  initialSection?: SettingsCategory
}

/**
 * LLM panel with its own hook instance. Kept as a child (mounted only when the
 * LLM category is active) so RPCs fire on demand, not on every panel open.
 */
function SettingsLLMPanel() {
  const settings = useLLMSettings()
  return <SettingsLLM settings={settings} />
}

/**
 * Account panel — shows current username + logout button. After logout,
 * navigates to /login (AuthGuard will redirect if needed).
 */
function SettingsAccountPanel({ onLoggedOut }: { onLoggedOut: () => void }) {
  const { t } = useI18n()
  const { user, logout } = useAuth()
  const [loggingOut, setLoggingOut] = useState(false)

  const handleLogout = async () => {
    setLoggingOut(true)
    try {
      await logout()
    } catch {
      // ignore — logout() navigates to /login regardless
    }
    onLoggedOut()
  }

  return (
    <div className="flex flex-col gap-2.5 p-4">
      <SettingsSection title={t('settings.nav.account')} description={t('auth.currentUser')}>
        <div className="flex flex-col gap-2.5">
          <p className="text-sm text-text-primary">
            {user?.username || '—'}
          </p>
          <Button
            variant="outline"
            size="sm"
            onClick={handleLogout}
            disabled={loggingOut}
            className="w-fit gap-2 border-border bg-bg-tertiary hover:bg-bg-hover"
          >
            {loggingOut ? <Loader2 className="size-4 animate-spin" /> : <LogOut className="size-4" />}
            {t('auth.logout')}
          </Button>
        </div>
      </SettingsSection>
    </div>
  )
}

export function SettingsDialog({ open, onOpenChange, initialSection }: SettingsDialogProps) {
  const { t } = useI18n()
  const navigate = useNavigate()
  const isMobile = useIsMobile()
  const [selected, setSelected] = useState<Category>('appearance')
  const [filter, setFilter] = useState('')
  const active = isMobile && selected === 'shortcuts' ? 'interaction' : selected

  // 命令路由 / 引导卡直达：打开时切到指定分类。
  useEffect(() => {
    if (open && initialSection) setSelected(initialSection)
    if (!open) setFilter('')
  }, [open, initialSection])

  const sections: { title: string; items: { key: Category; labelKey: string }[] }[] = useMemo(
    () => [
      {
        title: 'Workspace',
        items: [
          { key: 'appearance', labelKey: 'nav.appearance' },
          { key: 'layout', labelKey: 'nav.layout' },
          { key: 'interaction', labelKey: 'nav.interaction' },
          { key: 'shortcuts', labelKey: 'nav.shortcuts' },
          { key: 'language', labelKey: 'nav.language' },
        ],
      },
      {
        title: 'AI & Capabilities',
        items: [
          { key: 'llm', labelKey: 'nav.llm' },
          { key: 'agent', labelKey: 'nav.agent' },
          { key: 'tools', labelKey: 'nav.tools' },
          { key: 'search', labelKey: 'nav.search' },
          { key: 'plugins', labelKey: 'nav.plugins' },
        ],
      },
      {
        title: 'Channels & Alerts',
        items: [
          { key: 'channels', labelKey: 'nav.channels' },
          { key: 'notifications', labelKey: 'nav.notifications' },
        ],
      },
      {
        title: 'System',
        items: [
          { key: 'storage', labelKey: 'nav.storage' },
          { key: 'account', labelKey: 'nav.account' },
          { key: 'webusers', labelKey: 'nav.webUsers' },
          { key: 'developer', labelKey: 'nav.developer' },
          { key: 'about', labelKey: 'nav.about' },
        ],
      },
    ],
    [],
  )

  const filteredSections = useMemo(() => {
    const q = filter.trim().toLowerCase()
    return sections
      .map((sec) => ({
        title: sec.title,
        items: sec.items.filter(({ key, labelKey }) => {
          if (isMobile && key === 'shortcuts') return false
          if (!q) return true
          const label = t(`settings.${labelKey}`).toLowerCase()
          return label.includes(q) || key.includes(q) || sec.title.toLowerCase().includes(q)
        }),
      }))
      .filter((sec) => sec.items.length > 0)
  }, [filter, isMobile, sections, t])

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        showCloseButton
        onEscapeKeyDown={event => {
          // Radix sees Escape in capture before the shortcut editor or LLM sub-view can cancel/back.
          if (event.target instanceof Element && event.target.closest('[data-shortcut-editing="true"]')) event.preventDefault()
          if (document.querySelector('[data-llm-subview="true"]')) event.preventDefault()
        }}
        // 居中弹窗：w-[min(92vw,56rem)]（92vw 视口宽 ≤ 56rem/896px）。
        // 全部 tab 统一宽度（切换 tab 零宽度跳变）；LLM 控制台重内容面板
        // 需 ≥576px 内容区。rounded-2xl 柔和圆角 + bg-bg-elevated 高阶浮层阴影。
        // max-h 80vh 视口适配（小屏竖滚）。
        className="flex h-[74vh] max-h-[82vh] w-[min(92vw,56rem)] max-w-full flex-col gap-0 overflow-hidden rounded-2xl border border-border bg-bg-elevated p-0 shadow-[var(--shadow-elevated)] sm:max-w-[56rem]"
      >
        <DialogHeader className="border-b border-border-subtle bg-bg-secondary/50 px-5 py-4">
          <DialogTitle className="text-base font-semibold tracking-tight">{t('settings.title')}</DialogTitle>
          <DialogDescription className="sr-only">{t('settings.title')}</DialogDescription>
        </DialogHeader>

        <div className="flex min-h-0 flex-1 flex-col sm:flex-row">
          {/* Left nav — 手机（<sm）：顶部横向滚动 tab 条（w-40 侧栏会占掉 40% 屏宽，
              375px 视口下内容区仅剩 220px，LLM 控制台 header 等重内容溢出屏幕）；
              桌面（≥sm）：竖直侧栏不变 */}
          <nav className="flex w-full shrink-0 flex-row gap-1 overflow-x-auto border-b border-border-subtle bg-bg-secondary/60 p-2 sm:min-h-0 sm:w-44 sm:flex-col sm:gap-1 sm:shrink sm:overflow-y-auto sm:border-r sm:border-b-0">
            <div className="relative hidden pb-1 sm:block">
              <Search className="pointer-events-none absolute left-2.5 top-2 size-3 text-text-muted" />
              <input
                type="search"
                value={filter}
                onChange={(e) => setFilter(e.target.value)}
                placeholder="筛选设置…"
                aria-label="Filter settings"
                className="h-7 w-full rounded-lg border border-border/80 bg-bg-primary/80 pl-7 pr-2 text-xs text-text-primary placeholder:text-text-muted focus:border-accent focus:outline-none"
              />
            </div>
            {filteredSections.map((sec) => (
              <div key={sec.title} className="flex shrink-0 flex-row gap-1 sm:flex-col sm:gap-0.5">
                <div className="hidden px-2.5 pt-2 pb-0.5 text-[10px] font-semibold tracking-wider text-text-muted/80 uppercase sm:block">
                  {sec.title}
                </div>
                {sec.items.map(({ key, labelKey }) => (
                  <button
                    key={key}
                    type="button"
                    aria-current={active === key}
                    onClick={() => setSelected(key)}
                    className={cn(
                      'shrink-0 whitespace-nowrap rounded-xl px-3 py-1.5 text-left text-[13px] transition-all sm:whitespace-normal',
                      active === key
                        ? 'bg-accent/14 font-medium text-accent shadow-[inset_0_0_0_1px_color-mix(in_srgb,var(--accent)_22%,transparent)]'
                        : 'text-text-muted hover:bg-bg-tertiary/70 hover:text-text-primary',
                    )}
                  >
                    {t(`settings.${labelKey}`)}
                  </button>
                ))}
              </div>
            ))}
          </nav>

          {/* Right content — min-h-0 + overflow-x-hidden：保证移动端 flex-col 下子面板
              （如 SettingsLLM 的 h-full 粘性头尾布局）准确贴合剩余高度，无裁切无横向溢出 */}
          <div className="min-h-0 min-w-0 flex-1 overflow-y-auto overflow-x-hidden">
            {active === 'appearance' ? <SettingsAppearance /> : null}
            {active === 'interaction' ? <SettingsInteraction /> : null}
            {active === 'shortcuts' ? <div className="p-4"><SettingsSessionShortcuts /></div> : null}
            {active === 'language' ? <SettingsGeneral /> : null}
            {active === 'agent' ? <SettingsAgent /> : null}
            {active === 'tools' ? <SettingsTools /> : null}
            {active === 'search' ? <SettingsSearch /> : null}
            {active === 'llm' ? <SettingsLLMPanel /> : null}
            {active === 'channels' ? <SettingsChannels /> : null}
            {active === 'notifications' ? <SettingsNotifications /> : null}
            {active === 'storage' ? <SettingsStorage /> : null}
            {active === 'account' ? (
              <SettingsAccountPanel onLoggedOut={() => navigate('/login', { replace: true })} />
            ) : null}
            {active === 'webusers' ? <SettingsWebUsers /> : null}
            {active === 'developer' ? <SettingsDeveloper /> : null}
            {active === 'layout' ? <SettingsLayout /> : null}
            {active === 'plugins' ? <SettingsPlugins /> : null}
            {active === 'about' ? <SettingsAbout autoCheckUpdate={initialSection === 'about'} /> : null}
          </div>
        </div>
      </DialogContent>
    </Dialog>
  )
}
