package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"xbot/internal/sessionaddr"

	"xbot/agent/hooks"
	"xbot/bus"
	"xbot/channel"
	"xbot/channel/cli"
	"xbot/channel/web"
	"xbot/clipanic"
	"xbot/cron"
	"xbot/event"
	"xbot/llm"
	log "xbot/logger"
	"xbot/memory"
	"xbot/memory/letta"
	"xbot/plugin"
	"xbot/protocol"
	"xbot/session"
	"xbot/storage"
	"xbot/storage/common"
	"xbot/tools"
)

// ErrLLMGenerate 表示 LLM 生成调用失败（网络、API 4xx/5xx 等）
// isExternalDependencyFailure reports whether err looks like a network-layer
// failure to reach an upstream service (model endpoint, remote API) rather than
// a defect in this process.
//
// 判据只看传输层特征串：进程没有任何代码路径能"制造"一次 i/o timeout，
// 出现它就意味着目标主机/端口不可达。这类事件该被记录、该告警，但不该占用
// 程序错误（level=error）的信用额度。
func isExternalDependencyFailure(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, sig := range []string{
		"i/o timeout",
		"connection refused",
		"connection reset by peer",
		"no such host",
		"network is unreachable",
		"tls handshake timeout",
		"context deadline exceeded",
	} {
		if strings.Contains(s, sig) {
			return true
		}
	}
	return false
}

var ErrLLMGenerate = errors.New("LLM generate failed")

// assertNoSystemPersist checks that a system message is not being persisted to session.
// Returns error if a system message is detected — callers should skip the message and log.
func assertNoSystemPersist(m llm.ChatMessage) error {
	if m.Role == "system" {
		log.WithField("message", m).Error("ASSERT: must not persist system message to session")
		return fmt.Errorf("must not persist system message to session")
	}
	return nil
}

// copyMessages creates a shallow copy of the messages slice so that
// in-place modifications don't mutate the original cfg.Messages backing
// array or session storage.
func copyMessages(msgs []llm.ChatMessage) []llm.ChatMessage {
	cpy := make([]llm.ChatMessage, len(msgs))
	copy(cpy, msgs)
	return cpy
}

// formatErrorForUser 将错误格式化为对用户可见的提示
func formatErrorForUser(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, ErrLLMGenerate) {
		return fmt.Sprintf("LLM 服务调用失败，请稍后重试或检查配置。\n错误详情: %v", err)
	}
	return fmt.Sprintf("处理消息时发生错误: %v", err)
}

// resolveMemoryProvider returns the effective memory provider.
//
// 用户决策（2026-09-17 再次确认）：**缺省必须是内置 xbot**（此前缺省为 "flat"）。
// 空值一律落到 xbot —— 不猜别的 provider（用户铁律：严禁推断/自动 fallback）。
// "none" 是显式关闭记忆的一等模式，原样透传（绝不回落到 xbot）。
func resolveMemoryProvider(cfg string) string {
	if cfg == "" {
		return "xbot"
	}
	return cfg
}

// evalRealPath resolves a path to its real absolute path, following symlinks.
// Falls back to filepath.Abs on error.
func evalRealPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return abs
	}
	return real
}

func resolveGlobalSkillsDirs(skillsDir string) []string {
	var dirs []string

	// 1. Add the configured/default xbot skills dir (~/.xbot/skills)
	if skillsDir != "" {
		dirs = append(dirs, evalRealPath(skillsDir))
	}

	// 2. Auto-detect Codex/Cursor-compatible global skills dir: ~/.agents/skills
	//    This allows xbot to automatically pick up skills installed by Codex, Cursor,
	//    or other agents that follow the ~/.agents/ convention, without requiring symlinks.
	//    Only add it if the directory actually exists, and deduplicate by real path
	//    (in case skillsDir is a symlink pointing to ~/.agents/skills or vice versa).
	if home, err := os.UserHomeDir(); err == nil {
		agentsSkillsDir := filepath.Join(home, ".agents", "skills")
		if info, err := os.Stat(agentsSkillsDir); err == nil && info.IsDir() {
			real := evalRealPath(agentsSkillsDir)
			alreadyIncluded := false
			for _, d := range dirs {
				if d == real {
					alreadyIncluded = true
					break
				}
			}
			if !alreadyIncluded {
				dirs = append(dirs, real)
			}
		}
	}

	return dirs
}

// metaTools are tools that manage/search other tools — not useful to index.
var metaTools = map[string]bool{
	"search_tools": true,
	"manage_tools": true,
}

// IndexGlobalTools indexes all global tools for semantic search:
// built-in registry tools, tool groups, and global MCP servers.
// Call after all tools are registered. Uses full-replace semantics
// so stale entries from removed tools are automatically cleaned up.
func (a *Agent) IndexGlobalTools() {
	registry := a.tools
	multiSession := a.multiSession
	globalMCPConfigPath := filepath.Join(a.xbotHome, "mcp.json")

	ctx := context.Background()
	var toolEntries []memory.ToolIndexEntry
	indexed := make(map[string]bool) // track indexed tool names to avoid duplicates

	// 1. Index built-in tool groups (like Feishu tools)
	toolGroups := registry.GetToolGroups()
	for _, group := range toolGroups {
		for _, toolName := range group.ToolNames {
			tool, ok := registry.Get(toolName)
			desc := fmt.Sprintf("Built-in tool group: %s", group.Name)
			var channels []string
			if ok {
				if toolDesc := tool.Description(); toolDesc != "" {
					desc = fmt.Sprintf("Tool: %s. %s", toolName, toolDesc)
				}
				if cp, ok := tool.(tools.ChannelProvider); ok {
					channels = cp.SupportedChannels()
				}
			}
			if group.Instructions != "" {
				desc = fmt.Sprintf("%s. %s", desc, group.Instructions)
			}
			toolEntries = append(toolEntries, memory.ToolIndexEntry{
				Name:        toolName,
				ServerName:  group.Name,
				Source:      "global",
				Description: desc,
				Channels:    channels,
			})
			indexed[toolName] = true
		}
	}

	// 2. Index all registry tools not already covered by tool groups
	for _, tool := range registry.List() {
		name := tool.Name()
		if indexed[name] || metaTools[name] {
			continue
		}
		var channels []string
		if cp, ok := tool.(tools.ChannelProvider); ok {
			channels = cp.SupportedChannels()
		}
		toolEntries = append(toolEntries, memory.ToolIndexEntry{
			Name:        name,
			ServerName:  "builtin",
			Source:      "global",
			Description: tool.Description(),
			Channels:    channels,
		})
		indexed[name] = true
	}

	// 3. Index global MCP servers (non-blocking: starts background init, re-indexes once on completion)
	//    We do NOT use SetOnChange here because IndexGlobalTools creates a fresh
	//    mcpMgr each call, and onChange would trigger another IndexGlobalTools →
	//    another mcpMgr → infinite goroutine chain. Instead, we fire a single
	//    background re-index that creates its own mcpMgr with sync.Once guard.
	dummySessionKey := "indexing:dummy"
	mcpMgr := tools.NewSessionMCPManager(
		dummySessionKey,
		"system0",
		globalMCPConfigPath,
		"", "", 30*time.Minute,
	)
	if mcpMgr != nil {
		catalog := mcpMgr.GetCatalog() // non-blocking: returns current (may be empty on first call)
		for _, entry := range catalog {
			for _, toolName := range entry.ToolNames {
				fullName := fmt.Sprintf("mcp_%s_%s", entry.Name, toolName)
				desc := fmt.Sprintf("MCP server: %s. Tool: %s", entry.Name, toolName)
				if entry.Instructions != "" {
					desc = fmt.Sprintf("%s. %s", desc, entry.Instructions)
				}
				toolEntries = append(toolEntries, memory.ToolIndexEntry{
					Name:        fullName,
					ServerName:  entry.Name,
					Source:      "global",
					Description: desc,
				})
			}
		}
		mcpMgr.Close()
	}

	if len(toolEntries) == 0 {
		log.Info("No tools to index")
		return
	}

	if err := multiSession.IndexToolsForTenant(ctx, 0, toolEntries); err != nil {
		log.WithError(err).Warn("Failed to index global tools")
		return
	}

	log.WithField("count", len(toolEntries)).Infof("Indexed %d global tools (registry + tool groups + MCP)", len(toolEntries))
}

// bgSessionState tracks per-session state for bg notification delivery.
// Registered in bgSessionStates when a chatWorker starts, deregistered on exit.
//
// Architecture:
//   - bgNotifyLoop ALWAYS buffers to bgRunPending, NEVER processes directly.
//   - After buffering, it signals the session's notifyCh.
//   - chatProcessLoop drains pending notifications after each turn completes
//     (after response is sent), guaranteeing injectCLIUserMessage won't race
//     with the turn's reply on asyncCh.
//   - chatWorker drains pending notifications when idle (chatProcessLoop is
//     waiting on msgCh), checked via busy flag to avoid racing with response sends.
//   - During active Run, wireBgNotificationDrain picks up notifications between
//     iterations as tool results.
type bgSessionState struct {
	notifyCh   chan struct{} // buffered(1): signal that bgRunPending has new items
	busy       atomic.Bool   // true while chatProcessLoop is processing a turn
	deliveryMu sync.Mutex    // serializes busy state transitions with structuredQueue push/flush

	// activeTurnID is the TurnID of the currently-processing turn. Set by
	// chatProcessLoop when it generates a new TurnID; read by sendMessage to
	// stamp the TurnID on the reply OutboundMsg. chatProcessLoop is serial per
	// session, so there is no concurrent write — but sendMessage may be called
	// from the Run's goroutine (ProgressNotifier), hence atomic.
	activeTurnID atomic.Uint64
	// activeIteration is the iteration number of the currently-processing
	// iteration. Set by runState.beginIteration via cfg.OnIterationChange so
	// stream callbacks can stamp the iteration on stream_content events —
	// without it the frontend cannot tell that a new iteration started when
	// only reasoning/content streams arrive (no structured event), and it
	// keeps rendering the previous iteration's content/tools (iter2 shows
	// iter1's content1 tool1).
	activeIteration atomic.Int64
	turnIDSeq       atomic.Uint64 // per-session monotonic TurnID counter
	// lastTurnID tracks the most recently assigned TurnID for monotonicity
	// assertions. Must be strictly increasing; a regression or non-increment
	// indicates a turn lifecycle bug.
	lastTurnID atomic.Uint64

	// drainedThisRun tracks notifications consumed by DrainBgNotifications
	// during the current Run. If the Run is cancelled, pending notifications
	// are recorded in the interrupted turn and this tracking is cleared so the
	// same notification is not delivered as a fresh user message.
	// Cleared on normal/error completion (notifications were processed).
	drainedThisRunMu sync.Mutex
	drainedThisRun   []tools.BgNotification

	// queue mirrors the messages sitting in the serial per-chat msgCh
	// (admitted, not yet dequeued by chatProcessLoop). msgCh is a plain Go
	// channel — it cannot be inspected or selectively removed — so this
	// shadow list is the ONLY source of queue visibility (Web Staging Tray,
	// queue list/cancel REST). Lifecycle: append on admit, shift on dequeue,
	// mark-cancelled from the REST queue API (dequeue then skips processing).
	// See session_queue.go for the invariant (seq = turn_id = dequeue order).
	//
	// ORDER IS AUTHORITATIVE HERE, not in msgCh: the Staging Tray lets the user
	// drag pending messages into a new order (Agent.ReorderQueue), and the
	// reorder is projected onto the channel by draining + re-emitting the
	// buffered messages in this list's order (see reorderChannelLocked).
	queueMu sync.Mutex
	queue   []queuedEntry

	// msgCh is the delivery channel this session's chatProcessLoop drains.
	// Stored so the reorder path can re-project the queue order onto it.
	// Guarded by msgChMu + msgChClosed so shutdown close never races with ReorderQueue/admit.
	msgChMu     sync.Mutex
	msgChClosed bool
	msgCh       chan bus.InboundMessage

	// inflightAdmits counts admits currently between queueAppend and the
	// completion of their channel send. While it is > 0 the message is already
	// visible in the shadow queue (and in the emitted queue_state snapshot) but
	// NOT yet in msgCh — draining the channel then would miss it, so a reorder
	// projection would silently disagree with the displayed order. Reachable
	// only when the channel is saturated (the producer blocks until the consumer
	// frees a slot): with room, the send completes in the append critical
	// window. ReorderQueue waits briefly for it to drain, then refuses (no-op)
	// rather than projecting a partial order.
	inflightAdmits atomic.Int64
}

// sessionOperationGate serializes a chat turn with destructive session
// operations such as rewind. The channel form supports context-aware waiting
// for turns and non-blocking acquisition for API requests.
type sessionOperationGate struct {
	token chan struct{}
	refs  int // guarded by Agent.sessionOperationGatesMu
}

func newSessionOperationGate() *sessionOperationGate {
	return &sessionOperationGate{token: make(chan struct{}, 1)}
}

type sessionOperationLease struct {
	owner    *Agent
	key      string
	gate     *sessionOperationGate
	released atomic.Bool
}

func (l *sessionOperationLease) lock(ctx context.Context) bool {
	if l == nil || l.released.Load() {
		return false
	}
	select {
	case l.gate.token <- struct{}{}:
		return true
	case <-ctx.Done():
		l.release()
		return false
	}
}

func (l *sessionOperationLease) tryLock() bool {
	if l == nil || l.released.Load() {
		return false
	}
	select {
	case l.gate.token <- struct{}{}:
		return true
	default:
		l.release()
		return false
	}
}

func (l *sessionOperationLease) unlock() {
	if l == nil || l.released.Load() {
		return
	}
	<-l.gate.token
	l.release()
}

func (l *sessionOperationLease) release() {
	if l == nil || !l.released.CompareAndSwap(false, true) {
		return
	}
	l.owner.releaseSessionOperationGate(l.key, l.gate)
}

const bgNotificationMetadataKey = "xbot_internal_bg_notification"

// acknowledgeDrainedThisRun removes notifications only after their synthetic
// tool pairs have been durably persisted.
func (ss *bgSessionState) acknowledgeDrainedThisRun(count int) {
	if count <= 0 {
		return
	}
	ss.drainedThisRunMu.Lock()
	defer ss.drainedThisRunMu.Unlock()
	if count >= len(ss.drainedThisRun) {
		ss.drainedThisRun = nil
		return
	}
	ss.drainedThisRun = append([]tools.BgNotification(nil), ss.drainedThisRun[count:]...)
}

func (ss *bgSessionState) snapshotDrainedThisRun() []tools.BgNotification {
	ss.drainedThisRunMu.Lock()
	defer ss.drainedThisRunMu.Unlock()
	return append([]tools.BgNotification(nil), ss.drainedThisRun...)
}

func (ss *bgSessionState) takeDrainedThisRun() []tools.BgNotification {
	ss.drainedThisRunMu.Lock()
	defer ss.drainedThisRunMu.Unlock()
	drained := ss.drainedThisRun
	ss.drainedThisRun = nil
	return drained
}

// clearDrainedThisRun discards any stale tracking after a successful turn.
func (ss *bgSessionState) clearDrainedThisRun() {
	ss.drainedThisRunMu.Lock()
	ss.drainedThisRun = nil
	ss.drainedThisRunMu.Unlock()
}

// nextTurnID atomically increments and returns the next per-session TurnID.
// Called by chatProcessLoop when dequeuing a message. Thread-safe via atomic.
func (ss *bgSessionState) nextTurnID() uint64 {
	return ss.turnIDSeq.Add(1)
}

// setActiveTurn records the TurnID of the currently-processing turn so that
// sendMessage can stamp it on the reply OutboundMsg.
func (ss *bgSessionState) setActiveTurn(id uint64) {
	ss.activeTurnID.Store(id)
}

// Agent 核心 Agent 引擎
type Agent struct {
	bus          *bus.MessageBus
	multiSession *session.MultiTenantSession // Multi-tenant session manager
	tools        *tools.Registry

	skills             *SkillStore
	agents             *AgentStore
	chatHistory        *tools.ChatHistoryStore // 聊天历史缓存
	cardBuilder        *tools.CardBuilder      // Card Builder MCP
	workDir            string
	promptLoader       *PromptLoader
	pipeline           *MessagePipeline // 消息构建管道（持有实例，支持运行时动态增删中间件）
	cronPipeline       *MessagePipeline // Cron 专用消息构建管道
	sandboxMode        string           // "none" or "docker"
	sandbox            tools.Sandbox    // Sandbox 实例引用（V4 新增）
	sandboxIdleTimeout time.Duration    // 沙箱空闲超时（0 禁用）
	shuttingDown       atomic.Bool      // true once graceful shutdown begins (distinguishes restart cancel from user cancel/unload)

	// toolProviders are the ordered tool sources for the agent.
	// Priority: agent-core(1) → runner(2) → channel(3) → plugin(4).
	toolProviders   []tools.ToolProvider
	directWorkspace string        // 非空时 workspaceRoot() 直接返回此值（CLI 模式使用）
	maxConcurrency  int           // 最大并发会话处理数
	globalSem       chan struct{} // 全局并发信号量（SetMaxConcurrency 动态重建）
	globalSemMu     sync.Mutex    // 保护 globalSem 替换
	globalSkillDirs []string      // 全局 skill 目录（宿主机路径）
	agentsDir       string
	xbotHome        string // global xbot config dir (e.g. ~/.xbot), used for mcp.json etc.
	// deltaPush 启用流式 delta push（增量文本）。默认 false = 每次推送完整
	// 累积文本（streamContentFunc/streamReasoningFunc 用）。见 Config.DeltaPush。
	deltaPush bool

	// iterationLoopDetection 启用迭代循环检测（连续相同迭代 → 重复 tool call
	// 被替换成 fake LOOP DETECTED 结果 + 连续拦截达上限强制终止 Run）。
	// 来自 config.Agent.Experimental.IterationLoopDetection，默认 false（实验开关）。
	iterationLoopDetection bool

	// 上下文管理配置
	contextManagerConfig *ContextManagerConfig
	contextManagerMu     sync.RWMutex // 保护 contextManager 的并发读写
	contextManager       ContextManager

	// SubAgent 深度控制
	maxSubAgentDepth int

	// interactiveSessionTTLValue 是 interactive SubAgent 会话的空闲 TTL
	// （agent.interactive_session_ttl）。0 = 用 defaultInteractiveSessionTTL。
	// 读路径统一走 (*Agent).interactiveSessionTTL()。
	interactiveSessionTTLValue time.Duration

	// Cron service and scheduler
	cronSvc storage.CronStore
	cronSch *cron.Scheduler

	// Event trigger router
	eventRouter *event.Router

	// User system: holds llmFactory, settingsSvc, identityResolver.
	// Accessed by ResolveUserContext (request path) and infrastructure methods.
	// Never accessed directly by agent loop code — use UserContext from ctx.
	userSys *userSystem

	// 用户级别的信号量：设置了自己的 LLM 配置的用户使用独立信号量
	// key: senderID, value: 用户独立的信号量（容量为1）
	userSemaphores sync.Map // map[string]chan struct{}

	commands         *CommandRegistry                          // 指令注册表
	directSend       func(channel.OutboundMsg) (string, error) // 同步发送，绕过 bus 以获取 message_id
	sessionMsgIDs    sync.Map                                  // key: "channel:chatID" -> 当前 session 已发消息 ID（用于 Patch 更新）
	sessionReplyTo   sync.Map                                  // key: "channel:chatID" -> 用户入站消息 ID（用于首条回复的 reply 模式）
	sessionFinalSent sync.Map                                  // key: "channel:chatID" -> bool, 工具已发送最终回复（如卡片），后续 sendMessage 跳过

	// per-request cancel: 用于 /cancel 取消当前正在处理的请求
	// key: "channel:chatID" -> chan struct{} (buffered, cap=1)
	cancelStateMu sync.Mutex
	chatCancelCh  sync.Map

	// runDoneChs: key: "channel:chatID" -> chan struct{}，在该会话**当前轮**的收尾
	// （processMessage 已返回、cancel 注册已摘除）时 close。
	//
	// ⛔ 存在的唯一理由（用户 2026-10-22：「cancel 只要 api 返回了一定必须已经取消
	// 成功，它是阻塞的」）：旧实现里 interceptCancel 只把信号塞进 chatCancelCh 就
	// 立刻 return，HTTP 已经回了 "已取消"，而 turn 还在跑当前工具 —— 客户端看到的是
	// "取消了但没停"。⇒ 需要一个"这一轮真的结束了"的**权威信号**，让取消方阻塞到
	// 它关闭（见 ActiveRunDone）。
	// 与 chatCancelCh 同生共死：registerActiveCancelState 建，finishActiveCancelState
	// / cleanupStaleCancelState 摘除并 close。
	runDoneChs sync.Map

	// runGen：每个 chat 最近一次 Run 的**轮次代号**（单调递增）。
	// ⛔ 存在的唯一理由（用户 2026-10-17 P0「后端乱发 session_idle」）：回合收尾的 defer 会在
	//   processMessage 返回后**无条件**发 session(idle)。若用户在前一轮收尾前就发来下一条消息
	//   （新一轮已 active），这条**迟到的旧轮 idle** 会落在新轮的 busy 之后 ⇒ 前端（web 与原生一致）
	//   把正在跑的新轮误标 idle ⇒ 卡 busy / 界面冻结。⇒ 只有"仍是当前轮"的收尾才允许发 idle。
	runGenMu sync.Mutex
	runGen   map[string]uint64

	// sessionOperationGates serializes Run/command turns with history rewind.
	// Leases are reference counted under the map mutex so idle entries can be
	// removed without an ABA window that creates two gates for one session.
	sessionOperationGatesMu sync.Mutex
	sessionOperationGates   map[string]*sessionOperationGate

	// pendingCancel: 当 /cancel 到达时 cancelCh 尚未注册（消息还在排队或等信号量），
	// 先记录 pending，chatProcessLoop 注册 cancelCh 后立即消费。
	// key: "channel:chatID" -> bool
	pendingCancel sync.Map

	// lastProgressSnapshot stores the latest channel-agnostic progress snapshot
	// per active chat, updated before broadcasting structured progress. Used by
	// GetActiveProgress to restore any channel after a mid-session reconnect.
	// key: "channel:chatID" -> *protocol.ProgressEvent
	lastProgressSnapshot sync.Map

	// lastStreamStats stores the most recent LLM stream timing stats per session.
	// Unlike lastProgressSnapshot (deleted on turn end), this persists across
	// turns so /info can display TTFT/TPOT even after the turn completes.
	// key: "channel:chatID" -> *protocol.StreamStats
	lastStreamStats sync.Map

	// waitingUserSessions stores pending AskUser prompts per chat.
	// Set when buildWaitingUserOutbound fires; deleted when the answer arrives.
	// Used by GetPendingAskUser to resend ask_user on WS reconnect.
	// key: "channel:chatID" -> *pendingAskUserEntry
	waitingUserSessions sync.Map

	// streamState stores live LLM streaming content per chat, updated by stream
	// callbacks (streamContentFunc/streamReasoningFunc/streamToolCallFunc).
	// GetActiveProgress merges these fields into the returned snapshot.
	// This replaces the old push-based stream event pipeline for local CLI.
	// key: "channel:chatID" -> *atomic.Pointer[protocol.ProgressEvent]
	streamState sync.Map

	// iterationHistories stores completed iteration snapshots per active chat.
	// key: "channel:chatID" -> *[]protocol.ProgressEvent (one per completed iteration)
	// On turn end, the entry is deleted.
	iterationHistories sync.Map

	// activeTurnCompactions stores inline mid-turn compactions per active chat
	// so live progress snapshots and reconnect reloads retain them until commit.
	activeTurnCompactions sync.Map

	// progressSeq stores **per-session** structured-progress seq counters.
	//
	// ⛔ 2026-10-17：此前每个 Run 在 buildMainRunConfig 里新建 `var progressSeq
	// atomic.Uint64` ⇒ **每次 resume 都从 1 重计**。客户端的重放水位（lastSeq）
	// 是 per-turn 的 ⇒ 新 run 的 seq ≤ 旧水位，事件被误判"重放"丢弃
	// （用户症状：迭代不再更新 / 内容回退）。改为 per-session 持久计数器，
	// 首次以 UnixMilli 播种（跨进程重启也单调），此后只增不减。
	// key: "channel:chatID" -> *atomic.Uint64
	// progressSeq sync.Map
	progressSeq sync.Map

	// toolIDs assigns the STABLE server-side call id of every tool call before
	// it first appears in any frame (STATE-MODEL P2 / P3′ / C-8). Tool identity
	// is never the provider's id (which arrives late / in fragments) — that one
	// travels as protocol.ToolProgress.ProviderCallID.
	toolIDs *toolIdentity

	// turnFrames enforces "exactly one done per iteration, exactly one final per
	// turn" (STATE-MODEL C-6 / C-7). Every exit path reports through it; duplicate
	// reports are dropped instead of double-sent.
	turnFrames *turnFrameTracker

	// interactiveSubAgents stores interactive SubAgent sessions
	// key: "channel:chatID/roleName" -> *interactiveAgent
	// sync.Map provides atomic Load/Store/Delete/LoadOrStore, no additional mutex needed
	interactiveSubAgents sync.Map

	// waitReplyMu guards waitReplyEdges (callerKey -> targetKey) for cycle
	// detection in DeliverToInteractive(wait_reply=true).
	waitReplyMu    sync.Mutex
	waitReplyEdges map[string]string

	// messageSender allows sending messages to any Channel via Dispatcher.
	messageSender bus.MessageSender
	// registerAgentChannel registers an AgentChannel in the Dispatcher.
	registerAgentChannel func(name string, runFn bus.RunFn) error
	// unregisterAgentChannel removes an AgentChannel from the Dispatcher.
	unregisterAgentChannel func(name string)

	// hookManager is the shared tool execution hook manager for this Agent and all SubAgents.
	hookManager *hooks.Manager

	// approvalState manages approval handling for privileged operations.
	approvalState *hooks.ApprovalState

	// checkpointState manages file checkpoint snapshots for rewind file rollback.
	checkpointState *hooks.CheckpointState
	// checkpointStores caches per-session CheckpointStores (keyed by session key).
	checkpointStores sync.Map // map[string]*tools.CheckpointStore

	// OffloadStore manages large tool result offload to disk
	offloadStore *OffloadStore

	// maskStores caches per-tenant observation masking stores keyed by tenantID
	// (map[int64]*ObservationMaskStore, lazily created by maskStoreFor). The old
	// shared-singleton + SetTenantID-per-message design raced across tenants:
	// tenant A's Mask could persist into tenant B's directory (cross-tenant data
	// leak) and Recall's disk fallback read B's storeDir. Per-tenant instances
	// bind {baseDir}/{tenantID} once and never switch.
	maskStores sync.Map
	// maskBaseDir is the disk base directory for per-tenant mask stores.
	maskBaseDir string

	// lifecycleStopCh, lifecycleMu, and lifecycleWG own the Agent's long-lived goroutines.
	lifecycleStopCh chan struct{}
	lifecycleMu     sync.Mutex
	lifecycleClosed bool
	lifecycleWG     sync.WaitGroup
	closeOnce       sync.Once

	// contextEditor 管理上下文编辑（Context Editing 工具）
	contextEditor *ContextEditor

	// todoManager 管理当前会话的 TODO 列表
	todoManager *tools.TodoManager

	// goalManager 管理当前会话的 Goal 生命周期
	goalManager *GoalManager

	// modeManager tracks per-session execution mode (normal | plan | autonomous).
	modeManager *ModeManager

	// channelPromptProviders channel 特化 prompt 提供者列表（由外部注入）
	channelPromptProviders []ChannelPromptProvider

	// channelPromptMiddleware 持有 pipeline 中的 ChannelPromptMiddleware 引用，
	// 用于运行时动态添加 provider（通过 AddChannelPromptProvider）。
	channelPromptMiddleware *ChannelPromptMiddleware

	// RegistryManager for skill/agent sharing and marketplace
	registryManager *RegistryManager

	// SettingsService is accessed via a.userSys.settingsSvc (no direct field).

	// TUI control callbacks (set by CLI channel, nil for other channels)
	tuiCtrlFn   func(action string, params map[string]string) (map[string]string, error)
	configGetFn func(key string) (string, error)
	configSetFn func(key, value string) (string, error)

	// channelFinder looks up a channel instance by name (injected from main.go).
	channelFinder func(name string) (channel.Channel, bool)

	// channelRange iterates over all registered channels (injected from main.go).
	// Used for broadcasting to ALL channels (including plugin channels) without
	// hardcoding channel names. nil in standalone mode.
	channelRange func(fn func(string, channel.Channel) bool)

	// cliSenderID is the sender_id used for CLI channel DB operations.
	cliSenderID string

	// admins is the admin allowlist (config agent.admins, senderIDs).
	// After the multi-user removal it is the ONLY source of admin rights for
	// non-trusted channels (feishu/qq/...): cli/web channels are always admin.
	admins []string
	// memoryProvider stores the resolved memory provider type ("flat", "letta", "xbot", "none").
	// Used by SubAgent memory construction to match the parent's provider.
	memoryProvider string

	// bgTaskMgr manages background shell tasks (shared across all sessions).
	// atomic.Pointer: read by background goroutines (bgNotifyLoop) and the
	// message-processing path, replaced via SetBgTaskManager (tests) after
	// New() has started those goroutines — plain field access is a data race.

	// PluginManager manages the plugin system lifecycle
	pluginMgr *plugin.PluginManager
	// webUIReg stores channel-plugin web UI component declarations (web_ui protocol).
	webUIReg  *plugin.WebUIRegistry
	bgTaskMgr atomic.Pointer[tools.BackgroundTaskManager]

	// bgRunPending buffers bg notifications by session. The Run loop drains the
	// current session between iterations; idle sessions drain their own bucket.
	bgRunPending   map[string][]tools.BgNotification
	bgRunPendingMu sync.Mutex

	// bgSessionStates maps chatKey → *bgSessionState for per-session notification signaling.
	// bgNotifyLoop always buffers notifications, then signals the session's state channel.
	// chatWorker registers on entry and deregisters on exit.
	bgSessionStates sync.Map

	// structuredQueues maps chatKey → *StructuredQueue：插队优先队列（结构化消息）。
	// 运行中的 turn 在 iteration 边界消费；空闲时 DeliverStructuredMessage 直接
	// 开启新 turn。见 structured_queue.go。
	structuredQueues sync.Map

	// agentCtx is the Agent-level context, set when Run() starts and cancelled when Run() exits.
	// Background interactive subagents derive their context from this (not from per-request ctx)
	// so they survive across multiple requests and only stop when the parent Agent process exits.
	agentCancelMu sync.Mutex
	agentCtx      context.Context
	agentCancel   context.CancelFunc
}

type pendingAskUserEntry struct {
	mu      sync.RWMutex
	pending *protocol.ProgressEvent
	// createdAt 是这条待答提问的登记时间（D-03）。只有超过 pendingAskUserTTL
	// 的入口才算「陈旧」，才允许被下一轮自动收回；新鲜的提问不得因为用户插了
	// 一句话就被静默取消（旧行为见 autoResolveStalePendingAskUser）。
	createdAt time.Time
	// authRecordID is the id of the persisted ask_question control record
	// this in-memory copy corresponds to (0 until first validated). The
	// persisted ask_question/ask_answer records are the SINGLE authority:
	// an entry the DB has already resolved (ask_answer), or one whose id no
	// longer matches the latest control record, is stale and gets dropped
	// instead of resurrecting the prompt (web store / CLI pending files /
	// Feishu cards must not outlive the DB).
	authRecordID atomic.Int64
}

// SetSettingsService sets the SettingsService (for external injection or override).
func (a *Agent) SetSettingsService(svc *SettingsService) {
	if a.userSys == nil {
		a.userSys = &userSystem{}
	}
	a.userSys.settingsSvc = svc
}

// SetTUICallbacks sets the TUI control and config callbacks (CLI channel only).
func (a *Agent) SetTUICallbacks(
	tuiCtrl func(action string, params map[string]string) (map[string]string, error),
	configGet func(key string) (string, error),
	configSet func(key, value string) (string, error),
) {
	a.tuiCtrlFn = tuiCtrl
	a.configGetFn = configGet
	a.configSetFn = configSet
}

// buildRemoteTUICtrlFn returns a TUIControl callback for remote CLI mode via WS,
// or nil if no RemoteCLIChannel is registered.
func (a *Agent) buildRemoteTUICtrlFn(chanName, chatID string) func(action string, params map[string]string) (map[string]string, error) {
	if a.channelFinder == nil {
		log.WithField("chan", chanName).Debug("buildRemoteTUICtrlFn: channelFinder is nil")
		return nil
	}
	if chanName != "cli" {
		log.WithField("chan", chanName).Debug("buildRemoteTUICtrlFn: channel is not cli")
		return nil
	}
	ch, ok := a.channelFinder("cli")
	if !ok {
		log.Debug("buildRemoteTUICtrlFn: channelFinder('cli') returned not found")
		return nil
	}
	if rc, ok := ch.(*web.RemoteCLIChannel); ok {
		log.WithField("chat_id", chatID).Debug("buildRemoteTUICtrlFn: remote TUI control enabled")
		return func(action string, params map[string]string) (map[string]string, error) {
			return rc.SendTUIControlRequest(chatID, action, params)
		}
	}
	if cch, ok := ch.(*channel.ChannelCliChannel); ok {
		log.WithField("chat_id", chatID).Debug("buildRemoteTUICtrlFn: local CLI TUI control enabled")
		return func(action string, params map[string]string) (map[string]string, error) {
			return cch.SendTUIControlRequest(chatID, action, params)
		}
	}
	log.WithField("type", fmt.Sprintf("%T", ch)).Debug("buildRemoteTUICtrlFn: channel is not RemoteCLIChannel or ChannelCliChannel")
	return nil
}

// listLLMSubsFn returns a subscription listing function backed by UserContext.
func (a *Agent) listLLMSubsFn(uc *UserContext) func(ch, senderID string) []tools.SubscriptionInfo {
	if uc == nil || uc.SubSvc == nil {
		return nil
	}
	svc := uc.SubSvc
	return func(ch, senderID string) []tools.SubscriptionInfo {
		subs, _ := svc.List(senderID)
		result := make([]tools.SubscriptionInfo, 0, len(subs))
		for _, s := range subs {
			result = append(result, tools.SubscriptionInfo{
				ID:        s.ID,
				Name:      s.Name,
				Provider:  s.Provider,
				Model:     s.Model,
				IsDefault: s.IsDefault,
			})
		}
		return result
	}
}

// getActiveSubFieldFn returns a function that reads a single field from the
// active subscription, backed by UserContext.
func (a *Agent) getActiveSubFieldFn(uc *UserContext, channel, chatID string) func(key string) (string, error) {
	if uc == nil || uc.SubSvc == nil {
		return nil
	}
	svc := uc.SubSvc
	return func(key string) (string, error) {
		senderID := a.cliSenderID
		if senderID == "" {
			senderID = "cli_user"
		}
		if key == "llm_model" {
			_, model, _, _, _ := uc.ResolveLLM(chatID)
			if model != "" {
				return model, nil
			}
		}
		sub, err := svc.GetDefault(senderID)
		if err != nil {
			return "", fmt.Errorf("get default subscription: %w", err)
		}
		if sub == nil {
			return "", nil
		}
		return subFieldValue(sub, key), nil
	}
}

// updateActiveSubFn returns a function that updates a single field in the
// active subscription, backed by UserContext.
func (a *Agent) updateActiveSubFn(uc *UserContext, channel string) func(key, value string) (string, error) {
	if uc == nil || uc.SubSvc == nil {
		return nil
	}
	svc := uc.SubSvc
	return func(key, value string) (string, error) {
		senderID := a.cliSenderID
		if senderID == "" {
			senderID = "cli_user"
		}
		sub, err := svc.GetDefault(senderID)
		if err != nil {
			return "", fmt.Errorf("get default subscription: %w", err)
		}
		if sub == nil {
			return "", fmt.Errorf("no active subscription found")
		}
		oldVal := subFieldValue(sub, key)
		if err := setSubFieldValue(sub, key, value); err != nil {
			return "", err
		}
		if err := svc.Update(sub); err != nil {
			return "", fmt.Errorf("update subscription: %w", err)
		}
		uc.InvalidateLLM()
		return oldVal, nil
	}
}

// subFieldValue reads a single field from an LLMSubscription by config key.
func subFieldValue(sub *common.LLMSubscription, key string) string {
	switch key {
	case "llm_provider":
		return sub.Provider
	case "llm_api_key":
		return sub.APIKey
	case "llm_base_url":
		return sub.BaseURL
	case "llm_model":
		return sub.Model
	case "max_output_tokens":
		if sub.MaxOutputTokens > 0 {
			return strconv.Itoa(sub.MaxOutputTokens)
		}
		return "4096"
	case "api_type":
		return sub.APIType
	}
	return ""
}

// setSubFieldValue sets a single field on an LLMSubscription by config key.
func setSubFieldValue(sub *common.LLMSubscription, key, value string) error {
	switch key {
	case "llm_provider":
		sub.Provider = strings.TrimSpace(value)
	case "llm_api_key":
		sub.APIKey = strings.TrimSpace(value)
	case "llm_base_url":
		sub.BaseURL = strings.TrimSpace(value)
	case "llm_model":
		// Model is user-level — stored in sub.Model temporarily for the caller
		// to upsert to subscription_models. The DB column is preserved but
		// no longer read by any code path.
		sub.Model = strings.TrimSpace(value)
	case "max_output_tokens":
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			return fmt.Errorf("max_output_tokens must be an integer: %w", err)
		}
		if n < 1 || n > 131072 {
			return fmt.Errorf("max_output_tokens must be between 1 and 131072, got %d", n)
		}
		sub.MaxOutputTokens = n
	case "api_type":
		sub.APIType = strings.TrimSpace(value)
	default:
		return fmt.Errorf("unknown subscription key: %s", key)
	}
	return nil
}

// LLMFactory returns the Agent's LLMFactory (for external injection of callbacks).
func (a *Agent) LLMFactory() *LLMFactory {
	if a.userSys == nil {
		return nil
	}
	return a.userSys.llmFactory
}

// SetLLMFactory sets the LLM factory (used in tests).
func (a *Agent) SetLLMFactory(f *LLMFactory) {
	if a.userSys == nil {
		a.userSys = &userSystem{}
	}
	a.userSys.llmFactory = f
}

// BgTaskManager returns the Agent's BackgroundTaskManager.
func (a *Agent) BgTaskManager() *tools.BackgroundTaskManager { return a.bgTaskMgr.Load() }

// SetBgTaskManager replaces the background task manager (used in tests).
// Safe against the bgNotifyLoop goroutine (started in New) — atomic swap.
func (a *Agent) SetBgTaskManager(manager *tools.BackgroundTaskManager) { a.bgTaskMgr.Store(manager) }

// Commands returns the Agent's CommandRegistry (for external consumers like RPC handlers).
func (a *Agent) Commands() *CommandRegistry { return a.commands }

// SetCommandRegistry sets the command registry (used in tests).
func (a *Agent) SetCommandRegistry(r *CommandRegistry) { a.commands = r }

// SetMessageSender sets the Dispatcher reference for unified messaging.
func (a *Agent) SetMessageSender(ms bus.MessageSender) { a.messageSender = ms }

// RegistryManager returns the Agent's RegistryManager (for external injection of callbacks).
func (a *Agent) RegistryManager() *RegistryManager { return a.registryManager }

// SettingsService returns the Agent's SettingsService (for external injection of callbacks).
func (a *Agent) SettingsService() *SettingsService {
	if a.userSys == nil {
		return nil
	}
	return a.userSys.settingsSvc
}

// MultiSession returns the Agent's MultiTenantSession (for external injection of callbacks).
func (a *Agent) MultiSession() *session.MultiTenantSession { return a.multiSession }

// Skills returns the skill store for management operations (list/toggle/view).
func (a *Agent) Skills() *SkillStore { return a.skills }

// WorkDir returns the Agent's configured working directory. Used as a
// fallback for web sessions that have no persisted CWD.
func (a *Agent) WorkDir() string { return a.workDir }

// RewindCheckpoint restores files for an existing checkpointed session. It
// only uses stores that were already created by the normal CLI run path.
func (a *Agent) RewindCheckpoint(channel, chatID string, turnIdx int) (*protocol.RewindResult, error) {
	if turnIdx < 1 {
		return nil, nil
	}
	key := qualifyChatID(channel, chatID)
	raw, ok := a.checkpointStores.Load(key)
	if !ok {
		return nil, nil
	}
	store, ok := raw.(*tools.CheckpointStore)
	if !ok || store == nil {
		return nil, nil
	}
	result, err := store.Rewind(turnIdx)
	return &result, err
}

func (a *Agent) sessionOperationGate(channel, chatID string) *sessionOperationLease {
	key := qualifyChatID(channel, chatID)
	a.sessionOperationGatesMu.Lock()
	if a.sessionOperationGates == nil {
		a.sessionOperationGates = make(map[string]*sessionOperationGate)
	}
	gate := a.sessionOperationGates[key]
	if gate == nil {
		gate = newSessionOperationGate()
		a.sessionOperationGates[key] = gate
	}
	gate.refs++
	a.sessionOperationGatesMu.Unlock()
	return &sessionOperationLease{owner: a, key: key, gate: gate}
}

func (a *Agent) releaseSessionOperationGate(key string, gate *sessionOperationGate) {
	a.sessionOperationGatesMu.Lock()
	defer a.sessionOperationGatesMu.Unlock()
	if a.sessionOperationGates[key] != gate || gate.refs <= 0 {
		return
	}
	gate.refs--
	if gate.refs == 0 {
		delete(a.sessionOperationGates, key)
	}
}

// RewindHistory commits the DB truncate first, then best-effort restores files.
// A checkpoint error is returned in-band because history has already rewound.
func (a *Agent) RewindHistory(channel, chatID string, historyID int64) (protocol.HistoryRewindResult, error) {
	if a.multiSession == nil {
		return protocol.HistoryRewindResult{}, fmt.Errorf("multi-session not available")
	}
	gate := a.sessionOperationGate(channel, chatID)
	if !gate.tryLock() {
		return protocol.HistoryRewindResult{}, fmt.Errorf("cannot rewind while session is processing")
	}
	defer gate.unlock()
	// Interactive paths that have not yet joined the common gate still publish
	// active cancel state. Fail closed while they are running.
	if a.IsProcessingByChannel(channel, chatID) {
		return protocol.HistoryRewindResult{}, fmt.Errorf("cannot rewind while session is processing")
	}
	target, turnIdx, err := a.multiSession.RewindHistory(channel, chatID, historyID)
	if err != nil {
		return protocol.HistoryRewindResult{}, err
	}
	// The truncate is committed and the operation gate is still held, so no Run
	// can repopulate these snapshots until the reset event has been published.
	progressKey := qualifyChatID(channel, chatID)
	a.lastProgressSnapshot.Delete(progressKey)
	a.iterationHistories.Delete(progressKey)
	a.activeTurnCompactions.Delete(progressKey)
	a.clearStreamState(progressKey)
	a.resolvePendingAskUser(channel, chatID, "rewound")
	a.expireSessionPendingAsks(channel, chatID)
	if channel == "agent" {
		a.syncInteractiveSessionAfterRewind(chatID)
	} else {
		a.interruptChildrenOfParent(progressKey)
	}
	result := protocol.HistoryRewindResult{
		TargetHistoryID: target.ID,
		Draft:           target.Content,
		HistoryRewound:  true,
		FilesRewound:    true,
	}
	checkpoint, checkpointErr := a.RewindCheckpoint(channel, chatID, turnIdx)
	result.Checkpoint = checkpoint
	result.FilesRewound, result.CheckpointError = checkpointOutcome(checkpoint, checkpointErr)
	a.emitSessionState(protocol.SessionEvent{
		Channel: channel, ChatID: chatID, Action: "history_rewound", TargetHistoryID: target.ID,
	})
	return result, nil
}

// SwitchRewindBranch switches a session onto another preserved branch within its lineage tree.
func (a *Agent) SwitchRewindBranch(channel, chatID string, targetTenantID int64) error {
	if a.multiSession == nil {
		return fmt.Errorf("multi-session not available")
	}
	gate := a.sessionOperationGate(channel, chatID)
	if !gate.tryLock() {
		return fmt.Errorf("cannot switch branch while session is processing")
	}
	defer gate.unlock()
	if a.IsProcessingByChannel(channel, chatID) {
		return fmt.Errorf("cannot switch branch while session is processing")
	}
	if err := a.multiSession.SwitchRewindBranch(channel, chatID, targetTenantID); err != nil {
		return err
	}
	progressKey := qualifyChatID(channel, chatID)
	a.lastProgressSnapshot.Delete(progressKey)
	a.iterationHistories.Delete(progressKey)
	a.activeTurnCompactions.Delete(progressKey)
	a.clearStreamState(progressKey)
	a.resolvePendingAskUser(channel, chatID, "branch_switched")
	a.expireSessionPendingAsks(channel, chatID)
	if channel == "agent" {
		a.syncInteractiveSessionAfterRewind(chatID)
	} else {
		a.interruptChildrenOfParent(progressKey)
	}
	a.emitSessionState(protocol.SessionEvent{
		Channel: channel, ChatID: chatID, Action: "history_rewound",
	})
	return nil
}

// expireSessionPendingAsks expires any pending v6 AskCards belonging to
// (channel, chatID) when the session is rewound or switched to another branch.
func (a *Agent) expireSessionPendingAsks(channel, chatID string) {
	if a == nil || a.multiSession == nil || a.multiSession.Store() == nil {
		return
	}
	if prov, ok := a.multiSession.Store().(interface {
		Interactions() common.InteractionStore
	}); ok {
		if svc := prov.Interactions(); svc != nil {
			_, _ = svc.ExpirePendingAsks(channel, chatID)
		}
	}
}

// DeleteRewindArchive removes or tombstones an archived rewind timeline owned by (channel, chatID).
func (a *Agent) DeleteRewindArchive(channel, chatID string, archiveTenantID int64) error {
	if a.multiSession == nil {
		return fmt.Errorf("multi-session not available")
	}
	return a.multiSession.DeleteRewindArchive(channel, chatID, archiveTenantID)
}

// RenameLineageBranch sets a custom label on any node in (channel, chatID)'s lineage family.
func (a *Agent) RenameLineageBranch(channel, chatID, senderID string, targetTenantID int64, label string) error {
	if a.multiSession == nil {
		return fmt.Errorf("multi-session not available")
	}
	return a.multiSession.RenameLineageBranch(channel, chatID, senderID, targetTenantID, label)
}

func checkpointOutcome(checkpoint *protocol.RewindResult, err error) (bool, string) {
	if err != nil {
		return false, err.Error()
	}
	if checkpoint != nil && len(checkpoint.Errors) > 0 {
		return false, fmt.Sprintf("checkpoint reported %d file errors", len(checkpoint.Errors))
	}
	return true, ""
}

// SetUserModel sets the user's default model via an explicit (subID, model) pair.
// Used by the settings card callback (feishu/web) and the set_user_model RPC.
// Model-subscription integration: subID is required — a bare model name is
// rejected (the caller must resolve the owning subscription first). Persists
// the choice to user_default_model.
func (a *Agent) SetUserModel(senderID, subID, model string) error {
	if model == "" {
		return fmt.Errorf("model is required")
	}
	if subID == "" {
		return fmt.Errorf("subID is required (model-subscription pair); bare model %q is not allowed — resolve the owning subscription first", model)
	}
	// Persist the default model under the single operator identity
	// (multi-user removed — one global default, shared by every channel).
	if err := a.userSys.llmFactory.SetUserDefaultModel(senderID, subID, model); err != nil {
		return fmt.Errorf("save default model: %w", err)
	}
	a.userSys.llmFactory.Invalidate(senderID)
	return nil
}

// SetChannelFinder sets the channel finder callback (for external injection).
// Also propagates to SettingsService so it can resolve channels by name.
func (a *Agent) SetChannelFinder(fn func(name string) (channel.Channel, bool)) {
	a.channelFinder = fn
	if a.userSys != nil && a.userSys.settingsSvc != nil {
		a.userSys.settingsSvc.SetChannelFinder(fn)
	}
}

// SetChannelRange sets the channel range callback for broadcasting to all
// registered channels (including plugin channels). Injected from main.go
// via Dispatcher.RangeChannels.
func (a *Agent) SetChannelRange(fn func(func(string, channel.Channel) bool)) {
	a.channelRange = fn
}

// emitSessionState pushes a session state event to registered channels.
func (a *Agent) emitSessionState(ev protocol.SessionEvent) {
	sharedServerHub := false
	if a.channelFinder != nil {
		if cliChannel, ok := a.channelFinder("cli"); ok {
			_, sharedServerHub = cliChannel.(*web.RemoteCLIChannel)
		}
	}

	publish := func(name string, ch channel.Channel) {
		if sharedServerHub &&
			((ev.Channel == "cli" && name == "web") ||
				(ev.Channel == "web" && name == "cli")) {
			return
		}
		if sender, ok := ch.(channel.SessionStateSender); ok {
			sender.SendSessionState(ev)
		}
	}

	if a.channelRange != nil {
		a.channelRange(func(name string, ch channel.Channel) bool {
			publish(name, ch)
			return true
		})
		return
	}
	if a.channelFinder == nil {
		return
	}
	for _, name := range []string{"cli", "web"} {
		if ch, ok := a.channelFinder(name); ok {
			publish(name, ch)
		}
	}
}

// renameSession renames a chat session in DB and pushes the state change.
// renameSession renames a chat session and pushes the state change.
// 后端无关：一律经 TenantStore（SQLite 的 user_chats / PG 的同一张表），
// 不再依赖主库 *common.DB —— PG 后端同样可用。
func (a *Agent) renameSession(chatID, newName string) (oldName string, err error) {
	if a.multiSession == nil || a.multiSession.Store() == nil {
		return "", fmt.Errorf("renameSession: no storage backend")
	}
	tenantStore := a.multiSession.Store().Tenant()

	// Look up channel & sender (works for both CLI and web chats)
	ch := "cli"
	senderID := a.cliSenderID
	if ownerChannel, ownerSender, err := tenantStore.GetChatOwner(chatID); err == nil && ownerSender != "" {
		if ownerChannel != "" {
			ch = ownerChannel
		}
		senderID = ownerSender
	}
	if label, err := tenantStore.GetChatLabel(ch, chatID); err == nil {
		oldName = label
	}
	if oldName == "" {
		_, oldName = cli.ParseChatID(chatID)
	}

	// Deduplicate against this sender's existing labels.
	finalName := channel.DeduplicateSessionName(newName, chatID, func() []channel.NameEntry {
		chats, _, err := tenantStore.ListUserChats(ch, senderID, "", 0, 500)
		if err != nil {
			return nil
		}
		var entries []channel.NameEntry
		for _, c := range chats {
			if c.Label != "" {
				entries = append(entries, channel.NameEntry{Name: c.Label, ChatID: c.ChatID})
			}
		}
		return entries
	})

	// Persist the label.
	if err := tenantStore.RenameChat(ch, senderID, chatID, finalName); err != nil {
		return "", fmt.Errorf("rename chat in DB: %w", err)
	}

	// Push state change
	a.emitSessionState(protocol.SessionEvent{
		Channel:  ch,
		ChatID:   chatID,
		Action:   "renamed",
		Label:    finalName,
		SenderID: senderID,
	})

	return oldName, nil
}

// IsProcessing returns true if there is an active Run for the given sender.
func (a *Agent) IsProcessing(senderID string) bool {
	found := false
	a.chatCancelCh.Range(func(key, _ any) bool {
		if k, ok := key.(string); ok && strings.HasSuffix(k, ":"+senderID) {
			found = true
			return false
		}
		return true
	})
	return found
}

// ActiveSessionKeys returns all active "channel:chatID" keys from
// chatCancelCh. Used by graceful shutdown to collect sessions whose
// agent loops should be resumed on next startup.
func (a *Agent) ActiveSessionKeys() []string {
	var keys []string
	a.chatCancelCh.Range(func(key, _ any) bool {
		if k, ok := key.(string); ok {
			keys = append(keys, k)
		}
		return true
	})
	return keys
}

// BeginShutdown marks the Agent as entering graceful shutdown BEFORE the root
// context is cancelled. Both main-session cancellation (handleCancelledRun) and
// interactive subagent goroutines consult IsShuttingDown() so they preserve
// in-flight state for restart auto-resume instead of destroying subagents or
// recording a misleading "user cancelled with Ctrl+C" marker.
func (a *Agent) BeginShutdown() {
	if a == nil {
		return
	}
	a.shuttingDown.Store(true)
}

// IsShuttingDown reports whether graceful shutdown has started.
func (a *Agent) IsShuttingDown() bool {
	if a == nil {
		return false
	}
	return a.shuttingDown.Load()
}

// GetPendingAskUser returns the pending AskUser prompt for a chat, or nil.
// Used by the web channel to resend ask_user on WS reconnect so refreshing
// the page doesn't lose the prompt. The in-memory copy is validated against
// the persisted ask_question/ask_answer records (the single authority) — see
// loadPendingAskUserEntry.
func (a *Agent) GetPendingAskUser(ch, chatID string) *protocol.ProgressEvent {
	var result *protocol.ProgressEvent
	a.WithPendingAskUser(ch, chatID, func(pending *protocol.ProgressEvent) bool {
		result = pending
		return true
	})
	return result
}

// WithPendingAskUser invokes fn with a snapshot while preventing the pending
// prompt from being cleared. Callers can use this to make publication or
// delivery admission linearizable with an AskUser answer. fn must stay bounded,
// must not perform network I/O, and must not mutate pending AskUser state.
func (a *Agent) WithPendingAskUser(ch, chatID string, fn func(*protocol.ProgressEvent) bool) bool {
	if fn == nil {
		return false
	}
	for {
		key, entry := a.loadPendingAskUserEntry(ch, chatID)
		if entry == nil {
			return false
		}

		entry.mu.RLock()
		current, ok := a.waitingUserSessions.Load(key)
		if !ok || current != entry || entry.pending == nil {
			entry.mu.RUnlock()
			continue
		}
		snapshot := clonePendingAskUser(entry.pending)
		result := func() bool {
			defer entry.mu.RUnlock()
			return fn(snapshot)
		}()
		return result
	}
}

func (a *Agent) loadPendingAskUserEntry(ch, chatID string) (string, *pendingAskUserEntry) {
	if ch == "" || chatID == "" {
		return "", nil
	}
	key := qualifyChatID(ch, chatID)
	if value, ok := a.waitingUserSessions.Load(key); ok {
		entry := value.(*pendingAskUserEntry)
		// Never trust the in-memory copy blindly: the persisted control
		// records are the single authority.
		if !a.pendingAskUserEntryIsAuthoritative(ch, chatID, key, entry) {
			return key, nil
		}
		return key, entry
	}
	// Memory miss: probe the persisted control records first (O(1) via the
	// partial index idx_sm_tenant_record) — a replay is only worth doing when
	// the DB says a question is genuinely pending. HasPendingAskUserFast runs
	// this path per session-tree row, so the probe keeps that cheap.
	id, recordType, available := a.latestAskControlRecordForSession(ch, chatID)
	if available && recordType != common.HistoryRecordAskQuestion {
		return key, nil
	}
	if a.multiSession == nil {
		return key, nil
	}
	// Resolve again before replay: deletion may have happened after the probe.
	// Never use GetOrCreateSession on this read-only recovery path.
	// 后端无关：tenant 解析走 TenantStore、replay 走 SessionStore —— 因此 PG
	// 后端也能恢复待答问题（此前这里依赖主库 *common.DB，PG 上直接跳过）。
	tenantStore := a.multiSession.Store().Tenant()
	tenantID, err := tenantStore.GetTenantIDByChannelChatID(ch, chatID)
	if err != nil || tenantID == 0 {
		return key, nil
	}
	if svc, err := a.multiSession.SessionServiceFor(tenantID); err == nil {
		if replay, err := svc.Replay(tenantID); err == nil && replay.PendingAskUser != nil {
			event := &protocol.ProgressEvent{}
			metadata := replay.PendingAskUser.Metadata
			event.RequestID = metadata["request_id"]
			if raw := metadata["ask_questions"]; raw != "" {
				_ = json.Unmarshal([]byte(raw), &event.Questions)
			}
			entry := &pendingAskUserEntry{pending: event}
			authID := replay.PendingAskUser.HistoryID
			if available && id > 0 {
				authID = id
			}
			entry.authRecordID.Store(authID)
			actual, _ := a.waitingUserSessions.LoadOrStore(key, entry)
			return key, actual.(*pendingAskUserEntry)
		}
	}
	return key, nil
}

func (a *Agent) setPendingAskUser(ch, chatID string, pending *protocol.ProgressEvent) {
	if ch == "" || chatID == "" {
		return
	}
	if pending == nil {
		a.clearPendingAskUser(ch, chatID)
		return
	}
	key := qualifyChatID(ch, chatID)
	for {
		fresh := &pendingAskUserEntry{pending: clonePendingAskUser(pending), createdAt: time.Now()}
		value, loaded := a.waitingUserSessions.LoadOrStore(key, fresh)
		if !loaded {
			return
		}
		entry := value.(*pendingAskUserEntry)
		entry.mu.Lock()
		current, ok := a.waitingUserSessions.Load(key)
		if !ok || current != entry {
			entry.mu.Unlock()
			continue
		}
		entry.pending = clonePendingAskUser(pending)
		entry.createdAt = time.Now()
		entry.mu.Unlock()
		return
	}
}

// ClearPendingAskUser removes the pending AskUser prompt for a chat.
// Called when the user answers or cancels.
func (a *Agent) ClearPendingAskUser(ch, chatID string) {
	a.clearPendingAskUser(ch, chatID)
}

func (a *Agent) clearPendingAskUser(ch, chatID string) bool {
	if ch == "" || chatID == "" {
		return false
	}
	return a.clearPendingAskUserKey(qualifyChatID(ch, chatID))
}

func (a *Agent) clearPendingAskUserKey(key string) bool {
	for {
		value, ok := a.waitingUserSessions.Load(key)
		if !ok {
			return false
		}
		entry := value.(*pendingAskUserEntry)
		entry.mu.Lock()
		current, ok := a.waitingUserSessions.Load(key)
		if !ok || current != entry {
			entry.mu.Unlock()
			continue
		}
		cleared := entry.pending != nil
		entry.pending = nil
		a.waitingUserSessions.CompareAndDelete(key, entry)
		entry.mu.Unlock()
		return cleared
	}
}

// latestAskControlRecordForSession returns the newest persisted AskUser
// control record (ask_question / ask_answer) for the session's tenant.
// available=false when there is no DB/session or the probe fails — callers
// then fall back to trusting the in-memory copy (best effort).
func (a *Agent) latestAskControlRecordForSession(ch, chatID string) (int64, common.HistoryRecordType, bool) {
	if a.multiSession == nil {
		return 0, "", false
	}
	// 后端无关：tenant 解析走 TenantStore，控制记录查询走 SessionStore —— PG 后端
	// 同样可用（此前这里依赖主库 *common.DB，PG 上直接返回 available=false）。
	// Session-tree probes must not recreate a tenant from a stale deleted row.
	tenantID, err := a.multiSession.Store().Tenant().GetTenantIDByChannelChatID(ch, chatID)
	if err != nil {
		return 0, "", false
	}
	if tenantID == 0 {
		return 0, "", true
	}
	svc, err := a.multiSession.SessionServiceFor(tenantID)
	if err != nil {
		return 0, "", false
	}
	id, recordType, err := svc.LatestAskControlRecord(tenantID)
	if err != nil {
		log.WithFields(log.Fields{"channel": ch, "chat_id": chatID}).WithError(err).
			Warn("latestAskControlRecord: query failed, trusting in-memory AskUser state")
		return 0, "", false
	}
	return id, recordType, true
}

// pendingAskUserEntryIsAuthoritative validates an in-memory pending entry
// against the persisted control records (the single authority). Only a
// POSITIVE contradiction drops the entry: the latest record being ask_answer
// means the DB has resolved the prompt; a non-zero cached id that no longer
// matches the latest ask_question means the memory copy is for an older
// question. On a contradiction the exact entry is removed with
// CompareAndDelete semantics (a concurrently replaced entry is left alone).
// No control records / probe unavailable => trust the memory copy.
func (a *Agent) pendingAskUserEntryIsAuthoritative(ch, chatID, key string, entry *pendingAskUserEntry) bool {
	id, recordType, available := a.latestAskControlRecordForSession(ch, chatID)
	if !available {
		return true
	}
	if recordType == common.HistoryRecordAskAnswer {
		a.dropPendingAskUserEntry(key, entry)
		log.WithFields(log.Fields{"channel": ch, "chat_id": chatID, "answer_record_id": id}).
			Info("Dropped stale in-memory pending AskUser: persisted ask_answer is newer")
		return false
	}
	if recordType != common.HistoryRecordAskQuestion {
		// No ask control record at all — no contradiction, trust memory.
		return true
	}
	cached := entry.authRecordID.Load()
	if cached != 0 && cached != id {
		a.dropPendingAskUserEntry(key, entry)
		log.WithFields(log.Fields{
			"channel": ch, "chat_id": chatID,
			"cached_record_id": cached, "authoritative_record_id": id,
		}).Info("Dropped stale in-memory pending AskUser: authoritative question id mismatch")
		return false
	}
	if cached == 0 {
		entry.authRecordID.CompareAndSwap(0, id)
	}
	return true
}

// dropPendingAskUserEntry removes exactly the given entry from the pending
// registry (CompareAndDelete semantics, cf. clearPendingAskUserKey). A
// concurrently replaced entry is left untouched. Returns true when the entry
// still held a pending prompt.
func (a *Agent) dropPendingAskUserEntry(key string, entry *pendingAskUserEntry) bool {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	current, ok := a.waitingUserSessions.Load(key)
	if !ok || current != entry {
		return false
	}
	cleared := entry.pending != nil
	entry.pending = nil
	a.waitingUserSessions.CompareAndDelete(key, entry)
	return cleared
}

// resolvePendingAskUser is the single funnel for "a pending AskUser prompt
// stopped being pending". It (1) removes the in-memory pending entry and
// (2) broadcasts protocol.AskUserResolvedEvent to EVERY registered channel
// implementing channel.AskUserResolvedSender, so client-side prompt copies
// (web store, CLI pending files, Feishu cards) collapse immediately. The
// persisted ask_question/ask_answer records stay the single authority; the
// event is only the invalidation hint (delivery is repeat-safe).
// Returns true when an in-memory entry was actually cleared.
// reason: "answered" | "cancelled" | "rewound" | "cleared".
func (a *Agent) resolvePendingAskUser(ch, chatID, reason string) bool {
	requestID := ""
	if ch != "" && chatID != "" {
		if value, ok := a.waitingUserSessions.Load(qualifyChatID(ch, chatID)); ok {
			entry := value.(*pendingAskUserEntry)
			entry.mu.RLock()
			if entry.pending != nil {
				requestID = entry.pending.RequestID
			}
			entry.mu.RUnlock()
		}
	}
	cleared := a.clearPendingAskUser(ch, chatID)
	a.broadcastAskUserResolved(ch, chatID, requestID, reason)
	return cleared
}

// broadcastAskUserResolved fans the invalidation event out to every channel
// that implements channel.AskUserResolvedSender — interface existence check,
// never a hardcoded channel name.
func (a *Agent) broadcastAskUserResolved(ch, chatID, requestID, reason string) {
	if a.channelRange == nil {
		return
	}
	// TTL 收回对外仍是 Reason="cancelled"（保持既有客户端语义不变），
	// 但额外带上 CancelReason="ttl_expired" —— 用户/日志能分清"我取消的"与
	// "超时被关掉的"（D-03 契约，别再靠文案区分）。
	reasonOut, cancelReason := reason, ""
	if reason == "ttl_expired" {
		reasonOut, cancelReason = "cancelled", "ttl_expired"
	}
	ev := protocol.AskUserResolvedEvent{Channel: ch, ChatID: chatID, RequestID: requestID, Reason: reasonOut, CancelReason: cancelReason}
	a.channelRange(func(_ string, c channel.Channel) bool {
		if sender, ok := c.(channel.AskUserResolvedSender); ok {
			sender.SendAskUserResolved(ev)
		}
		return true
	})
}

// pendingAskUserTTL 是待答提问的自动收回时限（D-03）。
//
// 语义：提问是工单，只有三个出口能收敛它 —— 显式回答、显式取消（/cancel、/stop）、
// 超时。用户插一句话（新 turn 开始）**不是**出口：旧实现让插话直接 auto-cancel
// 提问并写一条 [cancelled]，提问从收件箱消失，用户再也答不上（D-03 缺陷本体）。
//
// 时限存在的理由：pending 期间 handleBgNotifySignal 会拦住通知排空（提问期间
// 不应被后台通知打断），所以必须给"没人答"的提问一个上界，否则通知永久滞留。
//
// 默认 30 分钟；测试/演练可用 XBOT_PENDING_ASK_TTL 注入更短的时限（如 5s），
// 生产不设该变量即走默认。改动只影响"多久算陈旧"，不影响"插话不作废"这条语义。
const defaultPendingAskUserTTL = 30 * time.Minute

var pendingAskUserTTL = pendingAskUserTTLFromEnv()

// askUserClock 是 AskUser TTL 判定唯一允许使用的时钟（D-03 边界判据的注入点）。
//
// 生产路径永远走 time.Now（init 里装好，没有任何代码会改它）；只有测试用
// setAskUserNowForTest 临时替换，用来在没有 sleep、没有真实时钟的情况下断言
// TTL 的纳秒级边界（TTL-1ns / TTL / TTL+1ns）。
//
// 为什么是 atomic.Pointer 而不是裸 `var askUserNow = time.Now`：
// chatProcessLoop 与 handleBgNotifySignal 跑在不同的 goroutine 里，都会读这个
// 时钟；裸变量在测试里替换就是数据竞争（-race 会直接报）。存函数指针后，
// 读侧只有一次原子 Load，热路径开销可忽略。
var askUserClock atomic.Pointer[func() time.Time]

func init() {
	now := time.Now
	askUserClock.Store(&now)
}

// askUserNow 返回当前时间。所有 TTL 判断都必须走它，不许直接 time.Now/time.Since，
// 否则注入时钟的边界判据会漏掉那条路径（两条路径必须是同一语义）。
func askUserNow() time.Time {
	return (*askUserClock.Load())()
}

// setAskUserNowForTest 替换时钟并返回还原函数。仅供测试使用。
func setAskUserNowForTest(f func() time.Time) (restore func()) {
	old := askUserClock.Load()
	askUserClock.Store(&f)
	return func() { askUserClock.Store(old) }
}

func pendingAskUserTTLFromEnv() time.Duration {
	raw := strings.TrimSpace(os.Getenv("XBOT_PENDING_ASK_TTL"))
	if raw == "" {
		return defaultPendingAskUserTTL
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.WithField("raw", raw).Warn("Invalid XBOT_PENDING_ASK_TTL, falling back to 30m")
		return defaultPendingAskUserTTL
	}
	return d
}

// autoResolveStalePendingAskUser 收回**陈旧**的待答提问（D-03 后语义收窄）。
//
// 旧语义：只要下一个 turn 开始、且 session 上还有 pending，就当"用户已经走开了"，
// 立刻写 ask_answer "[cancelled]" 并 resolvePendingAskUser("cancelled")。用户插一句话
// 就会把刚问出来的问题静默作废（D-03）。
//
// 新语义：pending 只在这三种情况下收敛 —— 显式回答、显式取消、超过
// pendingAskUserTTL 未答。本函数只负责第三种：新鲜提问一律保留原样返回，
// 什么都不写、什么都不广播。
//
// DB pairing 仍然写 FIRST（ask_answer "[cancelled]"），否则 Replay 会在重连时把
// 已作废的提问复活。
func (a *Agent) autoResolveStalePendingAskUser(ch, chatID string) {
	if !a.HasPendingAskUserFast(ch, chatID) {
		return
	}
	key := qualifyChatID(ch, chatID)
	value, ok := a.waitingUserSessions.Load(key)
	if !ok {
		return
	}
	entry := value.(*pendingAskUserEntry)
	entry.mu.RLock()
	createdAt := entry.createdAt
	entry.mu.RUnlock()
	age := askUserNow().Sub(createdAt)
	// 零值（老版本写入/测试直接构造）视为新鲜：宁可留着让用户答，也不静默丢弃。
	// 边界语义：age < pendingAskUserTTL 保留，age == pendingAskUserTTL 即收回
	// （严格小于；改成 <= 会让 TTL 变成「多留 1ns」，且与 hasBlockingPendingAskUser
	// 的语义分叉 —— 两条路径必须同一语义，见 TestAskUserTTLBoundaryInjectedClock）。
	if createdAt.IsZero() || age < pendingAskUserTTL {
		log.WithFields(log.Fields{
			"channel": ch, "chat_id": chatID,
			"age": age.String(), "ttl": pendingAskUserTTL.String(),
		}).Info("Keeping fresh pending AskUser across a new turn (D-03)")
		return
	}
	log.WithFields(log.Fields{
		"channel": ch, "chat_id": chatID, "age": age.String(),
	}).Info("Auto-cancelling stale pending AskUser (TTL expired)")
	if a.multiSession != nil {
		if sess, err := a.multiSession.GetOrCreateSession(ch, chatID); err == nil {
			// 用户可见的记录（不只写个 [cancelled] 记号）：超时收回必须在历史里
			// 留下「为什么关掉」的一句话，否则提问就是悄悄没了。
			if _, err := sess.AppendAskAnswer("[cancelled] 该提问因超时未回答已关闭（ttl_expired）"); err != nil {
				log.WithFields(log.Fields{"channel": ch, "chat_id": chatID}).WithError(err).
					Warn("Failed to append ask_answer pairing for auto-cancelled AskUser")
			}
			// 结构化提问也要一起收尾（D-03 known-behavior）：
			// 内存 pending 只覆盖 AskUser 工具那条链路；/api/message kind=ask_user
			// 在收件箱里是一行 session_messages 记录。只清内存不置 cancelled，
			// 用户就会在收件箱里看到一条「还挂着、但永远答不上」的提问——那正是
			// 「静默蒸发」的另一种形态。这里把该会话所有仍未答/未取消的
			// ask_user 行按 correlation_id 逐条取消（幂等，已取消的跳过）。
			cancelOpenStructuredAsks(sess, chatID)
		}
	}
	a.resolvePendingAskUser(ch, chatID, "ttl_expired")
}

func clonePendingAskUser(pending *protocol.ProgressEvent) *protocol.ProgressEvent {
	if pending == nil {
		return nil
	}
	result := *pending
	result.Questions = append([]protocol.AskUserQuestion(nil), pending.Questions...)
	for i := range result.Questions {
		result.Questions[i].Options = append([]string(nil), pending.Questions[i].Options...)
	}
	return &result
}

// progressSeqFor returns the **per-session** structured-progress seq counter.
//
// ⛔ 2026-10-17（resume 丢事件的真根因）：此前 buildMainRunConfig 每个 Run 新建
// `var progressSeq atomic.Uint64` ⇒ resume/新 run 从 1 重计，而客户端重放水位
// （lastSeq）是 per-turn 的 ⇒ 新 run 的 seq ≤ 旧水位，被误判"重放"丢弃
// （用户症状：迭代不再更新 / 内容回退）。
// 现在按 `channel:chatID` 持久化，首次以 UnixMilli 播种（跨进程重启也单调；
// 1.7e12 远小于 JS 安全整数 9e15），此后只增不减。
// 注意：这与 SSE 帧自己的 `eventStream.nextSeq()`（重放缓存的游标）是**两套**
// 计数器 —— 改这里不会影响 SSE Last-Event-ID 的连续性。
func (a *Agent) progressSeqFor(sessionKey string) *atomic.Uint64 {
	if sessionKey == "" {
		sessionKey = "default"
	}
	if v, ok := a.progressSeq.Load(sessionKey); ok {
		return v.(*atomic.Uint64)
	}
	fresh := &atomic.Uint64{}
	fresh.Store(uint64(time.Now().UnixMilli()))
	actual, _ := a.progressSeq.LoadOrStore(sessionKey, fresh)
	return actual.(*atomic.Uint64)
}

// bumpRunGen 标记该会话开始新一轮，返回本轮代号（单调递增）。
func (a *Agent) bumpRunGen(chatKey string) uint64 {
	a.runGenMu.Lock()
	defer a.runGenMu.Unlock()
	if a.runGen == nil {
		a.runGen = make(map[string]uint64)
	}
	a.runGen[chatKey]++
	return a.runGen[chatKey]
}

// isCurrentRunGen 该代号是否仍是该会话的当前轮（false ⇒ 这是一次**迟到**的旧轮收尾）。
func (a *Agent) isCurrentRunGen(chatKey string, gen uint64) bool {
	a.runGenMu.Lock()
	defer a.runGenMu.Unlock()
	if a.runGen == nil {
		return false
	}
	return a.runGen[chatKey] == gen
}

// emitSessionIdleIfCurrent **唯一合法的 session(idle) 出口**：只有"仍是当前轮"才发。
//
// ⛔ 为什么必须在服务端修（而不是客户端打补丁 —— 用户 2026-10-17：「严禁做 hack，
//
//	后端乱发 session_idle 就必须修后端」）：会话的 busy/idle 是**服务端权威信号**，
//	它一旦说谎，所有客户端只能猜（卡 busy / 界面冻结 / 历史闪烁）。
func (a *Agent) emitSessionIdleIfCurrent(chatKey, channel, chatID, senderID string, gen uint64) {
	if !a.isCurrentRunGen(chatKey, gen) {
		log.WithFields(log.Fields{"chat": chatKey, "gen": gen, "reason": "stale-run-teardown"}).
			Debug("Suppressed stale session(idle) — a newer run owns this chat")
		return
	}
	a.emitSessionState(protocol.SessionEvent{
		Channel: channel, ChatID: chatID, Action: "idle", SenderID: senderID,
	})
}

// cleanupStaleCancelState —— chatProcessLoop 的「最后防线」兜底（2026-10-01 cancel 无效事故）。
//
// 事故形态（chat_D3D036023DB7 复盘）：turn 3 在 10:40:47 的 LLM 请求发出后 Run 无声消失
// （goroutine dump 无其栈、无 panic 日志、无错误日志），keepRunning 的收尾 defer
// （finishActiveCancelState）未执行 ⇒ chatCancelCh 注册残留 ⇒ IsProcessingByChannel 永真
// ⇒ busy 卡死 + 新消息永 queue；/cancel 信号发进无人拥有的 channel：cancelListener 消费
// 一次信号后按 reqCtx.Done() 设计退出，后续信号 buffer full —— 用户四连 cancel 全部无效。
//
// 挂在 chatProcessLoop 函数体顶层 defer：任何退出路径（正常 return / panic 栈展开 —— panic
// 会被外层 clipanic.Go("agent.chatWorker.processLoop") 的 Recover 捕获，但栈展开**先**跑本
// defer / msgCh close）都执行。正常轮次 finishActiveCancelState 已删注册 ⇒ 这里检测不到
// 残留 ⇒ 零副作用；检测到残留 = 异常泄漏 ⇒ 自愈：删注册（busy 判定恢复 false）+ close 通知
// 残留 listener（case <-cancelCh 命中零值 → reqCancel 幂等 → 其 reqCtx.Done 分支随后退出）
// + pendingCancel 清理 + busy 复位 + emit idle（前端解除 busy）。
func (a *Agent) cleanupStaleCancelState(chatKey string, ss *bgSessionState, lastSenderID string) {
	a.cancelStateMu.Lock()
	chVal, stillRegistered := a.chatCancelCh.LoadAndDelete(chatKey)
	a.pendingCancel.Delete(chatKey)
	if !stillRegistered {
		a.cancelStateMu.Unlock()
		return // 正常路径：keepRunning 收尾已清 —— 零副作用
	}
	// Run 无声消失也要释放 run-done 等待方，否则 /api/cancel 只能等满超时。
	a.closeRunDone(chatKey)
	a.cancelStateMu.Unlock()
	log.WithField("cancel_key", chatKey).Warn(
		"Stale cancel state after chatProcessLoop exit — self-healing (Run vanished without teardown)")
	if ch, ok := chVal.(chan struct{}); ok {
		close(ch)
	}
	if ss != nil {
		a.markSessionIdleAndDrainQueue(ss, chatKey, true)
	}
	if i := strings.Index(chatKey, ":"); i > 0 {
		a.emitSessionIdleIfNoActiveRun(chatKey, chatKey[:i], chatKey[i+1:], lastSenderID)
	}
}

// emitSessionIdleIfNoActiveRun 是 idle 的受控出口：有活跃 cancel/Run 时不得发 idle。
// P2 2026-10-18：interceptCancel / cleanupStaleCancelState 里的两处无条件 idle 会在
// 「pending prompt 存在但该会话已有新一轮」时冻结新轮。
func (a *Agent) emitSessionIdleIfNoActiveRun(chatKey, channel, chatID, senderID string) {
	if _, active := a.chatCancelCh.Load(chatKey); active {
		log.WithField("chat", chatKey).Debug("Suppressed session(idle): active run owns this chat")
		return
	}
	a.emitSessionState(protocol.SessionEvent{
		Channel: channel, ChatID: chatID, Action: "idle", SenderID: senderID,
	})
}

// dispatchWaitingUser 把 WaitingUser 出站消息投递到 bus，返回是否真的送达。
//
// ⛔ 传入的 ctx 必须是**会话/进程级**上下文（只在 shutdown 时取消）——**绝不能**用
// per-request 的 reqCtx：请求体跑完后 teardown 里的 finishActiveCancelState 会
// **无条件** reqCancel()（释放资源），而本派发发生在 teardown **之后** ⇒ reqCtx
// 必然已 Done ⇒ select 的「发送到 bus」与「ctx.Done」两个分支同时就绪 ⇒ Go 随机
// 选一个 ⇒ **AskUser 面板随机不弹**（用户 2026-09-17 报告「前端完全不弹窗」；日志
// 实证 "Context cancelled, dropping WaitingUser response"，且该次连 ask_question
// 都没落库 ⇒ 刷新也恢复不了，用户只看到一个 ✓ 的工具 pill 且 turn 直接结束）。
//
// WaitingUser 是**状态变更**（agent 正在提问），不是可丢弃的瞬时消息 —— 只有真正的
// shutdown（或 bus 满 10s）才允许放弃。
func (a *Agent) dispatchWaitingUser(ctx context.Context, busMsg bus.OutboundMessage) bool {
	// ⛔ 先做非阻塞的 shutdown 检查：ctx 已取消时绝不能再往 bus 发。若把这个判断
	// 放进下面的 select，与「发送到 bus」同时就绪时 Go 会随机选 —— 和被修的 bug
	// 是同一个竞态（回归测试 TestDispatchWaitingUser_DropsOnShutdown 抓过）。
	select {
	case <-ctx.Done():
		log.Ctx(ctx).Warn("Shutdown: dropping WaitingUser response")
		return false
	default:
	}
	select {
	case a.bus.Outbound <- busMsg:
		return true
	case <-ctx.Done():
		log.Ctx(ctx).Warn("Shutdown: dropping WaitingUser response")
		return false
	case <-time.After(10 * time.Second):
		log.Ctx(ctx).Error("Message bus outbound channel full for 10s, dropping WaitingUser response")
		return false
	}
}

// SetProxyLLM injects a ProxyLLM for a user (when their active runner has local LLM).
func (a *Agent) SetProxyLLM(senderID string, proxy *llm.ProxyLLM, model string) {
	a.userSys.llmFactory.SetProxyLLM(senderID, proxy, model)
}

// ClearProxyLLM removes a ProxyLLM for a user.
func (a *Agent) ClearProxyLLM(senderID string) {
	a.userSys.llmFactory.ClearProxyLLM(senderID)
}

// GetDefaultModel returns the default model name.
func (a *Agent) GetDefaultModel() string {
	return a.userSys.llmFactory.GetDefaultModel()
}

func buildToolMessageContent(result *tools.ToolResult) string {
	if result == nil {
		return ""
	}
	// 将 Summary + Detail + Tips 组合为纯文本，避免 JSON 序列化转义换行符。
	// 旧方案用 json.Marshal(result) 导致 Detail 中的 diff 换行被编码为 \n，
	// LLM 看到的是不可读的文本块而非格式化的 diff。
	var sb strings.Builder
	if result.Summary != "" {
		sb.WriteString(result.Summary)
	}
	if result.Detail != "" {
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(result.Detail)
	}
	if result.Tips != "" {
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(result.Tips)
	}
	return sb.String()
}

// Config Agent 配置
type Config struct {
	Bus            *bus.MessageBus
	LLM            llm.LLM
	Model          string
	MaxConcurrency int    // 最大并发会话处理数（默认 3）
	DBPath         string // SQLite 数据库路径（空则使用默认路径）；PG 后端时为 DSN
	// StorageType 选择存储后端："sqlite"（默认，按 DBPath 文件打开）或 "pg"。
	// 也可省略 —— DBPath 为 "postgres://..." DSN 时自动走 PG。
	StorageType string
	SkillsDir   string // Skills 目录
	AgentsDir   string // Agents 目录（空则使用 WorkDir/.xbot/agents）
	// DisabledSkills 全局 skill 黑名单：这些 skill 不会出现在 available_skills
	// catalog 中（LLM 不可见、不可激活）。
	DisabledSkills []string
	// DisabledTools 全局内置 tool 黑名单：这些 tool 跳过注册（不可见、不可执行）。
	DisabledTools []string
	// Vision 全局视觉开关（config.Vision.Enabled）。true 时注册 view_image 工具；
	// 图片能否真正送达模型还取决于 LLM 客户端的 MultimodalConfig（cmd/agent 侧装）。
	Vision          bool
	WorkDir         string // 工作目录（所有文件相对此目录）
	PromptFile      string // 系统提示词模板文件路径（空则使用内置默认值）
	DirectWorkspace string `json:"-"` // 非空时直接作为 workspaceRoot（CLI 模式使用）
	// DeltaPush 启用流式 delta push（增量文本）。默认 false = 每次推送完整
	// 累积文本（简单可靠）。见 config.AgentConfig.DeltaPush。
	DeltaPush   bool
	SandboxMode string        // 沙箱模式: "none" 或 "remote"（默认 "none"；本地 docker sandbox 已删除）
	Sandbox     tools.Sandbox // Sandbox 实例引用（V4 新增）

	// IterationLoopDetection enables the iteration-loop breaker (consecutive
	// identical iterations → duplicate calls replaced with a fake LOOP
	// DETECTED tool result). Set from config.Agent.Experimental.IterationLoopDetection.
	// Default: false — opt-in experimental.
	IterationLoopDetection bool

	SandboxIdleTimeout time.Duration // 沙箱空闲超时（0 禁用）

	MemoryProvider     string // 记忆提供者: "flat" 或 "letta"
	EmbeddingProvider  string // 嵌入提供者: "openai"(默认) 或 "ollama"
	EmbeddingBaseURL   string // 嵌入向量服务地址
	EmbeddingAPIKey    string // 嵌入向量服务密钥
	EmbeddingModel     string // 嵌入模型名称
	EmbeddingMaxTokens int    // 嵌入模型最大 token 数

	// XbotHome is the global xbot config directory (e.g. ~/.xbot).
	// Used to locate global config files like mcp.json.
	XbotHome string

	// MCP 会话管理配置
	MCPInactivityTimeout time.Duration // MCP 不活跃超时时间
	MCPCleanupInterval   time.Duration // MCP 清理扫描间隔
	SessionCacheTimeout  time.Duration // 会话缓存超时

	// InteractiveSessionTTL 是 interactive SubAgent 会话的空闲 TTL
	// （config: agent.interactive_session_ttl，默认 defaultInteractiveSessionTTL=30m）。
	// 0 = 用默认值 —— 保持与硬编码时代完全一致的行为。
	InteractiveSessionTTL time.Duration

	// 上下文管理模式
	// 优先级：ContextMode > EnableAutoCompress 旧字段
	// 默认 ""，由 resolveContextMode 决定
	ContextMode ContextMode

	// Persona isolation: each web user has independent persona (no fallback to global)
	PersonaIsolation bool

	// 旧压缩配置（保留用于初始化 ContextManagerConfig，向后兼容 main.go 传参）
	MaxContextTokens     int     // 最大上下文 token 数（默认 100000）
	CompressionThreshold float64 // 触发压缩的 token 比例阈值（默认 0.7）
	// CompressionModel overrides the model name for compaction LLM calls
	// ("" = the session's model). Wired from config agent.compression_model —
	// lets compaction run on a faster/cheaper model of the same endpoint.
	CompressionModel   string
	EnableAutoCompress bool // 是否启用自动上下文压缩（默认 true，旧字段）

	// SubAgent 深度控制
	MaxSubAgentDepth int // SubAgent 最大嵌套层数（默认 5；只校验深度，同角色嵌套是合法用法）

	// OffloadDir: offload 文件存储目录（默认 ~/.xbot/offload_store）
	OffloadDir string

	// MaskDir: mask 文件存储基目录（默认 ~/.xbot/mask/{tenantID}）
	MaskDir string

	// Plugin system configuration
	PluginEnabled         bool     // Enable plugin system
	PluginDirs            []string // Additional plugin directories
	PluginDisabledPlugins []string // Plugin IDs to disable

	// CLISenderID is the sender_id used for CLI channel DB operations (default: "cli_user").
	CLISenderID string

	// Admins is the admin allowlist (config agent.admins, senderIDs).
	// After the multi-user removal it is the only source of admin rights for
	// non-trusted channels (feishu/qq/...): cli/web channels are always admin.
	Admins []string
}

// initStores 初始化各类存储和注册表，返回 skillStore, agentStore, chatHistory, registry, cardBuilder。

func initStores(cfg Config) (*SkillStore, *AgentStore, *tools.ChatHistoryStore, *tools.Registry, *tools.CardBuilder) {
	globalSkillDirs := resolveGlobalSkillsDirs(cfg.SkillsDir)

	skillStore := NewSkillStore(cfg.WorkDir, globalSkillDirs, cfg.Sandbox)

	// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
	agentsDir := cfg.AgentsDir
	if agentsDir == "" {
		agentsDir = filepath.Join(cfg.WorkDir, ".xbot", "agents")
	}
	if err := tools.InitAgentRoles(agentsDir); err != nil {
		log.WithError(err).Warn("Failed to load agent roles, SubAgent will have no predefined roles")
	}
	agentStore := NewAgentStore(cfg.WorkDir, agentsDir, cfg.Sandbox)

	// 确定记忆模式
	// 视觉开关必须在 DefaultRegistry 之前设置（它决定 view_image 是否注册）
	tools.SetVisionEnabled(cfg.Vision)
	registry := tools.DefaultRegistry(resolveMemoryProvider(cfg.MemoryProvider))

	// 创建聊天历史存储
	chatHistory := tools.NewChatHistoryStore(200) // 每个群组保留最近 200 条
	registry.Register(tools.NewChatHistoryTool(chatHistory))

	// MCP global config: use xbotHome directly (~/.xbot/mcp.json).
	// resolveDataPath would double-nest to ~/.xbot/.xbot/mcp.json.
	xbotHome := cfg.XbotHome
	if xbotHome == "" {
		xbotHome = cfg.WorkDir
	}
	mcpConfigPath := filepath.Join(xbotHome, "mcp.json")

	// 注册 ManageTools tool（需要 skillStore 和 mcpConfigPath）
	registry.RegisterCore(tools.NewManageTools(cfg.WorkDir, mcpConfigPath))

	cardBuilder := tools.NewCardBuilder()
	for _, t := range tools.NewCardTools(cardBuilder) {
		registry.RegisterForChannel("feishu", t)
	}

	// GenUI (display_html) 已插件化：由 stdio channel 插件 xbot-genui 声明
	// `display_html` 工具（channels:["web"] + ui 元数据），主仓库不再内置注册。
	// 见 docs/agent/genui-plugin-design.md。

	// Clean up expired waiting cards from previous runs (TTL: 24h)
	if n := cardBuilder.CleanupExpiredWaitingCards(24 * time.Hour); n > 0 {
		log.WithField("count", n).Info("Cleaned up expired waiting cards")
	}

	// 全局黑名单：skill 从 catalog 排除；内置 tool 从**激活集**排除。
	// 用 registry 过滤（SetDisabledTools）而不是 Unregister —— 启停必须可逆：
	// Settings → Tools 面板重新勾选即可立即恢复（未激活的 tool 既不进 LLM
	// 上下文，也不可执行）。DownloadFileTool / WebSearchTool 在 agent.New 之后
	// 才注册，调用方（server_core.go）会再应用一次同一列表。
	skillStore.SetDisabledSkills(cfg.DisabledSkills)
	registry.SetDisabledTools(cfg.DisabledTools)

	return skillStore, agentStore, chatHistory, registry, cardBuilder
}

// initSession 初始化多租户会话管理器。
func initSession(cfg Config) (*session.MultiTenantSession, error) {
	opts := []session.MultiTenantOption{
		session.WithMCPTimeout(cfg.MCPInactivityTimeout),
		session.WithCleanupInterval(cfg.MCPCleanupInterval),
		session.WithSessionCacheTimeout(cfg.SessionCacheTimeout),
		session.WithMemoryProvider(resolveMemoryProvider(cfg.MemoryProvider)),
		session.WithPersonaIsolation(cfg.PersonaIsolation),
		session.WithEmbeddingConfig(session.EmbeddingConfig{
			Provider:   cfg.EmbeddingProvider,
			BaseURL:    cfg.EmbeddingBaseURL,
			APIKey:     cfg.EmbeddingAPIKey,
			Model:      cfg.EmbeddingModel,
			MaxTokens:  cfg.EmbeddingMaxTokens,
			LLMClient:  cfg.LLM,
			LLMModel:   cfg.Model,
			TokenModel: cfg.Model,
		}),
	}

	// 存储后端选择：StorageType=="pg" 或 DBPath 是 postgres:// DSN → PG。
	// （PG 路径内部强制 flat 记忆 provider，见 session.NewMultiTenantPG。）
	if cfg.StorageType == "pg" || strings.HasPrefix(cfg.DBPath, "postgres://") {
		multiSession, err := session.NewMultiTenantPG(cfg.DBPath, opts...)
		if err != nil {
			return nil, fmt.Errorf("initialize multi-tenant session (pg): %w", err)
		}
		return multiSession, nil
	}

	multiSession, err := session.NewMultiTenant(cfg.DBPath, opts...)
	if err != nil {
		return nil, fmt.Errorf("initialize multi-tenant session: %w", err)
	}
	return multiSession, nil
}

// initServices 注册工具、初始化 cron/LLM/offload/registry/settings 等服务。
// 此方法直接修改 Agent 指针。
func initServices(a *Agent, cfg Config, multiSession *session.MultiTenantSession, registry *tools.Registry) {
	// MCP config must use xbotHome directly (not resolveDataPath which double-nests).
	mcpConfigPath := filepath.Join(a.xbotHome, "mcp.json")
	contextMode := resolveContextMode(cfg)

	memoryProvider := resolveMemoryProvider(cfg.MemoryProvider)
	a.memoryProvider = memoryProvider

	multiSession.SetMCPConfigPath(mcpConfigPath)

	// 设置会话 MCP 管理器提供者
	registry.SetSessionMCPManagerProvider(multiSession)

	// 全局工具索引通过 IndexGlobalTools() 在所有工具注册完成后调用

	// 注册记忆工具（**唯一注册点**，完全由 provider 声明决定 —— 见
	// tools.RegisterMemoryTools/GetMemoryTools；守护测试
	// tools.TestMemoryTools_ProviderExclusiveSets 保证"集合 = 该 provider 声明的集合"）。
	// 启动日志打印**实际注册的工具名**：下次若出现"其它 provider 的工具被注入"，
	// 一眼可见是 provider 配错还是注册泄漏。
	memTools := tools.GetMemoryTools(memoryProvider)
	memToolNames := make([]string, 0, len(memTools))
	for _, tool := range memTools {
		registry.RegisterCore(tool)
		memToolNames = append(memToolNames, tool.Name())
	}
	if len(memToolNames) > 0 {
		log.WithFields(log.Fields{
			"provider": memoryProvider,
			"tools":    memToolNames,
		}).Info("Memory tools registered (core)")
	} else if memoryProvider != "none" {
		log.WithField("provider", memoryProvider).Warn("No memory tools declared by provider")
	}

	log.Info("Knowledge tools removed — project knowledge is managed via AGENTS.md + docs/agent/")

	// 初始化指令注册表
	a.commands = NewCommandRegistry()
	registerBuiltinCommands(a.commands)

	// 初始化 Cron 服务和调度器。
	// 后端无关：cronSvc 来自 storage.CronStore（SQLite 的 cron_jobs 表 / PG 的同一张表），
	// 因此 PG 后端同样可用（此前这里依赖主库 *common.DB，PG 上整段被跳过 ⇒ cron 静默消失）。
	if multiSession.Store() != nil {
		cronSvc := multiSession.Store().Cron()
		cronSch := cron.NewScheduler(cronSvc)

		// 从旧的 JSON 文件迁移数据（如果需要）
		if err := cronSvc.MigrateFromJSON(cfg.WorkDir); err != nil {
			log.WithError(err).Warn("Failed to migrate cron jobs from JSON")
		}

		// 注册 CronTool（核心工具，始终可用）
		registry.RegisterCore(tools.NewCronTool(cronSvc))

		a.cronSvc = cronSvc
		a.cronSch = cronSch
	}

	// LLM factory: per-user subscriptions are the single source for custom LLM.
	if a.userSys == nil {
		a.userSys = &userSystem{}
	}
	a.userSys.llmFactory = NewLLMFactory(cfg.LLM, cfg.Model)
	// ⚠️ 不按 db != nil 分支：订阅/租户访问统一经 storage 接口。SQLite 的
	// sqliteStorage.config/tenant 与 PG 的实现都满足同一契约，PG 上也就不再
	// 需要「跳过接线」这种会静默丢失功能的路径。
	if multiSession.Store() != nil {
		a.userSys.llmFactory.SetSubscriptionSvc(multiSession.Store().Config())
		a.userSys.llmFactory.SetTenantSvc(multiSession.Store().Tenant())
	}
	// v71（每会话一个 DB）：模型切换时清零会话库的 token 基线（session_messages
	// .context_tokens —— 不同模型上下文大小不同）。tenant_state 半边（主库）由
	// SetTenantSubscription 清；session_messages 半边（会话库）经本钩子路由。
	// nil（单测未注入）= 跳过（基线留待下一条用户消息自愈）。
	a.userSys.llmFactory.SetSessionTokenResetter(multiSession.ResetSessionContextTokens)

	// 初始化上下文管理器
	a.contextManagerConfig = &ContextManagerConfig{
		MaxContextTokens:     cfg.MaxContextTokens,
		CompressionThreshold: cfg.CompressionThreshold,
		CompressionModel:     cfg.CompressionModel,
		DefaultMode:          contextMode,
	}
	a.contextManager = NewContextManager(a.contextManagerConfig)

	// 初始化 OffloadStore（Phase 2: Layer 1 Offload）
	// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
	offloadDir := cfg.OffloadDir
	if offloadDir == "" {
		offloadDir = filepath.Join(cfg.WorkDir, ".xbot", "offload_store")
	}
	// Scale offload thresholds for large-context models (>=256K) so routine
	// file reads and shell outputs (READMEs, source files, verifier tables)
	// stay inline instead of being truncated at 5KB.
	offloadMaxTokens := 2000
	offloadMaxBytes := 10240
	if cfg.MaxContextTokens >= 256_000 {
		offloadMaxTokens = 25600
		offloadMaxBytes = 64000
	}
	if raw := strings.TrimSpace(os.Getenv("XBOT_OFFLOAD_MAX_BYTES")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			offloadMaxBytes = v
			offloadMaxTokens = v * 2 / 5
			if offloadMaxTokens < 1000 {
				offloadMaxTokens = 1000
			}
		}
	}
	a.offloadStore = NewOffloadStore(OffloadConfig{
		StoreDir:        offloadDir,
		MaxResultTokens: offloadMaxTokens,
		MaxResultBytes:  offloadMaxBytes,
		CleanupAgeDays:  7,
	})

	// Inject sandbox into OffloadStore for remote mode file hash computation
	if a.sandbox != nil {
		a.offloadStore.SetSandbox(a.sandbox)
	}

	// 初始化 ObservationMaskStore（Phase 3: Observation Masking）
	// 默认关闭：通过 settings 的 enable_masking 开启。
	// Per-tenant 惰性实例（maskStoreFor）：多租户 server 下共享单例 +
	// SetTenantID 切换是跨租户数据竞态（A 的 Mask 落进 B 的目录），改为
	// map[tenantID]*ObservationMaskStore 隔离。engine 层通过 RunConfig.MaskStore 控制。
	// 磁盘落在全局 ~/.xbot/mask/{tenantID}/，避免污染当前工作目录。
	maskDir := cfg.MaskDir
	if maskDir == "" {
		maskDir = filepath.Join(a.xbotHome, "mask")
	}
	a.maskBaseDir = maskDir

	// Start periodic cleanup for offload and mask data.
	// Runs immediately at startup, then every 6 hours.
	if a.tryAddLifecycle() {
		go func() {
			defer a.lifecycleWG.Done()
			a.periodicCleanup()
		}()
	}

	// 注册 offload_recall 工具（需要 OffloadStore 依赖注入）
	if a.offloadStore != nil {
		recallTool := &tools.OffloadRecallTool{Store: a.offloadStore}
		registry.RegisterCore(recallTool)
	}

	// 注册 recall_masked 工具（需要 MaskStore 依赖注入）。
	// recall_masked 工具已随 observation masking 一起下线（2026-11-20）：
	// 不再有内容会被遮蔽，保留该工具只会诱导模型调用一个永远返回空结果的工具。
	// （tools.RecallMaskedTool 类型暂时保留，仅为避免大面积删除引发编译面变化。）

	// 初始化 ContextEditor（Context Editing 工具 — 精确编辑上下文）
	editStore := NewContextEditStore(100)
	contextEditor := NewContextEditor(editStore)
	a.contextEditor = contextEditor
	registry.RegisterCore(&tools.ContextEditTool{})

	// 初始化并注册 TODO 管理工具
	todoMgr := tools.NewTodoManager()
	a.todoManager = todoMgr
	registry.RegisterCore(&tools.TodoWriteTool{Manager: todoMgr})
	registry.RegisterCore(&tools.TodoListTool{Manager: todoMgr})

	// 初始化 GoalManager 并注册工具 + PreTurnEnd hook
	a.goalManager = NewGoalManager()
	registry.RegisterCore(&setGoalCompleteTool{manager: a.goalManager, onComplete: a.emitGoalProgress})
	a.hookManager.RegisterBuiltin(a.goalManager.PreTurnEndHook())

	// Register the AI-native config tool.
	// tui_control 已按用户要求整体移除（2026-11-17）：TUI 操作由用户自己点，
	// 模型侧只保留 config（含模型切换 / reload_hooks / reload_plugins）。
	registry.RegisterCore(&tools.ConfigTool{})

	// Initialize RegistryManager
	a.registryManager = NewRegistryManager(a.skills, a.agents, cfg.WorkDir, cfg.XbotHome, cfg.Sandbox)

	// Initialize UserSettingsService and SettingsService.
	// SettingsService 走后端无关的 storage.ConfigStore（SQLite 用适配层包主库，
	// PG 用 Store().Config()）—— 同一套接口，不再按是否有 SQLite 句柄分支。
	if multiSession.Store() != nil {
		a.userSys.settingsSvc = NewSettingsService(multiSession.Store().Config())
	}

	// Initialize LLMSemaphoreManager and inject dependencies
	llmSemMgr := llm.NewLLMSemaphoreManager()
	a.userSys.llmFactory.SetLLMSemaphoreManager(llmSemMgr)
	a.userSys.llmFactory.SetSettingsService(a.userSys.settingsSvc)

	// 初始化消息构建管道（必须在 settingsSvc 之后，LanguageMiddleware 依赖它 ——
	// nil 时 LanguageMiddleware 自行短路，见其 Process 的 nil 守卫）
	a.initPipelines(memoryProvider)
}

// New 创建 Agent
func New(cfg Config) (*Agent, error) {
	// 1. 设置配置默认值
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = 3
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = "."
	}
	if cfg.SkillsDir == "" {
		// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
		cfg.SkillsDir = filepath.Join(cfg.WorkDir, ".xbot", "skills")
	}
	if cfg.DBPath == "" {
		// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
		cfg.DBPath = filepath.Join(cfg.WorkDir, ".xbot", "xbot.db")
	}
	if cfg.MCPInactivityTimeout == 0 {
		cfg.MCPInactivityTimeout = 30 * time.Minute
	}
	if cfg.MCPCleanupInterval == 0 {
		cfg.MCPCleanupInterval = 5 * time.Minute
	}
	if cfg.SessionCacheTimeout == 0 {
		cfg.SessionCacheTimeout = 24 * time.Hour
	}
	if cfg.InteractiveSessionTTL <= 0 {
		cfg.InteractiveSessionTTL = defaultInteractiveSessionTTL
	}
	if cfg.MaxContextTokens == 0 {
		cfg.MaxContextTokens = 100000 // 默认 100k token
	}
	if cfg.CompressionThreshold == 0 {
		cfg.CompressionThreshold = 0.9
	}
	if cfg.MaxSubAgentDepth <= 0 {
		cfg.MaxSubAgentDepth = DefaultMaxSubAgentDepth
	}
	if cfg.CLISenderID == "" {
		cfg.CLISenderID = "cli_user"
	}

	// 2. 初始化存储和注册表
	skillStore, agentStore, chatHistory, registry, cardBuilder := initStores(cfg)

	// 3. 初始化会话管理器
	multiSession, err := initSession(cfg)
	if err != nil {
		return nil, fmt.Errorf("init session: %w", err)
	}

	// 4. 构建 Agent 实例
	sandboxMode := resolveSandboxMode(cfg.SandboxMode)

	agent := &Agent{
		bus:                    cfg.Bus,
		multiSession:           multiSession,
		tools:                  registry,
		maxConcurrency:         cfg.MaxConcurrency,
		deltaPush:              cfg.DeltaPush,
		iterationLoopDetection: cfg.IterationLoopDetection,
		toolIDs:                newToolIdentity(),
		turnFrames:             newTurnFrameTracker(),

		skills:             skillStore,
		agents:             agentStore,
		chatHistory:        chatHistory,
		cardBuilder:        cardBuilder,
		workDir:            cfg.WorkDir,
		promptLoader:       NewPromptLoader(cfg.PromptFile),
		sandboxMode:        sandboxMode,
		sandbox:            cfg.Sandbox,
		sandboxIdleTimeout: cfg.SandboxIdleTimeout,
		toolProviders: []tools.ToolProvider{
			newAgentToolProvider(),
		},
		directWorkspace:  cfg.DirectWorkspace,
		globalSkillDirs:  resolveGlobalSkillsDirs(cfg.SkillsDir),
		maxSubAgentDepth: cfg.MaxSubAgentDepth,
		// interactive SubAgent 空闲 TTL（agent.interactive_session_ttl）。
		interactiveSessionTTLValue: cfg.InteractiveSessionTTL,
		// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
		agentsDir: filepath.Join(cfg.WorkDir, ".xbot", "agents"),
		xbotHome:  cfg.XbotHome,
		// approvalState is created before hookManager so it can be shared:
		// the same instance is registered as a builtin and exposed via
		// accessor methods.
		approvalState: hooks.NewApprovalState(nil), // handler set later by channel when available
		hookManager: func() *hooks.Manager {
			mgr, err := hooks.NewManager(cfg.XbotHome, cfg.WorkDir)
			if err != nil {
				// 配置坏了只让 hooks 失效，不能让整个 agent 起不来。
				// 旧实现打一条 WARN 后又调了一次 NewManager —— 同参数同输入必然
				// 同样失败，于是这里返回 nil，紧接着 5b 段 RegisterBuiltin 就
				// nil deref panic（实测：hooks.json 写成 {"hooks":[]}，退出码 2）。
				log.WithError(err).Warn("Failed to load hooks config — continuing with an empty hook manager; hooks stay disabled until the file is fixed")
				return hooks.NewEmptyManager(cfg.XbotHome, cfg.WorkDir)
			}
			return mgr
		}(),
		cliSenderID:     cfg.CLISenderID,
		admins:          cfg.Admins,
		lifecycleStopCh: make(chan struct{}),
	}

	// bgTaskMgr via atomic Store (before any background goroutine starts —
	// bgNotifyLoop reads it via Load; SetBgTaskManager may replace it later).
	bgMgr := tools.NewBackgroundTaskManager()
	if multiSession != nil && multiSession.Store() != nil {
		logDir := ""
		if cfg.XbotHome != "" {
			logDir = filepath.Join(cfg.XbotHome, "task_logs")
		}
		bgMgr.SetPersistence(multiSession.Store().BackgroundTasks(), logDir)
	}
	agent.bgTaskMgr.Store(bgMgr)

	// 5. 初始化各类服务（修改 agent 指针）
	initServices(agent, cfg, multiSession, registry)
	if multiSession != nil {
		multiSession.SetOnSessionEvict(agent.CleanupSessionRuntime)
		// Wire default local InteractionStore hooks so CLI local/headless mode
		// and embedded agents always support AskUser & WriteArtifact without
		// "not wired in this runtime" failures. serverapp upgrades these with
		// live SSE broadcasting when running as a server.
		if prov, ok := multiSession.Store().(interface {
			Interactions() common.InteractionStore
		}); ok {
			if isvc := prov.Interactions(); isvc != nil {
				tools.SetInteractionHooks(
					func(card protocol.AskCard) (*protocol.AskCard, error) {
						return isvc.CreateAsk(card)
					},
					func(in tools.ArtifactWriteInput) (*protocol.SessionArtifact, error) {
						return isvc.UpsertArtifact(common.UpsertArtifactInput{
							Channel:         in.Channel,
							ChatID:          in.ChatID,
							RootChannel:     in.RootChannel,
							RootChatID:      in.RootChatID,
							OriginAgent:     in.OriginAgent,
							Slug:            in.Slug,
							Title:           in.Title,
							Summary:         in.Summary,
							FileName:        in.FileName,
							MimeType:        in.MimeType,
							Content:         in.Content,
							SourcePath:      in.SourcePath,
							RequestFeedback: in.RequestFeedback,
						})
					},
				)
			}
		}
	}

	// 5b. Register builtin hooks on the shared hookManager.
	// Uses the same approvalState instance stored on the Agent.
	agent.hookManager.SetApprovalState(agent.approvalState)
	agent.hookManager.RegisterBuiltin(hooks.LoggingCallback())
	agent.modeManager = NewModeManager()
	agent.hookManager.RegisterBuiltin(agent.modeManager.PreToolUseHook())
	agent.hookManager.RegisterBuiltin(hooks.PermissionPolicyCallback(nil))
	agent.hookManager.RegisterBuiltin(hooks.ApprovalCallback(agent.approvalState))

	// 5b-2. Create checkpoint state and register checkpoint hook for rewind file rollback.
	// The CheckpointStore is created per-session (in processMessage) and set via SetStore.
	agent.checkpointState = protocol.NewCheckpointState(nil)
	agent.hookManager.RegisterBuiltin(hooks.CheckpointCallback(agent.checkpointState))

	// 5c. Initialize plugin system (if enabled in config)
	if cfg.PluginEnabled {
		agent.pluginMgr = plugin.NewPluginManager(cfg.XbotHome)
		agent.webUIReg = plugin.NewWebUIRegistry()
		agent.pluginMgr.SetRuntimeFactory(plugin.NewCompositeRuntimeFactory())
		// Set the agent's working directory so script plugins (e.g. git-info)
		// run in the user's workspace, not the plugin install dir.
		agent.pluginMgr.SetWorkDir(agent.workDir)
		// Set default ANSI render so server-side widget rendering (plugin_widgets RPC)
		// produces colored output. The TUI overrides this with lipgloss rendering.
		agent.pluginMgr.WidgetRegistry().SetDefaultRenderFn(plugin.BasicANSIRender)
		// Add extra plugin directories from config
		if len(cfg.PluginDirs) > 0 {
			agent.pluginMgr.AddSearchDirs(cfg.PluginDirs)
		}
		// Disable specific plugins from config
		if len(cfg.PluginDisabledPlugins) > 0 {
			agent.pluginMgr.DisablePlugins(cfg.PluginDisabledPlugins)
		}
		if _, err := agent.pluginMgr.Discover(context.Background()); err != nil {
			log.WithError(err).Warn("Plugin discovery failed")
		}
		if err := agent.pluginMgr.ActivateAll(context.Background()); err != nil {
			log.WithError(err).Warn("Plugin activation failed")
		}

		// Wire plugin capabilities to xbot subsystems
		hookBridge := plugin.NewPluginHookBridge()
		enricherReg := plugin.NewEnricherRegistry()
		if err := plugin.WireAll(agent.pluginMgr, registry, hookBridge, enricherReg); err != nil {
			log.WithError(err).Warn("Plugin wiring failed")
		}
		// Wire channel providers registered by plugins to ChannelProviderRegistry.
		plugin.WireChannelProviders(agent.pluginMgr)
		// Wire plugin commands into the agent command registry.
		plugin.WirePluginCommands(agent.pluginMgr, func(name, description string, handler plugin.PluginCommandHandler, pctx plugin.PluginContext) {
			agent.commands.Register(&pluginCmdAdapter{
				name:        name,
				description: description,
				handler:     handler,
				pctx:        pctx,
			}, CommandInfo{Name: name, Usage: name, Description: description})
		})
		// Re-wire commands after every plugin reload
		agent.pluginMgr.OnReload(func() {
			// Remove old plugin commands before re-registering to avoid duplicates
			agent.commands.mu.Lock()
			filtered := agent.commands.commands[:0]
			for _, cmd := range agent.commands.commands {
				if !isPluginCommand(cmd) {
					filtered = append(filtered, cmd)
				}
			}
			agent.commands.commands = filtered
			agent.commands.mu.Unlock()

			plugin.WirePluginCommands(agent.pluginMgr, func(name, description string, handler plugin.PluginCommandHandler, pctx plugin.PluginContext) {
				agent.commands.Register(&pluginCmdAdapter{
					name:        name,
					description: description,
					handler:     handler,
					pctx:        pctx,
				}, CommandInfo{Name: name, Usage: name, Description: description})
			})
			plugin.WirePluginCrons(agent.pluginMgr, agent.cronSvc)
			plugin.WirePluginThemes(agent.pluginMgr, func(id string, data []byte) error {
				themesDir := filepath.Join(agent.xbotHome, "themes")
				if err := os.MkdirAll(themesDir, 0755); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(themesDir, id+".json"), data, 0644)
			})
		})
		// Wire plugin crons into the cron service.
		plugin.WirePluginCrons(agent.pluginMgr, agent.cronSvc)
		// Wire plugin themes into the local themes directory.
		plugin.WirePluginThemes(agent.pluginMgr, func(id string, data []byte) error {
			themesDir := filepath.Join(agent.xbotHome, "themes")
			if err := os.MkdirAll(themesDir, 0755); err != nil {
				return err
			}
			themePath := filepath.Join(themesDir, id+".json")
			return os.WriteFile(themePath, data, 0644)
		})
		// Register the hook bridge as a builtin hook handler
		agent.hookManager.RegisterBuiltin(hooks.PluginBridgeCallback(hookBridge))
		// Wire enricher registry into the message pipeline
		agent.pipeline.Use(newPluginEnricherMiddleware(enricherReg))
		// Wire WidgetRegistry.OnUpdated to push widget content to remote CLI clients.
		// Local mode overrides this in CLIChannel.SetWidgetRegistry with asyncCh callback.
		// Remote mode uses this to push via Hub to all connected WebSocket clients.
		pm := agent.pluginMgr
		// Debounce widget push: coalesce rapid updates (e.g. multiple PostToolUse
		// triggers in a single agent iteration) into a single WebSocket message.
		pm.WidgetRegistry().SetDebounce(200 * time.Millisecond)
		// Broadcast widget updates to every channel implementing WidgetSubscriber.
		// Each channel decides its own rendering (CLI → ANSI, Web → structured JSON)
		// and push target. Local CLI mode overrides this via CLIChannel.SetWidgetRegistry
		// (it registers its own OnUpdated with the asyncCh callback).
		pm.WidgetRegistry().OnUpdated(func() {
			if agent.channelRange == nil {
				return
			}
			agent.channelRange(func(_ string, ch channel.Channel) bool {
				if ws, ok := ch.(channel.WidgetSubscriber); ok {
					ws.NotifyWidgetsUpdated()
				}
				return true
			})
		})
		log.Infof("Plugin system initialized: %d active plugins", agent.pluginMgr.ActiveCount())
	} else {
		log.Debug("Plugin system disabled in config")
	}

	// 6. 启动 bg task 通知路由 goroutine
	if agent.tryAddLifecycle() {
		go func() {
			defer agent.lifecycleWG.Done()
			agent.bgNotifyLoop()
		}()
	}

	// 7. Runner wiring: execution routing lives in tools.SandboxRouter
	// (session → machine bindings); there is no in-agent runner registry.

	return agent, nil
}

// GetContextManager 获取当前上下文管理器（读锁保护）。
// 用于 buildMainRunConfig / buildSubAgentRunConfig / handleCompress 等场景。
func (a *Agent) GetContextManager() ContextManager {
	a.contextManagerMu.RLock()
	defer a.contextManagerMu.RUnlock()
	return a.contextManager
}

// SetContextManager 替换当前上下文管理器（写锁保护）。
// 用于 /context mode 命令运行时切换。
func (a *Agent) SetContextManager(cm ContextManager) {
	a.contextManagerMu.Lock()
	defer a.contextManagerMu.Unlock()
	a.contextManager = cm
}

// GetContextMode returns the current effective context mode.
func (a *Agent) GetContextMode() string {
	return string(a.contextManagerConfig.EffectiveMode())
}

// SetContextMode changes the runtime context mode and rebuilds the context manager.
// Pass "default" to reset to the default mode.
func (a *Agent) SetContextMode(mode string) error {
	cfg := a.contextManagerConfig
	target := ContextMode(mode)

	if target == "default" {
		cfg.ResetRuntimeMode()
		a.SetContextManager(NewContextManager(cfg))
		return nil
	}

	// "auto" is a user-facing alias for "phase1" (automatic compression)
	if target == "auto" {
		target = ContextModePhase1
	}

	if !IsValidContextMode(target) {
		return fmt.Errorf("invalid mode %q; valid: phase1, auto, none, default", mode)
	}

	cfg.SetRuntimeMode(target)
	a.SetContextManager(NewContextManager(cfg))
	return nil
}

func (a *Agent) SetMaxConcurrency(n int) {
	a.contextManagerMu.Lock()
	a.maxConcurrency = n
	a.contextManagerMu.Unlock()
	// Rebuild global semaphore with new capacity
	a.globalSemMu.Lock()
	a.globalSem = make(chan struct{}, n)
	a.globalSemMu.Unlock()
	// Clear all cached user-level semaphores so they are recreated with the
	// new capacity on the next call to getUserSemaphore. Without this, users
	// with custom LLM keep using the old capacity forever (the cached chan
	// in userSemaphores sync.Map is never replaced by the old code).
	a.userSemaphores.Clear()
}

func (a *Agent) SetCompressionThreshold(f float64) {
	a.contextManagerMu.Lock()
	a.contextManagerConfig.CompressionThreshold = f
	a.contextManagerMu.Unlock()
}

func (a *Agent) getMaxConcurrency() int {
	a.contextManagerMu.RLock()
	defer a.contextManagerMu.RUnlock()
	if a.maxConcurrency < 1 {
		return 1
	}
	return a.maxConcurrency
}

// getGlobalSem returns the current global semaphore channel.
// Must be called each time a semaphore is needed (not cached) so that
// SetMaxConcurrency rebuilds take effect immediately.
func (a *Agent) getGlobalSem() chan struct{} {
	a.globalSemMu.Lock()
	defer a.globalSemMu.Unlock()
	return a.globalSem
}

// SetSandbox replaces the sandbox instance and mode at runtime (e.g. when user
// switches from docker to none in the settings panel).
func (a *Agent) SetSandbox(sb tools.Sandbox, mode string) {
	a.sandbox = sb
	a.sandboxMode = mode
	if a.offloadStore != nil {
		a.offloadStore.SetSandbox(sb)
	}
}

// GetLLMConcurrency returns the operator's max_concurrency (channel "cli",
// operator sender row — the single user after the multi-user removal).
// The web UI and CLI always show the same value.
func (a *Agent) GetLLMConcurrency() int {
	if a.userSys == nil || a.userSys.settingsSvc == nil {
		return a.getMaxConcurrency()
	}
	vals, err := a.userSys.settingsSvc.GetSettings("cli", "cli_user")
	if err != nil || vals == nil {
		return a.getMaxConcurrency()
	}
	s := vals["max_concurrency"]
	if s == "" {
		return a.getMaxConcurrency()
	}
	var v int
	if _, err := fmt.Sscanf(s, "%d", &v); err != nil || v <= 0 {
		return a.getMaxConcurrency()
	}
	return v
}

// SetLLMConcurrency sets the operator's max_concurrency.
// Writes to the same "max_concurrency" key (channel "cli") as the CLI.
func (a *Agent) SetLLMConcurrency(personal int) error {
	if a.userSys == nil || a.userSys.settingsSvc == nil {
		return ErrSettingsUnavailable
	}
	return a.userSys.settingsSvc.SetSetting("cli", "cli_user", "max_concurrency", fmt.Sprintf("%d", personal))
}

// SetDirectSend 注入同步发送函数（绕过 bus，用于消息更新跟踪）
func (a *Agent) SetDirectSend(fn func(channel.OutboundMsg) (string, error)) {
	a.directSend = fn
}

// SetEventRouter sets the event trigger router and immediately wires the inject function.
// This must not depend on Agent.Run() startup timing — SetEventRouter may be called
// after Run() has already started (InitServer starts Run() in a goroutine, then
// server.go calls SetEventRouter afterwards). If we only set injectFunc inside Run(),
// the nil check on a.eventRouter fails and injectFunc is never wired.
func (a *Agent) SetEventRouter(r *event.Router) {
	a.eventRouter = r
	r.SetInjectFunc(a.injectEventMessage)
}

// SetChannelPromptProviders 设置 channel 特化 prompt 提供者。
// 调用后会重建 pipeline，将 ChannelPromptMiddleware 插入到管道中。
func (a *Agent) SetChannelPromptProviders(providers ...ChannelPromptProvider) {
	a.channelPromptProviders = providers
	// 移除旧的 middleware，创建新的
	if a.channelPromptMiddleware != nil {
		a.pipeline.Remove("channel_prompt")
	}
	a.channelPromptMiddleware = NewChannelPromptMiddleware(providers...)
	a.pipeline.Use(a.channelPromptMiddleware)
}

// AddChannelPromptProvider 动态添加一个 channel prompt provider（线程安全）。
// 适用于运行时动态注册（如 channel 插件声明专属 prompt）。
// 如果同名 provider 已存在，则覆盖更新。
func (a *Agent) AddChannelPromptProvider(provider ChannelPromptProvider) {
	a.channelPromptProviders = append(a.channelPromptProviders, provider)
	if a.channelPromptMiddleware == nil {
		// 首个 provider：创建 middleware 并插入 pipeline
		a.channelPromptMiddleware = NewChannelPromptMiddleware(provider)
		a.pipeline.Use(a.channelPromptMiddleware)
	} else {
		a.channelPromptMiddleware.AddProvider(provider)
	}
}

// HookManager returns the Agent's shared hook manager for tool execution.
// Callers can use this to register hooks, emit events, etc.
func (a *Agent) HookManager() *hooks.Manager {
	return a.hookManager
}

// ApprovalState returns the shared approval state for privileged operations.
func (a *Agent) ApprovalState() *hooks.ApprovalState { return a.approvalState }

// GetCardBuilder returns the CardBuilder for card callback handling.
func (a *Agent) GetCardBuilder() *tools.CardBuilder {
	return a.cardBuilder
}

// getUserSemaphore 获取用户独立的信号量，用于有自定义 LLM 配置的用户。
// 容量与 maxConcurrency 一致：允许同一用户的不同会话并行处理，
// 但总并发不超过全局上限。
// 使用 LoadOrStore 原子操作避免并发创建多个信号量。
func (a *Agent) getUserSemaphore(senderID string) chan struct{} {
	if val, ok := a.userSemaphores.Load(senderID); ok {
		return val.(chan struct{})
	}
	sem, _ := a.userSemaphores.LoadOrStore(senderID, make(chan struct{}, a.getMaxConcurrency()))
	return sem.(chan struct{})
}

// tryAddLifecycle registers a background goroutine on lifecycleWG iff the Agent
// has not started closing. Prevents sync.WaitGroup concurrent Add/Wait panics
// during shutdown.
func (a *Agent) tryAddLifecycle() bool {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	if a.lifecycleClosed {
		return false
	}
	a.lifecycleWG.Add(1)
	return true
}

// sendOutboundNonBlocking sends an outbound fallback message without risking
// permanent deadlock when the bus is full or ctx is cancelled.
func (a *Agent) sendOutboundWithTimeout(ctx context.Context, msg bus.OutboundMessage) {
	if a.bus == nil {
		return
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case a.bus.Outbound <- msg:
	case <-ctx.Done():
	case <-timer.C:
		log.WithFields(log.Fields{"channel": msg.Channel, "chat_id": msg.ChatID}).
			Warn("Outbound bus saturated; dropping fallback outbound message after timeout")
	}
}

// Close 关闭 Agent 及其所有资源
func (a *Agent) Close() error {
	a.closeOnce.Do(func() {
		// Cancel agent-level context to stop background subagents.
		a.agentCancelMu.Lock()
		cancel := a.agentCancel
		a.agentCancelMu.Unlock()
		if cancel != nil {
			cancel()
		}
		// Stop producers before stopping the notification consumer.
		if a.pluginMgr != nil {
			a.pluginMgr.DeactivateAll(context.Background())
		}
		if a.cronSch != nil {
			a.cronSch.Stop()
		}
		a.lifecycleMu.Lock()
		a.lifecycleClosed = true
		if a.lifecycleStopCh != nil {
			close(a.lifecycleStopCh)
		}
		a.lifecycleMu.Unlock()
		a.lifecycleWG.Wait()

		// Close the database only after Agent-owned background work has exited.
		if a.multiSession != nil {
			if err := a.multiSession.Close(); err != nil {
				log.WithError(err).Warn("MultiTenantSession close error")
			}
		}
	})
	return nil
}

// spawnBackgroundTask runs fn as an Agent-lifecycle-scoped background task.
// The task's ctx is NOT derived from any Run's ctx — those are cancelled at
// turn end (e.g. the async Pre/Post compress memory hooks outlive the
// compression turn); it is cancelled by lifecycleStopCh so the task never
// touches a closed DB / released LLM client after Close. Registered on
// lifecycleWG so Close waits for in-flight tasks (same pattern as the
// auto-memorize ConsolidateTurn goroutine).
func (a *Agent) spawnBackgroundTask(name string, fn func(ctx context.Context)) {
	if !a.tryAddLifecycle() {
		return
	}
	clipanic.Go(name, func() {
		defer a.lifecycleWG.Done()
		bgCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if a.lifecycleStopCh != nil {
			go func() {
				select {
				case <-a.lifecycleStopCh:
					cancel()
				case <-bgCtx.Done():
				}
			}()
		}
		fn(bgCtx)
	})
}

// PluginManager returns the plugin manager for this agent.
// Returns nil if the plugin system is not initialized.
func (a *Agent) PluginManager() *plugin.PluginManager {
	return a.pluginMgr
}

// WebUIRegistry returns the web UI component registry (web_ui protocol).
// Returns nil when the plugin system is disabled.
func (a *Agent) WebUIRegistry() *plugin.WebUIRegistry {
	return a.webUIReg
}

// RegisterChannelWebUI stores web UI component declarations from a channel
// plugin (hot-update replaces the channel's previous set).
func (a *Agent) RegisterChannelWebUI(channel string, decls []plugin.WebUIComponent) {
	if a.webUIReg == nil {
		return
	}
	a.webUIReg.SetChannel(channel, decls)
	if a.pluginMgr != nil {
		// Notify web subscribers so the new components render immediately.
		a.pluginMgr.WidgetRegistry().NotifyUpdated()
	}
}

// ChannelPluginCall sends an RPC to a channel plugin transport by channel name.
// Returns an error if the channel is not a ChannelPluginTransport.
func (a *Agent) ChannelPluginCall(channel string, method string, payload json.RawMessage) (json.RawMessage, error) {
	if a.channelFinder == nil {
		return nil, fmt.Errorf("channel finder unavailable")
	}
	ch, ok := a.channelFinder(channel)
	if !ok {
		return nil, fmt.Errorf("channel %q not found", channel)
	}
	exec, ok := ch.(plugin.ChannelToolExecutor)
	if !ok {
		return nil, fmt.Errorf("channel %q does not support RPC calls", channel)
	}
	return exec.Call(method, payload)
}

// CommandNames returns visible slash/bang commands from the registry.
func (a *Agent) CommandNames() []string {
	if a == nil || a.commands == nil {
		return nil
	}
	return a.commands.CommandNames()
}

// NOTE: math/rand is intentionally used here for non-cryptographic random selection
// (picking a casual ack message). Go 1.20+ automatically seeds math/rand on package
// init, so there is no security concern and no explicit seeding is required.
var ackMessages = []string{
	"收到~",
	"好的，让我看看",
	"收到，处理中...",
	"了解，稍等~",
	"好的~",
	"嗯嗯，马上处理",
	"收到，稍等一下~",
	"OK，马上看看",
}

func (a *Agent) sendAck(chName, chatID string) {
	msg := ackMessages[rand.Intn(len(ackMessages))]
	if err := a.sendMessage(chName, chatID, msg); err != nil {
		log.WithError(err).Warn("Failed to send ack")
	}
}

// resetSessionState clears outbound message tracking state for the given session key.
// Called at the start of each new message to ensure clean state.
func (a *Agent) resetSessionState(key string) {
	a.sessionMsgIDs.Delete(key)
	a.sessionFinalSent.Delete(key)
}

// wantsPreReplyNotify returns true if the given channel requires text-based ack
// and progress messages (e.g. Feishu, QQ). Channels with structured progress
// (Web, CLI via ProgressSender) return false — they receive progress through
// SendProgress events and don't need ack messages.
//
// This is the single channel-capability check that replaces hardcoded channel
// name comparisons (e.g. `msg.Channel != "cli"`) in the core loop. The core
// code stays channel-agnostic: each channel declares its own behavior by
// implementing (or not) channel.PreReplyNotifier.
func (a *Agent) wantsPreReplyNotify(channelName string) bool {
	ch, ok := a.channelFinder(channelName)
	if !ok {
		return false
	}
	pn, ok := ch.(channel.PreReplyNotifier)
	return ok && pn.PreReplyNotify()
}

// qualifyChatID combines channel name and chatID into the "channel:chatID" format
// used by TUI session filtering (handleInjectedUserMsg). All inject paths must
// use this helper instead of inline string concatenation.
func qualifyChatID(channel, chatID string) string {
	return sessionaddr.Key(channel, chatID)
}

// ensureCheckpointStore creates a per-session CheckpointStore if one doesn't
// already exist for this session key, updates the shared CheckpointState to
// point at it, and wires the CheckpointState into the CLI channel.
func (a *Agent) ensureCheckpointStore(ctx context.Context, sessionKey, channel, chatID string) {
	if a.checkpointState == nil {
		return
	}

	// Enable checkpoint tracking for CLI (rewind) and Web (full-context turn Review & rewind).
	if channel != "cli" && channel != "web" {
		return
	}

	// Check if we already have a store for this session.
	if raw, ok := a.checkpointStores.Load(sessionKey); ok {
		store := raw.(*tools.CheckpointStore)
		a.checkpointState.SetStoreForSession(sessionKey, store)
		if channel == "cli" {
			a.checkpointState.SetStore(store)
			a.wireCheckpointStateToCLI()
		}
		return
	}

	// Create new per-session store.
	baseDir := filepath.Join(a.xbotHome, "checkpoints", sessionKey)
	store, err := tools.NewCheckpointStore(baseDir)
	if err != nil {
		log.Ctx(ctx).WithError(err).WithField("session", sessionKey).Warn("Failed to create checkpoint store for session")
		return
	}

	a.checkpointStores.Store(sessionKey, store)
	a.checkpointState.SetStoreForSession(sessionKey, store)
	if channel == "cli" {
		a.checkpointState.SetStore(store)
		a.wireCheckpointStateToCLI()
	}

	log.Ctx(ctx).WithField("session", sessionKey).Debug("Created checkpoint store for session")
}

// wireCheckpointStateToCLI passes the shared CheckpointState to the CLI channel
// so that rewind can access it for file rollback.
func (a *Agent) wireCheckpointStateToCLI() {
	if a.channelFinder == nil || a.checkpointState == nil {
		return
	}
	ch, ok := a.channelFinder("cli")
	if !ok {
		return
	}
	// CLIChannel (local mode) — checkpoint store and CLI model share the same process.
	if cliCh, ok := ch.(*cli.CLIChannel); ok {
		cliCh.SetCheckpointState(a.checkpointState)
	}
}

// Run 启动 Agent 循环，持续消费入站消息。
// 消息按 chat (channel:chatID) 分组，同一 chat 内顺序处理，不同 chat 并行处理。
// 全局并发数由 AGENT_MAX_CONCURRENCY 控制（默认 3），避免 LLM 并发过高。
// 用户设置了自己的 LLM 配置后，该用户的请求使用独立的信号量，不再占用全局资源。
func (a *Agent) Run(ctx context.Context) error {
	a.bus.EnableDeliveryAcknowledgement()
	defer a.bus.DisableDeliveryAcknowledgement()
	log.WithFields(log.Fields{
		"max_concurrency": a.getMaxConcurrency(),
	}).Info("Agent loop started")

	a.multiSession.StartCleanupRoutine()

	// nil 守卫：PG 后端不初始化 cron（见 initServices）—— 无调度器可启动。
	if a.cronSch != nil {
		a.cronSch.SetNotifyCronFunc(func(channel, chatID, senderID, message string) {
			sessionKey := sessionaddr.Key(channel, chatID)
			// nil-guard: bare &Agent{} construction (no New() Store) must not
			// panic on a cron trigger — same contract as the interactive.go read
			// sites. Normal chain stores the manager before cron starts.
			if mgr := a.bgTaskMgr.Load(); mgr != nil {
				mgr.SendCronFired(&tools.CronFired{
					Key:     sessionKey,
					Sid:     senderID,
					Message: message,
				})
			}
		})
		a.cronSch.StartDelayed(3 * time.Second)
	}

	// SetInjectFunc is now called in SetEventRouter (before Run starts),
	// so a.eventRouter is guaranteed to have the inject function wired.

	// Set up Agent-level context for background interactive subagents.
	// Bg subagents derive from this ctx (not per-request ctx) so they survive across requests.
	agentCtx, agentCancel := context.WithCancel(ctx)
	a.agentCancelMu.Lock()
	a.agentCtx = agentCtx
	a.agentCancel = agentCancel
	a.agentCancelMu.Unlock()
	defer func() {
		agentCancel() // cancel all bg subagents when Agent exits
		if a.cronSch != nil {
			a.cronSch.Stop()
		}
		a.multiSession.StopCleanupRoutine()
	}()

	sem := make(chan struct{}, a.getMaxConcurrency())
	a.globalSemMu.Lock()
	a.globalSem = sem
	a.globalSemMu.Unlock()

	var mu sync.Mutex
	chatQueues := make(map[string]chan bus.InboundMessage)
	var wg sync.WaitGroup

	// getOrCreateQueue 为每个 chat 创建独立的消息队列和 worker
	// 信号量在每次处理消息时动态选择（支持用户中途设置/取消自定义 LLM）
	getOrCreateQueue := func(key string) chan bus.InboundMessage {
		mu.Lock()
		defer mu.Unlock()
		if q, ok := chatQueues[key]; ok {
			return q
		}
		q := make(chan bus.InboundMessage, 32)
		chatQueues[key] = q

		wg.Go(func() {
			tryEvict := func(ss *bgSessionState) bool {
				mu.Lock()
				defer mu.Unlock()
				if cur, exists := chatQueues[key]; !exists || cur != q {
					return true
				}
				if len(q) > 0 || ss.busy.Load() || ss.inflightAdmits.Load() > 0 {
					return false
				}
				ss.queueMu.Lock()
				qLen := len(ss.queue)
				ss.queueMu.Unlock()
				if qLen > 0 || len(a.pendingBgNotifications(key)) > 0 || a.peekStructuredQueueLen(key) > 0 {
					return false
				}
				delete(chatQueues, key)
				return true
			}
			a.chatWorkerWithEvict(ctx, key, q, tryEvict)
			mu.Lock()
			if cur, exists := chatQueues[key]; exists && cur == q {
				delete(chatQueues, key)
			}
			mu.Unlock()
		})
		return q
	}

	for {
		select {
		case <-ctx.Done():
			log.Info("Agent loop stopping, draining chat workers...")
			mu.Lock()
			for _, q := range chatQueues {
				close(q)
			}
			mu.Unlock()
			wg.Wait()
			log.Info("Agent loop stopped")
			return ctx.Err()
		case msg := <-a.bus.Inbound:

			// /cancel（及其别名 /stop）拦截：不进入 chatWorker 队列，直接发 cancel 信号。
			// /stop 是飞书 CoT「停止生成」按钮的平台默认命令（发 "/Stop" 消息），
			// 见 isCancelCommand 注释。cancel key 仅用 channel:chatID（不含 senderID），
			// 因为同一个 chat 同时只有一个活跃请求（chatQueue 串行化），且 bg task / cron 等
			// 系统通知的 senderID 与 CLI 用户的 senderID 可能不同。
			if isCancelCommand(msg.Content) {
				a.interceptCancel(msg)
				acknowledgeInboundDelivery(msg, bus.DeliveryResult{})
				continue
			}

			key := sessionaddr.Key(msg.Channel, msg.ChatID)
			q := getOrCreateQueue(key)
			select {
			case q <- msg:
				// Successfully admitted to the per-chat queue. The ack is
				// DELAYED until the chatWorker pulls the message off the
				// queue: it allocates the per-session TurnID and detects
				// whether the chat is already busy (queued), then acks
				// with {TurnID, Queued} so REST responses can return the
				// turn id directly without waiting for turn_started (which
				// may be lost/coalesced in SSE). If a message somehow never
				// reaches the chatWorker (ctx cancel), the transport's own
				// ctx/timeout will unblock the request.				// The pending AskUser entry is NOT cleared here on purpose: the
				// answer is only real once its ask_answer record is persisted
				// (processMessage → resolvePendingAskUser "answered"). Clearing
				// at enqueue meant a crash or a dropped queued message left the
				// DB pending → the prompt resurrected on reconnect.
			default:
				acknowledgeInboundDelivery(msg, bus.DeliveryResult{Err: bus.ErrInboundQueueFull})
				log.WithFields(log.Fields{"request_id": msg.RequestID, "chat": key}).Warn("Chat queue full, dropping message")
			}
		}
	}
}

func acknowledgeInboundDelivery(msg bus.InboundMessage, res bus.DeliveryResult) {
	if msg.DeliveryAck == nil {
		return
	}
	select {
	case msg.DeliveryAck <- res:
	default:
	}
}

// workspaceRoot returns the workspace root for the given sender.
// If DirectWorkspace is set (e.g. CLI mode), returns it directly (no per-user subdirectory).
// Otherwise, returns per-user workspace directory.
func (a *Agent) workspaceRoot(senderID string) string {
	if a.directWorkspace != "" {
		return a.directWorkspace
	}
	return tools.UserWorkspaceRoot(a.workDir, senderID)
}

// isRemoteUser checks whether the given user routes to a remote sandbox.
// Uses SandboxResolver for per-user routing instead of checking Name() on the
// global SandboxRouter (which returns "router", not "remote").
func (a *Agent) isRemoteUser(sessionKey string) bool {
	return a.sandboxNameForSession(sessionKey) == "remote"
}

// sandboxNameForSession resolves the sandbox name for a session key
// ("channel:chatID"). Routing is session-scoped (single-operator design).
func (a *Agent) sandboxNameForSession(sessionKey string) string {
	if a.sandbox == nil {
		return ""
	}
	if resolver, ok := a.sandbox.(tools.SandboxResolver); ok {
		return resolver.SandboxForSession(sessionKey).Name()
	}
	return a.sandbox.Name()
}

// remoteWorkspace returns the remote runner's workspace for the given user.
// Returns "" if the user is not on a remote sandbox or has no active connection.
// Note: sandboxWorkspace covers all sandbox modes (docker/remote/none) but
// this function is kept for the promptWorkDir fallback path where we need
// to distinguish remote-runner from in-process docker sandbox.
func (a *Agent) remoteWorkspace(sessionKey string) string {
	if a.sandbox == nil {
		return ""
	}
	if resolver, ok := a.sandbox.(tools.SandboxResolver); ok {
		return resolver.SandboxForSession(sessionKey).Workspace(sessionKey)
	}
	if a.sandbox.Name() == "remote" {
		return a.sandbox.Workspace(sessionKey)
	}
	return ""
}

// sandboxWorkspace returns the correct workspace path for sandbox file operations.
// For docker mode: returns "/workspace" (the container-internal mount point).
// For remote mode: returns the runner's registered workspace.
// For none/local mode: returns the host-side user workspace root.
func (a *Agent) sandboxWorkspace(sessionKey string) string {
	if a.sandbox == nil {
		return a.workspaceRoot(sessionKey)
	}
	sb := a.sandbox
	if resolver, ok := sb.(tools.SandboxResolver); ok {
		sb = resolver.SandboxForSession(sessionKey)
	}
	switch sb.Name() {
	case "docker":
		return sb.Workspace(sessionKey) // "/workspace"
	case "remote":
		return sb.Workspace(sessionKey) // runner's workspace
	default:
		return a.workspaceRoot(sessionKey)
	}
}

// ensureWorkspace ensures the workspace directory exists (sandbox-aware).
// Skipped for remote, docker, and denied sandboxes — they manage their own filesystems
// or don't need host-side directories.
func (a *Agent) ensureWorkspace(ctx context.Context, dir, sessionKey string) error {
	sb := a.sandbox
	if resolver, ok := sb.(tools.SandboxResolver); ok {
		sb = resolver.SandboxForSession(sessionKey)
	}
	name := ""
	if sb != nil {
		name = sb.Name()
	}
	// remote/docker: the workspace lives inside the runner/container and is
	// provisioned there (container create / runner sync) — nothing to do here.
	// denied: no execution at all.
	//
	// ⚠️ "none" (local) MUST NOT be skipped: the per-user workspace is a real
	// local path that may not exist yet (fresh machine, first run, cli_user).
	// Skipping it made `!cmd` (and any exec whose Dir falls back to the
	// workspace root) fail with the misleading
	// "fork/exec /bin/bash: no such file or directory" — the shell existed,
	// the working directory did not.
	if name == "remote" || name == "docker" || name == "denied" {
		return nil
	}
	if sb != nil {
		return sb.MkdirAll(ctx, dir, 0o755, sessionKey)
	}
	return os.MkdirAll(dir, 0o755)
}

// isGroupChat 判断是否为群聊
// 使用消息的 ChatType 字段：p2p 为私聊，group 为群聊
func (a *Agent) isGroupChat(msg bus.InboundMessage) bool {
	return msg.ChatType == "group"
}

// getSemaphoreForMessage 获取消息应该使用的信号量
// 私聊：用户有自定义 LLM 则使用独立信号量
// 群聊：始终使用全局信号量（因为群里有多人，使用独立信号量会导致其他人的消息也被阻塞）
func (a *Agent) getSemaphoreForMessage(msg bus.InboundMessage) chan struct{} {
	globalSem := a.getGlobalSem()
	senderID := msg.SenderID
	if senderID == "" {
		return globalSem
	}

	// 群聊使用全局信号量
	if a.isGroupChat(msg) {
		return globalSem
	}

	// 私聊：检查用户是否有自定义 LLM
	if a.userSys.llmFactory.HasCustomLLM(senderID) {
		return a.getUserSemaphore(senderID)
	}

	return globalSem
}

// chatWorker 处理单个 chat 的消息队列，保证同一 chat 内顺序处理。
// 通过信号量控制并发：获取信号量后才开始处理，处理完释放。
// 信号量在每次处理消息时动态选择，以支持用户中途设置/取消自定义 LLM。
// chatWorkerWithEvict 处理单个 chat 的消息队列，并在持续空闲超过 defaultChatWorkerIdleTTL 后自动退出回收 goroutine。
// 主循环持续从 ch 取消息并分发：
//   - 指令消息（/version, /help 等）：独立 goroutine 立即执行，不阻塞
//   - 普通消息：发送到内部 msgCh，由专门的 goroutine 串行处理（带信号量 + cancel）
//   - bg通知信号：当chatProcessLoop空闲时，drain并处理pending通知
//
// 这样即使普通消息正在长时间处理（LLM 推理），主循环仍能取出并执行命令消息。
func (a *Agent) chatWorkerWithEvict(ctx context.Context, chatKey string, ch <-chan bus.InboundMessage, tryEvict func(*bgSessionState) bool) {
	// 内部普通消息队列：主循环写入，processLoop 消费
	msgCh := make(chan bus.InboundMessage, 32)

	// Register per-session bg notification state
	ss := &bgSessionState{notifyCh: make(chan struct{}, 1)}
	ss.msgCh = msgCh // reorder path re-projects the queue order onto this channel
	a.bgSessionStates.Store(chatKey, ss)
	// P2 2026-10-18：runGen 只在 worker 生命周期内有效；worker 退出必须清理，避免长驻
	// server 上每会话残留一条。
	defer func() {
		a.runGenMu.Lock()
		delete(a.runGen, chatKey)
		a.runGenMu.Unlock()
	}()

	// Restore the per-session turn ID counter from DB SYNCHRONOUSLY, BEFORE
	// the processLoop goroutine starts and BEFORE the main loop can admit any
	// message. chatProcessLoop used to restore it asynchronously; a message
	// arriving at admitToMsgCh before the restore ran allocated turn_id from
	// the zeroed counter (turn_id=1), colliding with a pre-restart turn and
	// producing TURN_ID_GAP (prev=1, new=154) + cross-turn iteration pollution.
	a.restoreTurnIDSeq(chatKey, ss)

	var wg sync.WaitGroup
	wg.Add(1)
	clipanic.Go("agent.chatWorker.processLoop", func() {
		defer wg.Done()
		a.chatProcessLoop(ctx, chatKey, msgCh, ss)
	})

	// LIFO defer ordering: Delete from bgSessionStates MUST run BEFORE closing
	// msgCh, so ReorderQueue never observes a closed ss.msgCh while wg.Wait()
	// drains chatProcessLoop.
	defer func() {
		ss.msgChMu.Lock()
		if !ss.msgChClosed {
			ss.msgChClosed = true
			close(msgCh)
		}
		ss.msgChMu.Unlock()
		wg.Wait()
	}()
	defer a.bgSessionStates.Delete(chatKey)

	idleTimer := time.NewTimer(defaultChatWorkerIdleTTL)
	defer idleTimer.Stop()
	resetIdle := func() {
		if !idleTimer.Stop() {
			select {
			case <-idleTimer.C:
			default:
			}
		}
		idleTimer.Reset(defaultChatWorkerIdleTTL)
	}

	for {
		select {
		case msg, ok := <-ch:
			if !ok {
				return
			}
			resetIdle()
			if ctx.Err() != nil {
				return
			}
			// 指令消息分发：根据 Concurrent() 决定执行方式
			if cmd := a.commands.Match(msg.Content); cmd != nil {
				log.Ctx(ctx).WithFields(log.Fields{
					"channel":     msg.Channel,
					"command":     cmd.Name(),
					"concurrent":  cmd.Concurrent(),
					"content_len": len(msg.Content),
				}).Info("Command matched in chatWorker")
				// Admin gate: management commands only the operator may execute
				// (see the processMessage dispatch for details).
				if commandRequiresAdmin(cmd) && !a.isAdminSender(msg.Channel, msg.SenderID) {
					log.Ctx(ctx).WithFields(log.Fields{
						"channel": msg.Channel,
						"sender":  msg.SenderID,
						"command": cmd.Name(),
					}).Warn("Command rejected: admin-only command from non-admin sender")
					acknowledgeInboundDelivery(msg, bus.DeliveryResult{})
					if sendErr := a.sendCommandReply(msg.Channel, msg.ChatID, "⛔ 该命令仅操作员可用（管理类命令）", nil); sendErr != nil {
						log.WithError(sendErr).Warn("failed to send admin-only rejection")
					}
					continue
				}
				if cmd.Concurrent() {
					// 无状态命令：独立 goroutine 处理，不占信号量，不阻塞
					m := msg
					c := cmd
					clipanic.Go("agent.chatWorker.concurrentCommand", func() {
						// 并发命令即时处理：无 turn 概念，立即 ack（不预分配
						// turnID，也不产生 turn_started 事件）。
						// Do NOT call resetSessionState here — doing so would wipe
						// sessionFinalSent/sessionMsgIDs of a concurrently running turn;
						// sendCommandReply bypasses sessionFinalSent via command_reply=true.
						acknowledgeInboundDelivery(m, bus.DeliveryResult{})

						// 命令行**落库**（display_only=1 + record_type='command'）：只给 UI
						// 展示、刷新后仍在、永不进 LLM 上下文。输入行先落，输出行在
						// Execute 之后落 —— DB 顺序即历史顺序（前端按 anchor 插回原位）。
						a.persistCommandRow(m.Channel, m.ChatID, "user", m.Content)

						response, err := c.Execute(ctx, a, m)
						if err != nil {
							log.WithFields(log.Fields{"request_id": m.RequestID, "chat": chatKey}).WithError(err).Error("Error processing command")
							content := formatErrorForUser(err)
							a.persistCommandRow(m.Channel, m.ChatID, "assistant", content)
							if sendErr := a.sendCommandReply(m.Channel, m.ChatID, content, nil); sendErr != nil {
								a.sendOutboundWithTimeout(ctx, bus.OutboundMessage{
									Channel: m.Channel,
									ChatID:  m.ChatID,
									Content: content,
								})
							}
							return
						}
						if response != nil {
							a.persistCommandRow(m.Channel, m.ChatID, "assistant", response.Content)
							if sendErr := a.sendCommandReply(m.Channel, m.ChatID, response.Content, response.Metadata); sendErr != nil {
								a.sendOutboundWithTimeout(ctx, bus.OutboundMessage{
									Channel: response.Channel,
									ChatID:  response.ChatID,
									Content: response.Content,
									Media:   response.Media,
								})
							}
						}
					})
				} else {
					// 有状态命令（/new, /compress, /set-llm 等）：走串行队列，
					// 避免与正在处理的普通消息产生 session 数据竞态
					a.admitToMsgCh(ctx, chatKey, msg, ss, msgCh)
				}
				continue
			}

			// 普通消息：转发到内部队列，由 processLoop 串行处理
			a.admitToMsgCh(ctx, chatKey, msg, ss, msgCh)

		case <-ss.notifyCh:
			resetIdle()
			a.handleBgNotifySignal(chatKey, ss)

		case <-idleTimer.C:
			if tryEvict != nil && tryEvict(ss) {
				log.WithField("chat_key", chatKey).Debug("Evicted idle chatWorker to reclaim goroutines")
				return
			}
			idleTimer.Reset(defaultChatWorkerIdleTTL)

		case <-ctx.Done():
			return
		}
	}
}

// admitToMsgCh 在消息进入 msgCh（chatProcessLoop 串行队列）前分配
// per-session TurnID 并立即 ack 给传输层。ack 携带 turn_id —— REST 响应
// 可直接返回它，不再依赖可能被 SSE 合并/丢弃的 turn_started 事件 —— 以及
// 排队状态（chat 已在处理上一条消息 → queued=true，前端显示排队标记）。
//
// AskUser answer 不预分配 turnID：其复用逻辑依赖 activeTurnID（当前正在
// 处理的 turn），若在此提前 setActiveTurn 会被排队消息污染（排队消息会
// 把 activeTurnID 改写成自己的 turn，导致 answer 复用错误的 turn id）。
// answer 的复用由 chatProcessLoop 在真正出队处理时完成。
//
// resume_turn（InjectInboundResume —— 重启恢复 / /continue）同样不预分配：
// 恢复的 Run 必须复用被中断 turn 的 id（最后一条 user 消息的 turn），预分配
// nextTurnID 会把同一逻辑 turn 拆成两个 turn —— 前端渲染成两个 assistant
// 块（用户报告"重启后这个 turn 产生两个大 dom"）。复用由 chatProcessLoop
// 出队时经 resolveResumeTurnID 从 DB 解析。
func (a *Agent) admitToMsgCh(ctx context.Context, chatKey string, msg bus.InboundMessage, ss *bgSessionState, msgCh chan<- bus.InboundMessage) {
	queued := len(msgCh) > 0 || ss.busy.Load()
	var turnID uint64
	if msg.Metadata == nil || (msg.Metadata["ask_user_answered"] != "true" && msg.Metadata["resume_turn"] != "true") {
		turnID = ss.nextTurnID()
		if msg.Metadata == nil {
			msg.Metadata = map[string]string{}
		}
		msg.Metadata["turn_id"] = strconv.FormatUint(turnID, 10)
	}
	acknowledgeInboundDelivery(msg, bus.DeliveryResult{TurnID: turnID, Queued: queued})

	// Only track in the shadow queue + emit queue_state for QUEUED messages.
	// Non-queued messages (chatProcessLoop idle — picked up immediately) must NOT
	// enter the shadow queue: they would flash in the StagingTray for one SSE
	// frame before chatProcessLoop dequeues them, and the race below would leave
	// a stale entry that never gets cleaned (queueDequeue already ran before
	// queueAppend — "shadow drift" — leaving a phantom queue item the user can
	// see but not cancel because it was never really queued).
	//
	// For queued messages: queueAppend BEFORE the msgCh send — the goroutine race
	// (chatProcessLoop picking up the message between msgCh <- msg and queueAppend)
	// caused queueDequeue to find an empty shadow queue, then queueAppend added a
	// stale entry AFTER the dequeue, and emitQueueState broadcast the stale state
	// (message in queue) AFTER chatProcessLoop's empty-queue broadcast — the SSE
	// events arrive out of logical order and the StagingTray shows a message
	// that's already being processed (user report: "cancel 后发消息被判定为排队，
	// 点取消排队报 message is not queued").
	if queued {
		ss.queueAppend(newQueuedEntry(msg, turnID))
		a.emitQueueState(msg.Channel, msg.ChatID, ss)
	}
	ss.inflightAdmits.Add(1)
	ss.msgChMu.Lock()
	if ss.msgChClosed {
		ss.msgChMu.Unlock()
		ss.inflightAdmits.Add(-1)
		if queued {
			ss.queueMarkCancelled(msg.RequestID)
			a.emitQueueState(msg.Channel, msg.ChatID, ss)
		}
		return
	}
	select {
	case msgCh <- msg:
		ss.msgChMu.Unlock()
		ss.inflightAdmits.Add(-1)
		return
	default:
		ss.msgChMu.Unlock()
	}
	// Channel full — block until space or shutdown without holding msgChMu.
	func() {
		defer func() {
			if r := recover(); r != nil {
				log.WithField("session_key", chatKey).Warnf("admitToMsgCh: channel closed during shutdown (%v)", r)
			}
		}()
		select {
		case msgCh <- msg:
		case <-ctx.Done():
			if queued {
				ss.queueMarkCancelled(msg.RequestID)
				a.emitQueueState(msg.Channel, msg.ChatID, ss)
			}
		}
	}()
	ss.inflightAdmits.Add(-1)
}

// resolveResumeTurnID returns the turn id a restart-resumed Run
// (InjectInboundResume) must CONTINUE: the turn of the last non-display-only
// user message — the owner of the interrupted turn. Reusing it keeps the
// interrupted work and the resumed work in ONE turn (session_messages rows,
// iteration_history records and the frontend's per-turn rendering all merge
// into a single assistant block — identical to an uninterrupted turn).
// Every restart previously allocated a FRESH turn id (admitToMsgCh →
// nextTurnID), splitting the logical turn into user(N)/resume(N+1)/resume(N+2)
// — the frontend rendered each as a separate block ("two big DOMs").
// Returns 0 when no resolvable user turn exists (no user message / legacy rows
// without turn_id) — the caller falls back to allocating a fresh turn id.
func (a *Agent) resolveResumeTurnID(channel, chatID string) uint64 {
	if a.multiSession == nil {
		return 0
	}
	sess, err := a.multiSession.GetOrCreateSession(channel, chatID)
	if err != nil {
		log.WithFields(log.Fields{"channel": channel, "chat_id": chatID}).WithError(err).
			Warn("resolveResumeTurnID: GetOrCreateSession failed, allocating fresh turn id")
		return 0
	}
	tid, err := sess.GetLastUserTurnID()
	if err != nil {
		log.WithFields(log.Fields{"channel": channel, "chat_id": chatID}).WithError(err).
			Warn("resolveResumeTurnID: GetLastUserTurnID failed, allocating fresh turn id")
		return 0
	}
	return tid
}

func (a *Agent) handleBgNotifySignal(chatKey string, ss *bgSessionState) {
	// bg notification arrived — drain and process ONLY when chatProcessLoop is
	// idle. While iterating (busy) or waiting for an AskUser answer (pending
	// prompt — the WaitingUser pause runs with busy=false on purpose),
	// notifications stay in bgRunPending for chatProcessLoop's post-turn
	// drain to pick up (guaranteed after the answering turn's response).

	if ss.busy.Load() {
		return
	}
	if parts := strings.SplitN(chatKey, ":", 2); len(parts) == 2 {
		if a.hasBlockingPendingAskUser(parts[0], parts[1]) {
			return
		}
	}
	a.drainAndProcessNotifications(chatKey)
}

// restoreTurnIDSeq restores the per-session turn ID counter from DB so it
// stays globally monotonic across server restarts. Must run SYNCHRONOUSLY in
// chatWorker before any message is admitted (admitToMsgCh allocates turn ids
// via ss.nextTurnID). Running it inside chatProcessLoop (async goroutine)
// raced with the main loop: a message admitted before the restore allocated
// turn_id=1, colliding with a pre-restart turn (TURN_ID_GAP + cross-turn
// iteration pollution).
func (a *Agent) restoreTurnIDSeq(chatKey string, ss *bgSessionState) {
	if a.multiSession != nil {
		parts := strings.SplitN(chatKey, ":", 2)
		if len(parts) == 2 {
			if sess, err := a.multiSession.GetOrCreateSession(parts[0], parts[1]); err == nil {
				if maxTurnID, err := sess.GetMaxTurnID(); err == nil && maxTurnID > 0 {
					ss.turnIDSeq.Store(maxTurnID)
					log.WithFields(log.Fields{
						"chat_key":    chatKey,
						"max_turn_id": maxTurnID,
					}).Info("Restored turn ID counter from DB")
				}
			}
		}
	}
}

// chatProcessLoop 串行处理普通消息（非命令），带信号量控制和 per-request cancel 支持。
// After each turn completes (response sent), drains pending bg notifications
// at a safe point where injectCLIUserMessage cannot race with the turn's reply.
func (a *Agent) chatProcessLoop(ctx context.Context, chatKey string, ch <-chan bus.InboundMessage, ss *bgSessionState) {
	var idleTimer *time.Timer
	defer func() {
		if idleTimer != nil {
			idleTimer.Stop()
		}
	}()

	var lastSenderID string // 记录最后活跃的 senderID

	// 最后防线（2026-10-01 cancel 无效事故）：chatProcessLoop 以任何方式退出（正常 return /
	// panic 栈展开 / msgCh close）时检测 cancel state 残留并自愈 —— Run 无声消失时
	// keepRunning 的收尾不会执行，注册残留会让 busy 永卡 + /cancel 永无效。
	// 闭包捕获（defer 参数会立即求值，lastSenderID 要延迟到退出时读取）。
	defer func() {
		a.cleanupStaleCancelState(chatKey, ss, lastSenderID)
	}()

	for msg := range ch {
		// Shadow-queue dequeue: pop the matching entry and broadcast the new
		// snapshot. A cancelled entry means the user removed this message via
		// the REST queue API while it waited in msgCh — skip it entirely (no
		// turn runs for it). Its pre-allocated turn_id is consumed without
		// processing, so we advance the lastTurnID baseline to keep the gap
		// check clean (no spurious TURN_ID_GAP warnings for intentional skips).
		if ss.queueDequeue(msg.RequestID) {
			if tid, err := strconv.ParseUint(msg.Metadata["turn_id"], 10, 64); err == nil && tid > 0 {
				ss.lastTurnID.Store(tid)
			}
			a.emitQueueState(msg.Channel, msg.ChatID, ss)
			log.WithFields(log.Fields{
				"request_id": msg.RequestID,
				"chat":       chatKey,
			}).Info("Skipped cancelled queued message at dequeue")
			continue
		}
		a.emitQueueState(msg.Channel, msg.ChatID, ss)

		keepRunning := func() bool {
			if ctx.Err() != nil {
				return false
			}
			opGate := a.sessionOperationGate(msg.Channel, msg.ChatID)
			if !opGate.lock(ctx) {
				return false
			}
			defer opGate.unlock()

			// Mark session busy so chatWorker skips notification drain
			ss.deliveryMu.Lock()
			ss.busy.Store(true)
			ss.deliveryMu.Unlock()
			// D-03：新 turn 开始**不再**意味着待答提问作废。
			// 旧 invariant「busy ⇒ no pending」让用户插一句话就把刚问出来的问题静默
			// cancel 掉（提问从收件箱消失、用户再也答不上）。现在这里只做一件事：
			// 把**超时未答**的提问收回（pendingAskUserTTL），新鲜提问原样保留。
			// AskUser ANSWER 仍然免检：它落完 ask_answer 记录后自己 resolve("answered")。
			if msg.Metadata == nil || msg.Metadata["ask_user_answered"] != "true" {
				a.autoResolveStalePendingAskUser(msg.Channel, msg.ChatID)
			}

			// 停止上一次的 idle timer（收到新消息，重置计时）
			if idleTimer != nil {
				if !idleTimer.Stop() {
					select {
					case <-idleTimer.C:
					default:
					}
				}
			}

			// TurnID 由 chatWorker 在入队时预分配（普通/有状态命令消息，
			// 见 admitToMsgCh），写入 Metadata["turn_id"] 并随 DeliveryAck 返回，
			// 使 REST 响应能直接返回 turn id（不依赖可能被 SSE 合并/丢弃的
			// turn_started 事件）。
			//
			// AskUser answer 也是独立 turn：分配新 turn_id（nextTurnID），
			// 不复用 activeTurnID。复用会让回答 user 消息与回答前的 assistant
			// 同 turn，前端按 turn 合并迭代时把回答前后的内容（如 pwd 与
			// task_wait）混进同一个 assistant 块。新 turn 保证回答后的消息
			// 与回答前严格分离。
			//
			// resume_turn（InjectInboundResume —— 重启恢复 / /continue）出队时
			// 复用被中断 turn 的 id（最后一条非 display-only user 消息的 turn，
			// resolveResumeTurnID 从 DB 解析）：中断前后的消息/迭代归属同一个
			// turn，前端按 turn 合并渲染为单个 assistant 块（与不重启一致）。
			// 无法解析（无 user 消息 / legacy 无 turn_id）时退回分配新 turn id。
			resumeTurn := msg.Metadata != nil && msg.Metadata["resume_turn"] == "true"
			turnID, _ := strconv.ParseUint(msg.Metadata["turn_id"], 10, 64)
			if turnID == 0 {
				if resumeTurn {
					turnID = a.resolveResumeTurnID(msg.Channel, msg.ChatID)
				}
				if turnID == 0 {
					turnID = ss.nextTurnID()
				}
				if msg.Metadata == nil {
					msg.Metadata = map[string]string{}
				}
				msg.Metadata["turn_id"] = strconv.FormatUint(turnID, 10)
			}
			ss.setActiveTurn(turnID)
			// Consistency check: TurnID must be strictly monotonic per session.
			// A gap or regression indicates a bug in the turn lifecycle.
			// AskUser answer is its OWN turn with a fresh turn_id (nextTurnID,
			// allocated above) — never a reuse of the previous active turn.
			// Only turnID < prev is a real violation.
			// resume_turn 豁免：它复用 DB 中被中断 turn 的 id（非计数器分配），
			// 可能小于 lastTurnID（如中断期间插入过通知 turn）——复用是合法的
			// 续turn，不是生命周期 bug；且它不消耗计数器，跳过检查与基线更新
			// 避免伪告警（gap 由后续正常分配自然对齐）。
			if !resumeTurn {
				if prev := ss.lastTurnID.Load(); prev > 0 {
					if turnID <= prev {
						// Self-heal monotonic TurnID (e.g. if a concurrent reorder or
						// legacy admission produced a non-increasing id).
						turnID = ss.nextTurnID()
						if msg.Metadata == nil {
							msg.Metadata = map[string]string{}
						}
						msg.Metadata["turn_id"] = strconv.FormatUint(turnID, 10)
						ss.setActiveTurn(turnID)
					} else if turnID != prev+1 {
						log.WithFields(log.Fields{
							"session_key":  chatKey,
							"prev_turn_id": prev,
							"new_turn_id":  turnID,
							"gap":          turnID - prev - 1,
						}).Warn("TURN_ID_GAP: TurnID jumped — intermediate turn(s) may have been lost")
					}
				}
				ss.lastTurnID.Store(turnID)
			}
			a.emitTurnStarted(msg, turnID)

			sem := a.getSemaphoreForMessage(msg)

			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				ss.deliveryMu.Lock()
				ss.busy.Store(false)
				ss.deliveryMu.Unlock()
				return false
			}

			// 创建 per-request cancel context
			var response *channel.OutboundMsg
			var err error
			cancelCh := make(chan struct{}, 1)
			// cancelKey 仅用 channel:chatID（不含 senderID），与 /cancel 拦截处保持一致
			cancelKey := sessionaddr.Key(msg.Channel, msg.ChatID)
			reqCtx, reqCancel := context.WithCancel(ctx)
			hadPending := a.registerActiveCancelState(cancelKey, cancelCh, reqCancel)

			// Emit session busy event for instant sidebar push.
			// SenderID: session owner — the web hub's user-level fan-out filters
			// by it (CR#5: other users' clients no longer receive this session's
			// sidebar events; CLI/agent channels ignore the filter).
			a.emitSessionState(protocol.SessionEvent{
				Channel: msg.Channel, ChatID: msg.ChatID, Action: "busy", SenderID: msg.SenderID,
			})

			if hadPending {
				log.WithField("cancel_key", cancelKey).Info("Consumed pending cancel signal")
			}

			// 监听 cancel 信号（处理 processMessage 运行期间到达的 cancel）。
			// Loop to handle multiple cancel requests — the goroutine was previously
			// a single select{}, which exited after the first cancel. If the user
			// pressed Ctrl+C again (because the agent didn't appear to stop), the
			// channel reader was gone and subsequent sends got "buffer full".
			clipanic.Go("agent.chatProcessLoop.cancelListener", func() {
				for {
					select {
					case <-cancelCh:
						reqCancel()
					// reqCancel is idempotent — calling it multiple times is safe.
					// Drain any additional signals that arrived between calls.
					case <-reqCtx.Done():
						return
					}
				}
			})

			// Execute the request, then atomically snapshot cancellation and unregister
			// the active cancel state before another /cancel can target this chat.
			wasCancelled := false
			// 本轮代号：收尾时的 idle 只有"仍是当前轮"才允许发（见 emitSessionIdleIfCurrent）
			runGen := a.bumpRunGen(chatKey)
			func() {
				defer func() {
					// Panic 兜底：processMessage panic 时 goroutine 会被 clipanic.Go
					// recover（进程存活）但从此退出 —— 下方 err/正常分支的
					// ss.busy.Store(false) 永不可达，会话永久卡 busy（用户后续消息
					// 永远排队）。recover 后置 err，走统一 err 分支清理（busy 复位 +
					// 用户收到错误提示），会话可继续服务。
					if r := recover(); r != nil {
						log.WithFields(log.Fields{
							"request_id": msg.RequestID,
							"chat":       chatKey,
							"panic":      r,
							"stack":      string(debug.Stack()),
						}).Error("panic recovered in processMessage")
						response = nil
						err = fmt.Errorf("internal error: %v", r)
					}
					wasCancelled = a.finishActiveCancelState(cancelKey, reqCtx, reqCancel)

					// WaitingUser: the turn is PAUSED, not ended. Do NOT emit
					// session(idle) — the frontend's session(idle) handler triggers
					// a defensive finalize that clears iterationHistory, causing all
					// iterations from before the AskUser call to disappear. Also
					// preserve lastProgressSnapshot + iterationHistories so SSE
					// reconnect can recover the in-flight turn.
					// ⛔ 2026-11-04 P0（用户实测：取消后前端永久卡 busy）：
					// **取消 ≠ 暂停**。被 /cancel 时 response 里仍可能带着 AskUser 的
					// WaitingUser=true，旧判据据此跳过 session(idle)，而 engine 侧也因
					// waitingUser 吞掉 PhaseDone ⇒ 前端收不到任何「本轮结束」信号。
					// 已取消的轮次必须收尾。
					isWaitingUser := isWaitingUserPause(response, wasCancelled)
					if !isWaitingUser {
						// ⛔ 只有"仍是当前轮"才发 idle：迟到的旧轮收尾不得把新一轮误标 idle
						a.emitSessionIdleIfCurrent(cancelKey, msg.Channel, msg.ChatID, msg.SenderID, runGen)
						key := qualifyChatID(msg.Channel, msg.ChatID)
						a.lastProgressSnapshot.Delete(key)
						a.iterationHistories.Delete(key)
						a.activeTurnCompactions.Delete(key)
					}
					<-sem // 释放槽位（WaitingUser 也需要释放，让 answer 能获取）
				}()

				response, err = a.processMessage(reqCtx, msg)
			}()

			if wasCancelled && ctx.Err() == nil {
				// 请求被用户 /cancel 取消（而非全局 ctx 关闭）
				log.WithFields(log.Fields{"request_id": msg.RequestID, "chat": chatKey}).Info("Request cancelled by user")
				// Persist ask_answer to invalidate the pending ask_question record.
				// Without this, Replay() finds an unanswered ask_question on reload
				// and restores the AskUser prompt — the user sees it again after
				// refresh even though they cancelled.
				if pending := a.GetPendingAskUser(msg.Channel, msg.ChatID); pending != nil {
					if sess, err := a.multiSession.GetOrCreateSession(msg.Channel, msg.ChatID); err == nil {
						if _, err := sess.AppendAskAnswer("[cancelled]"); err != nil {
							log.WithError(err).Warn("Failed to append ask_answer for cancelled AskUser")
						}
					}
				}
				a.resolvePendingAskUser(msg.Channel, msg.ChatID, "cancelled")
				// 即使取消也要发送 response，让 CLI 清理 typing/progress 状态。
				// Always include cancelled metadata so CLI can distinguish cancel acks
				// from normal replies and avoid ending a subsequently-started turn.
				cancelMeta := map[string]string{"cancelled": "true"}
				if response != nil {
					// Merge cancelled into existing metadata
					if response.Metadata == nil {
						response.Metadata = cancelMeta
					} else {
						response.Metadata["cancelled"] = "true"
					}
					if err := a.sendMessage(msg.Channel, msg.ChatID, response.Content, response.Metadata); err != nil {
						log.Warn("Failed to send response: ", err)
					}
				} else {
					// No response generated yet (cancelled mid-tool-call) — send empty
					// message to signal turn end so CLI can clean up typing/progress state.
					if err := a.sendMessage(msg.Channel, msg.ChatID, "", cancelMeta); err != nil {
						log.Warn("Failed to send cancel ack: ", err)
					}
				}
				// Do not post-turn drain here: handleCancelledRun records same-session
				// pending bg notifications in the interrupted turn, without starting a
				// fresh bg-notification turn after the cancel ack.
				ss.deliveryMu.Lock()
				ss.busy.Store(false)
				ss.deliveryMu.Unlock()
				return true
			}

			if err != nil {
				// 分类：外部依赖不可达（DNS/TCP 层）是运维问题，不是程序缺陷。
				// 皇上定的基线是「日志零 error」——若把"订阅指向的集群挂了"也记成
				// error，那条基线永远红，真正的程序缺陷就被淹在噪声里。所以网络类
				// 失败记 WARN（仍然带完整 attempts/URL，不静默），其余一律 ERROR。
				fields := log.Fields{"request_id": msg.RequestID, "chat": chatKey}
				if isExternalDependencyFailure(err) {
					log.WithFields(fields).WithError(err).
						Warn("Error processing message: external dependency unreachable (model endpoint down?) — message still reported to the user")
				} else {
					log.WithFields(fields).WithError(err).Error("Error processing message")
				}
				// 走 sendMessage 与正常回复同一路径：可 Patch 已发出的进度条为错误内容，避免错误静默不达用户
				content := formatErrorForUser(err)
				if sendErr := a.sendMessage(msg.Channel, msg.ChatID, content); sendErr != nil {
					log.Ctx(ctx).WithError(sendErr).Warn("Failed to send error via sendMessage, fallback to bus")
					a.sendOutboundWithTimeout(ctx, bus.OutboundMessage{
						Channel: msg.Channel,
						ChatID:  msg.ChatID,
						Content: content,
						// 兜底也要带回合身份（否则客户端无法把这条错误收尾到本轮）
						TurnID: a.outboundTurnID(msg.Channel, msg.ChatID, msg.Metadata, 0),
					})
				}
				// Synthetic notification pairs are acknowledged only after their DB
				// append succeeds. Put any unacknowledged items back before retrying.
				a.requeueDrainedBgNotifications(chatKey)
				ss.deliveryMu.Lock()
				ss.busy.Store(false)
				ss.deliveryMu.Unlock()
				a.drainAndProcessNotifications(chatKey)
				return true
			}
			if response != nil {
				if response.WaitingUser {
					// WaitingUser response: send directly with WaitingUser flag set.
					// Bypass sendMessage (which doesn't support WaitingUser) since it applies
					// Patch/Edit logic incompatible with async user interaction.
					busMsg := bus.OutboundMessage{
						Channel:     msg.Channel,
						ChatID:      msg.ChatID,
						Content:     response.Content,
						WaitingUser: true,
						Metadata:    response.Metadata,
					}
					if busMsg.Metadata == nil {
						busMsg.Metadata = make(map[string]string)
					}
					// WaitingUser 消息不可静默丢弃：AskUser 面板不显示 = turn 永久暂停
					// 等一个不会到达的回答（ss.busy 保持 true，会话卡死）。带超时的
					// 阻塞发送替代立即丢弃（对齐上方 err 分支的直接写语义），仅在
					// shutdown 或 10s 仍满时放弃。
					//
					// ⛔ 判据必须是**会话/进程级 ctx**（只在 shutdown 取消），**绝不能**用
					// reqCtx：请求体跑完后 teardown 的 finishActiveCancelState 会**无条件**
					// reqCancel()（释放资源），而本派发发生在 teardown **之后** ⇒ reqCtx
					// 必然已 Done ⇒ select 的「发送」与「ctx.Done」同时就绪 ⇒ Go 随机选 ⇒
					// **AskUser 面板随机不弹**（用户 2026-09-17：「前端完全不弹窗」；日志
					// 实证 "Context cancelled, dropping WaitingUser response"，且该次连
					// ask_question 都没落库 ⇒ 刷新也恢复不了）。见 dispatchWaitingUser 注释 +
					// TestWaitingUserDispatchMustNotUseRequestCtx 回归守卫。
					a.dispatchWaitingUser(ctx, busMsg)
				} else if err := a.sendMessage(msg.Channel, msg.ChatID, response.Content, response.Metadata); err != nil {
					log.Ctx(ctx).WithError(err).Warn("Failed to dispatch response via sendMessage")
				}
			}

			// 更新最后活跃的 senderID
			lastSenderID = msg.SenderID

			// 处理完成后，如果启用了 idle timeout 且用户有 docker 沙箱，设置 timer
			// Remote sandbox 连接应保持常驻，不做 idle 清理
			if a.sandboxIdleTimeout > 0 && lastSenderID != "" {
				// Skip idle cleanup for remote sandbox — the runner connection should be persistent
				if !a.isRemoteUser(sessionaddr.Key(msg.Channel, msg.ChatID)) {
					senderToClose := lastSenderID
					idleTimer = time.AfterFunc(a.sandboxIdleTimeout, func() {
						if err := a.sandbox.CloseForUser(senderToClose); err != nil {
							log.WithError(err).Warnf("Idle sandbox cleanup failed for user %s", senderToClose)
						} else {
							log.Infof("Idle sandbox cleaned up for user %s (timeout: %s)", senderToClose, a.sandboxIdleTimeout)
						}
					})
				}
			}

			// Turn done — response sent, safe to drain bg notifications.
			// This is the CRITICAL ordering: all response sends happen BEFORE this point,
			// so injectCLIUserMessage in drainAndProcessNotifications cannot race with
			// the turn's reply on asyncCh.
			//
			// WaitingUser: the turn is PAUSED (waiting for user input), not ended.
			// Keep busy=true so chatWorker doesn't drain notifications while the
			// AskUser panel is showing. The answer message will be dequeued next
			// and processed as a continuation of this turn.
			if response != nil && response.WaitingUser {
				// WaitingUser: the turn is PAUSED waiting for the user's answer —
				// the session is NOT iterating, so it is NOT busy (busy ⇔
				// iterating; waiting_input is surfaced from the pending prompt by
				// applyWebRunningStatus, not from ss.busy). The anti-drain
				// property is preserved by handleBgNotifySignal's pending check,
				// not by busy.
				ss.deliveryMu.Lock()
				ss.busy.Store(false)
				ss.deliveryMu.Unlock()
				return true
			}
			ss.clearDrainedThisRun()
			ss.deliveryMu.Lock()
			ss.busy.Store(false)
			ss.deliveryMu.Unlock()
			a.drainAndProcessNotifications(chatKey)
			return true
		}()
		if !keepRunning {
			return
		}
	}
}

// isWaitingUserPause 判定收尾时是否应把本轮视为「暂停等用户回答」（而非结束）。
//
// true  ⇒ **不发** session(idle)，保留进度快照（AskUser 问句还在等回答）；
// false ⇒ 正常收尾。
//
// ⛔ 2026-11-04 P0（用户实测：取消 goal / 取消 AskUser 后前端永久卡 busy）：
// 被 /cancel 的轮次里 response 仍可能带着 AskUser 的 WaitingUser=true，
// 旧判据据此跳过了 session(idle)，而 engine 的 progressFinalizer 又因
// s.waitingUser 吞掉 PhaseDone ⇒ 前端收不到任何「本轮结束」信号，永久 typing。
// **取消 ≠ 暂停**：取消必须收尾。
func isWaitingUserPause(response *channel.OutboundMsg, wasCancelled bool) bool {
	if wasCancelled {
		return false
	}
	return response != nil && response.WaitingUser
}

// processMessage 处理单条入站消息

func (a *Agent) processMessage(ctx context.Context, msg bus.InboundMessage) (*channel.OutboundMsg, error) {
	// 使用消息携带的 requestID（在渠道收到消息时生成），如果没有则生成新的
	reqID := msg.RequestID
	if reqID == "" {
		reqID = log.NewRequestID()
	}
	ctx = log.WithRequestID(ctx, reqID)

	// 注入 senderID 到 context，用于 per-user human block（Letta 模式）
	// Recall/Memorize 会通过 letta.GetUserID(ctx) 获取 userID
	ctx = letta.WithUserID(ctx, msg.SenderID)

	// Resolve all user-related components ONCE at the entry point.
	// Everything downstream reads UserContext from ctx — no direct access
	// to LLMFactory/IdentityResolver/SettingsService anywhere in the agent loop.
	userCtx := a.ResolveUserContext(msg.Channel, msg.ChatID, msg.SenderID, msg.Metadata)
	ctx = WithUserContext(ctx, userCtx)

	// 重启恢复（2026-10-21）：把本会话在重启前存在的整棵子代理树重建回内存，
	// 让 SendMessage/SubAgent send 重新可寻址。幂等（已在内存的跳过）、深度受限、
	// 单个失败不影响本次消息处理。
	a.restoreInteractiveTree(ctx, msg.Channel, msg.ChatID, 0)

	preview := msg.Content
	if r := []rune(preview); len(r) > 80 {
		preview = string(r[:80]) + "..."
	}
	log.Ctx(ctx).WithFields(log.Fields{
		"channel": msg.Channel,
		"sender":  msg.SenderID,
	}).Infof("Processing: %s", preview)

	// 将 Media 文件引用附加到消息内容中
	if len(msg.Media) > 0 {
		var ref strings.Builder
		ref.WriteString("\n\n[Attached files]")
		for _, f := range msg.Media {
			ref.WriteString("\n- ")
			ref.WriteString(f)
		}
		msg.Content += ref.String()
	}

	// 初始化 session 消息跟踪：清除旧的已发消息 ID，记录入站消息 ID 用于首条回复
	key := qualifyChatID(msg.Channel, msg.ChatID)
	a.resetSessionState(key)
	if msg.Metadata != nil && msg.Metadata["message_id"] != "" {
		a.sessionReplyTo.Store(key, msg.Metadata["message_id"])
	} else {
		a.sessionReplyTo.Delete(key)
	}

	// Multi-user removal: there is exactly one operator. Sessions are created
	// without an owner claim (the tenants.owner_user_id column and the
	// cross-user ErrTenantOwnerConflict check are gone); memory is scoped to
	// the single operator identity inside GetOrCreateSession.
	tenantSession, err := a.multiSession.GetOrCreateSession(msg.Channel, msg.ChatID)
	if err != nil {
		return nil, fmt.Errorf("get/create tenant session: %w", err)
	}

	// Set tenant-scoped stores for this request.
	// MaskStore 不再在此切换租户：per-tenant 实例由 maskStoreFor(tenantID) 惰性
	// 创建（engine 装配 RunConfig.MaskStore 时解析），运行中租户目录不可变，
	// 消除共享单例 SetTenantID 的跨租户竞态（A 的 Mask 落进 B 的目录）。
	tenantID := tenantSession.TenantID()
	if a.pluginMgr != nil {
		a.pluginMgr.RefreshTenantID(tenantID)
		// Wire plugin tools for this tenant if not already done
		if !a.pluginMgr.IsTenantWired(tenantID) {
			if err := plugin.WirePluginToolsForTenant(a.pluginMgr, a.tools, tenantID); err != nil {
				log.Ctx(ctx).WithError(err).WithField("tenant_id", tenantID).Warn("Failed to wire plugin tools for tenant")
			} else {
				a.pluginMgr.MarkTenantWired(tenantID)
			}
		}
	}

	// Ensure per-session checkpoint store exists and is wired to CLI channel.
	// File snapshots are persisted to ~/.xbot/checkpoints/{sessionKey}/changes.jsonl
	// and used by /rewind to restore files to their pre-edit state.
	a.ensureCheckpointStore(ctx, key, msg.Channel, msg.ChatID)

	// 缓存消息到聊天历史（用于 ChatHistory 工具查询）
	a.chatHistory.Add(msg.Channel, msg.ChatID, msg.SenderID, msg.Content)
	log.Ctx(ctx).WithFields(log.Fields{
		"channel": msg.Channel,
		"chat_id": msg.ChatID,
		"sender":  msg.SenderID,
	}).Debug("Message cached to chat history")

	// 指令匹配：通过 CommandRegistry 统一分发
	if cmd := a.commands.Match(msg.Content); cmd != nil {
		log.Ctx(ctx).WithFields(log.Fields{
			"channel": msg.Channel,
			"command": cmd.Name(),
		}).Info("Command matched")
		// Admin gate: management commands (subscriptions/settings/plugins are
		// GLOBAL post-multi-user-removal) only the operator may execute —
		// non-admin channel users (feishu group members not in agent.admins)
		// get rejected before Execute.
		if commandRequiresAdmin(cmd) && !a.isAdminSender(msg.Channel, msg.SenderID) {
			log.Ctx(ctx).WithFields(log.Fields{
				"channel": msg.Channel,
				"sender":  msg.SenderID,
				"command": cmd.Name(),
			}).Warn("Command rejected: admin-only command from non-admin sender")
			return &channel.OutboundMsg{
				Channel: msg.Channel, ChatID: msg.ChatID,
				Content:  "⛔ 该命令仅操作员可用（管理类命令，多用户系统已移除后配置全局共享）",
				Metadata: markCommandReply(nil),
			}, nil
		}
		out, err := cmd.Execute(ctx, a, msg)
		if err != nil {
			return nil, err
		}
		// goal_start sentinel: /goal command set a goal and wants to
		// fall through to Run() with the objective as the user message.
		if out != nil && out.Metadata != nil && out.Metadata["goal_start"] != "" {
			msg.Content = out.Metadata["goal_start"]
			// Push a progress event carrying the goal so the frontend can
			// display the GoalBanner immediately (before the first Run
			// iteration's refreshStructuredTodos).
			a.emitGoalProgress(msg.Channel, msg.ChatID)
			// fall through to Run
		} else {
			// 命令回复：显式标记为 turn-less standalone（见 sendCommandReply 注释）
			if out != nil {
				out.Metadata = markCommandReply(out.Metadata)
			}
			// 命令是 turn-less 的（这里直接 return，从不进入 Run 循环），而 goal 的
			// 「干到完为止」续跑只存在于 Run 内部（PreTurnEnd 钩子 → maybeContinueTurn）。
			// 有 active goal 时执行任何命令（/compress、/settings…）都会把会话留在
			// idle，用户看到「活儿干到一半就停了」——2026-10-21 用户亲报「压缩后会话
			// 没自动继续」。把控制权交还给 Run：注入一个 resume turn（与 /continue
			// 同一机制，空 user 消息，DB 已有锚点）。
			a.resumeRunAfterCommand(msg.Channel, msg.ChatID, msg.SenderID)
			return out, nil
		}
	}

	// 处理卡片响应（按钮点击、表单提交）
	if msg.Metadata != nil && msg.Metadata["card_response"] == "true" {
		return a.handleCardResponse(ctx, msg, tenantSession)
	}

	// Channel-capability check: does this channel need text-based ack/progress?
	// (Feishu does; Web/CLI have structured progress via SendProgress events.)
	// Per-message opt-out via ReplyPolicyOptional (e.g. Feishu @all).
	preReplyNotify := a.wantsPreReplyNotify(msg.Channel) && bus.ShouldPreReplyNotify(msg.Metadata)
	replyPolicy := bus.InboundReplyPolicy(msg.Metadata)

	// 立即发送随机确认回复
	if preReplyNotify {
		a.sendAck(msg.Channel, msg.ChatID)
	}

	// 构建 LLM 消息（注入长期记忆、skills）
	messages, err := a.buildPrompt(ctx, msg, tenantSession)
	if err != nil {
		return nil, err
	}

	// AskUser 回答：记录 Q&A + 清理 pending + 持久化回答为正常 user 消息。
	askUserAnswered := msg.Metadata != nil && msg.Metadata["ask_user_answered"] == "true"
	if askUserAnswered {
		// Append the answer (control record) AND the answer user row in ONE
		// atomic transaction — crash between the two separate writes would
		// leave an ask_answer control without a user anchor (broken history).
		// The user row is a NORMAL user message bound to this turn so the web
		// history has a real "user replied" row (turn anchor for the iterations
		// that follow). Non-display-only: GetHistory/Replay excludes display_only
		// rows, so the frontend would never see it and the order would break.
		answerHistoryID, askErr := func() (int64, error) {
			if tidStr := msg.Metadata["turn_id"]; tidStr != "" {
				if tid, err := strconv.ParseUint(tidStr, 10, 64); err == nil && tid > 0 {
					answerMsg := llm.NewUserMessage(msg.Content)
					answerMsg.TurnID = tid
					return tenantSession.AppendAskAnswerWithUserMessage(msg.Content, answerMsg)
				}
			}
			return tenantSession.AppendAskAnswer(msg.Content)
		}()
		if askErr != nil {
			return nil, fmt.Errorf("append AskUser answer: %w", askErr)
		}
		_ = answerHistoryID
		// The ask_answer record is now durably persisted — only NOW is the
		// prompt truly resolved. Clear memory + broadcast ask_user_resolved
		// ("answered") so every client drops its cached prompt copy.
		a.resolvePendingAskUser(msg.Channel, msg.ChatID, "answered")
		// Remove last user message appended by Assemble
		if len(messages) > 0 && messages[len(messages)-1].Role == "user" {
			messages = messages[:len(messages)-1]
		}
		// Replace the most recent AskUser tool message content with the user's
		// answer so THIS turn's LLM context contains the answer — the model
		// cannot see the persisted answer user message in the current prompt.
		// (Without this the model keeps seeing "Asked N question(s)" and has
		// no idea the user answered.)
		foundAskUserTool := false
		for i := len(messages) - 1; i >= 0; i-- {
			if messages[i].Role != "tool" {
				continue
			}
			if messages[i].ToolName != "AskUser" {
				continue
			}
			messages[i].Content = msg.Content
			foundAskUserTool = true
			break
		}
		if !foundAskUserTool {
			log.Ctx(ctx).Warn("AskUser answer received but no matching AskUser tool message found in prompt history")
		}
	}

	// Resume turn: the user message is already in the DB (eager-saved before
	// the original Run() started). InjectInboundResume sends an empty message
	// with resume_turn metadata — Assemble skips appending a user message
	// entirely (UserMessage is empty), so no duplicate to remove.
	//
	// structured_delivery: an answer/decision/text was already persisted as a
	// structured row by the API before delivery. The turn must not persist a
	// second user row for it — same skip semantics as resume_turn (empty content).
	// structured_delivery only skips eager-save when Content == "" (caller
	// already persisted the structured row to session_messages). When Content
	// is non-empty (e.g. recoverPendingMailbox or fallback inline delivery),
	// persist it normally and ack mailbox_id after durable commit.
	resumeTurn := msg.Metadata != nil &&
		(msg.Metadata["resume_turn"] == "true" ||
			(msg.Metadata["structured_delivery"] == "true" && strings.TrimSpace(msg.Content) == ""))

	// 运行 Agent 循环（统一 Run）
	// Eager-save user message BEFORE Run() so incrementally persisted assistant/tool
	// messages appear after it in the DB. GetHistory uses user messages as turn boundaries.
	// Skip for resume (already in DB) and AskUser (not a new user message).
	if !askUserAnswered && !resumeTurn && (msg.Metadata == nil || msg.Metadata["user_msg_eager_saved"] != "true") {
		userMsg := llm.NewUserMessage(msg.Content)
		if msg.Metadata != nil {
			userMsg.RecordData = msg.Metadata[bgNotificationPayloadMetadataKey]
		}
		if !msg.Time.IsZero() {
			userMsg.Timestamp = msg.Time
		}
		// INVARIANT: every persisted user message MUST carry a non-zero
		// turn_id. admitToMsgCh allocates it at queue-admission time for all
		// messages that reach processMessage (incl. bg notifications, which
		// route through the same queue). A missing/zero turn_id here is an
		// upstream bug — persisting an unbound user row breaks turn
		// association and made the frontend render replies above the user
		// message. FAIL FAST (panic) instead of writing the row.
		tid, perr := strconv.ParseUint(msg.Metadata["turn_id"], 10, 64)
		if perr != nil || tid == 0 {
			panic(fmt.Sprintf(
				"agent: INVARIANT VIOLATION — user message has no turn_id (channel=%s chat=%s content=%.80q askUserAnswered=%v resumeTurn=%v)",
				msg.Channel, msg.ChatID, msg.Content, askUserAnswered, resumeTurn,
			))
		}
		userMsg.TurnID = tid
		historyID, err := tenantSession.AppendMessage(userMsg)
		if err != nil {
			return nil, fmt.Errorf("eager-save user message: %w", err)
		}
		// Durable at-least-once mailbox ACK: only mark the mailbox row acked
		// AFTER its content is safely committed to session_messages.
		if msg.Metadata != nil && msg.Metadata["mailbox_id"] != "" {
			if mbID, parseErr := strconv.ParseInt(msg.Metadata["mailbox_id"], 10, 64); parseErr == nil && mbID > 0 {
				a.ackMailboxIDs(mbID)
			}
		}
		if len(messages) > 0 && messages[len(messages)-1].Role == "user" {
			messages[len(messages)-1].ID = historyID
			if userMsg.RecordData != "" {
				messages[len(messages)-1].RecordData = userMsg.RecordData
			}
		}
		// The user actually sent something → this is the ONE place that moves a
		// session's last_active_at.
		//
		// It must NOT happen on reads. Regression (2026-09-11): the web
		// /api/history endpoint and the get_history RPC both called
		// TouchTenantID, so merely opening/refreshing the web UI re-stamped
		// every session it displayed. After a laptop slept overnight, all of
		// yesterday's sessions showed up as "active today" (the sidebar groups
		// sessions into TODAY/YESTERDAY from this column).
		if ms := a.MultiSession(); ms != nil && ms.Store() != nil {
			if terr := ms.Store().Tenant().TouchTenantID(msg.Channel, msg.ChatID); terr != nil {
				log.WithError(terr).Warn("failed to update tenant last_active_at on user message")
			}
		}
	}

	cfg := a.buildMainRunConfig(ctx, msg, messages, tenantSession, preReplyNotify)
	// 恢复 token 计数，优先从 session_messages.context_tokens 读取精确值。
	// tenant_state 可能被旧版 DetectTruncation 的估算值污染，context_tokens 永远是 API 精确值。
	if extras := cfg.ToolContextExtras; extras != nil && extras.TenantID != 0 {
		if lastCtx, err := tenantSession.GetLastContextTokens(); err == nil && lastCtx > 0 {
			cfg.LastPromptTokens = lastCtx
			cfg.LastCompletionTokens = 0
		} else if extras.MemorySvc != nil {
			if pt, ct, err := extras.MemorySvc.GetTokenState(ctx, extras.TenantID); err == nil && pt > 0 {
				cfg.LastPromptTokens = pt
				cfg.LastCompletionTokens = ct
			}
		}
	}
	// Inject running background task IDs into the last user message so the LLM
	// is aware of active tasks and doesn't try to restart them.
	// injectSystemNotes modifies the messages slice in-place (appends to last user message),
	// so the return value is intentionally discarded.
	_ = a.injectSystemNotes(messages, msg.Channel, msg.ChatID)

	// Wire drain callback so Run loop can inject bg notifications as tool messages.
	// Only return notifications matching THIS session's key. Other sessions' notifications
	// are put back into the pending list to prevent cross-session contamination.
	currentSessionKey := qualifyChatID(msg.Channel, msg.ChatID)
	cfg.DrainBgNotifications = a.wireBgNotificationDrain(currentSessionKey)
	cfg.AcknowledgeBgNotifications = a.wireBgNotificationAcknowledge(currentSessionKey)

	// Emit SessionStart event (notification, non-blocking)
	if a.hookManager != nil {
		memoryProvider := ""
		if cfg.Memory != nil {
			memoryProvider = fmt.Sprintf("%T", cfg.Memory)
		}
		emitHookNotification(ctx, a.hookManager, &hooks.SessionStartEvent{
			BasePayload: hooks.BasePayload{
				SessionID: msg.ChatID, Channel: msg.Channel,
				SenderID: msg.SenderID, ChatID: msg.ChatID,
			},
			Source:         msg.Channel,
			Model:          cfg.Model,
			MemoryProvider: memoryProvider,
		})
	}

	// Emit SessionEnd event on processMessage exit (notification, non-blocking)
	if a.hookManager != nil {
		defer func() {
			emitHookNotification(ctx, a.hookManager, &hooks.SessionEndEvent{
				BasePayload: hooks.BasePayload{
					SessionID: msg.ChatID, Channel: msg.Channel,
					SenderID: msg.SenderID, ChatID: msg.ChatID,
				},
				Source: msg.Channel,
			})
		}()
	}

	// Cancel early-exit: if ctx was cancelled during setup (e.g. user pressed
	// Ctrl+C while buildPrompt/buildMainRunConfig was running), bail out now
	// instead of entering Run. This is especially important for the first
	// message in a session, where setup involves DB tenant creation, workspace
	// initialization, and MCP configuration — all synchronous and collectively
	// can take several seconds. Without this check, cancel during first-message
	// setup would silently wait until Run's first iteration to take effect.
	//
	// Delegate to handleCancelledRun so the [interrupted] message is persisted
	// with user_cancelled and progress_history — a bare OutboundMsg would leave
	// the frontend without user_cancelled and without a committed message.
	if ctx.Err() != nil {
		log.Ctx(ctx).Info("processMessage: ctx cancelled during setup, skipping Run")
		return a.handleCancelledRun(ctx, msg, &RunOutput{}, tenantSession)
	}

	// Capture a Git-shadow workspace snapshot before the turn starts so /rewind
	// can restore changes made by Shell, ApplyPatch, or FileReplace alike
	// without touching the repository's own .git directory.
	if cfg.TurnID > 0 && cfg.WorkingDir != "" && (cfg.SandboxMode == "" || cfg.SandboxMode == "none") {
		if raw, ok := a.checkpointStores.Load(key); ok {
			if store, ok := raw.(*tools.CheckpointStore); ok && store != nil {
				if err := store.CaptureTurn(int(cfg.TurnID), cfg.WorkingDir); err != nil {
					log.Ctx(ctx).WithError(err).Debug("checkpoint: git-shadow CaptureTurn skipped")
				}
			}
		}
	}

	out := Run(ctx, cfg)

	// Auto-memorize: lightweight incremental consolidation after each turn.
	// This enables cross-session memory WITHOUT requiring /new, WITHOUT burning
	// 3 LLM calls per turn (the old code called Memorize(ArchiveAll=true) after
	// EVERY turn — the root cause of "记忆整理太频繁" + "记忆膨胀").
	//
	// Providers implementing TurnConsolidator (xbot) get throttled incremental
	// extraction: new messages accumulate until a threshold, then one LLM call
	// extracts atomic memories. Providers without it (flat/letta) fall back to
	// the old full Memorize — unchanged behavior.
	if mem := tenantSession.Memory(); mem != nil && len(out.Messages) > 0 {
		lastConsolidated := tenantSession.LastConsolidated()
		log.Ctx(ctx).WithFields(log.Fields{
			"messages":          len(out.Messages),
			"provider":          mem.Name(),
			"last_consolidated": lastConsolidated,
		}).Info("Auto-memorize: starting incremental consolidation")
		if a.tryAddLifecycle() {
			go func(mem memory.MemoryProvider, sess *session.TenantSession, messages []llm.ChatMessage, chatID string, llmClient llm.LLM, model string, lastCons int) {
				defer a.lifecycleWG.Done()
				defer func() {
					if r := recover(); r != nil {
						log.WithField("chat_id", chatID).Errorf("Auto-memorize: recovered panic: %v", r)
					}
				}()

				// Cancel when the Agent is closed (lifecycleStopCh is closed by
				// Close()) so consolidation never touches a closed DB / released
				// LLM client. NOT derived from agentCtx — that is cancelled at the
				// end of every Run(), which would kill the consolidation before it
				// starts. The watch goroutine exits when either side fires.
				memCtx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if a.lifecycleStopCh != nil {
					go func() {
						select {
						case <-a.lifecycleStopCh:
							cancel()
						case <-memCtx.Done():
						}
					}()
				}

				// Shallow-copy the slice: out.Messages' backing array is shared with
				// the caller, and ConsolidateTurn may mutate elements in place.
				messagesCopy := make([]llm.ChatMessage, len(messages))
				copy(messagesCopy, messages)

				input := memory.MemorizeInput{
					Messages:         messagesCopy,
					LastConsolidated: lastCons,
					LLMClient:        llmClient,
					Model:            model,
					ArchiveAll:       false, // incremental — never full archive per turn
					// SessionID: auto-extracted memories carry the session's own
					// source_session (scope='session') so they only ever inject into
					// THIS session's Recall — never other sessions'.
					SessionID: chatID,
				}

				var result memory.MemorizeResult
				var err error
				if tc, ok := mem.(memory.TurnConsolidator); ok {
					result, err = tc.ConsolidateTurn(memCtx, input)
				} else {
					// Legacy provider: full Memorize (ArchiveAll forced true so
					// flat/letta actually do something — their Memorize no-ops when
					// ArchiveAll=false).
					input.ArchiveAll = true
					result, err = mem.Memorize(memCtx, input)
				}
				if err != nil {
					log.WithError(err).WithField("chat_id", chatID).Warn("Auto-memorize: consolidation failed")
					return
				}
				// Advance the persisted consolidation watermark so subsequent turns
				// only process newly added messages instead of re-extracting from 0.
				if result.OK && result.NewLastConsolidated > lastCons && sess != nil {
					if err := sess.SetLastConsolidated(result.NewLastConsolidated); err != nil {
						log.WithError(err).WithField("chat_id", chatID).Warn("Auto-memorize: failed to persist last_consolidated watermark")
					}
				}
				log.WithFields(log.Fields{
					"chat_id":               chatID,
					"ok":                    result.OK,
					"new_last_consolidated": result.NewLastConsolidated,
				}).Info("Auto-memorize: consolidation completed")
			}(mem, tenantSession, out.Messages, msg.ChatID, cfg.LLMClient, cfg.Model, lastConsolidated)
		}
	} else if mem != nil && len(out.Messages) == 0 {
		log.Ctx(ctx).WithFields(log.Fields{
			"provider":  mem.Name(),
			"msg_count": len(out.Messages),
		}).Warn("Auto-memorize: skipped — out.Messages is empty (cfg.Memory may not have been set)")
	}

	// Save iteration history on cancellation, even if Run() returned nil error.
	// The context may have been cancelled after Run() finished its last iteration
	// but before it checked ctx.Done(). In that case out.Error is nil but the
	// iteration snapshots are valid and should be persisted.
	cancelled := out.Error != nil && errors.Is(out.Error, context.Canceled)
	if !cancelled && ctx.Err() == context.Canceled {
		cancelled = true
	}
	if cancelled {
		return a.handleCancelledRun(ctx, msg, out, tenantSession)
	}
	if out.Error != nil {
		return nil, out.Error
	}

	return a.handleRunOutput(ctx, msg, out, tenantSession, replyPolicy)
}

// buildPrompt 构建完整的 LLM 消息列表（共用逻辑：processMessage 和 handlePromptQuery 都调用）。
// 使用 Agent 持有的 pipeline 实例，通过 MessageContext.Extra 传递动态数据。
// fillAssistantContentFromIterations 恢复每个 turn 的**最终回复文本**
// （LLM 上下文构建用）。v55+ 数据模型：assistant 回复不写 session_messages.content
// （msg 是 iter 组成的集合），回复文本在 iteration_history 的最终迭代。
//
// ⛔ 只补该 turn 的**最后一条消息**（= handleRunOutput 写入的最终回复占位行，
// content 被刻意清空，且它是该 turn 的收尾行）—— 这是唯一一个"content 空但
// 本该有文本"的 assistant 消息。中间迭代的 assistant 消息 content 为空是
// **模型真实输出**（只调工具 / 只思考，没有正文），是忠实数据，必须保持空：
// 拿「该 turn 最后一个迭代的 content」去填它们，等于把该 turn 的最终回复复制
// 进每一条空消息 ⇒ ① LLM 上下文暴涨（2026-09-24 事故：tenant 229007 turn 48
// 有 88 条无正文迭代，turn 49 首个请求 prompt_chars 432,095 → 801,870，
// ~110k token 全是同一段回复的副本，且前缀缓存整段失效）；② 模型看到自己的
// 历史里塞满了同一段话，紧接着新 user 消息 ⇒ 新 turn 复读上一 turn 的回复
// （用户报告「上一个迭代结束的 Content 在下一个 turn 的某一个迭代中莫名其妙
// 重复一次」，DB 实证 turn 48 最终迭代 == turn 49 第 2 迭代，byte-identical）。
func (a *Agent) fillAssistantContentFromIterations(msgs []llm.ChatMessage, tenantSession *session.TenantSession) {
	// 收集每个 turn 的收尾 assistant 行 → turn id。
	finalReply := make(map[int]uint64) // msgs 下标 → turn id
	var turnIDs []uint64
	seen := make(map[uint64]bool)
	for i := range msgs {
		if msgs[i].TurnID == 0 {
			continue
		}
		// 只看该 turn 的最后一条消息（后面还有同 turn 的消息 ⇒ 不是收尾行）。
		if i+1 < len(msgs) && msgs[i+1].TurnID == msgs[i].TurnID {
			continue
		}
		m := msgs[i]
		// 收尾行必须是「无正文、无 tool_calls 的 assistant」：
		// - 有 tool_calls / 有正文 ⇒ 是迭代行或 [interrupted]，各自有自己的文本
		// - 最后一条是 tool 行 ⇒ 该 turn 还没写回复占位行（进行中 / 工具收尾）
		if m.Role != "assistant" || m.Content != "" || len(m.ToolCalls) != 0 {
			continue
		}
		finalReply[i] = m.TurnID
		if !seen[m.TurnID] {
			seen[m.TurnID] = true
			turnIDs = append(turnIDs, m.TurnID)
		}
	}
	if len(turnIDs) == 0 {
		return
	}
	recs, err := tenantSession.GetIterationHistoryByTurns(turnIDs)
	if err != nil {
		return // 补充失败：保持 content 空（前端/CLI 从迭代取）
	}
	for i, turnID := range finalReply {
		iterRecs, ok := recs[turnID]
		if !ok || len(iterRecs) == 0 {
			continue
		}
		// 最终迭代的 content 就是该 turn 的回复文本（最后回复 = 最终 iter）
		last := iterRecs[len(iterRecs)-1]
		if last.Content != "" {
			msgs[i].Content = last.Content
		}
	}
}

func (a *Agent) buildPrompt(ctx context.Context, msg bus.InboundMessage, tenantSession *session.TenantSession) ([]llm.ChatMessage, error) {
	userCtx := UserContextFromContext(ctx)

	history, err := tenantSession.GetMessages()
	if err != nil {
		return nil, fmt.Errorf("replay session history: %w", err)
	}
	// v55+ 数据模型：assistant 回复不再写 session_messages.content（msg 是
	// iter 组成的集合，content 是历史遗留字段）。回复文本在 iteration_history
	// 的最终迭代 —— LLM 上下文构建时从迭代取（迭代 content 是权威数据源，
	// 没有才 fallback 到 msg.content，即旧数据不受影响）。
	a.fillAssistantContentFromIterations(history, tenantSession)
	sessKey := qualifyChatID(msg.Channel, msg.ChatID)
	sbUID := sandboxUserID(msg)
	workspaceRoot := a.workspaceRoot(sbUID)
	// Fixup: strip trailing unpaired tool_calls left by a cancelled Run.
	// Both Anthropic and OpenAI APIs reject requests with unpaired tool_calls.
	history = llm.SanitizeMessages(history)
	// Upload image references stored in TOOL messages (user interjection,
	// synthetic pair) never pass through the multimodal layer, so a raw
	// "/api/files/download?key=…" reference would reach the model with no host to
	// resolve it. Rewrite them to local-path captions at load time too — content
	// persisted before this contract existed is still in the DB
	// (P0 user report 2026-11-27).
	localizeUploadRefsInToolMessages(history)
	if err := a.ensureWorkspace(ctx, workspaceRoot, sessKey); err != nil {
		return nil, fmt.Errorf("create user workspace: %w", err)
	}
	newTools, err := a.multiSession.ConfigureSessionMCP(msg.Channel, msg.ChatID, msg.SenderID, a.workDir)
	if err != nil {
		log.Ctx(ctx).WithError(err).Warn("Failed to configure session MCP scope")
	}
	if len(newTools) > 0 {
		log.Ctx(ctx).WithField("tools", len(newTools)).Info("New personal MCP tools configured")
	}

	promptWorkDir := a.workDir
	if ws := a.remoteWorkspace(sessionaddr.Key(msg.Channel, msg.ChatID)); ws != "" {
		promptWorkDir = ws
	}

	cwd := tenantSession.GetCurrentDir()
	// 持久化 CWD 已失效（目录被删/移走/回收）⇒ 复位到 workspaceRoot。
	// 不做这一步，该会话每一次 Shell 都会硬失败（issue #457 的症状），agent 连
	// pwd/ls 都跑不了。判据只看"目录是否真的存在"，与任何具体工具无关。
	// 仅对宿主可见路径生效：沙箱会话的 CWD 是沙箱内路径，宿主看不到。
	if a.cwdIsHostPath(sessKey) {
		cwd = resetStaleCWD(tenantSession, sessKey, workspaceRoot)
	}

	mc := NewMessageContext(
		letta.WithUserID(ctx, msg.SenderID),
		msg.Content,
		history,
		msg.Channel,
		promptWorkDir,
		msg.SenderName,
		msg.SenderID,
		msg.ChatID,
	)
	mc.MessageTime = msg.Time

	// Resume turn: skip user message synthesis (already in DB history).
	// Note: when structured_delivery falls back to inline delivery after a DB
	// persist failure, msg.Content is non-empty and must NOT be dropped.
	if msg.Metadata != nil && (msg.Metadata["resume_turn"] == "true" || (msg.Metadata["structured_delivery"] == "true" && msg.Content == "")) {
		mc.ResumeTurn = true
		// Strip trailing "[interrupted]" assistant placeholder(s) left by a prior
		// cancelled turn so the resumed LLM request ends cleanly on a user/tool
		// message instead of an assistant turn (which Anthropic/DeepSeek reject
		// or treat as assistant prefill).
		mc.History = trimTrailingInterruptedAssistants(mc.History)
	}

	// 注入当前工作目录（CWD）到 prompt
	// sandbox 模式下 CWD 已经是 sandbox 内路径，无 cd 时默认为 promptWorkDir
	mc.CWD = cwd
	mc.XbotHome = a.xbotHome
	if mc.CWD == "" {
		log.WithFields(log.Fields{
			"channel":      msg.Channel,
			"chat_id":      msg.ChatID,
			"fallback_dir": promptWorkDir,
		}).Debug("Session CWD empty, using promptWorkDir fallback")
		mc.CWD = promptWorkDir
	}

	// Determine projectDir for project-local skill/agent scanning
	projectDir := cwd // use session CWD as project root
	if projectDir == "" {
		projectDir = promptWorkDir
	}

	if a.tools == nil || !a.tools.IsDisabled("Skill") {
		mc.SetExtra(ExtraKeySkillsCatalog, a.skills.GetSkillsCatalog(ctx, msg.SenderID, projectDir))
	}
	if a.tools == nil || !a.tools.IsDisabled("SubAgent") {
		mc.SetExtra(ExtraKeyAgentsCatalog, a.agents.GetAgentsCatalog(ctx, msg.SenderID, projectDir))
	}
	if a.tools != nil && a.tools.IsDisabled("memory_search") && a.tools.IsDisabled("memory_add") {
		mc.SetExtra(ExtraKeyDisableMemoryPrompt, true)
	} else {
		mc.SetExtra(ExtraKeyMemoryProvider, tenantSession.Memory())
	}
	permUsers := userCtx.PermUsers
	mc.SetExtra(ExtraKeyPermUsers, permUsers)
	mc.Ctx = withPermControlEnabled(mc.Ctx, IsPermControlEnabled(permUsers))

	mc.SetExtra(ExtraKeyTenantID, tenantSession.TenantID())

	// Session name for rename hint (only injected on first user message)
	_, sessionName := cli.ParseChatID(msg.ChatID)
	if a.multiSession != nil && a.multiSession.Store() != nil {
		if label, err := a.multiSession.Store().Tenant().GetChatLabel(msg.Channel, msg.ChatID); err == nil && label != "" {
			sessionName = label
		}
	}
	mc.SetExtra(ExtraKeySessionName, sessionName)

	return a.pipeline.Run(mc), nil
}

// summarizeRetryError 将 LLM 错误简化为用户友好的描述。
func summarizeRetryError(err error) string {
	if err == nil {
		return "未知错误"
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "TLS handshake timeout"):
		return "网络超时"
	case strings.Contains(msg, "connection refused"):
		return "连接被拒绝"
	case strings.Contains(msg, "429") || strings.Contains(msg, "rate limit"):
		return "请求限流"
	case strings.Contains(msg, "502") || strings.Contains(msg, "503"):
		return "服务暂时不可用"
	case strings.Contains(msg, "500") || strings.Contains(msg, "504"):
		return "服务端错误"
	case strings.Contains(msg, "stream ended without finish_reason") ||
		strings.Contains(msg, "unexpected EOF"):
		return "流式响应被截断"
	default:
		var netErr net.Error
		if errors.As(err, &netErr) {
			if netErr.Timeout() {
				return "网络超时"
			}
			return "网络错误"
		}
		return "临时错误"
	}
}

// runLoop 执行 Agent 迭代循环（LLM -> 工具调用 -> LLM ...）
// autoNotify 为 true 时，累积显示模型中间内容和工具调用状态，实时更新同一条消息
// tenantSession 用于自动压缩后持久化压缩结果（可传 nil）

// RegisterTool registers a tool to the agent's tool registry.
// This is useful for dynamically adding tools after agent creation.
func (a *Agent) RegisterTool(tool tools.Tool) {
	a.tools.Register(tool)
	log.WithField("tool", tool.Name()).Info("Tool registered")
}

func (a *Agent) RegisterCoreTool(tool tools.Tool) {
	a.tools.RegisterCore(tool)
	log.WithField("tool", tool.Name()).Info("Tool registered")
}

// RegisterToolForChannel registers a channel-scoped tool.
// The tool is only visible in sessions of the specified channel.
func (a *Agent) RegisterToolForChannel(channel string, tool tools.Tool) {
	a.tools.RegisterForChannel(channel, tool)
	log.WithField("tool", tool.Name()).WithField("channel", channel).Info("Channel tool registered")
}

// ToolSetting describes one built-in tool for the Settings → Tools panel.
type ToolSetting struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Enabled     bool   `json:"enabled"`
	// ServerName is non-empty for MCP tools: the MCP server that provides them
	// (used by the panel to group tools per server + offer a master switch).
	ServerName string `json:"server_name,omitempty"`
}

// ToolSettings lists every registered GLOBAL tool with its activation state.
// Only the global registry is listed: channel/runner/MCP tools are scoped
// resources, not built-in tools the operator activates/deactivates here.
// MCP tools carry their ServerName so the UI can group them per server.
func (a *Agent) ToolSettings() []ToolSetting {
	all := a.tools.List() // sorted by name (stable order for the UI)
	out := make([]ToolSetting, 0, len(all))
	for _, t := range all {
		out = append(out, ToolSetting{
			Name:        t.Name(),
			Description: t.Description(),
			Enabled:     !a.tools.IsDisabled(t.Name()),
			ServerName:  tools.MCPServerName(t),
		})
	}
	return out
}

// SetToolEnabled activates/deactivates one built-in tool at runtime and returns
// the resulting disabled set (the single persisted representation, stored in
// config.DisabledTools). Inactive tools are omitted from the LLM tool
// definitions and cannot be executed — see tools.Registry.SetDisabledTools.
func (a *Agent) SetToolEnabled(name string, enabled bool) ([]string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("tool name is required")
	}
	if _, ok := a.tools.GetRaw(name); !ok {
		return nil, fmt.Errorf("unknown built-in tool %q", name)
	}
	disabled := a.tools.DisabledTools() // sorted
	out := make([]string, 0, len(disabled)+1)
	found := false
	for _, n := range disabled {
		if n == name {
			found = true
			continue
		}
		out = append(out, n)
	}
	if !enabled && !found {
		out = append(out, name)
	}
	a.tools.SetDisabledTools(out)
	log.WithFields(log.Fields{"tool": name, "enabled": enabled}).Info("Tool activation changed")
	return out, nil
}

// SetDisabledTools replaces the inactive built-in tool set (startup + settings).
func (a *Agent) SetDisabledTools(names []string) {
	a.tools.SetDisabledTools(names)
}

// DisableTools unregisters the given GLOBAL tool blacklist. These tools become
// invisible AND unexecutable (AsDefinitions skips them, so the LLM never sees
// them; GetForSession returns not-found, so they can never run). Empty/unknown
// names are no-ops.
func (a *Agent) DisableTools(names []string) {
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		a.tools.Unregister(name)
		log.WithField("tool", name).Info("Tool disabled by blacklist")
	}
}

// Tools returns the agent's tool registry.
func (a *Agent) Tools() *tools.Registry {
	return a.tools
}

// ToolProviders returns the ordered tool providers.
func (a *Agent) ToolProviders() []tools.ToolProvider {
	return a.toolProviders
}

// ResolveTool looks up a tool by name across all tool providers in priority order.
// Returns nil, false if no provider has the tool.
func (a *Agent) ResolveTool(sessionKey string, tenantID int64, name string) (tools.Tool, bool) {
	for _, p := range a.toolProviders {
		if t, ok := p.GetTool(sessionKey, tenantID, name); ok {
			return t, true
		}
	}
	return nil, false
}

// getActiveTurnID returns the TurnID of the currently-processing turn for the
// given session key, or 0 if no turn is active (e.g. SubAgent, test).
func (a *Agent) getActiveTurnID(sessionKey string) uint64 {
	if state, ok := a.bgSessionStates.Load(sessionKey); ok {
		return state.(*bgSessionState).activeTurnID.Load()
	}
	return 0
}

// getActiveIteration returns the iteration number of the currently-processing
// iteration for the given session key, or 0 if no turn is active. Set by
// runState.beginIteration via cfg.OnIterationChange; read by stream callbacks
// to stamp iteration on stream_content events.
func (a *Agent) getActiveIteration(sessionKey string) int {
	if state, ok := a.bgSessionStates.Load(sessionKey); ok {
		return int(state.(*bgSessionState).activeIteration.Load())
	}
	return 0
}

// emitTurnStarted announces a new agent turn via the unified progress stream.
// This replaces the old InjectUserMessage side-channel: the notification user
// message is now delivered atomically with the TurnID through the same channel
// as all other progress events, eliminating cross-goroutine arrival-order races.
//
// trigger: "user" (user-typed), "notification" (bg task/cron), "resume".
// content: the user message text (non-empty only for notification/resume).
func (a *Agent) emitTurnStarted(msg bus.InboundMessage, turnID uint64) {
	progressKey := qualifyChatID(msg.Channel, msg.ChatID)

	// Clear iteration history from the previous turn. iterationHistories is
	// per-session (not per-turn) — without clearing, GetActiveProgress returns
	// old turn's iterations mixed with the new turn's, causing the frontend
	// to render duplicate iterations across turns (e.g. turn 27's iter 1-2
	// appearing inside turn 28's assistant message).
	// Skip for resume (InjectInboundResume) — it continues the same turn.
	//
	// Concurrency safety: emitTurnStarted is called from chatProcessLoop
	// (line 2901) BEFORE processMessage (line 2951). The previous turn's
	// Run() has already returned (chatProcessLoop is serial — it waits for
	// processMessage to complete before dequeuing the next message). No
	// concurrent snapshotCompletedIteration or attachIterationDelta can be
	// writing to iterationHistories at this point. GetActiveProgress (frontend
	// request) reads iterationHistories via sync.Map Load — it may observe
	// the Delete (empty result) but never a torn state (sync.Map operations
	// are atomic). The turn_started SSE event is emitted AFTER this Delete,
	// so the frontend's reload (triggered by turn_started) sees the clean
	// state.
	if msg.Metadata == nil || (msg.Metadata["resume_turn"] != "true" && msg.Metadata["structured_delivery"] != "true") {
		a.iterationHistories.Delete(progressKey)
		a.activeTurnCompactions.Delete(progressKey)
	}

	trigger := "user"
	// content carries the message text for triggers whose user row is NOT
	// rendered optimistically by the frontend: notifications (weak-network
	// turn_started-only path) and QUEUED user messages (the v3 staging-tray
	// design — a queued message is NOT in the message flow until it dequeues,
	// so turn_started.content is what materializes its user row). The CLI
	// ignores content for trigger=user (its user row is already displayed
	// locally by sendMessage) — carrying it is harmless there.
	content := msg.Content
	if content == "" && msg.Metadata != nil && msg.Metadata["structured_delivery"] == "true" {
		content = msg.Metadata[structuredDisplayContentKey]
	}
	if msg.Metadata != nil {
		if msg.Metadata[bgNotificationMetadataKey] == "true" {
			trigger = "notification"
		} else if msg.Metadata["resume_turn"] == "true" {
			trigger = "resume"
			content = "" // resume carries no user content (empty message)
		} else if msg.Metadata["ask_user_answered"] == "true" {
			// AskUser answer is a NEW turn (new turnID allocated by chatProcessLoop).
			// trigger="user" so the frontend does commitLiveProgressAndReset
			// (commits old turn's live content, resets store). Using "resume"
			// was wrong — it preserved old iterationHistory (resetStreamingState)
			// and lost the old turn's live content.
			trigger = "user"
		}
	}

	seqPtr := a.progressSeqFor(progressKey)
	seq := seqPtr.Add(1)

	var turnNotif *protocol.NotificationEnvelope
	if msg.Metadata != nil {
		if env, ok := protocol.ParseNotificationEnvelope(msg.Metadata[bgNotificationPayloadMetadataKey]); ok {
			turnNotif = env
		}
	}

	payload := &protocol.ProgressEvent{
		ChatID: progressKey,
		Phase:  "turn_started",
		Seq:    seq,
		TurnID: turnID,
		TurnStart: &protocol.TurnStartInfo{
			Trigger:      trigger,
			Content:      content,
			RequestID:    msg.RequestID,
			SenderName:   msg.SenderName,
			Notification: turnNotif,
		},
	}

	if a.channelRange != nil {
		a.channelRange(func(_ string, ch channel.Channel) bool {
			if sender, ok := ch.(channel.ProgressSender); ok {
				sender.SendProgress(msg.ChatID, cloneProgressEvent(payload))
			}
			return true
		})
	}

	// Store snapshot for mid-session reconnect.
	a.lastProgressSnapshot.Store(progressKey, payload)
}

// emitBuiltinProgress sends a progress event for builtin commands (/compress, /new)
// that bypass engine.Run. It follows the same channel-agnostic fan-out and
// snapshot contract as buildProgressEventHandler.
func (a *Agent) emitBuiltinProgress(chName, chatID string, phase ProgressPhase) {
	progressKey := qualifyChatID(chName, chatID)

	// Get or create per-chat seq counter. Start at 1 so the first event
	// is not discarded by the CLI's seq monotonic check (initial lastProgressSeq=0).
	seqPtr := a.progressSeqFor(progressKey)
	seq := seqPtr.Add(1)

	payload := &protocol.ProgressEvent{
		ChatID:    progressKey,
		Phase:     string(phase),
		Seq:       seq,
		TurnID:    a.getActiveTurnID(progressKey),
		Iteration: 0,
	}

	// Builtin commands use the same channel-agnostic fan-out contract as
	// engine progress. Channels are transports only.
	if a.channelRange != nil {
		a.channelRange(func(_ string, ch channel.Channel) bool {
			if sender, ok := ch.(channel.ProgressSender); ok {
				sender.SendProgress(chatID, cloneProgressEvent(payload))
			}
			return true
		})
	}

	// Store snapshot for mid-session reconnect
	a.lastProgressSnapshot.Store(progressKey, progressSnapshotWithoutHistory(payload))
	a.clearStreamState(progressKey)
}

// emitGoalProgress pushes a lightweight progress event carrying the current goal
// state. Called after /goal command or set_goal RPC so the frontend can display
// the GoalBanner immediately — before the first Run iteration's
// refreshStructuredTodos injects goal into normal progress events.
func (a *Agent) emitGoalProgress(chName, chatID string) {
	if a.goalManager == nil {
		return
	}
	progressKey := qualifyChatID(chName, chatID)
	goal := a.goalManager.GoalInfo(progressKey)
	if goal == nil {
		return
	}
	seqPtr := a.progressSeqFor(progressKey)
	seq := seqPtr.Add(1)
	payload := &protocol.ProgressEvent{
		ChatID:    progressKey,
		Phase:     "",
		Seq:       seq,
		TurnID:    a.getActiveTurnID(progressKey),
		Iteration: 0,
		Todos:     a.GetTodos(chName, chatID),
		Goal:      goal,
	}
	if a.channelRange != nil {
		a.channelRange(func(_ string, ch channel.Channel) bool {
			if sender, ok := ch.(channel.ProgressSender); ok {
				sender.SendProgress(chatID, cloneProgressEvent(payload))
			}
			return true
		})
	}
	// Update snapshot so GetActiveProgress also returns the goal.
	a.lastProgressSnapshot.Store(progressKey, progressSnapshotWithoutHistory(payload))
}

// emitBuiltinProgressDone sends a PhaseDone progress event and cleans up the snapshot.
// Must be called in a defer after emitBuiltinProgress to ensure the CLI ends the turn.
// tokenUsage is optional — when provided, it updates the CLI's context indicator bar.
// historyCompacted signals the CLI to rebuild messages from session storage after
// compression or session reset (same as the auto-compress path).
func (a *Agent) emitBuiltinProgressDone(chName, chatID string, tokenUsage *protocol.TokenUsage, historyCompacted bool) {
	progressKey := qualifyChatID(chName, chatID)

	seqPtr := a.progressSeqFor(progressKey)
	seq := seqPtr.Add(1)

	payload := &protocol.ProgressEvent{
		ChatID:           progressKey,
		Phase:            string(PhaseDone),
		Seq:              seq,
		TurnID:           a.getActiveTurnID(progressKey),
		TokenUsage:       tokenUsage,
		HistoryCompacted: historyCompacted,
	}

	if a.channelRange != nil {
		a.channelRange(func(_ string, ch channel.Channel) bool {
			if sender, ok := ch.(channel.ProgressSender); ok {
				sender.SendProgress(chatID, payload)
			}
			return true
		})
	}

	a.lastProgressSnapshot.Delete(progressKey)
	a.activeTurnCompactions.Delete(progressKey)
}

// 首次发送创建新消息（如有入站 message_id 则回复该消息），后续发送 Patch 更新同一条消息。
// 工具发送最终回复（如飞书卡片）时同样 Patch 更新，但标记 session 为"已完成"，后续调用自动跳过。
// sendMessage 向 IM 渠道发送消息。
// sendCommandReply sends a command's reply as a **turn-less standalone message**.
//
// Commands (bang `!cmd` / slash) are dispatched concurrently by the chatWorker and
// have NO turn (no turn_started, no turn_id by design). Marking the outbound with
// command_reply=true keeps sendMessage from falling back to getActiveTurnID — which
// would stamp the reply with whatever turn happens to be running in that session,
// making the frontend (M4 state machine) treat the command output as that turn's
// final reply (it then gets overwritten by the real reply and vanishes —
// user report: "!pwd 没有输出").
func (a *Agent) sendCommandReply(chName, chatID, content string, metadata map[string]string) error {
	if metadata == nil {
		metadata = make(map[string]string, 1)
	}
	metadata["command_reply"] = "true"
	return a.sendMessage(chName, chatID, content, metadata)
}

// markCommandReply returns metadata marking out as a command reply (turn-less
// standalone message) — for callers that build the OutboundMsg themselves.
func markCommandReply(metadata map[string]string) map[string]string {
	if metadata == nil {
		metadata = make(map[string]string, 1)
	}
	metadata["command_reply"] = "true"
	return metadata
}

// persistCommandRow 落库一行命令行（`!cmd` / slash 的输入或输出）。
//
// 命令不走 processMessage（无 turn、无 turn_started），此前**完全不落库** ⇒ 页面刷新
// （= 从 DB 重建渲染状态）后命令的输入与输出都消失（用户报告 2026-09-21）。现在按
// 「只给 UI 看」的语义落库：display_only=1 + record_type='command'（见
// storage.AppendCommandMessage）—— 展示回放包含、LLM 回放跳过，模型永远看不到。
//
// 失败只 Warn：命令本身已执行/已回复，展示层降级绝不能反过来影响功能。
func (a *Agent) persistCommandRow(channel, chatID, role, content string) {
	if a.multiSession == nil || content == "" {
		return
	}
	sess, err := a.multiSession.GetOrCreateSession(channel, chatID)
	if err != nil {
		log.WithFields(log.Fields{"channel": channel, "chat_id": chatID}).WithError(err).
			Warn("persistCommandRow: GetOrCreateSession failed (command row not persisted)")
		return
	}
	if _, err := sess.AppendCommandRow(role, content); err != nil {
		log.WithFields(log.Fields{"channel": channel, "chat_id": chatID, "role": role}).WithError(err).
			Warn("persistCommandRow: append failed (command row not persisted)")
	}
}

// outboundTurnID resolves the TurnID of a **turn-scoped** outbound message.
// ONE implementation for every path that puts a turn-scoped message on the
// wire — `sendMessage` and the callers that build `channel.OutboundMsg`
// themselves (cancel ack, final-reply/error fallbacks). Precedence:
//
//	① explicit > 0   — the caller already knows the turn (cancel ack's
//	                   cancelTurnID, card response's turn): authoritative even
//	                   after the turn ended and activeTurnID was cleared.
//	② meta["turn_id"] — RunConfig.TurnID, stamped by the normal reply path.
//	③ getActiveTurnID — callers without either (tool-initiated send mid-turn).
//	④ command_reply=true ⇒ **always 0**: commands are dispatched without a turn
//	   (no turn_started / turn_id), so falling back to getActiveTurnID would
//	   stamp the command output with whatever turn happens to be running — the
//	   frontend then commits it as that turn's final reply, which the real reply
//	   overwrites ⇒ command output silently vanishes ("!pwd 没有输出").
func (a *Agent) outboundTurnID(chName, chatID string, meta map[string]string, explicit uint64) uint64 {
	if explicit > 0 {
		return explicit
	}
	if meta != nil {
		if meta["command_reply"] == "true" {
			return 0
		}
		if tidStr := meta["turn_id"]; tidStr != "" {
			if tid, err := strconv.ParseUint(tidStr, 10, 64); err == nil && tid > 0 {
				return tid
			}
		}
	}
	return a.getActiveTurnID(qualifyChatID(chName, chatID))
}

// 通过 directSend 直连或 bus.Outbound 广播。
func (a *Agent) sendMessage(chName, chatID, content string, metadata ...map[string]string) error {
	key := qualifyChatID(chName, chatID)

	isCommandReply := len(metadata) > 0 && metadata[0]["command_reply"] == "true"

	// 工具已发送最终回复 → 跳过后续所有消息（进度更新、LLM 最终回复等），
	// 但并发命令的独立回执（command_reply=true）不受影响。
	if !isCommandReply {
		if _, sent := a.sessionFinalSent.Load(key); sent {
			return nil
		}
	}

	msg := channel.OutboundMsg{
		Channel: chName,
		ChatID:  chatID,
		Content: content,
	}
	if len(metadata) > 0 && metadata[0] != nil {
		msg.Metadata = metadata[0]
	}
	if msg.Metadata == nil {
		msg.Metadata = make(map[string]string)
	}

	// Stamp the TurnID so the frontend can associate this reply with the correct
	// user message. The rule lives in ONE place (`outboundTurnID`) so every
	// turn-scoped outbound path — sendMessage **and** the paths that build a
	// `channel.OutboundMsg` themselves (cancel ack / fallbacks) — cannot drift.
	msg.TurnID = a.outboundTurnID(chName, chatID, msg.Metadata, 0)

	isFinal := strings.HasPrefix(content, "__FEISHU_CARD__:")

	if a.directSend != nil {
		// Skip patch for messages that should not overwrite the streaming
		// message (e.g. cancel confirmations). These are sent as new messages.
		if msg.Metadata["no_patch"] != "true" {
			// Always include update_message_id for patch support.
			// For cards: feishu.go will attempt patch first; if cross-type conflict occurs,
			// it falls back to creating a new message and deleting the old progress message.
			if existingID, ok := a.sessionMsgIDs.Load(key); ok {
				if id, ok := existingID.(string); ok {
					msg.Metadata["update_message_id"] = id
				}
			}

			if replyTo, ok := a.sessionReplyTo.Load(key); ok {
				if id, ok := replyTo.(string); ok {
					msg.Metadata["message_id"] = id
				}
			}
		}

		log.WithField("send_channel", msg.Channel).
			WithField("send_chat_id", msg.ChatID).
			WithField("orig_channel", chName).
			WithField("orig_chat_id", chatID).
			WithField("is_final", isFinal).
			Info("sendMessage directSend dispatch")
		msgID, err := a.directSend(msg)
		if err != nil {
			return err
		}
		if msgID != "" {
			a.sessionMsgIDs.Store(key, msgID)
		}
		if isFinal {
			a.sessionFinalSent.Store(key, true)
		}
		return nil
	}

	// 降级：directSend 不可用时走 bus（无消息更新跟踪）
	select {
	case a.bus.Outbound <- bus.OutboundMessage{
		Channel:  msg.Channel,
		ChatID:   msg.ChatID,
		Content:  msg.Content,
		Media:    msg.Media,
		Metadata: msg.Metadata,
		TurnID:   msg.TurnID,
	}:
		return nil
	default:
		return fmt.Errorf("message bus outbound channel is full")
	}
}

// injectInbound 向入站队列注入消息，触发 Agent 完整处理循环。
// 用于 cron 调度和后台任务通知等内部系统消息。
func (a *Agent) injectInbound(channel, chatID, senderID, content string) {
	a.injectInboundWithMetadata(channel, chatID, senderID, content, nil)
}

// InjectInboundResume triggers a resume turn for a session interrupted by
// graceful shutdown or /continue command. It injects an EMPTY message with
// resume_turn metadata — the original user message is already in the DB.
// processMessage detects resume_turn and passes empty UserMessage to
// MessageContext, so Assemble skips appending a user message entirely.
// No duplicate, no workaround.
func (a *Agent) InjectInboundResume(channel, chatID, senderID string) {
	a.injectInboundWithMetadata(channel, chatID, senderID, "", map[string]string{
		"resume_turn": "true",
	})
}

func (a *Agent) injectInboundWithMetadata(channel, chatID, senderID, content string, metadata map[string]string) {
	if a.bus == nil || a.bus.Inbound == nil {
		// bare &Agent{} / 未注入 bus 的构造：通知无处可投，记日志而不是 panic。
		log.WithFields(log.Fields{"channel": channel, "chat_id": chatID}).Warn("injectInbound: no bus configured, dropping message")
		return
	}
	msg := bus.InboundMessage{
		Channel:   channel,
		SenderID:  senderID,
		ChatID:    chatID,
		Content:   content,
		Metadata:  metadata,
		Time:      time.Now(),
		RequestID: log.NewRequestID(),
	}
	// agentCtx 只在 Run() 里创建：未 Run 的 agent（典型场景是单测直接构造的
	// 最小 agent）不能因此 panic —— 入站队列是缓冲通道，投递本身是安全的。
	var done <-chan struct{}
	if a.agentCtx != nil {
		done = a.agentCtx.Done()
	}
	select {
	case a.bus.Inbound <- msg:
	case <-done:
		log.WithFields(log.Fields{"channel": channel, "chat_id": chatID}).Warn("injectInbound: agent context done, dropping message")
	}
}

// injectEventMessage 向入站队列注入事件触发的消息。
// Event Router 通过此函数将外部事件（webhook 等）路由到 agent loop。
// 同时通过 injectCLIUserMessage 通知 TUI 显示。
func (a *Agent) injectEventMessage(msg event.Message) {
	// Route through unified async message pipeline
	a.injectAsyncMessage(msg.Channel, msg.ChatID, msg.SenderID, msg.Content, tools.AsyncSourceEvent)
}

// bgNotifyLoop routes background notifications from BgTaskManager.NotifyCh.
// ALL notifications are buffered into bgRunPending first.
//
// If the target session has an active chatWorker (registered in bgSessionStates),
// its notifyCh is signaled — the chatWorker or chatProcessLoop drains notifications
// at a safe point (after the turn's reply is sent, or when idle). This deferred
// processing eliminates the race between injectCLIUserMessage and the agent's
// reply on asyncCh.
//
// If the target session has NO active chatWorker (e.g. after service restart, before
// the first user message creates a chatWorker), notifications are processed directly.
// This is safe because no Run() is active for the session — there is no concurrent
// reply on asyncCh to race with. Without this fallback, cron triggers and other bg
// notifications would silently accumulate in bgRunPending until the first user message.
func (a *Agent) bgNotifyLoop() {
	for {
		// Resolve the manager per iteration: SetBgTaskManager may replace it at
		// runtime (tests). A bare &Agent{} (no New() Store) yields nil here —
		// poll lightly instead of panicking on nil.NotifyCh (same nil contract
		// as the interactive.go read sites).
		mgr := a.bgTaskMgr.Load()
		if mgr == nil {
			select {
			case <-a.lifecycleStopCh:
				return
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
		select {
		case <-a.lifecycleStopCh:
			return
		case notif, ok := <-mgr.NotifyCh:
			if !ok {
				return
			}
			// ⛔ 2026-10-26「progress 刷屏」bug：
			// SubAgentBgNotifyProgress 被无条件 buffer + 投递给父会话，而父会话每收到
			// 一条就会起一轮 Run ⇒ 子代理每迭代一次，父代理就空跑一轮 LLM。
			// 实测：首辅在 40 秒内被灌了 6 条 progress，间隔 10-20 秒，无限刷。
			// 进度通知的消费方只有 UI（由 OnIterationSnapshot 的进度回调推送），
			// 不该进任何 agent 的 LLM 上下文。这里直接丢弃。
			if n, ok := notif.(*tools.SubAgentBgNotify); ok && n.Type == tools.SubAgentBgNotifyProgress {
				continue
			}

			// Always buffer first
			a.enqueueBgNotification(notif)

			// Shell/task completions belong to the exact creator session. Never
			// confuse them with a child's explicit report to its parent.
			if a.routeBackgroundTaskToOwner(notif) {
				continue
			}

			// ① cron 的子代理归属（tools/cron.go 的 cronOwnership）：
			// job.Channel="agent"、job.ChatID=<interactive key> ⇒ 这条到期的
			// 定时任务属于创建它的子代理会话。**若该会话还活着**（持久
			// interactive 子代理），必须投进那个 interactive session（以子代理身份
			// 起一轮 Run）；若交给下面的通用 bgRunPending → bus.Inbound 路径，
			// chatWorker 会用主 Agent 的 RunConfig（buildMainRunConfig:
			// AgentID="main"、a.tools）在同一个 tenant session 里跑，子代理的
			// system prompt / 工具集全丢。
			// 会话已不在内存（one-shot 已销毁 / TTL 回收 / unload / 重启）时返回
			// false，回落通用路径 —— **执行者是主 Agent**（不是"以子代理身份续跑"），
			// 回落点有 INFO 日志（session_key + reason + executor=main agent）。
			if c, ok := notif.(*tools.CronFired); ok {
				if a.deliverCronFiredToSubAgentSession(c) {
					continue
				}
			}

			// ① 先看这条通知是谁派发的：ParentKey 指向一个仍在的 interactive
			// session（例如首辅派出的工部），就投给那个会话，由它继续处理。
			// 旧实现把 Key 设为 originChannel:originChatID，而嵌套 spawn 的
			// origin 继承自主会话 ⇒ 通知越级注入主会话，父 agent 永远收不到
			// 自己派活的结果（2026-10-26 实测：工部交付完成，首辅全程 idle）。
			if n, ok := notif.(*tools.SubAgentBgNotify); ok && n.ParentKey != "" {
				if _, live := a.interactiveSubAgents.Load(n.ParentKey); live {
					// 已交给父会话，不要在主会话再排一次
					a.deliverNotifyToParentSession(n)
					continue
				}
				// 父会话已被 TTL/unload 回收：落回它所属的 origin 会话。
				// 绝不能拿 parentKey 当 chatID 交给下游（SplitN(":",2) 会切出
				// "chat2/court.shoufu:main" 这种畸形会话，通知等于丢）。
				if ch, chat, _, _ := parseInteractiveKeyTail(n.ParentKey); ch != "" && chat != "" {
					a.takePendingBgNotifications(n.ParentKey)
					n.Key = sessionaddr.Key(ch, chat)
					a.enqueueBgNotification(n)
				}
			}

			sessionKey := notif.SessionKey()
			if state, ok := a.bgSessionStates.Load(sessionKey); ok {
				// Active chatWorker exists — signal it to drain at a safe point
				ss := state.(*bgSessionState)
				select {
				case ss.notifyCh <- struct{}{}:
				default:
					// Already signaled — notification will be drained with others
				}
			} else {
				// No active chatWorker (e.g. after restart). No Run() is in progress
				// for this session, so processing directly is race-free.
				a.drainAndProcessNotifications(sessionKey)
			}
		}
	}
}

// splitCronSubAgentTarget 判断 cron 通知的目标会话（"channel:chatID"）是否是
// 子代理会话，是则解出 (父 channel, 父 chatID, role, instance)。
//
// 子代理 job 的归属形态由 tools/cron.go 的 cronOwnership 定义：
// channel="agent"、chatID=<interactive key>，其中 interactive key 形如
// "web:web-4/court.gongbu:inst-1"（agent/interactive.go 的 interactiveKey）。
// 主会话的 job 是 "web:web-4"、"cli:/path" 等，channel 不是 "agent"，
// 这里直接返回 false —— 主会话路径不受任何影响。
func splitCronSubAgentTarget(sessionKey string) (channel, chatID, role, instance string, ok bool) {
	ch, rest, cut := strings.Cut(sessionKey, ":")
	if !cut || ch != "agent" || rest == "" {
		return "", "", "", "", false
	}
	channel, chatID, role, instance = parseInteractiveKeyTail(rest)
	if channel == "" || chatID == "" || role == "" {
		return "", "", "", "", false
	}
	return channel, chatID, role, instance, true
}

// interactiveDeliveryFailed 判定 SendToInteractiveSession 的返回值是否代表
// "消息没有送进子代理会话"。
//
// ⚠️ 这个函数的失败约定很反直觉：**所有失败路径的第二个返回值都是 nil**
// （agent/interactive.go:2260-2400 一律
// `return &channelpkg.OutboundMsg{Content: err.Error(), Error: err}, nil`，
// 失败信息只在 OutboundMsg.Error 里）。只判 `err != nil` 会把
// "会话已销毁 / 仍在初始化 / 投递被取消"当成投递成功 —— 而调用方在此之前
// 已经把事件 take 出 bgRunPending，于是这条 cron 事件被静默吞掉。
//
// out == nil（没有回执）按失败处理：宁可回落通用路径，也不丢事件。
func interactiveDeliveryFailed(out *channel.OutboundMsg, err error) bool {
	if err != nil {
		return true
	}
	if out == nil {
		return true
	}
	return out.Error != nil
}

// deliverCronFiredToSubAgentSession 把到期的 cron 事件投进**创建它的那个
// interactive 子代理会话**。返回 true 表示已由本函数接管投递（调用方不要再走
// 通用 bgRunPending → bus.Inbound 路径）；false 表示目标不是子代理会话、
// 或该会话已不在内存，调用方回落既有通用路径。
//
// ⚠️ 能力边界（2026-11-04 工部验收打回项 2，别再对外承诺过头）：
//   - **只对"持久 interactive 子代理会话"成立**：进程内 interactiveSubAgents
//     里有活条目 ⇒ 走 ia.cfg 的那一轮 Run，身份、system prompt、工具集都是子代理的。
//   - **对 one-shot 子代理不成立**：one-shot 的 Run 一结束就
//     destroyInteractiveSession（engine_wire.go 的 Run 收尾，成功/失败/取消三条
//     路径都 destroy），cron 是长期对象，到期时 key 早已不在 map ⇒ 本函数返回
//     false ⇒ **由主 Agent 在 "agent:"+key 这个 tenant 上执行一轮**
//     （buildMainRunConfig: AgentID="main"）。这里**不静默**：回落点打 INFO
//     （session_key + reason + executor=main agent）。
//   - 同理适用于 TTL 回收 / unload / 进程重启后的持久会话：都会回落主 Agent。
//     期望"重启用旧 key 拿回子代理身份"是不成立的——身份只存在于内存条目里。
//
// 为什么不能只靠通用路径：bus.Inbound 的 "agent:<key>" 会被 chatWorker 接住，
// 但那一轮 Run 用的是 buildMainRunConfig（AgentID="main"、a.tools）——
// 记事本上落在同一个 tenant session，执行者却是主 Agent：子代理的 system
// prompt、工具白名单、CallerSessionKey 全部丢失。真正"以子代理身份继续跑"
// 的唯一原语是 SendToInteractiveSession（它走 ia.cfg 的那一轮 Run：
// idle 时起新 turn，running 时排进 pendingMessages 由迭代边界 drain）。
//
// take 时机（工部验收要求二选一，这里选"失败时判定后补回"）：
//   - 不能"先确认投递成功再 take"：SendToInteractiveSession 在 running=true 时
//     最多阻塞 subAgentSendAckWait 才返回，在 bgNotifyLoop 的同步路径里等它
//     会把所有会话的后台通知一起卡住 ⇒ 必须异步；而异步投递的窗口内事件若仍
//     留在 bgRunPending，同一会话的 chatWorker 可能把它 drain 一次 ⇒ 双投。
//   - 所以先 take（同步、防双投），投递失败时在判定点 ensure + drain 补回。
//     take 是**逐条**（takeOneBgNotification）——只取本条，兄弟通知留在队里；
//     ensure 按事件实例去重，保证"本条恰好一次"。
func (a *Agent) deliverCronFiredToSubAgentSession(c *tools.CronFired) bool {
	if c == nil {
		return false
	}
	_, _, role, instance, ok := splitCronSubAgentTarget(c.Key)
	if !ok {
		return false
	}
	interactiveKeyRaw := c.Key[len("agent:"):]
	// 唯一存活判定入口：内存命中 → 直接用；否则按注册表恢复（**有 DB 就复活**）。
	// 绝不能只 Load 内存：进程重启后内存为空，cron 会静默退化成主 Agent 执行。
	if _, ok := a.ensureInteractiveSession(context.Background(), interactiveKeyRaw, c.Sid); !ok {
		// 会话已销毁/注册表无记录：交给通用路径 —— 那一轮 Run 由**主 Agent** 执行
		// （buildMainRunConfig: AgentID="main"），事件落在 "agent:"+key 这个 tenant
		// session 上，父会话看不到。one-shot 子代理是这里的常客：它的 Run 结束即
		// destroyInteractiveSession，而 cron 到期往往在那之后。
		//
		// 不静默（工部打回项 2 选 A 的要求）：这条 INFO 是判断"这条子代理 job
		// 到期到底由谁执行"的唯一线索，运维/验收按它核对，不要调成 Debug。
		log.WithFields(log.Fields{
			"session_key": c.Key,
			"role":        role,
			"instance":    instance,
			"reason":      "interactive session not in memory (one-shot destroyed / TTL-reclaimed / unloaded / lost on restart)",
			"executor":    "main agent",
		}).Info("定时任务回落主 Agent 执行（子代理会话已不在内存，不是以子代理身份触发）")
		return false
	}

	// 第一道闸：**认领**本条事件 —— 用 takeOneBgNotification 的**返回值**判定，
	// 绝不能再写成"调用后丢弃返回值"。
	//
	// 命中（true）：本条已从 bgRunPending 移除，本函数独占它，下面用 interactive
	// 投递接管；投递失败时放回队列再 drain，注入**恰好 1 次**。
	//
	// 未命中（false）：说明**并发路径已经把它取走**了 —— 同 session 的 chatWorker
	// 在迭代边界调 wireBgNotificationDrain → takePendingBgNotifications 整队列取走
	// （agent/agent_process.go:319 + agent/engine_run.go:2701），那一轮 Run 已经把
	// 这条注入给模型（synthetic tool result）。此时必须**立刻放手**：返回 false
	// 交回 bgNotifyLoop 的通用分支（那边再 drain 只会空转，取不到东西）。
	//
	// ⚠️ 未命中时**不能**再投一次、也**不能** ensure 补回（2026-11-04 门下省 N1，
	// 隔离复现 inbound messages=2 / event occurrences=2）：补回等于把一条**已经
	// 注入过**的事件重新排队，下一次 drain 再注入一次 ⇒ 同一事件被两条路径各注入
	// 一次。修前 f50d864a 正是丢弃返回值、"未命中"也照投，才留下这个窗口。
	//
	// 由此「恰好一次」是**无条件**的：takeOne 命中/未命中把两条路径分成互斥的两半，
	// 命中那半独占事件、未命中那半什么都不做。
	//
	// 前置条件（调用方责任）：调用前这条事件必须已经 buffer 进 bgRunPending。
	// 全仓唯一生产调用点 bgNotifyLoop 就是"先 enqueueBgNotification 再分流"
	// （agent/agent.go:5273-5287），所以未命中只可能是"被并发 drain 取走"。
	if !a.takeOneBgNotification(c.Key, c) {
		log.WithFields(log.Fields{
			"session_key": c.Key,
			"role":        role,
			"instance":    instance,
			"reason":      "already taken by a concurrent drain (same-session chatWorker, injected in that Run)",
			"executor":    "generic drain path (already injected there, exactly once)",
		}).Info("定时任务已被并发 drain 认领，放弃 interactive 投递（避免双投）")
		return false
	}

	batch, _ := BuildNotificationBatch(context.Background(), a.offloadStore, c.Key, c.Key, "", c.Sid, []tools.BgNotification{c})
	content := batch.Content
	meta := map[string]string{
		triggerSourceMetadataKey: triggerSourceCron,
	}
	if encoded := protocol.EncodeNotificationEnvelope(batch.Envelope); encoded != "" {
		meta[bgNotificationPayloadMetadataKey] = encoded
	}
	go func() {
		out, err := a.sendToExactInteractiveSession(interactiveKeyRaw, c.Sid, content, meta)
		if !interactiveDeliveryFailed(out, err) {
			return
		}
		// 投递失败（会话在 Load 与 Send 之间被销毁 / 仍在初始化 / 投递被取消）：
		// 把它放回 bgRunPending 并立刻 drain —— 事件绝不丢。
		//
		// 走到这里时本条**由本函数独占**（上面的 takeOne 命中，把它从队列移除，
		// 并发 drain 取不到它），所以"放回 1 条 + drain"的注入次数**无条件**是 1：
		// 队列里不存在同一实例的第二份，兄弟条目也不受影响。
		// 这里用 enqueueBgNotification（无条件追加）而不是"幂等 ensure"：
		// 幂等去重在本处无可观察差异（独占语义已经保证队列里没有它），留着只会
		// 多一个测不出来的分支；正确性不依赖它，就别假装它有用。
		log.WithError(firstNonNilError(err, out)).WithFields(log.Fields{
			"session_key": c.Key,
			"role":        role,
			"instance":    instance,
		}).Warn("定时任务投递子代理会话失败，回落通用注入")
		a.enqueueBgNotification(c)
		a.drainAndProcessNotifications(c.Key)
	}()
	return true
}

// firstNonNilError 返回第一个非 nil 的错误；两个都 nil 时返回 nil
// （用于日志：SendToInteractiveSession 的失败信息可能只在 OutboundMsg.Error 里）。
func firstNonNilError(err error, out *channel.OutboundMsg) error {
	if err != nil {
		return err
	}
	if out != nil && out.Error != nil {
		return out.Error
	}
	return nil
}

// deliverNotifyToParentSession 把子代理的进度/完成通知投递给**真正派发它的
// 那个 interactive session**（父 agent），而不是底层 IM 会话。
//
// 走 SendToInteractiveSession 是因为它已经是「向 interactive 会话注入一条
// 用户消息并驱动一轮 Run」的唯一实现：父会话 idle 时会被唤醒，running 时
// 消息进 pendingMessages 在下一个迭代边界被 drain。不新造通道。
func (a *Agent) deliverNotifyToParentSession(n *tools.SubAgentBgNotify) {
	if !a.takeOneBgNotification(n.Key, n) {
		return
	}
	go func() {
		out, err := a.sendToExactInteractiveSession(n.ParentKey, n.Sid, tools.FormatSubAgentBgNotify(n), nil)
		if interactiveDeliveryFailed(out, err) {
			a.enqueueBgNotification(n)
			log.WithError(firstNonNilError(err, out)).WithField("parent_key", n.ParentKey).Warn("parent notification delivery failed; retained for explicit recipient")
		}
	}()
}

// injectBgUserMessage is the unified entry point for injecting background notification
// content as a user message. It reads senderID from the notification to preserve
// correct sender context (workspace, sandbox, memory, LLM config).
// All bg notification handlers MUST use this function — never call injectInbound directly.
//
// Both TUI notification (injectCLIUserMessage) and agent processing (injectInbound)
// are called together. Without injectCLIUserMessage, the TUI never receives a
// cliInjectedUserMsg, so no user message appears — only the progress auto-start
// fires, which lacks the user message in m.messages.
func (a *Agent) injectBgUserMessage(channelName, chatID, senderID, content string) {
	a.injectBgUserMessageWithTriggerSource(channelName, chatID, senderID, content, "")
}

// injectBgUserMessageWithTriggerSource 同 injectBgUserMessage，但可带上 turn 级
// 触发来源（见 trigger_source.go）。triggerSource 为空时**不写该键** ——
// 与既有行为逐字节一致，现有调用方零改动。
func (a *Agent) injectBgUserMessageWithTriggerSource(channelName, chatID, senderID, content, triggerSource string) {
	a.injectBgUserMessageWithNotification(channelName, chatID, senderID, content, triggerSource, nil)
}

func (a *Agent) injectBgUserMessageWithNotification(channelName, chatID, senderID, content, triggerSource string, env *protocol.NotificationEnvelope) {
	// Display is handled by emitTurnStarted in chatProcessLoop — the notification
	// user message (with structured NotificationEnvelope) is delivered atomically
	// with the TurnID via the unified progress stream.
	md := map[string]string{
		bgNotificationMetadataKey: "true",
	}
	if triggerSource != "" {
		md[triggerSourceMetadataKey] = triggerSource
	}
	if encoded := protocol.EncodeNotificationEnvelope(env); encoded != "" {
		md[bgNotificationPayloadMetadataKey] = encoded
	}
	a.injectInboundWithMetadata(channelName, chatID, senderID, content, md)
}

// buildBgNotificationRunConfig is no longer needed — idle bg notifications
// go through injectInbound → processMessage → buildMainRunConfig.

// RunSubAgent 实现 tools.SubAgentManager 接口
// 创建一个独立的子 Agent 循环来执行任务，子 Agent 拥有自己的工具集但不能再创建子 Agent

// InjectAsyncMessage is the exported wrapper for injectAsyncMessage.
// Used by RPC handlers (e.g. genui_action) to inject UI action callbacks
// through the bgnotify pipeline.
func (a *Agent) InjectAsyncMessage(channel, chatID, senderID, content, source string) string {
	return a.injectAsyncMessage(channel, chatID, senderID, content, source)
}

// injectAsyncMessage is the UNIFIED entry point for all async message injection.
// Used by peer messages, webhook events, and any other external source.
// Routes through bgRunPending → drain pipeline, same as bg task completions.
//
// Busy: injected as synthetic tool call/result pair in Run loop (immediate, non-blocking).
// Idle: injected as user message via injectInbound (triggers new turn).
//
// Always notifies TUI for visibility.
func (a *Agent) injectAsyncMessage(channel, chatID, senderID, content, source string) string {
	sessionKey := sessionaddr.Key(channel, chatID)

	// Resolve real senderID if not provided
	if senderID == "" {
		senderID = a.resolveSenderForSession(channel, chatID)
	}

	// Route through the same bgRunPending → drain pipeline as bg tasks.
	// This guarantees:
	// - Busy: injected as tool result on Run loop's goroutine (no data race)
	// - Idle: injected as user message with correct TUI notification
	// nil-guard: bare &Agent{} construction (no New() Store) — same
	// contract as the interactive.go read sites.
	if mgr := a.bgTaskMgr.Load(); mgr != nil {
		mgr.SendAsyncMessage(&tools.AsyncMessageNotification{
			Key:     sessionKey,
			Sid:     senderID,
			Content: content,
			Source:  source,
		})
	}

	return fmt.Sprintf("✅ queued for %s", sessionKey)
}

// resolveSenderForSession looks up the real user ID (senderID) that owns a session.
// This is needed by injectPeerMessage to use the correct LLM subscription when
// injecting a user message into an idle target session.
// Returns "admin" as fallback for CLI sessions when the lookup fails.
func (a *Agent) resolveSenderForSession(channel, chatID string) string {
	// 后端无关：TenantStore.GetSenderForChat 在 SQLite（user_chats）与 PG 上语义一致。
	if a.multiSession != nil && a.multiSession.Store() != nil {
		if senderID, err := a.multiSession.Store().Tenant().GetSenderForChat(channel, chatID); err == nil && senderID != "" {
			return senderID
		}
	}
	// Fallback: for CLI channels, the default senderID is "admin"
	if channel == "cli" {
		return "admin"
	}
	return channel
}

// injectPeerMessage sends a message to another CLI session (peer-to-peer).
// If the target is busy, injects as a fake tool result in the current iteration.
// If idle, pushes as a user message to start a new turn.
// Returns a delivery status message.
func (a *Agent) injectPeerMessage(targetSessionKey, content string) string {
	parts := strings.SplitN(targetSessionKey, ":", 2)
	if len(parts) != 2 {
		return fmt.Sprintf("❌ invalid peer session address: %s", targetSessionKey)
	}
	ch, chatID := parts[0], parts[1]
	return a.injectAsyncMessage(ch, chatID, "", content, tools.AsyncSourcePeer)
}

// allowedTools 为工具白名单，为空时使用所有工具（除 SubAgent）
func (a *Agent) RunSubAgent(parentCtx *tools.ToolContext, task string, systemPrompt string, allowedTools []string, caps tools.SubAgentCapabilities, roleName, instance, model string) (string, error) {
	cfg, err := a.buildSubAgentRunConfig(parentCtx.Ctx, parentCtx, task, systemPrompt, allowedTools, caps, roleName, false, instance, model)
	if err != nil {
		return "", err
	}
	out := Run(parentCtx.Ctx, cfg)
	if out.Error != nil {
		return out.Content, out.Error
	}
	return out.Content, nil
}

// addReactionToMessage 对指定消息添加表情回复
func (a *Agent) addReactionToMessage(chName, chatID, messageID, emojiType string) {
	if a.directSend == nil || messageID == "" {
		return
	}
	_, err := a.directSend(channel.OutboundMsg{
		Channel: chName,
		ChatID:  chatID,
		Metadata: map[string]string{
			"add_reaction":        emojiType,
			"reaction_message_id": messageID,
		},
	})
	if err != nil {
		log.WithError(err).Debug("Failed to add reaction")
	}
}

// addReaction 对用户消息添加表情回复，表示处理完成
func (a *Agent) addReaction(msg bus.InboundMessage) {
	if a.directSend == nil {
		return
	}
	messageID := ""
	if msg.Metadata != nil {
		messageID = msg.Metadata["message_id"]
	}
	if messageID == "" {
		return
	}
	a.addReactionToMessage(msg.Channel, msg.ChatID, messageID, "DONE")
}

// CleanupSessionFiles removes offload data for a session identified by (channel, chatID).
// Called from delete_chat RPC handler and CLI session deletion to ensure disk-stored
// offload data is cleaned when a session is removed from DB.
// Mask data cleanup relies on the periodic CleanStale timer which removes dirs
// older than 7 days (mask dirs are keyed by numeric tenant ID, not session key).
func (a *Agent) CleanupSessionFiles(channel, chatID string) {
	sessionKey := qualifyChatID(channel, chatID)
	if a.offloadStore != nil {
		a.offloadStore.CleanSession(sessionKey)
	}
	a.CleanupSessionRuntime(sessionKey)
}

// periodicCleanup runs offload and mask stale cleanup on a 6-hour ticker.
// Runs once immediately at startup, then periodically until cleanupStopCh is closed.
func (a *Agent) periodicCleanup() {
	a.doCleanup()
	ticker := time.NewTicker(6 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-a.lifecycleStopCh:
			return
		case <-ticker.C:
			a.doCleanup()
		}
	}
}

// doCleanup runs stale cleanup for offload and mask stores.
func (a *Agent) doCleanup() {
	if a.offloadStore != nil {
		a.offloadStore.CleanStale()
	}
	a.cleanAllMaskStores(7)
}

// maskStoreFor returns the per-tenant ObservationMaskStore, creating it on
// first use (LoadOrStore makes concurrent first access idempotent). The
// instance binds {maskBaseDir}/{tenantID} once and never switches tenants —
// this is what makes concurrent tenants safe (the old shared-singleton
// SetTenantID switching leaked tenant A's masks into tenant B's directory).
func (a *Agent) maskStoreFor(tenantID int64) *ObservationMaskStore {
	if v, ok := a.maskStores.Load(tenantID); ok {
		return v.(*ObservationMaskStore)
	}
	v, _ := a.maskStores.LoadOrStore(tenantID, newObservationMaskStoreForTenant(a.maskBaseDir, tenantID))
	return v.(*ObservationMaskStore)
}

// cleanAllMaskStores runs stale cleanup for every tenant mask store: already
// created in-memory instances plus every tenant directory on disk (lazily
// instantiated so their files are cleaned too).
func (a *Agent) cleanAllMaskStores(maxAgeDays int) {
	a.maskStores.Range(func(_, v any) bool {
		v.(*ObservationMaskStore).CleanStale(maxAgeDays)
		return true
	})
	if a.maskBaseDir == "" {
		return
	}
	entries, err := os.ReadDir(a.maskBaseDir)
	if err != nil {
		return // not created yet — nothing on disk
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		tid, err := strconv.ParseInt(e.Name(), 10, 64)
		if err != nil {
			continue // non-tenant directory
		}
		a.maskStoreFor(tid).CleanStale(maxAgeDays)
	}
}

// formatToolProgress generates a human-readable one-line summary of a tool call for progress display.
// It parses the JSON args and extracts the most important parameter(s) based on the tool name.
// Output is concise, max ~80 chars total.

// cancelOpenStructuredAsks 把某会话里所有「还没答、还没取消」的结构化 ask_user
// 行置 cancelled（TTL 超时收回时调用）。
//
// 为什么需要它：内存 pending 与收件箱行是两套载体 —— 只清内存，收件箱里那条
// 提问就永远挂在那里且无法回答（/api/answer 要求 correlation_id，而提问已不再
// 属于任何等待中的回合）。cancelled=true 是用户可查的终态证据。
//
// 幂等：已 cancelled / 已 answered / 无 correlation_id 的行一律跳过。
// structuredAskCanceller 是 cancelOpenStructuredAsks 需要的最小能力集。
//
// 按能力取用而不是断言 *sqlite.SessionService：合流 master 的 storage 拆分后，
// SQLite 与 PG 各有一份实现（PG 的是 storage/internal/pg.sessionStore），写死具体
// 类型会让 PG 部署下这条 TTL 回收整条静默失效。
type structuredAskCanceller interface {
	ListStructuredMessages(tenantID int64, kind string, cursor int64, limit int) ([]common.StructuredMessage, bool, int64, error)
	MarkAskUserCancelled(tenantID int64, chatID, correlationID, reason, idempotencyKey, senderID string) (int64, int64, bool, error)
}

func cancelOpenStructuredAsks(sess *session.TenantSession, chatID string) {
	if sess == nil {
		return
	}
	svc, ok := sess.SessionService().(structuredAskCanceller)
	if !ok {
		return
	}
	tenantID := sess.TenantID()
	rows, _, _, err := svc.ListStructuredMessages(tenantID, common.StructuredKindAskUser, 0, 200)
	if err != nil {
		log.WithFields(log.Fields{"chat_id": chatID}).WithError(err).
			Warn("Failed to list structured ask_user rows for TTL cancellation")
		return
	}
	for i := range rows {
		row := rows[i]
		if row.ChatID != chatID || row.Cancelled || row.Answered || row.CorrelationID == "" {
			continue
		}
		if _, _, _, err := svc.MarkAskUserCancelled(tenantID, chatID, row.CorrelationID,
			"ttl_expired", "", "system"); err != nil {
			log.WithFields(log.Fields{"chat_id": chatID, "message_id": row.ID}).WithError(err).
				Warn("Failed to mark structured ask_user cancelled on TTL expiry")
			continue
		}
		log.WithFields(log.Fields{"chat_id": chatID, "message_id": row.ID,
			"correlation_id": row.CorrelationID}).Info("Structured ask_user cancelled on TTL expiry")
	}
}

// hasBlockingPendingAskUser 判断 pending 提问是否仍然"值得拦住通知排空"。
//
// 为什么不能直接用 HasPendingAskUserFast：D-03 之后 pending 可以活到 TTL（30m），
// 而用户可能在这段时间里一言不发 —— 若只看"有没有 pending"，该会话的后台通知
// 会被永久拦住（TTL 也就不是上界了）。所以这里按**年龄**判：超过
// pendingAskUserTTL 的 pending 不再拦通知（它会在下一个 turn 起点被收回）。
//
// 零值 createdAt（老版本写入 / 测试直接构造）按"仍在等待"处理，保持同步暂停语义。
func (a *Agent) hasBlockingPendingAskUser(ch, chatID string) bool {
	if !a.HasPendingAskUserFast(ch, chatID) {
		return false
	}
	value, ok := a.waitingUserSessions.Load(qualifyChatID(ch, chatID))
	if !ok {
		return false
	}
	entry := value.(*pendingAskUserEntry)
	entry.mu.RLock()
	createdAt := entry.createdAt
	entry.mu.RUnlock()
	if createdAt.IsZero() {
		return true
	}
	// 与 autoResolveStalePendingAskUser 同一语义：age < TTL 拦住，age == TTL 已过期
	// 不再拦（它会在下一个 turn 起点被收回）。两处都用 askUserNow()，同一时钟。
	return askUserNow().Sub(createdAt) < pendingAskUserTTL
}
