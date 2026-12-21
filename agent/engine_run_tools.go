package agent

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"xbot/clipanic"
	"xbot/internal/textutil"
	"xbot/llm"
	log "xbot/logger"
	"xbot/protocol"
	"xbot/storage/common"

	"xbot/tools"
)

// toolExecBatch holds state shared across executing a batch of tool calls.
type toolExecBatch struct {
	results          []toolExecResult
	progressStartIdx int
}

// initToolProgress sets up progress placeholders and structured progress for all
// tool calls in the LLM response.
func (s *runState) initToolProgress(response *llm.LLMResponse, iteration int) *toolExecBatch {
	// progressLines and structuredProgress share progressMu: background
	// SubAgent callbacks (locked writes) outlive their spawning iteration and
	// race against this reset on the main run goroutine, and this batch's own
	// concurrent tool goroutines notifyProgress-clone the same state.
	s.progressMu.Lock()
	progressStartIdx := len(s.progressLines)
	for _, tc := range response.ToolCalls {
		s.toolsUsed = append(s.toolsUsed, tc.Name)
		s.localToolCalls++
		toolLabel := formatToolProgress(tc.Name, tc.Arguments)
		if s.autoNotify {
			s.progressLines = append(s.progressLines, fmt.Sprintf("> ⏳ %s ...", toolLabel))
		}
	}
	batch := &toolExecBatch{
		results:          make([]toolExecResult, len(response.ToolCalls)),
		progressStartIdx: progressStartIdx,
	}
	if s.structuredProgress != nil {
		s.structuredProgress.Phase = PhaseToolExec
		s.structuredProgress.ActiveTools = make([]ToolProgress, len(response.ToolCalls))
		// NOTE: do NOT clear CompletedTools here — they represent tools that finished
		// earlier in this iteration (e.g. first batch of WebSearch done, second batch started).
		// Clearing them causes completed tools to flicker/disappear in the CLI progress panel.
		for j, tc := range response.ToolCalls {
			// Stable identity (P2/P3′): the id assigned while the arguments were
			// still generating is reused here, so the pill keeps ONE identity
			// across generating → pending → running → done. Only when nothing was
			// published during generation (non-streaming call) do we fall back to
			// the provider's id.
			callID := tc.ID
			if s.toolCallID != nil {
				if id := s.toolCallID(iteration, j, tc.ID); id != "" {
					callID = id
					if tc.ID != "" && id != tc.ID {
						// Promote-to-background looks the running shell up by the
						// call_id the UI shows. The shell registry is keyed by the
						// provider id, so register the alias — otherwise promotion
						// of a tool that started without a provider id would miss.
						tools.RegisterCallAlias(id, tc.ID)
					}
				}
			}
			s.structuredProgress.ActiveTools[j] = ToolProgress{
				Name:      tc.Name,
				Label:     formatToolProgress(tc.Name, tc.Arguments),
				Status:    ToolPending,
				Iteration: iteration,
				Args:      tc.Arguments,
				// CallID: stable server-assigned identity — the web promote-to-
				// background RPC targets the exact running tool card by
				// (session, call_id), and clients key tool rows by it.
				CallID:         callID,
				ProviderCallID: tc.ID,
			}
		}
	}
	s.progressMu.Unlock()
	if s.autoNotify {
		s.notifyProgress("")
	}
	return batch
}

// execOneTool executes a single tool call and records the result in the batch.
func (s *runState) execOneTool(ctx context.Context, entry toolCallEntry, batch *toolExecBatch) {
	tc := entry.tc
	argPreview := tc.Arguments
	if r := []rune(argPreview); len(r) > 200 {
		argPreview = string(r[:200]) + "..."
	}
	log.Ctx(ctx).WithFields(log.Fields{
		"tool":      tc.Name,
		"id":        tc.ID,
		"iteration": entry.iteration,
		"call_idx":  entry.index,
	}).Debugf("Tool call: %s(%s)", tc.Name, argPreview)

	// Context setup
	var execCtx context.Context
	var cancel context.CancelFunc
	if tc.Name == "SubAgent" {
		execCtx, cancel = ctx, func() {}
		if s.autoNotify {
			pi := batch.progressStartIdx + entry.index
			if pi < len(s.progressLines) {
				execCtx = WithSubAgentProgress(execCtx, func(detail SubAgentProgressDetail) {
					s.progressMu.Lock()
					// Run has ENDED: drop the callback entirely. After Run returns,
					// structuredProgress.Iteration is frozen at its final value —
					// for subagents spawned by the LAST iteration the
					// stale-iteration check below is false forever, and this
					// callback would keep broadcasting into the main session's
					// progress stream ("进度泄漏到最新 iter" 的盲区).
					if s.runDone.Load() {
						s.progressMu.Unlock()
						return
					}
					// Stamp the spawning iteration so every consumer (progress
					// events, iteration snapshots) can attribute this subagent's
					// progress to the iteration that spawned it — background
					// subagents outlive their spawning iteration and must NOT
					// drift onto newer iterations.
					newNode := extractSubAgentNodesFromDetail(detail)
					stampSubAgentIteration(newNode, entry.iteration)
					// Background subagents keep firing this callback long after
					// the spawning iteration finished (their runCtx derives from
					// the agent lifecycle, not the tool call). By then
					// structuredProgress belongs to a NEWER iteration: merging
					// here would (a) attach the subagent tree to the newest
					// iteration's events ("进度污染最新迭代") and (b) emit a
					// spurious event whose empty ActiveTools overwrites the
					// frontend's tool state (老迭代/工具显示被打乱). When the
					// run has moved past the spawning iteration, drop the
					// callback entirely — the subagent's state stays attributed
					// to its original iteration via the snapshot recorded at
					// that iteration's boundary (snapshotCompletedIteration).
					if s.structuredProgress != nil && s.structuredProgress.Iteration != entry.iteration {
						s.progressMu.Unlock()
						return
					}
					s.progressLines[pi] = formatSubAgentProgress(detail)
					// Merge structured SubAgent node — don't replace.
					// Multiple SubAgents may be running concurrently; each
					// callback only has one node but we must preserve others.
					s.subAgentNodes = mergeSubAgentNodeList(s.subAgentNodes, newNode)
					s.progressMu.Unlock()
					s.notifyProgress("")
				})
			}
		}
	} else {
		execCtx, cancel = ctx, func() {}
	}

	start := time.Now()
	// ActiveTools slot write must hold progressMu: this runs on concurrent
	// tool goroutines (dispatchReadWriteSplit) while sibling goroutines'
	// notifyProgress clones structuredProgress under the same lock.
	s.progressMu.Lock()
	if s.structuredProgress != nil && entry.index < len(s.structuredProgress.ActiveTools) {
		s.structuredProgress.ActiveTools[entry.index].Status = ToolRunning
	}
	s.progressMu.Unlock()
	// Notify CLI immediately so the running animation is visible
	// before the tool blocks on execution.
	if s.autoNotify {
		s.notifyProgress("")
	}
	execCtx = tools.WithContextEditHandler(execCtx, s.cfg.ContextEditor)
	execCtx = tools.WithToolOutputCallback(execCtx, func(tail string) {
		s.progressMu.Lock()
		updated := false
		if s.structuredProgress != nil &&
			entry.index < len(s.structuredProgress.ActiveTools) &&
			s.structuredProgress.ActiveTools[entry.index].Status == ToolRunning {
			if s.structuredProgress.ActiveTools[entry.index].Detail != tail {
				s.structuredProgress.ActiveTools[entry.index].Detail = tail
				updated = true
			}
		}
		s.progressMu.Unlock()
		if updated && s.autoNotify {
			s.notifyProgress("")
		}
	})
	result, execErr := s.toolExecutor(execCtx, tc)
	elapsed := time.Since(start)
	cancel()

	batch.results[entry.index] = toolExecResult{err: execErr, result: result, elapsed: elapsed}
	s.updateToolResultProgress(ctx, entry, batch, result, execErr, elapsed)
	s.updateToolResultLine(ctx, entry, batch, tc, result, execErr, elapsed)
	// Notify immediately so the TUI sees the done/error status BEFORE
	// snapshotCompletedIteration clears ActiveTools and prepareForIteration
	// starts the next iteration. Without this, for fast tools (e.g. config,
	// Read), the done status is set but not pushed until the dispatcher's
	// notifyProgress — which fires synchronously right before snapshot and
	// next-iteration-thinking. The progressSlot drain goroutine doesn't get
	// a chance to run between them, so only the final "thinking, everything
	// cleared" event survives → tool goes from yellow(running) straight to
	// snapshot, never showing green(done).
	if s.autoNotify {
		s.notifyProgress("")
	}
}

// updateToolResultProgress updates the structured progress entry for a completed tool.
// The whole body holds progressMu: it runs on concurrent tool goroutines
// (dispatchReadWriteSplit) writing the same structuredProgress.ActiveTools
// slice that sibling goroutines' notifyProgress clones under the same lock,
// and its entry-bounds read races with the clone too. The interspersed
// registry/plugin lookups are map reads (microseconds) — kept inside for
// atomicity of the slot update.
func (s *runState) updateToolResultProgress(ctx context.Context, entry toolCallEntry, batch *toolExecBatch, result *tools.ToolResult, execErr error, elapsed time.Duration) {
	s.progressMu.Lock()
	defer s.progressMu.Unlock()
	if s.structuredProgress == nil || entry.index >= len(s.structuredProgress.ActiveTools) {
		return
	}
	status := ToolDone
	if execErr != nil || (result != nil && result.IsError) {
		status = ToolError
	}
	s.structuredProgress.ActiveTools[entry.index].Status = status
	s.structuredProgress.ActiveTools[entry.index].Elapsed = elapsed

	// Carry the tool's UI declaration (UIMode/UILibs/UISurface) into the active
	// progress so it persists into the iteration snapshot → DB history → frontend.
	// UIMode was previously ONLY on live ProgressEvent (engine_wire), never on the
	// committed iteration snapshot — so committed history lost uiMode and the
	// frontend fell back to the tool summary text instead of rendering the GenUI card.
	if s.cfg.Tools != nil {
		if tool, ok := s.cfg.Tools.GetForSession(entry.tc.Name, s.cfg.TenantID, s.cfg.SessionKey); ok {
			if p, ok := tool.(tools.UIDeclProvider); ok {
				if ui := p.UIDecl(); ui != nil {
					s.structuredProgress.ActiveTools[entry.index].UIMode = ui.Mode
					s.structuredProgress.ActiveTools[entry.index].UILibs = ui.Libs
					if ui.Surface != nil {
						s.structuredProgress.ActiveTools[entry.index].UISurface = toProtoSurface(ui.Surface)
					}
				}
			}
		}
	}

	summary := ""
	if result != nil && result.Summary != "" {
		summary = strings.TrimSpace(result.Summary)
		if idx := strings.Index(summary, "\n"); idx >= 0 {
			summary = summary[:idx]
		}
		if r := []rune(summary); len(r) > 100 {
			summary = string(r[:100]) + "..."
		}
	} else if execErr != nil {
		summary = execErr.Error()
		if r := []rune(summary); len(r) > 100 {
			summary = string(r[:100]) + "..."
		}
	}
	s.structuredProgress.ActiveTools[entry.index].Summary = summary

	// Store full untruncated result for per-tool body rendering (Read, Shell, etc.)
	if result != nil {
		detail := ""
		if result.Detail != "" {
			detail = result.Detail
		} else if result.Summary != "" {
			detail = result.Summary
		}
		// Cap at 4000 runes to avoid bloating progress payloads
		if r := []rune(detail); len(r) > 4000 {
			detail = string(r[:4000]) + "\n... (truncated)"
		}
		s.structuredProgress.ActiveTools[entry.index].Detail = detail
	}

	// Read plugin toolHints (e.g. file-diff markdown) after PostToolUse hook
	// has fired synchronously. The hint plugin ran inside executeWithHooks.
	if s.cfg.PluginManager != nil {
		if hint := s.cfg.PluginManager.GetToolHints(); hint != "" {
			s.structuredProgress.ActiveTools[entry.index].ToolHints = hint
		}
	}

	// Built-in diff: if no plugin hints, emit structured JSON diff hints from
	// tool result metadata (raw unified diff + canonical file paths).
	if s.structuredProgress.ActiveTools[entry.index].ToolHints == "" && result != nil && result.Metadata != nil {
		if diff, ok := result.Metadata["diff"]; ok && diff != "" {
			var files []string
			if rawFiles := result.Metadata["diff_files"]; rawFiles != "" {
				_ = json.Unmarshal([]byte(rawFiles), &files)
			}
			s.structuredProgress.ActiveTools[entry.index].ToolHints = tools.EncodeDiffToolHints(diff, files)
		}
	}
}

// updateToolResultLine updates the progress line for a completed tool (success or failure).
func (s *runState) updateToolResultLine(ctx context.Context, entry toolCallEntry, batch *toolExecBatch, tc llm.ToolCall, result *tools.ToolResult, execErr error, elapsed time.Duration) {
	toolLabel := formatToolProgress(tc.Name, tc.Arguments)
	pi := batch.progressStartIdx + entry.index

	if execErr != nil {
		GlobalMetrics.TotalToolErrors.Add(1)
		log.Ctx(ctx).WithFields(log.Fields{
			"tool":    tc.Name,
			"elapsed": elapsed.Round(time.Millisecond),
		}).WithError(execErr).Debug("Tool failed (hook also logged)")
		batch.results[entry.index].content = textutil.SanitizeText(fmt.Sprintf("Error: %v\n\nPlease fix the issue and try again with corrected parameters.", execErr))
		batch.results[entry.index].llmContent = batch.results[entry.index].content
		if s.autoNotify {
			// progressLines slot write: runs on concurrent tool goroutines —
			// same progressMu contract as updateToolResultProgress.
			s.progressMu.Lock()
			if tc.Name == "SubAgent" {
				line := s.progressLines[pi]
				line = strings.ReplaceAll(line, "⏳", "❌")
				line = strings.ReplaceAll(line, "🔄", "❌")
				s.progressLines[pi] = line
			} else {
				s.progressLines[pi] = fmt.Sprintf("> ❌ %s (%s)", toolLabel, elapsed.Round(time.Millisecond))
			}
			s.progressMu.Unlock()
		}
	} else {
		// Tool output is arbitrary bytes at the edges (Shell `cat` on an ELF, an
		// MCP server, a hook script). Sanitise once here, at the boundary where
		// it becomes text: the offload file, the model context and the DB row
		// must all see valid UTF-8 without NUL. PG rejects NUL with SQLSTATE
		// 22021 and, before textutil.SanitizeText existed here, one binary tool
		// result killed the whole turn's persistence.
		result.Summary = textutil.SanitizeText(result.Summary)
		batch.results[entry.index].content = result.Summary
		batch.results[entry.index].llmContent = textutil.SanitizeText(buildToolMessageContent(result))
		if result.IsError {
			GlobalMetrics.TotalToolErrors.Add(1)
			batch.results[entry.index].llmContent = fmt.Sprintf("Error: %s\n\nDo NOT retry the same command. Analyze the error, fix the root cause, then try a different approach.", batch.results[entry.index].llmContent)
		}
		resultPreview := result.Summary
		if r := []rune(resultPreview); len(r) > 200 {
			resultPreview = string(r[:200]) + "..."
		}
		log.Ctx(ctx).WithFields(log.Fields{
			"tool":    tc.Name,
			"elapsed": elapsed.Round(time.Millisecond),
		}).Debugf("Tool done: %s", resultPreview)
		if s.autoNotify {
			// progressLines slot write: runs on concurrent tool goroutines —
			// same progressMu contract as updateToolResultProgress.
			s.progressMu.Lock()
			if tc.Name == "SubAgent" {
				line := s.progressLines[pi]
				// Replace both possible prefixes: ⏳ (initial placeholder) and 🔄 (progress-updated)
				line = strings.ReplaceAll(line, "⏳", "✅")
				line = strings.ReplaceAll(line, "🔄", "✅")
				s.progressLines[pi] = line
			} else {
				icon := "✅"
				if result.IsError {
					icon = "❌"
				}
				s.progressLines[pi] = fmt.Sprintf("> %s %s (%s)", icon, toolLabel, elapsed.Round(time.Millisecond))
			}
			s.progressMu.Unlock()
		}
	}
}

// dispatchToolCalls dispatches tool calls using the appropriate execution strategy.
func (s *runState) dispatchToolCalls(ctx context.Context, iteration int, toolCalls []llm.ToolCall, batch *toolExecBatch) {
	execFn := func(entry toolCallEntry) {
		s.execOneTool(ctx, entry, batch)
	}

	if s.cfg.EnableReadWriteSplit {
		s.dispatchReadWriteSplit(ctx, iteration, toolCalls, execFn)
	} else if s.cfg.EnableConcurrentSubAgents {
		s.dispatchConcurrentSubAgents(ctx, iteration, toolCalls, execFn)
	} else {
		s.dispatchSequential(ctx, iteration, toolCalls, execFn)
	}
}

// dispatchSequential runs all tool calls one by one, respecting context cancellation.
func (s *runState) dispatchSequential(ctx context.Context, iteration int, toolCalls []llm.ToolCall, execFn func(toolCallEntry)) {
	for idx, tc := range toolCalls {
		// 检查是否已取消：跳过后续工具调用
		if ctx.Err() != nil {
			return
		}
		execFn(toolCallEntry{iteration: iteration, index: idx, tc: tc})
		if s.autoNotify && !s.batchProgressByIteration {
			s.notifyProgress("")
		}
	}
}

// dispatchConcurrentSubAgents runs SubAgent calls concurrently and other calls sequentially.
func (s *runState) dispatchConcurrentSubAgents(ctx context.Context, iteration int, toolCalls []llm.ToolCall, execFn func(toolCallEntry)) {
	var subAgentOps, otherOps []toolCallEntry
	for idx, tc := range toolCalls {
		entry := toolCallEntry{iteration: iteration, index: idx, tc: tc}
		if tc.Name == "SubAgent" {
			subAgentOps = append(subAgentOps, entry)
		} else {
			otherOps = append(otherOps, entry)
		}
	}
	if len(subAgentOps) > 0 {
		s.executeSubAgentOps(ctx, subAgentOps, execFn)
	}
	for _, entry := range otherOps {
		execFn(entry)
		if s.autoNotify && !s.batchProgressByIteration {
			s.notifyProgress("")
		}
	}
}

// dispatchReadWriteSplit categorizes tool calls into read/write/SubAgent and
// runs them with appropriate concurrency.
func (s *runState) dispatchReadWriteSplit(ctx context.Context, iteration int, toolCalls []llm.ToolCall, execFn func(toolCallEntry)) {
	var readOps, writeOps, subAgentOps []toolCallEntry
	for idx, tc := range toolCalls {
		entry := toolCallEntry{iteration: iteration, index: idx, tc: tc}
		if tc.Name == "SubAgent" && s.cfg.EnableConcurrentSubAgents {
			subAgentOps = append(subAgentOps, entry)
		} else if readOnlyTools[tc.Name] {
			readOps = append(readOps, entry)
		} else {
			writeOps = append(writeOps, entry)
		}
	}
	if len(subAgentOps) > 0 {
		s.executeSubAgentOps(ctx, subAgentOps, execFn)
	}
	if len(readOps) > 0 {
		const maxParallel = 8
		sem := make(chan struct{}, maxParallel)
		var wg sync.WaitGroup
		for _, entry := range readOps {
			wg.Add(1)
			sem <- struct{}{}
			go func(e toolCallEntry) {
				defer clipanic.Recover("agent.executeToolCalls.readOp", e.tc, false)
				defer wg.Done()
				defer func() { <-sem }()
				execFn(e)
			}(entry)
		}
		wg.Wait()
		if s.autoNotify && !s.batchProgressByIteration {
			s.notifyProgress("")
		}
	}
	for _, entry := range writeOps {
		execFn(entry)
		if s.autoNotify && !s.batchProgressByIteration {
			s.notifyProgress("")
		}
	}
}

// executeSubAgentOps runs SubAgent tool calls concurrently with semaphore control.
func (s *runState) executeSubAgentOps(ctx context.Context, ops []toolCallEntry, execFn func(toolCallEntry)) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, entry := range ops {
		wg.Add(1)
		go func(e toolCallEntry) {
			defer clipanic.Recover("agent.executeToolCalls.subAgentOp", e.tc, false)
			defer wg.Done()
			var release func()
			// Only acquire the shared SubAgentSem at top-level (depth == 0).
			// Nested synchronous SubAgents acquiring the same parent semaphore
			// deadlock when all slots are occupied by waiting parent Runs.
			if s.cfg.SubAgentSem != nil && CallChainFromContext(ctx).Depth() == 0 {
				release = s.cfg.SubAgentSem(ctx)
				defer release()
			}
			execFn(e)
			if s.autoNotify && !s.batchProgressByIteration {
				mu.Lock()
				s.notifyProgress("")
				mu.Unlock()
			}
		}(entry)
	}
	wg.Wait()
}

// snapshotCompletedIteration records the completed iteration snapshot for structured progress.
// It also writes the iteration directly to the iteration_history table (v55+).
// This is the primary write path for TOOL iterations. handleFinalResponse
// (engine_run.go) also writes the final (content-only) iteration via
// writeIterationHistory. No other code path writes iteration_history — not
// handleRunOutput, not handleCancelledRun. Detail JSON is no longer written.
// rlDumpRecord 是 `XBOT_RL_DUMP` 的**列式紧凑**记录（2026-12-04）。
//
// 为什么不用 `json.Marshal(IterationSnapshot)`：TokenLogprobs 是每 token 一个
// 结构体，序列化后 token/bytes/logprob/top_logprobs 四个 key 名逐 token 重复，
// 且 top32 的每个候选都带 token 文本 —— 实测 8 个迭代 23.7 MB。列式后：
//   - token_ids / logprobs 各是长度 = tokens 的数组；
//   - top_token_ids / top_logprobs 是 tokens × K 的二维数组；
//   - token 文本默认不写（训练只用 id + logprob），`XBOT_RL_DUMP_TEXT=1` 才写。
//
// 数据来源约束：token_id 必须是**引擎直发**的真实 vocab id。从 token 文本或
// bytes 反推不成立（同一文本对应多个 vocab id，实测 '½' → 23951 与 124）。
type rlDumpRecord struct {
	Iteration int `json:"iteration"`
	// Trace 是上下文压缩分段的序号（1 起）。一个 trace 一个文件：
	// 每发生一次 compaction，dump 目标切到 <stem>-trace<N>.jsonl。
	Trace int `json:"trace,omitempty"`
	// PromptMessages 只在**该 trace 的第一行**写：本轮实际发给 LLM 的完整消息快照。
	// 后续行只写 NewMessages（相对上一行的增量）—— 每行都带完整 prompt 时体积是
	// O(n²)（实测 18 行 451 MB，prompt 50 MB/行）。按行累积即可重建完整对话，
	// 所以「一个 trace 一个文件」仍然自包含。
	PromptMessages []llm.ChatMessage `json:"prompt_messages,omitempty"`
	// NewMessages 是相对上一条 dump 行**新增**的消息（assistant + tool 结果）。
	// 消费方：首行 msgs = rec.prompt_messages；后续 msgs += rec.new_messages。
	NewMessages   []llm.ChatMessage       `json:"new_messages,omitempty"`
	Reasoning     string                  `json:"reasoning,omitempty"`
	Content       string                  `json:"content,omitempty"`
	Tools         []IterationToolSnapshot `json:"tools,omitempty"`
	Tokens        int64                   `json:"tokens,omitempty"`
	TTFTMs        int64                   `json:"ttft_ms,omitempty"`
	TokensPerSec  int64                   `json:"tokens_per_sec,omitempty"`
	TotalMs       int64                   `json:"total_ms,omitempty"`
	TPOTMs        int64                   `json:"tpot_ms,omitempty"`
	InputTokens   int64                   `json:"input_tokens,omitempty"`
	CachedTokens  int64                   `json:"cached_tokens,omitempty"`
	Model         string                  `json:"model,omitempty"`
	RoutedExperts string                  `json:"routed_experts,omitempty"`
	// FinishReason 本轮 LLM 调用的结束原因（stop/length/tool_calls/abort）。
	// GRPO 需要它判断样本是否被 max_tokens 截断（截断样本的 advantage 不可信）。
	FinishReason string `json:"finish_reason,omitempty"`
	// MaxTokens 是请求时下发的输出上限，训练侧复现采样需要。
	MaxTokens int64 `json:"max_tokens,omitempty"`
	// HasTransientReminder 标记本轮 prompt 是否携带仅活一轮的瞬态 <system-reminder>。
	// 为 true 时，下一轮 prompt_token_ids 会移除该 reminder 导致前缀缩短，
	// 多轮整轨拼接训练器可据此准确识别不可直接前缀合并的轮次（单轮独立样本不受影响）。
	HasTransientReminder bool `json:"has_transient_reminder,omitempty"`

	// 列式 + 二进制：数值一律 base64(little-endian) blob，不用 JSON 文本数字。
	//   token_ids_b64        int32 × Tokens
	//   logprobs_b64         float32 × Tokens
	//   top_token_ids_b64    int32 × (Tokens × TopK)
	//   top_logprobs_b64     float32 × (Tokens × TopK)
	// 训练侧：np.frombuffer(base64.b64decode(s), dtype="<i4"/"<f4")
	// PromptTokenIDsB64 是**本轮 prompt 的真实 token id**（int32 LE，引擎直发）。
	// 训练侧直接 np.frombuffer 即可，不需要用 messages 重新 tokenize
	// （模板/特殊 token 不一致会让整条样本错位）。
	PromptTokenIDsB64 string `json:"prompt_token_ids_b64,omitempty"`
	TokenIDsB64       string `json:"token_ids_b64,omitempty"`
	LogprobsB64       string `json:"logprobs_b64,omitempty"`
	TopK              int    `json:"top_k,omitempty"`
	TopTokenIDsB64    string `json:"top_token_ids_b64,omitempty"`
	TopLogprobsB64    string `json:"top_logprobs_b64,omitempty"`
	// 可选：逐 token 文本（仅 XBOT_RL_DUMP_TEXT=1 时写，供人工核对）。
	TokenTexts []string `json:"token_texts,omitempty"`
}

// encodeInt32B64 把 int64 数组压成 base64(little-endian int32) blob。
// token id 上界是 vocab size（129280 < 2^31），int64→int32 无损。
func encodeInt32B64(vals []int64) string {
	buf := make([]byte, len(vals)*4)
	for i, v := range vals {
		binary.LittleEndian.PutUint32(buf[i*4:], uint32(int32(v)))
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// encodeFloat32B64 把 float64 数组压成 base64(little-endian float32) blob。
// 引擎侧 logprob 本身就是 float32 精度传播，float64→float32 不引入额外损失。
func encodeFloat32B64(vals []float64) string {
	buf := make([]byte, len(vals)*4)
	for i, v := range vals {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(float32(v)))
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// rlDumpFileMu serializes process-wide appends to XBOT_RL_DUMP files so
// concurrent writes cannot interleave partial JSON lines (>PIPE_BUF).
var rlDumpFileMu sync.Mutex

// hasTransientReminder reports whether promptMessages differs from the
// persisted s.messages slice because llmMessages attached a one-turn
// <system-reminder> (either appended as a synthetic user message or merged
// into the last user message).
func hasTransientReminder(promptMessages, baseMessages []llm.ChatMessage) bool {
	if len(promptMessages) != len(baseMessages) {
		return true
	}
	if n := len(promptMessages); n > 0 && promptMessages[n-1].Content != baseMessages[n-1].Content {
		return true
	}
	return false
}

// advanceRLTrace increments the RL trace index after compaction/truncation so
// post-compaction iterations land in a fresh `-traceN` file with a full prompt
// snapshot on its first line.
func (s *runState) advanceRLTrace(ctx context.Context) {
	if os.Getenv("XBOT_RL_DUMP") == "" {
		return
	}
	if s.rlTraceIdx <= 0 {
		s.rlTraceIdx = 1
	}
	s.rlTraceIdx++
	s.rlDumpedMsgs = 0
	s.rlPrevHadReminder = false
	log.Ctx(ctx).WithField("trace", s.rlTraceIdx).Info("[RL] dump 切换到新 trace 文件")
}

// isMainRLDumpEligible reports whether this run should append to the
// process-level XBOT_RL_DUMP file. SubAgents, internal compaction runs, and
// synthetic LLM-error (reqerr) snapshots are excluded so main traces stay
// strictly single-trajectory and uncorrupted.
func (s *runState) isMainRLDumpEligible() bool {
	if s.iterLLMFailed {
		return false
	}
	if s.cfg.DisableSystemReminder {
		return false
	}
	if s.cfg.RootSessionKey != "" {
		return false
	}
	if s.cfg.AgentID != "" && s.cfg.AgentID != "main" {
		return false
	}
	return true
}

// rlTracePath 由 XBOT_RL_DUMP 的基础路径派生出「一个 trace 一个文件」的路径：
//
//	/path/rl.jsonl + trace=1  →  /path/rl-trace1.jsonl
//	/path/rl.jsonl + trace=2  →  /path/rl-trace2.jsonl
//
// 每次上下文压缩（compaction）后 trace 号 +1，后续迭代写进新文件 ——
// 压缩前后的 token 序列属于不同 trace，混在一个文件里训练侧无法区分。
func rlTracePath(base string, trace int) string {
	if trace <= 0 {
		trace = 1
	}
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	return fmt.Sprintf("%s-trace%d%s", stem, trace, ext)
}

// buildRLDumpRecord 把一轮快照压成列式记录（纯函数，便于单测）。
// prevDumped 是该 trace 内**已经 dump 过的消息条数**（0 = 本 trace 还没输出过行）。
// 只有 prevDumped==0（首行）才写完整快照，否则写增量 —— 每行都带完整 prompt 时
// 体积是 O(n²)（实测 18 行 451 MB / prompt 50 MB 每行）。
func buildRLDumpRecord(snap IterationSnapshot, trace int, prompt []llm.ChatMessage, promptIDs []int64, prevDumped int, finishReason string, maxTokens int64, withText bool) rlDumpRecord {
	if trace <= 0 {
		trace = 1 // 首个 trace（尚未发生 compaction）
	}
	rec := rlDumpRecord{
		Iteration:     snap.Iteration,
		Trace:         trace,
		Reasoning:     snap.Reasoning,
		Content:       snap.Content,
		Tools:         snap.Tools,
		Tokens:        snap.Tokens,
		TTFTMs:        snap.TTFTMs,
		TokensPerSec:  snap.TokensPerSec,
		TotalMs:       snap.TotalMs,
		TPOTMs:        snap.TPOTMs,
		InputTokens:   snap.InputTokens,
		CachedTokens:  snap.CachedTokens,
		Model:         snap.Model,
		RoutedExperts: snap.RoutedExperts,
	}
	// 首行写完整快照；后续行只写新增消息（messages 在同一 trace 内只追加）。
	if prevDumped <= 0 || prevDumped > len(prompt) {
		rec.PromptMessages = prompt
	} else {
		rec.NewMessages = prompt[prevDumped:]
	}
	if len(promptIDs) > 0 {
		rec.PromptTokenIDsB64 = encodeInt32B64(promptIDs)
	}
	rec.FinishReason = finishReason
	rec.MaxTokens = maxTokens
	return fillRLTokenArrays(rec, snap, withText)
}

// fillRLTokenArrays 把逐 token logprob 压成列式二进制数组。
func fillRLTokenArrays(rec rlDumpRecord, snap IterationSnapshot, withText bool) rlDumpRecord {
	n := len(snap.TokenLogprobs)
	if n == 0 {
		return rec
	}
	ids := make([]int64, n)
	lps := make([]float64, n)
	k := 0
	for _, t := range snap.TokenLogprobs {
		if len(t.TopLogprobs) > k {
			k = len(t.TopLogprobs)
		}
	}
	topIDs := make([]int64, n*k)
	topLps := make([]float64, n*k)
	// 用哨兵值 (-1, -Inf) 预填：若某 token 返回的候选数不足 k，避免默认零值
	// 伪装成 token_id=0 且 logprob=0.0（概率 100%！）污染熵/KL 计算。
	for i := range topIDs {
		topIDs[i] = -1
		topLps[i] = math.Inf(-1)
	}
	if withText {
		rec.TokenTexts = make([]string, n)
	}
	for i, t := range snap.TokenLogprobs {
		ids[i] = t.TokenID
		lps[i] = t.Logprob
		if withText {
			rec.TokenTexts[i] = t.Token
		}
		for j, c := range t.TopLogprobs {
			topIDs[i*k+j] = c.TokenID
			topLps[i*k+j] = c.Logprob
		}
	}
	rec.TokenIDsB64 = encodeInt32B64(ids)
	rec.LogprobsB64 = encodeFloat32B64(lps)
	if k > 0 {
		rec.TopK = k
		rec.TopTokenIDsB64 = encodeInt32B64(topIDs)
		rec.TopLogprobsB64 = encodeFloat32B64(topLps)
	}
	return rec
}

// snapshotCompletedIteration 在完成一轮后冻结该轮快照。
func (s *runState) snapshotCompletedIteration(iteration int) {
	// M2 锁覆盖：写段（Active→Completed 合并）与 snap 构造读段（Content/
	// ReasoningContent/CompletedTools/StreamStats/subAgentNodes）都与后台
	// SubAgent 回调的 notifyProgress（锁内 Clone）并发，必须持 progressMu。
	// notifyProgress 自身持锁、OnIterationSnapshot 回调与 writeIterationHistory
	// 的 DB 写都不进临界区 —— 拆两段锁，中间的 snap 是局部值拷贝。
	s.progressMu.Lock()
	if s.structuredProgress != nil {
		s.structuredProgress.CompletedTools = append(s.structuredProgress.CompletedTools, s.structuredProgress.ActiveTools...)
		s.structuredProgress.ActiveTools = nil
	}
	s.progressMu.Unlock()
	if s.autoNotify && !s.batchProgressByIteration && s.structuredProgress != nil {
		s.notifyProgress("")
	}
	if s.structuredProgress != nil {
		s.progressMu.Lock()
		snap := IterationSnapshot{
			Iteration: iteration,
			Content:   s.structuredProgress.Content,
			Reasoning: s.structuredProgress.ReasoningContent,
			Tools:     make([]IterationToolSnapshot, len(s.structuredProgress.CompletedTools)),
		}
		// Per-iteration output tokens: each call's OWN completion value from
		// response.Usage (accumulated in callLLM via iterOutputTokens — the API
		// reports per-call values, NOT cumulative counters). This replaces the
		// old tracker-delta logic (cur - lastSnapshotCompletionTokens) which
		// assumed RecordLLMCall accumulates completion across the Run — it
		// OVERWRITES instead, so a small-output iteration (e.g. a tiny tool
		// call, 25 tokens) following a large one (500 tokens) had
		// cur < lastSnapshot → the delta guard clamped tokens to 0 (~50-66% of
		// iteration_history rows had tokens=0 since v58). Same semantics as
		// iterInputTokens below.
		snap.Tokens = s.iterOutputTokens
		// 2026-12-04：logprob 采集开启时，以 token_logprobs 的**实际长度**为权威
		// token 数。原因：SGLang 的 usage.completion_tokens 与实际返回的
		// token_logprobs 条数会差 1（实测轮次 43=43 但另一轮 17 vs 16，
		// 差的那条并不缺失 logprob —— 末 token `<｜end▁of▁sentence｜>` 的
		// logprob 与 top-K 都完整）。训练侧要的是「有多少条逐 token 概率」，
		// 因此开启采集时用 len(TokenLogprobs) 覆盖，保证导出自洽。
		if n := len(s.iterTokenLogprobs); n > 0 {
			snap.Tokens = int64(n)
		}
		// Per-iteration LLM usage (v59): prompt + cache-hit tokens of this
		// iteration's LLM call(s), accumulated in callLLM and reset at
		// beginIteration. Persisted to iteration_history for usage aggregation.
		snap.InputTokens = s.iterInputTokens
		snap.CachedTokens = s.iterCachedTokens
		snap.Model = s.cfg.Model
		// Model-subscription integration (v62): the model never travels alone —
		// per-iteration records carry the owning subscription for (sub, model)
		// usage aggregation.
		snap.SubscriptionID = s.cfg.SubID
		// 2026-12-02：把本轮累积的逐 token logprob 写进快照（GRPO/RL 用）。
		// 空切片保持 nil，omitempty 保证默认导出格式不变。
		if len(s.iterTokenLogprobs) > 0 {
			snap.TokenLogprobs = s.iterTokenLogprobs
		}
		// 2026-12-02：R3——写入本轮 expert 路由快照
		if s.iterRoutedExperts != "" {
			snap.RoutedExperts = s.iterRoutedExperts
		}
		// Per-iteration stream timing: the most recent LLM call's StreamStats.
		// snapshotCompletedIteration runs right after callLLM → StreamStats
		// belongs to the iteration being snapshotted.
		if s.structuredProgress.StreamStats != nil {
			snap.TTFTMs = s.structuredProgress.StreamStats.TTFTMs
			snap.TokensPerSec = s.structuredProgress.StreamStats.TokensPerSec
			snap.TotalMs = s.structuredProgress.StreamStats.TotalMs
			snap.TPOTMs = s.structuredProgress.StreamStats.TPOTMs
		}
		// 2026-12-02：RL/GRPO 数据落盘。
		//
		// 为什么在这里而不是导出阶段：iteration snapshot 是**唯一**持有逐 token
		// logprob 的地方；DB 的 iteration_history 表没有该列，session 导出会丢。
		// 设置 XBOT_RL_DUMP=<file> 后，每完成一轮就把该轮快照 append 成一行 JSON。
		// 关闭时（默认）此分支不走，行为与改动前完全一致。
		// Freeze this iteration's SubAgent tree into the snapshot. Background
		// subagents stop reporting into the LIVE progress once the run moves
		// past this iteration (callback drop in execOneTool) — this frozen tree
		// is what makes their progress render "in the original iteration".
		if len(s.subAgentNodes) > 0 {
			snap.SubAgents = convertCLISubAgentTree(s.subAgentNodes)
		}
		for j, t := range s.structuredProgress.CompletedTools {
			// 2026-12-04 诊断：CompletedTools 里出现零值 ToolProgress（name/args 空）
			// 会让 RL dump 的 tools 字段变成空壳 —— 这是「错误字段」，必须找到源头。
			if t.Name == "" || t.Args == "" {
				log.WithFields(log.Fields{
					"idx": j, "name": t.Name, "args_len": len(t.Args),
					"status": string(t.Status), "detail_len": len(t.Detail),
				}).Warn("[TOOLPROBE] CompletedTools 零值条目（name/args 空）")
			}
			snap.Tools[j] = IterationToolSnapshot{
				Name:           t.Name,
				Label:          t.Label,
				Status:         string(t.Status),
				ElapsedMS:      t.Elapsed.Milliseconds(),
				Summary:        t.Summary,
				Args:           t.Args,
				Detail:         t.Detail,
				UIMode:         t.UIMode,
				UILibs:         t.UILibs,
				UISurface:      t.UISurface,
				ToolHints:      t.ToolHints,
				CallID:         t.CallID,
				ProviderCallID: t.ProviderCallID,
			}
		}
		// 2026-12-04 OOM 修复：逐 token logprob 已经写进 XBOT_RL_DUMP（上面那段），
		// `iteration_history` 表也**没有这一列**，UI 不需要它 —— 但 iterationSnapshots
		// 会把这个 snap 永久保存到 Run 结束。实测：max_tokens=131072 的长轮次单轮
		// 数万 token × top32，每个 TokenCand 的 string 独立分配 ⇒ 单轮 300~600 MB，
		// 80+ 轮累积到 **50 GB** 触发容器 cgroup OOM（dmesg: `anon-rss:50,133,192kB`
		// 杀 xbot-cli，容器内存上限 48 GB）。这里落盘后立刻释放。
		// 2026-12-04 修复：dump 必须在 snap.Tools 填充完成之后执行。
		// 原顺序是 dump → 填充 Tools ⇒ RL dump 里的 tools 永远是零值（name/args 空），
		// 这是「错误字段」，不是消费方该补的东西。
		if rlPath := os.Getenv("XBOT_RL_DUMP"); rlPath != "" && s.isMainRLDumpEligible() {
			// 2026-12-04：**列式紧凑存储**。原实现直接 marshal 整个 IterationSnapshot，
			// TokenLogprobs 是每 token 一个 dict（token/bytes/logprob/top_logprobs 四个
			// key 重复），top32 还把每个候选的 token 文本一起写进去 —— 实测 8 个迭代
			// 就 23.7 MB。训练只需要 token_id + logprob：id 由引擎直发（不可反推），
			// 文本是给人看的。
			traceIdx := s.rlTraceIdx
			if traceIdx <= 0 {
				traceIdx = 1
			}
			prevDumped := 0
			// 只有同一 trace 且上一轮不含瞬态 <system-reminder> 时才输出增量；
			// 若上一轮含瞬态 reminder，本轮写一次完整 prompt_messages，防止
			// 切片错位吞掉 assistant 消息或把瞬态 reminder 永久残留在重建上下文中。
			if s.rlDumpedTrace == traceIdx && !s.rlPrevHadReminder {
				prevDumped = s.rlDumpedMsgs
			}
			rec := buildRLDumpRecord(
				snap, traceIdx, s.iterPromptMessages, s.iterPromptTokenIDs,
				prevDumped, s.iterFinishReason, int64(s.cfg.MaxOutputTokens),
				os.Getenv("XBOT_RL_DUMP_TEXT") == "1",
			)
			rec.HasTransientReminder = s.iterHadReminder
			if data, mErr := json.Marshal(rec); mErr == nil {
				outPath := rlTracePath(rlPath, traceIdx)
				rlDumpFileMu.Lock()
				f, fErr := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
				if fErr == nil {
					_, wErr := f.Write(append(data, '\n'))
					cErr := f.Close()
					if wErr == nil && cErr == nil {
						s.rlDumpedMsgs = len(s.iterPromptMessages)
						s.rlDumpedTrace = traceIdx
						s.rlPrevHadReminder = s.iterHadReminder
					} else {
						log.WithError(wErr).WithField("path", outPath).Warn("[RL] write dump file failed")
					}
				} else {
					log.WithError(fErr).WithField("path", outPath).Warn("[RL] open dump file failed")
				}
				rlDumpFileMu.Unlock()
			}
		}
		snap.TokenLogprobs = nil
		s.iterationSnapshots = append(s.iterationSnapshots, snap)
		s.progressMu.Unlock()
		if s.cfg.OnIterationSnapshot != nil {
			s.cfg.OnIterationSnapshot(snap)
		}

		// Write directly to iteration_history table. This is the SINGLE write
		// path — every iteration (tool, reasoning-only, final) is recorded here.
		// No dependency on IncrementalPersist or message_id — the record is
		// linked by turn_id (queried by turn_id on read).
		s.writeIterationHistory(iteration, snap)

		// Publish the iteration's `done` frame (STATE-MODEL §3.3 / C-6): ONE
		// complete block per started iteration. The agent-side tracker drops
		// duplicates, so this path may report unconditionally even when the
		// cancel path already filled the block in.
		if s.cfg.OnIterationDone != nil {
			cancelled := s.runCtx != nil && s.runCtx.Err() != nil
			s.cfg.OnIterationDone(iterationBlockFromSnapshot(s.cfg.TurnID, snap, cancelled))
		}
	}
	if s.autoNotify && s.batchProgressByIteration {
		s.notifyProgress("")
	}
}

// writeIterationHistory writes one iteration record to the iteration_history
// table. Called by snapshotCompletedIteration for EVERY iteration — the single
// write path. No other function writes iteration_history.
func (s *runState) writeIterationHistory(iteration int, snap IterationSnapshot) {
	// Use PersistenceBridge's session if available (primary path — normal Run).
	// Fall back to cfg.Session (SubAgent path).
	// If neither is available (early restart recovery), skip — the iteration
	// will be written when the session is fully initialized.
	var tenantID int64
	var appendFn func(msgID int64, turnID uint64, rec common.IterationRecord) error

	if s.persistence != nil && s.persistence.session != nil {
		// Primary path: PersistenceBridge has a live TenantSession
		tenantID = s.persistence.session.TenantID()
		appendFn = s.persistence.session.AppendIterationHistory
	} else if s.cfg.Session != nil {
		// Fallback: cfg.Session (SubAgent or early Run)
		tenantID = s.cfg.Session.TenantID()
		appendFn = s.cfg.Session.AppendIterationHistory
	} else {
		// No session available — skip (early restart recovery)
		return
	}
	if tenantID == 0 {
		return
	}
	var turnID uint64
	if s.structuredProgress != nil {
		turnID = s.structuredProgress.TurnID
	}
	toolsJSON := "[]"
	if len(snap.Tools) > 0 {
		if data, err := json.Marshal(snap.Tools); err == nil {
			toolsJSON = string(data)
		}
	}
	// message_id=0: we don't link to a specific message — iteration_history
	// is queried by turn_id on read. This avoids the dependency on
	// IncrementalPersist populating message IDs.
	if err := appendFn(0, turnID, common.IterationRecord{
		MessageID:      0,
		TurnID:         turnID,
		Iteration:      snap.Iteration,
		Content:        snap.Content,
		Reasoning:      snap.Reasoning,
		Tools:          toolsJSON,
		Tokens:         snap.Tokens,
		TTFTMs:         snap.TTFTMs,
		TokensPerSec:   snap.TokensPerSec,
		TotalMs:        snap.TotalMs,
		TPOTMs:         snap.TPOTMs,
		InputTokens:    snap.InputTokens,
		CachedTokens:   snap.CachedTokens,
		Model:          snap.Model,
		SubscriptionID: snap.SubscriptionID,
	}); err != nil {
		log.WithError(err).WithField("iteration", iteration).Warn("Failed to write iteration_history")
	}
}

// maybeMaskObservations 已于 2026-11-20 永久下线（保留函数只为维持调用点）。
//
// 它会把旧 tool result 的 Content 换成 `📂 [masked:mk_xxx]`、把纯工具组的
// assistant.Content 折叠成 `📂 [batch: N tool calls folded] Shell({...})`，
// 并通过 Session.AppendMasks 写进数据库（replay 时再应用）——即不可逆改写历史。
// 训练数据导出因此混入折叠摘要与文本形式工具调用，教出"想调工具但不调用"的行为。
// 上下文压力只走 OffloadStore + compaction 两条路。
func (s *runState) maybeMaskObservations(ctx context.Context, totalTokens int64, maxTokens int) {
	// 已于 2026-11-20 永久下线，见函数上方注释。
}

// setWaitingUser sets the waiting user state from a tool result.
func (s *runState) setWaitingUser(summary string, metadata map[string]string) {
	s.waitingUser = true
	if s.waitingQuestion == "" && summary != "" {
		s.waitingQuestion = summary
	}
	if len(metadata) > 0 && s.waitingMetadata == nil {
		s.waitingMetadata = make(map[string]string)
		for k, v := range metadata {
			s.waitingMetadata[k] = v
		}
	}
}

// toProtoSurface converts tools.UISurface → protocol.UISurface (mirror types).
// tools imports protocol, so protocol can't import tools back; the conversion
// lives here in the agent package (imports both).
func toProtoSurface(s *tools.UISurface) *protocol.UISurface {
	if s == nil {
		return nil
	}
	return &protocol.UISurface{
		Kind:        s.Kind,
		Title:       s.Title,
		Collapsible: s.Collapsible,
		Fullscreen:  s.Fullscreen,
		DefaultOpen: s.DefaultOpen,
	}
}
