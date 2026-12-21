package serverapp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"xbot/internal/sessionaddr"

	"xbot/agent"
	"xbot/bus"
	"xbot/channel"
	"xbot/channel/web"
	"xbot/config"
	"xbot/internal/selfupdate"
	llm_pkg "xbot/llm"
	log "xbot/logger"
	"xbot/plugin"
	"xbot/protocol"
	"xbot/registry"
	"xbot/session"
	"xbot/storage"
	"xbot/storage/common"
	"xbot/tools"

	"github.com/google/uuid"
)

// rpcContext holds shared dependencies for RPC handlers.
// It is created once at server startup and reused for every request.
// Per-request identity (authSenderID, bizID) is passed via context.Context,
// NOT stored here — this avoids rebuilding the entire table per request.
// RPCContext holds shared dependencies for RPC handler construction.
// Exported so that CLI local mode can construct it via BuildRPCTable.
type RPCContext struct {
	Cfg    *config.Config
	Ag     *agent.Agent
	Disp   *channel.Dispatcher
	MsgBus *bus.MessageBus

	// reconfigureFn is called after a channel config change (server-side only).
	reconfigureFn func(channel string)

	// pluginWidgetsMu serializes plugin_widgets RPC calls so concurrent
	// sessions don't race on the shared PluginContext.workingDir.
	pluginWidgetsMu sync.Mutex
}

// webAuthStore returns the backend-agnostic web-user store (SQLite or PG),
// sourced from the agent's storage layer (Config() embeds WebAuthStore).
func (h *RPCContext) webAuthStore() storage.WebAuthStore {
	return h.Ag.MultiSession().Store().Config()
}

// broadcastPluginEnablement 向所有 web 客户端广播插件启用/禁用事件，实现热加载。
// 禁用 → web_plugin_deactivate（前端 runtime.deactivate 移除视图）；
// 启用 → web_plugin_init（前端 runtime.activate 注册视图）。
func (h *RPCContext) broadcastPluginEnablement(pluginID string, enabled bool) {
	if h.Disp == nil {
		log.Warnf("broadcastPluginEnablement: Disp is nil, cannot broadcast %s", pluginID)
		return
	}
	ch, ok := h.Disp.GetChannel("web")
	if !ok {
		log.Warnf("broadcastPluginEnablement: web channel not found, cannot broadcast %s", pluginID)
		return
	}
	wc, ok := ch.(interface{ Hub() *web.Hub })
	if !ok || wc.Hub() == nil {
		log.Warnf("broadcastPluginEnablement: web channel has no Hub, cannot broadcast %s", pluginID)
		return
	}
	msgType := protocol.MsgTypeWebPluginDeactivate
	content := fmt.Sprintf(`{"plugin_id":%q}`, pluginID)
	if enabled {
		msgType = protocol.MsgTypeWebPluginInit
		pm := h.Ag.PluginManager()
		if pm == nil {
			log.Warnf("broadcastPluginEnablement: PluginManager nil, cannot broadcast %s", pluginID)
			return
		}
		for _, e := range pm.ListPlugins() {
			if e.Manifest.ID != pluginID || e.Manifest.Web == nil || e.Manifest.Web.Entry == "" {
				continue
			}
			moduleURL := fmt.Sprintf("/plugins/%s/web/%s", e.Manifest.ID, strings.TrimPrefix(e.Manifest.Web.Entry, "/"))
			decl := struct {
				ID          string          `json:"id"`
				Name        string          `json:"name"`
				Version     string          `json:"version"`
				Permissions []string        `json:"permissions"`
				Entry       string          `json:"entry"`
				ModuleURL   string          `json:"module_url"`
				Contributes json.RawMessage `json:"contributes,omitempty"`
			}{
				ID:          e.Manifest.ID,
				Name:        e.Manifest.Name,
				Version:     e.Manifest.Version,
				Permissions: e.Manifest.Permissions,
				Entry:       e.Manifest.Web.Entry,
				ModuleURL:   moduleURL,
				Contributes: e.Manifest.Web.Contributes,
			}
			b, err := json.Marshal(decl)
			if err != nil {
				log.WithError(err).Warn("broadcastPluginEnablement: marshal web plugin decl failed")
				return
			}
			content = string(b)
			break
		}
	}
	log.Infof("broadcastPluginEnablement: broadcasting %s msgType=%s to web hub", pluginID, msgType)
	wc.Hub().BroadcastToWeb(protocol.WSMessage{Type: msgType, Content: content})
}

// broadcastPluginConfigChanged 向所有 web 客户端广播插件配置变更，
// 前端插件通过 web_plugin_config_changed 消息触发 onConfigChange（热重载）。
func (h *RPCContext) broadcastPluginConfigChanged(pluginID string, value map[string]any) {
	if h.Disp == nil {
		return
	}
	ch, ok := h.Disp.GetChannel("web")
	if !ok {
		return
	}
	wc, ok := ch.(interface{ Hub() *web.Hub })
	if !ok || wc.Hub() == nil {
		return
	}
	content, err := json.Marshal(map[string]any{"plugin_id": pluginID, "value": value})
	if err != nil {
		log.WithError(err).Warn("broadcastPluginConfigChanged: marshal failed")
		return
	}
	wc.Hub().BroadcastToWeb(protocol.WSMessage{Type: protocol.MsgTypeWebPluginConfigChanged, Content: string(content)})
}

func (h *RPCContext) requireAdmin(next RPCHandler) RPCHandler {
	return func(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
		if !isAdmin(ctx) {
			return nil, fmt.Errorf("admin only")
		}
		return next(ctx, params)
	}
}

// ownOrAdmin checks that the caller owns the complete channel+chatID resource
// or has admin privileges. After the multi-user removal there is a single
// operator: every RPC caller (web password login, local CLI, WS admin) IS the
// operator, so session access is always granted. Channel-level isolation
// remains (a feishu group member never reaches the RPC layer without
// credentials); the canonical-ownership checks that read the dropped
// owner_user_id/user_identities columns are gone.
func (h *RPCContext) ownOrAdmin(ctx context.Context, channel, chatID string) bool {
	return true
}

func (h *RPCContext) resolveOwnedSession(ctx context.Context, channel, chatID, defaultChannel string) (string, string, error) {
	if channel == "" {
		channel = defaultChannel
	}
	if chatID == "" {
		chatID = rpcBizID(ctx)
	}
	return channel, chatID, nil
}

func (h *RPCContext) resolveOwnedHistorySession(ctx context.Context, channel, chatID, defaultChannel string) (string, string, error) {
	if channel == "" {
		channel = defaultChannel
	}
	if chatID == "" {
		chatID = rpcBizID(ctx)
	}
	return channel, chatID, nil
}

// subOwnedByUser reports whether sub is manageable by the caller. After the
// multi-user removal there is a single operator: every subscription belongs
// to them (sender 'cli_user' post-v63 sender collapse).
func (h *RPCContext) subOwnedByUser(ctx context.Context, svc storage.SubscriptionBackend, sub *common.LLMSubscription) bool {
	if isAdmin(ctx) {
		return true
	}
	if sub == nil {
		return false
	}
	subs, err := svc.List(cliSenderID)
	if err != nil {
		return false
	}
	for _, s := range subs {
		if s.ID == sub.ID {
			return true
		}
	}
	return false
}

func (h *RPCContext) requireLLMFactory() error {
	if h.Ag == nil || h.Ag.LLMFactory() == nil {
		return fmt.Errorf("LLM factory not available")
	}
	return nil
}

func (h *RPCContext) requireSubscriptionSvc() (storage.SubscriptionBackend, error) {
	if err := h.requireLLMFactory(); err != nil {
		return nil, err
	}
	svc := h.Ag.LLMFactory().GetSubscriptionSvc()
	if svc == nil {
		return nil, fmt.Errorf("subscription service not available")
	}
	return svc, nil
}

func (h *RPCContext) requireMultiSession() error {
	if h.Ag == nil || h.Ag.MultiSession() == nil {
		return fmt.Errorf("multi-session not available")
	}
	return nil
}

// contextUsage returns the latest exact context snapshot without creating a
// tenant session. The persisted user-message token count is authoritative; the
// tenant token state is only a fallback for sessions without that value.
func (h *RPCContext) contextUsage(ctx context.Context, senderID, channelName, chatID string) (protocol.ContextUsage, error) {
	var usage protocol.ContextUsage
	defaultMaxContext := 0
	if h.Cfg != nil {
		defaultMaxContext = h.Cfg.Agent.MaxContextTokens
	}
	if h.Ag != nil && h.Ag.LLMFactory() != nil {
		usage.SubscriptionID, usage.SubscriptionName, usage.Model, usage.MaxContextTokens =
			h.Ag.LLMFactory().ResolveContextConfig(senderID, chatID, channelName, defaultMaxContext)
	} else {
		usage.MaxContextTokens = defaultMaxContext
	}

	if h.Ag == nil || h.Ag.MultiSession() == nil {
		return usage, nil
	}
	// 后端无关：tenant 解析走 TenantStore，会话 token 走 SessionStore
	// （SQLite 会话库 / PG 共享连接）—— 不再依赖主库 *common.DB，因此 PG 后端同样可用。
	tenantStore := h.Ag.MultiSession().Store().Tenant()
	tenantID, err := tenantStore.GetTenantIDByChannelChatID(channelName, chatID)
	if err != nil {
		return usage, err
	}
	if tenantID == 0 {
		return usage, nil
	}

	sessionSvc, err := h.Ag.MultiSession().SessionServiceFor(tenantID)
	if err != nil {
		return usage, err
	}
	promptTokens, err := sessionSvc.GetLastUserMessageContextTokens(tenantID)
	if err != nil {
		return usage, err
	}
	statePromptTokens, stateCompletionTokens, err := h.Ag.MultiSession().Store().Memory().GetTokenState(ctx, tenantID)
	if err != nil {
		return usage, err
	}
	if promptTokens > 0 {
		usage.PromptTokens = promptTokens
	} else if statePromptTokens > 0 {
		usage.PromptTokens = statePromptTokens
	}
	if statePromptTokens > 0 {
		usage.CompletionTokens = stateCompletionTokens
	}

	usage.Available = usage.PromptTokens > 0
	if usage.Available && usage.MaxContextTokens > 0 {
		percent := float64(usage.PromptTokens) / float64(usage.MaxContextTokens) * 100
		usage.UsagePercent = &percent
	}
	if hist, histErr := sessionSvc.GetAllMessages(tenantID); histErr == nil {
		hydrateAssistantContentFromIterations(hist, func(turnIDs []uint64) (map[uint64][]common.IterationRecord, error) {
			return sessionSvc.GetIterationHistoryByTurns(tenantID, turnIDs)
		})
		sysPrompt, toolDefsJSON := h.Ag.MeasureSystemAndToolDefs(ctx, channelName, chatID, senderID, tenantID)
		liveSystemTokens := estimateTextTokens(sysPrompt) + estimateTextTokens(toolDefsJSON)
		usage.Breakdown = computeContextBreakdown(hist, usage.PromptTokens, liveSystemTokens)
	}
	usage.UpdatedAt = time.Now().UnixMilli()
	return usage, nil
}

// hydrateAssistantContentFromIterations mirrors agent.fillAssistantContentFromIterations:
// in the v55+ data model, final assistant reply text lives in iteration_history rather
// than session_messages.content. Hydrating it here keeps the Assistant bucket accurate.
func hydrateAssistantContentFromIterations(
	msgs []llm_pkg.ChatMessage,
	fetch func([]uint64) (map[uint64][]common.IterationRecord, error),
) {
	if fetch == nil || len(msgs) == 0 {
		return
	}
	finalReply := make(map[int]uint64)
	var turnIDs []uint64
	seen := make(map[uint64]bool)
	for i := range msgs {
		if msgs[i].TurnID == 0 {
			continue
		}
		if i+1 < len(msgs) && msgs[i+1].TurnID == msgs[i].TurnID {
			continue
		}
		m := msgs[i]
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
	recs, err := fetch(turnIDs)
	if err != nil {
		return
	}
	for i, turnID := range finalReply {
		iterRecs := recs[turnID]
		if len(iterRecs) == 0 {
			continue
		}
		last := iterRecs[len(iterRecs)-1]
		if last.Content != "" {
			msgs[i].Content = last.Content
		}
	}
}

// estimateTextTokens approximates LLM token count for a string (CJK ~1.5 tok/rune,
// ASCII/Latin ~0.28 tok/rune). Used only for relative composition ratios, then
// normalized to the authoritative API prompt_tokens total.
func estimateTextTokens(s string) int64 {
	if s == "" {
		return 0
	}
	var cjk, other int64
	for _, r := range s {
		if (r >= 0x2E80 && r <= 0x9FFF) || (r >= 0xAC00 && r <= 0xD7AF) || (r >= 0xF900 && r <= 0xFAFF) {
			cjk++
		} else {
			other++
		}
	}
	est := (cjk*3+1)/2 + (other*28+99)/100
	if est == 0 {
		return 1
	}
	return est
}

// computeContextBreakdown categorizes the active session context into System/ToolDefs,
// User, Assistant, Thinking, and Tools buckets and reconciles their sum proportionally
// with authoritativePromptTokens (never dumping estimation residuals into System).
func computeContextBreakdown(msgs []llm_pkg.ChatMessage, authoritativePromptTokens, liveSystemTokens int64) *protocol.ContextBreakdown {
	var rawSys, rawUser, rawAsst, rawThink, rawTools int64
	if liveSystemTokens > 0 {
		rawSys += liveSystemTokens
	}
	for _, m := range msgs {
		const msgOverhead int64 = 4
		switch m.Role {
		case "system":
			rawSys += estimateTextTokens(m.Content) + msgOverhead
		case "user":
			rawUser += estimateTextTokens(m.Content) + msgOverhead
		case "tool":
			rawTools += estimateTextTokens(m.Content) + estimateTextTokens(m.ToolName) + msgOverhead
		case "assistant":
			if m.Content != "" {
				rawAsst += estimateTextTokens(m.Content) + msgOverhead
			}
			if m.ReasoningContent != "" {
				rawThink += estimateTextTokens(m.ReasoningContent)
			}
			for _, ri := range m.ReasoningItems {
				if ri.Summary != "" {
					rawThink += estimateTextTokens(ri.Summary)
				}
				if ri.Content != "" {
					rawThink += estimateTextTokens(ri.Content)
				}
				if ri.Summary == "" && ri.Content == "" && ri.EncryptedContent != "" {
					// Encrypted reasoning tokens are base64-wrapped; count at ~1/6 len so
					// Responses API thinking isn't invisible in the breakdown.
					rawThink += int64(len(ri.EncryptedContent)/6) + 1
				}
			}
			for _, tc := range m.ToolCalls {
				rawTools += estimateTextTokens(tc.Name) + estimateTextTokens(tc.Arguments) + 8
			}
			if m.ToolArguments != "" {
				rawTools += estimateTextTokens(m.ToolArguments)
			}
		}
	}

	b := &protocol.ContextBreakdown{
		System:       rawSys,
		User:         rawUser,
		Assistant:    rawAsst,
		Thinking:     rawThink,
		Tools:        rawTools,
		MessageCount: len(msgs),
	}

	rawSum := rawSys + rawUser + rawAsst + rawThink + rawTools
	if authoritativePromptTokens <= 0 {
		return b
	}
	if rawSum <= 0 {
		b.System = authoritativePromptTokens
		return b
	}

	// Scale ALL 5 buckets proportionally (both upward when heuristic underestimates
	// code/JSON/images and downward when it overestimates) so estimation residuals
	// never inflate System / Tool Definitions.
	scale := float64(authoritativePromptTokens) / float64(rawSum)
	b.System = int64(float64(rawSys) * scale)
	b.User = int64(float64(rawUser) * scale)
	b.Assistant = int64(float64(rawAsst) * scale)
	b.Thinking = int64(float64(rawThink) * scale)
	b.Tools = int64(float64(rawTools) * scale)
	diff := authoritativePromptTokens - (b.System + b.User + b.Assistant + b.Thinking + b.Tools)
	if diff != 0 {
		// Absorb integer rounding remainder into the largest bucket.
		switch {
		case b.Tools >= b.Assistant && b.Tools >= b.User && b.Tools >= b.System && b.Tools >= b.Thinking:
			b.Tools += diff
		case b.Thinking >= b.Assistant && b.Thinking >= b.User && b.Thinking >= b.System:
			b.Thinking += diff
		case b.Assistant >= b.User && b.Assistant >= b.System:
			b.Assistant += diff
		case b.User >= b.System:
			b.User += diff
		default:
			b.System += diff
		}
	}
	return b
}

// BuildRPCTable constructs the complete RPC dispatch table.
// The table is built once at startup and reused for every request;
// per-request identity is injected via context, so no authSenderID/bizID is needed here.
func BuildRPCTable(cfg *config.Config, ag *agent.Agent, disp *channel.Dispatcher, msgBus *bus.MessageBus, reconfigureFn func(string)) RPCTable {
	h := &RPCContext{Cfg: cfg, Ag: ag, Disp: disp, MsgBus: msgBus, reconfigureFn: reconfigureFn}
	t := make(RPCTable, 70)
	registerSettingsHandlers(t, h)
	registerLLMHandlers(t, h)
	registerSubscriptionHandlers(t, h)
	registerSessionHandlers(t, h)
	registerTaskHandlers(t, h)
	registerAdminHandlers(t, h)
	registerSystemHandlers(t, h)
	registerCommandHandlers(t, h)
	registerPluginHandlers(t, h)
	registerRunnerHandlers(t, h)
	registerSkillHandlers(t, h)
	registerRegistryHandlers(t, h)
	registerGenUIHandlers(t, h)
	registerChannelOpsHandlers(t, h)
	return t
}

func registerGenUIHandlers(t RPCTable, h *RPCContext) {
	// genui_action: user clicked an element with data-action in a generated UI.
	// Routes through injectAsyncMessage → bgnotify pipeline (same as peer messages, cron, etc).
	// Busy: injected as synthetic tool result in current Run.
	// Idle: injected as user message, triggers new turn.
	t["genui_action"] = rpc1(func(ctx context.Context, p struct {
		ChatID   string `json:"chat_id"`
		Action   string `json:"action"`
		Data     string `json:"data"`
		UISource string `json:"ui_source"`
	}) (any, error) {
		if p.Action == "" {
			return nil, fmt.Errorf("action is required")
		}
		content := fmt.Sprintf("🖱️ [UI Action] %s\n\nState: %s", p.Action, p.Data)
		if p.UISource != "" {
			content += fmt.Sprintf("\nUI Source: %s", p.UISource)
		}
		h.Ag.InjectAsyncMessage("web", p.ChatID, "", content, tools.AsyncSourceUIAction)
		return map[string]any{"ok": true}, nil
	})

	// web_ui_action: user interacted with a plugin-contributed web UI component.
	// Routes to the channel plugin that declared the widget (via its transport
	// RPC "web_ui_action"); if no owner is found, falls back to injecting the
	// action into the agent (same as genui_action).
	t["web_ui_action"] = rpc1(func(ctx context.Context, p struct {
		ChatID   string `json:"chat_id"`
		WidgetID string `json:"widget_id"`
		Action   string `json:"action"`
		Data     string `json:"data"`
	}) (any, error) {
		if p.Action == "" {
			return nil, fmt.Errorf("action is required")
		}
		if p.WidgetID == "" {
			return nil, fmt.Errorf("widget_id is required")
		}
		// Route to the owning channel plugin if one declared this widget.
		owner := ""
		if reg := h.Ag.WebUIRegistry(); reg != nil {
			owner, _ = reg.Owner(p.WidgetID)
		}
		if owner != "" {
			payload, err := json.Marshal(map[string]string{
				"widgetId": p.WidgetID,
				"action":   p.Action,
				"data":     p.Data,
				"chatId":   p.ChatID,
			})
			if err == nil {
				if _, callErr := h.Ag.ChannelPluginCall(owner, "web_ui_action", payload); callErr == nil {
					return map[string]any{"ok": true, "routed": owner}, nil
				}
			}
		}
		// Native plugin handler (PluginContext.RegisterWebActionHandler).
		if pm := h.Ag.PluginManager(); pm != nil {
			if handler, found := pm.WebActionHandlerForWidget(p.WidgetID); found {
				if result, err := handler(p.Action, p.Data); err == nil {
					return map[string]any{"ok": true, "routed": "native", "result": result}, nil
				}
			}
		}
		// Fallback: inject into the agent loop.
		content := fmt.Sprintf("🖱️ [Web UI Action] %s (widget: %s)\n\nState: %s", p.Action, p.WidgetID, p.Data)
		h.Ag.InjectAsyncMessage("web", p.ChatID, "", content, tools.AsyncSourceUIAction)
		return map[string]any{"ok": true, "routed": "agent"}, nil
	})
}

func registerCommandHandlers(t RPCTable, h *RPCContext) {
	t[agent.MethodListCommands] = rpc0(func(ctx context.Context) any {
		if h.Ag == nil || h.Ag.Commands() == nil {
			return []agent.CommandInfo{}
		}
		return h.Ag.Commands().CommandList()
	})
	t[agent.MethodListCommandNames] = rpc0(func(ctx context.Context) any {
		if h.Ag == nil {
			return []string{}
		}
		return h.Ag.CommandNames()
	})
}

// ── Context / settings / cwd / max-iterations / concurrency / context-tokens ──

func registerSettingsHandlers(t RPCTable, h *RPCContext) {
	// send_inbound routes an inbound message through the message bus.
	// Used by Client.SendInbound in local mode so CLI never touches msgBus directly.
	t["send_inbound"] = rpc1(func(ctx context.Context, p struct {
		Channel    string            `json:"channel"`
		ChatID     string            `json:"chat_id"`
		Content    string            `json:"content"`
		SenderID   string            `json:"sender_id"`
		SenderName string            `json:"sender_name"`
		ChatType   string            `json:"chat_type"`
		RequestID  string            `json:"request_id"`
		Media      []string          `json:"media,omitempty"`
		Metadata   map[string]string `json:"metadata,omitempty"`
	}) (any, error) {
		msg := bus.InboundMessage{
			Channel:    p.Channel,
			ChatID:     p.ChatID,
			Content:    p.Content,
			SenderID:   p.SenderID,
			SenderName: p.SenderName,
			ChatType:   p.ChatType,
			RequestID:  p.RequestID,
			Media:      p.Media,
			Metadata:   p.Metadata,
		}
		select {
		case h.MsgBus.Inbound <- msg:
			return nil, nil
		default:
			return nil, fmt.Errorf("inbound channel full")
		}
	})
	t["get_context_mode"] = rpc0(func(ctx context.Context) any {
		return h.Ag.GetContextMode()
	})
	t["set_context_mode"] = h.requireAdmin(rpc1void(func(ctx context.Context, p struct {
		Mode string `json:"mode"`
	}) error {
		return h.Ag.SetContextMode(p.Mode)
	}))
	t["set_cwd"] = rpc1void(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
		Dir     string `json:"dir"`
		// Force：显式用户动作（新建会话弹窗等）—— 原样应用传入路径，
		// 不得被既有 cwd / 自动推断值顶掉（2026-09-16 用户要求：
		// 「我传的是什么路径就得是什么路径，而不是给我转换」）。
		Force bool `json:"force"`
	}) error {
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return err
		}
		// SetCWD internally refreshes plugin workDir with correct tenantID
		if p.Force {
			return h.Ag.SetCWDForced(channelName, chatID, p.Dir)
		}
		return h.Ag.SetCWD(channelName, chatID, p.Dir)
	})
	t["get_settings"] = rpc1(func(ctx context.Context, p struct {
		Namespace string `json:"namespace"`
		SenderID  string `json:"sender_id"`
	}) (any, error) {
		if h.Ag.SettingsService() == nil {
			return nil, errSettingsUnavailable
		}
		result, err := h.Ag.SettingsService().GetSettings(p.Namespace, cliSenderID)
		if err != nil {
			return nil, err
		}
		for _, k := range []string{"llm_provider", "llm_api_key", "llm_model", "llm_base_url"} {
			delete(result, k)
		}
		// Never hand raw credentials to a client. Sensitive settings (all search
		// API keys) come back as a placeholder meaning "configured"; write paths
		// ignore it. Also surface config.json fallbacks as "configured" without
		// exposing file secrets.
		maskSensitiveSettings(result, "tavily_api_key", h.Cfg.TavilyAPIKey)
		maskSensitiveSettings(result, "exa_api_key", h.Cfg.Search.ExaAPIKey)
		maskSensitiveSettings(result, "brave_api_key", h.Cfg.Search.BraveAPIKey)
		maskSensitiveSettings(result, "serper_api_key", h.Cfg.Search.SerperAPIKey)
		maskSensitiveSettings(result, "bocha_api_key", h.Cfg.Search.BochaAPIKey)
		if _, ok := result["search_provider"]; !ok && h.Cfg.Search.Provider != "" {
			result["search_provider"] = h.Cfg.Search.Provider
		}
		if _, ok := result["searxng_url"]; !ok && h.Cfg.Search.SearXNGURL != "" {
			result["searxng_url"] = h.Cfg.Search.SearXNGURL
		}
		// Inject config defaults for keys not present in user_settings.
		// This ensures remote CLI clients see the actual runtime values
		// (e.g. max_context_tokens=200000) even when the user never
		// explicitly saved those settings.
		//
		// ⚠️ MaxContextTokens must no longer be blindly written back to config.json
		// (see saveServerConfig). The value here comes from the user's config file
		// and is the intended default.
		if _, ok := result["max_context_tokens"]; !ok {
			// Derive from current subscription's per-model config.
			// Falls back to config.Agent.MaxContextTokens if no subscription.
			if h.Ag.LLMFactory() != nil {
				if mc := h.Ag.LLMFactory().GetEffectiveMaxContext(rpcBizID(ctx), ""); mc > 0 {
					result["max_context_tokens"] = fmt.Sprintf("%d", mc)
				} else {
					result["max_context_tokens"] = fmt.Sprintf("%d", h.Cfg.Agent.MaxContextTokens)
				}
			} else {
				result["max_context_tokens"] = fmt.Sprintf("%d", h.Cfg.Agent.MaxContextTokens)
			}
		}
		// max_concurrency is NOT injected from config.json: its single source is
		// the canonical user_settings row (channel.MaxConcurrencyChannel), which
		// is already in `result` when set. Removing the config fallback is what
		// stops the panel value and the runtime value from diverging.
		if _, ok := result["context_mode"]; !ok {
			result["context_mode"] = h.Cfg.Agent.ContextMode
		}
		if _, ok := result["compression_threshold"]; !ok {
			result["compression_threshold"] = fmt.Sprintf("%g", h.Cfg.Agent.CompressionThreshold)
		}
		// allow_self_compact: DB value wins; config.json is the fallback default
		// (the boot-time registration reads config.json — keep the web switch in
		// sync with the actual startup state when the user never saved a value).
		if _, ok := result["allow_self_compact"]; !ok {
			result["allow_self_compact"] = fmt.Sprintf("%v", h.Cfg.Agent.AllowSelfCompact)
		}
		return result, nil
	})
	t["test_web_search"] = rpc1(func(ctx context.Context, p struct {
		Query      string `json:"query"`
		Provider   string `json:"provider"`
		SearXNGURL string `json:"searxng_url"`
	}) (any, error) {
		cfg := searchConfigFromApp(h.Cfg)
		if h.Ag.SettingsService() != nil {
			if saved, err := h.Ag.SettingsService().GetSettings(channel.TavilyKeyChannel, cliSenderID); err == nil {
				applyIf := func(k string, dst *string) {
					if v := strings.TrimSpace(saved[k]); v != "" {
						*dst = v
					}
				}
				applyIf("search_provider", &cfg.Provider)
				applyIf("searxng_url", &cfg.SearXNGURL)
				applyIf("exa_api_key", &cfg.ExaAPIKey)
				applyIf("brave_api_key", &cfg.BraveAPIKey)
				applyIf("serper_api_key", &cfg.SerperAPIKey)
				applyIf("bocha_api_key", &cfg.BochaAPIKey)
				applyIf("tavily_api_key", &cfg.TavilyAPIKey)
			}
		}
		if v := strings.TrimSpace(p.Provider); v != "" {
			cfg.Provider = v
		}
		if v := strings.TrimSpace(p.SearXNGURL); v != "" {
			cfg.SearXNGURL = v
		}
		probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		tool := tools.NewWebSearchToolWithConfig(cfg)
		resp, err := tool.TestSearch(probeCtx, cfg, p.Query)
		if err != nil {
			return nil, err
		}
		return resp, nil
	})
	t["set_setting"] = rpc1void(func(ctx context.Context, p struct {
		Namespace string `json:"namespace"`
		SenderID  string `json:"sender_id"`
		Key       string `json:"key"`
		Value     string `json:"value"`
	}) error {
		bizID := rpcBizID(ctx)
		switch p.Key {
		case "llm_provider", "llm_api_key", "llm_model", "llm_base_url":
			return nil
		}
		// Masked placeholder means "unchanged" — never persist it over a real
		// credential (the settings UI round-trips every visible value on save).
		if channel.IsSensitiveSettingKey(p.Key) && channel.IsMaskedSettingValue(p.Value) {
			return nil
		}
		// Global-scoped keys (sandbox_mode) are server-level config, not per-user.
		if channel.IsGlobalScopedSettingKey(p.Key) {
			if isAdmin(ctx) {
				applyRuntimeSetting(h.Cfg, h.Ag, bizID, p.Key, p.Value)
			}
			return nil
		}
		// Subscription-scoped keys (max_context_tokens) are stored in the
		// subscription's PerModelConfigs, NOT in user_settings DB.
		if channel.IsSubscriptionScopedSettingKey(p.Key) {
			if isAdmin(ctx) {
				applyRuntimeSetting(h.Cfg, h.Ag, bizID, p.Key, p.Value)
			}
			return nil
		}
		if h.Ag.SettingsService() == nil {
			return errSettingsUnavailable
		}
		// Multi-user removal: one operator — settings are global (the v63
		// migration collapsed every sender row to 'cli_user').
		if err := h.Ag.SettingsService().SetSetting(p.Namespace, cliSenderID, p.Key, p.Value); err != nil {
			return err
		}
		if isAdmin(ctx) {
			applyRuntimeSetting(h.Cfg, h.Ag, bizID, p.Key, p.Value)
		}
		return nil
	})

	// ── Concurrency / context tokens ──
	t["set_max_concurrency"] = h.requireAdmin(rpc1void(func(ctx context.Context, p struct {
		N int `json:"n"`
	}) error {
		h.Ag.SetMaxConcurrency(p.N)
		return nil
	}))
	// 兼容旧客户端：max_iterations 已移除，不再有行为；返回成功而不是 unknown method。
	t["set_max_iterations"] = h.requireAdmin(rpc1void(func(ctx context.Context, p struct {
		N int `json:"n"`
	}) error {
		log.WithField("n", p.N).Warn("set_max_iterations is removed; request ignored")
		return nil
	}))
	t["set_compression_threshold"] = h.requireAdmin(rpc1void(func(ctx context.Context, p struct {
		Threshold float64 `json:"threshold"`
	}) error {
		h.Ag.SetCompressionThreshold(p.Threshold)
		return nil
	}))
}

// ── LLM / model / tier / proxy handlers ──

func registerLLMHandlers(t RPCTable, h *RPCContext) {
	t["get_default_model"] = rpc0(func(ctx context.Context) any {
		bizID := rpcBizID(ctx)
		// Model-subscription integration: returns the (subID, model) PAIR —
		// a bare model name is never handed to the client. Resolution chain:
		// user_default_model (operator row) → ResolveActiveSubModel
		// (tenants → user_default_model → legacy) → GetLLM fallback (deployment
		// defaultLLM, subID empty).
		if svc, serr := h.requireSubscriptionSvc(); serr == nil {
			if udm, uerr := svc.GetUserDefaultModel(cliSenderID); uerr == nil && udm != nil && udm.Model != "" && udm.SubscriptionID != "" {
				return struct {
					SubID string `json:"sub_id"`
					Model string `json:"model"`
				}{udm.SubscriptionID, udm.Model}
			}
		}
		if sub, m, err := h.Ag.LLMFactory().ResolveActiveSubModel(bizID, "", ""); err == nil && sub != nil && m != "" {
			return struct {
				SubID string `json:"sub_id"`
				Model string `json:"model"`
			}{sub.ID, m}
		}
		// Deployment-level fallback (defaultLLM built from cfg.LLM) — no
		// subscription behind it, subID stays empty.
		_, m, _, _, _ := h.Ag.LLMFactory().GetLLM(bizID)
		return struct {
			SubID string `json:"sub_id"`
			Model string `json:"model"`
		}{"", m}
	})
	t["set_user_model"] = rpc1void(func(ctx context.Context, p struct {
		SubID string `json:"sub_id"`
		Model string `json:"model"`
	}) error {
		return h.Ag.SetUserModel(rpcBizID(ctx), p.SubID, p.Model)
	})
	// select_model: model-first per-session selection. Sets (subID, model) for a
	// chat via the ResolveLLM/SelectModel path.
	t["select_model"] = rpc1void(func(ctx context.Context, p struct {
		SubID   string `json:"sub_id"`
		Model   string `json:"model"`
		ChatID  string `json:"chat_id,omitempty"`
		Channel string `json:"channel,omitempty"`
	}) error {
		bizID := rpcBizID(ctx)
		channel := p.Channel
		if channel == "" {
			channel = "cli"
		}
		if p.ChatID == "" {
			return fmt.Errorf("select_model requires a chat_id (use set_default_model for the user-level default)")
		}
		return h.Ag.LLMFactory().SelectModel(bizID, p.ChatID, channel, p.SubID, p.Model)
	})
	// set_default_model: model-first user-level default (subscription, model).
	t["set_default_model"] = rpc1void(func(ctx context.Context, p struct {
		SubID string `json:"sub_id"`
		Model string `json:"model"`
	}) error {
		return h.Ag.LLMFactory().SetUserDefaultModel(rpcBizID(ctx), p.SubID, p.Model)
	})
	// set_model_enabled: toggle a model's enabled flag (model disable feature).
	t["set_model_enabled"] = rpc1void(func(ctx context.Context, p struct {
		SubID   string `json:"sub_id"`
		Model   string `json:"model"`
		Enabled bool   `json:"enabled"`
	}) error {
		return h.Ag.LLMFactory().SetModelEnabled(p.SubID, p.Model, p.Enabled)
	})
	// remove_model: permanently delete a model from subscription_models.
	t["remove_model"] = rpc1void(func(ctx context.Context, p struct {
		SubID string `json:"sub_id"`
		Model string `json:"model"`
	}) error {
		if p.SubID == "" || p.Model == "" {
			return fmt.Errorf("sub_id and model are required")
		}
		svc := h.Ag.LLMFactory().GetSubscriptionSvc()
		if svc == nil {
			return fmt.Errorf("subscription service not available")
		}
		return svc.RemoveModel(p.SubID, p.Model)
	})
	// upsert_model: insert or update a model in subscription_models.
	t["upsert_model"] = rpc1void(func(ctx context.Context, p struct {
		SubID        string `json:"sub_id"`
		Model        string `json:"model"`
		MaxContext   int    `json:"max_context"`
		MaxOutput    int    `json:"max_output"`
		APIType      string `json:"api_type"`
		ThinkingMode string `json:"thinking_mode"`
	}) error {
		if p.SubID == "" || p.Model == "" {
			return fmt.Errorf("sub_id and model are required")
		}
		svc := h.Ag.LLMFactory().GetSubscriptionSvc()
		if svc == nil {
			return fmt.Errorf("subscription service not available")
		}
		return svc.UpsertModel(p.SubID, p.Model, p.MaxContext, p.MaxOutput, p.APIType, p.ThinkingMode)
	})
	// set_subscription_enabled: toggle a subscription's enabled flag (v40). A
	// disabled subscription stops contributing models to the picker.
	t["set_subscription_enabled"] = rpc1void(func(ctx context.Context, p struct {
		SubID   string `json:"sub_id"`
		Enabled bool   `json:"enabled"`
	}) error {
		return h.Ag.LLMFactory().SetSubscriptionEnabled(p.SubID, p.Enabled)
	})
	t["get_user_max_context"] = rpc0(func(ctx context.Context) int { return h.Ag.GetUserMaxContext(rpcBizID(ctx), "", "") })
	t["set_user_max_context"] = rpc1void(func(ctx context.Context, p struct {
		MaxContext int `json:"max_context"`
	}) error {
		return h.Ag.SetUserMaxContext(rpcBizID(ctx), "", "", p.MaxContext)
	})
	t["get_user_max_output_tokens"] = rpc0(func(ctx context.Context) int { return h.Ag.GetUserMaxOutputTokens(rpcBizID(ctx), "", "") })
	t["set_user_max_output_tokens"] = rpc1void(func(ctx context.Context, p struct {
		MaxTokens int `json:"max_tokens"`
	}) error {
		return h.Ag.SetUserMaxOutputTokens(rpcBizID(ctx), "", "", p.MaxTokens)
	})
	t["get_user_thinking_mode"] = rpc0(func(ctx context.Context) string { return h.Ag.GetUserThinkingMode(cliSenderID) })
	t["set_user_thinking_mode"] = rpc1void(func(ctx context.Context, p struct {
		Mode string `json:"mode"`
	}) error {
		return h.Ag.SetUserThinkingMode(cliSenderID, p.Mode)
	})
	// Settings → Tools panel: list every built-in tool with its activation
	// state, and toggle one. Inactive tools are omitted from the LLM tool
	// definitions (never sent in context) and cannot be executed.
	t["get_tools_settings"] = h.requireAdmin(rpc0(func(ctx context.Context) any {
		return map[string]any{"tools": h.Ag.ToolSettings()}
	}))
	t["set_tool_enabled"] = h.requireAdmin(rpc1void(func(ctx context.Context, p struct {
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
	}) error {
		disabled, err := h.Ag.SetToolEnabled(p.Name, p.Enabled)
		if err != nil {
			return err
		}
		// Single persisted representation: config.DisabledTools.
		h.Cfg.DisabledTools = disabled
		return saveServerConfig(h.Cfg)
	}))
	t["get_llm_concurrency"] = rpc0(func(ctx context.Context) int { return h.Ag.GetLLMConcurrency() })
	t["set_llm_concurrency"] = rpc1void(func(ctx context.Context, p struct {
		Personal int `json:"personal"`
	}) error {
		// Single source of truth: the canonical user_settings row
		// (channel.MaxConcurrencyChannel). SetLLMConcurrency writes it, the
		// runtime handler rebuilds the semaphore — do NOT also mirror it into
		// config.json (duplicate definition removed 2026-09-17).
		if err := h.Ag.SetLLMConcurrency(p.Personal); err != nil {
			return err
		}
		if isAdmin(ctx) {
			h.Ag.SetMaxConcurrency(p.Personal)
		}
		return nil
	})
	t["set_default_thinking_mode"] = h.requireAdmin(rpc1void(func(ctx context.Context, p struct {
		Mode string `json:"mode"`
	}) error {
		if h.Ag.LLMFactory() == nil {
			return fmt.Errorf("LLM factory not available")
		}
		h.Ag.LLMFactory().SetDefaultThinkingMode(p.Mode)
		return nil
	}))
	t["list_models"] = rpc0err(func(ctx context.Context) ([]string, error) {
		if h.Ag.LLMFactory() == nil {
			return nil, fmt.Errorf("LLM factory not available")
		}
		client, _, _, _, _ := h.Ag.LLMFactory().GetLLM(rpcBizID(ctx))
		return client.ListModels(), nil
	})
	t["list_all_models"] = rpc0err(func(ctx context.Context) ([]string, error) {
		if h.Ag.LLMFactory() == nil {
			return nil, fmt.Errorf("LLM factory not available")
		}
		models := h.Ag.LLMFactory().ListAllModelsForUser(cliSenderID)
		log.WithField("count", len(models)).Debug("RPC list_all_models")
		return models, nil
	})
	t["list_all_model_entries"] = rpc0err(func(ctx context.Context) ([]protocol.ModelEntry, error) {
		if h.Ag.LLMFactory() == nil {
			return nil, fmt.Errorf("LLM factory not available")
		}
		entries := h.Ag.LLMFactory().ListAllModelEntriesForUser(cliSenderID)
		log.WithField("count", len(entries)).Debug("RPC list_all_model_entries")
		return entries, nil
	})
	t["refresh_model_entries"] = rpc0err(func(ctx context.Context) ([]protocol.ModelEntry, error) {
		if h.Ag.LLMFactory() == nil {
			return nil, fmt.Errorf("LLM factory not available")
		}
		entries := h.Ag.LLMFactory().RefreshModelEntriesForUser(cliSenderID)
		log.WithField("count", len(entries)).Info("RPC refresh_model_entries")
		return entries, nil
	})
	t["clear_proxy_llm"] = rpc0void(func(ctx context.Context) error { h.Ag.ClearProxyLLM(rpcBizID(ctx)); return nil })
	t["set_global_max_tokens"] = h.requireAdmin(rpc1void(func(ctx context.Context, p struct {
		MaxTokens int `json:"max_tokens"`
	}) error {
		if h.Ag.LLMFactory() == nil {
			return fmt.Errorf("LLM factory not available")
		}
		h.Ag.LLMFactory().SetGlobalMaxTokens(p.MaxTokens)
		return nil
	}))
	t["set_model_contexts"] = h.requireAdmin(rpc1void(func(ctx context.Context, p map[string]int) error {
		if h.Ag.LLMFactory() == nil {
			return fmt.Errorf("LLM factory not available")
		}
		h.Ag.LLMFactory().SetModelContexts(p)
		return nil
	}))
	t["set_retry_config"] = h.requireAdmin(rpc1void(func(ctx context.Context, p struct {
		Attempts uint          `json:"attempts"`
		Delay    time.Duration `json:"delay"`
		MaxDelay time.Duration `json:"max_delay"`
		Timeout  time.Duration `json:"timeout"`
	}) error {
		if h.Ag.LLMFactory() == nil {
			return fmt.Errorf("LLM factory not available")
		}
		h.Ag.LLMFactory().SetRetryConfig(llm_pkg.RetryConfig{
			Attempts: p.Attempts,
			Delay:    p.Delay,
			MaxDelay: p.MaxDelay,
			Timeout:  p.Timeout,
		})
		return nil
	}))
	t["apply_runtime_settings"] = h.requireAdmin(rpc1void(func(ctx context.Context, p struct {
		Values map[string]string `json:"values"`
	}) error {
		applyRuntimeSettings(h.Cfg, h.Ag, rpcBizID(ctx), p.Values)
		return nil
	}))
}

// ── Subscription CRUD ──

func registerSubscriptionHandlers(t RPCTable, h *RPCContext) {
	t["list_subscriptions"] = rpc0err(h.listSubscriptions)
	t["get_default_subscription"] = rpc0err(h.getDefaultSubscription)
	t["get_session_subscription"] = rpc1(func(ctx context.Context, p struct {
		ChatID  string `json:"chat_id"`
		Channel string `json:"channel,omitempty"`
	}) (any, error) {
		bizID := rpcBizID(ctx)
		channel := p.Channel
		if channel == "" {
			channel = "cli"
		}
		// Read from tenants table (persistent backend source of truth) through the
		// backend-agnostic TenantStore — works on SQLite and PG alike.
		if h.Ag.MultiSession() != nil && h.Ag.MultiSession().Store() != nil {
			subID, model, _ := h.Ag.MultiSession().Store().Tenant().GetTenantSubscription(channel, p.ChatID)
			if subID != "" {
				return map[string]string{"subscription_id": subID, "model": model}, nil
			}
		}
		// Fallback: try LLMFactory in-memory cache (survives until server restart).
		if llmClient, model, _, _, _ := h.Ag.LLMFactory().GetLLMForChat(bizID, p.ChatID); llmClient != nil {
			return map[string]string{"model": model}, nil
		}
		return map[string]string{}, nil
	})
	t["add_subscription"] = rpc1void(func(ctx context.Context, p struct {
		Sub struct {
			ID              string                             `json:"id"`
			Name            string                             `json:"name"`
			Provider        string                             `json:"provider"`
			BaseURL         string                             `json:"base_url"`
			APIKey          string                             `json:"api_key"`
			Model           string                             `json:"model"`
			Active          bool                               `json:"active"`
			MaxOutputTokens int                                `json:"max_output_tokens"`
			ThinkingMode    string                             `json:"thinking_mode"`
			APIType         string                             `json:"api_type"` // "chat_completions" (default) | "responses" — OpenAI only
			PerModelConfigs map[string]protocol.PerModelConfig `json:"per_model_configs"`
		} `json:"sub"`
	}) error {
		svc, err := h.requireSubscriptionSvc()
		if err != nil {
			return err
		}
		dbSub := &common.LLMSubscription{
			ID:              p.Sub.ID,
			Name:            p.Sub.Name,
			Provider:        p.Sub.Provider,
			BaseURL:         p.Sub.BaseURL,
			APIKey:          p.Sub.APIKey,
			Model:           p.Sub.Model,
			MaxOutputTokens: p.Sub.MaxOutputTokens,
			ThinkingMode:    p.Sub.ThinkingMode,
			APIType:         p.Sub.APIType,
			IsDefault:       p.Sub.Active,
		}
		if len(p.Sub.PerModelConfigs) > 0 {
			dbSub.PerModelConfigs = make(map[string]common.PerModelConfig, len(p.Sub.PerModelConfigs))
			for model, cfg := range p.Sub.PerModelConfigs {
				dbSub.PerModelConfigs[model] = cfg
			}
		}
		// Single operator (multi-user removal): every subscription belongs to
		// the operator sender 'cli_user' — List(cliSenderID) must see it.
		dbSub.SenderID = cliSenderID
		if err := svc.Add(dbSub); err != nil {
			return err
		}
		return nil
	})
	t["update_subscription"] = rpc1void(h.updateSubscription)
	t["update_per_model_config"] = rpc1void(func(ctx context.Context, p struct {
		ID     string                `json:"id"`
		Model  string                `json:"model"`
		Config common.PerModelConfig `json:"config"`
	}) error {
		svc, err := h.requireSubscriptionSvc()
		if err != nil {
			return err
		}
		existing, err := svc.Get(p.ID)
		if err != nil {
			return fmt.Errorf("subscription %s not found: %w", p.ID, err)
		}
		bizID := rpcBizID(ctx)
		if !h.subOwnedByUser(ctx, svc, existing) {
			return fmt.Errorf("subscription not found")
		}
		if existing.PerModelConfigs == nil {
			existing.PerModelConfigs = make(map[string]common.PerModelConfig)
		}
		existing.PerModelConfigs[p.Model] = p.Config
		if err := svc.Update(existing); err != nil {
			return err
		}
		// Also write to subscription_models table (authoritative source for v35+)
		if err := svc.UpsertModel(existing.ID, p.Model, p.Config.MaxContext, p.Config.MaxOutputTokens, "", p.Config.APIType); err != nil {
			return fmt.Errorf("upsert subscription model: %w", err)
		}
		// Vision is a manual per-model switch (no whitelist) — write it through
		// the dedicated single-column path so token-config upserts never clobber it.
		if err := svc.SetModelVisionConfig(existing.ID, p.Model, p.Config.Vision, p.Config.VisionDetail); err != nil {
			return fmt.Errorf("set model vision: %w", err)
		}
		// Invalidate ALL cached entries for this sender (user-level + per-session).
		// Must use Invalidate() not InvalidateSender() because per-session entries
		// (senderID:chatID keys) hold a cached *LLMSubscription pointer with stale
		// PerModelConfigs. InvalidateSender only clears the user-level entry, so
		// GetLLMForChat hits the per-chat cache and returns the old MaxContext.
		h.Ag.LLMFactory().Invalidate(bizID)
		// Drop the new-path client cache + session memos for this subscription so
		// ResolveLLM picks up the new per-model config.
		h.Ag.LLMFactory().InvalidateSubscription(existing.ID)
		return nil
	})
	t["remove_subscription"] = rpc1void(func(ctx context.Context, p struct {
		ID string `json:"id"`
	}) error {
		svc, err := h.requireSubscriptionSvc()
		if err != nil {
			return err
		}
		sub, err := svc.Get(p.ID)
		if err != nil {
			return err
		}
		if !h.subOwnedByUser(ctx, svc, sub) {
			return fmt.Errorf("subscription not found")
		}
		if err := svc.Remove(p.ID); err != nil {
			return err
		}
		// Drop both the legacy entries map and the new clientCache/sessionMemo
		// for this subscription. Invalidate(senderID) clears legacy entries;
		// InvalidateSubscription(subID) drops the per-subscription client cache
		// used by ResolveLLM.
		h.Ag.LLMFactory().Invalidate(sub.SenderID)
		h.Ag.LLMFactory().InvalidateSubscription(sub.ID)
		return nil
	})
	t["set_default_subscription"] = rpc1void(h.setDefaultSubscription)
	t["rename_subscription"] = rpc1void(func(ctx context.Context, p struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}) error {
		svc, err := h.requireSubscriptionSvc()
		if err != nil {
			return err
		}
		sub, err := svc.Get(p.ID)
		if err != nil {
			return err
		}
		if !h.subOwnedByUser(ctx, svc, sub) {
			return fmt.Errorf("subscription not found")
		}
		return svc.Rename(p.ID, p.Name)
	})
	t["set_subscription_model"] = rpc1void(h.setSubscriptionModel)
	t["export_subscriptions"] = rpc1(func(ctx context.Context, p struct {
		IDs []string `json:"ids"`
	}) (any, error) {
		svc, err := h.requireSubscriptionSvc()
		if err != nil {
			return nil, err
		}
		var subs []*common.LLMSubscription
		if len(p.IDs) > 0 {
			for _, id := range p.IDs {
				sub, err := svc.Get(id)
				if err != nil {
					continue
				}
				if !h.subOwnedByUser(ctx, svc, sub) {
					continue
				}
				subs = append(subs, sub)
			}
		} else {
			all, err := svc.List(cliSenderID)
			if err != nil {
				return nil, err
			}
			subs = all
		}
		// 导出【真实】API Key：导出是一次需登录的显式 owner 操作，唯一用途就是在
		// 另一台机器/实例上快速配置——mask 之后 import_subscriptions 拿到 "****"
		// 只会当作待填占位清空，导出即失去意义。需要遮蔽的场景走 list_subscriptions
		// / get_llm 等读路径（那里仍然 mask）。
		type exportSub struct {
			ID              string                             `json:"id"`
			Name            string                             `json:"name"`
			Provider        string                             `json:"provider"`
			BaseURL         string                             `json:"base_url"`
			APIKey          string                             `json:"api_key"`
			Model           string                             `json:"model"`
			MaxOutputTokens int                                `json:"max_output_tokens"`
			ThinkingMode    string                             `json:"thinking_mode"`
			PerModelConfigs map[string]protocol.PerModelConfig `json:"per_model_configs"`
		}
		result := make([]exportSub, 0, len(subs))
		for _, s := range subs {
			pmc := make(map[string]protocol.PerModelConfig, len(s.PerModelConfigs))
			for model, cfg := range s.PerModelConfigs {
				pmc[model] = cfg
			}
			result = append(result, exportSub{
				ID:              s.ID,
				Name:            s.Name,
				Provider:        s.Provider,
				BaseURL:         s.BaseURL,
				APIKey:          s.APIKey,
				Model:           s.Model,
				MaxOutputTokens: s.MaxOutputTokens,
				ThinkingMode:    s.ThinkingMode,
				PerModelConfigs: pmc,
			})
		}
		// 导出文档与 import_subscriptions 的入参是【同一份契约】：顶层 `subs`
		// （+ version）。直接把导出的文件喂回导入端即可原样落库——这是"快速
		// 配置"闭环的前提（旧版导出用 `subscriptions` 键，导入端读 `subs`，
		// 形状不匹配必然 unmarshal 失败）。
		return map[string]any{"subs": result, "version": 1}, nil
	})
	t["import_subscriptions"] = rpc1(func(ctx context.Context, p struct {
		Subs []struct {
			Name            string                             `json:"name"`
			Provider        string                             `json:"provider"`
			BaseURL         string                             `json:"base_url"`
			APIKey          string                             `json:"api_key"`
			Model           string                             `json:"model"`
			MaxOutputTokens int                                `json:"max_output_tokens"`
			ThinkingMode    string                             `json:"thinking_mode"`
			PerModelConfigs map[string]protocol.PerModelConfig `json:"per_model_configs"`
		} `json:"subs"`
		Overwrite bool `json:"overwrite"`
	}) (any, error) {
		svc, err := h.requireSubscriptionSvc()
		if err != nil {
			return nil, err
		}
		imported := 0
		skipped := 0
		// Hoist the duplicate-name snapshot out of the loop: a per-iteration
		// One snapshot + an in-memory name set. Imported names are added to
		// the set so a second same-name entry within the SAME batch is still
		// skipped (preserves the old per-iteration re-query semantics).
		existingNames := map[string]bool{}
		if !p.Overwrite {
			if existing, err := svc.List(cliSenderID); err == nil {
				for _, e := range existing {
					existingNames[e.Name] = true
				}
			}
		}
		for _, imp := range p.Subs {
			// 占位符 "****" 永不落库：老版本导出的文件 / 手改文件里可能残留 mask 值，
			// 存进去会变成一个到调用时才报错的坏订阅。清空 = 待用户补填真 key。
			if strings.Contains(imp.APIKey, "****") {
				imp.APIKey = ""
			}
			// Check for duplicate name if not overwrite
			if !p.Overwrite && existingNames[imp.Name] {
				skipped++
				continue
			}
			newID := uuid.New().String()
			dbSub := &common.LLMSubscription{
				ID:              newID,
				Name:            imp.Name,
				Provider:        imp.Provider,
				BaseURL:         imp.BaseURL,
				APIKey:          imp.APIKey,
				Model:           imp.Model,
				MaxOutputTokens: imp.MaxOutputTokens,
				ThinkingMode:    imp.ThinkingMode,
				SenderID:        cliSenderID,
			}
			if len(imp.PerModelConfigs) > 0 {
				dbSub.PerModelConfigs = make(map[string]common.PerModelConfig, len(imp.PerModelConfigs))
				for model, cfg := range imp.PerModelConfigs {
					dbSub.PerModelConfigs[model] = cfg
				}
			}
			if err := svc.Add(dbSub); err != nil {
				continue
			}
			existingNames[imp.Name] = true
			imported++
		}
		return map[string]any{"imported": imported, "skipped": skipped}, nil
	})
}

// ── Memory / session / history / status ──

func registerSessionHandlers(t RPCTable, h *RPCContext) {
	t["clear_memory"] = rpc1void(func(ctx context.Context, p struct {
		Channel    string `json:"channel"`
		ChatID     string `json:"chat_id"`
		TargetType string `json:"target_type"`
	}) error {
		if err := h.requireMultiSession(); err != nil {
			return err
		}
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return err
		}
		return h.Ag.MultiSession().ClearMemory(context.Background(), channelName, chatID, p.TargetType, rpcBizID(ctx))
	})
	t["get_memory_stats"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (any, error) {
		if err := h.requireMultiSession(); err != nil {
			return nil, err
		}
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		return h.Ag.MultiSession().GetMemoryStats(context.Background(), channelName, chatID, rpcBizID(ctx)), nil
	})
	t["get_user_token_usage"] = rpc0err(func(ctx context.Context) (any, error) {
		if err := h.requireMultiSession(); err != nil {
			return nil, err
		}
		return h.Ag.MultiSession().GetUserTokenUsage(rpcBizID(ctx))
	})
	t["get_daily_token_usage"] = rpc1(func(ctx context.Context, p struct {
		Days     int    `json:"days"`
		SenderID string `json:"sender_id"`
	}) (any, error) {
		if err := h.requireMultiSession(); err != nil {
			return nil, err
		}
		return h.Ag.MultiSession().GetDailyTokenUsage(rpcBizID(ctx), p.Days)
	})
	t["get_session_usage_stats"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
		Limit   int    `json:"limit"`
	}) (any, error) {
		if err := h.requireMultiSession(); err != nil {
			return nil, err
		}
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		stats, err := h.Ag.MultiSession().GetSessionUsageStats(channelName, chatID, p.Limit)
		if err != nil {
			return nil, err
		}
		if stats == nil {
			// Unknown session: return an empty aggregate instead of null so
			// plugin/CLI consumers can render a zero-state panel.
			return &common.TenantUsageStats{RecentIterations: []common.UsageIterationRow{}, ByModel: []common.UsageModelRow{}}, nil
		}
		var totalCost float64
		for i := range stats.ByModel {
			row := &stats.ByModel[i]
			row.EstimatedCostUSD = llm_pkg.EstimateCostUSD(row.Model, row.InputTokens, row.OutputTokens, row.CachedTokens)
			totalCost += row.EstimatedCostUSD
		}
		if totalCost == 0 && stats.CurrentModel != "" {
			totalCost = llm_pkg.EstimateCostUSD(stats.CurrentModel, stats.InputTokens, stats.OutputTokens, stats.CachedTokens)
		}
		stats.EstimatedCostUSD = totalCost
		return stats, nil
	})
	t["get_session_mode"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"channel": channelName,
			"chat_id": chatID,
			"mode":    string(h.Ag.GetSessionMode(channelName, chatID)),
		}, nil
	})
	t["set_session_mode"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
		Mode    string `json:"mode"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		parsed, ok := agent.ParseExecutionMode(p.Mode)
		if !ok {
			return nil, fmt.Errorf("invalid mode %q (want normal, plan, or autonomous)", p.Mode)
		}
		h.Ag.SetSessionMode(channelName, chatID, parsed)
		return map[string]any{
			"channel": channelName,
			"chat_id": chatID,
			"mode":    string(parsed),
		}, nil
	})

	// ── Unified v6 Interaction RPCs (shared by CLI, TUI, Feishu, and plugins) ──
	t["list_asks"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
		Status  string `json:"status"`
	}) (any, error) {
		if err := h.requireMultiSession(); err != nil {
			return nil, err
		}
		prov, ok := h.Ag.MultiSession().Store().(interactionStoreProvider)
		if !ok || prov.Interactions() == nil {
			return []protocol.AskCard{}, nil
		}
		if p.ChatID == "" {
			return prov.Interactions().ListAsks("", "", p.Status, 200)
		}
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		return prov.Interactions().ListAsks(channelName, chatID, p.Status, 100)
	})
	t["respond_ask"] = rpc1(func(ctx context.Context, p struct {
		ID          string   `json:"id"`
		Action      string   `json:"action"`
		SelectedIDs []string `json:"selected_ids"`
		FreeText    string   `json:"free_text"`
	}) (any, error) {
		if err := h.requireMultiSession(); err != nil {
			return nil, err
		}
		prov, ok := h.Ag.MultiSession().Store().(interactionStoreProvider)
		if !ok || prov.Interactions() == nil {
			return nil, fmt.Errorf("interaction store unavailable")
		}
		if strings.TrimSpace(p.ID) == "" {
			return nil, fmt.Errorf("id is required")
		}
		action := strings.TrimSpace(p.Action)
		if action == "" {
			action = "confirm"
		}
		return prov.Interactions().RespondAsk(p.ID, protocol.AskAnswer{
			Action:      action,
			SelectedIDs: p.SelectedIDs,
			FreeText:    p.FreeText,
		})
	})
	t["list_artifacts"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (any, error) {
		if err := h.requireMultiSession(); err != nil {
			return nil, err
		}
		prov, ok := h.Ag.MultiSession().Store().(interactionStoreProvider)
		if !ok || prov.Interactions() == nil {
			return []protocol.SessionArtifact{}, nil
		}
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		return prov.Interactions().ListArtifacts(channelName, chatID, 200)
	})
	t["list_review_comments"] = rpc1(func(ctx context.Context, p struct {
		Channel    string `json:"channel"`
		ChatID     string `json:"chat_id"`
		TargetType string `json:"target_type"`
		TargetID   string `json:"target_id"`
		Status     string `json:"status"`
	}) (any, error) {
		if err := h.requireMultiSession(); err != nil {
			return nil, err
		}
		prov, ok := h.Ag.MultiSession().Store().(interactionStoreProvider)
		if !ok || prov.Interactions() == nil {
			return []protocol.ReviewComment{}, nil
		}
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		return prov.Interactions().ListReviewComments(channelName, chatID, p.TargetType, p.TargetID, p.Status)
	})
	// Trend chart data: fixed-width buckets aggregated ENTIRELY in SQL over the
	// full iteration_history table. The detail list above is capped at ≤500 rows
	// (session.go), so it cannot cover a long session's history — this endpoint
	// is what makes the trend chart complete instead of "not covered" on the left.
	t["get_session_usage_buckets"] = rpc1(func(ctx context.Context, p struct {
		Channel         string `json:"channel"`
		ChatID          string `json:"chat_id"`
		Granularity     string `json:"granularity"`
		Count           int    `json:"count"`
		TZOffsetMinutes int    `json:"tz_offset_minutes"`
	}) (any, error) {
		if err := h.requireMultiSession(); err != nil {
			return nil, err
		}
		bucketSeconds, ok := common.UsageBucketSecondsForGranularity(p.Granularity)
		if !ok {
			return nil, fmt.Errorf("invalid granularity %q (want minute, hour or day)", p.Granularity)
		}
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		buckets, err := h.Ag.MultiSession().GetSessionUsageBuckets(channelName, chatID, bucketSeconds, p.Count, p.TZOffsetMinutes)
		if err != nil {
			return nil, err
		}
		if buckets == nil {
			// Unknown session: empty series (zero-state), never null.
			return []common.UsageBucket{}, nil
		}
		return buckets, nil
	})

	// ── Sub-agents / sessions ──
	t["count_interactive_sessions"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (int, error) {
		if !isAdmin(ctx) && p.ChatID == "" {
			p.ChatID = rpcBizID(ctx)
		}
		if p.Channel == "" {
			p.Channel = "web"
		}
		if !h.ownOrAdmin(ctx, p.Channel, p.ChatID) {
			return 0, fmt.Errorf("access denied")
		}
		return h.Ag.CountInteractiveSessions(p.Channel, p.ChatID), nil
	})
	t["list_interactive_sessions"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (any, error) {
		if !isAdmin(ctx) && p.ChatID == "" {
			p.ChatID = rpcBizID(ctx)
		}
		if p.Channel == "" {
			p.Channel = "web"
		}
		if !h.ownOrAdmin(ctx, p.Channel, p.ChatID) {
			return nil, fmt.Errorf("access denied")
		}
		return h.Ag.ListInteractiveSessions(p.Channel, p.ChatID), nil
	})
	t["inspect_interactive_session"] = rpc1(func(ctx context.Context, p struct {
		Role      string `json:"role"`
		Channel   string `json:"channel"`
		ChatID    string `json:"chat_id"`
		Instance  string `json:"instance"`
		TailCount int    `json:"tail_count"`
	}) (string, error) {
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return "", err
		}
		return h.Ag.InspectInteractiveSession(context.Background(), p.Role, channelName, chatID, p.Instance, p.TailCount)
	})
	t["get_session_messages"] = rpc1(func(ctx context.Context, p struct {
		Channel  string `json:"channel"`
		ChatID   string `json:"chat_id"`
		Role     string `json:"role"`
		Instance string `json:"instance"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		msgs, _ := h.Ag.GetSessionMessages(channelName, chatID, p.Role, p.Instance)
		if msgs == nil {
			msgs = []agent.SessionMessage{}
		}
		return msgs, nil
	})
	t["get_agent_session_dump"] = rpc1(func(ctx context.Context, p struct {
		Channel  string `json:"channel"`
		ChatID   string `json:"chat_id"`
		Role     string `json:"role"`
		Instance string `json:"instance"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		dump, _ := h.Ag.GetAgentSessionDump(channelName, chatID, p.Role, p.Instance)
		if dump == nil {
			dump = &agent.AgentSessionDump{}
		}
		return dump, nil
	})
	t["get_agent_session_dump_by_full_key"] = rpc1(func(ctx context.Context, p struct {
		FullKey string `json:"full_key"`
	}) (any, error) {
		if p.FullKey == "" {
			return nil, fmt.Errorf("full_key is required")
		}
		if !isAdmin(ctx) && !h.ownOrAdmin(ctx, "agent", p.FullKey) {
			return nil, fmt.Errorf("access denied")
		}
		dump, _ := h.Ag.GetAgentSessionDumpByFullKey(p.FullKey)
		if dump == nil {
			dump = &agent.AgentSessionDump{}
		}
		return dump, nil
	})
	t[agent.MethodContinueInteractiveSession] = rpc1void(func(ctx context.Context, p struct {
		FullKey string `json:"full_key"`
		Content string `json:"content"`
	}) error {
		if p.FullKey == "" {
			return fmt.Errorf("full_key is required")
		}
		if strings.TrimSpace(p.Content) == "" {
			return fmt.Errorf("content is required")
		}
		_, fullKey, err := h.resolveOwnedHistorySession(ctx, "agent", p.FullKey, "agent")
		if err != nil {
			return err
		}
		return h.Ag.ContinueInteractiveSession(ctx, fullKey, p.Content, rpcBizID(ctx))
	})

	// ── History ──
	t["get_history"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedHistorySession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		p.Channel, p.ChatID = channelName, chatID
		// NOTE: this is a READ RPC — it must not touch the tenant. It used to
		// call TouchTenantID "so we can restore the most recent session on
		// restart", which made any history read move the session's
		// last_active_at to now (the web UI loads history for every session it
		// displays, so a page refresh re-stamped them all as "active today").
		// last_active_at is bumped only by real user activity — see the
		// eager-save in agent.processMessage.
		history, err := func() ([]channel.HistoryMessage, error) {
			ms := h.Ag.MultiSession()
			if ms == nil {
				return nil, fmt.Errorf("multi-session not available")
			}
			sess, err := ms.GetOrCreateSession(p.Channel, p.ChatID)
			if err != nil {
				return nil, err
			}
			msgs, err := sess.GetMessages()
			if err != nil {
				return nil, err
			}
			// v55: load structured iteration_history by turn_id.
			var turnIterMap map[uint64][]common.IterationRecord
			tenantID := sess.TenantID()
			if tenantID > 0 {
				turnSet := make(map[uint64]bool)
				for _, m := range msgs {
					if m.Role == "assistant" && m.TurnID > 0 {
						turnSet[m.TurnID] = true
					}
				}
				if len(turnSet) > 0 {
					// v71（每会话一个 DB）：iteration_history 在会话库 —— 经
					// TenantSession.SessionService()（绑定会话库）查询，绝不再
					// NewSessionService(主库)（那会读主库的旧数据）。
					svc := sess.SessionService()
					// 批量查询所有 turn 的 iteration_history —— 一次 IN 查询替代
					// 循环单查（每 turn 一次 DB 查询是 history 接口慢的主要根源：
					// 100 条消息可能 10-30 个 turn → 10-30 次 SQLite 查询）。
					turnIDs := make([]uint64, 0, len(turnSet))
					for turnID := range turnSet {
						turnIDs = append(turnIDs, turnID)
					}
					batch, _ := svc.GetIterationHistoryByTurns(tenantID, turnIDs)
					if len(batch) > 0 {
						turnIterMap = make(map[uint64][]common.IterationRecord, len(batch))
						for turnID, recs := range batch {
							if len(recs) > 0 {
								turnIterMap[turnID] = recs
							}
						}
					}
				}
			}
			return channel.ConvertMessagesToHistoryWithIterations(msgs, turnIterMap), nil
		}()
		if err != nil {
			return nil, err
		}
		log.WithFields(log.Fields{"channel": p.Channel, "chat_id": p.ChatID, "count": len(history)}).Info("RPC get_history")
		return history, nil
	})
	t["delete_chat"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "cli")
		if err != nil {
			return nil, err
		}
		p.Channel, p.ChatID = channelName, chatID
		bizID := rpcBizID(ctx)
		// Use bizID (cliSenderID for admin) as sender_id for DB operations,
		// because ChatRenameFn writes labels with cliSenderID, not the WS auth identity.
		senderID := bizID
		tenantStore := h.Ag.MultiSession().Store().Tenant()
		if err := tenantStore.DeleteChat(p.Channel, senderID, p.ChatID); err != nil {
			return nil, fmt.Errorf("delete chat: %w", err)
		}
		// Clean up offload files for the deleted session.
		h.Ag.CleanupSessionFiles(p.Channel, p.ChatID)
		// Clean up persisted CWD so a future session with the same chatID
		// does not inherit a stale directory.
		session.DeletePersistedCWD(p.Channel, p.ChatID)
		// Soft-tombstone if child pointer branches depend on it; otherwise destroy physically.
		_ = h.Ag.MultiSession().DeleteOrTombstoneSession(p.Channel, p.ChatID)
		log.WithFields(log.Fields{"channel": p.Channel, "chat_id": p.ChatID}).Info("RPC delete_chat")
		return map[string]string{"status": "ok"}, nil
	})
	t["rename_chat"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
		NewName string `json:"new_name"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "cli")
		if err != nil {
			return nil, err
		}
		p.Channel, p.ChatID = channelName, chatID
		bizID := rpcBizID(ctx)
		// Use bizID (cliSenderID for admin) as sender_id for DB operations,
		// consistent with ChatRenameFn which writes labels with cliSenderID.
		senderID := bizID
		tenantStore := h.Ag.MultiSession().Store().Tenant()
		if err := tenantStore.RenameChat(p.Channel, senderID, p.ChatID, p.NewName); err != nil {
			return nil, fmt.Errorf("rename chat: %w", err)
		}
		return map[string]string{"status": "ok"}, nil
	})
	t[agent.MethodGetContextUsage] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (any, error) {
		bizID := rpcBizID(ctx)
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		return h.contextUsage(ctx, bizID, channelName, chatID)
	})
	t[agent.MethodGetTokenState] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "cli")
		if err != nil {
			return nil, err
		}
		usage, err := h.contextUsage(ctx, rpcBizID(ctx), channelName, chatID)
		if err != nil {
			return nil, err
		}
		return map[string]int64{"prompt_tokens": usage.PromptTokens, "completion_tokens": usage.CompletionTokens}, nil
	})
	t["rewind_history"] = rpc1strict(func(ctx context.Context, p struct {
		Channel   string `json:"channel"`
		ChatID    string `json:"chat_id"`
		HistoryID int64  `json:"history_id"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedHistorySession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		if p.HistoryID <= 0 {
			return nil, fmt.Errorf("history_id is required")
		}
		return h.Ag.RewindHistory(channelName, chatID, p.HistoryID)
	})

	// ── Session import/export (xbot native format, Codex-interoperable) ──
	t[agent.MethodExportSession] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedHistorySession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		ms := h.Ag.MultiSession()
		if ms == nil {
			return nil, fmt.Errorf("multi-session not available")
		}
		sess, err := ms.GetOrCreateSession(channelName, chatID)
		if err != nil {
			return nil, err
		}
		// Active (replayed) messages → Codex-interoperable Messages array.
		msgs, err := sess.GetMessages()
		if err != nil {
			return nil, err
		}
		// Get model + tenantID for the full raw history.
		var model string
		var tenantID int64
		if ms.Store() != nil {
			ts := ms.Store().Tenant()
			if _, m, err := ts.GetTenantSubscription(channelName, chatID); err == nil {
				model = m
			}
			if id, err := ts.GetTenantIDByChannelChatID(channelName, chatID); err == nil {
				tenantID = id
			}
		}
		session, err := protocol.ExportSession(chatID, model, msgs)
		if err != nil {
			return nil, err
		}
		// Complete append-only history → Records (lossless restore).
		if tenantID > 0 {
			// v71（每会话一个 DB）：session_messages 在会话库 —— 经
			// TenantSession.SessionService()（绑定会话库）查询，绝不再
			// NewSessionService(主库)（那会读主库的旧数据）。
			if records, err := sess.SessionService().GetFullHistory(tenantID); err == nil {
				session.Records = make([]protocol.ExportedRecord, 0, len(records))
				for _, r := range records {
					session.Records = append(session.Records, historyRecordToExported(r))
				}
			}
		}
		// Per-iteration records (TTFT/TPOT/tokens/timing + in-flight stream content).
		session.Iterations = h.Ag.GetExportIterations(channelName, chatID)
		log.WithFields(log.Fields{
			"channel": channelName, "chat_id": chatID,
			"messages": len(session.Messages), "records": len(session.Records),
		}).Info("RPC export_session")
		return session, nil
	})
	t[agent.MethodImportSession] = rpc1(func(ctx context.Context, p struct {
		Channel string                    `json:"channel"`
		ChatID  string                    `json:"chat_id"`
		Session *protocol.ExportedSession `json:"session"`
	}) (any, error) {
		if p.Session == nil {
			return nil, fmt.Errorf("session is required")
		}
		channelName, chatID, err := h.resolveOwnedHistorySession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		ms := h.Ag.MultiSession()
		if ms == nil {
			return nil, fmt.Errorf("multi-session not available")
		}
		sess, err := ms.GetOrCreateSession(channelName, chatID)
		if err != nil {
			return nil, err
		}
		msgs := protocol.ImportSession(p.Session)
		if len(msgs) == 0 {
			return nil, fmt.Errorf("no messages to import")
		}
		_, err = sess.AppendMessages(msgs)
		if err != nil {
			return nil, err
		}
		log.WithFields(log.Fields{"channel": channelName, "chat_id": chatID, "imported": len(msgs)}).Info("RPC import_session")
		return map[string]any{"imported": len(msgs)}, nil
	})

	// export_session_jsonl — exports the current session in the benchmark
	// JSONL format (HLE / mint-bench compatible): one record per user turn,
	// each with uuid/question/answer/domain/messages/correct/judge_applied.
	t["export_session_jsonl"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedHistorySession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		ms := h.Ag.MultiSession()
		if ms == nil {
			return nil, fmt.Errorf("multi-session not available")
		}
		sess, err := ms.GetOrCreateSession(channelName, chatID)
		if err != nil {
			return nil, err
		}
		msgs, err := sess.GetMessages()
		if err != nil {
			return nil, err
		}
		records := protocol.ExportSessionJSONL(chatID, msgs)
		log.WithFields(log.Fields{
			"channel": channelName, "chat_id": chatID, "records": len(records),
		}).Info("RPC export_session_jsonl")
		return map[string]any{"records": records, "count": len(records)}, nil
	})

	// import_session_jsonl — imports benchmark JSONL records (inverse of
	// export_session_jsonl) into the session.
	t["import_session_jsonl"] = rpc1(func(ctx context.Context, p struct {
		Channel string                `json:"channel"`
		ChatID  string                `json:"chat_id"`
		Records []protocol.DemoRecord `json:"records"`
	}) (any, error) {
		if len(p.Records) == 0 {
			return nil, fmt.Errorf("records are required")
		}
		channelName, chatID, err := h.resolveOwnedHistorySession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		ms := h.Ag.MultiSession()
		if ms == nil {
			return nil, fmt.Errorf("multi-session not available")
		}
		sess, err := ms.GetOrCreateSession(channelName, chatID)
		if err != nil {
			return nil, err
		}
		msgs := protocol.ImportSessionJSONL(p.Records)
		if len(msgs) == 0 {
			return nil, fmt.Errorf("no messages to import")
		}
		_, err = sess.AppendMessages(msgs)
		if err != nil {
			return nil, err
		}
		log.WithFields(log.Fields{"channel": channelName, "chat_id": chatID, "imported": len(msgs)}).Info("RPC import_session_jsonl")
		return map[string]any{"imported": len(msgs)}, nil
	})

	// ── Status ──
	t["is_processing"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (bool, error) {
		if p.Channel == "" {
			p.Channel = "web"
		}
		// is_processing requires explicit chatID or admin.
		// Unlike other handlers, empty chatID does NOT default to self.
		if !isAdmin(ctx) && (p.ChatID == "" || !h.ownOrAdmin(ctx, p.Channel, p.ChatID)) {
			return false, fmt.Errorf("access denied")
		}
		return h.Ag.IsProcessingByChannel(p.Channel, p.ChatID), nil
	})
	t["get_active_progress"] = rpc1(func(ctx context.Context, p struct {
		Channel       string `json:"channel"`
		ChatID        string `json:"chat_id"`
		FromIteration int    `json:"from_iteration"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		return h.Ag.GetActiveProgress(channelName, chatID, protocol.FetchSinceWatermark(p.FromIteration)), nil
	})

	t["get_pending_ask_user"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		return h.Ag.GetPendingAskUser(channelName, chatID), nil
	})

	t["get_todos"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		return h.Ag.GetTodos(channelName, chatID), nil
	})

	t["set_todos"] = rpc1(func(ctx context.Context, p struct {
		Channel string              `json:"channel"`
		ChatID  string              `json:"chat_id"`
		Todos   []protocol.TodoItem `json:"todos"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		// Normalize + bound the user edit before it reaches the store: empty
		// text is meaningless in a checklist, and the status vocabulary is
		// fixed (the UI renders exactly these three).
		cleaned := make([]protocol.TodoItem, 0, len(p.Todos))
		for _, it := range p.Todos {
			text := strings.TrimSpace(it.Text)
			if text == "" {
				continue
			}
			if len([]rune(text)) > 500 {
				text = string([]rune(text)[:500])
			}
			status := it.Status
			if status != "pending" && status != "doing" && status != "done" {
				status = "pending"
			}
			cleaned = append(cleaned, protocol.TodoItem{Text: text, Status: status})
		}
		h.Ag.SetTodos(channelName, chatID, cleaned)
		return map[string]any{"ok": true, "todos": cleaned}, nil
	})

	t["get_goal"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		return h.Ag.GetGoal(channelName, chatID), nil
	})

	t["set_goal"] = rpc1(func(ctx context.Context, p struct {
		Channel   string `json:"channel"`
		ChatID    string `json:"chat_id"`
		Objective string `json:"objective"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(p.Objective) == "" {
			return nil, fmt.Errorf("objective must not be empty")
		}
		h.Ag.SetGoal(channelName, chatID, p.Objective)
		return map[string]any{"ok": true}, nil
	})

	t["clear_goal"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (any, error) {
		channelName, chatID, err := h.resolveOwnedSession(ctx, p.Channel, p.ChatID, "web")
		if err != nil {
			return nil, err
		}
		h.Ag.ClearGoal(channelName, chatID)
		return map[string]any{"ok": true}, nil
	})

	// render_check_result: called by the web frontend after compiling TSX code
	// (sucrase). The ChannelToolBridge.Execute sends ui_code to the frontend
	// via SendFunc with render_check=true metadata, then blocks on WaitRenderCheck.
	// The frontend compiles the code and calls this RPC to report success/failure.
	// Generic — any plugin can use render_check=true in its tool result.
	t["render_check_result"] = rpc1(func(ctx context.Context, p struct {
		CheckID string `json:"check_id"`
		Success bool   `json:"success"`
		Error   string `json:"error"`
	}) (any, error) {
		plugin.ResolveRenderCheck(p.CheckID, plugin.RenderCheckResult{
			Success: p.Success,
			Error:   p.Error,
		})
		return map[string]any{"ok": true}, nil
	})

	// llm_dump_reqs: toggle dumping EVERY /chat/completions request body to
	// ~/.xbot/llm_dumps/ (web DebugToolbar "Dump LLM Reqs" button). Pass
	// {"enabled": bool} to set; omit to just read the current state.
	t["llm_dump_reqs"] = rpc1(func(ctx context.Context, p struct {
		Enabled *bool `json:"enabled"`
	}) (any, error) {
		if p.Enabled != nil {
			llm_pkg.SetDumpLLMReqs(*p.Enabled)
		}
		return map[string]any{"enabled": llm_pkg.DumpLLMReqsEnabled()}, nil
	})
}

// ── Background tasks / tenants ──

func registerTaskHandlers(t RPCTable, h *RPCContext) {
	t["get_bg_task_count"] = rpc1(func(ctx context.Context, p struct {
		SessionKey string `json:"session_key"`
	}) (int, error) {
		bizID := rpcBizID(ctx)
		if !isAdmin(ctx) && p.SessionKey != "" {
			if owner := sessionKeyOwner(p.SessionKey); owner != "" && owner != bizID {
				return 0, fmt.Errorf("access denied")
			}
		}
		if h.Ag.BgTaskManager() == nil {
			return 0, nil
		}
		return len(h.Ag.BgTaskManager().ListRunning(p.SessionKey)), nil
	})
	t["list_bg_tasks"] = rpc1(func(ctx context.Context, p struct {
		SessionKey string `json:"session_key"`
	}) (any, error) {
		bizID := rpcBizID(ctx)
		if !isAdmin(ctx) && p.SessionKey != "" {
			if owner := sessionKeyOwner(p.SessionKey); owner != "" && owner != bizID {
				return nil, fmt.Errorf("access denied")
			}
		}
		if h.Ag.BgTaskManager() == nil {
			return []struct{}{}, nil
		}
		return marshalBgTasks(h.Ag.BgTaskManager().ListAllForSession(p.SessionKey)), nil
	})
	t["kill_bg_task"] = rpc1void(func(ctx context.Context, p struct {
		TaskID string `json:"task_id"`
	}) error {
		bizID := rpcBizID(ctx)
		if h.Ag.BgTaskManager() == nil {
			return fmt.Errorf("background tasks not available")
		}
		if !isAdmin(ctx) {
			task, err := h.Ag.BgTaskManager().Status(p.TaskID)
			if err != nil {
				return fmt.Errorf("access denied: task not found")
			}
			owner := task.SenderID()
			if owner == "" {
				owner = sessionKeyOwner(task.SessionKey())
			}
			if owner == "" || owner != bizID {
				return fmt.Errorf("access denied")
			}
		}
		return h.Ag.BgTaskManager().Kill(p.TaskID)
	})
	t["cleanup_completed_bg_tasks"] = rpc1(func(ctx context.Context, p struct {
		SessionKey string `json:"session_key"`
	}) (bool, error) {
		bizID := rpcBizID(ctx)
		if !isAdmin(ctx) && p.SessionKey != "" {
			if owner := sessionKeyOwner(p.SessionKey); owner != "" && owner != bizID {
				return false, fmt.Errorf("access denied")
			}
		}
		if h.Ag.BgTaskManager() != nil {
			h.Ag.BgTaskManager().RemoveCompletedTasks(p.SessionKey)
		}
		return true, nil
	})
	t["promote_shell"] = rpc1(func(ctx context.Context, p struct {
		SessionKey string `json:"session_key"`
		ToolCallID string `json:"tool_call_id"`
	}) (any, error) {
		bizID := rpcBizID(ctx)
		if !isAdmin(ctx) && p.SessionKey != "" {
			if owner := sessionKeyOwner(p.SessionKey); owner != "" && owner != bizID {
				return nil, fmt.Errorf("access denied")
			}
		}
		taskID, err := tools.PromoteForegroundShell(p.SessionKey, p.ToolCallID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "task_id": taskID}, nil
	})

	// ── Tenants ──
	t["list_tenants"] = rpc0err(h.listTenants)
}

// ── Admin-only handlers ──

func registerAdminHandlers(t RPCTable, h *RPCContext) {
	cfg := h.Cfg
	disp := h.Disp
	msgBus := h.MsgBus

	t["reset_token_state"] = h.requireAdmin(rpc0void(func(ctx context.Context) error {
		// no-op in local mode
		return nil
	}))
	t["get_channel_config"] = h.requireAdmin(rpc0err(func(ctx context.Context) (any, error) {
		return getChannelConfigs()
	}))
	t["set_channel_config"] = h.requireAdmin(rpc1(func(ctx context.Context, p struct {
		Channel string            `json:"channel"`
		Values  map[string]string `json:"values"`
	}) (any, error) {
		if err := setChannelConfig(p.Channel, p.Values, h.reconfigureFn); err != nil {
			return nil, err
		}
		enabledVal, ok := p.Values["enabled"]
		if !ok {
			// Fallback: web channel historically used "enable", not "enabled".
			enabledVal, ok = p.Values["enable"]
		}
		if ok && disp != nil && msgBus != nil {
			enabled, _ := strconv.ParseBool(enabledVal)
			_, alreadyRunning := disp.GetChannel(p.Channel)
			if enabled && !alreadyRunning {
				if ch := createChannelInstance(p.Channel, cfg, msgBus); ch != nil {
					disp.Register(ch)
					go func(n string, c channel.Channel) {
						defer func() {
							if r := recover(); r != nil {
								log.WithField("channel", n).Error("Dynamic channel start panicked\n" + string(debug.Stack()))
							}
						}()
						if err := c.Start(); err != nil {
							log.WithError(err).WithField("channel", n).Error("Dynamic channel failed")
						}
					}(ch.Name(), ch)
				}
			} else if !enabled && alreadyRunning {
				disp.Unregister(p.Channel)
			}
		}
		return nil, nil
	}))

	// ── Web user management (admin only) ──
	// 文件存储（本地 static / 云 OSS）—— Web 设置 → 存储。保存即热切换（无重启）。
	t["get_storage_config"] = h.requireAdmin(rpc0err(func(ctx context.Context) (any, error) {
		return getStorageConfig()
	}))
	t["set_storage_config"] = h.requireAdmin(rpc1(func(ctx context.Context, p struct {
		Values map[string]string `json:"values"`
	}) (any, error) {
		return setStorageConfig(p.Values)
	}))
	t["create_web_user"] = h.requireAdmin(rpc1(func(ctx context.Context, p struct {
		Username string `json:"username"`
	}) (any, error) {
		_, password, err := web.CreateWebUser(h.webAuthStore(), p.Username)
		if err != nil {
			return nil, err
		}
		return map[string]string{"password": password}, nil
	}))
	t["list_web_users"] = h.requireAdmin(rpc0err(func(ctx context.Context) (any, error) {
		return web.ListWebUsers(h.webAuthStore())
	}))
	t["delete_web_user"] = h.requireAdmin(rpc1void(func(ctx context.Context, p struct {
		Username string `json:"username"`
	}) error {
		return web.DeleteWebUser(h.webAuthStore(), p.Username)
	}))
}

// ── System info / update / restart RPCs (web About panel) ──

// registerSystemHandlers exposes version info, update check/apply, and
// service restart to the web About panel. All four are admin-gated: they
// touch the running process (restart) or replace its binary (apply_update).
func registerSystemHandlers(t RPCTable, h *RPCContext) {
	// get_system_info: backend version + runtime environment. The frontend
	// pairs this with its own build-time __BUILD_INFO__ to render both the
	// backend and frontend version in the About panel.
	t["get_system_info"] = h.requireAdmin(rpc0err(func(ctx context.Context) (any, error) {
		return selfupdate.GetSystemInfo(), nil
	}))

	// check_update: query GitHub Releases for the latest version on the
	// binary's channel. Always returns a result (skipped=true + reason when
	// the check cannot run, e.g. dev build or network offline) so the UI can
	// explain WHY instead of showing a bare error.
	t["check_update"] = h.requireAdmin(rpc0err(func(ctx context.Context) (any, error) {
		return selfupdate.CheckForUpdate(), nil
	}))

	// apply_update: download + install a release in-place (binary + web dist +
	// built-in plugins), checksum-verified. Does NOT restart — the UI prompts
	// the user to press the separate restart button afterwards.
	t["apply_update"] = h.requireAdmin(rpc1(func(ctx context.Context, p struct {
		Tag    string `json:"tag"`    // release tag from check_update (required)
		Mirror string `json:"mirror"` // optional GitHub CDN mirror (GH_MIRROR)
	}) (any, error) {
		if p.Tag == "" {
			return nil, fmt.Errorf("tag is required (run check_update first)")
		}
		res, err := selfupdate.ApplyUpdateWithTimeout(p.Tag, config.XbotHome(), p.Mirror)
		if err != nil {
			return nil, err
		}
		return res, nil
	}))

	// restart_server: trigger a service restart. Returns immediately with the
	// supervision mode so the UI can warn BEFORE the connection drops:
	//   managedBy=systemd/launchd → supervisor revives the process
	//   managedBy=none           → process exits and stays down (manual start)
	// The actual restart fires ~800ms later (goroutine) so this response
	// flushes first.
	t["restart_server"] = h.requireAdmin(rpc0err(func(ctx context.Context) (any, error) {
		managedBy := selfupdate.DetectServiceManager()
		if err := selfupdate.Restart(); err != nil {
			return nil, err
		}
		return map[string]string{"managedBy": managedBy}, nil
	}))
}

// ── Plugin system RPCs (remote CLI support) ──

func registerPluginHandlers(t RPCTable, h *RPCContext) {

	t["plugin_status"] = rpc1(func(ctx context.Context, p struct {
		Rescan bool `json:"rescan"`
	}) (any, error) {
		pm := h.Ag.PluginManager()
		if pm == nil {
			return nil, fmt.Errorf("plugin system not available")
		}
		if p.Rescan {
			// 增量发现：Discover 跳过已存在 entry（保留其激活状态），ActivateAll
			// 只激活新发现的插件。绝不用 ReloadAll（会 DeactivateAll —— 已有插件
			// 的 Deactivate 调用可能超时 30s，导致 rescan 阻塞几十秒）。
			// 激活失败仅记录日志，不阻断 API（失败插件仍以 state=error 返回）。
			if _, err := pm.Discover(ctx); err != nil {
				log.WithError(err).Warn("plugin rescan: discover failed")
			}
			if err := pm.ActivateAll(ctx); err != nil {
				log.WithError(err).Warn("plugin rescan: activate failed")
			}
		}
		entries := pm.ListPlugins()
		type pluginJSON struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Version string `json:"version"`
			State   string `json:"state"`
			Runtime string `json:"runtime"`
		}
		plugins := make([]pluginJSON, len(entries))
		for i, e := range entries {
			plugins[i] = pluginJSON{
				ID:      e.Manifest.ID,
				Name:    e.Manifest.Name,
				Version: e.Manifest.Version,
				State:   string(e.State),
				Runtime: string(e.Manifest.Runtime),
			}
		}
		return map[string]any{
			"plugins": plugins,
			"active":  pm.ActiveCount(),
			"total":   len(entries),
		}, nil
	})

	t["plugin_widgets"] = rpc1(func(ctx context.Context, p struct {
		ChatID string `json:"chat_id"`
		// Structured requests structured (non-ANSI) zone output for web clients.
		Structured bool `json:"structured"`
	}) (any, error) {
		pm := h.Ag.PluginManager()
		if pm == nil {
			return map[string]any{"zones": map[string]string{}, "infos": []struct{}{}}, nil
		}
		h.pluginWidgetsMu.Lock()
		defer h.pluginWidgetsMu.Unlock()

		// Look up the session CWD using the chat_id sent by the CLI client.
		// Each CLI window has a session keyed by its working directory path.
		getCWD := func(cid string) string {
			cwd := ""
			if cid != "" && h.Ag.MultiSession() != nil {
				if sess, err := h.Ag.MultiSession().GetOrCreateSession("cli", cid); err == nil {
					cwd = sess.GetCurrentDir()
				}
			}
			return cwd
		}
		wr := pm.WidgetRegistry()

		// Structured output for web clients (spans with style semantics).
		if p.Structured {
			zones := plugin.RenderSessionWebWidgets(wr, getCWD, p.ChatID)
			return map[string]any{
				"zones": zones,
				"infos": pm.WidgetInfoForWorkDir(getCWD(p.ChatID)),
				"count": wr.Count(),
			}, nil
		}

		// Render per-workDir using shared function — same logic as WS push path.
		zones := plugin.RenderSessionWidgets(wr, getCWD, p.ChatID)
		return map[string]any{
			"zones": zones,
			"infos": pm.WidgetInfoForWorkDir(getCWD(p.ChatID)),
			"count": wr.Count(),
		}, nil
	})

	t["plugin_reload"] = rpc1(func(ctx context.Context, p struct {
		ID string `json:"id"`
	}) (any, error) {
		pm := h.Ag.PluginManager()
		if pm == nil {
			return nil, fmt.Errorf("plugin system not available")
		}
		if err := pm.Reload(context.Background(), p.ID); err != nil {
			return nil, err
		}
		// 热重载通知：reload 后必须广播 web_plugin_init，否则前端完全不知道
		// 插件变了 —— view 不重新注册、模块不重新 import，点多少次 reload 前端
		// 都跑旧代码（用户可感知的"热重载失效"）。仅对带 Web 声明的插件广播
		// ——纯后端插件广播空 decl 会让前端 activate 空 manifest 报校验错误。
		for _, e := range pm.ListPlugins() {
			if e.Manifest.ID == p.ID {
				hasWeb := e.Manifest.Web != nil && e.Manifest.Web.Entry != ""
				log.WithFields(map[string]any{
					"plugin":  p.ID,
					"has_web": hasWeb,
					"entry": func() string {
						if e.Manifest.Web != nil {
							return e.Manifest.Web.Entry
						}
						return ""
					}(),
					"state": string(e.State),
				}).Info("plugin_reload: broadcast check")
				if hasWeb {
					h.broadcastPluginEnablement(p.ID, true)
				}
				break
			}
		}
		return map[string]string{"status": "ok"}, nil
	})

	t["plugin_reload_all"] = rpc0err(func(ctx context.Context) (any, error) {
		pm := h.Ag.PluginManager()
		if pm == nil {
			return nil, fmt.Errorf("plugin system not available")
		}
		// Run ReloadAll with timeout — typically <5s, 30s max.
		// Since this RPC is dispatched from a concurrent agent command
		// (not readPump), synchronous execution does not cause TCP deadlock.
		resultCh := make(chan error, 1)
		go func() {
			resultCh <- pm.ReloadAll(context.Background())
		}()
		select {
		case err := <-resultCh:
			if err != nil {
				return nil, err
			}
			// 热重载通知：与 plugin_reload 相同，reload 完成后对所有带 Web 声明
			// 的插件广播 web_plugin_init（前端 bump token 重新 import 新模块）。
			for _, e := range pm.ListPlugins() {
				if e.Manifest.Web != nil && e.Manifest.Web.Entry != "" {
					h.broadcastPluginEnablement(e.Manifest.ID, true)
				}
			}
			return map[string]string{"status": "ok"}, nil
		case <-time.After(30 * time.Second):
			return map[string]string{"status": "timeout", "message": "reload still in progress"}, nil
		}
	})

	t["plugin_install"] = rpc1(func(ctx context.Context, p struct {
		SourceDir string `json:"source_dir"`
	}) (any, error) {
		pm := h.Ag.PluginManager()
		if pm == nil {
			return nil, fmt.Errorf("plugin system not available")
		}
		entry, err := pm.InstallPlugin(context.Background(), p.SourceDir)
		if err != nil {
			return nil, err
		}
		return map[string]string{
			"id":  entry.Manifest.ID,
			"dir": entry.Dir,
		}, nil
	})

	t["plugin_install_file"] = rpc1(func(ctx context.Context, p struct {
		ZipPath string `json:"zip_path"`
	}) (any, error) {
		pm := h.Ag.PluginManager()
		if pm == nil {
			return nil, fmt.Errorf("plugin system not available")
		}
		entry, err := pm.InstallPluginFromZip(context.Background(), p.ZipPath)
		if err != nil {
			return nil, err
		}
		return map[string]string{
			"id":  entry.Manifest.ID,
			"dir": entry.Dir,
		}, nil
	})

	t["plugin_uninstall"] = rpc1(func(ctx context.Context, p struct {
		ID string `json:"id"`
	}) (any, error) {
		pm := h.Ag.PluginManager()
		if pm == nil {
			return nil, fmt.Errorf("plugin system not available")
		}
		if err := pm.UninstallPlugin(context.Background(), p.ID); err != nil {
			return nil, err
		}
		return map[string]string{"status": "ok"}, nil
	})

	t["plugin_set_enabled"] = rpc1(func(ctx context.Context, p struct {
		ID      string `json:"id"`
		Enabled bool   `json:"enabled"`
	}) (any, error) {
		pm := h.Ag.PluginManager()
		if pm == nil {
			return nil, fmt.Errorf("plugin system not available")
		}
		if err := pm.SetPluginEnabled(context.Background(), p.ID, p.Enabled); err != nil {
			return nil, err
		}
		// Persist the disabled set to config so it survives restart.
		if h.Cfg != nil {
			h.Cfg.Plugins.DisabledPlugins = pm.DisabledIDs()
			_ = saveServerConfig(h.Cfg)
		}
		// 热加载/热卸载：广播给所有 web 客户端，前端实时激活/移除插件视图，
		// 无需刷新页面。禁用 → web_plugin_deactivate；启用 → web_plugin_init。
		h.broadcastPluginEnablement(p.ID, p.Enabled)
		return map[string]string{"status": "ok"}, nil
	})

	t["plugin_health"] = rpc0err(func(ctx context.Context) (any, error) {
		pm := h.Ag.PluginManager()
		if pm == nil {
			return nil, fmt.Errorf("plugin system not available")
		}
		results := pm.HealthCheck(context.Background())
		out := make(map[string]string, len(results))
		for id, err := range results {
			if err != nil {
				out[id] = err.Error()
			} else {
				out[id] = "ok"
			}
		}
		return out, nil
	})

	t["plugin_metrics"] = rpc0err(func(ctx context.Context) (any, error) {
		pm := h.Ag.PluginManager()
		if pm == nil {
			return nil, fmt.Errorf("plugin system not available")
		}
		return pm.Metrics(), nil
	})

	// web_plugin_list: 下发所有带 Web 声明的插件清单（贡献点 + 模块 URL + 权限）。
	// 单一门控：后端只做传输层检查（Web.Entry 非空），贡献点语义由前端 runtime 校验。
	t["web_plugin_list"] = rpc1(func(ctx context.Context, p struct {
		Rescan bool `json:"rescan"`
	}) (any, error) {
		pm := h.Ag.PluginManager()
		if pm == nil {
			return nil, fmt.Errorf("plugin system not available")
		}
		if p.Rescan {
			// 增量发现（见 plugin_status 注释）：绝不用 ReloadAll（DeactivateAll 超时）。
			if _, err := pm.Discover(ctx); err != nil {
				log.WithError(err).Warn("plugin rescan: discover failed")
			}
			if err := pm.ActivateAll(ctx); err != nil {
				log.WithError(err).Warn("plugin rescan: activate failed")
			}
		}
		type webPluginJSON struct {
			ID          string          `json:"id"`
			Name        string          `json:"name"`
			Version     string          `json:"version"`
			State       string          `json:"state"`
			Enabled     bool            `json:"enabled"`
			Permissions []string        `json:"permissions"`
			Entry       string          `json:"entry"`
			ModuleURL   string          `json:"module_url"`
			Contributes json.RawMessage `json:"contributes,omitempty"`
			// I18n 是插件**自带**的文案表（locale → key → text），原样透传给前端运行时，
			// 由 `ctx.i18n.t(key, fallback)` 解析（后端不解析其内容 —— 与 contributes 同一门控）。
			I18n json.RawMessage `json:"i18n,omitempty"`
		}
		var out []webPluginJSON
		for _, e := range pm.ListPlugins() {
			if e.Manifest.Web == nil || e.Manifest.Web.Entry == "" {
				continue // 纯后端插件，无前端模块
			}
			moduleURL := fmt.Sprintf("/plugins/%s/web/%s", e.Manifest.ID, strings.TrimPrefix(e.Manifest.Web.Entry, "/"))
			out = append(out, webPluginJSON{
				ID:          e.Manifest.ID,
				Name:        e.Manifest.Name,
				Version:     e.Manifest.Version,
				State:       string(e.State),
				Enabled:     e.State == plugin.StateActive,
				Permissions: e.Manifest.Permissions,
				Entry:       e.Manifest.Web.Entry,
				ModuleURL:   moduleURL,
				Contributes: e.Manifest.Web.Contributes,
				I18n:        e.Manifest.Web.I18n,
			})
		}
		return map[string]any{"plugins": out}, nil
	})

	// web_plugin_rpc: 前端插件调用后端方法（JSON-RPC 2.0 单方法）。
	// 方法名带 "pluginId." 前缀 → 路由到对应后端插件；否则走核心 RPC 表。
	t["web_plugin_rpc"] = rpc1(func(ctx context.Context, p struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}) (any, error) {
		if p.Method == "" {
			return nil, fmt.Errorf("method is required")
		}
		// 核心方法：复用现有 RPC 表（无插件前缀）。
		if !strings.Contains(p.Method, ".") {
			if handler, ok := t[p.Method]; ok {
				return handler(ctx, p.Params)
			}
			return nil, fmt.Errorf("unknown method: %s", p.Method)
		}
		// 后端插件方法：<pluginId>.<method> → 直调插件进程（stdio RPC）。
		// 注意：plugin ID 本身可含点号（如 "xbot.git-fancy"），所以不能用
		// SplitN(".") 拆——那会把 "xbot.git-fancy.status" 拆成 "xbot"。
		// 正确做法：遍历已激活插件，按最长 pluginID 前缀匹配。
		pm := h.Ag.PluginManager()
		if pm == nil {
			return nil, fmt.Errorf("plugin system not available")
		}
		pluginID, method, err := resolvePluginRPCMethod(pm, p.Method)
		if err != nil {
			return nil, err
		}
		// 注入 session CWD：前端传 {channel, chatID} → 解析 session 当前目录，
		// 追加到 params（git-fancy 在 session CWD 下执行 git 命令）。
		params := p.Params
		if len(p.Params) > 0 {
			var pmap map[string]any
			if err := json.Unmarshal(p.Params, &pmap); err == nil {
				chatID, _ := pmap["chatID"].(string)
				if chatID != "" && h.Ag.MultiSession() != nil {
					channel, _ := pmap["channel"].(string)
					if sess, err := h.Ag.MultiSession().GetOrCreateSession(channel, chatID); err == nil {
						pmap["cwd"] = sess.GetCurrentDir()
					}
				}
				if data, err := json.Marshal(pmap); err == nil {
					params = data
				}
			}
		}
		result, callErr := pm.CallPluginRPC(ctx, pluginID, method, params)
		if callErr != nil {
			return nil, callErr
		}
		return result, nil
	})

	// plugin_config: 返回插件配置的声明 schema + 当前值（默认值合并用户配置）。
	// 覆盖所有带配置声明的插件（Go/script/stdio 的 contributes.configuration，
	// 以及前端插件 web.contributes 里的 'setting' 贡献点）。
	t["plugin_config"] = rpc1(func(ctx context.Context, p struct {
		ID string `json:"id"`
	}) (any, error) {
		pm := h.Ag.PluginManager()
		if pm == nil {
			return nil, fmt.Errorf("plugin system not available")
		}
		cs := pm.ConfigStore()
		type propJSON struct {
			Type        string                `json:"type"`
			Label       string                `json:"label,omitempty"`
			Description string                `json:"description,omitempty"`
			Default     any                   `json:"default,omitempty"`
			Options     []plugin.ConfigOption `json:"options,omitempty"`
			Section     string                `json:"section,omitempty"`
			Secret      bool                  `json:"secret,omitempty"`
			Placeholder string                `json:"placeholder,omitempty"`
			Required    bool                  `json:"required,omitempty"`
			Minimum     *float64              `json:"minimum,omitempty"`
			Maximum     *float64              `json:"maximum,omitempty"`
		}
		type configJSON struct {
			ID         string              `json:"id"`
			Name       string              `json:"name"`
			Title      string              `json:"title"`
			Runtime    string              `json:"runtime"`
			Enabled    bool                `json:"enabled"`
			Properties map[string]propJSON `json:"properties"`
			Values     map[string]any      `json:"values"`
		}
		var out []configJSON
		for _, e := range pm.ListPlugins() {
			if p.ID != "" && e.Manifest.ID != p.ID {
				continue
			}
			schema := plugin.ConfigSchema(e.Manifest)
			if schema == nil {
				continue
			}
			user, err := cs.Load(e.Manifest.ID)
			if err != nil {
				log.WithError(err).Warn("plugin_config: load config failed")
				user = map[string]any{}
			}
			values := make(map[string]any, len(schema.Properties))
			for k, prop := range schema.Properties {
				if prop.Default != nil {
					values[k] = prop.Default
				}
			}
			for k, v := range user {
				values[k] = v
			}
			props := make(map[string]propJSON, len(schema.Properties))
			for k, prop := range schema.Properties {
				props[k] = propJSON{
					Type:        prop.Type,
					Label:       prop.Label,
					Description: prop.Description,
					Default:     prop.Default,
					Options:     prop.Options,
					Section:     prop.Section,
					Secret:      prop.Secret,
					Placeholder: prop.Placeholder,
					Required:    prop.Required,
					Minimum:     prop.Minimum,
					Maximum:     prop.Maximum,
				}
			}
			out = append(out, configJSON{
				ID:         e.Manifest.ID,
				Name:       e.Manifest.Name,
				Title:      schema.Title,
				Runtime:    string(e.Manifest.Runtime),
				Enabled:    e.State == plugin.StateActive,
				Properties: props,
				Values:     values,
			})
		}
		if p.ID != "" && len(out) == 0 {
			return nil, fmt.Errorf("%w: %s", plugin.ErrPluginNotFound, p.ID)
		}
		return map[string]any{"plugins": out}, nil
	})

	// plugin_config_set: 更新单个插件配置键，持久化并广播到所有 web 客户端
	// （前端插件触发 onConfigChange）。Go/stdio 插件通过 context OnConfigChanged
	// 订阅自动收到；script 插件每次运行从 XBOT_PLUGIN_CONFIG 读取最新值。
	t["plugin_config_set"] = rpc1(func(ctx context.Context, p struct {
		ID    string          `json:"id"`
		Key   string          `json:"key"`
		Value json.RawMessage `json:"value"`
	}) (any, error) {
		pm := h.Ag.PluginManager()
		if pm == nil {
			return nil, fmt.Errorf("plugin system not available")
		}
		if p.ID == "" || p.Key == "" {
			return nil, fmt.Errorf("id and key are required")
		}
		entry, ok := pm.GetPlugin(p.ID)
		if !ok {
			return nil, fmt.Errorf("%w: %s", plugin.ErrPluginNotFound, p.ID)
		}
		var val any
		if err := json.Unmarshal(p.Value, &val); err != nil {
			return nil, fmt.Errorf("invalid value for %s: %w", p.Key, err)
		}
		// Validate key against the declared schema when present.
		if schema := plugin.ConfigSchema(entry.Manifest); schema != nil {
			prop, exists := schema.Properties[p.Key]
			if !exists {
				return nil, fmt.Errorf("unknown config key %q for plugin %q", p.Key, p.ID)
			}
			switch prop.Type {
			case "boolean":
				if _, ok := val.(bool); !ok {
					return nil, fmt.Errorf("config %s: expected boolean", p.Key)
				}
			case "number":
				if _, ok := val.(float64); !ok {
					return nil, fmt.Errorf("config %s: expected number", p.Key)
				}
			}
		}
		if err := pm.ConfigStore().Update(p.ID, p.Key, val); err != nil {
			return nil, err
		}
		// Recompute merged values for the broadcast. values is unconditionally
		// initialized — a plugin with no config schema (schema == nil) still has
		// user values, and writing to a nil map panics (nil map panic on
		// plugin_config_set for schema-less plugins).
		schema := plugin.ConfigSchema(entry.Manifest)
		user, _ := pm.ConfigStore().Load(p.ID)
		values := map[string]any{}
		if schema != nil {
			for k, prop := range schema.Properties {
				if prop.Default != nil {
					values[k] = prop.Default
				}
			}
		}
		for k, v := range user {
			values[k] = v
		}
		h.broadcastPluginConfigChanged(p.ID, values)
		return map[string]any{"status": "ok", "key": p.Key}, nil
	})
}

// pluginLister is the minimal interface resolvePluginRPCMethod needs (a real
// *plugin.PluginManager satisfies it) — kept narrow so tests can inject a fake.
type pluginLister interface {
	ListPlugins() []*plugin.PluginEntry
}

// resolvePluginRPCMethod splits a "pluginId.method" string into its plugin ID
// and sub-method by longest pluginID prefix match against ACTIVE plugins.
//
// A naive strings.SplitN(method, ".", 2) is WRONG here: plugin IDs themselves
// contain dots (e.g. "xbot.git-fancy"), so "xbot.git-fancy.status" would be
// split into pluginID="xbot" + method="git-fancy.status" — producing the
// misleading "plugin not active: xbot" error. Matching against the known set
// of active plugin IDs (longest prefix wins) is unambiguous.
func resolvePluginRPCMethod(pm pluginLister, method string) (string, string, error) {
	bestID := ""
	for _, e := range pm.ListPlugins() {
		if e.State != plugin.StateActive {
			continue
		}
		id := e.Manifest.ID
		if id != "" && strings.HasPrefix(method, id+".") && len(id) > len(bestID) {
			bestID = id
		}
	}
	if bestID == "" {
		return "", "", fmt.Errorf("plugin not active: %s", method)
	}
	return bestID, strings.TrimPrefix(method, bestID+"."), nil
}

// HandleCLIRPC dispatches RPC requests from CLI RemoteBackend clients.
func HandleCLIRPC(table RPCTable, method string, params json.RawMessage, senderID string) (json.RawMessage, error) {
	// CLI path: admin is a role, not a business identity. All CLI
	// subscriptions/settings live under cliSenderID.
	bizID := senderID
	if senderID == adminSenderID || senderID == cliSenderID {
		bizID = cliSenderID
	}
	// Multi-user removal: the CLI WS channel is always a trusted local
	// operator — role is unconditionally "admin" and userID collapses to
	// the single operator (1). The IdentityResolver lookup is gone.
	ctx := WithRPCCtxResolved(context.Background(), senderID, bizID, 1, "admin")
	return table.Dispatch(ctx, method, params)
}

// ── Complex subscription handlers (extracted for readability) ──

func (h *RPCContext) listSubscriptions(ctx context.Context) ([]channel.Subscription, error) {
	svc, err := h.requireSubscriptionSvc()
	if err != nil {
		return []channel.Subscription{}, nil
	}
	subs, err := svc.List(cliSenderID)
	if err != nil {
		return nil, err
	}
	result := make([]channel.Subscription, len(subs))
	for i, s := range subs {
		// PerModelConfigs is populated from the subscription_models table by the
		// storage layer (loadPerModelConfigs, v42); no merge needed here.
		result[i] = subToChannel(s)
	}
	return result, nil
}

func (h *RPCContext) getDefaultSubscription(ctx context.Context) (*channel.Subscription, error) {
	svc, err := h.requireSubscriptionSvc()
	if err != nil {
		return nil, nil
	}
	// Single operator (multi-user removal): the default model lives in the
	// user_default_model row owned by the operator sender ('cli_user' after
	// the v63 sender collapse).
	sub, err := svc.GetDefault(cliSenderID)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, nil
	}
	ch := subToChannel(sub)
	return &ch, nil
}

func (h *RPCContext) updateSubscription(ctx context.Context, p struct {
	ID  string `json:"id"`
	Sub struct {
		Name            string                           `json:"name"`
		Provider        string                           `json:"provider"`
		BaseURL         string                           `json:"base_url"`
		APIKey          string                           `json:"api_key"`
		Model           string                           `json:"model"`
		Active          bool                             `json:"active"`
		MaxOutputTokens int                              `json:"max_output_tokens"`
		ThinkingMode    string                           `json:"thinking_mode"`
		APIType         string                           `json:"api_type"`
		PerModelConfigs map[string]common.PerModelConfig `json:"per_model_configs"`
	} `json:"sub"`
}) error {
	bizID := rpcBizID(ctx)
	svc, err := h.requireSubscriptionSvc()
	if err != nil {
		return err
	}
	existing, err := svc.Get(p.ID)
	if err != nil {
		return err
	}
	if !h.subOwnedByUser(ctx, svc, existing) {
		return fmt.Errorf("subscription not found")
	}
	// Start from existing subscription — client never has unmasked credentials,
	// so we preserve all existing fields and only accept intentional changes.
	dbSub := &common.LLMSubscription{
		ID: existing.ID, SenderID: existing.SenderID,
		Name: existing.Name, Provider: existing.Provider, BaseURL: existing.BaseURL,
		APIKey: existing.APIKey, Model: existing.Model,
		MaxOutputTokens: existing.MaxOutputTokens,
		MaxContext:      existing.MaxContext,
		ThinkingMode:    existing.ThinkingMode, APIType: existing.APIType, IsDefault: existing.IsDefault,
		PerModelConfigs: existing.PerModelConfigs,
		CreatedAt:       existing.CreatedAt, UpdatedAt: existing.UpdatedAt,
	}
	// --- Accept only fields the client can legitimately change ---
	// PerModelConfigs: always accept (max_context per model)
	if p.Sub.PerModelConfigs != nil {
		dbSub.PerModelConfigs = p.Sub.PerModelConfigs
	}
	// Name: accept if non-empty
	if strings.TrimSpace(p.Sub.Name) != "" {
		dbSub.Name = p.Sub.Name
	}
	// ThinkingMode: always accept
	dbSub.ThinkingMode = p.Sub.ThinkingMode
	// APIType: always accept
	dbSub.APIType = p.Sub.APIType
	// MaxOutputTokens: always accept
	dbSub.MaxOutputTokens = p.Sub.MaxOutputTokens
	// Provider: accept only if non-empty AND non-masked
	if strings.TrimSpace(p.Sub.Provider) != "" && !strings.Contains(p.Sub.Provider, "****") {
		dbSub.Provider = p.Sub.Provider
	}
	// BaseURL: accept only if non-empty AND non-masked
	if strings.TrimSpace(p.Sub.BaseURL) != "" && !strings.Contains(p.Sub.BaseURL, "****") {
		dbSub.BaseURL = p.Sub.BaseURL
	}
	// APIKey: accept only if non-masked (real key from sub panel edit)
	if p.Sub.APIKey != "" && !strings.HasSuffix(p.Sub.APIKey, "****") {
		dbSub.APIKey = p.Sub.APIKey
	}
	// PerModelConfigs are persisted to the subscription_models table (v42 sole source).
	// Update() no longer writes the JSON column, so persist them explicitly when provided.
	if p.Sub.PerModelConfigs != nil {
		if err := svc.UpdatePerModelConfigs(dbSub.ID, p.Sub.PerModelConfigs); err != nil {
			return fmt.Errorf("update per-model configs: %w", err)
		}
	}
	if err := svc.Update(dbSub); err != nil {
		return err
	}
	// Use InvalidateSender (user-level only) instead of Invalidate (all sessions).
	// Updating a subscription's fields (name, model, key) should NOT wipe every
	// session's per-session LLM override. Only the user-level default is affected.
	h.Ag.LLMFactory().InvalidateSender(existing.SenderID)
	// Drop the new-path client cache for this subscription so ResolveLLM rebuilds
	// the client with the updated credentials/base_url/config.
	h.Ag.LLMFactory().InvalidateSubscription(dbSub.ID)
	// If this subscription is the user's default (per user_default_model), re-switch
	// the user-level entry so defaultLLM picks up the updated fields immediately.
	if udm, _ := svc.GetUserDefaultModel(existing.SenderID); udm != nil && udm.SubscriptionID == existing.ID {
		if err := h.Ag.LLMFactory().SwitchSubscription(bizID, dbSub, ""); err != nil {
			return err
		}
	}
	return nil
}

func (h *RPCContext) setDefaultSubscription(ctx context.Context, p struct {
	ID     string `json:"id"`
	ChatID string `json:"chat_id"`
	// Channel is the physical channel of the target session (e.g. "web" for a
	// web session, "cli" for a CLI session). Defaults to "cli" for backward
	// compatibility with existing callers. The per-session tenants mapping is
	// keyed by (channel, chat_id) — persisting a web session under the
	// hardcoded "cli" made the mapping land in the wrong channel row.
	Channel string `json:"channel"`
}) error {
	bizID := rpcBizID(ctx)
	svc, err := h.requireSubscriptionSvc()
	if err != nil {
		return err
	}
	if strings.TrimSpace(p.ID) == "" {
		return fmt.Errorf("subscription id is required")
	}
	sub, err := svc.Get(p.ID)
	if err != nil {
		return err
	}
	if sub == nil {
		return fmt.Errorf("subscription not found")
	}
	if !h.subOwnedByUser(ctx, svc, sub) {
		return fmt.Errorf("subscription not found")
	}
	if p.ChatID != "" {
		channel := p.Channel
		if channel == "" {
			channel = "cli"
		}
		// Per-session switch: update per-chat cache AND persist to DB
		// so the session→subscription mapping survives server restarts.
		// SetSessionLLM resolves a NON-EMPTY model (user_default_model →
		// sub.Model → first enabled model row) — never writes an empty model
		// ("任何时候禁止会话绑定的模型为空": an empty-model binding makes
		// ResolveLLM follow the user-level default on every call — the model
		// drifts whenever another session switches the user default).
		if err := h.Ag.LLMFactory().SetSessionLLM(bizID, p.ChatID, channel, sub); err != nil {
			// SetSessionLLM refuses to write when NO model is derivable at all
			// (picker-style sub with no model rows). Fall back to a direct write
			// ONLY when a non-empty model is available; otherwise fail loudly.
			resolvedModel := sub.Model
			if resolvedModel == "" {
				if svc, gerr := h.requireSubscriptionSvc(); gerr == nil {
					if udm, uerr := svc.GetUserDefaultModel(bizID); uerr == nil && udm != nil && udm.Model != "" {
						resolvedModel = udm.Model
					}
				}
			}
			if resolvedModel == "" {
				return fmt.Errorf("subscription %s has no selectable model (empty Model column and no user default) — cannot bind session %s", sub.ID, p.ChatID)
			}
			if ms := h.Ag.MultiSession(); ms != nil && ms.Store() != nil {
				if err := ms.Store().Tenant().SetTenantSubscription(channel, p.ChatID, sub.ID, resolvedModel); err != nil {
					log.WithError(err).Warn("RPC setDefaultSubscription: SetTenantSubscription failed")
				}
			}
		}
		return nil
	}
	// Global switch: update DB default + set per-user LLM.
	// Use InvalidateSender (NOT Invalidate) to preserve per-chat entries —
	// other sessions with their own per-session subscriptions must not be
	// affected by this global switch.
	if err := svc.SetDefault(p.ID); err != nil {
		return err
	}
	// Set user_default_model with empty model — the user picks a model
	// from the panel, which updates user_default_model via SelectModel.
	if err := h.Ag.LLMFactory().SetUserDefaultModel(bizID, sub.ID, ""); err != nil {
		log.WithError(err).Warn("RPC setDefaultSubscription: SetUserDefaultModel failed")
	}
	h.Ag.LLMFactory().InvalidateSender(bizID)
	return h.Ag.LLMFactory().SwitchSubscription(bizID, sub, "")
}

func (h *RPCContext) setSubscriptionModel(ctx context.Context, p struct {
	ID    string `json:"id"`
	Model string `json:"model"`
}) error {
	svc, err := h.requireSubscriptionSvc()
	if err != nil {
		return err
	}
	sub, err := svc.Get(p.ID)
	if err != nil {
		return err
	}
	if !h.subOwnedByUser(ctx, svc, sub) {
		return fmt.Errorf("subscription not found")
	}
	if err := svc.SetModel(p.ID, p.Model); err != nil {
		return err
	}
	// Invalidate the subscription client cache unconditionally — SetModel
	// changed the subscription's Model, and a cached client built with the
	// old model must not survive any caller path (per-subscription CRUD rule).
	h.Ag.LLMFactory().InvalidateSubscription(p.ID)
	updated, err := svc.Get(p.ID)
	if err != nil {
		return err
	}
	if updated != nil {
		// Single operator (multi-user removal): resolve the default from the
		// operator sender row (v63 collapsed every sender to 'cli_user').
		def, _ := svc.GetDefault(cliSenderID)
		if def != nil && def.ID == updated.ID {
			h.Ag.LLMFactory().InvalidateSender(updated.SenderID)
			if err := h.Ag.LLMFactory().SwitchSubscription(updated.SenderID, updated, ""); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *RPCContext) listTenants(ctx context.Context) (any, error) {
	bizID := rpcBizID(ctx)
	if h.Ag.MultiSession() == nil {
		return []struct{}{}, nil
	}
	if h.Ag.MultiSession().Store() == nil {
		return []struct{}{}, nil
	}
	tenants, err := h.Ag.MultiSession().Store().Tenant().ListTenants()
	if err != nil {
		return nil, err
	}
	if !isAdmin(ctx) {
		var userTenants []common.TenantInfo
		for _, t := range tenants {
			if t.ChatID == bizID {
				userTenants = append(userTenants, t)
			}
		}
		tenants = userTenants
	}
	tenants = slices.DeleteFunc(tenants, func(t common.TenantInfo) bool {
		return t.Channel == "agent"
	})
	type tenantJSON struct {
		ID           int64  `json:"id"`
		Channel      string `json:"channel"`
		ChatID       string `json:"chat_id"`
		Label        string `json:"label,omitempty"`
		Model        string `json:"model,omitempty"`
		CreatedAt    string `json:"created_at"`
		LastActiveAt string `json:"last_active_at"`
	}
	result := make([]tenantJSON, len(tenants))
	for i, t := range tenants {
		result[i] = tenantJSON{t.ID, t.Channel, t.ChatID, t.Label, t.Model, t.CreatedAt.Format(time.RFC3339), t.LastActiveAt.Format(time.RFC3339)}
	}
	return result, nil
}

// ── Runner CRUD ──

func registerRunnerHandlers(t RPCTable, h *RPCContext) {
	// runner_create registers (or re-keys) a runner and returns the command to
	// run on that machine. Single-operator design: no owner column.
	t["runner_create"] = rpc1(func(ctx context.Context, p struct {
		Name        string `json:"name"`
		Mode        string `json:"mode"`
		DockerImage string `json:"docker_image"`
		Workspace   string `json:"workspace"`
		LLMProvider string `json:"llm_provider"`
		LLMAPIKey   string `json:"llm_api_key"`
		LLMModel    string `json:"llm_model"`
		LLMBaseURL  string `json:"llm_base_url"`
	}) (any, error) {
		store := tools.GetRunnerStore()
		if store == nil {
			return nil, fmt.Errorf("runner management not configured")
		}
		if router, ok := tools.GetSandbox().(*tools.SandboxRouter); ok {
			router.EnsureRemote()
		}
		llm := tools.RunnerLLMSettings{Provider: p.LLMProvider, APIKey: p.LLMAPIKey, Model: p.LLMModel, BaseURL: p.LLMBaseURL}
		token, err := store.Create(p.Name, p.Mode, p.DockerImage, p.Workspace, llm)
		if err != nil {
			return nil, err
		}
		mode, _ := tools.NormalizeRunnerMode(p.Mode)
		return map[string]string{
			"name":    p.Name,
			"token":   token,
			"command": buildRunnerConnectCmd(h.Cfg, p.Name, token, mode, p.DockerImage, p.Workspace, llm),
		}, nil
	})

	// runner_list returns every managed machine (never credentials).
	t["runner_list"] = rpc0err(func(ctx context.Context) (any, error) {
		runners, err := tools.ListAllRunners()
		if err != nil {
			return nil, err
		}
		return map[string]any{"runners": runners}, nil
	})

	// runner_registry annotates every registry row against the caller's managed
	// set (`managed` = the operator's machine list in the management view).
	//
	// Single authority: the registry is what both the management view and the
	// execution-target picker read; `managed` only classifies rows
	// (managed / live / orphan). Read-only — orphan rows are *reported*
	// (`orphans`) so the management view can list and delete them explicitly;
	// the server never silently drops rows the operator has not confirmed.
	t["runner_registry"] = rpc1(func(ctx context.Context, p struct {
		Managed []string `json:"managed"`
	}) (any, error) {
		store := tools.GetRunnerStore()
		if store == nil {
			return nil, fmt.Errorf("runner management not configured")
		}
		var tenantStore storage.TenantStore
		if h.Ag != nil && h.Ag.MultiSession() != nil && h.Ag.MultiSession().Store() != nil {
			tenantStore = h.Ag.MultiSession().Store().Tenant()
		}
		return tools.BuildRunnerRegistryFromStore(store, tenantStore, p.Managed)
	})

	// runner_delete removes a runner and drops its live connection.
	t["runner_delete"] = rpc1void(func(ctx context.Context, p struct {
		Name string `json:"name"`
	}) error {
		store := tools.GetRunnerStore()
		if store == nil {
			return fmt.Errorf("runner management not configured")
		}
		if router, ok := tools.GetSandbox().(*tools.SandboxRouter); ok {
			router.DisconnectRunner(p.Name)
		}
		return store.Delete(p.Name)
	})

	// runner_rename renames a runner (session bindings follow the new name).
	t["runner_rename"] = rpc1void(func(ctx context.Context, p struct {
		OldName string `json:"old_name"`
		NewName string `json:"new_name"`
	}) error {
		store := tools.GetRunnerStore()
		if store == nil {
			return fmt.Errorf("runner management not configured")
		}
		return store.Rename(p.OldName, p.NewName)
	})

	// runner_session_get reports the machine a session is bound to.
	t["runner_session_get"] = rpc1(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
	}) (any, error) {
		router, ok := tools.GetSandbox().(*tools.SandboxRouter)
		if !ok || router == nil {
			return nil, fmt.Errorf("remote runner support is not available")
		}
		if p.ChatID == "" {
			return nil, fmt.Errorf("chat_id is required")
		}
		name := router.GetSessionRunner(sessionaddr.Key(p.Channel, p.ChatID))
		return map[string]any{"name": name, "online": name != "" && router.IsRunnerOnline(name)}, nil
	})

	// runner_session_set binds a session to a machine ("" = back to the local host).
	t["runner_session_set"] = rpc1void(func(ctx context.Context, p struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
		Name    string `json:"name"`
	}) error {
		router, ok := tools.GetSandbox().(*tools.SandboxRouter)
		if !ok || router == nil {
			return fmt.Errorf("remote runner support is not available")
		}
		if p.ChatID == "" {
			return fmt.Errorf("chat_id is required")
		}
		return router.SetSessionRunner(sessionaddr.Key(p.Channel, p.ChatID), p.Name)
	})

}

// --- Registry RPC handlers ---

func registerRegistryHandlers(t RPCTable, h *RPCContext) {

	t["registry_search"] = rpc1(func(ctx context.Context, p struct {
		Query   string `json:"query"`
		Type    string `json:"type"`    // optional filter: skill/agent/plugin/package
		Refresh bool   `json:"refresh"` // force git pull instead of using cache
	}) (any, error) {
		xbotHome := config.XbotHome()
		var idx *registry.Index
		var err error
		if p.Refresh {
			idx, err = registry.Refresh(xbotHome)
		} else {
			idx, err = registry.Fetch(xbotHome)
		}
		if err != nil {
			return nil, err
		}
		results := registry.Search(idx, p.Query)
		if p.Type != "" {
			var filtered []registry.Entry
			for _, e := range results {
				if e.Type == p.Type {
					filtered = append(filtered, e)
				}
			}
			results = filtered
		}
		return map[string]any{"items": results}, nil
	})

	t["registry_install"] = rpc1(func(ctx context.Context, p struct {
		Name  string `json:"name"`
		Force bool   `json:"force"`
	}) (any, error) {
		xbotHome := config.XbotHome()
		workDir := h.Cfg.Agent.WorkDir
		if workDir == "" {
			workDir = xbotHome
		}
		senderID := rpcAuthID(ctx)

		idx, err := registry.Fetch(xbotHome)
		if err != nil {
			return nil, err
		}
		entry := registry.FindEntry(idx, p.Name)
		if entry == nil {
			return nil, fmt.Errorf("item %q not found in any registry", p.Name)
		}

		if p.Force {
			registryRemove(xbotHome, workDir, senderID, entry.Type, entry.Name)
		}

		if err := registry.Install(xbotHome, workDir, senderID, entry); err != nil {
			return nil, err
		}
		return map[string]any{
			"type":    entry.Type,
			"name":    entry.Name,
			"version": entry.Version,
		}, nil
	})

	t["registry_list_installed"] = rpc1(func(ctx context.Context, p struct {
		Type string `json:"type"` // optional filter
	}) (any, error) {
		xbotHome := config.XbotHome()
		workDir := h.Cfg.Agent.WorkDir
		if workDir == "" {
			workDir = xbotHome
		}
		senderID := rpcAuthID(ctx)

		type installedItem struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		var items []installedItem

		if p.Type == "" || p.Type == "skill" {
			for _, n := range listUserInstalled(xbotHome, workDir, senderID, "skill") {
				items = append(items, installedItem{Type: "skill", Name: n})
			}
		}
		if p.Type == "" || p.Type == "agent" {
			for _, n := range listUserInstalled(xbotHome, workDir, senderID, "agent") {
				items = append(items, installedItem{Type: "agent", Name: n})
			}
		}
		if p.Type == "" || p.Type == "plugin" {
			for _, n := range listUserInstalled(xbotHome, workDir, senderID, "plugin") {
				items = append(items, installedItem{Type: "plugin", Name: n})
			}
		}
		return map[string]any{"items": items}, nil
	})

	t["registry_config_list"] = rpc1(func(ctx context.Context, p struct{}) (any, error) {
		xbotHome := config.XbotHome()
		cfg, err := registry.LoadConfig(xbotHome)
		if err != nil {
			return nil, err
		}
		return map[string]any{"registries": cfg.Registries}, nil
	})

	t["registry_config_add"] = rpc1(func(ctx context.Context, p struct {
		Name   string `json:"name"`
		URL    string `json:"url"`
		Branch string `json:"branch"`
	}) (any, error) {
		xbotHome := config.XbotHome()
		if p.Name == "" || p.URL == "" {
			return nil, fmt.Errorf("name and url are required")
		}
		if err := registry.AddRegistry(xbotHome, p.Name, p.URL, p.Branch); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	})

	t["registry_config_remove"] = rpc1(func(ctx context.Context, p struct {
		Name string `json:"name"`
	}) (any, error) {
		xbotHome := config.XbotHome()
		if p.Name == "" {
			return nil, fmt.Errorf("name is required")
		}
		if err := registry.RemoveRegistry(xbotHome, p.Name); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	})

	t["registry_uninstall"] = rpc1(func(ctx context.Context, p struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}) (any, error) {
		if p.Name == "" {
			return nil, fmt.Errorf("name is required")
		}
		xbotHome := config.XbotHome()
		senderID := rpcAuthID(ctx)

		switch p.Type {
		case "skill":
			rm := h.Ag.RegistryManager()
			if rm == nil {
				return nil, fmt.Errorf("registry manager not initialized")
			}
			if err := rm.UninstallSkill(p.Name, senderID); err != nil {
				return nil, err
			}
		case "agent":
			rm := h.Ag.RegistryManager()
			if rm == nil {
				return nil, fmt.Errorf("registry manager not initialized")
			}
			if err := rm.UninstallAgent(p.Name, senderID); err != nil {
				return nil, err
			}
		case "plugin":
			// Resolve the plugin ID (manifest id or directory name), then
			// uninstall through the plugin manager for proper deactivation
			// (hooks/widgets/runtime torn down before files are removed).
			id := resolveInstalledPluginID(xbotHome, p.Name)
			if id == "" {
				return nil, fmt.Errorf("plugin %q is not installed", p.Name)
			}
			if pm := h.Ag.PluginManager(); pm != nil {
				if err := pm.UninstallPlugin(ctx, id); err != nil {
					return nil, err
				}
			} else {
				_ = os.RemoveAll(filepath.Join(xbotHome, "plugins", id))
			}
		default:
			return nil, fmt.Errorf("unknown type %q (expected skill, agent, or plugin)", p.Type)
		}
		return map[string]any{"ok": true}, nil
	})
}

// resolveInstalledPluginID maps a user-supplied plugin name (directory name or
// manifest id) to the plugin's install directory name (== its manifest id).
// Returns "" when no installed plugin matches.
func resolveInstalledPluginID(xbotHome, name string) string {
	pluginsDir := filepath.Join(xbotHome, "plugins")
	// Direct directory match (covers name == id, the common case).
	if info, err := os.Stat(filepath.Join(pluginsDir, name)); err == nil && info.IsDir() {
		return name
	}
	// Scan manifests for a matching id (name may be the id while the dir
	// differs, or vice versa).
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(pluginsDir, e.Name(), "plugin.json"))
		if err != nil {
			continue
		}
		var m struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(data, &m) == nil && m.ID == name {
			return e.Name()
		}
	}
	return ""
}

// registryRemove removes an installed item by type and name.
func registryRemove(xbotHome, workDir, senderID, itemType, name string) {
	switch itemType {
	case "skill":
		_ = os.RemoveAll(filepath.Join(tools.UserSkillsRoot(workDir, senderID), name))
	case "agent":
		_ = os.Remove(filepath.Join(tools.UserAgentsRoot(workDir, senderID), name+".md"))
	case "plugin":
		_ = os.RemoveAll(filepath.Join(xbotHome, "plugins", name))
	}
}

// listUserInstalled returns names of installed items of the given type.
func listUserInstalled(xbotHome, workDir, senderID, itemType string) []string {
	var dir string
	switch itemType {
	case "skill":
		dir = tools.UserSkillsRoot(workDir, senderID)
	case "agent":
		dir = tools.UserAgentsRoot(workDir, senderID)
	case "plugin":
		dir = filepath.Join(xbotHome, "plugins")
	default:
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	seen := make(map[string]bool)
	var names []string
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	for _, e := range entries {
		switch itemType {
		case "agent":
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
				add(strings.TrimSuffix(e.Name(), ".md"))
			}
		case "plugin":
			// Only count real plugins (dirs containing plugin.json) and report
			// the manifest id — registry entries use ids, so installed status
			// matches correctly (e.g. xbot.ssh-runner, not the repo dir name).
			if !e.IsDir() {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, e.Name(), "plugin.json"))
			if err != nil {
				continue
			}
			var m struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(data, &m) == nil && m.ID != "" {
				add(m.ID)
			} else {
				add(e.Name())
			}
		default: // skill
			if e.IsDir() {
				add(e.Name())
			}
		}
	}
	return names
}

// ── Helpers ──

func subToChannel(s *common.LLMSubscription) channel.Subscription {
	return channel.Subscription{
		ID: s.ID, Name: s.Name, Provider: s.Provider,
		BaseURL: s.BaseURL, APIKey: maskAPIKey(s.APIKey),
		Model: s.Model, Active: s.IsDefault, Enabled: s.Enabled,
		MaxOutputTokens: s.MaxOutputTokens, MaxContext: s.MaxContext,
		ThinkingMode:    s.ThinkingMode,
		APIType:         s.APIType,
		PerModelConfigs: s.PerModelConfigs,
	}
}

// historyRecordToExported converts a raw append-only history record
// (session_messages row) to the portable export format.
func historyRecordToExported(r common.HistoryRecord) protocol.ExportedRecord {
	rec := protocol.ExportedRecord{
		HistoryID:       r.HistoryID,
		RecordType:      string(r.Type),
		TargetHistoryID: r.TargetHistoryID,
		RecordData:      r.Data,
		CreatedAt:       r.CreatedAt,
	}
	if r.Type == common.HistoryRecordMessage {
		m := r.Message
		rec.Role = m.Role
		rec.Content = m.Content
		rec.ToolCallID = m.ToolCallID
		rec.ToolName = m.ToolName
		rec.ToolArguments = m.ToolArguments
		rec.Detail = m.Detail
		rec.Reasoning = m.ReasoningContent
		rec.DisplayOnly = m.DisplayOnly
		rec.TurnID = m.TurnID
		if len(m.ToolCalls) > 0 {
			if data, err := json.Marshal(m.ToolCalls); err == nil {
				rec.ToolCalls = data
			}
		}
	}
	return rec
}

type bgTaskJSON struct {
	ID         string `json:"id"`
	Command    string `json:"command"`
	Status     string `json:"status"`
	StartedAt  string `json:"started_at"`
	FinishedAt string `json:"finished_at,omitempty"`
	Output     string `json:"output"`
	ExitCode   int    `json:"exit_code"`
	Error      string `json:"error,omitempty"`
}

func marshalBgTasks(tasks []*tools.BackgroundTask) []bgTaskJSON {
	result := make([]bgTaskJSON, len(tasks))
	for i, t := range tasks {
		// CurrentOutput: locked read — the Adopt ticker and Start-path outputBuf
		// mutate Output under t.mu; a plain field read races them (go test -race).
		result[i] = bgTaskJSON{t.ID, t.Command, string(t.Status), t.StartedAt.Format(time.RFC3339), "", t.CurrentOutput(), t.ExitCode, t.Error}
		if t.FinishedAt != nil {
			result[i].FinishedAt = t.FinishedAt.Format(time.RFC3339)
		}
	}
	return result
}

// --- Skill RPC handlers ---

func registerSkillHandlers(t RPCTable, h *RPCContext) {

	t["skill_list"] = rpc1(func(ctx context.Context, p struct {
		ProjectDir string `json:"project_dir"`
	}) (any, error) {
		ss := h.Ag.Skills()
		if ss == nil {
			return nil, fmt.Errorf("skill store not initialized")
		}
		// Sender is resolved from the authenticated context — never trust a
		// client-supplied sender_id (web plugin RPC reuses this table).
		return ss.ListSkillsDetailed(ctx, rpcAuthID(ctx), p.ProjectDir)
	})

	t["skill_set_enabled"] = rpc1(func(ctx context.Context, p struct {
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
	}) (any, error) {
		ss := h.Ag.Skills()
		if ss == nil {
			return nil, fmt.Errorf("skill store not initialized")
		}
		ss.SetSkillEnabled(p.Name, p.Enabled)
		// Persist to config.json so the change survives restart
		cfg := config.LoadFromFile(config.ConfigFilePath())
		if cfg == nil {
			cfg = &config.Config{}
		}
		cfg.DisabledSkills = ss.DisabledSkillNames()
		if err := config.SaveToFile(config.ConfigFilePath(), cfg); err != nil {
			log.WithError(err).Warn("Failed to persist disabled_skills to config")
		}
		return map[string]bool{"ok": true}, nil
	})

	t["skill_install_file"] = rpc1(func(ctx context.Context, p struct {
		ZipPath  string `json:"zip_path"`
		SenderID string `json:"sender_id"`
		Force    bool   `json:"force"`
	}) (any, error) {
		rm := h.Ag.RegistryManager()
		if rm == nil {
			return nil, fmt.Errorf("registry manager not initialized")
		}
		name, err := rm.InstallSkillFromFile(p.ZipPath, rpcAuthID(ctx), p.Force)
		if err != nil {
			return nil, err
		}
		return map[string]any{"name": name}, nil
	})

	t["skill_get_content"] = rpc1(func(ctx context.Context, p struct {
		Path string `json:"path"`
	}) (any, error) {
		ss := h.Ag.Skills()
		if ss == nil {
			return nil, fmt.Errorf("skill store not initialized")
		}
		// User skills are sender-scoped — validate against the authenticated
		// sender (empty senderID would never match {workDir}/.xbot/users/{sender}/…).
		content, err := ss.GetSkillContentFor(rpcAuthID(ctx), p.Path)
		if err != nil {
			return nil, err
		}
		return map[string]any{"content": content}, nil
	})

	t["skill_validate_path"] = rpc1(func(ctx context.Context, p struct {
		Path string `json:"path"`
	}) (any, error) {
		ss := h.Ag.Skills()
		if ss == nil {
			return nil, fmt.Errorf("skill store not initialized")
		}
		return map[string]bool{"valid": ss.IsKnownSkillPathFor(rpcAuthID(ctx), p.Path)}, nil
	})

	t["skill_uninstall"] = rpc1void(func(ctx context.Context, p struct {
		Name string `json:"name"`
	}) error {
		rm := h.Ag.RegistryManager()
		if rm == nil {
			return fmt.Errorf("registry manager not initialized")
		}
		return rm.UninstallSkill(p.Name, rpcAuthID(ctx))
	})

	t["agent_install_file"] = rpc1(func(ctx context.Context, p struct {
		MDPath string `json:"md_path"`
		Name   string `json:"name"`
		Force  bool   `json:"force"`
	}) (any, error) {
		rm := h.Ag.RegistryManager()
		if rm == nil {
			return nil, fmt.Errorf("registry manager not initialized")
		}
		name, err := rm.InstallAgentFromFile(p.MDPath, p.Name, rpcAuthID(ctx), p.Force)
		if err != nil {
			return nil, err
		}
		return map[string]any{"name": name}, nil
	})

	t["agent_uninstall"] = rpc1void(func(ctx context.Context, p struct {
		Name string `json:"name"`
	}) error {
		rm := h.Ag.RegistryManager()
		if rm == nil {
			return fmt.Errorf("registry manager not initialized")
		}
		return rm.UninstallAgent(p.Name, rpcAuthID(ctx))
	})

}
