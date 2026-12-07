/**
 * ThinkingLine — 思考折叠行（设计稿 1:1 统一形态）。
 *
 * LiveIteration（流式）与 TurnBody（committed 历史）共用同一形态：
 * brain 图标 + label，展开内容为 border-l-2 缩进块。
 * label 由调用方传入（live = 流式字数增长；commit = 耗时秒数）。
 * 无展开箭头指示器（用户要求删除）；点击热区仅覆盖图标+文字内容
 * 宽度（w-fit），点行内空白不触发。
 *
 * 展开/收起动画复用 AnimatedCollapse（CSS grid 0fr→1fr 180ms 过渡，
 * 与 FoldedToolGroup 的折叠动画同一形态）；lazy + unmountOnClose 保持
 * 轻量 —— 折叠时 reasoning markdown 不参与渲染。
 */
import { memo, useState, type ReactNode } from 'react'
import { Brain } from 'lucide-react'


import { AnimatedCollapse } from '@/components/ui/animated-collapse'

interface ThinkingLineProps {
  /** brain 图标后的文本（耗时秒数 / 字数 / SweepText 流式态）。 */
  label: ReactNode
  children: ReactNode
  defaultOpen?: boolean
  /**
   * Optional globally-unique key (scoped by turn + iteration + content fingerprint)
   * so virtualized scroll-away & remount preserves an explicitly expanded thinking
   * block without collapsing or flashing. Never leaks across sessions/turns.
   */
  persistKey?: string
}

const MAX_PERSISTED_THINKING_KEYS = 200
const thinkingOpenCache = new Map<string, boolean>()

function setThinkingOpenCached(key: string, value: boolean): void {
  if (thinkingOpenCache.has(key)) {
    thinkingOpenCache.delete(key)
  } else if (thinkingOpenCache.size >= MAX_PERSISTED_THINKING_KEYS) {
    const oldest = thinkingOpenCache.keys().next().value
    if (oldest !== undefined) thinkingOpenCache.delete(oldest)
  }
  thinkingOpenCache.set(key, value)
}

/**
 * ⚠️ memo：TurnBody/LiveIteration 每帧都会重渲染（liveProgress 引用每帧变化），
 * 每个迭代一个 ThinkingLine —— 没有 memo 时每个流式帧都会重渲染全部迭代的
 * Brain 图标 + <button>（trace 实测 lucide 4.0% + button/Slot 4.5%）。
 * props = {label, children, defaultOpen, persistKey}。
 */
export const ThinkingLine = memo(function ThinkingLine({
  label,
  children,
  defaultOpen = false,
  persistKey,
}: ThinkingLineProps) {
  const [open, setOpen] = useState(() =>
    persistKey !== undefined ? (thinkingOpenCache.get(persistKey) ?? defaultOpen) : defaultOpen,
  )
  const toggle = () => {
    setOpen((prev) => {
      const next = !prev
      if (persistKey !== undefined) setThinkingOpenCached(persistKey, next)
      return next
    })
  }
  return (
    <div>
      {/* 点击热区仅收缩到图标+文字内容宽度（w-fit）——不占满整行，点行内空白不触发展开 */}
      <button
        type="button"
        data-testid="thinking-line"
        onClick={toggle}
        className="flex h-6 w-fit max-w-full cursor-pointer items-center gap-1.5 rounded-md px-1.5 text-left text-[11.5px] font-medium leading-none text-text-muted/90 transition-colors hover:bg-text-primary/[0.04] hover:text-text-secondary"
      >
        <Brain className="shrink-0 opacity-75" size={12} />
        <span className="min-w-0 truncate text-left">{label}</span>
      </button>
      <AnimatedCollapse open={open} lazy unmountOnClose>
        {/* 展开文字 dim（用户要求）：muted 色 + 降透明度，弱于正文 */}
        <div
          className="mt-1.5 border-l border-border-subtle pl-3 text-[12.5px] leading-relaxed text-text-muted/85"
        >
          {children}
        </div>
      </AnimatedCollapse>
    </div>
  )
})

