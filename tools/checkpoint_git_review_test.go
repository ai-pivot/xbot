package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckpointGit_TurnFileContextReadOnly(t *testing.T) {
	baseDir := t.TempDir()
	workDir := t.TempDir()

	filePath := filepath.Join(workDir, "main.go")
	v1 := "package main\n\nfunc a() {}\nfunc b() {}\n"
	if err := os.WriteFile(filePath, []byte(v1), 0644); err != nil {
		t.Fatalf("write v1: %v", err)
	}

	store, err := NewCheckpointStore(baseDir)
	if err != nil {
		t.Fatalf("NewCheckpointStore: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.CaptureTurn(1, workDir); err != nil {
		t.Fatalf("CaptureTurn(1): %v", err)
	}

	// Simulate edit during turn 1
	v2 := "package main\n\nfunc a() { println(1) }\nfunc b() {}\n"
	if err := os.WriteFile(filePath, []byte(v2), 0644); err != nil {
		t.Fatalf("write v2: %v", err)
	}

	// Latest turn: compares shadow.git turn 1 against live disk without writing new objects
	res, err := store.TurnFileContext(1, "main.go")
	if err != nil {
		t.Fatalf("TurnFileContext(latest): %v", err)
	}
	if !res.Available || res.Source != "shadow_git" {
		t.Fatalf("expected shadow_git available, got %+v", res)
	}
	if res.Before != v1 || res.After != v2 {
		t.Fatalf("before/after mismatch:\nbefore=%q\nafter=%q", res.Before, res.After)
	}

	// Capture turn 2 (post-state of turn 1), then edit again during turn 2
	if err := store.CaptureTurn(2, workDir); err != nil {
		t.Fatalf("CaptureTurn(2): %v", err)
	}
	v3 := "package main\n\nfunc a() { println(1) }\nfunc b() { println(2) }\n"
	if err := os.WriteFile(filePath, []byte(v3), 0644); err != nil {
		t.Fatalf("write v3: %v", err)
	}

	// Historical turn 1: compares turn 1 tree against turn 2 tree (exact v1 -> v2, not v3!)
	hist, err := store.TurnFileContext(1, filePath)
	if err != nil {
		t.Fatalf("TurnFileContext(historical): %v", err)
	}
	if hist.Before != v1 || hist.After != v2 {
		t.Fatalf("historical turn 1 mismatch:\nbefore=%q\nafter=%q", hist.Before, hist.After)
	}
	if !strings.Contains(hist.Diff, "+func a() { println(1) }") {
		t.Fatalf("expected unified diff in historical result, got %q", hist.Diff)
	}
}
