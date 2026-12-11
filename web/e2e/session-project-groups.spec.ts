/**
 * V3 时间流会话列表 + 筛选菜单（按项目过滤 / 分组折叠持久化 / 全部折叠与展开）。
 *
 * 契约（真实浏览器里可验，对应 SessionViewBar V3 重构）：
 *   1. 默认时间流视图不渲染激活过滤条（session-view-bar 占 0px）；
 *   2. 打开筛选菜单（session-filter-menu-trigger）→ 按项目过滤（项目名 + 会话数，
 *      完整路径在 title）→ 仅显示该项目会话并展示可清除的过滤胶囊；清除后恢复全量；
 *   3. 时间分组可点组头折叠，且刷新后保持折叠（localStorage 持久化）；
 *   4. 筛选菜单内的「全部折叠 / 全部展开」一次改所有组。
 */
import { test, expect, type Browser, type Page } from '@playwright/test'

const BASE = process.env.E2E_BASE_URL || 'http://localhost:5199'

const NOW = new Date().toISOString()

/** 三个项目：proj-one（2 个会话）、proj-two（1 个）、无工作路径（1 个）。 */
const SESSIONS = [
  { chat_id: 'chat-a1', channel: 'web', label: 'A1', work_dir: '/home/user/proj-one', last_active: NOW },
  { chat_id: 'chat-a2', channel: 'web', label: 'A2', work_dir: '/home/user/proj-one', last_active: NOW },
  { chat_id: 'chat-b1', channel: 'web', label: 'B1', work_dir: '/home/user/proj-two', last_active: NOW },
  { chat_id: 'chat-c1', channel: 'web', label: 'C1', last_active: NOW },
]

const PROJECTS = [
  { work_dir: '/home/user/proj-one', count: 2 },
  { work_dir: '/home/user/proj-two', count: 1 },
]

async function newClient(browser: Browser): Promise<Page> {
  const page = await browser.newPage()

  // EventSource stub（与其它 spec 同款）：只保证「已连接」，不推事件。
  await page.addInitScript(() => {
    const listeners: Record<string, Set<(ev: MessageEvent) => void>> = {}
    class MockEventSource {
      readyState = 1
      onopen: ((ev: Event) => void) | null = null
      onerror: ((ev: Event) => void) | null = null
      constructor(public url: string) {
        setTimeout(() => this.onopen?.(new Event('open')), 0)
      }
      addEventListener(type: string, h: (ev: MessageEvent) => void) {
        ;(listeners[type] ||= new Set()).add(h)
      }
      removeEventListener(type: string, h: (ev: MessageEvent) => void) {
        listeners[type]?.delete(h)
      }
      close() {
        for (const k of Object.keys(listeners)) listeners[k].clear()
      }
    }
    ;(window as unknown as { EventSource: typeof MockEventSource }).EventSource = MockEventSource
  })

  await page.route('**/api/settings', (r) => r.fulfill({ json: { ok: true, data: {} } }))
  await page.route('**/api/auth/config', (r) => r.fulfill({ json: { ok: true, data: { invite_only: false } } }))
  await page.route('**/api/auth/login', (r) => r.fulfill({ json: { ok: true, data: { user_id: 'test' } } }))
  await page.route(/\/api\/(session-tree|sessions\/list)(\?|$)/, (r) => {
    const body = (r.request().postDataJSON() ?? {}) as { work_dir?: string }
    const filtered = body.work_dir ? SESSIONS.filter((s) => s.work_dir === body.work_dir) : SESSIONS
    return r.fulfill({
      json: {
        ok: true,
        data: { sessions: filtered, chats: filtered, orphan_subagents: [], projects: PROJECTS },
      },
    })
  })
  await page.route('**/api/history**', (r) =>
    r.fulfill({ json: { ok: true, data: { messages: [], chat_id: 'chat-a1', last_seq: 0, active_progress: null } } }),
  )
  await page.route('**/api/chats/*/switch**', (r) => r.fulfill({ json: { ok: true, data: {} } }))
  await page.route('**/api/session/status', (r) => r.fulfill({ json: { ok: true, data: { cwd: '/tmp' } } }))
  await page.route('**/api/sse**', (r) => r.fulfill({ status: 200, contentType: 'text/event-stream', body: '' }))
  await page.route('**/api/rpc', (r) => r.fulfill({ json: { ok: true, data: null } }))
  await page.route('**/api/queue/list', (r) => r.fulfill({ json: { ok: true, data: { items: [] } } }))

  await page.goto(`${BASE}/login`)
  await page.locator('input').first().fill('test')
  await page.locator('input[type="password"]').fill('test')
  await page.locator('button[type="submit"]').click()
  await expect(page.getByTestId('session-filter-menu-trigger')).toBeVisible({ timeout: 20_000 })
  return page
}

test('筛选菜单按项目过滤 + 时间分组折叠刷新后保持', async ({ browser }) => {
  const page = await newClient(browser)
  const panel = page.locator('[data-panel-id="core.sessions"]')

  // V3 默认时间流视图：无激活过滤时 session-view-bar 不占空间。
  await expect(page.getByTestId('session-view-bar')).toHaveCount(0)
  await expect(panel.getByText('A1', { exact: true })).toBeVisible()
  await expect(panel.getByText('B1', { exact: true })).toBeVisible()
  await expect(panel.getByText('C1', { exact: true })).toBeVisible()

  // 打开筛选菜单 → 选择 proj-one（显示项目名 + 会话数 2，title 为完整路径）。
  await page.getByTestId('session-filter-menu-trigger').click()
  const popover = page.getByTestId('session-filter-popover')
  await expect(popover).toBeVisible()
  const projOneBtn = popover.locator('button[title="/home/user/proj-one"]')
  await expect(projOneBtn).toContainText('proj-one')
  await expect(projOneBtn).toContainText('2')
  await expect(popover.locator('button[title="/home/user/proj-two"]')).toContainText('proj-two')
  await projOneBtn.click()

  // 激活项目过滤后：session-view-bar 与过滤胶囊出现，列表只剩 proj-one 的会话。
  await expect(page.getByTestId('session-view-bar')).toBeVisible()
  const pill = page.getByTestId('session-project-filter-pill')
  await expect(pill).toContainText('proj-one')
  await expect(panel.getByText('A1', { exact: true })).toBeVisible()
  await expect(panel.getByText('A2', { exact: true })).toBeVisible()
  await expect(panel.getByText('B1', { exact: true })).toHaveCount(0)
  await expect(panel.getByText('C1', { exact: true })).toHaveCount(0)

  // 清除项目过滤 → 恢复全部会话，session-view-bar 重新隐藏。
  await pill.locator('button').click()
  await expect(page.getByTestId('session-view-bar')).toHaveCount(0)
  await expect(panel.getByText('B1', { exact: true })).toBeVisible()
  await expect(panel.getByText('C1', { exact: true })).toBeVisible()

  // 点时间分组组头折叠 → 刷新后仍然保持折叠（localStorage 持久化）。
  const todayHeader = panel.locator('button[data-group-header="today"]')
  await expect(todayHeader).toHaveAttribute('aria-expanded', 'true')
  await todayHeader.click()
  await expect(todayHeader).toHaveAttribute('aria-expanded', 'false')
  await expect(panel.getByText('A1', { exact: true })).toHaveCount(0)

  await page.reload()
  await expect(page.getByTestId('session-filter-menu-trigger')).toBeVisible({ timeout: 20_000 })
  await expect(panel.locator('button[data-group-header="today"]')).toHaveAttribute('aria-expanded', 'false')
  await expect(panel.getByText('A1', { exact: true })).toHaveCount(0)

  // 再点一次 → 展开。
  await panel.locator('button[data-group-header="today"]').click()
  await expect(panel.getByText('A1', { exact: true })).toBeVisible()
})

test('「全部折叠 / 全部展开」一次改所有组', async ({ browser }) => {
  const page = await newClient(browser)
  const panel = page.locator('[data-panel-id="core.sessions"]')
  await expect(panel.getByText('A1', { exact: true })).toBeVisible()

  await page.getByTestId('session-filter-menu-trigger').click()
  const collapseAll = page.getByTestId('session-collapse-all')
  await expect(collapseAll).toBeVisible()
  await collapseAll.click()

  // 所有组都折叠。
  await expect(panel.getByText('A1', { exact: true })).toHaveCount(0)
  await expect(panel.getByText('B1', { exact: true })).toHaveCount(0)
  await expect(panel.getByText('C1', { exact: true })).toHaveCount(0)

  // 再次打开菜单 → 按钮此时是「全部展开」→ 点击恢复。
  await page.getByTestId('session-filter-menu-trigger').click()
  await page.getByTestId('session-collapse-all').click()
  await expect(panel.getByText('A1', { exact: true })).toBeVisible()
  await expect(panel.getByText('C1', { exact: true })).toBeVisible()
})
