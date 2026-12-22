// xbot CLI entry point
// Standalone terminal-based chat interface
//
// Usage:
//   xbot-cli               恢复上次会话（默认）
//   xbot-cli --resume      恢复会话并显示当前状态
//   xbot-cli --new              开始新会话
//   xbot-cli --new-session      开始新会话（同 --new）
//   xbot-cli --max-context N    指定最大上下文 token 数
//   xbot-cli --max-tokens N     指定最大输出 token 数
//   xbot-cli <prompt>      非交互模式执行单次 prompt
//   xbot-cli -p <prompt>   非交互模式执行单次 prompt
//   echo "hello" | xbot-cli  管道模式

package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"xbot/agent"
	"xbot/bus"
	"xbot/channel"
	"xbot/channel/cli"
	"xbot/clipanic"
	"xbot/config"
	"xbot/llm"
	log "xbot/logger"
	"xbot/plugin"
	"xbot/pprof"

	"xbot/protocol"
	"xbot/serverapp"
	"xbot/storage"
	"xbot/tools"
	"xbot/version"

	"github.com/google/uuid"
	"github.com/mattn/go-isatty"
)

// saveWg tracks in-flight config saves so SIGINT can wait for them.
var saveWg sync.WaitGroup

const cliSenderID = "cli_user"

// registerCLIPluginChannels wires up plugin channel providers in CLI local mode.
// Equivalent to registerChannels() in server.go, but for the CLI process.
func registerCLIPluginChannels(disp *channel.Dispatcher, msgBus *bus.MessageBus, cfg *config.Config) {
	reg := serverapp.GetChannelProviderRegistry()
	if reg == nil {
		return
	}
	for _, provider := range reg.List() {
		name := provider.Name()
		pluginCfg := serverapp.GetPluginChannelConfig(cfg, name)
		if !provider.IsEnabled(pluginCfg) {
			continue
		}
		ch, err := provider.CreateChannel(pluginCfg, msgBus)
		if err != nil {
			log.WithError(err).WithField("channel", name).Warn("Failed to create plugin channel")
			continue
		}
		disp.Register(ch)
		if transport, ok := ch.(*agent.ChannelPluginTransport); ok {
			if err := transport.Start(); err != nil {
				log.WithError(err).WithField("channel", name).Warn("Failed to start plugin transport")
				continue
			}
			go transport.Run(context.Background())
		}
		log.WithField("channel", name).Info("Plugin channel registered (CLI mode)")
	}
}

// saveCLIConfig merges CLI-owned global fields into the latest on-disk config.
// It intentionally preserves unrelated sections like on-disk subscriptions and
// existing remote CLI connection settings unless the caller provides overrides.
// refreshRemoteValuesCache fetches current settings from the backend
// and updates the local cache. Called from a background goroutine — never from
// the BubbleTea Update loop (which would freeze the TUI on slow transport).
// configLayoutValue reads a single layout setting from the local config.json.
// Used as fallback when RPC fails on first refreshRemoteValuesCache call.
// saveLayoutToConfig writes layout settings (sidebar_width, theme, etc.)
// directly to config.json. These keys are not in the Config struct and
// are preserved by SaveToFile's deep merge, but we must write them explicitly.
func saveLayoutToConfig(vals map[string]string) {
	path := config.ConfigFilePath()
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	for k, v := range vals {
		if v != "" {
			m[k] = v
		}
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return
	}
	// Atomic write with 0600 permissions so config.json (which may hold API keys
	// / secrets) is never downgraded to world-readable 0644 or truncated mid-write.
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".config-layout-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
	}
}

func configLayoutValue(key string) string {
	raw, err := os.ReadFile(config.ConfigFilePath())
	if err != nil {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
		if n, ok := v.(float64); ok {
			return strconv.Itoa(int(n))
		}
	}
	return ""
}

func (app *cliApp) refreshRemoteValuesCache(subscriptionID string) {
	if app.client == nil {
		return
	}
	vals := make(map[string]string)
	if sv, err := app.client.GetSettings("cli", "cli_user"); err == nil {
		for k, v := range sv {
			vals[k] = v
		}
	}
	// LLM values come from the SPECIFIED subscription (caller-provided ID), never from
	// GetDefaultSubscription(). The active subscription ID is the single source of truth.
	// Using GetDefaultSubscription() here would populate the cache with the WRONG
	// subscription's values, causing the settings panel to show stale data.
	var sub *protocol.Subscription
	if subscriptionID != "" {
		if subs, err := app.client.ListSubscriptions(cliSenderID); err == nil {
			for i := range subs {
				if subs[i].ID == subscriptionID {
					sub = &subs[i]
					break
				}
			}
		}
	}
	// Fallback: if no subscription ID provided (e.g., startup before any subscription is active),
	// use GetDefaultSubscription() as a last resort.
	if sub == nil {
		if s, err := app.client.GetDefaultSubscription(cliSenderID); err == nil && s != nil {
			sub = s
		}
	}
	if sub != nil {
		vals["llm_provider"] = sub.Provider
		vals["llm_base_url"] = sub.BaseURL
		vals["llm_model"] = sub.Model
		if sub.APIKey != "" {
			vals["llm_api_key"] = sub.APIKey
		}
		vals["max_output_tokens"] = fmt.Sprintf("%d", sub.MaxOutputTokens)
		log.Debugf("[Settings] refreshRemoteValuesCache: sub=%s max_output_tokens=%d", sub.ID, sub.MaxOutputTokens)
		if sub.ThinkingMode != "" {
			vals["thinking_mode"] = sub.ThinkingMode
		}
		// max_context_tokens from subscription's PerModelConfigs.
		// Must mirror the settings panel read path (cli_settings.go).
		// Without this, refreshRemoteValuesCache leaves max_context_tokens empty,
		// and the fallback below fills it with config.DefaultMaxContextTokens (200000),
		// which then overwrites cachedMaxContextTokens via reloadSettingsCaches →
		// resolveMaxContext → GetCurrentValues.
		if _, ok := vals["max_context_tokens"]; !ok {
			model := sub.Model
			if model != "" {
				if pmc, ok := sub.PerModelConfigs[model]; ok && pmc.MaxContext > 0 {
					vals["max_context_tokens"] = fmt.Sprintf("%d", pmc.MaxContext)
				} else if sub.MaxContext > 0 {
					vals["max_context_tokens"] = fmt.Sprintf("%d", sub.MaxContext)
				}
			}
		}
	}
	vals["context_mode"] = app.client.GetContextMode()
	// ScopeGlobal keys: always override DB values with config (single source of truth).
	// Old versions may have left stale values in user_settings DB; these must not
	// override the config.json value. See Issue #18.
	vals["sandbox_mode"] = func() string {
		if app.cfg.Sandbox.Mode != "" {
			return app.cfg.Sandbox.Mode
		}
		return "none"
	}()
	vals["memory_provider"] = func() string {
		if app.cfg.Agent.MemoryProvider != "" {
			return app.cfg.Agent.MemoryProvider
		}
		return "flat"
	}()
	// ScopeGlobal keys: only fallback to config.json when DB has no value.
	// Same pattern as max_concurrency/max_context_tokens below.
	if _, ok := vals["compression_threshold"]; !ok {
		vals["compression_threshold"] = func() string {
			if app.cfg.Agent.CompressionThreshold > 0 {
				return fmt.Sprintf("%g", app.cfg.Agent.CompressionThreshold)
			}
			return "0.9"
		}()
	}
	// ScopeUser keys: tavily_api_key (user_settings → config.json fallback)
	if _, ok := vals["tavily_api_key"]; !ok {
		vals["tavily_api_key"] = app.cfg.TavilyAPIKey
	}
	// ScopeUser keys (max_concurrency, max_context_tokens):
	// Primary source is the user_settings DB (written by /set). Only fallback
	// to config.json when DB has no value (first-run or never changed).
	// max_concurrency is NOT seeded from config.json — its single source is the
	// canonical user_settings row (channel.MaxConcurrencyChannel).
	if _, ok := vals["max_context_tokens"]; !ok {
		vals["max_context_tokens"] = func() string {
			if app.cfg.Agent.MaxContextTokens > 0 {
				return fmt.Sprintf("%d", app.cfg.Agent.MaxContextTokens)
			}
			return fmt.Sprintf("%d", config.DefaultMaxContextTokens)
		}()
	}
	app.valuesCacheMu.Lock()
	app.valuesCache = vals
	app.valuesCacheMu.Unlock()

	// Sync all DB values back to app.cfg so saveCLIConfig persists them.
	// This ensures CLI-side config stays in sync with user_settings DB
	// regardless of which setting was changed.
	agent.ApplyRuntimeSettingsLocal(app.cfg, vals)

	// Merge layout keys from local config.json if missing (RPC may fail on first call)
	layoutKeys := []string{"sidebar_width", "sidebar_enabled", "sidebar_position", "chat_max_width", "chat_center", "layout_mode"}
	for _, k := range layoutKeys {
		if _, ok := vals[k]; ok {
			continue
		}
		if v := configLayoutValue(k); v != "" {
			vals[k] = v
		}
	}

	// Sync model contexts via RPC.
	if app.client != nil {
		if err := app.client.SetModelContexts(app.cfg.Agent.ModelContexts); err != nil {
			log.WithError(err).Warn("Failed to sync model contexts")
		}
	}
}

func saveCLIConfig(cfg *config.Config) error {
	path := config.ConfigFilePath()
	merged := config.LoadFromFile(path)
	if merged == nil {
		if _, statErr := os.Stat(path); os.IsNotExist(statErr) {
			merged = &config.Config{}
		} else {
			log.WithField("path", path).Error("saveCLIConfig: config file exists but cannot parse, refusing to overwrite")
			return fmt.Errorf("config file parse error, not overwriting")
		}
	}
	// Agent settings: always write back (memory_provider, context_mode, etc.)
	merged.Agent = cfg.Agent

	// LLM credentials (Provider, BaseURL, APIKey, Model, MaxOutputTokens, ThinkingMode):
	// NOT written back to config.json. The DB system subscription (reconciled at
	// boot) is the single source of truth, and cfg.LLM.* may hold decrypted values
	// refreshed from DB — writing them back would leak plaintext keys. config.json
	// keeps its existing credentials (preserved by SaveToFile's deep merge) only as
	// a boot seed.

	// CLI remote connection settings: only write if non-empty (e.g. first setup)
	if cfg.CLI.ServerURL != "" || cfg.CLI.Token != "" {
		merged.CLI = cfg.CLI
	}
	// Persist setup completion flag so isFirstRun() won't re-trigger on restart.
	if cfg.CLISetupCompleted {
		merged.CLISetupCompleted = true
	}
	return config.SaveToFile(path, merged)
}

func isCLISubscriptionSettingKey(key string) bool {
	switch key {
	case "llm_provider", "llm_api_key", "llm_base_url", "llm_model", "max_output_tokens", "thinking_mode":
		return true
	default:
		return false
	}
}

func localSeedSourceSubscriptions(cfg *config.Config) []config.SubscriptionConfig {
	if len(cfg.Subscriptions) > 0 {
		return cfg.Subscriptions
	}
	if strings.TrimSpace(cfg.LLM.Provider) == "" &&
		strings.TrimSpace(cfg.LLM.BaseURL) == "" &&
		strings.TrimSpace(cfg.LLM.APIKey) == "" &&
		strings.TrimSpace(cfg.LLM.Model) == "" {
		return nil
	}
	name := strings.TrimSpace(cfg.LLM.Provider)
	if name == "" {
		name = "default"
	}
	return []config.SubscriptionConfig{{
		ID:              "default",
		Name:            name,
		Provider:        cfg.LLM.Provider,
		BaseURL:         cfg.LLM.BaseURL,
		APIKey:          cfg.LLM.APIKey,
		Model:           cfg.LLM.Model,
		MaxOutputTokens: cfg.LLM.MaxOutputTokens,
		ThinkingMode:    cfg.LLM.ThinkingMode,
		Active:          true,
	}}
}

func hasActiveSeedSubscription(subs []config.SubscriptionConfig) bool {
	for _, sub := range subs {
		if sub.Active {
			return true
		}
	}
	return false
}

func seedLocalDBSubscriptions(client *agent.Client, cfg *config.Config) error {
	if client == nil {
		return nil
	}
	sourceSubs := localSeedSourceSubscriptions(cfg)
	if len(sourceSubs) == 0 {
		return nil
	}
	existing, err := client.ListSubscriptions(cliSenderID)
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		return nil
	}
	hasActive := hasActiveSeedSubscription(sourceSubs)
	for i, sc := range sourceSubs {
		if err := client.AddSubscription(cliSenderID, protocol.Subscription{
			ID:              sc.ID,
			Name:            sc.Name,
			Provider:        sc.Provider,
			BaseURL:         sc.BaseURL,
			APIKey:          sc.APIKey,
			Model:           sc.Model,
			MaxOutputTokens: sc.MaxOutputTokens,
			ThinkingMode:    sc.ThinkingMode,
			Active:          sc.Active || (i == 0 && !hasActive),
		}); err != nil {
			return err
		}
	}
	return nil
}

func loadLLMFromDBSubscription(client *agent.Client, cfg *config.Config) bool {
	if client == nil {
		return false
	}
	sub, err := client.GetDefaultSubscription(cliSenderID)
	if err != nil || sub == nil {
		return false
	}
	cfg.LLM.Provider = sub.Provider
	cfg.LLM.BaseURL = sub.BaseURL
	cfg.LLM.APIKey = sub.APIKey
	cfg.LLM.Model = ""
	cfg.LLM.MaxOutputTokens = client.GetUserMaxOutputTokens(cliSenderID)
	cfg.LLM.ThinkingMode = client.GetUserThinkingMode(cliSenderID)
	return true
}

// updateActiveSubscription updates the current default subscription with LLM field
// changes from the Settings panel. This is the ONLY path for LLM config changes —
// user_llm_subscriptions is the single source of truth.
//
// When only llm_model changes (no provider/key/url), it checks if the target model
// belongs to a different subscription and switches to it instead of overwriting.
func updateActiveSubscription(client *agent.Client, cfg *config.Config, values map[string]string) error {
	if client == nil {
		return nil
	}

	// Smart model switch: if only llm_model changed, find a matching subscription.
	if v, ok := values["llm_model"]; ok && strings.TrimSpace(v) != "" {
		targetModel := strings.TrimSpace(v)
		_, providerChanged := values["llm_provider"]
		_, keyChanged := values["llm_api_key"]
		_, urlChanged := values["llm_base_url"]
		if !providerChanged && !keyChanged && !urlChanged {
			if subs, err := client.ListSubscriptions(cliSenderID); err == nil {
				for _, sub := range subs {
					if sub.Model == targetModel && sub.ID != "" {
						return client.SetDefaultSubscription(sub.ID, "")
					}
				}
			}
		}
	}

	// Get or create default subscription
	sub, err := client.GetDefaultSubscription(cliSenderID)
	if err != nil || sub == nil {
		subID := ""
		maxTok := -1
		if sub != nil {
			subID = sub.ID
			maxTok = sub.MaxOutputTokens
		}
		log.Warnf("[Settings] GetDefaultSubscription: id=%s max_output_tokens=%d err=%v", subID, maxTok, err)
	} else {
		log.Debugf("[Settings] GetDefaultSubscription: id=%s max_output_tokens=%d base_url=%q", sub.ID, sub.MaxOutputTokens, sub.BaseURL)
	}
	if err != nil || sub == nil {
		// No subscription exists yet (first-time setup). Create one from the provided values.
		provider := strings.TrimSpace(values["llm_provider"])
		apiKey := strings.TrimSpace(values["llm_api_key"])
		model := strings.TrimSpace(values["llm_model"])
		baseURL := strings.TrimSpace(values["llm_base_url"])
		if provider == "" {
			provider = cfg.LLM.Provider
		}
		if baseURL == "" {
			baseURL = cfg.LLM.BaseURL
		}
		if model == "" {
			model = cfg.LLM.Model
		}
		newSub := channel.Subscription{
			Name:            "default",
			Provider:        provider,
			APIKey:          apiKey,
			Model:           model,
			BaseURL:         baseURL,
			MaxOutputTokens: cfg.LLM.MaxOutputTokens,
			ThinkingMode:    cfg.LLM.ThinkingMode,
			Active:          true,
		}
		if v, ok := values["max_output_tokens"]; ok {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				newSub.MaxOutputTokens = n
			}
		}
		// thinking_mode is no longer written onto subscription rows (global user setting).
		if err := client.AddSubscription(cliSenderID, newSub); err != nil {
			return fmt.Errorf("create subscription: %w", err)
		}
		// Find the newly created subscription and set it as default
		subs, listErr := client.ListSubscriptions(cliSenderID)
		if listErr != nil {
			return fmt.Errorf("list subscriptions after create: %w", listErr)
		}
		for _, s := range subs {
			if s.Provider == provider && s.Model == model && s.APIKey == apiKey {
				_ = client.SetDefaultSubscription(s.ID, "")
				break
			}
		}
		return nil
	}

	// Apply changed fields
	if v, ok := values["llm_provider"]; ok && strings.TrimSpace(v) != "" {
		sub.Provider = strings.TrimSpace(v)
	}
	if v, ok := values["llm_api_key"]; ok && strings.TrimSpace(v) != "" {
		key := strings.TrimSpace(v)
		// Never overwrite with a masked key (e.g. "sk-a****") from server RPC.
		// This would destroy the real API key in storage.
		if !strings.HasSuffix(key, "****") || len(key) > 20 {
			sub.APIKey = key
		}
	}
	if v, ok := values["llm_base_url"]; ok && strings.TrimSpace(v) != "" {
		sub.BaseURL = strings.TrimSpace(v)
	}
	if v, ok := values["max_output_tokens"]; ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			log.Debugf("[Settings] Setting max_output_tokens: %d (from value %q)", n, v)
			sub.MaxOutputTokens = n
		} else {
			log.Warnf("[Settings] Invalid max_output_tokens value %q: err=%v", v, err)
		}
	}
	// thinking_mode is no longer written onto subscription rows — it is a global
	// user setting applied via ApplyRuntimeSettings (Ctrl+M / /settings).

	// Preserve PerModelConfigs — never overwrite with nil (would destroy per-model overrides
	// written by saveSettings or sub panel). Merge existing values on top.
	if sub.PerModelConfigs == nil {
		sub.PerModelConfigs = make(map[string]channel.PerModelConfig)
	}

	log.Debugf("[Settings] UpdateSubscription: id=%s max_output_tokens=%d thinking_mode=%q", sub.ID, sub.MaxOutputTokens, sub.ThinkingMode)
	return client.UpdateSubscription(sub.ID, *sub)
}

// cliApp 封装 CLI 的公共初始化逻辑，供交互和非交互模式共享。
type cliApp struct {
	cfg       *config.Config
	llmClient llm.LLM
	client    *agent.Client // unified RPC client (local or remote)
	localAg   *agent.Agent  // in-process agent, set only in local mode
	workDir   string
	xbotHome  string

	// Remote-mode async cache for agent info (avoid RPC from event loop → deadlock)
	agentCacheMu      sync.RWMutex
	agentCacheCount   int
	agentCacheList    []cli.AgentPanelEntry
	sessionsCacheList []cli.SessionPanelEntry

	// Remote-mode async cache for GetCurrentValues (avoid RPC from Update loop → 30s freeze)
	valuesCacheMu sync.RWMutex
	valuesCache   map[string]string

	// Async cache for command metadata used by help, completion, and palette.
	commandCatalogMu    sync.RWMutex
	commandCatalogCache []agent.CommandInfo
	commandCatalogStop  context.CancelFunc

	// Remote-mode background goroutine cancel

}

func (app *cliApp) refreshCommandCatalogCache() {
	var commands []agent.CommandInfo
	if app.localAg != nil {
		if app.localAg.Commands() != nil {
			commands = app.localAg.Commands().CommandList()
		}
	} else if app.client != nil {
		var err error
		commands, err = app.client.ListCommands()
		if err != nil {
			log.WithError(err).Debug("Failed to refresh command catalog cache")
			return
		}
	} else {
		return
	}
	app.commandCatalogMu.Lock()
	app.commandCatalogCache = append([]agent.CommandInfo(nil), commands...)
	app.commandCatalogMu.Unlock()
}

func (app *cliApp) startCommandCatalogRefresh(interval time.Duration) {
	if app.commandCatalogStop != nil {
		app.commandCatalogStop()
	}
	ctx, cancel := context.WithCancel(context.Background())
	app.commandCatalogStop = cancel
	go func() {
		app.refreshCommandCatalogCache()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				app.refreshCommandCatalogCache()
			case <-ctx.Done():
				return
			}
		}
	}()
}

func (app *cliApp) getCommandCatalogCache() []agent.CommandInfo {
	app.commandCatalogMu.RLock()
	defer app.commandCatalogMu.RUnlock()
	return append([]agent.CommandInfo(nil), app.commandCatalogCache...)
}

// isFirstRun 检测是否是首次运行（config.json 不存在或 API Key 未配置，且未完成 CLI setup）
func isFirstRun() bool {
	configPath := config.ConfigFilePath()
	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		return true
	}
	cfg := config.LoadFromFile(configPath)
	if cfg == nil {
		return true
	}
	// If setup wizard was already completed, don't show it again.
	// This flag is set when the user saves LLM credentials via the setup/settings panel.
	if cfg.CLISetupCompleted {
		return false
	}
	// Check config-level API key
	if cfg.LLM.APIKey != "" {
		return false
	}
	// Check environment variable override
	if os.Getenv("LLM_API_KEY") != "" {
		return false
	}
	// Check config.json subscriptions array (may have active sub with API key)
	for _, sub := range cfg.Subscriptions {
		if sub.Active && sub.APIKey != "" {
			return false
		}
	}
	return true
}

// newCLIApp 执行公共初始化：加载配置、创建 Backend。
// If serverURL is non-empty, creates a RemoteBackend (agent runs on server).
// Otherwise creates a LocalBackend (agent runs in-process).
// buildPaletteExternalCommands collects commands from skills, plugins, and user
// custom commands (~/.xbot/commands/*.md). Called each time the palette opens.
func (a *cliApp) buildPaletteExternalCommands() []cli.PaletteExternalCommand {
	var cmds []cli.PaletteExternalCommand
	home, _ := os.UserHomeDir()
	xbotDir := home + "/.xbot"

	// 1. Skills from ~/.xbot/skills/
	if entries, err := os.ReadDir(xbotDir + "/skills"); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			if strings.HasPrefix(name, ".") || name == "skill-creator" {
				continue
			}
			cmds = append(cmds, cli.PaletteExternalCommand{
				Title:       "Skill: " + name,
				Description: "activate /" + name + " skill",
				Category:    cli.PaletteCategorySkills,
				Content:     "/" + name + " ",
			})
		}
	}

	// 2. Plugin commands from local ~/.xbot/plugins/*/plugin.json
	// This existing local contribution keeps plugin entries immediately visible
	// and categorized; the Agent catalog adds registered remote-only commands.
	if entries, err := os.ReadDir(xbotDir + "/plugins"); err == nil {
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			manifestPath := filepath.Join(xbotDir, "plugins", e.Name(), "plugin.json")
			data, err := os.ReadFile(manifestPath)
			if err != nil {
				continue
			}
			var manifest struct {
				Contributes struct {
					Commands []struct {
						Name        string `json:"name"`
						Description string `json:"description"`
					} `json:"commands"`
				} `json:"contributes"`
			}
			if err := json.Unmarshal(data, &manifest); err != nil {
				continue
			}
			for _, cmd := range manifest.Contributes.Commands {
				if cmd.Name == "" {
					continue
				}
				cmds = append(cmds, cli.PaletteExternalCommand{
					Title:       cmd.Name,
					Description: cmd.Description,
					Category:    cli.PaletteCategoryPlugins,
					Content:     cmd.Name + " ",
				})
			}
		}
	}

	// 3. User custom commands from ~/.xbot/commands/*.md (crush-style)
	if entries, err := os.ReadDir(xbotDir + "/commands"); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
				continue
			}
			name := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
			content, err := os.ReadFile(xbotDir + "/commands/" + e.Name())
			if err != nil {
				continue
			}
			cmds = append(cmds, cli.PaletteExternalCommand{
				Title:       name,
				Description: "custom command",
				Category:    cli.PaletteCategoryUser,
				Content:     string(content),
				Send:        true,
			})
		}
	}

	// 4. SubAgent roles from ~/.xbot/agents/
	if entries, err := os.ReadDir(xbotDir + "/agents"); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			cmds = append(cmds, cli.PaletteExternalCommand{
				Title:       "Agent: " + name,
				Description: "spawn " + name + " SubAgent",
				Category:    cli.PaletteCategoryAgents,
				Content:     "/agent " + name + " ",
			})
		}
	}

	return cmds
}

func newCLIApp(serverURL, token string, forceLocal bool, maxContextTokens, maxOutputTokens int, ephemeral bool, thinkingModeOverride, modelOverride string) *cliApp {
	cfg := config.Load()

	// If --server was not specified on the command line, fall back to config.
	// --local disables this fallback and forces in-process transport.
	if !forceLocal {
		if serverURL == "" && cfg.CLI.ServerURL != "" {
			serverURL = cfg.CLI.ServerURL
		}
		if token == "" && cfg.CLI.Token != "" {
			token = cfg.CLI.Token
		}
	}

	workDir := cfg.Agent.WorkDir
	xbotHome := config.XbotHome()
	dbPath := config.DBFilePath()

	// Ephemeral mode: use in-memory SQLite so nothing is persisted to disk,
	// and disable persistent/chat/GUI-only tools at startup (static toolset,
	// zero KV prefix cache churn).
	if ephemeral {
		dbPath = ":memory:"
		ephemeralDisabled := []string{
			"ChatHistory",
			"DownloadFile",
			"Cron",
			"ManageTools",
			"WriteArtifact",
			"config",
			"memory_add",
			"memory_confirm",
			"memory_manage",
			"memory_search",
		}
		seen := make(map[string]bool, len(cfg.DisabledTools))
		for _, n := range cfg.DisabledTools {
			seen[n] = true
		}
		for _, n := range ephemeralDisabled {
			if !seen[n] {
				cfg.DisabledTools = append(cfg.DisabledTools, n)
			}
		}
	}

	if err := setupLogger(cfg.Log, xbotHome); err != nil {
		log.WithError(err).Fatal("Failed to setup logger")
	}

	var client *agent.Client
	var localAg *agent.Agent

	// Seed cfg.LLM from the active config subscription so createLLM uses
	// the correct BaseURL/APIKey. Without this, cfg.LLM may contain a
	// stale/placeholder URL while the real credentials live in config.Subscriptions.
	// This prevents "Model list load failed: Get https://api.example.com" errors
	// in --local mode on startup.
	syncLLMFromActiveSub(cfg)
	// Apply CLI flag overrides (after subscription loading so they take precedence).
	if maxContextTokens > 0 {
		cfg.Agent.MaxContextTokens = maxContextTokens
		log.WithField("max_context_tokens", maxContextTokens).Info("CLI --max-context override applied")
	}
	if maxOutputTokens > 0 {
		cfg.LLM.MaxOutputTokens = maxOutputTokens
		log.WithField("max_output_tokens", maxOutputTokens).Info("CLI --max-tokens override applied")
	}
	// CLI flag overrides LLM thinking_mode directly (highest priority).
	// Terminal-Bench needs `reasoning_effort: max` for GLM-5.2 — without it
	// resolve drops from ~80% to ~55%. Config/DB fallback can be empty on a
	// fresh DB, so this flag is the reliable way to force it.
	if thinkingModeOverride != "" {
		cfg.LLM.ThinkingMode = thinkingModeOverride
		log.WithField("thinking_mode", thinkingModeOverride).Info("CLI --thinking-mode override applied")
	}
	if modelOverride != "" {
		cfg.LLM.Model = modelOverride
		log.WithField("model", modelOverride).Info("CLI --model override applied")
	}

	llmClient, err := createLLM(cfg.LLM, cfg.Vision, cfg.Agent.WorkDir, llm.RetryConfig{
		Attempts: uint(cfg.Agent.LLMRetryAttempts),
		Delay:    time.Duration(cfg.Agent.LLMRetryDelay),
		MaxDelay: time.Duration(cfg.Agent.LLMRetryMaxDelay),
		Timeout:  time.Duration(cfg.Agent.LLMRetryTimeout),
	})
	if err != nil {
		log.WithError(err).Fatal("Failed to create LLM client")
	}
	log.WithFields(log.Fields{
		"provider": cfg.LLM.Provider,
		"model":    cfg.LLM.Model,
	}).Info("LLM client created")

	tools.InitSandbox(cfg.Sandbox, workDir)

	if serverURL != "" {
		// Remote mode: agent loop runs on the server
		log.WithField("server", serverURL).Info("Using remote backend")
		transport := agent.NewRemoteTransport(agent.RemoteTransportConfig{
			ServerURL: serverURL,
			Token:     token,
		})
		client = agent.NewClient(transport, nil)
	} else {
		// Local mode: InitServer + ChannelTransport + Client.
		// Create eventCh first — shared between localEventBridge (server side) and Client (CLI side).
		eventCh := make(chan protocol.WSMessage, 256)
		ag, rpcTable, disp, msgBus, coreErr := serverapp.InitServer(cfg, llmClient, dbPath, workDir, xbotHome, false, nil, eventCh)
		if coreErr != nil {
			log.WithError(coreErr).Fatal("Failed to init server")
		}
		localAg = ag

		// Register ChannelProviderFactory for gRPC channel plugins.
		plugin.SetChannelProviderFactory(func(decl *plugin.ChannelProviderDecl, _ *plugin.StdioPluginProcess) (any, error) {
			return serverapp.NewStdioChannelPluginProvider(decl, rpcTable, ag.Tools(), func() *agent.Agent { return ag }), nil
		})

		// Register plugin channels in the Dispatcher (equivalent to registerChannels() in server mode).
		registerCLIPluginChannels(disp, msgBus, cfg)

		// ChannelTransport wraps RPCTable dispatch
		transport := agent.NewChannelTransport(serverapp.DispatchRPC(rpcTable), func() context.Context {
			return serverapp.WithRPCCtxResolved(context.Background(), "admin", "cli_user", 1, "admin")
		}, eventCh)

		// Client is the unified interface — eventCh provides server→CLI events
		client = agent.NewClient(transport, eventCh)

		// Seed subscriptions from config via RPC (no direct DB access)
		if err := seedLocalDBSubscriptions(client, cfg); err != nil {
			log.WithError(err).Warn("Failed to seed local DB subscriptions from config")
		}
		if !loadLLMFromDBSubscription(client, cfg) {
			syncLLMFromActiveSub(cfg)
		}

		// Sync runtime settings from DB to the Agent.
		// The Agent's ContextManager and other runtime state were created from
		// config.json values during InitServer. But user settings (enable_auto_compress,
		// context_mode, compression_threshold, etc.) live in the DB and may differ.
		// Without this sync, the Agent runs with stale config.json defaults — e.g.
		// noopManager (mode=none) even though DB says "Auto Compress: On".
		if dbSettings, err := client.GetSettings("cli", "cli_user"); err == nil && len(dbSettings) > 0 {
			agent.ApplyRuntimeSettingsLocal(cfg, dbSettings)
			client.ApplyRuntimeSettings(dbSettings)
			log.WithField("keys", len(dbSettings)).Debug("Local mode: synced DB settings to Agent")
		}
		// Apply CLI flag overrides via RPC
		if maxOutputTokens > 0 {
			_ = client.SetGlobalMaxTokens(maxOutputTokens)
		}
	}

	return &cliApp{
		cfg:       cfg,
		llmClient: llmClient,
		client:    client,
		localAg:   localAg,
		workDir:   workDir,
		xbotHome:  xbotHome,
	}
}

// Close 释放资源。
func (app *cliApp) Close() {
	if app.commandCatalogStop != nil {
		app.commandCatalogStop()
	}
	if app.client != nil {
		app.client.Stop()
	}
	log.Close()
}

// ensureCJKWidth is now a no-op.
//
// Previously, in CJK locales we set RUNEWIDTH_EASTASIAN=1 to align go-runewidth
// with ansi.StringWidth. However, RUNEWIDTH_EASTASIAN=1 makes ambiguous-width
// characters (│─╭▋● etc.) report width=2, while most terminals (foot, gnome-terminal,
// iTerm2, Windows Terminal) render them as width=1 when using non-CJK fonts.
// This width mismatch causes the entire TUI layout to shift and wrap incorrectly.
//
// The original CJK truncation bug (#14) was fixed by switching from go-runewidth
// to ansi.StringWidth in truncateToWidth/hardWrapRunes. lipgloss v2 also uses
// the ansi package internally, so both paths agree on width=1 for ambiguous chars
// without needing RUNEWIDTH_EASTASIAN=1.
//
// Users who actually have CJK fonts that render ambiguous chars as double-width
// can opt in by setting RUNEWIDTH_EASTASIAN=1 in their shell profile.
func ensureCJKWidth() {}

// handleAskUserResolvedBroadcast reacts to an ask_user_resolved broadcast on
// the CLI client: (1) the persisted pending_askuser disk cache for that
// session is deleted so a resolved prompt cannot resurface after a session
// switch or restart; (2) resync_required is delivered to the TUI — its
// authoritative reconcile path (clearPendingAskUserUI) closes any stale
// AskUser panel for that session and drops the local copy of the prompt.
func handleAskUserResolvedBroadcast(cliCh *cli.CLIChannel, env protocol.EventEnvelope) {
	var ev protocol.AskUserResolvedEvent
	if err := json.Unmarshal(env.Payload, &ev); err != nil {
		return
	}
	if ev.ChatID == "" {
		return
	}
	channelName := ev.Channel
	if channelName == "" {
		channelName = "cli"
	}
	cli.DeletePendingAskUserFile(channelName, ev.ChatID)
	cliCh.SendSessionState(protocol.SessionEvent{
		Action:  "resync_required",
		Channel: channelName,
		ChatID:  ev.ChatID,
	})
}

// writeCLIUsageTo 打印 CLI 用法（`--help` 与「未知 flag 报错」共用）。
func writeCLIUsageTo(w io.Writer) {
	for _, line := range []string{
		"Usage: xbot-cli [options] [prompt]",
		"",
		"Modes:",
		"  default             Auto mode: use remote server if cli.server_url is configured",
		"  --local             Force in-process transport (Go channels, no server needed)",
		"  --server <ws-url>   Force remote mode and connect to server",
		"  serve               Run server mode in the same binary",
		"",
		"Subcommands:",
		"  registry add <name> <url> [branch]  Add a component registry",
		"  registry remove <name>              Remove a registry",
		"  registry list                       List configured registries",
		"  registry update                     Re-fetch all registries",
		"  search [query] [--type skill|agent|plugin]  Search registries",
		"  install <name> [--force]            Install a component from registry",
		"  uninstall <name>                    Uninstall a component",
		"  list-installed                       List installed skills/agents/plugins",
		"",
		"Options:",
		"  --version, -v, -V   Print version and exit",
		"  --help, -h          Show this help",
		"  --new, --new-session  Start a new isolated session (auto-named)",
		"  --ephemeral         Ephemeral mode: no persistence, clean state for benchmarking",
		"  --resume            Resume last session (default)",
		"  --max-context N     Override max context tokens (e.g. 128000, 1000000)",
		"  --max-tokens N      Override max output tokens (e.g. 8192)",
		"  --thinking-mode <json>  Override LLM thinking_mode (e.g. {\"thinking\":{\"type\":\"enabled\"},\"reasoning_effort\":\"max\"})",
		"  -p <prompt>         Non-interactive single prompt",
		"  --export-session <file>  Export current session (full history) to JSON and exit",
		"  --import-session <file>  Import session JSON before running (combine with --ephemeral for bench)",
		"  --export-after <file>    Export session JSON after task completes (bench: no re-run needed)",
		"  --export-rl <file>       Export RL/GRPO training data (per-token logprobs) after task completes",
		"  --token <token>     Token for remote server",
		"  --workspace <path>  Override workspace",
		"  --sidebar-width N   Set sidebar width (16-40, default 20)",
		"  --no-sidebar       Disable sidebar",
	} {
		_, _ = fmt.Fprintln(w, line)
	}
}

// cliEarlyExitFlag 处理「打印即退出」的机器可读 flag（版本 / 帮助）。
//
// ⛔ 必须在**任何**会话 / 传输初始化之前调用并退出：`xbot-cli --version` 绝不能启动 xbot
// （2026-10-12 用户报告；根因是未知 flag 在 flag 循环的 `default` 里被静默吞掉，随后照常走
// 默认路径拉起 TUI / 恢复上次会话）。返回 handled=true ⇒ 调用方立刻退出（code≠0 用
// os.Exit，code=0 用 return 以保留 defer 清理）。
//
// 只看 `args[0]`（与 `xbot-cli --version` 语义一致；`setup --help` 这类子命令帮助不受影响）。
// 是**纯函数** ⇒ 可单测（main() 本身无法单测；此前用「构建真实二进制再 exec」的测法在 CI
// 冷缓存下首次 exec 会超时，已弃用）。
func cliEarlyExitFlag(args []string, stdout io.Writer) (handled bool, code int) {
	// 扫描「首个非 --flag 参数之前」的机器可读 flag：`--local --version` 必须可用；
	// `setup --help` 仍交给子命令自己的 help（遇到 setup 立即停止扫描）。
	for _, a := range args {
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			break
		}
		switch a {
		case "--version", "-v", "-V":
			_, _ = fmt.Fprintln(stdout, version.Version)
			return true, 0
		case "--help", "-h":
			writeCLIUsageTo(stdout)
			return true, 0
		}
	}
	return false, 0
}

// cliExportRLPath 是 --export-rl 的目标路径（包级：由参数解析写入，
// 在 executeNonInteractive 的收尾阶段读取）。
//
// 2026-12-02 新增，供 GRPO/RL 训练数据导出。
var cliExportRLPath string

func main() {
	// CJK width: ensureCJKWidth is now a no-op (see comment above).
	// Kept as a call site for forward compatibility if we need to re-enable
	// locale-aware width detection in the future.
	ensureCJKWidth()

	xbotHome := config.XbotHome()
	clipanic.EnableFileLogging(filepath.Join(xbotHome, "logs", "cli-panic.log"))
	defer clipanic.Recover("main.main", nil, true)

	// ⛔ 机器可读 flag（`--version` / `--help`）必须在**这里**处理并退出 —— 早于 banner、
	// 子命令分发与一切会话/传输初始化 ⇒ 结构上不可能出现「`--version` 起了 xbot」。
	if handled, code := cliEarlyExitFlag(os.Args[1:], os.Stdout); handled {
		if code != 0 {
			os.Exit(code)
		}
		return
	}

	// Version banner: suppress for machine-readable / headless / protocol modes
	// (`setup`, `acp`, `mcp`, `-p`, `--output-format`, or piped non-TTY stdin)
	// so stdout JSON/JSON-RPC streams are NEVER corrupted by a leading text line.
	if shouldPrintCLIVersionBanner(os.Args[1:], isatty.IsTerminal(os.Stdin.Fd())) {
		fmt.Printf("xbot CLI %s\n", version.Version)
	}

	// pluginWidgetSyncFn bridges SetCWDFn (inside if app.client != nil) and
	// cliCh.SyncPluginWidgetChatID (inside if app.client.IsRemote()).
	// Both are in different scopes, so we use a closure variable at main scope.
	var pluginWidgetSyncFn func(string)

	printHelp := func() { writeCLIUsageTo(os.Stdout) }

	// Sub-commands: handled before flag parsing.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "install":
			suppressLog()
			if err := runInstallFromRegistry(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "install: %v\n", err)
				os.Exit(1)
			}
			return
		case "uninstall":
			if err := runUninstallCmd(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "uninstall: %v\n", err)
				os.Exit(1)
			}
			return
		case "registry":
			suppressLog()
			if err := runRegistryCmd(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "registry: %v\n", err)
				os.Exit(1)
			}
			return
		case "search":
			suppressLog()
			if err := runSearchCmd(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "search: %v\n", err)
				os.Exit(1)
			}
			return
		case "list-installed":
			if err := runListInstalled(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "list-installed: %v\n", err)
				os.Exit(1)
			}
			return
		case "setup":
			// One-command post-install setup: web dist + built-in plugins +
			// channel activation config (delegated to by install.sh/install.ps1).
			if err := runSetup(os.Args[2:]); err != nil {
				if errors.Is(err, errSetupIncomplete) {
					// Completed with warnings (e.g. old release without plugin
					// tarballs). Exit 3 so callers can distinguish soft failure.
					os.Exit(3)
				}
				fmt.Fprintf(os.Stderr, "setup: %v\n", err)
				os.Exit(1)
			}
			return
		case "feishu-bind":
			// One-click Feishu agent-app registration / rebinding: prints a
			// launcher link (open it or scan it as a QR code) that provisions
			// the agent permission/event/callback preset and returns the
			// credentials.
			if err := runFeishuBind(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "feishu-bind: %v\n", err)
				os.Exit(1)
			}
			return
		case "serve":
			if err := serverapp.Run(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "%v\n", err)
				os.Exit(1)
			}
			return
		case "acp":
			if err := runACPCommand(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "acp: %v\n", err)
				os.Exit(1)
			}
			return
		case "mcp":
			if err := runMCPCommand(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "mcp: %v\n", err)
				os.Exit(1)
			}
			return
		case "init":
			if err := runInitCommand(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "init: %v\n", err)
				os.Exit(1)
			}
			return
		case "--help", "-h", "help":
			printHelp()
			return
		}
	}

	// 解析命令行标志
	prompt := ""
	newSession := false
	ephemeral := false
	var (
		flagServer         string        // --server ws://host:port (RemoteBackend: agent runs on server)
		flagShare          string        // --share ws://host:port/ws/userID (Runner mode: tools run locally)
		flagToken          string        // --token xxx
		flagWorkspace      string        // --workspace /path (overrides config)
		flagLocal          bool          // --local force in-process transport (Go channels)
		flagDebug          bool          // --debug enable UI capture + key injection via SIGUSR1
		flagDebugInput     string        // --debug-input "1,enter,ctrl+c" auto-inject key sequence after startup
		flagDebugCapMs     int           // --debug-capture-ms 200  UI capture interval in ms (default 1000)
		flagPProf          bool          // --pprof enable pprof HTTP server
		flagPProfPort      int           // --pprof-port 6060
		pprofServer        *pprof.Server // initialized if --pprof flag is set
		flagSidebarWidth   int           // --sidebar-width 25 (range 16-40)
		flagNoSidebar      bool          // --no-sidebar
		flagMaxContext     int           // --max-context N (override max context tokens)
		flagMaxTokens      int           // --max-tokens N (override max output tokens)
		flagThinkingMode   string        // --thinking-mode <json> (override LLM thinking_mode, e.g. {"thinking":{"type":"enabled"},"reasoning_effort":"max"})
		flagModel          string        // --model <name> (override LLM model for this run)
		flagOutputFormat   string        // --output-format text|json|stream-json (non-interactive stdout format)
		flagExportFile     string        // --export-session <file> export session JSON and exit
		flagImportFile     string        // --import-session <file> import session JSON before running
		flagExportAfter    string        // --export-after <file> export session JSON after task completes (bench)
		flagMaxTurns       int           // --max-turns N (optional cap for headless runs)
		flagMaxBudgetUSD   float64       // --max-budget-usd X (optional cost cap for headless runs)
		flagPermissionMode string        // --permission-mode plan|default|acceptEdits|bypassPermissions
		flagAllowedTools   string        // --allowedTools / --allowed-tools comma-separated tool allowlist
		flagResumeChatID   string        // --resume <chat-id> (optional explicit chat ID)
		flagGoal           bool          // --goal wrap non-interactive prompt as an active goal (auto-continue until set_goal_complete)
	)
	expandedArgs := expandEqualsFlags(os.Args[1:])
	for i := 0; i < len(expandedArgs); i++ {
		switch expandedArgs[i] {
		case "--resume":
			if len(expandedArgs) > i+1 && !strings.HasPrefix(expandedArgs[i+1], "-") {
				flagResumeChatID = expandedArgs[i+1]
				i++
			}
		case "--new", "--new-session":
			newSession = true
		case "--ephemeral":
			ephemeral = true
		case "--export-session":
			if len(expandedArgs) > i+1 {
				flagExportFile = expandedArgs[i+1]
				i++
			}
		case "--import-session":
			if len(expandedArgs) > i+1 {
				flagImportFile = expandedArgs[i+1]
				i++
			}
		case "--export-after":
			if len(expandedArgs) > i+1 {
				flagExportAfter = expandedArgs[i+1]
				i++
			}
		case "--export-rl":
			// 2026-12-02：RL/GRPO 训练数据导出（含逐 token logprob）。
			// 与 --export-after 的区别：那个走 ExportedSession（镜像 DB 表，不含 logprob），
			// 这个直接从 agent 的内存迭代快照导出，是唯一能拿到完整 token 级概率的路径。
			if len(expandedArgs) > i+1 {
				cliExportRLPath = expandedArgs[i+1]
				i++
			}
		case "--thinking-mode":
			if len(expandedArgs) > i+1 {
				flagThinkingMode = expandedArgs[i+1]
				i++
			}
		case "--model":
			if len(expandedArgs) > i+1 {
				flagModel = expandedArgs[i+1]
				i++
			}
		case "--output-format":
			if len(expandedArgs) > i+1 {
				flagOutputFormat = expandedArgs[i+1]
				i++
			}
		case "-p", "--prompt":
			if len(expandedArgs) > i+1 {
				prompt = expandedArgs[i+1]
				i++
			}
		case "--prompt-file":
			if len(expandedArgs) > i+1 {
				data, err := os.ReadFile(expandedArgs[i+1])
				if err != nil {
					fmt.Fprintf(os.Stderr, "failed to read prompt file %s: %v\n", expandedArgs[i+1], err)
					os.Exit(1)
				}
				prompt = string(data)
				i++
			}
		case "--max-turns":
			if len(expandedArgs) > i+1 {
				if n, err := strconv.Atoi(expandedArgs[i+1]); err == nil && n > 0 {
					flagMaxTurns = n
				}
				i++
			}
		case "--max-budget-usd":
			if len(expandedArgs) > i+1 {
				if v, err := strconv.ParseFloat(expandedArgs[i+1], 64); err == nil && v > 0 {
					flagMaxBudgetUSD = v
				}
				i++
			}
		case "--permission-mode":
			if len(expandedArgs) > i+1 {
				flagPermissionMode = strings.TrimSpace(expandedArgs[i+1])
				i++
			}
		case "--allowedTools", "--allowed-tools":
			if len(expandedArgs) > i+1 {
				flagAllowedTools = strings.TrimSpace(expandedArgs[i+1])
				i++
			}
		case "--server":
			if len(expandedArgs) > i+1 {
				flagServer = expandedArgs[i+1]
				i++
			}
		case "--local":
			flagLocal = true
		case "--goal":
			flagGoal = true
		case "--debug":
			flagDebug = true
		case "--debug-input":
			if len(expandedArgs) > i+1 {
				flagDebugInput = expandedArgs[i+1]
				i++
				flagDebug = true // auto-enable debug mode
			}
		case "--debug-capture-ms":
			if len(expandedArgs) > i+1 {
				n, err := strconv.Atoi(expandedArgs[i+1])
				if err == nil && n >= 50 {
					flagDebugCapMs = n
				}
				i++
			}
		case "--pprof":
			flagPProf = true
		case "--pprof-port":
			if len(expandedArgs) > i+1 {
				n, err := strconv.Atoi(expandedArgs[i+1])
				if err == nil && n > 0 {
					flagPProfPort = n
				}
				i++
			}
		case "--help", "-h":
			printHelp()
			return
		case "--share":
			if len(expandedArgs) > i+1 {
				flagShare = expandedArgs[i+1]
				i++
			}
		case "--token":
			if len(expandedArgs) > i+1 {
				flagToken = expandedArgs[i+1]
				i++
			}
		case "--workspace":
			if len(expandedArgs) > i+1 {
				flagWorkspace = expandedArgs[i+1]
				i++
			}
		case "--sidebar-width":
			if len(expandedArgs) > i+1 {
				if n, err := strconv.Atoi(expandedArgs[i+1]); err == nil && n >= 16 && n <= 40 {
					flagSidebarWidth = n
				}
				i++
			}
		case "--no-sidebar":
			flagNoSidebar = true
		case "--max-context":
			if len(expandedArgs) > i+1 {
				if n, err := strconv.Atoi(expandedArgs[i+1]); err == nil && n > 0 {
					flagMaxContext = n
				}
				i++
			}
		case "--max-tokens":
			if len(expandedArgs) > i+1 {
				if n, err := strconv.Atoi(expandedArgs[i+1]); err == nil && n > 0 {
					flagMaxTokens = n
				}
				i++
			}
		default:
			if strings.HasPrefix(expandedArgs[i], "-") {
				// ⛔ 未知 flag 必须**立刻报错退出**，绝不静默吞掉后照常起会话
				//（2026-10-12 用户报告：`xbot-cli --version` 会启动 xbot —— 根因就是
				// 这里的 default 把未知 flag 当成"没看见"，随后走默认路径拉起 TUI /
				// 恢复上次会话）。拼错的 flag 同理：宁可报错，也不要静默做错事。
				fmt.Fprintf(os.Stderr, "xbot-cli: unknown flag %q\n\n", expandedArgs[i])
				printHelp()
				os.Exit(2)
			}
			prompt = expandedArgs[i]
		}
	}
	if !isatty.IsTerminal(os.Stdin.Fd()) {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			log.WithError(err).Fatal("Failed to read from stdin")
		}
		stdinText := strings.TrimSpace(string(data))
		if stdinText != "" {
			if prompt == "" {
				prompt = stdinText
			} else {
				// Support composing piped stdin with `-p` prompt (e.g. `git diff | xbot-cli -p "review this"`).
				prompt = prompt + "\n\n" + stdinText
			}
		}
	}
	_ = flagMaxTurns
	_ = flagMaxBudgetUSD
	_ = flagPermissionMode
	_ = flagAllowedTools
	_ = flagResumeChatID

	// 首次运行检测（仅在交互模式下，传给 TUI 做 setup panel）
	// Refined AFTER newCLIApp so we can also check DB subscriptions, not just config.json.
	firstRun := prompt == "" && isFirstRun()

	// 导出模式：--export-session <file> 导出当前会话后退出。
	// 与 prompt / TUI 互斥，单独处理。
	if flagExportFile != "" {
		app := newCLIApp(flagServer, flagToken, flagLocal, flagMaxContext, flagMaxTokens, ephemeral, flagThinkingMode, flagModel)
		defer app.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_ = app.client.Start(ctx)

		workDir := app.workDir
		if cwd, err := os.Getwd(); err == nil && cwd != "" {
			workDir = cwd
		}
		absWorkDir, _ := filepath.Abs(workDir)
		if err := doExportSession(app, flagExportFile, "cli", absWorkDir); err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Exported session to %s\n", flagExportFile)
		return
	}

	// 2026-12-04 修复：pprof 必须在**任何模式分支之前**启动。
	// 原实现只把 pprof 启动放在 main 后半段（约 1831 行），而 `-p` 非交互模式在
	// 1309 行就 executeNonInteractive + return ⇒ **-p 模式下 pprof server 从不启动**，
	// 导致内存泄漏诊断抓不到 heap（实测：RSS 涨到 50GB 被 OOM，但 6061 端口无监听）。
	if flagPProf {
		pprofPort := 6060
		if flagPProfPort > 0 {
			pprofPort = flagPProfPort
		}
		pprofHost := strings.TrimSpace(os.Getenv("XBOT_PPROF_HOST"))
		if pprofHost == "" {
			pprofHost = "127.0.0.1"
		}
		pprofServer = pprof.NewServer(pprof.Config{
			Enable: true,
			Host:   pprofHost,
			Port:   pprofPort,
		})
		if err := pprofServer.Start(); err != nil {
			log.WithError(err).Warn("Failed to start pprof server")
		} else {
			log.WithFields(log.Fields{"host": pprofHost, "port": pprofPort}).Info("[pprof] listening")
		}
	}

	// 非交互模式
	if prompt != "" {
		outFmt, fmtErr := parseOutputFormat(flagOutputFormat)
		if fmtErr != nil {
			fmt.Fprintf(os.Stderr, "%v\n", fmtErr)
			os.Exit(2)
		}
		forceLocal := flagLocal || flagServer == ""
		code := executeNonInteractiveWithOpts(nonInteractiveOpts{
			Prompt:               prompt,
			ServerURL:            flagServer,
			Token:                flagToken,
			ForceLocal:           forceLocal,
			WorkspaceOverride:    flagWorkspace,
			ResumeChatID:         flagResumeChatID,
			MaxContextTokens:     flagMaxContext,
			MaxOutputTokens:      flagMaxTokens,
			Ephemeral:            ephemeral,
			ImportFile:           flagImportFile,
			ExportAfter:          flagExportAfter,
			ExportRL:             cliExportRLPath,
			ThinkingModeOverride: flagThinkingMode,
			ModelOverride:        flagModel,
			OutputFormat:         outFmt,
			Goal:                 flagGoal,
		})
		if code != 0 {
			os.Exit(code)
		}
		return
	}

	if ephemeral {
		fmt.Println("Mode: ephemeral (--ephemeral, no persistence)")
	} else if newSession {
		fmt.Println("Mode: new session (--new / --new-session)")
	} else {
		fmt.Println("Mode: resuming last session (use --new or --new-session for new session)")
	}
	fmt.Println("Starting...")

	if flagLocal {
		flagServer = ""
	}
	app := newCLIApp(flagServer, flagToken, flagLocal, flagMaxContext, flagMaxTokens, ephemeral, flagThinkingMode, flagModel)
	if flagLocal {
		fmt.Println("Backend: in-process (channel transport)")
	} else if app.client != nil && app.client.IsRemote() {
		fmt.Printf("Backend: remote (%s)\n", app.cfg.CLI.ServerURL)
	} else {
		fmt.Println("Backend: in-process (channel transport)")
	}
	defer app.Close()

	// Shutdown pprof server on exit
	if pprofServer != nil {
		defer func() {
			if err := pprofServer.Shutdown(context.Background()); err != nil {
				log.WithError(err).Debug("Failed to shut down pprof server")
			}
		}()
	}

	// 用工作目录绝对路径作为 ChatID，不同目录有不同的会话
	// Prefer os.Getwd() (actual terminal cwd) over config agent.work_dir.
	// config work_dir may be ~ or some other non-project directory, but the user
	// typically launches xbot-cli from the project root. Using os.Getwd() ensures
	// chatID and session workDir match the actual project directory.
	workDir := app.workDir
	if cwd, err := os.Getwd(); err == nil && cwd != "" {
		workDir = cwd
	}
	absWorkDir, _ := filepath.Abs(workDir)

	// Restore last active session on startup, unless --new/--new-session is used.
	// Both local and remote mode use local sessions.json — it's written by
	// SetLastActiveSession whenever the user switches sessions in the TUI.
	// RPC is not available here (backend not started yet).
	initialChatID := absWorkDir
	if ephemeral {
		// --ephemeral: use a unique throwaway chatID. No sessions.json, no persistence.
		uid, err := uuid.NewRandom()
		if err != nil {
			log.WithError(err).Fatal("Failed to generate ephemeral session ID")
		}
		initialChatID = "_ephemeral:" + uid.String()
		log.WithField("chatID", initialChatID).Info("Ephemeral session (no persistence)")
	} else if newSession {
		// --new/--new-session: unconditionally create a new isolated session.
		name, chatID, err := cli.NewAutoSession(absWorkDir)
		if err != nil {
			log.WithError(err).Fatal("Failed to create new session")
		}
		initialChatID = chatID
		log.WithFields(log.Fields{"chatID": chatID, "name": name}).Info("Created new session")
	} else if last := cli.GetLastActiveSession(absWorkDir); last != "" {
		initialChatID = last
		log.WithFields(log.Fields{"chatID": initialChatID}).Info("Restoring last active session")
	}

	remoteServerURL := app.client.ServerURL()

	cliCfg := cli.CLIChannelConfig{
		WorkDir:              absWorkDir,
		ChatID:               initialChatID,
		RemoteMode:           true, // unified: always use remote adapter path
		RemoteServerURL:      remoteServerURL,
		DebugMode:            flagDebug,
		DebugInput:           flagDebugInput,
		DebugCaptureMs:       flagDebugCapMs,
		IsFirstRun:           firstRun,
		SidebarWidthOverride: flagSidebarWidth,
		NoSidebar:            flagNoSidebar,
		Ephemeral:            ephemeral,
		GetCurrentValues: func() map[string]string {
			app.valuesCacheMu.RLock()
			cache := app.valuesCache
			app.valuesCacheMu.RUnlock()
			return cache
		},
		ApplySettings: func(values map[string]string, chatID string) {
			if app.client == nil {
				return
			}
			_, llmChanged := values["llm_provider"]
			_, keyChanged := values["llm_api_key"]
			_, modelChanged := values["llm_model"]
			_, urlChanged := values["llm_base_url"]
			_, maxOutputChanged := values["max_output_tokens"]
			// thinking_mode is NOT a subscription field anymore (it's a global user
			// setting), so it must not trigger updateActiveSubscription nor be written
			// onto a subscription row. It flows through ApplyRuntimeSettings, whose
			// thinking_mode handler drops the session memo.
			// Signal from saveSettings: LLM credentials were saved via subscriptionMgr.
			// The actual subscription-scoped keys are stripped before reaching here,
			// so this synthetic key is the only way to know LLM config changed.
			_, llmCredsSaved := values["__llm_creds_saved"]

			llmFieldChanged := llmChanged || keyChanged || modelChanged || urlChanged || maxOutputChanged

			// ── Subscription-scoped fields: update via subscription manager ──
			// Skip the redundant updateActiveSubscription call when saveSettings
			// already persisted credentials (signaled by __llm_creds_saved).
			if llmFieldChanged {
				if err := updateActiveSubscription(app.client, app.cfg, values); err != nil {
					log.Warnf("Failed to update active subscription: %v", err)
				}
			}
			if llmFieldChanged || llmCredsSaved {
				// Mark setup as completed so isFirstRun() won't re-trigger on next startup.
				// This is needed because LLM credentials are stored in DB (user_llm_subscriptions),
				// not in config.json, so the config-level API key check won't catch them.
				app.cfg.CLISetupCompleted = true
			}

			// ── Non-subscription settings: persist and apply runtime ──
			for k, v := range values {
				if isCLISubscriptionSettingKey(k) {
					continue // subscription fields handled above
				}
				if channel.IsGlobalScopedSettingKey(k) {
					continue // global-scoped keys not stored in DB
				}
				// Per-session settings: skip global DB write when in a session context
				if cli.IsPerSessionSettingKey(k) && chatID != "" {
					continue
				}
				_ = app.client.SetSetting("cli", "cli_user", k, v)
			}
			app.client.ApplyRuntimeSettings(values)
			// Persist non-subscription settings to config.json

			// Update local cache immediately (no waiting for refreshRemoteValuesCache)
			app.valuesCacheMu.Lock()
			for k, v := range values {
				if app.valuesCache == nil {
					app.valuesCache = make(map[string]string)
				}
				// Per-session settings: don't cache globally (other sessions should see their own values)
				if cli.IsPerSessionSettingKey(k) && chatID != "" {
					continue
				}
				app.valuesCache[k] = v
			}
			app.valuesCacheMu.Unlock()

			// Always save layout to config.json (keys not in Config struct, must write directly)
			saveLayoutToConfig(values)
			if err := saveCLIConfig(app.cfg); err != nil {
				log.Warnf("Failed to save CLI config: %v", err)
			}

			// ── LLM config changes applied via RPC (unified local/remote path) ──
			if llmFieldChanged {
				if err := app.client.SetDefaultThinkingMode(app.cfg.LLM.ThinkingMode); err != nil {
					log.WithError(err).Warn("Failed to update default thinking mode")
				}
				if err := app.client.SetModelContexts(app.cfg.Agent.ModelContexts); err != nil {
					log.WithError(err).Warn("Failed to update model contexts")
				}
				if err := app.client.SetGlobalMaxTokens(app.cfg.LLM.MaxOutputTokens); err != nil {
					log.WithError(err).Warn("Failed to update global max tokens")
				}
				if err := app.client.SetRetryConfig(llm.DefaultRetryConfig()); err != nil {
					log.WithError(err).Warn("Failed to update retry config")
				}
			}

			// NOTE: Do NOT call refreshRemoteValuesCache("") here.
			// refreshRemoteValuesCache("") falls back to GetDefaultSubscription(),
			// which overwrites the valuesCache with the global-default subscription,
			// destroying any per-session subscription data loaded by saveSettings
			// or postRestoreSessionSetup. Callers that need subscription-aware
			// cache refresh use RefreshValuesCache(subscriptionID) directly.
		},
		ClearMemory: func(targetType string) error {
			if app.client == nil {
				return fmt.Errorf("agent not initialized")
			}
			return app.client.ClearMemory(context.Background(), "cli", absWorkDir, targetType, "cli_user")
		},
		GetMemoryStats: func() map[string]string {
			if app.client == nil {
				return map[string]string{}
			}
			return app.client.GetMemoryStats(context.Background(), "cli", absWorkDir, "cli_user")
		},
		SwitchLLM: func(provider, baseURL, apiKey, model string) error {
			llmCfg := config.LLMConfig{
				Provider: provider,
				BaseURL:  baseURL,
				APIKey:   apiKey,
				Model:    model,
			}
			client, err := createLLM(llmCfg, app.cfg.Vision, absWorkDir, llm.DefaultRetryConfig())
			if err != nil {
				return fmt.Errorf("create LLM: %w", err)
			}
			app.llmClient = client
			if app.client != nil {
				_ = app.client.SetChatLLM(absWorkDir, app.cfg.LLM.Provider, app.cfg.LLM)
			}
			return nil
		},
		RefreshValuesCache: func(subscriptionID string) {
			app.refreshRemoteValuesCache(subscriptionID)
		},
		UsageQuery: func(senderID string, days int) (*cli.UserTokenUsage, []channel.DailyTokenUsage, error) {
			if app.client == nil {
				return nil, nil, fmt.Errorf("agent not initialized")
			}
			cumMap, err := app.client.GetUserTokenUsage(senderID)
			if err != nil {
				return nil, nil, err
			}
			var cumulative *cli.UserTokenUsage
			if cumMap != nil {
				var u cli.UserTokenUsage
				if b, _ := json.Marshal(cumMap); len(b) > 0 {
					_ = json.Unmarshal(b, &u)
				}
				cumulative = &u
			}
			dailyMaps, err := app.client.GetDailyTokenUsage(senderID, days)
			if err != nil {
				return nil, nil, err
			}
			var daily []channel.DailyTokenUsage
			for _, dm := range dailyMaps {
				var d channel.DailyTokenUsage
				if b, _ := json.Marshal(dm); len(b) > 0 {
					_ = json.Unmarshal(b, &d)
				}
				daily = append(daily, d)
			}
			return cumulative, daily, nil
		},
		AgentCount: func() int {
			if app.client == nil {
				return 0
			}
			return app.client.CountInteractiveSessions("cli", absWorkDir)
		},
		AgentList: func() []cli.AgentPanelEntry {
			if app.client == nil {
				return nil
			}
			sessions := app.client.ListInteractiveSessions("cli", absWorkDir)
			entries := make([]cli.AgentPanelEntry, len(sessions))
			for i, s := range sessions {
				entries[i] = cli.AgentPanelEntry{
					Role:       s.Role,
					Instance:   s.Instance,
					Running:    s.Running,
					Background: s.Background,
					Task:       s.Task,
					Preview:    s.Preview,
				}
			}
			return entries
		},
		AgentInspect: func(roleName, instance string, tailCount int) (string, error) {
			if app.client == nil {
				return "", fmt.Errorf("agent not initialized")
			}
			return app.client.InspectInteractiveSession(context.Background(), roleName, "cli", absWorkDir, instance, tailCount)
		},
		AgentMessages: func(roleName, instance string) []channel.SessionChatMessage {
			if app.client == nil {
				return nil
			}
			msgs, _ := app.client.GetSessionMessages("cli", absWorkDir, roleName, instance)
			if msgs == nil {
				return nil
			}
			result := make([]channel.SessionChatMessage, len(msgs))
			for i, m := range msgs {
				result[i] = channel.SessionChatMessage{Role: m.Role, Content: m.Content}
			}
			return result
		},
		SessionsList: func() []cli.SessionPanelEntry {
			// All modes use cache — refreshed by refreshAgentCache() in background.
			app.agentCacheMu.RLock()
			cached := app.sessionsCacheList
			app.agentCacheMu.RUnlock()
			entries := make([]cli.SessionPanelEntry, len(cached))
			copy(entries, cached)
			for _, g := range tools.ListGroups() {
				status := ""
				if g.Closed {
					status = " [closed]"
				}
				entries = append(entries, cli.SessionPanelEntry{
					ID:          g.Name,
					Type:        "group",
					Label:       "💬 " + g.Name + status,
					MessageHint: fmt.Sprintf("%d members", len(g.Members)),
				})
			}
			return entries
		},
		ChannelConfigGetFn: func() (map[string]map[string]string, error) {
			if app.client == nil {
				return nil, fmt.Errorf("agent not initialized")
			}
			return app.client.GetChannelConfigs()
		},
		ChannelConfigSetFn: func(channelName string, values map[string]string) error {
			if app.client == nil {
				return fmt.Errorf("agent not initialized")
			}
			return app.client.SetChannelConfig(channelName, values)
		},
		CreateWebUserFn: func(username string) (string, error) {
			if app.client == nil {
				return "", fmt.Errorf("agent not initialized")
			}
			return app.client.CreateWebUser(username)
		},
		ListWebUsersFn: func() ([]map[string]any, error) {
			if app.client == nil {
				return nil, fmt.Errorf("agent not initialized")
			}
			return app.client.ListWebUsers()
		},
		DeleteWebUserFn: func(username string) error {
			if app.client == nil {
				return fmt.Errorf("agent not initialized")
			}
			return app.client.DeleteWebUser(username)
		},
		IsAdminFn: func() bool {
			return true // standalone mode: CLI user is always admin
		},
		GenerateLinkCodeFn: func() (string, error) {
			if app.client == nil {
				return "", fmt.Errorf("agent not initialized")
			}
			// RPC to server to generate link code for current user
			result, err := app.client.CallRPC("generate_link_code", map[string]any{})
			if err != nil {
				return "", err
			}
			var resp struct {
				Code  string `json:"code"`
				Error string `json:"error"`
			}
			if err := json.Unmarshal(result, &resp); err != nil {
				return "", err
			}
			if resp.Error != "" {
				return "", fmt.Errorf("%s", resp.Error)
			}
			return resp.Code, nil
		},
		ConsumeLinkCodeFn: func(code string) (string, error) {
			if app.client == nil {
				return "", fmt.Errorf("agent not initialized")
			}
			// First call without confirm — may return merge_required
			result, err := app.client.CallRPC("consume_link_code", map[string]any{"code": code, "confirm": false})
			if err != nil {
				return "", err
			}
			var resp struct {
				Action  string          `json:"action"`
				UserID  int64           `json:"user_id"`
				Preview json.RawMessage `json:"preview"`
				Message string          `json:"message"`
			}
			if err := json.Unmarshal(result, &resp); err != nil {
				return "", err
			}
			if resp.Action == "merge_required" {
				// Auto-confirm for CLI (single user, trusts their own action)
				result2, err := app.client.CallRPC("consume_link_code", map[string]any{"code": code, "confirm": true})
				if err != nil {
					// Code was already consumed by the first call — re-generate is needed.
					// But actually ConsumeLinkCode deletes the code on first call.
					// This is a design issue — fix: don't consume code on preview.
					return "", fmt.Errorf("merge preview succeeded but code was consumed. Please generate a new code and retry with --confirm")
				}
				var resp2 struct {
					Action string `json:"action"`
					UserID int64  `json:"user_id"`
				}
				if err := json.Unmarshal(result2, &resp2); err != nil {
					return "", fmt.Errorf("parse merge result: %w", err)
				}
				if resp2.UserID == 0 {
					return "", fmt.Errorf("merge returned invalid user_id")
				}
				return fmt.Sprintf("✅ 账号合并成功 (user_id=%d)", resp2.UserID), nil
			}
			return fmt.Sprintf("✅ 关联成功 (action=%s, user_id=%d)", resp.Action, resp.UserID), nil
		},
		ListIdentitiesFn: func() (any, error) {
			if app.client == nil {
				return nil, fmt.Errorf("agent not initialized")
			}
			result, err := app.client.CallRPC("list_identities", map[string]any{})
			if err != nil {
				return nil, err
			}
			return string(result), nil
		},
		ListAllTenantsFn: func() ([]cli.AllSessionInfo, error) {
			if app.client == nil {
				return nil, fmt.Errorf("agent not initialized")
			}
			tenants, err := app.client.ListTenants()
			if err != nil {
				return nil, err
			}
			result := make([]cli.AllSessionInfo, 0, len(tenants))
			for _, t := range tenants {
				result = append(result, cli.AllSessionInfo{
					Channel:      t.Channel,
					ChatID:       t.ChatID,
					Label:        t.Label,
					Model:        t.Model,
					LastActiveAt: t.LastActiveAt,
				})
			}
			return result, nil
		},
		CommandCatalogProvider: func() []protocol.CommandInfo {
			return app.getCommandCatalogCache()
		},
		PaletteContributor: func() []cli.PaletteExternalCommand {
			return app.buildPaletteExternalCommands()
		},
	}

	// 设置历史消息加载器（会话恢复）
	// All modes use RPC-backed loaders (unified local/remote path).
	if app.client != nil {
		backend := app.client
		cliCfg.DynamicHistoryLoader = func(channelName, chatID string) ([]channel.HistoryMessage, error) {
			if channelName == "" {
				channelName = "cli"
			}
			return backend.GetHistory(channelName, chatID)
		}
		cliCfg.TokenStateLoader = func() (promptTokens, completionTokens int64) {
			pt, ct, err := backend.GetTokenState("cli", initialChatID)
			if err != nil {
				return 0, 0
			}
			return pt, ct
		}
	}

	// refreshAgentCache is declared here at function level (not inside an if block)
	// so it's accessible from both the SessionsListRefresh callback and the remote
	// client setup below. Assigned later with = (not :=).
	var refreshAgentCache func()
	if app.client != nil {
		backend := app.client
		cliCfg.GetActiveProgressFn = func(channelName, chatID string, fetch protocol.ProgressFetch) *protocol.ProgressEvent {
			return backend.GetActiveProgress(channelName, chatID, fetch)
		}
		cliCfg.GetPendingAskUserFn = func(channelName, chatID string) *protocol.ProgressEvent {
			return backend.GetPendingAskUser(channelName, chatID)
		}
		cliCfg.BindChatFn = func(chatID string) error {
			return backend.BindChat(chatID)
		}
		cliCfg.GetTodosFn = func(channelName, chatID string) []protocol.TodoItem {
			return backend.GetTodos(channelName, chatID)
		}
		cliCfg.GetTokenStateFn = func(channelName, chatID string) (int64, int64) {
			pt, ct, err := backend.GetTokenState(channelName, chatID)
			if err != nil {
				return 0, 0
			}
			return pt, ct
		}
		cliCfg.SessionsDeleteFn = func(channelName, chatID string) error {
			return backend.DeleteChat(channelName, cliSenderID, chatID)
		}
		cliCfg.ChatRenameFn = func(channelName, chatID, newName string) error {
			return backend.RenameChat(channelName, cliSenderID, chatID, newName)
		}
		// sessionsListRefresh will be assigned when refreshAgentCache is defined below.
		// We defer wiring via a pointer so the closure can capture the later-defined func.
		cliCfg.SessionsListRefresh = func() {
			if refreshAgentCache != nil {
				refreshAgentCache()
			}
		}
		cliCfg.RewindHistoryFn = func(channelName, chatID string, historyID int64) (protocol.HistoryRewindResult, error) {
			return backend.RewindHistory(channelName, chatID, historyID)
		}
		cliCfg.ContinueAgentFn = func(fullKey, content string) error {
			return backend.ContinueInteractiveSession(fullKey, content)
		}
		cliCfg.SetCWDFn = func(channelName, chatID, dir string) error {
			if err := backend.SetCWD(channelName, chatID, dir); err != nil {
				return err
			}
			if pluginWidgetSyncFn != nil {
				pluginWidgetSyncFn(chatID)
			}
			return nil
		}
		// SubAgent LLM state for TUI status bar (model name, context limits, token usage)
		cliCfg.AgentSessionLLMStateFn = func(chatID string) (string, string, int64, int64, float64, int64, int64) {
			dump, ok := backend.GetAgentSessionDumpByFullKey(chatID)
			if !ok || dump == nil {
				return "", "", 0, 0, 0, 0, 0
			}
			return dump.ModelName, dump.SubscriptionID, dump.MaxContextTokens, dump.MaxOutputTokens, dump.CompressRatio, dump.PromptTokens, dump.CompletionTokens
		}
	}

	cliCh := cli.NewCLIChannel(&cliCfg)
	// NOTE: No disp.Register(cliCh) — localEventBridge (registered inside InitServer)
	// handles server→CLI events via eventCh. Remote mode: events come via WS.
	// NOTE: pprofServer (if --pprof) was already started before the mode branches above.

	// Inject SettingsService for interactive /settings panel
	if app.client != nil {
		// Unified: use RPC-backed adapters for both local and remote modes
		cliCh.SetSettingsService(newBackendSettingsService(app.client))
		cliCh.SetModelLister(newBackendModelLister(app.client))
		// Forward user messages (including @file media attachments) to backend
		cliCh.SetSendInboundFn(func(msg channel.InboundMsg) bool {
			clipanic.Go("main.SendInbound", func() {
				if err := app.client.SendInboundWithMedia(msg.Channel, msg.ChatID, msg.Content, msg.SenderID, msg.SenderName, msg.ChatType, msg.Media, msg.Metadata); err != nil {
					log.WithError(err).Warn("Failed to send message")
					cliCh.SendToast("Failed to send message: "+err.Error(), "✗")
				}
			})
			return true
		})
		// Subscribe to outbound events (unified local/remote path)
		app.client.Subscribe(protocol.EventPattern{Type: "outbound"}, func(env protocol.EventEnvelope) {
			var ev protocol.OutboundEvent
			if err := json.Unmarshal(env.Payload, &ev); err != nil {
				return
			}
			if _, err := cliCh.Send(channel.OutboundMsg{
				Channel:  ev.Channel,
				ChatID:   ev.ChatID,
				Content:  ev.Content,
				Metadata: ev.Metadata,
			}); err != nil {
				log.WithError(err).Debug("Failed to deliver outbound event to CLI channel")
			}
		})
		// Handle ask_user events separately (WaitingUser=true, Questions JSON in metadata)
		app.client.Subscribe(protocol.EventPattern{Type: "ask_user"}, func(env protocol.EventEnvelope) {
			var ev protocol.AskUserEvent
			if err := json.Unmarshal(env.Payload, &ev); err != nil {
				return
			}
			meta := map[string]string{"ask_questions": ev.Questions}
			if ev.RequestID != "" {
				meta["request_id"] = ev.RequestID
			}
			if _, err := cliCh.Send(channel.OutboundMsg{
				Channel:     ev.Channel,
				ChatID:      ev.ChatID,
				WaitingUser: true,
				Metadata:    meta,
			}); err != nil {
				log.WithError(err).Debug("Failed to deliver ask_user event to CLI channel")
			}
		})
		// Handle ask_user_resolved broadcasts (answered/cancelled/rewound/
		// cleared from any client): drop the disk cache so a resolved prompt
		// cannot be restored later, and reconcile an open stale panel.
		app.client.Subscribe(protocol.EventPattern{Type: "ask_user_resolved"}, func(env protocol.EventEnvelope) {
			handleAskUserResolvedBroadcast(cliCh, env)
		})
		// Register progress handler via Subscribe for streaming progress
		app.client.Subscribe(protocol.EventPattern{Type: "progress"}, func(env protocol.EventEnvelope) {
			var p protocol.ProgressEvent
			if err := json.Unmarshal(env.Payload, &p); err != nil {
				return
			}
			cliCh.SendProgress("cli:"+cliCfg.ChatID, &p)
		})
		// Register inject_user handler via Subscribe for bg task notifications
		app.client.Subscribe(protocol.EventPattern{Type: "inject_user"}, func(env protocol.EventEnvelope) {
			var ev protocol.InjectUserEvent
			if err := json.Unmarshal(env.Payload, &ev); err != nil {
				return
			}
			cliCh.InjectUserMessage(ev.ChatID, ev.Content)
		})
		// Inject bg task callbacks via RPC (unified local/remote path)
		// Closures read bgSessionKey dynamically via cliCh.BgSessionKey()
		// so they always use the current session's key after session switches.
		cliCh.SetBgTaskRemoteCallbacks(
			"cli:"+cliCfg.ChatID,
			func() int { return app.client.GetBgTaskCount(cliCh.BgSessionKey()) },
			func() []*cli.BgTask {
				tasks, _ := app.client.ListBgTasks(cliCh.BgSessionKey())
				if tasks == nil {
					return nil
				}
				result := make([]*cli.BgTask, len(tasks))
				for i, t := range tasks {
					result[i] = &cli.BgTask{
						ID:       t.ID,
						Command:  t.Command,
						Status:   cli.BgTaskStatus(t.Status),
						Output:   t.Output,
						ExitCode: t.ExitCode,
						Error:    t.Error,
					}
					if sa, err := time.Parse(time.RFC3339, t.StartedAt); err == nil {
						result[i].StartedAt = sa
					}
					if t.FinishedAt != "" {
						if fa, err := time.Parse(time.RFC3339, t.FinishedAt); err == nil {
							result[i].FinishedAt = &fa
						}
					}
				}
				return result
			},
			func(taskID string) error { return app.client.KillBgTask(taskID) },
			func() { app.client.CleanupCompletedBgTasks(cliCh.BgSessionKey()) },
		)
	}

	// Wire AI-Native TUI callback (both local and remote modes)
	if app.client != nil {
		tuiCtrl := func(action string, params map[string]string) (map[string]string, error) {
			return cliCh.SendTUIControl(action, params)
		}
		app.client.SetTUIControlHandler(tuiCtrl)
	}

	// NOTE: Theme/layout is applied after backend.Start() below (lines ~1767).
	// Do NOT call backend.GetSettings before Start() — channelTransport
	// requires serve() goroutine to be running for RPC calls.

	// Channel callbacks are wired through the Backend interface above.

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start backend: remote mode has retry with progress display;
	// local mode (channelTransport) connects instantly.
	if err := app.client.Start(ctx); err != nil {
		if app.client.IsRemote() {
			// Retry loop for remote connections
			const maxRetries = 5
			fmt.Fprintf(os.Stderr, "\n  Connecting to remote server %s ...\n", app.cfg.CLI.ServerURL)
			var connectErr error
			for attempt := 0; attempt < maxRetries; attempt++ {
				connectErr = app.client.Start(ctx)
				if connectErr == nil {
					fmt.Fprintln(os.Stderr, "  Connected.")
					break
				}
				delay := time.Duration(1<<uint(attempt)) * time.Second
				if attempt < maxRetries-1 {
					fmt.Fprintf(os.Stderr, "  Connection failed: %v\n  Retrying in %vs (%d/%d)...\n", connectErr, delay, attempt+1, maxRetries)
					select {
					case <-ctx.Done():
						fmt.Fprintln(os.Stderr, "\n  Cancelled.")
						app.Close()
						return
					case <-time.After(delay):
					}
				}
			}
			if connectErr != nil {
				fmt.Fprintf(os.Stderr, "\n  %s\n  Could not connect to server after %d attempts. Please check:\n    1. Server is running (xbot-cli serve)\n    2. Port matches in config (%s)\n    3. Token is correct\n  %s\n\n",
					red("ERROR: "+connectErr.Error()),
					maxRetries,
					config.ConfigFilePath(),
					red("Exiting."))
				app.Close()
				return
			}
		} else {
			fmt.Fprintf(os.Stderr, "Failed to start backend: %v\n", err)
			app.Close()
			return
		}
	}
	// NOTE: No disp.Run() — InitServer starts the dispatcher goroutine internally.

	// ── Post-Start initialization (unified for all modes) ─────────────
	// Both local and remote modes run the same initialization.
	// Only a few items are remote-specific (reconnect, conn_state).
	app.startCommandCatalogRefresh(30 * time.Second)

	if strings.TrimSpace(os.Getenv("XBOT_SHELL_DEFAULT_TIMEOUT")) == "" {
		_ = os.Setenv("XBOT_SHELL_DEFAULT_TIMEOUT", "180")
	}

	// Seed thinking_mode (config.json / --thinking-mode flag) into user_settings
	// so the agent loop's userThinkingMode() uses it. Fresh DB has empty
	// user_settings → without this, GLM-5.2 loses reasoning_effort:max.
	seedThinkingModeToSettings(app)

	// sessionStateHandler and ChatRenameFn are now handled internally by Agent.
	// No external injection needed — Agent uses its own channelFinder + multiSession.DB().

	// Refine firstRun: config.json check passed, but DB may already have a subscription.
	// Must be after backend.Start() because channelTransport requires the serve()
	// goroutine to be running for RPC calls (GetDefaultSubscription goes through Call).
	if firstRun && app.client != nil {
		if sub, err := app.client.GetDefaultSubscription(cliSenderID); err == nil && sub != nil && sub.APIKey != "" {
			app.cfg.CLISetupCompleted = true
			if err := saveCLIConfig(app.cfg); err != nil {
				log.Warnf("Failed to persist cli_setup_completed after detecting DB subscription: %v", err)
			}
		}
	}

	// Apply layout from local config.json FIRST (instant, no RPC).
	layoutVals := map[string]string{}
	for _, k := range []string{"sidebar_width", "sidebar_enabled", "sidebar_position", "chat_max_width", "chat_center", "layout_mode"} {
		if v := configLayoutValue(k); v != "" {
			layoutVals[k] = v
		}
	}
	if len(layoutVals) > 0 {
		cliCh.ApplyInitialLayout(layoutVals)
	}
	// Refresh from server when WS is ready (or from local agent immediately)
	if vals, err := app.client.GetSettings("cli", "cli_user"); err == nil {
		if t, ok := vals["theme"]; ok && t != "" {
			cli.ApplyTheme(t)
		}
		cliCh.ApplyInitialLayout(vals)
	}

	chatID := initialChatID

	// Auto-set CWD: sync the CLI's actual cwd so the agent uses the
	// correct directory. Both local and remote modes need this — local mode's
	// cfg.Agent.WorkDir defaults to "." (process root), and sessions may have
	// a stale persisted CWD from a previous run.
	if cwd, err := os.Getwd(); err == nil {
		if err := app.client.SetCWD("cli", chatID, cwd); err != nil {
			log.WithError(err).WithField("chat_id", chatID).Warn("Failed to sync CWD")
		} else {
			log.WithFields(log.Fields{
				"cwd":     cwd,
				"chat_id": chatID,
			}).Info("Synced CLI CWD")
		}
	}

	// Import session history (bench mode: --import-session [+ --ephemeral]).
	// Runs before BindChat so the TUI restores the imported history.
	if flagImportFile != "" {
		if n, err := doImportSession(app, flagImportFile, "cli", chatID); err != nil {
			log.WithError(err).Fatal("Failed to import session")
		} else {
			log.WithField("imported", n).Info("Imported session history")
		}
	}

	// BindChat: subscribe to events for the initial chatID.
	if err := app.client.BindChat(chatID); err != nil {
		log.WithError(err).Warn("Failed to bind initial chat")
	}

	// Plugin widgets: subscribe to push events for widget zone content.
	remoteCache := cli.NewRemotePluginCache(chatID, func(method string, params any) (json.RawMessage, error) {
		return app.client.CallRPC(method, params)
	})
	cliCh.SetRemotePluginCache(remoteCache)
	pluginWidgetSyncFn = cliCh.SyncPluginWidgetChatID
	app.client.Subscribe(protocol.EventPattern{Type: "plugin_widget"}, func(env protocol.EventEnvelope) {
		var ev protocol.PluginWidgetEvent
		if err := json.Unmarshal(env.Payload, &ev); err != nil {
			return
		}
		pushChatID := strings.TrimPrefix(ev.ChatID, "cli:")
		curChatID := strings.TrimPrefix(cliCh.CurrentChatID(), "cli:")
		if pushChatID != "" && curChatID != "" && pushChatID != curChatID {
			return // ignore pushes for other sessions
		}
		remoteCache.UpdateZones(ev.Zones)
	})
	remoteCache.Refresh()

	// Initial restore: load history + active progress + todos atomically.
	clipanic.Go("main.RestoreActiveProgress", func() {
		progress := app.client.GetActiveProgress("cli", chatID, protocol.FetchAll()) // initial restore: full history
		todos := app.client.GetTodos("cli", chatID)
		pendingAskUser := app.client.GetPendingAskUser("cli", chatID)
		if progress != nil {
			log.WithFields(log.Fields{
				"chatID":    chatID,
				"phase":     progress.Phase,
				"iteration": progress.Iteration,
				"histLen":   len(progress.IterationHistory),
			}).Info("RestoreActiveProgress: restoring progress snapshot")
		} else {
			log.WithField("chatID", chatID).Info("RestoreActiveProgress: no active progress")
		}
		history, err := app.client.GetHistory("cli", chatID)
		if err != nil {
			log.WithError(err).Warn("RestoreActiveProgress: failed to load history")
			return
		}
		cliCh.RestoreSession(history, progress, todos, pendingAskUser)
	})

	// Remote-only connection state handling. RemoteTransport owns route restore
	// and replay, so this layer must not re-bind the startup chat after a switch.
	if app.client.IsRemote() {
		// Connection state change handler for header bar indicator.
		app.client.Subscribe(protocol.EventPattern{Type: "conn_state"}, func(env protocol.EventEnvelope) {
			var ev protocol.ConnStateEvent
			if err := json.Unmarshal(env.Payload, &ev); err != nil {
				return
			}
			cliCh.SetConnState(ev.State)
		})
	}

	// Session state handler: busy/idle + SubAgent lifecycle events.
	app.client.Subscribe(protocol.EventPattern{Type: "session"}, func(env protocol.EventEnvelope) {
		var ev protocol.SessionEvent
		if err := json.Unmarshal(env.Payload, &ev); err != nil {
			return
		}
		cliCh.SendSessionState(ev)
	})

	// ── Session cache (all modes) ───────────────────────────────────
	// refreshAgentCache reads sessions/subagents from Backend and updates the
	// cache used by SessionsList and AgentCount/AgentList.
	refreshAgentCache = func() {
		if app.client == nil {
			return
		}
		allSubAgents := app.client.ListInteractiveSessions("cli", "")
		subsByChatID := make(map[string][]agent.InteractiveSessionInfo)
		for _, s := range allSubAgents {
			subsByChatID[s.ChatID] = append(subsByChatID[s.ChatID], s)
		}
		tenantMap := map[string]string{}
		if tenants, err := app.client.ListTenants(); err == nil {
			for _, t := range tenants {
				if t.Channel == "agent" || t.Label == "" {
					continue
				}
				tenantMap[t.ChatID] = t.Label
			}
		}
		var sessionEntries []cli.SessionPanelEntry
		seen := make(map[string]bool)
		for _, s := range cli.ListLocalDirSessions(absWorkDir) {
			mainBusy := app.client.IsProcessing("cli", s.ID)
			sessLabel := s.Label
			if sessLabel == "default" {
				sessLabel = "默认会话"
			}
			if dbLabel, ok := tenantMap[s.ID]; ok && dbLabel != "" {
				sessLabel = dbLabel
			}
			sessionEntries = append(sessionEntries, cli.SessionPanelEntry{
				ID: s.ID, Type: "main", Channel: "cli",
				Label: sessLabel, Active: s.ID == absWorkDir, Busy: mainBusy,
			})
			for _, sub := range subsByChatID[s.ID] {
				agentKey := sub.Role + ":" + sub.Instance
				if seen[agentKey] {
					continue
				}
				seen[agentKey] = true
				sessionEntries = append(sessionEntries, cli.SessionPanelEntry{
					ID:   fmt.Sprintf("agent:%s/%s", sub.Role, sub.Instance),
					Type: "agent", Channel: "cli", Role: sub.Role, Instance: sub.Instance,
					ParentID: s.ID, Running: sub.Running, Busy: sub.Running, MessageHint: sub.Preview,
				})
			}
		}
		agentEntries := make([]cli.AgentPanelEntry, 0, len(allSubAgents))
		for _, s := range allSubAgents {
			agentEntries = append(agentEntries, cli.AgentPanelEntry{
				Role: s.Role, Instance: s.Instance, Running: s.Running,
				Background: s.Background, Task: s.Task, Preview: s.Preview,
			})
		}
		app.agentCacheMu.Lock()
		app.agentCacheCount = len(allSubAgents)
		app.agentCacheList = agentEntries
		app.sessionsCacheList = sessionEntries
		app.agentCacheMu.Unlock()
	}
	refreshAgentCache()
	clipanic.Go("main.RefreshAgentCache", func() {
		ticker := time.NewTicker(30 * time.Second) // Safety-net poll; primary path is SessionEvent push
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				refreshAgentCache()
			}
		}
	})

	// Initial values cache population (event-driven from now on, no polling).
	// Cache is refreshed on: settings panel save, subscription switch, config tool set.
	if app.client != nil {
		app.refreshRemoteValuesCache("")
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	clipanic.Go("main.signalHandler", func() {
		<-sigCh
		log.Info("Received shutdown signal, shutting down...")
		// Stop backend first (closes WS, unblocks pending RPCs)
		if app.client != nil {
			app.client.Stop()
		}
		// Wait for pending saves with timeout (avoid blocking forever on hung RPC)
		done := make(chan struct{})
		clipanic.Go("main.signalHandler.WaitSaves", func() {
			saveWg.Wait()
			close(done)
		})
		select {
		case <-done:
			log.Info("All saves complete")
		case <-time.After(2 * time.Second):
			log.Warn("Timeout waiting for pending saves, forcing shutdown")
		}
		cancel()
		// Quit BubbleTea program so cliCh.Start() returns
		cliCh.Stop()
	})

	// Runner Bridge: inject LLM client, model list and provider for runner use (unified path)
	cliCh.SetRunnerLLM(app.llmClient, app.client.ListModels(), app.cfg.LLM.Provider)

	// Multi-subscription support (unified for both local and remote modes)
	cliCh.SetSubscriptionManager(newBackendSubscriptionManager(app.client))
	cliCh.SetLLMSubscriber(newBackendLLMSubscriber(app.client))

	// --share flag: auto-connect as runner after TUI starts
	if flagShare != "" {
		shareURL := flagShare
		shareToken := flagToken
		shareWorkspace := flagWorkspace
		if shareWorkspace == "" {
			shareWorkspace = app.workDir
		}
		if err := cliCh.StartWithRunner(shareURL, shareToken, shareWorkspace); err != nil {
			log.WithError(err).Error("CLI channel error")
			app.Close()
			return
		}
	} else {
		if err := cliCh.Start(); err != nil {
			log.WithError(err).Error("CLI channel error")
			app.Close()
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Adapters: bridge config/types to CLI interfaces
// ---------------------------------------------------------------------------

// backendSubscriptionManager / backendLLMSubscriber defined below (~line 2190).

// syncLLMFromActiveSub derives cfg.LLM.* from the active config subscription.
// Used as fallback when no DB subscriptions exist (first-run / config-only path).
func syncLLMFromActiveSub(cfg *config.Config) {
	for _, sc := range cfg.Subscriptions {
		if sc.Active {
			cfg.LLM.Provider = sc.Provider
			cfg.LLM.BaseURL = sc.BaseURL
			cfg.LLM.APIKey = sc.APIKey
			cfg.LLM.Model = ""
			cfg.LLM.MaxOutputTokens = sc.MaxOutputTokens
			cfg.LLM.ThinkingMode = sc.ThinkingMode
			return
		}
	}
}

// red wraps text in ANSI red for terminal error output.
func red(s string) string {
	return "\033[0;31m" + s + "\033[0m"
}

// seedThinkingModeToSettings writes cfg.LLM.ThinkingMode (from config.json or
// --thinking-mode flag) into user_settings so the agent loop's
// userThinkingMode() picks it up.
//
// WHY direct DB write: the set_user_thinking_mode RPC resolves the canonical
// user and stores the row with sender_id=<userID> (e.g. "user-1"), while the
// agent loop's getSetting() queries by raw sender_id ("cli_user"). On a fresh
// bench DB the raw row is missing → thinking_mode="" → GLM-5.2 loses
// reasoning_effort:max (Terminal-Bench resolve 55% vs 80%). Writing the raw
// "cli_user" row (in addition to the canonical one) makes the read path work.
func seedThinkingModeToSettings(app *cliApp) {
	if app == nil || app.cfg == nil {
		return
	}
	tm := app.cfg.LLM.ThinkingMode
	if tm == "" || tm == "auto" {
		return
	}
	// Canonical write (user_id row) — AGENTS.md: settings bound to canonical user.
	if app.client != nil {
		if err := app.client.SetUserThinkingMode(cliSenderID, tm); err != nil {
			log.WithError(err).Warn("Failed to seed thinking_mode (canonical)")
		}
		// Also set the LLMFactory default thinking mode — ResolveLLM falls back
		// to defaultThinkingMode when a fresh DB has no sub/model binding
		// (tenants/user_default_model empty, ensureSessionModel no-op).
		// Without this the fallback path returns thinking="" even though
		// user_settings has the value.
		if err := app.client.SetDefaultThinkingMode(tm); err != nil {
			log.WithError(err).Warn("Failed to seed default thinking_mode")
		}
	}
	// Direct write of the raw "cli_user" row the agent loop reads.
	dbPath := config.DBFilePath()
	if dbPath == "" || dbPath == ":memory:" {
		log.Warn("seed thinking_mode: no disk DB path, skipping raw row (ephemeral)")
		return
	}
	db, err := storage.OpenSQLite(dbPath)
	if err != nil {
		log.WithError(err).Warn("seed thinking_mode: open db failed")
		return
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Conn().Exec(`INSERT INTO user_settings (channel, sender_id, key, value, updated_at)
		VALUES ('cli','cli_user','thinking_mode',?,?)
		ON CONFLICT(channel, sender_id, key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
		tm, time.Now().Unix()); err != nil {
		log.WithError(err).Warn("seed thinking_mode: write user_settings failed")
		return
	}
	log.WithField("thinking_mode", tm).Info("Seeded thinking_mode to user_settings (cli_user row)")
}

// executeNonInteractive 非交互模式：单次执行 prompt 并输出到 stdout。
// importFile 非空时，先从该文件导入会话历史（配合 --ephemeral 不落盘，
// 用于 bench：加载既定上下文后跑单轮 prompt）。
// exportAfter 非空时，任务完成后自动把会话历史导出到该文件（bench 跑完
// 直接拿历史，无需重跑导出命令；ephemeral 内存 DB 在进程内导出即可）。
type nonInteractiveOpts struct {
	Prompt               string
	ServerURL            string
	Token                string
	ForceLocal           bool
	WorkspaceOverride    string
	ResumeChatID         string
	MaxContextTokens     int
	MaxOutputTokens      int
	Ephemeral            bool
	ImportFile           string
	ExportAfter          string
	ExportRL             string
	ThinkingModeOverride string
	ModelOverride        string
	OutputFormat         HeadlessOutputFormat
	Goal                 bool
}

// shouldPrintCLIVersionBanner suppresses the stdout banner in machine-readable,
// headless (`-p`/`--output-format`), protocol (`acp`/`mcp`), `setup`, or piped
// stdin invocations so JSON/JSON-RPC stdout is never corrupted.
func shouldPrintCLIVersionBanner(args []string, stdinIsTTY bool) bool {
	if !stdinIsTTY {
		return false
	}
	if len(args) > 0 {
		switch args[0] {
		case "setup", "acp", "mcp", "install", "uninstall", "upgrade":
			return false
		}
	}
	for _, a := range args {
		if a == "-p" || a == "--prompt" || a == "--prompt-file" || a == "--output-format" ||
			strings.HasPrefix(a, "-p=") || strings.HasPrefix(a, "--prompt=") ||
			strings.HasPrefix(a, "--prompt-file=") || strings.HasPrefix(a, "--output-format=") {
			return false
		}
	}
	return true
}

// expandEqualsFlags splits `--flag=value` into `["--flag", "value"]` while
// leaving positional arguments and `--` terminators intact.
func expandEqualsFlags(args []string) []string {
	out := make([]string, 0, len(args))
	for i, a := range args {
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		if strings.HasPrefix(a, "-") {
			if eq := strings.IndexByte(a, '='); eq > 1 {
				out = append(out, a[:eq], a[eq+1:])
				continue
			}
		}
		out = append(out, a)
	}
	return out
}

func executeNonInteractiveWithOpts(opts nonInteractiveOpts) int {
	prompt := opts.Prompt
	maxContextTokens := opts.MaxContextTokens
	maxOutputTokens := opts.MaxOutputTokens
	ephemeral := opts.Ephemeral
	importFile := opts.ImportFile
	exportAfter := opts.ExportAfter
	exportRL := opts.ExportRL
	thinkingModeOverride := opts.ThinkingModeOverride
	modelOverride := opts.ModelOverride
	outFmt := opts.OutputFormat

	app := newCLIApp(opts.ServerURL, opts.Token, opts.ForceLocal, maxContextTokens, maxOutputTokens, ephemeral, thinkingModeOverride, modelOverride)
	defer app.Close()

	// 2026-12-04：`--export-rl` 在 -p 模式下靠 XBOT_RL_DUMP 落盘（iteration snapshot
	// 是唯一持有逐 token logprob 的地方），跑完再包装成 GRPO 格式。
	// 旧实现走 LatestIterationSnapshots（只认 SubAgent 的 oneshot-* 会话），
	// 在 -p 模式下必然为空 ⇒ --export-rl 永远失败，故改为本条单数据源路径。
	if exportRL != "" {
		rlDump := exportRL + ".dump"
		if err := removeRLDumpFiles(rlDump); err != nil {
			fmt.Fprintf(os.Stderr, "export_rl: 清理旧 dump 失败: %v\n", err)
			return 1
		}
		if err := os.Setenv("XBOT_RL_DUMP", rlDump); err != nil {
			fmt.Fprintf(os.Stderr, "export_rl: 设置 XBOT_RL_DUMP 失败: %v\n", err)
			return 1
		}
		defer func() { _ = removeRLDumpFiles(rlDump) }()
	}

	workDir := app.workDir
	if strings.TrimSpace(opts.WorkspaceOverride) != "" {
		workDir = strings.TrimSpace(opts.WorkspaceOverride)
	}
	absWorkDir, _ := filepath.Abs(workDir)
	if strings.TrimSpace(opts.ResumeChatID) != "" {
		absWorkDir = strings.TrimSpace(opts.ResumeChatID)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := app.client.Start(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "client start failed: %v\n", err)
		return 1
	}

	if strings.TrimSpace(os.Getenv("XBOT_SHELL_DEFAULT_TIMEOUT")) == "" {
		_ = os.Setenv("XBOT_SHELL_DEFAULT_TIMEOUT", "180")
	}

	// Seed thinking_mode (config.json / --thinking-mode flag) into user_settings
	// so the agent loop's userThinkingMode() uses it. Fresh DB has empty
	// user_settings → without this, GLM-5.2 loses reasoning_effort:max.
	seedThinkingModeToSettings(app)

	// Import session history before sending the prompt (bench mode).
	if importFile != "" {
		n, err := doImportSession(app, importFile, "cli", absWorkDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "import_session failed: %v\n", err)
			return 1
		}
		fmt.Fprintf(os.Stderr, "Imported %d messages from %s\n", n, importFile)
	}

	// Subscribe to outbound (and progress in stream-json mode) events to print to stdout
	done := make(chan struct{})
	var once sync.Once
	hw := newHeadlessWriter(os.Stdout, outFmt, absWorkDir, app.cfg.LLM.Model)
	hw.EmitInit()
	if outFmt == OutputFormatStreamJSON {
		app.client.Subscribe(protocol.EventPattern{Type: "progress"}, func(env protocol.EventEnvelope) {
			hw.EmitProgress(env.Payload)
		})
	}
	var bgWaitOnce sync.Once
	var llmErrMu sync.Mutex
	var llmErr string
	app.client.Subscribe(protocol.EventPattern{Type: "outbound"}, func(env protocol.EventEnvelope) {
		var ev protocol.OutboundEvent
		if err := json.Unmarshal(env.Payload, &ev); err != nil {
			return
		}
		if ev.IsPartial {
			return
		}
		if (ev.Channel != "" && ev.Channel != "cli") || (ev.ChatID != "" && ev.ChatID != absWorkDir) {
			return
		}
		llmErrMu.Lock()
		llmErr = detectOutboundLLMError(ev.Content)
		llmErrMu.Unlock()
		hw.EmitOutbound(ev.Content)
		// Do not exit prematurely while background SubAgents are still running
		// or queued to wake the parent session (SubAgent runs in background by default).
		// Background Shell daemons (e.g. QEMU, dev servers, worker processes) are
		// deliberately NOT awaited here — they are cleaned up on exit so headless
		// runs never hang until container timeout after emitting the final answer.
		if app.localAg != nil && app.localAg.HasActiveSubAgents("cli", absWorkDir) {
			bgWaitOnce.Do(func() {
				go func() {
					ticker := time.NewTicker(200 * time.Millisecond)
					defer ticker.Stop()
					idleTicks := 0
					for {
						select {
						case <-done:
							return
						case <-ctx.Done():
							return
						case <-ticker.C:
							if app.localAg.HasActiveSubAgents("cli", absWorkDir) || app.localAg.IsSessionBusy("cli", absWorkDir) {
								idleTicks = 0
							} else {
								idleTicks++
								if idleTicks >= 5 { // 1s settle grace after all background subagents & parent turns finish
									once.Do(func() { close(done) })
									return
								}
							}
						}
					}
				}()
			})
			return
		}
		// Complete (non-partial) outbound message with no active background work signals done.
		once.Do(func() { close(done) })
	})

	// Activate goal mode directly when --goal is set (avoids slash-command
	// parsing edge cases when the task prompt itself contains `--verify`).
	if opts.Goal && app.localAg != nil {
		app.localAg.SetActiveGoal("cli", absWorkDir, prompt)
	}

	// Send message through unified RPC path (same as interactive mode)
	if err := app.client.SendInbound("cli", absWorkDir, prompt, "cli_user", "CLI User", "p2p", nil); err != nil {
		hw.EmitResult(false, false, err.Error())
		fmt.Fprintf(os.Stderr, "send inbound failed: %v\n", err)
		return 1
	}

	// Graceful shutdown: on SIGINT/SIGTERM (bench timeout), export the session
	// — including the in-flight iteration's partial stream content — before
	// exiting. The export MUST happen BEFORE cancel()/exit so lastProgressSnapshot
	// (which holds the in-flight stream content) is still available; it is deleted
	// at turn end (chatProcessLoop) once the Run is cancelled.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	interrupted := false
	fatalErr := ""
	select {
	case <-done:
		llmErrMu.Lock()
		fatalErr = llmErr
		llmErrMu.Unlock()
		if fatalErr != "" {
			hw.EmitResult(false, false, fatalErr)
			fmt.Fprintf(os.Stderr, "LLM fatal error: %s\n", fatalErr)
		} else {
			hw.EmitResult(true, false, "")
		}
	case <-sigCh:
		interrupted = true
		hw.EmitResult(false, true, "interrupted")
		fmt.Fprintln(os.Stderr, "\nInterrupted — exporting partial result...")
	}

	// Auto-export session history after the task completes (or on interrupt).
	// Runs while the in-memory DB is still alive — no need to re-run a
	// separate export command.
	if exportAfter != "" {
		if err := doExportSession(app, exportAfter, "cli", absWorkDir); err != nil {
			fmt.Fprintf(os.Stderr, "export_session failed: %v\n", err)
			return 1
		}
		fmt.Fprintf(os.Stderr, "Exported session history to %s\n", exportAfter)
	}

	// 2026-12-02：RL/GRPO 数据导出（含逐 token logprob）。
	// 2026-12-04 修复：改为从 XBOT_RL_DUMP 落盘的 dump 包装（-p 模式无 oneshot 会话）。
	// 同样在内存 DB / agent 状态还活着时执行。
	if exportRL != "" {
		if err := doExportRL(app, exportRL, "cli", absWorkDir); err != nil {
			fmt.Fprintf(os.Stderr, "export_rl failed: %v\n", err)
			if !interrupted {
				return 1
			}
		} else {
			fmt.Fprintf(os.Stderr, "Exported RL data to %s\n", exportRL)
		}
	}

	// Terminate any remaining background Shell tasks (e.g. QEMU, dev servers,
	// auto-promoted commands) so child processes cannot hold stdout/stderr pipes
	// open after non-interactive exit.
	if app.localAg != nil {
		app.localAg.CleanupSessionBgTasks("cli", absWorkDir)
	}

	if interrupted {
		return 130
	}
	if fatalErr != "" {
		return 1
	}
	return 0
}

// detectOutboundLLMError inspects a final outbound reply for engine-emitted
// fatal LLM / context errors so non-interactive (-p) callers (e.g. Harbor)
// receive ok=false and a non-zero exit code instead of silently marking
// infrastructure failures as normal task completions.
func detectOutboundLLMError(content string) string {
	for _, marker := range []string{
		"⚠️ LLM 调用失败",
		"❌ LLM 服务调用失败",
		"⚠️ Context window exceeded",
		"All attempts fail:",
		"connection reset by peer",
	} {
		if idx := strings.Index(content, marker); idx >= 0 {
			msg := strings.TrimSpace(content[idx:])
			if nl := strings.IndexByte(msg, '\n'); nl >= 0 {
				msg = strings.TrimSpace(msg[:nl])
			}
			return msg
		}
	}
	return ""
}

// doImportSession reads a portable session JSON file and imports its messages
// into the given session. Returns the number of messages imported.
func doImportSession(app *cliApp, file, channel, chatID string) (int, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return 0, fmt.Errorf("read import file %s: %w", file, err)
	}
	var session protocol.ExportedSession
	if err := json.Unmarshal(data, &session); err != nil {
		return 0, fmt.Errorf("parse session JSON %s: %w", file, err)
	}
	if len(session.Messages) == 0 && len(session.Records) == 0 {
		return 0, fmt.Errorf("session file %s has no messages", file)
	}
	n, err := app.client.ImportSession(channel, chatID, &session)
	if err != nil {
		return 0, fmt.Errorf("import session: %w", err)
	}
	return n, nil
}

// writeSessionJSON streams the session as indented JSON into w.
//
// ⚠️ 为什么不用 json.Encoder（2026-12-04 实测）：Go 的 json.Encoder.Encode 内部
// 仍然是 `e.marshal(v)` 把整个值序列化成 []byte 再一次性 Write
// （$GOROOT/src/encoding/json/stream.go），8MB 会话实测分配 59.3MB，
// 比 json.MarshalIndent 的 46.6MB 还多 —— 它根本不是流式的。
//
// 这里手写外层结构，只对「单条 message / record / iteration」做 Marshal
// （单条几 KB~几 MB），因此峰值只取决于**单条最大消息**，与会话总长度无关。
// 实测：tykvkgm 的 4.50GB（bytes.growSlice 3GB）在这一步消失。
// 输出与 json.MarshalIndent(s, "", "  ") 逐字节相同（由
// TestWriteSessionJSONMatchesMarshalIndent 锁死，含末尾换行）。
func writeSessionJSON(w io.Writer, s *protocol.ExportedSession) error {
	bw := bufio.NewWriterSize(w, 64<<10)
	if err := writeSessionBody(bw, s); err != nil {
		return err
	}
	if err := bw.WriteByte('\n'); err != nil {
		return err
	}
	return bw.Flush()
}

// writeSessionBody 按 protocol.ExportedSession 的 struct 字段顺序手写 JSON，
// 大数组逐条 Marshal 后流式写出。
func writeSessionBody(bw *bufio.Writer, s *protocol.ExportedSession) error {
	// wrote 记录是否已输出过字段，用于决定逗号（不能靠字段名判断，
	// 因为大量字段带 omitempty）。
	wrote := false
	if err := bw.WriteByte('{'); err != nil {
		return err
	}

	// field 写出一个标量/对象字段。json.MarshalIndent 的 prefix="  " 让
	// 多行值（嵌套对象）的后续行带上与外层一致的两空格缩进。
	field := func(name string, v any) error {
		b, err := json.MarshalIndent(v, "  ", "  ")
		if err != nil {
			return fmt.Errorf("marshal %s: %w", name, err)
		}
		if wrote {
			if err := bw.WriteByte(','); err != nil {
				return err
			}
		}
		wrote = true
		if _, err := bw.WriteString("\n  \"" + name + "\": "); err != nil {
			return err
		}
		_, err = bw.Write(b)
		return err
	}

	// array 逐条 Marshal 后写出，避免把整个数组拼成一份。
	array := func(name string, n int, at func(int) any) error {
		if wrote {
			if err := bw.WriteByte(','); err != nil {
				return err
			}
		}
		wrote = true
		if _, err := bw.WriteString("\n  \"" + name + "\": ["); err != nil {
			return err
		}
		for i := 0; i < n; i++ {
			if i > 0 {
				if err := bw.WriteByte(','); err != nil {
					return err
				}
			}
			b, err := json.MarshalIndent(at(i), "    ", "  ")
			if err != nil {
				return fmt.Errorf("marshal %s[%d]: %w", name, i, err)
			}
			if _, err := bw.WriteString("\n    "); err != nil {
				return err
			}
			if _, err := bw.Write(b); err != nil {
				return err
			}
		}
		if n > 0 {
			if _, err := bw.WriteString("\n  "); err != nil {
				return err
			}
		}
		_, err := bw.WriteString("]")
		return err
	}

	// 字段顺序与 struct 定义保持一致（id/model/system_instructions/messages/
	// usage/created_at/updated_at/records/iterations），保证逐字节等价。
	if err := field("id", s.ID); err != nil {
		return err
	}
	if s.Model != "" {
		if err := field("model", s.Model); err != nil {
			return err
		}
	}
	if s.SystemInstructions != "" {
		if err := field("system_instructions", s.SystemInstructions); err != nil {
			return err
		}
	}
	// messages 无 omitempty：nil 输出 null，非 nil 输出数组。
	if s.Messages == nil {
		if err := field("messages", nil); err != nil {
			return err
		}
	} else {
		if err := array("messages", len(s.Messages), func(i int) any { return s.Messages[i] }); err != nil {
			return err
		}
	}
	if s.Usage != nil {
		if err := field("usage", s.Usage); err != nil {
			return err
		}
	}
	// created_at / updated_at 虽然标了 omitempty，但 encoding/json 对 struct
	// （time.Time）的 omitempty 不生效 —— 零值仍会输出
	// `"0001-01-01T00:00:00Z"`（标准库只在 Go 1.24 的 `omitzero` 里改这个语义，
	// 而这两个字段用的是 omitempty）。因此这里无条件输出，与 MarshalIndent 一致。
	if err := field("created_at", s.CreatedAt); err != nil {
		return err
	}
	if err := field("updated_at", s.UpdatedAt); err != nil {
		return err
	}
	// records / iterations 带 omitempty：空时不输出。
	if len(s.Records) > 0 {
		if err := array("records", len(s.Records), func(i int) any { return s.Records[i] }); err != nil {
			return err
		}
	}
	if len(s.Iterations) > 0 {
		if err := array("iterations", len(s.Iterations), func(i int) any { return s.Iterations[i] }); err != nil {
			return err
		}
	}
	if wrote {
		if err := bw.WriteByte('\n'); err != nil {
			return err
		}
	}
	return bw.WriteByte('}')
}

// doExportSession exports the given session (complete history + active messages)
// to a portable JSON file.
func doExportSession(app *cliApp, file, channel, chatID string) error {
	// C（2026-12-04 OOM 修复）：导出前先把 GC 已回收但未归还 OS 的堆页还回去。
	// 实测 memstats（yjntftd 任务收尾时）：HeapAlloc 4.04GB / HeapIdle 3.36GB /
	// HeapReleased 仅 0.31GB ⇒ 约 3GB 已回收堆页仍挂在 anon-rss 上；
	// tykvkgm 更极端：HeapIdle 9.40GB / HeapReleased 0.61GB ⇒ 8.8GB 白占。
	// 导出本身又要新增 5~8GB 活对象（GetFullHistory + RPC 序列化），
	// 不先归还就会撞 cgroup 上限 —— 这正是 grpo-foodstuff2/3 那两批
	// `anon-rss:50133192kB` 被 OOM kill 的直接机制。
	debug.FreeOSMemory()

	session, err := app.client.ExportSession(channel, chatID)
	if err != nil {
		return fmt.Errorf("export session: %w", err)
	}
	// 2026-12-04：session.xbtp 的用途是"会话回放/人工排查"，不需要逐 token logprob
	// —— RL/GRPO 训练数据已经在 rl-trace*.jsonl 里（且内容完整）。
	// 历史消息（Records → Messages）可能仍带 TokenLogprobs，清掉避免写盘体积与内存翻倍。
	for i := range session.Messages {
		session.Messages[i].TokenLogprobs = nil
	}
	// A（2026-12-04 OOM 修复）：流式写盘，不再 Marshal 到内存（省 4.5GB）。
	f, err := os.Create(file)
	if err != nil {
		return fmt.Errorf("create export file %s: %w", file, err)
	}
	encErr := writeSessionJSON(f, session)
	closeErr := f.Close()
	if encErr != nil {
		return fmt.Errorf("marshal session: %w", encErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close export file %s: %w", file, closeErr)
	}
	// 导出完成后再次归还：RPC raw + struct 刚刚释放，即时还给 OS 而不是留在
	// HeapIdle 里抬着 anon-rss（调用方随后就退出，但这条路径也被 /export 与
	// --export-session 复用，长驻进程下同样受益）。
	debug.FreeOSMemory()
	return nil
}

// doExportRL exports RL/GRPO training data for the just-finished run.
//
// 2026-12-02 新增。
//
// 为什么不用 --export-after：
//
//	ExportedSession.Iterations 镜像自 iteration_history 表，而该表没有 token
//	logprob 列 —— 一旦落库就丢。**内存里的 IterationSnapshot 才有完整数据**。
//
// 输出格式（JSONL，一行一个 run）：
//
//	{
//	  "chat_id": "...",
//	  "model": "...",
//	  "created_at": "...",
//	  "iterations": [
//	    {"iteration":1, "content":"...", "reasoning":"...", "tools":"[...]",
//	     "tokens":123, "ttft_ms":2580, "total_ms":3127,
//	     "token_logprobs":[{"token":"We","bytes":[87,101],"logprob":-0.8147,
//	                        "top_logprobs":[{"token":"</think>","logprob":-0.69}]}, ...]}
//	  ],
//	  "reward": null,        // 由 verifier 回填（harbor 侧 0/1）
//	  "meta": {"task":"...", "groups":null}
//	}
//
// 训练侧约定：
//
//	· prompt = 该轮之前累积的 messages（用同一 tokenizer 重建）
//	· response = token_logprobs 的 token 序列（含 reasoning+content+tool_calls 的
//	  全部生成 token，按生成顺序）
//	· old_logprobs = token_logprobs[].logprob
//	· reward 由外部（harbor verifier）按 trial 回填，实现轨迹级优势归一化。
//
// buildRLExport 把 RL dump（每行一个 IterationSnapshot JSON，由 XBOT_RL_DUMP 产出）
// 包装成 GRPO 训练样本格式。
//
// 为什么改成从 dump 构造：`xbot-cli --local -p` 的执行路径是统一的 RPC/channel
// 调用（executeNonInteractive → app.client.SendInbound），**不会创建 oneshot-* 会话**；
// 而 oneshot-* 只存在于 SubAgent 路径（engine_wire.go）。因此旧实现
// （LatestIterationSnapshots）在 -p 模式下必然返回 false —— `--export-rl` 永远失败。
//
// dump 是 iteration snapshot 落盘的唯一位置（DB 的 iteration_history 没有
// token_logprobs 列），所以它是单一权威数据源。
func buildRLExport(chatID string, dump []byte) ([]byte, error) {
	var iterations []json.RawMessage
	skipped := 0
	for _, line := range strings.Split(string(dump), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !json.Valid([]byte(line)) {
			skipped++
			continue
		}
		iterations = append(iterations, json.RawMessage(line))
	}
	if len(iterations) == 0 {
		return nil, fmt.Errorf("rl dump 中没有任何有效 iteration（skipped=%d）", skipped)
	}

	// 统计 token_logprobs 总数（供训练侧核对覆盖率）
	// 同时兼容旧版 `token_logprobs` 数组格式与 2026-12-04 列式二进制 `token_ids_b64` / `logprobs_b64` 格式。
	totalLP := 0
	for _, raw := range iterations {
		var s struct {
			TokenLogprobs []json.RawMessage `json:"token_logprobs"`
			TokenIDsB64   string            `json:"token_ids_b64"`
			LogprobsB64   string            `json:"logprobs_b64"`
		}
		if err := json.Unmarshal(raw, &s); err == nil {
			switch {
			case len(s.TokenLogprobs) > 0:
				totalLP += len(s.TokenLogprobs)
			case s.TokenIDsB64 != "":
				if dec, dErr := base64.StdEncoding.DecodeString(s.TokenIDsB64); dErr == nil {
					totalLP += len(dec) / 4
				}
			case s.LogprobsB64 != "":
				if dec, dErr := base64.StdEncoding.DecodeString(s.LogprobsB64); dErr == nil {
					totalLP += len(dec) / 4
				}
			}
		}
	}

	rec := map[string]any{
		"chat_id":    chatID,
		"created_at": time.Now().UTC().Format(time.RFC3339),
		"iterations": iterations,
		"reward":     nil, // 由 verifier 回填
		"meta": map[string]any{
			"task":             chatID,
			"source":           "xbot-cli --export-rl",
			"iterations":       len(iterations),
			"token_logprobs_n": totalLP,
			"skipped_lines":    skipped,
		},
	}
	return json.Marshal(rec)
}

// rlDumpFiles returns all existing trace dump files matching basePath (the
// per-trace `<stem>-traceN<ext>` files written by agent/engine_run_tools.go,
// sorted by numeric trace index, plus legacy single-file basePath if present).
func rlDumpFiles(basePath string) []string {
	basePath = filepath.Clean(basePath)
	ext := filepath.Ext(basePath)
	stem := strings.TrimSuffix(basePath, ext)
	prefix := stem + "-trace"
	matches, _ := filepath.Glob(prefix + "*" + ext)
	type traceFile struct {
		idx  int
		path string
	}
	var traced []traceFile
	for _, p := range matches {
		numStr := strings.TrimSuffix(strings.TrimPrefix(p, prefix), ext)
		if idx, err := strconv.Atoi(numStr); err == nil && idx > 0 {
			traced = append(traced, traceFile{idx: idx, path: p})
		}
	}
	sort.Slice(traced, func(i, j int) bool { return traced[i].idx < traced[j].idx })
	var out []string
	if _, err := os.Stat(basePath); err == nil {
		out = append(out, basePath)
	}
	for _, tf := range traced {
		out = append(out, tf.path)
	}
	return out
}

func removeRLDumpFiles(basePath string) error {
	for _, p := range rlDumpFiles(basePath) {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func readRLDumpMerged(basePath string) ([]byte, error) {
	files := rlDumpFiles(basePath)
	if len(files) == 0 {
		return nil, fmt.Errorf("read rl dump %s: %w (XBOT_RL_DUMP 未生效？)", basePath, os.ErrNotExist)
	}
	var merged []byte
	for _, p := range files {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("read rl dump %s: %w", p, err)
		}
		merged = append(merged, data...)
		if len(merged) > 0 && merged[len(merged)-1] != '\n' {
			merged = append(merged, '\n')
		}
	}
	return merged, nil
}

func doExportRL(app *cliApp, file, channel, chatID string) error {
	_ = channel
	_ = app // dump 由 XBOT_RL_DUMP 落盘，无需从 agent 内存读取（见 buildRLExport 注释）
	dumpPath := file + ".dump"
	dump, err := readRLDumpMerged(dumpPath)
	if err != nil {
		return err
	}
	out, err := buildRLExport(chatID, dump)
	if err != nil {
		return err
	}
	if err := os.WriteFile(file, append(out, '\n'), 0o644); err != nil {
		return fmt.Errorf("write rl export %s: %w", file, err)
	}
	return nil
}

// setupLogger 配置日志（CLI 模式：仅文件输出，不干扰终端 TUI）。
// 日志写入全局 xbotHome/logs 目录。
func setupLogger(cfg config.LogConfig, xbotHome string) error {
	logDir := filepath.Join(xbotHome, "logs")
	return log.Setup(log.SetupConfig{
		Level:    cfg.Level,
		Format:   cfg.Format,
		LogDir:   logDir,
		MaxAge:   7,
		FileOnly: true,
		BaseName: "xbot-cli",
	})
}

// createLLM 根据配置创建 LLM 客户端（带重试、指数退避和随机抖动）。
func createLLM(cfg config.LLMConfig, vision config.VisionConfig, workDir string, retryCfg llm.RetryConfig) (llm.LLM, error) {
	var mm *llm.MultimodalConfig
	if vision.Enabled {
		var roots []string
		if workDir != "" {
			roots = append(roots, workDir)
		}
		hintProvider := "openai"
		switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
		case "anthropic":
			hintProvider = "anthropic"
		case "google", "gemini":
			hintProvider = "google"
		}
		mm = &llm.MultimodalConfig{
			VisionEnabled: true,
			VisionDetail:  vision.Detail,
			ImageResolver: serverapp.NewImageResolver(nil, config.XbotHome(), roots...),
			ProviderHint: &llm.MediaProviderHint{
				Provider: hintProvider,
				BaseURL:  cfg.BaseURL,
				APIKey:   cfg.APIKey,
			},
		}
	}
	modelsLoadErrCb := func(err error) {
		select {
		case cli.ModelsLoadErrorCh() <- err:
		default:
		}
	}
	var inner llm.LLM
	switch cfg.Provider {
	case "openai":
		inner = llm.NewOpenAILLM(llm.OpenAIConfig{
			BaseURL:           cfg.BaseURL,
			APIKey:            cfg.APIKey,
			DefaultModel:      cfg.Model,
			MaxTokens:         cfg.MaxOutputTokens,
			OnModelsLoadError: modelsLoadErrCb,
			Multimodal:        mm,
		})
	case "anthropic":
		inner = llm.NewAnthropicLLM(llm.AnthropicConfig{
			BaseURL:      cfg.BaseURL,
			APIKey:       cfg.APIKey,
			DefaultModel: cfg.Model,
			MaxTokens:    cfg.MaxOutputTokens,
			Multimodal:   mm,
		})
	default:
		// All other providers (custom, openrouter, ollama, azure, google, deepseek, etc.)
		// use OpenAI-compatible API — same as LLMFactory.createClient.
		inner = llm.NewOpenAILLM(llm.OpenAIConfig{
			BaseURL:           cfg.BaseURL,
			APIKey:            cfg.APIKey,
			DefaultModel:      cfg.Model,
			MaxTokens:         cfg.MaxOutputTokens,
			OnModelsLoadError: modelsLoadErrCb,
			Multimodal:        mm,
		})
	}
	return llm.NewRetryLLM(inner, retryCfg), nil
}

// ---------------------------------------------------------------------------
// Backend adapters — implement CLI interfaces via Backend RPC
// ---------------------------------------------------------------------------

// backendSettingsService implements cli.SettingsService via Backend RPC.
type backendSettingsService struct {
	client *agent.Client
}

func newBackendSettingsService(client *agent.Client) *backendSettingsService {
	return &backendSettingsService{client: client}
}

func (s *backendSettingsService) GetSettings(namespace, senderID string) (map[string]string, error) {
	return s.client.GetSettings(namespace, senderID)
}

func (s *backendSettingsService) SetSetting(namespace, senderID, key, value string) error {
	return s.client.SetSetting(namespace, senderID, key, value)
}

// backendModelLister implements cli.ModelLister via Backend RPC.
type backendModelLister struct {
	client *agent.Client
}

func newBackendModelLister(client *agent.Client) *backendModelLister {
	return &backendModelLister{client: client}
}

func (l *backendModelLister) ListModels() []string {
	return l.client.ListModels()
}

func (l *backendModelLister) ListAllModels() []string {
	return l.client.ListAllModels()
}

func (l *backendModelLister) ListAllModelEntries() []protocol.ModelEntry {
	return l.client.ListAllModelEntries()
}

func (l *backendModelLister) RefreshModelEntries() []protocol.ModelEntry {
	return l.client.RefreshModelEntries()
}

// backendSubscriptionManager implements cli.SubscriptionManager via Backend interface.
// Works identically for both local (localTransport → DB) and remote (WS RPC → server DB) modes.
type backendSubscriptionManager struct {
	client *agent.Client
}

func newBackendSubscriptionManager(client *agent.Client) *backendSubscriptionManager {
	return &backendSubscriptionManager{client: client}
}

func (m *backendSubscriptionManager) List(senderID string) ([]channel.Subscription, error) {
	if senderID == "" {
		senderID = cliSenderID
	}
	return m.client.ListSubscriptions(senderID)
}

func (m *backendSubscriptionManager) GetDefault(senderID string) (*channel.Subscription, error) {
	if senderID == "" {
		senderID = cliSenderID
	}
	return m.client.GetDefaultSubscription(senderID)
}

func (m *backendSubscriptionManager) Add(sub *channel.Subscription) error {
	return m.client.AddSubscription(cliSenderID, *sub)
}

func (m *backendSubscriptionManager) Remove(id string) error {
	return m.client.RemoveSubscription(id)
}

func (m *backendSubscriptionManager) SetDefault(id, chatID string) error {
	return m.client.SetDefaultSubscription(id, chatID)
}

func (m *backendSubscriptionManager) SetModel(id, model string) error {
	return m.client.SetSubscriptionModel(id, model)
}

func (m *backendSubscriptionManager) Rename(id, name string) error {
	return m.client.RenameSubscription(id, name)
}

func (m *backendSubscriptionManager) Update(id string, sub *channel.Subscription) error {
	return m.client.UpdateSubscription(id, *sub)
}

func (m *backendSubscriptionManager) UpdatePerModelConfig(id, model string, pmc channel.PerModelConfig) error {
	return m.client.UpdatePerModelConfig(id, model, pmc)
}

func (m *backendSubscriptionManager) SetModelEnabled(id, model string, enabled bool) error {
	return m.client.SetModelEnabled(id, model, enabled)
}

func (m *backendSubscriptionManager) RemoveModel(id, model string) error {
	return m.client.RemoveModel(id, model)
}

func (m *backendSubscriptionManager) UpsertModel(id, model string, maxContext, maxOutput int, apiType, thinkingMode string) error {
	return m.client.UpsertModel(id, model, maxContext, maxOutput, apiType, thinkingMode)
}

func (m *backendSubscriptionManager) SetSubscriptionEnabled(id string, enabled bool) error {
	return m.client.SetSubscriptionEnabled(id, enabled)
}

func (m *backendSubscriptionManager) GetSessionSubscription(senderID, channelName, chatID string) (string, string, error) {
	return m.client.GetSessionSubscription(senderID, channelName, chatID)
}

// backendLLMSubscriber implements cli.LLMSubscriber via Backend interface.
// Works identically for both local and remote modes.
type backendLLMSubscriber struct {
	client *agent.Client
}

func newBackendLLMSubscriber(client *agent.Client) *backendLLMSubscriber {
	return &backendLLMSubscriber{client: client}
}

func (s *backendLLMSubscriber) SwitchSubscription(senderID string, sub *channel.Subscription, chatID string) error {
	if sub == nil {
		return nil
	}
	return s.client.SetDefaultSubscription(sub.ID, chatID)
}

// SelectModel switches to a specific (subscription, model) pair, used by the
// model picker when the row carries an owning SubID. This pins the exact
// subscription the user picked — necessary now that the picker lists the
// same model name once per subscription that serves it.
func (s *backendLLMSubscriber) SelectModel(senderID, channelName, subID, model, chatID string) error {
	if senderID == "" {
		senderID = cliSenderID
	}
	return s.client.SelectModel(senderID, channelName, subID, model, chatID)
}

func (s *backendLLMSubscriber) GetDefaultModelPair() (string, string) {
	return s.client.GetDefaultModelPair()
}
