package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"xbot/protocol"
	"xbot/storage/common"
)

// InteractionCallbacks connects WebChannel's /api/asks, /api/artifacts, and
// /api/review-comments endpoints to the backing InteractionService.
type InteractionCallbacks struct {
	ListAsks                   func(channel, chatID, status string, limit int) ([]protocol.AskCard, error)
	CountPendingAsks           func(channel, chatID string) (int, error)
	GetAsk                     func(id string) (*protocol.AskCard, error)
	RespondAsk                 func(id string, answer protocol.AskAnswer) (*protocol.AskCard, error)
	ListArtifacts              func(channel, chatID string, limit int) ([]protocol.SessionArtifact, error)
	ListArtifactsWithSubAgents func(rootChannel, rootChatID string, limit int) ([]protocol.SessionArtifact, error)
	GetArtifact                func(id string) (*protocol.SessionArtifact, error)
	ListRevisions              func(artifactID string) ([]protocol.ArtifactRevision, error)
	ResolveArtifactPath        func(artifactID string, version int) (string, *protocol.SessionArtifact, error)
	UpdateReviewStatus         func(artifactID, status string) (*protocol.SessionArtifact, error)
	DeleteArtifact             func(artifactID string) (*protocol.SessionArtifact, error)
	ListComments               func(channel, chatID, targetType, targetID, status string) ([]protocol.ReviewComment, error)
	CreateComment              func(c protocol.ReviewComment) (*protocol.ReviewComment, error)
	UpdateComment              func(id string, body, status *string) (*protocol.ReviewComment, error)
	DeleteComment              func(id string) (*protocol.ReviewComment, error)
	SubmitComments             func(channel, chatID, targetType, targetID string, ids []string) (string, []protocol.ReviewComment, error)
	// DispatchToAgentSession delivers Proceed / ReviewComments prompts directly
	// to an interactive sub-agent (channel="agent") instead of bus.Inbound,
	// preventing the main agent from running inside a sub-agent's DB.
	DispatchToAgentSession func(ctx context.Context, agentKey, content, senderID string) error
	// DispatchAskAnswerToAgentSession delivers a confirmed AskCard answer to a
	// live interactive sub-agent while preserving its structured NotificationEnvelope.
	DispatchAskAnswerToAgentSession func(ctx context.Context, agentKey string, card *protocol.AskCard, content, senderID string) error
	// DeliverAskAnswerToOrigin routes a confirmed AskCard answer back to the
	// originating sub-agent (and completes any correlated interaction task).
	DeliverAskAnswerToOrigin func(ctx context.Context, card *protocol.AskCard, prompt, senderID string) error
}

// BroadcastAskUpdated pushes an AskCard create/resolve update over SSE/WS.
// Broadcasts globally to all authenticated web clients so cross-session badges
// update in real time.
func (wc *WebChannel) BroadcastAskUpdated(card *protocol.AskCard) {
	if wc == nil || wc.hub == nil || card == nil {
		return
	}
	wc.hub.BroadcastToWeb(protocol.WSMessage{
		Type:    protocol.MsgTypeAskUpdated,
		Channel: card.Channel,
		ChatID:  card.ChatID,
		AskCard: card,
	})
}

// BroadcastArtifactUpdated pushes an artifact upsert/review/delete update over SSE/WS.
func (wc *WebChannel) BroadcastArtifactUpdated(channel, chatID string, art *protocol.SessionArtifact, deletedID string) {
	if wc == nil || wc.hub == nil {
		return
	}
	wc.hub.BroadcastToWeb(protocol.WSMessage{
		Type:              protocol.MsgTypeArtifactUpdated,
		Channel:           channel,
		ChatID:            chatID,
		Artifact:          art,
		ArtifactDeletedID: deletedID,
	})
}

// BroadcastReviewCommentsUpdated pushes a comment create/update/delete/submit event.
func (wc *WebChannel) BroadcastReviewCommentsUpdated(channel, chatID string, ev *protocol.ReviewCommentEvent) {
	if wc == nil || wc.hub == nil || ev == nil {
		return
	}
	wc.hub.BroadcastToWeb(protocol.WSMessage{
		Type:               protocol.MsgTypeReviewCommentsUpdated,
		Channel:            channel,
		ChatID:             chatID,
		ReviewCommentEvent: ev,
	})
}

// ---------------------------------------------------------------------------
// /api/asks & /api/asks/{id}/respond
// ---------------------------------------------------------------------------

func (wc *WebChannel) handleAsks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	cb := wc.callbacks.Interactions
	if cb == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "interactions not available")
		return
	}
	q := r.URL.Query()
	channel := strings.TrimSpace(q.Get("channel"))
	chatID := strings.TrimSpace(q.Get("chat_id"))
	status := strings.TrimSpace(q.Get("status"))
	if status == "" {
		status = "pending"
	}
	limit := 50
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	if chatID != "" && channel == "" {
		identity := wc.inboundIdentityFromRequest(r)
		channel = wc.inferAPISessionChannel(identity.SenderID, chatID)
	}
	items, err := cb.ListAsks(channel, chatID, status, limit)
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	globalPending, _ := cb.CountPendingAsks("", "")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"items":          items,
		"global_pending": globalPending,
	})
}

func (wc *WebChannel) handleAskByID(w http.ResponseWriter, r *http.Request) {
	cb := wc.callbacks.Interactions
	if cb == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "interactions not available")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/asks/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "ask id is required")
		return
	}
	askID := parts[0]

	if len(parts) == 2 && parts[1] == "respond" {
		if r.Method != http.MethodPost {
			jsonErrorResponse(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		var ans protocol.AskAnswer
		if err := decodeJSONBody(r, &ans, false); err != nil {
			jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
			return
		}
		card, err := cb.RespondAsk(askID, ans)
		if err != nil {
			if errors.Is(err, common.ErrAskNotFound) {
				jsonErrorResponse(w, http.StatusNotFound, "ask card not found")
				return
			}
			if errors.Is(err, common.ErrAskAlreadyResolved) {
				writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": err.Error(), "ask": card})
				return
			}
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		wc.BroadcastAskUpdated(card)

		// Deliver the user's decision directly into the originating session when confirmed.
		dispatched := false
		dispatchErr := ""
		if card.Status == "answered" {
			prompt := formatAskResponsePrompt(card)
			askNotif := protocol.BuildAskAnswerNotification(card)
			identity := wc.inboundIdentityFromRequest(r)
			var derr error
			if strings.TrimSpace(card.OriginSession) != "" && cb.DeliverAskAnswerToOrigin != nil {
				derr = cb.DeliverAskAnswerToOrigin(r.Context(), card, prompt, identity.SenderID)
			} else if card.Channel == "agent" && cb.DispatchAskAnswerToAgentSession != nil {
				derr = cb.DispatchAskAnswerToAgentSession(r.Context(), card.ChatID, card, prompt, identity.SenderID)
			} else if card.Channel == "agent" && cb.DispatchToAgentSession != nil {
				derr = cb.DispatchToAgentSession(r.Context(), card.ChatID, prompt, identity.SenderID)
			} else {
				_, _, _, _, _, _, derr = wc.dispatchUserMessageWithNotification(r.Context(), identity, protocol.WSClientMessage{
					Channel: card.Channel,
					ChatID:  card.ChatID,
					Content: prompt,
				}, askNotif)
			}
			if derr == nil {
				dispatched = true
			} else {
				dispatchErr = derr.Error()
			}
		}
		resp := map[string]any{
			"ok":         true,
			"ask":        card,
			"dispatched": dispatched,
		}
		if dispatchErr != "" {
			resp["dispatch_error"] = dispatchErr
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	if r.Method == http.MethodGet && len(parts) == 1 {
		card, err := cb.GetAsk(askID)
		if err != nil {
			if errors.Is(err, common.ErrAskNotFound) {
				jsonErrorResponse(w, http.StatusNotFound, "ask card not found")
				return
			}
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ask": card})
		return
	}

	jsonErrorResponse(w, http.StatusNotFound, "unknown ask endpoint")
}

func formatAskResponsePrompt(card *protocol.AskCard) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Decision: %s]\n", card.Title)
	if card.Answer != nil {
		if len(card.Answer.SelectedIDs) > 0 {
			labelMap := make(map[string]string, len(card.Options))
			for _, o := range card.Options {
				labelMap[o.ID] = o.Label
			}
			labels := make([]string, 0, len(card.Answer.SelectedIDs))
			for _, id := range card.Answer.SelectedIDs {
				if lbl, ok := labelMap[id]; ok && lbl != "" {
					labels = append(labels, lbl)
				} else {
					labels = append(labels, id)
				}
			}
			fmt.Fprintf(&b, "Selected: %s\n", strings.Join(labels, ", "))
		}
		if strings.TrimSpace(card.Answer.FreeText) != "" {
			fmt.Fprintf(&b, "Note: %s\n", strings.TrimSpace(card.Answer.FreeText))
		}
		if len(card.Answer.SelectedIDs) == 0 && strings.TrimSpace(card.Answer.FreeText) == "" {
			b.WriteString("Confirmed — please proceed.\n")
		}
	}
	return strings.TrimSpace(b.String())
}

// ---------------------------------------------------------------------------
// /api/artifacts & /api/artifacts/{id}[/content|/proceed]
// ---------------------------------------------------------------------------

func (wc *WebChannel) handleArtifacts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	cb := wc.callbacks.Interactions
	if cb == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "interactions not available")
		return
	}
	q := r.URL.Query()
	channel := strings.TrimSpace(q.Get("channel"))
	chatID := strings.TrimSpace(q.Get("chat_id"))
	if chatID != "" && channel == "" {
		identity := wc.inboundIdentityFromRequest(r)
		channel = wc.inferAPISessionChannel(identity.SenderID, chatID)
	}
	includeSubagents := q.Get("include_subagents") != "0"
	var items []protocol.SessionArtifact
	var err error
	if includeSubagents && channel != "" && channel != "agent" && chatID != "" && cb.ListArtifactsWithSubAgents != nil {
		items, err = cb.ListArtifactsWithSubAgents(channel, chatID, 100)
	} else {
		items, err = cb.ListArtifacts(channel, chatID, 100)
	}
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"items": items,
	})
}

func (wc *WebChannel) handleArtifactByID(w http.ResponseWriter, r *http.Request) {
	cb := wc.callbacks.Interactions
	if cb == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "interactions not available")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/artifacts/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "artifact id is required")
		return
	}
	artID := parts[0]

	// GET /api/artifacts/{id}/content?version=&inline=1
	if len(parts) == 2 && parts[1] == "content" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			jsonErrorResponse(w, http.StatusMethodNotAllowed, "GET required")
			return
		}
		ver := 0
		if rawVer := strings.TrimSpace(r.URL.Query().Get("version")); rawVer != "" {
			if n, err := strconv.Atoi(rawVer); err == nil && n > 0 {
				ver = n
			}
		}
		absPath, art, err := cb.ResolveArtifactPath(artID, ver)
		if err != nil {
			if errors.Is(err, common.ErrArtifactNotFound) {
				jsonErrorResponse(w, http.StatusNotFound, "artifact not found")
				return
			}
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		f, err := os.Open(absPath)
		if err != nil {
			jsonErrorResponse(w, http.StatusNotFound, "artifact file missing on disk")
			return
		}
		defer func() { _ = f.Close() }()
		st, err := f.Stat()
		if err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", art.MimeType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Cache-Control", "private, max-age=60")
		if art.SHA256 != "" {
			w.Header().Set("ETag", fmt.Sprintf(`"%s-v%d"`, art.SHA256, art.Version))
		}
		switch art.Kind {
		case "html":
			// Enforce CSP `sandbox allow-scripts` so direct navigation to
			// /api/artifacts/{id}/content runs HTML in an opaque origin and
			// cannot read XBot's localStorage/cookies or call same-origin APIs.
			w.Header().Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data: blob:; font-src data:; frame-ancestors 'self';")
		case "pdf":
			w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'self'; frame-ancestors 'self';")
		default:
			w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'self';")
		}
		if r.URL.Query().Get("download") == "1" {
			w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, art.FileName))
		} else {
			w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename=%q`, art.FileName))
		}
		http.ServeContent(w, r, art.FileName, st.ModTime(), f)
		return
	}

	// POST /api/artifacts/{id}/proceed
	if len(parts) == 2 && parts[1] == "proceed" {
		if r.Method != http.MethodPost {
			jsonErrorResponse(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		var body struct {
			Note string `json:"note"`
		}
		_ = decodeJSONBody(r, &body, true)

		art, err := cb.UpdateReviewStatus(artID, "proceeded")
		if err != nil {
			if errors.Is(err, common.ErrArtifactNotFound) {
				jsonErrorResponse(w, http.StatusNotFound, "artifact not found")
				return
			}
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		// Submit any pending draft comments on this artifact together with Proceed.
		batchID, submitted, _ := cb.SubmitComments(art.Channel, art.ChatID, "artifact", art.ID, nil)
		if len(submitted) > 0 {
			wc.BroadcastReviewCommentsUpdated(art.Channel, art.ChatID, &protocol.ReviewCommentEvent{
				Action:     "submitted",
				TargetType: "artifact",
				TargetID:   art.ID,
				BatchID:    batchID,
				Submitted:  submitted,
			})
		}
		// Refresh draft count before broadcast
		if fresh, ferr := cb.GetArtifact(art.ID); ferr == nil {
			art = fresh
		}
		wc.BroadcastArtifactUpdated(art.Channel, art.ChatID, art, "")

		prompt := formatArtifactProceedPrompt(art, body.Note, submitted)
		identity := wc.inboundIdentityFromRequest(r)
		var derr error
		if art.Channel == "agent" && cb.DispatchToAgentSession != nil {
			derr = cb.DispatchToAgentSession(r.Context(), art.ChatID, prompt, identity.SenderID)
		} else {
			_, _, _, _, _, _, derr = wc.dispatchUserMessage(r.Context(), identity, protocol.WSClientMessage{
				Channel: art.Channel,
				ChatID:  art.ChatID,
				Content: prompt,
			})
		}
		resp := map[string]any{
			"ok":         true,
			"artifact":   art,
			"submitted":  submitted,
			"dispatched": derr == nil,
		}
		if derr != nil {
			resp["dispatch_error"] = derr.Error()
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// GET /api/artifacts/{id}
	if len(parts) == 1 && r.Method == http.MethodGet {
		art, err := cb.GetArtifact(artID)
		if err != nil {
			if errors.Is(err, common.ErrArtifactNotFound) {
				jsonErrorResponse(w, http.StatusNotFound, "artifact not found")
				return
			}
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		revs, _ := cb.ListRevisions(art.ID)
		comments, _ := cb.ListComments(art.Channel, art.ChatID, "artifact", art.ID, "all")
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"artifact":  art,
			"revisions": revs,
			"comments":  comments,
		})
		return
	}

	// DELETE /api/artifacts/{id}
	if len(parts) == 1 && r.Method == http.MethodDelete {
		art, err := cb.DeleteArtifact(artID)
		if err != nil {
			if errors.Is(err, common.ErrArtifactNotFound) {
				jsonErrorResponse(w, http.StatusNotFound, "artifact not found")
				return
			}
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		wc.BroadcastArtifactUpdated(art.Channel, art.ChatID, nil, art.ID)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted_id": art.ID})
		return
	}

	jsonErrorResponse(w, http.StatusNotFound, "unknown artifact endpoint")
}

// ---------------------------------------------------------------------------
// /api/review-comments & /api/review-comments/{id} & /api/review-comments/submit
// ---------------------------------------------------------------------------

func (wc *WebChannel) handleReviewComments(w http.ResponseWriter, r *http.Request) {
	cb := wc.callbacks.Interactions
	if cb == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "interactions not available")
		return
	}
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		channel := strings.TrimSpace(q.Get("channel"))
		chatID := strings.TrimSpace(q.Get("chat_id"))
		if chatID != "" && channel == "" {
			identity := wc.inboundIdentityFromRequest(r)
			channel = wc.inferAPISessionChannel(identity.SenderID, chatID)
		}
		items, err := cb.ListComments(
			channel,
			chatID,
			strings.TrimSpace(q.Get("target_type")),
			strings.TrimSpace(q.Get("target_id")),
			strings.TrimSpace(q.Get("status")),
		)
		if err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": items})

	case http.MethodPost:
		var input protocol.ReviewComment
		if err := decodeJSONBody(r, &input, false); err != nil {
			jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if input.ChatID != "" && input.Channel == "" {
			identity := wc.inboundIdentityFromRequest(r)
			input.Channel = wc.inferAPISessionChannel(identity.SenderID, input.ChatID)
		}
		created, err := cb.CreateComment(input)
		if err != nil {
			jsonErrorResponse(w, http.StatusBadRequest, err.Error())
			return
		}
		wc.BroadcastReviewCommentsUpdated(created.Channel, created.ChatID, &protocol.ReviewCommentEvent{
			Action:     "created",
			TargetType: created.TargetType,
			TargetID:   created.TargetID,
			Comment:    created,
		})
		if created.TargetType == "artifact" {
			if fresh, ferr := cb.GetArtifact(created.TargetID); ferr == nil {
				wc.BroadcastArtifactUpdated(fresh.Channel, fresh.ChatID, fresh, "")
			}
		}
		writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "comment": created})

	default:
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "GET or POST required")
	}
}

func (wc *WebChannel) handleReviewCommentSubpath(w http.ResponseWriter, r *http.Request) {
	cb := wc.callbacks.Interactions
	if cb == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "interactions not available")
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/review-comments/"), "/")
	if rest == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "comment id or action is required")
		return
	}

	// POST /api/review-comments/submit
	if rest == "submit" {
		if r.Method != http.MethodPost {
			jsonErrorResponse(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		var body struct {
			Channel    string   `json:"channel"`
			ChatID     string   `json:"chat_id"`
			TargetType string   `json:"target_type"`
			TargetID   string   `json:"target_id"`
			IDs        []string `json:"ids"`
			Summary    string   `json:"summary"`
		}
		if err := decodeJSONBody(r, &body, false); err != nil {
			jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if body.ChatID == "" {
			jsonErrorResponse(w, http.StatusBadRequest, "chat_id is required")
			return
		}
		if body.Channel == "" {
			identity := wc.inboundIdentityFromRequest(r)
			body.Channel = wc.inferAPISessionChannel(identity.SenderID, body.ChatID)
		}
		batchID, submitted, err := cb.SubmitComments(body.Channel, body.ChatID, body.TargetType, body.TargetID, body.IDs)
		if err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		if len(submitted) == 0 {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "submitted": []protocol.ReviewComment{}, "dispatched": false})
			return
		}

		wc.BroadcastReviewCommentsUpdated(body.Channel, body.ChatID, &protocol.ReviewCommentEvent{
			Action:     "submitted",
			TargetType: body.TargetType,
			TargetID:   body.TargetID,
			BatchID:    batchID,
			Submitted:  submitted,
		})
		// Update artifact review status if this batch targeted a single artifact.
		var art *protocol.SessionArtifact
		if body.TargetType == "artifact" && body.TargetID != "" {
			if updated, uerr := cb.UpdateReviewStatus(body.TargetID, "commented"); uerr == nil {
				art = updated
				wc.BroadcastArtifactUpdated(art.Channel, art.ChatID, art, "")
			}
		}

		prompt := formatReviewCommentsBatchPrompt(body.TargetType, art, body.Summary, submitted)
		identity := wc.inboundIdentityFromRequest(r)
		var derr error
		if body.Channel == "agent" && cb.DispatchToAgentSession != nil {
			derr = cb.DispatchToAgentSession(r.Context(), body.ChatID, prompt, identity.SenderID)
		} else {
			_, _, _, _, _, _, derr = wc.dispatchUserMessage(r.Context(), identity, protocol.WSClientMessage{
				Channel: body.Channel,
				ChatID:  body.ChatID,
				Content: prompt,
			})
		}
		resp := map[string]any{
			"ok":         true,
			"batch_id":   batchID,
			"submitted":  submitted,
			"dispatched": derr == nil,
		}
		if derr != nil {
			resp["dispatch_error"] = derr.Error()
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// PATCH or DELETE /api/review-comments/{id}
	commentID := rest
	switch r.Method {
	case http.MethodPatch:
		var body struct {
			Body   *string `json:"body"`
			Status *string `json:"status"`
		}
		if err := decodeJSONBody(r, &body, false); err != nil {
			jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
			return
		}
		updated, err := cb.UpdateComment(commentID, body.Body, body.Status)
		if err != nil {
			if errors.Is(err, common.ErrCommentNotFound) {
				jsonErrorResponse(w, http.StatusNotFound, "comment not found")
				return
			}
			jsonErrorResponse(w, http.StatusBadRequest, err.Error())
			return
		}
		wc.BroadcastReviewCommentsUpdated(updated.Channel, updated.ChatID, &protocol.ReviewCommentEvent{
			Action:     "updated",
			TargetType: updated.TargetType,
			TargetID:   updated.TargetID,
			Comment:    updated,
		})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "comment": updated})

	case http.MethodDelete:
		deleted, err := cb.DeleteComment(commentID)
		if err != nil {
			if errors.Is(err, common.ErrCommentNotFound) {
				jsonErrorResponse(w, http.StatusNotFound, "comment not found")
				return
			}
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		wc.BroadcastReviewCommentsUpdated(deleted.Channel, deleted.ChatID, &protocol.ReviewCommentEvent{
			Action:     "deleted",
			TargetType: deleted.TargetType,
			TargetID:   deleted.TargetID,
			CommentID:  deleted.ID,
		})
		if deleted.TargetType == "artifact" {
			if fresh, ferr := cb.GetArtifact(deleted.TargetID); ferr == nil {
				wc.BroadcastArtifactUpdated(fresh.Channel, fresh.ChatID, fresh, "")
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted_id": deleted.ID})

	default:
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "PATCH or DELETE required")
	}
}

func formatArtifactProceedPrompt(art *protocol.SessionArtifact, note string, comments []protocol.ReviewComment) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Approved artifact **%s** (`%s`, v%d) — please proceed.\n", art.Title, art.FileName, art.Version)
	if strings.TrimSpace(note) != "" {
		fmt.Fprintf(&b, "\nNote: %s\n", strings.TrimSpace(note))
	}
	if len(comments) > 0 {
		b.WriteString("\nWith the following inline notes:\n")
		writeFormattedComments(&b, comments)
	}
	return strings.TrimSpace(b.String())
}

func formatReviewCommentsBatchPrompt(targetType string, art *protocol.SessionArtifact, summary string, comments []protocol.ReviewComment) string {
	var b strings.Builder
	if targetType == "code_diff" {
		fmt.Fprintf(&b, "[Code Review Feedback — %d comment(s)]\n", len(comments))
	} else if art != nil {
		fmt.Fprintf(&b, "[Artifact Review: %s (`%s`, v%d) — %d comment(s)]\n", art.Title, art.FileName, art.Version, len(comments))
	} else {
		fmt.Fprintf(&b, "[Review Feedback — %d comment(s)]\n", len(comments))
	}
	if strings.TrimSpace(summary) != "" {
		fmt.Fprintf(&b, "%s\n", strings.TrimSpace(summary))
	}
	b.WriteString("\n")
	writeFormattedComments(&b, comments)
	return strings.TrimSpace(b.String())
}

func writeFormattedComments(b *strings.Builder, comments []protocol.ReviewComment) {
	for i, c := range comments {
		var anchor struct {
			Quote     string  `json:"quote"`
			LineStart int     `json:"line_start"`
			LineEnd   int     `json:"line_end"`
			Side      string  `json:"side"`
			Snippet   string  `json:"snippet"`
			X         float64 `json:"x"`
			Y         float64 `json:"y"`
		}
		_ = json.Unmarshal(c.Anchor, &anchor)

		loc := c.FilePath
		switch c.AnchorType {
		case "line_range":
			if anchor.LineStart > 0 {
				if anchor.LineEnd > anchor.LineStart {
					loc = fmt.Sprintf("%s:L%d-L%d", c.FilePath, anchor.LineStart, anchor.LineEnd)
				} else {
					loc = fmt.Sprintf("%s:L%d", c.FilePath, anchor.LineStart)
				}
			}
		case "image_pin":
			loc = fmt.Sprintf("%s @ pin(%.1f%%, %.1f%%)", c.FilePath, anchor.X*100, anchor.Y*100)
		}
		if loc != "" {
			fmt.Fprintf(b, "%d. **%s**: %s\n", i+1, loc, strings.TrimSpace(c.Body))
		} else {
			fmt.Fprintf(b, "%d. %s\n", i+1, strings.TrimSpace(c.Body))
		}
		if strings.TrimSpace(anchor.Quote) != "" {
			fmt.Fprintf(b, "   > %s\n", strings.ReplaceAll(strings.TrimSpace(anchor.Quote), "\n", "\n   > "))
		}
		if strings.TrimSpace(anchor.Snippet) != "" {
			fmt.Fprintf(b, "   ```\n   %s\n   ```\n", strings.TrimSpace(anchor.Snippet))
		}
	}
}
