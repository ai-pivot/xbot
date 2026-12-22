package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"xbot/config"
	"xbot/llm"
	"xbot/protocol"
)

// CompactionHostState carries a read-only synchronous snapshot of live host
// runtime state collected right before compaction. It serves two roles:
//  1. Fed into the compaction prompt as authoritative ground truth (so the
//     summarizer never contradicts live Goal / Todos / BgTasks / SubAgents).
//  2. Mechanically appended AFTER the LLM returns as a zero-hallucination
//     `## Live Runtime State (Host-Verified)` appendix, alongside Top-K active
//     offload recall handles from the condensed region.
type CompactionHostState struct {
	SessionID         string
	HandoffDir        string
	CurrentDir        string
	WorkspaceRoot     string
	Goal              *protocol.GoalInfo
	Todos             []TodoProgressItem
	RunningBgTasks    []CompactionBgTask
	RunningSubAgents  []CompactionSubAgent
	ActiveOffloadsMax int // defaults to 12 when <= 0
}

// CompactionBgTask is a compact snapshot of a running background shell task.
type CompactionBgTask struct {
	ID      string
	Command string
	Status  string
}

// CompactionSubAgent is a compact snapshot of a running child sub-agent.
type CompactionSubAgent struct {
	ID       string
	Role     string
	Instance string
	Running  bool
}

type compactionHostStateKey struct{}

func withCompactionHostState(ctx context.Context, st *CompactionHostState) context.Context {
	if st == nil {
		return ctx
	}
	return context.WithValue(ctx, compactionHostStateKey{}, st)
}

func compactionHostStateFrom(ctx context.Context) *CompactionHostState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(compactionHostStateKey{}).(*CompactionHostState)
	return st
}

// handoffDirForTenant returns the per-tenant handoff directory under XbotHome
// (never inside the user's git workspace).
func handoffDirForTenant(xbotHome string, tenantID int64) string {
	home := strings.TrimSpace(xbotHome)
	if home == "" {
		home = config.XbotHome()
	}
	if home == "" {
		return ""
	}
	sub := "default"
	if tenantID > 0 {
		sub = strconv.FormatInt(tenantID, 10)
	}
	return filepath.Join(home, "handoffs", sub)
}

// collectRunCompactionHostState gathers live authoritative state from an
// active Run loop (runState). All reads are read-only and non-blocking.
func (s *runState) collectCompactionHostState() *CompactionHostState {
	st := &CompactionHostState{
		SessionID:     s.sessionKey,
		WorkspaceRoot: s.cfg.WorkspaceRoot,
	}
	if s.cfg.TenantID > 0 {
		st.HandoffDir = handoffDirForTenant("", s.cfg.TenantID)
	}

	// Current directory fallback chain aligned with buildSystemReminder.
	var cwd string
	if s.cfg.Session != nil {
		cwd = s.cfg.Session.GetCurrentDir()
	}
	if cwd == "" {
		cwd = s.cfg.InitialCWD
	}
	if cwd == "" {
		cwd = s.cfg.WorkingDir
	}
	if cwd == "" {
		cwd = s.cfg.WorkspaceRoot
	}
	st.CurrentDir = cwd

	if s.cfg.GoalManager != nil {
		if info := s.cfg.GoalManager.GoalInfo(s.sessionKey); info != nil && info.Objective != "" && info.Status != protocol.GoalStatusCleared {
			cp := *info
			st.Goal = &cp
		}
	}
	if s.cfg.TodoManager != nil {
		st.Todos = s.cfg.TodoManager.GetTodoItems(s.sessionKey)
	}
	if s.cfg.BgTaskManager != nil {
		for _, t := range s.cfg.BgTaskManager.ListRunning(s.sessionKey) {
			st.RunningBgTasks = append(st.RunningBgTasks, CompactionBgTask{
				ID:      t.ID,
				Command: clipOneLine(t.Command, 160),
				Status:  string(t.Status),
			})
		}
		for _, sub := range s.cfg.BgTaskManager.ListRunningSubAgents(s.sessionKey) {
			st.RunningSubAgents = append(st.RunningSubAgents, CompactionSubAgent{
				ID:       sub.ID,
				Role:     sub.Role,
				Instance: sub.Instance,
				Running:  true,
			})
		}
	}
	if s.cfg.InteractiveCallbacks != nil && s.cfg.InteractiveCallbacks.ListActiveFn != nil {
		seen := make(map[string]bool, len(st.RunningSubAgents))
		for _, sa := range st.RunningSubAgents {
			seen[sa.Role+"/"+sa.Instance] = true
		}
		for _, sa := range s.cfg.InteractiveCallbacks.ListActiveFn(s.cfg.Channel, s.cfg.ChatID) {
			if !sa.Running {
				continue
			}
			key := sa.Role + "/" + sa.Instance
			if seen[key] {
				continue
			}
			seen[key] = true
			st.RunningSubAgents = append(st.RunningSubAgents, CompactionSubAgent{
				Role:     sa.Role,
				Instance: sa.Instance,
				Running:  true,
			})
		}
	}
	return st
}

// collectManualCompactionHostState gathers live authoritative state for manual
// `/compress` outside an active Run loop.
func (a *Agent) collectManualCompactionHostState(sessionKey, channel, chatID string, tenantID int64, currentDir string) *CompactionHostState {
	st := &CompactionHostState{
		SessionID:     sessionKey,
		HandoffDir:    handoffDirForTenant(a.xbotHome, tenantID),
		CurrentDir:    currentDir,
		WorkspaceRoot: a.workDir,
	}
	if st.CurrentDir == "" {
		st.CurrentDir = a.workDir
	}
	if a.goalManager != nil {
		if info := a.goalManager.GoalInfo(sessionKey); info != nil && info.Objective != "" && info.Status != protocol.GoalStatusCleared {
			cp := *info
			st.Goal = &cp
		}
	}
	if a.todoManager != nil {
		items := a.todoManager.GetTodos(sessionKey)
		for _, it := range items {
			st.Todos = append(st.Todos, TodoProgressItem{
				Text:   it.Text,
				Status: it.Status,
			})
		}
	}
	if mgr := a.bgTaskMgr.Load(); mgr != nil {
		for _, t := range mgr.ListRunning(sessionKey) {
			st.RunningBgTasks = append(st.RunningBgTasks, CompactionBgTask{
				ID:      t.ID,
				Command: clipOneLine(t.Command, 160),
				Status:  string(t.Status),
			})
		}
		for _, sub := range mgr.ListRunningSubAgents(sessionKey) {
			st.RunningSubAgents = append(st.RunningSubAgents, CompactionSubAgent{
				ID:       sub.ID,
				Role:     sub.Role,
				Instance: sub.Instance,
				Running:  true,
			})
		}
	}
	_ = channel
	_ = chatID
	return st
}

func clipOneLine(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes-1]) + "…"
}

// renderPromptBlock formats live host state for inclusion inside the
// compaction prompt (authoritative ground truth for the summarizer).
func (st *CompactionHostState) renderPromptBlock() string {
	if st == nil {
		return ""
	}
	var lines []string
	if st.CurrentDir != "" {
		lines = append(lines, fmt.Sprintf("- Working directory: `%s`", st.CurrentDir))
	}
	if st.Goal != nil && st.Goal.Objective != "" {
		lines = append(lines, fmt.Sprintf("- Authoritative goal (status=%s): %s", st.Goal.Status, clipOneLine(st.Goal.Objective, 500)))
	} else {
		lines = append(lines, "- No active goal is set in this session. Do not invent a goal from old text.")
	}
	if len(st.Todos) > 0 {
		lines = append(lines, "- Todos (authoritative at compaction time):")
		for _, td := range st.Todos {
			lines = append(lines, fmt.Sprintf("  - [%s] %s", td.Status, clipOneLine(td.Text, 240)))
		}
	}
	if len(st.RunningBgTasks) > 0 {
		lines = append(lines, "- Running background tasks (still executing; do not claim finished):")
		for _, bt := range st.RunningBgTasks {
			lines = append(lines, fmt.Sprintf("  - %s (%s): `%s`", bt.ID, bt.Status, bt.Command))
		}
	}
	if len(st.RunningSubAgents) > 0 {
		lines = append(lines, "- Running sub-agents (still executing; parent must still collect results):")
		for _, sa := range st.RunningSubAgents {
			label := sa.Role
			if sa.Instance != "" {
				label = sa.Role + "/" + sa.Instance
			}
			if sa.ID != "" {
				lines = append(lines, fmt.Sprintf("  - %s (task=%s, running)", label, sa.ID))
			} else {
				lines = append(lines, fmt.Sprintf("  - %s (running)", label))
			}
		}
	}
	return strings.Join(lines, "\n")
}

type offloadHandleSummary struct {
	ID      string
	Summary string
}

// collectRecentOffloadHandles scans condensed messages newest-first to gather
// up to limit distinct `📂 [offload:ol_xxx]` markers with a short one-line
// label. This guarantees key offload handles survive compaction deterministically
// even if the summarizer omits an ID.
func collectRecentOffloadHandles(messages []llm.ChatMessage, limit int) []offloadHandleSummary {
	if limit <= 0 {
		limit = 12
	}
	seen := make(map[string]bool)
	out := make([]offloadHandleSummary, 0, limit)
	for i := len(messages) - 1; i >= 0 && len(out) < limit; i-- {
		content := messages[i].Content
		if !strings.Contains(content, "offload:ol_") {
			continue
		}
		matches := offloadIDRe.FindAllStringSubmatchIndex(content, -1)
		for mIdx := len(matches) - 1; mIdx >= 0 && len(out) < limit; mIdx-- {
			loc := matches[mIdx]
			id := content[loc[2]:loc[3]]
			if seen[id] {
				continue
			}
			seen[id] = true
			// Grab the remainder of the line after the closing `]` as label.
			rest := content[loc[1]:]
			if closeIdx := strings.Index(rest, "]"); closeIdx >= 0 {
				rest = rest[closeIdx+1:]
			}
			if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
				rest = rest[:nl]
			}
			out = append(out, offloadHandleSummary{
				ID:      id,
				Summary: clipOneLine(rest, 120),
			})
		}
	}
	// Reverse to oldest → newest so reading order stays chronological.
	for l, r := 0, len(out)-1; l < r; l, r = l+1, r-1 {
		out[l], out[r] = out[r], out[l]
	}
	return out
}

// renderDeterministicAppendix produces the host-verified section mechanically
// appended to the handoff document AFTER LLM generation (zero hallucination).
// Returns "" if there is no live runtime state or offload handle to record.
func (st *CompactionHostState) renderDeterministicAppendix(toCompress []llm.ChatMessage) string {
	var lines []string
	if st != nil {
		if st.CurrentDir != "" {
			lines = append(lines, fmt.Sprintf("- **CWD**: `%s`", st.CurrentDir))
		}
		if st.Goal != nil && st.Goal.Objective != "" {
			lines = append(lines, fmt.Sprintf("- **Goal** (`%s`): %s", st.Goal.Status, clipOneLine(st.Goal.Objective, 500)))
		}
		if len(st.Todos) > 0 {
			lines = append(lines, "- **Todos**:")
			for _, td := range st.Todos {
				lines = append(lines, fmt.Sprintf("  - [%s] %s", td.Status, clipOneLine(td.Text, 240)))
			}
		}
		if len(st.RunningBgTasks) > 0 {
			lines = append(lines, "- **Running Background Tasks**:")
			for _, bt := range st.RunningBgTasks {
				lines = append(lines, fmt.Sprintf("  - `%s` (%s): `%s`", bt.ID, bt.Status, bt.Command))
			}
		}
		if len(st.RunningSubAgents) > 0 {
			lines = append(lines, "- **Running Sub-Agents**:")
			for _, sa := range st.RunningSubAgents {
				label := sa.Role
				if sa.Instance != "" {
					label = sa.Role + "/" + sa.Instance
				}
				lines = append(lines, fmt.Sprintf("  - `%s` (running)", label))
			}
		}
	}
	maxOffloads := 12
	if st != nil && st.ActiveOffloadsMax > 0 {
		maxOffloads = st.ActiveOffloadsMax
	}
	handles := collectRecentOffloadHandles(toCompress, maxOffloads)
	if len(handles) > 0 {
		lines = append(lines, "- **Active Offload Recall Handles** (recall on demand via `offload_recall`):")
		for _, h := range handles {
			if h.Summary != "" {
				lines = append(lines, fmt.Sprintf("  - 📂 [offload:%s] %s", h.ID, h.Summary))
			} else {
				lines = append(lines, fmt.Sprintf("  - 📂 [offload:%s]", h.ID))
			}
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "## Live Runtime State (Host-Verified)\n" + strings.Join(lines, "\n")
}
