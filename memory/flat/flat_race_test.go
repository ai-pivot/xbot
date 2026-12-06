package flat

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"xbot/llm"
	"xbot/memory"
)

type stubFlatLLM struct{}

func (s *stubFlatLLM) Generate(_ context.Context, _ string, _ []llm.ChatMessage, _ []llm.ToolDefinition, _ string) (*llm.LLMResponse, error) {
	args, _ := json.Marshal(map[string]string{
		"history_entry": "[2026-12-06] consolidated turn",
		"memory_update": "user prefers concise answers",
	})
	return &llm.LLMResponse{
		ToolCalls: []llm.ToolCall{{
			ID:        "tc_1",
			Name:      "save_memory",
			Arguments: string(args),
		}},
	}, nil
}

func (s *stubFlatLLM) ListModels() []string { return []string{"stub"} }

func TestFlatMemory_ConcurrentMemorize_NoRenameRace(t *testing.T) {
	dir := t.TempDir()
	fm := New(1, dir)
	stub := &stubFlatLLM{}

	msgs := make([]llm.ChatMessage, 0, 12)
	for i := 0; i < 6; i++ {
		msgs = append(msgs,
			llm.NewUserMessage(fmt.Sprintf("user message %d", i)),
			llm.NewAssistantMessage(fmt.Sprintf("assistant reply %d", i)),
		)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := fm.Memorize(context.Background(), memory.MemorizeInput{
				Messages:   msgs,
				ArchiveAll: true,
				LLMClient:  stub,
				Model:      "stub",
			})
			if err != nil {
				t.Errorf("Memorize error: %v", err)
			}
			if !res.OK {
				t.Errorf("expected Memorize OK=true")
			}
		}()
	}
	wg.Wait()

	data, err := os.ReadFile(filepath.Join(dir, memoryFileName))
	if err != nil {
		t.Fatalf("read MEMORY.md: %v", err)
	}
	if string(data) != "user prefers concise answers" {
		t.Fatalf("unexpected MEMORY.md content: %q", string(data))
	}
}
