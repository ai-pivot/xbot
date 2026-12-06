package plugin

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	log "xbot/logger"
)

// ---------------------------------------------------------------------------
// Audit Logger — append-only JSONL audit trail for plugin operations
// ---------------------------------------------------------------------------

// Audit action constants.
const (
	AuditActivate   = "activate"
	AuditDeactivate = "deactivate"
	AuditInstall    = "install"
	AuditUninstall  = "uninstall"
	AuditReload     = "reload"
	AuditDisable    = "disable"
)

// AuditEntry records a single auditable plugin event.
type AuditEntry struct {
	Timestamp time.Time      `json:"timestamp"`
	PluginID  string         `json:"plugin_id"`
	Action    string         `json:"action"`
	Details   map[string]any `json:"details,omitempty"`
	Error     string         `json:"error,omitempty"`
}

// AuditLogger writes append-only JSONL audit logs with daily rotation.
// Files are named audit-YYYY-MM-DD.jsonl and stored alongside the original
// audit.jsonl path. Old files are cleaned up by pluginLogManager.
type AuditLogger struct {
	mu          sync.Mutex
	file        *os.File
	path        string        // directory containing audit log files
	rw          *rotateWriter // nil if rotateWriter creation failed, fall back to single file
	usingRotate bool
}

// NewAuditLogger creates an AuditLogger with daily-rotating files.
// Audit files are named audit-YYYY-MM-DD.jsonl in the same directory as path.
// The legacy single-file path parameter is kept for backward compat in tests.
func NewAuditLogger(path string) (*AuditLogger, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	// Try daily-rotating writer first
	rw, err := newRotateWriterWithSuffix(dir, "audit", ".jsonl")
	if err != nil {
		// Fall back to single file
		log.WithField("path", dir).Warn("Failed to create audit rotate writer, falling back to single file: ", err)
		f, ferr := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if ferr != nil {
			return nil, ferr
		}
		return &AuditLogger{file: f, path: path}, nil
	}

	return &AuditLogger{path: dir, rw: rw, usingRotate: true}, nil
}

// Log writes an audit entry. If Timestamp is zero, it is set to time.Now().
// Write errors are silently ignored — audit logging must not block the caller.
func (al *AuditLogger) Log(entry AuditEntry) {
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now()
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	data = append(data, '\n')

	al.mu.Lock()
	defer al.mu.Unlock()

	if al.usingRotate {
		if _, err := al.rw.Write(data); err != nil {
			log.WithField("plugin", entry.PluginID).WithField("error", err).Debug("Failed to write audit log")
		}
	} else if al.file != nil {
		if _, err := al.file.Write(data); err != nil {
			log.WithField("plugin", entry.PluginID).WithField("error", err).Debug("Failed to write audit log")
		}
	}
}

// Clear truncates the audit log file. Safe for concurrent use with Log.
// In rotation mode, it truncates today's file and reopens it.
// Returns an error if the file cannot be reopened after truncation.
func (al *AuditLogger) Clear() error {
	al.mu.Lock()
	defer al.mu.Unlock()

	if al.usingRotate {
		// In rotation mode, close the current file, truncate today's audit file,
		// then recreate the rotateWriter.
		_ = al.rw.Close()
		today := time.Now().Format("2006-01-02")
		todayFile := filepath.Join(al.path, fmt.Sprintf("audit-%s.jsonl", today))
		// Truncate the file if it exists
		f, err := os.OpenFile(todayFile, os.O_WRONLY|os.O_TRUNC, 0600)
		if err == nil {
			if closeErr := f.Close(); closeErr != nil {
				return fmt.Errorf("audit: close truncated file: %w", closeErr)
			}
		}
		rw, err := newRotateWriterWithSuffix(al.path, "audit", ".jsonl")
		if err != nil {
			return fmt.Errorf("audit: reopen after clear: %w", err)
		}
		al.rw = rw
		return nil
	}

	// Legacy single-file mode
	if al.file != nil {
		if closeErr := al.file.Close(); closeErr != nil {
			log.WithField("path", al.path).WithField("error", closeErr).Warn("Failed to close audit log before clear")
		}
		al.file = nil
	}
	f, err := os.OpenFile(al.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("audit: reopen after clear: %w", err)
	}
	al.file = f
	return nil
}

// Close closes the audit log file(s).
func (al *AuditLogger) Close() {
	al.mu.Lock()
	defer al.mu.Unlock()
	if al.usingRotate {
		if err := al.rw.Close(); err != nil {
			log.WithField("path", al.path).WithField("error", err).Warn("Failed to close rotating audit log")
		}
	} else if al.file != nil {
		if err := al.file.Close(); err != nil {
			log.WithField("path", al.path).WithField("error", err).Warn("Failed to close audit log")
		}
		al.file = nil
	}
}
