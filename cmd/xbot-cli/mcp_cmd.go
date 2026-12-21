package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"xbot/tools"
	"xbot/version"
)

// runMCPCommand handles `xbot-cli mcp <serve|list|add|remove>`.
func runMCPCommand(args []string) error {
	if len(args) == 0 {
		printMCPHelp()
		return nil
	}
	switch args[0] {
	case "serve":
		return runMCPServe(args[1:])
	case "list", "ls":
		return runMCPList(args[1:])
	case "add":
		return runMCPAdd(args[1:])
	case "remove", "rm":
		return runMCPRemove(args[1:])
	case "-h", "--help", "help":
		printMCPHelp()
		return nil
	default:
		return fmt.Errorf("unknown mcp subcommand %q (want serve, list, add, or remove)", args[0])
	}
}

func printMCPHelp() {
	fmt.Println(`Usage: xbot-cli mcp <subcommand>

Subcommands:
  serve [--workspace DIR]                 Expose xbot read/search tools as a stdio MCP server
  list  [--project]                       List configured MCP servers in mcp.json
  add   <name> -- <cmd> [args...]         Add a stdio MCP server
  add   <name> --url <http-url>           Add an HTTP/SSE MCP server
  remove <name> [--project]               Remove a configured MCP server`)
}

func resolveMCPConfigPath(project bool) string {
	if project {
		cwd, _ := os.Getwd()
		return filepath.Join(cwd, ".xbot", "mcp.json")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".xbot", "mcp.json")
}

func loadOrInitMCPConfig(path string) (*tools.MCPConfig, error) {
	cfg, err := tools.LoadMCPConfig(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &tools.MCPConfig{MCPServers: make(map[string]tools.MCPServerConfig)}, nil
		}
		return nil, err
	}
	return cfg, nil
}

func saveMCPConfig(path string, cfg *tools.MCPConfig) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

func runMCPList(args []string) error {
	project := false
	for _, a := range args {
		if a == "--project" || a == "-p" {
			project = true
		}
	}
	path := resolveMCPConfigPath(project)
	cfg, err := loadOrInitMCPConfig(path)
	if err != nil {
		return err
	}
	if len(cfg.MCPServers) == 0 {
		fmt.Printf("No MCP servers configured in %s\n", path)
		return nil
	}
	names := make([]string, 0, len(cfg.MCPServers))
	for k := range cfg.MCPServers {
		names = append(names, k)
	}
	sort.Strings(names)
	fmt.Printf("MCP servers (%s):\n", path)
	for _, name := range names {
		s := cfg.MCPServers[name]
		enabled := "enabled"
		if s.Enabled != nil && !*s.Enabled {
			enabled = "disabled"
		}
		if s.URL != "" {
			fmt.Printf("  - %-20s [http, %s] %s\n", name, enabled, s.URL)
		} else {
			fmt.Printf("  - %-20s [stdio, %s] %s %s\n", name, enabled, s.Command, strings.Join(s.Args, " "))
		}
	}
	return nil
}

func runMCPAdd(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: xbot-cli mcp add <name> [--project] (--url <url> | -- <cmd> [args...])")
	}
	name := strings.TrimSpace(args[0])
	if name == "" {
		return fmt.Errorf("server name is required")
	}
	project := false
	var url string
	var cmdParts []string
	for i := 1; i < len(args); i++ {
		if args[i] == "--" {
			cmdParts = args[i+1:]
			break
		}
		switch args[i] {
		case "--project", "-p":
			project = true
		case "--url":
			if i+1 >= len(args) {
				return fmt.Errorf("--url requires a value")
			}
			i++
			url = args[i]
		default:
			cmdParts = args[i:]
			i = len(args)
		}
	}
	if url == "" && len(cmdParts) == 0 {
		return fmt.Errorf("must provide either --url <url> or a stdio command")
	}
	path := resolveMCPConfigPath(project)
	cfg, err := loadOrInitMCPConfig(path)
	if err != nil {
		return err
	}
	t := true
	entry := tools.MCPServerConfig{Enabled: &t}
	if url != "" {
		entry.URL = url
	} else {
		entry.Command = cmdParts[0]
		if len(cmdParts) > 1 {
			entry.Args = cmdParts[1:]
		}
	}
	cfg.MCPServers[name] = entry
	if err := saveMCPConfig(path, cfg); err != nil {
		return err
	}
	fmt.Printf("Added MCP server %q to %s\n", name, path)
	return nil
}

func runMCPRemove(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: xbot-cli mcp remove <name> [--project]")
	}
	name := args[0]
	project := false
	for _, a := range args[1:] {
		if a == "--project" || a == "-p" {
			project = true
		}
	}
	path := resolveMCPConfigPath(project)
	cfg, err := loadOrInitMCPConfig(path)
	if err != nil {
		return err
	}
	if _, ok := cfg.MCPServers[name]; !ok {
		return fmt.Errorf("MCP server %q not found in %s", name, path)
	}
	delete(cfg.MCPServers, name)
	if err := saveMCPConfig(path, cfg); err != nil {
		return err
	}
	fmt.Printf("Removed MCP server %q from %s\n", name, path)
	return nil
}

// runMCPServe runs xbot as a pure-Go stdio MCP server exposing workspace
// read/grep/glob tools to any MCP host (Claude Code, Cursor, IDEs).
func runMCPServe(args []string) error {
	workspace, _ := os.Getwd()
	for i := 0; i < len(args); i++ {
		if (args[i] == "--workspace" || args[i] == "-w") && i+1 < len(args) {
			i++
			workspace = args[i]
		}
	}
	if abs, err := filepath.Abs(workspace); err == nil {
		workspace = abs
	}

	server := newXbotMCPServer(workspace)
	return server.Run(context.Background(), &mcp.StdioTransport{})
}

func newXbotMCPServer(workspace string) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "xbot",
		Version: version.Version,
	}, nil)

	type readArgs struct {
		Path     string `json:"path"`
		Offset   int    `json:"offset,omitempty"`
		MaxLines int    `json:"max_lines,omitempty"`
	}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "xbot_read",
		Description: "Read a file in the xbot workspace with line numbers.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args readArgs) (*mcp.CallToolResult, any, error) {
		payload, _ := json.Marshal(args)
		tctx := &tools.ToolContext{Ctx: ctx, WorkspaceRoot: workspace, CurrentDir: workspace}
		res, err := (&tools.ReadTool{}).Execute(tctx, string(payload))
		if err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil, nil
		}
		return &mcp.CallToolResult{IsError: res.IsError, Content: []mcp.Content{&mcp.TextContent{Text: res.Summary}}}, nil, nil
	})

	type grepArgs struct {
		Pattern    string `json:"pattern"`
		Path       string `json:"path,omitempty"`
		Include    string `json:"include,omitempty"`
		OutputMode string `json:"output_mode,omitempty"`
		HeadLimit  int    `json:"head_limit,omitempty"`
	}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "xbot_grep",
		Description: "Search workspace files with regex (.gitignore-aware, pure-Go fallback).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args grepArgs) (*mcp.CallToolResult, any, error) {
		payload, _ := json.Marshal(args)
		tctx := &tools.ToolContext{Ctx: ctx, WorkspaceRoot: workspace, CurrentDir: workspace}
		res, err := (&tools.GrepTool{}).Execute(tctx, string(payload))
		if err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil, nil
		}
		return &mcp.CallToolResult{IsError: res.IsError, Content: []mcp.Content{&mcp.TextContent{Text: res.Summary}}}, nil, nil
	})

	type globArgs struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path,omitempty"`
	}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "xbot_glob",
		Description: "Find workspace files matching a glob pattern sorted by modification time.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args globArgs) (*mcp.CallToolResult, any, error) {
		payload, _ := json.Marshal(args)
		tctx := &tools.ToolContext{Ctx: ctx, WorkspaceRoot: workspace, CurrentDir: workspace}
		res, err := (&tools.GlobTool{}).Execute(tctx, string(payload))
		if err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil, nil
		}
		return &mcp.CallToolResult{IsError: res.IsError, Content: []mcp.Content{&mcp.TextContent{Text: res.Summary}}}, nil, nil
	})

	return server
}

// runInitCommand inspects the current repository and writes a starter AGENTS.md
// so coding agents immediately know build/test commands and project structure.
func runInitCommand(args []string) error {
	force := false
	dir, _ := os.Getwd()
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--force", "-f":
			force = true
		case "--dir", "-d":
			if i+1 < len(args) {
				i++
				dir = args[i]
			}
		}
	}
	target := filepath.Join(dir, "AGENTS.md")
	if !force {
		if _, err := os.Stat(target); err == nil {
			return fmt.Errorf("%s already exists (use --force to overwrite)", target)
		}
	}

	content := generateStarterAgentsMD(dir)
	if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
		return err
	}
	fmt.Printf("Generated %s\n", target)
	return nil
}

func generateStarterAgentsMD(dir string) string {
	projectName := filepath.Base(dir)
	var stacks []string
	var cmds []string

	exists := func(rel string) bool {
		_, err := os.Stat(filepath.Join(dir, rel))
		return err == nil
	}

	if exists("go.mod") {
		stacks = append(stacks, "Go")
		cmds = append(cmds, "- Build: `go build ./...`", "- Test: `go test -race ./...`")
	}
	if exists("package.json") {
		stacks = append(stacks, "Node.js / TypeScript")
		cmds = append(cmds, "- Build: `npm run build`", "- Test: `npm test`")
	}
	if exists("Cargo.toml") {
		stacks = append(stacks, "Rust")
		cmds = append(cmds, "- Build: `cargo build`", "- Test: `cargo test`")
	}
	if exists("pyproject.toml") || exists("requirements.txt") {
		stacks = append(stacks, "Python")
		cmds = append(cmds, "- Test: `pytest`")
	}
	if exists("Makefile") {
		cmds = append(cmds, "- Make targets: inspect `Makefile`")
	}
	if len(stacks) == 0 {
		stacks = append(stacks, "General")
	}
	if len(cmds) == 0 {
		cmds = append(cmds, "- Fill in your build, lint, and test commands here.")
	}

	var topDirs []string
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && e.Name() != "node_modules" && e.Name() != "vendor" {
				topDirs = append(topDirs, e.Name()+"/")
			}
		}
		sort.Strings(topDirs)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s — Agent Instructions\n\n", projectName)
	fmt.Fprintf(&sb, "## Tech Stack\n- %s\n\n", strings.Join(stacks, ", "))
	sb.WriteString("## Build & Verification Commands\n")
	for _, c := range cmds {
		sb.WriteString(c + "\n")
	}
	if len(topDirs) > 0 {
		sb.WriteString("\n## Top-Level Directories\n")
		for _, d := range topDirs {
			fmt.Fprintf(&sb, "- `%s`\n", d)
		}
	}
	sb.WriteString("\n## Conventions\n- Keep changes minimal, tested, and consistent with existing module boundaries.\n- Add modular rules under `.xbot/rules/*.md` for subsystem-specific instructions.\n")
	return sb.String()
}
