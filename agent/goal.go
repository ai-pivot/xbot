package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
	"xbot/internal/sessionaddr"

	"xbot/agent/hooks"
	"xbot/protocol"
)

// GoalStatus represents the lifecycle state of a goal.
type GoalStatus string

const (
	GoalActive    GoalStatus = "active"
	GoalCompleted GoalStatus = "completed"
)

// Goal represents a persistent objective for a session.
type Goal struct {
	Objective        string     `json:"objective"`
	Status           GoalStatus `json:"status"`
	CreatedAt        time.Time  `json:"created_at"`
	Summary          string     `json:"summary,omitempty"`
	VerifyCmd        string     `json:"verify_cmd,omitempty"`
	MaxContinuations int        `json:"max_continuations,omitempty"` // default 50 when 0
	Continuations    int        `json:"continuations,omitempty"`
	MaxDurationSec   int        `json:"max_duration_sec,omitempty"` // 0 = unlimited
}

// defaultMaxGoalContinuations prevents runaway infinite continuation loops when
// an agent cannot satisfy a goal or verify command.
const defaultMaxGoalContinuations = 50

// GoalManager manages per-session goals and provides the PreTurnEnd hook
// handler that keeps the agent running while a goal is active.
//
// Persistence: goals are saved to ~/.xbot/goals/<hash>.json on every mutation
// (Set/Complete/Clear) and lazy-loaded from file on first access (Get/GoalInfo)
// if not already in memory. This ensures goals survive server restarts.
type GoalManager struct {
	mu     sync.RWMutex
	goals  map[string]*Goal // key: sessionKey ("channel:chatID")
	loaded map[string]bool  // tracks which sessions have been loaded from file (avoids repeated file reads)
}

// NewGoalManager creates a new GoalManager.
func NewGoalManager() *GoalManager {
	return &GoalManager{
		goals:  make(map[string]*Goal),
		loaded: make(map[string]bool),
	}
}

// goalDir returns the base directory for goal persistence files.
func goalDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".xbot", "goals")
}

// goalFilePath returns the file path for a given sessionKey.
func goalFilePath(sessionKey string) string {
	h := sha256.Sum256([]byte(sessionKey))
	return filepath.Join(goalDir(), fmt.Sprintf("%s.json", hex.EncodeToString(h[:16])))
}

// SaveToFile persists the goal for a session to a JSON file.
func (gm *GoalManager) SaveToFile(sessionKey string) error {
	gm.mu.RLock()
	g, ok := gm.goals[sessionKey]
	gm.mu.RUnlock()
	if !ok || g == nil {
		// No goal — remove file if it exists
		_ = os.Remove(goalFilePath(sessionKey))
		return nil
	}
	// Deep copy to avoid holding lock during I/O
	saved := *g
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	dir := goalDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(goalFilePath(sessionKey), data, 0o600)
}

// LoadFromFile loads the goal for a session from a JSON file.
// If the file doesn't exist, the session starts with no goal.
func (gm *GoalManager) LoadFromFile(sessionKey string) error {
	data, err := os.ReadFile(goalFilePath(sessionKey))
	if err != nil {
		if os.IsNotExist(err) {
			return nil // No saved goal, start fresh
		}
		return err
	}
	var g Goal
	if err := json.Unmarshal(data, &g); err != nil {
		return err
	}
	if g.Objective == "" {
		return nil
	}
	gm.mu.Lock()
	gm.goals[sessionKey] = &g
	gm.loaded[sessionKey] = true
	gm.mu.Unlock()
	return nil
}

// Set creates or replaces the goal for the given session.
func (gm *GoalManager) Set(sessionKey, objective string) {
	gm.mu.Lock()
	gm.goals[sessionKey] = &Goal{
		Objective: objective,
		Status:    GoalActive,
		CreatedAt: time.Now(),
	}
	gm.mu.Unlock()
	_ = gm.SaveToFile(sessionKey)
}

// Get returns a COPY of the goal for the given session, or nil.
// Returns a copy (not the internal pointer) to prevent concurrent
// read/write races — Complete/GoalInfo may modify the Goal struct
// while callers read it.
// Lazy-loads from file if not already in memory.
func (gm *GoalManager) Get(sessionKey string) *Goal {
	gm.mu.RLock()
	g, ok := gm.goals[sessionKey]
	gm.mu.RUnlock()
	if ok {
		// Return a copy to prevent data races (Complete modifies in-place).
		copied := *g
		return &copied
	}
	// Lazy load from file — hold lock for the entire load to prevent
	// concurrent callers from racing on LoadFromFile (goroutine A marks
	// loaded=true, releases lock, goroutine B sees loaded=true and returns nil
	// before LoadFromFile writes to map).
	gm.mu.Lock()
	defer gm.mu.Unlock()
	if gm.loaded[sessionKey] {
		// Already loaded — return whatever is in the map (nil if no goal file).
		g, ok := gm.goals[sessionKey]
		if !ok {
			return nil
		}
		copied := *g
		return &copied
	}
	gm.loaded[sessionKey] = true
	// LoadFromFile acquires gm.mu.Lock — but we already hold it (RLock → Lock
	// would deadlock). Instead, do the file read inline (LoadFromFile's logic).
	gm.loadFromFileLocked(sessionKey)
	g, ok = gm.goals[sessionKey]
	if !ok {
		return nil
	}
	copied := *g
	return &copied
}

// loadFromFileLocked loads the goal from disk. Caller MUST hold gm.mu (write lock).
func (gm *GoalManager) loadFromFileLocked(sessionKey string) {
	data, err := os.ReadFile(goalFilePath(sessionKey))
	if err != nil {
		return // file doesn't exist or error — leave map empty
	}
	var g Goal
	if json.Unmarshal(data, &g) != nil || g.Objective == "" {
		return
	}
	gm.goals[sessionKey] = &g
}

// GoalInfo returns a protocol.GoalInfo snapshot for the given session, or nil.
// Reads fields under RLock to prevent data races with Complete.
func (gm *GoalManager) GoalInfo(sessionKey string) *protocol.GoalInfo {
	gm.mu.RLock()
	g, ok := gm.goals[sessionKey]
	gm.mu.RUnlock()
	if ok {
		return &protocol.GoalInfo{
			Objective: g.Objective,
			Status:    string(g.Status),
			Summary:   g.Summary,
		}
	}
	// Lazy load — same pattern as Get but returns GoalInfo instead of Goal.
	gm.mu.Lock()
	defer gm.mu.Unlock()
	if gm.loaded[sessionKey] {
		g, ok := gm.goals[sessionKey]
		if !ok {
			return nil
		}
		return &protocol.GoalInfo{
			Objective: g.Objective,
			Status:    string(g.Status),
			Summary:   g.Summary,
		}
	}
	gm.loaded[sessionKey] = true
	gm.loadFromFileLocked(sessionKey)
	g, ok = gm.goals[sessionKey]
	if !ok {
		return nil
	}
	return &protocol.GoalInfo{
		Objective: g.Objective,
		Status:    string(g.Status),
		Summary:   g.Summary,
	}
}

// SetWithOptions creates or replaces a goal with optional verification command
// and continuation/duration budget guards.
func (gm *GoalManager) SetWithOptions(sessionKey, objective, verifyCmd string, maxContinuations, maxDurationSec int) {
	gm.mu.Lock()
	gm.goals[sessionKey] = &Goal{
		Objective:        objective,
		Status:           GoalActive,
		CreatedAt:        time.Now(),
		VerifyCmd:        verifyCmd,
		MaxContinuations: maxContinuations,
		MaxDurationSec:   maxDurationSec,
	}
	gm.mu.Unlock()
	_ = gm.SaveToFile(sessionKey)
}

// IncrementContinuation atomically increments the continuation counter and
// checks whether budget limits (MaxContinuations / MaxDurationSec) were exceeded.
func (gm *GoalManager) IncrementContinuation(sessionKey string) (count int, limitExceeded string) {
	gm.mu.Lock()
	g, ok := gm.goals[sessionKey]
	if !ok || g == nil || g.Status != GoalActive {
		gm.mu.Unlock()
		return 0, ""
	}
	maxCont := g.MaxContinuations
	if maxCont <= 0 {
		maxCont = defaultMaxGoalContinuations
	}
	if g.Continuations >= maxCont {
		gm.mu.Unlock()
		return g.Continuations, fmt.Sprintf("max continuations (%d) reached", maxCont)
	}
	if g.MaxDurationSec > 0 && !g.CreatedAt.IsZero() && time.Since(g.CreatedAt) > time.Duration(g.MaxDurationSec)*time.Second {
		gm.mu.Unlock()
		return g.Continuations, fmt.Sprintf("max duration (%ds) reached", g.MaxDurationSec)
	}
	g.Continuations++
	count = g.Continuations
	gm.mu.Unlock()
	_ = gm.SaveToFile(sessionKey)
	return count, ""
}

// Clear removes the goal for the given session.
func (gm *GoalManager) Clear(sessionKey string) {
	gm.mu.Lock()
	delete(gm.goals, sessionKey)
	gm.mu.Unlock()
	_ = gm.SaveToFile(sessionKey) // deletes file
}

// Complete marks the goal as completed with a summary.
func (gm *GoalManager) Complete(sessionKey, summary string) {
	gm.mu.Lock()
	if g, ok := gm.goals[sessionKey]; ok && g.Status == GoalActive {
		g.Status = GoalCompleted
		g.Summary = summary
	}
	gm.mu.Unlock()
	_ = gm.SaveToFile(sessionKey)
}

// hasActiveGoal reports whether the session has an unfinished goal.
//
// Used by the turn-less command path (agent.go processMessage command dispatch):
// a command reply returns straight to the channel without ever entering the Run
// loop, and the goal's "work until done" continuation lives ONLY inside the Run
// loop (PreTurnEnd hook → maybeContinueTurn). So without this check any command
// executed while a goal is active (/compress, /settings, …) parks the session in
// idle with work still pending — 2026-10-21 user report "压缩后会话没自动继续".
func (a *Agent) hasActiveGoal(channel, chatID string) bool {
	if a.goalManager == nil {
		return false
	}
	g := a.goalManager.Get(qualifyChatID(channel, chatID))
	return g != nil && g.Status == GoalActive
}

// resumeRunAfterCommand hands control back to the Run loop after a turn-less
// command reply, when the session still has an active goal. Returns true when a
// resume turn was injected.
func (a *Agent) resumeRunAfterCommand(channel, chatID, senderID string) bool {
	if !a.hasActiveGoal(channel, chatID) {
		return false
	}
	a.InjectInboundResume(channel, chatID, senderID)
	return true
}

// SetActiveGoal sets an active goal for the given session without slash-command
// parsing (so objectives containing `--verify` or markdown are preserved verbatim).
func (a *Agent) SetActiveGoal(channel, chatID, objective string) {
	if a.goalManager == nil || objective == "" {
		return
	}
	a.goalManager.Set(qualifyChatID(channel, chatID), objective)
	a.emitGoalProgress(channel, chatID)
}

// formatGoalElapsed formats elapsed wall time cleanly as e.g. "12m", "1h 05m", or "45s".
func formatGoalElapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	totalSec := int(d.Seconds())
	if totalSec < 60 {
		return fmt.Sprintf("%ds", totalSec)
	}
	hours := totalSec / 3600
	mins := (totalSec % 3600) / 60
	if hours > 0 {
		return fmt.Sprintf("%dh %dm", hours, mins)
	}
	return fmt.Sprintf("%dm", mins)
}

// PreTurnEndHook returns a CallbackHook that injects a goal-continuation
// prompt when the session has an active goal. When the goal is completed
// or cleared, the hook does nothing, allowing the turn to end naturally.
func (gm *GoalManager) PreTurnEndHook() *hooks.CallbackHook {
	return &hooks.CallbackHook{
		Name: "goal-pre-turn-end",
		Fn: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
			e, ok := event.(*hooks.PreTurnEndEvent)
			if !ok {
				return nil, nil
			}
			sessionKey := sessionaddr.Key(e.Channel, e.ChatID)
			goal := gm.Get(sessionKey)
			if goal == nil || goal.Status != GoalActive {
				return nil, nil
			}
			contCount, limitExceeded := gm.IncrementContinuation(sessionKey)
			if limitExceeded != "" {
				// Budget guard: stop auto-continuing and let the user decide.
				return nil, nil
			}
			e.Continue = true
			elapsed := formatGoalElapsed(time.Since(goal.CreatedAt))
			verifyNote := ""
			if goal.VerifyCmd != "" {
				verifyNote = fmt.Sprintf("\nNote: set_goal_complete will run verification command `%s` and require exit code 0.\n", goal.VerifyCmd)
			}
			e.Reason = fmt.Sprintf(
				"Stop hook blocked termination: You are still working toward the user's goal. Do not stop until the task is fully complete.\n\n"+
					"Time spent so far: %s Continuation: #%d\n\n"+
					"Before concluding, verify your work:\n\n"+
					"Re-read the original request and identify every concrete deliverable.\n"+
					"Build a checklist that maps every explicit requirement and deliverable to concrete evidence.\n"+
					"For each deliverable, confirm it is done by checking actual output: file contents, test results, build logs, etc.\n"+
					"Wanting to be done or having spent effort is not the same as being done. Only real evidence counts.\n"+
					"If anything is unfinished or unverified, keep going. If anything is uncertain, then spend more time to validate.\n%s\n"+
					"Once every deliverable is genuinely complete, call the set_goal_complete tool with a summary of what was accomplished to signal you are finished. Do NOT declare the goal complete without calling set_goal_complete.\n\n"+
					"If there is still work to do, take the next step now.\n\n"+
					"Original request: %s",
				elapsed,
				contCount,
				verifyNote,
				goal.Objective,
			)
			return nil, nil
		},
	}
}
