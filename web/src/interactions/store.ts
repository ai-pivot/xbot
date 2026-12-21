/**
 * Unified v6 Interactions Store — single source of truth for:
 *  - Global + per-session AskCards (Ask + Approval collapsed)
 *  - Per-session Multi-Type SessionArtifacts
 *  - Unified ReviewComments (for both Artifacts and Code Review Diffs)
 *
 * Driven directly by the existing global SSE connection (zero extra EventSource).
 */
import { useEffect, useSyncExternalStore } from 'react'
import {
  fetchArtifacts,
  fetchAsks,
  fetchReviewComments,
} from './api'
import type {
  AskCard,
  ReviewComment,
  ReviewCommentEvent,
  ReviewCommentTargetType,
  SessionArtifact,
} from './types'

export interface InteractionsSnapshot {
  /** Global pending AskCards across all sessions (ordered newest first). */
  pendingAsks: AskCard[]
  /** Recently resolved AskCards kept for inline audit pills during the session. */
  resolvedAsksById: Record<string, AskCard>
  /** Session-scoped artifacts keyed by `${channel}:${chat_id}`. */
  artifactsBySession: Record<string, SessionArtifact[]>
  /** Comments keyed by `${target_type}:${target_id}` (or `${channel}:${chat_id}` for turn review). */
  commentsByTarget: Record<string, ReviewComment[]>
  /** Session-level code diff comments keyed by `${channel}:${chat_id}`. */
  codeDiffCommentsBySession: Record<string, ReviewComment[]>
}

const listeners = new Set<() => void>()

let state: InteractionsSnapshot = {
  pendingAsks: [],
  resolvedAsksById: {},
  artifactsBySession: {},
  commentsByTarget: {},
  codeDiffCommentsBySession: {},
}

function emit() {
  for (const fn of listeners) fn()
}

function subscribe(fn: () => void): () => void {
  listeners.add(fn)
  return () => listeners.delete(fn)
}

function getSnapshot(): InteractionsSnapshot {
  return state
}

export function sessionScopeKey(channel: string, chatID: string): string {
  return `${channel || 'web'}:${chatID}`
}

export function commentTargetKey(targetType: ReviewCommentTargetType, targetID: string): string {
  return `${targetType}:${targetID}`
}

// ---------------------------------------------------------------------------
// SSE / Optimistic Reducers
// ---------------------------------------------------------------------------

export function applyAskUpdatedEvent(card: AskCard | null | undefined): void {
  if (!card?.id) return
  if (card.status === 'pending') {
    const rest = state.pendingAsks.filter((a) => a.id !== card.id)
    const nextPending = [card, ...rest].sort((a, b) => b.created_at_ns - a.created_at_ns)
    state = {
      ...state,
      pendingAsks: nextPending,
    }
  } else {
    state = {
      ...state,
      pendingAsks: state.pendingAsks.filter((a) => a.id !== card.id),
      resolvedAsksById: {
        ...state.resolvedAsksById,
        [card.id]: card,
      },
    }
  }
  emit()
}

export function applyArtifactUpdatedEvent(
  channel: string,
  chatID: string,
  art?: SessionArtifact | null,
  deletedID?: string,
): void {
  const directKey = sessionScopeKey(art?.channel || channel, art?.chat_id || chatID)
  if (deletedID) {
    // Purge from the direct session AND any parent root session that aggregated this artifact.
    const nextMap: Record<string, SessionArtifact[]> = { ...state.artifactsBySession }
    let changed = false
    for (const [k, list] of Object.entries(nextMap)) {
      if (k === directKey || list.some((a) => a.id === deletedID)) {
        nextMap[k] = list.filter((a) => a.id !== deletedID)
        changed = true
      }
    }
    if (!changed) {
      nextMap[directKey] = (state.artifactsBySession[directKey] ?? []).filter((a) => a.id !== deletedID)
    }
    state = {
      ...state,
      artifactsBySession: nextMap,
    }
    emit()
    return
  }
  if (!art?.id) return
  const targetKeys = [directKey]
  if (art.root_channel && art.root_chat_id) {
    const rootKey = sessionScopeKey(art.root_channel, art.root_chat_id)
    if (rootKey !== directKey) {
      targetKeys.push(rootKey)
    }
  }
  const nextMap: Record<string, SessionArtifact[]> = { ...state.artifactsBySession }
  for (const key of targetKeys) {
    const current = nextMap[key] ?? []
    const filtered = current.filter((a) => a.id !== art.id)
    nextMap[key] = [art, ...filtered].sort((a, b) => b.updated_at_ns - a.updated_at_ns)
  }
  state = {
    ...state,
    artifactsBySession: nextMap,
  }
  emit()
}

export function applyReviewCommentsUpdatedEvent(
  channel: string,
  chatID: string,
  ev?: ReviewCommentEvent | null,
): void {
  if (!ev) return
  const sKey = sessionScopeKey(channel, chatID)
  const nextByTarget = { ...state.commentsByTarget }
  const nextCodeDiff = { ...state.codeDiffCommentsBySession }

  const upsertInto = (list: ReviewComment[] | undefined, item: ReviewComment): ReviewComment[] => {
    const cur = list ?? []
    const idx = cur.findIndex((c) => c.id === item.id)
    if (idx >= 0) {
      const copy = [...cur]
      copy[idx] = item
      return copy
    }
    return [...cur, item]
  }

  if ((ev.action === 'created' || ev.action === 'updated') && ev.comment) {
    const c = ev.comment
    const tKey = commentTargetKey(c.target_type, c.target_id)
    nextByTarget[tKey] = upsertInto(nextByTarget[tKey], c)
    if (c.target_type === 'code_diff') {
      nextCodeDiff[sKey] = upsertInto(nextCodeDiff[sKey], c)
    }
  } else if (ev.action === 'deleted' && ev.comment_id) {
    if (ev.target_type && ev.target_id) {
      const tKey = commentTargetKey(ev.target_type, ev.target_id)
      if (nextByTarget[tKey]) {
        nextByTarget[tKey] = nextByTarget[tKey].filter((c) => c.id !== ev.comment_id)
      }
    }
    if (nextCodeDiff[sKey]) {
      nextCodeDiff[sKey] = nextCodeDiff[sKey].filter((c) => c.id !== ev.comment_id)
    }
  } else if (ev.action === 'submitted' && Array.isArray(ev.submitted)) {
    for (const c of ev.submitted) {
      const tKey = commentTargetKey(c.target_type, c.target_id)
      nextByTarget[tKey] = upsertInto(nextByTarget[tKey], c)
      if (c.target_type === 'code_diff') {
        nextCodeDiff[sKey] = upsertInto(nextCodeDiff[sKey], c)
      }
    }
  }

  state = {
    ...state,
    commentsByTarget: nextByTarget,
    codeDiffCommentsBySession: nextCodeDiff,
  }
  emit()
}

// ---------------------------------------------------------------------------
// Data Loaders
// ---------------------------------------------------------------------------

let asksInFlight: Promise<void> | null = null

export async function refreshPendingAsks(): Promise<void> {
  if (asksInFlight) return asksInFlight
  asksInFlight = fetchAsks({ status: 'pending', limit: 100 })
    .then((res) => {
      state = {
        ...state,
        pendingAsks: res.items ?? [],
      }
      emit()
    })
    .catch(() => undefined)
    .finally(() => {
      asksInFlight = null
    })
  return asksInFlight
}

const artifactsInFlight = new Map<string, Promise<SessionArtifact[]>>()
const artifactsLoadedSessions = new Set<string>()

export async function refreshSessionArtifacts(channel: string, chatID: string): Promise<SessionArtifact[]> {
  if (!chatID) return []
  const key = sessionScopeKey(channel, chatID)
  const inflight = artifactsInFlight.get(key)
  if (inflight) return inflight
  const p = fetchArtifacts({ channel: channel || 'web', chatID })
    .then((res) => {
      const items = res.items ?? []
      artifactsLoadedSessions.add(key)
      state = {
        ...state,
        artifactsBySession: {
          ...state.artifactsBySession,
          [key]: items,
        },
      }
      emit()
      return items
    })
    .catch(() => state.artifactsBySession[key] ?? [])
    .finally(() => {
      artifactsInFlight.delete(key)
    })
  artifactsInFlight.set(key, p)
  return p
}

export async function refreshTargetComments(
  channel: string,
  chatID: string,
  targetType: ReviewCommentTargetType,
  targetID: string,
): Promise<ReviewComment[]> {
  if (!chatID || !targetID) return []
  const tKey = commentTargetKey(targetType, targetID)
  try {
    const res = await fetchReviewComments({
      channel: channel || 'web',
      chatID,
      targetType,
      targetID,
      status: 'all',
    })
    const items = res.items ?? []
    state = {
      ...state,
      commentsByTarget: {
        ...state.commentsByTarget,
        [tKey]: items,
      },
    }
    emit()
    return items
  } catch {
    return state.commentsByTarget[tKey] ?? []
  }
}

export async function refreshCodeDiffComments(channel: string, chatID: string): Promise<ReviewComment[]> {
  if (!chatID) return []
  const sKey = sessionScopeKey(channel, chatID)
  try {
    const res = await fetchReviewComments({
      channel: channel || 'web',
      chatID,
      targetType: 'code_diff',
      status: 'all',
    })
    const items = res.items ?? []
    state = {
      ...state,
      codeDiffCommentsBySession: {
        ...state.codeDiffCommentsBySession,
        [sKey]: items,
      },
    }
    emit()
    return items
  } catch {
    return state.codeDiffCommentsBySession[sKey] ?? []
  }
}

export function resetInteractionsStore(): void {
  artifactsInFlight.clear()
  artifactsLoadedSessions.clear()
  state = {
    pendingAsks: [],
    resolvedAsksById: {},
    artifactsBySession: {},
    commentsByTarget: {},
    codeDiffCommentsBySession: {},
  }
  emit()
}

/**
 * Re-hydrate global pending asks and the active session's artifacts & code-diff
 * comments after an SSE reconnect, ring-buffer gap, or tab foreground event.
 */
export function resyncInteractionsForSession(channel?: string, chatID?: string): void {
  void refreshPendingAsks()
  if (chatID) {
    const ch = channel || 'web'
    void refreshSessionArtifacts(ch, chatID)
    void refreshCodeDiffComments(ch, chatID)
  }
}

// ---------------------------------------------------------------------------
// React Hooks
// ---------------------------------------------------------------------------

export function useInteractionsStore(): InteractionsSnapshot {
  return useSyncExternalStore(subscribe, getSnapshot, getSnapshot)
}

export function useGlobalPendingAsks(enabled = true): AskCard[] {
  const snap = useInteractionsStore()
  useEffect(() => {
    if (!enabled) return
    void refreshPendingAsks()
  }, [enabled])
  return snap.pendingAsks
}

export function useSessionArtifacts(channel?: string, chatID?: string): SessionArtifact[] {
  const snap = useInteractionsStore()
  const ch = channel || 'web'
  const cid = chatID || ''
  useEffect(() => {
    if (!cid) return
    void refreshSessionArtifacts(ch, cid)
  }, [ch, cid])
  if (!cid) return []
  return snap.artifactsBySession[sessionScopeKey(ch, cid)] ?? []
}

/**
 * Lightweight subscription for high-fanout consumers (e.g. TurnFooter cards):
 * triggers at most one initial fetch per session if not already loaded, and
 * reports whether the session's live artifact list has been hydrated.
 */
export function useSessionArtifactsState(
  channel?: string,
  chatID?: string,
  enabled = true,
): { items: SessionArtifact[]; loaded: boolean } {
  const snap = useInteractionsStore()
  const ch = channel || 'web'
  const cid = chatID || ''
  const key = cid ? sessionScopeKey(ch, cid) : ''
  const loaded = Boolean(key && artifactsLoadedSessions.has(key))
  useEffect(() => {
    if (!enabled || !cid || loaded) return
    void refreshSessionArtifacts(ch, cid)
  }, [enabled, ch, cid, loaded])
  if (!cid) return { items: [], loaded: false }
  return {
    items: snap.artifactsBySession[key] ?? [],
    loaded,
  }
}

export function useCodeDiffComments(channel?: string, chatID?: string): ReviewComment[] {
  const snap = useInteractionsStore()
  const ch = channel || 'web'
  const cid = chatID || ''
  useEffect(() => {
    if (!cid) return
    void refreshCodeDiffComments(ch, cid)
  }, [ch, cid])
  if (!cid) return []
  return snap.codeDiffCommentsBySession[sessionScopeKey(ch, cid)] ?? []
}
