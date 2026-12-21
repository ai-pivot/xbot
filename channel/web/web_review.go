package web

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"xbot/channel"
	"xbot/config"
	"xbot/internal/sessionaddr"
	"xbot/tools"
)

const reviewFallbackMaxBytes = 256 << 10 // 256 KiB safety cap

// handleTurnDiff serves GET /api/turn-diff?channel=web&chat_id=...&turn_id=...&path=...
//
// Strictly read-only:
//  1. Primary: reads exact before/after full-file content from the session's
//     shadow.git checkpoint store (~/.xbot/checkpoints/<sessionKey>/shadow.git)
//     without creating any new git objects.
//  2. Fallback (for historical turns created before web shadow.git was enabled):
//     reads the current file from disk within the session's workspace directory
//     (capped at 256 KiB, binary-checked) so the Review panel can still expand
//     unchanged surrounding context lines (+10 / +N more lines).
func (wc *WebChannel) handleTurnDiff(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	senderID := senderIDFromContext(r.Context())
	userID := userIDFromContext(r.Context())

	channelName := strings.TrimSpace(r.URL.Query().Get("channel"))
	if channelName == "" {
		channelName = "web"
	}
	chatID := strings.TrimSpace(r.URL.Query().Get("chat_id"))
	filePath := strings.TrimSpace(r.URL.Query().Get("path"))
	turnIDStr := strings.TrimSpace(r.URL.Query().Get("turn_id"))
	if chatID == "" || filePath == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "chat_id and path are required")
		return
	}
	if !wc.canAccessSession(r.Context(), userID, senderID, channelName, chatID) {
		jsonErrorResponse(w, http.StatusForbidden, "forbidden")
		return
	}

	turnID := 0
	if turnIDStr != "" {
		if v, err := strconv.Atoi(turnIDStr); err == nil && v > 0 {
			turnID = v
		}
	}

	// Tier 1: shadow.git exact before/after snapshot.
	if turnID > 0 {
		sessionKey := sessionaddr.Key(channelName, chatID)
		baseDir := filepath.Join(config.XbotHome(), "checkpoints", sessionKey)
		if info, err := os.Stat(filepath.Join(baseDir, "shadow.git")); err == nil && info.IsDir() {
			if store, err := tools.NewCheckpointStore(baseDir); err == nil {
				if res, derr := store.TurnFileContext(turnID, filePath); derr == nil && res.Available {
					writeJSON(w, http.StatusOK, res)
					return
				}
			}
		}
	}

	// Tier 2: fallback to current file on disk + persisted iteration_history diff
	// (so folded historical turns hydrate BOTH the exact unified diff and full
	// surrounding context in a single /api/turn-diff request).
	baseWorkDir := wc.workDir
	var persistedDiff string
	if wc.store != nil {
		if tenantID, err := wc.store.Tenant().GetTenantIDByChannelChatID(channelName, chatID); err == nil && tenantID > 0 {
			if cwd, cerr := wc.store.Tenant().GetTenantCWD(tenantID); cerr == nil && strings.TrimSpace(cwd) != "" {
				baseWorkDir = strings.TrimSpace(cwd)
			}
			if turnID > 0 {
				if sess, serr := wc.store.Session(tenantID); serr == nil && sess != nil {
					if recs, rerr := sess.GetIterationHistoryByTurn(tenantID, uint64(turnID)); rerr == nil && len(recs) > 0 {
						persistedDiff = channel.ExtractTurnFileDiff(recs, filePath)
					}
				}
			}
		}
	}

	resolved := resolveReviewFallbackPath(baseWorkDir, filePath, persistedDiff != "")
	if resolved == "" {
		if persistedDiff != "" {
			writeJSON(w, http.StatusOK, tools.TurnFileContextResult{
				Available: true,
				Source:    "workspace_disk",
				Path:      filePath,
				Diff:      persistedDiff,
			})
			return
		}
		writeJSON(w, http.StatusOK, tools.TurnFileContextResult{Available: false})
		return
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		if persistedDiff != "" {
			writeJSON(w, http.StatusOK, tools.TurnFileContextResult{
				Available: true,
				Source:    "workspace_disk",
				Path:      filePath,
				Diff:      persistedDiff,
			})
			return
		}
		writeJSON(w, http.StatusOK, tools.TurnFileContextResult{Available: false})
		return
	}
	check := data
	if len(check) > 8192 {
		check = check[:8192]
	}
	if bytes.IndexByte(check, 0) >= 0 {
		writeJSON(w, http.StatusOK, tools.TurnFileContextResult{
			Available: true,
			Source:    "workspace_disk",
			Path:      filePath,
			Binary:    true,
		})
		return
	}
	truncated := false
	if len(data) > reviewFallbackMaxBytes {
		data = data[:reviewFallbackMaxBytes]
		truncated = true
	}
	writeJSON(w, http.StatusOK, tools.TurnFileContextResult{
		Available: true,
		Source:    "workspace_disk",
		Path:      filePath,
		After:     string(data),
		Diff:      persistedDiff,
		Truncated: truncated,
	})
}

func resolveReviewFallbackPath(workDir, rawPath string, allowOutsideWorkDir bool) string {
	cleaned := strings.TrimSpace(rawPath)
	if cleaned == "" || strings.Contains(cleaned, "\x00") {
		return ""
	}
	var candidate string
	if filepath.IsAbs(cleaned) {
		candidate = filepath.Clean(cleaned)
	} else if workDir != "" {
		candidate = filepath.Clean(filepath.Join(workDir, cleaned))
	} else {
		return ""
	}
	info, err := os.Stat(candidate)
	if err != nil || info.IsDir() {
		return ""
	}
	// Enforce workDir containment for both relative and absolute paths (including
	// symlink targets) unless this exact file has a persisted edit diff for the turn.
	if !allowOutsideWorkDir {
		if workDir == "" {
			return ""
		}
		absWork, err := filepath.Abs(workDir)
		if err != nil {
			return ""
		}
		if realWork, err := filepath.EvalSymlinks(absWork); err == nil {
			absWork = realWork
		}
		realCandidate := candidate
		if rc, err := filepath.EvalSymlinks(candidate); err == nil {
			realCandidate = rc
		}
		rel, err := filepath.Rel(absWork, realCandidate)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return ""
		}
	}
	return candidate
}

// POST /api/turn-diff/revert — surgical per-file or per-hunk revert backed by
// shadow.git checkpoints (no full-turn destructive rewind).
func (wc *WebChannel) handleTurnDiffRevert(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	userID := userIDFromContext(r.Context())

	var body struct {
		Channel  string   `json:"channel"`
		ChatID   string   `json:"chat_id"`
		TurnID   int      `json:"turn_id"`
		Path     string   `json:"path"`
		Mode     string   `json:"mode"` // "file" (default) | "hunk"
		NewStart int      `json:"new_start,omitempty"`
		OldLines []string `json:"old_lines,omitempty"`
		NewLines []string `json:"new_lines,omitempty"`
	}
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	channelName := strings.TrimSpace(body.Channel)
	if channelName == "" {
		channelName = "web"
	}
	chatID := strings.TrimSpace(body.ChatID)
	filePath := strings.TrimSpace(body.Path)
	if chatID == "" || filePath == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "chat_id and path are required")
		return
	}
	if !wc.canAccessSession(r.Context(), userID, senderID, channelName, chatID) {
		jsonErrorResponse(w, http.StatusForbidden, "forbidden")
		return
	}

	mode := strings.ToLower(strings.TrimSpace(body.Mode))
	if mode == "" {
		mode = "file"
	}

	baseWorkDir := wc.workDir
	if wc.store != nil {
		if tenantID, err := wc.store.Tenant().GetTenantIDByChannelChatID(channelName, chatID); err == nil && tenantID > 0 {
			if cwd, cerr := wc.store.Tenant().GetTenantCWD(tenantID); cerr == nil && strings.TrimSpace(cwd) != "" {
				baseWorkDir = strings.TrimSpace(cwd)
			}
		}
	}

	switch mode {
	case "hunk":
		if baseWorkDir == "" {
			jsonErrorResponse(w, http.StatusBadRequest, "workspace directory unavailable")
			return
		}
		if err := tools.RevertHunk(baseWorkDir, filePath, body.NewStart, body.OldLines, body.NewLines); err != nil {
			jsonErrorResponse(w, http.StatusConflict, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "hunk", "path": filePath})
	case "file":
		if body.TurnID <= 0 {
			jsonErrorResponse(w, http.StatusBadRequest, "turn_id is required for file revert")
			return
		}
		sessionKey := sessionaddr.Key(channelName, chatID)
		baseDir := filepath.Join(config.XbotHome(), "checkpoints", sessionKey)
		store, err := tools.NewCheckpointStore(baseDir)
		if err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := store.RevertFile(body.TurnID, filePath); err != nil {
			jsonErrorResponse(w, http.StatusConflict, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "file", "path": filePath, "turn_id": body.TurnID})
	default:
		jsonErrorResponse(w, http.StatusBadRequest, "mode must be 'file' or 'hunk'")
	}
}
