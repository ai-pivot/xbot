import type { ReactNode } from 'react'
import type { WebToolProgress } from '@/types/shared'

export interface FileLangMeta {
  id: string
  tag: string
  color: string
  bg: string
}

const FILE_EXT_META: Record<string, FileLangMeta> = {
  py: { id: 'python', tag: 'PY', color: '#3776AB', bg: 'rgba(55,118,171,0.16)' },
  pyi: { id: 'python', tag: 'PY', color: '#3776AB', bg: 'rgba(55,118,171,0.16)' },
  rs: { id: 'rust', tag: 'RS', color: '#DEA584', bg: 'rgba(222,165,132,0.18)' },
  go: { id: 'go', tag: 'GO', color: '#00ADD8', bg: 'rgba(0,173,216,0.16)' },
  ts: { id: 'ts', tag: 'TS', color: '#3178C6', bg: 'rgba(49,120,198,0.18)' },
  tsx: { id: 'tsx', tag: 'TS', color: '#3178C6', bg: 'rgba(49,120,198,0.18)' },
  js: { id: 'js', tag: 'JS', color: '#EAB308', bg: 'rgba(234,179,8,0.18)' },
  jsx: { id: 'jsx', tag: 'JS', color: '#EAB308', bg: 'rgba(234,179,8,0.18)' },
  mjs: { id: 'js', tag: 'JS', color: '#EAB308', bg: 'rgba(234,179,8,0.18)' },
  cjs: { id: 'js', tag: 'JS', color: '#EAB308', bg: 'rgba(234,179,8,0.18)' },
  ets: { id: 'arkts', tag: 'ETS', color: '#0A59F7', bg: 'rgba(10,89,247,0.18)' },
  cu: { id: 'cuda', tag: 'CU', color: '#76B900', bg: 'rgba(118,185,0,0.18)' },
  cuh: { id: 'cuda', tag: 'CU', color: '#76B900', bg: 'rgba(118,185,0,0.18)' },
  cpp: { id: 'cpp', tag: 'C++', color: '#00599C', bg: 'rgba(0,89,156,0.18)' },
  cc: { id: 'cpp', tag: 'C++', color: '#00599C', bg: 'rgba(0,89,156,0.18)' },
  cxx: { id: 'cpp', tag: 'C++', color: '#00599C', bg: 'rgba(0,89,156,0.18)' },
  hpp: { id: 'cpp', tag: 'C++', color: '#00599C', bg: 'rgba(0,89,156,0.18)' },
  c: { id: 'c', tag: 'C', color: '#64748B', bg: 'rgba(100,116,139,0.18)' },
  h: { id: 'c', tag: 'H', color: '#64748B', bg: 'rgba(100,116,139,0.18)' },
  sh: { id: 'shell', tag: 'SH', color: '#4EAA25', bg: 'rgba(78,170,37,0.18)' },
  bash: { id: 'shell', tag: 'SH', color: '#4EAA25', bg: 'rgba(78,170,37,0.18)' },
  zsh: { id: 'shell', tag: 'SH', color: '#4EAA25', bg: 'rgba(78,170,37,0.18)' },
  json: { id: 'json', tag: '{}', color: '#F59E0B', bg: 'rgba(245,158,11,0.16)' },
  jsonl: { id: 'json', tag: '{}', color: '#F59E0B', bg: 'rgba(245,158,11,0.16)' },
  md: { id: 'markdown', tag: 'MD', color: '#94A3B8', bg: 'rgba(148,163,184,0.18)' },
  mdx: { id: 'markdown', tag: 'MD', color: '#94A3B8', bg: 'rgba(148,163,184,0.18)' },
  yml: { id: 'yaml', tag: 'YML', color: '#CB171E', bg: 'rgba(203,23,30,0.16)' },
  yaml: { id: 'yaml', tag: 'YML', color: '#CB171E', bg: 'rgba(203,23,30,0.16)' },
  toml: { id: 'toml', tag: 'TML', color: '#9C4121', bg: 'rgba(156,65,33,0.16)' },
  sql: { id: 'sql', tag: 'SQL', color: '#E38C00', bg: 'rgba(227,140,0,0.16)' },
  css: { id: 'css', tag: 'CSS', color: '#264DE4', bg: 'rgba(38,77,228,0.16)' },
  scss: { id: 'css', tag: 'CSS', color: '#CC6699', bg: 'rgba(204,102,153,0.16)' },
  html: { id: 'html', tag: 'HTM', color: '#E34F26', bg: 'rgba(227,79,38,0.16)' },
  java: { id: 'java', tag: 'JV', color: '#ED8B00', bg: 'rgba(237,139,0,0.16)' },
  kt: { id: 'kotlin', tag: 'KT', color: '#7F52FF', bg: 'rgba(127,82,255,0.16)' },
  swift: { id: 'swift', tag: 'SW', color: '#F05138', bg: 'rgba(240,81,56,0.16)' },
  proto: { id: 'proto', tag: 'PB', color: '#06B6D4', bg: 'rgba(6,182,212,0.16)' },
}

const FILE_PATH_TOOLS = new Set([
  'Read', 'FileReplace', 'FileCreate', 'ApplyPatch', 'Edit', 'Write',
  'ViewImage', 'FileRead', 'Grep', 'Glob',
])

export function getFileLangMeta(filePath: string): FileLangMeta | null {
  if (!filePath) return null
  const clean = filePath.trim().replace(/^["'`]+|["'`]+$/g, '').split(/[?#]/)[0]
  const base = clean.split(/[/\\]/).pop() || ''
  if (!base) return null
  const lower = base.toLowerCase()
  if (lower === 'dockerfile' || lower.startsWith('dockerfile.')) {
    return { id: 'docker', tag: 'DK', color: '#2496ED', bg: 'rgba(36,150,237,0.16)' }
  }
  if (lower === 'makefile') {
    return { id: 'make', tag: 'MK', color: '#64748B', bg: 'rgba(100,116,139,0.18)' }
  }
  const dot = lower.lastIndexOf('.')
  if (dot <= 0 || dot >= lower.length - 1) return null
  const ext = lower.slice(dot + 1)
  return FILE_EXT_META[ext] ?? null
}

/** Extract primary target file path from a tool call (label / args / patch). */
export function extractToolFilePath(tool: WebToolProgress): string {
  if (!FILE_PATH_TOOLS.has(tool.name)) return ''
  // 1. Label after ": " (e.g. "Read: python/sglang/foo.py", "FileReplace: src/app.tsx")
  if (tool.label) {
    const idx = tool.label.indexOf(': ')
    if (idx >= 0) {
      const candidate = tool.label.slice(idx + 2).trim().split(/\s+/)[0]
      if (candidate && getFileLangMeta(candidate)) return candidate
    }
  }
  // 2. JSON args (path / file_path / target_file / patch)
  if (tool.args) {
    try {
      const parsed = JSON.parse(tool.args) as Record<string, unknown>
      for (const key of ['path', 'file_path', 'target_file', 'filename']) {
        const val = parsed[key]
        if (typeof val === 'string' && getFileLangMeta(val)) return val
      }
      const patch = (parsed.patch ?? parsed.input) as string | undefined
      if (typeof patch === 'string') {
        const m = patch.match(/\*\*\* (?:Add|Update|Delete) File:\s*([^\r\n]+)/)
        if (m?.[1] && getFileLangMeta(m[1])) return m[1].trim()
      }
    } catch {
      const m = tool.args.match(/\*\*\* (?:Add|Update|Delete) File:\s*([^\r\n]+)/)
      if (m?.[1] && getFileLangMeta(m[1])) return m[1].trim()
    }
  }
  return ''
}

/**
 * Crisp inline SVG language logo for collapsed tool pills (Antigravity-style).
 * Dedicated vector emblems for Python, Rust, Go, TS, JS, JSON, Shell, Markdown,
 * plus crisp monospace micro-monograms for all other recognized languages.
 */
export function FileLangLogo({ meta }: { meta: FileLangMeta }): ReactNode {
  if (meta.id === 'python') {
    return (
      <svg viewBox="0 0 16 16" className="size-3.5 shrink-0" aria-hidden>
        <path
          d="M7.9 1.5C5.2 1.5 5.4 2.7 5.4 2.7V4h2.6v.4H4.3S2.5 4.2 2.5 7s1.5 2.7 1.5 2.7h.9V8.4s0-1.5 1.5-1.5h2.5s1.4 0 1.4-1.4V3.1s.2-1.6-2.4-1.6zM6.5 2.5a.45.45 0 1 1 0 .9.45.45 0 0 1 0-.9z"
          fill="#3776AB"
        />
        <path
          d="M8.1 14.5c2.7 0 2.5-1.2 2.5-1.2V12H8v-.4h3.7s1.8.2 1.8-2.6-1.5-2.7-1.5-2.7h-.9v1.3s0 1.5-1.5 1.5H7.1s-1.4 0-1.4 1.4v2.4s-.2 1.6 2.4 1.6zm1.4-1a.45.45 0 1 1 0-.9.45.45 0 0 1 0 .9z"
          fill="#FFD43B"
        />
      </svg>
    )
  }
  if (meta.id === 'rust') {
    return (
      <svg viewBox="0 0 16 16" className="size-3.5 shrink-0" aria-hidden>
        <circle cx="8" cy="8" r="5.6" fill="none" stroke="#DEA584" strokeWidth="1.5" strokeDasharray="2.1 1.4" />
        <text x="8" y="10.6" textAnchor="middle" fontSize="7.5" fontWeight="800" fontFamily="monospace" fill="#DEA584">R</text>
      </svg>
    )
  }
  if (meta.id === 'go') {
    return (
      <svg viewBox="0 0 16 16" className="size-3.5 shrink-0" aria-hidden>
        <text x="8" y="11" textAnchor="middle" fontSize="8.5" fontWeight="800" fontFamily="system-ui,sans-serif" fill="#00ADD8">Go</text>
      </svg>
    )
  }
  if (meta.id === 'ts' || meta.id === 'tsx') {
    return (
      <svg viewBox="0 0 16 16" className="size-3.5 shrink-0" aria-hidden>
        <rect x="1.5" y="1.5" width="13" height="13" rx="2.5" fill="#3178C6" />
        <text x="8.2" y="11.3" textAnchor="middle" fontSize="7.4" fontWeight="800" fontFamily="system-ui,sans-serif" fill="#FFFFFF">TS</text>
      </svg>
    )
  }
  if (meta.id === 'js' || meta.id === 'jsx') {
    return (
      <svg viewBox="0 0 16 16" className="size-3.5 shrink-0" aria-hidden>
        <rect x="1.5" y="1.5" width="13" height="13" rx="2.5" fill="#F7DF1E" />
        <text x="8.4" y="11.3" textAnchor="middle" fontSize="7.4" fontWeight="800" fontFamily="system-ui,sans-serif" fill="#1A1A1A">JS</text>
      </svg>
    )
  }
  return (
    <span
      aria-hidden
      className="font-mono text-[8.5px] font-bold leading-none tracking-tighter"
      style={{ color: meta.color }}
    >
      {meta.tag}
    </span>
  )
}
