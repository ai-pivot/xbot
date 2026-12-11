import { fireEvent, render, screen } from '@testing-library/react'
import '@testing-library/jest-dom'
import { describe, expect, it, vi } from 'vitest'

import { CommandPalette, parsePaletteQuery } from './CommandPalette'
import { I18nProvider } from '@/providers/i18n'
import { CwdContext } from '@/providers/CwdProvider'
import { SessionStoreContext } from '@/hooks/useSessionStore'
import { WorkspaceActionsContext, type WorkspaceActions } from '@/workspace/workspaceActions'
import type { TabManager } from '@/hooks/useTabManager'

vi.mock('@/hooks/useFileTree', () => ({
  useFileTree: () => ({
    tree: [],
    flatFiles: [
      { name: 'ToolRender.tsx', path: '/repo/web/src/components/agent/ToolRender.tsx', type: 'file' },
      { name: 'App.tsx', path: '/repo/web/src/App.tsx', type: 'file' },
    ],
    loading: false,
    error: null,
    reload: vi.fn(),
    expandDir: vi.fn(),
    expandingPath: null,
  }),
}))

function makeTabManager(): TabManager {
  return {
    tabs: [],
    activeTabId: null,
    openTab: vi.fn(() => ''),
    closeTab: vi.fn(),
    groupTabsOf: () => [],
    closeTabsInGroup: vi.fn(),
    setActiveTab: vi.fn(),
    splitRight: vi.fn(),
    resetWorkGroup: vi.fn(),
    bindApi: vi.fn(),
    getLayoutJSON: () => null,
    applyLayoutJSON: vi.fn(),
    getWorkLayoutJSON: () => null,
  }
}

describe('parsePaletteQuery', () => {
  it('parses file:line and >command prefixes cleanly', () => {
    expect(parsePaletteQuery('ToolRender.tsx:140')).toEqual({
      text: 'ToolRender.tsx',
      line: 140,
      endLine: undefined,
      commandOnly: false,
    })
    expect(parsePaletteQuery('timeline.go:42-60')).toEqual({
      text: 'timeline.go',
      line: 42,
      endLine: 60,
      commandOnly: false,
    })
    expect(parsePaletteQuery('>settings')).toEqual({
      text: 'settings',
      commandOnly: true,
    })
  })
})

describe('CommandPalette', () => {
  it('filters files with :line suffix and opens / splits via keyboard', () => {
    const openFile = vi.fn(() => true)
    const actions: WorkspaceActions = {
      hasOpener: true,
      openFile,
      openDiff: vi.fn(() => false),
      openReview: vi.fn(() => false),
      openBackgroundTask: vi.fn(() => false),
    }
    const onOpenChange = vi.fn()
    const onModeChange = vi.fn()

    render(
      <I18nProvider>
        <CwdContext.Provider value={{ cwd: '/repo', loading: false, setCwd: vi.fn(), refresh: vi.fn() } as never}>
          <SessionStoreContext.Provider value={{ sessions: [], activateSession: vi.fn() } as never}>
            <WorkspaceActionsContext.Provider value={actions}>
              <CommandPalette
                open
                mode="files"
                onOpenChange={onOpenChange}
                onModeChange={onModeChange}
                tabManager={makeTabManager()}
              />
            </WorkspaceActionsContext.Provider>
          </SessionStoreContext.Provider>
        </CwdContext.Provider>
      </I18nProvider>,
    )

    const input = screen.getByTestId('command-palette-input')
    fireEvent.change(input, { target: { value: 'ToolRender:140' } })
    expect(screen.getByText('ToolRender.tsx:140')).toBeInTheDocument()

    // Plain Enter -> opens file at line 140 in current group
    fireEvent.keyDown(input, { key: 'Enter' })
    expect(openFile).toHaveBeenCalledWith('/repo/web/src/components/agent/ToolRender.tsx', {
      line: 140,
      endLine: undefined,
      split: false,
    })
    expect(onOpenChange).toHaveBeenCalledWith(false)

    // Ctrl+Enter -> splits right at line 140
    fireEvent.keyDown(input, { key: 'Enter', ctrlKey: true })
    expect(openFile).toHaveBeenCalledWith('/repo/web/src/components/agent/ToolRender.tsx', {
      line: 140,
      endLine: undefined,
      split: true,
    })
  })

  it('indexes all sessions beyond the old 15-item truncation cap', () => {
    const activateSession = vi.fn()
    const sessions = Array.from({ length: 24 }, (_, idx) => ({
      chatID: `chat-${idx}`,
      channel: 'web',
      label: idx === 22 ? 'DeepHistoricalSessionTwentyTwo' : `OrdinarySession-${idx}`,
      lastActive: '2026-10-01T00:00:00Z',
      preview: '',
      status: 'idle',
      isCurrent: false,
    }))

    render(
      <I18nProvider>
        <CwdContext.Provider value={{ cwd: '/repo', loading: false, setCwd: vi.fn(), refresh: vi.fn() } as never}>
          <SessionStoreContext.Provider value={{ sessions, activateSession } as never}>
            <WorkspaceActionsContext.Provider
              value={{
                hasOpener: true,
                openFile: vi.fn(() => true),
                openDiff: vi.fn(() => false),
      openReview: vi.fn(() => false),
                openBackgroundTask: vi.fn(() => false),
              }}
            >
              <CommandPalette
                open
                mode="all"
                onOpenChange={vi.fn()}
                onModeChange={vi.fn()}
                tabManager={makeTabManager()}
              />
            </WorkspaceActionsContext.Provider>
          </SessionStoreContext.Provider>
        </CwdContext.Provider>
      </I18nProvider>,
    )

    const input = screen.getByTestId('command-palette-input')
    fireEvent.change(input, { target: { value: 'DeepHistoricalSessionTwentyTwo' } })
    expect(screen.getByText('DeepHistoricalSessionTwentyTwo')).toBeInTheDocument()
    fireEvent.keyDown(input, { key: 'Enter' })
    expect(activateSession).toHaveBeenCalledWith('chat-22', 'web')
  })
})
