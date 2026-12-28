import { fireEvent, render, screen } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'

import { SystemEventCard } from './SystemEventCard'
import { WorkspaceActionsContext, type WorkspaceActions } from '@/workspace/workspaceActions'
import { ToolSessionContext } from './ToolSessionContext'
import type { NotificationEnvelope } from '@/types/shared'

function renderWithWorkspace(ui: React.ReactElement, openBackgroundTask = vi.fn(() => true)) {
  const actions: WorkspaceActions = {
    hasOpener: true,
    openFile: vi.fn(() => true),
    openDiff: vi.fn(() => true),
    openReview: vi.fn(() => true),
    openBackgroundTask,
  }
  return {
    openBackgroundTask,
    ...render(
      <WorkspaceActionsContext.Provider value={actions}>
        <ToolSessionContext.Provider value={{ channel: 'web', chatID: 'web-4' }}>
          {ui}
        </ToolSessionContext.Provider>
      </WorkspaceActionsContext.Provider>,
    ),
  }
}

describe('SystemEventCard', () => {
  it('renders single bg_task collapsed by default, expands log well on click, and opens split task tab', () => {
    const env: NotificationEnvelope = {
      schema: 'xbot.notification/v1',
      items: [
        {
          kind: 'bg_task',
          id: 'bg_9f2a',
          title: '后台任务完成',
          task: 'go test -race ./agent/...',
          status: 'done',
          exit_code: 0,
          elapsed_ms: 4200,
          output: 'PASS\nok  xbot/agent 4.2s',
        },
      ],
    }

    const { openBackgroundTask } = renderWithWorkspace(<SystemEventCard envelope={env} />)

    expect(screen.getByText('后台任务完成')).toBeTruthy()
    expect(screen.getByText('go test -race ./agent/...')).toBeTruthy()
    expect(screen.getByText('exit 0')).toBeTruthy()
    expect(screen.getByText('4.2s')).toBeTruthy()
    expect(screen.getByText('完成')).toBeTruthy()
    // Default collapsed: details hidden
    expect(screen.queryByTestId('system-event-details')).toBeNull()

    // Clicking "查看任务" opens BackgroundPanel without toggling collapse
    fireEvent.click(screen.getByTestId('system-event-open-task'))
    expect(openBackgroundTask).toHaveBeenCalledWith(
      expect.objectContaining({
        taskID: 'bg_9f2a',
        command: 'go test -race ./agent/...',
        channel: 'web',
        chatID: 'web-4',
        split: true,
      }),
    )
    expect(screen.queryByTestId('system-event-details')).toBeNull()

    // Clicking row expands recessed monospace log well
    fireEvent.click(screen.getByText('后台任务完成'))
    expect(screen.getByTestId('system-event-details')).toBeTruthy()
    expect(screen.getByText(/ok\s+xbot\/agent 4\.2s/)).toBeTruthy()
  })

  it('renders multi-item batch as inset-grouped 异步事件 ledger with independent expansion', () => {
    const env: NotificationEnvelope = {
      schema: 'xbot.notification/v1',
      items: [
        {
          kind: 'subagent',
          id: 'sub-1',
          title: '子代理完成',
          role: 'research',
          instance: 'inst-2',
          status: 'done',
          elapsed_ms: 12000,
          output: 'Found 3 matching files',
        },
        {
          kind: 'cron',
          id: 'cron-1',
          title: '定时任务',
          message: '每日巡检已完成',
        },
      ],
    }

    renderWithWorkspace(<SystemEventCard envelope={env} />)

    expect(screen.getByText('异步事件 · 2')).toBeTruthy()
    expect(screen.getByText('research/inst-2')).toBeTruthy()
    expect(screen.getByText('每日巡检已完成')).toBeTruthy()
    expect(screen.queryByTestId('system-event-details')).toBeNull()

    // Expand only the first row
    fireEvent.click(screen.getByText('research/inst-2'))
    expect(screen.getAllByTestId('system-event-details')).toHaveLength(1)
    expect(screen.getByText('Found 3 matching files')).toBeTruthy()
  })

  it('renders single interrupt as right-biased neutral 补充 pill', () => {
    const env: NotificationEnvelope = {
      schema: 'xbot.notification/v1',
      items: [
        {
          kind: 'interrupt',
          id: 'int-1',
          title: '用户补充',
          message: '顺便把 auth.go 也检查一下',
        },
      ],
    }

    renderWithWorkspace(<SystemEventCard envelope={env} />)
    expect(screen.getByTestId('system-event-interject')).toBeTruthy()
    expect(screen.getByText('补充')).toBeTruthy()
    expect(screen.getByText('顺便把 auth.go 也检查一下')).toBeTruthy()
  })

  it('gracefully parses fallback raw <task-notification> XML for legacy rows', () => {
    renderWithWorkspace(
      <SystemEventCard fallbackContent={'<task-notification type="cron" id="c1">\n⏰ daily check\n</task-notification>'} />,
    )
    expect(screen.getByText('定时任务')).toBeTruthy()
    expect(screen.getByText('⏰ daily check')).toBeTruthy()
  })

  it('renders structured AskAnswerCard with selected chips, question title, and optional note (never raw [Decision:] text)', () => {
    const env: NotificationEnvelope = {
      schema: 'xbot.notification/v1',
      items: [
        {
          kind: 'ask_answer',
          id: 'ask_1',
          title: 'v4 已就绪，但 E2B worker FD 耗尽',
          mode: 'single',
          status: 'answered',
          selected: ['先用 docker 后端跑一版 v4 评测'],
          note: '保留容器日志',
        },
      ],
    }

    renderWithWorkspace(
      <SystemEventCard
        envelope={env}
        fallbackContent="[Decision: v4 已就绪]\nSelected: 先用 docker 后端跑一版 v4 评测"
      />,
    )
    expect(screen.getByTestId('system-event-ask-answer')).toBeTruthy()
    expect(screen.getByText('已决策')).toBeTruthy()
    expect(screen.getByText('v4 已就绪，但 E2B worker FD 耗尽')).toBeTruthy()
    expect(screen.getByTestId('ask-answer-option-chip').textContent).toContain('先用 docker 后端跑一版 v4 评测')
    expect(screen.getByTestId('ask-answer-note').textContent).toContain('保留容器日志')
    expect(screen.queryByText(/\[Decision:/)).toBeNull()
  })

  it('renders compact single-line confirmed pill for confirm-only ask_answer', () => {
    const env: NotificationEnvelope = {
      schema: 'xbot.notification/v1',
      items: [
        {
          kind: 'ask_answer',
          id: 'ask_2',
          title: '确认部署到生产环境',
          mode: 'confirm',
          status: 'confirmed',
        },
      ],
    }

    renderWithWorkspace(<SystemEventCard envelope={env} />)
    expect(screen.getByTestId('system-event-ask-answer')).toBeTruthy()
    expect(screen.getByText('已确认')).toBeTruthy()
    expect(screen.getByText('确认部署到生产环境')).toBeTruthy()
    expect(screen.queryByTestId('ask-answer-selected-list')).toBeNull()
  })
})
