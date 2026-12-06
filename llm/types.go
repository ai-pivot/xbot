package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	log "xbot/logger"
)

// Pre-compiled regex patterns for stripping think blocks
var (
	thinkBlockRegex     = regexp.MustCompile(`(?s)<think>.*?</think>`)
	reasoningBlockRegex = regexp.MustCompile(`(?s)<reasoning>.*?</reasoning>`)
	thinkingBlockRegex  = regexp.MustCompile(`(?s)<thinking>.*?</thinking>`)
)

// ChatMessage 业务层定义的消息类型，与具体 LLM 实现解耦
type ChatMessage struct {
	ID               int64  `json:"-"`    // DB auto-increment id (0 for in-memory messages); stable append-only history node used for rewind/trim/dedup; never sent to the LLM
	Role             string `json:"role"` // "system", "user", "assistant", "tool"
	Content          string `json:"content"`
	ReasoningContent string `json:"reasoning_content,omitempty"` // DeepSeek/OpenAI reasoning 模型的思维链内容
	// ReasoningItems 是 Responses API 的 reasoning items（OpenAI 原生思维链条目）。
	// ⚠️ 必须**原样回传**给后续请求（id + encrypted_content + summary/content），
	// 否则 store=false 的多轮工具调用会被 OpenAI 拒绝：
	//   "Item 'fc_...' of type 'function_call' was provided without its required
	//    'reasoning' item: 'rs_...'"
	// 见 llm/openai_responses.go。Chat Completions 路径不使用该字段。
	ReasoningItems []ReasoningItem `json:"reasoning_items,omitempty"`
	ToolCallID     string          `json:"tool_call_id,omitempty"`   // 如果是 tool 消息，记录工具调用 ID
	ToolName       string          `json:"tool_name,omitempty"`      // 如果是 tool 消息，记录工具名称
	ToolArguments  string          `json:"tool_arguments,omitempty"` // 如果是 tool 消息，记录工具调用参数
	ToolCalls      []ToolCall      `json:"tool_calls,omitempty"`     // 如果是 assistant 消息且有工具调用
	// Detail 是工具结果详情（如 diff），不参与 LLM 上下文，仅持久化和前端展示
	Detail string `json:"-"`
	// TokenLogprobs 是本条 assistant 消息**生成时**逐 token 的对数概率快照
	// （2026-12-02 新增，为 GRPO/RL 训练提供 old_logprobs）。
	// 只在 llm.logprobs=true 时填充；默认关闭 → 空切片，序列化时省略，
	// 因此对现有评测/前端零影响。
	TokenLogprobs []TokenLogprob `json:"token_logprobs,omitempty"`
	Timestamp     time.Time      `json:"-"` // 消息时间戳，不参与 LLM 上下文
	// Iteration 是【合成/注入工具对】的**归属迭代号**（引擎在注入时刻写入 ——
	// injectSyntheticToolPair 的 iteration 入参，与 live 渲染、Fix A 落库同一来源）。
	// 它是「注入时刻 → 迭代号」映射的**权威记录**：读取路径直接用它定位，不再用
	// 时间戳猜（同秒并列/回落方向都会错位 —— 2026-10-03 用户报告「实际在迭代 39
	// 却渲染到 40，末迭代不该有 tool」）。0 = 未记录（legacy 行，读取路径对这类行
	// 才保留时间戳锚定）。不参与 LLM 上下文。
	Iteration   int  `json:"-"`
	DisplayOnly bool `json:"-"` // 仅展示消息（如 cron 结果），不参与 LLM 上下文
	// CommandRow = 命令行（`!cmd` / slash）的输入/输出行：与 DisplayOnly 同为"只给 UI"，
	// 但额外标识「无 turn 的独立命令行」—— 转换层据此写出 protocol.HistoryMessage 的
	// Standalone/AnchorTurnID，前端按锚点把它插回原位（见 storage.HistoryRecordCommand）。
	CommandRow bool `json:"-"`
	// Internal 表示"只给模型的内部载体"：**参与 LLM 上下文，但绝不渲染成用户可见消息**。
	// 场景：view_image 的多模态注入（OpenAI tool role 不能带图，故用 user role 承载
	// `![label](/api/files/viewimg/…)` 引用）。这类消息与触发它的用户消息共用同一个
	// turn_id，若不标记就会被渲染层当成"用户消息"，顶掉用户真实输入（用户报告
	// 2026-09-16：上传图片后自己的消息被换成注入文案、图片地址也变了）。
	Internal    bool   `json:"-"` // 模型侧载体：进 LLM 上下文，不渲染（与 DisplayOnly 相反）
	TurnID      uint64 `json:"-"` // Agent turn that produced this message (for dedup)
	Interrupted bool   `json:"-"` // true = this message marks a cancelled/interrupted turn (replaces string content "[interrupted]" checks)

	// ── 群组消息信封（Agent 通信指挥室）──────────────────────────────────
	// 群发 = 遍历成员各发一份：每个成员会话库里的副本都带同一 group_id 与
	// 发送者身份。这些字段只在持久化/可视化层使用，绝不进入 LLM 上下文。
	GroupID    string `json:"-"`
	SenderType string `json:"-"` // agent | user | system
	SenderID   string `json:"-"` // 例如 hubu/main 或 web-1
	SenderName string `json:"-"` // 可读名（data / 用户）
	// RecordData 是结构化展示元数据（群消息信封：kind / correlation_id / to /
	// payload）。沿用 session_messages.record_data 列，普通消息恒为空。
	RecordData string `json:"-"`

	// ── 结构化消息信封（v5，sendmessage-structured 设计）──────────────────
	// 这些字段来自 session_messages 的专用列；只在持久化/可视化层使用，
	// 绝不进入 LLM 上下文。
	Kind           string `json:"-"` // text/ask_user/answer/report/decision/command/event
	CorrelationID  string `json:"-"`
	ReplyTo        string `json:"-"`
	StructuredJSON string `json:"-"` // 完整信封 JSON
	Direction      string `json:"-"` // in | out
	Answered       bool   `json:"-"`
	Cancelled      bool   `json:"-"`

	// CacheHint 提示 LLM 层此消息的缓存特性。
	// "static" — 跨请求不变的静态内容（system prompt 基础模板等）
	// "" (默认) — 动态内容，不标注缓存
	CacheHint string `json:"cache_hint,omitempty"`
}

// ReasoningItem 是 Responses API 的一个 reasoning item。
//
// OpenAI 要求把它（连同其中的 encrypted_content）**逐字段原样**放回 input，
// 因此这里保存的是服务端返回的原始值，不做任何改写：
//   - ID：服务端 item id（`rs_…`）。回传时必须是**原 id**（伪造 id 会被校验拒绝）。
//   - EncryptedContent：`include:["reasoning.encrypted_content"]` 时返回的加密思维链。
//     `store:false`（xbot 是无状态的）下它是跨轮次保留思维链的**唯一**载体。
//   - Summary / Content：可读形态（summary_text / reasoning_text）。部分
//     兼容网关只校验并要求回传 reasoning_text，故一并带上。
type ReasoningItem struct {
	ID               string `json:"id,omitempty"`
	EncryptedContent string `json:"encrypted_content,omitempty"`
	Summary          string `json:"summary,omitempty"`
	Content          string `json:"content,omitempty"`
}

// NewSystemMessage 创建系统消息
func NewSystemMessage(content string) ChatMessage {
	return ChatMessage{Role: "system", Content: content, Timestamp: time.Now()}
}

// SanitizeMessages validates and cleans the message list before sending to LLM.
// It performs these passes:
//
// Pass 1: Strip invalid assistant messages that have empty content AND no tool_calls.
// These occur when DisplayOnly messages (e.g. cancel iteration history) are persisted
// but not filtered before prompt construction. OpenAI/Anthropic reject such messages
// with "Invalid assistant message: content or tool_calls must be set".
// Each stripped message is logged at Warn level to aid source tracing.
//
// Pass 2: Strip tool_calls with invalid/malformed arguments (e.g. partial JSON from
// a cancelled stream). DeepSeek/OpenAI reject tool_calls with broken argument JSON.
//
// Pass 3: Normalize assistant/tool pairing order. OpenAI-compatible APIs require
// tool messages to be consecutive responses to the immediately preceding assistant
// message with matching tool_calls. This also repairs corrupted persisted history
// left by compression/masking/cancellation.
func SanitizeMessages(messages []ChatMessage) []ChatMessage {
	if len(messages) == 0 {
		return messages
	}

	// Pass 1: Strip invalid assistant messages (empty content + no tool_calls)
	// from anywhere in the list. Use a single pass filter.
	n := 0
	for _, msg := range messages {
		if msg.Role == "assistant" && msg.Content == "" && len(msg.ToolCalls) == 0 {
			log.WithFields(log.Fields{
				"display_only": msg.DisplayOnly,
				"detail_len":   len(msg.Detail),
			}).Warn("[SanitizeMessages] Stripping invalid assistant message (content and tool_calls both empty)")
			continue
		}
		messages[n] = msg
		n++
	}
	messages = messages[:n]

	// Pass 2: Fix tool_calls with invalid JSON arguments.
	// - Empty string "" → "{}" (synthetic tool calls with no args; SGLang rejects "" as invalid JSON)
	// - Broken JSON (e.g. {"command":"ls without closing) → {"_truncated":true}
	//   The tool executor checks this marker before execution and returns a precise truncation error to the LLM.
	for i := range messages {
		if messages[i].Role != "assistant" || len(messages[i].ToolCalls) == 0 {
			continue
		}
		for j := range messages[i].ToolCalls {
			args := messages[i].ToolCalls[j].Arguments
			if args == "" {
				log.WithFields(log.Fields{
					"tool_name": messages[i].ToolCalls[j].Name,
					"tool_id":   messages[i].ToolCalls[j].ID,
				}).Warn("[SanitizeMessages] Fixing tool_call with empty arguments, set to {}")
				messages[i].ToolCalls[j].Arguments = "{}"
			} else if !json.Valid([]byte(args)) {
				log.WithFields(log.Fields{
					"tool_name": messages[i].ToolCalls[j].Name,
					"tool_id":   messages[i].ToolCalls[j].ID,
					"args_len":  len(args),
				}).Warn("[SanitizeMessages] Fixing tool_call with invalid JSON arguments (truncated)")
				messages[i].ToolCalls[j].Arguments = `{"_truncated":true}`
			}
		}
	}

	return sanitizeToolPairOrder(messages)
}

func sanitizeToolPairOrder(messages []ChatMessage) []ChatMessage {
	if toolPairOrderIsValid(messages) {
		return messages
	}

	out := make([]ChatMessage, 0, len(messages))
	for i := 0; i < len(messages); i++ {
		msg := messages[i]
		if msg.Role == "tool" {
			log.WithFields(log.Fields{
				"tool_name":    msg.ToolName,
				"tool_call_id": msg.ToolCallID,
				"msg_index":    i,
			}).Warn("[SanitizeMessages] Stripping orphaned tool message (not after matching assistant tool_calls)")
			continue
		}
		if msg.Role != "assistant" || len(msg.ToolCalls) == 0 {
			out = append(out, msg)
			continue
		}

		j := i + 1
		for j < len(messages) && messages[j].Role == "tool" {
			j++
		}

		validTools := make([]ChatMessage, 0, j-i-1)
		for _, toolMsg := range messages[i+1 : j] {
			if toolMsg.ToolCallID == "" || !toolCallIDInCalls(msg.ToolCalls, toolMsg.ToolCallID) || toolIDSeenInMessages(validTools, toolMsg.ToolCallID) {
				log.WithFields(log.Fields{
					"tool_name":    toolMsg.ToolName,
					"tool_call_id": toolMsg.ToolCallID,
					"assistant_i":  i,
				}).Warn("[SanitizeMessages] Stripping tool message without matching preceding tool_call")
				continue
			}
			validTools = append(validTools, toolMsg)
		}

		validCalls := make([]ToolCall, 0, len(msg.ToolCalls))
		for _, tc := range msg.ToolCalls {
			if toolIDSeenInMessages(validTools, tc.ID) && !toolCallIDInCalls(validCalls, tc.ID) {
				validCalls = append(validCalls, tc)
				continue
			}
			log.WithFields(log.Fields{
				"tool_name": tc.Name,
				"tool_id":   tc.ID,
				"msg_index": i,
			}).Warn("[SanitizeMessages] Removing tool_call without following tool response")
		}

		msg.ToolCalls = validCalls
		if len(validCalls) == 0 {
			msg.ToolCalls = nil
			if msg.Content == "" {
				i = j - 1
				continue
			}
		}
		out = append(out, msg)
		out = append(out, validTools...)
		i = j - 1
	}
	return out
}

func toolPairOrderIsValid(messages []ChatMessage) bool {
	for i := 0; i < len(messages); i++ {
		msg := messages[i]
		if msg.Role == "tool" {
			return false
		}
		if msg.Role != "assistant" || len(msg.ToolCalls) == 0 {
			continue
		}

		j := i + 1
		for j < len(messages) && messages[j].Role == "tool" {
			toolMsg := messages[j]
			if toolMsg.ToolCallID == "" || !toolCallIDInCalls(msg.ToolCalls, toolMsg.ToolCallID) || toolIDSeenInRange(messages, i+1, j, toolMsg.ToolCallID) {
				return false
			}
			j++
		}
		if j-i-1 != len(msg.ToolCalls) {
			return false
		}
		for _, tc := range msg.ToolCalls {
			if !toolIDSeenInRange(messages, i+1, j, tc.ID) {
				return false
			}
		}
		i = j - 1
	}
	return true
}

func toolCallIDInCalls(calls []ToolCall, id string) bool {
	for _, tc := range calls {
		if tc.ID == id {
			return true
		}
	}
	return false
}

func toolIDSeenInMessages(messages []ChatMessage, id string) bool {
	for _, msg := range messages {
		if msg.ToolCallID == id {
			return true
		}
	}
	return false
}

func toolIDSeenInRange(messages []ChatMessage, start, end int, id string) bool {
	for i := start; i < end; i++ {
		if messages[i].ToolCallID == id {
			return true
		}
	}
	return false
}

// NewUserMessage 创建用户消息
func NewUserMessage(content string) ChatMessage {
	return ChatMessage{Role: "user", Content: content, Timestamp: time.Now()}
}

// NewAssistantMessage 创建助手消息
func NewAssistantMessage(content string) ChatMessage {
	return ChatMessage{Role: "assistant", Content: content, Timestamp: time.Now()}
}

// NewToolMessage 创建工具消息
func NewToolMessage(toolName, toolCallID, arguments, content string) ChatMessage {
	return ChatMessage{
		Role:          "tool",
		Content:       content,
		ToolName:      toolName,
		ToolCallID:    toolCallID,
		ToolArguments: arguments,
		Timestamp:     time.Now(),
	}
}

// ToolCall 业务层定义的工具调用类型
type ToolCall struct {
	ID        string `json:"id"`        // 工具调用 ID，用于后续返回结果时关联
	Name      string `json:"name"`      // 工具名称
	Arguments string `json:"arguments"` // 工具参数（JSON 字符串）
}

// FinishReason LLM 结束原因
type FinishReason string

const (
	FinishReasonStop                  FinishReason = "stop"                          // 正常结束
	FinishReasonLength                FinishReason = "length"                        // 达到最大长度
	FinishReasonToolCalls             FinishReason = "tool_calls"                    // 工具调用
	FinishReasonContentFilter         FinishReason = "content_filter"                // 内容过滤
	FinishReasonContextWindowExceeded FinishReason = "model_context_window_exceeded" // 上下文超限
)

// TokenUsage token 使用统计
type TokenUsage struct {
	PromptTokens        int64 `json:"prompt_tokens"`         // 输入 token 数
	CompletionTokens    int64 `json:"completion_tokens"`     // 输出 token 数
	TotalTokens         int64 `json:"total_tokens"`          // 总 token 数
	CacheHitTokens      int64 `json:"cache_hit_tokens"`      // 缓存命中的 input tokens（OpenAI: prompt_tokens_details.cached_tokens, Anthropic: cache_read_input_tokens）
	CacheCreationTokens int64 `json:"cache_creation_tokens"` // 缓存创建的 input tokens（Anthropic: cache_creation_input_tokens）
}

func (u TokenUsage) Add(u1 TokenUsage) TokenUsage {
	u.CompletionTokens += u1.CompletionTokens
	u.PromptTokens += u1.PromptTokens
	u.TotalTokens += u1.TotalTokens
	u.CacheHitTokens += u1.CacheHitTokens
	u.CacheCreationTokens += u1.CacheCreationTokens
	return u
}

// LLMResponse 业务层定义的 LLM 响应类型
// StreamStats holds timing statistics for a single LLM streaming response.
type StreamStats struct {
	TTFTMs        int64 `json:"ttft_ms,omitempty"`         // Time to first token (ms) — from request start to first chunk
	TPOTMs        int64 `json:"tpot_ms,omitempty"`         // True TPOT (ms) — (Total - TTFT) / (completion_tokens - 1), excludes network/SSE latency
	SSEIntervalMs int64 `json:"sse_interval_ms,omitempty"` // SSE chunk interval (ms) — (lastChunk - firstChunk) / (chunks - 1), includes network/hub latency
	TokensPerSec  int64 `json:"tokens_per_sec,omitempty"`  // Average generation speed (tokens/sec) — completion_tokens / ((Total - TTFT) / 1000)
	TotalMs       int64 `json:"total_ms,omitempty"`        // Total stream duration (ms) — from request start to done
	Chunks        int64 `json:"chunks,omitempty"`          // Number of chunks received (content + reasoning + tool_call)
}

type LLMResponse struct {
	Content          string `json:"content"`                     // 文本内容
	ReasoningContent string `json:"reasoning_content,omitempty"` // 思维链内容（DeepSeek/OpenAI reasoning 模型）
	// ReasoningItems 是 Responses API 的 reasoning items（含 encrypted_content）。
	// 上层必须把它们挂到 assistant 消息上（ChatMessage.ReasoningItems）以便回传。
	ReasoningItems []ReasoningItem `json:"reasoning_items,omitempty"`
	ToolCalls      []ToolCall      `json:"tool_calls,omitempty"`   // 工具调用列表（可能为空）
	FinishReason   FinishReason    `json:"finish_reason"`          // 结束原因
	Usage          TokenUsage      `json:"usage"`                  // token 使用统计
	StreamStats    *StreamStats    `json:"stream_stats,omitempty"` // 流式时间统计
	// TokenLogprobs 是本次生成**逐 token** 的对数概率（2026-12-02 新增，GRPO/RL 用）。
	// 仅在开启 llm.logprobs 时非空。
	TokenLogprobs []TokenLogprob `json:"token_logprobs,omitempty"`
	// RoutedExperts 是 **Rollout Routing Replay（R3）** 所需的路由快照
	// （2026-12-02 新增）。
	//
	// MoE 模型在 rollout 时每个 token 选择 top-k experts；训练时参数更新会让
	// 同一 token 路由到不同 experts，导致 old_logprob 与当前策略不一致、
	// 重要性比值失真。R3 的做法是把 rollout 期的路由决策记录下来，
	// 训练时 replay 同一组 experts。
	//
	// 格式：SGLang 返回 **base64 编码的 int32 数组**
	// （解码：np.frombuffer(pybase64.b64decode(s), dtype=np.int32)），
	// 形状为 [num_tokens, num_layers, topk]（按层优先展平）。
	// 需要服务端 `--enable-return-routed-experts` 且请求带
	// `return_routed_experts: true`；未开启时为空串。
	RoutedExperts string `json:"routed_experts,omitempty"`
	// PromptTokenIDs 是本次请求 prompt 的真实 token id（引擎直发）。
	PromptTokenIDs []int64 `json:"prompt_token_ids,omitempty"`
}

// TokenCand 是某位置上的候选 token 及其对数概率（
// 对应 OpenAI `top_logprobs` 的单项）。
type TokenCand struct {
	Token string `json:"token"`
	// TokenID 是**引擎直发**的真实 vocab id（SGLang 扩展字段）。
	// 不从 token 文本/bytes 反推：同一显示文本对应多个 id（实测 '½' → 23951 与 124），
	// 反推不双射，会给 RL/GRPO 训练注入错误的 token 序列。
	TokenID int64   `json:"token_id,omitempty"`
	Logprob float64 `json:"logprob"`
}

// TokenLogprob 描述一个**生成** token 的对数概率。
//
// 2026-12-02 为 GRPO/RL 训练新增：策略梯度需要"模型采样时"的 old_logprobs
// 来计算重要性比值，而 xbot 原先完全不采集 logprob（全树零命中）。
//
// 字段口径：
//   - Token：可见 token 文本（可能含前导空格，OpenAI 语义）
//   - Bytes：UTF-8 字节序列；SGLang **不返回 token_id**，用 bytes 可精确重建
//   - Logprob：该 token 的对数概率（自然对数）
//   - TopLogprobs：top-K 候选（用于 KL 估计 / 熵估计）
type TokenLogprob struct {
	Token string `json:"token"`
	// TokenID 是**引擎直发**的真实 vocab id（SGLang 扩展字段 `token_id`）。
	// OpenAI 标准 schema 没有它，但反推不成立（同一文本对应多个 id），
	// 而 RL/GRPO 训练需要精确 token 序列 ⇒ 必须原样保留服务端给的值。
	TokenID     int64       `json:"token_id,omitempty"`
	Bytes       []int64     `json:"bytes,omitempty"`
	Logprob     float64     `json:"logprob"`
	TopLogprobs []TokenCand `json:"top_logprobs,omitempty"`
}

// HasToolCalls 检查是否有工具调用。
// 判断依据：实际收到了 tool_calls 数据（而非依赖 finish_reason）。
// 某些 provider (DeepSeek、智谱) 返回 tool_calls 时 finish_reason 为 "stop" 而非 "tool_calls"，
// 因此不能依赖 finish_reason 来判断。
func (r *LLMResponse) HasToolCalls() bool {
	return len(r.ToolCalls) > 0
}

// StreamEventType 流式事件类型
type StreamEventType string

const (
	EventContent          StreamEventType = "content"           // 文本内容增量
	EventReasoningContent StreamEventType = "reasoning_content" // 思维链内容增量（DeepSeek/OpenAI reasoning 模型）
	// EventReasoningItem：Responses API 的 reasoning item 完成（携带 id/encrypted_content/
	// summary/content。不是增量，一次性给出；上层需原样回传）。
	EventReasoningItem StreamEventType = "reasoning_item"
	// EventPromptTokenIDs 携带 prompt 的**真实 token id**（引擎侧 tokenize 结果）。
	// 2026-12-04：RL/GRPO 训练拼 prompt 必须用它，不能拿 messages 重新 tokenize。
	EventPromptTokenIDs StreamEventType = "prompt_token_ids"
	EventToolCall       StreamEventType = "tool_call" // 工具调用增量
	EventUsage          StreamEventType = "usage"     // Token 统计
	// EventTokenLogprob：单个生成 token 的对数概率（2026-12-02，GRPO/RL 用）。
	// 只在 llm.logprobs=true 时产生；每个 token 一条，按生成顺序到达。
	EventTokenLogprob StreamEventType = "token_logprob"
	// EventRoutedExperts：服务端回传的 expert 路由快照（2026-12-02，R3 用）。
	// 内容为 base64(int32) —— SGLang 在每个 chunk 里可能重复给出累计值，
	// 消费方取**最后一个非空**即可。
	EventRoutedExperts StreamEventType = "routed_experts"
	EventDone          StreamEventType = "done"  // 完成
	EventError         StreamEventType = "error" // 错误
)

// ToolCallDelta 工具调用增量
type ToolCallDelta struct {
	Index     int    `json:"index"`               // 工具调用索引
	ID        string `json:"id,omitempty"`        // 工具调用 ID（首次出现）
	Name      string `json:"name,omitempty"`      // 工具名称（首次出现）
	Arguments string `json:"arguments,omitempty"` // 参数增量
	// ArgumentsComplete marks an authoritative full argument snapshot (Responses
	// *.done events), rather than an append-only delta.
	ArgumentsComplete bool `json:"arguments_complete,omitempty"`
}

// StreamEvent 流式事件
type StreamEvent struct {
	Type             StreamEventType `json:"type"`
	Content          string          `json:"content,omitempty"`           // 文本增量
	ReasoningContent string          `json:"reasoning_content,omitempty"` // 思维链增量（DeepSeek/OpenAI reasoning 模型）
	// ReasoningItem 在 Responses API 的 reasoning item 完成时一次性给出（不是增量）：
	// 携带 id / encrypted_content / summary / content，必须原样回传。
	ReasoningItem *ReasoningItem `json:"reasoning_item,omitempty"`
	ToolCall      *ToolCallDelta `json:"tool_call,omitempty"` // 工具调用增量
	Usage         *TokenUsage    `json:"usage,omitempty"`     // Token 统计
	// TokenLogprob 单个生成 token 的对数概率（EventTokenLogprob 时填充）
	TokenLogprob *TokenLogprob `json:"token_logprob,omitempty"`
	// RoutedExperts 是 expert 路由快照（EventRoutedExperts 时填充，base64 int32）
	RoutedExperts string `json:"routed_experts,omitempty"`
	// PromptTokenIDs 是 prompt 的真实 token id（EventPromptTokenIDs 时填充，引擎直发）
	PromptTokenIDs []int64      `json:"prompt_token_ids,omitempty"`
	FinishReason   FinishReason `json:"finish_reason,omitempty"` // 结束原因
	Error          string       `json:"error,omitempty"`         // 错误信息
}

// ToolParam 工具参数定义
type ToolParam struct {
	Name string `json:"name"`
	// Type is the JSON Schema type of the parameter: a single type string
	// ("string" | "number" | "boolean" | "array" | "object") OR a UNION
	// []string{"string", "array"} which serializes as "type": ["string", "array"]
	// (valid JSON Schema). Union exists because some tools accept either a
	// single value or a list (task_wait/task_status/task_kill task_id):
	// strict providers validate arguments against the schema and reject arrays
	// when the schema declares a bare "string" — description text can not
	// override the type declaration.
	//
	// All existing single-type literals (`Type: "string"`) compile unchanged
	// (untyped string constants assign to any). JSON Schema serialization
	// sites (toOpenAITools / toResponsesTools / toAnthropicTools) assign this
	// field directly into map[string]any{"type": ...} — both forms marshal
	// correctly. Display-only consumers (prompt dry-run tool listing) must use
	// TypeDisplay().
	Type        any             `json:"type"`
	Description string          `json:"description"`
	Required    bool            `json:"required"`
	Items       *ToolParamItems `json:"items,omitempty"` // For array types
}

// TypeDisplay returns the human-readable type for the /prompt dry-run tool
// listing: single types pass through; unions render as "string|array".
func (p ToolParam) TypeDisplay() string {
	switch t := p.Type.(type) {
	case string:
		return t
	case []string:
		return strings.Join(t, "|")
	default:
		return fmt.Sprintf("%v", p.Type)
	}
}

// ToolParamItems 定义数组类型的元素类型（支持完整 JSON Schema 子结构）
type ToolParamItems struct {
	Type                 string          `json:"type"`
	Properties           map[string]any  `json:"properties,omitempty"`
	Required             []string        `json:"required,omitempty"`
	Items                *ToolParamItems `json:"items,omitempty"`
	Description          string          `json:"description,omitempty"`
	AdditionalProperties any             `json:"additionalProperties,omitempty"`
}

// ToolDefinition 工具定义接口（用于 LLM 调用）
type ToolDefinition interface {
	Name() string
	Description() string
	Parameters() []ToolParam
}

// StripThinkBlocks removes thinking/reasoning blocks from content.
// Models like DeepSeek return thinking content in formats like:
// - <think>...</think>
// - <reasoning>...</reasoning>
// This content should not be included in context or shown to users.
func StripThinkBlocks(content string) string {
	if content == "" {
		return ""
	}
	// Remove <think>...</think> blocks
	content = thinkBlockRegex.ReplaceAllString(content, "")
	// Remove <reasoning>...</reasoning> blocks
	content = reasoningBlockRegex.ReplaceAllString(content, "")
	// Remove <thinking>...</thinking> blocks
	content = thinkingBlockRegex.ReplaceAllString(content, "")
	return strings.TrimSpace(content)
}

type toolChoiceNoneKey struct{}

// WithToolChoiceNone instructs LLM providers to include the passed tools in the
// prompt prefix (preserving KV/radix cache alignment) while disallowing tool
// invocations via provider-native tool_choice="none".
func WithToolChoiceNone(ctx context.Context) context.Context {
	return context.WithValue(ctx, toolChoiceNoneKey{}, true)
}

// IsToolChoiceNone reports whether ctx requests tool_choice="none".
func IsToolChoiceNone(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(toolChoiceNoneKey{}).(bool)
	return v
}
