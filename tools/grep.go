package tools

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"xbot/internal/textutil"
	"xbot/llm"
)

// GrepTool 文件内容搜索工具
type GrepTool struct{}

func (t *GrepTool) Name() string {
	return "Grep"
}

func (t *GrepTool) Description() string {
	return `Search for a pattern in file contents recursively.
Use **Go RE2 regular expression syntax**: \d+ (digits), \w+ (word chars), \s+ (whitespace), \b (word boundary), (?i) (case-insensitive), named groups (?P<name>...), etc.
The tool automatically handles compatibility between Go RE2 and POSIX ERE syntax when running in different modes.
Supports regular expressions. Returns matching lines with file paths and line numbers.

**Search strategy (read before searching):**
- When searching for unknown or case-mixed content (secrets, tokens, ids, API keys), use a **loose pattern with ignore_case=true**. Prefer character classes that cover both cases: [A-Za-z0-9] or \\w instead of [a-z]/[A-Z] alone. Example: a pattern like hf_[A-Za-z0-9]{20,} finds HuggingFace tokens whose value is mixed-case (hf_ followed by mixed-case alphanumerics) that hf_[a-z]{20,} silently misses.
- A case-sensitive narrow regex is a **false-negative trap**: patterns like [a-z]{20,} do NOT match mixed-case content, and a "No matches" result from such a pattern does NOT mean the content is absent.
- "No matches" is a signal, not a conclusion: before concluding something does not exist, re-search from a different angle — broader pattern, different prefix, ignore_case=true, other file types (e.g. *.json, *.yaml) — and confirm with at least one cross-check.
Parameters (JSON):
  - pattern: string, the regex pattern to search for (e.g., "func main", "TODO|FIXME", "error\.(New|Wrap)", "\d+")
  - path: string, optional, the directory to search in (defaults to current working directory)
  - include: string, optional, glob pattern to filter files (e.g., "*.go", "*.{ts,tsx}")
  - ignore_case: boolean, optional, perform case-insensitive matching (defaults to false)
  - context_lines: integer, optional, number of context lines to show before and after each match (defaults to 0)
Example: {"pattern": "func main", "path": "/project", "include": "*.go"}`
}

func (t *GrepTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		{Name: "pattern", Type: "string", Description: "The regex pattern to search for in file contents. For unknown/case-mixed content use a loose pattern covering both cases (e.g. hf_[A-Za-z0-9]{20,}, AKIA[A-Za-z0-9]{16}) — [a-z]-only classes miss mixed-case values", Required: true},
		{Name: "path", Type: "string", Description: "The directory to search in (defaults to current working directory)", Required: false},
		{Name: "include", Type: "string", Description: "Glob pattern to filter which files to search (e.g., \"*.go\", \"*.{ts,tsx}\")", Required: false},
		{Name: "ignore_case", Type: "boolean", Description: "Perform case-insensitive matching (defaults to false). Set true when the target may contain mixed-case characters", Required: false},
		{Name: "context_lines", Type: "integer", Description: "Number of context lines to show before and after each match (defaults to 0)", Required: false},
		{Name: "output_mode", Type: "string", Description: `Output mode: "content" (default, matching lines), "files_with_matches" (file paths only — saves tokens), or "count" (match count per file)`, Required: false},
		{Name: "multiline", Type: "boolean", Description: "Enable multiline matching where `.` matches newlines (defaults to false)", Required: false},
		{Name: "head_limit", Type: "integer", Description: "Optional limit on returned matches/files (default 200)", Required: false},
		{Name: "offset", Type: "integer", Description: "Optional number of matches/files to skip before applying head_limit", Required: false},
	}
}

// grepParams holds the parsed parameters for the grep tool.
type grepParams struct {
	Pattern      string `json:"pattern"`
	Path         string `json:"path"`
	Include      string `json:"include"`
	IgnoreCase   bool   `json:"ignore_case"`
	ContextLines int    `json:"context_lines"`
	OutputMode   string `json:"output_mode"`
	Multiline    bool   `json:"multiline"`
	HeadLimit    int    `json:"head_limit"`
	Offset       int    `json:"offset"`
}

// grepMatch represents a single match result.
type grepMatch struct {
	File       string
	LineNumber int
	Line       string
}

const (
	maxGrepMatches    = 200
	maxGrepFileSize   = 1 * 1024 * 1024 // 1MB
	maxGrepLineLength = 500
)

// Pre-compiled regexes for parsing grep output lines.
// Match lines:    "filename:linenumber:content"
// Context lines:  "filename-linenumber-content" (from grep -C)
// Using greedy (.+) ensures the rightmost separator is matched,
// correctly handling filenames that contain ':' or '-' characters.
var (
	grepMatchLineRe   = regexp.MustCompile(`^(.+):(\d+):(.*)$`)
	grepContextLineRe = regexp.MustCompile(`^(.+)-(\d+)-(.*)$`)
)

func (t *GrepTool) Execute(ctx *ToolContext, input string) (*ToolResult, error) {
	params, err := parseToolArgs[grepParams](input)
	if err != nil {
		return nil, err
	}

	if params.Pattern == "" {
		return nil, fmt.Errorf("pattern is required")
	}

	if params.ContextLines < 0 {
		params.ContextLines = 0
	}

	// 沙箱模式：在容器内执行 grep 命令
	if shouldUseSandbox(ctx) {
		return t.executeInSandbox(ctx, params.Pattern, params.Path, params.Include, params.IgnoreCase, params.ContextLines)
	}

	// 非沙箱模式：本地搜索
	return t.executeLocalWithOpts(ctx, params)
}

// convertGoRE2ToERE converts a Go RE2 regex pattern to a POSIX ERE pattern
// for use with grep -E. It handles common Go RE2 idioms that are not valid
// or behave differently in POSIX ERE:
//   - Shorthand character classes: \d, \D, \w, \W, \s, \S
//   - Escape sequences: \t, \n, \r
//   - ERE quantifier escapes: \{n,m}, \{n,}, \{n} to {n,m}, {n,}, {n}
//   - Inline flags: (?i), (?m), (?s), (?U), (?im:...) are removed or stripped
//   - Named groups: (?P<name>...) to (...)
//   - Non-capturing groups: (?:...) to (...)
//   - Literal escapes like \( and \) are preserved as-is for ERE.
func convertGoRE2ToERE(pattern string) (string, error) {
	var sb strings.Builder
	i := 0
	n := len(pattern)

	for i < n {
		c := pattern[i]

		// Handle inline constructs starting with (?...
		if c == '(' && i+1 < n && pattern[i+1] == '?' {
			action, newI := handleInlineConstruct(pattern, i)
			if action >= 0 {
				if action == 1 {
					sb.WriteByte('(')
				}
				i = newI
				continue
			}
			sb.WriteByte('(')
			i++
			continue
		}

		// Handle backslash escapes
		if c == '\\' && i+1 < n {
			next := pattern[i+1]
			switch next {
			case 'd':
				sb.WriteString("[0-9]")
			case 'D':
				sb.WriteString("[^0-9]")
			case 'w':
				sb.WriteString("[a-zA-Z0-9_]")
			case 'W':
				sb.WriteString("[^a-zA-Z0-9_]")
			case 's':
				sb.WriteString("[[:space:]]")
			case 'S':
				sb.WriteString("[^[:space:]]")
			case 't':
				sb.WriteByte('\t')
			case 'n':
				sb.WriteByte('\n')
			case 'r':
				sb.WriteByte('\r')
			case 'b':
				sb.WriteString("\\b")
			case '\\':
				sb.WriteString("\\\\")
			case '{':
				if consumed, ok := tryParseBracedQuantifier(pattern, i, &sb); ok {
					i += consumed
					continue
				}
				sb.WriteString("\\{")
			default:
				sb.WriteByte('\\')
				sb.WriteByte(next)
			}
			i += 2
			continue
		}

		sb.WriteByte(c)
		i++
	}

	return sb.String(), nil
}

// handleInlineConstruct handles Go RE2 inline constructs starting at i where
// pattern[i] == '(' and pattern[i+1] == '?'.
// Returns:
//
//	action: -1 = not recognized, 0 = removed entirely, 1 = write '(' and skip
//	newI:   new scanning position
func handleInlineConstruct(pattern string, i int) (action int, newI int) {
	n := len(pattern)
	if i+2 >= n {
		return -1, i + 1
	}

	// Named group: (?P<name>...)
	if pattern[i+2] == 'P' && i+3 < n && pattern[i+3] == '<' {
		gtIdx := strings.IndexByte(pattern[i+4:], '>')
		if gtIdx == -1 {
			return -1, i + 1
		}
		return 1, i + 4 + gtIdx + 1
	}

	// Plain non-capturing group: (?:...)
	if pattern[i+2] == ':' {
		return 1, i + 3
	}

	// Flag constructs: (?flags) or (?flags:...)
	j := i + 2
	for j < n {
		ch := pattern[j]
		if ch == 'i' || ch == 'm' || ch == 's' || ch == 'U' || ch == '-' {
			j++
			continue
		}
		break
	}

	if j == i+2 {
		return -1, i + 1
	}

	if j < n && pattern[j] == ')' {
		return 0, j + 1
	}

	if j < n && pattern[j] == ':' {
		return 1, j + 1
	}

	return -1, i + 1
}

// tryParseBracedQuantifier tries to parse a Go RE2 escaped quantifier at i
// where pattern[i] == '\\' and pattern[i+1] == '{'.
func tryParseBracedQuantifier(pattern string, i int, sb *strings.Builder) (int, bool) {
	j := i + 2
	n := len(pattern)

	numStart := j
	for j < n && pattern[j] >= '0' && pattern[j] <= '9' {
		j++
	}
	if j == numStart || j >= n {
		return 0, false
	}

	if pattern[j] == '}' {
		sb.WriteByte('{')
		sb.WriteString(pattern[numStart:j])
		sb.WriteByte('}')
		return j + 1 - i, true
	}

	if pattern[j] == ',' {
		j++
		for j < n && pattern[j] >= '0' && pattern[j] <= '9' {
			j++
		}
		if j < n && pattern[j] == '}' {
			sb.WriteByte('{')
			sb.WriteString(pattern[numStart:j])
			sb.WriteByte('}')
			return j + 1 - i, true
		}
	}

	return 0, false
}

// executeInSandbox 在沙箱容器内执行 grep 命令
func (t *GrepTool) executeInSandbox(ctx *ToolContext, pattern, path, include string, ignoreCase bool, contextLines int) (*ToolResult, error) {
	sandboxBase := sandboxBaseDir(ctx)

	searchDir := sandboxBase
	if path != "" {
		if path == sandboxBase || strings.HasPrefix(path, sandboxBase+"/") {
			searchDir = path
		} else if ctx != nil && ctx.WorkspaceRoot != "" && strings.HasPrefix(path, ctx.WorkspaceRoot+"/") {
			// path 是宿主机绝对路径（如 /workspace/xbot/agent/engine.go），
			// 需要转为沙箱内的相对路径（sandboxBase + /xbot/agent/engine.go）
			rel, err := filepath.Rel(ctx.WorkspaceRoot, path)
			if err == nil {
				searchDir = sandboxBase + "/" + rel
			} else {
				searchDir = sandboxBase + "/" + path
			}
		} else {
			searchDir = sandboxBase + "/" + path
		}
	} else if sandboxCWD := resolveSandboxCWD(ctx, sandboxBase); sandboxCWD != "" {
		searchDir = sandboxCWD
	}

	// 将 Go RE2 pattern 转换为 POSIX ERE pattern（grep -E 兼容）
	erePattern, err := convertGoRE2ToERE(pattern)
	if err != nil {
		// 转换失败，fallback 到本地 Go regexp 执行
		return t.executeLocal(ctx, pattern, path, include, ignoreCase, contextLines)
	}

	// 构建 grep 命令（使用 -E 扩展正则）
	grepCmd := "grep -E"
	if ignoreCase {
		grepCmd += "i" // -Ei
	}
	if contextLines > 0 {
		grepCmd += fmt.Sprintf(" -C %d", contextLines)
	}
	grepCmd += " -rn --binary-files=without-match --exclude-dir=.git --exclude-dir=node_modules"

	// include brace 展开（复用已有函数 expandBracePattern）
	if include != "" {
		patterns := expandBracePattern(include)
		for _, p := range patterns {
			grepCmd += fmt.Sprintf(" --include='%s'", shellEscape(p))
		}
	}

	grepCmd += fmt.Sprintf(" -- '%s' '%s'", shellEscape(erePattern), shellEscape(searchDir))
	// 不用 pipefail：head 关闭管道时 grep 收到 SIGPIPE (exit 141)，
	// pipefail 会将其传播为错误，导致有效结果被丢弃。
	grepCmd += " | head -200"

	output, err := RunInSandboxWithShellTimeout(ctx, grepCmd, GrepLocalTimeout)
	if err != nil {
		// SIGPIPE (exit 141) 是 head 正常关闭管道导致的，不是真正的错误
		if output != "" && !strings.Contains(output, "No matches found") {
			// 有输出但 err != nil → 很可能是 SIGPIPE，正常返回结果
		} else {
			return NewResultWithTips("No matches found.", "尝试换一个关键词，或检查路径/正则是否正确。"), nil
		}
	}

	if output == "" {
		return NewResultWithTips("No matches found.", "尝试换一个关键词，或检查路径/正则是否正确。"), nil
	}

	// 解析 grep 输出并格式化
	lines := strings.Split(output, "\n")
	var sb strings.Builder
	matchCount := 0
	currentFile := ""

	for _, line := range lines {
		if line == "" {
			continue
		}
		// Parse grep output using regex for precise separator handling.
		// Try match-line format first (filename:linenumber:content), then
		// context-line format (filename-linenumber-content from grep -C).
		m := grepMatchLineRe.FindStringSubmatch(line)
		if m == nil {
			m = grepContextLineRe.FindStringSubmatch(line)
		}
		if m == nil {
			// Skip lines that don't match either format (e.g., "--" group separators)
			continue
		}
		lineNum, err := strconv.Atoi(m[2])
		if err != nil {
			continue
		}
		filePath, rest := m[1], m[3]

		if filePath != currentFile {
			if currentFile != "" {
				sb.WriteString("\n")
			}
			currentFile = filePath
			sb.WriteString("## ")
			sb.WriteString(filePath)
			sb.WriteString("\n")
		}
		fmt.Fprintf(&sb, "%d: %s\n", lineNum, rest)
		matchCount++
	}

	if matchCount == 0 {
		return NewResultWithTips("No matches found.", "尝试换一个关键词，或检查路径/正则是否正确。"), nil
	}

	fmt.Fprintf(&sb, "\n(Found %d match(es))", matchCount)
	return NewResultWithTips(sb.String(), "使用 Read 查看具体匹配行的完整上下文。"), nil
}

// searchFile searches a single file for the pattern and returns matches with optional context lines.
func searchFile(ctx context.Context, path string, re *regexp.Regexp, contextLines int) ([]grepMatch, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	// Read all lines
	var lines []string
	scanner := bufio.NewScanner(f)
	// Increase buffer for long lines
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineCount := 0
	for scanner.Scan() {
		// Check context cancellation every 100 lines
		if lineCount%100 == 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			default:
			}
		}
		lineCount++
		line := scanner.Text()
		// Quick binary detection: if a line has invalid UTF-8 or null bytes, skip the file
		if !utf8.ValidString(line) || strings.ContainsRune(line, 0) {
			return nil, nil
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	// Find matching line indices
	var matchIndices []int
	for i, line := range lines {
		if re.MatchString(line) {
			matchIndices = append(matchIndices, i)
		}
	}

	if len(matchIndices) == 0 {
		return nil, nil
	}

	// Collect matches with context, deduplicating overlapping context lines
	var matches []grepMatch
	emitted := make(map[int]bool)

	for _, idx := range matchIndices {
		start := idx - contextLines
		if start < 0 {
			start = 0
		}
		end := idx + contextLines
		if end >= len(lines) {
			end = len(lines) - 1
		}

		for i := start; i <= end; i++ {
			if emitted[i] {
				continue
			}
			emitted[i] = true
			matches = append(matches, grepMatch{
				File:       path,
				LineNumber: i + 1, // 1-based line numbers
				Line:       lines[i],
			})
		}
	}

	return matches, nil
}

// expandBracePattern expands brace patterns like "*.{go,ts}" into ["*.go", "*.ts"].
// Supports nested braces (e.g. "*.{go,{ts,tsx}}" → ["*.go", "*.ts", "*.tsx"])
// and multiple brace groups via recursion.
// If no braces are found, returns the pattern as-is.
func expandBracePattern(pattern string) []string {
	openIdx := -1
	depth := 0
	for i, ch := range pattern {
		switch ch {
		case '{':
			if depth == 0 {
				openIdx = i
			}
			depth++
		case '}':
			depth--
			if depth == 0 && openIdx >= 0 {
				// Found matching closing brace
				prefix := pattern[:openIdx]
				suffix := pattern[i+1:]
				// Split alternatives respecting nested brace depth
				alternatives := splitBraceAlternatives(pattern[openIdx+1 : i])
				var results []string
				for _, alt := range alternatives {
					alt = strings.TrimSpace(alt)
					expanded := expandBracePattern(prefix + alt + suffix)
					results = append(results, expanded...)
				}
				return results
			}
		}
	}
	return []string{pattern}
}

// splitBraceAlternatives splits a brace content string by commas,
// respecting nested brace depth. E.g. "go,{ts,tsx}" → ["go", "{ts,tsx}"].
func splitBraceAlternatives(s string) []string {
	var parts []string
	start := 0
	depth := 0
	for i, ch := range s {
		if ch == '{' {
			depth++
		} else if ch == '}' {
			depth--
		} else if ch == ',' && depth == 0 {
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	parts = append(parts, s[start:])
	return parts
}

// executeLocal 在本地执行 grep 搜索（非沙箱模式）。
// 系统调用（readdir, read）是阻塞的，无法被 context 超时打断，
// 因此将搜索放在独立 goroutine 中执行，通过 select 强制超时返回。
func (t *GrepTool) executeLocal(ctx *ToolContext, pattern, path, include string, ignoreCase bool, contextLines int) (*ToolResult, error) {
	return t.executeLocalWithOpts(ctx, &grepParams{
		Pattern:      pattern,
		Path:         path,
		Include:      include,
		IgnoreCase:   ignoreCase,
		ContextLines: contextLines,
	})
}

func (t *GrepTool) executeLocalWithOpts(ctx *ToolContext, params *grepParams) (*ToolResult, error) {
	pattern := params.Pattern
	path := params.Path
	include := params.Include
	ignoreCase := params.IgnoreCase
	contextLines := params.ContextLines
	outputMode := strings.ToLower(strings.TrimSpace(params.OutputMode))
	if outputMode == "" {
		outputMode = "content"
	}

	parentCtx := context.Background()
	if ctx != nil && ctx.Ctx != nil {
		parentCtx = ctx.Ctx
	}
	searchCtx, cancel := context.WithTimeout(parentCtx, GrepLocalTimeout)
	defer cancel()

	// Compile regex
	regexPattern := pattern
	if params.Multiline && !strings.HasPrefix(regexPattern, "(?s)") {
		regexPattern = "(?s)" + regexPattern
	}
	if ignoreCase {
		regexPattern = "(?i)" + regexPattern
	}
	re, err := regexp.Compile(regexPattern)
	if err != nil {
		return nil, fmt.Errorf("invalid regex pattern: %w", err)
	}

	// Determine base directory
	baseDir := path
	if baseDir == "" {
		// 优先使用 CurrentDir（PWD 工具优化）
		if ctx != nil && ctx.CurrentDir != "" {
			baseDir = ctx.CurrentDir
		} else if ctx != nil && ctx.WorkspaceRoot != "" {
			baseDir = ctx.WorkspaceRoot
		} else if ctx != nil && ctx.WorkingDir != "" {
			baseDir = ctx.WorkingDir
		} else {
			baseDir, err = os.Getwd()
			if err != nil {
				return nil, fmt.Errorf("failed to get working directory: %w", err)
			}
		}
	}

	baseDir, err = ResolveReadPath(ctx, baseDir)
	if err != nil {
		return nil, err
	}

	info, err := os.Stat(baseDir)
	if err != nil {
		return nil, fmt.Errorf("path does not exist: %s", baseDir)
	}

	// 在 goroutine 中执行搜索：系统调用（readdir, read）阻塞且无法被
	// context 超时打断。通过 select 确保超时后函数立即返回，不等待
	// 被阻塞的 goroutine。

	// Pre-check: handle pre-cancelled context deterministically.
	if searchCtx.Err() != nil {
		return nil, fmt.Errorf("search interrupted or timed out: %w", searchCtx.Err())
	}

	type searchResult struct {
		matches   []grepMatch
		truncated bool
		err       error
		completed bool // goroutine 完成时 context 是否尚未超时
	}
	resultCh := make(chan searchResult, 1)

	go func() {
		m, trunc, e := t.doLocalGrep(searchCtx, ctx, baseDir, info, re, include, contextLines)
		resultCh <- searchResult{m, trunc, e, searchCtx.Err() == nil}
	}()

	select {
	case res := <-resultCh:
		if res.err != nil {
			return nil, res.err
		}
		matches := res.matches
		truncated := res.truncated
		interrupted := !res.completed

		if interrupted {
			if len(matches) > 0 {
				var sb strings.Builder
				fmt.Fprintf(&sb, "Found %d match(es) (search interrupted — results may be incomplete):\n\n", len(matches))
				currentFile := ""
				for _, m := range matches {
					if m.File != currentFile {
						if currentFile != "" {
							sb.WriteString("\n")
						}
						currentFile = m.File
						fmt.Fprintf(&sb, "## %s\n", m.File)
					}
					line := m.Line
					if len(line) > maxGrepLineLength {
						line = textutil.TruncateBytesWithSuffix(line, maxGrepLineLength, "...")
					}
					fmt.Fprintf(&sb, "%d: %s\n", m.LineNumber, line)
				}
				return NewResultWithTips(sb.String(), "搜索被中断或超时，结果可能不完整。"), nil
			}
			return nil, fmt.Errorf("search interrupted or timed out")
		}

		if len(matches) == 0 {
			return NewResultWithTips("No matches found.", "尝试换一个关键词，或检查路径/正则是否正确。"), nil
		}

		// Optional output_mode formatting ("files_with_matches" / "count") + pagination.
		if outputMode == "files_with_matches" || outputMode == "count" {
			fileOrder := make([]string, 0)
			fileCounts := make(map[string]int)
			for _, m := range matches {
				if _, seen := fileCounts[m.File]; !seen {
					fileOrder = append(fileOrder, m.File)
				}
				fileCounts[m.File]++
			}
			start := params.Offset
			if start < 0 {
				start = 0
			}
			if start > len(fileOrder) {
				start = len(fileOrder)
			}
			sliced := fileOrder[start:]
			if params.HeadLimit > 0 && len(sliced) > params.HeadLimit {
				sliced = sliced[:params.HeadLimit]
			}
			var sb strings.Builder
			fmt.Fprintf(&sb, "Found matches in %d file(s):\n\n", len(fileOrder))
			for _, f := range sliced {
				if outputMode == "count" {
					fmt.Fprintf(&sb, "%s: %d\n", f, fileCounts[f])
				} else {
					sb.WriteString(f)
					sb.WriteByte('\n')
				}
			}
			return NewResultWithTips(strings.TrimRight(sb.String(), "\n"), "使用 Read 或 Grep(output_mode=\"content\") 查看具体匹配内容。"), nil
		}

		// Apply optional offset / head_limit pagination in content mode.
		if params.Offset > 0 {
			if params.Offset >= len(matches) {
				matches = nil
			} else {
				matches = matches[params.Offset:]
			}
		}
		if params.HeadLimit > 0 && len(matches) > params.HeadLimit {
			matches = matches[:params.HeadLimit]
			truncated = true
		}

		// Format output
		var sb strings.Builder
		fmt.Fprintf(&sb, "Found %d match(es):\n\n", len(matches))

		currentFile := ""
		for _, m := range matches {
			if m.File != currentFile {
				if currentFile != "" {
					sb.WriteString("\n")
				}
				currentFile = m.File
				fmt.Fprintf(&sb, "## %s\n", m.File)
			}
			line := m.Line
			if len(line) > maxGrepLineLength {
				line = textutil.TruncateBytesWithSuffix(line, maxGrepLineLength, "...")
			}
			fmt.Fprintf(&sb, "%d: %s\n", m.LineNumber, line)
		}

		if truncated {
			fmt.Fprintf(&sb, "\n(Results truncated. Showing first %d matches.)\n", maxGrepMatches)
		}

		return NewResultWithTips(sb.String(), "使用 Read 查看具体匹配行的完整上下文。"), nil

	case <-searchCtx.Done():
		// Try to get results if goroutine completed
		select {
		case res := <-resultCh:
			if res.err == nil && len(res.matches) > 0 {
				if res.completed {
					// goroutine finished successfully before we noticed the timeout
					matches := res.matches
					var sb strings.Builder
					fmt.Fprintf(&sb, "Found %d match(es):\n\n", len(matches))
					currentFile := ""
					for _, m := range matches {
						if m.File != currentFile {
							if currentFile != "" {
								sb.WriteString("\n")
							}
							currentFile = m.File
							fmt.Fprintf(&sb, "## %s\n", m.File)
						}
						line := m.Line
						if len(line) > maxGrepLineLength {
							line = textutil.TruncateBytesWithSuffix(line, maxGrepLineLength, "...")
						}
						fmt.Fprintf(&sb, "%d: %s\n", m.LineNumber, line)
					}
					if res.truncated {
						fmt.Fprintf(&sb, "\n(Results truncated. Showing first %d matches.)\n", maxGrepMatches)
					}
					return NewResultWithTips(sb.String(), "使用 Read 查看具体匹配行的完整上下文。"), nil
				}
				// true partial results — search was interrupted
				var sb strings.Builder
				fmt.Fprintf(&sb, "Found %d match(es) (search interrupted — results may be incomplete):\n\n", len(res.matches))
				currentFile := ""
				for _, m := range res.matches {
					if m.File != currentFile {
						if currentFile != "" {
							sb.WriteString("\n")
						}
						currentFile = m.File
						fmt.Fprintf(&sb, "## %s\n", m.File)
					}
					line := m.Line
					if len(line) > maxGrepLineLength {
						line = textutil.TruncateBytesWithSuffix(line, maxGrepLineLength, "...")
					}
					fmt.Fprintf(&sb, "%d: %s\n", m.LineNumber, line)
				}
				return NewResultWithTips(sb.String(), "搜索被中断或超时，结果可能不完整。"), nil
			}
		default:
		}
		return nil, fmt.Errorf("search timed out after %s: the directory may be too large or on a slow filesystem", GrepLocalTimeout)
	}
}

var grepIgnoredDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	"dist":         true,
	"build":        true,
	"target":       true,
	"__pycache__":  true,
	".venv":        true,
}

// doLocalGrep 在本地文件系统执行实际的 grep 搜索。
func (t *GrepTool) doLocalGrep(ctx context.Context, toolCtx *ToolContext, baseDir string, info os.FileInfo, re *regexp.Regexp, include string, contextLines int) ([]grepMatch, bool, error) {
	var matches []grepMatch
	truncated := false
	scoped := toolCtx != nil && !isUnrestricted(toolCtx) && (toolCtx.WorkspaceRoot != "" || toolCtx.WorkingDir != "" || len(toolCtx.ReadOnlyRoots) > 0 || toolCtx.SandboxEnabled)

	if !info.IsDir() {
		// Single file mode
		if info.Size() > maxGrepFileSize {
			return nil, false, fmt.Errorf("file too large (>%d bytes): %s", maxGrepFileSize, baseDir)
		}
		fileMatches, err := searchFile(ctx, baseDir, re, contextLines)
		if err != nil {
			return nil, false, fmt.Errorf("failed to search file: %w", err)
		}
		matches = fileMatches
	} else {
		// Expand brace patterns in include (e.g., "*.{go,ts}" -> ["*.go", "*.ts"])
		var includePatterns []string
		if include != "" {
			includePatterns = expandBracePattern(include)
		}

		// Walk the directory and search files (honoring repository .gitignore)
		ignoreMatcher := loadGitIgnoreMatcher(baseDir)
		err := filepath.WalkDir(baseDir, func(walkPath string, d os.DirEntry, walkErr error) error {
			// Check context cancellation (Ctrl+C or timeout)
			if cerr := ctx.Err(); cerr != nil {
				return filepath.SkipAll
			}
			if walkErr != nil {
				return nil // skip inaccessible files
			}

			// Skip hidden, common build/cache directories, and .gitignore matches
			if d.IsDir() {
				if walkPath != baseDir && (strings.HasPrefix(d.Name(), ".") || grepIgnoredDirs[d.Name()] || ignoreMatcher.ShouldIgnore(walkPath, true)) {
					return filepath.SkipDir
				}
				return nil
			}
			if ignoreMatcher.ShouldIgnore(walkPath, false) {
				return nil
			}

			// In scoped mode, verify symlinks do not escape allowed read roots.
			if scoped && d.Type()&os.ModeSymlink != 0 {
				if _, rerr := ResolveReadPath(toolCtx, walkPath); rerr != nil {
					return nil
				}
			}

			// Apply include filter
			if len(includePatterns) > 0 {
				matched := false
				for _, p := range includePatterns {
					if m, _ := filepath.Match(p, d.Name()); m {
						matched = true
						break
					}
				}
				if !matched {
					return nil
				}
			}

			// Skip large files
			fileInfo, err := d.Info()
			if err != nil {
				return nil
			}
			if fileInfo.Size() > maxGrepFileSize {
				return nil
			}

			// Search file
			fileMatches, err := searchFile(ctx, walkPath, re, contextLines)
			if err != nil {
				return nil // skip files that can't be read
			}

			matches = append(matches, fileMatches...)
			if len(matches) >= maxGrepMatches {
				truncated = true
				matches = matches[:maxGrepMatches]
				return filepath.SkipAll
			}

			return nil
		})
		if err != nil {
			return nil, false, fmt.Errorf("search failed: %w", err)
		}
	}

	return matches, truncated, nil
}
