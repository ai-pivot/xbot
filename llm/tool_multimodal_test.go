package llm

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type stubViewImageResolver struct {
	dataURL string
}

func (s stubViewImageResolver) ResolveImage(_ context.Context, _ string) (string, error) {
	return s.dataURL, nil
}

func (s stubViewImageResolver) LocalPath(ref string) (string, bool) {
	if strings.HasPrefix(ref, "/api/files/viewimg/") {
		return "/tmp/xbot-home/view_images/" + strings.TrimPrefix(ref, "/api/files/viewimg/"), true
	}
	return "", false
}

func TestOpenAI_ToolMessageInlineImages(t *testing.T) {
	mc := &MultimodalConfig{
		VisionEnabled: true,
		ImageResolver: stubViewImageResolver{dataURL: "data:image/png;base64,iVBORw0KGgo="},
	}
	msgs := []ChatMessage{
		NewUserMessage("analyze score"),
		NewToolMessage("Read", "call_1", `{"path":"/tmp/h.png"}`, "Image loaded: h.png (49KB, 1275×1650).\n\n![h.png](/api/files/viewimg/abc.png)"),
	}

	out := toOpenAIMessagesWithOpts(context.Background(), msgs, "", mc, true)
	if len(out) != 2 {
		t.Fatalf("inline mode must not append fake user message: got %d messages, want 2", len(out))
	}
	raw, err := json.Marshal(out[1])
	if err != nil {
		t.Fatalf("marshal tool message: %v", err)
	}
	s := string(raw)
	if !strings.Contains(s, `"role":"tool"`) {
		t.Fatalf("expected role=tool, got %s", s)
	}
	if !strings.Contains(s, `"type":"image_url"`) || !strings.Contains(s, "data:image/png;base64,iVBORw0KGgo=") {
		t.Fatalf("expected inline image_url part inside tool message, got %s", s)
	}
	if strings.Contains(s, "[image alt=") || strings.Contains(s, "以下图片") {
		t.Fatalf("tool message must not contain caption/Chinese boilerplate, got %s", s)
	}
}

func TestOpenAI_ToolMessageFallbackForStrictOpenAI(t *testing.T) {
	mc := &MultimodalConfig{
		VisionEnabled: true,
		ImageResolver: stubViewImageResolver{dataURL: "data:image/png;base64,iVBORw0KGgo="},
	}
	msgs := []ChatMessage{
		NewUserMessage("analyze score"),
		NewToolMessage("Read", "call_1", `{"path":"/tmp/h.png"}`, "Image loaded: h.png (49KB, 1275×1650).\n\n![h.png](/api/files/viewimg/abc.png)"),
	}

	out := toOpenAIMessagesWithOpts(context.Background(), msgs, "", mc, false)
	if len(out) != 3 {
		t.Fatalf("strict fallback mode must emit tool + follow-up user: got %d messages, want 3", len(out))
	}
	toolJSON, _ := json.Marshal(out[1])
	if strings.Contains(string(toolJSON), "image_url") {
		t.Fatalf("strict mode tool message must be text-only, got %s", string(toolJSON))
	}
	userJSON, _ := json.Marshal(out[2])
	if !strings.Contains(string(userJSON), `"role":"user"`) || !strings.Contains(string(userJSON), `"type":"image_url"`) {
		t.Fatalf("strict mode follow-up user message must carry image_url, got %s", string(userJSON))
	}
}

func TestOpenAI_ToolMessageIgnoresExternalMarkdownImages(t *testing.T) {
	mc := &MultimodalConfig{
		VisionEnabled: true,
		ImageResolver: stubViewImageResolver{dataURL: "data:image/png;base64,iVBORw0KGgo="},
	}
	msgs := []ChatMessage{
		NewToolMessage("Read", "call_1", `{"path":"README.md"}`, "# Demo\n![badge](https://img.shields.io/badge/build-passing-green.svg)"),
	}
	out := toOpenAIMessagesWithOpts(context.Background(), msgs, "", mc, true)
	raw, _ := json.Marshal(out[0])
	if strings.Contains(string(raw), "image_url") {
		t.Fatalf("external markdown image in Read(README.md) must stay literal text, got %s", string(raw))
	}
}

func TestSupportsMultimodalToolMessage(t *testing.T) {
	t.Setenv("XBOT_TOOL_IMAGE_INLINE", "")
	if supportsMultimodalToolMessage("https://api.openai.com/v1") {
		t.Fatal("api.openai.com must default to fallback mode")
	}
	if supportsMultimodalToolMessage("") {
		t.Fatal("empty baseURL (default api.openai.com) must default to fallback mode")
	}
	if !supportsMultimodalToolMessage("http://127.0.0.1:8090/v1") {
		t.Fatal("local Ferrite endpoint must default to inline tool images")
	}
	if !supportsMultimodalToolMessage("https://api.deepseek.com/v1") {
		t.Fatal("DeepSeek endpoint must default to inline tool images")
	}
	t.Setenv("XBOT_TOOL_IMAGE_INLINE", "0")
	if supportsMultimodalToolMessage("http://127.0.0.1:8090/v1") {
		t.Fatal("XBOT_TOOL_IMAGE_INLINE=0 must force fallback mode")
	}
}

func TestAnthropic_ToolResultInlineImages(t *testing.T) {
	mc := &MultimodalConfig{
		VisionEnabled: true,
		ImageResolver: stubViewImageResolver{dataURL: "data:image/png;base64,iVBORw0KGgo="},
	}
	msgs := []ChatMessage{
		NewUserMessage("analyze score"),
		NewToolMessage("Read", "call_1", `{"path":"/tmp/h.png"}`, "Image loaded: h.png (49KB, 1275×1650).\n\n![h.png](/api/files/viewimg/abc.png)"),
	}
	out := toAnthropicMessages(context.Background(), msgs, false, mc)
	if len(out) != 2 {
		t.Fatalf("expected 2 anthropic messages, got %d", len(out))
	}
	raw, err := json.Marshal(out[1])
	if err != nil {
		t.Fatalf("marshal anthropic tool_result: %v", err)
	}
	s := string(raw)
	if !strings.Contains(s, `"type":"tool_result"`) || !strings.Contains(s, `"type":"image"`) || !strings.Contains(s, `"media_type":"image/png"`) {
		t.Fatalf("expected inline image block inside anthropic tool_result, got %s", s)
	}
}
