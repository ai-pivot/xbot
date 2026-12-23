import { act, fireEvent, render, screen } from '@testing-library/react'
import { forwardRef, useImperativeHandle } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/providers/i18n'
import { DIFF_INLINE_WIDTH_THRESHOLD, DiffPanel } from './DiffPanel'

const capturedProps: { renderSideBySide?: boolean; filePath?: string; setRenderSideBySide?: ReturnType<typeof vi.fn> } = {}

vi.mock('@/workspace/workspaceActions', () => ({
  useWorkspaceActions: () => ({ openFile: vi.fn() }),
}))

vi.mock('@/components/file/MonacoEditor', () => ({
  MonacoDiffEditor: forwardRef(function MockMonacoDiffEditor(
    props: { renderSideBySide?: boolean; filePath?: string },
    ref,
  ) {
    capturedProps.renderSideBySide = props.renderSideBySide
    capturedProps.filePath = props.filePath
    const setRenderSideBySide = vi.fn()
    capturedProps.setRenderSideBySide = setRenderSideBySide
    useImperativeHandle(ref, () => ({
      goDiff: vi.fn(),
      setRenderSideBySide,
    }))
    return <div data-testid="mock-diff-editor" data-side-by-side={String(props.renderSideBySide)} />
  }),
}))

type ResizeCb = (entries: Array<{ contentRect: { width: number } }>) => void

describe('DiffPanel responsive inline / side-by-side mode', () => {
  const origRO = globalThis.ResizeObserver

  afterEach(() => {
    globalThis.ResizeObserver = origRO
    capturedProps.renderSideBySide = undefined
    capturedProps.filePath = undefined
    capturedProps.setRenderSideBySide = undefined
  })

  it('uses inline diff when pane is narrow, auto-switches on resize, and respects manual override', async () => {
    let resizeCb: ResizeCb | null = null
    class FakeResizeObserver {
      constructor(cb: ResizeCb) {
        resizeCb = cb
      }
      observe() {}
      disconnect() {}
    }
    globalThis.ResizeObserver = FakeResizeObserver as unknown as typeof ResizeObserver

    render(
      <I18nProvider>
        <DiffPanel
          params={{
            tabId: 'diff-1',
            type: 'diff',
            title: 'benchmark-detail-view.tsx (Diff)',
            diffPath: 'src/benchmark-detail-view.tsx',
            original: 'const a = 1',
            modified: 'const a = 2',
            closable: true,
          }}
          api={null as never}
          containerApi={null as never}
        />
      </I18nProvider>,
    )

    const editor = await screen.findByTestId('mock-diff-editor')
    const toggle = screen.getByTestId('diff-toggle-side-by-side')
    expect(capturedProps.filePath).toBe('src/benchmark-detail-view.tsx')

    // Narrow pane (< 820px) → auto inline diff
    act(() => {
      resizeCb?.([{ contentRect: { width: DIFF_INLINE_WIDTH_THRESHOLD - 180 } }])
    })
    expect(editor.getAttribute('data-side-by-side')).toBe('false')
    expect(toggle.getAttribute('aria-pressed')).toBe('false')

    // Dragging pane wider (>= 820px) → auto side-by-side
    act(() => {
      resizeCb?.([{ contentRect: { width: DIFF_INLINE_WIDTH_THRESHOLD + 160 } }])
    })
    expect(editor.getAttribute('data-side-by-side')).toBe('true')
    expect(toggle.getAttribute('aria-pressed')).toBe('true')

    // Shrinking back (< 820px) → auto inline again
    act(() => {
      resizeCb?.([{ contentRect: { width: 620 } }])
    })
    expect(editor.getAttribute('data-side-by-side')).toBe('false')
    expect(toggle.getAttribute('aria-pressed')).toBe('false')

    // Explicit user click forces side-by-side and sticks across subsequent resizes
    fireEvent.click(toggle)
    expect(editor.getAttribute('data-side-by-side')).toBe('true')
    expect(toggle.getAttribute('aria-pressed')).toBe('true')

    act(() => {
      resizeCb?.([{ contentRect: { width: 580 } }])
    })
    expect(editor.getAttribute('data-side-by-side')).toBe('true')
  })
})
