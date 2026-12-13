/**
 * Safe parsing and serialization helpers for chat `<media .../>` and legacy
 * `<file .../>` attachment tags outside Markdown code blocks / code spans.
 */

export type RichMediaKind = 'video' | 'audio' | 'pdf' | 'file'

export interface MediaTagSpec {
  tag: 'media' | 'file'
  kind: RichMediaKind
  name: string
  url: string
  mime?: string
  size?: number
  durationSec?: number
}

export type ContentSegment =
  | { type: 'markdown'; text: string }
  | { type: 'media'; media: MediaTagSpec }

const ATTR_RE = /([a-zA-Z_][a-zA-Z0-9_-]*)\s*=\s*(?:"([^"]*)"|'([^']*)')/g
const TAG_RE = /<(media|file)\s+([^>]*?)\s*\/?>/gi

function unescapeAttr(value: string): string {
  return value
    .replace(/&quot;/g, '"')
    .replace(/&#39;/g, "'")
    .replace(/&lt;/g, '<')
    .replace(/&gt;/g, '>')
    .replace(/&amp;/g, '&')
}

export function isSafeMediaUrl(rawUrl: string): boolean {
  const url = rawUrl.trim()
  if (!url) return false
  if (url.startsWith('/api/files/download') || url.startsWith('/api/') || url.startsWith('/s/')) return true
  if (url.startsWith('blob:')) return true
  try {
    const parsed = new URL(url)
    return parsed.protocol === 'https:' || parsed.protocol === 'http:'
  } catch {
    return false
  }
}

export function extractUploadKeyFromUrl(rawUrl: string): string | null {
  const idx = rawUrl.indexOf('?')
  if (idx < 0) return null
  try {
    const params = new URLSearchParams(rawUrl.slice(idx + 1))
    return params.get('key')
  } catch {
    return null
  }
}

export function inferMediaKind(rawKind: string | undefined, mime: string | undefined, name: string): RichMediaKind {
  const k = (rawKind || '').toLowerCase()
  if (k === 'video' || k === 'audio' || k === 'pdf' || k === 'file') return k
  const m = (mime || '').toLowerCase()
  if (m.startsWith('video/') || /\.(mp4|webm|mov|mkv|avi|m4v|ogv)$/i.test(name)) return 'video'
  if (m.startsWith('audio/') || /\.(mp3|wav|flac|ogg|m4a|aac|opus|weba)$/i.test(name)) return 'audio'
  if (m === 'application/pdf' || /\.pdf$/i.test(name)) return 'pdf'
  return 'file'
}

export function formatMediaSize(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return ''
  if (bytes >= 1024 * 1024 * 1024) return `${(bytes / (1024 * 1024 * 1024)).toFixed(1)} GB`
  if (bytes >= 1024 * 1024) return `${(bytes / (1024 * 1024)).toFixed(bytes >= 10 * 1024 * 1024 ? 0 : 1)} MB`
  if (bytes >= 1024) return `${Math.round(bytes / 1024)} KB`
  return `${bytes} B`
}

function parseTagAttributes(attrText: string): Record<string, string> {
  const attrs: Record<string, string> = {}
  ATTR_RE.lastIndex = 0
  let match: RegExpExecArray | null
  while ((match = ATTR_RE.exec(attrText)) !== null) {
    attrs[match[1].toLowerCase()] = unescapeAttr(match[2] ?? match[3] ?? '')
  }
  return attrs
}

interface ProtectedSpan {
  start: number
  end: number
}

/** Find fenced code blocks and inline backtick spans so tags inside code stay literal markdown. */
function findCodeSpans(src: string): ProtectedSpan[] {
  const spans: ProtectedSpan[] = []
  let i = 0
  const n = src.length

  while (i < n) {
    // Check line-start fenced code blocks (``` or ~~~)
    if (i === 0 || src[i - 1] === '\n') {
      let lineStart = i
      while (lineStart < n && (src[lineStart] === ' ' || src[lineStart] === '\t')) lineStart++
      const fenceChar = src[lineStart]
      if (fenceChar === '`' || fenceChar === '~') {
        let len = 0
        while (lineStart + len < n && src[lineStart + len] === fenceChar) len++
        if (len >= 3) {
          const fence = fenceChar.repeat(len)
          const closeIdx = src.indexOf(`\n${fence}`, lineStart + len)
          if (closeIdx >= 0) {
            const lineEnd = src.indexOf('\n', closeIdx + 1)
            const end = lineEnd >= 0 ? lineEnd + 1 : n
            spans.push({ start: i, end })
            i = end
            continue
          }
          spans.push({ start: i, end: n })
          break
        }
      }
    }

    // Check inline code spans (`...`)
    if (src[i] === '`') {
      let ticks = 0
      while (i + ticks < n && src[i + ticks] === '`') ticks++
      const closer = '`'.repeat(ticks)
      const closeIdx = src.indexOf(closer, i + ticks)
      if (closeIdx >= 0) {
        spans.push({ start: i, end: closeIdx + ticks })
        i = closeIdx + ticks
        continue
      }
      i += ticks
      continue
    }

    i++
  }

  return spans
}

function isInsideProtectedSpan(pos: number, spans: ProtectedSpan[]): boolean {
  for (const s of spans) {
    if (pos >= s.start && pos < s.end) return true
    if (s.start > pos) break
  }
  return false
}

/**
 * Parse `<media .../>` and `<file .../>` tags outside code into ordered segments,
 * safely ignoring unsafe URLs and deduplicating redundant `<file>` tags that
 * duplicate an explicit `<media>` tag in the same message.
 */
export function parseMediaSegments(rawContent: string): ContentSegment[] {
  if (!rawContent || (!rawContent.includes('<media') && !rawContent.includes('<file'))) {
    return [{ type: 'markdown', text: rawContent }]
  }

  const protectedSpans = findCodeSpans(rawContent)
  const rawMatches: Array<{ start: number; end: number; media: MediaTagSpec }> = []
  TAG_RE.lastIndex = 0
  let m: RegExpExecArray | null
  while ((m = TAG_RE.exec(rawContent)) !== null) {
    if (isInsideProtectedSpan(m.index, protectedSpans)) continue
    const tag = m[1].toLowerCase() as 'media' | 'file'
    const attrs = parseTagAttributes(m[2])
    const url = attrs.url ?? ''
    if (!url || !isSafeMediaUrl(url)) continue
    const name = attrs.name || 'attachment'
    const mime = attrs.mime
    const sizeNum = attrs.size ? Number(attrs.size) : undefined
    const durNum = attrs.duration ? Number(attrs.duration) : attrs.duration_sec ? Number(attrs.duration_sec) : undefined
    const kind = tag === 'media'
      ? inferMediaKind(attrs.kind, mime, name)
      : inferMediaKind(undefined, mime, name)

    rawMatches.push({
      start: m.index,
      end: m.index + m[0].length,
      media: {
        tag,
        kind,
        name,
        url,
        mime,
        size: sizeNum !== undefined && Number.isFinite(sizeNum) ? sizeNum : undefined,
        durationSec: durNum !== undefined && Number.isFinite(durNum) ? durNum : undefined,
      },
    })
  }

  if (rawMatches.length === 0) {
    return [{ type: 'markdown', text: rawContent }]
  }

  // Track explicit <media> keys & names so a trailing <file> appended by backend
  // upload_keys fallback is omitted instead of rendering twice.
  const explicitKeys = new Set<string>()
  const explicitNames = new Set<string>()
  for (const item of rawMatches) {
    if (item.media.tag === 'media') {
      const key = extractUploadKeyFromUrl(item.media.url)
      if (key) explicitKeys.add(key)
      explicitNames.add(item.media.name)
    }
  }

  const segments: ContentSegment[] = []
  let cursor = 0
  for (const item of rawMatches) {
    const isDuplicateFile =
      item.media.tag === 'file' &&
      ((() => {
        const k = extractUploadKeyFromUrl(item.media.url)
        return Boolean(k && explicitKeys.has(k))
      })() ||
        explicitNames.has(item.media.name))

    if (item.start > cursor) {
      const textChunk = rawContent.slice(cursor, item.start).trim()
      if (textChunk) segments.push({ type: 'markdown', text: textChunk })
    }
    if (!isDuplicateFile) {
      segments.push({ type: 'media', media: item.media })
    }
    cursor = item.end
  }

  if (cursor < rawContent.length) {
    const tail = rawContent.slice(cursor).trim()
    if (tail) segments.push({ type: 'markdown', text: tail })
  }

  return segments.length > 0 ? segments : [{ type: 'markdown', text: rawContent }]
}
