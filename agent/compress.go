package agent

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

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

	// HandoffPath is the verified on-disk convenience copy of the handoff
	// document when a HandoffDir was configured (empty otherwise).
	HandoffPath string

	// CompressedTokens is the estimated token count of LLMView after compression.
	// This is the authoritative "how big is the context now" value.
	CompressedTokens int

	// Token usage from compression LLM calls (for tracking in /usage).
	InputTokens  int64
	OutputTokens int64
	CachedTokens int64
	LLMCalls     int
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
			stripped := stripOffloadPrefix(msg.Content)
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
		truncated := truncateArgs(args, 60)
		return fmt.Sprintf("- **%s**: %s", name, truncated)
	}
}

// stripOffloadPrefix removes the 📂 [offload:...] prefix from tool content.
func stripOffloadPrefix(content string) string {
	if strings.HasPrefix(content, "📂 [offload:") {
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
		HostState:         a.collectManualCompactionHostState(sessionKey, msg.Channel, msg.ChatID, tenantSession.TenantID(), tenantSession.GetCurrentDir()),
	})
	if err != nil {
		return &channel.OutboundMsg{
			Channel: msg.Channel,
			ChatID:  msg.ChatID,
			Content: fmt.Sprintf("上下文压缩失败: %v", err),
		}, nil
	}
	result := compressRes.CompressOutput

	if result.LLMCalls > 0 && a.multiSession != nil {
		if recordErr := a.multiSession.RecordUserTokenUsage(
			msg.SenderID, userCtx.Model,
			int(result.InputTokens), int(result.OutputTokens), int(result.CachedTokens),
			0, result.LLMCalls,
		); recordErr != nil {
			log.Ctx(ctx).WithError(recordErr).Warn("Failed to record compress token usage")
		}
	}

	newTokenCount := compressRes.NewTokenCount
	if newTokenCount <= 0 {
		newTokenCount = int64(len(result.LLMView) * 200)
	}

	if saveErr := tenantSession.SaveContextTokens(newTokenCount); saveErr != nil {
		log.Ctx(ctx).WithError(saveErr).Warn("Failed to save context tokens after manual compress")
	}
	if memSvc := tenantSession.MemoryService(); memSvc != nil {
		if saveErr := memSvc.SetTokenState(ctx, tenantSession.TenantID(), newTokenCount, 0); saveErr != nil {
			log.Ctx(ctx).WithError(saveErr).Warn("Failed to save token state after manual compress")
		}
	}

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

// isSystemInjectedUserMessage reports whether a user-role message is a
// system-injected envelope (<system-reminder>, <dynamic-context>,
// <task-notification>, NotificationEnvelope) rather than a human prompt.
func isSystemInjectedUserMessage(msg llm.ChatMessage) bool {
	if msg.Role != "user" {
		return false
	}
	if _, ok := protocol.ParseNotificationEnvelope(msg.RecordData); ok {
		return true
	}
	trimmed := strings.TrimSpace(msg.Content)
	return strings.HasPrefix(trimmed, "<system-reminder") ||
		strings.HasPrefix(trimmed, "<dynamic-context") ||
		strings.HasPrefix(trimmed, "<task-notification") ||
		strings.HasPrefix(trimmed, "<user-interject")
}

// findTailCutPoint 从后向前扫描消息列表，找到 tail 的起始位置。
// tail 定义为从最后一个真实用户消息或纯文本 assistant 消息开始到末尾的所有消息。
// 跳过系统注入的 user 消息（如 <system-reminder> / <dynamic-context>），防止把它
// 误认为用户的原始提问（originalUserMsg）。
// 返回 tailStart（tail 在 messages 中的起始索引）和 originalUserMsg（如果找到真实用户消息）。
func findTailCutPoint(messages []llm.ChatMessage) (tailStart int, originalUserMsg *llm.ChatMessage) {
	tailStart = len(messages)
	for i := len(messages) - 1; i >= 1; i-- {
		msg := messages[i]
		if msg.Role == "user" && !isSystemInjectedUserMessage(msg) {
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

// selectCompactionTail chooses the verbatim retained tail range using
// token-budgeted retention (`retainRatio = 0.16` of promptBudget) with strict
// tool-call/result pairing alignment:
//   - If the current turn's tail is tiny (e.g., user just typed "继续"), it
//     expands backwards to retain recent active work up to min(retainBudget,
//     35% of total non-system tokens), while keeping at least the oldest
//     history in toCompress.
//   - If the current turn's tail is huge (e.g., 200 tool iterations), it caps
//     the tail via capTailLength and returns originalUserMsg so the user's
//     request is re-injected verbatim.
func selectCompactionTail(messages []llm.ChatMessage, maxContextTokens, maxOutputTokens int) (tailStart int, originalUserMsg *llm.ChatMessage, originalTailStart int) {
	tailStart, originalUserMsg = findTailCutPoint(messages)
	originalTailStart = tailStart

	firstNonSys := 0
	for firstNonSys < len(messages) && messages[firstNonSys].Role == "system" {
		firstNonSys++
	}
	if len(messages)-firstNonSys <= 1 {
		return tailStart, originalUserMsg, originalTailStart
	}

	reservedOut := maxOutputTokens
	if reservedOut <= 0 {
		reservedOut = 32_768
	}
	promptBudget := maxContextTokens - reservedOut
	if promptBudget <= 0 {
		promptBudget = maxContextTokens / 2
	}
	retainBudget := int(float64(promptBudget) * 0.16)
	if retainBudget < 4000 {
		retainBudget = 4000
	}

	totalNonSysTokens := 0
	for i := firstNonSys; i < len(messages); i++ {
		totalNonSysTokens += estimateMessageTokens(messages[i])
	}
	curTailTokens := 0
	for i := tailStart; i < len(messages); i++ {
		curTailTokens += estimateMessageTokens(messages[i])
	}

	// Short-tail expansion: when the user just sent a short follow-up like
	// "继续", retain recent preceding work up to min(retainBudget, 35% of total)
	// so the active working tail is not wiped out.
	expandCeiling := totalNonSysTokens * 35 / 100
	if expandCeiling > retainBudget {
		expandCeiling = retainBudget
	}
	if tailStart > firstNonSys+1 && curTailTokens < expandCeiling {
		cand := tailStart
		used := curTailTokens
		for cand > firstNonSys+1 {
			prev := cand - 1
			prevTok := estimateMessageTokens(messages[prev])
			if used+prevTok > expandCeiling {
				break
			}
			cand = prev
			used += prevTok
		}
		// Never split an assistant(tool_calls) ↔ tool pair at the tail boundary.
		for cand > firstNonSys+1 && messages[cand].Role == "tool" {
			cand--
		}
		// If we landed on a tool message at firstNonSys+1 whose assistant is at
		// firstNonSys, roll forward past the orphaned tool group instead of
		// swallowing the entire conversation.
		if messages[cand].Role == "tool" {
			for cand < tailStart && messages[cand].Role == "tool" {
				cand++
			}
		}
		if cand < tailStart && cand > firstNonSys {
			tailStart = cand
		}
	}

	// Long-tail capping (also aligns tool-pair boundaries).
	capped := capTailLength(messages, tailStart, maxContextTokens)
	if capped != tailStart {
		tailStart = capped
	}
	return tailStart, originalUserMsg, originalTailStart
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
func mergeCompressedResult(
	compressed string,
	systemMsgs []llm.ChatMessage,
	tail []llm.ChatMessage,
	originalUserMsg *llm.ChatMessage,
	originalTailStart int,
	tailStart int,
	condensedCount int,
	handoffPath string,
) (llmView, sessionView []llm.ChatMessage) {
	summaryMsg := llm.NewUserMessage("[Compacted context]\n\n" + compressed)
	summaryMsg.Internal = true
	summaryMsg.RecordData = protocol.EncodeNotificationEnvelope(BuildCompactionNotification("summary"))
	continuationMsg := llm.NewUserMessage(buildHandoffContinuationMessage(condensedCount, handoffPath))
	continuationMsg.Internal = true
	continuationMsg.RecordData = protocol.EncodeNotificationEnvelope(BuildCompactionNotification("continuation"))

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
	// Keep both summaryMsg and continuationMsg in sessionView so DB/RL exports
	// and post-restart replays stay strictly on-policy with llmView. Both carry
	// hidden compaction envelopes so frontends continue rendering CompactionDivider.
	sessionView = make([]llm.ChatMessage, 0, 2+extraCap+len(tailDialogue))
	sessionView = append(sessionView, summaryMsg)
	sessionView = append(sessionView, continuationMsg)
	if needInjectUserMsg {
		sessionView = append(sessionView, *originalUserMsg)
	}
	sessionView = append(sessionView, tailDialogue...)
	return
}

// compressRunConfig 构造上下文压缩（内部一次性摘要 Run）使用的 RunConfig。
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
		ToolExecutor: func(_ context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			return tools.NewErrorResult(fmt.Sprintf("tool execution (%s) is disabled during context compaction", tc.Name)), nil
		},
		MaxIterations:         1,
		Stream:                true,
		ThinkingMode:          "",
		AgentID:               "compressor",
		MaxOutputTokens:       maxOutputTokens,
		DisableSystemReminder: true,
	}
}

func buildCompactionRequest(
	verbatimFits bool,
	systemMsgs []llm.ChatMessage,
	toCompress []llm.ChatMessage,
	maxContextTokens int,
	targetTokens int,
	targetRunes int,
	hostPromptBlock string,
) []llm.ChatMessage {
	const compactionOverhead = 1500
	if verbatimFits {
		instruction := buildHandoffVerbatimInstruction(targetRunes, hostPromptBlock)
		compactionMsgs := make([]llm.ChatMessage, 0, len(systemMsgs)+len(toCompress)+1)
		compactionMsgs = append(compactionMsgs, systemMsgs...)
		compactionMsgs = append(compactionMsgs, toCompress...)
		compactionMsgs = append(compactionMsgs, llm.NewUserMessage(instruction))
		return compactionMsgs
	}

	var historyText strings.Builder
	flattenBudget := int64(maxContextTokens-compactionOverhead) - int64(targetTokens)
	if flattenBudget < 1000 {
		flattenBudget = 1000
	}
	fitCount := 0
	var usedChars int64
	for i := len(toCompress) - 1; i >= 0; i-- {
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

	prompt := buildHandoffFlattenPrompt(targetRunes, hostPromptBlock, historyText.String())
	return []llm.ChatMessage{
		llm.NewSystemMessage("You are a context compaction engine for an AI coding assistant. Produce a complete, structured # Session Handoff document under the specified length limit."),
		llm.NewUserMessage(prompt),
	}
}

func compactMessages(
	ctx context.Context,
	messages []llm.ChatMessage,
	client llm.LLM,
	model string,
	maxContextTokens int,
	promptTokens int64,
	maxOutputTokens int,
) (*CompressResult, error) {
	// Step 1-2: token-budgeted tool-pair-safe tail selection.
	tailStart, originalUserMsg, originalTailStart := selectCompactionTail(messages, maxContextTokens, maxOutputTokens)
	if tailStart != originalTailStart {
		log.Ctx(ctx).WithFields(log.Fields{
			"original_tail_start":  originalTailStart,
			"effective_tail_start": tailStart,
			"delta_messages":       originalTailStart - tailStart,
		}).Info("Adjusted compaction tail boundary")
	}

	// Step 3: separate system messages from content to compress.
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

	if len(systemMsgs) > 1 {
		log.Ctx(ctx).WithField("system_count", len(systemMsgs)).Error("assert: at most one system message in compact input")
		return nil, fmt.Errorf("compact: expected at most one system message, got %d", len(systemMsgs))
	}

	if len(toCompress) == 0 {
		llmView := make([]llm.ChatMessage, 0, len(systemMsgs)+len(tail))
		llmView = append(llmView, systemMsgs...)
		llmView = append(llmView, tail...)
		sessionView := extractDialogueFromTail(tail)
		return &CompressResult{
			LLMView:     llmView,
			SessionView: sessionView,
		}, nil
	}

	// Step 4: calculate token-budget-aware target output length.
	totalChars := 0
	for _, msg := range messages {
		totalChars += len([]rune(msg.Content))
	}
	originalTokens := totalChars / 3

	const compactionOverhead = 1500
	tailEstTokens := 0
	for _, m := range tail {
		tailEstTokens += estimateMessageTokens(m)
	}
	availableBudget := maxContextTokens - tailEstTokens - compactionOverhead
	if availableBudget < 1000 {
		availableBudget = 1000
	}
	targetTokens := int(float64(originalTokens) * 0.3)
	maxTarget := availableBudget / 2
	if targetTokens > maxTarget {
		targetTokens = maxTarget
	}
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
	targetRunes := int(float64(targetTokens) * 1.5)

	// Step 5: choose verbatim cache-hit path vs flatten fallback using REAL API prompt_tokens.
	const instructionReserveTokens = 4096
	verbatimFits := promptTokens > 0 &&
		promptTokens+instructionReserveTokens+int64(targetTokens) <= int64(maxContextTokens)

	hostState := compactionHostStateFrom(ctx)
	hostPromptBlock := hostState.renderPromptBlock()

	compactionMsgs := buildCompactionRequest(
		verbatimFits, systemMsgs, toCompress, maxContextTokens, targetTokens, targetRunes, hostPromptBlock,
	)

	if verbatimFits {
		log.Ctx(ctx).WithFields(log.Fields{
			"path":          "verbatim_cache_hit",
			"prompt_tokens": promptTokens,
			"to_compress":   len(toCompress),
			"tail_messages": len(tail),
			"target_runes":  targetRunes,
		}).Info("Context compaction v3: verbatim-history file-handoff request (radix cache hit)")
	} else {
		log.Ctx(ctx).WithFields(log.Fields{
			"path":          "flatten_fallback",
			"prompt_tokens": promptTokens,
			"to_compress":   len(toCompress),
			"tail_messages": len(tail),
			"target_runes":  targetRunes,
		}).Info("Context compaction v3: flatten fallback (no real usage data or verbatim over budget)")
	}

	runOneAttempt := func(reqMsgs []llm.ChatMessage) (*RunOutput, string, error) {
		compressCfg := compressRunConfig(client, model, reqMsgs, maxOutputTokens)
		runCtx := ctx
		if verbatimFits {
			if ct, ok := compactionCacheToolsFrom(ctx); ok {
				compressCfg.Tools = ct.Tools
				compressCfg.SessionKey = ct.SessionKey
				compressCfg.TenantID = ct.TenantID
				compressCfg.PermUsers = ct.PermUsers
				compressCfg.Channel = ct.Channel
				runCtx = llm.WithToolChoiceNone(ctx)
			}
		}
		out := Run(runCtx, compressCfg)
		if out.Error != nil {
			return out, "", fmt.Errorf("compaction engine.Run failed: %w", out.Error)
		}
		text := llm.StripThinkBlocks(out.Content)
		return out, text, nil
	}

	var (
		totalInTokens     int64
		totalOutTokens    int64
		totalCachedTokens int64
		llmCalls          int
	)

	// Step 6: execute compaction with fail-closed structure/truncation validation
	// and at most 1 automatic repair retry.
	output, compressed, err := runOneAttempt(compactionMsgs)
	if err != nil {
		return nil, err
	}
	llmCalls++
	totalInTokens += output.LastPromptTokens
	totalOutTokens += output.LastCompletionTokens
	totalCachedTokens += output.LastCachedTokens

	if valErr := validateHandoffSummary(compressed, output.LastFinishReason); valErr != nil {
		log.Ctx(ctx).WithError(valErr).Warn("Compaction v3 fail-closed validation failed on attempt 1; retrying once with stricter instruction")
		retryRunes := targetRunes * 70 / 100
		if retryRunes < 1200 {
			retryRunes = 1200
		}
		retryMsgs := make([]llm.ChatMessage, len(compactionMsgs))
		copy(retryMsgs, compactionMsgs)
		lastIdx := len(retryMsgs) - 1
		retryMsgs[lastIdx] = llm.NewUserMessage(
			retryMsgs[lastIdx].Content + "\n\n" + buildHandoffRetryInstruction(valErr.Error(), retryRunes),
		)

		output2, compressed2, err2 := runOneAttempt(retryMsgs)
		if err2 != nil {
			return nil, err2
		}
		llmCalls++
		totalInTokens += output2.LastPromptTokens
		totalOutTokens += output2.LastCompletionTokens
		totalCachedTokens += output2.LastCachedTokens

		if valErr2 := validateHandoffSummary(compressed2, output2.LastFinishReason); valErr2 != nil {
			return nil, fmt.Errorf("compaction fail-closed rejection after retry: %w", valErr2)
		}
		compressed = compressed2
	}

	// Step 7: redact secrets, append deterministic host-verified state + Top-K
	// offload handles, and optionally persist verified 0600 handoff file.
	redacted := redactHandoffSecrets(compressed)
	hostAppendix := hostState.renderDeterministicAppendix(toCompress)
	createdAt := time.Now().UTC().Format(time.RFC3339)
	sessionID := ""
	if hostState != nil {
		sessionID = hostState.SessionID
	}

	var handoffPath string
	var finalDoc string
	if hostState != nil && strings.TrimSpace(hostState.HandoffDir) != "" {
		writtenPath, writtenBody, writeErr := writeVerifiedHandoffFile(
			hostState.HandoffDir,
			sessionID,
			createdAt,
			func(path string) string {
				return composeHandoffDocument(redacted, path, sessionID, createdAt, hostAppendix)
			},
		)
		if writeErr != nil {
			log.Ctx(ctx).WithError(writeErr).Warn("Compaction v3: failed to write convenience handoff file; continuing with self-contained embedded checkpoint")
			finalDoc = composeHandoffDocument(redacted, "", sessionID, createdAt, hostAppendix)
		} else {
			handoffPath = writtenPath
			finalDoc = writtenBody
		}
	} else {
		finalDoc = composeHandoffDocument(redacted, "", sessionID, createdAt, hostAppendix)
	}

	// Step 8: merge compacted handoff + verify-before-trust continuation + verbatim tail.
	if originalUserMsg != nil && tailStart > originalTailStart {
		log.Ctx(ctx).WithFields(log.Fields{
			"original_tail": originalTailStart,
			"capped_tail":   tailStart,
			"user_msg_idx":  originalTailStart,
		}).Info("Injecting original user message after tail capping")
	}

	llmView, sessionView := mergeCompressedResult(
		finalDoc, systemMsgs, tail, originalUserMsg, originalTailStart, tailStart, len(toCompress), handoffPath,
	)

	newTokens := len([]rune(finalDoc)) * 2 / 3
	log.Ctx(ctx).WithFields(map[string]any{
		"original_tokens":   originalTokens,
		"new_tokens":        newTokens,
		"tail_messages":     len(tail),
		"handoff_path":      handoffPath,
		"llm_calls":         llmCalls,
		"llm_prompt_tokens": totalInTokens,
		"llm_output_tokens": totalOutTokens,
	}).Info("Context compaction v3 completed")

	return &CompressResult{
		LLMView:          llmView,
		SessionView:      sessionView,
		HandoffPath:      handoffPath,
		CompressedTokens: newTokens,
		InputTokens:      totalInTokens,
		OutputTokens:     totalOutTokens,
		CachedTokens:     totalCachedTokens,
		LLMCalls:         llmCalls,
	}, nil
}

// offloadIDRe matches offload IDs (ol_xxxxxxxx) in message content markers.
var offloadIDRe = regexp.MustCompile(`offload:(ol_[a-f0-9]+)`)

// bareOffloadIDRe matches bare offload IDs in tool call JSON arguments.
var bareOffloadIDRe = regexp.MustCompile(`"(ol_[a-f0-9]+)"`)

// extractOffloadIDs scans messages for offload ID references so that
// CleanUnreferencedEntries preserves every offload entry referenced by either
// the handoff document (including its deterministic appendix) or the retained tail.
func extractOffloadIDs(messages []llm.ChatMessage) map[string]bool {
	ids := make(map[string]bool)
	for _, msg := range messages {
		for _, m := range offloadIDRe.FindAllStringSubmatch(msg.Content, -1) {
			ids[m[1]] = true
		}
		for _, tc := range msg.ToolCalls {
			for _, m := range bareOffloadIDRe.FindAllStringSubmatch(tc.Arguments, -1) {
				ids[m[1]] = true
			}
		}
	}
	return ids
}
