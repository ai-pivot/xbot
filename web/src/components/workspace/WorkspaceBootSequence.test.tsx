import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import '@testing-library/jest-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/providers/i18n'
import { BOOT_SESSION_KEY, WorkspaceBootSequence } from './WorkspaceBootSequence'

describe('WorkspaceBootSequence', () => {
  beforeEach(() => {
    sessionStorage.clear()
  })

  afterEach(() => {
    vi.useRealTimers()
  })

  it('skips automatically in test mode unless forceShow or replayNonce triggers', () => {
    const { rerender } = render(
      <I18nProvider>
        <WorkspaceBootSequence replayNonce={0} />
      </I18nProvider>,
    )

    expect(screen.queryByTestId('workspace-boot-sequence')).toBeNull()

    rerender(
      <I18nProvider>
        <WorkspaceBootSequence replayNonce={1} />
      </I18nProvider>,
    )

    expect(screen.getByTestId('workspace-boot-sequence')).toBeInTheDocument()
  })

  it('renders when forceShow is enabled and unmounts cleanly on click or timer completion', async () => {
    const onComplete = vi.fn()
    render(
      <I18nProvider>
        <WorkspaceBootSequence forceShow onComplete={onComplete} />
      </I18nProvider>,
    )

    const veil = screen.getByTestId('workspace-boot-sequence')
    expect(veil).toBeInTheDocument()
    expect(sessionStorage.getItem(BOOT_SESSION_KEY)).toBe('1')

    fireEvent.click(veil)
    await waitFor(
      () => {
        expect(screen.queryByTestId('workspace-boot-sequence')).toBeNull()
      },
      { timeout: 4000 },
    )
    await waitFor(
      () => {
        expect(onComplete).toHaveBeenCalledTimes(1)
      },
      { timeout: 4000 },
    )
  })

  it('auto-dismisses after the launch sequence timer completes', async () => {
    vi.useFakeTimers()
    render(
      <I18nProvider>
        <WorkspaceBootSequence forceShow />
      </I18nProvider>,
    )

    expect(screen.getByTestId('workspace-boot-sequence')).toBeInTheDocument()

    await act(async () => {
      vi.advanceTimersByTime(1500)
    })

    // Under fake timers, run remaining animation frames if AnimatePresence schedules exit ticks
    vi.useRealTimers()
    await waitFor(
      () => {
        expect(screen.queryByTestId('workspace-boot-sequence')).toBeNull()
      },
      { timeout: 4000 },
    )
  })
})
