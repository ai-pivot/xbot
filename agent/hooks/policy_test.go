package hooks

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEvaluatePolicyRules(t *testing.T) {
	rules := []PolicyRule{
		{Tool: "Shell", CommandPrefix: "rm -rf", Action: "deny", Reason: "destructive delete"},
		{Tool: "Shell", CommandPrefix: "git push", Action: "ask"},
		{Tool: "Shell", CommandPrefix: "go test", Action: "allow"},
		{Tool: "ApplyPatch", PathGlob: ".env*", Action: "deny"},
		{Tool: "Fetch", Domain: "internal.corp", Action: "deny"},
	}

	if r := EvaluatePolicyRules(rules, "Shell", map[string]any{"command": "rm -rf /"}, ""); r == nil || r.Decision != "deny" {
		t.Fatalf("expected deny for rm -rf, got %+v", r)
	}
	if r := EvaluatePolicyRules(rules, "Shell", map[string]any{"command": "git push origin main"}, ""); r == nil || r.Decision != "ask" {
		t.Fatalf("expected ask for git push, got %+v", r)
	}
	if r := EvaluatePolicyRules(rules, "Shell", map[string]any{"command": "go test ./..."}, ""); r == nil || r.Decision != "allow" {
		t.Fatalf("expected allow for go test, got %+v", r)
	}
	if r := EvaluatePolicyRules(rules, "ApplyPatch", map[string]any{"patch": "*** Begin Patch\n*** Update File: .env.local\n*** End Patch"}, ""); r == nil || r.Decision != "deny" {
		t.Fatalf("expected deny for .env.local patch, got %+v", r)
	}
	if r := EvaluatePolicyRules(rules, "Fetch", map[string]any{"url": "https://api.internal.corp/secret"}, ""); r == nil || r.Decision != "deny" {
		t.Fatalf("expected deny for internal.corp, got %+v", r)
	}
}

func TestPermissionPolicyWorkspaceOverridesGlobal(t *testing.T) {
	dir := t.TempDir()
	ws := filepath.Join(dir, "repo")
	if err := os.MkdirAll(filepath.Join(ws, ".xbot"), 0o755); err != nil {
		t.Fatal(err)
	}
	globalFile := filepath.Join(dir, "global_permissions.json")
	if err := os.WriteFile(globalFile, []byte(`{"rules":[{"tool":"Shell","command_prefix":"make","action":"deny"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".xbot", "permissions.json"), []byte(`{"rules":[{"tool":"Shell","command_prefix":"make test","action":"allow"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	p := NewPermissionPolicy(globalFile)
	if r := p.Evaluate(ws, "Shell", map[string]any{"command": "make test"}); r == nil || r.Decision != "allow" {
		t.Fatalf("workspace allow should override global deny, got %+v", r)
	}
	if r := p.Evaluate(ws, "Shell", map[string]any{"command": "make deploy"}); r == nil || r.Decision != "deny" {
		t.Fatalf("global deny should apply to make deploy, got %+v", r)
	}
}
