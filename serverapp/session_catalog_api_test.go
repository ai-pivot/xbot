package serverapp

import (
	"context"
	"strings"
	"testing"
	"time"

	"xbot/agent"
	"xbot/channel/web"
	"xbot/llm"
)

func TestSessionCatalogCallbacks_DeepSearchPeekListAndArchive(t *testing.T) {
	ag, callbacks := newSubAgentFixture(t)
	ms := ag.MultiSession()

	// Create 2 real sessions in different project directories, with multi-turn messages.
	chatAlpha, err := callbacks.ChatCreate("web-1", "Alpha Memory Pipeline", "", "")
	if err != nil {
		t.Fatalf("ChatCreate alpha: %v", err)
	}
	sessAlpha, err := ms.GetOrCreateSession("web", chatAlpha)
	if err != nil {
		t.Fatalf("GetOrCreateSession alpha: %v", err)
	}
	sessAlpha.SetCurrentDir("/projects/alpha")

	tBase := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	for _, msg := range []llm.ChatMessage{
		{Role: "user", Content: "初始化 alpha 项目的内存池结构", TurnID: 1, Timestamp: tBase},
		{Role: "assistant", Content: "已建立基础内存池框架。", TurnID: 1, Timestamp: tBase.Add(10 * time.Second)},
		{Role: "user", Content: "第二轮排查 quantum_flux_capacitor_42 在高并发下的抖动原因", TurnID: 2, Timestamp: tBase.Add(1 * time.Minute)},
		{Role: "assistant", Content: "定位到 quantum_flux_capacitor_42 的锁粒度过粗，改为分片锁后 P99 降到 0.4ms。", TurnID: 2, Timestamp: tBase.Add(70 * time.Second)},
		{Role: "user", Content: "最后总结一下上线检查单", TurnID: 3, Timestamp: tBase.Add(2 * time.Minute)},
		{Role: "assistant", Content: "上线检查单已全部就绪。", TurnID: 3, Timestamp: tBase.Add(130 * time.Second)},
	} {
		if err := sessAlpha.AddMessage(msg); err != nil {
			t.Fatalf("AddMessage alpha: %v", err)
		}
	}

	chatBeta, err := callbacks.ChatCreate("web-1", "Beta UI Theme", "", "")
	if err != nil {
		t.Fatalf("ChatCreate beta: %v", err)
	}
	sessBeta, err := ms.GetOrCreateSession("web", chatBeta)
	if err != nil {
		t.Fatalf("GetOrCreateSession beta: %v", err)
	}
	sessBeta.SetCurrentDir("/projects/beta")
	if err := sessBeta.AddMessage(llm.ChatMessage{
		Role:      "user",
		Content:   "设计 Porcelain Daylight 浅色主题配色",
		TurnID:    1,
		Timestamp: tBase.Add(5 * time.Minute),
	}); err != nil {
		t.Fatalf("AddMessage beta: %v", err)
	}

	// 1. Discriminative check: "quantum_flux_capacitor_42" only appears in Turn 2 (neither label, Turn 1 first_prompt, nor Turn 3 last_preview).
	// Shallow search (Deep=false) MUST return 0 hits; Deep=true MUST recall Turn 2 with snippet & turn_id=2!
	shallowRes, err := callbacks.SessionsCatalogSearch(context.Background(), "web-1", web.SessionsSearchRequest{
		Query: "quantum_flux_capacitor_42",
		Deep:  false,
	})
	if err != nil {
		t.Fatalf("SessionsCatalogSearch shallow: %v", err)
	}
	if len(shallowRes.Hits) != 0 {
		t.Fatalf("shallow search must not match middle-turn body text, got %+v", shallowRes.Hits)
	}

	deepRes, err := callbacks.SessionsCatalogSearch(context.Background(), "web-1", web.SessionsSearchRequest{
		Query: "quantum_flux_capacitor_42",
		Deep:  true,
	})
	if err != nil {
		t.Fatalf("SessionsCatalogSearch deep: %v", err)
	}
	if len(deepRes.Hits) != 1 {
		t.Fatalf("deep search hits = %d, want 1 (%+v)", len(deepRes.Hits), deepRes.Hits)
	}
	hit := deepRes.Hits[0]
	if hit.Session.ChatID != chatAlpha || hit.MatchedIn != "message" || hit.TurnID != 2 {
		t.Fatalf("unexpected deep hit metadata: %+v", hit)
	}
	if !strings.Contains(hit.Snippet, "quantum_flux_capacitor_42") {
		t.Fatalf("deep hit snippet missing matched term: %q", hit.Snippet)
	}

	// 2. Read-only Peek must return Turn 2 context WITHOUT mutating last_active_ns,
	// and peeking a non-existent chat_id must NOT materialize a phantom tenant!
	listBefore, err := callbacks.SessionsCatalogList("web-1", web.SessionSelector{Channel: "web", ChatID: chatBeta}, web.SessionsListRequest{Limit: 10})
	if err != nil {
		t.Fatalf("SessionsCatalogList before peek: %v", err)
	}
	var alphaNsBefore int64
	for _, s := range listBefore.Sessions {
		if s.ChatID == chatAlpha {
			alphaNsBefore = s.LastActiveNs
		}
	}

	peekRes, err := callbacks.SessionCatalogPeek(context.Background(), "web-1", web.SessionPeekRequest{
		Channel: "web",
		ChatID:  chatAlpha,
		TurnID:  2,
		Radius:  1,
	})
	if err != nil {
		t.Fatalf("SessionCatalogPeek: %v", err)
	}
	if len(peekRes.Messages) != 4 ||
		peekRes.Messages[0].TurnID != 1 || peekRes.Messages[0].Matched ||
		peekRes.Messages[1].TurnID != 2 || !peekRes.Messages[1].Matched ||
		peekRes.Messages[2].TurnID != 2 || !peekRes.Messages[2].Matched || !strings.Contains(peekRes.Messages[2].Content, "P99") ||
		peekRes.Messages[3].TurnID != 3 || peekRes.Messages[3].Matched {
		t.Fatalf("unexpected peek messages for Turn 2: %+v", peekRes.Messages)
	}

	listAfter, err := callbacks.SessionsCatalogList("web-1", web.SessionSelector{Channel: "web", ChatID: chatBeta}, web.SessionsListRequest{Limit: 10})
	if err != nil {
		t.Fatalf("SessionsCatalogList after peek: %v", err)
	}
	for _, s := range listAfter.Sessions {
		if s.ChatID == chatAlpha && s.LastActiveNs != alphaNsBefore {
			t.Fatalf("SessionCatalogPeek mutated LastActiveNs: before=%d after=%d", alphaNsBefore, s.LastActiveNs)
		}
	}

	if _, phantomErr := callbacks.SessionCatalogPeek(context.Background(), "web-1", web.SessionPeekRequest{
		Channel: "web",
		ChatID:  "chat_phantom_does_not_exist",
		TurnID:  1,
	}); phantomErr == nil {
		t.Fatalf("expected error peeking non-existent session")
	}
	if callbacks.SessionExists("web", "chat_phantom_does_not_exist") {
		t.Fatalf("SessionCatalogPeek materialized a phantom session!")
	}

	// 3. Live running session + Pinned session + Scoped SubAgent + WorkDir filter
	if err := callbacks.ChatSetPinned("web-1", "web", chatAlpha, true); err != nil {
		t.Fatalf("ChatSetPinned: %v", err)
	}
	subKey := "web:" + chatBeta + "/explore:live-1"
	insertAgentTenant(t, ag, subKey)
	cleanupSub := ag.RegisterInteractiveSessionForTest(agent.InteractiveSessionSeed{
		Key:       subKey,
		ParentKey: "web:" + chatBeta,
		Role:      "explore",
		Instance:  "live-1",
		Running:   true,
	})
	defer cleanupSub()

	fullList, err := callbacks.SessionsCatalogList("web-1", web.SessionSelector{Channel: "web", ChatID: chatBeta}, web.SessionsListRequest{Limit: 20})
	if err != nil {
		t.Fatalf("SessionsCatalogList full: %v", err)
	}
	if len(fullList.ActiveLive) != 1 || fullList.ActiveLive[0].ChatID != chatBeta || len(fullList.ActiveLive[0].Children) != 1 {
		t.Fatalf("expected chatBeta with running SubAgent in ActiveLive, got %+v", fullList.ActiveLive)
	}
	if len(fullList.Pinned) != 1 || fullList.Pinned[0].ChatID != chatAlpha {
		t.Fatalf("expected chatAlpha in Pinned, got %+v", fullList.Pinned)
	}

	alphaOnly, err := callbacks.SessionsCatalogList("web-1", web.SessionSelector{Channel: "web", ChatID: chatAlpha}, web.SessionsListRequest{
		Limit:   20,
		WorkDir: "/projects/alpha",
	})
	if err != nil {
		t.Fatalf("SessionsCatalogList filtered: %v", err)
	}
	if len(alphaOnly.ActiveLive) != 0 || len(alphaOnly.Pinned) != 1 || alphaOnly.Pinned[0].ChatID != chatAlpha {
		t.Fatalf("WorkDir filter failed: live=%+v pinned=%+v sessions=%+v", alphaOnly.ActiveLive, alphaOnly.Pinned, alphaOnly.Sessions)
	}

	// 4. Archive & ArchivedCount
	if err := callbacks.ChatSetArchived("web-1", "web", chatBeta, true); err != nil {
		t.Fatalf("ChatSetArchived: %v", err)
	}
	cleanupSub()
	afterArchive, err := callbacks.SessionsCatalogList("web-1", web.SessionSelector{Channel: "web", ChatID: chatAlpha}, web.SessionsListRequest{Limit: 20})
	if err != nil {
		t.Fatalf("SessionsCatalogList after archive: %v", err)
	}
	if afterArchive.ArchivedCount != 1 {
		t.Fatalf("ArchivedCount = %d, want 1", afterArchive.ArchivedCount)
	}
	for _, s := range afterArchive.Sessions {
		if s.ChatID == chatBeta {
			t.Fatalf("archived chatBeta must not appear in default unarchived stream")
		}
	}
}
