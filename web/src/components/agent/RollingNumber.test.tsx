import { act, render, screen } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'

import { FoldedToolGroup } from './FoldedToolGroup'
import { normalizeWebTool } from './progressStore'
import { RollingNumber } from './RollingNumber'
import type { WebToolProgress } from '@/types/shared'
import { I18nProvider } from '@/providers/i18n'
import i18n from '@/i18n'

function makeTool(overrides: Partial<WebToolProgress> = {}): WebToolProgress {
  return {
    name: 'FileCreate',
    label: '',
    status: 'generating',
    elapsedMs: 0,
    summary: '',
    detail: '',
    args: '',
    toolHints: '',
    ...overrides,
  }
}

describe('RollingNumber', () => {
  it('renders exact digit textContent and only bumps changed right-aligned slots', () => {
    const { rerender } = render(<RollingNumber value={42} throttleMs={0} />)
    const root = screen.getByTestId('rolling-number')
    expect(root.textContent).toBe('42')

    const slot1Before = root.querySelector<HTMLElement>('[data-slot-pos="1"] .rolling-number__digit')
    const slot0Before = root.querySelector<HTMLElement>('[data-slot-pos="0"] .rolling-number__digit')
    expect(slot1Before?.dataset.epoch).toBe('1')
    expect(slot0Before?.dataset.epoch).toBe('1')

    // Change ones digit only: 42 → 49
    rerender(<RollingNumber value={49} throttleMs={0} />)
    expect(root.textContent).toBe('49')
    const slot1After = root.querySelector<HTMLElement>('[data-slot-pos="1"] .rolling-number__digit')
    const slot0After = root.querySelector<HTMLElement>('[data-slot-pos="0"] .rolling-number__digit')
    // Unchanged tens digit keeps epoch=1; ones digit bumps epoch=2 and records prev='2'
    expect(slot1After?.dataset.epoch).toBe('1')
    expect(slot0After?.dataset.epoch).toBe('2')
    expect(slot0After?.dataset.prev).toBe('2')
    expect(slot0After?.className).toContain('rolling-number__digit--up')

    // Grow digit count: 49 → 120 (adds hundreds slot at pos=2)
    rerender(<RollingNumber value={120} throttleMs={0} />)
    expect(root.textContent).toBe('120')
    expect(root.querySelector<HTMLElement>('[data-slot-pos="2"] .rolling-number__digit')?.textContent).toBe('1')
    expect(root.querySelector<HTMLElement>('[data-slot-pos="1"] .rolling-number__digit')?.dataset.prev).toBe('4')
    expect(root.querySelector<HTMLElement>('[data-slot-pos="0"] .rolling-number__digit')?.dataset.prev).toBe('9')
  })

  it('throttles rapid SSE bursts with leading + trailing edge', () => {
    vi.useFakeTimers()
    try {
      let now = 1000
      const perfSpy = vi.spyOn(performance, 'now').mockImplementation(() => now)

      const { rerender } = render(<RollingNumber value={10} throttleMs={110} />)
      expect(screen.getByTestId('rolling-number').textContent).toBe('10')

      // After initial entrance window elapses, next update commits immediately (leading edge)
      now = 1150
      rerender(<RollingNumber value={25} throttleMs={110} />)
      expect(screen.getByTestId('rolling-number').textContent).toBe('25')

      // Rapid burst within 110ms window is coalesced so the in-flight roll completes cleanly
      now = 1170
      rerender(<RollingNumber value={60} throttleMs={110} />)
      now = 1200
      rerender(<RollingNumber value={128} throttleMs={110} />)
      expect(screen.getByTestId('rolling-number').textContent).toBe('25')

      // Trailing edge fires and rolls to latest value 128
      now = 1260
      act(() => {
        vi.advanceTimersByTime(110)
      })
      expect(screen.getByTestId('rolling-number').textContent).toBe('128')

      perfSpy.mockRestore()
    } finally {
      vi.useRealTimers()
    }
  })
})

describe('Generating tool char count integration', () => {
  it('normalizeWebTool preserves gen_chars from protocol.ToolProgress', () => {
    const parsed = normalizeWebTool({
      name: 'FileCreate',
      status: 'generating',
      gen_chars: 342,
      iteration: 2,
    })
    expect(parsed?.genChars).toBe(342)

    const zero = normalizeWebTool({ name: 'Read', status: 'generating', gen_chars: 0 })
    expect(zero?.genChars).toBeUndefined()
  })

  it('FoldedToolGroup shows rolling genChars in generating tool pill and hides it when 0 or non-generating', () => {
    const { rerender } = render(
      <I18nProvider>
        <FoldedToolGroup tools={[makeTool({ status: 'generating', genChars: 184 })]} />
      </I18nProvider>,
    )

    const pill = screen.getByTestId('tool-pill')
    expect(pill.textContent).toContain(i18n.t('agent.tool.statusGenerating'))
    const counter = screen.getByTestId('tool-pill-gen-chars')
    expect(counter.textContent).toContain('184')
    expect(counter.textContent).toContain(i18n.t('agent.tool.genCharsUnit'))

    // Without genChars, no counter span is rendered (status text still shows)
    rerender(
      <I18nProvider>
        <FoldedToolGroup tools={[makeTool({ status: 'generating', genChars: undefined })]} />
      </I18nProvider>,
    )
    expect(screen.queryByTestId('tool-pill-gen-chars')).toBeNull()
    expect(screen.getByTestId('tool-pill').textContent).toContain(i18n.t('agent.tool.statusGenerating'))

    // Once executing (running), genChars counter disappears
    rerender(
      <I18nProvider>
        <FoldedToolGroup tools={[makeTool({ status: 'running', genChars: 184 })]} />
      </I18nProvider>,
    )
    expect(screen.queryByTestId('tool-pill-gen-chars')).toBeNull()
  })
})
