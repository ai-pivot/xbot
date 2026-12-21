package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// PolicyRule defines a single declarative permission rule loaded from
// ~/.xbot/permissions.json or <workspace>/.xbot/permissions.json.
//
// Matching is pure-Go (zero CGo, linux/riscv64 compatible):
//   - Tool: exact name or "*" wildcard (case-insensitive)
//   - CommandPrefix: matches Shell/Terminal "command" arg prefix
//   - PathGlob: filepath.Match or prefix/contains match against file paths
//   - Domain: matches Fetch/WebFetch URL host
//   - Action: "allow", "ask", or "deny"
type PolicyRule struct {
	Tool          string `json:"tool"`
	CommandPrefix string `json:"command_prefix,omitempty"`
	PathGlob      string `json:"path_glob,omitempty"`
	Domain        string `json:"domain,omitempty"`
	Action        string `json:"action"` // "allow" | "ask" | "deny"
	Reason        string `json:"reason,omitempty"`
}

// PermissionPolicyFile is the on-disk schema of permissions.json.
type PermissionPolicyFile struct {
	Rules []PolicyRule `json:"rules"`
}

// PermissionPolicy evaluates ordered allow/ask/deny rules from global and
// workspace permissions.json files with mtime caching.
type PermissionPolicy struct {
	mu         sync.Mutex
	globalPath string
	cache      map[string]cachedPolicy
}

type cachedPolicy struct {
	mtime time.Time
	rules []PolicyRule
}

// NewPermissionPolicy creates a PermissionPolicy loader. If globalPath is
// empty it defaults to ~/.xbot/permissions.json.
func NewPermissionPolicy(globalPath string) *PermissionPolicy {
	if globalPath == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			globalPath = filepath.Join(home, ".xbot", "permissions.json")
		}
	}
	return &PermissionPolicy{
		globalPath: globalPath,
		cache:      make(map[string]cachedPolicy),
	}
}

func (p *PermissionPolicy) loadFile(path string) []PolicyRule {
	if path == "" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return nil
	}
	p.mu.Lock()
	if c, ok := p.cache[path]; ok && c.mtime.Equal(info.ModTime()) {
		p.mu.Unlock()
		return c.rules
	}
	p.mu.Unlock()

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var pf PermissionPolicyFile
	if err := json.Unmarshal(raw, &pf); err != nil {
		return nil
	}
	p.mu.Lock()
	p.cache[path] = cachedPolicy{mtime: info.ModTime(), rules: pf.Rules}
	p.mu.Unlock()
	return pf.Rules
}

// Evaluate checks workspace rules first, then global rules, returning the first
// matching decision (or nil if no rule matched).
func (p *PermissionPolicy) Evaluate(workspace, toolName string, toolInput map[string]any) *Result {
	if p == nil {
		return nil
	}
	var rules []PolicyRule
	if workspace != "" {
		rules = append(rules, p.loadFile(filepath.Join(workspace, ".xbot", "permissions.json"))...)
	}
	if p.globalPath != "" {
		rules = append(rules, p.loadFile(p.globalPath)...)
	}
	if len(rules) == 0 {
		return nil
	}
	return EvaluatePolicyRules(rules, toolName, toolInput, workspace)
}

// EvaluatePolicyRules evaluates an explicit rule slice against a tool call.
func EvaluatePolicyRules(rules []PolicyRule, toolName string, parsed map[string]any, cwd string) *Result {
	cmdStr, _ := parsed["command"].(string)
	cmdStr = strings.TrimSpace(cmdStr)
	urlStr, _ := parsed["url"].(string)
	paths := ExtractModifiedFiles(toolName, parsed, cwd)
	if len(paths) == 0 {
		if p, ok := parsed["path"].(string); ok && p != "" {
			paths = []string{p}
		}
	}

	for _, r := range rules {
		if !ruleMatchesTool(r.Tool, toolName) {
			continue
		}
		if r.CommandPrefix != "" && !strings.HasPrefix(cmdStr, r.CommandPrefix) {
			continue
		}
		if r.PathGlob != "" && !matchAnyPath(r.PathGlob, paths) {
			continue
		}
		if r.Domain != "" && !matchDomain(r.Domain, urlStr) {
			continue
		}
		reason := r.Reason
		switch strings.ToLower(strings.TrimSpace(r.Action)) {
		case "deny":
			if reason == "" {
				reason = fmt.Sprintf("Blocked by permissions.json deny rule for %s", toolName)
			}
			return &Result{Decision: "deny", Reason: reason}
		case "ask":
			if reason == "" {
				reason = fmt.Sprintf("Approval required by permissions.json for %s", toolName)
			}
			return &Result{Decision: "ask", Reason: reason}
		case "allow":
			return &Result{Decision: "allow", Reason: reason}
		}
	}
	return nil
}

func ruleMatchesTool(pattern, toolName string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" || pattern == "*" {
		return true
	}
	if strings.EqualFold(pattern, toolName) {
		return true
	}
	if ok, err := filepath.Match(strings.ToLower(pattern), strings.ToLower(toolName)); err == nil && ok {
		return true
	}
	return false
}

func matchAnyPath(glob string, paths []string) bool {
	glob = filepath.ToSlash(strings.TrimSpace(glob))
	for _, p := range paths {
		norm := filepath.ToSlash(strings.TrimSpace(p))
		if ok, err := filepath.Match(glob, norm); err == nil && ok {
			return true
		}
		if ok, err := filepath.Match(glob, filepath.Base(norm)); err == nil && ok {
			return true
		}
		if strings.HasSuffix(glob, "/**") {
			prefix := strings.TrimSuffix(glob, "/**")
			if norm == prefix || strings.HasPrefix(norm, prefix+"/") {
				return true
			}
		}
	}
	return false
}

func matchDomain(domain, rawURL string) bool {
	if rawURL == "" {
		return false
	}
	domain = strings.ToLower(strings.TrimSpace(domain))
	u := strings.ToLower(strings.TrimSpace(rawURL))
	u = strings.TrimPrefix(u, "https://")
	u = strings.TrimPrefix(u, "http://")
	if idx := strings.IndexAny(u, "/:?#"); idx >= 0 {
		u = u[:idx]
	}
	if u == domain || strings.HasSuffix(u, "."+domain) {
		return true
	}
	return false
}

// PermissionPolicyCallback returns a PreToolUse CallbackHook backed by
// ~/.xbot/permissions.json and <workspace>/.xbot/permissions.json.
func PermissionPolicyCallback(policy *PermissionPolicy) *CallbackHook {
	if policy == nil {
		policy = NewPermissionPolicy("")
	}
	return &CallbackHook{
		Name: "permission-policy",
		Fn: func(ctx context.Context, event Event) (*Result, error) {
			e, ok := event.(*PreToolUseEvent)
			if !ok {
				return nil, nil
			}
			return policy.Evaluate(e.CWD, e.ToolName_, e.ToolInput_), nil
		},
	}
}
