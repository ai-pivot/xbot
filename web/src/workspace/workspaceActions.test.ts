import { describe, expect, it, vi, afterEach } from 'vitest'

import {
  clearPendingWorkspaceAction,
  createTabWorkspaceActionHandler,
  detectInlineFileLink,
  parseFileDeepLink,
  registerWorkspaceActionHandler,
  setStructuredRouteNavigator,
  workspaceActions,
} from './workspaceActions'

afterEach(() => {
  registerWorkspaceActionHandler(null)
  setStructuredRouteNavigator(null)
  clearPendingWorkspaceAction()
})

describe('parseFileDeepLink', () => {
  it('parses file paths with optional :line, :line:col, and :start-end ranges', () => {
    expect(parseFileDeepLink('src/main.go')).toEqual({ filePath: 'src/main.go' })
    expect(parseFileDeepLink('src/main.go:42')).toEqual({ filePath: 'src/main.go', line: 42 })
    expect(parseFileDeepLink('src/main.go:42:7')).toEqual({ filePath: 'src/main.go', line: 42 })
    expect(parseFileDeepLink('src/main.go:42-58')).toEqual({ filePath: 'src/main.go', line: 42, endLine: 58 })
  })

  it('strips file:// scheme, #L fragments, and workspace cwd prefix', () => {
    expect(parseFileDeepLink('file:///work/repo/storage/sqlite/timeline.go#L88-L96', '/work/repo')).toEqual({
      filePath: 'storage/sqlite/timeline.go',
      line: 88,
      endLine: 96,
    })
    expect(parseFileDeepLink('./web/src/App.tsx:10', '/work/repo')).toEqual({
      filePath: 'web/src/App.tsx',
      line: 10,
    })
    expect(parseFileDeepLink('file:///C:/repo/src/a.go:8')).toEqual({
      filePath: 'C:/repo/src/a.go',
      line: 8,
    })
  })

  it('rejects HTTP URLs, API download links, commands, and fragments', () => {
    expect(parseFileDeepLink('https://example.com:8080/a.go')).toBeNull()
    expect(parseFileDeepLink('/api/files/download?key=abc')).toBeNull()
    expect(parseFileDeepLink('xbot://settings.open?section=llm')).toBeNull()
    expect(parseFileDeepLink('#section-1')).toBeNull()
    expect(parseFileDeepLink('')).toBeNull()
  })
})

describe('detectInlineFileLink', () => {
  it('detects unambiguous workspace source file links', () => {
    expect(detectInlineFileLink('web/src/App.tsx:42')).toEqual({ filePath: 'web/src/App.tsx', line: 42 })
    expect(detectInlineFileLink('tools/apply_patch.go')).toEqual({ filePath: 'tools/apply_patch.go' })
    expect(detectInlineFileLink('ToolRender.tsx:142')).toEqual({ filePath: 'ToolRender.tsx', line: 142 })
  })

  it('ignores ordinary code tokens, flags, domains, and ports', () => {
    expect(detectInlineFileLink('localhost:3000')).toBeNull()
    expect(detectInlineFileLink('e.target')).toBeNull()
    expect(detectInlineFileLink('v1.2.3')).toBeNull()
    expect(detectInlineFileLink('@types/react')).toBeNull()
    expect(detectInlineFileLink('--max-warnings')).toBeNull()
    expect(detectInlineFileLink('const x = 1')).toBeNull()
  })
})

describe('workspaceActions bridge & structured route queue', () => {
  it('queues deep-link from /structured route and replays it once AppShell registers', () => {
    const navFn = vi.fn()
    setStructuredRouteNavigator(navFn)

    const navigated = workspaceActions.openFile('storage/sqlite/timeline.go:88', { split: true })
    expect(navigated).toBe(true)
    expect(navFn).toHaveBeenCalledTimes(1)

    const openTab = vi.fn(() => 'tab-file-1')
    const splitRight = vi.fn()
    const handler = createTabWorkspaceActionHandler({
      openTab,
      splitRight,
      getCwd: () => '/repo',
    })
    registerWorkspaceActionHandler(handler)

    expect(openTab).toHaveBeenCalledTimes(1)
    expect(openTab).toHaveBeenCalledWith(
      expect.objectContaining({
        type: 'file',
        title: 'timeline.go',
        data: expect.objectContaining({
          filePath: 'storage/sqlite/timeline.go',
          initialLine: 88,
          initialHighlight: { startLine: 88, endLine: undefined },
          fileViewMode: 'editor',
        }),
      }),
    )
    expect(splitRight).toHaveBeenCalledWith('tab-file-1')
  })
})
