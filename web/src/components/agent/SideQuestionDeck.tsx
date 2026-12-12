import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  ArrowUp,
  ArrowUpRight,
  ChevronDown,
  Columns2,
  Loader2,
  Plus,
  Square,
  X,
} from 'lucide-react'
import { toast } from 'sonner'

import { useAgentChatState } from '@/chat/useAgentChatState'
import { useActiveSSESubscription } from '@/hooks/useActiveSSESubscription'
import { useChatMessages } from '@/hooks/useChatMessages'
import { notifyLineageChanged } from '@/lib/sessionEvents'
import { useI18n } from '@/providers/i18n'
import { cn } from '@/lib/utils'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from '@/components/ui/tooltip'
import type { LineageNode } from '@/types/shared'
import type { WSConnection } from '@/types/ws'

import { forkChatSession, promoteSideSession } from './api'
import { MessageItem } from './MessageItem'
import { ShimmerThinking } from './ShimmerThinking'
import { ToolSessionContext } from './ToolSessionContext'

/** Crisp geometric stacked-card `?` vector icon (never relies on rare Unicode glyphs). */
export function SideQuestionIcon({ className }: { className?: string }) {
  return (
    <svg
      aria-hidden="true"
      viewBox="0 0 16 16"
      fill="none"
      className={cn('size-4 shrink-0', className)}
    >
      <path
        d="M3.25 4.25V3a1.25 1.25 0 0 1 1.25-1.25h7.25A1.25 1.25 0 0 1 13 3v6.5a1.25 1.25 0 0 1-1.25 1.25h-.75"
        stroke="currentColor"
        strokeWidth="1.35"
        strokeLinecap="round"
        strokeLinejoin="round"
        opacity="0.55"
      />
      <rect
        x="2"
        y="4.75"
        width="9.25"
        height="9.25"
        rx="2"
        stroke="currentColor"
        strokeWidth="1.35"
      />
      <path
        d="M5.55 7.95a1.25 1.25 0 0 1 2.38.45c0 .75-1.18.95-1.18 1.75"
        stroke="currentColor"
        strokeWidth="1.35"
        strokeLinecap="round"
      />
      <circle cx="6.75" cy="11.95" r="0.7" fill="currentColor" />
    </svg>
  )
}

export interface SideSeedRequest {
  text?: string
  quote?: string
  anchorHistoryID?: number
  autoSend?: boolean
  token: number
}

export interface SideQuestionDeckProps {
  open: boolean
  parentChannel: string
  parentChatID: string
  ws: WSConnection
  sideSessions: LineageNode[]
  selectedSideChatID: string | null
  onSelectSide: (chatID: string | null) => void
  onClose: () => void
  onSplitSide?: (side: LineageNode) => void
  onPromoted?: (chatID: string) => void
  seedRequest?: SideSeedRequest | null
  onConsumeSeed?: () => void
}

export function SideQuestionDeck(props: SideQuestionDeckProps) {
  if (!props.open) return null
  return <SideQuestionDeckInner {...props} />
}

function SideQuestionDeckInner({
  parentChannel,
  parentChatID,
  ws,
  sideSessions,
  selectedSideChatID,
  onSelectSide,
  onClose,
  onSplitSide,
  onPromoted,
  seedRequest,
  onConsumeSeed,
}: SideQuestionDeckProps) {
  const { locale } = useI18n()
  const isZh = (locale ?? 'zh-CN').startsWith('zh')

  const [ephemeralSide, setEphemeralSide] = useState<LineageNode | null>(null)
  const [draft, setDraft] = useState('')
  const [quoteText, setQuoteText] = useState('')
  const [anchorHistoryID, setAnchorHistoryID] = useState<number | undefined>(undefined)
  const [submitting, setSubmitting] = useState(false)
  const [promoting, setPromoting] = useState(false)
  const [switcherOpen, setSwitcherOpen] = useState(false)
  const [pendingSend, setPendingSend] = useState<{
    chatID: string
    channel: string
    content: string
    rid: string
  } | null>(null)

  const inputRef = useRef<HTMLTextAreaElement>(null)
  const bodyScrollRef = useRef<HTMLDivElement>(null)
  const handledSeedTokenRef = useRef<number>(0)

  const allSides = useMemo(() => {
    if (!ephemeralSide) return sideSessions
    if (sideSessions.some((s) => s.chat_id === ephemeralSide.chat_id)) return sideSessions
    return [...sideSessions, ephemeralSide]
  }, [sideSessions, ephemeralSide])

  const activeSide = useMemo<LineageNode | null>(() => {
    if (selectedSideChatID === '__new__') return null
    if (selectedSideChatID) {
      const match = allSides.find((s) => s.chat_id === selectedSideChatID)
      if (match) return match
    }
    return allSides.length > 0 ? allSides[allSides.length - 1] : null
  }, [allSides, selectedSideChatID])

  const activeChatID = activeSide?.chat_id ?? ''
  const activeChannel = activeSide?.channel || parentChannel
  const activeIndex = activeSide ? allSides.findIndex((s) => s.chat_id === activeSide.chat_id) : -1

  useActiveSSESubscription({
    ws,
    chatID: activeChatID || null,
    channel: activeChannel,
    active: Boolean(activeChatID),
  })

  const sideChat = useChatMessages({
    chatID: activeChatID || null,
    channel: activeChannel,
    enabled: Boolean(activeChatID),
    ws,
    liveEventsEnabled: Boolean(activeChatID),
  })

  const sideAgentChat = useAgentChatState({
    progressChatID: activeChatID || null,
    ws,
    historyMessages: sideChat.messages,
    historyReady: sideChat.historyReady,
    historyOwner: sideChat.resolvedChatID,
    historyChatID: activeChatID || null,
    initialProgress: sideChat.resolvedChatID === activeChatID ? sideChat.initialProgress : null,
    resetKey: `side:${activeChannel}:${activeChatID}`,
    sessionRunning: Boolean(activeSide?.running),
  })

  const reloadSideRef = useRef(sideChat.reload)
  reloadSideRef.current = sideChat.reload
  const lastLoadedSideRef = useRef('')
  useEffect(() => {
    if (!activeChatID) {
      lastLoadedSideRef.current = ''
      return
    }
    const key = `${activeChannel}:${activeChatID}`
    if (lastLoadedSideRef.current === key) return
    lastLoadedSideRef.current = key
    void reloadSideRef.current()
  }, [activeChannel, activeChatID])

  const sendMessageRef = useRef(sideChat.sendMessage)
  sendMessageRef.current = sideChat.sendMessage
  const sendUserRef = useRef(sideAgentChat.sendUser)
  sendUserRef.current = sideAgentChat.sendUser

  useEffect(() => {
    if (!pendingSend || activeChatID !== pendingSend.chatID) return
    const next = pendingSend
    setPendingSend(null)
    sendUserRef.current(next.content, next.rid)
    void sendMessageRef.current(next.content, undefined, next.rid)
  }, [activeChatID, pendingSend])

  const cutoff = activeSide?.fork_upto_history_id ?? 0
  const visibleMessages = useMemo(() => {
    return sideAgentChat.messages.filter((m) => m.dbID === undefined || m.dbID > cutoff)
  }, [sideAgentChat.messages, cutoff])

  const liveProgress = sideAgentChat.liveProgress
  const liveId = useMemo(() => {
    const partial = visibleMessages.find((m) => m.isPartial && !m.frozen)
    return partial?.id ?? null
  }, [visibleMessages])

  const sideBusy = Boolean(activeSide?.running || liveProgress?.streaming || sideAgentChat.busyFallback)

  // Auto-scroll deck body to newest token/message while open.
  useEffect(() => {
    const el = bodyScrollRef.current
    if (!el) return
    el.scrollTop = el.scrollHeight
  }, [visibleMessages.length, liveProgress?.streamContent, sideBusy])

  const submitQuestion = useCallback(
    async (rawText: string, overrideQuote?: string, overrideAnchorID?: number) => {
      const q = rawText.trim()
      if (!q || submitting) return
      const effectiveQuote = overrideQuote ?? quoteText
      const effectiveAnchor = overrideAnchorID ?? anchorHistoryID
      const formatted = effectiveQuote
        ? `> ${effectiveQuote.trim().replace(/\n/g, '\n> ')}\n\n${q}`
        : q

      setSubmitting(true)
      try {
        const rid = `side-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`
        if (activeSide) {
          sendUserRef.current(formatted, rid)
          await sendMessageRef.current(formatted, undefined, rid)
        } else {
          const forked = await forkChatSession({
            sourceChannel: parentChannel,
            sourceChatID: parentChatID,
            label: q.slice(0, 48),
            uptoHistoryID: effectiveAnchor,
            mode: 'side',
          })
          const createdNode: LineageNode = {
            tenant_id: 0,
            channel: forked.channel || parentChannel,
            chat_id: forked.chat_id,
            label: q.slice(0, 48),
            parent_channel: forked.parent_channel || parentChannel,
            parent_chat_id: forked.parent_chat_id || parentChatID,
            fork_upto_history_id: forked.fork_upto_history_id,
            fork_turn_id: forked.fork_turn_id,
            fork_kind: 'side',
            visibility: 'side',
            lineage_root_id: forked.lineage_root_id,
            running: true,
          }
          setEphemeralSide(createdNode)
          onSelectSide(forked.chat_id)
          setPendingSend({
            chatID: forked.chat_id,
            channel: createdNode.channel,
            content: formatted,
            rid,
          })
          notifyLineageChanged()
        }
        setDraft('')
        setQuoteText('')
        setAnchorHistoryID(undefined)
      } catch (e) {
        toast.error(e instanceof Error ? e.message : (isZh ? '创建旁白提问失败' : 'Failed to create side question'))
      } finally {
        setSubmitting(false)
      }
    },
    [activeSide, anchorHistoryID, isZh, onSelectSide, parentChannel, parentChatID, quoteText, submitting],
  )

  const submitQuestionRef = useRef(submitQuestion)
  submitQuestionRef.current = submitQuestion

  useEffect(() => {
    if (!seedRequest || seedRequest.token === handledSeedTokenRef.current) return
    handledSeedTokenRef.current = seedRequest.token
    if (seedRequest.quote) setQuoteText(seedRequest.quote)
    if (seedRequest.anchorHistoryID) setAnchorHistoryID(seedRequest.anchorHistoryID)
    if (seedRequest.autoSend && seedRequest.text?.trim()) {
      onSelectSide('__new__')
      void submitQuestionRef.current(seedRequest.text, seedRequest.quote, seedRequest.anchorHistoryID)
    } else if (seedRequest.text) {
      setDraft(seedRequest.text)
    }
    onConsumeSeed?.()
    window.setTimeout(() => inputRef.current?.focus(), 0)
  }, [seedRequest, onConsumeSeed, onSelectSide])

  const handlePromote = useCallback(async () => {
    if (!activeSide || promoting) return
    setPromoting(true)
    try {
      await promoteSideSession({ channel: activeChannel, chatID: activeSide.chat_id }, activeSide.label)
      notifyLineageChanged()
      onPromoted?.(activeSide.chat_id)
      toast.success(isZh ? '已提升为正式会话' : 'Promoted to sidebar session')
    } catch (e) {
      toast.error(e instanceof Error ? e.message : (isZh ? '提升失败' : 'Promote failed'))
    } finally {
      setPromoting(false)
    }
  }, [activeChannel, activeSide, isZh, onPromoted, promoting])

  const toolSessionVal = useMemo(
    () => ({ channel: activeChannel, chatID: activeChatID || null }),
    [activeChannel, activeChatID],
  )

  const forkTurnDisplay = activeSide?.fork_turn_id
  const countLabel = activeIndex >= 0 ? `${activeIndex + 1}/${allSides.length}` : null

  return (
    <TooltipProvider delayDuration={180}>
      <div
        data-testid="side-question-deck"
        className="mx-auto mb-2 w-full max-w-[828px] px-3 sm:px-6"
      >
        <div className="relative overflow-hidden rounded-2xl border border-border/85 bg-bg-elevated/95 shadow-[var(--shadow-elevated)] backdrop-blur-xl">
          {/* Ultra-minimalist 36px Header — SVG icons + monospace counters only */}
          <div className="flex h-9 items-center justify-between gap-2 border-b border-border/60 px-2.5">
            <div className="flex min-w-0 items-center gap-1.5">
              <Tooltip>
                <TooltipTrigger asChild>
                  <span className="inline-flex size-6 shrink-0 items-center justify-center rounded-md text-accent">
                    <SideQuestionIcon className="size-3.5" />
                  </span>
                </TooltipTrigger>
                <TooltipContent side="top" sideOffset={6}>
                  {isZh
                    ? '旁白分支（O(1) 共享前缀 · 全功能工具 · 快捷键 Alt+/）'
                    : 'Side Question (O(1) shared prefix · full tools · Alt+/)'}
                </TooltipContent>
              </Tooltip>

              {allSides.length > 1 && countLabel && (
                <Popover open={switcherOpen} onOpenChange={setSwitcherOpen}>
                  <PopoverTrigger asChild>
                    <button
                      type="button"
                      data-testid="side-question-switcher"
                      className="inline-flex h-6 cursor-pointer items-center gap-0.5 rounded-md px-1.5 font-mono text-[11px] tabular-nums text-text-secondary transition-colors hover:bg-bg-tertiary/80 hover:text-text-primary"
                    >
                      <span>{countLabel}</span>
                      <ChevronDown className="size-3 text-text-muted" />
                    </button>
                  </PopoverTrigger>
                  <PopoverContent align="start" sideOffset={6} className="w-64 p-1.5">
                    <div className="flex flex-col gap-0.5">
                      {allSides.map((s, idx) => {
                        const isSel = activeSide?.chat_id === s.chat_id
                        return (
                          <button
                            key={s.chat_id}
                            type="button"
                            onClick={() => {
                              onSelectSide(s.chat_id)
                              setSwitcherOpen(false)
                            }}
                            className={cn(
                              'flex w-full cursor-pointer items-center gap-2 rounded-lg px-2 py-1.5 text-left text-xs transition-colors',
                              isSel ? 'bg-accent/12 text-text-primary' : 'text-text-secondary hover:bg-bg-tertiary/70',
                            )}
                          >
                            <span className="font-mono text-[10px] tabular-nums text-text-muted">
                              {idx + 1}
                            </span>
                            <span className="min-w-0 flex-1 truncate">
                              {s.label || s.preview || s.chat_id.slice(0, 12)}
                            </span>
                            {s.fork_turn_id ? (
                              <span className="shrink-0 font-mono text-[10px] tabular-nums text-text-muted">
                                #{s.fork_turn_id}
                              </span>
                            ) : null}
                          </button>
                        )
                      })}
                    </div>
                  </PopoverContent>
                </Popover>
              )}

              {forkTurnDisplay ? (
                <Tooltip>
                  <TooltipTrigger asChild>
                    <span className="rounded-md bg-bg-tertiary/70 px-1.5 py-0.5 font-mono text-[10px] tabular-nums text-text-muted">
                      #{forkTurnDisplay}
                    </span>
                  </TooltipTrigger>
                  <TooltipContent side="top" sideOffset={6}>
                    {isZh
                      ? `分叉于第 ${forkTurnDisplay} 轮（共享 KV Prefix · 独立上下文）`
                      : `Branched at turn #${forkTurnDisplay} (shared KV prefix)`}
                  </TooltipContent>
                </Tooltip>
              ) : null}
            </div>

            {/* Right icon-only action buttons (every label in Tooltip) */}
            <div className="flex shrink-0 items-center gap-0.5">
              {activeSide && (
                <>
                  <Tooltip>
                    <TooltipTrigger asChild>
                      <button
                        type="button"
                        data-testid="side-question-promote"
                        disabled={promoting}
                        aria-label={isZh ? '提升为正式会话' : 'Promote to session'}
                        onClick={() => void handlePromote()}
                        className="inline-flex size-6 cursor-pointer items-center justify-center rounded-md text-text-muted transition-colors hover:bg-bg-tertiary/80 hover:text-text-primary disabled:opacity-40"
                      >
                        {promoting ? <Loader2 className="size-3.5 animate-spin" /> : <ArrowUpRight className="size-3.5" />}
                      </button>
                    </TooltipTrigger>
                    <TooltipContent side="top" sideOffset={6}>
                      {isZh ? '提升为正式会话（收入侧边栏并成为独立分支）' : 'Promote to sidebar session'}
                    </TooltipContent>
                  </Tooltip>

                  {onSplitSide && (
                    <Tooltip>
                      <TooltipTrigger asChild>
                        <button
                          type="button"
                          data-testid="side-question-split"
                          aria-label={isZh ? '右侧分屏打开' : 'Open in split view'}
                          onClick={() => {
                            onSplitSide(activeSide)
                            onClose()
                          }}
                          className="inline-flex size-6 cursor-pointer items-center justify-center rounded-md text-text-muted transition-colors hover:bg-bg-tertiary/80 hover:text-text-primary"
                        >
                          <Columns2 className="size-3.5" />
                        </button>
                      </TooltipTrigger>
                      <TooltipContent side="top" sideOffset={6}>
                        {isZh ? '右侧分屏对照查看' : 'Open in right split view'}
                      </TooltipContent>
                    </Tooltip>
                  )}
                </>
              )}

              <Tooltip>
                <TooltipTrigger asChild>
                  <button
                    type="button"
                    data-testid="side-question-new"
                    aria-label={isZh ? '新建旁白分支' : 'New side question'}
                    onClick={() => {
                      onSelectSide('__new__')
                      window.setTimeout(() => inputRef.current?.focus(), 0)
                    }}
                    className="inline-flex size-6 cursor-pointer items-center justify-center rounded-md text-text-muted transition-colors hover:bg-bg-tertiary/80 hover:text-text-primary"
                  >
                    <Plus className="size-3.5" />
                  </button>
                </TooltipTrigger>
                <TooltipContent side="top" sideOffset={6}>
                  {isZh ? '开启新的旁白分支' : 'New side branch'}
                </TooltipContent>
              </Tooltip>

              <Tooltip>
                <TooltipTrigger asChild>
                  <button
                    type="button"
                    data-testid="side-question-close"
                    aria-label={isZh ? '收起' : 'Close'}
                    onClick={onClose}
                    className="inline-flex size-6 cursor-pointer items-center justify-center rounded-md text-text-muted transition-colors hover:bg-bg-tertiary/80 hover:text-text-primary"
                  >
                    <X className="size-3.5" />
                  </button>
                </TooltipTrigger>
                <TooltipContent side="top" sideOffset={6}>
                  {isZh ? '收起（记录保留在血缘中 · Esc / Alt+/）' : 'Minimize (saved in lineage · Esc / Alt+/)'}
                </TooltipContent>
              </Tooltip>
            </div>
          </div>

          {/* Body: real delta messages scoped cleanly after fork_upto_history_id */}
          <div
            ref={bodyScrollRef}
            className="max-h-[min(40vh,340px)] min-h-[56px] overflow-y-auto overscroll-contain px-3.5 py-2.5"
          >
            {quoteText && (
              <div className="mb-2 flex items-center gap-2 rounded-lg border border-border/70 bg-bg-tertiary/55 px-2.5 py-1 text-[11.5px] text-text-secondary">
                <span className="min-w-0 flex-1 truncate font-mono">{quoteText}</span>
                <button
                  type="button"
                  aria-label="Clear quote"
                  onClick={() => {
                    setQuoteText('')
                    setAnchorHistoryID(undefined)
                  }}
                  className="shrink-0 cursor-pointer text-text-muted hover:text-text-primary"
                >
                  <X className="size-3" />
                </button>
              </div>
            )}

            <ToolSessionContext.Provider value={toolSessionVal}>
              {visibleMessages.length > 0 ? (
                <div className="flex flex-col gap-2">
                  {visibleMessages.map((msg) => (
                    <MessageItem
                      key={msg.id}
                      message={msg}
                      liveProgress={msg.id === liveId ? liveProgress : null}
                      heightScope={`side:${activeChannel}:${activeChatID}`}
                    />
                  ))}
                </div>
              ) : activeChatID && sideChat.loading ? (
                <div className="flex items-center justify-center py-4 text-text-muted">
                  <Loader2 className="size-4 animate-spin" />
                </div>
              ) : !sideBusy ? (
                <div className="flex items-center justify-center py-3 text-text-muted/60">
                  <SideQuestionIcon className="size-4" />
                </div>
              ) : null}

              {sideBusy && liveId === null && (
                <div className="py-1.5">
                  <ShimmerThinking />
                </div>
              )}
            </ToolSessionContext.Provider>
          </div>

          {/* Minimalist single-line input footer */}
          <div className="flex items-end gap-2 border-t border-border/60 bg-bg-primary/40 px-3 py-2">
            <textarea
              ref={inputRef}
              data-testid="side-question-input"
              rows={1}
              value={draft}
              onChange={(e) => setDraft(e.target.value)}
              onKeyDown={(e) => {
                if (e.nativeEvent.isComposing) return
                if (e.key === 'Escape') {
                  e.preventDefault()
                  onClose()
                  return
                }
                if (e.key === 'Enter' && !e.shiftKey) {
                  e.preventDefault()
                  void submitQuestion(draft)
                }
              }}
              placeholder={isZh ? '/btw …' : 'Ask aside…'}
              className="max-h-24 min-h-[28px] flex-1 resize-none bg-transparent py-1 text-[13px] leading-snug text-text-primary outline-none placeholder:text-text-muted/70"
            />
            {sideBusy && !draft.trim() ? (
              <Tooltip>
                <TooltipTrigger asChild>
                  <button
                    type="button"
                    data-testid="side-question-stop"
                    onClick={() => sideChat.cancel()}
                    className="inline-flex size-7 shrink-0 cursor-pointer items-center justify-center rounded-lg bg-destructive text-destructive-foreground transition-colors hover:bg-destructive/90"
                  >
                    <Square className="size-3 fill-current" />
                  </button>
                </TooltipTrigger>
                <TooltipContent side="top" sideOffset={6}>
                  {isZh ? '停止当前旁白推理' : 'Stop side run'}
                </TooltipContent>
              </Tooltip>
            ) : (
              <button
                type="button"
                data-testid="side-question-send"
                disabled={!draft.trim() || submitting}
                onClick={() => void submitQuestion(draft)}
                className="inline-flex size-7 shrink-0 cursor-pointer items-center justify-center rounded-lg bg-accent text-accent-foreground transition-opacity hover:opacity-90 disabled:cursor-not-allowed disabled:opacity-35"
              >
                {submitting ? <Loader2 className="size-3.5 animate-spin" /> : <ArrowUp className="size-3.5" />}
              </button>
            )}
          </div>
        </div>
      </div>
    </TooltipProvider>
  )
}
