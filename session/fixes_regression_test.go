package session

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestDestroySession_ConcurrentGetOrCreate_NoTOCTOU(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "mt_toctou.db")
	mt, err := NewMultiTenant(dbPath, WithMemoryProvider("none"))
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	sess, err := mt.GetOrCreateSession("web", "chat_race")
	if err != nil {
		t.Fatalf("GetOrCreateSession: %v", err)
	}
	tid := sess.TenantID()

	mt.mu.Lock()
	mt.toolIndexFingerprints[tid] = "fp1"
	mt.toolIndexPrevNames[tid] = map[string]bool{"tool_a": true}
	mt.mu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				_ = mt.DestroySession("web", "chat_race")
			} else {
				_, _ = mt.GetOrCreateSession("web", "chat_race")
			}
		}(i)
	}
	wg.Wait()

	// Final destroy must clean up tool index tracking maps.
	if err := mt.DestroySession("web", "chat_race"); err != nil {
		t.Fatalf("final DestroySession: %v", err)
	}
	mt.mu.RLock()
	_, hasFP := mt.toolIndexFingerprints[tid]
	_, hasNames := mt.toolIndexPrevNames[tid]
	mt.mu.RUnlock()
	if hasFP || hasNames {
		t.Fatalf("toolIndex maps leaked after DestroySession: hasFP=%v hasNames=%v", hasFP, hasNames)
	}
}

func TestCleanupInactiveResources_CleansIdleMCPsBeforeSessionEvict(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "mt_mcp_idle.db")
	mt, err := NewMultiTenant(dbPath, WithMemoryProvider("none"))
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	mt.mcpInactivityTimeout = 20 * time.Millisecond
	mt.sessionCacheTimeout = time.Hour

	sess, err := mt.GetOrCreateSession("web", "chat_idle_mcp")
	if err != nil {
		t.Fatalf("GetOrCreateSession: %v", err)
	}
	sess.mu.Lock()
	sess.lastActive = time.Now().Add(-time.Minute) // > 20ms, < 1h
	sess.mu.Unlock()

	mt.cleanupInactiveResources()

	// Session must remain cached (not yet past sessionCacheTimeout).
	if _, ok := mt.GetSession("web", "chat_idle_mcp"); !ok {
		t.Fatal("session should remain cached while under sessionCacheTimeout")
	}

	// Now push past sessionCacheTimeout and verify eviction clears toolIndex maps.
	tid := sess.TenantID()
	mt.mu.Lock()
	mt.toolIndexFingerprints[tid] = "fp_evict"
	mt.toolIndexPrevNames[tid] = map[string]bool{"t": true}
	mt.mu.Unlock()

	sess.mu.Lock()
	sess.lastActive = time.Now().Add(-2 * time.Hour)
	sess.mu.Unlock()

	mt.cleanupInactiveResources()

	if _, ok := mt.GetSession("web", "chat_idle_mcp"); ok {
		t.Fatal("session past sessionCacheTimeout should be evicted")
	}
	mt.mu.RLock()
	_, hasFP := mt.toolIndexFingerprints[tid]
	_, hasNames := mt.toolIndexPrevNames[tid]
	mt.mu.RUnlock()
	if hasFP || hasNames {
		t.Fatalf("eviction leaked toolIndex maps: hasFP=%v hasNames=%v", hasFP, hasNames)
	}
}

func TestReadOnlyOperationsDoNotCreateGhostTenant(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "mt_no_ghost.db")
	mt, err := NewMultiTenant(dbPath, WithMemoryProvider("none"))
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	ctx := context.Background()
	if err := mt.ClearMemory(ctx, "web", "ghost_clear", "session", "u1"); err != nil {
		t.Fatalf("ClearMemory on missing tenant should succeed as no-op, got: %v", err)
	}
	stats := mt.GetMemoryStats(ctx, "web", "ghost_stats", "u1")
	if len(stats) != 0 {
		t.Fatalf("expected empty stats for missing tenant, got %v", stats)
	}
	if _, _, err := mt.RewindHistory("web", "ghost_rewind", 1); err == nil {
		t.Fatal("RewindHistory on missing tenant should return error")
	}

	for _, chatID := range []string{"ghost_clear", "ghost_stats", "ghost_rewind"} {
		tid, err := mt.Store().Tenant().GetTenantIDByChannelChatID("web", chatID)
		if err != nil {
			t.Fatalf("GetTenantIDByChannelChatID(%s): %v", chatID, err)
		}
		if tid != 0 {
			t.Fatalf("operation created ghost tenant %d for web:%s", tid, chatID)
		}
	}
}
