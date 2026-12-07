package channel

import (
	"testing"

	"xbot/llm"
)

// Regression test for P0 user-message misalignment:
// A turn_id=0 user row (e.g. card notification) followed by turn 6832's
// assistant/tool rows and then turn 6833's user+assistant rows MUST derive
// turn_id=6832 (its own turn's assistant rows), NEVER turn_id=6833.
// And a turn_id=0 user row with NO following assistant rows before the next
// user row MUST remain turn_id=0 instead of hijacking the next user's turn_id.
func TestDeriveTurnIDs_ZeroTurnUserNeverHijacksNextTurn(t *testing.T) {
	msgs := []llm.ChatMessage{
		{ID: 100, Role: "user", Content: "[系统] 用户处理了卡片 #2300093", TurnID: 0},
		{ID: 101, Role: "assistant", Content: "主人批量忽略了历史卡片", TurnID: 6832},
		{ID: 102, Role: "user", Content: "继续越狱实验吧", TurnID: 6833},
		{ID: 103, Role: "assistant", Content: "主人，开始喵！", TurnID: 6833},
	}
	deriveTurnIDs(msgs)

	if msgs[0].TurnID != 6832 {
		t.Fatalf("msgs[0] (card notice) TurnID = %d, want 6832 (must not hijack next turn 6833)", msgs[0].TurnID)
	}
	if msgs[2].TurnID != 6833 {
		t.Fatalf("msgs[2] (next user) TurnID = %d, want 6833", msgs[2].TurnID)
	}

	// Second case: turn_id=0 user row immediately followed by turn_id=6833 user row
	// (no assistant rows in between) must stay 0, never hijack 6833.
	msgs2 := []llm.ChatMessage{
		{ID: 200, Role: "user", Content: "orphan notice", TurnID: 0},
		{ID: 201, Role: "user", Content: "real next user", TurnID: 6833},
		{ID: 202, Role: "assistant", Content: "reply", TurnID: 6833},
	}
	deriveTurnIDs(msgs2)

	if msgs2[0].TurnID != 0 {
		t.Fatalf("msgs2[0] (orphan turn_id=0 user) TurnID = %d, want 0 (must not hijack 6833)", msgs2[0].TurnID)
	}
	if msgs2[1].TurnID != 6833 {
		t.Fatalf("msgs2[1] TurnID = %d, want 6833", msgs2[1].TurnID)
	}
}
