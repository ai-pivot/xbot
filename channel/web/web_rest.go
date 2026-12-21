package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"xbot/bus"
	log "xbot/logger"
	"xbot/protocol"
)

func postOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		next(w, r)
	}
}

func (wc *WebChannel) authenticatedPOST(next http.HandlerFunc) http.HandlerFunc {
	return postOnly(wc.authMiddleware(next))
}

func decodeJSONBody(r *http.Request, dst any, allowEmpty bool) error {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		if allowEmpty && errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("request body must contain one JSON value")
	}
	return nil
}

func legacyRequest(r *http.Request, method string, query url.Values, body []byte) *http.Request {
	clone := r.Clone(r.Context())
	clone.Method = method
	requestURL := *r.URL
	requestURL.RawQuery = query.Encode()
	clone.URL = &requestURL
	clone.Body = io.NopCloser(bytes.NewReader(body))
	clone.ContentLength = int64(len(body))
	return clone
}

type sessionBody struct {
	Channel string `json:"channel,omitempty"`
	ChatID  string `json:"chat_id,omitempty"`
}

func (wc *WebChannel) handleMessage(w http.ResponseWriter, r *http.Request) {
	var request protocol.WSClientMessage
	if err := decodeJSONBody(r, &request, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	// 结构化消息（kind/payload）与普通文本共用 POST /api/message：旧客户端
	// 不带 kind/payload，行为完全不变；结构化请求转入独立分支。
	if request.Kind != "" || len(request.Payload) > 0 {
		wc.handleStructuredMessageBody(w, r, request)
		return
	}
	identity := wc.inboundIdentityFromRequest(r)
	if request.ChatID != "" && request.Channel == "" {
		request.Channel = wc.inferAPISessionChannel(identity.SenderID, request.ChatID)
	}
	sel, msgID, ts, turnID, queued, interrupted, err := wc.dispatchUserMessage(r.Context(), identity, request)
	if err != nil {
		writeInboundError(w, err)
		return
	}
	resp := map[string]any{
		"chat_id":    sel.ChatID,
		"channel":    sel.Channel,
		"message_id": msgID,
		"timestamp":  ts.UnixMilli(),
		"queued":     queued,
	}
	// 命令消息（`!cmd` / slash）的**显式**标记 —— 判据与 turn_id 豁免完全同一处
	// （`isCommandMessage`，即 CommandRegistry.Match）。前端据此把 turn-less 的
	// 命令行（输入+输出）按"到达时已知的最大 turn id"插回原位；否则它们会固定
	// 沉底（用户报告 2026-09-21：「所有 !cmd 内容（包括输入和输出）固定挂在会话
	// 底部」）。绝不从「turn_id 缺失」反推命令（CR P1-1 的教训）。
	if wc.isCommandMessage(request.Content) {
		resp["command"] = true
	}
	if interrupted {
		// ⚡ INTERJECT: the message was delivered into the ACTIVE turn as a
		// synthetic user_interrupt tool result (no new turn, no queueing, no
		// user message row). No turn_id is allocated — the frontend renders
		// it inside the live turn (purple interject card on the tool timeline)
		// and shows a transient "⚡ delivered" chip.
		resp["interrupted"] = true
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if queued {
		// QUEUED: the chat was already busy; the message will be handled after
		// the current turn. turn_id IS already allocated (admitToMsgCh calls
		// ss.nextTurnID() at queue-admission time) — return it so the frontend
		// can bind the optimistic user row immediately (no need to wait for
		// turn_started). The turn_id is stable: queued messages are FIFO,
		// no insertion possible.
		if turnID != 0 {
			resp["turn_id"] = turnID
		}
	} else if turnID == 0 && !wc.isCommandMessage(request.Content) {
		// INSERTED (non-queued): the response MUST carry a non-zero turn_id —
		// EXCEPT command messages (e.g. /help, /new, and `!cmd` bang shell
		// commands), which are handled concurrently by the chatWorker and have
		// no user-message turn semantics (their turn_id is legitimately 0; the
		// frontend does not bind a turn for them). A 0 turn_id on a real user
		// message means the queue-admission allocation failed upstream — the
		// frontend binds the optimistic user row from this value and a 0 would
		// break turn order (replies rendering above the user msg). Fail fast.
		//
		// The judgement MUST match the dispatch itself (CommandRegistry.Match via
		// WebCallbacks.MatchesCommand): a "/" prefix heuristic silently excluded
		// `!cmd`, so every bang command died here with "message accepted without
		// a turn_id" and its output never reached the browser.
		log.WithFields(log.Fields{
			"channel": sel.Channel,
			"chat_id": sel.ChatID,
			"msg_id":  msgID,
		}).Error("handleMessage: turn_id is 0 for a user message — refusing to return an unbound user message")
		writeInboundError(w, fmt.Errorf("internal error: message accepted without a turn_id"))
		return
	} else {
		// Non-queued, non-command: turn_id must be non-zero (guaranteed by
		// admitToMsgCh for user messages); commands keep turn_id omitted.
		if turnID != 0 {
			resp["turn_id"] = turnID
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleQueueList returns the pending queue snapshot for a session (the Web
// Staging Tray data source). Items are admitted-but-not-yet-dequeued messages
// (user messages, bg notifications) in strict FIFO order.
func (wc *WebChannel) handleQueueList(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.GetQueueState == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "queue state not available")
		return
	}
	var body sessionBody
	if err := decodeJSONBody(r, &body, true); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	identity := wc.inboundIdentityFromRequest(r)
	if body.ChatID != "" && body.Channel == "" {
		body.Channel = wc.inferAPISessionChannel(identity.SenderID, body.ChatID)
	}
	sel, err := wc.resolveInboundSession(r.Context(), identity, body.Channel, body.ChatID)
	if err != nil {
		writeInboundError(w, err)
		return
	}
	items := wc.callbacks.GetQueueState(sel.Channel, sel.ChatID)
	if items == nil {
		items = []protocol.QueueItemPayload{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"chat_id": sel.ChatID,
		"channel": sel.Channel,
		"items":   items,
	})
}

// handleQueueCancel cancels a queued-but-unstarted message (Staging Tray ✕).
// The message is skipped at dequeue time — no turn runs for it.
func (wc *WebChannel) handleQueueCancel(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.CancelQueued == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "queue cancel not available")
		return
	}
	var body struct {
		Channel string `json:"channel,omitempty"`
		ChatID  string `json:"chat_id,omitempty"`
		MsgID   string `json:"msg_id"`
	}
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.MsgID == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "msg_id is required")
		return
	}
	identity := wc.inboundIdentityFromRequest(r)
	if body.ChatID != "" && body.Channel == "" {
		body.Channel = wc.inferAPISessionChannel(identity.SenderID, body.ChatID)
	}
	sel, err := wc.resolveInboundSession(r.Context(), identity, body.Channel, body.ChatID)
	if err != nil {
		writeInboundError(w, err)
		return
	}
	ok := wc.callbacks.CancelQueued(sel.Channel, sel.ChatID, body.MsgID)
	// "Not queued" (already dequeued/processing) is NOT an error — it means
	// the message was briefly in the queue (admitted while busy=true) but was
	// already dequeued (cancel completed → chatProcessLoop picked it up →
	// ss.busy cleared → message is now being processed). The user's intent
	// (remove from queue) is already satisfied. Return 200 with
	// already_processing=true so the frontend can distinguish (optional).
	writeJSON(w, http.StatusOK, map[string]any{
		"chat_id":            sel.ChatID,
		"channel":            sel.Channel,
		"cancelled":          ok,
		"already_processing": !ok,
	})
}

// handleQueueReorder reorders the pending queue (Staging Tray drag-and-drop).
// msg_ids is the full desired order of the messages the client renders; ids
// that are no longer queued (already dequeued) are ignored server-side.
func (wc *WebChannel) handleQueueReorder(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.ReorderQueued == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "queue reorder not available")
		return
	}
	var body struct {
		Channel string   `json:"channel,omitempty"`
		ChatID  string   `json:"chat_id,omitempty"`
		MsgIDs  []string `json:"msg_ids"`
	}
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(body.MsgIDs) == 0 {
		jsonErrorResponse(w, http.StatusBadRequest, "msg_ids is required")
		return
	}
	identity := wc.inboundIdentityFromRequest(r)
	if body.ChatID != "" && body.Channel == "" {
		body.Channel = wc.inferAPISessionChannel(identity.SenderID, body.ChatID)
	}
	sel, err := wc.resolveInboundSession(r.Context(), identity, body.Channel, body.ChatID)
	if err != nil {
		writeInboundError(w, err)
		return
	}
	ok := wc.callbacks.ReorderQueued(sel.Channel, sel.ChatID, body.MsgIDs)
	// A no-op reorder (order unchanged / nothing queued) is NOT an error — the
	// drag either landed where it started or the messages were dequeued while
	// the user dragged. Return the authoritative snapshot either way.
	items := []protocol.QueueItemPayload{}
	if wc.callbacks.GetQueueState != nil {
		if got := wc.callbacks.GetQueueState(sel.Channel, sel.ChatID); got != nil {
			items = got
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"chat_id":   sel.ChatID,
		"channel":   sel.Channel,
		"reordered": ok,
		"items":     items,
	})
}

// isSlashCommand reports whether a message content is a slash command (e.g.
// /help, /new). Command messages are handled by the chatWorker's command
// branch — they have no user-message turn semantics, so their turn_id may
// legitimately be 0 and is omitted from the API response.
func isSlashCommand(content string) bool {
	return strings.HasPrefix(strings.TrimSpace(content), "/")
}

// isCommandMessage reports whether content is dispatched as an agent command —
// slash commands (/new, /help, …) AND the `!cmd` bang shell command.
//
// It prefers the command registry (WebCallbacks.MatchesCommand, injected from
// serverapp) so the REST layer's turn_id judgement can never drift from the
// actual dispatch: both call the same `CommandRegistry.Match`. When no registry
// is wired (unit tests, embedded use) it degrades to the historical
// slash-prefix heuristic.
func (wc *WebChannel) isCommandMessage(content string) bool {
	if wc.callbacks.MatchesCommand != nil {
		return wc.callbacks.MatchesCommand(content)
	}
	// 降级（无 registry：单测 / 嵌入式）：必须与分发口径**一致地覆盖 bang** ——
	// 只认 `/` 会让 `!cmd` 落到 handleMessage 的 fail-fast
	// （"message accepted without a turn_id"），与本次修复目标自相矛盾
	// （CR 2026-09-21 指出）。
	return isSlashCommand(content) || strings.HasPrefix(strings.TrimSpace(content), "!")
}

// cancelWaitTimeout bounds how long POST /api/cancel blocks waiting for the
// cancelled turn to actually stop.
//
// ⛔ 语义（用户 2026-10-22 硬要求）：「cancel 只要 api 返回了一定必须已经取消成功，
// 它是阻塞的」。旧实现只把信号塞进 chatCancelCh 就 200 返回，而 turn 还在跑当前工具
// —— 客户端看到"已取消"却没停（实测要等 ~10s）。现在的契约：
//   - 有活跃轮次 ⇒ 阻塞到该轮收尾（ActiveRunDone 关闭）再返回 200，响应带 waited_ms；
//   - 5s 仍未收尾 ⇒ **504 + cancel_timeout**，绝不谎报成功；
//   - 无活跃轮次 ⇒ 立即 200（cancelled 无操作，保持原行为）。
const cancelWaitTimeout = 5 * time.Second

// cancelWaitDuration returns the effective blocking bound for POST /api/cancel.
func (wc *WebChannel) cancelWaitDuration() time.Duration {
	if wc.cancelWait > 0 {
		return wc.cancelWait
	}
	return cancelWaitTimeout
}

func (wc *WebChannel) handleCancel(w http.ResponseWriter, r *http.Request) {
	// Cancel blocks until the active run finishes; clear the server's default
	// WriteTimeout so a slow tool teardown doesn't prematurely cut the HTTP response.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

	var request sessionBody
	if err := decodeJSONBody(r, &request, true); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	identity := wc.inboundIdentityFromRequest(r)
	if request.ChatID != "" && request.Channel == "" {
		request.Channel = wc.inferAPISessionChannel(identity.SenderID, request.ChatID)
	}
	started := time.Now()
	sel, err := wc.resolveInboundSession(r.Context(), identity, request.Channel, request.ChatID)
	if err != nil {
		writeInboundError(w, err)
		return
	}
	// Snapshot the run-done channel BEFORE dispatching the cancel: it must belong
	// to the turn we are cancelling, not to a later turn that could start in the
	// window between dispatch and wait.
	var runDone <-chan struct{}
	activeRun := false
	if wc.callbacks.ActiveRunDone != nil {
		runDone, activeRun = wc.callbacks.ActiveRunDone(sel.Channel, sel.ChatID)
	}
	if err := wc.dispatchCancelResolved(r.Context(), identity, sel); err != nil {
		writeInboundError(w, err)
		return
	}
	waitBound := wc.cancelWaitDuration()
	if activeRun && runDone != nil {
		select {
		case <-runDone:
		case <-r.Context().Done():
			// The caller went away (tab closed / request aborted). The cancel is
			// already dispatched — nothing to report back to.
			return
		case <-time.After(waitBound):
			// Explicit failure, never a fake success. Envelope-shaped like every
			// other API error (ok=false + error.code), with the timing carried in
			// data so the caller can see how long we actually waited.
			writeAPIResponse(w, http.StatusGatewayTimeout, apiResponse{
				OK: false,
				Data: map[string]any{
					"chat_id":    sel.ChatID,
					"channel":    sel.Channel,
					"cancelled":  false,
					"timeout_ms": waitBound.Milliseconds(),
					"waited_ms":  time.Since(started).Milliseconds(),
				},
				Error: &apiError{
					Code:    "cancel_timeout",
					Message: fmt.Sprintf("turn still running %dms after /cancel — cancellation NOT confirmed", waitBound.Milliseconds()),
				},
			})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"chat_id":   sel.ChatID,
		"channel":   sel.Channel,
		"cancelled": true,
		"waited_ms": time.Since(started).Milliseconds(),
	})
}

func writeInboundError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errEmptyMessage):
		jsonErrorResponse(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, errInboundUnavailable), errors.Is(err, bus.ErrInboundQueueFull):
		jsonErrorResponse(w, http.StatusServiceUnavailable, err.Error())
	case strings.Contains(err.Error(), "access denied"):
		jsonErrorResponse(w, http.StatusForbidden, err.Error())
	default:
		jsonErrorResponse(w, http.StatusBadRequest, err.Error())
	}
}

func (wc *WebChannel) handleRPC(w http.ResponseWriter, r *http.Request) {
	// Per-method latency observability (see web_rpc_stats.go): 这里是 /api/rpc
	// 唯一下发点，打点放在最外层 defer，保证成功、报错、提前返回的调用都被计入。
	started := time.Now()
	var rpcMethod string
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	defer func() {
		wc.rpcObs.stats.Observe(rpcMethod, time.Since(started), rec.status)
		wc.maybeReportRPCStats()
	}()
	w = rec

	if wc.callbacks.RPCHandler == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "RPC service unavailable")
		return
	}
	var request struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params,omitempty"`
	}
	if err := decodeJSONBody(r, &request, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if request.Method == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "method is required")
		return
	}
	if previewFromRequest(r) != nil && previewRPCBlocked(request.Method) {
		jsonErrorResponse(w, 403, "preview cannot manage administrator credentials")
		return
	}
	rpcMethod = request.Method
	identity := wc.rpcIdentityFromRequest(r)
	if status, err := wc.authorizeRESTRPC(r, identity, request.Method, request.Params); err != nil {
		jsonErrorResponse(w, status, err.Error())
		return
	}
	if len(request.Params) == 0 || string(request.Params) == "null" {
		request.Params = json.RawMessage(`{}`)
	}
	result, err := wc.callbacks.RPCHandler(request.Method, request.Params, identity)
	if err != nil {
		jsonErrorResponse(w, restRPCErrorStatus(err), err.Error())
		return
	}
	if len(result) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (wc *WebChannel) rpcIdentityFromRequest(r *http.Request) RPCIdentity {
	identity := wc.inboundIdentityFromRequest(r)
	return RPCIdentity{
		SenderID: identity.SenderID,
	}
}

func (wc *WebChannel) authorizeRESTRPC(r *http.Request, identity RPCIdentity, method string, params json.RawMessage) (int, error) {
	// Multi-user removal: every web login IS the operator (password auth is
	// the trust boundary) — all REST RPC methods are authorized.
	return 0, nil
}
func restRPCErrorStatus(err error) int {
	message := strings.ToLower(err.Error())
	for _, marker := range []string{"access denied", "admin only", "requires admin", "not your"} {
		if strings.Contains(message, marker) {
			return http.StatusForbidden
		}
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) {
		return http.StatusBadRequest
	}
	for _, marker := range []string{"unknown rpc method", "invalid ", " is required", " requires "} {
		if strings.Contains(message, marker) {
			return http.StatusBadRequest
		}
	}
	return http.StatusInternalServerError
}

func (wc *WebChannel) handleSearchPOST(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query string `json:"query"`
		Limit int    `json:"limit,omitempty"`
	}
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	query := url.Values{"q": []string{body.Query}}
	if body.Limit > 0 {
		query.Set("limit", strconv.Itoa(body.Limit))
	}
	wc.handleSearch(w, legacyRequest(r, http.MethodGet, query, nil))
}

func (wc *WebChannel) handleFsListPOST(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path       string `json:"path,omitempty"`
		ShowHidden bool   `json:"show_hidden,omitempty"`
	}
	if err := decodeJSONBody(r, &body, true); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	query := url.Values{"path": []string{body.Path}}
	if body.ShowHidden {
		query.Set("showHidden", "true")
	}
	wc.handleFsList(w, legacyRequest(r, http.MethodGet, query, nil))
}

func (wc *WebChannel) handleFsReadPOST(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
		Raw  bool   `json:"raw,omitempty"`
	}
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	query := url.Values{"path": []string{body.Path}}
	legacy := legacyRequest(r, http.MethodGet, query, nil)
	if body.Raw {
		wc.handleFsRaw(w, legacy)
		return
	}
	wc.handleFsRead(w, legacy)
}

func (wc *WebChannel) handleFsSearchPOST(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query      string `json:"query"`
		Path       string `json:"path,omitempty"`
		Limit      int    `json:"limit,omitempty"`
		ShowHidden bool   `json:"show_hidden,omitempty"`
	}
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	query := url.Values{"q": []string{body.Query}, "path": []string{body.Path}}
	if body.Limit > 0 {
		query.Set("limit", strconv.Itoa(body.Limit))
	}
	if body.ShowHidden {
		query.Set("showHidden", "true")
	}
	wc.handleFsSearch(w, legacyRequest(r, http.MethodGet, query, nil))
}

func (wc *WebChannel) handleSettingsPOST(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.RPCHandler == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "settings service unavailable")
		return
	}
	var body updateSettingsRequest
	if err := decodeJSONBody(r, &body, true); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	identity := wc.rpcIdentityFromRequest(r)
	if len(body.Settings) == 0 {
		params, _ := json.Marshal(map[string]string{"namespace": "web"})
		result, err := wc.callbacks.RPCHandler("get_settings", params, identity)
		if err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"settings": result})
		return
	}
	for key, value := range body.Settings {
		params, _ := json.Marshal(map[string]string{
			"namespace": "web",
			"key":       key,
			"value":     fmt.Sprint(value),
		})
		if _, err := wc.callbacks.RPCHandler("set_setting", params, identity); err != nil {
			jsonErrorResponse(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (wc *WebChannel) handleLLMConfigPOST(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	var request struct {
		Action     string `json:"action,omitempty"`
		Provider   string `json:"provider,omitempty"`
		SubID      string `json:"sub_id,omitempty"`
		Model      string `json:"model,omitempty"`
		MaxContext *int   `json:"max_context,omitempty"`
	}
	if len(bytes.TrimSpace(body)) > 0 && json.Unmarshal(body, &request) != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	senderID := senderIDFromContext(r.Context())
	action := request.Action
	if action == "" && request.Provider == "" && request.Model != "" {
		action = "set_model"
	}
	if action == "" && request.MaxContext != nil {
		action = "set_max_context"
	}
	switch action {
	case "set_model", "model":
		if wc.callbacks.LLMSet == nil {
			jsonErrorResponse(w, http.StatusServiceUnavailable, "not configured")
			return
		}
		if request.Model == "" {
			jsonErrorResponse(w, http.StatusBadRequest, "model is required")
			return
		}
		if err := wc.callbacks.LLMSet(senderID, request.SubID, request.Model); err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{})
		return
	case "get_max_context":
		maxContext := 0
		if wc.callbacks.LLMGetMaxContext != nil {
			maxContext = wc.callbacks.LLMGetMaxContext(senderID, request.SubID, request.Model)
		}
		writeJSON(w, http.StatusOK, map[string]any{"max_context": maxContext})
		return
	case "set_max_context":
		if wc.callbacks.LLMSetMaxContext == nil {
			jsonErrorResponse(w, http.StatusServiceUnavailable, "not configured")
			return
		}
		if request.MaxContext == nil || *request.MaxContext < 0 {
			jsonErrorResponse(w, http.StatusBadRequest, "max_context must be >= 0")
			return
		}
		if err := wc.callbacks.LLMSetMaxContext(senderID, request.SubID, request.Model, *request.MaxContext); err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{})
		return
	}
	method := http.MethodGet
	if request.Action == "delete" {
		method = http.MethodDelete
	} else if len(bytes.TrimSpace(body)) > 0 && request.Action != "get" {
		method = http.MethodPost
	}
	wc.handleLLMConfig(w, legacyRequest(r, method, nil, body))
}

func (wc *WebChannel) handleChatsListPOST(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Channel string `json:"channel,omitempty"`
	}
	if err := decodeJSONBody(r, &body, true); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	query := make(url.Values)
	if body.Channel != "" {
		query.Set("channel", body.Channel)
	}
	wc.handleChats(w, legacyRequest(r, http.MethodGet, query, nil))
}

func (wc *WebChannel) handleChatsCreatePOST(w http.ResponseWriter, r *http.Request) {
	wc.handleChats(w, r)
}

// handleChatsForkPOST forks an existing session into a NEW session: creates a
// new chat, copies the source session's active message history + iteration
// history, and returns the new chatID. The new session continues independently.
func (wc *WebChannel) handleChatsForkPOST(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body ChatForkRequest
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.SourceChatID == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "source_chat_id is required")
		return
	}
	if body.SourceChannel == "" {
		body.SourceChannel = "web"
	}
	if wc.callbacks.ChatForkWithOptions != nil {
		resp, err := wc.callbacks.ChatForkWithOptions(senderID, body)
		if err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if wc.callbacks.ChatFork == nil {
		jsonErrorResponse(w, http.StatusInternalServerError, "fork not available")
		return
	}
	newChatID, err := wc.callbacks.ChatFork(senderID, body.SourceChannel, body.SourceChatID, body.Label)
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ChatForkResponse{ChatID: newChatID, Channel: "web", Mode: body.Mode})
}

func (wc *WebChannel) handleChatsPromotePOST(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Channel string `json:"channel,omitempty"`
		ChatID  string `json:"chat_id"`
		Label   string `json:"label,omitempty"`
	}
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	sel, ok := wc.resolveAPISession(w, r, senderID, body.Channel, body.ChatID)
	if !ok {
		return
	}
	if wc.callbacks.ChatPromote == nil {
		jsonErrorResponse(w, http.StatusInternalServerError, "promote not available")
		return
	}
	if err := wc.callbacks.ChatPromote(senderID, sel.Channel, sel.ChatID, body.Label); err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": sel.Channel, "chat_id": sel.ChatID})
}

func (wc *WebChannel) handleChatsLineagePOST(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body sessionBody
	if err := decodeJSONBody(r, &body, true); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	sel, ok := wc.resolveAPISession(w, r, senderID, body.Channel, body.ChatID)
	if !ok {
		return
	}
	if wc.callbacks.ChatLineage == nil {
		writeJSON(w, http.StatusOK, ChatLineageResponse{Nodes: []LineageNode{}})
		return
	}
	resp, err := wc.callbacks.ChatLineage(senderID, sel)
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	if resp.Nodes == nil {
		resp.Nodes = []LineageNode{}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (wc *WebChannel) handleChatsSwitchBranchPOST(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Channel        string `json:"channel,omitempty"`
		ChatID         string `json:"chat_id,omitempty"`
		TargetTenantID int64  `json:"target_tenant_id"`
	}
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.TargetTenantID <= 0 {
		jsonErrorResponse(w, http.StatusBadRequest, "target_tenant_id is required")
		return
	}
	sel, ok := wc.resolveAPISession(w, r, senderID, body.Channel, body.ChatID)
	if !ok {
		return
	}
	if wc.callbacks.ChatSwitchBranch == nil {
		jsonErrorResponse(w, http.StatusInternalServerError, "switch branch not available")
		return
	}
	if err := wc.callbacks.ChatSwitchBranch(senderID, sel, body.TargetTenantID); err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": sel.Channel, "chat_id": sel.ChatID})
}

func (wc *WebChannel) handleChatsRenameBranchPOST(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Channel        string `json:"channel,omitempty"`
		ChatID         string `json:"chat_id,omitempty"`
		TargetTenantID int64  `json:"target_tenant_id"`
		Label          string `json:"label"`
	}
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.TargetTenantID <= 0 {
		jsonErrorResponse(w, http.StatusBadRequest, "target_tenant_id is required")
		return
	}
	sel, ok := wc.resolveAPISession(w, r, senderID, body.Channel, body.ChatID)
	if !ok {
		return
	}
	if wc.callbacks.ChatRenameBranch == nil {
		jsonErrorResponse(w, http.StatusInternalServerError, "rename branch not available")
		return
	}
	if err := wc.callbacks.ChatRenameBranch(senderID, sel, body.TargetTenantID, body.Label); err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "target_tenant_id": body.TargetTenantID, "label": strings.TrimSpace(body.Label)})
}

func (wc *WebChannel) handleChatsDeleteBranchPOST(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Channel        string `json:"channel,omitempty"`
		ChatID         string `json:"chat_id,omitempty"`
		TargetTenantID int64  `json:"target_tenant_id"`
	}
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.TargetTenantID <= 0 {
		jsonErrorResponse(w, http.StatusBadRequest, "target_tenant_id is required")
		return
	}
	sel, ok := wc.resolveAPISession(w, r, senderID, body.Channel, body.ChatID)
	if !ok {
		return
	}
	if wc.callbacks.ChatDeleteBranch == nil {
		jsonErrorResponse(w, http.StatusInternalServerError, "delete branch not available")
		return
	}
	if err := wc.callbacks.ChatDeleteBranch(senderID, sel, body.TargetTenantID); err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "target_tenant_id": body.TargetTenantID})
}

func (wc *WebChannel) handleChatsPromoteBranchPOST(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Channel        string `json:"channel,omitempty"`
		ChatID         string `json:"chat_id,omitempty"`
		TargetTenantID int64  `json:"target_tenant_id"`
		Label          string `json:"label,omitempty"`
	}
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.TargetTenantID <= 0 {
		jsonErrorResponse(w, http.StatusBadRequest, "target_tenant_id is required")
		return
	}
	sel, ok := wc.resolveAPISession(w, r, senderID, body.Channel, body.ChatID)
	if !ok {
		return
	}
	if wc.callbacks.ChatPromoteBranch == nil {
		jsonErrorResponse(w, http.StatusInternalServerError, "promote branch not available")
		return
	}
	resp, err := wc.callbacks.ChatPromoteBranch(senderID, sel, body.TargetTenantID, body.Label)
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                   true,
		"chat_id":              resp.ChatID,
		"channel":              resp.Channel,
		"mode":                 resp.Mode,
		"fork_upto_history_id": resp.ForkUpToHistoryID,
		"fork_turn_id":         resp.ForkTurnID,
		"lineage_root_id":      resp.LineageRootID,
		"parent_channel":       resp.ParentChannel,
		"parent_chat_id":       resp.ParentChatID,
	})
}

func (wc *WebChannel) handleChatsReorderPOST(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Channel string         `json:"channel,omitempty"`
		Orders  map[string]int `json:"orders"`
	}
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(body.Orders) == 0 {
		jsonErrorResponse(w, http.StatusBadRequest, "orders is required")
		return
	}
	for chatID, order := range body.Orders {
		if order < 0 {
			jsonErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid sort_order %d for %s", order, chatID))
			return
		}
	}
	channel := body.Channel
	if channel == "" {
		channel = "web"
	}
	if wc.callbacks.ChatReorder == nil {
		jsonErrorResponse(w, http.StatusInternalServerError, "reorder not available")
		return
	}
	if err := wc.callbacks.ChatReorder(senderID, channel, body.Orders); err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (wc *WebChannel) handleChatSwitchPOST(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	var request struct {
		Channel string `json:"channel,omitempty"`
	}
	if len(bytes.TrimSpace(body)) > 0 && json.Unmarshal(body, &request) != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	query := make(url.Values)
	if request.Channel != "" {
		query.Set("channel", request.Channel)
	}
	wc.handleChatSwitch(w, legacyRequest(r, http.MethodPost, query, body))
}

func (wc *WebChannel) handleChatDeletePOST(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Channel string `json:"channel,omitempty"`
	}
	if err := decodeJSONBody(r, &body, true); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	query := make(url.Values)
	if body.Channel != "" {
		query.Set("channel", body.Channel)
	}
	wc.handleChatDelete(w, legacyRequest(r, http.MethodDelete, query, nil))
}

func (wc *WebChannel) handleSessionTreePOST(w http.ResponseWriter, r *http.Request) {
	// Read optional pagination params from the POST body and forward them as
	// query params to the legacy GET handler. Absent limit → full list (limit=-1),
	// preserving backward compatibility for callers that don't paginate.
	var req struct {
		Offset int `json:"offset,omitempty"`
		Limit  int `json:"limit,omitempty"`
	}
	body, _ := io.ReadAll(r.Body)
	if len(bytes.TrimSpace(body)) > 0 {
		_ = json.Unmarshal(body, &req)
	}
	query := url.Values{}
	if req.Offset > 0 {
		query.Set("offset", strconv.Itoa(req.Offset))
	}
	if req.Limit != 0 {
		query.Set("limit", strconv.Itoa(req.Limit))
	}
	wc.handleSessionTree(w, legacyRequest(r, http.MethodGet, query, nil))
}

func (wc *WebChannel) handleRunnersListPOST(w http.ResponseWriter, r *http.Request) {
}

func (wc *WebChannel) handleRunnersCreatePOST(w http.ResponseWriter, r *http.Request) {
}

func (wc *WebChannel) handleChannelsPOST(w http.ResponseWriter, r *http.Request) {
	wc.handleChannels(w, legacyRequest(r, http.MethodGet, nil, nil))
}

func (wc *WebChannel) handleSessionStatus(w http.ResponseWriter, r *http.Request) {
	var body sessionBody
	if err := decodeJSONBody(r, &body, true); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	senderID := senderIDFromContext(r.Context())
	sel, ok := wc.resolveAPISession(w, r, senderID, body.Channel, body.ChatID)
	if !ok {
		return
	}
	tokenUsage, err := wc.sessionTokenUsage(wc.rpcIdentityFromRequest(r), sel)
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Status endpoint is lightweight: only token_usage + cwd.
	// Cron tasks and background tasks have their own WS RPCs
	// (list_cron_jobs, list_bg_tasks) to avoid bundling large payloads
	// (e.g. completed bg task output ~1MB) into a frequently-polled endpoint.
	cwd := ""
	if wc.callbacks.GetCWD != nil {
		cwd, err = wc.callbacks.GetCWD(senderID, sel)
		if err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	todos := []protocol.TodoItem{}
	if wc.callbacks.GetTodos != nil {
		todos, err = wc.callbacks.GetTodos(senderID, sel)
		if err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"token_usage": tokenUsage,
		"cwd":         cwd,
		"todos":       todos,
	})
}

// handleCronRemovePOST deletes a scheduled task owned by the session (Tasks
// panel ✕). Session scoped: the callback refuses jobs whose channel/chatID do
// not match, so a stale panel can never delete another session's schedule.
func (wc *WebChannel) handleCronRemovePOST(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.CronRemove == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "cron remove not available")
		return
	}
	var body struct {
		Channel string `json:"channel,omitempty"`
		ChatID  string `json:"chat_id,omitempty"`
		JobID   string `json:"job_id"`
	}
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.JobID == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "job_id is required")
		return
	}
	identity := wc.inboundIdentityFromRequest(r)
	if body.ChatID != "" && body.Channel == "" {
		body.Channel = wc.inferAPISessionChannel(identity.SenderID, body.ChatID)
	}
	sel, err := wc.resolveInboundSession(r.Context(), identity, body.Channel, body.ChatID)
	if err != nil {
		writeInboundError(w, err)
		return
	}
	removed, err := wc.callbacks.CronRemove(sel.Channel, sel.ChatID, body.JobID)
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Not-owned / already-gone is NOT an error: the panel's intent (the job is
	// gone from this session) is satisfied, and the response must not leak
	// whether the id exists in another session.
	writeJSON(w, http.StatusOK, map[string]any{
		"chat_id": sel.ChatID,
		"channel": sel.Channel,
		"removed": removed,
	})
}

// handleCronListPOST returns cron jobs for the session's canonical user.
func (wc *WebChannel) handleCronListPOST(w http.ResponseWriter, r *http.Request) {
	var body sessionBody
	if err := decodeJSONBody(r, &body, true); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	senderID := senderIDFromContext(r.Context())
	sel, ok := wc.resolveAPISession(w, r, senderID, body.Channel, body.ChatID)
	if !ok {
		return
	}
	tasks := any([]any{})
	if wc.callbacks.CronTasks != nil {
		var err error
		tasks, err = wc.callbacks.CronTasks(senderID, sel)
		if err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks})
}

// BackgroundTasksQuery controls paginated /api/tasks/list queries.
type BackgroundTasksQuery struct {
	Channel       string `json:"channel,omitempty"`
	ChatID        string `json:"chat_id,omitempty"`
	Kind          string `json:"kind,omitempty"`
	Status        string `json:"status,omitempty"` // "all" | "running" | "history"
	Limit         int    `json:"limit,omitempty"`
	Cursor        string `json:"cursor,omitempty"`
	IncludeOutput bool   `json:"include_output,omitempty"`
}

// WebBgTaskItem is one serialized task row for /api/tasks/list.
type WebBgTaskItem struct {
	ID            string `json:"id"`
	Kind          string `json:"kind,omitempty"`
	Command       string `json:"command"`
	Status        string `json:"status"`
	StartedAt     string `json:"started_at"`
	FinishedAt    string `json:"finished_at,omitempty"`
	OutputPreview string `json:"output_preview,omitempty"`
	Output        string `json:"output,omitempty"`
	ExitCode      int    `json:"exit_code"`
	Error         string `json:"error,omitempty"`
	LogBytes      int64  `json:"log_bytes,omitempty"`
}

// BackgroundTasksPageResult carries running + paginated history tasks.
type BackgroundTasksPageResult struct {
	RunningTasks []WebBgTaskItem `json:"running_tasks"`
	HistoryTasks []WebBgTaskItem `json:"history_tasks"`
	TotalHistory int             `json:"total_history"`
	HasMore      bool            `json:"has_more"`
	NextCursor   string          `json:"next_cursor,omitempty"`
}

// BackgroundTaskLogResult carries sliced task output for /api/tasks/log.
type BackgroundTaskLogResult struct {
	TaskID        string `json:"task_id"`
	Command       string `json:"command"`
	Status        string `json:"status"`
	ExitCode      int    `json:"exit_code"`
	Error         string `json:"error,omitempty"`
	Content       string `json:"content"`
	StartOffset   int64  `json:"start_offset"`
	EndOffset     int64  `json:"end_offset"`
	TotalBytes    int64  `json:"total_bytes"`
	HasMoreBefore bool   `json:"has_more_before"`
}

// handleTasksListPOST returns background shell tasks for the session (supports cursor pagination).
func (wc *WebChannel) handleTasksListPOST(w http.ResponseWriter, r *http.Request) {
	var body BackgroundTasksQuery
	if err := decodeJSONBody(r, &body, true); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	senderID := senderIDFromContext(r.Context())
	sel, ok := wc.resolveAPISession(w, r, senderID, body.Channel, body.ChatID)
	if !ok {
		return
	}
	if wc.callbacks.BackgroundTasksPage != nil {
		page, err := wc.callbacks.BackgroundTasksPage(senderID, sel, body)
		if err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		if page.RunningTasks == nil {
			page.RunningTasks = []WebBgTaskItem{}
		}
		if page.HistoryTasks == nil {
			page.HistoryTasks = []WebBgTaskItem{}
		}
		combined := make([]WebBgTaskItem, 0, len(page.RunningTasks)+len(page.HistoryTasks))
		combined = append(combined, page.RunningTasks...)
		combined = append(combined, page.HistoryTasks...)
		writeJSON(w, http.StatusOK, map[string]any{
			"background_tasks": combined,
			"running_tasks":    page.RunningTasks,
			"history_tasks":    page.HistoryTasks,
			"total_history":    page.TotalHistory,
			"has_more":         page.HasMore,
			"next_cursor":      page.NextCursor,
		})
		return
	}
	backgroundTasks := any([]any{})
	if wc.callbacks.BackgroundTasks != nil {
		var err error
		backgroundTasks, err = wc.callbacks.BackgroundTasks(senderID, sel)
		if err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"background_tasks": backgroundTasks})
}

// handleTaskLogGET serves byte-range/tail slices of a background task log.
func (wc *WebChannel) handleTaskLogGET(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if wc.callbacks.BackgroundTaskLog == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "task logs unavailable")
		return
	}
	q := r.URL.Query()
	taskID := strings.TrimSpace(q.Get("task_id"))
	if taskID == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "task_id is required")
		return
	}
	senderID := senderIDFromContext(r.Context())
	sel, ok := wc.resolveAPISession(w, r, senderID, strings.TrimSpace(q.Get("channel")), strings.TrimSpace(q.Get("chat_id")))
	if !ok {
		return
	}
	tail := 131072
	if rawTail := strings.TrimSpace(q.Get("tail")); rawTail != "" {
		if n, err := strconv.Atoi(rawTail); err == nil && n > 0 {
			if n > 1024*1024 {
				n = 1024 * 1024
			}
			tail = n
		}
	}
	beforeOffset := int64(-1)
	if rawBefore := strings.TrimSpace(q.Get("before_offset")); rawBefore != "" {
		if n, err := strconv.ParseInt(rawBefore, 10, 64); err == nil && n >= 0 {
			beforeOffset = n
		}
	}
	res, err := wc.callbacks.BackgroundTaskLog(senderID, sel, taskID, tail, beforeOffset)
	if err != nil {
		jsonErrorResponse(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (wc *WebChannel) sessionTokenUsage(identity RPCIdentity, sel SessionSelector) (map[string]any, error) {
	var usage protocol.ContextUsage
	if wc.callbacks.RPCHandler != nil {
		params, _ := json.Marshal(map[string]string{"channel": sel.Channel, "chat_id": sel.ChatID})
		result, err := wc.callbacks.RPCHandler("get_context_usage", params, identity)
		if err != nil {
			return nil, err
		}
		if len(result) > 0 {
			if err := json.Unmarshal(result, &usage); err != nil {
				return nil, err
			}
		}
	}
	source := "none"
	if usage.Available {
		source = "api"
	}
	legacyUsagePercent := 0.0
	if usage.UsagePercent != nil {
		legacyUsagePercent = *usage.UsagePercent
	}
	return map[string]any{
		"available":          usage.Available,
		"prompt_tokens":      usage.PromptTokens,
		"completion_tokens":  usage.CompletionTokens,
		"max_context_tokens": usage.MaxContextTokens,
		"usage_percent":      usage.UsagePercent,
		"breakdown":          usage.Breakdown,
		"updated_at":         usage.UpdatedAt,
		"model":              usage.Model,
		"subscription_id":    usage.SubscriptionID,
		"subscription_name":  usage.SubscriptionName,
		// Legacy REST aliases retained for existing API consumers.
		"max_tokens": usage.MaxContextTokens,
		"usage_pct":  legacyUsagePercent,
		"source":     source,
	}, nil
}

func (wc *WebChannel) handleSessionsListPOST(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var req SessionsListRequest
	if err := decodeJSONBody(r, &req, true); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if wc.callbacks.SessionsCatalogList == nil {
		writeJSON(w, http.StatusOK, SessionsListResponse{Sessions: []SessionTreeNode{}})
		return
	}
	res, err := wc.callbacks.SessionsCatalogList(senderID, wc.GetCurrentSession(senderID), req)
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	if res.Sessions == nil {
		res.Sessions = []SessionTreeNode{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (wc *WebChannel) handleSessionsSearchPOST(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var req SessionsSearchRequest
	if err := decodeJSONBody(r, &req, true); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if wc.callbacks.SessionsCatalogSearch == nil {
		writeJSON(w, http.StatusOK, SessionsSearchResponse{Hits: []SessionSearchHit{}})
		return
	}
	res, err := wc.callbacks.SessionsCatalogSearch(r.Context(), senderID, req)
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	if res.Hits == nil {
		res.Hits = []SessionSearchHit{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (wc *WebChannel) handleSessionPeekPOST(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var req SessionPeekRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.TrimSpace(req.ChatID) == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "chat_id is required")
		return
	}
	if req.Channel == "" {
		req.Channel = wc.inferAPISessionChannel(senderID, req.ChatID)
		if req.Channel == "" {
			req.Channel = "web"
		}
	}
	if !wc.canAccessSession(r.Context(), userIDFromContext(r.Context()), senderID, req.Channel, req.ChatID) {
		jsonErrorResponse(w, http.StatusForbidden, "not your chat")
		return
	}
	if wc.callbacks.SessionCatalogPeek == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "session peek not available")
		return
	}
	res, err := wc.callbacks.SessionCatalogPeek(r.Context(), senderID, req)
	if err != nil {
		jsonErrorResponse(w, http.StatusNotFound, err.Error())
		return
	}
	if res.Messages == nil {
		res.Messages = []SessionPeekMessage{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (wc *WebChannel) handleChatPinPOST(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	chatID := strings.TrimSpace(r.PathValue("chatID"))
	if chatID == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "chat_id is required")
		return
	}
	var body struct {
		Channel string `json:"channel,omitempty"`
		Pinned  bool   `json:"pinned"`
	}
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	channelName := strings.TrimSpace(body.Channel)
	if channelName == "" {
		channelName = wc.inferAPISessionChannel(senderID, chatID)
		if channelName == "" {
			channelName = "web"
		}
	}
	if !wc.canAccessSession(r.Context(), userIDFromContext(r.Context()), senderID, channelName, chatID) {
		jsonErrorResponse(w, http.StatusForbidden, "not your chat")
		return
	}
	if wc.callbacks.ChatSetPinned == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "chat pin not available")
		return
	}
	if err := wc.callbacks.ChatSetPinned(senderID, channelName, chatID, body.Pinned); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"chat_id": chatID, "channel": channelName, "pinned": body.Pinned})
}

func (wc *WebChannel) handleChatArchivePOST(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	chatID := strings.TrimSpace(r.PathValue("chatID"))
	if chatID == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "chat_id is required")
		return
	}
	var body struct {
		Channel  string `json:"channel,omitempty"`
		Archived bool   `json:"archived"`
	}
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	channelName := strings.TrimSpace(body.Channel)
	if channelName == "" {
		channelName = wc.inferAPISessionChannel(senderID, chatID)
		if channelName == "" {
			channelName = "web"
		}
	}
	if !wc.canAccessSession(r.Context(), userIDFromContext(r.Context()), senderID, channelName, chatID) {
		jsonErrorResponse(w, http.StatusForbidden, "not your chat")
		return
	}
	if wc.callbacks.ChatSetArchived == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "chat archive not available")
		return
	}
	if err := wc.callbacks.ChatSetArchived(senderID, channelName, chatID, body.Archived); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"chat_id": chatID, "channel": channelName, "archived": body.Archived})
}

func (wc *WebChannel) handleSessionsArchiveBatchPOST(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var req SessionsArchiveBatchRequest
	if err := decodeJSONBody(r, &req, true); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if wc.callbacks.SessionsArchiveBatch == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "batch archive not available")
		return
	}
	n, err := wc.callbacks.SessionsArchiveBatch(senderID, req)
	if err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"archived_count": n})
}

func (wc *WebChannel) handleSessionMode(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if wc.callbacks.RPCHandler == nil {
		jsonErrorResponse(w, http.StatusServiceUnavailable, "RPC handler not configured")
		return
	}
	identity := RPCIdentity{SenderID: senderID}
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		ch := q.Get("channel")
		cid := q.Get("chat_id")
		if cid == "" {
			sel := wc.GetCurrentSession(senderID)
			ch = sel.Channel
			cid = sel.ChatID
		}
		if ch == "" {
			ch = "web"
		}
		params, _ := json.Marshal(map[string]any{"channel": ch, "chat_id": cid})
		res, err := wc.callbacks.RPCHandler("get_session_mode", params, identity)
		if err != nil {
			jsonErrorResponse(w, http.StatusBadRequest, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(res)
	case http.MethodPost:
		var body struct {
			Channel string `json:"channel"`
			ChatID  string `json:"chat_id"`
			Mode    string `json:"mode"`
		}
		if err := decodeJSONBody(r, &body, false); err != nil {
			jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if body.ChatID == "" {
			sel := wc.GetCurrentSession(senderID)
			body.Channel = sel.Channel
			body.ChatID = sel.ChatID
		}
		if body.Channel == "" {
			body.Channel = "web"
		}
		params, _ := json.Marshal(body)
		res, err := wc.callbacks.RPCHandler("set_session_mode", params, identity)
		if err != nil {
			jsonErrorResponse(w, http.StatusBadRequest, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(res)
	default:
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}
