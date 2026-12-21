package protocol

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"xbot/internal/textutil"
)

type FileSnapshot struct {
	TurnIdx    int    `json:"turn_idx"`
	ToolName   string `json:"tool_name"`
	FilePath   string `json:"file_path"`
	Existed    bool   `json:"existed"`
	ContentB64 string `json:"content_b64,omitempty"`
}

type ApprovalRequest struct {
	ToolName    string `json:"tool_name"`
	ToolArgs    string `json:"tool_args"`
	RunAs       string `json:"run_as"`
	Reason      string `json:"reason,omitempty"`
	Command     string `json:"command,omitempty"`
	FilePath    string `json:"file_path,omitempty"`
	ArgsSummary string `json:"args_summary,omitempty"`
}

type ApprovalResult struct {
	Approved   bool   `json:"approved"`
	DenyReason string `json:"deny_reason,omitempty"`
}

type ApprovalHandler interface {
	RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalResult, error)
}

type ApprovalState struct {
	mu      sync.RWMutex
	handler ApprovalHandler
	Timeout time.Duration `json:"timeout"`
}

// SetHandler replaces the approval handler at runtime.
func (s *ApprovalState) SetHandler(h ApprovalHandler) {
	s.mu.Lock()
	s.handler = h
	s.mu.Unlock()
}

// GetHandler returns the current approval handler.
func (s *ApprovalState) GetHandler() ApprovalHandler {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.handler
}

type RewindResult struct {
	Restored   []string `json:"restored"`
	CreatedDel []string `json:"created_del"`
	Skipped    []string `json:"skipped"`
	Errors     []string `json:"errors"`
}

// HistoryRewindResult reports chat-history and file-checkpoint outcomes
// independently. HistoryRewound is only true after the DB truncate commits.
type HistoryRewindResult struct {
	TargetHistoryID int64         `json:"target_history_id"`
	Draft           string        `json:"draft"`
	HistoryRewound  bool          `json:"history_rewound"`
	FilesRewound    bool          `json:"files_rewound"`
	Checkpoint      *RewindResult `json:"rewind_result,omitempty"`
	CheckpointError string        `json:"checkpoint_error,omitempty"`
}

type CheckpointStore interface {
	Rewind(turnIdx int) (RewindResult, error)
	Write(snap FileSnapshot) error
}

type CheckpointState struct {
	mu              sync.Mutex
	store           CheckpointStore
	turnIdx         int
	pending         map[string]FileSnapshot
	sessionStores   map[string]CheckpointStore
	sessionTurnIdxs map[string]int
	sessionPending  map[string]map[string]FileSnapshot
}

// NewCheckpointState creates a CheckpointState backed by the given store.
func NewCheckpointState(store CheckpointStore) *CheckpointState {
	return &CheckpointState{
		store:           store,
		pending:         make(map[string]FileSnapshot),
		sessionStores:   make(map[string]CheckpointStore),
		sessionTurnIdxs: make(map[string]int),
		sessionPending:  make(map[string]map[string]FileSnapshot),
	}
}

// SetTurnIdx sets the current turn index (default/CLI session). Should be called before each agent turn.
func (cs *CheckpointState) SetTurnIdx(idx int) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.turnIdx = idx
}

// TurnIdx returns the current turn index (default/CLI session).
func (cs *CheckpointState) TurnIdx() int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.turnIdx
}

// SetTurnIdxForSession sets the current turn index for a specific session key.
func (cs *CheckpointState) SetTurnIdxForSession(sessionKey string, idx int) {
	if sessionKey == "" {
		cs.SetTurnIdx(idx)
		return
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.sessionTurnIdxs == nil {
		cs.sessionTurnIdxs = make(map[string]int)
	}
	cs.sessionTurnIdxs[sessionKey] = idx
}

// TurnIdxForSession returns the turn index for a specific session key, falling
// back to the default turnIdx if unset.
func (cs *CheckpointState) TurnIdxForSession(sessionKey string) int {
	if sessionKey == "" {
		return cs.TurnIdx()
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if idx, ok := cs.sessionTurnIdxs[sessionKey]; ok {
		return idx
	}
	return cs.turnIdx
}

// Store returns the default underlying CheckpointStore (thread-safe).
func (cs *CheckpointState) Store() CheckpointStore {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.store
}

// SetStore replaces the default underlying CheckpointStore (used by CLI single-session mode).
func (cs *CheckpointState) SetStore(store CheckpointStore) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.store = store
}

// SetStoreForSession binds a session-specific CheckpointStore so concurrent
// sessions never cross-contaminate each other's file rollback checkpoints.
func (cs *CheckpointState) SetStoreForSession(sessionKey string, store CheckpointStore) {
	if sessionKey == "" {
		cs.SetStore(store)
		return
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.sessionStores == nil {
		cs.sessionStores = make(map[string]CheckpointStore)
	}
	if store == nil {
		delete(cs.sessionStores, sessionKey)
		return
	}
	cs.sessionStores[sessionKey] = store
}

// StoreForSession returns the CheckpointStore bound to sessionKey. When
// sessionKey is empty (legacy/unit-test callers without channel/chat), it falls
// back to the default store. When sessionKey is non-empty, it ONLY returns that
// session's store (never leaking another session's store).
func (cs *CheckpointState) StoreForSession(sessionKey string) CheckpointStore {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if sessionKey != "" {
		if store, ok := cs.sessionStores[sessionKey]; ok {
			return store
		}
		// Fallback to default store ONLY when no per-session stores are registered
		// (preserves legacy unit tests that call NewCheckpointState(store) directly).
		if len(cs.sessionStores) == 0 {
			return cs.store
		}
		return nil
	}
	return cs.store
}

// RemoveSession cleans up per-session store/turn/pending references.
func (cs *CheckpointState) RemoveSession(sessionKey string) {
	if sessionKey == "" {
		return
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	delete(cs.sessionStores, sessionKey)
	delete(cs.sessionTurnIdxs, sessionKey)
	delete(cs.sessionPending, sessionKey)
}

// SetPending stores a file snapshot for the given path (default session).
func (cs *CheckpointState) SetPending(filePath string, snap FileSnapshot) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.pending == nil {
		cs.pending = make(map[string]FileSnapshot)
	}
	cs.pending[filePath] = snap
}

// GetAndDeletePending retrieves and removes the snapshot for the given path (default session).
func (cs *CheckpointState) GetAndDeletePending(filePath string) (FileSnapshot, bool) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	snap, found := cs.pending[filePath]
	if found {
		delete(cs.pending, filePath)
	}
	return snap, found
}

// SetPendingForSession stores a file snapshot scoped to sessionKey + filePath.
func (cs *CheckpointState) SetPendingForSession(sessionKey, filePath string, snap FileSnapshot) {
	if sessionKey == "" {
		cs.SetPending(filePath, snap)
		return
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.sessionPending == nil {
		cs.sessionPending = make(map[string]map[string]FileSnapshot)
	}
	m := cs.sessionPending[sessionKey]
	if m == nil {
		m = make(map[string]FileSnapshot)
		cs.sessionPending[sessionKey] = m
	}
	m[filePath] = snap
}

// GetAndDeletePendingForSession retrieves and removes a session-scoped file snapshot.
func (cs *CheckpointState) GetAndDeletePendingForSession(sessionKey, filePath string) (FileSnapshot, bool) {
	if sessionKey == "" {
		return cs.GetAndDeletePending(filePath)
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	m := cs.sessionPending[sessionKey]
	if m == nil {
		return FileSnapshot{}, false
	}
	snap, found := m[filePath]
	if found {
		delete(m, filePath)
		if len(m) == 0 {
			delete(cs.sessionPending, sessionKey)
		}
	}
	return snap, found
}

// ExtractRunAsAndReason parses the "run_as" and "reason" fields from JSON tool arguments.
// Returns empty strings if not present or on parse error.
func ExtractRunAsAndReason(args string) (runAs, reason string) {
	var raw struct {
		RunAs  string `json:"run_as"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(args), &raw); err != nil {
		return "", ""
	}
	return raw.RunAs, raw.Reason
}

// TruncateApprovalText truncates s to at most max bytes, appending "..." if
// truncated. Whitespace is trimmed first.
func TruncateApprovalText(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 || len(s) <= max {
		return s
	}
	if max <= 3 {
		return textutil.TruncateBytes(s, max)
	}
	return textutil.TruncateBytesWithSuffix(s, max, "...")
}

// PopulateApprovalDetails extracts human-readable details for the approval dialog.
func PopulateApprovalDetails(req *ApprovalRequest, toolName, args string) {
	const maxDisplayLen = 160

	switch toolName {
	case "Shell":
		var p struct {
			Command string `json:"command"`
			Reason  string `json:"reason"`
		}
		if json.Unmarshal([]byte(args), &p) == nil {
			req.Command = TruncateApprovalText(p.Command, maxDisplayLen)
			req.ArgsSummary = req.Command
			if strings.TrimSpace(p.Reason) != "" {
				req.Reason = TruncateApprovalText(p.Reason, maxDisplayLen)
			} else {
				req.Reason = fmt.Sprintf("Execute command as %q", req.RunAs)
			}
		}
	case "FileCreate":
		var p struct {
			Path   string `json:"path"`
			RunAs  string `json:"run_as"`
			Reason string `json:"reason"`
		}
		if json.Unmarshal([]byte(args), &p) == nil {
			req.FilePath = TruncateApprovalText(p.Path, maxDisplayLen)
			req.ArgsSummary = req.FilePath
			if strings.TrimSpace(p.Reason) != "" {
				req.Reason = TruncateApprovalText(p.Reason, maxDisplayLen)
			} else {
				req.Reason = fmt.Sprintf("Create file as %q", req.RunAs)
			}
		}
	case "FileReplace":
		var p struct {
			Path      string `json:"path"`
			OldString string `json:"old_string"`
			NewString string `json:"new_string"`
			Reason    string `json:"reason"`
		}
		if json.Unmarshal([]byte(args), &p) == nil {
			req.FilePath = TruncateApprovalText(p.Path, maxDisplayLen)
			req.ArgsSummary = fmt.Sprintf("old=%q new=%q", TruncateApprovalText(p.OldString, 40), TruncateApprovalText(p.NewString, 40))
			if strings.TrimSpace(p.Reason) != "" {
				req.Reason = TruncateApprovalText(p.Reason, maxDisplayLen)
			} else {
				req.Reason = fmt.Sprintf("Modify file as %q", req.RunAs)
			}
		}
	}
	if req.Reason == "" {
		req.Reason = fmt.Sprintf("Execute %s as %q", toolName, req.RunAs)
	}
}
