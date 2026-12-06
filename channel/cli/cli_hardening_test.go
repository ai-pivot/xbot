package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"

	ch "xbot/channel"
	"xbot/protocol"
)

func TestApprovalHandler_NilProgramReturnsImmediately(t *testing.T) {
	h := NewCLIApprovalHandler(nil)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	res, err := h.RequestApproval(ctx, protocol.ApprovalRequest{ToolName: "Shell", Command: "rm -rf /"})
	if err == nil {
		t.Fatal("expected error when program is nil")
	}
	if res.Approved {
		t.Fatal("expected Approved=false when program is nil")
	}
}

func TestApprovalPanel_YAndNKeysAndPasteInDenyMode(t *testing.T) {
	m := newCLIModel()

	// 1. Pressing 'y' with BubbleTea v2 KeyPressMsg (Code == 'y', non-zero) approves.
	ch1 := make(chan protocol.ApprovalResult, 1)
	m.Update(approvalRequestMsg{
		request:  protocol.ApprovalRequest{ToolName: "Shell", Command: "ls"},
		resultCh: ch1,
	})
	if m.panelState.mode != "approval" {
		t.Fatalf("mode = %q, want approval", m.panelState.mode)
	}
	m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	select {
	case res := <-ch1:
		if !res.Approved {
			t.Fatal("expected 'y' key to approve")
		}
	default:
		t.Fatal("'y' key did not resolve approval (BubbleTea v2 Code!=0 regression)")
	}
	if m.panelState.mode != "" {
		t.Fatalf("mode after approve = %q, want empty", m.panelState.mode)
	}

	// 2. Pressing 'n' enters deny mode; typing 'y' and pasting text go to deny input.
	ch2 := make(chan protocol.ApprovalResult, 1)
	m.Update(approvalRequestMsg{
		request:  protocol.ApprovalRequest{ToolName: "Shell", Command: "rm"},
		resultCh: ch2,
	})
	m.Update(tea.KeyPressMsg{Code: 'n', Text: "n"})
	if !m.panelState.misc.approvalDenyMode {
		t.Fatal("expected 'n' key to enter approvalDenyMode")
	}
	// Typing 'y' in deny mode must NOT approve!
	m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	select {
	case res := <-ch2:
		t.Fatalf("typing 'y' in deny mode unexpectedly resolved approval: %+v", res)
	default:
	}
	// PasteMsg must forward to approvalDenyTA instead of main textarea.
	m.Update(tea.PasteMsg{Content: "es-not-allowed"})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	select {
	case res := <-ch2:
		if res.Approved {
			t.Fatal("expected Approved=false")
		}
		if !strings.Contains(res.DenyReason, "es-not-allowed") {
			t.Fatalf("DenyReason = %q, expected pasted text", res.DenyReason)
		}
	default:
		t.Fatal("Enter in deny mode did not resolve approval")
	}
}

func TestApprovalPanel_FIFOQueueAndCancel(t *testing.T) {
	m := newCLIModel()
	ch1 := make(chan protocol.ApprovalResult, 1)
	ch2 := make(chan protocol.ApprovalResult, 1)
	ch3 := make(chan protocol.ApprovalResult, 1)

	m.Update(approvalRequestMsg{request: protocol.ApprovalRequest{Command: "cmd-1"}, resultCh: ch1})
	m.Update(approvalRequestMsg{request: protocol.ApprovalRequest{Command: "cmd-2"}, resultCh: ch2})
	m.Update(approvalRequestMsg{request: protocol.ApprovalRequest{Command: "cmd-3"}, resultCh: ch3})

	if m.panelState.misc.approvalReq == nil || m.panelState.misc.approvalReq.Command != "cmd-1" {
		t.Fatalf("active approval = %+v, want cmd-1", m.panelState.misc.approvalReq)
	}
	if len(m.panelState.misc.approvalQueue) != 2 {
		t.Fatalf("approvalQueue len = %d, want 2", len(m.panelState.misc.approvalQueue))
	}

	// Cancel queued cmd-2 before cmd-1 is resolved.
	m.Update(approvalCancelMsg{resultCh: ch2})
	if len(m.panelState.misc.approvalQueue) != 1 || m.panelState.misc.approvalQueue[0].request.Command != "cmd-3" {
		t.Fatalf("queue after cancelling cmd-2 = %+v, want [cmd-3]", m.panelState.misc.approvalQueue)
	}

	// Approve cmd-1 -> cmd-3 pops automatically.
	m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	if res := <-ch1; !res.Approved {
		t.Fatal("cmd-1 should be approved")
	}
	if m.panelState.mode != "approval" || m.panelState.misc.approvalReq == nil || m.panelState.misc.approvalReq.Command != "cmd-3" {
		t.Fatalf("expected cmd-3 to become active, got mode=%q req=%+v", m.panelState.mode, m.panelState.misc.approvalReq)
	}

	// Cancel active cmd-3 -> modal closes cleanly.
	m.Update(approvalCancelMsg{resultCh: ch3})
	if m.panelState.mode != "" || m.panelState.misc.approvalReq != nil {
		t.Fatalf("expected modal closed after active cancel, got mode=%q req=%+v", m.panelState.mode, m.panelState.misc.approvalReq)
	}
}

func TestNonInteractiveChannel_IncrementalResetFinalAndStop(t *testing.T) {
	// 1. Shorter final message replacing longer partial must NOT be swallowed.
	var buf bytes.Buffer
	c := &NonInteractiveChannel{
		msgCh:  make(chan ch.OutboundMsg, 8),
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
		out:    &buf,
	}
	go c.run()

	_, _ = c.Send(ch.OutboundMsg{Content: "very long intermediate partial output", IsPartial: true})
	_, _ = c.Send(ch.OutboundMsg{Content: "short final", IsPartial: false, Error: errors.New("exit-fail")})
	c.WaitDone()

	if !strings.Contains(buf.String(), "short final") {
		t.Fatalf("shorter final reply was swallowed; output = %q", buf.String())
	}
	if c.LastErr() == nil || c.LastErr().Error() != "exit-fail" {
		t.Fatalf("LastErr() = %v, want exit-fail", c.LastErr())
	}

	// 2. Prefix-extending partials + final produce exact text once without duplication.
	var buf2 bytes.Buffer
	c2 := &NonInteractiveChannel{
		msgCh:  make(chan ch.OutboundMsg, 8),
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
		out:    &buf2,
	}
	go c2.run()

	_, _ = c2.Send(ch.OutboundMsg{Content: "hel", IsPartial: true})
	_, _ = c2.Send(ch.OutboundMsg{Content: "hello ", IsPartial: true})
	_, _ = c2.Send(ch.OutboundMsg{Content: "hello world", IsPartial: false})
	c2.WaitDone()

	if got := buf2.String(); got != "hello world\n" {
		t.Fatalf("incremental output = %q, want %q", got, "hello world\n")
	}

	// 3. Stop() exits run() and unblocks WaitDone().
	c3 := NewNonInteractiveChannel()
	c3.Stop()
	done := make(chan struct{})
	go func() {
		c3.WaitDone()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("WaitDone hung after Stop()")
	}
}

func TestCLIUpdate_RemoteDisconnectAllowsCtrlCAndReconnect(t *testing.T) {
	m := newCLIModel()
	m.remoteMode = true
	m.connState = "disconnected"

	// Regular key is swallowed while disconnected.
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	if cmd != nil {
		t.Fatalf("expected nil cmd for regular key while disconnected")
	}

	// Ctrl+C must NOT be swallowed — must emit tea.Quit.
	_, quitCmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if quitCmd == nil {
		t.Fatal("expected Ctrl+C while disconnected to return tea.Quit cmd")
	}
	if _, isQuit := quitCmd().(tea.QuitMsg); !isQuit {
		t.Fatalf("expected tea.QuitMsg from Ctrl+C while disconnected, got %T", quitCmd())
	}

	// cliConnStateMsg must still be processed so reconnect can transition back to connected.
	m.Update(cliConnStateMsg{state: "connected"})
	if m.connState != "connected" {
		t.Fatalf("connState = %q after cliConnStateMsg, want connected", m.connState)
	}
}

func TestViewportDirectAccessFallback(t *testing.T) {
	orig := viewportDirectAccessOK
	viewportDirectAccessOK = false
	defer func() { viewportDirectAccessOK = orig }()

	vp := viewport.New(viewport.WithWidth(20), viewport.WithHeight(3))
	viewportSetLinesBypassMaxWidth(&vp, []string{"line-1", "line-2"}, 6)
	m := newCLIModel()
	m.viewport = vp
	out := m.renderViewportFast()
	if !strings.Contains(out, "line-1") || !strings.Contains(out, "line-2") {
		t.Fatalf("fallback viewport render missing lines: %q", out)
	}
}
