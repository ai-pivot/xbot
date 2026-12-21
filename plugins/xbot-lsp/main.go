// Command xbot-lsp implements an optional pure-Go stdio plugin that bridges
// xbot tools and PostToolUse(ApplyPatch) hooks to whichever user-installed
// Language Server Protocol binary is present on PATH:
//   - .go               → gopls
//   - .ts/.tsx/.js/.jsx → typescript-language-server --stdio
//   - .py               → pyright-langserver --stdio
//   - .rs               → rust-analyzer
//   - .c/.cc/.cpp/.h    → clangd
//
// Zero CGo, zero bundled language servers: if a language server binary is not
// installed on the host, every tool degrades gracefully with a clear hint.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ai-pivot/xbot/plugin/protocol"
)

type lspSpec struct {
	name string
	bin  string
	args []string
}

func specForFile(path string) (lspSpec, bool) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go":
		return lspSpec{name: "go", bin: "gopls", args: []string{"serve"}}, true
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
		return lspSpec{name: "ts", bin: "typescript-language-server", args: []string{"--stdio"}}, true
	case ".py":
		return lspSpec{name: "py", bin: "pyright-langserver", args: []string{"--stdio"}}, true
	case ".rs":
		return lspSpec{name: "rs", bin: "rust-analyzer"}, true
	case ".c", ".cc", ".cpp", ".cxx", ".h", ".hpp":
		return lspSpec{name: "cpp", bin: "clangd"}, true
	default:
		return lspSpec{}, false
	}
}

type lspDiagnostic struct {
	Range struct {
		Start struct {
			Line      int `json:"line"`
			Character int `json:"character"`
		} `json:"start"`
	} `json:"range"`
	Severity int    `json:"severity"`
	Message  string `json:"message"`
	Source   string `json:"source,omitempty"`
}

type lspClient struct {
	spec    lspSpec
	rootDir string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	writeMu sync.Mutex
	nextID  atomic.Int64

	pendingMu sync.Mutex
	pending   map[int64]chan json.RawMessage

	diagMu sync.RWMutex
	diags  map[string][]lspDiagnostic
}

func startLSPClient(spec lspSpec, rootDir string) (*lspClient, error) {
	if _, err := exec.LookPath(spec.bin); err != nil {
		return nil, fmt.Errorf("language server %q not found on PATH (install it to enable %s LSP)", spec.bin, spec.name)
	}
	cmd := exec.Command(spec.bin, spec.args...)
	cmd.Dir = rootDir
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &lspClient{
		spec:    spec,
		rootDir: rootDir,
		cmd:     cmd,
		stdin:   stdin,
		pending: make(map[int64]chan json.RawMessage),
		diags:   make(map[string][]lspDiagnostic),
	}
	go c.readLoop(stdout)

	// Send LSP initialize handshake.
	_, err = c.call("initialize", map[string]any{
		"processId": os.Getpid(),
		"rootUri":   fileURI(rootDir),
		"capabilities": map[string]any{
			"textDocument": map[string]any{
				"publishDiagnostics": map[string]any{},
			},
		},
	}, 8*time.Second)
	if err != nil {
		c.close()
		return nil, fmt.Errorf("LSP initialize (%s): %w", spec.bin, err)
	}
	_ = c.notify("initialized", map[string]any{})
	return c, nil
}

func (c *lspClient) close() {
	if c.stdin != nil {
		_ = c.stdin.Close()
	}
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
		_ = c.cmd.Wait()
	}
}

func (c *lspClient) sendFrame(payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(body))
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := io.WriteString(c.stdin, header); err != nil {
		return err
	}
	_, err = c.stdin.Write(body)
	return err
}

func (c *lspClient) notify(method string, params any) error {
	return c.sendFrame(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func (c *lspClient) call(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan json.RawMessage, 1)
	c.pendingMu.Lock()
	c.pending[id] = ch
	c.pendingMu.Unlock()
	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
	}()

	if err := c.sendFrame(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}); err != nil {
		return nil, err
	}

	select {
	case raw := <-ch:
		return raw, nil
	case <-time.After(timeout):
		return nil, fmt.Errorf("LSP %s timed out after %v", method, timeout)
	}
}

func (c *lspClient) readLoop(r io.Reader) {
	br := bufio.NewReader(r)
	for {
		contentLen := -1
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			if line == "" {
				break
			}
			if strings.HasPrefix(strings.ToLower(line), "content-length:") {
				v := strings.TrimSpace(line[len("content-length:"):])
				if n, err := strconv.Atoi(v); err == nil {
					contentLen = n
				}
			}
		}
		if contentLen <= 0 {
			continue
		}
		buf := make([]byte, contentLen)
		if _, err := io.ReadFull(br, buf); err != nil {
			return
		}
		var msg struct {
			ID     *int64          `json:"id,omitempty"`
			Method string          `json:"method,omitempty"`
			Params json.RawMessage `json:"params,omitempty"`
			Result json.RawMessage `json:"result,omitempty"`
		}
		if json.Unmarshal(buf, &msg) != nil {
			continue
		}
		if msg.ID != nil {
			c.pendingMu.Lock()
			ch := c.pending[*msg.ID]
			c.pendingMu.Unlock()
			if ch != nil {
				ch <- msg.Result
			}
		} else if msg.Method == "textDocument/publishDiagnostics" {
			var dp struct {
				URI         string          `json:"uri"`
				Diagnostics []lspDiagnostic `json:"diagnostics"`
			}
			if json.Unmarshal(msg.Params, &dp) == nil {
				c.diagMu.Lock()
				c.diags[dp.URI] = dp.Diagnostics
				c.diagMu.Unlock()
			}
		}
	}
}

func (c *lspClient) syncFile(absPath string) error {
	data, err := os.ReadFile(absPath)
	if err != nil {
		return err
	}
	uri := fileURI(absPath)
	_ = c.notify("textDocument/didClose", map[string]any{
		"textDocument": map[string]any{"uri": uri},
	})
	return c.notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{
			"uri":        uri,
			"languageId": c.spec.name,
			"version":    1,
			"text":       string(data),
		},
	})
}

func (c *lspClient) diagnostics(absPath string) []lspDiagnostic {
	uri := fileURI(absPath)
	c.diagMu.RLock()
	defer c.diagMu.RUnlock()
	out := make([]lspDiagnostic, len(c.diags[uri]))
	copy(out, c.diags[uri])
	return out
}

func fileURI(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	return "file://" + filepath.ToSlash(abs)
}

type lspManager struct {
	mu      sync.Mutex
	clients map[string]*lspClient
}

func newLSPManager() *lspManager {
	return &lspManager{clients: make(map[string]*lspClient)}
}

func (m *lspManager) getOrStart(filePath string) (*lspClient, string, error) {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return nil, "", err
	}
	spec, ok := specForFile(abs)
	if !ok {
		return nil, abs, fmt.Errorf("no LSP server configured for %s", filepath.Ext(abs))
	}
	root, _ := os.Getwd()
	if root == "" {
		root = filepath.Dir(abs)
	}
	key := spec.name + "::" + root
	m.mu.Lock()
	if c, exists := m.clients[key]; exists {
		m.mu.Unlock()
		return c, abs, nil
	}
	m.mu.Unlock()

	c, err := startLSPClient(spec, root)
	if err != nil {
		return nil, abs, err
	}
	m.mu.Lock()
	m.clients[key] = c
	m.mu.Unlock()
	return c, abs, nil
}

func (m *lspManager) closeAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, c := range m.clients {
		c.close()
		delete(m.clients, k)
	}
}

func formatDiagnostics(path string, diags []lspDiagnostic) string {
	if len(diags) == 0 {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "LSP diagnostics for %s (%d):\n", path, len(diags))
	for i, d := range diags {
		if i >= 20 {
			fmt.Fprintf(&sb, "... (%d more)\n", len(diags)-20)
			break
		}
		sev := "INFO"
		switch d.Severity {
		case 1:
			sev = "ERROR"
		case 2:
			sev = "WARN"
		}
		fmt.Fprintf(&sb, "  [%s] L%d:%d %s\n", sev, d.Range.Start.Line+1, d.Range.Start.Character+1, d.Message)
	}
	return sb.String()
}

func main() {
	mgr := newLSPManager()

	protocol.Run(&protocol.Handler{
		Activate: func(params *protocol.ActivateParams) (*protocol.ActivateResult, error) {
			posParams := []protocol.ToolParam{
				{Name: "path", Type: "string", Description: "File path", Required: true},
				{Name: "line", Type: "integer", Description: "1-based line number", Required: true},
				{Name: "character", Type: "integer", Description: "0-based column offset", Required: false},
			}
			return &protocol.ActivateResult{
				Result: "ok",
				Tools: []protocol.ToolDef{
					{Name: "lsp_definition", Description: "Jump to symbol definition using installed language server", Parameters: posParams},
					{Name: "lsp_references", Description: "Find all references to symbol using installed language server", Parameters: posParams},
					{Name: "lsp_hover", Description: "Inspect type signature and docs at symbol position", Parameters: posParams},
					{
						Name:        "lsp_diagnostics",
						Description: "Fetch compiler/typechecker diagnostics for a file",
						Parameters:  []protocol.ToolParam{{Name: "path", Type: "string", Description: "File path", Required: true}},
					},
				},
				Hooks: []protocol.HookReg{
					{Event: "PostToolUse", Matcher: "ApplyPatch"},
				},
			}, nil
		},
		ExecuteTool: func(params *protocol.ExecuteToolParams) (*protocol.ExecuteToolResult, error) {
			var in struct {
				Path      string `json:"path"`
				Line      int    `json:"line"`
				Character int    `json:"character"`
			}
			if err := json.Unmarshal([]byte(params.Input), &in); err != nil {
				return &protocol.ExecuteToolResult{Error: "invalid input: " + err.Error()}, nil
			}
			client, abs, err := mgr.getOrStart(in.Path)
			if err != nil {
				return &protocol.ExecuteToolResult{Result: err.Error()}, nil
			}
			if err := client.syncFile(abs); err != nil {
				return &protocol.ExecuteToolResult{Error: err.Error()}, nil
			}
			uri := fileURI(abs)
			line0 := max(0, in.Line-1)
			pos := map[string]any{
				"textDocument": map[string]any{"uri": uri},
				"position":     map[string]any{"line": line0, "character": max(0, in.Character)},
			}
			switch params.ToolName {
			case "lsp_diagnostics":
				time.Sleep(350 * time.Millisecond)
				out := formatDiagnostics(in.Path, client.diagnostics(abs))
				if out == "" {
					out = fmt.Sprintf("No diagnostics reported for %s.", in.Path)
				}
				return &protocol.ExecuteToolResult{Result: out}, nil
			case "lsp_definition":
				raw, err := client.call("textDocument/definition", pos, 6*time.Second)
				if err != nil {
					return &protocol.ExecuteToolResult{Error: err.Error()}, nil
				}
				return &protocol.ExecuteToolResult{Result: string(raw)}, nil
			case "lsp_references":
				pos["context"] = map[string]any{"includeDeclaration": true}
				raw, err := client.call("textDocument/references", pos, 6*time.Second)
				if err != nil {
					return &protocol.ExecuteToolResult{Error: err.Error()}, nil
				}
				return &protocol.ExecuteToolResult{Result: string(raw)}, nil
			case "lsp_hover":
				raw, err := client.call("textDocument/hover", pos, 6*time.Second)
				if err != nil {
					return &protocol.ExecuteToolResult{Error: err.Error()}, nil
				}
				return &protocol.ExecuteToolResult{Result: string(raw)}, nil
			default:
				return &protocol.ExecuteToolResult{Error: "unknown tool: " + params.ToolName}, nil
			}
		},
		Hook: func(params *protocol.HookParams) (*protocol.HookResult, error) {
			if params.Event != "PostToolUse" {
				return &protocol.HookResult{Decision: "allow"}, nil
			}
			// Best-effort diagnostics check for any file mentioned in toolInput.
			var inputMap map[string]any
			if json.Unmarshal([]byte(params.ToolInput), &inputMap) != nil {
				return &protocol.HookResult{Decision: "allow"}, nil
			}
			path, _ := inputMap["path"].(string)
			if path == "" {
				return &protocol.HookResult{Decision: "allow"}, nil
			}
			client, abs, err := mgr.getOrStart(path)
			if err != nil {
				return &protocol.HookResult{Decision: "allow"}, nil
			}
			if err := client.syncFile(abs); err != nil {
				return &protocol.HookResult{Decision: "allow"}, nil
			}
			time.Sleep(300 * time.Millisecond)
			msg := formatDiagnostics(path, client.diagnostics(abs))
			return &protocol.HookResult{Decision: "allow", Message: msg}, nil
		},
		Deactivate: func() {
			mgr.closeAll()
		},
	})
}
