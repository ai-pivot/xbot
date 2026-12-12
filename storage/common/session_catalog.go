package common

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	SessionCatalogListLimitDefault   = 50
	SessionCatalogListLimitMax       = 500
	SessionCatalogSearchLimitDefault = 40
	SessionCatalogSearchLimitMax     = 200
	SessionCatalogPreviewMaxRunes    = 240
	SessionCatalogPromptMaxRunes     = 240
	SessionCatalogSnippetMaxRunes    = 200
)

// SessionCatalogKey uniquely identifies a top-level conversation row.
type SessionCatalogKey struct {
	Channel string `json:"channel"`
	ChatID  string `json:"chat_id"`
}

// SessionCatalogEntry is one lightweight metadata row in session_catalog.
// Per-session SQLite DBs remain the single source of truth for raw chat logs;
// this table stores bounded metadata (~400B/row) for O(log N) keyset pagination
// and <5ms full-history FTS5 recall.
type SessionCatalogEntry struct {
	TenantID          int64  `json:"tenant_id,omitempty"`
	Channel           string `json:"channel"`
	ChatID            string `json:"chat_id"`
	SenderID          string `json:"sender_id,omitempty"`
	Label             string `json:"label"`
	FirstPrompt       string `json:"first_prompt,omitempty"`
	LastPreview       string `json:"last_preview,omitempty"`
	WorkDir           string `json:"work_dir,omitempty"`
	Model             string `json:"model,omitempty"`
	Pinned            bool   `json:"pinned,omitempty"`
	SortOrder         int    `json:"sort_order,omitempty"`
	ArchivedAt        int64  `json:"archived_at,omitempty"` // Unix nanos; 0 = active
	MessageCount      int    `json:"message_count,omitempty"`
	CreatedAtNs       int64  `json:"created_at_ns"`
	LastActiveNs      int64  `json:"last_active_ns"`
	ParentTenantID    int64  `json:"parent_tenant_id,omitempty"`
	ParentChannel     string `json:"parent_channel,omitempty"`
	ParentChatID      string `json:"parent_chat_id,omitempty"`
	ForkUpToHistoryID int64  `json:"fork_upto_history_id,omitempty"`
	ForkTurnID        uint64 `json:"fork_turn_id,omitempty"`
	ForkKind          string `json:"fork_kind,omitempty"`
	Visibility        string `json:"visibility,omitempty"`
	LineageRootID     int64  `json:"lineage_root_id,omitempty"`
	LineageDepth      int    `json:"lineage_depth,omitempty"`
}

// SessionCatalogCursor is the composite keyset cursor for drift-free pagination
// over (last_active_ns DESC, chat_id DESC, channel DESC).
type SessionCatalogCursor struct {
	LastActiveNs int64  `json:"last_active_ns"`
	ChatID       string `json:"chat_id"`
	Channel      string `json:"channel,omitempty"`
}

// SessionCatalogProjectStat summarizes non-archived session counts per project directory.
type SessionCatalogProjectStat struct {
	WorkDir      string `json:"work_dir"`
	Count        int    `json:"count"`
	LastActiveNs int64  `json:"last_active_ns"`
}

// SessionCatalogListQuery specifies filters and keyset cursor for listing sessions.
type SessionCatalogListQuery struct {
	Cursor           *SessionCatalogCursor
	Limit            int    // <= 0 means default (50); < 0 via Unlimited=true means all
	Unlimited        bool   // true for legacy unpaginated /api/session-tree callers
	Offset           int    // legacy offset support when Cursor is nil and Offset > 0
	Channel          string // optional exact channel filter
	WorkDir          string // optional exact work_dir filter
	Archived         bool   // false = active stream (archived_at = 0); true = archived view
	IncludePinnedTop bool   // when true on first page, returns Pinned separately and excludes them from Items
}

// SessionCatalogListResult is the paged catalog response.
type SessionCatalogListResult struct {
	Pinned        []SessionCatalogEntry       `json:"pinned,omitempty"`
	Items         []SessionCatalogEntry       `json:"items"`
	HasMore       bool                        `json:"has_more"`
	NextCursor    *SessionCatalogCursor       `json:"next_cursor,omitempty"`
	NextOffset    int                         `json:"next_offset,omitempty"`
	Projects      []SessionCatalogProjectStat `json:"projects,omitempty"`
	Channels      []string                    `json:"channels,omitempty"`
	ArchivedCount int                         `json:"archived_count"`
	TotalCount    int                         `json:"total_count"`
}

// SessionCatalogSearchQuery specifies Layer 1 catalog FTS + filter criteria.
type SessionCatalogSearchQuery struct {
	Query           string
	Channel         string
	WorkDir         string
	IncludeArchived bool
	ArchivedOnly    bool
	SinceNs         int64
	UntilNs         int64
	Limit           int
}

// SessionCatalogSearchHit represents a matched session from Layer 1 or Layer 2 search.
type SessionCatalogSearchHit struct {
	Entry     SessionCatalogEntry `json:"entry"`
	MatchedIn string              `json:"matched_in"` // label | first_prompt | preview | work_dir | message
	Snippet   string              `json:"snippet,omitempty"`
	TurnID    uint64              `json:"turn_id,omitempty"`
	MessageID int64               `json:"message_id,omitempty"`
	Score     float64             `json:"score,omitempty"`
}

// SessionMessageMatch is one matched message inside a session DB (Layer 2 deep search).
type SessionMessageMatch struct {
	MessageID int64  `json:"message_id"`
	TurnID    uint64 `json:"turn_id"`
	Role      string `json:"role"`
	Snippet   string `json:"snippet"`
	CreatedAt string `json:"created_at,omitempty"`
}

// SessionPeekMessage is one compact message returned for read-only conversation preview.
type SessionPeekMessage struct {
	ID        int64  `json:"id"`
	TurnID    uint64 `json:"turn_id"`
	Role      string `json:"role"`
	Content   string `json:"content"`
	CreatedAt string `json:"created_at,omitempty"`
	Matched   bool   `json:"matched,omitempty"`
}

// SessionCatalogStore maintains the cross-session metadata catalog and FTS index.
type SessionCatalogStore interface {
	Sync(ctx context.Context) error
	Upsert(entry SessionCatalogEntry) error
	RecordMessage(tenantID int64, role, content string, at time.Time) error
	RecomputePreview(tenantID int64, preview string) error
	SetLabel(channel, chatID, senderID, label string) error
	SetWorkDir(tenantID int64, cwd string) error
	SetModel(channel, chatID, model string) error
	Touch(channel, chatID string, at time.Time) error
	SetSortOrders(channel, senderID string, orders map[string]int) error
	SetPinned(channel, chatID string, pinned bool) error
	SetArchived(channel, chatID string, archived bool, at time.Time) error
	ArchiveBatch(keys []SessionCatalogKey, idleBeforeNs int64, archived bool, at time.Time) (int64, error)
	Delete(channel, chatID string) error
	Get(channel, chatID string) (*SessionCatalogEntry, error)
	List(q SessionCatalogListQuery) (SessionCatalogListResult, error)
	Search(q SessionCatalogSearchQuery) ([]SessionCatalogSearchHit, error)
	ListCandidatesForDeepSearch(q SessionCatalogSearchQuery, exclude map[SessionCatalogKey]bool, maxCandidates int) ([]SessionCatalogEntry, error)
}

// NormalizeCatalogText collapses whitespace and truncates to maxRunes cleanly.
func NormalizeCatalogText(s string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 || utf8.RuneCountInString(collapsed) <= maxRunes {
		return collapsed
	}
	runes := []rune(collapsed)
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}

// ExtractMatchSnippet builds a compact snippet centered around the first case-insensitive
// match of any query token (or raw query), truncated to maxRunes.
func ExtractMatchSnippet(text, query string, tokens []string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(text), " ")
	if collapsed == "" {
		return ""
	}
	runes := []rune(collapsed)
	if maxRunes <= 0 {
		maxRunes = SessionCatalogSnippetMaxRunes
	}
	if len(runes) <= maxRunes {
		return collapsed
	}
	lower := strings.ToLower(collapsed)
	matchByteIdx := -1
	if q := strings.TrimSpace(strings.ToLower(query)); q != "" {
		matchByteIdx = strings.Index(lower, q)
	}
	if matchByteIdx < 0 {
		for _, tok := range tokens {
			tl := strings.ToLower(strings.TrimSpace(tok))
			if tl == "" {
				continue
			}
			if idx := strings.Index(lower, tl); idx >= 0 {
				matchByteIdx = idx
				break
			}
		}
	}
	if matchByteIdx <= 0 {
		return string(runes[:maxRunes-1]) + "…"
	}
	runeIdx := utf8.RuneCountInString(collapsed[:min(matchByteIdx, len(collapsed))])
	half := maxRunes / 3
	start := max(0, runeIdx-half)
	end := min(len(runes), start+maxRunes)
	if end-start < maxRunes && start > 0 {
		start = max(0, end-maxRunes)
	}
	prefix := ""
	suffix := ""
	if start > 0 {
		prefix = "…"
	}
	if end < len(runes) {
		suffix = "…"
	}
	return prefix + string(runes[start:end]) + suffix
}
