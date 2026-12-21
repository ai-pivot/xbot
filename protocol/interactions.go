package protocol

import "encoding/json"

// ---------------------------------------------------------------------------
// Unified v6 Interaction Primitives: Ask + Multi-Type Artifact + ReviewComments
// ---------------------------------------------------------------------------

// AskOption is one selectable option inside an AskCard.
type AskOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

// AskAnswer stores the user's resolution of an AskCard.
type AskAnswer struct {
	SelectedIDs []string `json:"selected_ids,omitempty"`
	FreeText    string   `json:"free_text,omitempty"`
	Action      string   `json:"action"` // "confirm" | "dismiss"
}

// AskCard is the unified blocking/decision interaction primitive (collapsing
// legacy ask_user, approval, and decision cards into one Rewind-immune table).
type AskCard struct {
	ID            string      `json:"id"`
	Channel       string      `json:"channel"`
	ChatID        string      `json:"chat_id"`
	SenderID      string      `json:"sender_id,omitempty"`
	Title         string      `json:"title"`
	Prompt        string      `json:"prompt"`
	Mode          string      `json:"mode"`     // "single" | "multi" | "confirm" | "text"
	Severity      string      `json:"severity"` // "normal" | "warning" | "danger"
	Options       []AskOption `json:"options,omitempty"`
	ArtifactID    string      `json:"artifact_id,omitempty"`
	OriginSession string      `json:"origin_session,omitempty"`
	OriginAgent   string      `json:"origin_agent,omitempty"`
	CorrelationID string      `json:"correlation_id,omitempty"`
	Status        string      `json:"status"` // "pending" | "answered" | "dismissed" | "expired"
	Answer        *AskAnswer  `json:"answer,omitempty"`
	CreatedAtNS   int64       `json:"created_at_ns"`
	ResolvedAtNS  int64       `json:"resolved_at_ns,omitempty"`
}

// SessionArtifact indexes a real disk-backed multi-type deliverable belonging
// to a session (Markdown, Image, HTML/SVG, Code, CSV, PDF, Audio, Video).
type SessionArtifact struct {
	ID                string `json:"id"`
	Channel           string `json:"channel"`
	ChatID            string `json:"chat_id"`
	RootChannel       string `json:"root_channel,omitempty"`
	RootChatID        string `json:"root_chat_id,omitempty"`
	OriginAgent       string `json:"origin_agent,omitempty"`
	Slug              string `json:"slug"`
	Title             string `json:"title"`
	Summary           string `json:"summary,omitempty"`
	FileName          string `json:"file_name"`
	RelPath           string `json:"rel_path"`
	MimeType          string `json:"mime_type"`
	Kind              string `json:"kind"` // markdown|image|html|code|csv|pdf|audio|video|binary
	SizeBytes         int64  `json:"size_bytes"`
	SHA256            string `json:"sha256"`
	Version           int    `json:"version"`
	RequestFeedback   bool   `json:"request_feedback"`
	ReviewStatus      string `json:"review_status"` // none|waiting|proceeded|commented
	DraftCommentCount int    `json:"draft_comment_count"`
	CreatedAtNS       int64  `json:"created_at_ns"`
	UpdatedAtNS       int64  `json:"updated_at_ns"`
}

// ArtifactRevision records one historical snapshot of an artifact for Diff v1->v2.
type ArtifactRevision struct {
	ArtifactID  string `json:"artifact_id"`
	Version     int    `json:"version"`
	RelPath     string `json:"rel_path"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
	CreatedAtNS int64  `json:"created_at_ns"`
}

// ReviewComment is a unified inline annotation/comment attached to either an
// Artifact (text_quote / line_range / image_pin / document) or a Code Review
// Diff line range (code_diff + line_range).
type ReviewComment struct {
	ID            string          `json:"id"`
	Channel       string          `json:"channel"`
	ChatID        string          `json:"chat_id"`
	TargetType    string          `json:"target_type"` // "artifact" | "code_diff"
	TargetID      string          `json:"target_id"`   // artifact_id or "turn:<turn_id>:<file_path>"
	TargetVersion int             `json:"target_version,omitempty"`
	FilePath      string          `json:"file_path,omitempty"`
	AnchorType    string          `json:"anchor_type"` // "text_quote" | "line_range" | "image_pin" | "document"
	Anchor        json.RawMessage `json:"anchor"`
	Body          string          `json:"body"`
	Status        string          `json:"status"` // "draft" | "submitted" | "resolved"
	BatchID       string          `json:"batch_id,omitempty"`
	CreatedAtNS   int64           `json:"created_at_ns"`
	UpdatedAtNS   int64           `json:"updated_at_ns"`
}

// ReviewCommentEvent is broadcast over SSE when comments are created, updated,
// deleted, or batch-submitted.
type ReviewCommentEvent struct {
	Action     string          `json:"action"` // "created" | "updated" | "deleted" | "submitted"
	TargetType string          `json:"target_type,omitempty"`
	TargetID   string          `json:"target_id,omitempty"`
	Comment    *ReviewComment  `json:"comment,omitempty"`
	CommentID  string          `json:"comment_id,omitempty"`
	BatchID    string          `json:"batch_id,omitempty"`
	Submitted  []ReviewComment `json:"submitted,omitempty"`
}
