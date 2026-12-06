/**
 * /structured 全屏路由：结构化消息流 + 收件箱（深链，供侧栏入口跳转）。
 */
import { Link } from 'react-router-dom'

import { StructuredWorkspace } from '@/structured/StructuredWorkspace'

export function StructuredPage() {
  return (
    <div className="flex h-screen min-h-0 flex-col bg-bg-primary text-text-primary">
      <div className="flex h-9 shrink-0 items-center gap-3 border-b border-border-subtle bg-bg-secondary/85 px-4 backdrop-blur-md">
        <Link
          to="/"
          className="rounded-md border border-border-subtle bg-bg-tertiary/60 px-2 py-0.5 text-[11px] font-medium text-accent transition-colors hover:border-accent/40 hover:bg-bg-tertiary"
        >
          ← 返回会话
        </Link>
        <span className="text-xs font-semibold tracking-tight text-text-primary">结构化消息</span>
        <span className="font-mono text-[10.5px] text-text-muted">汇报 · 提问 · 批复</span>
      </div>
      <div className="min-h-0 flex-1">
        <StructuredWorkspace />
      </div>
    </div>
  )
}
