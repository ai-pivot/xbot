package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckFileSyntax_GoValid(t *testing.T) {
	src := []byte("package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Println(\"hello\")\n}\n")
	if got := CheckFileSyntax("main.go", src); got != "" {
		t.Fatalf("expected empty diagnostic for valid Go file, got:\n%s", got)
	}
}

func TestCheckFileSyntax_GoInvalidSingleError(t *testing.T) {
	src := []byte("package main\n\nfunc main() {\n\tx := (\n}\n")
	got := CheckFileSyntax("broken.go", src)
	if got == "" {
		t.Fatal("expected syntax error for invalid Go file")
	}
	if !strings.Contains(got, "broken.go:5:1:") && !strings.Contains(got, "broken.go:4:") {
		t.Errorf("expected file:line:col prefix in diagnostic, got:\n%s", got)
	}
}

func TestCheckFileSyntax_GoInvalidCapsAtFiveErrors(t *testing.T) {
	// Intentionally produce >5 distinct Go syntax errors on separate declarations.
	src := []byte(`package main
var a = ;
var b = ;
var c = ;
var d = ;
var e = ;
var f = ;
var g = ;
var h = ;
`)
	got := CheckFileSyntax("many.go", src)
	if got == "" {
		t.Fatal("expected syntax errors")
	}
	lines := strings.Split(got, "\n")
	// At most 5 error lines + 1 truncation notice line.
	if len(lines) > 6 {
		t.Errorf("expected at most 6 lines (5 errors + truncation summary), got %d:\n%s", len(lines), got)
	}
	errLines := 0
	for _, l := range lines {
		if strings.HasPrefix(l, "many.go:") {
			errLines++
		}
	}
	if errLines != 5 {
		t.Errorf("expected exactly 5 formatted error lines, got %d:\n%s", errLines, got)
	}
	if !strings.Contains(got, "more syntax error(s)") {
		t.Errorf("expected truncation summary line, got:\n%s", got)
	}
}

func TestCheckFileSyntax_JSONValid(t *testing.T) {
	cases := []string{
		`{"key": "value", "nums": [1, 2, 3], "ok": true}`,
		`[1, 2, 3]`,
		`"hello"`,
	}
	for _, c := range cases {
		if got := CheckFileSyntax("config.json", []byte(c)); got != "" {
			t.Errorf("expected valid JSON for %s, got: %s", c, got)
		}
	}
}

func TestCheckFileSyntax_JSONInvalidLineCol(t *testing.T) {
	// Line 1: {
	// Line 2:   "a": 1,
	// Line 3:   "b": }
	// '}' is at line 3, col 8.
	src := []byte("{\n  \"a\": 1,\n  \"b\": }\n")
	got := CheckFileSyntax("config.json", src)
	if got == "" {
		t.Fatal("expected JSON syntax error")
	}
	if !strings.HasPrefix(got, "config.json:3:8: ") {
		t.Errorf("expected config.json:3:8: prefix, got: %q", got)
	}
}

func TestCheckFileSyntax_JSONInvalidEdgeCases(t *testing.T) {
	t.Run("unexpected EOF", func(t *testing.T) {
		got := CheckFileSyntax("eof.json", []byte("{\n  \"a\": 1"))
		if got == "" {
			t.Fatal("expected error for truncated JSON")
		}
		if !strings.Contains(got, "eof.json:2:") {
			t.Errorf("expected line 2 in error, got: %q", got)
		}
	})

	t.Run("trailing garbage", func(t *testing.T) {
		got := CheckFileSyntax("trail.JSON", []byte("{\"a\":1}\ntrailing"))
		if got == "" {
			t.Fatal("expected error for trailing non-JSON text")
		}
		if !strings.Contains(got, "trail.JSON:2:1:") {
			t.Errorf("expected trail.JSON:2:1:, got: %q", got)
		}
	})

	t.Run("empty file", func(t *testing.T) {
		got := CheckFileSyntax("empty.json", []byte(""))
		if got == "" {
			t.Fatal("expected error for empty JSON file")
		}
		if !strings.Contains(got, "empty.json:1:1:") {
			t.Errorf("expected empty.json:1:1:, got: %q", got)
		}
	})
}

func TestCheckFileSyntax_UnsupportedExtensions(t *testing.T) {
	for _, path := range []string{"notes.txt", "README.md", "script.py", "Makefile", ""} {
		if got := CheckFileSyntax(path, []byte("{{{{ invalid syntax everywhere")); got != "" {
			t.Errorf("expected empty string for unsupported extension %q, got: %q", path, got)
		}
	}
}

func TestEditTools_InstantSyntaxFeedback(t *testing.T) {
	ws := t.TempDir()
	ctx := &ToolContext{
		Ctx:           t.Context(),
		WorkspaceRoot: ws,
	}

	createTool := &FileCreateTool{}
	replaceTool := &FileReplaceTool{}

	t.Run("FileCreate valid go has no warning", func(t *testing.T) {
		res, err := createTool.Execute(ctx, `{"path":"good.go","content":"package main\n\nfunc main() {}\n"}`)
		if err != nil {
			t.Fatalf("FileCreate failed: %v", err)
		}
		if strings.Contains(res.Summary, "Instant syntax check") {
			t.Errorf("unexpected syntax warning for valid Go file: %s", res.Summary)
		}
	})

	t.Run("FileCreate invalid go succeeds with warning", func(t *testing.T) {
		res, err := createTool.Execute(ctx, `{"path":"bad.go","content":"package main\n\nfunc main( {\n}\n"}`)
		if err != nil {
			t.Fatalf("FileCreate should succeed even with syntax error, got err: %v", err)
		}
		if !strings.Contains(res.Summary, "⚠️ Instant syntax check:") {
			t.Errorf("expected instant syntax check warning in summary, got: %s", res.Summary)
		}
		// File must still be written to disk.
		data, rerr := os.ReadFile(filepath.Join(ws, "bad.go"))
		if rerr != nil || !strings.Contains(string(data), "func main(") {
			t.Fatalf("expected file on disk, err=%v data=%q", rerr, string(data))
		}
	})

	t.Run("FileReplace introducing json syntax error succeeds with warning", func(t *testing.T) {
		_, err := createTool.Execute(ctx, `{"path":"cfg.json","content":"{\n  \"a\": 1\n}\n"}`)
		if err != nil {
			t.Fatalf("create cfg.json: %v", err)
		}
		res, err := replaceTool.Execute(ctx, `{"path":"cfg.json","old_string":"\"a\": 1","new_string":"\"a\": }"}`)
		if err != nil {
			t.Fatalf("FileReplace should succeed even with syntax error, got err: %v", err)
		}
		if !strings.Contains(res.Summary, "⚠️ Instant syntax check:") || !strings.Contains(res.Summary, "cfg.json:2:") {
			t.Errorf("expected json syntax warning on line 2, got: %s", res.Summary)
		}
	})

	t.Run("FileCreate sandbox invalid json succeeds with warning", func(t *testing.T) {
		sb := NewMockSandbox()
		sb.WorkspaceVal = "/workspace"
		sbCtx := &ToolContext{
			Ctx:          t.Context(),
			Sandbox:      sb,
			OriginUserID: "u1",
		}
		res, err := createTool.Execute(sbCtx, `{"path":"bad.json","content":"{\"x\": }"}`)
		if err != nil {
			t.Fatalf("sandbox FileCreate failed: %v", err)
		}
		if !strings.Contains(res.Summary, "⚠️ Instant syntax check:") {
			t.Errorf("expected instant syntax warning in sandbox summary, got: %s", res.Summary)
		}
	})
}
