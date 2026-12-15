package sqlite

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"xbot/protocol"
)

func TestInteractionService_AskLifecycle(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "xbot.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	svc := NewInteractionService(db, filepath.Join(dir, "artifacts"))
	created, err := svc.CreateAsk(protocol.AskCard{
		Channel:  "web",
		ChatID:   "web-4",
		Title:    "Schema Cleanup",
		Prompt:   "Delete legacy rows?",
		Mode:     "single",
		Severity: "warning",
		Options: []protocol.AskOption{
			{ID: "del", Label: "Delete all", Recommended: true},
			{ID: "keep", Label: "Keep archive"},
		},
	})
	if err != nil {
		t.Fatalf("CreateAsk: %v", err)
	}
	if created.Status != "pending" || created.ID == "" {
		t.Fatalf("unexpected ask card: %+v", created)
	}

	cnt, err := svc.CountPendingAsks("web", "web-4")
	if err != nil || cnt != 1 {
		t.Fatalf("CountPendingAsks = %d, %v; want 1", cnt, err)
	}
	globalCnt, err := svc.CountPendingAsks("", "")
	if err != nil || globalCnt != 1 {
		t.Fatalf("global CountPendingAsks = %d, %v; want 1", globalCnt, err)
	}

	resolved, err := svc.RespondAsk(created.ID, protocol.AskAnswer{
		SelectedIDs: []string{"del"},
		Action:      "confirm",
	})
	if err != nil {
		t.Fatalf("RespondAsk: %v", err)
	}
	if resolved.Status != "answered" || resolved.ResolvedAtNS == 0 {
		t.Fatalf("unexpected resolved card: %+v", resolved)
	}

	// Second respond must fail with ErrAskAlreadyResolved.
	if _, err := svc.RespondAsk(created.ID, protocol.AskAnswer{Action: "dismiss"}); !errors.Is(err, ErrAskAlreadyResolved) {
		t.Fatalf("second RespondAsk err = %v; want ErrAskAlreadyResolved", err)
	}
}

func TestInteractionService_MultiTypeArtifactsAndRevisions(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "xbot.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	svc := NewInteractionService(db, filepath.Join(dir, "artifacts"))

	// v1 Markdown
	v1, err := svc.UpsertArtifact(UpsertArtifactInput{
		Channel:         "web",
		ChatID:          "web-4",
		Slug:            "v6_plan",
		Title:           "v6 Architecture Plan",
		FileName:        "v6_plan.md",
		Content:         []byte("# Plan v1\nInitial draft"),
		RequestFeedback: true,
	})
	if err != nil {
		t.Fatalf("UpsertArtifact v1: %v", err)
	}
	if v1.Version != 1 || v1.Kind != "markdown" || v1.ReviewStatus != "waiting" {
		t.Fatalf("unexpected v1: %+v", v1)
	}

	// v2 overwrite archives v1
	v2, err := svc.UpsertArtifact(UpsertArtifactInput{
		Channel:         "web",
		ChatID:          "web-4",
		Slug:            "v6_plan",
		Title:           "v6 Architecture Plan",
		FileName:        "v6_plan.md",
		Content:         []byte("# Plan v2\nUpdated draft"),
		RequestFeedback: true,
	})
	if err != nil {
		t.Fatalf("UpsertArtifact v2: %v", err)
	}
	if v2.ID != v1.ID || v2.Version != 2 {
		t.Fatalf("expected same ID and version 2, got %+v", v2)
	}

	revs, err := svc.ListArtifactRevisions(v2.ID)
	if err != nil || len(revs) != 2 {
		t.Fatalf("ListArtifactRevisions = %d, %v; want 2", len(revs), err)
	}

	p1, _, err := svc.ResolveArtifactDiskPath(v2.ID, 1)
	if err != nil {
		t.Fatalf("ResolveArtifactDiskPath v1: %v", err)
	}
	b1, err := os.ReadFile(p1)
	if err != nil || string(b1) != "# Plan v1\nInitial draft" {
		t.Fatalf("v1 disk content = %q, err=%v", string(b1), err)
	}
	p2, _, err := svc.ResolveArtifactDiskPath(v2.ID, 2)
	if err != nil {
		t.Fatalf("ResolveArtifactDiskPath v2: %v", err)
	}
	b2, err := os.ReadFile(p2)
	if err != nil || string(b2) != "# Plan v2\nUpdated draft" {
		t.Fatalf("v2 disk content = %q, err=%v", string(b2), err)
	}

	// SourcePath copy for an image artifact
	srcImg := filepath.Join(dir, "chart.png")
	pngHeader := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0}
	if err := os.WriteFile(srcImg, pngHeader, 0o644); err != nil {
		t.Fatalf("write src img: %v", err)
	}
	imgArt, err := svc.UpsertArtifact(UpsertArtifactInput{
		Channel:    "web",
		ChatID:     "web-4",
		Title:      "Latency Chart",
		SourcePath: srcImg,
	})
	if err != nil {
		t.Fatalf("UpsertArtifact image: %v", err)
	}
	if imgArt.Kind != "image" || imgArt.MimeType != "image/png" {
		t.Fatalf("unexpected image classification: %+v", imgArt)
	}

	// Path traversal guard
	if _, err := svc.safeJoinRoot("../../etc/passwd"); !errors.Is(err, ErrInvalidArtifact) {
		t.Fatalf("expected ErrInvalidArtifact for path traversal, got %v", err)
	}

	// Same basename in different subdirs gets distinct slugs + auto-extracted Markdown H1 titles
	duchaDir := filepath.Join(dir, "ducha")
	menxiaDir := filepath.Join(dir, "menxia")
	_ = os.MkdirAll(duchaDir, 0o755)
	_ = os.MkdirAll(menxiaDir, 0o755)
	_ = os.WriteFile(filepath.Join(duchaDir, "2026-12-15.md"), []byte("# 都察院 2026-12-15\n内容 A"), 0o644)
	_ = os.WriteFile(filepath.Join(menxiaDir, "2026-12-15.md"), []byte("# 门下省 2026-12-15\n内容 B"), 0o644)

	a1, err := svc.UpsertArtifact(UpsertArtifactInput{
		Channel:    "web",
		ChatID:     "web-4",
		SourcePath: filepath.Join(duchaDir, "2026-12-15.md"),
	})
	if err != nil {
		t.Fatalf("UpsertArtifact ducha: %v", err)
	}
	a2, err := svc.UpsertArtifact(UpsertArtifactInput{
		Channel:    "web",
		ChatID:     "web-4",
		SourcePath: filepath.Join(menxiaDir, "2026-12-15.md"),
	})
	if err != nil {
		t.Fatalf("UpsertArtifact menxia: %v", err)
	}
	if a1.ID == a2.ID || a1.Slug == a2.Slug {
		t.Fatalf("different subdirs with same basename collided: a1=%+v a2=%+v", a1, a2)
	}
	if a1.Title != "都察院 2026-12-15" || a2.Title != "门下省 2026-12-15" {
		t.Fatalf("expected H1 titles, got a1=%q a2=%q", a1.Title, a2.Title)
	}
}

func TestInteractionService_UnifiedReviewCommentsAndBatchSubmit(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "xbot.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	svc := NewInteractionService(db, filepath.Join(dir, "artifacts"))
	art, err := svc.UpsertArtifact(UpsertArtifactInput{
		Channel:  "web",
		ChatID:   "web-4",
		FileName: "plan.md",
		Content:  []byte("hello world"),
	})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}

	// Artifact comment
	c1, err := svc.CreateReviewComment(protocol.ReviewComment{
		Channel:       "web",
		ChatID:        "web-4",
		TargetType:    "artifact",
		TargetID:      art.ID,
		TargetVersion: 1,
		FilePath:      "plan.md",
		AnchorType:    "text_quote",
		Anchor:        json.RawMessage(`{"quote":"hello","start_offset":0,"end_offset":5}`),
		Body:          "Please clarify greeting",
	})
	if err != nil {
		t.Fatalf("CreateReviewComment artifact: %v", err)
	}

	// Code diff comment
	_, err = svc.CreateReviewComment(protocol.ReviewComment{
		Channel:       "web",
		ChatID:        "web-4",
		TargetType:    "code_diff",
		TargetID:      "turn:42:serverapp/api.go",
		TargetVersion: 42,
		FilePath:      "serverapp/api.go",
		AnchorType:    "line_range",
		Anchor:        json.RawMessage(`{"line_start":84,"line_end":86,"side":"new"}`),
		Body:          "Use atomic rename here",
	})
	if err != nil {
		t.Fatalf("CreateReviewComment code_diff: %v", err)
	}

	// Verify artifact draft_comment_count == 1
	gotArt, err := svc.GetArtifact(art.ID)
	if err != nil || gotArt.DraftCommentCount != 1 {
		t.Fatalf("DraftCommentCount = %d, err=%v; want 1", gotArt.DraftCommentCount, err)
	}

	// Batch submit artifact comments only
	batchID, submitted, err := svc.SubmitReviewComments("web", "web-4", "artifact", art.ID, nil)
	if err != nil || batchID == "" || len(submitted) != 1 || submitted[0].ID != c1.ID {
		t.Fatalf("SubmitReviewComments artifact: batch=%q len=%d err=%v", batchID, len(submitted), err)
	}

	// Code diff draft remains intact
	codeDrafts, err := svc.ListReviewComments("web", "web-4", "code_diff", "", "draft")
	if err != nil || len(codeDrafts) != 1 {
		t.Fatalf("code drafts = %d, err=%v; want 1", len(codeDrafts), err)
	}
}

func TestMigrateV83ToV84_CleansLegacyStructuredOnly(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "xbot.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	// Create a synthetic per-session DB with both normal and legacy structured rows,
	// roll schema_version back to 83, then re-run migrateV83ToV84.
	sessRel := "sessions/web/test.db"
	sessFull := filepath.Join(dir, sessRel)
	if err := os.MkdirAll(filepath.Dir(sessFull), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	sdb, err := OpenSessionDB(sessFull)
	if err != nil {
		t.Fatalf("OpenSessionDB: %v", err)
	}
	_, err = sdb.Conn().Exec(`
		INSERT INTO session_messages (tenant_id, role, content, display_only, record_type, created_at, turn_id, chat_id, kind)
		VALUES
		  (1, 'user', 'normal user msg', 0, 'message', '2026-12-14T00:00:00Z', 1, 'web-4', 'text'),
		  (1, 'assistant', 'legacy report', 0, 'message', '2026-12-14T00:00:01Z', 1, 'web-4', 'report'),
		  (1, 'assistant', 'legacy ask', 0, 'message', '2026-12-14T00:00:02Z', 1, 'web-4', 'ask_user')`)
	if err != nil {
		t.Fatalf("seed session_messages: %v", err)
	}
	_ = sdb.Close()

	_, err = db.Conn().Exec(`INSERT INTO tenants (id, channel, chat_id, db_path, migrated) VALUES (1, 'web', 'web-4', ?, 1)`, sessRel)
	if err != nil {
		t.Fatalf("insert tenant: %v", err)
	}
	_, err = db.Conn().Exec(`UPDATE schema_version SET version = 83`)
	if err != nil {
		t.Fatalf("downgrade version: %v", err)
	}
	if err := migrateV83ToV84(db); err != nil {
		t.Fatalf("migrateV83ToV84: %v", err)
	}
	_ = db.Close()

	sdb2, err := OpenSessionDB(sessFull)
	if err != nil {
		t.Fatalf("reopen session db: %v", err)
	}
	defer func() { _ = sdb2.Close() }()
	var remaining int
	if err := sdb2.Conn().QueryRow(`SELECT COUNT(*) FROM session_messages`).Scan(&remaining); err != nil {
		t.Fatalf("count remaining: %v", err)
	}
	if remaining != 1 {
		t.Fatalf("expected 1 normal message remaining after v84 cleanup, got %d", remaining)
	}
}
