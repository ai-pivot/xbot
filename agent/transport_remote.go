package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"xbot/bus"
	"xbot/channel"
	"xbot/protocol"

	"github.com/gorilla/websocket"
	log "xbot/logger"
)

// ==========================================================================
// RPC protocol types (shared between Transport client and server handler)
// ==========================================================================

// rpcResponse is sent by the server back to the client.
type rpcResponse struct {
	Type   string          `json:"type"`             // "rpc_response"
	ID     string          `json:"id"`               // matches request ID
	Result json.RawMessage `json:"result,omitempty"` // JSON result (nil for void methods)
	Error  string          `json:"error,omitempty"`  // error message (empty = success)
}

// ==========================================================================
// RemoteTransport type definition & constructor
// ==========================================================================

// RemoteTransport connects to a remote xbot server via WebSocket.
// It implements the Transport interface by composing:
//   - Transport interface: Call, Close (WebSocket RPC transport)
//   - AgentRunner interface: Start, Stop, Run (lifecycle management)
//   - EventRouter interface: SendMessage, BindChat, Subscribe, ConnState (event routing)
//   - CallbackRegistry interface: WireCallbacks, SetTUIControlHandler
//
// Internal WebSocket plumbing (connect, readPump, pingLoop, reconnectLoop)
// is grouped at the bottom of this file.
type RemoteTransport struct {
	baseTransport

	// eventBase, when set, overrides baseTransport for local event dispatch.
	// This bridges events from the transport to Client's subscriber base.
	eventBase *baseTransport

	serverURL string
	token     string

	// WS connection
	conn      *websocket.Conn
	connMu    sync.Mutex
	done      chan struct{}
	closeOnce sync.Once

	// NOTE: readPump synchronization relies on the `t.conn == conn` identity
	// guard in readPump (a stale readPump never clears a replaced connection)
	// and the done-channel checks — not a WaitGroup.

	// Event replay cursors are scoped by the server transport route. A remote
	// CLI connection can switch sessions, and each route has an independent
	// monotonic sequence.
	routeMu     sync.Mutex
	activeRoute remoteRoute
	routeSeq    map[remoteRoute]uint64

	// Reconnect
	reconnectCh chan struct{}

	// Connection state — tracks WS liveness for CLI header bar indicator
	connState string // "connected" | "disconnected" | "reconnecting"

	// TUI control request callback (for server-initiated TUI operations in remote mode).
	// This is an RPC-style request-response, not a fire-and-forget event.
	tuiControlReqCb func(action string, params map[string]string) (map[string]string, error)

	// RPC pending calls: requestID → response channel
	rpcMu      sync.Mutex
	pending    map[string]chan *rpcResponse
	rpcCounter atomic.Int64

	// eventCh forwards raw WS messages to Client.eventLoop for unified dispatch.
	eventCh chan protocol.WSMessage
}

type remoteRoute struct {
	channel string
	chatID  string
}

// RemoteTransportConfig holds the configuration for connecting to a remote server.
type RemoteTransportConfig struct {
	ServerURL string // e.g. "ws://localhost:8080" or "wss://example.com"
	Token     string // runner token for authentication
}

// NewRemoteTransport creates a RemoteTransport that connects to the given server URL.
func NewRemoteTransport(cfg RemoteTransportConfig) *RemoteTransport {
	return &RemoteTransport{
		baseTransport: newBaseTransport(),
		serverURL:     cfg.ServerURL,
		token:         cfg.Token,
		done:          make(chan struct{}),
		reconnectCh:   make(chan struct{}, 1),
		pending:       make(map[string]chan *rpcResponse),
		eventCh:       make(chan protocol.WSMessage, 256),
		routeSeq:      make(map[remoteRoute]uint64),
	}
}

// ==========================================================================
// Transport interface (Call + Close)
// Satisfies the RPC transport contract used by Backend for all server-side
// method invocations (ListModels, GetSettings, etc.).
// ==========================================================================

// Call sends an RPC request and waits for a response.
// method is the RPC method name. payload is already marshaled JSON (json.RawMessage).
func (t *RemoteTransport) Call(method string, payload json.RawMessage) (json.RawMessage, error) {
	// Lock order: connMu → rpcMu (never reverse, to prevent deadlock).
	t.connMu.Lock()
	if t.conn == nil {
		t.connMu.Unlock()
		return nil, fmt.Errorf("not connected to server")
	}
	id := fmt.Sprintf("rpc-%d", t.rpcCounter.Add(1))
	ch := make(chan *rpcResponse, 1)
	t.rpcMu.Lock()
	t.pending[id] = ch
	t.rpcMu.Unlock()
	req := protocol.WSClientMessage{Type: protocol.MsgTypeRPC, ID: id, Method: method, Params: payload}
	// Set write deadline to avoid blocking indefinitely on dead connections.
	if err := t.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.connMu.Unlock()
		t.rpcMu.Lock()
		delete(t.pending, id)
		t.rpcMu.Unlock()
		return nil, fmt.Errorf("set write deadline for RPC %s: %w", method, err)
	}
	if err := t.conn.WriteJSON(req); err != nil {
		if clearErr := t.conn.SetWriteDeadline(time.Time{}); clearErr != nil {
			log.WithError(clearErr).Debug("Failed to clear RPC write deadline after WriteJSON failure")
		}
		t.connMu.Unlock()
		t.rpcMu.Lock()
		delete(t.pending, id)
		t.rpcMu.Unlock()
		return nil, fmt.Errorf("send RPC %s: %w", method, err)
	}
	if err := t.conn.SetWriteDeadline(time.Time{}); err != nil {
		log.WithError(err).Debug("Failed to clear RPC write deadline")
	}
	t.connMu.Unlock()
	select {
	case resp, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("RPC %s: connection closed", method)
		}
		if resp.Error != "" {
			return nil, fmt.Errorf("RPC %s: %s", method, resp.Error)
		}
		return resp.Result, nil
	case <-time.After(30 * time.Second):
		t.rpcMu.Lock()
		delete(t.pending, id)
		t.rpcMu.Unlock()
		return nil, fmt.Errorf("RPC %s: timeout", method)
	case <-t.done:
		t.rpcMu.Lock()
		delete(t.pending, id)
		t.rpcMu.Unlock()
		return nil, fmt.Errorf("RPC %s: backend stopped", method)
	}
}

// EventCh returns the channel for raw WS messages, used by Client.eventLoop.
func (t *RemoteTransport) EventCh() chan protocol.WSMessage {
	return t.eventCh
}

// Close stops the WebSocket connection.
func (t *RemoteTransport) Close() error {
	t.Stop()
	return nil
}

// handleRPCResponse dispatches an incoming RPC response to the waiting caller.
func (t *RemoteTransport) handleRPCResponse(msg *protocol.WSMessage) {
	if msg.ID == "" {
		return
	}
	t.rpcMu.Lock()
	ch, ok := t.pending[msg.ID]
	if ok {
		delete(t.pending, msg.ID)
	}
	t.rpcMu.Unlock()
	if ok {
		ch <- &rpcResponse{
			ID:     msg.ID,
			Result: msg.Result,
			Error:  msg.Error,
		}
	}
}

// ==========================================================================
// AgentRunner interface (Start + Stop + Run)
// Manages the transport lifecycle: establish connection, run goroutines,
// and block until context cancellation.
// ==========================================================================

// Start connects to the remote server via WebSocket and starts background goroutines.
func (t *RemoteTransport) Start(ctx context.Context) error {
	if err := t.connect(ctx); err != nil {
		return fmt.Errorf("connect to %s: %w", t.serverURL, err)
	}
	go t.readPump(ctx)
	go t.reconnectLoop(ctx)
	go t.pingLoop(ctx)
	return nil
}

// Stop closes the WebSocket connection and unblocks all pending RPC calls.
func (t *RemoteTransport) Stop() {
	t.closeOnce.Do(func() {
		close(t.done)
		t.connMu.Lock()
		if t.conn != nil {
			closeWebSocketGracefully(t.conn, "client shutdown")
			t.conn = nil
		}
		t.connMu.Unlock()
		// Unblock all pending RPC calls (non-blocking write, consistent with readPump)
		t.rpcMu.Lock()
		for id, ch := range t.pending {
			select {
			case ch <- &rpcResponse{Error: "connection closed"}:
			default:
			}
			delete(t.pending, id)
		}
		t.rpcMu.Unlock()
	})
}

// Run blocks until the context is cancelled.
func (t *RemoteTransport) Run(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// ==========================================================================
// EventRouter interface (SendMessage + BindChat + Subscribe + ConnState)
// Handles outbound event routing and inbound message dispatch.
// Subscribe is inherited from baseTransport.
// ==========================================================================

// SendMessage sends a user message to the remote server via WebSocket.
func (t *RemoteTransport) SendMessage(msg protocol.InboundMessage) error {
	var writeErr error
	t.connMu.Lock()
	if t.conn == nil {
		t.connMu.Unlock()
		return fmt.Errorf("not connected to server")
	}
	conn := t.conn
	if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.connMu.Unlock()
		return fmt.Errorf("set write deadline: %w", err)
	}
	msgType := "message"
	// /stop 是 /cancel 的别名（飞书 CoT「停止生成」按钮发 "/Stop" 消息）——
	// 与 agent.Run 的入站拦截用同一谓词，见 isCancelCommand。
	if isCancelCommand(msg.Content) {
		msgType = "cancel"
	}
	outMsg := protocol.WSClientMessage{
		Type:       msgType,
		Content:    msg.Content,
		Channel:    msg.Channel,
		ChatID:     msg.ChatID,
		SenderID:   msg.SenderID,
		SenderName: msg.SenderName,
		ChatType:   msg.ChatType,
	}
	writeErr = conn.WriteJSON(outMsg)
	if writeErr != nil {
		// Closing unblocks the read pump before the connection pointer is lost.
		_ = conn.Close()
		t.conn = nil
	} else if err := conn.SetWriteDeadline(time.Time{}); err != nil {
		log.WithError(err).Debug("Failed to clear SendMessage write deadline")
	}
	t.connMu.Unlock()

	if writeErr != nil {
		select {
		case t.reconnectCh <- struct{}{}:
		default:
		}
		t.setConnState("disconnected")
	}
	return writeErr
}

// BindChat registers this connection to receive events for chatID.
// Must be called after connect() with the business chatID (e.g. "/home/user").
func (t *RemoteTransport) BindChat(chatID string) error {
	t.connMu.Lock()
	defer t.connMu.Unlock()
	route := remoteRoute{channel: "cli", chatID: chatID}
	t.routeMu.Lock()
	t.activeRoute = route
	t.routeMu.Unlock()
	if t.conn == nil {
		return fmt.Errorf("not connected to server")
	}
	subMsg := t.subscriptionForRoute(route)
	conn := t.conn
	if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return fmt.Errorf("set write deadline: %w", err)
	}
	defer func() {
		if err := conn.SetWriteDeadline(time.Time{}); err != nil {
			log.WithError(err).Debug("Failed to clear BindChat write deadline")
		}
	}()
	if err := conn.WriteJSON(subMsg); err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}
	// A successfully written subscription may reach the server even when its
	// sync acknowledgement is lost. Retain a zero cursor so reconnect requests
	// replay from the beginning instead of creating a fresh subscription.
	t.routeMu.Lock()
	if _, ok := t.routeSeq[route]; !ok {
		t.routeSeq[route] = 0
	}
	t.routeMu.Unlock()
	return nil
}

// ConnState returns the current connection state string.
func (t *RemoteTransport) ConnState() string {
	t.connMu.Lock()
	defer t.connMu.Unlock()
	return t.connState
}

// ShareEventBase sets the baseTransport used for local event dispatch.
// When set, emitLocal uses this instead of the embedded baseTransport,
// bridging events from the transport to Client's subscriber base.
func (t *RemoteTransport) ShareEventBase(base *baseTransport) {
	t.eventBase = base
}

// emitLocal dispatches a transport event to the correct subscriber base.
// Uses the shared eventBase when available, otherwise falls back to the
// embedded baseTransport.
func (t *RemoteTransport) emitLocal(ctx context.Context, event protocol.TransportEvent) {
	if t.eventBase != nil {
		t.eventBase.emit(ctx, event)
	} else {
		t.emit(ctx, event)
	}
}

// setConnState updates connState and emits a protocol event if state changed.
func (t *RemoteTransport) setConnState(state string) {
	t.connMu.Lock()
	prev := t.connState
	t.connState = state
	t.connMu.Unlock()
	if prev != state {
		t.emitLocal(context.Background(), protocol.ConnStateEvent{State: state})
	}
}

// IsRemote returns true — the agent loop runs on the server.
func (t *RemoteTransport) IsRemote() bool { return true }

// ServerURL returns the configured server URL for display purposes.
func (t *RemoteTransport) ServerURL() string { return t.serverURL }

// ==========================================================================
// CallbackRegistry interface (SetTUIControlHandler + WireCallbacks)
// These methods satisfy Client callback requirements.
// WireCallbacks is no-op for remote transport —
// the server wires these directly on the Agent.
// ==========================================================================

// SetTUIControlHandler registers the TUI control request handler for remote mode.
// This is an RPC-style request-response mechanism (not fire-and-forget).
func (t *RemoteTransport) SetTUIControlHandler(cb func(action string, params map[string]string) (map[string]string, error)) {
	t.tuiControlReqCb = cb
}

// WireCallbacks is noop for remote transport — server.go wires these directly on Agent.
func (t *RemoteTransport) WireCallbacks(
	func(msg channel.OutboundMsg) (string, error),
	func(name string) (channel.Channel, bool),
	bus.MessageSender,
	func(name string, runFn bus.RunFn) error,
	func(name string),
) {
}

// ==========================================================================
// WebSocket connection management (internal)
// connect, readPump, pingLoop, reconnectLoop — the low-level WS plumbing.
// ==========================================================================

// connect establishes a WebSocket connection to the server.
func (t *RemoteTransport) connect(ctx context.Context) error {
	u, err := url.Parse(t.serverURL)
	if err != nil {
		return fmt.Errorf("invalid server URL: %w", err)
	}
	switch u.Scheme {
	case "", "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	}
	wsPath := u.Path
	if wsPath == "" || wsPath == "/" {
		wsPath = "/ws"
	}
	u.Path = wsPath
	q := u.Query()
	q.Set("client_type", "cli")
	if t.token != "" {
		q.Set("token", t.token)
	}
	u.RawQuery = q.Encode()
	wsURL := u.String()
	logURL := *u
	logURL.User = nil
	logURL.RawQuery = ""
	log.WithField("url", logURL.String()).Info("Connecting to remote xbot server...")
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	conn, resp, err := dialer.DialContext(ctx, wsURL, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("WS dial: %w", err)
	}

	// Set up pong handler to detect server liveness.
	// Server sends pings every 30s; pong handler resets read deadline.
	conn.SetPongHandler(func(_ string) error {
		return conn.SetReadDeadline(time.Now().Add(120 * time.Second))
	})
	// Initial read deadline — if no data (including pongs) in 120s, connection is dead.
	if err := conn.SetReadDeadline(time.Now().Add(120 * time.Second)); err != nil {
		_ = conn.Close()
		return fmt.Errorf("set read deadline: %w", err)
	}

	// Atomically replace the connection and restore the active route before
	// releasing connMu. No replay is requested until a route has been bound.
	t.connMu.Lock()
	// Stop() may have completed while this dial was blocked (the dial happens
	// outside connMu). Nobody owns the transport anymore — closing the fresh
	// connection here is the ONLY chance to release its fd, and publishing it
	// would leak the connection plus emit a ghost ReconnectEvent after Stop.
	select {
	case <-t.done:
		t.connMu.Unlock()
		_ = conn.Close()
		return fmt.Errorf("transport stopped during dial")
	default:
	}
	old := t.conn
	t.conn = conn
	t.routeMu.Lock()
	route := t.activeRoute
	t.routeMu.Unlock()
	if route.chatID != "" {
		if err := conn.WriteJSON(t.subscriptionForRoute(route)); err != nil {
			t.conn = nil
			t.connMu.Unlock()
			_ = conn.Close()
			return fmt.Errorf("restore subscription: %w", err)
		}
	}
	t.connMu.Unlock()
	if old != nil {
		closeWebSocketGracefully(old, "reconnecting")
	}
	log.Info("Connected to remote xbot server")
	t.setConnState("connected")

	return nil
}

// closeWebSocketGracefully sends a normal close frame with a short deadline and closes conn.
func closeWebSocketGracefully(conn *websocket.Conn, reason string) {
	if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		log.WithError(err).Debug("Failed to set WebSocket close deadline")
	}
	if err := conn.WriteMessage(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, reason)); err != nil {
		log.WithError(err).Debug("Failed to write WebSocket close frame")
	}
	if err := conn.Close(); err != nil {
		log.WithError(err).Debug("Failed to close WebSocket connection")
	}
}

func (t *RemoteTransport) subscriptionForRoute(route remoteRoute) protocol.WSClientMessage {
	t.routeMu.Lock()
	lastSeq, resume := t.routeSeq[route]
	t.routeMu.Unlock()
	return protocol.WSClientMessage{
		Type:    protocol.MsgTypeSubscribe,
		Channel: route.channel,
		ChatID:  route.chatID,
		LastSeq: lastSeq,
		Resume:  resume,
	}
}

// readPump reads messages from the WebSocket connection and dispatches them.
func (t *RemoteTransport) readPump(ctx context.Context) {
	for {
		select {
		case <-t.done:
			return
		case <-ctx.Done():
			return
		default:
		}
		t.connMu.Lock()
		conn := t.conn
		t.connMu.Unlock()
		if conn == nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		_, raw, err := conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure) {
				log.WithError(err).Warn("WS connection lost (read error)")
			} else {
				log.WithError(err).Info("WS connection closed")
			}
			// Unblock all pending RPC callers so they don't hang until timeout.
			t.rpcMu.Lock()
			for id, ch := range t.pending {
				select {
				case ch <- &rpcResponse{Error: "connection lost"}:
				default:
				}
				delete(t.pending, id)
			}
			t.rpcMu.Unlock()
			// Clear conn so subsequent Call() returns immediately instead of
			// blocking for 30s on a dead connection (freezes BubbleTea event loop).
			// Only clear if this readPump still owns the connection — connect()
			// may have replaced t.conn with a new one while we were waiting.
			// Relies on identity comparison (t.conn == conn): connect() MUST
			// create a new *websocket.Conn object each time. Connection pool
			// reuse would break this guard and cause the new connection to be
			// cleared by a stale readPump.
			var emitDisconnected bool
			t.connMu.Lock()
			if t.conn == conn {
				t.conn = nil
				select {
				case t.reconnectCh <- struct{}{}:
				default:
				}
				emitDisconnected = true
			}
			t.connMu.Unlock()
			if emitDisconnected {
				t.setConnState("disconnected")
			}
			return
		}
		var msg protocol.WSMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.WithError(err).Debug("Invalid WS message from server")
			continue
		}
		// RPC responses are handled inline (match pending callers).
		// TUI control requests need WS write-back, handled inline.
		// All other events are forwarded to Client.eventLoop via eventCh.
		switch msg.Type {
		case protocol.MsgTypeRPCResponse:
			t.handleRPCResponse(&msg)
		case protocol.MsgTypeSync:
			t.recordRouteCursor(msg)
		case protocol.MsgTypeTUIControlReq:
			t.handleTUIControlRequest(ctx, &msg)
		default:
			select {
			case t.eventCh <- msg:
				t.recordRouteCursor(msg)
			case <-ctx.Done():
				return
			}
		}
	}
}

func (t *RemoteTransport) recordRouteCursor(msg protocol.WSMessage) {
	if msg.Seq == 0 && msg.Type != protocol.MsgTypeSync {
		return
	}
	route := remoteRoute{channel: msg.RouteChannel, chatID: msg.RouteChatID}
	if route.channel == "" || route.chatID == "" {
		t.routeMu.Lock()
		route = t.activeRoute
		t.routeMu.Unlock()
	}
	if route.channel == "" || route.chatID == "" {
		return
	}
	t.routeMu.Lock()
	if msg.Type == protocol.MsgTypeSync {
		// Sync is the server's authoritative high-water mark. It may decrease
		// after a server restart or replay-stream reset.
		t.routeSeq[route] = msg.Seq
	} else if previous, ok := t.routeSeq[route]; !ok || msg.Seq > previous {
		t.routeSeq[route] = msg.Seq
	}
	t.routeMu.Unlock()
}

// handleTUIControlRequest processes a server-initiated TUI control request.
func (t *RemoteTransport) handleTUIControlRequest(ctx context.Context, msg *protocol.WSMessage) {
	// Process in goroutine so readPump stays responsive — required for RPC calls within handlers.
	if t.tuiControlReqCb != nil && msg.TUIControl != nil {
		reqID := msg.ID
		action := msg.TUIControl.Action
		params := msg.TUIControl.Params
		// Pin the connection this request arrived on — a late response must
		// not be written to a NEW connection (the old one may be the one the
		// server expects the reply on, and after a reconnect the new
		// connection's server-side has no matching pending request).
		t.connMu.Lock()
		pinnedConn := t.conn
		t.connMu.Unlock()
		go func() {
			result, err := t.tuiControlReqCb(action, params)
			// Stop() completed while the callback was running — drop the
			// response; the transport is no longer owned by anyone.
			select {
			case <-t.done:
				return
			default:
			}
			resp := protocol.WSClientMessage{
				Type: protocol.MsgTypeTUIControlResp,
				ID:   reqID,
				TUIControl: &protocol.TUIControlPayload{
					Action: action,
				},
			}
			if err != nil {
				resp.TUIControl.Error = err.Error()
			} else {
				resp.TUIControl.Result = result
			}
			t.connMu.Lock()
			// Connection drifted (reconnect/Stop replaced it) — the pending
			// request belonged to the pinned connection; writing to a
			// different connection corrupts the new one's request/response
			// matching.
			if t.conn != nil && t.conn == pinnedConn {
				if writeErr := t.conn.WriteJSON(resp); writeErr != nil {
					log.WithError(writeErr).Debug("Failed to send tui_control_resp")
				}
			}
			t.connMu.Unlock()
		}()
	}
	// Forward TUI control event to Client.eventLoop
	if msg.TUIControl != nil {
		select {
		case t.eventCh <- protocol.WSMessage{Type: protocol.MsgTypeTUIControlReq, TUIControl: msg.TUIControl}:
		default:
		}
	}
}

// pingLoop sends WebSocket pings every 25 seconds.
// The server sends pings every 30s and expects pongs within 60s.
// Client pings prevent the server's read deadline from expiring.
func (t *RemoteTransport) pingLoop(ctx context.Context) {
	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-t.done:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			t.sendPing()
		}
	}
}

// sendPing sends a WebSocket ping frame to the server.
// On write failure, it triggers a reconnect — the connection is dead even
// if readPump hasn't detected it yet (e.g. server died without closing TCP).
func (t *RemoteTransport) sendPing() {
	var pingFailed bool
	t.connMu.Lock()
	if t.conn != nil {
		if err := t.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second)); err != nil {
			log.WithError(err).Warn("WS ping failed, connection dead")
			_ = t.conn.Close()
			t.conn = nil
			pingFailed = true
		}
	}
	t.connMu.Unlock()

	if pingFailed {
		select {
		case t.reconnectCh <- struct{}{}:
		default:
		}
		t.setConnState("disconnected")
	}
}

// maxReconnectDelay caps the exponential reconnect backoff (1s → 2s → 4s …
// → 60s). A fixed 1s retry loop hammered a down server and its own logs.
const maxReconnectDelay = 60 * time.Second

// nextReconnectDelay doubles the reconnect delay, capped at maxReconnectDelay.
func nextReconnectDelay(cur time.Duration) time.Duration {
	next := cur * 2
	if next > maxReconnectDelay {
		return maxReconnectDelay
	}
	return next
}

// reconnectLoop handles reconnection with exponential backoff (1s doubling
// up to 60s) and event replay. The backoff resets after a successful connect.
func (t *RemoteTransport) reconnectLoop(ctx context.Context) {
	for {
		select {
		case <-t.done:
			return
		case <-ctx.Done():
			return
		case <-t.reconnectCh:
			t.setConnState("reconnecting")
			consecutiveFailures := 0
			delay := time.Second
			for {
				select {
				case <-t.done:
					return
				case <-ctx.Done():
					return
				default:
				}
				log.WithField("delay", delay).Info("Reconnecting to server...")
				timer := time.NewTimer(delay)
				select {
				case <-t.done:
					timer.Stop()
					return
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				if err := t.connect(ctx); err != nil {
					consecutiveFailures++
					log.WithError(err).Warn("Reconnect failed")
					// Notify user after every 3 failures via emit.
					if consecutiveFailures%3 == 0 {
						t.emitLocal(ctx, protocol.OutboundEvent{
							Channel: "cli",
							ChatID:  "remote",
							Content: fmt.Sprintf("Connection lost, reconnecting (attempt %d)...", consecutiveFailures),
						})
					}
					// Retry with exponential backoff: delay doubles on each
					// consecutive failure, capped at maxReconnectDelay (60s).
					delay = nextReconnectDelay(delay)
					continue
				}
				log.Info("Reconnected to server")
				consecutiveFailures = 0
				// Start readPump BEFORE emitting ReconnectEvent, so the new
				// reader is ready to receive RPC responses (BindChat etc.).
				go t.readPump(ctx)
				t.emitLocal(ctx, protocol.ReconnectEvent{})
				break
			}
		}
	}
}
