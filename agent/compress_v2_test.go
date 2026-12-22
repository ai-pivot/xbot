package agent

import (
	"context"
	"strings"
	"testing"

	"xbot/llm"
)

// TestExtractOffloadIDs verifies that ID extraction finds all offload
// references in messages — ensuring compressed views can still recall
// original large tool outputs via offload_recall.
func TestExtractOffloadIDs(t *testing.T) {
	messages := []llm.ChatMessage{
		{Role: "user", Content: "check this 📂 [offload:ol_abc12345] file"},
		{Role: "assistant", Content: "let me read it"},
		{Role: "tool", Content: "📂 [offload:ol_abc12345] Read(foo.go)\nfile content"},
		{Role: "assistant", Content: "done with 📂 [offload:ol_1a2b3c4d]"},
	}

	ids := extractOffloadIDs(messages)

	expected := map[string]bool{
		"ol_abc12345": true,
		"ol_1a2b3c4d": true,
	}

	if len(ids) != len(expected) {
		t.Fatalf("expected %d IDs, got %d: %v", len(expected), len(ids), ids)
	}

	for id := range expected {
		if !ids[id] {
			t.Errorf("expected ID %s to be found, but it was not", id)
		}
	}
}

// TestExtractOffloadIDs_ToolCallArgs verifies that IDs in tool call
// arguments (e.g. offload_recall tool args) are also extracted.
func TestExtractOffloadIDs_ToolCallArgs(t *testing.T) {
	messages := []llm.ChatMessage{
		{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				{ID: "1", Name: "offload_recall", Arguments: `{"id":"ol_a1b2c3d4"}`},
			},
		},
	}

	ids := extractOffloadIDs(messages)
	if !ids["ol_a1b2c3d4"] {
		t.Error("expected ol_a1b2c3d4 from tool call args")
	}
}

// TestExtractOffloadIDs_NoIDs verifies that messages without markers
// return an empty set.
func TestExtractOffloadIDs_NoIDs(t *testing.T) {
	messages := []llm.ChatMessage{
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "hi there"},
	}

	ids := extractOffloadIDs(messages)
	if len(ids) != 0 {
		t.Fatalf("expected 0 IDs, got %d: %v", len(ids), ids)
	}
}

// TestExtractOffloadIDs_CompactedSummary verifies that offload references
// in a compaction handoff summary are extracted and preserved across cleanup.
func TestExtractOffloadIDs_CompactedSummary(t *testing.T) {
	messages := []llm.ChatMessage{
		{
			Role: "user",
			Content: `[Compacted context]

# Session Handoff

## Files & Codebase Context
- [modified] auth.go (📂 [offload:ol_a1b2c3d4])
- [read] jwt.go (📂 [offload:ol_9c0d1e2f])`,
		},
	}

	ids := extractOffloadIDs(messages)
	expected := []string{"ol_a1b2c3d4", "ol_9c0d1e2f"}
	for _, id := range expected {
		if !ids[id] {
			t.Errorf("expected ID %s in compacted summary, but it was not found", id)
		}
	}
}

// TestCleanUnreferencedEntries_OffloadStore verifies that only unreferenced
// offload entries are cleaned, while referenced ones are preserved.
func TestCleanUnreferencedEntries_OffloadStore(t *testing.T) {
	dir := t.TempDir()
	store := NewOffloadStore(OffloadConfig{
		StoreDir:        dir,
		MaxResultTokens: 100, // low threshold to force offload
		MaxResultBytes:  10240,
	})

	largeContent := strings.Repeat("important file content ", 100)
	store.MaybeOffload(context.Background(), "test:session", "test:session", "Read", `{"path":"auth.go"}`, largeContent, "", "", "")

	largeContent2 := strings.Repeat("another important file ", 100)
	store.MaybeOffload(context.Background(), "test:session", "test:session", "Read", `{"path":"config.go"}`, largeContent2, "", "", "")

	oldContent := strings.Repeat("old data not needed ", 100)
	store.MaybeOffload(context.Background(), "test:session", "test:session", "Shell", `{"command":"ls"}`, oldContent, "", "", "")

	oldContent2 := strings.Repeat("more old data ", 100)
	store.MaybeOffload(context.Background(), "test:session", "test:session", "Grep", `{"pattern":"todo"}`, oldContent2, "", "", "")

	idx := store.getOrCreateIndex("test:session")
	idx.mu.RLock()
	allIDs := make([]string, 0, len(idx.entries))
	for _, e := range idx.entries {
		allIDs = append(allIDs, e.ID)
	}
	idx.mu.RUnlock()

	if len(allIDs) != 4 {
		t.Fatalf("expected 4 entries, got %d", len(allIDs))
	}

	referenced := map[string]bool{
		allIDs[0]: true,
		allIDs[1]: true,
	}
	removed := store.CleanUnreferencedEntries("test:session", "test:session", referenced)

	if removed != 2 {
		t.Fatalf("expected 2 removed, got %d", removed)
	}

	for _, id := range []string{allIDs[0], allIDs[1]} {
		content, err := store.Recall("test:session", id)
		if err != nil {
			t.Errorf("referenced entry %s should still be recallable: %v", id, err)
		}
		if content == "" {
			t.Errorf("referenced entry %s should have content", id)
		}
	}

	for _, id := range []string{allIDs[2], allIDs[3]} {
		_, err := store.Recall("test:session", id)
		if err == nil {
			t.Errorf("unreferenced entry %s should have been cleaned", id)
		}
	}
}
