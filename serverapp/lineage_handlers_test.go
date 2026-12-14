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
