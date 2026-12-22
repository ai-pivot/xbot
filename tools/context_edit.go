package tools

import (
	"context"
	"encoding/json"
	"fmt"

	"xbot/llm"
)

// ContextEditHandler 是 engine 层实现的消息编辑回调接口。
type ContextEditHandler interface {
	HandleRequest(action string, params map[string]any) (string, error)
}

type contextEditHandlerKey struct{}

// WithContextEditHandler binds the editor for one agent Run to tool execution.
func WithContextEditHandler(ctx context.Context, handler ContextEditHandler) context.Context {
	if handler == nil {
		return ctx
	}
	return context.WithValue(ctx, contextEditHandlerKey{}, handler)
}

// ContextEditHandlerFromContext returns the editor bound to the current Run.
func ContextEditHandlerFromContext(ctx context.Context) ContextEditHandler {
	if ctx == nil {
		return nil
	}
	handler, _ := ctx.Value(contextEditHandlerKey{}).(ContextEditHandler)
	return handler
}

// ContextEditTool 允许 Agent 精确编辑上下文中的历史消息。
// 这是上下文管理的关键工具——不同于压缩（LLM 摘要），这是精确的手术式编辑。
//
// 特殊设计：这个工具通过 Handler 回调在 engine 层执行，因为它需要直接修改
// messages slice。标准 ToolResult 机制无法修改已有消息。
type ContextEditTool struct {
	Handler ContextEditHandler
}

func (t *ContextEditTool) Name() string { return "context_edit" }

func (t *ContextEditTool) Description() string {
	return `Edit, truncate, or delete older messages in conversation history to reclaim context space (cannot edit system messages, the current turn, or the last 3 messages). Use action="list" first.`
}

func (t *ContextEditTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		{Name: "action", Type: "string", Description: `"list", "delete_turn", "delete", "truncate", or "replace".`, Required: true},
		{Name: "turn_idx", Type: "integer", Description: `0-based turn index for "delete_turn".`, Required: false},
		{Name: "message_idx", Type: "integer", Description: `0-based message index for "delete"/"truncate"/"replace".`, Required: false},
		{Name: "max_chars", Type: "integer", Description: `Chars to keep for "truncate" (default 200).`, Required: false},
		{Name: "old_text", Type: "string", Description: `Text to find for "replace" (prefix "regex:" for regex).`, Required: false},
		{Name: "new_text", Type: "string", Description: `Replacement text for "replace" (empty = delete).`, Required: false},
		{Name: "reason", Type: "string", Description: "Brief reason for the edit.", Required: false},
	}
}

func (t *ContextEditTool) Execute(ctx *ToolContext, args string) (*ToolResult, error) {
	handler := t.Handler
	if ctx != nil {
		if ctx.ContextEditHandler != nil {
			handler = ctx.ContextEditHandler
		} else if contextual := ContextEditHandlerFromContext(ctx.Ctx); contextual != nil {
			handler = contextual
		}
	}
	if handler == nil {
		return nil, fmt.Errorf("context edit handler not available")
	}

	var raw map[string]any
	if err := json.Unmarshal([]byte(args), &raw); err != nil {
		return nil, err
	}

	action, ok := raw["action"].(string)
	if !ok || action == "" {
		return nil, fmt.Errorf("action is required")
	}

	result, err := handler.HandleRequest(action, raw)
	if err != nil {
		return nil, err
	}

	return NewResult(result), nil
}
