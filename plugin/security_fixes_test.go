package plugin

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPluginConfigStore_RejectsTraversalPluginID(t *testing.T) {
	store := NewPluginConfigStore(t.TempDir())
	for _, bad := range []string{"", ".", "..", "../evil", "a/b", `a\b`, "foo..bar"} {
		if _, err := store.Load(bad); err == nil {
			t.Errorf("Load(%q) should fail", bad)
		}
		if err := store.Save(bad, map[string]any{"k": "v"}); err == nil {
			t.Errorf("Save(%q) should fail", bad)
		}
		if err := store.Update(bad, "k", "v"); err == nil {
			t.Errorf("Update(%q) should fail", bad)
		}
	}
}

func TestJSONLineReader_RejectsOversizedLine(t *testing.T) {
	// Line just over maxJSONLineBytes must return error without OOM
	huge := bytes.Repeat([]byte("a"), maxJSONLineBytes+10)
	huge = append(huge, '\n')
	jr := newJSONLineReader(bytes.NewReader(huge))
	if _, err := jr.readLine(); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
		t.Fatalf("expected max size error, got: %v", err)
	}

	// Normal line succeeds
	normal := `{"result":"ok"}` + "\n"
	line, err := readBoundedLine(bufio.NewReader(strings.NewReader(normal)), 1024)
	if err != nil || string(bytes.TrimSpace(line)) != `{"result":"ok"}` {
		t.Fatalf("unexpected normal read: %q err=%v", line, err)
	}
}

func TestScriptPlugin_OutputsLRUCapAndEnvSanitization(t *testing.T) {
	sp := &scriptPlugin{}
	sp.outputMu.Lock()
	for i := 0; i < maxScriptOutputCacheDirs+20; i++ {
		wd := fmt.Sprintf("/tmp/dir-%03d", i)
		sp.ensureOutputDirLocked(wd)
		sp.outputs[wd]["w"] = "ok"
		// Ensure monotonic ordering for LRU test
		sp.outputLastUsed[wd] = time.Now().Add(time.Duration(i) * time.Millisecond)
	}
	count := len(sp.outputs)
	_, oldestStillPresent := sp.outputs["/tmp/dir-000"]
	_, newestPresent := sp.outputs[fmt.Sprintf("/tmp/dir-%03d", maxScriptOutputCacheDirs+19)]
	sp.outputMu.Unlock()

	if count > maxScriptOutputCacheDirs {
		t.Fatalf("outputs cache grew to %d, max is %d", count, maxScriptOutputCacheDirs)
	}
	if oldestStillPresent {
		t.Fatal("oldest workDir should have been evicted by LRU")
	}
	if !newestPresent {
		t.Fatal("newest workDir should still be present")
	}

	// sanitizeScriptEnv redacts secrets and caps size
	secret := "Authorization: Bearer sk-1234567890abcdefghijklmnop " + strings.Repeat("x", maxScriptEnvValueBytes*2)
	got := sanitizeScriptEnv(secret)
	if strings.Contains(got, "sk-1234567890") {
		t.Fatal("sanitizeScriptEnv leaked secret")
	}
	if len(got) > maxScriptEnvValueBytes {
		t.Fatalf("sanitizeScriptEnv exceeded cap: %d > %d", len(got), maxScriptEnvValueBytes)
	}
}

func TestMarkPluginError_SyncsActiveEntryToStateError(t *testing.T) {
	pm := NewPluginManager(t.TempDir())
	defer pm.Close()
	entry := &PluginEntry{
		Manifest: &PluginManifest{ID: "demo.stdio"},
		State:    StateActive,
	}
	pm.mu.Lock()
	pm.entries["demo.stdio"] = entry
	pm.mu.Unlock()

	pm.markPluginError("demo.stdio", context.DeadlineExceeded)
	entry.stateMu.Lock()
	st := entry.State
	entry.stateMu.Unlock()
	if st != StateError {
		t.Fatalf("expected StateError after markPluginError, got %v", st)
	}
}

func TestExtractZip_EnforcesLimitsAndRejectsZipSlip(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "slip.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("../escape.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("evil"))
	_ = zw.Close()
	_ = f.Close()

	if err := extractZip(zipPath, t.TempDir()); err == nil {
		t.Fatal("expected zip slip to be rejected")
	}
}
