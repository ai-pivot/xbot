package tools

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var worktreeSanitizeRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

// SubAgentWorktree holds metadata for an isolated git worktree allocated for a
// parallel SubAgent run. On non-git workspaces or minimal OS environments
// (e.g. RISC-V OS without `git`), allocation gracefully returns (nil, nil) so
// the SubAgent falls back seamlessly to the shared workspace.
type SubAgentWorktree struct {
	RepoRoot     string
	WorktreePath string
	BranchName   string
}

// CreateSubAgentWorktree creates an isolated git worktree under
// `<repoRoot>/.xbot-worktrees/<safeInstance>` on a new branch `xbot/<safeInstance>-<ts>`.
// Returns (nil, nil) when `git` is unavailable or `cwd` is not inside a git repo.
func CreateSubAgentWorktree(ctx context.Context, cwd, instance string) (*SubAgentWorktree, error) {
	if strings.TrimSpace(cwd) == "" {
		return nil, nil
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return nil, nil // graceful degradation on minimal/RISC-V OS without git
	}

	rootCmd := exec.CommandContext(ctx, gitBin, "-C", cwd, "rev-parse", "--show-toplevel")
	rootOut, err := rootCmd.Output()
	if err != nil {
		return nil, nil // not inside a git repository
	}
	repoRoot := strings.TrimSpace(string(rootOut))
	if repoRoot == "" {
		return nil, nil
	}

	safeInst := worktreeSanitizeRe.ReplaceAllString(strings.TrimSpace(instance), "-")
	safeInst = strings.Trim(safeInst, "-.")
	if safeInst == "" {
		safeInst = "subagent"
	}
	if len(safeInst) > 40 {
		safeInst = safeInst[:40]
	}

	wtBase := filepath.Join(repoRoot, ".xbot-worktrees")
	if err := os.MkdirAll(wtBase, 0o755); err != nil {
		return nil, fmt.Errorf("create worktree dir: %w", err)
	}
	wtPath := filepath.Join(wtBase, safeInst)
	branchName := fmt.Sprintf("xbot/%s-%d", safeInst, time.Now().Unix()%100000)

	// Reuse existing worktree if already created for the same interactive instance.
	if info, statErr := os.Stat(filepath.Join(wtPath, ".git")); statErr == nil && info != nil {
		curBranchOut, _ := exec.CommandContext(ctx, gitBin, "-C", wtPath, "rev-parse", "--abbrev-ref", "HEAD").Output()
		return &SubAgentWorktree{
			RepoRoot:     repoRoot,
			WorktreePath: wtPath,
			BranchName:   strings.TrimSpace(string(curBranchOut)),
		}, nil
	}

	addCmd := exec.CommandContext(ctx, gitBin, "-C", repoRoot, "worktree", "add", "-b", branchName, wtPath, "HEAD")
	var stderr bytes.Buffer
	addCmd.Stderr = &stderr
	if err := addCmd.Run(); err != nil {
		return nil, fmt.Errorf("git worktree add failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}

	return &SubAgentWorktree{
		RepoRoot:     repoRoot,
		WorktreePath: wtPath,
		BranchName:   branchName,
	}, nil
}

// WorktreeDiffSummary returns a compact git status/diff summary for the isolated
// worktree so the parent agent can inspect/cherry-pick/merge its changes.
func WorktreeDiffSummary(ctx context.Context, wt *SubAgentWorktree) string {
	if wt == nil || wt.WorktreePath == "" {
		return ""
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return ""
	}
	statusOut, _ := exec.CommandContext(ctx, gitBin, "-C", wt.WorktreePath, "status", "--short").Output()
	statOut, _ := exec.CommandContext(ctx, gitBin, "-C", wt.WorktreePath, "diff", "--stat", "HEAD").Output()
	statusText := strings.TrimSpace(string(statusOut))
	statText := strings.TrimSpace(string(statOut))
	if statusText == "" && statText == "" {
		return fmt.Sprintf("[worktree: %s | branch: %s | clean (no uncommitted changes)]", wt.WorktreePath, wt.BranchName)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "[worktree: %s | branch: %s]\n", wt.WorktreePath, wt.BranchName)
	if statusText != "" {
		sb.WriteString(statusText)
		sb.WriteString("\n")
	}
	if statText != "" {
		sb.WriteString(statText)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// CleanupSubAgentWorktree removes a clean worktree (never force-deleting dirty work).
func CleanupSubAgentWorktree(ctx context.Context, wt *SubAgentWorktree) error {
	if wt == nil || wt.WorktreePath == "" || wt.RepoRoot == "" {
		return nil
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return nil
	}
	cmd := exec.CommandContext(ctx, gitBin, "-C", wt.RepoRoot, "worktree", "remove", wt.WorktreePath)
	return cmd.Run()
}
