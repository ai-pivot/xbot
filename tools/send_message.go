package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"xbot/internal/sessionaddr"

	"github.com/google/uuid"
	"xbot/bus"
	"xbot/llm"
	log "xbot/logger"
	"xbot/protocol"
)

// SendMessageTool sends a message to any addressable target.
// For groups, uses a meeting model: moderator controls who speaks via @mentions.
type SendMessageTool struct{}

func (t *SendMessageTool) Name() string { return "SendMessage" }

func (t *SendMessageTool) Description() string {
	return `Send a message to any addressable target (agent, group, peer group, session, or IM user).

## Addressing
- Agent: "agent:<role>/<instance>" (e.g., "agent:reviewer/cr1")
- User board: "user" (this session's owner) or "user:<owner_id>" — top-level agents only (see below)
- Group: "group:<id>" (e.g., "group:g1") — SubAgent meeting mode
- Peer Group: "peer:<group_id>" (e.g., "peer:dev-team") — async broadcast to independent agent sessions
- Session: "session:<session_key>" (e.g., "session:cli:session-abc") — async message to a specific agent session
- IM user (Feishu): "feishu:<open_id>" (e.g., "feishu:ou_xxx")
- **Parent agent: "parent"** — the agent/session that spawned you (sub-agents only; see below)

## Messaging your parent agent — to="parent"

A sub-agent may (and often should) message the agent that spawned it: interim findings, a
blocking question, or a decision you cannot make alone. Use the reserved alias
**to="parent"** — the platform derives the real address from your own session key, so you
never have to guess a role/instance:

- parent is another agent → delivered as agent:<parent-role>/<parent-instance>
- parent is the user session → delivered as session:<channel>:<chatID>

Examples:
- SendMessage(to="parent", message="Stage 1 done: build green, smoke 12/12. Continuing to stage 2.")
  → parent agent receives it in its own loop (busy: injected into its current iteration; idle: starts a turn).
- SendMessage(to="parent", message="Blocked: need approval to reboot b300-6. Options A/B/C — which?")
  → escalate a decision instead of guessing.
- SendMessage(to="parent", kind="ask_user", message="...")  → only if YOU are the top-level agent
  (nested sub-agents must escalate to their parent and let it decide about interrupting the user).

Notes:
- Turn-completion reports are already sent to the parent automatically — use to="parent" for
  information a human/agent must act on BEFORE your turn ends, not for "I finished" echoes.
- to="parent" outside a sub-agent session errors instead of falling back to any other target.
- Addresses are literal: "agent:<role>/<instance>" (no channel prefix), session:<channel>:<chatID>
  (never "session:agent:...").

## Agent target
Blocks until reply (RPC), returns the agent's response.

## Group target — Meeting Mode
Group chats work like a moderated meeting:
- Only the moderator's messages with @mentions trigger agents to speak.
- Messages without @mentions are added to the discussion history but do NOT trigger anyone.
- Each @mentioned agent receives the FULL discussion history + the current message.
- The agent's response is added to the history for future reference.

## Peer Group target — Async Broadcast
Sends a message to all members of a peer group (except yourself).
Messages are delivered asynchronously:
- If the target is busy (processing a turn), the message is injected as a tool result in their current iteration.
- If the target is idle, the message triggers a new conversation turn.
You must join the group first using JoinGroup. Use ListGroupMembers to see who's in the group.

Examples:
- SendMessage(to="group:g1", message="Let's discuss the API design.")
  → Adds moderator message to history. No agent triggered.
- SendMessage(to="group:g1", message="@agent:reviewer/r1 What do you think?")
  → Triggers agent:reviewer/r1 with full history + this question. Response added to history.
- SendMessage(to="group:g1", message="@agent:reviewer/r1 @agent:qa/t1 Please both review.")
  → Triggers both agents concurrently. Both see the same history. Both responses added.
  - SendMessage(to="peer:dev-team", message="Found a critical bug in auth module, please check.")
  → Async broadcast to all members in peer group "dev-team".

## IM target
Sends message immediately (fire-and-forget).

## User board target — "user" / "user:<owner_id>"
Delivers a CARD to the user's board instead of burying it in the chat stream — use it for
briefings the user must not miss, and for anything that needs the user's decision.
The card does NOT wake the session, does NOT appear in the chat history and does NOT enter
the LLM context; it is listed by GET /api/inbox until the user acts on it
(approve / reject / answer / dismiss). When the user acts, you receive one feedback message
in this session (repeated clicks never re-deliver).

- Allowed only for top-level agents (agent depth <= 1). Nested sub-agents must report to
  their parent agent, which decides whether the user should be interrupted.
- kind must be "report" (default when omitted) or "ask_user" (payload.questions required).
  decision/answer are replies to an agent, not cards.
- ask_user 的 payload 形状（照抄即可）：
  {"questions":[{"id":"q1","question":"问题文本（用户看到的）","options":[{"id":"a","label":"选项文字"}],"multi_select":false,"allow_other":true}]}
  选项必须写成 {id,label} 对象——只给字符串数组时 label 会丢，卡片会渲染成空复选框。
- Example: SendMessage(to="user", kind="report", message="N1 后端闭环完成：...",
  payload="{\"summary\":\"一句话结论\",\"needs_approval\":true}", idempotency_key="n1-1")`
}

type SendMessageParams struct {
	To      string `json:"to" jsonschema:"required,description=Target address: agent:<role>/<instance>, parent (your spawning agent/session), user (top-level only), group:/peer:/session:/feishu:"`
	Message string `json:"message" jsonschema:"required,description=Message content to send"`

	// 结构化消息（可选）。kind 缺省即普通文本，行为与旧版完全一致。
	// kind != text 时走 StructureAppend：落库 + CAS（批复/回答），不做普通投递。
	Kind           string `json:"kind,omitempty"`
	Payload        string `json:"payload,omitempty"`
	ReplyTo        string `json:"reply_to,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	CorrelationID  string `json:"correlation_id,omitempty"`
	WaitReply      bool   `json:"wait_reply,omitempty"`
	TimeoutSec     int    `json:"timeout_sec,omitempty"`
}

func (t *SendMessageTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		{Name: "to", Type: "string", Description: "Target address: agent:<role>/<instance>, \"parent\" (your spawning agent), user (top-level only), group:/peer:/session:/feishu:", Required: true},
		{Name: "message", Type: "string", Description: "Message content to send. For groups, use @agent:role/instance to trigger specific agents.", Required: true},
		{Name: "kind", Type: "string", Description: "Optional structured kind: report | ask_user | answer | decision. Omit or 'text' for a plain message. Use kind=decision to approve/reject (批复) an existing report/ask_user — then payload must contain {\"verdict\":\"approve|reject|modify\"} and reply_to must be the target message_id. " +
			"When kind=ask_user, the `message` field MUST carry the FULL context the user needs to decide — the user sees ONLY this message and the questions, nothing else (no chat history, no tool output). Write it as a self-contained briefing: (a) what triggered this question, (b) the concrete facts/numbers/paths involved, (c) what each option will cause, (d) what happens if the user picks nothing. Example: 'backend盘库发现 b300-9 根盘 97%（剩 6.6G），/tmp 下有 4 个 9 月实验副本共 77G 已导出 patch。A=立即删实验副本释放 77G；B=等今晚低峰再做。不做则明早可能写满触发告警。' A bare question without this context is a defect — the user will not be able to answer it."},
		{Name: "payload", Type: "string", Description: "Optional JSON object string carrying the structured body. Schema per kind — " +
			"report: {\"summary\":\"一句话结论\",\"needs_approval\":true}; " +
			"decision: {\"verdict\":\"approve|reject|modify\",\"comment\":\"...\"}; " +
			"answer: {\"answers\":{\"<question_id>\":\"答案\"}} or {\"cancelled\":true}; " +
			"ask_user: {\"questions\":[{\"id\":\"q1\",\"question\":\"给用户看的问题文本\",\"options\":[{\"id\":\"a\",\"label\":\"用户看到的选项文字\",\"description\":\"可选补充说明\"}],\"multi_select\":false,\"allow_other\":true,\"required\":true}]}. " +
			"ask_user 要点（2026-11-11 实测过空选项 bug）：① options 的每一项必须是 {id,label} 对象，`label` 才是渲染出来的文字；传纯字符串数组服务端会归一化，但显式写对象最稳。② multi_select=true 才渲染复选框，false/缺省是单选。③ allow_other=true 会额外给一个自由输入框。④ 每个 question 的 `id` 用于回传答案，同一 payload 内必须唯一；缺省时服务端会用问题文本前 24 字补。⑤ 只问真正需要用户拍板的事，options 建议 2–6 个。"},
		{Name: "reply_to", Type: "string", Description: "Required for kind=decision: the message_id being approved/rejected."},
		{Name: "idempotency_key", Type: "string", Description: "Optional. Same key twice = only one row (safe against double-clicks / retries)."},
		{Name: "correlation_id", Type: "string", Description: "Optional correlation key used to pair requests with replies (e.g. ask_user / report / agent RPC)."},
		{Name: "wait_reply", Type: "boolean", Description: "Optional. When true, blocks up to timeout_sec waiting for the target agent's reply or structured answer/decision matching correlation_id."},
		{Name: "timeout_sec", Type: "integer", Description: "Optional timeout in seconds when wait_reply=true (default 30, max 300)."},
	}
}

func (t *SendMessageTool) Execute(ctx *ToolContext, raw string) (*ToolResult, error) {
	var params SendMessageParams
	if err := json.Unmarshal([]byte(raw), &params); err != nil {
		return nil, err
	}

	addr := params.To
	if addr == "" {
		return nil, fmt.Errorf("invalid address format: empty")
	}

	// to="parent" 特殊路由：子代理主动给**父代理/父会话**发消息。
	// 必须在 kind 分支与地址 switch 之前解析（它本身不是任何前缀），解析结果再走
	// 常规 agent:/session: 路径 —— 不新造投递通道。
	if strings.EqualFold(strings.TrimSpace(addr), "parent") {
		resolved, err := resolveParentAddress(ctx)
		if err != nil {
			return nil, err
		}
		addr = resolved
	}

	// to="user" 特殊路由：落到**用户可见的会话**（用户看板），不是聊天流。
	// 必须在 kind 分支与地址 switch 之前判定 —— "user" 既不是 IM 前缀也不是会话地址。
	if isUserTarget(addr) {
		return t.sendToUserBoard(ctx, addr, params)
	}

	// Inter-agent ping-pong circuit breaker: prevent two autonomous agents from
	// entering an unbounded message loop burning tokens. Replies (answer/decision)
	// are exempt so legitimate RPC responses are never throttled.
	kindNorm := strings.ToLower(strings.TrimSpace(params.Kind))
	if kindNorm != "answer" && kindNorm != "decision" && isInterAgentRateLimitedAddr(addr) {
		callerKey := ""
		if ctx != nil {
			callerKey = strings.TrimSpace(ctx.CallerSessionKey)
			if callerKey == "" && ctx.Channel != "" && ctx.ChatID != "" {
				callerKey = sessionaddr.Key(ctx.Channel, ctx.ChatID)
			}
		}
		if err := checkInterAgentRateLimit(callerKey, addr); err != nil {
			return nil, err
		}
	}

	// 结构化分支：kind 缺省/为 text 时完全走旧路径（零回归）。
	if kindNorm != "" && kindNorm != "text" {
		return t.sendStructured(ctx, addr, kindNorm, params)
	}

	// Dispatch by address prefix using HasPrefix for robustness.
	switch {
	case strings.HasPrefix(addr, "agent:"):
		return t.sendToAgentWithParams(ctx, addr, params.Message, params)

	case strings.HasPrefix(addr, "group:"):
		return t.sendToGroup(ctx, addr, params.Message)

	case strings.HasPrefix(addr, "peer:"):
		return t.sendToPeerGroup(ctx, addr, params.Message)

	case strings.HasPrefix(addr, "session:"):
		// Strip "session:" prefix, rest is the session key (e.g. "cli:/path:session-name")
		return t.sendToSession(ctx, addr[len("session:"):], params.Message)
	}

	// 裸会话地址 `<channel>:<chatID>`（web:chat_x / cli:/path）。
	// ⛔ 不能落进下面的 IM 分支：WebChannel.Send 只往前端推一条 WS 消息，
	// **不注入目标会话、不落库、不起 turn** —— 于是"发送成功"但对方永远收不到
	// （2026-11-14 用户实测：子代理发给 web:chat_9C218CD94A75 全部丢失）。
	if a, ok := sessionaddr.Parse(addr); ok && isAgentSessionChannel(a.Channel) {
		return t.sendToSession(ctx, a.String(), params.Message)
	}

	// IM addresses go through Dispatcher — parse known IM prefixes
	channelName, chatID := parseAddress(addr)
	if ctx.MessageSender == nil {
		return nil, fmt.Errorf("message sending not available in this context")
	}

	result, err := sendMessageWithCtx(ctx, channelName, chatID, params.Message)
	if err != nil {
		return nil, fmt.Errorf("send failed: %w", err)
	}

	if result != "" {
		return NewResult(result), nil
	}
	return NewResult(fmt.Sprintf("Message sent to %s", params.To)), nil
}

// ── to="user"：用户看板特殊路由 ─────────────────────────────────────────────
//
// 用户原话（2026-10-29）："我希望 sendmsg 有个特殊路由 user，最上级 agent 可用这个
// 路由，这些消息会像项目进度管理那种卡片一样提示用户，用户交互后流转状态通知 agent"。
//
// 三条语义（与派发单 §2 对齐）：
//  1. **落点是用户可见的会话**（根会话，如 web:web-4），不是发起的子代理会话 ——
//     "用户看不到简报"的根因正是 report 落在子代理自己的会话库里。
//  2. **只有最上级 agent 能用**（AgentDepth ≤ 1，即由用户主会话直接 spawn 的那一层）。
//     更深的子代理必须上报父代理，由父代理决定是否打扰用户；**绝不静默降级**成普通 IM 发送。
//  3. **落库但不唤醒目标会话**（Silent）：卡片是给用户看的待办，不是给用户会话的
//     新一轮输入，否则会话会自己把自己拉起来。
//
// 存储仍是 session_messages 那一套结构化行（kind=report/ask_user），
// 不新造第二套存储；用户处理后的状态回流见 serverapp 的 resolve 回调。

// isUserTarget 判断地址是否命中 to="user" 特殊路由（"user" 或 "user:<owner>"）。
func isUserTarget(addr string) bool {
	return addr == "user" || strings.HasPrefix(addr, "user:")
}

// resolveParentAddress 把 to="parent" 解析成父代理/父会话的真实地址。
//
// 为什么需要它：子代理想把中途结论、提问或「需要父级拍板」的事上报，原先必须自己
// 拼 `agent:<role>/<instance>`（或 `session:<channel>:<chatID>`）。拼错就是一个静默
// 失败/投错人。`parent` 由平台从**本会话自己的 key** 推导，不依赖模型记忆。
//
// 规则（只做结构推导，不猜）：
//   - 本会话 key 形如 `channel:chat/role:instance`（interactive map key；可能带一层
//     `agent:` 前缀，先剥掉）；
//   - 去掉最后一段 `/role:instance` 得到父 key；
//   - 父 key 仍是 `channel:chat/role:instance` ⇒ 父是 agent ⇒ `agent:<role>/<instance>`；
//   - 父 key 是 `channel:chat`（主会话）⇒ `session:<channel>:<chatID>`。
func resolveParentAddress(ctx *ToolContext) (string, error) {
	key := strings.TrimSpace(ctx.CallerSessionKey)
	if key == "" {
		key = strings.TrimSpace(ctx.SessionKey)
	}
	// 只剥一层 agent: —— 嵌套会话的 map key 可能本身就以 agent: 作为 channel 名，
	// 连剥会把它解析到错误的父级。
	key = sessionaddr.TrimAgentLayers(key)
	if key == "" {
		return "", fmt.Errorf(`to="parent" is only available inside a sub-agent session (no session key)`)
	}
	slash := strings.LastIndex(key, "/")
	if slash <= 0 || slash == len(key)-1 {
		return "", fmt.Errorf(`to="parent" is only available inside a sub-agent session; %q has no parent`, key)
	}
	parent := key[:slash]
	channel, rest, ok := strings.Cut(parent, ":")
	if !ok || channel == "" || rest == "" {
		return "", fmt.Errorf(`to="parent": cannot parse parent session from %q`, key)
	}
	// 父仍是 agent：仅当 rest 末尾是 "/<role>:<instance>" 时才是父代理，
	// 避免把 CLI 路径（如 "/home/smith/repo"）误当成格式错误的 agent key。
	if j := strings.LastIndex(rest, "/"); j > 0 && j < len(rest)-1 {
		tail := rest[j+1:]
		if role, instance, hasColon := strings.Cut(tail, ":"); hasColon && role != "" && instance != "" {
			return "agent:" + role + "/" + instance, nil
		}
	}
	return "session:" + channel + ":" + rest, nil
}

// userBoardTarget 是 to="user" 的解析结果。
type userBoardTarget struct {
	Channel       string // 用户可见会话的渠道（根会话）
	ChatID        string
	SenderID      string // 卡片发起方（记录在行上，用于审计/看板展示）
	OriginSession string // 发起方物理会话 key（用户处理后回流到这里）
	OriginAgent   string // 发起方逻辑地址（agent:<role>/<instance>），可能是空
}

func (t *SendMessageTool) sendToUserBoard(ctx *ToolContext, addr string, p SendMessageParams) (*ToolResult, error) {
	// ① 权限：最上级 agent 才可用。判定用显式深度字段，不做任何字符串猜测。
	if ctx == nil {
		return nil, fmt.Errorf("to=%q is only available to top-level agents inside an agent session", addr)
	}
	if ctx.AgentDepth > 1 {
		return nil, fmt.Errorf("only top-level agents may target %q: this caller is at agent depth %d — nested sub-agents must report to their parent with SendMessage(to=\"agent:<role>/<instance>\") and let it decide whether to surface a card", addr, ctx.AgentDepth)
	}

	// ② 落点 & 归属
	target, err := resolveUserBoardTarget(ctx, addr)
	if err != nil {
		return nil, err
	}

	// ③ kind：看板只承载"待用户处理"的两类卡片。普通文本按 report 处理
	//    （用户要的"简报别被淹没"就是这个场景）。
	kind := strings.ToLower(strings.TrimSpace(p.Kind))
	if kind == "" || kind == "text" {
		kind = "report"
	}
	if kind != "report" && kind != "ask_user" {
		return nil, fmt.Errorf("to=%q only carries board items (kind=report|ask_user): got kind=%q — decision/answer are replies to agents, not cards for the user board", addr, kind)
	}

	var payload map[string]any
	if s := strings.TrimSpace(p.Payload); s != "" {
		if err := json.Unmarshal([]byte(s), &payload); err != nil {
			return nil, fmt.Errorf("payload must be a JSON object string: %w", err)
		}
	}
	// ask_user 卡片必须带问题：没有 questions 的卡片在看板上无内容可答，
	// 与 HTTP 入口（validateStructuredPayload）保持同一份契约。
	if kind == "ask_user" {
		if _, ok := payload["questions"]; !ok {
			return nil, fmt.Errorf("payload.questions is required for kind=ask_user (to=%q)", addr)
		}
		// 归一化 options：前端读 opt.label，而 protocol 侧 Options 是 []string。
		// 2026-11-11 实测不归一化会渲染出 N 个空复选框。
		protocol.NormalizeAskPayload(payload)
	}

	// ④ 落库（注入的 userNotice 实现；未注入 = 该运行时没有用户看板）
	fn := userNoticeAppend()
	if fn == nil {
		return nil, fmt.Errorf("user board (to=%q) is not available in this context", addr)
	}
	caller := CallerScope{Channel: ctx.Channel, ChatID: ctx.ChatID, SessionKey: ctx.CallerSessionKey}
	idem := strings.TrimSpace(p.IdempotencyKey)
	corrID := strings.TrimSpace(p.CorrelationID)
	if corrID == "" {
		if kind == "ask_user" {
			corrID = "ask-" + uuid.NewString()
		} else {
			corrID = "card-" + uuid.NewString()
		}
	}
	var waitCh <-chan string
	var cancelWait func()
	if p.WaitReply && corrID != "" {
		waitCh, cancelWait = RegisterCorrelationWaiter(corrID)
		defer cancelWait()
	}
	id, dup, err := fn(target.SenderID, caller, target.Channel, target.ChatID, protocol.StructuredMessageInput{
		Kind:           kind,
		Payload:        payload,
		CorrelationID:  corrID,
		Text:           p.Message,
		IdempotencyKey: idem,
		OriginSession:  target.OriginSession,
		OriginAgent:    target.OriginAgent,
		Silent:         true,
	})
	if err != nil {
		return nil, fmt.Errorf("user card (kind=%s → %s:%s) failed: %w", kind, target.Channel, target.ChatID, err)
	}
	RegisterInteractionTask(
		corrID,
		kind,
		id,
		p.Message,
		formatInteractionQuestions(payload),
		interactionScopeSession(ctx),
		interactionScopeSender(ctx),
	)

	if p.WaitReply && waitCh != nil {
		baseCtx := ctx.Ctx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		timeout := waitReplyTimeout(p.TimeoutSec, AgentRPCTimeout)
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case reply := <-waitCh:
			return NewResult(reply), nil
		case <-timer.C:
			return NewResult(fmt.Sprintf("卡片已提交到用户看板：%s #%d（%s:%s，task_id=%q，等待用户回复超时 %s；可继续工作或用 task_wait(task_id=[%q]) 继续等待）", kind, id, target.Channel, target.ChatID, corrID, timeout, corrID)), nil
		case <-baseCtx.Done():
			return nil, baseCtx.Err()
		}
	}

	note := ""
	if dup {
		note = "（幂等命中：该卡片此前已提交，未重复生效）"
	}
	return NewResult(fmt.Sprintf(
		"卡片已提交到用户看板：%s #%d（%s:%s，待处理）%s\nTask ID: %s\n- 用户处理后结果会自动推送通知；若还有其他独立工作可先继续。\n- 若下一步依赖用户回复，可直接调用 task_wait (task_id=[%q]) 等待，或用 task_read (task_id=%q) 查看当前状态与回答详情。",
		kind, id, target.Channel, target.ChatID, note, corrID, corrID, corrID,
	)), nil
}

// resolveUserBoardTarget 解析 to="user" 的落点、归属与回流目标。
//
// owner 口径：`user` = 本会话 owner；`user:<open_id>` 必须是**本会话已知的 owner**
// （本部署没有 open_id → 用户的映射表，凭空接受一个 id 就等于允许把卡片投进
// 别人的会话，所以这里显式拒绝并说清可用的值）。
func resolveUserBoardTarget(ctx *ToolContext, addr string) (userBoardTarget, error) {
	rootChannel, rootChatID := rootSessionOf(ctx)
	if rootChannel == "" || rootChatID == "" || rootChannel == "agent" {
		return userBoardTarget{}, fmt.Errorf("to=%q: cannot resolve the user's session from this context (channel=%q chat_id=%q root=%q) — send it from an agent session", addr, ctx.Channel, ctx.ChatID, ctx.RootSessionKey)
	}
	owner := firstNonEmptyString(ctx.OriginUserID, ctx.SenderID, rootChatID)
	if rest, ok := strings.CutPrefix(addr, "user:"); ok {
		want := strings.TrimSpace(rest)
		if want == "" {
			return userBoardTarget{}, fmt.Errorf("invalid address %q: use \"user\" (this session's owner) or \"user:<owner_id>\"", addr)
		}
		if want != owner && want != rootChatID && want != ctx.SenderID {
			return userBoardTarget{}, fmt.Errorf("unknown user %q for this session: only the current session owner (%q) is addressable from here", want, owner)
		}
	}
	originSession := strings.TrimSpace(ctx.CallerSessionKey)
	if originSession == "" {
		// ⛔ 2026-11-04 P0 兜底（用户报「我批的是首辅的 report，批复却发给了御前」）：
		// 子代理的 CallerSessionKey 由 spawn/restore 两条路径写入；任一漏写，
		// 旧逻辑就 fallback 到 rootChatID（用户根会话）⇒ 卡片 from.session 记成御前
		// ⇒ 用户批复回流到御前。这里再加一层：从**本次 Run 自己**还原子代理会话。
		if sk := interactiveOriginSession(ctx); sk != "" {
			originSession = sk
		}
	}
	if originSession == "" {
		originSession = sessionaddr.Key(rootChannel, rootChatID)
	}
	originAgent := ""
	if ctx.AgentDepth >= 1 {
		// AgentAddress 统一处理"带/不带 agent: 前缀"，避免双重前缀。
		originAgent = sessionaddr.AgentAddress(firstNonEmptyString(ctx.AgentID, ctx.SessionKey))
	}
	return userBoardTarget{
		Channel:       rootChannel,
		ChatID:        rootChatID,
		SenderID:      firstNonEmptyString(originAgent, owner),
		OriginSession: originSession,
		OriginAgent:   originAgent,
	}, nil
}

// rootSessionOf 返回调用方所在的**用户可见根会话**（channel, chatID）。
//
// 只用既有字段，不做 SessionKey 字符串手术：
//   - 子代理的 RunConfig.RootSessionKey 就是顶层会话 key（形如 "web:web-4"）；
//   - 主会话没有 RootSessionKey（或等于自身），用 Channel:ChatID。
//
// 返回值 channel=="agent" 表示"解析不到用户会话"，调用方必须报错而不是落库。
func rootSessionOf(ctx *ToolContext) (channel, chatID string) {
	key := strings.TrimSpace(ctx.RootSessionKey)
	if key == "" {
		key = sessionaddr.Key(strings.TrimSpace(ctx.Channel), strings.TrimSpace(ctx.ChatID))
	}
	addr, ok := sessionaddr.Parse(key)
	if !ok {
		return "", ""
	}
	return sessionaddr.Root(addr.Channel, addr.ChatID)
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// interactiveOriginSession 从**本次 Run 自己**推断「发起方是哪个 interactive 子代理」，
// 返回 interactive key（形如 "web:web-4/court.shoufu:main"，无 "agent:" 前缀）。
//
// ⛔ 2026-11-04 P0 第二层（端到端复测后仍然 from.session=web:web-4 的根因）：
// 子代理的 turn 有**两条互相独立**的执行路径，只有第一条会带上 CallerSessionKey：
//
//	① SendToInteractiveSession：cfg 来自交互会话快照（spawn/restore 写入），
//	   CallerSessionKey = interactive key；
//	② 会话队列 / processMessage：通知注入（drainAndProcessNotifications →
//	   injectBgUserMessage）、用户看板回流唤醒，走的都是**通用主会话路径**
//	   buildMainRunConfig → buildBaseRunConfig，那里**根本不设 CallerSessionKey**，
//	   而且 AgentDepth=0；ctx 里只剩：
//	     Channel="agent", ChatID="web:web-4/court.shoufu:main"（就是 interactive key）
//	     SessionKey=qualifyChatID("agent", chatID)="agent:web:web-4/court.shoufu:main"
//	     RootSessionKey=同一个 canonical key（buildBaseRunConfig 写入）
//	   所以只修 ① 时 ② 仍然把卡片记成御前会话，批复照样回流到御前 —— 这就是为什么
//	   「修了 restore 之后 from.session 还是 web:web-4」。
//
// 返回值必须与 ① 的 CallerSessionKey **逐字同形**：消费端
// serverapp.splitPhysicalSessionKey 靠「首个 ':' 在最后一个 '/' 之前」判定 agent 会话，
// 并要求 key 不带 "agent:" 前缀（否则会去开 "agent:agent:web:…" 这种畸形租户）。
//
// 主会话（"web:web-4"、CLI 会话 "cli:/path"）一律返回 ""，不能误伤。
func interactiveOriginSession(ctx *ToolContext) string {
	if ctx == nil {
		return ""
	}
	// ① 精确 owner key（spawn/restore/one-shot 三条路径都写 CallerSessionKey）——
	// 这是唯一权威来源。历史实现只认 SessionKey 的 `agent:<origin>/<role>:<instance>`
	// 旧形态；后来 SessionKey 变成调用链 ID（`main/taizi`，无 origin、无 agent:），
	// 两个分支全部落空 ⇒ 卡片 origin.session 回落到根会话 ⇒ 用户批复被投给主代理。
	if k := sessionaddr.Normalize(ctx.CallerSessionKey); k != "" && strings.Contains(k, "/") {
		return k
	}
	// ② 退路：SessionKey 仍是全键形态时用它（旧数据/外部构造的上下文）。
	if k := sessionaddr.Normalize(ctx.SessionKey); k != "" && strings.Contains(k, "/") &&
		strings.Contains(k, ":") && !strings.HasPrefix(k, "main/") {
		return k
	}
	// ③ agent 通道上 ctx.ChatID 本身就是交互 key（队列/外部构造上下文）。
	//    只在 channel=="agent" 时启用 —— CLI 会话的 chatID 是文件路径（含 "/"），
	//    无脑按 "/" 判断会把 "cli:/home/smith/src" 误认成子代理。
	if strings.TrimSpace(ctx.Channel) == sessionaddr.AgentChannel {
		if cid := sessionaddr.Normalize(ctx.ChatID); strings.Contains(cid, "/") {
			return cid
		}
	}
	return ""
}

// sendStructured 提交一条结构化消息（report / ask_user / answer / decision）。
//
// 语义与 web 的 POST /api/message 完全一致——共用同一份落地实现（落库 + CAS），
// 不做普通文本投递。三处硬约束：
//  1. kind=decision 必须带 reply_to（要批的目标 message_id）；
//  2. **禁止落到自身会话**：decision 是可投递（deliverable）的，落回自己会话会
//     把发起者再触发一轮，形成自激循环。主会话批复必须打到目标会话。
//  3. sender 记 ctx.OriginUserID（终端用户），用于审计"谁批的"。
func (t *SendMessageTool) sendStructured(ctx *ToolContext, addr, kind string, p SendMessageParams) (*ToolResult, error) {
	fn := structuredAppend()
	if fn == nil {
		return nil, fmt.Errorf("structured messages (kind=%s) are not available in this context", kind)
	}
	channel, chatID, err := structuredTarget(addr)
	if err != nil {
		return nil, err
	}

	var payload map[string]any
	if s := strings.TrimSpace(p.Payload); s != "" {
		if err := json.Unmarshal([]byte(s), &payload); err != nil {
			return nil, fmt.Errorf("payload must be a JSON object string: %w", err)
		}
	}
	replyTo := strings.TrimSpace(p.ReplyTo)
	if kind == "decision" && replyTo == "" {
		return nil, fmt.Errorf("reply_to (target message_id) is required for kind=decision")
	}

	// 身份：子代理记成 "agent:<role>:<instance>"，主会话记成终端用户。
	//
	// 判据用 SessionKey 而不是 ctx.AgentID —— 安全审计（2026-10-22）指出
	// AgentID 在 interactive 会话里来自 msg.ParentAgentID，只有 spawn 那一次
	// 赋值，后续 SendMessage 进来时大概率是空串，于是 sender 回落成 web-4，
	// 导致「顶层会话在网页批复」被自批规则误杀、而「顶层会话走工具批复」却能过。
	// SessionKey 形如 "agent:web:web-4/team.ops:main"，角色段总是存在。
	sender := ""
	if ctx != nil {
		sender = ctx.OriginUserID
		if sk := strings.TrimSpace(ctx.SessionKey); sk != "" {
			if i := strings.LastIndex(sk, "/"); i > 0 && i < len(sk)-1 && strings.Contains(sk, ":") {
				roleInst := sk[i+1:] // "team.ops:main"
				sender = "agent:" + strings.Replace(roleInst, ":", "/", 1)
			}
		}
		if sender == "" {
			sender = ctx.SenderID
		}
	}
	idempotency := strings.TrimSpace(p.IdempotencyKey)
	corrID := strings.TrimSpace(p.CorrelationID)
	if corrID == "" {
		corrID = idempotency
	}
	if corrID == "" && (kind == "ask_user" || kind == "report") {
		if kind == "ask_user" {
			corrID = "ask-" + uuid.NewString()
		} else {
			corrID = "card-" + uuid.NewString()
		}
	}

	caller := CallerScope{}
	if ctx != nil {
		caller = CallerScope{Channel: ctx.Channel, ChatID: ctx.ChatID, SessionKey: ctx.CallerSessionKey}
	}
	var waitCh <-chan string
	var cancelWait func()
	if p.WaitReply && (kind == "ask_user" || kind == "report") && corrID != "" {
		waitCh, cancelWait = RegisterCorrelationWaiter(corrID)
		defer cancelWait()
	}
	id, dup, err := fn(sender, caller, channel, chatID, protocol.StructuredMessageInput{
		Kind:           kind,
		Payload:        payload,
		CorrelationID:  corrID,
		ReplyTo:        replyTo,
		IdempotencyKey: idempotency,
		Text:           p.Message,
		Channel:        channel,
		ChatID:         chatID,
	})
	if err != nil {
		return nil, fmt.Errorf("structured send (kind=%s → %s:%s) failed: %w", kind, channel, chatID, err)
	}
	if (kind == "ask_user" || kind == "report") && corrID != "" {
		RegisterInteractionTask(
			corrID,
			kind,
			id,
			p.Message,
			formatInteractionQuestions(payload),
			interactionScopeSession(ctx),
			interactionScopeSender(ctx),
		)
	}

	if p.WaitReply && waitCh != nil {
		baseCtx := ctx.Ctx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		timeout := waitReplyTimeout(p.TimeoutSec, AgentRPCTimeout)
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case reply := <-waitCh:
			return NewResult(reply), nil
		case <-timer.C:
			return NewResult(fmt.Sprintf("%s 已提交：message #%d（%s:%s，task_id=%q，等待回复超时 %s）", kind, id, channel, chatID, corrID, timeout)), nil
		case <-baseCtx.Done():
			return nil, baseCtx.Err()
		}
	}

	note := ""
	if dup {
		note = "（幂等命中：该消息此前已提交，未重复生效）"
	}
	switch kind {
	case "decision":
		return NewResult(fmt.Sprintf("批复已提交：decision #%d → 目标 #%s（%s:%s）%s", id, replyTo, channel, chatID, note)), nil
	case "answer":
		return NewResult(fmt.Sprintf("回答已提交：answer #%d（%s:%s）%s", id, channel, chatID, note)), nil
	default:
		if (kind == "ask_user" || kind == "report") && corrID != "" {
			return NewResult(fmt.Sprintf(
				"%s 已提交：message #%d（%s:%s）%s\nTask ID: %s\n- 若下一步依赖对方回复，可调用 task_wait (task_id=[%q]) 等待，或用 task_read (task_id=%q) 查看状态与结果。",
				kind, id, channel, chatID, note, corrID, corrID, corrID,
			)), nil
		}
		return NewResult(fmt.Sprintf("%s 已提交：message #%d（%s:%s）%s", kind, id, channel, chatID, note)), nil
	}
}

func interactionScopeSession(ctx *ToolContext) string {
	if ctx == nil {
		return ""
	}
	if ctx.RootSessionKey != "" {
		return ctx.RootSessionKey
	}
	if ctx.Channel != "" && ctx.ChatID != "" {
		return sessionaddr.Key(ctx.Channel, ctx.ChatID)
	}
	return ctx.SessionKey
}

func interactionScopeSender(ctx *ToolContext) string {
	if ctx == nil {
		return ""
	}
	if ctx.OriginUserID != "" {
		return ctx.OriginUserID
	}
	return ctx.SenderID
}

func formatInteractionQuestions(payload map[string]any) string {
	if payload == nil {
		return ""
	}
	rawQs, ok := payload["questions"].([]any)
	if !ok || len(rawQs) == 0 {
		return ""
	}
	var b strings.Builder
	for i, rawQ := range rawQs {
		m, ok := rawQ.(map[string]any)
		if !ok {
			continue
		}
		qID, _ := m["id"].(string)
		qText, _ := m["question"].(string)
		if qText == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		if qID != "" {
			fmt.Fprintf(&b, "%d. [%s] %s", i+1, qID, qText)
		} else {
			fmt.Fprintf(&b, "%d. %s", i+1, qText)
		}
		if rawOpts, ok := m["options"].([]any); ok && len(rawOpts) > 0 {
			var opts []string
			for _, ro := range rawOpts {
				switch o := ro.(type) {
				case string:
					if o != "" {
						opts = append(opts, o)
					}
				case map[string]any:
					lbl, _ := o["label"].(string)
					if lbl == "" {
						lbl, _ = o["id"].(string)
					}
					if lbl != "" {
						opts = append(opts, lbl)
					}
				}
			}
			if len(opts) > 0 {
				fmt.Fprintf(&b, " (options: %s)", strings.Join(opts, " / "))
			}
		}
	}
	return b.String()
}

// structuredTarget 把 SendMessage 的地址解析成 (channel, chatID)。
// 结构化消息只能打到**具体会话**：group:/peer: 是广播地址，没有单一的落库目标。
func structuredTarget(addr string) (channel, chatID string, err error) {
	switch {
	case strings.HasPrefix(addr, "agent:"):
		rest := sessionaddr.TrimAgentLayers(addr)
		if rest == "" || rest == addr {
			return "", "", fmt.Errorf("invalid address %q: missing role/instance", addr)
		}
		return "agent", rest, nil
	case strings.HasPrefix(addr, "session:"):
		key := strings.TrimPrefix(addr, "session:")
		i := strings.Index(key, ":")
		if i <= 0 || i == len(key)-1 {
			return "", "", fmt.Errorf("invalid session address %q: want session:<channel>:<chatID>", addr)
		}
		return key[:i], key[i+1:], nil
	case strings.HasPrefix(addr, "group:"), strings.HasPrefix(addr, "peer:"):
		return "", "", fmt.Errorf("kind != text cannot target %q: structured messages need one concrete session (agent:role/instance or session:<channel>:<chatID>)", addr)
	}
	ch, chat := parseAddress(addr)
	if chat == "" {
		return "", "", fmt.Errorf("invalid address %q: structured messages need a concrete session, e.g. agent:backend/main or session:web:chat_X", addr)
	}
	return ch, chat, nil
}

// sendToAgent sends a message to a single agent via Dispatcher.
// The agent must have been registered as an AgentChannel (by SubAgent or CreateChat).
// If the caller is in a group, the target must also be a member of the same group.
func waitReplyTimeout(timeoutSec int, fallback time.Duration) time.Duration {
	if timeoutSec <= 0 {
		return fallback
	}
	if timeoutSec > 300 {
		timeoutSec = 300
	}
	return time.Duration(timeoutSec) * time.Second
}

func (t *SendMessageTool) sendToAgent(ctx *ToolContext, addr, message string) (*ToolResult, error) {
	return t.sendToAgentWithParams(ctx, addr, message, SendMessageParams{})
}

func (t *SendMessageTool) sendToAgentWithParams(ctx *ToolContext, addr, message string, p SendMessageParams) (*ToolResult, error) {
	// Group membership check: if caller is in a group, target must be a fellow member.
	if ctx.GroupID != "" {
		if !isInGroup(ctx, addr) {
			return nil, fmt.Errorf("cross-group messaging not allowed: you are in group %s but %s is not a member", ctx.GroupID, addr)
		}
	}

	baseCtx := ctx.Ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}

	if ctx.InteractiveSendReviveFn != nil {
		handled, reply, err := ctx.InteractiveSendReviveFn(baseCtx, InteractiveSendRequest{
			Caller:        CallerScope{Channel: ctx.Channel, ChatID: ctx.ChatID, SessionKey: ctx.CallerSessionKey},
			TargetAddr:    addr,
			SenderID:      firstNonEmptyString(ctx.OriginUserID, ctx.SenderID, "agent"),
			Content:       message,
			CorrelationID: strings.TrimSpace(p.CorrelationID),
			WaitReply:     p.WaitReply,
			Timeout:       waitReplyTimeout(p.TimeoutSec, AgentRPCTimeout),
		})
		if err != nil {
			return nil, fmt.Errorf("agent send failed: %w", err)
		}
		if handled {
			if reply == "" {
				return NewResult(fmt.Sprintf("Message delivered to %s.", addr)), nil
			}
			return NewResult(reply), nil
		}
	}

	if ctx.MessageSender == nil {
		return nil, fmt.Errorf("message sending not available in this context")
	}
	// **立刻成功**（用户 2026-09-14：「sendmessage 工具有可能卡死，必须立刻成功」）：
	// 旧实现整段等目标 agent 的回复（最多 AgentRPCTimeout=30s），目标忙/卡住时工具就卡死。
	// 现在只在 SendMessageAwaitReply（2s）窗口内顺手拿回复；拿不到就立即回"已投递"，
	// 投递在后台继续（独立 ctx，绝不用工具 ctx —— 工具返回后它会被取消）。
	// 当 wait_reply=true 时显式等待最多 timeout_sec（默认 AgentRPCTimeout=30s）。
	type sendOutcome struct {
		reply string
		err   error
	}
	outcomeCh := make(chan sendOutcome, 1)
	go func() {
		detached := *ctx
		rpcTimeout := AgentRPCTimeout
		if p.WaitReply {
			rpcTimeout = waitReplyTimeout(p.TimeoutSec, AgentRPCTimeout)
		}
		rCtx, cancel := context.WithTimeout(context.WithoutCancel(baseCtx), rpcTimeout)
		defer cancel()
		detached.Ctx = rCtx
		reply, err := sendMessageWithCtx(&detached, addr, "", message)
		// ── P0（2026-09-16 用户报告：subagent 用 `agent:recov-e8e9/ws` 发消息失败）──
		// agent 地址是**作为频道名**投递的，而 `agent:<role>/<instance>` 频道只在
		// "同进程 spawn 且未卸载"期间存在（tools/subagent.go 注册/unload 注销、TTL
		// 淘汰）⇒ 查不到时 dispatcher 只回 `unknown channel: agent:…`，对调用方毫无
		// 指向性。这里补两件事：
		//   ① role/instance 写反是常见笔误 → 用**颠倒地址**再投一次（仅当确为两段式）；
		//   ② 仍失败 → 把错误翻译成可操作指引（而不是让模型自己猜）。
		if err != nil && isUnknownAgentChannelErr(err) {
			if swapped := swapAgentAddress(addr); swapped != "" {
				if r2, err2 := sendMessageWithCtx(&detached, swapped, "", message); err2 == nil {
					log.WithFields(log.Fields{"requested": addr, "used": swapped}).
						Warn("SendMessage: role/instance looked swapped — delivered to the swapped agent address")
					reply, err = r2, nil
				}
			}
		}
		if err != nil && isUnknownAgentChannelErr(err) {
			err = fmt.Errorf("%s 不可达：该 interactive agent 未在本进程注册"+
				"（interactive agent 仅在其存活期间可寻址；unload 或超时淘汰即注销）。"+
				"请确认地址形式为 agent:<role>/<instance>（不要颠倒），"+
				"必要时先用 CreateChat / SubAgent 把它拉起，或改用 session:<key> / peer:<group> 联系。"+
				"原始错误：%w", addr, err)
		}
		outcomeCh <- sendOutcome{reply: reply, err: err}
	}()
	await := SendMessageAwaitReply
	if p.WaitReply {
		await = waitReplyTimeout(p.TimeoutSec, AgentRPCTimeout)
	}
	timer := time.NewTimer(await)
	defer timer.Stop()
	select {
	case out := <-outcomeCh:
		if out.err != nil {
			return nil, fmt.Errorf("agent send failed: %w", out.err)
		}
		if out.reply == "" {
			return nil, fmt.Errorf("agent %s returned empty response (session may have ended)", addr)
		}
		return NewResult(out.reply), nil
	case <-timer.C:
		if p.WaitReply {
			return NewResult(fmt.Sprintf(
				"Message delivered to %s, still running (timed out after %s waiting for reply); reply will arrive asynchronously.",
				addr, await)), nil
		}
		return NewResult(fmt.Sprintf(
			"Message delivered to %s. It is still working, so no reply yet — keep going; any reply arrives asynchronously.",
			addr)), nil
	case <-baseCtx.Done():
		if p.WaitReply {
			return nil, baseCtx.Err()
		}
		return NewResult(fmt.Sprintf(
			"Message delivered to %s. It is still working, so no reply yet — keep going; any reply arrives asynchronously.",
			addr)), nil
	}
}

// isUnknownAgentChannelErr reports whether err is the Dispatcher's
// "unknown channel: <name>" failure — i.e. no channel is registered under that
// name in this process. For `agent:<role>/<instance>` targets that means the
// interactive agent is not currently alive here (never spawned in this process,
// unloaded, or TTL-evicted) — see 2026-09-16 user report.
func isUnknownAgentChannelErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "unknown channel")
}

// swapAgentAddress rewrites `agent:<a>/<b>` into `agent:<b>/<a>`. Models
// (and humans) routinely mix up role and instance — the reported failure was
// `agent:recov-e8e9/ws`, where "recov-e8e9" reads like an instance and "ws" like
// a role. Returns "" when the address is not a two-segment `agent:` address
// (nothing to swap) or the segments are identical.
func swapAgentAddress(addr string) string {
	rest := sessionaddr.TrimAgentLayers(addr)
	if rest == addr {
		return ""
	}
	role, instance, ok := strings.Cut(rest, "/")
	if !ok || role == "" || instance == "" || role == instance {
		return ""
	}
	return "agent:" + instance + "/" + role
}

// isInGroup checks if addr is a member of the caller's group.
func isInGroup(ctx *ToolContext, addr string) bool {
	for _, m := range ctx.GroupMembers {
		if m == addr {
			return true
		}
	}
	return false
}

// sendToGroup handles virtual group messaging.
// The group has NO message store — it only defines a membership boundary.
// Messages are sent directly to agent members (each agent has its own session).
// sendToGroup handles virtual group messaging.
// The group has NO message store — it only defines a membership boundary.
// Messages are sent directly to agent members (each agent has its own session).
// @mentioned agents receive the message prefixed with group context.
// Without @mentions, the message is broadcast to all members.
func (t *SendMessageTool) sendToGroup(ctx *ToolContext, groupName, message string) (*ToolResult, error) {
	gm, ok := GetGroup(groupName)
	if !ok {
		return nil, fmt.Errorf("group %q not found (create it with CreateChat first)", groupName)
	}
	// Snapshot members under lock to avoid concurrent modification.
	gm.mu.RLock()
	closed := gm.Closed
	members := make([]string, len(gm.Members))
	copy(members, gm.Members)
	gm.mu.RUnlock()

	if closed {
		return nil, fmt.Errorf("group %q is closed", groupName)
	}

	if ctx.MessageSender == nil {
		return nil, fmt.Errorf("message sending not available in this context")
	}

	// Timeout protection to prevent indefinite blocking on agent RPCs.
	baseCtx := ctx.Ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	timeoutCtx, cancel := context.WithTimeout(baseCtx, AgentRPCTimeout)
	defer cancel()
	ctxWithTimeout := *ctx
	ctxWithTimeout.Ctx = timeoutCtx

	mentions := parseMentions(message)

	// memberResult collects the result of a concurrent agent send.
	type memberResult struct {
		addr   string
		result string
		err    error
	}

	// Without @mentions, broadcast to all members concurrently.
	if len(mentions) == 0 {
		results := make(chan memberResult, len(members))
		var wg sync.WaitGroup
		for _, memberAddr := range members {
			wg.Add(1)
			go func(addr string) {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil {
						results <- memberResult{addr: addr, err: fmt.Errorf("panic: %v", r)}
					}
				}()
				prefixedMsg := fmt.Sprintf("[group:%s] %s", groupName, message)
				result, err := sendMessageWithCtx(&ctxWithTimeout, addr, "", prefixedMsg)
				results <- memberResult{addr: addr, result: result, err: err}
			}(memberAddr)
		}
		wg.Wait()
		close(results)

		var responses []string
		for r := range results {
			if r.err != nil {
				responses = append(responses, fmt.Sprintf("[WARN] %s: %v", r.addr, r.err))
			} else {
				responses = append(responses, fmt.Sprintf("[→ %s]: %s", r.addr, truncateMsg(r.result, 200)))
			}
		}
		return NewResult(fmt.Sprintf("Broadcast to group %s (%d members):\n%s",
			groupName, len(members), strings.Join(responses, "\n"))), nil
	}

	// @mentioned agents: send concurrently with group context prefix.
	// Filter to valid members first, then launch concurrent sends.
	var responses []string
	var validMentions []string
	for _, agentAddr := range mentions {
		if !gm.IsMember(agentAddr) {
			responses = append(responses, fmt.Sprintf("[REJECT] %s is not a member of group %s", agentAddr, groupName))
			continue
		}
		validMentions = append(validMentions, agentAddr)
	}

	if len(validMentions) > 0 {
		results := make(chan memberResult, len(validMentions))
		var wg sync.WaitGroup
		for _, agentAddr := range validMentions {
			wg.Add(1)
			go func(addr string) {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil {
						results <- memberResult{addr: addr, err: fmt.Errorf("panic: %v", r)}
					}
				}()
				prefixedMsg := fmt.Sprintf("[group:%s] %s", groupName, message)
				result, err := sendMessageWithCtx(&ctxWithTimeout, addr, "", prefixedMsg)
				results <- memberResult{addr: addr, result: result, err: err}
			}(agentAddr)
		}
		wg.Wait()
		close(results)

		for r := range results {
			if r.err != nil {
				responses = append(responses, fmt.Sprintf("[ERROR] %s: %v", r.addr, r.err))
			} else {
				responses = append(responses, fmt.Sprintf("[%s]:\n%s", r.addr, truncateMsg(r.result, 500)))
			}
		}
	}

	return NewResult(strings.Join(responses, "\n\n---\n\n")), nil
}

// sendToSession sends a message to a specific agent session by session key.
// Uses PeerMessageFn (injectPeerMessage) — same mechanism as bgtask:
// busy→fake tool result, idle→user message.
func (t *SendMessageTool) sendToSession(ctx *ToolContext, targetSessionKey, message string) (*ToolResult, error) {
	if targetSessionKey == "" {
		return nil, fmt.Errorf("session key is empty")
	}
	// 自身判定必须用**本会话自己的 key**，而不是 ctx.Channel/ChatID。
	// 子代理的 Channel/ChatID 指向的是父会话（日志/落库用它），拿它比会把
	// "给父会话发消息" 误判成 "给自己发消息" 而拒掉。
	selfKey := sessionaddr.Normalize(firstNonEmptyString(ctx.CallerSessionKey, ctx.BgSessionKey, qualifySessionKey(ctx)))
	if k := sessionaddr.Normalize(targetSessionKey); selfKey != "" && k == selfKey {
		return nil, fmt.Errorf("cannot send message to yourself")
	}

	// CLI 会话间的 peer 注入（fake tool result / 排队）优先。
	if ctx.PeerMessageFn != nil {
		result := ctx.PeerMessageFn(targetSessionKey, message)
		return NewResult(fmt.Sprintf("Message delivered to session %s: %s", targetSessionKey, result)), nil
	}

	addr, ok := sessionaddr.Parse(sessionaddr.Normalize(targetSessionKey))
	if !ok {
		return nil, fmt.Errorf("invalid session key %q: want <channel>:<chatID>", targetSessionKey)
	}

	// ⛔ 回退：交互子代理没有 PeerMessageFn（它只给 CLI 会话装）。旧实现在这里
	// 直接报 "session messaging not available in this context"，于是 `to="parent"`
	// 在顶层子代理（父是用户会话）必然失败。
	//
	// 正确原语是 **InjectInbound**：把消息作为入站事件注入目标会话，走完整的
	// Agent 处理循环（落库 + 起 turn + 回复回流）。
	// 绝不能用 dispatcher（WebChannel.Send 只是往前端推 WS，不注入、不落库）——
	// 那会造成"工具报成功、对方从未收到"的静默丢失。
	if ctx.InjectInbound != nil {
		sender := firstNonEmptyString(ctx.OriginUserID, ctx.SenderID, "agent")
		ctx.InjectInbound(addr.Channel, addr.ChatID, sender, message)
		return NewResult(fmt.Sprintf("Message delivered to session %s (injected as an inbound user message; the target agent will process it in its own loop)", targetSessionKey)), nil
	}
	if ctx.MessageSender == nil {
		return nil, fmt.Errorf("session messaging not available in this context (neither InjectInbound nor a dispatcher is wired)")
	}
	// 最后的兜底：只能做 UI 推送。明确告知调用方"未注入"，避免误以为已送达。
	if _, err := sendMessageWithCtx(ctx, addr.Channel, addr.ChatID, message); err != nil {
		return nil, fmt.Errorf("send to session %s failed: %w", targetSessionKey, err)
	}
	return NewResult(fmt.Sprintf("Message pushed to the UI of session %s only (NOT injected into the agent loop — no InjectInbound in this context)", targetSessionKey)), nil
}

// isAgentSessionChannel 报告该 channel 名是否是可注入的会话渠道（web/cli）。
// IM 渠道（feishu 等）必须继续走 dispatcher，不能当作会话注入。
func isAgentSessionChannel(name string) bool {
	switch name {
	case "web", "cli":
		return true
	}
	return false
}

// sendToPeerGroup sends a message to all members of a peer group (except the sender).
// Uses PeerMessageFn (wired from Agent.injectPeerMessage) which handles
// busy/idle injection: busy→fake tool result, idle→user message.
func (t *SendMessageTool) sendToPeerGroup(ctx *ToolContext, peerGroupName, message string) (*ToolResult, error) {
	pg, ok := GetPeerGroup(peerGroupName)
	if !ok {
		return nil, fmt.Errorf("peer group %q not found (use JoinGroup to create or join one)", peerGroupName)
	}

	if ctx.PeerMessageFn == nil {
		return nil, fmt.Errorf("peer group messaging not available in this context")
	}

	// Verify sender is a member
	sessionKey := qualifySessionKey(ctx)
	if !pg.IsMember(sessionKey) {
		return nil, fmt.Errorf("you are not a member of peer group %q (use JoinGroup to join)", peerGroupName)
	}

	members := pg.GetMembers()
	senderName := sessionKey
	// Find sender's display name
	for _, m := range members {
		if m.SessionKey == sessionKey {
			senderName = m.Name
			break
		}
	}

	var responses []string
	for _, m := range members {
		if m.SessionKey == sessionKey {
			continue // skip self
		}
		prefixedMsg := fmt.Sprintf("[peer:%s] %s:\n%s", pg.ID, senderName, message)
		result := ctx.PeerMessageFn(m.SessionKey, prefixedMsg)
		responses = append(responses, fmt.Sprintf("→ %s: %s", m.Name, result))
	}

	if len(responses) == 0 {
		return NewResult(fmt.Sprintf("You are the only member in peer group %q.", peerGroupName)), nil
	}

	return NewResult(fmt.Sprintf("Message sent to peer group **%s** (%d recipients):\n%s",
		peerGroupName, len(responses), strings.Join(responses, "\n"))), nil
}

// parseMentions extracts @agent:role/instance addresses from a message.
// Returns unique addresses in order of first appearance.
// Validates that each address contains a "/" (role/instance format).
func parseMentions(message string) []string {
	var result []string
	seen := make(map[string]bool)
	// Find all @agent:xxx/yyy patterns
	for i := 0; i < len(message); i++ {
		if message[i] == '@' && i+6 < len(message) && message[i+1:i+7] == "agent:" {
			// Find end of address (whitespace or end of string)
			end := len(message)
			for j := i + 7; j < len(message); j++ {
				if message[j] == ' ' || message[j] == '\n' || message[j] == '\t' || message[j] == '\r' {
					end = j
					break
				}
			}
			addr := message[i+1 : end] // strip the @
			// Validate: must contain "/" to be a valid agent:role/instance address.
			// Rejects bare "agent:" or "agent:role" (no instance).
			if addr != "" && strings.Contains(addr, "/") && !seen[addr] {
				seen[addr] = true
				result = append(result, addr)
			}
		}
	}
	return result
}

// loadRoleFromCtx loads a SubAgentRole using the ToolContext's sandbox and directory info.
func loadRoleFromCtx(ctx *ToolContext, roleName string) (*SubAgentRole, bool) {
	EnsureSynced(ctx)
	originUserID := ctx.OriginUserID
	if originUserID == "" {
		originUserID = ctx.SenderID
	}

	var roleSb Sandbox
	var roleUserID string
	var userAgentDirs []string
	if shouldUseSandbox(ctx) {
		roleSb = ctx.Sandbox
		roleUserID = originUserID
		if sbDir := sandboxBaseDir(ctx); sbDir != "" {
			userAgentDirs = append(userAgentDirs, filepath.Join(sbDir, "agents"))
		}
	} else {
		if originUserID != "" && ctx.WorkingDir != "" {
			userAgentDirs = append(userAgentDirs, UserAgentsRoot(ctx.WorkingDir, originUserID))
		}
		if ctx.WorkspaceRoot != "" {
			userAgentDirs = append(userAgentDirs, filepath.Join(ctx.WorkspaceRoot, ".agents"))
		}
	}

	role, ok := GetSubAgentRoleSandbox(ctx.Ctx, roleName, roleSb, roleUserID, userAgentDirs...)
	return role, ok
}

// parseAddress splits an address into (channelName, chatID).
// "agent:reviewer" → ("agent:reviewer", "")
// "feishu:ou_xxx" → ("feishu", "ou_xxx")
// "group:rt1" → ("group:rt1", "")
func parseAddress(addr string) (channelName, chatID string) {
	// Known IM prefixes = the built-in channels (checked longest-first to avoid
	// ambiguity). Plugin-provided channels are intentionally NOT listed: a plugin
	// channel address must be passed whole (its channel name) — if we ever want
	// `plugin:chatID` addressing, the prefix set should be derived from the
	// channel registry instead of growing this hardcoded list.
	imPrefixes := []string{"feishu", "web", "cli"}
	for _, prefix := range imPrefixes {
		if len(addr) > len(prefix)+1 && addr[:len(prefix)+1] == prefix+":" {
			return prefix, addr[len(prefix)+1:]
		}
	}
	// Agent or group: the whole address is the channel name
	return addr, ""
}

// truncateMsg limits a string to n bytes with a " ..." suffix, cutting on a
// UTF-8 rune boundary (message content is routinely CJK — a raw s[:n] would
// hand the model invalid UTF-8).
func truncateMsg(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return TruncateHeadPreview(s, n)
}

// sendMessageWithCtx sends a message via MessageSender, using MessageSenderCtx
// (which propagates caller context for cancellation) when available.
// Falls back to plain MessageSender for backward compatibility.
func sendMessageWithCtx(ctx *ToolContext, channelName, chatID, content string) (string, error) {
	if senderCtx, ok := ctx.MessageSender.(bus.MessageSenderCtx); ok {
		return senderCtx.SendMessageCtx(ctx.Ctx, channelName, chatID, content)
	}
	return ctx.MessageSender.SendMessage(channelName, chatID, content)
}

const (
	interAgentRateLimitWindow = 60 * time.Second
	interAgentRateLimitMax    = 12
)

var (
	interAgentRateMu     sync.Mutex
	interAgentRateWindow = make(map[string][]time.Time)
)

func isInterAgentRateLimitedAddr(addr string) bool {
	if strings.HasPrefix(addr, "agent:") ||
		strings.HasPrefix(addr, "group:") ||
		strings.HasPrefix(addr, "peer:") ||
		strings.HasPrefix(addr, "session:") {
		return true
	}
	if a, ok := sessionaddr.Parse(addr); ok && isAgentSessionChannel(a.Channel) {
		return true
	}
	return false
}

// checkInterAgentRateLimit enforces a sliding-window limit per (caller, target)
// pair to stop runaway inter-agent ping-pong loops.
func checkInterAgentRateLimit(callerKey, target string) error {
	if callerKey == "" || target == "" {
		return nil
	}
	key := callerKey + "->" + target
	now := time.Now()
	cutoff := now.Add(-interAgentRateLimitWindow)

	interAgentRateMu.Lock()
	defer interAgentRateMu.Unlock()

	// Periodically prune expired keys if the map grows large.
	if len(interAgentRateWindow) > 512 {
		for k, times := range interAgentRateWindow {
			if len(times) == 0 || times[len(times)-1].Before(cutoff) {
				delete(interAgentRateWindow, k)
			}
		}
	}

	recent := interAgentRateWindow[key]
	kept := recent[:0]
	for _, ts := range recent {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= interAgentRateLimitMax {
		interAgentRateWindow[key] = kept
		return fmt.Errorf("inter-agent rate limit exceeded: sent %d messages from %q to %q within %s (possible ping-pong loop; pause and aggregate instead of chatting back-and-forth)",
			len(kept), callerKey, target, interAgentRateLimitWindow)
	}
	interAgentRateWindow[key] = append(kept, now)
	return nil
}
