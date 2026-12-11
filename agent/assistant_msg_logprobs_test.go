package agent

import (
	"context"
	"testing"

	"xbot/llm"
)

// TestRecordAssistantMsgDropsTokenLogprobs 守护 2026-12-04 的 OOM 修复。
//
// 背景（pprof 实证）：16 并发长轨迹（80+ 轮）时 xbot-cli 内存爬到 10.8GB anon，
// go tool pprof -top -inuse_space 显示 4.62GB/4.64GB（99.70%）全在
// main.doExportSession → encoding/json.Marshal → bytes.growSlice —— 来源是
// s.messages 里每条 assistant 消息都挂着该轮完整的逐 token × top32 logprob，
// 80 轮累计约 4.6GB，最后导出时一次性序列化撞容器内存上限被 OOM kill。
//
// 修复：assistant 消息不再把 response.TokenLogprobs 塞进 s.messages。
// 数据没有丢失——它在此之前已经 append 进 s.iterTokenLogprobs，
// 并由 buildRLDumpRecord 逐轮写进 rl-trace*.jsonl。
//
// mutation 判别力：把 `TokenLogprobs: nil` 改回
// `TokenLogprobs: response.TokenLogprobs` ⇒ 本测试第一条断言必红。
func TestRecordAssistantMsgDropsTokenLogprobs(t *testing.T) {
	s := &runState{}
	resp := &llm.LLMResponse{
		Content: "hello",
		TokenLogprobs: []llm.TokenLogprob{
			{Token: "he", TokenID: 11, Logprob: -0.1},
			{Token: "llo", TokenID: 22, Logprob: -0.2},
		},
	}
	// 模拟 engine_run.go 里 recordAssistantMsg 之前的累积点（:958/:1148）：
	// iterTokenLogprobs 必须拿到完整数据，RL dump 依赖它。
	s.iterTokenLogprobs = append(s.iterTokenLogprobs, resp.TokenLogprobs...)

	s.recordAssistantMsg(context.Background(), resp)

	if len(s.messages) != 1 {
		t.Fatalf("expected exactly 1 message, got %d", len(s.messages))
	}
	if s.messages[0].TokenLogprobs != nil {
		t.Fatalf("assistant 消息必须不带 TokenLogprobs（否则会随轮次累积到 GB 级并在导出时 OOM），实际带了 %d 条",
			len(s.messages[0].TokenLogprobs))
	}
	if len(s.iterTokenLogprobs) != 2 {
		t.Fatalf("iterTokenLogprobs 必须保住 2 条（RL dump 依赖），实际 %d 条", len(s.iterTokenLogprobs))
	}
	if s.iterTokenLogprobs[0].TokenID != 11 || s.iterTokenLogprobs[1].TokenID != 22 {
		t.Fatalf("iterTokenLogprobs 内容被破坏: %+v", s.iterTokenLogprobs)
	}
}
