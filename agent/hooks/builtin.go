package hooks

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	log "xbot/logger"
	"xbot/protocol"
	"xbot/tools"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// truncateForLog truncates s to at most maxRunes runes, appending "..." if
// truncated.
func truncateForLog(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(r[:maxRunes])
	}
	return string(r[:maxRunes]) + "..."
}

// toolArgsToString serialises a tool input map to a JSON string for logging.
// Returns "" on marshalling error.
func toolArgsToString(input map[string]any) string {
	if input == nil {
		return ""
	}
	b, err := json.Marshal(input)
	if err != nil {
		return ""
	}
	return string(b)
}

// ---------------------------------------------------------------------------
// LoggingCallback
// ---------------------------------------------------------------------------

// LoggingCallback returns a CallbackHook that logs tool execution
// start/completion/failure. It always allows execution.
func LoggingCallback() *CallbackHook {
	return &CallbackHook{
		Name: "logging",
		Fn: func(ctx context.Context, event Event) (*Result, error) {
			switch e := event.(type) {
			case *PreToolUseEvent:
				preview := truncateForLog(toolArgsToString(e.ToolInput_), 200)
				log.Ctx(ctx).WithField("tool", e.ToolName_).Infof("Tool call: %s(%s)", e.ToolName_, preview)
			case *PostToolUseEvent:
				fields := log.Fields{"tool": e.ToolName_, "elapsed": time.Duration(e.ToolElapsedMs) * time.Millisecond}
				if e.ToolError != "" {
					log.Ctx(ctx).WithFields(fields).Warn("Tool execution failed")
				} else {
					log.Ctx(ctx).WithFields(fields).Infof("Tool done")
				}
			case *PostToolUseFailureEvent:
				log.Ctx(ctx).WithField("tool", e.ToolName_).Warnf("Tool failed: %s", e.ToolError)
			}
			return &Result{Decision: "allow"}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// ApprovalCallback
// ---------------------------------------------------------------------------

// ApprovalState holds the mutable state for the approval callback.
// The handler can be swapped at runtime via SetHandler.
type ApprovalState = protocol.ApprovalState

// NewApprovalState creates an ApprovalState with the given handler.
// If handler is nil, privileged operations will be denied.
func NewApprovalState(handler tools.ApprovalHandler) *ApprovalState {
	s := &ApprovalState{
		Timeout: 60 * time.Second,
	}
	if handler != nil {
		s.SetHandler(handler)
	}
	return s
}

// ApprovalCallback returns a CallbackHook that intercepts tool calls targeting
// privileged users and requires explicit user approval.
//
// ApprovalHandler / ApprovalRequest / ApprovalResult types remain in the tools
// package. PermUsers are read from ctx (injected by the engine per-request).
func ApprovalCallback(state *ApprovalState) *CallbackHook {
	return &CallbackHook{
		Name: "approval",
		Fn: func(ctx context.Context, event Event) (*Result, error) {
			pre, ok := event.(*PreToolUseEvent)
			if !ok {
				return &Result{Decision: "allow"}, nil
			}

			// Read user configuration from context (per-request, from user_settings).
			defaultUser, privilegedUser := tools.PermUsersFromContext(ctx)

			// Feature not configured — ignore any run_as/reason (may be stale LLM context).
			if defaultUser == "" && privilegedUser == "" {
				return &Result{Decision: "allow"}, nil
			}

			argsJSON := toolArgsToString(pre.ToolInput_)
			runAs, reason := protocol.ExtractRunAsAndReason(argsJSON)

			if (strings.TrimSpace(runAs) == "") != (strings.TrimSpace(reason) == "") {
				return &Result{
					Decision: "deny",
					Reason:   "run_as and reason must be provided together",
				}, nil
			}

			// No run_as specified — execute as current process user.
			if runAs == "" {
				return &Result{Decision: "allow"}, nil
			}

			// Validate run_as against configured users.
			if runAs == defaultUser {
				return &Result{Decision: "allow"}, nil
			}

			if runAs != privilegedUser {
				users := defaultUser
				if privilegedUser != "" {
					if users != "" {
						users += " or " + privilegedUser
					} else {
						users = privilegedUser
					}
				}
				return &Result{
					Decision: "deny",
					Reason:   fmt.Sprintf("unknown run_as user %q: must be %q", runAs, users),
				}, nil
			}

			// Privileged user — request approval.
			handler := state.GetHandler()

			if handler == nil {
				return &Result{
					Decision: "deny",
					Reason:   fmt.Sprintf("execution as %q requires approval but no approval handler is available (running in non-interactive channel?)", runAs),
				}, nil
			}

			approvalCtx, cancel := context.WithTimeout(ctx, state.Timeout)
			defer cancel()

			req := tools.ApprovalRequest{
				ToolName: pre.ToolName_,
				ToolArgs: argsJSON,
				RunAs:    runAs,
			}

			protocol.PopulateApprovalDetails(&req, pre.ToolName_, argsJSON)

			result, err := handler.RequestApproval(approvalCtx, req)
			if err != nil {
				return &Result{
					Decision: "deny",
					Reason:   fmt.Sprintf("approval request failed: %s", err),
				}, nil
			}
			if !result.Approved {
				denyMsg := fmt.Sprintf("user denied execution as %q", runAs)
				if strings.TrimSpace(result.DenyReason) != "" {
					denyMsg = fmt.Sprintf("user denied execution as %q: %s", runAs, strings.TrimSpace(result.DenyReason))
				}
				return &Result{Decision: "deny", Reason: denyMsg}, nil
			}

			return &Result{Decision: "allow"}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// CheckpointCallback
// ---------------------------------------------------------------------------

// maxCheckpointFileSize is the maximum file size (in bytes) to snapshot.
// Files larger than this are skipped (1 MB).
const maxCheckpointFileSize = 1 << 20

// CheckpointState holds the mutable state for the checkpoint callback.
type CheckpointState = protocol.CheckpointState

// CheckpointCallback returns a CallbackHook that snapshots files before
// FileCreate/FileReplace and persists the snapshots after successful
// execution.
func CheckpointCallback(cs *CheckpointState) *CallbackHook {
	return &CallbackHook{
		Name: "checkpoint",
		Fn: func(ctx context.Context, event Event) (*Result, error) {
			switch e := event.(type) {
			case *PreToolUseEvent:
				handleCheckpointPre(ctx, cs, e)
			case *PostToolUseEvent:
				handleCheckpointPost(ctx, cs, e)
			}
			return &Result{Decision: "allow"}, nil
		},
	}
}

func checkpointSessionKey(channel, chatID string) string {
	if channel == "" && chatID == "" {
		return ""
	}
	if channel == "" {
		return chatID
	}
	return channel + ":" + chatID
}

// handleCheckpointPre snapshots target file(s) before FileCreate, FileReplace,
// or ApplyPatch operations.
func handleCheckpointPre(ctx context.Context, cs *CheckpointState, e *PreToolUseEvent) {
	sessionKey := checkpointSessionKey(e.Channel, e.ChatID)
	if cs.StoreForSession(sessionKey) == nil {
		return
	}

	toolName := e.ToolName_
	wd := tools.WorkingDirFromContext(ctx)
	if wd == "" {
		wd, _ = os.Getwd()
	}
	paths := ExtractModifiedFiles(toolName, e.ToolInput_, wd)
	if len(paths) == 0 {
		return
	}

	for _, filePath := range paths {
		var content []byte
		existed := false
		if info, err := os.Stat(filePath); err == nil {
			if info.Size() > maxCheckpointFileSize {
				continue // skip large files
			}
			content, err = os.ReadFile(filePath)
			if err != nil {
				continue
			}
			existed = true
		}

		cs.SetPendingForSession(sessionKey, filePath, tools.FileSnapshot{
			TurnIdx:    cs.TurnIdxForSession(sessionKey),
			ToolName:   toolName,
			FilePath:   filePath,
			Existed:    existed,
			ContentB64: base64.StdEncoding.EncodeToString(content),
		})
	}
}

// handleCheckpointPost confirms the snapshot(s) if the tool succeeded, or
// discards them on failure.
func handleCheckpointPost(ctx context.Context, cs *CheckpointState, e *PostToolUseEvent) {
	sessionKey := checkpointSessionKey(e.Channel, e.ChatID)
	store := cs.StoreForSession(sessionKey)
	if store == nil {
		return
	}

	toolName := e.ToolName_
	wd := tools.WorkingDirFromContext(ctx)
	if wd == "" {
		wd, _ = os.Getwd()
	}
	paths := e.ModifiedFiles
	if len(paths) == 0 {
		paths = ExtractModifiedFiles(toolName, e.ToolInput_, wd)
	}
	if len(paths) == 0 {
		return
	}

	for _, filePath := range paths {
		snap, found := cs.GetAndDeletePendingForSession(sessionKey, filePath)
		if !found {
			continue
		}
		if e.ToolError != "" {
			continue
		}
		if writeErr := store.Write(snap); writeErr != nil {
			log.WithError(writeErr).Warn("checkpoint hook: failed to write snapshot")
		} else {
			log.WithFields(log.Fields{"turn": snap.TurnIdx, "tool": toolName, "file": snap.FilePath, "existed": snap.Existed}).Debug("checkpoint hook: snapshot saved")
		}
	}
}

// ExtractModifiedFiles extracts clean absolute target file paths touched by
// built-in file-editing tools (FileCreate, FileReplace, ApplyPatch). Used by
// both CheckpointCallback and PostToolUseEvent.ModifiedFiles (for LSP/linter plugins).
func ExtractModifiedFiles(toolName string, input map[string]any, workingDir string) []string {
	var rawPaths []string
	switch toolName {
	case "FileCreate", "FileReplace":
		if p := extractFilePath(input); p != "" {
			rawPaths = append(rawPaths, p)
		}
	case "ApplyPatch":
		if input != nil {
			if patch, ok := input["patch"].(string); ok && patch != "" {
				rawPaths = extractApplyPatchPaths(patch)
			}
		}
	default:
		return nil
	}
	if len(rawPaths) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(rawPaths))
	out := make([]string, 0, len(rawPaths))
	for _, p := range rawPaths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) && workingDir != "" {
			p = filepath.Join(workingDir, p)
		}
		p = filepath.Clean(p)
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

func extractApplyPatchPaths(patch string) []string {
	prefixes := []string{
		"*** Update File: ",
		"*** Add File: ",
		"*** Delete File: ",
		"*** Move to: ",
	}
	var out []string
	for _, line := range strings.Split(patch, "\n") {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		for _, pfx := range prefixes {
			if strings.HasPrefix(trimmed, pfx) {
				if p := strings.TrimSpace(strings.TrimPrefix(trimmed, pfx)); p != "" {
					out = append(out, p)
				}
				break
			}
		}
	}
	return out
}

// extractFilePath extracts the file path from tool input map.
// It handles Windows backslash paths that may not be properly JSON-escaped.
func extractFilePath(input map[string]any) string {
	if input == nil {
		return ""
	}
	pathVal, ok := input["path"]
	if !ok {
		return ""
	}
	pathStr, ok := pathVal.(string)
	if !ok {
		return ""
	}
	return pathStr
}
