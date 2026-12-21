package agent

import (
	"context"
	"strings"

	"xbot/bus"
	"xbot/internal/sessionaddr"
	log "xbot/logger"
)

func (a *Agent) sendPendingAskUserCancelAck(msg bus.InboundMessage) {
	if err := a.sendMessage(msg.Channel, msg.ChatID, "", map[string]string{
		"cancelled": "true",
		"no_patch":  "true",
	}); err != nil {
		log.WithError(err).Warn("Failed to send pending AskUser cancel ack")
	}
}

// isCancelCommand 判定一条入站消息是否是取消命令（/cancel 或其别名 /stop）。
func isCancelCommand(content string) bool {
	switch strings.TrimSpace(strings.ToLower(content)) {
	case "/cancel", "/stop":
		return true
	default:
		return false
	}
}

func (a *Agent) interceptCancel(msg bus.InboundMessage) {
	cancelKey := sessionaddr.Key(msg.Channel, msg.ChatID)
	log.WithField("cancel_key", cancelKey).Info("Received /cancel request")
	a.cancelStateMu.Lock()
	if ch, ok := a.chatCancelCh.Load(cancelKey); ok {
		a.pendingCancel.Store(cancelKey, true)
		sent := false
		select {
		case ch.(chan struct{}) <- struct{}{}:
			sent = true
		default:
			log.WithField("cancel_key", cancelKey).Warn("Cancel signal already sent (buffer full)")
		}
		hadPendingAsk := a.resolvePendingAskUser(msg.Channel, msg.ChatID, "cancelled")
		a.cancelStateMu.Unlock()
		if hadPendingAsk && a.multiSession != nil {
			if sess, err := a.multiSession.GetOrCreateSession(msg.Channel, msg.ChatID); err == nil {
				if _, err := sess.AppendAskAnswer("[cancelled]"); err != nil {
					log.WithError(err).Warn("Failed to append ask_answer for cancelled AskUser (active Run)")
				}
			}
		}
		if sent {
			log.Info("Cancel signal sent to processing goroutine")
			if existingID, ok := a.sessionMsgIDs.Load(qualifyChatID(msg.Channel, msg.ChatID)); ok {
				if id, ok := existingID.(string); ok {
					a.addReactionToMessage(msg.Channel, msg.ChatID, id, "CrossMark")
				}
			}
		}
		return
	}
	if a.resolvePendingAskUser(msg.Channel, msg.ChatID, "cancelled") {
		a.pendingCancel.Delete(cancelKey)
		a.cancelStateMu.Unlock()
		if a.multiSession != nil {
			if sess, err := a.multiSession.GetOrCreateSession(msg.Channel, msg.ChatID); err == nil {
				if _, err := sess.AppendAskAnswer("[cancelled]"); err != nil {
					log.WithError(err).Warn("Failed to append ask_answer for cancelled AskUser")
				}
			}
		}
		if state, ok := a.bgSessionStates.Load(cancelKey); ok {
			a.markSessionIdleAndDrainQueue(state.(*bgSessionState), cancelKey, true)
		}
		a.emitSessionIdleIfNoActiveRun(cancelKey, msg.Channel, msg.ChatID, msg.SenderID)
		a.sendPendingAskUserCancelAck(msg)
		log.WithField("cancel_key", cancelKey).Info("Cancelled pending AskUser prompt")
		return
	}

	if msg.Metadata != nil && msg.Metadata["ask_user_cancel"] == "true" {
		a.cancelStateMu.Unlock()
		log.WithField("cancel_key", cancelKey).Info("AskUser cancel ignored: no active Run and no pending AskUser prompt")
		return
	}

	// Only arm pendingCancel if this session actually has queued or in-flight work.
	hasQueuedWork := false
	if rawState, ok := a.bgSessionStates.Load(cancelKey); ok {
		if ss, ok := rawState.(*bgSessionState); ok && ss != nil {
			ss.queueMu.Lock()
			qLen := len(ss.queue)
			ss.queueMu.Unlock()
			hasQueuedWork = ss.busy.Load() || qLen > 0 || ss.inflightAdmits.Load() > 0
		}
	}
	if !hasQueuedWork {
		a.cancelStateMu.Unlock()
		log.WithField("cancel_key", cancelKey).Info("Cancel ignored: session is idle with no queued messages")
		return
	}
	a.pendingCancel.Store(cancelKey, true)
	a.cancelStateMu.Unlock()
	log.WithField("cancel_key", cancelKey).Info("Cancel pending: request not yet active, will cancel when it starts")
}

func (a *Agent) registerActiveCancelState(cancelKey string, cancelCh chan struct{}, reqCancel context.CancelFunc) bool {
	a.cancelStateMu.Lock()
	defer a.cancelStateMu.Unlock()
	a.runDoneChs.Store(cancelKey, make(chan struct{}))
	a.chatCancelCh.Store(cancelKey, cancelCh)
	_, pending := a.pendingCancel.LoadAndDelete(cancelKey)
	if pending {
		reqCancel()
	}
	return pending
}

func (a *Agent) finishActiveCancelState(cancelKey string, reqCtx context.Context, reqCancel context.CancelFunc) bool {
	a.cancelStateMu.Lock()
	defer a.cancelStateMu.Unlock()
	if _, pending := a.pendingCancel.LoadAndDelete(cancelKey); pending {
		reqCancel()
	}
	wasCancelled := reqCtx.Err() == context.Canceled
	a.chatCancelCh.Delete(cancelKey)
	reqCancel()
	a.closeRunDone(cancelKey)
	return wasCancelled
}

// closeRunDone 关闭该会话当前轮的 run-done 通道（幂等）。
// 调用方必须持有 cancelStateMu。
func (a *Agent) closeRunDone(cancelKey string) {
	if v, ok := a.runDoneChs.LoadAndDelete(cancelKey); ok {
		if done, ok := v.(chan struct{}); ok {
			close(done)
		}
	}
}

// ActiveRunDone 返回该会话当前轮的完成信号通道。
func (a *Agent) ActiveRunDone(ch, chatID string) (<-chan struct{}, bool) {
	if ch == "" || chatID == "" {
		return nil, false
	}
	cancelKey := sessionaddr.Key(ch, chatID)
	a.cancelStateMu.Lock()
	defer a.cancelStateMu.Unlock()
	if _, active := a.chatCancelCh.Load(cancelKey); !active {
		return nil, false
	}
	if v, ok := a.runDoneChs.Load(cancelKey); ok {
		if done, ok := v.(chan struct{}); ok {
			return done, true
		}
	}
	return nil, false
}
