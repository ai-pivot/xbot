/**
 * Session Catalog & Time Machine REST client.
 *
 * DTO shapes mirror `channel/web/web.go` 1-to-1:
 *   - `SessionsListRequest` / `SessionsListResponse` (`POST /api/sessions/list`)
 *   - `SessionsSearchRequest` / `SessionsSearchResponse` (`POST /api/sessions/search`)
 *   - `SessionPeekRequest` / `SessionPeekResponse` (`POST /api/sessions/peek`)
 *   - `SessionsArchiveBatchRequest` (`POST /api/sessions/archive-batch`)
 */
import { postAPI } from '@/lib/api'
import type { SessionStatus } from '@/types/shared'

export interface SessionsListCursorDTO {
  last_active_ns: number
  chat_id: string
  channel?: string
}

export interface SessionProjectStatDTO {
  work_dir: string
  count: number
}

export interface RawSessionCatalogItemDTO {
  chat_id: string
  channel?: string
  label: string
  first_prompt?: string
  work_dir?: string
  model?: string
  last_active: string
  last_active_ns?: number
  created_at?: string
  created_at_ns?: number
  sort_order?: number
  pinned?: boolean
  archived_at?: number
  message_count?: number
  preview?: string
  is_current?: boolean
  type?: string
  full_key?: string
  role?: string
  instance?: string
  parent_chat_id?: string
  parent_channel?: string
  historical?: boolean
  running?: boolean
  status?: SessionStatus
  synthetic?: boolean
  children?: RawSessionCatalogItemDTO[]
}

export interface SessionsCatalogListRequestDTO {
  cursor?: SessionsListCursorDTO | null
  limit?: number
  channel?: string
  work_dir?: string
  archived?: 'exclude' | 'only' | 'all'
}

export interface SessionsCatalogListResponseDTO {
  active_live?: RawSessionCatalogItemDTO[]
  pinned?: RawSessionCatalogItemDTO[]
  sessions?: RawSessionCatalogItemDTO[]
  orphan_subagents?: RawSessionCatalogItemDTO[]
  has_more?: boolean
  next_cursor?: SessionsListCursorDTO | null
  next_offset?: number
  archived_count?: number
  projects?: SessionProjectStatDTO[]
}

export interface SessionsSearchRequestDTO {
  query: string
  deep?: boolean
  channel?: string
  work_dir?: string
  since_days?: number
  include_archived?: boolean
  archived_only?: boolean
  limit?: number
}

export type SessionSearchMatchedIn = 'label' | 'first_prompt' | 'preview' | 'work_dir' | 'message'

export interface SessionSearchHitDTO {
  session: RawSessionCatalogItemDTO
  matched_in: SessionSearchMatchedIn
  snippet?: string
  turn_id?: number
  message_id?: number
  score?: number
}

export interface SessionsSearchResponseDTO {
  hits: SessionSearchHitDTO[]
  deep_scanned?: number
}

export interface SessionPeekRequestDTO {
  channel?: string
  chat_id: string
  turn_id?: number
  radius?: number
}

export interface SessionPeekMessageDTO {
  id: number
  role: string
  content: string
  turn_id?: number
  timestamp?: string
  matched?: boolean
}

export interface SessionPeekResponseDTO {
  session: RawSessionCatalogItemDTO
  messages: SessionPeekMessageDTO[]
  turn_id?: number
}

export interface SessionsArchiveBatchRequestDTO {
  chats?: { channel: string; chat_id: string }[]
  idle_days?: number
  channel?: string
  work_dir?: string
  unarchive?: boolean
}

export function listSessionsCatalog(
  req: SessionsCatalogListRequestDTO,
  signal?: AbortSignal,
): Promise<SessionsCatalogListResponseDTO> {
  return postAPI<SessionsCatalogListResponseDTO>('/api/sessions/list', req, { signal })
}

export function searchSessionsHistory(
  req: SessionsSearchRequestDTO,
  signal?: AbortSignal,
): Promise<SessionsSearchResponseDTO> {
  return postAPI<SessionsSearchResponseDTO>('/api/sessions/search', req, { signal })
}

export function peekSessionTurn(
  req: SessionPeekRequestDTO,
  signal?: AbortSignal,
): Promise<SessionPeekResponseDTO> {
  return postAPI<SessionPeekResponseDTO>('/api/sessions/peek', req, { signal })
}

export function setSessionPinned(channel: string, chatID: string, pinned: boolean): Promise<{ pinned?: boolean }> {
  return postAPI<{ pinned?: boolean }>(`/api/chats/${encodeURIComponent(chatID)}/pin`, { channel, pinned })
}

export function setSessionArchived(
  channel: string,
  chatID: string,
  archived: boolean,
): Promise<{ archived?: boolean }> {
  return postAPI<{ archived?: boolean }>(`/api/chats/${encodeURIComponent(chatID)}/archive`, { channel, archived })
}

export function archiveSessionsBatch(
  req: SessionsArchiveBatchRequestDTO,
): Promise<{ archived_count?: number }> {
  return postAPI<{ archived_count?: number }>('/api/sessions/archive-batch', req)
}
