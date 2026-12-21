package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"xbot/internal/sessionaddr"
)

type fileReadStamp struct {
	modTime   time.Time
	size      int64
	sha256Hex string
	recorded  time.Time
}

const maxTrackedFileReads = 4096

var (
	fileReadMu      sync.Mutex
	fileReadTracker = make(map[string]fileReadStamp)
)

func fileReadTrackerKey(ctx *ToolContext, absPath string) string {
	scope := "default"
	if ctx != nil {
		if k := ctx.CallerSessionKey; k != "" {
			scope = k
		} else if ctx.Channel != "" && ctx.ChatID != "" {
			scope = sessionaddr.Key(ctx.Channel, ctx.ChatID)
		}
	}
	return scope + "\x00" + filepath.Clean(absPath)
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// RecordFileRead records the (mtime, size, sha256) snapshot of absPath for the
// calling session so subsequent ApplyPatch edits can detect external concurrent
// modifications (optimistic concurrency control).
func RecordFileRead(ctx *ToolContext, absPath string, data []byte) {
	if absPath == "" {
		return
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return
	}
	key := fileReadTrackerKey(ctx, absPath)
	stamp := fileReadStamp{
		modTime:   info.ModTime(),
		size:      info.Size(),
		sha256Hex: sha256HexBytes(data),
		recorded:  time.Now(),
	}
	fileReadMu.Lock()
	if len(fileReadTracker) >= maxTrackedFileReads {
		cutoff := time.Now().Add(-30 * time.Minute)
		for k, v := range fileReadTracker {
			if v.recorded.Before(cutoff) {
				delete(fileReadTracker, k)
			}
		}
		if len(fileReadTracker) >= maxTrackedFileReads {
			clear(fileReadTracker)
		}
	}
	fileReadTracker[key] = stamp
	fileReadMu.Unlock()
}

// CheckFileUnmodified verifies that if the calling session previously Read
// absPath, its contents have not been modified externally since that read.
// Returns nil if never read in this session or if content still matches.
func CheckFileUnmodified(ctx *ToolContext, absPath string) error {
	if absPath == "" {
		return nil
	}
	key := fileReadTrackerKey(ctx, absPath)
	fileReadMu.Lock()
	stamp, tracked := fileReadTracker[key]
	fileReadMu.Unlock()
	if !tracked {
		return nil
	}
	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("file %s was deleted externally since you last read it — re-check before editing", absPath)
		}
		return nil
	}
	if info.ModTime().Equal(stamp.modTime) && info.Size() == stamp.size {
		return nil
	}
	// mtime/size drifted — verify content hash to avoid false positives on touch/stat drift.
	data, err := os.ReadFile(absPath)
	if err != nil {
		return nil
	}
	if sha256HexBytes(data) == stamp.sha256Hex {
		return nil
	}
	return fmt.Errorf("file %s changed on disk since you last read it (concurrent edit by user or another sub-agent) — call Read again to inspect the latest version before applying patch", absPath)
}

// ClearFileReadStamp removes any tracked read stamp (e.g. after deletion).
func ClearFileReadStamp(ctx *ToolContext, absPath string) {
	if absPath == "" {
		return
	}
	key := fileReadTrackerKey(ctx, absPath)
	fileReadMu.Lock()
	delete(fileReadTracker, key)
	fileReadMu.Unlock()
}
