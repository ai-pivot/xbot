/**
 * SessionViewBar & SessionFilterMenu — V3 时间流极简过滤控件测试。
 */
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'
import '@testing-library/jest-dom'

import { renderWithProviders } from '@/test-utils'
import { SessionFilterMenu, SessionViewBar } from './SessionViewBar'

const spies = vi.hoisted(() => ({
  setGroupsCollapsed: vi.fn(),
  setWorkDirFilter: vi.fn(),
  setArchivedView: vi.fn(),
  state: {
    collapsed: new Set<string>(),
    workDirFilter: '',
    archivedView: 'exclude' as 'exclude' | 'only',
    archivedCount: 2,
    projects: [{ workDir: '/home/smith/src/xbot-exp', count: 5 }],
  },
}))

vi.mock('@/hooks/useSessionStore', () => ({
  useSessionStore: () => ({
    category: 'time',
    sessions: [],
    collapsedGroups: spies.state.collapsed,
    setGroupsCollapsed: spies.setGroupsCollapsed,
    workDirFilter: spies.state.workDirFilter,
    setWorkDirFilter: spies.setWorkDirFilter,
    archivedView: spies.state.archivedView,
    setArchivedView: spies.setArchivedView,
    archivedCount: spies.state.archivedCount,
    projects: spies.state.projects,
  }),
}))

beforeEach(() => {
  spies.state.collapsed = new Set<string>()
  spies.state.workDirFilter = ''
  spies.state.archivedView = 'exclude'
  spies.setGroupsCollapsed.mockClear()
  spies.setWorkDirFilter.mockClear()
  spies.setArchivedView.mockClear()
})

describe('SessionViewBar (V3 time-only stream)', () => {
  it('renders nothing (0px) when no project or archive filter is active', () => {
    const { container } = renderWithProviders(<SessionViewBar groupKeys={['today']} />)
    expect(container.firstChild).toBeNull()
    expect(screen.queryByTestId('session-category-path')).toBeNull()
  })

  it('shows dismissible filter chip when workDirFilter is active', () => {
    spies.state.workDirFilter = '/home/smith/src/xbot-exp'
    renderWithProviders(<SessionViewBar groupKeys={['today']} />)
    expect(screen.getByTestId('session-project-filter-pill')).toHaveTextContent('xbot-exp')
  })

  it('SessionFilterMenu collapses all time-bucket groups via popover', () => {
    renderWithProviders(<SessionFilterMenu groupKeys={['pinned', 'today']} />)
    fireEvent.click(screen.getByTestId('session-filter-menu-trigger'))
    fireEvent.click(screen.getByTestId('session-collapse-all'))
    expect(spies.setGroupsCollapsed).toHaveBeenCalledWith(['time:pinned', 'time:today'], true)
  })

  it('SessionFilterMenu expands all groups when already collapsed', () => {
    spies.state.collapsed = new Set(['time:pinned', 'time:today'])
    renderWithProviders(<SessionFilterMenu groupKeys={['pinned', 'today']} />)
    fireEvent.click(screen.getByTestId('session-filter-menu-trigger'))
    fireEvent.click(screen.getByTestId('session-collapse-all'))
    expect(spies.setGroupsCollapsed).toHaveBeenCalledWith(['time:pinned', 'time:today'], false)
  })
})
