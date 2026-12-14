package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func explainPlanLines(t *testing.T, db *DB, sqlText string, args ...any) string {
	t.Helper()
	rows, err := db.Conn().Query("EXPLAIN QUERY PLAN "+sqlText, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN failed: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var lines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan EXPLAIN row: %v", err)
		}
		lines = append(lines, detail)
	}
	return strings.Join(lines, "\n")
}

func TestSessionCatalog_BackfillAndExclusions(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "xbot.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	conn := db.Conn()
	t1 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC).Format(time.RFC3339)
	t2 := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	if _, err := conn.Exec(`
		INSERT OR IGNORE INTO tenants (channel, chat_id, created_at, last_active_at, cwd, preview, model) VALUES
			('web', 'chat_backfill_1', ?, ?, '/workspace/alpha', 'assistant summary alpha', 'claude-sonnet'),
			('cli', '/workspace/beta:refactor', ?, ?, '', 'cli preview', 'gpt-5'),
			('_shared', '_shared', ?, ?, '', '', ''),
			('agent', 'web:chat_backfill_1/explore:1', ?, ?, '', 'subagent', '')
	`, t1, t2, t1, t2, t1, t1, t1, t1); err != nil {
		t.Fatalf("insert raw tenants: %v", err)
	}
	if _, err := conn.Exec(`
		INSERT INTO user_chats (channel, sender_id, chat_id, label, sort_order, created_at) VALUES
			('web', 'web-1', 'chat_backfill_1', 'Alpha Architecture', 2, ?),
			('web', 'web-1', 'chat_empty_room', 'Empty Draft Room', 0, ?)
	`, t1, t2); err != nil {
		t.Fatalf("insert raw user_chats: %v", err)
	}

	cat := NewSessionCatalogFromDB(db)
	if err := cat.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	alpha, err := cat.Get("web", "chat_backfill_1")
	if err != nil || alpha == nil {
		t.Fatalf("Get chat_backfill_1: entry=%v err=%v", alpha, err)
	}
	if alpha.Label != "Alpha Architecture" || alpha.WorkDir != "/workspace/alpha" || alpha.LastPreview != "assistant summary alpha" || !alpha.Pinned {
		t.Fatalf("unexpected backfilled alpha entry: %+v", *alpha)
	}
	if alpha.ParentChannel != "" || alpha.ParentChatID != "" {
		t.Fatalf("root session (parent_tenant_id=0) must not join _shared sentinel as parent, got %q/%q", alpha.ParentChannel, alpha.ParentChatID)
	}
	ts := NewTenantService(db)
	if lin, lerr := ts.GetTenantLineage(alpha.TenantID); lerr != nil || lin.ParentChannel != "" || lin.ParentChatID != "" {
		t.Fatalf("GetTenantLineage(%d) leaked parent (%q/%q) err=%v", alpha.TenantID, lin.ParentChannel, lin.ParentChatID, lerr)
	}

	cliEntry, err := cat.Get("cli", "/workspace/beta:refactor")
	if err != nil || cliEntry == nil {
		t.Fatalf("Get cli entry: entry=%v err=%v", cliEntry, err)
	}
	if cliEntry.WorkDir != "/workspace/beta" || cliEntry.Label != "refactor" {
		t.Fatalf("unexpected cli entry: %+v", *cliEntry)
	}

	emptyRoom, err := cat.Get("web", "chat_empty_room")
	if err != nil || emptyRoom == nil {
		t.Fatalf("Get empty user_chat room: entry=%v err=%v", emptyRoom, err)
	}
	if emptyRoom.Label != "Empty Draft Room" {
		t.Fatalf("unexpected empty room label: %+v", *emptyRoom)
	}

	if shared, _ := cat.Get("_shared", "_shared"); shared != nil {
		t.Fatalf("_shared row must be excluded from session_catalog, got %+v", *shared)
	}
	if agentRow, _ := cat.Get("agent", "web:chat_backfill_1/explore:1"); agentRow != nil {
		t.Fatalf("agent subagent row must be excluded from session_catalog, got %+v", *agentRow)
	}
}

func TestSessionCatalog_QueryPlanUsesStreamIndexAndFTS(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "xbot.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	streamPlan := explainPlanLines(t, db, `
		SELECT tenant_id, channel, chat_id, last_active_ns
		  FROM session_catalog
		 WHERE archived_at = 0
		   AND (last_active_ns < ? OR (last_active_ns = ? AND chat_id < ?))
		 ORDER BY last_active_ns DESC, chat_id DESC
		 LIMIT 50
	`, time.Now().UnixNano(), time.Now().UnixNano(), "chat_z")
	t.Logf("stream EXPLAIN QUERY PLAN:\n%s", streamPlan)
	if !strings.Contains(streamPlan, "idx_session_catalog_stream") {
		t.Fatalf("expected keyset pagination query to use idx_session_catalog_stream, got:\n%s", streamPlan)
	}
	if strings.Contains(streamPlan, "SCAN session_catalog") || strings.Contains(streamPlan, "USE TEMP B-TREE") {
		t.Fatalf("keyset pagination must not full-scan or sort via temp B-tree, got:\n%s", streamPlan)
	}

	ftsPlan := explainPlanLines(t, db, `
		SELECT sc.channel, sc.chat_id, bm25(session_catalog_fts) AS rank
		  FROM session_catalog_fts
		  JOIN session_catalog sc ON sc.id = session_catalog_fts.rowid
		 WHERE session_catalog_fts MATCH ?
		 ORDER BY rank ASC
		 LIMIT 20
	`, `"refactor"`)
	t.Logf("FTS EXPLAIN QUERY PLAN:\n%s", ftsPlan)
	if !strings.Contains(ftsPlan, "session_catalog_fts") {
		t.Fatalf("expected search query to use session_catalog_fts virtual table, got:\n%s", ftsPlan)
	}
}

func TestSessionCatalog_KeysetPaginationDriftFreeWhenTopRowMutates(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "xbot.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	cat := NewSessionCatalogFromDB(db)

	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	const total = 90
	for i := 1; i <= total; i++ {
		ts := base.Add(time.Duration(i) * time.Minute).UnixNano()
		if err := cat.Upsert(SessionCatalogEntry{
			TenantID:     int64(i),
			Channel:      "web",
			ChatID:       fmt.Sprintf("chat_%03d", i),
			Label:        fmt.Sprintf("Session %03d", i),
			WorkDir:      "/workspace/xbot",
			CreatedAtNs:  ts,
			LastActiveNs: ts,
		}); err != nil {
			t.Fatalf("Upsert %d: %v", i, err)
		}
	}

	p1, err := cat.List(SessionCatalogListQuery{Limit: 30, Archived: false})
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if len(p1.Items) != 30 || !p1.HasMore || p1.NextCursor == nil {
		t.Fatalf("unexpected page 1: len=%d hasMore=%v cursor=%v", len(p1.Items), p1.HasMore, p1.NextCursor)
	}
	if p1.Items[0].ChatID != "chat_090" || p1.Items[29].ChatID != "chat_061" {
		t.Fatalf("page 1 boundaries = (%s .. %s), want (chat_090 .. chat_061)", p1.Items[0].ChatID, p1.Items[29].ChatID)
	}

	// Simulate real-time drift while the user is reading page 1:
	// 1) A brand-new session chat_091 is created at the top.
	// 2) chat_075 (already on page 1) receives a new message and jumps to now.
	// Legacy OFFSET pagination (offset=30) would shift the window down by 1 and
	// return chat_061 AGAIN on page 2 while pushing chat_001 off page 3!
	nowNs := base.Add(999 * time.Minute).UnixNano()
	if err := cat.Upsert(SessionCatalogEntry{
		TenantID:     91,
		Channel:      "web",
		ChatID:       "chat_091",
		Label:        "Brand New Top Session",
		CreatedAtNs:  nowNs,
		LastActiveNs: nowNs,
	}); err != nil {
		t.Fatalf("insert chat_091: %v", err)
	}
	if err := cat.Touch("web", "chat_075", time.Unix(0, nowNs)); err != nil {
		t.Fatalf("touch chat_075: %v", err)
	}

	p2, err := cat.List(SessionCatalogListQuery{
		Cursor:   p1.NextCursor,
		Limit:    30,
		Archived: false,
	})
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	p3, err := cat.List(SessionCatalogListQuery{
		Cursor:   p2.NextCursor,
		Limit:    30,
		Archived: false,
	})
	if err != nil {
		t.Fatalf("page 3: %v", err)
	}
	if p3.HasMore {
		t.Fatalf("expected HasMore=false on final page 3")
	}

	seen := make(map[string]int, total)
	for _, page := range [][]SessionCatalogEntry{p1.Items, p2.Items, p3.Items} {
		for _, e := range page {
			seen[e.ChatID]++
			if seen[e.ChatID] > 1 {
				t.Fatalf("duplicate row %s across keyset pages!", e.ChatID)
			}
		}
	}
	if len(seen) != total {
		t.Fatalf("total distinct rows across pages = %d, want %d", len(seen), total)
	}
	for i := 1; i <= total; i++ {
		id := fmt.Sprintf("chat_%03d", i)
		if seen[id] != 1 {
			t.Fatalf("missing row %s across keyset pages", id)
		}
	}
}

func TestSessionCatalog_FTSSearchCJKSubstringAndRecordMessage(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "xbot.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	cat := NewSessionCatalogFromDB(db)
	tenantStore := newSQLiteTenantStoreWithCatalog(db, cat)

	tid, err := tenantStore.GetOrCreateTenantID("web", "chat_fts_1")
	if err != nil {
		t.Fatalf("GetOrCreateTenantID: %v", err)
	}
	if err := tenantStore.RenameChat("web", "web-1", "chat_fts_1", "ChronoStream 会话时光机重构"); err != nil {
		t.Fatalf("RenameChat: %v", err)
	}
	if err := tenantStore.SetTenantCWD(tid, "/home/smith/src/xbot-exp"); err != nil {
		t.Fatalf("SetTenantCWD: %v", err)
	}

	t1 := time.Date(2026, 11, 10, 8, 0, 0, 0, time.UTC)
	if err := cat.RecordMessage(tid, "user", "请修复 useSessionStore.ts 里的 loadingMoreRef 死锁", t1); err != nil {
		t.Fatalf("RecordMessage 1: %v", err)
	}
	if err := cat.RecordMessage(tid, "user", "第二轮追问不应覆盖首问", t1.Add(time.Minute)); err != nil {
		t.Fatalf("RecordMessage 2: %v", err)
	}

	got, err := cat.Get("web", "chat_fts_1")
	if err != nil || got == nil {
		t.Fatalf("Get: %v", err)
	}
	if !strings.Contains(got.FirstPrompt, "loadingMoreRef") {
		t.Fatalf("first_prompt must retain first user message, got %q", got.FirstPrompt)
	}
	if got.MessageCount != 2 {
		t.Fatalf("message_count = %d, want 2", got.MessageCount)
	}

	// 1) CJK search
	cjkHits, err := cat.Search(SessionCatalogSearchQuery{Query: "时光机重构", Limit: 10})
	if err != nil || len(cjkHits) != 1 || cjkHits[0].Entry.ChatID != "chat_fts_1" {
		t.Fatalf("CJK search failed: hits=%+v err=%v", cjkHits, err)
	}
	// 2) Mid-identifier substring ("SessionStore" inside "useSessionStore.ts")
	subHits, err := cat.Search(SessionCatalogSearchQuery{Query: "SessionStore", Limit: 10})
	if err != nil || len(subHits) != 1 || subHits[0].Entry.ChatID != "chat_fts_1" {
		t.Fatalf("substring search failed: hits=%+v err=%v", subHits, err)
	}

	// 3) Archive hides from default search, IncludeArchived recalls it, new user msg auto-unarchives!
	if err := cat.SetArchived("web", "chat_fts_1", true, t1.Add(90*time.Second)); err != nil {
		t.Fatalf("SetArchived: %v", err)
	}
	hiddenHits, err := cat.Search(SessionCatalogSearchQuery{Query: "时光机", IncludeArchived: false, Limit: 10})
	if err != nil || len(hiddenHits) != 0 {
		t.Fatalf("archived session must be hidden when IncludeArchived=false, got %+v", hiddenHits)
	}
	recalledHits, err := cat.Search(SessionCatalogSearchQuery{Query: "时光机", IncludeArchived: true, Limit: 10})
	if err != nil || len(recalledHits) != 1 {
		t.Fatalf("archived session must be recalled when IncludeArchived=true, got %+v", recalledHits)
	}
	if err := cat.RecordMessage(tid, "user", "恢复活跃对话", t1.Add(2*time.Minute)); err != nil {
		t.Fatalf("RecordMessage unarchive: %v", err)
	}
	afterMsg, _ := cat.Get("web", "chat_fts_1")
	if afterMsg == nil || afterMsg.ArchivedAt != 0 {
		t.Fatalf("new user message must auto-unarchive session, got %+v", afterMsg)
	}
}

func TestSessionCatalog_PinAndBatchArchive(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "xbot.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	cat := NewSessionCatalogFromDB(db)

	now := time.Now()
	oldNs := now.Add(-45 * 24 * time.Hour).UnixNano()
	recentNs := now.Add(-2 * 24 * time.Hour).UnixNano()

	for _, e := range []SessionCatalogEntry{
		{TenantID: 1, Channel: "web", ChatID: "chat_old_pinned", Label: "Old Pinned", CreatedAtNs: oldNs, LastActiveNs: oldNs},
		{TenantID: 2, Channel: "web", ChatID: "chat_old_idle", Label: "Old Idle", CreatedAtNs: oldNs, LastActiveNs: oldNs},
		{TenantID: 3, Channel: "web", ChatID: "chat_recent", Label: "Recent", CreatedAtNs: recentNs, LastActiveNs: recentNs},
	} {
		if err := cat.Upsert(e); err != nil {
			t.Fatalf("Upsert %s: %v", e.ChatID, err)
		}
	}
	if err := cat.SetPinned("web", "chat_old_pinned", true); err != nil {
		t.Fatalf("SetPinned: %v", err)
	}

	cutoffNs := now.Add(-30 * 24 * time.Hour).UnixNano()
	archivedN, err := cat.ArchiveBatch(nil, cutoffNs, true, now)
	if err != nil {
		t.Fatalf("ArchiveBatch: %v", err)
	}
	if archivedN != 1 {
		t.Fatalf("ArchiveBatch archived %d rows, want 1 (only chat_old_idle)", archivedN)
	}

	oldIdle, _ := cat.Get("web", "chat_old_idle")
	oldPinned, _ := cat.Get("web", "chat_old_pinned")
	recent, _ := cat.Get("web", "chat_recent")
	if oldIdle.ArchivedAt == 0 {
		t.Fatalf("chat_old_idle should be archived")
	}
	if oldPinned.ArchivedAt != 0 {
		t.Fatalf("pinned session chat_old_pinned must never be batch-archived")
	}
	if recent.ArchivedAt != 0 {
		t.Fatalf("recent session chat_recent must not be batch-archived")
	}
}

func TestSessionCatalog_ExcludesAndSelfHealsPollutedWebSubAgentRows(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "xbot.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	// Seed a legacy polluted web subagent row directly in tenants AND session_catalog,
	// alongside legitimate web, github (with "/"), and path-like web rows.
	nowNs := time.Now().UnixNano()
	for _, row := range [][2]string{
		{"web", "web-4"},
		{"web", "web-4/court.shoufu:main"},
		{"web", "/repo/project:Agent-main"},
		{"github", "ai-pivot/xbot#pr-346"},
	} {
		if _, err := db.Conn().Exec(
			`INSERT INTO tenants (channel, chat_id, last_active_at) VALUES (?, ?, ?)`,
			row[0], row[1], time.Now().Format(time.RFC3339),
		); err != nil {
			t.Fatalf("insert tenant %v: %v", row, err)
		}
	}
	if _, err := db.Conn().Exec(
		`INSERT INTO session_catalog (channel, chat_id, label, created_at_ns, last_active_ns, search_text) VALUES ('web', 'web-4/court.shoufu:main', 'web-4/court.shoufu:main', ?, ?, 'web-4/court.shoufu:main')`,
		nowNs, nowNs,
	); err != nil {
		t.Fatalf("insert polluted catalog row: %v", err)
	}

	cat := NewSessionCatalogFromDB(db)
	if err := cat.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	if got, _ := cat.Get("web", "web-4/court.shoufu:main"); got != nil {
		t.Fatalf("polluted web subagent row must be self-healed out of session_catalog, got %#v", got)
	}
	for _, keep := range [][2]string{
		{"web", "web-4"},
		{"web", "/repo/project:Agent-main"},
		{"github", "ai-pivot/xbot#pr-346"},
	} {
		if got, err := cat.Get(keep[0], keep[1]); err != nil || got == nil {
			t.Fatalf("legitimate row %v must remain in session_catalog (got=%v err=%v)", keep, got, err)
		}
	}
}
