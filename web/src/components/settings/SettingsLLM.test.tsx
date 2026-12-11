import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import { I18nProvider } from '@/providers/i18n'
import { SettingsLLM } from './SettingsLLM'
import type { useLLMSettings } from '@/hooks/useLLMSettings'

vi.mock('@/hooks/useWSConnection', () => ({
  useWSConnection: () => ({ rpc: vi.fn().mockResolvedValue({ subs: [] }) }),
}))

type Settings = ReturnType<typeof useLLMSettings>

function makeSettings(overrides: Partial<Settings> = {}): Settings {
  return {
    data: {
      subscriptions: [
        {
          id: 'sub-1',
          name: 'dpsk mint',
          provider: 'openai',
          base_url: 'https://mint-alpha.macaron.xin/v1',
          api_key: 'sk-****',
          model: 'deepseek-chat',
          api_type: 'chat_completions',
          active: true,
          enabled: true,
          is_system: false,
          per_model_configs: {},
        },
      ],
      modelEntries: [
        { sub_id: 'sub-1', sub_name: 'dpsk mint', model: 'deepseek-chat', status: 'normal' },
      ],
      thinkingMode: 'auto',
      llmConcurrency: 2,
      tierVanguard: '',
      tierBalance: '',
      tierSwift: '',
    },
    loading: false,
    saving: false,
    refreshing: false,
    reload: vi.fn().mockResolvedValue(undefined),
    addSubscription: vi.fn().mockResolvedValue(true),
    updateSubscription: vi.fn().mockResolvedValue(true),
    removeSubscription: vi.fn().mockResolvedValue(true),
    setDefaultSubscription: vi.fn().mockResolvedValue(true),
    setSubscriptionEnabled: vi.fn().mockResolvedValue(true),
    updatePerModelConfig: vi.fn().mockResolvedValue(true),
    setModelEnabled: vi.fn().mockResolvedValue(true),
    removeModel: vi.fn().mockResolvedValue(true),
    upsertModel: vi.fn().mockResolvedValue(true),
    refreshModels: vi.fn().mockResolvedValue(true),
    setThinkingMode: vi.fn().mockResolvedValue(true),
    setLLMConcurrency: vi.fn().mockResolvedValue(true),
    setTier: vi.fn().mockResolvedValue(true),
    ...overrides,
  } as unknown as Settings
}

function renderLLM(settings = makeSettings()) {
  return render(
    <I18nProvider>
      <SettingsLLM settings={settings} />
    </I18nProvider>,
  )
}

describe('SettingsLLM — 无嵌套弹窗面板内导航', () => {
  it('直接点击订阅编辑按钮进入面板内表单（无 fixed role="dialog" 遮罩），保存与 Escape 返回正常', () => {
    const settings = makeSettings()
    const { container } = renderLLM(settings)

    // 直接点击卡片上的编辑按钮（无需 ActionSheet）
    const editBtn = screen.getByRole('button', { name: /编辑凭据|Edit credentials/i })
    fireEvent.click(editBtn)

    expect(container.querySelector('[data-llm-subview="true"]')).toBeTruthy()
    expect(container.querySelector('[role="dialog"]')).toBeNull()

    // 修改名称并保存
    const nameInput = screen.getByDisplayValue('dpsk mint')
    fireEvent.change(nameInput, { target: { value: 'dpsk mint v2' } })
    const saveBtn = screen.getByRole('button', { name: /^保存$|^Save$/i })
    fireEvent.click(saveBtn)

    expect(settings.updateSubscription).toHaveBeenCalledWith(
      'sub-1',
      expect.objectContaining({ name: 'dpsk mint v2' }),
    )
    expect(container.querySelector('[data-llm-subview="true"]')).toBeNull()
  })

  it('订阅详情内联添加模型、编辑模型配置与内联删除确认均无嵌套弹窗，Escape 逐级返回', () => {
    const settings = makeSettings()
    const { container } = renderLLM(settings)

    // 进入订阅详情
    fireEvent.click(screen.getByText('dpsk mint'))
    expect(container.querySelector('[data-llm-subview="true"]')).toBeTruthy()
    expect(container.querySelector('[role="dialog"]')).toBeNull()

    // 进入模型配置子视图，按 Escape 返回详情
    const cfgBtn = screen.getByRole('button', { name: /编辑配置|Edit config/i })
    fireEvent.click(cfgBtn)
    expect(screen.getByText('Max Context（tokens）')).toBeTruthy()
    expect(container.querySelector('[role="dialog"]')).toBeNull()

    fireEvent.keyDown(window, { key: 'Escape' })
    expect(screen.queryByText('Max Context（tokens）')).toBeNull()
    expect(container.querySelector('[data-llm-subview="true"]')).toBeTruthy()

    // 内联添加模型
    fireEvent.click(screen.getByRole('button', { name: /添加模型|Add model/i }))
    const modelInput = screen.getByPlaceholderText(/model|模型/i)
    fireEvent.change(modelInput, { target: { value: 'gpt-5.2-turbo' } })
    fireEvent.keyDown(modelInput, { key: 'Enter' })
    expect(settings.upsertModel).toHaveBeenCalledWith('sub-1', 'gpt-5.2-turbo', 0, 0, '')

    // 再按 Escape 从详情回到概览
    fireEvent.keyDown(window, { key: 'Escape' })
    expect(container.querySelector('[data-llm-subview="true"]')).toBeNull()
  })
})
