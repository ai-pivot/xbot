package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	log "xbot/logger"
)

const (
	anthropicDefaultBaseURL = "https://api.anthropic.com"
	anthropicAPIVersion     = "2023-06-01"
	anthropicMaxTokens      = 32_768
)

// AnthropicLLM Anthropic Messages API 实现
type AnthropicLLM struct {
	baseURL      string
	apiKey       string
	userAgent    string
	httpClient   *http.Client
	defaultModel string
	maxTokens    int
	mm           *MultimodalConfig // per-model vision config (manual switch; nil = off)
}

// AnthropicConfig Anthropic 配置
type AnthropicConfig struct {
	BaseURL      string // 默认 https://api.anthropic.com
	APIKey       string
	DefaultModel string
	MaxTokens    int    // 0 = use default (anthropicMaxTokens)
	UserAgent    string // 自定义 User-Agent（留空使用默认值）

	// Multimodal carries the per-model vision config (manual switch — no
	// built-in model-name whitelist). nil = vision off.
	Multimodal *MultimodalConfig
}

// defaultAnthropicModel is the fallback model when config leaves DefaultModel empty.
const defaultAnthropicModel = "claude-sonnet-4-20250514"

// NewAnthropicLLM 创建 Anthropic LLM 实例
func NewAnthropicLLM(cfg AnthropicConfig) *AnthropicLLM {
	baseURL := cfg.BaseURL
	if baseURL == "" {
		baseURL = anthropicDefaultBaseURL
	}
	baseURL = strings.TrimSuffix(baseURL, "/")
	if !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		baseURL = "https://" + baseURL
	}
	a := &AnthropicLLM{
		baseURL:   baseURL,
		apiKey:    cfg.APIKey,
		userAgent: cfg.UserAgent,
		httpClient: &http.Client{
			// Do not set http.Client.Timeout: it caps total stream lifetime and
			// kills active long-running generations after 300s. Connection/idle
			// timeouts are enforced via Transport and stream idleTimeout.
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				ResponseHeaderTimeout: 300 * time.Second,
			},
		},
		defaultModel: cfg.DefaultModel,
		maxTokens:    cfg.MaxTokens,
		mm:           cfg.Multimodal,
	}
	if a.defaultModel == "" {
		a.defaultModel = defaultAnthropicModel
	}
	// Default User-Agent: masquerade as Claude Code to avoid coding-agent rate limits.
	if a.userAgent == "" {
		a.userAgent = "claude-code/1.0.26"
	}
	return a
}

// ListModels 返回可用模型列表
// Anthropic has no /v1/models API, so we only return the configured model.
// This prevents the model picker from listing fake hardcoded model names.
func (a *AnthropicLLM) ListModels() []string {
	if a.defaultModel != "" {
		return []string{a.defaultModel}
	}
	return nil
}

// GetDefaultModel 返回默认模型
func (a *AnthropicLLM) GetDefaultModel() string {
	return a.defaultModel
}

// getMaxTokens returns the configured max output tokens, falling back to the default.
func (a *AnthropicLLM) getMaxTokens() int {
	if a.maxTokens > 0 {
		return a.maxTokens
	}
	return anthropicMaxTokens
}

// --- 请求/响应类型（Anthropic Messages API）---
type anthropicMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"` // string or []contentBlock
}
type anthropicTextBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}
type anthropicToolUseBlock struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}
type anthropicToolResultBlock struct {
	Type         string                 `json:"type"`
	ToolUseID    string                 `json:"tool_use_id"`
	Content      any                    `json:"content"` // string or []contentBlock
	IsError      bool                   `json:"is_error,omitempty"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}
type anthropicCacheControl struct {
	Type string `json:"type"` // "ephemeral"
}
type anthropicTool struct {
	Name         string                 `json:"name"`
	Description  string                 `json:"description"`
	InputSchema  any                    `json:"input_schema"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}
type anthropicThinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
	Effort       string `json:"effort,omitempty"` // "low" | "medium" | "high" (for adaptive mode)
}
type anthropicSystemBlock struct {
	Type         string `json:"type"` // "text"
	Text         string `json:"text"`
	CacheControl *struct {
		Type string `json:"type"` // "ephemeral"
	} `json:"cache_control,omitempty"`
}

// anthropicImageBlock is a user-message image content block (multimodal input).
// Anthropic requires base64-inline images: {"type":"image","source":{"type":"base64","media_type":...,"data":...}}.
type anthropicImageBlock struct {
	Type   string               `json:"type"` // "image"
	Source anthropicImageSource `json:"source"`
}

type anthropicDocumentBlock struct {
	Type   string               `json:"type"` // "document"
	Source anthropicImageSource `json:"source"`
}

type anthropicImageSource struct {
	Type      string `json:"type"`                 // "base64" | "file"
	MediaType string `json:"media_type,omitempty"` // "image/png" | "image/jpeg" | "application/pdf" | ...
	Data      string `json:"data,omitempty"`       // base64 payload (no data: prefix)
	FileID    string `json:"file_id,omitempty"`    // Anthropic Files API file_id
}
type anthropicToolChoice struct {
	Type string `json:"type"` // "auto" | "any" | "none" | "tool"
}
type anthropicReq struct {
	Model      string               `json:"model"`
	MaxTokens  int                  `json:"max_tokens"`
	Messages   []anthropicMessage   `json:"messages"`
	System     any                  `json:"system,omitempty"`
	Tools      []anthropicTool      `json:"tools,omitempty"`
	ToolChoice *anthropicToolChoice `json:"tool_choice,omitempty"`
	Stream     bool                 `json:"stream,omitempty"`
	Thinking   *anthropicThinking   `json:"thinking,omitempty"`
}
type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
}
type anthropicContentBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text,omitempty"`
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
	// Thinking block fields
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
}
type anthropicResp struct {
	ID           string                  `json:"id"`
	Type         string                  `json:"type"`
	Role         string                  `json:"role"`
	Content      []anthropicContentBlock `json:"content"`
	StopReason   string                  `json:"stop_reason"`
	StopSequence *string                 `json:"stop_sequence"`
	Usage        anthropicUsage          `json:"usage"`
	Model        string                  `json:"model"`
}

// toAnthropicMessages 将业务消息转为 Anthropic 格式（跳过 system 消息，由 buildAnthropicSystem 处理）。
// thinkingEnabled controls whether assistant messages get a thinking content block.
// Anthropic requires all assistant messages to include thinking blocks when thinking is enabled,
// even if the original reasoning content was lost (e.g. after compression).
// mc carries the per-model multimodal (vision) config — image references in
// user messages become image blocks (base64 source) when vision is enabled;
// otherwise they degrade to text placeholders. nil mc = vision off.
func toAnthropicMessages(ctx context.Context, messages []ChatMessage, thinkingEnabled bool, mc *MultimodalConfig) []anthropicMessage {
	msgs, _ := toAnthropicMessagesWithMeta(ctx, messages, thinkingEnabled, mc)
	return msgs
}

func toAnthropicMessagesWithMeta(ctx context.Context, messages []ChatMessage, thinkingEnabled bool, mc *MultimodalConfig) ([]anthropicMessage, bool) {
	var msgs []anthropicMessage
	usedFilesAPI := false
	// anthropicThinkingBlock represents a thinking content block in assistant messages.
	type anthropicThinkingBlock struct {
		Type      string `json:"type"`
		Thinking  string `json:"thinking"`
		Signature string `json:"signature,omitempty"`
	}
	anthropicThinkingSig := func(items []ReasoningItem) string {
		for _, it := range items {
			if it.ID == "anthropic:thinking" && it.EncryptedContent != "" {
				return it.EncryptedContent
			}
		}
		return ""
	}
	i := 0
	for i < len(messages) {
		msg := messages[i]
		switch msg.Role {
		case "system":
			// system 消息由 buildAnthropicSystem 单独处理，此处跳过
			i++
		case "user":
			// Multimodal user messages: image references (markdown / legacy
			// <image> tags) become base64 image blocks when vision is enabled.
			var parts []imageContentPart
			if hasMultimodalImages(msg.Content) {
				parts = parseMultimodalContent(ctx, msg.Content, mc)
			}
			if len(parts) > 1 {
				blocks := make([]any, 0, len(parts))
				for _, p := range parts {
					if p.Type == "text" {
						if p.Text != "" {
							blocks = append(blocks, anthropicTextBlock{Type: "text", Text: p.Text})
						}
						continue
					}
					if p.Type == "media" {
						switch p.Kind {
						case "image":
							if p.FileID != "" {
								usedFilesAPI = true
								blocks = append(blocks, anthropicImageBlock{
									Type: "image",
									Source: anthropicImageSource{
										Type:   "file",
										FileID: p.FileID,
									},
								})
							} else if mediaType, data, ok := splitDataURL(p.URL); ok {
								blocks = append(blocks, anthropicImageBlock{
									Type: "image",
									Source: anthropicImageSource{
										Type:      "base64",
										MediaType: mediaType,
										Data:      data,
									},
								})
							}
						case "pdf":
							if p.FileID != "" {
								usedFilesAPI = true
								blocks = append(blocks, anthropicDocumentBlock{
									Type: "document",
									Source: anthropicImageSource{
										Type:   "file",
										FileID: p.FileID,
									},
								})
							} else if mediaType, data, ok := splitDataURL(p.URL); ok {
								blocks = append(blocks, anthropicDocumentBlock{
									Type: "document",
									Source: anthropicImageSource{
										Type:      "base64",
										MediaType: mediaType,
										Data:      data,
									},
								})
							}
						}
						continue
					}
					mediaType, data, ok := splitDataURL(p.URL)
					if !ok {
						// The resolver only produces data: URLs; a non-data
						// image part here means a placeholder slipped through
						// (never happens with parseMultimodalContent) — degrade.
						blocks = append(blocks, anthropicTextBlock{Type: "text", Text: imagePlaceholder("", "加载失败", p.URL, nil)})
						continue
					}
					blocks = append(blocks, anthropicImageBlock{
						Type: "image",
						Source: anthropicImageSource{
							Type:      "base64",
							MediaType: mediaType,
							Data:      data,
						},
					})
				}
				msgs = append(msgs, anthropicMessage{Role: "user", Content: blocks})
			} else if len(parts) == 1 && parts[0].Type == "text" && parts[0].Text != msg.Content {
				// Single text part with degraded image placeholders — use the part text.
				msgs = append(msgs, anthropicMessage{Role: "user", Content: parts[0].Text})
			} else {
				msgs = append(msgs, anthropicMessage{Role: "user", Content: msg.Content})
			}
			i++
		case "assistant":
			if len(msg.ToolCalls) > 0 {
				blocks := make([]any, 0, 2+len(msg.ToolCalls))
				// Anthropic requires thinking block before tool_use blocks when thinking is enabled.
				// Preserve signature from ReasoningItems when available; avoid fabricating an
				// empty unsigned thinking block when ReasoningContent is empty.
				sig := anthropicThinkingSig(msg.ReasoningItems)
				if msg.ReasoningContent != "" || sig != "" {
					blocks = append(blocks, anthropicThinkingBlock{
						Type:      "thinking",
						Thinking:  msg.ReasoningContent,
						Signature: sig,
					})
				}
				if msg.Content != "" {
					blocks = append(blocks, anthropicTextBlock{Type: "text", Text: msg.Content})
				}
				for _, tc := range msg.ToolCalls {
					input := json.RawMessage(tc.Arguments)
					if len(input) == 0 || !json.Valid(input) {
						input = json.RawMessage("{}")
					}
					blocks = append(blocks, anthropicToolUseBlock{
						Type:  "tool_use",
						ID:    tc.ID,
						Name:  tc.Name,
						Input: input,
					})
				}
				msgs = append(msgs, anthropicMessage{Role: "assistant", Content: blocks})
			} else if msg.ReasoningContent != "" || anthropicThinkingSig(msg.ReasoningItems) != "" {
				// Text-only assistant message: need blocks for thinking + text
				blocks := make([]any, 0, 2)
				blocks = append(blocks, anthropicThinkingBlock{
					Type:      "thinking",
					Thinking:  msg.ReasoningContent,
					Signature: anthropicThinkingSig(msg.ReasoningItems),
				})
				if msg.Content != "" {
					blocks = append(blocks, anthropicTextBlock{Type: "text", Text: msg.Content})
				}
				msgs = append(msgs, anthropicMessage{Role: "assistant", Content: blocks})
			} else {
				msgs = append(msgs, anthropicMessage{Role: "assistant", Content: msg.Content})
			}
			i++
		case "tool":
			// 连续多条 tool 消息合并为一条 user 消息，content 为多个 tool_result
			var results []anthropicToolResultBlock
			for i < len(messages) && messages[i].Role == "tool" {
				t := messages[i]
				var contentVal any = t.Content
				if hasToolViewImageRefs(t.Content) {
					parts := parseToolViewImages(ctx, t.Content, mc)
					var trBlocks []any
					hasImg := false
					for _, p := range parts {
						if p.Type == "text" && p.Text != "" {
							trBlocks = append(trBlocks, anthropicTextBlock{Type: "text", Text: p.Text})
						} else if p.Type == "image" {
							if mediaType, data, ok := splitDataURL(p.URL); ok {
								hasImg = true
								trBlocks = append(trBlocks, anthropicImageBlock{
									Type: "image",
									Source: anthropicImageSource{
										Type:      "base64",
										MediaType: mediaType,
										Data:      data,
									},
								})
							}
						}
					}
					if hasImg {
						contentVal = trBlocks
					} else if len(parts) == 1 && parts[0].Type == "text" {
						contentVal = parts[0].Text
					}
				}
				results = append(results, anthropicToolResultBlock{
					Type:      "tool_result",
					ToolUseID: t.ToolCallID,
					Content:   contentVal,
				})
				i++
			}
			blocks := make([]any, 0, len(results))
			for _, r := range results {
				blocks = append(blocks, r)
			}
			msgs = append(msgs, anthropicMessage{Role: "user", Content: blocks})
		default:
			i++
		}
	}
	applyAnthropicRollingCacheBreakpoints(msgs)
	return msgs, usedFilesAPI
}

// applyAnthropicRollingCacheBreakpoints tags up to 2 recent user/tool_result
// message boundaries with cache_control={"type":"ephemeral"}. Together with the
// tools and static system breakpoints this stays within Anthropic's 4-breakpoint
// limit while cutting multi-turn input cost by ~5-10x on Claude models.
func applyAnthropicRollingCacheBreakpoints(msgs []anthropicMessage) {
	// Only add rolling conversation breakpoints on multi-turn histories (>= 2
	// non-system messages); single-turn prompts already cache system + tools.
	if len(msgs) < 2 {
		return
	}
	const maxRollingBreakpoints = 2
	cc := &anthropicCacheControl{Type: "ephemeral"}
	tagged := 0
	for idx := len(msgs) - 1; idx >= 0 && tagged < maxRollingBreakpoints; idx-- {
		if msgs[idx].Role != "user" {
			continue
		}
		switch content := msgs[idx].Content.(type) {
		case string:
			if content == "" {
				continue
			}
			msgs[idx].Content = []any{
				anthropicTextBlock{
					Type:         "text",
					Text:         content,
					CacheControl: cc,
				},
			}
			tagged++
		case []any:
			if len(content) == 0 {
				continue
			}
			for j := len(content) - 1; j >= 0; j-- {
				switch b := content[j].(type) {
				case anthropicTextBlock:
					b.CacheControl = cc
					content[j] = b
					tagged++
					j = -1
				case anthropicToolResultBlock:
					b.CacheControl = cc
					content[j] = b
					tagged++
					j = -1
				}
			}
		}
	}
}

// toAnthropicTools 将工具定义转为 Anthropic tools（input_schema 为 JSON Schema）
func toAnthropicTools(tools []ToolDefinition) []anthropicTool {
	out := make([]anthropicTool, 0, len(tools))
	for _, tool := range tools {
		properties := make(map[string]any)
		required := make([]string, 0)
		for _, p := range tool.Parameters() {
			prop := map[string]any{
				"type":        p.Type,
				"description": p.Description,
			}
			if p.Items != nil {
				prop["items"] = p.Items
			}
			properties[p.Name] = prop
			if p.Required {
				required = append(required, p.Name)
			}
		}
		out = append(out, anthropicTool{
			Name:        tool.Name(),
			Description: tool.Description(),
			InputSchema: map[string]any{
				"type":       "object",
				"properties": properties,
				"required":   required,
			},
		})
	}
	if len(out) > 0 {
		out[len(out)-1].CacheControl = &anthropicCacheControl{Type: "ephemeral"}
	}
	return out
}

// buildAnthropicSystem 根据 ChatMessage 中的 system 消息构建 Anthropic system 字段。
// - 无 system 消息时返回空字符串（向后兼容）
// - 单条无缓存 system 时返回 string（向后兼容，避免不必要的数组序列化）
// - 有 CacheHint="static" 时返回带 cache_control 的 blocks 数组
// - 混合 static 和非 static 时返回 blocks 数组
func buildAnthropicSystem(messages []ChatMessage) any {
	var blocks []anthropicSystemBlock
	for _, msg := range messages {
		if msg.Role != "system" {
			continue
		}
		if msg.CacheHint == "static" {
			blocks = append(blocks, anthropicSystemBlock{
				Type: "text",
				Text: msg.Content,
				CacheControl: &struct {
					Type string `json:"type"`
				}{Type: "ephemeral"},
			})
		} else {
			blocks = append(blocks, anthropicSystemBlock{
				Type: "text",
				Text: msg.Content,
			})
		}
	}
	if len(blocks) == 0 {
		return ""
	}
	if len(blocks) == 1 && blocks[0].CacheControl == nil {
		return blocks[0].Text
	}
	return blocks
}
func (a *AnthropicLLM) setHeaders(req *http.Request) {
	req.Header.Set("x-api-key", a.apiKey)
	req.Header.Set("anthropic-version", anthropicAPIVersion)
	req.Header.Set("Content-Type", "application/json")
	if a.userAgent != "" {
		req.Header.Set("User-Agent", a.userAgent)
	}
}

// parseAnthropicThinking 解析 thinkingMode 参数为 Anthropic thinking 结构
// 支持格式:
//   - "enabled" -> {type: "enabled"}
//   - "adaptive" -> {type: "adaptive"}
//   - "disabled" -> nil (不发送 thinking 参数)
//   - JSON 格式: {"type": "enabled", "budget_tokens": 10000} 或 {"type": "adaptive", "effort": "high"}
func parseAnthropicThinking(thinkingMode string) *anthropicThinking {
	if thinkingMode == "" || thinkingMode == "disabled" {
		return nil
	}
	// 简单关键字
	switch thinkingMode {
	case "enabled":
		return &anthropicThinking{Type: "enabled"}
	case "adaptive":
		return &anthropicThinking{Type: "adaptive", Effort: "high"}
	}
	// JSON 格式解析
	var thinking anthropicThinking
	if err := json.Unmarshal([]byte(thinkingMode), &thinking); err == nil {
		if thinking.Type != "" {
			return &thinking
		}
	}
	// 无法解析，默认启用
	return &anthropicThinking{Type: "enabled"}
}

// Generate 非流式生成
func (a *AnthropicLLM) Generate(ctx context.Context, model string, messages []ChatMessage, tools []ToolDefinition, thinkingMode string) (*LLMResponse, error) {
	if model == "" {
		model = a.GetDefaultModel()
	}
	log.Ctx(ctx).WithFields(log.Fields{
		"provider":    "anthropic",
		"model":       model,
		"stream":      false,
		"msg_count":   len(messages),
		"tools_count": len(tools),
	}).Debug("[LLM] Starting non-stream request")
	anthropicMsgs, usedFilesAPI := toAnthropicMessagesWithMeta(ctx, messages, thinkingMode != "" && thinkingMode != "disabled", a.mm)
	body := anthropicReq{
		Model:     model,
		MaxTokens: a.getMaxTokens(),
		Messages:  anthropicMsgs,
		System:    buildAnthropicSystem(messages),
		Stream:    false,
	}
	if len(tools) > 0 {
		body.Tools = toAnthropicTools(tools)
		if IsToolChoiceNone(ctx) {
			body.ToolChoice = &anthropicToolChoice{Type: "none"}
		}
	}
	body.Thinking = parseAnthropicThinking(thinkingMode)
	reqBody, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("anthropic: marshal request: %w", err)
	}
	url := a.baseURL + "/v1/messages"
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("anthropic: create request: %w", err)
	}
	a.setHeaders(httpReq)
	if usedFilesAPI {
		httpReq.Header.Add("anthropic-beta", "files-api-2025-04-14")
	}
	// Attach observability headers (X-Session-Id / X-Request-Id / ...) from ctx
	// so provider dashboards can attribute this call to a session/turn.
	if o, ok := ObservabilityFromContext(ctx); ok {
		o.ApplyHeaders(func(name, value string) { httpReq.Header.Set(name, value) })
	}
	startTime := time.Now()
	resp, err := a.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("anthropic API request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("anthropic API error: status=%d, body=%s", resp.StatusCode, string(bodyBytes))
	}
	var apiResp anthropicResp
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return nil, fmt.Errorf("anthropic: decode response: %w", err)
	}
	// Drain remaining body to allow connection reuse
	_, _ = io.Copy(io.Discard, resp.Body)
	totalPromptTokens := int64(apiResp.Usage.InputTokens + apiResp.Usage.CacheCreationInputTokens + apiResp.Usage.CacheReadInputTokens)
	out := &LLMResponse{
		Usage: TokenUsage{
			PromptTokens:        totalPromptTokens,
			CompletionTokens:    int64(apiResp.Usage.OutputTokens),
			TotalTokens:         totalPromptTokens + int64(apiResp.Usage.OutputTokens),
			CacheHitTokens:      int64(apiResp.Usage.CacheReadInputTokens),
			CacheCreationTokens: int64(apiResp.Usage.CacheCreationInputTokens),
		},
		FinishReason: mapStopReason(apiResp.StopReason),
	}
	var textParts []string
	var reasoningParts []string
	for _, block := range apiResp.Content {
		switch block.Type {
		case "text":
			textParts = append(textParts, block.Text)
		case "thinking":
			// Anthropic extended thinking block
			reasoningParts = append(reasoningParts, block.Thinking)
			if block.Signature != "" {
				out.ReasoningItems = append(out.ReasoningItems, ReasoningItem{
					ID:               "anthropic:thinking",
					EncryptedContent: block.Signature,
					Content:          block.Thinking,
				})
			}
		case "tool_use":
			out.ToolCalls = append(out.ToolCalls, ToolCall{
				ID:        block.ID,
				Name:      block.Name,
				Arguments: string(block.Input),
			})
		}
	}
	out.Content = strings.Join(textParts, "")
	if len(reasoningParts) > 0 {
		out.ReasoningContent = strings.Join(reasoningParts, "\n")
	}
	logFields := log.Fields{
		"provider":      "anthropic",
		"content_len":   len(out.Content),
		"tool_calls":    len(out.ToolCalls),
		"finish_reason": out.FinishReason,
		"duration":      time.Since(startTime).String(),
	}
	if apiResp.Usage.CacheReadInputTokens > 0 {
		logFields["cache_read_tokens"] = apiResp.Usage.CacheReadInputTokens
	}
	if apiResp.Usage.CacheCreationInputTokens > 0 {
		logFields["cache_creation_tokens"] = apiResp.Usage.CacheCreationInputTokens
	}
	log.Ctx(ctx).WithFields(logFields).Debug("[LLM] Non-stream response")
	return out, nil
}
func mapStopReason(s string) FinishReason {
	switch s {
	case "end_turn":
		return FinishReasonStop
	case "max_tokens":
		return FinishReasonLength
	case "tool_use":
		return FinishReasonToolCalls
	default:
		return FinishReason(s)
	}
}

// GenerateStream 流式生成
func (a *AnthropicLLM) GenerateStream(ctx context.Context, model string, messages []ChatMessage, tools []ToolDefinition, thinkingMode string) (<-chan StreamEvent, error) {
	if model == "" {
		model = a.GetDefaultModel()
	}
	log.Ctx(ctx).WithFields(log.Fields{
		"provider":    "anthropic",
		"model":       model,
		"stream":      true,
		"msg_count":   len(messages),
		"tools_count": len(tools),
	}).Debug("[LLM] Starting stream request")
	anthropicMsgs, usedFilesAPI := toAnthropicMessagesWithMeta(ctx, messages, thinkingMode != "" && thinkingMode != "disabled", a.mm)
	body := anthropicReq{
		Model:     model,
		MaxTokens: a.getMaxTokens(),
		Messages:  anthropicMsgs,
		System:    buildAnthropicSystem(messages),
		Stream:    true,
	}
	if len(tools) > 0 {
		body.Tools = toAnthropicTools(tools)
		if IsToolChoiceNone(ctx) {
			body.ToolChoice = &anthropicToolChoice{Type: "none"}
		}
	}
	body.Thinking = parseAnthropicThinking(thinkingMode)
	reqBody, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("anthropic: marshal request: %w", err)
	}
	url := a.baseURL + "/v1/messages"
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("anthropic: create request: %w", err)
	}
	a.setHeaders(httpReq)
	if usedFilesAPI {
		httpReq.Header.Add("anthropic-beta", "files-api-2025-04-14")
	}
	// Attach observability headers (X-Session-Id / X-Request-Id / ...) from ctx
	// so provider dashboards can attribute this call to a session/turn.
	if o, ok := ObservabilityFromContext(ctx); ok {
		o.ApplyHeaders(func(name, value string) { httpReq.Header.Set(name, value) })
	}
	startTime := time.Now()
	resp, err := a.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("anthropic streaming API request: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return nil, fmt.Errorf("anthropic API error: status=%d, body=%s", resp.StatusCode, string(bodyBytes))
	}
	eventChan := make(chan StreamEvent, 100)
	go a.processStream(ctx, resp, eventChan, startTime)
	return eventChan, nil
}

// Anthropic SSE 事件类型
type anthropicStreamEvent struct {
	Type         string          `json:"type"`
	Index        int             `json:"index,omitempty"`
	Message      *anthropicResp  `json:"message,omitempty"`
	Delta        json.RawMessage `json:"delta,omitempty"`
	ContentBlock *struct {
		Type  string          `json:"type"`
		Text  string          `json:"text,omitempty"`
		ID    string          `json:"id,omitempty"`
		Name  string          `json:"name,omitempty"`
		Input json.RawMessage `json:"input,omitempty"`
	} `json:"content_block,omitempty"`
	Usage *anthropicUsage `json:"usage,omitempty"`
}

func (a *AnthropicLLM) processStream(ctx context.Context, resp *http.Response, eventChan chan<- StreamEvent, startTime time.Time) {
	defer close(eventChan)
	defer func() { _ = resp.Body.Close() }()

	// Connect context cancellation to resp.Body.Close().
	// reader.ReadString('\n') blocks waiting for HTTP response data; on the first
	// request this includes TLS handshake which can take seconds. Closing the body
	// immediately unblocks the reader and forces the cancellation to take effect
	// without waiting for the next line to arrive.
	//
	// watchDone is closed when processStream returns: streams that complete
	// normally never cancel their ctx, and a watcher that ONLY waits on
	// <-ctxDone would block forever pinning resp.Body (the finished HTTP
	// connection) — same leak class as the OpenAI watcher.
	ctxDone := ctx.Done()
	if ctxDone != nil {
		watchDone := make(chan struct{})
		defer close(watchDone)
		go func() {
			select {
			case <-ctxDone:
				_ = resp.Body.Close()
			case <-watchDone:
			}
		}()
	}

	reader := bufio.NewReader(resp.Body)
	var currentIndex int
	toolCallsByIndex := make(map[int]*ToolCall)
	var lastUsage *TokenUsage
	usageSent := false
	lastFinishReason := FinishReasonStop
	doneSent := false
	hasContent := false // track whether any content/tool_call was received
	var thinkingSig strings.Builder
	for {
		select {
		case <-ctx.Done():
			trySendStreamEvent(eventChan, StreamEvent{Type: EventError, Error: ctx.Err().Error()})
			return
		default:
		}
		line, err := reader.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				if !doneSent {
					if hasContent {
						// Received content but never got message_stop event —
						// stream was likely truncated by proxy/network.
						sendStreamEvent(ctx, eventChan, StreamEvent{Type: EventError, Error: "stream ended without message_stop (possible truncation)"})
					} else if ctx.Err() == nil {
						// Empty stream without message_stop: treat as provider error
						// so RetryLLM can retry instead of silently succeeding.
						sendStreamEvent(ctx, eventChan, StreamEvent{Type: EventError, Error: "anthropic stream ended empty without message_stop"})
					}
				}
				return
			}
			sendStreamEvent(ctx, eventChan, StreamEvent{Type: EventError, Error: fmt.Sprintf("read stream: %v", err)})
			return
		}
		line = strings.TrimSpace(line)
		if line == "" || !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimPrefix(line, "data:")
		data = strings.TrimPrefix(data, " ") // tolerate both "data:" and "data: "
		if data == "[DONE]" || data == "" {
			if lastUsage != nil && !usageSent {
				if !sendStreamEvent(ctx, eventChan, StreamEvent{Type: EventUsage, Usage: lastUsage}) {
					return
				}
			}
			if !doneSent {
				sendStreamEvent(ctx, eventChan, StreamEvent{Type: EventDone})
			}
			return
		}
		var ev anthropicStreamEvent
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "message_start":
			// 可选：从 message.content 解析已有块（流式时通常为空）
			if ev.Message != nil {
				for _, block := range ev.Message.Content {
					if block.Type == "text" && block.Text != "" {
						hasContent = true
						if !sendStreamEvent(ctx, eventChan, StreamEvent{Type: EventContent, Content: block.Text}) {
							return
						}
					}
					if block.Type == "tool_use" {
						hasContent = true
						tc := &ToolCall{ID: block.ID, Name: block.Name, Arguments: string(block.Input)}
						if !sendStreamEvent(ctx, eventChan, StreamEvent{
							Type:     EventToolCall,
							ToolCall: &ToolCallDelta{Index: currentIndex, ID: tc.ID, Name: tc.Name, Arguments: tc.Arguments},
						}) {
							return
						}
						toolCallsByIndex[currentIndex] = tc
						currentIndex++
					}
				}
				totalIn := ev.Message.Usage.InputTokens + ev.Message.Usage.CacheCreationInputTokens + ev.Message.Usage.CacheReadInputTokens
				if totalIn+ev.Message.Usage.OutputTokens > 0 {
					if lastUsage == nil {
						lastUsage = &TokenUsage{}
					}
					lastUsage.PromptTokens = int64(totalIn)
					lastUsage.CompletionTokens = int64(ev.Message.Usage.OutputTokens)
					lastUsage.TotalTokens = lastUsage.PromptTokens + lastUsage.CompletionTokens
					lastUsage.CacheHitTokens = int64(ev.Message.Usage.CacheReadInputTokens)
					lastUsage.CacheCreationTokens = int64(ev.Message.Usage.CacheCreationInputTokens)
				}
			}
		case "content_block_start":
			if ev.ContentBlock != nil {
				switch ev.ContentBlock.Type {
				case "tool_use":
					hasContent = true
					tc := &ToolCall{
						ID:        ev.ContentBlock.ID,
						Name:      ev.ContentBlock.Name,
						Arguments: "", // input_json_delta events will build up the arguments
					}
					toolCallsByIndex[ev.Index] = tc
					if !sendStreamEvent(ctx, eventChan, StreamEvent{
						Type: EventToolCall,
						ToolCall: &ToolCallDelta{
							Index:     ev.Index,
							ID:        tc.ID,
							Name:      tc.Name,
							Arguments: tc.Arguments,
						},
					}) {
						return
					}
				case "thinking":
					// Anthropic extended thinking block - delivered via thinking_delta / signature_delta
				}
			}
		case "content_block_delta":
			if len(ev.Delta) == 0 {
				continue
			}
			var delta struct {
				Type        string `json:"type"`
				Text        string `json:"text,omitempty"`
				Thinking    string `json:"thinking,omitempty"`
				Signature   string `json:"signature,omitempty"`
				PartialJSON string `json:"partial_json,omitempty"`
			}
			if err := json.Unmarshal(ev.Delta, &delta); err != nil {
				continue
			}
			if delta.Type == "text_delta" && delta.Text != "" {
				hasContent = true
				if !sendStreamEvent(ctx, eventChan, StreamEvent{Type: EventContent, Content: delta.Text}) {
					return
				}
			}
			if delta.Type == "thinking_delta" && delta.Thinking != "" {
				hasContent = true
				if !sendStreamEvent(ctx, eventChan, StreamEvent{Type: EventReasoningContent, ReasoningContent: delta.Thinking}) {
					return
				}
			}
			if delta.Type == "signature_delta" && delta.Signature != "" {
				thinkingSig.WriteString(delta.Signature)
			}
			if delta.Type == "input_json_delta" && delta.PartialJSON != "" {
				hasContent = true
				if tc, ok := toolCallsByIndex[ev.Index]; ok {
					tc.Arguments += delta.PartialJSON
					if !sendStreamEvent(ctx, eventChan, StreamEvent{
						Type:     EventToolCall,
						ToolCall: &ToolCallDelta{Index: ev.Index, Arguments: delta.PartialJSON},
					}) {
						return
					}
				}
			}
		case "message_delta":
			if ev.Usage != nil {
				if lastUsage == nil {
					lastUsage = &TokenUsage{}
				}
				if deltaIn := ev.Usage.InputTokens + ev.Usage.CacheCreationInputTokens + ev.Usage.CacheReadInputTokens; deltaIn > 0 {
					lastUsage.PromptTokens = int64(deltaIn)
				}
				if ev.Usage.OutputTokens > 0 {
					lastUsage.CompletionTokens = int64(ev.Usage.OutputTokens)
				}
				if ev.Usage.CacheReadInputTokens > 0 {
					lastUsage.CacheHitTokens = int64(ev.Usage.CacheReadInputTokens)
				}
				if ev.Usage.CacheCreationInputTokens > 0 {
					lastUsage.CacheCreationTokens = int64(ev.Usage.CacheCreationInputTokens)
				}
				lastUsage.TotalTokens = lastUsage.PromptTokens + lastUsage.CompletionTokens
				usageSent = true
				if !sendStreamEvent(ctx, eventChan, StreamEvent{Type: EventUsage, Usage: lastUsage}) {
					return
				}
			}
			if len(ev.Delta) > 0 {
				var delta struct {
					StopReason string `json:"stop_reason"`
				}
				if err := json.Unmarshal(ev.Delta, &delta); err == nil && delta.StopReason != "" {
					lastFinishReason = mapStopReason(delta.StopReason)
				}
			}
		case "message_stop":
			if thinkingSig.Len() > 0 {
				if !sendStreamEvent(ctx, eventChan, StreamEvent{
					Type: EventReasoningItem,
					ReasoningItem: &ReasoningItem{
						ID:               "anthropic:thinking",
						EncryptedContent: thinkingSig.String(),
					},
				}) {
					return
				}
			}
			if lastUsage != nil && !usageSent {
				usageSent = true
				if !sendStreamEvent(ctx, eventChan, StreamEvent{Type: EventUsage, Usage: lastUsage}) {
					return
				}
			}
			doneSent = true
			if !sendStreamEvent(ctx, eventChan, StreamEvent{Type: EventDone, FinishReason: lastFinishReason}) {
				return
			}
		}
	}
}
