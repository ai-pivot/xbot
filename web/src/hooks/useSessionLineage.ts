import { useCallback, useEffect, useState } from 'react'
import { fetchChatLineage } from '@/components/agent/api'
import { subscribeLineageChanged } from '@/lib/sessionEvents'
import type { ChatLineageResponse, SessionSelector } from '@/types/shared'

const EMPTY_LINEAGE: ChatLineageResponse = {
  root_id: 0,
  nodes: [],
  side_sessions: [],
  branch_points: {},
}

export interface UseSessionLineageResult {
  lineage: ChatLineageResponse
  loading: boolean
  refresh: () => Promise<void>
}

export function useSessionLineage(session?: SessionSelector | null): UseSessionLineageResult {
  const channel = session?.channel ?? 'web'
  const chatID = session?.chatID ?? ''
  const [lineage, setLineage] = useState<ChatLineageResponse>(EMPTY_LINEAGE)
  const [loading, setLoading] = useState(false)

  const refresh = useCallback(async () => {
    if (!chatID) {
      setLineage(EMPTY_LINEAGE)
      return
    }
    setLoading(true)
    try {
      const resp = await fetchChatLineage({ channel, chatID })
      if (resp && Array.isArray(resp.nodes)) {
        setLineage({
          root_id: resp.root_id ?? 0,
          current: resp.current,
          parent_label: resp.parent_label,
          nodes: resp.nodes ?? [],
          side_sessions: resp.side_sessions ?? [],
          branch_points: resp.branch_points ?? {},
        })
      } else {
        setLineage(EMPTY_LINEAGE)
      }
    } catch {
      setLineage(EMPTY_LINEAGE)
    } finally {
      setLoading(false)
    }
  }, [channel, chatID])

  useEffect(() => {
    void refresh()
  }, [refresh])

  useEffect(() => subscribeLineageChanged(() => {
    if (chatID) void refresh()
  }), [chatID, refresh])

  return { lineage, loading, refresh }
}
