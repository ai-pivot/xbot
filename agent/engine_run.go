package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"xbot/internal/sessionaddr"

	"xbot/agent/hooks"
	"xbot/channel"
	"xbot/clipanic"
	"xbot/internal/textutil"
	"xbot/llm"
	log "xbot/logger"
	"xbot/memory"
	"xbot/protocol"

	"xbot/tools"
)

// toolCallEntry tracks a single tool call within an iteration.
type toolCallEntry struct {
	iteration int // Agent loop iteration number (for debug tracing)
	index     int // Index within the LLM response's tool calls
	tc        llm.ToolCall
}

// toolExecResult holds the result of executing a single tool call.
type toolExecResult struct {
	content    string
	llmContent string
	result     *tools.ToolResult
	err        error
	elapsed    time.Duration
}

// runState holds the mutable state for a single Run() execution.
// It bundles all loop-local variables so extracted methods can share state
// without passing dozens of parameters.
type runState struct {
	// Configuration (read-only after init)
	cfg RunConfig
	// iterStart offsets the Run's iteration numbering (resume turns): the
	// first iteration is iterStart+1 instead of 1. A restart-resumed Run
	// (InjectInboundResume) reuses the interrupted turn's id and must CONTINUE
	// the turn's iteration numbering — iteration_history is keyed by
	// (turn_id, iteration) and the frontend advances/merges iterations by
	// number within the turn. See RunConfig.IterationStart.
	iterStart                int
	sessionKey               string
	offloadSessionKey        string
	toolExecutor             func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error)
	autoNotify               bool
	batchProgressByIteration bool
	dynamicInjector          *DynamicContextInjector

	// Messages
	messages        []llm.ChatMessage
	initialMsgCount int
	persistence     *PersistenceBridge

	// 注意：system reminder 不再有常驻字段。它在本轮请求前由
	// buildSystemReminder() 按需构建、由 llmMessages() 拼进一份消息副本，
	// 既不入 s.messages，也不跨迭代保留（详见 llmMessages 的注释）。
	// 历史：曾用 s.systemReminder 跨迭代保存，但那导致结构性 off-by-one
	// （第 i 轮请求拿到的是第 i-1 轮或空串），首轮永远没有 reminder。

	// Token tracking
	tokenTracker *TokenTracker

	// Session context for plugin hooks (mutable pointer — updated after each LLM call)
	sessionCtx *hooks.SessionContext

	// Loop state
	toolsUsed            []string
	waitingUser          bool
	waitingQuestion      string
	waitingMetadata      map[string]string
	persistenceErr       error
	lastContent          string
	compressRetryCount   int
	lengthRetryCount     int
	emptyReplyRetryCount int
	compressAttempts     int
	lastCompressIter     int
	curIteration         int

	// selfCompactRequested: set by the compact_context tool result (agent-
	// initiated compaction — config agent.allow_self_compact, default off).
	// maybeCompress ORs it into needCompress so the compression runs before the
	// next LLM call (same runCompression path as the threshold trigger). An
	// explicit request is never vetoed by engine state.
	selfCompactRequested bool
	// NOTE (2026-09-13): the infinite-compression circuit breaker was DELETED
	// (compressAbandoned / consecutiveIneffectiveCompress / lastCompressTriggerTokens).
	// It disabled compression for the rest of a Run whenever the post-compress
	// context stayed above the trigger line — including for model-requested
	// compactions, which then did nothing at all. Compression is instead bounded
	// by (a) the 5-iteration cooldown below and (b) the error-driven forcible
	// compression path (handleInputTooLong / context_window_exceeded), which
	// makes overflow impossible in practice — so a fuse that stops compressing
	// was strictly worse than the loop it prevented.

	// Metrics (local counters for this Run)
	localIterCount    int
	localToolCalls    int
	localLLMCalls     int
	localInputTokens  int
	localOutputTokens int
	localCachedTokens int
	// iterInputTokens/iterOutputTokens/iterCachedTokens accumulate the CURRENT
	// iteration's LLM usage (prompt / completion / cache-hit tokens — each
	// call's OWN value from response.Usage, the API reports per-call values
	// NOT cumulative counters). Reset at beginIteration, read at
	// snapshotCompletedIteration → persisted to iteration_history (v59) for
	// per-session/per-model usage aggregation.
	//
	// iterOutputTokens replaces the old tracker-delta logic
	// (cur - lastSnapshotCompletionTokens): that logic assumed the tracker
	// accumulates completion across the Run, but RecordLLMCall OVERWRITES with
	// each call's own value (per-call semantics) — when a small-output
	// iteration (e.g. a tiny tool call, 25 tokens) followed a large one
	// (500 tokens), cur < lastSnapshot → the delta guard clamped tokens to 0
	// (~50-66% of iteration_history rows had tokens=0 since v58). Fixed by
	// recording each call's CompletionTokens directly (same semantics as
	// iterInputTokens).
	iterInputTokens  int64
	iterOutputTokens int64
	iterCachedTokens int64
	// iterTokenLogprobs 累积**当前 iteration** 生成的全部 token logprob
	// （2026-12-02，GRPO/RL 用）。
	// 语义与 iterOutputTokens 一致：每轮 LLM 调用 append，beginIteration 清零；
	// snapshotCompletedIteration 读取后写进 IterationSnapshot → session.json。
	// 只有 LLM 客户端开启了 logprobs 才非空。
	iterTokenLogprobs []llm.TokenLogprob
	// iterRoutedExperts 累积**当前 iteration** 的 expert 路由快照（base64）。
	// R3（Rollout Routing Replay）用；语义与 iterTokenLogprobs 一致：
	// 每轮 LLM 调用覆盖，beginIteration 清零，snapshot 时写进快照。
	iterRoutedExperts string
	// iterPromptMessages 是**本轮实际发给 LLM 的完整消息**（含 system/tool 结果/
	// reminder），在 callLLM 发送前捕获。2026-12-04：RL dump 要求**单文件自包含**
	// —— 每行带上 prompt，训练侧无需再对照 session.xbtp（那份是 JSON 且不含
	// 逐 token logprob）。语义与 iterTokenLogprobs 一致：每轮覆盖、beginIteration 清零。
	iterPromptMessages []llm.ChatMessage
	// iterPromptTokenIDs 是本轮 prompt 的**真实 token id**（引擎直发，见 llm.PromptTokenIDs）。
	// RL dump 直接落盘，训练侧不需要重新 tokenize。
	iterPromptTokenIDs []int64
	// iterFinishReason 本轮 LLM 调用的结束原因（stop/length/tool_calls/abort）。
	iterFinishReason string
	// rlTraceIdx 是 RL dump 的 trace 序号（1 起）。每次上下文压缩（compaction）
	// 结束后 +1 —— 「一个 trace 一个文件」（见 rlTracePath）。
	rlTraceIdx int
	// rlDumpedMsgs / rlDumpedTrace 记录 dump 进度：同一 trace 内已写过多少条消息、
	// 当前 trace 号。用于把 prompt 写成「首行全量 + 后续增量」，避免 O(n²) 体积。
	rlDumpedMsgs  int
	rlDumpedTrace int
	// iterHadReminder / rlPrevHadReminder 追踪本轮/上一轮 prompt 是否携带瞬态
	// <system-reminder>（只活一轮，未持久化进 s.messages）。若上一轮带了瞬态
	// reminder，本轮写一次完整 prompt_messages，避免按索引切片吞掉 assistant 消息
	// 或把过期 reminder 永久留在训练侧重建上下文中。
	iterHadReminder   bool
	rlPrevHadReminder bool
	// iterLLMFailed 标记本轮 LLM 调用失败（仅用于前端展示 reqerr 假工具），
	// 不写入 RL dump，也不推进 rlDumpedMsgs。
	iterLLMFailed bool

	// Progress
	progressLines      []string
	progressMu         sync.Mutex
	structuredProgress *StructuredProgress
	subAgentNodes      []SubAgentNode // structured SubAgent tree (updated alongside progressLines)
	iterationSnapshots []IterationSnapshot
	progressFinalizer  func()
	compressWarning    string
	// toolCallID returns the STABLE server-assigned identity of the tool at
	// (iteration, index), matching the id the streaming phase already published
	// (STATE-MODEL P2/P3′). nil = fall back to the provider id.
	toolCallID func(iteration, index int, providerID string) string
	// runCtx is the Run's context. Kept so iteration snapshots can tell a
	// cancelled iteration from a normal one (interrupted tools become `failed`
	// in the committed block — contract C-6).
	runCtx context.Context

	// Iteration-loop detection: records the content+tool_calls "signature" of
	// the previous iteration. When two consecutive iterations produce the
	// exact same content + tool_calls (and the previous one had no tool error),
	// the agent is stuck in a loop — executeToolCalls replaces the duplicate
	// calls with a fake "loop detected" tool result instead of running them.
	// See detectIterationLoop / fakeLoopToolResults.
	lastIterSignature  string   // "" = no previous iteration (first iter)
	lastIterHadError   bool     // whether the previous iteration's tool execution had an error
	recentToolSigs     []string // sliding window of tool-only signatures for period 1-4 cycle detection
	consecutiveFailSig string   // repeated identical failing tool signature
	consecutiveFails   int      // count of consecutive identical failing tool calls
	loopDetected       bool     // set by detectIterationLoop; consumed (and reset) by executeToolCalls
	stopAfterTool      bool     // set when a tool requests hard pause (e.g. v6 AskUser)
	stopAfterToolReply string   // optional plain-text fallback for non-Web channels
	// loopBreakCount counts CONSECUTIVE loop-breaker interceptions in this
	// Run. When it reaches maxLoopBreaks the Run is force-terminated: the model
	// is stuck repeating itself and further iterations just burn tokens (the
	// turn-13 incident looped 19 times until the user interrupted manually).
	loopBreakCount int
	// loopFatal is set when loopBreakCount reaches maxLoopBreaks; the main
	// loop checks it after executeToolCalls and terminates the Run.
	loopFatal bool
	// loopDetectionEnabled gates the iteration-loop breaker (experimental —
	// config.Agent.Experimental.IterationLoopDetection, default false). When
	// false, detectIterationLoop never flags an iteration and the breaker
	// (fake results + loopFatal termination) stays dormant. Signature tracking
	// still runs so toggling the flag takes effect on the next iteration.
	loopDetectionEnabled bool

	// runDone is set when Run() returns. Background-subagent progress callbacks
	// outlive the Run (their runCtx derives from the agent lifecycle) — after
	// the Run ends, structuredProgress.Iteration is frozen at its final value,
	// so the stale-iteration check (Iteration != entry.iteration) is FALSE
	// forever for subagents spawned by the LAST iteration, and the callback
	// would keep broadcasting into the main session's progress stream
	// ("泄漏到最新 iter"). The runDone check closes that hole.
	runDone atomic.Bool
}

// newRunState creates and initializes a runState from the given RunConfig.
func newRunState(cfg RunConfig) *runState {

	sessionKey := cfg.SessionKey
	if sessionKey == "" && cfg.Channel != "" {
		sessionKey = sessionaddr.Key(cfg.Channel, cfg.ChatID)
	}

	offloadSessionKey := sessionKey
	if cfg.RootSessionKey != "" {
		offloadSessionKey = cfg.RootSessionKey
	}

	toolExecutor := cfg.ToolExecutor
	if toolExecutor == nil {
		toolExecutor = defaultToolExecutor(&cfg)
	}

	messages := copyMessages(cfg.Messages)

	// autoNotify gates progress dispatch (notifyProgress, progressLines updates).
	// Either ProgressNotifier (legacy text-based) or ProgressEventHandler (structured)
	// is sufficient to enable progress events. This decouples the two dispatch paths:
	// ProgressNotifier sends text lines to parent agent; ProgressEventHandler sends
	// structured events to channels. Neither should gate the other.
	autoNotify := cfg.ProgressNotifier != nil || cfg.ProgressEventHandler != nil
	batchProgressByIteration := cfg.Channel == "web"

	state := &runState{
		cfg:                      cfg,
		iterStart:                cfg.IterationStart,
		sessionKey:               sessionKey,
		offloadSessionKey:        offloadSessionKey,
		toolExecutor:             toolExecutor,
		autoNotify:               autoNotify,
		batchProgressByIteration: batchProgressByIteration,
		messages:                 messages,
		initialMsgCount:          len(messages),
		persistence:              NewPersistenceBridgeWithTurnID(cfg.Session, len(messages), cfg.TurnID),
		tokenTracker:             NewTokenTracker(cfg.LastPromptTokens, cfg.LastCompletionTokens),
		rlTraceIdx:               1,
		loopDetectionEnabled:     cfg.IterationLoopDetection,
		toolCallID:               cfg.ToolCallID,
	}
	if cfg.ContextEditor != nil {
		cfg.ContextEditor.BindSession(cfg.Session)
	}
	return state
}

// initProgress sets up structured progress tracking and the progress finalizer.
func (s *runState) initProgress() {
	if s.cfg.ProgressEventHandler != nil || s.cfg.OnIterationSnapshot != nil {
		s.structuredProgress = &StructuredProgress{
			Phase:          PhaseThinking,
			Iteration:      0,
			ActiveTools:    nil,
			CompletedTools: nil,
			CWD:            s.cfg.InitialCWD,
			TurnID:         s.cfg.TurnID,
		}
		// Seed token usage from DB-restored values so the first progress
		// event carries real data instead of nil. Without this, the CLI
		// context bar shows nothing (or estimated values from maybeCompress)
		// until the first callLLM completes.
		if s.tokenTracker.PromptTokens() > 0 {
			s.structuredProgress.TokenUsage = &TokenUsageSnapshot{
				PromptTokens:     s.tokenTracker.PromptTokens(),
				CompletionTokens: s.tokenTracker.CompletionTokens(),
				// TotalTokens represents the current context fill (input tokens only).
				// Do NOT add CompletionTokens — those are output tokens from the
				// previous Run's API response, NOT part of the current prompt.
				TotalTokens:     s.tokenTracker.PromptTokens(),
				MaxOutputTokens: int64(s.cfg.MaxOutputTokens),
			}
		}
	}

	copyLines := func(lines []string) []string {
		cp := make([]string, len(lines))
		copy(cp, lines)
		return cp
	}

	if s.structuredProgress != nil {
		s.progressFinalizer = func() {
			// M2 锁覆盖：progressFinalizer 与后台 SubAgent 进度回调的
			// notifyProgress（锁内 Clone progressLines/structuredProgress）并发，
			// 全部共享状态读写必须持 progressMu。handler 调用在锁外（快照已拷贝）。
			s.progressMu.Lock()
			if len(s.structuredProgress.ActiveTools) > 0 {
				for _, t := range s.structuredProgress.ActiveTools {
					if t.Status == ToolDone || t.Status == ToolError {
						s.structuredProgress.CompletedTools = append(s.structuredProgress.CompletedTools, t)
					}
				}
				s.structuredProgress.ActiveTools = nil
			}
			// When WaitingUser is true, the agent turn is paused (not ended).
			// Do NOT send PhaseDone — the CLI would clear all progress state
			// (iterationHistory, progress, lastCompletedTools), causing all
			// previous iterations' tools to disappear from the progress panel.
			// The tool states have been finalized above (Active→Completed),
			// which is sufficient. The next notifyProgress from a subsequent
			// callLLM will carry the correct state.
			//
			// ⛔ 2026-11-04 P0（用户实测：取消 AskUser / 清掉 goal 后前端永久卡 busy）：
			// **取消 ≠ 暂停**。用户点停止时 ctx 已被取消，Run 随即返回，但
			// s.waitingUser 仍是 true（AskUser 设过就再没复位）⇒ 这里把 PhaseDone
			// 吞掉，同时 agent.go 的收尾也因 response.WaitingUser 不发 session(idle)
			// ⇒ 前端收不到任何「本轮结束」信号，永久 typing。
			// 判据用 ctx 是否已取消，不新增状态位：真·等用户回答时 ctx 是活的。
			if s.waitingUser && !s.runCancelled() {
				s.progressMu.Unlock()
				return
			}
			s.structuredProgress.Phase = PhaseDone
			if s.cfg.ProgressSeq != nil {
				s.structuredProgress.Seq = s.cfg.ProgressSeq.Add(1)
			}
			s.structuredProgress.SubAgents = s.subAgentNodes
			structured := s.structuredProgress.Clone()
			lines := copyLines(s.progressLines)
			s.progressMu.Unlock()
			if s.autoNotify && s.cfg.ProgressEventHandler != nil {
				s.cfg.ProgressEventHandler(&ProgressEvent{
					Lines:      lines,
					Structured: structured,
					Timestamp:  time.Now(),
				})
			}
		}
	}
}

// runCancelled 报告本轮 Run 是否已被取消（用户点停止 / 上层 ctx 关闭）。
//
// 用途：把「取消」与「等用户回答」区分开 —— 两者都表现为 s.waitingUser==true
// （AskUser 设过就再没复位），但收尾语义**相反**：暂停必须保留全部进度快照、
// 不发 PhaseDone；取消必须收尾发 PhaseDone + session(idle)，否则前端永久 typing
// （2026-11-04 用户实测：取消 goal 后卡 busy）。
func (s *runState) runCancelled() bool {
	return s.runCtx != nil && s.runCtx.Err() != nil
}

// initDynamicInjector sets up the dynamic context injector for CWD change detection.
func (s *runState) initDynamicInjector() {
	s.dynamicInjector = NewDynamicContextInjector(
		func() string {
			if s.cfg.Session != nil {
				if dir := s.cfg.Session.GetCurrentDir(); dir != "" {
					return dir
				}
			}
			return s.cfg.InitialCWD
		},
	)
}

// cleanupTodos clears completed TODOs. Called via defer from Run().
func (s *runState) cleanupTodos() {
	if s.cfg.TodoManager != nil && s.todoKey() != "" {
		items := s.cfg.TodoManager.GetTodoItems(s.todoKey())
		if len(items) > 0 {
			allDone := true
			for _, item := range items {
				if item.Status != "done" {
					allDone = false
					break
				}
			}
			if allDone {
				s.cfg.TodoManager.ClearTodos(s.todoKey())
			}
		}
		// Always refresh structuredProgress.Todos after cleanup so any event
		// emitted by progressFinalizer (PhaseDone) carries the AUTHORITATIVE
		// post-cleanup todo list (possibly empty). Previously the todos were
		// refreshed only when len(todos) > 0, so a clear left stale todos in
		// the snapshot and the frontend never learned the list was emptied.
		s.progressMu.Lock()
		s.refreshStructuredTodos()
		s.progressMu.Unlock()
	}
}

// todoKey returns the TodoManager key for this run's session.
//
// 主 Agent：RootSessionKey（canonical = origin channel:chatID）。todos 是会话级
// 状态，必须用 canonical key 让所有读写路径一致 —— 写路径（TodoWrite、
// refreshStructuredTodos、cleanupTodos）与恢复路径（GetActiveProgress 读
// ch:chatID）对齐。不能用 sessionKey：web 用户浏览 CLI 会话时 physicalChannel
// override 会把它改成 "web:chatID"，而恢复路径读 "cli:chatID" → turn 结束后
// 后打开的客户端读不到 todos（"手机端实时显示、电脑端后打开不显示"的根因）。
//
// SubAgent：用 sessionKey（subAgentID）隔离，与主 Agent 分开。
func (s *runState) todoKey() string {
	return sessionaddr.Scope(s.cfg.AgentID, s.cfg.CallerSessionKey,
		s.sessionKey, s.cfg.RootSessionKey, s.cfg.Channel, s.cfg.ChatID)
}

// refreshStructuredTodos unconditionally copies the TodoManager's current
// items into structuredProgress.Todos — including an EMPTY slice when the
// list was cleared. This makes "no todos" an explicit, pushable state:
// the frontend treats `todos: []` as "cleared" (not "no data → keep old").
func (s *runState) refreshStructuredTodos() {
	if s.structuredProgress == nil || s.cfg.TodoManager == nil || s.todoKey() == "" {
		return
	}
	items := s.cfg.TodoManager.GetTodoItems(s.todoKey())
	todos := make([]TodoProgressItem, len(items))
	for i, td := range items {
		todos[i] = TodoProgressItem{
			Text:   td.Text,
			Status: td.Status,
		}
	}
	s.structuredProgress.Todos = todos
	// Also inject goal state so the frontend can display/modify the active goal.
	if s.cfg.GoalManager != nil {
		s.structuredProgress.Goal = s.cfg.GoalManager.GoalInfo(s.sessionKey)
	}
}

// cleanupBgTasks removes completed background tasks for the session.
// Called via defer from Run() to prevent stale completed tasks from
// accumulating indefinitely across multiple agent turns.
func (s *runState) cleanupBgTasks() {
	if s.cfg.BgTaskManager != nil && s.sessionKey != "" {
		s.cfg.BgTaskManager.RemoveCompletedTasks(s.sessionKey)
	}
}

// recordMetrics records conversation metrics. Called via defer from Run().
func (s *runState) recordMetrics() {
	GlobalMetrics.RecordConversation(s.localIterCount, s.localToolCalls, s.localLLMCalls, s.localInputTokens, s.localOutputTokens)
	if s.cfg.RecordUserTokenUsage != nil && s.cfg.SenderID != "" {
		s.cfg.RecordUserTokenUsage(s.cfg.SenderID, s.cfg.Model, s.localInputTokens, s.localOutputTokens, s.localCachedTokens, 1, s.localLLMCalls)
	}
}

// accumulateCompressUsage adds compression LLM token usage to the local counters
// so they are included in recordMetrics (and thus /usage).
func (s *runState) accumulateCompressUsage(result *CompressResult) {
	if result == nil {
		return
	}
	s.localLLMCalls += result.LLMCalls
	s.localInputTokens += int(result.InputTokens)
	s.localOutputTokens += int(result.OutputTokens)
	s.localCachedTokens += int(result.CachedTokens)
}

// syncMessages syncs the ContextEditor reference when messages are reassigned.
func (s *runState) syncMessages(newMessages []llm.ChatMessage) []llm.ChatMessage {
	if s.cfg.ContextEditor != nil {
		s.cfg.ContextEditor.SetMessages(newMessages)
	}
	return newMessages
}

// notifyProgress sends progress notification to the configured callback.
func (s *runState) notifyProgress(extra string) {
	if !s.autoNotify {
		return
	}
	// Refresh todos from TodoManager on every progress notification. TodoWrite
	// tool updates the manager's memory, but structuredProgress.Todos is only
	// synced at iteration start (initToolProgress). Without this refresh, the
	// first progress_structured event after a TodoWrite call carries stale todos.
	// Unconditional refresh — an EMPTY list is a valid, pushable state
	// (todo_write([]) cleared the list). Previously `len(todos) > 0` skipped
	// the refresh, so the frontend never learned the todos were emptied and
	// kept stale items forever.
	// All structuredProgress writes must hold progressMu: notifyProgress runs
	// on concurrent tool goroutines (dispatchReadWriteSplit) whose
	// execOneTool/updateToolResult* writes race against the locked clone below.
	// The todo refresh + seq bump + lines copy share ONE critical section.
	s.progressMu.Lock()
	s.refreshStructuredTodos()
	// Increment seq and assign to structuredProgress (unified entry point).
	if s.structuredProgress != nil && s.cfg.ProgressSeq != nil {
		s.structuredProgress.Seq = s.cfg.ProgressSeq.Add(1)
	}
	lines := make([]string, len(s.progressLines))
	copy(lines, s.progressLines)
	// Consume one-shot compression warning inside progressMu to avoid racing
	// with concurrent tool goroutines / background subagent callbacks.
	compressWarning := s.compressWarning
	s.compressWarning = ""
	thinking := ""
	if s.structuredProgress != nil {
		thinking = s.structuredProgress.Content
	}
	s.progressMu.Unlock()
	if extra != "" {
		lines = append(lines, extra)
	}
	// Append one-shot compression warning (set by aggressiveTruncate path).
	if compressWarning != "" {
		lines = append(lines, "> "+compressWarning)
	}
	var flatLines []string
	for _, line := range lines {
		flatLines = append(flatLines, strings.Split(line, "\n")...)
	}
	var buf strings.Builder
	for i, line := range flatLines {
		if i > 0 {
			prev := flatLines[i-1]
			prevIsQuote := strings.HasPrefix(prev, "> ")
			currIsQuote := strings.HasPrefix(line, "> ")
			if prevIsQuote != currIsQuote {
				buf.WriteByte('\n')
			}
		}
		buf.WriteString(line)
		if i < len(flatLines)-1 {
			buf.WriteByte('\n')
		}
	}
	if s.cfg.ProgressNotifier != nil {
		s.cfg.ProgressNotifier([]string{buf.String()}, thinking)
	}
	if s.cfg.ProgressEventHandler != nil && s.structuredProgress != nil {
		s.progressMu.Lock()
		snapshot := make([]string, len(s.progressLines))
		copy(snapshot, s.progressLines)
		// Attach structured SubAgent tree (if any) directly to the event,
		// so consumers don't need to parse text lines.
		s.structuredProgress.SubAgents = s.subAgentNodes
		structured := s.structuredProgress.Clone()
		s.progressMu.Unlock()
		s.cfg.ProgressEventHandler(&ProgressEvent{
			Lines:      snapshot,
			Structured: structured,
			Timestamp:  time.Now(),
		})
	}
}

// setupRetryNotify returns a context wrapped with LLM retry notification.
func (s *runState) setupRetryNotify(ctx context.Context) context.Context {
	return llm.WithRetryNotify(ctx, func(attempt, max uint, err error) {
		if !s.autoNotify {
			return
		}
		reason := summarizeRetryError(err)
		s.progressMu.Lock()
		s.progressLines = append(s.progressLines,
			fmt.Sprintf("> ⚠️ LLM 请求失败 (%s)，重试中 %d/%d ...", reason, attempt, max))
		s.progressMu.Unlock()
		s.notifyProgress("")
	})
}

// lastAssistantContent 返回最近一条**有正文**的 assistant 消息内容（无则 ""）。
//
// 只给「内部一次性 Run 触顶」收尾用（RunConfig.MaxIterations > 0）：此时模型可能
// 全程只吐 tool_calls、没有可用的最终回答，压缩侧会据此判定"没有产出"（非致命），
// 而不是把上一轮的旧文本当成摘要（那会把错误内容写进上下文）。
func (s *runState) lastAssistantContent() string {
	for i := len(s.messages) - 1; i >= 0; i-- {
		if s.messages[i].Role == "assistant" && s.messages[i].Content != "" {
			return s.messages[i].Content
		}
	}
	return ""
}

// buildOutput creates a RunOutput from an OutboundMessage.
func (s *runState) buildOutput(ob *channel.OutboundMsg) *RunOutput {
	out := &RunOutput{OutboundMsg: ob}
	if s.cfg.Memory != nil {
		out.Messages = s.messages
	}
	if engineMsgs := s.persistence.ComputeEngineMessages(s.messages); engineMsgs != nil {
		out.EngineMessages = engineMsgs
	}
	if len(s.iterationSnapshots) > 0 {
		out.IterationHistory = s.iterationSnapshots
	}
	out.LastPromptTokens = s.tokenTracker.PromptTokens()
	out.LastCompletionTokens = s.tokenTracker.CompletionTokens()
	out.LastCachedTokens = int64(s.localCachedTokens)
	s.tokenTracker.SaveState(s.cfg.SaveTokenState)
	return out
}

// beginIteration updates state at the start of each loop iteration.
func (s *runState) beginIteration(i int) {
	s.curIteration = i
	s.localIterCount++
	// Consistency check: iteration must be strictly sequential (1, 2, 3, ...).
	// 1-based: the first iteration is 1. structuredProgress.Iteration starts
	// at 0 (uninitialized) before beginIteration(1) sets it to 1.
	if s.structuredProgress != nil && s.structuredProgress.Iteration >= 1 && i > 1 {
		if i < s.structuredProgress.Iteration {
			log.WithFields(log.Fields{
				"chat_id":    s.cfg.ChatID,
				"turn_id":    s.cfg.TurnID,
				"prev_iter":  s.structuredProgress.Iteration,
				"new_iter":   i,
				"local_iter": s.localIterCount,
			}).Error("ITER_ID_INVARIANT_VIOLATION: iteration went backwards — progress events will be out of order")
		} else if i != s.structuredProgress.Iteration+1 {
			log.WithFields(log.Fields{
				"chat_id":    s.cfg.ChatID,
				"turn_id":    s.cfg.TurnID,
				"prev_iter":  s.structuredProgress.Iteration,
				"new_iter":   i,
				"gap":        i - s.structuredProgress.Iteration - 1,
				"local_iter": s.localIterCount,
			}).Warn("ITER_ID_GAP: iteration number jumped — intermediate iteration(s) may have been lost")
		}
	}
	// beginIteration runs on the main run goroutine, but background SubAgent
	// callbacks (progressMu-held, engine_run_tools.go) read
	// structuredProgress.Iteration and write progressLines/subAgentNodes across
	// iteration boundaries — this reset section must hold progressMu to be
	// race-free against them (same lock, opposite side).
	s.progressMu.Lock()
	if s.structuredProgress != nil {
		s.structuredProgress.Iteration = i
		s.structuredProgress.Phase = PhaseThinking
		s.structuredProgress.ActiveTools = nil
		s.structuredProgress.CompletedTools = nil
		s.structuredProgress.Content = ""
		s.structuredProgress.ReasoningContent = ""
		s.structuredProgress.SubAgents = nil
	}
	// NOTE: ResetStreamTiming now runs in callLLM right before generateResponse
	// (both the primary call and the post-compression retry), anchoring the
	// live TTFT baseline at the request-send moment — the same contract as the
	// llm-layer t0 (CollectStreamWithCallbackFrom). Anchoring here at
	// beginIteration instead included the engine-side gap (message building)
	// into live TTFT while committed rows measured from the request itself —
	// the two disagreed and the displayed TTFT jumped the moment the LLM call
	// returned ("tool 生成完毕后 ttft 变成很小的数值").
	// Clear subAgentNodes at iteration boundary. SubAgents are one-shot tools
	// that complete synchronously within execOneTool — by the time the next
	// iteration begins, they are done. Carrying them forward causes completed
	// SubAgents to persist as "running" in every subsequent progress event
	// (the "explore card that never disappears" bug). resolveSubAgents returns
	// nil when SubAgents is empty — there is no text-based fallback.
	s.subAgentNodes = nil
	// Reset per-iteration usage accumulators (v59): each iteration's
	// input/cached tokens belong to its own iteration_history row.
	s.iterInputTokens = 0
	s.iterOutputTokens = 0
	s.iterCachedTokens = 0
	// 2026-12-02：同上，当前 iteration 的 token logprob 也按轮清零（GRPO/RL 用）
	s.iterTokenLogprobs = nil
	s.iterRoutedExperts = ""
	s.iterPromptMessages = nil
	s.iterPromptTokenIDs = nil
	s.iterFinishReason = ""
	s.iterHadReminder = false
	s.iterLLMFailed = false
	// refreshStructuredTodos writes structuredProgress.Todos/Goal — same
	// race window as above (called under progressMu; the function itself
	// never takes progressMu, so no re-entrancy).
	s.refreshStructuredTodos()
	s.progressMu.Unlock()
	// Notify the agent of the iteration boundary so stream callbacks can stamp
	// iteration on stream_content events (frontend iteration-boundary clearing).
	if s.cfg.OnIterationChange != nil {
		s.cfg.OnIterationChange(i)
	}
}

// notifyThinking sends the thinking progress notification.
func (s *runState) notifyThinking(iteration int) {
	if s.autoNotify {
		if iteration == 1 {
			s.notifyProgress("💭")
		} else {
			s.notifyProgress("> 💭 思考中...")
		}
	}
}

// assertSystemMessages enforces the "exactly one system message" invariant and,
// when it can be satisfied, REPAIRS the message list instead of failing the turn.
//
// 2026-10-22 P0（"Error: assert: LLM messages must have exactly one system
// message; got 0" —— 子代理会话因此整条不可用，只能 unload 重建）：
// 旧实现是纯断言：system 条数 != 1 直接把 Run 判死，用户拿到的只有一句
//
//	"内部错误：system 消息数量异常" + 一条 assert 错误串
//
// —— 既没说是哪个会话、为什么缺，也没告诉用户怎么办。
//
// 现在分三档：
//  1. 恰好 1 条 → 通过。
//  2. >1 条 → 保留第一条，丢掉其余（与 middleware.Assemble 的安全降级同策略：
//     历史里混进 system 只可能是上游 bug，不该让整个 turn 失败）。
//  3. 0 条 → 无法凭空造出正确的 system prompt（session 从不持久化 system），
//     给出**点名会话 + 说明最可能原因 + 给出处置动作**的可读错误。
//
// Returns a RunOutput error if the invariant cannot be satisfied, nil otherwise.
func (s *runState) assertSystemMessages(ctx context.Context) *RunOutput {
	var systemCount int
	for _, m := range s.messages {
		if m.Role == "system" {
			systemCount++
		}
	}
	if systemCount == 1 {
		return nil
	}

	if systemCount > 1 {
		filtered := make([]llm.ChatMessage, 0, len(s.messages))
		kept := false
		for _, m := range s.messages {
			if m.Role == "system" {
				if kept {
					continue
				}
				kept = true
			}
			filtered = append(filtered, m)
		}
		s.messages = filtered
		log.Ctx(ctx).WithFields(log.Fields{
			"system_count": systemCount,
			"agent":        s.cfg.AgentID,
			"chat_id":      s.cfg.ChatID,
			"channel":      s.cfg.Channel,
		}).Warn("Run: more than one system message in the message list — kept the first, dropped the rest")
		return nil
	}

	// systemCount == 0
	roles := make([]string, 0, len(s.messages))
	for i, m := range s.messages {
		if i >= 5 {
			roles = append(roles, "...")
			break
		}
		roles = append(roles, m.Role)
	}
	log.Ctx(ctx).WithFields(log.Fields{
		"system_count": 0,
		"agent":        s.cfg.AgentID,
		"chat_id":      s.cfg.ChatID,
		"channel":      s.cfg.Channel,
		"messages":     len(s.messages),
		"first_roles":  strings.Join(roles, ","),
	}).Error("assert: LLM messages must have exactly one system message")
	return s.buildOutput(&channel.OutboundMsg{
		Channel: s.cfg.Channel,
		ChatID:  s.cfg.ChatID,
		Content: fmt.Sprintf("内部错误：会话 %s 的系统提示词（system message）丢失，本次调用已中止。"+
			"常见原因：恢复出来的子代理会话没有重建 system prompt。处置：unload 该子代理后重新 spawn（或重启该会话）。",
			s.cfg.ChatID),
		Error: fmt.Errorf("system message missing: LLM messages must have exactly one system message, got 0 "+
			"(agent=%q channel=%q chat=%q messages=%d roles=[%s]) — the session lost its system prompt; "+
			"if this is a sub-agent, unload and re-spawn it",
			s.cfg.AgentID, s.cfg.Channel, s.cfg.ChatID, len(s.messages), strings.Join(roles, ",")),
	})
}

// updateTokenUsage syncs the current tokenTracker state into
// structuredProgress.TokenUsage so that progress events carry accurate token counts.
func (s *runState) updateTokenUsage() {
	if s.structuredProgress == nil {
		return
	}
	// M2 锁覆盖：TokenUsage 写与后台 SubAgent 回调的 notifyProgress（锁内
	// Clone）并发，写点必须持 progressMu。sessionCtx 字段非 progress 共享态，锁外。
	s.progressMu.Lock()
	s.structuredProgress.TokenUsage = &TokenUsageSnapshot{
		PromptTokens:     s.tokenTracker.PromptTokens(),
		CompletionTokens: s.tokenTracker.CompletionTokens(),
		// TotalTokens = current context fill (prompt tokens only).
		// CompletionTokens are output tokens, not part of context.
		TotalTokens:     s.tokenTracker.PromptTokens(),
		CacheHitTokens:  int64(s.localCachedTokens),
		MaxOutputTokens: int64(s.cfg.MaxOutputTokens),
	}
	s.progressMu.Unlock()
	// Update session context for plugin hooks (model/token data)
	if s.sessionCtx != nil {
		s.sessionCtx.PromptTokens = s.tokenTracker.PromptTokens()
		s.sessionCtx.CompTokens = s.tokenTracker.CompletionTokens()
	}
}

// setTokenUsageAfterCompress updates TokenUsage with the post-compress token count
// (from the compression LLM call's API-returned prompt_tokens). After
// ResetAfterCompress(), the tracker has zero values — this ensures the CLI
// context bar shows the reduced token count immediately.
//
// It also updates the token tracker so maybeCompress can still evaluate
// the compressed count on the next iteration. Without this, ResetAfterCompress
// zeros the tracker, GetPromptTokens returns "no_data", and maybeCompress
// skips entirely — even when the compressed count is still above the threshold.
// The CLI bar shows the compressed count past the threshold marker, but
// compression never re-triggers until the next real LLM call provides data.
//
// hadLLMCall stays false so SaveState skips (buildOutput uses the tracker
// value for LastPromptTokens, but SaveState's guard prevents overwriting
// the DB with a non-API-round value). The engine already calls
// SaveTokenState(compressedCount, 0) directly after compression.
func (s *runState) setTokenUsageAfterCompress(tokenCount int64) {
	// Update token tracker so maybeCompress can evaluate post-compress state.
	// Do NOT set hadLLMCall — SaveState must skip so buildOutput's SaveState
	// doesn't overwrite the DB with a non-API-round value. The engine already
	// calls SaveTokenState(compressedCount, 0) directly after compression,
	// so the DB is already correct.
	if tokenCount > 0 && s.tokenTracker != nil {
		s.tokenTracker.SetAfterCompress(tokenCount)
	}
	if s.structuredProgress == nil {
		return
	}
	s.structuredProgress.TokenUsage = &TokenUsageSnapshot{
		PromptTokens:     tokenCount,
		CompletionTokens: 0,
		TotalTokens:      tokenCount,
		CacheHitTokens:   0,
		MaxOutputTokens:  int64(s.cfg.MaxOutputTokens),
	}
	// Update session context for plugin hooks
	if s.sessionCtx != nil {
		s.sessionCtx.PromptTokens = tokenCount
		s.sessionCtx.CompTokens = 0
	}
}

// llmMessages returns the messages to send to the LLM: s.messages with the
// transient system reminder **concatenated onto the tail content**.
//
// 形态（2026-10-30 御前令，N2）：reminder 不再是「assistant(tool_calls[
// system_reminder]) + tool 结果」的假消息对，而是**尾部内容拼接**。上游看到的
// 是一段干净对话，历史里不再出现 `system_reminder` 这个根本不存在的工具名 ——
// 模型看到凭空冒出的伪工具调用会幻觉「我调用过它 / 我该反复调用它」
// （2026-09 ~ 2026-10 反复出现，也是 2026-10-20 逐轮注入事故的根因）。
//
// 落点规则（按最后一条消息的 role 判定，见 appendReminderToTail）：
//   - user      → 拼进它 content 的**新副本**末尾（"\n\n" 分隔）；
//   - tool      → 追加一条**独立的 user 消息**（不拼进 tool 结果，否则模型会
//     以为工具输出里带着提醒）；
//   - assistant → 同上，追加独立 user 消息。**绝不拼进 assistant content** ——
//     那等于把运行时提醒塞进模型自己的发言，污染自述、且会让同一
//     commit 在不同轮次内容不同。
//
// 包装：BuildSystemReminder()（reminder.go:80/150）已自带
// `<system-reminder role="reminder">…</system-reminder>` 整块，这里只补分隔符，
// **不得再包一层**（否则嵌套标签，且会与 memory / 改名提示的裸标签混淆）。
//
// 频率：**N2a 保持原样** —— 由 shouldInsertSystemReminder（1、10、20…）决定，
// 只在插入轮注入；非插入轮直接返回 s.messages（不构建、不注入）。
// 频率改每轮（N2b）需要先给出 token 增量量化，不在本次范围。
//
// 纯视图：所有改动都发生在 make() 出来的副本上，s.messages 一个字节不动 ——
// 因此不存在「删掉上一轮的 reminder」这个动作（它从未写入历史）。改内容而不是
// 追加副本切片元素，保证 `user→user` 连续两条永远不会出现（末条是 user 时走
// 内容追加，不新建消息），OpenAI / Anthropic / Responses 三家 provider 都接受。
//
// 内部一次性 Run（压缩摘要等）**不注入** reminder —— 由调用方显式置
// RunConfig.DisableSystemReminder，本函数不猜测（不按 MaxIterations / AgentID
// 推断：隐式条件会在新增内部 Run 时静默失效）。判定放在最前面，避免白跑
// buildSystemReminder（它会拉 todo/goal/subagent 状态；ListActiveFn 是一次
// 进程内 sync.Map 扫描，见 engine_wire.go:545 → interactive.go:3430）。
//
// 为什么内部 Run 必须跳过：
//   - 它没有「用户这一轮说的话」可提醒（<user-msg> 会抓到历史里最后一条 user
//     消息，反而误导摘要模型）；
//   - 更硬的约束是形状：压缩请求契约要求「最后一条消息 = 压缩指令（user）」，
//     尾部追加任何东西都会破坏该契约
//     （TestCompactMessages_* 全红：last request message must be the instruction）。
//
// 历史（2026-10-28 前）：reminder 由 postToolProcessing 构建到跨迭代字段
// s.systemReminder 上，而 LLM 请求在第 i 轮构建、第 i 轮工具执行之后才发生 ——
// 结构性 off-by-one：构建永远跟在「本该用它」的那一轮后面，首轮必然拿到空串
// （与「首轮必建」的设计承诺直接冲突）。改为请求前构建后该字段失去意义，已删除。
func (s *runState) llmMessages(iteration int) []llm.ChatMessage {
	if s.cfg.DisableSystemReminder {
		return s.messages
	}
	if !shouldInsertSystemReminder(iteration, s.iterStart) {
		return s.messages
	}
	reminder := s.buildSystemReminder()
	if reminder == "" {
		return s.messages
	}
	return appendReminderToTail(s.messages, reminder, s.cfg.TurnID)
}

// appendReminderToTail 把 reminder 落到消息尾部并返回**新切片**。
//
// 不伪造 tool 调用对；不修改入参切片里的任何元素（逐条 copy 之后只改末条的
// Content）。调用方可以放心对同一份 s.messages 反复调用 —— 幂等且无副作用。
func appendReminderToTail(msgs []llm.ChatMessage, reminder string, turnID uint64) []llm.ChatMessage {
	if len(msgs) == 0 {
		return msgs
	}
	out := make([]llm.ChatMessage, len(msgs))
	copy(out, msgs)
	last := len(out) - 1
	if out[last].Role == "user" {
		if out[last].Content == "" {
			out[last].Content = reminder
		} else {
			out[last].Content += "\n\n" + reminder
		}
		return out
	}
	// tool 结果 / assistant 发言：追加一条独立 user 消息。绝不拼进它们的 content。
	userMsg := llm.NewUserMessage(reminder)
	userMsg.TurnID = turnID
	return append(out, userMsg)
}

// callLLM invokes the LLM with the current messages, handling per-tenant
// concurrency semaphore and input-too-long errors with forced compression.
func (s *runState) callLLM(ctx context.Context, retryNotifyCtx context.Context, iteration int) (*llm.LLMResponse, error) {
	toolDefs := visibleToolDefs(s.cfg.Tools.AsDefinitionsForSession(s.sessionKey, s.cfg.TenantID), s.cfg.PermUsers, s.cfg.Channel)
	s.messages = s.syncMessages(llm.SanitizeMessages(s.messages))

	var releaseLLMSem func()
	if s.cfg.LLMSemAcquire != nil {
		releaseLLMSem = s.cfg.LLMSemAcquire(ctx)
	}

	// Anchor the live TTFT baseline at the request-send moment (same contract
	// as the llm-layer t0 in GenerateStreamAndCollect). Previously resetTiming
	// ran at beginIteration — the live baseline then included the engine-side
	// gap (message building etc.) between beginIteration and the actual
	// request, while the committed/DB TTFT (response.StreamStats) measured from
	// the request itself. The two disagreed, so the moment callLLM returned and
	// structuredProgress.StreamStats took over the progress events, the
	// displayed TTFT jumped ("tool 生成完毕后 ttft 变成很小的数值" — live showed
	// the wide window, the committed row the narrow one).
	if s.cfg.ResetStreamTiming != nil {
		s.cfg.ResetStreamTiming()
	}

	promptMessages := s.llmMessages(iteration)
	// RL dump 自包含：记下本轮实际发送的 prompt（见 iterPromptMessages 注释）。
	// 拷贝一层：s.messages 之后还会 append（工具结果），共享底层数组会让快照漂移。
	s.iterPromptMessages = append([]llm.ChatMessage(nil), promptMessages...)
	s.iterHadReminder = hasTransientReminder(promptMessages, s.messages)
	response, err := generateResponse(retryNotifyCtx, s.cfg.LLMClient, s.cfg.Model, promptMessages, toolDefs, s.cfg.ThinkingMode, s.cfg.Stream, s.cfg.StreamContentFunc, s.cfg.StreamReasoningFunc, s.cfg.StreamToolCallFunc, s.cfg.StreamUsageFunc)

	s.localLLMCalls++
	if response != nil {
		if len(response.PromptTokenIDs) > 0 {
			s.iterPromptTokenIDs = response.PromptTokenIDs
		}
		if response.FinishReason != "" {
			s.iterFinishReason = string(response.FinishReason)
		}
		// 2026-12-02：累积本次 LLM 调用的逐 token logprob（GRPO/RL 用）。
		// 无条件累积：logprob 不依赖 Usage 是否有值（流被取消时 Usage 为 0 但概率仍有效）。
		if len(response.TokenLogprobs) > 0 {
			s.iterTokenLogprobs = append(s.iterTokenLogprobs, response.TokenLogprobs...)

			// 2026-12-02：R3 路由快照（每轮一个完整值，覆盖语义）
			if response.RoutedExperts != "" {
				s.iterRoutedExperts = response.RoutedExperts
			}
		}
		// Only record token data when Usage is present. When a stream is
		// cancelled mid-flight, the API hasn't sent usage events yet and
		// Usage is zero-valued. Recording 0 would: (a) overwrite the
		// tracker's correct value from a previous iteration, causing
		// buildOutput/SaveState to save a stale or zero value; (b) make
		// the CLI context bar flash to 0.
		if response.Usage.PromptTokens > 0 {
			s.tokenTracker.RecordLLMCall(response.Usage.PromptTokens, response.Usage.CompletionTokens)
			s.localCachedTokens += int(response.Usage.CacheHitTokens)
			// Per-iteration usage (v59): persisted to iteration_history for
			// per-session/per-model usage aggregation (cache hit rate, input/
			// cached split). Same guard as the tracker — zero usage means the
			// stream was cancelled mid-flight (no valid data point).
			s.iterInputTokens += response.Usage.PromptTokens
			s.iterOutputTokens += response.Usage.CompletionTokens
			s.iterCachedTokens += response.Usage.CacheHitTokens
		}
		// Record stream timing stats (TTFT, TPOT, total duration, chunk count)
		s.tokenTracker.RecordStreamStats(response.StreamStats)
		if s.structuredProgress != nil && response.StreamStats != nil {
			// M2 锁覆盖：StreamStats 写与后台 SubAgent 回调的 notifyProgress 并发。
			s.progressMu.Lock()
			s.structuredProgress.StreamStats = &protocol.StreamStats{
				TTFTMs:        response.StreamStats.TTFTMs,
				TPOTMs:        response.StreamStats.TPOTMs,
				SSEIntervalMs: response.StreamStats.SSEIntervalMs,
				TokensPerSec:  response.StreamStats.TokensPerSec,
				TotalMs:       response.StreamStats.TotalMs,
				Chunks:        response.StreamStats.Chunks,
			}
			s.progressMu.Unlock()
		}
		// Persist stream stats to session-level storage (survives turn end)
		if s.cfg.SaveStreamStats != nil && response.StreamStats != nil {
			s.cfg.SaveStreamStats(&protocol.StreamStats{
				TTFTMs:        response.StreamStats.TTFTMs,
				TPOTMs:        response.StreamStats.TPOTMs,
				SSEIntervalMs: response.StreamStats.SSEIntervalMs,
				TokensPerSec:  response.StreamStats.TokensPerSec,
				TotalMs:       response.StreamStats.TotalMs,
				Chunks:        response.StreamStats.Chunks,
			})
		}
		s.localInputTokens += int(response.Usage.PromptTokens)
		s.localOutputTokens += int(response.Usage.CompletionTokens)
		s.updateTokenUsage()
		// Save exact API prompt_tokens to the most recent user message
		// so rewind can restore accurate token state from DB.
		// Guard: skip when PromptTokens is 0 (stream cancelled mid-flight).
		if s.cfg.SaveContextTokens != nil && response.Usage.PromptTokens > 0 {
			s.cfg.SaveContextTokens(response.Usage.PromptTokens)
		}
		// Per-iteration token persistence: save both prompt and completion
		// tokens immediately so that if the process is killed mid-turn,
		// the next restart restores the latest values instead of stale
		// data from the previous turn's buildOutput.
		if s.cfg.SaveTokenState != nil && response.Usage.PromptTokens > 0 {
			s.cfg.SaveTokenState(response.Usage.PromptTokens, response.Usage.CompletionTokens)
		}
		// Push updated token usage to CLI immediately so the context
		// bar reflects the latest prompt token count on each iteration.
		s.notifyProgress("")
		s.validateInvariantsAt(ctx, "post_llm_call")
	}

	if err != nil && llm.IsInputTooLongError(err) && len(s.messages) > 3 {
		response, err = s.handleInputTooLong(ctx, retryNotifyCtx, toolDefs, iteration)
	}

	if releaseLLMSem != nil {
		releaseLLMSem()
	}

	return response, err
}

// handleInputTooLong forces context compression when input exceeds model limits,
// then retries the LLM call.
func (s *runState) handleInputTooLong(ctx context.Context, retryNotifyCtx context.Context, toolDefs []llm.ToolDefinition, iteration int) (*llm.LLMResponse, error) {
	log.Ctx(ctx).WithError(fmt.Errorf("input too long")).Warn("Input too long for LLM, forcing context compression and retrying")
	if s.autoNotify {
		s.progressMu.Lock()
		s.progressLines = append(s.progressLines, "> ⚠️ 输入超限，正在强制压缩上下文...")
		s.progressMu.Unlock()
		s.notifyProgress("")
	}

	cm := s.cfg.ContextManager
	if cm == nil {
		return nil, fmt.Errorf("input too long")
	}

	afterIter := 0
	if iteration > 1 {
		afterIter = iteration - 1
	} else if s.curIteration > 1 {
		afterIter = s.curIteration - 1
	}
	pipelineResult, compressErr := ApplyCompress(ctx, CompressPipelineParams{
		CM:        cm,
		Messages:  s.messages,
		LLMClient: s.cfg.LLMClient,
		Model:     s.cfg.Model,
		UseManual: true,
		// RealPromptTokens: 0 (intentional) — the input-too-long ERROR path
		// carries no usage; compactMessages takes the conservative flatten
		// fallback for unknown token counts (Never-Estimate-Tokens rule).
		TokenTracker:   s.tokenTracker,
		Persistence:    s.persistence,
		AfterIteration: afterIter,
		OnCompaction: func(summary string, after int) {
			if s.cfg.OnCompaction != nil {
				s.cfg.OnCompaction(protocol.CompactionEvent{
					TurnID:         s.cfg.TurnID,
					AfterIteration: after,
					Content:        summary,
					Timestamp:      time.Now().Unix(),
				})
			}
		},
		OffloadStore:      s.cfg.OffloadStore,
		OffloadSessionKey: s.offloadSessionKey,
		OffloadOwnerKey:   s.sessionKey,
		MaskStore:         s.cfg.MaskStore,
		AccumulateUsage:   s.accumulateCompressUsage,
		SyncMessages:      s.syncMessages,
		CacheTools:        s.cfg.Tools,
		CacheSessionKey:   s.sessionKey,
		CacheTenantID:     s.cfg.TenantID,
		CachePermUsers:    s.cfg.PermUsers,
		CacheChannel:      s.cfg.Channel,
	})
	if compressErr != nil {
		log.Ctx(ctx).WithError(compressErr).Warn("Forced context compression after input-too-long failed")
		if ctx.Err() != nil {
			return nil, compressErr
		}
		// 压缩失败**不再终止 turn**（2026-09-15 用户报告："自动/主动压缩导致迭代终止"）。
		// 压缩错误源都是可恢复的瞬时故障（compress.go: "compaction engine.Run failed"
		// = 压缩用的那次 LLM 调用失败；"append compression history" = 持久化失败），
		// 而 ApplyCompress 是 fail-closed（失败时不安装压缩视图，s.messages 仍是原上下文）。
		// 降级路径：先用确定性截断（无 LLM 调用）兜底，再重试本次请求；只有连截断都
		// 不可行（消息太少/无 system）时才把错误交给上层 —— 此时确实无路可走。
		s.progressMu.Lock()
		s.compressWarning = "⚠️ 输入超限但压缩失败，已改为截断旧消息后重试：" + compressErr.Error()
		s.progressMu.Unlock()
		if !s.aggressiveTruncate(ctx) {
			return nil, compressErr
		}
		s.advanceRLTrace(ctx)
		if s.structuredProgress != nil {
			s.progressMu.Lock()
			s.structuredProgress.Phase = PhaseThinking
			s.structuredProgress.HistoryCompacted = true
			s.progressMu.Unlock()
		}
		s.notifyProgress("")
		if s.structuredProgress != nil {
			s.progressMu.Lock()
			s.structuredProgress.HistoryCompacted = false
			s.progressMu.Unlock()
		}
	} else {
		s.messages = pipelineResult.NewMessages
		s.advanceRLTrace(ctx)
		// Update token estimate so CLI shows reduced context immediately. Use the
		// FULL message estimate (system + summary + tail), NOT the summary-only
		// CompressedTokens — same ruler as runCompression's post-compress check.
		// The retry below will overwrite the tracker with the real API value.
		postCompressTokens := estimateMessagesTokens(s.messages)
		s.setTokenUsageAfterCompress(postCompressTokens)
		// Persist the post-compress estimate in case retry fails and Run ends.
		if s.cfg.SaveContextTokens != nil && postCompressTokens > 0 {
			s.cfg.SaveContextTokens(postCompressTokens)
		}
		if s.cfg.SaveTokenState != nil && postCompressTokens > 0 {
			s.cfg.SaveTokenState(postCompressTokens, 0)
		}
		if s.autoNotify {
			// M2 锁覆盖：progressLines/Phase/HistoryCompacted 与后台 SubAgent 回调
			// 的 notifyProgress 并发，写点持锁（notifyProgress 在锁外）。
			s.progressMu.Lock()
			s.progressLines = append(s.progressLines, fmt.Sprintf("> ✅ 强制压缩完成 → %d tokens", postCompressTokens))
			if s.structuredProgress != nil {
				s.structuredProgress.Phase = PhaseThinking
				s.structuredProgress.HistoryCompacted = true
			}
			s.progressMu.Unlock()
			s.notifyProgress("")
		}
		if s.structuredProgress != nil {
			s.progressMu.Lock()
			s.structuredProgress.HistoryCompacted = false
			s.progressMu.Unlock()
		}
	} // end of compression-success bookkeeping (compressErr == nil)

	// Post-compression retry sends a NEW request — reset the live TTFT
	// baseline here too (same contract as the primary call above), so live
	// frames report the retry's own first-token latency instead of spanning
	// the compression window.
	if s.cfg.ResetStreamTiming != nil {
		s.cfg.ResetStreamTiming()
	}

	promptMessages := s.llmMessages(iteration)
	s.iterPromptMessages = append([]llm.ChatMessage(nil), promptMessages...)
	s.iterHadReminder = hasTransientReminder(promptMessages, s.messages)
	s.iterPromptTokenIDs = nil
	s.iterFinishReason = ""
	s.iterTokenLogprobs = nil
	s.iterRoutedExperts = ""
	response, err := generateResponse(retryNotifyCtx, s.cfg.LLMClient, s.cfg.Model, promptMessages, toolDefs, s.cfg.ThinkingMode, s.cfg.Stream, s.cfg.StreamContentFunc, s.cfg.StreamReasoningFunc, s.cfg.StreamToolCallFunc, s.cfg.StreamUsageFunc)
	s.localLLMCalls++
	if response != nil {
		if len(response.PromptTokenIDs) > 0 {
			s.iterPromptTokenIDs = response.PromptTokenIDs
		}
		if response.FinishReason != "" {
			s.iterFinishReason = string(response.FinishReason)
		}
		// 2026-12-02：累积本次 LLM 调用的逐 token logprob（GRPO/RL 用）。
		// 无条件累积：logprob 不依赖 Usage 是否有值（流被取消时 Usage 为 0 但概率仍有效）。
		if len(response.TokenLogprobs) > 0 {
			s.iterTokenLogprobs = append(s.iterTokenLogprobs, response.TokenLogprobs...)

			// 2026-12-02：R3 路由快照（每轮一个完整值，覆盖语义）
			if response.RoutedExperts != "" {
				s.iterRoutedExperts = response.RoutedExperts
			}
		}
		if response.Usage.PromptTokens > 0 {
			s.tokenTracker.RecordLLMCall(response.Usage.PromptTokens, response.Usage.CompletionTokens)
			s.localCachedTokens += int(response.Usage.CacheHitTokens)
			// Per-iteration usage (v59): persisted to iteration_history for
			// per-session/per-model usage aggregation (cache hit rate, input/
			// cached split). Same guard as the tracker — zero usage means the
			// stream was cancelled mid-flight (no valid data point).
			s.iterInputTokens += response.Usage.PromptTokens
			s.iterOutputTokens += response.Usage.CompletionTokens
			s.iterCachedTokens += response.Usage.CacheHitTokens
		}
		s.tokenTracker.RecordStreamStats(response.StreamStats)
		s.localInputTokens += int(response.Usage.PromptTokens)
		s.localOutputTokens += int(response.Usage.CompletionTokens)
		s.updateTokenUsage()
		// Save exact API prompt_tokens (after compress retry, still the same user message).
		// Guard: skip when PromptTokens is 0 (stream cancelled mid-flight).
		if s.cfg.SaveContextTokens != nil && response.Usage.PromptTokens > 0 {
			s.cfg.SaveContextTokens(response.Usage.PromptTokens)
		}
		// Per-iteration token persistence (same as main generateResponse path).
		if s.cfg.SaveTokenState != nil && response.Usage.PromptTokens > 0 {
			s.cfg.SaveTokenState(response.Usage.PromptTokens, response.Usage.CompletionTokens)
		}
		s.validateInvariantsAt(ctx, "post_llm_call_input_too_long")
	}
	return response, err
}

// handleLLMError handles errors from LLM calls. Returns a RunOutput if the
// error should terminate the loop, nil if no error.
// partialResp may contain content accumulated before the stream error.
func (s *runState) handleLLMError(ctx context.Context, err error, partialResp *llm.LLMResponse, iteration int) *RunOutput {
	if err == nil {
		return nil
	}
	if ctx.Err() == nil && !llm.IsInputTooLongError(err) {
		GlobalMetrics.TotalLLMErrors.Add(1)
	}
	// Emit AgentError event (notification, non-blocking)
	if s.cfg.HookManager != nil {
		emitHookNotification(ctx, s.cfg.HookManager, &hooks.AgentErrorEvent{
			BasePayload: hooks.BasePayload{
				SessionID: s.cfg.ChatID, Channel: s.cfg.Channel,
				SenderID: s.cfg.OriginUserID, ChatID: s.cfg.ChatID,
			},
			ErrorType:    "llm_error",
			ErrorMessage: err.Error(),
		})
	}
	if ctx.Err() != nil {
		return s.buildOutput(&channel.OutboundMsg{
			Channel:   s.cfg.Channel,
			ChatID:    s.cfg.ChatID,
			Content:   "Agent was cancelled.",
			Error:     ctx.Err(),
			ToolsUsed: s.toolsUsed,
		})
	}

	// Record the error iteration: snapshot any SSE data that arrived before
	// the error (streaming content, tools), then add a reqerr fake tool with
	// the error message. This makes the error iteration structurally identical
	// to a normal iteration — it has content (partial), tools (reqerr), and
	// is persisted to iteration_history. The frontend renders it like any
	// other iteration (tool with error status + summary).
	if s.structuredProgress != nil {
		// M2 锁覆盖：partial content / reqerr 工具写点与后台 SubAgent 回调的
		// notifyProgress（锁内 Clone）并发。snapshotCompletedIteration 与
		// notifyProgress 自身持锁，必须留在临界区外。
		s.progressMu.Lock()
		// Capture partial content from the stream (if any).
		if partialResp != nil {
			partialContent := llm.StripThinkBlocks(partialResp.Content)
			if partialContent != "" {
				s.structuredProgress.Content = partialContent
			}
			if partialResp.ReasoningContent != "" {
				s.structuredProgress.ReasoningContent = partialResp.ReasoningContent
			}
		}
		// Add a reqerr fake tool with the error message.
		errSummary := summarizeRetryError(err)
		s.structuredProgress.CompletedTools = append(s.structuredProgress.CompletedTools, ToolProgress{
			Name:    "reqerr",
			Label:   "reqerr",
			Status:  ToolError,
			Summary: errSummary,
			Detail:  err.Error(),
		})
		s.progressMu.Unlock()
		// Snapshot this iteration (writes to iteration_history + s.iterationSnapshots).
		// Mark iterLLMFailed so the synthetic reqerr snapshot is never dumped to RL traces.
		s.iterLLMFailed = true
		s.snapshotCompletedIteration(iteration)
		// Notify progress so the frontend sees the reqerr tool.
		s.notifyProgress("")
	}

	// Use partial response content if available (stream error with partial output),
	// otherwise fall back to lastContent from previous successful iteration.
	partialContent := ""
	if partialResp != nil {
		partialContent = llm.StripThinkBlocks(partialResp.Content)
	}
	if partialContent == "" {
		partialContent = s.lastContent
	}
	if partialContent != "" {
		log.Ctx(ctx).WithFields(log.Fields{
			"agent_id":  s.cfg.AgentID,
			"iteration": iteration + 1,
		}).Warnf("LLM failed, returning partial result: %v", err)
		return s.buildOutput(&channel.OutboundMsg{
			Channel:   s.cfg.Channel,
			ChatID:    s.cfg.ChatID,
			Content:   partialContent + "\n\n> ⚠️ LLM 调用失败 (" + summarizeRetryError(err) + ")，以上为部分结果。",
			ToolsUsed: s.toolsUsed,
		})
	}
	userErrMsg := fmt.Sprintf("❌ LLM 服务调用失败 (%s)，请稍后重试。", summarizeRetryError(err))
	return s.buildOutput(&channel.OutboundMsg{
		Channel:   s.cfg.Channel,
		ChatID:    s.cfg.ChatID,
		Content:   userErrMsg,
		Error:     fmt.Errorf("%w: %w", ErrLLMGenerate, err),
		ToolsUsed: s.toolsUsed,
	})
}

// handleFinalResponse processes LLM responses.
// Returns (output, retry): output is non-nil when Run should return it;
// retry is true when context was compressed and the loop should continue.
//
// Finish reason handling:
//   - "stop" + no tool_calls → final text response, return
//   - "tool_calls" (or HasToolCalls) → execute tools, continue loop
//   - "length" → model hit max_tokens, output is truncated. Auto-retry once
//     by appending partial content and asking model to continue. If model
//     still can't finish, return with truncation warning.
//   - "content_filter" → filtered by safety, return with warning
//   - "" (empty/unknown) → abnormal stream termination, warn and return
//   - "model_context_window_exceeded" → compress and retry
func (s *runState) handleFinalResponse(ctx context.Context, response *llm.LLMResponse) (output *RunOutput, retry bool) {
	cleanContent := llm.StripThinkBlocks(response.Content)

	if !response.HasToolCalls() {
		// context_window_exceeded: force compress and retry
		if response.FinishReason == llm.FinishReasonContextWindowExceeded {
			const maxCompressRetries = 3
			log.Ctx(ctx).WithFields(log.Fields{
				"msg_count":          len(s.messages),
				"last_prompt_tokens": s.tokenTracker.PromptTokens(),
				"finish_reason":      response.FinishReason,
				"compress_retry":     s.compressRetryCount,
			}).Warn("Model context window exceeded, forcing compression and retry")

			// Phase 1: Try LLM-based compression (up to maxCompressRetries times).
			// Use runCompression (same path as maybeCompress) so that:
			//   - PreCompact/PostCompact hooks fire
			//   - Phase=Compressing is set on structuredProgress
			//   - HistoryCompacted flag triggers TUI rebuild
			//   - Progress notifications are sent to CLI
			cm := s.cfg.ContextManager
			// forcedCompressErr 记录本次强制压缩的失败原因：Phase 2 截断也救不回来时
			// （Phase 3），把它挂到输出上 —— fail-closed 语义要求失败可见、不静默。
			var forcedCompressErr error
			if cm != nil && s.compressRetryCount < maxCompressRetries {
				s.compressRetryCount++
				totalTokens, tokenSource := s.tokenTracker.GetPromptTokens()
				if tokenSource == "no_data" {
					totalTokens = 0
				}
				// Resolve maxTokens from config for the post-compress safety check.
				maxTokens := 0
				if s.cfg.ContextManagerConfig != nil {
					maxTokens = s.cfg.ContextManagerConfig.MaxContextTokens
				}
				if err := s.runCompression(ctx, cm, int(totalTokens), maxTokens); err == nil {
					log.Ctx(ctx).WithFields(log.Fields{
						"new_msg_count": len(s.messages),
						"retry":         s.compressRetryCount,
					}).Info("Compression completed after context_window_exceeded, retrying")
					return nil, true // retry loop iteration
				} else if ctx.Err() != nil {
					out := s.buildOutput(&channel.OutboundMsg{Channel: s.cfg.Channel, ChatID: s.cfg.ChatID})
					out.Error = ctx.Err()
					return out, false
				} else {
					// 压缩失败**不再终止 turn**（2026-09-15）：降级到 Phase 2 的
					// 确定性截断（无 LLM 调用）兜底，随后重试本次请求。
					log.Ctx(ctx).WithError(err).WithFields(log.Fields{
						"chat_id":   s.cfg.ChatID,
						"turn_id":   s.cfg.TurnID,
						"msg_count": len(s.messages),
					}).Warn("forced compression after context_window_exceeded failed — falling back to aggressive truncation")
					s.progressMu.Lock()
					s.compressWarning = "⚠️ 强制压缩失败，已改为截断旧消息兜底：" + err.Error()
					s.progressMu.Unlock()
					forcedCompressErr = err
					s.notifyProgress("")
				}
			}

			// Phase 2: Aggressive truncation — keep system messages + last N messages
			if truncated := s.aggressiveTruncate(ctx); truncated {
				s.advanceRLTrace(ctx)
				log.Ctx(ctx).WithFields(log.Fields{
					"new_msg_count": len(s.messages),
				}).Warn("Applied aggressive truncation after compression retries exhausted, retrying")
				return nil, true // retry loop iteration
			}

			// Phase 3: All recovery attempts failed
			out := s.buildOutput(&channel.OutboundMsg{
				Channel:   s.cfg.Channel,
				ChatID:    s.cfg.ChatID,
				Content:   "⚠️ Context window exceeded. Use /new to start a new conversation.",
				ToolsUsed: s.toolsUsed,
			})
			if forcedCompressErr != nil {
				// 本轮压缩失败（如持久化 append 失败）且截断也无法兜底 → 必须把失败
				// 如实上抛（fail-closed），不能只留一句泛化提示。
				out.Error = fmt.Errorf("context window exceeded: forced compression failed: %w", forcedCompressErr)
			}
			out.ReasoningContent = response.ReasoningContent
			out.ReasoningItems = response.ReasoningItems
			return out, false
		}

		// length: output truncated due to max_tokens limit.
		// Auto-retry up to maxLengthRetries times (matching the doc contract above)
		// so a single long reasoning turn hitting 64k max_output_tokens does not
		// abort the entire task. Reset lengthRetryCount whenever tool calls succeed.
		if response.FinishReason == llm.FinishReasonLength {
			const maxLengthRetries = 2
			if s.lengthRetryCount < maxLengthRetries {
				s.lengthRetryCount++
				log.Ctx(ctx).WithFields(log.Fields{
					"finish_reason": response.FinishReason,
					"content_len":   len(cleanContent),
					"reasoning_len": len(response.ReasoningContent),
					"max_output":    s.cfg.MaxOutputTokens,
					"length_retry":  s.lengthRetryCount,
				}).Warn("Output truncated at max_output_tokens, auto-retrying with continuation nudge")
				// 2026-12-08 RL 完整性修复：截断重试前先将本轮完整落盘（finish_reason="length"），
				// 随后 advanceRLTrace 切换新 trace 文件——因为下面注入的 partial/nudge 是合成消息，
				// 不切 trace 会破坏同一文件内多轮 prompt_token_ids 的严格前缀连续性。
				if s.structuredProgress != nil {
					s.progressMu.Lock()
					s.structuredProgress.Content = cleanContent
					if response.ReasoningContent != "" {
						s.structuredProgress.ReasoningContent = response.ReasoningContent
					}
					s.progressMu.Unlock()
					if s.structuredProgress.Iteration > 0 {
						s.snapshotCompletedIteration(s.structuredProgress.Iteration)
					}
				}
				s.advanceRLTrace(ctx)
				partial := cleanContent
				if partial == "" {
					partial = "[Output truncated at max_output_tokens limit before emitting a response or tool call.]"
				}
				s.messages = append(s.messages,
					llm.NewAssistantMessage(partial),
					llm.NewUserMessage("Your previous response was truncated at the max_output_tokens limit before completing. Keep your reasoning concise and directly issue your next tool call or final answer."),
				)
				return nil, true
			}
		}

		// empty reply after reasoning (finish_reason=stop, no tool calls, empty content,
		// non-empty reasoning_content): e.g. premature <EOS> or fail-closed malformed DSML
		// block dropped by the serving engine. Auto-retry up to maxEmptyReplyRetries times,
		// snapshotting the empty turn and advancing RL trace to preserve prefix continuity.
		if response.FinishReason == llm.FinishReasonStop &&
			strings.TrimSpace(cleanContent) == "" &&
			strings.TrimSpace(response.ReasoningContent) != "" {
			const maxEmptyReplyRetries = 2
			if s.emptyReplyRetryCount < maxEmptyReplyRetries {
				s.emptyReplyRetryCount++
				log.Ctx(ctx).WithFields(log.Fields{
					"finish_reason":     response.FinishReason,
					"content_len":       len(cleanContent),
					"reasoning_len":     len(response.ReasoningContent),
					"iteration":         s.curIteration,
					"empty_reply_retry": s.emptyReplyRetryCount,
				}).Warn("Model stopped after reasoning without emitting content or tool calls, auto-retrying with continuation nudge")
				if s.structuredProgress != nil {
					s.progressMu.Lock()
					s.structuredProgress.Content = cleanContent
					s.structuredProgress.ReasoningContent = response.ReasoningContent
					s.progressMu.Unlock()
					if s.structuredProgress.Iteration > 0 {
						s.snapshotCompletedIteration(s.structuredProgress.Iteration)
					}
				}
				s.advanceRLTrace(ctx)
				s.messages = append(s.messages,
					llm.NewAssistantMessage("[No tool call or final reply was emitted after reasoning.]"),
					llm.NewUserMessage("Your previous turn produced reasoning without emitting a tool call or final reply. Directly issue your next tool call or final answer now."),
				)
				return nil, true
			}
		}

		output := cleanContent
		if response.FinishReason == llm.FinishReasonLength {
			output += "\n\n⚠️ Output was truncated (reached max output token limit). Use /set-llm max_output_tokens=<n> to increase."
			// Record a 'truncated' fake tool so the iteration history shows
			// that the output was cut short — structurally identical to a
			// normal tool call (name, status, summary, detail).
			if s.structuredProgress != nil {
				s.progressMu.Lock()
				s.structuredProgress.CompletedTools = append(s.structuredProgress.CompletedTools, ToolProgress{
					Name:    "truncated",
					Label:   "truncated",
					Status:  ToolError,
					Summary: "Output truncated (max output token limit reached)",
					Detail:  fmt.Sprintf("finish_reason=length, content_len=%d, max_output=%d", len(cleanContent), s.cfg.MaxOutputTokens),
				})
				s.progressMu.Unlock()
			}
		}
		// content_filter: model output was filtered by safety system
		if response.FinishReason == llm.FinishReasonContentFilter {
			log.Ctx(ctx).WithFields(log.Fields{
				"finish_reason": response.FinishReason,
				"content_len":   len(cleanContent),
			}).Warn("Model response filtered by content filter")
			if output == "" {
				output = "⚠️ Response was filtered by content safety system."
			} else {
				output += "\n\n⚠️ Response was partially filtered by content safety system."
			}
		}

		// Update Content and ReasoningContent so PhaseDone progress
		// carries the final reply and thinking. recordAssistantMsg is not called
		// for final text responses (handleFinalResponse returns directly), so
		// both fields must be set here for SubAgent session viewers and CLI
		// tool_summary rendering.
		if s.structuredProgress != nil {
			s.progressMu.Lock()
			if cleanContent != "" {
				s.structuredProgress.Content = cleanContent
			} else if response.ReasoningContent != "" {
				// Model returned only tool calls (no text) but has reasoning.
				// Use reasoning as Content so SubAgent progress tree
				// shows what the model is thinking rather than "💭 思考中...".
				rc := response.ReasoningContent
				if r := []rune(rc); len(r) > 200 {
					rc = string(r[:200]) + "…"
				}
				s.structuredProgress.Content = rc
			}
			if response.ReasoningContent != "" {
				s.structuredProgress.ReasoningContent = response.ReasoningContent
			}
			s.progressMu.Unlock()
		}

		// Write the final iteration to iteration_history (content + reasoning,
		// no tools). snapshotCompletedIteration was NOT called for this final
		// text-only iteration (no tool execution) — call it now that
		// Content/ReasoningContent are set (above), so BOTH:
		//   1. iteration_history (DB) gets the final content — refresh shows it
		//   2. the frontend progress event (OnIterationSnapshot → IterationHistory)
		//      carries the final content — WITHOUT this, the live iteration's
		//      content is empty in the frontend ProgressStore, and after the
		//      text event commits the iterations the final content VANISHES
		//      (user report: "刷新前看不到最后的迭代 content，content stream 完
		//      之后会消失；刷新后恢复").
		// snapshotCompletedIteration uses structuredProgress.Content (set above)
		// and appends CompletedTools as tools; it writes iteration_history once.
		if s.structuredProgress != nil && s.structuredProgress.Iteration > 0 {
			s.snapshotCompletedIteration(s.structuredProgress.Iteration)
		}

		out := s.buildOutput(&channel.OutboundMsg{
			Channel:     s.cfg.Channel,
			ChatID:      s.cfg.ChatID,
			Content:     output,
			ToolsUsed:   s.toolsUsed,
			WaitingUser: s.waitingUser,
		})
		out.ReasoningContent = response.ReasoningContent
		out.ReasoningItems = response.ReasoningItems
		return out, false
	}
	s.lengthRetryCount = 0
	s.emptyReplyRetryCount = 0
	return nil, false
}

// recordAssistantMsg records intermediate content and the assistant message.
func (s *runState) recordAssistantMsg(ctx context.Context, response *llm.LLMResponse) {
	cleanContent := llm.StripThinkBlocks(response.Content)

	if cleanContent != "" {
		s.lastContent = cleanContent
	}

	// M2 锁覆盖：progressLines/Content/ReasoningContent/Phase 写点与后台
	// SubAgent 回调的 notifyProgress（锁内 Clone）并发。notifyProgress 自身
	// 持锁，必须在临界区外调用。
	s.progressMu.Lock()
	if s.autoNotify && cleanContent != "" {
		s.progressLines = append(s.progressLines, cleanContent)
	}
	if s.structuredProgress != nil {
		if cleanContent != "" {
			s.structuredProgress.Content = cleanContent
		}
		// Wire the model's reasoning chain (reasoning_content) to progress
		// so the CLI can display the thinking process to the user.
		if response.ReasoningContent != "" {
			s.structuredProgress.ReasoningContent = response.ReasoningContent
		}
		// Push progress so CLI can display reasoning immediately after LLM
		// completes, rather than waiting for the next notifyProgress call.
		// CRITICAL: if the LLM returned tool_calls, set Phase=tool_exec BEFORE
		// pushing. Without this, the structured event carries Phase=thinking
		// with no tools (ActiveTools is still nil — initToolProgress hasn't
		// run yet). The frontend sees an empty snapshot during the window
		// between this push and initToolProgress, causing ShimmerThinking
		// ("思考中...") to flash over the generating tool indicator.
		if response.HasToolCalls() {
			s.structuredProgress.Phase = PhaseToolExec
		}
	}
	s.progressMu.Unlock()
	if s.autoNotify {
		s.notifyProgress("")
	}

	assistantMsg := llm.ChatMessage{
		Role:             "assistant",
		Content:          strings.TrimRight(response.Content, " \t"),
		ReasoningContent: response.ReasoningContent,
		// Responses API：reasoning items（含 encrypted_content）必须随该 assistant
		// 消息一起回传（下一迭代 / 下一轮都要原样重放）。
		ReasoningItems: response.ReasoningItems,
		ToolCalls:      response.ToolCalls,
		// 2026-12-04 OOM 修复（pprof 实证：doExportSession cum=4.62GB / 4.64GB 全在
		// json.Marshal → bytes.growSlice，来源是 s.messages 里每条 assistant 都挂着
		// 该轮完整的逐 token × top32 logprob，80 轮累计约 4.6GB）：这份数据在
		// recordAssistantMsg 之前就已经被 append 进 s.iterTokenLogprobs，并且由
		// buildRLDumpRecord 逐轮写进 rl-trace*.jsonl 了 —— 留在 s.messages 里
		// 只是纯冗余常驻，随轮次线性增长直到导出/进程退出时一次性序列化爆内存。
		// agent 内部读 logprob 只走 iterTokenLogprobs / snap.TokenLogprobs，
		// ChatMessage.TokenLogprobs 的唯一消费方是 session 导出（见下方 doExportSession
		// 也会再清一次做双保险）。
		TokenLogprobs: nil,
		TurnID:        s.cfg.TurnID,
	}
	s.messages = s.syncMessages(append(s.messages, assistantMsg))

	// Iteration-loop detection: if this iteration's content + tool_calls are
	// byte-for-byte identical to the previous iteration AND the previous
	// iteration had no tool errors, the agent is stuck repeating itself. Inject
	// a synthetic tool result warning so the LLM sees explicit feedback and
	// breaks the cycle instead of looping forever.
	s.detectIterationLoop(ctx, response)
}

// detectIterationLoop compares the current iteration's content + tool_calls
// against the previous iteration. If they are byte-for-byte identical and the
// previous iteration had no tool execution error, flags the iteration so
// executeToolCalls replaces the duplicate tool calls with a fake "loop
// detected" tool result instead of executing them.
func (s *runState) detectIterationLoop(ctx context.Context, response *llm.LLMResponse) {
	// The flag describes THIS call's outcome only. It is reset up-front so it
	// never leaks across iterations: detectIterationLoop is also reached via
	// maybeContinueTurn (PreTurnEnd hook Continue) → recordAssistantMsg, a path
	// that never runs executeToolCalls — a stale true there would make the NEXT
	// iteration's REAL tool calls be intercepted by fakeLoopToolResults.
	s.loopDetected = false

	// Build signatures: full (content + tool_calls) and tool-calls-only (ignores prose rephrasing).
	sig := loopSignature(response.Content, response.ToolCalls)
	toolSig := toolCallsOnlySignature(response.ToolCalls)

	// Track consecutive identical failing tool calls so repeated failures cannot spin forever.
	if s.lastIterHadError && toolSig != "" && toolSig == s.consecutiveFailSig {
		s.consecutiveFails++
	} else if s.lastIterHadError && toolSig != "" {
		s.consecutiveFailSig = toolSig
		s.consecutiveFails = 1
	} else if !s.lastIterHadError {
		s.consecutiveFailSig = ""
		s.consecutiveFails = 0
	}

	// Only trigger when: the breaker is enabled AND one of:
	//  (a) consecutive iterations produced identical content + tool_calls with no prior tool error
	//  (b) period 2..4 oscillation cycle in tool-call-only signatures (ignoring prose rephrasing)
	//  (c) >= 5 consecutive identical failing tool calls
	if s.loopDetectionEnabled {
		exactDup := s.lastIterSignature != "" && sig == s.lastIterSignature && !s.lastIterHadError
		cyclePeriod := 0
		if !exactDup && toolSig != "" && !s.lastIterHadError {
			cyclePeriod = detectToolCycle(append(s.recentToolSigs, toolSig))
		}
		repeatedFail := s.consecutiveFails >= 5
		if exactDup || cyclePeriod > 0 || repeatedFail {
			s.loopDetected = true
			iterNum := 0
			if s.structuredProgress != nil {
				iterNum = s.structuredProgress.Iteration
			}
			log.Ctx(ctx).WithFields(log.Fields{
				"chat_id":       s.cfg.ChatID,
				"turn_id":       s.cfg.TurnID,
				"iteration":     iterNum,
				"tool_count":    len(response.ToolCalls),
				"cycle_period":  cyclePeriod,
				"repeated_fail": repeatedFail,
			}).Warn("ITERATION_LOOP_DETECTED: stuck/oscillating iterations detected, replacing duplicate calls with loop-breaker tool result")
		}
	}

	// Update state for the next iteration. Reset error flag; it will be set
	// by executeToolCalls / handleLLMError if this iteration's tools error.
	s.lastIterSignature = sig
	s.lastIterHadError = false
	if toolSig != "" {
		s.recentToolSigs = append(s.recentToolSigs, toolSig)
		if len(s.recentToolSigs) > 12 {
			s.recentToolSigs = s.recentToolSigs[len(s.recentToolSigs)-12:]
		}
	} else {
		s.recentToolSigs = nil
	}
}

// toolCallsOnlySignature hashes only tool names + arguments, ignoring prose
// rephrasing so period 2-4 oscillation cycles (A->B->A->B) are caught.
func toolCallsOnlySignature(toolCalls []llm.ToolCall) string {
	if len(toolCalls) == 0 {
		return ""
	}
	var b strings.Builder
	for _, tc := range toolCalls {
		b.WriteString(tc.Name)
		b.WriteByte(0x1E)
		b.WriteString(tc.Arguments)
		b.WriteByte(0x1E)
	}
	return b.String()
}

// detectToolCycle checks whether the tail of sigs forms an exact repeated
// multi-step oscillation cycle of period p in [2, 4] (e.g. A,B,A,B or A,B,C,A,B,C).
// Requires at least 2 distinct tool signatures inside the period so single-call
// repetition (A,A,A,A) remains governed by exactDup / consecutiveFails.
func detectToolCycle(sigs []string) int {
	n := len(sigs)
	for p := 2; p <= 4; p++ {
		if n < 2*p {
			continue
		}
		match := true
		distinct := false
		first := sigs[n-p]
		for i := 0; i < p; i++ {
			if sigs[n-p+i] != sigs[n-2*p+i] {
				match = false
				break
			}
			if sigs[n-p+i] != first {
				distinct = true
			}
		}
		if match && distinct {
			return p
		}
	}
	return 0
}

// loopSignature produces a deterministic signature of an iteration's output:
// the assistant content + each tool call's name and arguments. Two iterations
// with the same signature are "doing the exact same thing".
func loopSignature(content string, toolCalls []llm.ToolCall) string {
	var b strings.Builder
	b.WriteString(content)
	b.WriteByte(0x1F) // unit separator
	for _, tc := range toolCalls {
		b.WriteString(tc.Name)
		b.WriteByte(0x1E) // record separator
		b.WriteString(tc.Arguments)
		b.WriteByte(0x1E)
	}
	return b.String()
}

// stripRenameHint removes the rename hint block from a user message content.
// Supports both the legacy format (`\n⚠️ 当前会话名 ...`) and the current
// `<system-reminder>\n当前会话名 ... </system-reminder>` format emitted by
// UserMessageMiddleware.
func stripRenameHint(content string) string {
	// Current XML format: <system-reminder>\n当前会话名 ... </system-reminder>
	const xmlStart = "<system-reminder>\n当前会话名"
	if idx := strings.Index(content, xmlStart); idx >= 0 {
		const xmlEnd = "</system-reminder>"
		if end := strings.Index(content[idx:], xmlEnd); end >= 0 {
			before := strings.TrimRight(content[:idx], " \t\n")
			after := strings.TrimLeft(content[idx+end+len(xmlEnd):], " \t\n")
			if before == "" {
				return after
			}
			if after == "" {
				return before
			}
			return before + "\n\n" + after
		}
	}
	const marker = "\n⚠️ 当前会话名"
	idx := strings.Index(content, marker)
	if idx < 0 {
		return content
	}
	return strings.TrimSpace(content[:idx])
}

// maybeCompress checks if context compression or observation masking is needed.
func (s *runState) maybeCompress(ctx context.Context) error {
	s.compressAttempts++
	cm := s.cfg.ContextManager
	if cm == nil || len(s.messages) <= 3 {
		// An explicit request (compact_context) that cannot be honored here must
		// NOT be dropped silently: the model believes the compaction will run
		// before its next call (the tool result says so). 2026-09-13 incident:
		// compact_context was called 34 times, only 10 ran, the rest vanished
		// with no log and no feedback ("compact context 完全没用").
		if s.selfCompactRequested {
			s.selfCompactRequested = false
			if cm == nil {
				s.refuseSelfCompact(ctx, "未配置 ContextManager")
			} else {
				s.refuseSelfCompact(ctx, fmt.Sprintf("消息太少（%d 条），没有可压缩的内容", len(s.messages)))
			}
		}
		return nil
	}

	maxTokens := 0
	if s.cfg.ContextManagerConfig != nil {
		maxTokens = s.cfg.ContextManagerConfig.MaxContextTokens
	}
	if maxTokens <= 0 {
		log.Ctx(ctx).WithFields(log.Fields{
			"last_prompt_tokens": s.tokenTracker.PromptTokens(),
			"msg_count":          len(s.messages),
		}).Info("maybeCompress skipped: maxTokens=0")
		if s.selfCompactRequested {
			s.selfCompactRequested = false
			s.refuseSelfCompact(ctx, "会话未配置 max_context_tokens（maxTokens=0）")
		}
		return nil
	}

	// Reserve headroom for max_output_tokens: the API budget is shared
	// between prompt (input) and completion (output). If we don't subtract
	// maxOutputTokens, we risk exceeding the context window when the model
	// generates a long response.
	maxOutputTokens := s.cfg.MaxOutputTokens
	if maxOutputTokens <= 0 {
		maxOutputTokens = 32_768 // sync with config.DefaultMaxOutputTokens
	}
	promptBudget := maxTokens - maxOutputTokens
	if promptBudget <= 0 {
		promptBudget = maxTokens / 2 // fallback: reserve half for output
	}

	// Use the exact API-returned prompt_tokens — no local estimation.
	// Offload handles large tool results; a single iteration cannot add enough
	// tokens to justify delta estimation.
	totalTokens, tokenSource := s.tokenTracker.GetPromptTokens()
	if tokenSource == "no_data" {
		// No API token data means we do not know the actual context pressure.
		// Do not compact or mask based on local guesses.
		if s.selfCompactRequested {
			s.selfCompactRequested = false
			s.refuseSelfCompact(ctx, "缺少真实 token 数据（尚无 API prompt_tokens），无法确定压缩基线")
		}
		return nil
	}

	compressThreshold := 0.9
	if s.cfg.ContextManagerConfig != nil && s.cfg.ContextManagerConfig.CompressionThreshold > 0 {
		compressThreshold = s.cfg.ContextManagerConfig.CompressionThreshold
	}
	// --- Trigger sources are tracked SEPARATELY (2026-09-13 incident) ---
	// Two independent reasons can ask for compression, and they must not be
	// conflated (the old code ORed them into one boolean and let them share the
	// state — that is the bug):
	//
	//   auto     — the token threshold fired (shouldCompact). It respects the
	//              5-iteration cooldown so an over-threshold context cannot burn
	//              a full-context compaction LLM call every single iteration.
	//   explicit — the model called compact_context (selfCompactRequested). The
	//              model asked NOW, so it is honored regardless of the cooldown
	//              and of any other engine state.
	autoTrigger := shouldCompact(int(totalTokens), promptBudget, compressThreshold) &&
		(s.lastCompressIter == 0 || s.compressAttempts-s.lastCompressIter >= 5)
	explicitCompress := s.selfCompactRequested
	// When both fire in the same check the request is treated as explicit — the
	// model asked NOW.
	autoCompress := autoTrigger && !explicitCompress
	needCompress := len(s.messages) > 3 && (autoCompress || explicitCompress)

	// Agent-initiated (compact_context tool): the request is consumed by THIS
	// check — it is either honored below (compression runs) or explicitly
	// refused with a Warn + visible feedback (see refuseSelfCompact), never
	// silently dropped. Turn-end semantics (Codex new_context parity:
	// `should_roll_over = needs_follow_up && take_request() || token_limit` — a
	// request on the FINAL iteration is dropped when the turn ends):
	// selfCompactRequested lives on runState (per-Run). A request made on the
	// last iteration (no further LLM call → maybeCompress never runs again)
	// dies with the Run — the flag does NOT leak into the next turn.
	if explicitCompress {
		s.selfCompactRequested = false
	}

	log.Ctx(ctx).WithFields(log.Fields{
		"total_tokens":      totalTokens,
		"max_context":       maxTokens,
		"max_output_tokens": maxOutputTokens,
		"prompt_budget":     promptBudget,
		"threshold":         int(float64(promptBudget) * compressThreshold),
		"msg_count":         len(s.messages),
		"need":              needCompress,
		// Trigger provenance, so the next incident is a grep instead of a guess:
		// a need=false line on an over-threshold context means the 5-iteration
		// cooldown is still active (self_compact=false).
		"self_compact":       explicitCompress,
		"base_prompt_tokens": s.tokenTracker.PromptTokens(),
		"completion_tokens":  s.tokenTracker.CompletionTokens(),
		"source":             tokenSource,
	}).Info("maybeCompress check")

	if needCompress {
		// Respect ContextManager mode: mode=none means auto-compression is disabled.
		// Without this guard, maybeCompress bypasses ShouldCompress() and attempts
		// compression even when the ContextManager is a noopManager, which returns
		// "auto compression is disabled (mode=none)" error.
		if cm.Mode() == ContextModeNone {
			if explicitCompress {
				// mode=none disables the ContextManager for everyone — an
				// explicit request cannot be honored either, but it must not
				// disappear without a word.
				s.refuseSelfCompact(ctx, "当前 ContextManager 为 mode=none（压缩功能被禁用）")
			} else {
				log.Ctx(ctx).Debug("maybeCompress: auto-compression skipped (mode=none)")
			}
			return nil
		}
		// Threshold-driven and explicit (compact_context) compression share the
		// same runCompression path. No engine state vetoes either one: if the
		// context is still over the line after a compaction, the next auto
		// trigger fires after the cooldown (or immediately, if the model asks).
		if err := s.runCompression(ctx, cm, int(totalTokens), maxTokens); err != nil {
			// 压缩失败**不是**致命错误（2026-09-15 用户报告："自动/主动压缩导致
			// 迭代终止"）。错误源都是可恢复的瞬时故障：
			//   - compress.go:804 "compaction engine.Run failed" = 压缩用的那次
			//     LLM 调用失败（网关 5xx / 超时）；
			//   - compress.go:379 "append compression history" = 持久化 append 失败。
			// 而 ApplyCompress 是 fail-closed：失败时**不安装**压缩视图，
			// s.messages 仍是压缩前的原上下文 —— 直接继续跑即可，用户的任务不受影响。
			// 真·上下文超限仍由下游兜底：下一次 callLLM 的 input-too-long 路径
			// （handleInputTooLong：压缩 → aggressiveTruncate）。
			// 取消（用户 /cancel）保持原有中止语义。
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Ctx(ctx).WithError(err).WithFields(log.Fields{
				"chat_id":      s.cfg.ChatID,
				"turn_id":      s.cfg.TurnID,
				"msg_count":    len(s.messages),
				"self_compact": explicitCompress,
				"auto":         autoCompress,
			}).Warn("context compression failed — continuing the turn with the uncompressed context (best-effort)")
			s.progressMu.Lock()
			s.compressWarning = "⚠️ 上下文压缩失败，已跳过本次压缩并继续执行（原上下文保留）：" + err.Error()
			s.progressMu.Unlock()
			s.notifyProgress("")
			return nil
		}
		return nil
	}

	// Observation masking (lightweight, no LLM call).
	s.maybeMaskObservations(ctx, totalTokens, maxTokens)
	return nil
}

// refuseSelfCompact reports an explicit compaction request (compact_context)
// that cannot be honored, instead of silently dropping it (2026-09-13
// incident). Before this, the request flag was cleared in a bare else-branch:
// no log, no warning, no feedback — the model had been told "the compression
// runs before your next model call" and saw nothing happen, 24 of 34 calls.
//
// Two existing channels are used (no new mechanism): a Warn log carrying the
// reason + fuse state, and the one-shot compressWarning — the same progress
// path the abandonment warnings already use, which renders as a "> ..." line
// to the user on the next progress flush.
func (s *runState) refuseSelfCompact(ctx context.Context, reason string) {
	mode := ""
	if s.cfg.ContextManager != nil {
		mode = string(s.cfg.ContextManager.Mode())
	}
	log.Ctx(ctx).WithFields(log.Fields{
		"chat_id":   s.cfg.ChatID,
		"turn_id":   s.cfg.TurnID,
		"reason":    reason,
		"msg_count": len(s.messages),
		"mode":      mode,
	}).Warn("compact_context request could not be honored: " + reason +
		" (request discarded, not silently: the model/user is told why)")
	s.compressWarning = "⚠️ 模型请求压缩上下文（compact_context）未执行：" + reason + "。"
	s.notifyProgress("")
}

// spawnBackground runs fn as a task that must OUTLIVE the current Run's ctx
// (turn ctx dies at Run end — the async memory hooks keep running after the
// compression turn finishes). Uses the agent's lifecycle wiring
// (cfg.SpawnBackground: lifecycleWG-tracked + lifecycleStopCh-cancelled) when
// available; falls back to fire-and-forget (clipanic.Go + context.WithoutCancel
// keeps log fields) for tests and runs without the wiring.
func (s *runState) spawnBackground(ctx context.Context, name string, fn func(ctx context.Context)) {
	if s.cfg.SpawnBackground != nil {
		s.cfg.SpawnBackground(name, fn)
		return
	}
	// TEST-ONLY fallback (CR CjiW Nit): production paths always wire
	// cfg.SpawnBackground (buildBaseRunConfig / buildSubAgentRunConfig →
	// agent.spawnBackgroundTask: lifecycleWG-tracked + lifecycleStopCh-cancelled).
	// This branch exists for tests that build a bare RunConfig — it has NO
	// lifecycle tracking (Close neither waits nor cancels), so a minute-scale
	// background hook (e.g. PostCompress core-summary LLM) could outlive the
	// agent's shutdown here. Do NOT wire production code onto this path.
	clipanic.Go(name, func() { fn(context.WithoutCancel(ctx)) })
}

// runCompression performs the actual context compression.
func (s *runState) runCompression(ctx context.Context, cm ContextManager, totalTokens, maxTokens int) error {
	// M2 锁覆盖：Phase/progressLines 写与后台 SubAgent 回调的 notifyProgress
	// （锁内 Clone）并发，必须持 progressMu；notifyProgress 自身持锁留在临界区外。
	s.progressMu.Lock()
	if s.structuredProgress != nil {
		s.structuredProgress.Phase = PhaseCompressing
	}
	if s.autoNotify {
		s.progressLines = append(s.progressLines, fmt.Sprintf("> 📦 上下文过大 (%d tokens)，正在压缩 + 记忆整理...", totalTokens))
	}
	s.progressMu.Unlock()
	if s.autoNotify {
		s.notifyProgress("")
	}
	log.Ctx(ctx).Info("Auto context compaction triggered")

	// Emit PreCompact event (notification, non-blocking)
	if s.cfg.HookManager != nil {
		emitHookNotification(ctx, s.cfg.HookManager, &hooks.PreCompactEvent{
			BasePayload: hooks.BasePayload{
				SessionID: s.cfg.ChatID, Channel: s.cfg.Channel,
				SenderID: s.cfg.OriginUserID, ChatID: s.cfg.ChatID,
			},
			Trigger:               "token_limit",
			MessageCount:          len(s.messages),
			EstimatedTokensBefore: int64(totalTokens),
		})
	}

	// Use the per-session ContextManager for compression.
	// If cfg.ContextManager is a shared agent-level phase1Manager whose config
	// points to a.contextManagerConfig (e.g. 1M DeepSeek default), it would target
	// 1M instead of the per-session config (e.g. 200k GLM) → tiny reduction →
	// tokens immediately past the 200k threshold → infinite compression.
	// Fix: create a fresh phase1Manager from the per-session config, unless the
	// caller injected a custom ContextManager (tests, manual compress).
	var sessionCM ContextManager
	if s.cfg.ContextManager != nil {
		// Check if the CM's config matches the per-session config.
		// If not, create a new one. This preserves test mocks that implement
		// ContextManager directly (e.g. mockCompressor in integration tests).
		if p1, ok := s.cfg.ContextManager.(*phase1Manager); ok && s.cfg.ContextManagerConfig != nil {
			if p1.config != s.cfg.ContextManagerConfig {
				// Shared manager with different config → create per-session copy
				sessionCM = newPhase1Manager(s.cfg.ContextManagerConfig)
			} else {
				sessionCM = s.cfg.ContextManager
			}
		} else {
			// Non-phase1Manager (test mock, noopManager, etc.) → use as-is
			sessionCM = s.cfg.ContextManager
		}
	} else if s.cfg.ContextManagerConfig != nil {
		sessionCM = newPhase1Manager(s.cfg.ContextManagerConfig)
	}
	if sessionCM == nil {
		log.Ctx(ctx).Warn("No ContextManager available for compression")
		if s.structuredProgress != nil {
			s.progressMu.Lock()
			s.structuredProgress.Phase = PhaseThinking
			s.progressMu.Unlock()
		}
		return nil
	}

	// --- Memory system integration: PreCompress (BACKGROUND) ---
	// Extracts memories from the messages about to be compressed. Runs ASYNC
	// on a snapshot — its LLM calls must NOT block the compression path
	// (2026-09-02 incident: Pre 2m51s + Post 8m32s blocked the turn for 11m23s
	// while the compression itself took only 75s).
	//
	// PreserveHints were never consumed by ApplyCompress (dead wiring — the
	// CompressPipelineParams field is removed); the SkipCompress field is
	// deleted from PreCompressResult (the hooks are async — they cannot block
	// the compression path, and the only provider never set it).
	if mem, ok := s.cfg.Memory.(memory.CompressionAware); ok && mem != nil {
		// Shallow-copy the snapshot: the messages slice is swapped by the
		// compression below while the hook is still reading it.
		snapshot := make([]llm.ChatMessage, len(s.messages))
		copy(snapshot, s.messages)
		chatID := s.cfg.ChatID
		client, model := s.cfg.LLMClient, s.cfg.Model
		s.spawnBackground(ctx, "compress.preCompress", func(bgCtx context.Context) {
			preResult, err := mem.PreCompress(bgCtx, memory.PreCompressInput{
				MessagesToCompress: snapshot,
				SessionID:          chatID,
				LLMClient:          client,
				Model:              model,
			})
			if err != nil {
				log.Ctx(bgCtx).WithError(err).WithField("chat_id", chatID).Warn("PreCompress failed (background)")
				return
			}
			log.Ctx(bgCtx).WithFields(log.Fields{
				"chat_id":     chatID,
				"saved_count": preResult.SavedCount,
			}).Info("PreCompress: saved memories before compression (background)")
		})
	}

	pipelineResult, compressErr := ApplyCompress(ctx, CompressPipelineParams{
		CM:        sessionCM,
		Messages:  s.messages,
		LLMClient: s.cfg.LLMClient,
		Model:     s.cfg.Model,
		RealPromptTokens: func() int64 {
			// Real API prompt_tokens (maybeCompress's token source — the
			// tracker value THIS compression was triggered by). 0 = unknown →
			// flatten fallback (Never-Estimate-Tokens: never guess).
			if pt, _ := s.tokenTracker.GetPromptTokens(); pt > 0 {
				return pt
			}
			return 0
		}(),
		TokenTracker:   s.tokenTracker,
		Persistence:    s.persistence,
		AfterIteration: max(0, s.curIteration-1),
		OnCompaction: func(summary string, after int) {
			if s.cfg.OnCompaction != nil {
				s.cfg.OnCompaction(protocol.CompactionEvent{
					TurnID:         s.cfg.TurnID,
					AfterIteration: after,
					Content:        summary,
					Timestamp:      time.Now().Unix(),
				})
			}
		},
		OffloadStore:      s.cfg.OffloadStore,
		OffloadSessionKey: s.offloadSessionKey,
		OffloadOwnerKey:   s.sessionKey,
		MaskStore:         s.cfg.MaskStore,
		AccumulateUsage:   s.accumulateCompressUsage,
		SyncMessages:      s.syncMessages,
		Memory:            s.cfg.Memory,
		SessionID:         s.cfg.ChatID,
		CacheTools:        s.cfg.Tools,
		CacheSessionKey:   s.sessionKey,
		CacheTenantID:     s.cfg.TenantID,
		CachePermUsers:    s.cfg.PermUsers,
		CacheChannel:      s.cfg.Channel,
	})
	if compressErr != nil {
		log.Ctx(ctx).WithError(compressErr).Warn("Auto context compaction failed")
		if s.structuredProgress != nil {
			s.progressMu.Lock()
			s.structuredProgress.Phase = PhaseThinking
			s.progressMu.Unlock()
		}
		return compressErr
	}
	// Capture the pre-swap message count for the PostCompress hook's
	// RemovedMessageCount. The OLD code computed len(s.messages) - len(new)
	// AFTER the swap below — s.messages was already the new slice, so it
	// always evaluated to 0 (DB logs confirmed removed_msg_count=0 forever).
	preCount := len(s.messages)
	s.messages = pipelineResult.NewMessages
	s.lastCompressIter = s.compressAttempts
	s.validateInvariantsAt(ctx, "post_compress")

	// Measure the compressed context with the FULL message estimate (system +
	// summary + continuation + tail — everything the next LLM call sends).
	// This is the value that decides whether compression actually got us below
	// the trigger line, feeds the tracker/DB (so restart restores a realistic
	// count), and drives the post-compress safety check below.
	//
	// NOTE: pipelineResult.NewTokenCount (CompressedTokens) is the SUMMARY-only
	// estimate — it excludes the system prompt and the tail entirely. Using it
	// for the budget check was the root cause of the infinite-compression loop:
	// a compressed result of [huge system + 150 tail messages] always "passed"
	// while the real context stayed above the line, so compression re-fired
	// every 5 iterations forever (200k-context incident).
	postCompressTokens := estimateMessagesTokens(s.messages)

	// Update token usage estimate so progress events show reduced tokens
	// immediately instead of showing 0 (from ResetAfterCompress) or stale
	// pre-compress values until the next LLM API call.
	s.setTokenUsageAfterCompress(postCompressTokens)

	// Persist the post-compress estimate so that after a restart, the next Run
	// restores a realistic value instead of the pre-compress count. Without this,
	// ResetAfterCompress zeros the tracker, SaveState skips (no LLM call), and
	// the DB still holds the old large value → immediate re-compression on restart.
	if s.cfg.SaveContextTokens != nil && postCompressTokens > 0 {
		s.cfg.SaveContextTokens(postCompressTokens)
	}
	if s.cfg.SaveTokenState != nil && postCompressTokens > 0 {
		s.cfg.SaveTokenState(postCompressTokens, 0)
	}

	oldTokenCount := totalTokens

	// Emit PostCompact event (notification, non-blocking)
	if s.cfg.HookManager != nil {
		emitHookNotification(ctx, s.cfg.HookManager, &hooks.PostCompactEvent{
			BasePayload: hooks.BasePayload{
				SessionID: s.cfg.ChatID, Channel: s.cfg.Channel,
				SenderID: s.cfg.OriginUserID, ChatID: s.cfg.ChatID,
			},
			Trigger:              "token_limit",
			EstimatedTokensAfter: postCompressTokens,
		})
	}

	// --- Memory system integration: PostCompress (BACKGROUND) ---
	// Saves the compaction summary + updates the core summary via LLM. Runs
	// ASYNC on a snapshot — in the 2026-09-02 incident its updateCoreSummary
	// call queued 8m32s on the production cluster while the turn sat blocked
	// AFTER compression had already completed.
	if mem, ok := s.cfg.Memory.(memory.CompressionAware); ok && mem != nil {
		newMsgs := make([]llm.ChatMessage, len(pipelineResult.NewMessages))
		copy(newMsgs, pipelineResult.NewMessages)
		compactionSummary := ""
		for _, msg := range newMsgs {
			if msg.Role == "user" && strings.Contains(msg.Content, "[Compacted context]") {
				compactionSummary = msg.Content
				break
			}
		}
		removedCount := preCount - len(newMsgs)
		if removedCount < 0 {
			removedCount = 0
		}
		chatID := s.cfg.ChatID
		client, model := s.cfg.LLMClient, s.cfg.Model
		s.spawnBackground(ctx, "compress.postCompress", func(bgCtx context.Context) {
			// LLM client ownership: the memory provider (single-operator shared
			// instance) must use THIS session's client for the core-summary
			// update — never a shared mutable field (concurrent sessions'
			// ConsolidateTurn/PreCompress would overwrite it; 2026-09-02 incident:
			// a PostCompress landed on another session's model/endpoint).
			err := mem.PostCompress(bgCtx, memory.PostCompressInput{
				CompressedMessages:  newMsgs,
				CompactionSummary:   compactionSummary,
				RemovedMessageCount: removedCount,
				SessionID:           chatID,
				LLMClient:           client,
				Model:               model,
			})
			if err != nil {
				log.Ctx(bgCtx).WithError(err).WithField("chat_id", chatID).Warn("PostCompress failed (background)")
			}
		})
	}

	// M2 锁覆盖：Phase/HistoryCompacted/progressLines 更新与后台 SubAgent 回调的
	// notifyProgress（锁内 Clone）并发，写点持锁；notifyProgress 自身持锁在锁外。
	s.progressMu.Lock()
	if s.structuredProgress != nil {
		s.structuredProgress.Phase = PhaseThinking
		s.structuredProgress.HistoryCompacted = true
	}
	if s.autoNotify {
		for i := len(s.progressLines) - 1; i >= 0; i-- {
			if strings.Contains(s.progressLines[i], "正在压缩") {
				s.progressLines[i] = fmt.Sprintf("> ✅ 压缩完成: %d → %d tokens", oldTokenCount, postCompressTokens)
				break
			}
		}
	}
	s.progressMu.Unlock()
	if s.autoNotify {
		s.notifyProgress("")
	}
	// Reset HistoryCompacted after the notification is sent so subsequent
	// progress events don't repeatedly trigger CLI message rebuild.
	if s.structuredProgress != nil {
		s.progressMu.Lock()
		s.structuredProgress.HistoryCompacted = false
		s.progressMu.Unlock()
	}

	log.Ctx(ctx).WithFields(log.Fields{
		"new_tokens":          postCompressTokens,
		"summary_only_tokens": pipelineResult.NewTokenCount,
	}).Info("Auto context compaction completed")

	// 2026-12-04：压缩后 token 序列断代 ⇒ RL dump 切到下一个 trace 文件
	// （「一个 trace 一个文件」）。trace 号从 1 起，首次压缩后切到 2。
	s.advanceRLTrace(ctx)

	GlobalMetrics.CompressEvents.Add(1)
	GlobalMetrics.CompressTokensIn.Add(int64(oldTokenCount))
	GlobalMetrics.CompressTokensOut.Add(postCompressTokens)

	if oldTokenCount > 0 {
		reductionRate := 1.0 - float64(postCompressTokens)/float64(oldTokenCount)
		if reductionRate < 0.10 {
			log.Ctx(ctx).WithFields(log.Fields{
				"old_tokens": oldTokenCount,
				"new_tokens": postCompressTokens,
				"reduction":  fmt.Sprintf("%.1f%%", reductionRate*100),
			}).Warn("Compaction ineffective (reduction < 10%)")
		}
	}

	if hook := cm.SessionHook(); hook != nil {
		hook.AfterPersist(ctx, s.cfg.Session, pipelineResult.CompressOutput)
	}

	// Post-compression safety check: the compressed context (FULL estimate —
	// system + summary + tail, see postCompressTokens above) must fit below the
	// trigger line, otherwise the next iteration re-triggers compression and the
	// engine loops forever (each round burns a full-context compaction LLM call).
	//
	// Trigger-vs-measurement symmetry: maybeCompress triggers on REAL API
	// prompt_tokens >= threshold; here we verify the compressed output against
	// the same threshold with the full-message estimate. The old code compared
	// the SUMMARY-only estimate (CompressedTokens) which never exceeds the line
	// for any realistic summary — the truncation net never fired.
	//
	// The len(s.messages) > 10 guard is intentionally GONE: a compressed result
	// with few but HUGE messages (one giant tool result, a giant system prompt)
	// is exactly the case that needs truncation/abandonment. aggressiveTruncate
	// itself protects against over-truncation (conversationMsgs <= 6 → no-op).
	maxOutputTokens := s.cfg.MaxOutputTokens
	if maxOutputTokens <= 0 {
		maxOutputTokens = 32_768
	}
	promptBudget := maxTokens - maxOutputTokens
	if promptBudget <= 0 {
		promptBudget = maxTokens / 2
	}
	compressThreshold := 0.9
	if s.cfg.ContextManagerConfig != nil && s.cfg.ContextManagerConfig.CompressionThreshold > 0 {
		compressThreshold = s.cfg.ContextManagerConfig.CompressionThreshold
	}
	postCompressLimit := float64(promptBudget) * compressThreshold
	if postCompressTokens > int64(postCompressLimit) {
		log.Ctx(ctx).WithFields(log.Fields{
			"post_compress_tokens": postCompressTokens,
			"prompt_budget":        promptBudget,
			"threshold_limit":      int64(postCompressLimit),
			"msg_count":            len(s.messages),
		}).Warn("Compressed context still exceeds budget, applying aggressive truncation")
		truncated := s.aggressiveTruncate(ctx)
		stillOver := estimateMessagesTokens(s.messages) > int64(postCompressLimit)
		if truncated && !stillOver {
			// aggressiveTruncate already called ResetAfterCompress, zeroing
			// the tracker to no_data. Do NOT use local estimation for the tracker —
			// the next LLM API call will fill in the real value. Save 0 to clear
			// persisted state so restart doesn't see the stale post-compress count
			// and trigger re-compression.
			if s.cfg.SaveContextTokens != nil {
				s.cfg.SaveContextTokens(0)
			}
			if s.cfg.SaveTokenState != nil {
				s.cfg.SaveTokenState(0, 0)
			}
			s.compressWarning = "⚠️ 压缩后仍超限，已截断旧消息"
			s.notifyProgress("")
			return nil
		}
		// Truncation did not get us below the line (or there was nothing left to
		// truncate — few messages, giant system prompt / giant single messages).
		// This no longer DISABLES compression for the rest of the Run (2026-09-13:
		// the fuse is gone — it also blocked model-requested compactions). The
		// remaining safety is the 5-iteration auto cooldown plus the error-driven
		// forcible compression path (handleInputTooLong / context_window_exceeded);
		// a genuinely overflowing request is still compressed/truncated on demand.
		log.Ctx(ctx).WithFields(log.Fields{
			"chat_id":              s.cfg.ChatID,
			"turn_id":              s.cfg.TurnID,
			"post_compress_tokens": postCompressTokens,
			"post_truncate_tokens": estimateMessagesTokens(s.messages),
			"truncated":            truncated,
			"threshold_limit":      int64(postCompressLimit),
			"msg_count":            len(s.messages),
		}).Warn("post-compression (post-truncation) context still exceeds the trigger line — " +
			"the un-shrinkable part (system prompt + tools + recent tail) is large for this model's context budget. " +
			"Compression stays enabled (auto retry after the cooldown, plus error-driven forcible compression). " +
			"Consider raising max_context_tokens, lowering max_output_tokens, or shrinking the system prompt.")
		s.compressWarning = "⚠️ 压缩并截断后上下文仍超过触发线（不可压缩部分过大）。" +
			"建议增大 max_context、调小 max_output_tokens 或精简系统提示词。"
		s.notifyProgress("")
	}
	return nil
}

// aggressiveTruncate performs emergency context truncation when all compression
// retries have failed. It keeps system messages + the last few conversation
// turns, discarding everything in between. Returns true if truncation was applied.
func (s *runState) aggressiveTruncate(ctx context.Context) bool {
	const keepTailMessages = 6 // keep last 6 messages (~3 turns)
	msgs := s.messages
	if len(msgs) <= keepTailMessages+1 {
		// Already too few messages to truncate further
		return false
	}

	// Preserve exactly one system prompt; the runtime invariant requires one and
	// only one system-role message on every LLM call.
	var systemMsg llm.ChatMessage
	hasSystem := false
	var conversationMsgs []llm.ChatMessage
	for _, m := range msgs {
		if m.Role == "system" {
			if !hasSystem {
				systemMsg = m
				hasSystem = true
			}
		} else {
			conversationMsgs = append(conversationMsgs, m)
		}
	}

	if len(conversationMsgs) <= keepTailMessages {
		return false // nothing to truncate
	}

	if !hasSystem {
		return false
	}
	// Keep: one system prompt + persistent context notice + recent messages.
	tailMsgs := conversationMsgs[len(conversationMsgs)-keepTailMessages:]
	newMessages := make([]llm.ChatMessage, 0, 2+len(tailMsgs))
	newMessages = append(newMessages, systemMsg)

	// The notice is intentionally non-system so AppendPrune persists it in the
	// checkpoint and restart replay reconstructs the same active context.
	newMessages = append(newMessages, llm.ChatMessage{
		Role: "assistant",
		Content: "[System notice: Earlier conversation history was truncated due to context " +
			"window limits. Some earlier context may be lost. Continue from the " +
			"remaining conversation below.]",
	})
	newMessages = append(newMessages, tailMsgs...)

	oldCount := len(msgs)
	// Persist first so an append failure cannot leave memory ahead of the DB.
	if s.persistence != nil {
		if err := s.persistence.AppendPrune(newMessages, len(newMessages)); err != nil {
			log.Ctx(ctx).WithError(err).Error("Aggressive truncation history append failed")
			return false
		}
	}
	newMessages = s.syncMessages(newMessages)
	s.messages = newMessages

	// Reset token tracker so the next iteration gets fresh data from the API
	if s.tokenTracker != nil {
		s.tokenTracker.ResetAfterCompress()
	}

	log.Ctx(ctx).WithFields(log.Fields{
		"old_msg_count": oldCount,
		"new_msg_count": len(s.messages),
		"kept_tail":     keepTailMessages,
	}).Warn("Aggressive truncation applied")

	return true
}

// executeToolCalls runs all tool calls from the LLM response.
func (s *runState) executeToolCalls(ctx context.Context, response *llm.LLMResponse, iteration int) []toolExecResult {
	batch := s.initToolProgress(response, iteration)
	if s.loopDetected {
		// Duplicate iteration (see detectIterationLoop): replace the calls
		// with a fake "loop detected" tool result instead of executing them.
		s.fakeLoopToolResults(ctx, response, batch)
	} else {
		// Real execution resets the consecutive-interception counter: the
		// model broke out of its repeated pattern (even a slightly-different
		// call counts — the tool's own result feedback takes over from here).
		s.loopBreakCount = 0
		s.dispatchToolCalls(ctx, iteration, response.ToolCalls, batch)
	}
	s.snapshotCompletedIteration(iteration)
	return batch.results
}

// loopBreakerWarning is the tool-result content that replaces a duplicate
// tool call. The "Error:" prefix makes the web frontend render the tool row
// as failed (ConvertMessagesToHistory infers status from it when Detail is
// absent) — the call was rejected, not executed.
const loopBreakerWarning = "Error: ⚠️ LOOP DETECTED — this duplicate tool call was SKIPPED (not executed). " +
	"You are repeating the exact same action as the previous iteration (identical content and tool calls). " +
	"This will loop forever. If the previous tool call succeeded, the task is already done — stop calling the same tool. " +
	"If it failed, try a DIFFERENT approach. Do not repeat the same call."

// maxLoopBreaks is the consecutive-interception limit before the Run is
// force-terminated (turn-13 incident: 19 consecutive interceptions burned
// ~10 minutes until the user manually interrupted).
const maxLoopBreaks = 5

// fakeLoopToolResults replaces the duplicate tool calls of a loop-detected
// iteration with a synthetic error tool result. The result pairs with the
// assistant message's REAL tool_call_id, so SanitizeMessages keeps it and the
// LLM sees the warning on its next call.
//
// It must NEVER insert a user message: a synthetic user row is persisted with
// the turn's turn_id and the web frontend renders turns as (turnID, role)
// groups — the fake user row replaces the user's real message there.
func (s *runState) fakeLoopToolResults(ctx context.Context, response *llm.LLMResponse, batch *toolExecBatch) {
	s.loopDetected = false
	s.loopBreakCount++
	// 每次 LOOP 拦截都 dump 最近两个请求体（oldest=触发循环的请求,
	// newest=被拦截的请求——diff 看模型到底收到了什么、loop 警告是否在
	// prompt 里）。文件名含 sha 不互相覆盖。
	if paths := llm.DumpLoopBodies(fmt.Sprintf("iter%d_n%d", s.iterationNow(), s.loopBreakCount)); len(paths) > 0 {
		log.Ctx(ctx).WithField("dumped", paths).Warn("[LoopDump] loop 拦截触发请求体 dump")
	}
	const shortSummary = "Loop detected — duplicate call skipped"
	// Escalating warning: carries the interception count and an explicit
	// reference to the previous REAL execution. For the old⊂new FileReplace
	// pattern (turn-13 incident) the previous call already returned
	// "Successfully replaced + infinite-loop WARNING" — the model must treat
	// the task as DONE, not re-issue the identical call (each re-call that
	// slips past the byte-exact signature check re-executes and corrupts the
	// file with another duplicate insertion).
	warning := loopBreakerWarning
	if s.loopBreakCount > 1 {
		warning = fmt.Sprintf(
			"Error: ⚠️ LOOP DETECTED (interception #%d of %d before forced stop) — this duplicate tool call was SKIPPED (not executed). "+
				"You have now tried the EXACT same call %d times in a row. Look at the tool result of your FIRST attempt in this conversation: "+
				"if it succeeded, THE TASK IS ALREADY DONE — repeating the call will never produce a different outcome (for FileReplace, a succeeded edit means the file is already changed; a second identical call either fails with text-not-found or, worse, appends duplicate content forever). "+
				"If the first attempt failed, you MUST change your approach — adjust old_string to match the CURRENT file content, or use a different tool. "+
				"After %d total interceptions this run will be TERMINATED automatically.",
			s.loopBreakCount, maxLoopBreaks, s.loopBreakCount, maxLoopBreaks)
	}
	if s.loopBreakCount >= maxLoopBreaks {
		s.loopFatal = true
		warning = fmt.Sprintf(
			"Error: ⛔ LOOP TERMINATED — the exact same tool call was repeated %d times. This run is being force-stopped to prevent infinite token burn and file corruption (duplicate insertions).",
			s.loopBreakCount)
	}
	for idx, tc := range response.ToolCalls {
		batch.results[idx] = toolExecResult{
			content:    warning,
			llmContent: warning,
			result: &tools.ToolResult{
				IsError: true,
				Summary: shortSummary,
			},
		}
		// M2 锁覆盖：loop-breaker 的 ActiveTools/progressLines 标记与后台
		// SubAgent 回调的 notifyProgress 并发，写点持锁（notifyProgress 在锁外）。
		s.progressMu.Lock()
		if s.structuredProgress != nil && idx < len(s.structuredProgress.ActiveTools) {
			s.structuredProgress.ActiveTools[idx].Status = ToolError
			s.structuredProgress.ActiveTools[idx].Summary = shortSummary
		}
		if s.autoNotify {
			pi := batch.progressStartIdx + idx
			if pi < len(s.progressLines) {
				s.progressLines[pi] = fmt.Sprintf("> ❌ %s (loop detected, skipped)", formatToolProgress(tc.Name, tc.Arguments))
			}
		}
		s.progressMu.Unlock()
		log.Ctx(ctx).WithFields(log.Fields{
			"tool":       tc.Name,
			"id":         tc.ID,
			"iteration":  s.iterationNow(),
			"turn_id":    s.cfg.TurnID,
			"executed":   false,
			"loop_break": true,
		}).Info("Tool call skipped by loop breaker")
	}
	if s.autoNotify {
		s.notifyProgress("")
	}
}

// iterationNow returns the current structured-progress iteration number (0 if
// structured progress is not initialized).
func (s *runState) iterationNow() int {
	if s.structuredProgress != nil {
		return s.structuredProgress.Iteration
	}
	return 0
}

// processToolResults handles offload, OAuth, waiting user, and stale invalidation
// for tool execution results.
func (s *runState) processToolResults(ctx context.Context, response *llm.LLMResponse, execResults []toolExecResult) {
	// Count recall tool calls for metrics
	for idx2, tc := range response.ToolCalls {
		r := execResults[idx2]
		if r.err != nil {
			continue
		}
		switch tc.Name {
		case "offload_recall":
			var args struct {
				ID string `json:"id"`
			}
			if json.Unmarshal([]byte(tc.Arguments), &args) == nil && args.ID != "" {
				GlobalMetrics.RecordOffloadRecall(args.ID)
			} else {
				GlobalMetrics.OffloadedRecalls.Add(1)
			}
		case "recall_masked":
			var args struct {
				ID string `json:"id"`
			}
			if json.Unmarshal([]byte(tc.Arguments), &args) == nil && args.ID != "" {
				GlobalMetrics.RecordMaskedRecall(args.ID)
			} else {
				GlobalMetrics.MaskedRecalls.Add(1)
			}
		case "context_edit":
			GlobalMetrics.ContextEditEvents.Add(1)
		case "memory_write":
			GlobalMetrics.MemoryWrites.Add(1)
		case "Read":
			// Track reads of docs/agent/ knowledge files
			var args struct {
				Path string `json:"path"`
			}
			if json.Unmarshal([]byte(tc.Arguments), &args) == nil {
				if strings.HasPrefix(args.Path, "docs/agent/") || strings.Contains(args.Path, "/docs/agent/") {
					GlobalMetrics.DocsAgentReads.Add(1)
				}
			}
		}
	}

	// Process results in original order
	for idx, tc := range response.ToolCalls {
		r := execResults[idx]
		content := r.llmContent

		// Track whether any tool errored — iteration-loop detection skips the
		// warning when the previous iteration had a tool error (the model may
		// legitimately retry the same call after a transient failure).
		if r.err != nil {
			s.lastIterHadError = true
		}

		// Layer 1 Offload
		skipOffload := tc.Name == "offload_recall"
		if tc.Name == "Read" && readArgsHasOffsetOrLimit(tc.Arguments) {
			skipOffload = true
		}
		if s.cfg.OffloadStore != nil && r.err == nil && !skipOffload {
			offloadContent := content
			if r.result != nil && r.result.Summary != "" {
				offloadContent = r.result.Summary
			}
			offloaded, wasOffloaded := s.cfg.OffloadStore.MaybeOffload(ctx, s.offloadSessionKey, s.sessionKey, tc.Name, tc.Arguments, offloadContent, s.cfg.WorkspaceRoot, "", s.cfg.OriginUserID)
			if wasOffloaded {
				content = offloaded.Summary
				GlobalMetrics.OffloadEvents.Add(1)
				GlobalMetrics.OffloadedItems.Add(1)
				log.Ctx(ctx).WithFields(log.Fields{
					"tool":         tc.Name,
					"offload_id":   offloaded.ID,
					"tokens_saved": offloaded.TokenSize,
				}).Info("Tool result offloaded")
			}
		}

		// OAuth auto-trigger
		if r.err != nil && s.cfg.OAuthHandler != nil {
			if oauthContent, handled := s.cfg.OAuthHandler(ctx, tc, r.err); handled {
				content = oauthContent
				s.autoNotify = false
				if r.result != nil && r.result.WaitingUser {
					s.setWaitingUser(r.result.Summary, r.result.Metadata)
				}
			}
		}

		// Check sessionFinalSent
		if s.cfg.SessionFinalSentCallback != nil && s.cfg.SessionFinalSentCallback() {
			s.autoNotify = false
			s.progressMu.Lock()
			s.progressLines = nil
			s.progressMu.Unlock()
		}

		if r.result != nil && r.result.WaitingUser {
			s.setWaitingUser(r.result.Summary, r.result.Metadata)
		}
		if r.result != nil && r.result.StopAfterTool {
			s.stopAfterTool = true
			if r.result.Detail != "" {
				s.stopAfterToolReply = r.result.Detail
			}
		}

		// Agent-initiated compaction (compact_context tool, config
		// agent.allow_self_compact): the tool's CompactRequested flag makes the
		// next maybeCompress (start of the next iteration, before the LLM call)
		// run the compression regardless of the token threshold — the model
		// judged the context too large or a phase completed. Same WaitingUser
		// pattern: a control field consumed by the engine loop, never serialized
		// into the LLM context.
		if r.result != nil && r.result.CompactRequested {
			s.selfCompactRequested = true
		}

		toolMsg := llm.NewToolMessage(tc.Name, tc.ID, tc.Arguments, textutil.SanitizeText(content))
		if r.result != nil && r.result.Detail != "" {
			toolMsg.Detail = r.result.Detail
		}
		s.messages = s.syncMessages(append(s.messages, toolMsg))
	}

	// view_image tool: images cannot ride on tool messages (OpenAI tool role
	// is text-only). Collect the injections and append a follow-up USER
	// message carrying the stable markdown references — the only role
	// multimodal content parts can travel on. The LLM layer resolves the
	// references into base64 parts at request-build time (vision on) or
	// degrades them to placeholders (vision off).
	var pendingImages []tools.ImageInjection
	for _, r := range execResults {
		if r.result != nil {
			pendingImages = append(pendingImages, r.result.Images...)
		}
	}
	if len(pendingImages) > 0 {
		s.injectViewImages(ctx, pendingImages)
	}

	// Invalidate stale Read offloads in OffloadStore without mutating earlier
	// messages in-place (in-place PurgeStaleMessages rewrote older tool rows and
	// busted the LLM KV/radix prefix cache from that earlier tool call forward).
	if s.cfg.OffloadStore != nil {
		staleIDs := s.cfg.OffloadStore.InvalidateStaleReads(ctx, s.offloadSessionKey, s.cfg.WorkspaceRoot, "", s.cfg.OriginUserID)
		if len(staleIDs) > 0 {
			log.Ctx(ctx).WithFields(log.Fields{
				"stale_count": len(staleIDs),
				"stale_ids":   staleIDs,
			}).Info("Stale offloads detected and invalidated (prefix preserved)")
		}
	}

	// Do NOT mutate Turn 1's user message in-place with stripRenameHints() once
	// session_name is changed — rewriting message[1] mid-turn invalidates the
	// entire turn's KV prefix cache. The model already sees the config tool's
	// success result in the current iteration.
}

// systemReminderInsertEvery 是 reminder 的注入周期（**N2a 保持原样：10 轮**）。
//
// 为什么频率这次不动：御前 N2a 令只改落点（fake tool pair → 尾部内容拼接），
// 频率改动（1/10 → 每轮）单独走 N2b，必须先给出真 token 量化（字符→token 依据、
// 典型轮数、日增比例）。本次 commit 不碰这条常量与下面的谓词。
const systemReminderInsertEvery = 10

// shouldInsertSystemReminder 决定本轮（iteration）是否把 reminder 拼进 LLM 上下文。
//
// 规则（2026-10-28 御前定稿，G1，N2a 原样保留）：
//  1. **本次 Run 的第一轮必插** —— 引擎迭代号是 1 基，且 resume turn 从
//     iterStart+1 起（engine.go: `i := n + s.iterStart`），所以「第一轮」是
//     `iteration == iterStart + 1`，不是写死的 1。
//  2. 其后每 systemReminderInsertEvery（10）轮插一次：10、20、30…
//  3. **首轮与下一个 10k 相邻时，跳过那个 10k**（只有相邻才跳）。
//     例：iterStart=8 → 首轮 9，10 与 9 相邻 ⇒ 注入点 9、20；
//     iterStart=18 → 首轮 19，20 相邻 ⇒ 19、30；
//     iterStart=9 → 首轮正好是 10 ⇒ 重合只算一次，10、20。
//
// 为什么第 3 条必须存在：判据「任意相邻两轮不得同时注入」是硬不变量
// （2026-10-20 逐轮注入事故）。不跳的话，iterStart=8 会在 9、10 连续两轮各注入一次，
// 直接破这条不变量。
//
// 为什么不改口径成「首轮顺延到 20」之类：那会让「每 10 轮」在 resume 场景整体后移，
// 与主对话（iterStart=0）的节奏不一致；跳过相邻 10k 只影响一次、且不引入相位补丁。
//
// 为什么不是每轮插入：本谓词的历史理由（fake tool pair 让模型困惑）随 N2a 的落点
// 改造消失，但**频率本身是 N2b 的议题**（token 成本按轮次线性消耗，需先量化）。
// N2a 不动频率 ⇒ 这条谓词与常量原样保留，N2b 再单独裁决。
func shouldInsertSystemReminder(iteration, iterStart int) bool {
	first := iterStart + 1
	if iteration == first {
		return true
	}
	if iteration%systemReminderInsertEvery != 0 {
		return false
	}
	// 首轮与这个 10k 相邻 → 跳过它，保住「相邻两轮不同时注入」
	if iteration == first+1 {
		return false
	}
	return true
}

// buildSystemReminder 在**发起 LLM 请求之前**构建本轮要拼的 system reminder。
// 返回空串表示「无可注入内容」（如 messages 为空），调用方应完全不拼。
//
// 频率（N2a 保持原样）：只在 shouldInsertSystemReminder 为真的轮次构建
// （1、10、20…，resume 场景见该谓词），非插入轮完全不构建 —— 因此
// ListActiveFn（进程内 sync.Map 扫描，engine_wire.go:545 → interactive.go:3430）
// 只在插入轮被调用。频率改每轮属 N2b，需先给出 token 增量量化。
//
// 为什么是请求前构建：reminder 描述的是「这一轮请求发生时」的 cwd/todo/子代理
// 状态。旧实现把它挂在 postToolProcessing 上（第 i 轮工具执行完之后才构建），
// 于是第 i 轮请求用的是第 i-1 轮或空串 —— 结构性 off-by-one，首轮永远拿不到。
//
// 构建本身的 CPU 成本（BenchmarkBuildSystemReminder，10000 次）：P0（无子代理）
// p50≈2.5µs、P1（5 条子代理）p50≈4.3µs —— 与频率无关地属于「可忽略」档。
// ⚠️ 这只说明 CPU 开销，不说明 token 成本：reminder 每次注入都进 prompt
// （约 618 bytes / 406 runes），频率变更必须按 token 算，见 N2b。
func (s *runState) buildSystemReminder() string {
	var todoItems []TodoProgressItem
	if s.cfg.TodoManager != nil && s.todoKey() != "" {
		todoItems = s.cfg.TodoManager.GetTodoItems(s.todoKey())
	}

	// 当前 goal（如有 active goal 则注入）
	var goalInfo *protocol.GoalInfo
	if s.cfg.GoalManager != nil {
		goalInfo = s.cfg.GoalManager.GoalInfo(s.sessionKey)
	}

	// Get current CWD for system reminder
	var cwd string
	if s.cfg.Session != nil {
		cwd = s.cfg.Session.GetCurrentDir()
	}

	// Derive sessionName from chatID (format: workDir or workDir:name).
	// s.cfg.SessionName is set once at engine creation and becomes stale
	// when the user switches sessions; chatID always reflects the active one.
	sessionName := "default"
	if idx := strings.LastIndex(s.cfg.ChatID, ":"); idx > 0 {
		workDirPart := s.cfg.ChatID[:idx]
		if strings.HasPrefix(workDirPart, "/") || strings.HasPrefix(workDirPart, ".") || strings.HasPrefix(workDirPart, "~") {
			sessionName = s.cfg.ChatID[idx+1:]
		}
	}
	// Collect active SubAgent status for system reminder
	var subAgentStatuses []SubAgentStatus
	if s.cfg.InteractiveCallbacks != nil && s.cfg.InteractiveCallbacks.ListActiveFn != nil {
		subAgentStatuses = s.cfg.InteractiveCallbacks.ListActiveFn(s.cfg.Channel, s.cfg.ChatID)
	}

	// todosKnown：只有 manager 已接且 key 非空才算「可知」；否则 reminder 整段不输出
	// todo（而不是谎报 status="empty"，见 reminder.go 的 todosKnown 说明）。
	return BuildSystemReminder(s.messages, todoItems, s.cfg.TodoManager != nil && s.todoKey() != "", goalInfo, s.cfg.AgentID, cwd, sessionName, subAgentStatuses)
}

// postToolProcessing handles dynamic context injection, system reminder,
// session persistence, background task draining, and waiting user check.
// Returns a RunOutput if the loop should terminate, nil otherwise.
func (s *runState) postToolProcessing(ctx context.Context, response *llm.LLMResponse, iteration int) *RunOutput {
	// --- Dynamic Context injection (CWD change detection) ---
	s.dynamicInjector.InjectIfNeeded(s.messages)

	// --- Sync CWD to progress (may change via Cd or session directory reset) ---
	if s.structuredProgress != nil && s.cfg.Session != nil {
		// M2 锁覆盖：CWD 写与后台 SubAgent 回调的 notifyProgress 并发。
		s.progressMu.Lock()
		s.structuredProgress.CWD = s.cfg.Session.GetCurrentDir()
		s.progressMu.Unlock()
	}

	// --- System Reminder 已移走 ---
	// reminder 不再在这里构建：它现在是**请求前**按需构建的瞬态内容
	// （见 buildSystemReminder / llmMessages），不落任何字段、不进 s.messages。
	// 旧实现把构建放在这里（第 i 轮工具执行完之后）却供第 i 轮请求使用 ——
	// 结构性 off-by-one，首轮永远拿到空串。此处不得再恢复任何 reminder 构建。

	// --- Incremental session persistence ---
	var persistErr error
	if s.waitingUser {
		persistErr = s.persistence.IncrementalPersistAndAskQuestion(s.messages, s.waitingUserMetadata())
	} else {
		persistErr = s.persistence.IncrementalPersist(s.messages)
	}
	if persistErr != nil {
		out := s.buildOutput(&channel.OutboundMsg{Channel: s.cfg.Channel, ChatID: s.cfg.ChatID})
		out.Error = fmt.Errorf("append session history: %w", persistErr)
		return out
	}
	s.validateInvariantsAt(ctx, "post_persist")

	// --- Background notification draining (bg tasks + bg subagents) ---
	s.drainAndInjectBgNotifications(ctx, iteration)
	if s.persistenceErr != nil {
		out := s.buildOutput(&channel.OutboundMsg{Channel: s.cfg.Channel, ChatID: s.cfg.ChatID})
		out.Error = fmt.Errorf("append session history: %w", s.persistenceErr)
		return out
	}
	if s.waitingUser {
		log.Ctx(ctx).Info("Tool is waiting for user response, ending loop without additional reply")
		return s.buildOutput(&channel.OutboundMsg{
			Channel: s.cfg.Channel, ChatID: s.cfg.ChatID, ToolsUsed: s.toolsUsed,
			WaitingUser: true, Metadata: s.waitingUserMetadata(),
		})
	}
	if s.stopAfterTool {
		log.Ctx(ctx).Info("Tool requested hard pause (StopAfterTool, e.g. AskUser), ending turn safely")
		return s.buildOutput(&channel.OutboundMsg{
			Channel:   s.cfg.Channel,
			ChatID:    s.cfg.ChatID,
			Content:   s.stopAfterToolReply,
			ToolsUsed: s.toolsUsed,
		})
	}

	return nil
}

// injectViewImages appends the view_image tool's injections as a follow-up
// USER message carrying stable markdown references. User role is the only
// multimodal carrier (OpenAI tool messages are text-only) — the LLM layer
// (llm.parseMultimodalContent) resolves each ![label](/api/files/viewimg/...)
// reference into a base64 content part at request-build time when the model's
// manual vision switch is on; vision off degrades them to placeholders.
//
// The message is persisted through the normal session pipeline (turnID
// stamped, incremental watermark advanced) so later turns still see the image
// the model looked at. It is marked llm.ChatMessage.Internal: it lives in the
// LLM context but is NEVER rendered as user-visible history (it shares the
// triggering user message's turn_id, so a renderer that treated it as user
// input would REPLACE the user's own message — 2026-09-16 regression).
func (s *runState) injectViewImages(ctx context.Context, injections []tools.ImageInjection) {
	var b strings.Builder
	b.WriteString("📷 以下图片已通过 view_image 工具加载，可直接进行视觉分析：\n\n")
	for _, inj := range injections {
		fmt.Fprintf(&b, "![%s](%s)\n", inj.Label, inj.Ref)
	}
	msg := llm.NewUserMessage(b.String())
	msg.TurnID = s.cfg.TurnID
	// Internal：只给模型的载体 —— 必须留在 LLM 上下文（图片引用由
	// llm.parseMultimodalContent 在请求构建时解析），但**绝不渲染成用户消息**。
	// 它与触发它的用户消息共用同一个 turn_id，而渲染层每个 turn 只有一个 user
	// 槽位 ⇒ 不标记就会被当成"用户输入"顶掉用户真实消息（用户报告 2026-09-16：
	// 上传图片后自己的消息被换成注入文案、图片地址也从 uploads/… 变成 viewimg 副本）。
	msg.Internal = true
	// Do NOT call AppendMessages + MarkAllPersisted here! injectViewImages runs
	// inside processToolResults BEFORE postToolProcessing's IncrementalPersist.
	// Calling MarkAllPersisted(len(s.messages)) here would skip persisting the
	// preceding assistant(tool_calls) and tool result rows from this iteration.
	// Simply append msg to s.messages so IncrementalPersist persists the full
	// iteration batch (assistant + tool results + view_image carrier) atomically
	// in exact chronological order.
	s.messages = s.syncMessages(append(s.messages, msg))
	log.Ctx(ctx).WithFields(log.Fields{
		"images":    len(injections),
		"turn_id":   s.cfg.TurnID,
		"iteration": s.iterationNow(),
	}).Info("view_image: injected user message with image references")
}

func (s *runState) waitingUserMetadata() map[string]string {
	if s.waitingQuestion == "" && len(s.waitingMetadata) == 0 && s.cfg.SenderID == "" {
		return nil
	}
	metadata := make(map[string]string, len(s.waitingMetadata)+2)
	if s.cfg.SenderID != "" {
		metadata["sender_id"] = s.cfg.SenderID
	}
	if s.waitingQuestion != "" {
		metadata["ask_question"] = s.waitingQuestion
	}
	for key, value := range s.waitingMetadata {
		metadata[key] = value
	}
	return metadata
}

// drainAndInjectBgNotifications drains pending background notifications and
// injects them as synthetic tool-call/result pairs into the conversation.
// Cancel-aware: skips draining if ctx is cancelled (the cancel signal may have
// arrived during the LLM call; leaving notifications in bgRunPending lets
// handleCancelledRun record them before the cancel ack reaches the UI).
// Returns the count of successfully consumed notifications.
func (s *runState) drainAndInjectBgNotifications(ctx context.Context, iteration int) int {
	if s.cfg.DrainBgNotifications == nil || ctx.Err() != nil || s.persistenceErr != nil {
		return 0
	}
	pending := s.cfg.DrainBgNotifications()
	consumed := 0
	for i, notif := range pending {
		var err error
		switch n := notif.(type) {
		case *tools.BackgroundTask:
			err = s.injectBgTaskNotification(ctx, iteration, n)
		case *tools.InterruptedTaskNotice:
			err = s.injectInterruptedTaskNotification(ctx, iteration, n)
		case *tools.SubAgentBgNotify:
			err = s.injectSubAgentBgNotification(ctx, iteration, n)
		case *tools.CronFired:
			err = s.injectCronFiredNotification(ctx, iteration, n)
		case *tools.QueuedUserMessage:
			err = s.injectQueuedUserMessage(ctx, iteration, n)
		case *tools.StructuredNotice:
			err = s.injectStructuredNotice(ctx, iteration, n)
		case *tools.AsyncMessageNotification:
			// Async messages (peer/webhook/UI-action) were previously silently
			// consumed here (no case → err=nil → acknowledged + dropped) —
			// injectAsyncMessage's documented "busy: injected as synthetic
			// tool pair" contract was never wired in the Run drain. The user
			// interject (⚡ Web mode) routes through the same pipeline.
			if n.Source == tools.AsyncSourceUserInterrupt {
				err = s.injectUserInterruptNotification(ctx, iteration, n)
			} else {
				err = s.injectAsyncMessageNotification(ctx, iteration, n)
			}
		}
		if err != nil {
			// Interactive message drains are destructive and do not use the main
			// Agent's acknowledgement ledger. Unblock the remaining senders with
			// the same persistence error; background notifications stay unacked.
			for _, remaining := range pending[i+1:] {
				if queued, ok := remaining.(*tools.QueuedUserMessage); ok && queued.ReplyFn != nil {
					queued.ReplyFn(err)
				}
			}
			break
		}
		consumed++
		if s.cfg.AcknowledgeBgNotifications != nil {
			s.cfg.AcknowledgeBgNotifications(1)
		}
	}
	return consumed
}

// maybeContinueTurn is called when the LLM returns a text-only response
// that would normally end the turn. It fires the PreTurnEnd hook, giving
// handlers a chance to prevent turn end by injecting continuation content.
//
// IMPORTANT: bg notifications are NOT drained here. They are already drained
// in postToolProcessing (after each tool execution). Draining them again in
// maybeContinueTurn would force the agent to process notifications as
// synthetic tool results AFTER its final text reply — causing the agent to
// generate a spurious second response (e.g. "ok, looks like you pasted my
// previous reply") to a notification that should have been queued for the
// NEXT turn, not injected into the current one.
//
// Returns true if the turn should continue (hook injected continuation).
func (s *runState) maybeContinueTurn(ctx context.Context, response *llm.LLMResponse, iteration int) bool {
	if ctx.Err() != nil {
		return false
	}

	// Fire PreTurnEnd hook — plugins and future features (e.g. /goal) can
	// set Continue=true with a Reason to inject a synthetic tool result.
	if s.cfg.HookManager != nil {
		event := &hooks.PreTurnEndEvent{
			BasePayload: hooks.BasePayload{
				SessionID: s.cfg.ChatID, Channel: s.cfg.Channel,
				SenderID: s.cfg.OriginUserID, ChatID: s.cfg.ChatID,
			},
		}
		emitHookNotification(ctx, s.cfg.HookManager, event)
		if event.Continue && event.Reason != "" {
			s.recordAssistantMsg(ctx, response)
			_ = s.injectSyntheticToolPair(ctx, iteration,
				"pre_turn_end", fmt.Sprintf("pre_turn_end_%d", iteration),
				event.Reason, "pre_turn_end",
				"PreTurnEnd hook requested another turn",
				tools.EncodeSyntheticToolHints(tools.MessageHints("pre_turn_end", event.Reason)),
				0,
			)
			return true
		}
	}

	return false
}

// newSyntheticToolPair constructs a synthetic assistant(tool_calls) + tool-result
// message pair. The assistant message deliberately carries NO content — the tool
// name + tool result already express the full meaning, so a narrated assistant
// message ("A background task has completed. Let me check the result.") is pure
// token waste.
//
// This is the SINGLE construction point for all fake/synthetic tool pairs
// (background task, subagent, cron, delivered message, pre_turn_end,
// user_cancelled). Do NOT hand-roll assistant+tool pairs
// elsewhere — the offload / persistence / progress / cleanup behavior would
// silently diverge.
// ⛔ system_reminder 自 2026-10-30（N2）起**不再**走这里：它是尾部内容拼接，
// 不是消息对（见 llmMessages / appendReminderToTail）。
// 注入型（fake）工具的结果【不加任何"这不是你调用的工具"前缀】—— 用户 2026-09-17 决策：
// 「我们自己注入的不要告诉他别调用，否则他会以为这个是他自己调用的」。
//
// 实测证据：模型收到 "[AUTO-INJECTED NOTIFICATION — NOT A TOOL YOU CALLED] … 不要试图
// 再次调用它" 后，会在思考里写出「我注意到自己在反复误触一个不存在的工具」——反向暗示
// 凭空造出一个"不存在的工具"的焦虑，比不加提示更糟。
//
// 现在注入工具的结果就是一段普通 tool-result 文本（与 Shell/Read 的输出同形态），模型按
// 内容继续任务即可。真正由模型【主动调用】的工具（task_status / task_read / SubAgent
// inspect）仍带 tools.PollingHint —— 只有"它自己调用"的场景才需要劝导。
func newSyntheticToolPair(toolName, toolID, toolContent string) (llm.ChatMessage, llm.ChatMessage) {
	assistantMsg := llm.ChatMessage{
		Role: "assistant",
		ToolCalls: []llm.ToolCall{{
			ID:        toolID,
			Name:      toolName,
			Arguments: "{}", // must be valid JSON; empty string "" causes 400 on strict backends (e.g. SGLang)
		}},
	}
	toolMsg := llm.NewToolMessage(toolName, toolID, "{}", textutil.SanitizeText(toolContent))
	return assistantMsg, toolMsg
}

// injectSyntheticToolPair is the shared template for injecting a synthetic
// assistant tool-call + tool-result pair into the Run loop. All injectXxx
// helpers delegate to this function so that offload, persistence, and
// progress-notification logic is defined in exactly one place.
func (s *runState) injectSyntheticToolPair(
	ctx context.Context,
	iteration int,
	toolName, toolID, toolContent, progressLabel string,
	progressSummary, progressHints string,
	progressElapsed time.Duration,
) error {
	if s.persistenceErr != nil {
		return s.persistenceErr
	}

	content := toolContent
	if s.cfg.OffloadStore != nil {
		if offloaded, ok := s.cfg.OffloadStore.MaybeOffload(ctx, s.offloadSessionKey, s.sessionKey, toolName, "", content, s.cfg.WorkspaceRoot, "", s.cfg.OriginUserID); ok {
			content = offloaded.Summary
			GlobalMetrics.OffloadEvents.Add(1)
			GlobalMetrics.OffloadedItems.Add(1)
		}
	}

	assistantMsg, toolMsg := newSyntheticToolPair(toolName, toolID, content)
	assistantMsg.TurnID = s.cfg.TurnID
	// ⛔ 记录**归属迭代**（2026-10-03 根治）：这个 iteration 就是 live 渲染、
	// Fix A 落库（AppendIterationTool）所用的同一迭代号 —— 把它随消息行持久化，
	// 读取路径（投影合并）就不再用时间戳猜（同秒并列/时区/回落方向都会错位）。
	assistantMsg.Iteration = iteration
	toolMsg.Iteration = iteration

	// Flush any unpersisted messages (e.g. assistant reply recorded in
	// maybeContinueTurn right before this synthetic continuation pair) BEFORE
	// appending the synthetic pair directly and advancing the watermark.
	if s.persistence != nil {
		if err := s.persistence.IncrementalPersist(s.messages); err != nil {
			s.persistenceErr = fmt.Errorf("persist pending messages before synthetic tool pair: %w", err)
			return s.persistenceErr
		}
	}

	if s.cfg.Session != nil {
		historyIDs, err := s.cfg.Session.AppendMessages([]llm.ChatMessage{assistantMsg, toolMsg})
		if err != nil {
			s.persistenceErr = fmt.Errorf("persist synthetic tool pair: %w", err)
			return s.persistenceErr
		}
		assistantMsg.ID = historyIDs[0]
		toolMsg.ID = historyIDs[1]
	}
	s.messages = s.syncMessages(append(s.messages, assistantMsg, toolMsg))
	if s.cfg.Session != nil && s.persistence != nil {
		s.persistence.MarkAllPersisted(len(s.messages))
	}

	if s.structuredProgress != nil {
		// M2 锁覆盖：CompletedTools append 与后台 SubAgent 回调的 notifyProgress
		// （锁内 Clone）并发，写点持锁；notifyProgress 自身持锁留在临界区外。
		s.progressMu.Lock()
		s.structuredProgress.CompletedTools = append(s.structuredProgress.CompletedTools, ToolProgress{
			Name:      toolName,
			Label:     progressLabel,
			Status:    ToolDone,
			Summary:   progressSummary,
			Detail:    content,
			ToolHints: progressHints,
			Elapsed:   progressElapsed,
			Iteration: iteration,
			// 合成工具也要带 CallID：CoT/前端的 START↔RESULT 配对靠它，
			// 缺了会让 RESULT 成为孤儿（平台多数一次「Called tools N times」）。
			CallID: toolID,
		})
		s.progressMu.Unlock()
		if s.autoNotify {
			s.notifyProgress("")
		}
		// 把工具补写进【已落盘】的迭代记录（2026-09-30 修复：注入发生在迭代
		// 快照落库之后——内存 CompletedTools 马上被 beginIteration 清空，快照
		// 永远看不到它 ⇒ 刷新/切会话后前端再也渲染不出这个工具）。
		s.persistSyntheticToolToHistory(ctx, iteration, IterationToolSnapshot{
			Name:      toolName,
			Label:     progressLabel,
			Status:    string(ToolDone),
			ElapsedMS: progressElapsed.Milliseconds(),
			Summary:   progressSummary,
			Detail:    content,
			ToolHints: progressHints,
		})
	}
	return nil
}

// persistSyntheticToolToHistory 把刚注入的合成工具追加进 iteration_history 中
// 【已落盘】的 (turn, iteration) 记录的 tools JSON 数组尾部（存储实现见
// sqlite.SessionService.AppendIterationTool）。调用点：injectSyntheticToolPair。
//
// 互斥契约（永不双写）：
//   - 记录存在 = 该迭代已快照（注入发生在快照之后是两条注入路径的固定顺序：
//     handleFinalResponse → snapshotCompletedIteration → maybeContinueTurn；
//     executeToolCalls → snapshotCompletedIteration → postToolProcessing → drain）。
//     本方法直接 UPDATE 追加；而 CompletedTools 马上被 beginIteration 清空，
//     后续快照不会再次写入它。
//   - 记录不存在 = 该迭代快照尚未写（如 Run 启动前的 drain）——工具仍在
//     CompletedTools 里，将由下一次 snapshotCompletedIteration 自然写入；
//     found=false 静默跳过，绝不能 Insert（会绕过快照的单写路径）。
//
// 失败只 Warn：注入本身已完成（消息对已落库、LLM 上下文已更新），丢的只是
// 「刷新后的展示」，不值得让整个 turn 失败。
func (s *runState) persistSyntheticToolToHistory(ctx context.Context, iteration int, snap IterationToolSnapshot) {
	// Session 解析与 writeIterationHistory 同源：persistence.session 优先
	// （正常 Run），cfg.Session 兜底（SubAgent）；都没有则无持久化，直接返回。
	var appendFn func(turnID uint64, iteration int, toolJSON string) (bool, error)
	if s.persistence != nil && s.persistence.session != nil {
		appendFn = s.persistence.session.AppendIterationTool
	} else if s.cfg.Session != nil {
		appendFn = s.cfg.Session.AppendIterationTool
	} else {
		return
	}
	var turnID uint64
	if s.structuredProgress != nil {
		turnID = s.structuredProgress.TurnID
	}
	toolJSON, err := json.Marshal(snap)
	if err != nil {
		log.Ctx(ctx).WithError(err).WithField("tool", snap.Name).Warn("persist synthetic tool: marshal snapshot failed")
		return
	}
	if _, err := appendFn(turnID, iteration, string(toolJSON)); err != nil {
		log.Ctx(ctx).WithError(err).WithFields(log.Fields{
			"turn_id":   turnID,
			"iteration": iteration,
			"tool":      snap.Name,
		}).Warn("persist synthetic tool to iteration_history failed")
	}
}

// injectBgTaskNotification injects a bg task completion as a synthetic tool call/result pair.
func (s *runState) injectBgTaskNotification(ctx context.Context, iteration int, bgTask *tools.BackgroundTask) error {
	content := tools.FormatBgTaskCompletion(bgTask, "")
	var elapsed time.Duration
	if bgTask.FinishedAt != nil {
		elapsed = bgTask.FinishedAt.Sub(bgTask.StartedAt)
	}
	err := s.injectSyntheticToolPair(ctx, iteration,
		"background_task_result", "bg_"+bgTask.ID,
		content, fmt.Sprintf("bg:%s", bgTask.ID),
		fmt.Sprintf("背景任务 %s · %s", bgTask.ID, bgTask.Status),
		tools.EncodeSyntheticToolHints(tools.BgTaskHints(bgTask)),
		elapsed,
	)
	if err == nil {
		log.Ctx(ctx).WithField("task_id", bgTask.ID).Info("Injected bg task completion into Run loop")
	}
	return err
}

func (s *runState) injectInterruptedTaskNotification(ctx context.Context, iteration int, n *tools.InterruptedTaskNotice) error {
	if n == nil {
		return nil
	}
	content := n.FormatNotification()
	err := s.injectSyntheticToolPair(ctx, iteration,
		"background_task_result", "bg_"+n.Record.ID,
		content, fmt.Sprintf("bg:%s", n.Record.ID),
		fmt.Sprintf("后台任务 %s · interrupted", n.Record.ID),
		tools.EncodeSyntheticToolHints(tools.InterruptedTaskHints(n)),
		0,
	)
	if err == nil {
		log.Ctx(ctx).WithField("task_id", n.Record.ID).Info("Injected restart-interrupted task notification into Run loop")
	}
	return err
}

// injectSubAgentBgNotification injects a bg subagent notification as a synthetic tool call/result pair.
// Progress notifications are dropped entirely — they would pollute the parent's TUI and waste LLM tokens.
// Only completed notifications are injected (as tool messages) and shown in the TUI progress block.
func (s *runState) injectSubAgentBgNotification(ctx context.Context, iteration int, n *tools.SubAgentBgNotify) error {
	if n.Type == tools.SubAgentBgNotifyProgress {
		log.Ctx(ctx).WithFields(log.Fields{
			"role":     n.Role,
			"instance": n.Instance,
		}).Debug("Dropping bg subagent progress notification in Run loop")
		return nil
	}
	toolName := "bg_subagent_" + string(n.Type)
	toolID := fmt.Sprintf("bgsub_%s_%s", n.Role, n.Instance)
	content := tools.FormatSubAgentBgNotify(n)
	err := s.injectSyntheticToolPair(ctx, iteration,
		toolName, toolID,
		content, fmt.Sprintf("bgsub:%s/%s", n.Role, n.Instance),
		fmt.Sprintf("子代理 %s/%s 已完成", n.Role, n.Instance),
		tools.EncodeSyntheticToolHints(tools.SubAgentHints(n)),
		n.Elapsed,
	)
	if err == nil {
		log.Ctx(ctx).WithFields(log.Fields{
			"role":     n.Role,
			"instance": n.Instance,
			"type":     n.Type,
		}).Info("Injected bg subagent notification into Run loop")
	}
	return err
}

// injectCronFiredNotification injects a cron fired notification as a synthetic tool call/result pair.
// Cron messages are injected as tool results so the LLM can act on them during the current Run.
func (s *runState) injectCronFiredNotification(ctx context.Context, iteration int, c *tools.CronFired) error {
	content := fmt.Sprintf("⏰ A scheduled cron job has fired.\n\nMessage: %s", c.Message)
	toolID := "cron_" + c.SessionKey()
	err := s.injectSyntheticToolPair(ctx, iteration,
		"cron_fired", toolID,
		content, "cron",
		"定时任务已触发",
		tools.EncodeSyntheticToolHints(tools.MessageHints("cron", c.Message)),
		0,
	)
	if err == nil {
		log.Ctx(ctx).WithField("session_key", c.SessionKey()).Info("Injected cron fired notification into Run loop")
	}
	return err
}

// injectUserInterruptNotification injects a ⚡ user interject into the ACTIVE
// turn as a synthetic tool result (user_interrupt). The agent sees it at the
// next tool boundary / iteration start — the run is NOT interrupted, no new
// turn is started, no user message row is created. This is the Web ⚡ mode:
// "say something to the agent right now without stopping it".
//
// The content explicitly instructs the model to continue its current task —
// the interject is additional context, not a direction change.
// localizeUploadRefsInToolMessages rewrites upload image references stored in
// tool-role messages into "[image alt=… local=…]" captions.
//
// Tool content is text-only for every provider, so the model cannot receive the
// pixels of an image that was pasted into a tool result — the useful thing it can
// have is the file path. A same-origin "/api/files/download?key=…" reference is
// unusable there (no host/port, session cookie required), which is exactly what
// the model copied and failed on twice (P0 user report 2026-11-27).
func localizeUploadRefsInToolMessages(history []llm.ChatMessage) {
	for i := range history {
		if history[i].Role != "tool" {
			continue
		}
		if localized := tools.LocalizeUploadImageRefs(history[i].Content); localized != history[i].Content {
			history[i].Content = localized
		}
	}
}

func (s *runState) injectUserInterruptNotification(ctx context.Context, iteration int, n *tools.AsyncMessageNotification) error {
	// Tool-role content is NEVER multimodal-parsed (only "user" messages are), so
	// an image reference inside an interject would reach the model raw. Localize
	// upload references into "[image alt=… local=…]" — a path the model can hand
	// to view_image/Read, instead of a web URL it cannot resolve
	// (P0 user report 2026-11-27).
	interject := tools.LocalizeUploadImageRefs(n.Content)
	content := fmt.Sprintf("💬 [用户插话 — 无需停止当前任务]\n\n%s\n\n请继续当前任务；如果这条插话需要回应，在完成当前步骤后顺带回答即可。", interject)
	toolID := fmt.Sprintf("user_interrupt_%d", time.Now().UnixNano())
	log.Ctx(ctx).WithFields(log.Fields{
		"raw_content_len":       len(n.Content),
		"formatted_content_len": len(content),
		"iteration":             iteration,
	}).Info("injectUserInterruptNotification: about to inject interject")
	err := s.injectSyntheticToolPair(ctx, iteration,
		"user_interrupt", toolID,
		content, "💬 插话",
		"用户插话（未打断当前任务）",
		tools.EncodeSyntheticToolHints(tools.MessageHints("interrupt", n.Content)),
		0,
	)
	if err == nil {
		log.Ctx(ctx).WithFields(log.Fields{
			"content_len": len(content),
			"tool_id":     toolID,
			"iteration":   iteration,
		}).Info("Injected user interject into active Run loop")
	}
	return err
}

// injectAsyncMessageNotification injects a peer/webhook/UI-action async message
// into the active Run as a synthetic tool result (async_message). This fixes
// the long-standing gap where these notifications were consumed by the Run
// drain without a matching switch case — silently acknowledged and dropped.
func (s *runState) injectAsyncMessageNotification(ctx context.Context, iteration int, n *tools.AsyncMessageNotification) error {
	toolID := fmt.Sprintf("async_%d", time.Now().UnixNano())
	err := s.injectSyntheticToolPair(ctx, iteration,
		"async_message", toolID,
		n.Content, "async:"+n.Source,
		"收到异步消息："+n.Source,
		tools.EncodeSyntheticToolHints(tools.MessageHints("async", n.Content)),
		0,
	)
	if err == nil {
		log.Ctx(ctx).WithFields(log.Fields{
			"source":      n.Source,
			"content_len": len(n.Content),
			"iteration":   iteration,
		}).Info("Injected async message into Run loop")
	}
	return err
}

// injectQueuedUserMessage injects a user message that was delivered while the SubAgent
// was running. The message is injected as a synthetic tool call/result pair so the
// SubAgent sees it between iterations. ReplyFn is called after injection to notify
// the sender of success. The message content explicitly tells the SubAgent the delivery
// was successful.
// deliveredMessageContent renders the synthetic tool result for a queued
// delivery. Automated events (cron / background task) belong to THIS session —
// the creator of the task — so they must never be described as a message from
// the parent agent: that mistook an owner's own task result for a parent forward.
func deliveredMessageContent(origin, body string) string {
	switch origin {
	case triggerSourceBackgroundTask:
		return fmt.Sprintf("📬 [系统通知] 你创建的后台任务已完成（本会话自己的任务，不是父 agent 转发）：\n\n%s\n\n✅ 已送达，无需回复确认。", body)
	case triggerSourceCron:
		return fmt.Sprintf("📬 [系统通知] 你的定时任务已触发：\n\n%s\n\n✅ 已送达，无需回复确认。", body)
	case triggerSourceStructured:
		// 卡片交互回执：用户在看板上处理了**这张卡**（往往就是本会话发的）。
		// 绝不能写成「来自主 agent 的消息」—— 那会让子代理以为是父级派单，
		// 转而去复述/汇报，而不是按回执继续干活。
		return fmt.Sprintf("📬 [卡片交互回执] 用户处理了你发出的卡片（本会话自己的回执，不是父 agent 转发）：\n\n%s\n\n✅ 已送达，无需回复确认。", body)
	default:
		return fmt.Sprintf("📬 [消息已送达确认] 你收到了一条来自主 agent 的消息：\n\n%s\n\n✅ 此消息已成功送达，无需回复确认。", body)
	}
}

func (s *runState) injectQueuedUserMessage(ctx context.Context, iteration int, m *tools.QueuedUserMessage) error {
	toolName := "delivered_message"
	toolID := fmt.Sprintf("delivered_%d_%d", iteration, time.Now().UnixNano())
	content := deliveredMessageContent(m.Origin, m.Content)

	err := s.injectSyntheticToolPair(ctx, iteration,
		toolName, toolID,
		content, "delivered_message",
		"已向子代理送达消息",
		tools.EncodeSyntheticToolHints(tools.MessageHints("delivered", m.Content)),
		0,
	)

	if err == nil {
		log.Ctx(ctx).WithFields(log.Fields{
			"content_len": len(m.Content),
			"iteration":   iteration,
		}).Info("Injected queued user message into SubAgent Run loop")
	}

	if m.ReplyFn != nil {
		m.ReplyFn(err)
	}
	return err
}

// injectStructuredNotice injects a structured message (answer/decision/plain
// interject) that was queued in the session priority queue while a turn was
// running. Injected at an iteration boundary as a synthetic tool result so the
// current tool call is never interrupted (sendmessage-structured §9.1/§9.2).
func (s *runState) injectStructuredNotice(ctx context.Context, iteration int, n *tools.StructuredNotice) error {
	toolName := "structured_message"
	toolID := fmt.Sprintf("structured_%d_%d", iteration, time.Now().UnixNano())
	label := structuredNoticeLabel(n.Kind)
	content := structuredNoticeContent(n)

	err := s.injectSyntheticToolPair(ctx, iteration,
		toolName, toolID,
		content, toolName,
		label,
		tools.EncodeSyntheticToolHints(tools.MessageHints("structured", n.Kind)),
		0,
	)
	if err == nil {
		log.Ctx(ctx).WithFields(log.Fields{
			"kind":           n.Kind,
			"correlation_id": n.CorrelationID,
			"content_len":    len(n.Content),
			"iteration":      iteration,
		}).Info("Injected structured message at iteration boundary")
	}
	return err
}

// structuredNoticeLabel 是工具进度/前端 pill 上显示的短标题。
func structuredNoticeLabel(kind string) string {
	switch kind {
	case "answer":
		return "用户回答了你的问题"
	case "decision":
		return "用户已批复"
	}
	return "结构化消息（" + kind + "）"
}

// structuredNoticeHeader 是注入正文的标题行（模型可见）。
//
// 模型看到的是一段独立的工具结果：除了正文，它只有这一行能判断「这是对什么的回应」。
// 所以标题必须点明「下面是原问题/原卡片」——正文由 serverapp.userNoticeResolutionText
// 生成，内含卡片原文、问题与用户所选 label。
func structuredNoticeHeader(kind string) string {
	switch kind {
	case "answer":
		return "用户回答了你的问题（下面是原问题与用户所选答案，以此为准）"
	case "decision":
		return "用户已批复（下面是原卡片与批复结论，以此为准）"
	}
	return "结构化消息（" + kind + "）"
}

// structuredNoticeContent 渲染注入给模型的回执正文。
//
// ⛔ 绝不出现 `correlation=ask-…` 这类内部 id：模型没有别的信息去解释它，
// 只会把它当成噪声（2026-12-02 用户实测：agent 收到的消息里只有
// `📨 [用户回答了你的问题] correlation=ask-…` + 一句选项标签，完全不知道在答哪张卡）。
// 可追溯性靠日志里的 correlation_id 字段，不靠模型上下文。
func structuredNoticeContent(n *tools.StructuredNotice) string {
	return fmt.Sprintf("📨 [%s]\n\n%s", structuredNoticeHeader(n.Kind), n.Content)
}

// (buildMaxIterOutput removed with max_iterations: the main loop has no iteration cap.)
