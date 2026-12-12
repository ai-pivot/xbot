package tools

import "context"

// ToolOutputCallback receives throttled live output snapshots (tail preview)
// while a foreground tool (such as Shell) is still running, enabling real-time
// streaming output display in the Web UI without changing wire protocols.
type ToolOutputCallback func(output string)

type toolOutputCallbackKey struct{}

// WithToolOutputCallback attaches a live tool output callback to ctx.
func WithToolOutputCallback(ctx context.Context, cb ToolOutputCallback) context.Context {
	if cb == nil {
		return ctx
	}
	return context.WithValue(ctx, toolOutputCallbackKey{}, cb)
}

// ToolOutputCallbackFromCtx retrieves the live tool output callback from ctx, if any.
func ToolOutputCallbackFromCtx(ctx context.Context) ToolOutputCallback {
	if ctx == nil {
		return nil
	}
	cb, _ := ctx.Value(toolOutputCallbackKey{}).(ToolOutputCallback)
	return cb
}
