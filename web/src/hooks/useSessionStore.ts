/**
 * useSessionStore — session list state + data layer (Spec 3).
 *
 * Responsibilities:
 *   - render the cached tree, then refresh it with POST /api/session-tree
 *   - derive session status from SSE events:
 *       session.action 'busy'   → running
 *       session.action 'idle'   → idle
 *       ask_user message        → waiting_input
 *       (any error msg)         → error  (best-effort; not in scope UI)
 *   - star persistence (localStorage, Spec 3 §3.3)
 *   - create / switch / rename / delete via REST, with EventSource switching
 *   - CWD error handling with toast (Child 5)
 *
 * Backend contracts (channel/web/web_api.go):
 *   POST   /api/session-tree                 → { ok, data: { sessions } }
 *   POST   /api/chats/create {label}         → { ok, data: { chat_id } }
 *   POST   /api/chats/{id}/switch {channel}  → { ok, data: { chat_id, channel } }
 *   POST   /api/chats/{id}/rename {channel,label} → { ok }
 *   POST   /api/chats/{id}/delete {channel}       → { ok, data: {} }
 *   POST   /api/rpc set_cwd                  → set working directory
 *   GET    /api/sse?chat_id=...&channel=...  → server events
 */
import { createElement, createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { toast } from 'sonner'
import { getContextUsage, setCwd } from '@/components/agent/api'
import { useWSConnection } from '@/hooks/useWSConnection'
import { postAPI } from '@/lib/api'
import { syncSettingToServer, SETTINGS_SYNCED_EVENT } from '@/lib/userSettings'
import { DEFAULT_SESSION_CATEGORY, groupSessions, isSessionCategory, isWebSubAgentChatID, parseAgentChatID, sameSession, sessionKey, sortSessions } from '@/lib/session-grouping'
import { clearSessionCaches, loadSessionTreeCache, saveSessionTreeCache, sessionCacheKey } from '@/lib/webCache'
import { rememberRecentWorkDir } from '@/lib/recent-workdirs'
import { initialActiveSession, isEmbeddedHostPage, readHostIdentity } from '@/plugin-runtime/sessionIdentity'
import { askUserResolvedTip, shouldTipAskUserResolved } from '@/lib/askUserResolved'
import {
  applyArtifactUpdatedEvent,
  applyAskUpdatedEvent,
  applyReviewCommentsUpdatedEvent,
  resyncInteractionsForSession,
} from '@/interactions/store'
import { workspaceActions } from '@/workspace/workspaceActions'
import { notifyLineageChanged } from '@/lib/sessionEvents'
import type { SessionCategory, SessionEvent, SessionInfo, SessionSelector, SessionStatus, TodoItem } from '@/types/shared'
import type { AskUserPrompt, AskUserQuestion } from '@/types/agent'

const STARRED_KEY = 'xbot-starred'
const CATEGORY_KEY = 'xbot:session-category'
/** Collapsed group keys (`collapseKey(category, groupKey)`). Frontend-only —
 *  same convention as panel heights/widths (never synced to the server). */
const COLLAPSED_GROUPS_KEY = 'xbot:session-collapsed-groups'
const UNREAD_KEY = 'xbot:session-unread'
const ACTIVE_CHANNEL_KEY = 'xbot:active-channel'
const DEFAULT_CHANNEL = 'web'
/** Deduplicates auto-open for request_feedback=true artifacts by `${id}:v${version}`. */
const autoOpenedArtifactVersions = new Set<string>()
const TRANSIENT_SUBAGENT_TTL_MS = 10 * 60 * 1000
/** How long an SSE session(busy)/subagent_started event is trusted over a
 * contradicting HTTP session-tree response. The session-tree RPC reads
 * chatCancelCh, which lags the SSE idle event by up to one round-trip — the
 * window absorbs that lag. Past the window, HTTP is authoritative (idle wins),
 * so a LOST idle event (SSE ring eviction, disconnect window, cross-route
 * delivery gap) is corrected on the next refresh instead of forcing running
 * forever. */
const EXECUTING_TRUST_WINDOW_MS = 15_000
/** Sidebar session-tree page size (backend pagination). */
const SESSION_TREE_PAGE_SIZE = 60

/** WSMessage shape we care about here (avoids importing the full envelope). */
interface AskUserEnvelope {
  type: string
  chat_id?: string
}

/**
 * Normalize a server AskUser payload (snake_case wire contract, see
 * protocol/events.go) into the frontend prompt shape.
 *
 * Single implementation for BOTH carriers: the live ask_user event and the
 * DB-authoritative `get_pending_ask_user` hydration. Duplicating this mapping
 * was how multi_select/allow_other silently regressed before.
 *
 * Returns **null** when the payload carries no usable question — a real prompt
 * always has at least one (the model cannot ask nothing). A payload without
 * questions is therefore NOT a prompt, and synthesizing an empty one was a
 * whole-app crash: the panel rendered with `questions: []`, `questions[0]` was
 * `undefined` and reading `.allowOther` threw inside render, so the crash
 * boundary replaced the entire panel (2026-09-20 CI: 9 E2E specs red after a
 * generic `/api/rpc` mock answered `get_pending_ask_user` with `{ok:true}`).
 * Callers MUST treat null as "nothing to show" — never as "cancel the pending
 * prompt"; absence/removal stays event-driven (ask_user_resolved) or
 * row-driven (reconcileAskUserPrompts).
 */
export function parseAskUserPrompt(payload: unknown, fallbackRequestID?: string): AskUserPrompt | null {
  // The payload is unvalidated wire data (live SSE event / RPC response) — the
  // declared shape could never be trusted, so narrow it here instead of lying
  // at the boundary with a structural parameter type.
  const env =
    payload && typeof payload === 'object' ? (payload as Record<string, unknown>) : null
  const questions: AskUserQuestion[] = []
  const raw = env?.questions
  if (Array.isArray(raw)) {
    for (const q of raw) {
      if (!q || typeof q !== 'object') continue
      const o = q as Record<string, unknown>
      const question = typeof o.question === 'string' ? o.question : ''
      const options = Array.isArray(o.options)
        ? o.options.filter((x): x is string => typeof x === 'string')
        : undefined
      // Only drop a question that has NEITHER text NOR options. A question
      // with no prompt text but real options (the LLM sometimes emits
      // `{allow_other:true, options:[...]}` without `question`) must still
      // survive so the panel renders the options — the title is skipped.
      if (!question && !(options && options.length > 0)) continue
      // snake_case → camelCase so AskUserPanel renders multi-select checkboxes
      // and the "Other" toggle.
      questions.push({
        question,
        options,
        multiSelect: o.multi_select === true,
        allowOther: o.allow_other === true,
      })
    }
  }
  if (questions.length === 0) return null
  const explicitId = typeof env?.request_id === 'string' && env.request_id ? env.request_id : undefined
  const requestId = explicitId ?? fallbackRequestID ?? String(Date.now())
  return { requestId, questions }
}

export interface SessionGroup {
  key: string
  sessions: SessionInfo[]
}

export interface SessionStore {
  sessions: SessionInfo[]
  groups: SessionGroup[]
  /** Flat list, sorted (starred-first, lastActive-desc) — used by search. */
  sortedSessions: SessionInfo[]
  activeSessionId: string | null
  activeSession: SessionSelector | null
  starredIds: string[]
  category: SessionCategory
  /** Set of session keys with unread replies. */
  unreadIds: string[]
  /** Currently selected channel filter (null = show all). */
  activeChannel: string | null
  loading: boolean
  error: string | null
  /** SubAgent sessions for visible parent chats. */
  subAgents: SessionInfo[]
  /** Pending AskUser prompts keyed by "channel:chatID". Survives session switch. */
  askUserPrompts: Map<string, AskUserPrompt>
  /** 每次收件箱处置完卡片就 +1；会话面板靠它触发 history 重拉。
   *
   *  为什么不直接监听 window 事件：per-session 代码不许挂全局监听
   *  （多会话面板会重复响应，跨会话污染 —— eslint no-restricted-properties 会拦）。
   *  全局状态放 store，per-session 只读 state。 */
  historyEpoch: number
  /** 收件箱处置完卡片后调用，让挂着的会话面板重新拉 history。 */
  bumpHistoryEpoch: () => void
  setCategory: (c: SessionCategory) => void
  /** Collapsed groups, keyed by `collapseKey(category, groupKey)`. For the
   *  project (path) category this is "remembered per project". */
  collapsedGroups: Set<string>
  /** Toggle one group's collapsed state (persisted). */
  toggleGroupCollapsed: (key: string) => void
  /** Collapse or expand every listed group at once（「全部折叠/展开」）. */
  setGroupsCollapsed: (keys: string[], collapsed: boolean) => void
  setActiveChannel: (channel: string | null) => void
  markRead: (key: string) => void
  /** Optimistically set a session's status (e.g. running after send). */
  setStatus: (selector: SessionSelector, status: SessionStatus) => void
  refresh: () => Promise<void>
  /** Whether more paginated web sessions exist beyond the loaded window. */
  hasMore: boolean
  /** Fetch the next page of web sessions and append them (backend pagination). */
  loadMore: () => Promise<void>
  toggleStar: (id: string) => void
  createSession: (label?: string, workPath?: string, model?: string, subscriptionId?: string) => Promise<string | null>
  /** Fork: copy/pointer a session's conversation context into a new session. Returns new chatID or null. */
  forkSession: (sourceChatID: string, sourceChannel?: string, label?: string, uptoHistoryID?: number) => Promise<string | null>
  switchSession: (id: string, channel: string) => Promise<void>
  /** Lightweight session activation (no cache clearing, no async wait).
   * Used when switching active tabs — each tab keeps its own state, so we
   * only need to update the sidebar highlight + backend tracking. */
  activateSession: (id: string, channel: string) => void
  renameSession: (id: string, channel: string, label: string) => Promise<boolean>
  deleteSession: (id: string, channel: string) => Promise<boolean>
  /** Batch-update sort_order for sessions (drag-and-drop reordering). */
  reorderSessions: (channel: string, orderedIDs: string[]) => Promise<boolean>
  /** Clear the AskUser prompt for a session (after answer/cancel). */
  clearAskUserPrompt: (channel: string, chatID: string) => void
  /**
   * 记下刚答过的 prompt `requestId`（闪回防线）；传空串 = 撤销抑制。见 store 内实现注释。
   * ⛔ 必须与 `clearAskUserPrompt` **同时**在点击那一刻调用（不要等 `ws.send` 往返）。
   */
  markAskUserAnswered: (channel: string, chatID: string, requestId: string) => void
  /**
   * Store a server-authoritative pending AskUser prompt (hydration of a missed
   * live event). Presence is authoritative (a pending prompt ALWAYS yields a
   * rendered panel); absence is NOT (a fetch requested before the prompt was
   * registered must never cancel a live panel — removal stays driven by
   * ask_user_resolved / session-row reconciliation).
   */
  hydrateAskUserPrompt: (channel: string, chatID: string, prompt: AskUserPrompt) => void
  /** Optional non-destructive project filter (`work_dir`, null = all projects). */
  workDirFilter?: string | null
  setWorkDirFilter?: (dir: string | null) => void
  /** Archive filter ('exclude' = active Chrono-Stream, 'only' = archived drawer). */
  archivedView?: 'exclude' | 'only'
  setArchivedView?: (view: 'exclude' | 'only') => void
  /** Server-reported total archived sessions count. */
  archivedCount?: number
  /** Server-reported top project directories & counts. */
  projects?: SessionProjectStat[]
  /** Archive or unarchive a single session without deleting history. */
  archiveSession?: (id: string, channel: string, archived?: boolean) => Promise<boolean>
  /** Batch-archive idle sessions older than `idleDays` (default 30). */
  batchArchiveIdleSessions?: (idleDays?: number) => Promise<number>
}

export interface SessionProjectStat {
  workDir: string
  count: number
}

export interface SessionsListCursor {
  last_active_ns: number
  chat_id: string
  channel: string
}

/* ── localStorage starred ids ── */

function loadStarred(): string[] {
  try {
    const raw = localStorage.getItem(STARRED_KEY)
    const parsed = raw ? (JSON.parse(raw) as unknown) : null
    if (Array.isArray(parsed)) return parsed.filter((x): x is string => typeof x === 'string')
  } catch {
    /* ignore */
  }
  return []
}

function persistStarred(ids: string[]): void {
  try {
    const value = JSON.stringify(ids)
    localStorage.setItem(STARRED_KEY, value)
    syncSettingToServer(STARRED_KEY, value)
  } catch {
    /* ignore */
  }
}

/* ── localStorage category persistence ── */

function loadCategory(): SessionCategory {
  try {
    const raw = localStorage.getItem(CATEGORY_KEY)
    if (isSessionCategory(raw)) return raw
  } catch {
    /* ignore */
  }
  return DEFAULT_SESSION_CATEGORY
}

function persistCategory(c: SessionCategory): void {
  try {
    localStorage.setItem(CATEGORY_KEY, c)
    syncSettingToServer(CATEGORY_KEY, c)
  } catch {
    /* ignore */
  }
}

/* ── localStorage collapsed-groups persistence (per project) ── */

function loadCollapsedGroups(): string[] {
  try {
    const raw = localStorage.getItem(COLLAPSED_GROUPS_KEY)
    const parsed = raw ? (JSON.parse(raw) as unknown) : null
    if (Array.isArray(parsed)) return parsed.filter((x): x is string => typeof x === 'string')
  } catch {
    /* ignore */
  }
  return []
}

function persistCollapsedGroups(keys: string[]): void {
  try {
    localStorage.setItem(COLLAPSED_GROUPS_KEY, JSON.stringify(keys))
  } catch {
    /* ignore */
  }
}

/* ── localStorage unread set persistence ── */

function loadUnread(): string[] {
  try {
    const raw = localStorage.getItem(UNREAD_KEY)
    const parsed = raw ? (JSON.parse(raw) as unknown) : null
    if (Array.isArray(parsed)) return parsed.filter((x): x is string => typeof x === 'string')
  } catch {
    /* ignore */
  }
  return []
}

function persistUnread(ids: string[]): void {
  try {
    localStorage.setItem(UNREAD_KEY, JSON.stringify(ids))
  } catch {
    /* ignore */
  }
}

/* ── localStorage active channel persistence ── */

function loadActiveChannel(): string | null {
  try {
    const raw = localStorage.getItem(ACTIVE_CHANNEL_KEY)
    if (raw === null || typeof raw === 'string') return raw
  } catch {
    /* ignore */
  }
  return null
}

function persistActiveChannel(channel: string | null): void {
  try {
    if (channel === null) localStorage.removeItem(ACTIVE_CHANNEL_KEY)
    else localStorage.setItem(ACTIVE_CHANNEL_KEY, channel)
  } catch {
    /* ignore */
  }
}

/* ── API responses ── */

export interface ListSessionTreeResponse {
  active_live?: RawTreeNode[]
  pinned?: RawTreeNode[]
  sessions?: RawTreeNode[]
  orphan_subagents?: RawChat[]
  has_more?: boolean
  next_cursor?: SessionsListCursor | null
  next_offset?: number
  archived_count?: number
  projects?: { work_dir: string; count: number }[]
}
export interface RawChat {
  chat_id: string
  channel?: string
  label: string
  first_prompt?: string
  work_dir?: string
  model?: string
  last_active: string
  last_active_ns?: number
  created_at?: string
  created_at_ns?: number
  sort_order?: number
  pinned?: boolean
  archived_at?: number
  message_count?: number
  preview?: string
  is_current?: boolean
  type?: string
  full_key?: string
  role?: string
  instance?: string
  parent_chat_id?: string
  parent_channel?: string
  fork_parent_chat_id?: string
  fork_parent_channel?: string
  fork_upto_history_id?: number
  fork_turn_id?: number
  fork_kind?: string
  lineage_root_id?: number
  lineage_depth?: number
  historical?: boolean
  running?: boolean
  status?: SessionStatus
  synthetic?: boolean
  children?: RawChat[]
}
export type RawTreeNode = RawChat
interface CreateChatResponse {
  chat_id?: string
}
interface SwitchChatResponse {
  chat_id?: string
  channel?: string
  todos?: TodoItem[]
}
interface TransientSubAgent {
  session: SessionInfo
  updatedAt: number
}
/** Normalize a raw backend chat into a SessionInfo (default status 'idle'). */
function toSessionInfo(c: RawChat, channel: string, children?: SessionInfo[]): SessionInfo {
  const fullKey = c.full_key || c.chat_id
  const parsedAgent = parseAgentChatID(fullKey)
  const isAgent = isRawAgentRow(c, c.channel || channel, parsedAgent)
  const rawChannel = isAgent ? 'agent' : (c.channel || channel)
  const role = parsedAgent?.role || c.role
  const instance = parsedAgent?.instance || c.instance
  const parentChatID = c.parent_chat_id || parsedAgent?.parentChatID
  const parentChannel = c.parent_channel || parsedAgent?.parentChannel
  const isHistoricalAgent = isAgent && c.historical === true
  const label = isAgent
    ? subAgentLabel(c.label, role, instance, c.chat_id)
    : sessionDisplayLabel(c.label, c.chat_id, rawChannel)
  const status = c.status || (c.running ? 'running' : 'idle')
  return {
    chatID: isAgent ? fullKey : c.chat_id,
    channel: rawChannel,
    label,
    firstPrompt: c.first_prompt || undefined,
    workDir: c.work_dir || undefined,
    model: c.model || undefined,
    lastActive: c.last_active,
    lastActiveNs: c.last_active_ns,
    createdAt: c.created_at,
    createdAtNs: c.created_at_ns,
    sortOrder: c.sort_order,
    pinned: !!c.pinned,
    archivedAt: c.archived_at,
    messageCount: c.message_count,
    preview: c.preview || '',
    status,
    isCurrent: !!c.is_current,
    type: isAgent ? 'agent' : 'main',
    fullKey: isAgent ? fullKey : undefined,
    role,
    instance,
    parentChatID,
    parentChannel,
    historical: isHistoricalAgent,
    agentChatID: isAgent ? fullKey : undefined,
    forkParentChatID: !isAgent ? (c.fork_parent_chat_id || c.parent_chat_id) : undefined,
    forkParentChannel: !isAgent ? (c.fork_parent_channel || c.parent_channel) : undefined,
    forkUpToHistoryID: !isAgent ? c.fork_upto_history_id : undefined,
    forkTurnID: !isAgent ? c.fork_turn_id : undefined,
    forkKind: !isAgent ? c.fork_kind : undefined,
    lineageRootID: !isAgent ? c.lineage_root_id : undefined,
    lineageDepth: !isAgent ? c.lineage_depth : undefined,
    // waiting_input (AskUser pending) is mutually exclusive with running: the
    // turn is PAUSED, not executing. The backend tree historically sent
    // running=true for such rows (the pause keeps ss.busy server-side); wave A
    // now sends running=false — this guard makes the exclusion hold regardless,
    // so the sidebar spinner / MessageInput busy state can never light while a
    // prompt is pending ("waiting_input 与 busy 互斥").
    running: status === 'waiting_input' ? false : !!c.running,
    synthetic: !!c.synthetic,
    children,
  }
}

function subAgentLabel(label: string, role?: string, instance?: string, chatID?: string): string {
  const raw = (label || '').trim()
  if (role) {
    return instance ? `${role}/${instance}` : role
  }
  if (!raw || raw === 'default' || raw === '默认会话') return instance || chatID || 'SubAgent'
  return label
}

function sessionDisplayLabel(label: string, chatID: string, channel: string): string {
  if (channel !== 'cli') return label
  const raw = (label || '').trim()
  if (raw && raw !== 'default' && raw !== '默认会话') return label
  const { workDir, name } = parseCLIChatID(chatID)
  if (name && name !== 'default') return name
  const base = basename(workDir)
  return base || name || label || chatID
}

function parseCLIChatID(chatID: string): { workDir: string; name: string } {
  const idx = chatID.lastIndexOf(':')
  if (idx <= 0 || idx === chatID.length - 1) {
    return { workDir: '', name: chatID }
  }
  return { workDir: chatID.slice(0, idx), name: chatID.slice(idx + 1) }
}

function basename(path: string): string {
  const clean = path.replace(/[\\/]+$/, '')
  const slash = Math.max(clean.lastIndexOf('/'), clean.lastIndexOf('\\'))
  return slash >= 0 ? clean.slice(slash + 1) : clean
}

export function normalizeSessionTree(rows: RawTreeNode[], orphanRows: RawChat[] = []): { mainSessions: SessionInfo[]; agents: SessionInfo[] } {
  const mainByKey = new Map<string, SessionInfo>()
  const mainFallback = new Map<string, SessionInfo | null>()
  const agentByKey = new Map<string, SessionInfo>()
  const looseAgentRows: RawChat[] = []
  const normalizeAgentChildren = (children: RawChat[], parentChannel: string, parentChatID: string): SessionInfo[] => {
    const result: SessionInfo[] = []
    for (const child of children) {
      const childChannel = child.channel || 'agent'
      const childAgents = normalizeAgentChildren(child.children || [], childChannel, child.chat_id)
      const agent = toSessionInfo({
        ...child,
        type: 'agent',
        channel: childChannel,
        parent_chat_id: child.parent_chat_id || parentChatID,
        parent_channel: child.parent_channel || parentChannel,
      }, 'agent', childAgents)
      indexAgent(agentByKey, agent)
      result.push(agent)
    }
    return result
  }
  for (const node of rows) {
    if (isRawAgentRow(node)) {
      looseAgentRows.push(node)
      continue
    }
    const parentChannel = node.channel || DEFAULT_CHANNEL
    const childAgents = normalizeAgentChildren(node.children || [], parentChannel, node.chat_id)
    const main = toSessionInfo({
      ...node,
      type: 'main',
      channel: parentChannel,
      parent_chat_id: undefined,
      parent_channel: undefined,
      fork_parent_chat_id: node.fork_parent_chat_id ?? node.parent_chat_id,
      fork_parent_channel: node.fork_parent_channel ?? node.parent_channel,
    }, parentChannel, childAgents)
    const existing = mainByKey.get(sessionKey(main))
    if (existing?.children?.length) {
      for (const child of existing.children) main.children = appendUniqueChild(main.children, child)
    }
    indexMainSession(mainByKey, mainFallback, main)
  }
  for (const row of [...looseAgentRows, ...orphanRows]) {
    const agent = toSessionInfo({ ...row, type: 'agent', channel: row.channel || 'agent' }, 'agent')
    attachOrphanAgent(agent, mainByKey, mainFallback, agentByKey)
  }
  const agents = flattenTreeAgents([...mainByKey.values()])
  return {
    mainSessions: [...mainByKey.values()],
    agents,
  }
}

export function normalizeCanonicalSessionTree(rows: RawTreeNode[], orphanRows: RawChat[] = []): { mainSessions: SessionInfo[]; agents: SessionInfo[] } {
  const looseAgentRows: RawChat[] = []
  const normalizeAgentChildren = (children: RawChat[], parentChannel: string, parentChatID: string): SessionInfo[] => {
    const result: SessionInfo[] = []
    for (const child of children) {
      const childAgents = normalizeAgentChildren(child.children || [], child.channel || 'agent', child.chat_id)
      const agent = toSessionInfo({
        ...child,
        type: 'agent',
        channel: 'agent',
        parent_chat_id: child.parent_chat_id || parentChatID,
        parent_channel: child.parent_channel || parentChannel,
      }, 'agent', childAgents)
      result.push(agent)
    }
    return result
  }
  const mainSessions: SessionInfo[] = []
  for (const node of rows) {
    if (isRawAgentRow(node)) {
      looseAgentRows.push(node)
      continue
    }
    const parentChannel = node.channel || DEFAULT_CHANNEL
    const main = toSessionInfo({
      ...node,
      type: 'main',
      channel: parentChannel,
      parent_chat_id: undefined,
      parent_channel: undefined,
      fork_parent_chat_id: node.fork_parent_chat_id ?? node.parent_chat_id,
      fork_parent_channel: node.fork_parent_channel ?? node.parent_channel,
    }, parentChannel, normalizeAgentChildren(node.children || [], parentChannel, node.chat_id))
    mainSessions.push(main)
  }
  const supplementRows = mergeRawSubAgentRows(looseAgentRows, orphanRows)
  if (supplementRows.length === 0) return { mainSessions, agents: flattenTreeAgents(mainSessions) }

  const mainByKey = new Map<string, SessionInfo>()
  const mainFallback = new Map<string, SessionInfo | null>()
  const agentByKey = new Map<string, SessionInfo>()
  for (const session of mainSessions) {
    indexMainSession(mainByKey, mainFallback, session)
    for (const agent of flattenTreeAgents([session])) indexAgent(agentByKey, agent)
  }
  for (const row of supplementRows) {
    const agent = toSessionInfo({ ...row, type: 'agent', channel: row.channel || 'agent' }, 'agent')
    attachOrphanAgent(agent, mainByKey, mainFallback, agentByKey)
  }
  const merged = [...mainByKey.values()]
  return { mainSessions: merged, agents: flattenTreeAgents(merged) }
}

function isLineageForkRow(row: RawChat): boolean {
  return Boolean(
    row.fork_kind ||
    (row.fork_upto_history_id && row.fork_upto_history_id > 0) ||
    (row.lineage_depth && row.lineage_depth > 0),
  )
}

function stripAgentPrefix(id: string): string {
  let out = id.trim()
  for (let i = 0; i < 3 && out.startsWith('agent:'); i++) {
    const next = out.slice('agent:'.length)
    if (!next) break
    out = next
  }
  return out
}

function isRawAgentRow(row: RawChat, channel = row.channel, parsed = parseAgentChatID(row.full_key || row.chat_id)): boolean {
  const ch = channel || row.channel || DEFAULT_CHANNEL
  if (row.type === 'agent' || row.type === 'subagent' || ch === 'agent' || !!parsed || !!row.role || !!row.instance) {
    return true
  }
  if (ch === 'web' && isWebSubAgentChatID(row.chat_id || '')) return true
  if (isLineageForkRow(row)) return false
  return !!row.parent_chat_id
}

function attachOrphanAgent(
  agent: SessionInfo,
  mainByKey: Map<string, SessionInfo>,
  mainFallback: Map<string, SessionInfo | null>,
  agentByKey: Map<string, SessionInfo>,
): void {
  if (!agent.parentChannel || !agent.parentChatID) return
  if (findAgent(agentByKey, agent)) return

  // Normalize legacy polluted web parent ("web", "web-4/court.shoufu:main")
  // into its real agent parent ("agent", "web:web-4/court.shoufu:main").
  let parentChannel = agent.parentChannel
  let parentChatID = agent.parentChatID
  if (parentChannel === 'web' && isWebSubAgentChatID(parentChatID)) {
    parentChannel = 'agent'
    parentChatID = `web:${parentChatID}`
    agent.parentChannel = parentChannel
    agent.parentChatID = parentChatID
  }

  const parentAgent =
    agentByKey.get(sessionKey({ channel: parentChannel, chatID: parentChatID })) ??
    (parentChannel === 'agent'
      ? agentByKey.get(sessionKey({ channel: 'agent', chatID: stripAgentPrefix(parentChatID) }))
      : undefined)
  if (parentAgent) {
    parentAgent.children = appendUniqueChild(parentAgent.children, agent)
    indexAgent(agentByKey, agent)
    return
  }

  const isChildAgentTarget = parentChannel === 'agent' && !!parseAgentChatID(parentChatID)
  let parent = isChildAgentTarget
    ? undefined
    : lookupMainSession(mainByKey, mainFallback, parentChannel, parentChatID)
  if (!parent && parentChannel === 'agent') {
    parent = synthesizeMissingAgentParent(stripAgentPrefix(parentChatID), agent.lastActive)
    if (parent) {
      attachOrphanAgent(parent, mainByKey, mainFallback, agentByKey)
      parent = findAgent(agentByKey, parent)
    }
  }
  if (!parent && canSynthesizeParent(parentChannel, parentChatID)) {
    parent = syntheticParentSession(parentChannel, parentChatID, agent.lastActive)
    indexMainSession(mainByKey, mainFallback, parent)
  }
  if (!parent) return
  parent.children = appendUniqueChild(parent.children, agent)
  indexAgent(agentByKey, agent)
}

function indexMainSession(
  exact: Map<string, SessionInfo>,
  fallback: Map<string, SessionInfo | null>,
  session: SessionInfo,
): void {
  exact.set(sessionKey(session), session)
  for (const key of mainFallbackKeys(session.channel, session.chatID)) {
    const existing = fallback.get(key)
    fallback.set(key, existing && existing !== session ? null : session)
  }
}

function lookupMainSession(
  exact: Map<string, SessionInfo>,
  fallback: Map<string, SessionInfo | null>,
  channel: string,
  chatID: string,
): SessionInfo | undefined {
  const direct = exact.get(sessionKey({ channel, chatID }))
  if (direct) return direct
  const qualified = splitQualifiedSessionKey(chatID)
  if (qualified) {
    const found = exact.get(sessionKey(qualified))
    if (found) return found
    channel = qualified.channel
    chatID = qualified.chatID
  }
  for (const key of mainFallbackKeys(channel, chatID)) {
    const found = fallback.get(key)
    if (found) return found
  }
  return undefined
}

function mainFallbackKeys(channel: string, chatID: string): string[] {
  if ((channel || DEFAULT_CHANNEL) !== 'cli') return []
  const name = cliSessionNameFromChatID(chatID)
  if (!name || name === 'default') return []
  return [sessionKey({ channel: 'cli', chatID: name })]
}

function cliSessionNameFromChatID(chatID: string): string {
  const idx = chatID.lastIndexOf(':')
  if (idx <= 0 || idx === chatID.length - 1) return chatID
  return chatID.slice(idx + 1)
}

function splitQualifiedSessionKey(value: string): SessionSelector | null {
  const idx = value.indexOf(':')
  if (idx <= 0 || idx === value.length - 1) return null
  const channel = value.slice(0, idx)
  if (!/^[A-Za-z0-9_-]+$/.test(channel)) return null
  return { channel, chatID: value.slice(idx + 1) }
}

function indexAgent(index: Map<string, SessionInfo>, agent: SessionInfo): void {
  for (const key of agentIndexKeys(agent)) index.set(key, agent)
  for (const child of agent.children || []) indexAgent(index, child)
}

function findAgent(index: Map<string, SessionInfo>, agent: SessionInfo): SessionInfo | undefined {
  for (const key of agentIndexKeys(agent)) {
    const existing = index.get(key)
    if (existing) return existing
  }
  return undefined
}

function agentIndexKeys(agent: SessionInfo): string[] {
  const keys = new Set<string>()
  keys.add(sessionKey(agent))
  for (const id of [agent.chatID, agent.fullKey, agent.agentChatID]) {
    if (!id) continue
    keys.add(sessionKey({ channel: 'agent', chatID: id }))
    const canon = stripAgentPrefix(id)
    if (canon && canon !== id) {
      keys.add(sessionKey({ channel: 'agent', chatID: canon }))
    }
  }
  return [...keys]
}

function appendUniqueChild(children: SessionInfo[] | undefined, child: SessionInfo): SessionInfo[] {
  const next = children ? [...children] : []
  if (!next.some((existing) => sessionKey(existing) === sessionKey(child))) next.push(child)
  return next
}

function syntheticParentSession(channel: string, chatID: string, lastActive: string): SessionInfo {
  return {
    chatID,
    channel,
    label: sessionDisplayLabel('default', chatID, channel),
    lastActive,
    preview: '',
    status: 'idle',
    isCurrent: false,
    type: 'main',
    synthetic: true,
    children: [],
  }
}

function canSynthesizeParent(channel: string, chatID: string): boolean {
  if (!channel || !chatID) return false
  if (channel === 'web') return !isWebSubAgentChatID(chatID)
  return channel === 'cli' && looksLikeCLIChatID(chatID)
}

function looksLikeCLIChatID(chatID: string): boolean {
  const { workDir, name } = parseCLIChatID(chatID)
  return looksLikeWorkDir(workDir) || (!!name && name !== 'default')
}

function looksLikeWorkDir(path: string): boolean {
  return path.startsWith('/') || /^[A-Za-z]:[\\/]/.test(path) || path.startsWith('~')
}

function synthesizeMissingAgentParent(fullKey: string, lastActive: string): SessionInfo | undefined {
  const parsed = parseAgentChatID(fullKey)
  if (!parsed) return undefined
  return {
    chatID: fullKey,
    channel: 'agent',
    label: subAgentLabel('default', parsed.role, parsed.instance, fullKey),
    lastActive,
    preview: '',
    status: 'idle',
    isCurrent: false,
    type: 'agent',
    fullKey,
    role: parsed.role,
    instance: parsed.instance,
    parentChannel: parsed.parentChannel,
    parentChatID: parsed.parentChatID,
    historical: true,
    agentChatID: fullKey,
    synthetic: true,
    children: [],
  }
}

function flattenTreeAgents(sessions: SessionInfo[]): SessionInfo[] {
  const result: SessionInfo[] = []
  const seen = new Set<string>()
  const visit = (nodes: SessionInfo[] | undefined) => {
    for (const node of nodes || []) {
      const key = sessionKey(node)
      if (!seen.has(key)) {
        seen.add(key)
        result.push(node)
      }
      visit(node.children)
    }
  }
  for (const session of sessions) visit(session.children)
  return result
}

function cloneSessionTree(session: SessionInfo): SessionInfo {
  return {
    ...session,
    children: session.children?.map(cloneSessionTree),
  }
}

function mergeTransientSubAgents(
  sessions: SessionInfo[],
  transients: Map<string, TransientSubAgent>,
  now = Date.now(),
  pruneWhenPresent = true,
): { mainSessions: SessionInfo[]; agents: SessionInfo[] } {
  const mainByKey = new Map<string, SessionInfo>()
  const mainFallback = new Map<string, SessionInfo | null>()
  const agentByKey = new Map<string, SessionInfo>()
  for (const session of sessions.map(cloneSessionTree)) {
    indexMainSession(mainByKey, mainFallback, session)
    for (const agent of flattenTreeAgents([session])) indexAgent(agentByKey, agent)
  }

  for (const [key, entry] of transients) {
    if (now - entry.updatedAt > TRANSIENT_SUBAGENT_TTL_MS) {
      transients.delete(key)
      continue
    }
    if (findAgent(agentByKey, entry.session)) {
      if (!pruneWhenPresent) continue
      transients.delete(key)
      continue
    }
    attachOrphanAgent(cloneSessionTree(entry.session), mainByKey, mainFallback, agentByKey)
  }

  const mainSessions = [...mainByKey.values()]
  return { mainSessions, agents: flattenTreeAgents(mainSessions) }
}

function mergeRawSubAgentRows(base: RawChat[], extra: RawChat[]): RawChat[] {
  if (extra.length === 0) return base
  const result = [...base]
  const seen = new Set<string>()
  const keyFor = (row: RawChat) => `${row.channel || 'agent'}:${row.full_key || row.chat_id}`
  for (const row of result) seen.add(keyFor(row))
  for (const row of extra) {
    const key = keyFor(row)
    if (seen.has(key)) continue
    seen.add(key)
    result.push(row)
  }
  return result
}

function subAgentFromEvent(ev: SessionEvent, running: boolean, now = new Date().toISOString()): SessionInfo | null {
  const fullSessionKey = ev.session_key || ev.chat_id || ''
  const parsed = parseAgentChatID(fullSessionKey)
  const role = parsed?.role || ev.role
  if (!role) return null
  const instance = parsed?.instance ?? ev.instance ?? ''
  let parentChannel = parsed?.parentChannel || ev.channel || DEFAULT_CHANNEL
  let parentChatID = parsed?.parentChatID || ev.parent_id || ev.chat_id
  if (ev.parent_id && (ev.parent_id.startsWith('agent:') || !!parseAgentChatID(ev.parent_id))) {
    parentChannel = 'agent'
    parentChatID = stripAgentPrefix(ev.parent_id)
  }
  if (!parentChatID) return null
  const fullKey = parsed && fullSessionKey
    ? fullSessionKey
    : `${parentChannel}:${parentChatID}/${role}${instance ? `:${instance}` : ''}`
  return {
    chatID: fullKey,
    channel: 'agent',
    label: subAgentLabel('default', role, instance, fullKey),
    lastActive: now,
    preview: '',
    status: running ? 'running' : 'idle',
    isCurrent: false,
    type: 'agent',
    fullKey,
    role,
    instance,
    parentChannel,
    parentChatID,
    historical: false,
    agentChatID: fullKey,
    running,
    synthetic: false,
    children: [],
  }
}

function updateSessionTree(
  nodes: SessionInfo[],
  selector: SessionSelector,
  update: (session: SessionInfo) => SessionInfo,
  matches: (session: SessionInfo) => boolean = (session) => sameSession(session, selector),
  matchedUpdate: (session: SessionInfo) => SessionInfo = update,
): SessionInfo[] {
  let changed = false
  const next = nodes.map((node) => {
    let current = matches(node) ? matchedUpdate(node) : node
    if (current !== node) changed = true
    const children = current.children
    if (children?.length) {
      const nextChildren = updateSessionTree(children, selector, update, matches, matchedUpdate)
      if (nextChildren !== children) {
        current = { ...current, children: nextChildren }
        changed = true
      }
    }
    return current
  })
  return changed ? next : nodes
}

function subAgentLifecycleMatcher(
  role: string | undefined,
  instance: string | undefined,
  parentID: string | undefined,
  fullKey?: string,
) {
  const canonFullKey = fullKey ? stripAgentPrefix(fullKey) : ''
  const canonParentID = parentID ? stripAgentPrefix(parentID) : ''
  return (s: SessionInfo) => {
    if (s.channel !== 'agent') return false
    if (fullKey) {
      return (
        s.chatID === fullKey ||
        s.fullKey === fullKey ||
        s.agentChatID === fullKey ||
        stripAgentPrefix(s.chatID) === canonFullKey ||
        (!!s.fullKey && stripAgentPrefix(s.fullKey) === canonFullKey)
      )
    }
    if (role && s.role !== role) return false
    if ((instance ?? '') && (s.instance ?? '') !== instance) return false
    if (
      parentID &&
      s.parentChatID !== parentID &&
      s.parentChatID !== canonParentID &&
      s.chatID !== parentID &&
      s.fullKey !== parentID &&
      s.agentChatID !== parentID
    ) {
      return false
    }
    return true
  }
}

function markSubAgentLifecycle(nodes: SessionInfo[], role: string | undefined, instance: string | undefined, parentID: string | undefined, running: boolean, fullKey?: string): SessionInfo[] {
  const matches = subAgentLifecycleMatcher(role, instance, parentID, fullKey)
  return updateSessionTree(
    nodes,
    { channel: 'agent', chatID: '' },
    (s) => s,
    matches,
    (s) => ({
      ...s,
      running,
      status: running ? 'running' : 'idle',
      lastActive: new Date().toISOString(),
    }),
  )
}

/** Remove SubAgent nodes matching the lifecycle matcher from the tree.
 * subagent_stopped(removed=true) means the backend cascade-deleted the tenant
 * (TTL eviction / unload / spawn-failure cleanup) — the row must not linger as
 * a stale "idle" entry until the next tree refresh. */
function removeSubAgentNodes(nodes: SessionInfo[], matches: (s: SessionInfo) => boolean): SessionInfo[] {
  let changed = false
  const next: SessionInfo[] = []
  for (const node of nodes) {
    if (matches(node)) {
      changed = true
      continue
    }
    const children = node.children
    if (children?.length) {
      const pruned = removeSubAgentNodes(children, matches)
      if (pruned !== children) {
        changed = true
        next.push({ ...node, children: pruned.length ? pruned : undefined })
        continue
      }
    }
    next.push(node)
  }
  return changed ? next : nodes
}

// ⚠️ SESSION-PANEL GLOBAL-STATE BAN (eslint.config.js): per-session code
// (useProgressStream / useChatMessages / components/agent) MUST NOT use
// window.dispatchEvent / addEventListener / removeEventListener — route
// cross-session signals through src/lib/sessionEvents.ts (enforces the
// session identity at the type level). Root cause: useProgressStream
// dispatched IDENTITY-LESS agent-idle events (PhaseDone's inner payload
// carries no chat_id) and useSessionStore's listener fell back to "clear
// the ACTIVE session" — cancelling a background session idled the busy
// session the user was viewing (user report: "cancel 一个 session 导致
// 所有 busy 的 session 状态异常").
function applyPersistedUnreadStatuses(
  nodes: SessionInfo[],
  unread: Set<string>,
  active: SessionSelector | null,
): SessionInfo[] {
  let changed = false
  const next = nodes.map((node) => {
    const children = node.children ? applyPersistedUnreadStatuses(node.children, unread, active) : node.children
    const shouldMark = unread.has(sessionKey(node)) && !sameSession(node, active) && !node.running && node.status === 'idle'
    const updated = shouldMark ? { ...node, status: 'unread' as const } : node
    if (updated !== node || children !== node.children) changed = true
    return children === node.children && updated === node ? node : { ...updated, children }
  })
  return changed ? next : nodes
}

export function useSessionStoreImpl(): SessionStore {
  const ws = useWSConnection()
  // Hold ws in a ref — its methods delegate to a stable MultiSSEManager,
  // so we don't need ws in the effect deps. Including ws would cause
  // handler re-registration on every connection state change.
  const wsRef = useRef(ws)
  wsRef.current = ws
  const [cachedTree] = useState(loadSessionTreeCache)
  const [sessions, setSessions] = useState<SessionInfo[]>(() => cachedTree?.sessions ?? [])
  const [subAgents, setSubAgents] = useState<SessionInfo[]>(() => cachedTree?.subAgents ?? [])
  // 收件箱处置卡片 ⇒ history 过期。递增这个 epoch，会话面板的 reload 依赖到它就重拉。
  const [historyEpoch, setHistoryEpoch] = useState(0)
  const bumpHistoryEpoch = useCallback(() => setHistoryEpoch((v) => v + 1), [])
  const [activeSession, setActiveSession] = useState<SessionSelector | null>(() => {
    const cachedActive = cachedTree?.sessions.find((session) => session.isCurrent && !session.synthetic)
      ?? cachedTree?.sessions.find((session) => !session.synthetic)
    // ⛔ P0（2026-10-18 审查）：嵌入态的会话身份必须与**插件 RPC 同源**（宿主注入的
    //   `window.__xbot_session__`）。旧实现只按**缓存会话树**自动选中 ⇒ `EmbedPanelShell`
    //   的 SSE 订阅与面板 REST 快照落在一个**与宿主不同**的会话上（任务/终端/文件面板显示
    //   别人的数据），而同一页面的插件 RPC 已经是宿主身份 ⇒ 一页两身份。
    //   判定复用纯函数 `resolveSessionIdentity`（与 `usePluginRuntimeHost` 同一真源）。
    return initialActiveSession({
      cached: cachedActive ? { channel: cachedActive.channel, chatID: cachedActive.chatID } : null,
      hostIdentity: readHostIdentity(),
      embedded: isEmbeddedHostPage(),
    })
  })
  const [starredIds, setStarredIds] = useState<string[]>(loadStarred)
  const [category, setCategoryState] = useState<SessionCategory>(loadCategory)
  const [collapsedGroups, setCollapsedGroupsState] = useState<string[]>(loadCollapsedGroups)
  const [unreadIds, setUnreadIds] = useState<string[]>(loadUnread)
  const unreadIdsRef = useRef(unreadIds)
  unreadIdsRef.current = unreadIds
  const [activeChannel, setActiveChannelState] = useState<string | null>(loadActiveChannel)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)
  // Backend pagination: Keyset cursor (POST /api/sessions/list) with offset
  // fallback for older /api/session-tree servers.
  const [hasMore, setHasMore] = useState(false)
  const nextOffsetRef = useRef(0)
  const nextCursorRef = useRef<SessionsListCursor | null>(null)
  const deeperPagesRef = useRef<SessionInfo[]>([])
  const [workDirFilter, setWorkDirFilterState] = useState<string | null>(null)
  const workDirFilterRef = useRef<string | null>(null)
  workDirFilterRef.current = workDirFilter
  const [archivedView, setArchivedViewState] = useState<'exclude' | 'only'>('exclude')
  const archivedViewRef = useRef<'exclude' | 'only'>('exclude')
  archivedViewRef.current = archivedView
  const [archivedCount, setArchivedCount] = useState(0)
  const [projects, setProjects] = useState<SessionProjectStat[]>([])
  // AskUser prompts keyed by "channel:chatID" — a client-side HINT, never the
  // authority (the server broadcast ask_user/ask_user_resolved + the session
  // row's status='waiting_input' are authoritative). Survives session switch so
  // the panel can reappear when switching back.
  const [askUserPrompts, setAskUserPrompts] = useState<Map<string, AskUserPrompt>>(new Map())
  /** When each cached prompt was stored locally (ms). The refresh reconciliation
   * (reconcileAskUserPrompts) uses it as a race guard: a session-tree response
   * that was REQUESTED before a prompt was stored cannot judge that prompt (the
   * server may have answered the request before the prompt was registered). */
  const askUserPromptTsRef = useRef(new Map<string, number>())
  /**
   * key → **已答/已取消**的那个 prompt 的 `requestId`（闪回防线）。
   *
   * ⛔ 用户亲报（2026-10-16）：「ask user **提交或者 cancel 后必须立刻消失**，现在消失了**还会出现一瞬间**，
   *    严重 bug」。根因两层：① `useAskUser.respond/cancel` 旧实现清在 `ws.send().then()` **之后**
   *    ⇒ 往返期间面板仍在；② 该窗口内任何 `ask_user` 重发（服务端收尾期会重播 pending 问题）
   *    或行驱动 hydrate 都会把**同一个** prompt 写回 ⇒ 面板"消失又冒出来一下"。
   *   ⇒ 记下刚答过的 requestId：**同一 prompt 一律不再入库**；模型随后问新问题（新 requestId）
   *     照常弹出（判据是**身份**，⛔ 不是时间窗）。`ask_user_resolved` 到达 = 服务端确认 ⇒ 清抑制。
   */
  const askAnsweredRef = useRef(new Map<string, string>())

  // Re-read starred/category from localStorage when server sync updates values.
  useEffect(() => {
    const handler = () => {
      setStarredIds(loadStarred())
      setCategoryState(loadCategory())
    }
    window.addEventListener(SETTINGS_SYNCED_EVENT, handler)
    return () => window.removeEventListener(SETTINGS_SYNCED_EVENT, handler)
  }, [])

  // Keep the latest session list available to SSE handlers without re-binding.
  const sessionsRef = useRef(sessions)
  sessionsRef.current = sessions
  const activeSessionRef = useRef(activeSession)
  activeSessionRef.current = activeSession
  const refreshSeqRef = useRef(0)
  const loadMoreSeqRef = useRef(0)
  /** In-flight guard for loadMore (see loadMore below): a second trigger while
   * a page request is in flight would reuse the same offset and duplicate the
   * page — the "无限加载 + 重复内容" sidebar bug on mobile. */
  const loadingMoreRef = useRef(false)
  const switchSeqRef = useRef(0)
  const subAgentRefreshTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const intentExpiryTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const refreshRef = useRef<() => Promise<void>>(async () => {})
  const transientSubAgentsRef = useRef(new Map<string, TransientSubAgent>())
  // SSE intents per session key ("channel:chatID"): the LAST session event
  // (busy/idle) with its timestamp. Intents are the ONLY frontend-held overlay
  // and are a bounded 15s race-window hint — NEVER a source of truth: HTTP
  // (session-tree) is the persistent authority, and the unconditional 30s poll
  // guarantees convergence even when every SSE event is missed. A FRESH intent
  // overrides a contradicting HTTP response (the tree RPC lags SSE by up to one
  // round-trip); an expired (or absent) intent means HTTP ALWAYS wins.
  //
  // This replaces the previous busy-only map which had two deadlock modes:
  // (1) a lost idle left busy forever (no HTTP correction — the original
  //     "明明 idle 却显示 busy");
  // (2) — worse — "no busy key + carried idle" suppressed HTTP running FOREVER
  //     (mergeStatus couldn't distinguish "SSE idle just arrived" from "never
  //     saw busy / backend-restart race"), so a session that auto-resumed
  //     after a backend restart showed idle while actually running (user
  //     report: "明明 busy 侧边栏却显示 idle"). The timestamped IDLE intent
  //     closes both: idle is only trusted within the same window, and the
  //     unconditional poll gives HTTP the last word.
  const sseIntentsRef = useRef(new Map<string, { ts: number; busy: boolean }>())

  /** Drop one cached AskUser prompt (state + timestamp bookkeeping). The server
   * is the single authority for "is this prompt still pending" — the local Map
   * is only a hint and MUST be invalidated when the server says so. */
  const dropAskUserPrompt = useCallback((key: string) => {
    askUserPromptTsRef.current.delete(key)
    setAskUserPrompts((prev) => {
      if (!prev.has(key)) return prev
      const next = new Map(prev)
      next.delete(key)
      return next
    })
  }, [])

  /** Reconcile the cached AskUser prompts against a session-tree response.
   *
   * The server row reports status 'waiting_input' ONLY while an AskUser prompt
   * is pending (the turn is paused). A locally cached prompt whose row now
   * reports another status is STALE — it was answered/cancelled in another
   * channel/tab, rewound, or the backend canceled it because the session went
   * busy ("busy ⇒ 不存在 AskUser"). Without this pass the local Map acted as
   * the authority and stale prompts survived reconnects / session switches
   * ("有时候走前端缓存，不该弹的时候弹出").
   *
   * Rows absent from the response (pagination window, deleted session) are NOT
   * judged — only a row that says something authoritative counts, so a prompt
   * for a not-yet-loaded session is never dropped by accident.
   *
   * requestStartedAt guards the opposite race: a response that was REQUESTED
   * before a prompt was stored cannot invalidate it (the server may not have
   * registered the prompt yet when it answered the request). Such a prompt is
   * re-evaluated by the next refresh instead.
   */
  const reconcileAskUserPrompts = useCallback((sessions: SessionInfo[], requestStartedAt: number) => {
    if (askUserPromptTsRef.current.size === 0) return
    const seen = new Set<string>()
    const pending = new Set<string>()
    const visit = (nodes: SessionInfo[]) => {
      for (const node of nodes) {
        const key = sessionKey(node)
        seen.add(key)
        if (node.status === 'waiting_input') pending.add(key)
        visit(node.children || [])
      }
    }
    visit(sessions)
    setAskUserPrompts((prev) => {
      let next: Map<string, AskUserPrompt> | null = null
      for (const key of prev.keys()) {
        if (pending.has(key)) continue
        if (!seen.has(key)) continue
        const ts = askUserPromptTsRef.current.get(key)
        if (ts !== undefined && ts > requestStartedAt) continue
        next = next ?? new Map(prev)
        next.delete(key)
        askUserPromptTsRef.current.delete(key)
      }
      return next ?? prev
    })
  }, [])

  const fetchSessionListPage = useCallback(async (params: {
    cursor: SessionsListCursor | null
    offset: number
    limit: number
  }): Promise<ListSessionTreeResponse> => {
    try {
      return await postAPI<ListSessionTreeResponse>('/api/sessions/list', {
        cursor: params.cursor ?? undefined,
        limit: params.limit,
        work_dir: workDirFilterRef.current || undefined,
        archived: archivedViewRef.current,
      })
    } catch (err) {
      if ((err as { status?: number })?.status === 404) {
        return await postAPI<ListSessionTreeResponse>('/api/session-tree', {
          offset: params.offset,
          limit: params.limit,
        })
      }
      throw err
    }
  }, [])

  const combineCatalogTreeRows = useCallback((data: ListSessionTreeResponse): RawTreeNode[] => {
    const out: RawTreeNode[] = []
    const seen = new Set<string>()
    for (const group of [data.active_live, data.pinned, data.sessions]) {
      for (const row of group || []) {
        const key = `${row.channel || DEFAULT_CHANNEL}:${row.full_key || row.chat_id}`
        if (seen.has(key)) continue
        seen.add(key)
        out.push(row)
      }
    }
    return out
  }, [])

  const refresh = useCallback(async () => {
    const seq = ++refreshSeqRef.current
    const requestStartedAt = Date.now()
    const initialLoad = sessionsRef.current.length === 0
    if (initialLoad) setLoading(true)
    setError(null)
    try {
      // Constant-cost Keyset Page 1 fetch (<2ms on session_catalog). If the user
      // has scrolled deeper pages via loadMore, deeperPagesRef preserves them
      // without growing the refresh limit on every SSE event.
      const data = await fetchSessionListPage({
        cursor: null,
        offset: 0,
        limit: SESSION_TREE_PAGE_SIZE,
      })
      if (seq !== refreshSeqRef.current) return
      if (typeof data.archived_count === 'number') setArchivedCount(data.archived_count)
      if (Array.isArray(data.projects)) {
        setProjects(data.projects.map((p) => ({ workDir: p.work_dir, count: p.count })))
      }
      if (deeperPagesRef.current.length === 0) {
        setHasMore(data.has_more ?? false)
        nextCursorRef.current = data.next_cursor ?? null
        if (typeof data.next_offset === 'number') nextOffsetRef.current = data.next_offset
      }
      const combinedRaw = combineCatalogTreeRows(data)
      const normalized = normalizeCanonicalSessionTree(combinedRaw, data.orphan_subagents || [])
      const page1Merged = mergeTransientSubAgents(normalized.mainSessions, transientSubAgentsRef.current).mainSessions
      const mainSessions = deeperPagesRef.current.length > 0
        ? appendUniqueSessions(page1Merged, deeperPagesRef.current)
        : page1Merged
      reconcileAskUserPrompts(mainSessions, requestStartedAt)
      const { sessions: markedSessions, active } = reconcileActiveSession(mainSessions, activeSessionRef.current)
      const withUnread = applyPersistedUnreadStatuses(markedSessions, new Set(unreadIdsRef.current), active)
      const now = Date.now()
      // Prune expired SSE intents so stale entries never linger.
      for (const [k, intent] of sseIntentsRef.current) {
        if (now - intent.ts > EXECUTING_TRUST_WINDOW_MS) {
          sseIntentsRef.current.delete(k)
        }
      }
      let earliestOverrideExpiryAt: number | null = null
      const cachedSessions = mergeStatus(
        sessionsRef.current,
        withUnread,
        sseIntentsRef.current,
        now,
        (expiresAt) => {
          if (earliestOverrideExpiryAt === null || expiresAt < earliestOverrideExpiryAt) {
            earliestOverrideExpiryAt = expiresAt
          }
        },
      )
      // Whenever a fresh 15s SSE intent overrode a contradicting HTTP status
      // (e.g. a stale/replayed busy intent beating HTTP idle right after SSE
      // reconnect), schedule a single one-shot refresh right after the trust
      // window expires so the sidebar is guaranteed to converge to HTTP truth
      // without needing any periodic background poll.
      if (intentExpiryTimerRef.current) {
        clearTimeout(intentExpiryTimerRef.current)
        intentExpiryTimerRef.current = null
      }
      if (earliestOverrideExpiryAt !== null) {
        const waitMs = Math.max(50, earliestOverrideExpiryAt - now + 100)
        intentExpiryTimerRef.current = setTimeout(() => {
          intentExpiryTimerRef.current = null
          void refreshRef.current()
        }, waitMs)
      }
      sessionsRef.current = cachedSessions
      const cachedAgents = flattenTreeAgents(cachedSessions)
      if (workDirFilterRef.current === null && archivedViewRef.current === 'exclude') {
        saveSessionTreeCache(cachedSessions, cachedAgents)
      }
      setSessions((prev) => (sameSessionList(prev, cachedSessions) ? prev : cachedSessions))
      setSubAgents((prev) => (sameSessionList(prev, cachedAgents) ? prev : cachedAgents))
      const host = isEmbeddedHostPage() ? readHostIdentity() : null
      if (host) {
        const hostSelector: SessionSelector = { channel: host.channel, chatID: host.chatID }
        if (!sameSession(hostSelector, activeSessionRef.current)) setActiveSession(hostSelector)
      } else if (active) setActiveSession(active)
    } catch (e) {
      if (seq !== refreshSeqRef.current) return
      setError(e instanceof Error ? e.message : 'network error')
    } finally {
      if (seq === refreshSeqRef.current && initialLoad) setLoading(false)
    }
  }, [reconcileAskUserPrompts, fetchSessionListPage, combineCatalogTreeRows])
  refreshRef.current = refresh

  const loadMore = useCallback(async () => {
    if (loadingMoreRef.current) return
    loadingMoreRef.current = true
    const seq = ++loadMoreSeqRef.current
    setError(null)
    try {
      const prevCursor = nextCursorRef.current
      const offset = nextOffsetRef.current
      const data = await fetchSessionListPage({
        cursor: prevCursor,
        offset,
        limit: SESSION_TREE_PAGE_SIZE,
      })
      if (seq !== loadMoreSeqRef.current) return

      if (data.next_cursor !== undefined) {
        const nextCursor = data.next_cursor ?? null
        if (
          prevCursor &&
          nextCursor &&
          prevCursor.last_active_ns === nextCursor.last_active_ns &&
          prevCursor.chat_id === nextCursor.chat_id &&
          prevCursor.channel === nextCursor.channel
        ) {
          setHasMore(false)
          return
        }
        nextCursorRef.current = nextCursor
      } else {
        const nextOffset = typeof data.next_offset === 'number' ? data.next_offset : offset
        if (nextOffset <= offset) {
          setHasMore(false)
          return
        }
        nextOffsetRef.current = nextOffset
      }

      setHasMore(data.has_more ?? false)
      const combinedRaw = combineCatalogTreeRows(data)
      const normalized = normalizeCanonicalSessionTree(combinedRaw, data.orphan_subagents || [])
      const { mainSessions } = mergeTransientSubAgents(normalized.mainSessions, transientSubAgentsRef.current)
      const withUnread = applyPersistedUnreadStatuses(mainSessions, new Set(unreadIdsRef.current), activeSessionRef.current)
      deeperPagesRef.current = appendUniqueSessions(deeperPagesRef.current, withUnread)
      const appended = appendUniqueSessions(sessionsRef.current, withUnread)
      const merged = mergeStatus(sessionsRef.current, appended, sseIntentsRef.current, Date.now())
      sessionsRef.current = merged
      const cachedAgents = flattenTreeAgents(merged)
      if (workDirFilterRef.current === null && archivedViewRef.current === 'exclude') {
        saveSessionTreeCache(merged, cachedAgents)
      }
      setSessions((prev) => (sameSessionList(prev, merged) ? prev : merged))
      setSubAgents((prev) => (sameSessionList(prev, cachedAgents) ? prev : cachedAgents))
    } catch (e) {
      if (seq !== loadMoreSeqRef.current) return
      setError(e instanceof Error ? e.message : 'network error')
    } finally {
      loadingMoreRef.current = false
    }
  }, [fetchSessionListPage, combineCatalogTreeRows])

  /* Preserve live status across refresh: a fresh fetch resets every row to
   * 'idle', so carry over the inferred status keyed by chatID.
   *
   * Running status resolution — HTTP is the persistent authority; SSE intents
   * are a bounded 15s race-window overlay, NEVER a source of truth:
   *   1. Fresh intent (busy) + HTTP idle  → running: the busy event beat the
   *      in-flight tree response (chatCancelCh lags SSE by up to one
   *      round-trip).
   *   2. Fresh intent (idle) + HTTP running → idle: the idle event beat the
   *      in-flight response (same lag in reverse). TIME-BOUNDED — the old
   *      unbounded rule ("no busy key + carried idle → idle") suppressed HTTP
   *      running FOREVER after a backend-restart race: the busy event was
   *      consumed before the race, so nothing ever contradicted the stale
   *      carried idle while the session kept running (user report: "明明 busy
   *      侧边栏却显示 idle" for an auto-resumed session).
   *   3. Expired / absent intent → HTTP ALWAYS wins. This is the core fix for
   *      "must be fully synced with the backend": a lost idle (busy intent
   *      goes stale) self-corrects on the next refresh; a backend-restart
   *      resume (no intent at all — the busy event was missed) converges to
   *      HTTP running; a restart race (carried idle + HTTP running) converges
   *      to running instead of deadlocking.
   * The 30s unconditional poll guarantees HTTP gets the last word even when
   * every SSE event is missed.
   */
  function mergeStatus(
    prev: SessionInfo[],
    next: SessionInfo[],
    intents: Map<string, { ts: number; busy: boolean }>,
    now: number,
    onOverride?: (expiresAt: number) => void,
  ): SessionInfo[] {
    if (prev.length === 0) return next
    const statusBy = new Map<string, Pick<SessionInfo, 'status' | 'running'>>()
    const collect = (nodes: SessionInfo[]) => {
      for (const node of nodes) {
        statusBy.set(sessionKey(node), { status: node.status, running: node.running })
        collect(node.children || [])
      }
    }
    const apply = (node: SessionInfo): SessionInfo => {
      const carried = statusBy.get(sessionKey(node))
      const children = node.children?.map(apply)
      if (!carried) return { ...node, children }
      // waiting_input / error / unread are set by SSE events (ask_user, etc.)
      // and must survive refresh — HTTP doesn't know about these states.
      if (carried.status === 'waiting_input') {
        // EXCEPTION (frozen contract: busy ⇒ 不存在 AskUser): the server row
        // explicitly reports 'running' → the session is executing, so a carried
        // waiting_input is STALE and must yield to the server. This is the
        // mirror of F3 (waiting_input must not display running) — without it a
        // stale waiting dot survived every refresh whenever the busy event was
        // missed ("waiting_input 与 busy 互斥" both directions).
        if (node.status === 'running') {
          return { ...node, children }
        }
        return { ...node, status: carried.status, running: false, children }
      }
      if (carried.status === 'error' || carried.status === 'unread') {
        return { ...node, status: carried.status, running: false, children }
      }
      const key = sessionKey(node)
      const intent = intents.get(key)
      const fresh = intent !== undefined && now - intent.ts <= EXECUTING_TRUST_WINDOW_MS
      if (fresh && intent.busy && !node.running) {
        // Case 1: the busy event beat the in-flight tree response (chatCancelCh
        // registers before the busy emit, but the RPC may have been answered
        // before the turn's chatCancelCh registration reached it).
        onOverride?.(intent.ts + EXECUTING_TRUST_WINDOW_MS)
        return { ...node, status: 'running', running: true, children }
      }
      if (fresh && !intent.busy && node.running) {
        // Case 2: the idle event beat the in-flight tree response. Bounded by
        // the window — past it, HTTP wins (the RPC has caught up).
        onOverride?.(intent.ts + EXECUTING_TRUST_WINDOW_MS)
        return { ...node, status: 'idle', running: false, children }
      }
      // Case 3 (no intent / expired / agreeing): HTTP authority. This is the
      // restart-race fix: a session auto-resumed by the backend (busy event
      // missed during the reconnect window) has NO intent — HTTP running shows
      // running regardless of a stale carried idle. The old
      // "busySince===undefined && carried.status==='idle' → idle" rule
      // deadlocked exactly here forever.
      return { ...node, children }
    }
    collect(prev)
    const merged = next.map(apply)
    return sameSessionList(prev, merged) ? prev : merged
  }

  function reconcileActiveSession(
    rows: SessionInfo[],
    current: SessionSelector | null,
  ): { sessions: SessionInfo[]; active: SessionSelector | null } {
    const selectableRows = rows.filter((s) => !s.synthetic)
    const chosen = current && selectableRows.some((s) => sameSession(s, current))
      ? current
      : selectableRows.find((s) => s.isCurrent) ?? selectableRows[0] ?? null
    const active = chosen ? { channel: chosen.channel || DEFAULT_CHANNEL, chatID: chosen.chatID } : null
    return {
      sessions: active
        ? rows.map((s) => ({ ...s, isCurrent: sameSession(s, active) }))
        : rows,
      active,
    }
  }

  const toggleStar = useCallback((id: string) => {
    const colon = id.indexOf(':')
    const channel = colon > 0 ? id.slice(0, colon) : DEFAULT_CHANNEL
    const chatID = colon > 0 ? id.slice(colon + 1) : id
    setStarredIds((prev) => {
      const nextPinned = !prev.includes(id)
      const next = nextPinned ? [...prev, id] : prev.filter((x) => x !== id)
      persistStarred(next)
      setSessions((rows) => {
        const updated = rows.map((s) => (sameSession(s, { channel, chatID }) ? { ...s, pinned: nextPinned } : s))
        sessionsRef.current = updated
        return updated
      })
      void postAPI(`/api/chats/${encodeURIComponent(chatID)}/pin`, { channel, pinned: nextPinned }).catch(() => {})
      return next
    })
  }, [])

  const setWorkDirFilter = useCallback((dir: string | null) => {
    const normalized = dir && dir.trim() ? dir.trim() : null
    if (workDirFilterRef.current === normalized) return
    workDirFilterRef.current = normalized
    setWorkDirFilterState(normalized)
    deeperPagesRef.current = []
    nextCursorRef.current = null
    nextOffsetRef.current = 0
    void refresh()
  }, [refresh])

  const setArchivedView = useCallback((view: 'exclude' | 'only') => {
    if (archivedViewRef.current === view) return
    archivedViewRef.current = view
    setArchivedViewState(view)
    deeperPagesRef.current = []
    nextCursorRef.current = null
    nextOffsetRef.current = 0
    void refresh()
  }, [refresh])

  const setCategory = useCallback((c: SessionCategory) => {
    persistCategory(c)
    setCategoryState(c)
  }, [])

  const toggleGroupCollapsed = useCallback((key: string) => {
    setCollapsedGroupsState((prev) => {
      const next = prev.includes(key) ? prev.filter((k) => k !== key) : [...prev, key]
      persistCollapsedGroups(next)
      return next
    })
  }, [])

  const setGroupsCollapsed = useCallback((keys: string[], collapsed: boolean) => {
    if (keys.length === 0) return
    setCollapsedGroupsState((prev) => {
      const next = new Set(prev)
      for (const key of keys) {
        if (collapsed) next.add(key)
        else next.delete(key)
      }
      const list = [...next]
      persistCollapsedGroups(list)
      return list
    })
  }, [])

  const collapsedGroupSet = useMemo(() => new Set(collapsedGroups), [collapsedGroups])

  const setActiveChannel = useCallback((channel: string | null) => {
    persistActiveChannel(channel)
    setActiveChannelState(channel)
  }, [])

  const markRead = useCallback((key: string) => {
    setUnreadIds((prev) => {
      if (!prev.includes(key)) return prev
      const next = prev.filter((x) => x !== key)
      persistUnread(next)
      return next
    })
  }, [])

  const addUnread = useCallback((key: string) => {
    setUnreadIds((prev) => {
      if (prev.includes(key)) return prev
      const next = [...prev, key]
      persistUnread(next)
      return next
    })
  }, [])

  const setStatus = useCallback((selector: SessionSelector, status: SessionStatus) => {
    const running = status === 'running' || status === 'pending'
    setSessions((prev) => {
      const next = updateSessionTree(prev, selector, (s) => ({ ...s, status, running }))
      // Keep sessionsRef in sync so mergeStatus in refresh() sees the latest
      // SSE-driven status (e.g. 'idle') instead of a stale 'running'.
      sessionsRef.current = next
      return next
    })
  }, [])

  const applySubAgentLifecycle = useCallback((ev: SessionEvent, running: boolean) => {
    if (!ev.role && !parseAgentChatID(ev.chat_id || '')) return
    const created = subAgentFromEvent(ev, running)
    const createdKey = created ? sessionKey(created) : ''
    if (created) {
      if (running) {
        transientSubAgentsRef.current.set(createdKey, { session: created, updatedAt: Date.now() })
        // Record the busy INTENT so mergeStatus trusts the SSE-driven running
        // only for EXECUTING_TRUST_WINDOW_MS — a missed subagent_stopped (route
        // gap / ring eviction) previously left the row running forever with no
        // HTTP correction path ("subagent 被卸载了却还显示"). HTTP
        // (IsProcessingByChannel reads interactiveSubAgents running state for
        // agent sessions — accurate) wins after the window.
        sseIntentsRef.current.set(createdKey, { ts: Date.now(), busy: true })
      } else if (ev.removed) {
        // Destroyed (TTL eviction / unload / spawn-failure cleanup): the DB
        // tenant is cascade-deleted — drop the transient row immediately
        // instead of parking it idle for the transient TTL (10min), which
        // resurrected destroyed rows on every mergeTransientSubAgents pass.
        transientSubAgentsRef.current.delete(createdKey)
        sseIntentsRef.current.delete(createdKey)
      } else {
        // Don't delete from transient map immediately — the backend may not
        // have persisted the agent tenant yet. Let mergeTransientSubAgents'
        // TTL (10min) handle cleanup. The refresh() after 500ms will pick up
        // the persisted row from the DB, and markSubAgentLifecycle will set
        // it to idle. This prevents the subagent from disappearing between
        // subagent_stopped and DB persistence.
        transientSubAgentsRef.current.set(createdKey, { session: { ...created, running: false, status: 'idle' }, updatedAt: Date.now() })
        sseIntentsRef.current.set(createdKey, { ts: Date.now(), busy: false })
      }
    }
    const merged = mergeTransientSubAgents(sessionsRef.current, transientSubAgentsRef.current, Date.now(), false)
    let mainSessions: SessionInfo[]
    if (!running && ev.removed) {
      // Destroyed: remove the node from the tree outright — the backend
      // cascade-deleted the tenant, so the row must not linger as idle until
      // the next tree refresh.
      mainSessions = removeSubAgentNodes(
        merged.mainSessions,
        subAgentLifecycleMatcher(ev.role, ev.instance, ev.parent_id || ev.chat_id, ev.session_key),
      )
    } else {
      mainSessions = running
        ? markSubAgentLifecycle(merged.mainSessions, ev.role, ev.instance, ev.parent_id || ev.chat_id, true, ev.session_key)
        : markSubAgentLifecycle(merged.mainSessions, ev.role, ev.instance, ev.parent_id || ev.chat_id, false, ev.session_key)
    }
    const agents = flattenTreeAgents(mainSessions)
    sessionsRef.current = mainSessions
    setSessions((prev) => (sameSessionList(prev, mainSessions) ? prev : mainSessions))
    setSubAgents((prev) => (sameSessionList(prev, agents) ? prev : agents))
  }, [])

  const switchSession = useCallback(
    async (id: string, ch: string): Promise<void> => {
      const switchSeq = ++switchSeqRef.current
      const useChannel = ch || DEFAULT_CHANNEL
      // Clear the OLD session's caches so the new session loads fresh from the
      // server (like a page refresh). Without this, stale progress snapshots
      // and message caches from the previous session cause "iteration disappears"
      // on 50% of busy-session switches.
      if (activeSessionRef.current) {
        const oldCacheKey = sessionCacheKey(activeSessionRef.current.channel, activeSessionRef.current.chatID)
        clearSessionCaches(oldCacheKey)
      }
      try {
        await postAPI<SwitchChatResponse>(
          `/api/chats/${encodeURIComponent(id)}/switch`,
          { channel: useChannel },
        )
      } catch {
        return
      }
      if (switchSeq !== switchSeqRef.current) return
      const selector = { channel: useChannel, chatID: id }
      activeSessionRef.current = selector
      setActiveSession(selector)
      markRead(sessionKey(selector))
      const nextSessions = markCurrentSession(sessionsRef.current, selector)
      sessionsRef.current = nextSessions
      saveSessionTreeCache(nextSessions, flattenTreeAgents(nextSessions))
      setSessions(nextSessions)
      // Intents are per-session keyed and 15s-bounded (self-expiring) — no clear
      // needed on switch. The old unbounded-Set clear guarded against stale busy
      // keys; with the intent window, HTTP wins past 15s and refresh() below
      // re-syncs from the server anyway. Clearing here would re-introduce the
      // switch race (clear + HTTP refresh caught before a re-registered
      // chatCancelCh → idle for a busy session).
      // No snapshot cache — todos are restored authoritatively by the session's
      // active_progress via reload. A cached snapshot can be stale (user report:
      // "全是缓存的错误").
      // Immediately query the server for the latest session status — the
      // local sessions list may be stale (e.g. a previous busy/idle event
      // failed to arrive). This ensures the sidebar and AgentPanel show the
      // correct running state right after switching.
      void refresh()
    },
    [markRead, refresh],
  )

  const createSession = useCallback(
    async (label?: string, workPath?: string, model?: string, subscriptionId?: string): Promise<string | null> => {
      let chatID: string
      let appliedWorkDir: string | undefined
      try {
        // Default the new session's model to the current active session's model —
        // new sessions inherit the (subscription, model) pair the user is currently
        // using. Model-subscription integration: the pair travels together; an
        // explicit model param (with its subscriptionId) wins; when neither is
        // available the backend falls back to the Balance tier model.
        let effectiveModel = model ?? ''
        let effectiveSubID = subscriptionId ?? ''
        if (!effectiveModel && activeSessionRef.current) {
          const cur = activeSessionRef.current
          try {
            const ctx = await getContextUsage(wsRef.current, cur.channel, cur.chatID)
            if (ctx.model) {
              effectiveModel = ctx.model
              effectiveSubID = ctx.subscription_id ?? ''
            }
          } catch {
            // Non-fatal — the backend falls back to the Balance tier model.
          }
        }
        const data = await postAPI<CreateChatResponse>('/api/chats/create', { label: label ?? '', model: effectiveModel, subscription_id: effectiveSubID })
        if (!data.chat_id) return null
        chatID = data.chat_id
      } catch {
        return null
      }
      if (workPath) {
        try {
          await setCwd({ channel: DEFAULT_CHANNEL, chatID }, workPath)
          rememberRecentWorkDir(workPath)
          appliedWorkDir = workPath
        } catch (e) {
          // Non-fatal: session was created, but CWD is the default.
          // Toast so the user knows their workPath didn't take effect.
          const msg = e instanceof Error ? e.message : 'unknown error'
          toast.error(`工作目录设置失败: ${msg}`)
        }
      }
      // Optimistic insert so the new session appears immediately; refresh reconciles.
      setSessions((prev) => [
        {
          chatID,
          channel: DEFAULT_CHANNEL,
          label: label || chatID,
          lastActive: new Date().toISOString(),
          preview: '',
          status: 'idle',
          isCurrent: true,
          workDir: appliedWorkDir,
        },
        ...prev.map((s) => ({ ...s, isCurrent: false })),
      ])
      // Full switch (same path as the user clicking the new session in the
      // sidebar): backend /switch + old-cache clear + activeSession + markCurrent
      // + refresh. A bare setActiveSession here was the "new session doesn't
      // auto-switch" bug — the backend stayed on the old session (no SSE
      // retarget) and the sidebar current marker never reconciled, so the next
      // refresh() pulled the old current back. Same fix as forkSession.
      await switchSession(chatID, DEFAULT_CHANNEL)
      return chatID
    },
    [switchSession],
  )


  /**
   * Fork a session: copy its conversation context into a NEW session, then
   * FULLY switch to it (switchSession path — backend /switch, cache clear,
   * markCurrent — NOT a bare setActiveSession, which left the backend on the
   * old session and the desktop tab unswitched, user-visible as "fork doesn't
   * auto-switch"). The label comes from the Fork dialog (user confirms the
   * name BEFORE creating — no silent auto-fork).
   */
  const forkSession = useCallback(
    async (
      sourceChatID: string,
      sourceChannel: string = DEFAULT_CHANNEL,
      label?: string,
      uptoHistoryID?: number,
    ): Promise<string | null> => {
      try {
        const data = await postAPI<{ chat_id: string }>('/api/chats/fork', {
          source_channel: sourceChannel,
          source_chat_id: sourceChatID,
          label: label ?? '',
          ...(uptoHistoryID && uptoHistoryID > 0 ? { upto_history_id: uptoHistoryID } : {}),
        })
        if (!data.chat_id) return null
        const chatID = data.chat_id
        notifyLineageChanged()
        // Optimistic insert so the new session appears immediately in the
        // tree; the switchSession below reconciles isCurrent via markCurrent
        // and refresh() brings the real label/preview from the server.
        setSessions((prev) => [
          {
            chatID,
            channel: DEFAULT_CHANNEL,
            label: label || `${chatID.slice(0, 12)}…`,
            lastActive: new Date().toISOString(),
            preview: '',
            status: 'idle',
            isCurrent: true,
          },
          ...prev.map((s) => ({ ...s, isCurrent: false })),
        ])
        // Full switch (same path as the user clicking the new session):
        // backend /switch + old-cache clear + activeSession + markCurrent +
        // refresh. A bare setActiveSession here was the "fork doesn't
        // auto-switch" bug — the backend stayed on the old session (no SSE
        // retarget) and the sidebar current marker never reconciled.
        await switchSession(chatID, DEFAULT_CHANNEL)
        return chatID
      } catch {
        return null
      }
    },
    [switchSession],
  )

  /**
   * Lightweight session activation for the tab-based desktop flow.
   *
   * Unlike `switchSession`, this does NOT clear session caches — each agent
   * tab keeps its own SSE/webCache state, so switching tabs should not wipe
   * another tab's progress cursor. Used when a dockview tab becomes active
   * (onDidActivePanelChange) to update the sidebar highlight + backend tracking.
   */
  const activateSession = useCallback(
    (id: string, ch: string): void => {
      const useChannel = ch || DEFAULT_CHANNEL
      const selector = { channel: useChannel, chatID: id }
      activeSessionRef.current = selector
      setActiveSession(selector)
      markRead(sessionKey(selector))
      const nextSessions = markCurrentSession(sessionsRef.current, selector)
      sessionsRef.current = nextSessions
      saveSessionTreeCache(nextSessions, flattenTreeAgents(nextSessions))
      setSessions(nextSessions)
      // Fire-and-forget backend switch (updates last_active_at).
      void postAPI(`/api/chats/${encodeURIComponent(id)}/switch`, { channel: useChannel }).catch(() => {})
      // Refresh session list to get fresh running status — without this, the
      // sessions array may carry stale `running` from localStorage, causing idle
      // sessions to show as busy after page refresh (activateSession is called
      // by onDidActivePanelChange during layout restoration, before the initial
      // refresh() has completed).
      void refresh()
    },
    [markRead, refresh],
  )

  const renameSession = useCallback(async (id: string, channel: string, label: string): Promise<boolean> => {
    try {
      await postAPI(`/api/chats/${encodeURIComponent(id)}/rename`, { channel, label })
    } catch {
      return false
    }
    deeperPagesRef.current = deeperPagesRef.current.map((s) => (sameSession(s, { channel, chatID: id }) ? { ...s, label } : s))
    setSessions((prev) => prev.map((s) => (sameSession(s, { channel, chatID: id }) ? { ...s, label } : s)))
    void refresh()
    return true
  }, [refresh])

  const reorderSessions = useCallback(async (channel: string, orderedIDs: string[]): Promise<boolean> => {
    const orders: Record<string, number> = {}
    orderedIDs.forEach((id, i) => { orders[id] = i + 1 })
    try {
      await postAPI('/api/chats/reorder', { channel, orders })
    } catch {
      return false
    }
    // Optimistically update sortOrder in local state.
    setSessions((prev) => prev.map((s) => {
      const idx = orderedIDs.indexOf(s.chatID)
      return idx >= 0 ? { ...s, sortOrder: idx + 1 } : s
    }))
    return true
  }, [])

  const deleteSession = useCallback(
    async (id: string, channel: string): Promise<boolean> => {
      try {
        await postAPI(`/api/chats/${encodeURIComponent(id)}/delete`, { channel })
      } catch {
        return false
      }
      const selector = { channel, chatID: id }
      clearSessionCaches(sessionCacheKey(channel, id))
      const deleted = sessionsRef.current.find((s) => sameSession(s, selector))
      deeperPagesRef.current = deeperPagesRef.current.filter((s) => !sameSession(s, selector))
      setSessions((prev) => prev.filter((s) => !sameSession(s, selector)))
      markRead(sessionKey(selector))
      setStarredIds((prev) => {
        const key = deleted ? sessionKey(deleted) : id
        if (!prev.includes(key)) return prev
        const next = prev.filter((x) => x !== key)
        persistStarred(next)
        return next
      })
      if (sameSession(activeSession, selector)) {
        setActiveSession(null)
      }
      void refresh()
      return true
    },
    [activeSession, refresh, markRead],
  )

  const archiveSession = useCallback(
    async (id: string, channel: string, archived = true): Promise<boolean> => {
      const useChannel = channel || DEFAULT_CHANNEL
      try {
        await postAPI(`/api/chats/${encodeURIComponent(id)}/archive`, {
          channel: useChannel,
          archived,
        })
      } catch {
        return false
      }
      const selector = { channel: useChannel, chatID: id }
      const removeFromCurrentView =
        (archived && archivedViewRef.current === 'exclude') ||
        (!archived && archivedViewRef.current === 'only')
      if (removeFromCurrentView) {
        deeperPagesRef.current = deeperPagesRef.current.filter((s) => !sameSession(s, selector))
        sessionsRef.current = sessionsRef.current.filter((s) => !sameSession(s, selector))
        setSessions((prev) => prev.filter((s) => !sameSession(s, selector)))
      }
      setArchivedCount((c) => Math.max(0, c + (archived ? 1 : -1)))
      void refresh()
      return true
    },
    [refresh],
  )

  const batchArchiveIdleSessions = useCallback(
    async (idleDays = 30): Promise<number> => {
      try {
        const res = await postAPI<{ archived_count?: number; updated?: number }>('/api/sessions/archive-batch', {
          idle_days: idleDays,
        })
        deeperPagesRef.current = []
        nextCursorRef.current = null
        nextOffsetRef.current = 0
        await refresh()
        if (typeof res?.archived_count === 'number') return res.archived_count
        return typeof res?.updated === 'number' ? res.updated : 0
      } catch {
        return 0
      }
    },
    [refresh],
  )

  /* ── SSE-driven status inference ── */

  // session events: busy → running, idle → idle, deleted → remove, renamed → label
  useEffect(() => {
    return wsRef.current.onSession((ev) => {
      const chatID = ev.chat_id
      if (!chatID) return
      const selector = { channel: ev.channel || DEFAULT_CHANNEL, chatID }
      // SubAgent session events only trigger a refresh of the Web-only
      // canonical tree. Web creates a transient child row first so short-lived
      // one-shot agents do not disappear before the backend tree refresh lands.
      if (ev.action === 'subagent_started' || ev.action === 'subagent_stopped') {
        applySubAgentLifecycle(ev, ev.action === 'subagent_started')
        if (subAgentRefreshTimerRef.current) clearTimeout(subAgentRefreshTimerRef.current)
        subAgentRefreshTimerRef.current = setTimeout(() => {
          subAgentRefreshTimerRef.current = null
          void refresh()
        }, 500)
        return
      }
      switch (ev.action) {
        case 'busy':
          sseIntentsRef.current.set(sessionKey(selector), { ts: Date.now(), busy: true })
          setStatus(selector, 'running')
          // busy ⇒ 不存在 AskUser (server contract): when a session enters busy
          // the backend cancels any residual prompt and broadcasts
          // ask_user_resolved{reason:"cancelled"}. Dropping the local prompt on
          // the busy event as well closes the window where a stale panel would
          // still render if that broadcast was missed ("不该弹的时候弹出").
          dropAskUserPrompt(sessionKey(selector))
          break
        case 'idle': {
          const key = sessionKey(selector)
          const wasExecuting = sseIntentsRef.current.get(key)?.busy === true
          // Record the idle INTENT (not a delete): the 15s window lets it beat a
          // lagging HTTP running response (chatCancelCh deregistration races the
          // tree RPC), and — critically — an idle timestamp (vs the old "no key
          // + carried idle" rule) can never suppress HTTP running FOREVER: a
          // backend-restart resume race leaves NO intent at all, and HTTP wins.
          sseIntentsRef.current.set(key, { ts: Date.now(), busy: false })
          if (wasExecuting && !sameSession(activeSessionRef.current, selector)) {
            setStatus(selector, 'unread')
            addUnread(key)
          } else {
            setStatus(selector, 'idle')
          }
          // Don't call refresh() here — it causes a race where the HTTP
          // response (which may be stale) overwrites the SSE-driven status.
          // TUI doesn't refresh on idle either; the sidebar state is
          // driven entirely by SSE events. refresh() runs on initial load
          // and session switch, which is sufficient for sync.
          break
        }
        case 'deleted':
          sseIntentsRef.current.delete(sessionKey(selector))
          // A deleted session can never have a pending prompt — drop the hint.
          dropAskUserPrompt(sessionKey(selector))
          markRead(sessionKey(selector))
          setSessions((prev) => prev.filter((s) => !sameSession(s, selector)))
          break
        case 'renamed':
          if (ev.label)
            setSessions((prev) =>
              prev.map((s) => (sameSession(s, selector) ? { ...s, label: ev.label! } : s)),
            )
          break
        case 'created':
          void refresh()
          break
        default:
          break
      }
    })
  }, [setStatus, applySubAgentLifecycle, addUnread, markRead, dropAskUserPrompt, refresh])

  // PhaseDone arrives via SSE faster than session(idle) (which fires after
  // Run() fully exits). Listen for it to clear running state immediately.
  // The event carries chatID+channel so it can clear the correct session
  // even when the user has already switched to a different one.
  // IDENTITY IS MANDATORY: an agent-idle WITHOUT chatID is dropped — the old
  // "clear the active session" fallback was the cross-session pollution that
  // made cancelling session A idle busy session B (a background session's
  // PhaseDone payload carries no chat_id, the identity-less dispatch hit the
  // fallback, and the active session got a fresh idle intent that beat HTTP
  // running for 15s — "cancel one session breaks ALL busy sessions").
  // Per-session panels dispatch via sessionEvents.ts, which enforces the
  // identity; dispatchAgentIdle logs+drops empty chatIDs.
  useEffect(() => {
    const handler = (e: Event) => {
      const detail = (e as CustomEvent).detail as { chatID?: string; channel?: string } | undefined
      if (!detail?.chatID) return
      const selector = { channel: detail.channel || DEFAULT_CHANNEL, chatID: detail.chatID }
      sseIntentsRef.current.set(sessionKey(selector), { ts: Date.now(), busy: false })
      setStatus(selector, 'idle')
    }
    window.addEventListener('agent-idle', handler)
    return () => window.removeEventListener('agent-idle', handler)
  }, [setStatus])

  // ── Sidebar state reconciliation ──────────────────────────────────────────
  // sessions-resync is dispatched by the SSE layer when events were PROVABLY
  // lost (reconnect, resync_required ring eviction, active-progress recovery
  // gap). Do NOT clear the intents here — a busy event replayed by catch-up
  // just re-armed the 15s window, and clearing it would re-introduce the
  // backend-restart race (clear + HTTP refresh answered before the resumed
  // turn registered chatCancelCh → idle; the one-shot busy event was already
  // consumed → idle forever). The 15s window self-heals stale intents and the
  // unconditional 30s poll converges to HTTP regardless.
  useEffect(() => {
    let timer: ReturnType<typeof setTimeout> | null = null
    const handler = () => {
      // Debounce: several SSE connections (dockview tabs) can dispatch
      // sessions-resync within the same reconnect window — one refresh covers all.
      if (timer) return
      timer = setTimeout(() => {
        timer = null
        void refresh()
        const cur = activeSessionRef.current
        resyncInteractionsForSession(cur?.channel, cur?.chatID)
      }, 300)
    }
    window.addEventListener('sessions-resync', handler)
    return () => {
      window.removeEventListener('sessions-resync', handler)
      if (timer) clearTimeout(timer)
    }
  }, [refresh])

  // Tab foregrounded / network restored: SSE was likely throttled/disconnected
  // while hidden or offline — missed session events are the #1 sidebar-staleness
  // source. Reconcile via refresh (HTTP authority); if a fresh intent still
  // disagrees, refresh()'s one-shot expiry timer guarantees convergence once
  // the 15s window closes.
  useEffect(() => {
    const syncNow = () => {
      void refresh()
      const cur = activeSessionRef.current
      resyncInteractionsForSession(cur?.channel, cur?.chatID)
    }
    const onVisibility = () => {
      if (document.visibilityState !== 'visible') return
      syncNow()
    }
    document.addEventListener('visibilitychange', onVisibility)
    window.addEventListener('online', syncNow)
    return () => {
      document.removeEventListener('visibilitychange', onVisibility)
      window.removeEventListener('online', syncNow)
    }
  }, [refresh])

  useEffect(() => {
    return () => {
      if (subAgentRefreshTimerRef.current) clearTimeout(subAgentRefreshTimerRef.current)
      if (intentExpiryTimerRef.current) clearTimeout(intentExpiryTimerRef.current)
    }
  }, [])

  // ask_user → waiting_input + store prompt for the session (a HINT).
  // ask_user_resolved → DELETE the cached prompt: the server is the single
  // authority and broadcasts this when the prompt stops being pending
  // (answered / cancelled / rewound / cleared) — including when it was resolved
  // in ANOTHER channel or tab. The local Map no longer outlives the server
  // state ("有时候走前端缓存，不该弹的时候弹出").
  useEffect(() => {
    return wsRef.current.onMessage((msg) => {
      if (msg.type === 'ask_user_resolved') {
        const explicitChatID = (msg as AskUserEnvelope).chat_id
        const fallback = activeSessionRef.current
        const chatID = explicitChatID ?? wsRef.current.chatID ?? fallback?.chatID
        const channel = msg.channel
          ?? (chatID === wsRef.current.chatID ? wsRef.current.channel : null)
          ?? (fallback && chatID === fallback.chatID ? fallback.channel : DEFAULT_CHANNEL)
        if (chatID) {
          const key = `${channel}:${chatID}`
          // 卡片在**本会话**真的要消失了才提示：先看本地有没有卡（没有卡就
          // 什么都不消失，尤其别对"我刚点了回答/取消"的收尾事件再弹一句）。
          const hadPrompt = askUserPromptTsRef.current.has(key)
          // 服务端确认该问题不再 pending ⇒ 撤销闪回抑制（此后同一 requestId 若真再来 = 真新问题）
          askAnsweredRef.current.delete(`${channel}:${chatID}`)
          dropAskUserPrompt(`${channel}:${chatID}`)
          // 提示走既有 toast 通道（Toaster 已挂在 App 上，不新造 UI）：
          // 超时收回 vs 主动取消是两条不同文案（cancel_reason 分辨，见 lib/askUserResolved）。
          if (hadPrompt && shouldTipAskUserResolved(msg)) {
            toast.info(askUserResolvedTip(msg.cancel_reason))
          }
        }
        return
      }
      if (msg.type === 'structured_message' || msg.type === 'structured_deleted') {
        // Legacy structured inbox events are retired in v6 (AskCards + Artifacts
        // flow via ask_updated / artifact_updated). Ignore cleanly.
        return
      }
      if (msg.type === 'ask_updated') {
        applyAskUpdatedEvent(msg.ask_card)
        return
      }
      if (msg.type === 'artifact_updated') {
        const artChannel = msg.artifact?.channel || msg.channel || DEFAULT_CHANNEL
        const artChatID = msg.artifact?.chat_id || msg.chat_id || ''
        applyArtifactUpdatedEvent(
          artChannel,
          artChatID,
          msg.artifact,
          msg.artifact_deleted_id,
        )
        const art = msg.artifact
        if (
          !msg.artifact_deleted_id &&
          art?.id &&
          art.request_feedback &&
          art.review_status === 'waiting'
        ) {
          const cur = activeSessionRef.current
          const curCh = cur?.channel || DEFAULT_CHANNEL
          const matchesDirect =
            Boolean(cur?.chatID) &&
            cur!.chatID === artChatID &&
            curCh === artChannel
          const matchesRoot =
            Boolean(cur?.chatID && art.root_chat_id) &&
            cur!.chatID === art.root_chat_id &&
            curCh === (art.root_channel || DEFAULT_CHANNEL)
          const matchesActive = matchesDirect || matchesRoot
          const dedupKey = `${art.id}:v${art.version}`
          if (matchesActive && !autoOpenedArtifactVersions.has(dedupKey)) {
            if (autoOpenedArtifactVersions.size > 200) {
              autoOpenedArtifactVersions.clear()
            }
            autoOpenedArtifactVersions.add(dedupKey)
            workspaceActions.openArtifact?.({
              artifactId: art.id,
              title: art.title || art.file_name,
              channel: artChannel,
              chatID: artChatID,
              split: true,
            })
          }
        }
        return
      }
      if (msg.type === 'review_comments_updated') {
        applyReviewCommentsUpdatedEvent(
          msg.channel || DEFAULT_CHANNEL,
          msg.chat_id || '',
          msg.review_comment_event,
        )
        return
      }
      if (msg.type !== 'ask_user') return
      const explicitChatID = (msg as AskUserEnvelope).chat_id
      const fallback = activeSessionRef.current
      const chatID = explicitChatID ?? wsRef.current.chatID ?? fallback?.chatID
      const channel = msg.channel
        ?? (chatID === wsRef.current.chatID ? wsRef.current.channel : null)
        ?? (fallback && chatID === fallback.chatID ? fallback.channel : DEFAULT_CHANNEL)
      // [ASKDEBUG] 诊断：双面板 split view 下 ask_user 面板不渲染的定位日志
      //（复现后看 console：无此日志 = 连接层没送达 handler；有此日志但面板
      // miss = key 匹配问题 —— 与 useAskUser 的 [ASKDEBUG] miss 配对看）。
      // DEV-only（CR#9: PR 描述承诺"正常流程静默"——生产不打）。
      if (import.meta.env.DEV) {
        console.warn('[ASKDEBUG] ask_user received', {
          explicitChatID: explicitChatID ?? null,
          msgChannel: msg.channel ?? null,
          resolvedChatID: chatID,
          resolvedChannel: channel,
          resolvedKey: channel && chatID ? `${channel}:${chatID}` : null,
          primaryChatID: wsRef.current.chatID,
          questions: Array.isArray(msg.progress?.questions) ? msg.progress.questions.length : 0,
        })
      }
      if (chatID) {
        const prompt = parseAskUserPrompt(msg.progress, msg.id)
        // A question-less payload is not a prompt (see parseAskUserPrompt) —
        // leave the store alone instead of fabricating an empty panel.
        if (prompt) {
          const key = `${channel}:${chatID}`
          // ⛔ 闪回防线（用户 2026-10-16 亲报「取消/提交后消失了一瞬间又出现」）：服务端在收尾期
          //   会重播**同一个** pending 问题 ⇒ 刚答过的 requestId 一律不再入库；新问题 id 不同 ⇒ 照常弹。
          if (askAnsweredRef.current.get(key) === prompt.requestId) return
          setStatus({ channel, chatID }, 'waiting_input')
          // Store the prompt so it survives session switch.
          askUserPromptTsRef.current.set(key, Date.now())
          setAskUserPrompts((prev) => {
            const next = new Map(prev)
            next.set(key, prompt)
            return next
          })
        }
      }
    })
  }, [setStatus, dropAskUserPrompt])

  // Initial load.
  useEffect(() => {
    void refresh()
  }, [refresh])

  const sortedSessions = useMemo(() => sortSessions(sessions, starredIds), [sessions, starredIds])
  const clearAskUserPrompt = useCallback((channel: string, chatID: string) => {
    dropAskUserPrompt(`${channel}:${chatID}`)
  }, [dropAskUserPrompt])

  /**
   * 记下**刚答过**的 prompt 身份（`requestId`）—— 闪回防线（用户 2026-10-16 亲报严重 bug）。
   * 传空串 = 撤销抑制（提交失败要把问题还回来）。⛔ 与 `clearAskUserPrompt` 一起在**点击那一刻**调用，
   * 不要等 `ws.send` 往返（那正是"消失了一瞬间又出现"的窗口）。
   */
  const markAskUserAnswered = useCallback((channel: string, chatID: string, requestId: string) => {
    if (!channel || !chatID) return
    const key = `${channel}:${chatID}`
    if (requestId) {
      askAnsweredRef.current.set(key, requestId)
    } else {
      askAnsweredRef.current.delete(key)
    }
  }, [])

  /** Server-authoritative hydration for a MISSED live ask_user event.
   *
   * The panel's only carrier used to be the live SSE event: if the session had
   * no subscription when the ask was published (user was on another session /
   * the event was evicted from the replay ring), NOTHING ever re-derived the
   * pending state ⇒ the panel never appeared, the turn stayed visually busy and
   * the user could only escape with Stop (2026-09-20 incident). The DB (the
   * ask_question/ask_answer records behind get_pending_ask_user) is the single
   * authority — hydration closes the gap at the same points goal/todos are
   * hydrated (session open / tab becomes visible again).
   *
   * Presence is authoritative: the stored prompt is replaced whenever the
   * server's pending request id differs (stale panel for an older question).
   * Absence is NOT handled here — a response requested before the prompt was
   * registered must never cancel a live panel; removal stays event-driven
   * (ask_user_resolved) or row-driven (reconcileAskUserPrompts). */
  const hydrateAskUserPrompt = useCallback((channel: string, chatID: string, prompt: AskUserPrompt) => {
    if (!channel || !chatID) return
    const key = `${channel}:${chatID}`
    // ⛔ 闪回防线（与 `ask_user` 事件同一条判据）：刚答过的那个 requestId 不得再入库。
    if (askAnsweredRef.current.get(key) === prompt.requestId) return
    askUserPromptTsRef.current.set(key, Date.now())
    setAskUserPrompts((prev) => {
      const current = prev.get(key)
      if (current && current.requestId === prompt.requestId) return prev
      const next = new Map(prev)
      next.set(key, prompt)
      return next
    })
  }, [])

  const groups = useMemo(() => groupSessions(sessions, category, starredIds), [sessions, category, starredIds])
  const activeSessionId = activeSession?.chatID ?? null

  return useMemo(() => ({
    sessions,
    groups,
    sortedSessions,
    activeSessionId,
    activeSession,
    starredIds,
    category,
    collapsedGroups: collapsedGroupSet,
    toggleGroupCollapsed,
    setGroupsCollapsed,
    unreadIds,
    activeChannel,
    loading,
    error,
    subAgents,
    askUserPrompts,
    setCategory,
    setActiveChannel,
    markRead,
    setStatus,
    refresh,
    hasMore,
    loadMore,
    toggleStar,
    createSession,
    forkSession,
    switchSession,
    activateSession,
    renameSession,
    deleteSession,
    reorderSessions,
    clearAskUserPrompt,
    markAskUserAnswered,
    hydrateAskUserPrompt,
    historyEpoch,
    bumpHistoryEpoch,
    workDirFilter,
    setWorkDirFilter,
    archivedView,
    setArchivedView,
    archivedCount,
    projects,
    archiveSession,
    batchArchiveIdleSessions,
  }), [sessions, groups, sortedSessions, activeSessionId, activeSession, starredIds, category, unreadIds, activeChannel, loading, error, subAgents,
    askUserPrompts, setCategory, collapsedGroupSet, toggleGroupCollapsed, setGroupsCollapsed, setActiveChannel, markRead, setStatus, refresh, hasMore, loadMore, toggleStar, createSession, forkSession, switchSession, activateSession, renameSession, deleteSession, reorderSessions, clearAskUserPrompt, markAskUserAnswered, hydrateAskUserPrompt, historyEpoch, bumpHistoryEpoch, workDirFilter, setWorkDirFilter, archivedView, setArchivedView, archivedCount, projects, archiveSession, batchArchiveIdleSessions])
}

function markCurrentSession(nodes: SessionInfo[], selector: SessionSelector): SessionInfo[] {
  return nodes.map((session) => {
    const current = sameSession(session, selector)
    return {
      ...session,
      isCurrent: current,
      status: current && session.status === 'unread' ? 'idle' : session.status,
      children: session.children ? markCurrentSession(session.children, selector) : session.children,
    }
  })
}

function sameSessionList(a: SessionInfo[], b: SessionInfo[]): boolean {
  if (a.length !== b.length) return false
  for (let i = 0; i < a.length; i++) {
    if (!sameSessionNode(a[i], b[i])) return false
  }
  return true
}

/**
 * Append incoming sessions onto the existing list, deduplicating by sessionKey
 * (recursively into children). Existing nodes keep their object identity; only
 * genuinely-new incoming nodes are appended. Used by loadMore so the default
 * chat (returned on every page) and already-loaded sub-agents don't duplicate.
 */
function appendUniqueSessions(existing: SessionInfo[], incoming: SessionInfo[]): SessionInfo[] {
  const seen = new Set<string>()
  const mark = (node: SessionInfo) => {
    seen.add(sessionKey(node))
    for (const c of node.children || []) mark(c)
  }
  for (const n of existing) mark(n)

  const result = [...existing]
  const appendIfNew = (node: SessionInfo): SessionInfo | null => {
    const key = sessionKey(node)
    if (seen.has(key)) return null
    seen.add(key)
    const children = (node.children || [])
      .map(appendIfNew)
      .filter((c): c is SessionInfo => c !== null)
    return { ...node, children: children.length > 0 ? children : undefined }
  }
  for (const n of incoming) {
    const r = appendIfNew(n)
    if (r) result.push(r)
  }
  return result
}

function sameSessionNode(a: SessionInfo, b: SessionInfo): boolean {
  if (
    a.chatID !== b.chatID ||
    a.channel !== b.channel ||
    a.label !== b.label ||
    a.workDir !== b.workDir ||
    a.lastActive !== b.lastActive ||
    a.sortOrder !== b.sortOrder ||
    a.pinned !== b.pinned ||
    a.archivedAt !== b.archivedAt ||
    a.preview !== b.preview ||
    a.status !== b.status ||
    a.isCurrent !== b.isCurrent ||
    a.type !== b.type ||
    a.fullKey !== b.fullKey ||
    a.role !== b.role ||
    a.instance !== b.instance ||
    a.parentChatID !== b.parentChatID ||
    a.parentChannel !== b.parentChannel ||
    a.forkParentChatID !== b.forkParentChatID ||
    a.forkParentChannel !== b.forkParentChannel ||
    a.forkUpToHistoryID !== b.forkUpToHistoryID ||
    a.forkTurnID !== b.forkTurnID ||
    a.forkKind !== b.forkKind ||
    a.running !== b.running ||
    a.historical !== b.historical ||
    a.agentChatID !== b.agentChatID ||
    a.synthetic !== b.synthetic
  ) {
    return false
  }
  return sameSessionList(a.children || [], b.children || [])
}

/* ── Context singleton ── */

export const SessionStoreContext = createContext<SessionStore | undefined>(undefined)

export function SessionStoreProvider({ children }: { children: ReactNode }) {
  const store = useSessionStoreImpl()
  return createElement(SessionStoreContext.Provider, { value: store }, children)
}

export function useSessionStore(): SessionStore {
  const ctx = useContext(SessionStoreContext)
  if (!ctx) throw new Error('useSessionStore must be used within a <SessionStoreProvider>')
  return ctx
}
