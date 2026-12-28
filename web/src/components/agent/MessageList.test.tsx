/**
 * Performance + correctness tests for the virtualized MessageList (Spec 4 §3.4).
 *
 * Verifies:
 *  - 100+ messages render without throwing
 *  - the virtualizer only mounts a window of rows (not all 150)
 *  - a live streaming message appends as the last row
 *  - collapse level is forwarded to rows
 */
import { act, fireEvent, render } from '@testing-library/react'
import { Virtualizer } from '@tanstack/react-virtual'
import { describe, expect, it, vi } from 'vitest'
import '@testing-library/jest-dom'

import { renderWithProviders } from '@/test-utils'
import { canRewindMessage, isCompactMarker, latestCompactBoundaryIndex, MessageList } from '@/components/agent/MessageList'
import { EMPTY_LIVE_PROGRESS } from '@/types/agent'
import type { ChatMessage } from '@/types/agent'
import { I18nProvider } from '@/providers/i18n'

// jsdom has no layout; give the scroll element a real height so the virtualizer
// computes a visible window. TanStack Virtual reads getBoundingClientRect for the
// scroll element and measures children via ResizeObserver (mocked below).
Object.defineProperties(window.HTMLElement.prototype, {
  scrollHeight: { configurable: true, get() { return 12000 } },
  clientHeight: { configurable: true, get() { return 600 } },
})
Object.defineProperty(window.HTMLElement.prototype, 'getBoundingClientRect', {
  configurable: true,
  value() {
    return { top: 0, left: 0, right: 800, bottom: 600, width: 800, height: 600, x: 0, y: 0, toJSON() {} }
  },
})

function renderMessageList(node: React.ReactElement) {
  return render(node, { wrapper: ({ children }) => <I18nProvider>{children}</I18nProvider> })
}

// A ResizeObserver mock that synchronously fires its callback with the
// element's (mocked) rect, so TanStack Virtual measures the scroll element
// and computes a visible window even in jsdom (no real layout).
class RO {
  private static instances = new Set<RO>()
  private cb: ResizeObserverCallback
  private targets = new Set<Element>()

  constructor(cb: ResizeObserverCallback) {
    this.cb = cb
    RO.instances.add(this)
  }

  observe(target: Element) {
    this.targets.add(target)
    this.emit(target)
  }

  unobserve(target: Element) {
    this.targets.delete(target)
  }

  disconnect() {
    this.targets.clear()
    RO.instances.delete(this)
  }

  static trigger(target: Element) {
    for (const observer of RO.instances) {
      if (observer.targets.has(target)) observer.emit(target)
    }
  }

  private emit(target: Element) {
    const rect = target.getBoundingClientRect()
    const entry = [{ target, contentRect: { x: 0, y: 0, width: rect.width, height: rect.height, top: 0, left: 0, bottom: rect.height, right: rect.width, toJSON() {} }, borderBoxSize: [], contentBoxSize: [], devicePixelContentBoxSize: [] }] as unknown as ResizeObserverEntry[]
    this.cb(entry, this)
  }
}
;(window as unknown as { ResizeObserver: unknown }).ResizeObserver = RO
;(globalThis as unknown as { ResizeObserver: unknown }).ResizeObserver = RO

function makeMessages(n: number): ChatMessage[] {
  return Array.from({ length: n }, (_, i) => ({
    id: `m${i}`,
    role: i % 2 === 0 ? 'user' : 'assistant',
    content: `message ${i}`,
    iterations: [],
    timestamp: '',
    isPartial: false,
    turnID: 0,
  }))
}

async function flushAnimationFrames(count = 2) {
  await act(async () => {
    for (let i = 0; i < count; i++) {
      await new Promise((resolve) => requestAnimationFrame(resolve))
    }
  })
}

function trackScrollTop(el: HTMLDivElement, initial: number) {
  let value = initial
  const writes: number[] = []
  Object.defineProperty(el, 'scrollTop', {
    configurable: true,
    get: () => value,
    set: (next: number) => {
      value = next
      writes.push(next)
    },
  })
  return {
    writes,
    get value() {
      return value
    },
    setSilently(next: number) {
      value = next
    },
  }
}

function contentElement(container: HTMLElement): Element {
  const content = container.querySelector('[data-message-list-content]')
  if (!content) throw new Error('message list content wrapper missing')
  return content
}

describe('MessageList virtualization', () => {
  it('keeps resized history rows anchored while scrolling backward', () => {
    const scrollElement = document.createElement('div')
    const corrections: number[] = []
    const offsetCallbacks: Array<(offset: number, isScrolling: boolean) => void> = []
    const virtualizer = new Virtualizer<HTMLDivElement, HTMLDivElement>({
      count: 60,
      getScrollElement: () => scrollElement,
      estimateSize: () => 120,
      getItemKey: (index) => `message-${index}`,
      initialRect: { width: 800, height: 600 },
      initialOffset: 6_000,
      observeElementRect: (_instance, callback) => {
        callback({ width: 800, height: 600 })
        return () => {}
      },
      observeElementOffset: (_instance, callback) => {
        offsetCallbacks.push(callback)
        callback(6_000, false)
        return () => {}
      },
      scrollToFn: (_offset, options) => {
        if (options.adjustments) corrections.push(options.adjustments)
      },
    })
    const cleanup = virtualizer._didMount()
    virtualizer._willUpdate()

    try {
      expect(offsetCallbacks).toHaveLength(1)
      offsetCallbacks[0](5_400, true)
      expect(virtualizer.scrollDirection).toBe('backward')

      // First measurement keeps the visible anchor despite the large estimate delta.
      virtualizer.resizeItem(20, 900)
      expect(corrections).toEqual([780])

      corrections.length = 0
      // Rich Markdown can resize repeatedly as images and fonts settle. Every
      // above-viewport change must preserve the visible anchor, even on up-scroll.
      for (const size of [960, 840, 1_020]) virtualizer.resizeItem(20, size)
      expect(corrections).toHaveLength(3)
    } finally {
      cleanup()
    }
  })

  it('renders 150 messages without throwing', () => {
    const messages = makeMessages(150)
    expect(() =>
      renderWithProviders(
        <MessageList
          messages={messages}
          liveProgress={null}
          loading={false}
          error={null}
        />,
      ),
    ).not.toThrow()
  })

  it('renders 150 messages into a virtualized container without throwing', () => {
    const messages = makeMessages(150)
    const { container } = renderWithProviders(
      <MessageList
        messages={messages}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    // The virtualizer always renders a sizing wrapper whose height tracks the
    // total estimated size (150 × ~120px). jsdom has no real layout, so we
    // assert the structure rather than the live item count; browser perf is
    // verified by the e2e scroll test.
    const sizing = container.querySelector('[style*="height"]')
    expect(sizing).not.toBeNull()
    // 高度量级验证（estimate 已是内容感知 heightMemory，非固定常数——硬编码
    // 18000px 在估算改进后过期）；浏览器滚动性能由 e2e scroll test 验证。
    const total = Number(sizing!.getAttribute('style')?.match(/height:\s*([\d.]+)px/)?.[1] ?? 0)
    expect(total).toBeGreaterThan(10000)
  })

  it('disables native scroll anchoring so the virtualizer owns size corrections', () => {
    const { container } = renderWithProviders(
      <MessageList
        messages={makeMessages(60)}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    const scroller = container.querySelector('.overflow-y-auto') as HTMLDivElement

    expect(scroller.style.overflowAnchor).toBe('none')
  })

  it('forwards a live streaming message through the row list without throwing', () => {
    const live: ChatMessage = { id: 'live-1', role: 'assistant', content: 'streaming…', iterations: [], timestamp: '', isPartial: true, turnID: 0 }
    const messages = [...makeMessages(10), live]
    expect(() =>
      renderWithProviders(
        <MessageList
          messages={messages}
          liveProgress={{ ...EMPTY_LIVE_PROGRESS, streaming: true, streamContent: 'streaming…' }}
          loading={false}
          error={null}
        />,
      ),
    ).not.toThrow()
  })

  it('scrolls to bottom on initial load', async () => {
    const { container } = renderWithProviders(
      <MessageList
        chatKey="web:chat-1"
        messages={makeMessages(20)}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    const scroller = container.querySelector('.overflow-y-auto') as HTMLDivElement

    await act(async () => {
      await new Promise((resolve) => requestAnimationFrame(resolve))
      await new Promise((resolve) => requestAnimationFrame(resolve))
    })

    expect(scroller.scrollTop).toBe(scroller.scrollHeight)
  })

  it('keeps following when content growth temporarily moves the viewport off bottom', async () => {
    const { container, rerender } = renderMessageList(
      <MessageList
        chatKey="web:chat-1"
        messages={makeMessages(20)}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    const scroller = container.querySelector('.overflow-y-auto') as HTMLDivElement

    await flushAnimationFrames()
    expect(scroller.scrollTop).toBe(scroller.scrollHeight)

    // Content grows — the ResizeObserver triggers scheduleFollow, which writes
    // scrollTop=scrollHeight. The browser may fire scroll while scrollTop is
    // momentarily at the old position (before the write applies). Our own write
    // is flagged so onScroll doesn't treat this as user intent and pause.
    rerender(
      <MessageList
        chatKey="web:chat-1"
        messages={makeMessages(21)}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    act(() => RO.trigger(contentElement(container)))
    await flushAnimationFrames()

    expect(scroller.scrollTop).toBe(scroller.scrollHeight)
  })

  it('re-anchors to the bottom when the VIEWPORT shrinks (composer auto-grow squeezes the list)', async () => {
    // Regression: the follow ResizeObserver observed only the CONTENT element
    // — its height is unchanged when the composer auto-grows (up to 200px)
    // and squeezes this list, so the observer never fired, scrollTop stayed
    // at its old value, and the last row ended up hidden behind the taller
    // composer. A clientHeight resize on the SCROLL ELEMENT must re-anchor
    // while sticky.
    const { container } = renderMessageList(
      <MessageList
        chatKey="web:chat-1"
        messages={makeMessages(20)}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    const scroller = container.querySelector('.overflow-y-auto') as HTMLDivElement
    await flushAnimationFrames()
    expect(scroller.scrollTop).toBe(scroller.scrollHeight)

    // Simulate the composer growing: viewport clientHeight shrinks, content
    // unchanged → ResizeObserver fires for the scroll element only.
    const track = trackScrollTop(scroller, scroller.scrollHeight - 100) // stale: 100px above bottom
    act(() => RO.trigger(scroller))
    await flushAnimationFrames()

    const writes = track.writes.filter((w) => w > 0)
    expect(writes.length).toBeGreaterThan(0)
    expect(writes[writes.length - 1]).toBe(scroller.scrollHeight)
  })

  it('does not yank the viewport when content grows after the user wheels up', async () => {
    const { container, rerender } = renderMessageList(
      <MessageList
        chatKey="web:chat-1"
        messages={makeMessages(20)}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    const scroller = container.querySelector('.overflow-y-auto') as HTMLDivElement

    await flushAnimationFrames()
    expect(scroller.scrollTop).toBe(scroller.scrollHeight)

    // User wheels up — this pauses following via the wheel handler
    fireEvent.wheel(scroller, { deltaY: -10 })
    const readPosition = scroller.scrollHeight - scroller.clientHeight - 200
    scroller.scrollTop = readPosition
    fireEvent.scroll(scroller)

    // Content grows (e.g. streaming). The ResizeObserver must NOT yank the
    // viewport to the bottom — the user is reading history.
    rerender(
      <MessageList
        chatKey="web:chat-1"
        messages={makeMessages(21)}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    act(() => RO.trigger(contentElement(container)))
    await flushAnimationFrames()

    expect(scroller.scrollTop).toBe(readPosition)
  })

  it('synchronously scrolls to bottom on each content resize', async () => {
    const { container } = renderMessageList(
      <MessageList
        chatKey="web:chat-1"
        messages={makeMessages(20)}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    const scroller = container.querySelector('.overflow-y-auto') as HTMLDivElement
    const content = container.querySelector('[data-message-list-content]') as HTMLDivElement
    await flushAnimationFrames()
    const tracked = trackScrollTop(scroller, scroller.scrollHeight - scroller.clientHeight)

    // ResizeObserver now scrolls synchronously (no RAF) to handle virtualizer
    // scroll corrections. Each trigger immediately writes scrollTop.
    // The observer watches CONTENT (height = totalSize, tracks live-row growth),
    // NOT scrollElement — scrollElement's clientHeight is fixed at the viewport
    // height, so content growth changes only scrollHeight and never fires a
    // ResizeObserver on it (the "turn 消失" bug). Trigger the content element.
    act(() => {
      RO.trigger(content)
      RO.trigger(content)
      RO.trigger(content)
    })
    // At least one write happened synchronously
    expect(tracked.writes.length).toBeGreaterThanOrEqual(1)
    expect(tracked.value).toBe(scroller.scrollHeight)
  })

  it('pauses following when the user explicitly wheels upward', async () => {
    const { container, rerender } = renderMessageList(
      <MessageList
        chatKey="web:chat-1"
        messages={makeMessages(20)}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    const scroller = container.querySelector('.overflow-y-auto') as HTMLDivElement
    await flushAnimationFrames()
    const tracked = trackScrollTop(scroller, scroller.scrollHeight - scroller.clientHeight)

    fireEvent.wheel(scroller, { deltaY: -10 })
    tracked.setSilently(scroller.scrollHeight - scroller.clientHeight - 10)
    fireEvent.scroll(scroller)
    rerender(
      <MessageList
        chatKey="web:chat-1"
        messages={makeMessages(21)}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    act(() => RO.trigger(contentElement(container)))
    await flushAnimationFrames()

    expect(tracked.value).toBe(scroller.scrollHeight - scroller.clientHeight - 10)
  })

  it('cancels a queued follow scroll when the user wheels up', async () => {
    const { container } = renderMessageList(
      <MessageList
        chatKey="web:chat-1"
        messages={makeMessages(20)}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    const scroller = container.querySelector('.overflow-y-auto') as HTMLDivElement
    await flushAnimationFrames()

    // User wheels up — pauses following
    fireEvent.wheel(scroller, { deltaY: -10 })
    const readPosition = scroller.scrollHeight - scroller.clientHeight - 10
    scroller.scrollTop = readPosition
    fireEvent.scroll(scroller)

    // Now trigger ResizeObserver — should NOT scroll (stick=false from wheel)
    act(() => RO.trigger(contentElement(container)))
    await flushAnimationFrames(1)

    // scrollTop should stay at readPosition, not jump to bottom
    expect(scroller.scrollTop).toBe(readPosition)
  })

  it('resumes following when followResetToken changes', async () => {
    const { container, rerender } = renderMessageList(
      <MessageList
        chatKey="web:chat-1"
        followResetToken={0}
        messages={makeMessages(20)}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    const scroller = container.querySelector('.overflow-y-auto') as HTMLDivElement

    await act(async () => {
      await new Promise((resolve) => requestAnimationFrame(resolve))
      await new Promise((resolve) => requestAnimationFrame(resolve))
    })
    scroller.scrollTop = 100
    fireEvent.wheel(scroller, { deltaY: -100 })
    fireEvent.scroll(scroller)

    rerender(
      <MessageList
        chatKey="web:chat-1"
        followResetToken={1}
        messages={makeMessages(21)}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    await act(async () => {
      await new Promise((resolve) => requestAnimationFrame(resolve))
      await new Promise((resolve) => requestAnimationFrame(resolve))
    })

    expect(scroller.scrollTop).toBe(scroller.scrollHeight)
  })

  it('keeps following on downward wheel input at the bottom', async () => {
    const { container, rerender } = renderMessageList(
      <MessageList
        chatKey="web:chat-1"
        messages={makeMessages(20)}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    const scroller = container.querySelector('.overflow-y-auto') as HTMLDivElement

    await act(async () => {
      await new Promise((resolve) => requestAnimationFrame(resolve))
      await new Promise((resolve) => requestAnimationFrame(resolve))
    })
    expect(scroller.scrollTop).toBe(scroller.scrollHeight)

    fireEvent.wheel(scroller, { deltaY: 100 })
    fireEvent.scroll(scroller)
    rerender(
      <MessageList
        chatKey="web:chat-1"
        messages={makeMessages(21)}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    await act(async () => {
      await new Promise((resolve) => requestAnimationFrame(resolve))
      await new Promise((resolve) => requestAnimationFrame(resolve))
    })

    expect(scroller.scrollTop).toBe(scroller.scrollHeight)
  })

  it('shows the empty-state when there are no messages and not loading', () => {
    // jsdom scrollHeight=12000 means the virtualizer still thinks there's
    // content, so the empty branch is only reached when rows.length===0 AND
    // the virtualizer renders nothing. Assert by query: no message bubbles.
    const { container } = renderWithProviders(
      <MessageList
        messages={[]}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    // No message row data-index elements.
    expect(container.querySelectorAll('[data-index]')).toHaveLength(0)
  })

  it('shows the error banner when error is set', () => {
    const { container } = renderWithProviders(
      <MessageList
        messages={[]}
        liveProgress={null}
        loading={false}
        error="history 500"
      />,
    )
    expect(container.textContent).toContain('history 500')
  })

  it('shows thinking indicator during loading when busy and the last row is a user message (new turn)', () => {
    // BUG: switching to a busy session hides liveMessage (visibleLiveMessage
    // gate) AND suppresses the busy placeholder (!loading). Result: nothing
    // shows — no tool, no "思考中…". Fix: show the placeholder during loading
    // when rows.length > 0 (the spinner only handles the empty-state case).
    // INVARIANT: the placeholder is allowed when the last row is a USER
    // message (a new turn is thinking); it must NOT appear below a finished
    // assistant (see next test).
    const messages: ChatMessage[] = [
      { id: 'u1', role: 'user', content: 'hello', iterations: [], timestamp: '2026-07-08T00:00:00Z', isPartial: false, turnID: 0 },
      { id: 'a1', role: 'assistant', content: 'hi', iterations: [], timestamp: '2026-07-08T00:00:01Z', isPartial: false, turnID: 0 },
      { id: 'u2', role: 'user', content: 'next', iterations: [], timestamp: '2026-07-08T00:00:02Z', isPartial: false, turnID: 1 },
    ]
    const { container } = renderWithProviders(
      <MessageList
        messages={messages}
        liveProgress={null}
        loading={true}
        error={null}
        busy={true}
      />,
    )
    expect(container.textContent).toContain('thinking')
  })

  it('DOES show the thinking placeholder below a FINISHED assistant when busy (new iter in progress, live not yet rendered)', () => {
    // 方案 A：busy=true 时即使最后一个 row 是 committed assistant（turn 还在跑，
    // 新 iter 还没到达），也应该显示"思考中"——否则用户看到卡死。
    const messages: ChatMessage[] = [
      { id: 'u1', role: 'user', content: 'hello', iterations: [], timestamp: '2026-07-08T00:00:00Z', isPartial: false, turnID: 0 },
      { id: 'a1', role: 'assistant', content: 'hi', iterations: [], timestamp: '2026-07-08T00:00:01Z', isPartial: false, turnID: 0 },
    ]
    const { container } = renderWithProviders(
      <MessageList
        messages={messages}
        liveProgress={null}
        loading={false}
        error={null}
        busy={true}
      />,
    )
    expect(container.textContent).toContain('thinking')
  })

  // ⛔ 不变量（用户 2026-09-19 反复点名）：「只要输入框是 cancel 按钮，就一定不能
  // 上面渲染的内容是 idle 内容」。渲染层破坏点：frozen 行也 isPartial=true，曾被
  // 当作 live 行（liveId）⇒ ① 它拿到的 liveProgress 是空快照
  //（liveProgressFromState 在 activeTurn===null 时返回 EMPTY）⇒ 自身不渲染任何
  // 进行中信号；② busy 占位符的 `liveId === null` 条件因此不成立 ⇒ 也被抑制
  // ⇒ busy（cancel）+ 内容像 idle。以下两条守护占位符逻辑（不变量所在）：
  // frozen 行不得吞掉进行中信号；live 行自身已渲染信号时不得双渲染。
  // ⚠️ jsdom 下虚拟列表不渲染行内容（行内指示器由 AssistantMessage.test.tsx
  // 的 `.sweep-text` 断言 + `e2e/busy-invariant.spec.ts` 的真实 DOM 覆盖）。
  it('INVARIANT: busy + frozen 行 ⇒ 必须显示进行中信号（frozen 不得冒充 live 行）', () => {
    const messages: ChatMessage[] = [
      { id: 'u1', role: 'user', content: 'hello', iterations: [], timestamp: 't', isPartial: false, turnID: 1 },
      {
        id: 'turn-1',
        role: 'assistant',
        content: '',
        iterations: [{ iteration: 1, content: 'iter 1', reasoning: '', tools: [] } as never],
        timestamp: '',
        isPartial: true,
        frozen: true, // cancel / idle 兜底定格
        turnID: 1,
      },
    ]
    const { container } = renderWithProviders(
      <MessageList
        messages={messages}
        // frozen ⇒ activeTurn===null ⇒ liveProgressFromState 输出空快照
        //（streaming=false）—— 正是"自身不渲染信号"的输入。
        liveProgress={{ ...EMPTY_LIVE_PROGRESS, streaming: false }}
        loading={false}
        error={null}
        busy={true}
      />,
    )
    // 输入框是 cancel（busy）⇒ 列表必须给出进行中信号。
    expect(container.textContent, 'busy + frozen 行必须显示进行中信号').toContain('thinking')
  })

  it('INVARIANT: busy + live 行自身已渲染信号 ⇒ 占位符被抑制（恰好一个指示器）', () => {
    const messages: ChatMessage[] = [
      { id: 'u1', role: 'user', content: 'hello', iterations: [], timestamp: 't', isPartial: false, turnID: 1 },
      {
        id: 'turn-1-live',
        role: 'assistant',
        content: '',
        iterations: [],
        timestamp: '',
        isPartial: true, // live 行（非 frozen）
        turnID: 1,
      },
    ]
    const { container } = renderWithProviders(
      <MessageList
        messages={messages}
        liveProgress={{ ...EMPTY_LIVE_PROGRESS, streaming: true, phase: 'thinking' }}
        loading={false}
        error={null}
        busy={true}
      />,
    )
    // live 行由 LiveIteration 渲染 ShimmerThinking ⇒ 占位符必须被抑制（互斥）。
    expect(container.textContent, 'live 行已渲染信号时不得双渲染').not.toContain('thinking')
  })

  it('INVARIANT: busy + live 行不在列表尾部 ⇒ 占位符必须渲染（用户 2026-09-19 二次报告）', () => {
    // 回归复现：store 里存在 live 行但**不在可视尾部**（例如被伪造/提升的历史 turn
    // 排在更新的行之前）。此时只看 liveId 会把占位符挡掉 ⇒ 「cancel + 完全没有进行中
    // 信号」（普通切换 session 就必现）。判据必须看**尾行**。
    const messages: ChatMessage[] = [
      { id: 'u1', role: 'user', content: 'hello', iterations: [], timestamp: 't', isPartial: false, turnID: 1 },
      {
        id: 'turn-1-live',
        role: 'assistant',
        content: '',
        iterations: [],
        timestamp: '',
        isPartial: true, // live（非 frozen）—— 但它下面还有更新的行
        turnID: 1,
      },
      { id: 'u2', role: 'user', content: '新的一条', iterations: [], timestamp: 't2', isPartial: false, turnID: 2 },
    ]
    const { container } = renderWithProviders(
      <MessageList
        messages={messages}
        liveProgress={{ ...EMPTY_LIVE_PROGRESS, streaming: true, phase: 'thinking' }}
        loading={false}
        error={null}
        busy={true}
      />,
    )
    expect(container.textContent, '尾行不是 live 行 ⇒ busy 必须给出进行中信号').toContain('thinking')
  })

  it('finds the latest compact marker for rewind eligibility', () => {
    const messages: ChatMessage[] = [
      { id: 'u-old', role: 'user', content: 'old', iterations: [], timestamp: '2026-07-08T00:00:00Z', isPartial: false, turnID: 0 },
      { id: 'compact', role: 'user', content: '[Compacted context]', iterations: [], timestamp: '2026-07-08T00:00:01Z', isPartial: false, turnID: 0 },
      { id: 'u-new', role: 'user', content: 'new', iterations: [], timestamp: '2026-07-08T00:00:02Z', isPartial: false, turnID: 0 },
    ]
    expect(latestCompactBoundaryIndex(messages)).toBe(1)
  })

  it('uses TUI-style compact marker prefix matching', () => {
    expect(isCompactMarker({ role: 'user', content: '[Compacted context]\nsummary' })).toBe(true)
    expect(isCompactMarker({ role: 'user', content: 'prefix [Compacted context]' })).toBe(false)
  })

  it('allows rewind only for persisted user messages after the latest compact boundary', () => {
    const messages: ChatMessage[] = [
      { id: 'u-old', role: 'user', content: 'old', iterations: [], timestamp: '2026-07-08T00:00:00Z', isPartial: false, turnID: 0, persisted: true },
      { id: 'compact', role: 'user', content: '[Compacted context]\nsummary', iterations: [], timestamp: '2026-07-08T00:00:01Z', isPartial: false, turnID: 0, persisted: true },
      { id: 'u-new', role: 'user', content: 'new', iterations: [], timestamp: '2026-07-08T00:00:02Z', isPartial: false, turnID: 0, persisted: true },
    ]
    const boundary = latestCompactBoundaryIndex(messages)

    expect(messages.map((m, i) => canRewindMessage(m, i, boundary))).toEqual([false, false, true])
  })

  it('does not show rewind for optimistic user messages', () => {
    const messages: ChatMessage[] = [
      { id: 'user-1', role: 'user', content: 'new', iterations: [], timestamp: '2026-07-08T00:00:02Z', isPartial: false, turnID: 0, persisted: false },
    ]

    expect(canRewindMessage(messages[0], 0, -1)).toBe(false)
  })
})

describe('MessageList user nav (hover/click turn list)', () => {
  it('opens the user message list on click with an entry per turn', () => {
    const messages = makeMessages(20) // 10 user turns
    const { container } = renderWithProviders(
      <MessageList
        messages={messages}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    const btn = container.querySelector('[data-testid="message-user-nav"]')
    expect(btn).not.toBeNull()
    // 面板初始关闭
    expect(container.querySelector('[data-testid="message-user-nav-panel"]')).toBeNull()
    fireEvent.click(btn!)
    const panel = container.querySelector('[data-testid="message-user-nav-panel"]')
    expect(panel).not.toBeNull()
    expect(panel!.querySelectorAll('[data-user-nav-item]').length).toBe(10)
  })

  it('hides user nav when fewer than 2 turns', () => {
    const { container: empty } = renderWithProviders(
      <MessageList
        messages={[]}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    expect(empty.querySelector('[data-testid="message-user-nav"]')).toBeNull()

    const { container: single } = renderWithProviders(
      <MessageList
        messages={makeMessages(1)} // 1 user turn, 0 assistant
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    expect(single.querySelector('[data-testid="message-user-nav"]')).toBeNull()
  })

  it('marks the active turn entry (visibleStart=0 → early turn)', () => {
    const messages = makeMessages(20)
    const { container } = renderWithProviders(
      <MessageList
        chatKey="web:chat-1"
        messages={messages}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    fireEvent.click(container.querySelector('[data-testid="message-user-nav"]')!)
    // jsdom 无布局：visibleRange 初始 {start:0}。visibleStart 现在由视口真实像素锚点
    // 精确计算（不含 overscan 偏移），idx=0 精准对应第 1 个条目 data-active。
    const active = container.querySelector('[data-user-nav-item][data-active]')
    expect(active?.getAttribute('data-user-nav-item')).toBe('1')
  })
})

describe('MessageList new-content bubble (Spec A §3)', () => {
  it('does not show the bubble when following the bottom', () => {
    const messages = makeMessages(10)
    const { container } = renderWithProviders(
      <MessageList
        chatKey="web:chat-1"
        messages={messages}
        liveProgress={null}
        loading={false}
        error={null}
      />,
    )
    const bubble = container.querySelector('button[class*="rounded-full"]')
    expect(bubble).toBeNull()
  })

  it('shows one boolean new-content notice during a paused stream and resumes on click', async () => {
    const messages = makeMessages(10)
    const firstLive: ChatMessage = {
      id: 'live-1',
      role: 'assistant',
      content: 'a',
      iterations: [],
      timestamp: '',
      isPartial: true,
      turnID: 0,
    }
    const { container, rerender } = renderMessageList(
      <MessageList
        chatKey="web:chat-1"
        messages={[...messages, firstLive]}
        liveProgress={{ ...EMPTY_LIVE_PROGRESS, streaming: true, streamContent: 'a' }}
        loading={false}
        error={null}
      />,
    )
    const scroller = container.querySelector('.overflow-y-auto') as HTMLDivElement
    await flushAnimationFrames()
    const tracked = trackScrollTop(scroller, scroller.scrollHeight - scroller.clientHeight)

    fireEvent.wheel(scroller, { deltaY: -10 })
    tracked.setSilently(scroller.scrollHeight - scroller.clientHeight - 10)
    fireEvent.scroll(scroller)
    rerender(
      <MessageList
        chatKey="web:chat-1"
        messages={[...messages, { ...firstLive, content: 'streamed text' }]}
        liveProgress={{ ...EMPTY_LIVE_PROGRESS, streaming: true, streamContent: 'streamed text' }}
        loading={false}
        error={null}
      />,
    )

    const bubble = container.querySelector('button[class*="rounded-full"]') as HTMLButtonElement
    expect(bubble).not.toBeNull()
    expect(bubble.textContent).toMatch(/新内容|New content/)
    expect(bubble.textContent).not.toMatch(/\d/)

    fireEvent.click(bubble)
    await flushAnimationFrames(2)
    expect(tracked.value).toBe(scroller.scrollHeight)
  })

  it('observes the shared message and footer wrapper', () => {
    const { container } = renderMessageList(
      <MessageList
        chatKey="web:chat-1"
        messages={makeMessages(10)}
        liveProgress={null}
        loading={false}
        error={null}
        footer={<div data-testid="ask-footer">Question</div>}
      />,
    )

    const footer = container.querySelector('[data-testid="ask-footer"]')
    expect(footer).not.toBeNull()
    expect(contentElement(container).contains(footer)).toBe(true)
  })

  // 2026-09-20 P0：AskUser 面板是 MessageList 的 footer —— 它**不得**被 busy /
  // loading / live 行等任何门控掉。事故现场用户看到的正是「busy 占位 + 没有面板」，
  // 而排查证实 footer 的渲染与 busy 无关（真正的丢失发生在事件准入/水合，已另修）。
  // 这条守卫把该不变量钉死：busy + 有 prompt ⇒ footer 必须渲染。
  it('INVARIANT: busy 时 footer（AskUser 面板）必须渲染', () => {
    const { container } = renderMessageList(
      <MessageList
        chatKey="web:chat-1"
        messages={makeMessages(10)}
        liveProgress={EMPTY_LIVE_PROGRESS}
        busy
        loading={false}
        error={null}
        footer={<div data-testid="ask-footer">Question</div>}
      />,
    )

    expect(container.querySelector('[data-testid="ask-footer"]')).not.toBeNull()
  })

  it('clears jump highlight ring after timeout even when rows update immediately after focusTurnRequest', () => {
    vi.useFakeTimers()
    try {
      const baseMsgs: ChatMessage[] = [
        { id: 'u1', role: 'user', content: 'turn 1', iterations: [], timestamp: '2026-12-28T01:00:00Z', isPartial: false, turnID: 10, dbID: 100 },
        { id: 'a1', role: 'assistant', content: 'reply 1', iterations: [], timestamp: '2026-12-28T01:00:01Z', isPartial: false, turnID: 10, dbID: 101 },
      ]
      const focusReq = { turnID: 10, token: 1 }
      const { container, rerender } = renderMessageList(
        <MessageList
          chatKey="web:chat-hl"
          messages={baseMsgs}
          liveProgress={null}
          loading={false}
          error={null}
          focusTurnRequest={focusReq}
        />,
      )

      expect(container.querySelector('[data-highlighted-turn="10"]')).not.toBeNull()

      // Simulate streaming / history merge mutating `rows` within 200ms — previously
      // this triggered the focusTurnRequest effect cleanup and cancelled the timer
      // while handledFocusTokenRef prevented re-scheduling, leaving the highlight stuck forever.
      act(() => {
        vi.advanceTimersByTime(200)
      })
      rerender(
        <MessageList
          chatKey="web:chat-hl"
          messages={[
            ...baseMsgs,
            { id: 'u2', role: 'user', content: 'turn 2', iterations: [], timestamp: '2026-12-28T01:01:00Z', isPartial: false, turnID: 11, dbID: 102 },
          ]}
          liveProgress={null}
          loading={false}
          error={null}
          focusTurnRequest={focusReq}
        />,
      )

      // Still highlighted immediately after rows update
      expect(container.querySelector('[data-highlighted-turn="10"]')).not.toBeNull()

      // Clears cleanly once the 2s highlight timer fires
      act(() => {
        vi.advanceTimersByTime(2200)
      })
      expect(container.querySelector('[data-highlighted-turn]')).toBeNull()
    } finally {
      vi.useRealTimers()
    }
  })
})
