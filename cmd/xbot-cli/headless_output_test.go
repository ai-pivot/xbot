package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestParseOutputFormat(t *testing.T) {
	cases := map[string]HeadlessOutputFormat{
		"":            OutputFormatText,
		"text":        OutputFormatText,
		"json":        OutputFormatJSON,
		"stream-json": OutputFormatStreamJSON,
		"ndjson":      OutputFormatStreamJSON,
	}
	for in, want := range cases {
		got, err := parseOutputFormat(in)
		if err != nil || got != want {
			t.Fatalf("parseOutputFormat(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	if _, err := parseOutputFormat("xml"); err == nil {
		t.Fatal("expected error for unsupported output format")
	}
}

func TestHeadlessWriter_JSONAndStreamJSON(t *testing.T) {
	// 1) json format emits exactly one valid JSON object.
	var jbuf bytes.Buffer
	jw := newHeadlessWriter(&jbuf, OutputFormatJSON, "/work", "gpt-5")
	jw.EmitInit()
	jw.EmitProgress(json.RawMessage(`{"phase":"thinking"}`))
	jw.EmitOutbound("final answer")
	jw.EmitResult(true, false, "")

	var jres map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(jbuf.Bytes()), &jres); err != nil {
		t.Fatalf("json output invalid: %v\n%s", err, jbuf.String())
	}
	if jres["ok"] != true || jres["content"] != "final answer" || jres["model"] != "gpt-5" {
		t.Fatalf("unexpected json result: %+v", jres)
	}

	// 2) stream-json format emits typed NDJSON lines (init -> progress -> outbound -> result).
	var sbuf bytes.Buffer
	sw := newHeadlessWriter(&sbuf, OutputFormatStreamJSON, "/work", "claude-sonnet")
	sw.EmitInit()
	sw.EmitProgress(json.RawMessage(`{"phase":"tool"}`))
	sw.EmitOutbound("hello")
	sw.EmitResult(true, false, "")

	lines := strings.Split(strings.TrimSpace(sbuf.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 NDJSON lines, got %d:\n%s", len(lines), sbuf.String())
	}
	wantTypes := []string{"init", "progress", "outbound", "result"}
	for i, line := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("line %d invalid json: %v", i, err)
		}
		if m["type"] != wantTypes[i] {
			t.Fatalf("line %d type = %v, want %q", i, m["type"], wantTypes[i])
		}
	}
}
