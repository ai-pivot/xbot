package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"xbot/internal/ftsutil"
	log "xbot/logger"
	"xbot/storage/common"
)

const sessionCatalogTableDDL = `
CREATE TABLE IF NOT EXISTS session_catalog (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    channel               TEXT    NOT NULL,
    chat_id               TEXT    NOT NULL,
    tenant_id             INTEGER NOT NULL DEFAULT 0,
    sender_id             TEXT    NOT NULL DEFAULT '',
    label                 TEXT    NOT NULL DEFAULT '',
    first_prompt          TEXT    NOT NULL DEFAULT '',
    last_preview          TEXT    NOT NULL DEFAULT '',
    work_dir              TEXT    NOT NULL DEFAULT '',
    model                 TEXT    NOT NULL DEFAULT '',
    pinned                INTEGER NOT NULL DEFAULT 0,
    sort_order            INTEGER NOT NULL DEFAULT 0,
    archived_at           INTEGER NOT NULL DEFAULT 0,
    message_count         INTEGER NOT NULL DEFAULT 0,
    created_at_ns         INTEGER NOT NULL DEFAULT 0,
    last_active_ns        INTEGER NOT NULL DEFAULT 0,
    search_text           TEXT    NOT NULL DEFAULT '',
    parent_tenant_id      INTEGER NOT NULL DEFAULT 0,
    parent_channel        TEXT    NOT NULL DEFAULT '',
    parent_chat_id        TEXT    NOT NULL DEFAULT '',
    fork_upto_history_id  INTEGER NOT NULL DEFAULT 0,
    fork_turn_id          INTEGER NOT NULL DEFAULT 0,
    fork_kind             TEXT    NOT NULL DEFAULT '',
    visibility            TEXT    NOT NULL DEFAULT 'normal',
    lineage_root_id       INTEGER NOT NULL DEFAULT 0,
    lineage_depth         INTEGER NOT NULL DEFAULT 0,
    UNIQUE(channel, chat_id)
);
`

const sessionCatalogIndexesDDL = `
CREATE INDEX IF NOT EXISTS idx_session_catalog_stream
    ON session_catalog(archived_at, last_active_ns DESC, chat_id DESC, channel DESC);
CREATE INDEX IF NOT EXISTS idx_session_catalog_pinned
    ON session_catalog(archived_at, pinned DESC, sort_order ASC, last_active_ns DESC, chat_id DESC);
CREATE INDEX IF NOT EXISTS idx_session_catalog_workdir
    ON session_catalog(work_dir, archived_at, last_active_ns DESC, chat_id DESC, channel DESC);
CREATE INDEX IF NOT EXISTS idx_session_catalog_channel
    ON session_catalog(channel, archived_at, last_active_ns DESC, chat_id DESC);
CREATE INDEX IF NOT EXISTS idx_session_catalog_tenant
    ON session_catalog(tenant_id);

CREATE VIRTUAL TABLE IF NOT EXISTS session_catalog_fts USING fts5(
    search_text,
    content='session_catalog',
    content_rowid='id',
    tokenize='unicode61'
);

CREATE TRIGGER IF NOT EXISTS session_catalog_ai AFTER INSERT ON session_catalog BEGIN
    INSERT INTO session_catalog_fts(rowid, search_text) VALUES (new.id, new.search_text);
END;
CREATE TRIGGER IF NOT EXISTS session_catalog_ad AFTER DELETE ON session_catalog BEGIN
    INSERT INTO session_catalog_fts(session_catalog_fts, rowid, search_text)
    VALUES ('delete', old.id, old.search_text);
END;
CREATE TRIGGER IF NOT EXISTS session_catalog_au AFTER UPDATE OF search_text ON session_catalog BEGIN
    INSERT INTO session_catalog_fts(session_catalog_fts, rowid, search_text)
    VALUES ('delete', old.id, old.search_text);
    INSERT INTO session_catalog_fts(rowid, search_text) VALUES (new.id, new.search_text);
END;
`

func ensureSessionCatalogIndexes(conn *sql.DB) error {
	if conn == nil {
		return nil
	}
	if _, err := conn.Exec(sessionCatalogIndexesDDL); err != nil {
		return fmt.Errorf("ensure session_catalog indexes/fts: %w", err)
	}
	return nil
}

// SessionCatalog maintains the lightweight cross-session catalog & FTS5 index
// in the main SQLite database (following ActivityIndex's *DB + writeMu pattern).
type SessionCatalog struct {
	sqliteDB *DB
	db       *sql.DB

	syncMu            sync.Mutex
	initialSyncDone   bool
	syncedMaxTenantID int64
	syncedMaxChatID   int64
}

// NewSessionCatalogFromDB binds to the main *DB (production path: shares writeMu
// and tracks walguard pool swaps).
func NewSessionCatalogFromDB(db *DB) *SessionCatalog {
	if db == nil {
		return nil
	}
	return &SessionCatalog{sqliteDB: db, db: db.Conn()}
}

// NewSessionCatalog binds to a raw *sql.DB (for standalone tests).
func NewSessionCatalog(db *sql.DB) *SessionCatalog {
	if db == nil {
		return nil
	}
	return &SessionCatalog{db: db}
}

func (c *SessionCatalog) conn() *sql.DB {
	if c == nil {
		return nil
	}
	if c.sqliteDB != nil {
		if cn := c.sqliteDB.Conn(); cn != nil {
			return cn
		}
	}
	return c.db
}

func (c *SessionCatalog) writeLock() func() {
	if c != nil && c.sqliteDB != nil {
		mu := c.sqliteDB.writeMutex()
		mu.Lock()
		return mu.Unlock
	}
	return func() {}
}

func buildCatalogSearchText(channel, chatID, label, firstPrompt, lastPreview, workDir string) string {
	parts := []string{label, firstPrompt, lastPreview, workDir, chatID, channel}
	return ftsutil.SpaceCJKRuns(strings.Join(parts, " "))
}

func isCatalogExcludedRow(channel, chatID string) bool {
	if channel == "" || chatID == "" || channel == "_shared" || chatID == "_shared" {
		return true
	}
	if channel == "agent" || strings.HasPrefix(chatID, "agent:") {
		return true
	}
	// Legacy polluted web subagent rows such as ("web", "web-4/court.shoufu:main")
	// carry "<parent>/<role>:<instance>" (not starting with "/") and must never
	// enter session_catalog as top-level web sessions.
	if channel == "web" && isWebSubAgentChatID(chatID) {
		return true
	}
	if isCatalogSubAgentChatID(chatID) {
		return true
	}
	prefix := channel + ":"
	return strings.HasPrefix(chatID, prefix) && strings.Contains(chatID[len(prefix):], "/")
}

func isWebSubAgentChatID(chatID string) bool {
	if strings.HasPrefix(chatID, "/") {
		return false
	}
	slash := strings.LastIndex(chatID, "/")
	if slash <= 0 || slash == len(chatID)-1 {
		return false
	}
	tail := chatID[slash+1:]
	colon := strings.Index(tail, ":")
	return colon > 0 && colon < len(tail)-1
}

func isCatalogSubAgentChatID(chatID string) bool {
	slash := strings.LastIndex(chatID, "/")
	if slash <= 0 || slash == len(chatID)-1 {
		return false
	}
	parent := chatID[:slash]
	channelSep := strings.Index(parent, ":")
	// Exclude single-letter Windows drive prefixes like "C:/Users/..."
	if channelSep <= 1 || channelSep == len(parent)-1 {
		return false
	}
	ch := parent[:channelSep]
	for _, r := range ch {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func defaultCatalogLabel(channel, chatID, label string) string {
	if label != "" {
		return label
	}
	if channel != "cli" {
		return chatID
	}
	workDir, name := parseCatalogCLIChatID(chatID)
	if name == "" || name == "default" {
		if base := filepath.Base(strings.TrimRight(workDir, string(filepath.Separator))); base != "" && base != "." {
			return base
		}
		return workDir
	}
	return name
}

func parseCatalogCLIChatID(chatID string) (workDir, name string) {
	idx := strings.LastIndex(chatID, ":")
	if idx <= 0 || idx == len(chatID)-1 {
		return chatID, "default"
	}
	prefix := chatID[:idx]
	if strings.HasPrefix(prefix, "/") || strings.HasPrefix(prefix, ".") || strings.HasPrefix(prefix, "~") ||
		(len(prefix) >= 3 && prefix[1] == ':' && (prefix[2] == '\\' || prefix[2] == '/')) {
		return prefix, chatID[idx+1:]
	}
	return chatID, "default"
}

func parseAnyTimeNs(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	if idx := strings.Index(raw, " m="); idx > 0 {
		raw = raw[:idx]
	}
	for _, layout := range layouts {
		if layout == "2006-01-02 15:04:05" || layout == "2006-01-02 15:04:05.999999999" {
			if t, err := time.ParseInLocation(layout, raw, time.UTC); err == nil {
				return t.UnixNano()
			}
			continue
		}
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UnixNano()
		}
	}
	return 0
}

// Sync performs an O(1) watermark check against tenants and user_chats and
// backfills any rows created before v82 (or inserted via raw SQL in tests).
func (c *SessionCatalog) Sync(ctx context.Context) error {
	conn := c.conn()
	if c == nil || conn == nil {
		return nil
	}

	var maxTenantID, maxChatID int64
	_ = conn.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM tenants").Scan(&maxTenantID)
	_ = conn.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM user_chats").Scan(&maxChatID)

	c.syncMu.Lock()
	needSync := !c.initialSyncDone || maxTenantID > c.syncedMaxTenantID || maxChatID > c.syncedMaxChatID
	fromTenantID := c.syncedMaxTenantID
	fromChatID := c.syncedMaxChatID
	fullSync := !c.initialSyncDone
	c.syncMu.Unlock()

	if !needSync {
		return nil
	}

	if err := c.backfillMissing(ctx, conn, fullSync, fromTenantID, fromChatID); err != nil {
		return err
	}
	if fullSync {
		defer c.writeLock()()
		_, _ = conn.ExecContext(ctx, `UPDATE session_catalog SET parent_channel = '', parent_chat_id = '' WHERE parent_tenant_id = 0 AND (parent_channel = '_shared' OR parent_chat_id = '_shared')`)
		// Self-heal legacy polluted web subagent rows (e.g. ("web", "web-4/court.shoufu:main"))
		// that previously escaped isCatalogExcludedRow and appeared as bogus top-level web sessions.
		_, _ = conn.ExecContext(ctx, `DELETE FROM session_catalog WHERE channel = 'web' AND chat_id NOT LIKE '/%' AND instr(chat_id, '/') > 1 AND instr(substr(chat_id, instr(chat_id, '/') + 1), ':') > 1`)
	}

	c.syncMu.Lock()
	c.initialSyncDone = true
	if maxTenantID > c.syncedMaxTenantID {
		c.syncedMaxTenantID = maxTenantID
	}
	if maxChatID > c.syncedMaxChatID {
		c.syncedMaxChatID = maxChatID
	}
	c.syncMu.Unlock()
	return nil
}

type backfillSeed struct {
	tenantID          int64
	channel           string
	chatID            string
	senderID          string
	label             string
	preview           string
	workDir           string
	model             string
	sortOrder         int
	createdAtNs       int64
	lastActiveNs      int64
	parentTenantID    int64
	parentChannel     string
	parentChatID      string
	forkUpToHistoryID int64
	forkTurnID        int64
	forkKind          string
	visibility        string
	lineageRootID     int64
	lineageDepth      int
}

func (c *SessionCatalog) backfillMissing(ctx context.Context, conn *sql.DB, fullSync bool, fromTenantID, fromChatID int64) error {
	var seeds []backfillSeed

	// 1. Missing or newly inserted tenants rows
	tenantSQL := `
		SELECT t.id, t.channel, t.chat_id,
		       COALESCE((SELECT uc.sender_id FROM user_chats uc WHERE uc.channel = t.channel AND uc.chat_id = t.chat_id ORDER BY uc.id DESC LIMIT 1), ''),
		       COALESCE(
		           (SELECT uc.label FROM user_chats uc WHERE uc.channel = t.channel AND uc.chat_id = t.chat_id AND uc.label != '' ORDER BY uc.id DESC LIMIT 1),
		           (SELECT uc2.label FROM user_chats uc2 WHERE uc2.chat_id = t.chat_id AND uc2.label != '' ORDER BY uc2.id DESC LIMIT 1),
		           ''
		       ),
		       COALESCE(t.preview, ''),
		       COALESCE(t.cwd, ''),
		       COALESCE(t.model, ''),
		       COALESCE((SELECT uc.sort_order FROM user_chats uc WHERE uc.channel = t.channel AND uc.chat_id = t.chat_id ORDER BY uc.id DESC LIMIT 1), 0),
		       COALESCE(CAST(t.created_at AS TEXT), ''),
		       COALESCE(CAST(t.last_active_at AS TEXT), ''),
		       COALESCE(t.parent_tenant_id, 0),
		       COALESCE(p.channel, ''),
		       COALESCE(p.chat_id, ''),
		       COALESCE(t.fork_upto_history_id, 0),
		       COALESCE(t.fork_turn_id, 0),
		       COALESCE(t.fork_kind, ''),
		       COALESCE(t.visibility, 'normal'),
		       COALESCE(t.lineage_root_id, 0),
		       COALESCE(t.lineage_depth, 0)
		  FROM tenants t
		  LEFT JOIN tenants p ON t.parent_tenant_id > 0 AND p.id = t.parent_tenant_id AND p.channel != '_shared' AND p.chat_id != '_shared'
		 WHERE t.channel != '_shared' AND t.chat_id != '_shared' AND t.channel != 'agent'
		   AND COALESCE(t.visibility, 'normal') = 'normal'`
	var tenantArgs []any
	if fullSync {
		tenantSQL += ` AND NOT EXISTS (SELECT 1 FROM session_catalog sc WHERE sc.channel = t.channel AND sc.chat_id = t.chat_id)`
	} else {
		tenantSQL += ` AND t.id > ?`
		tenantArgs = append(tenantArgs, fromTenantID)
	}

	tRows, err := conn.QueryContext(ctx, tenantSQL, tenantArgs...)
	if err != nil {
		return fmt.Errorf("backfill query tenants: %w", err)
	}
	for tRows.Next() {
		var s backfillSeed
		var createdStr, activeStr string
		if scanErr := tRows.Scan(
			&s.tenantID, &s.channel, &s.chatID, &s.senderID, &s.label,
			&s.preview, &s.workDir, &s.model, &s.sortOrder, &createdStr, &activeStr,
			&s.parentTenantID, &s.parentChannel, &s.parentChatID,
			&s.forkUpToHistoryID, &s.forkTurnID, &s.forkKind, &s.visibility,
			&s.lineageRootID, &s.lineageDepth,
		); scanErr != nil {
			continue
		}
		if isCatalogExcludedRow(s.channel, s.chatID) {
			continue
		}
		s.createdAtNs = parseAnyTimeNs(createdStr)
		s.lastActiveNs = parseAnyTimeNs(activeStr)
		if s.lastActiveNs == 0 {
			s.lastActiveNs = s.createdAtNs
		}
		if s.createdAtNs == 0 {
			s.createdAtNs = s.lastActiveNs
		}
		if s.parentChannel == "_shared" || s.parentChatID == "_shared" {
			s.parentChannel = ""
			s.parentChatID = ""
		}
		if s.lastActiveNs == 0 {
			now := time.Now().UnixNano()
			s.createdAtNs = now
			s.lastActiveNs = now
		}
		if s.workDir == "" && s.channel == "cli" {
			if dir, _ := parseCatalogCLIChatID(s.chatID); strings.HasPrefix(dir, "/") || strings.HasPrefix(dir, "~") {
				s.workDir = dir
			}
		}
		seeds = append(seeds, s)
	}
	_ = tRows.Close()

	// Exclude user_chats rows whose tenant visibility is not 'normal' (e.g. side/rewind_archived/tombstone)
	chatSQL := `
		SELECT uc.channel, uc.chat_id, uc.sender_id, COALESCE(uc.label, ''), COALESCE(uc.sort_order, 0),
		       COALESCE(CAST(uc.created_at AS TEXT), '')
		  FROM user_chats uc
		  LEFT JOIN tenants t ON t.channel = uc.channel AND t.chat_id = uc.chat_id
		 WHERE uc.channel != '_shared' AND uc.chat_id != '_shared' AND uc.channel != 'agent'
		   AND COALESCE(t.visibility, 'normal') = 'normal'
		   AND NOT EXISTS (SELECT 1 FROM session_catalog sc WHERE sc.channel = uc.channel AND sc.chat_id = uc.chat_id)`
	var chatArgs []any
	if !fullSync {
		chatSQL += ` AND uc.id > ?`
		chatArgs = append(chatArgs, fromChatID)
	}
	cRows, err := conn.QueryContext(ctx, chatSQL, chatArgs...)
	if err == nil {
		for cRows.Next() {
			var s backfillSeed
			var createdStr string
			if scanErr := cRows.Scan(&s.channel, &s.chatID, &s.senderID, &s.label, &s.sortOrder, &createdStr); scanErr != nil {
				continue
			}
			if isCatalogExcludedRow(s.channel, s.chatID) {
				continue
			}
			ts := parseAnyTimeNs(createdStr)
			if ts == 0 {
				ts = time.Now().UnixNano()
			}
			s.createdAtNs = ts
			s.lastActiveNs = ts
			seeds = append(seeds, s)
		}
		_ = cRows.Close()
	}

	if len(seeds) == 0 {
		return nil
	}

	defer c.writeLock()()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin session_catalog backfill: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO session_catalog (
			channel, chat_id, tenant_id, sender_id, label, first_prompt, last_preview,
			work_dir, model, pinned, sort_order, archived_at, message_count,
			created_at_ns, last_active_ns, search_text,
			parent_tenant_id, parent_channel, parent_chat_id,
			fork_upto_history_id, fork_turn_id, fork_kind, visibility,
			lineage_root_id, lineage_depth
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(channel, chat_id) DO UPDATE SET
			tenant_id             = CASE WHEN excluded.tenant_id > 0 THEN excluded.tenant_id ELSE session_catalog.tenant_id END,
			sender_id             = CASE WHEN excluded.sender_id != '' THEN excluded.sender_id ELSE session_catalog.sender_id END,
			label                 = CASE WHEN excluded.label != '' THEN excluded.label ELSE session_catalog.label END,
			last_preview          = CASE WHEN excluded.last_preview != '' THEN excluded.last_preview ELSE session_catalog.last_preview END,
			work_dir              = CASE WHEN excluded.work_dir != '' THEN excluded.work_dir ELSE session_catalog.work_dir END,
			model                 = CASE WHEN excluded.model != '' THEN excluded.model ELSE session_catalog.model END,
			sort_order            = CASE WHEN excluded.sort_order != 0 THEN excluded.sort_order ELSE session_catalog.sort_order END,
			pinned                = CASE WHEN excluded.pinned != 0 THEN 1 ELSE session_catalog.pinned END,
			last_active_ns        = CASE WHEN excluded.last_active_ns > session_catalog.last_active_ns THEN excluded.last_active_ns ELSE session_catalog.last_active_ns END,
			search_text           = excluded.search_text,
			parent_tenant_id      = CASE WHEN excluded.parent_tenant_id > 0 THEN excluded.parent_tenant_id ELSE session_catalog.parent_tenant_id END,
			parent_channel        = CASE WHEN excluded.parent_channel != '' THEN excluded.parent_channel ELSE session_catalog.parent_channel END,
			parent_chat_id        = CASE WHEN excluded.parent_chat_id != '' THEN excluded.parent_chat_id ELSE session_catalog.parent_chat_id END,
			fork_upto_history_id  = CASE WHEN excluded.fork_upto_history_id > 0 THEN excluded.fork_upto_history_id ELSE session_catalog.fork_upto_history_id END,
			fork_turn_id          = CASE WHEN excluded.fork_turn_id > 0 THEN excluded.fork_turn_id ELSE session_catalog.fork_turn_id END,
			fork_kind             = CASE WHEN excluded.fork_kind != '' THEN excluded.fork_kind ELSE session_catalog.fork_kind END,
			visibility            = COALESCE(NULLIF(excluded.visibility, ''), session_catalog.visibility, 'normal'),
			lineage_root_id       = CASE WHEN excluded.lineage_root_id > 0 THEN excluded.lineage_root_id ELSE session_catalog.lineage_root_id END,
			lineage_depth         = CASE WHEN excluded.lineage_depth > 0 THEN excluded.lineage_depth ELSE session_catalog.lineage_depth END
	`)
	if err != nil {
		return fmt.Errorf("prepare session_catalog backfill: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	for _, s := range seeds {
		label := defaultCatalogLabel(s.channel, s.chatID, s.label)
		preview := common.NormalizeCatalogText(s.preview, common.SessionCatalogPreviewMaxRunes)
		pinned := 0
		if s.sortOrder > 0 {
			pinned = 1
		}
		msgCount := 0
		if preview != "" {
			msgCount = 1
		}
		vis := s.visibility
		if vis == "" {
			vis = common.VisibilityNormal
		}
		searchText := buildCatalogSearchText(s.channel, s.chatID, label, "", preview, s.workDir)
		if _, execErr := stmt.ExecContext(ctx,
			s.channel, s.chatID, s.tenantID, s.senderID, label, "", preview,
			s.workDir, s.model, pinned, s.sortOrder, msgCount,
			s.createdAtNs, s.lastActiveNs, searchText,
			s.parentTenantID, s.parentChannel, s.parentChatID,
			s.forkUpToHistoryID, s.forkTurnID, s.forkKind, vis,
			s.lineageRootID, s.lineageDepth,
		); execErr != nil {
			log.WithError(execErr).WithFields(log.Fields{"channel": s.channel, "chat_id": s.chatID}).
				Warn("session_catalog backfill row skipped")
		}
	}

	return tx.Commit()
}

// Upsert inserts or merges a catalog entry (live write hook for CreateChat / CLI local sync).
func (c *SessionCatalog) Upsert(entry SessionCatalogEntry) error {
	conn := c.conn()
	if c == nil || conn == nil || isCatalogExcludedRow(entry.Channel, entry.ChatID) {
		return nil
	}
	if entry.ParentChannel == "_shared" || entry.ParentChatID == "_shared" {
		entry.ParentChannel = ""
		entry.ParentChatID = ""
	}
	now := time.Now().UnixNano()
	if entry.CreatedAtNs <= 0 {
		entry.CreatedAtNs = now
	}
	if entry.LastActiveNs <= 0 {
		entry.LastActiveNs = entry.CreatedAtNs
	}
	label := defaultCatalogLabel(entry.Channel, entry.ChatID, entry.Label)
	firstPrompt := common.NormalizeCatalogText(entry.FirstPrompt, common.SessionCatalogPromptMaxRunes)
	lastPreview := common.NormalizeCatalogText(entry.LastPreview, common.SessionCatalogPreviewMaxRunes)
	if entry.WorkDir == "" && entry.Channel == "cli" {
		if dir, _ := parseCatalogCLIChatID(entry.ChatID); strings.HasPrefix(dir, "/") || strings.HasPrefix(dir, "~") {
			entry.WorkDir = dir
		}
	}
	pinned := 0
	if entry.Pinned || entry.SortOrder > 0 {
		pinned = 1
	}
	searchText := buildCatalogSearchText(entry.Channel, entry.ChatID, label, firstPrompt, lastPreview, entry.WorkDir)

	vis := strings.TrimSpace(entry.Visibility)
	if vis == "" {
		vis = common.VisibilityNormal
	}

	defer c.writeLock()()
	_, err := conn.Exec(`
		INSERT INTO session_catalog (
			channel, chat_id, tenant_id, sender_id, label, first_prompt, last_preview,
			work_dir, model, pinned, sort_order, archived_at, message_count,
			created_at_ns, last_active_ns, search_text,
			parent_tenant_id, parent_channel, parent_chat_id,
			fork_upto_history_id, fork_turn_id, fork_kind, visibility,
			lineage_root_id, lineage_depth
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(channel, chat_id) DO UPDATE SET
			tenant_id             = CASE WHEN excluded.tenant_id > 0 THEN excluded.tenant_id ELSE session_catalog.tenant_id END,
			sender_id             = CASE WHEN excluded.sender_id != '' THEN excluded.sender_id ELSE session_catalog.sender_id END,
			label                 = CASE WHEN excluded.label != '' AND excluded.label != excluded.chat_id THEN excluded.label ELSE session_catalog.label END,
			first_prompt          = CASE WHEN session_catalog.first_prompt = '' AND excluded.first_prompt != '' THEN excluded.first_prompt ELSE session_catalog.first_prompt END,
			last_preview          = CASE WHEN excluded.last_preview != '' THEN excluded.last_preview ELSE session_catalog.last_preview END,
			work_dir              = CASE WHEN excluded.work_dir != '' THEN excluded.work_dir ELSE session_catalog.work_dir END,
			model                 = CASE WHEN excluded.model != '' THEN excluded.model ELSE session_catalog.model END,
			last_active_ns        = CASE WHEN excluded.last_active_ns > session_catalog.last_active_ns THEN excluded.last_active_ns ELSE session_catalog.last_active_ns END,
			search_text           = excluded.search_text,
			parent_tenant_id      = CASE WHEN excluded.parent_tenant_id > 0 THEN excluded.parent_tenant_id ELSE session_catalog.parent_tenant_id END,
			parent_channel        = CASE WHEN excluded.parent_channel != '' THEN excluded.parent_channel ELSE session_catalog.parent_channel END,
			parent_chat_id        = CASE WHEN excluded.parent_chat_id != '' THEN excluded.parent_chat_id ELSE session_catalog.parent_chat_id END,
			fork_upto_history_id  = CASE WHEN excluded.fork_upto_history_id > 0 THEN excluded.fork_upto_history_id ELSE session_catalog.fork_upto_history_id END,
			fork_turn_id          = CASE WHEN excluded.fork_turn_id > 0 THEN excluded.fork_turn_id ELSE session_catalog.fork_turn_id END,
			fork_kind             = CASE WHEN excluded.fork_kind != '' THEN excluded.fork_kind ELSE session_catalog.fork_kind END,
			visibility            = COALESCE(NULLIF(?, ''), NULLIF(session_catalog.visibility, ''), 'normal'),
			lineage_root_id       = CASE WHEN excluded.lineage_root_id > 0 THEN excluded.lineage_root_id ELSE session_catalog.lineage_root_id END,
			lineage_depth         = CASE WHEN excluded.lineage_depth > 0 THEN excluded.lineage_depth ELSE session_catalog.lineage_depth END
	`, entry.Channel, entry.ChatID, entry.TenantID, entry.SenderID, label, firstPrompt, lastPreview,
		entry.WorkDir, entry.Model, pinned, entry.SortOrder, entry.ArchivedAt, entry.MessageCount,
		entry.CreatedAtNs, entry.LastActiveNs, searchText,
		entry.ParentTenantID, entry.ParentChannel, entry.ParentChatID,
		entry.ForkUpToHistoryID, entry.ForkTurnID, entry.ForkKind, vis,
		entry.LineageRootID, entry.LineageDepth, strings.TrimSpace(entry.Visibility))
	if err != nil {
		return fmt.Errorf("upsert session_catalog %s/%s: %w", entry.Channel, entry.ChatID, err)
	}
	return nil
}

// RecordMessage updates first_prompt (if first user message), last_preview,
// message_count, last_active_ns, and unarchives on genuine new user input.
func (c *SessionCatalog) RecordMessage(tenantID int64, role, content string, at time.Time) error {
	conn := c.conn()
	if c == nil || conn == nil || tenantID <= 0 {
		return nil
	}
	if at.IsZero() {
		at = time.Now()
	}
	atNs := at.UnixNano()
	preview := common.NormalizeCatalogText(content, common.SessionCatalogPreviewMaxRunes)
	prompt := ""
	if role == "user" {
		prompt = common.NormalizeCatalogText(content, common.SessionCatalogPromptMaxRunes)
	}

	var channel, chatID, label, firstPrompt, workDir string
	err := conn.QueryRow(`
		SELECT channel, chat_id, label, first_prompt, work_dir
		  FROM session_catalog WHERE tenant_id = ? LIMIT 1
	`, tenantID).Scan(&channel, &chatID, &label, &firstPrompt, &workDir)
	if errors.Is(err, sql.ErrNoRows) {
		var vis string
		if tErr := conn.QueryRow(`SELECT channel, chat_id, COALESCE(cwd, ''), COALESCE(visibility, 'normal') FROM tenants WHERE id = ?`, tenantID).
			Scan(&channel, &chatID, &workDir, &vis); tErr != nil || isCatalogExcludedRow(channel, chatID) || vis != common.VisibilityNormal {
			return nil
		}
		_ = conn.QueryRow(`SELECT COALESCE(label, '') FROM user_chats WHERE channel = ? AND chat_id = ? AND label != '' ORDER BY id DESC LIMIT 1`, channel, chatID).Scan(&label)
		label = defaultCatalogLabel(channel, chatID, label)
		firstPrompt = prompt
		searchText := buildCatalogSearchText(channel, chatID, label, firstPrompt, preview, workDir)
		defer c.writeLock()()
		_, uErr := conn.Exec(`
			INSERT INTO session_catalog (
				channel, chat_id, tenant_id, label, first_prompt, last_preview, work_dir,
				message_count, created_at_ns, last_active_ns, search_text
			) VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)
			ON CONFLICT(channel, chat_id) DO UPDATE SET
				tenant_id      = excluded.tenant_id,
				first_prompt   = CASE WHEN session_catalog.first_prompt = '' AND excluded.first_prompt != '' THEN excluded.first_prompt ELSE session_catalog.first_prompt END,
				last_preview   = excluded.last_preview,
				work_dir       = CASE WHEN excluded.work_dir != '' THEN excluded.work_dir ELSE session_catalog.work_dir END,
				archived_at    = CASE WHEN ? = 'user' THEN 0 ELSE session_catalog.archived_at END,
				message_count  = session_catalog.message_count + 1,
				last_active_ns = CASE WHEN excluded.last_active_ns > session_catalog.last_active_ns THEN excluded.last_active_ns ELSE session_catalog.last_active_ns END,
				search_text    = excluded.search_text
		`, channel, chatID, tenantID, label, firstPrompt, preview, workDir, atNs, atNs, searchText, role)
		return uErr
	}
	if err != nil {
		return err
	}

	if firstPrompt == "" && prompt != "" {
		firstPrompt = prompt
	}
	searchText := buildCatalogSearchText(channel, chatID, label, firstPrompt, preview, workDir)
	defer c.writeLock()()
	_, err = conn.Exec(`
		UPDATE session_catalog
		   SET first_prompt   = ?,
		       last_preview   = ?,
		       archived_at    = CASE WHEN ? = 'user' THEN 0 ELSE archived_at END,
		       message_count  = message_count + 1,
		       last_active_ns = CASE WHEN ? > last_active_ns THEN ? ELSE last_active_ns END,
		       search_text    = ?
		 WHERE channel = ? AND chat_id = ?
	`, firstPrompt, preview, role, atNs, atNs, searchText, channel, chatID)
	return err
}

// RecomputePreview refreshes last_preview after rewind/clear without bumping last_active_ns.
func (c *SessionCatalog) RecomputePreview(tenantID int64, preview string) error {
	conn := c.conn()
	if c == nil || conn == nil || tenantID <= 0 {
		return nil
	}
	norm := common.NormalizeCatalogText(preview, common.SessionCatalogPreviewMaxRunes)
	var channel, chatID, label, firstPrompt, workDir string
	err := conn.QueryRow(`
		SELECT channel, chat_id, label, first_prompt, work_dir
		  FROM session_catalog WHERE tenant_id = ? LIMIT 1
	`, tenantID).Scan(&channel, &chatID, &label, &firstPrompt, &workDir)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if norm == "" {
		firstPrompt = ""
	}
	searchText := buildCatalogSearchText(channel, chatID, label, firstPrompt, norm, workDir)
	defer c.writeLock()()
	_, err = conn.Exec(`
		UPDATE session_catalog
		   SET first_prompt = ?, last_preview = ?, search_text = ?
		 WHERE channel = ? AND chat_id = ?
	`, firstPrompt, norm, searchText, channel, chatID)
	return err
}

// SetLabel updates a session's display label and refreshes its FTS search_text.
func (c *SessionCatalog) SetLabel(channel, chatID, senderID, label string) error {
	conn := c.conn()
	if c == nil || conn == nil || chatID == "" {
		return nil
	}
	if channel == "" {
		channel = "web"
	}
	var resolvedChannel, firstPrompt, lastPreview, workDir string
	err := conn.QueryRow(`
		SELECT channel, first_prompt, last_preview, work_dir
		  FROM session_catalog WHERE channel = ? AND chat_id = ?
	`, channel, chatID).Scan(&resolvedChannel, &firstPrompt, &lastPreview, &workDir)
	if errors.Is(err, sql.ErrNoRows) {
		// Renaming a non-web session from the web channel passes channel="web" in legacy callers.
		err = conn.QueryRow(`
			SELECT channel, first_prompt, last_preview, work_dir
			  FROM session_catalog WHERE chat_id = ? LIMIT 1
		`, chatID).Scan(&resolvedChannel, &firstPrompt, &lastPreview, &workDir)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return c.Upsert(SessionCatalogEntry{
			Channel:  channel,
			ChatID:   chatID,
			SenderID: senderID,
			Label:    label,
		})
	}
	if err != nil {
		return err
	}
	finalLabel := defaultCatalogLabel(resolvedChannel, chatID, label)
	searchText := buildCatalogSearchText(resolvedChannel, chatID, finalLabel, firstPrompt, lastPreview, workDir)
	defer c.writeLock()()
	_, err = conn.Exec(`
		UPDATE session_catalog SET label = ?, search_text = ?
		 WHERE channel = ? AND chat_id = ?
	`, finalLabel, searchText, resolvedChannel, chatID)
	return err
}

// SetWorkDir updates work_dir and FTS search_text for a tenant.
func (c *SessionCatalog) SetWorkDir(tenantID int64, cwd string) error {
	conn := c.conn()
	if c == nil || conn == nil || tenantID <= 0 {
		return nil
	}
	var channel, chatID, label, firstPrompt, lastPreview string
	err := conn.QueryRow(`
		SELECT channel, chat_id, label, first_prompt, last_preview
		  FROM session_catalog WHERE tenant_id = ? LIMIT 1
	`, tenantID).Scan(&channel, &chatID, &label, &firstPrompt, &lastPreview)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	searchText := buildCatalogSearchText(channel, chatID, label, firstPrompt, lastPreview, cwd)
	defer c.writeLock()()
	_, err = conn.Exec(`
		UPDATE session_catalog SET work_dir = ?, search_text = ?
		 WHERE channel = ? AND chat_id = ?
	`, cwd, searchText, channel, chatID)
	return err
}

// SetModel updates the bound model identifier on the catalog row.
func (c *SessionCatalog) SetModel(channel, chatID, model string) error {
	conn := c.conn()
	if c == nil || conn == nil || isCatalogExcludedRow(channel, chatID) {
		return nil
	}
	defer c.writeLock()()
	_, err := conn.Exec(`
		UPDATE session_catalog SET model = ? WHERE channel = ? AND chat_id = ?
	`, model, channel, chatID)
	return err
}

// Touch updates last_active_ns for genuine user activity (never called on read paths).
func (c *SessionCatalog) Touch(channel, chatID string, at time.Time) error {
	conn := c.conn()
	if c == nil || conn == nil || isCatalogExcludedRow(channel, chatID) {
		return nil
	}
	if at.IsZero() {
		at = time.Now()
	}
	atNs := at.UnixNano()
	unlock := c.writeLock()
	res, err := conn.Exec(`
		UPDATE session_catalog
		   SET last_active_ns = CASE WHEN ? > last_active_ns THEN ? ELSE last_active_ns END
		 WHERE channel = ? AND chat_id = ?
	`, atNs, atNs, channel, chatID)
	unlock()
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var tenantID int64
		var cwd, preview string
		_ = conn.QueryRow(`SELECT id, COALESCE(cwd, ''), COALESCE(preview, '') FROM tenants WHERE channel = ? AND chat_id = ?`, channel, chatID).
			Scan(&tenantID, &cwd, &preview)
		return c.Upsert(SessionCatalogEntry{
			TenantID:     tenantID,
			Channel:      channel,
			ChatID:       chatID,
			LastPreview:  preview,
			WorkDir:      cwd,
			CreatedAtNs:  atNs,
			LastActiveNs: atNs,
		})
	}
	return nil
}

// SetSortOrders updates sort_order (and syncs pinned when sort_order > 0).
func (c *SessionCatalog) SetSortOrders(channel, _ string, orders map[string]int) error {
	conn := c.conn()
	if c == nil || conn == nil || len(orders) == 0 {
		return nil
	}
	if channel == "" {
		channel = "web"
	}
	defer c.writeLock()()
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for chatID, order := range orders {
		pinned := 0
		if order > 0 {
			pinned = 1
		}
		if _, execErr := tx.Exec(`
			UPDATE session_catalog SET sort_order = ?, pinned = ?
			 WHERE channel = ? AND chat_id = ?
		`, order, pinned, channel, chatID); execErr != nil {
			return execErr
		}
	}
	return tx.Commit()
}

// SetPinned toggles pinned status on a session.
func (c *SessionCatalog) SetPinned(channel, chatID string, pinned bool) error {
	conn := c.conn()
	if c == nil || conn == nil {
		return nil
	}
	_ = c.Sync(context.Background())
	if channel == "" {
		channel = "web"
	}
	pinVal := 0
	if pinned {
		pinVal = 1
	}
	unlock := c.writeLock()
	res, err := conn.Exec(`
		UPDATE session_catalog
		   SET pinned = ?,
		       sort_order = CASE WHEN ? = 1 AND sort_order <= 0 THEN 1 WHEN ? = 0 THEN 0 ELSE sort_order END
		 WHERE channel = ? AND chat_id = ?
	`, pinVal, pinVal, pinVal, channel, chatID)
	unlock()
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return c.Upsert(SessionCatalogEntry{
			Channel: channel,
			ChatID:  chatID,
			Pinned:  pinned,
		})
	}
	return nil
}

// SetArchived archives or unarchives a single session.
func (c *SessionCatalog) SetArchived(channel, chatID string, archived bool, at time.Time) error {
	conn := c.conn()
	if c == nil || conn == nil {
		return nil
	}
	_ = c.Sync(context.Background())
	if channel == "" {
		channel = "web"
	}
	archivedNs := int64(0)
	if archived {
		if at.IsZero() {
			at = time.Now()
		}
		archivedNs = at.UnixNano()
	}
	unlock := c.writeLock()
	res, err := conn.Exec(`
		UPDATE session_catalog SET archived_at = ?
		 WHERE channel = ? AND chat_id = ?
	`, archivedNs, channel, chatID)
	unlock()
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 && archived {
		return c.Upsert(SessionCatalogEntry{
			Channel:    channel,
			ChatID:     chatID,
			ArchivedAt: archivedNs,
		})
	}
	return nil
}

// ArchiveBatch archives/unarchives an explicit list of keys OR all non-pinned
// sessions idle since before idleBeforeNs. Returns number of rows changed.
func (c *SessionCatalog) ArchiveBatch(keys []SessionCatalogKey, idleBeforeNs int64, archived bool, at time.Time) (int64, error) {
	conn := c.conn()
	if c == nil || conn == nil {
		return 0, nil
	}
	_ = c.Sync(context.Background())
	archivedNs := int64(0)
	if archived {
		if at.IsZero() {
			at = time.Now()
		}
		archivedNs = at.UnixNano()
	}

	defer c.writeLock()()
	if len(keys) > 0 {
		tx, err := conn.Begin()
		if err != nil {
			return 0, err
		}
		defer func() { _ = tx.Rollback() }()
		var changed int64
		for _, k := range keys {
			ch := k.Channel
			if ch == "" {
				ch = "web"
			}
			res, execErr := tx.Exec(`
				UPDATE session_catalog SET archived_at = ?
				 WHERE channel = ? AND chat_id = ?
			`, archivedNs, ch, k.ChatID)
			if execErr != nil {
				return 0, execErr
			}
			n, _ := res.RowsAffected()
			changed += n
		}
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		return changed, nil
	}

	if idleBeforeNs > 0 && archived {
		res, err := conn.Exec(`
			UPDATE session_catalog
			   SET archived_at = ?
			 WHERE archived_at = 0 AND pinned = 0 AND sort_order <= 0 AND last_active_ns < ?
		`, archivedNs, idleBeforeNs)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		return n, nil
	}
	return 0, nil
}

// Delete removes a session from session_catalog (trigger removes FTS entry).
func (c *SessionCatalog) Delete(channel, chatID string) error {
	conn := c.conn()
	if c == nil || conn == nil {
		return nil
	}
	defer c.writeLock()()
	_, err := conn.Exec(`DELETE FROM session_catalog WHERE channel = ? AND chat_id = ?`, channel, chatID)
	return err
}

// BindTenant links a resolved tenant_id onto an existing catalog row (or inserts
// from the tenants row's stored timestamps) WITHOUT bumping last_active_ns on
// pre-existing sessions (preserving read-path timestamp immutability).
func (c *SessionCatalog) BindTenant(channel, chatID string, tenantID int64) error {
	conn := c.conn()
	if c == nil || conn == nil || tenantID <= 0 || isCatalogExcludedRow(channel, chatID) {
		return nil
	}
	unlock := c.writeLock()
	res, err := conn.Exec(`
		UPDATE session_catalog SET tenant_id = ?
		 WHERE channel = ? AND chat_id = ?
	`, tenantID, channel, chatID)
	unlock()
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	var createdStr, activeStr, cwd, preview, model string
	if qErr := conn.QueryRow(`
		SELECT COALESCE(CAST(created_at AS TEXT), ''), COALESCE(CAST(last_active_at AS TEXT), ''),
		       COALESCE(cwd, ''), COALESCE(preview, ''), COALESCE(model, '')
		  FROM tenants WHERE id = ?
	`, tenantID).Scan(&createdStr, &activeStr, &cwd, &preview, &model); qErr != nil {
		return nil
	}
	var label, senderID string
	var sortOrder int
	_ = conn.QueryRow(`
		SELECT sender_id, COALESCE(label, ''), COALESCE(sort_order, 0)
		  FROM user_chats WHERE channel = ? AND chat_id = ? ORDER BY id DESC LIMIT 1
	`, channel, chatID).Scan(&senderID, &label, &sortOrder)
	createdNs := parseAnyTimeNs(createdStr)
	activeNs := parseAnyTimeNs(activeStr)
	if activeNs == 0 {
		activeNs = createdNs
	}
	return c.Upsert(SessionCatalogEntry{
		TenantID:     tenantID,
		Channel:      channel,
		ChatID:       chatID,
		SenderID:     senderID,
		Label:        label,
		LastPreview:  preview,
		WorkDir:      cwd,
		Model:        model,
		SortOrder:    sortOrder,
		Pinned:       sortOrder > 0,
		CreatedAtNs:  createdNs,
		LastActiveNs: activeNs,
	})
}

// DeleteByTenantID removes any catalog entry bound to tenantID.
func (c *SessionCatalog) DeleteByTenantID(tenantID int64) error {
	conn := c.conn()
	if c == nil || conn == nil || tenantID <= 0 {
		return nil
	}
	defer c.writeLock()()
	_, err := conn.Exec(`DELETE FROM session_catalog WHERE tenant_id = ?`, tenantID)
	return err
}

// SetLineage updates pointer-DAG lineage metadata on session_catalog.
func (c *SessionCatalog) SetLineage(lin common.TenantLineage) error {
	conn := c.conn()
	if c == nil || conn == nil || lin.TenantID <= 0 {
		return nil
	}
	vis := strings.TrimSpace(lin.Visibility)
	if vis == "" {
		vis = common.VisibilityNormal
	}
	defer c.writeLock()()
	_, err := conn.Exec(`
		UPDATE session_catalog
		   SET parent_tenant_id = ?, parent_channel = ?, parent_chat_id = ?,
		       fork_upto_history_id = ?, fork_turn_id = ?, fork_kind = ?,
		       visibility = ?, lineage_root_id = ?, lineage_depth = ?
		 WHERE tenant_id = ? OR (channel = ? AND chat_id = ?)
	`, lin.ParentTenantID, lin.ParentChannel, lin.ParentChatID,
		lin.ForkUpToHistoryID, int64(lin.ForkTurnID), lin.ForkKind,
		vis, lin.LineageRootID, lin.LineageDepth,
		lin.TenantID, lin.Channel, lin.ChatID)
	return err
}

// SetVisibility updates visibility and fork_kind for a tenant in session_catalog.
func (c *SessionCatalog) SetVisibility(tenantID int64, visibility, forkKind string) error {
	conn := c.conn()
	if c == nil || conn == nil || tenantID <= 0 {
		return nil
	}
	if visibility == "" {
		visibility = common.VisibilityNormal
	}
	defer c.writeLock()()
	_, err := conn.Exec(`
		UPDATE session_catalog SET visibility = ?, fork_kind = ? WHERE tenant_id = ?
	`, visibility, forkKind, tenantID)
	return err
}

// RepointChildren updates catalog rows pointing at oldParentTenantID to newParentTenantID.
func (c *SessionCatalog) RepointChildren(oldParentTenantID, newParentTenantID int64, newParentChannel, newParentChatID string) error {
	conn := c.conn()
	if c == nil || conn == nil || oldParentTenantID <= 0 {
		return nil
	}
	defer c.writeLock()()
	_, err := conn.Exec(`
		UPDATE session_catalog
		   SET parent_tenant_id = ?, parent_channel = ?, parent_chat_id = ?
		 WHERE parent_tenant_id = ?
	`, newParentTenantID, newParentChannel, newParentChatID, oldParentTenantID)
	return err
}

const catalogSelectCols = `
	tenant_id, channel, chat_id, sender_id, label, first_prompt, last_preview,
	work_dir, model, pinned, sort_order, archived_at, message_count,
	created_at_ns, last_active_ns,
	COALESCE(parent_tenant_id, 0), COALESCE(parent_channel, ''), COALESCE(parent_chat_id, ''),
	COALESCE(fork_upto_history_id, 0), COALESCE(fork_turn_id, 0),
	COALESCE(fork_kind, ''), COALESCE(visibility, 'normal'),
	COALESCE(lineage_root_id, 0), COALESCE(lineage_depth, 0)
`

func scanCatalogEntry(scanner interface{ Scan(dest ...any) error }) (SessionCatalogEntry, error) {
	var e SessionCatalogEntry
	var pinned int
	var forkTurnID int64
	err := scanner.Scan(
		&e.TenantID, &e.Channel, &e.ChatID, &e.SenderID, &e.Label,
		&e.FirstPrompt, &e.LastPreview, &e.WorkDir, &e.Model,
		&pinned, &e.SortOrder, &e.ArchivedAt, &e.MessageCount,
		&e.CreatedAtNs, &e.LastActiveNs,
		&e.ParentTenantID, &e.ParentChannel, &e.ParentChatID,
		&e.ForkUpToHistoryID, &forkTurnID,
		&e.ForkKind, &e.Visibility,
		&e.LineageRootID, &e.LineageDepth,
	)
	if forkTurnID > 0 {
		e.ForkTurnID = uint64(forkTurnID)
	}
	e.Pinned = pinned != 0 || e.SortOrder > 0
	return e, err
}

// Get fetches one catalog entry by (channel, chatID). Returns (nil, nil) if absent.
func (c *SessionCatalog) Get(channel, chatID string) (*SessionCatalogEntry, error) {
	conn := c.conn()
	if c == nil || conn == nil {
		return nil, nil
	}
	_ = c.Sync(context.Background())
	row := conn.QueryRow(`SELECT `+catalogSelectCols+` FROM session_catalog WHERE channel = ? AND chat_id = ?`, channel, chatID)
	e, err := scanCatalogEntry(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// List executes keyset-paginated (or legacy offset) listing over session_catalog.
func (c *SessionCatalog) List(q SessionCatalogListQuery) (SessionCatalogListResult, error) {
	var out SessionCatalogListResult
	conn := c.conn()
	if c == nil || conn == nil {
		return out, nil
	}
	if err := c.Sync(context.Background()); err != nil {
		log.WithError(err).Warn("session_catalog sync failed before List")
	}

	limit := q.Limit
	if !q.Unlimited {
		if limit <= 0 {
			limit = common.SessionCatalogListLimitDefault
		}
		if limit > common.SessionCatalogListLimitMax {
			limit = common.SessionCatalogListLimitMax
		}
	}

	// Build shared filter predicate (exclude hidden side/rewind_archived/tombstone sessions)
	var filterSQL strings.Builder
	var filterArgs []any
	if q.Archived {
		filterSQL.WriteString("archived_at > 0 AND COALESCE(visibility, 'normal') = 'normal'")
	} else {
		filterSQL.WriteString("archived_at = 0 AND COALESCE(visibility, 'normal') = 'normal'")
	}
	if q.Channel != "" {
		filterSQL.WriteString(" AND channel = ?")
		filterArgs = append(filterArgs, q.Channel)
	}
	if q.WorkDir != "" {
		filterSQL.WriteString(" AND work_dir = ?")
		filterArgs = append(filterArgs, q.WorkDir)
	}

	// Pinned top section on first page of active stream
	excludePinnedFromItems := false
	if q.IncludePinnedTop && !q.Archived && q.Cursor == nil && q.Offset == 0 {
		excludePinnedFromItems = true
		pRows, pErr := conn.Query(
			`SELECT `+catalogSelectCols+` FROM session_catalog
			  WHERE `+filterSQL.String()+` AND (pinned = 1 OR sort_order > 0)
			  ORDER BY CASE WHEN sort_order > 0 THEN sort_order ELSE 999999 END ASC,
			           last_active_ns DESC, chat_id DESC, channel DESC`,
			filterArgs...,
		)
		if pErr == nil {
			for pRows.Next() {
				if e, err := scanCatalogEntry(pRows); err == nil {
					out.Pinned = append(out.Pinned, e)
				}
			}
			_ = pRows.Close()
		}
	}

	var querySQL strings.Builder
	queryArgs := make([]any, 0, len(filterArgs)+6)
	querySQL.WriteString(`SELECT ` + catalogSelectCols + ` FROM session_catalog WHERE ` + filterSQL.String())
	queryArgs = append(queryArgs, filterArgs...)
	if excludePinnedFromItems {
		querySQL.WriteString(" AND pinned = 0 AND sort_order <= 0")
	}
	if q.Cursor != nil {
		curCh := q.Cursor.Channel
		if curCh == "" {
			querySQL.WriteString(" AND (last_active_ns < ? OR (last_active_ns = ? AND chat_id < ?))")
			queryArgs = append(queryArgs, q.Cursor.LastActiveNs, q.Cursor.LastActiveNs, q.Cursor.ChatID)
		} else {
			querySQL.WriteString(" AND (last_active_ns, chat_id, channel) < (?, ?, ?)")
			queryArgs = append(queryArgs, q.Cursor.LastActiveNs, q.Cursor.ChatID, curCh)
		}
	}
	querySQL.WriteString(" ORDER BY last_active_ns DESC, chat_id DESC, channel DESC")
	if !q.Unlimited {
		querySQL.WriteString(" LIMIT ?")
		queryArgs = append(queryArgs, limit+1)
		if q.Cursor == nil && q.Offset > 0 {
			querySQL.WriteString(" OFFSET ?")
			queryArgs = append(queryArgs, q.Offset)
		}
	}

	rows, err := conn.Query(querySQL.String(), queryArgs...)
	if err != nil {
		return out, fmt.Errorf("list session_catalog: %w", err)
	}
	for rows.Next() {
		e, scanErr := scanCatalogEntry(rows)
		if scanErr != nil {
			continue
		}
		out.Items = append(out.Items, e)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("iterate session_catalog: %w", err)
	}

	if !q.Unlimited && len(out.Items) > limit {
		out.HasMore = true
		out.Items = out.Items[:limit]
	}
	if out.HasMore && len(out.Items) > 0 {
		last := out.Items[len(out.Items)-1]
		out.NextCursor = &SessionCatalogCursor{
			LastActiveNs: last.LastActiveNs,
			ChatID:       last.ChatID,
			Channel:      last.Channel,
		}
	}
	out.NextOffset = q.Offset + len(out.Items)

	// Aggregate metadata (archived_count, total_count, projects, channels) on initial page
	_ = conn.QueryRow(`SELECT COUNT(*) FROM session_catalog WHERE archived_at > 0 AND COALESCE(visibility, 'normal') = 'normal'`).Scan(&out.ArchivedCount)
	_ = conn.QueryRow(`SELECT COUNT(*) FROM session_catalog WHERE `+filterSQL.String(), filterArgs...).Scan(&out.TotalCount)

	if q.Cursor == nil && q.Offset == 0 {
		projRows, pErr := conn.Query(`
			SELECT work_dir, COUNT(*), MAX(last_active_ns)
			  FROM session_catalog
			 WHERE archived_at = 0 AND COALESCE(visibility, 'normal') = 'normal' AND work_dir != ''
			 GROUP BY work_dir
			 ORDER BY MAX(last_active_ns) DESC
			 LIMIT 30
		`)
		if pErr == nil {
			for projRows.Next() {
				var ps SessionCatalogProjectStat
				if projRows.Scan(&ps.WorkDir, &ps.Count, &ps.LastActiveNs) == nil {
					out.Projects = append(out.Projects, ps)
				}
			}
			_ = projRows.Close()
		}

		chRows, chErr := conn.Query(`SELECT DISTINCT channel FROM session_catalog WHERE COALESCE(visibility, 'normal') = 'normal' ORDER BY channel`)
		if chErr == nil {
			for chRows.Next() {
				var ch string
				if chRows.Scan(&ch) == nil && ch != "" {
					out.Channels = append(out.Channels, ch)
				}
			}
			_ = chRows.Close()
		}
	}

	return out, nil
}

// Search performs Layer 1 full-history recall (<5ms): FTS5 BM25 + prefix matching
// supplemented by bounded substring matching for mid-identifier queries.
func (c *SessionCatalog) Search(q SessionCatalogSearchQuery) ([]SessionCatalogSearchHit, error) {
	conn := c.conn()
	if c == nil || conn == nil {
		return nil, nil
	}
	_ = c.Sync(context.Background())

	limit := q.Limit
	if limit <= 0 {
		limit = common.SessionCatalogSearchLimitDefault
	}
	if limit > common.SessionCatalogSearchLimitMax {
		limit = common.SessionCatalogSearchLimitMax
	}

	var filterSQL strings.Builder
	var filterArgs []any
	switch {
	case q.ArchivedOnly:
		filterSQL.WriteString("sc.archived_at > 0 AND COALESCE(sc.visibility, 'normal') = 'normal'")
	case q.IncludeArchived:
		filterSQL.WriteString("COALESCE(sc.visibility, 'normal') = 'normal'")
	default:
		filterSQL.WriteString("sc.archived_at = 0 AND COALESCE(sc.visibility, 'normal') = 'normal'")
	}
	if q.Channel != "" {
		filterSQL.WriteString(" AND sc.channel = ?")
		filterArgs = append(filterArgs, q.Channel)
	}
	if q.WorkDir != "" {
		filterSQL.WriteString(" AND sc.work_dir = ?")
		filterArgs = append(filterArgs, q.WorkDir)
	}
	if q.SinceNs > 0 {
		filterSQL.WriteString(" AND sc.last_active_ns >= ?")
		filterArgs = append(filterArgs, q.SinceNs)
	}
	if q.UntilNs > 0 {
		filterSQL.WriteString(" AND sc.last_active_ns <= ?")
		filterArgs = append(filterArgs, q.UntilNs)
	}

	rawQuery := strings.TrimSpace(q.Query)
	if rawQuery == "" {
		// Filter-only browse in Time Machine (no text query): return newest matching sessions.
		args := append(append([]any(nil), filterArgs...), limit)
		rows, err := conn.Query(`
			SELECT `+prefixCatalogCols("sc.")+`
			  FROM session_catalog sc
			 WHERE `+filterSQL.String()+`
			 ORDER BY sc.pinned DESC, sc.last_active_ns DESC, sc.chat_id DESC
			 LIMIT ?
		`, args...)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		var hits []SessionCatalogSearchHit
		for rows.Next() {
			e, scanErr := scanCatalogEntry(rows)
			if scanErr != nil {
				continue
			}
			snippet := e.LastPreview
			matchedIn := "preview"
			if snippet == "" {
				snippet = e.FirstPrompt
				matchedIn = "first_prompt"
			}
			hits = append(hits, SessionCatalogSearchHit{
				Entry:     e,
				MatchedIn: matchedIn,
				Snippet:   snippet,
			})
		}
		return hits, rows.Err()
	}

	tokens := ftsutil.RawTokens(rawQuery)
	ftsExpr := ftsutil.PrefixOrQuery(rawQuery)
	seen := make(map[SessionCatalogKey]bool, limit)
	var hits []SessionCatalogSearchHit

	if ftsExpr != `""` {
		args := make([]any, 0, len(filterArgs)+2)
		args = append(args, ftsExpr)
		args = append(args, filterArgs...)
		args = append(args, limit)
		rows, err := conn.Query(`
			SELECT `+prefixCatalogCols("sc.")+`, bm25(session_catalog_fts)
			  FROM session_catalog_fts
			  JOIN session_catalog sc ON sc.id = session_catalog_fts.rowid
			 WHERE session_catalog_fts MATCH ? AND `+filterSQL.String()+`
			 ORDER BY bm25(session_catalog_fts) ASC, sc.last_active_ns DESC
			 LIMIT ?
		`, args...)
		if err == nil {
			for rows.Next() {
				var e SessionCatalogEntry
				var pinned int
				var forkTurnID int64
				var bm25Score float64
				if scanErr := rows.Scan(
					&e.TenantID, &e.Channel, &e.ChatID, &e.SenderID, &e.Label,
					&e.FirstPrompt, &e.LastPreview, &e.WorkDir, &e.Model,
					&pinned, &e.SortOrder, &e.ArchivedAt, &e.MessageCount,
					&e.CreatedAtNs, &e.LastActiveNs,
					&e.ParentTenantID, &e.ParentChannel, &e.ParentChatID,
					&e.ForkUpToHistoryID, &forkTurnID,
					&e.ForkKind, &e.Visibility,
					&e.LineageRootID, &e.LineageDepth,
					&bm25Score,
				); scanErr != nil {
					continue
				}
				if forkTurnID > 0 {
					e.ForkTurnID = uint64(forkTurnID)
				}
				e.Pinned = pinned != 0 || e.SortOrder > 0
				key := SessionCatalogKey{Channel: e.Channel, ChatID: e.ChatID}
				seen[key] = true
				matchedIn, snippet := classifyCatalogHit(e, rawQuery, tokens)
				hits = append(hits, SessionCatalogSearchHit{
					Entry:     e,
					MatchedIn: matchedIn,
					Snippet:   snippet,
					Score:     -bm25Score,
				})
			}
			_ = rows.Close()
		}
	}

	// Substring supplement (e.g. camelCase suffix "SessionStore" inside "useSessionStore")
	if len(hits) < limit {
		escapedLike := escapeSQLiteLike(strings.ToLower(rawQuery))
		pattern := "%" + escapedLike + "%"
		remain := limit - len(hits)
		args := make([]any, 0, len(filterArgs)+6)
		args = append(args, filterArgs...)
		args = append(args, pattern, pattern, pattern, pattern, pattern, remain+len(seen))
		rows, err := conn.Query(`
			SELECT `+prefixCatalogCols("sc.")+`
			  FROM session_catalog sc
			 WHERE `+filterSQL.String()+`
			   AND (LOWER(sc.label) LIKE ? ESCAPE '\'
			     OR LOWER(sc.first_prompt) LIKE ? ESCAPE '\'
			     OR LOWER(sc.last_preview) LIKE ? ESCAPE '\'
			     OR LOWER(sc.work_dir) LIKE ? ESCAPE '\'
			     OR LOWER(sc.chat_id) LIKE ? ESCAPE '\')
			 ORDER BY sc.last_active_ns DESC
			 LIMIT ?
		`, args...)
		if err == nil {
			for rows.Next() && len(hits) < limit {
				e, scanErr := scanCatalogEntry(rows)
				if scanErr != nil {
					continue
				}
				key := SessionCatalogKey{Channel: e.Channel, ChatID: e.ChatID}
				if seen[key] {
					continue
				}
				seen[key] = true
				matchedIn, snippet := classifyCatalogHit(e, rawQuery, tokens)
				hits = append(hits, SessionCatalogSearchHit{
					Entry:     e,
					MatchedIn: matchedIn,
					Snippet:   snippet,
					Score:     0.5,
				})
			}
			_ = rows.Close()
		}
	}

	// Boost exact title matches to the top while preserving relative BM25 + recency order
	qLower := strings.ToLower(rawQuery)
	sort.SliceStable(hits, func(i, j int) bool {
		li := strings.Contains(strings.ToLower(hits[i].Entry.Label), qLower)
		lj := strings.Contains(strings.ToLower(hits[j].Entry.Label), qLower)
		if li != lj {
			return li
		}
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Entry.LastActiveNs > hits[j].Entry.LastActiveNs
	})

	return hits, nil
}

// ListCandidatesForDeepSearch returns up to maxCandidates recent sessions matching
// the non-text filters (and excluding already-matched Layer 1 keys) so Layer 2
// deep message search scans newest conversations first.
func (c *SessionCatalog) ListCandidatesForDeepSearch(
	q SessionCatalogSearchQuery,
	exclude map[SessionCatalogKey]bool,
	maxCandidates int,
) ([]SessionCatalogEntry, error) {
	conn := c.conn()
	if c == nil || conn == nil {
		return nil, nil
	}
	_ = c.Sync(context.Background())
	if maxCandidates <= 0 {
		maxCandidates = 120
	}

	var filterSQL strings.Builder
	var args []any
	switch {
	case q.ArchivedOnly:
		filterSQL.WriteString("sc.archived_at > 0 AND COALESCE(sc.visibility, 'normal') = 'normal'")
	case q.IncludeArchived:
		filterSQL.WriteString("COALESCE(sc.visibility, 'normal') = 'normal'")
	default:
		filterSQL.WriteString("sc.archived_at = 0 AND COALESCE(sc.visibility, 'normal') = 'normal'")
	}
	filterSQL.WriteString(" AND sc.tenant_id > 0")
	if q.Channel != "" {
		filterSQL.WriteString(" AND sc.channel = ?")
		args = append(args, q.Channel)
	}
	if q.WorkDir != "" {
		filterSQL.WriteString(" AND sc.work_dir = ?")
		args = append(args, q.WorkDir)
	}
	if q.SinceNs > 0 {
		filterSQL.WriteString(" AND sc.last_active_ns >= ?")
		args = append(args, q.SinceNs)
	}
	if q.UntilNs > 0 {
		filterSQL.WriteString(" AND sc.last_active_ns <= ?")
		args = append(args, q.UntilNs)
	}
	args = append(args, maxCandidates+len(exclude))

	rows, err := conn.Query(`
		SELECT `+prefixCatalogCols("sc.")+`
		  FROM session_catalog sc
		 WHERE `+filterSQL.String()+`
		 ORDER BY sc.last_active_ns DESC
		 LIMIT ?
	`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]SessionCatalogEntry, 0, maxCandidates)
	for rows.Next() && len(out) < maxCandidates {
		e, scanErr := scanCatalogEntry(rows)
		if scanErr != nil {
			continue
		}
		if exclude[SessionCatalogKey{Channel: e.Channel, ChatID: e.ChatID}] {
			continue
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func prefixCatalogCols(prefix string) string {
	cols := []string{
		"tenant_id", "channel", "chat_id", "sender_id", "label",
		"first_prompt", "last_preview", "work_dir", "model",
		"pinned", "sort_order", "archived_at", "message_count",
		"created_at_ns", "last_active_ns",
	}
	coalesced := []string{
		"COALESCE(" + prefix + "parent_tenant_id, 0)",
		"COALESCE(" + prefix + "parent_channel, '')",
		"COALESCE(" + prefix + "parent_chat_id, '')",
		"COALESCE(" + prefix + "fork_upto_history_id, 0)",
		"COALESCE(" + prefix + "fork_turn_id, 0)",
		"COALESCE(" + prefix + "fork_kind, '')",
		"COALESCE(" + prefix + "visibility, 'normal')",
		"COALESCE(" + prefix + "lineage_root_id, 0)",
		"COALESCE(" + prefix + "lineage_depth, 0)",
	}
	out := make([]string, 0, len(cols)+len(coalesced))
	for _, col := range cols {
		out = append(out, prefix+col)
	}
	out = append(out, coalesced...)
	return strings.Join(out, ", ")
}

func classifyCatalogHit(e SessionCatalogEntry, query string, tokens []string) (matchedIn, snippet string) {
	containsAny := func(haystack string) bool {
		if haystack == "" {
			return false
		}
		hl := strings.ToLower(haystack)
		if q := strings.ToLower(strings.TrimSpace(query)); q != "" && strings.Contains(hl, q) {
			return true
		}
		for _, tok := range tokens {
			if tl := strings.ToLower(tok); tl != "" && strings.Contains(hl, tl) {
				return true
			}
		}
		return false
	}
	switch {
	case containsAny(e.Label):
		snippet = e.LastPreview
		if snippet == "" {
			snippet = e.FirstPrompt
		}
		return "label", snippet
	case containsAny(e.FirstPrompt):
		return "first_prompt", common.ExtractMatchSnippet(e.FirstPrompt, query, tokens, common.SessionCatalogSnippetMaxRunes)
	case containsAny(e.LastPreview):
		return "preview", common.ExtractMatchSnippet(e.LastPreview, query, tokens, common.SessionCatalogSnippetMaxRunes)
	case containsAny(e.WorkDir):
		return "work_dir", e.WorkDir
	default:
		snippet = e.LastPreview
		if snippet == "" {
			snippet = e.FirstPrompt
		}
		return "label", snippet
	}
}

func escapeSQLiteLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
