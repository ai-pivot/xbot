package channel

import (
	"context"
	"fmt"
	"sync"
	"time"

	"xbot/bus"
	"xbot/clipanic"
	log "xbot/logger"
)

const (
	dispatcherChannelQueueSize = 256
	dispatcherEnqueueTimeout   = 5 * time.Second
)

type channelRunner struct {
	ch        Channel
	queue     chan OutboundMsg
	stopCh    chan struct{}
	stopOnce  sync.Once
	startOnce sync.Once
}

func newChannelRunner(ch Channel) *channelRunner {
	return &channelRunner{
		ch:     ch,
		queue:  make(chan OutboundMsg, dispatcherChannelQueueSize),
		stopCh: make(chan struct{}),
	}
}

func (r *channelRunner) stop() {
	r.stopOnce.Do(func() {
		close(r.stopCh)
	})
}

// Dispatcher 出站消息分发器
type Dispatcher struct {
	channels map[string]*channelRunner
	bus      *bus.MessageBus
	done     chan struct{}
	stopOnce sync.Once
	mu       sync.RWMutex
}

// NewDispatcher 创建分发器
func NewDispatcher(msgBus *bus.MessageBus) *Dispatcher {
	return &Dispatcher{
		channels: make(map[string]*channelRunner),
		bus:      msgBus,
		done:     make(chan struct{}),
	}
}

// Register 注册渠道
func (d *Dispatcher) Register(ch Channel) {
	runner := newChannelRunner(ch)
	d.mu.Lock()
	old := d.channels[ch.Name()]
	d.channels[ch.Name()] = runner
	d.mu.Unlock()
	if old != nil {
		old.stop()
	}
	log.WithField("channel", ch.Name()).Info("Channel registered")
}

// Run 启动出站消息分发循环
func (d *Dispatcher) Run() {
	log.Info("Outbound dispatcher started")
	for {
		select {
		case <-d.done:
			return
		case msg, ok := <-d.bus.Outbound:
			if !ok {
				log.Info("Outbound channel closed, dispatcher exiting")
				return
			}
			outMsg := OutboundMsg{
				Channel:     msg.Channel,
				ChatID:      msg.ChatID,
				Content:     msg.Content,
				Media:       msg.Media,
				Metadata:    msg.Metadata,
				TurnID:      msg.TurnID,
				IsPartial:   msg.IsPartial,
				WaitingUser: msg.WaitingUser,
				ToolsUsed:   msg.ToolsUsed,
				Error:       msg.Error,
			}
			d.mu.RLock()
			runner, ok := d.channels[outMsg.Channel]
			d.mu.RUnlock()
			if !ok {
				log.WithField("channel", outMsg.Channel).Warn("Unknown channel, dropping message")
				continue
			}
			d.enqueue(runner, outMsg)
		}
	}
}

func (d *Dispatcher) enqueue(runner *channelRunner, outMsg OutboundMsg) {
	runner.startOnce.Do(func() {
		go d.runChannelWorker(runner)
	})

	// Fast path: non-blocking enqueue preserves per-channel FIFO ordering
	// without letting a slow channel stall other channels.
	select {
	case <-d.done:
		return
	case <-runner.stopCh:
		return
	default:
	}

	select {
	case runner.queue <- outMsg:
		return
	default:
	}

	if outMsg.IsPartial {
		log.WithField("channel", outMsg.Channel).Warn("Channel outbound queue full, dropping partial message")
		return
	}

	timer := time.NewTimer(dispatcherEnqueueTimeout)
	defer timer.Stop()
	select {
	case runner.queue <- outMsg:
	case <-runner.stopCh:
	case <-d.done:
	case <-timer.C:
		log.WithField("channel", outMsg.Channel).Error("Channel outbound queue full, timed out dropping message")
	}
}

func (d *Dispatcher) runChannelWorker(runner *channelRunner) {
	for {
		select {
		case <-d.done:
			return
		case <-runner.stopCh:
			return
		case outMsg := <-runner.queue:
			d.sendToChannel(runner.ch, outMsg)
		}
	}
}

func (d *Dispatcher) sendToChannel(ch Channel, outMsg OutboundMsg) {
	if _, err := func() (ret string, err error) {
		defer func() {
			if r := recover(); r != nil {
				clipanic.Report("channel.Dispatcher.Send", outMsg, r)
				log.WithField("channel", outMsg.Channel).Errorf("Channel.Send panic: %v", r)
				err = fmt.Errorf("channel %s panic: %v", outMsg.Channel, r)
			}
		}()
		return ch.Send(outMsg)
	}(); err != nil {
		log.WithError(err).WithField("channel", outMsg.Channel).Error("Failed to send message")
	}
}

// Stop 停止分发器
func (d *Dispatcher) Stop() {
	d.stopOnce.Do(func() {
		close(d.done)
		d.mu.RLock()
		runners := make([]*channelRunner, 0, len(d.channels))
		for _, r := range d.channels {
			runners = append(runners, r)
		}
		d.mu.RUnlock()
		for _, r := range runners {
			r.stop()
			r.ch.Stop()
		}
	})
}

// Unregister removes a channel from the dispatcher and stops it.
// This ensures goroutines are cleaned up when channels are removed.
func (d *Dispatcher) Unregister(name string) {
	d.mu.Lock()
	runner, ok := d.channels[name]
	if ok {
		delete(d.channels, name)
	}
	d.mu.Unlock()
	if ok {
		runner.stop()
		runner.ch.Stop()
		log.WithField("channel", name).Info("Channel unregistered and stopped")
	} else {
		log.WithField("channel", name).Warn("Channel not found for unregister")
	}
}

// SendMessage implements bus.MessageSender.
func (d *Dispatcher) SendMessage(channelName, chatID, content string) (string, error) {
	return d.SendDirect(OutboundMsg{
		Channel: channelName,
		ChatID:  chatID,
		Content: content,
	})
}

// SendMessageCtx implements bus.MessageSenderCtx.
// Propagates ctx to AgentChannel so pending RPCs can be cancelled by the caller.
func (d *Dispatcher) SendMessageCtx(ctx context.Context, channelName, chatID, content string) (string, error) {
	return d.SendDirect(OutboundMsg{
		Channel: channelName,
		ChatID:  chatID,
		Content: content,
		Ctx:     ctx,
	})
}

// Compile-time interface check
var _ bus.MessageSender = (*Dispatcher)(nil)
var _ bus.MessageSenderCtx = (*Dispatcher)(nil)

// SendDirect 同步发送消息到指定渠道，返回平台消息 ID
func (d *Dispatcher) SendDirect(msg OutboundMsg) (string, error) {
	d.mu.RLock()
	runner, ok := d.channels[msg.Channel]
	d.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("unknown channel: %s", msg.Channel)
	}
	return runner.ch.Send(msg)
}

// GetChannel 获取渠道
func (d *Dispatcher) GetChannel(name string) (Channel, bool) {
	d.mu.RLock()
	runner, ok := d.channels[name]
	d.mu.RUnlock()
	if !ok {
		return nil, false
	}
	return runner.ch, true
}

// EnabledChannels 返回已注册的渠道列表
func (d *Dispatcher) EnabledChannels() []string {
	d.mu.RLock()
	names := make([]string, 0, len(d.channels))
	for name := range d.channels {
		names = append(names, name)
	}
	d.mu.RUnlock()
	return names
}

// RangeChannels iterates over all registered channels, calling fn for each.
// If fn returns false, iteration stops. This is the canonical way to
// broadcast to all channels (including plugin channels) without hardcoding
// channel names. The caller should type-assert to the desired interface
// (ProgressSender, SessionStateSender, etc.) to filter.
func (d *Dispatcher) RangeChannels(fn func(name string, ch Channel) bool) {
	d.mu.RLock()
	type entry struct {
		name string
		ch   Channel
	}
	entries := make([]entry, 0, len(d.channels))
	for name, runner := range d.channels {
		entries = append(entries, entry{name, runner.ch})
	}
	d.mu.RUnlock()
	for _, e := range entries {
		if !fn(e.name, e.ch) {
			return
		}
	}
}
