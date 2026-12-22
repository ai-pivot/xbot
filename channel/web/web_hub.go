package web

import (
	"io"
	"net/http"
	"sync"
	"sync/atomic"

	log "xbot/logger"
	"xbot/protocol"

	"github.com/gorilla/websocket"
)

// ---------------------------------------------------------------------------
// Hub: connection hub (routing + lifecycle)
// ---------------------------------------------------------------------------
//
// Routing is by business chatID (e.g. "/home/smith/src/xbot" or feishuUserID).
// Auth identity (c.userID, e.g. "admin") is NOT used for routing.
type Hub struct {
	mu      sync.RWMutex
	conns   map[string]*Client         // clientID → Client (lifecycle management)
	subs    map[string]map[string]bool // chatID → set of clientIDs (message routing)
	offline map[string]*ringBuffer     // chatID → offline message buffer
	offMu   sync.Mutex
	seqMu   sync.Mutex
	seqFn   func(string, protocol.WSMessage) protocol.WSMessage
	// resetReplayFn clears the Web event stream for a route while seqMu is held.
	resetReplayFn func(string)
	stopped       bool

	tuiRespFn func(id string, payload *protocol.TUIControlPayload) // set by RemoteCLIChannel
}

func newHub() *Hub {
	return &Hub{
		conns:   make(map[string]*Client),
		subs:    make(map[string]map[string]bool),
		offline: make(map[string]*ringBuffer),
	}
}

// addClient registers a transport connection for lifecycle management.
// Use subscribe() to register it for message routing.
func (h *Hub) addClient(clientID string, c *Client) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped {
		return false
	}
	h.conns[clientID] = c
	return true
}

// removeClient removes a transport connection and all its subscriptions.
func (h *Hub) removeClient(clientID string) {
	h.mu.Lock()
	delete(h.conns, clientID)
	for chatID, clients := range h.subs {
		delete(clients, clientID)
		if len(clients) == 0 {
			delete(h.subs, chatID)
		}
	}
	h.mu.Unlock()
}

// subscribe registers a client to receive messages for a given chatID.
// Also subscribes to the "web" routeKey so the client receives progress
// events from SendProgress (which always pushes to channel="web").
// Idempotent — safe to call on every message from the client.
// Removes any previous subscription for this client (single-chat-per-connection model).
func (h *Hub) subscribe(clientID, chatID string) bool {
	h.mu.Lock()
	if h.stopped || h.conns[clientID] == nil {
		h.mu.Unlock()
		return false
	}
	// Remove old subscription(s) for this client (single active chat per WS connection).
	// Without this, the client accumulates subscriptions to multiple chatIDs and
	// receives events from sessions the user has already switched away from.
	for cid, clients := range h.subs {
		if cid != chatID && clients[clientID] {
			delete(clients, clientID)
			if len(clients) == 0 {
				delete(h.subs, cid)
			}
		}
	}
	if h.subs[chatID] == nil {
		h.subs[chatID] = make(map[string]bool)
	}
	// SSE replays from eventStream, its ordered source of truth. The legacy
	// offline ring remains exclusively for WebSocket clients.
	if c := h.conns[clientID]; c != nil && c.connType != clientConnTypeSSE && !c.routeReplay {
		h.offMu.Lock()
		if buf, ok := h.offline[chatID]; ok {
			msgs := buf.flush()
			failedAt := -1
			for i, msg := range msgs {
				deliveryMsg := msg
				select {
				case c.sendCh <- deliveryMsg:
				default:
					failedAt = i
				}
				if failedAt >= 0 {
					break
				}
			}
			if failedAt >= 0 {
				// The connection cannot accept its replay. Keep every undelivered
				// message and retain a reset barrier admitted just before overflow.
				for _, msg := range msgs {
					if isSSEReplayBarrier(msg) {
						buf.push(msg)
					}
				}
				for _, msg := range msgs[failedAt:] {
					if !isSSEReplayBarrier(msg) {
						buf.push(msg)
					}
				}
				c.closeDone()
				log.WithFields(log.Fields{"client_id": clientID, "chat_id": chatID, "msg_type": msgs[failedAt].Type}).Warn("Hub.subscribe flush: sendCh full, disconnecting with replay retained")
				h.offMu.Unlock()
				h.mu.Unlock()
				return false
			}
			delete(h.offline, chatID)
		}
		h.offMu.Unlock()
	}
	h.subs[chatID][clientID] = true
	h.mu.Unlock()
	return true
}

// sendToClient sends a message to all clients subscribed to a chatID.
// If no clients are subscribed, buffers the message for later delivery.
func (h *Hub) sendToClient(chatID string, msg protocol.WSMessage) bool {
	if !isSSEEventType(msg.Type) {
		return h.deliverToSubscribers(chatID, msg, msg, false)
	}
	return h.sendToSession("web", chatID, msg)
}

// sendToSession routes by channel+chatID. Raw chatID delivery is retained only
// as an explicit compatibility path for older in-process subscribers.
func (h *Hub) sendToSession(channel, chatID string, msg protocol.WSMessage) bool {
	routeKey := sessionRouteKey(channel, chatID)
	if !isSSEEventType(msg.Type) {
		sent := h.deliverToSubscribersFiltered(routeKey, msg, msg, false, func(c *Client) bool {
			return c.connType != clientConnTypeSSE
		}, false)
		if sent {
			return true
		}
		// Raw-key subscribers are an explicit compatibility path for older
		// in-process clients. Control messages are never buffered offline.
		return h.deliverToSubscribersFiltered(chatID, msg, msg, false, func(c *Client) bool {
			return c.connType != clientConnTypeSSE && c.sessionChannel == ""
		}, false)
	}

	h.seqMu.Lock()
	defer h.seqMu.Unlock()
	sequencedMsg := h.sequenceEventLocked(routeKey, normalizeSSEEvent(msg))
	sseSent := h.deliverToSubscribersFiltered(routeKey, msg, sequencedMsg, true, func(c *Client) bool {
		return c.connType == clientConnTypeSSE
	}, false)
	wsSent := h.deliverToSubscribersFiltered(routeKey, msg, sequencedMsg, true, func(c *Client) bool {
		return c.connType != clientConnTypeSSE
	}, false)
	// Keep raw-key delivery for in-process legacy subscribers. Network clients
	// subscribe through a channel-qualified route, so same chat IDs remain
	// isolated across Web and remote CLI sessions.
	legacySent := false
	if !wsSent {
		legacySent = h.deliverToSubscribersFiltered(chatID, msg, sequencedMsg, true, func(c *Client) bool {
			return c.sessionChannel == ""
		}, false)
	}
	if !wsSent && !legacySent {
		h.bufferOffline(routeKey, msg, sequencedMsg, true)
	}
	return sseSent || wsSent || legacySent
}

// sendSSEEventIf atomically checks and publishes a sequenced Web event.
// prepare runs under seqMu so ordinary publishers cannot enter between a
// replay check and the fallback event it guards. It must not acquire an
// application lock whose holder can publish another Hub event.
func (h *Hub) sendSSEEventIf(chatID string, prepare func() (protocol.WSMessage, bool)) bool {
	h.seqMu.Lock()
	defer h.seqMu.Unlock()

	msg, ok := prepare()
	if !ok || !isSSEEventType(msg.Type) {
		return false
	}
	sequencedMsg := h.sequenceEventLocked(chatID, msg)
	return h.deliverToSubscribers(chatID, msg, sequencedMsg, true)
}

func (h *Hub) deliverToSubscribers(chatID string, msg, sequencedMsg protocol.WSMessage, isSSEEvent bool) bool {
	return h.deliverToSubscribersFiltered(chatID, msg, sequencedMsg, isSSEEvent, nil, true)
}

func (h *Hub) deliverToSubscribersFiltered(
	chatID string,
	msg, sequencedMsg protocol.WSMessage,
	isSSEEvent bool,
	accept func(*Client) bool,
	bufferIfUnsent bool,
) bool {
	h.mu.RLock()
	if h.stopped {
		h.mu.RUnlock()
		return false
	}
	// Copy subscriber keys to a slice to avoid iterating the map while
	// removeClient() may concurrently delete from it (data race).
	chatIDs, ok := h.subs[chatID]
	var subscriberIDs []string
	if ok {
		for cid := range chatIDs {
			subscriberIDs = append(subscriberIDs, cid)
		}
	}
	h.mu.RUnlock()

	sent := false
	for _, cid := range subscriberIDs {
		h.mu.RLock()
		c := h.conns[cid]
		h.mu.RUnlock()
		if c == nil {
			log.WithFields(log.Fields{"client_id": cid, "chat_id": chatID}).Debug("Hub.sendToClient: subscriber conn nil, skipping")
			continue
		}
		if accept != nil && !accept(c) {
			continue
		}
		if c.connType == clientConnTypeSSE && !isSSEEvent {
			continue
		}
		deliveryMsg := msg
		deliveryMsg.Seq = sequencedMsg.Seq
		deliveryMsg.RouteChannel = sequencedMsg.RouteChannel
		deliveryMsg.RouteChatID = sequencedMsg.RouteChatID
		if c.connType == clientConnTypeSSE {
			deliveryMsg = sequencedMsg
		}
		if !isStatefulMsg(deliveryMsg) {
			// Stateless messages (stream_content, sync_progress, runner_status)
			// are full snapshots — only the latest matters. Store in the
			// stateless slot so writePump/sseWriteLoop sends the freshest one.
			//
			// progress_structured is EXCLUDED from stateless: it carries
			// carry-forward data (todos, iteration history) that must not be
			// lost to latest-wins merging. It goes through sendCh instead,
			// where each event is individually delivered to catchUpSSE.
			c.storeStateless(&deliveryMsg)
			sent = true
		} else {
			// Stateful WebSocket messages and all SSE events use best-effort
			// sendCh delivery. If sendCh is full (client network slow),
			// the event is dropped from the push path — but the server's
			// authoritative state (lastProgressSnapshot + iterationHistories) is
			// already updated BEFORE the push. The client detects the gap via
			// Seq jump and triggers an immediate GetActiveProgress RPC (snapshot +
			// log replay), which bypasses the Hub's sendCh entirely (RPC goes
			// through direct WS write). This is the Raft model: AppendEntries
			// (push) is best-effort, InstallSnapshot (pull) is authoritative.
			select {
			case c.sendCh <- deliveryMsg:
				sent = true
			default:
				// Sidebar session-state frames (busy/idle/created/deleted) are
				// idempotent state snapshots. Dropping one leaves the sidebar
				// stuck on a stale state until a manual tree refresh, so a
				// saturated sendCh degrades them to the stateless last-wins
				// slot (newest state survives) instead of discarding them.
				// See court/evidence/gongbu/web-idle-busy-race/sendch-drop-analysis.md.
				if isSessionStateFrame(deliveryMsg) {
					m := deliveryMsg
					c.storeStateless(&m)
					sent = true
				} else {
					log.WithFields(log.Fields{"client_id": cid, "chat_id": chatID, "msg_type": msg.Type}).Warn("Hub.sendToClient: sendCh full, dropping message (will be recovered via snapshot pull)")
				}
			}
		}
	}
	if !sent && bufferIfUnsent {
		h.bufferOffline(chatID, msg, sequencedMsg, isSSEEvent)
	}
	return sent
}

func (h *Hub) bufferOffline(chatID string, msg, sequencedMsg protocol.WSMessage, isSSEEvent bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.stopped {
		return
	}
	h.offMu.Lock()
	defer h.offMu.Unlock()
	buf, ok := h.offline[chatID]
	if !ok {
		buf = newRingBuffer(webOfflineMsgBufSize)
		h.offline[chatID] = buf
	}
	if isSSEEvent {
		msg.Seq = sequencedMsg.Seq
	}
	buf.push(msg)
}

func (h *Hub) sequenceEventLocked(chatID string, msg protocol.WSMessage) protocol.WSMessage {
	if msg.Seq == 0 && h.seqFn != nil {
		return h.seqFn(chatID, msg)
	}
	return msg
}

func normalizeSSEEvent(msg protocol.WSMessage) protocol.WSMessage {
	if msg.Type == protocol.MsgTypeProgress && isStreamOnlyProgress(msg.Progress) {
		msg.Type = protocol.MsgTypeStreamContent
	}
	return msg
}

// isStreamOnlyProgress reports whether a progress payload contains only
// transient streaming deltas. ChatID, TurnID, Iteration, Seq, and StreamStats
// identify/decorate the stream source and are valid on both streaming and
// structured progress payloads.
func isStreamOnlyProgress(p *protocol.ProgressEvent) bool {
	if p == nil {
		return false
	}
	hasStreamDelta := p.StreamContent != "" ||
		p.StreamDelta != "" ||
		p.ReasoningStreamContent != "" ||
		p.ReasoningStreamDelta != "" ||
		p.GenUIContent != "" ||
		len(p.StreamingTools) > 0 ||
		p.StreamTokens != 0
	if !hasStreamDelta {
		return false
	}
	return p.Content == "" &&
		p.Reasoning == "" &&
		len(p.ToolCalls) == 0 &&
		p.ElapsedWall == 0 &&
		p.Phase == "" &&
		len(p.ActiveTools) == 0 &&
		len(p.CompletedTools) == 0 &&
		len(p.Tools) == 0 &&
		len(p.SubAgents) == 0 &&
		len(p.Todos) == 0 &&
		p.Goal == nil &&
		p.TokenUsage == nil &&
		len(p.Questions) == 0 &&
		p.RequestID == "" &&
		len(p.IterationHistory) == 0 &&
		len(p.Compactions) == 0 &&
		!p.HistoryCompacted &&
		!p.ResyncRequired &&
		p.TurnStart == nil &&
		p.NotificationInjected == nil &&
		len(p.Notifications) == 0 &&
		p.IterationRegionsBefore == 0 &&
		p.CWD == ""
}

func (c *Client) closeDone() {
	c.closeOnce.Do(func() {
		if c.done != nil {
			close(c.done)
		}
	})
}

// clearSessionPending drops queued conversation events before a destructive
// history reset. Non-session messages (notably RPC responses) keep their order.
func (c *Client) clearSessionPending() bool {
	c.statelessMu.Lock()
	c.statelessMap = make(map[string]*protocol.WSMessage, len(c.statelessMap))
	c.statelessMu.Unlock()
	for {
		select {
		case <-c.statelessSig:
		default:
			goto drainQueue
		}
	}

drainQueue:
	preserved := make([]protocol.WSMessage, 0, len(c.sendCh))
	for {
		select {
		case queued, ok := <-c.sendCh:
			if !ok {
				return false
			}
			if !isSSEEventType(queued.Type) {
				preserved = append(preserved, queued)
			}
		default:
			for _, queued := range preserved {
				select {
				case c.sendCh <- queued:
				default:
					return false
				}
			}
			return true
		}
	}
}

// storeStateless saves a stateless message in a per-source slot (overwriting any
// previous message from the same source) and nudges writePump via statelessSig.
// The slot key combines msg type + Progress.ChatID so that different SubAgents
// each retain their own latest snapshot (e.g. two concurrent SubAgents' stream_content
// coexist without evicting each other).
func (c *Client) storeStateless(msg *protocol.WSMessage) {
	key := statelessSlotKey(msg)
	c.statelessMu.Lock()
	if c.statelessMap == nil {
		c.statelessMap = make(map[string]*protocol.WSMessage, 4)
	}
	if prev := c.statelessMap[key]; prev != nil && msg != nil {
		merged := mergeStatelessEvent(*prev, *msg)
		c.statelessMap[key] = &merged
	} else {
		c.statelessMap[key] = msg
	}
	c.statelessMu.Unlock()
	// Non-blocking signal — writePump will drain all accumulated slots.
	select {
	case c.statelessSig <- struct{}{}:
	default:
	}
}

// statelessSlotKey returns a unique key per message source. For progress/stream
// messages it uses the type + Progress.ChatID (which carries the originating
// SubAgent session key). Session-state frames use type + route channel/chat so
// two sessions' states never evict each other. Types without either payload
// fall back to type only.
func statelessSlotKey(msg *protocol.WSMessage) string {
	if msg.Progress != nil && msg.Progress.ChatID != "" {
		return msg.Type + "|" + msg.Progress.ChatID
	}
	if msg.Session != nil && msg.Session.ChatID != "" {
		return msg.Type + "|" + msg.Session.Channel + "|" + msg.Session.ChatID
	}
	return msg.Type
}

// drainStateless atomically swaps out all accumulated stateless messages and
// returns them as a slice. Called by writePump when statelessSig fires.
func (c *Client) drainStateless() []*protocol.WSMessage {
	c.statelessMu.Lock()
	old := c.statelessMap
	c.statelessMap = make(map[string]*protocol.WSMessage, len(old))
	c.statelessMu.Unlock()
	if len(old) == 0 {
		return nil
	}
	out := make([]*protocol.WSMessage, 0, len(old))
	for _, m := range old {
		out = append(out, m)
	}
	return out
}

func (h *Hub) stopAll() {
	h.mu.Lock()
	h.stopped = true
	for _, c := range h.conns {
		c.closeDone()
	}
	h.conns = make(map[string]*Client)
	h.subs = make(map[string]map[string]bool)
	h.mu.Unlock()
}

// broadcastSessionState delivers session state only to the exact authorized
// route. Session events are never global connection broadcasts.
func (h *Hub) broadcastSessionState(channel, chatID string, msg protocol.WSMessage) {
	routeKey := sessionRouteKey(channel, chatID)
	if msg.Session != nil && msg.Session.Action == "history_rewound" {
		h.seqMu.Lock()
		// broadcastHistoryResetLocked unlocks h.seqMu before returning.
		h.broadcastHistoryResetLocked(routeKey, msg)
		return
	}
	h.sendToSession(channel, chatID, msg)
}

// broadcastHistoryResetLocked makes rewind a route-scoped transport barrier.
// The caller holds seqMu, which excludes concurrent session event publication.
func (h *Hub) broadcastHistoryResetLocked(routeKey string, msg protocol.WSMessage) {
	if h.resetReplayFn != nil {
		h.resetReplayFn(routeKey)
	}
	h.offMu.Lock()
	delete(h.offline, routeKey)
	h.offMu.Unlock()
	sequencedMsg := h.sequenceEventLocked(routeKey, msg)
	h.seqMu.Unlock()

	h.mu.RLock()
	subscriberIDs := make([]string, 0, len(h.subs[routeKey]))
	for clientID := range h.subs[routeKey] {
		subscriberIDs = append(subscriberIDs, clientID)
	}
	h.mu.RUnlock()

	needsReplay := len(subscriberIDs) == 0
	for _, clientID := range subscriberIDs {
		h.mu.RLock()
		client := h.conns[clientID]
		h.mu.RUnlock()
		if client == nil {
			needsReplay = true
			continue
		}
		if !client.clearSessionPending() {
			client.closeDone()
			needsReplay = true
			continue
		}
		deliveryMsg := sequencedMsg
		select {
		case client.sendCh <- deliveryMsg:
		default:
			// A reset may never be silently dropped: force reconnect so the
			// cleared replay stream delivers the barrier before any new state.
			client.closeDone()
			needsReplay = true
		}
	}
	if needsReplay {
		h.bufferOffline(routeKey, msg, sequencedMsg, true)
	}
}

// BroadcastToWeb delivers a control message to all web WS/SSE clients
// (userID-based conns, not CLI). Used for plugin hot load/unload
// (web_plugin_init / web_plugin_deactivate) so the frontend can activate or
// remove plugin views without a page reload.
func (h *Hub) BroadcastToWeb(msg protocol.WSMessage) {
	h.broadcastToConnType(msg, func(c *Client) bool { return !c.isCLI })
}

// broadcastToConnType is the shared implementation for fan-out to a subset of
// clients by predicate. Stateless (latest-wins) messages are stored so late
// reconnects replay them; stateful messages go straight to sendCh.
func (h *Hub) broadcastToConnType(msg protocol.WSMessage, match func(*Client) bool) {
	h.mu.RLock()
	var clients []*Client
	for _, c := range h.conns {
		if match(c) {
			clients = append(clients, c)
		}
	}
	h.mu.RUnlock()
	for _, c := range clients {
		if !isStatefulMsg(msg) {
			c.storeStateless(&msg)
		} else {
			select {
			case c.sendCh <- msg:
			default:
				log.WithFields(log.Fields{"client_id": c.userID, "msg_type": msg.Type}).Debug("Hub.broadcastToConnType: sendCh full, skipping")
			}
		}
	}
}

// broadcastSessionStateToWebClients fans a lightweight session state event out
// to every web (non-CLI) client REGARDLESS of their subscribed route. The
// sidebar is a user-level view: busy/idle/created/deleted/renamed and SubAgent
// lifecycle for session A must reach a browser that is currently viewing session
// B, but route-scoped delivery (sendToSession) only reaches subscribers of A's
// route — a browser never subscribed to A (or whose SSE was disconnected when
// the event was published and later evicted from the ring buffer) misses it
// forever, leaving the sidebar stuck on stale state until a manual tree refresh
// (user report: "侧边栏会话状态经常落后").
//
// The fan-out copy is a seq=0 control broadcast (same semantics as plugin
// control messages): it is NOT sequenced into any route's event stream and is
// NOT replayed on reconnect — missed copies are reconciled by the session-tree
// refresh. The frontend's seq>0 gate skips dedup for seq=0 messages and the
// session handlers are idempotent, so a client receiving both copies (should
// not happen — subscribers of excludeRoutes are skipped) is harmless.
//
// CR#5 user isolation: web-channel events carrying a SenderID (session owner)
// are delivered ONLY to that user's clients — other users' browsers never
// receive them (the event payload can carry the session's Label / busy state /
// subagent session keys; ChatList is sender-scoped, so the fan-out must not
// cross the user boundary). CLI/agent-channel events and legacy emitters with
// an empty SenderID keep the unfiltered broadcast (v63 single-operator admin
// semantics: CLI sessions are admin-visible).
func (h *Hub) broadcastSessionStateToWebClients(msg protocol.WSMessage, excludeRoutes ...string) {
	// Owner filter: web-channel session events scoped to the session owner.
	ownerFilter := ""
	if msg.Session != nil && msg.Session.Channel == "web" && msg.Session.SenderID != "" {
		ownerFilter = msg.Session.SenderID
	}
	h.mu.RLock()
	excluded := make(map[string]bool)
	for _, route := range excludeRoutes {
		if subs := h.subs[route]; len(subs) > 0 {
			for clientID := range subs {
				excluded[clientID] = true
			}
		}
	}
	clients := make([]*Client, 0, len(h.conns))
	for id, c := range h.conns {
		if c.isCLI || excluded[id] {
			continue
		}
		// CR#5: owner-scoped delivery for web-channel events with a SenderID.
		if ownerFilter != "" && c.userID != ownerFilter {
			continue
		}
		clients = append(clients, c)
	}
	h.mu.RUnlock()
	for _, c := range clients {
		select {
		case c.sendCh <- msg:
		default:
			// Same degradation as sendToClient: a full sendCh must not drop the
			// sidebar state frame — park the newest one in the stateless slot.
			if isSessionStateFrame(msg) {
				m := msg
				c.storeStateless(&m)
				continue
			}
			log.WithFields(log.Fields{"client_id": c.userID, "msg_type": msg.Type}).Debug("Hub.broadcastSessionStateToWebClients: sendCh full, skipping")
		}
	}
}

// ---------------------------------------------------------------------------
// Client: a single WebSocket or SSE connection
// ---------------------------------------------------------------------------

const (
	clientConnTypeWS  = "ws"
	clientConnTypeSSE = "sse"
)

// Client represents a single connected transport client.
type Client struct {
	preview          bool
	connType         string
	wsConn           *websocket.Conn
	w                http.ResponseWriter
	flusher          http.Flusher
	sendCh           chan protocol.WSMessage
	done             chan struct{}
	closeOnce        sync.Once
	hub              *Hub
	userID           string
	chatID           string
	sessionChannel   string
	lastSentSeq      uint64
	id               string // unique client ID (UUID), generated at connection time
	isCLI            bool   // true if client_type=cli (runner token auth)
	webUserID        int    // browser user ID for legacy admin fallback
	routeReplay      bool   // eventStream cursor is the replay source
	sseWriteCanceled atomic.Bool

	// SSE compression: wraps client.w with zstd/gzip encoder for compressed
	// SSE streams. nil = no compression (plain SSE).
	sseEncFlush  func() error // encoder.Flush (nil = plain)
	sseEncClose  func()       // encoder.Close + return to pool (nil = plain)
	sseEncWriter io.Writer    // writer for SSE events (encoder or client.w)

	// statelessSlot holds the latest stateless message per type (progress,
	// stream_content, etc.).  Each type is kept at most once — newer values
	// silently overwrite older ones so only the freshest snapshot is ever
	// written to the WebSocket.  Protected by statelessMu.
	statelessMu  sync.Mutex
	statelessMap map[string]*protocol.WSMessage // msg type → latest message
	statelessSig chan struct{}                  // cap-1 signal: writePump checks slot
}

func isSSEEventType(msgType string) bool {
	switch msgType {
	case protocol.MsgTypeText,
		protocol.MsgTypeProgress,
		protocol.MsgTypeStreamContent,
		protocol.MsgTypeAskUser,
		// ask_user_resolved is sequenced + buffered + replayable like ask_user:
		// SSE subscribers must receive the invalidation and the replay window
		// must retain it for reconnect (delivery is repeat-safe).
		protocol.MsgTypeAskUserResolved,
		protocol.MsgTypeCard,
		protocol.MsgTypeUserEcho,
		protocol.MsgTypeInjectUser,
		protocol.MsgTypePluginWidgets,
		protocol.MsgTypeWebWidgets,
		protocol.MsgTypeSession,
		protocol.MsgTypeRunnerStatus,
		protocol.MsgTypeSyncProgress,
		protocol.MsgTypeResyncRequired,
		protocol.MsgTypeBgTaskOutput,
		protocol.MsgTypeGenUI,
		protocol.MsgTypeGroupMessage,
		// structured_message 必须进 SSE 通道：跨端同步依赖它。
		// 早前漏了这一项，导致广播只走 WebSocket，SSE（EventSource）客户端
		// 完全收不到 —— 单端测试靠乐观更新看不出来，双端 e2e 立刻暴露。
		protocol.MsgTypeStructuredMessage,
		protocol.MsgTypeStructuredDeleted,
		protocol.MsgTypeAskUpdated,
		protocol.MsgTypeArtifactUpdated,
		protocol.MsgTypeReviewCommentsUpdated,
		protocol.MsgTypeCompaction,
		protocol.MsgTypeQueueState,
		// done / final are sequenced + buffered + replayable like progress_structured:
		// they are incremental frame types of the same ordered frame stream
		// (STATE-MODEL §3.3), so a reconnect must be able to replay them and the
		// client dedupes by seq exactly like every other frame.
		protocol.MsgTypeDone,
		protocol.MsgTypeFinal:
		return true
	default:
		return false
	}
}

// ---------------------------------------------------------------------------
// ring buffer for offline messages
// ---------------------------------------------------------------------------

type ringBuffer struct {
	buf     []protocol.WSMessage
	size    int
	head    int
	tail    int
	count   int
	barrier *protocol.WSMessage
}

func newRingBuffer(size int) *ringBuffer {
	return &ringBuffer{
		buf:  make([]protocol.WSMessage, size),
		size: size,
	}
}

// isStatefulMsg returns true for message types where every intermediate event
// matters (text, inject_user, ask_user, etc.). Returns false for state-snapshot
// types where only the latest value is meaningful (stream_content, etc.).
//
// Structured progress events (phase transitions, iteration deltas, PhaseDone,
// HistoryCompacted) are stateful — they carry iteration history deltas that
// must be delivered reliably and in order. Losing one means a permanently
// missing iteration in the TUI. Stream-only progress events (just
// StreamContent/ReasoningStreamContent) remain stateless.
// isSessionStateFrame reports whether msg is a sidebar session-state control
// frame (MsgTypeSession: busy/idle/created/deleted/renamed). These are
// idempotent state snapshots, so a saturated sendCh may degrade them to the
// stateless last-wins slot instead of dropping them — a dropped frame leaves
// the sidebar stuck on a stale state until the user refreshes the tree.
func isSessionStateFrame(msg protocol.WSMessage) bool {
	return msg.Type == protocol.MsgTypeSession
}

func isStatefulMsg(msg protocol.WSMessage) bool {
	switch msg.Type {
	case protocol.MsgTypeStreamContent,
		protocol.MsgTypeSyncProgress, protocol.MsgTypeRunnerStatus:
		return false
	case protocol.MsgTypeProgress:
		// progress_structured is stateful — it carries carry-forward data
		// (todos, iteration history) that must not be lost to stateless
		// latest-wins merging. Each event is individually delivered via
		// sendCh → catchUpSSE, preserving the full sequence.
		return true
	default:
		return true
	}
}

func (rb *ringBuffer) push(msg protocol.WSMessage) {
	if isSSEReplayBarrier(msg) {
		msgCopy := msg
		rb.barrier = &msgCopy
		rb.head = 0
		rb.tail = 0
		rb.count = 0
		return
	}
	if !isStatefulMsg(msg) {
		// State-snapshot types: only keep the latest one.
		// Scan backwards to find an existing message of the same type.
		for i := rb.count - 1; i >= 0; i-- {
			idx := (rb.head + i) % rb.size
			if rb.buf[idx].Type == msg.Type {
				rb.buf[idx] = msg // replace in-place
				return
			}
		}
		// No existing message of this type — fall through to normal push.
	}
	if rb.count == rb.size {
		rb.head = (rb.head + 1) % rb.size
		rb.count--
	}
	rb.buf[rb.tail] = msg
	rb.tail = (rb.tail + 1) % rb.size
	rb.count++
}

func (rb *ringBuffer) flush() []protocol.WSMessage {
	result := make([]protocol.WSMessage, 0, rb.count+1)
	if rb.barrier != nil {
		result = append(result, *rb.barrier)
		rb.barrier = nil
	}
	for rb.count > 0 {
		result = append(result, rb.buf[rb.head])
		rb.head = (rb.head + 1) % rb.size
		rb.count--
	}
	rb.head = 0
	rb.tail = 0
	return result
}
