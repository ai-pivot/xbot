package channel

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xbot/bus"
)

// TestDispatcher_ForwardsTurnID 验证 final reply 的 turn_id 从 bus.OutboundMessage
// 端到端传递到 channel.OutboundMsg —— 这是之前 turn_id 丢失（空 DOM / assistant
// 重复）bug 的修复点：bus.OutboundMessage 曾缺 TurnID 字段，Dispatcher 也未传递，
// 导致 WSMessage 顶层 turn_id 被 omitempty 省略。
func TestDispatcher_ForwardsTurnID(t *testing.T) {
	msgBus := bus.NewMessageBus()
	d := NewDispatcher(msgBus)
	mc := NewMockChannel("web", msgBus)
	d.Register(mc)
	go d.Run()
	defer d.Stop()

	msgBus.Outbound <- bus.OutboundMessage{
		Channel: "web",
		ChatID:  "chat-1",
		Content: "hello",
		TurnID:  1366,
	}

	if !mc.WaitForOutbound(time.Second) {
		t.Fatal("no outbound message received")
	}
	out := mc.LastOutbound()
	if out == nil {
		t.Fatal("LastOutbound returned nil")
	}
	if out.TurnID != 1366 {
		t.Fatalf("OutboundMsg.TurnID = %d, want 1366", out.TurnID)
	}
}

// TestDispatcher_ForwardsTurnIDZero 验证无 turn_id（工具中途发送等场景）时
// 传递 0，不伪造。
func TestDispatcher_ForwardsTurnIDZero(t *testing.T) {
	msgBus := bus.NewMessageBus()
	d := NewDispatcher(msgBus)
	mc := NewMockChannel("web", msgBus)
	d.Register(mc)
	go d.Run()
	defer d.Stop()

	msgBus.Outbound <- bus.OutboundMessage{
		Channel: "web",
		ChatID:  "chat-1",
		Content: "tool output",
	}

	if !mc.WaitForOutbound(time.Second) {
		t.Fatal("no outbound message received")
	}
	if out := mc.LastOutbound(); out == nil || out.TurnID != 0 {
		t.Fatalf("OutboundMsg.TurnID = %v, want 0", out)
	}
}

type blockingTestChannel struct {
	name      string
	sendBlock chan struct{}
	sendFn    func(OutboundMsg) (string, error)
	stopFn    func()
	stopCalls atomic.Int32
}

func (c *blockingTestChannel) Name() string { return c.name }
func (c *blockingTestChannel) Start() error { return nil }
func (c *blockingTestChannel) Stop() {
	c.stopCalls.Add(1)
	if c.stopFn != nil {
		c.stopFn()
	}
}
func (c *blockingTestChannel) Send(msg OutboundMsg) (string, error) {
	if c.sendBlock != nil {
		<-c.sendBlock
	}
	if c.sendFn != nil {
		return c.sendFn(msg)
	}
	return "", nil
}

func TestDispatcher_DoubleStopSafe(t *testing.T) {
	msgBus := bus.NewMessageBus()
	d := NewDispatcher(msgBus)
	ch := &blockingTestChannel{name: "web"}
	d.Register(ch)
	go d.Run()

	// Double Stop must not panic and should only stop channels once.
	d.Stop()
	d.Stop()
	if got := ch.stopCalls.Load(); got != 1 {
		t.Fatalf("Stop called %d times, want 1", got)
	}
}

func TestDispatcher_StopNoDeadlockOnReentry(t *testing.T) {
	msgBus := bus.NewMessageBus()
	d := NewDispatcher(msgBus)
	reentered := make(chan struct{})
	var closeOnce sync.Once
	ch := &blockingTestChannel{
		name: "reentrant",
		stopFn: func() {
			// Previously deadlocked because Stop() held d.mu.RLock() while calling ch.Stop().
			d.Unregister("reentrant")
			closeOnce.Do(func() { close(reentered) })
		},
	}
	d.Register(ch)
	go d.Run()

	done := make(chan struct{})
	go func() {
		d.Stop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Dispatcher.Stop deadlocked when ch.Stop re-entered Dispatcher")
	}
	select {
	case <-reentered:
	case <-time.After(time.Second):
		t.Fatal("ch.Stop did not run")
	}
}

func TestDispatcher_SlowChannelDoesNotBlockFastChannel(t *testing.T) {
	msgBus := bus.NewMessageBus()
	d := NewDispatcher(msgBus)

	unblockSlow := make(chan struct{})
	defer close(unblockSlow)
	slowStarted := make(chan struct{}, 1)
	slowCh := &blockingTestChannel{
		name: "feishu",
		sendFn: func(msg OutboundMsg) (string, error) {
			select {
			case slowStarted <- struct{}{}:
			default:
			}
			<-unblockSlow
			return "", nil
		},
	}

	var mu sync.Mutex
	var fastOrder []string
	fastDone := make(chan struct{})
	fastCh := &blockingTestChannel{
		name: "web",
		sendFn: func(msg OutboundMsg) (string, error) {
			mu.Lock()
			fastOrder = append(fastOrder, msg.Content)
			n := len(fastOrder)
			mu.Unlock()
			if n == 3 {
				close(fastDone)
			}
			return "", nil
		},
	}

	d.Register(slowCh)
	d.Register(fastCh)
	go d.Run()
	defer d.Stop()

	// Block the slow channel first.
	msgBus.Outbound <- bus.OutboundMessage{Channel: "feishu", ChatID: "c1", Content: "slow-1"}
	select {
	case <-slowStarted:
	case <-time.After(time.Second):
		t.Fatal("slow channel never started Send")
	}

	// Fast channel messages must still arrive promptly and in FIFO order.
	msgBus.Outbound <- bus.OutboundMessage{Channel: "web", ChatID: "w1", Content: "fast-1"}
	msgBus.Outbound <- bus.OutboundMessage{Channel: "web", ChatID: "w1", Content: "fast-2"}
	msgBus.Outbound <- bus.OutboundMessage{Channel: "web", ChatID: "w1", Content: "fast-3"}

	select {
	case <-fastDone:
	case <-time.After(2 * time.Second):
		t.Fatal("fast channel was head-of-line blocked by slow channel")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(fastOrder) != 3 || fastOrder[0] != "fast-1" || fastOrder[1] != "fast-2" || fastOrder[2] != "fast-3" {
		t.Fatalf("fast channel order = %v, want [fast-1 fast-2 fast-3]", fastOrder)
	}
}
