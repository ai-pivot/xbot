/**
 * SettingsLLM — LLM 控制台（无嵌套弹窗版）。
 *
 * 交互架构（2026-12-11 彻底重构）：
 * - 废弃「SettingsDialog 内再弹 fixed 模态框 + ActionSheet」的多层遮罩模式，
 *   全部操作改为面板内单层视图导航（概览 → 订阅详情 / 订阅表单 / 模型配置 / Tier 选择器），
 *   顶部粘性返回栏 + 中间独立滚动区 + 底部粘性操作栏，彻底消除裁切与无法交互问题。
 * - 订阅卡片、模型行全部提供直接内联按钮（编辑 / 开关 / 配置 / 移除），消除 ActionSheet 二次跳转；
 *   添加模型与删除订阅确认均内联展开，零嵌套弹窗。
 * - Escape 键逐级返回上一视图，而非直接关闭整个设置弹窗。
 */
import { useEffect, useMemo, useState } from 'react'
import { toast } from 'sonner'
import { useWSConnection } from '@/hooks/useWSConnection'
import { useI18n } from '@/providers/i18n'
import type { useLLMSettings } from '@/hooks/useLLMSettings'
import type { Subscription } from '@/types/shared'
import {
  EditModelView,
  LlmField,
  LlmIcon,
  LlmSwitch,
  PresetChip,
  ProvBadge,
  StatusPill,
  SubFormView,
  SubViewShell,
  TierPickerView,
  fmtTokens,
  llmInputCls,
  providerMeta,
} from './llm-console'

type Settings = ReturnType<typeof useLLMSettings>
type LlmSub = Subscription
type TFn = (key: string, params?: Record<string, string | number>) => string

type LlmView =
  | { kind: 'overview' }
  | { kind: 'sub-detail'; subId: string }
  | { kind: 'sub-form'; editSub: LlmSub | null; returnToSubId: string | null }
  | { kind: 'model-edit'; subId: string; model: string }
  | { kind: 'tier-picker'; tier: 'vanguard' | 'balance' | 'swift' }

const THINK_OPTS: Array<[string, string]> = [
  ['auto', 'settings.thinking.auto'],
  ['think', 'settings.thinking.think'],
  ['think-max', 'settings.thinking.thinkMax'],
  ['disabled', 'settings.thinking.disabled'],
]

const TIER_META: Record<'vanguard' | 'balance' | 'swift', { label: string; icon: string; color: string }> = {
  vanguard: { label: 'settings.llmConsole.tierVanguard', icon: 'crown', color: '#a78bfa' },
  balance: { label: 'settings.llmConsole.tierBalance', icon: 'scale', color: '#3aa6dd' },
  swift: { label: 'settings.llmConsole.tierSwift', icon: 'gauge', color: '#34d399' },
}

const TIER_KEYS: Array<'vanguard' | 'balance' | 'swift'> = ['vanguard', 'balance', 'swift']

function exportSubscriptions(conn: ReturnType<typeof useWSConnection>, t: TFn) {
  conn.rpc('export_subscriptions', { ids: [] })
    .then((resp: unknown) => {
      const r = resp as { subs?: Array<Record<string, unknown>> }
      const subs = r?.subs ?? []
      if (subs.length === 0) {
        toast.info(t('settings.llmConsole.exportEmpty'))
        return
      }
      const json = JSON.stringify(resp, null, 2)
      const blob = new Blob([json], { type: 'application/json' })
      const url = URL.createObjectURL(blob)
      const a = document.createElement('a')
      a.href = url
      a.download = 'xbot-llm-subscriptions.json'
      a.click()
      URL.revokeObjectURL(url)
      toast.success(t('settings.llmConsole.exportedSubs', { count: subs.length }))
    })
    .catch((e: unknown) => toast.error(t('settings.llmConsole.exportFailed', { msg: e instanceof Error ? e.message : String(e) })))
}

export function SettingsLLM({ settings }: { settings: Settings }) {
  const conn = useWSConnection()
  const { t } = useI18n()
  const { data, loading, saving, refreshing } = settings
  const {
    addSubscription, updateSubscription, removeSubscription, setDefaultSubscription,
    setSubscriptionEnabled, updatePerModelConfig, setModelEnabled, removeModel,
    upsertModel, refreshModels, setThinkingMode, setLLMConcurrency, setTier,
  } = settings

  const [q, setQ] = useState('')
  const [view, setView] = useState<LlmView>({ kind: 'overview' })
  const [addingModel, setAddingModel] = useState(false)
  const [newModelName, setNewModelName] = useState('')
  const [confirmingDelSubId, setConfirmingDelSubId] = useState<string | null>(null)
  const [thinking, setThinking] = useState<string | null>(null)
  const [conc, setConc] = useState<number | null>(null)
  const [importing, setImporting] = useState(false)

  const thinkingVal = thinking ?? (data.thinkingMode === 'enabled' ? 'think' : data.thinkingMode || 'auto')
  const concVal = conc ?? data.llmConcurrency ?? 0

  const subs = useMemo(() => data.subscriptions, [data.subscriptions])
  const totalModels = data.modelEntries.length
  const liveModels = data.modelEntries.filter((e) => e.status === 'normal').length
  const filtered = subs.filter((s) => {
    if (!q) return true
    const ql = q.toLowerCase()
    if (s.name.toLowerCase().includes(ql) || s.provider.toLowerCase().includes(ql)) return true
    return data.modelEntries.some((e) => e.sub_id === s.id && e.model.toLowerCase().includes(ql))
  })

  // Escape 逐级返回上一视图（SettingsDialog 已放行 data-llm-subview 内的 Escape）。
  useEffect(() => {
    if (view.kind === 'overview') return
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key !== 'Escape') return
      e.preventDefault()
      e.stopPropagation()
      setView((cur) => {
        if (cur.kind === 'model-edit') return { kind: 'sub-detail', subId: cur.subId }
        if (cur.kind === 'sub-form' && cur.returnToSubId) return { kind: 'sub-detail', subId: cur.returnToSubId }
        return { kind: 'overview' }
      })
    }
    window.addEventListener('keydown', onKeyDown, true)
    return () => window.removeEventListener('keydown', onKeyDown, true)
  }, [view.kind])

  const fail = (e: unknown) => toast.error(e instanceof Error ? e.message : String(e))

  const commitThinking = (mode: string) => {
    setThinking(mode)
    const dbMode = mode === 'think' ? 'enabled' : mode
    void setThinkingMode(dbMode).then((ok) => toast[ok ? 'success' : 'error'](ok ? t('settings.saved') : t('settings.saveFailed')))
  }
  const commitConc = (n: number) => {
    setConc(n)
    void setLLMConcurrency(n).then((ok) => toast[ok ? 'success' : 'error'](ok ? t('settings.saved') : t('settings.saveFailed')))
  }
  const toggleSub = (s: LlmSub) => {
    void setSubscriptionEnabled(s.id, !s.enabled).then((ok) => {
      if (!ok) return fail(t('settings.llmConsole.operationFailed'))
      toast[!s.enabled ? 'success' : 'warning'](!s.enabled ? t('settings.llmConsole.subEnabledToast', { name: s.name }) : t('settings.llmConsole.subDisabledToast', { name: s.name }))
    })
  }
  const makeDefault = (s: LlmSub) => {
    void setDefaultSubscription(s.id).then((ok) => toast[ok ? 'success' : 'error'](ok ? t('settings.llmConsole.defaultSetToast', { name: s.name }) : t('settings.llmConsole.setFailed')))
  }
  const confirmDelete = (s: LlmSub) => {
    setConfirmingDelSubId(null)
    setView({ kind: 'overview' })
    void removeSubscription(s.id).then((ok) => toast[ok ? 'success' : 'error'](ok ? t('settings.llmConsole.subDeletedToast', { name: s.name }) : t('settings.llmConsole.deleteFailed')))
  }
  const toggleModel = (sid: string, model: string, curEnabled: boolean) => {
    void setModelEnabled(sid, model, !curEnabled).then((ok) =>
      toast[ok ? 'success' : 'error'](ok ? (curEnabled ? t('settings.llmConsole.modelDisabledToast', { name: model }) : t('settings.llmConsole.modelEnabledToast', { name: model })) : t('settings.llmConsole.operationFailed')))
  }
  const removeModelById = (sid: string, model: string) => {
    void removeModel(sid, model).then((ok) => toast[ok ? 'success' : 'error'](ok ? t('settings.llmConsole.modelRemovedToast', { name: model }) : t('settings.llmConsole.removeFailed')))
  }
  const saveModel = (sid: string, model: string, cfg: { max_context: number; max_output_tokens: number; api_type: string; vision: boolean; vision_detail: string }) => {
    setView({ kind: 'sub-detail', subId: sid })
    void updatePerModelConfig(sid, model, {
      max_context: cfg.max_context,
      max_output_tokens: cfg.max_output_tokens,
      api_type: cfg.api_type,
      enabled: true,
      vision: cfg.vision,
      vision_detail: cfg.vision ? cfg.vision_detail : '',
    }).then((ok) => toast[ok ? 'success' : 'error'](ok ? t('settings.llmConsole.modelConfigSaved') : t('settings.saveFailed')))
  }
  const addModelByName = (sid: string, name: string) => {
    const trimmed = name.trim()
    if (!trimmed) return
    setNewModelName('')
    setAddingModel(false)
    void upsertModel(sid, trimmed, 0, 0, '').then((ok) => toast[ok ? 'success' : 'error'](ok ? t('settings.llmConsole.modelRegisteredToast', { name: trimmed }) : t('settings.llmConsole.addFailed')))
  }
  const saveSub = (
    editing: LlmSub | null,
    returnToSubId: string | null,
    d: { name: string; provider: string; base_url: string; api_key: string; model: string; api_type: string },
  ) => {
    setView(returnToSubId ? { kind: 'sub-detail', subId: returnToSubId } : { kind: 'overview' })
    const p = editing ? updateSubscription(editing.id, d) : addSubscription(d)
    void p.then((ok) => toast[ok ? 'success' : 'error'](ok ? (editing ? t('settings.llmConsole.subSaved') : t('settings.llmConsole.subAddedToast', { name: d.name })) : t('settings.saveFailed')))
  }
  const pickTier = (tier: 'vanguard' | 'balance' | 'swift', subID: string, model: string) => {
    setView({ kind: 'overview' })
    void setTier(tier, subID + '|' + model).then((ok) =>
      toast[ok ? 'success' : 'error'](ok ? t('settings.llmConsole.tierSetToast', { tier: t(TIER_META[tier].label), model }) : t('settings.llmConsole.setFailed')))
  }
  const handleImport = (file: File) => {
    setImporting(true)
    const reader = new FileReader()
    reader.onload = () => {
      let importedSubs: unknown
      try {
        importedSubs = (JSON.parse(String(reader.result)) as { subs?: unknown }).subs
      } catch (e) {
        fail(t('settings.llmConsole.importFailed', { msg: e instanceof Error ? e.message : String(e) }))
        setImporting(false)
        return
      }
      if (!Array.isArray(importedSubs)) {
        fail(t('settings.llmConsole.importBadFormat'))
        setImporting(false)
        return
      }
      conn.rpc('import_subscriptions', { subs: importedSubs, overwrite: false })
        .then(() => {
          toast.success(t('settings.llmConsole.importSuccess'))
          void settings.reload()
        })
        .catch((e: unknown) => fail(t('settings.llmConsole.importFailed', { msg: e instanceof Error ? e.message : String(e) })))
        .finally(() => setImporting(false))
    }
    reader.readAsText(file)
  }

  const currentTierRaw = (tier: 'vanguard' | 'balance' | 'swift') =>
    tier === 'vanguard' ? data.tierVanguard : tier === 'balance' ? data.tierBalance : data.tierSwift || ''
  const tierCur = (tier: 'vanguard' | 'balance' | 'swift'): { model: string; sub: string } | null => {
    const raw = currentTierRaw(tier)
    if (!raw) return null
    const idx = raw.indexOf('|')
    if (idx < 0) {
      const owner = data.modelEntries.find((e) => e.model === raw)
      return { model: raw, sub: owner ? owner.sub_name : '' }
    }
    const sub = subs.find((s) => s.id === raw.slice(0, idx))
    return { model: raw.slice(idx + 1), sub: sub ? sub.name : '' }
  }
  const modelPmc = (sub: LlmSub | null, model: string) =>
    (sub && sub.per_model_configs?.[model]) || undefined
  const subById = (id: string) => subs.find((s) => s.id === id) || null

  if (loading) {
    return (
      <div className="flex h-full items-center justify-center text-sm text-text-muted">
        {t('common.loading')}
      </div>
    )
  }

  // ── 子视图 1：添加 / 编辑订阅（全高面板内表单，粘性头尾） ──
  if (view.kind === 'sub-form') {
    const editing = view.editSub
    return (
      <SubFormView
        key={editing ? editing.id : 'new-sub'}
        initial={editing ? {
          id: editing.id,
          name: editing.name,
          provider: editing.provider,
          base_url: editing.base_url,
          api_key: editing.api_key,
          model: editing.model,
          api_type: editing.api_type || '',
        } : null}
        saving={saving}
        onSave={(d) => saveSub(editing, view.returnToSubId, d)}
        onClose={() => setView(view.returnToSubId ? { kind: 'sub-detail', subId: view.returnToSubId } : { kind: 'overview' })}
      />
    )
  }

  // ── 子视图 2：编辑模型配置（全高面板内表单，粘性头尾） ──
  if (view.kind === 'model-edit') {
    const targetSub = subById(view.subId)
    return (
      <EditModelView
        key={`${view.subId}:${view.model}`}
        subName={targetSub?.name || ''}
        provider={targetSub?.provider || 'openai'}
        model={view.model}
        pmc={modelPmc(targetSub, view.model)}
        saving={saving}
        onSave={(cfg) => saveModel(view.subId, view.model, cfg)}
        onClose={() => setView({ kind: 'sub-detail', subId: view.subId })}
      />
    )
  }

  // ── 子视图 3：层级模型选择器（全高面板内列表 + 搜索） ──
  if (view.kind === 'tier-picker') {
    return (
      <TierPickerView
        key={view.tier}
        tierLabel={t(TIER_META[view.tier].label)}
        entries={data.modelEntries}
        value={currentTierRaw(view.tier)}
        onPick={(subID, model) => pickTier(view.tier, subID, model)}
        onClose={() => setView({ kind: 'overview' })}
      />
    )
  }

  // ── 子视图 4：订阅详情（全高面板内视图 + 内联添加模型 & 删除确认） ──
  if (view.kind === 'sub-detail') {
    const detailSub = subById(view.subId)
    if (!detailSub) {
      return (
        <SubViewShell title={t('settings.llmConsole.subDetail')} onBack={() => setView({ kind: 'overview' })}>
          <div className="p-6 text-center text-xs text-text-muted">{t('settings.llmConsole.noMatchSubs')}</div>
        </SubViewShell>
      )
    }
    const detailModels = data.modelEntries.filter((e) => e.sub_id === detailSub.id)
    const isConfirmingDel = confirmingDelSubId === detailSub.id

    return (
      <SubViewShell
        title={detailSub.name}
        sub={`${detailSub.base_url}${detailSub.provider === 'openai' && detailSub.api_type === 'responses' ? ' · responses' : ''}`}
        onBack={() => {
          setAddingModel(false)
          setConfirmingDelSubId(null)
          setView({ kind: 'overview' })
        }}
        headerExtra={
          <div className="flex shrink-0 items-center gap-2">
            {!detailSub.is_system ? (
              <button
                type="button"
                onClick={() => setView({ kind: 'sub-form', editSub: detailSub, returnToSubId: detailSub.id })}
                className="flex h-7 items-center gap-1 rounded-lg border border-border bg-bg-secondary px-2.5 text-[11px] font-medium text-text-primary transition-colors hover:bg-bg-tertiary"
              >
                <LlmIcon n="pencil" s={11} />
                {t('settings.llmConsole.edit')}
              </button>
            ) : null}
            <LlmSwitch on={detailSub.enabled} ariaLabel={detailSub.name} onClick={() => toggleSub(detailSub)} />
          </div>
        }
      >
        <div className="space-y-4">
          {/* 凭据摘要卡片 */}
          <div className="rounded-xl border border-border bg-bg-secondary/60 p-3.5">
            <div className="mb-2.5 flex items-center gap-2.5">
              <ProvBadge provider={detailSub.provider} size={32} />
              <div className="min-w-0 flex-1">
                <div className="flex items-center gap-1.5 text-sm font-semibold text-text-primary">
                  <span className="truncate">{detailSub.name}</span>
                  {detailSub.is_system ? <LlmIcon n="lock" s={12} c="var(--text-muted)" /> : null}
                  {detailSub.active ? (
                    <span className="rounded bg-accent/14 px-1.5 py-0.5 text-[10px] font-medium text-accent">
                      {t('settings.subscriptionActive')}
                    </span>
                  ) : null}
                </div>
                <div className="truncate font-mono text-[11px] text-text-muted">{detailSub.base_url}</div>
              </div>
            </div>
            <div className="space-y-1.5 border-t border-border-subtle pt-2.5 text-[12px]">
              <div className="flex items-center justify-between gap-2">
                <span className="text-text-muted">API Key</span>
                <span className="truncate font-mono text-[11px] text-text-primary">{detailSub.api_key || '—'}</span>
              </div>
              <div className="flex items-center justify-between gap-2">
                <span className="text-text-muted">{t('settings.llmConsole.protocol')}</span>
                <span className="text-text-primary">
                  {providerMeta(detailSub.provider).label}
                  {detailSub.api_type ? ` · ${detailSub.api_type}` : ''}
                </span>
              </div>
              <div className="flex items-center justify-between gap-2">
                <span className="text-text-muted">{t('settings.subscriptionDefaultModel')}</span>
                <span className="truncate font-mono text-[11px] text-text-primary">{detailSub.model || '—'}</span>
              </div>
            </div>
          </div>

          {/* 模型列表 + 内联添加模型 */}
          <div>
            <div className="mb-2 flex items-center justify-between">
              <span className="text-[11px] font-semibold uppercase tracking-wider text-text-muted">
                {t('settings.llmConsole.modelsCount', { count: detailModels.length })}
              </span>
              {!detailSub.is_system ? (
                <button
                  type="button"
                  onClick={() => setAddingModel((v) => !v)}
                  className="flex items-center gap-1 rounded-lg px-2 py-1 text-[11px] font-medium text-accent transition-colors hover:bg-accent/10"
                >
                  <LlmIcon n={addingModel ? 'x' : 'plus'} s={12} />
                  {addingModel ? t('common.cancel') : t('settings.llmConsole.addModel')}
                </button>
              ) : null}
            </div>

            {addingModel ? (
              <div className="mb-3 rounded-xl border border-accent/35 bg-accent/5 p-3">
                <div className="flex items-center gap-2">
                  <input
                    value={newModelName}
                    onChange={(e) => setNewModelName(e.target.value)}
                    autoFocus
                    placeholder={t('settings.llmConsole.modelNamePlaceholder')}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter' && newModelName.trim() && !saving) {
                        addModelByName(detailSub.id, newModelName)
                      }
                    }}
                    className={llmInputCls + ' min-w-0 flex-1 px-3 py-1.5 font-mono text-xs'}
                  />
                  <button
                    type="button"
                    disabled={!newModelName.trim() || saving}
                    onClick={() => addModelByName(detailSub.id, newModelName)}
                    className="shrink-0 rounded-lg bg-accent px-3 py-1.5 text-xs font-semibold text-white transition-opacity hover:opacity-90 disabled:opacity-40"
                  >
                    {saving ? t('settings.llmConsole.adding') : t('settings.llmConsole.registerModel')}
                  </button>
                </div>
                <div className="mt-2 flex flex-wrap items-center gap-1.5">
                  {['o4-mini', 'gpt-5.2-turbo'].map((x) => (
                    <PresetChip key={x} active={false} onClick={() => setNewModelName(x)}>
                      {x}
                    </PresetChip>
                  ))}
                  <span className="ml-auto text-[10px] text-text-muted">{t('settings.llmConsole.registerModelHint')}</span>
                </div>
              </div>
            ) : null}

            <div className="space-y-1">
              {detailModels.map((e) => {
                const pmc = modelPmc(detailSub, e.model)
                const enabled = e.status !== 'disabled'
                return (
                  <div
                    key={e.model}
                    className="flex items-center gap-2 rounded-xl border border-border-subtle bg-bg-secondary/40 px-2.5 py-2 transition-colors hover:bg-bg-tertiary/60"
                  >
                    <StatusPill status={e.status} />
                    <span
                      className={
                        enabled
                          ? 'min-w-0 flex-1 truncate font-mono text-[12px] text-text-primary'
                          : 'min-w-0 flex-1 truncate font-mono text-[12px] text-text-muted'
                      }
                    >
                      {e.model}
                    </span>
                    {pmc?.vision ? (
                      <span
                        title={t('settings.llmConsole.visionBadgeTitle')}
                        className="shrink-0 rounded bg-accent/14 px-1.5 py-0.5 text-[9px] font-semibold text-accent"
                      >
                        👁 {t('settings.llmConsole.visionBadge')}
                      </span>
                    ) : null}
                    {pmc?.max_context ? (
                      <span className="shrink-0 rounded bg-bg-tertiary px-1.5 py-0.5 font-mono text-[9px] text-text-muted">
                        {fmtTokens(pmc.max_context)}
                      </span>
                    ) : null}
                    {pmc?.max_output_tokens ? (
                      <span className="shrink-0 rounded bg-bg-tertiary px-1.5 py-0.5 font-mono text-[9px] text-text-muted">
                        out {fmtTokens(pmc.max_output_tokens)}
                      </span>
                    ) : null}
                    <button
                      type="button"
                      onClick={() => setView({ kind: 'model-edit', subId: detailSub.id, model: e.model })}
                      title={t('settings.llmConsole.editConfig')}
                      aria-label={t('settings.llmConsole.editConfig')}
                      className="flex size-7 shrink-0 items-center justify-center rounded-lg text-text-secondary transition-colors hover:bg-bg-tertiary hover:text-text-primary"
                    >
                      <LlmIcon n="pencil" s={13} />
                    </button>
                    <button
                      type="button"
                      onClick={() => toggleModel(detailSub.id, e.model, enabled)}
                      className={
                        enabled
                          ? 'shrink-0 rounded-lg px-2 py-1 text-[10px] font-medium text-text-muted transition-colors hover:bg-bg-tertiary hover:text-text-primary'
                          : 'shrink-0 rounded-lg px-2 py-1 text-[10px] font-medium text-accent transition-colors hover:bg-accent/10'
                      }
                    >
                      {enabled ? t('settings.disable') : t('settings.enable')}
                    </button>
                    {!detailSub.is_system ? (
                      <button
                        type="button"
                        onClick={() => removeModelById(detailSub.id, e.model)}
                        title={t('settings.llmConsole.removeModel')}
                        aria-label={t('settings.llmConsole.removeModel')}
                        className="flex size-7 shrink-0 items-center justify-center rounded-lg text-text-muted transition-colors hover:bg-red-500/10 hover:text-red-500"
                      >
                        <LlmIcon n="trash" s={13} />
                      </button>
                    ) : null}
                  </div>
                )
              })}
              {detailModels.length === 0 ? (
                <div className="rounded-xl border border-dashed border-border p-5 text-center text-[11px] text-text-muted">
                  {t('settings.llmConsole.noModelsHint')}
                </div>
              ) : null}
            </div>
          </div>

          {/* 底部危险与默认操作（内联二次确认，零嵌套弹窗） */}
          {!detailSub.is_system ? (
            <div className="space-y-2 border-t border-border-subtle pt-4">
              {isConfirmingDel ? (
                <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-red-500/35 bg-red-500/8 p-3">
                  <div className="min-w-0 flex-1 text-xs text-text-primary">
                    <span className="font-semibold">{t('settings.llmConsole.deleteSubConfirm', { name: detailSub.name })}</span>
                    <span className="ml-1.5 text-text-secondary">
                      ({t('settings.llmConsole.deleteSubCount', { count: detailModels.length })})
                    </span>
                  </div>
                  <div className="flex shrink-0 items-center gap-2">
                    <button
                      type="button"
                      onClick={() => setConfirmingDelSubId(null)}
                      className="rounded-lg border border-border bg-bg-secondary px-3 py-1.5 text-xs font-medium text-text-secondary transition-colors hover:bg-bg-tertiary"
                    >
                      {t('common.cancel')}
                    </button>
                    <button
                      type="button"
                      disabled={saving}
                      onClick={() => confirmDelete(detailSub)}
                      className="rounded-lg bg-red-500 px-3 py-1.5 text-xs font-semibold text-white transition-opacity hover:opacity-90 disabled:opacity-40"
                    >
                      {saving ? t('settings.llmConsole.deleting') : t('common.delete')}
                    </button>
                  </div>
                </div>
              ) : (
                <div className="flex gap-2.5">
                  <button
                    type="button"
                    onClick={() => makeDefault(detailSub)}
                    disabled={detailSub.active}
                    className="flex flex-1 items-center justify-center gap-1.5 rounded-xl border border-border bg-bg-secondary py-2.5 text-[12px] font-medium text-text-primary transition-colors hover:bg-bg-tertiary disabled:opacity-45"
                  >
                    <LlmIcon n="star" s={12} />
                    {detailSub.active ? t('settings.llmConsole.currentDefault') : t('settings.setAsDefault')}
                  </button>
                  <button
                    type="button"
                    onClick={() => setConfirmingDelSubId(detailSub.id)}
                    className="flex flex-1 items-center justify-center gap-1.5 rounded-xl border border-red-500/30 bg-red-500/5 py-2.5 text-[12px] font-medium text-red-500 transition-colors hover:bg-red-500/12"
                  >
                    <LlmIcon n="trash" s={12} />
                    {t('settings.llmConsole.deleteSub')}
                  </button>
                </div>
              )}
            </div>
          ) : null}
        </div>
      </SubViewShell>
    )
  }

  // ── 主视图：LLM 控制台概览 ──
  return (
    <div className="flex h-full min-h-0 flex-col">
      <div className="flex shrink-0 flex-wrap items-center gap-2.5 border-b border-border-subtle px-4 pb-3 pt-4">
        <div className="min-w-0 flex-1">
          <h2 className="truncate text-base font-bold text-text-primary">{t('settings.llmConsole.title')}</h2>
          <p className="mt-0.5 truncate text-[11px] text-text-muted">
            {t('settings.llmConsole.stats', { subs: subs.length, models: totalModels, live: liveModels })}
          </p>
        </div>
        <div className="flex min-w-0 flex-wrap items-center justify-end gap-1.5">
          <button
            type="button"
            onClick={() => { void refreshModels().then((ok) => toast[ok ? 'success' : 'error'](ok ? t('settings.llmConsole.modelsRefreshed') : t('settings.llmConsole.refreshFailed'))) }}
            disabled={refreshing}
            className="flex h-8 items-center gap-1 rounded-lg border border-border bg-bg-tertiary px-2.5 text-[12px] font-medium text-text-primary transition-colors hover:bg-bg-hover disabled:opacity-50"
          >
            <LlmIcon n="refresh" s={12} c={refreshing ? 'var(--accent)' : undefined} />
            {refreshing ? t('settings.refreshing') : t('settings.llmConsole.refreshBtn')}
          </button>
          <button
            type="button"
            onClick={() => exportSubscriptions(conn, t)}
            title={t('settings.llmConsole.exportHint')}
            className="flex h-8 items-center rounded-lg border border-border bg-bg-tertiary px-2.5 text-[12px] font-medium text-text-primary transition-colors hover:bg-bg-hover"
          >
            {t('settings.llmConsole.export')}
          </button>
          <label className="flex h-8 cursor-pointer items-center rounded-lg border border-border bg-bg-tertiary px-2.5 text-[12px] font-medium text-text-primary transition-colors hover:bg-bg-hover">
            {importing ? t('settings.llmConsole.importing') : t('settings.llmConsole.import')}
            <input
              type="file"
              accept="application/json"
              className="hidden"
              onChange={(e) => { const f = e.target.files?.[0]; if (f) handleImport(f); e.target.value = '' }}
            />
          </label>
          <button
            type="button"
            onClick={() => setView({ kind: 'sub-form', editSub: null, returnToSubId: null })}
            className="flex h-8 items-center gap-1 rounded-lg bg-accent px-2.5 text-[12px] font-semibold text-white transition-opacity hover:opacity-90"
          >
            <LlmIcon n="plus" s={13} c="currentColor" />
            {t('settings.addSubscription')}
          </button>
        </div>
      </div>

      {/* ── scroll area ── */}
      <div className="min-h-0 flex-1 overflow-y-auto p-4">
        <div className="mb-2 flex items-center gap-1.5 text-[10px] font-semibold uppercase tracking-wider text-text-muted">
          <LlmIcon n="spark" s={14} c="var(--accent)" />
          {t('settings.modelInference')}
        </div>
        <div className="rounded-xl border border-border bg-bg-secondary/50 p-3.5">
          <LlmField label={t('settings.thinkingMode')} hint={t('settings.llmConsole.thinkingHint')}>
            <div className="relative flex rounded-xl border border-border-subtle bg-bg-tertiary/70 p-1">
              <span
                className="absolute rounded-lg bg-bg-primary shadow-xs transition-all duration-200"
                style={{
                  top: 4,
                  bottom: 4,
                  left: `calc(4px + ${Math.max(0, THINK_OPTS.map((o) => o[0]).indexOf(thinkingVal))} * 24.5%)`,
                  width: '24%',
                }}
              />
              {THINK_OPTS.map((o) => {
                const cur = thinkingVal === o[0]
                return (
                  <button
                    key={o[0]}
                    type="button"
                    onClick={() => commitThinking(o[0])}
                    className={
                      cur
                        ? 'relative z-10 flex-1 rounded-lg py-1.5 text-[11px] font-semibold text-text-primary transition-colors'
                        : 'relative z-10 flex-1 rounded-lg py-1.5 text-[11px] font-medium text-text-muted transition-colors hover:text-text-secondary'
                    }
                  >
                    {t(o[1])}
                  </button>
                )
              })}
            </div>
          </LlmField>
          <div className="mt-3 flex items-center justify-between border-t border-border-subtle pt-3">
            <div className="text-xs font-medium text-text-secondary">{t('settings.llmConsole.maxConcurrencyLabel')}</div>
            <div className="flex items-center gap-2">
              <button
                type="button"
                onClick={() => commitConc(Math.max(1, concVal - 1))}
                className="flex size-7 items-center justify-center rounded-lg border border-border bg-bg-tertiary text-base text-text-primary transition-colors hover:bg-bg-hover"
              >
                −
              </button>
              <span className="w-8 text-center font-mono text-sm font-bold text-text-primary">{concVal}</span>
              <button
                type="button"
                onClick={() => commitConc(concVal + 1)}
                className="flex size-7 items-center justify-center rounded-lg border border-border bg-bg-tertiary text-base text-text-primary transition-colors hover:bg-bg-hover"
              >
                ＋
              </button>
            </div>
          </div>
        </div>

        <div className="mb-2 mt-4 flex items-center gap-1.5 text-[10px] font-semibold uppercase tracking-wider text-text-muted">
          <LlmIcon n="crown" s={14} c="var(--accent)" />
          {t('settings.llmConsole.tierSection')}
          <span className="font-normal normal-case tracking-normal text-text-muted">{t('settings.llmConsole.tierUnsetHint')}</span>
        </div>
        <div className="grid grid-cols-1 gap-2">
          {TIER_KEYS.map((k) => {
            const m = TIER_META[k]
            const cur = tierCur(k)
            return (
              <button
                key={k}
                type="button"
                onClick={() => setView({ kind: 'tier-picker', tier: k })}
                className="flex items-center gap-2.5 rounded-xl border border-border bg-bg-secondary/50 p-3 text-left transition-colors hover:bg-bg-tertiary"
              >
                <span className="flex size-8 shrink-0 items-center justify-center rounded-lg" style={{ background: m.color + '22', color: m.color }}>
                  <LlmIcon n={m.icon} s={15} c={m.color} />
                </span>
                <div className="min-w-0 flex-1">
                  <div className="flex items-center gap-1.5">
                    <span className="text-[13px] font-semibold text-text-primary">{t(m.label)}</span>
                    <span className="text-[10px] tracking-wider text-text-muted">{k.toUpperCase()}</span>
                  </div>
                  <div className="truncate font-mono text-[11px]" style={{ color: cur ? m.color : 'var(--text-muted)' }}>
                    {cur ? `${cur.model} · ${cur.sub}` : t('settings.llmConsole.tierUnset')}
                  </div>
                </div>
                <span className="text-[11px] font-medium text-accent">{t('settings.llmConsole.changeTier')}</span>
                <LlmIcon n="right" s={14} c="var(--text-muted)" />
              </button>
            )
          })}
        </div>

        <div className="mb-2 mt-4 flex items-center gap-1.5 text-[10px] font-semibold uppercase tracking-wider text-text-muted">
          <LlmIcon n="globe" s={14} c="var(--accent)" />
          {t('settings.llmConsole.subscriptions')}
          <span className="font-normal normal-case tracking-normal text-text-muted">{t('settings.llmConsole.subscriptionsHint')}</span>
        </div>
        <div className="mb-2 flex h-8 items-center gap-2 rounded-lg border border-border bg-bg-secondary px-3 text-text-muted">
          <LlmIcon n="search" s={13} />
          <input
            value={q}
            onChange={(e) => setQ(e.target.value)}
            placeholder={t('settings.llmConsole.searchSubs')}
            className="w-full bg-transparent text-[12px] text-text-primary outline-none placeholder:text-text-muted"
          />
          {q ? (
            <button type="button" onClick={() => setQ('')} className="rounded p-0.5 hover:bg-bg-tertiary">
              <LlmIcon n="x" s={12} />
            </button>
          ) : null}
        </div>
        <div className="space-y-2.5 pb-2">
          {filtered.map((s) => {
            const meta = providerMeta(s.provider)
            const models = data.modelEntries.filter((e) => e.sub_id === s.id)
            const avail = models.filter((e) => e.status !== 'disabled')
            const chips = avail.slice(0, 3)
            return (
              <div
                key={s.id}
                onClick={() => setView({ kind: 'sub-detail', subId: s.id })}
                role="button"
                tabIndex={0}
                onKeyDown={(e) => {
                  if (e.key === 'Enter' || e.key === ' ') {
                    e.preventDefault()
                    setView({ kind: 'sub-detail', subId: s.id })
                  }
                }}
                className="cursor-pointer overflow-hidden rounded-xl border border-border bg-bg-secondary/50 transition-colors hover:border-accent/45 hover:bg-bg-tertiary/60"
              >
                <div className="h-0.5 w-full" style={{ background: `linear-gradient(90deg,${meta.color},${meta.color}44)` }} />
                <div className="flex items-center gap-2.5 p-3">
                  <ProvBadge provider={s.provider} />
                  <div className="min-w-0 flex-1">
                    <div className="flex items-center gap-1.5">
                      <span className="truncate text-[13px] font-semibold text-text-primary">{s.name}</span>
                      {s.is_system ? <LlmIcon n="lock" s={11} c="var(--text-muted)" /> : null}
                      {s.active ? (
                        <span className="rounded bg-accent/14 px-1.5 py-0.5 text-[9px] font-medium text-accent">
                          {t('settings.subscriptionActive')}
                        </span>
                      ) : null}
                    </div>
                    <div className="truncate font-mono text-[10px] text-text-muted">
                      {s.base_url.replace(/^https?:\/\//, '')}
                      {s.provider === 'openai' && s.api_type === 'responses' ? ' · responses' : ''}
                    </div>
                  </div>
                  <LlmSwitch on={s.enabled} ariaLabel={s.name} onClick={() => toggleSub(s)} />
                  {!s.is_system ? (
                    <button
                      type="button"
                      onClick={(e) => {
                        e.stopPropagation()
                        setView({ kind: 'sub-form', editSub: s, returnToSubId: null })
                      }}
                      title={t('settings.llmConsole.editCredentials')}
                      aria-label={t('settings.llmConsole.editCredentials')}
                      className="flex size-7 shrink-0 items-center justify-center rounded-lg text-text-secondary transition-colors hover:bg-bg-tertiary hover:text-text-primary"
                    >
                      <LlmIcon n="pencil" s={13} />
                    </button>
                  ) : null}
                  <LlmIcon n="right" s={14} c="var(--text-muted)" />
                </div>
                <div className="flex flex-wrap items-center gap-1.5 px-3 pb-3">
                  <StatusPill status={s.enabled ? 'normal' : 'disabled'} />
                  <span className="text-[10px] text-text-muted">
                    {t('settings.llmConsole.availableCount', { avail: avail.length, total: models.length })}
                  </span>
                  {chips.map((e) => (
                    <span key={e.model} className="rounded-md bg-bg-tertiary px-1.5 py-0.5 font-mono text-[9px] text-text-secondary">
                      {e.model}
                    </span>
                  ))}
                  {avail.length > 3 ? <span className="text-[9px] text-text-muted">+{avail.length - 3}</span> : null}
                </div>
              </div>
            )
          })}
          {filtered.length === 0 ? (
            <div className="rounded-xl border border-dashed border-border p-6 text-center text-xs text-text-muted">
              {q ? t('settings.llmConsole.noMatchSubs') : t('settings.llmConsole.noSubsHint')}
            </div>
          ) : null}
        </div>
      </div>
    </div>
  )
}
