package agent

import (
	"context"
	"strings"
	"testing"

	"xbot/llm"
	"xbot/session"
)

func TestSplitRoleInstance(t *testing.T) {
	tests := []struct {
		in           string
		wantRole     string
		wantInstance string
		wantOK       bool
	}{
		{"explore:mem-1", "explore", "mem-1", true},
		{"explore/mem-1", "explore", "mem-1", true},
		{"explore", "", "", false},
		{"", "", "", false},
		{"role:", "", "", false},
		{":instance", "", "", false},
	}
	for _, tt := range tests {
		role, instance, ok := splitRoleInstance(tt.in)
		if role != tt.wantRole || instance != tt.wantInstance || ok != tt.wantOK {
			t.Errorf("splitRoleInstance(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tt.in, role, instance, ok, tt.wantRole, tt.wantInstance, tt.wantOK)
		}
	}
}

func TestCopyForkMessages(t *testing.T) {
	mt, err := session.NewMultiTenant(t.TempDir() + "/fork-copy.db")
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	src, _ := mt.GetOrCreateSession("web", "chat_src")
	dst, _ := mt.GetOrCreateSession("web", "chat_dst")

	// Seed source: user + assistant + a dangling tool_call (no tool result).
	if _, err := src.AppendMessage(llm.NewUserMessage("hello")); err != nil {
		t.Fatalf("AppendMessage hello: %v", err)
	}
	if _, err := src.AppendMessage(llm.NewAssistantMessage("hi")); err != nil {
		t.Fatalf("AppendMessage hi: %v", err)
	}
	// Dangling: assistant with tool_calls but no matching tool result.
	// SanitizeMessages must strip this (trailing unpaired tool_calls).
	if _, err := src.AppendMessage(llm.ChatMessage{
		Role:      "assistant",
		Content:   "",
		ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "Shell", Arguments: "{}"}},
	}); err != nil {
		t.Fatalf("AppendMessage dangling: %v", err)
	}

	copied, err := copyForkMessages(src, dst)
	if err != nil {
		t.Fatalf("copyForkMessages: %v", err)
	}

	// SanitizeMessages strips the dangling assistant → copied = [user, assistant].
	if len(copied) != 2 {
		t.Fatalf("copied %d messages, want 2 (dangling tool_call stripped)", len(copied))
	}
	if copied[0].Role != "user" || copied[0].Content != "hello" {
		t.Errorf("copied[0] = %q/%q, want user/hello", copied[0].Role, copied[0].Content)
	}
	if copied[1].Role != "assistant" || copied[1].Content != "hi" {
		t.Errorf("copied[1] = %q/%q, want assistant/hi", copied[1].Role, copied[1].Content)
	}

	// IDs must be reset (DB re-assigns in destination).
	for _, m := range copied {
		if m.ID != 0 {
			t.Errorf("copied message ID = %d, want 0 (reset for destination)", m.ID)
		}
	}

	// Destination session must have the copied messages.
	dstMsgs, _ := dst.GetMessages()
	if len(dstMsgs) != 2 {
		t.Fatalf("dst GetMessages = %d, want 2", len(dstMsgs))
	}
}

func TestForkContextNote(t *testing.T) {
	note := forkContextNote("web:chat_abc", 42)
	if !strings.Contains(note, "web:chat_abc") {
		t.Errorf("note should contain source label %q", "web:chat_abc")
	}
	if !strings.Contains(note, "42") {
		t.Errorf("note should contain message count 42")
	}
	if !strings.Contains(note, "Inherited Context") {
		t.Errorf("note should contain 'Inherited Context' section header")
	}
	if !strings.Contains(note, "identity") {
		t.Errorf("note should mention identity (anti-confusion contract)")
	}
}

func TestForkSessionMessages(t *testing.T) {
	mt, err := session.NewMultiTenant(t.TempDir() + "/fork-session.db")
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	a := &Agent{multiSession: mt}

	src, err := mt.GetOrCreateSession("web", "chat_src")
	if err != nil {
		t.Fatalf("GetOrCreateSession src: %v", err)
	}
	if _, err := src.AppendMessage(llm.NewUserMessage("original question")); err != nil {
		t.Fatalf("AppendMessage question: %v", err)
	}
	if _, err := src.AppendMessage(llm.NewAssistantMessage("original answer")); err != nil {
		t.Fatalf("AppendMessage answer: %v", err)
	}

	err = a.ForkSessionMessages("web", "chat_src", "web", "chat_dst")
	if err != nil {
		t.Fatalf("ForkSessionMessages: %v", err)
	}

	dst, _ := mt.GetOrCreateSession("web", "chat_dst")
	msgs, _ := dst.GetMessages()
	if len(msgs) != 2 {
		t.Fatalf("dst messages = %d, want 2", len(msgs))
	}
	if msgs[0].Content != "original question" {
		t.Errorf("dst[0] = %q, want 'original question'", msgs[0].Content)
	}
	if msgs[1].Content != "original answer" {
		t.Errorf("dst[1] = %q, want 'original answer'", msgs[1].Content)
	}
}

func TestResolveForkSourceSession_Me_MainAgent(t *testing.T) {
	mt, err := session.NewMultiTenant(t.TempDir() + "/fork-me.db")
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	a := &Agent{multiSession: mt}
	// Main agent session in cache.
	if _, err := mt.GetOrCreateSession("cli", "/path/to/repo"); err != nil {
		t.Fatalf("GetOrCreateSession: %v", err)
	}

	// "me" with no bgParentKey → main agent session (originChannel, originChatID).
	ctx := context.Background()
	sess, label, err := a.resolveForkSourceSession(ctx, "cli", "/path/to/repo", "me")
	if err != nil {
		t.Fatalf("resolveForkSourceSession me: %v", err)
	}
	if sess == nil {
		t.Fatal("sess is nil")
	}
	if label != "cli:/path/to/repo" {
		t.Errorf("label = %q, want 'cli:/path/to/repo'", label)
	}
}

func TestResolveForkSourceSession_ChannelChatID(t *testing.T) {
	mt, err := session.NewMultiTenant(t.TempDir() + "/fork-chid.db")
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	a := &Agent{multiSession: mt}
	if _, err := mt.GetOrCreateSession("web", "chat_abc"); err != nil {
		t.Fatalf("GetOrCreateSession: %v", err)
	}

	ctx := context.Background()
	sess, label, err := a.resolveForkSourceSession(ctx, "web", "chat_default", "web:chat_abc")
	if err != nil {
		t.Fatalf("resolveForkSourceSession channel:chatID: %v", err)
	}
	if sess == nil {
		t.Fatal("sess is nil")
	}
	if label != "web:chat_abc" {
		t.Errorf("label = %q, want 'web:chat_abc'", label)
	}
}

func TestResolveForkSourceSession_NotFound(t *testing.T) {
	mt, err := session.NewMultiTenant(t.TempDir() + "/fork-nf.db")
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	a := &Agent{multiSession: mt}
	ctx := context.Background()

	// Non-existent session → error.
	_, _, err = a.resolveForkSourceSession(ctx, "web", "chat_default", "web:nonexistent")
	if err == nil {
		t.Error("resolveForkSourceSession should error for non-existent session")
	}
}

func TestResolveForkSourceSession_AgentPrefix(t *testing.T) {
	mt, err := session.NewMultiTenant(t.TempDir() + "/fork-agent.db")
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	a := &Agent{multiSession: mt}
	// Interactive subagent session: stored under channel "agent" with interactiveKey as chatID.
	interactiveKey := "cli:/path/explore:mem-1"
	if _, err := mt.GetOrCreateSession("agent", interactiveKey); err != nil {
		t.Fatalf("GetOrCreateSession: %v", err)
	}

	ctx := context.Background()

	// 2a. Full interactive key with "agent:" prefix.
	sess, _, err := a.resolveForkSourceSession(ctx, "cli", "/path", "agent:"+interactiveKey)
	if err != nil {
		t.Fatalf("agent: full key: %v", err)
	}
	if sess == nil {
		t.Fatal("sess is nil for agent: full key")
	}

	// 2b. "agent:role/instance" address style — should resolve via lookupSubAgentForkSource.
	_, _, err = a.resolveForkSourceSession(ctx, "cli", "/path", "agent:explore/mem-1")
	if err != nil {
		t.Fatalf("agent:role/instance: %v", err)
	}
}

func TestResolveForkSourceSession_RoleInstanceSlashForm(t *testing.T) {
	mt, err := session.NewMultiTenant(t.TempDir() + "/fork-slash.db")
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	a := &Agent{multiSession: mt}
	interactiveKey := "cli:/path/explore:mem-1"
	if _, err := mt.GetOrCreateSession("agent", interactiveKey); err != nil {
		t.Fatalf("GetOrCreateSession: %v", err)
	}

	ctx := context.Background()
	// "role/instance" slash form — should resolve to the same session as "role:instance".
	_, _, err = a.resolveForkSourceSession(ctx, "cli", "/path", "explore/mem-1")
	if err != nil {
		t.Fatalf("role/instance slash: %v", err)
	}
}

func TestResolveForkSourceSession_ChannelChatIDWithPath(t *testing.T) {
	mt, err := session.NewMultiTenant(t.TempDir() + "/fork-path.db")
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	a := &Agent{multiSession: mt}
	if _, err := mt.GetOrCreateSession("cli", "/home/user/project"); err != nil {
		t.Fatalf("GetOrCreateSession: %v", err)
	}

	ctx := context.Background()
	// "cli:/home/user/project" — contains "/" so rule 3 tries interactive key first
	// (miss), then falls through to rule 6 (channel:chatID) → GetSession("cli", "/home/user/project").
	sess, label, err := a.resolveForkSourceSession(ctx, "web", "chat_default", "cli:/home/user/project")
	if err != nil {
		t.Fatalf("channel:chatID with path: %v", err)
	}
	if sess == nil {
		t.Fatal("sess is nil")
	}
	if label != "cli:/home/user/project" {
		t.Errorf("label = %q, want 'cli:/home/user/project'", label)
	}
}

func TestResolveForkSourceSession_Me_SubAgentCaller(t *testing.T) {
	mt, err := session.NewMultiTenant(t.TempDir() + "/fork-me-sub.db")
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	a := &Agent{multiSession: mt}
	// Subagent's own interactive session in cache.
	subKey := "cli:/path/explore:mem-1"
	if _, err := mt.GetOrCreateSession("agent", subKey); err != nil {
		t.Fatalf("GetOrCreateSession: %v", err)
	}

	// "me" with bgParentKey on context → subagent caller → its own interactive session.
	ctx := context.WithValue(context.Background(), bgParentKey{}, subKey)
	sess, label, err := a.resolveForkSourceSession(ctx, "cli", "/path", "me")
	if err != nil {
		t.Fatalf("resolveForkSourceSession me (subagent): %v", err)
	}
	if sess == nil {
		t.Fatal("sess is nil")
	}
	if label != "agent:"+subKey {
		t.Errorf("label = %q, want 'agent:%s'", label, subKey)
	}
}

func TestLookupSubAgentForkSource_Ambiguous(t *testing.T) {
	mt, err := session.NewMultiTenant(t.TempDir() + "/fork-ambig.db")
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	a := &Agent{multiSession: mt}
	// Two subagent sessions with the same role:instance under different parents.
	key1 := "cli:/path1/explore:mem-1"
	key2 := "web:chat_abc/explore:mem-1"
	if _, err := mt.GetOrCreateSession("agent", key1); err != nil {
		t.Fatalf("GetOrCreateSession key1: %v", err)
	}
	if _, err := mt.GetOrCreateSession("agent", key2); err != nil {
		t.Fatalf("GetOrCreateSession key2: %v", err)
	}
	// Register in interactiveSubAgents so the suffix match finds both.
	a.interactiveSubAgents.Store(key1, &interactiveAgent{roleName: "explore", instance: "mem-1"})
	a.interactiveSubAgents.Store(key2, &interactiveAgent{roleName: "explore", instance: "mem-1"})

	ctx := context.Background()
	// "explore:mem-1" → not found under origin ("web:chat_default") → global suffix
	// match finds 2 → ambiguous → error.
	_, _, err = a.resolveForkSourceSession(ctx, "web", "chat_default", "explore:mem-1")
	if err == nil {
		t.Fatal("ambiguous sub-agent ref should error")
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("error should mention 'ambiguous', got: %v", err)
	}
}

func TestForkSessionMessages_SourceNotFound(t *testing.T) {
	mt, err := session.NewMultiTenant(t.TempDir() + "/fork-snf.db")
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	a := &Agent{multiSession: mt}
	// Source session NOT in cache → must error (not silently create empty tenant).
	err = a.ForkSessionMessages("web", "nonexistent_chat", "web", "chat_dst")
	if err == nil {
		t.Fatal("ForkSessionMessages should error for non-existent source")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("error should mention 'not found', got: %v", err)
	}
}
