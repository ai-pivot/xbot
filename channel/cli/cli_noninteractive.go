package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	ch "xbot/channel"

	log "xbot/logger"
)

// ---------------------------------------------------------------------------
// NonInteractiveChannel (非交互模式，单次执行)
// ---------------------------------------------------------------------------

// NonInteractiveChannel 非交互模式渠道，用于管道/参数模式。
// 收到完整消息后打印到 stdout 并设置退出标志。
// NOTE: msgBus is no longer used — kept as struct for compatibility with tests.
type NonInteractiveChannel struct {
	msgCh    chan ch.OutboundMsg
	stopCh   chan struct{}
	stopOnce sync.Once
	done     chan struct{}
	doneOnce sync.Once // ensures close(done) is called exactly once
	out      io.Writer // output writer (defaults to os.Stdout)
	errMu    sync.Mutex
	lastErr  error
}

// NewNonInteractiveChannel 创建非交互模式渠道
func NewNonInteractiveChannel() *NonInteractiveChannel {
	c := &NonInteractiveChannel{
		msgCh:  make(chan ch.OutboundMsg, 256),
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
		out:    os.Stdout,
	}
	// 启动消息接收 goroutine
	go c.run()
	return c
}

func (c *NonInteractiveChannel) writer() io.Writer {
	if c.out != nil {
		return c.out
	}
	return os.Stdout
}

func (c *NonInteractiveChannel) setLastErr(err error) {
	if err == nil {
		return
	}
	c.errMu.Lock()
	c.lastErr = err
	c.errMu.Unlock()
}

// LastErr returns the last outbound error received (if any), allowing callers
// to exit with a non-zero status code.
func (c *NonInteractiveChannel) LastErr() error {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	return c.lastErr
}

func (c *NonInteractiveChannel) run() {
	var prevContent string
	w := c.writer()
	for {
		select {
		case <-c.stopCh:
			c.doneOnce.Do(func() { close(c.done) })
			return
		case msg, ok := <-c.msgCh:
			if !ok {
				c.doneOnce.Do(func() { close(c.done) })
				return
			}
			if msg.Error != nil {
				c.setLastErr(msg.Error)
			}
			content := msg.Content
			if strings.HasPrefix(content, "__FEISHU_CARD__") {
				content = ch.ConvertFeishuCard(content)
			}
			if msg.IsPartial {
				// 流式部分消息：仅当前缀匹配时增量输出；若内容被重置则输出完整新内容
				if strings.HasPrefix(content, prevContent) {
					if len(content) > len(prevContent) {
						fmt.Fprint(w, content[len(prevContent):])
					}
				} else if content != "" {
					if prevContent != "" && !strings.HasSuffix(prevContent, "\n") {
						fmt.Fprintln(w)
					}
					fmt.Fprint(w, content)
				}
				prevContent = content
			} else {
				// 完整消息：前缀匹配时输出剩余部分；若最终回复更短或内容重置，输出完整最终内容
				if strings.HasPrefix(content, prevContent) {
					if len(content) > len(prevContent) {
						fmt.Fprint(w, content[len(prevContent):])
					}
				} else if content != "" {
					if prevContent != "" && !strings.HasSuffix(prevContent, "\n") {
						fmt.Fprintln(w)
					}
					fmt.Fprint(w, content)
				}
				fmt.Fprintln(w)
				c.doneOnce.Do(func() { close(c.done) })
				return
			}
		}
	}
}

func (c *NonInteractiveChannel) Name() string { return "cli" }
func (c *NonInteractiveChannel) Start() error { return nil }
func (c *NonInteractiveChannel) Stop() {
	c.stopOnce.Do(func() {
		if c.stopCh != nil {
			close(c.stopCh)
		}
	})
	c.doneOnce.Do(func() { close(c.done) })
}

func (c *NonInteractiveChannel) Send(msg ch.OutboundMsg) (string, error) {
	if msg.Error != nil {
		c.setLastErr(msg.Error)
	}
	select {
	case <-c.stopCh:
		return "", fmt.Errorf("non-interactive channel stopped")
	case <-c.done:
		return "", nil
	default:
	}
	if !msg.IsPartial {
		// Never silently drop the final message — wait for queue space or shutdown.
		select {
		case c.msgCh <- msg:
			return "", nil
		case <-c.stopCh:
			return "", fmt.Errorf("non-interactive channel stopped")
		case <-c.done:
			return "", nil
		}
	}
	select {
	case c.msgCh <- msg:
	default:
		log.WithField("channel", "non-interactive").Warn("Partial message dropped: buffer full")
	}
	return "", nil
}

func (c *NonInteractiveChannel) WaitDone() { <-c.done }
