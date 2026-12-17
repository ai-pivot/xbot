/**
 * turnArtifactSummary — Extracts and deduplicates WriteArtifact deliverables
 * published during an assistant turn (mirroring turnDiffSummary.ts):
 *   - Live / un-folded turns: parsed directly from iteration WriteArtifact tools
 *   - Folded / historical turns: falls back to backend `message.artifacts`
 *   - Enriched with live `SessionArtifact` state (latest version, H1 title,
 *     review_status, draft_comment_count, deleted detection).
 */
import type { ArtifactKind, SessionArtifact } from '@/interactions/types'
import type { TurnArtifactRef, WebIteration, WebToolProgress } from '@/types/shared'

const WRITE_ARTIFACT_SUMMARY_RE =
  /Artifact published \(id=([^,\s)]+),\s*slug=([^,\s)]+),\s*file=(.+?),\s*kind=([^,\s)]+),\s*version=v(\d+),\s*request_feedback=(true|false)\)/

export interface ResolvedTurnArtifact {
  /** Stable React list key. */
  key: string
  /** Artifact ID usable for opening ArtifactPanel (empty only if unresolvable). */
  id: string
  slug: string
  title: string
  summary: string
  fileName: string
  kind: ArtifactKind | string
  /** Version written during this turn (0 if unknown). */
  turnVersion: number
  /** Latest version currently on disk (may be > turnVersion if updated in a later turn). */
  latestVersion: number
  requestFeedback: boolean
  reviewStatus: 'none' | 'waiting' | 'proceeded' | 'commented' | string
  draftCommentCount: number
  sizeBytes?: number
  /** True only when live session list is loaded and this artifact no longer exists. */
  deleted: boolean
}

function inferKindFromFileName(fileName: string | undefined): ArtifactKind | string {
  if (!fileName) return 'file'
  const ext = fileName.split('.').pop()?.toLowerCase() ?? ''
  switch (ext) {
    case 'md':
    case 'markdown':
    case 'mdx':
      return 'markdown'
    case 'png':
    case 'jpg':
    case 'jpeg':
    case 'gif':
    case 'webp':
    case 'bmp':
    case 'avif':
      return 'image'
    case 'html':
    case 'htm':
      return 'html'
    case 'svg':
      return 'svg'
    case 'csv':
    case 'tsv':
      return 'csv'
    case 'pdf':
      return 'pdf'
    case 'mp3':
    case 'wav':
    case 'ogg':
    case 'm4a':
    case 'flac':
      return 'audio'
    case 'mp4':
    case 'webm':
    case 'mov':
      return 'video'
    case 'ts':
    case 'tsx':
    case 'js':
    case 'jsx':
    case 'go':
    case 'py':
    case 'rs':
    case 'json':
    case 'yaml':
    case 'yml':
    case 'toml':
    case 'sh':
    case 'sql':
    case 'css':
    case 'c':
    case 'cpp':
    case 'cu':
    case 'h':
    case 'java':
      return 'code'
    default:
      return 'file'
  }
}

function parseArgsJSON(raw: string | undefined): Record<string, unknown> | null {
  if (!raw) return null
  const trimmed = raw.trim()
  if (!trimmed.startsWith('{')) return null
  try {
    const parsed: unknown = JSON.parse(trimmed)
    return parsed && typeof parsed === 'object' && !Array.isArray(parsed)
      ? (parsed as Record<string, unknown>)
      : null
  } catch {
    return null
  }
}

function strField(obj: Record<string, unknown> | null, key: string): string {
  if (!obj) return ''
  const v = obj[key]
  return typeof v === 'string' ? v.trim() : ''
}

/**
 * Parse a single WriteArtifact tool call (live or un-folded) into a TurnArtifactRef.
 * Returns null if the tool is not WriteArtifact, failed/cancelled, or carries no identity.
 */
export function parseWriteArtifactTool(tool: WebToolProgress): TurnArtifactRef | null {
  if (tool.name !== 'WriteArtifact') return null
  const status = (tool.status || '').toLowerCase()
  if (status === 'error' || status === 'killed' || status === 'aborted' || status === 'cancelled') {
    return null
  }

  const ref: TurnArtifactRef = {}
  const summary = tool.summary ?? ''
  const match = WRITE_ARTIFACT_SUMMARY_RE.exec(summary)
  if (match) {
    ref.id = match[1].trim()
    ref.slug = match[2].trim()
    ref.file_name = match[3].trim()
    ref.kind = match[4].trim()
    const v = Number.parseInt(match[5], 10)
    if (Number.isFinite(v) && v > 0) ref.version = v
    ref.request_feedback = match[6] === 'true'
  }

  const args = parseArgsJSON(tool.args)
  if (args) {
    if (!ref.slug) ref.slug = strField(args, 'slug') || undefined
    if (!ref.file_name) ref.file_name = strField(args, 'file_name') || undefined
    const title = strField(args, 'title')
    if (title) ref.title = title
    const desc = strField(args, 'summary')
    if (desc) ref.summary = desc
    if (!ref.request_feedback && args.request_feedback === true) {
      ref.request_feedback = true
    }
  }

  // Fallback for folded/label-only tools: extract clean title from "WriteArtifact: <title>"
  if (!ref.title && tool.label) {
    const sepIdx = tool.label.indexOf(': ')
    if (sepIdx >= 0) {
      const candidate = tool.label.slice(sepIdx + 2).trim()
      if (candidate && !candidate.startsWith('{')) {
        ref.title = candidate
      }
    }
  }

  if (!ref.id && !ref.slug && !ref.file_name && !ref.title) {
    return null
  }
  if (!ref.title) {
    ref.title = ref.file_name || ref.slug
  }
  return ref
}

/**
 * Extract a clean display title for the WriteArtifact tool pill (never raw JSON).
 */
export function formatWriteArtifactPillParam(tool: WebToolProgress): string {
  const parsed = parseWriteArtifactTool(tool)
  if (!parsed) return ''
  const label = parsed.title || parsed.file_name || parsed.slug || ''
  if (!label) return ''
  return parsed.version && parsed.version > 0 ? `${label} · v${parsed.version}` : label
}

/**
 * Aggregate all WriteArtifact deliverables for a turn, merging with live
 * SessionArtifact metadata from the interactions store.
 */
export function aggregateTurnArtifacts(
  iterations: readonly WebIteration[] | undefined,
  fallbackArtifacts?: readonly TurnArtifactRef[] | undefined,
  liveArtifacts?: readonly SessionArtifact[] | undefined,
  liveLoaded = false,
): ResolvedTurnArtifact[] {
  const rawRefs: TurnArtifactRef[] = []

  if (iterations && iterations.length > 0) {
    for (const iter of iterations) {
      for (const tool of iter.tools ?? []) {
        if (tool.name !== 'WriteArtifact') continue
        // Only surface completed WriteArtifact calls as turn deliverables;
        // ignore still-running/pending calls (they show in the live tool pill).
        const status = (tool.status || '').toLowerCase()
        if (status === 'running' || status === 'executing' || status === 'pending' || status === 'generating') {
          continue
        }
        const parsed = parseWriteArtifactTool(tool)
        if (parsed && (parsed.id || parsed.slug || parsed.file_name)) {
          rawRefs.push(parsed)
        }
      }
    }
  }

  // Folded historical turns strip tool summary/args — fall back to backend-extracted refs.
  const sourceRefs =
    rawRefs.length > 0 && rawRefs.some((r) => Boolean(r.id || r.slug))
      ? rawRefs
      : fallbackArtifacts && fallbackArtifacts.length > 0
        ? [...fallbackArtifacts]
        : rawRefs

  if (sourceRefs.length === 0) return []

  // Deduplicate by id / slug / file_name, preserving chronological first-seen order
  // while keeping the latest version & metadata written in this turn.
  const order: string[] = []
  const byKey = new Map<string, TurnArtifactRef>()

  for (const r of sourceRefs) {
    const key = r.id ? `id:${r.id}` : r.slug ? `slug:${r.slug}` : r.file_name ? `file:${r.file_name}` : `title:${r.title ?? ''}`
    const existing = byKey.get(key)
    if (existing) {
      if (r.id) existing.id = r.id
      if (r.slug) existing.slug = r.slug
      if (r.title) existing.title = r.title
      if (r.summary) existing.summary = r.summary
      if (r.file_name) existing.file_name = r.file_name
      if (r.kind) existing.kind = r.kind
      if ((r.version ?? 0) > (existing.version ?? 0)) existing.version = r.version
      existing.request_feedback = Boolean(r.request_feedback)
    } else {
      byKey.set(key, { ...r })
      order.push(key)
    }
  }

  const liveById = new Map<string, SessionArtifact>()
  const liveBySlug = new Map<string, SessionArtifact>()
  const liveByTitle = new Map<string, SessionArtifact>()
  for (const a of liveArtifacts ?? []) {
    if (a.id) liveById.set(a.id, a)
    if (a.slug) liveBySlug.set(a.slug, a)
    if (a.title) liveByTitle.set(a.title, a)
  }

  const out: ResolvedTurnArtifact[] = []
  for (const key of order) {
    const ref = byKey.get(key)!
    const live =
      (ref.id ? liveById.get(ref.id) : undefined) ??
      (ref.slug ? liveBySlug.get(ref.slug) : undefined) ??
      (ref.title ? liveByTitle.get(ref.title) : undefined)

    const id = live?.id || ref.id || ''
    const slug = live?.slug || ref.slug || ''
    const fileName = live?.file_name || ref.file_name || ''
    const title = live?.title || ref.title || fileName || slug || 'Artifact'
    const summary = ref.summary || live?.summary || ''
    const kind = live?.kind || ref.kind || inferKindFromFileName(fileName)
    const turnVersion = ref.version ?? 0
    const latestVersion = live?.version ?? turnVersion
    const requestFeedback = live ? live.request_feedback : Boolean(ref.request_feedback)
    const reviewStatus = live?.review_status ?? (requestFeedback ? 'waiting' : 'none')
    const draftCommentCount = live?.draft_comment_count ?? 0
    const deleted = Boolean(liveLoaded && !live && (ref.id || ref.slug))

    out.push({
      key: id || key,
      id,
      slug,
      title,
      summary,
      fileName,
      kind,
      turnVersion,
      latestVersion,
      requestFeedback,
      reviewStatus,
      draftCommentCount,
      sizeBytes: live?.size_bytes,
      deleted,
    })
  }
  return out
}
