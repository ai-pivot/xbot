package serverapp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"xbot/internal/sessionaddr"

	"xbot/agent"
	"xbot/bus"
	"xbot/channel"
	"xbot/channel/feishu"
	"xbot/channel/web"
	"xbot/config"
	"xbot/event"
	llm_pkg "xbot/llm"
	log "xbot/logger"
	"xbot/oauth"
	"xbot/oauth/providers"
	"xbot/plugin"
	"xbot/push"
	"xbot/registry"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"xbot/storage"
	"xbot/storage/common"
	"xbot/tools"
	"xbot/tools/feishu_mcp"
	"xbot/version"
)

// injectProxyLLM checks whether the machine a session is bound to declares a
// local LLM, and if so injects a ProxyLLM so generation happens on that machine.
//
// routingKey is the session key ("channel:chatID") — with session-scoped runner
// bindings there is no user-level "active runner" any more.
func injectProxyLLM(routingKey string, ag *agent.Agent) {
	store := tools.GetRunnerStore()
	if store == nil {
		return
	}
	router, _ := tools.GetSandbox().(*tools.SandboxRouter)
	if router == nil {
		return
	}
	activeName := router.GetSessionRunner(routingKey)
	if activeName == "" || !router.IsRunnerOnline(activeName) {
		return
	}
	runners, err := store.List()
	if err != nil {
		return
	}
	for _, r := range runners {
		if r.Name == activeName {
			llm := r.LLMSettings()
			if llm.HasLLM() {
				sb := tools.GetSandbox()
				if sb == nil {
					return
				}
				router, ok := sb.(*tools.SandboxRouter)
				if !ok || router.Remote() == nil {
					return
				}
				rs := router.Remote()
				proxy := &llm_pkg.ProxyLLM{
					GenerateFunc: func(ctx context.Context, _, model string, messages []llm_pkg.ChatMessage, tools []llm_pkg.ToolDefinition, thinkingMode string) (*llm_pkg.LLMResponse, error) {
						return rs.LLMGenerate(ctx, model, messages, tools, thinkingMode)
					},
					ListModelsFunc: func() []string {
						ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
						defer cancel()
						models, err := rs.LLMModels(ctx)
						if err != nil {
							return nil
						}
						return models
					},
				}
				model := llm.Model
				if model == "" {
					model = ag.GetDefaultModel()
				}
				ag.SetProxyLLM(routingKey, proxy, model)
				log.Infof("ProxyLLM injected for session=%s runner=%s provider=%s", routingKey, activeName, llm.Provider)
			} else {
				ag.ClearProxyLLM(routingKey)
			}
			return
		}
	}
}

// setupLogging initializes the logger.
func setupLogging(cfg *config.Config) {
	if err := setupLogger(cfg.Log, cfg.Agent.WorkDir); err != nil {
		log.WithError(err).Fatal("Failed to setup logger")
	}
}

// setupLLM creates the LLM client.
func setupLLM(cfg *config.Config) (llm_pkg.LLM, error) {
	return createLLM(cfg.LLM, llm_pkg.RetryConfig{
		Attempts: uint(cfg.Agent.LLMRetryAttempts),
		Delay:    time.Duration(cfg.Agent.LLMRetryDelay),
		MaxDelay: time.Duration(cfg.Agent.LLMRetryMaxDelay),
		Timeout:  time.Duration(cfg.Agent.LLMRetryTimeout),
	})
}

// oauthTokenAdapter bridges the backend-neutral storage.OAuthTokenStore to the
// oauth package's TokenStorage contract.
//
// Why the indirection: oauth/ must not import storage (storage imports oauth-free
// packages, and a cycle would appear the moment oauth needed storage types). The
// adapter keeps the dependency pointing one way — serverapp depends on both.
type oauthTokenAdapter struct {
	store storage.OAuthTokenStore
}

func (a *oauthTokenAdapter) GetToken(ctx context.Context, provider, channel, chatID string) (*oauth.Token, error) {
	t, err := a.store.GetOAuthToken(provider, channel, chatID)
	if err != nil || t == nil {
		return nil, err
	}
	return &oauth.Token{
		AccessToken:  t.AccessToken,
		RefreshToken: t.RefreshToken,
		ExpiresAt:    t.ExpiresAt,
		Scopes:       t.Scopes,
		Raw:          t.Raw,
	}, nil
}

func (a *oauthTokenAdapter) SetToken(ctx context.Context, provider, channel, chatID string, token *oauth.Token) error {
	return a.store.SetOAuthToken(provider, channel, chatID, &storage.OAuthToken{
		AccessToken:  token.AccessToken,
		RefreshToken: token.RefreshToken,
		ExpiresAt:    token.ExpiresAt,
		Scopes:       token.Scopes,
		Raw:          token.Raw,
	})
}

func (a *oauthTokenAdapter) DeleteToken(ctx context.Context, provider, channel, chatID string) error {
	return a.store.DeleteOAuthToken(provider, channel, chatID)
}

// Close is a no-op: the store is owned by the storage backend, not by OAuth.
func (a *oauthTokenAdapter) Close() error { return nil }

// setupOAuth creates the OAuth server and manager on top of the storage backend.
//
// It takes the token store instead of opening a SQLite file: on the PG backend
// there is no SQLite main DB at all, and the previous wiring simply disabled OAuth
// there — the OAuth server silently disappeared when switching backends.
func setupOAuth(cfg *config.Config, tokenStore storage.OAuthTokenStore) (*oauth.Server, *oauth.Manager, *providers.FeishuProvider, error) {
	if !cfg.OAuth.Enable || tokenStore == nil {
		return nil, nil, nil, nil
	}

	oauthManager := oauth.NewManager(&oauthTokenAdapter{store: tokenStore})
	feishuProvider := providers.NewFeishuProvider(cfg.Feishu.AppID, cfg.Feishu.AppSecret, cfg.OAuth.BaseURL+"/oauth/callback")
	oauthManager.RegisterProvider(feishuProvider)
	oauthServer := oauth.NewServer(oauth.Config{Enable: true, Host: cfg.OAuth.Host, Port: cfg.OAuth.Port, BaseURL: cfg.OAuth.BaseURL}, oauthManager)
	log.WithFields(log.Fields{"port": cfg.OAuth.Port, "baseURL": cfg.OAuth.BaseURL}).Info("OAuth server started")
	return oauthServer, oauthManager, feishuProvider, nil
}

// maskAPIKey masks an API key for safe transport over WS RPC.
// Shows first 4 chars + "****" so users can identify the key.
func maskAPIKey(key string) string {
	if len(key) <= 4 {
		return "****"
	}
	return key[:4] + "****"
}

// resolveStaticDir returns the frontend static directory.
// Priority: explicit config → binary-relative web/dist → XBOT_HOME/web/dist.
func resolveStaticDir(cfg *config.Config) string {
	if cfg.Web.StaticDir != "" {
		return cfg.Web.StaticDir
	}
	// 1. Binary-relative: <exe_dir>/web/dist/ (Docker image layout)
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "web", "dist")
		if fi, err := os.Stat(filepath.Join(candidate, "index.html")); err == nil && !fi.IsDir() {
			return candidate
		}
	}
	// 2. XBOT_HOME-relative: ~/.xbot/web/dist/ (install script layout)
	if home := config.XbotHome(); home != "" {
		candidate := filepath.Join(home, "web", "dist")
		if fi, err := os.Stat(filepath.Join(candidate, "index.html")); err == nil && !fi.IsDir() {
			return candidate
		}
	}
	return ""
}

// createChannelInstance creates a channel instance by name using current config.
// Returns nil for channels that require complex setup (e.g. web with DB/OSS).
// Used for dynamic channel start/stop without server restart.
// feishuChannelOutput 返回飞书进度渲染方式：默认 "cot"（原生思考过程，对齐 dsh-lark），
// 可用 channels.feishu.output 覆盖（"card" 回退到 CardKit 流式卡片）。
func feishuChannelOutput(cfg *config.Config) string {
	if out := strings.TrimSpace(cfg.Feishu.Output); out != "" {
		return out
	}
	return "cot"
}

func createChannelInstance(name string, cfg *config.Config, msgBus *bus.MessageBus) channel.Channel {
	switch name {
	case "feishu":
		return feishu.NewFeishuChannel(feishu.FeishuConfig{
			AppID:             cfg.Feishu.AppID,
			AppSecret:         cfg.Feishu.AppSecret,
			EncryptKey:        cfg.Feishu.EncryptKey,
			VerificationToken: cfg.Feishu.VerificationToken,
			AllowFrom:         cfg.Feishu.AllowFrom,
			Output:            feishuChannelOutput(cfg),
		}, msgBus)
	default:
		// 插件 channel：从 ChannelProviderRegistry 查找
		reg := GetChannelProviderRegistry()
		if reg == nil {
			return nil
		}
		provider, ok := reg.Get(name)
		if !ok {
			return nil
		}
		pluginCfg := GetPluginChannelConfig(cfg, name)
		ch, err := provider.CreateChannel(pluginCfg, msgBus)
		if err != nil {
			log.WithError(err).WithField("channel", name).Error("Plugin channel creation failed")
			return nil
		}
		return ch
	}
}

// channelShouldRun returns true if the given channel should be running
// based on the current config.
func channelShouldRun(cfg *config.Config, name string) bool {
	switch name {
	case "feishu":
		return cfg.Feishu.Enabled
	default:
		// 插件 channel：从 ChannelProviderRegistry 查找并委托 IsEnabled
		reg := GetChannelProviderRegistry()
		if reg == nil {
			return false
		}
		provider, ok := reg.Get(name)
		if !ok {
			return false
		}
		pluginCfg := GetPluginChannelConfig(cfg, name)
		return provider.IsEnabled(pluginCfg)
	}
}

// GetPluginChannelConfig 从 config.Channels 中读取插件 channel 的配置。
// 如果 config.Channels 为空或 name 不存在，返回空 map。
func GetPluginChannelConfig(cfg *config.Config, name string) map[string]string {
	if cfg == nil || cfg.Channels == nil {
		return nil
	}
	return cfg.Channels[name]
}

// registerChannels creates and registers all channels.
//
// store is the backend-agnostic storage layer (SQLite adapter or PG). The web
// channel and its callbacks read user settings, tenants, sessions and web-user
// auth through it, so the same wiring serves SQLite and PG with no raw SQL
// handle threaded through.
func registerChannels(disp *channel.Dispatcher, cfg *config.Config, msgBus *bus.MessageBus, ag *agent.Agent, store storage.Storage, workDir string) (*feishu.FeishuChannel, *web.WebChannel, *push.Service, error) {
	var feishuCh *feishu.FeishuChannel
	var webCh *web.WebChannel
	pushSvc := push.NewService(cfg.Push, store)
	if cfg.Feishu.Enabled {
		feishuCh = feishu.NewFeishuChannel(feishu.FeishuConfig{
			AppID:             cfg.Feishu.AppID,
			AppSecret:         cfg.Feishu.AppSecret,
			EncryptKey:        cfg.Feishu.EncryptKey,
			VerificationToken: cfg.Feishu.VerificationToken,
			AllowFrom:         cfg.Feishu.AllowFrom,
			Output:            feishuChannelOutput(cfg),
		}, msgBus)
		disp.Register(feishuCh)

	}

	// Multimodal image resolver is deployment-wide, NOT web-only: view_image and
	// Feishu inbound images produce local view_images refs that must be
	// materialized even when the web channel is disabled (CR: resolver 只在
	// cfg.Web.Enable 分支内注册 → 纯 CLI / 纯 Feishu 部署的视觉静默失效).
	// The OSS provider (web uploads) is filled in below when web+OSS are on;
	// nil is fine — the resolver still handles view_images refs and data: URLs.
	var imgProvider web.OSSProvider

	// Wire AskUser / WriteArtifact runtime hooks unconditionally so CLI,
	// Feishu, and headless runtimes work even when Web UI is disabled.
	// If cfg.Web.Enable is true below, buildWebCallbacksWithWeb re-wires them
	// with the live Web SSE broadcaster attached.
	wireInteractionCallbacks(ag, nil)

	if cfg.Web.Enable {
		if store != nil {
			webCh = web.NewWebChannel(web.WebChannelConfig{
				Host:       cfg.Web.Host,
				Port:       cfg.Web.Port,
				Store:      store,
				AdminToken: cfg.Admin.Token,
				InviteOnly: cfg.Web.IsInviteOnly(),
				PublicURL:  cfg.Sandbox.PublicURL,
				// Explicit: config.json web.preview_origins, already replaced by
				// XBOT_PREVIEW_ORIGINS in applyEnvOverrides when that is set.
				PreviewOrigins: cfg.Web.PreviewOrigins,
			}, msgBus)
			if len(cfg.Web.PreviewOrigins) > 0 {
				log.WithField("preview_origins", cfg.Web.PreviewOrigins).Info("Web preview authorization enabled for configured origins")
			}
			// Auto-detect frontend static files if not explicitly configured.
			staticDir := resolveStaticDir(cfg)
			if staticDir != "" {
				webCh.SetStaticDir(staticDir)
				log.WithField("static_dir", staticDir).Info("Frontend static files detected")
			} else {
				// Web is enabled but no static dir resolved — the server will run
				// in API-only mode (no Web UI). Point the operator at the fix.
				log.Warn("Web UI static files NOT found (web.static_dir unset, no " +
					filepath.Join(config.XbotHome(), "web", "dist") + ", no binary-relative web/dist). " +
					"The server runs in API-only mode. Fix with: xbot-cli setup (downloads the web dist + built-in plugins for this release)")
			}
			// Web file uploads go through cloud OSS only — no local storage
			webCh.SetWorkDir(workDir)
			// Set OSS provider for file storage. The same provider powers the
			// multimodal image resolver (stable image references → base64 data
			// URLs at LLM-request-build time, see serverapp/image_resolver.go).
			// NOTE: imgProvider is declared OUTSIDE the web block (deployment-wide
			// resolver registration below).
			// 存储后端：**唯一构建路径**（与 Web 设置的热切换共用 buildStorageProvider，
			// 避免两处实现漂移）。空 provider ⇒ 本地 static（免配置即用）。
			provider, provName, perr := buildStorageProvider(cfg)
			if perr != nil {
				log.WithError(perr).WithField("provider", cfg.OSS.Provider).
					Warn("Storage provider unavailable — falling back to local static storage")
				provider, provName, _ = buildStorageProvider(&config.Config{})
			}
			imgProvider = provider
			webCh.SetOSSProvider(provider)
			SetActiveStorageProvider(provName)
			if provName == "local" {
				if cfg.OSS.Provider == "" {
					log.Info("Storage provider: local static (default — no oss.provider configured)")
				}
			} else {
				log.WithField("provider", provName).Info("OSS provider configured")
			}
			webCh.SetCallbacks(buildWebCallbacksWithWeb(cfg, ag, pushSvc, webCh))
			// Wire BgTaskManager real-time output + lifecycle push → WebChannel
			// bg_task_output SSE/WS events across ALL channels (web, agent subagents,
			// cli, feishu) so BackgroundPanel and MissionStrip update with zero lag.
			if bgMgr := ag.BgTaskManager(); bgMgr != nil {
				bgMgr.SetOnOutput(func(sessionKey, taskID, delta string) {
					if ch, chatID, ok := strings.Cut(sessionKey, ":"); ok && chatID != "" {
						webCh.SendBgTaskOutputForChannel(ch, chatID, taskID, delta)
					}
				})
				bgMgr.SetOnLifecycle(func(sessionKey, taskID, status, command string) {
					if ch, chatID, ok := strings.Cut(sessionKey, ":"); ok && chatID != "" {
						webCh.SendBgTaskLifecycle(ch, chatID, taskID, status, command)
					}
				})
			}
			// Wire runner lifecycle into the Web channel. With session-scoped
			// bindings there is no "active runner" — when a machine connects or
			// disappears we walk the sessions bound to it.
			sb := tools.GetSandbox()
			if sb != nil {
				if router, ok := sb.(*tools.SandboxRouter); ok {
					if remote := router.Remote(); remote != nil {
						remote.OnRunnerStatusChange = func(runnerName string, online bool) {
							// The status event is global; every client re-reads the
							// session bindings from runner_session_get.
							webCh.PushRunnerStatus("", runnerName, online)
							for _, sessionKey := range router.SessionsForRunner(runnerName) {
								if online {
									injectProxyLLM(sessionKey, ag)
								} else {
									ag.ClearProxyLLM(sessionKey)
								}
							}
						}
						remote.OnSyncProgress = func(runnerName, phase, message string) {
							webCh.PushSyncProgress(runnerName, phase, message)
						}
					}
				}
			}
			disp.Register(webCh)
			// Inject the plugin widget registry (WidgetSubscriber). Structured
			// web widgets are pushed per web-subscribed chatID on update.
			if pm := ag.PluginManager(); pm != nil {
				webCh.SetWidgetRegistry(pm.WidgetRegistry())
				if reg := ag.WebUIRegistry(); reg != nil {
					webCh.SetWebUIRegistry(reg)
				}
			}
			// Serve plugin web ESM modules at /plugins/<id>/web/*.
			//
			// Deliberately OUTSIDE the plugin-manager guard: these directories are
			// a pure function of XBOT_HOME, and a public share page must be able to
			// load a plugin's renderer even if the plugin subsystem is disabled
			// (module_url resolution just reads plugin.json from them). Gating it on
			// pm != nil silently broke shared links.
			webCh.SetPluginDirs(plugin.DefaultPluginDirs(config.XbotHome()))
		} else {
			log.Warn("Web channel enabled but no database available, skipping")
		}
	}

	// Multimodal vision wiring — DEPLOYMENT-WIDE (outside the web block): the
	// image resolver materializes image references (view_image's
	// /api/files/viewimg/ refs, Feishu inbound images, web uploads'
	// /api/files/download?key= refs, absolute URLs) into base64 parts at
	// LLM-request-build time. Registering it inside `if cfg.Web.Enable` left
	// pure CLI / Feishu deployments without a resolver, silently degrading
	// every image to a placeholder even with vision=1 (CR: 多模态 resolver 只在
	// cfg.Web.Enable 分支内注册). imgProvider is nil when web+OSS are off — the
	// resolver still handles view_images refs and data: URLs.
	resolver := NewImageResolver(imgProvider, config.XbotHome(), workDir)
	if store != nil {
		resolver.SetFileStore(store.LLMFiles())
	}
	SetImageResolver(resolver)
	ag.LLMFactory().SetImageResolver(resolver)

	// 文件存储热切换（Web 设置 → 存储 → 保存）：重建 provider + 重注册多模态解析器，
	// **无需重启**。webCh 为 nil（web 未启用）时只更新解析器（view_image / 飞书入站
	// 仍需要 provider 才能把引用 materialize 成 data: URL）。
	SetStorageApplier(func(c *config.Config) (string, error) {
		p, name, err := buildStorageProvider(c)
		if err != nil {
			return "", err
		}
		if webCh != nil {
			webCh.SetOSSProvider(p)
		}
		r := NewImageResolver(p, config.XbotHome(), workDir)
		if store != nil {
			r.SetFileStore(store.LLMFiles())
		}
		SetImageResolver(r)
		ag.LLMFactory().SetImageResolver(r)
		SetActiveStorageProvider(name)
		log.WithField("provider", name).Info("Storage provider switched (hot apply)")
		return name, nil
	})
	// ── Web-only tool: share_file ─────────────────────────────────────────
	// Registers the `share_file` tool that lets the agent publish a local file
	// as a web-accessible URL. Uses the same OSS provider as web uploads
	// (local disk / Qiniu / S3). Only registered when web is enabled —
	// pure CLI/Feishu deployments don't have a web server to serve the URL.
	if cfg.Web.Enable && imgProvider != nil {
		sharer := NewWebFileSharer(imgProvider, config.XbotHome())
		shareTool := tools.NewShareFileTool(sharer)
		ag.RegisterCoreTool(shareTool)
		ag.RegisterTool(shareTool)
	}

	// 注册插件 channel（从 ChannelProviderRegistry 查找）
	registerPluginChannels(cfg, msgBus, disp)

	// 热重载后重建插件 channel：`/plugin reload-all`（config reload_plugins）
	// 只重启插件**进程**，不会重建 channel 进程 —— 而插件渠道的实际收发逻辑
	// 跑在 channel 进程里。结果：reload 后通道仍是旧进程（甚至已断线），
	// 新代码永不生效，表现为"reload 成功了但机器人没反应"。
	// 这里注册一个 reload 回调，让每次 reload 都重新创建插件 channel。
	RegisterPluginChannelRebuilder(func() {
		registerPluginChannels(cfg, msgBus, disp)
	})
	// 挂到 PluginManager 的 reload 钩子：`/plugin reload-all` 或配置保存触发的
	// 插件重载都会走到这里，从而**重建 channel 进程**（否则新代码/新配置永不生效）。
	if pm := ag.PluginManager(); pm != nil {
		pm.OnReload(RebuildPluginChannels)
	}

	return feishuCh, webCh, pushSvc, nil
}

// pluginChannelRebuilders 保存 reload 后需要重跑的 channel 注册逻辑。
var (
	pluginChannelRebuildersMu sync.Mutex
	pluginChannelRebuilders   []func()
)

// RegisterPluginChannelRebuilder 注册一个"插件重载后重建 channel"的回调。
func RegisterPluginChannelRebuilder(fn func()) {
	pluginChannelRebuildersMu.Lock()
	defer pluginChannelRebuildersMu.Unlock()
	pluginChannelRebuilders = append(pluginChannelRebuilders, fn)
}

// RebuildPluginChannels 依次执行已注册的重建回调（由 plugin 的 reload 钩子触发）。
func RebuildPluginChannels() {
	pluginChannelRebuildersMu.Lock()
	fns := append([]func(){}, pluginChannelRebuilders...)
	pluginChannelRebuildersMu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// registerPluginChannels 把 ChannelProviderRegistry 里的每个 provider 实例化为
// channel 并注册/启动（可重复调用：用于启动期与插件热重载后重建）。
func registerPluginChannels(cfg *config.Config, msgBus *bus.MessageBus, disp *channel.Dispatcher) {
	reg := GetChannelProviderRegistry()
	if reg == nil {
		return
	}
	for _, provider := range reg.List() {
		name := provider.Name()
		pluginCfg := GetPluginChannelConfig(cfg, name)
		// 重建前先停掉同名旧 channel（含它的子进程），否则每次 reload 都留一个
		// 孤儿 transport —— 实测 reload 后会出现两个 qq-plugin 进程，旧的那个
		// 还在抢同一 bot 的 WS 连接。
		if old, ok := disp.GetChannel(name); ok && old != nil {
			old.Stop()
			log.WithField("channel", name).Info("Plugin channel stopped (before rebuild)")
		}

		if !provider.IsEnabled(pluginCfg) {
			continue
		}
		ch, err := provider.CreateChannel(pluginCfg, msgBus)
		if err != nil {
			log.WithError(err).WithField("channel", name).Error("Failed to create plugin channel")
			continue
		}
		disp.Register(ch)

		// If the channel is a ChannelPluginTransport, start its readLoop
		// for bidirectional JSON-RPC communication.
		if transport, ok := ch.(*agent.ChannelPluginTransport); ok {
			if err := transport.Start(); err != nil {
				log.WithError(err).WithField("channel", name).Error("Failed to start plugin transport")
				continue
			}
			go transport.Run(context.Background())
		}

		log.WithField("channel", name).Info("Plugin channel registered")
	}
}

// loadServerConfig resolves the server configuration selected by --config.
func loadServerConfig(configPath string) (*config.Config, error) {
	if configPath != "" {
		return config.LoadWithPath(configPath)
	}
	return config.Load(), nil
}

func Run(args []string) error {
	// Parse --config flag before loading config.
	// Usage: xbot --config /path/to/config.json
	var configPath string
	for i := 0; i < len(args); i++ {
		if (args[i] == "--config" || args[i] == "-config") && i+1 < len(args) {
			configPath = args[i+1]
			i++
		} else if len(args[i]) > 9 && args[i][:9] == "--config=" {
			configPath = args[i][9:]
		}
	}

	cfg, err := loadServerConfig(configPath)
	if err != nil {
		return err
	}

	setupLogging(cfg)
	defer log.Close()
	log.WithFields(log.Fields{
		"attempts":  cfg.Agent.LLMRetryAttempts,
		"delay":     time.Duration(cfg.Agent.LLMRetryDelay),
		"max_delay": time.Duration(cfg.Agent.LLMRetryMaxDelay),
		"timeout":   time.Duration(cfg.Agent.LLMRetryTimeout),
	}).Info("LLM retry policy configured")

	// 同一份配置（同一个 XBOT_HOME）只允许一个 serve 进程。
	//
	// 2026-10-21 主库损坏事故：/tmp 下误启动的 serve 没有设置
	// XBOT_HOME，于是落到 HOME=/home/smith，与 supervisord 管理的生产进程
	// 共用 /home/smith/.xbot/xbot.db，但两边 schema 版本不同（v75 / v76）。
	// 先退出的进程在 Close 时 checkpoint 并 unlink 了 -wal，另一方正在写的
	// 事务随即读到结构损坏的页 —— `database disk image is malformed (11)`。
	//
	// 锁在这里而不是 sqlite.Open()：CLI、测试、seed 脚本都可能合法地打开
	// 同一个库，真正危险的是「两个 serve 争一份配置」。
	serverLock, lockErr := AcquireServerLock(config.XbotHome())
	if lockErr != nil {
		log.WithError(lockErr).Error("Refusing to start a second xbot server for this home")
		return lockErr
	}
	defer serverLock.Release()
	log.WithField("lock", serverLock.Path()).Info("Acquired server lock for xbot home")

	llmClient, err := setupLLM(cfg)
	if err != nil {
		log.WithError(err).Fatal("Failed to create LLM client")
	}
	log.WithFields(log.Fields{"provider": cfg.LLM.Provider, "model": cfg.LLM.Model}).Info("LLM client created")

	workDir := cfg.Agent.WorkDir
	xbotDir := config.XbotHome()
	dbPath := config.DBFilePath()

	// PG 后端：跳过 SQLite 数据迁移（v1→v72 迁移链是 SQLite 专属）。
	// 但 setupOAuth / tokenDB 仍用 SQLite（web 认证 + runner token 持久化
	// 是独立于存储后端的轻量 SQLite 文件），不跳过。
	pgBackend := cfg.Storage.Type == "pg"
	if !pgBackend {
		if err := storage.MigrateIfNeeded(context.Background(), workDir, dbPath); err != nil {
			log.WithError(err).Fatal("Failed to migrate data to SQLite")
		}
	}

	// OAuth 在 InitServer 之后创建：它需要 storage（OAuth token 表现在由存储后端
	// 承载 —— SQLite 主库或 PG），而 storage 由 InitServer 建立。此前这里在
	// InitServer 之前打开一个独立 SQLite 文件，PG 路径下直接跳过 ⇒ OAuth 静默消失。
	var (
		oauthServer  *oauth.Server
		oauthManager *oauth.Manager
	)

	// 初始化沙箱
	tools.InitSandbox(cfg.Sandbox, workDir)

	// 初始化 ChannelProviderRegistry 并注入到 plugin 包。
	// 必须在 InitServer 之前调用，因为插件 Activate 可能在 InitServer 内触发。
	channelProviderReg := NewChannelProviderRegistry()
	SetChannelProviderRegistry(channelProviderReg)
	plugin.SetChannelProviderRegistrar(func(provider any) error {
		cp, ok := provider.(channel.ChannelProvider)
		if !ok {
			return fmt.Errorf("provider does not implement channel.ChannelProvider (got %T)", provider)
		}
		return channelProviderReg.Register(cp)
	})

	// Register the gRPC channel provider factory: creates stdioChannelPluginProvider
	// from ChannelProviderDecl. The provider spawns a dedicated process for the channel
	// and uses bidirectional JSON-RPC over stdin/stdout.
	// rpcTablePtr/registryPtr/agPtr are populated after initServerWithLifecycle returns,
	// while the factory may be invoked concurrently during plugin activation.
	// atomic.Pointer eliminates startup data races between writer and plugin closures.
	var rpcTablePtr atomic.Pointer[RPCTable]
	var registryPtr atomic.Pointer[tools.Registry]
	var agPtr atomic.Pointer[agent.Agent]
	plugin.SetChannelProviderFactory(func(decl *plugin.ChannelProviderDecl, _ *plugin.StdioPluginProcess) (any, error) {
		return &stdioChannelPluginProvider{
			decl:     decl,
			xbotHome: xbotDir,
			rpcDisp: func(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
				tbl := rpcTablePtr.Load()
				if tbl == nil {
					return nil, fmt.Errorf("rpc table not available")
				}
				return tbl.Dispatch(ctx, method, payload)
			},
			getRegistry: func() *tools.Registry { return registryPtr.Load() },
			agentGetter: func() *agent.Agent { return agPtr.Load() },
		}, nil
	})

	// Pre-declare atomic pointers so channelReconfigureFn can read them race-free.
	var (
		dispPtr   atomic.Pointer[channel.Dispatcher]
		msgBusPtr atomic.Pointer[bus.MessageBus]
	)

	// channelReconfigureFn is called after a channel config change (server-side only).
	channelReconfigureFn := func(name string) {
		disp := dispPtr.Load()
		msgBus := msgBusPtr.Load()
		if disp == nil || msgBus == nil {
			return
		}
		cfg := config.LoadFromFile(config.ConfigFilePath())
		if cfg == nil {
			return
		}
		_, running := disp.GetChannel(name)
		shouldRun := channelShouldRun(cfg, name)
		if shouldRun && !running {
			if ch := createChannelInstance(name, cfg, msgBus); ch != nil {
				disp.Register(ch)
				go func(n string, c any) {
					defer func() {
						if r := recover(); r != nil {
							log.WithField("channel", n).Error("Dynamic channel start panicked\n" + string(debug.Stack()))
						}
					}()
					if sc, ok := c.(interface{ Start() error }); ok {
						if err := sc.Start(); err != nil {
							log.WithError(err).WithField("channel", n).Error("Dynamic channel failed")
						}
					}
				}(ch.Name(), ch)
			}
		} else if !shouldRun && running {
			disp.Unregister(name)
		}
	}

	// Main server lifecycle context: created BEFORE InitServer so cancelling on
	// SIGINT/SIGTERM actually cancels ag.Run(ctx) as well as OAuth cleanup.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ag, rpcTable, disp, msgBus, agentRunDone, err := initServerWithLifecycle(ctx, cfg, llmClient, dbPath, workDir, xbotDir, cfg.Web.PersonaIsolation, channelReconfigureFn, nil)
	if err != nil {
		log.WithError(err).Fatal("Failed to init server")
	}
	agPtr.Store(ag)
	dispPtr.Store(disp)
	msgBusPtr.Store(msgBus)
	rpcTableCopy := rpcTable
	rpcTablePtr.Store(&rpcTableCopy)
	if ag != nil {
		registryPtr.Store(ag.Tools())
	}

	// OAuth 现在可以创建了：token 存储来自存储后端（SQLite 主库 / PG 的 oauth_tokens
	// 表），因此切换后端不再让 OAuth 服务消失。
	if ag != nil && ag.MultiSession() != nil && ag.MultiSession().Store() != nil {
		var setupErr error
		oauthServer, oauthManager, _, setupErr = setupOAuth(cfg, ag.MultiSession().Store().OAuth())
		if setupErr != nil {
			log.WithError(setupErr).Fatal("Failed to setup OAuth")
		}
	}

	// Refresh component registries once at startup (best-effort, async). This is
	// the ONLY automatic refresh: registry search/install read the local cache,
	// and a manual refresh (marketplace button / `xbot-cli registry update`)
	// forces a pull. No periodic timer.
	go func() {
		rcfg, err := registry.LoadConfig(xbotDir)
		if err != nil || len(rcfg.Registries) == 0 {
			return
		}
		if _, err := registry.Refresh(xbotDir); err != nil {
			log.WithError(err).Warn("startup registry refresh failed")
		} else {
			log.WithField("registries", len(rcfg.Registries)).Info("registry cache refreshed on startup")
		}
	}()

	// Multi-user removal: the canonical IdentityResolver (users/
	// user_identities/link_codes tables) was removed. Admin rights come from
	// config agent.admins (Agent.isAdminSender); identity data collapsed to
	// a single operator (user_id=1).

	// rpcTablePtr/registryPtr/agPtr were already published atomically right after initServerWithLifecycle.

	// Migrate config.json subscriptions[] into DB user subscriptions (one-time).
	// Since v62 (system subscription removed), the global fallback LLM is the
	// in-memory defaultLLM built from cfg.LLM — no DB row, no reconcile, no seed.
	if subSvc := ag.LLMFactory().GetSubscriptionSvc(); subSvc != nil {
		if err := migrateConfigSubscriptions(cfg, subSvc, cliSenderID); err != nil {
			log.WithError(err).Warn("Failed to migrate config subscriptions to DB")
		}
		// Seed the global thinking_mode user setting once, if unset. Source:
		// cfg.LLM.ThinkingMode (config.json / env). After seeding, ResolveLLM
		// reads it from the user_settings DB (canonical channel); changing it
		// via Ctrl+M or /settings only needs InvalidateSender.
		if ss := ag.SettingsService(); ss != nil {
			if vals, err := ss.GetSettings(channel.ThinkingModeChannel, cliSenderID); err == nil {
				if _, set := vals["thinking_mode"]; !set {
					seed := strings.TrimSpace(cfg.LLM.ThinkingMode)
					if err := ss.SetSetting(channel.ThinkingModeChannel, cliSenderID, "thinking_mode", seed); err != nil {
						log.WithError(err).Warn("Failed to seed global thinking_mode")
					} else {
						log.WithField("thinking_mode", seed).Info("Seeded global thinking_mode user setting")
					}
				}
			}
		}
	}

	// Clean up subscription-scoped keys that were migrated from user_settings
	// to user_llm_subscriptions. Stale rows in user_settings can overwrite
	// correct subscription values on startup (e.g. name→provider, max_output_tokens→8192).
	// NOTE: thinking_mode is intentionally NOT in this list — it is now a global
	// user_setting (ScopeUser), so a user_settings row for it is legitimate.
	if ss := ag.SettingsService(); ss != nil {
		cleaned := 0
		for _, key := range []string{
			"llm_provider", "llm_api_key", "llm_model", "llm_base_url",
			"max_output_tokens",
		} {
			if err := ss.DeleteSetting("cli", cliSenderID, key); err == nil {
				cleaned++
			}
		}
		if cleaned > 0 {
			log.WithField("count", cleaned).Info("Cleaned subscription-scoped keys from user_settings")
		}
	}

	// Sync Agent runtime settings from DB (admin user).
	// DB is the source of truth — config.json may be stale after user changes.
	// Exception: sandbox_mode is a server-level config initialized from config.json
	// by InitSandbox above. DB should NOT override it on startup.
	if ss := ag.SettingsService(); ss != nil {
		if vals, err := ss.GetSettings("cli", cliSenderID); err == nil {
			// Preserve config.json sandbox_mode — it was already used by InitSandbox.
			// Remove from vals so applyRuntimeSettings doesn't override it.
			sandboxFromConfig := cfg.Sandbox.Mode
			delete(vals, "sandbox_mode")
			applyRuntimeSettings(cfg, ag, cliSenderID, vals)
			// Ensure sandbox_mode stays as config.json set it.
			if sandboxFromConfig != "" {
				cfg.Sandbox.Mode = sandboxFromConfig
			}
			log.Info("Agent runtime settings synced from DB")
		}
	}

	// 初始化 Feishu MCP（无论 OAuth 是否启用，飞书消息相关工具需要它）
	feishuMCP := feishu_mcp.NewFeishuMCP(oauthManager, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	feishuMCP.SetLarkClient(lark.NewClient(cfg.Feishu.AppID, cfg.Feishu.AppSecret,
		lark.WithOpenBaseUrl("https://open.feishu.cn")))

	// 消息工具（不需要 OAuth，直接用 Lark client 发消息/文件）
	ag.RegisterToolForChannel("feishu", &feishu_mcp.SendFileTool{MCP: feishuMCP})

	// 注册 OAuth 和 Feishu MCP 文档工具（如果 OAuth 启用）
	if cfg.OAuth.Enable && oauthManager != nil {
		// 注册 OAuth 工具
		oauthTool := &tools.OAuthTool{
			Manager: oauthManager,
			BaseURL: cfg.OAuth.BaseURL,
		}
		ag.RegisterCoreTool(oauthTool)
		ag.RegisterToolForChannel("feishu", &feishu_mcp.ListAllBitablesTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.BitableFieldsTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.BitableRecordTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.BitableListTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.BatchCreateAppTableRecordTool{MCP: feishuMCP})

		// Wiki tools
		ag.RegisterToolForChannel("feishu", &feishu_mcp.WikiListSpacesTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.WikiListNodesTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.WikiGetNodeTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.WikiMoveNodeTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.WikiCreateNodeTool{MCP: feishuMCP})

		// Document tools
		ag.RegisterToolForChannel("feishu", &feishu_mcp.DocxGetContentTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.DocxListBlocksTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.DocxCreateTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.DocxInsertBlockTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.DocxGetBlockTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.DocxDeleteBlocksTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.DocxFindBlockTool{MCP: feishuMCP})

		// Search tools
		ag.RegisterToolForChannel("feishu", &feishu_mcp.SearchWikiTool{MCP: feishuMCP})

		// Drive tools
		ag.RegisterToolForChannel("feishu", &feishu_mcp.UploadFileTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.ListFilesTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.AddPermissionTool{MCP: feishuMCP})

		// Message resource tools
		ag.RegisterToolForChannel("feishu", &feishu_mcp.DownloadFileTool{MCP: feishuMCP})
		ag.RegisterToolForChannel("feishu", &feishu_mcp.SendFileTool{MCP: feishuMCP})

		log.Info("OAuth and Feishu MCP document tools registered")
	}

	// 注册 DownloadFile 工具（支持 Web/OSS 和飞书两种来源）
	ag.RegisterCoreTool(tools.NewDownloadFileTool(cfg.Feishu.AppID, cfg.Feishu.AppSecret))
	ag.RegisterTool(tools.NewDownloadFileTool(cfg.Feishu.AppID, cfg.Feishu.AppSecret))
	// 注册 view_image 工具（多模态视觉：模型主动把自己环境里的图片注入上下文。
	// 工具结果经 engine 注入 follow-up user 消息（markdown 引用）——OpenAI tool
	// role 只能是纯文本，user role 是唯一的多模态载体。图片存 ~/.xbot/view_images/，
	// 引用 /api/files/viewimg/<id>（浏览器可渲染 + llm resolver 可解析，双端同源）。
	ag.RegisterCoreTool(tools.NewViewImageTool())
	ag.RegisterTool(tools.NewViewImageTool())
	// WebSearch 无条件注册（激活与否由 config.DisabledTools 决定）。
	ag.RegisterCoreTool(tools.NewWebSearchToolWithConfig(searchConfigFromApp(cfg)))

	// 初始化事件触发系统（Event Trigger System）
	// 后端无关：TriggerStore 来自 Storage（SQLite 的 event_triggers / PG 同一张表），
	// 不再依赖主库 *sqlite.DB —— 否则 PG 后端下 webhook 路由会因 nil 句柄而失效。
	triggerSvc := ag.MultiSession().Store().Trigger()
	eventRouter := event.NewRouter(triggerSvc)
	ag.SetEventRouter(eventRouter)

	webhookBaseURL := cfg.EventWebhook.BaseURL
	if webhookBaseURL == "" {
		webhookBaseURL = fmt.Sprintf("http://%s:%d", cfg.EventWebhook.Host, cfg.EventWebhook.Port)
	}
	ag.RegisterCoreTool(tools.NewEventTriggerTool(eventRouter, webhookBaseURL))

	var webhookServer *event.WebhookServer
	if cfg.EventWebhook.Enable {
		webhookServer = event.NewWebhookServer(eventRouter, event.WebhookConfig{
			Host:        cfg.EventWebhook.Host,
			Port:        cfg.EventWebhook.Port,
			BaseURL:     webhookBaseURL,
			MaxBodySize: cfg.EventWebhook.MaxBodySize,
			RateLimit:   cfg.EventWebhook.RateLimit,
		})
	}

	// 所有工具注册完成，索引全局工具（用于 search_tools 语义搜索）
	ag.IndexGlobalTools()
	ag.LLMFactory().SetModelContexts(cfg.Agent.ModelContexts)
	ag.LLMFactory().SetRetryConfig(llm_pkg.RetryConfig{
		Attempts: uint(cfg.Agent.LLMRetryAttempts),
		Delay:    time.Duration(cfg.Agent.LLMRetryDelay),
		MaxDelay: time.Duration(cfg.Agent.LLMRetryMaxDelay),
		Timeout:  time.Duration(cfg.Agent.LLMRetryTimeout),
	})

	// Runner persistence is backend-agnostic: Storage.Runners() is the single
	// authority on both SQLite and PG. No separate token DB is opened.
	if ms := ag.MultiSession(); ms != nil && ms.Store() != nil {
		wireRunnerBindingStore(ms.Store().Tenant())
		tools.SetRunnerStore(ms.Store().Runners())
	}

	// Backend-agnostic storage layer (SQLite adapter or PG). The web channel and
	// its callbacks read user settings, tenants, sessions and web-user auth
	// through it, so the same wiring serves both backends and no raw SQL handle
	// is threaded into the channels.
	var store storage.Storage
	if ms := ag.MultiSession(); ms != nil {
		store = ms.Store()
	}

	feishuCh, webCh, pushSvc, err := registerChannels(disp, cfg, msgBus, ag, store, workDir)
	if err != nil {
		log.WithError(err).Fatal("Failed to register channels")
	}
	if pushSvc != nil {
		defer pushSvc.Close()
	}

	// channelReconfigureFn was moved before InitServer call and passed as parameter.

	// Wire RPC handler for CLI RemoteBackend clients (after disp/msgBus are available).
	if webCh != nil {
		webCh.SetRPCHandler(func(method string, params json.RawMessage, identity web.RPCIdentity) (json.RawMessage, error) {
			senderID := identity.SenderID
			// Multi-user removal: web login requires a password — every
			// authenticated sender is a trusted operator (always admin).
			// bizID stays the sender-level identity (per-session ops);
			// userID collapses to the single operator (1).
			bizID := senderID
			if senderID == "admin" {
				bizID = cliSenderID
			}
			ctx := WithRPCCtxResolved(context.Background(), senderID, bizID, 1, "admin")
			return rpcTable.Dispatch(ctx, method, params)
		})
	}

	// Register virtual CLI channel for remote mode (CLI→WS→server).
	// This makes the dispatcher aware of channel=cli so all outbound messages
	// (including raw bus.Outbound calls) route correctly to WS clients.
	if webCh != nil {
		rcli := web.NewRemoteCLIChannel(webCh.Hub())
		// Inject the plugin widget registry (WidgetSubscriber). Per-session
		// rendering resolves CWD from the multi-session manager.
		if pm := ag.PluginManager(); pm != nil {
			rcli.SetWidgetRegistry(pm.WidgetRegistry())
			ms := ag.MultiSession()
			rcli.SetWidgetGetCWD(func(chatID string) string {
				cwd := ""
				if ms != nil && chatID != "" {
					if sess, err := ms.GetOrCreateSession("cli", chatID); err == nil {
						cwd = sess.GetCurrentDir()
					}
				}
				return cwd
			})
		}
		disp.Register(rcli)
	}

	// sessionStateHandler and ChatRenameFn are now handled internally by Agent.
	// No external injection needed — Agent uses its own channelFinder + multiSession.DB().

	// 设置飞书渠道的 CardBuilder（用于卡片回调处理）
	if feishuCh != nil {
		feishuCh.SetCardBuilder(ag.GetCardBuilder())
		if state := ag.ApprovalState(); state != nil {
			feishuCh.SetApprovalState(state)
		}

		// 传递 admin chatID 和 web DB（用于 admin 命令如 !webadd）
		adminChatID := cfg.Admin.ChatID
		if adminChatID != "" {
			feishuCh.SetAdminChatID(adminChatID)
		}
		if store != nil {
			feishuCh.SetWebDB(store.Config())
		}

		// 注入设置卡片回调（让飞书渠道能访问 Agent 的 LLM/Registry/Settings 功能）
		feishuCh.SetSettingsCallbacks(buildFeishuSettingsCallbacks(cfg, ag))

		// Multi-user removal: the cross-channel account linking (/link code,
		// IdentityResolver) was removed — there is a single operator identity.

		// 注入飞书渠道特化 prompt 提供者
		ag.SetChannelPromptProviders(&feishuPromptAdapter{ch: feishuCh})
	}

	// 设置 OAuth 服务器的回调函数，使其能在授权完成后发送消息
	if oauthServer != nil {
		// 启动 OAuth flow 定期清理 goroutine（共用主生命周期 ctx）
		oauthManager.Start(ctx)

		oauthServer.SetSendFunc(func(chName, chatID, content string) error {
			_, err := disp.SendDirect(channel.OutboundMsg{
				Channel: chName,
				ChatID:  chatID,
				Content: content,
			})
			return err
		})
		// 现在启动 OAuth HTTP 服务器
		if err := oauthServer.Start(); err != nil {
			log.WithError(err).Fatal("Failed to start OAuth server")
		}
		log.WithFields(log.Fields{
			"port":    cfg.OAuth.Port,
			"baseURL": cfg.OAuth.BaseURL,
		}).Info("OAuth server started")
	}

	channels := disp.EnabledChannels()
	if len(channels) == 0 {
		log.Warn("No channels enabled. Set FEISHU_ENABLED=true and configure FEISHU_APP_ID/FEISHU_APP_SECRET.")
		log.Info("Starting in agent-only mode (no IM channels)")
	} else {
		log.WithField("channels", channels).Info("Channels enabled")
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	// Dispatcher.Run() is already started by InitServer.

	// 启动前对一次 interactive 子代理注册表（P3 僵尸行根治的收尾）。
	//
	// 把上一个进程留下的「僵尸 idle 行」（注册行还在、会话已被 destroy 删掉）标记
	// unloaded —— 否则 ListActive / ListChildAgents / 组织树会把死会话当活的列出来
	// （生产实测：81 行里 75 行 idle 全是空壳，其中 explore 61 条）。
	//
	// 位置：必须在渠道 Start() 之前 —— 第一屏组织树就该是干净的；此时 agent 与主库
	// 都已由 InitServer 装配完毕（下面的 resumePendingTurns 只是把待续 turn 投递出去，
	// 不保证在本函数内跑完）。
	//
	// 关于「与 interactive 会话恢复的先后」（reviewer 要求的硬约束）：本进程**不存在
	// 启动期恢复** —— restoreInteractiveTree 在每次 processMessage 开头按父会话懒执行
	// （agent/agent.go 的 processMessage），即恢复随时可能发生、没有「完成」这一刻，
	// 所以「restore 之后、开始服务之前」这个窗口物理上不存在。顺序也不影响正确性：
	// 一行能否被恢复救活，等价于「它的会话租户还在不在」（restore 走 GetOrCreateSession，
	// 无租户就会被新建出一个空会话 —— 正是要根治的复活死会话），而这恰好就是对账判据
	// 本身。判据与证明见 agent.ReconcileInteractiveAgentsOnStartup。
	//
	// 失败只 WARN：僵尸行清理绝不能阻断启动。
	if ag != nil {
		if err := ag.ReconcileInteractiveAgentsOnStartup(); err != nil {
			log.WithError(err).Warn("Startup reconcile of interactive sub-agent registry failed (zombie rows may linger; boot continues)")
		}
	}

	// 启动所有渠道
	for name, ch := range getChannels(disp) {
		go func(n string, c channel.Channel) {
			defer func() {
				if r := recover(); r != nil {
					log.WithFields(log.Fields{"channel": n, "panic": r}).Error("Channel goroutine panicked\n" + string(debug.Stack()))
				}
			}()
			log.WithField("channel", n).Info("Starting channel...")
			if err := c.Start(); err != nil {
				log.WithError(err).WithField("channel", n).Error("Channel failed")
			}
		}(name, ch)
	}

	// 启动 Webhook 事件服务器
	if webhookServer != nil {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					log.WithField("panic", r).Error("Webhook server panicked\n" + string(debug.Stack()))
				}
			}()
			if err := webhookServer.Start(); err != nil {
				log.WithError(err).Error("Webhook server failed")
			}
		}()
		log.WithFields(log.Fields{
			"host":     cfg.EventWebhook.Host,
			"port":     cfg.EventWebhook.Port,
			"base_url": webhookBaseURL,
		}).Info("Webhook event server started")
	}

	// Agent loop already started by InitServer.

	log.Info("xbot started successfully")
	fmt.Println("🤖 xbot is running. Press Ctrl+C to stop.")

	// 启动后发送上线通知
	if cfg.StartupNotify.Channel != "" && cfg.StartupNotify.ChatID != "" {
		go sendStartupNotify(disp, cfg)
	}

	// 恢复被 graceful shutdown 中断的 agent loop（主会话 + 交互式子代理）
	resumePendingTurns(ctx, ag, store, sigCh)

	// 等待退出信号
	sig := <-sigCh
	log.WithField("signal", sig.String()).Warn("Received shutdown signal")
	fmt.Println("\nShutting down...")

	// 1. 标记优雅停机并收集正在运行的 agent loop（含主会话与交互式子代理），
	// 记录到 pending_resumes 以便重启后自动恢复。
	// 必须在 cancel() 之前执行：cancel() 会终止所有 agent loop 并取消子代理。
	ag.BeginShutdown()
	collectPendingResumes(ag, store)

	// 2. 先停止外部 HTTP 入站接入（webhook / OAuth），防止停机期间继续推入新消息。
	if webhookServer != nil {
		webhookServer.Stop()
	}
	if oauthServer != nil {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := oauthServer.Shutdown(shutdownCtx); err != nil {
			log.WithError(err).Warn("OAuth server shutdown error")
		}
		shutdownCancel()
	}

	// 3. 取消主生命周期 context，让 ag.Run(ctx) 退出并停止新的写库操作。
	cancel()
	if agentRunDone != nil {
		select {
		case <-agentRunDone:
		case <-time.After(5 * time.Second):
			log.Warn("Timed out waiting for agent loop to exit during shutdown; continuing")
		}
	}

	// 4. 在 ag.Close() 关闭 DB（以及可能卡住的插件 deactivate）之前做主库 WAL checkpoint：
	// 此时入站已停、pending_resumes 已落库、ag.Run() 已取消并排空，数据已安全落入主库文件。
	if ag != nil && ag.MultiSession() != nil {
		if db := ag.MultiSession().DB(); db != nil {
			if err := db.CheckpointForShutdown(); err != nil {
				log.WithError(err).Warn("Shutdown WAL checkpoint incomplete — data already acknowledged may be lost if this process is SIGKILLed; continuing shutdown")
			}
		}
	}

	// 5. 关闭 Agent（取消后台子代理、停插件、停 cron、等 lifecycleWG、关闭 multiSession 及所有 DB）。
	if ag != nil {
		if err := ag.Close(); err != nil {
			log.WithError(err).Warn("Agent close error")
		}
	}

	// 6. 关闭沙箱（释放 runner 连接等资源）。
	if sandbox := tools.GetSandbox(); sandbox != nil {
		if err := sandbox.Close(); err != nil {
			log.WithError(err).Warn("Sandbox close error")
		}
	}

	// 停止 OAuth Manager 的定期清理 goroutine
	if oauthManager != nil {
		oauthManager.Close()
	}

	// OAuth token 存储由存储后端（SQLite 主库 / PG）持有，随 storage 一起关闭 ——
	// 这里不再单独关闭 sharedDB（那个独立 SQLite 文件已删除）。

	disp.Stop()
	log.Info("xbot stopped")
	return nil
}

// collectPendingResumes records all active agent loops (main sessions +
// running interactive subagents) to pending_resumes before shutdown.
// Called BEFORE cancel() — after cancel, chatCancelCh / running subagents drain.
func collectPendingResumes(ag *agent.Agent, store storage.Storage) {
	if ag == nil || store == nil {
		return
	}
	recorded := make(map[string]struct{})
	recordOne := func(channel, chatID, senderID string) {
		key := sessionaddr.Key(channel, chatID)
		if _, dup := recorded[key]; dup {
			return
		}
		// Since v71 (one session, one DB) message content lives in the
		// per-session DB — read it via the TenantSession, not the main DB.
		tenant, err := ag.MultiSession().GetOrCreateSession(channel, chatID)
		if err != nil {
			log.WithError(err).WithField("session", key).Warn("Failed to open session for pending resume")
			return
		}
		content, err := tenant.GetLastUserMessageContent()
		if err != nil {
			log.WithError(err).WithField("session", key).Warn("Failed to get last user message for pending resume")
			return
		}
		if content == "" {
			log.WithField("session", key).Warn("No user message found for pending resume, skipping")
			return
		}
		if senderID == "" {
			sid, serr := store.Tenant().GetSessionSenderID(channel, chatID)
			if serr != nil {
				log.WithError(serr).WithField("session", key).Warn("Failed to get sender for pending resume")
				return
			}
			senderID = sid
		}
		if err := store.Tenant().AddPendingResume(channel, chatID, senderID); err != nil {
			log.WithError(err).WithField("session", key).Warn("Failed to record pending resume")
			return
		}
		recorded[key] = struct{}{}
		log.WithField("session", key).Info("Recorded pending resume for graceful shutdown recovery")
	}

	for _, key := range ag.ActiveSessionKeys() {
		// key format: "channel:chatID"
		idx := strings.Index(key, ":")
		if idx < 0 {
			continue
		}
		recordOne(key[:idx], key[idx+1:], "")
	}
	for _, sub := range ag.RunningInteractiveSessions() {
		if sub.Key == "" {
			continue
		}
		recordOne("agent", sub.Key, sub.SenderID)
	}
}

// resumePendingTurns re-triggers agent turns for sessions (main sessions and
// interactive subagents) that were interrupted by graceful shutdown. Called
// after all channels start. A short delay lets web clients reconnect first.
func resumePendingTurns(ctx context.Context, ag *agent.Agent, store storage.Storage, sigCh chan os.Signal) {
	if ag == nil || store == nil {
		return
	}
	pending, err := store.Tenant().ListPendingResumes()
	if err != nil {
		log.WithError(err).Warn("Failed to list pending resumes")
		return
	}
	if len(pending) == 0 {
		return
	}
	// Delay to let web/feishu clients reconnect so resumed replies reach them.
	// Use select instead of time.Sleep so a SIGTERM during the wait still
	// triggers graceful shutdown instead of Go's default (immediate exit).
	// If we consume the signal here, re-inject it so the outer handler
	// (sig := <-sigCh) still receives it — otherwise the process hangs.
	log.Info("Pending resumes found, waiting 3s for clients to reconnect...")
	select {
	case <-time.After(3 * time.Second):
	case sig := <-sigCh:
		log.WithField("signal", sig.String()).Info("Shutdown signal received during resume wait, skipping resume")
		go func() { sigCh <- sig }()
		return
	}
	for _, pr := range pending {
		sessionKey := sessionaddr.Key(pr.Channel, pr.ChatID)
		// Skip turns that already completed naturally between shutdown
		// collection and cancel() — the turn finished and reply was persisted.
		// Since v71 the reply lives in the per-session DB (TenantSession).
		tenant, err := ag.MultiSession().GetOrCreateSession(pr.Channel, pr.ChatID)
		if err != nil {
			log.WithError(err).WithField("session", sessionKey).Error("Failed to open session for resume check, keeping record for next restart")
			continue
		}
		hasReply, err := tenant.HasAssistantReplyAfterLastUser()
		if err != nil {
			log.WithError(err).WithField("session", sessionKey).Error("Failed to check assistant reply, keeping record for next restart")
			continue
		}
		if hasReply {
			log.WithField("session", sessionKey).Info("Turn already completed, skipping resume")
			if err := store.Tenant().ClearPendingResume(pr.Channel, pr.ChatID); err != nil {
				log.WithError(err).WithField("session", sessionKey).Warn("Failed to clear completed pending resume record")
			}
			continue
		}
		if pr.Channel == "agent" {
			// Interactive subagents are driven via SendToInteractiveSession
			// (NOT bus.Inbound, which has no "agent" channel consumer).
			log.WithFields(log.Fields{
				"agent_key": pr.ChatID,
				"sender_id": pr.SenderID,
			}).Info("Resuming interrupted interactive sub-agent")
			if err := ag.ResumeInteractiveSession(ctx, pr.ChatID, pr.SenderID); err != nil {
				log.WithError(err).WithField("agent_key", pr.ChatID).Warn("Failed to resume interrupted interactive sub-agent")
			}
			if err := store.Tenant().ClearPendingResume(pr.Channel, pr.ChatID); err != nil {
				log.WithError(err).Error("Failed to clear pending sub-agent resume record")
			}
			continue
		}
		log.WithFields(log.Fields{
			"channel": pr.Channel,
			"chat_id": pr.ChatID,
		}).Info("Resuming interrupted agent turn")
		ag.InjectInboundResume(pr.Channel, pr.ChatID, pr.SenderID)
		if err := store.Tenant().ClearPendingResume(pr.Channel, pr.ChatID); err != nil {
			log.WithError(err).Error("Failed to clear pending resume record after injection — residual record will self-heal on next restart if the turn completes")
		}
	}
}

// createLLM 根据配置创建 LLM 客户端（带重试、指数退避和随机抖动）
func createLLM(cfg config.LLMConfig, retryCfg llm_pkg.RetryConfig) (llm_pkg.LLM, error) {
	var inner llm_pkg.LLM
	switch cfg.Provider {
	case "openai":
		inner = llm_pkg.NewOpenAILLM(llm_pkg.OpenAIConfig{
			BaseURL:      cfg.BaseURL,
			APIKey:       cfg.APIKey,
			DefaultModel: cfg.Model,
		})
	case "anthropic":
		inner = llm_pkg.NewAnthropicLLM(llm_pkg.AnthropicConfig{
			BaseURL:      cfg.BaseURL,
			APIKey:       cfg.APIKey,
			DefaultModel: cfg.Model,
		})
	default:
		// All other providers (custom, openrouter, ollama, azure, google, deepseek, etc.)
		// use OpenAI-compatible API — same as LLMFactory.createClient.
		inner = llm_pkg.NewOpenAILLM(llm_pkg.OpenAIConfig{
			BaseURL:      cfg.BaseURL,
			APIKey:       cfg.APIKey,
			DefaultModel: cfg.Model,
			OnModelsLoadError: func(err error) {
				log.WithError(err).Warn("Failed to load models list")
			},
		})
	}

	return llm_pkg.NewRetryLLM(inner, retryCfg), nil
}

// setupLogger 配置日志
func setupLogger(cfg config.LogConfig, workDir string) error {
	return log.Setup(log.SetupConfig{
		Level:   cfg.Level,
		Format:  cfg.Format,
		WorkDir: workDir,
		MaxAge:  7, // 保留 7 天日志
	})
}

// getChannels 获取分发器中的所有渠道（辅助函数）
func getChannels(disp *channel.Dispatcher) map[string]channel.Channel {
	result := make(map[string]channel.Channel)
	for _, name := range disp.EnabledChannels() {
		if ch, ok := disp.GetChannel(name); ok {
			result[name] = ch
		}
	}
	return result
}

// sendStartupNotify 发送启动上线通知
func sendStartupNotify(disp *channel.Dispatcher, cfg *config.Config) {
	// 等待渠道 WebSocket 连接建立（轮询，最多 10 秒）
	const maxWait = 10 * time.Second
	const pollInterval = 500 * time.Millisecond
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		channels := disp.EnabledChannels()
		if len(channels) > 0 {
			// Give channels a moment to fully initialize
			time.Sleep(1 * time.Second)
			break
		}
		time.Sleep(pollInterval)
	}

	content := fmt.Sprintf("🟢 **xbot 已上线**\n- 版本：%s\n- 时间：%s\n- 模型：%s\n- 沙箱：%s\n- 记忆：%s",
		version.Info(),
		time.Now().Format("2006-01-02 15:04:05 MST"),
		cfg.LLM.Model,
		cfg.Sandbox.Mode,
		cfg.Agent.MemoryProvider,
	)

	for i := 0; i < 3; i++ {
		_, err := disp.SendDirect(channel.OutboundMsg{
			Channel: cfg.StartupNotify.Channel,
			ChatID:  cfg.StartupNotify.ChatID,
			Content: content,
		})
		if err == nil {
			log.WithFields(log.Fields{
				"channel": cfg.StartupNotify.Channel,
				"chat_id": cfg.StartupNotify.ChatID,
			}).Info("Startup notification sent")
			return
		}
		log.WithError(err).Warn("Failed to send startup notification, retrying...")
		time.Sleep(2 * time.Second)
	}
	log.Error("Failed to send startup notification after 3 attempts")
}

// feishuPromptAdapter 将 FeishuChannel 桥接为 agent.ChannelPromptProvider 接口。
// 避免在 agent 包中直接依赖 channel 包。
type feishuPromptAdapter struct {
	ch *feishu.FeishuChannel
}

func (a *feishuPromptAdapter) ChannelPromptName() string {
	return a.ch.Name()
}

func (a *feishuPromptAdapter) ChannelSystemParts(ctx context.Context, chatID, senderID string) map[string]string {
	return a.ch.ChannelSystemParts(ctx, chatID, senderID)
}

// buildRunnerConnectCmd constructs the xbot-runner command to run on the
// managed machine. The endpoint is the single-operator /ws path; the runner
// reports its own name so the server can match it to its registry entry.
func buildRunnerConnectCmd(cfg *config.Config, name, token, mode, dockerImage, workspace string, llm tools.RunnerLLMSettings) string {
	pubURL := cfg.PublicWSAddr()
	cmd := fmt.Sprintf("xbot-runner --server %s/ws --token %s --name %s", pubURL, token, name)
	if mode == tools.RunnerModeDocker && dockerImage != "" {
		cmd += " --mode docker --docker-image " + dockerImage
	}
	if workspace != "" {
		cmd += " --workspace " + workspace
	}
	if llm.HasLLM() {
		cmd += fmt.Sprintf(" --llm-provider %s --llm-model %s", llm.Provider, llm.Model)
		if llm.BaseURL != "" {
			cmd += " --llm-base-url " + llm.BaseURL
		}
	}
	return cmd
}

// saveServerConfig persists only the config sections the server actually modifies.
// It reads the current disk config first, overwrites ONLY the fields the server owns,
// then writes back — all other sections are preserved untouched.
//
// ⚠️ IMPORTANT: Do NOT add more sections here without careful review.
// Every field copied here must be one that the server actually modifies at runtime.
// Copying extra fields (Sandbox, CLI, Admin, Web, etc.) will overwrite user-set
// values with in-memory defaults, which is exactly the class of bug this function prevents.
func saveServerConfig(cfg *config.Config) error {
	path := config.ConfigFilePath()
	merged := config.LoadFromFile(path)
	if merged == nil {
		// Config file doesn't exist or has parse errors.
		// Refuse to overwrite — writing an empty config would destroy
		// all user settings (feishu, qq, web, etc.).
		// Only create a new file if it truly doesn't exist.
		if _, statErr := os.Stat(path); os.IsNotExist(statErr) {
			merged = &config.Config{}
		} else {
			log.WithField("path", path).Error("saveServerConfig: config file exists but cannot parse, refusing to overwrite")
			return fmt.Errorf("config file parse error, not overwriting")
		}
	}
	// Agent settings: write back ONLY fields the server actually modifies at runtime.
	// Do NOT copy the entire Agent struct — MaxContextTokens and MaxOutputTokens
	// are user-configured (per-model) and must not be overwritten by server defaults.
	// MaxConcurrency is NOT here: its single source is the canonical
	// user_settings row (channel.MaxConcurrencyChannel).
	merged.Agent.CompressionThreshold = cfg.Agent.CompressionThreshold
	merged.Agent.ContextMode = cfg.Agent.ContextMode
	// Auto-compress: only write back if explicitly set at runtime
	if cfg.Agent.EnableAutoCompress != nil {
		merged.Agent.EnableAutoCompress = cfg.Agent.EnableAutoCompress
	}

	// Plugin enable/disable is server-owned runtime state (plugin_set_enabled RPC).
	// Persist the disabled list so it survives restart; the set of disabled IDs is
	// authoritative from PluginManager, not from any user-edited config field.
	merged.Plugins.DisabledPlugins = cfg.Plugins.DisabledPlugins

	// LLM credentials (Provider, BaseURL, APIKey, Model, MaxOutputTokens, ThinkingMode)
	// are NOT written back to config.json. The DB system subscription (reconciled
	// from config/env at boot) is the single source of truth, and cfg.LLM.* may
	// hold decrypted values refreshed from DB — writing them back would leak
	// plaintext keys. config.json keeps whatever credentials it already had
	// (preserved by SaveToFile's deep merge) solely as a boot seed for the system
	// subscription.

	return config.SaveToFile(path, merged)
}

// adminSenderID is the WS auth identity for admin users.
// Used ONLY for role-based access control (isAdmin checks).
// It is NOT a business senderID — never use it as a DB key for
// settings, subscriptions, token usage, or other per-user state.
const adminSenderID = "admin"

// cliSenderID is the fixed business sender ID for CLI channel.
// All CLI messages, settings, subscriptions, and per-user state use this ID.
// Server-side startup code uses this constant when seeding DB data.
const cliSenderID = "cli_user"

// isAdmin checks if the given context has admin privileges.
// v63 single-operator mode: the multi-user system was removed — there is
// exactly one operator, so every authenticated user IS the operator IS
// admin. The rpcRole check is retained for a potential future multi-user
// restoration (where roles would be set explicitly via IdentityResolver).
func isAdmin(ctx context.Context) bool {
	if role := rpcRole(ctx); role != "" {
		return role == "admin"
	}
	return rpcAuthID(ctx) != ""
}

// sessionKeyOwner extracts the chatID (owner) from a session/full key.
// Full key format: "channel:chatID/roleName[:instance]" — strip the subagent
// suffix at the LAST slash, then take the chatID after the FIRST colon.
//
// ⚠️ Bare "channel:chatID" (NO slash) is exactly what the web frontend sends
// (ShellPromoteBar / ToolSessionContext use `${session.channel}:${session.chatID}`).
// The old `slash <= 0 → ""` returned an empty owner for every web call, which
// made the RPC auth check (`owner != "" && owner != bizID`) a no-op — any
// logged-in user who knew another session's chatID could promote/kill that
// session's running shell (CR: 鉴权对前端实际传的 key 是空操作（越权）).
func sessionKeyOwner(key string) string {
	base := key
	if slash := strings.LastIndex(base, "/"); slash > 0 {
		base = base[:slash]
	}
	parts := strings.SplitN(base, ":", 2)
	if len(parts) < 2 || parts[1] == "" {
		return ""
	}
	return parts[1]
}

// migrateConfigSubscriptions seeds config.json subscriptions into the DB for a given user.
// Idempotent — skips if the user already has DB subscriptions.
func migrateConfigSubscriptions(cfg *config.Config, subSvc storage.SubscriptionBackend, senderID string) error {
	if len(cfg.Subscriptions) == 0 {
		return nil
	}
	// Skip if the user already has DB subscriptions.
	existing, err := subSvc.List(senderID)
	if err != nil {
		return fmt.Errorf("list subscriptions: %w", err)
	}
	if len(existing) > 0 {
		return nil
	}
	for i, s := range cfg.Subscriptions {
		sub := &common.LLMSubscription{
			SenderID:        senderID,
			Name:            s.Name,
			Provider:        s.Provider,
			BaseURL:         s.BaseURL,
			APIKey:          s.APIKey,
			Model:           s.Model,
			MaxOutputTokens: s.MaxOutputTokens,
			ThinkingMode:    s.ThinkingMode,
			IsDefault:       s.Active || (i == 0 && !hasActiveSub(cfg)),
		}
		if s.ID != "" {
			sub.ID = s.ID
		}
		if err := subSvc.Add(sub); err != nil {
			return fmt.Errorf("add subscription %s: %w", s.Name, err)
		}
		log.WithFields(log.Fields{"name": s.Name, "sender_id": senderID}).Info("Migrated config subscription to DB")
	}
	return nil
}

func hasActiveSub(cfg *config.Config) bool {
	for _, s := range cfg.Subscriptions {
		if s.Active {
			return true
		}
	}
	return false
}
