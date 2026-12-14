/**
 * session-grouping — pure helpers for Chrono-Stream grouping & sorting.
 *
 * Grouping key types are opaque strings; the UI maps them to translated
 * labels. Sorting puts pinned/starred sessions first, then custom sortOrder,
 * then most recently active sessions first (lastActive descending).
 */
import type { SessionCategory, SessionInfo, SessionSelector, SessionStatus } from '@/types/shared'

export function sessionKey(s: SessionSelector): string {
  return `${s.channel || 'web'}:${s.chatID}`
}

export function sameSession(a: SessionSelector | null | undefined, b: SessionSelector | null | undefined): boolean {
  return !!a && !!b && (a.channel || 'web') === (b.channel || 'web') && a.chatID === b.chatID
}

export function isSubAgentSession(s: Pick<SessionInfo, 'chatID' | 'channel' | 'type' | 'parentChatID' | 'fullKey' | 'agentChatID'>): boolean {
  return s.type === 'agent' || !!s.parentChatID || isInteractiveSubAgentTenant(s.channel, s.fullKey || s.agentChatID || s.chatID)
}

export function isWebSubAgentChatID(chatID: string): boolean {
  if (!chatID || chatID.startsWith('/')) return false
  const slash = chatID.lastIndexOf('/')
  if (slash <= 0 || slash === chatID.length - 1) return false
  const tail = chatID.slice(slash + 1)
  const colon = tail.indexOf(':')
  return colon > 0 && colon < tail.length - 1
}

export function isInteractiveSubAgentTenant(channel: string | undefined, chatID: string): boolean {
  const ch = channel || 'web'
  if (ch === 'agent' || chatID.startsWith('agent:')) return true
  if (ch === 'web' && isWebSubAgentChatID(chatID)) return true
  if (parseAgentChatID(chatID)) return true
  const prefix = `${ch}:`
  return chatID.startsWith(prefix) && chatID.slice(prefix.length).includes('/')
}

export interface ParsedAgentChatID {
  parentChannel: string
  parentChatID: string
  role: string
  instance: string
}

/**
 * TUI interactive SubAgent tenant key:
 *   <parent-channel>:<parent-chat-id>/<role>[:instance]
 *
 * Parent chat IDs may contain ':' and '/', so parse from the last slash and
 * only split the parent channel at the first colon.
 */
export function parseAgentChatID(chatID: string): ParsedAgentChatID | null {
  const slash = chatID.lastIndexOf('/')
  if (slash <= 0 || slash === chatID.length - 1) return null
  const parent = chatID.slice(0, slash)
  const roleInstance = chatID.slice(slash + 1)
  const channelSep = parent.indexOf(':')
  if (channelSep <= 0 || channelSep === parent.length - 1) return null
  const roleSep = roleInstance.lastIndexOf(':')
  const hasInstance = roleSep > 0 && roleSep < roleInstance.length - 1
  return {
    parentChannel: parent.slice(0, channelSep),
    parentChatID: parent.slice(channelSep + 1),
    role: hasInstance ? roleInstance.slice(0, roleSep) : roleInstance,
    instance: hasInstance ? roleInstance.slice(roleSep + 1) : '',
  }
}

/**
 * Categories in display order.
 *
 * `time` (Chrono-Stream) comes first as the primary organisation of the
 * session list, followed by `path` (Projects) and `status`.
 */
export const SESSION_CATEGORIES: SessionCategory[] = ['time', 'path', 'status']

/** Default session-list organisation: Chrono-Stream (`time`). */
export const DEFAULT_SESSION_CATEGORY: SessionCategory = 'time'

/** Narrow an arbitrary stored value to a known category. */
export function isSessionCategory(value: unknown): value is SessionCategory {
  return value === 'time' || value === 'status' || value === 'path'
}

/**
 * Collapse-state key for one group, scoped by category (`time:month:2026-10` vs `path:/repo`).
 */
export function collapseKey(category: SessionCategory, groupKey: string): string {
  return `${category}:${groupKey}`
}

export function hasActiveDescendant(s: SessionInfo, seen = new Set<string>()): boolean {
  for (const c of s.children ?? []) {
    const key = sessionKey(c)
    if (seen.has(key)) continue
    seen.add(key)
    if (c.running === true || c.status === 'running' || c.status === 'waiting_input' || c.status === 'pending') {
      return true
    }
    if (hasActiveDescendant(c, seen)) return true
  }
  return false
}

export function isLiveActiveSession(s: SessionInfo): boolean {
  if (s.status === 'running' || s.status === 'waiting_input' || s.status === 'pending' || s.running === true) {
    return true
  }
  return hasActiveDescendant(s)
}

export function isPinnedOrStarred(s: SessionInfo, starred: ReadonlySet<string>): boolean {
  return s.pinned === true || starred.has(sessionKey(s))
}

/** Bucket a single session into one group key for the active category. */
export function sessionGroupKey(
  s: SessionInfo,
  category: SessionCategory,
  starred?: ReadonlySet<string>,
  nowDate?: Date,
): string {
  switch (category) {
    case 'time':
      return chronoTimeBucket(s, starred, nowDate)
    case 'status':
      return s.status
    case 'path':
      return pathBucket(s)
  }
}

/**
 * Return the full work directory used as the stable `path` grouping key.
 */
export function pathBucket(s: SessionInfo): string {
  const explicit = normalizeWorkDir(s.workDir || '')
  if (explicit) return explicit
  if (s.parentChatID && s.parentChannel) {
    return pathBucket({
      ...s,
      chatID: s.parentChatID,
      channel: s.parentChannel,
      parentChatID: undefined,
      parentChannel: undefined,
    })
  }
  if (s.channel === 'cli') {
    const workDir = extractWorkDir(s.chatID)
    if (workDir) return normalizeWorkDir(workDir)
  }
  return '__unset__'
}

function extractWorkDir(chatID: string): string {
  const idx = chatID.lastIndexOf(':')
  const candidate = idx > 1 && idx < chatID.length - 1 ? chatID.slice(0, idx) : chatID
  if (candidate.startsWith('/') || /^[A-Za-z]:[\\/]/.test(candidate) || candidate.startsWith('~')) {
    return candidate
  }
  return ''
}

function normalizeWorkDir(path: string): string {
  const trimmed = path.trim()
  if (trimmed === '/' || /^[A-Za-z]:[\\/]$/.test(trimmed)) return trimmed
  return trimmed.replace(/[\\/]+$/, '')
}

/** Ordered status groups (UI iterates this for stable ordering). */
export const STATUS_ORDER: SessionStatus[] = ['running', 'waiting_input', 'pending', 'unread', 'idle', 'error']

/** Fixed top horizons in Chrono-Stream before monthly `month:YYYY-MM` buckets. */
export const TIME_BUCKETS = ['live', 'pinned', 'today', 'yesterday', 'last7d', 'last30d', 'earlier'] as const
export type TimeBucket = (typeof TIME_BUCKETS)[number] | `month:${string}`

const TOP_CHRONO_HORIZONS = ['live', 'pinned', 'today', 'yesterday', 'last7d', 'last30d'] as const

export function parseMonthBucketKey(key: string): { year: string; month: string } | null {
  const m = /^month:(\d{4})-(\d{2})$/.exec(key)
  if (!m) return null
  return { year: m[1], month: String(Number(m[2])) }
}

export function chronoTimeBucket(
  s: SessionInfo,
  starred?: ReadonlySet<string>,
  nowDate: Date = new Date(),
): TimeBucket {
  if (isLiveActiveSession(s)) return 'live'
  if (s.pinned === true || (starred && starred.has(sessionKey(s)))) return 'pinned'

  const ts = Date.parse(s.lastActive)
  if (Number.isNaN(ts)) return 'earlier'

  const startOfToday = new Date(nowDate)
  startOfToday.setHours(0, 0, 0, 0)
  if (ts >= startOfToday.getTime()) return 'today'

  const startOfYesterday = new Date(startOfToday)
  startOfYesterday.setDate(startOfYesterday.getDate() - 1)
  if (ts >= startOfYesterday.getTime()) return 'yesterday'

  const startOf7d = new Date(startOfToday)
  startOf7d.setDate(startOf7d.getDate() - 7)
  if (ts >= startOf7d.getTime()) return 'last7d'

  const startOf30d = new Date(startOfToday)
  startOf30d.setDate(startOf30d.getDate() - 30)
  if (ts >= startOf30d.getTime()) return 'last30d'

  const dt = new Date(ts)
  const year = dt.getFullYear()
  const month = String(dt.getMonth() + 1).padStart(2, '0')
  return `month:${year}-${month}`
}

export function sessionActiveEpochMs(s: SessionInfo): number {
  if (typeof s.lastActiveNs === 'number' && s.lastActiveNs > 0) {
    return s.lastActiveNs / 1_000_000
  }
  const activeMs = Date.parse(s.lastActive)
  if (!Number.isNaN(activeMs)) return activeMs
  if (typeof s.createdAtNs === 'number' && s.createdAtNs > 0) {
    return s.createdAtNs / 1_000_000
  }
  const createdMs = Date.parse(s.createdAt || '')
  return Number.isNaN(createdMs) ? 0 : createdMs
}

/**
 * Sort a list of sessions:
 *   1. pinned / starred first
 *   2. custom sortOrder (> 0) ascending
 *   3. lastActive descending (most recently active first!)
 *   4. chatID ascending tie-breaker
 */
export function sortSessions(sessions: SessionInfo[], starredIds: string[]): SessionInfo[] {
  const starred = new Set(starredIds)
  return sessions
    .filter((s) => !isSubAgentSession(s))
    .sort((a, b) => {
      const sa = isPinnedOrStarred(a, starred) ? 1 : 0
      const sb = isPinnedOrStarred(b, starred) ? 1 : 0
      if (sa !== sb) return sb - sa

      const oa = a.sortOrder ?? 0
      const ob = b.sortOrder ?? 0
      if (oa > 0 && ob > 0) {
        if (oa !== ob) return oa - ob
      } else if (oa > 0) {
        return -1
      } else if (ob > 0) {
        return 1
      }

      const ta = sessionActiveEpochMs(a)
      const tb = sessionActiveEpochMs(b)
      if (ta !== tb) return tb - ta
      return a.chatID.localeCompare(b.chatID)
    })
}

export interface SessionGroup {
  key: string
  sessions: SessionInfo[]
}

/**
 * Group + sort sessions for a category. Group order:
 *   - time:    live → pinned → today → yesterday → last7d → last30d → month:YYYY-MM (desc) → earlier
 *   - status:  STATUS_ORDER
 *   - path:    sorted by full directory, sessions without a directory last
 */
export function groupSessions(
  sessions: SessionInfo[],
  category: SessionCategory,
  starredIds: string[],
  nowDate?: Date,
): SessionGroup[] {
  const starred = new Set(starredIds)
  const sorted = sortSessions(sessions, starredIds)
  const map = new Map<string, SessionInfo[]>()
  for (const s of sorted) {
    const key = sessionGroupKey(s, category, starred, nowDate)
    const arr = map.get(key)
    if (arr) arr.push(s)
    else map.set(key, [s])
  }
  let keys: string[]
  if (category === 'status') {
    keys = STATUS_ORDER.filter((k) => map.has(k))
  } else if (category === 'time') {
    const top = TOP_CHRONO_HORIZONS.filter((k) => map.has(k))
    const months = [...map.keys()]
      .filter((k) => k.startsWith('month:'))
      .sort((a, b) => b.localeCompare(a))
    keys = [...top, ...months]
    if (map.has('earlier')) keys.push('earlier')
  } else {
    keys = [...map.keys()].sort((a, b) => {
      if (a === '__unset__') return 1
      if (b === '__unset__') return -1
      return a.localeCompare(b)
    })
  }
  return keys.map((key) => ({ key, sessions: map.get(key)! }))
}
