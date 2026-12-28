package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"xbot/internal/sessionaddr"

	"xbot/bus"
	channelpkg "xbot/channel"
	"xbot/clipanic"
	"xbot/llm"
	log "xbot/logger"
	"xbot/protocol"
	"xbot/session"
	"xbot/storage/common"
	"xbot/tools"
)

// bgSessionCtxKey is a context value marker for background interactive session contexts.
// When present, it indicates the context belongs to a bg session (not a per-request ctx).
// Nested bg subagents detect this marker to derive from their parent session's lifecycle
// instead of the Agent-level ctx, ensuring they never outlive their direct parent.
type bgSessionCtxKey struct{}

// bgParentKey stores the parent session's interactiveSubAgents map key,
// enabling cascade cleanup when a parent session is unloaded or cancelled.
type bgParentKey struct{}

// pendingUserMsg represents a message queued for delivery to a running SubAgent.
// The sender blocks on replyCh until the message is successfully injected into
// the SubAgent's Run loop (via DrainBgNotifications). A nil error means success.
type pendingUserMsg struct {
	content   string
	origin    string     // trigger_source of the delivered event ("" = explicit human/parent message)
	replyCh   chan error // buffered(1): nil on success, error on failure
	automatic bool       // owned task/cron event; not an explicit user/parent request
}

// interactiveAgent 封装一个 interactive SubAgent 会话。
// 存储在 parent Agent 的 interactiveSubAgents map 中。
type interactiveAgent struct {
	roleName         string                        // 角色名
	instance         string                        // instance ID
	groupID          string                        // 所属群聊 ID（如 "group:g1"，空=不属于群聊）
	callChain        []string                      // 调用链快照（用于异步 send/resume 维持 MaxSubAgentDepth 深度约束）
	messages         []llm.ChatMessage             // 累积的对话历史（不含 system prompt）
	iterationHistory []IterationSnapshot           // 最近迭代快照，供 inspect/tail 使用
	mu               sync.Mutex                    // 保护会话状态并发访问
	systemPrompt     llm.ChatMessage               // spawn 时的 system prompt（保持一致性，后续 send 不重建）
	cfg              *RunConfig                    // RunConfig 模板（Messages=nil，复用于 send/unload）
	lastUsed         time.Time                     // 最后访问时间，用于 TTL 清理
	running          bool                          // 当前是否有 Run 在执行
	background       bool                          // 是否后台模式
	cancelCurrent    context.CancelFunc            // 当前运行的取消函数（nil = idle）
	interrupted      bool                          // set by InterruptInteractiveSession, read by goroutine to skip destroy
	parentKey        string                        // parent session key (for cascade cleanup on unload/cancel)
	lastError        string                        // 最近一次错误
	lastReply        string                        // 最近一次回复摘要
	task             string                        // one-shot subagent 的任务描述（交互式为空）
	promptTokens     int64                         // last known prompt token count (for TUI status bar)
	completionTokens int64                         // last known completion token count (for TUI status bar)
	pendingMessages  []pendingUserMsg              // messages queued while Run is in progress
	subID            string                        // subscription ID for TUI status bar display
	bgTask           *tools.SubAgentTask           // waitable background task (registered on background spawn) — closed on ALL completion paths
	replyWaiters     []chan interactiveTurnOutcome // synchronous reply waiters registered by wait_reply callers

	// userInputJoined 标记**本轮 Run 期间**有 pendingMessages 被 drain 注入 ——
	// 也就是「有人主动给这个会话发了消息」。cron turn 的抑制据此 fail-open：
	// 纯 cron 的 turn 不通知父会话；但一旦有真实用户输入并进了这一轮，必须照常
	// 发 Completed，否则用户那次派单就没有完成回执（2026-11-12 lead 口径）。
	// 每轮 turn 开始时清零（SendToInteractiveSession）。
	userInputJoined atomic.Bool

	// destroyed 是**会话墓碑**：destroyInteractiveSession 在动任何资源（关库、
	// 删文件、删租户行）之前用 CAS 置位，之后所有取用路径都必须先看它。
	//
	// 为什么必须存在（2026-10-22 05:26 生产 panic，exit status 2）：
	// TTL 清理销毁会话库的同时，并发路径（消息投递 / restore / 后台通知）还能
	// 通过 stale 引用拿到这个会话，然后对着**已经 close 掉的库**继续跑 turn、
	// 甚至把刚删掉的库文件重新 open 出来（日志签名：close 之后紧跟
	// "WAL state ... where=open"）。原子墓碑 + 全路径检查把这条竞态窗口关死：
	//   - 赢下 CAS 的调用者独占销毁权（幂等，绝不二次 close / 二次 DeleteTenant）；
	//   - 读路径看到墓碑就返回明确错误（"session was destroyed"），不再往下用库。
	destroyed atomic.Bool

	// userCtx 是会话的**用户身份快照**（spawn 时从父 ctx 捕获）。交互式会话的
	// Run ctx 从 agentCtx 派生（跨请求存活），不携带 UserContext —— 嵌套 spawn
	//（SubAgent 工具）因此拿到 nil 接收者而 panic（生产 cli-panic.log 50/50，
	// 2026-09-17 起，2026-09-30 根治）。所有 Run ctx 派生（bg/续跑）从这里
	// 重新携带；fg 首跑派生自 subCtx 天然携带。等级查表（tier_* 配置）与主会话
	// 模型回落都以它为前提 —— buildSubAgentRunConfig 对 nil 显式报错。
	userCtx *UserContext
}

type interactiveTurnOutcome struct {
	reply string
	err   error
}

func (ia *interactiveAgent) addReplyWaiter() (<-chan interactiveTurnOutcome, func()) {
	ch := make(chan interactiveTurnOutcome, 1)
	ia.mu.Lock()
	ia.replyWaiters = append(ia.replyWaiters, ch)
	ia.mu.Unlock()
	cleanup := func() {
		ia.mu.Lock()
		defer ia.mu.Unlock()
		for i, w := range ia.replyWaiters {
			if w == ch {
				ia.replyWaiters = append(ia.replyWaiters[:i], ia.replyWaiters[i+1:]...)
				break
			}
		}
	}
	return ch, cleanup
}

func notifyReplyWaiters(waiters []chan interactiveTurnOutcome, reply string, err error) {
	outcome := interactiveTurnOutcome{reply: reply, err: err}
	for _, ch := range waiters {
		select {
		case ch <- outcome:
		default:
		}
	}
}

// drainPendingMessages drains all pending user messages queued while the SubAgent
// was running. Called by the DrainBgNotifications callback in the SubAgent's Run loop
// to inject queued messages as synthetic tool call/result pairs.
// Returns a slice of pendingUserMsg that were drained (callers inject them).
// Thread-safe: acquires ia.mu.
func (ia *interactiveAgent) drainPendingMessages() []pendingUserMsg {
	ia.mu.Lock()
	defer ia.mu.Unlock()
	if len(ia.pendingMessages) == 0 {
		return nil
	}
	msgs := ia.pendingMessages
	ia.pendingMessages = nil
	return msgs
}

// wirePendingMessageDrain returns a DrainBgNotifications callback that drains
// pending user messages from the interactiveAgent and converts them to
// QueuedUserMessage notifications for injection by the Run loop.
func (ia *interactiveAgent) wirePendingMessageDrain(sessionKey string) func() []tools.BgNotification {
	return func() []tools.BgNotification {
		msgs := ia.drainPendingMessages()
		if len(msgs) == 0 {
			return nil
		}
		// 有人在本轮 Run 进行中主动给这个会话发了消息，且它被并入本轮 ——
		// cron turn 的抑制必须 fail-open（见 shouldNotifyParent）。
		for _, pm := range msgs {
			if !pm.automatic {
				ia.userInputJoined.Store(true)
				break
			}
		}
		result := make([]tools.BgNotification, len(msgs))
		for i, pm := range msgs {
			pm := pm // capture
			result[i] = &tools.QueuedUserMessage{
				Key:     sessionKey,
				Content: pm.content,
				Origin:  pm.origin,
				ReplyFn: func(err error) {
					select {
					case pm.replyCh <- err:
					default:
					}
				},
			}
		}
		return result
	}
}

// modelName returns the LLM model name. Must be called with ia.mu held.
func (ia *interactiveAgent) modelName() string {
	if ia.cfg == nil {
		return ""
	}
	return ia.cfg.Model
}

// maxContextTokens returns the effective max context for this session.
// Must be called with ia.mu held.
func (ia *interactiveAgent) maxContextTokens() int64 {
	if ia.cfg == nil || ia.cfg.ContextManagerConfig == nil {
		return 0
	}
	return int64(ia.cfg.ContextManagerConfig.MaxContextTokens)
}

// maxOutputTokens returns the max output tokens for this session.
// Must be called with ia.mu held.
func (ia *interactiveAgent) maxOutputTokens() int64 {
	if ia.cfg == nil {
		return 0
	}
	return int64(ia.cfg.MaxOutputTokens)
}

// compressRatio returns the compression trigger threshold.
// Must be called with ia.mu held.
func (ia *interactiveAgent) compressRatio() float64 {
	if ia.cfg == nil || ia.cfg.ContextManagerConfig == nil {
		return 0
	}
	return ia.cfg.ContextManagerConfig.CompressionThreshold
}

// ensureSystemPromptLocked 保证会话拼装链的第一条是**一条合法的 system 消息**。
// 必须在持有 ia.mu 时调用。
//
// 为什么需要它（2026-10-22 P0：连续两次 spawn lead 会话后报
// "assert: LLM messages must have exactly one system message; got 0"，会话直接
// 不可用，只能 unload 重建）：
// deriveRunBaseContext 返回 interactive session 的 Run 应该挂靠的父 ctx。
//
// 唯一权威是 Agent 生命周期（a.agentCtx）。调用方的 ctx **不参与**生命周期决定：
// 它只能表达「这一刻还值不值得受理这次请求」，不能表达「这个 Run 该活多久」。
//
// 违反这条会产生一个非常隐蔽的 bug：调用方自己也是 bg session 时（例如
// proj.xbot.lead 给首辅发消息），子代理的 Run 会挂在调用方那一轮的 ctx 上；
// 调用方 turn 一结束 ctx 就 cancel，子代理 Run 跟着 cancel，于是
// `cancelled == true`，而 interactive.go 里包住 SendSubAgentNotify 的条件
// `if notifyMgr != nil && !cancelled` 整段被跳过 —— **子代理的最后一条消息
// 永远不通知父会话**。表现就是「它明明 idle 了，御前却收不到」。
//
// unload / TTL / interrupt 仍然能正常取消会话：它们走 runCancel，不依赖这里。
func (a *Agent) deriveRunBaseContext(caller context.Context) context.Context {
	if a.agentCtx != nil {
		return a.agentCtx
	}
	// 裸 &Agent{}（测试）没有 agentCtx：保留 caller 的 value，但剥离它的 cancel，
	// 否则同样的"父 turn 结束就杀掉子代 Run"会在测试里复现。
	if caller == nil {
		return context.Background()
	}
	return context.WithoutCancel(caller)
}

// SendToInteractiveSession 用 `[ia.systemPrompt] + ia.messages + [user]` 拼装，
// 而 ia.systemPrompt 的唯一来源是「spawn 时从 cfg.Messages[0] 拷一份」。任何
// 不经过 spawn 的构造路径（重启恢复、将来新增的 fork/迁移路径）只要漏拷它，
// 零值 ChatMessage（Role=""）就会被当成普通消息塞到最前面 ⇒ 整条链 0 条 system
// ⇒ engine 断言把整个会话判死。
//
// 这里在**每次拼装前**做兜底修复：能从 cfg 里找回 system 消息就修好（并留 WARN），
// 找不回则给出可读错误 —— 绝不让一条零值消息流进 LLM 请求。
func (ia *interactiveAgent) ensureSystemPromptLocked() error {
	if ia.systemPrompt.Role == "system" {
		return nil
	}
	var recovered llm.ChatMessage
	if ia.cfg != nil {
		if len(ia.cfg.Messages) > 0 && ia.cfg.Messages[0].Role == "system" {
			recovered = ia.cfg.Messages[0]
		} else {
			for _, m := range ia.cfg.Messages {
				if m.Role == "system" {
					recovered = m
					break
				}
			}
		}
	}
	if recovered.Role != "system" {
		return fmt.Errorf("interactive session role=%q instance=%q has no system prompt: "+
			"neither the session snapshot nor its RunConfig carries a system message. "+
			`The session is unusable — unload it (action="unload") and spawn a new one`,
			ia.roleName, ia.instance)
	}
	log.WithFields(log.Fields{
		"role":      ia.roleName,
		"instance":  ia.instance,
		"lost_role": ia.systemPrompt.Role,
	}).Warn("interactive session lost its system prompt — recovered it from the RunConfig (history was assembled without one)")
	ia.systemPrompt = recovered
	return nil
}

// defaultInteractiveSessionTTL 是 interactive SubAgent 会话的**默认**空闲生存时间。
//
// 2026-10-22 之前这是硬编码 const interactiveSessionTTL —— 用户无法调整，也没法
// 把 TTL 压到秒级做复现/压测。现在它只是默认值，实际值来自
// config agent.interactive_session_ttl（env INTERACTIVE_SESSION_TTL），
// 缺省时与历史行为完全一致（30m）。
const defaultInteractiveSessionTTL = 30 * time.Minute

// interactiveSessionTTL 返回本 Agent 生效的 interactive session 空闲 TTL。
// 未配置（<=0）时回落到 defaultInteractiveSessionTTL。
func (a *Agent) interactiveSessionTTL() time.Duration {
	if a != nil && a.interactiveSessionTTLValue > 0 {
		return a.interactiveSessionTTLValue
	}
	return defaultInteractiveSessionTTL
}

// cleanupExpiredSessions 清理所有过期的 interactive SubAgent 会话。
// sync.Map 本身并发安全，调用方不需要持有任何额外的锁。
// 跳过 running==true 的会话：正在执行 Run() 的 session 即使 lastUsed 较旧也不应被清理，
// 否则父 agent 的 SubAgent 工具调用会永远阻塞（Run() 是同步阻塞的）。
func (a *Agent) cleanupExpiredSessions() {
	// 启动后第一次触达 interactive 子系统时对一次账（进程级一次，幂等）。
	a.reconcileInteractiveRegistryOnce()

	now := time.Now()
	ttl := a.interactiveSessionTTL()
	a.interactiveSubAgents.Range(func(k, v any) bool {
		ia, ok := v.(*interactiveAgent)
		if !ok || ia == nil {
			a.interactiveSubAgents.Delete(k)
			return true
		}
		// 已在销毁路径上（墓碑已置位）：不要重复销毁，也不要读它的状态。
		if ia.isDestroyed() {
			return true
		}
		// 读取 lastUsed 和 running 需要加锁，避免与 Run()/SendToInteractiveSession 的写入竞争
		ia.mu.Lock()
		lastUsed := ia.lastUsed
		running := ia.running
		ia.mu.Unlock()

		// 正在执行的 session 绝不清理：即使 lastUsed 很旧，
		// 父 agent 可能正在同步等待 Run() 返回。销毁会导致父 agent 永久卡死。
		if running {
			return true
		}

		if now.Sub(lastUsed) > ttl {
			key, ok := k.(string)
			if !ok {
				return true
			}
			// Memory-only hibernation: reclaim RAM and SQLite FDs without deleting
			// the backing session DB or marking interactive_agents unloaded. The
			// session transparently restores from disk on next send/inspect/view.
			a.hibernateInteractiveSessionIfCurrent(key, ia, ttl)
		}
		return true
	})
}

// hibernateInteractiveSessionIfCurrent evicts an idle interactive sub-agent
// from in-memory maps and closes its cached SQLite/MCP handles while keeping
// its session DB file and interactive_agents 'idle' status intact on disk.
// Re-verifies idle/running/pending state atomically under ia.mu to prevent
// TOCTOU eviction of a newly activated Run.
func (a *Agent) hibernateInteractiveSessionIfCurrent(key string, expected *interactiveAgent, ttl time.Duration) {
	if expected == nil {
		return
	}
	expected.mu.Lock()
	if expected.running || expected.isDestroyed() || len(expected.pendingMessages) > 0 || time.Since(expected.lastUsed) <= ttl {
		expected.mu.Unlock()
		return
	}
	roleName := expected.roleName
	idleFor := time.Since(expected.lastUsed)
	expected.mu.Unlock()

	if !a.interactiveSubAgents.CompareAndDelete(key, expected) {
		return
	}
	if a.multiSession != nil {
		a.multiSession.HibernateSession("agent", key)
	}
	log.WithFields(log.Fields{
		"key":       key,
		"role":      roleName,
		"idle_time": idleFor.String(),
	}).Info("Hibernated idle interactive sub-agent (memory & FD reclaimed; history preserved on disk)")
}

// interruptChildrenOfParent interrupts any currently running direct or nested
// child sub-agents spawned under parentKey when the parent session is rewound,
// preventing stale sub-agents from writing into the rewound timeline.
func (a *Agent) interruptChildrenOfParent(parentKey string) {
	if a == nil || parentKey == "" {
		return
	}
	var toInterrupt []*interactiveAgent
	a.interactiveSubAgents.Range(func(k, v any) bool {
		ia, ok := v.(*interactiveAgent)
		if !ok || ia == nil || ia.isDestroyed() {
			return true
		}
		ia.mu.Lock()
		isChild := ia.parentKey == parentKey || strings.HasPrefix(ia.parentKey, parentKey+"/")
		isRunning := ia.running
		ia.mu.Unlock()
		if isChild && isRunning {
			toInterrupt = append(toInterrupt, ia)
		}
		return true
	})
	for _, ia := range toInterrupt {
		ia.mu.Lock()
		if ia.running && ia.cancelCurrent != nil {
			ia.interrupted = true
			ia.cancelCurrent()
		}
		ia.mu.Unlock()
	}
}

func cloneProgressEvent(src *protocol.ProgressEvent) *protocol.ProgressEvent {
	if src == nil {
		return nil
	}
	clone := *src
	clone.ActiveTools = append([]protocol.ToolProgress(nil), src.ActiveTools...)
	clone.CompletedTools = append([]protocol.ToolProgress(nil), src.CompletedTools...)
	clone.StreamingTools = append([]protocol.ToolProgress(nil), src.StreamingTools...)
	clone.SubAgents = append([]protocol.SubAgentInfo(nil), src.SubAgents...)
	clone.Todos = append([]protocol.TodoItem(nil), src.Todos...)
	clone.Compactions = append([]protocol.HistoryCompaction(nil), src.Compactions...)
	clone.Notifications = cloneNotificationEnvelopes(src.Notifications)
	clone.IterationHistory = progressHistoryWithoutNested(src.IterationHistory)
	if src.TurnStart != nil {
		ts := *src.TurnStart
		if src.TurnStart.Notification != nil {
			env := cloneNotificationEnvelope(*src.TurnStart.Notification)
			ts.Notification = &env
		}
		clone.TurnStart = &ts
	}
	if src.NotificationInjected != nil {
		ni := *src.NotificationInjected
		ni.Notification = cloneNotificationEnvelope(src.NotificationInjected.Notification)
		clone.NotificationInjected = &ni
	}
	if src.TokenUsage != nil {
		tokens := *src.TokenUsage
		clone.TokenUsage = &tokens
	}
	if src.Retry != nil {
		rt := *src.Retry
		clone.Retry = &rt
	}
	return &clone
}

func cloneNotificationEnvelope(src protocol.NotificationEnvelope) protocol.NotificationEnvelope {
	cp := src
	cp.Items = append([]protocol.NotificationItem(nil), src.Items...)
	return cp
}

func cloneNotificationEnvelopes(src []protocol.NotificationEnvelope) []protocol.NotificationEnvelope {
	if len(src) == 0 {
		return nil
	}
	out := make([]protocol.NotificationEnvelope, len(src))
	for i := range src {
		out[i] = cloneNotificationEnvelope(src[i])
	}
	return out
}

func progressSnapshotWithoutHistory(src *protocol.ProgressEvent) *protocol.ProgressEvent {
	clone := cloneProgressEvent(src)
	if clone != nil {
		clone.IterationHistory = nil
	}
	return clone
}

func progressHistoryWithoutNested(hist []protocol.ProgressEvent) []protocol.ProgressEvent {
	if len(hist) == 0 {
		return nil
	}
	result := make([]protocol.ProgressEvent, len(hist))
	for i := range hist {
		result[i] = *progressSnapshotWithoutHistory(&hist[i])
	}
	return result
}

// recordIterationSnapshot appends the previous snapshot to iteration history if the
// shouldAppend predicate returns true. Uses CAS loop to avoid TOCTOU races on sync.Map.
// Returns the newly appended snapshot (the delta), or nil if nothing was appended.
// The caller uses the delta to send only new iterations in push events — never the
// full cumulative history.
func (a *Agent) recordIterationSnapshot(key string, shouldAppend func(prev *protocol.ProgressEvent) bool) *protocol.ProgressEvent {
	prevSnap, loaded := a.lastProgressSnapshot.Load(key)
	if !loaded {
		return nil
	}
	prev := progressSnapshotWithoutHistory(prevSnap.(*protocol.ProgressEvent))
	if !shouldAppend(prev) {
		return nil
	}
	for {
		histPtr, _ := a.iterationHistories.LoadOrStore(key, &[]protocol.ProgressEvent{})
		hist := progressHistoryWithoutNested(*histPtr.(*[]protocol.ProgressEvent))
		already := false
		for _, h := range hist {
			if h.Iteration == prev.Iteration {
				already = true
				break
			}
		}
		if already {
			if a.iterationHistories.CompareAndSwap(key, histPtr, &hist) {
				return nil
			}
			continue
		}
		updated := append(hist, *prev)
		if a.iterationHistories.CompareAndSwap(key, histPtr, &updated) {
			return prev
		}
	}
}

// recordFinalIteration 在 turn 结束（PhaseDone）时把最后迭代强制记录到
// iterationHistories。attachIterationDelta 只在"迭代推进"（nextIteration >
// prev.Iteration）时记录前一个迭代 —— 最后迭代没有下一个迭代，从未被记录，
// 前端 progress 事件的 IterationHistory 因此缺最后迭代 content → commit 后
// 内容消失（DB 有 content，刷新恢复）。PhaseDone 时强制补记，让最后迭代
// （含 content）进入 progress 事件，前端 live 阶段即可见。
func (a *Agent) recordFinalIteration(key string) {
	prevSnap, loaded := a.lastProgressSnapshot.Load(key)
	if !loaded {
		return
	}
	prev := progressSnapshotWithoutHistory(prevSnap.(*protocol.ProgressEvent))
	if prev.Iteration < 1 {
		return
	}
	for {
		histPtr, _ := a.iterationHistories.LoadOrStore(key, &[]protocol.ProgressEvent{})
		hist := progressHistoryWithoutNested(*histPtr.(*[]protocol.ProgressEvent))
		already := false
		for _, h := range hist {
			if h.Iteration == prev.Iteration {
				already = true
				break
			}
		}
		if already {
			return
		}
		updated := append(hist, *prev)
		if a.iterationHistories.CompareAndSwap(key, histPtr, &updated) {
			return
		}
	}
}

// attachIterationDelta records the previous iteration (if iteration advanced) and
// attaches ONLY the newly completed iteration to the payload — not the full
// cumulative history. The TUI appends this delta to its local iteration list.
// If the iteration didn't advance, no delta is attached (payload.IterationHistory
// stays nil → omitted from JSON by omitempty).
//
// This replaces the old recordIterationAdvanceAndAttachHistory which attached the
// full IterationHistory on every push, causing O(N) payload growth and CPU waste
// from redundant JSON serialization.
func (a *Agent) attachIterationDelta(key string, nextIteration int, payload *protocol.ProgressEvent) {
	if payload == nil {
		return
	}
	delta := a.recordIterationSnapshot(key, func(prev *protocol.ProgressEvent) bool {
		// 1-based: prev.Iteration=0 means "uninitialized" (first event hasn't
		// been stored yet). nextIteration >= 1 is the first real iteration.
		return nextIteration > prev.Iteration && prev.Iteration >= 1
	})
	if delta != nil {
		payload.IterationHistory = []protocol.ProgressEvent{*delta}
	}
}

// wireSubAgentProgress sets up ProgressEventHandler and stream callbacks on cfg
// for interactive and one-shot SubAgents. Sends progress events to ALL
// registered channels that implement ProgressSender — including CLI, Web,
// and plugin channels.
func (a *Agent) wireSubAgentProgress(key, originChatID string, cfg *RunConfig) {
	if a.channelRange == nil {
		return
	}

	// Collect all ProgressSender channels once at wire time.
	// SendProgress does a subscriber lookup at call time — zero cost when
	// no clients are subscribed to this session.
	type senderEntry struct {
		ps    channelpkg.ProgressSender
		rawID string
	}
	var senders []senderEntry
	a.channelRange(func(name string, ch channelpkg.Channel) bool {
		if ps, ok := ch.(channelpkg.ProgressSender); ok {
			senders = append(senders, senderEntry{ps: ps, rawID: key})
		}
		return true
	})
	agentProgressKey := sessionaddr.Agent(key)
	cfg.OnCompaction = func(ev protocol.CompactionEvent) {
		a.emitCompaction(sessionaddr.AgentChannel, key, ev)
	}
	if len(senders) == 0 {
		return
	}

	// broadcast sends a clone of payload to each ProgressSender channel.
	// Each channel gets an independent clone to prevent cross-channel mutation.
	broadcast := func(payload *protocol.ProgressEvent) {
		for _, snd := range senders {
			snd.ps.SendProgress(snd.rawID, cloneProgressEvent(payload))
		}
	}

	// buildPayload constructs a unified progress event from structured data.
	// MUST carry TurnID (s.TurnID) — the frontend ChatStore's activeTurn is
	// derived from progress event turn_id (normalizeEvent.optTurnID). Without
	// it, every SubAgent progress event has turn_id=0, the store cannot locate
	// its turn, and ALL live stream/iteration events are dropped (user report:
	// "subagent session 打开之后没有实时 stream 更新，必须重新打开才能刷新进度").
	buildPayload := func(s *StructuredProgress) *protocol.ProgressEvent {
		payload := &protocol.ProgressEvent{
			ChatID:           agentProgressKey,
			Seq:              s.Seq,
			Phase:            string(s.Phase),
			Iteration:        s.Iteration,
			Content:          s.Content,
			Reasoning:        s.ReasoningContent,
			HistoryCompacted: s.HistoryCompacted,
			CWD:              s.CWD,
			TurnID:           s.TurnID,
		}
		for _, t := range s.ActiveTools {
			payload.ActiveTools = append(payload.ActiveTools, protocol.ToolProgress{
				Name: t.Name, Label: t.Label, Status: string(t.Status),
				Elapsed: t.Elapsed.Milliseconds(), Iteration: t.Iteration,
				Summary: t.Summary, Detail: t.Detail, Args: t.Args, ToolHints: t.ToolHints,
				UIMode: t.UIMode, UILibs: t.UILibs, UISurface: t.UISurface,
				// CallID 是一次调用的稳定身份（CoT START↔RESULT 配对、promote RPC 都靠它），
				// 转换层绝不能丢 —— 丢了下游只能靠槽位兜底。
				CallID: t.CallID,
			})
		}
		for _, t := range s.CompletedTools {
			payload.CompletedTools = append(payload.CompletedTools, protocol.ToolProgress{
				Name: t.Name, Label: t.Label, Status: string(t.Status),
				Elapsed: t.Elapsed.Milliseconds(), Iteration: t.Iteration,
				Summary: t.Summary, Detail: t.Detail, Args: t.Args, ToolHints: t.ToolHints,
				UIMode: t.UIMode, UILibs: t.UILibs, UISurface: t.UISurface,
				CallID: t.CallID,
			})
		}
		payload.Todos = make([]protocol.TodoItem, len(s.Todos))
		for i, td := range s.Todos {
			payload.Todos[i] = protocol.TodoItem{Text: td.Text, Status: td.Status}
		}
		if s.TokenUsage != nil {
			payload.TokenUsage = &protocol.TokenUsage{
				PromptTokens: s.TokenUsage.PromptTokens, CompletionTokens: s.TokenUsage.CompletionTokens,
				TotalTokens: s.TokenUsage.TotalTokens, CacheHitTokens: s.TokenUsage.CacheHitTokens,
				MaxOutputTokens: s.TokenUsage.MaxOutputTokens,
			}
		}
		return payload
	}

	cfg.ProgressEventHandler = func(event *ProgressEvent) {
		if event == nil || event.Structured == nil {
			return
		}
		s := event.Structured
		payload := buildPayload(s)
		// PhaseDone（turn 结束）：最后迭代没有"推进到下一迭代"的事件，
		// attachIterationDelta 不会记录它 → active_progress/committed 缺最后迭代
		// （用户报告"有时候不渲染最后一个 iter"）。必须与主 agent
		// buildProgressEventHandler（engine_wire.go:1956-1967）一致：PhaseDone 时
		// recordFinalIteration 补记最后迭代并 attach 到 payload —— 否则子代理
		// 丢最后一个 iter，主 agent 不丢。
		if payload.Phase == string(PhaseDone) {
			a.recordFinalIteration(agentProgressKey)
			if hist, ok := a.iterationHistories.Load(agentProgressKey); ok {
				h := *hist.(*[]protocol.ProgressEvent)
				if len(h) > 0 {
					last := h[len(h)-1]
					if last.Iteration == payload.Iteration {
						payload.IterationHistory = []protocol.ProgressEvent{last}
					}
				}
			}
		}
		a.attachIterationDelta(agentProgressKey, s.Iteration, payload)
		a.attachActiveCompactions(agentProgressKey, payload)
		broadcast(payload)
		a.lastProgressSnapshot.Store(agentProgressKey, progressSnapshotWithoutHistory(payload))
		// Same contract as the main agent's buildProgressEventHandler
		// (engine_wire.go: a.clearStreamState(progressKey) after the Store):
		// the structured snapshot supersedes the live stream — clear
		// streamState so GetActiveProgress's mergeStreamState does not leak
		// the pre-boundary stream content into the new iteration/turn's
		// snapshot.
		a.clearStreamState(agentProgressKey)
	}

	// Wire stream callbacks
	cfg.Stream = true
	var subAgentProgressSeq atomic.Uint64
	cfg.ProgressSeq = &subAgentProgressSeq
	cfg.StreamContentFunc = func(content string) {
		// ⚠️ 始终推送全量累积文本（StreamContent），绝不用 delta push（StreamDelta）。
		// delta push 在本端链路被前端 normalize 误判为 iteration 事件：
		// Web channel `SendProgress`→`normalizeSSEEvent`→`isStreamOnlyProgress`
		// 的 `hasStreamDelta` 只认 StreamContent/ReasoningStreamContent/
		// StreamingTools/StreamTokens，不认 StreamDelta；前端 `normalizeProgress`
		// 的 `hasStreamPayload` 同理。所以 StreamDelta 事件保持 progress_structured
		// 且被当作 iteration，迭代边界时 advanced=true 清空 content/reasoning ——
		// 用户报告"思考了 1300 字符突然变成思考了 3 字符"（流式内容倒流/回退）。
		// 与主 agent buildStreamCallbacks 的 a.deltaPush=false 默认（全量）一致。
		a.updateStreamState(agentProgressKey, func(s *protocol.ProgressEvent) {
			s.StreamContent = content
		})
		iter := a.getActiveIteration(agentProgressKey)
		broadcast(&protocol.ProgressEvent{
			ChatID:        agentProgressKey,
			TurnID:        cfg.TurnID,
			Iteration:     iter,
			StreamContent: content,
		})
	}
	cfg.StreamReasoningFunc = func(content string) {
		// 同样始终推送全量 ReasoningStreamContent（原因同 StreamContentFunc）。
		a.updateStreamState(agentProgressKey, func(s *protocol.ProgressEvent) {
			s.ReasoningStreamContent = content
		})
		iter := a.getActiveIteration(agentProgressKey)
		broadcast(&protocol.ProgressEvent{
			ChatID:                 agentProgressKey,
			TurnID:                 cfg.TurnID,
			Iteration:              iter,
			ReasoningStreamContent: content,
		})
	}
	cfg.StreamUsageFunc = func(usage *llm.TokenUsage) {
		if usage == nil || usage.CompletionTokens == 0 {
			return
		}
		a.updateStreamState(agentProgressKey, func(s *protocol.ProgressEvent) {
			s.StreamTokens = usage.CompletionTokens
		})
		seq := subAgentProgressSeq.Add(1)
		broadcast(&protocol.ProgressEvent{
			ChatID: agentProgressKey,
			TurnID: cfg.TurnID,
			Seq:    seq,
			// MUST stamp Iteration — otherwise iteration:0 breaks the frontend's
			// regression guard (same bug class as engine_wire StreamTokens).
			Iteration:    a.getActiveIteration(agentProgressKey),
			StreamTokens: usage.CompletionTokens,
		})
	}
}

// sendSubAgentPhaseDone sends a synthetic PhaseDone progress event to the CLI
// so the TUI can properly end the current turn (reset typing, snapshot iterations, etc.).
// Used when a background subagent is interrupted, since the normal Run() exit path
// doesn't send PhaseDone on cancellation.
func (a *Agent) sendSubAgentPhaseDone(key string) {
	agentProgressKey := sessionaddr.Agent(key)

	// Build PhaseDone payload from the last known progress snapshot.
	// Deep-copy via cloneProgressEvent (not `cp := *snap`) — the shallow copy
	// shared slice backing arrays with the stored snapshot, and the broadcast
	// below must give every channel its own independent clone (same contract
	// as wireSubAgentProgress's broadcast: a channel mutating its payload or
	// appending to its slices must never corrupt the snapshot or the payloads
	// other channels received).
	var payload *protocol.ProgressEvent
	if snap, ok := a.lastProgressSnapshot.Load(agentProgressKey); ok {
		cp := cloneProgressEvent(snap.(*protocol.ProgressEvent))
		cp.Phase = "done"
		payload = cp
	} else {
		payload = &protocol.ProgressEvent{
			ChatID: agentProgressKey,
			Phase:  "done",
		}
	}

	// Broadcast PhaseDone to ALL registered channels that implement
	// ProgressSender — including plugin channels. Each channel gets its own
	// clone (per-channel payload independence).
	if a.channelRange == nil {
		return
	}
	a.channelRange(func(name string, ch channelpkg.Channel) bool {
		if ps, ok := ch.(channelpkg.ProgressSender); ok {
			ps.SendProgress(key, cloneProgressEvent(payload))
		}
		return true
	})
}

// destroyInteractiveSession removes all resources for an interactive SubAgent session:
// interactiveSubAgents entry, progress snapshot/iteration history, tenant session (DB),
// offload data, and mask data on disk.
// This ensures the next SubAgent with the same role/instance starts with a clean slate.
// isDestroyed reports whether this session has entered the destroy path.
// Every access path MUST consult it before touching the session's resources.
func (ia *interactiveAgent) isDestroyed() bool {
	return ia != nil && ia.destroyed.Load()
}

// markDestroyed claims exclusive ownership of destroying this session.
// Returns false when another goroutine already claimed it (→ caller must no-op:
// destroy is idempotent, a second close/DeleteTenant must never happen).
func (ia *interactiveAgent) markDestroyed() bool {
	return ia != nil && ia.destroyed.CompareAndSwap(false, true)
}

// destroyedSessionError builds the single user-visible error for "you are talking
// to a session that was destroyed while you were talking to it".
func destroyedSessionError(key, roleName, instance string) error {
	return fmt.Errorf("interactive session %q (role=%q instance=%q) was destroyed (TTL expired / unloaded / cancelled) — "+
		"the message was NOT delivered; spawn a new sub-agent to continue", key, roleName, instance)
}

func (a *Agent) destroyInteractiveSession(key string) {
	// ---- 0) 墓碑：先夺权，再动资源（幂等 + 关死 use-after-close 窗口）----
	val, registered := a.interactiveSubAgents.Load(key)
	var ia *interactiveAgent
	if registered {
		ia, _ = val.(*interactiveAgent)
	}
	if registered && ia == nil {
		// 损坏条目（非 *interactiveAgent）：直接摘除，没有资源可销毁。
		a.interactiveSubAgents.Delete(key)
		return
	}
	if ia != nil && !ia.markDestroyed() {
		// 另一个 goroutine 已经在销毁同一个会话 —— 本次调用是重复的。
		// 绝不重复 close 库 / 重复 DeleteTenant（2026-10-22：二次 close 会把
		// 并发重建的库一起关掉，正是 use-after-close panic 的制造者）。
		log.WithFields(log.Fields{"key": key}).Debug("destroyInteractiveSession: already being destroyed (idempotent no-op)")
		return
	}
	if !registered {
		// 未注册 = 该 key 上没有任何会话（已被并发销毁，或从未存在）：
		// 幂等 no-op。**绝不能**在这里盲目 DestroySession —— 同一 key 可能已经
		// 被新的 spawn 重新占住（新租户/新库），第二次销毁会把**活着的**新会话
		// 连库一起关掉，正是 use-after-close panic 的制造者。
		log.WithFields(log.Fields{"key": key}).Debug("destroyInteractiveSession: no session registered (idempotent no-op)")
		return
	}

	// 立即摘除注册项：从这一刻起，新的 send/inspect/interrupt/list 全部 miss，
	// 不再有新的使用者拿到这个会话；后面的资源清理对它们不可见。
	a.interactiveSubAgents.Delete(key)

	// Emit subagent_stopped(removed) — the sidebar learns the row is destroyed
	// (DB tenant cascade-deleted) instead of lingering as a stale running/idle
	// row until the next tree refresh (user report: "subagent 被卸载了却还显示").
	// destroyInteractiveSession is the single funnel for ALL removal paths (TTL
	// eviction in cleanupExpiredSessions, unload, cancel, panic recovery,
	// spawn-failure cleanup, cascade child cleanup), so emitting here guarantees
	// coverage; natural-completion paths that KEEP the session emit their own
	// non-removed subagent_stopped and never reach this function.
	a.emitRemovedSubAgentEventFor(key, ia)

	// Close the waitable task (done channel) if this session had one — covers
	// ALL destroy paths (panic, unload, shutdown, cleanup) so task_wait never
	// blocks until timeout on a destroyed session. Idempotent.
	ia.mu.Lock()
	// TOCTOU fix (xbotgh cr): Load() once into a local — a second Load()
	// between the nil check and the method call can return nil if another
	// goroutine swapped the manager (SetBgTaskManager(nil)) in between.
	if ia.bgTask != nil {
		if bgMgr := a.bgTaskMgr.Load(); bgMgr != nil {
			bgMgr.CloseSubAgentTask(ia.bgTask.ID, tools.BgTaskKilled, "session destroyed")
		}
	}
	groupID := ia.groupID
	parentKey := ia.parentKey
	roleName, instance := ia.roleName, ia.instance
	ia.mu.Unlock()
	// Auto-cleanup group membership: remove this agent from its group,
	// delete the group if no members remain.
	if groupID != "" {
		tools.RemoveMember(groupID, sessionaddr.Agent(roleName+"/"+instance))
	}
	// 唤醒所有在 Run 里等症状的 send：它们的消息永远不会被投递了。
	ia.mu.Lock()
	stalePending := ia.pendingMessages
	ia.pendingMessages = nil
	staleWaiters := ia.replyWaiters
	ia.replyWaiters = nil
	ia.mu.Unlock()
	destroyedErr := destroyedSessionError(key, roleName, instance)
	for _, pm := range stalePending {
		select {
		case pm.replyCh <- destroyedErr:
		default:
		}
	}
	notifyReplyWaiters(staleWaiters, "", destroyedErr)

	// 注册表回写：本 agent 及其全部后代标记 unloaded（递归 CTE，幂等）。
	//
	// 这是僵尸行的根因：销毁以前只删会话库（DestroySession），主库 interactive_agents
	// 里那一行永远是 idle ⇒ ListActive / ListChildAgents / 组织树把死会话当活的列出来。
	// destroyInteractiveSession 是所有销毁路径的唯一漏斗（TTL / unload / cancel / panic /
	// spawn 失败 / 级联子会话），所以回写放在这里一处即可覆盖全部。
	//
	// 三个约束：
	//  1) 锁外执行 —— 上面两段 ia.mu 都已 Unlock，绝不在持锁状态下做 DB 写；
	//  2) 幂等 —— 重复调用已被上面的墓碑 CAS 挡住，MarkUnloadedCascade 本身也是纯 UPDATE；
	//  3) 不覆盖新一代 —— 注册项已摘除，但同一 key 可能已被新的 spawn 占住并写了新行。
	//     此时回写会把活会话的行标成 unloaded（该行随后会被下一次状态写入纠正，但没必要
	//     制造这个窗口），所以先看一眼 map：有新实例就跳过。
	if _, live := a.interactiveSubAgents.Load(key); live {
		log.WithFields(log.Fields{"key": key}).
			Debug("skip registry unload: a new session generation already owns this key")
	} else {
		a.markRegistryUnloaded(key, parentKey, roleName, instance)
	}

	a.destroyInteractiveSessionResources(key)
}

// markRegistryUnloaded 把 (key / parentKey / role, instance) 及其全部后代在注册表里标记为 unloaded。
// 幂等、无锁要求（调用方必须在持有 ia.mu 之外调用）。失败只记日志：注册表回写失败
// 不能影响销毁本身，否则会漏掉会话库清理。
func (a *Agent) markRegistryUnloaded(key, parentKey, roleName, instance string) {
	if a == nil || a.multiSession == nil {
		return
	}
	svc := a.interactiveAgentSvc()
	if svc == nil {
		return
	}
	seen := make(map[string]struct{}, 3)
	candidates := make([]string, 0, 3)
	if strings.TrimSpace(key) != "" {
		candidates = append(candidates, sessionaddr.Agent(key))
	}
	if parentKey != "" && roleName != "" {
		if pCh, pChat := splitParentKey(parentKey); pCh != "" && pChat != "" {
			candidates = append(candidates, sessionaddr.Agent(interactiveKey(pCh, pChat, roleName, instance)))
		}
	}
	if roleName != "" {
		candidates = append(candidates, sessionaddr.Agent(roleName+"/"+instance))
	}
	for _, agentKey := range candidates {
		if _, dup := seen[agentKey]; dup {
			continue
		}
		seen[agentKey] = struct{}{}
		if err := svc.MarkUnloadedCascade(agentKey); err != nil {
			log.WithError(err).WithField("agent_key", agentKey).
				Warn("Failed to mark interactive agent unloaded in the registry")
		}
	}
}

// destroyInteractiveSessionResources 释放会话的外部资源（progress 快照、
// offload 数据、租户会话库）。调用者必须已经赢得墓碑 CAS。
func (a *Agent) destroyInteractiveSessionResources(key string) {
	// Clean up progress snapshot and iteration history
	agentProgressKey := sessionaddr.Agent(key)
	a.lastProgressSnapshot.Delete(agentProgressKey)
	a.iterationHistories.Delete(agentProgressKey)
	a.activeTurnCompactions.Delete(agentProgressKey)

	// Clean up offload data for this agent session.
	// The session key format matches qualifyChatID("agent", key) = "agent:key".
	offloadKey := qualifyChatID("agent", key)
	if a.offloadStore != nil {
		a.offloadStore.CleanSession(offloadKey)
	}
	// Note: mask cleanup is handled by CleanStale periodic timer — mask dirs are keyed by
	// numeric tenant ID which is not available here. CleanStale removes dirs older than 7 days.

	// Destroy tenant session (cache + DB with CASCADE to messages)
	if a.multiSession != nil {
		if err := a.multiSession.DestroySession("agent", key); err != nil {
			log.Warn("Failed to destroy agent session: ", err)
		}
	}
}

// interactiveRegistryReconcileOnce 保证「启动后对账」每个进程只做一次。
//
// 为什么不是「构造函数里做」：Agent 的装配点不在本文件，而本文件是 interactive
// 子系统的入口。进程起来后第一次触达 interactive 子系统（spawn / 列表 / TTL 清理，
// 三者都先过 cleanupExpiredSessions）时做一次对账，语义上就是「启动时清历史僵尸」：
// 那一刻运行时 map 还是空的，DB 里的行全是上一个进程留下的。
//
// 进程内只有 serverapp 装配的那一个 Agent 持有 multiSession；测试里的多实例可以
// 直接调 ReconcileInteractiveAgentsOnStartup 显式对账（Once 只保护懒触发路径）。
var interactiveRegistryReconcileOnce sync.Once

// reconcileInteractiveRegistryOnce 是 cleanupExpiredSessions 里的懒触发入口。
// 没有 multiSession（纯内存 Agent、测试桩）时**不消耗** Once —— 那样第一个真正
// 带库的 Agent 仍然会对账。
func (a *Agent) reconcileInteractiveRegistryOnce() {
	if a == nil || a.multiSession == nil {
		return
	}
	interactiveRegistryReconcileOnce.Do(func() {
		if err := a.ReconcileInteractiveAgentsOnStartup(); err != nil {
			log.WithError(err).Warn("Lazy startup reconcile of interactive sub-agent registry failed (zombie rows may linger)")
		}
	})
}

// ReconcileInteractiveAgentsOnStartup 是进程启动时的注册表对账，幂等。
//
// 返回 error 只表示「写库失败」，由调用方决定怎么处理（serverapp 只 WARN，绝不
// 因此阻断启动）。单个步骤失败不阻止另一个步骤执行。
//
// 两步（顺序不能反）：
//  1. running → interrupted：上一个进程的 goroutine 已随进程消失，不可能"还在计算"；
//  2. 僵尸 idle → unloaded：DB 里有行，但（a）运行时 interactiveSubAgents 里没有这个
//     实例，且（b）它的会话租户已经不在了。判据与理由见
//     common.InteractiveAgentService.MarkOrphanedIdleUnloaded。
//
// 为什么要 (b)：只按「运行时没有」判定会在启动瞬间把**全部** idle 行判死（启动时
// map 必然是空的），包括「会话还在、下一条消息就能恢复」的正常子代理 —— 而
// restoreInteractiveTree 跳过 unloaded ⇒ 重启恢复功能被自己对账关掉。
func (a *Agent) ReconcileInteractiveAgentsOnStartup() error {
	if a == nil || a.multiSession == nil {
		// 没有主库（纯内存 Agent / 测试桩）：没有注册表可对账，不算失败。
		return nil
	}
	svc := a.interactiveAgentSvc()
	if svc == nil {
		return nil
	}

	var errs []error
	if n, err := svc.MarkAllRunningAsInterrupted(); err != nil {
		log.WithError(err).Warn("Startup reconcile: mark running sub-agents interrupted failed")
		errs = append(errs, fmt.Errorf("mark running sub-agents interrupted: %w", err))
	} else if n > 0 {
		log.WithField("rows", n).Info("Startup reconcile: previously running sub-agents marked interrupted")
	}

	live := a.liveInteractiveAgentKeys()
	if n, err := svc.MarkOrphanedIdleUnloaded(live); err != nil {
		log.WithError(err).Warn("Startup reconcile: mark zombie sub-agent rows unloaded failed")
		errs = append(errs, fmt.Errorf("mark zombie sub-agent rows unloaded: %w", err))
	} else if n > 0 {
		log.WithFields(log.Fields{"rows": n, "live": len(live)}).
			Info("Startup reconcile: zombie sub-agent rows marked unloaded")
	}
	if pruned, err := svc.PruneUnloaded(30 * 24 * time.Hour); err != nil {
		log.WithError(err).Warn("Startup reconcile: prune old unloaded sub-agent tombstones failed")
	} else if pruned > 0 {
		log.WithField("rows", pruned).Info("Startup reconcile: pruned old unloaded sub-agent tombstones (>30d)")
	}
	if err := a.recoverPendingMailbox(); err != nil {
		log.WithError(err).Warn("Startup reconcile: recover pending mailbox failed")
		errs = append(errs, fmt.Errorf("recover pending mailbox: %w", err))
	}
	if bgMgr := a.bgTaskMgr.Load(); bgMgr != nil {
		if err := bgMgr.ReconcileOnStartup(); err != nil {
			log.WithError(err).Warn("Startup reconcile: reconcile background tasks failed")
			errs = append(errs, fmt.Errorf("reconcile background tasks: %w", err))
		}
	}
	return errors.Join(errs...)
}

// liveInteractiveAgentKeys 返回运行时 interactiveSubAgents 里每个实例对应的注册表
// agent_key（包含 scoped 与 legacy 兼容形态），避免对账误杀活实例。
func (a *Agent) liveInteractiveAgentKeys() []string {
	if a == nil {
		return nil
	}
	out := make([]string, 0, 64)
	seen := make(map[string]struct{}, 64)
	a.interactiveSubAgents.Range(func(k, v any) bool {
		key, ok := k.(string)
		if !ok {
			return true
		}
		if _, ok := v.(*interactiveAgent); !ok {
			return true
		}
		scoped := sessionaddr.Agent(key)
		if _, dup := seen[scoped]; !dup {
			seen[scoped] = struct{}{}
			out = append(out, scoped)
		}
		_, _, role, instance := parseInteractiveKeyTail(key)
		if role == "" {
			return true
		}
		legacy := sessionaddr.Agent(role + "/" + instance)
		if _, dup := seen[legacy]; !dup {
			seen[legacy] = struct{}{}
			out = append(out, legacy)
		}
		return true
	})
	return out
}

// emitRemovedSubAgentEvent emits subagent_stopped(Removed=true) for a session
// being destroyed by destroyInteractiveSession. Reads the role/instance from the
// still-registered interactiveAgent entry (before any cleanup deletes it) and
// the parent (channel, chatID) from the registry key itself, so it works on
// EVERY removal path (TTL eviction, unload, cancel, panic, spawn-failure
// cleanup, cascade child cleanup) without per-call-site plumbing.
// emitRemovedSubAgentEventFor 发 subagent_stopped(Removed=true)。
// destroyInteractiveSession 会**先摘除注册项**再发事件（防止新的使用者拿到正在
// 销毁的会话），因此它必须直接把 ia 传进来读 role/instance。
func (a *Agent) emitRemovedSubAgentEventFor(key string, ia *interactiveAgent) {
	var role, instance string
	if ia != nil {
		ia.mu.Lock()
		role = ia.roleName
		instance = ia.instance
		ia.mu.Unlock()
	}
	if role == "" {
		// Entry already gone (double destroy / spawn placeholder never
		// registered) — nothing the frontend tracks under this key.
		return
	}
	parentChannel, parentChatID := parseInteractiveKeyParent(key)
	if parentChannel == "" || parentChatID == "" {
		return
	}
	a.emitSessionState(protocol.SessionEvent{
		Channel:    parentChannel,
		ChatID:     parentChatID,
		Action:     "subagent_stopped",
		Role:       role,
		Instance:   instance,
		SessionKey: key,
		ParentID:   a.subAgentEventParentID(ia.parentKey, parentChatID),
		Removed:    true,
	})
}

// parseInteractiveKeyParent is defined near ListInteractiveSessions (2-value
// form, handles CLI workdir chatIDs containing "/"). Reused here — do NOT
// redeclare.

// interactiveKey 生成 interactive session 在 map 中的 key。
// 使用 channel:chatID/roleName[:instance] 保证同一个 chat + role + instance 只有一个 session。
// instance 为空时，行为与旧版一致（向后兼容）。
// 设置 instance 后，同一个 role 可以创建多个独立的 interactive session。
func interactiveKey(channel, chatID, roleName, instance string) string {
	return sessionaddr.Child(channel, chatID, roleName, instance)
}

// parseInteractiveKeyTail 从完整地址键里解出 (channel, chatID, role, instance)。
// 与 parseInteractiveKeyParent 互补：后者只要父路径，本函数还要 role/instance，
// 供 ContinueInteractiveSession 在精确键 miss 时按 (role, instance) 兜底匹配。
func parseInteractiveKeyTail(key string) (channel, chatID, role, instance string) {
	return sessionaddr.SplitChild(key)
}

// resolveInteractiveSessionKey 是所有「按 role/instance 寻址 interactive session」
// 入口的**唯一解析器**（send / inspect / interrupt / unload / continue 共用）。
//
// 契约（用户 2026-09-17 更正 + 「全收口」）：
//  1. 精确地址键命中 → 用它；
//  2. 否则在自己的 subagent 列表里 **best-effort 匹配**（role/instance 任一为空即该
//     维度通配）——现场就是 `send` 只给了 instance（漏传 role）；
//  3. **唯一命中** → 用它；**0 个** → 报错并列出 available；**多个** → 报歧义并列出
//     candidates。绝不静默送到错的会话，也绝不因漏传一个字段就误报"没建过"。
func (a *Agent) resolveInteractiveSessionKey(callerChannel, callerChatID, roleName, instance string) (string, error) {
	// 完整地址寻址：instance 直接给的就是会话 key（合法的跨树途径，错误信息里也这么建议）。
	if strings.Contains(instance, "/") {
		if _, ok := a.interactiveSubAgents.Load(instance); ok {
			return instance, nil
		}
	}
	exact := interactiveKey(callerChannel, callerChatID, roleName, instance)
	if _, ok := a.interactiveSubAgents.Load(exact); ok {
		return exact, nil
	}

	// ⛔ 严禁全局 fallback（用户 2026-09-17 明确要求）。best-effort 的作用域 =
	// **发起者自己的子代理树**（parentKey == 调用方 key）：
	//   tier 1：树内按 **instance** 唯一命中（instance 是寻址目标；role 常被模型写错/漏传）
	//   tier 2：树内按 **role** 唯一命中（漏传 instance 时）
	//   0 个或多（歧义）→ 报错，并列出**该树内**可用会话 + 提示可用完整地址寻址。
	// 绝不因为别处/别的会话里有同名 instance 就把消息送过去。
	callerKey := qualifyChatID(callerChannel, callerChatID)

	if instance != "" {
		m := a.matchInteractiveSessionsInTree(callerKey, "", instance)
		switch len(m) {
		case 1:
			return m[0], nil
		case 0:
			// 调用方**点名了具体 instance**却在自己的树里找不到 ⇒ 直接报错。
			// 绝不退化成"同 role 的别的子代理"（那等于换了一个目标）。
			return "", fmt.Errorf("no sub-agent with instance=%q in your sub-agent tree (role=%q; your tree: %v — or address one by its full key)",
				instance, roleName, a.matchInteractiveSessionsInTree(callerKey, "", ""))
		default:
			return "", fmt.Errorf("ambiguous interactive session in your sub-agent tree for instance=%q: candidates %v — pass the exact role and instance, or the full address", instance, m)
		}
	}
	if roleName != "" {
		switch m := a.matchInteractiveSessionsInTree(callerKey, roleName, ""); len(m) {
		case 1:
			return m[0], nil
		case 0:
		default:
			return "", fmt.Errorf("ambiguous interactive session in your sub-agent tree for role=%q: candidates %v — pass the exact role and instance, or the full address", roleName, m)
		}
	}
	return "", fmt.Errorf("no active interactive session in your sub-agent tree matching role=%q instance=%q (your tree: %v — or address one by its full key)",
		roleName, instance, a.matchInteractiveSessionsInTree(callerKey, "", ""))
}

// matchInteractiveSessionsInTree 在**发起者的子代理树内**按 role/instance 匹配
// （parentKey == 调用方 key 的条目；两者都可能为空 = 该维度通配）。
//
// 用户 2026-09-17 定调：best-effort 的作用域就是"发起 agent 自己的子代理树" ——
// 绝不允许全局 fallback（别处有同名 instance 不等于你的子代理）。
func (a *Agent) matchInteractiveSessionsInTree(parentKey, roleName, instance string) []string {
	var keys []string
	a.interactiveSubAgents.Range(func(k, v any) bool {
		key, _ := k.(string)
		ia, _ := v.(*interactiveAgent)
		if ia == nil {
			return true
		}
		ia.mu.Lock()
		role, inst, pk := ia.roleName, ia.instance, ia.parentKey
		ia.mu.Unlock()
		if ia.isDestroyed() {
			return true // 正在销毁：不再作为可寻址目标对外暴露
		}
		if parentKey != "" && pk != parentKey && !isDescendantSessionKey(pk, parentKey) {
			return true
		}
		if roleName != "" && role != roleName {
			return true
		}
		if instance != "" && inst != instance {
			return true
		}
		keys = append(keys, key)
		return true
	})
	return keys
}

// isDescendantSessionKey 判断 `child` 是否位于 `ancestor` 的**子树内**（任意深度）。
//
// 为什么需要它（2026-09-18 用户实机 P0）：
//
//	interactive send failed: no sub-agent with instance="mma4-tcgen05" in your
//	sub-agent tree (role=""; your tree: [web:chat_A/explore:mma3])
//
// 目标 `mma4-tcgen05` 是由**同一棵树里的另一个子代理**（mma3）spawn 的**孙级** ——
// 它的 `bgParentKey` = mma3 的 key，而不是发起者的 key。best-effort 路径旧实现要求
// `pk == 发起者 key`（只认直接子级）⇒ 孙级 0 命中 ⇒ 误导性报错"不在你的子树里"；
// 而补上 role 走「精确地址键」路径（按 `channel:chatID/role:instance` 查，**与深度
// 无关**）就能命中 —— 两条路径作用域不一致 = 本 bug。
//
// 语义：`child` 必须严格以 `ancestor + "/"` 开头 ⇒ 发起者自身、以及**别的会话**的树
// 都不匹配（`web:chat_B/…` 不以 `web:chat_A/` 开头）⇒ 用户「严禁自动 fallback 到
// 别的会话」的要求不变。
func isDescendantSessionKey(child, ancestor string) bool {
	return ancestor != "" && child != ancestor && strings.HasPrefix(child, ancestor+"/")
}

// matchInteractiveSessions 按 role/instance 做 **best-effort 匹配**（两者都可能为
// 空 = 该维度通配）。
//
// 用户 2026-09-17：「`send` 经常漏传 role（模型只给 instance）——不能因此失败；
// 要在自己的 subagent 列表里尽可能匹配，只有**完全匹配不上**或**匹配出多个**才报错」。
// 因此精确 key 未命中时用本函数兜底：
//   - role 为空、instance 给了 → 按 instance 匹配（这次的 perf-slot 形态）；
//   - instance 为空、role 给了 → 按 role 匹配；
//   - 两者都给 → 精确匹配（等价于 key 匹配）；
//   - 两者都空 → 返回全部（调用方按"多个即歧义"处理）。
func (a *Agent) matchInteractiveSessions(roleName, instance string) []string {
	var keys []string
	a.interactiveSubAgents.Range(func(k, v any) bool {
		key, _ := k.(string)
		ia, _ := v.(*interactiveAgent)
		if ia == nil {
			return true
		}
		ia.mu.Lock()
		role, inst := ia.roleName, ia.instance
		ia.mu.Unlock()
		if ia.isDestroyed() {
			return true
		}
		if roleName != "" && role != roleName {
			return true
		}
		if instance != "" && inst != instance {
			return true
		}
		keys = append(keys, key)
		return true
	})
	return keys
}

// bgTaskID returns the task ID of a background sub-agent task ("" when nil).
func bgTaskID(t *tools.SubAgentTask) string {
	if t == nil {
		return ""
	}
	return t.ID
}

// syncInteractiveSessionAfterRewind replaces the viewer/run cache with the
// DB-authoritative prefix after an agent-session rewind. The caller holds the
// session operation gate, so no Run can publish a newer state concurrently.
func (a *Agent) syncInteractiveSessionAfterRewind(key string) {
	value, ok := a.interactiveSubAgents.Load(key)
	if !ok {
		return
	}
	ia, ok := value.(*interactiveAgent)
	if !ok || ia == nil {
		return
	}
	if ia.isDestroyed() {
		return // 会话已进入销毁路径：不再与已关的库同步
	}

	var persisted []llm.ChatMessage
	var promptTokens int64
	if a.multiSession != nil {
		if sess, err := a.multiSession.GetOrCreateSession("agent", key); err != nil {
			log.WithError(err).WithField("session_key", key).Warn("Failed to reopen rewound interactive session")
		} else {
			if messages, err := sess.GetMessages(); err != nil {
				log.WithError(err).WithField("session_key", key).Warn("Failed to reload rewound interactive session")
			} else {
				persisted = messages
			}
			if tokens, err := sess.GetLastContextTokens(); err == nil {
				promptTokens = tokens
			}
		}
	}

	lastReply := ""
	for i := len(persisted) - 1; i >= 0; i-- {
		if persisted[i].Role == "assistant" && persisted[i].Content != "" {
			lastReply = persisted[i].Content
			break
		}
	}

	ia.mu.Lock()
	pending := ia.pendingMessages
	ia.messages = append([]llm.ChatMessage(nil), persisted...)
	ia.iterationHistory = nil
	ia.pendingMessages = nil
	ia.interrupted = false
	ia.lastError = ""
	ia.lastReply = lastReply
	ia.promptTokens = promptTokens
	ia.completionTokens = 0
	ia.lastUsed = time.Now()
	if ia.cfg != nil {
		ia.cfg.LastPromptTokens = promptTokens
		ia.cfg.LastCompletionTokens = 0
	}
	ia.mu.Unlock()

	for _, message := range pending {
		select {
		case message.replyCh <- fmt.Errorf("interactive session history was rewound"):
		default:
		}
	}
}

func appendInteractiveInterruption(sess *session.TenantSession, partial string) ([]llm.ChatMessage, error) {
	if sess == nil {
		return nil, fmt.Errorf("interactive interruption has no tenant session")
	}
	appended := make([]llm.ChatMessage, 0, 2)
	if partial != "" {
		appended = append(appended, llm.NewAssistantMessage(partial))
	}
	cancelContent, cancelEnv := BuildInteractiveCancelNotification("interrupted by parent agent")
	cancelMsg := llm.NewUserMessage(cancelContent)
	cancelMsg.RecordData = protocol.EncodeNotificationEnvelope(cancelEnv)
	appended = append(appended, cancelMsg)
	historyIDs, err := sess.AppendMessages(appended)
	if err != nil {
		return nil, err
	}
	for i, historyID := range historyIDs {
		appended[i].ID = historyID
	}
	return appended, nil
}

// wireSubAgentProgress 为 SubAgent 注入进度上报回调。
// 设置 cfg.ProgressNotifier 让子 Agent 报告进度到父 Agent 的 TUI，
// 同时注入穿透回调到 subCtx 让更深层 SubAgent 也能递归穿透。
// Background 模式不启用（bg subagent 进度不应穿透到父 agent TUI）。
func wireSubAgentProgress(ctx context.Context, subCtx context.Context, cfg *RunConfig, cc *CallChain, roleName, instance, sessionKey string, background bool) context.Context {
	if background {
		return subCtx
	}
	if cb, ok := SubAgentProgressFromContext(ctx); ok {
		myDepth := cc.Depth() + 1
		myPath := cc.Spawn(roleName).Chain
		cfg.ProgressNotifier = func(lines []string, thinking string) {
			if len(lines) > 0 {
				cb(SubAgentProgressDetail{
					Path:       myPath,
					Lines:      lines,
					Depth:      myDepth,
					Instance:   instance,
					SessionKey: sessionKey,
					Content:    thinking,
				})
			}
		}
		subCtx = WithSubAgentProgress(subCtx, func(detail SubAgentProgressDetail) {
			detail.Depth = myDepth + detail.Depth
			if len(detail.Path) == 0 {
				detail.Path = myPath
			}
			cb(detail)
		})
	}
	return subCtx
}

// SpawnInteractiveSession 创建一个新的 interactive SubAgent 会话并执行首次任务。
// 如果同名 role 的 session 已存在，返回 error。
//
// 锁策略：interactiveSubAgents 使用 sync.Map，本身并发安全，无需额外互斥锁。
// 使用 LoadOrStore 实现原子的 check-and-store，避免 spawn 竞态。
// 使用占位符模式：Store 一个最小占位符，Run() 完成后替换为完整数据。
// 任何错误路径都必须清理占位符，避免 session 卡死。
func (a *Agent) SpawnInteractiveSession(
	ctx context.Context,
	roleName string,
	msg bus.InboundMessage,
) (*channelpkg.OutboundMsg, error) {
	originChannel, originChatID, originSender := resolveOriginIDs(msg)
	instance := msg.Metadata["instance_id"]
	// Default to BACKGROUND: spawn returns immediately and the parent agent
	// waits via task_wait / completion notification. Explicit background=false
	// blocks synchronously until the final reply.
	background := msg.Metadata["background"] != "false"

	key := interactiveKey(originChannel, originChatID, roleName, instance)

	// --- 阶段 1：原子 check-and-store ---
	// 先清理过期 session（sync.Map 并发安全，不需要额外锁）
	a.cleanupExpiredSessions()

	// 原子 check-and-store：如果 key 已存在，直接返回
	spawnCC := CallChainFromContext(ctx).Spawn(roleName)
	placeholder := &interactiveAgent{
		roleName:   roleName,
		instance:   instance,
		lastUsed:   time.Now(),
		background: background,
		callChain:  append([]string(nil), spawnCC.Chain...),
	}
	// Track group membership for auto-cleanup on unload
	if msg.Metadata != nil {
		if gid, ok := msg.Metadata["group_id"]; ok && gid != "" {
			placeholder.groupID = gid
		}
	}
	// Track parent session for cascade cleanup
	if parentKey, ok := ctx.Value(bgParentKey{}).(string); ok && parentKey != "" {
		placeholder.parentKey = parentKey
	} else {
		// 顶层会话（用户/顶层会话会话）直接 spawn 子代理时，ctx 里没有 bgParentKey ——
		// 此时父就是发起这次 spawn 的会话本身。以前这里什么都不填，于是注册表里
		// parent_channel/parent_chat_id 留空，restoreInteractiveTree(父) 永远查不到
		// 这条记录 ⇒ 进程重启后子代理全部丢失（2026-10-21 实测：入库行是
		// ('agent:tester/probe-1','','',...)）。origin* 已在本函数开头解析，
		// 与 interactiveKey 用的是同一对值，语义一致。
		//
		// ⛔ 2026-11-03 P0「子代理 turn 结束不通知父会话」：
		// origin 由 `SubAgent` / `CreateChat` 在 **agent 执行上下文**里给出，形如
		// channel="agent"、chatID="web:web-4" —— 而 `agent:<ch>:<chatID>` 只是
		// 会话的**执行上下文镜像**，不是用户可见会话。直接拼出
		//   parentKey = "agent:web:web-4"
		// 之后 SendSubAgentNotify 会把它当成 (channel=agent, chatID=web:web-4)
		// 投递，落进一个独立的 agent:web:web-4 会话；父会话真实位置是
		// (web, web-4)，永远收不到。线上证据（36 次）：
		//   {"channel":"agent","chat_id":"web:web-4",
		//    "msg":"Bg notifications: injected as ONE batched user message"}
		// 正确落点由 chatID 自身携带，所以 agent 前缀必须剥掉还原成
		// (web, web-4)，否则通知、user 看板回流、cascade 清理全部指错会话。
		if addr, ok := sessionAddress(originChannel, originChatID); ok {
			placeholder.parentKey = addr
		}
	}
	// ⛔ 2026-11-12 事故（用户上报）：重启后内存为空，`interactive=true` 会走"新建"路径，
	// 建出一个**空会话**并占住 key —— 而 restoreInteractiveTree 因"已在内存"跳过，
	// 注册表里那条记录的历史被永久遮蔽。agent 本想唤醒旧实例，却把它变成了新会话。
	//
	// 修法：内存里没有时先查注册表。有记录（且未被 unload）就按 restore 路径重建，
	// 之后下面的 LoadOrStore 会命中"已存在"分支 ⇒ 返回"用 send 继续"，
	// 而不是静默替换成空会话。
	// Sibling disambiguation: if two sibling sub-agents (different parentKey)
	// spawn the same (role, instance) under the same root chat, upgrade the new
	// child's key to its canonical hierarchical key so siblings never collide.
	if placeholder.parentKey != "" {
		if existingRaw, exists := a.interactiveSubAgents.Load(key); exists {
			if existingIA, ok := existingRaw.(*interactiveAgent); ok && existingIA != nil && !existingIA.isDestroyed() {
				existingIA.mu.Lock()
				existingParent := existingIA.parentKey
				existingIA.mu.Unlock()
				if existingParent != "" && existingParent != placeholder.parentKey {
					if pCh, pChat := splitParentKey(placeholder.parentKey); pCh != "" && pChat != "" {
						key = interactiveKey(pCh, pChat, roleName, instance)
					}
				}
			}
		}
	}
	a.restoreFromRegistryIfPresent(ctx, key, placeholder.parentKey, roleName)

	if existing, loaded := a.interactiveSubAgents.LoadOrStore(key, placeholder); loaded {
		// 墓碑上的会话（正在销毁）不算"已存在"：把它摘掉后重试一次，
		// 让 spawn 在"TTL 刚清理完 / unload 刚触发"的窗口里也能成功。
		if ia, _ := existing.(*interactiveAgent); ia != nil && ia.isDestroyed() {
			a.interactiveSubAgents.CompareAndDelete(key, existing)
			if _, loadedAgain := a.interactiveSubAgents.LoadOrStore(key, placeholder); !loadedAgain {
				loaded = false
			}
		}
		if loaded {
			return &channelpkg.OutboundMsg{
				Content: fmt.Sprintf("interactive session for role %q already exists (or was just restored from the registry after a restart — its history is intact). Use action=\"send\" to continue it. ⚠️ Do NOT create a new instance under the same key to \"reset\" it: action=\"unload\" marks it permanently unloaded and restart-recovery will skip it.", roleName),
			}, nil
		}
	}

	// Emit subagent_started event for instant sidebar push.
	a.emitSessionState(protocol.SessionEvent{
		Channel:    originChannel,
		ChatID:     originChatID,
		Action:     "subagent_started",
		Role:       roleName,
		Instance:   instance,
		SessionKey: key,
		ParentID:   a.subAgentEventParentID(placeholder.parentKey, originChatID),
	})

	// --- 阶段 2：锁外构建 config（不需要锁） ---
	parentCtx := a.buildParentToolContext(ctx, originChannel, originChatID, originSender, msg)

	cc := CallChainFromContext(ctx)
	if err := cc.CanSpawn(roleName, a.maxSubAgentDepth); err != nil {
		a.interactiveSubAgents.Delete(key)

		// Emit subagent_stopped event for instant sidebar push.
		// Parse key to extract channel, chatID, role, instance.
		// key format: "channel:chatID/roleName[:instance]"
		parts := strings.SplitN(key, ":", 2)
		chanPart := ""
		rest := key
		if len(parts) == 2 {
			chanPart = parts[0]
			rest = parts[1]
		}
		chatIDAndRole := strings.SplitN(rest, "/", 2)
		chatIDPart := rest
		rolePart := ""
		instPart := ""
		if len(chatIDAndRole) == 2 {
			chatIDPart = chatIDAndRole[0]
			roleAndInst := chatIDAndRole[1]
			riParts := strings.SplitN(roleAndInst, ":", 2)
			rolePart = riParts[0]
			if len(riParts) > 1 {
				instPart = riParts[1]
			}
		}
		a.emitSessionState(protocol.SessionEvent{
			Channel:    chanPart,
			ChatID:     chatIDPart,
			Action:     "subagent_stopped",
			Role:       rolePart,
			Instance:   instPart,
			SessionKey: key,
			ParentID:   chatIDPart,
		}) // 清理占位符
		return &channelpkg.OutboundMsg{Content: err.Error(), Error: err}, nil
	}
	// 生命周期语义（2026-10-26 用户令）：
	// interactive session 的存活区间 = spawn → unload。
	// **一轮 Run 结束不等于 creator 死亡**，所以子会话不得继承父 Run ctx 的
	// 取消信号 —— 否则父回合自然结束，子会话就被连带 kill。
	// 实测事故：首辅派工部，工部 37 秒后被 "background session cancelled (unload)"
	// 杀掉，恰好等于父那一轮的剩余时长。
	// WithoutCancel 保留全部 values（调用链 / UserContext / bgParentKey），
	// 只切断取消传播；显式销毁仍走 UnloadInteractiveSession → cancelChildSessions。
	subCtx := WithCallChain(context.WithoutCancel(ctx), cc.Spawn(roleName))

	// ⛔ 会话用户身份快照（2026-09-30 panic 根治）：Run ctx 从 agentCtx 派生时
	// 会丢 UserContext，嵌套 spawn 因此拿 nil panic（50/50）—— spawn 时把它存进
	// 会话，所有后续 Run ctx 派生（bg 首跑/续跑/fg 替换）都从这里携带。
	placeholder.userCtx = UserContextFromContext(subCtx)

	caps := tools.CapabilitiesFromMap(msg.Capabilities)
	subModel := ""
	if msg.Metadata != nil {
		subModel = msg.Metadata["model"]
	}
	cfg, err := a.buildSubAgentRunConfig(subCtx, parentCtx, msg.Content, msg.SystemPrompt, msg.AllowedTools, caps, roleName, true, instance, subModel)
	if err != nil {
		// 与 CanSpawn 失败同款清理：会话已 LoadOrStore 占位，必须摘除 + 侧栏收尾。
		a.interactiveSubAgents.Delete(key)
		a.emitSessionState(protocol.SessionEvent{
			Channel:    originChannel,
			ChatID:     originChatID,
			Action:     "subagent_stopped",
			Role:       roleName,
			Instance:   instance,
			SessionKey: key,
			ParentID:   originChatID,
		})
		return &channelpkg.OutboundMsg{Content: err.Error(), Error: err}, nil
	}

	// 首轮 Run 的触发来源：与 SendToInteractiveSession 同源（msg.Metadata）。
	// ⚠️ 它会随 placeholder.cfg 模板一起被后续 send 浅拷贝，但**不会残留** ——
	// send 路径每轮都无条件从 msg.Metadata 重算（见 SendToInteractiveSession）。
	cfg.TriggerSource = msg.Metadata[triggerSourceMetadataKey]

	// Update placeholder with cfg so GetAgentSessionDumpByFullKey returns the
	// correct model name, max context tokens, etc. — even during the first Run().
	// Without this, placeholder.cfg is nil, so ia.modelName() returns "" and the
	// TUI status bar falls back to the parent agent's default subscription model.
	placeholder.mu.Lock()
	placeholder.cfg = &cfg
	// Update placeholder with system prompt + user message so CLI session viewer
	// can display them while Run() is executing (before the full session data
	// replaces the placeholder).
	if len(cfg.Messages) > 0 {
		placeholder.systemPrompt = cfg.Messages[0]
	}
	if len(cfg.Messages) > 1 {
		placeholder.messages = []llm.ChatMessage{cfg.Messages[1]}
	}
	placeholder.mu.Unlock()

	// D-07：把本子代理的物理会话 key 交给它自己，供自激判定使用。
	cfg.CallerSessionKey = key

	// 持久化注册表：重启后据此重建这个子代理（幂等 upsert）。
	// 后台模式立刻启动 Run()，应记为 running，确保启动初期被强杀也能在重启后恢复。
	initialStatus := common.InteractiveAgentIdle
	if background {
		initialStatus = common.InteractiveAgentRunning
	}
	a.persistInteractiveAgent(placeholder, initialStatus)

	// Interactive SubAgent gets its own TenantSession for message persistence.
	// Channel="agent", ChatID=key → messages saved to DB like normal sessions.
	agentTenantSession, err := a.multiSession.GetOrCreateSession("agent", key)
	if err != nil {
		a.destroyInteractiveSession(key)
		return nil, fmt.Errorf("create agent tenant session: %w", err)
	}
	cfg.Session = agentTenantSession
	// Assign the per-session turn ID (covers BOTH Run paths — background 1032
	// and foreground 1311 share this cfg). turn_id=0 breaks the frontend's
	// turn↔iteration association (session view loses content/reasoning).
	a.assignSubAgentTurnID(&cfg, agentTenantSession)
	operationGate := a.sessionOperationGate("agent", key)
	if !operationGate.lock(ctx) {
		a.destroyInteractiveSession(key)
		return nil, ctx.Err()
	}
	gateOwned := true
	defer func() {
		if gateOwned {
			operationGate.unlock()
		}
	}()

	// Clear any stale messages from a previous session with the same key.
	// This can happen after server restart (DB retains old tenant data) or
	// if destroyInteractiveSession's DeleteTenant failed silently.
	if err := agentTenantSession.Clear(); err != nil {
		a.destroyInteractiveSession(key)
		return nil, fmt.Errorf("clear interactive agent tenant session: %w", err)
	}

	// === SubAgent fork: inherit conversation context from a source session ===
	// The fork reference (msg.Metadata["fork"]) is set by the SubAgent tool's
	// "fork" parameter. Resolution + copy happen AFTER Clear() (fresh session)
	// and BEFORE the task message is persisted, so the new session reads:
	//   [forked history (source turn IDs preserved)] → [task turn].
	// Anti-confusion contract: the sub-agent's system prompt gains an
	// inherited-context note, the forked history sits between system and task,
	// and the sub-agent keeps its OWN role identity.
	if forkRef := msg.Metadata["fork"]; forkRef != "" {
		srcSess, srcLabel, forkErr := a.resolveForkSourceSession(ctx, originChannel, originChatID, forkRef)
		if forkErr != nil {
			a.destroyInteractiveSession(key)
			return nil, fmt.Errorf("fork %q: %w", forkRef, forkErr)
		}
		forked, forkErr := copyForkMessages(srcSess, agentTenantSession)
		if forkErr != nil {
			a.destroyInteractiveSession(key)
			return nil, fmt.Errorf("fork %q: copy context: %w", forkRef, forkErr)
		}
		if len(forked) > 0 {
			// Rearrange cfg.Messages: [system, forked..., task].
			// buildSubAgentRunConfig set Messages = [system, user(task)].
			if len(cfg.Messages) >= 2 {
				sys := cfg.Messages[0]
				task := cfg.Messages[len(cfg.Messages)-1]
				sys.Content += forkContextNote(srcLabel, len(forked))
				cfg.Messages = append(append([]llm.ChatMessage{sys}, forked...), task)
			}
			// Forked messages carry SOURCE turn IDs — re-assign this Run's
			// turn after them so turn IDs stay monotonic (frontend grouping).
			a.assignSubAgentTurnID(&cfg, agentTenantSession)
			// Placeholder preview (CLI session viewer during Run) must include
			// the forked history, not just the task message.
			placeholder.mu.Lock()
			if len(cfg.Messages) > 1 {
				placeholder.messages = append([]llm.ChatMessage(nil), cfg.Messages[1:]...)
			}
			placeholder.mu.Unlock()
			log.WithFields(log.Fields{
				"key":           key,
				"fork":          forkRef,
				"source":        srcLabel,
				"fork_messages": len(forked),
			}).Info("SubAgent fork: copied source session context")
		} else {
			log.WithFields(log.Fields{"fork": forkRef, "source": srcLabel}).Info("SubAgent fork: source session empty, no context copied")
		}
	}

	// Eager-save user message so get_history returns it during Run().
	// Without this, the CLI shows "已加载 0 条历史消息" and the DB has no
	// user message turn boundary. Run()'s incremental persistence skips
	// messages[0:lastPersistedCount] which includes this user message.
	// TurnID stamp: without it the user row persists with turn_id=0 — the
	// frontend renders it below the assistant reply (the turn-0 row sorts
	// differently). Same fix as the main agent's eager-save stamp.
	userMsg := llm.NewUserMessage(msg.Content)
	userMsg.TurnID = cfg.TurnID
	if msg.Metadata != nil {
		userMsg.RecordData = msg.Metadata[bgNotificationPayloadMetadataKey]
	}
	historyID, err := agentTenantSession.AppendMessage(userMsg)
	if err != nil {
		a.destroyInteractiveSession(key)
		return nil, fmt.Errorf("append interactive agent user message: %w", err)
	}
	// The task user message is the LAST entry in cfg.Messages (fork places
	// forked history between system and task). Without fork it is at index 1.
	if taskIdx := len(cfg.Messages) - 1; taskIdx > 0 && cfg.Messages[taskIdx].Role == "user" {
		cfg.Messages[taskIdx].ID = historyID
		cfg.Messages[taskIdx].TurnID = cfg.TurnID
	}

	// Wire CLI progress + stream callbacks for ALL sessions (foreground and background).
	// ChatID-based filtering in handleProgressMsg ensures events route to the correct session view.
	// Without this, background sessions have no live progress when viewed via Ctrl+T panel.
	a.wireSubAgentProgress(key, originChatID, &cfg)

	// SubAgent 进度上报：优先使用父 Agent 注入的回调（避免并发 SubAgent 互相覆盖 patch），
	// 否则 fallback 到直接发送消息（非并行场景）。
	// 进度穿透：子 Agent 不仅上报自身进度，还注入回调到 subCtx 让更深层 SubAgent 也能递归穿透。
	// Background 模式例外：bg subagent 的进度不应穿透到父 agent 的 TUI。

	// Override SendFunc to route outbound via agent session's channel/chatID.
	// This makes agent session outbound go through the same pipeline as the main session.
	cfg.SendFunc = func(channel, chatID, content string, metadata ...map[string]string) error {
		return a.sendMessage("agent", key, content, metadata...)
	}

	// SubAgent 进度上报：注入 ProgressNotifier 和穿透回调
	subCtx = wireSubAgentProgress(ctx, subCtx, &cfg, cc, roleName, instance, key, background)

	// --- 阶段 3：执行 Run ---
	preLen := len(cfg.Messages)

	if background {
		// Background mode: launch Run in goroutine, return immediately.
		// Lifecycle rule (2026-10-26 用户令修订)：
		// **子会话的寿命跟着父会话的 unload，而不是父的某一轮 Run。**
		// - First level: ctx is per-request (no marker) → derive from Agent-level ctx
		//   so the session survives across multiple parent requests.
		// - Nested level: ctx 带 bg 标记 → 仍然取父 ctx 的 values（调用链/身份），
		//   但取消传播已在 SpawnInteractiveSession 里用 WithoutCancel 切断，
		//   因此父回合结束不会杀死子会话；父 unload 时由 cancelChildSessions 显式级联。
		// - Agent exit: agentCancel() 仍会级联第一层，进程随之退出。
		var bgBase context.Context
		if ctx.Value(bgSessionCtxKey{}) != nil {
			// Nested: 父是 bg session。
			// ⛔ 2026-10-26 第二次修：这里原来直接 `bgBase = ctx`，而 ctx 是**父这一轮的
			// runCtx**（父回合结束时 runCancel 会取消它）。上一版只改了 subCtx，
			// 但这行又从裸 ctx 重新派生，等于把切断的取消传播又接回去了 ——
			// 实测后果：首辅回合结束 → 它派的工部被 cancel → 走 unload 分支销毁
			// （日志 "background session cancelled (unload)"），工部死在写测试中途。
			// 现在同样切断取消传播（保留调用链/UserContext），父 unload 时由
			// cancelChildSessions 显式级联。
			bgBase = context.WithoutCancel(ctx)
		} else {
			// First level: derive from Agent lifecycle
			bgBase = a.agentCtx
		}
		if bgBase == nil {
			bgBase = context.Background() // safety fallback for tests
		}
		runCtx, runCancel := context.WithCancel(bgBase)
		// Ensure nested bg sessions (detached from parent turn cancel via
		// WithoutCancel) still cancel cleanly when Agent.Close() cancels agentCtx.
		if ctx.Value(bgSessionCtxKey{}) != nil && a.agentCtx != nil {
			go func(agentDone <-chan struct{}, runDone <-chan struct{}, cancel context.CancelFunc) {
				select {
				case <-agentDone:
					cancel()
				case <-runDone:
				}
			}(a.agentCtx.Done(), runCtx.Done(), runCancel)
		}
		// Mark this context as a bg session context for nested detection
		runCtx = context.WithValue(runCtx, bgSessionCtxKey{}, true)
		// Store own key so nested bg sessions can identify this as parent
		runCtx = context.WithValue(runCtx, bgParentKey{}, key)
		// Copy call chain into derived context
		runCtx = WithCallChain(runCtx, CallChainFromContext(subCtx))
		// ⛔ UserContext 携带（2026-09-30 panic 根治）：bgBase 取自 agentCtx，
		// 不含 UserContext —— 嵌套 spawn（SubAgent 工具 → buildSubAgentRunConfig）
		// 拿 nil 接收者 panic（生产 50/50）。从会话身份快照重新携带。
		if placeholder.userCtx != nil {
			runCtx = WithUserContext(runCtx, placeholder.userCtx)
		}

		placeholder.mu.Lock()
		placeholder.cancelCurrent = runCancel
		placeholder.running = true
		placeholder.mu.Unlock()

		// Wire incremental snapshot callback so iteration history is visible
		// during Run(), not only after it completes.
		// Also send progress notifications to the parent agent via BgTaskManager.
		sessionKey := sessionaddr.Key(originChannel, originChatID)
		notifyMgr := a.bgTaskMgr.Load()
		cfg.OnIterationSnapshot = func(snap IterationSnapshot) {
			placeholder.mu.Lock()
			placeholder.iterationHistory = append(placeholder.iterationHistory, snap)
			placeholder.mu.Unlock()
		}

		gateOwned = false

		// Register this background sub-agent as a waitable task so the parent
		// agent can task_wait / task_status it (same as Shell background tasks).
		// task_id is returned in the spawn message below. Stored on the session
		// so unload/shutdown paths can close its done channel (otherwise
		// task_wait would block until timeout).
		var bgTask *tools.SubAgentTask
		if notifyMgr != nil {
			bgTask = notifyMgr.RegisterSubAgentTask("", sessionKey, originSender, roleName, instance, runCancel)
			placeholder.mu.Lock()
			placeholder.bgTask = bgTask
			placeholder.mu.Unlock()
		}

		go func() {
			defer operationGate.unlock()
			startTime := time.Now()
			defer func() {
				if r := recover(); r != nil {
					clipanic.Report("agent.interactive.RunBackgroundSession", fmt.Sprintf("%s:%s", roleName, instance), r)
					log.WithFields(log.Fields{
						"role":     roleName,
						"instance": instance,
						"panic":    r,
					}).Error("Background interactive session Run() panicked")
					// Prevent zombie session: clean up state so send/spawn can proceed
					placeholder.mu.Lock()
					placeholder.running = false
					placeholder.lastUsed = time.Now() // 收尾即活动：TTL 从「最后一次活动」算，不是「最后一次 send」
					placeholder.cancelCurrent = nil
					placeholder.lastError = fmt.Sprintf("panic: %v", r)
					placeholder.mu.Unlock()
					runCancel()
					// Cascade: clean up children and remove self from panel
					a.cancelChildSessions(key)
					a.destroyInteractiveSession(key)
					// Close the waitable task (done channel) so task_wait unblocks.
					if bgTask != nil {
						notifyMgr.CloseSubAgentTask(bgTask.ID, tools.BgTaskError, fmt.Sprintf("Panic: %v", r))
					}
					// Notify parent — panic 路径**无条件照发**（cron turn 也发）：
					// 异常必须让上层知道；抑制只针对正常/中断收尾。
					if notifyMgr != nil {
						notifyMgr.SendSubAgentNotify(&tools.SubAgentBgNotify{
							Key:       placeholder.parentKey,
							ParentKey: placeholder.parentKey,
							Type:      tools.SubAgentBgNotifyCompleted,
							Role:      roleName,
							Instance:  instance,
							Content:   fmt.Sprintf("Panic: %v", r),
							Elapsed:   time.Since(startTime),
							Sid:       originSender,
							Task:      msg.Content,
						})
					}
					// subagent_stopped(removed=true) is emitted by
					// destroyInteractiveSession above — no duplicate emit here.
				}
			}()

			// Wire DrainBgNotifications so pending messages (sent via action=send
			// while this Run is in progress) are injected between iterations.
			cfg.DrainBgNotifications = placeholder.wirePendingMessageDrain(sessionKey)

			out := Run(runCtx, cfg)

			// Check cancellation BEFORE calling runCancel().
			// runCancel() cancels the context, making runCtx.Err() always non-nil.
			// We need to know if Run() was cancelled externally (parent unload,
			// agent shutdown) vs completed naturally — only externally cancelled
			// sessions should be destroyed.
			cancelled := runCtx.Err() != nil
			runCancel()

			// Notify parent agent about completion — but ONLY for natural
			// completion or interrupt. Unload/shutdown notifications cause
			// the parent agent to see stale "[SubAgent X completed]" messages
			// and try to "clean up" agents that are already gone, producing
			// endless "agent still running" hallucinations.
			//
			// cron turn（且没有真实用户输入并入）不通知父会话：
			// 定时任务不该把父会话唤醒一轮 LLM（见 trigger_source.go）。
			if notifyMgr != nil && !cancelled && shouldNotifyParent(&cfg, placeholder.userInputJoined.Load()) {
				content := out.Content
				if out.Error != nil {
					content = fmt.Sprintf("Error: %v\n%s", out.Error, out.Content)
				}
				// Do NOT truncate here. This content is stored on the task AND
				// sent as the completion notification, and the notification path
				// runs it through OffloadStore.MaybeOffload — which swaps an
				// oversized payload for an `📂 [offload:id] … Use
				// offload_recall(id=…) to retrieve the full content.` marker.
				// Pre-truncating (it used to cut at 2000 bytes with a vague
				// "use inspect for details") meant the tail never reached disk,
				// so offload_recall could not recover it at all.
				// Close the waitable task so task_wait unblocks with the result.
				if bgTask != nil {
					status := tools.BgTaskDone
					if out.Error != nil {
						status = tools.BgTaskError
					}
					notifyMgr.CloseSubAgentTask(bgTask.ID, status, content)
				}
				notifyMgr.SendSubAgentNotify(&tools.SubAgentBgNotify{
					Key:       placeholder.parentKey,
					ParentKey: placeholder.parentKey,
					Type:      tools.SubAgentBgNotifyCompleted,
					Role:      roleName,
					Instance:  instance,
					Content:   content,
					Elapsed:   time.Since(startTime),
					Sid:       originSender,
					Task:      msg.Content,
				})
			}

			if cancelled {
				// Context was cancelled. Two possible causes:
				// 1. InterruptInteractiveSession → ia.interrupted=true → notify + keep session
				// 2. UnloadInteractiveSession / agent shutdown → ia.interrupted=false → destroy
				placeholder.mu.Lock()
				wasInterrupted := placeholder.interrupted
				placeholder.running = false
				placeholder.lastUsed = time.Now() // 收尾即活动：TTL 从「最后一次活动」算，不是「最后一次 send」
				placeholder.cancelCurrent = nil
				placeholder.interrupted = false // reset for next send

				if wasInterrupted {
					appended, appendErr := appendInteractiveInterruption(agentTenantSession, out.Content)
					if appendErr != nil {
						placeholder.lastError = fmt.Sprintf("append interruption history: %v", appendErr)
						if persisted, loadErr := agentTenantSession.GetMessages(); loadErr == nil {
							placeholder.messages = persisted
						}
					} else {
						placeholder.messages = append(placeholder.messages, appended...)
					}
				}
				placeholder.mu.Unlock()

				if wasInterrupted {
					// Send PhaseDone to CLI so the TUI properly ends the turn
					// (sets m.typing=false, snapshots iterations). Without this,
					// the TUI stays in "typing" state and the auto-start guard
					// doesn't trigger when the next Run starts.
					a.sendSubAgentPhaseDone(key)

					// Interrupt: notify parent so it knows the agent stopped.
					// The session stays for future "send" interactions.
					// cron turn（无真实用户输入并入）不吵父会话 —— 与同函数另外两处
					// 守卫一致；panic 路径才保留无条件照发（异常必须让上层知道）。
					if notifyMgr != nil && shouldNotifyParent(&cfg, placeholder.userInputJoined.Load()) {
						content := out.Content
						if out.Error != nil {
							content = fmt.Sprintf("Error: %v\n%s", out.Error, out.Content)
						}
						content = "[interrupted] " + content
						// No pre-truncation: this becomes the sub-agent
						// completion notification, which flows through
						// OffloadStore.MaybeOffload and gets a working
						// `offload_recall(id=…)` marker when oversized. Cutting
						// here (byte slice, vague hint) destroyed the tail before
						// it could ever reach disk.
						// Close the waitable task (interrupt = done with error content).
						if bgTask != nil {
							notifyMgr.CloseSubAgentTask(bgTask.ID, tools.BgTaskDone, content)
						}
						notifyMgr.SendSubAgentNotify(&tools.SubAgentBgNotify{
							Key:       placeholder.parentKey,
							ParentKey: placeholder.parentKey,
							Type:      tools.SubAgentBgNotifyCompleted,
							Role:      roleName,
							Instance:  instance,
							Content:   content,
							Elapsed:   time.Since(startTime),
							Sid:       originSender,
							Task:      msg.Content,
						})
					}
					log.WithFields(log.Fields{
						"role":     roleName,
						"instance": instance,
						"key":      key,
					}).Info("Background interactive session interrupted, session preserved for future send")
					// Emit subagent_stopped so sidebar updates immediately (busy→idle)
					a.emitSessionState(protocol.SessionEvent{
						Channel:    originChannel,
						ChatID:     originChatID,
						Action:     "subagent_stopped",
						Role:       roleName,
						Instance:   instance,
						SessionKey: key,
						ParentID:   a.subAgentEventParentID(placeholder.parentKey, originChatID),
					})
					return
				}

				// Graceful shutdown for restart: preserve the interactive session and
				// mark it interrupted (with its TurnID) so the new process can restore
				// and auto-resume it — do NOT destroy the session DB or mark unloaded.
				if a.IsShuttingDown() {
					a.markPersistedAgentStatus(placeholder, common.InteractiveAgentInterrupted, cfg.TurnID)
					log.WithFields(log.Fields{
						"role":     roleName,
						"instance": instance,
						"key":      key,
						"turn_id":  cfg.TurnID,
					}).Info("Background interactive session paused for graceful shutdown (will resume after restart)")
					return
				}

				// Unload/shutdown: NO notification — the parent already knows
				// (it triggered the unload). Sending a notification would cause
				// the parent agent to see "[SubAgent completed]" and try to
				// "clean up" agents that are already destroyed.
				// Check if key still exists — UnloadInteractiveSession may have
				// already cleaned up this session, preventing duplicate cleanup.
				if _, ok := a.interactiveSubAgents.Load(key); !ok {
					return
				}
				// Close the waitable task so a pending task_wait unblocks instead
				// of blocking until its timeout (unload/shutdown = task killed).
				if bgTask != nil {
					notifyMgr.CloseSubAgentTask(bgTask.ID, tools.BgTaskKilled, "background session cancelled (unload)")
				}
				a.cancelChildSessions(key)
				a.destroyInteractiveSession(key)
				log.WithFields(log.Fields{
					"role":     roleName,
					"instance": instance,
					"key":      key,
				}).Info("Background interactive session cancelled (unload), removed from panel")
				return
			}

			// Natural completion: session stays for future "send" interactions.
			// Drain any pending messages that arrived during the final text-only
			// iteration (when postToolProcessing never ran) so they are never stranded.
			var strandedPending []pendingUserMsg
			var spawnWaiters []chan interactiveTurnOutcome
			var writeBackOK bool
			func() {
				placeholder.mu.Lock()
				defer placeholder.mu.Unlock()

				if placeholder.isDestroyed() {
					placeholder.running = false
					placeholder.lastUsed = time.Now()
					placeholder.cancelCurrent = nil
					placeholder.lastError = destroyedSessionError(key, roleName, instance).Error()
					spawnWaiters = placeholder.replyWaiters
					placeholder.replyWaiters = nil
					log.WithFields(log.Fields{"key": key, "role": roleName, "instance": instance}).
						Warn("bg spawn Run finished after its session was destroyed — result dropped")
					return
				}

				placeholder.running = false
				placeholder.lastUsed = time.Now()
				placeholder.cancelCurrent = nil
				placeholder.lastReply = out.Content
				placeholder.promptTokens = out.LastPromptTokens
				placeholder.completionTokens = out.LastCompletionTokens

				if out.Error != nil {
					placeholder.lastError = out.Error.Error()
				} else {
					placeholder.lastError = ""
				}

				var newMsgs []llm.ChatMessage
				if len(out.Messages) < preLen {
					newMsgs = make([]llm.ChatMessage, len(out.Messages))
					copy(newMsgs, out.Messages)
				} else {
					if preLen > 1 {
						newMsgs = append(newMsgs, cfg.Messages[1:preLen]...)
					}
					if len(out.Messages) > preLen {
						newMsgs = append(newMsgs, out.Messages[preLen:]...)
					}
				}
				if out.Content != "" {
					if len(newMsgs) == 0 || newMsgs[len(newMsgs)-1].Content != out.Content || newMsgs[len(newMsgs)-1].Role != "assistant" {
						finalMsg := llm.NewAssistantMessage(out.Content)
						finalMsg.TurnID = cfg.TurnID
						newMsgs = append(newMsgs, finalMsg)
					}
				}
				if out.Content != "" && len(newMsgs) > 0 {
					if out.ReasoningContent != "" {
						newMsgs[len(newMsgs)-1].ReasoningContent = out.ReasoningContent
					}
					if len(out.ReasoningItems) > 0 {
						newMsgs[len(newMsgs)-1].ReasoningItems = out.ReasoningItems
					}
				}
				if agentTenantSession != nil && out.Content != "" {
					assistantMsg := llm.NewAssistantMessage(out.Content)
					assistantMsg.ReasoningContent = out.ReasoningContent
					assistantMsg.ReasoningItems = out.ReasoningItems
					assistantMsg.TurnID = cfg.TurnID
					if len(out.IterationHistory) > 0 {
						if jsonBytes, err := json.Marshal(out.IterationHistory); err == nil {
							assistantMsg.Detail = string(jsonBytes)
						}
					}
					historyID, err := agentTenantSession.AppendMessage(assistantMsg)
					if err != nil {
						placeholder.lastError = fmt.Sprintf("append bg interactive agent assistant message: %v", err)
						if persisted, loadErr := agentTenantSession.GetMessages(); loadErr == nil {
							placeholder.messages = persisted
						}
						spawnWaiters = placeholder.replyWaiters
						placeholder.replyWaiters = nil
						return
					}
					if len(newMsgs) > 0 && newMsgs[len(newMsgs)-1].Role == "assistant" && newMsgs[len(newMsgs)-1].Content == out.Content {
						newMsgs[len(newMsgs)-1].ID = historyID
					}
				}
				placeholder.messages = newMsgs
				if len(cfg.Messages) > 0 {
					placeholder.systemPrompt = cfg.Messages[0]
				}
				placeholder.cfg = &cfg
				placeholder.cfg.Messages = nil
				spawnWaiters = placeholder.replyWaiters
				placeholder.replyWaiters = nil
				if len(placeholder.pendingMessages) > 0 {
					strandedPending = placeholder.pendingMessages
					placeholder.pendingMessages = nil
				}
				writeBackOK = true

				a.emitSessionState(protocol.SessionEvent{
					Channel:    originChannel,
					ChatID:     originChatID,
					Action:     "subagent_stopped",
					Role:       roleName,
					Instance:   instance,
					SessionKey: key,
					ParentID:   a.subAgentEventParentID(placeholder.parentKey, originChatID),
				})
			}()
			notifyReplyWaiters(spawnWaiters, out.Content, out.Error)
			if writeBackOK {
				a.markPersistedAgentStatus(placeholder, common.InteractiveAgentIdle, 0)
			}
			if len(strandedPending) > 0 {
				a.resumeStrandedSubAgentPendingMessages(key, originSender, strandedPending)
			}
		}()

		log.WithFields(log.Fields{
			"role":       roleName,
			"instance":   instance,
			"background": true,
			"task_id":    bgTaskID(bgTask),
		}).Info("Interactive session spawned in background")

		msgText := fmt.Sprintf("Interactive sub-agent %q (instance=%q) started in background. Use action=\"inspect\" to check progress, action=\"send\" to send messages, action=\"interrupt\" to interrupt, or action=\"unload\" to terminate.", roleName, instance)
		if bgTask != nil {
			msgText += bgSpawnMessage(bgTask.ID)
		}
		return &channelpkg.OutboundMsg{
			Content: msgText,
		}, nil
	}

	// Foreground mode: execute synchronously
	// Wrap subCtx with a session-scoped context that carries bgSessionCtxKey
	// and bgParentKey so that any SubAgents spawned during this Run derive
	// their lifecycle from THIS session — not from a grandparent. Without
	// this wrapper, a foreground SubAgent B (child of A) that creates C would
	// have C's context chain point directly to A, so B's completion would NOT
	// cancel C, violating the "subagents never outlive their creator" invariant.
	fgRunCtx, fgRunCancel := context.WithCancel(subCtx)
	fgRunCtx = context.WithValue(fgRunCtx, bgSessionCtxKey{}, true)
	fgRunCtx = context.WithValue(fgRunCtx, bgParentKey{}, key)
	// Preserve call chain from subCtx
	fgRunCtx = WithCallChain(fgRunCtx, CallChainFromContext(subCtx))

	placeholder.mu.Lock()
	placeholder.running = true
	placeholder.cancelCurrent = fgRunCancel
	placeholder.mu.Unlock()

	// Wire DrainBgNotifications so pending messages (sent via action=send
	// while this Run is in progress) are injected between iterations.
	fgSessionKey := sessionaddr.Key(originChannel, originChatID)
	cfg.DrainBgNotifications = placeholder.wirePendingMessageDrain(fgSessionKey)

	out := Run(fgRunCtx, cfg)

	// Cancel the foreground session context so any child SubAgents spawned
	// during this Run are notified that their creator has finished.
	fgRunCancel()

	placeholder.mu.Lock()
	placeholder.running = false
	placeholder.lastUsed = time.Now() // 收尾即活动：TTL 从「最后一次活动」算，不是「最后一次 send」
	placeholder.cancelCurrent = nil
	placeholder.mu.Unlock()

	// 会话在 Run 期间被销毁：不再做后续写回（库已 close），改为明确错误返回。
	if placeholder.isDestroyed() {
		destroyedErr := destroyedSessionError(key, roleName, instance)
		log.WithFields(log.Fields{"key": key, "role": roleName, "instance": instance}).
			Warn("fg spawn Run finished after its session was destroyed — result dropped")
		a.cancelChildSessions(key)
		return &channelpkg.OutboundMsg{Content: destroyedErr.Error(), Error: destroyedErr}, nil
	}

	// 不再在此级联销毁子会话：本轮的结束只是"这一轮做完了"，
	// 父会话仍未 unload，子会话应当继续存活（生命周期 = spawn → unload）。
	// 显式销毁路径：UnloadInteractiveSession → cancelChildSessions。

	if out.Error != nil {
		a.destroyInteractiveSession(key) // 清理占位符 + tenant session
		// BUG FIX: 在 Content 中附加错误标注，确保主 Agent LLM 能识别异常状态
		content := out.Content
		if content == "" {
			content = "⚠️ Interactive SubAgent 执行失败。"
		}
		content += fmt.Sprintf("\n\n> ❌ SubAgent Error: %v", out.Error)
		out.Content = content
		return out.OutboundMsg, nil
	}

	// --- 阶段 4：替换占位符为完整 session 数据 ---
	var newMessages []llm.ChatMessage
	// Include the initial non-system messages (fork context + task user message)
	// so GetAgentSessionDump shows what the session started with. cfg.Messages[0]
	// is the system prompt (stored separately). With fork, [1:preLen] covers the
	// full inherited prefix; without fork it is just the task user message.
	if preLen > 1 {
		newMessages = append(newMessages, cfg.Messages[1:preLen]...)
	}
	if len(out.Messages) > preLen {
		newMessages = append(newMessages, out.Messages[preLen:]...)
	}

	ia := &interactiveAgent{
		roleName:         roleName,
		instance:         instance,
		messages:         newMessages,
		iterationHistory: out.IterationHistory,
		cfg:              &cfg,
		subID:            cfg.SubID,
		lastUsed:         time.Now(),
		lastReply:        out.Content,
		background:       false,
		parentKey:        placeholder.parentKey, // preserve parent key for cascade cleanup
		groupID:          placeholder.groupID,   // preserve group membership
		userCtx:          placeholder.userCtx,   // 会话用户身份快照（嵌套 spawn 的模型解析依赖）
	}
	if len(cfg.Messages) > 0 {
		ia.systemPrompt = cfg.Messages[0]
	}
	ia.cfg.Messages = nil // 避免与 ia.messages 重复（实际消息在 ia.messages 中）
	// Append final assistant reply so GetAgentSessionDumpByFullKey returns it.
	// out.Messages (from Run) excludes the final text-only response — it's only
	// in out.Content / buildOutput. Without this, switching away and back loses
	// the assistant's final reply.
	// Persist final assistant message with iteration history as Detail,
	// same as the main agent does in handleInboundMessage (agent.go:1884).
	// The incremental persistence in postToolProcessing saves assistant messages
	// WITHOUT Detail — this adds the one with full iteration history.
	if agentTenantSession != nil && out.Content != "" {
		assistantMsg := llm.NewAssistantMessage(out.Content)
		assistantMsg.ReasoningContent = out.ReasoningContent
		assistantMsg.ReasoningItems = out.ReasoningItems
		// TurnID stamp — same fix as the background path above (turn_id=0 rows
		// render above the user message in the session view).
		assistantMsg.TurnID = cfg.TurnID
		if len(out.IterationHistory) > 0 {
			if jsonBytes, err := json.Marshal(out.IterationHistory); err == nil {
				assistantMsg.Detail = string(jsonBytes)
			}
		}
		historyID, err := agentTenantSession.AppendMessage(assistantMsg)
		if err != nil {
			a.destroyInteractiveSession(key)
			return nil, fmt.Errorf("append interactive agent assistant message: %w", err)
		}
		assistantMsg.ID = historyID
		ia.messages = append(ia.messages, assistantMsg)
	} else if out.Content != "" {
		assistantMsg := llm.NewAssistantMessage(out.Content)
		assistantMsg.ReasoningContent = out.ReasoningContent
		assistantMsg.ReasoningItems = out.ReasoningItems
		assistantMsg.TurnID = cfg.TurnID
		ia.messages = append(ia.messages, assistantMsg)
	}
	// Publish only the fully initialized state. Readers can never observe the
	// final assistant reply before its durable HistoryID has been assigned.
	a.interactiveSubAgents.Store(key, ia)

	log.WithFields(log.Fields{
		"role":     roleName,
		"messages": len(ia.messages),
	}).Info("Interactive session spawned")

	return out.OutboundMsg, nil
}

// ContinueInteractiveSession continues an active interactive SubAgent by its
// full canonical key. This is the UI/RPC entry point; it deliberately bypasses
// RunningInteractiveSession identifies an interactive sub-agent that is
// currently mid-Run so graceful shutdown can record it in pending_resumes.
type RunningInteractiveSession struct {
	Key      string
	SenderID string
}

// RunningInteractiveSessions snapshots all live, non-destroyed interactive
// sub-agent sessions whose Run goroutine is currently executing.
func (a *Agent) RunningInteractiveSessions() []RunningInteractiveSession {
	if a == nil {
		return nil
	}
	var out []RunningInteractiveSession
	a.interactiveSubAgents.Range(func(k, v any) bool {
		key, ok := k.(string)
		if !ok || key == "" {
			return true
		}
		ia, ok := v.(*interactiveAgent)
		if !ok || ia == nil || ia.isDestroyed() {
			return true
		}
		ia.mu.Lock()
		running := ia.running
		senderID := ""
		if ia.userCtx != nil && ia.userCtx.SenderID != "" {
			senderID = ia.userCtx.SenderID
		} else if ia.cfg != nil {
			senderID = ia.cfg.SenderID
		}
		ia.mu.Unlock()
		if running {
			out = append(out, RunningInteractiveSession{Key: key, SenderID: senderID})
		}
		return true
	})
	return out
}

// ResumeInteractiveSession restores an interactive sub-agent interrupted by a
// graceful server restart and drives it asynchronously via SendToInteractiveSession
// with resume_turn=true (continuing the same TurnID + IterationStart, without
// appending an empty user message). Unlike bus.Inbound("agent"), this directly
// drives the interactive session and delivers completion back to its parent.
func (a *Agent) ResumeInteractiveSession(ctx context.Context, fullKey, senderID string) error {
	if a == nil || fullKey == "" {
		return fmt.Errorf("full_key is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ia, ok := a.ensureInteractiveSession(ctx, fullKey, senderID)
	if !ok || ia == nil {
		return fmt.Errorf("failed to restore interactive session %q", fullKey)
	}
	if ia.isDestroyed() {
		return destroyedSessionError(fullKey, ia.roleName, ia.instance)
	}

	ia.mu.Lock()
	if ia.running {
		ia.mu.Unlock()
		return nil
	}
	roleName := ia.roleName
	instance := ia.instance
	initialized := ia.cfg != nil
	if senderID == "" {
		if ia.userCtx != nil && ia.userCtx.SenderID != "" {
			senderID = ia.userCtx.SenderID
		} else if ia.cfg != nil {
			senderID = ia.cfg.SenderID
		}
	}
	ia.mu.Unlock()
	if !initialized {
		return fmt.Errorf("interactive session %q is still initializing", fullKey)
	}

	parentChannel, parentChatID := parseInteractiveKeyParent(fullKey)
	if parentChannel == "" || parentChatID == "" || roleName == "" {
		return fmt.Errorf("invalid interactive session key %q", fullKey)
	}

	metadata := map[string]string{
		"resume_turn": "true",
	}
	if instance != "" {
		metadata["instance_id"] = instance
	}
	exactCtx := context.WithValue(ctx, exactInteractiveTarget{}, fullKey)
	out, err := a.SendToInteractiveSession(exactCtx, roleName, bus.InboundMessage{
		Channel:    parentChannel,
		ChatID:     parentChatID,
		SenderID:   senderID,
		SenderName: "System Resume",
		ChatType:   "p2p",
		Content:    "",
		Metadata:   metadata,
		Time:       time.Now(),
	})
	if err != nil {
		return err
	}
	if out != nil && out.Error != nil {
		return out.Error
	}
	return nil
}

// generic inbound routing so the content cannot start a separate agent session.
// A nil result means the asynchronous continuation was accepted, not completed.
func (a *Agent) ContinueInteractiveSession(ctx context.Context, fullKey, content, senderID string) error {
	return a.ContinueInteractiveSessionWithMetadata(ctx, fullKey, content, senderID, nil)
}

func (a *Agent) ContinueInteractiveSessionWithMetadata(ctx context.Context, fullKey, content, senderID string, extraMeta map[string]string) error {
	if fullKey == "" {
		return fmt.Errorf("full_key is required")
	}
	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("content is required")
	}

	value, ok := a.interactiveSubAgents.Load(fullKey)
	if !ok {
		// 收口：完整地址 miss 时按 key 里的 (role, instance) best-effort 兜底
		// （调用方给的 key 可能来自旧上下文或漏字段）。
		ch, chat, role, inst := parseInteractiveKeyTail(fullKey)
		if alt, rerr := a.resolveInteractiveSessionKey(ch, chat, role, inst); rerr == nil {
			if v2, ok2 := a.interactiveSubAgents.Load(alt); ok2 {
				value, ok, fullKey = v2, true, alt
			}
		}
	}
	if !ok {
		return fmt.Errorf("no active interactive session for %q", fullKey)
	}
	ia, ok := value.(*interactiveAgent)
	if !ok || ia == nil {
		return fmt.Errorf("corrupted interactive session %q", fullKey)
	}
	if ia.isDestroyed() {
		return destroyedSessionError(fullKey, ia.roleName, ia.instance)
	}

	ia.mu.Lock()
	roleName := ia.roleName
	instance := ia.instance
	initialized := ia.cfg != nil
	ia.mu.Unlock()
	if !initialized {
		return fmt.Errorf("interactive session %q is still initializing", fullKey)
	}

	parentChannel, parentChatID := parseInteractiveKeyParent(fullKey)
	if parentChannel == "" || parentChatID == "" || roleName == "" ||
		interactiveKey(parentChannel, parentChatID, roleName, instance) != fullKey {
		return fmt.Errorf("invalid interactive session key %q", fullKey)
	}

	var metadata map[string]string
	if instance != "" || len(extraMeta) > 0 {
		metadata = make(map[string]string, len(extraMeta)+1)
		for k, v := range extraMeta {
			metadata[k] = v
		}
		if instance != "" {
			metadata["instance_id"] = instance
		}
	}
	out, err := a.SendToInteractiveSession(ctx, roleName, bus.InboundMessage{
		Channel:    parentChannel,
		ChatID:     parentChatID,
		SenderID:   senderID,
		SenderName: "Interactive User",
		ChatType:   "p2p",
		Content:    content,
		Metadata:   metadata,
		Time:       time.Now(),
	})
	if err != nil {
		return err
	}
	if out != nil && out.Error != nil {
		return out.Error
	}
	if current, exists := a.interactiveSubAgents.Load(fullKey); !exists || current != value {
		return fmt.Errorf("no active interactive session for %q", fullKey)
	}
	if out == nil {
		return fmt.Errorf("interactive session %q did not accept the continuation", fullKey)
	}
	return nil
}

// SendToInteractiveSession 向已有的 interactive session 发送新消息。
// subAgentSendAckWait bounds how long a queued SubAgent message waits for the
// run loop's drain ack. Beyond it the tool returns immediately ("queued") while
// the message STAYS in pendingMessages for the next iteration boundary — an
// unbounded wait here made the SubAgent tool hang (user report 2026-09-14).
const subAgentSendAckWait = 3 * time.Second

func (a *Agent) SendToInteractiveSession(
	ctx context.Context,
	roleName string,
	msg bus.InboundMessage,
) (*channelpkg.OutboundMsg, error) {
	originChannel, originChatID, originSender := resolveOriginIDs(msg)
	instance := msg.Metadata["instance_id"]

	// structuredReceipt：这是「已落库的结构化回执」的空注入（卡片批复/回答回流）。
	// 历史行本身就是唯一可读副本（本轮会从库重建 cfg.Messages），因此**不得**再
	// 追加一条空 user 消息 —— 否则 prompt 里多一条空 user，且同一回执被表示两遍。
	// 与主路径 processMessage 的 structured_delivery 契约逐条对齐。
	structuredReceipt := strings.TrimSpace(msg.Content) == "" &&
		msg.Metadata != nil && msg.Metadata["structured_delivery"] == "true"
	// resumeTurn：服务端重启后自动续跑被中断的交互式子代理（由 ResumeInteractiveSession 触发）。
	// 与 structuredReceipt 一样不追加空 user 消息，且复用中断前的 TurnID 与 IterationStart。
	resumeTurn := strings.TrimSpace(msg.Content) == "" &&
		msg.Metadata != nil && msg.Metadata["resume_turn"] == "true"
	skipUserAppend := structuredReceipt || resumeTurn

	// 唯一解析器（与 inspect/interrupt/unload 同一实现）：精确地址 → best-effort
	// 匹配（漏传 role 也能命中）→ 0 个/多个才报错（列出 available/candidates）。
	exact, _ := ctx.Value(exactInteractiveTarget{}).(string)
	var key string
	var resolveErr error
	if exact != "" {
		key = exact
		// 精确地址同样必须**先复活再看**（唯一入口 ensureInteractiveSession）：
		// 旧实现在内存 miss 就直接报 "no longer exists" —— 进程重启后内存本来就是空
		// 的，于是所有精确投递（结构化回执、owner 路由）都会被判成"会话已死"。
		if _, ok := a.ensureInteractiveSession(ctx, key, originSender); !ok {
			resolveErr = fmt.Errorf("exact interactive target %q no longer exists", key)
		}
	} else {
		key, resolveErr = a.resolveInteractiveSessionKey(originChannel, originChatID, roleName, instance)
	}
	if resolveErr != nil && exact == "" {
		// ⛔ 2026-11-12 事故：重启后内存为空，而 restoreInteractiveTree 只在
		// processMessage 入口跑 —— 直接 send 会报 "no sub-agent with instance=…"，
		// agent 据此以为实例不存在，转而去 interactive=true 新建（那会丢历史）。
		// 这里在**解析失败时按需恢复一次再重试**，把"重启后未恢复"在调用点解决掉。
		if a.restoreTreeOnDemand(ctx, originChannel, originChatID) {
			if k2, e2 := a.resolveInteractiveSessionKey(originChannel, originChatID, roleName, instance); e2 == nil {
				key, resolveErr = k2, nil
			}
		}
	}
	if resolveErr != nil {
		return &channelpkg.OutboundMsg{
			Content: resolveErr.Error() + "（已尝试按注册表恢复仍未找到；不要用 interactive=true 新建同名实例——那会遮蔽可能存在的历史，除非确认该实例从未存在过）",
			Error:   resolveErr,
		}, nil
	}

	val, ok := a.interactiveSubAgents.Load(key)
	if !ok {
		// 解析成功到 Load 之间被并发卸载（TTL / 级联 destroy / unload）。
		err := fmt.Errorf("no active interactive session for role %q (instance=%q)", roleName, instance)
		return &channelpkg.OutboundMsg{
			Content: err.Error(),
			Error:   err,
		}, nil
	}

	ia, ok := val.(*interactiveAgent)
	if !ok || ia == nil {
		a.interactiveSubAgents.Delete(key)
		err := fmt.Errorf("corrupted interactive session for role %q", roleName)
		return &channelpkg.OutboundMsg{
			Content: err.Error(),
			Error:   err,
		}, nil
	}
	// 墓碑检查 ①：Load 到的是正在/已经被销毁的会话（TTL 清理、unload、级联取消）。
	// 绝不往下用它的库 —— 那正是 "close 之后又 open/写入" 的入口。
	if ia.isDestroyed() {
		err := destroyedSessionError(key, ia.roleName, ia.instance)
		return &channelpkg.OutboundMsg{Content: err.Error(), Error: err}, nil
	}

	// --- 阶段 1：锁内准备配置（读取 ia 数据）---
	ia.mu.Lock()

	// 墓碑检查 ②：Load 与取锁之间销毁可能已经开始（锁内再判一次，避免把
	// 一条注定失败的 turn 排进队列）。
	if ia.isDestroyed() {
		ia.mu.Unlock()
		err := destroyedSessionError(key, ia.roleName, ia.instance)
		return &channelpkg.OutboundMsg{Content: err.Error(), Error: err}, nil
	}

	// Guard: when a Run is in progress, queue the message for async injection
	// instead of rejecting it. The SubAgent's DrainBgNotifications callback
	// will drain and inject it as a synthetic tool result between iterations.
	// The sender blocks until the message is successfully injected.
	if ia.running {
		if resumeTurn {
			ia.mu.Unlock()
			return &channelpkg.OutboundMsg{Content: "interactive session already running"}, nil
		}
		if ia.cfg == nil {
			ia.mu.Unlock()
			err := fmt.Errorf("interactive session for role %q is still initializing, please try again later", roleName)
			return &channelpkg.OutboundMsg{
				Content: err.Error(),
				Error:   err,
			}, nil
		}

		replyCh := make(chan error, 1)
		ia.pendingMessages = append(ia.pendingMessages, pendingUserMsg{
			content:   msg.Content,
			origin:    msg.Metadata[triggerSourceMetadataKey],
			replyCh:   replyCh,
			automatic: msg.Metadata[triggerSourceMetadataKey] == triggerSourceBackgroundTask || msg.Metadata[triggerSourceMetadataKey] == triggerSourceCron,
		})
		ia.mu.Unlock()

		// 有界等待（用户 2026-09-14：「subagent 工具有可能卡死，必须立刻成功」）：
		// 旧实现在这里**无限**等 Run 循环把消息取走（DrainBgNotifications 只在迭代间隙发生，
		// 子代理长时间跑工具/卡住时调用方就一直不返回）。现在只等 subAgentSendAckWait
		// 窗口：拿到 ack 就报"已投递"，否则**消息留在队列里**（仍会在下次迭代间隙投递）
		// 并立即返回"已入队" —— 工具绝不阻塞。
		select {
		case err := <-replyCh:
			if err != nil {
				deliveryErr := fmt.Errorf("failed to deliver message to %q (instance=%q): %w", roleName, instance, err)
				return &channelpkg.OutboundMsg{
					Content: deliveryErr.Error(),
					Error:   deliveryErr,
				}, nil
			}
			return &channelpkg.OutboundMsg{
				Content: fmt.Sprintf("✅ Message delivered to %q (instance=%q). The sub-agent will process it during its current run.", roleName, instance),
			}, nil
		case <-time.After(subAgentSendAckWait):
			return &channelpkg.OutboundMsg{
				Content: fmt.Sprintf("✅ Message queued for %q (instance=%q) — it will be delivered at the next iteration boundary of its current run.", roleName, instance),
			}, nil
		case <-ctx.Done():
			// Context cancelled — remove the pending message to avoid stale delivery
			ia.mu.Lock()
			for i, pm := range ia.pendingMessages {
				if pm.replyCh == replyCh {
					ia.pendingMessages = append(ia.pendingMessages[:i], ia.pendingMessages[i+1:]...)
					break
				}
			}
			ia.mu.Unlock()
			deliveryErr := fmt.Errorf("message delivery to %q (instance=%q) cancelled: %w", roleName, instance, ctx.Err())
			return &channelpkg.OutboundMsg{
				Content: deliveryErr.Error(),
				Error:   deliveryErr,
			}, nil
		}
	}

	if ia.cfg == nil {
		ia.mu.Unlock()
		err := fmt.Errorf("interactive session for role %q is still initializing, please try again later", roleName)
		return &channelpkg.OutboundMsg{
			Content: err.Error(),
			Error:   err,
		}, nil
	}

	// 拼装链的第一条必须是合法 system 消息（见 ensureSystemPromptLocked）。
	// 放在"新 turn"分支里：任何真正要跑 Run 的 send 都必然经过，持锁修复对
	// 并发 send 只做一次；正在跑时排队投递（上面已返回）不受影响。
	if spErr := ia.ensureSystemPromptLocked(); spErr != nil {
		ia.mu.Unlock()
		return &channelpkg.OutboundMsg{Content: spErr.Error(), Error: spErr}, nil
	}

	ia.lastUsed = time.Now()

	cfg := *ia.cfg // 浅拷贝 RunConfig 模板（已有正确的 LLMClient + Model + ThinkingMode）
	// per-turn 触发来源：**无条件**从入站消息重算（读到空就是空）—— 绝不能沿用
	// 模板/上一轮的 "cron"，否则残留会把用户 turn 当成 cron turn 而吞掉通知。
	cfg.TriggerSource = msg.Metadata[triggerSourceMetadataKey]
	// 本轮"有没有真实用户输入并入"同样 per-turn 重置（cron 抑制的 fail-open 依据）。
	ia.userInputJoined.Store(false)
	// 不再无条件用 GetLLM 覆盖：ia.cfg 在 spawn 时已通过 buildSubAgentRunConfig
	// 正确解析了角色/tier 对应的 LLM，直接复用即可。
	// Each send is a NEW turn in the subagent session — allocate the next
	// per-session turn_id (GetMaxTurnID+1). turn_id=0 breaks the frontend's
	// turn↔iteration association (session view loses content/reasoning).
	if a.multiSession != nil {
		if sess, serr := a.multiSession.GetOrCreateSession("agent", key); serr == nil {
			// F5 修复（2026-09-30 CR）：用新鲜 TenantSession 刷新 cfg.Session。
			// ia.cfg 是 spawn 时的快照——若会话空闲满 24h 被 cleanupInactiveResources
			// 驱逐（evictSessionDB 关闭其会话库），快照里的 Session 仍指向已 Close
			// 的 *common.DB，本 send 的 AppendMessage/GetMessages 会报
			// "database is closed"。GetOrCreateSession 缓存 miss 时自动重开
			// （sessionDB 池），这里拿到的永远是活句柄。
			cfg.Session = sess
			if resumeTurn {
				if lastTurnID, terr := sess.GetLastUserTurnID(); terr == nil && lastTurnID > 0 {
					cfg.TurnID = lastTurnID
					if maxIter, ierr := sess.GetMaxIterationForTurn(lastTurnID); ierr == nil && maxIter > 0 {
						cfg.IterationStart = maxIter
					}
				} else {
					a.assignSubAgentTurnID(&cfg, sess)
				}
			} else {
				a.assignSubAgentTurnID(&cfg, sess)
			}
		}
	}

	var newMessages []llm.ChatMessage
	newMessages = append(newMessages, ia.systemPrompt)
	newMessages = append(newMessages, ia.messages...)
	if !skipUserAppend {
		newMessages = append(newMessages, llm.NewUserMessage(msg.Content))
	}
	cfg.Messages = newMessages
	systemPrompt := ia.systemPrompt

	// Claim running state while still holding ia.mu so a second concurrent
	// SendToInteractiveSession enters the non-blocking pendingMessages queue
	// instead of blocking on operationGate for the duration of this Run.
	ia.running = true
	runLaunched := false
	defer func() {
		if !runLaunched {
			ia.mu.Lock()
			ia.running = false
			ia.mu.Unlock()
		}
	}()

	ia.mu.Unlock()
	operationGate := a.sessionOperationGate("agent", key)
	if !operationGate.lock(ctx) {
		return nil, ctx.Err()
	}
	gateOwned := true
	defer func() {
		if gateOwned {
			operationGate.unlock()
		}
	}()

	// 墓碑检查 ③：等 operation gate 的这段时间里会话可能被销毁（销毁不持 gate）。
	// 此时 cfg.Session 指向的库可能已经 close 并删文件 —— 必须立刻退出，
	// 绝不在死库上 AppendMessage / 跑 turn。
	if ia.isDestroyed() {
		err := destroyedSessionError(key, roleName, instance)
		return &channelpkg.OutboundMsg{Content: err.Error(), Error: err}, nil
	}

	// A rewind may have completed while this send waited for the operation gate.
	// Rebuild from the DB-authoritative active replay before appending the turn.
	if cfg.Session != nil {
		persisted, err := cfg.Session.GetMessages()
		if err != nil {
			return nil, fmt.Errorf("reload interactive agent history: %w", err)
		}
		if promptTokens, err := cfg.Session.GetLastContextTokens(); err == nil {
			cfg.LastPromptTokens = promptTokens
			cfg.LastCompletionTokens = 0
		}
		if resumeTurn {
			persisted = llm.SanitizeMessages(trimTrailingInterruptedAssistants(persisted))
		}
		newMessages = append([]llm.ChatMessage{systemPrompt}, persisted...)
		if !skipUserAppend {
			u := llm.NewUserMessage(msg.Content)
			if msg.Metadata != nil {
				u.RecordData = msg.Metadata[bgNotificationPayloadMetadataKey]
			}
			newMessages = append(newMessages, u)
		}
		cfg.Messages = newMessages
		ia.mu.Lock()
		ia.messages = append([]llm.ChatMessage(nil), persisted...)
		ia.mu.Unlock()
		if !skipUserAppend {
			// TurnID stamp: the send user row must persist with this Run's turn
			// (assignSubAgentTurnID above), same fix as the spawn path — turn_id=0
			// rows render out of order in the session view.
			newMessages[len(newMessages)-1].TurnID = cfg.TurnID
			historyID, err := cfg.Session.AppendMessage(newMessages[len(newMessages)-1])
			if err != nil {
				return nil, fmt.Errorf("append interactive agent user message: %w", err)
			}
			newMessages[len(newMessages)-1].ID = historyID
		}
	}

	// --- 阶段 2：锁外构建上下文和执行 ---
	// BUG FIX: 不能在持有 ia.mu 期间调用 Run()。
	// Run() 内部如果生成嵌套交互式 agent（SubAgent 工具 → SpawnInteractiveSession），
	// 新 agent 的 cleanupExpiredSessions() 会遍历所有 session 并尝试获取 ia.mu → 死锁。
	cc := CallChainFromContext(ctx)
	subCtx := WithCallChain(ctx, cc.Spawn(roleName))

	// BUG FIX: 必须使用当前 ctx 重建 ProgressNotifier 和进度穿透回调。
	// ia.cfg 中存储的是 spawn 期间的旧闭包，捕获的 SubAgentProgressFromContext(ctx)
	// 指向 spawn 时的 pi。send 期间子代理进度会通过旧闭包上报到旧 pi → 进度树串扰。
	// Background 子代理不穿透进度到父 agent TUI。
	if !ia.background {
		if cb, ok := SubAgentProgressFromContext(ctx); ok {
			myDepth := cc.Depth() + 1
			myPath := cc.Spawn(roleName).Chain
			inst := instance
			cfg.ProgressNotifier = func(lines []string, thinking string) {
				if len(lines) > 0 {
					cb(SubAgentProgressDetail{
						Path:       myPath,
						Lines:      lines,
						Depth:      myDepth,
						Instance:   inst,
						SessionKey: key,
						Content:    thinking,
					})
				}
			}
			subCtx = WithSubAgentProgress(subCtx, func(detail SubAgentProgressDetail) {
				detail.Depth = myDepth + detail.Depth
				if len(detail.Path) == 0 {
					detail.Path = myPath
				}
				cb(detail)
			})
		} else {
			// fallback：无父引擎进度上下文时，禁用直接 sendMessage 进度通知，
			// 避免多个交互式 agent 竞争同一个 sessionMsgIDs 导致进度树串扰。
			cfg.ProgressNotifier = nil
		}
	} else {
		// Background 模式：禁用进度穿透
		cfg.ProgressNotifier = nil

		// Re-wire OnIterationSnapshot for incremental history updates
		// (same as SpawnInteractiveSession does for the initial Run).
		cfg.OnIterationSnapshot = func(snap IterationSnapshot) {
			ia.mu.Lock()
			ia.iterationHistory = append(ia.iterationHistory, snap)
			ia.mu.Unlock()
		}
	}

	preLen := len(cfg.Messages)

	ia.mu.Lock()
	wasRunning := false
	ia.running = true
	runLaunched = true
	ia.interrupted = false // clear any stale interrupt flag from previous Run

	// --- Pre-Run per-turn state reset ---
	// Each send is a NEW turn in the subagent session: assignSubAgentTurnID
	// allocates a fresh turn_id and iterations restart at 1. The previous
	// turn's per-turn state MUST be cleared for BOTH background and foreground
	// sessions — this mirrors the main agent's turn boundary
	// (emitTurnStarted → iterationHistories.Delete). Without the clear:
	//   1. recordIterationSnapshot dedups by iteration NUMBER only, so the new
	//      turn's iterations 1..M append to the old turn's 1..N → duplicate
	//      iteration numbers in GetActiveProgress's history.
	//   2. attachIterationDelta's shouldAppend (nextIteration > prev.Iteration)
	//      uses the old turn's max iteration as baseline, dropping the new
	//      turn's first N deltas — GetActiveProgress/PhaseDone lose early
	//      iterations of the new turn.
	// The old code only reset inside `if ia.background`, leaving foreground
	// sessions (SubAgent spawned with explicit background=false) polluted
	// across sends.
	if ia.background && !skipUserAppend {
		// Background mode: the user message was NOT appended to ia.messages
		// before Run (it was only in cfg.Messages). Add it here so the
		// write-back's out.Messages[preLen:] slicing sees it. Foreground mode
		// appends it during write-back instead.
		//
		// structuredReceipt / resumeTurn 例外：没有 user 消息可加（历史行即唯一副本）。
		ia.messages = append(ia.messages, newMessages[len(newMessages)-1])
	}
	ia.iterationHistory = nil
	agentProgressKey := sessionaddr.Agent(key)
	a.lastProgressSnapshot.Delete(agentProgressKey)
	a.iterationHistories.Delete(agentProgressKey)
	a.activeTurnCompactions.Delete(agentProgressKey)
	// A2: streamState is part of the same per-turn reset — the main agent's
	// turn boundary (emitTurnStarted) clears it too. Without this, the
	// previous turn's final StreamContent/ReasoningStreamContent survives and
	// mergeStreamState (which only fills EMPTY snapshot fields) leaks it into
	// the NEW turn's GetActiveProgress snapshot: switching sessions / SSE
	// reconnect mid-run renders turn N's streamed text as turn N+1's live
	// content (duplicate rendering).
	a.streamState.Delete(agentProgressKey)
	// A1: write the NEW turn id back to ia.cfg — the stream callbacks
	// (wireSubAgentProgress closures read cfg.TurnID via lazy evaluation over
	// this ia.cfg pointer) and GetActiveProgress's running-correction branch
	// (runTurnID = ia.cfg.TurnID) both consume it. Leaving the id on the
	// local cfg copy only makes every stream event of this send turn carry the
	// SPAWN turn's id while structured events (runState initialized from the
	// copy) carry the new one — the frontend writes live stream content into
	// the committed OLD turn's slot.
	ia.cfg.TurnID = cfg.TurnID

	// Derive the Run's lifetime from the Agent lifecycle ONLY.
	//
	// 这段注释原本就写着「必须从 agent lifecycle 派生，否则父 agent 的
	// SendMessage 工具调用会在工具超时时杀掉子代理的 Run」——但实现留了一个
	// `if ctx.Value(bgSessionCtxKey{}) != nil { asyncBase = ctx }` 分支，于是
	// **当调用方本身也是 bg session 时**（典型：proj.xbot.lead 给首辅发消息），
	// 子代理的 Run 反而挂在调用方的 ctx 上。
	//
	// 后果很具体：调用方那一轮结束 → ctx cancel → 子代理 Run 被 cancel →
	// `cancelled == true` → interactive.go 里包住 SendSubAgentNotify 的
	// `if notifyMgr != nil && !cancelled` 整段被跳过 → **子代理 idle 前的最后
	// 一条消息永远不通知父会话**。这正是皇上报的「他 idle 了但没通知你」。
	//
	// 生命周期只能有一个权威来源：a.agentCtx。调用方的 ctx 不参与 ——
	// 它要表达的只是「这一刻还值不值得受理这次 send」，不是「这个 Run 该活多久」。
	// unload / TTL / interrupt 仍然能正常取消，它们走的是 runCancel。
	runCtx, runCancel := context.WithCancel(a.deriveRunBaseContext(ctx))
	// Mark as bg session context so nested SubAgents detect it and
	// derive their lifecycle from this session (not a grandparent).
	runCtx = context.WithValue(runCtx, bgSessionCtxKey{}, true)
	// Store own key so nested bg sessions can identify this as parent.
	runCtx = context.WithValue(runCtx, bgParentKey{}, key)
	// Carry call chain and progress callbacks from subCtx so nested
	// SubAgents can still report progress up the chain.
	runCtx = WithCallChain(runCtx, CallChainFromContext(subCtx))
	if cb, ok := SubAgentProgressFromContext(subCtx); ok {
		runCtx = WithSubAgentProgress(runCtx, cb)
	}
	// ⛔ UserContext 携带（2026-09-30 panic 根治）：asyncBase 取自 agentCtx/
	// 发送方 ctx（RPC 续跑路径不含 UserContext）—— 嵌套 spawn 拿 nil panic。
	// 从会话身份快照（spawn 时捕获）重新携带，与会话的 LLM 配置同生命周期。
	if ia.userCtx != nil {
		runCtx = WithUserContext(runCtx, ia.userCtx)
	}
	ia.cancelCurrent = runCancel
	ia.mu.Unlock()

	// Emit subagent_started so sidebar spinner updates from idle→busy.
	if !wasRunning {
		a.emitSessionState(protocol.SessionEvent{
			Channel:    originChannel,
			ChatID:     originChatID,
			Action:     "subagent_started",
			Role:       roleName,
			Instance:   instance,
			SessionKey: key,
			ParentID:   a.subAgentEventParentID(ia.parentKey, originChatID),
		})
	}

	// --- Always async: run in goroutine, return immediately ---
	gateOwned = false
	go func() {
		defer operationGate.unlock()
		startTime := time.Now()
		// 注册表：先落 running。若进程在本次 Run 期间被杀，重启后的恢复
		// 逻辑会据此把它标成 interrupted 并 resume 同一个 turn。
		a.persistInteractiveAgent(ia, common.InteractiveAgentRunning)
		defer func() {
			if r := recover(); r != nil {
				clipanic.Report("agent.interactive.SendAsync", fmt.Sprintf("%s:%s", roleName, instance), r)
				ia.mu.Lock()
				ia.running = false
				ia.lastUsed = time.Now() // 收尾即活动：TTL 从「最后一次活动」算，不是「最后一次 send」
				ia.cancelCurrent = nil
				ia.lastError = fmt.Sprintf("panic: %v", r)
				panicWaiters := ia.replyWaiters
				ia.replyWaiters = nil
				ia.mu.Unlock()
				notifyReplyWaiters(panicWaiters, "", fmt.Errorf("panic: %v", r))
				// panic 路径**无条件照发**：异常必须让上层知道（cron turn 也发）。
				if a.bgTaskMgr.Load() != nil {
					a.bgTaskMgr.Load().SendSubAgentNotify(&tools.SubAgentBgNotify{
						Key:       ia.parentKey,
						ParentKey: ia.parentKey,
						Type:      tools.SubAgentBgNotifyCompleted,
						Role:      roleName,
						Instance:  instance,
						Content:   fmt.Sprintf("Panic: %v", r),
						Elapsed:   time.Since(startTime),
						Sid:       originSender,
					})
				}
				a.emitSessionState(protocol.SessionEvent{
					Channel:    originChannel,
					ChatID:     originChatID,
					Action:     "subagent_stopped",
					Role:       roleName,
					Instance:   instance,
					SessionKey: key,
					ParentID:   a.subAgentEventParentID(ia.parentKey, originChatID),
				})
			}
		}()

		// Wire DrainBgNotifications for pending message delivery.
		drainKey := sessionaddr.Key(originChannel, originChatID)
		cfg.DrainBgNotifications = ia.wirePendingMessageDrain(drainKey)

		out := Run(runCtx, cfg)

		// Cancel the run context after Run completes so any child SubAgents
		// spawned during this Run are notified that their creator has finished.
		// Must check cancellation BEFORE calling runCancel — after runCancel,
		// runCtx.Err() is always non-nil.
		wasCancelled := runCtx.Err() != nil
		runCancel()

		ia.mu.Lock()
		ia.running = false
		ia.lastUsed = time.Now() // 收尾即活动：TTL 从「最后一次活动」算，不是「最后一次 send」
		ia.cancelCurrent = nil
		wasInterrupted := ia.interrupted
		ia.interrupted = false
		// 本次 Run 期间会话被销毁（TTL 清理 / unload / 级联取消）：结果无处可写，
		// 必须让父 agent 与用户都看到明确原因，而不是一条"看起来成功"的回复。
		destroyedDuringRun := ia.isDestroyed()
		ia.mu.Unlock()
		if destroyedDuringRun {
			destroyedErr := destroyedSessionError(key, roleName, instance)
			if out.Error == nil {
				out.Error = destroyedErr
			}
			out.Content = ""
			ia.mu.Lock()
			ia.lastError = destroyedErr.Error()
			ia.mu.Unlock()
			log.WithFields(log.Fields{"key": key, "role": roleName, "instance": instance}).
				Warn("Run finished after its session was destroyed — result dropped (session DB is gone)")
		}

		// Graceful shutdown for restart: keep persisted status as interrupted
		// (preserving TurnID) and do NOT cascade-cancel children so the new
		// process restores and resumes the full subagent tree cleanly.
		if wasCancelled && !wasInterrupted && a.IsShuttingDown() {
			a.markPersistedAgentStatus(ia, common.InteractiveAgentInterrupted, cfg.TurnID)
			ia.mu.Lock()
			cancelWaiters := ia.replyWaiters
			ia.replyWaiters = nil
			ia.mu.Unlock()
			cancelErr := out.Error
			if cancelErr == nil {
				cancelErr = context.Canceled
			}
			notifyReplyWaiters(cancelWaiters, out.Content, cancelErr)
			log.WithFields(log.Fields{
				"role":     roleName,
				"instance": instance,
				"key":      key,
				"turn_id":  cfg.TurnID,
			}).Info("Async interactive send paused for graceful shutdown (will resume after restart)")
			return
		}

		if wasCancelled {
			if wasInterrupted {
				ia.mu.Lock()
				appended, appendErr := appendInteractiveInterruption(cfg.Session, out.Content)
				if appendErr != nil {
					ia.lastError = fmt.Sprintf("append interruption history: %v", appendErr)
					if cfg.Session != nil {
						if persisted, loadErr := cfg.Session.GetMessages(); loadErr == nil {
							ia.messages = persisted
						}
					}
				} else {
					ia.messages = append(ia.messages, appended...)
				}
				pending := ia.pendingMessages
				ia.pendingMessages = nil
				interruptWaiters := ia.replyWaiters
				ia.replyWaiters = nil
				ia.mu.Unlock()

				a.markPersistedAgentStatus(ia, common.InteractiveAgentIdle, 0)

				for _, message := range pending {
					select {
					case message.replyCh <- fmt.Errorf("interactive session interrupted"):
					default:
					}
				}
				interruptErr := out.Error
				if interruptErr == nil {
					interruptErr = fmt.Errorf("interactive session interrupted")
				}
				notifyReplyWaiters(interruptWaiters, out.Content, interruptErr)

				a.sendSubAgentPhaseDone(key)

				if a.bgTaskMgr.Load() != nil && shouldNotifyParent(&cfg, ia.userInputJoined.Load()) {
					content := "[interrupted] "
					if out.Content != "" {
						content += out.Content
					} else {
						content += "Agent was interrupted."
					}
					a.bgTaskMgr.Load().SendSubAgentNotify(&tools.SubAgentBgNotify{
						Key:       ia.parentKey,
						ParentKey: ia.parentKey,
						Type:      tools.SubAgentBgNotifyCompleted,
						Role:      roleName,
						Instance:  instance,
						Content:   content,
						Elapsed:   time.Since(startTime),
						Sid:       originSender,
					})
				}
				log.WithFields(log.Fields{
					"role":     roleName,
					"instance": instance,
				}).Info("Async send interrupted, session preserved for future send")
				a.emitSessionState(protocol.SessionEvent{
					Channel:    originChannel,
					ChatID:     originChatID,
					Action:     "subagent_stopped",
					Role:       roleName,
					Instance:   instance,
					SessionKey: key,
					ParentID:   a.subAgentEventParentID(ia.parentKey, originChatID),
				})
				return
			}
			log.WithFields(log.Fields{
				"role":     roleName,
				"instance": instance,
			}).Info("Async send cancelled (unload/shutdown)")
			// Cascade: clean up children so they don't outlive this session.
			// The UnloadInteractiveSession that triggered this cancel also
			// calls cancelChildSessions, but if we got here via context
			// propagation (parent cancelled), we need to clean our own children.
			a.cancelChildSessions(key)
			ia.mu.Lock()
			cancelWaiters := ia.replyWaiters
			ia.replyWaiters = nil
			ia.mu.Unlock()
			cancelErr := out.Error
			if cancelErr == nil {
				cancelErr = context.Canceled
			}
			notifyReplyWaiters(cancelWaiters, out.Content, cancelErr)
			return
		}

		// Notify parent via BgTaskManager.
		//
		// cron turn（且本轮没有真实用户输入并入）**不通知父会话**：定时任务不该把
		// 父会话唤醒一轮 LLM（判据 2，见 trigger_source.go）。
		// fail-open：cron turn 期间若有 pendingUserMsg 被 drain 注入（有人主动给这个
		// 会话发了消息），这一轮必须照常发 Completed —— 否则用户那次派单没有回执。
		if a.bgTaskMgr.Load() != nil && shouldNotifyParent(&cfg, ia.userInputJoined.Load()) {
			content := out.Content
			if out.Error != nil {
				content = fmt.Sprintf("Error: %v\n%s", out.Error, out.Content)
			}
			// No pre-truncation: oversized payloads are offloaded downstream
			// (with an offload_recall marker) instead of losing their tail here.
			a.bgTaskMgr.Load().SendSubAgentNotify(&tools.SubAgentBgNotify{
				Key:       ia.parentKey,
				ParentKey: ia.parentKey,
				Type:      tools.SubAgentBgNotifyCompleted,
				Role:      roleName,
				Instance:  instance,
				Content:   content,
				Elapsed:   time.Since(startTime),
				Sid:       originSender,
			})
		}

		// Emit subagent_stopped 移到 write-back 完成之后（见下方），避免前端
		// reload 命中"DB 已有 user 行但 assistant 尚未 AppendMessage"的竞态窗口
		// → 该 turn 只有 user 行（frozen 空壳）→ assistant 与迭代全部缺失
		// （用户报告"有时候不渲染最后一个 iter"）。子代理面板收不到 text/
		// session(idle) 事件（带父 chatID），无后续 reload，缺到手动刷新。

		// 与 fg 路径同理：本轮结束不等于父会话 unload，子会话保留。
		// 销毁由 UnloadInteractiveSession → cancelChildSessions 显式触发。

		// --- Write back results ---
		var strandedPending []pendingUserMsg
		var writeBackOK bool
		func() {
			ia.mu.Lock()
			defer ia.mu.Unlock()
			if ia.isDestroyed() {
				ia.running = false
				ia.lastUsed = time.Now()
				ia.cancelCurrent = nil
				destroyedErr := destroyedSessionError(key, roleName, instance)
				if out.Error == nil {
					out.Error = destroyedErr
				}
				ia.lastError = destroyedErr.Error()
				waiters := ia.replyWaiters
				ia.replyWaiters = nil
				log.WithFields(log.Fields{"key": key, "role": roleName, "instance": instance}).
					Warn("Run finished after its session was destroyed — skipping write-back")
				notifyReplyWaiters(waiters, "", destroyedErr)
				return
			}
			var persistedAssistant *llm.ChatMessage
			if out.Error == nil && cfg.Session != nil && out.Content != "" {
				assistantMsg := llm.NewAssistantMessage(out.Content)
				assistantMsg.ReasoningContent = out.ReasoningContent
				assistantMsg.ReasoningItems = out.ReasoningItems
				assistantMsg.TurnID = cfg.TurnID
				if len(out.IterationHistory) > 0 {
					if jsonBytes, err := json.Marshal(out.IterationHistory); err == nil {
						assistantMsg.Detail = string(jsonBytes)
					}
				}
				historyID, err := cfg.Session.AppendMessage(assistantMsg)
				if err != nil {
					appendErr := fmt.Errorf("append async agent assistant message: %w", err)
					ia.lastError = appendErr.Error()
					if persisted, loadErr := cfg.Session.GetMessages(); loadErr == nil {
						ia.messages = persisted
					}
					waiters := ia.replyWaiters
					ia.replyWaiters = nil
					notifyReplyWaiters(waiters, "", appendErr)
					return
				}
				assistantMsg.ID = historyID
				persistedAssistant = &assistantMsg
			}

			if out.Error != nil {
				ia.lastError = out.Error.Error()
				ia.lastReply = out.Content
			} else {
				ia.lastError = ""
				ia.lastReply = out.Content
				ia.promptTokens = out.LastPromptTokens
				ia.completionTokens = out.LastCompletionTokens

				if len(out.Messages) < preLen {
					start := 0
					if len(out.Messages) > 0 && out.Messages[0].Role == "system" {
						start = 1
					}
					ia.messages = make([]llm.ChatMessage, len(out.Messages)-start)
					copy(ia.messages, out.Messages[start:])
				} else {
					if !ia.background && !structuredReceipt {
						ia.messages = append(ia.messages, cfg.Messages[len(cfg.Messages)-1])
					}
					if len(out.Messages) > preLen {
						ia.messages = append(ia.messages, out.Messages[preLen:]...)
					}
				}

				if out.Content != "" {
					if len(ia.messages) == 0 || ia.messages[len(ia.messages)-1].Content != out.Content || ia.messages[len(ia.messages)-1].Role != "assistant" {
						if persistedAssistant != nil {
							ia.messages = append(ia.messages, *persistedAssistant)
						} else {
							memMsg := llm.NewAssistantMessage(out.Content)
							memMsg.TurnID = cfg.TurnID
							ia.messages = append(ia.messages, memMsg)
						}
					}
				}
				if out.Content != "" && len(ia.messages) > 0 {
					if out.ReasoningContent != "" {
						ia.messages[len(ia.messages)-1].ReasoningContent = out.ReasoningContent
					}
					if len(out.ReasoningItems) > 0 {
						ia.messages[len(ia.messages)-1].ReasoningItems = out.ReasoningItems
					}
				}
				if !ia.background && len(out.IterationHistory) > 0 {
					ia.iterationHistory = append(ia.iterationHistory, out.IterationHistory...)
				}
			}

			waiters := ia.replyWaiters
			ia.replyWaiters = nil
			notifyReplyWaiters(waiters, out.Content, out.Error)
			if len(ia.pendingMessages) > 0 {
				strandedPending = ia.pendingMessages
				ia.pendingMessages = nil
			}
			writeBackOK = true

			a.emitSessionState(protocol.SessionEvent{
				Channel:    originChannel,
				ChatID:     originChatID,
				Action:     "subagent_stopped",
				Role:       roleName,
				Instance:   instance,
				SessionKey: key,
				ParentID:   a.subAgentEventParentID(ia.parentKey, originChatID),
			})
		}()
		if writeBackOK {
			a.markPersistedAgentStatus(ia, common.InteractiveAgentIdle, 0)
		}
		if len(strandedPending) > 0 {
			a.resumeStrandedSubAgentPendingMessages(key, originSender, strandedPending)
		}
	}()

	return &channelpkg.OutboundMsg{
		Content: fmt.Sprintf("Message sent to %q (instance=%q). Results will be notified when complete.", roleName, instance),
	}, nil
}

// DeliverToInteractive delivers a message to an interactive sub-agent session
// (reviving it from disk/registry if offline), and when req.WaitReply is true
// blocks until either a correlated reply, turn completion, timeout, or context cancellation.
func (a *Agent) DeliverToInteractive(ctx context.Context, key string, req tools.InteractiveSendRequest) (string, error) {
	if a == nil {
		return "", fmt.Errorf("agent is nil")
	}
	if key == "" {
		return "", fmt.Errorf("target key is required")
	}
	if strings.TrimSpace(req.Content) == "" {
		return "", fmt.Errorf("content is required")
	}
	senderID := strings.TrimSpace(req.SenderID)
	if senderID == "" {
		senderID = "agent"
	}

	ia, ok := a.ensureInteractiveSession(ctx, key, senderID)
	if !ok || ia == nil {
		return "", fmt.Errorf("no active or restorable interactive session for %q", key)
	}
	if ia.isDestroyed() {
		return "", destroyedSessionError(key, ia.roleName, ia.instance)
	}

	ia.mu.Lock()
	roleName := ia.roleName
	instance := ia.instance
	initialized := ia.cfg != nil
	ia.mu.Unlock()
	if !initialized {
		return "", fmt.Errorf("interactive session %q is still initializing", key)
	}

	parentChannel, parentChatID := parseInteractiveKeyParent(key)
	if parentChannel == "" || parentChatID == "" || roleName == "" {
		return "", fmt.Errorf("invalid interactive session key %q", key)
	}

	var waiterCh <-chan interactiveTurnOutcome
	var cleanupWaiter func()
	var corrCh <-chan string
	var cancelCorr func()
	timeout := req.Timeout
	if req.WaitReply {
		callerKey, _ := ctx.Value(bgParentKey{}).(string)
		if callerKey != "" {
			if err := a.registerWaitReplyEdge(callerKey, key); err != nil {
				return "", err
			}
			defer a.unregisterWaitReplyEdge(callerKey, key)
		}
		if timeout <= 0 {
			timeout = 60 * time.Second
		}
		waiterCh, cleanupWaiter = ia.addReplyWaiter()
		defer cleanupWaiter()
		if req.CorrelationID != "" {
			corrCh, cancelCorr = tools.RegisterCorrelationWaiter(req.CorrelationID)
			defer cancelCorr()
		}
	}

	metadata := make(map[string]string)
	if instance != "" {
		metadata["instance_id"] = instance
	}
	if req.CorrelationID != "" {
		metadata["correlation_id"] = req.CorrelationID
	}
	exactCtx := context.WithValue(ctx, exactInteractiveTarget{}, key)
	if len(ia.callChain) > 0 && CallChainFromContext(exactCtx).Depth() == 0 {
		ia.mu.Lock()
		ccCopy := append([]string(nil), ia.callChain...)
		ia.mu.Unlock()
		if len(ccCopy) > 0 {
			exactCtx = WithCallChain(exactCtx, &CallChain{Chain: ccCopy})
		}
	}
	out, err := a.SendToInteractiveSession(exactCtx, roleName, bus.InboundMessage{
		Channel:    parentChannel,
		ChatID:     parentChatID,
		SenderID:   senderID,
		SenderName: "Agent",
		ChatType:   "p2p",
		Content:    req.Content,
		Metadata:   metadata,
		Time:       time.Now(),
	})
	if err != nil {
		return "", err
	}
	if out != nil && out.Error != nil {
		return "", out.Error
	}
	if !req.WaitReply {
		if out != nil && out.Content != "" {
			return out.Content, nil
		}
		return fmt.Sprintf("Message sent to %q (instance=%q)", roleName, instance), nil
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case reply := <-corrCh:
		return reply, nil
	case outcome := <-waiterCh:
		if outcome.err != nil {
			return outcome.reply, outcome.err
		}
		return outcome.reply, nil
	case <-timer.C:
		return "", fmt.Errorf("timed out waiting for reply from %q after %s", key, timeout)
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// InterruptInteractiveSession cancels the current running iteration of an interactive session.
func (a *Agent) InterruptInteractiveSession(
	ctx context.Context,
	roleName string,
	channel, chatID string,
	instance string,
) error {
	key, rerr := a.resolveInteractiveSessionKey(channel, chatID, roleName, instance)
	if rerr != nil {
		return rerr
	}

	val, ok := a.interactiveSubAgents.Load(key)
	if !ok {
		return fmt.Errorf("no active interactive session for role %q (instance=%q)", roleName, instance)
	}

	ia, ok := val.(*interactiveAgent)
	if !ok || ia == nil {
		return fmt.Errorf("corrupted interactive session for role %q", roleName)
	}
	if ia.isDestroyed() {
		return destroyedSessionError(key, roleName, instance)
	}

	ia.mu.Lock()
	defer ia.mu.Unlock()

	if !ia.running || ia.cancelCurrent == nil {
		return fmt.Errorf("interactive session %q (instance=%q) is not currently running", roleName, instance)
	}

	ia.cancelCurrent()
	// Mark as not running immediately so subsequent send/unload can proceed
	// without waiting for the background goroutine to detect cancellation.
	// The goroutine will see runCtx.Err() != nil and know it was interrupted.
	ia.running = false
	ia.lastUsed = time.Now() // 收尾即活动：TTL 从「最后一次活动」算，不是「最后一次 send」
	ia.interrupted = true
	log.WithFields(log.Fields{
		"role":     roleName,
		"instance": instance,
	}).Info("Interactive session interrupted")
	return nil
}

// InspectInteractiveSession returns a tail-style summary of recent activity in an interactive session.
//
// Output layout (newest first):
//  1. Header — status, message count
//  2. Last Reply — full final assistant output (if any)
//  3. Recent Messages — tail of conversation history (user ↔ assistant turns)
//  4. Recent Iterations — last N iteration snapshots (thinking, tool calls)
//  5. Last Error — if any
func (a *Agent) InspectInteractiveSession(
	ctx context.Context,
	roleName string,
	channel, chatID string,
	instance string,
	tailCount int,
) (string, error) {
	key, rerr := a.resolveInteractiveSessionKey(channel, chatID, roleName, instance)
	if rerr != nil {
		return "", rerr
	}

	val, ok := a.interactiveSubAgents.Load(key)
	if !ok {
		return "", fmt.Errorf("no active interactive session for role %q (instance=%q)", roleName, instance)
	}

	ia, ok := val.(*interactiveAgent)
	if !ok || ia == nil {
		return "", fmt.Errorf("corrupted interactive session for role %q", roleName)
	}
	if ia.isDestroyed() {
		return "", destroyedSessionError(key, roleName, instance)
	}

	ia.mu.Lock()
	defer ia.mu.Unlock()

	if tailCount <= 0 {
		tailCount = 5
	}

	var sb strings.Builder
	// Tracks whether any section had to be shortened, so the dump can end with
	// one actionable "here is how to see more" line instead of leaving the
	// model with a silently clipped view.
	truncated := false
	status := "idle"
	if ia.running {
		status = "running"
	}
	if ia.task != "" {
		// One-shot subagent: show task instead of message count
		fmt.Fprintf(&sb, "## %s/%s  (%s)\n", roleName, instance, status)
		fmt.Fprintf(&sb, "\n**Task**: %s\n", ia.task)
	} else {
		fmt.Fprintf(&sb, "## %s/%s  (%s, %d messages)\n", roleName, instance, status, len(ia.messages))
	}

	// ── 2. Last Reply (full) — most useful info first ──
	if ia.lastReply != "" {
		fmt.Fprintf(&sb, "\n### Last Reply:\n%s\n", ia.lastReply)
	}

	// One-shot subagents: show status when no iterations yet (still running)
	if ia.task != "" && len(ia.messages) == 0 && len(ia.iterationHistory) == 0 {
		if ia.running {
			fmt.Fprintf(&sb, "\n_One-shot subagent is executing..._\n")
		}
		sb.WriteString(tools.PollingHint)
		return sb.String(), nil
	}

	// One-shot subagents have no messages, skip that section.
	// But they do have iterationHistory (after completion).

	// ── 3. Recent Messages — tail of conversation history ──
	// Show the last tailCount messages so the parent agent can see
	// what was asked and what was answered.
	msgCount := len(ia.messages)
	msgStart := msgCount - tailCount
	if msgStart < 0 {
		msgStart = 0
	}
	if msgCount > 0 {
		fmt.Fprintf(&sb, "\n### Recent Messages (last %d of %d):\n", msgCount-msgStart, msgCount)
		if msgStart > 0 {
			fmt.Fprintf(&sb, "... %d earlier messages omitted ...\n", msgStart)
		}
		for _, msg := range ia.messages[msgStart:] {
			role := msg.Role
			content := msg.Content
			// Truncate very long individual messages but keep enough context.
			// Rune-safe: a raw content[:2000] can slice CJK mid-character and
			// hand the model invalid UTF-8.
			if len(content) > 2000 {
				content = tools.TruncateHeadPreview(content, 2000)
				truncated = true
			}
			// Skip empty content (e.g. assistant messages with only tool_calls)
			if strings.TrimSpace(content) == "" {
				if len(msg.ToolCalls) > 0 {
					toolNames := make([]string, 0, len(msg.ToolCalls))
					for _, tc := range msg.ToolCalls {
						toolNames = append(toolNames, tc.Name)
					}
					fmt.Fprintf(&sb, "**%s**: [called tools: %s]\n", role, strings.Join(toolNames, ", "))
				}
				continue
			}
			fmt.Fprintf(&sb, "**%s**: %s\n", role, content)
		}
	}

	// ── 4. Recent Iterations — thinking + tool execution details ──
	snapshots := ia.iterationHistory
	if len(snapshots) > tailCount {
		snapshots = snapshots[len(snapshots)-tailCount:]
	}
	if len(snapshots) > 0 {
		fmt.Fprintf(&sb, "\n### Recent Iterations (last %d):\n", len(snapshots))
		for _, snap := range snapshots {
			fmt.Fprintf(&sb, "\n**Iteration %d**\n", snap.Iteration)
			if snap.Content != "" {
				thinking := snap.Content
				if len(thinking) > 300 {
					thinking = "..." + tools.TruncateTailPreview(thinking, 297)
					truncated = true
				}
				fmt.Fprintf(&sb, "Content: %s\n", thinking)
			}
			if snap.Reasoning != "" {
				reasoning := snap.Reasoning
				if len(reasoning) > 300 {
					reasoning = "..." + tools.TruncateTailPreview(reasoning, 297)
					truncated = true
				}
				fmt.Fprintf(&sb, "Reasoning: %s\n", reasoning)
			}
			for _, t := range snap.Tools {
				summary := t.Summary
				if len(summary) > 200 {
					summary = tools.TruncateHeadPreview(summary, 200)
					truncated = true
				}
				label := t.Label
				if len(label) > 60 {
					label = tools.TruncateHeadPreview(label, 60)
				}
				fmt.Fprintf(&sb, "- Tool: %s", t.Name)
				if label != "" {
					fmt.Fprintf(&sb, " (%s)", label)
				}
				fmt.Fprintf(&sb, " [%s, %dms]", t.Status, t.ElapsedMS)
				if summary != "" {
					fmt.Fprintf(&sb, "\n  %s", summary)
				}
				sb.WriteString("\n")
			}
		}
	}

	// ── 5. Last Error ──
	if ia.lastError != "" {
		fmt.Fprintf(&sb, "\n### Last Error:\n%s\n", ia.lastError)
	}

	// ── 6. Truncation notice ──
	// The dump is a bounded view; if anything above was shortened, say so and
	// give the concrete way to see more. Without this the model treats the
	// clipped text as the complete session (the sub-agent result it was asked
	// to inspect).
	if truncated {
		fmt.Fprintf(&sb,
			"\n---\n⚠️ This view is truncated (individual messages capped at 2000 bytes, iterations at 300, tool summaries at 200). "+
				"For more: re-run SubAgent(action=\"inspect\", role=%q, instance=%q, tail=%d) with a larger tail, "+
				"or call offload_recall(id=…) if the completion notification carried an 📂 [offload:…] marker.\n",
			roleName, instance, tailCount*4)
	}

	return sb.String(), nil
}

// cancelChildSessions cancels and removes all interactive sessions whose parentKey
// matches the given key. Recursively cascades to grandchildren.
// This ensures that when a session is unloaded or its context is cancelled,
// all descendant sessions are also cleaned up and disappear from the panel.
// Collects keys first to avoid modifying sync.Map during Range iteration.
func (a *Agent) cancelChildSessions(parentKey string) {
	type childInfo struct {
		key       string
		parentKey string
	}
	var children []childInfo
	a.interactiveSubAgents.Range(func(k, v any) bool {
		childIA, ok := v.(*interactiveAgent)
		if !ok || childIA == nil {
			return true
		}
		childIA.mu.Lock()
		pk := childIA.parentKey
		// Only cancel/destroy sessions that are CHILDREN of the parent being cleaned up.
		// The old code called cancelCurrent() on ALL sessions regardless of parentKey,
		// which killed sibling/peer background agents when any single agent was unloaded
		// or cancelled — the root cause of "all 5 bg agents die at 7 minutes".
		if pk == parentKey {
			if childIA.cancelCurrent != nil {
				childIA.cancelCurrent()
			}
		}
		childIA.mu.Unlock()
		if pk == parentKey {
			childKey, _ := k.(string)
			children = append(children, childInfo{key: childKey, parentKey: parentKey})
		}
		return true
	})
	for _, c := range children {
		// Recurse: cancel grandchildren before they become orphaned
		a.cancelChildSessions(c.key)
		a.destroyInteractiveSession(c.key)
		log.WithFields(log.Fields{
			"parent": c.parentKey,
			"child":  c.key,
		}).Info("Cascade cancelled child interactive session")
	}
}

// UnloadInteractiveSession 结束 interactive session：巩固记忆并清理。
// instance 为空时行为与旧版一致（向后兼容）。
func (a *Agent) UnloadInteractiveSession(
	ctx context.Context,
	roleName string,
	channel, chatID string,
	instance string,
) error {
	key, rerr := a.resolveInteractiveSessionKey(channel, chatID, roleName, instance)
	if rerr != nil {
		return rerr
	}

	val, ok := a.interactiveSubAgents.Load(key)
	if !ok {
		return fmt.Errorf("no active interactive session for role %q", roleName)
	}

	ia, ok := val.(*interactiveAgent)
	if !ok || ia == nil {
		a.interactiveSubAgents.Delete(key)
		return nil
	}

	ia.mu.Lock()
	// 防护：占位符尚未被替换为完整数据
	if ia.cfg == nil {
		ia.mu.Unlock()
		a.interactiveSubAgents.Delete(key)
		return nil
	}
	// Cancel any running bg goroutine to prevent leaks
	if ia.cancelCurrent != nil {
		ia.cancelCurrent()
	}
	// 注册表回写挪到锁外：destroyInteractiveSession 自己会把本 agent 与全部后代
	// 标记 unloaded（同一条 MarkUnloadedCascade）。以前这里在 ia.mu 里写主库，
	// 与并发 spawn 抢同一行 —— 持锁做 DB 写是明确要避免的模式。
	// Close the waitable task so a pending task_wait unblocks immediately
	// instead of blocking until its timeout (the parent triggered the unload).
	// TOCTOU fix (xbotgh cr): Load() once into a local — same as destroyInteractiveSession.
	if ia.bgTask != nil {
		if bgMgr := a.bgTaskMgr.Load(); bgMgr != nil {
			bgMgr.CloseSubAgentTask(ia.bgTask.ID, tools.BgTaskKilled, "interactive session unloaded")
		}
	}
	messages := make([]llm.ChatMessage, len(ia.messages))
	copy(messages, ia.messages)
	cfg := *ia.cfg // dereference pointer for consolidateSubAgentMemory
	ia.mu.Unlock()

	// Cascade: cancel and remove all child sessions spawned by this one
	a.cancelChildSessions(key)

	// 巩固记忆
	if cfg.Memory != nil && len(messages) > 0 {
		a.consolidateSubAgentMemory(ctx, cfg, messages, "interactive session cleanup", roleName, cfg.AgentID)
	}

	// 清理
	a.destroyInteractiveSession(key)

	// subagent_stopped(removed=true) is emitted by destroyInteractiveSession
	// itself — the sidebar drops the row immediately (the DB tenant is
	// cascade-deleted). No duplicate emit here.

	log.WithField("role", roleName).Info("Interactive session unloaded")
	return nil
}

// buildParentToolContext 从 InboundMessage 构建 SubAgent 需要的 parent ToolContext。
// 与 spawnSubAgent 中的 parentCtx 构建保持一致。
// rootSessionAddress 把 (channel, chatID) 归一化成**用户可见根会话**地址。
//
// ⛔ 2026-11-04 P0：spawn/restore 时传入的 origin 可能是子代理自己的 interactive key
// （`agent` / `web:web-4/court.shoufu:main`，来自 SendMessage(to="session:...") 注入），
// 直接 `qualifyChatID(channel, chatID)` 会把 RootSessionKey 写成子代理 key，
// 进而让 `SendMessage(to="user")` 解析出 (agent, web:web-4/court.shoufu:main) 而报
// "cannot resolve the user's session"。
//
// 归一化规则（与 sessionAddress 互补：这里额外剥 "/<role>:<instance>" 后缀）：
//
//	agent:web:web-4/court.shoufu:main  →  web:web-4
//	web:web-4                          →  web:web-4
//	agent:web:web-4                    →  web:web-4
func rootSessionAddress(channel, chatID string) string {
	rootCh, rootChat := sessionaddr.Root(channel, chatID)
	return qualifyChatID(rootCh, rootChat)
}

func (a *Agent) buildParentToolContext(ctx context.Context, channel, chatID, senderID string, msg bus.InboundMessage) *tools.ToolContext {
	workspaceRoot := a.workspaceRoot(senderID)
	if !a.isRemoteUser(senderID) {
		_ = os.MkdirAll(workspaceRoot, 0o755)
	} else {
		workspaceRoot = "" // remote: no host paths
	}

	tc := &tools.ToolContext{
		Ctx:                 ctx,
		WorkingDir:          workspaceRoot, // empty for remote
		WorkspaceRoot:       workspaceRoot,
		ReadOnlyRoots:       a.globalSkillDirs,
		SkillsDirs:          a.globalSkillDirs,
		AgentsDir:           a.agentsDir,
		MCPConfigPath:       tools.UserMCPConfigPath(a.workDir, senderID),
		GlobalMCPConfigPath: filepath.Join(a.xbotHome, "mcp.json"),
		DataDir:             a.workDir,
		SandboxEnabled:      a.sandboxMode != "none",
		PreferredSandbox:    a.sandboxMode,
		Sandbox:             resolveSandbox(a.sandbox, senderID),
		AgentID:             msg.ParentAgentID,
		Channel:             channel,
		ChatID:              chatID,
		SenderID:            msg.ParentAgentID, // SubAgent 的父上下文：SenderID = 父 Agent ID
		OriginUserID:        senderID,          // 原始用户 ID
		SenderName:          msg.SenderName,
		// RootSessionKey：canonical 根会话 key。主 agent 与它的 SubAgent 共享同一
		// 个 offload store 目录（都写 root key → 互相可见），这里显式给出，避免
		// 依赖 buildSubAgentRunConfig 里 "sessionaddr.Key(parentCtx.Channel, ChatID)" 的回落
		// （嵌套 SubAgent 的 channel/chatID 一旦不是 root，回落就会指向错误目录）。
		//
		// ⛔ 2026-11-04 P0（「我批的是首辅的 report，批复却发给了御前」暴露的第二层）：
		// `channel/chatID` 来自 `resolveOriginIDs(msg)` —— 当消息由
		// `SendMessage(to="session:agent:web:web-4/court.shoufu:main")` 注入时，
		// origin 就是**子代理自己的会话**，于是 RootSessionKey 被写成
		// `agent:web:web-4/court.shoufu:main`（子代理 key），而不是用户可见根会话
		// `web:web-4`。后果：`rootSessionOf(ctx)` 解析出 (agent, web:web-4/court.shoufu:main)
		// ⇒ `SendMessage(to="user")` 报 "cannot resolve the user's session"。
		// 根 key 必须是**用户可见会话**，用 sessionAddress 剥掉 agent 镜像前缀与
		// `/<role>:<instance>` 后缀。
		RootSessionKey: rootSessionAddress(channel, chatID),
	}
	// Restore parent's CWD for SubAgent directory inheritance
	if msg.Metadata != nil {
		if cwd, ok := msg.Metadata["parent_cwd"]; ok && cwd != "" {
			tc.CurrentDir = cwd
		}
		// Restore group membership for cross-agent messaging
		if gid, ok := msg.Metadata["group_id"]; ok && gid != "" {
			tc.GroupID = gid
			if gms, ok := msg.Metadata["group_members"]; ok && gms != "" {
				tc.GroupMembers = strings.Split(gms, ",")
			}
		}
	}
	// Fallback: if parent never Cd'd, use workspaceRoot as initial CWD
	// so SubAgent starts in the same directory as the parent agent.
	if tc.CurrentDir == "" && workspaceRoot != "" {
		tc.CurrentDir = workspaceRoot
	}
	return tc
}

// GetActiveInteractiveRoles 返回当前 session 下所有活跃的 interactive SubAgent role 名（含 instance 标识）。
// 返回格式："roleName" 或 "roleName:instance"。
func (a *Agent) GetActiveInteractiveRoles(channel, chatID string) []string {
	var roles []string
	prefix := qualifyChatID(channel, chatID) + "/"
	a.interactiveSubAgents.Range(func(k, v any) bool {
		key, ok := k.(string)
		if !ok {
			return true
		}
		if strings.HasPrefix(key, prefix) {
			role := strings.TrimPrefix(key, prefix)
			if ia, ok := v.(*interactiveAgent); ok && ia != nil && !ia.isDestroyed() {
				roles = append(roles, role)
			}
		}
		return true
	})
	return roles
}

// CleanupInteractiveSessions 清理指定 session 下所有 interactive sessions。
func (a *Agent) CleanupInteractiveSessions(ctx context.Context, channel, chatID string) {
	keysToClean := a.GetActiveInteractiveRoles(channel, chatID)
	for _, key := range keysToClean {
		// key 格式: "roleName" 或 "roleName:instance"
		role, instance, hasInstance := strings.Cut(key, ":")
		if !hasInstance {
			instance = ""
		}
		_ = a.UnloadInteractiveSession(ctx, role, channel, chatID, instance)
	}
	if len(keysToClean) > 0 {
		log.WithFields(log.Fields{
			"session": qualifyChatID(channel, chatID),
			"roles":   keysToClean,
		}).Info("Cleaned up all interactive sessions")
	}
}

// resolveOriginIDs 从 InboundMessage 中提取 origin channel/chatID/senderID，
// 带有 fallback 到顶层字段的逻辑。
// sessionAddress 把 (channel, chatID) 归一化成**用户可见会话**的地址 "channel:chatID"。
//
// ⛔ 2026-11-03 P0（子代理完成通知投错会话，线上实证 36 次）：
// `agent:<ch>:<chatID>` 是会话的**执行上下文镜像**，不是用户可见会话。spawn 子代理时
// 拿到的 origin 正是这种形态（channel="agent"、chatID="web:web-4"），旧代码直接
// `sessionaddr.Key(originChannel, originChatID)` 拼出 "agent:web:web-4" 存进 parentKey，
// 此后通知、用户看板回流、cascade 清理全部指向那个独立存在的镜像会话
// （sessions/agent/8f/web_web-4-8ff53b7cc715.db，13MB/2934 条），父会话永远收不到。
//
// 这是**唯一**允许把 (channel, chatID) 拼成会话地址的地方 —— 任何地方再手拼
// `a + ":" + b` 都是同一个 bug 的复发入口。
//
// 判据与读侧（isMirrorSessionAddress / normalizeStoredParentKey）**共用**
// agentContextMirrorTarget，不许两边各写一份（2026-11-04 御前补正：生产改了读没改
// 就是漂移，cli 父活洞就是这么漏掉的）。
func sessionAddress(channel, chatID string) (string, bool) {
	return sessionaddr.Context(channel, chatID)
}

// agentContextMirrorTarget 判断 agent 执行上下文里的 chatID 是不是「执行上下文镜像」，
// 是则返回它对应的**真实会话地址**（= 剥掉一层 "agent:" 后的串）。
//
// agent 上下文的 chatID 只有两种，用**结构**区分（不靠「有没有 /」猜）：
//
//	① 真 interactive 子代理 map key："<ch>:<chatID>/<role>[:<instance>]"，
//	   首个 "/" 之前那段是 "<ch>:<非空 chatID>"（例 "web:web-4/court.shoufu:main"）
//	   —— 真会话，**不剥**（剥了会把通知投进 web 渠道的畸形 chatID，2026-11-03 踩过）。
//	② 执行上下文镜像："<ch>:<chatID>"，首个 "/" 之前那段是 "<ch>:"（chatID 为空，
//	   例 "cli:/home/smith/repo"、"web:web-4"）—— 必须剥，否则 cli 父被写成
//	   "agent:cli:/path"（假祖先活洞）。
//
// 两个反例（都在测试里锁死）：
//
//	agentContextMirrorTarget("web:web-4")            → ("web:web-4", true)    镜像
//	agentContextMirrorTarget("cli:/home/smith/repo") → ("cli:/home/smith/repo", true) 镜像
//	agentContextMirrorTarget("web:web-4/court.x:1")  → ("", false)            真地址
//	agentContextMirrorTarget("web-4")                → ("", false)            不是地址
func agentContextMirrorTarget(chatID string) (string, bool) {
	return sessionaddr.MirrorTarget(chatID)
}

// canonicalAgentChatID 剥掉一层 "agent:" 前缀，把 agent 会话地址还原成
// interactiveSubAgents 的 map key：
//
//	"agent:web:web-4/court.shoufu:main" → "web:web-4/court.shoufu:main"
//
// 为什么需要（2026-11-04 现场）：同一个子代理会话在不同链路里有两种写法 ——
// map key 从不带这层前缀，而 sessionAddress 对**含 "/" 的 chatID**（父是 agent
// 会话的嵌套子代理）不会再剥，于是 parentKey 被写成 "agent:<key>"。裸 Load
// 这种形态必然 miss，进而把父会话认错（行掉进 orphan，前端不渲染）。
func canonicalAgentChatID(s string) string {
	// 唯一实现：sessionaddr（重复 agent: 层一律剥掉，见 internal/sessionaddr/address.go）。
	return sessionaddr.TrimAgentLayers(s)
}

// normalizeStoredParentKey 剥掉**存量** parentKey 上的执行上下文镜像层：
//
//	"agent:web:web-4"  → "web:web-4"          （镜像：agent:<ch>:<chatID>）
//	"agent:web:web-4/court.shoufu:main"       不变（真子代理地址，rest 含 "/"）
//
// 为什么需要（2026-11-04 打回项）：df68f64a 之前 spawn 的会话把
// sessionAddress(agent, "web:web-4") 的旧结果 "agent:web:web-4" 直接写进了
// ia.parentKey（见 interactive.go:1336 的事故注释）。新代码已经不会再产生这种
// 形态，但**存量内存里的会话**（以及按 interactive_persist.go:258
// `rec.ParentChannel + ":" + rec.ParentChatID` 恢复出来的会话）带着它。
// 不剥这一层，interactiveParentAddress 的字符串拆分分支会把它拆成
// ("agent", "web:web-4") —— 一个父会话树里必然 miss 的身份 ⇒ 行 orphan。
//
// 判据复用 isMirrorSessionAddress（定义见 interactive.go:3598；其唯一实现是
// agentContextMirrorTarget，**与 sessionAddress 共用同一份** —— 生产侧与读侧
// 各写一份就会漂移，cli 父活洞正是这么漏掉的）：首个 "/" 之前是
// "<ch>:<非空 chatID>" 的 "agent:<key>" 是真子代理地址，绝不剥（剥了会打到
// web 渠道的畸形 chatID）；首个 "/" 之前是 "<ch>:"（chatID 为空，cli 路径父
// "agent:cli:/repo" 就是这种）或整条不含 "/" 的才是镜像。
//
// 循环只为防御「镜像套镜像」（"agent:agent:web:web-4"）。上限 4 轮的残留条件：
// ≥5 层镜像会残留一层未剥 —— 不可产生（sessionAddress 每次调用只剥一层，
// 且剥完就不再是镜像形态），上限只是防死循环的死线，不是功能边界。
func normalizeStoredParentKey(parentKey string) string {
	return sessionaddr.NormalizeStoredParent(parentKey)
}

// interactiveParentAddress 把子代理的 parentKey（父会话地址 = sessionAddress 的
// 结果）解析成**父会话的身份**，供列表/树挂载使用。
//
// parentKey 有两种形态，且**无法只靠字符串区分**（cli 主会话地址
// "cli:/repo:x" 同样含 "/"）：
//   - 一级子代理：父是普通会话，"web:web-4" / "cli:/repo:x"
//   - 嵌套子代理：父是另一个子代理，其地址就是那个会话的 map key
//
// 因此以**注册表存在性**为准：命中 → 父是 agent 会话（返回 map key 本身）；
// 未命中 → 按 "channel:chatID" 拆成普通会话父。
//
// ③ 之前先剥**存量镜像层**（normalizeStoredParentKey）：df68f64a 之前 spawn
// 的会话 parentKey 是 "agent:web:web-4"，直接拆会得到 ("agent","web:web-4")。
// 详见 normalizeStoredParentKey 的注释。
func (a *Agent) interactiveParentAddress(parentKey string) (channel, chatID string) {
	if parentKey == "" {
		return "", ""
	}
	if _, ok := a.interactiveSubAgents.Load(parentKey); ok {
		return "agent", parentKey
	}
	if canon := canonicalAgentChatID(parentKey); canon != parentKey {
		if _, ok := a.interactiveSubAgents.Load(canon); ok {
			return "agent", canon
		}
	}
	// ③ 存量镜像兜底（2026-11-04 打回项）：df68f64a 之前写进 parentKey 的
	// "agent:web:web-4" 先剥成 "web:web-4" 再拆，否则会拆出 ("agent","web:web-4")
	// 这个不存在的父身份（父会话树里 lookupAgent 必然 miss ⇒ 行 orphan）。
	if mirror := normalizeStoredParentKey(parentKey); mirror != parentKey {
		if ch, rest, ok := splitSessionAddress(mirror); ok {
			return ch, rest
		}
	}
	// agent: 前缀既不是可识别的镜像、也不是注册表里的 agent 会话（例如
	// 同源形态 "agent:web-4"，即 origin=(channel=agent, chatID=web-4) 的旧结果）：
	// 这一层里 channel 分隔已经丢了，**无法由字符串还原**父 channel，任何拆分都是
	// 猜（拆成 ("agent","web-4") 只会让行 orphan）。如实按字符串拆，保持
	// 45b69ce5 的行为，不做假父；这类形态在生产库里 0 行（见 FIX.md §8）。
	// 嵌套子代理的父已卸载/尚未恢复时，parentKey 仍可能是 "web:web-4/court.shoufu:main"
	// 这样的裸子代理 key：不能拆成 ("web", "web-4/court.shoufu:main") 制造假顶层主会话；
	// 保留为 ("agent", parentKey) 让树构建器挂到真父节点或合成 agent 父。
	if ch, rest, ok := splitSessionAddress(parentKey); ok {
		if ch == "web" && isWebSubAgentPath(rest) {
			return "agent", parentKey
		}
		return ch, rest
	}
	return "", ""
}

func isWebSubAgentPath(chatID string) bool {
	if strings.HasPrefix(chatID, "/") {
		return false
	}
	slash := strings.LastIndex(chatID, "/")
	if slash <= 0 || slash == len(chatID)-1 {
		return false
	}
	tail := chatID[slash+1:]
	colon := strings.Index(tail, ":")
	return colon > 0 && colon < len(tail)-1
}

// subAgentEventParentID returns the direct parent identifier for subagent
// lifecycle SSE events. For nested subagents whose direct parent is another
// agent session, it returns "agent:<parentKey>" so the frontend attaches the
// live row directly at depth >= 2 without jumping from depth 1 on refresh.
func (a *Agent) subAgentEventParentID(parentKey, originChatID string) string {
	if parentKey != "" {
		if ch, cid := a.interactiveParentAddress(parentKey); ch == "agent" && cid != "" {
			return sessionaddr.Agent(cid)
		}
	}
	return originChatID
}

// registerWaitReplyEdge checks for circular wait_reply dependencies (A -> ... -> A)
// before blocking in DeliverToInteractive(wait_reply=true), preventing 60-300s
// mutual deadlocks between communicating sub-agents.
func (a *Agent) registerWaitReplyEdge(callerKey, targetKey string) error {
	if callerKey == "" || targetKey == "" {
		return nil
	}
	if callerKey == targetKey {
		return fmt.Errorf("deadlock prevented: agent %q cannot wait_reply on itself", callerKey)
	}
	a.waitReplyMu.Lock()
	defer a.waitReplyMu.Unlock()
	if a.waitReplyEdges == nil {
		a.waitReplyEdges = make(map[string]string)
	}
	// Walk from targetKey along active wait edges to check if it reaches callerKey.
	cur := targetKey
	for depth := 0; depth < 32 && cur != ""; depth++ {
		next, ok := a.waitReplyEdges[cur]
		if !ok {
			break
		}
		if next == callerKey {
			return fmt.Errorf("deadlock prevented: circular wait_reply cycle between %q and %q", callerKey, targetKey)
		}
		cur = next
	}
	a.waitReplyEdges[callerKey] = targetKey
	return nil
}

func (a *Agent) unregisterWaitReplyEdge(callerKey, targetKey string) {
	if callerKey == "" {
		return
	}
	a.waitReplyMu.Lock()
	if a.waitReplyEdges != nil && a.waitReplyEdges[callerKey] == targetKey {
		delete(a.waitReplyEdges, callerKey)
	}
	a.waitReplyMu.Unlock()
}

// assertSubtreeOwnership ensures that when a sub-agent (ctx carries bgParentKey)
// calls unload/interrupt/inspect, the target session is a descendant of the
// caller rather than the caller's parent or an unrelated sibling.
func (a *Agent) assertSubtreeOwnership(ctx context.Context, channel, chatID, roleName, instance string) error {
	callerKey, _ := ctx.Value(bgParentKey{}).(string)
	if callerKey == "" {
		return nil // main agent owns its whole session tree
	}
	targetKey, err := a.resolveInteractiveSessionKey(channel, chatID, roleName, instance)
	if err != nil {
		return nil // let the actual operation return the standard "not found" error
	}
	if targetKey == callerKey {
		return fmt.Errorf("subtree isolation: sub-agent %q cannot manage itself via SubAgent tool", callerKey)
	}
	// Walk parentKey links from targetKey upward to verify callerKey is an ancestor.
	curKey := targetKey
	for depth := 0; depth < 16 && curKey != ""; depth++ {
		raw, ok := a.interactiveSubAgents.Load(curKey)
		if !ok {
			break
		}
		ia, ok := raw.(*interactiveAgent)
		if !ok || ia == nil {
			break
		}
		ia.mu.Lock()
		pKey := ia.parentKey
		ia.mu.Unlock()
		if pKey == callerKey || pKey == sessionaddr.Agent(callerKey) {
			return nil
		}
		// Strip leading "agent:" if present and walk up.
		curKey = sessionaddr.TrimAgentLayers(pKey)
	}
	return fmt.Errorf("subtree isolation: sub-agent %q may only manage its own descendant sub-agents (target %q is outside its subtree)", callerKey, targetKey)
}

// resumeStrandedSubAgentPendingMessages delivers messages that arrived in
// ia.pendingMessages during a sub-agent's final text-only iteration (when
// postToolProcessing never ran to drain them). Runs asynchronously outside
// ia.mu so the finished Run releases its lock and operation gate cleanly.
func (a *Agent) resumeStrandedSubAgentPendingMessages(key, originSender string, pending []pendingUserMsg) {
	if len(pending) == 0 || a.IsShuttingDown() {
		for _, p := range pending {
			if p.replyCh != nil {
				select {
				case p.replyCh <- nil:
				default:
				}
			}
		}
		return
	}
	parts := make([]string, 0, len(pending))
	allAutomatic := true
	origin := ""
	for _, p := range pending {
		if p.replyCh != nil {
			select {
			case p.replyCh <- nil:
			default:
			}
		}
		if strings.TrimSpace(p.content) != "" {
			parts = append(parts, p.content)
		}
		if !p.automatic {
			allAutomatic = false
		}
		if origin == "" && p.origin != "" {
			origin = p.origin
		}
	}
	if len(parts) == 0 {
		return
	}
	joined := strings.Join(parts, "\n\n---\n\n")
	meta := map[string]string{}
	if allAutomatic && origin != "" {
		meta[triggerSourceMetadataKey] = origin
	}
	go func() {
		if _, err := a.sendToExactInteractiveSession(key, originSender, joined, meta); err != nil {
			log.WithError(err).WithField("key", key).Warn("Failed to resume stranded pending messages for interactive sub-agent")
		}
	}()
}

// splitSessionAddress 把会话地址 "channel:chatID" 拆回 (channel, chatID)。
// 与 sessionAddress 互逆，用于把 ia.parentKey 还原成父会话的身份：
//   - "web:web-4"                          → ("web", "web-4")       主会话父
//   - "agent:web:web-4/court.shoufu:main"  → ("agent", "web:web-4/court.shoufu:main")
//     后者正是父子代理的 interactive map key，可直接喂给 lookupAgent。
func splitSessionAddress(addr string) (channel, chatID string, ok bool) {
	ch, rest, cut := strings.Cut(addr, ":")
	if !cut || ch == "" || rest == "" {
		return "", "", false
	}
	return ch, rest, true
}

// isMirrorSessionAddress 判断地址是否仍是执行上下文镜像（"agent:<ch>:<chatID>"）。
// 判据与生产侧 sessionAddress **共用同一个** agentContextMirrorTarget：
// 只有 rest 是「镜像的 chatID 部分」时才为真 —— 真子代理地址
// （"agent:web:web-4/role:inst"，首个 "/" 前 chatID 非空）不算镜像，
// 而 cli 路径父 "agent:cli:/home/smith/repo"（首个 "/" 前是 "cli:"）算镜像。
func isMirrorSessionAddress(addr string) bool {
	rest := sessionaddr.TrimAgentLayers(addr)
	if rest == addr {
		return false
	}
	_, mirror := agentContextMirrorTarget(rest)
	return mirror
}

func resolveOriginIDs(msg bus.InboundMessage) (channel, chatID, sender string) {
	channel = msg.OriginChannel()
	chatID = msg.OriginChatID()
	sender = msg.OriginSenderID()
	if channel == "" {
		channel = msg.Channel
	}
	if chatID == "" {
		chatID = msg.ChatID
	}
	if sender == "" {
		sender = msg.SenderID
	}
	return
}

// InteractiveSessionInfo represents a snapshot of an interactive agent session.
type InteractiveSessionInfo struct {
	Role          string
	Instance      string
	Running       bool
	Background    bool
	Task          string // one-shot subagent task description (empty for interactive)
	Preview       string // latest progress/last reply summary for panel display
	ChatID        string // parent session's chatID (for cross-session listing)
	Key           string // full interactive session key: channel:chatID/role[:instance]
	ParentKey     string // direct parent interactive key when nested, empty for main sessions
	ParentChannel string // direct parent channel derived from ParentKey or Key
	ParentChatID  string // direct parent chatID derived from ParentKey or Key
}

// ListInteractiveSessions returns info about all interactive sessions matching the given channel/chatID prefix.
// If chatID is empty, all sessions for that channel are returned (for cross-session listing).
func (a *Agent) ListInteractiveSessions(channel, chatID string) []InteractiveSessionInfo {
	a.cleanupExpiredSessions()
	var prefix string
	if chatID != "" {
		prefix = qualifyChatID(channel, chatID) + "/"
	} else {
		prefix = channel + ":"
	}
	var results []InteractiveSessionInfo

	a.interactiveSubAgents.Range(func(key, value any) bool {
		keyStr, ok := key.(string)
		if !ok {
			return true
		}
		// Only return sessions belonging to this channel (and chatID if specified)
		if !strings.HasPrefix(keyStr, prefix) {
			return true
		}
		ia, ok := value.(*interactiveAgent)
		if !ok || ia == nil {
			return true
		}
		if ia.isDestroyed() {
			return true // 正在销毁：不再出现在列表里
		}
		ia.mu.Lock()
		parentChannel, parentChatID := parseInteractiveKeyParent(keyStr)
		if ia.parentKey != "" {
			if ch, chatID := a.interactiveParentAddress(ia.parentKey); ch != "" {
				parentChannel, parentChatID = ch, chatID
			}
		}
		info := InteractiveSessionInfo{
			Role:          ia.roleName,
			Instance:      ia.instance,
			Running:       ia.running,
			Background:    ia.background,
			Task:          ia.task,
			Preview:       summarizeInteractivePreviewLocked(ia),
			ChatID:        parseInteractiveKeyChatID(keyStr),
			Key:           keyStr,
			ParentKey:     ia.parentKey,
			ParentChannel: parentChannel,
			ParentChatID:  parentChatID,
		}
		ia.mu.Unlock()
		results = append(results, info)
		return true
	})
	return results
}

// ListAllInteractiveSessions 一次遍历返回**所有 channel** 的会话（key 前缀按
// channel 分组）。
//
// 2026-11-09 性能：/api/session-tree 旧路径先 ListInteractiveSessions("web")、
// 再 ("cli")、再 ("agent") —— 三次都跑 cleanupExpiredSessions（各遍历 471 项并加锁）
// 且各自完整 Range 一遍 map。单次遍历按前缀分组，语义完全等价、开销降到 1/3。
func (a *Agent) ListAllInteractiveSessions() map[string][]InteractiveSessionInfo {
	a.cleanupExpiredSessions()
	out := make(map[string][]InteractiveSessionInfo, 4)
	a.interactiveSubAgents.Range(func(key, value any) bool {
		keyStr, ok := key.(string)
		if !ok {
			return true
		}
		ia, ok := value.(*interactiveAgent)
		if !ok || ia == nil || ia.isDestroyed() {
			return true
		}
		channel := keyStr
		if i := strings.Index(keyStr, ":"); i > 0 {
			channel = keyStr[:i]
		}
		ia.mu.Lock()
		parentChannel, parentChatID := parseInteractiveKeyParent(keyStr)
		if ia.parentKey != "" {
			// 与 ListInteractiveSessions 保持一致：父地址由 interactiveParentAddress
			// 解析（父可能是 web/cli/agent 任一 channel）。绝不能硬编码 "agent" ——
			// 那会把 web:chat-x 下的子代理标成 agent:chat-x，父节点找不到变孤儿。
			if ch, cid := a.interactiveParentAddress(ia.parentKey); ch != "" {
				parentChannel, parentChatID = ch, cid
			}
		}
		info := InteractiveSessionInfo{
			Role:          ia.roleName,
			Instance:      ia.instance,
			Running:       ia.running,
			Background:    ia.background,
			Task:          ia.task,
			Preview:       summarizeInteractivePreviewLocked(ia),
			ChatID:        parseInteractiveKeyChatID(keyStr),
			Key:           keyStr,
			ParentKey:     ia.parentKey,
			ParentChannel: parentChannel,
			ParentChatID:  parentChatID,
		}
		ia.mu.Unlock()
		out[channel] = append(out[channel], info)
		return true
	})
	return out
}

func parseInteractiveKeyParent(key string) (channel, chatID string) {
	slashIdx := strings.LastIndex(key, "/")
	if slashIdx <= 0 {
		return "", ""
	}
	colonIdx := strings.Index(key, ":")
	if colonIdx < 0 || colonIdx >= slashIdx {
		return "", ""
	}
	return key[:colonIdx], key[colonIdx+1 : slashIdx]
}

// parseInteractiveKeyChatID extracts the parent chatID from an interactive key.
// Key format: "channel:chatID/roleName:instance"
func parseInteractiveKeyChatID(key string) string {
	// Find the last "/" separator between chatID and roleName.
	// Use LastIndex because chatID can contain "/" (e.g. CLI absolute paths like /home/user/workspace).
	slashIdx := strings.LastIndex(key, "/")
	if slashIdx <= 0 {
		return ""
	}
	// Skip the "channel:" prefix to get chatID
	colonIdx := strings.Index(key, ":")
	if colonIdx < 0 || colonIdx >= slashIdx {
		return ""
	}
	return key[colonIdx+1 : slashIdx]
}

// CountInteractiveSessions returns the number of active interactive sessions for the given channel/chatID.
func (a *Agent) CountInteractiveSessions(channel, chatID string) int {
	return len(a.ListInteractiveSessions(channel, chatID))
}

func summarizeInteractivePreviewLocked(ia *interactiveAgent) string {
	if ia == nil {
		return ""
	}
	if n := len(ia.iterationHistory); n > 0 {
		snap := ia.iterationHistory[n-1]
		if snap.Content != "" {
			return snap.Content
		}
		if snap.Reasoning != "" {
			return snap.Reasoning
		}
		for i := len(snap.Tools) - 1; i >= 0; i-- {
			if snap.Tools[i].Summary != "" {
				return snap.Tools[i].Summary
			}
		}
	}
	if ia.lastError != "" {
		return "Error: " + ia.lastError
	}
	return ia.lastReply
}

// SessionMessage represents a single message in a SubAgent conversation.
type SessionMessage struct {
	Role    string `json:"role"` // "user", "assistant", "system"
	Content string `json:"content"`
}

// AgentSessionDump contains the full state of an interactive SubAgent session
// for rendering in a viewer. Includes messages, iteration snapshots, and
// all metadata needed by the TUI status bar (model name, context limits, token usage).
type AgentSessionDump struct {
	Messages         []SessionMessage    `json:"messages"`
	IterationHistory []IterationSnapshot `json:"iterations"`

	// Status bar metadata — used by TUI to render context bar, model name, etc.
	ModelName        string  `json:"modelName,omitempty"`
	SubscriptionID   string  `json:"subscriptionID,omitempty"`
	MaxContextTokens int64   `json:"maxContextTokens,omitempty"`
	MaxOutputTokens  int64   `json:"maxOutputTokens,omitempty"`
	CompressRatio    float64 `json:"compressRatio,omitempty"`
	PromptTokens     int64   `json:"promptTokens,omitempty"`
	CompletionTokens int64   `json:"completionTokens,omitempty"`
}

// formatAgentSessionMessages renders an interactive session's messages (plus
// the system prompt when non-empty) as display messages for session viewers
// (GetAgentSessionDump / GetAgentSessionDumpByFullKey / GetSessionMessages).
// Tool-call-only assistant messages (empty content) are summarized as
// "[Tool calls: ...]". Caller must hold ia.mu.
func formatAgentSessionMessages(ia *interactiveAgent) []SessionMessage {
	var msgs []SessionMessage
	// Include system prompt if available
	if ia.systemPrompt.Content != "" {
		msgs = append(msgs, SessionMessage{Role: "system", Content: ia.systemPrompt.Content})
	}
	for _, m := range ia.messages {
		content := m.Content
		if content == "" && len(m.ToolCalls) > 0 {
			// Summarize tool calls for display
			var toolNames []string
			for _, tc := range m.ToolCalls {
				toolNames = append(toolNames, tc.Name)
			}
			content = "[Tool calls: " + strings.Join(toolNames, ", ") + "]"
		}
		if content != "" {
			msgs = append(msgs, SessionMessage{Role: m.Role, Content: content})
		}
	}
	return msgs
}

// GetAgentSessionDump returns the full session state for viewer rendering.
func (a *Agent) GetAgentSessionDump(channel, chatID, roleName, instance string) (*AgentSessionDump, bool) {
	key := interactiveKey(channel, chatID, roleName, instance)
	val, ok := a.interactiveSubAgents.Load(key)
	if !ok {
		return nil, false
	}
	ia, ok := val.(*interactiveAgent)
	if !ok || ia == nil {
		return nil, false
	}

	ia.mu.Lock()
	defer ia.mu.Unlock()

	msgs := formatAgentSessionMessages(ia)

	iters := make([]IterationSnapshot, len(ia.iterationHistory))
	copy(iters, ia.iterationHistory)

	return &AgentSessionDump{
		Messages:         msgs,
		IterationHistory: iters,
		ModelName:        ia.modelName(),
		SubscriptionID:   ia.subID,
		MaxContextTokens: ia.maxContextTokens(),
		MaxOutputTokens:  ia.maxOutputTokens(),
		CompressRatio:    ia.compressRatio(),
		PromptTokens:     ia.promptTokens,
		CompletionTokens: ia.completionTokens,
	}, true
}

// GetAgentSessionDumpByFullKey returns the session state using the full interactiveKey
// (e.g. "cli:/home/user/project/role:instance") directly, without needing to decompose it.
func (a *Agent) GetAgentSessionDumpByFullKey(fullKey string) (*AgentSessionDump, bool) {
	val, ok := a.interactiveSubAgents.Load(fullKey)
	if !ok {
		return nil, false
	}
	ia, ok := val.(*interactiveAgent)
	if !ok || ia == nil {
		return nil, false
	}

	ia.mu.Lock()
	defer ia.mu.Unlock()

	msgs := formatAgentSessionMessages(ia)

	iters := make([]IterationSnapshot, len(ia.iterationHistory))
	copy(iters, ia.iterationHistory)

	return &AgentSessionDump{
		Messages:         msgs,
		IterationHistory: iters,
		ModelName:        ia.modelName(),
		SubscriptionID:   ia.subID,
		MaxContextTokens: ia.maxContextTokens(),
		MaxOutputTokens:  ia.maxOutputTokens(),
		CompressRatio:    ia.compressRatio(),
		PromptTokens:     ia.promptTokens,
		CompletionTokens: ia.completionTokens,
	}, true
}

// GetSessionMessages returns the conversation history of a specific interactive SubAgent session.
// Returns the messages and true if found, nil and false otherwise.
func (a *Agent) GetSessionMessages(channel, chatID, roleName, instance string) ([]SessionMessage, bool) {
	key := interactiveKey(channel, chatID, roleName, instance)
	val, ok := a.interactiveSubAgents.Load(key)
	if !ok {
		return nil, false
	}
	ia, ok := val.(*interactiveAgent)
	if !ok || ia == nil {
		return nil, false
	}

	ia.mu.Lock()
	defer ia.mu.Unlock()

	return formatAgentSessionMessages(ia), true
}

// GetIterationSnapshots returns the in-memory iteration snapshots of a
// (sub)agent session — including, when logprob collection was enabled, the
// per-iteration `TokenLogprobs`.
//
// 2026-12-02 新增（GRPO/RL 数据导出用）：
// session.json 的 `iterations[]` 走的是 ExportedIteration（镜像 iteration_history
// 表），而该表不存 token logprob —— 落库即丢。本方法直接读内存快照，
// 是唯一能拿到完整 token 级概率的路径。
//
// 返回的切片是浅拷贝（快照本身是值类型，但 Tools/TokenLogprobs 是切片 →
// 调用方只读即可；导出场景不会并发修改）。
func (a *Agent) GetIterationSnapshots(channel, chatID, roleName, instance string) ([]IterationSnapshot, bool) {
	key := interactiveKey(channel, chatID, roleName, instance)
	val, ok := a.interactiveSubAgents.Load(key)
	if !ok {
		return nil, false
	}
	ia, ok := val.(*interactiveAgent)
	if !ok || ia == nil {
		return nil, false
	}

	ia.mu.Lock()
	defer ia.mu.Unlock()

	out := make([]IterationSnapshot, len(ia.iterationHistory))
	copy(out, ia.iterationHistory)
	return out, true
}

// LatestIterationSnapshots returns the iteration snapshots of the most
// recently created interactive (sub)agent session, plus its key.
//
// 2026-12-02 新增（GRPO/RL 导出用）：
// `xbot-cli --local -p` 每跑一次都会建一个 instance 名带时间戳的 oneshot 会话
// （`oneshot-<role>-<unixnano>`），调用方无法预知名字。本方法按创建时间取最新的
// 那一个（snapshot 里已含逐轮 TokenLogprobs），供 --export-rl 使用。
func (a *Agent) LatestIterationSnapshots() ([]IterationSnapshot, string, bool) {
	var best []IterationSnapshot
	var bestKey string
	var bestNano int64
	a.interactiveSubAgents.Range(func(k, v any) bool {
		ia, ok := v.(*interactiveAgent)
		if !ok || ia == nil {
			return true
		}
		key, _ := k.(string)
		// 只认 oneshot-* （bench/RL 的一次性执行会话）
		if !strings.Contains(key, "oneshot-") {
			return true
		}
		ia.mu.Lock()
		n := len(ia.iterationHistory)
		var last IterationSnapshot
		if n > 0 {
			last = ia.iterationHistory[n-1]
		}
		ia.mu.Unlock()
		// 用最后一轮的 turn/iteration 无法比较新旧，改用 key 里的 unixnano
		nano := parseOneshotNano(key)
		if nano > bestNano {
			bestNano = nano
			bestKey = key
			ia.mu.Lock()
			best = make([]IterationSnapshot, len(ia.iterationHistory))
			copy(best, ia.iterationHistory)
			ia.mu.Unlock()
			_ = last
		}
		return true
	})
	if best == nil {
		return nil, "", false
	}
	return best, bestKey, true
}

// parseOneshotNano extracts the unixnano suffix from a key like
// `cli:/path#xbot:oneshot-explore-1733123456789012345`.
func parseOneshotNano(key string) int64 {
	idx := strings.LastIndex(key, "-")
	if idx < 0 || idx == len(key)-1 {
		return 0
	}
	var n int64
	for _, c := range key[idx+1:] {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int64(c-'0')
	}
	return n
}
