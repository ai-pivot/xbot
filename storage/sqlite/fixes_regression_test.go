package sqlite

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"xbot/storage/agentmem"
)

func TestHealForeignWALDeletion_ReopenFailDoesNotDeadlock(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "deadlock_repro.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Create an isolated holder pointing at a path that cannot be reopened
	// (parent is a regular file, so openRawConn fails every attempt).
	blockerFile := filepath.Join(dir, "not_a_dir")
	if err := os.WriteFile(blockerFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	badPath := filepath.Join(blockerFile, "impossible.db")
	h := &connHolder{maxIdle: 1}

	done := make(chan error, 1)
	go func() {
		done <- healForeignWALDeletion(badPath, h, "missing")
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected healForeignWALDeletion to fail on impossible reopen path")
		}
		if got := h.get(); got == nil {
			t.Fatal("expected closed sentinel pool instead of nil after failed reopen")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("healForeignWALDeletion deadlocked on re-entrant h.mu.Lock()")
	}
}

func TestSharedWriteMuAndNormalizedPathKey(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	cleanPath := filepath.Join(dir, "shared_norm.db")
	messyPath := filepath.Join(sub, "..", "shared_norm.db")

	db1, err := Open(cleanPath)
	if err != nil {
		t.Fatalf("open db1: %v", err)
	}
	defer func() { _ = db1.Close() }()

	db2, err := Open(messyPath)
	if err != nil {
		t.Fatalf("open db2 with non-canonical path: %v", err)
	}
	defer func() { _ = db2.Close() }()

	if db1.holder != db2.holder {
		t.Fatal("expected normalized paths to share the same connHolder")
	}
	if db1.writeMutex() != db2.writeMutex() {
		t.Fatal("expected two *DB handles for the same file to share the exact same writeMutex")
	}
	if refs := sharedConnRefs(cleanPath); refs != 2 {
		t.Fatalf("expected sharedConnRefs=2, got %d", refs)
	}
}

func TestMemoryDBSingleConnectionPool(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open :memory: db: %v", err)
	}
	defer func() { _ = db.Close() }()

	if stats := db.Conn().Stats(); stats.MaxOpenConnections != 1 {
		t.Fatalf("expected :memory: MaxOpenConnections=1, got %d", stats.MaxOpenConnections)
	}

	// Concurrent queries must all see the same in-memory schema (never open a 2nd empty DB).
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var count int
			errs <- db.Conn().QueryRow("SELECT COUNT(*) FROM tenants").Scan(&count)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent :memory: query failed: %v", err)
		}
	}
}

func TestSessionDBInitSchema_SkipsWriteWhenUpToDate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sess.db")
	db, err := OpenSessionDB(path)
	if err != nil {
		t.Fatalf("OpenSessionDB: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Set query_only=ON to simulate read-only access on an up-to-date session DB.
	if _, err := db.Conn().Exec("PRAGMA query_only = ON"); err != nil {
		t.Fatalf("set query_only: %v", err)
	}
	defer func() { _, _ = db.Conn().Exec("PRAGMA query_only = OFF") }()

	if err := db.initSessionSchema(); err != nil {
		t.Fatalf("initSessionSchema on up-to-date query_only DB must not fail: %v", err)
	}
}

func TestDecayAgentLongTerm_FreshRowHeatPositiveAndMonotonic(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	svc := NewAgentMemoryService(db)
	ctx := context.Background()

	id0, err := svc.AddAgentLongTermMemory(ctx, agentmem.LongTermMemory{
		UserID: 77, Type: "fact", Content: "brand new untouched memory", Importance: 0.8, SearchText: "brand new untouched memory",
	})
	if err != nil {
		t.Fatal(err)
	}
	id1, err := svc.AddAgentLongTermMemory(ctx, agentmem.LongTermMemory{
		UserID: 77, Type: "fact", Content: "accessed once memory", Importance: 0.8, SearchText: "accessed once memory",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.TouchAgentLongTermMemory(ctx, id1); err != nil {
		t.Fatal(err)
	}

	if err := svc.DecayAgentLongTerm(ctx, 77, 0, 30.0, 0.1); err != nil {
		t.Fatalf("DecayAgentLongTerm: %v", err)
	}

	m0, err := svc.GetAgentLongTermMemory(ctx, 77, 0, id0)
	if err != nil {
		t.Fatal(err)
	}
	m1, err := svc.GetAgentLongTermMemory(ctx, 77, 0, id1)
	if err != nil {
		t.Fatal(err)
	}

	if m0.HeatScore <= 0 {
		t.Fatalf("fresh untouched memory heat_score must stay > 0 after decay, got %v", m0.HeatScore)
	}
	if m1.HeatScore <= m0.HeatScore {
		t.Fatalf("heat_score must increase with access_count: access=1 (%v) <= access=0 (%v)", m1.HeatScore, m0.HeatScore)
	}
}

func TestAgentMemoryUpdateTrigger_ColumnScopedAndMigratesLegacy(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Replace with legacy unscoped trigger and verify EnsureAgentMemorySchema upgrades it.
	if _, err := db.Conn().Exec(`
DROP TRIGGER IF EXISTS xbot_ltm_au;
CREATE TRIGGER xbot_ltm_au AFTER UPDATE ON xbot_long_term_memories BEGIN
    INSERT INTO xbot_long_term_memories_fts(xbot_long_term_memories_fts, rowid, content, keywords, tags, search_text)
    VALUES('delete', old.id, old.content, old.keywords, old.tags, old.search_text);
    INSERT INTO xbot_long_term_memories_fts(rowid, content, keywords, tags, search_text)
    VALUES (new.id, new.content, new.keywords, new.tags, new.search_text);
END;`); err != nil {
		t.Fatal(err)
	}

	svc := NewAgentMemoryService(db)
	if err := svc.EnsureAgentMemorySchema(context.Background()); err != nil {
		t.Fatalf("EnsureAgentMemorySchema: %v", err)
	}

	var trigSQL string
	if err := db.Conn().QueryRow(`SELECT sql FROM sqlite_master WHERE type='trigger' AND name='xbot_ltm_au'`).Scan(&trigSQL); err != nil {
		t.Fatalf("query trigger sql: %v", err)
	}
	if !strings.Contains(strings.ToUpper(trigSQL), "UPDATE OF CONTENT, KEYWORDS, TAGS, SEARCH_TEXT") {
		t.Fatalf("expected column-scoped xbot_ltm_au trigger, got: %s", trigSQL)
	}
}
