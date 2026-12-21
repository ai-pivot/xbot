/**
 * SettingsSearch — 设置 → 联网搜索（WebSearch v2）。
 *
 * 开箱即用（零 API Key）：默认 `auto` 自动路由 Exa Free MCP → Bing HTML → DDG Lite，
 * 并按查询主题自动叠加 GitHub / StackOverflow / arXiv 垂直源；配置 SearXNG 或
 * Exa / Brave / Serper / Bocha / Tavily Key 后自动优先接管，下一轮搜索立即生效。
 *
 * 安全契约：`get_settings` 对敏感 Key 仅返回掩码占位符（`***`）。留空不覆盖，
 * 「清除」写空串回退到 config.json 全局默认值（如有）。
 */
import { useCallback, useEffect, useState } from 'react'

import {
  getSettings,
  setSetting,
  testWebSearch,
  type WebSearchTestResponse,
} from '@/components/agent/api'
import { useWSConnection } from '@/hooks/useWSConnection'
import { useI18n } from '@/providers/i18n'

import { SettingsSection } from './SettingsSection'

const SETTINGS_NAMESPACE = 'cli'

export type SearchProviderID =
  | 'auto'
  | 'searxng'
  | 'exa'
  | 'bing'
  | 'ddg'
  | 'bocha'
  | 'brave'
  | 'serper'
  | 'tavily'

interface ProviderMeta {
  id: SearchProviderID
  label: string
  tag: 'free' | 'selfhost' | 'key'
  settingKey?: string
  isSecret?: boolean
  placeholder?: string
  docsUrl?: string
}

const PROVIDERS: ProviderMeta[] = [
  { id: 'auto', label: 'Auto', tag: 'free' },
  {
    id: 'searxng',
    label: 'SearXNG',
    tag: 'selfhost',
    settingKey: 'searxng_url',
    isSecret: false,
    placeholder: 'http://127.0.0.1:8888',
    docsUrl: 'https://docs.searxng.org/',
  },
  {
    id: 'exa',
    label: 'Exa',
    tag: 'free',
    settingKey: 'exa_api_key',
    isSecret: true,
    placeholder: 'exa-... (optional)',
    docsUrl: 'https://dashboard.exa.ai/api-keys',
  },
  { id: 'bing', label: 'Bing', tag: 'free' },
  { id: 'ddg', label: 'DuckDuckGo', tag: 'free' },
  {
    id: 'bocha',
    label: 'Bocha',
    tag: 'key',
    settingKey: 'bocha_api_key',
    isSecret: true,
    placeholder: 'sk-...',
    docsUrl: 'https://open.bochaai.com/',
  },
  {
    id: 'brave',
    label: 'Brave',
    tag: 'key',
    settingKey: 'brave_api_key',
    isSecret: true,
    placeholder: 'BSA...',
    docsUrl: 'https://brave.com/search/api/',
  },
  {
    id: 'serper',
    label: 'Serper',
    tag: 'key',
    settingKey: 'serper_api_key',
    isSecret: true,
    placeholder: 'serper key...',
    docsUrl: 'https://serper.dev/',
  },
  {
    id: 'tavily',
    label: 'Tavily',
    tag: 'key',
    settingKey: 'tavily_api_key',
    isSecret: true,
    placeholder: 'tvly-...',
    docsUrl: 'https://app.tavily.com/home',
  },
]

const CREDENTIAL_PROVIDERS = PROVIDERS.filter((p) => Boolean(p.settingKey))

function normalizeProvider(raw?: string): SearchProviderID {
  const v = (raw ?? '').trim().toLowerCase()
  const hit = PROVIDERS.find((p) => p.id === v)
  return hit ? hit.id : 'auto'
}

export function SettingsSearch() {
  const { t } = useI18n()
  const conn = useWSConnection()

  const [loaded, setLoaded] = useState(false)
  const [provider, setProvider] = useState<SearchProviderID>('auto')
  const [settings, setSettings] = useState<Record<string, string>>({})
  const [drafts, setDrafts] = useState<Record<string, string>>({})
  const [busyKey, setBusyKey] = useState<string | null>(null)
  const [flash, setFlash] = useState<string | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [showAdvancedKeys, setShowAdvancedKeys] = useState(false)

  // Live probe state
  const [testQuery, setTestQuery] = useState('Go 1.24 release notes')
  const [testing, setTesting] = useState(false)
  const [testResult, setTestResult] = useState<WebSearchTestResponse | null>(null)
  const [testError, setTestError] = useState<string | null>(null)

  const load = useCallback(async () => {
    try {
      const data = await getSettings(conn, SETTINGS_NAMESPACE)
      setSettings(data)
      setProvider(normalizeProvider(data.search_provider))
      // Pre-fill non-secret URL field if present
      if (data.searxng_url) {
        setDrafts((prev) => ({ ...prev, searxng_url: data.searxng_url }))
      }
      setError(null)
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setLoaded(true)
    }
  }, [conn])

  useEffect(() => {
    if (!conn.connected) return
    void load()
  }, [conn.connected, load])

  const selectProvider = useCallback(
    async (next: SearchProviderID) => {
      setProvider(next)
      setBusyKey('search_provider')
      setFlash(null)
      setError(null)
      try {
        await setSetting(conn, SETTINGS_NAMESPACE, 'search_provider', next)
        setFlash(t('settings.search.saved'))
      } catch (err) {
        setError(err instanceof Error ? err.message : String(err))
      } finally {
        setBusyKey(null)
      }
    },
    [conn, t],
  )

  const saveField = useCallback(
    async (settingKey: string, isSecret: boolean) => {
      const value = (drafts[settingKey] ?? '').trim()
      if (!value) return
      setBusyKey(settingKey)
      setFlash(null)
      setError(null)
      try {
        await setSetting(conn, SETTINGS_NAMESPACE, settingKey, value)
        if (isSecret) {
          setDrafts((prev) => ({ ...prev, [settingKey]: '' }))
        }
        await load()
        setFlash(t('settings.search.saved'))
      } catch (err) {
        setError(err instanceof Error ? err.message : String(err))
      } finally {
        setBusyKey(null)
      }
    },
    [conn, drafts, load, t],
  )

  const clearField = useCallback(
    async (settingKey: string) => {
      setBusyKey(settingKey)
      setFlash(null)
      setError(null)
      try {
        await setSetting(conn, SETTINGS_NAMESPACE, settingKey, '')
        setDrafts((prev) => ({ ...prev, [settingKey]: '' }))
        await load()
        setFlash(t('settings.search.cleared'))
      } catch (err) {
        setError(err instanceof Error ? err.message : String(err))
      } finally {
        setBusyKey(null)
      }
    },
    [conn, load, t],
  )

  const runTest = useCallback(async () => {
    setTesting(true)
    setTestError(null)
    setTestResult(null)
    try {
      const res = await testWebSearch(conn, {
        query: testQuery.trim() || 'Go 1.24 release notes',
        provider,
        searxng_url: provider === 'searxng' ? (drafts.searxng_url ?? '').trim() : undefined,
      })
      setTestResult(res)
    } catch (err) {
      setTestError(err instanceof Error ? err.message : String(err))
    } finally {
      setTesting(false)
    }
  }, [conn, drafts.searxng_url, provider, testQuery])

  const configuredExtras = CREDENTIAL_PROVIDERS.filter((p) => p.settingKey && Boolean(settings[p.settingKey]))
  const activeMeta = PROVIDERS.find((p) => p.id === provider) ?? PROVIDERS[0]
  const visibleCredentials =
    provider === 'auto'
      ? showAdvancedKeys
        ? CREDENTIAL_PROVIDERS
        : []
      : activeMeta.settingKey
        ? [activeMeta]
        : []

  const disabled = !loaded || busyKey !== null

  return (
    <div className="flex flex-col gap-4 p-5" data-testid="search-settings">
      <SettingsSection title={t('settings.search.title')} description={t('settings.search.description')}>
        {/* Zero-key ready status bar */}
        <div className="flex items-center justify-between gap-3 rounded-lg border border-border bg-bg-secondary/60 px-3 py-2.5">
          <div className="min-w-0 flex-1">
            <p className="text-sm font-medium text-text-primary">{t('settings.search.modeLabel')}</p>
            <p className="mt-0.5 text-xs text-text-muted">
              {provider === 'auto'
                ? configuredExtras.length > 0
                  ? `${configuredExtras.map((p) => p.label).join(' · ')} → Exa Free → Bing → DDG`
                  : t('settings.search.autoZeroKeyDesc')
                : `${activeMeta.label} → Exa Free → Bing → DDG`}
            </p>
          </div>
          <span
            data-testid="search-ready-status"
            data-ready="true"
            className="shrink-0 rounded-full bg-emerald-500/12 px-2.5 py-0.5 text-[11px] font-medium text-emerald-500"
          >
            {t('settings.search.statusReady')}
          </span>
        </div>

        {/* Provider selector pills */}
        <div className="flex flex-wrap gap-1.5" role="radiogroup" aria-label={t('settings.search.modeLabel')}>
          {PROVIDERS.map((p) => {
            const selected = provider === p.id
            const hasCred = Boolean(p.settingKey && settings[p.settingKey])
            return (
              <button
                key={p.id}
                type="button"
                role="radio"
                aria-checked={selected}
                disabled={disabled}
                data-testid={`search-provider-${p.id}`}
                onClick={() => void selectProvider(p.id)}
                className={
                  selected
                    ? 'inline-flex items-center gap-1.5 rounded-lg border border-accent bg-accent/12 px-2.5 py-1.5 text-xs font-medium text-accent transition-colors'
                    : 'inline-flex items-center gap-1.5 rounded-lg border border-border bg-bg-secondary px-2.5 py-1.5 text-xs text-text-secondary transition-colors hover:bg-bg-tertiary hover:text-text-primary disabled:opacity-50'
                }
              >
                <span>{p.label}</span>
                {p.tag === 'free' && p.id !== 'auto' ? (
                  <span className="rounded bg-emerald-500/12 px-1 text-[10px] text-emerald-500">0-Key</span>
                ) : null}
                {hasCred ? (
                  <span className="h-1.5 w-1.5 rounded-full bg-emerald-500" aria-label={t('settings.search.statusConfigured')} />
                ) : null}
              </button>
            )
          })}
        </div>

        {/* Optional upgrade keys toggle when in auto mode */}
        {provider === 'auto' ? (
          <button
            type="button"
            data-testid="search-toggle-advanced"
            onClick={() => setShowAdvancedKeys((v) => !v)}
            className="w-fit text-xs text-accent hover:underline"
          >
            {showAdvancedKeys
              ? t('settings.search.hideOptionalKeys')
              : `${t('settings.search.showOptionalKeys')}${configuredExtras.length > 0 ? ` (${configuredExtras.length})` : ''}`}
          </button>
        ) : null}

        {/* Zero-key notice for pure keyless selections */}
        {provider !== 'auto' && !activeMeta.settingKey ? (
          <p className="text-xs text-text-muted">{t('settings.search.noKeyNeeded')}</p>
        ) : null}

        {/* Credential / URL editors */}
        {visibleCredentials.length > 0 ? (
          <div className="flex flex-col gap-3">
            {visibleCredentials.map((p) => {
              const keyName = p.settingKey!
              const isSecret = Boolean(p.isSecret)
              const configured = Boolean(settings[keyName])
              const draft = drafts[keyName] ?? ''
              return (
                <form
                  key={keyName}
                  className="flex flex-col gap-1.5 rounded-lg border border-border bg-bg-secondary/40 p-3"
                  onSubmit={(e) => {
                    e.preventDefault()
                    void saveField(keyName, isSecret)
                  }}
                >
                  <div className="flex items-center justify-between gap-2">
                    <div className="flex items-center gap-2">
                      <span className="text-xs font-medium text-text-primary">{p.label}</span>
                      {p.docsUrl ? (
                        <a
                          href={p.docsUrl}
                          target="_blank"
                          rel="noreferrer"
                          className="text-[11px] text-accent hover:underline"
                        >
                          Docs →
                        </a>
                      ) : null}
                    </div>
                    <span
                      data-testid={`search-status-${keyName}`}
                      data-configured={configured ? 'true' : 'false'}
                      className={
                        configured
                          ? 'rounded-full bg-emerald-500/12 px-2 py-0.5 text-[10px] font-medium text-emerald-500'
                          : 'rounded-full bg-bg-tertiary px-2 py-0.5 text-[10px] font-medium text-text-muted'
                      }
                    >
                      {configured ? t('settings.search.statusConfigured') : t('settings.search.statusOptional')}
                    </span>
                  </div>

                  <div className="flex items-center gap-2">
                    <input
                      type={isSecret ? 'password' : 'url'}
                      autoComplete="off"
                      spellCheck={false}
                      value={draft}
                      disabled={disabled}
                      onChange={(e) => {
                        const v = e.target.value
                        setDrafts((prev) => ({ ...prev, [keyName]: v }))
                        setFlash(null)
                      }}
                      placeholder={configured && isSecret ? t('settings.search.keepHint') : p.placeholder}
                      aria-label={`${p.label} ${isSecret ? 'API Key' : 'URL'}`}
                      data-testid={`search-input-${keyName}`}
                      className="min-w-0 flex-1 rounded-lg border border-border bg-bg-secondary px-2.5 py-1.5 font-mono text-xs text-text-primary placeholder:text-text-muted focus:border-accent focus:outline-none disabled:opacity-50"
                    />
                    {configured ? (
                      <button
                        type="button"
                        onClick={() => void clearField(keyName)}
                        disabled={disabled}
                        data-testid={`search-clear-${keyName}`}
                        className="rounded-lg border border-border px-2.5 py-1.5 text-xs text-text-muted transition-colors hover:bg-bg-tertiary hover:text-text-primary disabled:opacity-40"
                      >
                        {t('settings.search.clear')}
                      </button>
                    ) : null}
                    <button
                      type="submit"
                      disabled={disabled || draft.trim() === ''}
                      data-testid={`search-save-${keyName}`}
                      className="rounded-lg bg-accent px-3 py-1.5 text-xs font-medium text-white transition-colors hover:bg-accent/85 disabled:cursor-not-allowed disabled:opacity-40"
                    >
                      {busyKey === keyName ? t('settings.search.saving') : t('settings.search.save')}
                    </button>
                  </div>
                </form>
              )
            })}
          </div>
        ) : null}

        {flash ? (
          <p role="status" data-testid="search-settings-flash" className="text-xs text-emerald-500">
            {flash}
          </p>
        ) : null}
        {error ? (
          <p role="alert" className="text-xs text-red-500">
            {error}
          </p>
        ) : null}

        {/* Live connectivity test */}
        <div className="mt-1 flex flex-col gap-2 border-t border-border pt-3">
          <p className="text-xs font-medium text-text-primary">{t('settings.search.testTitle')}</p>
          <div className="flex items-center gap-2">
            <input
              type="text"
              value={testQuery}
              disabled={testing}
              onChange={(e) => setTestQuery(e.target.value)}
              placeholder={t('settings.search.testPlaceholder')}
              data-testid="search-test-input"
              className="min-w-0 flex-1 rounded-lg border border-border bg-bg-secondary px-2.5 py-1.5 text-xs text-text-primary placeholder:text-text-muted focus:border-accent focus:outline-none disabled:opacity-50"
            />
            <button
              type="button"
              disabled={!loaded || testing}
              data-testid="search-test-run"
              onClick={() => void runTest()}
              className="shrink-0 rounded-lg border border-border bg-bg-secondary px-3 py-1.5 text-xs font-medium text-text-primary transition-colors hover:bg-bg-tertiary disabled:opacity-40"
            >
              {testing ? t('settings.search.testing') : t('settings.search.testButton')}
            </button>
          </div>

          {testError ? (
            <p role="alert" data-testid="search-test-error" className="text-xs text-red-500">
              {testError}
            </p>
          ) : null}

          {testResult ? (
            <div
              data-testid="search-test-result"
              className="flex flex-col gap-1.5 rounded-lg border border-border bg-bg-secondary/50 p-2.5 text-xs"
            >
              <div className="flex items-center justify-between text-[11px] text-text-muted">
                <span>
                  {t('settings.search.testEngines')}:{' '}
                  <strong className="font-mono text-text-primary">
                    {testResult.providers_used.join(', ') || 'none'}
                  </strong>
                </span>
                <span className="font-mono">{testResult.elapsed_ms} ms</span>
              </div>
              {testResult.hits.slice(0, 3).map((hit, idx) => (
                <a
                  key={`${hit.url}-${idx}`}
                  href={hit.url}
                  target="_blank"
                  rel="noreferrer"
                  className="block truncate text-accent hover:underline"
                >
                  {idx + 1}. {hit.title}
                </a>
              ))}
            </div>
          ) : null}
        </div>
      </SettingsSection>
    </div>
  )
}
