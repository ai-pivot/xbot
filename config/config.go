package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"xbot/protocol"

	"github.com/joho/godotenv"
)

func init() {
	loadEnvFiles()
}

// loadEnvFiles loads environment variables from trusted .env locations only:
//  1. Explicit XBOT_ENV_FILE if set.
//  2. $XBOT_HOME/.env (e.g. ~/.xbot/.env).
//  3. CWD .env ONLY when XBOT_LOAD_CWD_ENV=1|true is explicitly opted in.
//
// Loading .env unconditionally from CWD would let an untrusted git repository
// hijack SANDBOX_MODE, ADMIN_TOKEN, PROMPT_FILE, LLM_BASE_URL, etc. whenever
// a user runs xbot inside that directory.
func loadEnvFiles() {
	if explicit := strings.TrimSpace(os.Getenv("XBOT_ENV_FILE")); explicit != "" {
		if err := godotenv.Load(explicit); err != nil {
			slog.Debug("failed to load explicit XBOT_ENV_FILE", "path", explicit, "error", err)
		}
	}
	if home := XbotHome(); home != "" {
		homeEnv := filepath.Join(home, ".env")
		if err := godotenv.Load(homeEnv); err != nil && !os.IsNotExist(err) {
			slog.Debug("failed to load xbot home .env", "path", homeEnv, "error", err)
		}
	}
	if optIn := strings.ToLower(strings.TrimSpace(os.Getenv("XBOT_LOAD_CWD_ENV"))); optIn == "1" || optIn == "true" {
		if err := godotenv.Load(".env"); err != nil && !os.IsNotExist(err) {
			slog.Debug("failed to load cwd .env", "error", err)
		}
	}
}

// Duration is like time.Duration but serializes to human-readable strings in JSON
// (e.g. "30m0s" instead of 1800000000000). It accepts both string and number
// formats when deserializing for backward compatibility with old config files.
type Duration time.Duration

// DefaultMaxContextTokens is the default context window size (200k tokens)
// used when no per-model or subscription override is configured.
const DefaultMaxContextTokens = 200_000

// DefaultMaxOutputTokens is the default max output tokens (32k) for LLM responses.
const DefaultMaxOutputTokens = 32_768

// Duration constants for use in config defaults and comparisons.
const (
	Nanosecond  Duration = 1
	Microsecond          = 1000 * Nanosecond
	Millisecond          = 1000 * Microsecond
	Second               = 1000 * Millisecond
	Minute               = 60 * Second
	Hour                 = 60 * Minute
)

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// UnmarshalJSON implements json.Unmarshaler. Accepts both human-readable strings
// ("30m", "1h30m") and legacy nanosecond numbers (1800000000000).
func (d *Duration) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		dur, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("invalid duration %q: %w", s, err)
		}
		*d = Duration(dur)
		return nil
	}
	var ns int64
	if err := json.Unmarshal(b, &ns); err != nil {
		return fmt.Errorf("duration must be a string like \"30m\" or a number (nanoseconds)")
	}
	*d = Duration(ns)
	return nil
}

// OAuthConfig OAuth 配置
type OAuthConfig struct {
	Enable  bool   `json:"enable"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
	BaseURL string `json:"base_url"`
}

// SandboxConfig 沙箱配置
type SandboxConfig struct {
	Mode        string   `json:"mode"`
	RemoteMode  string   `json:"remote_mode"`
	IdleTimeout Duration `json:"idle_timeout"`
	WSPort      int      `json:"ws_port"`
	AuthToken   string   `json:"auth_token"`
	PublicURL   string   `json:"public_url"`
}

// VisionConfig 是**全局视觉开关**（多模态图片输入）。
//
// 优先级：DB 的 per-model vision 仍然有效；两者任一为真即启用。
type VisionConfig struct {
	Enabled bool `json:"enabled"`
	// Detail 是 OpenAI image_url.detail 提示："low" | "high" | ""（自动）。
	Detail string `json:"detail,omitempty"`
	// MaxImages Deprecated: rolling image eviction removed to preserve KV cache.
	MaxImages int `json:"max_images,omitempty"`
}

// EmbeddingConfig Embedding 配置
type EmbeddingConfig struct {
	Provider  string `json:"provider"`
	BaseURL   string `json:"base_url"`
	APIKey    string `json:"api_key"`
	Model     string `json:"model"`
	MaxTokens int    `json:"max_tokens"`
}

// StartupNotifyConfig 启动通知配置
type StartupNotifyConfig struct {
	Channel string `json:"channel"`
	ChatID  string `json:"chat_id"`
}

// AdminConfig 管理员配置
type AdminConfig struct {
	ChatID string `json:"chat_id"`
	Token  string `json:"token"`
}

// OSSConfig 对象存储配置
type OSSConfig struct {
	Provider       string `json:"provider"`
	QiniuAccessKey string `json:"qiniu_access_key"`
	QiniuSecretKey string `json:"qiniu_secret_key"`
	QiniuBucket    string `json:"qiniu_bucket"`
	QiniuDomain    string `json:"qiniu_domain"`
	QiniuRegion    string `json:"qiniu_region"`
	S3AccessKey    string `json:"s3_access_key"`
	S3SecretKey    string `json:"s3_secret_key"`
	S3Bucket       string `json:"s3_bucket"`
	S3Region       string `json:"s3_region"`
	S3Endpoint     string `json:"s3_endpoint"`
	S3UsePathStyle bool   `json:"s3_use_path_style"`
	S3Domain       string `json:"s3_domain"`
}

// EventWebhookConfig 事件 Webhook 配置
type EventWebhookConfig struct {
	Enable      bool   `json:"enable"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	BaseURL     string `json:"base_url"`
	MaxBodySize int64  `json:"max_body_size"`
	RateLimit   int    `json:"rate_limit"` // max requests per minute per trigger
}

// WebConfig Web 渠道配置
type WebConfig struct {
	Enable           bool   `json:"enable"`
	Host             string `json:"host"`
	Port             int    `json:"port"`
	StaticDir        string `json:"static_dir"`
	UploadDir        string `json:"upload_dir"`
	PersonaIsolation bool   `json:"persona_isolation"`
	// InviteOnly disables self-registration. DEFAULTS TO TRUE (secure default):
	// web login = operator (v63 single-operator semantics — isAdminSender
	// returns true for the web channel), so an open registration endpoint
	// would hand operator rights to ANYONE who can reach the port. nil (field
	// absent in config.json) = invite-only; an explicit `false` opts back into
	// open registration.
	InviteOnly *bool `json:"invite_only,omitempty"`
	// PreviewOrigins allowlists Vercel/other external frontends that may ask
	// this backend for a short-lived preview grant (see docs/vercel-preview.md).
	// Empty (default) = preview authorization disabled. Each entry is an exact
	// origin, or one single-label HTTPS pattern such as
	// https://xbot-preview-*-<team>.vercel.app. XBOT_PREVIEW_ORIGINS
	// (comma-separated) replaces this list when set; set it empty to disable.
	PreviewOrigins []string `json:"preview_origins,omitempty"`
}

// IsInviteOnly reports whether web self-registration is disabled. nil (unset)
// means TRUE — the secure default (see the field comment). Explicit false
// re-enables open registration.
func (w WebConfig) IsInviteOnly() bool {
	if w.InviteOnly == nil {
		return true
	}
	return *w.InviteOnly
}

// PushConfig 统一推送层配置。事件语义（ask_user / turn_done）与投递通道解耦，
// 每个通道一个 Provider；新增通道 = 新增一个 *XConfig + 一个 Provider 实现。
type PushConfig struct {
	Enable         bool `json:"enable"`
	IncludePreview bool `json:"include_preview"`
	// Providers are enabled individually; a nil pointer means "configured but
	// disabled" (the zero value of the nested Enable field also disables it).
	FCM     *FCMConfig        `json:"fcm,omitempty"`
	APNs    *APNsConfig       `json:"apns,omitempty"`
	WebPush *WebPushConfig    `json:"webpush,omitempty"`
	Feishu  *FeishuPushConfig `json:"feishu,omitempty"`
}

// FCMConfig is the Android provider (FCM HTTP v1).
type FCMConfig struct {
	Enable    bool   `json:"enable"`
	ProjectID string `json:"project_id"`
	// CredentialsFile points at the Firebase service-account JSON. It is a
	// SECRET: read it at startup, never log it, never persist it in the DB.
	CredentialsFile string `json:"credentials_file"`
	// Mode selects the FCM message shape: "data" (default; the app renders the
	// notification itself) or "notification" (the OS renders it; more reliable
	// on aggressive OEMs, but the app cannot customise/suppress it).
	Mode string `json:"mode"`
}

// APNsConfig is the iOS provider (APNs HTTP/2). Reserved for future use.
type APNsConfig struct {
	Enable  bool   `json:"enable"`
	KeyFile string `json:"key_file"` // .p8 (secret)
	KeyID   string `json:"key_id"`
	TeamID  string `json:"team_id"`
	Topic   string `json:"topic"` // bundle id
	Env     string `json:"env"`   // production | sandbox
}

// WebPushConfig is the browser provider (VAPID + aes128gcm).
type WebPushConfig struct {
	Enable       bool   `json:"enable"`
	VAPIDPublic  string `json:"vapid_public"`
	VAPIDPrivate string `json:"vapid_private"` // secret
	Subject      string `json:"subject"`       // mailto:...
	// EndpointAllowlist limits which push-service hosts the server will POST
	// to (SSRF guard: the endpoint comes from the browser).
	EndpointAllowlist []string `json:"endpoint_allowlist"`
}

// FeishuPushConfig is the IM provider. It reuses feishu.app_id/app_secret and
// the existing Feishu client; reserved for a later phase.
type FeishuPushConfig struct {
	Enable bool `json:"enable"`
}

// Config 应用配置
// CLIConfig CLI 客户端配置（存储在 config.json，供 xbot-cli 读取）。
// StorageConfig configures the storage backend.
type StorageConfig struct {
	// Type selects the backend: "sqlite" (default) or "pg".
	Type string `json:"type,omitempty"`
	// DSN is the PostgreSQL connection string (only used when Type="pg").
	// Example: "postgres://user:pass@host:5432/xbot?sslmode=disable"
	DSN string `json:"dsn,omitempty"`
}

type CLIConfig struct {
	// ServerURL 指定远端 agent server 的 WebSocket 地址（如 ws://localhost:8080）。
	// 若非空，xbot-cli 默认以 RemoteBackend 连接该 server，而非本地运行 agent。
	// 可通过 --server flag 在命令行覆盖此值。
	ServerURL string `json:"server_url,omitempty"`
	// Token 连接 server 时使用的认证 token（对应 server 端的 admin.token）。
	Token string `json:"token,omitempty"`
}

type Config struct {
	Server        ServerConfig        `json:"server"`
	LLM           LLMConfig           `json:"llm"`
	Embedding     EmbeddingConfig     `json:"embedding"`
	Log           LogConfig           `json:"log"`
	PProf         PProfConfig         `json:"pprof"`
	Feishu        FeishuConfig        `json:"feishu"`
	Agent         AgentConfig         `json:"agent"`
	OAuth         OAuthConfig         `json:"oauth"`
	Sandbox       SandboxConfig       `json:"sandbox"`
	Vision        VisionConfig        `json:"vision,omitempty"`
	StartupNotify StartupNotifyConfig `json:"startup_notify"`
	Admin         AdminConfig         `json:"admin"`
	Web           WebConfig           `json:"web"`
	Push          PushConfig          `json:"push"`
	EventWebhook  EventWebhookConfig  `json:"event_webhook"`
	OSS           OSSConfig           `json:"oss"`
	Search        SearchConfig        `json:"search,omitempty"`
	TavilyAPIKey  string              `json:"tavily_api_key"`
	// DisabledTools is the GLOBAL set of INACTIVE built-in tools (registered
	// tools stay in the registry but are filtered out of the LLM tool
	// definitions and cannot be executed). Configured from the Web
	// Settings → Tools panel. Applies to all users/channels.
	//
	// NOTE: the legacy `disable_web_search` bool was a duplicate definition of
	// this same knob; it is folded into DisabledTools at load time (see
	// Normalize) and no longer exists as a config field.
	DisabledTools []string `json:"disabled_tools,omitempty"`
	// DisabledSkills is a GLOBAL blacklist of skill names to disable
	// (excluded from the available_skills catalog injected into the system
	// prompt, so the LLM never sees or activates them). Applies to all users.
	DisabledSkills []string             `json:"disabled_skills,omitempty"`
	Subscriptions  []SubscriptionConfig `json:"subscriptions,omitempty"`
	CLI            CLIConfig            `json:"cli,omitempty"`
	Storage        StorageConfig        `json:"storage,omitempty"`
	Plugins        PluginConfig         `json:"plugins,omitempty"`

	// Channels 存储插件 channel 的配置。key 是 channel name（如 "telegram"）。
	// 内置 channel（web/feishu）使用各自的结构体字段，
	// 插件 channel 使用此 map 存储任意 key-value 配置。
	Channels map[string]map[string]string `json:"channels,omitempty"`

	// CLISetupCompleted is set to true after the first-run setup wizard
	// completes successfully. Used by isFirstRun() to avoid showing the
	// setup panel on every startup when credentials are stored in DB
	// (user_llm_subscriptions) rather than config.json.
	CLISetupCompleted bool `json:"cli_setup_completed,omitempty"`
}

// SearchConfig configures WebSearch v2 defaults (all fields optional; when empty,
// auto mode uses zero-key engines: Exa Free MCP → Bing HTML → DDG Lite + verticals).
type SearchConfig struct {
	Provider     string `json:"provider,omitempty"` // auto | searxng | exa | brave | serper | bocha | tavily | bing | ddg
	SearXNGURL   string `json:"searxng_url,omitempty"`
	ExaAPIKey    string `json:"exa_api_key,omitempty"`
	BraveAPIKey  string `json:"brave_api_key,omitempty"`
	SerperAPIKey string `json:"serper_api_key,omitempty"`
	BochaAPIKey  string `json:"bocha_api_key,omitempty"`
}

// ExperimentalConfig holds experimental features that may change or be removed.
type ExperimentalConfig struct {
	// IterationLoopDetection enables the iteration-loop breaker: when
	// consecutive iterations produce byte-for-byte identical content +
	// tool_calls, duplicate calls are replaced with a fake "LOOP DETECTED"
	// tool result (and repeated loops eventually terminate the Run).
	// Default: false — disabled unless explicitly turned on here. The
	// breaker trades token safety for a risk of false positives on
	// legitimately-repeated calls, so it is opt-in.
	IterationLoopDetection bool `json:"iteration_loop_detection,omitempty"`
}

// PluginConfig configures the plugin system.
type PluginConfig struct {
	// Enabled controls whether the plugin system is active.
	// Defaults to true when not explicitly set.
	Enabled *bool `json:"enabled,omitempty"`

	// Dirs is a list of additional directories to scan for plugins.
	// Defaults to ~/.xbot/plugins/ if empty.
	Dirs []string `json:"dirs,omitempty"`

	// DisabledPlugins is a list of plugin IDs to skip during discovery.
	DisabledPlugins []string `json:"disabled_plugins,omitempty"`

	// AllowUnverified allows loading plugins without verified manifests.
	AllowUnverified bool `json:"allow_unverified,omitempty"`
}

// IsEnabled returns whether the plugin system is enabled.
// Defaults to true when Enabled is nil (not explicitly configured).
func (p PluginConfig) IsEnabled() bool {
	if p.Enabled == nil {
		return true
	}
	return *p.Enabled
}

// FeishuConfig 飞书渠道配置
type FeishuConfig struct {
	Enabled           bool     `json:"enabled"`
	AppID             string   `json:"app_id"`
	AppSecret         string   `json:"app_secret"`
	EncryptKey        string   `json:"encrypt_key"`
	VerificationToken string   `json:"verification_token"`
	AllowFrom         []string `json:"allow_from"`
	Domain            string   `json:"domain"`
	// Output 选择进度渲染："cot" = 飞书原生 CoT（思考过程，默认）；其他 = CardKit 卡片。
	Output string `json:"output"`
}

// AgentConfig Agent 配置
//
// NOTE: 并发上限（max_concurrency）**不再**放在这里 —— 它的唯一存储是
// user_settings 的规范行（channel.MaxConcurrencyChannel + sender cli_user），
// 由 Web LLM 控制台 / CLI 设置面板 / config 工具写入，运行时由
// Agent.SetMaxConcurrency 应用。曾同时存在于 config.json 与环境变量
// （AGENT_MAX_CONCURRENCY），导致"面板显示 100+、实际生效 5/7"
// （2026-09-17 用户报告）。重复定义已删除。
type AgentConfig struct {
	MemoryProvider string `json:"memory_provider"`
	WorkDir        string `json:"work_dir"`
	PromptFile     string `json:"prompt_file"`

	MCPInactivityTimeout Duration `json:"mcp_inactivity_timeout"`
	MCPCleanupInterval   Duration `json:"mcp_cleanup_interval"`
	SessionCacheTimeout  Duration `json:"session_cache_timeout"`

	// InteractiveSessionTTL 是 interactive SubAgent（SubAgent 工具 spawn 的
	// 子代理）会话的空闲存活时间：超过它没有收到 send 就被 TTL 清理，连带
	// 销毁其会话库。默认 30m（与历史硬编码一致）。
	//
	// 之所以要可配：硬编码 30m 让"长时间挂着的子代理"（team 子代理代理、需要
	// 人工隔很久回话的会话）每次都要重建上下文；也让复现/压测无法把 TTL
	// 压到秒级（>0，0 = 用默认值；环境变量 INTERACTIVE_SESSION_TTL）。
	InteractiveSessionTTL Duration `json:"interactive_session_ttl,omitempty"`

	ContextMode string `json:"context_mode"`
	// EnableAutoCompress 为 nil 表示 JSON 未写该字段，Load 后与未设置 AGENT_ENABLE_AUTO_COMPRESS 一致，默认启用压缩。
	EnableAutoCompress   *bool          `json:"enable_auto_compress,omitempty"`
	MaxContextTokens     int            `json:"max_context_tokens"`
	ModelContexts        map[string]int `json:"model_contexts,omitempty"` // model -> max context tokens, overrides MaxContextTokens
	CompressionThreshold float64        `json:"compression_threshold"`
	// CompressionModel overrides the model used for context compaction LLM
	// calls (default "" = the session's model). Point it at a fast/cheap model
	// served by the same endpoint — the compaction call reuses the session's
	// LLM client, so only the model NAME changes.
	// ⚠️ Radix/prefix cache is keyed by MODEL: an override to a DIFFERENT model
	// name forfeits the verbatim-history cache-hit (the full history re-prefills
	// on the override model). To keep the cache-hit, the override must name the
	// SAME model as the session. A runtime WARN is logged on every override
	// that changes the model (phase1Manager.compressionModel).
	CompressionModel string `json:"compression_model,omitempty"`
	DynamicMaxTokens *bool  `json:"dynamic_max_tokens,omitempty"` // DEPRECATED: no longer used, kept for config.json compat

	// DeltaPush 启用流式 delta push（增量文本，带宽优化）。默认 false = 每次
	// 推送完整累积文本（简单可靠，gap 追赶无需特殊处理）。delta push 曾引入
	// 多个问题（stateless gap 不恢复、三层 isStreamOnly 分类不一致、迭代边界
	// 前缀判断）——默认关闭，需显式开启。
	DeltaPush bool `json:"delta_push"`

	MaxSubAgentDepth int `json:"max_sub_agent_depth"`

	// Admins is the admin allowlist of senderIDs (e.g. Feishu open_id "ou_xxx").
	// The multi-user system was removed: all senders share one operator
	// identity. Channel-internal trust decides the rest:
	//   - "cli" channel senders are always admin (local operator);
	//   - "web" channel senders are always admin (password login = trusted);
	//   - every other channel (feishu/qq/...) is admin ONLY if the senderID
	//     is listed here. Group members default to non-admin (chat-only).
	Admins []string `json:"admins,omitempty"`

	// Experimental features
	Experimental ExperimentalConfig `json:"experimental,omitempty"`

	// AllowSelfCompact registers the compact_context tool for the agent (config
	// agent.allow_self_compact, default false — opt-in). The tool lets the LLM
	// trigger a context compression itself (same runCompression path as the
	// token-threshold auto-compaction) when it judges the context too large or
	// a task phase completed. Codex CLI parity: compaction is agent-observable
	// there ("Context automatically compacted" in-session); here it is a
	// deliberate tool call gated by this switch.
	AllowSelfCompact bool `json:"allow_self_compact,omitempty"`

	LLMRetryAttempts int      `json:"llm_retry_attempts"`
	LLMRetryDelay    Duration `json:"llm_retry_delay"`
	LLMRetryMaxDelay Duration `json:"llm_retry_max_delay"`
	LLMRetryTimeout  Duration `json:"llm_retry_timeout"`
}

// IsAdminSender reports whether the given channel+senderID holds admin rights.
// This is the SINGLE authority for admin decisions after the multi-user
// system removal (users.role / IdentityResolver are gone):
//   - cli channel: always admin (local operator, physical access)
//   - web channel: always admin (password login = trusted operator)
//   - the legacy WS-auth "admin" sender: admin
//   - everything else: admin only when senderID is in cfg.Admins
func (a AgentConfig) IsAdminSender(channel, senderID string) bool {
	switch channel {
	case "cli":
		return true
	case "web":
		return true
	}
	if senderID == "admin" {
		return true
	}
	for _, s := range a.Admins {
		if s == senderID {
			return true
		}
	}
	return false
}

// ServerConfig 服务器配置
type ServerConfig struct {
	Host         string   `json:"host"`
	Port         int      `json:"port"`
	ReadTimeout  Duration `json:"read_timeout"`
	WriteTimeout Duration `json:"write_timeout"`
}

// LLMConfig LLM 配置
type LLMConfig struct {
	Provider        string `json:"provider"`
	BaseURL         string `json:"base_url"`
	APIKey          string `json:"api_key"`
	Model           string `json:"model"`
	MaxOutputTokens int    `json:"max_output_tokens,omitempty"` // 0 = use default (DefaultMaxOutputTokens)
	ThinkingMode    string `json:"thinking_mode,omitempty"`
}

// SubscriptionConfig CLI 订阅配置（存储在 config.json，不存数据库）。
// Alias to protocol.Subscription — the canonical definition shared across all packages.
type SubscriptionConfig = protocol.Subscription

// PerModelConfig stores per-model token overrides within a subscription.
// Alias to protocol.PerModelConfig — the canonical definition used across all packages.
type PerModelConfig = protocol.PerModelConfig

// LogConfig 日志配置
type LogConfig struct {
	Level  string `json:"level"`
	Format string `json:"format"`
}

// PProfConfig pprof 配置
type PProfConfig struct {
	Enable bool   `json:"enable"`
	Host   string `json:"host"`
	Port   int    `json:"port"`
}

// XbotHome 返回 xbot 全局目录路径（$XBOT_HOME 或 ~/.xbot）。
// 目录如果不存在会自动创建。
func XbotHome() string {
	dir := os.Getenv("XBOT_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			dir = ".xbot"
		} else {
			dir = filepath.Join(home, ".xbot")
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		slog.Warn("failed to create xbot home directory", "path", dir, "error", err)
	}
	return dir
}

// ConfigFilePath 返回全局配置文件路径。
func ConfigFilePath() string {
	return filepath.Join(XbotHome(), "config.json")
}

// DBFilePath 返回全局数据库文件路径。
func DBFilePath() string {
	return filepath.Join(XbotHome(), "xbot.db")
}

// fieldType represents the expected JSON type for a config field.
// Used by normalizeConfigTypes to coerce string values to the correct type.
type fieldType int

const (
	ftInt   fieldType = iota // int fields: port, max_concurrency, etc.
	ftInt64                  // int64 fields: max_body_size
	ftFloat                  // float64 fields: compression_threshold
	ftBool                   // bool fields: enabled, enable, active
)

// configTypeSchema defines the expected JSON types for config fields.
// Top-level keys map to section names; each section maps field names to expected types.
// This schema covers all int/bool/float64 fields across all config structs.
// When adding new numeric/bool fields to any config struct, add them here too.
var configTypeSchema = map[string]map[string]fieldType{
	"server": {
		"port": ftInt,
	},
	"web": {
		"enable":            ftBool,
		"port":              ftInt,
		"persona_isolation": ftBool,
		"invite_only":       ftBool,
	},
	"push": {
		"enable":          ftBool,
		"include_preview": ftBool,
	},
	"oauth": {
		"enable": ftBool,
		"port":   ftInt,
	},
	"pprof": {
		"enable": ftBool,
		"port":   ftInt,
	},
	"feishu": {
		"enabled": ftBool,
	},
	"agent": {
		"max_context_tokens":    ftInt,
		"enable_auto_compress":  ftBool,
		"compression_threshold": ftFloat,
		"max_sub_agent_depth":   ftInt,
		"llm_retry_attempts":    ftInt,
	},
	"embedding": {
		"max_tokens": ftInt,
	},
	"sandbox": {
		"ws_port": ftInt,
	},
	"event_webhook": {
		"enable":        ftBool,
		"port":          ftInt,
		"max_body_size": ftInt64,
		"rate_limit":    ftInt,
	},
	"plugins": {
		"enabled":          ftBool,
		"allow_unverified": ftBool,
	},
	"llm": {
		"max_output_tokens": ftInt,
	},
}

// subscriptionTypeSchema defines expected types for subscription array items.
var subscriptionTypeSchema = map[string]fieldType{
	"max_output_tokens": ftInt,
	"max_context":       ftInt,
	"active":            ftBool,
}

// coerceRawValue checks if a JSON RawMessage value is a string that should be
// int/bool/float and returns the corrected JSON bytes. Returns the original
// value unchanged if no coercion is needed or possible.
func coerceRawValue(raw json.RawMessage, ft fieldType) json.RawMessage {
	s := strings.TrimSpace(string(raw))
	if len(s) == 0 || s[0] != '"' {
		return raw // not a string, leave untouched
	}
	// Extract the string content
	var strVal string
	if json.Unmarshal(raw, &strVal) != nil {
		return raw
	}
	switch ft {
	case ftBool:
		switch strings.ToLower(strings.TrimSpace(strVal)) {
		case "true", "1", "yes", "on":
			return json.RawMessage(`true`)
		case "false", "0", "no", "off", "":
			return json.RawMessage(`false`)
		}
	case ftInt, ftInt64:
		if n, err := strconv.ParseInt(strings.TrimSpace(strVal), 10, 64); err == nil {
			return json.RawMessage(strconv.FormatInt(n, 10))
		}
	case ftFloat:
		if f, err := strconv.ParseFloat(strings.TrimSpace(strVal), 64); err == nil {
			b, _ := json.Marshal(f)
			return json.RawMessage(b)
		}
	}
	return raw // can't coerce, leave as-is
}

// normalizeObjectFields fixes string→type mismatches in a JSON object.
// Takes raw JSON object bytes and a field schema, returns fixed bytes and whether changes were made.
func normalizeObjectFields(objRaw json.RawMessage, schema map[string]fieldType) (json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(objRaw, &obj) != nil {
		return objRaw, false
	}
	changed := false
	for key, ft := range schema {
		val, ok := obj[key]
		if !ok {
			continue
		}
		fixed := coerceRawValue(val, ft)
		if string(fixed) != string(val) {
			obj[key] = fixed
			changed = true
		}
	}
	if !changed {
		return objRaw, false
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return objRaw, false
	}
	return out, true
}

// normalizeConfigTypes preprocesses raw JSON bytes to coerce string values
// into the types expected by Go config structs. This handles config files
// written by install scripts (e.g., jq --arg always writes strings) or
// manually edited by users who may write "8082" instead of 8082.
//
// Uses json.RawMessage for surgical fixes — only modifies fields that need
// coercion, everything else (formatting, unknown keys, comments-safe structure)
// is preserved through the RawMessage layer.
//
// Returns the (possibly modified) JSON bytes. If preprocessing fails,
// returns the original data unchanged — the subsequent json.Unmarshal
// will then produce its own descriptive error.
func normalizeConfigTypes(data []byte) []byte {
	// Fast path: try direct unmarshal into Config struct first.
	// If Go can handle the JSON as-is, no preprocessing needed.
	var probe Config
	if json.Unmarshal(data, &probe) == nil {
		return data
	}

	// Slow path: direct parse failed (likely string values where int/bool expected).
	// Parse into raw map and surgically fix type mismatches.
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) != nil {
		return data // can't even parse as JSON object
	}

	changed := false

	// Fix top-level sections
	for section, fields := range configTypeSchema {
		sectionRaw, ok := raw[section]
		if !ok {
			continue
		}
		fixed, wasChanged := normalizeObjectFields(sectionRaw, fields)
		if wasChanged {
			raw[section] = fixed
			changed = true
		}
	}

	// Fix subscriptions array items (including nested per_model_configs)
	if subsRaw, ok := raw["subscriptions"]; ok {
		var subs []json.RawMessage
		if json.Unmarshal(subsRaw, &subs) == nil {
			fixed := make([]json.RawMessage, len(subs))
			subChanged := false
			for i, sub := range subs {
				var itemChanged bool
				fixed[i], itemChanged = normalizeObjectFields(sub, subscriptionTypeSchema)
				if itemChanged {
					subChanged = true
				}
				// Also fix nested per_model_configs
				var subObj map[string]json.RawMessage
				if json.Unmarshal(fixed[i], &subObj) == nil {
					if pmcRaw, ok := subObj["per_model_configs"]; ok {
						var pmcMap map[string]json.RawMessage
						if json.Unmarshal(pmcRaw, &pmcMap) == nil {
							pmcChanged := false
							for model, modelRaw := range pmcMap {
								fixedPMC, c := normalizeObjectFields(modelRaw, subscriptionTypeSchema)
								if c {
									pmcMap[model] = fixedPMC
									pmcChanged = true
								}
							}
							if pmcChanged {
								out, _ := json.Marshal(pmcMap)
								subObj["per_model_configs"] = out
								out2, _ := json.Marshal(subObj)
								fixed[i] = out2
								subChanged = true
							}
						}
					}
				}
			}
			if subChanged {
				out, _ := json.Marshal(fixed)
				raw["subscriptions"] = out
				changed = true
			}
		}
	}

	// Top-level bool field
	if v, ok := raw["cli_setup_completed"]; ok {
		fixed := coerceRawValue(v, ftBool)
		if string(fixed) != string(v) {
			raw["cli_setup_completed"] = fixed
			changed = true
		}
	}

	if !changed {
		return data
	}

	result, err := json.Marshal(raw)
	if err != nil {
		return data
	}
	return result
}

// LoadFromFile 从 JSON 文件加载配置。只覆盖文件中存在的非零值字段。
// 对 int/bool/float64 字段自动做字符串兼容（如 "8082" → 8082, "true" → true），
// 防止安装脚本（jq --arg）或手动编辑写入的字符串值导致反序列化失败。
func LoadFromFile(path string) *Config {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	// 预处理：将字符串值转换为 struct 期望的类型
	data = normalizeConfigTypes(data)
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		slog.Warn("failed to parse config file, ignoring", "path", path, "error", err)
		return nil
	}
	// 旧别名折叠：`disable_web_search`（早期版本的独立旋钮）与 disabled_tools 里的
	// "WebSearch" 是同一个开关，这里折进去，保证只有一种表示（避免"一份数据两处"）。
	var legacy struct {
		DisableWebSearch bool `json:"disable_web_search"`
	}
	if err := json.Unmarshal(data, &legacy); err == nil && legacy.DisableWebSearch {
		found := false
		for _, n := range cfg.DisabledTools {
			if n == "WebSearch" {
				found = true
				break
			}
		}
		if !found {
			cfg.DisabledTools = append(cfg.DisabledTools, "WebSearch")
		}
	}
	return &cfg
}

// SaveToFile 将配置保存到 JSON 文件（原子写入：先写临时文件再 rename）。
// 它会先读取磁盘上已有的文件，将 Go struct 序列化后的顶层 key 覆盖到原始 JSON 上，
// 同时保留磁盘文件中存在但 Go struct 未定义的字段（未知 key）。
// 这样用户手动添加的自定义字段或未来新增的 struct 字段不会被静默丢弃。
// saveToFileLocks serializes concurrent SaveToFile calls per path (in-process).
// Windows: os.Rename fails with "Access is denied" when another writer's
// os.ReadFile(path) handle (the deep-merge read) is open on the destination
// while a rename targets it. POSIX rename is atomic and immune. Locking the
// whole read-merge-write-rename flow eliminates the in-process race; the
// rename retry below stays as a cross-process safety net.
var saveToFileLocks sync.Map // path -> *sync.Mutex

// SaveToFile writes the config atomically (temp file + rename) with a deep
// JSON merge to preserve unknown fields from the existing disk file.
func SaveToFile(path string, cfg *Config) error {
	mu, _ := saveToFileLocks.LoadOrStore(path, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}

	// 序列化 Go struct
	structData, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	// Preserve explicitly cleared slices (non-nil, len==0) that Go's
	// encoding/json omits under ",omitempty", so clearing arrays such as
	// DisabledTools / DisabledSkills / PreviewOrigins / Subscriptions overwrites
	// stale disk entries instead of bouncing back via deepMergeJSON.
	if patched, patchErr := injectExplicitEmptySlices(structData, cfg); patchErr == nil {
		structData = patched
	}

	// 尝试读取磁盘上已有的文件，做 JSON 级合并以保留未知字段
	finalData := structData
	var existingRaw []byte
	if existing, readErr := os.ReadFile(path); readErr == nil && len(existing) > 0 {
		existingRaw = existing
		// Normalize existing data so dirty string values don't break the merge
		existing = normalizeConfigTypes(existing)
		if merged, mergeErr := mergeJSONPreserveUnknown(existing, structData); mergeErr == nil {
			finalData = merged
		}
		// 合并失败时回退到纯 struct 序列化（安全降级）
	}

	// ── 数据安全（2026-09-16 用户要求：「xbot-cli 运行可能覆盖已有的 config … 一定要
	//    避免」，同时要求「一定不能让正常情况无法启动」）──
	// 深度合并本应保留现有文件的每个顶层 key。这里做**显式核对**：若发现本次写入会丢掉
	// 某个既有顶层 key，就把该 key 的原始值**补回**（保全数据），而不是拒绝写入 ——
	// 写入失败会阻塞正常启动/正常配置更新，所以此处只保全、不拒绝，永不丢 key。
	if len(existingRaw) > 0 {
		var existingKeys, finalKeys map[string]json.RawMessage
		if json.Unmarshal(existingRaw, &existingKeys) == nil && json.Unmarshal(finalData, &finalKeys) == nil {
			var missing []string
			for k, v := range existingKeys {
				if _, ok := finalKeys[k]; !ok {
					finalKeys[k] = v
					missing = append(missing, k)
				}
			}
			if len(missing) > 0 {
				if repaired, mErr := json.MarshalIndent(finalKeys, "", "  "); mErr == nil {
					finalData = repaired
					slog.Warn("preserved existing top-level config keys this build does not itself produce (user config is never dropped)",
						"keys", strings.Join(missing, ", "))
				} else {
					slog.Warn("could not re-encode preserved config keys; keeping the merged content",
						"keys", strings.Join(missing, ", "), "error", mErr)
				}
			}
		}
	}

	// Write via a UNIQUE temp file per call (os.CreateTemp), never a fixed
	// "path.tmp": concurrent SaveToFile calls racing on a shared fixed name
	// clobber each other's tmp write and make the loser's rename fail with
	// ENOENT — the winner then renames the loser's content (silent update
	// loss). Rename stays atomic; the unique name makes writers independent.
	f, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config file: %w", err)
	}
	tmp := f.Name()
	if _, err := f.Write(finalData); err != nil {
		_ = f.Close()
		removeTempConfigFile(tmp)
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := f.Close(); err != nil {
		removeTempConfigFile(tmp)
		return fmt.Errorf("close temp config: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		removeTempConfigFile(tmp)
		return fmt.Errorf("chmod temp config: %w", err)
	}
	// Windows: concurrent renames onto the same target can transiently fail
	// with "Access is denied" (another writer's handle briefly holds the
	// destination while its own rename completes). The unique temp name (per
	// call) already prevents the fixed-name clobber race; this retry covers
	// the remaining target-lock window. POSIX rename is atomic and never
	// fails this way — the retry is a fast no-op there.
	// ── 数据安全（2026-09-16 用户要求：「xbot-cli 运行可能覆盖已有的 config … 一定要
	//    避免」；同时明确要求「一定不能让正常情况无法启动」）──
	// 覆盖前先把**现有文件**另存一份带时间戳的备份：即使本次写入内容有问题，用户原配置
	// 也永远可恢复（与仓库既有的 config.json.bak-<时间戳> 约定一致）。备份是**尽力**行为：
	// 失败只打 WARN，绝不因此阻断写入/启动（fail-closed 打在写配置路径上会让正常启动挂掉）。
	// 轮转（2026-09-30 用户要求「遗留的 Config 不要超过 10 个」）：备份是每次保存一份、
	// 时间戳命名 —— 不轮转会无界堆积（实测 ~/.xbot 两个月堆了 1189 个）。写完即裁到
	// 最新 configBackupKeep 份；轮转同样尽力而为。
	if prev, readErr := os.ReadFile(path); readErr == nil && len(prev) > 0 {
		bak := fmt.Sprintf("%s.bak-%s", path, time.Now().UTC().Format("20060102-150405"))
		if werr := os.WriteFile(bak, prev, 0o600); werr != nil {
			slog.Warn("config backup failed — writing anyway (a config save must never be blocked)",
				"path", path, "error", werr)
		}
		pruneConfigBackups(path)
	}

	var renameErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 10 * time.Millisecond)
		}
		if renameErr = os.Rename(tmp, path); renameErr == nil {
			break
		}
	}
	if renameErr != nil {
		removeTempConfigFile(tmp)
		return fmt.Errorf("rename config: %w", renameErr)
	}
	return nil
}

func removeTempConfigFile(tmp string) {
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("failed to remove temp config file", "path", tmp, "error", err)
	}
}

// configBackupKeep 是每个配置文件保留的时间戳备份数量上限。备份机制（2026-09-16）
// 每次保存写一份 `config.json.bak-<UTC 时间戳>`；不轮转会无界堆积（实测 ~/.xbot
// 两个月堆了 1189 个）。用户 2026-09-30 明确要求「遗留的 Config 不要超过 10 个」。
const configBackupKeep = 10

// pruneConfigBackups 裁剪 path 的时间戳备份到最新 configBackupKeep 份
// （匹配 `<path>.bak-*`，固定宽度 UTC 时间戳使字典序 == 时间序）。尽力而为：
// 任何失败只 WARN —— 轮转绝不能阻塞配置保存（与备份写入同纪律）。
func pruneConfigBackups(path string) {
	dir := filepath.Dir(path)
	prefix := filepath.Base(path) + ".bak-"
	entries, err := os.ReadDir(dir)
	if err != nil {
		slog.Warn("config backup rotation failed — listing skipped (never blocks saves)",
			"dir", dir, "error", err)
		return
	}
	var baks []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasPrefix(e.Name(), prefix) {
			baks = append(baks, e.Name())
		}
	}
	if len(baks) <= configBackupKeep {
		return
	}
	sort.Strings(baks) // YYYYMMDD-HHMMSS：字典序 == 时间序
	for _, name := range baks[:len(baks)-configBackupKeep] {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			slog.Warn("config backup rotation failed — delete skipped (never blocks saves)",
				"file", name, "error", err)
		}
	}
}

// mergeJSONPreserveUnknown 将 structData 的顶层 key 深度合并到 existing 上。
// 对于两边都是 JSON object 的嵌套值，递归合并以保留 unknown 字段。
// structData 中的 key 始终覆盖 existing 中的同名 key（非 object 时直接替换）。
func mergeJSONPreserveUnknown(existing, structData []byte) ([]byte, error) {
	var existingMap map[string]json.RawMessage
	if err := json.Unmarshal(existing, &existingMap); err != nil {
		return nil, err
	}
	var structMap map[string]json.RawMessage
	if err := json.Unmarshal(structData, &structMap); err != nil {
		return nil, err
	}
	// 递归合并：两边都是 object 时深度合并，否则 struct 覆盖
	for k, structVal := range structMap {
		if existingVal, ok := existingMap[k]; ok {
			merged, err := deepMergeJSON(existingVal, structVal)
			if err != nil {
				// 降级为直接覆盖
				existingMap[k] = structVal
				continue
			}
			existingMap[k] = merged
		} else {
			existingMap[k] = structVal
		}
	}
	return json.MarshalIndent(existingMap, "", "  ")
}

// deepMergeJSON 对两个 JSON 值做深度合并。
// 如果两者都是 JSON object，递归合并（structVal 的 key 覆盖 existingVal）。
// 如果 structVal 是 JSON null（Go nil 指针/接口零值），保留 existing 值（防止覆盖）。
// 否则返回 structVal（直接替换）。
func deepMergeJSON(existing, structVal json.RawMessage) (json.RawMessage, error) {
	// structVal 为 null 时保留现有值，防止 Go 零值覆盖磁盘数据
	if len(structVal) == 0 || string(structVal) == "null" {
		return existing, nil
	}
	var existingObj, structObj map[string]json.RawMessage
	existingIsObj := json.Unmarshal(existing, &existingObj) == nil
	structIsObj := json.Unmarshal(structVal, &structObj) == nil

	if existingIsObj && structIsObj {
		for k, v := range structObj {
			if ev, ok := existingObj[k]; ok {
				merged, err := deepMergeJSON(ev, v)
				if err != nil {
					existingObj[k] = v
					continue
				}
				existingObj[k] = merged
			} else {
				existingObj[k] = v
			}
		}
		return json.Marshal(existingObj)
	}
	return structVal, nil
}

// injectExplicitEmptySlices walks cfg and ensures any slice field that was
// explicitly initialized to a non-nil empty slice ([]T{}) is present as `[]`
// in the marshaled JSON object, even if its struct tag has `omitempty`.
// Nil slices (unset zero values, e.g. on `&Config{}`) are left omitted so
// partial saves continue to preserve existing disk values.
func injectExplicitEmptySlices(structData []byte, cfg *Config) ([]byte, error) {
	if cfg == nil {
		return structData, nil
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(structData, &root); err != nil {
		return structData, err
	}
	if !injectEmptySlicesIntoMap(root, reflect.ValueOf(cfg).Elem()) {
		return structData, nil
	}
	return json.MarshalIndent(root, "", "  ")
}

func injectEmptySlicesIntoMap(obj map[string]json.RawMessage, v reflect.Value) bool {
	if v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return false
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return false
	}
	t := v.Type()
	changed := false
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		if !sf.IsExported() {
			continue
		}
		key := jsonFieldKey(sf)
		if key == "" || key == "-" {
			continue
		}
		fv := v.Field(i)
		switch fv.Kind() {
		case reflect.Slice:
			if !fv.IsNil() && fv.Len() == 0 {
				if _, exists := obj[key]; !exists {
					obj[key] = json.RawMessage("[]")
					changed = true
				}
			}
		case reflect.Struct:
			if rawChild, ok := obj[key]; ok {
				var childMap map[string]json.RawMessage
				if json.Unmarshal(rawChild, &childMap) == nil {
					if injectEmptySlicesIntoMap(childMap, fv) {
						if encoded, err := json.Marshal(childMap); err == nil {
							obj[key] = encoded
							changed = true
						}
					}
				}
			} else {
				childMap := make(map[string]json.RawMessage)
				if injectEmptySlicesIntoMap(childMap, fv) {
					if encoded, err := json.Marshal(childMap); err == nil {
						obj[key] = encoded
						changed = true
					}
				}
			}
		case reflect.Ptr:
			if !fv.IsNil() && fv.Elem().Kind() == reflect.Struct {
				if rawChild, ok := obj[key]; ok {
					var childMap map[string]json.RawMessage
					if json.Unmarshal(rawChild, &childMap) == nil {
						if injectEmptySlicesIntoMap(childMap, fv.Elem()) {
							if encoded, err := json.Marshal(childMap); err == nil {
								obj[key] = encoded
								changed = true
							}
						}
					}
				}
			}
		}
	}
	return changed
}

func jsonFieldKey(sf reflect.StructField) string {
	tag := sf.Tag.Get("json")
	if tag == "-" {
		return "-"
	}
	if idx := strings.IndexByte(tag, ','); idx >= 0 {
		tag = tag[:idx]
	}
	if tag == "" {
		return sf.Name
	}
	return tag
}

func splitCommaTrim(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func setDurationEnv(key string, dst *Duration) {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			*dst = Duration(d)
		}
	}
}

func setSecondsEnv(key string, dst *Duration) {
	if v := os.Getenv(key); v != "" {
		if sec, err := strconv.Atoi(v); err == nil {
			*dst = Duration(sec) * Second
		}
	}
}

// applyEnvOverrides 用环境变量覆盖配置（与 README / .env.example 中的变量名一致，优先级高于 config.json）。
//
// 策略：环境变量始终覆盖 config.json 的值（不做零值检测）。
// 这保证了可预测的行为：用户设置环境变量就意味着覆盖，无需关心 config.json 里写了什么。
// 默认值填充在 Load() 函数中，只对 config.json 和环境变量都未设置的字段生效。
func applyEnvOverrides(cfg *Config) {
	// Server
	setStringEnv("SERVER_HOST", &cfg.Server.Host)
	setIntEnv("SERVER_PORT", &cfg.Server.Port)
	setSecondsEnv("SERVER_READ_TIMEOUT", &cfg.Server.ReadTimeout)
	setSecondsEnv("SERVER_WRITE_TIMEOUT", &cfg.Server.WriteTimeout)

	// LLM
	setStringEnv("LLM_PROVIDER", &cfg.LLM.Provider)
	setStringEnv("LLM_BASE_URL", &cfg.LLM.BaseURL)
	setStringEnv("LLM_API_KEY", &cfg.LLM.APIKey)
	setStringEnv("LLM_MODEL", &cfg.LLM.Model)
	// Zero-config fallback: detect standard provider API keys when neither
	// config.json nor LLM_API_KEY provides one.
	if cfg.LLM.APIKey == "" {
		switch {
		case os.Getenv("ANTHROPIC_API_KEY") != "":
			cfg.LLM.APIKey = os.Getenv("ANTHROPIC_API_KEY")
			if cfg.LLM.Provider == "" {
				cfg.LLM.Provider = "anthropic"
			}
		case os.Getenv("OPENAI_API_KEY") != "":
			cfg.LLM.APIKey = os.Getenv("OPENAI_API_KEY")
			if cfg.LLM.Provider == "" {
				cfg.LLM.Provider = "openai"
			}
		case os.Getenv("DEEPSEEK_API_KEY") != "":
			cfg.LLM.APIKey = os.Getenv("DEEPSEEK_API_KEY")
			if cfg.LLM.Provider == "" {
				cfg.LLM.Provider = "openai"
			}
			if cfg.LLM.BaseURL == "" {
				cfg.LLM.BaseURL = "https://api.deepseek.com/v1"
			}
		case os.Getenv("GEMINI_API_KEY") != "":
			cfg.LLM.APIKey = os.Getenv("GEMINI_API_KEY")
			if cfg.LLM.Provider == "" {
				cfg.LLM.Provider = "google"
			}
		}
	}
	setIntEnv("LLM_RETRY_ATTEMPTS", &cfg.Agent.LLMRetryAttempts)
	setDurationEnv("LLM_RETRY_DELAY", &cfg.Agent.LLMRetryDelay)
	setDurationEnv("LLM_RETRY_MAX_DELAY", &cfg.Agent.LLMRetryMaxDelay)
	setDurationEnv("LLM_RETRY_TIMEOUT", &cfg.Agent.LLMRetryTimeout)

	// Log
	setStringEnv("LOG_LEVEL", &cfg.Log.Level)
	setStringEnv("LOG_FORMAT", &cfg.Log.Format)

	// Embedding
	setStringEnv("LLM_EMBEDDING_PROVIDER", &cfg.Embedding.Provider)
	setStringEnv("LLM_EMBEDDING_BASE_URL", &cfg.Embedding.BaseURL)
	setStringEnv("LLM_EMBEDDING_API_KEY", &cfg.Embedding.APIKey)
	setStringEnv("LLM_EMBEDDING_MODEL", &cfg.Embedding.Model)
	setIntEnv("LLM_EMBEDDING_MAX_TOKENS", &cfg.Embedding.MaxTokens)

	// Agent
	setStringEnv("WORK_DIR", &cfg.Agent.WorkDir)
	setStringEnv("PROMPT_FILE", &cfg.Agent.PromptFile)
	// SINGLE_USER env var removed — singleUser normalization is no longer used
	setStringEnv("MEMORY_PROVIDER", &cfg.Agent.MemoryProvider)
	// AGENT_MAX_CONCURRENCY removed — max_concurrency lives ONLY in the
	// canonical user_settings row (channel.MaxConcurrencyChannel).
	setDurationEnv("MCP_INACTIVITY_TIMEOUT", &cfg.Agent.MCPInactivityTimeout)
	setDurationEnv("MCP_CLEANUP_INTERVAL", &cfg.Agent.MCPCleanupInterval)
	setDurationEnv("SESSION_CACHE_TIMEOUT", &cfg.Agent.SessionCacheTimeout)
	setDurationEnv("INTERACTIVE_SESSION_TTL", &cfg.Agent.InteractiveSessionTTL)
	setStringEnv("AGENT_CONTEXT_MODE", &cfg.Agent.ContextMode)
	// AGENT_ENABLE_AUTO_COMPRESS: *bool — keep inline
	if v := os.Getenv("AGENT_ENABLE_AUTO_COMPRESS"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.Agent.EnableAutoCompress = &b
		}
	}
	setIntEnv("AGENT_MAX_CONTEXT_TOKENS", &cfg.Agent.MaxContextTokens)
	setFloatEnv("AGENT_COMPRESSION_THRESHOLD", &cfg.Agent.CompressionThreshold)
	setIntEnv("MAX_SUBAGENT_DEPTH", &cfg.Agent.MaxSubAgentDepth)

	// Sandbox
	setStringEnv("SANDBOX_MODE", &cfg.Sandbox.Mode)
	setStringEnv("SANDBOX_REMOTE_MODE", &cfg.Sandbox.RemoteMode)
	// SANDBOX_IDLE_TIMEOUT_MINUTES: minutes → Duration — keep inline
	if v := os.Getenv("SANDBOX_IDLE_TIMEOUT_MINUTES"); v != "" {
		if min, err := strconv.Atoi(v); err == nil {
			cfg.Sandbox.IdleTimeout = Duration(min) * Minute
		}
	}
	setIntEnv("SANDBOX_WS_PORT", &cfg.Sandbox.WSPort)
	setStringEnv("SANDBOX_AUTH_TOKEN", &cfg.Sandbox.AuthToken)
	setStringEnv("SANDBOX_PUBLIC_URL", &cfg.Sandbox.PublicURL)

	// Vision（全局视觉开关；benchmark / 纯 CLI 没有 DB 订阅模型行时用它）
	setBoolEnv("XBOT_VISION", &cfg.Vision.Enabled)
	setStringEnv("XBOT_VISION_DETAIL", &cfg.Vision.Detail)
	setIntEnv("XBOT_VISION_MAX_IMAGES", &cfg.Vision.MaxImages)

	// Feishu
	setBoolEnv("FEISHU_ENABLED", &cfg.Feishu.Enabled)
	setStringEnv("FEISHU_APP_ID", &cfg.Feishu.AppID)
	setStringEnv("FEISHU_APP_SECRET", &cfg.Feishu.AppSecret)
	setStringEnv("FEISHU_ENCRYPT_KEY", &cfg.Feishu.EncryptKey)
	setStringEnv("FEISHU_VERIFICATION_TOKEN", &cfg.Feishu.VerificationToken)
	if v, ok := os.LookupEnv("FEISHU_ALLOW_FROM"); ok {
		cfg.Feishu.AllowFrom = splitCommaTrim(v)
	}
	setStringEnv("FEISHU_DOMAIN", &cfg.Feishu.Domain)

	// Web
	setBoolEnv("WEB_ENABLED", &cfg.Web.Enable)
	setStringEnv("WEB_HOST", &cfg.Web.Host)
	setIntEnv("WEB_PORT", &cfg.Web.Port)
	setStringEnv("WEB_STATIC_DIR", &cfg.Web.StaticDir)
	setStringEnv("WEB_UPLOAD_DIR", &cfg.Web.UploadDir)
	setBoolEnv("WEB_PERSONA_ISOLATION", &cfg.Web.PersonaIsolation)
	// WEB_INVITE_ONLY: pointer field (nil = secure default true) — set only
	// when the env var is present.
	if v := os.Getenv("WEB_INVITE_ONLY"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.Web.InviteOnly = &b
		}
	}
	if v, ok := os.LookupEnv("XBOT_PREVIEW_ORIGINS"); ok {
		cfg.Web.PreviewOrigins = splitCommaTrim(v)
	}

	// Event Webhook
	setBoolEnv("EVENT_WEBHOOK_ENABLE", &cfg.EventWebhook.Enable)
	setStringEnv("EVENT_WEBHOOK_HOST", &cfg.EventWebhook.Host)
	setIntEnv("EVENT_WEBHOOK_PORT", &cfg.EventWebhook.Port)
	setStringEnv("EVENT_WEBHOOK_BASE_URL", &cfg.EventWebhook.BaseURL)
	// EVENT_WEBHOOK_MAX_BODY_SIZE: int64 — keep inline
	if v := os.Getenv("EVENT_WEBHOOK_MAX_BODY_SIZE"); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			cfg.EventWebhook.MaxBodySize = int64(i)
		}
	}
	setIntEnv("EVENT_WEBHOOK_RATE_LIMIT", &cfg.EventWebhook.RateLimit)

	// OAuth
	setBoolEnv("OAUTH_ENABLE", &cfg.OAuth.Enable)
	setStringEnv("OAUTH_HOST", &cfg.OAuth.Host)
	setIntEnv("OAUTH_PORT", &cfg.OAuth.Port)
	setStringEnv("OAUTH_BASE_URL", &cfg.OAuth.BaseURL)

	// PProf
	setBoolEnv("PPROF_ENABLE", &cfg.PProf.Enable)
	setStringEnv("PPROF_HOST", &cfg.PProf.Host)
	setIntEnv("PPROF_PORT", &cfg.PProf.Port)

	// Startup / Admin
	setStringEnv("STARTUP_NOTIFY_CHANNEL", &cfg.StartupNotify.Channel)
	setStringEnv("STARTUP_NOTIFY_CHAT_ID", &cfg.StartupNotify.ChatID)
	setStringEnv("ADMIN_CHAT_ID", &cfg.Admin.ChatID)
	setStringEnv("ADMIN_TOKEN", &cfg.Admin.Token)

	// Push (统一推送层)
	setBoolEnv("PUSH_ENABLE", &cfg.Push.Enable)
	setBoolEnv("PUSH_INCLUDE_PREVIEW", &cfg.Push.IncludePreview)
	if os.Getenv("PUSH_FCM_ENABLE") != "" || os.Getenv("PUSH_FCM_PROJECT_ID") != "" ||
		os.Getenv("PUSH_FCM_CREDENTIALS_FILE") != "" || os.Getenv("PUSH_FCM_MODE") != "" {
		if cfg.Push.FCM == nil {
			cfg.Push.FCM = &FCMConfig{}
		}
	}
	if cfg.Push.FCM != nil {
		setBoolEnv("PUSH_FCM_ENABLE", &cfg.Push.FCM.Enable)
		setStringEnv("PUSH_FCM_PROJECT_ID", &cfg.Push.FCM.ProjectID)
		setStringEnv("PUSH_FCM_CREDENTIALS_FILE", &cfg.Push.FCM.CredentialsFile)
		setStringEnv("PUSH_FCM_MODE", &cfg.Push.FCM.Mode)
	}
	if os.Getenv("PUSH_WEBPUSH_ENABLE") != "" || os.Getenv("PUSH_WEBPUSH_VAPID_PUBLIC") != "" ||
		os.Getenv("PUSH_WEBPUSH_VAPID_PRIVATE") != "" || os.Getenv("PUSH_WEBPUSH_SUBJECT") != "" {
		if cfg.Push.WebPush == nil {
			cfg.Push.WebPush = &WebPushConfig{}
		}
	}
	if cfg.Push.WebPush != nil {
		setBoolEnv("PUSH_WEBPUSH_ENABLE", &cfg.Push.WebPush.Enable)
		setStringEnv("PUSH_WEBPUSH_VAPID_PUBLIC", &cfg.Push.WebPush.VAPIDPublic)
		setStringEnv("PUSH_WEBPUSH_VAPID_PRIVATE", &cfg.Push.WebPush.VAPIDPrivate)
		setStringEnv("PUSH_WEBPUSH_SUBJECT", &cfg.Push.WebPush.Subject)
	}
	if os.Getenv("PUSH_APNS_ENABLE") != "" || os.Getenv("PUSH_APNS_KEY_FILE") != "" ||
		os.Getenv("PUSH_APNS_KEY_ID") != "" || os.Getenv("PUSH_APNS_TEAM_ID") != "" ||
		os.Getenv("PUSH_APNS_TOPIC") != "" || os.Getenv("PUSH_APNS_ENV") != "" {
		if cfg.Push.APNs == nil {
			cfg.Push.APNs = &APNsConfig{}
		}
	}
	if cfg.Push.APNs != nil {
		setBoolEnv("PUSH_APNS_ENABLE", &cfg.Push.APNs.Enable)
		setStringEnv("PUSH_APNS_KEY_FILE", &cfg.Push.APNs.KeyFile)
		setStringEnv("PUSH_APNS_KEY_ID", &cfg.Push.APNs.KeyID)
		setStringEnv("PUSH_APNS_TEAM_ID", &cfg.Push.APNs.TeamID)
		setStringEnv("PUSH_APNS_TOPIC", &cfg.Push.APNs.Topic)
		setStringEnv("PUSH_APNS_ENV", &cfg.Push.APNs.Env)
	}

	// Misc & Web Search v2
	setStringEnv("XBOT_SEARCH_PROVIDER", &cfg.Search.Provider)
	setStringEnv("SEARXNG_URL", &cfg.Search.SearXNGURL)
	setStringEnv("EXA_API_KEY", &cfg.Search.ExaAPIKey)
	setStringEnv("BRAVE_API_KEY", &cfg.Search.BraveAPIKey)
	setStringEnv("SERPER_API_KEY", &cfg.Search.SerperAPIKey)
	setStringEnv("BOCHA_API_KEY", &cfg.Search.BochaAPIKey)
	setStringEnv("TAVILY_API_KEY", &cfg.TavilyAPIKey)
}

// EffectiveEnableAutoCompress 返回是否启用自动压缩；config.json 省略该字段时与文档默认一致，为 true。
func (a AgentConfig) EffectiveEnableAutoCompress() bool {
	if a.EnableAutoCompress == nil {
		return true
	}
	return *a.EnableAutoCompress
}

// Load 加载配置：先从全局 config.json 读取基础值，再用环境变量覆盖。
// 这保证了：config.json 提供持久化配置，环境变量用于临时覆盖（如 CI/Docker）。
func Load() *Config {
	cfg := LoadFromFile(ConfigFilePath())
	if cfg == nil {
		cfg = &Config{}
	}
	return loadEffectiveConfig(cfg)
}

// LoadWithPath loads an explicitly selected config file with the same environment
// overrides and defaults as Load. A missing or invalid selected file is an error.
// LoadFromFile remains the raw reader used when editing persisted configuration.
func LoadWithPath(path string) (*Config, error) {
	cfg := LoadFromFile(path)
	if cfg == nil {
		return nil, fmt.Errorf("load config from %s", path)
	}
	return loadEffectiveConfig(cfg), nil
}

func loadEffectiveConfig(cfg *Config) *Config {
	applyEnvOverrides(cfg)

	// 填充 CLI 常用的默认值（仅在配置和环境变量都未设置时生效）
	// 注意: LLM Provider/BaseURL 不设默认值。
	// 首次启动时用户未配置任何 LLM，这里保持空值，避免创建指向 api.openai.com 的无意义 client。
	if cfg.Log.Level == "" {
		cfg.Log.Level = "info"
	}
	if cfg.Log.Format == "" {
		cfg.Log.Format = "json"
	}
	if cfg.Agent.WorkDir == "" {
		// ⚠️ 绝不能用相对路径（2026-09-16 事故线上复现的严重 bug）：
		// Agent.WorkDir 是 **per-user workspace 的根** ——
		//   {workDir}/.xbot/users/{uid}/workspace   （tools.UserWorkspaceRoot）
		// 也是 agent 文件工具/角色目录/插件 workDir 的基准。值为 "." 时会产出
		// **相对工作区**（`.xbot/users/<uid>/workspace`）：用户的会话 cwd 不再是
		// 他创建会话时选择的绝对路径，且各级目录全部 `no such file or directory`
		// （活日志实证：dir=.xbot/users/web-4/workspace/agents）。
		// 缺省回落到**用户 home 的绝对路径**；仅在拿不到 home 时才退回 "."（保底）。
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			cfg.Agent.WorkDir = home
		} else {
			cfg.Agent.WorkDir = "."
		}
	}
	if cfg.Agent.PromptFile == "" {
		cfg.Agent.PromptFile = "prompt.md"
	}
	// max_concurrency default is NOT applied here: the knob has a single
	// persisted source (canonical user_settings row) and its fallback lives in
	// the agent/llm layers (llm.DefaultLLMConcurrency).
	if cfg.Agent.MCPInactivityTimeout == 0 {
		cfg.Agent.MCPInactivityTimeout = 30 * Minute
	}
	if cfg.Agent.MCPCleanupInterval == 0 {
		cfg.Agent.MCPCleanupInterval = 5 * Minute
	}
	if cfg.Agent.SessionCacheTimeout == 0 {
		cfg.Agent.SessionCacheTimeout = 24 * Hour
	}
	if cfg.Agent.InteractiveSessionTTL == 0 {
		// 与 agent.defaultInteractiveSessionTTL 保持一致（30m）：配置缺省时
		// 行为必须与硬编码时代逐字节相同。
		cfg.Agent.InteractiveSessionTTL = 30 * Minute
	}
	if cfg.Agent.LLMRetryAttempts == 0 {
		cfg.Agent.LLMRetryAttempts = 5
	}
	if cfg.Agent.LLMRetryDelay == 0 {
		cfg.Agent.LLMRetryDelay = 1 * Second
	}
	if cfg.Agent.LLMRetryMaxDelay == 0 {
		cfg.Agent.LLMRetryMaxDelay = 30 * Second
	}
	if cfg.Agent.LLMRetryTimeout == 0 {
		cfg.Agent.LLMRetryTimeout = 120 * Second
	}
	if cfg.Sandbox.Mode == "" {
		cfg.Sandbox.Mode = "none"
	}
	if cfg.Sandbox.IdleTimeout == 0 {
		cfg.Sandbox.IdleTimeout = 30 * Minute
	}
	if cfg.Sandbox.WSPort == 0 {
		cfg.Sandbox.WSPort = 8080
	}
	if cfg.Agent.MemoryProvider == "" {
		// 用户决策 2026-09-16：缺省应为内置 **xbot** 记忆（原缺省为 "flat"）。
		// 注册的 provider 见 memory/{xbot,flat,letta}；memory.CreateProvider 对
		// 未注册名返回 nil（届时无记忆能力），所以缺省必须落在已注册的 xbot 上。
		cfg.Agent.MemoryProvider = "xbot"
	}
	if cfg.OAuth.Host == "" {
		cfg.OAuth.Host = "127.0.0.1"
	}
	if cfg.OAuth.Port == 0 {
		cfg.OAuth.Port = 8081
	}
	if cfg.Web.Host == "" {
		cfg.Web.Host = "0.0.0.0"
	}
	if cfg.Web.Port == 0 {
		cfg.Web.Port = 8082
	}
	// Push defaults: only fill fields for providers that are explicitly
	// configured (a nil pointer means "not configured", never auto-enable).
	if cfg.Push.FCM != nil {
		if cfg.Push.FCM.Mode == "" {
			cfg.Push.FCM.Mode = "data"
		}
		if cfg.Push.FCM.CredentialsFile == "" {
			cfg.Push.FCM.CredentialsFile = filepath.Join(XbotHome(), "fcm-service-account.json")
		}
	}
	if cfg.Push.APNs != nil && cfg.Push.APNs.Env == "" {
		cfg.Push.APNs.Env = "production"
	}
	if cfg.EventWebhook.Host == "" {
		cfg.EventWebhook.Host = "0.0.0.0"
	}
	if cfg.EventWebhook.Port == 0 {
		cfg.EventWebhook.Port = 8090
	}
	if cfg.EventWebhook.MaxBodySize == 0 {
		cfg.EventWebhook.MaxBodySize = 1 << 20 // 1 MB
	}
	if cfg.EventWebhook.RateLimit == 0 {
		cfg.EventWebhook.RateLimit = 60
	}
	if cfg.PProf.Host == "" {
		cfg.PProf.Host = "localhost"
	}
	if cfg.PProf.Port == 0 {
		cfg.PProf.Port = 6060
	}
	if cfg.Embedding.MaxTokens == 0 {
		cfg.Embedding.MaxTokens = 2048
	}
	if cfg.Agent.MaxContextTokens == 0 {
		cfg.Agent.MaxContextTokens = DefaultMaxContextTokens
	}
	// Plugin system defaults to enabled (IsEnabled() returns true when Enabled is nil).
	// Explicitly set "enabled": false to disable.
	if cfg.Agent.CompressionThreshold == 0 {
		cfg.Agent.CompressionThreshold = 0.9
	}
	if cfg.Agent.MaxSubAgentDepth == 0 {
		cfg.Agent.MaxSubAgentDepth = 6
	}
	// Server.Host/Port defaults follow Web.Host/Port since all traffic
	// (HTTP API, WebSocket, runner WS) goes through the same port.
	// Keeping them in sync avoids confusion.
	if cfg.Server.Host == "" {
		cfg.Server.Host = cfg.Web.Host // "0.0.0.0"
	}
	if cfg.Server.Port == 0 {
		cfg.Server.Port = cfg.Web.Port // 8082
	}
	if cfg.Server.ReadTimeout == 0 {
		cfg.Server.ReadTimeout = 30 * Second
	}
	if cfg.Server.WriteTimeout == 0 {
		cfg.Server.WriteTimeout = 120 * Second
	}
	if cfg.Admin.ChatID == "" {
		cfg.Admin.ChatID = getAdminChatID()
	}

	return cfg
}

// DefaultRunnerWSPort is the port the RemoteSandbox (the endpoint runners dial)
// listens on when Sandbox.WSPort is unset. Keep in sync with SandboxRouter.
const DefaultRunnerWSPort = 8080

// PublicWSAddr returns the WebSocket address runners should connect to.
//
// ⚠️ 该地址必须指向**真正提供 runner 协议的那个监听**：`RemoteSandbox`（`/ws`），
// 它监听 `Sandbox.WSPort`（默认 DefaultRunnerWSPort）—— **不是** `Server.Port`。
// 历史 bug（用户实机 2026-09-18「目标机器 当前离线」）：这里用 `Server.Port`（该部署里是
// 8089，但 `xbot-cli serve` 从未在该端口监听）铸出 `ws://…:8089/ws`，runner 拨打的
// 是一个**死端口**，于是隧道/鉴权都对也永远连不上；而真实端点在 8080
// （日志：`RemoteSandbox WebSocket server listening on 0.0.0.0:8080`）。
//
// Sandbox.PublicURL（显式配置）永远优先：NAT/端口映射场景需要它。
func (c *Config) PublicWSAddr() string {
	if c.Sandbox.PublicURL != "" {
		return c.Sandbox.PublicURL
	}
	port := c.Sandbox.WSPort
	if port == 0 {
		port = DefaultRunnerWSPort
	}
	return fmt.Sprintf("ws://%s:%d", c.Server.Host, port)
}

// RunnerEndpointDrift compares the runner address we ADVERTISE (PublicWSAddr —
// what `xbot-runner --server` is told to dial) with the address the runner
// endpoint ACTUALLY bound (RemoteSandbox.BoundAddr), and returns a human-readable
// warning when their ports differ; "" means consistent.
//
// ⛔ 为什么必须有这道自检（2026-09-18 用户实机事故的根因类别）：宣告地址与实际监听
// 端口一旦漂移（例如 `sandbox.public_url` 指向 web 端口 16000，而 runner 端点在 8080），
// 铸出的 `--server` 就指向**无人提供 runner 协议的端口** —— runner 会打到网页的 `/ws`
// 上拿到 401 ⇒ 日志里表现为 `websocket: bad handshake` 无限重连，而**没有任何一处报错**。
// 启动时显式比对，把"静默死地址"变成一条明确的 ERROR。
//
// 只比端口：host 差异是正常的（端点在 0.0.0.0，宣告用公网/内网 host）。
func (c *Config) RunnerEndpointDrift(boundAddr string) string {
	boundPort := portOf(boundAddr)
	advertisedPort := portOf(c.PublicWSAddr())
	if boundPort == 0 || advertisedPort == 0 {
		return "" // 无法解析（如 BoundAddr 为空）—— 不误报
	}
	if boundPort != advertisedPort {
		return fmt.Sprintf(
			"runner endpoint port drift: runners are told to dial %s (port %d) but the runner endpoint is bound on %s (port %d) — runners will hit whatever else listens on port %d (e.g. the web UI, which answers 401 ⇒ websocket: bad handshake). Fix: unset/align sandbox.public_url, or set sandbox.ws_port=%d",
			c.PublicWSAddr(), advertisedPort, boundAddr, boundPort, advertisedPort, boundPort,
		)
	}
	return ""
}

// portOf extracts the port from "host:port", "ws://host:port" or "ws://host:port/path".
func portOf(addr string) int {
	s := addr
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	i := strings.LastIndexByte(s, ':')
	if i < 0 {
		return 0
	}
	p, err := strconv.Atoi(s[i+1:])
	if err != nil {
		return 0
	}
	return p
}

// getAdminChatID 获取管理员会话 ID，实现回退逻辑
// 优先读取 ADMIN_CHAT_ID，如果为空则回退到 STARTUP_NOTIFY_CHAT_ID
func getAdminChatID() string {
	if adminChatID := os.Getenv("ADMIN_CHAT_ID"); adminChatID != "" {
		return adminChatID
	}
	return os.Getenv("STARTUP_NOTIFY_CHAT_ID")
}
