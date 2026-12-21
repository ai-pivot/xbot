package hooks

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	log "xbot/logger"
)

// maxAsyncHookTimeout bounds every async hook handler's context. Async hooks
// detach from the caller's cancellation (WithoutCancel), which also strips
// every deadline — without this cap a hook def with Timeout: 3600 (or a
// stuck command) hangs the goroutine forever.
const maxAsyncHookTimeout = 10 * time.Minute

// ---------------------------------------------------------------------------
// Manager — central hook lifecycle coordinator
// ---------------------------------------------------------------------------

// Manager loads hook configurations, matches events to handlers, and executes
// them to produce a single aggregated Decision.
type Manager struct {
	mu            sync.RWMutex
	config        *HookConfig
	layers        []*ConfigLayer
	executors     map[string]Executor
	builtins      []*CallbackHook
	approvalState *ApprovalState
	xbotHome      string
	projectDir    string
}

// SetApprovalState wires the interactive approval handler used when any
// PreToolUse hook returns Decision.Action == hooks.Ask.
func (m *Manager) SetApprovalState(state *ApprovalState) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.approvalState = state
	m.mu.Unlock()
}

// ApprovalState returns the configured ApprovalState (may be nil).
func (m *Manager) ApprovalState() *ApprovalState {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.approvalState
}

// NewManager creates a Manager by loading hook configurations from the
// standard layer locations. Default executors for "command" and "http" types
// are registered automatically. The "mcp_tool" executor must be injected via
// RegisterExecutor after creation.
func NewManager(xbotHome, projectDir string) (*Manager, error) {
	layers, config, err := LoadHooksConfig(xbotHome, projectDir)
	if err != nil {
		return nil, fmt.Errorf("load hooks config: %w", err)
	}

	m := newManagerWithConfig(layers, config, xbotHome, projectDir)
	return m, nil
}

// NewEmptyManager returns a Manager with NO hooks loaded but every default
// executor registered, so it is safe to call from a degraded start-up path.
//
// 为什么需要它：hooks.json 语法/结构错误时 NewManager 返回 (nil, err)，而调用方
// agent.New() 原先只打一条 WARN 再"重试"——同一个函数、同一份输入，必然同样
// 失败 —— 于是 hookManager 为 nil，紧接着 RegisterBuiltin 就 nil deref panic。
// 实测触发方式：hooks.json 写成 {"hooks":[]}（数组无法反序列化成
// map[string][]EventGroup），进程退出码 2。
//
// 配置坏了应该只让 hooks 失效，不该让整个 agent 起不来。
func NewEmptyManager(xbotHome, projectDir string) *Manager {
	return newManagerWithConfig(nil, &HookConfig{Hooks: make(map[string][]EventGroup)}, xbotHome, projectDir)
}

// newManagerWithConfig 是唯一的构造实现，两个入口共用，避免默认执行器
// 注册逻辑在两条路径上漂移。
func newManagerWithConfig(layers []*ConfigLayer, config *HookConfig, xbotHome, projectDir string) *Manager {
	m := &Manager{
		config:     config,
		layers:     layers,
		executors:  make(map[string]Executor),
		builtins:   make([]*CallbackHook, 0),
		xbotHome:   xbotHome,
		projectDir: projectDir,
	}
	// Register default executors.
	m.executors["command"] = NewCommandExecutor(xbotHome, projectDir)
	m.executors["http"] = NewHTTPExecutor()
	return m
}

// ---------------------------------------------------------------------------
// Public API
// ---------------------------------------------------------------------------

// RegisterBuiltin adds an in-process callback hook. All builtins fire for
// every event; use the callback function to filter internally.
func (m *Manager) RegisterBuiltin(hook *CallbackHook) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.builtins = append(m.builtins, hook)
}

// RegisterExecutor adds or replaces an executor backend.
func (m *Manager) RegisterExecutor(executor Executor) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.executors[executor.Type()] = executor
}

// GetBuiltin returns the builtin callback hook with the given name, or nil.
func (m *Manager) GetBuiltin(name string) *CallbackHook {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, b := range m.builtins {
		if b.Name == name {
			return b
		}
	}
	return nil
}

// ReloadConfig re-reads hook configuration files and replaces the active
// configuration. Executors and builtins are preserved.
func (m *Manager) ReloadConfig() error {
	layers, config, err := LoadHooksConfig(m.xbotHome, m.projectDir)
	if err != nil {
		return fmt.Errorf("reload hooks config: %w", err)
	}

	m.mu.Lock()
	m.layers = layers
	m.config = config
	m.mu.Unlock()

	return nil
}

// Emit dispatches the given event to all matching handlers and returns an
// aggregated Decision.
//
// Handler collection order:
//  1. Builtins (Go callbacks) — always match the current event.
//  2. Configured hooks — matched by event name → EventGroup matcher → per-hook
//     if-condition.
//
// Execution rules:
//   - At most 10 handlers per event (excess is truncated with a warning).
//   - Total timeout: 60 s.
//   - async handlers run in the background; their results do not participate
//     in the aggregation.
//   - command-type handlers are skipped when EnableCommandHooks is false.
//
// Decision aggregation priority: deny > defer > ask > allow.

// hookEntry represents a matched handler to execute.
type hookEntry struct {
	builtin *CallbackHook
	def     *HookDef
}

func (m *Manager) Emit(ctx context.Context, event Event) (*Decision, error) {
	eventName := event.EventName()

	// Collect all matching handlers.
	m.mu.RLock()
	builtins := make([]hookEntry, 0, len(m.builtins))
	configHandlers := make([]hookEntry, 0, 16)

	// 1. Builtins — always match and are never truncated against user hooks.
	for _, b := range m.builtins {
		builtins = append(builtins, hookEntry{builtin: b})
	}

	// 2. Config hooks — match by event name, matcher, and if-condition.
	groups := m.config.Hooks[eventName]
	for gi := range groups {
		group := &groups[gi]
		matcher := NewMatcher(group.Matcher)
		if !matcher.Match(event) {
			continue
		}
		for hi := range group.Hooks {
			def := &group.Hooks[hi]
			if !matcher.SetIf(def.If).MatchIf(event) {
				continue
			}
			configHandlers = append(configHandlers, hookEntry{def: def})
		}
	}

	// Capture config flag for command check while holding the read lock.
	commandEnabled := m.config.EnableCommandHooks
	m.mu.RUnlock()

	// Cap configured external hooks separately (never let in-process builtins
	// push user security guards off the cap).
	const maxConfigHandlers = 20
	if len(configHandlers) > maxConfigHandlers {
		log.Warnf("hooks: event %s matched %d configured handlers, truncating to %d", eventName, len(configHandlers), maxConfigHandlers)
		configHandlers = configHandlers[:maxConfigHandlers]
	}

	handlers := make([]hookEntry, 0, len(builtins)+len(configHandlers))
	handlers = append(handlers, builtins...)
	handlers = append(handlers, configHandlers...)

	// No handlers → allow immediately.
	if len(handlers) == 0 {
		return &Decision{Action: Allow}, nil
	}

	// Apply total timeout.
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	// Execute handlers and collect decisions.
	var decisions []*Decision
	for _, h := range handlers {
		decision := m.executeHandler(ctx, h, event, commandEnabled)
		if decision != nil {
			decisions = append(decisions, decision)
		}
	}

	if len(decisions) == 0 {
		return &Decision{Action: Allow}, nil
	}

	return aggregateDecisions(decisions), nil
}

// executeHandler runs a single handler with panic recovery.
// Returns nil for async handlers or handlers that should be skipped.
func (m *Manager) executeHandler(ctx context.Context, h hookEntry, event Event, commandEnabled bool) (decision *Decision) {
	// Recover from panics — a hook must never crash the agent.
	defer func() {
		if r := recover(); r != nil {
			name := "<unknown>"
			switch {
			case h.builtin != nil:
				name = "builtin:" + h.builtin.Name
			case h.def != nil:
				name = h.def.Type + ":" + h.def.Command
			}
			log.Errorf("hooks: handler %q panicked: %v — skipping", name, r)
			decision = nil // treat as skipped (Defer)
		}
	}()

	// Callback handler.
	if h.builtin != nil {
		result, err := h.builtin.Fn(ctx, event)
		if err != nil {
			log.Errorf("hooks: builtin %q error: %v", h.builtin.Name, err)
			return nil
		}
		return resultToDecision(result)
	}

	def := h.def

	// Command handler — check enabled flag.
	if def.Type == "command" && !commandEnabled {
		log.Debug("hooks: skipping command handler (EnableCommandHooks=false)")
		return nil
	}

	// Async handler — fire and forget with independent context.
	// WithoutCancel detaches from the caller's cancellation, which also
	// removes EVERY deadline — a hook def with Timeout: 3600 (or a stuck
	// command) would hang the goroutine forever. Bound the async context
	// with a hard cap instead.
	if def.Async {
		go func(d *HookDef) {
			defer func() {
				if r := recover(); r != nil {
					log.Errorf("hooks: async %s handler panicked: %v", d.Type, r)
				}
			}()
			asyncCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), maxAsyncHookTimeout)
			defer cancel()
			exec := m.getExecutor(d.Type)
			if exec == nil {
				log.Errorf("hooks: no executor for type %q", d.Type)
				return
			}
			_, err := exec.Execute(asyncCtx, d, event)
			if err != nil {
				log.Errorf("hooks: async %s handler error: %v", d.Type, err)
			}
		}(def)
		return nil
	}

	// Sync handler.
	exec := m.getExecutor(def.Type)
	if exec == nil {
		log.Errorf("hooks: no executor for type %q", def.Type)
		return nil
	}
	result, err := exec.Execute(ctx, def, event)
	if err != nil {
		log.Errorf("hooks: %s handler error: %v", def.Type, err)
		return nil
	}
	return resultToDecision(result)
}

// ---------------------------------------------------------------------------
// Internal helpers
// ---------------------------------------------------------------------------

// getExecutor returns the executor for the given type (read-locked).
func (m *Manager) getExecutor(handlerType string) Executor {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.executors[handlerType]
}

// resultToDecision converts a raw executor Result into a Decision.
func resultToDecision(r *Result) *Decision {
	if r == nil {
		return &Decision{Action: Allow}
	}
	return &Decision{
		Action:       ParseAction(r.Decision),
		Reason:       r.Reason,
		UpdatedInput: r.UpdatedInput,
		Context:      r.Context,
	}
}

// aggregateDecisions merges multiple decisions into one.
// Priority: deny > defer > ask > allow.
// Reason values are concatenated with "; ".
// UpdatedInput takes the first non-nil value.
// Context values are concatenated with newlines.
func aggregateDecisions(decisions []*Decision) *Decision {
	if len(decisions) == 0 {
		return &Decision{Action: Allow}
	}

	result := &Decision{Action: Allow}
	var reasons []string
	var contexts []string

	for _, d := range decisions {
		// Priority ordering: deny(1) > defer(3) > ask(2) > allow(0).
		switch {
		case d.Action == Deny:
			result.Action = Deny
		case d.Action == Defer && result.Action != Deny:
			result.Action = Defer
		case d.Action == Ask && result.Action != Deny && result.Action != Defer:
			result.Action = Ask
		case d.Action == Allow && result.Action == Allow:
			// keep allow
		}

		if d.Reason != "" {
			reasons = append(reasons, d.Reason)
		}
		if result.UpdatedInput == nil && d.UpdatedInput != nil {
			result.UpdatedInput = d.UpdatedInput
		}
		if d.Context != "" {
			contexts = append(contexts, d.Context)
		}
	}

	if len(reasons) > 0 {
		result.Reason = strings.Join(reasons, "; ")
	}
	if len(contexts) > 0 {
		result.Context = strings.Join(contexts, "\n")
	}

	return result
}
