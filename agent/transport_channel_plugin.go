package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"xbot/channel"
	"xbot/plugin"
	"xbot/protocol"
	"xbot/tools"

	log "xbot/logger"
)

// ---------------------------------------------------------------------------
// ChannelPluginTransport — bidirectional JSON-RPC over stdin/stdout
//
// Wraps a plugin process's stdin/stdout pipes as a full-duplex JSON-RPC
// channel. The plugin acts as a full RPC client (like remote CLI over WS),
// receiving WSMessage events from xbot and sending RPC requests to xbot.
//
// Protocol (identical to WS):
//   - Plugin → xbot (RPC request):  {"id":"1","method":"send_inbound","params":{...}}
//   - Plugin → xbot (RPC response): {"id":"1","result":{...}}  (for xbot→plugin calls)
//   - xbot → Plugin (event push):   {"type":"progress","progress":{...}}
//   - xbot → Plugin (RPC request):  {"id":"2","method":"channel_send","params":{...}}
//   - xbot → Plugin (RPC response): {"id":"2","result":"ok"}  (for plugin's requests)
// ---------------------------------------------------------------------------

// ChannelPluginTransport manages bidirectional JSON-RPC with a plugin process.
// It implements channel.Channel for registration in the Dispatcher,
// channel.ProgressSender and channel.SessionStateSender for event push,
// and channel.UserMessageInjector for background message injection.
type ChannelPluginTransport struct {
	name    string
	process processIO

	// RPC dispatch: plugin→xbot requests are dispatched through this function.
	dispatch func(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error)

	// Event push: WSMessage events are written to plugin stdin.
	eventCh chan protocol.WSMessage

	// xbot→plugin RPC: pending calls from xbot to the plugin.
	pending   map[string]chan *rpcResponse
	pendingMu sync.Mutex
	rpcID     atomic.Int64

	// Registry for channel-scoped tool registration.
	// When the channel process declares tools via "channel_tools" message,
	// they are registered here with RegisterForChannel(name, bridge).
	registry *tools.Registry

	// registeredTools tracks (channel → toolName) registered by THIS plugin's
	// most recent channel_tools declaration, for precise hot-update cleanup.
	// (Tools may be registered to multiple channels via decl.Channels; a plain
	// UnregisterChannelTools(ownChannel) would leak tools in other channels.)
	registeredTools   map[string]map[string]bool
	registeredToolsMu sync.Mutex

	// Channel-specific system prompt provider.
	// When the channel process sends a "channel_prompt" message,
	// the system parts are stored here and injected into agent sessions
	// for this channel via ChannelPromptMiddleware.
	channelPromptProvider *channelPluginPromptProvider

	// Callback invoked when the channel process sends a "channel_prompt" message.
	// Allows the caller (server/main) to register the prompt provider with the Agent.
	onChannelPrompt func(provider ChannelPromptProvider)

	// Callback invoked when the channel process sends a "web_ui" message with
	// web UI component declarations. The caller stores them in the Agent's
	// WebUIRegistry and triggers a widget push to web clients.
	onChannelUI func(decls []plugin.WebUIComponent)

	// Lifecycle
	writeMu   sync.Mutex // serializes writes to stdin (Call + PushEvent)
	closeCh   chan struct{}
	closeOnce sync.Once
}

// processIO abstracts the stdin/stdout pair of a plugin process.
// This allows testing with mock pipes.
type processIO interface {
	stdinWrite(v any) error
	stdoutRead() (json.RawMessage, error)
	close() error
}

// stdioPipes wraps os pipes from exec.Cmd.
type stdioPipes struct {
	stdin  io.Writer
	stdout io.Reader
	enc    *json.Encoder
	dec    *json.Decoder
}

func newStdioPipes(stdin io.Writer, stdout io.Reader) *stdioPipes {
	return &stdioPipes{
		stdin:  stdin,
		stdout: stdout,
		enc:    json.NewEncoder(stdin),
		dec:    json.NewDecoder(stdout),
	}
}

func (p *stdioPipes) stdinWrite(v any) error {
	return p.enc.Encode(v)
}

func (p *stdioPipes) stdoutRead() (json.RawMessage, error) {
	var raw json.RawMessage
	if err := p.dec.Decode(&raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func (p *stdioPipes) close() error {
	var firstErr error
	if closer, ok := p.stdin.(io.Closer); ok {
		if err := closer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if closer, ok := p.stdout.(io.Closer); ok {
		if err := closer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ChannelPluginTransportConfig holds configuration for creating a ChannelPluginTransport.
type ChannelPluginTransportConfig struct {
	// Name is the channel name (from ChannelProviderDecl.Name).
	Name string

	// Stdin is the write end of the plugin's stdin pipe.
	Stdin io.Writer

	// Stdout is the read end of the plugin's stdout pipe.
	Stdout io.Reader

	// Dispatch is the RPC dispatch function for plugin→xbot calls.
	// Typically RPCTable.Dispatch wrapped with context injection.
	Dispatch func(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error)

	// EventCh receives WSMessage events that should be pushed to the plugin.
	// The transport reads from this channel and writes to the plugin's stdin.
	EventCh chan protocol.WSMessage

	// Registry is used to register channel-scoped tools when the channel
	// process declares them via "channel_tools" message. May be nil if
	// channel tool registration is not needed.
	Registry *tools.Registry

	// OnChannelPrompt is called when the channel process sends a "channel_prompt"
	// declaration. The caller should register the provider with the Agent via
	// AddChannelPromptProvider. Optional: may be nil.
	OnChannelPrompt func(provider ChannelPromptProvider)

	// OnChannelUI is called when the channel process sends a "web_ui"
	// declaration with web UI components. The caller stores them in the
	// Agent's WebUIRegistry. Optional: may be nil.
	OnChannelUI func(decls []plugin.WebUIComponent)
}

// NewChannelPluginTransport creates a new ChannelPluginTransport from config.
func NewChannelPluginTransport(cfg ChannelPluginTransportConfig) *ChannelPluginTransport {
	t := &ChannelPluginTransport{
		name:     cfg.Name,
		process:  newStdioPipes(cfg.Stdin, cfg.Stdout),
		dispatch: cfg.Dispatch,
		eventCh:  cfg.EventCh,
		registry: cfg.Registry,
		pending:  make(map[string]chan *rpcResponse),
		closeCh:  make(chan struct{}),

		// Initialize the prompt provider; plugin can update it via channel_prompt message later.
		channelPromptProvider: newChannelPluginPromptProvider(cfg.Name),
		onChannelPrompt:       cfg.OnChannelPrompt,
		onChannelUI:           cfg.OnChannelUI,
	}
	return t
}

// NewChannelPluginTransportWithIO creates a ChannelPluginTransport with a custom processIO
// (for testing).
func NewChannelPluginTransportWithIO(name string, pio processIO, dispatch func(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error), eventCh chan protocol.WSMessage) *ChannelPluginTransport {
	return &ChannelPluginTransport{
		name:                  name,
		process:               pio,
		dispatch:              dispatch,
		eventCh:               eventCh,
		pending:               make(map[string]chan *rpcResponse),
		closeCh:               make(chan struct{}),
		channelPromptProvider: newChannelPluginPromptProvider(name),
	}
}

// EventCh returns the event channel for pushing WSMessage events to the plugin.
func (t *ChannelPluginTransport) EventCh() chan protocol.WSMessage {
	return t.eventCh
}

// ---------------------------------------------------------------------------
// Transport-like methods: xbot→plugin RPC calls
// ---------------------------------------------------------------------------

// Call sends an RPC request from xbot to the plugin and waits for the response.
// Used for server→plugin calls (e.g., channel_send equivalent).
func (t *ChannelPluginTransport) Call(method string, payload json.RawMessage) (json.RawMessage, error) {
	id := fmt.Sprintf("srv-%d", t.rpcID.Add(1))
	ch := make(chan *rpcResponse, 1)

	t.pendingMu.Lock()
	t.pending[id] = ch
	t.pendingMu.Unlock()

	req := protocol.WSClientMessage{
		Type:   protocol.MsgTypeRPC,
		ID:     id,
		Method: method,
		Params: payload,
	}

	t.writeMu.Lock()
	err := t.process.stdinWrite(req)
	t.writeMu.Unlock()

	if err != nil {
		t.pendingMu.Lock()
		delete(t.pending, id)
		t.pendingMu.Unlock()
		return nil, fmt.Errorf("channel plugin transport: write RPC %s: %w", method, err)
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("channel plugin transport: RPC %s: connection closed", method)
		}
		if resp.Error != "" {
			return nil, fmt.Errorf("channel plugin transport: RPC %s: %s", method, resp.Error)
		}
		return resp.Result, nil
	case <-time.After(30 * time.Second):
		t.pendingMu.Lock()
		delete(t.pending, id)
		t.pendingMu.Unlock()
		return nil, fmt.Errorf("channel plugin transport: RPC %s: timeout", method)
	case <-t.closeCh:
		t.pendingMu.Lock()
		delete(t.pending, id)
		t.pendingMu.Unlock()
		return nil, fmt.Errorf("channel plugin transport: RPC %s: transport closed", method)
	}
}

// PushEvent writes a WSMessage event to the plugin's stdin.
// Used for progress, stream_content, session state, etc.
func (t *ChannelPluginTransport) PushEvent(msg protocol.WSMessage) error {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	return t.process.stdinWrite(msg)
}

// ---------------------------------------------------------------------------
// channel.Channel interface
// ---------------------------------------------------------------------------

// compile-time checks
var (
	_ channel.Channel             = (*ChannelPluginTransport)(nil)
	_ channel.ProgressSender      = (*ChannelPluginTransport)(nil)
	_ channel.SessionStateSender  = (*ChannelPluginTransport)(nil)
	_ channel.UserMessageInjector = (*ChannelPluginTransport)(nil)
	_ plugin.ChannelToolExecutor  = (*ChannelPluginTransport)(nil) // has Call() method
)

func (t *ChannelPluginTransport) Name() string                                    { return t.name }
func (t *ChannelPluginTransport) SetChatID(string)                                {}
func (t *ChannelPluginTransport) SetSendInboundFn(func(channel.InboundMsg) error) {}

func (t *ChannelPluginTransport) Start() error {
	go t.eventPushLoop()
	return nil
}

func (t *ChannelPluginTransport) Stop() {
	t.closeOnce.Do(func() {
		close(t.closeCh)
		// Unblock all pending RPC callers.
		t.pendingMu.Lock()
		for id, ch := range t.pending {
			select {
			case ch <- &rpcResponse{Error: "transport closed"}:
			default:
			}
			delete(t.pending, id)
		}
		t.pendingMu.Unlock()

		// Clean up channel-scoped tools registered by this transport.
		if t.registry != nil {
			t.registry.UnregisterChannelTools(t.name)
		}
	})
}

// Send implements channel.Channel.Send.
// Converts the OutboundMsg to a WSMessage and pushes it to the plugin.
func (t *ChannelPluginTransport) Send(msg channel.OutboundMsg) (string, error) {
	meta := msg.Metadata
	if meta == nil {
		meta = make(map[string]string)
	}
	// Send is only called for final outbound messages (LLM reply, tool results, etc.)
	// Intermediate progress/stream events come through SendProgress/SendStreamContent.
	meta["is_final"] = "true"
	wsMsg := protocol.WSMessage{
		Type:     protocol.MsgTypeText,
		Content:  msg.Content,
		ChatID:   msg.ChatID,
		Channel:  msg.Channel,
		Metadata: meta,
	}
	if err := t.PushEvent(wsMsg); err != nil {
		return "", fmt.Errorf("grpc transport send: %w", err)
	}
	return "", nil
}

// ---------------------------------------------------------------------------
// channel.ProgressSender interface
// ---------------------------------------------------------------------------

func (t *ChannelPluginTransport) SendProgress(chatID string, payload *protocol.ProgressEvent) {
	msg := protocol.WSMessage{
		Type:     protocol.MsgTypeProgress,
		ChatID:   chatID,
		Progress: payload,
	}
	if err := t.PushEvent(msg); err != nil {
		log.WithField("channel", t.name).WithError(err).Warn("Failed to push progress event")
	}
}

func (t *ChannelPluginTransport) SendStreamContent(chatID, content, reasoning string) {
	msg := protocol.WSMessage{
		Type:    protocol.MsgTypeStreamContent,
		ChatID:  chatID,
		Content: content,
	}
	if reasoning != "" {
		msg.Progress = &protocol.ProgressEvent{
			ReasoningStreamContent: reasoning,
		}
	}
	if err := t.PushEvent(msg); err != nil {
		log.WithField("channel", t.name).WithError(err).Warn("Failed to push stream content")
	}
}

// ---------------------------------------------------------------------------
// channel.SessionStateSender interface
// ---------------------------------------------------------------------------

func (t *ChannelPluginTransport) SendSessionState(ev protocol.SessionEvent) {
	msg := protocol.WSMessage{
		Type:    protocol.MsgTypeSession,
		Session: &ev,
	}
	if err := t.PushEvent(msg); err != nil {
		log.WithField("channel", t.name).WithError(err).Warn("Failed to push session state")
	}
}

// ---------------------------------------------------------------------------
// channel.UserMessageInjector interface
// ---------------------------------------------------------------------------

func (t *ChannelPluginTransport) InjectUserMessage(chatID, content string) {
	msg := protocol.WSMessage{
		Type:    protocol.MsgTypeInjectUser,
		ChatID:  chatID,
		Content: content,
	}
	if err := t.PushEvent(msg); err != nil {
		log.WithField("channel", t.name).WithError(err).Warn("Failed to inject user message")
	}
}

// ---------------------------------------------------------------------------
// Close / Run lifecycle
// ---------------------------------------------------------------------------

// Close stops the transport and releases resources.
func (t *ChannelPluginTransport) Close() error {
	t.Stop()
	return t.process.close()
}

// Run starts the readLoop that reads JSON-RPC from the plugin's stdout.
// Blocks until the context is cancelled or the plugin stdout is closed.
func (t *ChannelPluginTransport) Run(ctx context.Context) {
	t.readLoop(ctx)
}

// ---------------------------------------------------------------------------
// Internal: readLoop, eventPushLoop, response dispatch
// ---------------------------------------------------------------------------

// readLoop reads JSON lines from plugin stdout and routes them:
//   - RPC response (has "id" + "result"/"error", no "method") → deliver to pending Call
//   - RPC request (has "id" + "method") → dispatch via RPCTable, write response back
func (t *ChannelPluginTransport) readLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.closeCh:
			return
		default:
		}

		line, err := t.process.stdoutRead()
		if err != nil {
			if ctx.Err() != nil {
				return // normal shutdown
			}
			log.WithField("channel", t.name).WithError(err).Info("Plugin stdout closed")
			// Fail any pending call from xbot→plugin.
			t.pendingMu.Lock()
			for id, ch := range t.pending {
				select {
				case ch <- &rpcResponse{Error: "plugin stdout closed"}:
				default:
				}
				delete(t.pending, id)
			}
			t.pendingMu.Unlock()
			return
		}

		t.handleIncoming(line)
	}
}

// handleIncoming routes an incoming JSON message from the plugin.
func (t *ChannelPluginTransport) handleIncoming(raw json.RawMessage) {
	// Peek at the message to determine type.
	var peek struct {
		ID     string          `json:"id"`
		Method string          `json:"method"`
		Type   string          `json:"type"`
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	if err := json.Unmarshal(raw, &peek); err != nil {
		log.WithField("channel", t.name).WithError(err).Warn("Failed to parse plugin message")
		return
	}

	// Channel tool declaration (type-based, no id/method)
	if peek.Type == protocol.MsgTypeChannelTools {
		t.handleChannelTools(raw)
		return
	}

	// Channel prompt declaration (type-based, no id/method)
	if peek.Type == protocol.MsgTypeChannelPrompt {
		t.handleChannelPrompt(raw)
		return
	}

	// Web UI component declaration (type-based, no id/method)
	if peek.Type == protocol.MsgTypeWebUI {
		t.handleChannelUI(raw)
		return
	}

	if peek.Method != "" {
		// RPC request from plugin → dispatch to RPCTable
		t.handlePluginRPC(peek.ID, peek.Method, raw)
	} else if peek.ID != "" {
		// RPC response from plugin → deliver to pending xbot→plugin call
		t.handlePluginResponse(peek.ID, peek.Result, peek.Error)
	}
	// else: unknown message type, ignore
}

// handleChannelTools processes a "channel_tools" declaration from the channel
// process. It registers each declared tool into the Registry with
// RegisterForChannel, allowing the agent to discover and call them.
// Each tool may declare explicit `channels` (e.g. a genui plugin registering
// display_html to "web"); tools without `channels` register to the plugin's
// own channel name (t.name).
// Sending a new "channel_tools" message replaces the previous set (hot-update).
func (t *ChannelPluginTransport) handleChannelTools(raw json.RawMessage) {
	if t.registry == nil {
		return
	}

	var msg struct {
		Tools []plugin.ChannelToolDecl `json:"tools"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		log.WithField("channel", t.name).WithError(err).Warn("Failed to parse channel_tools message")
		return
	}

	// Hot-update: clear tools from this plugin's PREVIOUS declaration (precise
	// per-channel per-tool cleanup — tools may have been registered to multiple
	// channels via decl.Channels, and we must not clobber other plugins' tools).
	t.registeredToolsMu.Lock()
	for ch, names := range t.registeredTools {
		for name := range names {
			if t.registry != nil {
				t.registry.UnregisterChannelTool(ch, name)
			}
		}
	}
	t.registeredTools = make(map[string]map[string]bool)
	t.registeredToolsMu.Unlock()

	for _, decl := range msg.Tools {
		bridge := plugin.NewChannelToolBridge(decl, t) // t implements ChannelToolExecutor via Call()
		channels := decl.Channels
		if len(channels) == 0 {
			channels = []string{t.name}
		}
		for _, ch := range channels {
			t.registry.RegisterForChannel(ch, bridge)
			t.registeredToolsMu.Lock()
			if t.registeredTools[ch] == nil {
				t.registeredTools[ch] = make(map[string]bool)
			}
			t.registeredTools[ch][decl.Name] = true
			t.registeredToolsMu.Unlock()
		}
	}

	log.WithField("channel", t.name).WithField("count", len(msg.Tools)).Info("Channel tools registered")
}

// handleChannelPrompt processes a "channel_prompt" declaration from the channel
// process. It stores the system prompt parts and triggers the OnChannelPrompt
// callback to register with the Agent.
// Sending a new "channel_prompt" message replaces the previous prompt (hot-update).
func (t *ChannelPluginTransport) handleChannelPrompt(raw json.RawMessage) {
	var msg struct {
		SystemParts map[string]string `json:"system_parts"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		log.WithField("channel", t.name).WithError(err).Warn("Failed to parse channel_prompt message")
		return
	}

	// Store the prompt parts in the thread-safe provider.
	t.channelPromptProvider.setSystemParts(msg.SystemParts)

	// Notify the caller to register with the Agent.
	if t.onChannelPrompt != nil {
		t.onChannelPrompt(t.channelPromptProvider)
	}

	log.WithField("channel", t.name).WithField("parts", len(msg.SystemParts)).Info("Channel prompt registered")
}

// handleChannelUI processes a "web_ui" declaration from the channel process.
// It stores the declared web UI components and invokes the OnChannelUI callback
// so the caller can register them with the Agent's WebUIRegistry.
// Sending a new "web_ui" message replaces the previous set (hot-update).
func (t *ChannelPluginTransport) handleChannelUI(raw json.RawMessage) {
	var msg struct {
		UI []plugin.WebUIComponent `json:"ui"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		log.WithField("channel", t.name).WithError(err).Warn("Failed to parse web_ui message")
		return
	}
	if t.onChannelUI != nil {
		t.onChannelUI(msg.UI)
	}
	log.WithField("channel", t.name).WithField("count", len(msg.UI)).Info("Channel web UI registered")
}

// ChannelPromptProvider returns the ChannelPromptProvider for this transport.
// The returned provider initially returns nil prompt (until the plugin sends
// a channel_prompt message). Callers can register it with the Agent via
// AddChannelPromptProvider to have channel-specific prompts injected.
func (t *ChannelPluginTransport) ChannelPromptProvider() ChannelPromptProvider {
	return t.channelPromptProvider
}

// handlePluginRPC dispatches an RPC request from the plugin to xbot's RPCTable.
func (t *ChannelPluginTransport) handlePluginRPC(id, method string, raw json.RawMessage) {
	// Extract params from the raw message.
	var req struct {
		Params json.RawMessage `json:"params"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			t.writeRPCResponse(id, nil, fmt.Sprintf("invalid RPC payload: %v", err))
			return
		}
	}

	if t.dispatch == nil {
		t.writeRPCResponse(id, nil, "no dispatch function")
		return
	}

	ctx := context.Background()
	result, err := t.dispatch(ctx, method, req.Params)
	if err != nil {
		t.writeRPCResponse(id, nil, err.Error())
		return
	}
	t.writeRPCResponse(id, result, "")
}

// handlePluginResponse delivers a response from the plugin to a pending xbot→plugin call.
func (t *ChannelPluginTransport) handlePluginResponse(id string, result json.RawMessage, errMsg string) {
	t.pendingMu.Lock()
	ch, ok := t.pending[id]
	if ok {
		delete(t.pending, id)
	}
	t.pendingMu.Unlock()

	if ok {
		select {
		case ch <- &rpcResponse{ID: id, Result: result, Error: errMsg}:
		default:
		}
	}
}

// writeRPCResponse writes an RPC response back to the plugin's stdin.
func (t *ChannelPluginTransport) writeRPCResponse(id string, result json.RawMessage, errMsg string) {
	resp := rpcResponse{
		Type:   protocol.MsgTypeRPCResponse,
		ID:     id,
		Result: result,
		Error:  errMsg,
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if err := t.process.stdinWrite(resp); err != nil {
		log.WithField("channel", t.name).WithError(err).Warn("Failed to write RPC response")
	}
}

// eventPushLoop reads from eventCh and pushes WSMessage events to the plugin.
func (t *ChannelPluginTransport) eventPushLoop() {
	for {
		select {
		case <-t.closeCh:
			return
		case msg, ok := <-t.eventCh:
			if !ok {
				return
			}
			if err := t.PushEvent(msg); err != nil {
				log.WithField("channel", t.name).WithError(err).Warn("Failed to push event")
			}
		}
	}
}
