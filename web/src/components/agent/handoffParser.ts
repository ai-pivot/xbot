/**
 * handoffParser — parses Compaction v3 `# Session Handoff` documents (as well
 * as legacy `[Compacted context]` summaries) into structured sections,
 * metadata, epistemic status tags, codebase tags, and offload recall handles.
 */

export type HandoffSectionKind =
  | 'goal'
  | 'constraints'
  | 'progress'
  | 'files'
  | 'next'
  | 'runtime'
  | 'other'

export type HandoffItemTag =
  | 'done/verified'
  | 'done/unverified'
  | 'in-progress'
  | 'blocked'
  | 'paused'
  | 'pending'
  | 'modified'
  | 'read'
  | 'searched'
  | ''

export interface HandoffBulletItem {
  tag: HandoffItemTag
  text: string
  indent: number
  offloadIds: string[]
}

export interface HandoffSection {
  id: string
  heading: string
  kind: HandoffSectionKind
  body: string
  items: HandoffBulletItem[]
}

export interface HandoffStats {
  verified: number
  unverified: number
  inProgress: number
  blocked: number
  paused: number
  pending: number
  modified: number
  read: number
  searched: number
  offloads: number
}

export interface ParsedHandoff {
  isHandoff: boolean
  title: string
  rawBody: string
  filePath: string
  fileName: string
  sessionId: string
  createdAt: string
  selfContained: boolean
  sections: HandoffSection[]
  stats: HandoffStats
}

const KNOWN_TAGS: readonly HandoffItemTag[] = [
  'done/verified',
  'done/unverified',
  'in-progress',
  'blocked',
  'paused',
  'pending',
  'modified',
  'read',
  'searched',
]

const OFFLOAD_ID_RE = /offload:(ol_[a-f0-9]+)/g

function classifySectionKind(heading: string): HandoffSectionKind {
  const lower = heading.trim().toLowerCase()
  if (lower.includes('goal') && lower.includes('request')) return 'goal'
  if (lower.includes('constraint') || lower.includes('decision')) return 'constraints'
  if (lower.includes('progress') || lower.includes('status')) return 'progress'
  if (lower.includes('file') || lower.includes('codebase')) return 'files'
  if (lower.includes('next action') || lower.includes('next step')) return 'next'
  if (lower.includes('live runtime state') || lower.includes('host-verified')) return 'runtime'
  return 'other'
}

function slugifySection(heading: string, idx: number): string {
  const base = heading
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
  return base || `section-${idx + 1}`
}

function extractBaseName(filePath: string): string {
  const trimmed = filePath.trim()
  if (!trimmed) return ''
  const parts = trimmed.split(/[/\\]/)
  return parts[parts.length - 1] || trimmed
}

function extractOffloadIds(text: string): string[] {
  const ids: string[] = []
  const seen = new Set<string>()
  let m: RegExpExecArray | null
  OFFLOAD_ID_RE.lastIndex = 0
  while ((m = OFFLOAD_ID_RE.exec(text)) !== null) {
    if (!seen.has(m[1])) {
      seen.add(m[1])
      ids.push(m[1])
    }
  }
  return ids
}

function parseBulletTag(rawText: string): { tag: HandoffItemTag; text: string } {
  const trimmed = rawText.trim()
  // Support `[tag] ...` or `` `[tag]` ... ``
  const unwrapped = trimmed.startsWith('`[')
    ? trimmed.replace(/^`\[([^\]]+)\]`\s*/, '[$1] ')
    : trimmed
  if (unwrapped.startsWith('[')) {
    const closeIdx = unwrapped.indexOf(']')
    if (closeIdx > 1) {
      const candidate = unwrapped.slice(1, closeIdx).trim().toLowerCase() as HandoffItemTag
      if (KNOWN_TAGS.includes(candidate)) {
        return {
          tag: candidate,
          text: unwrapped.slice(closeIdx + 1).trim(),
        }
      }
    }
  }
  return { tag: '', text: trimmed }
}

function parseSectionItems(body: string): HandoffBulletItem[] {
  const lines = body.split('\n')
  const items: HandoffBulletItem[] = []
  for (const line of lines) {
    if (!line.trim()) continue
    const bulletMatch = /^(\s*)(?:[-*+]|\d+\.)\s+(.*)$/.exec(line)
    if (bulletMatch) {
      const indent = Math.min(2, Math.floor(bulletMatch[1].length / 2))
      const { tag, text } = parseBulletTag(bulletMatch[2])
      if (text === '(none)' && !tag) continue
      items.push({
        tag,
        text,
        indent,
        offloadIds: extractOffloadIds(bulletMatch[2]),
      })
    } else if (items.length > 0 && /^\s{2,}\S/.test(line)) {
      const prev = items[items.length - 1]
      prev.text = `${prev.text}\n${line.trim()}`
      for (const id of extractOffloadIds(line)) {
        if (!prev.offloadIds.includes(id)) prev.offloadIds.push(id)
      }
    } else {
      const trimmed = line.trim()
      if (trimmed === '(none)') continue
      items.push({
        tag: '',
        text: trimmed,
        indent: 0,
        offloadIds: extractOffloadIds(trimmed),
      })
    }
  }
  return items
}

/** Strip optional `[Compacted context]` marker line and parse handoff structure. */
export function parseHandoffDocument(content: string | undefined): ParsedHandoff {
  const c = content ?? ''
  const trimmed = c.trimStart()
  let title = '[Compacted context]'
  let rawBody = trimmed
  if (trimmed.startsWith('[Compacted context]')) {
    const firstLineEnd = trimmed.indexOf('\n')
    title = firstLineEnd === -1 ? trimmed : trimmed.slice(0, firstLineEnd).trim()
    rawBody = firstLineEnd === -1 ? '' : trimmed.slice(firstLineEnd + 1).trim()
  }

  const stats: HandoffStats = {
    verified: 0,
    unverified: 0,
    inProgress: 0,
    blocked: 0,
    paused: 0,
    pending: 0,
    modified: 0,
    read: 0,
    searched: 0,
    offloads: 0,
  }

  const isHandoff = /^#\s+Session Handoff\b/m.test(rawBody)
  const lines = rawBody.split('\n')

  let filePath = ''
  let sessionId = ''
  let createdAt = ''
  let selfContained = false

  const sections: HandoffSection[] = []
  let currentHeading = ''
  let currentLines: string[] = []
  let inCodeFence = false

  const flushSection = () => {
    if (!currentHeading) return
    const body = currentLines.join('\n').trim()
    const items = parseSectionItems(body)
    const kind = classifySectionKind(currentHeading)
    sections.push({
      id: slugifySection(currentHeading, sections.length),
      heading: currentHeading,
      kind,
      body,
      items,
    })
    currentHeading = ''
    currentLines = []
  }

  for (const line of lines) {
    const t = line.trim()
    if (t.startsWith('```')) {
      inCodeFence = !inCodeFence
    }
    if (!inCodeFence && !currentHeading) {
      if (/^#\s+Session Handoff\b/.test(t)) {
        continue
      }
      if (t.startsWith('>')) {
        const meta = t.slice(1).trim()
        if (meta.startsWith('Handoff file:')) {
          filePath = meta.slice('Handoff file:'.length).trim()
          continue
        }
        if (meta.startsWith('Session:')) {
          sessionId = meta.slice('Session:'.length).trim()
          continue
        }
        if (meta.startsWith('Created:')) {
          createdAt = meta.slice('Created:'.length).trim()
          continue
        }
        if (meta.toLowerCase().startsWith('self-contained:')) {
          selfContained = true
          continue
        }
      }
    }
    if (!inCodeFence && /^##\s+/.test(t)) {
      flushSection()
      currentHeading = t.replace(/^##\s+/, '').trim()
      continue
    }
    if (currentHeading) {
      currentLines.push(line)
    }
  }
  flushSection()

  const offloadSet = new Set<string>()
  for (const id of extractOffloadIds(rawBody)) offloadSet.add(id)
  stats.offloads = offloadSet.size

  for (const sec of sections) {
    for (const item of sec.items) {
      switch (item.tag) {
        case 'done/verified': stats.verified++; break
        case 'done/unverified': stats.unverified++; break
        case 'in-progress': stats.inProgress++; break
        case 'blocked': stats.blocked++; break
        case 'paused': stats.paused++; break
        case 'pending': stats.pending++; break
        case 'modified': stats.modified++; break
        case 'read': stats.read++; break
        case 'searched': stats.searched++; break
      }
    }
  }

  return {
    isHandoff: isHandoff && sections.length > 0,
    title: title || '[Compacted context]',
    rawBody,
    filePath,
    fileName: extractBaseName(filePath),
    sessionId,
    createdAt,
    selfContained,
    sections,
    stats,
  }
}
