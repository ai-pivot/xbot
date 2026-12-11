/**
 * SessionTimeMachine — 双栏全量历史会话检索与上下文快照预览面板 (⌘⇧F)。
 *
 * 架构分层：
 *   - Layer 1 (默认): 主库 `session_catalog_fts` FTS5 毫秒级召回全部历史会话（含未分页冷会话与归档会话）
 *   - Layer 2 (全文穿透 `deep: true`): 4-worker 有界扫描各会话 SQLite 完整消息体并定位 `turn_id`
 *   - 右栏 Instant Conversation Peek: 调用只读 `POST /api/sessions/peek` 预览命中轮次前后对话，
 *     不修改 `last_active`、不污染当前已打开的标签页，确认后再一键打开并定位到对应 Turn。
 */
import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { AnimatePresence, motion, useReducedMotion } from 'framer-motion'
import {
  Archive,
  ArchiveRestore,
  ArrowUpRight,
  Bot,
  Clock,
  FolderGit2,
  GitFork,
  History,
  Loader2,
  MessageSquareText,
  Search,
  Sparkles,
  User,
  X,
} from 'lucide-react'

import {
  listSessionsCatalog,
  peekSessionTurn,
  searchSessionsHistory,
  type RawSessionCatalogItemDTO,
  type SessionPeekResponseDTO,
  type SessionSearchHitDTO,
  type SessionSearchMatchedIn,
} from './api'
import { relativeTime } from './SessionItem'
import { useSessionStore } from '@/hooks/useSessionStore'
import type { TabManager } from '@/hooks/useTabManager'
import {
  dispatchFocusSessionTurn,
  subscribeOpenSessionTimeMachine,
} from '@/lib/sessionEvents'
import { openAgentSessionTab } from '@/lib/sessionTabs'
import { cn } from '@/lib/utils'
import { useI18n } from '@/providers/i18n'

export interface SessionTimeMachineProps {
  tabManager: TabManager
  /** Optional controlled open prop for standalone testing; defaults to internal event/shortcut state. */
  defaultOpen?: boolean
  initialQuery?: string
  initialDeep?: boolean
}

type SinceWindow = 0 | 7 | 30 | 90

function basename(path?: string): string {
  if (!path) return ''
  const clean = path.replace(/[\\/]+$/, '')
  const parts = clean.split(/[\\/]/)
  return parts[parts.length - 1] || clean
}

function escapeRegExp(s: string): string {
  return s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
}

/** XSS-safe `<mark>` highlighter over whitespace-separated query tokens. */
export function highlightQueryTokens(text: string, rawQuery: string): ReactNode {
  const trimmed = rawQuery.trim()
  if (!trimmed || !text) return text
  const tokens = Array.from(
    new Set(
      trimmed
        .split(/\s+/)
        .map((tok) => tok.trim())
        .filter((tok) => tok.length > 0),
    ),
  ).sort((a, b) => b.length - a.length)
  if (tokens.length === 0) return text

  const pattern = new RegExp(`(${tokens.map(escapeRegExp).join('|')})`, 'gi')
  const parts = text.split(pattern)
  if (parts.length <= 1) return text

  const lowerTokens = new Set(tokens.map((t) => t.toLowerCase()))
  return parts.map((part, idx) =>
    lowerTokens.has(part.toLowerCase()) ? (
      <mark
        key={idx}
        className="rounded bg-accent/22 px-0.5 font-medium text-text-primary ring-1 ring-accent/30"
      >
        {part}
      </mark>
    ) : (
      <span key={idx}>{part}</span>
    ),
  )
}

function matchBadgeLabel(
  matchedIn: SessionSearchMatchedIn,
  turnID: number | undefined,
  t: (k: string, p?: Record<string, string | number>) => string,
): string {
  switch (matchedIn) {
    case 'message':
      return t('session.timeMachineMatchMessage', { turn: turnID && turnID > 0 ? turnID : 1 })
    case 'first_prompt':
      return t('session.timeMachineMatchPrompt')
    case 'work_dir':
      return t('session.timeMachineMatchWorkdir')
    case 'preview':
      return t('session.timeMachineMatchPreview')
    case 'label':
    default:
      return t('session.timeMachineMatchTitle')
  }
}

export function SessionTimeMachine({
  tabManager,
  defaultOpen = false,
  initialQuery = '',
  initialDeep = false,
}: SessionTimeMachineProps) {
  const { t } = useI18n()
  const prefersReduced = useReducedMotion()
  const store = useSessionStore()

  const [open, setOpen] = useState(defaultOpen)
  const [query, setQuery] = useState(initialQuery)
  const [deep, setDeep] = useState(initialDeep)
  const [includeArchived, setIncludeArchived] = useState(true)
  const [sinceDays, setSinceDays] = useState<SinceWindow>(0)
  const [channelFilter, setChannelFilter] = useState<string>('')
  const [workDirFilter, setWorkDirFilter] = useState<string>('')

  const [hits, setHits] = useState<SessionSearchHitDTO[]>([])
  const [selectedIndex, setSelectedIndex] = useState(0)
  const [searching, setSearching] = useState(false)
  const [elapsedMs, setElapsedMs] = useState<number | null>(null)
  const [deepScanned, setDeepScanned] = useState<number>(0)

  const [peekData, setPeekData] = useState<SessionPeekResponseDTO | null>(null)
  const [peekLoading, setPeekLoading] = useState(false)

  const inputRef = useRef<HTMLInputElement>(null)

  // Subscribe to programmatic open events (`dispatchOpenSessionTimeMachine`).
  useEffect(() => {
    return subscribeOpenSessionTimeMachine((detail) => {
      if (detail.initialQuery !== undefined) setQuery(detail.initialQuery)
      if (detail.deep !== undefined) setDeep(detail.deep)
      setSelectedIndex(0)
      setOpen(true)
    })
  }, [])

  // Global keyboard shortcut: `⌘⇧F` / `Ctrl+Shift+F`.
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.shiftKey && !e.altKey && e.key.toLowerCase() === 'f') {
        e.preventDefault()
        setOpen((prev) => !prev)
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [])

  useEffect(() => {
    if (!open) return
    const timer = setTimeout(() => inputRef.current?.focus(), 15)
    return () => clearTimeout(timer)
  }, [open])

  // Convert local store sessions into fallback browse hits when query is empty and backend is offline/mocked.
  const fallbackBrowseHits = useMemo<SessionSearchHitDTO[]>(() => {
    return (store.sessions ?? [])
      .filter((s) => !s.synthetic && s.type !== 'agent' && !s.parentChatID)
      .slice(0, 30)
      .map((s) => ({
        session: {
          chat_id: s.chatID,
          channel: s.channel || 'web',
          label: s.label || s.chatID,
          first_prompt: s.firstPrompt,
          work_dir: s.workDir,
          model: s.model,
          last_active: s.lastActive,
          last_active_ns: s.lastActiveNs,
          pinned: s.pinned,
          archived_at: s.archivedAt,
          message_count: s.messageCount,
          preview: s.preview,
        },
        matched_in: 'preview' as const,
        snippet: s.preview || s.firstPrompt || '',
      }))
  }, [store.sessions])

  // Debounced search / recent browse effect with AbortController cancellation.
  useEffect(() => {
    if (!open) return
    const trimmed = query.trim()
    const controller = new AbortController()

    if (!trimmed) {
      setSearching(true)
      setElapsedMs(null)
      setDeepScanned(0)
      const timer = setTimeout(() => {
        void listSessionsCatalog(
          {
            limit: 35,
            channel: channelFilter || undefined,
            work_dir: workDirFilter || undefined,
            archived: includeArchived ? 'all' : 'exclude',
          },
          controller.signal,
        )
          .then((res) => {
            if (controller.signal.aborted) return
            const merged: RawSessionCatalogItemDTO[] = [
              ...(res.active_live ?? []),
              ...(res.pinned ?? []),
              ...(res.sessions ?? []),
            ]
            const seen = new Set<string>()
            const unique: SessionSearchHitDTO[] = []
            for (const item of merged) {
              const k = `${item.channel || 'web'}:${item.chat_id}`
              if (seen.has(k)) continue
              seen.add(k)
              unique.push({
                session: item,
                matched_in: 'preview',
                snippet: item.preview || item.first_prompt || '',
              })
            }
            setHits(unique)
            setSelectedIndex(0)
            setSearching(false)
          })
          .catch(() => {
            if (controller.signal.aborted) return
            setHits(fallbackBrowseHits)
            setSelectedIndex(0)
            setSearching(false)
          })
      }, 40)
      return () => {
        clearTimeout(timer)
        controller.abort()
      }
    }

    setSearching(true)
    const timer = setTimeout(() => {
      const t0 = performance.now()
      void searchSessionsHistory(
        {
          query: trimmed,
          deep,
          channel: channelFilter || undefined,
          work_dir: workDirFilter || undefined,
          since_days: sinceDays > 0 ? sinceDays : undefined,
          include_archived: includeArchived,
          limit: 50,
        },
        controller.signal,
      )
        .then((res) => {
          if (controller.signal.aborted) return
          const dt = Math.max(1, Math.round(performance.now() - t0))
          setHits(res.hits ?? [])
          setDeepScanned(res.deep_scanned ?? 0)
          setElapsedMs(dt)
          setSelectedIndex(0)
          setSearching(false)
        })
        .catch(() => {
          if (controller.signal.aborted) return
          setHits([])
          setSearching(false)
        })
    }, 120)

    return () => {
      clearTimeout(timer)
      controller.abort()
    }
  }, [open, query, deep, includeArchived, sinceDays, channelFilter, workDirFilter, fallbackBrowseHits])

  const selectedHit = hits[selectedIndex] ?? null

  // Fetch read-only Instant Conversation Peek whenever selectedHit changes.
  const selectedChannel = selectedHit?.session.channel || 'web'
  const selectedChatID = selectedHit?.session.chat_id || ''
  const selectedTurnID = selectedHit?.turn_id ?? 0

  useEffect(() => {
    if (!open || !selectedChatID) {
      setPeekData(null)
      setPeekLoading(false)
      return
    }
    const controller = new AbortController()
    setPeekLoading(true)
    const timer = setTimeout(() => {
      void peekSessionTurn(
        {
          channel: selectedChannel,
          chat_id: selectedChatID,
          turn_id: selectedTurnID > 0 ? selectedTurnID : undefined,
          radius: 2,
        },
        controller.signal,
      )
        .then((res) => {
          if (controller.signal.aborted) return
          setPeekData(res)
          setPeekLoading(false)
        })
        .catch(() => {
          if (controller.signal.aborted) return
          setPeekData(null)
          setPeekLoading(false)
        })
    }, 60)

    return () => {
      clearTimeout(timer)
      controller.abort()
    }
  }, [open, selectedChannel, selectedChatID, selectedTurnID])

  const closeModal = useCallback(() => setOpen(false), [])

  const openHitSession = useCallback(
    (hit: SessionSearchHitDTO) => {
      const ch = hit.session.channel || 'web'
      const cid = hit.session.chat_id
      const title = hit.session.label || cid
      store.activateSession(cid, ch)
      openAgentSessionTab(tabManager, cid, ch, title)
      if (hit.turn_id && hit.turn_id > 0) {
        dispatchFocusSessionTurn({
          channel: ch,
          chatID: cid,
          turnID: hit.turn_id,
          messageID: hit.message_id,
        })
      }
      closeModal()
    },
    [store, tabManager, closeModal],
  )

  const handleForkSelected = useCallback(async () => {
    if (!selectedHit || !store.forkSession) return
    const ch = selectedHit.session.channel || 'web'
    const cid = selectedHit.session.chat_id
    const forkLabel = `${selectedHit.session.label || cid} fork`
    const newID = await store.forkSession(cid, ch, forkLabel)
    if (newID) {
      openAgentSessionTab(tabManager, newID, 'web', forkLabel)
      closeModal()
    }
  }, [selectedHit, store, tabManager, closeModal])

  const handleUnarchiveSelected = useCallback(async () => {
    if (!selectedHit || !store.archiveSession) return
    const ch = selectedHit.session.channel || 'web'
    const cid = selectedHit.session.chat_id
    const ok = await store.archiveSession(cid, ch, false)
    if (ok) {
      setHits((prev) =>
        prev.map((h) =>
          h.session.chat_id === cid && (h.session.channel || 'web') === ch
            ? { ...h, session: { ...h.session, archived_at: 0 } }
            : h,
        ),
      )
    }
  }, [selectedHit, store])

  const handleInputKeyDown = (e: React.KeyboardEvent<HTMLInputElement>) => {
    if (e.key === 'Escape') {
      e.preventDefault()
      closeModal()
      return
    }
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'd') {
      e.preventDefault()
      setDeep((v) => !v)
      return
    }
    if (e.key === 'ArrowDown') {
      e.preventDefault()
      if (hits.length > 0) setSelectedIndex((i) => (i + 1) % hits.length)
      return
    }
    if (e.key === 'ArrowUp') {
      e.preventDefault()
      if (hits.length > 0) setSelectedIndex((i) => (i - 1 + hits.length) % hits.length)
      return
    }
    if (e.key === 'Enter' && selectedHit) {
      e.preventDefault()
      openHitSession(selectedHit)
    }
  }

  const projects = store.projects ?? []

  return (
    <AnimatePresence>
      {open && (
        <motion.div
          key="time-machine-backdrop"
          data-testid="time-machine-backdrop"
          initial={{ opacity: 0 }}
          animate={{ opacity: 1 }}
          exit={{ opacity: 0 }}
          transition={{ duration: prefersReduced ? 0.05 : 0.15 }}
          onClick={closeModal}
          className="fixed inset-0 z-50 flex items-start justify-center bg-black/55 px-4 pt-[7vh] backdrop-blur-md"
        >
          <motion.div
            key="time-machine-dialog"
            role="dialog"
            aria-modal="true"
            aria-label={t('session.timeMachineTitle')}
            data-testid="session-time-machine-dialog"
            initial={prefersReduced ? { opacity: 0 } : { opacity: 0, scale: 0.96, y: -12 }}
            animate={prefersReduced ? { opacity: 1 } : { opacity: 1, scale: 1, y: 0 }}
            exit={prefersReduced ? { opacity: 0 } : { opacity: 0, scale: 0.97, y: -8 }}
            transition={prefersReduced ? { duration: 0.05 } : { type: 'spring', stiffness: 430, damping: 32 }}
            onClick={(e) => e.stopPropagation()}
            className="flex h-[min(78vh,680px)] w-full max-w-[960px] flex-col overflow-hidden rounded-2xl border border-border-strong/75 bg-bg-elevated/96 text-text-primary shadow-[var(--shadow-elevated)] backdrop-blur-2xl"
          >
            {/* Top Search Bar */}
            <div className="flex shrink-0 items-center gap-2.5 border-b border-border-subtle px-4 py-3">
              <div className="flex size-7 shrink-0 items-center justify-center rounded-lg bg-accent/12 text-accent">
                <History className="size-4" />
              </div>
              <input
                ref={inputRef}
                data-testid="time-machine-input"
                type="text"
                value={query}
                onChange={(e) => setQuery(e.target.value)}
                onKeyDown={handleInputKeyDown}
                placeholder={t('session.timeMachinePlaceholder')}
                className="min-w-0 flex-1 bg-transparent text-[14px] text-text-primary outline-none placeholder:text-text-muted"
              />
              {query && (
                <button
                  type="button"
                  aria-label={t('common.clear')}
                  onClick={() => setQuery('')}
                  className="rounded-md p-1 text-text-muted transition-colors hover:bg-bg-tertiary hover:text-text-primary"
                >
                  <X className="size-3.5" />
                </button>
              )}
              <button
                type="button"
                data-testid="time-machine-deep-toggle"
                aria-pressed={deep}
                title={t('session.timeMachineDeepHint')}
                onClick={() => setDeep((v) => !v)}
                className={cn(
                  'inline-flex shrink-0 items-center gap-1.5 rounded-full border px-3 py-1 text-xs font-medium transition-all',
                  deep
                    ? 'border-accent/50 bg-accent/15 text-accent shadow-[0_0_14px_-3px_var(--accent)]'
                    : 'border-border-subtle bg-bg-secondary text-text-muted hover:text-text-primary',
                )}
              >
                <Sparkles className="size-3.5" />
                <span>{t('session.timeMachineDeep')}</span>
              </button>
              <button
                type="button"
                onClick={closeModal}
                aria-label={t('common.close')}
                className="rounded-lg border border-border-subtle bg-bg-secondary px-2 py-1 font-mono text-[10.5px] text-text-muted transition-colors hover:text-text-primary"
              >
                Esc
              </button>
            </div>

            {/* Filter Strip */}
            <div className="flex shrink-0 flex-wrap items-center gap-1.5 border-b border-border-subtle/70 bg-bg-secondary/45 px-4 py-2 text-[11px]">
              {([0, 7, 30, 90] as SinceWindow[]).map((days) => {
                const active = sinceDays === days
                const label =
                  days === 0
                    ? t('session.timeMachineSinceAll')
                    : days === 7
                      ? t('session.timeMachineSince7d')
                      : days === 30
                        ? t('session.timeMachineSince30d')
                        : t('session.timeMachineSince90d')
                return (
                  <button
                    key={days}
                    type="button"
                    onClick={() => setSinceDays(days)}
                    className={cn(
                      'rounded-full border px-2.5 py-0.5 transition-colors',
                      active
                        ? 'border-accent/40 bg-accent/12 font-medium text-accent'
                        : 'border-border-subtle bg-bg-primary/60 text-text-muted hover:text-text-secondary',
                    )}
                  >
                    {label}
                  </button>
                )
              })}

              <span className="mx-1 h-3.5 w-px bg-border-subtle" aria-hidden />

              {(['', 'web', 'cli', 'feishu'] as const).map((ch) => {
                const active = channelFilter === ch
                const label = ch === '' ? t('channel.all') : t(`channel.${ch}`) || ch
                return (
                  <button
                    key={ch || 'all'}
                    type="button"
                    onClick={() => setChannelFilter(ch)}
                    className={cn(
                      'rounded-full border px-2.5 py-0.5 transition-colors',
                      active
                        ? 'border-accent/40 bg-accent/12 font-medium text-accent'
                        : 'border-border-subtle bg-bg-primary/60 text-text-muted hover:text-text-secondary',
                    )}
                  >
                    {label}
                  </button>
                )
              })}

              {projects.length > 0 && (
                <select
                  aria-label={t('session.allProjects')}
                  value={workDirFilter}
                  onChange={(e) => setWorkDirFilter(e.target.value)}
                  className="ml-1 max-w-[11rem] truncate rounded-full border border-border-subtle bg-bg-primary/70 px-2.5 py-0.5 text-[11px] text-text-secondary outline-none focus:border-accent/45"
                >
                  <option value="">{t('session.allProjects')}</option>
                  {projects.map((p) => (
                    <option key={p.workDir} value={p.workDir}>
                      {basename(p.workDir)} ({p.count})
                    </option>
                  ))}
                </select>
              )}

              <button
                type="button"
                data-testid="time-machine-archived-toggle"
                aria-pressed={includeArchived}
                onClick={() => setIncludeArchived((v) => !v)}
                className={cn(
                  'ml-auto inline-flex items-center gap-1 rounded-full border px-2.5 py-0.5 transition-colors',
                  includeArchived
                    ? 'border-accent/35 bg-accent/10 font-medium text-accent'
                    : 'border-border-subtle bg-bg-primary/60 text-text-muted hover:text-text-secondary',
                )}
              >
                <Archive className="size-3" />
                <span>{t('session.timeMachineIncludeArchived')}</span>
              </button>
            </div>

            {/* Main Split Body */}
            <div className="grid min-h-0 flex-1 grid-cols-1 divide-y divide-border-subtle md:grid-cols-[minmax(300px,43%)_1fr] md:divide-x md:divide-y-0">
              {/* Left Pane: Ranked Hit Stream */}
              <div className="flex min-h-0 flex-col overflow-y-auto p-2" data-testid="time-machine-hits-pane">
                {searching && hits.length === 0 ? (
                  <div className="flex flex-1 flex-col items-center justify-center gap-2 py-12 text-xs text-text-muted">
                    <Loader2 className="size-4 animate-spin text-accent" />
                    <span>{t('session.timeMachineSearching')}</span>
                  </div>
                ) : hits.length === 0 ? (
                  <div className="flex flex-1 flex-col items-center justify-center gap-2 px-6 py-12 text-center text-xs text-text-muted">
                    <Search className="size-5 opacity-45" />
                    <span>{query.trim() ? t('session.timeMachineNoMatch') : t('session.timeMachineEmpty')}</span>
                  </div>
                ) : (
                  hits.map((hit, idx) => {
                    const active = idx === selectedIndex
                    const sess = hit.session
                    const isArchived = (sess.archived_at ?? 0) > 0
                    const isTurnMatch = hit.matched_in === 'message' && (hit.turn_id ?? 0) > 0
                    return (
                      <button
                        key={`${sess.channel || 'web'}:${sess.chat_id}:${hit.turn_id ?? 0}:${idx}`}
                        type="button"
                        data-testid="time-machine-hit"
                        data-active={active ? 'true' : 'false'}
                        onMouseEnter={() => setSelectedIndex(idx)}
                        onClick={() => setSelectedIndex(idx)}
                        onDoubleClick={() => openHitSession(hit)}
                        className={cn(
                          'group relative mb-1 flex w-full flex-col gap-1 rounded-xl border px-3 py-2.5 text-left transition-colors',
                          active
                            ? 'border-accent/45 bg-accent/10 shadow-[var(--shadow-sm)]'
                            : 'border-transparent hover:border-border-subtle hover:bg-bg-secondary/65',
                        )}
                      >
                        <div className="flex items-center justify-between gap-2">
                          <span className="min-w-0 flex-1 truncate text-[12.5px] font-semibold text-text-primary">
                            {highlightQueryTokens(sess.label || sess.chat_id, query)}
                          </span>
                          <span className="shrink-0 text-[10px] tabular-nums text-text-muted">
                            {relativeTime(sess.last_active, t)}
                          </span>
                        </div>

                        {hit.snippet && (
                          <p className="line-clamp-2 text-[11.5px] leading-relaxed text-text-secondary">
                            {highlightQueryTokens(hit.snippet, query)}
                          </p>
                        )}

                        <div className="mt-0.5 flex flex-wrap items-center gap-1.5 text-[10px]">
                          {query.trim() && (
                            <span
                              className={cn(
                                'rounded-md px-1.5 py-0.5 font-medium',
                                isTurnMatch
                                  ? 'bg-accent/18 text-accent ring-1 ring-accent/30'
                                  : 'bg-bg-tertiary text-text-secondary',
                              )}
                            >
                              {matchBadgeLabel(hit.matched_in, hit.turn_id, t)}
                            </span>
                          )}
                          {sess.work_dir && (
                            <span className="inline-flex max-w-[10rem] items-center gap-1 truncate rounded-md bg-bg-tertiary/70 px-1.5 py-0.5 font-mono text-text-muted">
                              <FolderGit2 className="size-2.5 shrink-0" />
                              <span className="truncate">{basename(sess.work_dir)}</span>
                            </span>
                          )}
                          <span className="rounded-md bg-bg-tertiary/60 px-1.5 py-0.5 font-mono uppercase text-text-muted">
                            {sess.channel || 'web'}
                          </span>
                          {isArchived && (
                            <span className="inline-flex items-center gap-0.5 rounded-md bg-amber-500/12 px-1.5 py-0.5 text-amber-500">
                              <Archive className="size-2.5" />
                              <span>{t('session.archive')}</span>
                            </span>
                          )}
                        </div>
                      </button>
                    )
                  })
                )}
              </div>

              {/* Right Pane: Instant Conversation Peek */}
              <div className="flex min-h-0 flex-col bg-bg-primary/55" data-testid="time-machine-peek-pane">
                {!selectedHit ? (
                  <div className="flex flex-1 flex-col items-center justify-center gap-2 px-6 text-center text-xs text-text-muted">
                    <MessageSquareText className="size-6 opacity-40" />
                    <span>{t('session.timeMachinePeekEmpty')}</span>
                  </div>
                ) : (
                  <>
                    {/* Peek Header */}
                    <div className="flex shrink-0 items-start justify-between gap-3 border-b border-border-subtle px-4 py-3">
                      <div className="min-w-0 flex-1">
                        <div className="flex items-center gap-2">
                          <span className="rounded-md bg-accent/12 px-1.5 py-0.5 text-[10px] font-semibold tracking-wide text-accent">
                            {t('session.timeMachinePeekHeader')}
                          </span>
                          {selectedHit.session.model && (
                            <span className="truncate rounded-md border border-border-subtle bg-bg-secondary px-1.5 py-0.5 font-mono text-[10px] text-text-muted">
                              {selectedHit.session.model}
                            </span>
                          )}
                        </div>
                        <h3 className="mt-1 truncate text-sm font-semibold text-text-primary">
                          {selectedHit.session.label || selectedHit.session.chat_id}
                        </h3>
                        {selectedHit.session.work_dir && (
                          <div className="mt-0.5 flex items-center gap-1 truncate font-mono text-[11px] text-text-muted">
                            <FolderGit2 className="size-3 shrink-0" />
                            <span className="truncate">{selectedHit.session.work_dir}</span>
                          </div>
                        )}
                      </div>
                      <div className="flex shrink-0 items-center gap-1.5 text-[11px] text-text-muted">
                        <Clock className="size-3" />
                        <span>{relativeTime(selectedHit.session.last_active, t)}</span>
                      </div>
                    </div>

                    {/* Peek Messages Body */}
                    <div className="min-h-0 flex-1 space-y-2.5 overflow-y-auto p-4">
                      {peekLoading ? (
                        <div className="flex h-full items-center justify-center gap-2 text-xs text-text-muted">
                          <Loader2 className="size-4 animate-spin text-accent" />
                          <span>{t('session.timeMachinePeekLoading')}</span>
                        </div>
                      ) : !peekData || peekData.messages.length === 0 ? (
                        <div className="flex h-full flex-col items-center justify-center gap-2 text-center text-xs text-text-muted">
                          <MessageSquareText className="size-5 opacity-40" />
                          <span>{t('session.timeMachinePeekNoMessages')}</span>
                        </div>
                      ) : (
                        peekData.messages.map((msg) => {
                          const isUser = msg.role === 'user'
                          const isMatched = msg.matched === true
                          return (
                            <div
                              key={msg.id}
                              data-testid={isMatched ? 'time-machine-peek-matched-turn' : 'time-machine-peek-turn'}
                              className={cn(
                                'rounded-xl border p-3 text-xs transition-colors',
                                isMatched
                                  ? 'border-accent/55 bg-accent/10 shadow-[0_0_20px_-8px_var(--accent)]'
                                  : isUser
                                    ? 'border-border-subtle bg-bg-secondary/75'
                                    : 'border-border-subtle/70 bg-bg-elevated/70',
                              )}
                            >
                              <div className="mb-1.5 flex items-center justify-between gap-2 text-[10.5px]">
                                <span className="inline-flex items-center gap-1.5 font-semibold text-text-secondary">
                                  {isUser ? (
                                    <User className="size-3 text-accent" />
                                  ) : (
                                    <Bot className="size-3 text-emerald-400" />
                                  )}
                                  <span>{isUser ? 'User' : 'Assistant'}</span>
                                  {msg.turn_id && msg.turn_id > 0 ? (
                                    <span className="rounded bg-bg-tertiary px-1.5 py-px font-mono text-[10px] text-text-muted">
                                      Turn #{msg.turn_id}
                                    </span>
                                  ) : null}
                                </span>
                                {isMatched && (
                                  <span className="rounded-full bg-accent/20 px-2 py-0.5 text-[10px] font-semibold text-accent">
                                    ★ {matchBadgeLabel('message', msg.turn_id, t)}
                                  </span>
                                )}
                              </div>
                              <div className="whitespace-pre-wrap break-words leading-relaxed text-text-primary/95">
                                {highlightQueryTokens(msg.content, query)}
                              </div>
                            </div>
                          )
                        })
                      )}
                    </div>

                    {/* Peek Action Footer */}
                    <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-t border-border-subtle bg-bg-secondary/50 px-4 py-2.5">
                      <div className="flex items-center gap-1.5">
                        <button
                          type="button"
                          onClick={() => void handleForkSelected()}
                          className="inline-flex items-center gap-1.5 rounded-lg border border-border-subtle bg-bg-elevated px-2.5 py-1.5 text-xs font-medium text-text-secondary transition-colors hover:border-border-strong hover:text-text-primary"
                        >
                          <GitFork className="size-3.5" />
                          <span>{t('session.fork')}</span>
                        </button>
                        {(selectedHit.session.archived_at ?? 0) > 0 && (
                          <button
                            type="button"
                            onClick={() => void handleUnarchiveSelected()}
                            className="inline-flex items-center gap-1.5 rounded-lg border border-border-subtle bg-bg-elevated px-2.5 py-1.5 text-xs font-medium text-text-secondary transition-colors hover:border-border-strong hover:text-text-primary"
                          >
                            <ArchiveRestore className="size-3.5" />
                            <span>{t('session.unarchive')}</span>
                          </button>
                        )}
                      </div>

                      <button
                        type="button"
                        data-testid="time-machine-jump-btn"
                        onClick={() => openHitSession(selectedHit)}
                        className="inline-flex items-center gap-1.5 rounded-xl bg-accent px-3.5 py-1.5 text-xs font-semibold text-white shadow-[var(--shadow-sm)] transition-transform hover:opacity-95 active:scale-[0.985]"
                      >
                        <span>
                          {selectedHit.turn_id && selectedHit.turn_id > 0
                            ? t('session.timeMachineOpenAtTurn', { turn: selectedHit.turn_id })
                            : t('session.timeMachineOpenSession')}
                        </span>
                        <ArrowUpRight className="size-3.5" />
                      </button>
                    </div>
                  </>
                )}
              </div>
            </div>

            {/* Bottom Telemetry Bar */}
            <div className="flex shrink-0 items-center justify-between border-t border-border-subtle bg-bg-secondary/70 px-4 py-2 text-[10.5px] text-text-muted">
              <div className="flex items-center gap-2">
                {elapsedMs !== null && query.trim() ? (
                  <span>
                    {deep
                      ? t('session.timeMachineDeepStats', {
                          count: hits.length,
                          scanned: deepScanned,
                          ms: elapsedMs,
                        })
                      : t('session.timeMachineStats', {
                          count: hits.length,
                          ms: elapsedMs,
                        })}
                  </span>
                ) : (
                  <span>{t('session.timeMachineTitle')}</span>
                )}
              </div>
              <div className="flex items-center gap-3">
                <span className="hidden items-center gap-1 sm:inline-flex">
                  <kbd className="rounded border border-border bg-bg-primary px-1 font-mono text-[9.5px]">↑↓</kbd>
                  <span>Preview</span>
                </span>
                <span className="inline-flex items-center gap-1">
                  <kbd className="rounded border border-border bg-bg-primary px-1 font-mono text-[9.5px]">↵</kbd>
                  <span>Jump</span>
                </span>
                <span className="hidden items-center gap-1 sm:inline-flex">
                  <kbd className="rounded border border-border bg-bg-primary px-1 font-mono text-[9.5px]">⌘D</kbd>
                  <span>{t('session.timeMachineDeep')}</span>
                </span>
              </div>
            </div>
          </motion.div>
        </motion.div>
      )}
    </AnimatePresence>
  )
}
