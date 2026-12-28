package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"xbot/bus"
	"xbot/llm"
	"xbot/protocol"

	"github.com/google/uuid"
)

var (
	errInboundUnavailable = errors.New("message bus unavailable")
	errEmptyMessage       = errors.New("content or upload_keys is required")
)

const inboundRequestRetention = 10 * time.Minute

// isInterjected reports whether a ⚡ interject with this requestID has already
// been injected into the active turn (CR#6: REST timeout retry with the same
// msg.ID must not re-inject — each attempt would deliver a fresh user_interrupt
// synthetic tool). TTL mirrors inboundRequestRetention.
func (wc *WebChannel) isInterjected(msgID string) bool {
	if msgID == "" {
		return false
	}
	now := time.Now()
	wc.interjectedRequestsMu.Lock()
	defer wc.interjectedRequestsMu.Unlock()
	for id, marked := range wc.interjectedRequests {
		if now.Sub(marked) > inboundRequestRetention {
			delete(wc.interjectedRequests, id)
		}
	}
	_, ok := wc.interjectedRequests[msgID]
	return ok
}

// markInterjected records a successful interject injection (dedup marker).
func (wc *WebChannel) markInterjected(msgID string) {
	if msgID == "" {
		return
	}
	wc.interjectedRequestsMu.Lock()
	defer wc.interjectedRequestsMu.Unlock()
	wc.interjectedRequests[msgID] = time.Now()
}

type inboundRequestState struct {
	done        chan struct{}
	sel         SessionSelector
	msgID       int64
	ts          time.Time
	turnID      uint64
	queued      bool
	err         error
	completedAt time.Time
}

type inboundRequestKey struct {
	senderID  string
	channel   string
	chatID    string
	requestID string
}

type inboundIdentity struct {
	SenderID           string
	SenderName         string
	WebUserID          int
	IsCLI              bool
	OverrideSenderID   string
	OverrideSenderName string
}

// withPhysicalChannel injects the physical channel (the channel the user is
// actually connected through) into an InboundMessage's metadata map.
//
// When a web user browses a CLI-created session, msg.Channel is "cli" (the
// session's origin channel), but the user is on "web". Channel-scoped tools
// (like display_html) must resolve against the physical channel, not the
// session origin. The agent's buildMainRunConfig reads this metadata key to
// override the sessionKey's channel prefix for tool resolution.
//
// Call this on every metadata map before constructing an InboundMessage.
// The caller is responsible for ensuring metadata is non-nil (all existing
// call sites pass map[string]string{...}).
func withPhysicalChannel(metadata map[string]string, isCLI bool) {
	if !isCLI {
		metadata["physical_channel"] = "web"
	}
}

func (wc *WebChannel) inboundIdentityFromRequest(r *http.Request) inboundIdentity {
	identity := inboundIdentity{
		SenderID:  senderIDFromContext(r.Context()),
		WebUserID: userIDFromContext(r.Context()),
	}
	if si, ok := webSessionFromContext(r.Context()); ok {
		identity.SenderName = si.username
	}
	if identity.SenderName == "" {
		identity.SenderName = identity.SenderID
	}
	return identity
}

func (wc *WebChannel) resolveInboundSession(ctx context.Context, identity inboundIdentity, channelName, chatID string) (SessionSelector, error) {
	sel := wc.GetCurrentSession(identity.SenderID)
	// ⛔ 入站 chat_id 规范化（2026-10-17）：客户端可能把**全键**（`web:chat_X`）
	//    当作 chat_id 发来；会话键是 `channel:chatID` ⇒ 不剥前缀会落到
	//    `web:web:chat_X` 幽灵会话（send 与 cancel 打不同会话的根因）。
	//    在传输边界统一成裸 id，与 history/cancel/SSE 同一形态。
	chatID = canonicalChatID(channelName, chatID)
	if channelName != "" && chatID != "" {
		sel = SessionSelector{Channel: channelName, ChatID: chatID}
	}
	access := sessionAccessIdentity{
		senderID:  identity.SenderID,
		webUserID: identity.WebUserID,
	}
	if identity.IsCLI && sel.Channel == "cli" {
		if _, agentShaped := parseWebAgentTenantChatID(sel.ChatID); agentShaped {
			return SessionSelector{}, fmt.Errorf("access denied")
		}
	}
	allowed := wc.canAccessSessionAs(access, sel.Channel, sel.ChatID)
	if !allowed && identity.IsCLI && sel.Channel == "cli" {
		// CLI sessions are created by the local operator — no owner claim
		// needed (multi-user removal: one operator owns every session).
		allowed = true
	}
	if !allowed {
		return SessionSelector{}, fmt.Errorf("access denied")
	}
	return sel, nil
}

func (wc *WebChannel) dispatchUserMessage(ctx context.Context, identity inboundIdentity, msg protocol.WSClientMessage) (SessionSelector, int64, time.Time, uint64, bool, bool, error) {
	return wc.dispatchUserMessageWithNotification(ctx, identity, msg, nil)
}

func (wc *WebChannel) dispatchUserMessageWithNotification(ctx context.Context, identity inboundIdentity, msg protocol.WSClientMessage, notif *protocol.NotificationEnvelope) (SessionSelector, int64, time.Time, uint64, bool, bool, error) {
	if strings.TrimSpace(msg.Content) == "" && len(msg.UploadKeys) == 0 {
		return SessionSelector{}, 0, time.Time{}, 0, false, false, errEmptyMessage
	}

	sel, err := wc.resolveInboundSession(ctx, identity, msg.Channel, msg.ChatID)
	if err != nil {
		return SessionSelector{}, 0, time.Time{}, 0, false, false, err
	}

	// ⚡ Interject: deliver into the ACTIVE turn instead of queueing. Bypasses
	// the session queue entirely — no turn_id, no user_echo, no user row: the
	// agent injects the message as a synthetic user_interrupt tool result at
	// the next tool boundary. Returns interrupted=true so the transport can
	// report it (the frontend renders it inside the live turn, not as a new
	// message). Idle sessions fall through to the normal queue path.
	if msg.Interrupt && wc.callbacks.InjectInterrupt != nil {
		content := wc.expandUploadKeys(msg)
		// CR#6/复审#2: REST timeout retry with the same msg.ID must not
		// re-inject — each attempt would deliver a fresh user_interrupt synthetic
		// tool into the active turn. Only the FIRST attempt injects; retries
		// return the cached interrupted=true outcome (idempotent).
		// Dedup key is session-scoped (channel|chatID|msgID) — an API client
		// reusing the same request id across DIFFERENT sessions must not have
		// its interject swallowed (mirrors inboundRequestKey's composition).
		interruptKey := sel.Channel + "|" + sel.ChatID + "|" + msg.ID
		if msg.ID != "" && wc.isInterjected(interruptKey) {
			return sel, 0, time.Now(), 0, false, true, nil
		}
		if wc.callbacks.InjectInterrupt(sel.Channel, sel.ChatID, identity.SenderID, content) {
			if msg.ID != "" {
				wc.markInterjected(interruptKey)
			}
			return sel, 0, time.Now(), 0, false, true, nil
		}
		// Session idle (or callback refused) — degrade to a normal send below.
		// NOT marked: the fall-through dispatch handles retries via its own
		// dispatchUserMessageOnce gate.
	}

	msg.ID = strings.TrimSpace(msg.ID)
	if msg.ID == "" {
		return wc.dispatchResolvedUserMessage(ctx, identity, sel, msg, notif)
	}
	key := inboundRequestKey{
		senderID:  identity.SenderID,
		channel:   sel.Channel,
		chatID:    sel.ChatID,
		requestID: msg.ID,
	}
	sel2, msgID, ts, turnID, queued, err := wc.dispatchUserMessageOnce(ctx, key, func() (SessionSelector, int64, time.Time, uint64, bool, error) {
		// The interject path returns BEFORE the Once dedup (it never enqueues),
		// so the 7th return value (interrupted) is always false here — discard it.
		sel, msgID, ts, turnID, queued, _, err := wc.dispatchResolvedUserMessage(ctx, identity, sel, msg, notif)
		return sel, msgID, ts, turnID, queued, err
	})
	return sel2, msgID, ts, turnID, queued, false, err
}

func (wc *WebChannel) dispatchResolvedUserMessage(ctx context.Context, identity inboundIdentity, sel SessionSelector, msg protocol.WSClientMessage, notif *protocol.NotificationEnvelope) (SessionSelector, int64, time.Time, uint64, bool, bool, error) {

	originalContent := msg.Content
	content := wc.expandUploadKeys(msg)
	metadata := map[string]string{bus.MetadataReplyPolicy: bus.ReplyPolicyOptional}
	withPhysicalChannel(metadata, identity.IsCLI)
	if encoded := protocol.EncodeNotificationEnvelope(notif); encoded != "" {
		metadata[protocol.MetadataNotificationPayload] = encoded
	}

	msgSenderID := identity.SenderID
	msgSenderName := identity.SenderName
	msgChatType := "p2p"
	if identity.IsCLI {
		if msg.SenderID != "" {
			msgSenderID = msg.SenderID
		}
		if msg.SenderName != "" {
			msgSenderName = msg.SenderName
		}
		if msg.ChatType != "" {
			msgChatType = msg.ChatType
		}
	}

	requestID := msg.ID
	if requestID == "" {
		requestID = strings.ReplaceAll(uuid.New().String(), "-", "")
	}
	receivedAt := time.Now()

	// History persistence is Agent-owned after session operation-gate
	// admission. The transport must not pre-write the user message; the
	// agent loop persists it eagerly before running the turn. The REST
	// response therefore returns message_id=0 (the DB id is not yet known).
	var msgDBID int64

	res, err := wc.enqueueInbound(ctx, bus.InboundMessage{
		Channel:    sel.Channel,
		SenderID:   msgSenderID,
		SenderName: msgSenderName,
		ChatID:     sel.ChatID,
		ChatType:   msgChatType,
		Content:    content,
		Time:       receivedAt,
		RequestID:  requestID,
		From:       bus.NewIMAddress(sel.Channel, msgSenderID),
		Metadata:   metadata,
	})
	if err != nil {
		return sel, 0, time.Time{}, 0, false, false, err
	}

	// The agent persists accepted user messages before running the turn. Echo
	// EVERY accepted user message back to the sender WITH its turn_id — the
	// frontend renders user messages deterministically from this echo (NO
	// optimistic rendering; turn_id is authoritative). Expanded attachments
	// keep the original content for display.
	//
	// QUEUED messages are NOT echoed: the v3 staging-tray design renders a
	// queued message ONLY in the tray (not in the message flow) — it enters
	// the flow when its turn starts, materialized from turn_started.content.
	// An echo here would re-create the message-flow row the tray design
	// deliberately removed. The queue_state SSE snapshot carries the tray
	// data instead.
	if res.TurnID > 0 && !res.Queued {
		wc.hub.sendToSession(sel.Channel, sel.ChatID, protocol.WSMessage{
			Type:            protocol.MsgTypeUserEcho,
			ID:              requestID,
			Content:         content,
			OriginalContent: originalContent,
			TS:              receivedAt.Unix(),
			TurnID:          res.TurnID,
			Notification:    notif,
		})
	} else if content != originalContent && len(msg.UploadKeys) > 0 {
		wc.hub.sendToSession(sel.Channel, sel.ChatID, protocol.WSMessage{
			Type:            protocol.MsgTypeUserEcho,
			ID:              requestID,
			Content:         content,
			OriginalContent: originalContent,
			TS:              receivedAt.Unix(),
			Notification:    notif,
		})
	}
	// res.TurnID is the per-session turn id allocated at queue-admission time
	// (by agent.chatWorker.admitToMsgCh); res.Queued reports whether the chat
	// was already busy processing an earlier message. Both are returned to the
	// REST layer so the API response can carry them directly.
	return sel, msgDBID, receivedAt, res.TurnID, res.Queued, false, nil
}

func (wc *WebChannel) dispatchUserMessageOnce(ctx context.Context, key inboundRequestKey, fn func() (SessionSelector, int64, time.Time, uint64, bool, error)) (SessionSelector, int64, time.Time, uint64, bool, error) {
	now := time.Now()
	wc.inboundRequestsMu.Lock()
	for existingKey, state := range wc.inboundRequests {
		if !state.completedAt.IsZero() && now.Sub(state.completedAt) > inboundRequestRetention {
			delete(wc.inboundRequests, existingKey)
		}
	}
	if state, ok := wc.inboundRequests[key]; ok {
		wc.inboundRequestsMu.Unlock()
		select {
		case <-state.done:
			return state.sel, state.msgID, state.ts, state.turnID, state.queued, state.err
		case <-ctx.Done():
			return SessionSelector{}, 0, time.Time{}, 0, false, ctx.Err()
		}
	}
	state := &inboundRequestState{done: make(chan struct{})}
	wc.inboundRequests[key] = state
	wc.inboundRequestsMu.Unlock()

	sel, msgID, ts, turnID, queued, err := fn()
	wc.inboundRequestsMu.Lock()
	state.sel = sel
	state.msgID = msgID
	state.ts = ts
	state.turnID = turnID
	state.queued = queued
	state.err = err
	state.completedAt = time.Now()
	if err != nil {
		delete(wc.inboundRequests, key)
	}
	close(state.done)
	wc.inboundRequestsMu.Unlock()
	return sel, msgID, ts, turnID, queued, err
}

// expandUploadKeys appends upload references to the message content.
// Images use ONE canonical markdown reference with a stable RELATIVE URL:
//
//	![name](/api/files/download?key=<encoded>&inline=1)
//
// The relative URL never expires (handleFileDownload signs on serve), so
// persisted history renders forever — unlike the old absolute OSS signed
// URLs that rotted after TTL. The LLM vision resolver (serverapp
// imageResolver) resolves the very same reference into base64 parts at
// request-build time (llm.parseMultimodalContent). Non-image attachments
// keep the absolute signed URL inside <file> tags (DownloadFile needs a
// directly fetchable URL; history expiry is acceptable for downloads).
func (wc *WebChannel) expandUploadKeys(msg protocol.WSClientMessage) string {
	content := msg.Content
	if len(msg.UploadKeys) == 0 || wc.ossProvider == nil {
		return content
	}
	for i, key := range msg.UploadKeys {
		displayName := key
		if i < len(msg.FileNames) && msg.FileNames[i] != "" {
			displayName = filepath.Base(msg.FileNames[i])
		}
		var fileSize int64
		if i < len(msg.FileSizes) {
			fileSize = msg.FileSizes[i]
		}
		content = wc.appendUploadRef(content, key, displayName, fileSize)
	}
	return content
}

// appendUploadRef appends ONE upload's reference to content. Shared by the
// REST (expandUploadKeys) and WS message paths so both produce byte-identical
// references.
func (wc *WebChannel) appendUploadRef(content, key, displayName string, fileSize int64) string {
	ext := strings.ToLower(filepath.Ext(displayName))
	if isImageExt(ext) {
		// Single canonical markdown image reference (stable relative URL —
		// never expires, renders in history, parses in the vision resolver).
		ref := "/api/files/download?key=" + url.QueryEscape(key) + "&inline=1"
		// The rich composer already inserts this exact reference inline as soon
		// as the upload finishes (MessageInput.insertUploadedMedia), so the
		// content normally carries it already. Appending it again rendered every
		// pasted image TWICE — one inline, one trailing (user report
		// 2026-09-11: "web 粘贴图片后发送，图片变成两张"). Only add a reference
		// the content is genuinely missing (API callers, clients that don't
		// inline, or a user who deleted the inline copy but kept the chip).
		if uploadKeyReferenced(content, key) {
			return content
		}
		return content + fmt.Sprintf("\n\n![%s](%s)", displayName, ref)
	}
	kind := llm.ClassifyMediaKind(ext, "")
	if kind == "video" || kind == "audio" {
		if uploadKeyReferenced(content, key) {
			return content
		}
		safeName := strings.NewReplacer(`"`, `'`, "\n", " ", "\r", " ").Replace(displayName)
		mimeType := llm.CanonicalMediaMIME(ext, "")
		mediaURL := "/api/files/download?key=" + url.QueryEscape(key) + "&inline=1"
		if wc.ossProvider != nil && wc.ossProvider.Name() != "local" {
			if viewURL, err := wc.ossProvider.GetViewURL(key); err == nil && viewURL != "" {
				mediaURL = viewURL
			}
		}
		return content + fmt.Sprintf("\n\n<media kind=\"%s\" name=\"%s\" url=\"%s\" mime=\"%s\" size=\"%d\" />", kind, safeName, mediaURL, mimeType, fileSize)
	}
	// Non-image/media attachment (.pdf and generic files): the model-facing
	// reference. URL resolution is single-sourced in uploadModelRef — cloud OSS
	// → signed absolute URL (any consumer can fetch it); LOCAL storage → the
	// absolute path on this machine (DownloadFile/Read consume paths directly; a
	// same-origin relative URL is unconsumable — P0 user report 2026-11-27). It
	// never fails and its internal failure mode must NEVER leak error text into
	// user-visible content (P0 user report 2026-09-20: local storage appended
	// "（获取下载链接失败）" to the message although the upload had succeeded).
	ref := wc.uploadModelRef(key)
	return content + fmt.Sprintf("\n\n<file name=\"%s\" url=\"%s\" size=\"%d\" />", displayName, ref, fileSize)
}

// uploadKeyReferenced reports whether content already points at the given
// upload key. Both escaping forms are checked because the frontend builds the
// URL with JS encodeURIComponent (space → %20) while url.QueryEscape uses '+'.
func uploadKeyReferenced(content, key string) bool {
	escaped := url.QueryEscape(key)
	const prefix = "/api/files/download?key="
	return strings.Contains(content, prefix+escaped) ||
		strings.Contains(content, prefix+strings.ReplaceAll(escaped, "+", "%20"))
}

// dispatchCancelResolved pushes the "/cancel" message for an ALREADY resolved
// session (the caller resolves first so it can snapshot the turn's run-done
// channel — ActiveRunDone — BEFORE the cancel is dispatched; the channel it
// waits on must belong to the turn it cancelled, not to a later turn that may
// start in between).
func (wc *WebChannel) dispatchCancelResolved(ctx context.Context, identity inboundIdentity, sel SessionSelector) error {
	msgSenderID := identity.SenderID
	msgSenderName := identity.SenderName
	if identity.IsCLI {
		if identity.OverrideSenderID != "" {
			msgSenderID = identity.OverrideSenderID
		}
		if identity.OverrideSenderName != "" {
			msgSenderName = identity.OverrideSenderName
		}
	}
	cancelMeta := map[string]string{}
	// Marker consumed by the agent's interceptCancel: a REST/API cancel can be
	// a stale AskUser panel cancel (the prompt was already resolved in another
	// tab/device/channel). If it reaches a state with no active Run and no
	// pending prompt, the agent ignores it instead of arming pendingCancel —
	// which would otherwise cancel the user's NEXT message. Mirrors the WS
	// ask_user_response cancel path (web.go handleWS) and keeps both external
	// API entry points (POST /api/cancel and POST /api/ask_user/respond with
	// cancelled=true) consistent with the WebSocket transport.
	cancelMeta["ask_user_cancel"] = "true"
	withPhysicalChannel(cancelMeta, identity.IsCLI)
	_, err := wc.enqueueInbound(ctx, bus.InboundMessage{
		Channel:    sel.Channel,
		SenderID:   msgSenderID,
		SenderName: msgSenderName,
		ChatID:     sel.ChatID,
		ChatType:   "p2p",
		Content:    "/cancel",
		Time:       time.Now(),
		RequestID:  strings.ReplaceAll(uuid.New().String(), "-", ""),
		From:       bus.NewIMAddress(sel.Channel, msgSenderID),
		Metadata:   cancelMeta,
	})
	return err
}

func (wc *WebChannel) enqueueInbound(ctx context.Context, message bus.InboundMessage) (bus.DeliveryResult, error) {
	if wc.msgBus == nil {
		return bus.DeliveryResult{}, errInboundUnavailable
	}
	var deliveryAck chan bus.DeliveryResult
	if wc.msgBus.DeliveryAcknowledgementEnabled() {
		deliveryAck = make(chan bus.DeliveryResult, 1)
		message.DeliveryAck = deliveryAck
	}
	select {
	case wc.msgBus.Inbound <- message:
		if deliveryAck == nil {
			return bus.DeliveryResult{}, nil
		}
	case <-ctx.Done():
		return bus.DeliveryResult{}, ctx.Err()
	case <-wc.stopCh:
		return bus.DeliveryResult{}, errInboundUnavailable
	}
	// Wait for the agent's ack. Do NOT select on ctx.Done() here: once the
	// message has been handed off to the bus (above), it is admitted to the
	// agent's per-chat queue and WILL be processed. Returning context.Canceled
	// here would tell the frontend the send failed, triggering a same-ID retry
	// that the dedup layer would swallow — silently losing the user message.
	// The transport's own request timeout / channel stop are the only exits.
	select {
	case res := <-deliveryAck:
		return res, res.Err
	case <-wc.stopCh:
		return bus.DeliveryResult{}, errInboundUnavailable
	}
}
