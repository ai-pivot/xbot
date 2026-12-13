package agent

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"xbot/channel"
	"xbot/llm"
	log "xbot/logger"
	"xbot/protocol"
	"xbot/storage"
	"xbot/storage/common"
	"xbot/tools"
)

// LLMFactory 管理用户自定义 LLM 客户端的创建和缓存。
//
// 设计原则：
//   - LLM 客户端按 (subscription, apiType) 缓存在 clientCache 中（HTTP 连接池复用）
//   - per-session 解析通过 ResolveLLM 从 DB (tenants + user_default_model) 读取，无内存缓存
//   - per-model 配置（max_context, max_output_tokens, thinking_mode）从 subscription_models 表读取
type LLMFactory struct {
	subscriptionSvc storage.SubscriptionBackend
	tenantSvc       storage.TenantBackend // for per-session model restoration from DB
	settingsSvc     *SettingsService

	// sessionTokenResetter（v71 每会话一个 DB）：模型切换时清零会话库
	// session_messages.context_tokens（重置 token 基线 —— 不同模型上下文大小
	// 不同）。由 initServices 注入 MultiTenantSession.ResetSessionContextTokens
	// （会话库路由）；tenant_state 的清零（主库）仍由 SetTenantSubscription 完成。
	// nil（单测等未注入场景）= 跳过（token 基线留待下一条用户消息自愈）。
	sessionTokenResetter func(channel, chatID string)

	// Global defaults (no per-user override)
	defaultLLM          llm.LLM
	defaultModel        string
	defaultThinkingMode string
	retryConfig         llm.RetryConfig
	globalMaxTokens     int

	// model name → max context tokens (from config model_contexts, not per-user)
	modelContexts map[string]int

	// ─── Model-first resolution (v38+) ───────────────────────
	// clientCache shares one LLM client per (subscription, apiType). A client is
	// reusable across models of the same subscription — the model is supplied
	// per request — so we cache at the subscription level, not the model level.
	clientCache map[clientCacheKey]llm.LLM

	// imageResolver materializes stable image references (/api/files/viewimg/,
	// /api/files/download?key=, http URLs) into base64 data: URLs at
	// LLM-request-build time (multimodal vision). Injected by the server once
	// the OSS provider is created; nil = only inline data: URLs resolve.
	// Guarded by mu (set once at boot, read on every client build).
	imageResolver llm.ImageResolver

	// globalVision overrides per-model DB vision when XBOT_VISION=1 /
	// config.vision.enabled=true (e.g., CLI / benchmark runs where seeded
	// DB rows default to vision=false). Guarded by mu.
	globalVision       bool
	globalVisionDetail string

	// proxyLLMs stores runtime-injected ProxyLLMs by senderID. These override
	// DB-based resolution — when a runner has local LLM configured, the proxy
	// takes priority over any cloud subscription. Not persisted: tied to the
	// runner connection lifecycle (SetProxyLLM on connect, ClearProxyLLM on
	// disconnect).
	proxyLLMs sync.Map

	mu            sync.RWMutex
	llmSemManager *llm.LLMSemaphoreManager
}

// proxyEntry stores a runtime-injected ProxyLLM override.
type proxyEntry struct {
	client llm.LLM
	model  string
}

// clientCacheKey identifies a shared LLM client by subscription + API type.
// clientCacheKey identifies a cached LLM client. Vision MUST be part of the
// key: the multimodal switch is PER-MODEL (subscription_models.vision), so
// two models of the same subscription with different vision settings need
// different clients — sharing one (keyed only by subID+apiType) made every
// model of the subscription inherit whichever client was built first, i.e.
// enabling vision on a model silently kept sending text placeholders
// ("当前模型未开启视觉输入") because the cached client's mm was nil.
type clientCacheKey struct {
	subID        string
	apiType      string
	vision       bool
	visionDetail string
}

// NewLLMFactory 创建 LLM 工厂
func NewLLMFactory(defaultLLM llm.LLM, defaultModel string) *LLMFactory {
	return &LLMFactory{
		defaultLLM:    defaultLLM,
		defaultModel:  defaultModel,
		modelContexts: make(map[string]int),
		clientCache:   make(map[clientCacheKey]llm.LLM),
	}
}

// ─── Getters ─────────────────────────────────────────────

// GetDefaultModel returns the default model name.
func (f *LLMFactory) GetDefaultModel() string { return f.defaultModel }

// GetSubscriptionSvc returns the subscription service.
func (f *LLMFactory) GetSubscriptionSvc() storage.SubscriptionBackend {
	return f.subscriptionSvc
}

// ─── Configuration setters ───────────────────────────────

func (f *LLMFactory) SetRetryConfig(cfg llm.RetryConfig) {
	f.mu.Lock()
	f.retryConfig = cfg
	if cfg.Attempts > 0 {
		if _, ok := f.defaultLLM.(*llm.RetryLLM); !ok {
			f.defaultLLM = llm.NewRetryLLM(f.defaultLLM, cfg)
		}
	}
	f.mu.Unlock()
}

func (f *LLMFactory) SetModelContexts(m map[string]int) {
	f.mu.Lock()
	f.modelContexts = m
	f.mu.Unlock()
}

func (f *LLMFactory) SetGlobalMaxTokens(n int) {
	f.mu.Lock()
	f.globalMaxTokens = n
	f.mu.Unlock()
}

func (f *LLMFactory) SetSubscriptionSvc(svc storage.SubscriptionBackend) {
	f.subscriptionSvc = svc
}

// SetTenantSvc injects the TenantService for per-session model restoration.
// Used by GetLLMForChat to recover per-session subscription+model from the
// tenants table when the in-memory cache is empty (e.g. after server restart).
func (f *LLMFactory) SetTenantSvc(svc storage.TenantBackend) {
	f.tenantSvc = svc
}

// SetSessionTokenResetter injects the model-switch token-baseline reset hook
// (v71 per-session DB split). On a (subscription, model) change, SetSessionLLM /
// SelectModel call it to clear the session DB's latest user-message
// context_tokens (different models have different context sizes — the old
// baseline would mislead usage display and compression triggers until the next
// user message). Wired to MultiTenantSession.ResetSessionContextTokens at init;
// nil (unit tests without a session stack) = skip (baseline self-heals on the
// next user message).
func (f *LLMFactory) SetSessionTokenResetter(fn func(channel, chatID string)) {
	f.sessionTokenResetter = fn
}

// GetTenantSvc returns the TenantService used for per-session model restoration.
func (f *LLMFactory) GetTenantSvc() storage.TenantBackend {
	return f.tenantSvc
}

func (f *LLMFactory) SetSettingsService(svc *SettingsService) { f.settingsSvc = svc }

func (f *LLMFactory) SetLLMSemaphoreManager(mgr *llm.LLMSemaphoreManager) {
	f.llmSemManager = mgr
}

func (f *LLMFactory) LLMSemaphoreManager() *llm.LLMSemaphoreManager { return f.llmSemManager }

// ─── Context resolution ──────────────────────────────────

func (f *LLMFactory) resolveModelContext(model string) int {
	if model == "" {
		return 0
	}
	f.mu.RLock()
	ctx := f.modelContexts[model]
	f.mu.RUnlock()
	return ctx
}

// lookupSub fetches a subscription by ID from the subscription service.
// Returns nil if the service is unavailable or the subscription doesn't exist.
func (f *LLMFactory) lookupSub(subID string) *common.LLMSubscription {
	if f.subscriptionSvc == nil || subID == "" {
		return nil
	}
	sub, err := f.subscriptionSvc.GetSubscription(subID)
	if err != nil {
		return nil
	}
	return sub
}

// resolveEffectiveContext resolves max context for (model, subID). It delegates to
// resolveSubContextFor (the (subID, model) variant) so the SubAgent path
// (GetLLMForModel) and the session path (GetLLM/GetLLMForChat) share ONE
// priority chain — subscription_models table → sub.PerModelConfigs projection →
// global model_contexts. The earlier projection-only lookup returned 0 whenever
// the projection was empty/stale, silently capping a SubAgent at the
// agent-global default (200k) while the session resolved the model's real 1M.
func (f *LLMFactory) resolveEffectiveContext(model string, subID string) int {
	return f.resolveSubContextFor(subID, model)
}

// GetEffectiveMaxContext is the single source of truth for "what max context should the UI show?".
// Resolves via GetLLMForChat (per-session) when chatID is provided; GetLLM (global) otherwise.
func (f *LLMFactory) GetEffectiveMaxContext(senderID, chatID string) int {
	_, _, mc, _, _ := f.GetLLMForChat(senderID, chatID)
	return mc
}

// ResolveContextConfig resolves context usage metadata without creating an LLM
// client or binding a session. Resolution is session selection, user last-used
// model, then the system subscription.
func (f *LLMFactory) ResolveContextConfig(senderID, chatID, channel string, defaultMaxContext int) (subID, subName, model string, maxContext int) {
	if f.subscriptionSvc == nil {
		return "", "", "", defaultMaxContext
	}

	resolve := func(id, selectedModel string) (*common.LLMSubscription, string) {
		if id == "" || selectedModel == "" {
			return nil, ""
		}
		sub := f.lookupSub(id)
		if sub == nil {
			return nil, ""
		}
		return sub, selectedModel
	}

	var sub *common.LLMSubscription
	if chatID != "" && f.tenantSvc != nil {
		id, selectedModel, _ := f.tenantSvc.GetTenantSubscription(channel, chatID)
		sub, model = resolve(id, selectedModel)
	}
	if sub == nil {
		if selected, err := f.subscriptionSvc.GetUserDefaultModel(senderID); err == nil && selected != nil {
			sub, model = resolve(selected.SubscriptionID, selected.Model)
		}
	}
	if sub == nil {
		return "", "", "", defaultMaxContext
	}

	maxContext = f.resolveSubContextFor(sub.ID, model)
	if maxContext <= 0 {
		maxContext = defaultMaxContext
	}
	return sub.ID, sub.Name, model, maxContext
}

// ─── Primary LLM resolution ──────────────────────────────

func chatKey(senderID, chatID string) string { return senderID + ":" + chatID }

// GetLLM returns (client, model, maxContext, thinkingMode, maxOutputTokens).
// ProxyLLM (runner local LLM) takes priority over DB subscriptions.
// Falls back to the global default LLM when no subscription resolves.
func (f *LLMFactory) GetLLM(senderID string) (llm.LLM, string, int, string, int) {
	// ProxyLLM override (runner local LLM)
	if v, ok := f.proxyLLMs.Load(senderID); ok {
		if pe, ok := v.(proxyEntry); ok && pe.client != nil {
			return pe.client, pe.model, f.resolveModelContext(pe.model), "", 0
		}
	}
	if f.subscriptionSvc != nil {
		sub, err := f.subscriptionSvc.GetDefault(senderID)
		if err == nil && sub != nil && sub.BaseURL != "" && sub.APIKey != "" {
			if strings.HasSuffix(sub.APIKey, "****") && len(sub.APIKey) <= 20 {
				log.WithFields(log.Fields{
					"sender_id": senderID, "sub_id": sub.ID,
					"base_url": sub.BaseURL, "provider": sub.Provider,
				}).Error("[LLMFactory] GetLLM: subscription has masked API key")
			}
			model := ""
			if udm, err := f.subscriptionSvc.GetUserDefaultModel(senderID); err == nil && udm != nil {
				model = udm.Model
			}
			if model == "" {
				model = f.defaultModel
			}
			client := f.getOrCreateClient(sub, model)
			if client != nil {
				pmc := f.resolveModelConfig(sub.ID, model)
				maxOut := pmc.maxOutputTokens
				if maxOut == 0 {
					maxOut = sub.MaxOutputTokens
				}
				thinking := pmc.thinkingMode
				if thinking == "" {
					thinking = f.userThinkingMode(senderID)
				}
				return client, model, f.resolveSubContextFor(sub.ID, model), thinking, maxOut
			}
		}
	}

	return f.defaultLLM, f.defaultModel, 0, f.defaultThinkingMode, 0
}

// GetLLMForChat returns (client, model, maxContext, thinkingMode, maxOutputTokens).
// If chatID is non-empty, reads per-session (subID, model) from the tenants table;
// falls back to GetLLM (global default) when no per-session override exists.
func (f *LLMFactory) GetLLMForChat(senderID, chatID string) (llm.LLM, string, int, string, int) {
	// ProxyLLM override (runner local LLM) — highest priority.
	if v, ok := f.proxyLLMs.Load(senderID); ok {
		if pe, ok := v.(proxyEntry); ok && pe.client != nil {
			return pe.client, pe.model, f.resolveModelContext(pe.model), "", 0
		}
	}
	if chatID != "" && f.tenantSvc != nil {
		// Try per-session override from tenants table.
		// Channel may be "" or "cli" depending on write path.
		subID, model, _ := f.tenantSvc.GetTenantSubscription("", chatID)
		if subID == "" {
			subID, model, _ = f.tenantSvc.GetTenantSubscription("cli", chatID)
		}
		if subID != "" {
			sub, err := f.subscriptionSvc.GetSubscription(subID)
			if err == nil && sub != nil && sub.BaseURL != "" {
				if model == "" {
					model = sub.Model
				}
				client := f.getOrCreateClient(sub, model)
				if client != nil {
					pmc := f.resolveModelConfig(sub.ID, model)
					maxOut := pmc.maxOutputTokens
					if maxOut == 0 {
						maxOut = sub.MaxOutputTokens
					}
					thinking := pmc.thinkingMode
					if thinking == "" {
						thinking = f.userThinkingMode(senderID)
					}
					return client, model, f.resolveSubContextFor(sub.ID, model), thinking, maxOut
				}
			}
		}
	}
	return f.GetLLM(senderID)
}

// GetMaxOutputTokens returns the max_output_tokens for the user's active
// subscription, resolved via GetLLM. Prefer using GetLLM which returns all
// subscription-derived values in one call.
func (f *LLMFactory) GetMaxOutputTokens(senderID string, chatID ...string) int {
	_, _, _, _, maxOut := f.GetLLM(senderID)
	return maxOut
}

// HasCustomLLM checks if a user has custom LLM config: either a ProxyLLM
// (runner local LLM) or a personal (non-system) DB subscription with credentials.
func (f *LLMFactory) HasCustomLLM(senderID string) bool {
	if _, ok := f.proxyLLMs.Load(senderID); ok {
		return true
	}
	if f.subscriptionSvc != nil {
		subs, err := f.subscriptionSvc.List(senderID)
		if err == nil {
			for _, sub := range subs {
				if sub.BaseURL != "" && sub.APIKey != "" {
					return true
				}
			}
		}
	}
	return false
}

// SwitchSubscription is retained as a no-op hook for the RPC/callback call
// sites. The global defaultLLM is a deployment-level fallback built once from
// cfg.LLM (config.json + env) at NewLLMFactory time — it is never re-pointed
// at a user's subscription, so one user's model choice can't leak into every
// other user's fallback (the old cli_user sync caused exactly that in
// multi-user deployments). Per-session state lives in DB (tenants table).
func (f *LLMFactory) SwitchSubscription(senderID string, sub *common.LLMSubscription, chatID string) error {
	if sub == nil {
		return fmt.Errorf("SwitchSubscription: sub is required")
	}
	return nil
}

// SetSessionLLM persists the per-session subscription mapping to the tenants
// table. This is the write counterpart of GetLLMForChat's read path.
// channel is the physical channel of the target session ("cli", "web", ...) —
// the tenants mapping is keyed by (channel, chat_id), so it must match the
// session's real channel, not the caller's.
//
// The session's bound model must NEVER be empty ("任何时候禁止会话绑定的模型
// 为空"): an empty-model binding poisons ResolveLLM (subID set, model empty →
// falls through to the user-level default on every call — the session model
// drifts whenever another session switches the user default) and defeats
// ensureSessionModel's repair check. Model resolution: user_default_model →
// the subscription's own Model column → the subscription's first enabled
// subscription_models row. A subscription with NO resolvable model is a caller
// bug — refuse rather than write a poisoned empty-model row.
func (f *LLMFactory) SetSessionLLM(senderID, chatID, channel string, sub *common.LLMSubscription) error {
	if channel == "" {
		channel = "cli"
	}
	if f.tenantSvc != nil && chatID != "" && sub != nil {
		model := ""
		if f.subscriptionSvc != nil {
			if udm, err := f.subscriptionSvc.GetUserDefaultModel(senderID); err == nil && udm != nil {
				model = udm.Model
			}
		}
		if model == "" {
			model = sub.Model
		}
		if model == "" {
			// Last resort: the subscription's first enabled model row. Picker-style
			// subscriptions often carry an empty Model column — the model identity
			// lives in subscription_models.
			if f.subscriptionSvc != nil {
				if models, err := f.subscriptionSvc.GetModels(sub.ID); err == nil {
					for _, sm := range models {
						if sm.Enabled && sm.Model != "" {
							model = sm.Model
							break
						}
					}
				}
			}
		}
		if model == "" {
			return fmt.Errorf("SetSessionLLM: refusing to write an empty model for chat %s (subscription %s has no resolvable model)", chatID, sub.ID)
		}
		// F1 修复：old 值在写入前读取（写入后回读到的是新值，钩子恒不触发）。
		oldSubID, oldModel, _ := f.tenantSvc.GetTenantSubscription(channel, chatID)
		if err := f.tenantSvc.SetTenantSubscription(channel, chatID, sub.ID, model); err != nil {
			return err
		}
		f.resetSessionTokenBaseline(channel, chatID, oldSubID, oldModel, sub.ID, model)
		return nil
	}
	return nil
}

// resetSessionTokenBaseline clears the session DB's latest user-message
// context_tokens when a session's (subscription, model) binding CHANGES (v71
// per-session DB split). Different models have different context sizes — the old
// baseline would mislead usage display and compression triggers until the next
// user message. The tenant_state half (main DB) is cleared inside
// SetTenantSubscription; this is the session_messages half (session DB, routed
// via the sessionTokenResetter hook — nil in unit tests without a session
// stack, where the baseline self-heals on the next user message anyway).
//
// ⛔ F1 修复（2026-09-30 CR 探针实证）：old 值必须由调用方在
// SetTenantSubscription **写入前**读取并显式传入 —— 旧实现在写入之后回读
// GetTenantSubscription，读到的已是新值 ⇒ old == new 恒成立 ⇒ 钩子从不触发
// （死代码，注释/测试还声称它在工作）。判别测试：
// TestModelSwitchResetsSessionDBTokenBaseline（修复前红：基线保持 120000 不清）。
func (f *LLMFactory) resetSessionTokenBaseline(channel, chatID, oldSubID, oldModel, newSubID, newModel string) {
	if f.sessionTokenResetter == nil {
		return
	}
	if oldSubID == newSubID && oldModel == newModel {
		return // unchanged binding — keep the baseline
	}
	f.sessionTokenResetter(channel, chatID)
}

// SetChatLLM is a no-op: per-session (subscription, model) lives in the tenants
// table, not in an in-memory cache.
func (f *LLMFactory) SetChatLLM(senderID, chatID, subID, model string) error {
	return nil
}

// SetUserMaxOutputTokens is a no-op: the DB path via UpdatePerModelConfig
// (Agent.SetUserMaxOutputTokens) is authoritative.
func (f *LLMFactory) SetUserMaxOutputTokens(senderID string, n int) {
}

// SetUserThinkingMode is a no-op: thinking mode is a global user setting stored
// SetUserThinkingMode retained as a no-op hook (thinking mode is a global
// user setting in user_settings DB via Agent.SetUserThinkingMode).
func (f *LLMFactory) SetUserThinkingMode(senderID, mode string) {
}

// SetDefaultThinkingMode updates the fallback thinking mode used by the
// deployment-level defaultLLM (cfg.LLM-built, no subscription behind it).
func (f *LLMFactory) SetDefaultThinkingMode(mode string) {
	f.mu.Lock()
	f.defaultThinkingMode = mode
	f.mu.Unlock()
}

// SetProxyLLM injects a ProxyLLM (runner local LLM) for a user. This overrides
// all DB-based resolution — when present, ResolveLLM/GetLLM/GetLLMForChat return
// the proxy without consulting subscriptions or tenants table.
// Not persisted: cleared on runner disconnect via ClearProxyLLM.
func (f *LLMFactory) SetProxyLLM(senderID string, proxy llm.LLM, model string) {
	f.proxyLLMs.Store(senderID, proxyEntry{client: proxy, model: model})
}

// ClearProxyLLM removes a ProxyLLM override. After this, resolution falls back
// to DB subscriptions (tenants table → user_default_model → system default).
func (f *LLMFactory) ClearProxyLLM(senderID string) {
	f.proxyLLMs.Delete(senderID)
}

// Invalidate is a no-op: no in-memory entries to clear. Client cache
// invalidation is handled per-subscription via InvalidateSubscription.
func (f *LLMFactory) Invalidate(senderID string) {
}

// InvalidateSender is a no-op: no in-memory entries or session memos to clear.
func (f *LLMFactory) InvalidateSender(senderID string) {
}

// InvalidateSession is a no-op: no in-memory entries to clear.
func (f *LLMFactory) InvalidateSession(senderID, chatID string) {
}

// InvalidateAll clears the client cache.
func (f *LLMFactory) InvalidateAll() {
	f.mu.Lock()
	f.clientCache = make(map[clientCacheKey]llm.LLM)
	f.mu.Unlock()
}

// ─── Client creation ─────────────────────────────────────

func (f *LLMFactory) createClient(cfg *common.UserLLMConfig, mm *llm.MultimodalConfig) (llm.LLM, string) {
	if cfg.BaseURL == "" || cfg.APIKey == "" {
		return nil, ""
	}
	model := cfg.Model
	if model == "" {
		model = f.defaultModel
	}

	// 协议选择：**模型级 api_type 优先**，为空才回落到订阅的 provider。
	//
	// 历史实现只看 provider，于是"同一个订阅里混入 Anthropic 格式或 Gemini 原生格式
	// 的模型"无法表达（用户 2026-11-17 明确要求：模型级 api_type 必须能选
	// anthropic / google，而不是只有 OpenAI 的两种）。
	proto := strings.ToLower(strings.TrimSpace(cfg.APIType))
	if proto == "" {
		proto = strings.ToLower(strings.TrimSpace(cfg.Provider))
	}
	mm = attachProviderHint(cfg, proto, mm)
	var client llm.LLM
	switch proto {
	case "anthropic":
		client = llm.NewAnthropicLLM(llm.AnthropicConfig{
			BaseURL: cfg.BaseURL, APIKey: cfg.APIKey,
			DefaultModel: model, MaxTokens: cfg.MaxOutputTokens,
			Multimodal: mm,
		})
	case "google", "gemini", "google_generate_content":
		client = llm.NewGoogleLLM(llm.GoogleConfig{
			BaseURL: cfg.BaseURL, APIKey: cfg.APIKey,
			DefaultModel: model, MaxTokens: cfg.MaxOutputTokens,
			Multimodal: mm,
		})
	case "jev":
		// JEV 不是对话协议：占位客户端会在调用时明确报"未实现"，绝不静默走错协议。
		client = llm.NewJEVLLM(model)
	default:
		client = llm.NewOpenAILLM(llm.OpenAIConfig{
			BaseURL: cfg.BaseURL, APIKey: cfg.APIKey,
			DefaultModel: model, MaxTokens: cfg.MaxOutputTokens, APIType: cfg.APIType,
			OnModelsLoaded: cfg.OnModelsLoaded, SubscriptionID: cfg.ID,
			Multimodal: mm,
		})
	}

	f.mu.RLock()
	retryCfg := f.retryConfig
	f.mu.RUnlock()
	if retryCfg.Attempts > 0 {
		client = llm.NewRetryLLM(client, retryCfg)
	}
	return client, model
}

func (f *LLMFactory) createClientFromSub(sub *common.LLMSubscription, model string) llm.LLM {
	if sub == nil || sub.BaseURL == "" || sub.APIKey == "" {
		return nil
	}
	maxTokens := sub.MaxOutputTokens
	if pm := sub.GetPerModelMaxTokens(model); pm > 0 {
		maxTokens = pm
	}
	f.mu.RLock()
	if f.globalMaxTokens > 0 {
		maxTokens = f.globalMaxTokens
	}
	f.mu.RUnlock()
	// Resolve per-model APIType override, fallback to subscription-level
	apiType := sub.APIType
	if pm := sub.GetPerModelAPIType(model); pm != "" {
		apiType = pm
	}
	// Multimodal (vision) config: manual per-model switch from the model editor
	// (no whitelist). buildMultimodalConfig returns nil when vision is off.
	pmc := f.resolveModelConfig(sub.ID, model)
	cfg := &common.UserLLMConfig{
		Provider: sub.Provider, BaseURL: sub.BaseURL, APIKey: sub.APIKey,
		Model: model, MaxOutputTokens: maxTokens, APIType: apiType,
		ID:             sub.ID,
		OnModelsLoaded: f.makeOnModelsLoaded(sub.ID),
	}
	client, _ := f.createClient(cfg, f.buildMultimodalConfig(pmc))
	return client
}

// makeOnModelsLoaded returns a callback that persists a subscription's
// API-discovered model list to CachedModels. Runs in NewOpenAILLM's async
// goroutine, so it must be concurrency-safe and nil-guard the subscription
// (UpdateCachedModels nil-derefs if the sub no longer exists in DB).
func (f *LLMFactory) makeOnModelsLoaded(subID string) func([]string) {
	if f.subscriptionSvc == nil || subID == "" {
		return nil
	}
	return func(models []string) {
		// /models API returned a fresh model list — register each into
		// subscription_models so they show up in the picker. Use EnsureModel
		// (INSERT OR IGNORE) NOT UpsertModel, so existing per-model configs
		// (max_context, max_output_tokens, api_type) are preserved.
		for _, m := range models {
			if m != "" {
				if err := f.subscriptionSvc.EnsureModel(subID, m); err != nil {
					log.WithFields(log.Fields{"sub_id": subID, "model": m, "error": err}).Warn("[LLMFactory] OnModelsLoaded: EnsureModel failed")
				}
			}
		}
	}
}

// ─── Model-first resolution (v38+) ───────────────────────
//
// This is the new authoritative resolution path. Per-session state lives in DB
// (tenants.subscription_id + model for per-session; user_default_model for the
// user-level default). Resolution reads DB on every call — no in-memory memo.
//
// LLM clients are cached per (subscription_id, apiType): one client serves all
// models of a subscription, with the model supplied per request. This is the
// correct granularity because credentials/base_url live on the subscription,
// not the model.
//
// These methods are additive alongside the legacy Switch*/Set*/Invalidate*
// matrix. The legacy matrix is removed once RPC + CLI migrate (later chunk).

// SetImageResolver wires the multimodal image resolver (stable references →
// base64 data: URLs at request-build time). Called once by the server after
// the OSS provider exists; clients built afterwards carry it in their
// MultimodalConfig. InvalidateSubscription/InvalidateAll rebuilds pick it up.
func (f *LLMFactory) SetImageResolver(r llm.ImageResolver) {
	f.mu.Lock()
	f.imageResolver = r
	f.mu.Unlock()
}

func (f *LLMFactory) getImageResolver() llm.ImageResolver {
	f.mu.RLock()
	r := f.imageResolver
	f.mu.RUnlock()
	return r
}

// modelPerModelConfig holds the per-model overrides read from subscription_models.
type modelPerModelConfig struct {
	maxContext      int
	maxOutputTokens int
	thinkingMode    string
	apiType         string
	enabled         bool
	present         bool
	// vision (multimodal image input) is a PURELY MANUAL per-model switch —
	// no built-in model-name whitelist. Set in the model editor (web LLM
	// console / CLI Ctrl+N E panel); the LLM layer degrades image references
	// to text placeholders when it is off.
	vision       bool
	visionDetail string
}

// resolveModelConfig reads per-model config from the subscription_models table.
// Returns present=false when no row exists for (subID, model).
func (f *LLMFactory) resolveModelConfig(subID, model string) modelPerModelConfig {
	var c modelPerModelConfig
	if f.subscriptionSvc == nil || subID == "" || model == "" {
		return c
	}
	sm, err := f.subscriptionSvc.GetModel(subID, model)
	if err != nil || sm == nil {
		return c
	}
	c.present = true
	c.maxContext = sm.MaxContext
	c.maxOutputTokens = sm.MaxOutputTokens
	c.thinkingMode = sm.ThinkingMode
	c.apiType = sm.APIType
	c.enabled = sm.Enabled
	c.vision = sm.Vision
	c.visionDetail = sm.VisionDetail
	return c
}

// SetGlobalVision configures the process-wide vision fallback (from
// config.Vision / XBOT_VISION=1). When enabled, all subscription clients
// produced by this factory also enable multimodal image input.
func (f *LLMFactory) SetGlobalVision(enabled bool, detail string, _ int) {
	f.mu.Lock()
	f.globalVision = enabled
	f.globalVisionDetail = detail
	f.mu.Unlock()
}

func normalizeMediaProviderHint(proto string) string {
	switch strings.ToLower(strings.TrimSpace(proto)) {
	case "anthropic":
		return "anthropic"
	case "google", "gemini", "google_generate_content":
		return "google"
	case "responses", "openai_responses", "openai-responses":
		return "openai-responses"
	default:
		return "openai"
	}
}

func attachProviderHint(cfg *common.UserLLMConfig, proto string, mm *llm.MultimodalConfig) *llm.MultimodalConfig {
	if mm == nil || cfg == nil {
		return mm
	}
	mmCopy := *mm
	mmCopy.ProviderHint = &llm.MediaProviderHint{
		Provider:       normalizeMediaProviderHint(proto),
		SubscriptionID: cfg.ID,
		BaseURL:        cfg.BaseURL,
		APIKey:         cfg.APIKey,
	}
	return &mmCopy
}

// buildMultimodalConfig assembles the per-model vision (multimodal) config for
// client construction. Vision is a PURELY MANUAL per-model switch — no
// built-in model-name whitelist. Returns nil when vision is off (the client's
// mm nil = zero MultimodalConfig → image references degrade to placeholders).
func (f *LLMFactory) buildMultimodalConfig(pmc modelPerModelConfig) *llm.MultimodalConfig {
	f.mu.RLock()
	gv, gd := f.globalVision, f.globalVisionDetail
	f.mu.RUnlock()
	if !pmc.vision && !gv {
		return nil
	}
	detail := pmc.visionDetail
	if detail == "" {
		detail = gd
	}
	return &llm.MultimodalConfig{
		VisionEnabled: true,
		VisionDetail:  detail,
		ImageResolver: f.getImageResolver(),
	}
}

// resolveSubContextFor is the (subID, model) variant of resolveSubContext,
// used by the new path which does not carry an llmEntry.
// Priority: subscription_models table → sub.PerModelConfigs (backward compat) → modelContexts.
func (f *LLMFactory) resolveSubContextFor(subID, model string) int {
	if sub := f.lookupSub(subID); sub != nil {
		if f.subscriptionSvc != nil && subID != "" {
			if sm, err := f.subscriptionSvc.GetModel(subID, model); err == nil && sm != nil && sm.MaxContext > 0 {
				return sm.MaxContext
			}
		}
		if v := sub.GetPerModelMaxContext(model); v > 0 {
			return v
		}
	}
	return f.resolveModelContext(model)
}

// getOrCreateClient returns a cached client for (subID, apiType) or builds one.
// The model is supplied per request, so the cache key excludes the model.
func (f *LLMFactory) getOrCreateClient(sub *common.LLMSubscription, model string) llm.LLM {
	if sub == nil || sub.BaseURL == "" || sub.APIKey == "" {
		return nil
	}
	pmc := f.resolveModelConfig(sub.ID, model)
	apiType := pmc.apiType
	if apiType == "" {
		apiType = sub.APIType
	}
	// Vision is part of the cache key: the per-model multimodal switch means
	// two models of the same subscription may need different clients. Without
	// it, enabling vision on a model kept reusing a cached mm-less client
	// (user report: "多模态模型没收到图片" — the model saw the text placeholder
	// "当前模型未开启视觉输入" while subscription_models.vision was already 1).
	key := clientCacheKey{subID: sub.ID, apiType: apiType, vision: pmc.vision, visionDetail: pmc.visionDetail}
	f.mu.RLock()
	if c, ok := f.clientCache[key]; ok && c != nil {
		f.mu.RUnlock()
		return c
	}
	f.mu.RUnlock()

	maxTokens := sub.MaxOutputTokens
	if pmc.maxOutputTokens > 0 {
		maxTokens = pmc.maxOutputTokens
	}
	f.mu.RLock()
	if f.globalMaxTokens > 0 {
		maxTokens = f.globalMaxTokens
	}
	f.mu.RUnlock()
	cfg := &common.UserLLMConfig{
		ID: sub.ID, Provider: sub.Provider, BaseURL: sub.BaseURL, APIKey: sub.APIKey,
		Model: model, MaxOutputTokens: maxTokens, APIType: apiType,
		OnModelsLoaded: f.makeOnModelsLoaded(sub.ID),
	}
	// Multimodal (vision) config from the per-model manual switch. The client
	// cache key is {subID, apiType, vision, visionDetail} — the vision switch
	// is per-model (subscription_models.vision), so the key MUST include it:
	// clients built for a vision-off model of a subscription would otherwise
	// be reused for a vision-on model of the same subscription and silently
	// drop image parts.
	// user toggling vision invalidates the subscription
	// (update_per_model_config → InvalidateSubscription).
	client, _ := f.createClient(cfg, f.buildMultimodalConfig(pmc))
	if client == nil {
		return nil
	}
	// Observability: the vision switch decides whether image references in
	// user messages become multimodal content parts or degrade to text
	// placeholders. Log the resolved state per client build so "the model saw
	// a placeholder" reports can be diagnosed from logs alone.
	log.WithFields(log.Fields{
		"sub": sub.Name, "model": model, "vision": pmc.vision,
		"vision_detail": pmc.visionDetail, "resolver": f.getImageResolver() != nil,
	}).Info("[LLM] built client (multimodal state)")
	f.mu.Lock()
	// Another goroutine may have raced; keep the first cached.
	if existing, ok := f.clientCache[key]; ok && existing != nil {
		f.mu.Unlock()
		return existing
	}
	f.clientCache[key] = client
	f.mu.Unlock()
	return client
}

// ResolveLLM is the single authoritative resolution path for the agent loop.
// Returns (client, model, maxContext, thinkingMode, maxOutputTokens).
//
// Resolution order:
//  1. Per-session (channel, chatID) from tenants table
//  2. User-level default from user_default_model (last-used model)
//  3. Auto-bind: Balance tier → user_default_model (persists to tenants table)
//  4. System default (defaultLLM via GetLLM)
//
// Auto-bind (step 3) ensures ALL sessions — CLI, Web, Feishu, etc. — get a
// per-session model binding on first use, not just those created via the CLI
// session panel. Priority: Balance tier config → last-used model. If neither
// exists, falls through to system default.
func (f *LLMFactory) ResolveLLM(senderID, chatID, channel string) (llm.LLM, string, int, string, int) {
	// ProxyLLM override (runner local LLM) — highest priority.
	if v, ok := f.proxyLLMs.Load(senderID); ok {
		if pe, ok := v.(proxyEntry); ok && pe.client != nil {
			return pe.client, pe.model, f.resolveModelContext(pe.model), "", 0
		}
	}
	subID, model := "", ""
	if chatID != "" && f.tenantSvc != nil {
		subID, model, _ = f.tenantSvc.GetTenantSubscription(channel, chatID)
	}
	if subID == "" && f.subscriptionSvc != nil {
		if udm, err := f.subscriptionSvc.GetUserDefaultModel(senderID); err == nil && udm != nil {
			subID = udm.SubscriptionID
			model = udm.Model
		}
	}
	if subID == "" {
		// No per-session or user-level binding. Auto-bind to make this session
		// self-contained: future ResolveLLM calls for this session will hit
		// the tenants table directly (step 1), skipping the auto-bind path.
		if f.ensureSessionModel(senderID, chatID, channel) {
			// Re-read after binding succeeded.
			subID, model, _ = f.tenantSvc.GetTenantSubscription(channel, chatID)
		}
	}
	if subID == "" {
		// Fall back to the legacy user-level default subscription, then system default.
		return f.GetLLM(senderID)
	}
	sub := f.lookupSub(subID)
	if sub == nil {
		return f.GetLLM(senderID)
	}
	if model == "" {
		// Empty-model binding (legacy SetSessionLLM write, pre-v63 row, or a
		// tenants row written with the subscription's empty Model column).
		// Falling straight through to GetLLM made the session follow the
		// USER-LEVEL default on every call — the "model drifts without any
		// switch" bug (another session's SelectModel update moved this
		// session's model) and split the compression threshold from the
		// displayed max-context. Repair the binding instead (ensureSessionModel
		// treats an empty-model row as unbound and rebinds: balance tier →
		// last-used → the bound subscription's own model).
		if f.ensureSessionModel(senderID, chatID, channel) {
			subID, model, _ = f.tenantSvc.GetTenantSubscription(channel, chatID)
			if subID != "" && model != "" {
				sub = f.lookupSub(subID)
				if sub == nil {
					return f.GetLLM(senderID)
				}
			}
		}
		if model == "" {
			return f.GetLLM(senderID)
		}
	}
	client := f.getOrCreateClient(sub, model)
	if client == nil {
		return f.GetLLM(senderID)
	}
	pmc := f.resolveModelConfig(sub.ID, model)
	maxOut := pmc.maxOutputTokens
	if maxOut == 0 {
		maxOut = sub.MaxOutputTokens
	}
	// Thinking mode: per-model override (hidden, programmatic) → global user
	// setting (ScopeUser, the Ctrl+M toggle / /settings Select) → "" (auto).
	// sub.ThinkingMode is no longer read — thinking is global, not per-subscription.
	// The global setting is stored under a canonical channel (see
	// userThinkingMode) so one value applies regardless of which channel the
	// LLM call comes from.
	thinking := pmc.thinkingMode
	if thinking == "" {
		thinking = f.userThinkingMode(senderID)
	}
	return client, model, f.resolveSubContextFor(sub.ID, model), thinking, maxOut
}

// ResolveActiveSubModel returns the subscription and model the given session is
// currently using, mirroring ResolveLLM's resolution chain (tenants table →
// user_default_model → legacy GetDefault fallback) but WITHOUT
// materializing or caching an LLM client. It is the model-first way to identify
// a model — by the (subscription, model) pair — and replaces the legacy
// "default subscription" (GetDefault) lookup used by per-model config setters
// (max_context / max_output_tokens). Per-model config is model-scoped (stored
// under (subID, model)), so it must target the (sub, model) the user is
// actually interacting with in this session, not the user's default
// subscription's default model. When chatID is empty, resolution falls to user
// level (user_default_model, then legacy default subscription) — still
// model-first via the user_default_model table rather than subscriptions'
// is_default projection.
func (f *LLMFactory) ResolveActiveSubModel(senderID, chatID, channel string) (*common.LLMSubscription, string, error) {
	if f.subscriptionSvc == nil {
		return nil, "", fmt.Errorf("ResolveActiveSubModel: subscription service unavailable")
	}
	subID, model := "", ""
	if chatID != "" && f.tenantSvc != nil {
		subID, model, _ = f.tenantSvc.GetTenantSubscription(channel, chatID)
	}
	if subID == "" {
		if udm, err := f.subscriptionSvc.GetUserDefaultModel(senderID); err == nil && udm != nil {
			subID = udm.SubscriptionID
			model = udm.Model
		}
	}
	// Legacy fallback when no session/user-level (sub,model) is bound: the
	// user's default subscription. This is the only path that still consults
	// GetDefault, kept for boot/first-run before any model is chosen.
	if subID == "" {
		sub, err := f.subscriptionSvc.GetDefault(senderID)
		if err != nil {
			return nil, "", fmt.Errorf("ResolveActiveSubModel: get default subscription: %w", err)
		}
		if sub == nil {
			return nil, "", fmt.Errorf("ResolveActiveSubModel: no active subscription for user %s", senderID)
		}
		return sub, model, nil
	}
	sub := f.lookupSub(subID)
	if sub == nil {
		return nil, "", fmt.Errorf("ResolveActiveSubModel: subscription %s not found", subID)
	}
	if model == "" {
		return sub, "", nil // model will be resolved by caller via user_default_model
	}
	return sub, model, nil
}

// SelectModel sets the per-session (subscription, model) for a chat and
// persists it to the tenants table. Validates the model is enabled when a
// subscription_models row exists for it. Invalidates the session memo so the
// next ResolveLLM re-reads DB.
func (f *LLMFactory) SelectModel(senderID, chatID, channel, subID, model string) error {
	if f.subscriptionSvc == nil {
		return fmt.Errorf("SelectModel: subscription service unavailable")
	}
	if subID == "" || model == "" {
		return fmt.Errorf("SelectModel: subID and model are required")
	}
	sub, err := f.subscriptionSvc.GetSubscription(subID)
	if err != nil || sub == nil {
		return fmt.Errorf("SelectModel: subscription %s not found", subID)
	}
	if !sub.Enabled {
		return fmt.Errorf("SelectModel: subscription %s is disabled", subID)
	}
	if sm, gerr := f.subscriptionSvc.GetModel(subID, model); gerr == nil && sm != nil && !sm.Enabled {
		return fmt.Errorf("SelectModel: model %q is disabled for subscription %s", model, subID)
	}
	if f.tenantSvc != nil && chatID != "" {
		// F1 修复：old 值在写入前读取（写入后回读到的是新值，钩子恒不触发）。
		// v71（每会话一个 DB）：模型变更时清零会话库的 token 基线（见
		// resetSessionTokenBaseline 注释 —— tenant_state 半边在主库，由
		// SetTenantSubscription 清；session_messages 半边在会话库，经本钩子）。
		oldSubID, oldModel, _ := f.tenantSvc.GetTenantSubscription(channel, chatID)
		if err := f.tenantSvc.SetTenantSubscription(channel, chatID, subID, model); err != nil {
			return fmt.Errorf("SelectModel: persist tenant: %w", err)
		}
		f.resetSessionTokenBaseline(channel, chatID, oldSubID, oldModel, subID, model)
	}
	// Update "last used model" (user_default_model repurposed) so new sessions
	// inherit this (sub, model) pair. This is NOT "setting a default subscription" —
	// the table now serves as last-used-model storage for session inheritance.
	if err := f.subscriptionSvc.SetUserDefaultModel(senderID, subID, model); err != nil {
		// Non-fatal: log and continue. New sessions will fall back to system subscription.
		log.WithError(err).Warn("SelectModel: failed to update last-used model")
	}
	return nil
}

// ensureSessionModel auto-binds a model to a session that has no COMPLETE
// per-session binding in the tenants table. This ensures ALL sessions (CLI,
// Web, Feishu, etc.) get an explicit model binding on first use, not just
// those created via the CLI session panel.
//
// A binding is COMPLETE only when BOTH subscription_id and model are non-empty.
// A (subID, model="") row is a poisoned binding (written by legacy
// SetSessionLLM when user_default_model had no model): ResolveLLM falls through
// it to the USER-LEVEL default on every call, so the session model drifts
// whenever another session switches the user default — and the drift splits
// the compression threshold from the displayed max-context (the display chain
// reads the tenants pair, the compression chain follows the drifted model).
// Such rows are treated as UNBOUND and repaired here.
//
// Priority: Balance tier config (user_settings "tier_balance") → user_default_model
// (last-used, incl. the single-operator legacy-row fallback) → the bound
// subscription's own Model column. The session binding must NEVER stay empty
// while a concrete model is derivable.
//
// Already-COMPLETELY-bound sessions are skipped (idempotent — safe to call
// every turn).
//
// On success, the session is bound via SelectModel (writes to both tenants table
// and user_default_model), so subsequent ResolveLLM calls hit the tenants table
// directly without entering this path again.
func (f *LLMFactory) ensureSessionModel(senderID, chatID, channel string) bool {
	if chatID == "" || f.tenantSvc == nil || f.subscriptionSvc == nil {
		return false
	}
	// Already bound? Skip — BOTH subID and model must be non-empty. An
	// empty-model row is treated as unbound and repaired below. The subID is
	// reused by the Priority-3 repair path (one DB read per call — this runs
	// every turn).
	boundSubID, boundModel, _ := f.tenantSvc.GetTenantSubscription(channel, chatID)
	if boundSubID != "" && boundModel != "" {
		return false
	}

	// Priority 1: Balance tier config.
	if tierSubID, tierModel, _ := f.resolveTierModel(senderID, "balance"); tierSubID != "" && tierModel != "" {
		if err := f.SelectModel(senderID, chatID, channel, tierSubID, tierModel); err == nil {
			log.WithFields(log.Fields{
				"chatID": chatID, "subID": tierSubID, "model": tierModel,
				"source": "balance_tier",
			}).Info("ensureSessionModel: auto-bound session to Balance tier model")
			return true
		}
	}

	// Priority 2: user_default_model (last-used pair). GetUserDefaultModel's
	// single-operator fallback also covers legacy pre-v63 rows (e.g. 'web-4').
	if udm, err := f.subscriptionSvc.GetUserDefaultModel(senderID); err == nil && udm != nil && udm.SubscriptionID != "" && udm.Model != "" {
		if err := f.SelectModel(senderID, chatID, channel, udm.SubscriptionID, udm.Model); err == nil {
			log.WithFields(log.Fields{
				"chatID": chatID, "subID": udm.SubscriptionID, "model": udm.Model,
				"source": "last_used",
			}).Info("ensureSessionModel: auto-bound session to last-used model")
			return true
		}
	}

	// Priority 3: the existing (poisoned) binding's subscription — repair with
	// its own Model column / first enabled model row. Only applies when a subID
	// is present but the model is empty (repair path, not initial binding).
	if boundSubID != "" {
		if sub := f.lookupSub(boundSubID); sub != nil {
			m := sub.Model
			if m == "" && f.subscriptionSvc != nil {
				if models, err := f.subscriptionSvc.GetModels(sub.ID); err == nil {
					for _, sm := range models {
						if sm.Enabled && sm.Model != "" {
							m = sm.Model
							break
						}
					}
				}
			}
			if m != "" {
				if err := f.SelectModel(senderID, chatID, channel, sub.ID, m); err == nil {
					log.WithFields(log.Fields{
						"chatID": chatID, "subID": sub.ID, "model": m,
						"source": "bound_sub_repair",
					}).Info("ensureSessionModel: repaired empty-model binding from the bound subscription")
					return true
				}
			}
		}
	}

	// Priority 4: the user's default subscription (GetDefault), first enabled
	// model. Covers fresh installs with no tier config and no last-used model.
	if sub, err := f.subscriptionSvc.GetDefault(senderID); err == nil && sub != nil {
		m := sub.Model
		if m == "" {
			if models, gerr := f.subscriptionSvc.GetModels(sub.ID); gerr == nil {
				for _, sm := range models {
					if sm.Enabled && sm.Model != "" {
						m = sm.Model
						break
					}
				}
			}
		}
		if m != "" {
			if err := f.SelectModel(senderID, chatID, channel, sub.ID, m); err == nil {
				log.WithFields(log.Fields{
					"chatID": chatID, "subID": sub.ID, "model": m,
					"source": "default_sub",
				}).Info("ensureSessionModel: auto-bound session to default subscription model")
				return true
			}
		}
	}

	// Nothing derivable — leave unbound (deployment has no subscriptions at all).
	return false
}

// EnsureSessionModelBinding is the public wrapper for ensureSessionModel.
// Called at session creation time to immediately create a per-session model
// binding, preventing cross-session model leak when the user switches models
// in another session (which updates user_default_model).
func (f *LLMFactory) EnsureSessionModelBinding(senderID, chatID, channel string) {
	f.ensureSessionModel(senderID, chatID, channel)
}

// SetUserDefaultModel sets the user-level default (subscription, model) used for
// new sessions. Persists to user_default_model.
func (f *LLMFactory) SetUserDefaultModel(senderID, subID, model string) error {
	if f.subscriptionSvc == nil {
		return fmt.Errorf("SetUserDefaultModel: subscription service unavailable")
	}
	if subID == "" {
		return fmt.Errorf("SetUserDefaultModel: subID is required")
	}
	sub, err := f.subscriptionSvc.GetSubscription(subID)
	if err != nil || sub == nil {
		return fmt.Errorf("SetUserDefaultModel: subscription %s not found", subID)
	}
	if model != "" {
		if sm, gerr := f.subscriptionSvc.GetModel(subID, model); gerr == nil && sm != nil && !sm.Enabled {
			return fmt.Errorf("SetUserDefaultModel: model %q is disabled", model)
		}
	}
	if err := f.subscriptionSvc.SetUserDefaultModel(senderID, subID, model); err != nil {
		return fmt.Errorf("SetUserDefaultModel: persist: %w", err)
	}
	return nil
}

// SetModelEnabled toggles a model's enabled flag and invalidates any cached
// state for its subscription so resolution picks up the change.
func (f *LLMFactory) SetModelEnabled(subID, model string, enabled bool) error {
	if f.subscriptionSvc == nil {
		return fmt.Errorf("SetModelEnabled: subscription service unavailable")
	}
	if err := f.subscriptionSvc.SetModelEnabled(subID, model, enabled); err != nil {
		return err
	}
	f.InvalidateSubscription(subID)
	return nil
}

// SetSubscriptionEnabled toggles a subscription's enabled flag (v40). Disabling a
// subscription removes all its models from the picker and prevents it from being
// resolved as a model's owner; the credentials and per-model config are preserved
// so re-enabling is lossless. Invalidates the client cache and session memos.
func (f *LLMFactory) SetSubscriptionEnabled(subID string, enabled bool) error {
	if f.subscriptionSvc == nil {
		return fmt.Errorf("SetSubscriptionEnabled: subscription service unavailable")
	}
	if err := f.subscriptionSvc.SetSubscriptionEnabled(subID, enabled); err != nil {
		return err
	}
	f.InvalidateSubscription(subID)
	return nil
}

// InvalidateSubscription drops the client cache entries referencing a
// subscription. Called when a subscription's credentials/config change or one
// of its models is toggled.
func (f *LLMFactory) InvalidateSubscription(subID string) {
	if subID == "" {
		return
	}
	f.mu.Lock()
	for k := range f.clientCache {
		if k.subID == subID {
			delete(f.clientCache, k)
		}
	}
	f.mu.Unlock()
}

// ─── Model listing & SubAgent resolution ─────────────────

func (f *LLMFactory) ListModels() []string { return f.defaultLLM.ListModels() }

func (f *LLMFactory) ListAllModelsForUser(senderID string) []string {
	entries := f.listModelEntriesCore(senderID, false)
	result := make([]string, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		if seen[e.Model] {
			continue
		}
		seen[e.Model] = true
		result = append(result, e.Model)
	}
	return result
}

// ListAllModelEntriesForUser returns every (subscription, model) pair the picker
// should show for a user, paired with availability Status. The list is DB-driven
// (CachedModels ∪ sub.Model ∪ subscription_models rows) and INCLUDES
// disabled/offline models so the picker can render them with their status tag.
// The same model name served by multiple subscriptions is listed once per
// subscription (e.g. "system · deepseek-v4-pro" and "deepseek ·
// deepseek-v4-pro" both appear) so the user can pick the exact subscription;
// within a single subscription a model name is emitted at most once.
func (f *LLMFactory) ListAllModelEntriesForUser(senderID string) []protocol.ModelEntry {
	return f.listModelEntriesCore(senderID, true)
}

// listModelEntriesCore is the shared DB-driven list builder.
//   - includeDisabled=true: emit every (subscription, model) pair (normal/offline/disabled)
//     for the picker — same model name served by different subscriptions is listed
//     once per subscription, NOT deduped by model name;
//   - includeDisabled=false: emit only selectable models (normal + offline; skip
//     disabled) — used by tier selectors and other selectable-model callers.
//
// Within a single subscription, a model name is emitted at most once (CachedModels,
// sub.Model, and subscription_models rows are merged). Disabled subscriptions
// contribute nothing. Emitted in subscription order (stable, by created_at).
func (f *LLMFactory) listModelEntriesCore(senderID string, includeDisabled bool) []protocol.ModelEntry {
	seen := make(map[string]bool)
	var result []protocol.ModelEntry
	add := func(subID, subName, model, status string, vision bool) {
		if model == "" {
			return
		}
		key := subID + "\x00" + model
		if seen[key] {
			return
		}
		seen[key] = true
		result = append(result, protocol.ModelEntry{SubID: subID, SubName: subName, Model: model, Status: status, Vision: vision})
	}
	if f.subscriptionSvc == nil {
		// No subscription service — the deployment-level defaultLLM is a
		// memory-only fallback (never listed, never selectable).
		return result
	}
	var subs []*common.LLMSubscription
	var err error
	if senderID != "" {
		subs, err = f.subscriptionSvc.List(senderID)
	} else {
		subs, err = f.subscriptionSvc.ListAll()
	}
	if err != nil || len(subs) == 0 {
		return result
	}

	// Only enabled subscriptions contribute. Models come from subscription_models
	// table + sub.Model. No CachedModels — all models treated equally.
	type subInfo struct {
		sub       *common.LLMSubscription
		rows      []*common.SubscriptionModel
		rowEn     map[string]bool // model → enabled flag from row (absent ⇒ true)
		rowVision map[string]bool // model → manual vision switch from row (absent ⇒ off)
	}
	infos := make([]subInfo, 0, len(subs))
	for _, sub := range subs {
		if !sub.Enabled {
			continue
		}
		rows, _ := f.subscriptionSvc.GetModels(sub.ID)
		rowEn := make(map[string]bool, len(rows))
		rowVision := make(map[string]bool, len(rows))
		for _, r := range rows {
			rowEn[r.Model] = r.Enabled
			rowVision[r.Model] = r.Vision
		}
		infos = append(infos, subInfo{sub: sub, rows: rows, rowEn: rowEn, rowVision: rowVision})
	}
	// statusOf: only "normal" or "disabled". No "offline".
	statusOf := func(i int, m string) string {
		info := infos[i]
		if en, ok := info.rowEn[m]; ok && !en {
			return "disabled"
		}
		return "normal"
	}
	candidates := func(i int) []string {
		s := infos[i]
		set := make(map[string]bool)
		for _, r := range s.rows {
			if r.Model != "" {
				set[r.Model] = true
			}
		}
		cs := make([]string, 0, len(set))
		for m := range set {
			cs = append(cs, m)
		}
		sort.Strings(cs)
		return cs
	}
	for i := range infos {
		for _, m := range candidates(i) {
			if m == "" {
				continue
			}
			st := statusOf(i, m)
			if !includeDisabled && st == "disabled" {
				continue
			}
			add(infos[i].sub.ID, infos[i].sub.Name, m, st, infos[i].rowVision[m])
		}
	}
	return result
}

// RefreshResult records the outcome of refreshing one subscription's model list.
// Surfaced to the user via /models so they can see WHY a subscription's models
// are missing — previously the failure was Warn-level log only, invisible in chat.
type RefreshResult struct {
	SubName    string
	SubID      string
	Status     string // "ok" | "fail" | "skipped" | "noloader" | "noclient"
	ModelCount int    // models fetched (ok) or already cached (skipped)
	Error      string // short failure cause (fail only)
}

// RefreshModelEntriesForUser live-fetches /models for every enabled subscription
// (parallel, capped concurrency, per-sub timeout), persists results to
// CachedModels via the OnModelsLoaded callback, then returns the fresh entry
// list. Subscriptions that error keep their existing CachedModels (soft fail).
// Used by the model picker so the list reflects each provider's true available
// models, not just the persisted snapshot.
//
// Returns only the entries for backward compatibility with the RPC handler
// and TUI picker. Callers that need per-subscription refresh status (e.g.
// /models command output) should call RefreshModelEntriesForUserWithResults.
func (f *LLMFactory) RefreshModelEntriesForUser(senderID string) []protocol.ModelEntry {
	entries, _ := f.RefreshModelEntriesForUserWithResults(senderID)
	return entries
}

// RefreshModelEntriesForUserWithResults is the extended variant that also
// returns per-subscription refresh outcomes. Used by /models so the user can
// see which subscriptions refreshed successfully and which failed (and why),
// rather than silently missing models with no explanation.
func (f *LLMFactory) RefreshModelEntriesForUserWithResults(senderID string) ([]protocol.ModelEntry, []RefreshResult) {
	if f.subscriptionSvc == nil {
		return f.ListAllModelEntriesForUser(senderID), nil
	}
	var subs []*common.LLMSubscription
	var err error
	if senderID != "" {
		subs, err = f.subscriptionSvc.List(senderID)
	} else {
		subs, err = f.subscriptionSvc.ListAll()
	}
	if err != nil {
		return f.ListAllModelEntriesForUser(senderID), nil
	}
	results := f.refreshModelEntriesCore(subs)
	return f.ListAllModelEntriesForUser(senderID), results
}

// refreshModelEntriesCore is the shared refresh logic for both senderID and
// userID variants. It fetches /models for each enabled subscription, upserts
// results into subscription_models via OnModelsLoaded, and returns per-sub results.
func (f *LLMFactory) refreshModelEntriesCore(subs []*common.LLMSubscription) []RefreshResult {
	// Collect results keyed by sub ID so the summary is stable regardless of
	// goroutine completion order. Preserves subscription list order.
	results := make([]RefreshResult, 0, len(subs))
	resultByID := make(map[string]*RefreshResult, len(subs))
	for _, sub := range subs {
		r := RefreshResult{SubName: sub.Name, SubID: sub.ID}
		switch {
		case !sub.Enabled:
			r.Status = "skipped"
		case sub.BaseURL == "" || sub.APIKey == "":
			r.Status = "skipped"
			r.Error = "missing base_url or api_key"
			log.WithFields(log.Fields{"sub": sub.Name, "has_baseurl": sub.BaseURL != "", "has_apikey": sub.APIKey != ""}).Debug("[LLM] RefreshModelEntries: skipping sub (missing base_url or api_key)")
		default:
			r.Status = "pending"
		}
		results = append(results, r)
		resultByID[sub.ID] = &results[len(results)-1]
	}

	const concurrency = 8
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for _, sub := range subs {
		if !sub.Enabled || sub.BaseURL == "" || sub.APIKey == "" {
			continue
		}
		wg.Add(1)
		go func(s *common.LLMSubscription) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r := resultByID[s.ID]
			client := f.createClientFromSub(s, "")
			if client == nil {
				r.Status = "noclient"
				r.Error = "无法创建 LLM 客户端（检查 provider/base_url）"
				return
			}
			loader, ok := client.(llm.ModelLoader)
			if !ok {
				r.Status = "noloader"
				return
			}
			// Retry the /models fetch with the SAME policy as every other LLM
			// request: llm.IsRetryableError + exponential backoff. Without it a
			// transient blip (gateway hiccup, brief 5xx) silently left the model
			// list unrefreshed, with no recourse but to hit refresh again.
			// Bounded to 3 attempts with short delays because the UI panel is
			// waiting on this.
			const modelsFetchAttempts = 3
			var fetchErr error
			for attempt := 0; attempt < modelsFetchAttempts; attempt++ {
				if attempt > 0 {
					time.Sleep(time.Duration(1<<uint(attempt-1)) * time.Second) // 1s, 2s
				}
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				fetchErr = loader.LoadModelsFromAPI(ctx)
				cancel()
				if fetchErr == nil {
					break
				}
				if !llm.IsRetryableError(fetchErr) {
					break // 用户取消 / 输入超长等确定性失败，重试无意义
				}
			}
			if fetchErr != nil {
				r.Status = "fail"
				r.Error = truncateErrMsg(fetchErr.Error())
				log.WithFields(log.Fields{"sub": s.Name, "base_url": s.BaseURL, "has_apikey": s.APIKey != "", "err": fetchErr.Error()}).Warn("[LLM] RefreshModelEntries: /models fetch failed")
				return
			}
			r.Status = "ok"
			if models, gerr := f.subscriptionSvc.GetModels(s.ID); gerr == nil {
				r.ModelCount = len(models)
			}
		}(sub)
	}
	wg.Wait()
	return results
}

// truncateErrMsg shortens an error message for user-facing display. Long SDK
// errors (HTTP body dumps, stack traces) would flood the chat output.
// Rune-safe: error bodies routinely contain CJK/UTF-8 text.
func truncateErrMsg(msg string) string {
	const max = 120
	if len(msg) <= max {
		return msg
	}
	return tools.TruncateHeadPreview(msg, max)
}

// GetLLMForModel returns (client, subID, model, maxContext, thinkingMode,
// maxOutputTokens, usedCustom). Model-subscription integration: the model
// ALWAYS travels with its owning subscription id — subID is empty only for the
// deployment-level defaultLLM fallback (which has no subscription behind it).
// All subscription-derived values come from a single subscription, guaranteeing
// consistency. Used by SubAgent when a role specifies a model (or a tier name
// like vanguard/balance/swift).
//
// Input resolution happens exactly once, here:
//   - tier name → resolveTierModel (tier values are always "subID|model")
//   - explicit pair "subID|model" → used directly
//   - ⛔ bare model name → NOT resolvable (logged as an error; the caller must
//     pass the subscription id with the model — see the hard rule in AGENTS.md)
//
// There are NO "any subscription + arbitrary model name" hard-tries and no
// name-based owner lookup: a model without an explicit subscription falls back
// to the session/deployment default (usedCustom=false).
func (f *LLMFactory) GetLLMForModel(senderID, targetModel string) (llm.LLM, string, string, int, string, int, bool) {
	subID, resolvedModel, fromTier := f.resolveTierModel(senderID, targetModel)

	switch {
	case resolvedModel == "":
		// Tier name that is not configured (resolveTierModel exhausted the
		// fallback chain), or an empty input → deployment default.
		client, model, maxCtx, tm, maxOut := f.GetLLM(senderID)
		return client, "", model, maxCtx, tm, maxOut, false

	case subID != "":
		// Tier config with an explicit (subID, model) pair — the normal path
		// since v62 (tier values are always "subID|model").
		if f.subscriptionSvc != nil {
			if sub, err := f.subscriptionSvc.GetSubscription(subID); err == nil && sub != nil && sub.Enabled {
				if client := f.createClientFromSub(sub, resolvedModel); client != nil {
					source := "tier-pair"
					if !fromTier {
						source = "pair"
					}
					log.WithFields(log.Fields{"model": resolvedModel, "sub": sub.Name, "source": source}).Info("[LLM] GetLLMForModel: matched via (subID, model) pair")
					return client, sub.ID, resolvedModel, f.resolveEffectiveContext(resolvedModel, sub.ID), sub.ThinkingMode, sub.MaxOutputTokens, true
				}
			}
		}
		log.WithFields(log.Fields{"subID": subID, "model": resolvedModel, "tier": fromTier}).Warn("[LLM] GetLLMForModel: subscription for (subID, model) pair not found; falling back to default")

	default:
		// ⛔ 严禁用模型名单独解析模型。具体模型只能和它的订阅一起寻址：
		// "<subID>|<model>"（与 tier 配置值同一形式）。曾按模型名找"提供该模型
		// 的订阅"——同名模型挂多个订阅时必须猜（真实数据：glm-5.3 在
		// mint(1M)/mintcn(0)/openai mint(0) 下都有行），猜错就把别的订阅的
		// per-model 配置（max_context=0）当成了这个模型的配置。调用方必须传
		// pair；传裸名不解析，直接回落到会话/部署默认。
		if pairID, pairModel := parseTierValue(resolvedModel); pairID != "" && pairModel != "" {
			if sub, err := f.subscriptionSvc.GetSubscription(pairID); err == nil && sub != nil && sub.Enabled {
				if client := f.createClientFromSub(sub, pairModel); client != nil {
					log.WithFields(log.Fields{"model": pairModel, "sub": sub.Name}).Info("[LLM] GetLLMForModel: matched explicit (subID, model) pair")
					return client, sub.ID, pairModel, f.resolveEffectiveContext(pairModel, sub.ID), sub.ThinkingMode, sub.MaxOutputTokens, true
				}
			}
			log.WithFields(log.Fields{"sub_id": pairID, "model": pairModel}).Warn("[LLM] GetLLMForModel: explicit (subID, model) pair unusable; falling back to default")
			break
		}
		log.WithField("model", resolvedModel).Error("[LLM] GetLLMForModel: bare model name is not resolvable — pass '<subID>|<model>'(or a tier name); using the session/deployment default")
	}

	// Fallback: deployment-level defaultLLM (cfg.LLM). No subscription behind
	// it — subID is empty and usedCustom=false.
	client, model, maxCtx, tm, maxOut := f.GetLLM(senderID)
	return client, "", model, maxCtx, tm, maxOut, false
}

// ─── Tier resolution ─────────────────────────────────────

func normalizeModelTier(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "vanguard", "strong":
		return "vanguard"
	case "balance", "medium":
		return "balance"
	case "swift", "weak":
		return "swift"
	default:
		return ""
	}
}

func (f *LLMFactory) resolveTierModel(senderID, value string) (subID, model string, fromTier bool) {
	tier := normalizeModelTier(value)
	if tier == "" {
		return "", value, false
	}
	// Tier config is per-user, stored in user_settings DB (same pattern as
	// thinking_mode). Key: "tier_vanguard" / "tier_balance" / "tier_swift".
	// Value: "subID|model" or legacy plain "model".
	raw := f.userTierModel(senderID, tier)
	if raw != "" {
		s, m := parseTierValue(raw)
		return s, m, true
	}
	fallback := ""
	switch tier {
	case "swift", "vanguard":
		fallback = "balance"
	case "balance":
		fallback = "vanguard"
	}
	if fallback != "" {
		raw = f.userTierModel(senderID, fallback)
		if raw != "" {
			s, m := parseTierValue(raw)
			return s, m, true
		}
	}
	return "", "", true
}

// canonicalSettingsSender is the sender ID under which global user settings
// (tier configs, thinking_mode) are stored via the CLI settings panel. Non-CLI
// channels (GitHub, Feishu, Web) have different sender IDs, so global setting
// queries fall back to this canonical sender — making tier/thinking config a
// single per-user value regardless of which channel the LLM call comes from.
const canonicalSettingsSender = "cli_user"

// getGlobalSetting reads a canonical-channel user setting for the single
// operator: the sender dimension (every UserContext sender collapses to
// "cli_user") IS the global dimension. `channelName` is the canonical channel
// the key is stored under (channel.ThinkingModeChannel for thinking/tiers,
// channel.MaxConcurrencyChannel for concurrency). The fallback to the canonical
// CLI sender covers direct caller-site passes of non-collapsed senders (early
// init, cron paths).
func (f *LLMFactory) getGlobalSetting(senderID, channelName, key string) string {
	// Sender-dimension exact row.
	if val := f.getSetting(senderID, channelName, key); val != "" {
		return val
	}
	// Canonical CLI sender fallback.
	if senderID != canonicalSettingsSender {
		return f.getSetting(canonicalSettingsSender, channelName, key)
	}
	return ""
}

// userTierModel returns the per-user tier model setting from user_settings DB.
// Value is "subID|model" or legacy plain "model". Returns "" when unset.
// Falls back to canonical sender so non-CLI channels inherit CLI tier config.
func (f *LLMFactory) userTierModel(senderID, tier string) string {
	return f.getGlobalSetting(senderID, thinkingModeChannel, "tier_"+tier)
}

// parseTierValue splits a tier config value into (subID, model).
// Supports both "subID|model" (new format) and plain "model" (legacy).
func parseTierValue(s string) (subID, model string) {
	s = strings.TrimSpace(s)
	if idx := strings.Index(s, "|"); idx >= 0 {
		return s[:idx], s[idx+1:]
	}
	return "", s
}

// guessProvider 根据模型名猜测 provider。
func guessProvider(model string) string {
	switch {
	case strings.Contains(model, "claude"):
		return "anthropic"
	case strings.Contains(model, "gpt") || strings.Contains(model, "o1") || strings.Contains(model, "o3") || strings.Contains(model, "chatgpt"):
		return "openai"
	case strings.Contains(model, "deepseek"):
		return "deepseek"
	case strings.Contains(model, "gemini"):
		return "google"
	case strings.Contains(model, "qwen"):
		return "qwen"
	default:
		return ""
	}
}

// ─── Concurrency settings ────────────────────────────────

// Setting keys used by LLMFactory for concurrency control.
// Must match keys stored in user_settings DB (written by settings panel).
//
// There is exactly ONE knob: `max_concurrency`, stored under the canonical
// channel (channel.MaxConcurrencyChannel). The former `subagent_max_concurrency`
// key was a duplicate definition and has been deleted — SubAgents share the
// single operator-level cap.
const settingMaxConcurrency = channel.SettingMaxConcurrency

func parseOrDefault(s string, defaultVal int) int {
	if s == "" {
		return defaultVal
	}
	var v int
	if _, err := fmt.Sscanf(s, "%d", &v); err != nil || v <= 0 {
		return defaultVal
	}
	return v
}

// LLMSemAcquireForUser returns the acquire function gating ALL LLM calls of the
// operator (shared and personal LLM alike).
//
// The capacity comes from the canonical max_concurrency row
// (channel.MaxConcurrencyChannel) — NEVER from the caller's channel. Reading it
// with the caller's channel meant Web/Feishu sessions (channel "web"/"feishu")
// found no row and silently fell back to llm.DefaultLLMConcurrency (5) while the
// panel displayed 100+, so "4-5 subagents already stall" (user report
// 2026-09-17). One key, one row, one value.
func (f *LLMFactory) LLMSemAcquireForUser(senderID string, _ string) func(context.Context) func() {
	if f.llmSemManager == nil {
		return nil
	}
	llmKey := "global"
	if f.HasCustomLLM(senderID) {
		llmKey = "personal"
	}
	return func(ctx context.Context) func() {
		cap := parseOrDefault(f.getGlobalSetting(senderID, channel.MaxConcurrencyChannel, settingMaxConcurrency), -1)
		if cap <= 0 {
			cap = llm.DefaultLLMConcurrency
		}
		log.WithFields(log.Fields{
			"sender": senderID,
			"llmKey": llmKey,
			"cap":    cap,
		}).Debug("LLMSemAcquireForUser: resolved capacity")
		return f.llmSemManager.Acquire(ctx, senderID, llmKey, func() int { return cap })
	}
}

// SubAgentSemAcquireForUser returns the acquire function gating SubAgent-created
// LLM calls. It reads the SAME canonical knob as LLMSemAcquireForUser — the
// separate `subagent_max_concurrency` key was a duplicate definition and has
// been removed.
func (f *LLMFactory) SubAgentSemAcquireForUser(senderID string, _ string) func(context.Context) func() {
	if f.llmSemManager == nil {
		return nil
	}
	return func(ctx context.Context) func() {
		cap := parseOrDefault(f.getGlobalSetting(senderID, channel.MaxConcurrencyChannel, settingMaxConcurrency), llm.DefaultLLMConcurrency)
		return f.llmSemManager.Acquire(ctx, senderID, "subagent", func() int { return cap })
	}
}

func (f *LLMFactory) getSetting(senderID, channel, key string) string {
	if f.settingsSvc == nil {
		return ""
	}
	settings, err := f.settingsSvc.GetSettings(channel, senderID)
	if err != nil || settings == nil {
		return ""
	}
	return settings[key]
}

// thinkingModeChannel is the canonical channel under which the global
// thinking_mode user setting is stored. The CLI settings panel and Ctrl+M
// toggle both write here, and ResolveLLM reads here regardless of the actual
// call channel — making thinking a single per-user value.
//
// The constant itself lives in the channel package (channel.ThinkingModeChannel)
// to avoid an import cycle: channel/cli and agent both need it, and agent
// already imports channel while channel/cli cannot import agent.
const thinkingModeChannel = channel.ThinkingModeChannel

// userThinkingMode returns the global thinking_mode user setting for a sender
// (the Ctrl+M toggle / /settings Select), stored under the canonical channel.
// Returns "" (auto) when unset or the settings service is unavailable.
// Falls back to canonical sender so non-CLI channels inherit CLI thinking_mode.
// Per-model overrides still win above this; sub.ThinkingMode is no longer
// consulted.
func (f *LLMFactory) userThinkingMode(senderID string) string {
	return f.getGlobalSetting(senderID, thinkingModeChannel, "thinking_mode")
}
