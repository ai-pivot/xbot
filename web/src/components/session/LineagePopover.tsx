import { useCallback, useMemo, useState } from 'react'
import { ArrowUpRight, Columns2, GitFork, History, Loader2, MessageSquareDashed, Pencil, Trash2 } from 'lucide-react'
import { toast } from 'sonner'

import {
  deleteRewindBranch,
  promoteRewindBranch,
  promoteSideSession,
  renameLineageBranch,
  switchRewindBranch,
} from '@/components/agent/api'
import {
  branchDisplayTitle,
  branchReplySummary,
  formatBranchRelativeTime,
  formatBranchTurnDelta,
} from '@/components/session/branchDigest'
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
    out.push({ node: n, depth: Math.min(depth, 4) })
    const kids = children.get(n.tenant_id) ?? []
    for (const k of kids) walk(k, depth + 1)
  }
  for (const r of roots) walk(r, 0)
  for (const n of nodes) walk(n, 0)
  return out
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
  const [renamingID, setRenamingID] = useState<number | null>(null)
  const [renameDraft, setRenameDraft] = useState('')

  const nodes = useMemo(
    () => (nodesOverride ? nodesOverride : lineage.nodes ?? []),
    [nodesOverride, lineage.nodes],
  )

  const { rewindNodes, forkRows, sideNodes } = useMemo(() => {
    const rewinds: LineageNode[] = []
    const forks: LineageNode[] = []
    const sides: LineageNode[] = []
    for (const n of nodes) {
      if (n.visibility === 'rewind_archived') {
        rewinds.push(n)
      } else if (n.visibility === 'side') {
        sides.push(n)
      } else {
        forks.push(n)
      }
    }
    const currentNode = forks.find((n) => n.is_current)
    // Include current active node at the top of Rewind Timelines whenever rewind archives exist.
    const rewindList = rewinds.length > 0 && currentNode
      ? [currentNode, ...rewinds]
      : rewinds
    return {
      rewindNodes: rewindList,
      forkRows: buildOrderedDAG(forks),
      sideNodes: sides,
    }
  }, [nodes])

  const handleOpenNode = useCallback(
    async (node: LineageNode, split: boolean) => {
      if (node.deleted) return
      if (node.visibility === 'rewind_archived') {
        if (!session?.chatID) return
        if (split && tabManager) {
          const title = branchDisplayTitle(node)
          tabManager.openTab({
            type: 'agent',
            title: `${title} (${isZh ? '快照' : 'Snapshot'})`,
            icon: 'history',
            closable: true,
            data: {
              filePath: session.chatID,
              channel: session.channel || 'web',
              splitCompanion: true,
              snapshotTenantID: node.tenant_id,
              snapshotLabel: title,
              snapshotTurnID: node.fork_turn_id,
            },
          })
          setOpen(false)
          return
        }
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
        if (node.visibility === 'rewind_archived') {
          if (!session?.chatID) return
          const label = branchDisplayTitle(node)
          const resp = await promoteRewindBranch(
            { channel: session.channel || 'web', chatID: session.chatID },
            node.tenant_id,
            label,
          )
          notifyLineageChanged()
          await refresh()
          await sessionStore.refresh()
          toast.success(isZh ? '已提升为独立分叉会话' : 'Promoted to standalone fork')
          if (resp?.chat_id && tabManager) {
            tabManager.openTab({
              type: 'agent',
              title: label,
              icon: 'bot',
              closable: true,
              data: { filePath: resp.chat_id, channel: resp.channel || 'web', splitCompanion: true },
            })
          }
          setOpen(false)
          return
        }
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
    [isZh, refresh, session, sessionStore, tabManager],
  )

  const handleRenameCommit = useCallback(
    async (node: LineageNode) => {
      const next = renameDraft.trim()
      setRenamingID(null)
      if (!session?.chatID) return
      setBusyID(node.tenant_id)
      try {
        await renameLineageBranch(
          { channel: session.channel || 'web', chatID: session.chatID },
          node.tenant_id,
          next,
        )
        notifyLineageChanged()
        await refresh()
      } catch (e) {
        toast.error(e instanceof Error ? e.message : (isZh ? '重命名失败' : 'Rename failed'))
      } finally {
        setBusyID(null)
      }
    },
    [isZh, refresh, renameDraft, session],
  )

  const handleDeleteArchive = useCallback(
    async (node: LineageNode) => {
      if (!session?.chatID) return
      setBusyID(node.tenant_id)
      try {
        await deleteRewindBranch(
          { channel: session.channel || 'web', chatID: session.chatID },
          node.tenant_id,
        )
        notifyLineageChanged()
        await refresh()
        toast.success(isZh ? '已删除历史分支' : 'Archived branch deleted')
      } catch (e) {
        toast.error(e instanceof Error ? e.message : (isZh ? '删除失败' : 'Delete failed'))
      } finally {
        setBusyID(null)
      }
    },
    [isZh, refresh, session],
  )

  // Completely absent when this session has no forks / branches / side threads.
  if (nodes.length <= 1) return null

  const showForksSection = forkRows.length > 1 || (rewindNodes.length === 0 && forkRows.length > 0)

  return (
    <TooltipProvider delayDuration={180}>
      <Popover
        open={open}
        onOpenChange={(next) => {
          setOpen(next)
          if (!next) setRenamingID(null)
        }}
      >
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
              ? `会话谱系（共 ${nodes.length} 个分支，点击对比差异、切换或分屏）`
              : `Session lineage (${nodes.length} branches)`}
          </TooltipContent>
        </Tooltip>

        <PopoverContent align="start" sideOffset={6} className="w-[348px] p-2">
          <div className="flex max-h-[65vh] flex-col gap-2.5 overflow-y-auto">
            {/* 1. Rewind Timelines Section */}
            {rewindNodes.length > 0 && (
              <div data-testid="lineage-section-rewinds" className="flex flex-col gap-1">
                <div className="flex items-center justify-between px-1.5 text-[10.5px] font-medium text-text-muted">
                  <span className="inline-flex items-center gap-1">
                    <History className="size-3 text-amber-500" />
                    <span>{isZh ? '回退时间线' : 'Rewind Timelines'}</span>
                  </span>
                  <span className="font-mono tabular-nums">{rewindNodes.length}</span>
                </div>
                {rewindNodes.map((node) => {
                  const isArch = node.visibility === 'rewind_archived'
                  const title = branchDisplayTitle(node)
                  const reply = branchReplySummary(node, isZh)
                  const delta = formatBranchTurnDelta(node.own_turn_count, isZh)
                  const rel = formatBranchRelativeTime(node.last_active_ns, isZh)
                  const incomplete = (node.own_turn_count ?? 0) > 0 && node.has_reply === false
                  const isRenaming = renamingID === node.tenant_id
                  return (
                    <div
                      key={`rw:${node.channel}:${node.chat_id}:${node.tenant_id}`}
                      data-testid={`lineage-node-${node.chat_id}`}
                      className={cn(
                        'group rounded-lg border px-2 py-1.5 text-xs transition-colors',
                        node.is_current
                          ? 'border-accent/40 bg-accent/10'
                          : 'border-transparent hover:border-border/70 hover:bg-bg-tertiary/65',
                      )}
                    >
                      <div className="flex items-center gap-1.5">
                        <span
                          className={cn(
                            'size-1.5 shrink-0 rounded-full',
                            node.is_current ? 'bg-accent' : 'bg-amber-500/80',
                          )}
                        />
                        {isRenaming ? (
                          <input
                            type="text"
                            autoFocus
                            value={renameDraft}
                            onChange={(e) => setRenameDraft(e.target.value)}
                            onBlur={() => void handleRenameCommit(node)}
                            onKeyDown={(e) => {
                              if (e.key === 'Enter') void handleRenameCommit(node)
                              if (e.key === 'Escape') setRenamingID(null)
                            }}
                            placeholder={isZh ? '输入分支备注名…' : 'Branch name…'}
                            className="min-w-0 flex-1 rounded border border-border-strong bg-bg-primary px-1.5 py-0.5 text-[11.5px] text-text-primary focus:outline-none"
                          />
                        ) : (
                          <button
                            type="button"
                            disabled={node.is_current || busyID === node.tenant_id}
                            onClick={() => void handleOpenNode(node, false)}
                            className={cn(
                              'min-w-0 flex-1 truncate text-left font-medium',
                              node.is_current
                                ? 'cursor-default text-text-primary'
                                : 'cursor-pointer text-text-secondary hover:text-text-primary',
                            )}
                            title={title}
                          >
                            {title}
                          </button>
                        )}
                        {node.fork_turn_id ? (
                          <span className="shrink-0 font-mono text-[9.5px] tabular-nums text-text-muted/75">
                            #{node.fork_turn_id}
                          </span>
                        ) : null}
                        <span className="shrink-0 rounded bg-text-primary/[0.06] px-1 py-px font-mono text-[9.5px] tabular-nums text-text-muted">
                          {delta}
                        </span>
                        {incomplete && (
                          <span className="shrink-0 rounded bg-amber-500/15 px-1 py-px text-[9.5px] font-medium text-amber-600 dark:text-amber-400">
                            {isZh ? '未回复' : 'No reply'}
                          </span>
                        )}
                        {rel && (
                          <span className="shrink-0 font-mono text-[9.5px] tabular-nums text-text-muted/70">
                            {rel}
                          </span>
                        )}
                      </div>

                      <div className="mt-1 flex items-center justify-between gap-2 pl-3">
                        <p className="min-w-0 flex-1 truncate text-[10.5px] text-text-muted/85">
                          {reply || (node.is_current ? (isZh ? '当前激活时间线' : 'Active timeline') : '')}
                        </p>
                        {busyID === node.tenant_id ? (
                          <Loader2 className="size-3 shrink-0 animate-spin text-text-muted" />
                        ) : isArch && !isRenaming ? (
                          <div className="flex shrink-0 items-center gap-0.5 opacity-80 transition-opacity group-hover:opacity-100">
                            {Boolean(tabManager) && (
                              <button
                                type="button"
                                data-testid={`lineage-split-${node.chat_id}`}
                                title={isZh ? '右侧只读分屏对照' : 'Compare in read-only right split'}
                                onClick={() => void handleOpenNode(node, true)}
                                className="inline-flex size-5 cursor-pointer items-center justify-center rounded text-text-muted hover:bg-bg-elevated hover:text-text-primary"
                              >
                                <Columns2 className="size-3" />
                              </button>
                            )}
                            <button
                              type="button"
                              data-testid={`lineage-rename-${node.chat_id}`}
                              title={isZh ? '重命名分支' : 'Rename branch'}
                              onClick={() => {
                                setRenameDraft(node.custom_label || '')
                                setRenamingID(node.tenant_id)
                              }}
                              className="inline-flex size-5 cursor-pointer items-center justify-center rounded text-text-muted hover:bg-bg-elevated hover:text-text-primary"
                            >
                              <Pencil className="size-3" />
                            </button>
                            <button
                              type="button"
                              data-testid={`lineage-promote-${node.chat_id}`}
                              title={isZh ? '提升为独立会话' : 'Promote to standalone fork'}
                              onClick={() => void handlePromote(node)}
                              className="inline-flex size-5 cursor-pointer items-center justify-center rounded text-text-muted hover:bg-bg-elevated hover:text-text-primary"
                            >
                              <ArrowUpRight className="size-3" />
                            </button>
                            <button
                              type="button"
                              data-testid={`lineage-delete-${node.chat_id}`}
                              title={isZh ? '删除此历史分支' : 'Delete archived branch'}
                              onClick={() => void handleDeleteArchive(node)}
                              className="inline-flex size-5 cursor-pointer items-center justify-center rounded text-text-muted hover:bg-status-error/15 hover:text-status-error"
                            >
                              <Trash2 className="size-3" />
                            </button>
                          </div>
                        ) : null}
                      </div>
                    </div>
                  )
                })}
              </div>
            )}

            {/* 2. Standalone Fork Sessions Section */}
            {showForksSection && (
              <div data-testid="lineage-section-forks" className="flex flex-col gap-0.5">
                <div className="flex items-center justify-between px-1.5 text-[10.5px] font-medium text-text-muted">
                  <span className="inline-flex items-center gap-1">
                    <GitFork className="size-3 text-accent" />
                    <span>{isZh ? '独立分叉会话' : 'Fork Sessions'}</span>
                  </span>
                  <span className="font-mono tabular-nums">{forkRows.length}</span>
                </div>
                {forkRows.map(({ node, depth }) => {
                  const canOpen = !node.deleted && !node.is_current
                  const canSplit = !node.deleted && !node.is_current && Boolean(tabManager)
                  const subtitle = node.first_user_text?.trim() || branchReplySummary(node, isZh)
                  const delta = formatBranchTurnDelta(node.own_turn_count, isZh)
                  return (
                    <div
                      key={`fk:${node.channel}:${node.chat_id}:${node.tenant_id}`}
                      data-testid={`lineage-node-${node.chat_id}`}
                      style={{ paddingLeft: `${depth * 12 + 8}px` }}
                      className={cn(
                        'group rounded-lg py-1.5 pr-1.5 text-xs transition-colors',
                        node.is_current
                          ? 'bg-accent/10 font-medium text-text-primary'
                          : node.deleted
                            ? 'opacity-50'
                            : 'hover:bg-bg-tertiary/75',
                      )}
                    >
                      <div className="flex items-center gap-1.5">
                        {depth > 0 && (
                          <svg aria-hidden viewBox="0 0 12 12" fill="none" className="-ml-1 size-3 shrink-0 text-text-muted/60">
                            <path d="M3 1v6a3 3 0 0 0 3 3h4.5" stroke="currentColor" strokeWidth="1.25" strokeLinecap="round" />
                          </svg>
                        )}
                        <span
                          className={cn(
                            'size-1.5 shrink-0 rounded-full',
                            node.is_current ? 'bg-accent' : 'bg-text-muted/50',
                          )}
                        />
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
                          {node.label || branchDisplayTitle(node)}
                        </button>
                        {node.fork_turn_id ? (
                          <span className="shrink-0 font-mono text-[9.5px] tabular-nums text-text-muted/75">
                            #{node.fork_turn_id}
                          </span>
                        ) : null}
                        {(node.own_turn_count ?? 0) > 0 && (
                          <span className="shrink-0 rounded bg-text-primary/[0.06] px-1 py-px font-mono text-[9.5px] tabular-nums text-text-muted">
                            {delta}
                          </span>
                        )}
                        {canSplit && (
                          <button
                            type="button"
                            data-testid={`lineage-split-${node.chat_id}`}
                            title={isZh ? '右侧分屏对照' : 'Open in right split'}
                            onClick={() => void handleOpenNode(node, true)}
                            className="inline-flex size-5 shrink-0 cursor-pointer items-center justify-center rounded text-text-muted opacity-80 hover:bg-bg-elevated hover:text-text-primary group-hover:opacity-100"
                          >
                            <Columns2 className="size-3" />
                          </button>
                        )}
                      </div>
                      {subtitle && (
                        <p className="mt-0.5 truncate pl-3 text-[10.5px] text-text-muted/80">
                          {subtitle}
                        </p>
                      )}
                    </div>
                  )
                })}
              </div>
            )}

            {/* 3. Side Questions Section */}
            {sideNodes.length > 0 && (
              <div data-testid="lineage-section-sides" className="flex flex-col gap-0.5">
                <div className="flex items-center justify-between px-1.5 text-[10.5px] font-medium text-text-muted">
                  <span className="inline-flex items-center gap-1">
                    <MessageSquareDashed className="size-3 text-indigo-400" />
                    <span>{isZh ? '旁白提问' : 'Side Questions'}</span>
                  </span>
                  <span className="font-mono tabular-nums">{sideNodes.length}</span>
                </div>
                {sideNodes.map((node) => {
                  const subtitle = node.first_user_text?.trim() || branchReplySummary(node, isZh)
                  return (
                    <div
                      key={`sd:${node.channel}:${node.chat_id}:${node.tenant_id}`}
                      data-testid={`lineage-node-${node.chat_id}`}
                      className="group rounded-lg px-2 py-1.5 text-xs transition-colors hover:bg-bg-tertiary/75"
                    >
                      <div className="flex items-center gap-1.5">
                        <span className="w-3 shrink-0 text-center font-mono text-[11px] text-indigo-400">?</span>
                        <button
                          type="button"
                          disabled={node.is_current || busyID === node.tenant_id}
                          onClick={() => void handleOpenNode(node, false)}
                          className="min-w-0 flex-1 cursor-pointer truncate text-left text-text-secondary hover:text-text-primary"
                          title={node.preview || node.label || node.chat_id}
                        >
                          {node.label || branchDisplayTitle(node)}
                        </button>
                        {node.fork_turn_id ? (
                          <span className="shrink-0 font-mono text-[9.5px] tabular-nums text-text-muted/75">
                            #{node.fork_turn_id}
                          </span>
                        ) : null}
                        {busyID === node.tenant_id ? (
                          <Loader2 className="size-3 shrink-0 animate-spin text-text-muted" />
                        ) : (
                          <div className="flex shrink-0 items-center gap-0.5 opacity-80 group-hover:opacity-100">
                            <button
                              type="button"
                              data-testid={`lineage-promote-${node.chat_id}`}
                              title={isZh ? '提升为正式会话' : 'Promote to session'}
                              onClick={() => void handlePromote(node)}
                              className="inline-flex size-5 cursor-pointer items-center justify-center rounded text-text-muted hover:bg-bg-elevated hover:text-text-primary"
                            >
                              <ArrowUpRight className="size-3" />
                            </button>
                            {Boolean(tabManager) && (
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
                      {subtitle && (
                        <p className="mt-0.5 truncate pl-4 text-[10.5px] text-text-muted/80">
                          {subtitle}
                        </p>
                      )}
                    </div>
                  )
                })}
              </div>
            )}
          </div>
        </PopoverContent>
      </Popover>
    </TooltipProvider>
  )
}
