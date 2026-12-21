package channel

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"

	"xbot/config"
	"xbot/tools"
)

// ThinkingModeChannel is the canonical channel under which the global
// thinking_mode user setting is stored. The CLI settings panel and the Ctrl+M
// toggle both write here, and ResolveLLM reads here regardless of the actual
// call channel — making thinking a single per-user value across all surfaces
// (CLI, Feishu, Web). Defined in the channel package (not agent) to avoid an
// import cycle: both agent and channel/cli need it, and channel/cli cannot
// import agent.
const ThinkingModeChannel = "cli"

// MaxConcurrencyChannel is the canonical channel under which the global
// max_concurrency user setting is stored — exactly like ThinkingModeChannel.
//
// The knob is ONE per-user value shown in the Web LLM console ("Max concurrent
// sessions") and in the CLI settings panel. Historically the value was written
// under whichever channel happened to be calling (CLI → "cli", Web → "web") and
// read back with the caller's channel, so a Web session read NO row and silently
// fell back to llm.DefaultLLMConcurrency (5) while the panel displayed 100+ —
// "set 100 concurrency, still stalls at 4-5 subagents". Every read/write now
// goes through this constant.
const MaxConcurrencyChannel = "cli"

// SettingMaxConcurrency is the canonical key of the single concurrency knob
// (max concurrent LLM calls and concurrent session turns). There is exactly one
// such key — `subagent_max_concurrency` was a duplicate and has been removed.
const SettingMaxConcurrency = "max_concurrency"

// TavilyKeyChannel is the canonical channel under which `tavily_api_key` is
// stored. The web search key is ONE per-operator value shared by every channel:
// a key saved from the Web settings tab must be visible to CLI/Feishu sessions
// and vice versa. Storing it under the caller's channel (web/cli/feishu) made
// the value invisible to all other channels — the exact failure mode documented
// for max_concurrency (see MaxConcurrencyChannel).
const TavilyKeyChannel = "cli"

// CanonicalChannelForSetting returns the fixed storage channel for settings
// whose value is shared across channels. An empty return means the setting is
// stored under the caller's channel (the historical behaviour).
//
// Both read (agent.ConfigGet → WebSearchTool) and write paths must route
// through this function: a key written to one channel and read from another is
// a silent no-op.
func CanonicalChannelForSetting(key string) string {
	switch key {
	case "search_provider", "searxng_url", "exa_api_key", "brave_api_key",
		"serper_api_key", "bocha_api_key", "tavily_api_key":
		return TavilyKeyChannel
	}
	return ""
}

// IsSensitiveSettingKey reports whether the key is marked Sensitive in
// AllSettingDefs (credentials, API keys). API responses must mask these values
// with MaskedSettingValue instead of returning the secret to a browser.
func IsSensitiveSettingKey(key string) bool {
	def, ok := GetSettingDef(key)
	if !ok {
		return false
	}
	return def.Sensitive
}

// MaskedSettingValue is the placeholder returned in place of a configured
// sensitive setting. It is intentionally NOT a valid credential: write paths
// must treat this exact value (or any value containing "****") as "unchanged".
const MaskedSettingValue = "***"

// IsMaskedSettingValue reports whether v is the masked placeholder sent by the
// settings API. Callers must never persist it over the real credential.
func IsMaskedSettingValue(v string) bool {
	return v == MaskedSettingValue || strings.Contains(v, "****")
}

// MaskConfigItemValue hides a sensitive setting's value from AI-facing config
// listings. The model may learn that a key is configured, never its contents.
func MaskConfigItemValue(sensitive bool, value string) string {
	if sensitive && value != "" {
		return MaskedSettingValue
	}
	return value
}

// SettingScope defines where a setting's value is stored and persisted.
type SettingScope int

const (
	ScopeGlobal       SettingScope = iota // Shared across all users, persisted in config.json
	ScopeUser                             // Per-user preference, persisted in user_settings DB
	ScopeSubscription                     // Per-subscription LLM field, persisted in user_llm_subscriptions DB
	ScopeAction                           // UI action trigger, not persisted
)

// ConfigSource defines where a setting's value is actually stored, independent of scope.
// Used by config tool to automatically read/write from the correct backend.
type ConfigSource int

const (
	SourceUserDB     ConfigSource = iota // user_settings table (user-scoped)
	SourceConfigJSON                     // config.json top-level key
	SourceLLMConfig                      // config.json nested under "llm" key (subscription fields)
)

// ConfigPermission defines the AI accessibility level for a setting.
type ConfigPermission string

const (
	PermTransient  ConfigPermission = "transient"  // Layer 0: AI free to modify, no confirmation
	PermPersistent ConfigPermission = "persistent" // Layer 2: AI can modify with approval
	PermManual     ConfigPermission = "manual"     // Layer 3: AI cannot modify, manual only
)

// SettingDef defines a single setting key — its scope, AI permission level, and whether it needs runtime application.
// This is the SINGLE source of truth for all setting keys in the system.
//
// To add a new setting:
//  1. Add a SettingDef entry to AllSettingDefs below
//  2. Add a handler to serverapp/setting_handlers.go (if Runtime=true)
//  3. Add a handler to cmd/xbot-cli/setting_handlers.go (if Runtime=true)
//  4. That's it — all scope maps and key lists are auto-derived.
type SettingDef struct {
	Key        string           // Unique string key used in UI, DB, and RPC
	Scope      SettingScope     // Where this setting's value lives
	Runtime    bool             // If true, requires runtime apply handler (config + backend side-effect)
	Permission ConfigPermission // AI accessibility level (transient/persistent/manual)
	Sensitive  bool             // If true, value is masked in AI context and write is blocked

	// AI-native metadata — used by config tool's "list" action to help AI understand settings.
	// Optional; zero values work for backward compat. New settings should fill these.
	AIDescription string       // Human-readable description for AI (e.g. "Controls the TUI color theme")
	ValidValues   string       // Allowed values hint (e.g. "ocean|default|pastel", "20-100")
	DefaultValue  string       // Default when not configured (for AI context, not enforced)
	Source        ConfigSource // Where the value is stored (user_settings / config.json / llm config)
}

// AllSettingDefs is the single registry of all known setting keys.
// Every other scope map, runtime key list, and known-key check is derived from this.
var AllSettingDefs = []SettingDef{
	// ── LLM Subscription config (nested under "llm" in config.json) ──
	{Key: "llm_provider", Scope: ScopeSubscription, Source: SourceLLMConfig, Permission: PermManual, AIDescription: "LLM provider (only openai and anthropic are supported)", ValidValues: "openai|anthropic", DefaultValue: "openai"},
	{Key: "llm_api_key", Scope: ScopeSubscription, Source: SourceLLMConfig, Permission: PermManual, Sensitive: true, AIDescription: "API key for the LLM provider (masked)", ValidValues: "any valid API key starting with sk-"},
	{Key: "llm_base_url", Scope: ScopeSubscription, Source: SourceLLMConfig, Permission: PermManual, AIDescription: "Custom API base URL (leave empty for default)", ValidValues: "empty or valid HTTPS URL"},
	{Key: "llm_model", Scope: ScopeSubscription, Source: SourceLLMConfig, Permission: PermManual, AIDescription: "Model name to use (provider-specific)", ValidValues: "provider-specific model ID"},
	{Key: "max_output_tokens", Scope: ScopeSubscription, Source: SourceLLMConfig, Permission: PermPersistent, AIDescription: "Maximum tokens per response", ValidValues: "1-131072", DefaultValue: "4096"},
	// thinking_mode is a GLOBAL user setting (one toggle for all subscriptions/
	// models), surfaced as a Ctrl+M hotkey + status-bar indicator on the main
	// chat dialog and as a Select in /settings. Per-model overrides still exist
	// in subscription_models but are not user-editable. It is NOT subscription-
	// scoped anymore ("订阅是订阅，模型是模型").
	{Key: "thinking_mode", Scope: ScopeUser, Source: SourceUserDB, Permission: PermPersistent, AIDescription: "Set thinking/reasoning effort (global)", ValidValues: "|think|think-max|disabled|enabled", DefaultValue: ""},
	{Key: "api_type", Scope: ScopeSubscription, Source: SourceLLMConfig, Permission: PermPersistent, AIDescription: "OpenAI API endpoint type: chat_completions or responses", ValidValues: "chat_completions|responses", DefaultValue: "chat_completions"},

	// ── Model tier settings (user_settings DB, consumed by agent tier resolver) ──
	// Stored under the "cli" channel. Values use "subID|model" format. Not Runtime
	// (no.ApplyConfig/ApplyAgent handler needed — the agent reads them lazily via
	// getSetting at SubAgent invocation time).
	{Key: "tier_vanguard", Scope: ScopeUser, Source: SourceUserDB, Permission: PermPersistent, AIDescription: "Model used for SubAgent vanguard tier (cross-subscription)", ValidValues: "subID|model or plain model name", DefaultValue: ""},
	{Key: "tier_balance", Scope: ScopeUser, Source: SourceUserDB, Permission: PermPersistent, AIDescription: "Model used for SubAgent balance tier (cross-subscription)", ValidValues: "subID|model or plain model name", DefaultValue: ""},
	{Key: "tier_swift", Scope: ScopeUser, Source: SourceUserDB, Permission: PermPersistent, AIDescription: "Model used for SubAgent swift tier (cross-subscription)", ValidValues: "subID|model or plain model name", DefaultValue: ""},

	// ── User-scoped settings (user_settings DB) ──
	{Key: "enable_stream", Scope: ScopeUser, Source: SourceUserDB, Permission: PermTransient, AIDescription: "Show LLM output token-by-token", ValidValues: "true|false", DefaultValue: "true"},
	{Key: "enable_masking", Scope: ScopeUser, Source: SourceUserDB, Permission: PermPersistent, AIDescription: "Hide old tool results behind 📂 markers", ValidValues: "true|false", DefaultValue: "true"},

	// ── Global-scoped settings (config.json top-level) ──
	{Key: "sandbox_mode", Scope: ScopeGlobal, Source: SourceConfigJSON, Runtime: true, Permission: PermPersistent, AIDescription: "Execution sandbox type", ValidValues: "none|docker|remote", DefaultValue: "none"},
	{Key: "compression_threshold", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermPersistent, AIDescription: "Token count at which context compression triggers", ValidValues: "any positive integer", DefaultValue: "0"},
	{Key: "memory_provider", Scope: ScopeGlobal, Source: SourceConfigJSON, Runtime: true, Permission: PermPersistent, AIDescription: "Memory backend for agent state persistence (none = no memory tools or prompts)", ValidValues: "xbot|flat|letta|none", DefaultValue: "xbot"},
	{Key: "search_provider", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermPersistent, AIDescription: "Preferred WebSearch backend ('auto' uses zero-key Exa Free / Bing / DDG + configured providers)", ValidValues: "auto|searxng|exa|brave|serper|bocha|tavily|bing|ddg", DefaultValue: "auto"},
	{Key: "searxng_url", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermManual, AIDescription: "Base URL for self-hosted SearXNG JSON search instance (e.g. http://127.0.0.1:8888)", ValidValues: "http(s) URL"},
	{Key: "exa_api_key", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermManual, Sensitive: true, AIDescription: "Optional API key for Exa web search (lifts anonymous free-tier rate limit)", ValidValues: "Exa API key"},
	{Key: "brave_api_key", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermManual, Sensitive: true, AIDescription: "Optional API key for Brave Search API", ValidValues: "Brave API key"},
	{Key: "serper_api_key", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermManual, Sensitive: true, AIDescription: "Optional API key for Serper.dev (Google SERP JSON API)", ValidValues: "Serper API key"},
	{Key: "bocha_api_key", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermManual, Sensitive: true, AIDescription: "Optional API key for Bocha AI Chinese web search", ValidValues: "Bocha API key"},
	{Key: "tavily_api_key", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermManual, Sensitive: true, AIDescription: "Optional legacy API key for Tavily web search (per-user, falls back to config.json)", ValidValues: "any valid Tavily API key"},
	{Key: "default_user", Scope: ScopeGlobal, Source: SourceConfigJSON, Permission: PermPersistent, AIDescription: "Default username for new sessions", ValidValues: "any valid username"},
	{Key: "privileged_user", Scope: ScopeGlobal, Source: SourceConfigJSON, Permission: PermManual, AIDescription: "Username with full admin access", ValidValues: "any valid username"},

	// ── User-scoped settings (config.json top-level, UI only) ──
	{Key: "theme", Scope: ScopeUser, Source: SourceConfigJSON, Permission: PermTransient, AIDescription: "TUI color theme", ValidValues: "theme name (see palette)", DefaultValue: "default"},

	// Layout configuration
	{Key: "layout_mode", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermTransient, AIDescription: "Chat layout density", ValidValues: "default|compact|wide", DefaultValue: "default"},
	{Key: "sidebar_enabled", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermTransient, AIDescription: "Show or hide sidebar", ValidValues: "true|false", DefaultValue: "true"},
	{Key: "sidebar_width", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermTransient, AIDescription: "Sidebar width in columns", ValidValues: "15-60", DefaultValue: "30"},
	{Key: "sidebar_position", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermTransient, AIDescription: "Sidebar position", ValidValues: "left|right", DefaultValue: "left"},
	{Key: "sidebar_sections", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermTransient, AIDescription: "Sections shown in sidebar", ValidValues: "comma-separated: agents,history"},
	{Key: "chat_max_width", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermTransient, AIDescription: "Max chat width in columns", ValidValues: "0-200", DefaultValue: "0"},
	{Key: "chat_center", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermTransient, AIDescription: "Center chat area", ValidValues: "true|false", DefaultValue: "false"},

	// ── Agent behavior ──
	// allow_self_compact registers the compact_context tool so the agent can
	// trigger a context compression itself (agent-initiated compaction). The
	// runtime handler (SettingHandlerRegistry) registers/unregisters the tool
	// live; saveServerConfig persists the value to config.json so the startup
	// registration path (server_core.go) survives restarts.
	{Key: "allow_self_compact", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermPersistent, AIDescription: "Let the agent call compact_context to compress its own context on demand (in addition to the threshold-driven auto compression)", ValidValues: "true|false", DefaultValue: "false"},

	{Key: "language", Scope: ScopeUser, Source: SourceUserDB, Permission: PermTransient, AIDescription: "UI language", ValidValues: "zh|en|ja", DefaultValue: "zh"},
	{Key: "context_mode", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermPersistent, AIDescription: "Context handling: auto or manual", ValidValues: "auto|manual", DefaultValue: "auto"},
	{Key: "max_concurrency", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermPersistent, AIDescription: "Max parallel LLM calls", ValidValues: "1-100", DefaultValue: "5"},
	// max_context_tokens is per-model (stored in PerModelConfigs), not per-subscription.
	// Its read/write entry point is GetUserMaxContext/SetUserMaxContext (ResolveActiveSubModel
	// → PerModelConfigs), NOT the subscription-scoped subFieldValue/setSubFieldValue path.
	// Removed from AllSettingDefs to prevent config tool from routing it to the wrong layer.
	{Key: "enable_auto_compress", Scope: ScopeUser, Source: SourceUserDB, Runtime: true, Permission: PermPersistent, AIDescription: "Legacy alias for context_mode=auto (deprecated)", ValidValues: "true|false"},
	{Key: "runner_server", Scope: ScopeUser, Source: SourceUserDB, Permission: PermPersistent, AIDescription: "Remote sandbox server address", ValidValues: "host:port or URL"},
	{Key: "runner_token", Scope: ScopeUser, Source: SourceUserDB, Permission: PermManual, Sensitive: true, AIDescription: "Auth token for remote runner (masked)", ValidValues: "any valid token"},
	{Key: "runner_workspace", Scope: ScopeUser, Source: SourceUserDB, Permission: PermPersistent, AIDescription: "Workspace dir on remote runner", ValidValues: "any valid path"},

	// ── Action keys (UI triggers) ──
	{Key: "subscription_manage", Scope: ScopeAction, AIDescription: "Open subscription management panel"},
	{Key: "runner_panel", Scope: ScopeAction, AIDescription: "Open remote runner config panel"},
	{Key: "danger_zone", Scope: ScopeAction, AIDescription: "Open danger zone panel"},

	// ── Session name (per-chat rename) ──
	{Key: "session_name", Scope: ScopeUser, Source: SourceUserDB, Permission: PermTransient, AIDescription: "重命名当前会话的名称（仅影响当前 chatID）", ValidValues: "1-64 字符，支持中英文数字连字符", DefaultValue: ""},
}

// init-time derived indexes — built once, used everywhere.
var (
	allSettingDefsMap map[string]SettingDef
	scopeIndex        map[SettingScope]map[string]struct{}
)

func init() {
	allSettingDefsMap = make(map[string]SettingDef, len(AllSettingDefs))
	scopeIndex = make(map[SettingScope]map[string]struct{})
	for _, s := range AllSettingDefs {
		allSettingDefsMap[s.Key] = s
		if scopeIndex[s.Scope] == nil {
			scopeIndex[s.Scope] = make(map[string]struct{})
		}
		scopeIndex[s.Scope][s.Key] = struct{}{}
	}
}

// GetSettingDef returns the SettingDef for a key, or (SettingDef{}, false) if unknown.
func GetSettingDef(key string) (SettingDef, bool) {
	d, ok := allSettingDefsMap[key]
	return d, ok
}

// GetSettingDefaultValue returns the DefaultValue for a key from AllSettingDefs.
// Returns "" for unknown keys or keys with no default.
func GetSettingDefaultValue(key string) string {
	if d, ok := allSettingDefsMap[key]; ok {
		return d.DefaultValue
	}
	return ""
}

// IsUserDBSetting returns true if the key's Source is SourceUserDB
// (stored in user_settings table, readable via settingsSvc).
func IsUserDBSetting(key string) bool {
	if d, ok := allSettingDefsMap[key]; ok {
		return d.Source == SourceUserDB
	}
	return false
}

// SettingScopeOf returns the scope of a setting key. Returns ("unknown") for unrecognized keys.
func SettingScopeOf(key string) string {
	if d, ok := allSettingDefsMap[key]; ok {
		switch d.Scope {
		case ScopeUser:
			return "user"
		case ScopeGlobal:
			return "global"
		case ScopeSubscription:
			return "subscription"
		case ScopeAction:
			return "action"
		}
	}
	return "unknown"
}

// CLIRuntimeSettingKeys lists all setting keys that require runtime application
// beyond DB persistence. Both serverapp and cmd/xbot-cli use this list to verify
// every runtime-affecting key has a handler registered.
//
// Derived from AllSettingDefs — do not edit manually.
var CLIRuntimeSettingKeys []string

func init() {
	for _, d := range AllSettingDefs {
		if d.Runtime {
			CLIRuntimeSettingKeys = append(CLIRuntimeSettingKeys, d.Key)
		}
	}
}

// IsUserScopedSettingKey returns true if the key has ScopeUser.
func IsUserScopedSettingKey(key string) bool {
	_, ok := scopeIndex[ScopeUser][key]
	return ok
}

// IsKnownNonRuntimeKey returns true for keys that don't need runtime handling
// (UI-only, persistence-only, action keys, or registered keys with Runtime=false).
// Keys NOT registered in AllSettingDefs are treated as known non-runtime.
// Keys registered with Runtime=false also don't need a handler.
// Both CLI and Server use this to avoid warning logs for known harmless keys.
func IsKnownNonRuntimeKey(key string) bool {
	d, ok := allSettingDefsMap[key]
	if !ok {
		return true // Not in defs at all — known harmless (UI-only, action, etc.)
	}
	// In defs but Runtime=false — doesn't need runtime handling (DB persistence only)
	return !d.Runtime
}

// IsGlobalScopedSettingKey returns true if the key has ScopeGlobal.
func IsGlobalScopedSettingKey(key string) bool {
	_, ok := scopeIndex[ScopeGlobal][key]
	return ok
}

// IsSubscriptionScopedSettingKey returns true if the key has ScopeSubscription.
func IsSubscriptionScopedSettingKey(key string) bool {
	_, ok := scopeIndex[ScopeSubscription][key]
	return ok
}

// IsActionSettingKey returns true if the key has ScopeAction.
func IsActionSettingKey(key string) bool {
	_, ok := scopeIndex[ScopeAction][key]
	return ok
}

// AllConfigItemsForAI returns user-facing settings with AI metadata for the config tool's "list" action.
// Each SettingDef's Source field tells the system where to read CurrentVal from.
// Adding a new setting is ONE line in AllSettingDefs — zero compatibility logic.
func AllConfigItemsForAI() []tools.ConfigListItem {
	result := make([]tools.ConfigListItem, 0, len(AllSettingDefs))
	for _, d := range AllSettingDefs {
		if d.Scope == ScopeAction {
			continue
		}
		scope := "user"
		switch d.Scope {
		case ScopeGlobal:
			scope = "global"
		case ScopeSubscription:
			scope = "subscription"
		}
		perm := string(d.Permission)
		if perm == "" {
			perm = string(PermPersistent)
		}
		result = append(result, tools.ConfigListItem{
			Key:         d.Key,
			Description: d.AIDescription,
			Permission:  perm,
			Scope:       scope,
			ValidValues: d.ValidValues,
			DefaultVal:  d.DefaultValue,
			Sensitive:   d.Sensitive,
			CurrentVal:  MaskConfigItemValue(d.Sensitive, ConfigValueBySource(d.Key, d.Source)),
			Source:      sourceName(d.Source),
		})
	}
	return result
}

// ConfigValueBySource reads a setting's current value from the storage backend
// indicated by the Source field. No special cases, no manual mapping.
func ConfigValueBySource(key string, source ConfigSource) string {
	raw, err := os.ReadFile(config.ConfigFilePath())
	if err != nil {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	switch source {
	case SourceConfigJSON:
		if v := stringVal(m[key]); v != "" {
			return v
		}
		return ""
	case SourceLLMConfig:
		name := strings.TrimPrefix(key, "llm_")
		if llm, ok := m["llm"]; ok {
			if llmMap, ok := llm.(map[string]any); ok {
				return stringVal(llmMap[name])
			}
		}
		return ""
	default:
		return ""
	}
}

func stringVal(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case float64:
		return strconv.Itoa(int(val))
	case bool:
		return strconv.FormatBool(val)
	}
	return ""
}

func sourceName(s ConfigSource) string {
	switch s {
	case SourceUserDB:
		return "user_db"
	case SourceConfigJSON:
		return "config_json"
	case SourceLLMConfig:
		return "llm_config"
	default:
		return "user_db"
	}
}
