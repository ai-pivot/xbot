package main

import "testing"

func TestDetectOutboundLLMError(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantHit bool
	}{
		{
			name:    "normal_final_reply",
			content: "Investigation complete. Flag written to /app/output/flag.txt.",
			wantHit: false,
		},
		{
			name:    "partial_llm_conn_refused",
			content: "Next I'll rebuild the module.\n\n> ⚠️ LLM 调用失败 (连接被拒绝)，以上为部分结果。",
			wantHit: true,
		},
		{
			name:    "partial_llm_service_unavailable",
			content: "Checking remaining errors.\n\n> ⚠️ LLM 调用失败 (服务暂时不可用)，以上为部分结果。",
			wantHit: true,
		},
		{
			name:    "fatal_llm_error_no_partial",
			content: "❌ LLM 服务调用失败 (服务端错误)，请稍后重试。",
			wantHit: true,
		},
		{
			name:    "context_window_exceeded",
			content: "⚠️ Context window exceeded. Use /new to start a new conversation.",
			wantHit: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := detectOutboundLLMError(tc.content)
			if tc.wantHit && got == "" {
				t.Fatalf("expected non-empty error for %q, got empty", tc.content)
			}
			if !tc.wantHit && got != "" {
				t.Fatalf("expected empty error for %q, got %q", tc.content, got)
			}
		})
	}
}
