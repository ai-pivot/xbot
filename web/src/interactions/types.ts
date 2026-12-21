export interface AskOption {
  id: string
  label: string
  description?: string
  recommended?: boolean
}

export interface AskAnswer {
  selected_ids?: string[]
  free_text?: string
  action: 'confirm' | 'dismiss'
}

export interface AskCard {
  id: string
  channel: string
  chat_id: string
  sender_id?: string
  title: string
  prompt: string
  mode: 'single' | 'multi' | 'confirm' | 'text' | string
  severity: 'normal' | 'warning' | 'danger' | string
  options?: AskOption[]
  artifact_id?: string
  status: 'pending' | 'answered' | 'dismissed' | 'expired' | string
  answer?: AskAnswer
  /** Sub-agent provenance when a sub-agent initiated this AskCard. */
  origin_session?: string
  origin_agent?: string
  correlation_id?: string
  created_at_ns: number
  resolved_at_ns?: number
}

export type ArtifactKind =
  | 'markdown'
  | 'image'
  | 'html'
  | 'code'
  | 'csv'
  | 'pdf'
  | 'audio'
  | 'video'
  | 'binary'

export interface SessionArtifact {
  id: string
  channel: string
  chat_id: string
  slug: string
  title: string
  summary?: string
  file_name: string
  rel_path: string
  mime_type: string
  kind: ArtifactKind
  size_bytes: number
  sha256: string
  version: number
  request_feedback: boolean
  review_status: 'none' | 'waiting' | 'proceeded' | 'commented' | string
  draft_comment_count: number
  /** Parent root session & sub-agent provenance when published by a sub-agent. */
  root_channel?: string
  root_chat_id?: string
  origin_agent?: string
  created_at_ns: number
  updated_at_ns: number
}

export interface ArtifactRevision {
  artifact_id: string
  version: number
  rel_path: string
  size_bytes: number
  sha256: string
  created_at_ns: number
}

export type ReviewCommentTargetType = 'artifact' | 'code_diff'
export type ReviewCommentAnchorType = 'text_quote' | 'line_range' | 'image_pin' | 'document'

export interface ReviewCommentAnchor {
  quote?: string
  start_offset?: number
  end_offset?: number
  line_start?: number
  line_end?: number
  side?: 'old' | 'new' | 'context'
  snippet?: string
  x?: number
  y?: number
}

export interface ReviewComment {
  id: string
  channel: string
  chat_id: string
  target_type: ReviewCommentTargetType
  target_id: string
  target_version?: number
  file_path?: string
  anchor_type: ReviewCommentAnchorType
  anchor: ReviewCommentAnchor
  body: string
  status: 'draft' | 'submitted' | 'resolved' | string
  batch_id?: string
  created_at_ns: number
  updated_at_ns: number
}

export interface ReviewCommentEvent {
  action: 'created' | 'updated' | 'deleted' | 'submitted'
  target_type?: ReviewCommentTargetType
  target_id?: string
  comment?: ReviewComment
  comment_id?: string
  batch_id?: string
  submitted?: ReviewComment[]
}
