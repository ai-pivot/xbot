package tools

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"xbot/internal/sessionaddr"

	"xbot/llm"
)

// validOffloadIDPattern prevents path traversal in offload IDs.
var validOffloadIDPattern = regexp.MustCompile(`^ol_[a-zA-Z0-9_-]+$`)

// OffloadRecallStore 是 OffloadStore 暴露给 tools 包的接口。
type OffloadRecallStore interface {
	Recall(sessionKey, id string) (string, error)
}

const (
	offloadDefaultLimit = 8000  // 每次默认返回的 rune 数（约 8000 字符/16000 字节中文）
	offloadMaxLimit     = 16000 // 最大返回 rune 数上限：平衡 LLM 上下文窗口与信息完整性，
	// 单次约 16000 字符（约 32KB 中文），超大内容通过 offset 分页读取
	offloadDefaultOffset = 0
)

// OffloadRecallTool 召回已 offload 的工具结果完整内容，支持分页读取。
type OffloadRecallTool struct {
	Store OffloadRecallStore
}

// offloadRecallParams 是 offload_recall 工具的参数。
type offloadRecallParams struct {
	ID           string `json:"id"`
	Offset       int    `json:"offset,omitempty"`        // 起始位置（rune 偏移），默认 0
	Limit        int    `json:"limit,omitempty"`         // 最大返回字符数（rune），默认 8000，最大 16000
	Pattern      string `json:"pattern,omitempty"`       // 可选正则检索（匹配行 + 上下文，快速定位错误无需逐页翻）
	StartLine    int    `json:"start_line,omitempty"`    // 可选 1-based 起始行号切片
	EndLine      int    `json:"end_line,omitempty"`      // 可选 1-based 结束行号切片
	ContextLines int    `json:"context_lines,omitempty"` // 配合 pattern 返回的上下文行数（默认 2）
}

func (t *OffloadRecallTool) Name() string { return "offload_recall" }

func (t *OffloadRecallTool) Description() string {
	return `Retrieve content from a previously offloaded tool result (📂 [offload:ol_xxx]).
Supports regex pattern search (pattern + context_lines), 1-based line-range slicing (start_line/end_line), or rune pagination (offset/limit, default 8000, max 16000).`
}

func (t *OffloadRecallTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		{Name: "id", Type: "string", Description: "Offload ID (obtained from 📂 markers, e.g. ol_1234abcd)", Required: true},
		{Name: "pattern", Type: "string", Description: "Optional Go regex pattern to grep matching lines inside the offloaded content (fast single-call lookup for errors/symbols)", Required: false},
		{Name: "context_lines", Type: "integer", Description: "Number of surrounding context lines when using pattern (default: 2)", Required: false},
		{Name: "start_line", Type: "integer", Description: "Optional 1-based start line for line-range slicing", Required: false},
		{Name: "end_line", Type: "integer", Description: "Optional 1-based end line for line-range slicing", Required: false},
		{Name: "offset", Type: "integer", Description: "Rune offset to start reading from when not using pattern/line-range (default: 0)", Required: false},
		{Name: "limit", Type: "integer", Description: "Max runes to return (default: 8000, max: 16000)", Required: false},
	}
}

func (t *OffloadRecallTool) Execute(ctx *ToolContext, args string) (*ToolResult, error) {
	if t.Store == nil {
		return nil, fmt.Errorf("offload store not available")
	}

	var params offloadRecallParams
	if err := json.Unmarshal([]byte(args), &params); err != nil {
		return nil, err
	}
	if params.ID == "" {
		return nil, fmt.Errorf("missing required parameter: id")
	}
	if !validOffloadIDPattern.MatchString(params.ID) {
		return nil, fmt.Errorf("invalid offload id format: %q", params.ID)
	}

	// 默认值填充
	if params.Offset < 0 {
		params.Offset = offloadDefaultOffset
	}
	if params.Limit <= 0 {
		params.Limit = offloadDefaultLimit
	}
	if params.Limit > offloadMaxLimit {
		params.Limit = offloadMaxLimit
	}

	// 构建 sessionKey：offload 数据存放在顶层 Agent 的 session 目录下
	// SubAgent 自身的 sessionKey 是独立的（如 agent:main/code-reviewer），需要用 RootSessionKey 定位父 session
	sessionKey := ctx.RootSessionKey
	if sessionKey == "" {
		sessionKey = sessionaddr.Key(ctx.Channel, ctx.ChatID)
	}
	if sessionKey == ":" {
		sessionKey = ""
	}

	content, err := t.Store.Recall(sessionKey, params.ID)
	if err != nil {
		return nil, fmt.Errorf("recall failed: %w", err)
	}

	if params.Pattern != "" || params.StartLine > 0 || params.EndLine > 0 {
		out, serr := formatRecallSearchOrLines(params.ID, content, params.Pattern, params.StartLine, params.EndLine, params.ContextLines, params.Limit)
		if serr != nil {
			return nil, serr
		}
		return NewResult(out), nil
	}

	runes := []rune(content)
	totalRunes := len(runes)
	totalBytes := len(content)

	// offset 超出范围
	if params.Offset >= totalRunes {
		return NewResult(fmt.Sprintf("⚠️ offset %d exceeds total length %d runes (the content is fully read)", params.Offset, totalRunes)), nil
	}

	end := params.Offset + params.Limit
	hasMore := end < totalRunes
	if end > totalRunes {
		end = totalRunes
	}

	sliced := string(runes[params.Offset:end])

	// 分页信息头
	header := fmt.Sprintf("📂 [%s] bytes:%d runes:%d-%d/%d", params.ID, totalBytes, params.Offset, end, totalRunes)
	if hasMore {
		header += fmt.Sprintf(" | ▶️ Use offset=%d to read next page", end)
	}
	if params.Offset > 0 {
		header += fmt.Sprintf(" | ◀️ offset=%d for previous", params.Offset)
	}

	result := header + "\n" + sliced
	if hasMore {
		result += "\n\n... (more content below, use offset=" + fmt.Sprintf("%d", end) + " to continue)"
	}

	return NewResult(result), nil
}

// formatRecallSearchOrLines provides fast regex grep (with context lines) or
// 1-based line-range slicing over large recalled/masked payloads so agents
// locate errors in 200KB logs in a single tool call.
func formatRecallSearchOrLines(id, content, pattern string, startLine, endLine, contextLines, maxRunes int) (string, error) {
	lines := strings.Split(content, "\n")
	totalLines := len(lines)
	if maxRunes <= 0 {
		maxRunes = offloadDefaultLimit
	}
	if maxRunes > offloadMaxLimit {
		maxRunes = offloadMaxLimit
	}

	if pattern != "" {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return "", fmt.Errorf("invalid regex pattern %q: %w", pattern, err)
		}
		if contextLines <= 0 {
			contextLines = 2
		}
		if contextLines > 10 {
			contextLines = 10
		}
		matched := make([]bool, totalLines)
		matchCount := 0
		for i, line := range lines {
			if re.MatchString(line) {
				matchCount++
				lo := i - contextLines
				if lo < 0 {
					lo = 0
				}
				hi := i + contextLines
				if hi >= totalLines {
					hi = totalLines - 1
				}
				for j := lo; j <= hi; j++ {
					matched[j] = true
				}
			}
		}
		if matchCount == 0 {
			return fmt.Sprintf("📂 [%s] lines:%d | regex %q matched 0 lines", id, totalLines, pattern), nil
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "📂 [%s] lines:%d | regex %q matched %d line(s)\n\n", id, totalLines, pattern, matchCount)
		prevPrinted := -1
		for i, line := range lines {
			if !matched[i] {
				continue
			}
			if prevPrinted >= 0 && i > prevPrinted+1 {
				sb.WriteString("---\n")
			}
			entry := fmt.Sprintf("%d\t%s\n", i+1, line)
			if len([]rune(sb.String()))+len([]rune(entry)) > maxRunes {
				sb.WriteString("... (truncated to limit; narrow pattern or use start_line/end_line)\n")
				break
			}
			sb.WriteString(entry)
			prevPrinted = i
		}
		return strings.TrimRight(sb.String(), "\n"), nil
	}

	if startLine <= 0 {
		startLine = 1
	}
	if startLine > totalLines {
		return fmt.Sprintf("⚠️ [%s] start_line %d exceeds total lines %d", id, startLine, totalLines), nil
	}
	if endLine <= 0 || endLine > totalLines {
		endLine = totalLines
	}
	if endLine < startLine {
		endLine = startLine
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "📂 [%s] lines:%d-%d/%d\n\n", id, startLine, endLine, totalLines)
	for i := startLine - 1; i < endLine; i++ {
		entry := fmt.Sprintf("%d\t%s\n", i+1, lines[i])
		if len([]rune(sb.String()))+len([]rune(entry)) > maxRunes {
			fmt.Fprintf(&sb, "... (truncated at line %d; use start_line=%d to continue)\n", i, i+1)
			break
		}
		sb.WriteString(entry)
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}
