package cli

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"xbot/protocol"
)

// CLIApprovalHandler implements protocol.ApprovalHandler for the CLI ch.
// It uses the Bubble Tea TUI to present approval dialogs.
type CLIApprovalHandler struct {
	program *tea.Program
}

// NewCLIApprovalHandler creates a new CLIApprovalHandler.
func NewCLIApprovalHandler(program *tea.Program) *CLIApprovalHandler {
	return &CLIApprovalHandler{program: program}
}

// RequestApproval sends an approval request to the TUI and blocks until the user responds.
func (h *CLIApprovalHandler) RequestApproval(ctx context.Context, req protocol.ApprovalRequest) (protocol.ApprovalResult, error) {
	if h == nil || h.program == nil {
		return protocol.ApprovalResult{Approved: false}, fmt.Errorf("TUI program not initialized")
	}

	// Create a channel to receive the user's response
	resultCh := make(chan protocol.ApprovalResult, 1)

	// Send approval request to the TUI
	h.program.Send(approvalRequestMsg{
		request:  req,
		resultCh: resultCh,
	})

	// Wait for user response or context cancellation
	select {
	case result := <-resultCh:
		return result, nil
	case <-ctx.Done():
		// Dismiss the timed-out approval from the TUI so it does not remain as a
		// zombie modal swallowing keys.
		h.program.Send(approvalCancelMsg{resultCh: resultCh})
		return protocol.ApprovalResult{Approved: false}, fmt.Errorf("approval request timed out")
	}
}

// approvalRequestMsg is a Tea message that triggers the approval dialog.
type approvalRequestMsg struct {
	request  protocol.ApprovalRequest
	resultCh chan<- protocol.ApprovalResult
}

// approvalCancelMsg dismisses a timed-out or cancelled approval request.
type approvalCancelMsg struct {
	resultCh chan<- protocol.ApprovalResult
}

// --- Panel: Update (key handling) ---

// updateApprovalPanel handles key events for the approval dialog.
func (m *cliModel) updateApprovalPanel(msg tea.KeyPressMsg) (bool, tea.Model, tea.Cmd) {
	if m.panelState.misc.approvalDenyMode {
		var cmd tea.Cmd
		m.panelState.misc.approvalDenyTA, cmd = m.panelState.misc.approvalDenyTA.Update(msg)
		m.rc.valid = false
		switch msg.Code {
		case tea.KeyEnter:
			m.resolveApproval(false, strings.TrimSpace(m.panelState.misc.approvalDenyTA.Value()))
			return true, m, nil
		case tea.KeyEscape:
			m.panelState.misc.approvalDenyMode = false
			m.panelState.misc.approvalDenyTA.Blur()
			return true, m, nil
		}
		return true, m, cmd
	}

	switch msg.Code {
	case tea.KeyLeft, tea.KeyUp:
		m.panelState.misc.approvalCursor = 0 // Approve
		m.rc.valid = false
		return true, m, nil
	case tea.KeyRight, tea.KeyDown:
		m.panelState.misc.approvalCursor = 1 // Deny
		m.rc.valid = false
		return true, m, nil
	case tea.KeyTab:
		m.panelState.misc.approvalCursor = (m.panelState.misc.approvalCursor + 1) % 2
		m.rc.valid = false
		return true, m, nil
	case tea.KeyEnter:
		if m.panelState.misc.approvalCursor == 0 {
			m.resolveApproval(true, "")
		} else {
			m.panelState.misc.approvalDenyMode = true
			m.panelState.misc.approvalDenyTA.Focus()
		}
		return true, m, nil
	case tea.KeyEscape:
		m.resolveApproval(false, "") // Esc = deny without reason
		return true, m, nil
	}

	// BubbleTea v2 sets msg.Code to the printable rune (not 0), so match
	// msg.String() directly. approvalDenyMode is handled above and returns early,
	// so typing 'y'/'n' in the deny reason input is never intercepted.
	switch msg.String() {
	case "y", "Y":
		m.resolveApproval(true, "")
		return true, m, nil
	case "n", "N":
		m.panelState.misc.approvalDenyMode = true
		m.panelState.misc.approvalDenyTA.Focus()
		m.rc.valid = false
		return true, m, nil
	}

	return true, m, nil // swallow all keys in approval mode
}

// resolveApproval sends the result and advances to the next queued approval
// (or closes the approval panel if the queue is empty).
func (m *cliModel) resolveApproval(approved bool, denyReason string) {
	if ch := m.panelState.misc.approvalCh; ch != nil {
		select {
		case ch <- protocol.ApprovalResult{Approved: approved, DenyReason: denyReason}:
		default:
		}
		m.panelState.misc.approvalCh = nil
	}
	m.advanceApprovalQueue()
}

// handleApprovalCancel removes a timed-out/cancelled approval request from
// either the active modal or the FIFO queue without blocking.
func (m *cliModel) handleApprovalCancel(msg approvalCancelMsg) {
	if msg.resultCh == nil {
		return
	}
	if m.panelState.misc.approvalCh == msg.resultCh {
		m.panelState.misc.approvalCh = nil
		m.advanceApprovalQueue()
		return
	}
	if len(m.panelState.misc.approvalQueue) > 0 {
		kept := m.panelState.misc.approvalQueue[:0]
		for _, item := range m.panelState.misc.approvalQueue {
			if item.resultCh != msg.resultCh {
				kept = append(kept, item)
			}
		}
		m.panelState.misc.approvalQueue = kept
	}
}

func (m *cliModel) advanceApprovalQueue() {
	m.panelState.misc.approvalReq = nil
	m.panelState.misc.approvalCursor = 0
	m.panelState.misc.approvalDenyMode = false
	if len(m.panelState.misc.approvalQueue) > 0 {
		next := m.panelState.misc.approvalQueue[0]
		m.panelState.misc.approvalQueue = m.panelState.misc.approvalQueue[1:]
		m.showApprovalRequest(next)
		return
	}
	if m.panelState.mode == "approval" {
		m.panelState.mode = ""
	}
	m.rc.valid = false
}

// --- Panel: View (rendering) ---

// viewApprovalPanel renders the approval dialog content.
func (m *cliModel) viewApprovalPanel() string {
	if m.panelState.misc.approvalReq == nil {
		return ""
	}

	s := m.styles
	req := m.panelState.misc.approvalReq
	var sb strings.Builder

	// Header
	sb.WriteString(s.PanelHeader.Render("⚠ Permission Required"))
	sb.WriteString("\n")
	sb.WriteString(s.SettingsDivider.Render("┈" + strings.Repeat("┈", 30)))
	sb.WriteString("\n\n")

	// Details
	warnSt := lipgloss.NewStyle().Foreground(s.PanelHeader.GetForeground()).Bold(true)
	labelSt := lipgloss.NewStyle().Foreground(s.PanelDesc.GetForeground())
	valueSt := lipgloss.NewStyle().Foreground(lipgloss.Color(currentTheme.TextPrimary))

	sb.WriteString(warnSt.Render(fmt.Sprintf("  LLM wants to execute as %q", req.RunAs)))
	sb.WriteString("\n\n")

	sb.WriteString(labelSt.Render("  Tool:    "))
	sb.WriteString(valueSt.Render(req.ToolName))
	sb.WriteString("\n")

	if req.Command != "" {
		sb.WriteString(labelSt.Render("  Command: "))
		sb.WriteString(valueSt.Render(req.Command))
		sb.WriteString("\n")
	}
	if req.FilePath != "" {
		sb.WriteString(labelSt.Render("  File:    "))
		sb.WriteString(valueSt.Render(req.FilePath))
		sb.WriteString("\n")
	}
	if req.ArgsSummary != "" && req.ArgsSummary != req.Command && req.ArgsSummary != req.FilePath {
		sb.WriteString(labelSt.Render("  Args:    "))
		sb.WriteString(valueSt.Render(req.ArgsSummary))
		sb.WriteString("\n")
	}
	if req.Reason != "" {
		sb.WriteString(labelSt.Render("  Reason:  "))
		sb.WriteString(valueSt.Render(req.Reason))
		sb.WriteString("\n")
	}

	sb.WriteString("\n")
	if m.panelState.misc.approvalDenyMode {
		sb.WriteString(labelSt.Render("  Deny note: "))
		sb.WriteString("\n")
		sb.WriteString("  " + m.panelState.misc.approvalDenyTA.View())
		sb.WriteString("\n")
		sb.WriteString(labelSt.Render("  Enter submit deny, Esc back"))
		sb.WriteString("\n\n")
	}

	// Buttons
	approveLabel := "  Approve (y)  "
	denyLabel := "  Deny (n)  "

	activeSt := lipgloss.NewStyle().Background(lipgloss.Color(currentTheme.Success)).Foreground(lipgloss.Color(currentTheme.Surface)).Bold(true)
	activeRedSt := lipgloss.NewStyle().Background(lipgloss.Color(currentTheme.Error)).Foreground(lipgloss.Color(currentTheme.TextPrimary)).Bold(true)
	inactiveSt := lipgloss.NewStyle().Foreground(s.PanelDesc.GetForeground()).Faint(true)

	var approve, deny string
	if m.panelState.misc.approvalCursor == 0 {
		approve = activeSt.Render(approveLabel)
		deny = inactiveSt.Render(denyLabel)
	} else {
		approve = inactiveSt.Render(approveLabel)
		deny = activeRedSt.Render(denyLabel)
	}

	sb.WriteString("  " + approve + "    " + deny)
	sb.WriteString("\n")

	return sb.String()
}
