package protocol

import (
	"encoding/json"
	"strings"
)

// NotificationSchema identifies NotificationEnvelope payloads persisted in
// session_messages.record_data so they never collide with group-message
// envelopes or control records stored in the same column.
const NotificationSchema = "xbot.notification/v1"

// MetadataNotificationPayload carries an encoded NotificationEnvelope JSON string
// on bus.InboundMessage.Metadata so eager-save user rows and TurnStart SSE events
// persist and stream the exact structured UI payload across main and subagent turns.
const MetadataNotificationPayload = "xbot_internal_bg_notification_payload"

// NotificationKind classifies a structured system/async notification event.
type NotificationKind string

const (
	NotifyBgTask         NotificationKind = "bg_task"
	NotifySubAgent       NotificationKind = "subagent"
	NotifyCron           NotificationKind = "cron"
	NotifyUserInterrupt  NotificationKind = "interrupt"
	NotifyAsyncMessage   NotificationKind = "async"
	NotifyDelivered      NotificationKind = "delivered"
	NotifyStructured     NotificationKind = "structured"
	NotifyPreTurnEnd     NotificationKind = "pre_turn_end"
	NotifyLoopDetected   NotificationKind = "loop"
	NotifyCancelled      NotificationKind = "cancel"
	NotifyRestarted      NotificationKind = "restart"
	NotifySystemReminder NotificationKind = "system_reminder"
	NotifyDynamicContext NotificationKind = "dynamic_context"
	NotifyAutoRetry      NotificationKind = "auto_retry"
	NotifyLLMError       NotificationKind = "llm_error"
	NotifyTruncated      NotificationKind = "truncated"
	NotifyCompaction     NotificationKind = "compaction"
	NotifyAskAnswer      NotificationKind = "ask_answer"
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
	Selected  []string         `json:"selected,omitempty"`
	Note      string           `json:"note,omitempty"`
	Mode      string           `json:"mode,omitempty"`
}

// NotificationEnvelope is the canonical structured payload stored in
// session_messages.record_data and transmitted over SSE and /api/history.
type NotificationEnvelope struct {
	Schema string             `json:"schema"`
	Hidden bool               `json:"hidden,omitempty"`
	Items  []NotificationItem `json:"items"`
}

// IsHiddenNotificationKind reports whether a notification kind is persisted for
// LLM/RL on-policy fidelity and MUST never be rendered in chat UIs.
func IsHiddenNotificationKind(kind NotificationKind) bool {
	switch kind {
	case NotifySystemReminder, NotifyDynamicContext, NotifyCompaction:
		return true
	default:
		return false
	}
}

// IsHidden reports whether the envelope should be hidden from all user-facing
// timelines (Web/Harmony/CLI) while remaining persisted in DB and RL exports.
func (e *NotificationEnvelope) IsHidden() bool {
	if e == nil {
		return false
	}
	if e.Hidden {
		return true
	}
	if len(e.Items) == 0 {
		return false
	}
	for _, it := range e.Items {
		if !IsHiddenNotificationKind(it.Kind) {
			return false
		}
	}
	return true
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

// NewHiddenNotificationEnvelope builds a hidden NotificationEnvelope persisted
// for LLM/RL on-policy fidelity and skipped by all user-facing history renderers.
func NewHiddenNotificationEnvelope(items ...NotificationItem) *NotificationEnvelope {
	if len(items) == 0 {
		return nil
	}
	return &NotificationEnvelope{
		Schema: NotificationSchema,
		Hidden: true,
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

// BuildAskAnswerNotification builds the canonical structured NotificationEnvelope
// for a confirmed AskCard answer so Web/Harmony/CLI render a dedicated decision
// receipt instead of a plain user chat bubble while keeping session_messages.content
// clean and on-policy for LLM/RL trajectories.
func BuildAskAnswerNotification(card *AskCard) *NotificationEnvelope {
	if card == nil {
		return nil
	}
	var selected []string
	var note string
	if card.Answer != nil {
		if len(card.Answer.SelectedIDs) > 0 {
			labelMap := make(map[string]string, len(card.Options))
			for _, o := range card.Options {
				labelMap[o.ID] = o.Label
			}
			selected = make([]string, 0, len(card.Answer.SelectedIDs))
			for _, id := range card.Answer.SelectedIDs {
				if lbl, ok := labelMap[id]; ok && strings.TrimSpace(lbl) != "" {
					selected = append(selected, strings.TrimSpace(lbl))
				} else if strings.TrimSpace(id) != "" {
					selected = append(selected, strings.TrimSpace(id))
				}
			}
		}
		note = strings.TrimSpace(card.Answer.FreeText)
	}
	summary := ""
	switch {
	case len(selected) > 0 && note != "":
		summary = strings.Join(selected, " / ") + " — " + note
	case len(selected) > 0:
		summary = strings.Join(selected, " / ")
	case note != "":
		summary = note
	default:
		summary = "已确认继续"
	}
	status := "answered"
	if len(selected) == 0 && note == "" {
		status = "confirmed"
	}
	return NewNotificationEnvelope(NotificationItem{
		Kind:     NotifyAskAnswer,
		ID:       card.ID,
		Title:    strings.TrimSpace(card.Title),
		Mode:     strings.TrimSpace(card.Mode),
		Status:   status,
		Selected: selected,
		Note:     note,
		Message:  summary,
	})
}
