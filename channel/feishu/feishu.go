package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"xbot/bus"
	"xbot/config"
	"xbot/internal/ctxkeys"
	log "xbot/logger"
	"xbot/prompt"
	"xbot/protocol"
	"xbot/storage"
	"xbot/tools"

	ch "xbot/channel"
	"xbot/channel/web"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkcontact "github.com/larksuite/oapi-sdk-go/v3/service/contact/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

// toStringValue converts any value to string. Strings are passed through,
// other types are JSON-marshaled.
func toStringValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	data, _ := json.Marshal(v)
	return string(data)
}

// FeishuConfig 飞书渠道配置
type FeishuConfig struct {
	AppID             string   // App ID
	AppSecret         string   // App Secret
	EncryptKey        string   // 事件订阅加密 Key（可选）
	VerificationToken string   // 事件订阅验证 Token（可选）
	AllowFrom         []string // 允许的用户 open_id 白名单（空则允许所有人）
	// Output 选择进度渲染：
	//   "cot"  = 飞书**原生 CoT（思考过程）**—— reasoning 进思考区、每个工具
	//            icon+title、工具结果 code block，最终答复仍走普通消息
	//            （对齐 dsh-lark：src/runtime.ts 的 /open-apis/im/v1/message_cot）；
	//   其他值 = 既有 CardKit 流式卡片。
	// 生产由 serverapp 默认给 "cot"（见 channelOutput）；测试直接构造渠道时为
	// 零值 ⇒ 走卡片路径（卡片契约的测试不受影响）。
	Output string
}

// SettingsCallbacks holds the callback functions for settings card interaction.
// Injected from Agent to decouple channel from agent packages.
type SettingsCallbacks struct {
	LLMList      func(senderID string) ([]protocol.ModelEntry, protocol.ModelEntry)                                      // (allEntries, currentEntry)
	LLMSet       func(senderID, subID, model string) error                                                               // switch model
	LLMGetConfig func(senderID string) (provider, baseURL, model string, ok bool)                                        // user config (no key)
	LLMSetConfig func(senderID, provider, baseURL, apiKey, model string, maxOutputTokens int, thinkingMode string) error // create/update config
	LLMDelete    func(senderID string) error                                                                             // revert to global
	// LLMGetMaxContext 获取 (subID, model) 对应的 max_context 设置（0 = 使用默认值）。
	// subID/model 为空时回退到会话级解析（兼容无模型选择器的旧 UI）。
	LLMGetMaxContext func(senderID, subID, model string) int
	// LLMSetMaxContext 设置 (subID, model) 对应的 max_context。
	// subID/model 为空时回退到会话级解析。
	LLMSetMaxContext func(senderID, subID, model string, maxContext int) error
	// LLMGetMaxOutputTokens 获取 (subID, model) 对应的 max_output_tokens（0 = 使用默认值 8192）。
	// subID/model 为空时回退到会话级解析。
	LLMGetMaxOutputTokens func(senderID, subID, model string) int
	// LLMSetMaxOutputTokens 设置 (subID, model) 对应的 max_output_tokens。
	// subID/model 为空时回退到会话级解析。
	LLMSetMaxOutputTokens func(senderID, subID, model string, maxTokens int) error
	// LLMGetThinkingMode 获取用户当前 thinking_mode（"" = auto）
	LLMGetThinkingMode func(senderID string) string
	// LLMSetThinkingMode 设置用户 thinking_mode
	LLMSetThinkingMode func(senderID string, mode string) error

	// ch.Subscription management (multi-subscription support)
	LLMListSubscriptions      func(senderID string) ([]ch.Subscription, error)  // list all user subscriptions
	LLMGetDefaultSubscription func(senderID string) (*ch.Subscription, error)   // get active subscription
	LLMAddSubscription        func(senderID string, sub *ch.Subscription) error // add a new subscription
	LLMUpdateSubscription     func(id string, sub *ch.Subscription) error       // update an existing subscription
	LLMRemoveSubscription     func(id string) error                             // remove by subscription ID
	LLMSetDefaultSubscription func(id string) error                             // set as active subscription
	LLMRenameSubscription     func(id, name string) error                       // rename subscription
	// LLMSetSubscriptionEnabled toggles a subscription's enabled flag (v40).
	// Disabled subscriptions are excluded from model lists and resolution.
	LLMSetSubscriptionEnabled func(id string, enabled bool) error // toggle subscription enabled

	ContextModeGet func() string
	ContextModeSet func(mode string) error

	// MetricsGet 获取当前运行指标（用于设置页展示）
	MetricsGet func() string

	// Model tier get/set (per-user config, stored in user_settings DB)
	// LLMGetModelTier returns the current (subID, model) mapping for a tier
	// ("vanguard"/"balance"/"swift") for the given user. subID may be empty
	// for legacy configs that store plain model names.
	LLMGetModelTier func(senderID, tier string) (subID, model string)
	// LLMSetModelTier sets the (subID, model) mapping for a tier for the given
	// user and persists to user_settings DB.
	LLMSetModelTier func(senderID, tier, subID, model string) error
	// LLMListAllModels returns all (subscription, model) entries for the
	// given user's subscriptions (for tier selectors). Same ModelEntry type
	// used by the model selector — ensures tier options show subID+model,
	// not bare names.
	LLMListAllModels func(senderID string) []protocol.ModelEntry

	// RunnerList lists every managed machine (no credentials included).
	RunnerList func() ([]tools.RunnerInfo, error)
	// RunnerCreate registers (or re-keys) a runner and returns the connect command.
	RunnerCreate func(name, mode, dockerImage, workspace string, llm tools.RunnerLLMSettings) (string, error)
	// RunnerDelete removes a runner.
	RunnerDelete func(name string) error
	// RunnerConnectCmd returns the connect command for an existing runner.
	RunnerConnectCmd func(name string) (string, error)
	// RunnerSessionGet reports the runner bound to a session and its online status.
	RunnerSessionGet func(channelName, chatID string) (string, bool)
	// RunnerSessionSet binds a session to a runner ("" = local host).
	RunnerSessionSet func(channelName, chatID, name string) error

	// FeishuWebLink links a Feishu user to a web account (creates web user if needed).
	// Returns the web username on success.
	FeishuWebLink func(feishuUserID, username, password string) (string, error)
	// FeishuWebGetLinked returns the linked web username and whether linked.
	FeishuWebGetLinked func(feishuUserID string) (string, bool)
	// FeishuWebUnlink removes the Feishu-Web account link.
	FeishuWebUnlink func(feishuUserID string) error

	// ── 记忆管理（危险区） ──
	MemoryClear    func(senderID, chatID, targetType string) error // 执行清空（targetType: "session"/"core_persona"/"core_human"/...）
	MemoryGetStats func(senderID, chatID string) map[string]string // 获取各项记忆统计
}

// FeishuChannel 飞书渠道实现
type FeishuChannel struct {
	config      FeishuConfig
	msgBus      *bus.MessageBus
	client      *lark.Client
	wsClient    *larkws.Client
	running     atomic.Bool
	stopCh      chan struct{}
	stopOnce    sync.Once
	mu          sync.Mutex
	botOpenID   string
	botName     atomic.Value         // 机器人名称，用于引用消息中标识自己（存储 string）
	adminChatID string               // admin 会话 ID（用于权限控制）
	webDB       storage.WebAuthStore // web 用户存储（用于 admin 创建用户命令）

	// 消息去重缓存
	processedIDs   map[string]struct{}
	processedOrder []string
	maxProcessed   int
	processedMu    sync.Mutex // 专门保护 processedIDs 和 processedOrder

	// OpenID -> 用户姓名缓存
	userNameCache map[string]string
	userNameMu    sync.RWMutex

	// @mention 闭环状态（接收感知 + 群成员 TTL 缓存 + 回复 at 转换）。
	// 见 feishu_mention.go：nameIndex（mention 记忆 Name→OpenID）+ memberCache。
	mentions *mentionRegistry

	// 卡片 message_id -> card_id 映射（用于回调路由）
	cardMsgIDs sync.Map

	// CardBuilder for card callback handling
	cardBuilder *tools.CardBuilder

	// Settings card callbacks (injected from Agent via main.go)
	settingsCallbacks SettingsCallbacks

	// Model card two-level selector: per-sender "currently viewing subscription"
	// (subscription select → model select). Kept in memory; defaults to the
	// active subscription when unset.
	settingsSubMu     sync.Mutex
	settingsSubFilter map[string]string // senderID → subID

	// Permission control
	approvalState *protocol.ApprovalState
	approvalsMu   sync.Mutex
	approvals     map[string]*feishuPendingApproval

	// AskUser pending state: key is "chatID:senderID" → waiting for user's answer
	askUserMu sync.Mutex
	askUsers  map[string]*feishuPendingAskUser

	// LinkAccountFn consumes a link code for the given channel identity.
	// Returns a human-readable result message.
	linkAccountFn func(code, channel, channelUserID string) (string, error)

	// CardKit streaming progress cards, keyed by chatID. The card is posted as a
	// REPLY to the user's inbound message: `im.message.reply` needs only the
	// parent message_id, while `im.message.create` needs a correct
	// receive_id_type that cannot be derived from our synthetic chat ids
	// (e.g. "chat_…" — Feishu rejects it as neither open_id nor chat_id).
	streamCardsMu sync.Mutex
	streamCards   map[string]*feishuStreamCard
	// streamCardsBroken marks chats whose progress card could not be created, so
	// we stop retrying FOR THAT CHAT ONLY.
	//
	// ⚠️ Per-chat by design (regression fix 2026-09-13): this used to be a single
	// global bool, so ONE chat's failure (e.g. a group chat with no reply target,
	// Feishu code 99992351) silenced progress for EVERY chat in the process —
	// the user saw nothing until the final reply. It is cleared when a new
	// inbound message arrives for that chat (new turn → reply target is known).
	streamCardsBroken map[string]struct{}
	// streamCardAcked records chats that already received the one-shot fallback
	// ack for the current turn (progress card unavailable) — cleared on the next
	// inbound message. Prevents both silence AND per-event spam.
	streamCardAcked map[string]struct{}
	// cotEnabled 决定进度走原生 CoT（对齐 dsh-lark）还是 CardKit 卡片。
	// 由 FeishuConfig.Output == "cot" 打开；测试构造的渠道为零值 ⇒ 保持卡片路径。
	cotEnabled bool
	// Native CoT（飞书原生「思考过程」）渲染器，按 chatID 索引 —— 对齐 dsh-lark
	// (omdsh-dev/dsh-lark)：进度渲染成平台的思考过程（reasoning 区 + 每个工具
	// icon/title + 工具结果 code block），**最终答复仍走普通消息**。创建/写入失败
	// 即降级到上面的 CardKit 卡片（思考过程是呈现，答案从不依赖它）。
	cotMu        sync.Mutex
	cotRenderers map[string]*feishuCoTRenderer

	// inboundMsgIDs remembers the latest inbound message id per chat so the
	// progress card can be posted as a reply to it.
	inboundMsgIDsMu sync.Mutex
	inboundMsgIDs   map[string]string
	// realChatIDs 记录「渠道会话键 → 入站事件里的真实 chat_id（oc_…）」。
	// ⚠️ 会话键是合成 id（`chat_…`），飞书同时拒收为 open_id 与 chat_id（见本包
	// 214 行注释：卡片路径当初因此改为 reply 到入站 message_id）。原生 CoT 的建卡
	// 接口只接受 receive_id ⇒ 必须用真实 chat_id，否则 code=10001 invalid receive_id
	// ⇒ 思考过程整段丢失（用户报告「完全看不到中间进度」）。
	realChatIDsMu sync.Mutex
	realChatIDs   map[string]string
}

type feishuPendingApproval struct {
	Request          tools.ApprovalRequest
	ChatID           string
	SenderID         string
	MessageID        string
	ResultCh         chan tools.ApprovalResult
	CreatedAt        time.Time
	ApproveAction    string
	DenyAction       string
	DenySubmitAction string
}

// feishuPendingAskUser tracks an active AskUser waiting for user response.
type feishuPendingAskUser struct {
	ChatID    string
	SenderID  string
	Questions []ch.AskQItem
	CreatedAt time.Time
	// Answers tracks per-question answers: question index → answer text.
	// Used in multi-question mode to collect all answers before submitting.
	Answers map[int]string
}

// NewFeishuChannel 创建飞书渠道
func NewFeishuChannel(cfg FeishuConfig, msgBus *bus.MessageBus) *FeishuChannel {
	return &FeishuChannel{
		config:            cfg,
		msgBus:            msgBus,
		stopCh:            make(chan struct{}),
		processedIDs:      make(map[string]struct{}),
		maxProcessed:      1000,
		userNameCache:     make(map[string]string),
		mentions:          newMentionRegistry(),
		approvals:         make(map[string]*feishuPendingApproval),
		askUsers:          make(map[string]*feishuPendingAskUser),
		streamCards:       make(map[string]*feishuStreamCard),
		streamCardsBroken: make(map[string]struct{}),
		streamCardAcked:   make(map[string]struct{}),
		cotEnabled:        cfg.Output == "cot",
		cotRenderers:      make(map[string]*feishuCoTRenderer),
		inboundMsgIDs:     make(map[string]string),
		realChatIDs:       make(map[string]string),
	}
}

func (f *FeishuChannel) Name() string { return "feishu" }

// PreReplyNotify implements channel.PreReplyNotifier — FALSE: progress renders
// ONLY through the CardKit streaming card.
//
// ⚠️ Two-sided contract (both lessons are from 2026-09-13):
//   - true  → the agent also sends its ack card, so the user sees TWO cards
//     (old ack card + streaming card) = double render. That is why
//     master's ack must NOT be re-enabled for progress.
//   - false → the card is the only progress channel, so the card path MUST be
//     reliable: per-chat failure marking, reply-target-only posting, and
//     a one-shot text fallback when a real chat's card is unavailable
//     (see ensureStreamCard / streamCardFallbackAck).
func (f *FeishuChannel) PreReplyNotify() bool { return false }

// ChannelSystemParts 返回飞书渠道的特化 prompt。
// 由 main.go 中的适配器调用，注入到 agent 中间件 pipeline。
func (f *FeishuChannel) ChannelSystemParts(ctx context.Context, chatID, senderID string) map[string]string {
	return map[string]string{
		"05_channel_feishu": prompt.FeishuChannel,
	}
}

// SetCardBuilder sets the CardBuilder for card callback handling.
func (f *FeishuChannel) SetCardBuilder(builder *tools.CardBuilder) {
	f.cardBuilder = builder
}

// SetApprovalState stores the ApprovalState reference so Start() can wire a Feishu approval handler.
func (f *FeishuChannel) SetApprovalState(state *protocol.ApprovalState) {
	f.approvalState = state
}

// SetSettingsCallbacks injects settings card callbacks from Agent.
func (f *FeishuChannel) SetSettingsCallbacks(cb SettingsCallbacks) {
	f.settingsCallbacks = cb
}

// SetLinkAccountFn sets the callback for consuming link codes from Feishu.
func (f *FeishuChannel) SetLinkAccountFn(fn func(code, channel, channelUserID string) (string, error)) {
	f.linkAccountFn = fn
}

// SetAdminChatID sets the admin chat ID for admin-only commands.
func (f *FeishuChannel) SetAdminChatID(chatID string) {
	f.adminChatID = chatID
}

// SetWebDB sets the web-user store for admin user creation commands.
// Backend-agnostic (storage.WebAuthStore): SQLite or PG.
func (f *FeishuChannel) SetWebDB(store storage.WebAuthStore) {
	f.webDB = store
}

// Start 启动飞书 WebSocket 长连接
func (f *FeishuChannel) Start() error {
	if f.config.AppID == "" || f.config.AppSecret == "" {
		return fmt.Errorf("feishu app_id and app_secret are required")
	}

	f.running.Store(true)

	// 创建 Lark 客户端（用于发送消息）
	f.client = lark.NewClient(f.config.AppID, f.config.AppSecret,
		lark.WithLogLevel(larkcore.LogLevelInfo),
	)

	// 初始化机器人自身 open_id（用于群聊 @ 识别）
	if err := f.refreshBotOpenID(context.Background()); err != nil {
		log.WithError(err).Warn("Feishu: failed to initialize bot open_id from bot/v3/info")
	}

	if f.approvalState != nil {
		f.approvalState.SetHandler(NewFeishuApprovalHandler(f))
	}

	// 创建事件处理器
	eventHandler := dispatcher.NewEventDispatcher(
		f.config.VerificationToken,
		f.config.EncryptKey,
	).OnP2MessageReceiveV1(f.onMessage).
		OnP2CardActionTrigger(f.onCardAction)

	// 创建 WebSocket 客户端
	f.wsClient = larkws.NewClient(
		f.config.AppID,
		f.config.AppSecret,
		larkws.WithEventHandler(eventHandler),
		larkws.WithLogLevel(larkcore.LogLevelInfo),
	)

	log.Info("Feishu bot starting with WebSocket long connection...")

	// wsClient.Start() 会阻塞
	err := f.wsClient.Start(context.Background())
	if err != nil {
		return fmt.Errorf("feishu WebSocket failed: %w", err)
	}
	return nil
}

// Stop 停止飞书渠道
func (f *FeishuChannel) Stop() {
	f.stopOnce.Do(func() {
		if f.stopCh != nil {
			close(f.stopCh)
		}
	})
	if !f.running.CompareAndSwap(true, false) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	log.Info("Feishu bot stopped")
}

const feishuInboundSendTimeout = 5 * time.Second

// sendInbound pushes an inbound message onto msgBus.Inbound with context,
// channel-stop, and timeout guards so Feishu callback goroutines never wedge
// indefinitely during shutdown or bus backpressure.
func (f *FeishuChannel) sendInbound(ctx context.Context, msg bus.InboundMessage) bool {
	if f.msgBus == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(feishuInboundSendTimeout)
	defer timer.Stop()
	select {
	case f.msgBus.Inbound <- msg:
		return true
	case <-ctx.Done():
		log.WithError(ctx.Err()).WithField("chat_id", msg.ChatID).Warn("Feishu: dropped inbound message (context cancelled)")
		return false
	case <-f.stopCh:
		log.WithField("chat_id", msg.ChatID).Warn("Feishu: dropped inbound message (channel stopped)")
		return false
	case <-timer.C:
		log.WithField("chat_id", msg.ChatID).Warn("Feishu: dropped inbound message (inbound bus full, timed out)")
		return false
	}
}

// getUserName 通过 Contact API 获取用户姓名，带内存缓存
// 对于 bot 类型的 sender（以 "cli_" 开头），返回机器人名称
func (f *FeishuChannel) getUserName(openID string) string {
	if openID == "" {
		return ""
	}

	// Bot open_id 通常以 "cli_" 开头，返回机器人名称
	if strings.HasPrefix(openID, "cli_") {
		if v := f.botName.Load(); v != nil {
			if name := v.(string); name != "" {
				return name
			}
		}
		return "Bot"
	}

	f.userNameMu.RLock()
	name, ok := f.userNameCache[openID]
	f.userNameMu.RUnlock()
	if ok {
		return name
	}

	req := larkcontact.NewGetUserReqBuilder().
		UserId(openID).
		UserIdType("open_id").
		Build()
	resp, err := f.client.Contact.User.Get(context.Background(), req)
	if err != nil {
		log.WithError(err).WithField("open_id", openID).Warn("Feishu: failed to get user info")
		return ""
	}
	if !resp.Success() {
		log.WithFields(log.Fields{
			"open_id": openID,
			"code":    resp.Code,
			"msg":     resp.Msg,
		}).Warn("Feishu: get user info API error")
		return ""
	}

	resolved := ""
	if resp.Data != nil && resp.Data.User != nil && resp.Data.User.Name != nil {
		resolved = *resp.Data.User.Name
	}

	f.userNameMu.Lock()
	f.userNameCache[openID] = resolved
	f.userNameMu.Unlock()

	return resolved
}

// Send 发送消息到飞书，返回平台消息 ID
func (f *FeishuChannel) Send(msg ch.OutboundMsg) (string, error) {
	if f.client == nil {
		return "", fmt.Errorf("feishu client not initialized")
	}

	// 表情回复：metadata 中带 add_reaction 时，对指定消息添加表情后返回
	if msg.Metadata != nil && msg.Metadata["add_reaction"] != "" {
		targetMsgID := msg.Metadata["reaction_message_id"]
		emojiType := msg.Metadata["add_reaction"]
		if targetMsgID != "" {
			if err := f.addReaction(targetMsgID, emojiType); err != nil {
				log.WithError(err).WithField("message_id", targetMsgID).Warn("Feishu: failed to add reaction")
			}
		}
		return "", nil
	}

	// AskUser: build and send an interactive card with buttons/options, then register pending state.
	if msg.WaitingUser {
		f.closeStreamCard(msg.ChatID)
		return f.sendAskUserCard(msg)
	}

	// card builder 生成的完整卡片 JSON，走正常 patch/reply/send 流程
	// 格式: __FEISHU_CARD__:card_id:{"schema":...}
	if strings.HasPrefix(msg.Content, "__FEISHU_CARD__:") {
		payload := strings.TrimPrefix(msg.Content, "__FEISHU_CARD__:")

		cardID := ""
		cardJSON := payload
		if idx := strings.Index(payload, ":{"); idx >= 0 {
			cardID = payload[:idx]
			cardJSON = payload[idx+1:]
		}

		updateMsgID := ""
		replyTo := ""
		if msg.Metadata != nil {
			updateMsgID = msg.Metadata["update_message_id"]
			replyTo = msg.Metadata["message_id"]
		}
		// 这张完整卡片会取代正在流式的进度卡片：先收尾（关闭流式）再发送，
		// 否则卡片实体会一直停在「生成中」。旧的流式消息随后走既有
		// 「新建 + 删除旧进度消息」路径清理掉。
		if card := f.takeStreamCard(msg.ChatID); card != nil {
			if err := card.finalize(""); err != nil {
				log.WithError(err).WithField("card_id", card.cardID).
					Warn("Feishu: stream card finalize before card send failed")
			}
			if updateMsgID == "" {
				updateMsgID = card.messageID
			}
		}

		var msgID string
		// 尝试 patch 进度消息为卡片内容（同类型消息可直接替换）
		if updateMsgID != "" {
			if err := f.patchMessage(updateMsgID, []byte(cardJSON)); err != nil {
				log.WithError(err).WithField("message_id", updateMsgID).Warn("Feishu: card patch failed (likely cross-type), creating new message")
			} else {
				msgID = updateMsgID
			}
		}
		if msgID == "" {
			var err error
			if replyTo != "" {
				msgID, err = f.sendReplyMessage(msg.ChatID, replyTo, []byte(cardJSON))
			} else {
				msgID, err = f.sendNormalMessage(msg.ChatID, []byte(cardJSON))
			}
			if err != nil {
				return "", err
			}
			// 卡片创建为新消息后，删除旧的进度消息避免刷屏
			if updateMsgID != "" {
				if delErr := f.deleteMessage(updateMsgID); delErr != nil {
					log.WithError(delErr).WithField("message_id", updateMsgID).Warn("Feishu: failed to delete progress message after card send")
				}
			}
		}

		if cardID != "" && msgID != "" {
			f.cardMsgIDs.Store(msgID, cardID)
		}
		// Cache card JSON for callback responses (prevent Feishu from restoring card)
		if cardID != "" && f.cardBuilder != nil {
			f.cardBuilder.StoreCardJSON(cardID, []byte(cardJSON))
		}
		return msgID, nil
	}

	originalLen := len(msg.Content)
	log.WithFields(log.Fields{
		"chat_id":     msg.ChatID,
		"content_len": originalLen,
	}).Debug("Feishu: sending message")

	// 1) 提取 markdown 中的本地文件链接 [name](path)，上传并单独发送，从内容中移除
	content := f.extractAndSendLocalFiles(msg.ChatID, msg.Content)
	// 2) 替换 markdown 中的本地图片引用 ![alt](path) 为飞书 image_key
	content = f.replaceLocalImages(content)
	// @提及：LLM 直接输出飞书原生 <at id=open_id>名字</at> 标签（open_id 由
	// 群成员名单注入提供，prompt 教学见 prompt/channels/feishu.md）——不做事后
	// 转换（@名字 自动匹配已按用户决策移除：误判 + bug 多）。

	// 3) CardKit 流式卡片收尾（feishu_stream_card.go）：进度由**结构化**进度流
	// （SendProgress / SendStreamContent）驱动，这里只处理 turn 的最终回复 ——
	// 把已打开的卡片收尾（写最终文本 + 关流式），不新建消息。放在空内容判断
	// 之前 —— 取消的 turn 会用空内容收尾已打开的卡片。
	if msg.Metadata != nil && msg.Metadata[ch.MetaFinalReply] == "true" {
		// 原生 CoT：收尾思考过程（RUN_FINISHED）。
		usedCoT := f.closeCoTRunReporting(msg.ChatID, "")
		if id, ok := f.streamCardSend(msg, content, true); ok {
			return id, nil
		}
		// 答案继续走下面的卡片路径：飞书**只有卡片能渲染 markdown**（标题/列表/表格/
		// 代码块）——上一版把它改成 msg_type=text（纯文本）导致"最终回复没有渲染
		// md"（用户 2026-09-17 截图：`# 🌁 青海国庆天气` 原样显示）。
		// `usedCoT` 仅用于诊断日志：过程在原生思考过程里，答案是一条独立消息。
		if usedCoT {
			log.WithField("chat_id", msg.ChatID).Debug("Feishu: cot handled the process; answer goes as its own message")
		}
	}

	if strings.TrimSpace(content) == "" {
		return "", nil
	}

	if len(content) != originalLen {
		log.WithFields(log.Fields{
			"original_len": originalLen,
			"final_len":    len(content),
		}).Debug("Feishu: content length changed after processing")
	}

	// 飞书卡片对 markdown 表格数量有上限（约 3 个），超出会被 API 拒绝
	content = limitMarkdownTables(content, 3)

	// 构建消息卡片
	card := f.buildCard(content)
	cardJSON, err := json.Marshal(card)
	if err != nil {
		return "", fmt.Errorf("marshal card: %w", err)
	}

	// 检查是否需要更新已有消息（Patch 模式）
	updateMsgID := ""
	if msg.Metadata != nil {
		updateMsgID = msg.Metadata["update_message_id"]
	}
	if updateMsgID != "" {
		if err := f.patchMessage(updateMsgID, cardJSON); err != nil {
			log.WithError(err).WithField("message_id", updateMsgID).Warn("Feishu: patch failed, falling back to create")
		} else {
			return updateMsgID, nil
		}
	}

	// 检查是否需要回复消息（reply 模式）
	messageID := ""
	if msg.Metadata != nil {
		messageID = msg.Metadata["message_id"]
	}

	if messageID != "" {
		return f.sendReplyMessage(msg.ChatID, messageID, cardJSON)
	}

	return f.sendNormalMessage(msg.ChatID, cardJSON)
}

// sendReplyMessage 发送回复消息，返回新消息的 message_id
func (f *FeishuChannel) sendReplyMessage(chatID, parentID string, cardJSON []byte) (string, error) {
	req := larkim.NewReplyMessageReqBuilder().
		MessageId(parentID).
		Body(larkim.NewReplyMessageReqBodyBuilder().
			MsgType("interactive").
			Content(string(cardJSON)).
			Build()).
		Build()

	log.WithFields(log.Fields{
		"chat_id":   chatID,
		"parent_id": parentID,
		"card_len":  len(cardJSON),
	}).Debug("Feishu: sending reply message")

	resp, err := f.client.Im.Message.Reply(context.Background(), req)
	if err != nil {
		return "", fmt.Errorf("send feishu reply message: %w", err)
	}
	if !resp.Success() {
		return "", fmt.Errorf("feishu API error: code=%d, msg=%s", resp.Code, resp.Msg)
	}

	msgID := ""
	if resp.Data != nil && resp.Data.MessageId != nil {
		msgID = *resp.Data.MessageId
	}

	log.WithFields(log.Fields{
		"chat_id":    chatID,
		"parent_id":  parentID,
		"message_id": msgID,
	}).Debug("Feishu reply message sent")
	return msgID, nil
}

// sendNormalMessage 发送普通消息，返回新消息的 message_id
func (f *FeishuChannel) sendNormalMessage(chatID string, cardJSON []byte) (string, error) {
	receiveIDType := "chat_id"
	if !strings.HasPrefix(chatID, "oc_") {
		receiveIDType = "open_id"
	}

	log.WithFields(log.Fields{
		"chat_id":  chatID,
		"card_len": len(cardJSON),
	}).Debug("Feishu: sending normal message")

	req := larkim.NewCreateMessageReqBuilder().
		ReceiveIdType(receiveIDType).
		Body(larkim.NewCreateMessageReqBodyBuilder().
			ReceiveId(chatID).
			MsgType("interactive").
			Content(string(cardJSON)).
			Build()).
		Build()

	resp, err := f.client.Im.Message.Create(context.Background(), req)
	if err != nil {
		return "", fmt.Errorf("send feishu message: %w", err)
	}
	if !resp.Success() {
		return "", fmt.Errorf("feishu API error: code=%d, msg=%s", resp.Code, resp.Msg)
	}

	msgID := ""
	if resp.Data != nil && resp.Data.MessageId != nil {
		msgID = *resp.Data.MessageId
	}

	log.WithFields(log.Fields{
		"chat_id":    chatID,
		"message_id": msgID,
	}).Debug("Feishu message sent")
	return msgID, nil
}

// patchMessage 更新已有的卡片消息（原地替换内容，避免刷屏）
func (f *FeishuChannel) patchMessage(messageID string, cardJSON []byte) error {
	req := larkim.NewPatchMessageReqBuilder().
		MessageId(messageID).
		Body(larkim.NewPatchMessageReqBodyBuilder().
			Content(string(cardJSON)).
			Build()).
		Build()

	resp, err := f.client.Im.Message.Patch(context.Background(), req)
	if err != nil {
		return fmt.Errorf("patch feishu message: %w", err)
	}
	if !resp.Success() {
		return fmt.Errorf("feishu patch API error: code=%d, msg=%s detail: %s", resp.Code, resp.Msg, resp.ErrorResp())
	}

	log.WithField("message_id", messageID).Debug("Feishu message patched")
	return nil
}

// deleteMessage 撤回/删除单条消息（用于卡片发送后清理进度消息）
func (f *FeishuChannel) deleteMessage(messageID string) error {
	req := larkim.NewDeleteMessageReqBuilder().
		MessageId(messageID).
		Build()

	resp, err := f.client.Im.Message.Delete(context.Background(), req)
	if err != nil {
		return fmt.Errorf("delete feishu message: %w", err)
	}
	if !resp.Success() {
		return fmt.Errorf("feishu delete API error: code=%d, msg=%s detail: %s", resp.Code, resp.Msg, resp.ErrorResp())
	}

	log.WithField("message_id", messageID).Debug("Feishu message deleted")
	return nil
}

// addReaction 对指定消息添加表情回复
func (f *FeishuChannel) addReaction(messageID, emojiType string) error {
	req := larkim.NewCreateMessageReactionReqBuilder().
		MessageId(messageID).
		Body(larkim.NewCreateMessageReactionReqBodyBuilder().
			ReactionType(larkim.NewEmojiBuilder().EmojiType(emojiType).Build()).
			Build()).
		Build()

	resp, err := f.client.Im.MessageReaction.Create(context.Background(), req)
	if err != nil {
		return fmt.Errorf("add reaction: %w", err)
	}
	if !resp.Success() {
		return fmt.Errorf("add reaction API error: code=%d, msg=%s", resp.Code, resp.Msg)
	}

	log.WithFields(log.Fields{
		"message_id": messageID,
		"emoji":      emojiType,
	}).Debug("Feishu reaction added")
	return nil
}

// imageExtensions 图片文件扩展名集合
var imageExtensions = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".webp": true,
	".gif": true, ".bmp": true, ".ico": true, ".tiff": true, ".heic": true,
}

// mdLinkRe 匹配 markdown 链接语法 [name](path)，但不匹配图片 ![alt](path)
var mdLinkRe = regexp.MustCompile(`(?:^|[^!])\[([^\]]+)\]\(([^)]+)\)`)

const (
	// maxFeishuLocalFileSize caps outbound local file uploads (Feishu im/v1/files limit is 30MB).
	maxFeishuLocalFileSize = 30 << 20
	// maxFeishuLocalImageSize caps outbound local image uploads (Feishu im/v1/images limit is 10MB).
	maxFeishuLocalImageSize = 10 << 20
)

// isPathWithin reports whether target is equal to or strictly inside root.
func isPathWithin(target, root string) bool {
	if root == "" {
		return false
	}
	cleanTarget := filepath.Clean(target)
	cleanRoot := filepath.Clean(root)
	if cleanTarget == cleanRoot {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(cleanRoot, sep) {
		cleanRoot += sep
	}
	return strings.HasPrefix(cleanTarget, cleanRoot)
}

func resolveDirReal(dir string) string {
	if dir == "" {
		return ""
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real)
	}
	return filepath.Clean(abs)
}

// isSensitiveHostPath checks whether a symlink-resolved path points to
// sensitive host credentials, system pseudo-filesystems, or xbot's own
// config/database files.
func isSensitiveHostPath(resolved string) bool {
	clean := filepath.Clean(resolved)
	slash := filepath.ToSlash(clean)

	// Block system pseudo-filesystems and sensitive system files.
	for _, blocked := range []string{
		"/proc",
		"/sys",
		"/dev",
		"/etc/shadow",
		"/etc/gshadow",
		"/etc/passwd",
		"/etc/sudoers",
		"/etc/sudoers.d",
		"/etc/master.passwd",
		"/etc/ssh",
		"/root/.ssh",
	} {
		if slash == blocked || strings.HasPrefix(slash, blocked+"/") {
			return true
		}
	}

	// Block common credential directories anywhere in the path.
	for _, seg := range []string{"/.ssh/", "/.gnupg/", "/.aws/", "/.kube/"} {
		if strings.Contains(slash+"/", seg) {
			return true
		}
	}

	if home, err := os.UserHomeDir(); err == nil && home != "" {
		realHome := resolveDirReal(home)
		for _, rel := range []string{".netrc", ".git-credentials", ".npmrc", ".pypirc"} {
			if clean == filepath.Join(realHome, rel) {
				return true
			}
		}
	}

	// Block xbot's own config, DB, sessions, and backups under XBOT_HOME (~/.xbot),
	// allowing only explicit upload/workspace/tmp subdirectories.
	if xbotHome := resolveDirReal(config.XbotHome()); xbotHome != "" && isPathWithin(clean, xbotHome) {
		allowedSubdirs := []string{
			resolveDirReal(web.LocalUploadRoot(xbotHome)),
			resolveDirReal(filepath.Join(xbotHome, "workspace")),
			resolveDirReal(filepath.Join(xbotHome, "tmp")),
		}
		allowed := false
		for _, sub := range allowedSubdirs {
			if sub != "" && isPathWithin(clean, sub) {
				allowed = true
				break
			}
		}
		if !allowed {
			return true
		}
	}
	return false
}

// allowedLocalUploadRoots returns the canonical directories from which Feishu
// outbound markdown links/images may upload local files.
func allowedLocalUploadRoots(chatID string) []string {
	var roots []string
	seen := make(map[string]struct{})
	addRoot := func(dir string) {
		r := resolveDirReal(dir)
		if r == "" {
			return
		}
		if _, ok := seen[r]; ok {
			return
		}
		seen[r] = struct{}{}
		roots = append(roots, r)
	}

	addRoot(os.TempDir())
	addRoot("/tmp")

	if xbotHome := config.XbotHome(); xbotHome != "" {
		addRoot(web.LocalUploadRoot(xbotHome))
		addRoot(filepath.Join(xbotHome, "workspace"))
		addRoot(filepath.Join(xbotHome, "tmp"))
	}

	homeDir, _ := os.UserHomeDir()
	realHome := resolveDirReal(homeDir)
	realXbotHome := resolveDirReal(config.XbotHome())

	isSafeWorkspaceRoot := func(dir string) bool {
		r := resolveDirReal(dir)
		if r == "" || r == string(filepath.Separator) || r == realHome || (realXbotHome != "" && r == realXbotHome) {
			return false
		}
		return true
	}

	if sb := tools.GetSandbox(); sb != nil {
		if chatID != "" {
			if ws := sb.Workspace(chatID); isSafeWorkspaceRoot(ws) {
				addRoot(ws)
			}
		}
		if ws := sb.Workspace(""); isSafeWorkspaceRoot(ws) {
			addRoot(ws)
		}
	}

	if wd, err := os.Getwd(); err == nil && isSafeWorkspaceRoot(wd) {
		addRoot(wd)
	}

	return roots
}

// validateLocalUploadPath verifies rawPath is a regular, size-bounded,
// non-sensitive file inside an allowed workspace/upload/temp directory after
// symlink resolution.
func validateLocalUploadPath(rawPath, chatID string, maxSize int64) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", fmt.Errorf("empty path")
	}
	absPath, err := filepath.Abs(trimmed)
	if err != nil {
		return "", fmt.Errorf("abs path: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return "", fmt.Errorf("eval symlinks: %w", err)
	}
	resolved = filepath.Clean(resolved)

	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("stat: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file")
	}
	if maxSize > 0 && info.Size() > maxSize {
		return "", fmt.Errorf("file size %d exceeds limit %d", info.Size(), maxSize)
	}
	if isSensitiveHostPath(resolved) {
		return "", fmt.Errorf("blocked sensitive host path")
	}

	for _, root := range allowedLocalUploadRoots(chatID) {
		if isPathWithin(resolved, root) {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("path outside allowed upload directories")
}

// extractAndSendLocalFiles 从 markdown 中提取本地文件链接（非图片），上传并发送文件消息，从内容中移除该链接
func (f *FeishuChannel) extractAndSendLocalFiles(chatID, content string) string {
	return mdLinkRe.ReplaceAllStringFunc(content, func(match string) string {
		subs := mdLinkRe.FindStringSubmatch(match)
		if len(subs) < 3 {
			return match
		}
		linkPath := subs[2]

		// 保留前缀字符（mdLinkRe 可能捕获了 [ 前的非 ! 字符）
		prefix := ""
		if len(match) > 0 && match[0] != '[' {
			prefix = string(match[0])
		}

		// 跳过 URL
		if strings.HasPrefix(linkPath, "http://") || strings.HasPrefix(linkPath, "https://") {
			return match
		}

		// 跳过图片扩展名（图片由 replaceLocalImages 处理）
		ext := strings.ToLower(filepath.Ext(linkPath))
		if imageExtensions[ext] {
			return match
		}

		// 安全校验：解析 symlink，限制合法目录、拦截敏感路径并限制体积
		safePath, err := validateLocalUploadPath(linkPath, chatID, maxFeishuLocalFileSize)
		if err != nil {
			log.WithError(err).WithField("path", linkPath).Warn("Blocked or skipped local file upload")
			return match
		}

		// 上传并发送文件
		if err := f.sendFile(chatID, safePath); err != nil {
			log.WithError(err).WithField("path", safePath).Warn("Failed to send local file")
			return match
		}

		log.WithField("path", safePath).Debug("Sent local file from markdown link")

		// 替换链接为纯文本提示
		return prefix + "📎 " + subs[1]
	})
}

// sendFile 上传并发送文件消息
func (f *FeishuChannel) sendFile(chatID, filePath string) error {
	fileKey, err := f.uploadFile(filePath)
	if err != nil {
		return fmt.Errorf("upload file: %w", err)
	}

	receiveIDType := "chat_id"
	if !strings.HasPrefix(chatID, "oc_") {
		receiveIDType = "open_id"
	}

	fileName := filepath.Base(filePath)
	content, _ := json.Marshal(map[string]string{"file_key": fileKey, "file_name": fileName})
	req := larkim.NewCreateMessageReqBuilder().
		ReceiveIdType(receiveIDType).
		Body(larkim.NewCreateMessageReqBodyBuilder().
			ReceiveId(chatID).
			MsgType("file").
			Content(string(content)).
			Build()).
		Build()

	resp, err := f.client.Im.Message.Create(context.Background(), req)
	if err != nil {
		return fmt.Errorf("send file message: %w", err)
	}
	if !resp.Success() {
		return fmt.Errorf("feishu API error: code=%d, msg=%s", resp.Code, resp.Msg)
	}

	log.WithFields(log.Fields{
		"chat_id":  chatID,
		"file_key": fileKey,
	}).Debug("Feishu file sent")
	return nil
}

// uploadImage 上传图片到飞书，返回 image_key
func (f *FeishuChannel) uploadImage(filePath string) (string, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("open file %s: %w", filePath, err)
	}
	defer func() { _ = file.Close() }()

	imageType := "message"
	req := larkim.NewCreateImageReqBuilder().
		Body(&larkim.CreateImageReqBody{
			ImageType: &imageType,
			Image:     file,
		}).
		Build()

	resp, err := f.client.Im.Image.Create(context.Background(), req)
	if err != nil {
		return "", fmt.Errorf("upload image API: %w", err)
	}
	if !resp.Success() {
		return "", fmt.Errorf("upload image error: code=%d, msg=%s", resp.Code, resp.Msg)
	}
	return *resp.Data.ImageKey, nil
}

// uploadFile 上传文件到飞书，返回 file_key
func (f *FeishuChannel) uploadFile(filePath string) (string, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("open file %s: %w", filePath, err)
	}
	defer func() { _ = file.Close() }()

	fileName := filepath.Base(filePath)
	fileType := f.detectFileType(filePath)

	req := larkim.NewCreateFileReqBuilder().
		Body(&larkim.CreateFileReqBody{
			FileType: &fileType,
			FileName: &fileName,
			File:     file,
		}).
		Build()

	resp, err := f.client.Im.File.Create(context.Background(), req)
	if err != nil {
		return "", fmt.Errorf("upload file API: %w", err)
	}
	if !resp.Success() {
		return "", fmt.Errorf("upload file error: code=%d, msg=%s", resp.Code, resp.Msg)
	}
	return *resp.Data.FileKey, nil
}

// detectFileType 根据扩展名检测飞书文件类型
func (f *FeishuChannel) detectFileType(filePath string) string {
	ext := strings.ToLower(filepath.Ext(filePath))
	switch ext {
	case ".mp4":
		return "mp4"
	case ".pdf":
		return "pdf"
	case ".doc", ".docx":
		return "doc"
	case ".xls", ".xlsx":
		return "xls"
	case ".ppt", ".pptx":
		return "ppt"
	case ".opus":
		return "opus"
	default:
		return "stream"
	}
}

// onMessage 处理收到的消息
func (f *FeishuChannel) onMessage(ctx context.Context, event *larkim.P2MessageReceiveV1) error {
	// 在渠道收到消息的第一时间生成 requestID
	requestID := log.NewRequestID()
	l := log.WithField("request_id", requestID)

	f.mu.Lock()
	if !f.running.Load() {
		f.mu.Unlock()
		return nil
	}
	f.mu.Unlock()

	msg := event.Event.Message
	sender := event.Event.Sender

	// B-04: nil guard — 飞书 SDK 可能传入 MessageId == nil
	if msg.MessageId == nil || *msg.MessageId == "" {
		l.Warn("Feishu: received message with nil or empty MessageId, skipping")
		return nil
	}

	// 调试日志：确认收到消息事件（记录所有消息，包括未@的）
	l.WithFields(log.Fields{
		"message_id": *msg.MessageId,
		"sender_type": func() string {
			if sender.SenderType != nil {
				return *sender.SenderType
			}
			return ""
		}(),
		"sender_id": func() string {
			if sender.SenderId != nil && sender.SenderId.OpenId != nil {
				return *sender.SenderId.OpenId
			}
			return ""
		}(),
		"chat_id": func() string {
			if msg.ChatId != nil {
				return *msg.ChatId
			}
			return ""
		}(),
		"chat_type": func() string {
			if msg.ChatType != nil {
				return *msg.ChatType
			}
			return ""
		}(),
		"msg_type": func() string {
			if msg.MessageType != nil {
				return *msg.MessageType
			}
			return ""
		}(),
	}).Info("Feishu: message event received")

	// 消息去重。
	//
	// ⚠️ Deliberate AT-MOST-ONCE semantics: isDuplicate MARKS the message as
	// processed BEFORE the handler runs. If the handler later fails (e.g. the
	// Inbound channel blocks, the agent rejects it, or this callback panics
	// mid-way), the message is NOT redelivered — it is lost. This trade-off is
	// intentional: Feishu at-least-once webhook delivery (network retries /
	// WebSocket reconnects) makes duplicate messages far more common than
	// handler failures, and reprocessing a duplicate user message would
	// trigger duplicate agent turns (duplicate billing, duplicate tool side
	// effects) — the worse failure mode. Do NOT "fix" this into a
	// mark-after-success (at-least-once) scheme without also adding
	// idempotency to every downstream consumer.
	messageID := *msg.MessageId
	if f.isDuplicate(messageID) {
		l.WithField("message_id", messageID).Debug("Feishu: duplicate message, skipping")
		return nil
	}

	// 权限检查（提前计算 senderID，供后续多处使用）
	senderID := ""
	if sender.SenderId != nil && sender.SenderId.OpenId != nil {
		senderID = *sender.SenderId.OpenId
	}

	// 跳过机器人「自己」发出的消息（避免自回复循环）。
	// 注意：只跳过自己，不跳过其他机器人——群里其他机器人 @本机器人 的消息
	// 需要正常处理（交由后续 shouldHandleGroupMessage 的 @mention 检测）。
	if sender.SenderType != nil && *sender.SenderType == "bot" {
		f.mu.Lock()
		selfOpenID := f.botOpenID
		f.mu.Unlock()
		if selfOpenID != "" && senderID == selfOpenID {
			l.WithField("message_id", messageID).Debug("Feishu: own bot message, skipping")
			return nil
		}
		// 其他机器人的消息：放行，群聊会走 @mention 检测
		l.WithFields(log.Fields{
			"message_id": messageID,
			"sender_id":  senderID,
		}).Info("Feishu: message from another bot, proceeding to mention check")
	}
	if !f.isAllowed(senderID) {
		l.WithField("sender", senderID).Warn("Feishu: access denied")
		return nil
	}

	chatID := ""
	if msg.ChatId != nil {
		chatID = *msg.ChatId
	}
	chatType := ""
	if msg.ChatType != nil {
		chatType = *msg.ChatType
	}
	msgType := ""
	if msg.MessageType != nil {
		msgType = *msg.MessageType
	}

	// 群聊前置拦截：
	// 1) 未 @ 机器人 且非 @所有人 -> 直接拦截
	// 2) 仅 @所有人 -> 放行给 Agent 决定是否回复（并标记 optional）
	mentionScope := "direct"
	if chatType == "group" {
		shouldHandle, atAllOnly, reason := f.shouldHandleGroupMessage(msg)
		if !shouldHandle {
			l.WithFields(log.Fields{
				"message_id": messageID,
				"chat_id":    chatID,
				"reason":     reason,
			}).Debug("Feishu: group message intercepted before agent")
			return nil
		}
		if atAllOnly {
			mentionScope = "at_all_optional"
		}
	}

	// 解析消息内容
	content := f.parseContent(eventMessageAdapter{msg})
	if content == "" {
		return nil
	}
	l.WithField("content_preview", truncateForLog(content, 100)).Debug("Feishu: parsed message content")

	// @mention 闭环（接收方向，见 feishu_mention.go）：@bot 剥离（原行为）、
	// @所有人 语义保留、@用户 → "@名字"（LLM 可见谁被提及）+ Name→OpenID
	// 记忆（回复可 @ 回）。
	if msg.Mentions != nil {
		f.mu.Lock()
		selfOpenID := f.botOpenID
		f.mu.Unlock()
		content = f.replaceMentionPlaceholders(msg, content, chatID, selfOpenID)
		content = strings.TrimSpace(content)
		if content == "" {
			return nil
		}
	}

	if mentionScope == "at_all_optional" {
		content = "[群聊 @所有人 消息：按相关性决定是否需要回复；不相关可不回复]\n" + content
	}

	// @mention 闭环（上下文注入）：群聊注入成员名单 —— LLM 据此自然输出
	// @名字 提及成员（回复时 convertAtMentions 转为飞书 at 标签，被 @ 的
	// 用户收到提及通知）。TTL 缓存拉群成员 API，首条群消息 +~200ms。
	if chatType == "group" {
		if memberCtx := f.groupMemberContext(chatID); memberCtx != "" {
			content = memberCtx + "\n" + content
		}
	}

	// 确定回复目标
	replyTo := chatID
	if chatType != "group" {
		replyTo = senderID
	}

	// Admin command: !webadd <username> — create web user
	if handled := f.handleAdminCommand(content, replyTo, senderID, messageID); handled {
		return nil
	}

	// /models — open model management card (model switch + max_context +
	// max_output + tier settings). Separated from settings card to stay
	// under Feishu's ~50 element limit.
	if msgType == "text" && strings.TrimSpace(content) == "/models" {
		card, err := f.BuildModelsCard(ctx, senderID)
		if err != nil {
			l.WithError(err).Warn("Failed to build models card")
			f.sendTextReply(replyTo, messageID, "打开模型卡片失败: "+err.Error())
			return nil
		}
		cardJSON, err := json.Marshal(card)
		if err != nil {
			l.WithError(err).Warn("Failed to marshal models card")
			f.sendTextReply(replyTo, messageID, "卡片序列化失败")
			return nil
		}
		if _, err := f.sendReplyMessage(replyTo, messageID, cardJSON); err != nil {
			l.WithError(err).Warn("Failed to send models card")
		}
		return nil
	}

	// /llms — open subscription management card (list, add, edit, delete,
	// enable/disable). Separated from /models to keep each card focused.
	if msgType == "text" && strings.TrimSpace(content) == "/llms" {
		card, err := f.BuildLLMsCard(ctx, senderID)
		if err != nil {
			l.WithError(err).Warn("Failed to build LLMs card")
			f.sendTextReply(replyTo, messageID, "打开订阅卡片失败: "+err.Error())
			return nil
		}
		cardJSON, err := json.Marshal(card)
		if err != nil {
			l.WithError(err).Warn("Failed to marshal LLMs card")
			f.sendTextReply(replyTo, messageID, "卡片序列化失败")
			return nil
		}
		if _, err := f.sendReplyMessage(replyTo, messageID, cardJSON); err != nil {
			l.WithError(err).Warn("Failed to send LLMs card")
		}
		return nil
	}

	// 检查是否有活跃的卡片会话，用户发送文本消息时跳过卡片
	if msgType == "text" && f.cardBuilder != nil {
		if activeCardID, ok := f.cardBuilder.GetActiveCardID(replyTo); ok {
			// 查找卡片消息 ID 并 patch 为"已跳过"状态
			f.cardMsgIDs.Range(func(key, value any) bool {
				if value.(string) == activeCardID {
					messageID := key.(string)
					skippedCard := f.buildCard("⚠️ 用户选择直接回复，卡片已关闭")
					if cardJSON, err := json.Marshal(skippedCard); err == nil {
						if err := f.patchMessage(messageID, cardJSON); err != nil {
							l.WithError(err).WithField("message_id", messageID).Warn("Feishu: failed to patch skipped card")
						}
					}
					return false // stop iteration
				}
				return true
			})
			// 清除活跃卡片映射
			f.cardBuilder.ClearActiveCard(replyTo)
			l.WithFields(log.Fields{
				"chat_id": replyTo,
				"card_id": activeCardID,
			}).Info("Card skipped due to text message")
		}
	}

	// 解析发送者姓名
	senderName := f.getUserName(senderID)

	var refMsg = ""
	refMsgEv := f.getHistoryMsgById(event.Event)
	if refMsgEv != nil {
		l.WithFields(log.Fields{
			"message_id":     messageID,
			"ref_message_id": *refMsgEv.MessageId,
		}).Info("Found reference message for incoming message")
		refMsg = f.parseContent(messageAdapter{refMsgEv})
		refSenderID := ""
		if refMsgEv.Sender != nil && refMsgEv.Sender.Id != nil {
			refSenderID = *refMsgEv.Sender.Id
		}
		refSenderName := f.getUserName(refSenderID)
		refMsg = fmt.Sprintf("> 引用自 %s (%s) 的消息：%s", refSenderName, refSenderID, refMsg)
	} else if msg.RootId != nil {
		refMsg = "[存在引用的消息但是无法找到内容，可能是因为消息过旧不在缓存中]"
	}

	// 构建消息内容：refMsg 非空时添加引用前缀
	var finalContent string
	if refMsg != "" {
		finalContent = fmt.Sprintf("%s\n%s", refMsg, content)
	} else {
		finalContent = content
	}

	// 发布到消息总线
	msgTime := time.Now()
	if msg.CreateTime != nil {
		if ms, err := strconv.ParseInt(*msg.CreateTime, 10, 64); err == nil {
			msgTime = time.UnixMilli(ms)
		} else {
			l.WithError(err).WithField("create_time", *msg.CreateTime).Warn("Feishu: failed to parse message CreateTime, using current time")
		}
	}
	metadata := map[string]string{
		"message_id": messageID,
		"chat_type":  chatType,
		"msg_type":   msgType,
	}
	// Remember the inbound message so the CardKit progress card can be posted as
	// a REPLY to it (reply only needs the parent id — no receive_id_type guess).
	//
	// ⚠️ Record under BOTH keys (regression fix 2026-09-13): the progress path
	// looks the reply target up by **chatID** (`ensureStreamCard` →
	// `lastInboundMessageID(chatID)`), while older call sites use `replyTo`.
	// Recording only `replyTo` left the lookup empty for group chats → the card
	// fell back to the (provably invalid) `im.message.create` path and Feishu
	// rejected the synthetic chat id with code 99992351.
	f.inboundMsgIDsMu.Lock()
	if f.inboundMsgIDs == nil {
		f.inboundMsgIDs = map[string]string{}
	}
	f.inboundMsgIDs[chatID] = messageID
	if replyTo != "" && replyTo != chatID {
		f.inboundMsgIDs[replyTo] = messageID
	}
	f.inboundMsgIDsMu.Unlock()
	// 记下真实 chat_id —— 原生 CoT 的 receive_id 必须用它（合成键必被拒）。
	if msg.ChatId != nil && *msg.ChatId != "" {
		f.realChatIDsMu.Lock()
		if f.realChatIDs == nil {
			f.realChatIDs = map[string]string{}
		}
		f.realChatIDs[chatID] = *msg.ChatId
		if replyTo != "" && replyTo != chatID {
			f.realChatIDs[replyTo] = *msg.ChatId
		}
		f.realChatIDsMu.Unlock()
	}
	// New inbound message = new turn: the reply target is now known, so give the
	// progress card a fresh attempt for this chat (and re-arm the one-shot
	// fallback ack).
	f.clearStreamCardsBroken(chatID)
	f.clearStreamCardAcked(chatID)
	if mentionScope == "at_all_optional" {
		metadata[bus.MetadataReplyPolicy] = bus.ReplyPolicyOptional
	}

	// AskUser text reply fallback: if there's a pending AskUser for this chat+user,
	// treat the text message as the answer instead of a new conversation turn.
	askKey, pending := f.findPendingAskUser(chatID, senderID, chatType)
	if pending != nil && f.tryResolveAskUserByText(askKey, finalContent, senderID, senderName, chatID, chatType, msgTime, requestID, metadata) {
		return nil
	}

	// Intercept /link <code> for cross-channel account linking.
	// The message is consumed here — it never reaches the agent.
	if f.linkAccountFn != nil && strings.HasPrefix(strings.TrimSpace(finalContent), "/link ") {
		code := strings.TrimSpace(strings.TrimPrefix(finalContent, "/link "))
		if code != "" {
			result, err := f.linkAccountFn(code, "feishu", senderID)
			if err != nil {
				f.sendTextReply(replyTo, messageID, "❌ 关联失败: "+err.Error())
			} else {
				f.sendTextReply(replyTo, messageID, "✅ "+result)
			}
			return nil
		}
	}

	f.sendInbound(ctx, bus.InboundMessage{
		Channel:    "feishu",
		SenderID:   senderID,
		SenderName: senderName,
		ChatID:     replyTo,
		ChatType:   chatType,
		Content:    finalContent,
		Time:       msgTime,
		Metadata:   metadata,
		RequestID:  requestID,
	})

	return nil
}

type feishuBotInfoResp struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Bot  struct {
		OpenID string `json:"open_id"`
		Name   string `json:"app_name"` // 机器人名称
	} `json:"bot"`
}

// refreshBotOpenID calls Bot API (/open-apis/bot/v3/info) to get bot open_id.
func (f *FeishuChannel) refreshBotOpenID(ctx context.Context) error {
	if f.client == nil {
		return fmt.Errorf("feishu client not initialized")
	}

	rawResp, err := f.client.Get(ctx, "/open-apis/bot/v3/info", nil, larkcore.AccessTokenTypeTenant)
	if err != nil {
		return fmt.Errorf("request bot info: %w", err)
	}

	var resp feishuBotInfoResp
	if err := json.Unmarshal(rawResp.RawBody, &resp); err != nil {
		return fmt.Errorf("unmarshal bot info response: %w", err)
	}
	if resp.Code != 0 {
		return fmt.Errorf("bot info API error: code=%d, msg=%s", resp.Code, resp.Msg)
	}
	if strings.TrimSpace(resp.Bot.OpenID) == "" {
		return fmt.Errorf("bot info API returned empty bot.open_id")
	}

	f.mu.Lock()
	f.botOpenID = strings.TrimSpace(resp.Bot.OpenID)
	f.mu.Unlock()
	f.botName.Store(strings.TrimSpace(resp.Bot.Name))

	log.WithFields(log.Fields{
		"bot_open_id": resp.Bot.OpenID,
		"bot_name":    resp.Bot.Name,
	}).Info("Feishu: bot info initialized from bot/v3/info")
	return nil
}

// shouldHandleGroupMessage determines whether a group message should be forwarded to Agent.
// Rules:
// - direct @bot: always forward
// - only @all (without direct @bot): forward as optional
// - otherwise: intercept
func (f *FeishuChannel) shouldHandleGroupMessage(msg *larkim.EventMessage) (shouldHandle bool, atAllOnly bool, reason string) {
	if msg == nil || len(msg.Mentions) == 0 {
		return false, false, "no_mentions"
	}

	f.mu.Lock()
	botOpenID := f.botOpenID
	f.mu.Unlock()

	hasAtAll := false
	hasDirectBot := false

	for _, mention := range msg.Mentions {
		if mention == nil {
			continue
		}
		if isAtAllMention(mention) {
			hasAtAll = true
			continue
		}
		if botOpenID != "" && isBotMention(mention, botOpenID) {
			hasDirectBot = true
		}
	}

	if hasDirectBot {
		return true, false, "direct_bot_mention"
	}
	if hasAtAll {
		return true, true, "at_all_optional"
	}

	if botOpenID == "" {
		return false, false, "bot_open_id_unknown"
	}
	return false, false, "mentioned_others"
}

func isBotMention(mention *larkim.MentionEvent, botOpenID string) bool {
	if mention == nil || mention.Id == nil || botOpenID == "" {
		return false
	}
	if mention.Id.OpenId != nil && *mention.Id.OpenId == botOpenID {
		return true
	}
	if mention.Id.UserId != nil && *mention.Id.UserId == botOpenID {
		return true
	}
	if mention.Id.UnionId != nil && *mention.Id.UnionId == botOpenID {
		return true
	}
	return false
}

func isAtAllMention(mention *larkim.MentionEvent) bool {
	if mention == nil {
		return false
	}
	if mention.Key != nil {
		key := strings.TrimSpace(strings.ToLower(*mention.Key))
		if key == "@all" || key == "@_all" {
			return true
		}
	}
	if mention.Name != nil {
		name := strings.TrimSpace(strings.ToLower(*mention.Name))
		switch name {
		case "all", "everyone", "所有人", "全体成员":
			return true
		}
	}
	if mention.Id != nil {
		if mention.Id.OpenId != nil && strings.EqualFold(strings.TrimSpace(*mention.Id.OpenId), "all") {
			return true
		}
		if mention.Id.UserId != nil && strings.EqualFold(strings.TrimSpace(*mention.Id.UserId), "all") {
			return true
		}
		if mention.Id.UnionId != nil && strings.EqualFold(strings.TrimSpace(*mention.Id.UnionId), "all") {
			return true
		}
	}
	return false
}

// onCardAction 处理卡片交互事件（按钮点击、表单提交）
func (f *FeishuChannel) onCardAction(ctx context.Context, event *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
	// 在渠道收到卡片交互的第一时间生成 requestID
	requestID := log.NewRequestID()

	// S-01: 权限检查 — 防止 AllowFrom 白名单外的用户通过卡片回调绕过权限向消息总线发送消息
	// 对比 onMessage 函数有 isAllowed(senderID) 检查，此处需同步添加
	{
		var senderID string
		if event.Event != nil && event.Event.Operator != nil {
			senderID = event.Event.Operator.OpenID
		}
		if !f.isAllowed(senderID) {
			log.WithField("sender_id", senderID).Warn("Card action denied: sender not in AllowFrom whitelist")
			return &callback.CardActionTriggerResponse{}, nil
		}
	}

	if event.Event == nil || event.Event.Action == nil {
		log.Warn("Card action event is missing data")
		return &callback.CardActionTriggerResponse{}, nil
	}

	action := event.Event.Action

	// 解析用户操作数据
	// 飞书回调中 action.Value 和 action.FormValue 可能同时存在（form_submit 场景）：
	// - action.Value: 按钮的 value 字段（包含 card_id 等元数据）
	// - action.FormValue: 表单中所有字段的值（用户填写的数据）
	// 需要合并两者：以 Value 为基础，再覆盖 FormValue 的字段
	var actionData map[string]any
	if action.Value != nil {
		actionData = make(map[string]any, len(action.Value)+len(action.FormValue))
		for k, v := range action.Value {
			actionData[k] = v
		}
		if action.FormValue != nil {
			for k, v := range action.FormValue {
				actionData[k] = v
			}
		}
	} else if action.FormValue != nil {
		actionData = action.FormValue
	}

	// 获取聊天信息
	chatID := ""
	if event.Event.Context != nil {
		chatID = event.Event.Context.OpenChatID
	}

	// 获取用户 ID（必须用 OpenID，与消息事件中的 sender.SenderId.OpenId 一致）
	senderID := ""
	if event.Event.Operator != nil {
		senderID = event.Event.Operator.OpenID
	}

	// 获取 message_id（settings 卡片拦截和 CardBuilder 路由都需要）
	messageID := ""
	if event.Event.Context != nil {
		messageID = event.Event.Context.OpenMessageID
	}

	// Intercept the native CoT (思考过程) "停止生成" button FIRST — its
	// action.tag is "cot_stop" (not button/form_submit), so it must be routed
	// before the generic card paths which would drop it as an unknown tag.
	if resp, ok := f.handleCoTStopAction(action, chatID, senderID); ok {
		return resp, nil
	}

	// Intercept permission approval actions before other card routing.
	if resp, ok := f.handleApprovalCardAction(actionData, action, senderID); ok {
		return resp, nil
	}

	// Intercept AskUser card actions.
	if resp, ok := f.handleAskUserCardAction(actionData, action, chatID, senderID, messageID); ok {
		return resp, nil
	}

	// 拦截 settings 卡片交互（按钮点击、下拉选择、表单提交，在 CardBuilder 路由之前）
	if parsed := parseActionDataFromMap(actionData); parsed != nil {
		if actionName := parsed["action"]; strings.HasPrefix(actionName, settingsCardActionPrefix) {
			if action.Option != "" {
				if actionData == nil {
					actionData = make(map[string]any)
				}
				actionData["selected_option"] = action.Option
			}
			for k, v := range action.FormValue {
				actionData[k] = v
			}
			return f.handleSettingsCardAction(ctx, actionData, chatID, senderID, messageID)
		}
	}

	// 查找 card_id：优先从 actionData（按钮 value），否则通过 message_id 反查
	cardID := ""
	if id, ok := actionData["card_id"].(string); ok {
		cardID = id
		delete(actionData, "card_id") // 清理元数据，避免泄露到 agent
	} else if messageID != "" {
		if id, ok := f.cardMsgIDs.Load(messageID); ok {
			cardID = id.(string)
		}
	}
	if cardID == "" {
		// 没有 card_id：说明卡片是由外部工具发送的原始卡片，
		// 没有 CardBuilder 的 card_id 注入。将回调数据作为通用卡片交互转发给 agent，
		// 而不是直接丢弃。
		return f.handleGenericCardAction(actionData, action, chatID, senderID, messageID, requestID)
	}

	return f.handleCardBuilderAction(cardID, actionData, action, chatID, senderID, messageID, requestID)
}

// handleSettingsCardAction handles settings card interactions (buttons & selects).
// Returns the updated card directly in the callback response for instant UI refresh.
func (f *FeishuChannel) handleSettingsCardAction(ctx context.Context, actionData map[string]any, chatID, senderID, messageID string) (*callback.CardActionTriggerResponse, error) {

	log.WithFields(log.Fields{
		"chat_id":   chatID,
		"sender_id": senderID,
	}).Info("Settings card action received")

	updatedCard, err := f.HandleSettingsAction(ctx, actionData, senderID, chatID, messageID)
	if err != nil {
		log.WithError(err).WithFields(log.Fields{
			"chat_id":   chatID,
			"sender_id": senderID,
		}).Warn("Settings card action failed")
		return &callback.CardActionTriggerResponse{
			Toast: &callback.Toast{
				Type:    "error",
				Content: "操作失败: " + err.Error(),
			},
		}, nil
	}

	cardJSON, _ := json.Marshal(updatedCard)
	log.WithFields(log.Fields{
		"chat_id":   chatID,
		"card_size": len(cardJSON),
		"card_json": string(cardJSON),
	}).Info("Settings card action completed")

	return &callback.CardActionTriggerResponse{
		Card: &callback.Card{
			Type: "raw",
			Data: updatedCard,
		},
	}, nil
}

// buildKeepCardResponse returns a callback response that keeps the card unchanged.
// Without a Card field, Feishu restores the card to its original template state.
func (f *FeishuChannel) buildKeepCardResponse(cardID string) *callback.CardActionTriggerResponse {
	resp := &callback.CardActionTriggerResponse{}
	if f.cardBuilder != nil && cardID != "" {
		if cardJSON, ok := f.cardBuilder.GetCardJSON(cardID); ok {
			var cardData map[string]any
			if json.Unmarshal(cardJSON, &cardData) == nil {
				resp.Card = &callback.Card{
					Type: "raw",
					Data: cardData,
				}
			}
		}
	}
	return resp
}

// FeishuApprovalHandler implements tools.ApprovalHandler for the Feishu channel.
type FeishuApprovalHandler struct {
	channel *FeishuChannel
}

// NewFeishuApprovalHandler creates a new FeishuApprovalHandler.
func NewFeishuApprovalHandler(channel *FeishuChannel) *FeishuApprovalHandler {
	return &FeishuApprovalHandler{channel: channel}
}

// RequestApproval sends an approval card and waits for the user's response.
func (h *FeishuApprovalHandler) RequestApproval(ctx context.Context, req tools.ApprovalRequest) (tools.ApprovalResult, error) {
	if h == nil || h.channel == nil {
		return tools.ApprovalResult{Approved: false}, fmt.Errorf("feishu approval handler is not initialized")
	}
	return h.channel.requestApproval(ctx, req)
}

func (f *FeishuChannel) requestApproval(ctx context.Context, req tools.ApprovalRequest) (tools.ApprovalResult, error) {
	chatID, senderID := ctxkeys.ApprovalTargetFromContext(ctx)
	if chatID == "" || senderID == "" {
		log.WithFields(log.Fields{"chat_id": chatID, "sender_id": senderID, "tool": req.ToolName, "run_as": req.RunAs}).Warn("Feishu approval missing target context")
		return tools.ApprovalResult{Approved: false}, fmt.Errorf("feishu approval requires chat and sender in context")
	}

	pending := &feishuPendingApproval{
		Request:          req,
		ChatID:           chatID,
		SenderID:         senderID,
		ResultCh:         make(chan tools.ApprovalResult, 1),
		CreatedAt:        time.Now(),
		ApproveAction:    fmt.Sprintf("perm_approve_%d", time.Now().UnixNano()),
		DenyAction:       fmt.Sprintf("perm_deny_%d", time.Now().UnixNano()),
		DenySubmitAction: fmt.Sprintf("perm_deny_submit_%d", time.Now().UnixNano()),
	}

	card := f.buildApprovalCard(pending)
	cardJSON, err := json.Marshal(card)
	if err != nil {
		log.WithError(err).WithFields(log.Fields{"chat_id": chatID, "sender_id": senderID, "tool": req.ToolName, "run_as": req.RunAs}).Error("Feishu approval card marshal failed")
		return tools.ApprovalResult{Approved: false}, fmt.Errorf("marshal approval card: %w", err)
	}

	log.WithFields(log.Fields{"chat_id": chatID, "sender_id": senderID, "tool": req.ToolName, "run_as": req.RunAs}).Info("Sending Feishu approval card")
	messageID, err := f.sendNormalMessage(chatID, cardJSON)
	if err != nil {
		log.WithError(err).WithFields(log.Fields{"chat_id": chatID, "sender_id": senderID, "tool": req.ToolName, "run_as": req.RunAs, "card": string(cardJSON)}).Error("Feishu approval card send failed")
		return tools.ApprovalResult{Approved: false}, fmt.Errorf("send approval card: %w", err)
	}
	pending.MessageID = messageID
	log.WithFields(log.Fields{"message_id": messageID, "chat_id": chatID, "sender_id": senderID, "tool": req.ToolName, "run_as": req.RunAs}).Info("Feishu approval card sent")

	f.approvalsMu.Lock()
	f.approvals[pending.ApproveAction] = pending
	f.approvals[pending.DenyAction] = pending
	f.approvals[pending.DenySubmitAction] = pending
	f.approvalsMu.Unlock()

	select {
	case result := <-pending.ResultCh:
		log.WithFields(log.Fields{"message_id": pending.MessageID, "tool": req.ToolName, "run_as": req.RunAs, "approved": result.Approved}).Info("Feishu approval resolved")
		return result, nil
	case <-ctx.Done():
		result := tools.ApprovalResult{Approved: false, DenyReason: "approval request timed out"}
		f.finishPendingApproval(pending, result)
		f.closeApprovalCardOnTimeout(pending)
		log.WithFields(log.Fields{"message_id": pending.MessageID, "tool": req.ToolName, "run_as": req.RunAs}).Warn("Feishu approval timed out")
		return tools.ApprovalResult{Approved: false}, fmt.Errorf("approval request timed out")
	}
}

func (f *FeishuChannel) buildApprovalCard(p *feishuPendingApproval) map[string]any {
	req := p.Request
	elements := []map[string]any{
		{
			"tag":     "markdown",
			"content": fmt.Sprintf("**Permission approval required**\n\nLLM wants to execute as `%s`.", req.RunAs),
		},
		{
			"tag":     "markdown",
			"content": fmt.Sprintf("**Tool:** %s\n**Reason:** %s", req.ToolName, escapeFeishuMarkdown(req.Reason)),
		},
	}
	if req.Command != "" {
		elements = append(elements, map[string]any{
			"tag":     "markdown",
			"content": fmt.Sprintf("**Command:** `%s`", escapeFeishuMarkdown(req.Command)),
		})
	}
	if req.FilePath != "" {
		elements = append(elements, map[string]any{
			"tag":     "markdown",
			"content": fmt.Sprintf("**File:** `%s`", escapeFeishuMarkdown(req.FilePath)),
		})
		if req.ArgsSummary != "" && req.ArgsSummary != req.FilePath {
			elements = append(elements, map[string]any{
				"tag":     "markdown",
				"content": fmt.Sprintf("**Args:** `%s`", escapeFeishuMarkdown(req.ArgsSummary)),
			})
		}
	} else if req.ArgsSummary != "" && req.ArgsSummary != req.Command {
		elements = append(elements, map[string]any{
			"tag":     "markdown",
			"content": fmt.Sprintf("**Args:** `%s`", escapeFeishuMarkdown(req.ArgsSummary)),
		})
	}
	elements = append(elements,
		wrapButtonsInColumns([]map[string]any{
			{
				"tag":   "button",
				"text":  map[string]any{"tag": "plain_text", "content": "Approve"},
				"type":  "primary",
				"value": map[string]any{"action": p.ApproveAction},
			},
			{
				"tag":   "button",
				"text":  map[string]any{"tag": "plain_text", "content": "Deny"},
				"type":  "danger",
				"value": map[string]any{"action": p.DenyAction},
			},
		}),
	)

	return map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": "Permission Approval"},
			"template": "orange",
		},
		"body":   map[string]any{"elements": elements},
		"config": map[string]any{"wide_screen_mode": true},
	}
}

func escapeFeishuMarkdown(s string) string {
	s = strings.ReplaceAll(s, "`", "'")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

func (f *FeishuChannel) findPendingApproval(action string) *feishuPendingApproval {
	f.approvalsMu.Lock()
	defer f.approvalsMu.Unlock()
	return f.approvals[action]
}

func (f *FeishuChannel) removePendingApproval(p *feishuPendingApproval) {
	f.approvalsMu.Lock()
	defer f.approvalsMu.Unlock()
	delete(f.approvals, p.ApproveAction)
	delete(f.approvals, p.DenyAction)
	delete(f.approvals, p.DenySubmitAction)
}

func (f *FeishuChannel) finishPendingApproval(p *feishuPendingApproval, result tools.ApprovalResult) {
	if p == nil {
		return
	}
	f.removePendingApproval(p)
	select {
	case p.ResultCh <- result:
	default:
	}
}

func (f *FeishuChannel) handleApprovalCardAction(actionData map[string]any, action *callback.CallBackAction, senderID string) (*callback.CardActionTriggerResponse, bool) {
	if actionData == nil {
		return nil, false
	}
	actionName, _ := actionData["action"].(string)
	pending := f.findPendingApproval(actionName)
	if pending == nil {
		return nil, false
	}
	if senderID == "" || senderID != pending.SenderID {
		return &callback.CardActionTriggerResponse{
			Toast: &callback.Toast{Type: "error", Content: "Only the requesting user can approve this action."},
		}, true
	}

	switch actionName {
	case pending.ApproveAction:
		result := tools.ApprovalResult{Approved: true}
		f.finishPendingApproval(pending, result)
		return &callback.CardActionTriggerResponse{
			Card:  &callback.Card{Type: "raw", Data: f.buildApprovalResultCard(pending, result)},
			Toast: &callback.Toast{Type: "success", Content: approvalToastContent(result)},
		}, true
	case pending.DenyAction:
		return &callback.CardActionTriggerResponse{
			Card:  &callback.Card{Type: "raw", Data: f.buildApprovalDenyReasonCard(pending)},
			Toast: &callback.Toast{Type: "info", Content: "Add an optional deny reason, then submit."},
		}, true
	case pending.DenySubmitAction:
		denyReason := strings.TrimSpace(formStr(action.FormValue, "deny_reason"))
		result := tools.ApprovalResult{Approved: false, DenyReason: denyReason}
		f.finishPendingApproval(pending, result)
		return &callback.CardActionTriggerResponse{
			Card:  &callback.Card{Type: "raw", Data: f.buildApprovalResultCard(pending, result)},
			Toast: &callback.Toast{Type: "success", Content: approvalToastContent(result)},
		}, true
	default:
		return nil, false
	}
}

func approvalToastContent(result tools.ApprovalResult) string {
	if result.Approved {
		return "Approved"
	}
	if strings.Contains(strings.ToLower(strings.TrimSpace(result.DenyReason)), "timed out") {
		return "Timed out"
	}
	return "Denied"
}

func (f *FeishuChannel) buildApprovalDenyReasonCard(p *feishuPendingApproval) map[string]any {
	elements := []map[string]any{
		{
			"tag":     "markdown",
			"content": fmt.Sprintf("**Deny execution as `%s`**\n\nTool: %s", escapeFeishuMarkdown(p.Request.RunAs), p.Request.ToolName),
		},
	}
	if p.Request.Command != "" {
		elements = append(elements, map[string]any{
			"tag":     "markdown",
			"content": fmt.Sprintf("**Command:** `%s`", escapeFeishuMarkdown(p.Request.Command)),
		})
	}
	elements = append(elements, map[string]any{
		"tag":  "form",
		"name": "perm_deny_reason_form",
		"elements": []map[string]any{
			{
				"tag":         "input",
				"name":        "deny_reason",
				"label":       map[string]any{"tag": "plain_text", "content": "Deny reason (optional)"},
				"placeholder": map[string]any{"tag": "plain_text", "content": "Why deny this request?"},
			},
			{
				"tag":         "button",
				"name":        "submit_deny_reason",
				"text":        map[string]any{"tag": "plain_text", "content": "Submit Deny"},
				"type":        "danger",
				"action_type": "form_submit",
				"value":       map[string]any{"action": p.DenySubmitAction},
			},
		},
	})
	return map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": "Permission Approval - Deny"},
			"template": "red",
		},
		"body":   map[string]any{"elements": elements},
		"config": map[string]any{"wide_screen_mode": true},
	}
}

func (f *FeishuChannel) closeApprovalCardOnTimeout(p *feishuPendingApproval) {
	if f == nil || p == nil || p.MessageID == "" {
		return
	}
	cardJSON, err := json.Marshal(f.buildApprovalResultCard(p, tools.ApprovalResult{Approved: false, DenyReason: "approval request timed out"}))
	if err != nil {
		log.WithError(err).WithField("message_id", p.MessageID).Warn("Feishu: failed to marshal timeout approval card")
		return
	}
	if err := f.patchMessage(p.MessageID, cardJSON); err != nil {
		log.WithError(err).WithField("message_id", p.MessageID).Warn("Feishu: failed to patch timed-out approval card")
		return
	}
	log.WithField("message_id", p.MessageID).Info("Feishu approval card closed after timeout")
}

func (f *FeishuChannel) buildApprovalResultCard(p *feishuPendingApproval, result tools.ApprovalResult) map[string]any {
	status := "Denied"
	template := "red"
	summary := "Execution denied."
	if result.Approved {
		status = "Approved"
		template = "green"
		summary = "Execution approved."
	} else if strings.Contains(strings.ToLower(strings.TrimSpace(result.DenyReason)), "timed out") {
		status = "Timed Out"
		template = "grey"
		summary = "Approval request timed out. This card is now closed."
	} else if strings.TrimSpace(result.DenyReason) != "" {
		summary = fmt.Sprintf("Execution denied: %s", escapeFeishuMarkdown(result.DenyReason))
	}
	content := fmt.Sprintf("**Status:** %s\n**Tool:** %s\n**Run as:** `%s`\n%s", status, p.Request.ToolName, escapeFeishuMarkdown(p.Request.RunAs), summary)
	if p.Request.Command != "" {
		content += fmt.Sprintf("\n**Command:** `%s`", escapeFeishuMarkdown(p.Request.Command))
	}
	if p.Request.FilePath != "" {
		content += fmt.Sprintf("\n**File:** `%s`", escapeFeishuMarkdown(p.Request.FilePath))
	}
	return map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": "Permission Approval - " + status},
			"template": template,
		},
		"body": map[string]any{"elements": []map[string]any{{"tag": "markdown", "content": content}}},
	}
}

// ---------------------------------------------------------------------------
// AskUser: interactive card for asking user questions
// ---------------------------------------------------------------------------

const askUserActionPrefix = "askuser_"

// sendAskUserCard builds and sends an interactive card for AskUser questions.
// Registers pending state so that subsequent text messages or card callbacks
// are routed as answers instead of new conversation turns.
func (f *FeishuChannel) sendAskUserCard(msg ch.OutboundMsg) (string, error) {
	var questions []ch.AskQItem
	if msg.Metadata != nil {
		if qJSON := msg.Metadata["ask_questions"]; qJSON != "" {
			if err := json.Unmarshal([]byte(qJSON), &questions); err != nil {
				return "", fmt.Errorf("ask_user card: invalid ask_questions JSON: %w", err)
			}
		}
	}
	if len(questions) == 0 {
		return "", fmt.Errorf("ask_user card: no questions in metadata")
	}

	card := f.buildAskUserCard(questions)
	cardJSON, err := json.Marshal(card)
	if err != nil {
		return "", fmt.Errorf("marshal ask_user card: %w", err)
	}

	// Always use sendNormalMessage for AskUser cards.
	// Reply API has limited support for schema 2.0 cards with form/input elements
	// (returns 200621 "unknown property: elements" or 300123 "no submit button").
	msgID := ""
	log.WithField("card_json", string(cardJSON)).Debug("Feishu: AskUser card JSON")
	msgID, err = f.sendNormalMessage(msg.ChatID, cardJSON)
	if err != nil {
		// Fallback: retry with a simplified card (no form/input elements).
		// Some Feishu API versions reject form/input components in interactive cards.
		log.WithError(err).Warn("Feishu: AskUser card send failed, retrying with simplified card")
		simpleCard := f.buildSimpleAskUserCard(questions)
		simpleJSON, marshalErr := json.Marshal(simpleCard)
		if marshalErr != nil {
			return "", fmt.Errorf("marshal simplified ask_user card: %w (original error: %w)", marshalErr, err)
		}
		msgID, err = f.sendNormalMessage(msg.ChatID, simpleJSON)
		if err != nil {
			return "", fmt.Errorf("send ask_user card: %w", err)
		}
	}

	// Extract senderID from metadata (injected by engine)
	senderID := ""
	if msg.Metadata != nil {
		senderID = msg.Metadata["sender_id"]
	}

	// Register pending state for text reply fallback
	askKey := msg.ChatID + ":" + senderID
	f.askUserMu.Lock()
	f.askUsers[askKey] = &feishuPendingAskUser{
		ChatID:    msg.ChatID,
		SenderID:  senderID,
		Questions: questions,
		CreatedAt: time.Now(),
		Answers:   make(map[int]string),
	}
	f.askUserMu.Unlock()

	log.WithFields(log.Fields{
		"message_id": msgID,
		"chat_id":    msg.ChatID,
		"sender_id":  senderID,
		"questions":  len(questions),
	}).Info("Feishu: AskUser card sent")

	return msgID, nil
}

// SendAskUserResolved implements ch.AskUserResolvedSender — drops the pending
// text-reply fallback entries for the chat that stopped being pending, so a
// late text reply cannot be routed into a dead prompt.
//
// The event carries no senderID, so every entry of the chat is removed (the
// map key is "chatID:senderID" and one chat may hold multiple senders).
func (f *FeishuChannel) SendAskUserResolved(ev protocol.AskUserResolvedEvent) {
	if ev.ChatID == "" {
		return
	}
	f.askUserMu.Lock()
	defer f.askUserMu.Unlock()
	for key, pending := range f.askUsers {
		if pending != nil && pending.ChatID == ev.ChatID {
			delete(f.askUsers, key)
		}
	}
}

// buildAskUserCard constructs a Feishu interactive card for AskUser questions.
// Uses schema V2 with form elements for input fields and column_set for option buttons.
// For questions with options: option buttons + an input field for custom answer.
// For open questions: only an input field.
// When multiple questions: all collected via form submit; single question: option click also works.
func (f *FeishuChannel) buildAskUserCard(questions []ch.AskQItem) map[string]any {
	elements := []map[string]any{}
	multiQ := len(questions) > 1

	for i, q := range questions {
		// Question text
		questionText := q.Question
		if multiQ {
			questionText = fmt.Sprintf("**Q%d.** %s", i+1, q.Question)
		}
		elements = append(elements, map[string]any{
			"tag":     "markdown",
			"content": questionText,
		})

		if len(q.Options) > 0 {
			// Options as buttons for quick selection
			buttons := []map[string]any{}
			for _, opt := range q.Options {
				buttons = append(buttons, map[string]any{
					"tag":  "button",
					"text": map[string]any{"tag": "plain_text", "content": opt},
					"type": "primary",
					"value": map[string]string{
						"ask_user_action": fmt.Sprintf("%sq%d_opt", askUserActionPrefix, i),
						"answer":          opt,
					},
				})
			}
			elements = append(elements, wrapButtonsInColumns(buttons))

			// Input field for custom answer (replaces the non-functional "Other" button)
			elements = append(elements, map[string]any{
				"tag":  "form",
				"name": fmt.Sprintf("ask_user_q%d_form", i),
				"elements": []map[string]any{
					{
						"tag":         "input",
						"name":        fmt.Sprintf("q%d_answer", i),
						"label":       map[string]any{"tag": "plain_text", "content": "Or type your answer"},
						"placeholder": map[string]any{"tag": "plain_text", "content": "Enter custom answer..."},
					},
					{
						"tag":         "button",
						"name":        fmt.Sprintf("submit_q%d", i),
						"text":        map[string]any{"tag": "plain_text", "content": "Submit"},
						"type":        "primary",
						"action_type": "form_submit",
						"value": map[string]string{
							"ask_user_action": fmt.Sprintf("%sq%d_submit", askUserActionPrefix, i),
						},
					},
				},
			})
		} else {
			// Open question: input field for text reply
			elements = append(elements, map[string]any{
				"tag":  "form",
				"name": fmt.Sprintf("ask_user_q%d_form", i),
				"elements": []map[string]any{
					{
						"tag":         "input",
						"name":        fmt.Sprintf("q%d_answer", i),
						"placeholder": map[string]any{"tag": "plain_text", "content": "Type your answer here..."},
					},
					{
						"tag":         "button",
						"name":        fmt.Sprintf("submit_q%d", i),
						"text":        map[string]any{"tag": "plain_text", "content": "Submit"},
						"type":        "primary",
						"action_type": "form_submit",
						"value": map[string]string{
							"ask_user_action": fmt.Sprintf("%sq%d_submit", askUserActionPrefix, i),
						},
					},
				},
			})
		}

		// Separator between questions
		if i < len(questions)-1 {
			elements = append(elements, map[string]any{"tag": "hr"})
		}
	}

	// Hint about text reply fallback
	elements = append(elements, map[string]any{"tag": "hr"})
	elements = append(elements, map[string]any{
		"tag":     "markdown",
		"content": "<text_tag color='grey'>💡 You can also reply to this message directly with your answer</text_tag>",
	})

	// Reject and Cancel buttons
	elements = append(elements, wrapButtonsInColumns([]map[string]any{
		{
			"tag":  "button",
			"text": map[string]any{"tag": "plain_text", "content": "Reject"},
			"type": "danger",
			"value": map[string]string{
				"ask_user_action": askUserActionPrefix + "reject",
			},
		},
		{
			"tag":  "button",
			"text": map[string]any{"tag": "plain_text", "content": "Cancel"},
			"type": "default",
			"value": map[string]string{
				"ask_user_action": askUserActionPrefix + "cancel",
			},
		},
	}))

	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{
			"wide_screen_mode": true,
		},
		"header": map[string]any{
			"title": map[string]any{
				"tag":     "plain_text",
				"content": "Question",
			},
			"template": "blue",
		},
		"body": map[string]any{
			"elements": elements,
		},
	}
}

// buildSimpleAskUserCard constructs a Feishu interactive card WITHOUT form/input
// elements. Used as a fallback when the full card (with form containers) is
// rejected by the Feishu API. Option buttons still work via card callbacks;
// open questions rely on text reply fallback.
func (f *FeishuChannel) buildSimpleAskUserCard(questions []ch.AskQItem) map[string]any {
	elements := []map[string]any{}
	multiQ := len(questions) > 1

	for i, q := range questions {
		questionText := q.Question
		if multiQ {
			questionText = fmt.Sprintf("**Q%d.** %s", i+1, q.Question)
		}
		elements = append(elements, map[string]any{
			"tag":     "markdown",
			"content": questionText,
		})

		if len(q.Options) > 0 {
			buttons := []map[string]any{}
			for _, opt := range q.Options {
				buttons = append(buttons, map[string]any{
					"tag":  "button",
					"text": map[string]any{"tag": "plain_text", "content": opt},
					"type": "primary",
					"value": map[string]string{
						"ask_user_action": fmt.Sprintf("%sq%d_opt", askUserActionPrefix, i),
						"answer":          opt,
					},
				})
			}
			elements = append(elements, wrapButtonsInColumns(buttons))
		}

		if i < len(questions)-1 {
			elements = append(elements, map[string]any{"tag": "hr"})
		}
	}

	// Hint about text reply fallback
	elements = append(elements, map[string]any{"tag": "hr"})
	elements = append(elements, map[string]any{
		"tag":     "markdown",
		"content": "💡 Reply to this message directly with your answer",
	})

	// Reject and Cancel buttons
	elements = append(elements, wrapButtonsInColumns([]map[string]any{
		{
			"tag":  "button",
			"text": map[string]any{"tag": "plain_text", "content": "Reject"},
			"type": "danger",
			"value": map[string]string{
				"ask_user_action": askUserActionPrefix + "reject",
			},
		},
		{
			"tag":  "button",
			"text": map[string]any{"tag": "plain_text", "content": "Cancel"},
			"type": "default",
			"value": map[string]string{
				"ask_user_action": askUserActionPrefix + "cancel",
			},
		},
	}))

	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{
			"wide_screen_mode": true,
		},
		"header": map[string]any{
			"title": map[string]any{
				"tag":     "plain_text",
				"content": "Question",
			},
			"template": "blue",
		},
		"body": map[string]any{
			"elements": elements,
		},
	}
}

// findPendingAskUser looks up a pending AskUser state by chat+user.
//
// In P2P chats, the session uses senderID (open_id) as ChatID, so the pending
// state is registered as "senderID:senderID". However, text messages and card
// callbacks return the real P2P chat_id (oc_xxx), so the primary key
// "oc_xxx:senderID" won't match and we fall back to checking "senderID:senderID".
//
// chatType controls the P2P fallback:
//   - "group": the P2P fallback MUST NOT apply. Otherwise a group message from
//     a user who has a pending P2P AskUser would be consumed as the AskUser
//     answer, routing the reply to the P2P chat and losing the group message
//     (issue #174).
//   - "p2p": the P2P fallback applies — this is the expected path for P2P text
//     replies.
//   - "" (unknown): the fallback applies. This is used for card callbacks,
//     where the SDK callback Context doesn't expose chat_type. The fallback is
//     safe there because a group AskUser card callback matches the primary key
//     (the group oc_xxx is registered and returned identically), so the
//     fallback is only reached for genuine P2P callbacks.
func (f *FeishuChannel) findPendingAskUser(chatID, senderID, chatType string) (string, *feishuPendingAskUser) {
	primaryKey := chatID + ":" + senderID
	f.askUserMu.Lock()
	if pending, ok := f.askUsers[primaryKey]; ok {
		f.askUserMu.Unlock()
		return primaryKey, pending
	}
	// P2P fallback: the pending state was registered with senderID as ChatID
	if chatType != "group" {
		p2pKey := senderID + ":" + senderID
		if pending, ok := f.askUsers[p2pKey]; ok {
			f.askUserMu.Unlock()
			return p2pKey, pending
		}
	}
	f.askUserMu.Unlock()
	return "", nil
}

// handleAskUserCardAction intercepts card callbacks from AskUser cards.
// Returns (response, true) if the action was an AskUser action, (nil, false) otherwise.
func (f *FeishuChannel) handleAskUserCardAction(actionData map[string]any, action *callback.CallBackAction, chatID, senderID, messageID string) (*callback.CardActionTriggerResponse, bool) {
	if actionData == nil {
		return nil, false
	}
	actionVal, _ := actionData["ask_user_action"].(string)
	if actionVal == "" {
		return nil, false
	}

	// Find pending AskUser for this chat+user.
	// chatType is "" for card callbacks (the SDK Context doesn't expose it).
	askKey, pending := f.findPendingAskUser(chatID, senderID, "")

	if pending == nil {
		// Log all existing keys for debugging key mismatch
		existingKeys := []string{}
		f.askUserMu.Lock()
		for k := range f.askUsers {
			existingKeys = append(existingKeys, k)
		}
		f.askUserMu.Unlock()
		log.WithFields(log.Fields{
			"chat_id":       chatID,
			"sender_id":     senderID,
			"ask_key":       askKey,
			"action_val":    actionVal,
			"existing_keys": existingKeys,
		}).Warn("AskUser card action but no pending state")
		return nil, false
	}

	// Handle cancel
	if actionVal == askUserActionPrefix+"cancel" {
		f.askUserMu.Lock()
		delete(f.askUsers, askKey)
		f.askUserMu.Unlock()

		log.WithFields(log.Fields{"chat_id": chatID, "sender_id": senderID}).Info("AskUser cancelled via card")
		f.sendInbound(context.Background(), bus.InboundMessage{
			Channel:   "feishu",
			SenderID:  senderID,
			ChatID:    pending.ChatID,
			ChatType:  "p2p",
			Content:   "/cancel",
			Time:      time.Now(),
			RequestID: log.NewRequestID(),
			From:      bus.NewIMAddress("feishu", senderID),
			To:        bus.NewIMAddress("feishu", pending.ChatID),
		})
		return f.buildAskUserAnsweredCard(pending, map[int]string{}, "Cancelled", "grey"), true
	}

	// Handle reject — user explicitly declines to answer
	if actionVal == askUserActionPrefix+"reject" {
		f.askUserMu.Lock()
		delete(f.askUsers, askKey)
		f.askUserMu.Unlock()

		log.WithFields(log.Fields{"chat_id": chatID, "sender_id": senderID}).Info("AskUser rejected via card")
		content := fmt.Sprintf("Q: %s\nA: Rejected", pending.Questions[0].Question)
		f.sendInbound(context.Background(), bus.InboundMessage{
			Channel:    "feishu",
			SenderID:   senderID,
			SenderName: "",
			ChatID:     pending.ChatID,
			ChatType:   "p2p",
			Content:    content,
			Time:       time.Now(),
			RequestID:  log.NewRequestID(),
			From:       bus.NewIMAddress("feishu", senderID),
			To:         bus.NewIMAddress("feishu", pending.ChatID),
			Metadata:   map[string]string{"ask_user_answered": "true"},
		})
		return f.buildAskUserAnsweredCard(pending, map[int]string{0: "Rejected"}, "Rejected", "red"), true
	}

	// Handle option button click: "askuser_q{N}_opt"
	if strings.HasPrefix(actionVal, askUserActionPrefix+"q") && strings.Contains(actionVal, "_opt") {
		answer, _ := actionData["answer"].(string)
		if answer == "" {
			// Empty option action — show a toast and consume the action
			// so it doesn't fall through to generic card action processing.
			return &callback.CardActionTriggerResponse{
				Toast: &callback.Toast{Type: "error", Content: "请选择一个有效选项"},
			}, true
		}

		parts := strings.TrimPrefix(actionVal, askUserActionPrefix+"q")
		questionIdx := -1
		if idx := strings.Index(parts, "_opt"); idx >= 0 {
			if n, err := strconv.Atoi(parts[:idx]); err == nil {
				questionIdx = n
			}
		}
		if questionIdx < 0 || questionIdx >= len(pending.Questions) {
			return nil, false
		}

		return f.recordAskUserAnswer(askKey, pending, questionIdx, answer, chatID, senderID)
	}

	// Handle form submit (input field): "askuser_q{N}_submit"
	if strings.HasPrefix(actionVal, askUserActionPrefix+"q") && strings.Contains(actionVal, "_submit") {
		parts := strings.TrimPrefix(actionVal, askUserActionPrefix+"q")
		questionIdx := -1
		if idx := strings.Index(parts, "_submit"); idx >= 0 {
			if n, err := strconv.Atoi(parts[:idx]); err == nil {
				questionIdx = n
			}
		}
		if questionIdx < 0 || questionIdx >= len(pending.Questions) {
			return nil, false
		}

		// Extract answer from form input
		answerKey := fmt.Sprintf("q%d_answer", questionIdx)
		answer := formStr(action.FormValue, answerKey)
		if answer == "" {
			// Also check actionData (sometimes form values land there)
			answer, _ = actionData[answerKey].(string)
		}
		if answer == "" {
			// Empty form submit — show toast and consume the action
			// so it doesn't fall through to generic card action processing.
			return &callback.CardActionTriggerResponse{
				Toast: &callback.Toast{Type: "error", Content: "请输入答案后再提交"},
			}, true
		}

		return f.recordAskUserAnswer(askKey, pending, questionIdx, answer, chatID, senderID)
	}

	return nil, false
}

// recordAskUserAnswer records a single question's answer. For single-question mode,
// immediately submits. For multi-question mode, accumulates and submits when all answered.
func (f *FeishuChannel) recordAskUserAnswer(askKey string, pending *feishuPendingAskUser, questionIdx int, answer, chatID, senderID string) (*callback.CardActionTriggerResponse, bool) {
	pending.Answers[questionIdx] = answer

	log.WithFields(log.Fields{
		"chat_id":   chatID,
		"sender_id": senderID,
		"question":  questionIdx,
		"answer":    answer,
		"total":     len(pending.Questions),
		"answered":  len(pending.Answers),
	}).Info("AskUser answer recorded")

	// Check if all questions are answered
	if len(pending.Answers) < len(pending.Questions) {
		// Multi-question mode: not all answered yet. Keep pending state alive.
		return &callback.CardActionTriggerResponse{
			Toast: &callback.Toast{Type: "info", Content: fmt.Sprintf("Q%d answered. %d/%d remaining.", questionIdx+1, len(pending.Questions)-len(pending.Answers), len(pending.Questions))},
		}, true
	}

	// All questions answered — remove pending state and submit
	f.askUserMu.Lock()
	delete(f.askUsers, askKey)
	f.askUserMu.Unlock()

	// Format all answers: "Q: question\nA: answer" joined by "\n\n"
	var parts []string
	for i, q := range pending.Questions {
		parts = append(parts, fmt.Sprintf("Q: %s\nA: %s", q.Question, pending.Answers[i]))
	}
	content := strings.Join(parts, "\n\n")

	// Use pending.ChatID (the session's ChatID from the original conversation)
	// not the card callback's chatID. In P2P chats these differ: the session
	// uses senderID (open_id) as ChatID, but card callbacks return oc_xxx.
	f.sendInbound(context.Background(), bus.InboundMessage{
		Channel:    "feishu",
		SenderID:   senderID,
		SenderName: "",
		ChatID:     pending.ChatID,
		ChatType:   "p2p",
		Content:    content,
		Time:       time.Now(),
		RequestID:  log.NewRequestID(),
		From:       bus.NewIMAddress("feishu", senderID),
		To:         bus.NewIMAddress("feishu", pending.ChatID),
		Metadata:   map[string]string{"ask_user_answered": "true"},
	})

	// Show answered summary
	firstAnswer := pending.Answers[0]
	return f.buildAskUserAnsweredCard(pending, pending.Answers, firstAnswer, "green"), true
}

// tryResolveAskUserByText checks if there's a pending AskUser and routes the text
// message as an answer. Returns true if the message was consumed (should not be
// sent to the bus as a normal message).
// For multi-question: text reply answers the first unanswered question.
// For single-question: text reply is the complete answer.
func (f *FeishuChannel) tryResolveAskUserByText(askKey, text, senderID, senderName, chatID, chatType string, msgTime time.Time, requestID string, baseMetadata map[string]string) bool {
	f.askUserMu.Lock()
	pending, ok := f.askUsers[askKey]
	// Do NOT delete — keep alive for multi-question mode
	f.askUserMu.Unlock()

	if !ok {
		return false
	}

	// Find the first unanswered question for text reply
	questionIdx := -1
	for i := range pending.Questions {
		if _, answered := pending.Answers[i]; !answered {
			questionIdx = i
			break
		}
	}
	// If all questions already answered, treat as answer to the first open question
	if questionIdx < 0 {
		questionIdx = 0
	}

	// Record the answer through the same path as card actions
	_, handled := f.recordAskUserAnswer(askKey, pending, questionIdx, text, chatID, senderID)
	return handled
}

// buildAskUserAnsweredCard returns a card response shown after the user answers or cancels.
// answers is a map of question index → answer text. For single-question, summaryAnswer is used for the header.
func (f *FeishuChannel) buildAskUserAnsweredCard(pending *feishuPendingAskUser, answers map[int]string, summaryAnswer, template string) *callback.CardActionTriggerResponse {
	summary := "Answered"
	switch template {
	case "grey":
		summary = "Cancelled"
	case "red":
		summary = "Rejected"
	}

	elements := []map[string]any{}
	for i, q := range pending.Questions {
		questionText := q.Question
		if len(pending.Questions) > 1 {
			questionText = fmt.Sprintf("Q%d. %s", i+1, q.Question)
		}
		elements = append(elements, map[string]any{
			"tag":     "markdown",
			"content": questionText,
		})
		if template != "grey" {
			if ans, ok := answers[i]; ok {
				elements = append(elements, map[string]any{
					"tag":     "markdown",
					"content": fmt.Sprintf("**A:** %s", ans),
				})
			}
		}
	}

	cardData := map[string]any{
		"schema": "2.0",
		"config": map[string]any{
			"wide_screen_mode": true,
		},
		"header": map[string]any{
			"title": map[string]any{
				"tag":     "plain_text",
				"content": summary,
			},
			"template": template,
		},
		"body": map[string]any{
			"elements": elements,
		},
	}

	return &callback.CardActionTriggerResponse{
		Card: &callback.Card{
			Type: "raw",
			Data: cardData,
		},
	}
}

// handleCardBuilderAction handles card actions from Card Builder MCP cards.
// Button clicks, form submissions, and standalone select interactions are forwarded to the agent.
func (f *FeishuChannel) handleCardBuilderAction(cardID string, actionData map[string]any, action *callback.CallBackAction, chatID, senderID, messageID, requestID string) (*callback.CardActionTriggerResponse, error) {
	responseData := make(map[string]string)
	actionName := action.Tag

	// Check if this interaction type is expected for this card
	expectedInteractions := f.getExpectedInteractions(cardID)

	switch actionName {
	case "form_submit":
		for key, value := range action.FormValue {
			if key == "card_id" {
				continue
			}
			responseData[key] = toStringValue(value)
		}
		// Also merge any actionData (from Value), FormValue takes precedence
		for k, v := range actionData {
			if k == "card_id" {
				continue
			}
			if _, exists := responseData[k]; exists {
				continue // FormValue data takes precedence
			}
			responseData[k] = toStringValue(v)
		}
		actionName = "form_submit"

	case "button":
		// If button also has FormValue (shouldn't reach here due to case above, but safety check)
		if len(action.FormValue) > 0 {
			for key, value := range action.FormValue {
				if key == "card_id" {
					continue
				}
				responseData[key] = toStringValue(value)
			}
			actionName = "form_submit"
		}
		if action.Name != "" {
			responseData["name"] = action.Name
		}
		for k, v := range actionData {
			if k == "card_id" {
				continue
			}
			if _, exists := responseData[k]; exists {
				continue
			}
			responseData[k] = toStringValue(v)
		}

	case "select_static", "multi_select_static":
		if len(action.FormValue) > 0 {
			log.WithFields(log.Fields{
				"card_id": cardID,
				"tag":     actionName,
				"name":    action.Name,
			}).Debug("Ignoring in-form select interaction (will be collected on form submit)")
			return f.buildKeepCardResponse(cardID), nil
		}
		if !f.isExpectedInteraction(expectedInteractions, actionName) {
			log.WithFields(log.Fields{
				"card_id": cardID,
				"tag":     actionName,
				"name":    action.Name,
			}).Debug("Ignoring select interaction (not expected for this card)")
			return f.buildKeepCardResponse(cardID), nil
		}

		// Extract selection from action.Value
		elementName := action.Name
		if elementName != "" {
			responseData["element_name"] = elementName
		}

		// Get selected value(s)
		if action.Value != nil {
			if selected, ok := action.Value["selected_option"]; ok {
				responseData["selected"] = fmt.Sprintf("%v", selected)
			} else if selected, ok := action.Value["selected_options"]; ok {
				responseData["selected"] = fmt.Sprintf("%v", selected)
			}
		}

		// Get available options from card metadata for context
		if f.cardBuilder != nil && elementName != "" {
			if opts := f.cardBuilder.GetElementOptions(cardID, elementName); opts != "" {
				responseData["available_options"] = opts
			}
		}

		// Clear active card since user interacted with it
		if f.cardBuilder != nil && chatID != "" {
			f.cardBuilder.ClearActiveCard(chatID)
		}

	case "overflow", "checker", "select_img":
		if len(action.FormValue) > 0 {
			log.WithFields(log.Fields{
				"card_id": cardID,
				"tag":     actionName,
				"name":    action.Name,
			}).Debug("Ignoring in-form interaction (will be collected on form submit)")
			return f.buildKeepCardResponse(cardID), nil
		}
		if !f.isExpectedInteraction(expectedInteractions, actionName) {
			log.WithFields(log.Fields{
				"card_id": cardID,
				"tag":     actionName,
				"name":    action.Name,
			}).Debug("Ignoring interactive element (not expected for this card)")
			return f.buildKeepCardResponse(cardID), nil
		}

		elementName := action.Name
		if elementName != "" {
			responseData["element_name"] = elementName
		}
		for k, v := range actionData {
			if k == "card_id" {
				continue
			}
			responseData[k] = toStringValue(v)
		}

		// Clear active card since user interacted with it
		if f.cardBuilder != nil && chatID != "" {
			f.cardBuilder.ClearActiveCard(chatID)
		}

	default:
		// Unknown interaction type
		log.WithFields(log.Fields{
			"card_id": cardID,
			"tag":     actionName,
			"name":    action.Name,
		}).Debug("Ignoring unknown card interaction type")
		return f.buildKeepCardResponse(cardID), nil
	}

	log.WithFields(log.Fields{
		"card_id":     cardID,
		"action_name": actionName,
		"chat_id":     chatID,
		"sender_id":   senderID,
		"data":        responseData,
	}).Info("Card builder action triggered")

	// 表单提交后，在回调响应中返回"已提交"卡片（防止重复提交）
	// 注意：飞书卡片回调机制中，回调响应不带 Card 字段时卡片会恢复到原始状态，
	// 所以必须通过回调响应的 Card 字段来更新卡片内容，而不是用 PATCH API。
	var submittedCardResponse *callback.Card
	if actionName == "form_submit" {
		submittedCard := f.buildCard("✅ 已提交，正在处理...")
		submittedCardResponse = &callback.Card{
			Type: "raw",
			Data: submittedCard,
		}
		// Clear active card since user interacted with it
		if f.cardBuilder != nil && chatID != "" {
			f.cardBuilder.ClearActiveCard(chatID)
		}
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "[Card Action: %s] %s", cardID, actionName)
	for k, v := range responseData {
		fmt.Fprintf(&sb, "\n- %s: %s", k, v)
	}

	f.sendInbound(context.Background(), bus.InboundMessage{
		Channel:    f.Name(),
		SenderID:   senderID,
		SenderName: f.getUserName(senderID),
		ChatID:     chatID,
		Content:    sb.String(),
		Time:       time.Now(),
		RequestID:  requestID,
		Metadata: map[string]string{
			"card_response": "true",
			"card_id":       cardID,
			"action_name":   actionName,
			"response_data": formatMapString(responseData),
		},
	})

	resp := &callback.CardActionTriggerResponse{
		Toast: &callback.Toast{
			Type:    "success",
			Content: "已收到，正在处理...",
		},
	}
	if submittedCardResponse != nil {
		resp.Card = submittedCardResponse
	}
	return resp, nil
}

// handleGenericCardAction handles card actions from non-CardBuilder cards (e.g. raw JSON cards).
// These cards don't have a card_id, so we forward the action data as a generic card interaction
// to the agent instead of silently dropping the callback.
func (f *FeishuChannel) handleGenericCardAction(actionData map[string]any, action *callback.CallBackAction, chatID, senderID, messageID, requestID string) (*callback.CardActionTriggerResponse, error) {
	// Determine action type
	actionName := action.Tag
	if actionName == "" {
		actionName = "unknown"
	}

	// Ignore in-form intermediate interactions (only form_submit or button-in-form should trigger)
	if actionName != "form_submit" && actionName != "button" && len(action.FormValue) > 0 {
		log.WithFields(log.Fields{
			"tag":  actionName,
			"name": action.Name,
		}).Debug("Ignoring in-form interaction for generic card (will be collected on form submit)")
		return &callback.CardActionTriggerResponse{}, nil
	}

	responseData := make(map[string]string)
	for k, v := range actionData {
		if k == "card_id" || k == "form_name" {
			continue
		}
		responseData[k] = toStringValue(v)
	}

	log.WithFields(log.Fields{
		"action_name": actionName,
		"chat_id":     chatID,
		"sender_id":   senderID,
		"data":        responseData,
	}).Info("Generic card action triggered (no card_id)")

	isFormSubmit := actionName == "form_submit" || (actionName == "button" && len(action.FormValue) > 0)

	// 表单提交后，在回调响应中返回"已提交"卡片（防止重复提交）
	// 注意：飞书卡片回调机制中，回调响应不带 Card 字段时卡片会恢复到原始状态，
	// 所以必须通过回调响应的 Card 字段来更新卡片内容，而不是用 PATCH API。
	var submittedCardResponse *callback.Card
	if isFormSubmit {
		submittedCard := f.buildCard("✅ 已提交，正在处理...")
		submittedCardResponse = &callback.Card{
			Type: "raw",
			Data: submittedCard,
		}
	}

	// Build message content for agent
	var sb strings.Builder
	fmt.Fprintf(&sb, "[Card Action: generic] %s", actionName)
	for k, v := range responseData {
		fmt.Fprintf(&sb, "\n- %s: %s", k, v)
	}

	f.sendInbound(context.Background(), bus.InboundMessage{
		Channel:    f.Name(),
		SenderID:   senderID,
		SenderName: f.getUserName(senderID),
		ChatID:     chatID,
		Content:    sb.String(),
		Time:       time.Now(),
		RequestID:  requestID,
		Metadata: map[string]string{
			"card_response": "true",
			"action_name":   actionName,
			"response_data": formatMapString(responseData),
		},
	})

	resp := &callback.CardActionTriggerResponse{
		Toast: &callback.Toast{
			Type:    "success",
			Content: "已收到，正在处理...",
		},
	}
	if submittedCardResponse != nil {
		resp.Card = submittedCardResponse
	}
	return resp, nil
}

// getExpectedInteractions returns the expected interaction types for a card.
func (f *FeishuChannel) getExpectedInteractions(cardID string) []string {
	if f.cardBuilder == nil {
		return nil
	}
	return f.cardBuilder.GetExpectedInteractions(cardID)
}

// isExpectedInteraction checks if an interaction type is expected for a card.
func (f *FeishuChannel) isExpectedInteraction(expected []string, actionName string) bool {
	if len(expected) == 0 {
		// Default behavior: only handle button and form_submit
		return actionName == "button" || actionName == "form_submit"
	}
	for _, e := range expected {
		if e == actionName {
			return true
		}
	}
	return false
}

// formatMapString 将 map 格式化为字符串（用于 metadata）
func formatMapString(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	data, _ := json.Marshal(m)
	return string(data)
}

// feishuMsg is a common interface for extracting message fields from both
// larkim.EventMessage (WebSocket event) and larkim.Message (API response),
// which have different field names for the same logical data.
type feishuMsg interface {
	GetMessageId() *string
	GetMsgType() string
	GetContent() *string
}

// eventMessageAdapter wraps *larkim.EventMessage to implement feishuMsg.
type eventMessageAdapter struct{ m *larkim.EventMessage }

func (a eventMessageAdapter) GetMessageId() *string { return a.m.MessageId }
func (a eventMessageAdapter) GetMsgType() string {
	if a.m.MessageType != nil {
		return *a.m.MessageType
	}
	return ""
}
func (a eventMessageAdapter) GetContent() *string { return a.m.Content }

// messageAdapter wraps *larkim.Message to implement feishuMsg.
type messageAdapter struct{ m *larkim.Message }

func (a messageAdapter) GetMessageId() *string { return a.m.MessageId }
func (a messageAdapter) GetMsgType() string {
	if a.m.MsgType != nil {
		return *a.m.MsgType
	}
	return ""
}
func (a messageAdapter) GetContent() *string {
	if a.m.Body != nil {
		return a.m.Body.Content
	}
	return nil
}

// parseContent 解析消息内容 (接受 feishuMsg 接口，兼容 EventMessage 和 Message)
func (f *FeishuChannel) parseContent(msg feishuMsg) string {
	content := msg.GetContent()
	if content == nil || *content == "" {
		return ""
	}
	msgType := msg.GetMsgType()

	var contentJSON map[string]any
	if err := json.Unmarshal([]byte(*content), &contentJSON); err != nil {
		return ""
	}
	messageID := ""
	if mid := msg.GetMessageId(); mid != nil {
		messageID = *mid
	}

	switch msgType {
	case "text":
		if text, ok := contentJSON["text"].(string); ok {
			return text
		}
	case "post":
		return f.extractPostText(contentJSON, messageID)
	case "file":
		fileKey, _ := contentJSON["file_key"].(string)
		fileName, _ := contentJSON["file_name"].(string)
		messageID := ""
		if mid := msg.GetMessageId(); mid != nil {
			messageID = *mid
		}
		return fmt.Sprintf(`<file name="%s" file_key="%s" message_id="%s" />`, fileName, fileKey, messageID)
	case "image":
		imageKey, _ := contentJSON["image_key"].(string)
		messageID := ""
		if mid := msg.GetMessageId(); mid != nil {
			messageID = *mid
		}
		// Multimodal vision (P2): download the image bytes by (message_id,
		// image_key), store under view_images, and emit the canonical markdown
		// reference — the same form the web upload path and the view_image tool
		// produce. The LLM resolver turns it into base64 parts when the
		// model's vision switch is on; vision off degrades to a placeholder.
		// Download failure falls back to the legacy image_key tag (the agent
		// can tell the user to re-send; the message itself still flows).
		if ref := f.feishuImageRef(messageID, imageKey); ref != "" {
			return ref
		}
		return fmt.Sprintf(`<image image_key="%s" message_id="%s" />`, imageKey, messageID)
	case "folder":
		// 文件夹
		fileKey, _ := contentJSON["file_key"].(string)
		fileName, _ := contentJSON["file_name"].(string)
		return fmt.Sprintf(`<folder name="%s" file_key="%s" />`, fileName, fileKey)
	case "audio":
		// 音频
		fileKey, _ := contentJSON["file_key"].(string)
		duration, _ := contentJSON["duration"].(float64)
		messageID := ""
		if mid := msg.GetMessageId(); mid != nil {
			messageID = *mid
		}
		return fmt.Sprintf(`<audio file_key="%s" duration="%.0f" message_id="%s" />`, fileKey, duration, messageID)
	case "media":
		// 视频（带封面）
		fileKey, _ := contentJSON["file_key"].(string)
		imageKey, _ := contentJSON["image_key"].(string)
		fileName, _ := contentJSON["file_name"].(string)
		duration, _ := contentJSON["duration"].(float64)
		messageID := ""
		if mid := msg.GetMessageId(); mid != nil {
			messageID = *mid
		}
		return fmt.Sprintf(`<video name="%s" file_key="%s" image_key="%s" duration="%.0f" message_id="%s" />`, fileName, fileKey, imageKey, duration, messageID)
	case "sticker":
		// 表情包
		fileKey, _ := contentJSON["file_key"].(string)
		return fmt.Sprintf(`<sticker file_key="%s" />`, fileKey)
	case "interactive":
		// 卡片消息 - 解析卡片元素
		return f.extractInteractiveContent(contentJSON)
	case "share_chat":
		// 群名片
		chatID, _ := contentJSON["chat_id"].(string)
		return fmt.Sprintf(`[分享群聊: %s]`, chatID)
	case "share_user":
		// 个人名片
		userID, _ := contentJSON["user_id"].(string)
		return fmt.Sprintf(`[分享用户: %s]`, userID)
	// TODO: 其他不常用类型
	// case "hongbao": return "[红包]"
	// case "system": return "[系统消息]"
	// case "location": return "[位置]"
	// case "vote": return "[投票]"
	// case "task": return "[任务]"
	// case "share_calendar_event", "calendar", "general_calendar": return "[日程]"
	// case "video_chat": return "[视频通话]"
	// case "merge_forward": return "[合并转发]"
	default:
		return fmt.Sprintf("[%s]", msgType)
	}
	return ""
}

// extractPostText 提取富文本内容
// Design note: messageId is threaded through parseContent → extractPostText → extractFromLang
// so that embedded images/videos in the post can include message_id in their XML tags.
// This enables the agent to call feishu_download_file with the correct message_id later.
func (f *FeishuChannel) extractPostText(contentJSON map[string]any, messageId string) string {
	// 尝试直接格式
	if result := f.extractFromLang(contentJSON, messageId); result != "" {
		return result
	}
	// 尝试本地化格式
	for _, lang := range []string{"zh_cn", "en_us", "ja_jp"} {
		if langContent, ok := contentJSON[lang].(map[string]any); ok {
			if result := f.extractFromLang(langContent, messageId); result != "" {
				return result
			}
		}
	}
	return ""
}

func (f *FeishuChannel) extractFromLang(langContent map[string]any, messageId string) string {
	var parts []string
	if title, ok := langContent["title"].(string); ok && title != "" {
		parts = append(parts, title)
	}
	if blocks, ok := langContent["content"].([]any); ok {
		for _, block := range blocks {
			elements, ok := block.([]any)
			if !ok {
				continue
			}
			for _, elem := range elements {
				elemMap, ok := elem.(map[string]any)
				if !ok {
					continue
				}
				tag, _ := elemMap["tag"].(string)
				switch tag {
				case "text", "a":
					if text, ok := elemMap["text"].(string); ok {
						parts = append(parts, text)
					}
				case "at":
					if name, ok := elemMap["user_name"].(string); ok {
						parts = append(parts, "@"+name)
					}
				case "img":
					if imageKey, ok := elemMap["image_key"].(string); ok {
						// Multimodal vision (P2): rich-text images download + canonical
						// markdown reference, same as plain image messages. Failure
						// degrades to the legacy tag.
						if ref := f.feishuImageRef(messageId, imageKey); ref != "" {
							parts = append(parts, ref)
						} else {
							parts = append(parts, fmt.Sprintf("<image image_key=\"%s\" message_id=\"%s\" />", imageKey, messageId))
						}
					}
				case "code_block":
					// 代码块 - 重点支持
					language, _ := elemMap["language"].(string)
					code, _ := elemMap["text"].(string)
					if code != "" {
						parts = append(parts, fmt.Sprintf("```%s\n%s\n```", language, code))
					}
				case "emotion":
					// 表情
					if emojiType, ok := elemMap["emoji_type"].(string); ok {
						parts = append(parts, fmt.Sprintf("[表情: %s]", emojiType))
					}
				case "hr":
					// 分割线
					parts = append(parts, "---")
				case "media":
					// 视频
					fileKey, _ := elemMap["file_key"].(string)
					imageKey, _ := elemMap["image_key"].(string)
					if fileKey != "" {
						parts = append(parts, fmt.Sprintf("<video file_key=\"%s\" image_key=\"%s\" message_id=\"%s\" />", fileKey, imageKey, messageId))
					}
				case "folder":
					// 文件夹
					fileKey, _ := elemMap["file_key"].(string)
					fileName, _ := elemMap["file_name"].(string)
					if fileKey != "" {
						parts = append(parts, fmt.Sprintf("<folder name=\"%s\" file_key=\"%s\" />", fileName, fileKey))
					}
				// TODO: 其他不常用类型
				// case "button": parts = append(parts, "[按钮]")
				// case "note": parts = append(parts, "[备注]")
				// case "select_static": parts = append(parts, "[下拉选择]")
				// case "date_picker": parts = append(parts, "[日期选择]")
				// case "overflow": parts = append(parts, "[更多选项]")
				// case "video_chat": parts = append(parts, "[视频通话]")
				// case "location": parts = append(parts, "[位置]")
				default:
					// 其他未处理的元素类型，记录但不阻塞
					if tag != "" {
						parts = append(parts, fmt.Sprintf("[%s]", tag))
					}
				}
			}
		}
	}
	return strings.Join(parts, " ")
}

// extractTextValue 从飞书卡片字段中提取文本内容，兼容 schema 1.0（字符串）和 2.0（对象）两种格式。
func extractTextValue(v any) string {
	if obj, ok := v.(map[string]any); ok {
		if content, ok := obj["content"].(string); ok {
			return content
		}
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// extractInteractiveContent 解析卡片消息内容
// 支持 schema 1.0（elements 为数组的数组）和 schema 2.0（body.elements 为对象的扁平数组）
func (f *FeishuChannel) extractInteractiveContent(contentJSON map[string]any) string {
	var parts []string

	// 解析标题 — schema 1.0: {"title": "string"} 或 schema 2.0: {"header": {"title": {"content": "string"}}}
	// 两套 schema 不会同时出现，用 else if 互斥避免畸形消息导致重复前缀
	if title, ok := contentJSON["title"].(string); ok && title != "" {
		parts = append(parts, "[卡片: "+title+"]")
	} else if header, ok := contentJSON["header"].(map[string]any); ok {
		if title, ok := header["title"].(map[string]any); ok {
			if content, ok := title["content"].(string); ok && content != "" {
				parts = append(parts, "[卡片: "+content+"]")
			}
		}
	}

	// 收集元素列表
	var rawElements []any

	// schema 2.0: body.elements 是扁平的对象数组
	if body, ok := contentJSON["body"].(map[string]any); ok {
		if elements, ok := body["elements"].([]any); ok {
			rawElements = elements
		}
	}

	// schema 1.0: elements 是数组的数组（每个子数组是一个 block）
	if rawElements == nil {
		if elements, ok := contentJSON["elements"].([]any); ok {
			for _, block := range elements {
				if blockElems, ok := block.([]any); ok {
					rawElements = append(rawElements, blockElems...)
				} else if elemMap, ok := block.(map[string]any); ok {
					// 1.0 有时也是扁平数组
					rawElements = append(rawElements, elemMap)
				}
			}
		}
	}

	// 解析每个元素
	for _, elem := range rawElements {
		elemMap, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		tag, _ := elemMap["tag"].(string)
		switch tag {
		case "markdown":
			// schema 2.0 markdown 元素
			if content, ok := elemMap["content"].(string); ok {
				parts = append(parts, content)
			}
		case "text":
			if text, ok := elemMap["text"].(string); ok {
				parts = append(parts, text)
			}
		case "a":
			if text, ok := elemMap["text"].(string); ok {
				href, _ := elemMap["href"].(string)
				parts = append(parts, fmt.Sprintf("%s (%s)", text, href))
			}
		case "at":
			if userID, ok := elemMap["user_id"].(string); ok {
				parts = append(parts, fmt.Sprintf("@%s", userID))
			}
		case "img":
			if imageKey, ok := elemMap["image_key"].(string); ok {
				parts = append(parts, fmt.Sprintf("<image image_key=\"%s\" />", imageKey))
			}
		case "button":
			// schema 2.0: {"text": {"tag": "plain_text", "content": "确定"}}
			// schema 1.0: {"text": "确定"}
			if text := extractTextValue(elemMap["text"]); text != "" {
				btnType, _ := elemMap["type"].(string)
				parts = append(parts, fmt.Sprintf("[按钮: %s (%s)]", text, btnType))
			}
		case "hr":
			parts = append(parts, "---")
		case "note":
			if noteElems, ok := elemMap["elements"].([]any); ok {
				var noteParts []string
				for _, ne := range noteElems {
					if neMap, ok := ne.(map[string]any); ok {
						if neTag, _ := neMap["tag"].(string); neTag == "img" {
							if ik, ok := neMap["image_key"].(string); ok {
								noteParts = append(noteParts, fmt.Sprintf("<image image_key=\"%s\" />", ik))
							}
						} else if neText, ok := neMap["text"].(string); ok {
							noteParts = append(noteParts, neText)
						}
					}
				}
				if len(noteParts) > 0 {
					parts = append(parts, "[备注: "+strings.Join(noteParts, " ")+"]")
				}
			}
		case "select_static", "multi_select_static":
			if placeholder := extractTextValue(elemMap["placeholder"]); placeholder != "" {
				parts = append(parts, fmt.Sprintf("[下拉选择: %s]", placeholder))
			}
		case "date_picker":
			if placeholder := extractTextValue(elemMap["placeholder"]); placeholder != "" {
				parts = append(parts, fmt.Sprintf("[日期选择: %s]", placeholder))
			}
		case "overflow":
			parts = append(parts, "[更多选项]")
		default:
			// 未知元素类型，记录但不阻塞
			if tag != "" {
				parts = append(parts, fmt.Sprintf("[%s]", tag))
			}
		}
	}

	if len(parts) == 0 {
		return "[卡片消息]"
	}
	return strings.Join(parts, " ")
}

// mdImageRe 匹配 markdown 图片语法 ![alt](path)
var mdImageRe = regexp.MustCompile(`!\[([^\]]*)\]\(([^)]+)\)`)

// replaceLocalImages 扫描 markdown 中的本地图片引用，上传后替换为飞书 image_key
func (f *FeishuChannel) replaceLocalImages(content string) string {
	return mdImageRe.ReplaceAllStringFunc(content, func(match string) string {
		subs := mdImageRe.FindStringSubmatch(match)
		if len(subs) < 3 {
			return match
		}
		imgPath := subs[2]

		// 跳过 URL（http/https）和已经是 image_key 的（img_ 前缀）
		if strings.HasPrefix(imgPath, "http://") || strings.HasPrefix(imgPath, "https://") || strings.HasPrefix(imgPath, "img_") {
			return match
		}

		// 检查文件是否是图片类型
		ext := strings.ToLower(filepath.Ext(imgPath))
		if !imageExtensions[ext] {
			return match
		}

		// 安全校验：解析 symlink，限制合法目录、拦截敏感路径并限制体积
		safePath, err := validateLocalUploadPath(imgPath, "", maxFeishuLocalImageSize)
		if err != nil {
			log.WithError(err).WithField("path", imgPath).Warn("Blocked or skipped local image upload, keeping original markdown")
			return match
		}

		// 上传图片
		imageKey, err := f.uploadImage(safePath)
		if err != nil {
			log.WithError(err).WithField("path", safePath).Warn("Failed to upload local image, keeping original markdown")
			return match
		}

		log.WithFields(log.Fields{
			"path":      safePath,
			"image_key": imageKey,
		}).Debug("Replaced local image with image_key")

		// 替换为飞书 image_key 格式
		return fmt.Sprintf("![%s](%s)", subs[1], imageKey)
	})
}

// buildCard 构建飞书消息卡片（JSON 2.0 结构，启用 update_multi 以支持 Patch 更新）
func (f *FeishuChannel) buildCard(content string) map[string]any {
	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{
			"wide_screen_mode": true,
			"update_multi":     true,
		},
		"body": map[string]any{
			"elements": []map[string]any{
				{
					"tag":        "markdown",
					"content":    content,
					"text_align": "left",
					"text_size":  "normal",
				},
			},
		},
	}
}

func (f *FeishuChannel) getHistoryMsgById(currentMsgEV *larkim.P2MessageReceiveV1Data) *larkim.Message {
	currentMsg := currentMsgEV.Message
	if currentMsg == nil {
		return nil
	}

	// 当前消息没有 ParentId，无需查找历史引用
	if currentMsg.ParentId == nil || *currentMsg.ParentId == "" {
		return nil
	}

	// 使用 SDK 的 GetMessage，传 card_msg_content_type=user_card_content
	// 获取原始卡片 JSON。不传此参数时飞书 API 对 schema 2.0 卡片返回降级内容（截图+升级提示）。
	req := larkim.NewGetMessageReqBuilder().
		MessageId(*currentMsg.ParentId).
		UserIdType(`open_id`).
		CardMsgContentType(`user_card_content`).
		Build()

	resp, err := f.client.Im.Message.Get(context.Background(), req)
	if err != nil {
		log.WithError(err).WithField("parent_id", *currentMsg.ParentId).Warn("Failed to get parent message")
		return nil
	}
	if !resp.Success() {
		log.WithFields(log.Fields{
			"parent_id": *currentMsg.ParentId,
			"code":      resp.Code,
			"msg":       resp.Msg,
		}).Warn("Failed to get parent message from API")
		return nil
	}
	if resp.Data == nil || len(resp.Data.Items) == 0 {
		log.WithField("parent_id", *currentMsg.ParentId).Warn("Parent message not found in response")
		return nil
	}
	return resp.Data.Items[0]
}

// handleAdminCommand handles admin-only commands (e.g., !webadd).
// Returns true if the message was an admin command and was handled.
func (f *FeishuChannel) handleAdminCommand(content, replyTo, senderID, messageID string) bool {
	content = strings.TrimSpace(content)
	if !strings.HasPrefix(content, "!") {
		return false
	}

	// Only admin can run these commands
	if f.adminChatID == "" || replyTo != f.adminChatID {
		return false
	}

	// Parse command: !webadd <username>
	parts := strings.Fields(content)
	cmd := strings.ToLower(parts[0])

	switch cmd {
	case "!webadd":
		if len(parts) < 2 {
			f.sendTextReply(replyTo, messageID, "⚠️ 用法: !webadd <用户名>")
			return true
		}
		username := parts[1]
		if f.webDB == nil {
			f.sendTextReply(replyTo, messageID, "❌ Web 用户数据库未配置")
			return true
		}
		createdName, password, err := web.CreateWebUser(f.webDB, username)
		if err != nil {
			f.sendTextReply(replyTo, messageID, fmt.Sprintf("❌ 创建用户失败: %s", err))
			return true
		}
		msg := fmt.Sprintf("✅ Web 用户创建成功\n用户名: %s\n密码: %s\n\n⚠️ 请妥善保管密码，此消息仅发送一次", createdName, password)
		f.sendTextReply(replyTo, messageID, msg)
		return true
	}

	return false
}

// sendTextReply sends a plain text reply message via Feishu.
func (f *FeishuChannel) sendTextReply(chatID, parentID, text string) {
	if f.client == nil {
		return
	}
	contentJSON, _ := json.Marshal(map[string]string{"text": text})

	var err error
	if parentID != "" {
		// Reply to a specific message
		req := larkim.NewReplyMessageReqBuilder().
			MessageId(parentID).
			Body(larkim.NewReplyMessageReqBodyBuilder().
				MsgType("text").
				Content(string(contentJSON)).
				Build()).
			Build()
		_, err = f.client.Im.Message.Reply(context.Background(), req)
	} else {
		// Send new message
		req := larkim.NewCreateMessageReqBuilder().
			ReceiveIdType("chat_id").
			Body(larkim.NewCreateMessageReqBodyBuilder().
				ReceiveId(chatID).
				MsgType("text").
				Content(string(contentJSON)).
				Build()).
			Build()
		_, err = f.client.Im.Message.Create(context.Background(), req)
	}

	if err != nil {
		log.WithError(err).WithField("chat_id", chatID).Warn("Feishu: failed to send text reply")
	}
}

// isDuplicate 检查消息是否重复。
//
// ⚠️ AT-MOST-ONCE semantics: this both CHECKS and MARKS the messageID as
// processed in a single call — the caller marks the message *before* handling
// it. A handler failure after isDuplicate returns false means the message is
// permanently dropped (never redelivered). This is a deliberate trade-off
// against Feishu's at-least-once webhook redelivery: replaying a user message
// would spawn duplicate agent turns, which is worse than a rare lost message.
// See the call site in onMessage for the full rationale.
func (f *FeishuChannel) isDuplicate(messageID string) bool {
	f.processedMu.Lock()
	defer f.processedMu.Unlock()

	if _, exists := f.processedIDs[messageID]; exists {
		return true
	}

	f.processedIDs[messageID] = struct{}{}
	f.processedOrder = append(f.processedOrder, messageID)

	// 清理过期缓存
	for len(f.processedOrder) > f.maxProcessed {
		oldest := f.processedOrder[0]
		f.processedOrder = f.processedOrder[1:]
		delete(f.processedIDs, oldest)
	}
	// 防止底层数组无限增长：当容量超过阈值时收缩
	if cap(f.processedOrder) > f.maxProcessed*10 {
		trimmed := make([]string, len(f.processedOrder))
		copy(trimmed, f.processedOrder)
		f.processedOrder = trimmed
	}
	return false
}

// truncateForLog returns a truncated copy of s with max length n runes.
func truncateForLog(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

// isAllowed 检查用户是否有权限
func (f *FeishuChannel) isAllowed(senderID string) bool {
	if len(f.config.AllowFrom) == 0 {
		return true
	}
	for _, allowed := range f.config.AllowFrom {
		if allowed == senderID {
			return true
		}
	}
	return false
}

// mdTableSepRe 匹配 markdown 表格的分隔行（如 |---|---|）
var mdTableSepRe = regexp.MustCompile(`^\|[\s:]*-+[\s:]*(\|[\s:]*-+[\s:]*)+\|?\s*$`)

// limitMarkdownTables 限制 markdown 内容中的表格数量。
// 超出 maxTables 的表格会被转成代码块（保留可读性但不触发飞书 table 渲染）。
//
// 表格检测逻辑：
//   - 以 separator 行（|---|---|）作为表格起始标记
//   - separator 前紧邻的 pipe 行（|）视为 header 行
//   - 表格以 separator 开头（无 header）是合法的 markdown 边界情况，
//     此时 header 行包裹逻辑被自然跳过（prev 不是 pipe 行）
func limitMarkdownTables(content string, maxTables int) string {
	lines := strings.Split(content, "\n")
	tableCount := 0
	inTable := false
	inExcessTable := false
	var result []string

	for _, line := range lines {
		isTableLine := strings.HasPrefix(strings.TrimSpace(line), "|") && strings.Contains(line, "|")
		isSepLine := isTableLine && mdTableSepRe.MatchString(strings.TrimSpace(line))

		if !inTable && isSepLine {
			// 进入新表格：分隔行之前的 header 行也属于这个表格
			tableCount++
			inTable = true
			inExcessTable = tableCount > maxTables

			if inExcessTable {
				// 把已写入的 header 行（上一行）也转成代码块内容
				if len(result) > 0 {
					prev := result[len(result)-1]
					if strings.HasPrefix(strings.TrimSpace(prev), "|") {
						result[len(result)-1] = "```"
						result = append(result, prev)
					} else {
						result = append(result, "```")
					}
				} else {
					result = append(result, "```")
				}
				result = append(result, line)
				continue
			}
		}

		if inTable && !isTableLine {
			// 离开表格
			if inExcessTable {
				result = append(result, "```")
			}
			inTable = false
			inExcessTable = false
		}

		result = append(result, line)
	}

	// 文件末尾仍在超限表格中，关闭代码块
	if inExcessTable {
		result = append(result, "```")
	}

	return strings.Join(result, "\n")
}

// --- ch.SettingsCapability implementation ---

// feishuSettingsSchema returns the settings definitions for Feishu channel.
func feishuSettingsSchema() []ch.SettingDefinition {
	loc := ch.GetLocale(ch.CurrentLocaleLang())
	base := append([]ch.SettingDefinition(nil), loc.SettingsSchema...)
	base = append(base, ch.SettingDefinition{
		Key:         "sandbox_cleanup",
		Label:       "沙箱持久化",
		Description: "将当前沙箱文件系统变更保存为镜像（export+import）。执行期间会阻塞你的所有请求。",
		Type:        ch.SettingTypeToggle,
		Category:    "沙箱",
	})
	return base
}

// SettingsSchema returns the settings definitions for Feishu channel.
func (f *FeishuChannel) SettingsSchema() []ch.SettingDefinition {
	return feishuSettingsSchema()
}

// HandleSettingSubmit parses a card callback JSON and returns key-value pairs.
func (f *FeishuChannel) HandleSettingSubmit(ctx context.Context, rawInput string) (map[string]string, error) {
	// Defensive: reject empty input
	rawInput = strings.TrimSpace(rawInput)
	if rawInput == "" {
		return nil, fmt.Errorf("empty settings input")
	}

	result := make(map[string]string)

	// Try parsing as JSON (from card callback)
	var data map[string]any
	if err := json.Unmarshal([]byte(rawInput), &data); err == nil {
		// Defensive: check for empty JSON object
		if len(data) == 0 {
			return nil, fmt.Errorf("empty JSON object in settings input")
		}

		// Extract form values from card callback
		for key, value := range data {
			if key == "card_id" || key == "" {
				continue
			}
			switch v := value.(type) {
			case string:
				result[key] = v
			case bool:
				result[key] = strconv.FormatBool(v)
			case float64:
				// Avoid scientific notation for whole numbers
				if v == float64(int64(v)) {
					result[key] = strconv.FormatInt(int64(v), 10)
				} else {
					result[key] = strconv.FormatFloat(v, 'f', -1, 64)
				}
			case nil:
				// Skip nil values
			default:
				// For other types (arrays, nested objects), marshal to string
				if b, err := json.Marshal(v); err == nil {
					result[key] = string(b)
				}
			}
		}
		if len(result) > 0 {
			return result, nil
		}
		// JSON parsed but no valid keys found — fall through to text parsing
	}

	// Fallback: parse as "key=value" text format
	for _, line := range strings.Split(rawInput, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 {
			key := strings.TrimSpace(parts[0])
			value := strings.TrimSpace(parts[1])
			if key != "" {
				result[key] = value
			}
		}
	}

	if len(result) == 0 {
		return nil, fmt.Errorf("no valid settings found in input: %q", rawInput)
	}
	return result, nil
}

// --- ch.UIBuilder implementation ---

// BuildSettingsUI builds a Feishu card for settings display.
func (f *FeishuChannel) BuildSettingsUI(ctx context.Context, schema []ch.SettingDefinition, currentValues map[string]string) string {
	var sb strings.Builder
	sb.WriteString("## ⚙️ 设置\n\n")

	// Group by category
	categories := make(map[string][]ch.SettingDefinition)
	for _, def := range schema {
		cat := def.Category
		if cat == "" {
			cat = "通用"
		}
		categories[cat] = append(categories[cat], def)
	}

	for cat, defs := range categories {
		fmt.Fprintf(&sb, "### %s\n\n", cat)
		for _, def := range defs {
			currentValue := ""
			if currentValues != nil {
				if v, ok := currentValues[def.Key]; ok {
					currentValue = v
				}
			}
			if currentValue == "" {
				currentValue = def.DefaultValue
			}

			fmt.Fprintf(&sb, "**%s**：`%s`\n", def.Label, currentValue)
			if def.Description != "" {
				fmt.Fprintf(&sb, "%s\n", def.Description)
			}
			if def.Type == ch.SettingTypeSelect && len(def.Options) > 0 {
				sb.WriteString("可选：")
				for i, opt := range def.Options {
					if i > 0 {
						sb.WriteString(" / ")
					}
					marker := "  "
					if opt.Value == currentValue {
						marker = "✓ "
					}
					fmt.Fprintf(&sb, "%s%s", marker, opt.Label)
				}
				sb.WriteString("\n")
			}
			sb.WriteString("\n")
		}
	}

	sb.WriteString("---\n使用 `/settings set <key> <value>` 修改设置\n")
	return sb.String()
}

// --- Menu UI methods ---

// BuildMainMenuUI builds a main menu card for Feishu.
func (f *FeishuChannel) BuildMainMenuUI(ctx context.Context, senderID string) string {
	var sb strings.Builder
	sb.WriteString("## 🏠 主菜单\n\n")
	sb.WriteString("欢迎使用 xbot！请选择功能：\n\n")
	sb.WriteString("- ⚙️ `/settings` — 个人设置\n")
	return sb.String()
}

// cotReceiveID 返回**平台可接受**的会话标识：优先用入站事件记录的真实 chat_id
// （`oc_…`），无记录时回落到渠道会话键。
//
// ⚠️ 渠道的会话键是合成 id（形如 `chat_…`）：飞书会同时拒收为 open_id 与 chat_id
// （见本包 214 行注释 —— 卡片路径当年正因此改为 reply 到入站 message_id）。
// 原生 CoT 的建卡接口只接受 receive_id ⇒ 必须用真实 chat_id，否则报
// code=10001 invalid receive_id，思考过程整段丢失（用户报告「完全看不到中间进度」）。
// closeCoTRunReporting 收尾并报告**本轮是否用过原生 CoT**（决定最终答复以
// 「普通消息」还是「卡片」发出 —— dsh-lark 的同款分叉：CoT 模式答案是普通消息）。
func (f *FeishuChannel) closeCoTRunReporting(chatID, errMsg string) bool {
	if f.cotRenderers == nil {
		return false
	}
	f.cotMu.Lock()
	r := f.cotRenderers[chatID]
	delete(f.cotRenderers, chatID)
	f.cotMu.Unlock()
	if r == nil {
		return false
	}
	r.close(errMsg)
	return true
}

// handleCoTStopAction 拦截飞书原生 CoT（思考过程）的「停止生成」按钮（2026-09-23）。
//
// 平台契约：用户点 CoT 消息上的「停止生成」时，飞书发 card.action.trigger 回调，
// action.tag == "cot_stop"（value 带 cot_id/message_id）。此前该回调落到通用卡片
// 路径被当 unknown tag 丢弃 —— 按钮完全无效（用户报告「中止按钮没处理」）。
//
// 停止 = ① 收尾思考过程（RUN_ERROR，后续写入丢弃）；② 取消 agent turn（发 /cancel，
// 与 AskUser cancel 同模式 —— cancel 按 channel:chatID 路由到正在跑的 turn）。
// 匹配：优先 value.cot_id（精确），否则按回调 open_chat_id（与 cot.chatID 同源）。
func (f *FeishuChannel) handleCoTStopAction(action *callback.CallBackAction, chatID, senderID string) (*callback.CardActionTriggerResponse, bool) {
	if action == nil || action.Tag != "cot_stop" {
		return nil, false
	}

	// value 里可能带 cot_id（平台回传，精确匹配）；miss 时按回调 chatID 匹配。
	cotID := ""
	if action.Value != nil {
		if id, ok := action.Value["cot_id"].(string); ok {
			cotID = id
		}
	}

	f.cotMu.Lock()
	var r *feishuCoTRenderer
	for _, cand := range f.cotRenderers {
		if cand != nil && cand.matchesCoTStop(cotID, chatID) {
			r = cand
			break
		}
	}
	f.cotMu.Unlock()

	if r == nil {
		// 没有活跃的思考过程（已结束/已停止）——按钮点了也没东西可停。
		log.WithFields(log.Fields{"chat_id": chatID, "cot_id": cotID}).
			Info("Feishu: CoT stop clicked but no active run")
		return &callback.CardActionTriggerResponse{
			Toast: &callback.Toast{Type: "info", Content: "没有正在进行的生成"},
		}, true
	}

	// ① 收尾思考过程（RUN_ERROR + 后续写入丢弃）。
	r.stop()

	// ② 取消 agent turn（与 AskUser cancel 同模式：/cancel 按 channel:chatID 路由）。
	// r.chatID 是渠道会话键（cotRenderers 的 key），与消息路由同源。
	f.sendInbound(context.Background(), bus.InboundMessage{
		Channel:   "feishu",
		SenderID:  senderID,
		ChatID:    r.chatID,
		ChatType:  "p2p",
		Content:   "/cancel",
		Time:      time.Now(),
		RequestID: log.NewRequestID(),
		From:      bus.NewIMAddress("feishu", senderID),
		To:        bus.NewIMAddress("feishu", r.chatID),
	})

	log.WithFields(log.Fields{"chat_id": r.chatID, "sender_id": senderID, "cot_id": cotID}).
		Info("Feishu: CoT stop — run cancelled via 停止生成 button")
	return &callback.CardActionTriggerResponse{
		Toast: &callback.Toast{Type: "success", Content: "已停止生成"},
	}, true
}

func (f *FeishuChannel) cotReceiveID(key string) string {
	f.realChatIDsMu.Lock()
	real := f.realChatIDs[key]
	f.realChatIDsMu.Unlock()
	if real != "" {
		return real
	}
	return key
}
