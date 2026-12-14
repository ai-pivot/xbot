package sqlite

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestBackgroundTaskStore_PersistencePaginationAndRestartClaim(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	store := NewBackgroundTaskServiceFromDB(db)

	base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		status := "done"
		finished := base.Add(time.Duration(i)*time.Second + 500*time.Millisecond).Format(BgTaskTimeLayout)
		notified := 1
		if i == 4 {
			status = "running"
			finished = ""
		}
		err := store.UpsertBackgroundTask(BackgroundTaskRecord{
			ID:            fmt.Sprintf("t-%02d", i),
			Kind:          "shell",
			Channel:       "web",
			ChatID:        "web-1",
			SenderID:      "user-1",
			Command:       fmt.Sprintf("echo %d", i),
			Status:        status,
			ExitCode:      0,
			OutputPreview: fmt.Sprintf("line %d", i),
			OutputTail:    fmt.Sprintf("line %d", i),
			LogPath:       fmt.Sprintf("/tmp/t-%02d.log", i),
			LogBytes:      int64(i + 1),
			NotifiedAgent: notified,
			StartedAt:     base.Add(time.Duration(i) * time.Second).Format(BgTaskTimeLayout),
			FinishedAt:    finished,
		})
		if err != nil {
			t.Fatalf("Upsert t-%02d: %v", i, err)
		}
	}

	// Cursor pagination: 4 history items, page size 2.
	p1, err := store.ListBackgroundTasks(BackgroundTaskListQuery{
		Channel: "web",
		ChatID:  "web-1",
		Limit:   2,
	})
	if err != nil {
		t.Fatalf("List page 1: %v", err)
	}
	if len(p1.Running) != 1 || p1.Running[0].ID != "t-04" {
		t.Fatalf("page 1 running = %+v, want [t-04]", p1.Running)
	}
	if p1.TotalHistory != 4 || !p1.HasMore || len(p1.History) != 2 {
		t.Fatalf("page 1 mismatch: total=%d hasMore=%v len=%d", p1.TotalHistory, p1.HasMore, len(p1.History))
	}
	if p1.History[0].ID != "t-03" || p1.History[1].ID != "t-02" {
		t.Fatalf("page 1 order = [%s, %s], want [t-03, t-02]", p1.History[0].ID, p1.History[1].ID)
	}

	// Cursor from p1.NextCursor
	cursorTS, cursorID := "", ""
	for i := 0; i < len(p1.NextCursor); i++ {
		if p1.NextCursor[i] == '|' {
			cursorTS = p1.NextCursor[:i]
			cursorID = p1.NextCursor[i+1:]
			break
		}
	}
	p2, err := store.ListBackgroundTasks(BackgroundTaskListQuery{
		Channel:         "web",
		ChatID:          "web-1",
		Limit:           2,
		CursorStartedAt: cursorTS,
		CursorID:        cursorID,
	})
	if err != nil {
		t.Fatalf("List page 2: %v", err)
	}
	if p2.HasMore || len(p2.History) != 2 {
		t.Fatalf("page 2 mismatch: hasMore=%v len=%d", p2.HasMore, len(p2.History))
	}
	if p2.History[0].ID != "t-01" || p2.History[1].ID != "t-00" {
		t.Fatalf("page 2 order = [%s, %s], want [t-01, t-00]", p2.History[0].ID, p2.History[1].ID)
	}

	// Simulated server restart: mark all running -> interrupted.
	interrupted, err := store.MarkAllRunningTasksInterrupted(base.Add(time.Minute).Format(BgTaskTimeLayout), "server restarted")
	if err != nil {
		t.Fatalf("MarkAllRunningTasksInterrupted: %v", err)
	}
	if len(interrupted) != 1 || interrupted[0].ID != "t-04" || interrupted[0].Status != "interrupted" {
		t.Fatalf("interrupted = %+v, want [t-04 interrupted]", interrupted)
	}

	// ClaimInterruptedTaskNotices must deliver t-04 once and become empty on second claim.
	claimed, err := store.ClaimInterruptedTaskNotices("web", "web-1")
	if err != nil {
		t.Fatalf("ClaimInterruptedTaskNotices: %v", err)
	}
	if len(claimed) != 1 || claimed[0].ID != "t-04" {
		t.Fatalf("claimed = %+v, want [t-04]", claimed)
	}
	claimedAgain, err := store.ClaimInterruptedTaskNotices("web", "web-1")
	if err != nil {
		t.Fatalf("second ClaimInterruptedTaskNotices: %v", err)
	}
	if len(claimedAgain) != 0 {
		t.Fatalf("expected atomic single claim, got %+v", claimedAgain)
	}
}

func TestLLMFileStore_RoundTripAndExpiry(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	store := NewLLMFileServiceFromDB(db)

	now := int64(1700000000)
	if err := store.PutLLMFileHandle(LLMFileHandle{
		Provider:       "google",
		SubscriptionID: "sub-1",
		SHA256:         "abc123",
		FileID:         "files/abc",
		FileURI:        "https://generativelanguage.googleapis.com/v1beta/files/abc",
		MIMEType:       "video/mp4",
		SizeBytes:      1024,
		ExpiresAt:      now + 3600,
	}); err != nil {
		t.Fatalf("PutLLMFileHandle: %v", err)
	}
	got, err := store.GetLLMFileHandle("google", "sub-1", "abc123", now+100)
	if err != nil || got == nil || got.FileURI == "" {
		t.Fatalf("GetLLMFileHandle active = (%+v, %v)", got, err)
	}
	expired, err := store.GetLLMFileHandle("google", "sub-1", "abc123", now+3600)
	if err != nil || expired != nil {
		t.Fatalf("GetLLMFileHandle expired = (%+v, %v), want nil", expired, err)
	}
}

func TestInteractiveAgents_ListSessionAgentsPage_IncludesGrandchildrenAndPaginates(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	svc := NewInteractiveAgentServiceFromDB(db)

	recs := []InteractiveAgentRecord{
		{AgentKey: "agent:web:web-1/r1:m", ParentChannel: "web", ParentChatID: "web-1", RoleName: "r1", Instance: "m", Status: InteractiveAgentRunning},
		{AgentKey: "agent:web:web-1/r1:m/g1:m", ParentChannel: "web", ParentChatID: "web-1/r1:m", RoleName: "g1", Instance: "m", Status: InteractiveAgentIdle},
		{AgentKey: "agent:web:web-1/r2:m", ParentChannel: "web", ParentChatID: "web-1", RoleName: "r2", Instance: "m", Status: InteractiveAgentUnloaded},
		// Must NOT leak into web-1 even though prefix shares "web-1":
		{AgentKey: "agent:web:web-10/other:m", ParentChannel: "web", ParentChatID: "web-10", RoleName: "other", Instance: "m", Status: InteractiveAgentRunning},
	}
	for _, r := range recs {
		if err := svc.Upsert(r); err != nil {
			t.Fatalf("Upsert %s: %v", r.AgentKey, err)
		}
	}

	page, err := svc.ListSessionAgentsPage(SessionAgentsQuery{
		ParentChannel:   "web",
		ParentChatID:    "web-1",
		IncludeUnloaded: false,
		Limit:           1,
	})
	if err != nil {
		t.Fatalf("ListSessionAgentsPage: %v", err)
	}
	if page.ActiveCount != 1 || page.ActiveItems[0].AgentKey != "agent:web:web-1/r1:m" {
		t.Fatalf("active = %+v", page.ActiveItems)
	}
	if page.TotalCount != 2 || page.TotalHistory != 1 || !page.HasMore || len(page.Items) != 1 {
		t.Fatalf("page counts mismatch: %+v", page)
	}

	withUnloaded, err := svc.ListSessionAgentsPage(SessionAgentsQuery{
		ParentChannel:   "web",
		ParentChatID:    "web-1",
		StatusFilter:    "history",
		IncludeUnloaded: true,
		Limit:           10,
	})
	if err != nil {
		t.Fatalf("ListSessionAgentsPage with unloaded: %v", err)
	}
	if withUnloaded.TotalHistory != 2 || len(withUnloaded.Items) != 2 {
		t.Fatalf("expected 2 history items (grandchild idle + unloaded), got %+v", withUnloaded.Items)
	}
}

func TestSchema_MigrationV82ToV83(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v82.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := db.Conn().Exec(`
		DROP TABLE background_tasks;
		DROP TABLE llm_file_handles;
		UPDATE schema_version SET version = 82;
	`); err != nil {
		t.Fatalf("downgrade to v82: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen migrate v82->v83: %v", err)
	}
	defer func() { _ = db2.Close() }()

	var version int
	if err := db2.Conn().QueryRow("SELECT version FROM schema_version LIMIT 1").Scan(&version); err != nil {
		t.Fatalf("read version: %v", err)
	}
	if version < 83 {
		t.Fatalf("version = %d, want >= 83", version)
	}
	for _, tbl := range []string{"background_tasks", "llm_file_handles"} {
		ok, err := tableExists(db2.Conn(), tbl)
		if err != nil || !ok {
			t.Fatalf("table %s missing after migration (err=%v)", tbl, err)
		}
	}
}
