package web

import (
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"xbot/storage/common"
)

type feedbackStoreProvider interface {
	Feedback() common.MessageFeedbackStore
}

func (wc *WebChannel) feedbackStore() common.MessageFeedbackStore {
	if wc.store == nil {
		return nil
	}
	if p, ok := wc.store.(feedbackStoreProvider); ok {
		return p.Feedback()
	}
	return nil
}

type feedbackRequest struct {
	Channel    string `json:"channel"`
	ChatID     string `json:"chat_id"`
	TurnID     int64  `json:"turn_id"`
	MessageID  string `json:"message_id"`
	Rating     int    `json:"rating"` // +1, -1, or 0 (clear)
	Model      string `json:"model,omitempty"`
	PromptText string `json:"prompt_text,omitempty"`
	ReplyText  string `json:"reply_text,omitempty"`
	Note       string `json:"note,omitempty"`
}

const (
	feedbackMaxTextLen = 64 * 1024
	feedbackMaxNoteLen = 4096
)

func clampFeedbackStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	n := maxLen
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// handleFeedback handles GET /api/feedback and POST /api/feedback.
//   - GET ?channel=web&chat_id=<id>      → {"ratings": {"<message_id>": 1|-1}}
//   - GET ?export=1&limit=200            → {"items": [...]} (for DPO / RL export)
//   - POST {channel, chat_id, message_id, turn_id, rating, model, prompt_text, reply_text, note}
//     → upserts (+1/-1) or deletes (0) and returns {"ok": true, "rating": rating}
func (wc *WebChannel) handleFeedback(w http.ResponseWriter, r *http.Request) {
	fbStore := wc.feedbackStore()
	if fbStore == nil {
		jsonErrorResponse(w, http.StatusNotImplemented, "feedback storage is not available")
		return
	}

	senderID := senderIDFromContext(r.Context())
	userID := userIDFromContext(r.Context())

	switch r.Method {
	case http.MethodGet:
		if r.URL.Query().Get("export") == "1" {
			limit := 200
			if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
				if v, err := strconv.Atoi(raw); err == nil && v > 0 {
					limit = v
				}
			}
			items, err := fbStore.ListMessageFeedback(limit)
			if err != nil {
				jsonErrorResponse(w, http.StatusInternalServerError, "failed to export feedback")
				return
			}
			// Filter to sessions accessible by the caller (multi-user isolation).
			filtered := make([]common.MessageFeedback, 0, len(items))
			for _, it := range items {
				if it.UserID == senderID || wc.canAccessSession(r.Context(), userID, senderID, it.Channel, it.ChatID) {
					filtered = append(filtered, it)
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"items": filtered})
			return
		}

		channelName := strings.TrimSpace(r.URL.Query().Get("channel"))
		if channelName == "" {
			channelName = "web"
		}
		chatID := strings.TrimSpace(r.URL.Query().Get("chat_id"))
		if chatID == "" {
			jsonErrorResponse(w, http.StatusBadRequest, "chat_id is required")
			return
		}
		if !wc.canAccessSession(r.Context(), userID, senderID, channelName, chatID) {
			jsonErrorResponse(w, http.StatusForbidden, "forbidden")
			return
		}
		ratings, err := fbStore.GetChatFeedbackRatings(channelName, chatID, senderID)
		if err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, "failed to load feedback")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ratings": ratings})

	case http.MethodPost:
		var req feedbackRequest
		if err := decodeJSONBody(r, &req, false); err != nil {
			jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
			return
		}
		req.Channel = strings.TrimSpace(req.Channel)
		if req.Channel == "" {
			req.Channel = "web"
		}
		req.ChatID = strings.TrimSpace(req.ChatID)
		req.MessageID = strings.TrimSpace(req.MessageID)
		if req.ChatID == "" || req.MessageID == "" {
			jsonErrorResponse(w, http.StatusBadRequest, "chat_id and message_id are required")
			return
		}
		if req.Rating != -1 && req.Rating != 0 && req.Rating != 1 {
			jsonErrorResponse(w, http.StatusBadRequest, "rating must be -1, 0, or 1")
			return
		}
		if !wc.canAccessSession(r.Context(), userID, senderID, req.Channel, req.ChatID) {
			jsonErrorResponse(w, http.StatusForbidden, "forbidden")
			return
		}
		fb := common.MessageFeedback{
			Channel:    req.Channel,
			ChatID:     req.ChatID,
			TurnID:     req.TurnID,
			MessageID:  req.MessageID,
			UserID:     senderID,
			Rating:     req.Rating,
			Model:      clampFeedbackStr(strings.TrimSpace(req.Model), 256),
			PromptText: clampFeedbackStr(req.PromptText, feedbackMaxTextLen),
			ReplyText:  clampFeedbackStr(req.ReplyText, feedbackMaxTextLen),
			Note:       clampFeedbackStr(req.Note, feedbackMaxNoteLen),
		}
		if err := fbStore.UpsertMessageFeedback(fb); err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, "failed to save feedback")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"rating": req.Rating,
		})

	default:
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}
