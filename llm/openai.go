package llm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	log "xbot/logger"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/packages/respjson"
	"github.com/openai/openai-go/v3/packages/ssestream"
)

// OpenAILLM OpenAI LLM 实现
type OpenAILLM struct {
	client            *openai.Client
	mu                sync.RWMutex      // 保护 models 和 defaultModel 的并发读写（C-12）
	models            []string          // 可用模型列表
	defaultModel      string            // 默认模型
	maxTokens         int               // 最大生成 token 数（用户配置值，作为上限）
	baseURL           string            // API base URL for error logging/diagnosis
	apiType           string            // "chat_completions" (default) | "responses"
	onModelsLoaded    func([]string)    // callback after models loaded from API
	onModelsLoadError func(error)       // callback after models load fails
	modelsLoaded      bool              // true after first ListModels() triggers async fetch
	mm                *MultimodalConfig // per-model vision config (manual switch; nil = off)
	// logprobs/topLogprobs：逐 token 对数概率采集开关（2026-12-02，GRPO/RL 用）
	logprobs    bool
	topLogprobs int
	// returnRoutedExperts 开启后请求带 return_routed_experts（R3 / Rollout Routing Replay）
	returnRoutedExperts bool

	// maxTokensUpgrade tracks models that reject the legacy max_tokens param
	// and need the newer max_completion_tokens. Learned at runtime via 400 errors.
	maxTokensUpgrade sync.Map // model -> bool

	// streamBodyMu/streamBodyTail capture the tail of streaming response body
	// for diagnosis when JSON decode fails mid-stream.
	streamBodyMu   sync.Mutex
	streamBodyTail []byte
}

// OpenAIConfig OpenAI 配置
type OpenAIConfig struct {
	BaseURL      string
	APIKey       string
	DefaultModel string // 默认模型（API 获取失败时的回退模型）
	MaxTokens    int    // 最大生成 token 数（默认 defaultMaxTokens）
	UserAgent    string // 自定义 User-Agent（留空使用默认值）

	// APIType selects the OpenAI API endpoint to use.
	// "chat_completions" (default) — POST /v1/chat/completions
	// "responses" — POST /v1/responses (OpenAI Responses API)
	APIType string

	// OnModelsLoadError is called when the async model list API call fails.
	// Used by CLI to show a toast notification.
	OnModelsLoadError func(err error)

	// OnModelsLoaded is called when the async model list API call succeeds.
	// Receives the full list of model names. Used to cache models in DB.
	OnModelsLoaded func(models []string)

	// SubscriptionID identifies the subscription that owns this client.
	// Used by OnModelsLoaded to know which subscription to update.
	SubscriptionID string

	// Multimodal carries the per-model vision config (manual switch — no
	// built-in model-name whitelist). nil = vision off + no resolver: image
	// references in user messages degrade to text placeholders.
	Multimodal *MultimodalConfig

	// Logprobs 开启逐 token 对数概率采集（2026-12-02，GRPO/RL 训练用）。
	// 默认 false —— 关闭时请求不带宽 logprobs 字段、session.json 也不多任何内容，
	// 对现有评测/前端零影响。
	Logprobs bool
	// TopLogprobs 是每个位置额外返回的候选数量（0 = 只要所选 token 的 logprob）。
	// 仅在 Logprobs=true 时生效。
	// ⚠️ OpenAI 规范上限是 20，但 SGLang 实测支持 ≥32（训练做 KL/熵估计需要更深的
	// top-K，20 个候选不足以覆盖长尾）。因此这里**不按 OpenAI 规范裁剪**，
	// 只用一个防荒谬值的安全上界 maxTopLogprobs。
	TopLogprobs int
}

// maxTopLogprobs 是 top_logprobs 的安全上界（防止把荒谬值直接发给服务端）。
// 取 64：覆盖 SGLang 实测能力，同时远离"内存爆炸"的量级。
const maxTopLogprobs = 64

// defaultMaxTokens 默认最大生成 token 数
// Keep in sync with config.DefaultMaxOutputTokens.
const defaultMaxTokens = 32_768

// API type constants for selecting between OpenAI API endpoints.
const (
	// APITypeChatCompletions is the default API type, using POST /v1/chat/completions.
	APITypeChatCompletions = "chat_completions"
	// APITypeResponses uses the OpenAI Responses API (POST /v1/responses).
	APITypeResponses = "responses"
)

// NewOpenAILLM 创建 OpenAI LLM 实例
func NewOpenAILLM(cfg OpenAIConfig) *OpenAILLM {
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = defaultMaxTokens
	}

	log.WithField("base_url", cfg.BaseURL).Debug("[LLM] NewOpenAILLM called")
	if cfg.BaseURL == "" && cfg.APIKey == "" {
		log.Debug("[LLM] No BaseURL/APIKey configured — skipping model list fetch")
	}

	o := &OpenAILLM{
		baseURL:           cfg.BaseURL,
		apiType:           cfg.APIType,
		maxTokens:         cfg.MaxTokens,
		onModelsLoaded:    cfg.OnModelsLoaded,
		onModelsLoadError: cfg.OnModelsLoadError,
		mm:                cfg.Multimodal,
		logprobs:          cfg.Logprobs,
		topLogprobs:       cfg.TopLogprobs,
	}

	// 2026-12-02：环境变量开关（供 bench / RL rollout 场景使用，不需改 config.json）。
	//   XBOT_LLM_LOGPROBS=1       → 采集逐 token logprob
	//   XBOT_LLM_TOP_LOGPROBS=K   → 额外返回 top-K 候选（0/未设 = 不要）
	// 显式配置（cfg.Logprobs）与 env 是"或"关系：任一为真即开启。
	// 开启后请求会带宽 logprobs 字段；关闭时请求与响应均完全不变。
	// 2026-12-02：R3（Rollout Routing Replay）开关。
	//   XBOT_LLM_ROUTED_EXPERTS=1 → 请求带 return_routed_experts，
	//   响应里的 base64 int32 路由快照存进 LLMResponse.RoutedExperts。
	// 需要服务端启动时带 --enable-return-routed-experts，否则服务端忽略该字段。
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("XBOT_LLM_ROUTED_EXPERTS"))); v == "1" || v == "true" {
		o.returnRoutedExperts = true
		log.Info("[LLM] routed-experts capture ENABLED (R3, via env XBOT_LLM_ROUTED_EXPERTS)")
	}

	if !o.logprobs {
		if v := strings.ToLower(strings.TrimSpace(os.Getenv("XBOT_LLM_LOGPROBS"))); v == "1" || v == "true" {
			o.logprobs = true
			if k := strings.TrimSpace(os.Getenv("XBOT_LLM_TOP_LOGPROBS")); k != "" {
				if n, err := strconv.Atoi(k); err == nil {
					o.topLogprobs = n
				}
			}
			log.WithFields(log.Fields{
				"logprobs":     o.logprobs,
				"top_logprobs": o.topLogprobs,
			}).Info("[LLM] token logprob collection ENABLED (via env XBOT_LLM_LOGPROBS)")
		}
	}

	// When both BaseURL and APIKey are empty, the client is a placeholder
	// (first-run / unconfigured). Mark modelsLoaded so triggerModelLoad()
	// won't fire a doomed HTTP request to api.openai.com.
	if cfg.BaseURL == "" && cfg.APIKey == "" {
		o.modelsLoaded = true
	}

	opts := []option.RequestOption{
		option.WithBaseURL(cfg.BaseURL),
		option.WithAPIKey(cfg.APIKey),
		// Inject custom HTTP transport to capture streaming response body
		// for diagnosis when JSON decode fails mid-stream.
		option.WithHTTPClient(&http.Client{
			Transport: &streamCaptureTransport{
				base: http.DefaultTransport,
				o:    o,
			},
		}),
	}
	// 2026-12-02：R3——`return_routed_experts` **不用 client 级 WithJSONSet**：
	// 实测 client 级与请求级同时设置会让 SDK 的响应解析丢字段（chunk.ExtraFields
	// 恒空）。改为在每次请求的 opts 里显式注入（见 GenerateStream / Generate）。

	// Strip Go SDK fingerprint headers — TypeScript clients (opencode, cursor)
	// never send these. Options run AFTER requestconfig sets defaults, so
	// WithHeaderDel correctly removes them.
	for _, h := range stainlessHeaders {
		opts = append(opts, option.WithHeaderDel(h))
	}

	// Set custom User-Agent if provided, otherwise use default (opencode).
	ua := cfg.UserAgent
	if ua == "" {
		ua = DefaultOpenAIUserAgent
	}
	opts = append(opts, option.WithHeader("User-Agent", ua))

	client := openai.NewClient(opts...)

	o.client = &client

	// Set fallback model immediately so ListModels() always returns something.
	if cfg.DefaultModel != "" {
		o.mu.Lock()
		o.models = []string{cfg.DefaultModel}
		o.mu.Unlock()
	}

	// Lazy: don't fire LoadModelsFromAPI in constructor.
	// Trigger on first ListModels() call instead, so unused clients
	// (e.g. subscriptions for users who haven't sent a message yet)
	// don't spam the API on startup.

	return o
}

// DefaultOpenAIUserAgent is the default User-Agent for OpenAI-compatible clients.
// Matches opencode's User-Agent to avoid coding-agent fingerprinting.
const DefaultOpenAIUserAgent = "opencode/1.14.17"

// stainlessHeaders are headers injected by the OpenAI Go SDK that TypeScript
// clients (opencode, cursor) never send. They must be stripped to avoid
// client fingerprinting.
var stainlessHeaders = []string{
	"X-Stainless-Lang",
	"X-Stainless-Package-Version",
	"X-Stainless-OS",
	"X-Stainless-Arch",
	"X-Stainless-Runtime",
	"X-Stainless-Runtime-Version",
	"X-Stainless-Timeout",
}

// ListModels 获取可用模型列表
// Triggers an async model list fetch on the first call (lazy loading).
func (o *OpenAILLM) ListModels() []string {
	o.mu.RLock()
	result := make([]string, len(o.models))
	copy(result, o.models)
	loaded := o.modelsLoaded
	o.mu.RUnlock()

	// Lazy load: trigger async fetch on first call.
	if !loaded {
		o.triggerModelLoad()
	}

	return result
}

// triggerModelLoad fires a one-time async model list fetch.
// Subsequent calls are no-ops once modelsLoaded is set.
func (o *OpenAILLM) triggerModelLoad() {
	o.mu.Lock()
	if o.modelsLoaded {
		o.mu.Unlock()
		return
	}
	o.modelsLoaded = true
	onError := o.onModelsLoadError
	o.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := o.LoadModelsFromAPI(ctx); err != nil {
			log.WithError(err).Warn("[LLM] Failed to load models from OpenAI API")
			if onError != nil {
				onError(err)
			}
		}
	}()
}

// GetDefaultModel 获取默认模型
func (o *OpenAILLM) GetDefaultModel() string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.defaultModel != "" {
		return o.defaultModel
	}
	if len(o.models) > 0 {
		return o.models[0]
	}
	return ""
}

// MaxTokens returns the configured max output token limit.
func (o *OpenAILLM) MaxTokens() int {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.maxTokens
}

// LoadModelsFromAPI 从 OpenAI API 加载可用模型列表
func (o *OpenAILLM) LoadModelsFromAPI(ctx context.Context) error {
	log.Debug("[LLM] Loading models from OpenAI API")

	// Use ListAutoPaging to fetch ALL models across pages.
	// OpenAI may return >100 models; a single List() call only returns the first page.
	pager := o.client.Models.ListAutoPaging(ctx)
	models := make([]string, 0)
	for pager.Next() {
		models = append(models, pager.Current().ID)
	}
	if err := pager.Err(); err != nil {
		return fmt.Errorf("openai models list: %w", err)
	}

	if len(models) == 0 {
		return nil
	}

	// 更新模型列表
	o.mu.Lock()
	o.models = models
	if o.defaultModel == "" && len(o.models) > 0 {
		o.defaultModel = o.models[0]
	}
	modelCount := len(o.models)
	defaultModel := o.defaultModel
	o.mu.Unlock()

	log.WithFields(log.Fields{
		"model_count":   modelCount,
		"default_model": defaultModel,
	}).Info("[LLM] Models loaded from OpenAI API")

	// Notify callback (e.g. to cache models in DB)
	if o.onModelsLoaded != nil {
		o.onModelsLoaded(models)
	}

	return nil
}

// buildToolCallsParam 构建工具调用参数
func buildToolCallsParam(toolCalls []ToolCall) []openai.ChatCompletionMessageToolCallUnionParam {
	result := make([]openai.ChatCompletionMessageToolCallUnionParam, 0, len(toolCalls))
	for _, tc := range toolCalls {
		result = append(result, openai.ChatCompletionMessageToolCallUnionParam{
			OfFunction: &openai.ChatCompletionMessageFunctionToolCallParam{
				ID: tc.ID,
				Function: openai.ChatCompletionMessageFunctionToolCallFunctionParam{
					Name:      tc.Name,
					Arguments: tc.Arguments,
				},
			},
		})
	}
	return result
}

// extractReasoningContent 从 OpenAI 响应的 ExtraFields 中提取 reasoning_content
func extractReasoningContent(msg openai.ChatCompletionMessage) string {
	if field, ok := msg.JSON.ExtraFields["reasoning_content"]; ok {
		raw := field.Raw()
		if raw != "" && raw != "null" {
			// 尝试解析为字符串
			var str string
			if err := json.Unmarshal([]byte(raw), &str); err == nil {
				return str
			}
			// 如果解析失败，返回原始值
			return raw
		}
	}
	return ""
}

// extractReasoningContentFromDelta 从流式响应的 Delta 中提取 reasoning_content
func extractReasoningContentFromDelta(delta openai.ChatCompletionChunkChoiceDelta) string {
	if field, ok := delta.JSON.ExtraFields["reasoning_content"]; ok {
		raw := field.Raw()
		if raw != "" && raw != "null" {
			// 尝试解析为字符串
			var str string
			if err := json.Unmarshal([]byte(raw), &str); err == nil {
				return str
			}
			// 如果解析失败，返回原始值
			return raw
		}
	}
	return ""
}

// assistantMessageWithReasoning 用于构建包含 reasoning_content 的 assistant message。
// 注意：ReasoningContent 不使用 omitempty——当 thinking mode 开启时，即使值为空字符串也必须传给 API（DeepSeek 要求）。
// 此结构体仅在显式决定需要 reasoning_content 字段时才序列化（thinking mode 开启或有实际 reasoning 内容），
// 所以不带 omitempty 不会影响非 thinking 模式下的行为。
type assistantMessageWithReasoning struct {
	Role             string `json:"role"`
	Content          any    `json:"content"` // string or null — must be present per OpenAI protocol
	ReasoningContent string `json:"reasoning_content"`
	ToolCalls        any    `json:"tool_calls,omitempty"`
}

func hasAssistantReasoningHistory(messages []ChatMessage) bool {
	for _, msg := range messages {
		if msg.Role == "assistant" && msg.ReasoningContent != "" {
			return true
		}
	}
	return false
}

// toOpenAIMessages 将业务消息转换为 OpenAI 消息格式。
//
// reasoning_content 处理规则：
//
//	只要历史中出现过 assistant reasoning（无论来源模型），
//	所有 assistant 消息都会包含 reasoning_content 字段。
//	这是 API 的数据完整性要求（DeepSeek thinking 模式硬性要求回传），
//	不依赖 thinkingMode 配置——thinkingMode 只控制是否向 API 请求 thinking，
//	不应影响历史消息的 round-trip 完整性。
//
// mc carries the per-model multimodal (vision) config. nil = zero value
// (vision off → image references degrade to text placeholders). Images are
// materialized from stable references via mc.ImageResolver at request-build
// time; see llm/multimodal.go.
// maxImagesPerRequest returns the safety cap on total image content parts in a
// single Chat Completions request. Defaults to 100 (matching OpenAI/Anthropic
// limits); override via XBOT_MAX_IMAGES_PER_REQUEST (0 disables the cap).
func maxImagesPerRequest() int {
	if raw := strings.TrimSpace(os.Getenv("XBOT_MAX_IMAGES_PER_REQUEST")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			if v <= 0 {
				return 0
			}
			return v
		}
	}
	return 100
}

// isImageContentPart reports whether p will serialize as an OpenAI image_url part.
func isImageContentPart(p imageContentPart) bool {
	return p.Type == "image" || (p.Type == "media" && p.Kind == "image" && p.URL != "")
}

// trimExcessUserImages caps total image_url parts across all user messages in a
// single request to limit. When total <= limit it is a zero-cost no-op
// (preserving prompt/KV cache prefixes). When total > limit it retains the
// earliest reference images (up to min(4, limit/4)) plus the most recent images,
// replacing only excess middle images with a text placeholder.
func trimExcessUserImages(userParts map[int][]imageContentPart, userOrder []int, limit int) {
	if limit <= 0 {
		return
	}
	type imgLoc struct {
		msgIdx  int
		partIdx int
	}
	var locs []imgLoc
	for _, mi := range userOrder {
		for pi, p := range userParts[mi] {
			if isImageContentPart(p) {
				locs = append(locs, imgLoc{msgIdx: mi, partIdx: pi})
			}
		}
	}
	if len(locs) <= limit {
		return
	}
	keepHead := limit / 4
	if keepHead > 4 {
		keepHead = 4
	}
	if keepHead >= limit {
		keepHead = 0
	}
	keepTail := limit - keepHead
	evictStart := keepHead
	evictEnd := len(locs) - keepTail
	for i := evictStart; i < evictEnd; i++ {
		loc := locs[i]
		p := userParts[loc.msgIdx][loc.partIdx]
		note := "[earlier image omitted to stay within per-request image limit; call view_image again if needed]"
		if p.LocalPath != "" {
			note = fmt.Sprintf("[earlier image omitted to stay within per-request image limit; local=%q; call view_image again if needed]", p.LocalPath)
		}
		userParts[loc.msgIdx][loc.partIdx] = imageContentPart{Type: "text", Text: note}
	}
}

// supportsMultimodalToolMessage reports whether an OpenAI-compatible endpoint
// accepts multimodal content arrays (text + image_url) inside role="tool".
// DeepSeek/Ferrite/vLLM/SGLang render role="tool" image blocks natively inside
// <tool_result> (matching Claude Code / Anthropic), whereas official
// api.openai.com chat completions historically requires string-only tool content.
// Override via XBOT_TOOL_IMAGE_INLINE=1|0.
func supportsMultimodalToolMessage(baseURL string) bool {
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("XBOT_TOOL_IMAGE_INLINE"))); v != "" {
		return v == "1" || v == "true" || v == "yes"
	}
	low := strings.ToLower(strings.TrimSpace(baseURL))
	if low == "" {
		// Default OpenAI SDK target is api.openai.com.
		return false
	}
	if strings.Contains(low, "api.openai.com") {
		return false
	}
	return true
}

func toOpenAIMessages(ctx context.Context, messages []ChatMessage, thinkingMode string, mc *MultimodalConfig) []openai.ChatCompletionMessageParamUnion {
	return toOpenAIMessagesWithOpts(ctx, messages, thinkingMode, mc, true)
}

func toOpenAIMessagesWithOpts(ctx context.Context, messages []ChatMessage, thinkingMode string, mc *MultimodalConfig, inlineToolImages bool) []openai.ChatCompletionMessageParamUnion {
	thinkingEnabled := thinkingMode != "" && thinkingMode != "disabled"
	reasoningHistoryObserved := hasAssistantReasoningHistory(messages)

	// Pre-parse multimodal user and tool messages so we can enforce per-request
	// image budget cleanly across the full conversation without touching messages
	// when <= limit.
	mediaParts := make(map[int][]imageContentPart)
	var mediaOrder []int
	for i, msg := range messages {
		if msg.Role == "user" && hasMultimodalImages(msg.Content) {
			mediaParts[i] = parseMultimodalContent(ctx, msg.Content, mc)
			mediaOrder = append(mediaOrder, i)
		} else if msg.Role == "tool" && hasToolViewImageRefs(msg.Content) {
			mediaParts[i] = parseToolViewImages(ctx, msg.Content, mc)
			mediaOrder = append(mediaOrder, i)
		}
	}
	if len(mediaOrder) > 0 {
		trimExcessUserImages(mediaParts, mediaOrder, maxImagesPerRequest())
	}

	result := make([]openai.ChatCompletionMessageParamUnion, 0, len(messages))
	var deferredToolImages []openai.ChatCompletionContentPartUnionParam
	flushDeferredToolImages := func() {
		if len(deferredToolImages) == 0 {
			return
		}
		parts := make([]openai.ChatCompletionContentPartUnionParam, 0, len(deferredToolImages)+1)
		parts = append(parts, openai.TextContentPart("Attached image(s) from tool output:"))
		parts = append(parts, deferredToolImages...)
		result = append(result, openai.ChatCompletionMessageParamUnion{
			OfUser: &openai.ChatCompletionUserMessageParam{
				Content: openai.ChatCompletionUserMessageParamContentUnion{
					OfArrayOfContentParts: parts,
				},
			},
		})
		deferredToolImages = nil
	}

	for i, msg := range messages {
		if msg.Role != "tool" {
			flushDeferredToolImages()
		}
		switch msg.Role {
		case "system":
			result = append(result, openai.SystemMessage(msg.Content))
		case "user":
			// Multimodal user messages: image references (markdown / legacy
			// <image> tags) become image_url content parts when vision is
			// enabled; otherwise they degrade to text placeholders.
			parts := mediaParts[i]
			if len(parts) > 1 {
				// Multi-part message with images
				var contentParts []openai.ChatCompletionContentPartUnionParam
				for _, p := range parts {
					switch p.Type {
					case "text":
						contentParts = append(contentParts, openai.TextContentPart(p.Text))
					case "image":
						imgParam := openai.ChatCompletionContentPartImageImageURLParam{URL: p.URL}
						if p.Detail != "" {
							imgParam.Detail = p.Detail
						}
						contentParts = append(contentParts, openai.ImageContentPart(imgParam))
					case "media":
						switch p.Kind {
						case "image":
							if p.URL != "" {
								imgParam := openai.ChatCompletionContentPartImageImageURLParam{URL: p.URL}
								if p.Detail != "" {
									imgParam.Detail = p.Detail
								}
								contentParts = append(contentParts, openai.ImageContentPart(imgParam))
							}
						case "audio":
							format := ""
							switch strings.ToLower(p.MIMEType) {
							case "audio/wav", "audio/x-wav":
								format = "wav"
							case "audio/mpeg", "audio/mp3":
								format = "mp3"
							}
							if format != "" && p.RawBase64 != "" {
								contentParts = append(contentParts, openai.InputAudioContentPart(openai.ChatCompletionContentPartInputAudioInputAudioParam{
									Data:   p.RawBase64,
									Format: format,
								}))
							} else {
								contentParts = append(contentParts, openai.TextContentPart(fmt.Sprintf("[attached %s: %s (%s)]", p.Kind, p.Name, p.MIMEType)))
							}
						default:
							contentParts = append(contentParts, openai.TextContentPart(fmt.Sprintf("[attached %s: %s (%s)]", p.Kind, p.Name, p.MIMEType)))
						}
					}
				}
				result = append(result, openai.ChatCompletionMessageParamUnion{
					OfUser: &openai.ChatCompletionUserMessageParam{
						Content: openai.ChatCompletionUserMessageParamContentUnion{
							OfArrayOfContentParts: contentParts,
						},
					},
				})
			} else {
				// Single text part (or no images): fast path preserves the
				// exact original content when nothing was degraded.
				if len(parts) == 1 && parts[0].Type == "text" && parts[0].Text != msg.Content {
					// Degraded image(s) altered the content — use the part text.
					result = append(result, openai.UserMessage(parts[0].Text))
				} else {
					result = append(result, openai.UserMessage(msg.Content))
				}
			}
		case "assistant":
			// Thinking mode 开启，或有实际 reasoning_content 时，使用 param.Override 路径
			// 确保 reasoning_content 字段始终传给 API（DeepSeek thinking mode 要求）
			if thinkingEnabled || reasoningHistoryObserved || msg.ReasoningContent != "" {
				var content any = msg.Content
				if msg.Content == "" {
					content = nil // OpenAI 协议: 空 content 用 null
				}
				rawMsg := assistantMessageWithReasoning{
					Role:             "assistant",
					Content:          content,
					ReasoningContent: msg.ReasoningContent,
				}
				if len(msg.ToolCalls) > 0 {
					rawMsg.ToolCalls = buildToolCallsParamForJSON(msg.ToolCalls)
				}
				jsonData, _ := json.Marshal(rawMsg)
				overridden := param.Override[openai.ChatCompletionAssistantMessageParam](json.RawMessage(jsonData))
				result = append(result, openai.ChatCompletionMessageParamUnion{
					OfAssistant: &overridden,
				})
			} else if len(msg.ToolCalls) > 0 {
				result = append(result, openai.ChatCompletionMessageParamUnion{
					OfAssistant: &openai.ChatCompletionAssistantMessageParam{
						Content:   openai.ChatCompletionAssistantMessageParamContentUnion{OfString: param.Opt[string]{Value: msg.Content}},
						ToolCalls: buildToolCallsParam(msg.ToolCalls),
					},
				})
			} else {
				result = append(result, openai.AssistantMessage(msg.Content))
			}
		case "tool":
			parts := mediaParts[i]
			hasImg := false
			for _, p := range parts {
				if isImageContentPart(p) {
					hasImg = true
					break
				}
			}
			if !hasImg {
				if len(parts) == 1 && parts[0].Type == "text" && parts[0].Text != msg.Content {
					result = append(result, openai.ToolMessage(parts[0].Text, msg.ToolCallID))
				} else {
					result = append(result, openai.ToolMessage(msg.Content, msg.ToolCallID))
				}
				continue
			}
			if inlineToolImages {
				rawParts := make([]map[string]any, 0, len(parts))
				for _, p := range parts {
					switch p.Type {
					case "text":
						if p.Text != "" {
							rawParts = append(rawParts, map[string]any{"type": "text", "text": p.Text})
						}
					case "image":
						imgObj := map[string]any{"url": p.URL}
						if p.Detail != "" {
							imgObj["detail"] = p.Detail
						}
						rawParts = append(rawParts, map[string]any{"type": "image_url", "image_url": imgObj})
					}
				}
				rawTool := map[string]any{
					"role":         "tool",
					"tool_call_id": msg.ToolCallID,
					"content":      rawParts,
				}
				jsonData, _ := json.Marshal(rawTool)
				overridden := param.Override[openai.ChatCompletionToolMessageParam](json.RawMessage(jsonData))
				result = append(result, openai.ChatCompletionMessageParamUnion{
					OfTool: &overridden,
				})
			} else {
				var textBuf strings.Builder
				for _, p := range parts {
					switch p.Type {
					case "text":
						if p.Text != "" {
							if textBuf.Len() > 0 {
								textBuf.WriteString("\n")
							}
							textBuf.WriteString(p.Text)
						}
					case "image":
						imgParam := openai.ChatCompletionContentPartImageImageURLParam{URL: p.URL}
						if p.Detail != "" {
							imgParam.Detail = p.Detail
						}
						deferredToolImages = append(deferredToolImages, openai.ImageContentPart(imgParam))
					}
				}
				result = append(result, openai.ToolMessage(textBuf.String(), msg.ToolCallID))
			}
		}
	}
	flushDeferredToolImages()
	return result
}

// buildToolCallsParamForJSON 构建用于 JSON 序列化的 tool calls。
// OpenAI/DeepSeek-compatible chat history requires function.arguments to stay a
// JSON string, not a decoded object. Empty arguments are normalized to "{}".
func buildToolCallsParamForJSON(toolCalls []ToolCall) []map[string]any {
	result := make([]map[string]any, 0, len(toolCalls))
	for _, tc := range toolCalls {
		args := tc.Arguments
		if args == "" {
			args = "{}"
		}
		result = append(result, map[string]any{
			"id":   tc.ID,
			"type": "function",
			"function": map[string]any{
				"name":      tc.Name,
				"arguments": args,
			},
		})
	}
	return result
}

// imageContentPart represents a parsed content segment (text, image, or media).
type imageContentPart struct {
	Type string // "text" | "image" | "media"
	Text string // for text parts
	URL  string // for image/inline media parts (data: URL after resolve; raw ref before)
	// Detail is the OpenAI image_url.detail hint ("low"|"high"|"" = auto).
	Detail      string
	Kind        string // "image" | "audio" | "video" | "pdf"
	Name        string
	FileID      string
	FileURI     string
	MIMEType    string
	RawBase64   string
	LocalPath   string
	MetaSummary string
}

// parseMultimodalContent (llm/multimodal.go) supersedes the old data:-only
// parseEmbeddedImages: it resolves ANY image reference kind (data:, viewimg:,
// /api/files/download, http(s)://) through the ImageResolver and honors the
// per-model vision switch (manual PerModelConfig.Vision — no whitelist).

// toOpenAITools 将工具转换为 OpenAI 格式
func toOpenAITools(tools []ToolDefinition) []openai.ChatCompletionToolUnionParam {
	result := make([]openai.ChatCompletionToolUnionParam, 0, len(tools))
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
		// Sort required array for deterministic JSON serialization.
		// MCP tool parameters come from map iteration (non-deterministic order),
		// which produces different "required" arrays across requests,
		// breaking API-side prefix caching.
		slices.Sort(required)
		params := map[string]any{
			"type":       "object",
			"properties": properties,
			"required":   required,
		}
		result = append(result, openai.ChatCompletionToolUnionParam{
			OfFunction: &openai.ChatCompletionFunctionToolParam{
				Function: openai.FunctionDefinitionParam{
					Name:        tool.Name(),
					Description: param.Opt[string]{Value: tool.Description()},
					Parameters:  params,
				},
			},
		})
	}
	return result
}

// buildParams 构建请求参数
// modelMaxOutputTokens returns the maximum output tokens a model can produce.
// Used to clamp max_tokens/max_completion_tokens to prevent API errors when
// the user configures a value larger than the model supports.
// Returns 0 for unknown models (no clamping — let the API decide).
func modelMaxOutputTokens(model string) int {
	// Prefix match: "gpt-4.1-mini-2025-04-14" should match "gpt-4.1-mini".
	// Order matters: more specific prefixes first.
	type limit struct {
		prefix string
		tokens int
	}
	limits := []limit{
		// OpenAI GPT-4.1 family (2025-04)
		{"gpt-4.1-nano", 32768},
		{"gpt-4.1-mini", 32768},
		{"gpt-4.1", 32768},
		// OpenAI o-series reasoning models
		{"o4-mini", 100000},
		{"o3-mini", 65536},
		{"o3", 100000},
		{"o1-mini", 65536},
		{"o1", 100000},
		// OpenAI GPT-4o family
		{"gpt-4o-mini", 16384},
		{"gpt-4o", 16384},
		{"gpt-4-turbo", 4096},
		{"gpt-4-32k", 4096},
		{"gpt-4", 8192},
		{"gpt-3.5-turbo", 4096},
		// Anthropic Claude (via proxy)
		{"claude-opus-4", 32768},
		{"claude-sonnet-4", 16384},
		{"claude-3-5-sonnet", 8192},
		{"claude-3-opus", 4096},
		{"claude-3-haiku", 4096},
		// DeepSeek
		{"deepseek-r1", 16384},
		{"deepseek-reasoner", 16384},
		{"deepseek-v3", 8192},
		{"deepseek-chat", 8192},
		// Zhipu GLM
		{"glm-4-plus", 4096},
		{"glm-4", 4096},
		{"glm-4-flash", 4096},
		// Google Gemini (via proxy)
		{"gemini-2.5-pro", 65536},
		{"gemini-2.5-flash", 65536},
		{"gemini-2.0-flash", 8192},
		{"gemini-1.5-pro", 8192},
		// Qwen
		{"qwen-max", 8192},
		{"qwen-plus", 8192},
		{"qwen-turbo", 8192},
	}
	lower := strings.ToLower(model)
	for _, l := range limits {
		if strings.HasPrefix(lower, l.prefix) {
			return l.tokens
		}
	}
	return 0
}

func (o *OpenAILLM) buildParams(ctx context.Context, model string, messages []ChatMessage, tools []ToolDefinition, thinkingMode string, stream bool) openai.ChatCompletionNewParams {
	openaiMessages := toOpenAIMessagesWithOpts(ctx, messages, thinkingMode, o.mm, supportsMultimodalToolMessage(o.baseURL))

	p := openai.ChatCompletionNewParams{
		Model:    model,
		Messages: openaiMessages,
		N:        param.Opt[int64]{Value: 1},
	}

	// OpenAI API has two mutually exclusive params for max output tokens:
	//   - max_completion_tokens (new, required by o1/o3/o4/gpt-5.4+)
	//   - max_tokens (legacy, broadly compatible across all providers)
	//
	// Strategy: default to max_tokens (works everywhere including GLM, Claude
	// proxies, etc.). If a model rejects it with a 400 error, we learn at
	// runtime and switch to max_completion_tokens (see isMaxTokensParamError).
	// Note: some providers (GLM) silently ignore max_completion_tokens without
	// error, so max_tokens is the safer default.
	effectiveMaxTokens := o.maxTokens

	// Clamp to model's max output token limit to prevent API errors.
	// Models not in this table are left unclamped — the API will return
	// its own error if the value exceeds the model's limit.
	if maxOut := modelMaxOutputTokens(model); maxOut > 0 && effectiveMaxTokens > maxOut {
		effectiveMaxTokens = maxOut
	}

	if _, useNew := o.maxTokensUpgrade.Load(model); useNew {
		p.MaxCompletionTokens = param.Opt[int64]{Value: int64(effectiveMaxTokens)}
	} else {
		p.MaxTokens = param.Opt[int64]{Value: int64(effectiveMaxTokens)}
	}

	if len(tools) > 0 {
		p.Tools = toOpenAITools(tools)
		if IsToolChoiceNone(ctx) {
			p.ToolChoice = openai.ChatCompletionToolChoiceOptionUnionParam{
				OfAuto: param.NewOpt("none"),
			}
		}
	}
	// 2026-12-02：逐 token logprob 采集（GRPO/RL 训练用）。
	// 默认关闭；开启后服务端会为每个生成 token 返回 logprob（+top-K 候选）。
	// ⚠️ 只用 chat_completions 路径；Responses API 走另一条实现（未接）。
	if o.logprobs {
		p.Logprobs = param.NewOpt(true)
		if o.topLogprobs > 0 {
			k := o.topLogprobs
			if k > maxTopLogprobs {
				k = maxTopLogprobs // 安全上界，防止荒谬值发给服务端
			}
			p.TopLogprobs = param.NewOpt(int64(k))
		}
	}
	// Only set StreamOptions for streaming requests — some providers
	// (e.g. DeepSeek) reject stream_options when stream=false.
	if stream {
		p.StreamOptions = openai.ChatCompletionStreamOptionsParam{
			IncludeUsage: param.Opt[bool]{Value: true},
		}
	}
	return p
}

// extractRoutedExperts 从响应对象的未知字段里取出 SGLang 扩展的
// `sglext.routed_experts`（R3 / Rollout Routing Replay 用）。
//
// 2026-12-02 新增。
//
// 为什么要走 ExtraFields：`sglext` 是 SGLang 的私有扩展，openai-go SDK 不认识，
// 它会把这层未知字段原样收进 `ExtraFields map[string]respjson.Field`。
//
// 返回 base64 字符串（SGLang 约定：base64(int32 little-endian array)）；
// 未开启/无数据时返回空串。
func extractRoutedExperts(extra map[string]respjson.Field) string {
	f, ok := extra["sglext"]
	if !ok {
		return ""
	}
	raw := f.Raw()
	if raw == "" || raw == "null" {
		return ""
	}
	var ext struct {
		RoutedExperts string `json:"routed_experts"`
	}
	if err := json.Unmarshal([]byte(raw), &ext); err != nil {
		return ""
	}
	return ext.RoutedExperts
}

// isMaxTokensParamError checks if a 400 error is caused by the wrong
// max_tokens / max_completion_tokens parameter choice.
// Returns:
//   - "use_legacy" if the model rejects max_completion_tokens (need max_tokens)
//   - "use_new" if the model rejects max_tokens (need max_completion_tokens)
//   - "" if the error is unrelated
//
// Strategy: the rejected parameter name appears first in the error message.
// e.g. "'max_tokens' is not supported ... Use 'max_completion_tokens' instead"
// → "max_tokens" appears first → it's the rejected one → return "use_new".
func isMaxTokensParamError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	idxMT := strings.Index(msg, "max_tokens")
	idxMCT := strings.Index(msg, "max_completion_tokens")
	if idxMT < 0 && idxMCT < 0 {
		return ""
	}
	lower := strings.ToLower(msg)
	if !strings.Contains(lower, "not supported") && !strings.Contains(lower, "unsupported") {
		return ""
	}
	// "max_tokens" is NOT a substring of "max_completion_tokens", so Index is unambiguous.
	// The rejected param appears first; the suggested alternative appears later.
	if idxMT >= 0 && (idxMCT < 0 || idxMT < idxMCT) {
		return "use_new"
	}
	if idxMCT >= 0 && (idxMT < 0 || idxMCT < idxMT) {
		return "use_legacy"
	}
	return ""
}

// buildThinkingOptions 根据 thinkingMode 和模型名构建对应的 request options。
// model 用于检测实际后端（gpt-* → reasoning_effort，glm-* / deepseek-* → thinking）。
func (o *OpenAILLM) buildThinkingOptions(thinkingMode, model string) []option.RequestOption {
	if thinkingMode == "" || thinkingMode == "disabled" {
		return nil
	}

	// Resolve named modes ("enabled" / "think" / "think-max") to
	// provider-specific JSON parameters before parsing.
	thinkingMode = resolveThinkingMode(thinkingMode, model, o.baseURL)

	var opts []option.RequestOption

	// JSON 格式的 thinking 参数
	// Supports two formats:
	//   1. Flat thinking object: {"type": "enabled"} → set as "thinking" param
	//   2. Nested with extras:   {"thinking": {"type": "enabled"}, "reasoning_effort": "high"}
	//      → "thinking" object goes to "thinking" param, other keys become top-level params
	//   3. Arbitrary key-values: {"reasoning_effort": "high"} → each key is a top-level param
	if len(thinkingMode) > 0 && thinkingMode[0] == '{' {
		var customParams map[string]any
		if err := json.Unmarshal([]byte(thinkingMode), &customParams); err == nil {
			if thinkingObj, hasThinking := customParams["thinking"]; hasThinking {
				// Format 2: explicit "thinking" key + optional top-level params
				opts = append(opts, option.WithJSONSet("thinking", thinkingObj))
				for key, value := range customParams {
					if key == "thinking" {
						continue
					}
					opts = append(opts, option.WithJSONSet(key, value))
				}
			} else if _, hasType := customParams["type"]; hasType {
				// Format 1: flat thinking object
				opts = append(opts, option.WithJSONSet("thinking", customParams))
			} else {
				// Format 3: arbitrary key-values
				for key, value := range customParams {
					opts = append(opts, option.WithJSONSet(key, value))
				}
			}
		} else {
			log.WithFields(log.Fields{
				"thinking_mode": thinkingMode,
				"error":         err.Error(),
			}).Warn("[LLM] Failed to parse thinking mode as JSON, ignoring")
		}
	} else {
		log.WithField("thinking_mode", thinkingMode).Warn("[LLM] Unknown thinking mode is not valid JSON, ignoring")
	}

	return opts
}

// ---------------------------------------------------------------------------
// Thinking mode resolution: named tiers → provider-specific JSON
// ---------------------------------------------------------------------------

// detectThinkingProvider classifies the API backend from model name (primary)
// and base URL (fallback). Model prefix is the most reliable signal since
// all Chinese providers use provider="openai" in their subscription config.
func detectThinkingProvider(model, baseURL string) string {
	lower := strings.ToLower(model)
	switch {
	case strings.HasPrefix(lower, "gpt-"):
		return "openai" // reasoning_effort format
	case strings.HasPrefix(lower, "glm-"):
		return "glm" // thinking format
	case strings.HasPrefix(lower, "deepseek"):
		return "deepseek" // thinking format
	}

	// Fallback: base URL detection
	lower = strings.ToLower(baseURL)
	switch {
	case strings.Contains(lower, "macaron.xin"):
		return "openai"
	case strings.Contains(lower, "deepseek"):
		return "deepseek"
	case strings.Contains(lower, "bigmodel.cn"):
		return "glm"
	case strings.Contains(lower, "openai.com"):
		return "openai"
	default:
		return "default"
	}
}

// thinkingPresets maps named thinking tiers to provider-specific JSON
// parameters. Two tiers are defined:
//
//	think     — normal reasoning (medium effort for providers that support it)
//	think-max — maximum reasoning (high effort, may use more tokens)
//
// For DeepSeek and GLM, both tiers send the same "thinking" parameter because
// these providers use a binary on/off model — there are no effort levels.
// GLM's think-max additionally sets clear_thinking:false to preserve thinking
// output in the conversation history.
var thinkingPresets = map[string]map[string]string{
	"think": {
		"default":  `{"thinking":{"type":"enabled"}}`,
		"openai":   `{"reasoning_effort":"medium"}`,
		"deepseek": `{"thinking":{"type":"enabled"}}`,
		"glm":      `{"thinking":{"type":"enabled"}}`,
	},
	"think-max": {
		"default":  `{"thinking":{"type":"enabled"}}`,
		"openai":   `{"reasoning_effort":"high"}`,
		"deepseek": `{"thinking":{"type":"enabled"}}`,
		"glm":      `{"thinking":{"type":"enabled","clear_thinking":false}}`,
	},
}

// resolveThinkingMode maps named thinking modes ("enabled" / "think" /
// "think-max") to provider-specific JSON. Model name is used as the
// primary signal for backend detection; base URL is the fallback.
func resolveThinkingMode(thinkingMode, model, baseURL string) string {
	switch thinkingMode {
	case "enabled":
		// Backward compat: "enabled" is an alias for "think"
		thinkingMode = "think"
	case "think", "think-max":
		// already correct
	default:
		// Custom JSON or unknown — pass through
		return thinkingMode
	}

	provider := detectThinkingProvider(model, baseURL)
	preset := thinkingPresets[thinkingMode][provider]
	if preset != "" {
		return preset
	}
	// Fallback to default provider preset
	return thinkingPresets[thinkingMode]["default"]
}

func shouldFallbackToStreamForNonStreamResponse(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "text/event-stream") && strings.Contains(msg, "not") && strings.Contains(msg, "application/json")
}

func (o *OpenAILLM) generateViaStreamFallback(ctx context.Context, model string, messages []ChatMessage, tools []ToolDefinition, thinkingMode string) (*LLMResponse, error) {
	eventCh, err := o.GenerateStream(ctx, model, messages, tools, thinkingMode)
	if err != nil {
		return nil, fmt.Errorf("openai stream fallback: %w", err)
	}
	resp, err := CollectStream(ctx, eventCh)
	if err != nil {
		return nil, fmt.Errorf("openai stream fallback collect: %w", err)
	}
	return resp, nil
}

// Generate 生成 LLM 响应
func (o *OpenAILLM) Generate(ctx context.Context, model string, messages []ChatMessage, tools []ToolDefinition, thinkingMode string) (*LLMResponse, error) {
	// Route to Responses API if configured
	if o.apiType == APITypeResponses {
		return o.generateResponses(ctx, model, messages, tools, thinkingMode)
	}

	// 如果未指定模型，使用默认模型
	if model == "" {
		model = o.GetDefaultModel()
	}

	log.Ctx(ctx).WithFields(log.Fields{
		"provider":      "openai",
		"model":         model,
		"stream":        false,
		"msg_count":     len(messages),
		"tools_count":   len(tools),
		"thinking_mode": thinkingMode,
		"max_tokens":    o.maxTokens,
	}).Info("[LLM] Starting non-stream request")

	startTime := time.Now()
	params := o.buildParams(ctx, model, messages, tools, thinkingMode, false)

	// 构建 thinking mode 相关的 request options
	opts := o.buildThinkingOptions(thinkingMode, model)
	// 2026-12-02：R3 字段逐请求注入（client 级 WithJSONSet 不会自动带到调用上）
	if o.returnRoutedExperts {
		opts = append(opts, option.WithJSONSet("return_routed_experts", true))
	}
	if len(opts) > 0 {
		log.Ctx(ctx).Debugf("[LLM] Thinking mode options: %v", thinkingMode)
	}

	completion, err := o.client.Chat.Completions.New(ctx, params, opts...)
	if err != nil {
		// Auto-detect max_tokens vs max_completion_tokens mismatch and retry
		if verdict := isMaxTokensParamError(err); verdict != "" {
			if verdict == "use_new" {
				o.maxTokensUpgrade.Store(model, true)
				log.Ctx(ctx).WithField("model", model).Info("[LLM] Model requires max_completion_tokens, retrying")
			} else {
				o.maxTokensUpgrade.Delete(model)
				log.Ctx(ctx).WithField("model", model).Info("[LLM] Model requires legacy max_tokens, retrying")
			}
			params = o.buildParams(ctx, model, messages, tools, thinkingMode, false)
			completion, err = o.client.Chat.Completions.New(ctx, params, opts...)
		}
	}
	if err != nil {
		if shouldFallbackToStreamForNonStreamResponse(err) {
			log.Ctx(ctx).WithError(err).WithField("model", model).Warn("[LLM] Non-stream request returned SSE; falling back to stream collection")
			return o.generateViaStreamFallback(ctx, model, messages, tools, thinkingMode)
		}
		return nil, fmt.Errorf("openai chat completion: %w", err)
	}

	// 解析响应
	resp := &LLMResponse{}

	// 解析 token 使用统计
	resp.Usage = TokenUsage{
		PromptTokens:     completion.Usage.PromptTokens,
		CompletionTokens: completion.Usage.CompletionTokens,
		TotalTokens:      completion.Usage.TotalTokens,
	}
	// OpenAI prompt_tokens_details.cached_tokens
	if ptd := completion.Usage.PromptTokensDetails; ptd.CachedTokens > 0 {
		resp.Usage.CacheHitTokens = ptd.CachedTokens
	}

	if len(completion.Choices) > 0 {
		choice := completion.Choices[0]
		resp.Content = choice.Message.Content
		resp.FinishReason = FinishReason(choice.FinishReason)
		// 2026-12-02：R3——取服务端回传的 expert 路由快照（base64 int32）。
		// 注意：SGLang 的 `sglext` 挂在**响应顶层**（ChatCompletionResponse.sglext，
		// 见 serving_chat.py 的 `sglext=response_sglext`），不在 choice 里。
		if o.returnRoutedExperts {
			resp.RoutedExperts = extractRoutedExperts(completion.JSON.ExtraFields)
		}

		// 提取 reasoning_content（DeepSeek/OpenAI reasoning 模型）
		resp.ReasoningContent = extractReasoningContent(choice.Message)

		// BUG 5 fix: 某些 provider (DeepSeek) 会在 Content 中重复包含 reasoning_content。
		// 如果 reasoning_content 非空且 Content 以 reasoning_content 开头，去除重复部分。
		// 使用 TrimSpace 比较，避免前导空白（如 \n）导致漏判。
		if resp.ReasoningContent != "" && resp.Content != "" {
			if strings.TrimSpace(resp.Content) == strings.TrimSpace(resp.ReasoningContent) {
				resp.Content = ""
			} else if strings.HasPrefix(resp.Content, resp.ReasoningContent) {
				resp.Content = strings.TrimSpace(resp.Content[len(resp.ReasoningContent):])
			}
		}

		// 解析工具调用
		if len(choice.Message.ToolCalls) > 0 {
			resp.ToolCalls = make([]ToolCall, 0, len(choice.Message.ToolCalls))
			for _, tc := range choice.Message.ToolCalls {
				log.Ctx(ctx).WithFields(log.Fields{
					"provider":  "openai",
					"tool_id":   tc.ID,
					"tool_name": tc.Function.Name,
				}).Debug("[LLM] Tool call in response")
				resp.ToolCalls = append(resp.ToolCalls, ToolCall{
					ID:        tc.ID,
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				})
			}
		}
	}

	// Infer finish_reason from actual response data.
	// Some providers send "stop" instead of "tool_calls" even when tool_calls are present.
	if resp.FinishReason == "" && len(resp.ToolCalls) > 0 {
		resp.FinishReason = FinishReasonToolCalls
	}

	fields := log.Fields{
		"provider":          "openai",
		"duration":          time.Since(startTime).String(),
		"choices_count":     len(completion.Choices),
		"content_len":       len(resp.Content),
		"reasoning_len":     len(resp.ReasoningContent),
		"tool_calls":        len(resp.ToolCalls),
		"finish_reason":     resp.FinishReason,
		"prompt_tokens":     resp.Usage.PromptTokens,
		"completion_tokens": resp.Usage.CompletionTokens,
		"total_tokens":      resp.Usage.TotalTokens,
	}
	if isNearEmptyResponse(resp) {
		// Issue #282 note: this (non-streaming) path deliberately keeps
		// "near-empty == success" — it is NOT a stream, so stream_body_tail
		// (captured only for text/event-stream bodies) is always empty here.
		// Returning an error would push deterministic empty completions of the
		// compression/summarization paths into the RetryLLM chain.
		addNearEmptyResponseDebugFields(fields, messages, model, tools, thinkingMode)
		log.Ctx(ctx).WithFields(fields).Warn("[LLM] Request completed with near-empty response")
	} else {
		log.Ctx(ctx).WithFields(fields).Debug("[LLM] Request completed")
	}

	return resp, nil
}

// GenerateStream 流式生成 LLM 响应
// messagesCharSize sums the character payload of a message list (content +
// tool call arguments). Logged as prompt_chars on every stream request so
// "the same request is being replayed" incidents (turn-13 loop: prompt tokens
// frozen at 300880 across 19 iterations) are directly visible in logs —
// identical prompt_chars across iterations = the new iteration's messages
// never made it into the request.
func messagesCharSize(messages []ChatMessage) int {
	n := 0
	for _, m := range messages {
		n += len(m.Content)
		for _, tc := range m.ToolCalls {
			n += len(tc.Name) + len(tc.Arguments)
		}
		n += len(m.ToolName) + len(m.ToolCallID) + len(m.ToolArguments)
	}
	return n
}

// firstChunkTimeout —— 流式请求的「首帧超时」（2026-10-01 cancel 无效事故的姊妹修复：
// chat_D3D036023DB7 的 turn 3 在 10:40:47 发出请求后上游挂死，请求永挂——Run 卡在上游
// 无响应的等待里，用户 cancel 也只能标记 ctx 而收不到任何错误）。覆盖「请求发出 → 首个
// chunk」全程（TCP+TLS 建连 + 响应头 + prefill + 首 token）；首帧到达即解除（长流不受
// 限时——32k tokens 的慢速生成不会被掐断）。包级 var 供测试覆盖。
var firstChunkTimeout = 10 * time.Minute

// firstChunkGuard 把「首帧超时」的解除权交给 processStream：首帧到达（chunkCount==1）时
// Stop timer + 标记 arrived，此后 cancelFirstChunk 只是资源释放（连接不受影响）；超时先到
// 则 cancelFirstChunk 掐断连接（解除 NewStreaming/Next() 的阻塞），错误走既有 retry 链。
type firstChunkGuard struct {
	arrived *atomic.Bool
	timer   *time.Timer
	cancel  context.CancelFunc
}

func (g *firstChunkGuard) firstChunkArrived() {
	g.arrived.Store(true)
	g.timer.Stop()
}

func (o *OpenAILLM) GenerateStream(ctx context.Context, model string, messages []ChatMessage, tools []ToolDefinition, thinkingMode string) (<-chan StreamEvent, error) {
	// Route to Responses API if configured
	if o.apiType == APITypeResponses {
		return o.generateStreamResponses(ctx, model, messages, tools, thinkingMode)
	}

	// 如果未指定模型，使用默认模型
	if model == "" {
		model = o.GetDefaultModel()
	}

	log.Ctx(ctx).WithFields(log.Fields{
		"provider":      "openai",
		"model":         model,
		"stream":        true,
		"msg_count":     len(messages),
		"prompt_chars":  messagesCharSize(messages),
		"tools_count":   len(tools),
		"thinking_mode": thinkingMode,
		"max_tokens":    o.maxTokens,
	}).Info("[LLM] Starting stream request")

	startTime := time.Now()

	// 构建 thinking mode 相关的 request options
	opts := o.buildThinkingOptions(thinkingMode, model)
	if len(opts) > 0 {
		log.Ctx(ctx).Debugf("[LLM] Thinking mode options: %v", thinkingMode)
	}

	// 首帧超时（firstChunkTimeout 的注释）：上游挂死时请求不能永挂——超时掐断连接，
	// 错误冒泡走既有 retry（所有失败都指数退避）→ 最终失败 → processMessage err 分支
	// 正常收尾（busy/cancel state 不残留）。⚠️ ctx 不能用 WithTimeout（deadline 会绑到
	// 连接上、限制整个流的时长）；用手动 cancel + timer，首帧到达由 processStream 解除。
	firstCtx, cancelFirstChunk := context.WithCancel(ctx)
	var firstChunkArrived atomic.Bool
	var firstChunkTimedOut atomic.Bool
	firstTimer := time.AfterFunc(firstChunkTimeout, func() {
		if !firstChunkArrived.Load() {
			firstChunkTimedOut.Store(true)
			log.Ctx(ctx).WithFields(log.Fields{
				"provider": "openai",
				"timeout":  firstChunkTimeout.String(),
			}).Warn("[LLM] First chunk timeout — cancelling hung stream request")
			cancelFirstChunk()
		}
	})
	guard := &firstChunkGuard{arrived: &firstChunkArrived, timer: firstTimer, cancel: cancelFirstChunk}

	stream, err := o.newStreamingWithRetry(firstCtx, model, messages, tools, thinkingMode, opts)
	if err != nil {
		guard.firstChunkArrived() // 停 timer
		guard.cancel()            // 释放 child ctx 注册，避免泄漏
		if firstChunkTimedOut.Load() && ctx.Err() == nil {
			// 首帧超时由内部 cancelFirstChunk 触发，不能把 context.Canceled 冒泡给
			// RetryLLM（IsRetryableError 会把 Canceled 当用户取消而跳过重试）。
			return nil, fmt.Errorf("openai stream first chunk timeout after %s: %w", firstChunkTimeout, context.DeadlineExceeded)
		}
		return nil, fmt.Errorf("openai stream completion: %w", err)
	}

	// 创建事件 channel
	eventChan := make(chan StreamEvent, 100)

	// 启动 goroutine 处理流式响应
	go o.processStream(ctx, stream, eventChan, startTime, messages, model, tools, thinkingMode, guard)

	return eventChan, nil
}

func (o *OpenAILLM) newStreamingWithRetry(ctx context.Context, model string, messages []ChatMessage, tools []ToolDefinition, thinkingMode string, opts []option.RequestOption) (*ssestream.Stream[openai.ChatCompletionChunk], error) {
	params := o.buildParams(ctx, model, messages, tools, thinkingMode, true)
	// 2026-12-02：R3 字段必须**逐请求**注入。client 级别的 WithJSONSet 不会
	// 自动带到 NewStreaming 的每次调用上（实测请求体里缺失 → 服务端不返回
	// sglext，chunk.ExtraFields 恒空）。
	if o.returnRoutedExperts {
		opts = append(opts, option.WithJSONSet("return_routed_experts", true))
	}
	// 2026-12-04：请求引擎返回 prompt 的**真实 token id**（引擎侧 tokenize 结果）。
	// 仅在启用 RL 采集（logprobs / routed_experts / 显式开关）时发送，避免向
	// 严格校验未知字段的 OpenAI / Azure / 代理端点发私有字段导致 HTTP 400。
	if o.logprobs || o.returnRoutedExperts || strings.TrimSpace(os.Getenv("XBOT_LLM_PROMPT_TOKEN_IDS")) == "1" {
		opts = append(opts,
			option.WithJSONSet("return_prompt_token_ids", true),
			option.WithJSONSet("return_token_ids", true),
		)
	}
	// 2026-12-02：SSE 必须禁用传输压缩。Go 的 http.Client 默认发
	// `Accept-Encoding: gzip` 并**自动解压**，对 SSE 会引入缓冲/截断
	// （实测：同一请求体，curl 收到 21 个 chunk 且末尾有 sglext，
	//  xbot 只收到 5 个 chunk 且无 sglext）。强制 identity 关闭压缩。
	opts = append(opts, option.WithHeader("Accept-Encoding", "identity"))
	stream := o.client.Chat.Completions.NewStreaming(ctx, params, opts...)
	if err := stream.Err(); err != nil {
		if verdict := isMaxTokensParamError(err); verdict != "" {
			if verdict == "use_new" {
				o.maxTokensUpgrade.Store(model, true)
				log.Ctx(ctx).WithField("model", model).Info("[LLM] Stream: model requires max_completion_tokens, retrying")
			} else {
				o.maxTokensUpgrade.Delete(model)
				log.Ctx(ctx).WithField("model", model).Info("[LLM] Stream: model requires legacy max_tokens, retrying")
			}
			_ = stream.Close()
			params = o.buildParams(ctx, model, messages, tools, thinkingMode, true)
			stream = o.client.Chat.Completions.NewStreaming(ctx, params, opts...)
			if retryErr := stream.Err(); retryErr != nil {
				_ = stream.Close()
				return nil, retryErr
			}
			return stream, nil
		}
		_ = stream.Close()
		return nil, err
	}
	return stream, nil
}

// processStream 处理流式响应
func (o *OpenAILLM) processStream(ctx context.Context, stream *ssestream.Stream[openai.ChatCompletionChunk], eventChan chan<- StreamEvent, startTime time.Time, messages []ChatMessage, model string, tools []ToolDefinition, thinkingMode string, guard *firstChunkGuard) {
	defer close(eventChan)
	defer func() { _ = stream.Close() }()
	// 首帧超时的资源收尾（首帧已 Stop timer；cancel 释放 WithCancel 的 ctx 引用——首帧后
	// cancelFirstChunk 对连接无影响，因为 firstCtx 只在「未收到首帧」的超时窗口里有意义）。
	defer guard.cancel()

	// Connect context cancellation to stream.Close().
	// stream.Next() blocks on the HTTP response body read; on the first request
	// this includes DNS + TCP + TLS handshake which can take seconds. Without this
	// goroutine, ctx.Done() is only checked AFTER Next() returns, making Ctrl+C
	// feel unresponsive on the first message. Closing the stream immediately
	// unblocks Next() and forces the cancellation to take effect.
	//
	// watchDone is closed when processStream returns: streams that complete
	// normally never cancel their ctx, and a watcher that ONLY waits on
	// ctx.Done() would block forever pinning the finished stream (production
	// dump 2026-10-03: 765 leaked watchers).
	ctxDone := ctx.Done()
	if ctxDone != nil {
		watchDone := make(chan struct{})
		defer close(watchDone)
		go func() {
			select {
			case <-ctxDone:
				_ = stream.Close()
			case <-watchDone:
			}
		}()
	}

	l := log.Ctx(ctx)
	chunkCount := 0
	var firstChunkTime time.Time
	var lastUsage *TokenUsage
	var lastFinishReason FinishReason
	var hasToolCalls bool // track if any tool call deltas were seen
	toolCallArgs := make(map[int]*strings.Builder)
	// hasContent / hasReasoning track whether the provider delivered anything
	// USEFUL. A stream that yields zero chunks — or only empty deltas — is
	// indistinguishable from a clean finish once the loop exits (issue #282:
	// the caller got EventDone and recorded an empty answer as a success).
	var hasContent bool
	var hasReasoning bool

	for stream.Next() {
		select {
		case <-ctx.Done():
			l.WithFields(log.Fields{
				"provider": "openai",
				"reason":   ctx.Err().Error(),
			}).Warn("[LLM] Stream cancelled")
			// ctx is already cancelled: the consumer has stopped reading
			// (CollectStreamWithCallback returns without draining). Deliver the
			// cancellation event only if the channel has room; never block.
			select {
			case eventChan <- StreamEvent{
				Type:  EventError,
				Error: ctx.Err().Error(),
			}:
			default:
			}
			return
		default:
		}

		chunk := stream.Current()
		chunkCount++

		// 记录第一个 chunk 时间
		if chunkCount == 1 {
			firstChunkTime = time.Now()
			// 首帧到达 —— 解除首帧超时（此后 cancelFirstChunk 只是资源释放，连接不受影响；
			// 32k tokens 的慢速长流不会被限时掐断）。
			guard.firstChunkArrived()
			l.WithFields(log.Fields{
				"provider": "openai",
				"ttft":     firstChunkTime.Sub(startTime).String(),
			}).Debug("[LLM] First chunk received")
		}

		// 2026-12-02：R3——服务端回传的 expert 路由快照（base64 int32）。
		// ⚠️ 必须在 **chunk 级**提取，不能放进 `for _, choice := range
		// chunk.Choices` 里：SGLang 把 sglext 放在 **choices 为空**的独立
		// chunk 中（实测序列：`#19 choices=1 finish=stop` → `#20 choices=0
		// sglext=...` → `#21 choices=0 usage`）。放进循环内会永远取不到。
		// 流式下服务端可能在多个 chunk 重复给出累计值，消费方取最后一个非空。
		if o.returnRoutedExperts {
			if re := extractRoutedExperts(chunk.JSON.ExtraFields); re != "" {
				select {
				case eventChan <- StreamEvent{Type: EventRoutedExperts, RoutedExperts: re}:
				case <-ctx.Done():
					return
				}
			}
		}

		// 2026-12-04：prompt 的真实 token id（`return_prompt_token_ids=true`）。
		// ⚠️ 必须在 **chunk 级**提取：引擎把它放在 `choices=[]` 的独立 chunk 里
		// （与 sglext 同一个坑），放进 choice 循环会永远取不到。
		// RL/GRPO 拼 prompt 必须用它 —— 拿 messages 重新 tokenize 会因模板/特殊
		// token 不一致而整条错位。
		if f, ok := chunk.JSON.ExtraFields["prompt_token_ids"]; ok {
			var pids []int64
			if json.Unmarshal([]byte(f.Raw()), &pids) == nil && len(pids) > 0 {
				select {
				case eventChan <- StreamEvent{
					Type:           EventPromptTokenIDs,
					PromptTokenIDs: pids,
				}:
				case <-ctx.Done():
					return
				}
			}
		}

		for _, choice := range chunk.Choices {
			// 处理 reasoning_content（DeepSeek/OpenAI reasoning 模型）
			if reasoningDelta := extractReasoningContentFromDelta(choice.Delta); reasoningDelta != "" {
				hasReasoning = true
				select {
				case eventChan <- StreamEvent{
					Type:             EventReasoningContent,
					ReasoningContent: reasoningDelta,
				}:
				case <-ctx.Done():
					return
				}
			}

			// 处理文本内容
			if choice.Delta.Content != "" {
				hasContent = true
				select {
				case eventChan <- StreamEvent{
					Type:    EventContent,
					Content: choice.Delta.Content,
				}:
				case <-ctx.Done():
					return
				}
			}

			// 2026-12-02：逐 token logprob（GRPO/RL 训练需要 old_logprobs）。
			// 只在 llm.logprobs=true 时服务端才会下发；关闭时 Content 为空，
			// 本分支不执行，行为与改动前完全一致。
			// 注意：SDK 里 choice.Logprobs 是值类型（非指针），不能与 nil 比较。
			if o.logprobs && len(choice.Logprobs.Content) > 0 {
				for _, tl := range choice.Logprobs.Content {
					// 2026-12-04 OOM 根因修复：`strings.Clone` 强制复制。
					//
					// openai-go 的 Token 字段是 gjson 解出来的，而 gjson 是**零拷贝**的
					// （`Result.String()` 对 String 类型返回 `t.Str`，即原始 JSON 字节的
					// 子串）。⇒ 一个几字节的 Token string 会让**整个 chunk 的原始 JSON**
					// （单轮 logprobs top32 ≈ 200–320MB）无法释放。80 轮累计 ⇒ 24GB+，
					// 撞容器 48GB 上限被 OOM kill（dmesg: anon-rss 50GB）。
					// heap profile 实证：69.6% 落在 gjson.ParseBytes。
					// Clone 之后每个 string 独立持有自己的副本，chunk raw 可正常回收。
					ev := &TokenLogprob{
						Token:   strings.Clone(tl.Token),
						Bytes:   tl.Bytes,
						Logprob: tl.Logprob,
					}
					// 2026-12-04：token_id 由引擎直发（SGLang 扩展字段，OpenAI
					// schema 无）。**不做任何反推** —— 同一显示文本可对应多个
					// vocab id，从 token/bytes 还原会静默给出错误序列。
					// 注意：ExtraFields 里的 Field.Valid() 恒为 false（SDK 只把它当
					// "未在 schema 中声明的字段"容器），但 Raw() 有真实值 ⇒ 直接解析。
					if f, ok := tl.JSON.ExtraFields["token_id"]; ok {
						if id, err := strconv.ParseInt(strings.TrimSpace(f.Raw()), 10, 64); err == nil {
							ev.TokenID = id
						}
					}
					if n := len(tl.TopLogprobs); n > 0 {
						ev.TopLogprobs = make([]TokenCand, 0, n)
						for _, c := range tl.TopLogprobs {
							// 同上：top_logprobs 的 Token 也是 gjson 子串引用，
							// 必须 Clone，否则 32 个候选各钉住整个 chunk raw。
							cand := TokenCand{
								Token:   strings.Clone(c.Token),
								Logprob: c.Logprob,
							}
							if f, ok := c.JSON.ExtraFields["token_id"]; ok {
								if id, err := strconv.ParseInt(strings.TrimSpace(f.Raw()), 10, 64); err == nil {
									cand.TokenID = id
								}
							}
							ev.TopLogprobs = append(ev.TopLogprobs, cand)
						}
					}
					select {
					case eventChan <- StreamEvent{
						Type:         EventTokenLogprob,
						TokenLogprob: ev,
					}:
					case <-ctx.Done():
						return
					}
				}
			}

			// 处理工具调用 — 跳过全空 delta（BUG 4 fix）
			for _, tc := range choice.Delta.ToolCalls {
				if tc.ID == "" && tc.Function.Name == "" && tc.Function.Arguments == "" {
					continue
				}
				if tc.ID != "" || tc.Function.Name != "" {
					l.WithFields(log.Fields{
						"provider":  "openai",
						"tool_id":   tc.ID,
						"tool_name": tc.Function.Name,
						"index":     tc.Index,
					}).Debug("[LLM] Tool call started")
				}
				hasToolCalls = true
				if tc.Function.Arguments != "" {
					idx := int(tc.Index)
					b := toolCallArgs[idx]
					if b == nil {
						b = &strings.Builder{}
						toolCallArgs[idx] = b
					}
					b.WriteString(tc.Function.Arguments)
				}
				select {
				case eventChan <- StreamEvent{
					Type: EventToolCall,
					ToolCall: &ToolCallDelta{
						Index:     int(tc.Index),
						ID:        tc.ID,
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
					},
				}:
				case <-ctx.Done():
					return
				}
			}

			// 记录 finish_reason 但不立即发送 EventDone（BUG 1 fix）
			// 只在 stream 循环结束后统一发送，防止中间 chunk 的 finish_reason
			// 导致消费方提前终止，丢失后续 content/tool_calls。
			if choice.FinishReason != "" {
				lastFinishReason = FinishReason(choice.FinishReason)
			}
		}

		// 收集 usage（通常在最后一个 chunk），不单独打日志，合并到 Stream completed
		hasUsage := chunk.Usage.TotalTokens > 0 || chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0
		if hasUsage {
			u := TokenUsage{
				PromptTokens:     chunk.Usage.PromptTokens,
				CompletionTokens: chunk.Usage.CompletionTokens,
				TotalTokens:      chunk.Usage.TotalTokens,
			}
			if ptd := chunk.Usage.PromptTokensDetails; ptd.CachedTokens > 0 {
				u.CacheHitTokens = ptd.CachedTokens
			}
			if lastUsage == nil {
				lastUsage = &u
			} else {
				// Streamed usage is CUMULATIVE (monotonic across chunks).
				// Some gateways (sglang/MoL on tool-call streams) emit a
				// trailing usage chunk with completion_tokens=0 — merging
				// per-field MAX keeps the accumulated value instead of
				// letting the trailing zero overwrite it (tool-iteration
				// output tokens were recorded as 0 while input/cached stayed
				// correct, because PromptTokens never zeroed).
				if u.PromptTokens > lastUsage.PromptTokens {
					lastUsage.PromptTokens = u.PromptTokens
				}
				if u.CompletionTokens > lastUsage.CompletionTokens {
					lastUsage.CompletionTokens = u.CompletionTokens
				}
				if u.TotalTokens > lastUsage.TotalTokens {
					lastUsage.TotalTokens = u.TotalTokens
				}
				if u.CacheHitTokens > lastUsage.CacheHitTokens {
					lastUsage.CacheHitTokens = u.CacheHitTokens
				}
			}
		}
	}

	// 检查错误
	if err := stream.Err(); err != nil {
		// Learn max_tokens preference for future requests (mid-stream safety net;
		// HTTP-level 400 is handled by newStreamingWithRetry before reaching here).
		if verdict := isMaxTokensParamError(err); verdict != "" {
			if verdict == "use_new" {
				o.maxTokensUpgrade.Store(model, true)
				l.WithField("model", model).Info("[LLM] Stream: mid-stream max_tokens error, updated preference for future requests")
			} else {
				o.maxTokensUpgrade.Delete(model)
				l.WithField("model", model).Info("[LLM] Stream: mid-stream max_tokens error, updated preference for future requests")
			}
		}
		l.WithFields(log.Fields{
			"provider":    "openai",
			"model":       model,
			"base_url":    o.baseURL,
			"chunk_count": chunkCount,
			"duration":    time.Since(startTime).String(),
		}).Warn("[LLM] Stream error: " + err.Error())
		select {
		case eventChan <- StreamEvent{
			Type:  EventError,
			Error: err.Error(),
		}:
		case <-ctx.Done():
			return
		}
		return
	}

	// Detect stream truncation: the HTTP connection was closed cleanly
	// (stream.Err() == nil) but no finish_reason was ever received.
	// Also treat incomplete/invalid JSON tool call arguments as truncated when
	// finish_reason is missing, so mid-tool-call disconnects trigger retry instead
	// of delivering broken JSON to tool executors.
	hasTruncatedToolCall := false
	if hasToolCalls {
		for _, b := range toolCallArgs {
			if args := strings.TrimSpace(b.String()); args != "" && !json.Valid([]byte(args)) {
				hasTruncatedToolCall = true
				break
			}
		}
	}
	if lastFinishReason == "" && (!hasToolCalls || hasTruncatedToolCall) && chunkCount > 0 {
		l.WithFields(log.Fields{
			"provider":    "openai",
			"model":       model,
			"base_url":    o.baseURL,
			"chunk_count": chunkCount,
			"duration":    time.Since(startTime).String(),
		}).Warn("[LLM] Stream ended without finish_reason — likely truncated by proxy/network")
		select {
		case eventChan <- StreamEvent{
			Type:  EventError,
			Error: "stream ended without finish_reason (possible truncation)",
		}:
		case <-ctx.Done():
			return
		}
		return
	}

	// Empty-stream detection (issue #282). Two shapes arrive here with NOTHING
	// useful delivered: (a) zero chunks — the provider/proxy answered 200
	// text/event-stream and closed the body without a single event; (b) chunks
	// that carried no content, no reasoning and no tool call. Both used to fall
	// through to EventDone, so CollectStreamWithCallback returned (resp, nil)
	// and the caller reported an empty answer as a SUCCESSFUL turn.
	//
	// This is a provider-side failure, so surface it as an error instead:
	// IsRetryableError() defaults to retry (only context.Canceled /
	// input-too-long / unsupported-region are exempt), so the existing
	// RetryLLM chain re-issues the request, and the user only sees a failure
	// once the whole chain is exhausted.
	switch classifyFinishedStream(hasContent, hasToolCalls, hasReasoning, ctx.Err()) {
	case streamEmptyCanceled:
		// A user cancel must NOT be turned into an "empty stream" error: an
		// EventError whose text does not wrap context.Canceled counts as
		// retryable, so it would kick off a retry storm against the user's
		// intent. When the ctx is done, the consumer already returns ctx.Err()
		// (context.Canceled), which IsRetryableError refuses to retry.
		l.WithFields(log.Fields{
			"provider":    "openai",
			"chunk_count": chunkCount,
			"reason":      ctx.Err().Error(),
		}).Debug("[LLM] Stream ended empty after cancellation — not an error")
		return
	case streamEmptyFailed:
		// Keep the wording ops greps for ("near-empty response"), add the body
		// tail: for an empty stream the provider's response body is the ONLY
		// evidence of why (JSON error, HTML gateway page, quota notice).
		tail, tailBytes := o.streamBodyTailSnapshot()
		fields := nearEmptyStreamFields(messages, model, tools, thinkingMode, chunkCount, startTime, firstChunkTime, lastFinishReason, tail, tailBytes)
		l.WithFields(fields).Warn("[LLM] Stream completed with near-empty response")
		select {
		case eventChan <- StreamEvent{
			Type:  EventError,
			Error: emptyStreamMessage(tail),
		}:
		case <-ctx.Done():
			return
		}
		return
	}

	// BUG 2 fix: 先发 Usage，再发 Done。确保消费方在处理 Done 之前拿到 usage。
	if lastUsage != nil {
		select {
		case eventChan <- StreamEvent{
			Type:  EventUsage,
			Usage: lastUsage,
		}:
		case <-ctx.Done():
			return
		}
	}

	if lastFinishReason == "" && hasToolCalls {
		// Stream ended cleanly but no finish_reason — if any accumulated tool call
		// arguments are truncated (invalid JSON), the stream was cut mid-tool-call
		// (proxy/network). The old behavior passed the truncated JSON downstream as a
		// "complete" tool call → "parse args: unexpected end of JSON input" → LLM
		// retried blindly (token burn). EventError triggers RetryLLM which regenerates
		// the whole request.
		//
		// NOTE (rollback 2026-08-31): this json.Valid gate was TOO AGGRESSIVE — it
		// rejected legitimately formatted tool calls (e.g. task_status with array
		// params) and caused infinite retry loops. Reverted to simple finish_reason
		// inference (the original BUG 1 fix behavior before the gate was added).
		// The gate in CollectStreamWithCallbackFrom (stream.go) was also reverted —
		// upstream chunk corruption must be fixed at the gateway, not by rejecting
		// every malformed JSON in the consumer (which can't distinguish corruption
		// from provider-specific formatting).
		lastFinishReason = FinishReasonToolCalls
	}
	select {
	case eventChan <- StreamEvent{
		Type:         EventDone,
		FinishReason: lastFinishReason,
	}:
	case <-ctx.Done():
		return
	}

	fields := log.Fields{
		"provider":       "openai",
		"chunk_count":    chunkCount,
		"total_duration": time.Since(startTime).String(),
		"ttft":           streamTTFTString(startTime, firstChunkTime),
		"finish_reason":  lastFinishReason,
	}
	if lastUsage != nil {
		fields["prompt_tokens"] = lastUsage.PromptTokens
		fields["completion_tokens"] = lastUsage.CompletionTokens
		fields["total_tokens"] = lastUsage.TotalTokens
	}
	// Debug: 当 chunk_count 极低（空响应）时打印详细请求信息
	if chunkCount <= 1 {
		addNearEmptyResponseDebugFields(fields, messages, model, tools, thinkingMode)
		l.WithFields(fields).Warn("[LLM] Stream completed with near-empty response")
	} else {
		l.WithFields(fields).Debug("[LLM] Stream completed")
	}
}

// streamBodyTailLogRuneLimit bounds the `stream_body_tail` log field. tailReader
// keeps up to 8192 raw bytes; a gateway HTML error page must not turn one log
// line into a wall of text.
const streamBodyTailLogRuneLimit = 512

// streamBodyTailSnapshot returns the captured tail of the last SSE response
// body, rendered for logging, plus its raw byte size. The bytes are copied
// under the lock so tailReader (another goroutine) never blocks on the
// sanitizer.
func (o *OpenAILLM) streamBodyTailSnapshot() (tail string, size int) {
	o.streamBodyMu.Lock()
	raw := append([]byte(nil), o.streamBodyTail...)
	o.streamBodyMu.Unlock()
	return sanitizeStreamBodyTail(raw), len(raw)
}

// sanitizeStreamBodyTail makes raw SSE bytes safe for a single log field:
// newlines/control characters become visible escapes (so the body cannot split
// the log line or explode the log volume), invalid UTF-8 is replaced, and the
// result is bounded to the LAST streamBodyTailLogRuneLimit runes — the tail is
// where a provider puts its error payload. Truncation may clip an escape
// sequence at the cut point; that is cosmetic, the bound is not.
func sanitizeStreamBodyTail(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	s := strings.ToValidUTF8(string(raw), "?")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	runes := []rune(b.String())
	if len(runes) > streamBodyTailLogRuneLimit {
		runes = append([]rune("…"), runes[len(runes)-(streamBodyTailLogRuneLimit-1):]...)
	}
	return string(runes)
}

// streamTTFTString renders time-to-first-chunk for logging. A zero
// firstChunkTime means the stream produced NO chunk at all: Sub() then
// overflows int64 and prints "-2562047h47m16.854775808s", which reads like a
// bogus multi-century timeout and has misled incident diagnosis. Emit "n/a"
// instead (still a string, so the field type never changes between log lines).
func streamTTFTString(startTime, firstChunkTime time.Time) string {
	if firstChunkTime.IsZero() {
		return "n/a"
	}
	return firstChunkTime.Sub(startTime).String()
}

// nearEmptyStreamFields builds the diagnostic log fields for a near-empty (or
// zero-chunk) stream. Pure — no logging, no locking — so the field set,
// including the ttft rendering and the bounded body tail, is unit testable
// (llm/openai_empty_stream_test.go).
func nearEmptyStreamFields(messages []ChatMessage, model string, tools []ToolDefinition, thinkingMode string, chunkCount int, startTime, firstChunkTime time.Time, lastFinishReason FinishReason, bodyTail string, bodyBytes int) log.Fields {
	fields := log.Fields{
		"provider":          "openai",
		"chunk_count":       chunkCount,
		"total_duration":    time.Since(startTime).String(),
		"ttft":              streamTTFTString(startTime, firstChunkTime),
		"finish_reason":     lastFinishReason,
		"stream_body_bytes": bodyBytes,
		"stream_body_tail":  bodyTail,
	}
	addNearEmptyResponseDebugFields(fields, messages, model, tools, thinkingMode)
	return fields
}

// emptyStreamMessage is the EventError payload for a stream that delivered no
// content/reasoning/tool call. It carries the captured body tail: when a
// gateway replies 200 text/event-stream with a JSON error ("content filter",
// "quota exceeded"), that body is the only evidence of why the stream was
// empty — without it the log says "empty" and ops cannot tell a silently
// broken provider from a broken proxy.
func emptyStreamMessage(bodyTail string) string {
	const base = "empty stream: provider returned no chunks/content"
	if bodyTail == "" {
		return base
	}
	return base + " (body tail: " + bodyTail + ")"
}

// emptyStreamOutcome 是「流已经结束、但一个有用的载荷都没收到」的三种语义。
type emptyStreamOutcome int

const (
	// streamHasPayload —— 收到过 content / reasoning / tool call：正常成功路径。
	streamHasPayload emptyStreamOutcome = iota
	// streamEmptyCanceled —— 空 + ctx 已结束：用户取消，不是失败，必须静默返回。
	streamEmptyCanceled
	// streamEmptyFailed —— 空 + ctx 仍活着：provider 侧故障，报可重试错误。
	streamEmptyFailed
)

// classifyFinishedStream 决定「循环退出后什么算空流」（issue #282）。
//
// 抽成纯函数是为了让这个判定（尤其是「取消不报错」这条）可以脱离竞态被
// 单元测试钉死：真实运行中，取消与干净 EOF 的先后顺序不可控——ctx cancel
// 会让 watcher 先 close 掉 stream，错误就从既有 stream.Err() 分支冒泡，
// 走不到这里；只有「body 已干净读完 + ctx 恰好已结束」的竞态窗口才落到
// streamEmptyCanceled。两条路径对消费方都是 context.Canceled（不可重试）。
func classifyFinishedStream(hasContent, hasToolCalls, hasReasoning bool, ctxErr error) emptyStreamOutcome {
	if hasContent || hasToolCalls || hasReasoning {
		return streamHasPayload
	}
	if ctxErr != nil {
		return streamEmptyCanceled
	}
	return streamEmptyFailed
}

func truncateStr(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + "..."
}

func isNearEmptyResponse(resp *LLMResponse) bool {
	if resp == nil {
		return true
	}
	return resp.Content == "" && len(resp.ToolCalls) == 0
}

func addNearEmptyResponseDebugFields(fields log.Fields, messages []ChatMessage, model string, tools []ToolDefinition, thinkingMode string) {
	fields["msg_count"] = len(messages)
	fields["tools_count"] = len(tools)
	fields["model"] = model
	fields["thinking_mode"] = thinkingMode
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			fields["last_user_msg_preview"] = truncateStr(messages[i].Content, 100)
			break
		}
	}
}

// ---------------------------------------------------------------------------
// LLM request body dump (loop-incident diagnosis)
// ---------------------------------------------------------------------------

var (
	// loopDumpMu guards loopDumpRing — the last two /chat/completions request
	// bodies (across ALL clients: the loop fires on the shared LLM path, and
	// the looping requests come from the same client anyway).
	loopDumpMu sync.Mutex
	// loopDumpRing holds the last two recorded entries. loopDumpIdx is the
	// next write slot; reading (idx+i)%2 for i=0..1 yields oldest → newest.
	loopDumpRing [2]loopDumpEntry
	loopDumpIdx  int
	// dumpLLMReqsOn: when enabled (web DebugToolbar "Dump LLM Reqs" button),
	// EVERY /chat/completions request body is written to ~/.xbot/llm_dumps/.
	dumpLLMReqsOn atomic.Bool
)

type loopDumpEntry struct {
	sha  string // first 12 hex chars of sha256(body)
	ts   time.Time
	body []byte
}

// llmDumpDir returns ~/.xbot/llm_dumps, creating it on demand.
func llmDumpDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".xbot", "llm_dumps")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// writeLLMDumpFile persists one request body. 0600 — the body carries the
// full conversation context (and may echo credentials back in metadata).
// Returns "" on failure (logged, never fatal — dumping is diagnosis only).
func writeLLMDumpFile(tag, sha string, body []byte) string {
	dir, err := llmDumpDir()
	if err != nil {
		log.WithError(err).Warn("[LLM] dump dir unavailable — request body dump skipped")
		return ""
	}
	name := fmt.Sprintf("%s_%s_%s.json", time.Now().Format("20060102_150405.000"), tag, sha)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		log.WithError(err).WithField("path", path).Warn("[LLM] request body dump write failed")
		return ""
	}
	return path
}

// recordBodyForLoopDump keeps the LAST TWO /chat/completions request bodies in
// a global ring. When the loop breaker fires, the agent calls DumpLoopBodies
// to persist them — diffing the two bodies shows exactly what the model
// received and whether the loop warning made it back into the prompt.
// When the DebugToolbar toggle is on, every body is ALSO written to
// ~/.xbot/llm_dumps/ immediately.
func recordBodyForLoopDump(body []byte, sha string) {
	if dumpLLMReqsOn.Load() {
		writeLLMDumpFile("req", sha, body)
	}
	loopDumpMu.Lock()
	loopDumpRing[loopDumpIdx%2] = loopDumpEntry{sha: sha, ts: time.Now(), body: append([]byte(nil), body...)}
	loopDumpIdx++
	loopDumpMu.Unlock()
}

// DumpLoopBodies persists the two most recent /chat/completions request bodies
// to ~/.xbot/llm_dumps/ and returns the written paths (oldest first; ""
// entries on write failure). Called by the agent when the loop breaker fires:
// the OLDEST is the request that started the loop, the NEWEST is the one that
// tripped the breaker — diffing them shows whether the fake "LOOP DETECTED"
// tool results actually reached the model.
func DumpLoopBodies(reason string) []string {
	loopDumpMu.Lock()
	var entries []loopDumpEntry
	for i := 0; i < 2; i++ {
		e := loopDumpRing[(loopDumpIdx+i)%2] // oldest → newest
		if e.body == nil {
			continue
		}
		entries = append(entries, e)
	}
	loopDumpMu.Unlock()
	paths := make([]string, 0, len(entries))
	for i, e := range entries {
		paths = append(paths, writeLLMDumpFile(fmt.Sprintf("loop%d_%s", i+1, reason), e.sha, e.body))
	}
	return paths
}

// SetDumpLLMReqs toggles dumping EVERY /chat/completions request body to
// ~/.xbot/llm_dumps/ (web DebugToolbar "Dump LLM Reqs" button).
func SetDumpLLMReqs(enabled bool) { dumpLLMReqsOn.Store(enabled) }

// DumpLLMReqsEnabled reports the per-request dump toggle state.
func DumpLLMReqsEnabled() bool { return dumpLLMReqsOn.Load() }

// ---------------------------------------------------------------------------
// Stream body: SSE filter + tail capture for error diagnosis
// ---------------------------------------------------------------------------

// streamCaptureTransport wraps http.RoundTripper to:
//  1. Normalize SSE content-types so the registered sseEventFilterDecoder is
//     selected reliably.
//  2. Capture the tail of the response body for error diagnosis.
type streamCaptureTransport struct {
	base http.RoundTripper
	o    *OpenAILLM
}

func (t *streamCaptureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Attach observability headers (X-Session-Id / X-Request-Id / X-User-Id /
	// X-Turn-Id / X-Trace-Id) from ctx — the agent loop injects them via
	// llm.WithObservability before each LLM call, so provider dashboards can
	// attribute this request to a session/turn for debugging.
	if o, ok := ObservabilityFromContext(req.Context()); ok {
		o.ApplyHeaders(func(name, value string) { req.Header.Set(name, value) })
	}
	// 请求体指纹（chat/completions 流式请求）：sha256 前 12 位 + 字节数。
	// 同时保存最近两个请求体到全局变量（loop 事故诊断——loop 检测触发时由
	// agent 侧调用 llm.DumpLoopBodies 写文件，直接对比两个迭代请求体差异：
	// 模型到底收到了什么、loop 警告是否在请求里）。
	if req.Body != nil && strings.Contains(req.URL.Path, "/chat/completions") {
		bodyBytes, rerr := io.ReadAll(req.Body)
		if rerr == nil {
			req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			sum := sha256.Sum256(bodyBytes)
			sha := hex.EncodeToString(sum[:6])
			log.Ctx(req.Context()).WithFields(log.Fields{
				"body_bytes": len(bodyBytes),
				"body_sha12": sha,
			}).Info("[LLM] HTTP request fingerprint")
			recordBodyForLoopDump(bodyBytes, sha)
		}
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))

	// Some OpenAI-compatible servers (e.g. sglang, vLLM) return text/plain
	// for JSON API responses like /v1/models. The OpenAI Go SDK requires
	// application/json to pick the JSON decoder; without this rewrite,
	// model list fetching silently fails. Only rewrite 2xx responses to
	// /models endpoints — error responses keep their original content-type
	// so error diagnostics (HTML error pages, plain-text rate limit messages)
	// are preserved.
	if resp.StatusCode >= 200 && resp.StatusCode < 300 &&
		resp.Body != nil &&
		strings.Contains(req.URL.Path, "/models") &&
		!strings.Contains(contentType, "application/json") &&
		!strings.Contains(contentType, "text/event-stream") {
		resp.Header.Set("Content-Type", "application/json")
	}

	if resp.Body != nil && strings.Contains(contentType, "text/event-stream") {
		resp.Header.Set("Content-Type", contentType)
		t.o.streamBodyMu.Lock()
		t.o.streamBodyTail = t.o.streamBodyTail[:0]
		t.o.streamBodyMu.Unlock()
		// Chain: raw body → tailReader (capture for error diagnosis)
		// Empty-event filtering is handled at the event level by
		// sseEventFilterDecoder (registered via init()), NOT at the byte
		// level.  Byte-level \n\n removal is fundamentally broken because
		// it cannot distinguish SSE dispatch boundaries from \n\n inside
		// model-generated content (e.g. markdown paragraphs).
		resp.Body = &tailReader{
			inner: resp.Body,
			o:     t.o,
			max:   8192,
		}
	}
	return resp, nil
}

// tailReader wraps an io.ReadCloser and captures the last N bytes read into
// the parent OpenAILLM's streamBodyTail field for error diagnosis.
type tailReader struct {
	inner io.ReadCloser
	o     *OpenAILLM
	max   int
}

func (r *tailReader) Read(p []byte) (int, error) {
	n, err := r.inner.Read(p)
	if n > 0 {
		r.o.streamBodyMu.Lock()
		r.o.streamBodyTail = append(r.o.streamBodyTail, p[:n]...)
		if len(r.o.streamBodyTail) > r.max {
			r.o.streamBodyTail = r.o.streamBodyTail[len(r.o.streamBodyTail)-r.max:]
		}
		r.o.streamBodyMu.Unlock()
	}
	return n, err
}

func (r *tailReader) Close() error { return r.inner.Close() }
