import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, waitFor } from '@testing-library/react'
import '@testing-library/jest-dom/vitest'

const rpcMock = vi.hoisted(() => vi.fn())
const wsStub = vi.hoisted(() => ({
  connected: true,
  rpc: rpcMock as unknown,
}))
vi.mock('@/hooks/useWSConnection', () => ({
  useWSConnection: () => wsStub,
}))

import { renderWithProviders } from '@/test-utils'
import i18n from '@/i18n'
import { SettingsSearch } from './SettingsSearch'

const t = (key: string) => i18n.t(key)

describe('SettingsSearch — WebSearch v2 (zero-key + pluggable providers)', () => {
  beforeEach(() => {
    rpcMock.mockReset()
  })

  it('零 Key 状态下默认处于 Auto 就绪状态，无需配置即可使用', async () => {
    rpcMock.mockImplementation((method: string) => {
      if (method === 'get_settings') return Promise.resolve({})
      return Promise.resolve({})
    })
    renderWithProviders(<SettingsSearch />)
    const status = await screen.findByTestId('search-ready-status')
    await waitFor(() => expect(status).toHaveAttribute('data-ready', 'true'))
    expect(status).toHaveTextContent(t('settings.search.statusReady'))
    expect(screen.getByTestId('search-provider-auto')).toHaveAttribute('aria-checked', 'true')
    expect(rpcMock).toHaveBeenCalledWith('get_settings', { namespace: 'cli', sender_id: '' })
  })

  it('切换引擎写入 search_provider 并展开对应配置项', async () => {
    rpcMock.mockImplementation((method: string) => {
      if (method === 'get_settings') return Promise.resolve({ searxng_url: 'http://127.0.0.1:8888' })
      return Promise.resolve({})
    })
    renderWithProviders(<SettingsSearch />)
    const btn = await screen.findByTestId('search-provider-searxng')
    fireEvent.click(btn)

    await waitFor(() => {
      expect(rpcMock).toHaveBeenCalledWith('set_setting', {
        namespace: 'cli',
        sender_id: '',
        key: 'search_provider',
        value: 'searxng',
      })
    })
    const urlInput = (await screen.findByTestId('search-input-searxng_url')) as HTMLInputElement
    expect(urlInput.value).toBe('http://127.0.0.1:8888')
  })

  it('保存敏感密钥走 set_setting(namespace=cli) 且掩码不回填明文', async () => {
    let stored = ''
    rpcMock.mockImplementation((method: string, params: Record<string, string>) => {
      if (method === 'get_settings') {
        return Promise.resolve({
          search_provider: 'exa',
          ...(stored ? { exa_api_key: '***' } : {}),
        })
      }
      if (method === 'set_setting' && params.key === 'exa_api_key') {
        stored = params.value
      }
      return Promise.resolve({})
    })
    renderWithProviders(<SettingsSearch />)
    const input = (await screen.findByTestId('search-input-exa_api_key')) as HTMLInputElement
    fireEvent.change(input, { target: { value: 'exa-secret-123' } })
    fireEvent.click(screen.getByTestId('search-save-exa_api_key'))

    await waitFor(() => {
      expect(rpcMock).toHaveBeenCalledWith('set_setting', {
        namespace: 'cli',
        sender_id: '',
        key: 'exa_api_key',
        value: 'exa-secret-123',
      })
    })
    await waitFor(() =>
      expect(screen.getByTestId('search-status-exa_api_key')).toHaveAttribute('data-configured', 'true'),
    )
    expect(input.value).toBe('')
  })

  it('清除密钥写空串且不会回传掩码', async () => {
    rpcMock.mockImplementation((method: string, params: Record<string, string>) => {
      if (method === 'get_settings') {
        return Promise.resolve({ search_provider: 'tavily', tavily_api_key: '***' })
      }
      if (method === 'set_setting' && params.key === 'tavily_api_key') {
        expect(params.value).toBe('')
      }
      return Promise.resolve({})
    })
    renderWithProviders(<SettingsSearch />)
    const clear = await screen.findByTestId('search-clear-tavily_api_key')
    fireEvent.click(clear)
    await waitFor(() => {
      expect(rpcMock).toHaveBeenCalledWith('set_setting', {
        namespace: 'cli',
        sender_id: '',
        key: 'tavily_api_key',
        value: '',
      })
    })
  })

  it('点击测试搜索调用 test_web_search RPC 并展示引擎、耗时与结果', async () => {
    rpcMock.mockImplementation((method: string) => {
      if (method === 'get_settings') return Promise.resolve({})
      if (method === 'test_web_search') {
        return Promise.resolve({
          query: 'Go 1.24 release notes',
          providers_used: ['exa_free'],
          elapsed_ms: 412,
          hits: [
            {
              title: 'Go 1.24 Release Notes',
              url: 'https://go.dev/doc/go1.24',
              snippet: 'Swiss tables',
              source: 'exa_free',
            },
          ],
        })
      }
      return Promise.resolve({})
    })
    renderWithProviders(<SettingsSearch />)
    const runBtn = await screen.findByTestId('search-test-run')
    await waitFor(() => expect(runBtn).not.toBeDisabled())
    fireEvent.click(runBtn)

    const resultBox = await screen.findByTestId('search-test-result')
    expect(resultBox).toHaveTextContent('exa_free')
    expect(resultBox).toHaveTextContent('412 ms')
    expect(resultBox).toHaveTextContent('Go 1.24 Release Notes')
  })
})
