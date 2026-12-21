package tools

import (
	"encoding/json"
	"fmt"
	"strings"

	"xbot/llm"
)

// MaskedRecallStore 是 ObservationMaskStore 暴露给 tools 包的接口。
// 返回字符串而非 struct，避免 tools/agent 循环依赖。
// tenantID 参数将调用路由到 per-tenant store 实例——多租户 server 下
// 共享单例 + SetTenantID 切换是数据竞态（跨租户泄漏），实现必须按
// tenantID 隔离存储与目录（agent.tenantMaskRouter）。
type MaskedRecallStore interface {
	// RecallMasked 按 ID 召回已遮蔽的内容，返回 (toolName, fullContent, error)
	RecallMasked(tenantID int64, id string) (toolName string, content string, err error)
	// ListMasked 列出所有已遮蔽的 observation，返回 JSON 格式的列表
	ListMasked(tenantID int64) []map[string]any
}

// RecallMaskedTool 召回已被 observation masking 遮蔽的工具结果。
type RecallMaskedTool struct {
	Store MaskedRecallStore
}

// recallMaskedParams 参数
type recallMaskedParams struct {
	ID           string `json:"id"`                      // 要召回的 mask ID
	List         bool   `json:"list,omitempty"`          // 列出所有已遮蔽的 observation
	Offset       int    `json:"offset,omitempty"`        // 起始 rune 偏移
	Limit        int    `json:"limit,omitempty"`         // 返回内容最大 rune 数（默认 8000，最大 16000）
	Pattern      string `json:"pattern,omitempty"`       // 可选正则检索
	StartLine    int    `json:"start_line,omitempty"`    // 可选 1-based 起始行号
	EndLine      int    `json:"end_line,omitempty"`      // 可选 1-based 结束行号
	ContextLines int    `json:"context_lines,omitempty"` // 配合 pattern 的上下文行数
}

const (
	recallMaskedDefaultLimit = 8000
	recallMaskedMaxLimit     = 16000
)

func (t *RecallMaskedTool) Name() string { return "recall_masked" }

func (t *RecallMaskedTool) Description() string {
	return `Retrieve the full content of a previously masked tool result.
Observation masking hides old tool results to save context, but preserves them for recall.
Use this tool when you need to see the full content of a masked observation.

Parameters:
- id: The mask ID from 📂 [masked:mk_xxxx] markers (required unless listing)
- list: Set to true to list all masked observations
- limit: Max chars to return (default: 8000, max: 16000)`
}

func (t *RecallMaskedTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		{Name: "id", Type: "string", Description: "Mask ID (from 📂 [masked:mk_xxxx] markers, e.g. mk_1234abcd). Required unless list=true.", Required: false},
		{Name: "list", Type: "boolean", Description: "If true, list all masked observations without retrieving content", Required: false},
		{Name: "pattern", Type: "string", Description: "Optional Go regex pattern to search matching lines inside the masked content", Required: false},
		{Name: "context_lines", Type: "integer", Description: "Context lines around regex matches (default: 2)", Required: false},
		{Name: "start_line", Type: "integer", Description: "Optional 1-based start line for line slicing", Required: false},
		{Name: "end_line", Type: "integer", Description: "Optional 1-based end line for line slicing", Required: false},
		{Name: "offset", Type: "integer", Description: "Rune offset for pagination (default: 0)", Required: false},
		{Name: "limit", Type: "integer", Description: "Max chars to return (default: 8000, max: 16000)", Required: false},
	}
}

func (t *RecallMaskedTool) Execute(ctx *ToolContext, args string) (*ToolResult, error) {
	if t.Store == nil {
		return nil, fmt.Errorf("observation mask store not available")
	}

	var params recallMaskedParams
	if err := json.Unmarshal([]byte(args), &params); err != nil {
		return nil, err
	}

	// 列出所有已遮蔽的 observation
	if params.List {
		return t.listMasked(ctx.TenantID)
	}

	// 召回特定 ID
	if params.ID == "" {
		return nil, fmt.Errorf("missing required parameter: id (or set list=true to list all)")
	}

	return t.recallByID(ctx.TenantID, params)
}

func (t *RecallMaskedTool) listMasked(tenantID int64) (*ToolResult, error) {
	entries := t.Store.ListMasked(tenantID)

	if len(entries) == 0 {
		return NewResult("No masked observations found."), nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "📋 Masked Observations (%d total):\n\n", len(entries))

	for i, e := range entries {
		id, _ := e["id"].(string)
		toolName, _ := e["tool_name"].(string)
		argsPreview, _ := e["args_preview"].(string)
		charCount, _ := e["char_count"].(int)
		fmt.Fprintf(&sb, "%d. 📂 [%s] %s(%s) — %d chars\n", i+1, id, toolName, argsPreview, charCount)
	}

	sb.WriteString("\nUse recall_masked(id=\"mk_xxxx\") to retrieve full content.")
	return NewResult(sb.String()), nil
}

func (t *RecallMaskedTool) recallByID(tenantID int64, params recallMaskedParams) (*ToolResult, error) {
	toolName, content, err := t.Store.RecallMasked(tenantID, params.ID)
	if err != nil {
		return nil, err
	}

	limit := params.Limit
	if limit <= 0 {
		limit = recallMaskedDefaultLimit
	}
	if limit > recallMaskedMaxLimit {
		limit = recallMaskedMaxLimit
	}

	if params.Pattern != "" || params.StartLine > 0 || params.EndLine > 0 {
		out, serr := formatRecallSearchOrLines(params.ID, content, params.Pattern, params.StartLine, params.EndLine, params.ContextLines, limit)
		if serr != nil {
			return nil, serr
		}
		return NewResult(out), nil
	}

	runes := []rune(content)
	totalRunes := len(runes)
	totalBytes := len(content)

	offset := params.Offset
	if offset < 0 {
		offset = 0
	}
	if offset > 0 {
		if offset >= totalRunes {
			return NewResult(fmt.Sprintf("⚠️ offset %d exceeds total length %d runes", offset, totalRunes)), nil
		}
		end := offset + limit
		if end > totalRunes {
			end = totalRunes
		}
		header := fmt.Sprintf("📂 [%s] %s\nbytes:%d runes:%d-%d/%d", params.ID, toolName, totalBytes, offset, end, totalRunes)
		return NewResult(header + "\n" + string(runes[offset:end])), nil
	}

	header := fmt.Sprintf("📂 [%s] %s\n", params.ID, toolName)
	header += fmt.Sprintf("bytes:%d runes:%d", totalBytes, totalRunes)

	if totalRunes <= limit {
		// 完整返回
		return NewResult(header + "\n" + content), nil
	}

	// 截断返回
	end := limit
	sliced := string(runes[:end])
	result := header + fmt.Sprintf(" (showing first %d of %d runes)\n\n%s\n\n... (truncated, %d more runes. Use a smaller scope or different query.)", limit, totalRunes, sliced, totalRunes-limit)
	return NewResult(result), nil
}
