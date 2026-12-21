// xbot Web Channel implementation

package web

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"xbot/bus"
	ch "xbot/channel"
	"xbot/internal/sessionaddr"
	log "xbot/logger"
	"xbot/plugin"
	"xbot/protocol"
	"xbot/storage"
	"xbot/tools"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

// Frontend static files are served from an external directory (set via SetStaticDir).
// No go:embed — frontend is deployed independently.

// ---------------------------------------------------------------------------
// Constants
// ---------------------------------------------------------------------------

const (
	webSendChBufSize     = 64
	webOfflineMsgBufSize = 50
	webSessionCookieName = "xbot_session"
	webSessionMaxAge     = 30 * 24 * time.Hour // 30 days
	maxBodySize          = 1 << 20             // 1MB maximum request body size
)

// limitBodySize wraps a handler to limit request body size.
func limitBodySize(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
		next(w, r)
	}
}

// ---------------------------------------------------------------------------
// WebConfig (channel-level)
// ---------------------------------------------------------------------------

// RPCIdentity identifies the authenticated user for RPC dispatch.
// Multi-user removal: the canonical user fields are gone — the senderID is
// the transport identity (web-N / admin / cli_user), and every web login IS
// the single operator.
type RPCIdentity struct {
	SenderID string
}

// WebChannelConfig Web 渠道配置（channel 包内部使用）
type WebChannelConfig struct {
	Host string
	Port int
	// Store is the backend-agnostic storage layer (SQLite adapter or PG). The
	// web channel reads user settings, tenants, sessions and web-user auth
	// through it, so the same code path serves both backends and the channel
	// never touches a backend-specific *sql.DB.
	Store      storage.Storage
	AdminToken string // global admin token for privileged auth
	InviteOnly bool   // 禁止自主注册，新账号只能由 admin 创建
	PublicURL  string // 对外访问地址，用于生成 Runner 连接命令
	// PreviewOrigins: external preview frontends allowed to request short-lived
	// grants (config web.preview_origins, replaced by XBOT_PREVIEW_ORIGINS).
	// Empty = preview authorization disabled.
	PreviewOrigins []string
}

// WebCallbacks holds callback functions for Web channel API endpoints.
// Injected from main to decouple channel from agent/tools packages.
// MemoryItem 是记忆面板展示的一条长期记忆。
//
// 只暴露面板需要的字段：importance 已在写入侧被钳到 [0,1]（见 memory/xbot 的
// clampImportance），读侧也钳过，所以这里拿到的一定是合法值 —— 历史脏数据
// （曾出现过 importance=24440 把正常记忆全挤出列表）不会再污染排序。
type MemoryItem struct {
	ID         int64   `json:"id"`
	Type       string  `json:"type"`
	Content    string  `json:"content"`
	Keywords   string  `json:"keywords"`
	Tags       string  `json:"tags"`
	Importance float64 `json:"importance"`
	Scope      string  `json:"scope"`
	CreatedAt  string  `json:"created_at"`
}

// TimelineQuery specifies range pagination parameters for /api/timeline.
type TimelineQuery struct {
	BeforeSeq int64 `json:"before_seq"`
	AfterSeq  int64 `json:"after_seq"`
	Limit     int   `json:"limit"`
}

// TimelinePage is a paginated timeline slice and high-water sequence.
type TimelinePage struct {
	Blocks  []storage.TimelineBlock `json:"blocks"`
	HasMore bool                    `json:"has_more"`
	HeadSeq int64                   `json:"head_seq"`
}

type WebCallbacks struct {
	// RunnerList lists every managed machine (no credentials).
	RunnerList func() ([]tools.RunnerInfo, error)
	// RunnerCreate registers (or re-keys) a runner and returns the connect command.
	RunnerCreate func(name, mode, dockerImage, workspace string, llm tools.RunnerLLMSettings) (string, error)
	// RunnerDelete removes a runner.
	RunnerDelete func(name string) error
	// RunnerRename renames a runner.
	RunnerRename func(oldName, newName string) error
	// RunnerConnectCmd returns the connect command for an existing runner.
	RunnerConnectCmd func(name string) (string, error)
	// RunnerSessionGet reports the runner bound to a session and its online state.
	RunnerSessionGet func(channelName, chatID string) (string, bool)
	// RunnerSessionSet binds a session to a runner ("" = local host).
	RunnerSessionSet func(channelName, chatID, name string) error
	LLMList          func(senderID string) ([]protocol.ModelEntry, protocol.ModelEntry)
	// LLMSet switches the user's model via explicit (subID, model).
	LLMSet func(senderID, subID, model string) error
	// LLMGetConfig returns user's LLM config (provider, baseURL, model, ok).
	LLMGetConfig func(senderID string) (provider, baseURL, model string, ok bool)
	// IsProcessing returns true if the backend is actively processing a request for the user.
	IsProcessing func(senderID string) bool
	// GetActiveProgress returns the latest progress snapshot for an active turn.
	// Used by Web history API to restore progress state on page refresh.
	GetActiveProgress func(channel, chatID string) *protocol.ProgressEvent
	// ActiveRunDone returns a channel that is CLOSED once the session's currently
	// active turn has fully finished (processMessage returned, cancel state
	// unregistered). ok=false means there is NO active turn.
	//
	// POST /api/cancel uses it to be BLOCKING: the HTTP response must never claim
	// "cancelled" while the turn is still running a tool (user requirement
	// 2026-10-22: "cancel 只要 api 返回了一定必须已经取消成功，它是阻塞的").
	ActiveRunDone func(channel, chatID string) (<-chan struct{}, bool)
	// ─── Authoritative state reads (STATE-MODEL §14, endpoints /api/iteration,
	// /api/turn, /api/session-state). All are read-only and never mutate state.
	// IterationBlock returns one iteration's authoritative block.
	// (nil, nil) = the iteration does not exist ("absent", the only legal
	// answer for a skipped iteration number).
	IterationBlock func(channel, chatID string, turnID uint64, iteration int) (*protocol.IterationBlock, error)
	// TurnSnapshot returns a turn's committed blocks + closing record.
	// (nil, nil) = the turn does not exist.
	TurnSnapshot func(channel, chatID string, turnID uint64) (*protocol.TurnSnapshot, error)
	// SessionState returns the full session snapshot (turns + live + session
	// fields). The web layer stamps epoch/seq around it (two-phase read).
	SessionState func(channel, chatID string) (*protocol.SessionStateSnapshot, error)
	// ─── Shared artifacts (generic, plugin-facing) ───────────────────────
	// Shareable content produced by plugins. The host is deliberately
	// content-agnostic: ContentType is named by the producing plugin and
	// Payload is opaque — only that plugin's own share renderer interprets it.
	// The token IS the credential, so ShareGet must be reachable without a
	// session (see GET /api/share/{token}).
	ShareCreate func(createdBy int, pluginID, contentType, payload, title, expiresAt string) (*protocol.SharedArtifact, error)
	ShareGet    func(token string) (*protocol.SharedArtifact, error)
	ShareRevoke func(createdBy int, token string) error
	ShareList   func(createdBy int) ([]protocol.SharedArtifact, error)

	// GetPendingAskUser returns the pending AskUser prompt for a chat, or nil.
	// Used by Web WS reconnect to resend ask_user so page refresh doesn't lose it.
	GetPendingAskUser func(channel, chatID string) *protocol.ProgressEvent
	// WithPendingAskUser invokes fn while the matching prompt cannot be cleared.
	// Web transports use it as a bounded delivery-admission gate; network writes
	// happen after it returns. fn must not mutate pending AskUser state.
	WithPendingAskUser func(channel, chatID string, fn func(*protocol.ProgressEvent) bool) bool
	// HistorySnapshot returns a Web-only history snapshot with runtime state.
	// limit = max user turns to return (0 = return all).
	// beforeID = return messages with id < beforeID (0 = most recent).
	HistorySnapshot func(senderID string, sel SessionSelector, limit int, beforeID int64) (HistorySnapshot, error)
	// HistorySnapshotForTenant returns a read-only history snapshot of a specific
	// lineage family tenant (e.g. a rewind_archived timeline) verified to belong to sel's lineage root.
	HistorySnapshotForTenant func(senderID string, sel SessionSelector, snapshotTenantID int64, limit int, beforeID int64) (HistorySnapshot, error)
	// HistoryAround returns a localized history window centered around a distant
	// target message/turn without loading intermediate pages from the tail.
	HistoryAround func(senderID string, sel SessionSelector, limit int, aroundID int64, aroundTurnID uint64) (HistorySnapshot, error)
	// HistoryAfter loads a newer page of messages after `afterID` when scrolling
	// down from a historical jump window.
	HistoryAfter func(senderID string, sel SessionSelector, limit int, afterID int64) (HistorySnapshot, error)
	// HistoryRegions returns the next OLDER segment of a turn's display regions
	// (POST /api/regions, docs/plan-history-fold-windowing.md §3.2).
	// beforeIter = the caller's earliest loaded iteration (strictly older records
	// only); regionLimit = max regions to return (<=0 ⇒ server default, hard-capped
	// server-side). Returns (iterations, regionsBefore) where regionsBefore is the
	// number of regions still missing BEYOND this segment (0 = reached turn head).
	// Segment boundaries always align with display regions (region atomic — a
	// folded tool group is never split).
	HistoryRegions func(senderID string, sel SessionSelector, turnID uint64, beforeIter, regionLimit int) ([]protocol.HistoryIteration, int, error)
	// HistoryOutline returns a lightweight paginated list of user turns across
	// the session for the Antigravity-style dot-rail scrubber (POST /api/history/outline).
	HistoryOutline func(senderID string, sel SessionSelector, beforeID int64, limit int) ([]protocol.HistoryTurnOutline, int, bool, error)
	// IterationDetail returns ONE iteration with full tool details
	// (POST /api/iteration_detail) — the fold-view's on-demand detail path.
	// found=false ⇒ (zero, false, nil): "not there" is a normal business result
	// that handles cleanly as 404.
	// Timeline returns paginated timeline blocks for a session (/api/timeline).
	Timeline func(sel SessionSelector, q TimelineQuery) (TimelinePage, error)
	// TimelineDetail returns a single timeline block with full detail_json (/api/timeline/{seq}).
	TimelineDetail func(sel SessionSelector, seq int64) (*storage.TimelineBlock, bool, error)
	// (the handler answers 404 — the same answer as an ownership failure, so ids
	// cannot be probed).
	IterationDetail func(senderID string, sel SessionSelector, turnID uint64, iteration int) (protocol.HistoryIteration, bool, error)
	// RewindHistory rewinds a Web-accessible session to a selected user message.
	RewindHistory func(senderID string, sel SessionSelector, historyID int64) (RewindHistoryResult, error)
	// GetCWD returns the current directory for a Web-accessible session.
	GetCWD func(senderID string, sel SessionSelector) (string, error)
	// GetTodos returns the current TODO list for a Web-accessible session.
	GetTodos func(senderID string, sel SessionSelector) ([]protocol.TodoItem, error)
	// SetCWD sets the current directory for a Web-accessible session.
	SetCWD func(senderID string, sel SessionSelector, dir string) error
	// BackgroundTasks returns background shell tasks for a Web-accessible session.
	BackgroundTasks     func(senderID string, sel SessionSelector) (any, error)
	BackgroundTasksPage func(senderID string, sel SessionSelector, q BackgroundTasksQuery) (BackgroundTasksPageResult, error)
	BackgroundTaskLog   func(senderID string, sel SessionSelector, taskID string, tail int, beforeOffset int64) (BackgroundTaskLogResult, error)
	// ─── Agent 通信指挥室（群组可视化最小后端）────────────────────────────
	// GroupList 返回调用者可见的群（owner 或 alive 成员）。
	GroupList func(memberAddr string) ([]protocol.Group, error)
	// GroupMembers 返回群成员（含 left）。
	GroupMembers func(memberAddr, groupID string) ([]protocol.GroupMember, error)
	// GroupMessages 读取调用者会话库中该群的消息（channel/chatID 为空 = 当前会话）。
	GroupMessages func(memberAddr, groupID, channelName, chatID string, cursor int64, limit int) ([]protocol.GroupMessage, int64, bool, error)
	// GroupCreate 创建群（演示用；owner = memberAddr）。
	GroupCreate func(memberAddr, name string, members []string) (*protocol.Group, error)
	// GroupAddMember 添加成员。
	GroupAddMember func(memberAddr, groupID, addr string) (*protocol.GroupMember, error)
	// GroupAppendMessage 向会话库追加一条群消息（演示写入 + 事件验证）。
	GroupAppendMessage func(memberAddr, groupID, channelName, chatID string, input protocol.GroupMessageInput) (*protocol.GroupMessage, error)
	// CronTasks returns scheduled tasks for a Web-accessible session.
	CronTasks func(senderID string, sel SessionSelector) (any, error)
	// CronRemove deletes a scheduled task owned by the given session. Session
	// scoped: a job whose channel/chatID does not match is reported as not
	// removed (same policy as the cron tool's removeJob) — never a cross-session
	// delete. Returns (removed, error).
	CronRemove func(channel, chatID, jobID string) (bool, error)
	// CommandList returns slash-command completion metadata for the Web UI.
	CommandList func(senderID string) ([]CommandInfo, error)
	// SessionSubscription returns the model/subscription selected for a Web-accessible session.
	SessionSubscription func(senderID string, sel SessionSelector) (map[string]string, error)
	// LLMSetConfig sets user's personal LLM config.
	LLMSetConfig func(senderID, provider, baseURL, apiKey, model string, maxOutputTokens int, thinkingMode string) error
	// LLMDelete reverts user to global LLM config.
	LLMDelete func(senderID string) error
	// LLMGetMaxContext returns the per-(subID, model) max context tokens
	// setting. When subID/model are empty, falls back to session resolution.
	LLMGetMaxContext func(senderID, subID, model string) int
	// LLMSetMaxContext sets the per-(subID, model) max context tokens setting.
	// When subID/model are empty, falls back to session resolution.
	LLMSetMaxContext func(senderID, subID, model string, maxContext int) error

	// SandboxWriteFile writes file data to the user's sandbox at the given path.
	// Returns (sandboxInternalPath, error). sandboxInternalPath is the path inside
	// the sandbox (e.g., /workspace/uploads/file.txt). Returns ("", nil) if no sandbox available.
	SandboxWriteFile func(senderID string, sandboxRelPath string, data []byte, perm os.FileMode) (sandboxPath string, err error)
	// RunnerStatusNotify is called when a runner connects/disconnects.
	// Used by main to wire up real-time status push to WebChannel.
	RunnerStatusNotify func(senderID, runnerName string, online bool)
	// SyncProgressNotify is called when runner sync progress is reported.
	SyncProgressNotify func(senderID, phase, message string)
	// RPCHandler handles RPC requests from authenticated REST and remote CLI clients.
	// The method string identifies the operation; params is the JSON-encoded request body.
	// identity carries the channel identity and canonical authorization fields resolved
	// at the HTTP or WebSocket authentication boundary.
	// Returns JSON-encoded result or an error.
	RPCHandler func(method string, params json.RawMessage, identity RPCIdentity) (json.RawMessage, error)
	// SessionsList returns interactive SubAgent sessions for a user (channel="web", chatID=senderID).
	// Returns JSON-serializable session info objects.
	SessionsList func(senderID string) []SessionInfo
	// SessionMessages returns the conversation messages for a specific SubAgent session.
	// Returns (messages, true) if found, (nil, false) otherwise.
	SessionMessages func(senderID, roleName, instance string) ([]ch.SessionChatMessage, bool)

	// ChatList returns all chatrooms for a user (main + user-created).
	// channel parameter selects which channel's sessions to list ("web", "cli", etc.).
	ChatList func(senderID, currentChatID, channel string) ([]UserChatWithPreview, error)
	// SubAgentList returns Web-only SubAgent rows for the sidebar tree.
	SubAgentList func(senderID string, admin bool) ([]UserChatWithPreview, error)
	// SessionTree returns Web-only main sessions with SubAgent children already attached.
	SessionTree func(senderID string, current SessionSelector, admin bool, offset, limit int) (SessionTreeResult, error)
	// ChatCreate creates a new chatroom for a user. Returns new chatID.
	// model is an optional explicit model name for the new session; when empty
	// the backend falls back to the default binding (Balance tier first).
	// subscriptionID pairs with model (model-subscription integration: the
	// model never travels alone — the frontend passes both when it knows the
	// owning subscription, e.g. inheriting the active session's pair).
	ChatCreate func(senderID, label string, subscriptionID, model string) (string, error)
	// ChatDelete deletes a chatroom (except the default one).
	ChatDelete func(senderID, channel, chatID string) error
	// ChatRename renames a chatroom.
	ChatRename func(senderID, channel, chatID, label string) error
	// ChatReorder updates sort_order for multiple chats (drag-and-drop reordering).
	ChatReorder func(senderID, channel string, orders map[string]int) error
	// ChatFork forks (copies the conversation context of) an existing session
	// into a NEW session. sourceChannel/sourceChatID identify the source; label
	// is the optional new session name (auto-generated when empty). Returns the
	// new chatID. The new session inherits the source's active message history
	// (post-Replay state) + iteration_history, and can continue independently.
	ChatFork func(senderID, sourceChannel, sourceChatID, label string) (newChatID string, err error)
	// ChatForkWithOptions creates an O(1) pointer-branched session (mode: "fork" | "side")
	// anchored at UpToHistoryID (0 = latest row).
	ChatForkWithOptions func(senderID string, req ChatForkRequest) (ChatForkResponse, error)
	// ChatPromote promotes a hidden side-question session to a normal sidebar session.
	ChatPromote func(senderID, channel, chatID, label string) error
	// ChatLineage returns the session lineage DAG, side sessions, and per-turn branch points.
	ChatLineage func(senderID string, sel SessionSelector) (ChatLineageResponse, error)
	// ChatSwitchBranch switches a session to another branch in its lineage family.
	ChatSwitchBranch func(senderID string, sel SessionSelector, targetTenantID int64) error
	// ChatRenameBranch assigns a custom label to any branch node in the session's lineage family.
	ChatRenameBranch func(senderID string, sel SessionSelector, targetTenantID int64, label string) error
	// ChatDeleteBranch removes or tombstones an archived rewind timeline owned by the session.
	ChatDeleteBranch func(senderID string, sel SessionSelector, targetTenantID int64) error
	// ChatPromoteBranch promotes an archived rewind timeline to a normal independent fork session.
	ChatPromoteBranch func(senderID string, sel SessionSelector, targetTenantID int64, label string) (ChatForkResponse, error)
	// SessionsCatalogList returns keyset-paginated sessions from session_catalog
	// with live/pinned headers, scoped SubAgent children, and project counters.
	SessionsCatalogList func(senderID string, current SessionSelector, req SessionsListRequest) (SessionsListResponse, error)
	// SessionsCatalogSearch executes Layer 1 FTS5 catalog search and optional
	// Layer 2 bounded message-body recall across per-session databases.
	SessionsCatalogSearch func(ctx context.Context, senderID string, req SessionsSearchRequest) (SessionsSearchResponse, error)
	// SessionCatalogPeek reads a bounded chronological turn window for read-only
	// preview without mutating session activity timestamps or materializing new tenants.
	SessionCatalogPeek func(ctx context.Context, senderID string, req SessionPeekRequest) (SessionPeekResponse, error)
	// ChatSetPinned toggles pinned status for a session.
	ChatSetPinned func(senderID, channel, chatID string, pinned bool) error
	// ChatSetArchived archives or unarchives a single session.
	ChatSetArchived func(senderID, channel, chatID string, archived bool) error
	// SessionsArchiveBatch archives or unarchives sessions by idle threshold or explicit list.
	SessionsArchiveBatch func(senderID string, req SessionsArchiveBatchRequest) (int64, error)
	// LocalSessionExists reports whether a local session exists outside the database.
	LocalSessionExists func(channel, chatID string) bool
	// SessionExists reports whether (channel, chatID) is a KNOWN session — an
	// existing tenant or a user-created chatroom.
	//
	// Read paths use it to REJECT unknown ids instead of materializing them. A
	// client that still holds a deleted chatID (stale browser tab, cached
	// layout, second device) used to make GetOrCreateSession recreate the
	// tenant on every reconnect — the "phantom chat_XXXX sessions" bug.
	SessionExists func(channel, chatID string) bool

	// MatchesCommand reports whether content is handled by the agent's command
	// dispatch — i.e. `agent.CommandRegistry.Match(content) != nil` (slash
	// commands like /new, and the `!` bang shell command).
	//
	// The web REST layer uses it to decide whether a user message needs a
	// turn_id: command messages are executed CONCURRENTLY by the chatWorker and
	// legitimately carry no turn_id (no user-message turn semantics), while a
	// real user message with turn_id 0 must fail fast. Matching through the
	// registry (injected from serverapp — channel and agent stay decoupled)
	// keeps this judgement identical to the dispatch itself; a "/" prefix
	// heuristic silently excluded `!cmd` and made bang output undeliverable
	// (the user-visible symptom: "! 开头的命令没生效").
	//
	// nil → fall back to the slash-prefix heuristic.
	MatchesCommand func(content string) bool

	// InjectInterrupt delivers a ⚡ user interject into the ACTIVE turn of a
	// session (synthetic user_interrupt tool result — no new turn, no queueing).
	// Returns false when the session is idle (caller degrades to a normal send).
	InjectInterrupt func(channel, chatID, senderID, content string) bool
	// GetQueueState returns the pending queue entries (admitted, not yet
	// dequeued) for a session — the Web Staging Tray data source.
	GetQueueState func(channel, chatID string) []protocol.QueueItemPayload
	// CancelQueued cancels a queued-but-unstarted message (skipped at dequeue).
	// Returns false when the message is not queued (already processing/unknown).
	CancelQueued func(channel, chatID, msgID string) bool
	// ReorderQueued reorders a session's pending queue to match msgIDs (Staging
	// Tray drag-and-drop). Returns false when nothing is queued or the order is
	// unchanged (no broadcast then).
	ReorderQueued func(channel, chatID string, msgIDs []string) bool

	// ── 结构化消息（sendmessage-structured）────────────────────────────────
	// StructuredAppend persists a structured message for the caller's session
	// and delivers it (busy → priority queue, idle → new turn). Returns
	// (message, duplicate, error).
	StructuredAppend func(senderID string, sel SessionSelector, input protocol.StructuredMessageInput) (*protocol.StructuredMessage, bool, error)
	// StructuredAnswer answers an ask_user question idempotently.
	StructuredAnswer func(senderID string, sel SessionSelector, input protocol.StructuredAnswerInput) (*protocol.StructuredMessage, bool, error)
	// StructuredInbox lists unanswered ask_user rows (keyset cursor = row id).
	StructuredInbox func(sel SessionSelector, cursor int64, limit int) ([]protocol.StructuredMessage, bool, int64, error)
	// StructuredCount returns the unanswered ask_user count for the badge.
	StructuredCount func(sel SessionSelector) (int, error)
	// StructuredMessages lists structured messages filtered by kind.
	StructuredMessages func(sel SessionSelector, kind string, cursor, afterID int64, limit int) ([]protocol.StructuredMessage, bool, int64, error)
	// StructuredResolve 处理用户看板卡片（approve/reject/dismiss）：CAS 推进状态，
	// 首次处理时把回流消息投给发起 agent。幂等（重复处理 Duplicate=true，不再回流）。
	StructuredResolve func(senderID string, sel SessionSelector, input protocol.StructuredResolveInput) (*protocol.StructuredResolveResult, error)
	// Interactions connects the unified v6 Ask + Multi-Type Artifact + ReviewComments endpoints.
	Interactions *InteractionCallbacks

	// StructuredDelete 删除收件箱里的结构化消息（单条或批量，ids 上限 500）。
	// 只删 kind != '' 的结构化行，不会误删普通聊天消息。nil ⇒ 路由回 503。
	StructuredDelete func(sel SessionSelector, ids []int64) (int, error)

	// ── 长期记忆面板（/api/memory）──
	// 三个回调都是 nil 时路由回 503（显式不可用，不静默成功）。
	MemoryList   func(sel SessionSelector, memType string, limit int) ([]MemoryItem, error)
	MemoryUpdate func(sel SessionSelector, id int64, content, keywords, tags string, importance float64) error
	MemoryDelete func(sel SessionSelector, id int64) error

	// ── 跨会话活动流（通信视图性能重构）────────────────────────────────────
	//
	// 这两个回调**只打主库**：会话按 chat 分库（one session one DB）之后，跨会话
	// 读消息必须逐库打开，会话数一涨就线性恶化。活动索引（activity_index）与
	// 子代理注册表（interactive_agents）都在主库，视图因此与会话数无关。
	// 实现里**禁止**出现 GetOrCreateSession / OpenSessionDB / sessionDB()。
	//
	// ActivityList 返回最近的结构化活动（新→旧），within 为活跃窗口（如 72h），
	// kinds 为空表示全部结构化 kind。has_more 由多取一行判定。
	ActivityList func(limit int, within time.Duration, kinds []string) ([]ActivityEntry, bool, error)
	// AgentActivityList 返回活跃子代理（默认排除 unloaded），按 updated_at 倒序。
	AgentActivityList func(within time.Duration, includeUnloaded bool) ([]AgentActivityEntry, error)
	// SessionAgentsPage 返回按父会话作用域与游标分页的子代理列表（纯主库 O(1) 查询）。
	SessionAgentsPage func(q storage.SessionAgentsQuery) (storage.SessionAgentsPage, error)

	// ─── Unified push (system notifications) ───
	//
	// PushNotify publishes a semantic event for background delivery. It MUST be
	// non-blocking (the notifier only enqueues); nil = push disabled.
	// channel/web deliberately does not import the push package: serverapp
	// converts PushEvent to push.Event, keeping this layer transport-agnostic.
	PushNotify func(PushEvent)
	// PushRegister validates and stores a delivery target for the authenticated
	// user. senderID/userID come from the session cookie, never the body.
	PushRegister func(senderID string, userID int64, t storage.PushTarget) error
	// PushUnregister removes one of the caller's own targets.
	PushUnregister func(senderID string, userID int64, provider, address string) error
	// PushPresence marks a target as visible (active=true) or backgrounded.
	PushPresence func(provider, address string, active bool)
	// PushTest sends a test notification to the caller's targets; returns the
	// number of targets attempted.
	PushTest func(senderID string) (int, error)
	// PushConfig returns the public push configuration for the web client
	// (currently the VAPID public key). Enabled=false means WebPush is off.
	PushConfig func() map[string]any
	// PushSettings returns the persisted push settings (VAPID private masked).
	PushSettings func() map[string]any
	// PushSaveSettings validates/persists the settings and hot-swaps the push
	// layer; raw is the JSON body from the UI.
	PushSaveSettings func(raw json.RawMessage) error
}

// ActivityEntry 是 /api/activity 的 items 元素。
//
// 刻意不引用 storage 包的类型：channel 层只认这个对外契约（与
// UserChatWithPreview 同样的处理方式），字段名即 JSON 名。
type ActivityEntry struct {
	ChatID     string `json:"chat_id"`
	Channel    string `json:"channel"`
	MessageID  int64  `json:"message_id"`
	Kind       string `json:"kind"`
	SenderName string `json:"sender_name"`
	Summary    string `json:"summary"`
	CreatedAt  string `json:"created_at"`
}

// AgentActivityEntry 是 /api/agents 的 items 元素。
type AgentActivityEntry struct {
	AgentKey    string `json:"agent_key"`
	RoleName    string `json:"role_name"`
	Instance    string `json:"instance"`
	Status      string `json:"status"`
	UpdatedAt   string `json:"updated_at"`
	LastReplyAt string `json:"last_reply_at"`
}

// PushEvent is a transport-independent notification request. The push package
// renders it per provider (FCM data message, WebPush JSON, ...).
type PushEvent struct {
	Kind         string // ask_user | (empty for session state)
	Action       string // busy | idle | ... (session state only)
	Channel      string
	ChatID       string
	SenderID     string
	Title        string
	Body         string
	RequestID    string
	HighPriority bool
}

// UserChatWithPreview is a chatroom with metadata for API responses.
// This mirrors storage/sqlite.UserChatWithPreview to avoid channel→storage dependency.
type UserChatWithPreview struct {
	ChatID            string `json:"chat_id"`
	Channel           string `json:"channel,omitempty"` // channel name (e.g. "web", "cli", "feishu")
	Label             string `json:"label"`
	FirstPrompt       string `json:"first_prompt,omitempty"`
	WorkDir           string `json:"work_dir,omitempty"`
	Model             string `json:"model,omitempty"`
	LastActive        string `json:"last_active"` // RFC3339
	LastActiveNs      int64  `json:"last_active_ns,omitempty"`
	Preview           string `json:"preview"`
	IsCurrent         bool   `json:"is_current"`
	CreatedAt         string `json:"created_at,omitempty"` // RFC3339
	CreatedAtNs       int64  `json:"created_at_ns,omitempty"`
	SortOrder         int    `json:"sort_order,omitempty"`
	Pinned            bool   `json:"pinned,omitempty"`
	ArchivedAt        int64  `json:"archived_at,omitempty"`
	MessageCount      int    `json:"message_count,omitempty"`
	Type              string `json:"type,omitempty"` // "agent" for historical SubAgent tenant rows
	FullKey           string `json:"full_key,omitempty"`
	Role              string `json:"role,omitempty"`
	Instance          string `json:"instance,omitempty"`
	ParentChatID      string `json:"parent_chat_id,omitempty"`
	ParentChannel     string `json:"parent_channel,omitempty"`
	ForkUpToHistoryID int64  `json:"fork_upto_history_id,omitempty"`
	ForkTurnID        uint64 `json:"fork_turn_id,omitempty"`
	ForkKind          string `json:"fork_kind,omitempty"`
	LineageRootID     int64  `json:"lineage_root_id,omitempty"`
	LineageDepth      int    `json:"lineage_depth,omitempty"`
	Historical        bool   `json:"historical,omitempty"`
	// Running 必须**总是**序列化（false 也要在）：客户端用 `/api/session-tree`
	// 的 running 做权威对账；`omitempty` 会让 false 缺字段 ⇒ 客户端只能猜
	// "unknown"（丢一条 idle 就永久卡 busy）。缺字段 ≠ false 的历史口径已废弃。
	Running   bool                  `json:"running"`
	Status    string                `json:"status,omitempty"`
	Synthetic bool                  `json:"synthetic,omitempty"`
	Children  []UserChatWithPreview `json:"children,omitempty"`
}

// SessionsListCursor is the composite keyset pagination cursor for /api/sessions/list.
type SessionsListCursor struct {
	LastActiveNs int64  `json:"last_active_ns"`
	ChatID       string `json:"chat_id"`
	Channel      string `json:"channel,omitempty"`
}

// SessionsListRequest specifies filters and keyset cursor for POST /api/sessions/list.
type SessionsListRequest struct {
	Cursor   *SessionsListCursor `json:"cursor,omitempty"`
	Limit    int                 `json:"limit,omitempty"`
	Channel  string              `json:"channel,omitempty"`
	WorkDir  string              `json:"work_dir,omitempty"`
	Archived string              `json:"archived,omitempty"` // "exclude" (default) | "only" | "all"
}

// SessionProjectStat reports unarchived session count for a workspace directory.
type SessionProjectStat struct {
	WorkDir string `json:"work_dir"`
	Count   int    `json:"count"`
}

// SessionsListResponse is the payload returned by POST /api/sessions/list.
type SessionsListResponse struct {
	ActiveLive      []SessionTreeNode     `json:"active_live,omitempty"`
	Pinned          []SessionTreeNode     `json:"pinned,omitempty"`
	Sessions        []SessionTreeNode     `json:"sessions"`
	OrphanSubAgents []UserChatWithPreview `json:"orphan_subagents,omitempty"`
	HasMore         bool                  `json:"has_more"`
	NextCursor      *SessionsListCursor   `json:"next_cursor,omitempty"`
	ArchivedCount   int                   `json:"archived_count"`
	Projects        []SessionProjectStat  `json:"projects,omitempty"`
}

// SessionsSearchRequest specifies full-history recall parameters for POST /api/sessions/search.
type SessionsSearchRequest struct {
	Query           string `json:"query"`
	Channel         string `json:"channel,omitempty"`
	WorkDir         string `json:"work_dir,omitempty"`
	IncludeArchived bool   `json:"include_archived,omitempty"`
	ArchivedOnly    bool   `json:"archived_only,omitempty"`
	SinceDays       int    `json:"since_days,omitempty"`
	Deep            bool   `json:"deep,omitempty"`
	Limit           int    `json:"limit,omitempty"`
}

// SessionSearchHit represents a single matched session (and optional turn anchor) from /api/sessions/search.
type SessionSearchHit struct {
	Session   UserChatWithPreview `json:"session"`
	MatchedIn string              `json:"matched_in"` // "label" | "first_prompt" | "preview" | "work_dir" | "message"
	Snippet   string              `json:"snippet,omitempty"`
	TurnID    uint64              `json:"turn_id,omitempty"`
	MessageID int64               `json:"message_id,omitempty"`
	Score     float64             `json:"score,omitempty"`
}

// SessionsSearchResponse is the payload returned by POST /api/sessions/search.
type SessionsSearchResponse struct {
	Hits        []SessionSearchHit `json:"hits"`
	DeepScanned int                `json:"deep_scanned,omitempty"`
}

// SessionPeekRequest asks for read-only conversation excerpts around a turn.
type SessionPeekRequest struct {
	Channel string `json:"channel,omitempty"`
	ChatID  string `json:"chat_id"`
	TurnID  uint64 `json:"turn_id,omitempty"`
	Radius  int    `json:"radius,omitempty"`
}

// SessionPeekMessage is a lightweight message excerpt for SessionTimeMachine preview.
type SessionPeekMessage struct {
	ID        int64  `json:"id"`
	Role      string `json:"role"`
	Content   string `json:"content"`
	TurnID    uint64 `json:"turn_id,omitempty"`
	Timestamp string `json:"timestamp,omitempty"`
	Matched   bool   `json:"matched,omitempty"`
}

// SessionPeekResponse is returned by POST /api/sessions/peek.
type SessionPeekResponse struct {
	Session  UserChatWithPreview  `json:"session"`
	Messages []SessionPeekMessage `json:"messages"`
	TurnID   uint64               `json:"turn_id,omitempty"`
}

// SessionsArchiveBatchRequest specifies batch archive/unarchive criteria.
type SessionsArchiveBatchRequest struct {
	IdleDays  int               `json:"idle_days,omitempty"`
	Channel   string            `json:"channel,omitempty"`
	WorkDir   string            `json:"work_dir,omitempty"`
	Unarchive bool              `json:"unarchive,omitempty"`
	Chats     []SessionSelector `json:"chats,omitempty"`
}

// SessionTreeNode is a Web-only sidebar row. Children are SubAgent rows
// matched by the backend using the same parent identity rules as the TUI.
type SessionTreeNode struct {
	UserChatWithPreview
}

// SessionTreeResult is the Web-only sidebar tree response. OrphanSubAgents are
// returned separately instead of being silently dropped when a historical row's
// parent is not in the current main-session list.
type SessionTreeResult struct {
	Sessions        []SessionTreeNode     `json:"sessions"`
	OrphanSubAgents []UserChatWithPreview `json:"orphan_subagents,omitempty"`
	// HasMore reports whether more paginated web user_chats exist beyond the
	// requested offset/limit.
	HasMore bool `json:"has_more,omitempty"`
	// NextOffset is the offset to pass for the next page. It equals
	// offset + (web user_chats loaded this page). The default chat is not
	// paginated and never advances the offset.
	NextOffset int `json:"next_offset,omitempty"`
}

// HistorySnapshot is the Web-only /api/history response payload.
type HistorySnapshot struct {
	Messages          []protocol.HistoryMessage `json:"messages,omitempty"`
	Processing        bool                      `json:"processing,omitempty"`
	ActiveProgress    *protocol.ProgressEvent   `json:"active_progress,omitempty"`
	LastSeq           uint64                    `json:"last_seq,omitempty"`
	ChatID            string                    `json:"chat_id,omitempty"`
	Channel           string                    `json:"channel,omitempty"`
	HasMore           bool                      `json:"has_more,omitempty"`
	HasNewer          bool                      `json:"has_newer,omitempty"`
	OldestID          int64                     `json:"oldest_id,omitempty"`
	ForkUpToHistoryID int64                     `json:"fork_upto_history_id,omitempty"`
	ForkTurnID        uint64                    `json:"fork_turn_id,omitempty"`
	ParentChannel     string                    `json:"parent_channel,omitempty"`
	ParentChatID      string                    `json:"parent_chat_id,omitempty"`
	ParentLabel       string                    `json:"parent_label,omitempty"`
	ForkKind          string                    `json:"fork_kind,omitempty"`
	Visibility        string                    `json:"visibility,omitempty"`
}

// ChatForkRequest extends /api/chats/fork with optional branch point and mode ("fork" | "side").
type ChatForkRequest struct {
	SourceChannel string `json:"source_channel,omitempty"`
	SourceChatID  string `json:"source_chat_id"`
	Label         string `json:"label,omitempty"`
	UpToHistoryID int64  `json:"upto_history_id,omitempty"`
	Mode          string `json:"mode,omitempty"`
}

// ChatForkResponse is returned by /api/chats/fork.
type ChatForkResponse struct {
	ChatID            string `json:"chat_id"`
	Channel           string `json:"channel"`
	Mode              string `json:"mode,omitempty"`
	ForkUpToHistoryID int64  `json:"fork_upto_history_id,omitempty"`
	ForkTurnID        uint64 `json:"fork_turn_id,omitempty"`
	LineageRootID     int64  `json:"lineage_root_id,omitempty"`
	ParentChannel     string `json:"parent_channel,omitempty"`
	ParentChatID      string `json:"parent_chat_id,omitempty"`
}

// LineageNode represents one node in a session lineage DAG.
type LineageNode struct {
	TenantID           int64  `json:"tenant_id"`
	Channel            string `json:"channel"`
	ChatID             string `json:"chat_id"`
	Label              string `json:"label,omitempty"`
	CustomLabel        string `json:"custom_label,omitempty"`
	ParentTenantID     int64  `json:"parent_tenant_id,omitempty"`
	ParentChannel      string `json:"parent_channel,omitempty"`
	ParentChatID       string `json:"parent_chat_id,omitempty"`
	ForkUpToHistoryID  int64  `json:"fork_upto_history_id,omitempty"`
	ForkTurnID         uint64 `json:"fork_turn_id,omitempty"`
	ForkKind           string `json:"fork_kind,omitempty"`
	Visibility         string `json:"visibility"`
	LineageRootID      int64  `json:"lineage_root_id,omitempty"`
	LineageDepth       int    `json:"lineage_depth,omitempty"`
	Preview            string `json:"preview,omitempty"`
	FirstUserText      string `json:"first_user_text,omitempty"`
	FirstAssistantText string `json:"first_assistant_text,omitempty"`
	OwnTurnCount       int    `json:"own_turn_count,omitempty"`
	HasReply           bool   `json:"has_reply"`
	LastActiveNs       int64  `json:"last_active_ns,omitempty"`
	Running            bool   `json:"running"`
	IsCurrent          bool   `json:"is_current,omitempty"`
	Deleted            bool   `json:"deleted,omitempty"`
}

// RewindSibling represents one timeline option at a rewound turn branch point.
type RewindSibling struct {
	TenantID           int64  `json:"tenant_id"`
	ChatID             string `json:"chat_id"`
	Label              string `json:"label,omitempty"`
	CustomLabel        string `json:"custom_label,omitempty"`
	Preview            string `json:"preview,omitempty"`
	FirstUserText      string `json:"first_user_text,omitempty"`
	FirstAssistantText string `json:"first_assistant_text,omitempty"`
	OwnTurnCount       int    `json:"own_turn_count,omitempty"`
	HasReply           bool   `json:"has_reply"`
	LastActiveNs       int64  `json:"last_active_ns,omitempty"`
	Active             bool   `json:"active"`
}

// TurnBranchPoint aggregates branches (rewind timelines & child forks/sides) diverging from a turn.
type TurnBranchPoint struct {
	TurnID         uint64          `json:"turn_id"`
	RewindSiblings []RewindSibling `json:"rewind_siblings,omitempty"`
	Forks          []LineageNode   `json:"forks,omitempty"`
}

// ChatLineageResponse is returned by /api/chats/lineage.
type ChatLineageResponse struct {
	RootID       int64                      `json:"root_id"`
	Current      *LineageNode               `json:"current,omitempty"`
	ParentLabel  string                     `json:"parent_label,omitempty"`
	Nodes        []LineageNode              `json:"nodes"`
	SideSessions []LineageNode              `json:"side_sessions,omitempty"`
	BranchPoints map[uint64]TurnBranchPoint `json:"branch_points,omitempty"`
}

// RewindHistoryResult is the Web-only /api/history/rewind response payload.
type RewindHistoryResult struct {
	protocol.HistoryRewindResult
}

// CommandInfo is a JSON-friendly slash-command descriptor for Web completion.
type CommandInfo struct {
	Name        string   `json:"name"`
	Aliases     []string `json:"aliases,omitempty"`
	Description string   `json:"description,omitempty"`
}

// ChatRoom represents a conversation between the user and/or agents.
// Both human↔agent and agent↔agent conversations are ChatRooms.
type ChatRoom struct {
	ID       string `json:"id"`       // "main" for primary chat, "role/instance" for SubAgent
	Type     string `json:"type"`     // "main" (human↔agent) or "subagent" (agent↔agent)
	Label    string `json:"label"`    // Display name: "主会话" or "brainstorm/rt-1"
	Role     string `json:"role"`     // SubAgent role name (empty for main)
	Instance string `json:"instance"` // SubAgent instance ID (empty for main)
	Running  bool   `json:"running"`  // Is the SubAgent currently running?
	Preview  string `json:"preview"`  // Latest message/progress preview
	Members  string `json:"members"`  // "You ↔ Agent" or "reviewer ↔ qa"
}

// SessionInfo represents a snapshot of an interactive SubAgent session (for API responses).
// Deprecated: Use ChatRoom instead.
type SessionInfo = ChatRoom

// ---------------------------------------------------------------------------
// Hub: manages all WebSocket clients
// ---------------------------------------------------------------------------

// Hub 管理所有 WebSocket 连接。
// ---------------------------------------------------------------------------
// WebChannel: implements Channel interface
// ---------------------------------------------------------------------------

// WebChannel Web 渠道实现
type WebChannel struct {
	config   WebChannelConfig
	msgBus   *bus.MessageBus
	hub      *Hub
	server   *http.Server
	listener net.Listener

	// Callbacks from main
	callbacks WebCallbacks

	// Auth
	sessions      map[string]sessionInfo // token → sessionInfo
	sessionsMu    sync.RWMutex
	previewMu     sync.Mutex
	previewGrants map[string]*previewGrant
	loginRateMu   sync.Mutex
	loginFailures map[string][]time.Time

	// Per-session SSE heartbeat live broadcast deduplication
	heartbeatLiveMu   sync.Mutex
	heartbeatLiveLast map[string]time.Time

	// store is the backend-agnostic storage layer (SQLite adapter or PG) — the
	// single handle for user settings, tenants, sessions and web-user auth.
	store storage.Storage

	// Inbound request dedup
	inboundRequests   map[inboundRequestKey]*inboundRequestState
	inboundRequestsMu sync.Mutex

	// interjectedRequests: ⚡ interject dedup (CR#6) — REST timeout retry with
	// the same msg.ID must not re-inject the synthetic tool (each attempt would
	// deliver a fresh user_interrupt into the active turn). requestID → marked
	// time; TTL retention mirrors inboundRequests (swept on lookup).
	interjectedRequests   map[string]time.Time
	interjectedRequestsMu sync.Mutex

	// Lifecycle
	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup

	// rpcObs 是 /api/rpc 的按 method 延迟观测（见 web_rpc_stats.go）。
	// 零值可用，不需要在构造函数里初始化。
	rpcObs rpcObservability

	// reqTiming 是 HTTP 中间件的慢请求分档计数（见 requestTimingBuckets）。
	// 零值可用。
	reqTiming requestTimingBuckets

	// cancelWait overrides the POST /api/cancel blocking bound (0 = the
	// production default cancelWaitTimeout). Tests shrink it so the timeout
	// path can be exercised without waiting 5 real seconds.
	cancelWait time.Duration

	// PTY manager for web terminals
	ptyMgr *ptyManager

	// Static files (external directory)
	staticDir string

	// Plugin web module directories (plugins/<id>/web served at /plugins/<id>/web/*).
	// Populated from PluginManager's discovery dirs; nil means plugin static
	// serving is disabled.
	pluginDirs []string

	// Working directory (workspace) — used to copy uploaded files into sandbox-accessible path
	workDir string

	// OSS provider for file storage (local or qiniu)
	ossProvider OSSProvider

	// Event stream buffer — per chatID monotonic seq + ring buffer for replay
	evtBuf   map[string]*eventStream
	evtBufMu sync.Mutex

	// chatSeqs holds the SINGLE per-chat frame counter shared by every route of
	// the same chat (STATE-MODEL C-1). Key: bare chat id (channel prefix
	// stripped) — a chat mounted on both `web\0X` and `agent\0X` shares one
	// numbering instead of two independently advancing counters.
	chatSeqs  map[string]*chatSeqCounter
	chatSeqMu sync.Mutex

	// Per-user current session (multi-chatroom + cross-channel support).
	// Key: senderID, Value: SessionSelector (channel + chatID).
	// Defaults to {Channel:"web", ChatID:senderID} if not set.
	userCurrentSession   map[string]SessionSelector
	userCurrentSessionMu sync.RWMutex

	// Plugin widget registry (injected via WidgetSubscriber). Non-nil only
	// when the plugin system is enabled and this channel was wired.
	widgetReg     *plugin.WidgetRegistry
	widgetZonesMu sync.Mutex
	lastWebZones  map[string]plugin.WebWidgetZones // chatID → structured zones (incremental push)

	// Web UI component registry (web_ui protocol, phase 2). Injected from the
	// agent's WebUIRegistry; read during NotifyWidgetsUpdated and merged into
	// the web_widgets push.
	webUIReg *plugin.WebUIRegistry
}

type sessionInfo struct {
	userID   int
	username string
	expires  time.Time
}

// Compile-time interface assertions.
var _ ch.SessionStateSender = (*WebChannel)(nil)
var _ ch.WidgetSubscriber = (*WebChannel)(nil)

// SetWidgetRegistry implements ch.WidgetSubscriber. Injects the plugin widget
// registry used for structured (non-ANSI) web rendering.
func (wc *WebChannel) SetWidgetRegistry(wr *plugin.WidgetRegistry) {
	wc.widgetReg = wr
}

// SetWebUIRegistry injects the web UI component registry (web_ui protocol).
// Declared components are merged into the web_widgets push alongside zones.
func (wc *WebChannel) SetWebUIRegistry(reg *plugin.WebUIRegistry) {
	wc.webUIReg = reg
}

// NotifyWidgetsUpdated implements ch.WidgetSubscriber. Renders structured
// widget zones per web-subscribed chatID and pushes incremental updates via
// the SSE/WS hub (MsgTypeWebWidgets).
func (wc *WebChannel) NotifyWidgetsUpdated() {
	if wc.widgetReg == nil {
		return
	}
	// Collect web-subscribed chatIDs from the shared hub.
	wc.hub.mu.RLock()
	chatIDs := make([]string, 0, len(wc.hub.subs))
	for routeKey := range wc.hub.subs {
		channelName, chatID, ok := parseSessionRouteKey(routeKey)
		if !ok || channelName != "web" {
			continue
		}
		chatIDs = append(chatIDs, chatID)
	}
	wc.hub.mu.RUnlock()

	for _, chatID := range chatIDs {
		zones := plugin.RenderSessionWebWidgets(wc.widgetReg, wc.widgetCWDFor, chatID)

		// Merge web UI component declarations (web_ui protocol) into the push.
		var components []plugin.WebUIComponent
		if wc.webUIReg != nil {
			components = wc.webUIReg.Components()
		}

		// Incremental: skip if nothing changed for this chatID.
		wc.widgetZonesMu.Lock()
		changed := true
		if prev, ok := wc.lastWebZones[chatID]; ok {
			changed = !webWidgetZonesEqual(prev, zones)
		}
		if !changed && len(components) == 0 {
			wc.widgetZonesMu.Unlock()
			continue
		}
		if wc.lastWebZones == nil {
			wc.lastWebZones = make(map[string]plugin.WebWidgetZones)
		}
		wc.lastWebZones[chatID] = zones
		wc.widgetZonesMu.Unlock()

		payload := struct {
			Zones      plugin.WebWidgetZones   `json:"zones,omitempty"`
			Components []plugin.WebUIComponent `json:"components,omitempty"`
			Revision   int                     `json:"revision,omitempty"`
		}{Zones: zones, Components: components}
		b, _ := json.Marshal(payload)
		wsMsg := protocol.WSMessage{
			Type:    protocol.MsgTypeWebWidgets,
			TS:      time.Now().Unix(),
			ChatID:  chatID,
			Content: string(b),
		}
		_ = wc.hub.sendToSession("web", chatID, wsMsg) // best-effort push
	}
}

// pushWidgetsForChat force-pushes the full widget snapshot for one chatID,
// ignoring the incremental cache (used on client connect for initial load).
func (wc *WebChannel) pushWidgetsForChat(chatID string) {
	if wc.widgetReg == nil || chatID == "" {
		return
	}
	zones := plugin.RenderSessionWebWidgets(wc.widgetReg, wc.widgetCWDFor, chatID)

	var components []plugin.WebUIComponent
	if wc.webUIReg != nil {
		components = wc.webUIReg.Components()
	}

	wc.widgetZonesMu.Lock()
	if wc.lastWebZones == nil {
		wc.lastWebZones = make(map[string]plugin.WebWidgetZones)
	}
	wc.lastWebZones[chatID] = zones
	wc.widgetZonesMu.Unlock()

	payload := struct {
		Zones      plugin.WebWidgetZones   `json:"zones,omitempty"`
		Components []plugin.WebUIComponent `json:"components,omitempty"`
		Revision   int                     `json:"revision,omitempty"`
	}{Zones: zones, Components: components}
	b, _ := json.Marshal(payload)
	wsMsg := protocol.WSMessage{
		Type:    protocol.MsgTypeWebWidgets,
		TS:      time.Now().Unix(),
		ChatID:  chatID,
		Content: string(b),
	}
	_ = wc.hub.sendToSession("web", chatID, wsMsg) // best-effort push
}

// widgetCWDFor resolves the working directory for a web session using the
// injected GetCWD callback (best-effort; empty on error or missing callback).
func (wc *WebChannel) widgetCWDFor(chatID string) string {
	if wc.callbacks.GetCWD == nil {
		return ""
	}
	// Find a client subscribed to this chatID to use as the sender identity.
	senderID := ""
	wc.hub.mu.RLock()
	routeKey := sessionRouteKey("web", chatID)
	for cid := range wc.hub.subs[routeKey] {
		if c := wc.hub.conns[cid]; c != nil && c.userID != "" {
			senderID = c.userID
			break
		}
	}
	wc.hub.mu.RUnlock()
	if senderID == "" {
		return ""
	}
	cwd, err := wc.callbacks.GetCWD(senderID, SessionSelector{Channel: "web", ChatID: chatID})
	if err != nil {
		return ""
	}
	return cwd
}

// webWidgetZonesEqual compares two structured zone maps (order-insensitive).
func webWidgetZonesEqual(a, b plugin.WebWidgetZones) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if av[i] != bv[i] {
				return false
			}
		}
	}
	return true
}

// SendSessionState implements ch.SessionStateSender.
// Events are route-scoped. SubAgent lifecycle also reaches the canonical child
// route used by browser Agent panels.
// Sidebar fan-out: lightweight state events additionally reach ALL web clients
// (seq=0 control broadcast; subscribers of the event's own route are excluded —
// they receive the sequenced, replayable copy). The session tree is a user-level
// view: busy/idle/created/deleted/renamed and SubAgent lifecycle for session A
// must reach a browser currently viewing session B, but route-scoped delivery
// never reaches it — the sidebar only updated on the next tree refresh (user
// report: "侧边栏会话状态经常落后 / 有了 subagent 侧边栏不显示").
func (wc *WebChannel) SendSessionState(ev protocol.SessionEvent) {
	// 出站也统一规范化：事件可能由内部以全键构造；消费方（客户端 chat 过滤、
	// 路由键、会话树）只认裸 id。保持"同一会话只有一种字符串形态"。
	ev.ChatID = canonicalChatID(ev.Channel, ev.ChatID)
	// Top-level ChatID: the message is SELF-DESCRIBING — every consumer
	// (normalizeEvent's chat filter, matchesChatID Layer 1, debugging/DB dumps)
	// resolves ownership from the top level without knowing where the event
	// type nests it. Historical bug (2026-09 "cancel one panel froze the
	// other"): ChatID was only in msg.Session.ChatID, the frontend
	// normalizeEvent only checked the top level, and the user-level fan-out
	// (broadcastSessionStateToWebClients) delivered session B's idle to panel
	// A's connection → A's ChatStore froze A's own live turn.
	msg := protocol.WSMessage{
		Type:    protocol.MsgTypeSession,
		TS:      time.Now().Unix(),
		ChatID:  ev.ChatID,
		Session: &ev,
	}
	wc.hub.broadcastSessionState(ev.Channel, ev.ChatID, msg)
	if isSubAgentLifecycle(ev) && ev.Channel != "cli" {
		wc.hub.broadcastSessionState("agent", ev.SessionKey, msg)
	}
	if isSidebarSessionEvent(ev) {
		exclude := []string{sessionRouteKey(ev.Channel, ev.ChatID)}
		if isSubAgentLifecycle(ev) && ev.SessionKey != "" && ev.Channel != "cli" {
			exclude = append(exclude, sessionRouteKey("agent", ev.SessionKey))
		}
		wc.hub.broadcastSessionStateToWebClients(msg, exclude...)
	}
	// Unified push: only web sessions; the Notifier turns busy→idle into a
	// completion notification and ignores every other action.
	if ev.Channel == "web" {
		wc.notifyPush(PushEvent{
			Action: ev.Action, Channel: ev.Channel, ChatID: ev.ChatID, SenderID: ev.SenderID,
		})
	}
}

// isSidebarSessionEvent reports whether the event is a lightweight sidebar state
// change every web client should see. Heavyweight/barrier events stay
// route-scoped: history_rewound resets per-route replay streams and must not
// bypass route sequencing.
func isSidebarSessionEvent(ev protocol.SessionEvent) bool {
	switch ev.Action {
	case "busy", "idle", "created", "deleted", "renamed", "subagent_started", "subagent_stopped":
		return true
	}
	return false
}

// SendQueueState implements channel.QueueStateSender — broadcasts the pending
// queue snapshot (Staging Tray data source) to the session's SSE/WS
// subscribers. Full-snapshot semantics: the frontend replaces, never merges.
func (wc *WebChannel) SendQueueState(channelName, chatID string, payload *protocol.QueueStatePayload) {
	chatID = canonicalChatID(channelName, chatID)
	// Top-level ChatID: self-describing message (same contract as
	// SendSessionState — consumers resolve ownership from the top level).
	msg := protocol.WSMessage{
		Type:       protocol.MsgTypeQueueState,
		TS:         time.Now().Unix(),
		ChatID:     chatID,
		QueueState: payload,
	}
	// Route-scoped: same routing as user messages (agent channel + chatID).
	wc.hub.sendToSession(channelName, chatID, msg)
}

// askUserResolvedMessage builds the transport envelope for an
// AskUserResolvedEvent. The event travels as FLAT envelope fields
// (channel/chat_id/request_id/reason) — the wire contract shared with the Web
// front-end (web/src/types/shared.ts reads msg.reason / msg.chat_id directly;
// the self-describing top-level doctrine applies). ChatID is set at the top
// level so every consumer (filters, replays, debugging) resolves ownership
// there.
func askUserResolvedMessage(ev protocol.AskUserResolvedEvent) protocol.WSMessage {
	if ev.Channel == "" {
		ev.Channel = "web"
	}
	return protocol.WSMessage{
		Type:                        protocol.MsgTypeAskUserResolved,
		TS:                          time.Now().Unix(),
		Channel:                     ev.Channel,
		ChatID:                      ev.ChatID,
		AskUserResolvedRequestID:    ev.RequestID,
		AskUserResolvedReason:       ev.Reason,
		AskUserResolvedCancelReason: ev.CancelReason,
	}
}

// SendAskUserResolved implements ch.AskUserResolvedSender — the live publish
// gate for "this pending AskUser prompt is no longer valid". It broadcasts to
// EVERY client of the session's route (WS + SSE, all tabs/devices): the
// pending prompt is session-level state, so one client answering/cancelling
// must collapse the panel everywhere.
//
// Deliberately NOT gated on WithPendingAskUser: the invalidation describes a
// transition that already happened (wave A emits it AFTER the pending was
// cleared), and a gate would both invert the meaning (deliver only when a
// pending still exists) and drag the agent's pending lock into this path.
// Delivery is repeat-safe — clients keyed by request_id treat repeats as
// no-ops (see protocol.AskUserResolvedEvent).
func (wc *WebChannel) SendAskUserResolved(ev protocol.AskUserResolvedEvent) {
	if ev.ChatID == "" {
		log.WithField("event", "ask_user_resolved").Debug("Web ask_user_resolved without chat_id, dropped")
		return
	}
	if wc.hub == nil {
		return
	}
	if ev.Channel == "" {
		ev.Channel = "web"
	}
	msg := askUserResolvedMessage(ev)
	wc.hub.sendToSession(ev.Channel, ev.ChatID, msg)
}

func isSubAgentLifecycle(ev protocol.SessionEvent) bool {
	return ev.SessionKey != "" && (ev.Action == "subagent_started" || ev.Action == "subagent_stopped")
}

// SessionSelector holds the active channel + chatID for cross-channel browsing.
type SessionSelector struct {
	Channel string `json:"channel"`
	ChatID  string `json:"chat_id"`
}

// NewWebChannel 创建 Web 渠道
func NewWebChannel(cfg WebChannelConfig, msgBus *bus.MessageBus) *WebChannel {
	wc := &WebChannel{
		config:              cfg,
		msgBus:              msgBus,
		hub:                 newHub(),
		sessions:            make(map[string]sessionInfo),
		store:               cfg.Store,
		stopCh:              make(chan struct{}),
		ptyMgr:              newPtyManager(),
		inboundRequests:     make(map[inboundRequestKey]*inboundRequestState),
		interjectedRequests: make(map[string]time.Time),
		userCurrentSession:  make(map[string]SessionSelector),
	}
	wc.hub.seqFn = wc.stampAndBuffer
	wc.hub.resetReplayFn = wc.clearReplayStream
	return wc
}

// webAuth returns the backend-agnostic web-user auth store (web_users),
// derived lazily from the wired storage layer. Nil when no storage was wired
// (API-only test channels) — the auth endpoints require a store.
func (wc *WebChannel) webAuth() storage.WebAuthStore {
	if wc.store == nil {
		return nil
	}
	return wc.store.Config()
}

// Hub returns the web channel's hub for sharing with other channels.
func (wc *WebChannel) Hub() *Hub {
	return wc.hub
}

// SetStaticDir sets the directory for serving frontend static files.
func (wc *WebChannel) SetStaticDir(dir string) {
	if dir != "" {
		wc.staticDir = filepath.Clean(dir)
	}
}

// SetPluginDirs sets the plugin discovery directories for serving plugin web
// modules at /plugins/<id>/web/*. Empty list disables plugin static serving.
func (wc *WebChannel) SetPluginDirs(dirs []string) {
	wc.pluginDirs = append([]string(nil), dirs...)
}

// SetWorkDir sets the working directory for sandbox file access.
func (wc *WebChannel) SetWorkDir(dir string) {
	if dir != "" {
		wc.workDir = filepath.Clean(dir)
	}
}

// SetOSSProvider sets the OSS provider for file storage.
func (wc *WebChannel) SetOSSProvider(p OSSProvider) {
	wc.ossProvider = p
}

// SetCallbacks injects callback functions from main for API endpoints.
func (wc *WebChannel) SetCallbacks(cb WebCallbacks) {
	wc.callbacks = cb
}

// SetRPCHandler sets or replaces the RPC handler. Used to wire the handler
// after the dispatcher and message bus are available.
func (wc *WebChannel) SetRPCHandler(fn func(method string, params json.RawMessage, identity RPCIdentity) (json.RawMessage, error)) {
	wc.callbacks.RPCHandler = fn
}

// rpcCall invokes a server-side RPC method via the injected RPCHandler.
// It marshals params to JSON, calls the handler, and unmarshals the result.
func (wc *WebChannel) rpcCall(method string, params any, result any) error {
	if wc.callbacks.RPCHandler == nil {
		return fmt.Errorf("RPC handler not configured")
	}
	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("marshal params: %w", err)
	}
	resp, err := wc.callbacks.RPCHandler(method, paramsJSON, RPCIdentity{SenderID: "web_admin"})
	if err != nil {
		return err
	}
	if result != nil && len(resp) > 0 {
		if err := json.Unmarshal(resp, result); err != nil {
			return fmt.Errorf("unmarshal result: %w", err)
		}
	}
	return nil
}

// rpcCallAs invokes a server-side RPC method using the real sender identity
// extracted from the HTTP request, instead of the hardcoded "web_admin".
// Use this for RPC calls that depend on per-user data (e.g. skill path
// validation, which checks user-specific skill directories).
func (wc *WebChannel) rpcCallAs(r *http.Request, method string, params any, result any) error {
	if wc.callbacks.RPCHandler == nil {
		return fmt.Errorf("RPC handler not configured")
	}
	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("marshal params: %w", err)
	}
	identity := wc.rpcIdentityFromRequest(r)
	resp, err := wc.callbacks.RPCHandler(method, paramsJSON, identity)
	if err != nil {
		return err
	}
	if result != nil && len(resp) > 0 {
		if err := json.Unmarshal(resp, result); err != nil {
			return fmt.Errorf("unmarshal result: %w", err)
		}
	}
	return nil
}

func (wc *WebChannel) Name() string { return "web" }

// ---------------------------------------------------------------------------
// Start / Stop
// ---------------------------------------------------------------------------

// Start 启动 Web 渠道 HTTP server
func (wc *WebChannel) Start() error {
	mux := wc.newServeMux()

	addr := fmt.Sprintf("%s:%d", wc.config.Host, wc.config.Port)
	// Use custom listener with SO_REUSEADDR to avoid "address already in use"
	// after unclean shutdown (e.g., SIGKILL, crash).
	lc := net.ListenConfig{Control: func(network, address string, c syscall.RawConn) error {
		return c.Control(func(fd uintptr) {
			setReuseAddr(fd)
		})
	}}
	ln, err := lc.Listen(context.Background(), "tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	wc.listener = ln

	wc.server = &http.Server{
		Addr:              addr,
		Handler:           CompressionMiddleware(wc.requestTimingMiddleware(wc.securityHeadersMiddleware(mux))),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	log.WithFields(log.Fields{
		"host": wc.config.Host,
		"port": wc.config.Port,
	}).Info("Web channel starting...")

	// Start cleanup goroutine for expired sessions
	wc.wg.Add(1)
	go wc.sessionCleanup()

	// Start the per-method /api/rpc latency reporter (see web_rpc_stats.go).
	// reportCh 必须在这里创建（reporter 启动前），阈值信号才有落点。
	wc.rpcObs.reportCh = make(chan struct{}, 1)
	wc.wg.Add(1)
	go wc.rpcStatsReporter()

	// Start PTY manager (idle reaper)
	wc.ptyMgr.Start()

	err = wc.server.Serve(wc.listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (wc *WebChannel) newServeMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/preview/authorize", wc.handlePreviewConsent)
	mux.HandleFunc("/preview/authorize.js", wc.handlePreviewConsent)
	mux.HandleFunc("/api/preview/authorize", wc.handlePreviewAuthorize)
	mux.HandleFunc("/api/preview/session", wc.handlePreviewSession)
	mux.HandleFunc("/api/preview/revoke", wc.handlePreviewRevoke)
	mux.HandleFunc("/ws", wc.handleWS)
	mux.HandleFunc("/api/sse", wc.authMiddleware(wc.handleSSE))

	mux.HandleFunc("/api/auth/register", limitBodySize(postOnly(wc.handleRegister)))
	mux.HandleFunc("/api/auth/login", limitBodySize(postOnly(wc.handleLogin)))
	mux.HandleFunc("/api/auth/logout", postOnly(wc.handleLogout))
	mux.HandleFunc("/api/auth/config", postOnly(wc.handleAuthConfig))

	mux.HandleFunc("/api/message", wc.authenticatedPOST(wc.handleMessage))
	mux.HandleFunc("/api/cancel", wc.authenticatedPOST(wc.handleCancel))
	mux.HandleFunc("/api/queue/list", wc.authenticatedPOST(wc.handleQueueList))
	mux.HandleFunc("/api/queue/cancel", wc.authenticatedPOST(wc.handleQueueCancel))
	mux.HandleFunc("/api/queue/reorder", wc.authenticatedPOST(wc.handleQueueReorder))
	// 结构化消息（sendmessage-structured）：/api/message 已在上方注册（kind/payload
	// 分支由 handleMessage 转发）；这里补回答、收件箱、按 kind 查询。
	mux.HandleFunc("/api/answer", wc.authenticatedPOST(wc.handleStructuredAnswer))
	mux.HandleFunc("/api/inbox", wc.authMiddleware(wc.handleInbox))
	// 用户看板卡片处理（to="user" 闭环）：approve / reject / dismiss。
	mux.HandleFunc("/api/inbox/resolve", wc.authenticatedPOST(wc.handleInboxResolve))
	mux.HandleFunc("/api/inbox/delete", wc.authenticatedPOST(wc.handleInboxDelete))
	mux.HandleFunc("/api/memory", wc.authMiddleware(wc.handleMemoryList))
	mux.HandleFunc("/api/memory/update", wc.authenticatedPOST(wc.handleMemoryUpdate))
	mux.HandleFunc("/api/memory/delete", wc.authenticatedPOST(wc.handleMemoryDelete))
	// 跨会话活动流（通信视图性能重构）：只读主库索引表，绝不打开会话分库。
	//   /api/activity —— 最近的 report/decision/answer/... 摘要流
	//   /api/agents   —— 活跃子代理（默认不含 unloaded）
	mux.HandleFunc("/api/activity", wc.authMiddleware(wc.handleActivity))
	mux.HandleFunc("/api/agents", wc.authMiddleware(wc.handleAgentActivity))
	mux.HandleFunc("/api/messages", wc.authMiddleware(wc.handleStructuredMessages))
	mux.HandleFunc("/api/feedback", wc.authMiddleware(wc.handleFeedback))
	mux.HandleFunc("/api/turn-diff", wc.authMiddleware(wc.handleTurnDiff))
	mux.HandleFunc("/api/turn-diff/revert", wc.authenticatedPOST(wc.handleTurnDiffRevert))
	// Unified v6 interactions: AskCard + Multi-Type Artifact + ReviewComments
	mux.HandleFunc("/api/asks", wc.authMiddleware(wc.handleAsks))
	mux.HandleFunc("/api/asks/", wc.authMiddleware(wc.handleAskByID))
	mux.HandleFunc("/api/artifacts", wc.authMiddleware(wc.handleArtifacts))
	mux.HandleFunc("/api/artifacts/", wc.authMiddleware(wc.handleArtifactByID))
	mux.HandleFunc("/api/review-comments", wc.authMiddleware(wc.handleReviewComments))
	mux.HandleFunc("/api/review-comments/", wc.authMiddleware(wc.handleReviewCommentSubpath))
	mux.HandleFunc("/api/rpc", wc.authenticatedPOST(wc.handleRPC))
	// Per-method /api/rpc latency snapshot (n / p50 / p95 / p99), see web_rpc_stats.go.
	mux.HandleFunc("/api/rpc-stats", wc.authMiddleware(wc.handleRPCStats))
	// Unified push (system notifications): one generic surface for every
	// provider (FCM / WebPush / APNs / Feishu).
	mux.HandleFunc("/api/push/register", wc.authenticatedPOST(wc.handlePushRegister))
	mux.HandleFunc("/api/push/unregister", wc.authenticatedPOST(wc.handlePushUnregister))
	mux.HandleFunc("/api/push/presence", wc.authenticatedPOST(wc.handlePushPresence))
	mux.HandleFunc("/api/push/test", wc.authenticatedPOST(wc.handlePushTest))
	mux.HandleFunc("/api/push/config", wc.authenticatedPOST(wc.handlePushConfig))
	mux.HandleFunc("/api/push/settings", wc.authMiddleware(wc.handlePushSettings))
	// Plugin file storage — 鉴权 serve（上传/列表/删除/下载，通用协议）。
	mux.HandleFunc("/api/plugin-files/upload", wc.authMiddleware(postOnly(wc.handlePluginFileUpload)))
	mux.HandleFunc("/api/plugin-files/", wc.authMiddleware(wc.handlePluginFiles))
	// Shared artifacts (generic, plugin-facing). create/list/revoke are
	// authenticated — publishing a public link is an explicit act. The GET is
	// deliberately NOT authenticated: the token is the credential, and the whole
	// point is that the link works for someone with no account.
	mux.HandleFunc("/api/share/create", wc.authenticatedPOST(wc.handleShareCreate))
	mux.HandleFunc("/api/share/list", wc.authenticatedPOST(wc.handleShareList))
	mux.HandleFunc("/api/share/revoke", wc.authenticatedPOST(wc.handleShareRevoke))
	mux.HandleFunc("/api/share/", wc.handleShareGet)

	mux.HandleFunc("/api/history", wc.authenticatedPOST(wc.handleHistory))
	mux.HandleFunc("/api/history/outline", wc.authenticatedPOST(wc.handleHistoryOutline))
	mux.HandleFunc("/api/history/rewind", wc.authenticatedPOST(wc.handleHistoryRewind))
	// Fold view（docs/plan-history-fold-windowing.md §3.2/§3.3）：内层区域分页取回 +
	// 按需工具详情。与 /api/history 同鉴权/属主校验（resolveAPISession）。
	mux.HandleFunc("/api/regions", wc.authenticatedPOST(wc.handleRegions))
	mux.HandleFunc("/api/iteration_detail", wc.authenticatedPOST(wc.handleIterationDetail))
	mux.HandleFunc("/api/timeline", wc.authMiddleware(wc.handleTimeline))
	mux.HandleFunc("/api/timeline/detail", wc.authenticatedPOST(wc.handleTimelineDetail))
	mux.HandleFunc("/api/timeline/{seq}", wc.authMiddleware(wc.handleTimelineDetail))
	mux.HandleFunc("/api/search", wc.authenticatedPOST(wc.handleSearchPOST))

	mux.HandleFunc("/api/settings", wc.authenticatedPOST(wc.handleSettingsPOST))
	mux.HandleFunc("/api/llm-config", wc.authenticatedPOST(wc.handleLLMConfigPOST))
	mux.HandleFunc("/api/session/status", wc.authenticatedPOST(wc.handleSessionStatus))
	// 状态机权威读取（STATE-MODEL §2.4/§3.5）：按对象取权威，替代帧重放。
	//   /api/iteration  —— 单迭代权威块（pullIter）
	//   /api/turn       —— 单回合权威块 + 收尾（pullTurn）
	//   /api/session-state —— 整会话快照 + (epoch, seq)（snapshot）
	mux.HandleFunc("/api/iteration", wc.authMiddleware(wc.handleStateIteration))
	mux.HandleFunc("/api/turn", wc.authMiddleware(wc.handleStateTurn))
	mux.HandleFunc("/api/session-state", wc.authMiddleware(wc.handleSessionState))

	mux.HandleFunc("/api/runners/list", wc.authenticatedPOST(wc.handleRunnersListPOST))
	mux.HandleFunc("/api/runners/create", wc.authenticatedPOST(wc.handleRunnersCreatePOST))

	mux.HandleFunc("/api/files/upload", wc.authenticatedPOST(wc.handleFileUpload))
	mux.HandleFunc("/api/files/download", wc.authMiddleware(wc.handleFileDownload))
	// viewimg: serves view_image tool images from ~/.xbot/view_images/
	// (cookie-auth browser endpoint for the markdown references the engine
	// injects; the LLM resolver reads the same files from disk).
	mux.HandleFunc("/api/files/viewimg/", wc.authMiddleware(wc.handleViewImage))

	// Terminal (PTY) endpoints
	mux.HandleFunc("/api/terminal/create", wc.authenticatedPOST(wc.handleTerminalCreate))
	mux.HandleFunc("/api/terminal/list", wc.authenticatedPOST(wc.handleTerminalList))
	mux.HandleFunc("/api/terminal/{tid}/delete", wc.authenticatedPOST(wc.handleTerminalDelete))
	mux.HandleFunc("/ws/terminal", wc.authMiddleware(wc.handleTerminalWS))

	mux.HandleFunc("/api/fs/list", wc.authenticatedPOST(wc.handleFsListPOST))
	mux.HandleFunc("/api/fs/read", wc.authenticatedPOST(wc.handleFsReadPOST))
	mux.HandleFunc("/api/fs/write", wc.authenticatedPOST(wc.handleFsWritePOST))
	mux.HandleFunc("/api/session/mode", wc.authMiddleware(wc.handleSessionMode))
	mux.HandleFunc("/api/fs/raw", wc.authMiddleware(wc.handleFsRaw))
	mux.HandleFunc("/api/fs/search", wc.authenticatedPOST(wc.handleFsSearchPOST))

	mux.HandleFunc("/api/chats/list", wc.authenticatedPOST(wc.handleChatsListPOST))
	mux.HandleFunc("/api/chats/create", wc.authenticatedPOST(wc.handleChatsCreatePOST))
	mux.HandleFunc("/api/chats/fork", wc.authenticatedPOST(wc.handleChatsForkPOST))
	mux.HandleFunc("/api/chats/promote", wc.authenticatedPOST(wc.handleChatsPromotePOST))
	mux.HandleFunc("/api/chats/lineage", wc.authenticatedPOST(wc.handleChatsLineagePOST))
	mux.HandleFunc("/api/chats/switch-branch", wc.authenticatedPOST(wc.handleChatsSwitchBranchPOST))
	mux.HandleFunc("/api/chats/rename-branch", wc.authenticatedPOST(wc.handleChatsRenameBranchPOST))
	mux.HandleFunc("/api/chats/delete-branch", wc.authenticatedPOST(wc.handleChatsDeleteBranchPOST))
	mux.HandleFunc("/api/chats/promote-branch", wc.authenticatedPOST(wc.handleChatsPromoteBranchPOST))
	mux.HandleFunc("/api/chats/reorder", wc.authenticatedPOST(wc.handleChatsReorderPOST))
	mux.HandleFunc("/api/chats/{chatID}/switch", wc.authenticatedPOST(wc.handleChatSwitchPOST))
	mux.HandleFunc("/api/chats/{chatID}/rename", wc.authenticatedPOST(wc.handleChatRename))
	mux.HandleFunc("/api/chats/{chatID}/delete", wc.authenticatedPOST(wc.handleChatDeletePOST))
	mux.HandleFunc("/api/chats/{chatID}/pin", wc.authenticatedPOST(wc.handleChatPinPOST))
	mux.HandleFunc("/api/chats/{chatID}/archive", wc.authenticatedPOST(wc.handleChatArchivePOST))
	mux.HandleFunc("/api/session-tree", wc.authenticatedPOST(wc.handleSessionTreePOST))
	mux.HandleFunc("/api/sessions/list", wc.authenticatedPOST(wc.handleSessionsListPOST))
	mux.HandleFunc("/api/sessions/search", wc.authenticatedPOST(wc.handleSessionsSearchPOST))
	mux.HandleFunc("/api/sessions/peek", wc.authenticatedPOST(wc.handleSessionPeekPOST))
	mux.HandleFunc("/api/sessions/archive-batch", wc.authenticatedPOST(wc.handleSessionsArchiveBatchPOST))

	// Agent 通信指挥室（群组可视化）：真实 REST + group.message 事件。
	wc.registerGroupRoutes(mux)

	// Channel discovery — the surviving piece of the removed account-identity
	// endpoints. The frontend ActivityBar uses the discovered channel list to
	// show channel icons (including plugin channels like github/gitlab).
	mux.HandleFunc("/api/channels/list", wc.authenticatedPOST(wc.handleChannelsPOST))

	// Lightweight task list endpoints — split from /api/session/status so
	// the frequently-polled status endpoint doesn't bundle large payloads
	// (e.g. completed bg task output ~1MB).
	mux.HandleFunc("/api/cron/list", wc.authenticatedPOST(wc.handleCronListPOST))
	mux.HandleFunc("/api/cron/remove", wc.authenticatedPOST(wc.handleCronRemovePOST))
	mux.HandleFunc("/api/tasks/list", wc.authenticatedPOST(wc.handleTasksListPOST))
	mux.HandleFunc("/api/tasks/log", wc.authMiddleware(wc.handleTaskLogGET))

	// Skill & agent install/uninstall
	mux.HandleFunc("/api/skills/export", wc.authenticatedPOST(wc.handleSkillsExport))
	mux.HandleFunc("/api/skills/install-file", wc.authenticatedPOST(wc.handleSkillsInstallFile))
	mux.HandleFunc("/api/skills/uninstall", wc.authenticatedPOST(wc.handleSkillUninstall))
	mux.HandleFunc("/api/agents/install-file", wc.authenticatedPOST(wc.handleAgentInstallFile))
	mux.HandleFunc("/api/agents/uninstall", wc.authenticatedPOST(wc.handleAgentUninstall))

	// Plugin install (single-plugin zip, multipart upload → local temp → install)
	mux.HandleFunc("/api/plugin/install-file", wc.authenticatedPOST(wc.handlePluginInstallFile))

	// Registry marketplace (browse/search/install from git-based registries)
	mux.HandleFunc("/api/registry/search", wc.authenticatedPOST(wc.handleRegistrySearch))
	mux.HandleFunc("/api/registry/install", wc.authenticatedPOST(wc.handleRegistryInstall))
	mux.HandleFunc("/api/registry/list-installed", wc.authenticatedPOST(wc.handleRegistryListInstalled))
	mux.HandleFunc("/api/registry/config-list", wc.authenticatedPOST(wc.handleRegistryConfigList))
	mux.HandleFunc("/api/registry/config-add", wc.authenticatedPOST(wc.handleRegistryConfigAdd))
	mux.HandleFunc("/api/registry/config-remove", wc.authenticatedPOST(wc.handleRegistryConfigRemove))
	mux.HandleFunc("/api/registry/uninstall", wc.authenticatedPOST(wc.handleRegistryUninstall))

	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		jsonErrorResponse(w, http.StatusNotFound, "endpoint not found")
	})
	if wc.staticDir != "" {
		mux.HandleFunc("/", wc.handleStatic)
	}
	// Plugin web modules (ESM) — served before "/" fallback, so they never hit SPA.
	mux.HandleFunc("/plugins/", wc.handlePluginStatic)
	return wc.previewMiddleware(mux)
}

// Stop 停止 Web 渠道
func (wc *WebChannel) Stop() {
	wc.stopOnce.Do(func() {
		log.Info("Web channel stopping...")
		close(wc.stopCh)
		wc.previewMu.Lock()
		for token, g := range wc.previewGrants {
			g.cancel()
			delete(wc.previewGrants, token)
		}
		wc.previewMu.Unlock()

		wc.hub.stopAll()
		wc.ptyMgr.Stop()

		if wc.server != nil {
			ctx, cancel := func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 5*time.Second)
			}()
			_ = wc.server.Shutdown(ctx)
			cancel()
		}

		wc.wg.Wait()
		log.Info("Web channel stopped")
	})
}

// ---------------------------------------------------------------------------
// Send: non-blocking write to WebSocket client
// ---------------------------------------------------------------------------

// Send 发送消息到 Web 客户端（非阻塞）

func (wc *WebChannel) Send(msg ch.OutboundMsg) (string, error) {
	msgID := strings.ReplaceAll(uuid.New().String(), "-", "")

	content := msg.Content
	msgType := "text"

	// __FEISHU_CARD__ protocol adaptation
	if strings.HasPrefix(content, "__FEISHU_CARD__") {
		msgType = "card"
		content = ch.ConvertFeishuCard(content)
	}

	// GenUI: the channel tool bridge (or a tool) pushes TSX code via SendFunc
	// with metadata genui=true. Forward it as a dedicated "genui" WS message so
	// the frontend renders it via GenUIBlock (NOT as a text/markdown code block).
	// Without this, display_html's complete code is delivered as ordinary text
	// and the committed message shows the TSX source instead of the rendered UI.
	if msg.Metadata != nil && msg.Metadata["genui"] == "true" {
		msgType = protocol.MsgTypeGenUI // "genui"
	}

	wsMsg := protocol.WSMessage{
		Type:            msgType,
		ID:              msgID,
		Content:         content,
		TS:              time.Now().Unix(),
		ProgressHistory: msg.Metadata["progress_history"],
		Channel:         msg.Channel,
		ChatID:          msg.ChatID,
		TurnID:          msg.TurnID,
		SessionReset:    msg.Metadata != nil && msg.Metadata["session_reset"] == "true",
		Cancelled:       msg.Metadata != nil && msg.Metadata["cancelled"] == "true",
		// Only forward frontend-relevant metadata keys — avoid leaking internal
		// keys like feishu_user_id, request_id, cancelled, etc.
	}
	// Forward render_check metadata to frontend (for tool render check:
	// the frontend compiles the code with sucrase and sends the result back
	// via render_check_result RPC). Generic — any plugin can use render_check.
	if msg.Metadata != nil && msg.Metadata["render_check"] == "true" {
		wsMsg.Metadata = map[string]string{
			"render_check": "true",
			"check_id":     msg.Metadata["check_id"],
		}
	}
	// 命令回复（`!cmd`/slash）：**必须把 `command_reply` 透传给前端**。
	// 前端 `normalize` 只认这个**显式标记**来把 turn-less 的 text 渲染成 standalone 行
	//（CR 2026-09-21 P1-1：判别式从"turn_id 缺失"改成显式 metadata —— 因为重启恢复
	// 也会让普通 turn 的 text 丢 turn_id）。这里漏传 ⇒ 命令回复被当成普通 turn 回复
	// ⇒ `activeTurn === null`（会话空闲）时**静默丢弃** ⇒ 用户报告「!cmd 输出不显示」
	//（2026-09-21 P0 实测：SSE 载荷 `{"type":"text","content":"...","seq":2}` 无 metadata）。
	if msg.Metadata != nil && msg.Metadata["command_reply"] == "true" {
		if wsMsg.Metadata == nil {
			wsMsg.Metadata = map[string]string{}
		}
		wsMsg.Metadata["command_reply"] = "true"
	}

	targetClientID := msg.ChatID
	channelName := msg.Channel
	if channelName == "" {
		channelName = "web"
	}

	// /new resets the conversation boundary. Drop buffered pre-reset events before
	// buffering the reset message itself; otherwise reconnect replay can resurrect
	// a stale in-flight progress event from the previous session.
	if wsMsg.SessionReset {
		wc.getEventStream(sessionRouteKey(channelName, targetClientID)).clear()
	}

	// The Hub stamps and buffers Web events before fan-out while preserving the
	// remote CLI WebSocket envelope unchanged.
	if !wc.hub.sendToSession(channelName, targetClientID, wsMsg) {
		log.WithFields(log.Fields{"chat_id": msg.ChatID, "target_client_id": targetClientID}).Debug("Web client offline, message buffered")
	}

	// AskUser: agent needs user input. Publish when the prompt is still
	// pending (or no pending callback wired); skip only when the pending
	// has been cleared (already answered/cancelled — never re-announce).
	// There is exactly ONE pending AskUser per (channel, chatID), so no
	// request-ID check is needed — a transient mismatch must never
	// swallow the event (otherwise the web UI never renders the ask panel
	// and the user answers as a plain message, polluting history).
	if msg.WaitingUser {
		askPayload := &protocol.ProgressEvent{}
		if msg.Metadata != nil {
			askPayload.RequestID = msg.Metadata["request_id"]
			if qJSON := msg.Metadata["ask_questions"]; qJSON != "" {
				var qs []protocol.AskUserQuestion
				if json.Unmarshal([]byte(qJSON), &qs) == nil {
					askPayload.Questions = qs
				}
			}
		}
		askMsg := protocol.WSMessage{
			Type:     protocol.MsgTypeAskUser,
			ID:       msgID,
			TS:       time.Now().Unix(),
			Channel:  msg.Channel,
			ChatID:   msg.ChatID,
			Progress: askPayload,
		}
		if wc.callbacks.WithPendingAskUser != nil {
			matched := wc.callbacks.WithPendingAskUser(msg.Channel, msg.ChatID, func(pending *protocol.ProgressEvent) bool {
				askMsg.Progress = pending // richer snapshot (full questions)
				return true
			})
			if matched {
				wc.hub.sendToSession(channelName, targetClientID, askMsg)
				wc.notifyAskUserPush(msg.Channel, msg.ChatID, askMsg.Progress)
			}
			// pending cleared (answered/cancelled) → skip re-announcing.
		} else {
			wc.hub.sendToSession(channelName, targetClientID, askMsg)
			wc.notifyAskUserPush(msg.Channel, msg.ChatID, askMsg.Progress)
		}
	}

	return msgID, nil
}

// stampAndBuffer assigns the chat's monotonic seq (per CHAT, shared by every
// route — C-1) plus the process epoch (C-3), and appends the message to the
// route's replay ring. Returns the stamped message (ready to send).
func (wc *WebChannel) stampAndBuffer(chatID string, msg protocol.WSMessage) protocol.WSMessage {
	if channelName, routeChatID, ok := parseSessionRouteKey(chatID); ok {
		msg.RouteChannel = channelName
		msg.RouteChatID = routeChatID
	}
	es := wc.getEventStream(chatID)
	msg.Seq = es.nextSeq()
	msg.Epoch = serverEpoch
	// The chat_id must be present on every frame (P1): the route key already
	// carries it; keep the business chat id on the envelope too.
	if msg.ChatID == "" {
		msg.ChatID = chatIDForSeq(chatID)
	}
	es.push(msg)
	return msg
}

// SendProgress 发送结构化进度事件到 Web 客户端（非阻塞）。
// 内部通过 hub 的缓冲通道发送，保持调用路径轻量。
func (wc *WebChannel) SendProgress(chatID string, payload *protocol.ProgressEvent) {
	if payload == nil {
		return
	}

	// Derive the originating channel from payload.ChatID (qualified, e.g.
	// "cli:/path:Agent-xxx"). This ensures progress events are pushed to the
	// correct SSE routeKey — the SSE client subscribes to the session's
	// actual channel, not a hardcoded "web".

	wsMsg := protocol.WSMessage{
		Type:     protocol.MsgTypeProgress,
		TS:       time.Now().Unix(),
		Progress: payload,
	}

	routeChannel := "web"
	if address, ok := sessionaddr.Parse(payload.ChatID); ok && address.ChatID == chatID {
		routeChannel = address.Channel
	}
	if !wc.hub.sendToSession(routeChannel, chatID, wsMsg) {
		log.WithField("chat_id", chatID).Debug("Web client offline, progress event buffered")
	}
}

// SendBgTaskOutput pushes a real-time background task output delta to the
// web session's WS/SSE subscribers.
func (wc *WebChannel) SendBgTaskOutput(chatID, taskID, delta string) {
	wc.SendBgTaskOutputForChannel("web", chatID, taskID, delta)
}

// SendBgTaskOutputForChannel pushes a real-time background task output delta to
// subscribers of any channel session (web, agent subagents, cli, feishu, etc.).
func (wc *WebChannel) SendBgTaskOutputForChannel(channel, chatID, taskID, delta string) {
	if channel == "" {
		channel = "web"
	}
	wsMsg := protocol.WSMessage{
		Type:    protocol.MsgTypeBgTaskOutput,
		TS:      time.Now().Unix(),
		Channel: channel,
		ChatID:  chatID,
		Content: delta,
		TaskID:  taskID,
	}
	_ = wc.hub.sendToSession(channel, chatID, wsMsg)
}

// SendBgTaskLifecycle notifies Web subscribers immediately when a background
// task starts, is promoted, or finishes, reusing MsgTypeBgTaskOutput with
// additive Metadata so existing SSE whitelists and older clients remain compatible.
func (wc *WebChannel) SendBgTaskLifecycle(channel, chatID, taskID, status, command string) {
	if channel == "" {
		channel = "web"
	}
	wsMsg := protocol.WSMessage{
		Type:    protocol.MsgTypeBgTaskOutput,
		TS:      time.Now().Unix(),
		Channel: channel,
		ChatID:  chatID,
		TaskID:  taskID,
		Metadata: map[string]string{
			"status":  status,
			"command": command,
		},
	}
	_ = wc.hub.sendToSession(channel, chatID, wsMsg)
}

// InjectUserMessage implements channel.UserMessageInjector.
// Called by agent.injectCLIUserMessage when bg task / cron notifications are
// drained and injected as user messages. Without this, web clients never
// receive the notification's user message — only the agent's reply.
// chatID is in "channel:chatID" format (from qualifyChatID).
func (wc *WebChannel) InjectUserMessage(chatID, content string) {
	stripped := stripChannelPrefix(chatID)
	wsMsg := protocol.WSMessage{
		Type:    protocol.MsgTypeInjectUser,
		TS:      time.Now().Unix(),
		ChatID:  chatID, // full qualified format for frontend matching
		Content: content,
	}
	if !wc.hub.sendToSession("web", stripped, wsMsg) {
		log.WithField("chat_id", chatID).Debug("Web client offline, inject_user buffered")
	}
}

// SendStreamContent sends streaming LLM content to a specific client.
// Used by CLI RemoteBackend connections to push token-by-token streaming.
func (wc *WebChannel) SendStreamContent(chatID, content, reasoning string) {
	if content == "" && reasoning == "" {
		return
	}
	wsMsg := protocol.WSMessage{
		Type: protocol.MsgTypeStreamContent,
		TS:   time.Now().Unix(),
		Progress: &protocol.ProgressEvent{
			ChatID:                 "web:" + chatID,
			StreamContent:          content,
			ReasoningStreamContent: reasoning,
		},
	}
	_ = wc.hub.sendToSession("web", chatID, wsMsg) // stream events are ephemeral, safe to drop
}

// PushRunnerStatus pushes a runner online/offline status change to the Web client.
func (wc *WebChannel) PushRunnerStatus(chatID, runnerName string, online bool) {
	wsMsg := protocol.WSMessage{
		Type: protocol.MsgTypeRunnerStatus,
		TS:   time.Now().Unix(),
		Content: func() string {
			b, _ := json.Marshal(map[string]any{"runner_name": runnerName, "online": online})
			return string(b)
		}(),
	}
	if !wc.hub.sendToSession("web", chatID, wsMsg) {
		log.WithField("chat_id", chatID).Debug("Web client offline, runner status buffered")
	}
}

// PushSyncProgress pushes a sync progress notification to the Web client.
func (wc *WebChannel) PushSyncProgress(chatID, phase, message string) {
	wsMsg := protocol.WSMessage{
		Type: "sync_progress",
		TS:   time.Now().Unix(),
		Content: func() string {
			b, _ := json.Marshal(map[string]any{"phase": phase, "message": message})
			return string(b)
		}(),
	}
	if !wc.hub.sendToSession("web", chatID, wsMsg) {
		log.WithField("chat_id", chatID).Debug("Web client offline, sync progress buffered")
	}
}

// ---------------------------------------------------------------------------
// WebSocket handler
// ---------------------------------------------------------------------------

// wsUpgrader returns a WebSocket upgrader with origin checking.
func (wc *WebChannel) wsUpgrader() *websocket.Upgrader {
	return &websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 1024,
		CheckOrigin: func(r *http.Request) bool {
			origin := r.Header.Get("Origin")
			if g := previewFromRequest(r); g != nil {
				return origin == g.origin && wc.previewValid(g)
			}
			if origin == "" {
				return true // non-browser clients
			}
			u, err := url.Parse(origin)
			if err != nil {
				return false
			}
			// Allow same-origin or configured public URL
			if wc.config.PublicURL != "" {
				if pu, err := url.Parse(wc.config.PublicURL); err == nil && u.Host == pu.Host {
					return true
				}
			}
			// Always allow requests from the backend's own host (e.g. Vite proxy
			// sets Origin to the backend host, or direct browser access).
			if u.Host == r.Host {
				return true
			}
			// Allow localhost origins in development (Vite dev server on
			// a different port proxies to the backend).
			if u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" {
				return true
			}
			return false
		},
	}
}

func (wc *WebChannel) handleWS(w http.ResponseWriter, r *http.Request) {
	// Track this handler in wg so Stop()'s wg.Wait() blocks until handleWS
	// returns. Without this, wg.Add(1) happens too late (line ~955, after
	// auth/upgrade/hub registration) — Stop() can call wg.Wait() while the
	// counter is still 0, return immediately, then handleWS calls wg.Add(1)
	// → "Add after Wait" data race.
	wc.wg.Add(1)
	defer wc.wg.Done()

	var senderID, username string
	var si *sessionInfo
	isCLI := r.URL.Query().Get("client_type") == "cli"

	// Support token-based auth for CLI clients (RemoteBackend).
	// Query params: ?token=<runner_token>&client_type=cli
	if g := previewFromRequest(r); g != nil {
		si = &g.session
		senderID = "web-" + strconv.Itoa(si.userID)
		username = si.username
	} else if token := r.URL.Query().Get("token"); token != "" && isCLI {
		var err error
		senderID, err = wc.validateCLIToken(token)
		if err != nil {
			log.WithError(err).Warn("CLI token auth failed")
			jsonErrorResponse(w, http.StatusUnauthorized, "invalid token")
			return
		}
		username = "cli:" + senderID
	} else {
		// Authenticate via cookie (web browser clients)
		si = wc.validateSession(r)
		if si == nil {
			jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		senderID = "web-" + strconv.Itoa(si.userID)
		username = si.username
	}

	// Upgrade to WebSocket
	conn, err := wc.wsUpgrader().Upgrade(w, r, nil)
	if err != nil {
		log.WithError(err).Warn("WebSocket upgrade failed")
		return
	}

	stopPreviewClose := context.AfterFunc(r.Context(), func() { _ = conn.Close() })
	defer stopPreviewClose()
	client := &Client{
		connType:     clientConnTypeWS,
		wsConn:       conn,
		sendCh:       make(chan protocol.WSMessage, webSendChBufSize),
		done:         make(chan struct{}),
		hub:          wc.hub,
		userID:       senderID,
		id:           strings.ReplaceAll(uuid.New().String(), "-", ""),
		isCLI:        isCLI,
		routeReplay:  true,
		statelessSig: make(chan struct{}, 1),
	}
	if si != nil {
		client.webUserID = si.userID
		client.preview = previewFromRequest(r) != nil
	}

	if !wc.hub.addClient(client.id, client) {
		_ = conn.Close()
		return
	}

	// Immediately subscribe to senderID for server-pushed events (progress, stream, etc.)
	// CLI clients skip this — they subscribe to their business chatID (absolute path)
	// via an explicit "subscribe" message after connection. Subscribing CLI clients to
	// senderID ("admin") causes cross-session widget pushes to overwrite other windows.
	if !isCLI {
		chatID := senderID // p2p mode: chatID == senderID
		wc.hub.subscribe(client.id, sessionRouteKey("web", chatID))
		// Push the current widget snapshot on connect (initial load). This
		// replaces the frontend pull-on-mount fetch: the backend pushes once
		// when the client subscribes, avoiding an unauthenticated /api/rpc
		// round-trip in embedded/E2E contexts.
		wc.pushWidgetsForChat(chatID)
	}

	log.WithFields(log.Fields{
		"sender_id": senderID,
		"client_id": client.id,
		"username":  username,
	}).Info("Web client connected")

	// Write pump
	wc.wg.Add(1)
	go func() {
		defer wc.wg.Done()
		wc.writePump(client)
	}()

	// Read pump (blocks until disconnect)
	// si is nil for CLI token auth; readPump uses it only for username lookup
	wc.readPump(client, si)
}

// validateCLIToken validates a CLI auth token and returns the associated senderID.
// Two auth methods:
//  1. Admin token (WebChannelConfig.AdminToken) — senderID = "admin", full access
//  2. Runner token — per-user token from runner_tokens table
func (wc *WebChannel) validateCLIToken(token string) (string, error) {
	if token == "" {
		return "", fmt.Errorf("empty token")
	}
	// Check admin token first
	if wc.config.AdminToken != "" && subtle.ConstantTimeCompare([]byte(token), []byte(wc.config.AdminToken)) == 1 {
		return "admin", nil
	}
	// Fall back to runner token lookup
	store := tools.GetRunnerStore()
	if store == nil {
		return "", fmt.Errorf("runner token auth not available")
	}
	if _, ok := store.FindByToken(token); !ok {
		return "", fmt.Errorf("invalid token")
	}
	return "cli_user", nil
}

// subscribeAndReplay atomically switches a WS client to one route and installs
// its retained suffix. Route publication uses the same seqMu, so live events
// cannot enter between subscription and replay.
func (wc *WebChannel) subscribeAndReplay(client *Client, sel SessionSelector, accessChannel string, lastSeq uint64, resume bool) bool {
	routeKey := sessionRouteKey(sel.Channel, sel.ChatID)
	wc.hub.seqMu.Lock()
	if !client.clearSessionPending() || !wc.hub.subscribe(client.id, routeKey) {
		wc.hub.seqMu.Unlock()
		return false
	}
	stream := wc.getEventStream(routeKey)
	streamLastSeq := stream.lastSeq()
	if lastSeq > streamLastSeq {
		resume = false
		lastSeq = 0
	}

	var replay []protocol.WSMessage
	var evictedThrough uint64
	if resume {
		replay, evictedThrough = stream.replayAfter(lastSeq)
	}
	filtered := replay[:0]
	for _, event := range replay {
		if event.Type != protocol.MsgTypeAskUser {
			filtered = append(filtered, event)
		}
	}
	replay = filtered
	available := cap(client.sendCh) - len(client.sendCh)
	requiresResync := evictedThrough > 0 || len(replay)+1 > available
	if requiresResync {
		replay = []protocol.WSMessage{{
			Type:         protocol.MsgTypeResyncRequired,
			Seq:          streamLastSeq,
			Epoch:        ServerEpoch(),
			Channel:      accessChannel,
			ChatID:       sel.ChatID,
			RouteChannel: sel.Channel,
			RouteChatID:  sel.ChatID,
		}}
	}
	for _, event := range replay {
		select {
		case client.sendCh <- event:
		default:
			client.closeDone()
			wc.hub.seqMu.Unlock()
			return false
		}
	}
	if !requiresResync {
		select {
		case client.sendCh <- protocol.WSMessage{
			Type:         protocol.MsgTypeSync,
			Seq:          streamLastSeq,
			RouteChannel: sel.Channel,
			RouteChatID:  sel.ChatID,
		}:
		default:
			client.closeDone()
			wc.hub.seqMu.Unlock()
			return false
		}
	}
	wc.hub.seqMu.Unlock()

	if wc.callbacks.GetActiveProgress != nil {
		if p := wc.callbacks.GetActiveProgress(accessChannel, sel.ChatID); p != nil {
			select {
			case client.sendCh <- protocol.WSMessage{
				Type:         protocol.MsgTypeProgress,
				TS:           time.Now().Unix(),
				Channel:      accessChannel,
				ChatID:       sel.ChatID,
				RouteChannel: sel.Channel,
				RouteChatID:  sel.ChatID,
				Progress:     p,
			}:
			default:
			}
		}
	}
	wc.enqueuePendingAskUser(client, sel, accessChannel)
	return true
}

// enqueuePendingAskUser ships the authoritative AskUser state to a
// (re)connecting WS client as one bounded admission:
//   - a pending prompt still exists → resend ask_user (page refresh must not
//     lose the panel);
//   - NO pending prompt → push ask_user_resolved("cleared"): the client may
//     be reconnecting with a stale locally cached panel (answered/cancelled
//     in another tab/device while this one was disconnected) — the session's
//     persisted state is the single authority, and this reconcile collapses
//     the stale cache immediately instead of waiting for a history refresh.
//
// Reason is always "cleared" (reconcile semantics), distinct from the live
// path's business reasons (answered/cancelled/rewound).
func (wc *WebChannel) enqueuePendingAskUser(client *Client, route SessionSelector, accessChannel string) bool {
	if wc.callbacks.WithPendingAskUser == nil {
		return false
	}
	// found distinguishes "no pending prompt" (reconcile with a resolved
	// event) from "pending exists but the callback declined" (send queue
	// full / marshal error — never invalidate a live panel). The callback
	// only runs while a pending entry exists.
	found := false
	matched := wc.callbacks.WithPendingAskUser(accessChannel, route.ChatID, func(pending *protocol.ProgressEvent) bool {
		found = true
		questions, err := json.Marshal(pending.Questions)
		if err != nil {
			return false
		}
		content, err := json.Marshal(protocol.AskUserEvent{
			Channel:   accessChannel,
			ChatID:    route.ChatID,
			Questions: string(questions),
			RequestID: pending.RequestID,
		})
		if err != nil {
			return false
		}
		select {
		case client.sendCh <- protocol.WSMessage{
			Type:         protocol.MsgTypeAskUser,
			TS:           time.Now().Unix(),
			Channel:      accessChannel,
			ChatID:       route.ChatID,
			RouteChannel: route.Channel,
			RouteChatID:  route.ChatID,
			Content:      string(content),
			Progress:     pending,
		}:
			return true
		default:
			return false
		}
	})
	if !found {
		return wc.enqueueAskUserResolved(client, route, accessChannel)
	}
	return matched
}

// enqueueAskUserResolved pushes the reconnect reconcile invalidation
// (ask_user_resolved, reason "cleared") onto a client's bounded send queue.
// Best-effort: a full queue drops it — the next reconnect repeats the
// reconcile (the event is repeat-safe by contract).
func (wc *WebChannel) enqueueAskUserResolved(client *Client, route SessionSelector, accessChannel string) bool {
	msg := askUserResolvedMessage(protocol.AskUserResolvedEvent{
		Channel: accessChannel,
		ChatID:  route.ChatID,
		Reason:  "cleared",
	})
	msg.RouteChannel = route.Channel
	msg.RouteChatID = route.ChatID
	select {
	case client.sendCh <- msg:
		return true
	default:
		return false
	}
}

func (wc *WebChannel) writePump(c *Client) {
	defer func() { _ = c.wsConn.Close() }()

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-c.statelessSig:
			// Drain all accumulated stateless messages (one per type — latest only).
			for _, msg := range c.drainStateless() {
				if err := c.wsConn.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
					log.WithError(err).Debug("WS SetWriteDeadline error (stateless)")
					return
				}
				if err := c.wsConn.WriteJSON(*msg); err != nil {
					log.WithError(err).Debug("WS write error (stateless)")
					return
				}
			}
		case msg, ok := <-c.sendCh:
			if !ok {
				if err := c.wsConn.WriteMessage(websocket.CloseMessage, []byte{}); err != nil {
					log.WithError(err).Debug("WS write close message error")
				}
				return
			}
			// Internal pong — reply to client ping via single-writer goroutine.
			if msg.Type == protocol.MsgTypePong {
				if err := c.wsConn.WriteControl(websocket.PongMessage, []byte(msg.Content), time.Now().Add(5*time.Second)); err != nil {
					log.WithError(err).Debug("WS write pong error")
					return
				}
				continue
			}
			_, err := wc.writeCurrentWSMessage(c, msg, func(current protocol.WSMessage) error {
				if err := c.wsConn.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
					return err
				}
				return c.wsConn.WriteJSON(current)
			})
			if err != nil {
				log.WithError(err).Debug("WS write error")
				return
			}
		case <-ticker.C:
			if err := c.wsConn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		case <-c.done:
			// Server shutdown — send close frame with GoingAway status
			if err := c.wsConn.WriteMessage(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseGoingAway, "server shutdown")); err != nil {
				log.WithError(err).Debug("WS write shutdown close error")
			}
			return
		}
	}
}

func (wc *WebChannel) readPump(c *Client, si *sessionInfo) {
	defer func() {
		_ = c.wsConn.Close()
		c.closeDone()
		wc.hub.removeClient(c.id)
		// Note: do NOT removeRoutes here — multiple clients may share the same
		// senderID. Routes are idempotent and re-registered on each message.
		log.WithField("sender_id", c.userID).Info("Web client disconnected")
	}()

	c.wsConn.SetReadLimit(10 << 20) // 10MB max message (agent replies with code blocks can be large)
	if err := c.wsConn.SetReadDeadline(time.Now().Add(120 * time.Second)); err != nil {
		log.WithError(err).Debug("WS SetReadDeadline error")
		return
	}
	c.wsConn.SetPongHandler(func(string) error {
		return c.wsConn.SetReadDeadline(time.Now().Add(120 * time.Second))
	})
	// Route client pings through sendCh so writePump handles the pong.
	// This avoids any direct write from readPump (no mutex needed).
	c.wsConn.SetPingHandler(func(appData string) error {
		if err := c.wsConn.SetReadDeadline(time.Now().Add(120 * time.Second)); err != nil {
			return err
		}
		select {
		case c.sendCh <- protocol.WSMessage{Type: protocol.MsgTypePong, Content: appData}:
		default:
		}
		return nil
	})

	// Resolve username safely (si is nil for CLI token-authed clients)
	username := "cli-remote"
	if si != nil {
		username = si.username
	}

	// NOTE: chatID is NOT resolved once here. It was previously set to
	// c.userID and frozen for the lifetime of the WS connection, which
	// meant chat switching via POST /api/chats/{id}/switch had no effect
	// on WS message routing — messages went to the old (default) session.
	// Now each message handler resolves chatID dynamically via
	// wc.GetCurrentSession(c.userID) so chat switches take effect immediately.

	for {
		_, raw, err := c.wsConn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err,
				websocket.CloseGoingAway,
				websocket.CloseNormalClosure) {
				log.WithError(err).Debug("WS read error")
			}
			return
		}

		var msg protocol.WSClientMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.WithError(err).Debug("WS invalid message")
			continue
		}
		// ⛔ 所有 WS 路径（message/cancel/ask_user/sync/subscribe）共用同一个规范化入站 id。
		// 不在这里剥，`hub.subscribe` / `InboundMessage.ChatID` 会落到 `web:web:chat_X`
		// 幽灵会话，而出站事件已按裸 id 发布 ⇒「有网但发消息无反应 / live 永不动」。
		normalizeWSInboundChatID(&msg)

		// Handle message type (default to "message" for backward compatibility)
		if msg.Type == "" {
			msg.Type = "message"
		}

		// ⛔ ONE canonical form at the transport boundary (2026-10-17): every WS
		// client message (message / cancel / ask_user_response / sync / subscribe)
		// goes through here, so a client that sends a FULL session key
		// (`web:chat_X`) cannot create the ghost session `web:web:chat_X`.
		//
		// Without this, the ghost key lives only on the SEND path: the agent
		// registers the worker under `web:web:chat_X` while every OUTBOUND event
		// is canonicalized in SendSessionState (web.go: SendSessionState) and the
		// client subscribes to the raw key ⇒ "有网但发消息没有任何反应" and
		// send/cancel/ask all disagree with REST/SSE (which canonicalize in
		// resolveInboundSession / resolveSSESession). Empty channel or empty
		// chat_id are returned unchanged (canonicalChatID contract) so the
		// "missing => current session" semantics below are preserved.
		msg.ChatID = canonicalChatID(msg.Channel, msg.ChatID)

		switch msg.Type {
		case protocol.MsgTypeSync:
			syncSel := wc.GetCurrentSession(c.userID)
			if msg.Channel != "" && msg.ChatID != "" {
				syncSel = SessionSelector{Channel: msg.Channel, ChatID: msg.ChatID}
			}
			accessChannel := wc.clientRouteAccessChannel(c, syncSel.Channel, syncSel.ChatID)
			if !wc.canAccessClientSession(c, accessChannel, syncSel.ChatID, false) {
				log.WithFields(log.Fields{"channel": syncSel.Channel, "chat_id": syncSel.ChatID, "user_id": c.userID}).Warn("WS sync denied")
				continue
			}
			wc.subscribeAndReplay(c, syncSel, accessChannel, msg.LastSeq, true)
			continue
		case protocol.MsgTypeCancel:
			// Reuse existing /cancel mechanism: push "/cancel" text into msgBus.
			// Resolve business channel/chatID from getCurrentSession (same as message handler)
			// so the cancel key matches the one used during message processing.
			cancelSel := wc.GetCurrentSession(c.userID)
			msgChannel := cancelSel.Channel
			msgChatID := cancelSel.ChatID
			msgSenderID := c.userID
			msgSenderName := username
			if msg.Channel != "" && msg.ChatID != "" {
				msgChannel = msg.Channel
				msgChatID = msg.ChatID
			}
			if !wc.canAccessClientSession(c, msgChannel, msgChatID, false) {
				log.WithFields(log.Fields{"channel": msgChannel, "chat_id": msgChatID, "user_id": c.userID}).Warn("Web client cancel denied")
				continue
			}
			if c.isCLI {
				if msg.SenderName != "" {
					msgSenderName = msg.SenderName
				}
			}
			cancelMeta := map[string]string{bus.MetadataReplyPolicy: bus.ReplyPolicyOptional}
			withPhysicalChannel(cancelMeta, c.isCLI)
			wc.sendWSInbound(c, bus.InboundMessage{
				Channel:    msgChannel,
				SenderID:   msgSenderID,
				SenderName: msgSenderName,
				ChatID:     msgChatID,
				ChatType:   "p2p",
				Content:    "/cancel",
				Time:       time.Now(),
				RequestID:  strings.ReplaceAll(uuid.New().String(), "-", ""),
				From:       bus.NewIMAddress(msgChannel, msgSenderID),
				Metadata:   cancelMeta,
			})
			continue
		case protocol.MsgTypeRPC:
			// CLI RemoteBackend RPC request — dispatch to server-side handler.
			//
			// 注意（观测范围）：本通道**没有** G-17 的 per-method 打点。
			// G-17 判据范围仅限 POST /api/rpc（见 web_rpc_stats.go 文件头），
			// 这里不走 handleRPC，因此它的耗时不会出现在 /api/rpc-stats。
			// 需要覆盖 WS 通道时另立条目。
			//
			// RPC processing runs in a goroutine so readPump can continue
			// reading the next WebSocket message. Without this, a long-running
			// RPC (e.g. refresh_model_entries, which fetches /models from every
			// subscription with up to 8s timeout each) blocks readPump and
			// queues all subsequent RPCs — the CLI UI appears frozen for
			// model switches, settings, etc. until the slow RPC completes.
			//
			// Concurrency safety: each RPC carries a unique client-generated ID.
			// The response is matched by ID on the client side, so out-of-order
			// completion is safe. Dependent RPC sequences from the same caller
			// are naturally ordered because RemoteTransport.Call blocks until
			// the response arrives before the caller sends the next request.
			if wc.callbacks.RPCHandler == nil {
				continue
			}
			var rpcReq struct {
				ID     string          `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(raw, &rpcReq); err != nil {
				log.WithError(err).Debug("Invalid RPC message from CLI client")
				continue
			}
			if c.preview && previewRPCBlocked(rpcReq.Method) {
				select {
				case c.sendCh <- protocol.WSMessage{Type: protocol.MsgTypeRPCResponse, ID: rpcReq.ID, Error: "preview cannot manage administrator credentials"}:
				case <-c.done:
				}
				continue
			}
			go func(id, method string, params json.RawMessage, identity RPCIdentity) {
				var result json.RawMessage
				var rpcErr error
				func() {
					defer func() {
						if r := recover(); r != nil {
							log.WithField("method", method).
								WithField("rpc_id", id).
								WithField("stack", string(debug.Stack())).
								WithError(fmt.Errorf("%v", r)).
								Error("RPC handler panic")
							rpcErr = fmt.Errorf("internal error: %v", r)
						}
					}()
					result, rpcErr = wc.callbacks.RPCHandler(method, params, identity)
				}()
				rpcMsg := protocol.WSMessage{Type: protocol.MsgTypeRPCResponse, ID: id}
				if rpcErr != nil {
					rpcMsg.Error = rpcErr.Error()
				} else if result != nil {
					rpcMsg.Result = result
				}
				select {
				case c.sendCh <- rpcMsg:
				case <-time.After(10 * time.Second):
					log.WithField("rpc_id", id).WithField("method", method).
						Error("RPC response send timeout (10s)")
				}
			}(rpcReq.ID, rpcReq.Method, rpcReq.Params, RPCIdentity{
				SenderID: c.userID,
			})
			continue
		case protocol.MsgTypeSubscribe:
			// Subscribe to a business chatID so the Hub can route
			// progress/stream/outbound events to this WS client.
			if msg.ChatID == "" {
				continue
			}
			subscribeChannel := msg.Channel
			if subscribeChannel == "" {
				activeSel := wc.GetCurrentSession(c.userID)
				switch {
				case c.isCLI:
					subscribeChannel = "cli"
				case msg.ChatID == activeSel.ChatID:
					subscribeChannel = activeSel.Channel
				case webChatIDLooksLikeSubAgent(msg.ChatID):
					subscribeChannel = "agent"
				default:
					subscribeChannel = "web"
				}
			}
			accessChannel := wc.clientRouteAccessChannel(c, subscribeChannel, msg.ChatID)
			if !wc.canAccessClientSession(c, accessChannel, msg.ChatID, true) {
				log.WithFields(log.Fields{"client_id": c.id, "channel": subscribeChannel, "chat_id": msg.ChatID, "user_id": c.userID}).Warn("Hub: client tried to subscribe to foreign session, denied")
				continue
			}
			wc.subscribeAndReplay(c, SessionSelector{Channel: subscribeChannel, ChatID: msg.ChatID}, accessChannel, msg.LastSeq, msg.Resume)
			log.WithFields(log.Fields{"client_id": c.id, "channel": subscribeChannel, "chat_id": msg.ChatID}).Info("Hub: client subscribed to session")
		case protocol.MsgTypeTUIControlResp:
			// Remote CLI TUI control response — route to pending request handler
			if msg.TUIControl != nil && msg.ID != "" && wc.hub.tuiRespFn != nil {
				wc.hub.tuiRespFn(msg.ID, msg.TUIControl)
			}
		case protocol.MsgTypeMessage:
			if msg.Content == "" && len(msg.UploadKeys) == 0 {
				continue
			}

			var mediaPaths []string
			originalContent := msg.Content
			content := msg.Content

			// Handle OSS upload_keys: files already uploaded to cloud by frontend
			// Web uploads MUST go through OSS — local file storage is never allowed for security
			if len(msg.UploadKeys) > 0 && wc.ossProvider != nil {
				for i, key := range msg.UploadKeys {
					displayName := key
					if i < len(msg.FileNames) && msg.FileNames[i] != "" {
						displayName = filepath.Base(msg.FileNames[i])
					}
					var fileSize int64
					if i < len(msg.FileSizes) {
						fileSize = msg.FileSizes[i]
					}
					// Shared reference builder with the REST path (expandUploadKeys):
					// images → single markdown reference with a stable relative
					// /api/files/download?key= URL (never expires, renders in
					// history, resolves in the LLM vision resolver); other files →
					// <file> tag with an absolute signed URL (DownloadFile tool).
					content = wc.appendUploadRef(content, key, displayName, fileSize)
				}
			}

			metadata := map[string]string{bus.MetadataReplyPolicy: bus.ReplyPolicyOptional}
			withPhysicalChannel(metadata, c.isCLI)

			// Resolve active session (channel + chatID) — supports cross-channel browsing.
			sel := wc.GetCurrentSession(c.userID)
			msgChannel := sel.Channel
			msgSenderID := c.userID
			msgSenderName := username
			msgChatID := sel.ChatID
			msgChatType := "p2p"
			if msg.Channel != "" && msg.ChatID != "" {
				msgChannel = msg.Channel
				msgChatID = msg.ChatID
			}
			if !wc.canAccessClientSession(c, msgChannel, msgChatID, true) {
				log.WithFields(log.Fields{"channel": msgChannel, "chat_id": msgChatID, "user_id": c.userID}).Warn("Web client message denied")
				continue
			}
			if c.isCLI {
				if msg.SenderName != "" {
					msgSenderName = msg.SenderName
				}
				if msg.ChatType != "" {
					msgChatType = msg.ChatType
				}
			}

			// Echo back complete user message (with file info) so frontend can update optimistic message
			if content != originalContent && len(msg.UploadKeys) > 0 {
				echoMsg := protocol.WSMessage{
					Type:            protocol.MsgTypeUserEcho,
					Content:         content,
					OriginalContent: originalContent,
					TS:              time.Now().Unix(),
				}
				wc.hub.sendToSession(msgChannel, msgChatID, echoMsg)
			}

			// Subscribe this client to receive messages for this chatID.
			// Hub routes by business chatID directly — no transport metadata needed.
			// Always subscribe on every message — idempotent and handles both
			// vanilla web messages (no channel/chat_id) and CLI relay messages.
			wc.hub.subscribe(c.id, sessionRouteKey(msgChannel, msgChatID))

			// History persistence is Agent-owned after session operation-gate
			// admission. A transport must not pre-write queued messages.
			wc.sendWSInbound(c, bus.InboundMessage{
				Channel:    msgChannel,
				SenderID:   msgSenderID,
				SenderName: msgSenderName,
				ChatID:     msgChatID,
				ChatType:   msgChatType,
				Content:    content,
				Media:      mediaPaths,
				Time:       time.Now(),
				RequestID:  strings.ReplaceAll(uuid.New().String(), "-", ""),
				From:       bus.NewIMAddress(msgChannel, msgSenderID),
				Metadata:   metadata,
			})
		case protocol.MsgTypeAskUserResponse:
			var resp protocol.AskUserResponse
			if err := json.Unmarshal(raw, &resp); err != nil {
				log.WithError(err).Debug("WS invalid ask_user_response")
				continue
			}
			// Resolve business channel/chatID (same as message/cancel handlers)
			// so the response routes to the correct chatroom session.
			respSel := wc.GetCurrentSession(c.userID)
			respChatID := respSel.ChatID
			respChannel := respSel.Channel
			if msg.Channel != "" && msg.ChatID != "" {
				respChatID = msg.ChatID
				respChannel = msg.Channel
			}
			if !wc.canAccessClientSession(c, respChannel, respChatID, false) {
				log.WithFields(log.Fields{"channel": respChannel, "chat_id": respChatID, "user_id": c.userID}).Warn("Web client ask_user_response denied")
				continue
			}
			if resp.Cancelled {
				// User cancelled — send /cancel equivalent. Mark it as an
				// AskUser cancel so interceptCancel knows NOT to arm
				// pendingCancel when neither an active Run nor a pending
				// prompt exists — a stale panel cancel (prompt already
				// resolved via another client/device) must never cancel the
				// user's NEXT message.
				cancelMeta := map[string]string{"ask_user_cancel": "true"}
				withPhysicalChannel(cancelMeta, c.isCLI)
				wc.sendWSInbound(c, bus.InboundMessage{
					Channel:    respChannel,
					SenderID:   c.userID,
					SenderName: username,
					ChatID:     respChatID,
					ChatType:   "p2p",
					Content:    "/cancel",
					Time:       time.Now(),
					RequestID:  strings.ReplaceAll(uuid.New().String(), "-", ""),
					From:       bus.NewIMAddress(respChannel, c.userID),
					Metadata:   cancelMeta,
				})
			} else {
				// Format answers as indexed Q/A pairs
				var parts []string
				for idx, ans := range resp.Answers {
					parts = append(parts, fmt.Sprintf("Q%s: %s", idx, ans))
				}
				content := strings.Join(parts, "\n\n")
				answerMeta := map[string]string{"ask_user_answered": "true"}
				withPhysicalChannel(answerMeta, c.isCLI)
				wc.sendWSInbound(c, bus.InboundMessage{
					Channel:    respChannel,
					SenderID:   c.userID,
					SenderName: username,
					ChatID:     respChatID,
					ChatType:   "p2p",
					Content:    content,
					Time:       time.Now(),
					RequestID:  strings.ReplaceAll(uuid.New().String(), "-", ""),
					From:       bus.NewIMAddress(respChannel, c.userID),
					Metadata:   answerMeta,
				})
			}
		default:
			log.WithField("type", msg.Type).Debug("WS unknown message type")
		}
	}

}

const wsInboundSendTimeout = 5 * time.Second

// sendWSInbound pushes a WebSocket-originated inbound message onto msgBus.Inbound
// with client-disconnect, server-stop, and timeout guards so a full inbound bus
// never wedges a WS readPump goroutine indefinitely.
func (wc *WebChannel) sendWSInbound(c *Client, msg bus.InboundMessage) bool {
	if wc.msgBus == nil {
		return false
	}
	var clientDone <-chan struct{}
	if c != nil {
		clientDone = c.done
	}
	timer := time.NewTimer(wsInboundSendTimeout)
	defer timer.Stop()
	select {
	case wc.msgBus.Inbound <- msg:
		return true
	case <-clientDone:
		return false
	case <-wc.stopCh:
		return false
	case <-timer.C:
		log.WithFields(log.Fields{"channel": msg.Channel, "chat_id": msg.ChatID}).
			Warn("Web WS: dropped inbound message (inbound bus full, timed out)")
		return false
	}
}

// clientRouteAccessChannel maps the remote CLI transport route back to the
// canonical Agent tenant it carries. Delivery remains on the CLI route.
func (wc *WebChannel) clientRouteAccessChannel(client *Client, routeChannel, chatID string) string {
	if client == nil || !client.isCLI || routeChannel != "cli" {
		return routeChannel
	}
	if _, ok := parseWebAgentTenantChatID(chatID); ok && wc.tenantExists("agent", chatID) {
		return "agent"
	}
	return routeChannel
}

// ---------------------------------------------------------------------------
// Security headers middleware
// ---------------------------------------------------------------------------

// requestTimingBuckets 是按档位计数的慢请求统计（100ms / 200ms / 1s）。
//
// 背景：历史上只记 >200ms 一条 Warn，导致 100–200ms 的请求在日志里**完全没有样本**
// ——「慢但没到 200ms」这条区间是盲的，没法判断长尾是从哪一档开始变坏的。
//
// 设计约束：100ms 档的样本量比 200ms 档大一到两个数量级，逐条打日志会把日志
// 刷成不可用，因此 100ms 档**必须节流**：全局最多每 requestTimingThrottle 打一行，
// 且行内带上「自上次打印以来被折叠掉多少条」的计数，信息不丢、日志不炸。
type requestTimingBuckets struct {
	over100ms atomic.Uint64
	over200ms atomic.Uint64
	over1s    atomic.Uint64

	// pending100 是「100ms 档自上次打印以来新增加、但被节流折叠掉」的条数。
	pending100 atomic.Uint64
	// lastLog100 是上次 100ms 档日志的 unix 纳秒时间戳，用于无锁节流。
	lastLog100 atomic.Int64
}

// requestTimingThrottle 是 100ms 档日志的最小间隔。
//
// 用 var 而非 const 只为测试可注入一个远超测试时长的窗口，使「N 次调用是否
// 落在同一节流窗口内」成为确定事实而不是墙钟假设（机器繁忙时 3×130ms 可能
// 跨过 1s 边界）。生产代码不修改它。
var requestTimingThrottle = time.Second

// requestTimingMiddleware buckets slow API requests (100ms / 200ms / 1s) for
// diagnostics. The 100ms tier is count-only + throttled logging (see
// requestTimingBuckets) so that a 100–200ms tail does not flood the log.
func (wc *WebChannel) requestTimingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip SSE (long-lived) and static files
		path := r.URL.Path
		if path == "/api/sse" || path == "/ws" || path == "/ws/terminal" || !strings.HasPrefix(path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rw := &statusRecorder{ResponseWriter: w, status: 200}
		next.ServeHTTP(rw, r)
		elapsed := time.Since(start)

		// 每一档都包含更高档，计数因此单调可比（over100ms ≥ over200ms ≥ over1s）。
		switch {
		case elapsed >= time.Second:
			wc.reqTiming.over1s.Add(1)
			wc.reqTiming.over200ms.Add(1)
			wc.reqTiming.over100ms.Add(1)
			log.WithFields(log.Fields{
				"method":  r.Method,
				"path":    path,
				"status":  rw.status,
				"elapsed": elapsed.String(),
				"tier":    "1s",
			}).Warn("Slow API request")
		case elapsed >= 200*time.Millisecond:
			wc.reqTiming.over200ms.Add(1)
			wc.reqTiming.over100ms.Add(1)
			log.WithFields(log.Fields{
				"method":  r.Method,
				"path":    path,
				"status":  rw.status,
				"elapsed": elapsed.String(),
				"tier":    "200ms",
			}).Warn("Slow API request")
		case elapsed >= 100*time.Millisecond:
			// 100–200ms 档：只计数，日志按 requestTimingThrottle 节流。
			wc.reqTiming.over100ms.Add(1)
			wc.reqTiming.pending100.Add(1)
			if !wc.reqTiming.throttleMidTierLog() {
				return
			}
			// 本次自己算一条，其余是本窗口内被折叠掉的（Swap 后需防下溢）。
			folded := wc.reqTiming.pending100.Swap(0)
			if folded > 0 {
				folded--
			}
			// count_ge_100ms 是「≥100ms 累计」计数（含 200ms / 1s 档），
			// 因此会大于本行代表的 100–200ms 档样本数。曾用名 count_100ms：
			// 旧名字把档位写成单一数字，容易被误读成「恰好 100ms 档」，
			// 2026-10-30 更名；查历史日志请按旧名 grep
			// （新旧对照见 docs/observability-rpc-latency.md）。
			log.WithFields(log.Fields{
				"method":         r.Method,
				"path":           path,
				"status":         rw.status,
				"elapsed":        elapsed.String(),
				"tier":           "100ms",
				"throttled":      true,
				"folded":         folded,
				"count_ge_100ms": wc.reqTiming.over100ms.Load(),
			}).Info("API request over 100ms")
		}
	})
}

// throttleMidTierLog 以无锁 CAS 实现「每 requestTimingThrottle 最多一次」。
// 返回 true 表示本次允许打印。
func (b *requestTimingBuckets) throttleMidTierLog() bool {
	now := time.Now().UnixNano()
	last := b.lastLog100.Load()
	if now-last < int64(requestTimingThrottle) {
		return false
	}
	return b.lastLog100.CompareAndSwap(last, now)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// securityHeadersMiddleware wraps an http.Handler with security response headers
// (nosniff / X-Frame-Options / Referrer-Policy / CSP).
func (wc *WebChannel) securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")

		// Build img-src AND connect-src with the OSS domain whitelist (if
		// configured). connect-src must include the OSS domain too: any same-
		// origin endpoint that 302-redirects to a signed OSS URL (e.g.
		// /api/files/download) makes the fetch follow the cross-origin redirect,
		// which CSP checks against connect-src — without the OSS domain there
		// the follow-up request is blocked ("Connecting to http://xbot-cdn…
		// violates Content Security Policy directive: connect-src 'self' ws:
		// wss:" — user report: workbox SW + image downloads all failing).
		imgSrc := "'self' data: blob:"
		connectSrc := "'self' ws: wss:"
		if wc.ossProvider != nil {
			if d := wc.ossProvider.Domain(); d != "" {
				imgSrc += " " + d
				connectSrc += " " + d
			}
		}

		w.Header().Set("Content-Security-Policy",
			"default-src 'self'; "+
				"script-src 'self' 'unsafe-inline' 'unsafe-eval'; "+
				"style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; "+
				"font-src 'self' data: https://fonts.gstatic.com; "+
				"img-src "+imgSrc+"; "+
				"connect-src "+connectSrc+"; "+
				"frame-ancestors 'none'",
		)
		next.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------------------
// Static file handler
// ---------------------------------------------------------------------------

// handlePluginStatic serves plugin web modules at /plugins/<id>/web/*.
//
// The plugin ID is constrained to the plugin-id charset (^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$)
// and the remaining path is cleaned + confined to the plugin's web/ directory,
// preventing path traversal. Caching: content-hashed chunks (chunk-*) are
// immutable; fixed-name entry files (index.js etc.) use no-cache revalidation
// so plugin hot updates are picked up on page refresh.
func (wc *WebChannel) handlePluginStatic(w http.ResponseWriter, r *http.Request) {
	if len(wc.pluginDirs) == 0 {
		http.NotFound(w, r)
		return
	}
	// Path: /plugins/<id>/web/<rest>
	rest := strings.TrimPrefix(r.URL.Path, "/plugins/")
	parts := strings.SplitN(rest, "/", 3)
	if len(parts) < 3 || parts[1] != "web" {
		http.NotFound(w, r)
		return
	}
	pluginID, subPath := parts[0], parts[2]
	if !isValidPluginIDForServe(pluginID) {
		http.NotFound(w, r)
		return
	}
	if subPath == "" {
		subPath = "index.js"
	}

	for _, dir := range wc.pluginDirs {
		webDir := filepath.Join(dir, pluginID, "web")
		absWebDir, err := filepath.Abs(webDir)
		if err != nil {
			continue
		}
		// Resolve the web dir's real path (symlinks) so the prefix check below
		// compares against the canonical directory, not a symlinked alias.
		realWebDir, err := filepath.EvalSymlinks(absWebDir)
		if err != nil {
			continue // web dir doesn't exist (plugin has no web artifact)
		}
		cleanSub := filepath.Clean("/" + subPath)
		absPath := filepath.Join(absWebDir, filepath.FromSlash(cleanSub))
		absResolved, err := filepath.Abs(absPath)
		if err != nil {
			continue
		}
		// Resolve the final file's real path too — a symlink inside web/ (e.g.
		// evil.js -> /etc/passwd) would otherwise pass the prefix check on its
		// symlink alias while os.Stat/http.ServeFile follow it out of web/.
		realResolved, err := filepath.EvalSymlinks(absResolved)
		if err != nil {
			continue // file doesn't exist
		}
		if !strings.HasPrefix(realResolved, realWebDir+string(os.PathSeparator)) {
			http.NotFound(w, r)
			return
		}
		if _, err := os.Stat(realResolved); err == nil {
			// 缓存策略按文件名是否含内容 hash 区分：
			//   - chunk-*.js（esbuild --splitting 的内容 hash 命名）→ immutable 1y
			//   - 固定名入口文件（index.js/diff.js/commit.js 等）→ no-cache 协商缓存。
			// 入口文件名不含 hash，若标 immutable 则插件部署新版后浏览器永不重新
			// 拉取（URL 不变 + immutable = 永不更新陷阱——versionedUrl 的 ?v= 依赖
			// server 重启/插件重载才变化，不足以支撑热更新）。
			base := filepath.Base(realResolved)
			if strings.HasPrefix(base, "chunk-") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
			http.ServeFile(w, r, realResolved)
			return
		}
	}
	// 走到这里 = 所有 pluginDirs 都没有这个文件（web 目录缺失 / 文件不存在 /
	// 越界被拒都经由 continue 落到此）。运行时 404 是静默的（前端只看到加载
	// 失败）——打一条 WARN 作为唯一线索，供排查"插件装了但产物没跟上"。
	log.WithFields(log.Fields{
		"path":      r.URL.Path,
		"plugin_id": pluginID,
		"sub_path":  subPath,
	}).Warn("plugin-static-miss: plugin web artifact not found (404)")
	http.NotFound(w, r)
}

// isValidPluginIDForServe validates a plugin ID path segment against the
// plugin-id charset (mirrors plugin.isValidPluginID) to block traversal.
func isValidPluginIDForServe(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.' || c == '_' || c == '-':
		default:
			return false
		}
	}
	// First char must be alphanumeric.
	first := id[0]
	return (first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z') || (first >= '0' && first <= '9')
}

func (wc *WebChannel) handleStatic(w http.ResponseWriter, r *http.Request) {
	if wc.staticDir == "" {
		http.NotFound(w, r)
		return
	}

	path := r.URL.Path
	if path == "/" {
		path = "/index.html"
	}

	// Clean path to prevent directory traversal
	cleanPath := filepath.Clean(path)
	absPath := filepath.Join(wc.staticDir, cleanPath)

	// Ensure the resolved path is within the static directory
	absStaticDir, err := filepath.Abs(wc.staticDir)
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, "internal error")
		return
	}
	absResolved, err := filepath.Abs(absPath)
	if err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid path")
		return
	}
	if !strings.HasPrefix(absResolved, absStaticDir+string(os.PathSeparator)) && absResolved != absStaticDir {
		http.NotFound(w, r)
		return
	}

	// Try exact path
	if _, err := os.Stat(absResolved); err == nil {
		wc.serveStaticFile(w, r)
		return
	}

	// SPA fallback: serve index.html for non-file paths
	if !strings.Contains(path, ".") {
		r.URL.Path = "/"
		wc.serveStaticFile(w, r)
		return
	}
	http.NotFound(w, r)
}

// serveStaticFile serves static files with cache semantics required by the
// PWA update lifecycle:
//
//   - sw.js → Cache-Control: no-store. THE critical header: without it the
//     browser heuristic-caches the SW script (up to 24h fresh) and the update
//     check never reaches the server — the new SW never installs, the precache
//     stays on the old bundle forever, and users keep running stale code no
//     matter how many times they reload (user report: "修复了但完全没用";
//     server log showed ZERO asset requests — the SW served everything from
//     the old precache).
//   - index.html → no-cache (must revalidate so new bundle hashes are picked up).
//   - assets/* (content-hashed) → immutable, 1y.
func (wc *WebChannel) serveStaticFile(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/")
	switch {
	// SW 脚本（sw.js / sw2.js / 未来的 swN.js）：一律 no-store。
	case p == "sw.js" || (strings.HasPrefix(p, "sw") && strings.HasSuffix(p, ".js") && len(p) <= 8):
		w.Header().Set("Cache-Control", "no-store")
	case p == "index.html" || p == "":
		w.Header().Set("Cache-Control", "no-cache")
	case strings.HasPrefix(p, "assets/"):
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	http.FileServer(http.Dir(wc.staticDir)).ServeHTTP(w, r)
}

// ---------------------------------------------------------------------------
// Session cleanup
// ---------------------------------------------------------------------------

func (wc *WebChannel) sessionCleanup() {
	defer wc.wg.Done()
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-wc.stopCh:
			return
		case <-ticker.C:
			now := time.Now()
			wc.sessionsMu.Lock()
			for token, si := range wc.sessions {
				if now.After(si.expires) {
					delete(wc.sessions, token)
				}
			}
			wc.sessionsMu.Unlock()
		}
	}
}

// ---------------------------------------------------------------------------
