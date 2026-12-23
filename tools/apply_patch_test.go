package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func mustPatchJSON(t *testing.T, patch string) string {
	t.Helper()
	b, err := json.Marshal(map[string]string{"patch": patch})
	if err != nil {
		t.Fatalf("marshal patch: %v", err)
	}
	return string(b)
}

func TestApplyPatch_RegisteredInDefaultRegistry(t *testing.T) {
	r := DefaultRegistry("flat")
	tool, ok := r.Get("ApplyPatch")
	if !ok || tool == nil {
		t.Fatal("expected ApplyPatch to be registered in DefaultRegistry")
	}
	if tool.Name() != "ApplyPatch" {
		t.Errorf("got tool name %q, want ApplyPatch", tool.Name())
	}
}

func TestApplyPatch_AddUpdateMoveDelete(t *testing.T) {
	ws := t.TempDir()
	ctx := &ToolContext{
		Ctx:           t.Context(),
		WorkspaceRoot: ws,
	}

	// Seed existing files.
	existingPath := filepath.Join(ws, "pkg", "calc.go")
	if err := os.MkdirAll(filepath.Dir(existingPath), 0755); err != nil {
		t.Fatal(err)
	}
	origCalc := "package pkg\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n\nfunc Sub(a, b int) int {\n\treturn a - b\n}\n"
	if err := os.WriteFile(existingPath, []byte(origCalc), 0755); err != nil {
		t.Fatal(err)
	}

	moveSrc := filepath.Join(ws, "old_name.txt")
	if err := os.WriteFile(moveSrc, []byte("hello\nworld\n"), 0750); err != nil {
		t.Fatal(err)
	}

	delPath := filepath.Join(ws, "obsolete.txt")
	if err := os.WriteFile(delPath, []byte("delete me\n"), 0644); err != nil {
		t.Fatal(err)
	}

	patch := `*** Begin Patch
*** Add File: sub/new.go
+package sub
+
+func Hello() string {
+	return "hi"
+}
*** Update File: pkg/calc.go
@@ func Add
 func Add(a, b int) int {
-	return a + b
+	return a + b + 1
 }
@@ func Sub
 func Sub(a, b int) int {
-	return a - b
+	return a - b - 1
 }
*** Update File: old_name.txt
*** Move to: renamed/new_name.txt
@@
 hello
-world
+xbot
*** Delete File: obsolete.txt
*** End Patch`

	tool := &ApplyPatchTool{}
	res, err := tool.Execute(ctx, mustPatchJSON(t, patch))
	if err != nil {
		t.Fatalf("ApplyPatch failed: %v", err)
	}

	// 1. Check added file.
	added, err := os.ReadFile(filepath.Join(ws, "sub", "new.go"))
	if err != nil {
		t.Fatalf("read sub/new.go: %v", err)
	}
	wantAdded := "package sub\n\nfunc Hello() string {\n\treturn \"hi\"\n}\n"
	if string(added) != wantAdded {
		t.Errorf("sub/new.go =\n%q\nwant:\n%q", string(added), wantAdded)
	}

	// 2. Check multi-hunk updated file & preserved mode.
	calcInfo, err := os.Stat(existingPath)
	if err != nil {
		t.Fatalf("stat pkg/calc.go: %v", err)
	}
	if runtime.GOOS != "windows" && calcInfo.Mode().Perm() != 0755 {
		t.Errorf("pkg/calc.go mode = %o, want 0755", calcInfo.Mode().Perm())
	}
	calcData, _ := os.ReadFile(existingPath)
	wantCalc := "package pkg\n\nfunc Add(a, b int) int {\n\treturn a + b + 1\n}\n\nfunc Sub(a, b int) int {\n\treturn a - b - 1\n}\n"
	if string(calcData) != wantCalc {
		t.Errorf("pkg/calc.go =\n%q\nwant:\n%q", string(calcData), wantCalc)
	}

	// 3. Check moved file & preserved mode.
	if _, err := os.Stat(moveSrc); !os.IsNotExist(err) {
		t.Errorf("old_name.txt should be deleted after Move to")
	}
	movedPath := filepath.Join(ws, "renamed", "new_name.txt")
	movedInfo, err := os.Stat(movedPath)
	if err != nil {
		t.Fatalf("stat moved file: %v", err)
	}
	if runtime.GOOS != "windows" && movedInfo.Mode().Perm() != 0750 {
		t.Errorf("moved file mode = %o, want 0750", movedInfo.Mode().Perm())
	}
	movedData, _ := os.ReadFile(movedPath)
	if string(movedData) != "hello\nxbot\n" {
		t.Errorf("moved content = %q, want %q", string(movedData), "hello\nxbot\n")
	}

	// 4. Check deleted file.
	if _, err := os.Stat(delPath); !os.IsNotExist(err) {
		t.Errorf("obsolete.txt should be deleted")
	}

	// 5. Check summary and diff metadata.
	for _, marker := range []string{"A sub/new.go", "M pkg/calc.go", "R old_name.txt -> renamed/new_name.txt", "D obsolete.txt"} {
		if !strings.Contains(res.Summary, marker) {
			t.Errorf("summary missing %q:\n%s", marker, res.Summary)
		}
	}
	if res.Metadata["diff"] == "" {
		t.Error("expected non-empty unified diff in Metadata[\"diff\"]")
	}
	if strings.Contains(res.Summary, "Instant syntax check") {
		t.Errorf("unexpected syntax warning on valid Go files:\n%s", res.Summary)
	}
}

func TestApplyPatch_FuzzyWhitespaceMatch(t *testing.T) {
	ws := t.TempDir()
	ctx := &ToolContext{Ctx: t.Context(), WorkspaceRoot: ws}

	filePath := filepath.Join(ws, "indent.go")
	orig := "package main\n\nfunc run() {\n\tif true {\n\t\tx := 1\n\t\t_ = x\n\t}\n}\n"
	if err := os.WriteFile(filePath, []byte(orig), 0644); err != nil {
		t.Fatal(err)
	}

	// Patch uses spaces instead of tabs.
	patch := `*** Begin Patch
*** Update File: indent.go
@@
   if true {
       x := 1
-      _ = x
+      _ = x + 1
   }
*** End Patch`

	tool := &ApplyPatchTool{}
	if _, err := tool.Execute(ctx, mustPatchJSON(t, patch)); err != nil {
		t.Fatalf("fuzzy ApplyPatch failed: %v", err)
	}

	got, _ := os.ReadFile(filePath)
	want := "package main\n\nfunc run() {\n\tif true {\n\t\tx := 1\n\t\t_ = x + 1\n\t}\n}\n"
	if string(got) != want {
		t.Errorf("got:\n%q\nwant:\n%q", string(got), want)
	}
}

func TestApplyPatch_BlankLineSeparatorsBetweenSections(t *testing.T) {
	ws := t.TempDir()
	ctx := &ToolContext{Ctx: t.Context(), WorkspaceRoot: ws}

	aPath := filepath.Join(ws, "a.txt")
	bPath := filepath.Join(ws, "b.txt")
	if err := os.WriteFile(aPath, []byte("one\n\ntwo\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bPath, []byte("foo\nbar\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Contains both a bare empty line INSIDE hunk 1 (between "one" and "two")
	// and a bare empty separator line BETWEEN a.txt and b.txt (and before End Patch).
	patch := "*** Begin Patch\n*** Update File: a.txt\n@@\n one\n\n-two\n+TWO\n\n*** Update File: b.txt\n@@\n-foo\n+FOO\n\n*** End Patch\n"

	tool := &ApplyPatchTool{}
	if _, err := tool.Execute(ctx, mustPatchJSON(t, patch)); err != nil {
		t.Fatalf("ApplyPatch failed: %v", err)
	}
	if got, _ := os.ReadFile(aPath); string(got) != "one\n\nTWO\n" {
		t.Errorf("a.txt = %q, want %q", string(got), "one\n\nTWO\n")
	}
	if got, _ := os.ReadFile(bPath); string(got) != "FOO\nbar\n" {
		t.Errorf("b.txt = %q, want %q", string(got), "FOO\nbar\n")
	}
}

func TestApplyPatch_AtomicFailureZeroWrites(t *testing.T) {
	ws := t.TempDir()
	ctx := &ToolContext{Ctx: t.Context(), WorkspaceRoot: ws}

	firstPath := filepath.Join(ws, "first.go")
	secondPath := filepath.Join(ws, "second.go")
	origFirst := "package main\n\nvar First = 1\n"
	origSecond := "package main\n\nvar Second = 2\n"
	if err := os.WriteFile(firstPath, []byte(origFirst), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secondPath, []byte(origSecond), 0644); err != nil {
		t.Fatal(err)
	}

	// First file update + third file add are valid, but second file hunk fails!
	patch := `*** Begin Patch
*** Update File: first.go
@@
-var First = 1
+var First = 999
*** Add File: created.go
+package main
*** Update File: second.go
@@
-var NonExistent = 42
+var Second = 999
*** End Patch`

	tool := &ApplyPatchTool{}
	_, err := tool.Execute(ctx, mustPatchJSON(t, patch))
	if err == nil {
		t.Fatal("expected error when second file hunk fails")
	}
	if !strings.Contains(err.Error(), "hunk #1") {
		t.Errorf("error should mention hunk index, got: %v", err)
	}

	// Assert ZERO files were touched!
	gotFirst, _ := os.ReadFile(firstPath)
	if string(gotFirst) != origFirst {
		t.Errorf("ATOMICITY VIOLATION: first.go was modified despite later failure! got=%q", string(gotFirst))
	}
	gotSecond, _ := os.ReadFile(secondPath)
	if string(gotSecond) != origSecond {
		t.Errorf("second.go was modified! got=%q", string(gotSecond))
	}
	if _, statErr := os.Stat(filepath.Join(ws, "created.go")); !os.IsNotExist(statErr) {
		t.Errorf("ATOMICITY VIOLATION: created.go was written despite later failure!")
	}
}

func TestApplyPatch_AmbiguousHunkErrorIncludesIndex(t *testing.T) {
	ws := t.TempDir()
	ctx := &ToolContext{Ctx: t.Context(), WorkspaceRoot: ws}

	filePath := filepath.Join(ws, "dup.txt")
	orig := "header\nrepeat\nmiddle\nrepeat\nfooter\n"
	if err := os.WriteFile(filePath, []byte(orig), 0644); err != nil {
		t.Fatal(err)
	}

	patch := `*** Begin Patch
*** Update File: dup.txt
@@
-header
+HEADER
@@
-repeat
+UNIQUE
*** End Patch`

	tool := &ApplyPatchTool{}
	_, err := tool.Execute(ctx, mustPatchJSON(t, patch))
	if err == nil {
		t.Fatal("expected ambiguous match error on hunk #2")
	}
	if !strings.Contains(err.Error(), "hunk #2") || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("expected error mentioning hunk #2 and ambiguous, got: %v", err)
	}

	// Hunk #1 must NOT have been committed.
	got, _ := os.ReadFile(filePath)
	if string(got) != orig {
		t.Errorf("file modified despite hunk #2 failure: got=%q", string(got))
	}
}

func TestApplyPatch_PathEscapeBlocked(t *testing.T) {
	outer := t.TempDir()
	ws := filepath.Join(outer, "workspace")
	if err := os.MkdirAll(ws, 0755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outer, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret\n"), 0644); err != nil {
		t.Fatal(err)
	}

	ctx := &ToolContext{Ctx: t.Context(), WorkspaceRoot: ws}
	tool := &ApplyPatchTool{}

	t.Run("relative traversal add blocked", func(t *testing.T) {
		patch := `*** Begin Patch
*** Add File: ../escaped.txt
+pwned
*** End Patch`
		if _, err := tool.Execute(ctx, mustPatchJSON(t, patch)); err == nil {
			t.Fatal("expected path escape error")
		}
		if _, err := os.Stat(filepath.Join(outer, "escaped.txt")); !os.IsNotExist(err) {
			t.Fatal("escaped.txt should not have been created")
		}
	})

	t.Run("absolute outside update blocked", func(t *testing.T) {
		patch := "*** Begin Patch\n*** Update File: " + outsideFile + "\n@@\n-secret\n+hacked\n*** End Patch"
		if _, err := tool.Execute(ctx, mustPatchJSON(t, patch)); err == nil {
			t.Fatal("expected path escape error on outside update")
		}
		data, _ := os.ReadFile(outsideFile)
		if string(data) != "secret\n" {
			t.Errorf("outside file was modified: %q", string(data))
		}
	})

	t.Run("move to outside blocked", func(t *testing.T) {
		inPath := filepath.Join(ws, "in.txt")
		if err := os.WriteFile(inPath, []byte("ok\n"), 0644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: in.txt\n*** Move to: ../moved_out.txt\n@@\n-ok\n+no\n*** End Patch"
		if _, err := tool.Execute(ctx, mustPatchJSON(t, patch)); err == nil {
			t.Fatal("expected path escape error on Move to")
		}
		if _, err := os.Stat(inPath); err != nil {
			t.Errorf("in.txt should remain untouched: %v", err)
		}
	})
}

func TestApplyPatch_InstantSyntaxFeedback(t *testing.T) {
	ws := t.TempDir()
	ctx := &ToolContext{Ctx: t.Context(), WorkspaceRoot: ws}

	patch := `*** Begin Patch
*** Add File: broken.go
+package main
+
+func broken( {
+}
*** Add File: broken.json
+{
+  "k": }
*** End Patch`

	tool := &ApplyPatchTool{}
	res, err := tool.Execute(ctx, mustPatchJSON(t, patch))
	if err != nil {
		t.Fatalf("ApplyPatch should succeed even with syntax diagnostics, got: %v", err)
	}
	if !strings.Contains(res.Summary, "⚠️ Instant syntax check:") {
		t.Fatalf("expected instant syntax check warning in summary:\n%s", res.Summary)
	}
	if !strings.Contains(res.Summary, "broken.go:") || !strings.Contains(res.Summary, "broken.json:2:") {
		t.Errorf("expected both Go and JSON diagnostics in summary:\n%s", res.Summary)
	}
}

func TestApplyPatch_SandboxMode(t *testing.T) {
	sb := NewMockSandbox()
	sb.WorkspaceVal = "/workspace"
	sb.SetFile("/workspace/a.go", []byte("package a\n\nvar X = 1\n"))
	sb.SetFile("/workspace/del.txt", []byte("bye\n"))
	sb.SetFile("/workspace/move.txt", []byte("mv\n"))

	ctx := &ToolContext{
		Ctx:          t.Context(),
		Sandbox:      sb,
		OriginUserID: "user1",
	}

	tool := &ApplyPatchTool{}

	t.Run("atomic failure leaves sandbox untouched", func(t *testing.T) {
		badPatch := `*** Begin Patch
*** Update File: a.go
@@
-var X = 1
+var X = 2
*** Update File: missing.go
@@
-foo
+bar
*** End Patch`
		if _, err := tool.Execute(ctx, mustPatchJSON(t, badPatch)); err == nil {
			t.Fatal("expected error for missing file")
		}
		data, _ := sb.ReadFile(t.Context(), "/workspace/a.go", "user1")
		if string(data) != "package a\n\nvar X = 1\n" {
			t.Errorf("sandbox a.go was mutated on atomic failure: %q", string(data))
		}
	})

	t.Run("sandbox escape blocked", func(t *testing.T) {
		escPatch := `*** Begin Patch
*** Add File: ../../etc/evil.txt
+evil
*** End Patch`
		if _, err := tool.Execute(ctx, mustPatchJSON(t, escPatch)); err == nil {
			t.Fatal("expected sandbox path escape error")
		}
	})

	t.Run("full add update move delete in sandbox", func(t *testing.T) {
		patch := `*** Begin Patch
*** Add File: sub/new.json
+{"ok": true}
*** Update File: a.go
@@
-var X = 1
+var X = 42
*** Update File: move.txt
*** Move to: moved/dest.txt
@@
-mv
+moved
*** Delete File: del.txt
*** End Patch`

		res, err := tool.Execute(ctx, mustPatchJSON(t, patch))
		if err != nil {
			t.Fatalf("sandbox ApplyPatch failed: %v", err)
		}
		if res.Metadata["diff"] == "" {
			t.Error("expected diff metadata in sandbox mode")
		}

		if got, err := sb.ReadFile(t.Context(), "/workspace/sub/new.json", "user1"); err != nil || string(got) != "{\"ok\": true}\n" {
			t.Errorf("sub/new.json = %q, err=%v", string(got), err)
		}
		if got, err := sb.ReadFile(t.Context(), "/workspace/a.go", "user1"); err != nil || string(got) != "package a\n\nvar X = 42\n" {
			t.Errorf("a.go = %q, err=%v", string(got), err)
		}
		if got, err := sb.ReadFile(t.Context(), "/workspace/moved/dest.txt", "user1"); err != nil || string(got) != "moved\n" {
			t.Errorf("moved/dest.txt = %q, err=%v", string(got), err)
		}
		if _, err := sb.Stat(t.Context(), "/workspace/move.txt", "user1"); err == nil {
			t.Error("move.txt should have been removed")
		}
		if _, err := sb.Stat(t.Context(), "/workspace/del.txt", "user1"); err == nil {
			t.Error("del.txt should have been removed")
		}
	})
}

func TestApplyPatch_ConsolidatesDeleteAndAddSameFileIntoSingleNetDiff(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "page.tsx")

	var oldLines []string
	var newLines []string
	for i := 1; i <= 260; i++ {
		oldLines = append(oldLines, fmt.Sprintf("const line_%d = %d;", i, i))
		if i <= 250 {
			newLines = append(newLines, fmt.Sprintf("const line_%d = %d;", i, i))
		}
	}
	// Modify 2 lines and add 1 new line (net: +3 adds, -12 dels vs old 260 lines -> 251 lines)
	newLines[0] = "const line_1 = 999;"
	newLines[1] = "const line_2 = 888;"
	newLines = append(newLines, "const extra = true;")

	if err := os.WriteFile(target, []byte(strings.Join(oldLines, "\n")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	var patchB strings.Builder
	patchB.WriteString("*** Begin Patch\n")
	patchB.WriteString("*** Delete File: page.tsx\n")
	patchB.WriteString("*** Add File: page.tsx\n")
	for _, l := range newLines {
		patchB.WriteString("+" + l + "\n")
	}
	patchB.WriteString("*** End Patch")

	tool := &ApplyPatchTool{}
	ctx := &ToolContext{Ctx: t.Context(), WorkspaceRoot: dir, CurrentDir: dir}
	res, err := tool.Execute(ctx, mustPatchJSON(t, patchB.String()))
	if err != nil {
		t.Fatalf("ApplyPatch failed: %v", err)
	}

	diff := res.Metadata["diff"]
	if count := strings.Count(diff, "+++ b/"); count != 1 {
		t.Fatalf("expected 1 consolidated net diff header, got %d:\n%s", count, diff)
	}
	var stats []DiffFileStat
	if err := json.Unmarshal([]byte(res.Metadata["diff_stats"]), &stats); err != nil {
		t.Fatalf("expected valid diff_stats JSON, got %q: %v", res.Metadata["diff_stats"], err)
	}
	if len(stats) != 1 || stats[0].Adds != 3 || stats[0].Dels != 12 {
		t.Fatalf("unexpected net diff stats: %+v (want 1 entry with +3/-12)", stats)
	}
}
