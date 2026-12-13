package tools

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"xbot/internal/sessionaddr"
	"xbot/internal/textutil"
	"xbot/llm"
	log "xbot/logger"
	"xbot/storage/common"
)

// TaskStatusTool returns the current status of one or more background tasks.
type TaskStatusTool struct{}

func (t *TaskStatusTool) Name() string   { return "task_status" }
func (t *TaskStatusTool) Required() bool { return false }
func (t *TaskStatusTool) Description() string {
	return `Check the status of asynchronous task(s): Shell background tasks, background sub-agents, or structured user questions/cards (ask-..., card-...).

task_id is an ARRAY of task ID strings — check multiple tasks in ONE call:
  - Single task:  task_id: ["3f8f492a"] or ["ask-..."]
  - Multiple:     task_id: ["3f8f492a", "sub-def456", "ask-..."]
  - Each ID's status is reported independently; unknown IDs are listed as errors without aborting the rest.

If a task is still running / waiting_user, continue independent work (results arrive automatically as notifications) or call task_wait if your next step depends on it. Do not poll task_status in a loop.

Parameters (JSON):
  - task_id: array of strings — the task ID(s) to check`
}

func (t *TaskStatusTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		// Pure array type (NOT a string/array union) — see task_wait.go for rationale.
		// Execute tolerates a bare string for backward compatibility.
		{Name: "task_id", Type: "array", Items: &llm.ToolParamItems{Type: "string"}, Description: "Array of background task IDs to check. Single task: [\"abc123\"]. Pass IDs EXACTLY as shown in the tool result (no 'bg:' prefix).", Required: true},
	}
}

func (t *TaskStatusTool) Execute(toolCtx *ToolContext, input string) (*ToolResult, error) {
	if toolCtx == nil {
		return nil, fmt.Errorf("background tasks not supported")
	}

	params, err := parseToolArgs[struct {
		TaskID json.RawMessage `json:"task_id"`
	}](input)
	if err != nil {
		return nil, err
	}

	taskIDs, err := parseTaskIDs(params.TaskID)
	if err != nil {
		return nil, err
	}
	if len(taskIDs) == 0 {
		return nil, fmt.Errorf("task_id is required (string or array of strings)")
	}

	// Single task — exact same output as before (backward compatible).
	if len(taskIDs) == 1 {
		id := taskIDs[0]
		if toolCtx.BgTaskManager != nil {
			// Shell background task first, then background sub-agent task, then persisted DB fallback.
			if task, err := toolCtx.BgTaskManager.Status(id); err == nil && canAccessTask(toolCtx, task.SessionKey(), task.SenderID()) {
				return NewResult(formatTask(task)), nil
			}
			if subTask, err := toolCtx.BgTaskManager.SubAgentStatus(id); err == nil && canAccessTask(toolCtx, subTask.sessionKey, subTask.senderID) {
				return NewResult(formatSubAgentTask(subTask)), nil
			}
			if rec, err := toolCtx.BgTaskManager.PersistedRecord(id); err == nil && rec != nil && canAccessTask(toolCtx, sessionaddr.Key(rec.Channel, rec.ChatID), rec.SenderID) {
				return NewResult(formatPersistedTask(rec)), nil
			}
		}
		if it, ok := GetInteractionTask(id); ok && canAccessTask(toolCtx, it.sessionKey, it.senderID) {
			return NewResult(formatInteractionTask(it)), nil
		}
		return nil, fmt.Errorf("task %s not found", id)
	}

	// Multiple tasks — per-ID tolerant aggregation: an unknown ID is reported
	// in the output instead of aborting the whole query.
	var sb strings.Builder
	fmt.Fprintf(&sb, "Status of %d tasks:\n", len(taskIDs))
	for _, id := range taskIDs {
		if toolCtx.BgTaskManager != nil {
			if task, err := toolCtx.BgTaskManager.Status(id); err == nil && canAccessTask(toolCtx, task.SessionKey(), task.SenderID()) {
				fmt.Fprintf(&sb, "\n%s\n", formatTask(task))
				continue
			}
			if subTask, err := toolCtx.BgTaskManager.SubAgentStatus(id); err == nil && canAccessTask(toolCtx, subTask.sessionKey, subTask.senderID) {
				fmt.Fprintf(&sb, "\n%s\n", formatSubAgentTask(subTask))
				continue
			}
			if rec, err := toolCtx.BgTaskManager.PersistedRecord(id); err == nil && rec != nil && canAccessTask(toolCtx, sessionaddr.Key(rec.Channel, rec.ChatID), rec.SenderID) {
				fmt.Fprintf(&sb, "\n%s\n", formatPersistedTask(rec))
				continue
			}
		}
		if it, ok := GetInteractionTask(id); ok && canAccessTask(toolCtx, it.sessionKey, it.senderID) {
			fmt.Fprintf(&sb, "\n%s\n", formatInteractionTask(it))
			continue
		}
		fmt.Fprintf(&sb, "\nTask: %s\nStatus: not found (no background task, sub-agent, or structured interaction with this ID)\n", id)
	}
	return NewResult(sb.String()), nil
}

// TaskKillTool terminates one or more running background tasks.
type TaskKillTool struct{}

func (t *TaskKillTool) Name() string   { return "task_kill" }
func (t *TaskKillTool) Required() bool { return false }
func (t *TaskKillTool) Description() string {
	return `Terminate running background task(s). All child processes of each task will be killed.

task_id is an ARRAY of task ID strings — kill multiple tasks in ONE call:
  - Single task:  task_id: ["bg-abc123"]
  - Multiple:     task_id: ["bg-abc123", "sub-def456"]
  - Each ID's result is reported independently (killed / cancelled / not found); failures do not abort the rest
  - Use with care in batch mode — verify the IDs before killing

Parameters (JSON):
  - task_id: array of strings — the task ID(s) to kill`
}

func (t *TaskKillTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		// Pure array type (NOT a string/array union) — see task_wait.go for rationale.
		// Execute tolerates a bare string for backward compatibility.
		{Name: "task_id", Type: "array", Items: &llm.ToolParamItems{Type: "string"}, Description: "Array of background task IDs to kill. Single task: [\"abc123\"]. Pass IDs EXACTLY as shown in the tool result (no 'bg:' prefix).", Required: true},
	}
}

func (t *TaskKillTool) Execute(toolCtx *ToolContext, input string) (*ToolResult, error) {
	if toolCtx == nil || toolCtx.BgTaskManager == nil {
		return nil, fmt.Errorf("background tasks not supported")
	}

	params, err := parseToolArgs[struct {
		TaskID json.RawMessage `json:"task_id"`
	}](input)
	if err != nil {
		return nil, err
	}

	taskIDs, err := parseTaskIDs(params.TaskID)
	if err != nil {
		return nil, err
	}
	if len(taskIDs) == 0 {
		return nil, fmt.Errorf("task_id is required (string or array of strings)")
	}

	// Single task — exact same output as before (backward compatible).
	if len(taskIDs) == 1 {
		id := taskIDs[0]
		// Shell background task first.
		if task, err := toolCtx.BgTaskManager.Status(id); err == nil && canAccessTask(toolCtx, task.SessionKey(), task.SenderID()) {
			if err := toolCtx.BgTaskManager.Kill(id); err == nil {
				log.WithField("task_id", id).Info("Background task killed by user")
				return NewResult(fmt.Sprintf("Task %s killed successfully.", id)), nil
			}
		}
		// Background sub-agent task: cancel its context (interrupt).
		if subTask, serr := toolCtx.BgTaskManager.SubAgentStatus(id); serr == nil && canAccessTask(toolCtx, subTask.sessionKey, subTask.senderID) {
			if subTask.cancel != nil {
				subTask.cancel()
			}
			log.WithFields(log.Fields{"task_id": id, "role": subTask.Role}).Info("Background sub-agent task cancelled by user")
			return NewResult(fmt.Sprintf("Sub-agent task %s cancelled (interrupting role %q).", id, subTask.Role)), nil
		}
		return NewErrorResult(fmt.Sprintf("Failed to kill task %s: task not found", id)), nil
	}

	// Multiple tasks — per-ID aggregation; each result is reported explicitly
	// so the model can see exactly which IDs were killed and which failed.
	var sb strings.Builder
	fmt.Fprintf(&sb, "Kill results for %d tasks:", len(taskIDs))
	for _, id := range taskIDs {
		if task, err := toolCtx.BgTaskManager.Status(id); err == nil && canAccessTask(toolCtx, task.SessionKey(), task.SenderID()) {
			if err := toolCtx.BgTaskManager.Kill(id); err == nil {
				log.WithField("task_id", id).Info("Background task killed by user")
				fmt.Fprintf(&sb, "\n- Task %s: killed successfully", id)
				continue
			}
		}
		if subTask, serr := toolCtx.BgTaskManager.SubAgentStatus(id); serr == nil && canAccessTask(toolCtx, subTask.sessionKey, subTask.senderID) {
			if subTask.cancel != nil {
				subTask.cancel()
			}
			log.WithFields(log.Fields{"task_id": id, "role": subTask.Role}).Info("Background sub-agent task cancelled by user")
			fmt.Fprintf(&sb, "\n- Sub-agent task %s: cancelled (interrupting role %q)", id, subTask.Role)
			continue
		}
		fmt.Fprintf(&sb, "\n- Task %s: FAILED — task not found", id)
	}
	return NewResult(sb.String()), nil
}

// TaskReadTool reads the full output of a completed (or running) background task.
type TaskReadTool struct{}

func (t *TaskReadTool) Name() string   { return "task_read" }
func (t *TaskReadTool) Required() bool { return false }
func (t *TaskReadTool) Description() string {
	return `Read the full output of a background task, the recent progress of a background sub-agent, or the full state and user reply of a structured question/card.

  - Shell/background task ID (raw hex, e.g. "3f8f492a") → full output buffer.
  - Sub-agent ID (e.g. "sub-1eefac7a") → the same recent-progress dump as
    SubAgent(action="inspect"): status, task, last reply, recent iterations.
  - Structured interaction ID (e.g. "ask-..." or "card-...") → card status,
    original prompt/questions, and the user's structured answer/decision once resolved.

Parameters (JSON):
  - task_id: string, the task / sub-agent / structured question ID to read
  - tail: number (optional), last N output characters (Shell tasks) / number of
    recent iterations to show (sub-agents, default 5)`
}

func (t *TaskReadTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		{Name: "task_id", Type: "string", Description: "The background task, sub-agent, or structured interaction ID to read", Required: true},
		{Name: "tail", Type: "number", Description: "Shell tasks: only return the last N characters of output (default: all). Sub-agents: how many recent iterations to show (default: 5).", Required: false},
	}
}

func (t *TaskReadTool) Execute(toolCtx *ToolContext, input string) (*ToolResult, error) {
	if toolCtx == nil {
		return nil, fmt.Errorf("background tasks not supported")
	}

	params, err := parseToolArgs[struct {
		TaskID string `json:"task_id"`
		Tail   int    `json:"tail"`
	}](input)
	if err != nil {
		return nil, err
	}

	if toolCtx.BgTaskManager != nil {
		task, serr := toolCtx.BgTaskManager.Status(params.TaskID)
		if serr == nil && !canAccessTask(toolCtx, task.SessionKey(), task.SenderID()) {
			return nil, fmt.Errorf("task %s not found", params.TaskID)
		}
		if serr == nil {
			maxRead := params.Tail
			if maxRead <= 0 {
				maxRead = 256 * 1024
			}
			// Prefer ReadTaskOutput when disk log is configured so >50KB outputs aren't lost;
			// fall back cleanly to CurrentOutput for pure in-memory managers.
			output, _, _, _, hasMore, _, rerr := toolCtx.BgTaskManager.ReadTaskOutput(params.TaskID, maxRead, -1)
			if rerr != nil || (output == "" && task.CurrentOutput() != "") {
				output = task.CurrentOutput()
				if params.Tail > 0 && len(output) > params.Tail {
					output = "... (truncated) ...\n" + truncateTailUTF8(output, params.Tail)
				}
			} else if (hasMore || (params.Tail > 0 && len(output) > params.Tail)) && output != "" {
				if params.Tail > 0 && len(output) > params.Tail {
					output = truncateTailUTF8(output, params.Tail)
				}
				output = "... (truncated) ...\n" + output
			}

			if output == "" {
				return NewResult(fmt.Sprintf("Task %s has no output yet.", task.ID)), nil
			}

			body := fmt.Sprintf("[Task %s output (%s, %d bytes)]\n%s", task.ID, task.Status, len(output), output)
			if task.Status == BgTaskRunning {
				// 读取目标还在跑 —— 直接劝退轮询（读几次也是白读，结束会自动通知）。
				body += fmt.Sprintf("\n⏳ Task is still running.\n%s", runningTaskGuidanceBody)
			}
			return NewResult(body), nil
		}
		// Sub-agent task: sub-agent runs have no streaming output buffer — their
		// progress lives in the interactive session. Read it with EXACTLY the same
		// logic as SubAgent(action="inspect") so both entry points agree.
		if subTask, subErr := toolCtx.BgTaskManager.SubAgentStatus(params.TaskID); subErr == nil && canAccessTask(toolCtx, subTask.sessionKey, subTask.senderID) {
			tailCount := params.Tail
			if tailCount <= 0 {
				tailCount = 5
			}
			if im, ok := toolCtx.Manager.(InteractiveSubAgentManager); ok && im != nil {
				out, ierr := im.InspectInteractive(toolCtx, subTask.Role, subTask.Instance, tailCount)
				if ierr == nil {
					return NewResult(out), nil
				}
				// Session gone (unloaded / already consolidated) — say what the ID
				// refers to instead of a bare error.
				return NewResult(fmt.Sprintf(
					"Sub-agent %s (role %q, instance %q, status: %s) has no readable session: %v\nUse task_status %q for its last known state.",
					params.TaskID, subTask.Role, subTask.Instance, subTask.Status, ierr, params.TaskID)), nil
			}
			return NewResult(fmt.Sprintf(
				"Sub-agent task %s: no streaming output — sub-agent progress is read from its interactive session.\nUse task_status %q for status (role %q, status: %s), or SubAgent(action=\"inspect\", role=%q, instance=%q).",
				params.TaskID, params.TaskID, subTask.Role, subTask.Status, subTask.Role, subTask.Instance)), nil
		}
		// Persisted task fallback (completed earlier or interrupted across xbot-server restart).
		maxRead := params.Tail
		if maxRead <= 0 {
			maxRead = 256 * 1024
		}
		if output, _, _, totalBytes, hasMore, rec, rerr := toolCtx.BgTaskManager.ReadTaskOutput(params.TaskID, maxRead, -1); rerr == nil && rec != nil && canAccessTask(toolCtx, sessionaddr.Key(rec.Channel, rec.ChatID), rec.SenderID) {
			if params.Tail > 0 && len(output) > params.Tail {
				output = "... (truncated) ...\n" + truncateTailUTF8(output, params.Tail)
			} else if hasMore && output != "" {
				output = fmt.Sprintf("... (showing tail %d of %d bytes; full log: %s) ...\n", len(output), totalBytes, rec.LogPath) + output
			}
			if output == "" {
				return NewResult(formatPersistedTask(rec)), nil
			}
			return NewResult(fmt.Sprintf("[Task %s output (%s, %d bytes)]\n%s", rec.ID, rec.Status, len(output), output)), nil
		}
	}

	// Structured interaction task (ask_user / report card).
	if it, ok := GetInteractionTask(params.TaskID); ok && canAccessTask(toolCtx, it.sessionKey, it.senderID) {
		return NewResult(formatInteractionTask(it)), nil
	}

	return nil, fmt.Errorf("task %s not found", params.TaskID)
}

// runningTaskGuidanceBody is the SINGLE anti-poll guidance attached whenever the
// agent inspects something that is STILL RUNNING (task_status / task_read).
const runningTaskGuidanceBody = "⛔ Do NOT keep calling task_status/task_read to poll it — each call is a wasted turn.\n" +
	"✅ The result is delivered to you AUTOMATICALLY as a notification when it finishes.\n" +
	"→ Continue other useful work if you have any, or call task_wait (task_id=[...]) once if your next step depends on this result.\n" +
	"(Non-blocking status check: task_status (task_id=[...]).)\n"

// PollingHint 是给模型的"别轮询"提示 —— **单一实现**，由 task_status / task_read /
// SubAgent(inspect) 的返回统一复用：后台任务与子代理完成时会**自动以通知送达**，
// 反复调用这些工具只是白白消耗轮次（用户 2026-09-15 明确要求把这句话放进返回里）。
const PollingHint = "\n💡 不要反复轮询本工具：后台任务/子代理完成时会**自动以通知送达**；" +
	"请继续做其他有意义的事，只在真正需要时做一次性查询。\n"

// formatInteractionTask formats a structured interaction task (ask_user / report)
// for task_status, task_read, and task_wait output.
func formatInteractionTask(it *InteractionTask) string {
	if it == nil {
		return "Interaction Task: not found\n"
	}
	elapsed := time.Since(it.StartedAt).Round(time.Second)
	if it.FinishedAt != nil {
		elapsed = it.FinishedAt.Sub(it.StartedAt).Round(time.Second)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Interaction Task: %s\n", it.ID)
	if it.Kind != "" {
		fmt.Fprintf(&sb, "Kind: %s\n", it.Kind)
	}
	if it.MessageID > 0 {
		fmt.Fprintf(&sb, "Card ID: #%d\n", it.MessageID)
	}
	fmt.Fprintf(&sb, "Status: %s\n", it.Status)
	fmt.Fprintf(&sb, "Elapsed: %s\n", elapsed)
	if it.Prompt != "" {
		fmt.Fprintf(&sb, "Prompt: %s\n", TruncateHeadPreview(it.Prompt, 600))
	}
	if it.Questions != "" {
		fmt.Fprintf(&sb, "Questions:\n%s\n", it.Questions)
	}
	if it.Result != "" {
		fmt.Fprintf(&sb, "\nReply:\n%s\n", it.Result)
	} else if it.Status == InteractionTaskStatusWaiting {
		fmt.Fprintf(&sb, "\n⏳ Waiting for user response.\n%s", runningTaskGuidanceBody)
	}
	return sb.String()
}

// formatTask formats a task for display.
func formatTask(task *BackgroundTask) string {
	elapsed := time.Since(task.StartedAt).Round(time.Second)
	if task.FinishedAt != nil {
		elapsed = task.FinishedAt.Sub(task.StartedAt).Round(time.Second)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Task: %s\n", task.ID)
	fmt.Fprintf(&sb, "Command: %s\n", task.Command)
	fmt.Fprintf(&sb, "Status: %s\n", task.Status)
	fmt.Fprintf(&sb, "Elapsed: %s\n", elapsed)

	if task.Status == BgTaskRunning {
		fmt.Fprintf(&sb, "\n⏳ Task is still running.\n%s", runningTaskGuidanceBody)
	}

	if task.ExitCode >= 0 {
		fmt.Fprintf(&sb, "Exit Code: %d\n", task.ExitCode)
	}
	if task.Error != "" {
		fmt.Fprintf(&sb, "Error: %s\n", task.Error)
	}

	// Show last 500 chars of output as preview (UTF-8 safe — byte slicing can
	// cut mid-rune for CJK/multibyte content, producing invalid UTF-8).
	preview := task.CurrentOutput()
	if len(preview) > 500 {
		preview = TruncateTailPreview(preview, 500)
	}
	if preview != "" {
		fmt.Fprintf(&sb, "Output Preview:\n%s\n", preview)
		if len(task.CurrentOutput()) > 500 {
			// The model only sees this preview — tell it how to get the rest,
			// otherwise it treats a truncated tail as the whole result.
			fmt.Fprintf(&sb, "[Output truncated — use task_read (task_id=%q) for the full output.]\n", task.ID)
		}
	}

	sb.WriteString(PollingHint)
	return sb.String()
}

func formatPersistedTask(rec *common.BackgroundTaskRecord) string {
	if rec == nil {
		return "Task: not found\n"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Task: %s\n", rec.ID)
	if rec.Kind == "subagent" && rec.RoleName != "" {
		fmt.Fprintf(&sb, "Kind: subagent (%s/%s)\n", rec.RoleName, rec.Instance)
	}
	fmt.Fprintf(&sb, "Command: %s\n", rec.Command)
	fmt.Fprintf(&sb, "Status: %s\n", rec.Status)
	if st, err := time.Parse(time.RFC3339Nano, rec.StartedAt); err == nil {
		end := time.Now().UTC()
		if rec.FinishedAt != "" {
			if ft, ferr := time.Parse(time.RFC3339Nano, rec.FinishedAt); ferr == nil {
				end = ft
			}
		}
		fmt.Fprintf(&sb, "Elapsed: %s\n", end.Sub(st).Round(time.Second))
	}
	if rec.Status == string(BgTaskInterrupted) {
		sb.WriteString("Note: This task was interrupted when xbot-server restarted (its OS process no longer exists).\n")
	}
	if rec.ExitCode >= 0 {
		fmt.Fprintf(&sb, "Exit Code: %d\n", rec.ExitCode)
	}
	if rec.Error != "" {
		fmt.Fprintf(&sb, "Error: %s\n", rec.Error)
	}
	if rec.OutputTail != "" {
		preview := rec.OutputTail
		if len(preview) > 500 {
			preview = TruncateTailPreview(preview, 500)
		}
		fmt.Fprintf(&sb, "Output Preview:\n%s\n", preview)
		if rec.LogBytes > 500 {
			fmt.Fprintf(&sb, "[Output truncated — use task_read (task_id=%q) for preserved log output.]\n", rec.ID)
		}
	}
	sb.WriteString(PollingHint)
	return sb.String()
}

// formatSubAgentTask formats a background sub-agent task for display.
func formatSubAgentTask(task *SubAgentTask) string {
	elapsed := time.Since(task.StartedAt).Round(time.Second)
	if task.FinishedAt != nil {
		elapsed = task.FinishedAt.Sub(task.StartedAt).Round(time.Second)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Sub-Agent Task: %s\n", task.ID)
	label := task.Role
	if task.Instance != "" {
		label = fmt.Sprintf("%s (instance=%s)", task.Role, task.Instance)
	}
	fmt.Fprintf(&sb, "Sub-Agent: %s\n", label)
	fmt.Fprintf(&sb, "Status: %s\n", task.Status)
	fmt.Fprintf(&sb, "Elapsed: %s\n", elapsed)

	if task.Status == BgTaskRunning {
		fmt.Fprintf(&sb, "\n⏳ Sub-agent is still running.\n%s", runningTaskGuidanceBody)
	}

	if task.Content != "" {
		preview := task.Content
		if len(preview) > 500 {
			preview = TruncateTailPreview(preview, 500)
			// The model only sees this preview. Point it at the places that
			// actually hold the full text: the completion notification (which
			// offloads oversized payloads and then carries an
			// `offload_recall(id=…)` marker) and the sub-agent's own session.
			fmt.Fprintf(&sb, "Result Preview:\n%s\n", preview)
			fmt.Fprintf(&sb, "[Result truncated (%d chars total). Full text: the sub-agent completion notification (call offload_recall(id=…) if it carried an 📂 [offload:…] marker), or SubAgent(action=\"inspect\", role=%q, instance=%q).]\n",
				len(task.Content), task.Role, task.Instance)
			return sb.String()
		}
		fmt.Fprintf(&sb, "Result Preview:\n%s\n", preview)
	}

	sb.WriteString(PollingHint)
	return sb.String()
}

// TruncateTailPreview keeps the TAIL of s (up to maxBytes bytes) with a
// "... " prefix, adjusting the cut to a UTF-8 rune boundary so CJK/multibyte
// characters are never sliced mid-rune (invalid UTF-8). Inputs shorter than
// maxBytes are returned unchanged.
//
// maxBytes is a hard byte budget. Budgets too small to hold the "... " marker
// fall back to a marker-less rune-safe cut (computing s[len-maxBytes+4:] there
// would panic with an out-of-range slice index).
func TruncateTailPreview(s string, maxBytes int) string {
	const prefix = "... "
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(prefix) {
		return cutRunesTail(s, maxBytes)
	}
	tail := s[len(s)-(maxBytes-len(prefix)):]
	// Drop leading bytes until the slice starts on a UTF-8 rune boundary.
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	return prefix + tail
}

// TruncateHeadPreview keeps the HEAD of s (up to maxBytes bytes) with a " ..."
// suffix, adjusting the cut to a UTF-8 rune boundary so CJK/multibyte content
// is never sliced mid-rune. Inputs shorter than maxBytes are returned
// unchanged.
//
// Use this (not a bare `s[:n]`) whenever a truncated string reaches the model:
// a raw byte slice can hand the LLM invalid UTF-8, and it silently drops the
// tail with no way to recover it.
//
// maxBytes is a hard byte budget. Budgets too small to hold the " ..." marker
// fall back to a marker-less rune-safe cut (computing s[:maxBytes-4] there
// would panic with a negative slice index).
func TruncateHeadPreview(s string, maxBytes int) string {
	const suffix = " ..."
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(suffix) {
		return cutRunesHead(s, maxBytes)
	}
	head := s[:maxBytes-len(suffix)]
	// Drop trailing bytes until the slice ends on a rune boundary.
	for len(head) > 0 && !utf8.ValidString(head) {
		head = head[:len(head)-1]
	}
	return head + suffix
}

// cutRunesHead returns the longest prefix of s that fits in maxBytes without
// splitting a rune.
func cutRunesHead(s string, maxBytes int) string {
	head := s
	for len(head) > maxBytes {
		_, size := utf8.DecodeLastRuneInString(head)
		if size == 0 {
			break
		}
		head = head[:len(head)-size]
	}
	return head
}

// cutRunesTail returns the longest suffix of s that fits in maxBytes without
// splitting a rune.
func cutRunesTail(s string, maxBytes int) string {
	tail := s
	for len(tail) > maxBytes {
		_, size := utf8.DecodeRuneInString(tail)
		if size == 0 {
			break
		}
		tail = tail[size:]
	}
	return tail
}

// This is used by the engine to inject the task result into the conversation as a tool message.
func FormatBgTaskCompletion(task *BackgroundTask, outputOverride string) string {
	if task.FinishedAt == nil {
		return ""
	}
	elapsed := task.FinishedAt.Sub(task.StartedAt).Round(time.Second)

	var sb strings.Builder
	switch task.Status {
	case BgTaskKilled:
		fmt.Fprintf(&sb, "[System Notification] Background task %s killed by user.\n", task.ID)
	case BgTaskError:
		fmt.Fprintf(&sb, "[System Notification] Background task %s failed.\n", task.ID)
	default:
		fmt.Fprintf(&sb, "[System Notification] Background task %s completed.\n", task.ID)
	}
	fmt.Fprintf(&sb, "Command: %s\n", task.Command)
	fmt.Fprintf(&sb, "Status: %s | Elapsed: %s\n", task.Status, elapsed)

	// Always show exit code (including -1 for killed, non-zero for errors)
	fmt.Fprintf(&sb, "Exit Code: %d\n", task.ExitCode)

	if task.Error != "" {
		fmt.Fprintf(&sb, "Error: %s\n", task.Error)
	}

	// When outputOverride is provided (e.g. offload placeholder), use it directly.
	// Otherwise, show the raw output (truncated if too large).
	if outputOverride != "" {
		fmt.Fprintf(&sb, "\n%s", outputOverride)
	} else {
		// CurrentOutput: locked read (Adopt ticker / Start outputBuf write under mu).
		taskOut := task.CurrentOutput()
		if taskOut != "" {
			// Sanitize \r overwrites and ANSI escape sequences so that progress
			// bar output (tqdm, curl, etc.) renders cleanly in the TUI.
			output := SanitizeOutput(taskOut)
			// Truncate large output to avoid bloating context.
			const maxOutputLen = 2000
			if len(output) > maxOutputLen {
				// TruncateHeadPreview is rune-safe (a raw output[:n] can slice
				// CJK mid-rune and hand the model invalid UTF-8).
				fmt.Fprintf(&sb, "\nOutput (truncated, %d/%d chars):\n%s\n... [use task_read with task_id=%q for full output]", maxOutputLen, len(output), TruncateHeadPreview(output, maxOutputLen), task.ID)
			} else {
				fmt.Fprintf(&sb, "\nOutput:\n%s", output)
			}
		} else {
			sb.WriteString("\n(no output)")
		}
	}

	return sb.String()
}

// ListBgTasks returns a summary of all background tasks for a session.
func ListBgTasks(mgr *BackgroundTaskManager, sessionKey string) string {
	if mgr == nil {
		return "No background task support."
	}

	tasks := mgr.List(sessionKey)
	if len(tasks) == 0 {
		return "No background tasks."
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Background tasks (%d):\n", len(tasks))
	for _, task := range tasks {
		elapsed := time.Since(task.StartedAt).Round(time.Second)
		if task.FinishedAt != nil {
			elapsed = task.FinishedAt.Sub(task.StartedAt).Round(time.Second)
		}
		fmt.Fprintf(&sb, "  %s  %s  %s  %s  (exit %d)\n",
			task.ID, task.Status, elapsed, truncateStr(task.Command, 50), task.ExitCode)
	}
	return sb.String()
}

func truncateStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return textutil.TruncateBytesWithSuffix(s, maxLen, "...")
}

// ensure TaskStatusTool implements Tool
var _ Tool = (*TaskStatusTool)(nil)
var _ Tool = (*TaskKillTool)(nil)
var _ Tool = (*TaskReadTool)(nil)

// canAccessTask enforces task ownership when session/user identity is present,
// while preserving single-session personal/CLI and test compatibility.
func canAccessTask(toolCtx *ToolContext, taskSessionKey, taskSenderID string) bool {
	if toolCtx == nil {
		return true
	}
	callerUser := toolCtx.OriginUserID
	if callerUser == "" {
		callerUser = toolCtx.SenderID
	}
	callerSession := toolCtx.RootSessionKey
	if callerSession == "" && toolCtx.Channel != "" && toolCtx.ChatID != "" {
		callerSession = sessionaddr.Key(toolCtx.Channel, toolCtx.ChatID)
	}
	if callerUser == "" && callerSession == "" {
		return true
	}
	if taskSessionKey == "" && taskSenderID == "" {
		return true
	}
	if callerUser != "" && taskSenderID != "" && callerUser == taskSenderID {
		return true
	}
	if callerSession != "" && taskSessionKey != "" {
		if callerSession == taskSessionKey ||
			strings.HasPrefix(taskSessionKey, callerSession+"/") ||
			strings.HasPrefix(callerSession, taskSessionKey+"/") {
			return true
		}
	}
	if callerUser != "" && taskSenderID != "" && callerUser != taskSenderID {
		return false
	}
	if callerSession != "" && taskSessionKey != "" {
		return false
	}
	return true
}
