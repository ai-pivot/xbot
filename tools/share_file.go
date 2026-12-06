package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"xbot/llm"
)

// FileSharer publishes a local file as a web-accessible URL using the
// configured storage provider (local disk / Qiniu / S3). Web-only: only
// registered when the web channel is active and an OSS provider is
// configured. The agent calls ShareFile with a local path and gets back a
// URL it can embed in messages as markdown (![image](url) or [file](url)).
type FileSharer interface {
	ShareFile(localPath string, displayName string) (url string, err error)
}

// ShareFileTool is a web-specific tool that publishes a local file as a
// web-accessible URL. Only registered when the web channel is active.
type ShareFileTool struct {
	sharer FileSharer
}

func NewShareFileTool(sharer FileSharer) *ShareFileTool {
	return &ShareFileTool{sharer: sharer}
}

func (t *ShareFileTool) Name() string { return "share_file" }

func (t *ShareFileTool) Description() string {
	return `Publish a local file as a web-accessible URL that can be embedded in messages.

The file is uploaded to the configured storage provider (local disk / Qiniu / S3).
Returns a URL that renders in the web UI:
- Images: renders inline as markdown image syntax → ![name](url)
- Other files: downloadable link → [name](url)

**Web-only tool**: only available when the web channel is active.

Usage:
  share_file(path="/tmp/chart.png")
  → returns: /api/files/download?key=agent%2F<uuid>%2Fchart.png&inline=1
  → embed in reply: ![chart](/api/files/download?key=agent%2F...)

The URL is stable (never expires for local storage; TTL-based for cloud).`
}

func (t *ShareFileTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		{Name: "path", Type: "string", Description: "Local file path to publish (must be readable).", Required: true},
		{Name: "name", Type: "string", Description: "Display name for the file (defaults to the filename).", Required: false},
	}
}

func (t *ShareFileTool) Execute(ctx *ToolContext, input string) (*ToolResult, error) {
	var params struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(input), &params); err != nil {
		return nil, fmt.Errorf("parse args: %w", err)
	}
	if params.Path == "" {
		return nil, fmt.Errorf("path is required")
	}

	displayName := params.Name
	var url string
	var origPath string

	if shouldUseSandbox(ctx) {
		resolved, err := ResolveReadPath(ctx, params.Path)
		if err != nil {
			return nil, fmt.Errorf("file not accessible: %w", err)
		}
		origPath = resolved
		if displayName == "" {
			displayName = filepath.Base(resolved)
		}

		userID := ctx.OriginUserID
		if userID == "" {
			userID = ctx.SenderID
		}
		sandboxCtx, cancel := SandboxCtx()
		defer cancel()

		if st, serr := ctx.Sandbox.Stat(sandboxCtx, resolved, userID); serr == nil {
			if st.IsDir {
				return nil, fmt.Errorf("path is a directory: %s", params.Path)
			}
			if st.Size > maxDownloadSize {
				return nil, fmt.Errorf("file exceeds maximum allowed size (100MB)")
			}
		}

		data, err := ctx.Sandbox.ReadFile(sandboxCtx, resolved, userID)
		if err != nil {
			return nil, fmt.Errorf("file not accessible in sandbox: %w", err)
		}
		if len(data) > maxDownloadSize {
			return nil, fmt.Errorf("file exceeds maximum allowed size (100MB)")
		}

		tmpFile, err := os.CreateTemp("", "xbot-share-*"+filepath.Ext(resolved))
		if err != nil {
			return nil, fmt.Errorf("create temp file for share: %w", err)
		}
		tmpPath := tmpFile.Name()
		closed := false
		defer func() {
			if !closed {
				_ = tmpFile.Close()
			}
			_ = os.Remove(tmpPath)
		}()
		if _, err := tmpFile.Write(data); err != nil {
			return nil, fmt.Errorf("write temp file for share: %w", err)
		}
		if err := tmpFile.Close(); err != nil {
			closed = true
			return nil, fmt.Errorf("close temp file for share: %w", err)
		}
		closed = true

		url, err = t.sharer.ShareFile(tmpPath, displayName)
		if err != nil {
			return nil, fmt.Errorf("share file: %w", err)
		}
	} else {
		p, err := ResolveReadPath(ctx, params.Path)
		if err != nil {
			return nil, fmt.Errorf("file not accessible: %w", err)
		}
		origPath = p
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("file not accessible: %w", err)
		}
		if displayName == "" {
			displayName = filepath.Base(p)
		}
		url, err = t.sharer.ShareFile(p, params.Name)
		if err != nil {
			return nil, fmt.Errorf("share file: %w", err)
		}
	}

	ext := strings.ToLower(filepath.Ext(origPath))
	isImg := isImageExt(ext)

	var md string
	if isImg {
		md = fmt.Sprintf("![%s](%s)", displayName, url)
	} else {
		md = fmt.Sprintf("[%s](%s)", displayName, url)
	}

	// The model must be handed something it can ACT on. `url` is the
	// browser-facing reference (same-origin, rendered by the web UI) and is only
	// good for embedding in the reply — for local storage the file also sits on
	// disk, so the summary (which the model reads as the tool RESULT) names that
	// path instead of a URL no tool can fetch (P0 user report 2026-11-27).
	summary := fmt.Sprintf("Published %s → %s", displayName, url)
	if local, ok := LocalUploadRefPath(url); ok {
		summary = fmt.Sprintf("Published %s → local file: %s", displayName, local)
	}

	return &ToolResult{
		Summary: summary,
		Detail: fmt.Sprintf("File published successfully.\n\nEmbed URL (for the user's browser): %s\n\n"+
			"Embed in your reply:\n%s", url, md),
		Tips: fmt.Sprintf("Use this markdown in your reply to show the file to the user:\n%s", md),
	}, nil
}

// ── helpers ───────────────────────────────────────────────────────────

func isImageExt(ext string) bool {
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".bmp", ".ico":
		return true
	}
	return false
}
