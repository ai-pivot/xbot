package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	log "xbot/logger"

	"xbot/llm"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCPServerConfig 单个 MCP Server 的配置
type MCPServerConfig struct {
	Command        string            `json:"command,omitempty"`          // 可执行文件路径（stdio 模式）
	Args           []string          `json:"args,omitempty"`             // 命令行参数（stdio 模式）
	Env            map[string]string `json:"env,omitempty"`              // 环境变量
	URL            string            `json:"url,omitempty"`              // HTTP MCP URL（http 模式）
	Headers        map[string]string `json:"headers,omitempty"`          // HTTP 请求头
	BearerToken    string            `json:"bearer_token,omitempty"`     // OAuth / API Bearer token（HTTP 模式）
	BearerTokenEnv string            `json:"bearer_token_env,omitempty"` // 从环境变量读取 Bearer token
	Enabled        *bool             `json:"enabled,omitempty"`          // 是否启用（默认 true）
	Instructions   string            `json:"instructions,omitempty"`     // MCP 服务器使用说明（fallback，当服务器不返回时使用）
}

// MCPConfig MCP 配置文件结构
type MCPConfig struct {
	MCPServers map[string]MCPServerConfig `json:"mcpServers"`
}

// mcpConnection MCP 连接封装
type mcpConnection struct {
	name         string
	session      *mcp.ClientSession
	tools        []*mcp.Tool
	instructions string // from server's InitializeResult
}

// MCPServerCatalogEntry 单个 MCP Server 的目录条目（用于系统提示词中的轻量展示）
type MCPServerCatalogEntry struct {
	Name         string   // Server 名称
	Instructions string   // Server 初始化返回的使用说明
	ToolNames    []string // 工具名称列表（不含参数信息）
}

// sharedMCPClient is a singleton MCP client shared across all connections.
// The official SDK separates Client (long-lived) from ClientSession (per-connection).
var sharedMCPClient = mcp.NewClient(&mcp.Implementation{
	Name:    "xbot",
	Version: "1.0.0",
}, nil)

// resolveCommand resolves a command name to an absolute path using the given PATH.
// If the command already contains a path separator or cannot be found, it is
// returned as-is (exec.Command will report the error later).
// This is necessary because exec.Command uses the *process* PATH for lookup,
// not cmd.Env, so when xbot runs as a service with a minimal PATH (e.g. without
// nvm), commands like "npx" are not found even though cmd.Env contains the
// correct PATH.
func resolveCommand(cmd string, pathEnv string) string {
	// Already an absolute or relative path — leave as-is.
	if strings.Contains(cmd, "/") {
		return cmd
	}
	if pathEnv == "" {
		return cmd
	}
	// Search each PATH entry manually.
	for _, dir := range strings.Split(pathEnv, ":") {
		if dir == "" {
			continue
		}
		candidate := dir + "/" + cmd
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			// Check executable bit on Unix.
			if fi.Mode().Perm()&0111 != 0 {
				return candidate
			}
		}
	}
	return cmd
}

// extractEnvValue extracts the value of a key from a KEY=VALUE env slice.
func extractEnvValue(env []string, key string) string {
	prefix := key + "="
	for _, e := range env {
		if strings.HasPrefix(e, prefix) {
			return e[len(prefix):]
		}
	}
	return ""
}

// safeDefaultPATH is the standard system PATH used for MCP server processes
// instead of leaking the host's full PATH.
const safeDefaultPATH = "/usr/local/bin:/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin"

// npmQuietEnv suppresses npm/npx diagnostic output (audit warnings, fund
// messages, update notices) that would otherwise contaminate the JSON-RPC
// stdio channel and cause parse errors.
var npmQuietEnv = []string{
	"NPM_CONFIG_UPDATE_NOTIFIER=false",
	"NPM_CONFIG_AUDIT=false",
	"NPM_CONFIG_FUND=false",
	"NPM_CONFIG_LOGLEVEL=error",
	"NO_UPDATE_NOTIFIER=1",
}

// BuildStdioEnv builds the env list from MCP config.
// PATH is built from .xbot/bin (if exists) + user-configured PATH (if any).
// buildMinimalExecEnv will merge this with the login shell's PATH.
func BuildStdioEnv(cfg MCPServerConfig, configPath string) []string {
	var envList []string
	for k, v := range cfg.Env {
		envList = append(envList, fmt.Sprintf("%s=%s", k, v))
	}

	// Suppress npm/npx diagnostic output to prevent stdout contamination.
	envList = append(envList, npmQuietEnv...)

	pathParts := []string{}
	if binDir := resolveXbotBinDir(configPath); binDir != "" {
		pathParts = append(pathParts, binDir)
		// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
		log.WithField("bin_dir", binDir).Debug("Added .xbot/bin to MCP server PATH")
	}
	if len(pathParts) > 0 {
		envList = append(envList, fmt.Sprintf("PATH=%s", strings.Join(pathParts, ":")))
	}

	return envList
}

// secretKeyPrefixes are environment variable name prefixes that must never be forwarded
// to MCP server child processes (secrets, credentials, tokens).
var secretKeyPrefixes = []string{
	"LLM_", "OPENAI_", "ANTHROPIC_", "GEMINI_", "DEEPSEEK_",
	"FEISHU_", "QQ_", "DINGTALK_",
	"AWS_", "AZURE_", "GOOGLE_",
	"GITHUB_TOKEN", "GITLAB_TOKEN",
	"SLACK_", "DISCORD_", "TELEGRAM_",
	"DATABASE_URL", "REDIS_URL", "MONGO_",
}

func isSecretKey(key string) bool {
	for _, prefix := range secretKeyPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// buildMinimalExecEnv constructs the environment for MCP server processes.
// It uses a login shell (bash -l) to capture the full user environment (PATH, GOPATH,
// GOROOT, etc.), then filters out secret keys and merges MCP-configured env vars.
// For PATH specifically, MCP-configured PATH entries are prepended to the login shell PATH
// so that .xbot/bin and user overrides take priority without losing the full shell PATH.
func buildMinimalExecEnv(envList []string) []string {
	// 1. Capture full environment from login shell
	loginEnv := getLoginShellEnv()

	// 2. Build base env from login shell, filtering out secrets
	envMap := make(map[string]string, len(loginEnv)+len(envList))
	for _, e := range loginEnv {
		if idx := strings.IndexByte(e, '='); idx > 0 {
			key := e[:idx]
			if !isSecretKey(key) {
				envMap[key] = e[idx+1:]
			}
		}
	}

	// 3. Merge MCP-configured env vars.
	// For PATH: prepend MCP PATH to login shell PATH (deduped).
	// For others: MCP value overrides login shell value.
	var mcpPATHParts []string
	for _, e := range envList {
		if idx := strings.IndexByte(e, '='); idx > 0 {
			key := e[:idx]
			val := e[idx+1:]
			if isSecretKey(key) {
				continue // never forward secrets
			}
			if key == "PATH" {
				// Collect MCP PATH parts; will be prepended later
				mcpPATHParts = append(mcpPATHParts, strings.Split(val, ":")...)
			} else {
				envMap[key] = val
			}
		}
	}

	// 4. Build final env list with merged PATH
	env := make([]string, 0, len(envMap)+1)

	// Collect login shell PATH parts
	var loginPATHParts []string
	if loginPATH, ok := envMap["PATH"]; ok {
		loginPATHParts = strings.Split(loginPATH, ":")
		delete(envMap, "PATH") // will be re-added with merged value
	}

	// Merge PATH: MCP parts first (highest priority), then login shell parts (deduped)
	seen := make(map[string]bool)
	var mergedParts []string
	for _, part := range mcpPATHParts {
		if part != "" && !seen[part] {
			mergedParts = append(mergedParts, part)
			seen[part] = true
		}
	}
	for _, part := range loginPATHParts {
		if part != "" && !seen[part] {
			mergedParts = append(mergedParts, part)
			seen[part] = true
		}
	}
	if len(mergedParts) == 0 {
		mergedParts = []string{safeDefaultPATH}
	}
	env = append(env, "PATH="+strings.Join(mergedParts, ":"))

	// Add remaining env vars (sorted for determinism)
	for k, v := range envMap {
		env = append(env, k+"="+v)
	}

	return env
}

// getLoginShellEnv runs a login shell command to capture the full environment.
// It uses the same shell detection and argument logic as the Shell tool:
//
//	zsh:  zsh -c "source ~/.zshrc 2>/dev/null; env -0"
//	bash: bash -l -c "env -0"
//
// This ensures nvm and other user-configured tools are visible in PATH.
// Windows: powershell.exe -Command "[Environment]::GetEnvironmentVariables() | ..."
// Returns empty slice on failure (caller will use fallback).
func getLoginShellEnv() []string {
	ctx, cancel := context.WithTimeout(context.Background(), LoginShellEnvTimeout)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		// PowerShell: list env vars as KEY=VALUE lines
		cmd = exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-Command",
			"Get-ChildItem Env: | ForEach-Object { $_.Name + '=' + $_.Value }")
	} else {
		// Use the same shell detection as Shell tool (defaultShell + LoginShellArgs).
		shell := defaultShell()
		args := LoginShellArgs(shell, "env -0")
		cmd = exec.CommandContext(ctx, args[0], args[1:]...)
	}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = nil // discard stderr (shell startup noise)

	if err := cmd.Run(); err != nil {
		log.WithError(err).Warn("Failed to capture login shell env for MCP, using safe defaults")
		return nil
	}

	// Parse output
	output := stdout.Bytes()
	if len(output) == 0 {
		return nil
	}

	var env []string
	if runtime.GOOS == "windows" {
		// PowerShell outputs newline-delimited KEY=VALUE lines
		scanner := bufio.NewScanner(bytes.NewReader(output))
		for scanner.Scan() {
			line := scanner.Text()
			if strings.IndexByte(line, '=') > 0 {
				env = append(env, line)
			}
		}
	} else {
		// Unix: null-delimited output
		for len(output) > 0 {
			idx := bytes.IndexByte(output, 0)
			if idx < 0 {
				idx = len(output)
			}
			line := string(output[:idx])
			if idx2 := strings.IndexByte(line, '='); idx2 > 0 {
				env = append(env, line)
			}
			if idx >= len(output) {
				break
			}
			output = output[idx+1:]
		}
	}

	slices.Sort(env)
	return env
}

// resolveXbotBinDir 从 configPath 推断 .xbot/bin 目录（存在才返回）

// resolveXbotBinDir 从 configPath 推断 .xbot/bin 目录（存在才返回）
func resolveXbotBinDir(configPath string) string {
	if configPath == "" {
		return ""
	}

	dir := filepath.Dir(configPath) // e.g. /workdir/.xbot 或 /workdir

	// 如果 configPath 在 .xbot/ 目录下，bin 目录就在同一级
	var binDir string
	// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
	if strings.HasSuffix(dir, string(filepath.Separator)+".xbot") || filepath.Base(dir) == ".xbot" {
		binDir = filepath.Join(dir, "bin")
	} else {
		// configPath 在 workDir 根目录，如 /workdir/mcp.json
		// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
		binDir = filepath.Join(dir, ".xbot", "bin")
	}

	// 仅在目录存在时返回
	if info, err := os.Stat(binDir); err == nil && info.IsDir() {
		return binDir
	}
	return ""
}

// ConnectStdioServer 连接 stdio 模式的 MCP Server（公共函数）
// Returns a ClientSession (auto-initialized) and the session itself for closing.
func ConnectStdioServer(ctx context.Context, cfg MCPServerConfig, configPath, workspaceRoot, sessionKey, serverName string) (*mcp.ClientSession, error) {
	envList := BuildStdioEnv(cfg, configPath)

	sandbox := GetSandbox()

	// Resolve the session's sandbox if using a router.
	if resolver, ok := sandbox.(SandboxResolver); ok && sessionKey != "" {
		sandbox = resolver.SandboxForSession(sessionKey)
	}

	var execCmd *exec.Cmd
	switch sandbox.Name() {
	case "remote":
		rs, ok := sandbox.(*RemoteSandbox)
		if !ok {
			return nil, fmt.Errorf("remote sandbox type assertion failed")
		}
		transport := &RemoteStdioTransport{
			Sandbox:    rs,
			SessionKey: sessionKey,
			StreamID:   generateID(),
			Command:    cfg.Command,
			Args:       cfg.Args,
			Env:        envList,
			Dir:        "",
			ServerName: serverName,
		}
		connectCtx, cancel := context.WithTimeout(ctx, MCPConnectTimeout)
		defer cancel()
		session, err := sharedMCPClient.Connect(connectCtx, transport, nil)
		if err != nil {
			return nil, fmt.Errorf("connect remote stdio: %w", err)
		}
		return session, nil
	default:
		// None 模式：直接本地执行
		// Build environment first so we can use its PATH to resolve the command.
		childEnv := buildMinimalExecEnv(envList)
		childPATH := extractEnvValue(childEnv, "PATH")
		resolvedCmd := resolveCommand(cfg.Command, childPATH)
		execCmd = exec.Command(resolvedCmd, cfg.Args...)
		execCmd.Env = childEnv
	}

	// StderrPipe returns a reader that is closed automatically when the process exits,
	// so the drainStderr goroutine will not leak.
	stderrPipe, err := execCmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("stderr pipe: %w", err)
	}
	go drainStderr(serverName, stderrPipe)

	transport := &mcp.CommandTransport{
		Command:           execCmd,
		TerminateDuration: 5 * time.Second,
	}

	connectCtx, cancel := context.WithTimeout(ctx, MCPConnectTimeout)
	defer cancel()

	session, err := sharedMCPClient.Connect(connectCtx, transport, nil)
	if err != nil {
		return nil, fmt.Errorf("connect stdio: %w", err)
	}

	return session, nil
}

// drainStderr reads lines from an MCP server's stderr and logs them.
// The reader is expected to close when the process exits.
func drainStderr(serverName string, r io.Reader) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) != "" {
			log.WithField("mcp_server", serverName).Warn(line)
		}
	}
	if err := scanner.Err(); err != nil {
		log.WithError(err).WithField("mcp_server", serverName).Debug("stderr reader closed")
	}
}

// resolveMCPHTTPHeaders merges explicit Headers with any configured BearerToken / BearerTokenEnv.
func resolveMCPHTTPHeaders(cfg MCPServerConfig) map[string]string {
	out := make(map[string]string, len(cfg.Headers)+1)
	for k, v := range cfg.Headers {
		out[k] = v
	}
	token := strings.TrimSpace(cfg.BearerToken)
	if token == "" && strings.TrimSpace(cfg.BearerTokenEnv) != "" {
		token = strings.TrimSpace(os.Getenv(strings.TrimSpace(cfg.BearerTokenEnv)))
	}
	if token != "" {
		hasAuth := false
		for k := range out {
			if strings.EqualFold(k, "Authorization") {
				hasAuth = true
				break
			}
		}
		if !hasAuth {
			out["Authorization"] = "Bearer " + token
		}
	}
	return out
}

// ConnectHTTPServer 连接 HTTP 模式的 MCP Server（公共函数）
func ConnectHTTPServer(ctx context.Context, cfg MCPServerConfig) (*mcp.ClientSession, error) {
	connectCtx, cancel := context.WithTimeout(ctx, MCPConnectTimeout)
	defer cancel()

	headers := resolveMCPHTTPHeaders(cfg)

	// Try Streamable HTTP first (POST-based, the MCP spec default).
	streamableTransport := &mcp.StreamableClientTransport{
		Endpoint: cfg.URL,
	}
	if len(headers) > 0 {
		streamableTransport.HTTPClient = newHeaderInjectorClient(headers)
	}
	session, err := sharedMCPClient.Connect(connectCtx, streamableTransport, nil)
	if err == nil {
		return session, nil
	}

	// Fall back to SSE transport (GET-based). Some MCP servers (e.g. BigModel)
	// only support SSE, not Streamable HTTP — they return 400 on POST.
	sseEndpoint := cfg.URL
	// If the URL ends with /mcp, try /sse as the SSE endpoint.
	if strings.HasSuffix(sseEndpoint, "/mcp") {
		sseEndpoint = strings.TrimSuffix(sseEndpoint, "/mcp") + "/sse"
	}
	sseTransport := &mcp.SSEClientTransport{
		Endpoint: sseEndpoint,
	}
	if len(headers) > 0 {
		sseTransport.HTTPClient = newHeaderInjectorClient(headers)
	}
	session, err = sharedMCPClient.Connect(connectCtx, sseTransport, nil)
	if err != nil {
		return nil, fmt.Errorf("connect HTTP (tried Streamable at %s and SSE at %s): %w", cfg.URL, sseEndpoint, err)
	}

	return session, nil
}

// IsProcessExitError 判断是否为子进程退出错误（如 "exit status 1"）
func IsProcessExitError(err error) bool {
	if err == nil {
		return false
	}
	errStr := err.Error()
	return strings.Contains(errStr, "exit status") || strings.Contains(errStr, "signal:")
}

// MCPInitResult holds the result of MCP client initialization.
type MCPInitResult struct {
	Tools        []*mcp.Tool
	Instructions string
}

// InitializeMCPClient lists tools and extracts server instructions from an already-connected session.
// With the official SDK, Connect() auto-initializes; this function collects the results.
func InitializeMCPClient(ctx context.Context, session *mcp.ClientSession) (*MCPInitResult, error) {
	connectCtx, cancel := context.WithTimeout(ctx, MCPConnectTimeout)
	defer cancel()

	var tools []*mcp.Tool
	for tool, err := range session.Tools(connectCtx, nil) {
		if err != nil {
			return nil, fmt.Errorf("list tools: %w", err)
		}
		tools = append(tools, tool)
	}

	var instructions string
	if initResult := session.InitializeResult(); initResult != nil {
		instructions = initResult.Instructions
	}

	return &MCPInitResult{
		Tools:        tools,
		Instructions: instructions,
	}, nil
}

// ConvertMCPParams 将 MCP 参数转换为 LLM ToolParam 格式
// The official SDK's Tool.InputSchema is `any` (client-side: map[string]any).
func ConvertMCPParams(tool *mcp.Tool) []llm.ToolParam {
	return convertMCPParams(tool)
}

// convertMCPParams 将 MCP Tool 的 JSON Schema 参数转为 xbot ToolParam 列表
func convertMCPParams(tool *mcp.Tool) []llm.ToolParam {
	schema, ok := tool.InputSchema.(map[string]any)
	if !ok {
		return nil
	}

	props, _ := schema["properties"].(map[string]any)
	if props == nil {
		return nil
	}

	// 构建 required 集合
	requiredSet := make(map[string]bool)
	if reqList, ok := schema["required"].([]any); ok {
		for _, r := range reqList {
			if s, ok := r.(string); ok {
				requiredSet[s] = true
			}
		}
	}

	var params []llm.ToolParam
	for name, propRaw := range props {
		propMap, ok := propRaw.(map[string]any)
		if !ok {
			params = append(params, llm.ToolParam{
				Name:     name,
				Type:     "string",
				Required: requiredSet[name],
			})
			continue
		}

		paramType := "string"
		if t, ok := propMap["type"].(string); ok {
			paramType = t
		}

		desc := ""
		if d, ok := propMap["description"].(string); ok {
			desc = d
		}

		// 如果有 enum，附加到描述
		if enumVals, ok := propMap["enum"].([]any); ok && len(enumVals) > 0 {
			enumStrs := make([]string, len(enumVals))
			for i, v := range enumVals {
				enumStrs[i] = fmt.Sprintf("%v", v)
			}
			desc += fmt.Sprintf(" (options: %s)", strings.Join(enumStrs, ", "))
		}

		params = append(params, llm.ToolParam{
			Name:        name,
			Type:        paramType,
			Description: desc,
			Required:    requiredSet[name],
		})
	}
	return params
}

// formatMCPResultWithImages formats an MCP CallToolResult into text AND
// persists any *mcp.ImageContent (e.g. Playwright MCP screenshots) into the
// shared view_images store so they flow natively into ToolResult.Images for
// multimodal LLM inspection without polluting history with raw base64.
func formatMCPResultWithImages(result *mcp.CallToolResult, serverName string) (string, []ImageInjection) {
	if result == nil || len(result.Content) == 0 {
		return "(no output)", nil
	}

	var parts []string
	var images []ImageInjection
	for idx, c := range result.Content {
		switch v := c.(type) {
		case *mcp.TextContent:
			parts = append(parts, v.Text)
		case *mcp.ImageContent:
			if len(v.Data) > 0 {
				if inj, ok := persistMCPImage(v.Data, v.MIMEType, serverName, idx); ok {
					images = append(images, inj)
					parts = append(parts, fmt.Sprintf("[image: %s injected into visual context (%s)]", v.MIMEType, inj.Ref))
					continue
				}
			}
			parts = append(parts, fmt.Sprintf("[image: %s]", v.MIMEType))
		case *mcp.AudioContent:
			parts = append(parts, fmt.Sprintf("[audio: %s]", v.MIMEType))
		case *mcp.EmbeddedResource:
			data, _ := json.Marshal(v)
			parts = append(parts, string(data))
		default:
			data, _ := json.Marshal(c)
			parts = append(parts, string(data))
		}
	}
	return strings.Join(parts, "\n"), images
}

func persistMCPImage(raw []byte, mimeType, serverName string, idx int) (ImageInjection, bool) {
	dir, err := viewImagesDir()
	if err != nil {
		return ImageInjection{}, false
	}
	ext := "png"
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/jpeg", "image/jpg":
		ext = "jpg"
	case "image/webp":
		ext = "webp"
	case "image/gif":
		ext = "gif"
	}
	id := uuid.New().String()
	stored := filepath.Join(dir, id+"."+ext)
	if err := os.WriteFile(stored, raw, 0o644); err != nil {
		return ImageInjection{}, false
	}
	label := fmt.Sprintf("mcp_%s_%d.%s", serverName, idx+1, ext)
	if serverName == "" {
		label = fmt.Sprintf("mcp_image_%d.%s", idx+1, ext)
	}
	return ImageInjection{
		Ref:   "/api/files/viewimg/" + id + "." + ext,
		Label: label,
	}, true
}

// ListMCPResources returns all resources exposed by an MCP ClientSession.
func ListMCPResources(ctx context.Context, session *mcp.ClientSession) ([]*mcp.Resource, error) {
	if session == nil {
		return nil, fmt.Errorf("nil MCP session")
	}
	res, err := session.ListResources(ctx, &mcp.ListResourcesParams{})
	if err != nil {
		return nil, err
	}
	return res.Resources, nil
}

// ReadMCPResource reads a resource URI from an MCP ClientSession.
func ReadMCPResource(ctx context.Context, session *mcp.ClientSession, uri string) (*mcp.ReadResourceResult, error) {
	if session == nil {
		return nil, fmt.Errorf("nil MCP session")
	}
	return session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
}

// ListMCPPrompts lists prompt templates exposed by an MCP ClientSession.
func ListMCPPrompts(ctx context.Context, session *mcp.ClientSession) ([]*mcp.Prompt, error) {
	if session == nil {
		return nil, fmt.Errorf("nil MCP session")
	}
	res, err := session.ListPrompts(ctx, &mcp.ListPromptsParams{})
	if err != nil {
		return nil, err
	}
	return res.Prompts, nil
}

// GetMCPPrompt expands a named prompt from an MCP ClientSession.
func GetMCPPrompt(ctx context.Context, session *mcp.ClientSession, name string, args map[string]string) (*mcp.GetPromptResult, error) {
	if session == nil {
		return nil, fmt.Errorf("nil MCP session")
	}
	return session.GetPrompt(ctx, &mcp.GetPromptParams{Name: name, Arguments: args})
}

// LoadMCPConfig 从文件加载 MCP 配置
func LoadMCPConfig(configPath string) (*MCPConfig, error) {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}

	var config MCPConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("parse mcp.json: %w", err)
	}
	if config.MCPServers == nil {
		config.MCPServers = make(map[string]MCPServerConfig)
	}
	return &config, nil
}

// headerInjectorTransport wraps http.RoundTripper to inject custom headers.
type headerInjectorTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (t *headerInjectorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	return t.base.RoundTrip(req)
}

// newHeaderInjectorClient creates an http.Client that injects custom headers into every request.
func newHeaderInjectorClient(headers map[string]string) *http.Client {
	return &http.Client{
		Timeout: MCPConnectTimeout,
		Transport: &headerInjectorTransport{
			base:    http.DefaultTransport,
			headers: headers,
		},
	}
}
