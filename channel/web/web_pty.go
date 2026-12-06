package web

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"time"
	"xbot/internal/sessionaddr"

	"github.com/creack/pty"
	"github.com/gorilla/websocket"

	log "xbot/logger"
	"xbot/tools"
)

// ---------------------------------------------------------------------------
// PtyBackend — abstracts PTY location (server vs runner)
// ---------------------------------------------------------------------------

// PtyBackend abstracts where the PTY actually runs.
// - localPtyBackend: PTY on the web server (none sandbox)
// - remotePtyBackend: PTY on the runner (remote/docker sandbox)
type PtyBackend interface {
	// Create starts a PTY process and returns a streamID for the backend.
	Create(cwd string, cols, rows uint16) (streamID string, err error)
	// WriteStdin writes bytes to the PTY's stdin.
	WriteStdin(streamID string, data []byte) error
	// Resize changes the PTY's window size.
	Resize(streamID string, cols, rows uint16) error
	// Close destroys the PTY.
	Close(streamID string) error
	// SetHandlers registers onData/onExit callbacks for the stream.
	SetHandlers(streamID string, onData func([]byte), onExit func(int))
}

// ---------------------------------------------------------------------------
// localPtyBackend — PTY on the web server (none sandbox)
// ---------------------------------------------------------------------------

type localPtyBackend struct {
	senderID string
	shell    string
	procs    sync.Mutex
	streams  map[string]*localPtyProc // streamID → proc
}

type localPtyProc struct {
	ptmx *os.File
	cmd  *exec.Cmd
	done chan struct{}
}

func newLocalPtyBackend(senderID, shell string) *localPtyBackend {
	return &localPtyBackend{
		senderID: senderID,
		shell:    shell,
		streams:  make(map[string]*localPtyProc),
	}
}

func (b *localPtyBackend) Create(cwd string, cols, rows uint16) (string, error) {
	if cols == 0 {
		cols = 80
	}
	if rows == 0 {
		rows = 24
	}
	shell := b.shell
	if shell == "" {
		shell = "bash"
	}
	cmd := exec.Command(shell)
	cmd.Dir = cwd
	// Only pass safe environment variables — don't leak server secrets (DB
	// passwords, API keys) into the PTY shell.
	cmd.Env = []string{
		"TERM=xterm-256color",
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"USER=" + os.Getenv("USER"),
		"SHELL=" + os.Getenv("SHELL"),
		"LANG=" + os.Getenv("LANG"),
	}

	ws := &pty.Winsize{Cols: cols, Rows: rows}
	ptmx, err := pty.StartWithSize(cmd, ws)
	if err != nil {
		return "", fmt.Errorf("start pty: %w", err)
	}

	streamID := generateTID()
	proc := &localPtyProc{ptmx: ptmx, cmd: cmd, done: make(chan struct{})}
	b.procs.Lock()
	b.streams[streamID] = proc
	b.procs.Unlock()

	return streamID, nil
}

func (b *localPtyBackend) WriteStdin(streamID string, data []byte) error {
	b.procs.Lock()
	proc, ok := b.streams[streamID]
	b.procs.Unlock()
	if !ok {
		return fmt.Errorf("stream not found: %s", streamID)
	}
	_, err := proc.ptmx.Write(data)
	return err
}

func (b *localPtyBackend) Resize(streamID string, cols, rows uint16) error {
	b.procs.Lock()
	proc, ok := b.streams[streamID]
	b.procs.Unlock()
	if !ok {
		return fmt.Errorf("stream not found: %s", streamID)
	}
	return pty.Setsize(proc.ptmx, &pty.Winsize{Cols: cols, Rows: rows})
}

func (b *localPtyBackend) Close(streamID string) error {
	b.procs.Lock()
	proc, ok := b.streams[streamID]
	delete(b.streams, streamID)
	b.procs.Unlock()
	if !ok {
		return nil
	}
	if err := proc.ptmx.Close(); err != nil {
		log.WithError(err).WithField("stream_id", streamID).Debug("Local PTY close failed")
	}
	select {
	case <-proc.done:
	case <-time.After(5 * time.Second):
		if proc.cmd.Process != nil {
			if err := proc.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				log.WithError(err).WithField("stream_id", streamID).Debug("Local PTY kill failed")
			}
		}
	}
	return nil
}

func (b *localPtyBackend) SetHandlers(streamID string, onData func([]byte), onExit func(int)) {
	b.procs.Lock()
	proc, ok := b.streams[streamID]
	b.procs.Unlock()
	if !ok {
		return
	}

	// Read loop: ptmx → onData callback.
	go func() {
		defer close(proc.done)
		buf := make([]byte, 32*1024)
		for {
			n, err := proc.ptmx.Read(buf)
			if n > 0 && onData != nil {
				onData(append([]byte{}, buf[:n]...))
			}
			if err != nil {
				break
			}
		}
	}()

	// Wait loop: cmd.Wait → onExit callback.
	go func() {
		exitCode := 0
		if err := proc.cmd.Wait(); err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else {
				exitCode = -1
			}
		}
		if onExit != nil {
			onExit(exitCode)
		}
	}()
}

// ---------------------------------------------------------------------------
// remotePtyBackend — PTY on the runner (remote/docker sandbox)
// ---------------------------------------------------------------------------

type remotePtyBackend struct {
	sandbox  *tools.RemoteSandbox
	senderID string
}

func (b *remotePtyBackend) Create(cwd string, cols, rows uint16) (string, error) {
	streamID := generateTID()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.sandbox.PtyCreate(ctx, b.senderID, streamID, "", cwd, cols, rows); err != nil {
		return "", err
	}
	return streamID, nil
}

func (b *remotePtyBackend) WriteStdin(streamID string, data []byte) error {
	return b.sandbox.PtyStdin(b.senderID, streamID, data)
}

func (b *remotePtyBackend) Resize(streamID string, cols, rows uint16) error {
	return b.sandbox.PtyResize(b.senderID, streamID, cols, rows)
}

func (b *remotePtyBackend) Close(streamID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return b.sandbox.PtyClose(ctx, b.senderID, streamID)
}

func (b *remotePtyBackend) SetHandlers(streamID string, onData func([]byte), onExit func(int)) {
	b.sandbox.SetPtyHandlers(streamID, onData, onExit)
}

// ---------------------------------------------------------------------------
// ptyManager — session lifecycle + multi-client broadcast
// ---------------------------------------------------------------------------

const (
	ptyHistoryCap   = 64 * 1024 // 64KB scrollback
	ptyIdleTimeout  = 5 * time.Minute
	ptyReapInterval = 30 * time.Second
)

type ptySession struct {
	tid       string
	backend   PtyBackend
	streamID  string
	senderID  string
	chatID    string
	cwd       string
	createdAt time.Time

	mu       sync.Mutex
	clients  map[*ptyWSClient]struct{}
	history  []byte
	closed   bool
	lastSeen time.Time
}

type ptyWSClient struct {
	conn   *websocket.Conn
	send   chan []byte // outbound messages (JSON-encoded)
	mu     sync.Mutex
	closed bool
}

func (c *ptyWSClient) trySend(msg []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	select {
	case c.send <- msg:
	default:
		// client send buffer full, drop this frame
	}
}

func (c *ptyWSClient) closeSend() {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.send)
	}
	c.mu.Unlock()
}

type ptyManager struct {
	mu       sync.Mutex
	sessions map[string]*ptySession // tid → session
	stopCh   chan struct{}
	wg       sync.WaitGroup
}

func newPtyManager() *ptyManager {
	return &ptyManager{
		sessions: make(map[string]*ptySession),
		stopCh:   make(chan struct{}),
	}
}

func (m *ptyManager) Start() {
	m.wg.Add(1)
	go m.idleReaper()
}

func (m *ptyManager) Stop() {
	close(m.stopCh)
	m.wg.Wait()
	m.mu.Lock()
	for tid, sess := range m.sessions {
		if sess.backend != nil {
			if err := sess.backend.Close(sess.streamID); err != nil {
				log.WithError(err).WithField("tid", tid).Debug("PTY stop close failed")
			}
		}
		delete(m.sessions, tid)
	}
	m.mu.Unlock()
}

// selectBackend resolves the session's sandbox and picks the right PTY backend.
// sessionKey is "channel:chatID"; senderID is kept for the local backend identity.
func (m *ptyManager) selectBackend(senderID, sessionKey string) (PtyBackend, error) {
	sandbox := tools.GetSandbox()
	if sandbox == nil {
		return nil, fmt.Errorf("no sandbox available")
	}

	// Resolve the session's sandbox (SandboxRouter).
	resolver, ok := sandbox.(tools.SandboxResolver)
	if ok {
		userSbx := resolver.SandboxForSession(sessionKey)
		if userSbx == nil {
			return nil, fmt.Errorf("no sandbox for session %s", sessionKey)
		}
		// Remote sandbox → PTY on runner.
		if rs, ok := userSbx.(*tools.RemoteSandbox); ok {
			return &remotePtyBackend{sandbox: rs, senderID: senderID}, nil
		}
		// None sandbox → PTY on server.
		// ⛔ 2026-09-22 parity fix: GetShell routes by SESSION key (the same key
		// SandboxForSession used above) — passing senderID here would fail
		// runner resolution for remote sandboxes with 2+ runners connected.
		shell, _ := userSbx.GetShell(sessionKey, userSbx.Workspace(sessionKey))
		return newLocalPtyBackend(senderID, shell), nil
	}

	// Fallback: use sandbox directly.
	shell, _ := sandbox.GetShell(sessionKey, sandbox.Workspace(sessionKey))
	return newLocalPtyBackend(senderID, shell), nil
}

// Create creates a new PTY session.
func (m *ptyManager) Create(senderID, sessionKey, chatID, cwd string, cols, rows uint16) (string, error) {
	backend, err := m.selectBackend(senderID, sessionKey)
	if err != nil {
		return "", err
	}

	streamID, err := backend.Create(cwd, cols, rows)
	if err != nil {
		return "", err
	}

	tid := generateTID()
	sess := &ptySession{
		tid:       tid,
		backend:   backend,
		streamID:  streamID,
		senderID:  senderID,
		chatID:    chatID,
		cwd:       cwd,
		createdAt: time.Now(),
		clients:   make(map[*ptyWSClient]struct{}),
		lastSeen:  time.Now(),
	}

	// Wire backend → broadcast.
	backend.SetHandlers(streamID,
		func(data []byte) { sess.broadcast(data) },
		func(exitCode int) { sess.broadcastExit(exitCode) },
	)

	m.mu.Lock()
	m.sessions[tid] = sess
	m.mu.Unlock()

	return tid, nil
}

func (m *ptyManager) get(tid string) (*ptySession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.sessions[tid]
	return sess, ok
}

func (m *ptyManager) Delete(tid string) {
	m.mu.Lock()
	sess, ok := m.sessions[tid]
	delete(m.sessions, tid)
	m.mu.Unlock()
	if !ok {
		return
	}
	sess.mu.Lock()
	sess.closed = true
	sess.mu.Unlock()
	if sess.backend != nil {
		if err := sess.backend.Close(sess.streamID); err != nil {
			log.WithError(err).WithField("tid", tid).Debug("PTY delete close failed")
		}
	}
}

// ListByChat returns terminal sessions for a chatID.
func (m *ptyManager) ListByChat(chatID string) []ptySessionInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []ptySessionInfo
	for _, sess := range m.sessions {
		if sess.chatID == chatID {
			result = append(result, ptySessionInfo{
				Tid:       sess.tid,
				Cwd:       sess.cwd,
				CreatedAt: sess.createdAt,
			})
		}
	}
	return result
}

// CleanupChat destroys all PTY sessions for a chatID.
func (m *ptyManager) CleanupChat(chatID string) {
	m.mu.Lock()
	var toDelete []string
	for tid, sess := range m.sessions {
		if sess.chatID == chatID {
			toDelete = append(toDelete, tid)
		}
	}
	m.mu.Unlock()
	for _, tid := range toDelete {
		m.Delete(tid)
	}
}

func (m *ptyManager) idleReaper() {
	defer m.wg.Done()
	ticker := time.NewTicker(ptyReapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.reapIdle()
		}
	}
}

func (m *ptyManager) reapIdle() {
	m.mu.Lock()
	var toDelete []string
	now := time.Now()
	for tid, sess := range m.sessions {
		sess.mu.Lock()
		empty := len(sess.clients) == 0
		idle := now.Sub(sess.lastSeen) > ptyIdleTimeout
		sess.mu.Unlock()
		if empty && idle {
			toDelete = append(toDelete, tid)
		}
	}
	m.mu.Unlock()
	for _, tid := range toDelete {
		log.WithField("tid", tid).Debug("Reaping idle PTY session")
		m.Delete(tid)
	}
}

// --- ptySession methods ---

func (s *ptySession) addClient(c *ptyWSClient) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clients[c] = struct{}{}
	s.lastSeen = time.Now()
}

func (s *ptySession) removeClient(c *ptyWSClient) {
	s.mu.Lock()
	delete(s.clients, c)
	s.lastSeen = time.Now()
	s.mu.Unlock()
	c.closeSend()
}

// broadcast sends PTY output to all connected WS clients and appends to history.
func (s *ptySession) broadcast(data []byte) {
	s.mu.Lock()
	s.history = append(s.history, data...)
	if len(s.history) > ptyHistoryCap {
		s.history = s.history[len(s.history)-ptyHistoryCap:]
	}
	clients := make([]*ptyWSClient, 0, len(s.clients))
	for c := range s.clients {
		clients = append(clients, c)
	}
	s.lastSeen = time.Now()
	s.mu.Unlock()

	msg, _ := json.Marshal(map[string]any{
		"type": "stdout",
		"data": base64.StdEncoding.EncodeToString(data),
	})
	for _, c := range clients {
		c.trySend(msg)
	}
}

func (s *ptySession) broadcastExit(exitCode int) {
	s.mu.Lock()
	clients := make([]*ptyWSClient, 0, len(s.clients))
	for c := range s.clients {
		clients = append(clients, c)
	}
	s.mu.Unlock()

	msg, _ := json.Marshal(map[string]any{
		"type": "exit",
		"code": exitCode,
	})
	for _, c := range clients {
		c.trySend(msg)
	}
}

// getHistory returns a copy of the scrollback buffer for replay on reconnect.
func (s *ptySession) getHistory() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.history...)
}

// --- types ---

type ptySessionInfo struct {
	Tid       string    `json:"tid"`
	Cwd       string    `json:"cwd"`
	CreatedAt time.Time `json:"createdAt"`
}

// generateTID generates a unique, unpredictable terminal ID.
func generateTID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "t-" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("t-%d", time.Now().UnixNano())
}

// ---------------------------------------------------------------------------
// HTTP Handlers
// ---------------------------------------------------------------------------

type terminalCreateReq struct {
	ChatID string `json:"chatID"`
	Cwd    string `json:"cwd"`
}

type terminalCreateResp struct {
	Tid string `json:"tid"`
}

func (wc *WebChannel) handleTerminalCreate(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		log.Warn("terminal/create: no senderID in context")
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var req terminalCreateReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}

	cwd := req.Cwd
	if cwd == "" {
		// Default to sandbox workspace.
		if sandbox := tools.GetSandbox(); sandbox != nil {
			cwd = sandbox.Workspace(senderID)
		}
	}

	sel := wc.GetCurrentSession(senderID)
	ptyChannel := sel.Channel
	if ptyChannel == "" {
		ptyChannel = "cli"
	}
	tid, err := wc.ptyMgr.Create(senderID, sessionaddr.Key(ptyChannel, req.ChatID), req.ChatID, cwd, 80, 24)
	if err != nil {
		log.WithError(err).Warn("Failed to create PTY")
		jsonErrorResponse(w, http.StatusInternalServerError, fmt.Sprintf("create terminal: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, terminalCreateResp{Tid: tid})
}

func (wc *WebChannel) handleTerminalDelete(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("tid")
	if tid == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "tid is required")
		return
	}
	wc.ptyMgr.Delete(tid)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

type terminalListReq struct {
	ChatID string `json:"chat_id"`
}

type terminalListResp struct {
	Terminals []ptySessionInfo `json:"terminals"`
}

func (wc *WebChannel) handleTerminalList(w http.ResponseWriter, r *http.Request) {
	var req terminalListReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		// Allow empty body
		req.ChatID = ""
	}
	terminals := wc.ptyMgr.ListByChat(req.ChatID)
	if terminals == nil {
		terminals = []ptySessionInfo{}
	}
	writeJSON(w, http.StatusOK, terminalListResp{Terminals: terminals})
}

func (wc *WebChannel) handleTerminalWS(w http.ResponseWriter, r *http.Request) {
	// Cookie auth (same as handleWS for browser clients).
	var si *sessionInfo
	if g := previewFromRequest(r); g != nil {
		si = &g.session
	} else {
		si = wc.validateSession(r)
	}
	if si == nil {
		log.Warn("terminal/ws: no valid session")
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	tid := r.URL.Query().Get("tid")
	if tid == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "tid is required")
		return
	}

	sess, ok := wc.ptyMgr.get(tid)
	if !ok {
		log.Warnf("terminal/ws: tid=%s not found", tid)
		jsonErrorResponse(w, http.StatusNotFound, "terminal not found")
		return
	}

	// Reuse the main WebChannel WS upgrader so terminal sockets enforce the
	// same Origin check (same-origin, PublicURL, localhost/127.0.0.1, or valid
	// preview grant origin) and reject cross-site hijack attempts.
	upgrader := wc.wsUpgrader()
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.WithError(err).Warn("Terminal WS upgrade failed")
		return
	}

	// The HTTP handler returns while the pumps remain alive. Only preview
	// sockets follow the grant lifetime, not the shorter request lifetime.
	stopPreviewClose := func() bool { return false }
	if g := previewFromRequest(r); g != nil {
		stopPreviewClose = context.AfterFunc(g.ctx, func() { _ = conn.Close() })
	}
	client := &ptyWSClient{
		conn: conn,
		send: make(chan []byte, 64),
	}
	sess.addClient(client)

	// Replay history to the new client.
	if history := sess.getHistory(); len(history) > 0 {
		msg, _ := json.Marshal(map[string]any{
			"type": "stdout",
			"data": base64.StdEncoding.EncodeToString(history),
		})
		client.trySend(msg)
	}

	// Read pump: client → backend.
	go func() {
		defer func() {
			stopPreviewClose()
			_ = conn.Close()
			sess.removeClient(client)
		}()
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var msg map[string]any
			if err := json.Unmarshal(raw, &msg); err != nil {
				continue
			}
			switch msg["type"] {
			case "stdin":
				if data, ok := msg["data"].(string); ok {
					decoded, err := base64.StdEncoding.DecodeString(data)
					if err != nil {
						continue
					}
					if err := sess.backend.WriteStdin(sess.streamID, decoded); err != nil {
						log.WithError(err).WithField("tid", tid).Debug("PTY stdin write failed")
					}
				}
			case "resize":
				colsVal, ok := msg["cols"].(float64)
				rowsVal, ok2 := msg["rows"].(float64)
				if !ok || !ok2 {
					continue
				}
				if err := sess.backend.Resize(sess.streamID, uint16(colsVal), uint16(rowsVal)); err != nil {
					log.WithError(err).WithField("tid", tid).Debug("PTY resize failed")
				}
			case "close":
				if err := sess.backend.Close(sess.streamID); err != nil {
					log.WithError(err).WithField("tid", tid).Debug("PTY client close failed")
				}
				return
			}
		}
	}()

	// Write pump: send channel → WS.
	go func() {
		defer func() { _ = conn.Close() }()
		for msg := range client.send {
			if err := conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		}
	}()
}
