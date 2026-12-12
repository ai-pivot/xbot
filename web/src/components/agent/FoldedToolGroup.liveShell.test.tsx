import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/react'
import { I18nProvider } from '@/providers/i18n'
import { FoldedToolGroup } from './FoldedToolGroup'
import type { WebToolProgress } from '@/types/shared'

function renderGroup(tools: WebToolProgress[]) {
  return render(
    <I18nProvider>
      <FoldedToolGroup tools={tools} />
    </I18nProvider>,
  )
}

describe('FoldedToolGroup — live Shell output preview', () => {
  it('renders live streaming tail while Shell is running and hides it once done', () => {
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
    const { rerender } = renderGroup([runningTool])

    const liveBox = screen.getByTestId('shell-live-output')
    expect(liveBox.textContent).toContain('test_a.py PASSED')
    expect(liveBox.textContent).toContain('test_b.py RUNNING')

    rerender(
      <I18nProvider>
        <FoldedToolGroup tools={[{ ...runningTool, status: 'done' }]} />
      </I18nProvider>,
    )
    expect(screen.queryByTestId('shell-live-output')).toBeNull()
  })
})
