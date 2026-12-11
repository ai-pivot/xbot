/**
 * Rendering tests for MarkdownRenderer (Spec 4 §3.6).
 *
 * Verifies GFM (tables, lists, strikethrough), math (KaTeX), code blocks with
 * highlight.js tokens, inline code, links, and that the component memoizes on
 * content equality.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { createRef } from 'react'
import '@testing-library/jest-dom'

import { MarkdownRenderer } from '@/components/agent/MarkdownRenderer'
import { WorkspaceActionsContext, type WorkspaceActions } from '@/workspace/workspaceActions'
import { MarkdownSelectionBoundary } from './MarkdownSelectionBoundary'

afterEach(() => vi.unstubAllEnvs())

describe('MarkdownRenderer', () => {
  it('renders canonical attachment images and links through the preview path', () => {
    vi.stubEnv('BASE_URL', '/xbot/session-shortcuts/')
    const { container } = render(<MarkdownRenderer content={'![photo](/api/files/download?key=a&inline=1)\n\n[file](/api/files/download?key=a)\n\n[external](https://example.com/api/files/a)'} />)
    expect(container.querySelector('img')?.getAttribute('src')).toBe('/xbot/session-shortcuts/api/files/download?key=a&inline=1')
    expect(container.querySelectorAll('a')[0].getAttribute('href')).toBe('/xbot/session-shortcuts/api/files/download?key=a')
    expect(container.querySelectorAll('a')[1].getAttribute('href')).toBe('https://example.com/api/files/a')
  })

  it('renders headings, paragraphs, and lists', () => {
    const { container } = render(
      <MarkdownRenderer content={'# Title\n\nA paragraph.\n\n- a\n- b\n'} />,
    )
    expect(container.querySelector('h1')).toHaveTextContent('Title')
    expect(container.querySelectorAll('li')).toHaveLength(2)
  })

  it('renders a GFM table', () => {
    const { container } = render(
      <MarkdownRenderer content={'| a | b |\n| --- | --- |\n| 1 | 2 |\n'} />,
    )
    const table = container.querySelector('table')
    expect(table).not.toBeNull()
    expect(table!.querySelectorAll('tbody tr')).toHaveLength(1)
  })

  it('renders a highlighted code block with a language label', async () => {
    const { container } = render(
      <MarkdownRenderer content={'```ts\nconst x: number = 1\n```'} />,
    )
    const pre = container.querySelector('pre')
    expect(pre).not.toBeNull()
    // language label is rendered
    expect(container.textContent).toContain('ts')
    // highlight.js is async — wait for the hljs class to appear
    await waitFor(() => {
      const code = pre!.querySelector('code')
      expect(code?.className).toContain('hljs')
    })
  })

  it('renders inline code', () => {
    const { container } = render(<MarkdownRenderer content={'use `foo()` please'} />)
    const inline = container.querySelector('code')
    expect(inline).not.toBeNull()
    expect(inline).toHaveTextContent('foo()')
  })

  it('renders inline math and display math (KaTeX)', () => {
    const { container } = render(
      <MarkdownRenderer content={'Inline $a^2 + b^2 = c^2$ here.\n\n$$\nE=mc^2\n$$'} />,
    )
    // KaTeX renders elements with class katex / katex-display
    expect(container.querySelectorAll('.katex').length).toBeGreaterThan(0)
    expect(container.querySelector('.katex-display')).not.toBeNull()
  })

  it('renders LaTeX-style inline and display delimiters', () => {
    const { container } = render(
      <MarkdownRenderer content={'Inline \\(x^2\\) here.\n\n\\[\nE=mc^2\n\\]'} />,
    )
    expect(container.querySelectorAll('.katex').length).toBeGreaterThan(0)
    expect(container.querySelector('.katex-display')).not.toBeNull()
  })

  it('does not convert LaTeX delimiters inside fenced code', () => {
    const { container } = render(
      <MarkdownRenderer content={'```tex\n\\[not math\\]\n```'} />,
    )
    expect(container.querySelector('.katex')).toBeNull()
    expect(container.querySelector('code')).toHaveTextContent('\\[not math\\]')
  })

  it('streaming: an unclosed trailing $$ block is clipped, not leaked as literal markers', () => {
    // Regression (mermaid-style guard for math): during streaming the content
    // snapshot can end mid-formula. remark-math only recognizes PAIRED $$ —
    // the unclosed delimiter renders as a literal "$$" and the partial TeX
    // body (\begin{aligned}, \\, &, \item) leaks through the markdown parser
    // as hard breaks / empty lists / stray markers that pile up at the bottom.
    const partial = '推导如下：\n\n$$\n\\begin{aligned}\nx &= 1 \\\\\ny &= 2 \\\\'
    const { container } = render(<MarkdownRenderer content={partial} streaming visibleChars={9999} />)
    const text = container.textContent ?? ''
    expect(text).not.toContain('$$')
    expect(text).not.toContain('\\begin{aligned}')
    // 完整的前置文本仍在
    expect(text).toContain('推导如下：')
  })

  it('streaming: a CLOSED $$ block before the unclosed tail still renders as KaTeX', () => {
    const partial = '完整公式 $E=mc^2$ 渲染。\n\n$$\n\\begin{aligned}\nx &= 1 \\\\'
    const { container } = render(<MarkdownRenderer content={partial} streaming visibleChars={9999} />)
    // 已闭合的行内公式正常渲染
    expect(container.querySelectorAll('.katex').length).toBeGreaterThan(0)
    // 尾部未闭合块被截掉
    const text = container.textContent ?? ''
    expect(text).not.toContain('$$')
    expect(text).not.toContain('\\begin{aligned}')
  })

  it('streaming: unclosed \\[ display delimiter (normalized to $$) is clipped too', () => {
    const partial = '推导：\n\n\\[\nE = mc^2\n\\begin{aligned}'
    const { container } = render(<MarkdownRenderer content={partial} streaming visibleChars={9999} />)
    const text = container.textContent ?? ''
    expect(text).not.toContain('$$')
    expect(text).not.toContain('E = mc^2')
    expect(text).toContain('推导：')
  })

  it('streaming: an unclosed trailing inline $ is clipped to end of line', () => {
    const partial = '前文完整。行内公式 $x^2 + '
    const { container } = render(<MarkdownRenderer content={partial} streaming visibleChars={9999} />)
    const text = container.textContent ?? ''
    expect(text).toContain('前文完整')
    expect(text).not.toContain('$')
    expect(text).not.toContain('x^2')
  })

  it('streaming: $$ inside fenced code does not trigger clipping', () => {
    const partial = '```bash\necho $$\n```\n\n尾部普通文本'
    const { container } = render(<MarkdownRenderer content={partial} streaming visibleChars={9999} />)
    const text = container.textContent ?? ''
    expect(text).toContain('echo $')
    expect(text).toContain('尾部普通文本')
  })

  it('streaming: a shorter fence or a fence with a suffix does not close a literal block', () => {
    const code = '```\necho $$\n````not a closing fence\n\\(literal\\)'
    const content = '前文\n\n````text\n' + code + '\n````\n\n尾部普通文本'
    const { container } = render(<MarkdownRenderer content={content} streaming visibleChars={9999} />)
    expect(container.querySelector('pre code')?.textContent).toBe(code + '\n')
    expect(container.textContent).toContain('尾部普通文本')
  })

  it('non-streaming: unclosed math is NOT clipped (finished content is authoritative)', () => {
    // 完成态（流结束/历史消息）内容即权威 —— 不截断。remark-math 的 math-flow
    // 会把未闭合 $$ 到结尾吞进 KaTeX（现状行为），与 streaming 截断形成对照。
    const partial = '完成但未闭合：\n\n$$\nx = 1'
    const { container } = render(<MarkdownRenderer content={partial} />)
    expect(container.querySelector('.katex')).not.toBeNull()
  })

  it('renders links with safe target/rel', () => {
    const { container } = render(
      <MarkdownRenderer content={'[xbot](https://example.com)'} />,
    )
    const link = container.querySelector('a')
    expect(link).toHaveAttribute('target', '_blank')
    expect(link).toHaveAttribute('rel', 'noopener noreferrer')
  })

  it('keeps markdown syntax after a bare URL out of the link (GFM greedy autolink)', () => {
    // 2026-11-09 用户报告：`**https://…/pull/92**（`branch` → `main`…）` 里
    // GFM 的字面 autolink 一直吞到下一个空白 ⇒ 显示字面 `**`，链接 href 变成
    // `…/92**（`branch``（点开是 404），后面的行内代码也失去样式。
    const content =
      'PR 已提: **https://github.com/MindLab-Research/mint-ops/pull/92**（`ops/prd-console-20261107` → `main`, 1 文件 +9/-5, mergeable, 工作树干净）。'
    const { container } = render(<MarkdownRenderer content={content} noDebounce />)

    const link = container.querySelector('strong a')
    expect(link).not.toBeNull()
    expect(link).toHaveAttribute('href', 'https://github.com/MindLab-Research/mint-ops/pull/92')
    expect(link).toHaveTextContent('https://github.com/MindLab-Research/mint-ops/pull/92')
    expect(container.textContent).not.toContain('**')
    expect(container.textContent).toContain('（')

    const code = [...container.querySelectorAll('code')].map((node) => node.textContent)
    expect(code).toEqual(['ops/prd-console-20261107', 'main'])
  })

  it('renders strikethrough via GFM', () => {
    const { container } = render(<MarkdownRenderer content={'~~deleted~~'} />)
    expect(container.querySelector('del')).not.toBeNull()
  })

  it('clips already-rendered markdown on typewriter ticks without replacing the tree', () => {
    const { container, rerender } = render(
      <MarkdownRenderer content={'Hello **world**'} streaming visibleChars={5} />,
    )
    const paragraph = container.querySelector('p')
    expect(container.textContent).toBe('Hello')

    rerender(<MarkdownRenderer content={'Hello **world**'} streaming visibleChars={11} />)

    expect(container.querySelector('p')).toBe(paragraph)
    expect(container.textContent).toBe('Hello world')
    expect(container.querySelector('strong')).toHaveTextContent('world')
  })

  it('memoizes: re-render with same content keeps the same DOM text', () => {
    const { container, rerender } = render(<MarkdownRenderer content={'hello'} />)
    const before = container.innerHTML
    rerender(<MarkdownRenderer content={'hello'} />)
    expect(container.innerHTML).toBe(before)
  })

  it('keeps a native selection in a revealed paragraph while the typewriter advances', () => {
    const content = '101 102 103 104 105 106 107 108 109 110\n\nSecond paragraph still revealing'
    const { container, rerender } = render(<MarkdownRenderer content={content} streaming visibleChars={45} />)
    const text = container.querySelector('p')!.firstChild!
    const range = document.createRange()
    range.setStart(text, 32)
    range.setEnd(text, 39)
    const selection = document.getSelection()!
    selection.removeAllRanges()
    selection.addRange(range)
    expect(selection.toString()).toBe('109 110')

    rerender(<MarkdownRenderer content={content} streaming visibleChars={47} />)

    expect(selection.toString()).toBe('109 110')
    expect(range.startOffset).toBe(32)
    expect(range.endOffset).toBe(39)
  })

  it('keeps a native selection when more characters appear in the same text node', () => {
    const content = 'abcdefghijklmnopqrstuvwxyz'
    const { container, rerender } = render(<MarkdownRenderer content={content} streaming visibleChars={10} />)
    const text = container.querySelector('p')!.firstChild!
    const range = document.createRange()
    range.setStart(text, 3)
    range.setEnd(text, 6)
    const selection = document.getSelection()!
    selection.removeAllRanges()
    selection.addRange(range)
    expect(selection.toString()).toBe('def')

    rerender(<MarkdownRenderer content={content} streaming visibleChars={12} />)

    expect(container.querySelector('p')).toHaveTextContent('abcdefghijkl')
    expect(selection.toString()).toBe('def')
  })

  it('restores the remaining text without clearing selection when streaming ends', () => {
    const content = '😀 abcdefghijklmnopqrstuvwxyz'
    const { container, rerender } = render(<MarkdownRenderer content={content} streaming visibleChars={8} />)
    const text = container.querySelector('p')!.firstChild!
    const range = document.createRange()
    range.setStart(text, 3)
    range.setEnd(text, 6)
    const selection = document.getSelection()!
    selection.removeAllRanges()
    selection.addRange(range)
    expect(selection.toString()).toBe('abc')

    rerender(<MarkdownRenderer content={content} />)

    expect(container.querySelector('p')).toHaveTextContent(content)
    expect(selection.toString()).toBe('abc')
  })

  it.each([false, true])('preserves selection across streaming reparses (backwards=%s)', (backwards) => {
    const content = '😀 first **selected** paragraph\n\nSecond paragraph'
    const { container, rerender } = render(<MarkdownRenderer content={content} streaming visibleChars={100} />)
    const start = container.querySelector('strong')!.firstChild!
    const end = container.querySelectorAll('p')[1].firstChild!
    const selection = document.getSelection()!
    selection.setBaseAndExtent(backwards ? end : start, backwards ? 6 : 0, backwards ? start : end, backwards ? 0 : 6)
    const quote = selection.toString()

    rerender(<MarkdownRenderer content={content + ' grows'} streaming visibleChars={100} />)

    expect(container.textContent).toContain('Second paragraph grows')
    expect(selection.toString()).toBe(quote)
    const restored = selection.getRangeAt(0)
    expect(selection.anchorNode).toBe(backwards ? restored.endContainer : restored.startContainer)
    expect(selection.anchorOffset).toBe(backwards ? restored.endOffset : restored.startOffset)
    selection.removeAllRanges()
    rerender(<MarkdownRenderer content={content + ' grows again'} streaming visibleChars={100} />)
    expect(selection.isCollapsed).toBe(true)
  })

  it('does not serialize a long DOM prefix to preserve streaming selection', () => {
    const content = 'x'.repeat(20000)
    const { container, rerender } = render(<MarkdownRenderer content={content} streaming visibleChars={30000} />)
    const text = container.querySelector('p')!.firstChild!
    document.getSelection()!.setBaseAndExtent(text, 1, text, 4)
    const serialize = vi.spyOn(Range.prototype, 'toString')
    try {
      rerender(<MarkdownRenderer content={content + ' appended'} streaming visibleChars={30000} />)
      expect(serialize).not.toHaveBeenCalled()
      expect(container.textContent).toContain('appended')
    } finally { serialize.mockRestore(); document.getSelection()!.removeAllRanges() }
  })

  it('bounds selection traversal for short replies with many text nodes', () => {
    const rootRef = createRef<HTMLDivElement>()
    const view = (content: string) => <MarkdownSelectionBoundary rootRef={rootRef} className="" content={content} streaming>
      {Array.from({ length: 300 }, (_, index) => <span key={index}>x</span>)}{content}
    </MarkdownSelectionBoundary>
    const { container, rerender } = render(view('initial'))
    const text = container.querySelector('span')!.firstChild!
    document.getSelection()!.setBaseAndExtent(text, 0, text, 1)
    const serialize = vi.spyOn(Range.prototype, 'toString')
    const walk = vi.spyOn(TreeWalker.prototype, 'nextNode')
    try {
      rerender(view('initial appended'))
      expect(serialize).not.toHaveBeenCalled()
      expect(walk.mock.calls.length).toBeLessThanOrEqual(257)
      expect(container.textContent).toContain('appended')
    } finally { serialize.mockRestore(); walk.mockRestore(); document.getSelection()!.removeAllRanges() }
  })

  it('does not reattach a selection when the selected Markdown text changes', () => {
    const content = '**selected'
    const { container, rerender } = render(<MarkdownRenderer content={content} streaming visibleChars={100} />)
    const selection = document.getSelection()!
    selection.setBaseAndExtent(container.querySelector('p')!.firstChild!, 0, container.querySelector('p')!.firstChild!, 10)
    rerender(<MarkdownRenderer content={content + '**'} streaming visibleChars={100} />)
    expect(container.textContent).toBe('selected')
    expect(selection.isCollapsed).toBe(true)
  })

  // --- Streaming inline-code regression tests ---
  // Reproduces the bug where inline <code> blocks render empty during SSE
  // streaming. The root cause: when content grows past a backtick pair, the
  // markdown structure changes (a <code> element appears). clipTextNodes walks
  // all Text nodes in document order and blanks those beyond visibleChars. If
  // sourceRef fails to restore the code text on the next typewriter tick, the
  // code stays empty.

  it('streaming one char at a time: inline code is not empty after stream passes it', () => {
    const full = 'use `foo()` please'
    const { container, rerender } = render(
      <MarkdownRenderer content={full.charAt(0)} streaming visibleChars={1} />,
    )
    for (let i = 2; i <= full.length; i++) {
      rerender(<MarkdownRenderer content={full.slice(0, i)} streaming visibleChars={i} />)
    }
    const code = container.querySelector('code')
    expect(code).not.toBeNull()
    expect(code).toHaveTextContent('foo()')
  })

  it('typewriter catches up past a single inline code: code is not empty', () => {
    // content already complete (SSE pushed full text), visibleChars lags behind
    const full = 'ab `cd` ef'
    const { container, rerender } = render(
      <MarkdownRenderer content={full} streaming visibleChars={2} />,
    )
    for (let v = 3; v <= 20; v++) {
      rerender(<MarkdownRenderer content={full} streaming visibleChars={v} />)
    }
    const code = container.querySelector('code')
    expect(code).not.toBeNull()
    expect(code).toHaveTextContent('cd')
  })

  it('streaming through multiple inline codes: none should be empty after full visible', () => {
    // Mirrors the real-world report: several inline codes, earlier ones
    // rendered empty while later ones had content.
    const full = 'a `b` c `d` e'
    const { container, rerender } = render(
      <MarkdownRenderer content={full} streaming visibleChars={0} />,
    )
    for (let v = 1; v <= 20; v++) {
      rerender(<MarkdownRenderer content={full} streaming visibleChars={v} />)
    }
    const codes = container.querySelectorAll('p code')
    expect(codes).toHaveLength(2)
    expect(codes[0]).toHaveTextContent('b')
    expect(codes[1]).toHaveTextContent('d')
  })

  it('content grows mid-stream to introduce a code block: code not empty after catch-up', () => {
    // Simulate: content starts as plain text, then grows to include a closed
    // backtick pair. visibleChars continues advancing past the code.
    const { container, rerender } = render(
      <MarkdownRenderer content={'hello world'} streaming visibleChars={5} />,
    )
    // content grows to introduce inline code
    rerender(<MarkdownRenderer content={'hello `world` end'} streaming visibleChars={5} />)
    // typewriter catches up past the code
    for (let v = 6; v <= 30; v++) {
      rerender(<MarkdownRenderer content={'hello `world` end'} streaming visibleChars={v} />)
    }
    const code = container.querySelector('code')
    expect(code).not.toBeNull()
    expect(code).toHaveTextContent('world')
  })

  it('SSE char-by-char with visibleChars lagging: inline code not empty after catch-up', () => {
    // Simulate real SSE: content grows one char per event, visibleChars lags
    // behind by a few chars (typewriter animation delay).
    const full = '已部署。`在 state 变化时不重新处理 DOM` 现在依赖 `[html, storeVersion]`'
    const { container, rerender } = render(
      <MarkdownRenderer content={full.slice(0, 1)} streaming visibleChars={1} />,
    )
    for (let i = 2; i <= full.length; i++) {
      const content = full.slice(0, i)
      // visibleChars lags 3 chars behind content length (typewriter delay)
      const vc = Math.max(0, i - 3)
      rerender(<MarkdownRenderer content={content} streaming visibleChars={vc} />)
    }
    // typewriter catches up fully
    for (let v = full.length; v <= full.length + 5; v++) {
      rerender(<MarkdownRenderer content={full} streaming visibleChars={v} />)
    }
    const codes = container.querySelectorAll('p code')
    expect(codes.length).toBeGreaterThanOrEqual(2)
    for (const code of codes) {
      expect(code.textContent).not.toBe('')
    }
  })

  it('content grows and visibleChars catches up: inline code not empty after backtick closes', () => {
    // Reproduces the user-reported bug: SSE pushes content incrementally,
    // visibleChars lags behind. When the closing backtick arrives, the code
    // span is formed. But if clipTextNodes blanks the code text and sourceRef
    // fails to restore it on the next tick, the code stays empty.
    const { container, rerender } = render(
      <MarkdownRenderer content={'ab `cd'} streaming visibleChars={3} />,
    )
    // SSE pushes the closing backtick; content now has a complete code span.
    // visibleChars still lags (typewriter hasn't caught up).
    rerender(<MarkdownRenderer content={'ab `cd` ef'} streaming visibleChars={3} />)
    // Typewriter catches up past the code.
    for (let v = 4; v <= 20; v++) {
      rerender(<MarkdownRenderer content={'ab `cd` ef'} streaming visibleChars={v} />)
    }
    const code = container.querySelector('code')
    expect(code).not.toBeNull()
    expect(code).toHaveTextContent('cd')
  })

  it('content and visibleChars interleave: no empty code after full catch-up', () => {
    // Simulate realistic SSE + typewriter interleaving: content grows by a
    // few chars, then visibleChars catches up, then content grows again.
    const { container, rerender } = render(
      <MarkdownRenderer content={'hello'} streaming visibleChars={0} />,
    )
    const steps: [string, number][] = [
      ['hello `wo', 2],
      ['hello `wo', 5],
      ['hello `world`', 5],
      ['hello `world` end', 8],
      ['hello `world` end', 20],
    ]
    for (const [content, vc] of steps) {
      rerender(<MarkdownRenderer content={content} streaming visibleChars={vc} />)
    }
    const code = container.querySelector('code')
    expect(code).not.toBeNull()
    expect(code).toHaveTextContent('world')
  })

  it('strips YAML frontmatter instead of rendering it as a heading (regression)', () => {
    const src = `---
name: sglang-bench
description: "SGLang 推理服务 benchmark 方法论"
---

# 正文

A paragraph.`
    const { container } = render(<MarkdownRenderer content={src} />)
    // Body renders normally…
    expect(container.querySelector('h1')).toHaveTextContent('正文')
    expect(container.textContent).toContain('A paragraph.')
    // …but the frontmatter is NOT swallowed into an <h2> (old setext bug).
    const h2s = Array.from(container.querySelectorAll('h2'))
    expect(h2s.some((h) => h.textContent?.includes('sglang-bench'))).toBe(false)
  })

  it('renders markdown images — history messages display pasted/uploaded media inline (UserMessage → shared MarkdownRenderer)', async () => {
    // 粘贴上传的图片以 ![name](/api/files/download?key=...&inline=1) markdown 落进消息正文，
    // 历史消息（DB 存的 markdown）经 UserMessage → MarkdownRenderer 渲染：
    // ① markdown image → 自定义 img 组件（max-w-full 圆角 lazy）
    // ② 同源相对 URL 必须经 defaultUrlTransform（percent-encoded key 无裸冒号 → relative → 放行）
    const { container } = render(
      <MarkdownRenderer
        content={'![photo.png](/api/files/download?key=uploads%2Fweb%3Achat-1%2Fabc.png&inline=1)\n\n正文段落。'}
      />,
    )
    const img = container.querySelector('img')
    if (!img) throw new Error('markdown image did not render (img element missing)')
    // URL 原样保留（relative URL 不被 sanitize 剥掉）
    expect(img).toHaveAttribute('src', '/api/files/download?key=uploads%2Fweb%3Achat-1%2Fabc.png&inline=1')
    expect(img).toHaveAttribute('alt', 'photo.png')
    // 宽度约束样式在（消息内联不撑破）
    expect(img.className).toContain('max-w-full')
    // 正文正常渲染
    expect(container.textContent).toContain('正文段落。')
  })

  it('renders non-image file references as markdown links (attachment → clickable download link)', async () => {
    const { container } = render(
      <MarkdownRenderer content={'[data.bin](/api/files/download?key=uploads%2Fweb%2Fc%2Fbin-key)'} />,
    )
    const a = container.querySelector('a')
    if (!a) throw new Error('markdown link did not render (a element missing)')
    expect(a).toHaveAttribute('href', '/api/files/download?key=uploads%2Fweb%2Fc%2Fbin-key')
    expect(a).toHaveAttribute('target', '_blank')
  })
})

/**
 * 2026-10-30 P0 回归 —— 代码块「已复制」复位定时器泄漏。
 *
 * 与 UserMessage 是同一类故障：`CopyButton` 里裸调
 * `setTimeout(() => setCopied(false), 1200)`，代码块所在的消息在 1200ms 内被
 * 虚拟滚动回收 / 切会话卸载后回调仍在跑；测试环境 teardown 之后 jsdom 的
 * `window` 已销毁 ⇒ 回调路径抛 `ReferenceError: window is not defined` 的
 * **未捕获异常**：用例全过但 vitest 退出码非 0，拦掉所有人的 pre-commit。
 *
 * 两条用例分别锁：卸载必须清理 / 卸载后剪贴板 promise 才 resolve 时不许再起 timer。
 */
describe('MarkdownRenderer — copy-confirmation reset timer cleanup (2026-10-30 regression)', () => {
  const FENCE = '```js\nconst a = 1\n```'

  function mockClipboard() {
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.assign(navigator, { clipboard: { writeText } })
    return writeText
  }

  function copyButton(): HTMLElement {
    return screen.getByLabelText('Copy code')
  }

  // 剪贴板 .then 回调、定时器回调都会触发 setState：必须包在 act 里。
  async function flushClipboard() {
    await act(async () => {
      await Promise.resolve()
      await Promise.resolve()
    })
  }

  const tick = async (ms: number) => {
    await act(async () => {
      await vi.advanceTimersByTimeAsync(ms)
    })
  }

  beforeEach(() => {
    vi.useFakeTimers()
  })

  afterEach(() => {
    vi.restoreAllMocks()
    vi.useRealTimers()
  })

  it('① unmount 早于 1200ms 时清掉复位定时器（定时器回调不再执行、无错误输出）', async () => {
    const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    mockClipboard()

    // 直接盯「那个 1200ms 回调到底有没有被执行」：泄漏的实现在卸载后依然会触发它。
    const fakeSetTimeout = globalThis.setTimeout
    let resetRuns = 0
    vi.spyOn(globalThis, 'setTimeout').mockImplementation(((
      fn: TimerHandler,
      ms?: number,
      ...args: unknown[]
    ) => fakeSetTimeout(((...passed: unknown[]) => {
      if (ms === 1200) resetRuns += 1
      return (fn as (...x: unknown[]) => void)(...passed)
    }) as TimerHandler, ms, ...args)) as unknown as typeof setTimeout)

    const { unmount } = render(<MarkdownRenderer content={FENCE} />)

    fireEvent.click(copyButton())
    await flushClipboard()
    expect(resetRuns).toBe(0) // 还没到点

    unmount() // 1200ms 之前卸载
    await tick(2000) // 推进到 2000ms：被清理掉的定时器不该再执行
    expect(resetRuns).toBe(0)
    expect(errorSpy).not.toHaveBeenCalled()
  })

  it('② 卸载后剪贴板 promise 才 resolve：不排复位定时器、不报错', async () => {
    const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    let release: () => void = () => {}
    const pending = new Promise<void>((resolve) => { release = resolve })
    Object.assign(navigator, { clipboard: { writeText: vi.fn().mockReturnValue(pending) } })

    const fakeSetTimeout = globalThis.setTimeout
    let resetScheduled = 0
    vi.spyOn(globalThis, 'setTimeout').mockImplementation(((
      fn: TimerHandler,
      ms?: number,
      ...args: unknown[]
    ) => {
      if (ms === 1200) resetScheduled += 1
      return fakeSetTimeout(fn, ms, ...args)
    }) as unknown as typeof setTimeout)

    const { unmount } = render(<MarkdownRenderer content={FENCE} />)
    fireEvent.click(copyButton())
    unmount()

    await act(async () => { release() })
    await flushClipboard()

    expect(resetScheduled).toBe(0) // 卸载后不再起定时器
    expect(errorSpy).not.toHaveBeenCalled()
  })

  it('makes workspace inline file chips and file:// links clickable deep-links', () => {
    const openFile = vi.fn(() => true)
    const actions: WorkspaceActions = {
      hasOpener: true,
      openFile,
      openDiff: vi.fn(() => false),
      openReview: vi.fn(() => false),
      openBackgroundTask: vi.fn(() => false),
    }
    const { container } = render(
      <WorkspaceActionsContext.Provider value={actions}>
        <MarkdownRenderer
          content={
            'Inspect `web/src/App.tsx:42` and `localhost:3000`, or jump to [patch](file:///repo/tools/apply_patch.go#L18).'
          }
        />
      </WorkspaceActionsContext.Provider>,
    )

    const chip = container.querySelector('[data-file-chip="web/src/App.tsx"]')!
    expect(chip).not.toBeNull()
    fireEvent.click(chip)
    expect(openFile).toHaveBeenCalledWith('web/src/App.tsx:42', { split: false })

    // Non-file host:port code span must NOT become an interactive file chip
    const codes = Array.from(container.querySelectorAll('code'))
    const localhostChip = codes.find((el) => el.textContent === 'localhost:3000')!
    expect(localhostChip.getAttribute('data-file-chip')).toBeNull()

    const link = container.querySelector('[data-testid="md-file-link"]')!
    fireEvent.click(link, { ctrlKey: true })
    expect(openFile).toHaveBeenCalledWith('file:///repo/tools/apply_patch.go#L18', { split: true })
  })

  it('fades newly revealed prose chunks in transient v4-tw-reveal spans and folds them on finish', () => {
    const content = 'Hello streaming ink world'
    const { container, rerender } = render(
      <MarkdownRenderer content={content} streaming visibleChars={5} />,
    )
    expect(container.textContent).toBe('Hello')

    rerender(<MarkdownRenderer content={content} streaming visibleChars={15} />)
    expect(container.textContent).toBe('Hello streaming')
    const fadeSpans = container.querySelectorAll('span.v4-tw-reveal[data-tw-fade="1"]')
    expect(fadeSpans.length).toBeGreaterThan(0)
    expect(fadeSpans[fadeSpans.length - 1].textContent).toBe(' streaming')

    rerender(<MarkdownRenderer content={content} streaming={false} visibleChars={undefined} />)
    expect(container.textContent).toBe(content)
    expect(container.querySelectorAll('span[data-tw-fade="1"]').length).toBe(0)
  })

  it('hides unreached future paragraphs, list items, and code blocks during streaming to prevent height jumping', () => {
    const content = [
      'First paragraph text.',
      '',
      '- Bullet one',
      '- Bullet two',
      '',
      '```bash',
      'echo hello',
      '```',
    ].join('\n')

    const { container, rerender } = render(
      <MarkdownRenderer content={content} streaming visibleChars={10} />,
    )
    // Only inside first paragraph: future list and code block must be hidden (0px height)
    const ul = container.querySelector('ul')!
    const codeBlock = container.querySelector('.md-code-block')!
    expect(ul.getAttribute('data-tw-hidden')).toBe('1')
    expect(codeBlock.getAttribute('data-tw-hidden')).toBe('1')

    // Once streaming finishes, everything is revealed with zero data-tw-hidden left
    rerender(<MarkdownRenderer content={content} streaming={false} visibleChars={undefined} />)
    expect(container.querySelectorAll('[data-tw-hidden="1"]').length).toBe(0)
  })

  it('never wraps structural whitespace under .markdown-body in fade spans and never flashes stale content when streaming ends', () => {
    const initial = '首段'
    const full = '首先我们需要排查。\n\n1. 第一项\n2. 第二项\n\n结尾段落。'
    const { container, rerender } = render(
      <MarkdownRenderer content={initial} streaming visibleChars={2} />,
    )
    rerender(<MarkdownRenderer content={full} streaming visibleChars={16} />)
    // Direct children of .markdown-body must NEVER be transient v4-tw-reveal spans
    const mdBody = container.querySelector('.markdown-body')!
    const directFadeSpans = Array.from(mdBody.children).filter(
      (el) => el.getAttribute('data-tw-fade') === '1',
    )
    expect(directFadeSpans.length).toBe(0)

    // When streaming flips true → false, content must NEVER flash back to `initial`
    rerender(<MarkdownRenderer content={full} streaming={false} visibleChars={undefined} />)
    expect(container.textContent).toContain('结尾段落')
  })
})
