package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"xbot/agent/hooks"
	"xbot/internal/sessionaddr"
)

// ExecutionMode controls whether a session runs in standard edit mode,
// read-only architectural planning mode, or autonomous execution mode.
type ExecutionMode string

const (
	ModeNormal     ExecutionMode = "normal"
	ModePlan       ExecutionMode = "plan"
	ModeAutonomous ExecutionMode = "autonomous"
)

// ParseExecutionMode normalizes user/API mode strings.
func ParseExecutionMode(s string) (ExecutionMode, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "normal", "default", "off", "edit", "build":
		return ModeNormal, true
	case "plan", "on", "readonly", "read-only":
		return ModePlan, true
	case "autonomous", "auto":
		return ModeAutonomous, true
	default:
		return "", false
	}
}

// ModeManager stores per-session ExecutionMode in memory and provides a
// PreToolUse hook that enforces Plan Mode's read-only guardrails.
type ModeManager struct {
	mu    sync.RWMutex
	modes map[string]ExecutionMode
}

// NewModeManager creates an empty ModeManager.
func NewModeManager() *ModeManager {
	return &ModeManager{
		modes: make(map[string]ExecutionMode),
	}
}

// Get returns the session's current mode (default: ModeNormal).
func (m *ModeManager) Get(sessionKey string) ExecutionMode {
	if m == nil {
		return ModeNormal
	}
	m.mu.RLock()
	mode := m.modes[sessionKey]
	m.mu.RUnlock()
	if mode == "" {
		return ModeNormal
	}
	return mode
}

// Set updates the session's execution mode.
func (m *ModeManager) Set(sessionKey string, mode ExecutionMode) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if mode == "" || mode == ModeNormal {
		delete(m.modes, sessionKey)
	} else {
		m.modes[sessionKey] = mode
	}
	m.mu.Unlock()
}

// isMutatingToolInPlanMode returns true if the tool modifies workspace files
// or runs arbitrary commands and must be blocked in Plan Mode.
func isMutatingToolInPlanMode(toolName string) bool {
	switch toolName {
	case "ApplyPatch", "FileCreate", "FileReplace", "Shell", "Terminal",
		"shell_exec", "terminal_start", "terminal_write", "terminal_close":
		return true
	default:
		return false
	}
}

// isPlanDocPath allows writing markdown plan files even while in Plan Mode.
func isPlanDocPath(path string) bool {
	clean := filepath.ToSlash(strings.ToLower(strings.TrimSpace(path)))
	if clean == "" {
		return false
	}
	base := filepath.Base(clean)
	if !strings.HasSuffix(base, ".md") {
		return false
	}
	return strings.Contains(base, "plan") || strings.Contains(clean, "/plans/") || strings.HasPrefix(clean, "plans/")
}

// planModeAllowedPatch checks whether an ApplyPatch / FileCreate / FileReplace
// call touches ONLY plan markdown files.
func planModeAllowedPatch(toolName string, toolInput map[string]any, cwd string) bool {
	if toolName == "Shell" || toolName == "Terminal" || strings.HasPrefix(toolName, "terminal_") {
		return false
	}
	if len(toolInput) == 0 {
		return false
	}
	if p, ok := toolInput["path"].(string); ok && p != "" {
		return isPlanDocPath(p)
	}
	if patchText, ok := toolInput["patch"].(string); ok && patchText != "" {
		files := hooks.ExtractModifiedFiles("ApplyPatch", toolInput, cwd)
		if len(files) == 0 {
			return false
		}
		for _, f := range files {
			if !isPlanDocPath(f) {
				return false
			}
		}
		return true
	}
	return false
}

// GetSessionMode returns the current execution mode for a session.
func (a *Agent) GetSessionMode(channel, chatID string) ExecutionMode {
	if a == nil || a.modeManager == nil {
		return ModeNormal
	}
	return a.modeManager.Get(qualifyChatID(channel, chatID))
}

// SetSessionMode sets the execution mode for a session.
func (a *Agent) SetSessionMode(channel, chatID string, mode ExecutionMode) {
	if a == nil {
		return
	}
	if a.modeManager == nil {
		a.modeManager = NewModeManager()
	}
	a.modeManager.Set(qualifyChatID(channel, chatID), mode)
}

// PreToolUseHook returns a builtin PreToolUse hook that enforces Plan Mode:
// mutating tools (Shell, Terminal, ApplyPatch, FileCreate, FileReplace) are
// denied with a clear reminder to plan first or exit Plan Mode, except writes
// to plan markdown documents and WriteArtifact.
func (m *ModeManager) PreToolUseHook() *hooks.CallbackHook {
	return &hooks.CallbackHook{
		Name: "plan-mode-guard",
		Fn: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
			e, ok := event.(*hooks.PreToolUseEvent)
			if !ok {
				return nil, nil
			}
			sessionKey := sessionaddr.Key(e.Channel, e.ChatID)
			if m.Get(sessionKey) != ModePlan {
				return nil, nil
			}
			if !isMutatingToolInPlanMode(e.ToolName_) {
				return nil, nil
			}
			if planModeAllowedPatch(e.ToolName_, e.ToolInput_, e.CWD) {
				return nil, nil
			}
			return &hooks.Result{
				Decision: "deny",
				Reason: fmt.Sprintf(
					"Plan Mode is active for this session — tool %q is blocked from mutating workspace or running shell commands. "+
						"Use read-only tools (Read/Grep/Glob) and WriteArtifact to produce your implementation plan, "+
						"then ask the user to approve or exit Plan Mode (/plan off).",
					e.ToolName_,
				),
			}, nil
		},
	}
}
