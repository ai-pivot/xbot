import hljs from 'highlight.js/lib/core'
import bash from 'highlight.js/lib/languages/bash'
import cpp from 'highlight.js/lib/languages/cpp'
import css from 'highlight.js/lib/languages/css'
import go from 'highlight.js/lib/languages/go'
import java from 'highlight.js/lib/languages/java'
import javascript from 'highlight.js/lib/languages/javascript'
import json from 'highlight.js/lib/languages/json'
import markdown from 'highlight.js/lib/languages/markdown'
import python from 'highlight.js/lib/languages/python'
import rust from 'highlight.js/lib/languages/rust'
import sql from 'highlight.js/lib/languages/sql'
import typescript from 'highlight.js/lib/languages/typescript'
import xml from 'highlight.js/lib/languages/xml'
import yaml from 'highlight.js/lib/languages/yaml'

import { backendFetch } from '@/lib/api'

let hljsRegistered = false
function ensureHljsRegistered() {
  if (hljsRegistered) return
  hljsRegistered = true
  hljs.registerLanguage('go', go)
  hljs.registerLanguage('typescript', typescript)
  hljs.registerLanguage('javascript', javascript)
  hljs.registerLanguage('python', python)
  hljs.registerLanguage('rust', rust)
  hljs.registerLanguage('json', json)
  hljs.registerLanguage('yaml', yaml)
  hljs.registerLanguage('bash', bash)
  hljs.registerLanguage('css', css)
  hljs.registerLanguage('xml', xml)
  hljs.registerLanguage('markdown', markdown)
  hljs.registerLanguage('sql', sql)
  hljs.registerLanguage('cpp', cpp)
  hljs.registerLanguage('java', java)
}

const EXT_LANG_MAP: Record<string, string> = {
  go: 'go',
  ts: 'typescript',
  tsx: 'typescript',
  ets: 'typescript',
  js: 'javascript',
  jsx: 'javascript',
  mjs: 'javascript',
  cjs: 'javascript',
  py: 'python',
  rs: 'rust',
  json: 'json',
  json5: 'json',
  yml: 'yaml',
  yaml: 'yaml',
  sh: 'bash',
  bash: 'bash',
  zsh: 'bash',
  css: 'css',
  scss: 'css',
  html: 'xml',
  htm: 'xml',
  svg: 'xml',
  xml: 'xml',
  md: 'markdown',
  sql: 'sql',
  c: 'cpp',
  cc: 'cpp',
  cpp: 'cpp',
  h: 'cpp',
  hpp: 'cpp',
  cu: 'cpp',
  cuh: 'cpp',
  java: 'java',
}

export function detectLanguageFromPath(filePath?: string): string | undefined {
  if (!filePath) return undefined
  const base = filePath.split('/').pop() || ''
  const dot = base.lastIndexOf('.')
  if (dot < 0 || dot === base.length - 1) return undefined
  return EXT_LANG_MAP[base.slice(dot + 1).toLowerCase()]
}

export function highlightCodeLine(text: string, lang?: string): string | null {
  if (!lang || !text || text.length > 1000) return null
  ensureHljsRegistered()
  try {
    return hljs.highlight(text, { language: lang, ignoreIllegals: true }).value
  } catch {
    return null
  }
}

export interface WordDiffSegment {
  text: string
  changed: boolean
}

/**
 * Pure-JS word/token-level intra-line diff between a deleted line and its paired
 * added line. Splits on identifier/punctuation boundaries and uses common prefix
 * + common suffix trimming for O(n) zero-overhead highlights.
 */
export function computeWordDiff(oldLine: string, newLine: string): {
  oldParts: WordDiffSegment[]
  newParts: WordDiffSegment[]
} {
  if (oldLine === newLine) {
    return {
      oldParts: [{ text: oldLine, changed: false }],
      newParts: [{ text: newLine, changed: false }],
    }
  }
  const tokenize = (s: string) => s.match(/\w+|\s+|[^\w\s]+/g) ?? []
  const a = tokenize(oldLine)
  const b = tokenize(newLine)

  let prefix = 0
  const minLen = Math.min(a.length, b.length)
  while (prefix < minLen && a[prefix] === b[prefix]) {
    prefix++
  }

  let suffix = 0
  while (
    suffix < minLen - prefix &&
    a[a.length - 1 - suffix] === b[b.length - 1 - suffix]
  ) {
    suffix++
  }

  const build = (tokens: string[]): WordDiffSegment[] => {
    const out: WordDiffSegment[] = []
    if (prefix > 0) {
      out.push({ text: tokens.slice(0, prefix).join(''), changed: false })
    }
    const midEnd = tokens.length - suffix
    if (midEnd > prefix) {
      out.push({ text: tokens.slice(prefix, midEnd).join(''), changed: true })
    }
    if (suffix > 0) {
      out.push({ text: tokens.slice(midEnd).join(''), changed: false })
    }
    return out
  }

  return { oldParts: build(a), newParts: build(b) }
}

export interface RevertTurnDiffParams {
  channel: string
  chatID: string
  turnID: number
  path: string
  oldStart?: number
  oldCount?: number
  newStart?: number
  newCount?: number
  hunkLines?: string[]
}

export async function revertTurnDiff(params: RevertTurnDiffParams): Promise<{ ok: boolean; error?: string }> {
  const res = await backendFetch('/api/turn-diff/revert', {
    method: 'POST',
    credentials: 'include',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      channel: params.channel || 'web',
      chat_id: params.chatID,
      turn_id: params.turnID,
      path: params.path,
      old_start: params.oldStart,
      old_count: params.oldCount,
      new_start: params.newStart,
      new_count: params.newCount,
      hunk_lines: params.hunkLines,
    }),
  })
  if (!res.ok) {
    let msg = `HTTP ${res.status}`
    try {
      const data = (await res.json()) as { error?: string }
      if (data?.error) msg = data.error
    } catch {
      // ignore
    }
    return { ok: false, error: msg }
  }
  return { ok: true }
}
