import { useEffect, useMemo, useState } from 'react'
import { Check, ChevronDown, Search } from 'lucide-react'
import { toast } from 'sonner'

import { Input } from '@/components/ui/input'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { selectModel } from '@/components/agent/api'
import { useIsTouch } from '@/hooks/useIsMobile'
import { useWSConnection } from '@/hooks/useWSConnection'
import { useI18n } from '@/providers/i18n'
import type { ModelEntry, Subscription } from '@/types/shared'
import { ThinkingModeControl, thinkingModeLabelI18n, type ThinkingModeValue } from './ThinkingModeControl'

interface ModelSelectorProps {
  channel: string
  chatID: string
  currentSubID: string
  currentModel: string
  subscriptions: Subscription[]
  modelEntries: ModelEntry[]
  thinkingMode: string
  busy: boolean
  saving?: boolean
  onModelSelected: (() => void) | (() => Promise<unknown>)
  onThinkingModeChange: (mode: ThinkingModeValue) => Promise<boolean>
}

export function ModelSelector({
  channel,
  chatID,
  currentSubID,
  currentModel,
  subscriptions,
  modelEntries,
  thinkingMode,
  busy,
  saving = false,
  onModelSelected,
  onThinkingModeChange,
}: ModelSelectorProps) {
  const { t } = useI18n()
  const ws = useWSConnection()
  const isTouch = useIsTouch()
  const [open, setOpen] = useState(false)
  const [search, setSearch] = useState('')
  const [selecting, setSelecting] = useState(false)
  const triggerDisabled = saving || selecting || !chatID
  const selectDisabled = busy || saving || selecting || !chatID

  useEffect(() => {
    if (triggerDisabled) setOpen(false)
  }, [triggerDisabled])

  const groups = useMemo(() => {
    const query = search.trim().toLowerCase()
    const grouped = new Map<string, { subName: string; entries: ModelEntry[] }>()
    for (const entry of modelEntries) {
      if (query && !entry.model.toLowerCase().includes(query) && !entry.sub_name.toLowerCase().includes(query)) {
        continue
      }
      const group = grouped.get(entry.sub_id)
      if (group) group.entries.push(entry)
      else grouped.set(entry.sub_id, { subName: entry.sub_name || entry.sub_id, entries: [entry] })
    }
    return Array.from(grouped, ([subID, group]) => ({ subID, ...group }))
  }, [modelEntries, search])

  const currentSubName = subscriptions.find((sub) => sub.id === currentSubID)?.name ?? ''

  const handleSelect = async (entry: ModelEntry) => {
    if (selectDisabled || entry.status === 'disabled') return
    setSelecting(true)
    try {
      await selectModel(ws, channel, entry.sub_id, entry.model, chatID)
      await onModelSelected()
      setOpen(false)
      toast.success(t('sidebar.modelSwitched', { model: entry.model }))
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t('sidebar.modelSwitchFailed'))
    } finally {
      setSelecting(false)
    }
  }

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <button
          type="button"
          disabled={triggerDisabled}
          aria-label={t('agent.modelSelector')}
          title={busy ? `${currentModel} (${t('agent.busy')})` : currentSubName || currentModel}
          className="flex h-8 min-w-0 max-w-48 items-center gap-1.5 rounded-lg border border-transparent px-2 text-xs text-text-secondary transition-all duration-150 hover:border-border-subtle hover:bg-bg-tertiary/75 hover:text-text-primary disabled:cursor-not-allowed disabled:opacity-50"
        >
          <span className="min-w-0 truncate font-mono">{currentModel || '—'}</span>
          <span className="shrink-0 font-mono text-xs text-text-muted md:text-[10px]">{thinkingModeLabelI18n(t, thinkingMode)}</span>
          <ChevronDown className="size-3 shrink-0 text-text-muted" />
        </button>
      </PopoverTrigger>
      <PopoverContent
        className="w-80 max-h-[60vh] p-0 flex flex-col"
        align="end"
        sideOffset={6}
        collisionPadding={8}
        // ⛔ 触屏：打开选择器不得聚焦搜索框（2026-09-30 用户报告「手机端切换模型
        // 就会弹出键盘」根因）。Radix Popover 的 FocusScope 默认聚焦内容里第一个
        // 可聚焦元素 = 搜索输入框（react-focus-scope 源码：focusFirst(
        // getTabbableCandidates(container))）⇒ 触屏上聚焦可编辑元素 = 弹软键盘，
        // 盖住半个模型列表。preventDefault 掉默认聚焦 —— 搜索是用户显式点击搜索框
        // 才该发生的事；桌面（hover 键盘）保持默认聚焦（键入即筛选的既有 UX）。
        onOpenAutoFocus={isTouch ? (event) => event.preventDefault() : undefined}
      >
        <div className="border-b border-border p-2 shrink-0 space-y-1.5">
          {busy && (
            <div className="rounded-md border border-amber-500/30 bg-amber-500/10 px-2 py-1 text-[11px] text-amber-700 dark:text-amber-300">
              {t('agent.busy')} — 可浏览模型列表，轮次结束后切换
            </div>
          )}
          <div className="relative">
            <Search className="absolute left-2 top-1/2 size-3 -translate-y-1/2 text-muted-foreground" />
            <Input
              value={search}
              onChange={(event) => setSearch(event.target.value)}
              placeholder={t('settings.searchModels')}
              className="h-7 pl-7 text-xs"
            />
          </div>
        </div>
        <div className="overflow-y-auto overflow-x-hidden min-h-0">
          {groups.map((group) => (
            <div key={group.subID}>
              <div className="bg-bg-secondary px-2 py-1 text-xs font-medium text-muted-foreground md:text-[10px]">
                {group.subName}
              </div>
              {group.entries.map((entry) => {
                const active = entry.sub_id === currentSubID && entry.model === currentModel
                return (
                  <button
                    key={`${entry.sub_id}-${entry.model}`}
                    type="button"
                    disabled={selectDisabled || entry.status === 'disabled'}
                    onClick={() => void handleSelect(entry)}
                    className={`flex w-full items-center gap-2 px-3 py-1.5 text-left text-sm transition-colors hover:bg-accent/10 disabled:cursor-not-allowed disabled:opacity-50 ${active ? 'font-medium text-accent' : 'text-text-secondary'}`}
                  >
                    <span className={`size-1.5 shrink-0 rounded-full ${entry.status === 'normal' ? 'bg-status-done' : entry.status === 'offline' ? 'bg-status-waiting' : 'bg-text-muted'}`} />
                    <span className="min-w-0 flex-1 truncate">{entry.model}</span>
                    {entry.vision ? (
                      <span title={t('agent.visionEnabled')} className="shrink-0 text-[10px]" aria-label="vision enabled">👁</span>
                    ) : null}
                    {active ? <Check className="size-3 shrink-0" /> : null}
                  </button>
                )
              })}
            </div>
          ))}
          {groups.length === 0 ? (
            <div className="px-3 py-4 text-center text-xs text-muted-foreground">{t('agent.none')}</div>
          ) : null}
        </div>
        <div className="border-t border-border p-3 shrink-0">
          <ThinkingModeControl
            value={thinkingMode}
            disabled={selectDisabled}
            onValueCommit={async (mode) => {
              const ok = await onThinkingModeChange(mode)
              toast[ok ? 'success' : 'error'](ok ? t('settings.saved') : t('settings.saveFailed'))
              return ok
            }}
          />
        </div>
      </PopoverContent>
    </Popover>
  )
}
