package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"xbot/protocol"
	"xbot/tools"
)

// bgNotificationPayloadMetadataKey carries the encoded protocol.NotificationEnvelope
// JSON on InboundMessage.Metadata for idle-triggered notification turns and
// structured user turns (e.g. AskCard answers) so the eager-save user row and
// TurnStarted SSE event share the exact same structured UI payload.
const bgNotificationPayloadMetadataKey = protocol.MetadataNotificationPayload

// NotificationBatch is the unified output produced by BuildNotificationBatch for
// BOTH mid-turn (busy) and new-turn (idle) background notification delivery.
type NotificationBatch struct {
	Content       string
	Envelope      *protocol.NotificationEnvelope
	TriggerSource string
	FirstSender   string
}

// BuildNotificationBatch converts one or more pending BgNotifications into a
// single canonical user-role LLM message (<task-notification> / <user-interject>)
// plus its matching structured protocol.NotificationEnvelope for UI rendering.
//
// Single source of truth used by BOTH:
//   - Path A (busy mid-turn): runState.drainAndInjectBgNotifications
//   - Path B (idle new-turn): Agent.drainAndProcessNotifications
//   - Cancel/Restart cleanup: Agent.handleCancelledRun
func BuildNotificationBatch(
	ctx context.Context,
	offloadStore *OffloadStore,
	offloadSessionKey, sessionKey, workspace, userID string,
	notifs []tools.BgNotification,
) (NotificationBatch, bool) {
	if len(notifs) == 0 {
		return NotificationBatch{}, false
	}

	blocks := make([]string, 0, len(notifs))
	items := make([]protocol.NotificationItem, 0, len(notifs))
	cronCount, otherCount := 0, 0
	firstSender := ""

	maybeOffload := func(toolName, cmd, text string) string {
		if offloadStore == nil || text == "" {
			return text
		}
		if offloaded, ok := offloadStore.MaybeOffload(ctx, offloadSessionKey, sessionKey, toolName, cmd, text, workspace, "", userID); ok {
			GlobalMetrics.OffloadEvents.Add(1)
			GlobalMetrics.OffloadedItems.Add(1)
			return offloaded.Summary
		}
		return text
	}

	for idx, notif := range notifs {
		senderID := ""
		switch n := notif.(type) {
		case *tools.BackgroundTask:
			outputOverride := ""
			if n.Output != "" {
				off := maybeOffload("background_task_result", n.Command, n.Output)
				if off != n.Output {
					outputOverride = off
				}
			}
			body := tools.FormatBgTaskCompletion(n, outputOverride)
			id := "bg_" + n.ID
			blocks = append(blocks, formatTaskNotificationBlock("bg_task", id, body))
			h := tools.BgTaskHints(n)
			items = append(items, protocol.NotificationItem{
				Kind:      protocol.NotifyBgTask,
				ID:        n.ID,
				Title:     "后台任务完成",
				Task:      h.Task,
				Status:    h.Status,
				ExitCode:  h.ExitCode,
				ElapsedMS: h.ElapsedMS,
				Output:    h.Output,
				Error:     h.Error,
			})
			senderID = n.SenderID()
			otherCount++

		case *tools.InterruptedTaskNotice:
			if n == nil {
				continue
			}
			body := n.FormatNotification()
			id := "bg_" + n.Record.ID
			blocks = append(blocks, formatTaskNotificationBlock("bg_task", id, body))
			h := tools.InterruptedTaskHints(n)
			items = append(items, protocol.NotificationItem{
				Kind:   protocol.NotifyBgTask,
				ID:     n.Record.ID,
				Title:  "后台任务因重启中断",
				Task:   h.Task,
				Status: "interrupted",
				Output: h.Output,
				Error:  h.Error,
			})
			senderID = n.SenderID()
			otherCount++

		case *tools.SubAgentBgNotify:
			if n.Type != tools.SubAgentBgNotifyCompleted {
				continue // drop progress notifications
			}
			body := maybeOffload("bg_subagent_"+string(n.Type), n.Task, tools.FormatSubAgentBgNotify(n))
			id := fmt.Sprintf("bgsub_%s_%s", n.Role, n.Instance)
			blocks = append(blocks, formatTaskNotificationBlock("subagent", id, body))
			h := tools.SubAgentHints(n)
			items = append(items, protocol.NotificationItem{
				Kind:      protocol.NotifySubAgent,
				ID:        id,
				Title:     fmt.Sprintf("%s/%s", n.Role, n.Instance),
				Task:      h.Task,
				Role:      n.Role,
				Instance:  n.Instance,
				Status:    "completed",
				ElapsedMS: h.ElapsedMS,
				Output:    h.Output,
				Error:     h.Error,
			})
			senderID = n.SenderID()
			otherCount++

		case *tools.CronFired:
			body := fmt.Sprintf("⏰ A scheduled cron job has fired.\n\nMessage: %s", n.Message)
			id := fmt.Sprintf("cron_%s_%d", n.SessionKey(), idx)
			blocks = append(blocks, formatTaskNotificationBlock("cron", id, body))
			items = append(items, protocol.NotificationItem{
				Kind:    protocol.NotifyCron,
				ID:      id,
				Title:   "定时任务触发",
				Status:  "fired",
				Message: n.Message,
			})
			senderID = n.SenderID()
			cronCount++

		case *tools.AsyncMessageNotification:
			if n.Source == tools.AsyncSourceUserInterrupt {
				// User interject (⚡): now a first-class user-role message, so
				// image references pass straight through native multimodal parsing!
				id := fmt.Sprintf("interrupt_%d_%d", time.Now().UnixNano(), idx)
				blocks = append(blocks, fmt.Sprintf(
					"<user-interject id=%q>\n%s\n</user-interject>\n\n（用户中途补充，无需打断当前任务；如需要回应，完成当前步骤后顺带处理即可。）",
					id, n.Content,
				))
				items = append(items, protocol.NotificationItem{
					Kind:    protocol.NotifyUserInterrupt,
					ID:      id,
					Title:   "中途补充",
					Source:  n.Source,
					Message: n.Content,
				})
			} else {
				id := fmt.Sprintf("async_%d_%d", time.Now().UnixNano(), idx)
				blocks = append(blocks, formatTaskNotificationBlock("async", id, n.Content))
				items = append(items, protocol.NotificationItem{
					Kind:    protocol.NotifyAsyncMessage,
					ID:      id,
					Title:   "异步消息",
					Source:  n.Source,
					Message: n.Content,
				})
			}
			senderID = n.SenderID()
			otherCount++

		case *tools.StructuredNotice:
			id := fmt.Sprintf("structured_%d_%d", time.Now().UnixNano(), idx)
			body := structuredNoticeContent(n)
			blocks = append(blocks, formatTaskNotificationBlock("structured", id, body))
			items = append(items, protocol.NotificationItem{
				Kind:    protocol.NotifyStructured,
				ID:      id,
				Title:   structuredNoticeLabel(n.Kind),
				Source:  n.Kind,
				Message: n.Content,
			})
			senderID = n.SenderID()
			otherCount++

		case *tools.QueuedUserMessage:
			id := fmt.Sprintf("delivered_%d_%d", time.Now().UnixNano(), idx)
			body := deliveredMessageContent(n.Origin, n.Content)
			blocks = append(blocks, formatTaskNotificationBlock("delivered", id, body))
			items = append(items, protocol.NotificationItem{
				Kind:    protocol.NotifyDelivered,
				ID:      id,
				Title:   "消息已送达",
				Source:  n.Origin,
				Message: n.Content,
			})
			otherCount++

		default:
			continue
		}

		if firstSender == "" && senderID != "" {
			firstSender = senderID
		}
	}

	if len(blocks) == 0 {
		return NotificationBatch{}, false
	}

	return NotificationBatch{
		Content:       strings.Join(blocks, "\n\n"),
		Envelope:      protocol.NewNotificationEnvelope(items...),
		TriggerSource: bgSectionsTriggerSource(cronCount, otherCount),
		FirstSender:   firstSender,
	}, true
}

func formatTaskNotificationBlock(kind, id, body string) string {
	return fmt.Sprintf("<task-notification type=%q id=%q>\n%s\n</task-notification>", kind, id, strings.TrimSpace(body))
}

// BuildPreTurnEndNotification constructs the unified user-role notification for
// PreTurnEnd hooks (such as /goal continuation).
func BuildPreTurnEndNotification(iteration int, reason string) (string, *protocol.NotificationEnvelope) {
	id := fmt.Sprintf("pre_turn_end_%d", iteration)
	content := formatTaskNotificationBlock("pre_turn_end", id, reason)
	env := protocol.NewNotificationEnvelope(protocol.NotificationItem{
		Kind:    protocol.NotifyPreTurnEnd,
		ID:      id,
		Title:   "目标续跑提醒",
		Message: reason,
	})
	return content, env
}

// BuildCancelOrRestartNotification constructs the display-only notification row
// recorded when a run is cancelled by the user or paused for a graceful restart.
func BuildCancelOrRestartNotification(shuttingDown bool) (string, *protocol.NotificationEnvelope) {
	if shuttingDown {
		const msg = "Server is restarting gracefully. This turn was paused mid-execution and will resume automatically after startup."
		return formatTaskNotificationBlock("restart", "server_restarted", msg),
			protocol.NewNotificationEnvelope(protocol.NotificationItem{
				Kind:    protocol.NotifyRestarted,
				ID:      "server_restarted",
				Title:   "服务重启暂停",
				Status:  "paused",
				Message: msg,
			})
	}
	const msg = "User cancelled this run. Treat the previous turn as interrupted."
	return formatTaskNotificationBlock("cancel", "user_cancelled", msg),
		protocol.NewNotificationEnvelope(protocol.NotificationItem{
			Kind:    protocol.NotifyCancelled,
			ID:      "user_cancelled",
			Title:   "已取消本轮执行",
			Status:  "cancelled",
			Message: msg,
		})
}

// BuildInteractiveCancelNotification constructs the unified user-role cancel
// notification recorded when an interactive sub-agent is interrupted by its parent.
func BuildInteractiveCancelNotification(reason string) (string, *protocol.NotificationEnvelope) {
	if strings.TrimSpace(reason) == "" {
		reason = "interrupted by parent agent"
	}
	id := fmt.Sprintf("interactive_interrupt_%d", time.Now().UnixNano())
	return formatTaskNotificationBlock("cancel", id, reason),
		protocol.NewNotificationEnvelope(protocol.NotificationItem{
			Kind:    protocol.NotifyCancelled,
			ID:      id,
			Title:   "已中断子代理执行",
			Status:  "cancelled",
			Message: reason,
		})
}

// BuildSystemReminderNotification builds a hidden NotificationEnvelope for a
// persisted on-policy <system-reminder> user message (never rendered in chat UI).
func BuildSystemReminderNotification(iteration int) *protocol.NotificationEnvelope {
	return protocol.NewHiddenNotificationEnvelope(protocol.NotificationItem{
		Kind:  protocol.NotifySystemReminder,
		ID:    fmt.Sprintf("sys_rem_%d", iteration),
		Title: "系统提醒",
	})
}

// BuildDynamicContextNotification builds a hidden NotificationEnvelope for a
// persisted on-policy <dynamic-context> user message (never rendered in chat UI).
func BuildDynamicContextNotification(iteration int, cwd string) *protocol.NotificationEnvelope {
	return protocol.NewHiddenNotificationEnvelope(protocol.NotificationItem{
		Kind:    protocol.NotifyDynamicContext,
		ID:      fmt.Sprintf("dyn_ctx_%d", iteration),
		Title:   "工作目录变化",
		Message: cwd,
	})
}

// BuildCompactionNotification builds a hidden NotificationEnvelope for
// persisted compaction summary/continuation user messages (rendered via
// CompactionDivider instead of fake human bubbles).
func BuildCompactionNotification(kind string) *protocol.NotificationEnvelope {
	return protocol.NewHiddenNotificationEnvelope(protocol.NotificationItem{
		Kind:   protocol.NotifyCompaction,
		Source: kind,
		Title:  "上下文压缩",
	})
}

// BuildAutoRetryNotification builds a compact visible SystemEventCard envelope
// for engine-injected continuation nudges (e.g. output truncation or empty reply).
func BuildAutoRetryNotification(iteration int, reasonKind string, attempt, maxAttempts int, nudge string) (string, *protocol.NotificationEnvelope) {
	title := fmt.Sprintf("自动续跑（第 %d/%d 次）", attempt, maxAttempts)
	status := "retrying"
	switch reasonKind {
	case "length_truncated":
		title = fmt.Sprintf("输出触顶，自动续跑（第 %d/%d 次）", attempt, maxAttempts)
	case "empty_reply":
		title = fmt.Sprintf("空回复，自动续跑（第 %d/%d 次）", attempt, maxAttempts)
	}
	id := fmt.Sprintf("auto_retry_%s_%d_%d", reasonKind, iteration, attempt)
	env := protocol.NewNotificationEnvelope(protocol.NotificationItem{
		Kind:    protocol.NotifyAutoRetry,
		ID:      id,
		Title:   title,
		Source:  reasonKind,
		Status:  status,
		Message: nudge,
	})
	return nudge, env
}

// BuildLLMErrorNotification builds a display-only SystemEventCard envelope
// replacing the legacy synthetic "reqerr" tool card when an LLM call fails.
func BuildLLMErrorNotification(iteration int, summary, detail string) (string, *protocol.NotificationEnvelope) {
	id := fmt.Sprintf("llm_error_%d", iteration)
	env := protocol.NewNotificationEnvelope(protocol.NotificationItem{
		Kind:    protocol.NotifyLLMError,
		ID:      id,
		Title:   "LLM 请求失败",
		Status:  "error",
		Message: summary,
		Error:   detail,
	})
	return formatTaskNotificationBlock("llm_error", id, summary), env
}

// BuildTruncatedNotification builds a display-only SystemEventCard envelope
// replacing the legacy synthetic "truncated" tool card when final output hits
// max_output_tokens.
func BuildTruncatedNotification(iteration int, contentLen, maxOutput int) (string, *protocol.NotificationEnvelope) {
	id := fmt.Sprintf("truncated_%d", iteration)
	detail := fmt.Sprintf("finish_reason=length, content_len=%d, max_output=%d", contentLen, maxOutput)
	env := protocol.NewNotificationEnvelope(protocol.NotificationItem{
		Kind:    protocol.NotifyTruncated,
		ID:      id,
		Title:   "输出达到长度上限",
		Status:  "truncated",
		Message: "回复因 max_output_tokens 截断，可使用 /set-llm max_output_tokens=<n> 调大上限。",
		Output:  detail,
	})
	return formatTaskNotificationBlock("truncated", id, detail), env
}

// recordLiveIterationNotification attaches a mid-turn notification envelope to
// the in-memory live iteration history (and active snapshot if still on the
// same iteration) so SSE reconnects / GetActiveProgress preserve inline cards.
func (a *Agent) recordLiveIterationNotification(progressKey string, iteration int, env protocol.NotificationEnvelope) {
	if a == nil {
		return
	}
	cp := cloneNotificationEnvelope(env)
	if histPtr, ok := a.iterationHistories.Load(progressKey); ok {
		hist := progressHistoryWithoutNested(*histPtr.(*[]protocol.ProgressEvent))
		updated := false
		for i := len(hist) - 1; i >= 0; i-- {
			if hist[i].Iteration == iteration {
				hist[i].Notifications = append(hist[i].Notifications, cp)
				updated = true
				break
			}
		}
		if updated {
			a.iterationHistories.Store(progressKey, &hist)
			return
		}
	}
	if prev, ok := a.lastProgressSnapshot.Load(progressKey); ok {
		pe := cloneProgressEvent(prev.(*protocol.ProgressEvent))
		if pe != nil && (iteration == 0 || pe.Iteration == iteration) {
			pe.Notifications = append(pe.Notifications, cp)
			a.lastProgressSnapshot.Store(progressKey, pe)
		}
	}
}
