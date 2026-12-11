package tools

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	log "xbot/logger"
	"xbot/protocol"
)

// FileSnapshot records the state of a file before an agent edit.
type FileSnapshot = protocol.FileSnapshot

// RewindResult summarizes the outcome of a rewind operation.
type RewindResult = protocol.RewindResult

// CheckpointStore persists file snapshots as JSONL.
// Thread-safe: all access is protected by a mutex.
type CheckpointStore struct {
	mu          sync.Mutex
	baseDir     string // directory containing changes.jsonl
	file        *os.File
	dirty       bool
	gitLookPath func() (string, error) // optional override for tests; nil uses exec.LookPath("git")
}

// NewCheckpointStore creates a fresh checkpoint store for a new session.
// Any stale checkpoints from a previous session (e.g. after unclean shutdown)
// are truncated — each session starts with a clean slate.
// baseDir is typically ~/.xbot/checkpoints/{sessionKey}/
func NewCheckpointStore(baseDir string) (*CheckpointStore, error) {
	if err := os.MkdirAll(baseDir, 0755); err != nil {
		return nil, fmt.Errorf("checkpoint store mkdir: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(baseDir, "changes.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, fmt.Errorf("checkpoint store open: %w", err)
	}
	return &CheckpointStore{baseDir: baseDir, file: f}, nil
}

// Write appends a snapshot to the JSONL file.
func (s *CheckpointStore) Write(snap FileSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("checkpoint marshal: %w", err)
	}
	if _, err := s.file.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("checkpoint write: %w", err)
	}
	s.dirty = true
	return nil
}

// ReadAll reads all snapshots from the JSONL file.
func (s *CheckpointStore) ReadAll() ([]FileSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(filepath.Join(s.baseDir, "changes.jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("checkpoint read: %w", err)
	}
	if len(data) == 0 {
		return nil, nil
	}

	var snapshots []FileSnapshot
	for _, line := range splitJSONLLines(data) {
		if len(line) == 0 {
			continue
		}
		var snap FileSnapshot
		if err := json.Unmarshal(line, &snap); err != nil {
			log.WithError(err).Warn("checkpoint store: skipping malformed line")
			continue
		}
		snapshots = append(snapshots, snap)
	}
	return snapshots, nil
}

// Rewind restores files to their state before the given turn index.
// All file edits from turnIdx onwards are reverted.
// When git-shadow turn snapshots exist for turnIdx (or later), the entire
// workspace is restored via the isolated shadow repo; otherwise it falls back
// seamlessly to per-file snapshots in changes.jsonl.
func (s *CheckpointStore) Rewind(turnIdx int) (RewindResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if res, handled, err := s.rewindGitLocked(turnIdx); handled {
		return res, err
	}

	snapshots, err := s.readAllInternal()
	if err != nil {
		log.WithError(err).Warn("checkpoint rewind: failed to read snapshots")
		return RewindResult{Errors: []string{fmt.Sprintf("read checkpoints: %v", err)}}, nil
	}

	// Filter snapshots from the target turn onwards
	var affected []FileSnapshot
	for _, snap := range snapshots {
		if snap.TurnIdx >= turnIdx {
			affected = append(affected, snap)
		}
	}
	if len(affected) == 0 {
		log.WithField("turnIdx", turnIdx).Debug("checkpoint rewind: no snapshots found at or after turn")
		return RewindResult{}, nil
	}

	log.WithFields(log.Fields{"turnIdx": turnIdx, "snapshots": len(affected), "total": len(snapshots)}).Debug("checkpoint rewind: starting")

	// Group by file path, keep the earliest snapshot per file (pre-turn state)
	earliestPerFile := make(map[string]FileSnapshot)
	for _, snap := range affected {
		if existing, ok := earliestPerFile[snap.FilePath]; !ok || snap.TurnIdx < existing.TurnIdx {
			earliestPerFile[snap.FilePath] = snap
		}
	}

	result := RewindResult{}

	for filePath, snap := range earliestPerFile {
		if snap.Existed {
			// Restore file to pre-edit content
			content, err := base64.StdEncoding.DecodeString(snap.ContentB64)
			if err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("%s: decode error: %v", filePath, err))
				continue
			}
			if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("%s: mkdir: %v", filePath, err))
				continue
			}
			if err := os.WriteFile(filePath, content, 0644); err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("%s: write: %v", filePath, err))
				continue
			}
			result.Restored = append(result.Restored, filePath)
		} else {
			// Agent created this file — delete it
			if err := os.Remove(filePath); err != nil && !os.IsNotExist(err) {
				result.Errors = append(result.Errors, fmt.Sprintf("%s: delete: %v", filePath, err))
				continue
			}
			result.CreatedDel = append(result.CreatedDel, filePath)
		}
	}

	// After rewind, truncate the JSONL to only keep pre-turnIdx snapshots
	s.truncateToLocked(turnIdx)

	return result, nil
}

func (s *CheckpointStore) truncateToLocked(cutoff int) {
	snapshots, err := s.readAllInternal()
	if err != nil {
		log.WithError(err).Warn("checkpoint truncate: failed to read")
		return
	}

	// Close current file
	if s.file != nil {
		if err := s.file.Close(); err != nil {
			log.WithError(err).Warn("checkpoint truncate: failed to close file")
		}
		s.file = nil
	}

	// Rewrite with only pre-cutoff snapshots
	f, err := os.Create(filepath.Join(s.baseDir, "changes.jsonl"))
	if err != nil {
		log.WithError(err).Warn("checkpoint truncate: failed to recreate file")
		return
	}

	for _, snap := range snapshots {
		if snap.TurnIdx < cutoff {
			data, err := json.Marshal(snap)
			if err != nil {
				continue
			}
			if _, err := f.Write(append(data, '\n')); err != nil {
				log.WithError(err).Warn("checkpoint truncate: failed to write snapshot")
			}
		}
	}
	s.file = f
}

func (s *CheckpointStore) readAllInternal() ([]FileSnapshot, error) {
	data, err := os.ReadFile(filepath.Join(s.baseDir, "changes.jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	var snapshots []FileSnapshot
	for _, line := range splitJSONLLines(data) {
		if len(line) == 0 {
			continue
		}
		var snap FileSnapshot
		if err := json.Unmarshal(line, &snap); err != nil {
			continue
		}
		snapshots = append(snapshots, snap)
	}
	return snapshots, nil
}

// Close flushes and closes the checkpoint store.
func (s *CheckpointStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

// Cleanup removes the entire checkpoint directory.
func (s *CheckpointStore) Cleanup() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var closeErr error
	if s.file != nil {
		closeErr = s.file.Close()
		s.file = nil
	}
	if err := os.RemoveAll(s.baseDir); err != nil {
		return err
	}
	return closeErr
}

// splitJSONLLines splits byte data into JSONL lines.
func splitJSONLLines(data []byte) [][]byte {
	var lines [][]byte
	start := 0
	for i, b := range data {
		if b == '\n' {
			lines = append(lines, data[start:i])
			start = i + 1
		}
	}
	if start < len(data) {
		lines = append(lines, data[start:])
	}
	return lines
}
