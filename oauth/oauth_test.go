package oauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mockProvider struct {
	name          string
	exchangeCount int32
}

func (p *mockProvider) Name() string { return p.name }
func (p *mockProvider) BuildAuthURL(state string, scopes []string) string {
	return "https://auth.example.com/authorize?state=" + state
}
func (p *mockProvider) ExchangeCode(ctx context.Context, code string) (*Token, error) {
	atomic.AddInt32(&p.exchangeCount, 1)
	time.Sleep(15 * time.Millisecond)
	return &Token{
		AccessToken: "tok-" + code,
		ExpiresAt:   time.Now().Add(time.Hour),
	}, nil
}
func (p *mockProvider) RefreshToken(ctx context.Context, refreshToken string) (*Token, error) {
	return &Token{AccessToken: "refreshed", ExpiresAt: time.Now().Add(time.Hour)}, nil
}
func (p *mockProvider) GetClient(accessToken string) any { return accessToken }

type memTokenStorage struct {
	mu     sync.Mutex
	tokens map[string]*Token
}

func newMemTokenStorage() *memTokenStorage {
	return &memTokenStorage{tokens: make(map[string]*Token)}
}

func (s *memTokenStorage) GetToken(ctx context.Context, provider, channel, chatID string) (*Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tokens[provider+":"+channel+":"+chatID], nil
}

func (s *memTokenStorage) SetToken(ctx context.Context, provider, channel, chatID string, token *Token) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[provider+":"+channel+":"+chatID] = token
	return nil
}

func (s *memTokenStorage) DeleteToken(ctx context.Context, provider, channel, chatID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tokens, provider+":"+channel+":"+chatID)
	return nil
}

func (s *memTokenStorage) ListTokens(ctx context.Context, channel, chatID string) ([]string, error) {
	return nil, nil
}

func (s *memTokenStorage) Close() error { return nil }

func TestManager_GetFlowRejectsExpired(t *testing.T) {
	mgr := NewManager(newMemTokenStorage())
	mgr.RegisterProvider(&mockProvider{name: "demo"})

	_, state, err := mgr.StartFlow("demo", "web", "chat1", nil)
	if err != nil {
		t.Fatalf("StartFlow: %v", err)
	}
	if _, ok := mgr.GetFlow(state); !ok {
		t.Fatal("fresh flow should be retrievable")
	}

	// Expire the flow
	mgr.mu.Lock()
	mgr.flows[state].CreatedAt = time.Now().Add(-(defaultFlowTTL + time.Minute))
	mgr.mu.Unlock()

	if _, ok := mgr.GetFlow(state); ok {
		t.Fatal("expired flow must not be returned by GetFlow")
	}
	if _, err := mgr.CompleteFlow(context.Background(), state, "code123"); err == nil {
		t.Fatal("expired flow must be rejected by CompleteFlow")
	}
}

func TestManager_CompleteFlowAtomicSingleUsePreventsReplay(t *testing.T) {
	prov := &mockProvider{name: "demo"}
	mgr := NewManager(newMemTokenStorage())
	mgr.RegisterProvider(prov)

	_, state, err := mgr.StartFlow("demo", "web", "chat1", nil)
	if err != nil {
		t.Fatalf("StartFlow: %v", err)
	}

	const workers = 8
	var wg sync.WaitGroup
	var succeeded int32
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := mgr.CompleteFlow(context.Background(), state, "authcode"); err == nil {
				atomic.AddInt32(&succeeded, 1)
			}
		}()
	}
	wg.Wait()

	if succeeded != 1 {
		t.Fatalf("expected exactly 1 CompleteFlow to succeed (no replay), got %d", succeeded)
	}
	if atomic.LoadInt32(&prov.exchangeCount) != 1 {
		t.Fatalf("expected ExchangeCode called once, got %d", prov.exchangeCount)
	}
}

func TestServer_HandleCallback(t *testing.T) {
	prov := &mockProvider{name: "demo"}
	store := newMemTokenStorage()
	mgr := NewManager(store)
	mgr.RegisterProvider(prov)

	_, state, err := mgr.StartFlow("demo", "web", "chat1", nil)
	if err != nil {
		t.Fatalf("StartFlow: %v", err)
	}

	srv := NewServer(Config{Enable: true, BaseURL: "http://localhost:8081"}, mgr)
	req := httptest.NewRequest(http.MethodGet, "/oauth/callback?state="+state+"&code=secret-code-123", nil)
	rec := httptest.NewRecorder()
	srv.handleCallback(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	// Replaying the exact same callback must fail with 400 Bad Request
	rec2 := httptest.NewRecorder()
	srv.handleCallback(rec2, req)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on replayed state, got %d", rec2.Code)
	}
}
