package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"xbot/protocol"
	"xbot/storage/common"
)

// web_structured.go — 结构化消息 + 卡片交互后端（sendmessage-structured 设计）。
//
//	POST /api/message   {kind,payload,correlation_id?,reply_to?,idempotency_key?,to?}
//	POST /api/answer    {correlation_id,answers[],cancelled?,idempotency_key?}
//	GET  /api/inbox     ?cursor=&limit=          未回答 ask_user（收件箱）
//	GET  /api/messages  ?kind=&cursor=&limit=    按 kind 过滤
//
// 权限：全部走 resolveAPISession（跨租户/未知会话 404/403，与既有 REST 一致）。
// 写入成功后立即向该会话广播 structured_message，前端按 message_id 去重。

// maxStructuredPayloadBytes 是 payload 的体积上限（设计 §4：256 KiB）。
const maxStructuredPayloadBytes = 256 * 1024

// handleStructuredMessageBody 是 handleMessage 已经解码 body 后的入口 —— 复用
// 同一个 WSClientMessage，避免重复读取 r.Body。
func (wc *WebChannel) handleStructuredMessageBody(w http.ResponseWriter, r *http.Request, request protocol.WSClientMessage) {
	wc.handleStructuredInput(w, r, protocol.StructuredMessageInput{
		Kind:           request.Kind,
		Payload:        request.Payload,
		CorrelationID:  request.CorrelationID,
		ReplyTo:        request.ReplyTo,
		IdempotencyKey: request.IdempotencyKey,
		To:             request.To,
		Text:           firstNonEmpty(request.Text, request.Content),
		Channel:        request.Channel,
		ChatID:         request.ChatID,
		CreatedAt:      request.CreatedAt,
	})
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (wc *WebChannel) handleStructuredInput(w http.ResponseWriter, r *http.Request, input protocol.StructuredMessageInput) {
	kind := strings.TrimSpace(input.Kind)
	if kind == "" {
		kind = protocolStructuredKindText
	}
	if !isStructuredKind(kind) {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid kind")
		return
	}
	input.Kind = kind
	if err := validateStructuredPayload(input); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, err.Error())
		return
	}
	if wc.callbacks.StructuredAppend == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "structured messages unavailable")
		return
	}
	senderID := senderIDFromContext(r.Context())
	sel, ok := wc.resolveAPISession(w, r, senderID, input.Channel, input.ChatID)
	if !ok {
		return
	}
	msg, duplicate, err := wc.callbacks.StructuredAppend(senderID, sel, input)
	if err != nil {
		writeStructuredError(w, err)
		return
	}
	wc.broadcastStructured(sel, msg)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"message_id": msg.MessageID,
		"duplicate":  duplicate,
		"message":    msg,
	})
}

func (wc *WebChannel) handleStructuredAnswer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var input protocol.StructuredAnswerInput
	if err := decodeJSONBody(r, &input, true); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	input.CorrelationID = strings.TrimSpace(input.CorrelationID)
	if input.CorrelationID == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "correlation_id is required")
		return
	}
	if wc.callbacks.StructuredAnswer == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "structured messages unavailable")
		return
	}
	senderID := senderIDFromContext(r.Context())
	sel, ok := wc.resolveAPISession(w, r, senderID, input.Channel, input.ChatID)
	if !ok {
		return
	}
	msg, duplicate, err := wc.callbacks.StructuredAnswer(senderID, sel, input)
	if err != nil {
		writeStructuredError(w, err)
		return
	}
	wc.broadcastStructured(sel, msg)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"message_id": msg.MessageID,
		"duplicate":  duplicate,
		"message":    msg,
	})
}

func (wc *WebChannel) handleInbox(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	senderID := senderIDFromContext(r.Context())
	sel, ok := wc.resolveAPISession(w, r, senderID, r.URL.Query().Get("channel"), r.URL.Query().Get("chat_id"))
	if !ok {
		return
	}
	if wc.callbacks.StructuredInbox == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "structured messages unavailable")
		return
	}
	cursor, _ := strconv.ParseInt(r.URL.Query().Get("cursor"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, hasMore, next, err := wc.callbacks.StructuredInbox(sel, cursor, limit)
	if err != nil {
		writeStructuredError(w, err)
		return
	}
	count := len(items)
	if wc.callbacks.StructuredCount != nil {
		if n, cerr := wc.callbacks.StructuredCount(sel); cerr == nil {
			count = n
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"items":       items,
		"has_more":    hasMore,
		"next_cursor": next,
		"unanswered":  count,
	})
}

// handleInboxResolve 处理用户看板卡片：POST /api/inbox/resolve
//
//	{"message_id": 12, "action": "approve|reject|dismiss", "comment": "...", "idempotency_key": "..."}
//
// 状态机 pending → resolved（CAS），首次处理时服务端把回流消息投给发起 agent；
// 重复提交返回 200 + duplicate=true（不重复回流），已处理但换了幂等键返回 409。
func (wc *WebChannel) handleInboxResolve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var input protocol.StructuredResolveInput
	if err := decodeJSONBody(r, &input, true); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if input.MessageID <= 0 {
		jsonErrorResponse(w, http.StatusBadRequest, "message_id is required")
		return
	}
	if input.Action == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "action is required (approve|reject|dismiss)")
		return
	}
	if wc.callbacks.StructuredResolve == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "structured messages unavailable")
		return
	}
	senderID := senderIDFromContext(r.Context())
	sel, ok := wc.resolveAPISession(w, r, senderID, input.Channel, input.ChatID)
	if !ok {
		return
	}
	result, err := wc.callbacks.StructuredResolve(senderID, sel, input)
	if err != nil {
		writeStructuredError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": result})
}

// maxInboxDeleteIDs 单次删除上限，与 storage 侧 maxStructuredDeleteIDs 对齐。
const maxInboxDeleteIDs = 500

// handleInboxDelete 删除收件箱里的结构化消息（单条 = 传一个 id，一键删除 = 传全部）。
//
// POST /api/inbox/delete
//
//	{"channel":"web","chat_id":"chat_X","ids":[12,13]}
//
// 只删 kind != ” 的结构化行；普通聊天消息无法经此路径删除（storage 侧也有同样的
// 条件兜底），避免把「清收件箱」做成「删聊天记录」。
func (wc *WebChannel) handleInboxDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var input struct {
		Channel string  `json:"channel"`
		ChatID  string  `json:"chat_id"`
		IDs     []int64 `json:"ids"`
	}
	if err := decodeJSONBody(r, &input, true); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(input.IDs) == 0 {
		jsonErrorResponse(w, http.StatusBadRequest, "ids is required")
		return
	}
	if len(input.IDs) > maxInboxDeleteIDs {
		jsonErrorResponse(w, http.StatusBadRequest, "too many ids (max 500)")
		return
	}
	if wc.callbacks.StructuredDelete == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "structured messages unavailable")
		return
	}
	senderID := senderIDFromContext(r.Context())
	sel, ok := wc.resolveAPISession(w, r, senderID, input.Channel, input.ChatID)
	if !ok {
		return
	}
	deleted, err := wc.callbacks.StructuredDelete(sel, input.IDs)
	if err != nil {
		writeStructuredError(w, err)
		return
	}
	if deleted > 0 {
		wc.BroadcastStructuredDeleted(sel.Channel, sel.ChatID, input.IDs)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted})
}

func (wc *WebChannel) handleStructuredMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if kind != "" && !isStructuredKind(kind) {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid kind")
		return
	}
	senderID := senderIDFromContext(r.Context())
	sel, ok := wc.resolveAPISession(w, r, senderID, r.URL.Query().Get("channel"), r.URL.Query().Get("chat_id"))
	if !ok {
		return
	}
	if wc.callbacks.StructuredMessages == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "structured messages unavailable")
		return
	}
	cursor, _ := strconv.ParseInt(r.URL.Query().Get("cursor"), 10, 64)
	afterID, _ := strconv.ParseInt(r.URL.Query().Get("after_id"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, hasMore, next, err := wc.callbacks.StructuredMessages(sel, kind, cursor, afterID, limit)
	if err != nil {
		writeStructuredError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"items":       items,
		"has_more":    hasMore,
		"next_cursor": next,
	})
}

// BroadcastStructured broadcasts a structured message to all connections of the target session.
func (wc *WebChannel) BroadcastStructured(channel, chatID string, msg *protocol.StructuredMessage) {
	if wc == nil || wc.hub == nil || msg == nil {
		return
	}
	wc.broadcastStructured(SessionSelector{Channel: channel, ChatID: chatID}, msg)
}

// BroadcastStructuredDeleted notifies all connections of the target session that
// structured message IDs were removed.
func (wc *WebChannel) BroadcastStructuredDeleted(channel, chatID string, ids []int64) {
	if wc == nil || wc.hub == nil || len(ids) == 0 {
		return
	}
	wc.hub.sendToSession(channel, chatID, protocol.WSMessage{
		Type:                 protocol.MsgTypeStructuredDeleted,
		Channel:              channel,
		ChatID:               chatID,
		StructuredDeletedIDs: ids,
	})
}

// broadcastStructured 把一条结构化消息推给该会话的所有连接。前端按
// message_id 去重（重复事件是 no-op）。
func (wc *WebChannel) broadcastStructured(sel SessionSelector, msg *protocol.StructuredMessage) {
	if msg == nil {
		return
	}
	wc.hub.sendToSession(sel.Channel, sel.ChatID, protocol.WSMessage{
		Type:       protocol.MsgTypeStructuredMessage,
		Channel:    sel.Channel,
		ChatID:     sel.ChatID,
		Structured: msg,
	})
}

const protocolStructuredKindText = "text"

var structuredKinds = map[string]bool{
	"text": true, "ask_user": true, "answer": true, "report": true,
	"decision": true, "command": true, "event": true,
}

func isStructuredKind(kind string) bool { return structuredKinds[kind] }

// validateStructuredPayload 校验 payload 体积与 kind 必需字段。
func validateStructuredPayload(input protocol.StructuredMessageInput) error {
	// 先把 ask_user 的 options 归一化成 [{id,label}]（字符串形态原地转换）。
	// 必须在写入前做：前端 StructuredCards 读 opt.label，而 protocol 侧
	// AskUserQuestion.Options 是 []string，两种形态都会被调用方传进来。
	protocol.NormalizeAskPayload(input.Payload)

	// 顶层 text 与 payload 同受 256 KiB 限制：text 会落库并进入 LLM 上下文，
	// 只限制 payload 会让客户端用 text 绕过体积上限（HTTP 层 1MB body 兜不住语义）。
	if len(input.Text) > maxStructuredPayloadBytes {
		return errors.New("text exceeds 256KB limit")
	}
	if input.Payload != nil {
		raw, err := json.Marshal(input.Payload)
		if err != nil {
			return errors.New("invalid payload")
		}
		if len(raw) > maxStructuredPayloadBytes {
			return errors.New("payload exceeds 256KB limit")
		}
	}
	switch input.Kind {
	case "text":
		if strings.TrimSpace(input.Text) == "" && payloadString(input.Payload, "text") == "" {
			return errors.New("text is required for kind=text")
		}
	case "ask_user":
		if _, ok := input.Payload["questions"]; !ok {
			return errors.New("payload.questions is required for kind=ask_user")
		}
	case "answer":
		// kind=answer 走 /api/message 时必须用 reply_to 定位问题行（与 /api/answer
		// 的 correlation_id 寻址共用同一套 CAS 闭环）。
		if strings.TrimSpace(input.ReplyTo) == "" {
			return errors.New("reply_to is required for kind=answer (or use /api/answer with correlation_id)")
		}
		if _, ok := input.Payload["answers"]; !ok && input.Payload["cancelled"] != true {
			return errors.New("payload.answers is required for kind=answer")
		}
	case "decision":
		// 批复必须闭环到具体目标（reply_to 优先，兼容 payload.target_message_id）。
		if strings.TrimSpace(input.ReplyTo) == "" && payloadString(input.Payload, "target_message_id") == "" {
			return errors.New("reply_to is required for kind=decision")
		}
		verdict := payloadString(input.Payload, "verdict")
		if verdict != "approve" && verdict != "reject" && verdict != "modify" {
			return errors.New("payload.verdict must be approve/reject/modify")
		}
	case "report":
		if _, ok := input.Payload["summary"]; !ok {
			return errors.New("payload.summary is required for kind=report")
		}
	}
	return nil
}

func payloadString(payload map[string]any, key string) string {
	if payload == nil {
		return ""
	}
	if v, ok := payload[key].(string); ok {
		return v
	}
	return ""
}

func writeStructuredError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, common.ErrStructuredNotFound):
		jsonErrorResponse(w, http.StatusNotFound, "not found")
	case errors.Is(err, common.ErrAskUserAnswered):
		jsonErrorResponse(w, http.StatusConflict, "already answered")
	case errors.Is(err, common.ErrAskUserCancelled):
		jsonErrorResponse(w, http.StatusConflict, "cancelled")
	case errors.Is(err, common.ErrDecisionTargetNotDecidable):
		jsonErrorResponse(w, http.StatusConflict, "target is not a decidable report/ask_user")
	case errors.Is(err, common.ErrDecisionSelfApproval):
		jsonErrorResponse(w, http.StatusForbidden, "a department must not approve its own report")
	case strings.Contains(strings.ToLower(err.Error()), "access denied"):
		jsonErrorResponse(w, http.StatusForbidden, "access denied")
	case strings.Contains(strings.ToLower(err.Error()), "invalid"):
		jsonErrorResponse(w, http.StatusBadRequest, err.Error())
	default:
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
	}
}
