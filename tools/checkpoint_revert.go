package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// RevertFile restores a single file to its exact pre-turn snapshot from
// shadow.git (or deletes it if it did not exist before turnIdx). Unlike
// Rewind(), this leaves all other files and checkpoint history intact.
func (s *CheckpointStore) RevertFile(turnIdx int, filePath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	gitBin, err := s.findGitBinary()
	if err != nil {
		return fmt.Errorf("git unavailable for revert: %w", err)
	}
	if !s.shadowRepoExistsLocked() {
		return fmt.Errorf("no shadow.git checkpoint exists for this session")
	}
	turns, err := s.readTurnsLocked()
	if err != nil || len(turns) == 0 {
		return fmt.Errorf("no checkpoint turns recorded")
	}
	fromRec, ok := findTurnExact(turns, turnIdx)
	if !ok {
		return fmt.Errorf("turn %d not found in checkpoint history", turnIdx)
	}
	relPath, ok := resolveRelPathInWorkDir(fromRec.WorkDir, filePath)
	if !ok {
		return fmt.Errorf("path %q is outside workspace %q", filePath, fromRec.WorkDir)
	}

	absTarget := filepath.Join(fromRec.WorkDir, filepath.FromSlash(relPath))
	beforeBytes, catErr := s.runGitLocked(gitBin, "", "", "cat-file", "-p", fromRec.TreeSHA+":"+relPath)
	if catErr != nil {
		// File did not exist before turnIdx → revert means deleting the created file.
		if rmErr := os.Remove(absTarget); rmErr != nil && !os.IsNotExist(rmErr) {
			return fmt.Errorf("remove newly created file %s: %w", relPath, rmErr)
		}
		return nil
	}
	return atomicWriteFile(absTarget, beforeBytes, 0o644)
}

// RevertHunk surgically reverses a single unified-diff hunk in the live file
// inside workDir by replacing newLines (around 1-based newStart) back with
// oldLines. Works purely in Go without needing external patch utilities.
func RevertHunk(workDir, filePath string, newStart int, oldLines, newLines []string) error {
	relPath, ok := resolveRelPathInWorkDir(workDir, filePath)
	if !ok {
		return fmt.Errorf("path %q is outside workspace %q", filePath, workDir)
	}
	absTarget := filepath.Join(workDir, filepath.FromSlash(relPath))
	raw, err := os.ReadFile(absTarget)
	if err != nil {
		return fmt.Errorf("read %s: %w", relPath, err)
	}
	content := string(raw)
	eol := "\n"
	if strings.Contains(content, "\r\n") {
		eol = "\r\n"
	}
	hasTrailingNewline := strings.HasSuffix(content, "\n")
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	trimmed := strings.TrimSuffix(norm, "\n")
	var lines []string
	if trimmed != "" {
		lines = strings.Split(trimmed, "\n")
	}

	// Locate newLines near newStart (1-based), searching outward with ±20 line fuzz.
	var matchIdx int
	if len(newLines) == 0 {
		// Pure deletion hunk: re-insert oldLines at newStart.
		idx := newStart
		if idx < 0 {
			idx = 0
		}
		if idx > len(lines) {
			idx = len(lines)
		}
		matchIdx = idx
	} else {
		preferred := newStart - 1
		if preferred < 0 {
			preferred = 0
		}
		matchIdx = findHunkLines(lines, newLines, preferred, 25)
		if matchIdx < 0 {
			return fmt.Errorf("hunk no longer matches current file %s (file was modified after this diff)", relPath)
		}
	}

	updated := make([]string, 0, len(lines)-len(newLines)+len(oldLines))
	updated = append(updated, lines[:matchIdx]...)
	updated = append(updated, oldLines...)
	updated = append(updated, lines[matchIdx+len(newLines):]...)

	out := strings.Join(updated, eol)
	if hasTrailingNewline && len(updated) > 0 {
		out += eol
	}
	return atomicWriteFile(absTarget, []byte(out), 0o644)
}

func findHunkLines(haystack, needle []string, preferred, maxFuzz int) int {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return -1
	}
	matchesAt := func(idx int) bool {
		if idx < 0 || idx+len(needle) > len(haystack) {
			return false
		}
		for i := range needle {
			if haystack[idx+i] != needle[i] {
				return false
			}
		}
		return true
	}
	if matchesAt(preferred) {
		return preferred
	}
	for d := 1; d <= maxFuzz; d++ {
		if matchesAt(preferred - d) {
			return preferred - d
		}
		if matchesAt(preferred + d) {
			return preferred + d
		}
	}
	// Last resort: scan whole file if uniquely matched.
	found := -1
	for i := 0; i <= len(haystack)-len(needle); i++ {
		if matchesAt(i) {
			if found >= 0 {
				return -1 // ambiguous
			}
			found = i
		}
	}
	return found
}

func atomicWriteFile(absTarget string, data []byte, defaultMode os.FileMode) error {
	mode := defaultMode
	if info, err := os.Stat(absTarget); err == nil {
		mode = info.Mode().Perm()
	}
	dir := filepath.Dir(absTarget)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".xbot-revert-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("write temp: %w", err)
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("chmod temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close temp: %w", err)
	}
	if err := os.Rename(tmpName, absTarget); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename temp: %w", err)
	}
	return nil
}
