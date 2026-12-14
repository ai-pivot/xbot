package serverapp

import (
	"testing"

	"xbot/agent"
	"xbot/channel/web"
)

func TestBuildSessionTree_MultiLevelSubAgentsIgnorePollutedWebRow(t *testing.T) {
	mains := []web.UserChatWithPreview{
		{ChatID: "web-4", Channel: "web", Label: "web-4", LastActive: "2026-12-14T03:00:00Z"},
		// Legacy polluted row in tenants/session_catalog that previously hijacked
		// depth-2 subagents as depth-1 children of a bogus top-level web session.
		{ChatID: "web-4/court.shoufu:main", Channel: "web", Label: "web-4/court.shoufu:main", LastActive: "2026-11-03T00:00:00Z"},
	}

	subagents := []web.UserChatWithPreview{
		// Depth-3 great-grandchild placed BEFORE its depth-2 parent to verify
		// topological sorting across flat root-prefixed interactive keys.
		{
			ChatID:        "web:web-4/court.worker:leaf-1",
			FullKey:       "web:web-4/court.worker:leaf-1",
			Channel:       "agent",
			ParentChannel: "agent",
			ParentChatID:  "web:web-4/court.hubu:morning-2026-12-14",
			Running:       true,
			LastActive:    "2026-12-14T03:03:00Z",
		},
		// Depth-2 grandchildren with flat root-prefixed map keys and explicit agent parent.
		{
			ChatID:        "web:web-4/court.hubu:morning-2026-12-14",
			FullKey:       "web:web-4/court.hubu:morning-2026-12-14",
			Channel:       "agent",
			ParentChannel: "agent",
			ParentChatID:  "web:web-4/court.shoufu:main",
			Running:       true,
			LastActive:    "2026-12-14T03:02:48Z",
		},
		{
			ChatID:        "web:web-4/court.gongbu:morning-2026-12-14",
			FullKey:       "web:web-4/court.gongbu:morning-2026-12-14",
			Channel:       "agent",
			ParentChannel: "agent",
			ParentChatID:  "web:web-4/court.shoufu:main",
			Running:       true,
			LastActive:    "2026-12-14T03:02:48Z",
		},
		// Depth-1 child.
		{
			ChatID:        "web:web-4/court.shoufu:main",
			FullKey:       "web:web-4/court.shoufu:main",
			Channel:       "agent",
			ParentChannel: "web",
			ParentChatID:  "web-4",
			Running:       true,
			LastActive:    "2026-12-14T03:01:38Z",
		},
	}

	tree := buildSessionTree(mains, subagents)
	if len(tree.OrphanSubAgents) != 0 {
		t.Fatalf("unexpected orphans: %#v", tree.OrphanSubAgents)
	}
	if len(tree.Sessions) != 1 {
		t.Fatalf("expected exactly 1 root session (web-4), got %d: %#v", len(tree.Sessions), tree.Sessions)
	}
	root := tree.Sessions[0]
	if root.Channel != "web" || root.ChatID != "web-4" {
		t.Fatalf("unexpected root: (%s, %s)", root.Channel, root.ChatID)
	}
	if len(root.Children) != 1 {
		t.Fatalf("expected exactly 1 depth-1 child under web-4, got %d: %#v", len(root.Children), root.Children)
	}
	shoufu := root.Children[0]
	if shoufu.ChatID != "web:web-4/court.shoufu:main" || shoufu.Synthetic {
		t.Fatalf("unexpected depth-1 child: %#v", shoufu)
	}
	if len(shoufu.Children) != 2 {
		t.Fatalf("expected 2 depth-2 children under court.shoufu/main, got %d: %#v", len(shoufu.Children), shoufu.Children)
	}
	var hubu *web.UserChatWithPreview
	for i := range shoufu.Children {
		if shoufu.Children[i].ChatID == "web:web-4/court.hubu:morning-2026-12-14" {
			hubu = &shoufu.Children[i]
		}
	}
	if hubu == nil || hubu.Synthetic {
		t.Fatalf("expected real depth-2 hubu child, got %#v", shoufu.Children)
	}
	if len(hubu.Children) != 1 || hubu.Children[0].ChatID != "web:web-4/court.worker:leaf-1" {
		t.Fatalf("expected depth-3 leaf under hubu, got %#v", hubu.Children)
	}
}

func TestSubAgentRowFromInteractiveSession_NormalizesLegacyPollutedWebParent(t *testing.T) {
	row := subAgentRowFromInteractiveSession("web", agent.InteractiveSessionInfo{
		ChatID:        "web-4",
		Key:           "web:web-4/court.hubu:morning-2026-12-14",
		ParentChannel: "web",
		ParentChatID:  "web-4/court.shoufu:main",
		Role:          "court.hubu",
		Instance:      "morning-2026-12-14",
		Running:       true,
	})
	if row.ParentChannel != "agent" || row.ParentChatID != "web:web-4/court.shoufu:main" {
		t.Fatalf("expected normalized agent parent, got (%q, %q)", row.ParentChannel, row.ParentChatID)
	}
	if canSynthesizeSessionTreeParent(web.UserChatWithPreview{ParentChannel: "web", ParentChatID: "web-4/court.shoufu:main"}) {
		t.Fatal("must never synthesize a web main parent from a subagent path")
	}
}

func TestBuildSessionTree_PrefixMismatchAgentKeyAttachesWithoutDuplicate(t *testing.T) {
	tree := buildSessionTree(
		[]web.UserChatWithPreview{{ChatID: "web-4", Channel: "web", Label: "web-4"}},
		[]web.UserChatWithPreview{
			{
				ChatID:        "agent:web:web-4/court.shoufu:main",
				FullKey:       "agent:web:web-4/court.shoufu:main",
				Channel:       "agent",
				ParentChannel: "web",
				ParentChatID:  "web-4",
				Running:       true,
			},
			{
				ChatID:        "web:web-4/court.hubu:morning-2026-12-14",
				FullKey:       "web:web-4/court.hubu:morning-2026-12-14",
				Channel:       "agent",
				ParentChannel: "agent",
				ParentChatID:  "web:web-4/court.shoufu:main",
				Running:       true,
			},
		},
	)
	if len(tree.OrphanSubAgents) != 0 || len(tree.Sessions) != 1 || len(tree.Sessions[0].Children) != 1 {
		t.Fatalf("expected single depth-1 child without synthetic duplicate, got %#v", tree)
	}
	shoufu := tree.Sessions[0].Children[0]
	if shoufu.Synthetic || len(shoufu.Children) != 1 || shoufu.Children[0].ChatID != "web:web-4/court.hubu:morning-2026-12-14" {
		t.Fatalf("expected depth-2 child attached to live prefixed depth-1 node, got %#v", shoufu)
	}
}
