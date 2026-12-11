package llm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestPromptTokenIDsFromEmptyChoicesChunk 守护：prompt_token_ids 必须在
// **chunk 级**解析，不能放进 `for _, choice := range chunk.Choices`。
//
// 引擎把它放在一个 `choices: []` 的独立 chunk 里（与 sglext 同一个坑），
// 放进 choice 循环 ⇒ 循环体不执行 ⇒ 永远拿不到。
//
// mutation 判别力：把解析移回 choice 循环内 ⇒ 本测试收不到
// EventPromptTokenIDs ⇒ 必红（实测就是这样丢了整批 prompt token ids）。
func TestPromptTokenIDsFromEmptyChoicesChunk(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// ① choices 为空的独立 chunk，只带 prompt_token_ids
		_, _ = io.WriteString(w, `data: {"id":"1","object":"chat.completion.chunk","choices":[],"prompt_token_ids":[0,128799,77666,288]}`+"\n\n")
		// ② 正常内容 chunk
		_, _ = io.WriteString(w, `data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"id":"1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	o := NewOpenAILLM(OpenAIConfig{BaseURL: srv.URL, APIKey: "k", MaxTokens: 8})
	ch, err := o.GenerateStream(context.Background(), "m",
		[]ChatMessage{{Role: "user", Content: "hi"}}, nil, "")
	if err != nil {
		t.Fatalf("建流失败: %v", err)
	}

	var got []int64
	for ev := range ch {
		if ev.Type == EventPromptTokenIDs && len(ev.PromptTokenIDs) > 0 {
			got = ev.PromptTokenIDs
		}
	}
	if len(got) != 4 || got[0] != 0 || got[1] != 128799 || got[3] != 288 {
		t.Fatalf("未收到正确的 prompt_token_ids，得到 %v（期望 [0 128799 77666 288]）", got)
	}
}
