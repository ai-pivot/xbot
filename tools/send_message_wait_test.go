package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSendMessage_WaitReplyAndCorrelation(t *testing.T) {
	tool := &SendMessageTool{}
	var gotCaller CallerScope
	var gotAddr, gotContent, gotCorr string
	var gotWait bool
	var gotTimeout time.Duration

	ctx := &ToolContext{
		Ctx:              context.Background(),
		Channel:          "agent",
		ChatID:           "web:web-4/lead/1",
		CallerSessionKey: "web:web-4/lead/1",
		OriginUserID:     "user-1",
		InteractiveSendReviveFn: func(_ context.Context, req InteractiveSendRequest) (bool, string, error) {
			gotCaller = req.Caller
			gotAddr = req.TargetAddr
			gotContent = req.Content
			gotCorr = req.CorrelationID
			gotWait = req.WaitReply
			gotTimeout = req.Timeout
			return true, "revived reply payload", nil
		},
	}

	args, _ := json.Marshal(SendMessageParams{
		To:            "agent:coder/1",
		Message:       "check status",
		CorrelationID: "corr-123",
		WaitReply:     true,
		TimeoutSec:    5,
	})
	res, err := tool.Execute(ctx, string(args))
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if gotCaller.Channel != "agent" || gotCaller.SessionKey != "web:web-4/lead/1" {
		t.Fatalf("caller scope = %+v", gotCaller)
	}
	if gotAddr != "agent:coder/1" || gotContent != "check status" || gotCorr != "corr-123" || !gotWait || gotTimeout != 5*time.Second {
		t.Fatalf("revive args mismatch: addr=%q content=%q corr=%q wait=%v timeout=%v", gotAddr, gotContent, gotCorr, gotWait, gotTimeout)
	}
	if !strings.Contains(res.Summary, "revived reply payload") {
		t.Fatalf("result summary = %q, want revived reply payload", res.Summary)
	}
}

func TestCorrelationWaiter_NotifyUnblocks(t *testing.T) {
	ch, cancel := RegisterCorrelationWaiter("corr-abc")
	defer cancel()

	go func() {
		NotifyCorrelationReply("corr-abc", "async reply")
	}()

	select {
	case got := <-ch:
		if got != "async reply" {
			t.Fatalf("reply = %q, want async reply", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for NotifyCorrelationReply")
	}
}

func TestSendMessage_ReviveFallbackAndHardStop(t *testing.T) {
	tool := &SendMessageTool{}
	sender := &addrRecordingSender{known: map[string]string{"agent:custom": "ephemeral pong"}}

	// handled=false falls through to Dispatcher MessageSender.
	args, _ := json.Marshal(SendMessageParams{To: "agent:custom", Message: "ping"})
	res, err := tool.Execute(&ToolContext{
		Ctx:           context.Background(),
		MessageSender: sender,
		InteractiveSendReviveFn: func(context.Context, InteractiveSendRequest) (bool, string, error) {
			return false, "", nil
		},
	}, string(args))
	if err != nil {
		t.Fatalf("fallback Execute failed: %v", err)
	}
	if len(sender.calls) != 1 || sender.calls[0] != "agent:custom" {
		t.Fatalf("Dispatcher calls = %v, want [agent:custom]", sender.calls)
	}
	if res == nil {
		t.Fatal("expected non-nil result")
	}

	// handled=true + error (e.g. cross-root) must NOT fall through to Dispatcher.
	sender.calls = nil
	_, err = tool.Execute(&ToolContext{
		Ctx:           context.Background(),
		MessageSender: sender,
		InteractiveSendReviveFn: func(context.Context, InteractiveSendRequest) (bool, string, error) {
			return true, "", errors.New("belongs to other parent session")
		},
	}, string(args))
	if err == nil || !strings.Contains(err.Error(), "other parent session") {
		t.Fatalf("expected cross-root error, got %v", err)
	}
	if len(sender.calls) != 0 {
		t.Fatalf("hard-stop must not invoke Dispatcher, got calls %v", sender.calls)
	}
}
