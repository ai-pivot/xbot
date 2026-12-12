import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/react'
import { I18nProvider } from '@/providers/i18n'
import { FoldedToolGroup } from './FoldedToolGroup'
import { ToolRender } from './ToolRender'
import type { WebToolProgress } from '@/types/shared'

describe('Running Shell live output — click-to-expand (Option A)', () => {
  const runningTool: WebToolProgress = {
    name: 'Shell',
    label: 'Shell: pytest tests/',
    status: 'running',
    elapsedMs: 1200,
    summary: '',
    detail: 'collecting ...\ntest_a.py PASSED\ntest_b.py RUNNING',
    args: '{"command":"pytest tests/"}',
    toolHints: '',
    callID: 'call-1',
  }

  it('keeps FoldedToolGroup collapsed as a clean pill while Shell is running', () => {
    render(
      <I18nProvider>
        <FoldedToolGroup tools={[runningTool]} />
      </I18nProvider>,
    )
    expect(screen.queryByTestId('shell-live-output')).toBeNull()
  })

  it('renders live streaming output inside ToolRender when expanded', () => {
    const { container } = render(
      <I18nProvider>
        <ToolRender tool={runningTool} />
      </I18nProvider>,
    )
    expect(container.textContent).toContain('test_a.py PASSED')
    expect(container.textContent).toContain('test_b.py RUNNING')
  })
})
