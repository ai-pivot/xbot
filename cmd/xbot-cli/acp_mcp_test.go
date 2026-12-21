package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestACPServer_InitializeNewPromptCancel(t *testing.T) {
	var out bytes.Buffer
	srv := newACPServer(&out, func(ctx context.Context, sessionID, cwd, prompt string, emitChunk func(string)) (string, error) {
		emitChunk("partial: ")
		return "echo:" + prompt, nil
	})

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp"}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"s1","prompt":[{"type":"text","text":"hello acp"}]}}`,
		`{"jsonrpc":"2.0","id":4,"method":"session/cancel","params":{"sessionId":"s1"}}`,
	}, "\n") + "\n"

	if err := srv.serve(context.Background(), strings.NewReader(input)); err != nil {
		t.Fatalf("acp serve failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) < 5 {
		t.Fatalf("expected >= 5 JSON-RPC output lines, got %d:\n%s", len(lines), out.String())
	}

	var initResp acpRPCResponse
	if err := json.Unmarshal([]byte(lines[0]), &initResp); err != nil {
		t.Fatalf("unmarshal initResp: %v", err)
	}
	if initResp.Error != nil {
		t.Fatalf("init error: %+v", initResp.Error)
	}

	rawAll := out.String()
	for _, want := range []string{`"sessionId"`, `"session/update"`, `"echo:hello acp"`, `"end_turn"`, `"cancelled":true`} {
		if !strings.Contains(rawAll, want) {
			t.Errorf("ACP output missing %s\nfull output:\n%s", want, rawAll)
		}
	}
}

func TestGenerateStarterAgentsMD(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "package.json"), []byte("{}"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, "cmd"), 0o755)

	md := generateStarterAgentsMD(dir)
	for _, want := range []string{"Go", "Node.js / TypeScript", "go test -race ./...", "npm run build", "`cmd/`"} {
		if !strings.Contains(md, want) {
			t.Errorf("starter AGENTS.md missing %q:\n%s", want, md)
		}
	}
}

func TestMCPConfigAddRemove(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.json")
	cfg, err := loadOrInitMCPConfig(path)
	if err != nil {
		t.Fatalf("loadOrInitMCPConfig: %v", err)
	}
	if len(cfg.MCPServers) != 0 {
		t.Fatalf("expected empty servers")
	}
	if err := saveMCPConfig(path, cfg); err != nil {
		t.Fatalf("saveMCPConfig: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected mcp.json created: %v", err)
	}
}
