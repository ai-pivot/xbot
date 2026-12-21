package tools

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"xbot/internal/sessionaddr"
	"xbot/internal/textutil"
	"xbot/llm"
	log "xbot/logger"
)

const (
	defaultTerminalCols        = 120
	defaultTerminalRows        = 36
	minTerminalCols            = 20
	maxTerminalCols            = 500
	minTerminalRows            = 5
	maxTerminalRows            = 200
	defaultStartYieldMS        = 500
	defaultWriteYieldMS        = 500
	defaultReadYieldMS         = 200
	minTerminalYieldMS         = 50
	maxTerminalYieldMS         = 10000
	defaultTerminalBufferBytes = 256 * 1024 // 256 KB ring buffer per session
	maxTerminalReturnBytes     = 32 * 1024  // 32 KB max per-call output returned to LLM
	defaultMaxTerminalSessions = 16
	defaultMaxExitedRetention  = 32
	defaultTerminalIdleTimeout = 30 * time.Minute
	defaultTerminalSweepPeriod = 1 * time.Minute
)

// terminalANSIRe strips OSC, DCS/SOS/PM/APC, CSI (including private modes like
// ?2004h bracketed paste), character-set selections, and common 2-byte ESC codes.
var terminalANSIRe = regexp.MustCompile(
	`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)` +
		`|\x1b[PX^_][^\x1b]*\x1b\\` +
		`|\x1b\[[0-?]*[ -/]*[@-~]` +
		`|\x1b[()*+][0-9A-Za-z]` +
		`|\x1b[=>c78DEHM]`,
)

// defaultTerminalMgr is the shared per-process manager used by &TerminalTool{}.
var (
	defaultTerminalMgrOnce sync.Once
	defaultTerminalMgr     *TerminalManager
)

func getDefaultTerminalManager() *TerminalManager {
	defaultTerminalMgrOnce.Do(func() {
		defaultTerminalMgr = NewTerminalManager()
	})
	return defaultTerminalMgr
}

// TerminalTool provides persistent interactive PTY sessions for running REPLs,
// debuggers, database shells, interactive CLIs, and long-running dev servers.
type TerminalTool struct {
	// Manager optionally overrides the process-global default TerminalManager
	// (useful for isolated unit tests).
	Manager *TerminalManager
}

func (t *TerminalTool) manager() *TerminalManager {
	if t != nil && t.Manager != nil {
		return t.Manager
	}
	return getDefaultTerminalManager()
}

func (t *TerminalTool) Name() string {
	return "Terminal"
}

func (t *TerminalTool) Description() string {
	return `Manage persistent interactive PTY terminal sessions (REPLs like python3/node, debuggers like gdb/dlv, ssh, psql/sqlite3, interactive wizards, or live dev servers).
Unlike Shell (one-shot non-interactive commands), Terminal keeps the process and PTY state alive across multiple tool calls.

Actions (required "action" parameter):
  - "start": Launch a command in a new PTY. Required: command. Optional: cwd, cols (default 120), rows (default 36), yield_ms (default 500, range 50-10000). Returns session_id, alive status, and initial output.
  - "write": Send input to an existing PTY session and return new output. Required: session_id. Optional: input (supports raw strings including \n, plus control key tokens like <ctrl+c>, <ctrl+d>, <ctrl+z>, <enter>, <esc>, <tab>), yield_ms (default 500).
  - "read": Read incremental output produced since the last read/write. Required: session_id. Optional: yield_ms (default 200).
  - "close": Terminate the PTY process group (SIGTERM -> SIGKILL) and release resources. Required: session_id.
  - "list": List active and recently exited PTY sessions with session_id, command, alive status, and idle_seconds.`
}

func (t *TerminalTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		{Name: "action", Type: "string", Description: `Action to perform: "start", "write", "read", "close", or "list"`, Required: true},
		{Name: "command", Type: "string", Description: `Command to start in the PTY (required for action="start")`, Required: false},
		{Name: "session_id", Type: "string", Description: `PTY session ID such as "pty_1" (required for "write", "read", "close")`, Required: false},
		{Name: "input", Type: "string", Description: `Input to write for action="write". Supports raw strings (including \n) and escape tokens: <ctrl+c>, <ctrl+d>, <ctrl+z>, <enter>, <esc>, <tab>, <backspace>.`, Required: false},
		{Name: "cwd", Type: "string", Description: `Working directory for action="start" (defaults to current working directory)`, Required: false},
		{Name: "cols", Type: "integer", Description: `Terminal width in columns for action="start" (default: 120)`, Required: false},
		{Name: "rows", Type: "integer", Description: `Terminal height in rows for action="start" (default: 36)`, Required: false},
		{Name: "yield_ms", Type: "integer", Description: `Milliseconds to wait for output before returning (range 50-10000; default 500 for start/write, 200 for read)`, Required: false},
	}
}

type terminalToolArgs struct {
	Action    string `json:"action"`
	Command   string `json:"command"`
	SessionID string `json:"session_id"`
	Input     string `json:"input"`
	Cwd       string `json:"cwd"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
	YieldMS   int    `json:"yield_ms"`
}

func (t *TerminalTool) Execute(toolCtx *ToolContext, rawInput string) (*ToolResult, error) {
	args, err := parseToolArgs[terminalToolArgs](rawInput)
	if err != nil {
		return nil, err
	}

	action := strings.ToLower(strings.TrimSpace(args.Action))
	if action == "" {
		return nil, fmt.Errorf("action is required (one of: start, write, read, close, list)")
	}

	// Platform support check (Windows stub returns a clear message).
	if !terminalPlatformSupported() {
		return NewErrorResult("Terminal interactive PTY tool is not supported on Windows. Please use the Shell tool instead."), nil
	}

	// Sandbox guard: local PTY must not bypass non-none sandboxes (e.g. docker/remote).
	if shouldUseSandbox(toolCtx) {
		sbName := "sandbox"
		if toolCtx != nil && toolCtx.Sandbox != nil {
			sbName = toolCtx.Sandbox.Name()
		}
		return NewErrorResult(fmt.Sprintf(
			"Terminal interactive PTY tool is only available in local (none) sandbox mode (current sandbox: %q). "+
				"Please use the Shell tool (with background: true for long-running processes) in sandboxed mode.",
			sbName,
		)), nil
	}

	parentCtx := context.Background()
	if toolCtx != nil && toolCtx.Ctx != nil {
		parentCtx = toolCtx.Ctx
	}

	mgr := t.manager()
	owner := terminalOwnerScope(toolCtx)
	switch action {
	case "start":
		return t.execStart(parentCtx, toolCtx, mgr, owner, args)
	case "write":
		return t.execWrite(parentCtx, mgr, owner, args)
	case "read":
		return t.execRead(parentCtx, mgr, owner, args)
	case "close":
		return t.execClose(mgr, owner, args)
	case "list":
		return t.execList(mgr, owner)
	default:
		return nil, fmt.Errorf("unknown action %q (expected one of: start, write, read, close, list)", args.Action)
	}
}

func terminalOwnerScope(ctx *ToolContext) string {
	if ctx == nil {
		return ""
	}
	if k := strings.TrimSpace(ctx.CallerSessionKey); k != "" {
		return k
	}
	if ctx.Channel != "" && ctx.ChatID != "" {
		return sessionaddr.Key(ctx.Channel, ctx.ChatID)
	}
	return ""
}

func (t *TerminalTool) execStart(ctx context.Context, toolCtx *ToolContext, mgr *TerminalManager, owner string, args *terminalToolArgs) (*ToolResult, error) {
	if strings.TrimSpace(args.Command) == "" {
		return nil, fmt.Errorf("command is required for action \"start\"")
	}
	if strings.ContainsRune(args.Command, 0) {
		return nil, fmt.Errorf("command contains NUL byte")
	}

	cwd, err := resolveTerminalCWD(toolCtx, args.Cwd)
	if err != nil {
		return nil, err
	}

	cols := clampInt(args.Cols, defaultTerminalCols, minTerminalCols, maxTerminalCols)
	rows := clampInt(args.Rows, defaultTerminalRows, minTerminalRows, maxTerminalRows)
	yieldDur := clampYieldMS(args.YieldMS, defaultStartYieldMS)

	sess, err := mgr.StartForOwner(owner, args.Command, cwd, cols, rows)
	if err != nil {
		return NewErrorResult(fmt.Sprintf("failed to start terminal session: %v", err)), nil
	}

	sess.waitYield(ctx, yieldDur)
	out, dropped, alive, exitCode := sess.readDelta()
	return NewResult(formatTerminalOutput(sess.id, alive, exitCode, out, dropped)), nil
}

func (t *TerminalTool) execWrite(ctx context.Context, mgr *TerminalManager, owner string, args *terminalToolArgs) (*ToolResult, error) {
	if strings.TrimSpace(args.SessionID) == "" {
		return nil, fmt.Errorf("session_id is required for action \"write\"")
	}
	sess, ok := mgr.GetForOwner(owner, args.SessionID)
	if !ok {
		return NewErrorResult(fmt.Sprintf("terminal session %q not found", args.SessionID)), nil
	}

	if !sess.isAlive() {
		out, dropped, alive, exitCode := sess.readDelta()
		msg := fmt.Sprintf("terminal session %q is no longer running (exit_code: %d)", sess.id, exitCode)
		if out != "" {
			msg += "\n" + formatTerminalOutput(sess.id, alive, exitCode, out, dropped)
		}
		return NewErrorResult(msg), nil
	}

	decoded := decodeTerminalInput(args.Input)
	if len(decoded) > 0 {
		if err := sess.writeInput(decoded); err != nil {
			out, dropped, alive, exitCode := sess.readDelta()
			msg := fmt.Sprintf("write to terminal session %q failed: %v", sess.id, err)
			if out != "" || !alive {
				msg += "\n" + formatTerminalOutput(sess.id, alive, exitCode, out, dropped)
			}
			return NewErrorResult(msg), nil
		}
	} else {
		sess.touch()
	}

	yieldDur := clampYieldMS(args.YieldMS, defaultWriteYieldMS)
	sess.waitYield(ctx, yieldDur)
	out, dropped, alive, exitCode := sess.readDelta()
	return NewResult(formatTerminalOutput(sess.id, alive, exitCode, out, dropped)), nil
}

func (t *TerminalTool) execRead(ctx context.Context, mgr *TerminalManager, owner string, args *terminalToolArgs) (*ToolResult, error) {
	if strings.TrimSpace(args.SessionID) == "" {
		return nil, fmt.Errorf("session_id is required for action \"read\"")
	}
	sess, ok := mgr.GetForOwner(owner, args.SessionID)
	if !ok {
		return NewErrorResult(fmt.Sprintf("terminal session %q not found", args.SessionID)), nil
	}

	sess.touch()
	yieldDur := clampYieldMS(args.YieldMS, defaultReadYieldMS)
	if sess.isAlive() {
		sess.waitYield(ctx, yieldDur)
	}
	out, dropped, alive, exitCode := sess.readDelta()
	return NewResult(formatTerminalOutput(sess.id, alive, exitCode, out, dropped)), nil
}

func (t *TerminalTool) execClose(mgr *TerminalManager, owner string, args *terminalToolArgs) (*ToolResult, error) {
	if strings.TrimSpace(args.SessionID) == "" {
		return nil, fmt.Errorf("session_id is required for action \"close\"")
	}
	exitCode, found := mgr.CloseForOwner(owner, args.SessionID)
	if !found {
		return NewErrorResult(fmt.Sprintf("terminal session %q not found", args.SessionID)), nil
	}
	return NewResult(fmt.Sprintf("Closed terminal session %s (exit_code: %d)", args.SessionID, exitCode)), nil
}

func (t *TerminalTool) execList(mgr *TerminalManager, owner string) (*ToolResult, error) {
	items := mgr.ListForOwner(owner)
	if len(items) == 0 {
		return NewResult("No active or recent terminal sessions."), nil
	}

	var sb strings.Builder
	sb.WriteString("session_id | alive | exit_code | idle_seconds | command\n")
	for _, it := range items {
		exitStr := "-"
		if !it.Alive {
			exitStr = fmt.Sprintf("%d", it.ExitCode)
		}
		cmdPreview := textutil.TruncateBytesWithSuffix(strings.ReplaceAll(it.Command, "\n", " "), 80, "...")
		fmt.Fprintf(&sb, "%s | %t | %s | %d | %s\n", it.SessionID, it.Alive, exitStr, it.IdleSeconds, cmdPreview)
	}
	return NewResult(strings.TrimRight(sb.String(), "\n")), nil
}

// resolveTerminalCWD resolves the working directory for a new PTY session.
// In scoped mode (when WorkspaceRoot/WorkingDir is set without none/remote
// sandbox), explicit cwd values are validated through ResolveWritePath.
func resolveTerminalCWD(ctx *ToolContext, rawCwd string) (string, error) {
	var target string
	var err error

	if strings.TrimSpace(rawCwd) != "" {
		target, err = ResolveWritePath(ctx, strings.TrimSpace(rawCwd))
		if err != nil {
			return "", fmt.Errorf("invalid cwd %q: %w", rawCwd, err)
		}
	} else {
		if ctx != nil {
			switch {
			case ctx.CurrentDir != "":
				target = ctx.CurrentDir
			case ctx.WorkspaceRoot != "":
				target = ctx.WorkspaceRoot
			case ctx.WorkingDir != "":
				target = ctx.WorkingDir
			}
		}
		if target == "" {
			target, err = os.Getwd()
			if err != nil {
				return "", fmt.Errorf("get working directory: %w", err)
			}
		}
		target = filepath.Clean(target)
	}

	info, statErr := os.Stat(target)
	if statErr != nil {
		return "", fmt.Errorf("cwd not found: %s", target)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("cwd is not a directory: %s", target)
	}
	return target, nil
}

func clampInt(val, def, minV, maxV int) int {
	if val <= 0 {
		return def
	}
	if val < minV {
		return minV
	}
	if val > maxV {
		return maxV
	}
	return val
}

func clampYieldMS(val, def int) time.Duration {
	ms := clampInt(val, def, minTerminalYieldMS, maxTerminalYieldMS)
	return time.Duration(ms) * time.Millisecond
}

func formatTerminalOutput(sessionID string, alive bool, exitCode int, output string, dropped int64) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "session_id: %s\n", sessionID)
	fmt.Fprintf(&sb, "alive: %t\n", alive)
	if !alive {
		fmt.Fprintf(&sb, "exit_code: %d\n", exitCode)
	}
	if dropped > 0 {
		fmt.Fprintf(&sb, "[... %d bytes dropped due to ring buffer overflow ...]\n", dropped)
	}
	if output == "" {
		sb.WriteString("output:\n(no new output)")
	} else {
		sb.WriteString("output:\n")
		sb.WriteString(output)
	}
	return sb.String()
}

// ============================================================================
// TerminalManager — manages lifecycle, limits, and idle reaping of PTY sessions
// ============================================================================

// TerminalSessionInfo summarizes a PTY session for action="list".
type TerminalSessionInfo struct {
	SessionID   string
	Command     string
	Alive       bool
	ExitCode    int
	IdleSeconds int64
}

// TerminalManager owns persistent PTY sessions, enforces concurrency limits,
// and reaps idle sessions automatically.
type TerminalManager struct {
	mu          sync.Mutex
	sessions    map[string]*terminalSession
	starting    int
	nextID      atomic.Uint64
	maxActive   int
	idleTimeout time.Duration
	bufferCap   int
	sweepPeriod time.Duration

	reaperOnce sync.Once
	stopReaper chan struct{}
	stopOnce   sync.Once
}

// NewTerminalManager creates a TerminalManager with production defaults.
func NewTerminalManager() *TerminalManager {
	return &TerminalManager{
		sessions:    make(map[string]*terminalSession),
		maxActive:   defaultMaxTerminalSessions,
		idleTimeout: defaultTerminalIdleTimeout,
		bufferCap:   defaultTerminalBufferBytes,
		sweepPeriod: defaultTerminalSweepPeriod,
		stopReaper:  make(chan struct{}),
	}
}

func (m *TerminalManager) ensureReaper() {
	m.reaperOnce.Do(func() {
		period := m.sweepPeriod
		if period <= 0 {
			period = defaultTerminalSweepPeriod
		}
		go func() {
			ticker := time.NewTicker(period)
			defer ticker.Stop()
			for {
				select {
				case <-m.stopReaper:
					return
				case <-ticker.C:
					m.SweepIdle()
				}
			}
		}()
	})
}

// Start creates and launches a new interactive PTY session (unscoped owner).
func (m *TerminalManager) Start(command, cwd string, cols, rows int) (*terminalSession, error) {
	return m.StartForOwner("", command, cwd, cols, rows)
}

// StartForOwner creates and launches a new interactive PTY session scoped to owner.
func (m *TerminalManager) StartForOwner(owner, command, cwd string, cols, rows int) (*terminalSession, error) {
	m.ensureReaper()
	m.SweepIdle()

	m.mu.Lock()
	active := 0
	for _, s := range m.sessions {
		if s.isAlive() {
			active++
		}
	}
	maxActive := m.maxActive
	if maxActive <= 0 {
		maxActive = defaultMaxTerminalSessions
	}
	if active+m.starting >= maxActive {
		m.mu.Unlock()
		return nil, fmt.Errorf("maximum active terminal sessions reached (%d); close unused sessions first", maxActive)
	}
	m.starting++
	m.mu.Unlock()

	proc, err := startPTYProcess(command, cwd, cols, rows)
	if err != nil {
		m.mu.Lock()
		m.starting--
		m.mu.Unlock()
		return nil, err
	}

	id := fmt.Sprintf("pty_%d", m.nextID.Add(1))
	bufCap := m.bufferCap
	if bufCap <= 0 {
		bufCap = defaultTerminalBufferBytes
	}

	now := time.Now()
	sess := &terminalSession{
		id:         id,
		owner:      owner,
		command:    command,
		proc:       proc,
		ring:       newTerminalRingBuffer(bufCap),
		alive:      true,
		createdAt:  now,
		lastUsed:   now,
		exitedCh:   make(chan struct{}),
		readerDone: make(chan struct{}),
	}

	go sess.readLoop()
	go sess.waitLoop()

	m.mu.Lock()
	m.starting--
	m.sessions[id] = sess
	m.trimExitedLocked()
	m.mu.Unlock()

	return sess, nil
}

func ownerAllowed(sessionOwner, callerOwner string) bool {
	if callerOwner == "" || sessionOwner == "" {
		return sessionOwner == callerOwner
	}
	return sessionOwner == callerOwner
}

// Get retrieves a session by ID (unscoped).
func (m *TerminalManager) Get(id string) (*terminalSession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	return s, ok
}

// GetForOwner retrieves a session by ID only if it belongs to owner.
func (m *TerminalManager) GetForOwner(owner, id string) (*terminalSession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok || !ownerAllowed(s.owner, owner) {
		return nil, false
	}
	return s, true
}

// Close terminates a session and removes it from the manager (unscoped).
func (m *TerminalManager) Close(id string) (int, bool) {
	return m.CloseForOwner("", id)
}

// CloseForOwner terminates a session only if it belongs to owner (empty owner closes any for admin/tests).
func (m *TerminalManager) CloseForOwner(owner, id string) (int, bool) {
	m.mu.Lock()
	s, ok := m.sessions[id]
	if ok && owner != "" && s.owner != owner {
		m.mu.Unlock()
		return -1, false
	}
	if ok {
		delete(m.sessions, id)
	}
	m.mu.Unlock()

	if !ok {
		return -1, false
	}
	s.close()
	_, exitCode := s.status()
	return exitCode, true
}

// List returns all active and recently exited sessions sorted by session ID.
func (m *TerminalManager) List() []TerminalSessionInfo {
	return m.ListForOwner("")
}

// ListForOwner returns active and recently exited sessions visible to owner.
func (m *TerminalManager) ListForOwner(owner string) []TerminalSessionInfo {
	m.SweepIdle()

	m.mu.Lock()
	snapshot := make([]*terminalSession, 0, len(m.sessions))
	for _, s := range m.sessions {
		if owner != "" && s.owner != owner {
			continue
		}
		snapshot = append(snapshot, s)
	}
	m.mu.Unlock()

	now := time.Now()
	out := make([]TerminalSessionInfo, 0, len(snapshot))
	for _, s := range snapshot {
		alive, exitCode := s.status()
		idle := int64(now.Sub(s.lastUsedAt()).Seconds())
		if idle < 0 {
			idle = 0
		}
		out = append(out, TerminalSessionInfo{
			SessionID:   s.id,
			Command:     s.command,
			Alive:       alive,
			ExitCode:    exitCode,
			IdleSeconds: idle,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].SessionID < out[j].SessionID
	})
	return out
}

// SweepIdle terminates and removes any sessions idle longer than idleTimeout.
func (m *TerminalManager) SweepIdle() {
	timeout := m.idleTimeout
	if timeout <= 0 {
		timeout = defaultTerminalIdleTimeout
	}
	now := time.Now()

	var toClose []*terminalSession
	m.mu.Lock()
	for id, s := range m.sessions {
		if now.Sub(s.lastUsedAt()) >= timeout {
			delete(m.sessions, id)
			toClose = append(toClose, s)
		}
	}
	m.mu.Unlock()

	for _, s := range toClose {
		log.WithField("session_id", s.id).Debug("Reaping idle terminal PTY session")
		s.close()
	}
}

// CloseAll stops the background reaper and closes all managed sessions.
func (m *TerminalManager) CloseAll() {
	m.stopOnce.Do(func() {
		close(m.stopReaper)
	})

	m.mu.Lock()
	all := make([]*terminalSession, 0, len(m.sessions))
	for id, s := range m.sessions {
		delete(m.sessions, id)
		all = append(all, s)
	}
	m.mu.Unlock()

	for _, s := range all {
		s.close()
	}
}

func (m *TerminalManager) trimExitedLocked() {
	var exited []*terminalSession
	for _, s := range m.sessions {
		if !s.isAlive() {
			exited = append(exited, s)
		}
	}
	if len(exited) <= defaultMaxExitedRetention {
		return
	}
	sort.Slice(exited, func(i, j int) bool {
		return exited[i].lastUsedAt().Before(exited[j].lastUsedAt())
	})
	drop := len(exited) - defaultMaxExitedRetention
	for i := 0; i < drop; i++ {
		delete(m.sessions, exited[i].id)
	}
}

// ============================================================================
// terminalSession — single PTY process + async reader + bounded ring buffer
// ============================================================================

type terminalSession struct {
	id        string
	owner     string
	command   string
	proc      *ptyProcess
	ring      *terminalRingBuffer
	createdAt time.Time

	writeMu sync.Mutex // serializes writes to the PTY master fd

	stateMu  sync.Mutex
	alive    bool
	exitCode int
	lastUsed time.Time

	closeOnce  sync.Once
	exitedCh   chan struct{}
	readerDone chan struct{}
}

func (s *terminalSession) readLoop() {
	defer func() {
		ptyProcessCloseFD(s.proc)
		close(s.readerDone)
	}()

	buf := make([]byte, 4096)
	for {
		n, err := ptyProcessRead(s.proc, buf)
		if n > 0 {
			s.ring.Write(buf[:n])
		}
		if err != nil {
			// On Linux, PTY master returns EIO once the slave side closes.
			return
		}
	}
}

func (s *terminalSession) waitLoop() {
	code, _ := ptyProcessWait(s.proc)
	s.stateMu.Lock()
	s.alive = false
	s.exitCode = code
	s.stateMu.Unlock()
	close(s.exitedCh)
}

func (s *terminalSession) touch() {
	s.stateMu.Lock()
	s.lastUsed = time.Now()
	s.stateMu.Unlock()
}

func (s *terminalSession) lastUsedAt() time.Time {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.lastUsed
}

func (s *terminalSession) isAlive() bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.alive
}

func (s *terminalSession) status() (alive bool, exitCode int) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.alive, s.exitCode
}

func (s *terminalSession) writeInput(data []byte) error {
	s.touch()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if !s.isAlive() {
		return fmt.Errorf("process has already exited")
	}
	_, err := ptyProcessWrite(s.proc, data)
	return err
}

// waitYield waits up to dur for output to accumulate, returning early if the
// child exits and its output reader finishes draining, or if ctx is cancelled.
func (s *terminalSession) waitYield(ctx context.Context, dur time.Duration) {
	timer := time.NewTimer(dur)
	defer timer.Stop()

	select {
	case <-ctx.Done():
	case <-timer.C:
	case <-s.exitedCh:
		// Give the reader goroutine a short window to drain the final bytes
		// sitting in the kernel PTY buffer after process exit.
		drainTimer := time.NewTimer(200 * time.Millisecond)
		defer drainTimer.Stop()
		select {
		case <-s.readerDone:
		case <-drainTimer.C:
		case <-ctx.Done():
		}
	}
}

func (s *terminalSession) readDelta() (cleaned string, dropped int64, alive bool, exitCode int) {
	s.touch()
	raw, dropped := s.ring.ReadDelta()
	alive, exitCode = s.status()
	if len(raw) == 0 {
		return "", dropped, alive, exitCode
	}
	cleaned = cleanTerminalOutput(string(raw))
	if len(cleaned) > maxTerminalReturnBytes {
		totalBytes := len(cleaned)
		cleaned = fmt.Sprintf("[... output truncated to last %d of %d bytes ...]\n%s",
			maxTerminalReturnBytes, totalBytes, TruncateTailPreview(cleaned, maxTerminalReturnBytes))
	}
	return cleaned, dropped, alive, exitCode
}

func (s *terminalSession) close() {
	s.closeOnce.Do(func() {
		stopPTYProcess(s.proc, s.exitedCh)
		select {
		case <-s.readerDone:
		case <-time.After(1 * time.Second):
		}
	})
}

// ============================================================================
// terminalRingBuffer — thread-safe bounded circular buffer with read offset
// ============================================================================

type terminalRingBuffer struct {
	mu      sync.Mutex
	data    []byte
	cap     int
	head    int   // index of oldest valid byte in data
	size    int   // number of valid bytes currently stored (<= cap)
	totalW  int64 // cumulative bytes ever written
	readPos int64 // cumulative byte offset already consumed by ReadDelta
}

func newTerminalRingBuffer(capacity int) *terminalRingBuffer {
	if capacity <= 0 {
		capacity = defaultTerminalBufferBytes
	}
	return &terminalRingBuffer{
		data: make([]byte, capacity),
		cap:  capacity,
	}
}

func (rb *terminalRingBuffer) Write(p []byte) {
	if len(p) == 0 {
		return
	}
	rb.mu.Lock()
	defer rb.mu.Unlock()

	n := len(p)
	if n >= rb.cap {
		copy(rb.data, p[n-rb.cap:])
		rb.head = 0
		rb.size = rb.cap
		rb.totalW += int64(n)
		return
	}

	writePos := (rb.head + rb.size) % rb.cap
	first := copy(rb.data[writePos:], p)
	if first < n {
		copy(rb.data, p[first:])
	}

	if rb.size+n > rb.cap {
		overflow := rb.size + n - rb.cap
		rb.head = (rb.head + overflow) % rb.cap
		rb.size = rb.cap
	} else {
		rb.size += n
	}
	rb.totalW += int64(n)
}

// ReadDelta returns all unread bytes since the last ReadDelta call, along with
// the number of unread bytes dropped if the buffer wrapped before being read.
func (rb *terminalRingBuffer) ReadDelta() ([]byte, int64) {
	rb.mu.Lock()
	defer rb.mu.Unlock()

	oldest := rb.totalW - int64(rb.size)
	var dropped int64
	if rb.readPos < oldest {
		dropped = oldest - rb.readPos
		rb.readPos = oldest
	}

	unread := int(rb.totalW - rb.readPos)
	if unread <= 0 {
		return nil, dropped
	}

	offsetFromOldest := int(rb.readPos - oldest)
	start := (rb.head + offsetFromOldest) % rb.cap
	out := make([]byte, unread)

	first := rb.cap - start
	if first >= unread {
		copy(out, rb.data[start:start+unread])
	} else {
		copy(out[:first], rb.data[start:])
		copy(out[first:], rb.data[:unread-first])
	}

	rb.readPos = rb.totalW
	return out, dropped
}

// ============================================================================
// ANSI cleaning & control-key escape decoding
// ============================================================================

// cleanTerminalOutput strips ANSI/VT escape codes, resolves carriage-return
// progress overwrites, removes BEL/NUL bytes, and repairs any torn UTF-8.
func cleanTerminalOutput(raw string) string {
	if raw == "" {
		return ""
	}
	// Normalize PTY CRLF to LF before handling standalone CR overwrites.
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = terminalANSIRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\x07", "")
	s = strings.ReplaceAll(s, "\x00", "")

	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if strings.ContainsRune(line, '\r') {
			// Trim trailing CRs first so a chunk ending in "foo\r" keeps "foo".
			trimmed := strings.TrimRight(line, "\r")
			if idx := strings.LastIndexByte(trimmed, '\r'); idx >= 0 {
				trimmed = trimmed[idx+1:]
			}
			lines[i] = trimmed
		}
	}
	s = strings.Join(lines, "\n")
	return textutil.SanitizeText(s)
}

// decodeTerminalInput translates human-friendly control key tokens (such as
// <ctrl+c>, <ctrl+d>, <ctrl+z>, <enter>, <esc>, <tab>) into their raw PTY
// byte sequences while preserving all other text and raw \n characters intact.
func decodeTerminalInput(raw string) []byte {
	if raw == "" {
		return nil
	}
	var buf bytes.Buffer
	buf.Grow(len(raw))

	for i := 0; i < len(raw); {
		if raw[i] == '<' {
			end := strings.IndexByte(raw[i:], '>')
			if end > 1 && end <= 16 {
				token := strings.ToLower(raw[i+1 : i+end])
				if seq, ok := lookupTerminalKeyToken(token); ok {
					buf.Write(seq)
					i += end + 1
					continue
				}
			}
		}
		buf.WriteByte(raw[i])
		i++
	}
	return buf.Bytes()
}

func lookupTerminalKeyToken(token string) ([]byte, bool) {
	switch token {
	case "enter", "return", "cr":
		return []byte{'\r'}, true
	case "esc", "escape":
		return []byte{0x1b}, true
	case "tab":
		return []byte{'\t'}, true
	case "backspace", "bs":
		return []byte{0x7f}, true
	case "up":
		return []byte("\x1b[A"), true
	case "down":
		return []byte("\x1b[B"), true
	case "right":
		return []byte("\x1b[C"), true
	case "left":
		return []byte("\x1b[D"), true
	case `ctrl+\`:
		return []byte{0x1c}, true
	case "ctrl+]":
		return []byte{0x1d}, true
	}
	if strings.HasPrefix(token, "ctrl+") && len(token) == 6 {
		ch := token[5]
		if ch >= 'a' && ch <= 'z' {
			return []byte{ch - 'a' + 1}, true
		}
	}
	return nil, false
}
