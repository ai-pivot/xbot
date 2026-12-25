package llm

import (
	"fmt"
	"strings"
)

// SyntheticToolPrefixes lists legacy internal synthetic notification tool names
// from pre-unification SQLite sessions. New notifications are stored natively
// as user-role <task-notification> messages with structured NotificationEnvelope
// in RecordData; these prefixes remain ONLY for read-only compatibility with
// existing historical sessions.
var SyntheticToolPrefixes = []string{
	"background_task_result", // bg task completion notification
	"bg_subagent_",           // subagent notification (bg_subagent_completed etc.)
	"cron_fired",             // cron trigger notification
	"delivered_message",      // queued user message delivery confirmation
	"pre_turn_end",           // PreTurnEnd hook injection
	"user_cancelled",         // cancel marker
	"loop_detected",          // loop breaker fake tool result
	"ask_user",               // AskUser fake tool result
	"user_interrupt",         // ⚡ interject injected into the active turn
	"async_message",          // peer/webhook/UI-action async message injection
	"structured_notice",      // structured card action callback notification
	"structured_message",     // structured priority queue notice
}

const notificationSchemaMarker = `"xbot.notification/v1"`

// IsSyntheticToolName reports whether name is a legacy injected notification tool.
func IsSyntheticToolName(name string) bool {
	for _, p := range SyntheticToolPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// isSyntheticAssistantPairStart reports whether msgs[i] and msgs[i+1] form a
// legacy engine-injected synthetic notification pair (empty assistant with a
// single synthetic tool call + matching tool result).
func isSyntheticAssistantPairStart(msgs []ChatMessage, i int) bool {
	if i+1 >= len(msgs) {
		return false
	}
	a := msgs[i]
	t := msgs[i+1]
	if a.Role != "assistant" || a.Content != "" || a.ReasoningContent != "" || len(a.ToolCalls) != 1 {
		return false
	}
	tc := a.ToolCalls[0]
	if !IsSyntheticToolName(tc.Name) {
		return false
	}
	return t.Role == "tool" && t.ToolCallID == tc.ID && t.ToolName == tc.Name
}

func isNotificationUserMessage(m ChatMessage) bool {
	if m.Role != "user" {
		return false
	}
	if strings.Contains(m.RecordData, notificationSchemaMarker) {
		return true
	}
	trimmed := strings.TrimSpace(m.Content)
	return strings.HasPrefix(trimmed, "<task-notification") ||
		strings.HasPrefix(trimmed, "<user-interject") ||
		strings.HasPrefix(trimmed, "<system-reminder") ||
		strings.HasPrefix(trimmed, "<dynamic-context")
}

// IsTrailingSyntheticNotification reports whether the tail of msgs is a system
// notification message (unified user-role notification envelope, <task-notification>,
// <user-interject>, or legacy synthetic tool result). System reminders must NOT
// be attached onto notification-only tails.
func IsTrailingSyntheticNotification(msgs []ChatMessage) bool {
	if len(msgs) == 0 {
		return false
	}
	last := msgs[len(msgs)-1]
	if last.Role == "tool" && IsSyntheticToolName(last.ToolName) {
		return true
	}
	return isNotificationUserMessage(last)
}

// RewriteSyntheticPairsForLLM prepares a conversation slice for the LLM wire
// (and session export) by:
//  1. Coalescing consecutive user-role messages with "\n\n" whenever at least
//     one side is a system notification (preserving strict role alternation
//     when notifications arrive back-to-back or adjacent to a user turn, while
//     leaving non-notification pairs such as verbatim compaction prefixes intact).
//  2. Read-only legacy compatibility: converting any historical fake synthetic
//     tool pairs from pre-unification DB rows into user-role <task-notification>
//     blocks.
//
// Fast path: returns msgs unchanged with zero allocations for clean sessions
// (the common case for all unified notifications).
func RewriteSyntheticPairsForLLM(msgs []ChatMessage) []ChatMessage {
	needsWork := false
	for i := 0; i < len(msgs); i++ {
		if isSyntheticAssistantPairStart(msgs, i) {
			needsWork = true
			break
		}
		if i > 0 && msgs[i].Role == "user" && msgs[i-1].Role == "user" &&
			(isNotificationUserMessage(msgs[i]) || isNotificationUserMessage(msgs[i-1])) {
			needsWork = true
			break
		}
	}
	if !needsWork {
		return msgs
	}

	out := make([]ChatMessage, 0, len(msgs))
	appendUser := func(u ChatMessage) {
		if len(out) > 0 && out[len(out)-1].Role == "user" &&
			(isNotificationUserMessage(out[len(out)-1]) || isNotificationUserMessage(u)) {
			if out[len(out)-1].Content == "" {
				out[len(out)-1].Content = u.Content
			} else if u.Content != "" {
				out[len(out)-1].Content += "\n\n" + u.Content
			}
			return
		}
		out = append(out, u)
	}

	for i := 0; i < len(msgs); i++ {
		if isSyntheticAssistantPairStart(msgs, i) {
			tc := msgs[i].ToolCalls[0]
			toolMsg := msgs[i+1]
			block := fmt.Sprintf(
				"<task-notification type=%q id=%q>\n%s\n</task-notification>",
				tc.Name, tc.ID, toolMsg.Content,
			)
			u := NewUserMessage(block)
			u.TurnID = toolMsg.TurnID
			u.Iteration = toolMsg.Iteration
			u.Timestamp = toolMsg.Timestamp
			appendUser(u)
			i++ // consume paired legacy synthetic tool message
			continue
		}
		if msgs[i].Role == "user" {
			appendUser(msgs[i])
			continue
		}
		out = append(out, msgs[i])
	}
	return out
}
