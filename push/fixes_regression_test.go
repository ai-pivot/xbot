package push

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
	"xbot/config"
	"xbot/storage"
)

func TestWebPush_StatusClassificationDoesNotDeleteOn400_401_403(t *testing.T) {
	priv, pub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatalf("GenerateVAPIDKeys: %v", err)
	}
	// Dummy valid subscription key pair (65-byte uncompressed P-256 point + 16-byte auth).
	p256dh := "BNcRdreALRFXTkOOUHK1EtK2wtaz5Ry4YfYCA_0QTpQtUbVlUls0VJXg7A8u-Ts1XbjhazAkj7I99e8QcYP7DkM"
	auth := "tBHItJI5svbpez7KI4CCXg"

	cases := []struct {
		status int
		want   ErrorKind
	}{
		{http.StatusBadRequest, Drop},
		{http.StatusUnauthorized, Drop},
		{http.StatusForbidden, Drop},
		{http.StatusNotFound, Permanent},
		{http.StatusGone, Permanent},
		{http.StatusTooManyRequests, Transient},
		{http.StatusInternalServerError, Transient},
	}

	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte("status response"))
		}))
		p, err := NewWebPush(config.WebPushConfig{
			Subject:           "mailto:test@example.com",
			VAPIDPublic:       pub,
			VAPIDPrivate:      priv,
			EndpointAllowlist: []string{"127.0.0.1"},
		})
		if err != nil {
			srv.Close()
			t.Fatalf("NewWebPush: %v", err)
		}
		target := storage.PushTarget{
			Provider: "webpush",
			Platform: "web",
			Address:  srv.URL,
			Metadata: map[string]string{"p256dh": p256dh, "auth": auth},
		}
		sendErr := p.Send(context.Background(), target, Event{Kind: KindTurnDone, ChatID: "c1", Title: "t", Body: "b"})
		srv.Close()
		if sendErr == nil {
			t.Fatalf("status %d: expected error", tc.status)
		}
		if got := ErrorKindOf(sendErr); got != tc.want {
			t.Errorf("status %d: ErrorKindOf = %v, want %v (err=%v)", tc.status, got, tc.want, sendErr)
		}
	}
}

func TestWebPush_RedirectBlocksDisallowedHost(t *testing.T) {
	p, err := NewWebPush(config.WebPushConfig{
		Subject:           "mailto:test@example.com",
		VAPIDPublic:       "pub",
		VAPIDPrivate:      "priv",
		EndpointAllowlist: []string{"fcm.googleapis.com"},
	})
	if err != nil {
		t.Fatalf("NewWebPush: %v", err)
	}
	if p.client.CheckRedirect == nil {
		t.Fatal("expected CheckRedirect to be configured")
	}

	badURL, _ := url.Parse("http://169.254.169.254/latest/meta-data")
	if err := p.client.CheckRedirect(&http.Request{URL: badURL}, []*http.Request{{}}); err == nil {
		t.Fatal("CheckRedirect must block redirect to disallowed/non-https host")
	}
	goodURL, _ := url.Parse("https://sub.fcm.googleapis.com/push")
	if err := p.client.CheckRedirect(&http.Request{URL: goodURL}, []*http.Request{{}}); err != nil {
		t.Fatalf("CheckRedirect should allow allowlisted https host: %v", err)
	}
}

func TestNotifier_BusySinceExpiredEntriesPruned(t *testing.T) {
	n := NewNotifier(Options{Workers: 1})
	defer n.Close()

	// Seed 130 stale busySince entries older than busySinceTTL.
	staleTS := time.Now().Add(-busySinceTTL - time.Minute).Unix()
	n.mu.Lock()
	for i := 0; i < 130; i++ {
		n.busySince["web:stale_"+string(rune(i+1))] = staleTS
	}
	n.mu.Unlock()

	// Recording a fresh busy event should prune the expired entries.
	n.Notify(Event{Action: "busy", Channel: "web", ChatID: "fresh"})

	n.mu.Lock()
	remaining := len(n.busySince)
	_, hasFresh := n.busySince["web:fresh"]
	n.mu.Unlock()

	if !hasFresh || remaining != 1 {
		t.Fatalf("expected stale busySince entries pruned leaving only fresh (remaining=%d, hasFresh=%v)", remaining, hasFresh)
	}
}
