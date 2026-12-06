package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	log "xbot/logger"
)

// ---------------------------------------------------------------------------
// Native Runtime — in-process Go plugins (registered via Register())
// ---------------------------------------------------------------------------

// NativeRuntime creates plugins that run in-process.
type NativeRuntime struct {
	registry map[string]Plugin
}

// NewNativeRuntime creates a native runtime.
func NewNativeRuntime() *NativeRuntime {
	return &NativeRuntime{
		registry: make(map[string]Plugin),
	}
}

// RegisterPlugin adds a Go plugin instance to the native runtime.
func (nr *NativeRuntime) RegisterPlugin(p Plugin) {
	nr.registry[p.Manifest().ID] = p
}

// Create returns the pre-registered plugin or an error.
func (nr *NativeRuntime) Create(manifest *PluginManifest, dir string) (Plugin, error) {
	if p, ok := nr.registry[manifest.ID]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("native plugin %s not registered", manifest.ID)
}

// ---------------------------------------------------------------------------
// gRPC Runtime — external process plugins (Phase 2: bidirectional multiplexer)
// ---------------------------------------------------------------------------

// pendingCall tracks an in-flight request waiting for its response.
type pendingCall struct {
	done chan struct{}
	resp *PluginResponse
	err  error
}

// InboundHandler processes asynchronous messages pushed by the plugin process.
// Registered via StdioPluginProcess.SetInboundHandler.
type InboundHandler func(msg *PluginInbound)

// StdioPluginProcess manages an external plugin process communicating via
// JSON-over-stdin/stdout protocol with bidirectional multiplexing.
//
// Phase 2 architecture:
//   - A single readLoop goroutine reads all stdout lines from the plugin.
//   - Lines with "method" field are inbound messages → routed to InboundHandler.
//   - Lines with "result"/"error" (no "method") are responses → routed to pending Call().
//   - Call() writes a request and waits on a pendingCall channel; readLoop delivers.
//
// This allows plugins to push channel_inbound messages at any time without polling.
type StdioPluginProcess struct {
	cmd    *exec.Cmd
	stdin  *jsonLineWriter
	stdout *jsonLineReader

	mu      sync.Mutex
	running bool

	// Multiplexer state (protected by muxMu)
	muxMu          sync.Mutex
	pending        *pendingCall   // at most one in-flight call (request-response protocol)
	inboundHandler InboundHandler // called for inbound messages
	onStop         func(err error)
}

// NewStdioRuntime creates a factory for gRPC plugin processes.
func NewStdioRuntime() RuntimeFactory {
	return &stdioRuntimeFactory{}
}

type stdioRuntimeFactory struct{}

func (f *stdioRuntimeFactory) Create(manifest *PluginManifest, dir string) (Plugin, error) {
	if manifest.Entry == "" {
		return nil, fmt.Errorf("stdio plugin %s: entry command is required", manifest.ID)
	}
	return &stdioPlugin{
		manifest: *manifest,
		dir:      dir,
	}, nil
}

// stdioPlugin implements Plugin for external stdio processes.
type stdioPlugin struct {
	manifest        PluginManifest
	dir             string
	process         *StdioPluginProcess
	ChannelProvider *ChannelProviderDecl
}

func (g *stdioPlugin) Manifest() PluginManifest {
	return g.manifest
}

func (g *stdioPlugin) Activate(ctx PluginContext) error {
	proc, err := startPluginProcess(g.manifest.Entry, g.manifest.Executable, g.manifest.Args, g.dir)
	if err != nil {
		return fmt.Errorf("start plugin process: %w", err)
	}
	if impl, ok := ctx.(*pluginContextImpl); ok && impl.pm != nil {
		pm := impl.pm
		pluginID := g.manifest.ID
		proc.onStop = func(stopErr error) {
			pm.markPluginError(pluginID, stopErr)
		}
	}
	g.process = proc

	// Start the bidirectional readLoop before making any calls.
	go proc.readLoop()

	// Send activate command to the external process, carrying the plugin's
	// configuration so the process can read it during setup.
	activateParams := map[string]any{
		"pluginId": g.manifest.ID,
	}
	if cfg, err := ctx.Config(); err == nil && len(cfg) > 0 {
		activateParams["config"] = cfg
	}
	req := &PluginRequest{
		Method: "activate",
		Params: activateParams,
	}
	resp, err := proc.Call(context.Background(), req)
	if err != nil {
		proc.Stop()
		return fmt.Errorf("activate call failed: %w", err)
	}
	if resp.Error != "" {
		proc.Stop()
		return fmt.Errorf("plugin activate error: %s", resp.Error)
	}

	// Subscribe to configuration changes: push config_changed to the process so
	// it can apply the new values at runtime (hot reload). The subscription is
	// released automatically when the plugin is deactivated.
	if err := ctx.OnConfigChanged(func(config map[string]any) {
		if g.process == nil {
			return
		}
		if _, err := g.process.Call(context.Background(), &PluginRequest{
			Method: "config_changed",
			Params: map[string]any{"config": config},
		}); err != nil {
			log.WithField("plugin", g.manifest.ID).Warn("config_changed push failed: ", err)
		}
	}); err != nil {
		proc.Stop()
		return fmt.Errorf("subscribe config changes: %w", err)
	}

	// Register tools from the response
	for _, t := range resp.Tools {
		tool := &remoteTool{
			def:      t,
			pluginID: g.manifest.ID,
			process:  g.process,
		}
		if err := ctx.RegisterTool(tool); err != nil {
			proc.Stop()
			return fmt.Errorf("register remote tool %q: %w", t.Name, err)
		}
	}

	// Register hooks from the response
	for _, h := range resp.Hooks {
		handler := g.makeRemoteHookHandler(h.Event, h.Matcher)
		if err := ctx.OnEvent(HookEvent(h.Event), h.Matcher, handler); err != nil {
			proc.Stop()
			return fmt.Errorf("register remote hook %q: %w", h.Event, err)
		}
	}

	// Register context enrichers from the response
	for _, e := range resp.Enrichers {
		enricher := g.makeRemoteEnricher(e.Name)
		if err := ctx.EnrichContext(e.Name, enricher); err != nil {
			proc.Stop()
			return fmt.Errorf("register remote enricher %q: %w", e.Name, err)
		}
	}

	// If the plugin declares a channel_provider, create a bridge and register it.
	if resp.ChannelProvider != nil {
		cp := resp.ChannelProvider
		if cp.Name == "" {
			proc.Stop()
			return fmt.Errorf("plugin %s: channel_provider missing name", g.manifest.ID)
		}
		g.ChannelProvider = cp

		// Populate entry info from manifest for spawning a separate channel process.
		cp.Entry = g.manifest.Entry
		cp.Executable = g.manifest.Executable
		cp.Args = g.manifest.Args
		cp.Dir = g.dir

		// Create a channel.ChannelProvider via the factory registered by serverapp.
		bridge, err := CreateChannelProvider(cp, proc)
		if err != nil {
			proc.Stop()
			return fmt.Errorf("create stdio channel bridge: %w", err)
		}

		if err := ctx.RegisterChannelProvider(bridge); err != nil {
			proc.Stop()
			return fmt.Errorf("register channel provider %q: %w", cp.Name, err)
		}
	}

	return nil
}

func (g *stdioPlugin) Deactivate(ctx PluginContext) error {
	if g.process == nil {
		return nil
	}
	req := &PluginRequest{Method: "deactivate"}
	if _, err := g.process.Call(context.Background(), req); err != nil {
		log.WithField("plugin", g.manifest.ID).Warn("Deactivate call failed: ", err)
	}
	g.process.Stop()
	g.process = nil
	return nil
}

func (g *stdioPlugin) makeRemoteHookHandler(event, matcher string) HookHandler {
	return func(ctx context.Context, payload *HookPayload) (*HookResult, error) {
		req := &PluginRequest{
			Method: "hook",
			Params: map[string]any{
				"event":     string(payload.Event),
				"toolName":  payload.ToolName,
				"toolInput": payload.ToolInput,
				"sessionId": payload.SessionID,
				"channel":   payload.Channel,
				"chatId":    payload.ChatID,
			},
		}
		resp, err := g.process.Call(ctx, req)
		if err != nil {
			return nil, err
		}
		if resp.HookResult != nil {
			return resp.HookResult, nil
		}
		return &HookResult{Decision: DecisionAllow}, nil
	}
}

// makeRemoteEnricher creates a ContextEnricher that calls the remote plugin process.
func (g *stdioPlugin) makeRemoteEnricher(name string) ContextEnricher {
	return func(ctx context.Context) (string, error) {
		req := &PluginRequest{
			Method: "enrich",
			Params: map[string]any{
				"enricherName": name,
			},
		}
		if g.process == nil {
			// 插件已停用/启动失败 ⇒ 该 enricher 应被视作"无内容"，而不是让整轮失败
			return "", fmt.Errorf("plugin %q enricher %q unavailable: plugin process not started", g.manifest.ID, name)
		}
		resp, err := g.process.Call(ctx, req)
		if err != nil {
			return "", err
		}
		if resp.Error != "" {
			return "", fmt.Errorf("enricher %q error: %s", name, resp.Error)
		}
		return resp.Result, nil
	}
}

// remoteTool implements PluginTool for remote process tools.
type remoteTool struct {
	def      ToolDef
	pluginID string
	process  *StdioPluginProcess
}

func (rt *remoteTool) Definition() ToolDef {
	return rt.def
}

func (rt *remoteTool) Execute(ctx context.Context, input string) (*ToolResult, error) {
	req := &PluginRequest{
		Method: "execute_tool",
		Params: map[string]any{
			"toolName": rt.def.Name,
			"input":    input,
		},
	}
	resp, err := rt.process.Call(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp.Error != "" {
		return NewToolError(resp.Error), nil
	}
	return NewToolResult(resp.Result), nil
}

// ---------------------------------------------------------------------------
// JSON-over-stdio protocol types (exported for serverapp bridge)
// ---------------------------------------------------------------------------

// PluginRequest is a JSON-over-stdio request sent from xbot to the plugin process.
type PluginRequest struct {
	Method string         `json:"method"`
	Params map[string]any `json:"params,omitempty"`
}

// PluginResponse is a JSON-over-stdio response from the plugin process.
// Response lines have "result" or "error" but NO "method" field.
type PluginResponse struct {
	Result     string        `json:"result,omitempty"`
	Error      string        `json:"error,omitempty"`
	Tools      []ToolDef     `json:"tools,omitempty"`
	Hooks      []hookReg     `json:"hooks,omitempty"`
	HookResult *HookResult   `json:"hook_result,omitempty"`
	Enrichers  []enricherReg `json:"enrichers,omitempty"`

	// ChannelProvider declares that this plugin provides a custom channel.
	ChannelProvider *ChannelProviderDecl `json:"channel_provider,omitempty"`
}

// PluginInbound represents an asynchronous message pushed by the plugin.
// Inbound lines have "method" field but NO "result" or "error".
// Currently supported methods:
//   - "channel_inbound": plugin pushes user messages to xbot agent.
type PluginInbound struct {
	Method string         `json:"method"`
	Params map[string]any `json:"params,omitempty"`
}

type hookReg struct {
	Event   string `json:"event"`
	Matcher string `json:"matcher"`
}

type enricherReg struct {
	Name string `json:"name"`
}

// ChannelProviderDecl is the declaration returned by the plugin in its
// activate response to signal that it provides a custom channel.
type ChannelProviderDecl struct {
	Name         string           `json:"name"`
	ConfigSchema []map[string]any `json:"config_schema,omitempty"`

	// Entry info for spawning a separate channel process.
	// Populated by xbot from the plugin manifest during activation.
	Entry      string   `json:"-"` // not serialized to plugin
	Executable string   `json:"-"`
	Args       []string `json:"-"`
	Dir        string   `json:"-"`
}

// GetChannelProviderDecl extracts the channel provider declaration from a stdioPlugin.
func GetChannelProviderDecl(p Plugin) *ChannelProviderDecl {
	gp, ok := p.(*stdioPlugin)
	if !ok {
		return nil
	}
	return gp.ChannelProvider
}

// GetProcess returns the StdioPluginProcess for a stdioPlugin, or nil.
func GetProcess(p Plugin) *StdioPluginProcess {
	if gp, ok := p.(*stdioPlugin); ok {
		return gp.process
	}
	return nil
}

// ---------------------------------------------------------------------------
// Process lifecycle
// ---------------------------------------------------------------------------

// resolvePluginBinary returns the executable path for a manifest entry/executable
// on the given GOOS. Manifest entries are platform-neutral ("./bin/genui-plugin")
// but Windows release tarballs carry the platform-suffixed binary
// ("bin/genui-plugin.exe") — on windows, when the entry has no ".exe" suffix and
// the suffixed sibling exists in the plugin dir, return the suffixed name.
// Relative paths resolve against dir (the child process's working directory).
// The goos parameter is injected for testability; callers pass runtime.GOOS.
func resolvePluginBinary(path, dir, goos string) string {
	if path == "" || goos != "windows" {
		return path
	}
	if filepath.IsAbs(path) || strings.HasSuffix(strings.ToLower(path), ".exe") {
		return path
	}
	// Only bare/relative paths can carry sibling resolution semantics.
	exe := strings.TrimSuffix(path, "/") + ".exe"
	if _, err := os.Stat(filepath.Join(dir, exe)); err == nil {
		return exe
	}
	return path
}

func startPluginProcess(entry, executable string, args []string, dir string) (*StdioPluginProcess, error) {
	var cmd *exec.Cmd
	if executable != "" {
		cmd = exec.Command(resolvePluginBinary(executable, dir, runtime.GOOS), args...)
	} else {
		parts := strings.Fields(entry)
		if len(parts) == 0 {
			return nil, fmt.Errorf("empty entry command")
		}
		parts[0] = resolvePluginBinary(parts[0], dir, runtime.GOOS)
		cmd = exec.Command(parts[0], parts[1:]...)
	}
	cmd.Dir = dir
	cmd.Stderr = os.Stderr

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start process: %w", err)
	}

	return &StdioPluginProcess{
		cmd:     cmd,
		stdin:   &jsonLineWriter{w: stdinPipe},
		stdout:  newJSONLineReader(stdoutPipe),
		running: true,
	}, nil
}

const pluginCallTimeout = 30 * time.Second

// SetInboundHandler registers a callback for asynchronous inbound messages
// from the plugin (e.g., channel_inbound). Must be called before readLoop starts
// or while no readLoop is running (thread-safe via muxMu).
func (p *StdioPluginProcess) SetInboundHandler(handler InboundHandler) {
	p.muxMu.Lock()
	defer p.muxMu.Unlock()
	p.inboundHandler = handler
}

// Call sends a request to the plugin process and waits for the response.
// Thread-safe: only one Call can be in-flight at a time (stdin is sequential).
// The readLoop goroutine delivers the response.
func (p *StdioPluginProcess) Call(ctx context.Context, req *PluginRequest) (*PluginResponse, error) {
	// ⛔ **nil 接收者保护**（用户 2026-10-17 报 panic，栈实锤）：
	//    插件**未启动 / 已停用**时 `stdioPlugin.process` 为 nil，而它的 enricher / hook
	//    **仍留在注册表里** ⇒ 之后每条消息走到这里都会在 `p.mu.Lock()` 上解引用 nil：
	//      plugin.(*StdioPluginProcess).Call → makeRemoteEnricher.func3 → EnricherRegistry.RunAll
	//      → pluginEnricherMiddleware.Process → buildPrompt → processMessage（panic recovered）
	//    ⇒ 该会话的**每一轮**都直接失败。未运行的插件必须**返回错误**（fail-soft），绝不许崩。
	if p == nil {
		return nil, fmt.Errorf("plugin process not started")
	}
	var stopErr error
	defer func() {
		if stopErr != nil && p.onStop != nil {
			p.onStop(stopErr)
		}
	}()
	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.running {
		return nil, fmt.Errorf("plugin process not running")
	}

	// Write request to stdin (under p.mu to serialize writes)
	if err := p.stdin.write(req); err != nil {
		return nil, fmt.Errorf("write request: %w", err)
	}

	// Register pending call for readLoop to deliver response
	pc := &pendingCall{done: make(chan struct{})}

	p.muxMu.Lock()
	p.pending = pc
	p.muxMu.Unlock()

	// Wait for response (delivered by readLoop) or timeout/cancel
	select {
	case <-pc.done:
		return pc.resp, pc.err
	case <-ctx.Done():
		p.clearPending()
		p.stopLocked()
		stopErr = ctx.Err()
		return nil, stopErr
	case <-time.After(pluginCallTimeout):
		p.clearPending()
		p.stopLocked()
		stopErr = fmt.Errorf("plugin call timeout (%v)", pluginCallTimeout)
		return nil, stopErr
	}
}

func (p *StdioPluginProcess) clearPending() {
	p.muxMu.Lock()
	p.pending = nil
	p.muxMu.Unlock()
}

// readLoop is the bidirectional multiplexer. It reads all lines from the
// plugin's stdout and routes them:
//   - Response (has "result"/"error", no "method") → deliver to pending Call()
//   - Inbound (has "method", no "result"/"error")  → deliver to InboundHandler
//
// Runs as a background goroutine, started by Activate().
func (p *StdioPluginProcess) readLoop() {
	for {
		// Read next line from stdout
		line, err := p.stdout.readLine()
		if err != nil {
			// Process exited or error — fail any pending call
			p.muxMu.Lock()
			if p.pending != nil {
				p.pending.err = fmt.Errorf("plugin stdout closed: %w", err)
				close(p.pending.done)
				p.pending = nil
			}
			p.muxMu.Unlock()

			p.mu.Lock()
			if p.running {
				log.WithField("plugin", "stdio").Warn("Plugin stdout closed: ", err)
			}
			p.mu.Unlock()
			return
		}

		// Peek at the line to determine type: response vs inbound
		var peek struct {
			Method string `json:"method"`
			Result string `json:"result"`
			Error  string `json:"error"`
		}
		if jsonErr := json.Unmarshal(line, &peek); jsonErr != nil {
			log.WithField("plugin", "stdio").Warn("Failed to parse plugin stdout line: ", jsonErr)
			continue
		}

		if peek.Method != "" && peek.Result == "" && peek.Error == "" {
			// Inbound message from plugin (e.g., "channel_inbound")
			var inbound PluginInbound
			if err := json.Unmarshal(line, &inbound); err != nil {
				log.WithField("plugin", "stdio").Warn("Failed to parse inbound: ", err)
				continue
			}
			p.muxMu.Lock()
			handler := p.inboundHandler
			p.muxMu.Unlock()
			if handler != nil {
				handler(&inbound)
			}
		} else {
			// Response to a pending Call
			var resp PluginResponse
			if err := json.Unmarshal(line, &resp); err != nil {
				// Still try to deliver as error
				p.muxMu.Lock()
				if p.pending != nil {
					p.pending.err = fmt.Errorf("parse response: %w", err)
					close(p.pending.done)
					p.pending = nil
				}
				p.muxMu.Unlock()
				continue
			}

			p.muxMu.Lock()
			pc := p.pending
			if pc != nil {
				pc.resp = &resp
				close(pc.done)
				p.pending = nil
			}
			p.muxMu.Unlock()
		}
	}
}

// Stop kills the plugin process.
func (p *StdioPluginProcess) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopLocked()
}

// IsRunning returns whether the plugin process is still alive.
func (p *StdioPluginProcess) IsRunning() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running
}

// gracefulStopTimeout is how long Stop waits for the plugin process to exit on
// its own after a "deactivate" notification before force-killing it.
const gracefulStopTimeout = 5 * time.Second

// stopLocked gracefully stops the process without acquiring the lock.
// Caller must hold p.mu.
//
// Unload sequence:
//  1. Send a "deactivate" notification over stdin (the plugin cleans up its
//     resources, e.g. file watchers, and then exits on its own — see
//     protocol.run's deactivate branch).
//  2. Wait up to gracefulStopTimeout for the process to exit.
//  3. Only if it is still alive after the grace period, force-kill it.
//
// This is the hot-reload / plugin-disable path: plugins must get a chance to
// clean up before being terminated. Kill is the last resort, not the default.
func (p *StdioPluginProcess) stopLocked() {
	if !p.running {
		return
	}

	// 1. Notify the plugin to shut down gracefully (best-effort; ignore write
	//    errors — the process may already be gone).
	_ = p.stdin.write(&PluginRequest{Method: "deactivate"})

	// 2. Wait for the process to exit on its own.
	done := make(chan struct{})
	go func() {
		_ = p.cmd.Wait()
		close(done)
	}()

	// 3. Kill only if the grace period expires first.
	select {
	case <-done:
		// Plugin exited cleanly.
	case <-time.After(gracefulStopTimeout):
		_ = p.cmd.Process.Kill()
		<-done
	}
	p.running = false
}
