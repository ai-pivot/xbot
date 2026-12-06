package event

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"
)

func TestWebhookServer_UnknownTriggerDoesNotPolluteRateLimiter(t *testing.T) {
	store := newMemTriggerStore()
	ws, router := newTestWebhookServer(store)
	router.SetInjectFunc(func(msg Message) {})

	for i := 0; i < 50; i++ {
		req := httptest.NewRequest(http.MethodPost, "/hooks/random_missing_"+string(rune('a'+i%26)), strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		ws.handleHook(rec, req)
		if rec.Result().StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rec.Result().StatusCode)
		}
	}

	ws.limiter.mu.Lock()
	n := len(ws.limiter.windows)
	ws.limiter.mu.Unlock()
	if n != 0 {
		t.Fatalf("unknown triggers polluted rate limiter map: got %d entries, want 0", n)
	}
}

func TestRateLimiter_BoundedCardinality(t *testing.T) {
	rl := newRateLimiter(10)
	rl.maxWindows = 8
	for i := 0; i < 50; i++ {
		rl.allow("key_" + string(rune('a'+i)))
	}
	rl.mu.Lock()
	n := len(rl.windows)
	rl.mu.Unlock()
	if n > 8 {
		t.Fatalf("rateLimiter windows exceeded cap: got %d, want <= 8", n)
	}
}

func TestWebhookServer_PingRateLimitedAndMinimalFields(t *testing.T) {
	store := newMemTriggerStore()
	router := NewRouter(store)
	ws := NewWebhookServer(router, WebhookConfig{
		Host:      "localhost",
		RateLimit: 2,
	})
	if err := store.AddTrigger(&Trigger{
		ID:        "trg_ping_rl",
		Name:      "SuperSecretInternalName",
		EventType: "webhook",
		Enabled:   true,
	}); err != nil {
		t.Fatalf("AddTrigger: %v", err)
	}

	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodGet, "/hooks/trg_ping_rl/ping", nil)
		rec := httptest.NewRecorder()
		ws.handleHook(rec, req)
		if rec.Result().StatusCode != http.StatusOK {
			t.Fatalf("ping %d expected 200, got %d", i, rec.Result().StatusCode)
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("ping response not valid json: %v", err)
		}
		if _, leaked := body["name"]; leaked {
			t.Fatalf("ping response must not leak trigger name: %v", body)
		}
	}

	// 3rd request within 1 minute must be rate-limited.
	req := httptest.NewRequest(http.MethodGet, "/hooks/trg_ping_rl/ping", nil)
	rec := httptest.NewRecorder()
	ws.handleHook(rec, req)
	if rec.Result().StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 3rd ping, got %d", rec.Result().StatusCode)
	}
}

func TestRouter_DispatchByID_OneShotConcurrentSingleFire(t *testing.T) {
	store := newMemTriggerStore()
	router := NewRouter(store)
	var fires atomic.Int64
	router.SetInjectFunc(func(msg Message) {
		fires.Add(1)
	})
	if err := store.AddTrigger(&Trigger{
		ID:         "trg_oneshot_race",
		EventType:  "webhook",
		Channel:    "web",
		ChatID:     "c1",
		SenderID:   "u1",
		MessageTpl: "once",
		Enabled:    true,
		OneShot:    true,
	}); err != nil {
		t.Fatalf("AddTrigger: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = router.DispatchByID("trg_oneshot_race", Event{Type: "webhook"})
		}()
	}
	wg.Wait()

	if got := fires.Load(); got != 1 {
		t.Fatalf("OneShot trigger fired %d times under concurrency, want 1", got)
	}
}

func TestRenderMessage_UTF8SafeTruncation(t *testing.T) {
	longCJK := strings.Repeat("中", 5000)
	out := RenderMessage("{{.Payload.text}}", Event{
		Type:    "webhook",
		Payload: map[string]any{"text": longCJK},
	})
	if !utf8.ValidString(out) {
		t.Fatal("truncated RenderMessage output is not valid UTF-8")
	}
	if !strings.HasSuffix(out, "…(truncated)") {
		t.Fatalf("expected truncated suffix, got tail %q", out[len(out)-20:])
	}
}
