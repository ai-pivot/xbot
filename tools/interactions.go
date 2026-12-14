package tools

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"xbot/llm"
	"xbot/protocol"
)

// AskCreateFunc creates a unified AskCard and broadcasts it to web clients.
type AskCreateFunc func(card protocol.AskCard) (*protocol.AskCard, error)

// ArtifactWriteInput is passed from WriteArtifactTool to the serverapp hook.
type ArtifactWriteInput struct {
	Channel         string
	ChatID          string
	Slug            string
	Title           string
	Summary         string
	FileName        string
	MimeType        string
	Content         []byte
	SourcePath      string
	RequestFeedback bool
}

// ArtifactUpsertFunc persists an artifact file on disk + metadata in SQLite and broadcasts it.
type ArtifactUpsertFunc func(in ArtifactWriteInput) (*protocol.SessionArtifact, error)

var (
	interactionHooksMu sync.RWMutex
	askCreateHook      AskCreateFunc
	artifactUpsertHook ArtifactUpsertFunc
)

// SetInteractionHooks injects the runtime implementations for AskUserTool and WriteArtifactTool.
func SetInteractionHooks(askFn AskCreateFunc, artifactFn ArtifactUpsertFunc) {
	interactionHooksMu.Lock()
	askCreateHook = askFn
	artifactUpsertHook = artifactFn
	interactionHooksMu.Unlock()
}

func getAskCreateHook() AskCreateFunc {
	interactionHooksMu.RLock()
	fn := askCreateHook
	interactionHooksMu.RUnlock()
	return fn
}

func getArtifactUpsertHook() ArtifactUpsertFunc {
	interactionHooksMu.RLock()
	fn := artifactUpsertHook
	interactionHooksMu.RUnlock()
	return fn
}

// ---------------------------------------------------------------------------
// AskUserTool — unified blocking decision / clarification / approval primitive
// ---------------------------------------------------------------------------

type AskUserTool struct{}

func (t *AskUserTool) Name() string { return "AskUser" }

func (t *AskUserTool) Description() string {
	return `Ask the user a structured question or request confirmation/approval before proceeding.
Surfaces a sleek Inline Ask Dock right above the user's composer (and a global pending badge across sessions).
Use this ONLY when you genuinely need a decision, preference, or approval from the user.
For sharing plans, reports, charts, HTML previews, or generated files without blocking, use WriteArtifact instead.`
}

func (t *AskUserTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		{Name: "title", Type: "string", Description: "Short headline for the decision card (e.g. 'Schema Cleanup Confirmation')", Required: true},
		{Name: "prompt", Type: "string", Description: "Clear question or decision context shown to the user", Required: true},
		{Name: "mode", Type: "string", Description: "Selection mode: 'single' (default when options provided), 'multi', 'confirm' (approve/dismiss), or 'text'"},
		{Name: "severity", Type: "string", Description: "Visual emphasis: 'normal' (default), 'warning', or 'danger' (for destructive actions)"},
		{Name: "options", Type: "string", Description: `Optional JSON array of options: [{"id":"opt1","label":"Option label","description":"Optional detail","recommended":true}]`},
		{Name: "artifact_id", Type: "string", Description: "Optional artifact ID (returned by WriteArtifact) to link as clickable context inside the Ask card"},
	}
}

func (t *AskUserTool) Execute(ctx *ToolContext, raw string) (*ToolResult, error) {
	if ctx == nil || strings.TrimSpace(ctx.ChatID) == "" {
		return nil, fmt.Errorf("AskUser requires an active session context")
	}
	var p struct {
		Title      string          `json:"title"`
		Prompt     string          `json:"prompt"`
		Mode       string          `json:"mode"`
		Severity   string          `json:"severity"`
		Options    json.RawMessage `json:"options"`
		ArtifactID string          `json:"artifact_id"`
	}
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil, fmt.Errorf("invalid AskUser parameters: %w", err)
	}
	p.Title = strings.TrimSpace(p.Title)
	p.Prompt = strings.TrimSpace(p.Prompt)
	if p.Title == "" && p.Prompt == "" {
		return nil, fmt.Errorf("AskUser requires title or prompt")
	}
	if p.Title == "" {
		p.Title = p.Prompt
	}

	var opts []protocol.AskOption
	if len(p.Options) > 0 {
		// Accept either a JSON string containing an array or a direct JSON array.
		rawOpts := p.Options
		var asStr string
		if json.Unmarshal(p.Options, &asStr) == nil && strings.TrimSpace(asStr) != "" {
			rawOpts = json.RawMessage(asStr)
		}
		if err := json.Unmarshal(rawOpts, &opts); err != nil {
			// Fallback: accept []string options
			var strOpts []string
			if serr := json.Unmarshal(rawOpts, &strOpts); serr == nil {
				for i, lbl := range strOpts {
					opts = append(opts, protocol.AskOption{
						ID:    fmt.Sprintf("opt_%d", i+1),
						Label: lbl,
					})
				}
			} else {
				return nil, fmt.Errorf("invalid options JSON: %w", err)
			}
		}
		for i := range opts {
			if strings.TrimSpace(opts[i].ID) == "" {
				opts[i].ID = fmt.Sprintf("opt_%d", i+1)
			}
		}
	}

	fn := getAskCreateHook()
	if fn == nil {
		return nil, fmt.Errorf("AskUser is not wired in this runtime")
	}
	ch := strings.TrimSpace(ctx.Channel)
	if ch == "" {
		ch = "web"
	}
	created, err := fn(protocol.AskCard{
		Channel:    ch,
		ChatID:     ctx.ChatID,
		SenderID:   ctx.SenderID,
		Title:      p.Title,
		Prompt:     p.Prompt,
		Mode:       strings.TrimSpace(p.Mode),
		Severity:   strings.TrimSpace(p.Severity),
		Options:    opts,
		ArtifactID: strings.TrimSpace(p.ArtifactID),
	})
	if err != nil {
		return nil, fmt.Errorf("create AskCard: %w", err)
	}
	summary := fmt.Sprintf("AskCard created (id=%s, title=%q, status=%s). Stop and wait for the user's response.", created.ID, created.Title, created.Status)
	return &ToolResult{Summary: summary}, nil
}

// ---------------------------------------------------------------------------
// WriteArtifactTool — multi-type disk-backed Artifact publisher with versioning
// ---------------------------------------------------------------------------

type WriteArtifactTool struct{}

func (t *WriteArtifactTool) Name() string { return "WriteArtifact" }

func (t *WriteArtifactTool) Description() string {
	return `Publish or update a persistent, multi-type Artifact for the current session (Markdown plans/reports, images PNG/JPG/WebP, interactive HTML/SVG previews, code/JSON/YAML, CSV tables, PDF, audio, or video).
Artifacts appear in the session's Right Context Drawer and open in a rich Dockview split panel where the user can add inline text/line/image-pin comments or click Proceed.
Re-using the same 'slug' atomically updates the artifact in place and bumps its version (v1 -> v2) with built-in diff history.
Provide either 'content' (for text/markdown/html/svg/code/csv) OR 'source_path' (to publish an existing workspace file such as a generated image, chart, PDF, or dataset).`
}

func (t *WriteArtifactTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		{Name: "title", Type: "string", Description: "Human-readable artifact title", Required: true},
		{Name: "file_name", Type: "string", Description: "File name with extension (e.g. 'architecture_plan.md', 'latency_chart.png', 'flamegraph.html', 'bench.csv')", Required: true},
		{Name: "slug", Type: "string", Description: "Stable identifier within the session; re-writing the same slug upgrades version (v1 -> v2) with diff history"},
		{Name: "summary", Type: "string", Description: "Brief 1-2 sentence description shown in drawer and cards"},
		{Name: "content", Type: "string", Description: "Text content for Markdown, HTML, SVG, code, JSON, YAML, or CSV artifacts"},
		{Name: "source_path", Type: "string", Description: "Path to an existing file in the workspace to publish as an artifact (for images, PDFs, audio, video, or large generated files)"},
		{Name: "mime_type", Type: "string", Description: "Optional explicit MIME type (auto-detected from file_name and content if omitted)"},
		{Name: "request_feedback", Type: "boolean", Description: "Set true when this artifact is a plan/proposal awaiting user Proceed confirmation or inline comments"},
	}
}

func (t *WriteArtifactTool) Execute(ctx *ToolContext, raw string) (*ToolResult, error) {
	if ctx == nil || strings.TrimSpace(ctx.ChatID) == "" {
		return nil, fmt.Errorf("WriteArtifact requires an active session context")
	}
	var p struct {
		Slug            string `json:"slug"`
		Title           string `json:"title"`
		Summary         string `json:"summary"`
		FileName        string `json:"file_name"`
		MimeType        string `json:"mime_type"`
		Content         string `json:"content"`
		SourcePath      string `json:"source_path"`
		RequestFeedback bool   `json:"request_feedback"`
	}
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil, fmt.Errorf("invalid WriteArtifact parameters: %w", err)
	}
	p.SourcePath = strings.TrimSpace(p.SourcePath)
	if p.Content == "" && p.SourcePath == "" {
		return nil, fmt.Errorf("WriteArtifact requires either content or source_path")
	}
	if p.SourcePath != "" && !filepath.IsAbs(p.SourcePath) {
		baseDir := strings.TrimSpace(ctx.WorkingDir)
		if baseDir == "" {
			baseDir = strings.TrimSpace(ctx.WorkspaceRoot)
		}
		if baseDir != "" {
			p.SourcePath = filepath.Join(baseDir, p.SourcePath)
		}
	}

	fn := getArtifactUpsertHook()
	if fn == nil {
		return nil, fmt.Errorf("WriteArtifact is not wired in this runtime")
	}
	ch := strings.TrimSpace(ctx.Channel)
	if ch == "" {
		ch = "web"
	}
	art, err := fn(ArtifactWriteInput{
		Channel:         ch,
		ChatID:          ctx.ChatID,
		Slug:            strings.TrimSpace(p.Slug),
		Title:           strings.TrimSpace(p.Title),
		Summary:         strings.TrimSpace(p.Summary),
		FileName:        strings.TrimSpace(p.FileName),
		MimeType:        strings.TrimSpace(p.MimeType),
		Content:         []byte(p.Content),
		SourcePath:      p.SourcePath,
		RequestFeedback: p.RequestFeedback,
	})
	if err != nil {
		return nil, fmt.Errorf("WriteArtifact failed: %w", err)
	}
	summary := fmt.Sprintf("Artifact published (id=%s, slug=%s, file=%s, kind=%s, version=v%d, request_feedback=%v).",
		art.ID, art.Slug, art.FileName, art.Kind, art.Version, art.RequestFeedback)
	return &ToolResult{Summary: summary}, nil
}
