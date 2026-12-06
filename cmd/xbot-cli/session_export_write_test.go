package main

import (
	"bytes"
	"encoding/json"
	"io"
	"runtime"
	"strings"
	"testing"

	"xbot/llm"
	"xbot/protocol"
)

// TestWriteSessionJSONMatchesMarshalIndent 守护 2026-12-04 的流式导出改造。
//
// 背景（pprof 实证）：doExportSession 原实现是
// `data, _ := json.MarshalIndent(session, "", "  "); os.WriteFile(file, data, ...)`
// —— 把整份 JSON 先拼成一个 []byte。48GB cgroup 上限下的长轨迹（80+ 轮）实测
// 该步一次性分配 4.50GB（bytes.growSlice 3GB + encodeState 1.5GB），
// 叠加 RPC 侧同数据的 raw + struct（约 7GB）后直接被 OOM kill。
//
// 修复后改用 json.Encoder 边序列化边写 io.Writer，峰值与 session 大小无关。
// 本测试锁死两件事：
//  1. 输出内容与 json.MarshalIndent 逐字节相同（只允许末尾多一个 '\n'）——
//     否则存量 xbtp 文件的格式契约被破坏；
//  2. 输出能被 json.Unmarshal 完整还原 —— 否则导出文件不可读。
//
// mutation 判别力：
//   - 若把 writeSessionJSON 改回 MarshalIndent + w.Write，断言 1 因缺末尾 '\n' 变红；
//   - 若把 SetIndent 去掉，断言 1 因缩进不同变红。
func TestWriteSessionJSONMatchesMarshalIndent(t *testing.T) {
	sess := &protocol.ExportedSession{
		ID:    "cli/chat-1",
		Model: "dpsk-xbot-v80-s50",
		Messages: []protocol.ExportedMessage{
			{Role: "system", Content: json.RawMessage(`"you are a bot"`)},
			{
				Role:      "assistant",
				Content:   json.RawMessage(`"let me check"`),
				Reasoning: "thinking...",
				ToolCalls: []protocol.ExportedToolCall{{
					ID:   "call-1",
					Type: "function",
					Function: protocol.ExportedToolFunction{
						Name:      "Shell",
						Arguments: `{"command":"ls"}`,
					},
				}},
			},
			{Role: "tool", Content: json.RawMessage(`"a.txt"`), ToolCallID: "call-1", Name: "Shell"},
		},
		Iterations: []protocol.ExportedIteration{
			{Iteration: 1, Content: "let me check", Tokens: 12, TTFTMs: 300},
		},
	}

	want, err := json.MarshalIndent(sess, "", "  ")
	if err != nil {
		t.Fatalf("reference MarshalIndent failed: %v", err)
	}

	var buf bytes.Buffer
	if err := writeSessionJSON(&buf, sess); err != nil {
		t.Fatalf("writeSessionJSON failed: %v", err)
	}
	got := buf.String()

	// 断言 1：除末尾多一个 '\n' 外逐字节相同。
	if strings.TrimSuffix(got, "\n") != string(want) {
		t.Fatalf("流式输出与 MarshalIndent 不一致（会破坏 xbtp 格式契约）\n--- want ---\n%s\n--- got ---\n%s", want, got)
	}
	if !strings.HasSuffix(got, "\n") {
		t.Fatalf("json.Encoder 应保留末尾换行，实际没有")
	}

	// 断言 2：可完整还原。
	var back protocol.ExportedSession
	if err := json.Unmarshal([]byte(got), &back); err != nil {
		t.Fatalf("导出结果无法被 json.Unmarshal 还原: %v", err)
	}
	if len(back.Messages) != len(sess.Messages) || len(back.Iterations) != 1 {
		t.Fatalf("还原后字段丢失: messages=%d iterations=%d", len(back.Messages), len(back.Iterations))
	}
	if back.Messages[1].ToolCalls[0].Function.Name != "Shell" {
		t.Fatalf("tool call 内容丢失: %+v", back.Messages[1].ToolCalls)
	}
}

// TestDoExportSessionDropsTokenLogprobsBeforeWrite 守护「导出前清 TokenLogprobs」这条
// 契约：导出文件里不应出现 token_logprobs（那是 rl-trace*.jsonl 的职责）。
// 这里只验证序列化层行为（doExportSession 依赖 RPC，不适合单测）。
func TestDoExportSessionDropsTokenLogprobsBeforeWrite(t *testing.T) {
	sess := &protocol.ExportedSession{
		Messages: []protocol.ExportedMessage{{
			Role:    "assistant",
			Content: json.RawMessage(`"hi"`),
			TokenLogprobs: []llm.TokenLogprob{
				{Token: "h", TokenID: 1, Logprob: -0.1},
			},
		}},
	}
	// 复刻 doExportSession 里的清理步骤。
	for i := range sess.Messages {
		sess.Messages[i].TokenLogprobs = nil
	}
	var buf bytes.Buffer
	if err := writeSessionJSON(&buf, sess); err != nil {
		t.Fatalf("writeSessionJSON failed: %v", err)
	}
	if strings.Contains(buf.String(), "token_logprobs") {
		t.Fatalf("导出文件不应含 token_logprobs:\n%s", buf.String())
	}
}

// TestWriteSessionJSONPeakMemoryIsBounded 是「真正流式」的判别力测试。
//
// 判据：对一个约 10MB JSON 的会话，
//
//	流式写入完成后的堆增量 ≈ 0（临时分配已释放，只剩输入数据本身）；
//	整份 Marshal 完成后 data 仍存活 ⇒ 堆增量 ≈ 整份 JSON 大小。
//
// mutation 判别力：
//   - 把实现改回 `json.MarshalIndent(session); w.Write(data)` ⇒ 增量 ≈ 46MB ⇒ 必红；
//   - 改回 `json.Encoder.Encode`（同样内部整份 marshal）⇒ 同样必红；
//     这两点都实测过（59.3MB / 46.6MB per op）。
func TestWriteSessionJSONPeakMemoryIsBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("内存峰值测试在 -short 下跳过")
	}
	sess := benchSession(4096) // 约 8MB 原始内容 / 约 10MB JSON

	measure := func(fn func() any) uint64 {
		runtime.GC()
		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)
		keep := fn()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(keep)
		if after.HeapAlloc < before.HeapAlloc {
			return 0
		}
		return after.HeapAlloc - before.HeapAlloc
	}

	streamDelta := measure(func() any {
		if err := writeSessionJSON(io.Discard, sess); err != nil {
			t.Fatalf("writeSessionJSON: %v", err)
		}
		return nil
	})

	marshalDelta := measure(func() any {
		b, err := json.MarshalIndent(sess, "", "  ")
		if err != nil {
			t.Fatalf("MarshalIndent: %v", err)
		}
		return b
	})

	t.Logf("流式写入后堆增量 = %.1f MB；整份 Marshal 后堆增量 = %.1f MB",
		float64(streamDelta)/(1<<20), float64(marshalDelta)/(1<<20))

	if marshalDelta < 8<<20 {
		t.Fatalf("对照组异常：整份 Marshal 只占 %.1f MB，测试数据太小不足以判别", float64(marshalDelta)/(1<<20))
	}
	if streamDelta*4 > marshalDelta {
		t.Fatalf("流式写入残留 %.1f MB，未显著低于整份 Marshal 的 %.1f MB ⇒ 实现不是真流式",
			float64(streamDelta)/(1<<20), float64(marshalDelta)/(1<<20))
	}
}

// benchSession 构造 4096 条 × 2KB 的会话（约 8MB 原始内容，JSON 约 10MB）。
func benchSession(msgs int) *protocol.ExportedSession {
	m := make([]protocol.ExportedMessage, msgs)
	payload := json.RawMessage(`"` + strings.Repeat("x", 2048) + `"`)
	for i := range m {
		m[i] = protocol.ExportedMessage{Role: "assistant", Content: payload}
	}
	return &protocol.ExportedSession{ID: "bench", Messages: m}
}

// BenchmarkWriteSessionJSON 量化 A 的内存收益（go test -bench . -benchmem）。
//
// ⚠️ 必须写到 io.Discard（模拟真实 os.File 的「边写边落盘」）而不是 bytes.Buffer
// —— 写 Buffer 等于人为把整份 JSON 攒在内存里，会掩盖流式的收益（实测 Buffer 版
// 67.9MB/op 反超 Marshal 的 46.6MB/op，是 benchmark 设计错误，不是实现更差）。
func BenchmarkWriteSessionJSON(b *testing.B) {
	sess := benchSession(4096)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := writeSessionJSON(io.Discard, sess); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkMarshalIndentSession 是对照组：旧实现（整份 JSON 一个 []byte）。
func BenchmarkMarshalIndentSession(b *testing.B) {
	sess := benchSession(4096)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := json.MarshalIndent(sess, "", "  "); err != nil {
			b.Fatal(err)
		}
	}
}
