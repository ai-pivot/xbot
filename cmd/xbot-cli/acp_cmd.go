package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/google/uuid"

	"xbot/version"
)

// ACP (Agent Client Protocol) JSON-RPC 2.0 stdio server.
//
// Lets editors (Zed, Neovim, JetBrains, VS Code) drive xbot over stdin/stdout
// without embedding any IDE SDK or CGo dependency.
//
// Supported methods:
//   - initialize     → returns agentCapabilities & agentInfo
//   - session/new    → allocates a session ID + workspace CWD
//   - session/prompt → runs prompt via executeNonInteractiveWithOpts (or injected runner)
//                      and streams session/update notifications + final stopReason
//   - session/cancel → cancels an in-flight session/prompt

type acpRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type acpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *acpRPCError    `json:"error,omitempty"`
}

type acpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type acpNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type acpSession struct {
	id     string
	cwd    string
	cancel context.CancelFunc
}

type acpPromptRunner func(ctx context.Context, sessionID, cwd, prompt string, emitChunk func(string)) (string, error)

type acpServer struct {
	mu       sync.Mutex
	outMu    sync.Mutex
	out      io.Writer
	sessions map[string]*acpSession
	runner   acpPromptRunner
}

func newACPServer(out io.Writer, runner acpPromptRunner) *acpServer {
	return &acpServer{
		out:      out,
		sessions: make(map[string]*acpSession),
		runner:   runner,
	}
}

func (s *acpServer) writeJSON(v any) {
	s.outMu.Lock()
	defer s.outMu.Unlock()
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = s.out.Write(append(b, '\n'))
}

func (s *acpServer) sendResult(id json.RawMessage, result any) {
	if len(id) == 0 {
		return
	}
	s.writeJSON(acpRPCResponse{JSONRPC: "2.0", ID: id, Result: result})
}

func (s *acpServer) sendError(id json.RawMessage, code int, msg string) {
	if len(id) == 0 {
		return
	}
	s.writeJSON(acpRPCResponse{JSONRPC: "2.0", ID: id, Error: &acpRPCError{Code: code, Message: msg}})
}

func (s *acpServer) sendUpdate(sessionID, updateType, text string) {
	s.writeJSON(acpNotification{
		JSONRPC: "2.0",
		Method:  "session/update",
		Params: map[string]any{
			"sessionId": sessionID,
			"update": map[string]any{
				"sessionUpdate": updateType,
				"content": map[string]any{
					"type": "text",
					"text": text,
				},
			},
		},
	})
}

func (s *acpServer) handleLine(ctx context.Context, line []byte) {
	trimmed := strings.TrimSpace(string(line))
	if trimmed == "" {
		return
	}
	var req acpRPCRequest
	if err := json.Unmarshal([]byte(trimmed), &req); err != nil {
		s.sendError(json.RawMessage("null"), -32700, "parse error: "+err.Error())
		return
	}

	switch req.Method {
	case "initialize":
		s.sendResult(req.ID, map[string]any{
			"protocolVersion": 1,
			"agentInfo": map[string]any{
				"name":    "xbot",
				"version": version.Version,
			},
			"agentCapabilities": map[string]any{
				"loadSession": false,
				"promptCapabilities": map[string]any{
					"image":           true,
					"embeddedContext": true,
				},
			},
		})

	case "session/new":
		var p struct {
			CWD string `json:"cwd"`
		}
		_ = json.Unmarshal(req.Params, &p)
		cwd := strings.TrimSpace(p.CWD)
		if cwd == "" {
			cwd, _ = os.Getwd()
		}
		sid := "acp-" + uuid.NewString()[:12]
		s.mu.Lock()
		s.sessions[sid] = &acpSession{id: sid, cwd: cwd}
		s.mu.Unlock()
		s.sendResult(req.ID, map[string]any{
			"sessionId": sid,
		})

	case "session/prompt":
		var p struct {
			SessionID string `json:"sessionId"`
			Prompt    []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"prompt"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			s.sendError(req.ID, -32602, "invalid params: "+err.Error())
			return
		}
		var parts []string
		for _, block := range p.Prompt {
			if strings.TrimSpace(block.Text) != "" {
				parts = append(parts, block.Text)
			}
		}
		if len(parts) == 0 && strings.TrimSpace(p.Text) != "" {
			parts = append(parts, p.Text)
		}
		promptText := strings.Join(parts, "\n")
		if strings.TrimSpace(promptText) == "" {
			s.sendError(req.ID, -32602, "empty prompt")
			return
		}

		s.mu.Lock()
		sess, ok := s.sessions[p.SessionID]
		if !ok {
			cwd, _ := os.Getwd()
			sess = &acpSession{id: p.SessionID, cwd: cwd}
			if sess.id == "" {
				sess.id = "acp-" + uuid.NewString()[:12]
			}
			s.sessions[sess.id] = sess
		}
		runCtx, cancel := context.WithCancel(ctx)
		sess.cancel = cancel
		s.mu.Unlock()

		defer func() {
			cancel()
			s.mu.Lock()
			sess.cancel = nil
			s.mu.Unlock()
		}()

		finalText, err := s.runner(runCtx, sess.id, sess.cwd, promptText, func(chunk string) {
			if chunk != "" {
				s.sendUpdate(sess.id, "agent_message_chunk", chunk)
			}
		})
		if err != nil {
			if runCtx.Err() != nil {
				s.sendResult(req.ID, map[string]any{"stopReason": "cancelled"})
				return
			}
			s.sendError(req.ID, -32000, err.Error())
			return
		}
		if finalText != "" {
			s.sendUpdate(sess.id, "agent_message_chunk", finalText)
		}
		s.sendResult(req.ID, map[string]any{"stopReason": "end_turn"})

	case "session/cancel":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(req.Params, &p)
		s.mu.Lock()
		if sess := s.sessions[p.SessionID]; sess != nil && sess.cancel != nil {
			sess.cancel()
		}
		s.mu.Unlock()
		s.sendResult(req.ID, map[string]any{"cancelled": true})

	default:
		s.sendError(req.ID, -32601, fmt.Sprintf("method not found: %s", req.Method))
	}
}

func (s *acpServer) serve(ctx context.Context, in io.Reader) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.handleLine(ctx, scanner.Bytes())
	}
	return scanner.Err()
}

// runACPCommand starts the pure-Go stdio ACP server (`xbot-cli acp`).
func runACPCommand(args []string) error {
	var serverURL, token, model, workDir string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--server":
			if i+1 < len(args) {
				i++
				serverURL = args[i]
			}
		case "--token":
			if i+1 < len(args) {
				i++
				token = args[i]
			}
		case "--model":
			if i+1 < len(args) {
				i++
				model = args[i]
			}
		case "--workspace":
			if i+1 < len(args) {
				i++
				workDir = args[i]
			}
		}
	}

	srv := newACPServer(os.Stdout, func(ctx context.Context, sessionID, cwd, prompt string, emitChunk func(string)) (string, error) {
		ws := workDir
		if ws == "" {
			ws = cwd
		}
		// Run in isolated non-interactive JSON capture mode.
		origStdout := os.Stdout
		rPipe, wPipe, err := os.Pipe()
		if err != nil {
			return "", err
		}
		os.Stdout = wPipe
		var captured strings.Builder
		done := make(chan struct{})
		go func() {
			defer close(done)
			b, _ := io.ReadAll(rPipe)
			captured.Write(b)
		}()

		exitCode := executeNonInteractiveWithOpts(nonInteractiveOpts{
			Prompt:            prompt,
			Ephemeral:         false,
			ResumeChatID:      sessionID,
			ModelOverride:     model,
			OutputFormat:      OutputFormatText,
			ServerURL:         serverURL,
			Token:             token,
			WorkspaceOverride: ws,
		})
		_ = wPipe.Close()
		os.Stdout = origStdout
		<-done
		_ = rPipe.Close()
		if exitCode != 0 {
			return "", fmt.Errorf("prompt execution failed (exit code %d): %s", exitCode, strings.TrimSpace(captured.String()))
		}
		return strings.TrimSpace(captured.String()), nil
	})
	return srv.serve(context.Background(), os.Stdin)
}
