package sessionaddr

import "testing"

func TestAddressRoundTrip(t *testing.T) {
	for _, a := range []Address{{"web", "chat"}, {"cli", "/home/user/project"}, {"agent", "web:chat/taizi:one"}, {"agent", "agent:web:chat/parent:one/child:two"}, {"plugin", "custom:chat/with/slashes"}} {
		got, ok := Parse(a.String())
		if !ok || got != a {
			t.Errorf("round trip %+v -> %+v (%v)", a, got, ok)
		}
	}
	for _, bad := range []string{"", "main/taizi", "main/taizi:one", ":chat", "web:", "web\x00:chat"} {
		if _, ok := Parse(bad); ok {
			t.Errorf("accepted non-address %q", bad)
		}
	}
}

func TestScopeUsesExactOwnerNotRoleOrRoot(t *testing.T) {
	for _, caller := range []string{"web:a/taizi:one", "web:a/taizi:two", "web:b/taizi:one", "agent:web:a/parent:p/taizi:one"} {
		want := Key("agent", caller)
		for _, id := range []string{"taizi", "main/taizi", "main/parent/taizi"} {
			if got := Scope(id, caller, "shared-role-id", "web:parent", "web", "parent"); got != want {
				t.Errorf("%s/%s=%s, want %s", id, caller, got, want)
			}
		}
	}
	if got := Scope("main", "", "web:override", "cli:physical", "web", "override"); got != "cli:physical" {
		t.Fatal(got)
	}
	if got := Scope("taizi", "", "taizi", "web:parent", "web", "parent"); got != "taizi" {
		t.Fatal("legacy child regained main scope:", got)
	}
}

func TestNestedChildPreservesAllAddressLayers(t *testing.T) {
	key := Child("agent", "web:root/parent:one", "child", "two")
	if got := Agent(key); got != "agent:agent:web:root/parent:one/child:two" {
		t.Fatal(got)
	}
	ch, chat, role, instance := SplitChild(key)
	if ch != "agent" || chat != "web:root/parent:one" || role != "child" || instance != "two" {
		t.Fatalf("%s %s %s %s", ch, chat, role, instance)
	}
}

func FuzzAddressRoundTrip(f *testing.F) {
	f.Add("web", "chat:one/role:two")
	f.Add("agent", "agent:web:root/parent:a/child:b")
	f.Add("cli", "/home/user/project")
	f.Fuzz(func(t *testing.T, ch, id string) {
		a, ok := Parse(Key(ch, id))
		if ok && a.String() != Key(ch, id) {
			t.Fatal("lossy round trip")
		}
	})
}

func TestNormalizeAndPhysical(t *testing.T) {
	cases := []struct{ in, wantNorm, wantCh, wantChat string }{
		{"web:web-4", "web:web-4", "web", "web-4"},
		{"agent:web:web-4", "web:web-4", "agent", "web:web-4"},
		{"agent:agent:web:web-4", "web:web-4", "agent", "web:web-4"},
		{"web:chat_9C/taizi:x", "web:chat_9C/taizi:x", "agent", "web:chat_9C/taizi:x"},
		{"agent:web:chat_9C/taizi:x", "web:chat_9C/taizi:x", "agent", "web:chat_9C/taizi:x"},
		{"  web:web-4  ", "web:web-4", "web", "web-4"},
	}
	for _, c := range cases {
		if got := Normalize(c.in); got != c.wantNorm {
			t.Errorf("Normalize(%q)=%q want %q", c.in, got, c.wantNorm)
		}
		ch, chat, ok := Physical(c.in)
		if !ok || ch != c.wantCh || chat != c.wantChat {
			t.Errorf("Physical(%q)=(%q,%q,%v) want (%q,%q,true)", c.in, ch, chat, ok, c.wantCh, c.wantChat)
		}
	}
	for _, bad := range []string{"", "   ", "agent:", "agent:agent:"} {
		if _, _, ok := Physical(bad); ok {
			t.Errorf("Physical(%q) accepted an empty address", bad)
		}
	}
}

func TestAgentAddressNeverDoublePrefixed(t *testing.T) {
	for _, in := range []string{"main/taizi", "agent:main/taizi", "agent:agent:main/taizi"} {
		if got := AgentAddress(in); got != "agent:main/taizi" {
			t.Errorf("AgentAddress(%q)=%q, want agent:main/taizi", in, got)
		}
	}
	if got := AgentAddress(""); got != "" {
		t.Errorf("AgentAddress(\"\")=%q, want empty", got)
	}
}

func TestRoot(t *testing.T) {
	cases := []struct {
		channel, chatID string
		wantCh, wantID  string
	}{
		{"web", "web-4", "web", "web-4"},
		{"cli", "/home/smith/ws", "cli", "/home/smith/ws"},
		{"agent", "web:web-4/lead:main", "web", "web-4"},
		{"web", "web:web-4/lead:main", "web", "web-4"},
		{"agent", "agent:web:web-4/lead:main/sub:s1", "web", "web-4"},
		{"agent", "agent:agent:web:web-4/lead:main/sub:s1/worker:w1", "web", "web-4"},
		{"agent", "cli:/home/smith/ws/lead:main", "cli", "/home/smith/ws"},
		{"agent", "agent:cli:/home/smith/ws/lead:main/sub:s1/worker:w1", "cli", "/home/smith/ws"},
		{"agent", "", "", ""},
		{"web", "", "", ""},
	}
	for _, tc := range cases {
		ch, id := Root(tc.channel, tc.chatID)
		if ch != tc.wantCh || id != tc.wantID {
			t.Errorf("Root(%q, %q) = (%q, %q), want (%q, %q)", tc.channel, tc.chatID, ch, id, tc.wantCh, tc.wantID)
		}
	}
}
