import { act, render, screen } from '@testing-library/react'
import { useEffect, useRef } from 'react'
import { describe, expect, it, vi } from 'vitest'

import { FilePanel } from './FilePanel'

interface MockEditorMountHarness {
  editor: Record<string, unknown>
  monaco: Record<string, unknown>
}

const { html, editorMountState } = vi.hoisted(() => ({
  html: '<!doctype html><html><body><h1>Preview</h1></body></html>',
  editorMountState: { current: null as MockEditorMountHarness | null },
}))

vi.mock('@/hooks/useFileContent', () => ({
  useFileContent: () => ({
    content: html,
    loading: false,
    error: null,
    setContent: vi.fn(),
    imageUrl: null,
  }),
}))

vi.mock('@/workspace/types', () => ({
  useDockviewContext: () => ({ ws: {}, cwd: { cwd: '/workspace' } }),
}))

vi.mock('@/components/file/FileToolbar', () => ({ FileToolbar: () => null }))
vi.mock('@/components/file/MonacoEditor', () => ({
  MonacoEditor: ({ onEditorMount }: { onEditorMount?: (ed: never, monaco: never) => void }) => {
    const onMountRef = useRef(onEditorMount)
    onMountRef.current = onEditorMount
    useEffect(() => {
      if (editorMountState.current && onMountRef.current) {
        onMountRef.current(
          editorMountState.current.editor as never,
          editorMountState.current.monaco as never,
        )
      }
    }, [])
    return null
  },
}))
vi.mock('@/components/file/MarkdownPreview', () => ({ MarkdownPreview: () => null }))
vi.mock('@/components/file/ImagePreview', () => ({ ImagePreview: () => null }))

describe('FilePanel', () => {
  it('renders HTML from POST-loaded content without a GET preview URL', () => {
    render(<FilePanel
      params={{
        tabId: 'file-page',
        type: 'file',
        title: 'page.html',
        filePath: '/workspace/page.html',
        closable: true,
      }}
      api={null as never}
      containerApi={null as never}
    />)

    const frame = screen.getByTitle('page.html')
    expect(frame.getAttribute('srcdoc')).toBe(html)
    expect(frame.hasAttribute('src')).toBe(false)
  })

  it('re-reveals target line once Monaco layout height transitions from 0px to >0px and on revealNonce change', () => {
    let layoutHeight = 0
    let layoutListener: ((info: { height: number }) => void) | null = null
    const revealLineInCenter = vi.fn()
    const revealLinesInCenter = vi.fn()
    const setPosition = vi.fn()
    const decorationsSet = vi.fn()

    class FakeRange {
      readonly startLineNumber: number
      readonly startColumn: number
      readonly endLineNumber: number
      readonly endColumn: number
      constructor(sl: number, sc: number, el: number, ec: number) {
        this.startLineNumber = sl
        this.startColumn = sc
        this.endLineNumber = el
        this.endColumn = ec
      }
    }

    editorMountState.current = {
      editor: {
        revealLineInCenter,
        revealLinesInCenter,
        setPosition,
        getLayoutInfo: () => ({ height: layoutHeight }),
        onDidLayoutChange: (cb: (info: { height: number }) => void) => {
          layoutListener = cb
          return { dispose: vi.fn() }
        },
        createDecorationsCollection: () => ({ set: decorationsSet }),
      },
      monaco: {
        Range: FakeRange,
        editor: { ScrollType: { Smooth: 0, Immediate: 1 } },
      },
    }

    try {
      const { rerender } = render(
        <FilePanel
          params={{
            tabId: 'file-app',
            type: 'file',
            title: 'app.ts',
            filePath: 'src/app.ts',
            closable: true,
            initialLine: 88,
            initialHighlight: { startLine: 88 },
            revealNonce: 1,
          }}
          api={null as never}
          containerApi={null as never}
        />,
      )

      expect(setPosition).toHaveBeenCalledWith({ lineNumber: 88, column: 1 })
      expect(revealLineInCenter).toHaveBeenCalledWith(88, 1)
      expect(layoutListener).not.toBeNull()

      revealLineInCenter.mockClear()
      setPosition.mockClear()
      layoutHeight = 819
      act(() => {
        layoutListener?.({ height: 819 })
      })

      expect(setPosition).toHaveBeenCalledWith({ lineNumber: 88, column: 1 })
      expect(revealLineInCenter).toHaveBeenCalledWith(88, 1)

      revealLineInCenter.mockClear()
      rerender(
        <FilePanel
          params={{
            tabId: 'file-app',
            type: 'file',
            title: 'app.ts',
            filePath: 'src/app.ts',
            closable: true,
            initialLine: 142,
            initialHighlight: { startLine: 142 },
            revealNonce: 2,
          }}
          api={null as never}
          containerApi={null as never}
        />,
      )

      expect(setPosition).toHaveBeenCalledWith({ lineNumber: 142, column: 1 })
      expect(revealLineInCenter).toHaveBeenCalledWith(142, 1)
      expect(decorationsSet).toHaveBeenCalled()
    } finally {
      editorMountState.current = null
    }
  })
})
