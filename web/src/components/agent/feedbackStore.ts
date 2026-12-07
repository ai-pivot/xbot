/**
 * feedbackStore — Lightweight per-session cache + optimistic mutation store
 * for assistant message thumbs-up (+1) / thumbs-down (-1) ratings backed by
 * GET/POST /api/feedback (persisted in SQLite for cross-device sync & DPO/RL).
 */
import { useEffect, useState } from 'react'
import { backendFetch } from '@/lib/api'

export type FeedbackRating = -1 | 0 | 1

const sessionRatings = new Map<string, Map<string, FeedbackRating>>()
const loadedSessions = new Set<string>()
const inflightLoads = new Map<string, Promise<void>>()
const listeners = new Set<() => void>()

function sessionKey(channel: string, chatID: string): string {
  return `${channel || 'web'}:${chatID}`
}

function notify(): void {
  for (const fn of listeners) fn()
}

export function getCachedRating(
  channel: string,
  chatID: string | null | undefined,
  messageID: string,
): FeedbackRating {
  if (!chatID || !messageID) return 0
  return sessionRatings.get(sessionKey(channel, chatID))?.get(messageID) ?? 0
}

export function ensureChatFeedbackLoaded(
  channel: string,
  chatID: string | null | undefined,
): void {
  if (!chatID) return
  const key = sessionKey(channel, chatID)
  if (loadedSessions.has(key) || inflightLoads.has(key)) return

  const params = new URLSearchParams({ channel: channel || 'web', chat_id: chatID })
  const promise = backendFetch(`/api/feedback?${params.toString()}`, {
    credentials: 'include',
  })
    .then(async (res) => {
      if (!res.ok) return
      const raw = (await res.json()) as {
        data?: { ratings?: Record<string, number> }
        ratings?: Record<string, number>
      }
      const ratingsObj = raw?.data?.ratings ?? raw?.ratings
      const map = sessionRatings.get(key) ?? new Map<string, FeedbackRating>()
      if (ratingsObj && typeof ratingsObj === 'object') {
        for (const [msgId, val] of Object.entries(ratingsObj)) {
          if (val === 1 || val === -1) {
            map.set(msgId, val)
          }
        }
      }
      sessionRatings.set(key, map)
      loadedSessions.add(key)
      notify()
    })
    .catch(() => {
      // Non-fatal: feedback ratings simply default to neutral when offline.
    })
    .finally(() => {
      inflightLoads.delete(key)
    })

  inflightLoads.set(key, promise)
}

export interface SubmitFeedbackInput {
  channel: string
  chatID: string
  turnID?: number
  messageID: string
  rating: FeedbackRating
  model?: string
  promptText?: string
  replyText?: string
}

export async function submitMessageFeedback(input: SubmitFeedbackInput): Promise<boolean> {
  const key = sessionKey(input.channel, input.chatID)
  const map = sessionRatings.get(key) ?? new Map<string, FeedbackRating>()
  const prev: FeedbackRating = map.get(input.messageID) ?? 0

  // Optimistic update
  if (input.rating === 0) {
    map.delete(input.messageID)
  } else {
    map.set(input.messageID, input.rating)
  }
  sessionRatings.set(key, map)
  notify()

  try {
    const res = await backendFetch('/api/feedback', {
      method: 'POST',
      credentials: 'include',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        channel: input.channel || 'web',
        chat_id: input.chatID,
        turn_id: input.turnID ?? 0,
        message_id: input.messageID,
        rating: input.rating,
        model: input.model ?? '',
        prompt_text: input.promptText ?? '',
        reply_text: input.replyText ?? '',
      }),
    })
    if (!res.ok) throw new Error(`HTTP ${res.status}`)
    return true
  } catch {
    // Revert optimistic update on failure
    if (prev === 0) {
      map.delete(input.messageID)
    } else {
      map.set(input.messageID, prev)
    }
    notify()
    return false
  }
}

export function useMessageRating(
  channel: string,
  chatID: string | null | undefined,
  messageID: string,
): FeedbackRating {
  const [rating, setRating] = useState<FeedbackRating>(() =>
    getCachedRating(channel, chatID, messageID),
  )

  useEffect(() => {
    setRating(getCachedRating(channel, chatID, messageID))
    if (!chatID) return
    ensureChatFeedbackLoaded(channel, chatID)
    const onUpdate = () => {
      setRating(getCachedRating(channel, chatID, messageID))
    }
    listeners.add(onUpdate)
    return () => {
      listeners.delete(onUpdate)
    }
  }, [channel, chatID, messageID])

  return rating
}

/** Test helper: clears in-memory feedback cache between unit tests. */
export function _resetFeedbackStoreForTests(): void {
  sessionRatings.clear()
  loadedSessions.clear()
  inflightLoads.clear()
  listeners.clear()
}
