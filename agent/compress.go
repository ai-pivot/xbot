package agent

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"xbot/bus"
	"xbot/channel"
	"xbot/internal/textutil"
	"xbot/llm"
	log "xbot/logger"
	"xbot/protocol"
	"xbot/session"
	"xbot/tools"
)

// CompressResult holds the compaction output.
type CompressResult struct {
	LLMView     []llm.ChatMessage // Full messages for continuing the current Run()
	SessionView []llm.ChatMessage // User/assistant only, persisted to session

	// CompressedTokens is the estimated token count of LLMView after compression.
	// This is the authoritative "how big is the context now" value.
	CompressedTokens int

	// Token usage from compression LLM calls (for tracking in /usage).
	InputTokens  int64
	OutputTokens int64
	CachedTokens int64
	LLMCalls     int
}

// compactionPrompt is the structured contract for LLM-based context compaction.
// V2: PRESERVES mask/offload references (instead of stripping them) so the
// compressed context can recall original data on demand. This is a key
// advantage over Codex and Claude Code — their summaries lose access to
// original tool outputs permanently.
const compactionPrompt = `You are performing a CONTEXT COMPACTION. Create a structured working state
that allows another LLM to continue this task without re-asking any questions.

## CRITICAL: This is a HANDOVER to YOURSELF
After the compaction, YOU are the one who will see ONLY this summary (plus the most recent messages) and must continue the task seamlessly. Write the summary so that FUTURE YOU can pick up the work without re-reading the original history, without re-asking the user anything, and without redoing steps already completed. If a detail matters for continuing, it must be in the summary.

## CRITICAL: Recency Priority

The conversation history below is ordered oldest → newest. Messages near the END
are the most recent work and MUST be preserved in maximum detail. Older messages
that are unrelated to the current topic may be aggressively compressed or omitted
entirely to save space for recent work. NEVER sacrifice recent context for old history.

## Required Sections

### Historical Context (from previous compactions)
If this conversation contains a summary from a previous compaction (marked with
"[Compacted context]"), extract only what remains relevant to the CURRENT topic.
If older context is unrelated to recent work, summarize it in 1-2 sentences or omit it.
Do NOT bloat this section — relevance to the current task is the filter.

### Task Summary
What the user asked for and current overall progress (1-3 sentences).

### User Preferences & Constraints
Explicit user preferences, constraints, and directives that govern how work
should continue — coding standards, tone/language, "never do X", "always
prefer Y", budget limits, review requirements. These MUST survive compaction
or the agent re-violates them.

### Key Decisions
Decisions made during this session and WHY they were made (so they are not
re-litigated). Include rejected approaches and the reasoning. Include critical
data, examples, or references needed to continue (IDs, coordinates, commands,
URLs, error codes).

### Active Files
Files currently being worked on (full paths). Include key function signatures
if relevant.

### Errors & Fixes
Errors encountered and how they were resolved. Preserve error messages verbatim.

### Recent Work (HIGHEST PRIORITY)
What was being worked on most recently — preserve in detail:
- The last few user requests and what was done for each
- Files modified, code changes made, commands run
- Current state of in-progress work
- Any pending items or incomplete steps
This section gets the most space in your output. Omitting recent work is NOT acceptable.

### Next Steps
What should happen next to continue from where we left off.

## Constraints
- Preserve ALL file paths from active operations
- Preserve ALL error messages verbatim
- PRESERVE offload markers (📂 [offload:ol_xxx]) and masked markers (📂 [masked:mk_xxx])
  in their original form — these markers allow recalling the full original data when needed.
  Do NOT strip or remove offload IDs (ol_...) or mask IDs (mk_...) from your output.
  If a marker's summary text is important, include BOTH the marker and its summary.
- Be concise — focus on facts, not narrative
- Allocate the majority of your output budget to "Recent Work" — this is the most important section`

// continuationMessage is injected after compaction to tell the LLM to resume work.
// Phrased in the Codex CLI summary_prefix style (codex-rs/core/templates/compact/
// summary_prefix.md — the battle-tested "another LLM already did part of the work"
// handoff framing): state-of-tools + build-on-existing + avoid-duplicating.
const continuationMessage = `This conversation was compacted from a longer session. The "Recent Work" section above is the most critical context — it reflects what was happening immediately before compaction. Build on the work that has already been done and avoid duplicating it. The most recent messages after this summary are verbatim (not compressed) and offload markers (📂) can recall their original data. Continue from where you left off without re-asking the user any questions.`

// compactionInstructionTmpl is the trailing instruction for the verbatim-history
// compaction request (cache-hit path). The conversation history arrives ABOVE
// as-is — byte-identical to the messages the model just served — so the radix
// cache hits the full history prefix and only this instruction + the output are
// new compute. Same structured contract as compactionPrompt, but phrased as a
// continuation request over the conversation the model can already see (Claude
// Cookbook auto-compaction pattern).
const compactionInstructionTmpl = `You have been working on the task in the conversation history above (oldest first, most recent last). The conversation is about to be compacted: the full history above will be REPLACED by your summary, and work will continue with only your summary plus the most recent messages.

## CRITICAL: This is a HANDOVER to YOURSELF
After the compaction, YOU are the one who will see ONLY this summary (plus the most recent messages) and must continue the task seamlessly. Write the summary so that FUTURE YOU can pick up the work without re-reading the original history, without re-asking the user anything, and without redoing steps already completed. If a detail matters for continuing, it must be in the summary.

## CRITICAL: Recency Priority
Messages near the END of the history are the most recent work and MUST be preserved in maximum detail. Older messages unrelated to the current topic may be aggressively compressed or omitted entirely. NEVER sacrifice recent context for old history.

## Required Sections

### Historical Context (from previous compactions)
If the history contains a summary from a previous compaction (marked with "[Compacted context]"), extract only what remains relevant to the CURRENT topic. Do NOT bloat this section — relevance to the current task is the filter.

### Task Summary
What the user asked for and current overall progress (1-3 sentences).

### User Preferences & Constraints
Explicit user preferences, constraints, and directives that govern how work should continue — coding standards, tone/language, "never do X", "always prefer Y", budget limits, review requirements. These MUST survive compaction or the agent re-violates them.

### Key Decisions
Decisions made during this session and WHY (so they are not re-litigated). Include rejected approaches and the reasoning. Include critical data, examples, or references needed to continue (IDs, coordinates, commands, URLs, error codes).

### Active Files
Files currently being worked on (full paths). Include key function signatures if relevant.

### Errors & Fixes
Errors encountered and how they were resolved. Preserve error messages verbatim.

### Recent Work (HIGHEST PRIORITY)
What was being worked on most recently — preserve in detail:
- The last few user requests and what was done for each
- Files modified, code changes made, commands run
- Current state of in-progress work
- Any pending items or incomplete steps
This section gets the most space in your output. Omitting recent work is NOT acceptable.

### Next Steps
What should happen next to continue from where we left off.

## Constraints
- Preserve ALL file paths from active operations
- Preserve ALL error messages verbatim
- PRESERVE offload markers (📂 [offload:ol_xxx]) and masked markers (📂 [masked:mk_xxx]) in their original form — these markers allow recalling the full original data when needed. Do NOT strip or remove offload IDs (ol_...) or mask IDs (mk_...) from your output. If a marker's summary text is important, include BOTH the marker and its summary.
- Be concise — focus on facts, not narrative
- Allocate the majority of your output budget to "Recent Work" — this is the most important section

## Output Length
Your output MUST be at most %d characters. Be concise — facts over narrative.

Output ONLY the structured working state — no preamble, no explanations.`

// buildCompactionInstruction renders the verbatim-path instruction with the
// output budget (in characters).
func buildCompactionInstruction(targetRunes int) string {
	return fmt.Sprintf(compactionInstructionTmpl, targetRunes)
}

// maxCompactionOutputTokens caps the compaction output budget. The decode is
// the synchronous compression path's floor (~3k tokens observed at 40-80 tok/s
// ≈ 40-75s); the old 30%-of-original formula could theoretically demand 270k
// output tokens on a 900k context. Capping keeps the synchronous wait bounded
// and the behavior predictable.
const maxCompactionOutputTokens = 16000

// extractDialogueFromTail extracts a pure user/assistant view from a tail
// that may contain tool messages. Tool group summaries are folded into
// assistant messages.
func extractDialogueFromTail(tail []llm.ChatMessage) []llm.ChatMessage {
	var result []llm.ChatMessage
	var pendingToolSummary strings.Builder

	for _, msg := range tail {
		switch {
		case msg.Role == "user":
			flushPending(&result, &pendingToolSummary)
			result = append(result, llm.NewUserMessage(msg.Content))

		case msg.Role == "assistant" && len(msg.ToolCalls) > 0:
			if msg.Content != "" {
				// assistant thinking text (non-empty content alongside tool calls)
				pendingToolSummary.WriteString(msg.Content + "\n")
			}
			for _, tc := range msg.ToolCalls {
				summary := summarizeToolCall(tc.Name, tc.Arguments)
				pendingToolSummary.WriteString(summary + "\n")
			}

		case msg.Role == "assistant":
			flushPending(&result, &pendingToolSummary)
			result = append(result, llm.NewAssistantMessage(msg.Content))

		case msg.Role == "tool":
			stripped := stripOffloadMaskPrefix(msg.Content)
			if stripped != "" {
				pendingToolSummary.WriteString("  → " + truncateRunes(stripped, 200) + "\n")
			}
		}
	}
	flushPending(&result, &pendingToolSummary)
	return result
}

// summarizeToolCall converts a raw tool call into a human-readable one-liner.
// e.g. Shell({"command":"gh pr view 396"}) → "Shell: gh pr view 396"
func summarizeToolCall(name, args string) string {
	switch name {
	case "Shell":
		cmd := ExtractJSONString(args, "command")
		if cmd == "" {
			return fmt.Sprintf("- **%s**: ...", name)
		}
		// Strip common prefixes for brevity
		cmd = textutil.TruncateBytesWithSuffix(cmd, 80, "...")
		return fmt.Sprintf("- **%s**: `%s`", name, cmd)
	case "Read":
		path := ExtractJSONString(args, "path")
		if path == "" {
			return fmt.Sprintf("- **%s**: ...", name)
		}
		return fmt.Sprintf("- **%s**: `%s`", name, path)
	case "Grep":
		pattern := ExtractJSONString(args, "pattern")
		if pattern == "" {
			return fmt.Sprintf("- **%s**: ...", name)
		}
		include := ExtractJSONString(args, "include")
		if include != "" {
			return fmt.Sprintf("- **%s**: `%s` in `%s`", name, pattern, include)
		}
		return fmt.Sprintf("- **%s**: `%s`", name, pattern)
	case "Glob":
		pat := ExtractJSONString(args, "pattern")
		if pat == "" {
			return fmt.Sprintf("- **%s**: ...", name)
		}
		return fmt.Sprintf("- **%s**: `%s`", name, pat)
	case "FileReplace", "FileCreate":
		path := ExtractJSONString(args, "path")
		if path == "" {
			return fmt.Sprintf("- **%s**: ...", name)
		}
		return fmt.Sprintf("- **%s**: `%s`", name, path)
	default:
		// Generic: show name + truncated args
		truncated := truncateArgs(args, 60)
		return fmt.Sprintf("- **%s**: %s", name, truncated)
	}
}

// stripOffloadMaskPrefix removes 📂 [offload:...] / 📂 [masked:...] prefix from tool content.
func stripOffloadMaskPrefix(content string) string {
	if strings.HasPrefix(content, "📂 [offload:") || strings.HasPrefix(content, "📂 [masked:") {
		if idx := strings.Index(content, "] "); idx >= 0 {
			return content[idx+2:]
		}
	}
	return content
}

func flushPending(result *[]llm.ChatMessage, builder *strings.Builder) {
	if builder.Len() == 0 {
		return
	}
	*result = append(*result, llm.NewAssistantMessage(builder.String()))
	builder.Reset()
}

func truncateArgs(args string, maxLen int) string {
	runes := []rune(args)
	if len(runes) <= maxLen {
		return args
	}
	return string(runes[:maxLen]) + "..."
}

// handleCompress handles the /compress command: manually trigger context compaction.
func (a *Agent) handleCompress(ctx context.Context, msg bus.InboundMessage, tenantSession *session.TenantSession) (*channel.OutboundMsg, error) {
	a.emitBuiltinProgress(msg.Channel, msg.ChatID, PhaseCompressing)
	// Capture the post-compress token count so the deferred PhaseDone
	// can carry it in the progress event and update the TUI context bar.
	var compressTokenUsage *protocol.TokenUsage
	defer func() {
		a.emitBuiltinProgressDone(msg.Channel, msg.ChatID, compressTokenUsage, true)
	}()

	messages, err := a.buildPrompt(ctx, msg, tenantSession)
	if err != nil {
		return &channel.OutboundMsg{
			Channel: msg.Channel,
			ChatID:  msg.ChatID,
			Content: fmt.Sprintf("构建上下文失败: %v", err),
		}, nil
	}

	if len(messages) == 0 {
		return &channel.OutboundMsg{
			Channel: msg.Channel,
			ChatID:  msg.ChatID,
			Content: "当前没有消息需要压缩。",
		}, nil
	}

	// Real API prompt_tokens from the session's token state (usage) — the
	// compactMessages verbatim budget check consumes it (Never-Estimate-Tokens
	// rule, AGENTS.md). 0 = unknown (e.g. fresh session with no LLM call yet)
	// → the conservative flatten fallback inside compactMessages.
	// CR xbotgh conservative guard: the auto-compression path writes an
	// ESTIMATE into tenant_state (SaveContextTokens ← estimateMessagesTokens,
	// chars×2/3 — CJK underestimates ~33%). A manual /compress right after an
	// auto-compression (no LLM call in between — /compress is a command) reads
	// that stale estimate → verbatimFits falsely passes → input-too-long. Never
	// trust a stored value below the full-message conservative bound: take
	// max(pt, totalRunes) — runes≈tokens is the CJK upper bound (1:1), the
	// safe direction for a budget check (over-estimating → flatten fallback,
	// never a request that exceeds the model limit).
	var realPromptTokens int64
	if memSvc := tenantSession.MemoryService(); memSvc != nil {
		if pt, _, err := memSvc.GetTokenState(ctx, tenantSession.TenantID()); err == nil && pt > 0 {
			realPromptTokens = pt
		}
	}
	var totalRunes int
	for _, m := range messages {
		totalRunes += len([]rune(m.Content))
		for _, tc := range m.ToolCalls {
			totalRunes += len([]rune(tc.Arguments))
		}
	}
	if int64(totalRunes) > realPromptTokens {
		realPromptTokens = int64(totalRunes)
	}

	tokenCount := len(messages) * 200 // rough estimate for display only

	// Always allow manual /compress regardless of threshold — user explicitly requested it.

	userCtx := UserContextFromContext(ctx)
	cmCfg := applyUserContextLimits(a.contextManagerConfig, userCtx.MaxContextTokens, userCtx.MaxOutputTokens)
	cm := a.GetContextManager()
	if cmCfg != nil && (userCtx.MaxContextTokens > 0 || userCtx.MaxOutputTokens > 0) {
		cm = NewContextManager(cmCfg)
	}

	sessionKey := qualifyChatID(msg.Channel, msg.ChatID)
	persistence := NewPersistenceBridge(tenantSession, len(messages))
	compressRes, err := ApplyCompress(ctx, CompressPipelineParams{
		CM:                cm,
		Messages:          messages,
		LLMClient:         userCtx.LLMClient,
		Model:             userCtx.Model,
		UseManual:         true,
		RealPromptTokens:  realPromptTokens,
		Persistence:       persistence,
		OffloadStore:      a.offloadStore,
		OffloadSessionKey: sessionKey,
		OffloadOwnerKey:   sessionKey,
		CacheTools:        a.tools,
		CacheSessionKey:   sessionKey,
		CacheTenantID:     tenantSession.TenantID(),
		CacheChannel:      msg.Channel,
	})
	if err != nil {
		return &channel.OutboundMsg{
			Channel: msg.Channel,
			ChatID:  msg.ChatID,
			Content: fmt.Sprintf("上下文压缩失败: %v", err),
		}, nil
	}
	result := compressRes.CompressOutput

	// Record compress token usage to /usage stats.
	if result.LLMCalls > 0 && a.multiSession != nil {
		if recordErr := a.multiSession.RecordUserTokenUsage(
			msg.SenderID, userCtx.Model,
			int(result.InputTokens), int(result.OutputTokens), int(result.CachedTokens),
			0, result.LLMCalls,
		); recordErr != nil {
			log.Ctx(ctx).WithError(recordErr).Warn("Failed to record compress token usage")
		}
	}

	// Use CompressedTokens for accuracy (same as auto-compress path).
	newTokenCount := compressRes.NewTokenCount
	if newTokenCount <= 0 {
		newTokenCount = int64(len(result.LLMView) * 200)
	}

	// Persist the compressed token count so the next Run() doesn't immediately
	// trigger re-compression. Without this, GetLastContextTokens() returns the
	// pre-compress high value, and maybeCompress triggers again on the next message.
	if saveErr := tenantSession.SaveContextTokens(newTokenCount); saveErr != nil {
		log.Ctx(ctx).WithError(saveErr).Warn("Failed to save context tokens after manual compress")
	}
	// Also update the token_state table (fallback used by GetTokenState when
	// context_tokens is unavailable).
	if memSvc := tenantSession.MemoryService(); memSvc != nil {
		if saveErr := memSvc.SetTokenState(ctx, tenantSession.TenantID(), newTokenCount, 0); saveErr != nil {
			log.Ctx(ctx).WithError(saveErr).Warn("Failed to save token state after manual compress")
		}
	}

	// Set the token usage for the deferred PhaseDone so the CLI context bar updates.
	compressTokenUsage = &protocol.TokenUsage{PromptTokens: newTokenCount}

	return &channel.OutboundMsg{
		Channel: msg.Channel,
		ChatID:  msg.ChatID,
		Content: fmt.Sprintf("上下文压缩完成: %d 条 → %d 条 (LLM %d 条, Session %d 条)", tokenCount/200, newTokenCount/200, len(result.LLMView), len(result.SessionView)),
	}, nil
}

// formatCompactLine formats a single message for the compaction history text.
func formatCompactLine(msg llm.ChatMessage) string {
	role := strings.ToUpper(msg.Role)
	content := msg.Content
	if msg.Role == "assistant" && len(msg.ToolCalls) > 0 {
		var toolNames []string
		for _, tc := range msg.ToolCalls {
			toolNames = append(toolNames, tc.Name)
		}
		content += fmt.Sprintf(" [called tools: %s]", strings.Join(toolNames, ", "))
	}
	runes := []rune(content)
	if len(runes) > 2000 {
		content = string(runes[:2000]) + "..."
	}
	return fmt.Sprintf("[%s] %s\n\n", role, content)
}

// truncateRunes truncates a string to maxLen runes (multi-byte safe).
func truncateRunes(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + "...[truncated]"
}

// findTailCutPoint 从后向前扫描消息列表，找到 tail 的起始位置。
// tail 定义为从最后一个用户消息或纯文本 assistant 消息开始到末尾的所有消息。
// 返回 tailStart（tail 在 messages 中的起始索引）和 originalUserMsg（如果找到用户消息）。
func findTailCutPoint(messages []llm.ChatMessage) (tailStart int, originalUserMsg *llm.ChatMessage) {
	tailStart = len(messages)
	for i := len(messages) - 1; i >= 1; i-- {
		msg := messages[i]
		if msg.Role == "user" {
			tailStart = i
			msgCopy := msg
			originalUserMsg = &msgCopy
			break
		}
		if msg.Role == "assistant" && len(msg.ToolCalls) == 0 {
			tailStart = i
			break
		}
		if i == 1 {
			tailStart = 1
		}
	}
	return
}

// capTailLength 根据 maxContextTokens 限制 tail 长度。
// 同时受消息数（上限 300）与实际 rune/token 预算（maxContextTokens 的 15%）约束，
// 避免 50 条超大 tool 输出把 100K+ token 带进压缩尾部。返回调整后的 tailStart。
func capTailLength(messages []llm.ChatMessage, tailStart int, maxContextTokens int) int {
	const maxTailContextFraction = 0.15
	const maxTailMessagesHard = 300
	const minTailMessagesCap = 50
	const avgTokensPerMsg = 200

	tokenBudget := int(float64(maxContextTokens) * maxTailContextFraction)
	if tokenBudget < 4000 {
		tokenBudget = 4000
	}
	maxTailMessages := tokenBudget / avgTokensPerMsg
	if maxTailMessages < minTailMessagesCap {
		maxTailMessages = minTailMessagesCap
	}
	if maxTailMessages > maxTailMessagesHard {
		maxTailMessages = maxTailMessagesHard
	}

	// Walk backward from the latest message accumulating actual estimated tokens
	// until either the token budget OR message-count cap is reached, always
	// keeping at least the last 2 messages so the latest exchange survives.
	newTailStart := len(messages)
	usedTokens := 0
	for i := len(messages) - 1; i >= tailStart; i-- {
		kept := len(messages) - i
		msgTok := estimateMessageTokens(messages[i])
		if kept > 2 && (kept > maxTailMessages || usedTokens+msgTok > tokenBudget) {
			break
		}
		usedTokens += msgTok
		newTailStart = i
	}
	if newTailStart > tailStart {
		// Pairing boundary alignment (PR #336 review defect 2): if the cap lands
		// BETWEEN an assistant(tool_calls) and its tool results, roll back to
		// keep the paired assistant(tool_calls) with its tool results (bounded to
		// 25% of kept tail length).
		keptCount := len(messages) - newTailStart
		rollbackCap := keptCount / 4
		if rollbackCap < 8 {
			rollbackCap = 8
		}
		rollbackFloor := newTailStart - rollbackCap
		if rollbackFloor < tailStart {
			rollbackFloor = tailStart
		}
		for newTailStart > rollbackFloor && messages[newTailStart].Role == "tool" {
			newTailStart--
		}
		if newTailStart > rollbackFloor && messages[newTailStart].Role == "assistant" && len(messages[newTailStart].ToolCalls) > 0 {
			return newTailStart
		}
		return newTailStart
	}
	return tailStart
}

func estimateMessageTokens(m llm.ChatMessage) int {
	chars := len([]rune(m.Content)) + len([]rune(m.ReasoningContent))
	for _, tc := range m.ToolCalls {
		chars += len([]rune(tc.Name)) + len([]rune(tc.Arguments))
	}
	tok := chars * 2 / 3
	if tok < 16 {
		tok = 16
	}
	return tok
}

// mergeCompressedResult 将压缩结果与 system 消息和 tail 合并为 LLM view 和 session view。
func mergeCompressedResult(compressed string, systemMsgs []llm.ChatMessage, tail []llm.ChatMessage, originalUserMsg *llm.ChatMessage, originalTailStart int, tailStart int) (llmView, sessionView []llm.ChatMessage) {
	summaryMsg := llm.NewUserMessage("[Compacted context]\n\n" + compressed)
	continuationMsg := llm.NewUserMessage(continuationMessage)

	needInjectUserMsg := originalUserMsg != nil && tailStart > originalTailStart

	extraCap := 0
	if needInjectUserMsg {
		extraCap = 1
	}
	llmView = make([]llm.ChatMessage, 0, len(systemMsgs)+2+extraCap+len(tail))
	llmView = append(llmView, systemMsgs...)
	llmView = append(llmView, summaryMsg)
	llmView = append(llmView, continuationMsg)
	if needInjectUserMsg {
		llmView = append(llmView, *originalUserMsg)
	}
	llmView = append(llmView, tail...)

	tailDialogue := extractDialogueFromTail(tail)
	sessionView = make([]llm.ChatMessage, 0, 1+extraCap+len(tailDialogue))
	sessionView = append(sessionView, summaryMsg)
	if needInjectUserMsg {
		sessionView = append(sessionView, *originalUserMsg)
	}
	sessionView = append(sessionView, tailDialogue...)
	return
}

// compactMessages performs a structured compaction of conversation history.
//
// V2 Design — reuses the agent loop (engine.Run) instead of a custom LLM call loop:
//  1. Find a safe cut point (last user message or plain assistant message)
//  2. Cap tail length so only the most recent iterations are kept verbatim
//  3. Separate system messages from the history before the cut point
//  4. Build history text within token budget
//  5. Call engine.Run() with a compression-focused RunConfig (reuses streaming, retry, sanitization)
//  6. Build result: [system] + [compaction summary] + [continuation] + [tail messages]
//
// compressRunConfig 构造上下文压缩（内部一次性摘要 Run）使用的 RunConfig。
//
// 抽成纯函数（C1，2026-10-28 门下省审计）：压缩「不得注入 system_reminder」是
// 一条安全策略，必须能被**直接断言返回值**；靠扫源码字符串既不稳也会假红假绿
// （重命名/格式化/gofmt 对齐都能让它失效）。调用点只保留一次函数调用。
func compressRunConfig(
	client llm.LLM,
	model string,
	compactionMsgs []llm.ChatMessage,
	maxOutputTokens int,
) RunConfig {
	return RunConfig{
		LLMClient: client,
		Model:     model,
		Messages:  compactionMsgs,
		Tools:     tools.NewRegistry(), // empty — no tools for compression
		// Defense-in-depth: verbatim compaction forwards live tool definitions
		// solely for KV/radix prefix cache alignment (with tool_choice="none").
		// If any upstream gateway or model ignores tool_choice="none" and emits
		// a tool_call anyway, refuse execution unconditionally so no host tool
		// can ever run without sandbox or hooks during compaction.
		ToolExecutor: func(_ context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			return tools.NewErrorResult(fmt.Sprintf("tool execution (%s) is disabled during context compaction", tc.Name)), nil
		},
		// ⛔ 一次性上限（RunConfig.MaxIterations 是**内部 Run 专用**字段，主对话永不设）：
		// 压缩是一次摘要调用、且工具注册表为空 —— 模型若幻觉出 tool_calls，引擎会把
		// "unknown tool" 当工具结果回喂并继续下一轮，没有上限就永不返回（压缩把整个
		// turn 拖到 ctx deadline，用户看到"卡在压缩"）。触顶 ⇒ output.Error ⇒ 压缩失败
		// 走既有**非致命**降级（compress_failure_nonfatal_test.go）。
		MaxIterations: 1,
		// Stream MUST be true — the same timeout semantics as normal chat.
		// The non-stream path carries perAttemptCtx's HARD 120s deadline
		// (llm/retry.go); a large compaction summary (e.g. a 52,884-token
		// target for a 176k-token context) takes 9-17 minutes at single-stream
		// decode speeds — every attempt was killed at 120s, all 5 retries
		// failed, and the turn burned 16 minutes per compression cycle before
		// re-triggering (870k-context infinite loop, 2026-08-30). The streaming
		// path has NO total deadline: only the 120s IDLE timeout between SSE
		// chunks, reset on EVERY chunk (CollectStreamWithCallback) — an
		// actively-streaming summary never times out. Clients that don't
		// implement llm.StreamingLLM fall back to Generate automatically
		// (generateResponse).
		Stream:       true,
		ThinkingMode: "",
		AgentID:      "compressor",
		// User-configured per-model output budget (PerModelConfig via
		// ContextManagerConfig) — the target-length cap (outputCap) honors it
		// ("总是优先用用户配置"). NOTE (CR xbotgh): this field does NOT reach the
		// HTTP request's max_tokens — generateResponse has no max-tokens param
		// and the API limit comes from the LLM client's construction-time config
		// (llm client maxTokens ← subscription/per-model max_output). It only
		// drives engine-side display/finish-reason detection. The 16k-or-user
		// output cap above is therefore a PROMPT-level instruction (the
		// instruction's character budget), not a hard API bound — a model that
		// ignores the instruction can decode up to the client's configured
		// max_tokens (default 32_768).
		MaxOutputTokens: maxOutputTokens,
		// 压缩是内部一次性摘要，不是对话轮：不注入 system_reminder。
		// 注入会在请求尾部多出一对 assistant(tool_call)+tool，破坏
		// 「最后一条消息 = 压缩指令（user）」的契约（TestCompactMessages_* 会红）。
		DisableSystemReminder: true,
	}
}

func compactMessages(
	ctx context.Context,
	messages []llm.ChatMessage,
	client llm.LLM,
	model string,
	maxContextTokens int,
	// promptTokens is the REAL API prompt_tokens of the most recent LLM call
	// for this conversation (TokenTracker / usage — the maybeCompress token
	// source threaded down via RunConfig/ApplyCompress). 0 = unknown (e.g. the
	// handleInputTooLong error path carries no usage) → the verbatim cache-hit
	// path is skipped (flatten fallback). NEVER estimate here — see the
	// Never-Estimate-Tokens principle in AGENTS.md.
	promptTokens int64,
	// maxOutputTokens is the USER-CONFIGURED per-model output budget
	// (PerModelConfig max_output_tokens via UserContext → ContextManagerConfig).
	// It takes priority over the built-in 16000 cap: the user's configured
	// budget is authoritative for the compaction request's target length AND the
	// engine's API max_tokens (compressCfg.MaxOutputTokens). 0 = not configured
	// → fall back to maxCompactionOutputTokens for the target cap, and leave
	// the engine at its own default (32_768) for max_tokens.
	maxOutputTokens int,
) (*CompressResult, error) {
	// Step 1: find tail cut point — keep the last user message and everything after it.
	tailStart, originalUserMsg := findTailCutPoint(messages)
	originalTailStart := tailStart

	// Step 2: cap tail length.
	newTailStart := capTailLength(messages, tailStart, maxContextTokens)
	if newTailStart != tailStart {
		log.Ctx(ctx).WithFields(log.Fields{
			"old_tail_start": tailStart,
			"new_tail_start": newTailStart,
			"tail_capped":    (len(messages) - tailStart) - (len(messages) - newTailStart),
		}).Info("Capping tail length for compaction")
		tailStart = newTailStart
	}

	// Step 3: separate system messages from content to compress
	var systemMsgs []llm.ChatMessage
	var toCompress []llm.ChatMessage

	for i, msg := range messages {
		if i >= tailStart {
			break
		}
		if msg.Role == "system" {
			systemMsgs = append(systemMsgs, msg)
		} else {
			toCompress = append(toCompress, msg)
		}
	}

	tail := messages[tailStart:]

	// Validate system message invariant BEFORE making any expensive LLM call.
	if len(systemMsgs) > 1 {
		log.Ctx(ctx).WithField("system_count", len(systemMsgs)).Error("assert: at most one system message in compact input")
		return nil, fmt.Errorf("compact: expected at most one system message, got %d", len(systemMsgs))
	}

	if len(toCompress) == 0 {
		// Nothing to compress — all non-system messages are in tail.
		// Return as-is (the caller's InputTooLong handler will retry if needed).
		llmView := make([]llm.ChatMessage, 0, len(systemMsgs)+len(tail))
		llmView = append(llmView, systemMsgs...)
		llmView = append(llmView, tail...)

		sessionView := extractDialogueFromTail(tail)
		return &CompressResult{
			LLMView:     llmView,
			SessionView: sessionView,
		}, nil
	}

	// Step 4: calculate token-budget-aware target output length (needed by both
	// request paths below).
	// target = min(30% of original tokens, 50% of available budget, hard cap)
	totalChars := 0
	for _, msg := range messages {
		totalChars += len([]rune(msg.Content))
	}
	originalTokens := totalChars / 3

	const compactionOverhead = 1500
	tailEstTokens := len(tail) * 200 // rough estimate
	availableBudget := maxContextTokens - tailEstTokens - compactionOverhead
	if availableBudget < 1000 {
		availableBudget = 1000
	}
	targetTokens := int(float64(originalTokens) * 0.3)
	maxTarget := availableBudget / 2 // leave room for tail + system prompt
	if targetTokens > maxTarget {
		targetTokens = maxTarget
	}
	// Hard cap: the decode is the synchronous compression path's floor — the
	// old 30%-of-original formula could theoretically demand 270k output tokens
	// on a 900k context (~90 min at single-stream decode speeds).
	// The USER-CONFIGURED per-model output budget (maxOutputTokens, from
	// PerModelConfig via UserContext → ContextManagerConfig) always takes
	// priority over the built-in 16000 default ("总是优先用用户配置"): a smaller
	// configured budget (e.g. 8k) caps the summary tighter; a larger one (e.g.
	// 65k) lets the 30% formula breathe (the formula + availableBudget/2 still
	// constrain the target). 0 = not configured → the built-in default.
	outputCap := maxCompactionOutputTokens
	if maxOutputTokens > 0 {
		outputCap = maxOutputTokens
	}
	if targetTokens > outputCap {
		targetTokens = outputCap
	}
	if targetTokens < 500 {
		targetTokens = 500
	}
	targetRunes := int(float64(targetTokens) * 1.5) // tokens → chars (rough)

	// Step 5: build the compaction request.
	//
	// Cache-hit path (default): [original system, ...verbatim to-compress
	// messages, trailing instruction user msg]. The prefix is byte-identical
	// to the conversation the model just served → the radix cache hits the
	// ENTIRE history and only the instruction + the output are new compute
	// (a 900k-token history compresses with ~2k new prefill instead of a full
	// re-prefill — the flatten path's rewritten prompt shares zero prefix with
	// the live conversation). Fidelity is also better: tool messages keep
	// their role + tool_calls structure — formatCompactLine collapses them
	// into text lines and truncates every message to 2000 runes.
	//
	// Never-Estimate-Tokens rule (AGENTS.md): the verbatim budget check uses
	// the REAL API prompt_tokens threaded in by the caller (maybeCompress's
	// token source via RunConfig/ApplyCompress), never chars-based estimates —
	// estimateMessagesTokens underestimates CJK content by 33%+ and would pass
	// requests that actually exceed the model limit (LLM input-too-long
	// bubbles up instead of the flatten fallback).
	//
	// promptTokens covers system + ALL messages (incl. the tail) — an UPPER
	// BOUND of the verbatim request (which drops the tail), so the check is
	// conservative. promptTokens == 0 (no usage data — e.g. the
	// handleInputTooLong error path carries no usage) → flatten fallback:
	// never gamble on a missing measurement.
	instruction := buildCompactionInstruction(targetRunes)
	// instructionReserveTokens: the instruction is OUR OWN constructed text
	// (~1.5k chars, bounded by the fixed template + the %d budget line) — a
	// fixed 4k reserve, not an estimate of the conversation.
	const instructionReserveTokens = 4096
	verbatimFits := promptTokens > 0 &&
		promptTokens+instructionReserveTokens+int64(targetTokens) <= int64(maxContextTokens)

	var compactionMsgs []llm.ChatMessage
	if verbatimFits {
		compactionMsgs = make([]llm.ChatMessage, 0, len(systemMsgs)+len(toCompress)+1)
		compactionMsgs = append(compactionMsgs, systemMsgs...)
		compactionMsgs = append(compactionMsgs, toCompress...)
		compactionMsgs = append(compactionMsgs, llm.NewUserMessage(instruction))
		log.Ctx(ctx).WithFields(log.Fields{
			"path":          "verbatim_cache_hit",
			"prompt_tokens": promptTokens,
			"to_compress":   len(toCompress),
			"tail_messages": len(tail),
			"target_runes":  targetRunes,
		}).Info("Context compaction: verbatim-history request (radix cache hit)")
	} else {
		// Flatten fallback (bounded). Budget = the model limit (a configured
		// REAL constraint) minus the prompt wrapper + output reserves; the
		// per-message fill counts the flattened text's OWN chars against that
		// budget under the WORST-CASE tokenizer density (1 token ≥ 1 char) —
		// conservative direction, never an underestimate (CJK ≈ 1 token/char;
		// ASCII ≈ 0.67 token/char, so ASCII history gets extra headroom).
		// Oldest messages drop from the head until the text fits.
		var historyText strings.Builder
		flattenBudget := int64(maxContextTokens-compactionOverhead) - int64(targetTokens)
		if flattenBudget < 1000 {
			flattenBudget = 1000
		}
		fitCount := 0
		var usedChars int64
		for i := len(toCompress) - 1; i >= 0; i-- {
			// formatCompactLine caps each message content at ~2000 runes; count
			// against the post-truncation length so one huge tool output doesn't
			// prematurely break the loop and discard all earlier history.
			msgChars := int64(len([]rune(toCompress[i].Content)))
			if msgChars > 2100 {
				msgChars = 2100
			}
			if usedChars+msgChars > flattenBudget {
				break
			}
			usedChars += msgChars
			fitCount++
		}
		omittedCount := len(toCompress) - fitCount
		if omittedCount > 0 {
			fmt.Fprintf(&historyText, "[Note: %d older messages omitted from compaction]\n\n", omittedCount)
		}
		fitting := toCompress[omittedCount:]
		recentStart := len(fitting) * 3 / 5
		for i, msg := range fitting {
			if i == recentStart && recentStart > 0 && recentStart < len(fitting) {
				historyText.WriteString("--- RECENT WORK BEGINS (messages below are highest priority) ---\n\n")
			}
			historyText.WriteString(formatCompactLine(msg))
		}

		prompt := compactionPrompt + fmt.Sprintf(`

## Output Length
Your output MUST be at most %d characters. Be concise — facts over narrative.

## Conversation History
`, targetRunes) + historyText.String() + `

Output the structured working state directly.`

		compactionMsgs = []llm.ChatMessage{
			llm.NewSystemMessage("You are a context compaction expert. Create a structured working state for task continuation. Stay under the specified length limit."),
			llm.NewUserMessage(prompt),
		}
		log.Ctx(ctx).WithFields(log.Fields{
			"path":          "flatten_fallback",
			"prompt_tokens": promptTokens,
			"to_compress":   len(toCompress),
			"tail_messages": len(tail),
			"target_runes":  targetRunes,
		}).Info("Context compaction: flatten fallback (no real usage data or verbatim over budget)")
	}

	compressCfg := compressRunConfig(client, model, compactionMsgs, maxOutputTokens)
	runCtx := ctx
	if verbatimFits {
		if ct, ok := compactionCacheToolsFrom(ctx); ok {
			// Preserve the exact tool schema prefix of the live conversation so
			// OpenAI / Anthropic / SGLang / vLLM radix caches hit on compaction,
			// while disabling tool calls natively via tool_choice="none".
			compressCfg.Tools = ct.Tools
			compressCfg.SessionKey = ct.SessionKey
			compressCfg.TenantID = ct.TenantID
			compressCfg.PermUsers = ct.PermUsers
			compressCfg.Channel = ct.Channel
			runCtx = llm.WithToolChoiceNone(ctx)
		}
	}

	log.Ctx(ctx).WithFields(log.Fields{
		"original_tokens":  originalTokens,
		"target_runes":     targetRunes,
		"to_compress":      len(toCompress),
		"tail_messages":    len(tail),
		"available_budget": availableBudget,
		"cache_tools":      verbatimFits && llm.IsToolChoiceNone(runCtx),
	}).Info("Context compaction: calling engine.Run() for LLM compression")

	output := Run(runCtx, compressCfg)
	if output.Error != nil {
		return nil, fmt.Errorf("compaction engine.Run failed: %w", output.Error)
	}

	compressed := llm.StripThinkBlocks(output.Content)
	if compressed == "" {
		return nil, fmt.Errorf("compaction LLM produced no output")
	}

	// Step 7: build compacted message structure
	needInjectUserMsg := originalUserMsg != nil && tailStart > originalTailStart
	if needInjectUserMsg {
		log.Ctx(ctx).WithFields(log.Fields{
			"original_tail": originalTailStart,
			"capped_tail":   tailStart,
			"user_msg_idx":  originalTailStart,
		}).Info("Injecting original user message after tail capping")
	}

	llmView, sessionView := mergeCompressedResult(compressed, systemMsgs, tail, originalUserMsg, originalTailStart, tailStart)

	newTokens := len([]rune(compressed)) * 2 / 3
	log.Ctx(ctx).WithFields(map[string]any{
		"original_tokens":   originalTokens,
		"new_tokens":        newTokens,
		"tail_messages":     len(tail),
		"llm_prompt_tokens": output.LastPromptTokens,
		"llm_output_tokens": output.LastCompletionTokens,
	}).Info("Context compaction completed")

	return &CompressResult{
		LLMView:          llmView,
		SessionView:      sessionView,
		CompressedTokens: newTokens,
		InputTokens:      output.LastPromptTokens,
		OutputTokens:     output.LastCompletionTokens,
		CachedTokens:     output.LastCachedTokens,
		LLMCalls:         1,
	}, nil
}

// offloadIDRe matches offload IDs (ol_xxxxxxxx) in message content markers.
var offloadIDRe = regexp.MustCompile(`offload:(ol_[a-f0-9]+)`)

// maskIDRe matches mask IDs (mk_xxxxxxxx) in message content markers.
var maskIDRe = regexp.MustCompile(`masked:(mk_[a-f0-9]+)`)

// bareOffloadIDRe matches bare offload IDs in tool call JSON arguments.
var bareOffloadIDRe = regexp.MustCompile(`"(ol_[a-f0-9]+)"`)

// bareMaskIDRe matches bare mask IDs in tool call JSON arguments.
var bareMaskIDRe = regexp.MustCompile(`"(mk_[a-f0-9]+)"`)

// extractMaskOffloadIDs scans messages for mask/offload ID references.
// Returns a set of referenced IDs that must NOT be cleaned during compression.
// This is the key mechanism that ensures compressed views can still recall
// original data — unlike Codex and Claude Code which permanently lose access
// to old tool outputs after compaction.
func extractMaskOffloadIDs(messages []llm.ChatMessage) map[string]bool {
	ids := make(map[string]bool)
	for _, msg := range messages {
		// Check for full markers (📂 [offload:ol_xxx]) in content
		for _, m := range offloadIDRe.FindAllStringSubmatch(msg.Content, -1) {
			ids[m[1]] = true
		}
		for _, m := range maskIDRe.FindAllStringSubmatch(msg.Content, -1) {
			ids[m[1]] = true
		}
		// Check for bare IDs in tool call arguments (e.g. {"id":"ol_xxx"})
		for _, tc := range msg.ToolCalls {
			for _, m := range bareOffloadIDRe.FindAllStringSubmatch(tc.Arguments, -1) {
				ids[m[1]] = true
			}
			for _, m := range bareMaskIDRe.FindAllStringSubmatch(tc.Arguments, -1) {
				ids[m[1]] = true
			}
		}
	}
	return ids
}
