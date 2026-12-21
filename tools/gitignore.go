package tools

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

// gitIgnoreRule is a pure-Go, zero-CGo .gitignore pattern matcher so Grep and
// Glob respect repository ignore rules identically on Linux, macOS, Windows,
// and barebones RISC-V OS environments (no external `git` or `rg` required).
type gitIgnoreRule struct {
	pattern  string
	dirOnly  bool
	negated  bool
	anchored bool
	hasSlash bool
}

type gitIgnoreMatcher struct {
	root  string
	rules []gitIgnoreRule
}

func loadGitIgnoreMatcher(root string) *gitIgnoreMatcher {
	m := &gitIgnoreMatcher{root: filepath.Clean(root)}
	if root == "" {
		return m
	}
	f, err := os.Open(filepath.Join(root, ".gitignore"))
	if err != nil {
		return m
	}
	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r\n")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		rule := gitIgnoreRule{}
		if strings.HasPrefix(trimmed, "!") {
			rule.negated = true
			trimmed = trimmed[1:]
		}
		if strings.HasSuffix(trimmed, "/") {
			rule.dirOnly = true
			trimmed = strings.TrimSuffix(trimmed, "/")
		}
		if strings.HasPrefix(trimmed, "/") {
			rule.anchored = true
			trimmed = strings.TrimPrefix(trimmed, "/")
		}
		if trimmed == "" {
			continue
		}
		rule.pattern = trimmed
		rule.hasSlash = strings.Contains(trimmed, "/")
		m.rules = append(m.rules, rule)
	}
	return m
}

func (m *gitIgnoreMatcher) ShouldIgnore(absPath string, isDir bool) bool {
	if m == nil || len(m.rules) == 0 {
		return false
	}
	rel, err := filepath.Rel(m.root, absPath)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return false
	}
	relSlash := filepath.ToSlash(rel)
	base := filepath.Base(relSlash)

	ignored := false
	for _, r := range m.rules {
		if r.dirOnly && !isDir {
			continue
		}
		if matchGitIgnoreRule(r, relSlash, base) {
			ignored = !r.negated
		}
	}
	return ignored
}

func matchGitIgnoreRule(r gitIgnoreRule, relSlash, base string) bool {
	if !r.hasSlash && !r.anchored {
		if ok, _ := filepath.Match(r.pattern, base); ok {
			return true
		}
	}
	if ok, _ := filepath.Match(r.pattern, relSlash); ok {
		return true
	}
	// Handle `**/` prefix (e.g. `**/generated/*.go` or `**/*.pb.go`)
	if strings.HasPrefix(r.pattern, "**/") {
		sub := strings.TrimPrefix(r.pattern, "**/")
		if ok, _ := filepath.Match(sub, relSlash); ok {
			return true
		}
		if ok, _ := filepath.Match(sub, base); ok {
			return true
		}
		parts := strings.Split(relSlash, "/")
		for i := 1; i < len(parts); i++ {
			if ok, _ := filepath.Match(sub, strings.Join(parts[i:], "/")); ok {
				return true
			}
		}
	}
	// Prefix directory match (e.g. `dist` or `web/dist` matches `dist/a.js`)
	if strings.HasPrefix(relSlash, r.pattern+"/") {
		return true
	}
	return false
}
