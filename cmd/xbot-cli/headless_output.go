package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// HeadlessOutputFormat controls stdout rendering in non-interactive (`-p`) mode.
type HeadlessOutputFormat string

const (
	OutputFormatText       HeadlessOutputFormat = "text"
	OutputFormatJSON       HeadlessOutputFormat = "json"
	OutputFormatStreamJSON HeadlessOutputFormat = "stream-json"
)

// parseOutputFormat validates the --output-format flag value.
func parseOutputFormat(raw string) (HeadlessOutputFormat, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "text":
		return OutputFormatText, nil
	case "json":
		return OutputFormatJSON, nil
	case "stream-json", "ndjson":
		return OutputFormatStreamJSON, nil
	default:
		return "", fmt.Errorf("invalid --output-format %q (want text, json, or stream-json)", raw)
	}
}

// headlessWriter formats non-interactive events as text, single JSON object, or
// typed NDJSON (`stream-json`) for CI/SDK/automation consumers.
type headlessWriter struct {
	mu          sync.Mutex
	w           io.Writer
	format      HeadlessOutputFormat
	startTime   time.Time
	sessionID   string
	model       string
	prevContent string
	finalText   string
}

func newHeadlessWriter(w io.Writer, format HeadlessOutputFormat, sessionID, model string) *headlessWriter {
	if format == "" {
		format = OutputFormatText
	}
	return &headlessWriter{
		w:         w,
		format:    format,
		startTime: time.Now(),
		sessionID: sessionID,
		model:     model,
	}
}

func (h *headlessWriter) writeNDJSON(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = h.w.Write(append(data, '\n'))
}

// EmitInit emits the initial metadata frame in stream-json mode.
func (h *headlessWriter) EmitInit() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.format != OutputFormatStreamJSON {
		return
	}
	h.writeNDJSON(map[string]any{
		"type":       "init",
		"session_id": h.sessionID,
		"model":      h.model,
		"timestamp":  time.Now().UTC().Format(time.RFC3339Nano),
	})
}

// EmitProgress forwards structured progress payloads in stream-json mode.
func (h *headlessWriter) EmitProgress(payload json.RawMessage) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.format != OutputFormatStreamJSON || len(payload) == 0 {
		return
	}
	h.writeNDJSON(map[string]any{
		"type":      "progress",
		"payload":   payload,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
	})
}

// EmitOutbound records an outbound message and writes streaming text or NDJSON.
func (h *headlessWriter) EmitOutbound(content string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.finalText = content
	switch h.format {
	case OutputFormatText:
		if strings.HasPrefix(content, h.prevContent) {
			if delta := content[len(h.prevContent):]; delta != "" {
				_, _ = io.WriteString(h.w, delta)
			}
		} else if content != "" {
			_, _ = io.WriteString(h.w, content)
		}
		h.prevContent = content
	case OutputFormatStreamJSON:
		h.writeNDJSON(map[string]any{
			"type":      "outbound",
			"content":   content,
			"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		})
	case OutputFormatJSON:
		// Buffered until EmitResult so stdout contains exactly one JSON object.
	}
}

// EmitResult finalizes stdout output when the run completes or is interrupted.
func (h *headlessWriter) EmitResult(ok bool, interrupted bool, errMsg string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	elapsedMS := time.Since(h.startTime).Milliseconds()
	switch h.format {
	case OutputFormatText:
		if !interrupted {
			_, _ = io.WriteString(h.w, "\n")
		}
	case OutputFormatJSON:
		rec := map[string]any{
			"ok":          ok,
			"interrupted": interrupted,
			"session_id":  h.sessionID,
			"model":       h.model,
			"content":     h.finalText,
			"elapsed_ms":  elapsedMS,
		}
		if errMsg != "" {
			rec["error"] = errMsg
		}
		h.writeNDJSON(rec)
	case OutputFormatStreamJSON:
		rec := map[string]any{
			"type":        "result",
			"ok":          ok,
			"interrupted": interrupted,
			"session_id":  h.sessionID,
			"model":       h.model,
			"content":     h.finalText,
			"elapsed_ms":  elapsedMS,
			"timestamp":   time.Now().UTC().Format(time.RFC3339Nano),
		}
		if errMsg != "" {
			rec["error"] = errMsg
		}
		h.writeNDJSON(rec)
	}
}
