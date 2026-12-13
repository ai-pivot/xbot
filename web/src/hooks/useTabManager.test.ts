import { act, renderHook } from '@testing-library/react'
import { describe, expect, it } from 'vitest'

import {
  filterAgentPanels,
  groupCloseTargets,
  tabLogicalKey,
  tabLogicalKeyFromParams,
  useTabManager,
} from './useTabManager'

function agentPanel(id: string) {
  return { id, params: { type: 'agent', closable: false }, contentComponent: 'agent' }
}
function workPanel(id: string, type = 'file') {
  return { id, params: { type }, contentComponent: type }
}

describe('filterAgentPanels', () => {
  it('returns layout unchanged when there is no agent panel', () => {
    const layout = {
      grid: { root: { type: 'leaf', data: { views: ['a'], activeView: 'a', id: 'g' } } },
      panels: { a: workPanel('a') },
    }
    expect(filterAgentPanels(layout)).toBe(layout)
  })

  it('removes agent panels from the panels map and leaf group views', () => {
    const layout = {
      grid: { root: { type: 'leaf', data: { views: ['agent', 'work'], activeView: 'work', id: 'g' } } },
      panels: { agent: agentPanel('agent'), work: workPanel('work') },
    }
    const out = filterAgentPanels(layout) as {
      grid: { root: { data: { views: string[] } } }
      panels: Record<string, unknown>
    }
    expect(out.grid.root.data.views).toEqual(['work'])
    expect(Object.keys(out.panels)).toEqual(['work'])
  })

  it('drops an empty group but keeps the root a branch (dockview fromJSON invariant)', () => {
    const layout = {
      grid: {
        root: {
          type: 'branch',
          data: [
            { type: 'leaf', data: { views: ['agent1'], activeView: 'agent1', id: 'g1' } },
            { type: 'leaf', data: { views: ['work'], activeView: 'work', id: 'g2' } },
          ],
        },
      },
      panels: { agent1: agentPanel('agent1'), work: workPanel('work') },
    }
    const out = filterAgentPanels(layout) as { grid: { root: { type: string; data: unknown[] } } }
    // dockview's fromJSON asserts "root must be of type branch" — the root may
    // NEVER be promoted to its single child (a leaf root crashes every restore).
    expect(out.grid.root.type).toBe('branch')
    expect(out.grid.root.data).toHaveLength(1)
    expect((out.grid.root.data[0] as { data: { views: string[] } }).data.views).toEqual(['work'])
  })

  it('keeps a nested single-child branch as a branch (no child promotion anywhere)', () => {
    const layout = {
      grid: {
        root: {
          type: 'branch',
          data: [
            {
              type: 'branch',
              data: [{ type: 'leaf', data: { views: ['agent1'], activeView: 'agent1', id: 'g1' } }],
            },
            { type: 'leaf', data: { views: ['work'], activeView: 'work', id: 'g2' } },
          ],
        },
      },
      panels: { agent1: agentPanel('agent1'), work: workPanel('work') },
    }
    const out = filterAgentPanels(layout) as {
      grid: { root: { type: string; data: { type: string; data: unknown[] }[] } }
    }
    // The emptied nested branch is removed; the surviving single leaf stays a
    // child of the root branch — structure is only ever pruned, never promoted.
    expect(out.grid.root.type).toBe('branch')
    expect(out.grid.root.data).toHaveLength(1)
    expect(out.grid.root.data[0].type).toBe('leaf')
  })

  it('returns null when every panel is filtered out', () => {
    const layout = {
      grid: {
        root: {
          type: 'branch',
          data: [{ type: 'leaf', data: { views: ['agent1'], activeView: 'agent1', id: 'g1' } }],
        },
      },
      panels: { agent1: agentPanel('agent1') },
    }
    // A layout whose grid tree is fully pruned has no restorable structure —
    // emitting `{ grid: { root: null } }` would crash fromJSON just like a leaf root.
    expect(filterAgentPanels(layout)).toBeNull()
  })

  it('keeps nested branch when multiple non-agent groups survive', () => {
    const layout = {
      grid: {
        root: {
          type: 'branch',
          data: [
            { type: 'leaf', data: { views: ['w1'], activeView: 'w1', id: 'g1' } },
            { type: 'leaf', data: { views: ['w2'], activeView: 'w2', id: 'g2' } },
          ],
        },
      },
      panels: { w1: workPanel('w1'), w2: workPanel('w2') },
    }
    const out = filterAgentPanels(layout) as { grid: { root: { type: string; data: unknown[] } } }
    expect(out.grid.root.type).toBe('branch')
    expect(out.grid.root.data).toHaveLength(2)
  })
})

describe('tabLogicalKey: plugin view tabs', () => {
  it('dynamic instances (openViewTab with key) dedup by viewKey — same view id opens MULTIPLE tabs', () => {
    // 两个不同文件各开一个 diff tab（同一 viewId，不同 key）
    expect(
      tabLogicalKey({
        type: 'plugin',
        data: { viewId: 'xbot.git-fancy.diff', viewKey: 'git-diff:worktree:src/a.go' },
      }),
    ).toBe('plugin-view:git-diff:worktree:src/a.go')
    expect(
      tabLogicalKey({
        type: 'plugin',
        data: { viewId: 'xbot.git-fancy.diff', viewKey: 'git-diff:worktree:src/b.go' },
      }),
    ).toBe('plugin-view:git-diff:worktree:src/b.go')
  })

  it('static views (no viewKey) dedup by viewId', () => {
    expect(
      tabLogicalKey({ type: 'plugin', data: { viewId: 'xbot.git-fancy.panel' } }),
    ).toBe('plugin:xbot.git-fancy.panel')
  })

  it('params mirror: tabLogicalKeyFromParams reads viewKey first', () => {
    expect(
      tabLogicalKeyFromParams({ type: 'plugin', viewId: 'v', viewKey: 'k', tabId: 't', title: '', closable: true }),
    ).toBe('plugin-view:k')
    expect(
      tabLogicalKeyFromParams({ type: 'plugin', viewId: 'v', tabId: 't', title: '', closable: true }),
    ).toBe('plugin:v')
  })
})

describe('groupCloseTargets (tab 右键菜单批量关闭目标)', () => {
  // [A(不可关), B, C(self), D, E(不可关)] —— A/E 模拟常驻 tab（closable=false）。
  const tabs = [
    { tabId: 'A', closable: false },
    { tabId: 'B', closable: true },
    { tabId: 'C', closable: true },
    { tabId: 'D', closable: true },
    { tabId: 'E', closable: false },
  ]

  it('left：self 之前的可关 tab（常驻 tab 跳过）', () => {
    expect(groupCloseTargets(tabs, 'C', 'left')).toEqual(['B'])
  })

  it('right：self 之后的可关 tab（常驻 tab 跳过）', () => {
    expect(groupCloseTargets(tabs, 'C', 'right')).toEqual(['D'])
  })

  it('others：除 self 外全部可关 tab', () => {
    expect(groupCloseTargets(tabs, 'C', 'others')).toEqual(['B', 'D'])
  })

  it('all：全部可关 tab（含 self；常驻 tab 永不关闭）', () => {
    expect(groupCloseTargets(tabs, 'C', 'all')).toEqual(['B', 'C', 'D'])
  })

  it('边界：self 是第一个/最后一个 → left/right 为空；常驻 tab 全组 → 全空', () => {
    expect(groupCloseTargets(tabs, 'A', 'left')).toEqual([])
    expect(groupCloseTargets(tabs, 'E', 'right')).toEqual([])
    const allPinned = [
      { tabId: 'X', closable: false },
      { tabId: 'Y', closable: false },
    ]
    expect(groupCloseTargets(allPinned, 'X', 'all')).toEqual([])
    expect(groupCloseTargets(allPinned, 'X', 'others')).toEqual([])
  })

  it('未知 tabId（不在组内）→ 空结果', () => {
    expect(groupCloseTargets(tabs, 'Z', 'all')).toEqual([])
  })
})

/**
 * 认领「未绑定会话的引导占位 agent tab」—— 2026-09-16「切会话后同一 user 行
 * 重复渲染」根因修复的一半。
 *
 * 现象（e2e 实测 + DOM 铁证）：切到 S2 后 `hello from S2` 命中 **2 个**元素，
 * 两行的 `data-message-id` 完全相同（`db-3` / `turn-202-c`），且 `/api/history`
 * 对 chat-2 被拉**两次** —— 不是 reducer 重复造行，而是**同一会话被两个 agent
 * 面板渲染**：seed 建的无 sessionId 占位 tab 用 `params.sessionId ?? activeSession`
 * 解析会话（跟随 activeSession），侧栏点击又为同一会话新开 session tab；agent
 * tab 是 `renderer='always'`（常驻 DOM）⇒ 整棵消息列表 + SSE 双订阅。
 *
 * 契约：为会话打开 agent tab 时若存在未绑定会话的占位 tab ⇒ **会话绑到它身上**
 * （不新建第二个面板）；不同会话仍各自开面板。
 */
describe('openTab: 认领未绑定会话的占位 agent tab', () => {
  interface FakePanel {
    id: string
    params: Record<string, unknown>
    update: (p: { params: Record<string, unknown> }) => void
    api: { setActive: () => void; setTitle: (t: string) => void }
  }

  function makeApi() {
    const panels: FakePanel[] = []
    const titles: string[] = []
    const state = { activePanel: undefined as FakePanel | undefined }
    const api = {
      panels,
      get activePanel() {
        return state.activePanel
      },
      onDidAddPanel: () => ({ dispose: () => {} }),
      onDidRemovePanel: () => ({ dispose: () => {} }),
      onDidActivePanelChange: () => ({ dispose: () => {} }),
      addPanel: (opts: { id: string; params: Record<string, unknown> }) => {
        const panel: FakePanel = {
          id: opts.id,
          params: opts.params,
          update: (p) => {
            panel.params = p.params
          },
          api: {
            setActive: () => {
              state.activePanel = panel
            },
            setTitle: (t: string) => {
              titles.push(t)
            },
          },
        }
        panels.push(panel)
        return panel
      },
      getPanel: (id: string) => panels.find((p) => p.id === id),
      toJSON: () => ({}),
      fromJSON: () => {},
    }
    return { api, panels, titles }
  }

  it('会话 tab 复用占位面板（绝不产生第二个渲染同一会话的面板）', () => {
    const { result } = renderHook(() => useTabManager())
    const { api, panels, titles } = makeApi()
    act(() => result.current.bindApi(api as never))

    // seed：无 sessionId 的引导占位 tab（DockviewContainer 在"还没有已知会话"时建）
    act(() => {
      result.current.openTab({ type: 'agent', title: 'Agent', icon: 'bot', closable: true })
    })
    expect(panels).toHaveLength(1)
    expect(panels[0].params.sessionId).toBeUndefined()

    // 点击会话 ⇒ 会话绑到占位 tab 上（而不是再开一个面板渲染同一会话）
    let tabId = ''
    act(() => {
      tabId = result.current.openTab({
        type: 'agent',
        title: 'S1',
        icon: 'bot',
        closable: true,
        data: { filePath: 'chat-1', channel: 'web' },
      })
    })
    expect(panels).toHaveLength(1)
    expect(panels[0].params.sessionId).toBe('chat-1')
    expect(panels[0].params.title).toBe('S1')
    expect(titles).toContain('S1')
    expect(tabId).toBeTruthy()
  })

  it('不同会话仍各自开面板（认领只作用于未绑定会话的占位 tab）', () => {
    const { result } = renderHook(() => useTabManager())
    const { api, panels } = makeApi()
    act(() => result.current.bindApi(api as never))
    act(() => {
      result.current.openTab({ type: 'agent', title: 'Agent', icon: 'bot', closable: true })
    })
    act(() => {
      result.current.openTab({
        type: 'agent',
        title: 'S1',
        icon: 'bot',
        closable: true,
        data: { filePath: 'chat-1', channel: 'web' },
      })
    })
    act(() => {
      result.current.openTab({
        type: 'agent',
        title: 'S2',
        icon: 'bot',
        closable: true,
        data: { filePath: 'chat-2', channel: 'web' },
      })
    })
    // V3 单主对话舞台：切换主会话时原地复用主 agent 面板，绝不堆叠重复会话 tab
    expect(panels).toHaveLength(1)
    expect(panels.map((p) => p.params.sessionId)).toEqual(['chat-2'])
  })

  it('re-opening an open file tab updates initialLine/initialHighlight/revealNonce without duplicating the tab', () => {
    const { result } = renderHook(() => useTabManager())
    const panels: Array<{
      id: string
      group?: { id: string; panels: unknown[] }
      params: Record<string, unknown>
      update: (p: { params: Record<string, unknown> }) => void
      api: { setActive: () => void; setTitle: (t: string) => void; moveTo: (o: unknown) => void }
    }> = []
    const g1 = { id: 'g1', panels }
    const fakeApi = {
      panels,
      groups: [g1],
      activePanel: undefined as unknown,
      onDidAddPanel: () => ({ dispose: () => {} }),
      onDidRemovePanel: () => ({ dispose: () => {} }),
      onDidActivePanelChange: () => ({ dispose: () => {} }),
      addPanel: (opts: { id: string; params: Record<string, unknown> }) => {
        const panel = {
          id: opts.id,
          group: g1,
          params: opts.params,
          update: (p: { params: Record<string, unknown> }) => {
            panel.params = p.params
          },
          api: {
            setActive: () => { fakeApi.activePanel = panel },
            setTitle: () => {},
            moveTo: () => {},
          },
        }
        panels.push(panel)
        return panel
      },
      getPanel: (id: string) => panels.find((p) => p.id === id),
      toJSON: () => ({}),
      fromJSON: () => {},
    }
    act(() => result.current.bindApi(fakeApi as never))

    let t1 = ''
    act(() => {
      t1 = result.current.openTab({
        type: 'file',
        title: 'a.go',
        icon: 'file',
        closable: true,
        data: { filePath: 'pkg/a.go', initialLine: 10, initialHighlight: { startLine: 10 }, revealNonce: 1 },
      })
    })
    expect(panels).toHaveLength(1)
    expect(panels[0].params.initialLine).toBe(10)

    let t2 = ''
    act(() => {
      t2 = result.current.openTab({
        type: 'file',
        title: 'a.go',
        icon: 'file',
        closable: true,
        data: { filePath: 'pkg/a.go', initialLine: 42, initialHighlight: { startLine: 42, endLine: 48 }, revealNonce: 2 },
      })
    })
    expect(t2).toBe(t1)
    expect(panels).toHaveLength(1)
    expect(panels[0].params.initialLine).toBe(42)
    expect(panels[0].params.initialHighlight).toEqual({ startLine: 42, endLine: 48 })
    expect(panels[0].params.revealNonce).toBe(2)
  })

  it('splitRight reuses an existing right-hand work group instead of opening N columns', () => {
    const { result } = renderHook(() => useTabManager())
    type FakeGroup = { id: string; panels: unknown[] }
    const g1: FakeGroup = { id: 'g1', panels: [] }
    const g2: FakeGroup = { id: 'g2', panels: [] }
    const groups: FakeGroup[] = [g1]
    const panels: Array<{
      id: string
      group: FakeGroup
      params: Record<string, unknown>
      update: (p: { params: Record<string, unknown> }) => void
      api: { setActive: () => void; setTitle: () => void; moveTo: (o: { group?: FakeGroup; position?: string }) => void }
    }> = []
    const moveCalls: Array<{ panelId: string; targetGroupId?: string; position?: string }> = []
    const fakeApi = {
      panels,
      groups,
      activePanel: undefined as unknown,
      onDidAddPanel: () => ({ dispose: () => {} }),
      onDidRemovePanel: () => ({ dispose: () => {} }),
      onDidActivePanelChange: () => ({ dispose: () => {} }),
      addPanel: (opts: { id: string; params: Record<string, unknown> }) => {
        const panel = {
          id: opts.id,
          group: g1,
          params: opts.params,
          update: (p: { params: Record<string, unknown> }) => { panel.params = p.params },
          api: {
            setActive: () => { fakeApi.activePanel = panel },
            setTitle: () => {},
            moveTo: (o: { group?: FakeGroup; position?: string }) => {
              moveCalls.push({ panelId: panel.id, targetGroupId: o.group?.id, position: o.position })
              if (o.position === 'right') {
                if (!groups.includes(g2)) groups.push(g2)
                panel.group = g2
                g1.panels = g1.panels.filter((x) => x !== panel)
                g2.panels.push(panel)
              } else if (o.position === 'center' && o.group) {
                panel.group.panels = panel.group.panels.filter((x) => x !== panel)
                panel.group = o.group
                o.group.panels.push(panel)
              }
            },
          },
        }
        panels.push(panel)
        g1.panels.push(panel)
        return panel
      },
      getPanel: (id: string) => panels.find((p) => p.id === id),
      toJSON: () => ({}),
      fromJSON: () => {},
    }
    act(() => result.current.bindApi(fakeApi as never))

    let f1 = ''
    let f2 = ''
    act(() => {
      result.current.openTab({ type: 'agent', title: 'Agent', icon: 'bot', closable: false })
      f1 = result.current.openTab({ type: 'file', title: 'a.ts', icon: 'file', closable: true, data: { filePath: 'a.ts' } })
      f2 = result.current.openTab({ type: 'file', title: 'b.ts', icon: 'file', closable: true, data: { filePath: 'b.ts' } })
    })

    act(() => result.current.splitRight(f1))
    expect(groups).toHaveLength(2)
    expect(moveCalls[0].position).toBe('right')

    act(() => result.current.splitRight(f2))
    expect(groups).toHaveLength(2)
    expect(moveCalls[1]).toEqual({ panelId: `dv-${f2}`, targetGroupId: 'g2', position: 'center' })
  })

  it('closable: true main agent panel does not poison rightGroupPanelIdRef so splitCompanion opens direction right', () => {
    const { result } = renderHook(() => useTabManager())
    const g1 = { id: 'g1', panels: [] as unknown[] }
    const g2 = { id: 'g2', panels: [] as unknown[] }
    const addListeners: Array<() => void> = []
    const addCalls: Array<{ id: string; position?: { referencePanel: string; direction: string } }> = []
    const panels: Array<{
      id: string
      group: { id: string; panels: unknown[] }
      params: Record<string, unknown>
      update: (p: { params: Record<string, unknown> }) => void
      api: { setActive: () => void; setTitle: () => void }
    }> = []
    const fakeApi = {
      panels,
      groups: [g1],
      activePanel: undefined as unknown,
      onDidAddPanel: (cb: () => void) => {
        addListeners.push(cb)
        return { dispose: () => {} }
      },
      onDidRemovePanel: () => ({ dispose: () => {} }),
      onDidActivePanelChange: () => ({ dispose: () => {} }),
      addPanel: (opts: {
        id: string
        params: Record<string, unknown>
        position?: { referencePanel: string; direction: string }
      }) => {
        addCalls.push({ id: opts.id, position: opts.position })
        const group = opts.position?.direction === 'right' ? g2 : g1
        const panel = {
          id: opts.id,
          group,
          params: opts.params,
          update: (p: { params: Record<string, unknown> }) => { panel.params = p.params },
          api: {
            setActive: () => { fakeApi.activePanel = panel },
            setTitle: () => {},
          },
        }
        panels.push(panel)
        group.panels.push(panel)
        for (const cb of addListeners) cb()
        return panel
      },
      getPanel: (id: string) => panels.find((p) => p.id === id),
      toJSON: () => ({}),
      fromJSON: () => {},
    }
    act(() => result.current.bindApi(fakeApi as never))

    // Seed a closable:true primary agent session (mirrors DockviewContainer initialization)
    act(() => {
      result.current.openTab({
        type: 'agent',
        title: 'Root',
        icon: 'bot',
        closable: true,
        data: { filePath: 'root-chat', channel: 'web' },
      })
    })
    expect(panels).toHaveLength(1)

    // Opening a splitCompanion agent panel MUST split right rather than opening 'within' g1
    act(() => {
      result.current.openTab({
        type: 'agent',
        title: 'Fork 1',
        icon: 'bot',
        closable: true,
        data: { filePath: 'fork-1', channel: 'web', splitCompanion: true },
      })
    })
    expect(panels).toHaveLength(2)
    expect(addCalls[1].position).toEqual({ referencePanel: panels[0].id, direction: 'right' })
  })

  it('splitRight after openTab(background) keeps the panel in its right group without moving it back to mainGroup', () => {
    const { result } = renderHook(() => useTabManager())
    type G = { id: string; panels: unknown[] }
    const gLeft: G = { id: 'gLeft', panels: [] }
    const gRight: G = { id: 'gRight', panels: [] }
    const groups: G[] = [gLeft]
    const panels: Array<{
      id: string
      group: G
      params: Record<string, unknown>
      update: (p: { params: Record<string, unknown> }) => void
      api: { setActive: () => void; setTitle: () => void; moveTo: (o: { group: G; position: string }) => void }
    }> = []
    const moveToCalls: Array<{ panelId: string; targetGroup: string; position: string }> = []

    const fakeApi = {
      panels,
      groups,
      activePanel: undefined as unknown,
      onDidAddPanel: () => ({ dispose: () => {} }),
      onDidRemovePanel: () => ({ dispose: () => {} }),
      onDidActivePanelChange: () => ({ dispose: () => {} }),
      addPanel: (opts: { id: string; params: Record<string, unknown>; position?: { direction: string } }) => {
        const group = opts.position?.direction === 'right' ? gRight : gLeft
        if (group === gRight && !groups.includes(gRight)) groups.push(gRight)
        const panel = {
          id: opts.id,
          group,
          params: opts.params,
          update: (p: { params: Record<string, unknown> }) => { panel.params = p.params },
          api: {
            setActive: () => { fakeApi.activePanel = panel },
            setTitle: () => {},
            moveTo: (o: { group: G; position: string }) => {
              moveToCalls.push({ panelId: panel.id, targetGroup: o.group.id, position: o.position })
              panel.group = o.group
            },
          },
        }
        panels.push(panel)
        group.panels.push(panel)
        return panel
      },
      getPanel: (id: string) => panels.find((p) => p.id === id),
      toJSON: () => ({}),
      fromJSON: () => {},
    }
    act(() => result.current.bindApi(fakeApi as never))

    act(() => {
      result.current.openTab({
        type: 'agent',
        title: 'Main Chat',
        icon: 'bot',
        closable: true,
        data: { filePath: 'main-chat', channel: 'web' },
      })
    })
    let bgTabId = ''
    act(() => {
      bgTabId = result.current.openTab({
        type: 'background',
        title: 'Task Log',
        icon: 'background',
        closable: true,
        data: { taskID: 'bg_1' },
      })
    })
    expect(panels[1].group.id).toBe('gRight')

    act(() => {
      result.current.splitRight(bgTabId)
    })
    expect(moveToCalls).toEqual([])
    expect(panels[1].group.id).toBe('gRight')
  })
})