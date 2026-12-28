/**
 * bgTaskLiveStore — lightweight reactive ring-buffer store for live background
 * task output streams (`bg_task_output` SSE deltas).
 *
 * Powers both:
 *  - MissionStrip's zero-polling 1-line live telemetry ticker
 *  - Live Peek Deck's 2-line real-time mini terminal preview per background task
 */
import { useSyncExternalStore } from 'react'

export interface BgTaskLiveTail {
  /** Recent output tail (capped to 4096 chars). */
  tail: string
  /** Latest non-empty, ANSI-stripped single line for compact tickers. */
  lastLine: string
  /** Last two non-empty, ANSI-stripped lines for Live Peek Deck mini preview. */
  lastTwoLines: string[]
  /** Epoch ms when the last delta arrived. */
  updatedAt: number
}

const MAX_TAIL_CHARS = 4096
// eslint-disable-next-line no-control-regex
const ANSI_ESCAPE_RE = /\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)/g

let tailsMap = new Map<string, BgTaskLiveTail>()
const listeners = new Set<() => void>()

function emit(): void {
  for (const fn of listeners) fn()
}

function cleanLinesOf(text: string): string[] {
  const stripped = text.replace(ANSI_ESCAPE_RE, '').replace(/\r\n/g, '\n').replace(/\r/g, '\n')
  const out: string[] = []
  const parts = stripped.split('\n')
  for (let i = parts.length - 1; i >= 0 && out.length < 3; i--) {
    const line = parts[i].trim()
    if (line.length > 0) out.unshift(line)
  }
  return out
}

export function recordBgTaskDelta(taskID: string, delta: string): void {
  if (!taskID || !delta) return
  const prev = tailsMap.get(taskID)?.tail ?? ''
  const combined = prev + delta
  const tail = combined.length > MAX_TAIL_CHARS ? combined.slice(-MAX_TAIL_CHARS) : combined
  const lines = cleanLinesOf(tail)
  const next = new Map(tailsMap)
  next.set(taskID, {
    tail,
    lastLine: lines[lines.length - 1] ?? '',
    lastTwoLines: lines.slice(-2),
    updatedAt: Date.now(),
  })
  tailsMap = next
  emit()
}

export function seedBgTaskSnapshot(taskID: string, output: string | undefined): void {
  if (!taskID || !output) return
  if (tailsMap.has(taskID)) return
  const tail = output.length > MAX_TAIL_CHARS ? output.slice(-MAX_TAIL_CHARS) : output
  const lines = cleanLinesOf(tail)
  const next = new Map(tailsMap)
  next.set(taskID, {
    tail,
    lastLine: lines[lines.length - 1] ?? '',
    lastTwoLines: lines.slice(-2),
    updatedAt: Date.now(),
  })
  tailsMap = next
  emit()
}

function subscribe(listener: () => void): () => void {
  listeners.add(listener)
  return () => listeners.delete(listener)
}

function getSnapshot(): ReadonlyMap<string, BgTaskLiveTail> {
  return tailsMap
}

const EMPTY_TAILS: ReadonlyMap<string, BgTaskLiveTail> = new Map()
const noopSubscribe = (): (() => void) => () => {}
const getEmptySnapshot = (): ReadonlyMap<string, BgTaskLiveTail> => EMPTY_TAILS

export function useBgTaskLiveTails(enabled = true): ReadonlyMap<string, BgTaskLiveTail> {
  return useSyncExternalStore(
    enabled ? subscribe : noopSubscribe,
    enabled ? getSnapshot : getEmptySnapshot,
    getEmptySnapshot,
  )
}

// ── Shared active concurrency badge count (running bg tasks + active sub-agents) ──
let activeBadgeCount = 0
const badgeListeners = new Set<() => void>()

export function setActiveConcurrencyCount(next: number): void {
  const clamped = Math.max(0, Math.floor(next))
  if (clamped === activeBadgeCount) return
  activeBadgeCount = clamped
  for (const fn of badgeListeners) fn()
}

function subscribeBadge(listener: () => void): () => void {
  badgeListeners.add(listener)
  return () => badgeListeners.delete(listener)
}

function getBadgeSnapshot(): number {
  return activeBadgeCount
}

export function useActiveConcurrencyCount(): number {
  return useSyncExternalStore(subscribeBadge, getBadgeSnapshot, getBadgeSnapshot)
}
