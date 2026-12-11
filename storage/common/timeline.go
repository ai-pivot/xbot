package common

import "time"

// TimelineBlockKind classifies one canonical row in session_timeline.
type TimelineBlockKind string

const (
	TimelineBlockUser           TimelineBlockKind = "user_msg"
	TimelineBlockAssistantIter  TimelineBlockKind = "assistant_iter"
	TimelineBlockAssistantReply TimelineBlockKind = "assistant_reply"
	TimelineBlockCompaction     TimelineBlockKind = "compaction"
	TimelineBlockCommand        TimelineBlockKind = "command"
)

// TimelineBlock is a single append-only UI timeline entry with a per-session
// monotonic seq cursor used for both pagination and SSE catch-up.
type TimelineBlock struct {
	Seq         int64             `json:"seq"`
	TenantID    int64             `json:"-"`
	TurnID      uint64            `json:"turn_id,omitempty"`
	Iteration   int               `json:"iteration,omitempty"`
	BlockKind   TimelineBlockKind `json:"block_kind"`
	HistoryID   int64             `json:"history_id,omitempty"`
	SummaryJSON string            `json:"summary_json"`
	DetailJSON  string            `json:"detail_json,omitempty"`
	CreatedAt   time.Time         `json:"created_at"`
}

// TimelineStore manages the per-session unified timeline projection.
type TimelineStore interface {
	AppendTimelineBlock(tenantID int64, b TimelineBlock) (int64, error)
	UpsertIterationTimeline(tenantID int64, turnID uint64, iteration int, summaryJSON, detailJSON string, createdAt time.Time) (int64, error)
	GetTimelineBefore(tenantID int64, beforeSeq int64, limit int) (blocks []TimelineBlock, hasMore bool, headSeq int64, err error)
	GetTimelineAfter(tenantID int64, afterSeq int64, limit int) (blocks []TimelineBlock, hasMore bool, headSeq int64, err error)
	GetTimelineDetail(tenantID int64, seq int64) (*TimelineBlock, bool, error)
	EnsureTimelineBackfilled(tenantID int64) error
}
