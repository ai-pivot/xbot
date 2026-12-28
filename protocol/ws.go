package protocol

import "encoding/json"

// ---------------------------------------------------------------------------
// WebSocket message type constants
// ---------------------------------------------------------------------------

// Server → Client message types
const (
	MsgTypeText          = "text"
	MsgTypeProgress      = "progress_structured"
	MsgTypeStreamContent = "stream_content"
	MsgTypeRPCResponse   = "rpc_response"
	MsgTypeAskUser       = "ask_user"
	// MsgTypeAskUserResolved invalidates a pending AskUser prompt on every
	// client of the session (answered/cancelled/rewound/cleared). Unlike
	// ask_user it is repeat-safe: delivery may be duplicated (live broadcast,
	// reconnect replay, reconnect reconcile) — clients must treat repeats as
	// no-ops. The event travels as FLAT envelope fields (channel, chat_id,
	// request_id, reason) — see the AskUserResolved* fields on WSMessage.
	MsgTypeAskUserResolved = "ask_user_resolved"
	MsgTypeCard            = "card"
	MsgTypeUserEcho        = "user_echo"
	MsgTypeInjectUser      = "inject_user"
	MsgTypePluginWidgets   = "plugin_widgets"
	MsgTypeWebWidgets      = "web_widgets"
	MsgTypeTUIControlReq   = "tui_control_req"
	MsgTypeRunnerStatus    = "runner_status"
	MsgTypeSyncProgress    = "sync_progress"
	MsgTypeSession         = "session"
	MsgTypeGenUI           = "genui"
	MsgTypeResyncRequired  = "resync_required"
	MsgTypeBgTaskOutput    = "bg_task_output"
	MsgTypeQueueState      = "queue_state"
	MsgTypeGroupMessage    = "group.message"
	// MsgTypeDone carries one COMPLETE iteration block (IterationBlock) — one
	// frame per started iteration, including cancelled/interrupted iterations.
	// Additive: the legacy progress_structured fields are still sent.
	MsgTypeDone = "done"
	// MsgTypeFinal closes a turn (TurnFinalFrame) — exactly one frame per turn,
	// including empty and cancelled turns.
	MsgTypeFinal = "final"
	// MsgTypeStructuredMessage carries a structured message (ask_user/answer/
	// report/decision/...) to the session. Clients dedupe by Structured.MessageID.
	MsgTypeStructuredMessage = "structured_message"
	// MsgTypeStructuredDeleted notifies clients that structured messages were
	// deleted (e.g. from /api/inbox/delete) so local stores remove them live.
	MsgTypeStructuredDeleted = "structured_deleted"
	// MsgTypeCompaction notifies clients of a mid-turn inline context compaction.
	MsgTypeCompaction = "compaction"
	// MsgTypeAskUpdated notifies clients of a newly created or resolved AskCard.
	MsgTypeAskUpdated = "ask_updated"
	// MsgTypeArtifactUpdated notifies clients of a created, version-bumped, reviewed, or deleted SessionArtifact.
	MsgTypeArtifactUpdated = "artifact_updated"
	// MsgTypeReviewCommentsUpdated notifies clients of inline comment mutations on Artifacts or Code Review Diffs.
	MsgTypeReviewCommentsUpdated = "review_comments_updated"
	MsgTypePong                  = "__pong__"

	// Channel Plugin → xbot: tool declaration
	MsgTypeChannelTools = "channel_tools"

	// Channel Plugin → xbot: prompt declaration
	MsgTypeChannelPrompt = "channel_prompt"

	// Channel Plugin → xbot: web UI component declarations
	MsgTypeWebUI = "web_ui"

	// Web plugin v2 (frontend ESM plugin runtime) — server → client
	MsgTypeWebPluginInit          = "web_plugin_init"           // 激活/热加载：贡献点 + 模块 URL + 权限
	MsgTypeWebPluginDeactivate    = "web_plugin_deactivate"     // 卸载：前端执行 disposables
	MsgTypeWebPluginEvent         = "web_plugin_event"          // 后端事件 → 前端插件
	MsgTypeWebPluginPush          = "web_plugin_push"           // 后端插件主动推数据
	MsgTypeWebPluginRPC           = "web_plugin_rpc"            // 前端插件 → 后端 RPC 响应
	MsgTypeWebPluginConfigChanged = "web_plugin_config_changed" // 插件配置变更 → 前端插件（热重载）
)

// Client → Server message types
const (
	MsgTypeMessage         = "message"
	MsgTypeCancel          = "cancel"
	MsgTypeRPC             = "rpc"
	MsgTypeSubscribe       = "subscribe"
	MsgTypeSync            = "sync"
	MsgTypeTUIControlResp  = "tui_control_resp"
	MsgTypeAskUserResponse = "ask_user_response"
)

// ---------------------------------------------------------------------------
// TUIControlPayload — TUI control request/response over WS
// ---------------------------------------------------------------------------

// TUIControlPayload carries a TUI control request or response over WS.
type TUIControlPayload struct {
	Action string            `json:"action"`           // "switch" | "close" | "layout" | "theme"
	Params map[string]string `json:"params,omitempty"` // action-specific parameters
	Result map[string]string `json:"result,omitempty"` // response result
	Error  string            `json:"error,omitempty"`  // response error
}

// ---------------------------------------------------------------------------
// AskUser types
// ---------------------------------------------------------------------------

// AskUserResponse is the client response to an ask_user prompt.
type AskUserResponse struct {
	Answers   map[string]string `json:"answers"`   // question index -> answer
	Cancelled bool              `json:"cancelled"` // true = user cancelled
}

// ---------------------------------------------------------------------------
// WS message envelopes — shared between Server (channel/web.go) and Client (agent/transport_remote.go)
// ---------------------------------------------------------------------------

// WSMessage is the unified server→client WebSocket message envelope.
// Replaces the former wsMessage (channel/web.go) and wsIncomingMessage (agent/transport_remote.go).
type WSMessage struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
	Seq  uint64 `json:"seq,omitempty"`
	// Epoch identifies the server process instance that stamped this frame
	// (P1 / C-3: every frame carries (epoch, seq, chat_id)). It changes on
	// restart, which lets clients detect "seq restarted from zero" without
	// guessing (C-13). Stamped by WebChannel.stampAndBuffer for every SSE frame.
	Epoch           string             `json:"epoch,omitempty"`
	Content         string             `json:"content,omitempty"`
	OriginalContent string             `json:"original_content,omitempty"`
	TS              int64              `json:"ts,omitempty"`
	TaskID          string             `json:"task_id,omitempty"` // bg_task_output: which task this delta belongs to
	Progress        *ProgressEvent     `json:"progress,omitempty"`
	ProgressHistory string             `json:"progress_history,omitempty"`
	Channel         string             `json:"channel,omitempty"`
	ChatID          string             `json:"chat_id,omitempty"`
	RouteChannel    string             `json:"route_channel,omitempty"`
	RouteChatID     string             `json:"route_chat_id,omitempty"`
	SenderID        string             `json:"sender_id,omitempty"`
	SenderName      string             `json:"sender_name,omitempty"`
	ChatType        string             `json:"chat_type,omitempty"`
	SessionReset    bool               `json:"session_reset,omitempty"`
	Cancelled       bool               `json:"cancelled,omitempty"`   // true = turn was cancelled by user
	TurnID          uint64             `json:"turn_id,omitempty"`     // associates reply with user message by turn
	Interrupted     bool               `json:"interrupted,omitempty"` // true = ⚡ interject was delivered into the active turn
	Metadata        map[string]string  `json:"metadata,omitempty"`
	Result          json.RawMessage    `json:"result,omitempty"`
	Error           string             `json:"error,omitempty"`
	TUIControl      *TUIControlPayload `json:"tui_control,omitempty"`
	Session         *SessionEvent      `json:"session,omitempty"`
	QueueState      *QueueStatePayload `json:"queue_state,omitempty"`
	// Done carries the `done` frame payload (Type == MsgTypeDone): the complete
	// block of one iteration. Additive frame type — legacy progress fields stay.
	Done *IterationBlock `json:"done,omitempty"`
	// Final carries the `final` frame payload (Type == MsgTypeFinal): the turn
	// closing record. Exactly one per turn.
	Final *TurnFinalFrame `json:"final,omitempty"`
	// AskUserResolved (MsgTypeAskUserResolved): the prompt that stopped being
	// pending. Channel/ChatID identify the session, RequestID is the client's
	// idempotency key, Reason is "answered" | "cancelled" | "rewound" |
	// "cleared". Flat fields are the wire contract (mirrors the Web envelope
	// type — the front-end reads msg.reason / msg.chat_id directly).
	AskUserResolvedRequestID string `json:"request_id,omitempty"`
	AskUserResolvedReason    string `json:"reason,omitempty"`
	// AskUserResolvedCancelReason is only meaningful when Reason=="cancelled":
	// it says WHY (e.g. "ttl_expired"). Absent = user-initiated cancel.
	AskUserResolvedCancelReason string `json:"cancel_reason,omitempty"`
	// Structured carries a structured-message event (kind=ask_user/answer/...)
	// when Type == MsgTypeStructuredMessage. Clients dedupe by MessageID.
	Structured *StructuredMessage `json:"structured,omitempty"`
	// StructuredDeletedIDs carries deleted message IDs when Type == MsgTypeStructuredDeleted.
	StructuredDeletedIDs []int64 `json:"structured_deleted_ids,omitempty"`
	// Compaction carries an inline mid-turn compaction event when Type == MsgTypeCompaction.
	Compaction *CompactionEvent `json:"compaction,omitempty"`
	// AskCard carries an AskCard create/resolve event when Type == MsgTypeAskUpdated.
	AskCard *AskCard `json:"ask_card,omitempty"`
	// Artifact carries a SessionArtifact upsert/review event when Type == MsgTypeArtifactUpdated.
	Artifact *SessionArtifact `json:"artifact,omitempty"`
	// Notification carries a structured NotificationEnvelope on user_echo frames
	// (e.g. confirmed AskCard answers) so live clients render structured cards
	// immediately without flashing a plain user bubble.
	Notification *NotificationEnvelope `json:"notification,omitempty"`
	// ArtifactDeletedID carries the deleted artifact ID when Type == MsgTypeArtifactUpdated.
	ArtifactDeletedID string `json:"artifact_deleted_id,omitempty"`
	// ReviewCommentEvent carries comment mutations when Type == MsgTypeReviewCommentsUpdated.
	ReviewCommentEvent *ReviewCommentEvent `json:"review_comment_event,omitempty"`
}

// CompactionEvent notifies clients of an inline mid-turn context compaction.
type CompactionEvent struct {
	TurnID         uint64 `json:"turn_id,omitempty"`
	AfterIteration int    `json:"after_iteration"`
	Content        string `json:"content,omitempty"`
	Timestamp      int64  `json:"timestamp,omitempty"`
}

// QueueItemPayload describes a single queued message in the session queue
// (admitted to the serial per-chat queue but not yet dequeued for processing).
// Broadcast to Web via MsgTypeQueueState whenever the queue changes
// (enqueue / dequeue / cancel) so the Staging Tray can render the live queue.
type QueueItemPayload struct {
	MsgID      string `json:"msg_id"`      // requestID — the cancel handle
	TurnID     uint64 `json:"turn_id"`     // pre-allocated at admission
	Content    string `json:"content"`     // FULL content — the interject path re-sends it on cancel+resend (preview is truncated to ~80 runes)
	Preview    string `json:"preview"`     // first ~80 chars of content (tray rendering)
	Source     string `json:"source"`      // user | notification | answer | resume | command
	EnqueuedAt int64  `json:"enqueued_at"` // unix millis
}

// QueueStatePayload is the full snapshot of a session's pending queue.
// Frontends treat it as authoritative — no delta merging, snapshot replace.
type QueueStatePayload struct {
	Channel string             `json:"channel"`
	ChatID  string             `json:"chat_id"`
	Items   []QueueItemPayload `json:"items"`
}

// WSClientMessage is the unified client→server WebSocket message envelope.
// Replaces the former wsClientMessage (channel/web.go) and wsOutgoingMessage (agent/transport_remote.go).
type WSClientMessage struct {
	Type       string             `json:"type"`
	Content    string             `json:"content,omitempty"`
	FileIDs    []string           `json:"file_ids,omitempty"`
	FileNames  []string           `json:"file_names,omitempty"`
	FileSizes  []int64            `json:"file_sizes,omitempty"`
	UploadKeys []string           `json:"upload_keys,omitempty"`
	FileMimes  []string           `json:"file_mimes,omitempty"`
	Channel    string             `json:"channel,omitempty"`
	ChatID     string             `json:"chat_id,omitempty"`
	SenderID   string             `json:"sender_id,omitempty"`
	SenderName string             `json:"sender_name,omitempty"`
	ChatType   string             `json:"chat_type,omitempty"`
	LastSeq    uint64             `json:"last_seq,omitempty"`
	Resume     bool               `json:"resume,omitempty"`
	ID         string             `json:"id,omitempty"`
	Interrupt  bool               `json:"interrupt,omitempty"` // ⚡ interject: inject into the active turn instead of queueing
	Method     string             `json:"method,omitempty"`
	Params     json.RawMessage    `json:"params,omitempty"`
	TUIControl *TUIControlPayload `json:"tui_control,omitempty"`

	// ── 结构化消息（POST /api/message）──────────────────────────────────
	// 只要出现 Kind 或 Payload，handleMessage 就转入结构化分支（见
	// channel/web/web_structured.go）；旧客户端不带这些字段，走原有文本路径。
	Kind           string         `json:"kind,omitempty"`
	Payload        map[string]any `json:"payload,omitempty"`
	CorrelationID  string         `json:"correlation_id,omitempty"`
	ReplyTo        string         `json:"reply_to,omitempty"`
	IdempotencyKey string         `json:"idempotency_key,omitempty"`
	To             string         `json:"to,omitempty"`
	Text           string         `json:"text,omitempty"`
	// CreatedAt 可选（RFC3339）：导入/回填/演示数据用；缺省由服务端取 now。
	CreatedAt string `json:"created_at,omitempty"`
}
