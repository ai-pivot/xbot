package session

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xbot/llm"
	"xbot/storage"
	"xbot/storage/common"
	"xbot/storage/sqlite"
)

func mustAppendTurn(t *testing.T, s *TenantSession, turnID uint64, userText, assistantText string) (userID, asstID int64) {
	t.Helper()
	u := llm.NewUserMessage(userText)
	u.TurnID = turnID
	uid, err := s.AppendMessage(u)
	if err != nil {
		t.Fatalf("append user turn %d: %v", turnID, err)
	}
	_ = s.SaveContextTokens(int64(turnID * 100))
	if err := s.AppendIterationHistory(uid, turnID, sqlite.IterationRecord{
		MessageID: uid,
		TurnID:    turnID,
		Iteration: 1,
		Content:   assistantText,
		Model:     "test-model",
	}); err != nil {
		t.Fatalf("append iteration %d: %v", turnID, err)
	}
	a := llm.NewAssistantMessage(assistantText)
	a.TurnID = turnID
	aid, err := s.AppendMessage(a)
	if err != nil {
		t.Fatalf("append assistant turn %d: %v", turnID, err)
	}
	return uid, aid
}

func TestPointerForkZeroCopyAndIterationInheritanceAndCompress(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "xbot.db")
	mt, err := NewMultiTenant(dbPath)
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	parent, err := mt.GetOrCreateSession("web", "parent-1")
	if err != nil {
		t.Fatalf("GetOrCreateSession parent: %v", err)
	}
	mustAppendTurn(t, parent, 1, "Q1", "A1")
	mustAppendTurn(t, parent, 2, "Q2", "A2")

	// Pre-create fork chat row just like web CreateChat does.
	if _, err := mt.Store().Tenant().CreateChat("web", "u1", "Forked"); err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	lin, err := mt.PointerForkSession("web", "parent-1", "web", "fork-1", PointerForkOptions{Mode: "fork"})
	if err != nil {
		t.Fatalf("PointerForkSession: %v", err)
	}
	if lin.ParentTenantID != parent.TenantID() || lin.ForkTurnID != 2 || lin.Visibility != storage.VisibilityNormal {
		t.Fatalf("unexpected lineage: %+v", lin)
	}

	child, err := mt.GetOrCreateSession("web", "fork-1")
	if err != nil {
		t.Fatalf("GetOrCreateSession child: %v", err)
	}

	// Zero-copy check: child's raw leaf DB must have 0 rows!
	rawChild, err := mt.rawSessionStoreFor(child.TenantID())
	if err != nil {
		t.Fatalf("rawSessionStoreFor child: %v", err)
	}
	if seeder, ok := rawChild.(storage.HistorySequenceSeeder); ok {
		if rawMax, _ := seeder.MaxRawHistoryID(child.TenantID()); rawMax != 0 {
			t.Fatalf("expected 0 raw rows copied to child leaf DB, got maxID=%d", rawMax)
		}
	}

	// Child sees all 4 inherited messages and both inherited turn iterations.
	childMsgs, err := child.GetMessages()
	if err != nil {
		t.Fatalf("child GetMessages: %v", err)
	}
	if len(childMsgs) != 4 || childMsgs[0].Content != "Q1" || childMsgs[3].Content != "A2" {
		t.Fatalf("unexpected childMsgs: %+v", childMsgs)
	}
	iters, err := child.GetIterationHistoryByTurns([]uint64{1, 2})
	if err != nil {
		t.Fatalf("child GetIterationHistoryByTurns: %v", err)
	}
	if len(iters[1]) != 1 || len(iters[2]) != 1 || iters[2][0].Content != "A2" {
		t.Fatalf("unexpected inherited iterations: %+v", iters)
	}

	// MaxTurnID on child reflects parent turns cleanly so child Turn 3 is monotonic.
	maxTurn, err := child.GetMaxTurnID()
	if err != nil || maxTurn != 2 {
		t.Fatalf("child GetMaxTurnID = %d, err=%v, want 2", maxTurn, err)
	}
	uid3, _ := mustAppendTurn(t, child, 3, "Q3-child", "A3-child")
	if uid3 <= childMsgs[3].ID {
		t.Fatalf("child new message id %d collided with / <= inherited max %d", uid3, childMsgs[3].ID)
	}

	// Parent still sees only 4 messages (isolation).
	parentMsgs, _ := parent.GetMessages()
	if len(parentMsgs) != 4 {
		t.Fatalf("parent messages mutated after child write: len=%d", len(parentMsgs))
	}

	// Child appends a compress checkpoint; child Replay must return the compressed snapshot cleanly.
	summary := llm.NewUserMessage("[Compacted context] summary of Q1..Q2")
	snap := []llm.ChatMessage{summary, llm.NewUserMessage("Q3-child"), llm.NewAssistantMessage("A3-child")}
	snap[1].ID = uid3
	snap[2].ID = uid3 + 1
	if _, err := child.SessionService().AppendContextSnapshot(child.TenantID(), storage.HistoryRecordCompress, snap); err != nil {
		t.Fatalf("AppendContextSnapshot: %v", err)
	}
	child.invalidateHistoryCache()
	compressedMsgs, err := child.GetMessages()
	if err != nil {
		t.Fatalf("child GetMessages after compress: %v", err)
	}
	if len(compressedMsgs) != 3 || compressedMsgs[0].Content != "[Compacted context] summary of Q1..Q2" {
		t.Fatalf("unexpected compressedMsgs: %+v", compressedMsgs)
	}
}

func TestTreeRewindNonDestructiveAcrossForkSideAndRestart(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "xbot.db")
	mt, err := NewMultiTenant(dbPath)
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}

	parent, _ := mt.GetOrCreateSession("web", "main-chat")
	mustAppendTurn(t, parent, 1, "T1", "R1")
	t2UserID, _ := mustAppendTurn(t, parent, 2, "T2", "R2")
	mustAppendTurn(t, parent, 3, "T3", "R3")

	// Branch a normal fork and a hidden side question AFTER Turn 3.
	if _, err := mt.PointerForkSession("web", "main-chat", "web", "fork-after-t3", PointerForkOptions{Mode: "fork"}); err != nil {
		t.Fatalf("PointerForkSession fork: %v", err)
	}
	if _, err := mt.PointerForkSession("web", "main-chat", "web", "side-after-t3", PointerForkOptions{Mode: "side"}); err != nil {
		t.Fatalf("PointerForkSession side: %v", err)
	}

	// Write a question on side-after-t3.
	sideSess, _ := mt.GetOrCreateSession("web", "side-after-t3")
	mustAppendTurn(t, sideSess, 4, "BTW about T3?", "Side answer on T3")

	// Now REWIND parent back to before T2 (leaving only T1 in parent!).
	target, turnIdx, err := mt.RewindHistory("web", "main-chat", t2UserID)
	if err != nil {
		t.Fatalf("RewindHistory: %v", err)
	}
	if target.Content != "T2" || turnIdx != 2 {
		t.Fatalf("unexpected rewind result: target=%+v turnIdx=%d", target, turnIdx)
	}

	parentMsgs, err := parent.GetMessages()
	if err != nil {
		t.Fatalf("parent GetMessages post-rewind: %v", err)
	}
	if len(parentMsgs) != 2 || parentMsgs[0].Content != "T1" || parentMsgs[1].Content != "R1" {
		t.Fatalf("parent should have only Turn 1 after rewind, got: %+v", parentMsgs)
	}

	// Fork & Side must STILL retain full Turns 1..3 (+ Side's own Turn 4)!
	forkSess, _ := mt.GetOrCreateSession("web", "fork-after-t3")
	forkMsgs, err := forkSess.GetMessages()
	if err != nil || len(forkMsgs) != 6 {
		t.Fatalf("fork-after-t3 lost messages after parent rewind: len=%d err=%v", len(forkMsgs), err)
	}
	sideMsgs, err := sideSess.GetMessages()
	if err != nil || len(sideMsgs) != 8 {
		t.Fatalf("side-after-t3 lost messages after parent rewind: len=%d err=%v", len(sideMsgs), err)
	}

	// Simulate FULL SERVER RESTART (Close + Reopen NewMultiTenant).
	_ = mt.Close()
	mt2, err := NewMultiTenant(dbPath)
	if err != nil {
		t.Fatalf("reopen NewMultiTenant: %v", err)
	}
	defer func() { _ = mt2.Close() }()

	parent2, _ := mt2.GetOrCreateSession("web", "main-chat")
	p2Msgs, err := parent2.GetMessages()
	if err != nil || len(p2Msgs) != 2 {
		t.Fatalf("after restart parent len=%d err=%v, want 2", len(p2Msgs), err)
	}
	fork2, _ := mt2.GetOrCreateSession("web", "fork-after-t3")
	f2Msgs, err := fork2.GetMessages()
	if err != nil || len(f2Msgs) != 6 || f2Msgs[5].Content != "R3" {
		t.Fatalf("after restart fork2 len=%d err=%v", len(f2Msgs), err)
	}
	side2, _ := mt2.GetOrCreateSession("web", "side-after-t3")
	s2Msgs, err := side2.GetMessages()
	if err != nil || len(s2Msgs) != 8 || s2Msgs[7].Content != "Side answer on T3" {
		t.Fatalf("after restart side2 len=%d err=%v", len(s2Msgs), err)
	}

	// Verify parent can ALSO switch back to its pre-rewind archived branch cleanly!
	_, fam, _ := mt2.GetLineageChain("web", "main-chat")
	var archID int64
	for _, n := range fam {
		if n.Visibility == storage.VisibilityRewindArchived {
			archID = n.TenantID
			break
		}
	}
	if archID == 0 {
		t.Fatalf("expected rewind_archived node in family, got %+v", fam)
	}
	if err := mt2.SwitchRewindBranch("web", "main-chat", archID); err != nil {
		t.Fatalf("SwitchRewindBranch: %v", err)
	}
	restoredMsgs, err := parent2.GetMessages()
	if err != nil || len(restoredMsgs) != 6 || restoredMsgs[5].Content != "R3" {
		t.Fatalf("expected restored 6 msgs after switching branch, got len=%d err=%v", len(restoredMsgs), err)
	}
}

func TestInFlightParentBridgeAndTombstoneGC(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "xbot.db")
	mt, err := NewMultiTenant(dbPath)
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	parent, _ := mt.GetOrCreateSession("web", "busy-parent")
	mustAppendTurn(t, parent, 1, "T1", "R1")
	// Simulate in-flight turn: unanswered user message + dangling tool call assistant message.
	inFlightUser := llm.NewUserMessage("Run slow build")
	inFlightUser.TurnID = 2
	_, _ = parent.AppendMessage(inFlightUser)
	dangling := llm.ChatMessage{
		Role:   "assistant",
		TurnID: 2,
		ToolCalls: []llm.ToolCall{{
			ID: "tc-live", Name: "bash", Arguments: `{"command":"sleep 60"}`,
		}},
	}
	_, _ = parent.AppendMessage(dangling)

	if _, err := mt.PointerForkSession("web", "busy-parent", "web", "side-live", PointerForkOptions{Mode: "side"}); err != nil {
		t.Fatalf("PointerForkSession: %v", err)
	}
	side, _ := mt.GetOrCreateSession("web", "side-live")
	sideQ := llm.NewUserMessage("Quick side question?")
	sideQ.TurnID = 3
	_, _ = side.AppendMessage(sideQ)

	msgs, err := side.GetMessages()
	if err != nil {
		t.Fatalf("side GetMessages: %v", err)
	}
	// Must have: T1(user), R1(asst), Run slow build(user), synthetic bridge(asst), Quick side question?(user)
	if len(msgs) != 5 {
		t.Fatalf("expected 5 sanitized/bridged messages, got %d: %+v", len(msgs), msgs)
	}
	for i := 1; i < len(msgs); i++ {
		if msgs[i-1].Role == "user" && msgs[i].Role == "user" {
			t.Fatalf("consecutive user messages at %d -> %d", i-1, i)
		}
		if len(msgs[i-1].ToolCalls) > 0 && msgs[i].Role != "tool" {
			t.Fatalf("dangling tool_calls remained at index %d", i-1)
		}
	}

	// Capture parent's DB file path before deleting parent.
	parentDBInfo, err := mt.Store().Tenant().GetTenantDBInfo(parent.TenantID())
	if err != nil || parentDBInfo.DBPath == "" {
		t.Fatalf("GetTenantDBInfo parent: %+v err=%v", parentDBInfo, err)
	}
	parentDBAbs := filepath.Join(dir, parentDBInfo.DBPath)
	sideDBInfo, _ := mt.Store().Tenant().GetTenantDBInfo(side.TenantID())
	sideDBAbs := filepath.Join(dir, sideDBInfo.DBPath)

	// Delete parent while side child still exists -> parent becomes tombstone, DB stays intact!
	if err := mt.DeleteOrTombstoneSession("web", "busy-parent"); err != nil {
		t.Fatalf("DeleteOrTombstoneSession parent: %v", err)
	}
	if _, statErr := os.Stat(parentDBAbs); os.IsNotExist(statErr) {
		t.Fatalf("parent DB file was prematurely deleted while child still exists")
	}

	// Parent must be hidden from SessionCatalog & ListTenants.
	if cat := mt.Store().SessionCatalog(); cat != nil {
		res, _ := cat.List(storage.SessionCatalogListQuery{Unlimited: true})
		for _, item := range res.Items {
			if item.ChatID == "busy-parent" || item.ChatID == "side-live" {
				t.Fatalf("hidden/tombstone chat leaked into catalog list: %+v", item)
			}
		}
	}
	// Child still reads full parent history after parent was soft-deleted!
	sideMsgsAfter, err := side.GetMessages()
	if err != nil || len(sideMsgsAfter) != 5 {
		t.Fatalf("child failed to read after parent tombstone: len=%d err=%v", len(sideMsgsAfter), err)
	}

	// Delete the last child -> both child DB AND tombstone parent DB must be garbage collected!
	if err := mt.DeleteOrTombstoneSession("web", "side-live"); err != nil {
		t.Fatalf("DeleteOrTombstoneSession child: %v", err)
	}
	if _, statErr := os.Stat(sideDBAbs); !os.IsNotExist(statErr) {
		t.Fatalf("side DB file still exists after child delete: %s", sideDBAbs)
	}
	if _, statErr := os.Stat(parentDBAbs); !os.IsNotExist(statErr) {
		t.Fatalf("tombstone parent DB file was NOT GC'd after last child deleted: %s", parentDBAbs)
	}
	_ = context.Background()
}

func TestLineageBoundedQueries_RewindOutlineWindowAndReplay(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "xbot.db")
	mt, err := NewMultiTenant(dbPath)
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	mainSess, err := mt.GetOrCreateSession("web", "bounded-main")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	u1, _ := mustAppendTurn(t, mainSess, 1, "turn-1", "ans-1")
	_, _ = mustAppendTurn(t, mainSess, 2, "turn-2", "ans-2")
	_, _ = mustAppendTurn(t, mainSess, 3, "turn-3", "ans-3")
	_, _ = mustAppendTurn(t, mainSess, 4, "turn-4", "ans-4")
	u5, _ := mustAppendTurn(t, mainSess, 5, "turn-5-dropped", "ans-5-dropped")
	_, _ = mustAppendTurn(t, mainSess, 6, "turn-6-dropped", "ans-6-dropped")

	// Rewind at turn 5 (archives turns 1..6 into rewind_archived, points leaf to turn 4).
	if _, _, err := mt.RewindHistory("web", "bounded-main", u5); err != nil {
		t.Fatalf("RewindHistory: %v", err)
	}
	// Continue with a new turn 5 on the rewound branch.
	_, a5New := mustAppendTurn(t, mainSess, 5, "turn-5-new", "ans-5-new")

	tid := mainSess.TenantID()
	svc, err := mt.SessionServiceFor(tid)
	if err != nil {
		t.Fatalf("SessionServiceFor: %v", err)
	}

	// 1. Bounded Replay must include turns 1..4 + turn 5-new (10 messages), NOT dropped turns.
	rep, err := svc.Replay(tid)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if len(rep.Messages) != 10 {
		t.Fatalf("Replay len = %d, want 10", len(rep.Messages))
	}
	if rep.Messages[len(rep.Messages)-1].Content != "ans-5-new" {
		t.Fatalf("Replay last message = %q, want ans-5-new", rep.Messages[len(rep.Messages)-1].Content)
	}

	// 2. Bounded Display Window must stitch leaf + ancestor with exact total=10.
	disp, total, err := svc.GetHistoryBeforeForDisplay(tid, 0, 4)
	if err != nil {
		t.Fatalf("GetHistoryBeforeForDisplay: %v", err)
	}
	if total != 10 || len(disp) < 4 {
		t.Fatalf("GetHistoryBeforeForDisplay: len=%d total=%d, want len>=4 total=10", len(disp), total)
	}

	// 3. Turn outline across lineage segments (was previously missing on rewound sessions!).
	type outlineReader interface {
		GetTurnOutlineBefore(tenantID int64, beforeID int64, limit int) ([]common.TurnOutlineEntry, int, bool, error)
	}
	or, ok := svc.(outlineReader)
	if !ok {
		t.Fatalf("lineageSessionStore must implement GetTurnOutlineBefore")
	}
	entries, outlineTotal, hasMore, err := or.GetTurnOutlineBefore(tid, 0, 10)
	if err != nil {
		t.Fatalf("GetTurnOutlineBefore: %v", err)
	}
	if outlineTotal != 5 || len(entries) != 5 || hasMore {
		t.Fatalf("outline = len %d total %d hasMore %v, want 5/5/false", len(entries), outlineTotal, hasMore)
	}
	if entries[0].Seq != 1 || entries[0].UserText != "turn-1" || entries[4].Seq != 5 || entries[4].UserText != "turn-5-new" {
		t.Fatalf("unexpected outline entries: %#v", entries)
	}

	// Paged outline into ancestor segment.
	older, olderTotal, olderHasMore, err := or.GetTurnOutlineBefore(tid, entries[3].DBID, 2)
	if err != nil {
		t.Fatalf("GetTurnOutlineBefore(paged): %v", err)
	}
	if olderTotal != 5 || len(older) != 2 || !olderHasMore || older[0].Seq != 2 || older[1].Seq != 3 {
		t.Fatalf("paged outline = len %d total %d hasMore %v entries=%#v", len(older), olderTotal, olderHasMore, older)
	}

	// 4. ResolveDisplayWindowBoundAfter across lineage segments (for side jump rail).
	type boundResolver interface {
		ResolveDisplayWindowBoundAfter(tenantID int64, targetDBID int64, targetTurnID uint64, afterCount int) (int64, bool, error)
	}
	br, ok := svc.(boundResolver)
	if !ok {
		t.Fatalf("lineageSessionStore must implement ResolveDisplayWindowBoundAfter")
	}
	boundID, hasNewer, err := br.ResolveDisplayWindowBoundAfter(tid, u1, 1, 2)
	if err != nil || !hasNewer || boundID <= u1 {
		t.Fatalf("ResolveDisplayWindowBoundAfter(u1) = (%d, %v, %v), want bound>%d hasNewer=true", boundID, hasNewer, err, u1)
	}

	// 5. MaxStitchedHistoryID in O(segments).
	type maxReader interface {
		MaxStitchedHistoryID(tenantID int64) (int64, error)
	}
	mr, ok := svc.(maxReader)
	if !ok {
		t.Fatalf("lineageSessionStore must implement MaxStitchedHistoryID")
	}
	maxID, err := mr.MaxStitchedHistoryID(tid)
	if err != nil || maxID != a5New {
		t.Fatalf("MaxStitchedHistoryID = (%d, %v), want %d", maxID, err, a5New)
	}
}

func TestApplyInFlightParentGuard_PreservesStructuredAssistantAndTrimsBoundaryOnly(t *testing.T) {
	msgs := []llm.ChatMessage{
		{ID: 1, Role: "user", Content: "Step 1", TurnID: 1},
		// Structured multi-iteration assistant message: empty top-level content, rich Detail.
		// Must NEVER be stripped by boundary guard (old llm.SanitizeMessages stripped these!).
		{ID: 2, Role: "assistant", Content: "", Detail: `{"iterations":[{"content":"done"}]}`, TurnID: 1},
		{ID: 3, Role: "user", Content: "Run long command", TurnID: 2},
		// Dangling in-flight tool call right at the inherited boundary.
		{ID: 4, Role: "assistant", Content: "", TurnID: 2, ToolCalls: []llm.ToolCall{{ID: "tc-99", Name: "bash", Arguments: `{}`}}},
		// Child branch's own message after inheritedMaxID=4.
		{ID: 5, Role: "user", Content: "Side question", TurnID: 3},
	}
	got := applyInFlightParentGuard(msgs, 4)
	if len(got) != 5 {
		t.Fatalf("got %d msgs, want 5: %+v", len(got), got)
	}
	if got[1].ID != 2 || got[1].Role != "assistant" || got[1].Detail == "" {
		t.Fatalf("structured assistant row at idx 1 was stripped or mutated: %+v", got[1])
	}
	if got[2].ID != 3 || got[2].Role != "user" {
		t.Fatalf("expected user row 3 at idx 2, got %+v", got[2])
	}
	if got[3].Role != "assistant" || len(got[3].ToolCalls) != 0 {
		t.Fatalf("expected synthetic assistant bridge at idx 3 without tool calls, got %+v", got[3])
	}
	if got[4].ID != 5 || got[4].Role != "user" {
		t.Fatalf("expected leaf user row 5 at idx 4, got %+v", got[4])
	}
}

func TestSwitchRewindBranch_DistinctRoundTripPreservesSplitTurnAndNoDupes(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "xbot.db")
	mt, err := NewMultiTenant(dbPath)
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	sess, err := mt.GetOrCreateSession("web", "branch-rt")
	if err != nil {
		t.Fatalf("GetOrCreateSession: %v", err)
	}
	mustAppendTurn(t, sess, 1, "shared-1", "shared-r1")
	u2A, _ := mustAppendTurn(t, sess, 2, "branch-A-q", "branch-A-ans")

	// Rewind turn 2 -> archives branch A, then send branch B.
	if _, _, err := mt.RewindHistory("web", "branch-rt", u2A); err != nil {
		t.Fatalf("RewindHistory: %v", err)
	}
	mustAppendTurn(t, sess, 2, "branch-B-q", "branch-B-ans")

	_, fam1, err := mt.GetLineageChain("web", "branch-rt")
	if err != nil {
		t.Fatalf("GetLineageChain: %v", err)
	}
	var archA int64
	for _, n := range fam1 {
		if n.Visibility == storage.VisibilityRewindArchived {
			archA = n.TenantID
			if n.ForkTurnID != 1 {
				t.Fatalf("archived root ForkTurnID = %d, want 1", n.ForkTurnID)
			}
		}
	}
	if archA == 0 {
		t.Fatalf("missing archive A in family %+v", fam1)
	}

	// Switch to branch A -> archives branch B, loads branch A content, preserves ForkTurnID=1.
	if err := mt.SwitchRewindBranch("web", "branch-rt", archA); err != nil {
		t.Fatalf("SwitchRewindBranch(A): %v", err)
	}
	msgsA, err := sess.GetMessages()
	if err != nil || len(msgsA) != 4 || msgsA[3].Content != "branch-A-ans" {
		t.Fatalf("after switch to A: len=%d last=%q err=%v", len(msgsA), func() string {
			if len(msgsA) > 0 {
				return msgsA[len(msgsA)-1].Content
			}
			return ""
		}(), err)
	}
	curAfterA, fam2, _ := mt.GetLineageChain("web", "branch-rt")
	if curAfterA.ForkTurnID != 1 {
		t.Fatalf("after switch to A ForkTurnID = %d, want 1", curAfterA.ForkTurnID)
	}
	var archB int64
	archCount2 := 0
	for _, n := range fam2 {
		if n.Visibility == storage.VisibilityRewindArchived {
			archCount2++
			if n.TenantID != archA {
				archB = n.TenantID
			}
		}
	}
	if archB == 0 || archCount2 != 2 {
		t.Fatalf("expected exactly 2 archives (A and B), got count=%d fam=%+v", archCount2, fam2)
	}

	// Switch back to branch B -> must NOT create a 3rd archive, must restore branch-B-ans!
	if err := mt.SwitchRewindBranch("web", "branch-rt", archB); err != nil {
		t.Fatalf("SwitchRewindBranch(B): %v", err)
	}
	msgsB, err := sess.GetMessages()
	if err != nil || len(msgsB) != 4 || msgsB[3].Content != "branch-B-ans" {
		t.Fatalf("after switch to B: len=%d err=%v msgs=%+v", len(msgsB), err, msgsB)
	}
	curAfterB, fam3, _ := mt.GetLineageChain("web", "branch-rt")
	if curAfterB.ForkTurnID != 1 {
		t.Fatalf("after switch to B ForkTurnID = %d, want 1", curAfterB.ForkTurnID)
	}
	archCount3 := 0
	for _, n := range fam3 {
		if n.Visibility == storage.VisibilityRewindArchived {
			archCount3++
		}
	}
	if archCount3 != 2 {
		t.Fatalf("switching unmodified branch created duplicate archive: count=%d, want 2", archCount3)
	}
}

func TestLineageCompressSnapshotRetainingInheritedMessages(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "xbot.db")
	mt, err := NewMultiTenant(dbPath)
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}

	parent, err := mt.GetOrCreateSession("web", "comp-parent")
	if err != nil {
		t.Fatalf("GetOrCreateSession parent: %v", err)
	}
	mustAppendTurn(t, parent, 1, "Q1", "A1")
	u2ID, a2ID := mustAppendTurn(t, parent, 2, "Q2-inherited", "A2-inherited")
	u3ID, _ := mustAppendTurn(t, parent, 3, "Q3-rewound", "A3-rewound")

	// Non-destructive rewind to turn 3 creates a pointer-branched leaf inheriting Q1..A2.
	if _, _, err := mt.RewindHistory("web", "comp-parent", u3ID); err != nil {
		t.Fatalf("RewindHistory: %v", err)
	}
	child, err := mt.GetOrCreateSession("web", "comp-parent")
	if err != nil {
		t.Fatalf("GetOrCreateSession child: %v", err)
	}
	u3ChildID, a3ChildID := mustAppendTurn(t, child, 3, "Q3-leaf", "A3-leaf")

	// Simulate Compaction v3 short-tail expansion keeping inherited Q2/A2 + leaf Q3/A3.
	summary := llm.NewUserMessage("[Compacted context]\n\n# Session Handoff\nsummary of Q1")
	continuation := llm.NewUserMessage("[Continuation] resume from handoff")
	q2 := llm.NewUserMessage("Q2-inherited")
	q2.ID = u2ID
	a2 := llm.NewAssistantMessage("A2-inherited")
	a2.ID = a2ID
	q3 := llm.NewUserMessage("Q3-leaf")
	q3.ID = u3ChildID
	a3 := llm.NewAssistantMessage("A3-leaf")
	a3.ID = a3ChildID

	snap := []llm.ChatMessage{summary, continuation, q2, a2, q3, a3}
	compID, err := child.AppendContextSnapshotAt(storage.HistoryRecordCompress, 3, 1, snap)
	if err != nil {
		t.Fatalf("AppendContextSnapshotAt retaining inherited IDs (%d, %d) failed: %v", u2ID, a2ID, err)
	}
	if compID <= a3ChildID {
		t.Fatalf("compress record ID = %d, want > %d", compID, a3ChildID)
	}

	// Negative check: inactive/bogus history_id must still be rejected.
	bad := llm.NewUserMessage("bogus")
	bad.ID = 9999999
	if _, err := child.AppendContextSnapshotAt(storage.HistoryRecordCompress, 3, 2, []llm.ChatMessage{summary, bad}); err == nil {
		t.Fatal("expected inactive history_id 9999999 to be rejected")
	}

	got, err := child.GetMessages()
	if err != nil {
		t.Fatalf("child GetMessages after compress: %v", err)
	}
	if len(got) != 6 || got[0].Content != summary.Content || got[2].ID != u2ID || got[3].ID != a2ID || got[5].ID != a3ChildID {
		t.Fatalf("unexpected compressed messages: len=%d msgs=%+v", len(got), got)
	}

	// Append turn 4 and compress a SECOND time still retaining inherited A2 + leaf turn 4.
	u4ID, a4ID := mustAppendTurn(t, child, 4, "Q4-leaf", "A4-leaf")
	q4 := llm.NewUserMessage("Q4-leaf")
	q4.ID = u4ID
	a4 := llm.NewAssistantMessage("A4-leaf")
	a4.ID = a4ID
	summary2 := llm.NewUserMessage("[Compacted context]\n\n# Session Handoff #2")
	if _, err := child.AppendContextSnapshotAt(storage.HistoryRecordCompress, 4, 1, []llm.ChatMessage{summary2, a2, q4, a4}); err != nil {
		t.Fatalf("second AppendContextSnapshotAt retaining inherited ID %d failed: %v", a2ID, err)
	}

	// Reopen DB (simulate restart) and verify Replay + Display history integrity.
	_ = mt.Close()
	mt2, err := NewMultiTenant(dbPath)
	if err != nil {
		t.Fatalf("reopen NewMultiTenant: %v", err)
	}
	defer func() { _ = mt2.Close() }()

	reloaded, err := mt2.GetOrCreateSession("web", "comp-parent")
	if err != nil {
		t.Fatalf("reopen GetOrCreateSession: %v", err)
	}
	reloadedMsgs, err := reloaded.GetMessages()
	if err != nil {
		t.Fatalf("reloaded GetMessages: %v", err)
	}
	if len(reloadedMsgs) != 4 || reloadedMsgs[0].Content != summary2.Content || reloadedMsgs[1].ID != a2ID || reloadedMsgs[3].ID != a4ID {
		t.Fatalf("unexpected reloaded messages after restart: len=%d msgs=%+v", len(reloadedMsgs), reloadedMsgs)
	}
	dispMsgs, _, err := reloaded.GetHistoryBeforeForDisplay(0, 50)
	if err != nil {
		t.Fatalf("reloaded GetHistoryBeforeForDisplay: %v", err)
	}
	q2Count := 0
	markerCount := 0
	for _, m := range dispMsgs {
		if m.Content == "Q2-inherited" {
			q2Count++
		}
		if strings.HasPrefix(m.Content, "[Compacted context]") {
			markerCount++
		}
	}
	if q2Count != 1 {
		t.Fatalf("display history duplicated or lost inherited Q2: count=%d", q2Count)
	}
	if markerCount != 2 {
		t.Fatalf("display history compaction markers = %d, want 2", markerCount)
	}
}

func TestLineageContextEditAndAskAnswerOnInheritedRows(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "xbot.db")
	mt, err := NewMultiTenant(dbPath)
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	parent, err := mt.GetOrCreateSession("web", "edit-parent")
	if err != nil {
		t.Fatalf("GetOrCreateSession parent: %v", err)
	}
	mustAppendTurn(t, parent, 1, "Q1-orig", "A1-orig")
	// Add a pending AskUser exchange on parent.
	askAssistant := llm.ChatMessage{
		Role:      "assistant",
		TurnID:    2,
		ToolCalls: []llm.ToolCall{{ID: "call-ask-1", Name: "AskUser", Arguments: `{"question":"pick"}`}},
	}
	askTool := llm.ChatMessage{
		Role:       "tool",
		ToolCallID: "call-ask-1",
		ToolName:   "AskUser",
		Content:    "waiting",
		TurnID:     2,
	}
	if _, _, err := parent.AppendMessagesAndAskQuestion([]llm.ChatMessage{
		llm.NewUserMessage("Q2-ask"), askAssistant, askTool,
	}, map[string]string{"question": "pick"}); err != nil {
		t.Fatalf("parent AppendMessagesAndAskQuestion: %v", err)
	}

	// Fork child while AskUser is pending on parent.
	if _, err := mt.PointerForkSession("web", "edit-parent", "web", "edit-child", PointerForkOptions{Mode: "fork"}); err != nil {
		t.Fatalf("PointerForkSession: %v", err)
	}
	child, err := mt.GetOrCreateSession("web", "edit-child")
	if err != nil {
		t.Fatalf("GetOrCreateSession child: %v", err)
	}

	// 1. Edit inherited Q1 on child via UpdateMessageContentNonDisplayOnly (writes context_edit referencing parent ID).
	if err := child.SessionService().UpdateMessageContentNonDisplayOnly(child.TenantID(), 0, "Q1-edited-on-child"); err != nil {
		t.Fatalf("UpdateMessageContentNonDisplayOnly on inherited row failed: %v", err)
	}
	child.invalidateHistoryCache()
	childMsgs, err := child.GetMessages()
	if err != nil || len(childMsgs) == 0 || childMsgs[0].Content != "Q1-edited-on-child" {
		t.Fatalf("child edited inherited row mismatch: err=%v msgs=%+v", err, childMsgs)
	}
	// Parent must remain untouched.
	parentMsgs, _ := parent.GetMessages()
	if len(parentMsgs) == 0 || parentMsgs[0].Content != "Q1-orig" {
		t.Fatalf("parent mutated by child edit: %+v", parentMsgs)
	}

	// 2. Answer inherited pending AskUser on child.
	ansMsg := llm.NewUserMessage("choice A")
	ansMsg.TurnID = 3
	if _, err := child.AppendAskAnswerWithUserMessage("choice A", ansMsg); err != nil {
		t.Fatalf("child AppendAskAnswerWithUserMessage on inherited AskUser failed: %v", err)
	}
	childReplay, err := child.Replay()
	if err != nil {
		t.Fatalf("child Replay after answer: %v", err)
	}
	if childReplay.PendingAskUser != nil {
		t.Fatalf("child PendingAskUser should be cleared, got %+v", childReplay.PendingAskUser)
	}
	// Parent's PendingAskUser must still be pending.
	parentReplay, err := parent.Replay()
	if err != nil || parentReplay.PendingAskUser == nil {
		t.Fatalf("parent PendingAskUser should still be pending: err=%v pending=%+v", err, parentReplay)
	}
}
