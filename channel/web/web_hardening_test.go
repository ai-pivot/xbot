package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"xbot/bus"
	"xbot/protocol"
)

func TestPTYHistoryCopyAndSafeClientClose(t *testing.T) {
	sess := &ptySession{
		tid:     generateTID(),
		clients: make(map[*ptyWSClient]struct{}),
		history: []byte("initial"),
	}

	// generateTID should produce crypto-random hex suffix (t- + 32 hex chars).
	if !strings.HasPrefix(sess.tid, "t-") || len(sess.tid) != 34 {
		t.Fatalf("unexpected tid format: %q", sess.tid)
	}
	if other := generateTID(); other == sess.tid {
		t.Fatalf("generateTID produced duplicate tid: %q", other)
	}

	// getHistory must return a copy so concurrent broadcast does not race with reader.
	snap := sess.getHistory()
	snap[0] = 'X'
	if got := string(sess.getHistory()); got != "initial" {
		t.Fatalf("mutating getHistory() slice mutated internal history: %q", got)
	}

	// Concurrent broadcast + removeClient must never panic with send-on-closed-channel,
	// and removeClient must close client.send so the write pump exits cleanly.
	client := &ptyWSClient{send: make(chan []byte, 4)}
	sess.addClient(client)

	writePumpDone := make(chan struct{})
	go func() {
		defer close(writePumpDone)
		for range client.send {
		}
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			sess.broadcast([]byte("chunk"))
		}
	}()
	go func() {
		defer wg.Done()
		time.Sleep(time.Millisecond)
		sess.removeClient(client)
		// Calling removeClient again must also be idempotent.
		sess.removeClient(client)
	}()
	wg.Wait()

	select {
	case <-writePumpDone:
	case <-time.After(time.Second):
		t.Fatal("PTY write pump goroutine leaked after removeClient")
	}
}

func TestTerminalWS_RejectsCrossSiteOriginAllowsLocalhost(t *testing.T) {
	db := newTestDB(t)
	wc, _ := newTestWebChannel(t, db)
	tid := "t-origin-test"
	wc.ptyMgr.mu.Lock()
	wc.ptyMgr.sessions[tid] = &ptySession{
		tid:     tid,
		clients: make(map[*ptyWSClient]struct{}),
		history: []byte("hi"),
	}
	wc.ptyMgr.mu.Unlock()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/register", wc.handleRegister)
	mux.HandleFunc("/api/auth/login", wc.handleLogin)
	mux.HandleFunc("/api/terminal/ws", wc.handleTerminalWS)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cookie := loginTestAdmin(t, srv.URL)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/terminal/ws?tid=" + tid

	// Evil external Origin must be rejected (403 Forbidden).
	evilHdr := http.Header{
		"Cookie": {cookie.String()},
		"Origin": {"https://evil.example.com"},
	}
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, evilHdr)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err == nil {
		_ = conn.Close()
		t.Fatal("expected terminal WS to reject cross-site Origin")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("evil origin status = %v, want 403", resp)
	}

	// Localhost Origin must be allowed for personal local usage.
	localHdr := http.Header{
		"Cookie": {cookie.String()},
		"Origin": {"http://localhost:5173"},
	}
	conn, resp, err = websocket.DefaultDialer.Dial(wsURL, localHdr)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("expected localhost Origin to be allowed, got err=%v resp=%v", err, resp)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("close conn: %v", err)
	}
}

func TestIsSSEEventType_IncludesAlignedTypes(t *testing.T) {
	for _, mt := range []string{
		protocol.MsgTypeBgTaskOutput,
		protocol.MsgTypeGenUI,
		protocol.MsgTypeDone,
		protocol.MsgTypeFinal,
		protocol.MsgTypeGroupMessage,
	} {
		if !isSSEEventType(mt) {
			t.Errorf("isSSEEventType(%q) = false, want true", mt)
		}
	}
}

func TestWriteSSEBatch_WatermarkNeverRegressesOnResolvedPrompt(t *testing.T) {
	wc, _ := newTestWebChannel(t, nil)
	wc.callbacks.WithPendingAskUser = func(channel, chatID string, fn func(*protocol.ProgressEvent) bool) bool {
		return false // prompt already resolved
	}

	rec := httptest.NewRecorder()
	client := &Client{
		connType:       clientConnTypeSSE,
		w:              rec,
		flusher:        rec,
		done:           make(chan struct{}),
		sessionChannel: "web",
		chatID:         "chat-wm",
		lastSentSeq:    10,
	}

	// Batch contains an older resolved AskUser (seq 5 < lastSentSeq 10) and a newer text (seq 11).
	// Previously watermark = msg.Seq (5) regressed watermark below 10!
	batch := []protocol.WSMessage{
		{Type: protocol.MsgTypeAskUser, Seq: 5, Channel: "web", ChatID: "chat-wm"},
		{Type: protocol.MsgTypeText, Seq: 8, Channel: "web", ChatID: "chat-wm", Content: "stale-duplicate"},
		{Type: protocol.MsgTypeText, Seq: 11, Channel: "web", ChatID: "chat-wm", Content: "fresh"},
	}
	if err := wc.writeSSEBatch(context.Background(), client, batch); err != nil {
		t.Fatalf("writeSSEBatch: %v", err)
	}
	body := rec.Body.String()
	if strings.Contains(body, "stale-duplicate") {
		t.Fatalf("watermark regression caused stale seq 8 to be replayed:\n%s", body)
	}
	if !strings.Contains(body, "fresh") {
		t.Fatalf("expected fresh seq 11 to be written:\n%s", body)
	}
	if client.lastSentSeq != 11 {
		t.Fatalf("lastSentSeq = %d, want 11", client.lastSentSeq)
	}
}

func TestSendHeartbeatLive_NoResurrectionAfterIdleAndDedupedAcrossTabs(t *testing.T) {
	wc, _ := newTestWebChannel(t, nil)
	sel := SessionSelector{Channel: "web", ChatID: "chat-hb"}
	routeKey := sessionRouteKey(sel.Channel, sel.ChatID)

	// Case 1: Turn already emitted session(idle) -> sendHeartbeatLive MUST NOT publish stale progress.
	wc.hub.sendToSession(sel.Channel, sel.ChatID, protocol.WSMessage{
		Type: protocol.MsgTypeSession,
		Session: &protocol.SessionEvent{
			Channel: sel.Channel,
			ChatID:  sel.ChatID,
			Action:  "idle",
		},
	})
	seqAfterIdle := wc.getEventStream(routeKey).lastSeq()

	wc.callbacks.GetActiveProgress = func(channel, chatID string) *protocol.ProgressEvent {
		// Simulate stale snapshot still visible during turn teardown race.
		return &protocol.ProgressEvent{Seq: 1, Phase: "thinking", Iteration: 1}
	}

	c1 := &Client{sessionChannel: sel.Channel, chatID: sel.ChatID}
	wc.sendHeartbeatLive(c1)

	if got := wc.getEventStream(routeKey).lastSeq(); got != seqAfterIdle {
		t.Fatalf("sendHeartbeatLive resurrected finished turn: seq %d -> %d", seqAfterIdle, got)
	}

	// Case 2: Active turn with 3 subscribed tabs -> only 1 broadcast per heartbeat window (O(1), not O(N^2)).
	wc2, _ := newTestWebChannel(t, nil)
	sel2 := SessionSelector{Channel: "web", ChatID: "chat-hb-active"}
	routeKey2 := sessionRouteKey(sel2.Channel, sel2.ChatID)
	wc2.hub.sendToSession(sel2.Channel, sel2.ChatID, protocol.WSMessage{
		Type:     protocol.MsgTypeProgress,
		Progress: &protocol.ProgressEvent{Seq: 2, Phase: "thinking", Iteration: 1},
	})
	before := wc2.getEventStream(routeKey2).lastSeq()
	wc2.callbacks.GetActiveProgress = func(channel, chatID string) *protocol.ProgressEvent {
		return &protocol.ProgressEvent{Seq: 2, Phase: "thinking", Iteration: 1}
	}

	for i := 0; i < 3; i++ {
		wc2.sendHeartbeatLive(&Client{sessionChannel: sel2.Channel, chatID: sel2.ChatID})
	}
	after := wc2.getEventStream(routeKey2).lastSeq()
	if after-before != 1 {
		t.Fatalf("expected 1 deduplicated heartbeat live broadcast across 3 tabs, got %d", after-before)
	}
}

func TestInlineHTMLAndSVGSandboxHeaders(t *testing.T) {
	// 1. handleFsRaw
	dir := t.TempDir()
	svgPath := filepath.Join(dir, "xss.svg")
	htmlPath := filepath.Join(dir, "page.html")
	pngPath := filepath.Join(dir, "pic.png")
	_ = os.WriteFile(svgPath, []byte(`<svg onload="alert(1)"/>`), 0o644)
	_ = os.WriteFile(htmlPath, []byte(`<script>alert(1)</script>`), 0o644)
	_ = os.WriteFile(pngPath, []byte{0x89, 'P', 'N', 'G'}, 0o644)

	wc, _ := newTestWebChannel(t, nil)
	ctx := context.WithValue(context.Background(), senderIDKey, "web-1")

	for _, tc := range []struct {
		path        string
		wantSandbox bool
	}{
		{svgPath, true},
		{htmlPath, true},
		{pngPath, false},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/fs/raw?path="+tc.path, nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		wc.handleFsRaw(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("handleFsRaw(%s) status = %d", tc.path, rec.Code)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("handleFsRaw(%s) X-Content-Type-Options = %q, want nosniff", tc.path, got)
		}
		csp := rec.Header().Get("Content-Security-Policy")
		if tc.wantSandbox && csp != "sandbox" {
			t.Errorf("handleFsRaw(%s) CSP = %q, want sandbox", tc.path, csp)
		}
		if !tc.wantSandbox && csp == "sandbox" {
			t.Errorf("handleFsRaw(%s) unexpected sandbox CSP for safe image", tc.path)
		}
	}

	// 2. serveLocalFile (?inline=1)
	xbotHome := t.TempDir()
	t.Setenv("XBOT_HOME", xbotHome)
	uploadKey := "test/evil.svg"
	localSVG := filepath.Join(LocalUploadRoot(xbotHome), uploadKey)
	if err := os.MkdirAll(filepath.Dir(localSVG), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(localSVG, []byte(`<svg onload="alert(1)"/>`), 0o644)

	req := httptest.NewRequest(http.MethodGet, "/api/files/download?key="+uploadKey+"&inline=1", nil)
	rec := httptest.NewRecorder()
	wc.serveLocalFile(rec, req, uploadKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("serveLocalFile status = %d", rec.Code)
	}
	if rec.Header().Get("Content-Security-Policy") != "sandbox" {
		t.Fatalf("serveLocalFile inline SVG CSP = %q, want sandbox", rec.Header().Get("Content-Security-Policy"))
	}

	// 3. pluginFileServe
	pluginDir := wc.pluginFileDir("demo-plugin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(pluginDir, "icon.svg"), []byte(`<svg/>`), 0o644)
	req = httptest.NewRequest(http.MethodGet, "/api/plugin-files/demo-plugin/icon.svg", nil)
	rec = httptest.NewRecorder()
	wc.pluginFileServe(rec, req, "demo-plugin", "icon.svg")
	if rec.Code != http.StatusOK {
		t.Fatalf("pluginFileServe status = %d", rec.Code)
	}
	if rec.Header().Get("Content-Security-Policy") != "sandbox" {
		t.Fatalf("pluginFileServe SVG CSP = %q, want sandbox", rec.Header().Get("Content-Security-Policy"))
	}
}

func TestShareCreate_RejectsInvalidPluginID(t *testing.T) {
	wc, _ := newTestWebChannel(t, nil)
	wc.callbacks.ShareCreate = func(createdBy int, pluginID, contentType, payload, title, expiresAt string) (*protocol.SharedArtifact, error) {
		return &protocol.SharedArtifact{Token: "tok", PluginID: pluginID, ContentType: contentType}, nil
	}

	ctx := context.WithValue(context.Background(), webSessionKey, sessionInfo{userID: 1, username: "admin"})
	for _, bad := range []string{"../etc", "a/b", "..", "bad\\id"} {
		body, _ := json.Marshal(protocol.ShareCreateRequest{
			PluginID:    bad,
			ContentType: "xbot.genui/tsx",
			Payload:     "hello",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/share/create", bytes.NewReader(body)).WithContext(ctx)
		rec := httptest.NewRecorder()
		wc.handleShareCreate(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("plugin_id=%q status=%d, want 400", bad, rec.Code)
		}
	}
}

func TestAuth_UsernameValidationAndLoginRateLimit(t *testing.T) {
	db := newTestDB(t)
	wc, _ := newTestWebChannel(t, db)
	wc.config.InviteOnly = false

	// Invalid usernames rejected on register.
	for _, bad := range []string{"../admin", "user/name", "a b", ".hidden", "-dash", "bad\x00user"} {
		body, _ := json.Marshal(registerRequest{Username: bad, Password: "secret"})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/register", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		wc.handleRegister(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("register username=%q status=%d, want 400", bad, rec.Code)
		}
	}

	// Valid user registration succeeds.
	body, _ := json.Marshal(registerRequest{Username: "alice_01", Password: "correct-password"})
	req := httptest.NewRequest(http.MethodPost, "/api/auth/register", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	wc.handleRegister(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid register status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 20 failed login attempts from same IP return 401; 21st returns 429.
	for i := 0; i < loginRateLimitMax; i++ {
		badLogin, _ := json.Marshal(loginRequest{Username: "alice_01", Password: "wrong"})
		r := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(badLogin))
		r.RemoteAddr = "198.51.100.7:12345"
		w := httptest.NewRecorder()
		wc.handleLogin(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status=%d, want 401", i+1, w.Code)
		}
	}
	badLogin, _ := json.Marshal(loginRequest{Username: "alice_01", Password: "wrong"})
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(badLogin))
	r.RemoteAddr = "198.51.100.7:12345"
	w := httptest.NewRecorder()
	wc.handleLogin(w, r)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("21st attempt status=%d, want 429", w.Code)
	}
}

func TestSendWSInbound_UnblocksOnClientDoneAndStop(t *testing.T) {
	msgBus := &bus.MessageBus{
		Inbound:  make(chan bus.InboundMessage, 1),
		Outbound: make(chan bus.OutboundMessage, 1),
	}
	msgBus.Inbound <- bus.InboundMessage{Content: "fill"}
	wc := NewWebChannel(WebChannelConfig{}, msgBus)

	c := &Client{done: make(chan struct{})}
	done := make(chan bool, 1)
	go func() {
		done <- wc.sendWSInbound(c, bus.InboundMessage{Channel: "web", ChatID: "c1", Content: "hi"})
	}()
	time.Sleep(20 * time.Millisecond)
	close(c.done)

	select {
	case ok := <-done:
		if ok {
			t.Fatal("expected sendWSInbound to return false when client disconnects")
		}
	case <-time.After(time.Second):
		t.Fatal("sendWSInbound hung after client.done closed")
	}
}

func TestPluginFileUpload_RespectsBodyLimit(t *testing.T) {
	// Verify normal small upload still succeeds after adding MaxBytesReader(100MB).
	t.Setenv("XBOT_HOME", t.TempDir())
	wc, _ := newTestWebChannel(t, nil)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("plugin_id", "wallpaper")
	fw, err := mw.CreateFormFile("file", "bg.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(fw, bytes.NewReader([]byte{0x89, 'P', 'N', 'G'}))
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/plugin-files/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	wc.handlePluginFileUpload(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("small plugin upload status=%d body=%s", rec.Code, rec.Body.String())
	}
}
