import { backendFetch } from '@/lib/api'
import type {
  ArtifactRevision,
  AskAnswer,
  AskCard,
  ReviewComment,
  ReviewCommentAnchor,
  ReviewCommentAnchorType,
  ReviewCommentTargetType,
  SessionArtifact,
} from './types'

interface ApiEnvelope<T> {
  ok?: boolean
  data?: T
  error?: string | { message?: string } | null
}

async function unwrapJSON<T>(res: Response): Promise<T> {
  const raw = (await res.json()) as ApiEnvelope<T> & T
  if (!res.ok || raw.ok === false) {
    const msg =
      typeof raw.error === 'string'
        ? raw.error
        : raw.error && typeof raw.error === 'object' && 'message' in raw.error
          ? raw.error.message
          : `HTTP ${res.status}`
    throw new Error(msg || `HTTP ${res.status}`)
  }
  return (raw.data !== undefined ? raw.data : raw) as T
}

export async function fetchAsks(params?: {
  channel?: string
  chatID?: string
  status?: 'pending' | 'all' | 'answered' | 'dismissed'
  limit?: number
}): Promise<{ items: AskCard[]; global_pending: number }> {
  const sp = new URLSearchParams()
  if (params?.channel) sp.set('channel', params.channel)
  if (params?.chatID) sp.set('chat_id', params.chatID)
  if (params?.status) sp.set('status', params.status)
  if (params?.limit) sp.set('limit', String(params.limit))
  const qs = sp.toString()
  const res = await backendFetch(`/api/asks${qs ? `?${qs}` : ''}`, { credentials: 'include' })
  return unwrapJSON(res)
}

export async function respondAsk(
  askID: string,
  answer: AskAnswer,
): Promise<{ ask: AskCard; dispatched: boolean; dispatch_error?: string }> {
  const res = await backendFetch(`/api/asks/${encodeURIComponent(askID)}/respond`, {
    method: 'POST',
    credentials: 'include',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(answer),
  })
  return unwrapJSON(res)
}

export async function fetchArtifacts(params?: {
  channel?: string
  chatID?: string
}): Promise<{ items: SessionArtifact[] }> {
  const sp = new URLSearchParams()
  if (params?.channel) sp.set('channel', params.channel)
  if (params?.chatID) sp.set('chat_id', params.chatID)
  const qs = sp.toString()
  const res = await backendFetch(`/api/artifacts${qs ? `?${qs}` : ''}`, { credentials: 'include' })
  return unwrapJSON(res)
}

export async function fetchArtifactDetail(artifactID: string): Promise<{
  artifact: SessionArtifact
  revisions: ArtifactRevision[]
  comments: ReviewComment[]
}> {
  const res = await backendFetch(`/api/artifacts/${encodeURIComponent(artifactID)}`, {
    credentials: 'include',
  })
  return unwrapJSON(res)
}

export function artifactContentUrl(
  artifactID: string,
  opts?: { version?: number; download?: boolean },
): string {
  const sp = new URLSearchParams()
  if (opts?.version && opts.version > 0) sp.set('version', String(opts.version))
  if (opts?.download) sp.set('download', '1')
  else sp.set('inline', '1')
  return `/api/artifacts/${encodeURIComponent(artifactID)}/content?${sp.toString()}`
}

export async function fetchArtifactText(artifactID: string, version?: number): Promise<string> {
  const res = await backendFetch(artifactContentUrl(artifactID, { version }), {
    credentials: 'include',
  })
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  return res.text()
}

export async function proceedArtifact(
  artifactID: string,
  note?: string,
): Promise<{
  artifact: SessionArtifact
  submitted?: ReviewComment[]
  dispatched: boolean
  dispatch_error?: string
}> {
  const res = await backendFetch(`/api/artifacts/${encodeURIComponent(artifactID)}/proceed`, {
    method: 'POST',
    credentials: 'include',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ note: note ?? '' }),
  })
  return unwrapJSON(res)
}

export async function deleteArtifact(artifactID: string): Promise<{ deleted_id: string }> {
  const res = await backendFetch(`/api/artifacts/${encodeURIComponent(artifactID)}`, {
    method: 'DELETE',
    credentials: 'include',
  })
  return unwrapJSON(res)
}

export async function fetchReviewComments(params: {
  channel?: string
  chatID?: string
  targetType?: ReviewCommentTargetType
  targetID?: string
  status?: 'draft' | 'submitted' | 'resolved' | 'all'
}): Promise<{ items: ReviewComment[] }> {
  const sp = new URLSearchParams()
  if (params.channel) sp.set('channel', params.channel)
  if (params.chatID) sp.set('chat_id', params.chatID)
  if (params.targetType) sp.set('target_type', params.targetType)
  if (params.targetID) sp.set('target_id', params.targetID)
  if (params.status) sp.set('status', params.status)
  const qs = sp.toString()
  const res = await backendFetch(`/api/review-comments${qs ? `?${qs}` : ''}`, {
    credentials: 'include',
  })
  return unwrapJSON(res)
}

export async function createReviewComment(input: {
  channel: string
  chat_id: string
  target_type: ReviewCommentTargetType
  target_id: string
  target_version?: number
  file_path?: string
  anchor_type: ReviewCommentAnchorType
  anchor: ReviewCommentAnchor
  body: string
}): Promise<{ comment: ReviewComment }> {
  const res = await backendFetch('/api/review-comments', {
    method: 'POST',
    credentials: 'include',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
  return unwrapJSON(res)
}

export async function updateReviewComment(
  commentID: string,
  patch: { body?: string; status?: string },
): Promise<{ comment: ReviewComment }> {
  const res = await backendFetch(`/api/review-comments/${encodeURIComponent(commentID)}`, {
    method: 'PATCH',
    credentials: 'include',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(patch),
  })
  return unwrapJSON(res)
}

export async function deleteReviewComment(commentID: string): Promise<{ deleted_id: string }> {
  const res = await backendFetch(`/api/review-comments/${encodeURIComponent(commentID)}`, {
    method: 'DELETE',
    credentials: 'include',
  })
  return unwrapJSON(res)
}

export async function submitReviewComments(input: {
  channel: string
  chat_id: string
  target_type?: ReviewCommentTargetType
  target_id?: string
  ids?: string[]
  summary?: string
}): Promise<{
  batch_id?: string
  submitted: ReviewComment[]
  dispatched: boolean
  dispatch_error?: string
}> {
  const res = await backendFetch('/api/review-comments/submit', {
    method: 'POST',
    credentials: 'include',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
  return unwrapJSON(res)
}
