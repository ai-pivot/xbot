package protocol

import (
	"encoding/json"
	"strings"
)

// NotificationSchema identifies NotificationEnvelope payloads persisted in
// session_messages.record_data so they never collide with group-message
// envelopes or control records stored in the same column.
const NotificationSchema = "xbot.notification/v1"

// NotificationKind classifies a structured system/async notification event.
type NotificationKind string

const (
	NotifyBgTask        NotificationKind = "bg_task"
	NotifySubAgent      NotificationKind = "subagent"
	NotifyCron          NotificationKind = "cron"
	NotifyUserInterrupt NotificationKind = "interrupt"
	NotifyAsyncMessage  NotificationKind = "async"
	NotifyDelivered     NotificationKind = "delivered"
	NotifyStructured    NotificationKind = "structured"
	NotifyPreTurnEnd    NotificationKind = "pre_turn_end"
	NotifyLoopDetected  NotificationKind = "loop"
	NotifyCancelled     NotificationKind = "cancel"
	NotifyRestarted     NotificationKind = "restart"
)

// NotificationItem is one structured event inside a NotificationEnvelope.
// Rendered natively by Web/Harmony/CLI SystemEventCard without regex-parsing
// LLM-facing text.
type NotificationItem struct {
	Kind      NotificationKind `json:"kind"`
	ID        string           `json:"id,omitempty"`
	Title     string           `json:"title,omitempty"`
	Task      string           `json:"task,omitempty"`
	Role      string           `json:"role,omitempty"`
	Instance  string           `json:"instance,omitempty"`
	Status    string           `json:"status,omitempty"`
	ExitCode  *int             `json:"exit_code,omitempty"`
	ElapsedMS int64            `json:"elapsed_ms,omitempty"`
	Source    string           `json:"source,omitempty"`
	Message   string           `json:"message,omitempty"`
	Output    string           `json:"output,omitempty"`
	Error     string           `json:"error,omitempty"`
}

// NotificationEnvelope is the canonical structured payload stored in
// session_messages.record_data and transmitted over SSE and /api/history.
type NotificationEnvelope struct {
	Schema string             `json:"schema"`
	Items  []NotificationItem `json:"items"`
}

// NotificationInjectedInfo carries a mid-turn notification event on
// ProgressEvent (Phase == "notification_injected") so live clients render
// inline SystemEventCards at the exact iteration boundary before history reload.
type NotificationInjectedInfo struct {
	Iteration    int                  `json:"iteration"`
	HistoryID    int64                `json:"history_id,omitempty"`
	Content      string               `json:"content,omitempty"`
	Notification NotificationEnvelope `json:"notification"`
}

// NewNotificationEnvelope builds a schema-tagged NotificationEnvelope.
func NewNotificationEnvelope(items ...NotificationItem) *NotificationEnvelope {
	if len(items) == 0 {
		return nil
	}
	return &NotificationEnvelope{
		Schema: NotificationSchema,
		Items:  items,
	}
}

// EncodeNotificationEnvelope marshals env to compact JSON for record_data.
// Returns "" when env is nil or empty.
func EncodeNotificationEnvelope(env *NotificationEnvelope) string {
	if env == nil || len(env.Items) == 0 {
		return ""
	}
	cp := *env
	if cp.Schema == "" {
		cp.Schema = NotificationSchema
	}
	b, err := json.Marshal(&cp)
	if err != nil {
		return ""
	}
	return string(b)
}

// ParseNotificationEnvelope decodes a NotificationEnvelope from record_data.
// Strictly validates Schema == NotificationSchema so unrelated record_data
// payloads (group envelopes, compaction metadata, etc.) return (nil, false).
func ParseNotificationEnvelope(raw string) (*NotificationEnvelope, bool) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "{") || !strings.Contains(s, NotificationSchema) {
		return nil, false
	}
	var env NotificationEnvelope
	if err := json.Unmarshal([]byte(s), &env); err != nil {
		return nil, false
	}
	if env.Schema != NotificationSchema || len(env.Items) == 0 {
		return nil, false
	}
	return &env, true
}
