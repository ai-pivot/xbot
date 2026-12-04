package llm_test

import (
	"context"
	"os"
	"testing"

	"xbot/llm"
)

// TestLogprobCollection 验证 llm 层能正确请求并解析 token 级 logprob。
// 需要环境变量：
//
//	RL_TEST_BASE_URL  例如 http://127.0.0.1:31001/v1
//	RL_TEST_API_KEY
//	RL_TEST_MODEL     例如 base
func TestLogprobCollection(t *testing.T) {
	base := os.Getenv("RL_TEST_BASE_URL")
	key := os.Getenv("RL_TEST_API_KEY")
	model := os.Getenv("RL_TEST_MODEL")
	if base == "" || model == "" {
		t.Skip("RL_TEST_BASE_URL/RL_TEST_MODEL not set")
	}
	os.Setenv("XBOT_LLM_LOGPROBS", "1")
	os.Setenv("XBOT_LLM_TOP_LOGPROBS", "3")

	c := llm.NewOpenAILLM(llm.OpenAIConfig{
		BaseURL: base, APIKey: key, DefaultModel: model, MaxTokens: 16,
	})
	ctx := context.Background()
	msgs := []llm.ChatMessage{{Role: "user", Content: "Say hi"}}

	ch, err := c.GenerateStream(ctx, model, msgs, nil, "")
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	resp, err := llm.CollectStream(ctx, ch)
	if err != nil {
		t.Fatalf("CollectStream: %v", err)
	}
	t.Logf("content=%q", resp.Content)
	t.Logf("token_logprobs=%d", len(resp.TokenLogprobs))
	if len(resp.TokenLogprobs) == 0 {
		t.Fatalf("❌ 没有采集到 token logprob")
	}
	for i, tp := range resp.TokenLogprobs {
		if i < 5 {
			t.Logf("  [%d] token=%q logprob=%.4f top=%d bytes=%v",
				i, tp.Token, tp.Logprob, len(tp.TopLogprobs), tp.Bytes)
		}
	}
	// 一致性：token 数应≈completion_tokens
	t.Logf("usage.completion_tokens=%d", resp.Usage.CompletionTokens)
}
