package agent

import (
	"testing"

	"xbot/llm"
)

// TestRLDumpIncrementalMessages 守护「首行全量 + 后续增量」的消息切分。
//
// 判据：同一 trace 内，首行（prevDumped=0）带完整 prompt_messages；
// 后续行（prevDumped=已写条数）只带 new_messages 增量，且增量内容正确。
//
// mutation 判别力：若把增量写成全量（回到每行带完整 prompt），
// 第二行的 PromptMessages 会非 nil ⇒ 本测试必红；体积也会退化成 O(n²)
// （实测 18 行 451 MB）。
func TestRLDumpIncrementalMessages(t *testing.T) {
	base := []llm.ChatMessage{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "task"},
	}
	snap := IterationSnapshot{Iteration: 1}

	r1 := buildRLDumpRecord(snap, 1, base, nil, 0, "", 0, false)
	if len(r1.PromptMessages) != 2 {
		t.Fatalf("首行应带完整 prompt_messages（2 条），得到 %d", len(r1.PromptMessages))
	}
	if len(r1.NewMessages) != 0 {
		t.Fatalf("首行不应带 new_messages，得到 %d", len(r1.NewMessages))
	}

	more := append(append([]llm.ChatMessage{}, base...),
		llm.ChatMessage{Role: "assistant", Content: "calling tool"},
		llm.ChatMessage{Role: "tool", Content: "result"},
	)
	r2 := buildRLDumpRecord(snap, 1, more, nil, 2, "", 0, false)
	if len(r2.PromptMessages) != 0 {
		t.Fatalf("后续行不应重复全量 prompt（会 O(n^2)），得到 %d 条", len(r2.PromptMessages))
	}
	if len(r2.NewMessages) != 2 {
		t.Fatalf("增量应有 2 条，得到 %d", len(r2.NewMessages))
	}
	if r2.NewMessages[0].Role != "assistant" || r2.NewMessages[1].Role != "tool" {
		t.Fatalf("增量内容错位: %+v", r2.NewMessages)
	}

	// trace 切换后（prevDumped 归零）必须回到全量。
	r3 := buildRLDumpRecord(snap, 2, more, nil, 0, "", 0, false)
	if len(r3.PromptMessages) != 4 {
		t.Fatalf("新 trace 首行应全量 4 条，得到 %d", len(r3.PromptMessages))
	}
	// 游标越界（消息被压缩重写）也必须回退到全量，不能给出错误增量。
	r4 := buildRLDumpRecord(snap, 1, base, nil, 5, "", 0, false)
	if len(r4.PromptMessages) != 2 {
		t.Fatalf("游标越界应回退全量 2 条，得到 %d", len(r4.PromptMessages))
	}
}
