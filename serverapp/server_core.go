package serverapp

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"

	"xbot/agent"
	"xbot/bus"
	"xbot/channel"
	"xbot/config"
	llm_pkg "xbot/llm"
	log "xbot/logger"
	"xbot/protocol"
	"xbot/storage"
	"xbot/tools"
)

// InitServer creates the core server components and starts the agent loop.
// It returns the RPCTable, Dispatcher, and MessageBus.
// The Agent is created and managed internally — callers never access it directly.
//
// Both CLI local mode and server remote mode call this.
// When eventCh is non-nil (local CLI mode), a ChannelCliChannel is created and
// registered with the Dispatcher so that server→CLI events flow through eventCh.
// When eventCh is nil (server mode), no channel is created; server.go registers
// its own RemoteCLIChannel later.
//
// The Dispatcher's Run() goroutine is started inside InitServer for all modes.
func InitServer(cfg *config.Config, llmClient llm_pkg.LLM, dbPath, workDir, xbotHome string, personaIsolation bool, reconfigureFn func(string), eventCh chan protocol.WSMessage) (
	ag *agent.Agent, rpcTable RPCTable, disp *channel.Dispatcher, msgBus *bus.MessageBus, err error) {
	return initServerWithContext(context.Background(), cfg, llmClient, dbPath, workDir, xbotHome, personaIsolation, reconfigureFn, eventCh)
}

func initServerWithContext(runCtx context.Context, cfg *config.Config, llmClient llm_pkg.LLM, dbPath, workDir, xbotHome string, personaIsolation bool, reconfigureFn func(string), eventCh chan protocol.WSMessage) (
	ag *agent.Agent, rpcTable RPCTable, disp *channel.Dispatcher, msgBus *bus.MessageBus, err error) {
	ag, rpcTable, disp, msgBus, _, err = initServerWithLifecycle(runCtx, cfg, llmClient, dbPath, workDir, xbotHome, personaIsolation, reconfigureFn, eventCh)
	return ag, rpcTable, disp, msgBus, err
}

func initServerWithLifecycle(runCtx context.Context, cfg *config.Config, llmClient llm_pkg.LLM, dbPath, workDir, xbotHome string, personaIsolation bool, reconfigureFn func(string), eventCh chan protocol.WSMessage) (
	ag *agent.Agent, rpcTable RPCTable, disp *channel.Dispatcher, msgBus *bus.MessageBus, runDone <-chan struct{}, err error) {
	if runCtx == nil {
		runCtx = context.Background()
	}

	// 1. Create MessageBus and Dispatcher.
	msgBus = bus.NewMessageBus()
	disp = channel.NewDispatcher(msgBus)

	// 2. Register ChannelCliChannel when eventCh is provided (local CLI mode).
	if eventCh != nil {
		disp.Register(channel.NewChannelCliChannel(eventCh))
	}

	// 1b. Migrate data to SQLite if needed (one-time migration from old formats).
	// Must run BEFORE agent.New (which opens the DB via session.NewMultiTenant).
	// Skip for in-memory DB (ephemeral mode) — nothing to migrate from.
	// PG 后端：跳过 SQLite 数据迁移（v1→v72 迁移链是 SQLite 专属）。
	// dbPath 保持 SQLite 文件路径（web 认证 / runner token 等辅助功能仍用 SQLite）；
	// agent 的 initSession 通过 StorageType=="pg" 走 PG 数据路径。
	pgBackend := cfg.Storage.Type == "pg"
	if !pgBackend && dbPath != ":memory:" {
		if err := storage.MigrateIfNeeded(context.Background(), workDir, dbPath); err != nil {
			return nil, nil, nil, nil, nil, fmt.Errorf("migrate data: %w", err)
		}
	}

	// 2. Create Agent.
	embBaseURL := cfg.Embedding.BaseURL
	if embBaseURL == "" {
		embBaseURL = cfg.LLM.BaseURL
	}
	embAPIKey := cfg.Embedding.APIKey
	if embAPIKey == "" {
		embAPIKey = cfg.LLM.APIKey
	}

	offloadDir := filepath.Join(xbotHome, "offload_store")
	maskDir := filepath.Join(xbotHome, "mask")

	// PG 后端：agent 的 DBPath 传 DSN（供 NewMultiTenantPG 识别），
	// 但 dbPath 变量保持 SQLite 路径（setupOAuth / tokenDB 用）。
	agentDBPath := dbPath
	if pgBackend {
		agentDBPath = cfg.Storage.DSN
	}

	ag, err = agent.New(agent.Config{
		Bus:                    msgBus,
		LLM:                    llmClient,
		Model:                  cfg.LLM.Model,
		DBPath:                 agentDBPath,
		StorageType:            cfg.Storage.Type,
		SkillsDir:              filepath.Join(xbotHome, "skills"),
		AgentsDir:              filepath.Join(xbotHome, "agents"),
		DisabledSkills:         cfg.DisabledSkills,
		DisabledTools:          cfg.DisabledTools,
		Vision:                 cfg.Vision.Enabled,
		WorkDir:                workDir,
		XbotHome:               xbotHome,
		PromptFile:             cfg.Agent.PromptFile,
		SandboxMode:            cfg.Sandbox.Mode,
		Sandbox:                tools.GetSandbox(),
		MemoryProvider:         cfg.Agent.MemoryProvider,
		EmbeddingProvider:      cfg.Embedding.Provider,
		EmbeddingBaseURL:       embBaseURL,
		EmbeddingAPIKey:        embAPIKey,
		EmbeddingModel:         cfg.Embedding.Model,
		EmbeddingMaxTokens:     cfg.Embedding.MaxTokens,
		MCPInactivityTimeout:   time.Duration(cfg.Agent.MCPInactivityTimeout),
		MCPCleanupInterval:     time.Duration(cfg.Agent.MCPCleanupInterval),
		SessionCacheTimeout:    time.Duration(cfg.Agent.SessionCacheTimeout),
		InteractiveSessionTTL:  time.Duration(cfg.Agent.InteractiveSessionTTL),
		EnableAutoCompress:     cfg.Agent.EffectiveEnableAutoCompress(),
		MaxContextTokens:       cfg.Agent.MaxContextTokens,
		CompressionThreshold:   cfg.Agent.CompressionThreshold,
		CompressionModel:       cfg.Agent.CompressionModel,
		ContextMode:            agent.ContextMode(cfg.Agent.ContextMode),
		MaxSubAgentDepth:       cfg.Agent.MaxSubAgentDepth,
		DeltaPush:              cfg.Agent.DeltaPush,
		IterationLoopDetection: cfg.Agent.Experimental.IterationLoopDetection,
		SandboxIdleTimeout:     time.Duration(cfg.Sandbox.IdleTimeout),
		PersonaIsolation:       personaIsolation,
		OffloadDir:             offloadDir,
		MaskDir:                maskDir,
		PluginEnabled:          cfg.Plugins.IsEnabled(),
		PluginDirs:             cfg.Plugins.Dirs,
		PluginDisabledPlugins:  cfg.Plugins.DisabledPlugins,
		Admins:                 cfg.Agent.Admins,
	})
	if err != nil {
		return nil, nil, nil, nil, nil, fmt.Errorf("create agent: %w", err)
	}

	// Concurrency (max_concurrency) has exactly ONE persisted source: the
	// canonical user_settings row (channel.MaxConcurrencyChannel), written by the
	// Web LLM console / CLI settings panel / config tool. config.json and
	// AGENT_MAX_CONCURRENCY no longer carry it (duplicate definitions removed
	// 2026-09-17 — the old split made the panel show 100+ while the runtime gate
	// silently ran at llm.DefaultLLMConcurrency), so seed the runtime semaphore
	// from the DB right after construction.
	ag.SetMaxConcurrency(ag.GetLLMConcurrency())

	// 2c. Migrate flat memory from SQLite tables to MD files (if needed).
	// This is a one-time migration; must run after agent opens the DB (via
	// session.NewMultiTenant) but before any session access.
	// Skip for in-memory DB (ephemeral mode) — no legacy data to migrate.
	// PG 后端无 SQLite 表 —— 跳过。
	if !pgBackend && dbPath != ":memory:" {
		if db := ag.MultiSession().DB(); db != nil {
			storage.MigrateMemoryToFilesWithDB(db)
		} else {
			storage.MigrateMemoryToFiles(dbPath)
		}
	}

	// 2c. Set runner token DB for per-user runner token persistence.
	// The Agent opens the DB internally via session.NewMultiTenant(cfg.DBPath);
	// we retrieve the *sql.DB from MultiSession to avoid a second sqlite.Open.
	if db := ag.MultiSession().DB(); db != nil {
		tools.SetRunnerTokenDB(db.Conn())
	}
	// Session→runner bindings persist in tenants.runner_id on every backend
	// (SQLite and PG) — this must not be gated on the SQLite handle.
	if ms := ag.MultiSession(); ms != nil && ms.Store() != nil {
		wireRunnerBindingStore(ms.Store().Tenant())
		tools.SetRunnerStore(ms.Store().Runners())
	}

	// 3. Create RPCTable.
	rpcTable = BuildRPCTable(cfg, ag, disp, msgBus, reconfigureFn)

	// 4. Register core tools.
	ag.RegisterCoreTool(tools.NewDownloadFileTool(cfg.Feishu.AppID, cfg.Feishu.AppSecret))
	ag.RegisterTool(tools.NewDownloadFileTool(cfg.Feishu.AppID, cfg.Feishu.AppSecret))
	// WebSearch 无条件注册：是否激活由**激活集**决定
	// （config.DisabledTools ← Settings → Tools 面板）。旧的
	// disable_web_search 布尔旋钮已删除（同一能力的重复定义），
	// 加载时会被折进 DisabledTools。
	ag.RegisterCoreTool(tools.NewWebSearchToolWithConfig(searchConfigFromApp(cfg)))
	// Agent-initiated compaction (config agent.allow_self_compact, default
	// off): registers compact_context so the LLM can trigger a context
	// compression itself (Codex CLI parity — the model observes context pressure
	// and requests the handover; the engine runs the same runCompression path as
	// the token-threshold trigger). Unregistered when off: the model never sees
	// the tool.
	if cfg.Agent.AllowSelfCompact {
		ag.RegisterCoreTool(&tools.CompactContextTool{})
		ag.RegisterTool(&tools.CompactContextTool{})
	}

	// 全局 tool 黑名单：覆盖在 agent.New 之后注册的 tool（DownloadFileTool /
	// WebSearchTool），initStores 里已对内置 tool 应用过一次。激活集是可逆的
	// 过滤（不是注销），Settings → Tools 面板据此启停。
	ag.SetDisabledTools(cfg.DisabledTools)

	ag.IndexGlobalTools()

	// 5. Configure LLM.
	ag.LLMFactory().SetModelContexts(cfg.Agent.ModelContexts)
	if cfg.Vision.Enabled {
		var roots []string
		if workDir != "" {
			roots = append(roots, workDir)
		}
		resolver := NewImageResolver(nil, xbotHome, roots...)
		SetImageResolver(resolver)
		ag.LLMFactory().SetImageResolver(resolver)
		ag.LLMFactory().SetGlobalVision(true, cfg.Vision.Detail, cfg.Vision.MaxImages)
	}
	ag.LLMFactory().SetRetryConfig(llm_pkg.RetryConfig{
		Attempts: uint(cfg.Agent.LLMRetryAttempts),
		Delay:    time.Duration(cfg.Agent.LLMRetryDelay),
		MaxDelay: time.Duration(cfg.Agent.LLMRetryMaxDelay),
		Timeout:  time.Duration(cfg.Agent.LLMRetryTimeout),
	})

	// 6. Wire agent callbacks.
	ag.WireCallbacks(
		func(msg channel.OutboundMsg) (string, error) { // directSend
			return disp.SendDirect(msg)
		},
		disp.GetChannel, // channelFinder
		disp,            // messageSender
		func(name string, runFn bus.RunFn) error { // registerAgentChannel
			ac := channel.NewAgentChannel(name, runFn)
			if err := ac.Start(); err != nil {
				return fmt.Errorf("start AgentChannel %s: %w", name, err)
			}
			disp.Register(ac)
			return nil
		},
		func(name string) { disp.Unregister(name) }, // unregisterAgentChannel
	)
	// Inject channel range so agent can broadcast to ALL channels
	// (including plugin channels) without hardcoding names.
	ag.SetChannelRange(disp.RangeChannels)

	// 7. Start agent loop bound to runCtx so graceful shutdown cancels ag.Run().
	ctx, cancel := context.WithCancel(runCtx)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		defer cancel()
		if err := ag.Run(ctx); err != nil && ctx.Err() == nil {
			log.WithError(err).Error("Agent loop exited with error")
		}
	}()

	// 8. Start dispatcher goroutine (reads from msgBus.Outbound and
	// dispatches to registered channels — including ChannelCliChannel in local mode).
	go disp.Run()

	return ag, rpcTable, disp, msgBus, doneCh, nil
}

// DispatchRPC dispatches an RPC request to the given RPCTable.
// Used by ChannelTransport in local mode.
func DispatchRPC(table RPCTable) func(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	return table.Dispatch
}
