package serverapp

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"xbot/config"
	llm "xbot/llm"
)

type stubServerLLM struct{}

func (s *stubServerLLM) Generate(_ context.Context, _ string, _ []llm.ChatMessage, _ []llm.ToolDefinition, _ string) (*llm.LLMResponse, error) {
	return &llm.LLMResponse{Content: "ok"}, nil
}
func (s *stubServerLLM) ListModels() []string { return []string{"stub"} }

func TestInitServerWithLifecycle_CancelStopsAgentRun(t *testing.T) {
	cfg := newTestConfig()
	cfg.Agent.MemoryProvider = "none"
	disabled := false
	cfg.Plugins.Enabled = &disabled
	cfg.Sandbox = config.SandboxConfig{Mode: "none"}

	workDir := t.TempDir()
	xbotHome := t.TempDir()

	ctx, cancel := context.WithCancel(context.Background())
	ag, _, disp, _, runDone, err := initServerWithLifecycle(ctx, cfg, &stubServerLLM{}, ":memory:", workDir, xbotHome, false, nil, nil)
	if err != nil {
		cancel()
		t.Fatalf("initServerWithLifecycle: %v", err)
	}

	cancel()
	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelling parent ctx did not stop ag.Run() loop")
	}

	if ag != nil {
		_ = ag.Close()
	}
	if disp != nil {
		disp.Stop()
	}
}

func TestIsUnderAnyRoot_BlocksSymlinkEscape(t *testing.T) {
	outsideDir := t.TempDir()
	secretFile := filepath.Join(outsideDir, "secret.png")
	if err := os.WriteFile(secretFile, makeTestPNG(16, 16, false), 0o600); err != nil {
		t.Fatal(err)
	}

	workspace := t.TempDir()
	linkPath := filepath.Join(workspace, "escape.png")
	if err := os.Symlink(secretFile, linkPath); err != nil {
		t.Skipf("symlink creation unsupported: %v", err)
	}

	if isUnderAnyRoot(linkPath, workspace) {
		t.Fatal("isUnderAnyRoot must reject symlink escaping outside workspace root")
	}

	r := NewImageResolver(nil, t.TempDir(), workspace)
	if _, err := r.ResolveImage(context.Background(), "file://"+linkPath); err == nil {
		t.Fatal("ResolveImage must reject file:// symlink pointing outside whitelisted root")
	}

	// Legitimate file inside workspace must still pass.
	insideFile := filepath.Join(workspace, "ok.png")
	if err := os.WriteFile(insideFile, makeTestPNG(16, 16, false), 0o600); err != nil {
		t.Fatal(err)
	}
	if !isUnderAnyRoot(insideFile, workspace) {
		t.Fatal("legitimate file inside workspace must be allowed")
	}
}

func TestReadFileWithLimit_RejectsOversizedFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(f, make([]byte, 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readFileWithLimit(f, 1024); err == nil {
		t.Fatal("expected readFileWithLimit to reject file larger than cap")
	}
	data, err := readFileWithLimit(f, 4096)
	if err != nil || len(data) != 2048 {
		t.Fatalf("expected valid read within cap, got len=%d err=%v", len(data), err)
	}
}

func TestValidateImageHTTPURL_BlocksMetadataAllowsLocalhost(t *testing.T) {
	blocked := []string{
		"http://169.254.169.254/latest/meta-data",
		"http://metadata.google.internal/computeMetadata/v1/",
		"file:///etc/passwd",
		"ftp://example.com/a.png",
	}
	for _, raw := range blocked {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateImageHTTPURL(u); err == nil {
			t.Errorf("expected %q to be blocked", raw)
		}
	}

	allowed := []string{
		"http://127.0.0.1:8080/preview.png",
		"http://localhost:3000/chart.png",
		"https://example.com/photo.jpg",
	}
	for _, raw := range allowed {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateImageHTTPURL(u); err != nil {
			t.Errorf("expected %q to be allowed, got err: %v", raw, err)
		}
	}
}
