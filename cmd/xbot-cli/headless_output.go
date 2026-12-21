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
	mu                sync.Mutex
	w                 io.Writer
	format            HeadlessOutputFormat
	startTime         time.Time
	sessionID         string
	model             string
	prevContent       string
	finalText         string
	prevProgressIter  int
	prevReasoning     string
	prevStreamContent string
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

// compactProgressPayload converts TUI-oriented cumulative progress snapshots
// into O(N) append-only NDJSON frames so headless stream.ndjson does not blow up
// O(N^2) to multi-GB files on long reasoning runs.
func (h *headlessWriter) compactProgressPayload(payload json.RawMessage) any {
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		return payload
	}
	if iterF, ok := m["iteration"].(float64); ok {
		iter := int(iterF)
		if iter != h.prevProgressIter {
			h.prevProgressIter = iter
			h.prevReasoning = ""
			h.prevStreamContent = ""
		}
	}
	if rs, ok := m["reasoning_stream_content"].(string); ok {
		delete(m, "reasoning_stream_content")
		if strings.HasPrefix(rs, h.prevReasoning) {
			if delta := rs[len(h.prevReasoning):]; delta != "" {
				m["reasoning_delta"] = delta
			}
		} else if rs != "" {
			m["reasoning_delta"] = rs
		}
		h.prevReasoning = rs
	}
	if sc, ok := m["stream_content"].(string); ok {
		delete(m, "stream_content")
		if strings.HasPrefix(sc, h.prevStreamContent) {
			if delta := sc[len(h.prevStreamContent):]; delta != "" {
				m["content_delta"] = delta
			}
		} else if sc != "" {
			m["content_delta"] = sc
		}
		h.prevStreamContent = sc
	}
	delete(m, "iteration_history")
	return m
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
		"payload":   h.compactProgressPayload(payload),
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
