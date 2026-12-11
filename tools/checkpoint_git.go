package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	log "xbot/logger"
)

const (
	gitShadowDirName          = "shadow.git"
	gitShadowIndexName        = "shadow.index"
	gitShadowTurnsFile        = "turns.jsonl"
	gitShadowTimeout          = 5 * time.Second
	gitShadowMaxFileSize      = 20 << 20  // 20 MiB
	gitShadowMaxRetainedTurns = 30        // Cap retained turn snapshots to prevent unbounded shadow.git disk bloat
	gitShadowGCInterval       = 15        // Run bounded `git gc --auto` every N captures
	turnContextMaxFileBytes   = 256 << 10 // 256 KiB cap for full-context review payloads
)

var gitShadowExcludePatterns = []string{
	".git/",
	"node_modules/",
	".venv/",
	"venv/",
	"dist/",
	"build/",
	"target/",
	"__pycache__/",
	"*.db-wal",
	"*.db-shm",
}

var gitShadowExcludedDirNames = map[string]bool{
	".git":         true,
	"node_modules": true,
	".venv":        true,
	"venv":         true,
	"dist":         true,
	"build":        true,
	"target":       true,
	"__pycache__":  true,
}

// turnSnapshot records a git-shadow workspace tree snapshot taken before a turn.
type turnSnapshot struct {
	TurnIdx   int    `json:"turn_idx"`
	TreeSHA   string `json:"tree_sha"`
	WorkDir   string `json:"work_dir"`
	Timestamp int64  `json:"timestamp"`
}

func (s *CheckpointStore) shadowGitDir() string {
	return filepath.Join(s.baseDir, gitShadowDirName)
}

func (s *CheckpointStore) shadowIndexFile() string {
	return filepath.Join(s.baseDir, gitShadowIndexName)
}

func (s *CheckpointStore) turnsFilePath() string {
	return filepath.Join(s.baseDir, gitShadowTurnsFile)
}

func (s *CheckpointStore) findGitBinary() (string, error) {
	if s.gitLookPath != nil {
		return s.gitLookPath()
	}
	return exec.LookPath("git")
}

// CaptureTurn snapshots the entire workspace at workDir into the isolated
// bare git repository at <baseDir>/shadow.git before turn turnIdx executes.
// It never touches the project's own .git directory.
// If git is unavailable or workDir does not exist, CaptureTurn silently returns
// nil so the store gracefully falls back to changes.jsonl.
func (s *CheckpointStore) CaptureTurn(turnIdx int, workDir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	gitBin, err := s.findGitBinary()
	if err != nil {
		return nil
	}
	if workDir == "" {
		return nil
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return nil
	}
	info, err := os.Stat(absWorkDir)
	if err != nil || !info.IsDir() {
		return nil
	}
	// Never snapshot the entire user home directory or filesystem root —
	// scanning ~/.cache, ~/.local, etc. times out and bloats shadow.git.
	if absWorkDir == "/" {
		return nil
	}
	if homeDir, herr := os.UserHomeDir(); herr == nil && absWorkDir == filepath.Clean(homeDir) {
		return nil
	}
	// Clean up stale shadow.index.lock left behind by a previously timed-out git command.
	lockPath := s.shadowIndexFile() + ".lock"
	if linfo, lerr := os.Stat(lockPath); lerr == nil && time.Since(linfo.ModTime()) > 30*time.Second {
		_ = os.Remove(lockPath)
	}

	if err := s.ensureShadowRepoLocked(gitBin, absWorkDir); err != nil {
		return err
	}

	treeSHA, err := s.writeWorkspaceTreeLocked(gitBin, absWorkDir)
	if err != nil {
		return err
	}

	rec := turnSnapshot{
		TurnIdx:   turnIdx,
		TreeSHA:   treeSHA,
		WorkDir:   absWorkDir,
		Timestamp: time.Now().Unix(),
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("checkpoint git marshal turn: %w", err)
	}

	f, err := os.OpenFile(s.turnsFilePath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return fmt.Errorf("checkpoint git open turns.jsonl: %w", err)
	}
	_, werr := f.Write(append(data, '\n'))
	cerr := f.Close()
	if werr != nil {
		return fmt.Errorf("checkpoint git write turns.jsonl: %w", werr)
	}
	if cerr != nil {
		return fmt.Errorf("checkpoint git close turns.jsonl: %w", cerr)
	}
	// Anti-bloat: pin retained turn trees via lightweight refs, evict turns older
	// than gitShadowMaxRetainedTurns, and periodically pack/prune unreachable objects.
	s.pruneAndCompactLocked(gitBin, turnIdx, treeSHA)
	return nil
}

// TurnDiff returns a unified git diff (--stat -p) between fromTurn and toTurn.
// When toTurn < 0, fromTurn is compared against the current workspace state.
func (s *CheckpointStore) TurnDiff(fromTurn, toTurn int) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	gitBin, err := s.findGitBinary()
	if err != nil {
		return "", fmt.Errorf("git unavailable: %w", err)
	}
	if !s.shadowRepoExistsLocked() {
		return "", fmt.Errorf("shadow checkpoint repository not initialized")
	}

	turns, err := s.readTurnsLocked()
	if err != nil {
		return "", err
	}

	fromRec, ok := findTurnExact(turns, fromTurn)
	if !ok {
		return "", fmt.Errorf("turn %d snapshot not found", fromTurn)
	}

	var toTreeSHA string
	if toTurn < 0 {
		info, serr := os.Stat(fromRec.WorkDir)
		if serr != nil || !info.IsDir() {
			return "", fmt.Errorf("workspace directory unavailable: %s", fromRec.WorkDir)
		}
		toTreeSHA, err = s.writeWorkspaceTreeLocked(gitBin, fromRec.WorkDir)
		if err != nil {
			return "", fmt.Errorf("snapshot current workspace: %w", err)
		}
	} else {
		toRec, ok := findTurnExact(turns, toTurn)
		if !ok {
			return "", fmt.Errorf("turn %d snapshot not found", toTurn)
		}
		toTreeSHA = toRec.TreeSHA
	}

	out, err := s.runGitLocked(gitBin, "", "", "diff", "--stat", "-p", fromRec.TreeSHA, toTreeSHA)
	if err != nil {
		return "", fmt.Errorf("git diff turns %d..%d: %w", fromTurn, toTurn, err)
	}
	return string(out), nil
}

// CapturedTurns returns the sorted, deduplicated list of turn indices that have
// a git-shadow workspace snapshot recorded in turns.jsonl.
func (s *CheckpointStore) CapturedTurns() []int {
	s.mu.Lock()
	defer s.mu.Unlock()

	turns, err := s.readTurnsLocked()
	if err != nil || len(turns) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(turns))
	out := make([]int, 0, len(turns))
	for _, rec := range turns {
		if _, ok := seen[rec.TurnIdx]; ok {
			continue
		}
		seen[rec.TurnIdx] = struct{}{}
		out = append(out, rec.TurnIdx)
	}
	slices.Sort(out)
	return out
}

// LatestTurnIdx returns the highest turn index captured in the git-shadow
// checkpoint store, or -1 if no turns have been captured.
func (s *CheckpointStore) LatestTurnIdx() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	turns, err := s.readTurnsLocked()
	if err != nil || len(turns) == 0 {
		return -1
	}
	latest := turns[0].TurnIdx
	for _, rec := range turns[1:] {
		if rec.TurnIdx > latest {
			latest = rec.TurnIdx
		}
	}
	return latest
}

// rewindGitLocked attempts to rewind the workspace using git-shadow snapshots.
// Returns (result, true, nil) when handled by git-shadow, or (_, false, nil)
// when no matching turn snapshot exists (caller should fall back to changes.jsonl).
func (s *CheckpointStore) rewindGitLocked(turnIdx int) (RewindResult, bool, error) {
	turns, err := s.readTurnsLocked()
	if err != nil || len(turns) == 0 {
		return RewindResult{}, false, nil
	}

	target, ok := findTurnForRewind(turns, turnIdx)
	if !ok {
		return RewindResult{}, false, nil
	}

	gitBin, err := s.findGitBinary()
	if err != nil || !s.shadowRepoExistsLocked() {
		return RewindResult{}, false, nil
	}
	info, err := os.Stat(target.WorkDir)
	if err != nil || !info.IsDir() {
		return RewindResult{}, false, nil
	}

	curTreeSHA, err := s.writeWorkspaceTreeLocked(gitBin, target.WorkDir)
	if err != nil {
		return RewindResult{Errors: []string{fmt.Sprintf("snapshot current workspace: %v", err)}}, true, nil
	}

	result := RewindResult{}
	if curTreeSHA != target.TreeSHA {
		diffOut, derr := s.runGitLocked(gitBin, "", "", "diff-tree", "-r", "--no-renames", "--name-status", "-z", target.TreeSHA, curTreeSHA)
		if derr != nil {
			return RewindResult{Errors: []string{fmt.Sprintf("git diff-tree: %v", derr)}}, true, nil
		}

		changes := parseNameStatusZ(diffOut)
		var toDelete []string
		type restoreItem struct {
			status  string
			relPath string
		}
		var toRestore []restoreItem

		for _, ch := range changes {
			switch ch.status {
			case "A":
				toDelete = append(toDelete, ch.path)
			case "M", "D", "T":
				toRestore = append(toRestore, restoreItem{status: ch.status, relPath: ch.path})
			}
		}

		// 1. Delete files added after target turn.
		for _, rel := range toDelete {
			absPath := filepath.Join(target.WorkDir, filepath.FromSlash(rel))
			if err := os.Remove(absPath); err != nil && !os.IsNotExist(err) {
				result.Errors = append(result.Errors, fmt.Sprintf("%s: delete: %v", absPath, err))
				continue
			}
			result.CreatedDel = append(result.CreatedDel, absPath)
		}

		// 2. Restore modified, deleted, or type-changed files from targetTreeSHA.
		if len(toRestore) > 0 {
			_ = os.Remove(s.shadowIndexFile())
			if _, rerr := s.runGitLocked(gitBin, "", target.WorkDir, "read-tree", target.TreeSHA); rerr != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("read-tree %s: %v", target.TreeSHA, rerr))
			} else {
				// Pre-clean type-changed entries or directories colliding with files.
				for _, item := range toRestore {
					absPath := filepath.Join(target.WorkDir, filepath.FromSlash(item.relPath))
					if item.status == "T" {
						_ = os.RemoveAll(absPath)
					} else if fi, lerr := os.Lstat(absPath); lerr == nil && fi.IsDir() {
						_ = os.RemoveAll(absPath)
					}
				}

				// Batch checkout-index via NUL-delimited stdin for speed;
				// fall back to per-file if batch fails.
				var stdinBuf bytes.Buffer
				for _, item := range toRestore {
					stdinBuf.WriteString(item.relPath)
					stdinBuf.WriteByte(0)
				}
				_, berr := s.runGitWithStdinLocked(gitBin, target.WorkDir, target.WorkDir, stdinBuf.Bytes(),
					"checkout-index", "-f", "-z", "--stdin")
				if berr == nil {
					for _, item := range toRestore {
						result.Restored = append(result.Restored, filepath.Join(target.WorkDir, filepath.FromSlash(item.relPath)))
					}
				} else {
					for _, item := range toRestore {
						absPath := filepath.Join(target.WorkDir, filepath.FromSlash(item.relPath))
						if _, cerr := s.runGitLocked(gitBin, target.WorkDir, target.WorkDir,
							"checkout-index", "-f", "--", item.relPath); cerr != nil {
							result.Errors = append(result.Errors, fmt.Sprintf("%s: restore: %v", absPath, cerr))
							continue
						}
						result.Restored = append(result.Restored, absPath)
					}
				}
			}
		}
	}

	// Truncate both turns.jsonl and changes.jsonl for turns >= turnIdx.
	s.truncateTurnsLocked(turnIdx)
	s.truncateToLocked(turnIdx)

	return result, true, nil
}

// ============================================================================
// Internal git-shadow helpers (caller must hold s.mu)
// ============================================================================

func (s *CheckpointStore) shadowRepoExistsLocked() bool {
	_, err := os.Stat(filepath.Join(s.shadowGitDir(), "HEAD"))
	return err == nil
}

func (s *CheckpointStore) ensureShadowRepoLocked(gitBin, workDir string) error {
	shadowDir := s.shadowGitDir()
	if !s.shadowRepoExistsLocked() {
		if err := os.MkdirAll(s.baseDir, 0755); err != nil {
			return fmt.Errorf("checkpoint git mkdir: %w", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), gitShadowTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, gitBin, "init", "--bare", shadowDir)
		cmd.Env = cleanGitEnv("", "", "")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("git init --bare: %w (%s)", err, strings.TrimSpace(stderr.String()))
		}
	}

	// Always ensure info/exclude has the standard exclusion patterns (plus
	// baseDir itself if baseDir happens to be inside workDir).
	infoDir := filepath.Join(shadowDir, "info")
	if err := os.MkdirAll(infoDir, 0755); err != nil {
		return fmt.Errorf("checkpoint git mkdir info: %w", err)
	}
	patterns := append([]string(nil), gitShadowExcludePatterns...)
	if absBase, err := filepath.Abs(s.baseDir); err == nil {
		if rel, rerr := filepath.Rel(workDir, absBase); rerr == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			patterns = append(patterns, filepath.ToSlash(rel)+"/")
		}
	}
	excludeContent := strings.Join(patterns, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(infoDir, "exclude"), []byte(excludeContent), 0644); err != nil {
		return fmt.Errorf("checkpoint git write exclude: %w", err)
	}
	return nil
}

func (s *CheckpointStore) writeWorkspaceTreeLocked(gitBin, workDir string) (string, error) {
	// Reset isolated index so removed files never linger across snapshots.
	_ = os.Remove(s.shadowIndexFile())

	largeFiles := findLargeWorkspaceFiles(workDir, s.baseDir, gitShadowMaxFileSize)
	addArgs := []string{"add", "-A"}
	if len(largeFiles) > 0 {
		addArgs = append(addArgs, "--", ".")
		for _, rel := range largeFiles {
			addArgs = append(addArgs, ":(literal,exclude)"+rel)
		}
	}

	if _, err := s.runGitLocked(gitBin, workDir, workDir, addArgs...); err != nil {
		return "", fmt.Errorf("git add -A: %w", err)
	}

	out, err := s.runGitLocked(gitBin, workDir, workDir, "write-tree")
	if err != nil {
		return "", fmt.Errorf("git write-tree: %w", err)
	}
	treeSHA := strings.TrimSpace(string(out))
	if treeSHA == "" {
		return "", fmt.Errorf("git write-tree returned empty SHA")
	}
	return treeSHA, nil
}

func findLargeWorkspaceFiles(workDir, baseDir string, maxBytes int64) []string {
	absBase, _ := filepath.Abs(baseDir)
	var large []string
	_ = filepath.WalkDir(workDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != workDir {
				if gitShadowExcludedDirNames[d.Name()] {
					return filepath.SkipDir
				}
				if absBase != "" && p == absBase {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		if info.Size() > maxBytes {
			if rel, rerr := filepath.Rel(workDir, p); rerr == nil {
				large = append(large, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	return large
}

func (s *CheckpointStore) runGitLocked(gitBin, cmdDir, workTree string, args ...string) ([]byte, error) {
	return s.runGitWithStdinLocked(gitBin, cmdDir, workTree, nil, args...)
}

func (s *CheckpointStore) runGitWithStdinLocked(gitBin, cmdDir, workTree string, stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitShadowTimeout)
	defer cancel()

	fullArgs := append([]string{"-c", "core.autocrlf=false", "-c", "core.quotepath=false"}, args...)
	cmd := exec.CommandContext(ctx, gitBin, fullArgs...)
	if cmdDir != "" {
		cmd.Dir = cmdDir
	}
	cmd.Env = cleanGitEnv(s.shadowGitDir(), workTree, s.shadowIndexFile())
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// cleanGitEnv returns os.Environ() with any ambient GIT_* path overrides
// stripped, and the explicit isolated shadow repo env vars injected.
func cleanGitEnv(gitDir, workTree, indexFile string) []string {
	raw := os.Environ()
	env := make([]string, 0, len(raw)+4)
	for _, kv := range raw {
		key := kv
		if idx := strings.IndexByte(kv, '='); idx >= 0 {
			key = kv[:idx]
		}
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE",
			"GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_CONFIG_PARAMETERS",
			"GIT_TERMINAL_PROMPT":
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "GIT_TERMINAL_PROMPT=0")
	if gitDir != "" {
		env = append(env, "GIT_DIR="+gitDir)
	}
	if workTree != "" {
		env = append(env, "GIT_WORK_TREE="+workTree)
	}
	if indexFile != "" {
		env = append(env, "GIT_INDEX_FILE="+indexFile)
	}
	return env
}

func (s *CheckpointStore) readTurnsLocked() ([]turnSnapshot, error) {
	data, err := os.ReadFile(s.turnsFilePath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read turns.jsonl: %w", err)
	}
	if len(data) == 0 {
		return nil, nil
	}

	var turns []turnSnapshot
	for _, line := range splitJSONLLines(data) {
		if len(line) == 0 {
			continue
		}
		var rec turnSnapshot
		if err := json.Unmarshal(line, &rec); err != nil {
			log.WithError(err).Warn("checkpoint git: skipping malformed turns.jsonl line")
			continue
		}
		turns = append(turns, rec)
	}
	return turns, nil
}

func (s *CheckpointStore) truncateTurnsLocked(cutoff int) {
	turns, err := s.readTurnsLocked()
	if err != nil {
		log.WithError(err).Warn("checkpoint git truncate: failed to read turns.jsonl")
		return
	}
	var buf bytes.Buffer
	for _, rec := range turns {
		if rec.TurnIdx < cutoff {
			data, err := json.Marshal(rec)
			if err != nil {
				continue
			}
			buf.Write(data)
			buf.WriteByte('\n')
		}
	}
	if err := os.WriteFile(s.turnsFilePath(), buf.Bytes(), 0644); err != nil {
		log.WithError(err).Warn("checkpoint git truncate: failed to rewrite turns.jsonl")
	}
}

func findTurnExact(turns []turnSnapshot, turnIdx int) (turnSnapshot, bool) {
	for _, rec := range turns {
		if rec.TurnIdx == turnIdx {
			return rec, true
		}
	}
	return turnSnapshot{}, false
}

// findTurnForRewind selects the exact turnIdx snapshot if present, otherwise
// the earliest snapshot with TurnIdx >= turnIdx (matching earliestPerFile semantics).
func findTurnForRewind(turns []turnSnapshot, turnIdx int) (turnSnapshot, bool) {
	if exact, ok := findTurnExact(turns, turnIdx); ok {
		return exact, true
	}
	var best turnSnapshot
	found := false
	for _, rec := range turns {
		if rec.TurnIdx >= turnIdx {
			if !found || rec.TurnIdx < best.TurnIdx {
				best = rec
				found = true
			}
		}
	}
	return best, found
}

type nameStatusChange struct {
	status string
	path   string
}

func parseNameStatusZ(data []byte) []nameStatusChange {
	if len(data) == 0 {
		return nil
	}
	parts := bytes.Split(data, []byte{0})
	var out []nameStatusChange
	for i := 0; i+1 < len(parts); i += 2 {
		status := string(parts[i])
		p := string(parts[i+1])
		if status == "" || p == "" {
			continue
		}
		out = append(out, nameStatusChange{status: status, path: p})
	}
	return out
}

// TurnFileContextResult holds full-file before/after text and unified diff
// for a single file modified during a turn, retrieved strictly read-only from
// shadow.git (zero new git objects written).
type TurnFileContextResult struct {
	Available bool   `json:"available"`
	Source    string `json:"source,omitempty"` // "shadow_git" or "workspace_disk"
	Path      string `json:"path,omitempty"`
	Before    string `json:"before,omitempty"`
	After     string `json:"after,omitempty"`
	Diff      string `json:"diff,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Binary    bool   `json:"binary,omitempty"`
}

func isBinaryBytes(b []byte) bool {
	check := b
	if len(check) > 8192 {
		check = check[:8192]
	}
	return bytes.IndexByte(check, 0) >= 0
}

func resolveRelPathInWorkDir(workDir, rawPath string) (string, bool) {
	cleaned := strings.TrimSpace(rawPath)
	if cleaned == "" {
		return "", false
	}
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		return "", false
	}
	var candidate string
	if filepath.IsAbs(cleaned) {
		candidate = filepath.Clean(cleaned)
	} else {
		candidate = filepath.Clean(filepath.Join(absWork, cleaned))
	}
	rel, err := filepath.Rel(absWork, candidate)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// TurnFileContext returns full before/after file content and unified diff for
// filePath during turnIdx using the shadow.git snapshot taken before turnIdx
// and either the next turn's snapshot (if one exists) or the live workspace file.
// Strictly read-only: never writes objects into shadow.git.
func (s *CheckpointStore) TurnFileContext(turnIdx int, filePath string) (TurnFileContextResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	gitBin, err := s.findGitBinary()
	if err != nil || !s.shadowRepoExistsLocked() {
		return TurnFileContextResult{Available: false}, nil
	}
	turns, err := s.readTurnsLocked()
	if err != nil || len(turns) == 0 {
		return TurnFileContextResult{Available: false}, nil
	}

	fromRec, ok := findTurnExact(turns, turnIdx)
	if !ok {
		return TurnFileContextResult{Available: false}, nil
	}
	relPath, ok := resolveRelPathInWorkDir(fromRec.WorkDir, filePath)
	if !ok {
		return TurnFileContextResult{Available: false}, nil
	}

	// Find earliest subsequent turn snapshot (exact post-state of turnIdx).
	var nextRec turnSnapshot
	hasNext := false
	for _, rec := range turns {
		if rec.TurnIdx > turnIdx && (!hasNext || rec.TurnIdx < nextRec.TurnIdx) {
			nextRec = rec
			hasNext = true
		}
	}

	beforeBytes, _ := s.runGitLocked(gitBin, "", "", "cat-file", "-p", fromRec.TreeSHA+":"+relPath)
	var afterBytes []byte
	if hasNext {
		afterBytes, _ = s.runGitLocked(gitBin, "", "", "cat-file", "-p", nextRec.TreeSHA+":"+relPath)
	} else {
		absFile := filepath.Join(fromRec.WorkDir, filepath.FromSlash(relPath))
		if data, rerr := os.ReadFile(absFile); rerr == nil {
			afterBytes = data
		}
	}

	if len(beforeBytes) == 0 && len(afterBytes) == 0 {
		return TurnFileContextResult{Available: false}, nil
	}
	if isBinaryBytes(beforeBytes) || isBinaryBytes(afterBytes) {
		return TurnFileContextResult{
			Available: true,
			Source:    "shadow_git",
			Path:      relPath,
			Binary:    true,
		}, nil
	}

	res := TurnFileContextResult{
		Available: true,
		Source:    "shadow_git",
		Path:      relPath,
	}
	if len(beforeBytes) > turnContextMaxFileBytes || len(afterBytes) > turnContextMaxFileBytes {
		res.Truncated = true
		if len(beforeBytes) > turnContextMaxFileBytes {
			beforeBytes = beforeBytes[:turnContextMaxFileBytes]
		}
		if len(afterBytes) > turnContextMaxFileBytes {
			afterBytes = afterBytes[:turnContextMaxFileBytes]
		}
	}
	res.Before = string(beforeBytes)
	res.After = string(afterBytes)

	// Compute unified diff directly from git when both trees exist (fast & exact).
	if hasNext {
		if diffOut, derr := s.runGitLocked(gitBin, "", "", "diff", "-U3", fromRec.TreeSHA, nextRec.TreeSHA, "--", relPath); derr == nil && len(diffOut) > 0 {
			res.Diff = string(diffOut)
		}
	}
	return res, nil
}

// pruneAndCompactLocked keeps shadow.git bounded to the latest
// gitShadowMaxRetainedTurns snapshots and periodically runs `git gc --auto`
// so unreachable blobs are reclaimed and retained blobs are delta-packed.
func (s *CheckpointStore) pruneAndCompactLocked(gitBin string, turnIdx int, treeSHA string) {
	// Pin this turn's tree with a lightweight ref so gc retains it.
	if commitOut, err := s.runGitLocked(gitBin, "", "", "commit-tree", treeSHA, "-m", fmt.Sprintf("turn-%d", turnIdx)); err == nil {
		commitSHA := strings.TrimSpace(string(commitOut))
		if commitSHA != "" {
			_, _ = s.runGitLocked(gitBin, "", "", "update-ref", fmt.Sprintf("refs/turns/t-%d", turnIdx), commitSHA)
		}
	}

	turns, err := s.readTurnsLocked()
	if err != nil || len(turns) == 0 {
		return
	}

	evicted := false
	if len(turns) > gitShadowMaxRetainedTurns {
		dropCount := len(turns) - gitShadowMaxRetainedTurns
		dropped := turns[:dropCount]
		kept := turns[dropCount:]
		for _, rec := range dropped {
			_, _ = s.runGitLocked(gitBin, "", "", "update-ref", "-d", fmt.Sprintf("refs/turns/t-%d", rec.TurnIdx))
		}
		var buf bytes.Buffer
		for _, rec := range kept {
			if data, merr := json.Marshal(rec); merr == nil {
				buf.Write(data)
				buf.WriteByte('\n')
			}
		}
		if werr := os.WriteFile(s.turnsFilePath(), buf.Bytes(), 0644); werr != nil {
			log.WithError(werr).Debug("checkpoint git prune: rewrite turns.jsonl failed")
		}
		evicted = true
	}

	if evicted || (len(turns)%gitShadowGCInterval == 0) {
		_, _ = s.runGitLocked(gitBin, "", "", "gc", "--auto", "--prune=now")
	}
}
