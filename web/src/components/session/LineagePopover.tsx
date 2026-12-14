import { useCallback, useMemo, useState } from 'react'
import { ArrowUpRight, Columns2, GitFork, Loader2 } from 'lucide-react'
import { toast } from 'sonner'

import { promoteSideSession, switchRewindBranch } from '@/components/agent/api'
import { useSessionLineage } from '@/hooks/useSessionLineage'
import { dispatchSessionHistoryInvalidated, notifyLineageChanged } from '@/lib/sessionEvents'
import { useI18n } from '@/providers/i18n'
import { cn } from '@/lib/utils'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from '@/components/ui/tooltip'
import type { SessionStore } from '@/hooks/useSessionStore'
import type { TabManager } from '@/hooks/useTabManager'
import type { LineageNode, SessionSelector } from '@/types/shared'

export interface LineagePopoverProps {
  session?: SessionSelector | null
  sessionStore: SessionStore
  tabManager?: TabManager
  /** Optional override for isolated unit tests. */
  nodesOverride?: LineageNode[]
}

interface OrderedTreeRow {
  node: LineageNode
  depth: number
}

function buildOrderedDAG(nodes: LineageNode[]): OrderedTreeRow[] {
  if (!nodes.length) return []
  const byID = new Map<number, LineageNode>()
  const children = new Map<number, LineageNode[]>()
  const roots: LineageNode[] = []

  for (const n of nodes) {
    byID.set(n.tenant_id, n)
  }
  for (const n of nodes) {
    const pid = n.parent_tenant_id ?? 0
    if (pid > 0 && pid !== n.tenant_id && byID.has(pid)) {
      const list = children.get(pid) ?? []
      list.push(n)
      children.set(pid, list)
    } else {
      roots.push(n)
    }
  }

  const out: OrderedTreeRow[] = []
  const visited = new Set<number>()
  const walk = (n: LineageNode, depth: number) => {
    if (visited.has(n.tenant_id)) return
    visited.add(n.tenant_id)
    out.push({ node: n, depth: Math.min(depth, 5) })
    const kids = children.get(n.tenant_id) ?? []
    for (const k of kids) walk(k, depth + 1)
  }
  for (const r of roots) walk(r, 0)
  for (const n of nodes) walk(n, 0)
  return out
}

function nodeGlyph(n: LineageNode): string {
  if (n.is_current) return '●'
  if (n.deleted) return '⊗'
  if (n.visibility === 'rewind_archived') return '◈'
  if (n.visibility === 'side') return '?'
  return '○'
}

export function LineagePopover({
  session,
  sessionStore,
  tabManager,
  nodesOverride,
}: LineagePopoverProps) {
  const { locale } = useI18n()
  const isZh = (locale ?? 'zh-CN').startsWith('zh')
  const { lineage, refresh } = useSessionLineage(nodesOverride ? null : session)
  const [open, setOpen] = useState(false)
  const [busyID, setBusyID] = useState<number | null>(null)

  const nodes = useMemo(
    () => (nodesOverride ? nodesOverride : lineage.nodes ?? []),
    [nodesOverride, lineage.nodes],
  )
  const orderedRows = useMemo(() => buildOrderedDAG(nodes), [nodes])

  const handleOpenNode = useCallback(
    async (node: LineageNode, split: boolean) => {
      if (node.deleted) return
      if (node.visibility === 'rewind_archived') {
        if (!session?.chatID) return
        setBusyID(node.tenant_id)
        try {
          await switchRewindBranch(
            { channel: session.channel || 'web', chatID: session.chatID },
            node.tenant_id,
          )
          dispatchSessionHistoryInvalidated(session.channel || 'web', session.chatID)
          notifyLineageChanged()
          await sessionStore.switchSession(session.chatID, session.channel || 'web')
          setOpen(false)
        } catch (e) {
          toast.error(e instanceof Error ? e.message : (isZh ? '切换时间线分支失败' : 'Switch branch failed'))
        } finally {
          setBusyID(null)
        }
        return
      }

      if (split && tabManager) {
        if (node.is_current) {
          setOpen(false)
          return
        }
        tabManager.openTab({
          type: 'agent',
          title: node.label || node.chat_id,
          icon: 'bot',
          closable: true,
          data: {
            filePath: node.chat_id,
            channel: node.channel || 'web',
            splitCompanion: true,
          },
        })
        setOpen(false)
        return
      }

      await sessionStore.switchSession(node.chat_id, node.channel || 'web')
      setOpen(false)
    },
    [isZh, session, sessionStore, tabManager],
  )

  const handlePromote = useCallback(
    async (node: LineageNode) => {
      setBusyID(node.tenant_id)
      try {
        await promoteSideSession({ channel: node.channel || 'web', chatID: node.chat_id }, node.label)
        notifyLineageChanged()
        await refresh()
        await sessionStore.refresh()
        toast.success(isZh ? '已提升为正式会话' : 'Promoted to sidebar session')
      } catch (e) {
        toast.error(e instanceof Error ? e.message : (isZh ? '提升失败' : 'Promote failed'))
      } finally {
        setBusyID(null)
      }
    },
    [isZh, refresh, sessionStore],
  )

  // Completely absent when this session has no forks / branches / side threads.
  if (nodes.length <= 1) return null

  return (
    <TooltipProvider delayDuration={180}>
      <Popover open={open} onOpenChange={setOpen}>
        <Tooltip>
          <TooltipTrigger asChild>
            <PopoverTrigger asChild>
              <button
                type="button"
                data-testid="topbar-lineage-trigger"
                aria-label={isZh ? '会话血缘分支图' : 'Session lineage tree'}
                className="inline-flex h-6 shrink-0 cursor-pointer items-center gap-1 rounded-md border border-border/70 bg-bg-elevated/70 px-1.5 font-mono text-[11px] tabular-nums text-text-secondary transition-colors hover:border-border-strong hover:bg-bg-tertiary/70 hover:text-text-primary active:scale-95"
              >
                <GitFork className="size-3 text-accent" />
                <span>{nodes.length}</span>
              </button>
            </PopoverTrigger>
          </TooltipTrigger>
          <TooltipContent side="bottom" sideOffset={6}>
            {isZh
              ? `会话血缘（共 ${nodes.length} 个关联分支，点击切换或分屏）`
              : `Session lineage (${nodes.length} branches)`}
          </TooltipContent>
        </Tooltip>

        <PopoverContent align="start" sideOffset={6} className="w-80 p-2">
          <div className="flex max-h-72 flex-col gap-0.5 overflow-y-auto">
            {orderedRows.map(({ node, depth }) => {
              const canOpen = !node.deleted && !node.is_current
              const canSplit = !node.deleted && node.visibility !== 'rewind_archived' && Boolean(tabManager)
              const canPromote = node.visibility === 'side' && !node.deleted
              return (
                <div
                  key={`${node.channel}:${node.chat_id}:${node.tenant_id}`}
                  data-testid={`lineage-node-${node.chat_id}`}
                  style={{ paddingLeft: `${depth * 14 + 6}px` }}
                  className={cn(
                    'group flex items-center gap-1.5 rounded-lg py-1.5 pr-1.5 text-xs transition-colors',
                    node.is_current
                      ? 'bg-accent/12 font-medium text-text-primary'
                      : node.deleted
                        ? 'opacity-50'
                        : 'hover:bg-bg-tertiary/75',
                  )}
                >
                  {depth > 0 && (
                    <svg aria-hidden viewBox="0 0 12 12" fill="none" className="-ml-1 size-3 shrink-0 text-text-muted/60">
                      <path d="M3 1v6a3 3 0 0 0 3 3h4.5" stroke="currentColor" strokeWidth="1.25" strokeLinecap="round" />
                    </svg>
                  )}

                  <span
                    className={cn(
                      'w-3 shrink-0 text-center font-mono text-[11px]',
                      node.is_current
                        ? 'text-accent'
                        : node.visibility === 'rewind_archived'
                          ? 'text-amber-500'
                          : node.visibility === 'side'
                            ? 'text-indigo-400'
                            : 'text-text-muted',
                    )}
                  >
                    {nodeGlyph(node)}
                  </span>

                  <button
                    type="button"
                    disabled={!canOpen || busyID === node.tenant_id}
                    onClick={() => void handleOpenNode(node, false)}
                    className={cn(
                      'min-w-0 flex-1 truncate text-left',
                      canOpen ? 'cursor-pointer hover:text-text-primary' : 'cursor-default',
                    )}
                    title={node.preview || node.label || node.chat_id}
                  >
                    {node.label || node.preview || node.chat_id.slice(0, 14)}
                  </button>

                  {node.fork_turn_id ? (
                    <span className="shrink-0 font-mono text-[10px] tabular-nums text-text-muted/80">
                      #{node.fork_turn_id}
                    </span>
                  ) : null}

                  {busyID === node.tenant_id ? (
                    <Loader2 className="size-3 shrink-0 animate-spin text-text-muted" />
                  ) : (
                    <div className="flex shrink-0 items-center gap-0.5 opacity-80 transition-opacity group-hover:opacity-100">
                      {canPromote && (
                        <button
                          type="button"
                          data-testid={`lineage-promote-${node.chat_id}`}
                          title={isZh ? '提升为正式会话' : 'Promote to session'}
                          onClick={() => void handlePromote(node)}
                          className="inline-flex size-5 cursor-pointer items-center justify-center rounded text-text-muted hover:bg-bg-elevated hover:text-text-primary"
                        >
                          <ArrowUpRight className="size-3" />
                        </button>
                      )}
                      {canSplit && (
                        <button
                          type="button"
                          data-testid={`lineage-split-${node.chat_id}`}
                          title={isZh ? '右侧分屏对照' : 'Open in right split'}
                          onClick={() => void handleOpenNode(node, true)}
                          className="inline-flex size-5 cursor-pointer items-center justify-center rounded text-text-muted hover:bg-bg-elevated hover:text-text-primary"
                        >
                          <Columns2 className="size-3" />
                        </button>
                      )}
                    </div>
                  )}
                </div>
              )
            })}
          </div>
        </PopoverContent>
      </Popover>
    </TooltipProvider>
  )
}
