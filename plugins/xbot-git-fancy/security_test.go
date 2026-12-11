package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestGitDiff_RejectsTraversalAndEscapingSymlink(t *testing.T) {
	dir := tempGitRepo(t)
	outside := filepath.Join(filepath.Dir(dir), "secret_outside.txt")
	if err := os.WriteFile(outside, []byte("TOP_SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(outside) }()

	// Path traversal via ..
	if _, err := gitDiff(dir, "../secret_outside.txt", ""); err == nil {
		t.Fatal("expected gitDiff to reject .. traversal")
	}
	// Absolute path
	if _, err := gitDiff(dir, outside, ""); err == nil {
		t.Fatal("expected gitDiff to reject absolute path")
	}
	// Symlink inside repo pointing outside repo
	if runtime.GOOS != "windows" {
		link := filepath.Join(dir, "leak.txt")
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		if _, err := gitDiff(dir, "leak.txt", ""); err == nil {
			t.Fatal("expected gitDiff to reject symlink pointing outside repo")
		}
	}
}

func TestGitCommit_RejectsFlagInjectionHash(t *testing.T) {
	dir := tempGitRepo(t)
	res, err := gitCommit(dir, "--output=/tmp/pwned")
	if err != nil {
		t.Fatalf("unexpected rpc error: %v", err)
	}
	if res == nil || res.Result == "" {
		t.Fatal("expected error JSON in rpc result for invalid commit hash")
	}
	if _, err := gitDiff(dir, "a.txt", "--flag-injection"); err == nil {
		t.Fatal("expected gitDiff to reject invalid commitHash starting with '-'")
	}
}
