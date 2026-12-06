package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"

	"xbot/bus"
)

func TestValidateLocalUploadPath(t *testing.T) {
	// Point XBOT_HOME to an isolated temp directory so tests are deterministic.
	fakeHome := t.TempDir()
	xbotHome := filepath.Join(fakeHome, ".xbot")
	t.Setenv("XBOT_HOME", xbotHome)

	uploadsDir := filepath.Join(xbotHome, "uploads")
	if err := os.MkdirAll(uploadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Create sensitive xbot files
	cfgPath := filepath.Join(xbotHome, "config.json")
	dbPath := filepath.Join(xbotHome, "xbot.db")
	if err := os.WriteFile(cfgPath, []byte(`{"secret":"1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath, []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create sensitive .ssh file inside temp dir (even if under temp dir, denylist must block)
	sshDir := filepath.Join(fakeHome, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sshKey := filepath.Join(sshDir, "id_rsa")
	if err := os.WriteFile(sshKey, []byte("PRIVATE KEY"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Legitimate file in temp dir
	tmpFile := filepath.Join(t.TempDir(), "report.txt")
	if err := os.WriteFile(tmpFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := validateLocalUploadPath(tmpFile, "", maxFeishuLocalFileSize); err != nil {
		t.Fatalf("expected temp file to be allowed, got: %v", err)
	}

	// Legitimate file in uploads dir
	uploadFile := filepath.Join(uploadsDir, "chart.png")
	if err := os.WriteFile(uploadFile, []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := validateLocalUploadPath(uploadFile, "", maxFeishuLocalImageSize); err != nil {
		t.Fatalf("expected uploads file to be allowed, got: %v", err)
	}

	// Blocked: ~/.xbot/config.json and xbot.db
	if _, err := validateLocalUploadPath(cfgPath, "", maxFeishuLocalFileSize); err == nil {
		t.Fatal("expected ~/.xbot/config.json to be blocked")
	}
	if _, err := validateLocalUploadPath(dbPath, "", maxFeishuLocalFileSize); err == nil {
		t.Fatal("expected ~/.xbot/xbot.db to be blocked")
	}

	// Blocked: ~/.ssh/id_rsa
	if _, err := validateLocalUploadPath(sshKey, "", maxFeishuLocalFileSize); err == nil {
		t.Fatal("expected ~/.ssh/id_rsa to be blocked")
	}

	// Blocked: symlink in temp dir pointing to config.json
	symlinkPath := filepath.Join(t.TempDir(), "innocent.png")
	if err := os.Symlink(cfgPath, symlinkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := validateLocalUploadPath(symlinkPath, "", maxFeishuLocalImageSize); err == nil {
		t.Fatal("expected symlink to config.json to be blocked after EvalSymlinks")
	}

	// Blocked: /etc/passwd & /proc/self/environ (if present on Linux)
	for _, sysPath := range []string{"/etc/passwd", "/etc/shadow", "/proc/self/environ"} {
		if _, err := validateLocalUploadPath(sysPath, "", maxFeishuLocalFileSize); err == nil {
			t.Fatalf("expected system path %s to be blocked", sysPath)
		}
	}

	// Blocked: oversized file
	if _, err := validateLocalUploadPath(tmpFile, "", 2); err == nil {
		t.Fatal("expected file exceeding size limit to be blocked")
	}
}

func TestFeishuSendInbound_UnblocksOnStopAndCtx(t *testing.T) {
	msgBus := &bus.MessageBus{
		Inbound:  make(chan bus.InboundMessage, 1),
		Outbound: make(chan bus.OutboundMessage, 1),
	}
	// Fill inbound buffer so subsequent sends would block forever without guard.
	msgBus.Inbound <- bus.InboundMessage{Content: "fill"}

	f := NewFeishuChannel(FeishuConfig{}, msgBus)

	// 1. Cancelled context returns immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if ok := f.sendInbound(ctx, bus.InboundMessage{ChatID: "c1", Content: "cancelled"}); ok {
		t.Fatal("expected sendInbound to return false when ctx is cancelled")
	}
	if time.Since(start) > time.Second {
		t.Fatal("sendInbound blocked despite cancelled context")
	}

	// 2. Stop() unblocks a waiting sendInbound.
	done := make(chan bool, 1)
	go func() {
		done <- f.sendInbound(context.Background(), bus.InboundMessage{ChatID: "c1", Content: "stopped"})
	}()
	time.Sleep(20 * time.Millisecond)
	f.Stop()

	select {
	case ok := <-done:
		if ok {
			t.Fatal("expected sendInbound to return false when channel stopped")
		}
	case <-time.After(time.Second):
		t.Fatal("sendInbound remained wedged after Stop()")
	}
}

func TestEnsureStreamCard_ConcurrentRaceCleansUpDuplicate(t *testing.T) {
	var (
		createCount  atomic.Int32
		replyCount   atomic.Int32
		deletedMsgs  []string
		updatedCards []string
		mu           sync.Mutex
	)
	bothCreating := make(chan struct{})
	var arrived atomic.Int32

	mux := http.NewServeMux()
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "msg": "ok", "tenant_access_token": "t-test", "expire": 7200})
	})
	mux.HandleFunc("/open-apis/cardkit/v1/cards", func(w http.ResponseWriter, r *http.Request) {
		n := createCount.Add(1)
		if arrived.Add(1) == 2 {
			close(bothCreating)
		}
		select {
		case <-bothCreating:
		case <-time.After(2 * time.Second):
		}
		writeJSON(w, map[string]any{"code": 0, "msg": "ok", "data": map[string]any{"card_id": "card_" + string(rune('0'+n))}})
	})
	mux.HandleFunc("/open-apis/cardkit/v1/cards/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		updatedCards = append(updatedCards, r.Method+" "+r.URL.Path)
		mu.Unlock()
		writeJSON(w, map[string]any{"code": 0, "msg": "ok"})
	})
	mux.HandleFunc("/open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			msgID := strings.TrimPrefix(r.URL.Path, "/open-apis/im/v1/messages/")
			mu.Lock()
			deletedMsgs = append(deletedMsgs, msgID)
			mu.Unlock()
			writeJSON(w, map[string]any{"code": 0, "msg": "ok"})
			return
		}
		n := replyCount.Add(1)
		writeJSON(w, map[string]any{"code": 0, "msg": "ok", "data": map[string]any{"message_id": "om_reply_" + string(rune('0'+n))}})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	f := NewFeishuChannel(FeishuConfig{}, nil)
	f.client = lark.NewClient("app", "secret", lark.WithOpenBaseUrl(srv.URL))
	f.inboundMsgIDs["oc_race"] = "om_parent"

	var wg sync.WaitGroup
	results := make([]*feishuStreamCard, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			card, ok := f.ensureStreamCard("oc_race")
			if !ok {
				t.Errorf("goroutine %d: ensureStreamCard failed", idx)
			}
			results[idx] = card
		}(i)
	}
	wg.Wait()

	if results[0] == nil || results[0] != results[1] {
		t.Fatalf("expected both callers to receive the same winning card, got %v vs %v", results[0], results[1])
	}
	mu.Lock()
	defer mu.Unlock()
	if len(deletedMsgs) != 1 {
		t.Fatalf("expected 1 duplicate stream card message to be deleted, got %v", deletedMsgs)
	}
	if deletedMsgs[0] == results[0].messageID {
		t.Fatalf("deleted the winning card's message %s instead of the duplicate", deletedMsgs[0])
	}
	if len(updatedCards) == 0 {
		t.Fatal("expected losing duplicate stream card to be finalized before deletion")
	}
}
