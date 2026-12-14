package serverapp

import (
	"testing"

	"xbot/agent"
	"xbot/channel/web"
	"xbot/config"
	"xbot/llm"
	"xbot/storage"
)

func TestWebLineageForkPromoteRewindSwitchAndTombstone(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XBOT_HOME", dir)

	ag, err := agent.New(agent.Config{
		LLM:            &llm.MockLLM{},
		Model:          "default-model",
		WorkDir:        dir,
		DBPath:         dir + "/xbot.db",
		XbotHome:       dir,
		SandboxMode:    "none",
		MemoryProvider: "flat",
	})
	if err != nil {
		t.Fatalf("new agent: %v", err)
	}
	defer func() { _ = ag.Close() }()

	cfg := &config.Config{}
	cb := buildWebCallbacks(cfg, ag, nil)
	store := ag.MultiSession().Store()
	sender := "web-1"

	// Create main chat session with 2 turns.
	mainChat, err := cb.ChatCreate(sender, "Main Session", "", "")
	if err != nil {
		t.Fatalf("ChatCreate: %v", err)
	}
	sess, err := ag.MultiSession().GetOrCreateSession("web", mainChat)
	if err != nil {
		t.Fatalf("GetOrCreateSession: %v", err)
	}
	u1 := llm.NewUserMessage("Turn 1 prompt")
	u1.TurnID = 1
	if _, err := sess.AppendMessage(u1); err != nil {
		t.Fatalf("append u1: %v", err)
	}
	a1 := llm.NewAssistantMessage("Turn 1 answer")
	a1.TurnID = 1
	if _, err := sess.AppendMessage(a1); err != nil {
		t.Fatalf("append a1: %v", err)
	}
	u2 := llm.NewUserMessage("Turn 2 prompt")
	u2.TurnID = 2
	u2ID, err := sess.AppendMessage(u2)
	if err != nil {
		t.Fatalf("append u2: %v", err)
	}
	a2 := llm.NewAssistantMessage("Turn 2 answer")
	a2.TurnID = 2
	if _, err := sess.AppendMessage(a2); err != nil {
		t.Fatalf("append a2: %v", err)
	}

	// 1. Fork a hidden Side Question ("mode: side").
	sideResp, err := cb.ChatForkWithOptions(sender, web.ChatForkRequest{
		SourceChannel: "web",
		SourceChatID:  mainChat,
		Label:         "Quick Check",
		Mode:          storage.ForkKindSide,
	})
	if err != nil {
		t.Fatalf("ChatForkWithOptions side: %v", err)
	}
	if sideResp.ForkTurnID != 2 || sideResp.ChatID == "" {
		t.Fatalf("unexpected sideResp: %+v", sideResp)
	}

	// Sidebar list MUST hide side session while retaining main session.
	catRes, err := cb.SessionsCatalogList(sender, web.SessionSelector{Channel: "web", ChatID: mainChat}, web.SessionsListRequest{Limit: 50})
	if err != nil {
		t.Fatalf("SessionsCatalogList: %v", err)
	}
	for _, s := range catRes.Sessions {
		if s.ChatID == sideResp.ChatID {
			t.Fatalf("side session %s leaked into sidebar catalog list", sideResp.ChatID)
		}
	}

	// Lineage endpoint MUST surface the side session and HistorySnapshot MUST carry horizon fields.
	linResp, err := cb.ChatLineage(sender, web.SessionSelector{Channel: "web", ChatID: mainChat})
	if err != nil {
		t.Fatalf("ChatLineage: %v", err)
	}
	if len(linResp.SideSessions) != 1 || linResp.SideSessions[0].ChatID != sideResp.ChatID {
		t.Fatalf("expected 1 side session in lineage, got %+v", linResp.SideSessions)
	}
	sideHist, err := cb.HistorySnapshot(sender, web.SessionSelector{Channel: "web", ChatID: sideResp.ChatID}, 50, 0)
	if err != nil {
		t.Fatalf("HistorySnapshot side: %v", err)
	}
	if sideHist.ForkUpToHistoryID != sideResp.ForkUpToHistoryID || sideHist.ParentChatID != mainChat {
		t.Fatalf("unexpected side HistorySnapshot lineage metadata: %+v", sideHist)
	}

	// 2. Promote side session -> visible in sidebar!
	if err := cb.ChatPromote(sender, "web", sideResp.ChatID, "Promoted Fork"); err != nil {
		t.Fatalf("ChatPromote: %v", err)
	}
	catRes2, err := cb.SessionsCatalogList(sender, web.SessionSelector{Channel: "web", ChatID: mainChat}, web.SessionsListRequest{Limit: 50})
	if err != nil {
		t.Fatalf("SessionsCatalogList post-promote: %v", err)
	}
	foundPromoted := false
	for _, s := range catRes2.Sessions {
		if s.ChatID == sideResp.ChatID {
			foundPromoted = true
			if s.ParentChatID != mainChat || s.ForkTurnID != 2 || s.Label != "Promoted Fork" {
				t.Fatalf("promoted row missing lineage metadata: %+v", s.UserChatWithPreview)
			}
		}
	}
	if !foundPromoted {
		t.Fatalf("promoted session did not appear in sidebar catalog list")
	}

	// 3. Rewind main session to before Turn 2 -> branch_points[1] has 2 rewind siblings; side/promoted fork stays intact!
	if _, err := cb.RewindHistory(sender, web.SessionSelector{Channel: "web", ChatID: mainChat}, u2ID); err != nil {
		t.Fatalf("RewindHistory: %v", err)
	}
	// A rewound main session must NEVER report itself as its own parent in HistorySnapshot.
	rewoundHist, err := cb.HistorySnapshot(sender, web.SessionSelector{Channel: "web", ChatID: mainChat}, 50, 0)
	if err != nil {
		t.Fatalf("HistorySnapshot rewound main: %v", err)
	}
	if rewoundHist.ParentChatID != "" {
		t.Fatalf("rewound session reported self/external parent %q, want empty", rewoundHist.ParentChatID)
	}
	linAfterRewind, err := cb.ChatLineage(sender, web.SessionSelector{Channel: "web", ChatID: mainChat})
	if err != nil {
		t.Fatalf("ChatLineage after rewind: %v", err)
	}
	bp := linAfterRewind.BranchPoints[1]
	if len(bp.RewindSiblings) != 2 {
		t.Fatalf("expected 2 rewind siblings at Turn 1, got %+v", bp)
	}

	var archTarget int64
	for _, sib := range bp.RewindSiblings {
		if !sib.Active {
			archTarget = sib.TenantID
			break
		}
	}
	if err := cb.ChatSwitchBranch(sender, web.SessionSelector{Channel: "web", ChatID: mainChat}, archTarget); err != nil {
		t.Fatalf("ChatSwitchBranch: %v", err)
	}
	// After switching back to the pre-rewind archive, HistorySnapshot must still never claim self as parent.
	switchedHist, err := cb.HistorySnapshot(sender, web.SessionSelector{Channel: "web", ChatID: mainChat}, 50, 0)
	if err != nil {
		t.Fatalf("HistorySnapshot switched main: %v", err)
	}
	if switchedHist.ParentChatID != "" {
		t.Fatalf("switched rewind branch reported parent %q, want empty", switchedHist.ParentChatID)
	}
	restoredHist, err := cb.HistorySnapshot(sender, web.SessionSelector{Channel: "web", ChatID: mainChat}, 50, 0)
	if err != nil {
		t.Fatalf("HistorySnapshot restored: %v", err)
	}
	if len(restoredHist.Messages) != 4 {
		t.Fatalf("expected 4 messages after switching back to archive, got %d", len(restoredHist.Messages))
	}

	// 4. Deleting mainChat soft-tombstones it (promoted fork stays readable via store!).
	if err := cb.ChatDelete(sender, "web", mainChat); err != nil {
		t.Fatalf("ChatDelete main: %v", err)
	}
	promotedMsgs, err := cb.HistorySnapshot(sender, web.SessionSelector{Channel: "web", ChatID: sideResp.ChatID}, 50, 0)
	if err != nil || len(promotedMsgs.Messages) != 4 {
		t.Fatalf("promoted fork failed to read after parent deleted: len=%d err=%v", len(promotedMsgs.Messages), err)
	}
	_ = store
}

func TestWebLineageDivergenceDigestSnapshotRenamePromoteDelete(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XBOT_HOME", dir)

	ag, err := agent.New(agent.Config{
		LLM:            &llm.MockLLM{},
		Model:          "default-model",
		WorkDir:        dir,
		DBPath:         dir + "/xbot.db",
		XbotHome:       dir,
		SandboxMode:    "none",
		MemoryProvider: "flat",
	})
	if err != nil {
		t.Fatalf("new agent: %v", err)
	}
	defer func() { _ = ag.Close() }()

	cfg := &config.Config{}
	cb := buildWebCallbacks(cfg, ag, nil)
	sender := "web-1"

	mainChat, err := cb.ChatCreate(sender, "Main", "", "")
	if err != nil {
		t.Fatalf("ChatCreate: %v", err)
	}
	otherChat, err := cb.ChatCreate(sender, "Unrelated", "", "")
	if err != nil {
		t.Fatalf("ChatCreate other: %v", err)
	}
	otherSess, _ := ag.MultiSession().GetOrCreateSession("web", otherChat)

	sess, err := ag.MultiSession().GetOrCreateSession("web", mainChat)
	if err != nil {
		t.Fatalf("GetOrCreateSession: %v", err)
	}
	appendPair := func(turn uint64, u, a string) int64 {
		um := llm.NewUserMessage(u)
		um.TurnID = turn
		uid, uErr := sess.AppendMessage(um)
		if uErr != nil {
			t.Fatalf("append user: %v", uErr)
		}
		if a != "" {
			am := llm.NewAssistantMessage(a)
			am.TurnID = turn
			if _, aErr := sess.AppendMessage(am); aErr != nil {
				t.Fatalf("append assistant: %v", aErr)
			}
		}
		return uid
	}

	appendPair(1, "Shared Q1", "Shared A1")
	u2A := appendPair(2, "你好", "方案 A 的独特回复")

	// Rewind turn 2 and send the EXACT SAME prompt "你好" with a different reply + 1 more turn!
	if _, err := cb.RewindHistory(sender, web.SessionSelector{Channel: "web", ChatID: mainChat}, u2A); err != nil {
		t.Fatalf("RewindHistory: %v", err)
	}
	appendPair(2, "你好", "方案 B 的独特回复")
	appendPair(3, "继续深入方案 B", "方案 B 第二轮")

	lin, err := cb.ChatLineage(sender, web.SessionSelector{Channel: "web", ChatID: mainChat})
	if err != nil {
		t.Fatalf("ChatLineage: %v", err)
	}
	bp := lin.BranchPoints[1]
	if len(bp.RewindSiblings) != 2 {
		t.Fatalf("expected 2 rewind siblings at turn 1, got %+v", bp.RewindSiblings)
	}
	var archSib, curSib web.RewindSibling
	for _, s := range bp.RewindSiblings {
		if s.Active {
			curSib = s
		} else {
			archSib = s
		}
	}
	if archSib.FirstUserText != "你好" || archSib.FirstAssistantText != "方案 A 的独特回复" || archSib.OwnTurnCount != 1 || !archSib.HasReply {
		t.Fatalf("unexpected archive sibling digest: %+v", archSib)
	}
	if curSib.FirstUserText != "你好" || curSib.FirstAssistantText != "方案 B 的独特回复" || curSib.OwnTurnCount != 2 || !curSib.HasReply {
		t.Fatalf("unexpected current sibling digest: %+v", curSib)
	}

	// 1. Read-only snapshot history (Option A): must read archived branch A without mutating mainChat.
	snap, err := cb.HistorySnapshotForTenant(sender, web.SessionSelector{Channel: "web", ChatID: mainChat}, archSib.TenantID, 50, 0)
	if err != nil {
		t.Fatalf("HistorySnapshotForTenant: %v", err)
	}
	if len(snap.Messages) != 4 || snap.Messages[3].Content != "方案 A 的独特回复" {
		t.Fatalf("snapshot history mismatch: len=%d msgs=%+v", len(snap.Messages), snap.Messages)
	}
	// Cross-lineage tenant isolation: unrelated session tenant MUST be rejected.
	if _, err := cb.HistorySnapshotForTenant(sender, web.SessionSelector{Channel: "web", ChatID: mainChat}, otherSess.TenantID(), 50, 0); err == nil {
		t.Fatalf("expected error requesting snapshot of unrelated tenant %d", otherSess.TenantID())
	}

	// 2. Rename archived branch -> visible in lineage custom_label, NEVER leaked into sidebar catalog!
	if err := cb.ChatRenameBranch(sender, web.SessionSelector{Channel: "web", ChatID: mainChat}, archSib.TenantID, "我的方案 A"); err != nil {
		t.Fatalf("ChatRenameBranch: %v", err)
	}
	lin2, _ := cb.ChatLineage(sender, web.SessionSelector{Channel: "web", ChatID: mainChat})
	foundRenamed := false
	for _, s := range lin2.BranchPoints[1].RewindSiblings {
		if s.TenantID == archSib.TenantID && s.CustomLabel == "我的方案 A" && s.Label == "我的方案 A" {
			foundRenamed = true
		}
	}
	if !foundRenamed {
		t.Fatalf("renamed archive not reflected in lineage: %+v", lin2.BranchPoints[1].RewindSiblings)
	}
	catRes, _ := cb.SessionsCatalogList(sender, web.SessionSelector{Channel: "web", ChatID: mainChat}, web.SessionsListRequest{Limit: 50})
	for _, item := range catRes.Sessions {
		if item.ChatID == archSib.ChatID {
			t.Fatalf("renamed rewind archive %s leaked into sidebar catalog!", archSib.ChatID)
		}
	}

	// 3. Promote archived branch to a standalone fork -> appears in sidebar & retains branch A history!
	promoted, err := cb.ChatPromoteBranch(sender, web.SessionSelector{Channel: "web", ChatID: mainChat}, archSib.TenantID, "独立方案 A")
	if err != nil || promoted.ChatID == "" {
		t.Fatalf("ChatPromoteBranch: resp=%+v err=%v", promoted, err)
	}
	promotedHist, err := cb.HistorySnapshot(sender, web.SessionSelector{Channel: "web", ChatID: promoted.ChatID}, 50, 0)
	if err != nil || len(promotedHist.Messages) != 4 || promotedHist.Messages[3].Content != "方案 A 的独特回复" {
		t.Fatalf("promoted fork history mismatch: len=%d err=%v", len(promotedHist.Messages), err)
	}

	// 4. Delete an unreferenced second archive cleanly (create one by rewinding turn 3).
	u3ID := int64(0)
	curHist, _ := cb.HistorySnapshot(sender, web.SessionSelector{Channel: "web", ChatID: mainChat}, 50, 0)
	for _, m := range curHist.Messages {
		if m.Role == "user" && m.Content == "继续深入方案 B" {
			u3ID = m.ID
		}
	}
	if _, err := cb.RewindHistory(sender, web.SessionSelector{Channel: "web", ChatID: mainChat}, u3ID); err != nil {
		t.Fatalf("RewindHistory turn 3: %v", err)
	}
	lin3, _ := cb.ChatLineage(sender, web.SessionSelector{Channel: "web", ChatID: mainChat})
	var delTarget int64
	for _, n := range lin3.Nodes {
		if n.Visibility == storage.VisibilityRewindArchived && n.TenantID != archSib.TenantID {
			delTarget = n.TenantID
			break
		}
	}
	if delTarget == 0 {
		t.Fatalf("expected second rewind archive to delete, got nodes=%+v", lin3.Nodes)
	}
	if err := cb.ChatDeleteBranch(sender, web.SessionSelector{Channel: "web", ChatID: mainChat}, delTarget); err != nil {
		t.Fatalf("ChatDeleteBranch: %v", err)
	}
	lin4, _ := cb.ChatLineage(sender, web.SessionSelector{Channel: "web", ChatID: mainChat})
	for _, n := range lin4.Nodes {
		if n.TenantID == delTarget {
			t.Fatalf("deleted archive %d still present in ChatLineage", delTarget)
		}
	}
}
