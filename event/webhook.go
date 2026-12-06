package event

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	log "xbot/logger"
)

// WebhookConfig holds configuration for the webhook server.
type WebhookConfig struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	BaseURL     string `json:"base_url"`
	MaxBodySize int64  `json:"max_body_size"`
	RateLimit   int    `json:"rate_limit"` // max requests per minute per trigger
}

// WebhookServer is a lightweight HTTP server that receives external webhook events.
type WebhookServer struct {
	router  *Router
	mu      sync.Mutex
	server  *http.Server
	config  WebhookConfig
	limiter *rateLimiter
}

// NewWebhookServer creates a new WebhookServer.
func NewWebhookServer(router *Router, cfg WebhookConfig) *WebhookServer {
	if cfg.MaxBodySize == 0 {
		cfg.MaxBodySize = 1 << 20 // 1 MB
	}
	if cfg.RateLimit == 0 {
		cfg.RateLimit = 60
	}
	return &WebhookServer{
		router:  router,
		config:  cfg,
		limiter: newRateLimiter(cfg.RateLimit),
	}
}

// Start starts the webhook HTTP server. Blocks until the server shuts down.
func (ws *WebhookServer) Start() error {
	mux := http.NewServeMux()
	mux.HandleFunc("/hooks/", ws.handleHook)

	addr := fmt.Sprintf("%s:%d", ws.config.Host, ws.config.Port)
	srv := &http.Server{
		Addr:         addr,
		Handler:      mux,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
	}
	ws.mu.Lock()
	ws.server = srv
	ws.mu.Unlock()

	log.WithField("addr", addr).Info("Webhook server starting")
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("webhook server: %w", err)
	}
	return nil
}

// Stop gracefully shuts down the webhook server, waiting for in-flight requests.
func (ws *WebhookServer) Stop() {
	ws.mu.Lock()
	srv := ws.server
	ws.mu.Unlock()
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
}

func writeWebhookJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeWebhookError(w http.ResponseWriter, status int, msg string) {
	writeWebhookJSON(w, status, map[string]string{"error": msg})
}

// BaseURL returns the configured base URL for generating webhook URLs.
func (ws *WebhookServer) BaseURL() string {
	return ws.config.BaseURL
}

// handleHook routes:
//
//	POST /hooks/{triggerID}      — receive a webhook
//	GET  /hooks/{triggerID}/ping — connectivity test
func (ws *WebhookServer) handleHook(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/hooks/")
	path = strings.TrimSuffix(path, "/")

	parts := strings.SplitN(path, "/", 2)
	triggerID := parts[0]

	if triggerID == "" {
		writeWebhookError(w, http.StatusBadRequest, "trigger_id required")
		return
	}

	// GET /hooks/{id}/ping
	if r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "ping" {
		ws.handlePing(w, triggerID)
		return
	}

	if r.Method != http.MethodPost {
		writeWebhookError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	// Verify trigger existence before allocating rate-limiter state so random
	// unknown trigger IDs cannot exhaust memory.
	t, err := ws.router.GetTrigger(triggerID)
	if err != nil {
		log.WithError(err).WithField("trigger_id", triggerID).Warn("Webhook trigger lookup failed")
		writeWebhookError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if t == nil {
		writeWebhookError(w, http.StatusNotFound, "trigger not found")
		return
	}
	if !t.Enabled {
		writeWebhookError(w, http.StatusConflict, "trigger disabled")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, ws.config.MaxBodySize+1))
	if err != nil {
		writeWebhookError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	if int64(len(body)) > ws.config.MaxBodySize {
		writeWebhookError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}

	// Collect normalized headers
	headers := make(map[string]string)
	for k, v := range r.Header {
		if len(v) > 0 {
			headers[strings.ToLower(k)] = v[0]
		}
	}

	// Verify webhook signature before recording into the rate-limiter map so
	// unauthenticated requests cannot pollute limiter state or starve valid callers.
	evt := Event{
		Type:      "webhook",
		Source:    triggerID,
		Headers:   headers,
		RawBody:   body,
		Timestamp: time.Now(),
	}
	if t.Secret != "" && !verifySignature(evt, t.Secret) {
		log.WithField("trigger_id", triggerID).Warn("Webhook rejected: signature verification failed")
		writeWebhookError(w, http.StatusForbidden, "signature verification failed")
		return
	}

	if !ws.limiter.allow(triggerID) {
		writeWebhookError(w, http.StatusTooManyRequests, "rate limit exceeded")
		return
	}

	// Parse JSON payload
	var payload map[string]any
	if len(body) > 0 {
		if err := json.Unmarshal(body, &payload); err != nil {
			// Non-JSON body: wrap in a "raw" field
			payload = map[string]any{"raw": string(body)}
		}
	}
	evt.Payload = payload

	result, err := ws.router.DispatchByID(triggerID, evt)
	if err != nil {
		log.WithError(err).WithField("trigger_id", triggerID).Warn("Webhook dispatch failed")
		writeWebhookError(w, http.StatusNotFound, err.Error())
		return
	}

	if !result.OK {
		log.WithField("trigger_id", triggerID).WithField("reason", result.Error).Warn("Webhook rejected")
		status := http.StatusForbidden
		if result.Error == "trigger disabled" {
			status = http.StatusConflict
		}
		writeWebhookError(w, status, result.Error)
		return
	}

	writeWebhookJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"trigger_id": triggerID,
	})
}

func (ws *WebhookServer) handlePing(w http.ResponseWriter, triggerID string) {
	t, err := ws.router.GetTrigger(triggerID)
	if err != nil || t == nil {
		writeWebhookError(w, http.StatusNotFound, "trigger not found")
		return
	}
	if !ws.limiter.allow("ping:" + triggerID) {
		writeWebhookError(w, http.StatusTooManyRequests, "rate limit exceeded")
		return
	}

	// Only expose minimal liveness confirmation; avoid leaking trigger metadata.
	writeWebhookJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"trigger_id": t.ID,
	})
}

const maxRateLimitWindows = 4096

// rateLimiter implements a simple per-key sliding window rate limiter with bounded cardinality.
type rateLimiter struct {
	maxPerMin  int
	maxWindows int
	mu         sync.Mutex
	windows    map[string]*slidingWindow
}

type slidingWindow struct {
	timestamps []time.Time
}

func newRateLimiter(maxPerMin int) *rateLimiter {
	return &rateLimiter{
		maxPerMin:  maxPerMin,
		maxWindows: maxRateLimitWindows,
		windows:    make(map[string]*slidingWindow),
	}
}

func (rl *rateLimiter) allow(key string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	cutoff := now.Add(-time.Minute)

	w, ok := rl.windows[key]
	if !ok {
		limit := rl.maxWindows
		if limit <= 0 {
			limit = maxRateLimitWindows
		}
		if len(rl.windows) >= limit {
			rl.evictEmpty(now)
			// If still at capacity, evict the stalest entry to cap memory deterministically.
			if len(rl.windows) >= limit {
				var oldestKey string
				var oldestTime time.Time
				for k, win := range rl.windows {
					var ts time.Time
					if len(win.timestamps) > 0 {
						ts = win.timestamps[len(win.timestamps)-1]
					}
					if oldestKey == "" || ts.Before(oldestTime) {
						oldestKey = k
						oldestTime = ts
					}
				}
				if oldestKey != "" {
					delete(rl.windows, oldestKey)
				}
			}
		}
		w = &slidingWindow{}
		rl.windows[key] = w
	}

	// Prune old entries
	i := 0
	for i < len(w.timestamps) && w.timestamps[i].Before(cutoff) {
		i++
	}
	w.timestamps = w.timestamps[i:]

	if len(w.timestamps) >= rl.maxPerMin {
		return false
	}

	w.timestamps = append(w.timestamps, now)

	// Periodic cleanup: remove empty windows to prevent unbounded map growth.
	if len(rl.windows) > 64 && now.Unix()%64 == 0 {
		rl.evictEmpty(now)
	}

	return true
}

// evictEmpty removes windows with no recent timestamps.
func (rl *rateLimiter) evictEmpty(now time.Time) {
	cutoff := now.Add(-2 * time.Minute)
	for k, w := range rl.windows {
		if len(w.timestamps) == 0 || w.timestamps[len(w.timestamps)-1].Before(cutoff) {
			delete(rl.windows, k)
		}
	}
}
