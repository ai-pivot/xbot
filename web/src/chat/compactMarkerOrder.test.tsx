import { fireEvent, screen } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import '@testing-library/jest-dom'

import { CompactionDivider } from '@/components/agent/CompactionDivider'
import { TurnBody } from '@/components/agent/TurnBody'
import { deriveRows } from '@/chat/derive'
import { historyToReplaced, rowsToChatMessages } from '@/chat/integrate'
import { normalizeEvent } from '@/chat/normalize'
import { reduce } from '@/chat/reduce'
import { initialChatState } from '@/chat/types'
import { renderWithProviders } from '@/test-utils'
import type { ChatMessage, WebCompaction, WebIteration } from '@/types/shared'

/**
 * 重新设计（2026-09-26 用户：「如果真的是在一个 turn 中间压缩的，应该插在 Iter
 * 中间，跟 Iter 同级渲染，类似 Cursor 的 context summarized」）。
 *
 * 压缩由后端在 LLM 请求前触发 ⇒ 恒在迭代边界 ⇒ 归属它所在的 turn，渲染在
 * **迭代之间**（不是独立的 between-turns 行）。老数据（无法定位迭代位置）回落为
 * standalone 行 —— 前端仍支持（基本兼容）。
 */
function iter(n: number, content: string): WebIteration {
  return { iteration: n, content, reasoning: '', tools: [], toolCount: 0 }
}

describe('turn 内压缩点（迭代之间内联渲染，Cursor 式）', () => {
  it('压缩点渲染在「对应迭代块之后」——afterIteration=1 ⇒ 落在迭代 1 块内、迭代 2 块外', () => {
    const compactions: WebCompaction[] = [
      { afterIteration: 1, content: '[Compacted context]\n\nsummary body' },
    ]
    const { container } = renderWithProviders(
      <TurnBody iterations={[iter(1, 'a'), iter(2, 'b')]} compactions={compactions} turnID={3} />,
    )
    const dividers = container.querySelectorAll('[data-testid="compaction-divider"]')
    expect(dividers.length, '压缩点必须渲染一次').toBe(1)
    // 位置：迭代 1 的块内（其后），迭代 2 的块内没有。
    expect(
      container.querySelector('[data-iter-id="1"] [data-testid="compaction-divider"]'),
      '压缩点必须紧跟在迭代 1 之后',
    ).toBeTruthy()
    expect(
      container.querySelector('[data-iter-id="2"] [data-testid="compaction-divider"]'),
    ).toBeFalsy()
    // Cursor 式文案存在。
    expect(container.textContent).toContain('Context compacted')
  })

  it('afterIteration=0 ⇒ 渲染在第一个迭代之前', () => {
    const compactions: WebCompaction[] = [{ afterIteration: 0, content: '[Compacted context]\n\ns' }]
    const { container } = renderWithProviders(
      <TurnBody iterations={[iter(1, 'a')]} compactions={compactions} turnID={3} />,
    )
    const divider = container.querySelector('[data-testid="compaction-divider"]')
    expect(divider, '压缩点必须存在').toBeTruthy()
    // 不在任何迭代块内（在迭代列表之前）。
    expect(divider!.closest('.iter-block')).toBeNull()
    expect(container.querySelector('[data-iter-id="1"] [data-testid="compaction-divider"]')).toBeFalsy()
  })

  it('无压缩点时完全不渲染分隔（零成本）', () => {
    const { container } = renderWithProviders(
      <TurnBody iterations={[iter(1, 'a'), iter(2, 'b')]} turnID={3} />,
    )
    expect(container.querySelector('[data-testid="compaction-divider"]')).toBeFalsy()
  })

  it('折叠（tool-only run 合并跳号）后压缩点仍落在最近的更早迭代块之后', () => {
    // 迭代 2..3 是连续 tool-only（会被 mergeToolRuns 合并到迭代 2 的块）；
    // 压缩点的 afterIteration=3 在原始列表里存在，但合并后只剩迭代号 2 —— 必须
    // 落到迭代 2 的块之后，绝不丢失。
    const iters: WebIteration[] = [
      iter(1, 'text-1'),
      {
        iteration: 2, content: '', reasoning: '', toolCount: 1,
        tools: [{ name: 'Shell', label: 'Shell', status: 'done', elapsedMs: 1, summary: '', detail: '', args: '{}', toolHints: '' }],
      },
      {
        iteration: 3, content: '', reasoning: '', toolCount: 1,
        tools: [{ name: 'Read', label: 'Read', status: 'done', elapsedMs: 1, summary: '', detail: '', args: '{}', toolHints: '' }],
      },
    ]
    const compactions: WebCompaction[] = [{ afterIteration: 3, content: '[Compacted context]\n\ns' }]
    const { container } = renderWithProviders(
      <TurnBody iterations={iters} compactions={compactions} turnID={3} />,
    )
    expect(container.querySelectorAll('[data-testid="compaction-divider"]').length, '压缩点绝不丢失').toBe(1)
    expect(container.querySelector('[data-iter-id="2"] [data-testid="compaction-divider"]')).toBeTruthy()
  })

  it('同锚点多条压缩全部渲染 —— 每条都是独立事件，禁止再引入 latest-wins 类去重', () => {
    // ⚠️ 历史教训（2026-10-14，用户亲报「修复完全错误」）：用户报「压缩分隔条堆一摞」时，
    // 曾误诊为「同锚点多次压缩 ⇒ latest-wins 只留最新一条」并改 map.set —— 完全错误。
    // 真实根因在后端：iteration_history.created_at 是 CURRENT_TIMESTAMP 写出的 **UTC 裸串**，
    // 读侧按本地时区解析 ⇒ 8 小时错位 ⇒ 压缩标记"晚于"全部 turn 时间线 ⇒ 后端
    // compactionAnchor 退化成「最后一个 turn + 其最大迭代号」⇒ 同窗全部分隔条堆到
    // 一处（判据：xbot 仓 channel/compaction_anchor_tz_test.go）。后端修复后每条
    // 压缩各自归位到真实发生的迭代边界，天然散开、不再堆叠。
    // 前端语义自始至终是：**一条分隔 = 一次真实发生的独立压缩，绝不丢、绝不去重**。
    const compactions: WebCompaction[] = [
      { afterIteration: 2, content: '[Compacted context]\n\nsummary-1' },
      { afterIteration: 2, content: '[Compacted context]\n\nsummary-2' },
      { afterIteration: 2, content: '[Compacted context]\n\nsummary-3' },
      { afterIteration: 2, content: '[Compacted context]\n\nsummary-4' },
    ]
    const { container } = renderWithProviders(
      <TurnBody iterations={[iter(1, 'a'), iter(2, 'b')]} compactions={compactions} turnID={3} />,
    )
    const dividers = container.querySelectorAll('[data-testid="compaction-divider"]')
    expect(dividers.length, '同锚点 4 次压缩 ⇒ 4 条分隔全部渲染（绝不丢弃任何一次）').toBe(4)
    expect(
      container.querySelectorAll('[data-iter-id="2"] [data-testid="compaction-divider"]').length,
      '同锚点归位不变：全部落在迭代 2 块之后',
    ).toBe(4)
  })

  it('不同迭代边界的压缩各自渲染在所属边界（后端正确锚点 ⇒ 天然散开）——afterIteration=0 在 turn 开头、=1 在迭代 1 块后', () => {
    const compactions: WebCompaction[] = [
      { afterIteration: 0, content: '[Compacted context]\n\nlead-1' },
      { afterIteration: 1, content: '[Compacted context]\n\nmid-1' },
      { afterIteration: 0, content: '[Compacted context]\n\nlead-2' },
    ]
    const { container } = renderWithProviders(
      <TurnBody iterations={[iter(1, 'a'), iter(2, 'b')]} compactions={compactions} turnID={3} />,
    )
    expect(container.querySelectorAll('[data-testid="compaction-divider"]').length, '三条压缩 ⇒ 三条分隔，各归其位').toBe(3)
    expect(
      container.querySelectorAll('[data-iter-id="1"] [data-testid="compaction-divider"]').length,
      'afterIteration=1 的那条落在迭代 1 块内',
    ).toBe(1)
    expect(
      container.querySelector('[data-iter-id="2"] [data-testid="compaction-divider"]'),
      '迭代 2 块内没有压缩点',
    ).toBeFalsy()
    // 剩下 2 条（afterIteration=0）在 turn 开头（leading，不在任何迭代块内）。
    const all = container.querySelectorAll('[data-testid="compaction-divider"]')
    let leading = 0
    all.forEach((d) => {
      if (!d.closest('.iter-block')) leading++
    })
    expect(leading, 'afterIteration=0 的两条在迭代列表之前').toBe(2)
  })
})

describe('压缩点穿透历史管线', () => {
  it('HistoryMessage.compactions → ChatMessage.compactions（turn 的 assistant 行）', () => {
    const msgs: ChatMessage[] = [
      { id: 'u3', role: 'user', content: 'turn3 用户消息', iterations: [], timestamp: '', isPartial: false, turnID: 3, dbID: 100 },
      {
        id: 'a3', role: 'assistant', content: 'turn3 回复', iterations: [iter(1, 'a'), iter(2, 'b')],
        timestamp: '', isPartial: false, turnID: 3, dbID: 101,
        compactions: [{ afterIteration: 1, content: '[Compacted context]\n\nsummary' }],
      },
    ]
    let s = initialChatState('chat-1')
    s = reduce(s, historyToReplaced(msgs, null))
    const rows = rowsToChatMessages(deriveRows(s))
    const turn3 = rows.find((r) => r && r.turnID === 3 && r.role === 'assistant')
    expect(turn3, 'turn 3 的 assistant 行必须存在').toBeTruthy()
    expect(turn3!.compactions?.length, '压缩点必须穿透到渲染行').toBe(1)
    expect(turn3!.compactions![0].afterIteration).toBe(1)
  })

  it('用户消息绝不被压缩标记顶掉（P0 不回归）', () => {
    const msgs: ChatMessage[] = [
      { id: 'u4', role: 'user', content: '继续优化到 7ms', iterations: [], timestamp: '', isPartial: false, turnID: 4, dbID: 160 },
      {
        id: 'a4', role: 'assistant', content: 'turn4 回复', iterations: [iter(1, 'x')],
        timestamp: '', isPartial: false, turnID: 4, dbID: 161,
        compactions: [{ afterIteration: 0, content: '[Compacted context]\n\ns' }],
      },
    ]
    let s = initialChatState('chat-1')
    s = reduce(s, historyToReplaced(msgs, null))
    const rows = rowsToChatMessages(deriveRows(s))
    const turn4User = rows.find((r) => r && r.turnID === 4 && r.role === 'user')
    expect(turn4User?.content).toBe('继续优化到 7ms')
  })

  it('老数据兼容：standalone 压缩标记行仍渲染（不进 compactions，不占 turn 槽位）', () => {
    const msgs: ChatMessage[] = [
      { id: 'u3', role: 'user', content: 'turn3 用户消息', iterations: [], timestamp: '', isPartial: false, turnID: 3, dbID: 100 },
      { id: 'a3', role: 'assistant', content: 'turn3 回复', iterations: [iter(1, 'a')], timestamp: '', isPartial: false, turnID: 3, dbID: 101 },
      // 老数据形态：独立的 standalone 压缩标记行（anchor=3）。
      {
        id: 'marker', role: 'user', content: '[Compacted context]\n\nsummary', iterations: [],
        timestamp: '', isPartial: false, turnID: 0, dbID: 150,
        standalone: true, anchorTurnID: 3,
      },
      { id: 'u4', role: 'user', content: '继续', iterations: [], timestamp: '', isPartial: false, turnID: 4, dbID: 160 },
      { id: 'a4', role: 'assistant', content: 'turn4 回复', iterations: [iter(1, 'x')], timestamp: '', isPartial: false, turnID: 4, dbID: 161 },
    ]
    let s = initialChatState('chat-1')
    s = reduce(s, historyToReplaced(msgs, null))
    const rows = rowsToChatMessages(deriveRows(s))
    // 老数据标记行仍然存在（user 行、turnID=0、standalone）。
    const marker = rows.find((r) => r && String(r.content).startsWith('[Compacted context]'))
    expect(marker, '老数据压缩标记必须仍然渲染（不丢信息）').toBeTruthy()
    expect(marker!.turnID).toBe(0)
    // 用户消息不被顶掉。
    expect(rows.find((r) => r && r.turnID === 4 && r.role === 'user')?.content).toBe('继续')
  })

  it('兜底不变量：旧后端把标记绑到后续 turn（turn_id=4、非 standalone）也绝不顶掉用户消息', () => {
    // 部署不同步窗口 / 存量数据：deriveTurnIDs 的历史 bug 把标记绑到了 turn 4。
    // historyToReplaced 的域不变量必须拦下它（路由到 standalone），用户消息保留。
    const msgs: ChatMessage[] = [
      { id: 'u3', role: 'user', content: 'turn3 用户消息', iterations: [], timestamp: '', isPartial: false, turnID: 3, dbID: 100 },
      { id: 'a3', role: 'assistant', content: 'turn3 回复', iterations: [iter(1, 'a')], timestamp: '', isPartial: false, turnID: 3, dbID: 101 },
      // ⚠️ 旧后端形态：标记 role=user、turn_id=4（绑到了用户消息所在的 turn）、无 standalone。
      {
        id: 'marker', role: 'user', content: '[Compacted context]\n\nsummary', iterations: [],
        timestamp: '', isPartial: false, turnID: 4, dbID: 150,
      },
      { id: 'u4', role: 'user', content: '继续优化到 7ms', iterations: [], timestamp: '', isPartial: false, turnID: 4, dbID: 160 },
      { id: 'a4', role: 'assistant', content: 'turn4 回复', iterations: [iter(1, 'x')], timestamp: '', isPartial: false, turnID: 4, dbID: 161 },
    ]
    let s = initialChatState('chat-1')
    s = reduce(s, historyToReplaced(msgs, null))
    const rows = rowsToChatMessages(deriveRows(s))
    // 用户消息必须保留（绝不被标记顶掉）。
    const turn4User = rows.find((r) => r && r.turnID === 4 && r.role === 'user')
    expect(turn4User?.content, '用户消息绝不能被压缩标记顶掉（兜底不变量）').toBe('继续优化到 7ms')
    // 标记仍然渲染（信息不丢），但作为无 turn 的独立行。
    const marker = rows.find((r) => r && String(r.content).startsWith('[Compacted context]'))
    expect(marker, '压缩标记必须仍渲染（不丢信息）').toBeTruthy()
    expect(marker!.turnID, '标记必须是「无 turn」的独立行').toBe(0)
  })

  it('压缩点到达（压缩触发的 reload）必须被 mergeTurnData 吸收，不被幂等重放短路吞掉', () => {
    // 压缩触发的 reload 路径：本地 committed（无 compactions）× incoming committed（有）
    // —— iterations/content **完全相同**（同一数组引用）⇒ 旧 mergeTurnData 会走幂等短路
    // `return cur`，把新到达的压缩点吞掉（内联分隔永不出现）。
    const iters: WebIteration[] = [iter(1, 'a'), iter(2, 'b')]
    const user: ChatMessage = {
      id: 'u3', role: 'user', content: 'turn3 用户消息', iterations: [], timestamp: '',
      isPartial: false, turnID: 3, dbID: 100,
    }
    const assistantNoComp: ChatMessage = {
      id: 'a3', role: 'assistant', content: 'turn3 回复', iterations: iters, timestamp: '',
      isPartial: false, turnID: 3, dbID: 101,
    }
    const assistantWithComp: ChatMessage = {
      ...assistantNoComp,
      compactions: [{ afterIteration: 1, content: '[Compacted context]\n\ns' }],
    }

    let s = initialChatState('chat-1')
    s = reduce(s, historyToReplaced([user, assistantNoComp], null))
    expect(
      rowsToChatMessages(deriveRows(s)).find((r) => r && r.turnID === 3 && r.role === 'assistant')?.compactions,
      '第一次（无压缩点）不得有 compactions',
    ).toBeUndefined()

    // 第二次：同迭代引用 + 同 content，仅多了压缩点 → 必须吸收并重建该 turn。
    s = reduce(s, historyToReplaced([user, assistantWithComp], null))
    const row = rowsToChatMessages(deriveRows(s)).find((r) => r && r.turnID === 3 && r.role === 'assistant')
    expect(row?.compactions?.length, '压缩点必须被 mergeTurnData 吸收（不被并合吞掉）').toBe(1)
    expect(row?.compactions?.[0].afterIteration).toBe(1)
  })
})

// ─── C1：窗口外压缩点挂起（2026-10-01 用户报告「渲染很多情况都是错的」的修复守护） ───
// 区域窗口化（regionsBefore>0 折叠）后：afterIteration 落在**已加载窗口之前**（属于
// 未加载区域）的压缩点，anchor 扫描（it.iteration <= afterIteration）在窗口内找不到
// 任何块 ⇒ fallback anchor=0 ⇒ 渲染在 leading（窗口顶）——冒充「turn 开头压缩」：
// 时间线错乱（压缩点出现在比它晚 40 个迭代的内容上方）+ 与「更早区域」分隔条叠加。
// 正确行为：挂起（不渲染）—— 段加载覆盖到 afterIteration 后 memo 重算自动归位。
// mutation：删掉挂起分支（continue）⇒ 第一条必红（窗口顶冒出 divider）。
describe('窗口外压缩点挂起（区域窗口化交互）', () => {
  const win52 = Array.from({ length: 15 }, (_, i) => iter(52 + i, `w${52 + i}`))

  it('★ afterIteration < 窗口起点（52）⇒ 不渲染（不能在窗口顶冒充开头压缩）', () => {
    const compactions: WebCompaction[] = [{ afterIteration: 5, content: '[Compacted context]\n\ns' }]
    const { container } = renderWithProviders(
      <TurnBody iterations={win52} compactions={compactions} turnID={7} />,
    )
    expect(
      container.querySelectorAll('[data-testid="compaction-divider"]').length,
      '窗口外压缩点必须挂起（渲染在窗口顶 = 时间线错乱，2026-10-01 用户报告的 bug）',
    ).toBe(0)
  })

  it('段加载覆盖到 afterIteration ⇒ 归位渲染（迭代 5 所在块之后）', () => {
    const compactions: WebCompaction[] = [{ afterIteration: 5, content: '[Compacted context]\n\ns' }]
    // 真实段加载形态：段 [1..51] 到达后与窗口 [52..66] 拼成连续 1..66（服务端按区域
    // 段切分，覆盖 afterIteration=5 ⇒ 窗口起点推到 1）。断号构造（如只加 iter(1)+iter(5)）
    // 会被连续前缀守卫正确截断——那是守卫在工作，不是本用例要测的东西。
    const withEarlier = [...Array.from({ length: 51 }, (_, i) => iter(i + 1, 'e')), ...win52]
    const { container } = renderWithProviders(
      <TurnBody iterations={withEarlier} compactions={compactions} turnID={7} />,
    )
    const dividers = container.querySelectorAll('[data-testid="compaction-divider"]')
    expect(dividers.length, '覆盖后必须渲染').toBe(1)
    expect(container.querySelector('[data-iter-id="5"] [data-testid="compaction-divider"]')).toBeTruthy()
  })

  it('不回归：afterIteration=0（真·turn 开头压缩）仍渲染 leading', () => {
    const compactions: WebCompaction[] = [{ afterIteration: 0, content: '[Compacted context]\n\ns' }]
    const { container } = renderWithProviders(
      <TurnBody iterations={win52} compactions={compactions} turnID={7} />,
    )
    expect(container.querySelectorAll('[data-testid="compaction-divider"]').length).toBe(1)
  })

  it('不回归：afterIteration 落在窗口内 ⇒ 正常渲染在其迭代块之后', () => {
    const compactions: WebCompaction[] = [{ afterIteration: 60, content: '[Compacted context]\n\ns' }]
    const { container } = renderWithProviders(
      <TurnBody iterations={win52} compactions={compactions} turnID={7} />,
    )
    expect(container.querySelectorAll('[data-testid="compaction-divider"]').length).toBe(1)
    expect(container.querySelector('[data-iter-id="60"] [data-testid="compaction-divider"]')).toBeTruthy()
  })
})

// ─── 压缩紧跟在 user msg 之后（afterIteration=0）—— user msg 不得消失 ──────
// 用户要求（2026-10-11）：压缩若在 user msg 之后**立刻**发生，形态必须是
// 「user msg → 横线（上下文压缩提示）→ 后面的迭代」，而**不是** user msg 直接消失。
describe('压缩紧跟 user msg 之后（afterIteration=0）', () => {
  it('★ 管线：user msg 必须保留；压缩点归属该 turn 且 afterIteration=0；user 行在 assistant 行之前', () => {
    const msgs: ChatMessage[] = [
      {
        id: 'u3', role: 'user', content: '继续优化到 7ms，你的上下文无限', iterations: [],
        timestamp: '', isPartial: false, turnID: 3, dbID: 100,
      },
      {
        id: 'a3', role: 'assistant', content: 'turn3 回复', iterations: [iter(1, 'a'), iter(2, 'b')],
        timestamp: '', isPartial: false, turnID: 3, dbID: 101,
        // 压缩在 user msg 之后**立刻**发生（该 turn 第一条迭代之前）⇒ afterIteration=0
        compactions: [{ afterIteration: 0, content: '[Compacted context]\n\ns' }],
      },
    ]
    let s = initialChatState('chat-1')
    s = reduce(s, historyToReplaced(msgs, null))
    const rows = rowsToChatMessages(deriveRows(s))
    const userIdx = rows.findIndex((r) => r && r.turnID === 3 && r.role === 'user')
    const asstIdx = rows.findIndex((r) => r && r.turnID === 3 && r.role === 'assistant')
    expect(userIdx, 'user 行必须存在（绝不能被压缩点顶掉/消失）').toBeGreaterThanOrEqual(0)
    expect(rows[userIdx]!.content, 'user msg 正文必须原样保留').toBe('继续优化到 7ms，你的上下文无限')
    expect(asstIdx, 'assistant 行必须存在').toBeGreaterThanOrEqual(0)
    expect(userIdx, '顺序：user 行 → (assistant 体内的横线) → 迭代').toBeLessThan(asstIdx)
    expect(
      (rows[asstIdx] as ChatMessage).compactions?.[0]?.afterIteration,
      '压缩点归属该 turn，且 afterIteration=0（紧随 user msg）',
    ).toBe(0)
  })

  it('★ 判据 A：折叠（regionsBefore>0）⇒ user 行**与** afterIteration=0 的横线都不渲染；覆盖到迭代 1 后两者一起还原', () => {
    const mk = (regionsBefore?: number): ChatMessage => ({
      id: 'a3', role: 'assistant', content: '', iterations: [iter(52, 'a')],
      timestamp: '', isPartial: false, turnID: 3, dbID: 101,
      ...(regionsBefore !== undefined ? { regionsBefore } : {}),
      compactions: [{ afterIteration: 0, content: '[Compacted context]\n\ns' }],
    })
    const user: ChatMessage = {
      id: 'u3', role: 'user', content: '继续优化到 7ms', iterations: [],
      timestamp: '', isPartial: false, turnID: 3, dbID: 100,
    }
    const rowsOf = (assistant: ChatMessage) => {
      let s = initialChatState('chat-1')
      s = reduce(s, historyToReplaced([user, assistant], null))
      return rowsToChatMessages(deriveRows(s))
    }

    // ① 窗口未覆盖到迭代 1（regionsBefore>0）⇒ user 行不渲染；横线也不渲染
    //（否则它会浮在「尚未加载的缺口」正上方 —— 又一处不连续）。
    const folded = rowsOf(mk(137))
    expect(
      folded.findIndex((r) => r && r.turnID === 3 && r.role === 'user'),
      '窗口未覆盖迭代 1 ⇒ user 行不得渲染',
    ).toBe(-1)
    const foldedAsst = folded.find((r) => r && r.turnID === 3 && r.role === 'assistant')
    expect(
      (foldedAsst as ChatMessage)?.compactions,
      '窗口未覆盖迭代 1 ⇒ afterIteration=0 的横线必须一并挂起（不得浮在缺口上方）',
    ).toBeUndefined()

    // ② 窗口已覆盖到迭代 1（上面已加载）⇒ 立刻还原成 user msg → 横线 → 迭代。
    const complete = rowsOf(mk(undefined))
    const userIdx = complete.findIndex((r) => r && r.turnID === 3 && r.role === 'user')
    const asstIdx = complete.findIndex((r) => r && r.turnID === 3 && r.role === 'assistant')
    expect(userIdx, '覆盖到迭代 1 ⇒ user msg 必须出现（不得消失）').toBeGreaterThanOrEqual(0)
    expect(complete[userIdx]!.content).toBe('继续优化到 7ms')
    expect(userIdx, '顺序：user msg →（assistant 体内的横线）→ 迭代').toBeLessThan(asstIdx)
    expect(
      (complete[asstIdx] as ChatMessage).compactions?.[0]?.afterIteration,
      '覆盖到迭代 1 ⇒ 紧随 user msg 的横线必须还原',
    ).toBe(0)
  })

  it('★ 渲染：横线必须在第一个迭代块**之前**（= 紧随 user 行之后、迭代之前）', () => {
    const compactions: WebCompaction[] = [{ afterIteration: 0, content: '[Compacted context]\n\ns' }]
    const { container } = renderWithProviders(
      <TurnBody iterations={[iter(1, 'a'), iter(2, 'b')]} compactions={compactions} turnID={3} />,
    )
    const dividers = container.querySelectorAll('[data-testid="compaction-divider"]')
    expect(dividers.length, '紧随 user msg 的压缩点必须渲染').toBe(1)
    const firstIter = container.querySelector('[data-iter-id="1"]')
    expect(firstIter, '迭代 1 必须渲染').toBeTruthy()
    expect(
      dividers[0].compareDocumentPosition(firstIter!) & Node.DOCUMENT_POSITION_FOLLOWING,
      '横线必须在迭代 1 之前',
    ).toBeTruthy()
  })

  it('live SSE compaction 事件（turn_compacted）实时渲染并在 text_final 提交后保持不丢失', () => {
    let s = initialChatState('chat-comp')
    const started = normalizeEvent({
      type: 'progress_structured',
      chat_id: 'chat-comp',
      progress: {
        phase: 'turn_started',
        turn_id: 9,
        turn_start: { trigger: 'user', content: 'start', request_id: 'req-9' },
      },
    }, 'chat-comp')
    for (const ev of started ?? []) s = reduce(s, ev)

    const iterEv = normalizeEvent({
      type: 'progress_structured',
      chat_id: 'chat-comp',
      progress: {
        phase: 'thinking',
        iteration: 1,
        turn_id: 9,
        seq: 1,
        iteration_history: [{ iteration: 1, content: 'iter1 done', reasoning: '', tools: [] }],
      },
    }, 'chat-comp')
    for (const ev of iterEv ?? []) s = reduce(s, ev)

    const compEv = normalizeEvent({
      type: 'compaction',
      chat_id: 'chat-comp',
      turn_id: 9,
      compaction: {
        turn_id: 9,
        after_iteration: 1,
        content: '[Compacted context]\n\nLive summary body',
        timestamp: 1_700_000_000,
      },
    }, 'chat-comp')
    expect(compEv?.[0]?.type).toBe('turn_compacted')
    for (const ev of compEv ?? []) s = reduce(s, ev)

    const liveRows = rowsToChatMessages(deriveRows(s))
    const liveAsst = liveRows.find((r) => r.role === 'assistant' && r.turnID === 9)
    expect(liveAsst?.compactions).toHaveLength(1)
    expect(liveAsst?.compactions?.[0].afterIteration).toBe(1)

    const finalEv = normalizeEvent({
      type: 'text',
      chat_id: 'chat-comp',
      turn_id: 9,
      content: 'all done',
      progress_history: JSON.stringify([{ iteration: 1, content: 'iter1 done', reasoning: '', tools: [] }]),
    }, 'chat-comp')
    for (const ev of finalEv ?? []) s = reduce(s, ev)

    const committedRows = rowsToChatMessages(deriveRows(s))
    const committedAsst = committedRows.find((r) => r.role === 'assistant' && r.turnID === 9)
    expect(committedAsst?.compactions).toHaveLength(1)
    expect(committedAsst?.compactions?.[0].content).toContain('Live summary body')
  })

  it('live compaction 帧 (.000Z) 与后续 progress_structured.compactions (RFC3339 Z / +08:00) 不重复渲染两个标记', () => {
    let s = initialChatState('chat-comp-dedup')
    for (const ev of normalizeEvent({
      type: 'progress_structured',
      chat_id: 'chat-comp-dedup',
      progress: {
        phase: 'turn_started',
        turn_id: 22,
        turn_start: { trigger: 'user', content: 'start', request_id: 'req-22' },
      },
    }, 'chat-comp-dedup') ?? []) {
      s = reduce(s, ev)
    }

    // 1. WS compaction 帧：Unix 秒经 normalizeCompaction → "2026-12-09T00:32:45.000Z"
    const unixSec = Math.floor(Date.parse('2026-12-09T00:32:45Z') / 1000)
    for (const ev of normalizeEvent({
      type: 'compaction',
      chat_id: 'chat-comp-dedup',
      turn_id: 22,
      compaction: {
        turn_id: 22,
        after_iteration: 22,
        content: '[Compacted context]\n\nsummary 6.2k',
        timestamp: unixSec,
      },
    }, 'chat-comp-dedup') ?? []) {
      s = reduce(s, ev)
    }

    // 2. 紧接着后续 progress_structured：Go time.Time 序列化为无毫秒 RFC3339（UTC Z 与本地 +08:00）
    const formats = ['2026-12-09T00:32:45Z', '2026-12-09T08:32:45+08:00']
    for (let i = 0; i < formats.length; i++) {
      for (const ev of normalizeEvent({
        type: 'progress_structured',
        chat_id: 'chat-comp-dedup',
        progress: {
          phase: 'thinking',
          iteration: 23,
          turn_id: 22,
          seq: i + 2,
          compactions: [
            {
              after_iteration: 22,
              content: '[Compacted context]\n\nsummary 6.2k',
              timestamp: formats[i],
            },
          ],
        },
      }, 'chat-comp-dedup') ?? []) {
        s = reduce(s, ev)
      }
    }

    const liveRows = rowsToChatMessages(deriveRows(s))
    const liveAsst = liveRows.find((r) => r.role === 'assistant' && r.turnID === 22)
    expect(liveAsst?.compactions, '同一压缩点不得因时间戳格式差异重复渲染').toHaveLength(1)
    expect(liveAsst?.compactions?.[0].afterIteration).toBe(22)
  })

  it('CompactionDivider 支持悬停 X-Ray 首行透视预览与点击展开 Markdown 抽屉', () => {
    const { container } = renderWithProviders(
      <CompactionDivider
        compaction={{
          afterIteration: 3,
          content: '[Compacted context]\n\n# Milestone\nPreserved 42 files and AST checks',
          timestamp: '2026-12-06T05:00:00Z',
        }}
      />,
    )
    const btn = screen.getByRole('button')
    expect(screen.queryByTestId('compaction-xray-preview')).toBeNull()

    fireEvent.mouseEnter(btn)
    const xray = screen.getByTestId('compaction-xray-preview')
    expect(xray).toHaveTextContent('X-RAY')
    expect(xray).toHaveTextContent('Milestone')

    fireEvent.click(btn)
    expect(btn).toHaveAttribute('aria-expanded', 'true')
    expect(screen.queryByTestId('compaction-xray-preview')).toBeNull()
    expect(container.textContent).toContain('CAUSAL ANCHOR · AFTER ITER #3')
    expect(container.textContent).toContain('Preserved 42 files and AST checks')
  })

  it('reduce() 为纯函数（dequeue/notification/command 行使用确定性空时间戳而不调用当前时钟）', () => {
    const spy = vi.spyOn(Date.prototype, 'toISOString')
    try {
      let s = initialChatState('chat-pure')
      s = reduce(s, {
        type: 'turn_started',
        turnID: 12 as never,
        requestID: null,
        trigger: 'notification',
        content: 'bg finished',
      })
      const t = s.turns.get(12 as never)
      expect(t?.user?.timestamp).toBe('')
      expect(spy).not.toHaveBeenCalled()
    } finally {
      spy.mockRestore()
    }
  })
})
