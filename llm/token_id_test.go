package llm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestTokenIDFromEngineExtension 守护：token_id 必须从引擎下发的扩展字段
// 原样读入 —— **绝不允许**从 token 文本/bytes 反推。
//
// 事实依据（2026-12-04 实测 43512 个 token）：
//   - 同一显示文本对应多个合法 vocab id，例：'½' → 23951（bytes 法）与 124（文本法）；
//   - bytes 法整体只命中 99.45%，反推必然给 RL/GRPO 训练注入错误的 token 序列。
//
// mutation 判别力：删掉 openai.go 里从 ExtraFields["token_id"] 解析的两段 ⇒
// 本测试 TokenID 全为 0 ⇒ 必红。
func TestTokenIDFromEngineExtension(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// 顶层 token 的 token_id = 128822，top_logprobs 里第一候选 token_id = 5
		_, _ = io.WriteString(w, `data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"Hi"},"logprobs":{"content":[{"token":"Hi","token_id":128822,"bytes":[72,105],"logprob":-0.25,"top_logprobs":[{"token":"Hello","token_id":5,"logprob":-1.5},{"token":"Hi","token_id":128822,"logprob":-0.25}]}]},"finish_reason":null}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"id":"1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	o := NewOpenAILLM(OpenAIConfig{BaseURL: srv.URL, APIKey: "k", MaxTokens: 10,
		Logprobs: true, TopLogprobs: 32})

	ch, err := o.GenerateStream(context.Background(), "m",
		[]ChatMessage{{Role: "user", Content: "hi"}}, nil, "")
	if err != nil {
		t.Fatalf("建流失败: %v", err)
	}

	var got *TokenLogprob
	for ev := range ch {
		if ev.Type == EventTokenLogprob && ev.TokenLogprob != nil {
			got = ev.TokenLogprob
		}
	}
	if got == nil {
		t.Fatal("未收到 EventTokenLogprob（logprobs 未被解析）")
	}
	if got.TokenID != 128822 {
		t.Errorf("顶层 token_id = %d，期望 128822（必须原样来自引擎，不得反推）", got.TokenID)
	}
	if len(got.TopLogprobs) != 2 {
		t.Fatalf("top_logprobs 数量 = %d，期望 2", len(got.TopLogprobs))
	}
	if got.TopLogprobs[0].TokenID != 5 {
		t.Errorf("top[0].token_id = %d，期望 5", got.TopLogprobs[0].TokenID)
	}
	if got.TopLogprobs[1].TokenID != 128822 {
		t.Errorf("top[1].token_id = %d，期望 128822", got.TopLogprobs[1].TokenID)
	}
}
