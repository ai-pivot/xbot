// Package common contains the backend-neutral storage contract and the shared
// value types both backends return.
//
// Dependency direction (enforced by the package layout):
//
//	storage/common  ←  storage/sqlite
//	storage/common  ←  storage/pg
//
// common must never import a backend package; otherwise the SQLite adapter in
// storage/sqlite would create an import cycle. Backend-specific code lives in
// the two sibling packages, exactly like the old sqlite/pg split.
package common

import (
	"encoding/json"
	"errors"
	"time"

	"xbot/llm"
	"xbot/protocol"
)

// ─── Append-only history records ───

type HistoryRecordType string

const (
	HistoryRecordMessage HistoryRecordType = "message"
	// HistoryRecordCommand = command-line input/output row (`!cmd` / slash):
	// display only, never part of the LLM context.
	HistoryRecordCommand     HistoryRecordType = "command"
	HistoryRecordCompress    HistoryRecordType = "compress"
	HistoryRecordPrune       HistoryRecordType = "prune"
	HistoryRecordContextEdit HistoryRecordType = "context_edit"
	HistoryRecordAskQuestion HistoryRecordType = "ask_question"
	HistoryRecordAskAnswer   HistoryRecordType = "ask_answer"
	HistoryRecordMask        HistoryRecordType = "mask"
	// HistoryRecordNotice = 用户看板卡片（`SendMessage(to="user")` 发出的待办）。
	//
	// **出流**是它的存在意义：卡片只在看板（/api/inbox）里出现，不进聊天流、
	// 不进 LLM 上下文 —— 展示回放（replayDisplayRecords）与 LLM 回放（replayWith）
	// 都显式跳过它。存储仍是同一张 session_messages（结构化行），不新造第二套存储；
	// 用 record_type 区分"是消息"还是"是控制记录"，与 command/mask 同一套机制。
	HistoryRecordNotice HistoryRecordType = "notice"
)

type HistoryRecord struct {
	HistoryID       int64
	Type            HistoryRecordType
	TargetHistoryID int64
	TurnID          uint64
	Iteration       int
	ContextTokens   int64
	Message         llm.ChatMessage
	Data            json.RawMessage
	CreatedAt       time.Time
	CompactedBy     int64
	Compression     *CompressionRange
}

type CompressionRange struct {
	StartHistoryID   int64
	EndHistoryID     int64
	SourceHistoryIDs []int64
}

type ContextSnapshot struct {
	Version        int               `json:"version,omitempty"`
	Messages       []llm.ChatMessage `json:"messages"`
	HistoryIDs     []int64           `json:"history_ids"`
	PendingAskUser *PendingAskUser   `json:"pending_ask_user,omitempty"`
}

type MessageMutation struct {
	TargetHistoryID  int64           `json:"target_history_id"`
	TargetOccurrence int             `json:"target_occurrence,omitempty"`
	Message          llm.ChatMessage `json:"message"`
}

type MessageMutations struct {
	Mutations []MessageMutation `json:"mutations"`
}

type MaskMutation struct {
	TargetHistoryID  int64  `json:"target_history_id"`
	TargetOccurrence int    `json:"target_occurrence,omitempty"`
	Content          string `json:"content"`
}

type MaskMutations struct {
	Mutations []MaskMutation `json:"mutations"`
}

type AskQuestionRecord struct {
	Metadata      map[string]string `json:"metadata"`
	ToolHistoryID int64             `json:"tool_history_id"`
}

type AskAnswerRecord struct {
	Answer        string `json:"answer"`
	ToolHistoryID int64  `json:"tool_history_id"`
}

type PendingAskUser struct {
	HistoryID     int64             `json:"history_id"`
	ToolHistoryID int64             `json:"tool_history_id"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

type ReplayResult struct {
	Messages       []llm.ChatMessage
	PendingAskUser *PendingAskUser
}

// ─── Iteration history / usage ───

// IterationRecord is one structured iteration-history row (v54+).
type IterationRecord struct {
	MessageID    int64  `json:"message_id"`
	TurnID       uint64 `json:"turn_id"`
	Iteration    int    `json:"iteration"`
	Content      string `json:"content"`
	Reasoning    string `json:"reasoning"`
	Tools        string `json:"tools"` // JSON array of tool snapshots
	Tokens       int64  `json:"tokens"`
	TTFTMs       int64  `json:"ttft_ms"`
	TokensPerSec int64  `json:"tokens_per_sec"`
	TotalMs      int64  `json:"total_ms"`
	TPOTMs       int64  `json:"tpot_ms"`
	InputTokens  int64  `json:"input_tokens"`
	CachedTokens int64  `json:"cached_tokens"`
	Model        string `json:"model"`
	// SubscriptionID is the owning subscription of the model (v62).
	SubscriptionID string `json:"subscription_id"`
	// CreatedAt is the DB insertion time, parsed to time.Time. It locates a
	// mid-turn compression relative to iteration boundaries.
	CreatedAt time.Time `json:"created_at,omitempty"`
}

type UsageModelRow struct {
	SubscriptionID   string  `json:"subscription_id"`
	Model            string  `json:"model"`
	Iterations       int64   `json:"iterations"`
	Turns            int64   `json:"turns"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CachedTokens     int64   `json:"cached_tokens"`
	AvgTTFTMs        float64 `json:"avg_ttft_ms"`
	AvgTPOTMs        float64 `json:"avg_tpot_ms"`
	EstimatedCostUSD float64 `json:"estimated_cost_usd,omitempty"`
}

type UsageIterationRow struct {
	TurnID         uint64 `json:"turn_id"`
	Iteration      int    `json:"iteration"`
	InputTokens    int64  `json:"input_tokens"`
	OutputTokens   int64  `json:"output_tokens"`
	CachedTokens   int64  `json:"cached_tokens"`
	TTFTMs         int64  `json:"ttft_ms"`
	TPOTMs         int64  `json:"tpot_ms"`
	TokensPerSec   int64  `json:"tokens_per_sec"`
	TotalMs        int64  `json:"total_ms"`
	Model          string `json:"model"`
	SubscriptionID string `json:"subscription_id"`
	CreatedAt      string `json:"created_at"`
}

// TenantUsageStats aggregates a session's usage and performance.
type TenantUsageStats struct {
	IterationCount   int64   `json:"iteration_count"`
	TurnCount        int64   `json:"turn_count"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CachedTokens     int64   `json:"cached_tokens"`
	LLMTotalMs       int64   `json:"llm_total_ms"`
	AvgTTFTMs        float64 `json:"avg_ttft_ms"`
	AvgTPOTMs        float64 `json:"avg_tpot_ms"`
	AvgTokensPerSec  float64 `json:"avg_tokens_per_sec"`
	FirstIterationAt string  `json:"first_iteration_at"`
	LastIterationAt  string  `json:"last_iteration_at"`

	LastPromptTokens     int64 `json:"last_prompt_tokens"`
	LastCompletionTokens int64 `json:"last_completion_tokens"`

	CurrentModel      string  `json:"current_model"`
	SessionCreatedAt  string  `json:"session_created_at"`
	SessionLastActive string  `json:"session_last_active"`
	EstimatedCostUSD  float64 `json:"estimated_cost_usd,omitempty"`

	ByModel          []UsageModelRow     `json:"by_model"`
	RecentIterations []UsageIterationRow `json:"recent_iterations"`
}

// UsageBucket is one fixed-width time bucket of a session's usage.
type UsageBucket struct {
	BucketStart  int64 `json:"bucket_start"`
	InputTokens  int64 `json:"input_tokens"`
	CachedTokens int64 `json:"cached_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	Calls        int64 `json:"calls"`
	TTFTMsSum    int64 `json:"ttft_ms_sum"`
	TotalMsSum   int64 `json:"total_ms_sum"`
}

// ─── Cron ───

type CronJob struct {
	ID           string     `json:"id"`
	Message      string     `json:"message"`
	Channel      string     `json:"channel"`
	ChatID       string     `json:"chat_id"`
	SenderID     string     `json:"sender_id,omitempty"`
	CronExpr     string     `json:"cron_expr,omitempty"`
	EverySeconds int        `json:"every_seconds,omitempty"`
	DelaySeconds int        `json:"delay_seconds,omitempty"`
	At           string     `json:"at,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	NextRun      time.Time  `json:"next_run"`
	LastTrigger  *time.Time `json:"last_trigger,omitempty"`
	OneShot      bool       `json:"one_shot"`
}

// ─── LLM subscriptions ───

type PerModelConfig = protocol.PerModelConfig

type LLMSubscription struct {
	ID              string
	SenderID        string
	Name            string
	Provider        string
	BaseURL         string
	APIKey          string
	Model           string
	MaxContext      int
	MaxOutputTokens int
	ThinkingMode    string
	APIType         string
	IsDefault       bool
	Enabled         bool
	CachedModels    []string
	PerModelConfigs map[string]PerModelConfig
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// GetPerModelMaxTokens returns the per-model max_output_tokens override, or 0.
func (sub *LLMSubscription) GetPerModelMaxTokens(model string) int {
	if sub.PerModelConfigs == nil || model == "" {
		return 0
	}
	if cfg, ok := sub.PerModelConfigs[model]; ok {
		return cfg.MaxOutputTokens
	}
	return 0
}

// GetPerModelMaxContext returns the per-model max_context override, or 0.
func (sub *LLMSubscription) GetPerModelMaxContext(model string) int {
	if sub.PerModelConfigs == nil || model == "" {
		return 0
	}
	if cfg, ok := sub.PerModelConfigs[model]; ok {
		return cfg.MaxContext
	}
	return 0
}

// GetPerModelAPIType returns the per-model API type override, or "".
func (sub *LLMSubscription) GetPerModelAPIType(model string) string {
	if sub.PerModelConfigs == nil || model == "" {
		return ""
	}
	if cfg, ok := sub.PerModelConfigs[model]; ok {
		return cfg.APIType
	}
	return ""
}

type SubscriptionModel struct {
	ID              string
	SubscriptionID  string
	Model           string
	MaxContext      int
	MaxOutputTokens int
	ThinkingMode    string
	APIType         string
	Enabled         bool
	Vision          bool
	VisionDetail    string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type UserDefaultModel struct {
	SenderID       string
	SubscriptionID string
	Model          string
	UpdatedAt      time.Time
}

// UserLLMConfig is the client-construction bag used by LLMFactory and /set-llm.
type UserLLMConfig struct {
	ID              string
	SenderID        string
	Provider        string
	BaseURL         string
	APIKey          string
	Model           string
	MaxContext      int
	MaxOutputTokens int
	ThinkingMode    string
	APIType         string
	OnModelsLoaded  func([]string)
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// ─── Tenants / chats ───

type UserChatWithPreview struct {
	ChatID     string    `json:"chat_id"`
	Label      string    `json:"label"`
	LastActive time.Time `json:"last_active"`
	Preview    string    `json:"preview"`
	IsCurrent  bool      `json:"is_current"`
	CreatedAt  time.Time `json:"created_at"`
	SortOrder  int       `json:"sort_order"`
}

type TenantInfo struct {
	ID             int64
	Channel        string
	ChatID         string
	Label          string `json:"label,omitempty"`
	SubscriptionID string `json:"subscription_id,omitempty"`
	Model          string `json:"model,omitempty"`
	CreatedAt      time.Time
	LastActiveAt   time.Time
	// RunnerID is the session→runner binding (tenants.runner_id).
	RunnerID string `json:"runner_id,omitempty"`
	// Preview is the last user/assistant message preview maintained by the
	// write paths (tenants.preview).
	Preview string `json:"preview,omitempty"`
	// SortOrder is the user-defined sidebar order from user_chats (0 = unset).
	SortOrder int `json:"sort_order,omitempty"`
}

type TenantDBInfo struct {
	DBPath   string
	Migrated bool
}

const (
	VisibilityNormal         = "normal"
	VisibilitySide           = "side"
	VisibilityRewindArchived = "rewind_archived"
	VisibilityTombstone      = "tombstone"

	ForkKindNone           = ""
	ForkKindFork           = "fork"
	ForkKindSide           = "side"
	ForkKindRewind         = "rewind"
	ForkKindRewindArchived = "rewind_archived"
)

// TenantLineage stores pointer-DAG branching and visibility metadata for a tenant.
type TenantLineage struct {
	TenantID          int64  `json:"tenant_id"`
	Channel           string `json:"channel"`
	ChatID            string `json:"chat_id"`
	Label             string `json:"label,omitempty"`
	ParentTenantID    int64  `json:"parent_tenant_id"`
	ParentChannel     string `json:"parent_channel,omitempty"`
	ParentChatID      string `json:"parent_chat_id,omitempty"`
	ForkUpToHistoryID int64  `json:"fork_upto_history_id"`
	ForkTurnID        uint64 `json:"fork_turn_id"`
	ForkKind          string `json:"fork_kind"`
	Visibility        string `json:"visibility"`
	LineageRootID     int64  `json:"lineage_root_id"`
	LineageDepth      int    `json:"lineage_depth"`
	Preview           string `json:"preview,omitempty"`
	LastActive        int64  `json:"last_active,omitempty"`
}

// BranchDivergenceDigest summarizes what happened on a branch AFTER its fork/rewind split point.
// Computed via O(1) indexed queries on the branch's own DB without scanning ancestor tables.
type BranchDivergenceDigest struct {
	FirstUserText      string
	FirstAssistantText string
	OwnTurnCount       int
	HasReply           bool
	LastActiveNs       int64
}

type PendingResume struct {
	Channel   string
	ChatID    string
	SenderID  string
	CreatedAt string
}

// ─── Shared artifacts ───

type SharedArtifact struct {
	Token       string `json:"token"`
	PluginID    string `json:"plugin_id"`
	ContentType string `json:"content_type"`
	Payload     string `json:"payload"`
	Title       string `json:"title"`
	CreatedAt   string `json:"created_at"`
	CreatedBy   int64  `json:"created_by"`
	ExpiresAt   string `json:"expires_at"`
	RevokedAt   string `json:"revoked_at"`
}

// ─── Token usage ───

type UserTokenUsage struct {
	SenderID          string `json:"sender_id"`
	InputTokens       int64  `json:"input_tokens"`
	OutputTokens      int64  `json:"output_tokens"`
	TotalTokens       int64  `json:"total_tokens"`
	CachedTokens      int64  `json:"cached_tokens"`
	ConversationCount int64  `json:"conversation_count"`
	LLMCallCount      int64  `json:"llm_call_count"`
}

type DailyTokenUsage struct {
	Date              string `json:"date"`
	SenderID          string `json:"sender_id"`
	Model             string `json:"model"`
	InputTokens       int64  `json:"input_tokens"`
	OutputTokens      int64  `json:"output_tokens"`
	CachedTokens      int64  `json:"cached_tokens"`
	ConversationCount int64  `json:"conversation_count"`
	LLMCallCount      int64  `json:"llm_call_count"`
}

// ─── Chat / usage helpers ───

var ErrChatNotFound = errors.New("chat not found")

const (
	UsageBucketMinuteSeconds int64 = 60
	UsageBucketHourSeconds   int64 = 3600
	UsageBucketDaySeconds    int64 = 86400
)

func UsageBucketSecondsForGranularity(granularity string) (int64, bool) {
	switch granularity {
	case "", "minute":
		return UsageBucketMinuteSeconds, true
	case "hour":
		return UsageBucketHourSeconds, true
	case "day":
		return UsageBucketDaySeconds, true
	default:
		return 0, false
	}
}

// ─── Interactive SubAgent registry ───

type InteractiveAgentRecord struct {
	AgentKey      string
	ParentChannel string
	ParentChatID  string
	RoleName      string
	Instance      string
	GroupID       string
	Task          string
	Background    bool
	Status        string
	TurnID        uint64
	ModelName     string
	SubID         string
	OriginUserID  string
	WorkspaceRoot string
	ParentAgentID string
	LastError     string
	LastReply     string
	LastReplyAt   string
	CreatedAt     string
	UpdatedAt     string
}

const (
	InteractiveAgentIdle        = "idle"
	InteractiveAgentRunning     = "running"
	InteractiveAgentInterrupted = "interrupted"
	InteractiveAgentUnloaded    = "unloaded"
)

var ErrInteractiveAgentNotFound = errors.New("interactive agent not found")

type AgentActivity struct {
	AgentKey    string `json:"agent_key"`
	RoleName    string `json:"role_name"`
	Instance    string `json:"instance"`
	Status      string `json:"status"`
	UpdatedAt   string `json:"updated_at"`
	LastReplyAt string `json:"last_reply_at"`
}

// SessionAgentItem represents a persisted interactive SubAgent row in paginated queries.
type SessionAgentItem struct {
	AgentKey      string `json:"agent_key"`
	ParentChannel string `json:"parent_channel,omitempty"`
	ParentChatID  string `json:"parent_chat_id,omitempty"`
	RoleName      string `json:"role_name"`
	Instance      string `json:"instance"`
	Task          string `json:"task,omitempty"`
	Status        string `json:"status"`
	UpdatedAt     string `json:"updated_at"`
	LastReplyAt   string `json:"last_reply_at,omitempty"`
	CreatedAt     string `json:"created_at,omitempty"`
	LastReply     string `json:"last_reply,omitempty"`
}

// SessionAgentsQuery configures paginated O(1) main-DB subagent queries.
type SessionAgentsQuery struct {
	ParentChannel   string
	ParentChatID    string
	StatusFilter    string // "all" | "active" | "history"
	IncludeUnloaded bool
	Limit           int
	CursorUpdatedAt string
	CursorAgentKey  string
}

// SessionAgentsPage is the paginated subagent query result.
type SessionAgentsPage struct {
	ActiveItems  []SessionAgentItem `json:"active_items"`
	Items        []SessionAgentItem `json:"items"`
	ActiveCount  int                `json:"active_count"`
	TotalHistory int                `json:"total_history"`
	TotalCount   int                `json:"total_count"`
	HasMore      bool               `json:"has_more"`
	NextCursor   string             `json:"next_cursor,omitempty"`
}

// ─── Background task persistence & restart recovery ───

// BgTaskTimeLayout is fixed-width UTC RFC3339Nano so SQL string order equals time order.
const BgTaskTimeLayout = "2006-01-02T15:04:05.000000000Z"

// BackgroundTaskRecord persists shell/subagent background task metadata and log pointers.
type BackgroundTaskRecord struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"` // "shell" | "subagent"
	Channel       string `json:"channel"`
	ChatID        string `json:"chat_id"`
	SenderID      string `json:"sender_id"`
	Command       string `json:"command"`
	SubAgentKey   string `json:"subagent_key,omitempty"`
	RoleName      string `json:"role_name,omitempty"`
	Instance      string `json:"instance,omitempty"`
	PID           int    `json:"pid,omitempty"`
	Status        string `json:"status"` // running | done | error | killed | interrupted
	ExitCode      int    `json:"exit_code"`
	Error         string `json:"error,omitempty"`
	OutputPreview string `json:"output_preview,omitempty"`
	OutputTail    string `json:"output_tail,omitempty"`
	LogPath       string `json:"log_path,omitempty"`
	LogBytes      int64  `json:"log_bytes,omitempty"`
	NotifiedAgent int    `json:"notified_agent"`
	StartedAt     string `json:"started_at"`
	FinishedAt    string `json:"finished_at,omitempty"`
	UpdatedAt     string `json:"updated_at"`
}

// BackgroundTaskListQuery specifies filters and cursor pagination for background tasks.
type BackgroundTaskListQuery struct {
	Channel         string
	ChatID          string
	Kind            string // "" | "shell" | "subagent"
	StatusFilter    string // "all" | "running" | "history"
	Limit           int
	CursorStartedAt string
	CursorID        string
}

// BackgroundTaskPage holds pinned running tasks + a cursor-paginated history slice.
type BackgroundTaskPage struct {
	Running      []BackgroundTaskRecord
	History      []BackgroundTaskRecord
	TotalHistory int
	HasMore      bool
	NextCursor   string
}

// ─── Provider Files API handle cache ───

// LLMFileHandle caches uploaded provider Files API references keyed by (provider, subscription_id, sha256).
type LLMFileHandle struct {
	Provider       string `json:"provider"`
	SubscriptionID string `json:"subscription_id"`
	SHA256         string `json:"sha256"`
	FileID         string `json:"file_id"`
	FileURI        string `json:"file_uri,omitempty"`
	MIMEType       string `json:"mime_type,omitempty"`
	SizeBytes      int64  `json:"size_bytes,omitempty"`
	ExpiresAt      int64  `json:"expires_at,omitempty"`
	CreatedAt      int64  `json:"created_at"`
}
