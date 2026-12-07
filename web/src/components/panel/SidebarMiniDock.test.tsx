import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'
import '@testing-library/jest-dom'

import i18n from '@/i18n'
import { renderWithProviders } from '@/test-utils'
import { panelRegistry } from '@/plugin-runtime/panelRegistry'
import type { PanelDefinition } from '@/plugin-api'
import type { TabManager } from '@/hooks/useTabManager'
import { PanelDock, PanelDockProvider } from './PanelLayout'
import { SidebarMiniDock } from './SidebarMiniDock'
import { WelcomePromptDeck } from '@/components/agent/MessageList'

class ROStub {
  observe() {}
  unobserve() {}
  disconnect() {}
}
;(window as unknown as { ResizeObserver: unknown }).ResizeObserver = ROStub
;(globalThis as unknown as { ResizeObserver: unknown }).ResizeObserver = ROStub

beforeAll(async () => {
  await i18n.changeLanguage('zh-CN')
})

const fakeTabManager = { openTab: vi.fn() } as unknown as TabManager
const registeredIds: string[] = []

function registerPanel(def: PanelDefinition): void {
  panelRegistry.registerPanel(def)
  registeredIds.push(def.id)
}

beforeEach(() => {
  localStorage.clear()
})

afterEach(() => {
  for (const id of registeredIds.splice(0)) panelRegistry.unregisterPanel(id)
  vi.restoreAllMocks()
})

describe('SidebarMiniDock & Bento Tool Launcher', () => {
  it('switches primary panels in PanelDock and launches secondary tools from the 2x3 Bento popover', () => {
    registerPanel({
      id: 'core.sessions',
      title: '会话',
      icon: 'message',
      defaultSlot: 'left',
      defaultMode: 'docked',
      source: 'core',
      render: () => <div data-testid="body-sessions">sessions-body</div>,
    })
    registerPanel({
      id: 'core.files',
      title: '文件',
      icon: 'files',
      defaultSlot: 'left',
      defaultMode: 'docked',
      source: 'core',
      render: () => <div data-testid="body-files">files-body</div>,
    })
    registerPanel({
      id: 'core.memory',
      title: '记忆',
      icon: 'brain',
      defaultSlot: 'left',
      defaultMode: 'docked',
      source: 'core',
      render: () => <div data-testid="body-memory">memory-body</div>,
    })

    renderWithProviders(
      <PanelDockProvider tabManager={fakeTabManager}>
        <PanelDock />
        <SidebarMiniDock scope="main" />
      </PanelDockProvider>,
    )

    expect(screen.getByTestId('body-sessions')).toBeInTheDocument()
    expect(screen.queryByTestId('body-files')).toBeNull()

    // Switch to Files via Mini-Dock pill
    fireEvent.click(document.querySelector<HTMLElement>('[data-mini-dock-item="core.files"]')!)
    expect(screen.getByTestId('body-files')).toBeInTheDocument()
    expect(screen.queryByTestId('body-sessions')).toBeNull()

    // Open secondary tools popover and activate Memory panel
    const trigger = screen.getByTestId('bento-launcher-trigger')
    expect(trigger.textContent).not.toContain('百宝箱')
    fireEvent.click(trigger)
    const popover = screen.getByTestId('bento-launcher-popover')
    expect(popover).toBeInTheDocument()
    expect(popover.textContent).not.toContain('百宝箱')
    expect(popover.textContent).not.toContain('BENTO')
    const memoryTile = popover.querySelector<HTMLElement>('[data-bento-item="core.memory"]')!
    expect(memoryTile).toBeInTheDocument()
    fireEvent.click(memoryTile)

    expect(screen.getByTestId('body-memory')).toBeInTheDocument()
    expect(screen.queryByTestId('body-files')).toBeNull()
  })
})

describe('WelcomePromptDeck shuffle interaction', () => {
  it('cycles through 3 curated starter prompt sets when clicking 换一组灵感', () => {
    renderWithProviders(<WelcomePromptDeck />)

    // Deck 1 (initial)
    expect(screen.getByTestId('welcome-prompt-review')).toBeInTheDocument()
    expect(screen.queryByTestId('welcome-prompt-refactor')).toBeNull()

    // Shuffle -> Deck 2
    fireEvent.click(screen.getByTestId('welcome-prompt-shuffle'))
    expect(screen.getByTestId('welcome-prompt-refactor')).toBeInTheDocument()
    expect(screen.getByTestId('welcome-prompt-perf')).toBeInTheDocument()
    expect(screen.queryByTestId('welcome-prompt-review')).toBeNull()

    // Shuffle -> Deck 3
    fireEvent.click(screen.getByTestId('welcome-prompt-shuffle'))
    expect(screen.getByTestId('welcome-prompt-api')).toBeInTheDocument()
    expect(screen.getByTestId('welcome-prompt-goal')).toBeInTheDocument()

    // Shuffle -> wraps back to Deck 1
    fireEvent.click(screen.getByTestId('welcome-prompt-shuffle'))
    expect(screen.getByTestId('welcome-prompt-review')).toBeInTheDocument()
  })
})
