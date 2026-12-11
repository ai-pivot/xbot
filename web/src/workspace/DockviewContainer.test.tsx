import { act, render, screen } from '@testing-library/react'
import { beforeAll, describe, expect, it, vi } from 'vitest'
import '@testing-library/jest-dom'

import i18n from '@/i18n'

// 中文断言依赖 zh-CN（jsdom 默认 en-US）——局部固定。
beforeAll(async () => { await i18n.changeLanguage('zh-CN') })
import type { GroupPanelPartInitParameters } from 'dockview'

const { agentPanelParams } = vi.hoisted(() => ({
  agentPanelParams: [] as Array<Record<string, unknown>>,
}))

vi.mock('@/workspace/panels/AgentPanel', () => ({
  AgentPanel: ({ params }: { params: Record<string, unknown> }) => {
    agentPanelParams.push(params)
    return null
  },
}))
vi.mock('@/workspace/panels/BackgroundPanel', () => ({ BackgroundPanel: () => null }))
vi.mock('@/workspace/panels/FilePanel', () => ({ FilePanel: () => null }))
vi.mock('@/workspace/panels/TerminalPanel', () => ({ TerminalPanel: () => null }))

import { ContextRing } from '@/components/agent/ContextRing'
import type { DockviewContextValue } from '@/workspace/types'
import { ReactContentRenderer, withDockviewProviders } from './DockviewContainer'

describe('Dockview provider bridge', () => {
  it('provides Radix context to controls rendered in isolated panel roots', () => {
    const ctx = {
      i18n: {
        locale: 'zh-CN',
        setLocale: vi.fn(),
        t: (_key: string, params?: Record<string, string | number>) =>
          `${params?.percent}% · ${params?.used} / ${params?.available}`,
      },
    } as unknown as DockviewContextValue

    render(withDockviewProviders(
      <ContextRing available promptTokens={80_000} maxContext={200_000} usagePercent={40} />,
      ctx,
    ))

    expect(screen.getByTestId('context-ring')).toHaveAccessibleName('40% · 80K / 200K')
  })

  it('does not re-render panel content during active-tab changes', () => {
    const onDidActivePanelChange = vi.fn()
    const renderer = new ReactContentRenderer('agent', {
      current: {} as DockviewContextValue,
    })
    const parameters = {
      params: {
        tabId: 'agent',
        type: 'agent',
        title: 'Agent',
        closable: false,
      },
      api: { id: 'agent' },
      containerApi: { onDidActivePanelChange },
    } as unknown as GroupPanelPartInitParameters

    act(() => renderer.init(parameters))

    expect(onDidActivePanelChange).not.toHaveBeenCalled()

    act(() => renderer.dispose())
  })

  it('propagates fresh event.params when Dockview calls renderer.update(event)', () => {
    agentPanelParams.length = 0
    const renderer = new ReactContentRenderer('agent', {
      current: {} as DockviewContextValue,
    })
    const initialParams = Object.freeze({
      tabId: 'agent',
      type: 'agent',
      title: 'Agent',
      sessionId: 'chat-initial',
      closable: false,
    })
    const parameters = {
      params: initialParams,
      api: { id: 'agent' },
      containerApi: { onDidActivePanelChange: vi.fn() },
    } as unknown as GroupPanelPartInitParameters

    act(() => renderer.init(parameters))
    expect(agentPanelParams[agentPanelParams.length - 1]?.sessionId).toBe('chat-initial')

    act(() => {
      renderer.update({
        params: {
          ...initialParams,
          sessionId: 'chat-updated',
        },
      })
    })
    expect(agentPanelParams[agentPanelParams.length - 1]?.sessionId).toBe('chat-updated')

    act(() => renderer.dispose())
  })
})
