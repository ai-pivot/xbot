package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func requireGit(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git binary not available in PATH")
	}
	return bin
}

func runCmd(t *testing.T, dir string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	// Strip inherited GIT_* env vars (e.g. GIT_DIR / GIT_INDEX_FILE injected
	// when running inside a git pre-commit hook) so test git commands operate
	// strictly on the temp workDir repository.
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v failed: %v\n%s", name, args, err, string(out))
	}
	return string(out)
}

func snapshotDirHashes(t *testing.T, root string) map[string]string {
	t.Helper()
	hashes := make(map[string]string)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		sum := sha256.Sum256(data)
		rel, _ := filepath.Rel(root, p)
		hashes[filepath.ToSlash(rel)] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return hashes
}

func TestCheckpointGit_FullWorkspaceRewindAndExcludes(t *testing.T) {
	requireGit(t)

	storeDir := t.TempDir()
	workDir := t.TempDir()

	store, err := NewCheckpointStore(storeDir)
	if err != nil {
		t.Fatalf("NewCheckpointStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	// Initial workspace state.
	mainPath := filepath.Join(workDir, "main.go")
	removePath := filepath.Join(workDir, "remove_me.txt")
	keepPath := filepath.Join(workDir, "keep_t1.txt")
	for p, data := range map[string]string{
		mainPath:   "package main\n// v0\n",
		removePath: "initial remove_me\n",
		keepPath:   "initial keep_t1\n",
	} {
		if err := os.WriteFile(p, []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// Capture before Turn 1.
	if err := store.CaptureTurn(1, workDir); err != nil {
		t.Fatalf("CaptureTurn(1): %v", err)
	}

	// Simulate Shell / external tool changes during Turn 1.
	addedT1 := filepath.Join(workDir, "added_t1.txt")
	if err := os.WriteFile(mainPath, []byte("package main\n// v1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(addedT1, []byte("created in turn 1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(removePath); err != nil {
		t.Fatal(err)
	}

	// Capture before Turn 2.
	if err := store.CaptureTurn(2, workDir); err != nil {
		t.Fatalf("CaptureTurn(2): %v", err)
	}

	// Simulate Shell changes during Turn 2: modify, add nested, delete, rename, plus excluded node_modules.
	addedT2 := filepath.Join(workDir, "sub", "added_t2.txt")
	if err := os.MkdirAll(filepath.Dir(addedT2), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(addedT2, []byte("created in turn 2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPath, []byte("package main\n// v2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(keepPath); err != nil {
		t.Fatal(err)
	}

	nodeModFile := filepath.Join(workDir, "node_modules", "pkg", "index.js")
	if err := os.MkdirAll(filepath.Dir(nodeModFile), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nodeModFile, []byte("module.exports = 1;\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Rewind to before Turn 2.
	res2, err := store.Rewind(2)
	if err != nil {
		t.Fatalf("Rewind(2): %v", err)
	}
	if len(res2.Errors) != 0 {
		t.Fatalf("Rewind(2) errors: %v", res2.Errors)
	}
	if len(res2.Restored) != 2 {
		t.Errorf("Rewind(2) Restored = %v, want 2 files (main.go, keep_t1.txt)", res2.Restored)
	}
	if len(res2.CreatedDel) != 1 || res2.CreatedDel[0] != addedT2 {
		t.Errorf("Rewind(2) CreatedDel = %v, want [%s]", res2.CreatedDel, addedT2)
	}

	if got, _ := os.ReadFile(mainPath); string(got) != "package main\n// v1\n" {
		t.Errorf("after Rewind(2), main.go = %q, want v1", string(got))
	}
	if got, _ := os.ReadFile(keepPath); string(got) != "initial keep_t1\n" {
		t.Errorf("after Rewind(2), keep_t1.txt = %q, want initial keep_t1", string(got))
	}
	if _, err := os.Stat(addedT2); !os.IsNotExist(err) {
		t.Errorf("after Rewind(2), added_t2.txt should be deleted")
	}
	if _, err := os.Stat(addedT1); err != nil {
		t.Errorf("after Rewind(2), added_t1.txt should still exist: %v", err)
	}
	// Excluded node_modules must NEVER be deleted by Rewind!
	if got, err := os.ReadFile(nodeModFile); err != nil || string(got) != "module.exports = 1;\n" {
		t.Errorf("node_modules file was unexpectedly modified/deleted: err=%v got=%q", err, string(got))
	}

	// Rewind all the way to before Turn 1.
	res1, err := store.Rewind(1)
	if err != nil {
		t.Fatalf("Rewind(1): %v", err)
	}
	if len(res1.Errors) != 0 {
		t.Fatalf("Rewind(1) errors: %v", res1.Errors)
	}
	if got, _ := os.ReadFile(mainPath); string(got) != "package main\n// v0\n" {
		t.Errorf("after Rewind(1), main.go = %q, want v0", string(got))
	}
	if got, _ := os.ReadFile(removePath); string(got) != "initial remove_me\n" {
		t.Errorf("after Rewind(1), remove_me.txt = %q, want initial remove_me", string(got))
	}
	if _, err := os.Stat(addedT1); !os.IsNotExist(err) {
		t.Errorf("after Rewind(1), added_t1.txt should be deleted")
	}
	// Excluded node_modules still untouched!
	if _, err := os.Stat(nodeModFile); err != nil {
		t.Errorf("node_modules should still be intact after Rewind(1): %v", err)
	}
}

func TestCheckpointGit_RenameRewind(t *testing.T) {
	requireGit(t)

	storeDir := t.TempDir()
	workDir := t.TempDir()
	store, err := NewCheckpointStore(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	origPath := filepath.Join(workDir, "alpha.go")
	renamedPath := filepath.Join(workDir, "beta.go")
	content := "package main\n\nfunc Alpha() string { return \"same content for rename detection\" }\n"
	if err := os.WriteFile(origPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	if err := store.CaptureTurn(1, workDir); err != nil {
		t.Fatalf("CaptureTurn(1): %v", err)
	}

	// Exact rename (would be R100 without --no-renames).
	if err := os.Rename(origPath, renamedPath); err != nil {
		t.Fatal(err)
	}

	res, err := store.Rewind(1)
	if err != nil {
		t.Fatalf("Rewind(1): %v", err)
	}
	if len(res.Errors) != 0 {
		t.Fatalf("Rewind(1) errors: %v", res.Errors)
	}
	if got, err := os.ReadFile(origPath); err != nil || string(got) != content {
		t.Errorf("alpha.go not restored: err=%v got=%q", err, string(got))
	}
	if _, err := os.Stat(renamedPath); !os.IsNotExist(err) {
		t.Errorf("beta.go should be deleted after rewind")
	}
}

func TestCheckpointGit_NeverTouchesProjectGit(t *testing.T) {
	gitBin := requireGit(t)

	storeDir := t.TempDir()
	workDir := t.TempDir()

	// Initialize a real project git repo inside workDir.
	runCmd(t, workDir, gitBin, "init")
	runCmd(t, workDir, gitBin, "config", "user.email", "test@example.com")
	runCmd(t, workDir, gitBin, "config", "user.name", "Test User")

	trackedFile := filepath.Join(workDir, "app.go")
	stagedFile := filepath.Join(workDir, "staged.txt")
	if err := os.WriteFile(trackedFile, []byte("package main\n// commit 1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, workDir, gitBin, "add", "app.go")
	runCmd(t, workDir, gitBin, "commit", "-m", "initial commit")

	// Also create a staged-but-uncommitted file to verify project .git/index is untouched.
	if err := os.WriteFile(stagedFile, []byte("staged content\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, workDir, gitBin, "add", "staged.txt")

	gitDir := filepath.Join(workDir, ".git")
	beforeHashes := snapshotDirHashes(t, gitDir)
	beforeHead := runCmd(t, workDir, gitBin, "rev-parse", "HEAD")
	beforeStatus := runCmd(t, workDir, gitBin, "status", "--porcelain")

	store, err := NewCheckpointStore(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	if err := store.CaptureTurn(1, workDir); err != nil {
		t.Fatalf("CaptureTurn(1): %v", err)
	}

	if err := os.WriteFile(trackedFile, []byte("package main\n// modified by agent\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "untracked.txt"), []byte("new\n"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := store.CaptureTurn(2, workDir); err != nil {
		t.Fatalf("CaptureTurn(2): %v", err)
	}

	if err := os.WriteFile(trackedFile, []byte("package main\n// turn 2 edit\n"), 0644); err != nil {
		t.Fatal(err)
	}

	if _, err := store.TurnDiff(1, 2); err != nil {
		t.Fatalf("TurnDiff(1, 2): %v", err)
	}
	if _, err := store.TurnDiff(1, -1); err != nil {
		t.Fatalf("TurnDiff(1, -1): %v", err)
	}
	if _, err := store.Rewind(1); err != nil {
		t.Fatalf("Rewind(1): %v", err)
	}

	// Assert project .git is byte-for-byte identical!
	afterHashes := snapshotDirHashes(t, gitDir)
	if len(beforeHashes) != len(afterHashes) {
		t.Fatalf(".git file count changed: before=%d after=%d", len(beforeHashes), len(afterHashes))
	}
	for k, beforeSum := range beforeHashes {
		if afterSum, ok := afterHashes[k]; !ok || afterSum != beforeSum {
			t.Errorf(".git/%s was modified! before=%s after=%s", k, beforeSum, afterSum)
		}
	}

	afterHead := runCmd(t, workDir, gitBin, "rev-parse", "HEAD")
	if beforeHead != afterHead {
		t.Errorf("HEAD changed: before=%q after=%q", beforeHead, afterHead)
	}
	afterStatus := runCmd(t, workDir, gitBin, "status", "--porcelain")
	if beforeStatus != afterStatus {
		t.Errorf("git status changed:\nbefore:\n%s\nafter:\n%s", beforeStatus, afterStatus)
	}
}

func TestCheckpointGit_TurnDiff(t *testing.T) {
	requireGit(t)

	storeDir := t.TempDir()
	workDir := t.TempDir()
	store, err := NewCheckpointStore(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	f := filepath.Join(workDir, "hello.go")
	if err := os.WriteFile(f, []byte("package main\n\nconst Version = 1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := store.CaptureTurn(1, workDir); err != nil {
		t.Fatalf("CaptureTurn(1): %v", err)
	}

	if err := os.WriteFile(f, []byte("package main\n\nconst Version = 2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := store.CaptureTurn(2, workDir); err != nil {
		t.Fatalf("CaptureTurn(2): %v", err)
	}

	if err := os.WriteFile(f, []byte("package main\n\nconst Version = 3\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Diff between Turn 1 and Turn 2.
	diff12, err := store.TurnDiff(1, 2)
	if err != nil {
		t.Fatalf("TurnDiff(1, 2): %v", err)
	}
	if !strings.Contains(diff12, "hello.go") || !strings.Contains(diff12, "-const Version = 1") || !strings.Contains(diff12, "+const Version = 2") {
		t.Errorf("unexpected TurnDiff(1, 2):\n%s", diff12)
	}

	// Diff between Turn 1 and current workspace (toTurn < 0).
	diffCur, err := store.TurnDiff(1, -1)
	if err != nil {
		t.Fatalf("TurnDiff(1, -1): %v", err)
	}
	if !strings.Contains(diffCur, "-const Version = 1") || !strings.Contains(diffCur, "+const Version = 3") {
		t.Errorf("unexpected TurnDiff(1, -1):\n%s", diffCur)
	}

	// Missing turn returns error.
	if _, err := store.TurnDiff(99, 2); err == nil {
		t.Error("expected error for missing fromTurn")
	}
}

func TestCheckpointGit_CapturedTurnsAndLatestTurnIdx(t *testing.T) {
	requireGit(t)

	storeDir := t.TempDir()
	workDir := t.TempDir()
	store, err := NewCheckpointStore(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	// Empty store.
	if got := store.LatestTurnIdx(); got != -1 {
		t.Fatalf("empty LatestTurnIdx() = %d, want -1", got)
	}
	if got := store.CapturedTurns(); len(got) != 0 {
		t.Fatalf("empty CapturedTurns() = %v, want empty", got)
	}

	f := filepath.Join(workDir, "a.txt")
	if err := os.WriteFile(f, []byte("v1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := store.CaptureTurn(1, workDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte("v2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := store.CaptureTurn(3, workDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte("v3\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := store.CaptureTurn(2, workDir); err != nil {
		t.Fatal(err)
	}
	// Duplicate turn index should be deduplicated.
	if err := store.CaptureTurn(3, workDir); err != nil {
		t.Fatal(err)
	}

	if got := store.LatestTurnIdx(); got != 3 {
		t.Fatalf("LatestTurnIdx() = %d, want 3", got)
	}
	gotTurns := store.CapturedTurns()
	wantTurns := []int{1, 2, 3}
	if len(gotTurns) != len(wantTurns) {
		t.Fatalf("CapturedTurns() = %v, want %v", gotTurns, wantTurns)
	}
	for i := range wantTurns {
		if gotTurns[i] != wantTurns[i] {
			t.Fatalf("CapturedTurns()[%d] = %d, want %d (full=%v)", i, gotTurns[i], wantTurns[i], gotTurns)
		}
	}

	// Rewind(2) truncates turns >= 2, leaving only turn 1.
	if _, err := store.Rewind(2); err != nil {
		t.Fatal(err)
	}
	if got := store.LatestTurnIdx(); got != 1 {
		t.Fatalf("after Rewind(2), LatestTurnIdx() = %d, want 1", got)
	}
	if got := store.CapturedTurns(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("after Rewind(2), CapturedTurns() = %v, want [1]", got)
	}
}

func TestCheckpointGit_RewindEarliestGTEAndTruncatesBothLogs(t *testing.T) {
	requireGit(t)

	storeDir := t.TempDir()
	workDir := t.TempDir()
	store, err := NewCheckpointStore(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	f := filepath.Join(workDir, "data.txt")
	if err := os.WriteFile(f, []byte("turn1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := store.CaptureTurn(1, workDir); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(FileSnapshot{TurnIdx: 1, FilePath: f, Existed: true, ContentB64: encodeB64("turn1\n")}); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(f, []byte("turn3_before\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := store.CaptureTurn(3, workDir); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(FileSnapshot{TurnIdx: 3, FilePath: f, Existed: true, ContentB64: encodeB64("turn3_before\n")}); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(f, []byte("turn3_after\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Rewind(2) has no exact turn 2; should match earliest >= 2 (turn 3).
	res, err := store.Rewind(2)
	if err != nil {
		t.Fatalf("Rewind(2): %v", err)
	}
	if len(res.Errors) != 0 {
		t.Fatalf("Rewind(2) errors: %v", res.Errors)
	}
	if got, _ := os.ReadFile(f); string(got) != "turn3_before\n" {
		t.Errorf("data.txt = %q, want turn3_before", string(got))
	}

	// Both changes.jsonl and turns.jsonl should have truncated turns >= 2.
	snaps, _ := store.ReadAll()
	if len(snaps) != 1 || snaps[0].TurnIdx != 1 {
		t.Errorf("expected only turn 1 in changes.jsonl, got %+v", snaps)
	}
	if _, err := store.TurnDiff(3, -1); err == nil {
		t.Error("turn 3 should have been truncated from turns.jsonl")
	}
}

func TestCheckpointGit_GracefulFallbackWithoutGit(t *testing.T) {
	storeDir := t.TempDir()
	workDir := t.TempDir()
	store, err := NewCheckpointStore(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	// Simulate missing git binary.
	store.gitLookPath = func() (string, error) {
		return "", errors.New("executable file not found in $PATH")
	}

	f := filepath.Join(workDir, "fallback.go")
	if err := os.WriteFile(f, []byte("original\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// CaptureTurn silently succeeds and does not create shadow.git.
	if err := store.CaptureTurn(1, workDir); err != nil {
		t.Fatalf("CaptureTurn without git should return nil, got: %v", err)
	}
	if _, err := os.Stat(filepath.Join(storeDir, "shadow.git")); !os.IsNotExist(err) {
		t.Error("shadow.git should not be created when git is unavailable")
	}

	// Non-existent workDir also silently returns nil.
	if err := store.CaptureTurn(1, filepath.Join(workDir, "does-not-exist")); err != nil {
		t.Fatalf("CaptureTurn on missing workDir should return nil, got: %v", err)
	}

	// Fallback to traditional changes.jsonl works seamlessly.
	if err := store.Write(FileSnapshot{
		TurnIdx:    1,
		ToolName:   "FileReplace",
		FilePath:   f,
		Existed:    true,
		ContentB64: encodeB64("original\n"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte("modified\n"), 0644); err != nil {
		t.Fatal(err)
	}

	res, err := store.Rewind(1)
	if err != nil {
		t.Fatalf("fallback Rewind(1): %v", err)
	}
	if len(res.Restored) != 1 || res.Restored[0] != f {
		t.Errorf("fallback Restored = %v, want [%s]", res.Restored, f)
	}
	if got, _ := os.ReadFile(f); string(got) != "original\n" {
		t.Errorf("fallback restore failed: got %q", string(got))
	}
}
