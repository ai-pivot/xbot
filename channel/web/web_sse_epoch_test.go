package web

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"xbot/protocol"
)

func TestSSEResume_EpochMismatchForcesResyncEvenWhenStreamAdvanced(t *testing.T) {
	db := newTestDB(t)
	wc, _ := newTestWebChannel(t, db)
	server := startTestServer(t, wc)
	adminCookie := loginTestAdmin(t, server.URL)
	if _, err := db.Conn().Exec("INSERT INTO tenants (channel, chat_id) VALUES (?, ?)", "web", "web-1"); err != nil {
		t.Fatal(err)
	}

	// Advance streamLastSeq to 5 (> client's stale lastSeq=1).
	for i := 1; i <= 5; i++ {
		wc.hub.sendToSession("web", "web-1", protocol.WSMessage{
			Type:    protocol.MsgTypeText,
			Content: fmt.Sprintf("msg-%d", i),
		})
	}

	req, err := http.NewRequest(http.MethodGet, server.URL+"/api/sse?chat_id=web-1&channel=web&last_event_id=1&epoch=stale_old_epoch", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(adminCookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	ev := readSSEEvent(t, bufio.NewReader(resp.Body))
	msg := assertSSEResyncControl(t, ev, "web", "web-1")
	if msg.Epoch != ServerEpoch() || msg.Epoch == "" {
		t.Fatalf("resync epoch = %q, want non-empty ServerEpoch %q", msg.Epoch, ServerEpoch())
	}
	if msg.Metadata["baseline_seq"] != "5" {
		t.Fatalf("baseline_seq = %q, want \"5\"", msg.Metadata["baseline_seq"])
	}
}

type safeBatchSSEWriter struct {
	mu      sync.Mutex
	header  http.Header
	buf     bytes.Buffer
	flushes int
	onFlush func(flushNum int)
}

func newSafeBatchSSEWriter(onFlush func(flushNum int)) *safeBatchSSEWriter {
	return &safeBatchSSEWriter{
		header:  make(http.Header),
		onFlush: onFlush,
	}
}

func (w *safeBatchSSEWriter) Header() http.Header { return w.header }
func (w *safeBatchSSEWriter) WriteHeader(int)     {}
func (w *safeBatchSSEWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}
func (w *safeBatchSSEWriter) Flush() {
	w.mu.Lock()
	w.flushes++
	n := w.flushes
	cb := w.onFlush
	w.mu.Unlock()
	if cb != nil {
		cb(n)
	}
}
func (w *safeBatchSSEWriter) snapshot() (int, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flushes, w.buf.String()
}

func TestCatchUpSSE_Exceeding16BatchesContinuesWithoutStall(t *testing.T) {
	wc, _ := newTestWebChannel(t, nil)
	sel := SessionSelector{Channel: "web", ChatID: "web-batches"}
	stream := wc.getEventStream(sessionRouteKey(sel.Channel, sel.ChatID))

	pushEvent := func(idx int) {
		stream.push(protocol.WSMessage{
			Type:         protocol.MsgTypeText,
			Seq:          stream.nextSeq(),
			Channel:      sel.Channel,
			ChatID:       sel.ChatID,
			RouteChannel: sel.Channel,
			RouteChatID:  sel.ChatID,
			Content:      fmt.Sprintf("event-%d", idx),
		})
	}

	// Seed 1 initial event in the ring buffer (seq=1).
	pushEvent(1)

	fw := newSafeBatchSSEWriter(func(flushNum int) {
		// On each of the first 17 flushes, append one MORE ring-buffer event
		// WITHOUT pushing to sendCh, forcing catchUpSSE past maxSSEBatchesPerCall (16)
		// so batch 17+ relies strictly on the statelessSig re-poke.
		if flushNum <= maxSSEBatchesPerCall+1 {
			pushEvent(flushNum + 1)
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &Client{
		connType:       clientConnTypeSSE,
		w:              fw,
		flusher:        fw,
		sendCh:         make(chan protocol.WSMessage, webSendChBufSize),
		statelessSig:   make(chan struct{}, 1),
		done:           make(chan struct{}),
		hub:            wc.hub,
		chatID:         sel.ChatID,
		sessionChannel: sel.Channel,
		lastSentSeq:    0,
	}
	wc.hub.addClient("batch-client", client)
	defer wc.hub.removeClient("batch-client")
	wc.hub.subscribe("batch-client", sessionRouteKey(sel.Channel, sel.ChatID))

	done := make(chan struct{})
	go func() {
		defer close(done)
		client.statelessSig <- struct{}{}
		wc.sseWriteLoopCore(ctx, client)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, body := fw.snapshot()
		if bytes.Contains([]byte(body), []byte(`"content":"event-18"`)) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	flushes, body := fw.snapshot()
	if !bytes.Contains([]byte(body), []byte(`"content":"event-18"`)) {
		t.Fatalf("SSE write loop stalled before draining event-18; flushes=%d body=%s", flushes, body)
	}
}
