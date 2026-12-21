package agent

import (
	"context"
	"testing"

	"xbot/agent/hooks"
)

func TestPlanModeHook(t *testing.T) {
	mm := NewModeManager()
	hook := mm.PreToolUseHook()

	// Normal mode allows Shell.
	res, err := hook.Fn(context.Background(), &hooks.PreToolUseEvent{
		BasePayload: hooks.BasePayload{Channel: "web", ChatID: "c1"},
		ToolName_:   "Shell",
		ToolInput_:  map[string]any{"command": "rm -rf /tmp/x"},
	})
	if err != nil || (res != nil && res.Decision == "deny") {
		t.Fatalf("normal mode should not deny Shell, got res=%+v err=%v", res, err)
	}

	// Enable Plan Mode.
	mm.Set("web:c1", ModePlan)

	// Shell must be denied.
	res, err = hook.Fn(context.Background(), &hooks.PreToolUseEvent{
		BasePayload: hooks.BasePayload{Channel: "web", ChatID: "c1"},
		ToolName_:   "Shell",
		ToolInput_:  map[string]any{"command": "go test ./..."},
	})
	if err != nil || res == nil || res.Decision != "deny" {
		t.Fatalf("plan mode must deny Shell, got res=%+v err=%v", res, err)
	}

	// Read must be allowed.
	res, err = hook.Fn(context.Background(), &hooks.PreToolUseEvent{
		BasePayload: hooks.BasePayload{Channel: "web", ChatID: "c1"},
		ToolName_:   "Read",
		ToolInput_:  map[string]any{"path": "main.go"},
	})
	if err != nil || (res != nil && res.Decision == "deny") {
		t.Fatalf("plan mode must allow Read, got res=%+v err=%v", res, err)
	}

	// Editing a plan markdown file is allowed; editing Go code is denied.
	res, _ = hook.Fn(context.Background(), &hooks.PreToolUseEvent{
		BasePayload: hooks.BasePayload{Channel: "web", ChatID: "c1"},
		ToolName_:   "FileCreate",
		ToolInput_:  map[string]any{"path": "docs/plans/feature.md", "content": "# Plan"},
	})
	if res != nil && res.Decision == "deny" {
		t.Fatalf("plan mode should allow writing docs/plans/feature.md, got %+v", res)
	}
	res, _ = hook.Fn(context.Background(), &hooks.PreToolUseEvent{
		BasePayload: hooks.BasePayload{Channel: "web", ChatID: "c1"},
		ToolName_:   "FileCreate",
		ToolInput_:  map[string]any{"path": "main.go", "content": "package main"},
	})
	if res == nil || res.Decision != "deny" {
		t.Fatalf("plan mode must deny writing main.go, got %+v", res)
	}
}

func TestDetectToolCycle(t *testing.T) {
	if p := detectToolCycle([]string{"A", "B", "A", "B"}); p != 2 {
		t.Fatalf("expected period 2, got %d", p)
	}
	if p := detectToolCycle([]string{"X", "A", "B", "C", "A", "B", "C"}); p != 3 {
		t.Fatalf("expected period 3, got %d", p)
	}
	if p := detectToolCycle([]string{"A", "B", "C", "D"}); p != 0 {
		t.Fatalf("expected 0, got %d", p)
	}
}
