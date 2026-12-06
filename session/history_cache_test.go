package session

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"xbot/llm"
	"xbot/storage/sqlite"
)

func newTestHistoryCacheSession(t *testing.T) (*MultiTenantSession, *TenantSession) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "history_cache_test.db")
	mt, err := NewMultiTenant(dbPath, WithMemoryProvider("none"))
	if err != nil {
		t.Fatalf("NewMultiTenant: %v", err)
	}
	t.Cleanup(func() { _ = mt.Close() })

	sess, err := mt.GetOrCreateSession("web", "chat-cache")
	if err != nil {
		t.Fatalf("GetOrCreateSession: %v", err)
	}
	return mt, sess
}

func assertMessagesEqualReplay(t *testing.T, sess *TenantSession, got []llm.ChatMessage) {
	t.Helper()
	replay, err := sess.Replay()
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if len(got) != len(replay.Messages) {
		t.Fatalf("message count mismatch: GetMessages=%d, Replay=%d", len(got), len(replay.Messages))
	}
	for i := range got {
		a, b := got[i], replay.Messages[i]
		if !a.Timestamp.Equal(b.Timestamp) {
			t.Fatalf("msg[%d] timestamp mismatch: got=%v, replay=%v", i, a.Timestamp, b.Timestamp)
		}
		// Normalize monotonic/location representation after Equal check so DeepEqual checks all other fields.
		a.Timestamp = time.Time{}
		b.Timestamp = time.Time{}
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("msg[%d] mismatch:\n  got:    %+v\n  replay: %+v", i, a, b)
		}
	}
}

func TestHistoryCache_HitAndReplayParity(t *testing.T) {
	_, sess := newTestHistoryCacheSession(t)

	// Empty session: cold miss -> warm hit, both return nil.
	msgs, err := sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages (empty cold): %v", err)
	}
	if msgs != nil {
		t.Fatalf("expected nil messages on empty session, got %v", msgs)
	}
	if sess.historyCacheMisses.Load() != 1 || sess.historyCacheHits.Load() != 0 {
		t.Fatalf("unexpected counters after empty cold: hits=%d misses=%d",
			sess.historyCacheHits.Load(), sess.historyCacheMisses.Load())
	}

	msgs, err = sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages (empty warm): %v", err)
	}
	if msgs != nil {
		t.Fatalf("expected nil messages on empty warm hit, got %v", msgs)
	}
	if sess.historyCacheHits.Load() != 1 || sess.historyCacheMisses.Load() != 1 {
		t.Fatalf("expected warm hit on empty session: hits=%d misses=%d",
			sess.historyCacheHits.Load(), sess.historyCacheMisses.Load())
	}

	// Seed rich messages via AppendMessage / AppendMessages before cold fill.
	sess.invalidateHistoryCache()
	utcTS := time.Date(2026, 12, 6, 3, 30, 0, 123456000, time.UTC)
	_, err = sess.AppendMessages([]llm.ChatMessage{
		{
			Role:      "user",
			Content:   "hello",
			TurnID:    1,
			Timestamp: utcTS,
		},
		{
			Role:             "assistant",
			Content:          "calling tool",
			ReasoningContent: "thinking...",
			ReasoningItems: []llm.ReasoningItem{
				{ID: "rs_1", EncryptedContent: "enc_abc", Summary: "sum"},
			},
			ToolCalls: []llm.ToolCall{
				{ID: "call_1", Name: "Shell", Arguments: `{"cmd":"ls"}`},
			},
			TokenLogprobs: []llm.TokenLogprob{{Token: "calling", Logprob: -0.1}},
			TurnID:        1,
			Iteration:     1,
			// Zero timestamp: filled before write so cache and DB match.
		},
		{
			Role:          "tool",
			Content:       "file1.go",
			ToolCallID:    "call_1",
			ToolName:      "Shell",
			ToolArguments: `{"cmd":"ls"}`,
			Detail:        "diff detail",
			TurnID:        1,
			Iteration:     1,
		},
		{
			Role:     "user",
			Content:  "![img](/api/files/viewimg/1)",
			Internal: true,
			TurnID:   1,
		},
	})
	if err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	// Cold fill.
	missesBefore := sess.historyCacheMisses.Load()
	hitsBefore := sess.historyCacheHits.Load()
	gotCold, err := sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages (cold): %v", err)
	}
	if sess.historyCacheMisses.Load() != missesBefore+1 || sess.historyCacheHits.Load() != hitsBefore {
		t.Fatalf("expected cold miss: hits=%d misses=%d", sess.historyCacheHits.Load(), sess.historyCacheMisses.Load())
	}
	assertMessagesEqualReplay(t, sess, gotCold)

	// Warm hit.
	gotWarm, err := sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages (warm): %v", err)
	}
	if sess.historyCacheHits.Load() != hitsBefore+1 || sess.historyCacheMisses.Load() != missesBefore+1 {
		t.Fatalf("expected warm hit: hits=%d misses=%d", sess.historyCacheHits.Load(), sess.historyCacheMisses.Load())
	}
	assertMessagesEqualReplay(t, sess, gotWarm)

	// TokenLogprobs must never be retained in cached active view.
	for i, m := range gotWarm {
		if len(m.TokenLogprobs) != 0 {
			t.Fatalf("msg[%d] leaked TokenLogprobs into cache", i)
		}
	}
}

func TestHistoryCache_SliceCopyIsolation(t *testing.T) {
	_, sess := newTestHistoryCacheSession(t)

	toolCalls := []llm.ToolCall{{ID: "c1", Name: "Read", Arguments: `{"path":"a.go"}`}}
	reasoningItems := []llm.ReasoningItem{{ID: "rs_1", Content: "orig"}}
	inMsg := llm.ChatMessage{
		Role:           "assistant",
		Content:        "original",
		ToolCalls:      toolCalls,
		ReasoningItems: reasoningItems,
		TurnID:         1,
	}

	// Warm cache before incremental append.
	if _, err := sess.GetMessages(); err != nil {
		t.Fatalf("warm empty: %v", err)
	}
	if _, err := sess.AppendMessage(inMsg); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	// Mutating caller's input slices after AppendMessage must not affect cache.
	toolCalls[0].Arguments = "CORRUPTED_INPUT"
	reasoningItems[0].Content = "CORRUPTED_REASONING"

	// Mutating returned slice on warm hit must not affect cache.
	got1, err := sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages #1: %v", err)
	}
	if len(got1) != 1 || got1[0].Content != "original" ||
		got1[0].ToolCalls[0].Arguments != `{"path":"a.go"}` ||
		got1[0].ReasoningItems[0].Content != "orig" {
		t.Fatalf("input mutation leaked into cache: %+v", got1)
	}
	got1[0].Content = "MUTATED_BY_CALLER"
	got1 = append(got1, llm.NewUserMessage("injected"))
	_ = got1

	got2, err := sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages #2: %v", err)
	}
	if len(got2) != 1 || got2[0].Content != "original" {
		t.Fatalf("caller slice mutation corrupted warm cache: %+v", got2)
	}

	// Also verify isolation on cold fill return value.
	sess.invalidateHistoryCache()
	gotCold, err := sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages cold: %v", err)
	}
	gotCold[0].Content = "MUTATED_COLD"
	gotCold[0].ToolCalls[0].Arguments = "MUTATED_COLD_ARGS"

	gotAfterCold, err := sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages after cold mutation: %v", err)
	}
	if len(gotAfterCold) != 1 || gotAfterCold[0].Content != "original" ||
		gotAfterCold[0].ToolCalls[0].Arguments != `{"path":"a.go"}` {
		t.Fatalf("cold return mutation corrupted cache: %+v", gotAfterCold)
	}
}

func TestHistoryCache_IncrementalAppendAndDisplayOnly(t *testing.T) {
	_, sess := newTestHistoryCacheSession(t)

	// Warm empty cache.
	if _, err := sess.GetMessages(); err != nil {
		t.Fatalf("GetMessages initial: %v", err)
	}
	misses := sess.historyCacheMisses.Load()
	hits := sess.historyCacheHits.Load()

	// 1. AppendMessage (regular) -> stays hot.
	id1, err := sess.AppendMessage(llm.ChatMessage{Role: "user", Content: "m1", TurnID: 1})
	if err != nil {
		t.Fatalf("AppendMessage m1: %v", err)
	}
	got, err := sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages after m1: %v", err)
	}
	hits++
	if sess.historyCacheHits.Load() != hits || sess.historyCacheMisses.Load() != misses {
		t.Fatalf("AppendMessage should keep cache warm: hits=%d(want %d) misses=%d(want %d)",
			sess.historyCacheHits.Load(), hits, sess.historyCacheMisses.Load(), misses)
	}
	if len(got) != 1 || got[0].ID != id1 || got[0].Content != "m1" {
		t.Fatalf("unexpected msgs after m1: %+v", got)
	}
	assertMessagesEqualReplay(t, sess, got)

	// 2. AppendMessage (DisplayOnly) -> excluded from active view, still warm hit!
	if _, err := sess.AppendMessage(llm.ChatMessage{
		Role:        "assistant",
		Content:     "cron notification",
		DisplayOnly: true,
	}); err != nil {
		t.Fatalf("AppendMessage displayOnly: %v", err)
	}
	got, err = sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages after displayOnly: %v", err)
	}
	hits++
	if sess.historyCacheHits.Load() != hits || sess.historyCacheMisses.Load() != misses {
		t.Fatalf("DisplayOnly AppendMessage should keep cache warm: hits=%d(want %d) misses=%d(want %d)",
			sess.historyCacheHits.Load(), hits, sess.historyCacheMisses.Load(), misses)
	}
	if len(got) != 1 {
		t.Fatalf("DisplayOnly message leaked into active view: %+v", got)
	}
	assertMessagesEqualReplay(t, sess, got)

	// 3. AppendCommandRow -> excluded from active view, still warm hit!
	if _, err := sess.AppendCommandRow("user", "!ls"); err != nil {
		t.Fatalf("AppendCommandRow: %v", err)
	}
	got, err = sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages after AppendCommandRow: %v", err)
	}
	hits++
	if sess.historyCacheHits.Load() != hits || sess.historyCacheMisses.Load() != misses {
		t.Fatalf("AppendCommandRow should keep cache warm: hits=%d(want %d) misses=%d(want %d)",
			sess.historyCacheHits.Load(), hits, sess.historyCacheMisses.Load(), misses)
	}
	if len(got) != 1 {
		t.Fatalf("CommandRow leaked into active view: %+v", got)
	}
	assertMessagesEqualReplay(t, sess, got)

	// 4. AppendMessages (mixed regular + DisplayOnly) -> stays hot, exact parity.
	ids, err := sess.AppendMessages([]llm.ChatMessage{
		{Role: "assistant", Content: "m2", TurnID: 1, TokenLogprobs: []llm.TokenLogprob{{Token: "m2", Logprob: -0.2}}},
		{Role: "assistant", Content: "display-only-in-batch", DisplayOnly: true},
		{Role: "user", Content: "m3", TurnID: 2},
	})
	if err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}
	got, err = sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages after AppendMessages: %v", err)
	}
	hits++
	if sess.historyCacheHits.Load() != hits || sess.historyCacheMisses.Load() != misses {
		t.Fatalf("AppendMessages should keep cache warm: hits=%d(want %d) misses=%d(want %d)",
			sess.historyCacheHits.Load(), hits, sess.historyCacheMisses.Load(), misses)
	}
	if len(got) != 3 || got[1].ID != ids[0] || got[2].ID != ids[2] {
		t.Fatalf("unexpected msgs after AppendMessages: %+v", got)
	}
	assertMessagesEqualReplay(t, sess, got)

	// 5. AddMessageWithID -> incremental hit.
	id4, err := sess.AddMessageWithID(llm.ChatMessage{Role: "assistant", Content: "m4", TurnID: 2})
	if err != nil {
		t.Fatalf("AddMessageWithID: %v", err)
	}
	got, err = sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages after AddMessageWithID: %v", err)
	}
	hits++
	if sess.historyCacheHits.Load() != hits || sess.historyCacheMisses.Load() != misses {
		t.Fatalf("AddMessageWithID should keep cache warm: hits=%d(want %d) misses=%d(want %d)",
			sess.historyCacheHits.Load(), hits, sess.historyCacheMisses.Load(), misses)
	}
	if len(got) != 4 || got[3].ID != id4 {
		t.Fatalf("unexpected msgs after AddMessageWithID: %+v", got)
	}
	assertMessagesEqualReplay(t, sess, got)

	// 6. AddMessage (no ID returned) -> invalidates cache and reloads.
	if err := sess.AddMessage(llm.NewUserMessage("m5")); err != nil {
		t.Fatalf("AddMessage: %v", err)
	}
	got, err = sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages after AddMessage: %v", err)
	}
	misses++
	if sess.historyCacheMisses.Load() != misses {
		t.Fatalf("AddMessage should invalidate cache: misses=%d(want %d)", sess.historyCacheMisses.Load(), misses)
	}
	if len(got) != 5 || got[4].Content != "m5" {
		t.Fatalf("unexpected msgs after AddMessage: %+v", got)
	}
	assertMessagesEqualReplay(t, sess, got)
}

func TestHistoryCache_ControlAndMutationInvalidation(t *testing.T) {
	t.Run("compress_snapshot", func(t *testing.T) {
		_, sess := newTestHistoryCacheSession(t)
		_, _ = sess.AppendMessage(llm.NewUserMessage("u1"))
		_, _ = sess.AppendMessage(llm.NewAssistantMessage("a1"))
		_, _ = sess.AppendMessage(llm.NewUserMessage("u2"))
		_, _ = sess.AppendMessage(llm.NewAssistantMessage("a2"))

		// Warm cache.
		msgs, err := sess.GetMessages()
		if err != nil || len(msgs) != 4 {
			t.Fatalf("warm GetMessages: len=%d err=%v", len(msgs), err)
		}

		// Compress to summary + last message.
		snapshot := []llm.ChatMessage{
			{Role: "user", Content: "[Compacted context] summary of u1..u2"},
			msgs[3],
		}
		if _, err := sess.AppendContextSnapshot(sqlite.HistoryRecordCompress, snapshot); err != nil {
			t.Fatalf("AppendContextSnapshot: %v", err)
		}
		got, err := sess.GetMessages()
		if err != nil {
			t.Fatalf("GetMessages after compress: %v", err)
		}
		if len(got) != 2 || !strings.HasPrefix(got[0].Content, "[Compacted context]") {
			t.Fatalf("expected compressed active view, got %+v", got)
		}
		assertMessagesEqualReplay(t, sess, got)
	})

	t.Run("context_edit_and_update_content", func(t *testing.T) {
		_, sess := newTestHistoryCacheSession(t)
		id1, _ := sess.AppendMessage(llm.NewUserMessage("u1"))
		_, _ = sess.AppendMessage(llm.NewToolMessage("Shell", "c1", "{}", "raw output"))

		// Warm cache.
		msgs, err := sess.GetMessages()
		if err != nil || len(msgs) != 2 {
			t.Fatalf("warm GetMessages: len=%d err=%v", len(msgs), err)
		}

		// AppendControl (context_edit).
		edited := msgs[0]
		edited.Content = "u1-edited"
		if _, err := sess.AppendControl(sqlite.HistoryRecordContextEdit, id1, sqlite.MessageMutations{
			Mutations: []sqlite.MessageMutation{{TargetHistoryID: id1, Message: edited}},
		}); err != nil {
			t.Fatalf("AppendControl: %v", err)
		}
		got, err := sess.GetMessages()
		if err != nil {
			t.Fatalf("GetMessages after context_edit: %v", err)
		}
		if len(got) != 2 || got[0].Content != "u1-edited" {
			t.Fatalf("expected edited content, got %+v", got)
		}

		// ReplaceToolMessage.
		if err := sess.ReplaceToolMessage("Shell", "c1", "replaced tool output"); err != nil {
			t.Fatalf("ReplaceToolMessage: %v", err)
		}
		got, err = sess.GetMessages()
		if err != nil {
			t.Fatalf("GetMessages after ReplaceToolMessage: %v", err)
		}
		if got[1].Content != "replaced tool output" {
			t.Fatalf("expected replaced tool output, got %q", got[1].Content)
		}

		// UpdateMessageContentNonDisplayOnly.
		if err := sess.UpdateMessageContentNonDisplayOnly(1, "updated via index"); err != nil {
			t.Fatalf("UpdateMessageContentNonDisplayOnly: %v", err)
		}
		got, err = sess.GetMessages()
		if err != nil {
			t.Fatalf("GetMessages after UpdateMessageContentNonDisplayOnly: %v", err)
		}
		if got[1].Content != "updated via index" {
			t.Fatalf("expected updated content, got %q", got[1].Content)
		}
		assertMessagesEqualReplay(t, sess, got)
	})

	t.Run("mask_invalidation", func(t *testing.T) {
		_, sess := newTestHistoryCacheSession(t)
		_, _ = sess.AppendMessage(llm.NewUserMessage("u1"))
		toolID, _ := sess.AppendMessage(llm.NewToolMessage("Shell", "c1", "{}", "tool out"))
		if _, err := sess.GetMessages(); err != nil {
			t.Fatalf("warm GetMessages: %v", err)
		}
		missesBefore := sess.historyCacheMisses.Load()
		if err := sess.AppendMasks([]sqlite.MaskMutation{{TargetHistoryID: toolID, Content: "[masked]"}}); err != nil {
			t.Fatalf("AppendMasks: %v", err)
		}
		got, err := sess.GetMessages()
		if err != nil {
			t.Fatalf("GetMessages after AppendMasks: %v", err)
		}
		if sess.historyCacheMisses.Load() != missesBefore+1 {
			t.Fatalf("expected AppendMasks to invalidate cache")
		}
		assertMessagesEqualReplay(t, sess, got)
	})

	t.Run("ask_question_and_answer", func(t *testing.T) {
		_, sess := newTestHistoryCacheSession(t)
		_, _ = sess.AppendMessage(llm.NewUserMessage("u1"))
		if _, err := sess.GetMessages(); err != nil {
			t.Fatalf("warm GetMessages: %v", err)
		}

		// AppendMessagesAndAskQuestion invalidates cache.
		askMsgs := []llm.ChatMessage{
			{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "ask1", Name: "AskUser", Arguments: `{}`}}},
			llm.NewToolMessage("AskUser", "ask1", `{}`, "pending"),
		}
		if _, _, err := sess.AppendMessagesAndAskQuestion(askMsgs, map[string]string{"q": "ok?"}); err != nil {
			t.Fatalf("AppendMessagesAndAskQuestion: %v", err)
		}
		got, err := sess.GetMessages()
		if err != nil {
			t.Fatalf("GetMessages after AppendMessagesAndAskQuestion: %v", err)
		}
		if len(got) != 3 || got[2].Content != "pending" {
			t.Fatalf("unexpected msgs after ask question: %+v", got)
		}

		// AppendAskAnswerWithUserMessage rewrites tool content + appends user message.
		if _, err := sess.AppendAskAnswerWithUserMessage("yes!", llm.NewUserMessage("yes!")); err != nil {
			t.Fatalf("AppendAskAnswerWithUserMessage: %v", err)
		}
		got, err = sess.GetMessages()
		if err != nil {
			t.Fatalf("GetMessages after AppendAskAnswerWithUserMessage: %v", err)
		}
		if len(got) != 4 || got[2].Content != "yes!" || got[3].Content != "yes!" {
			t.Fatalf("expected answered AskUser + user message, got %+v", got)
		}
		assertMessagesEqualReplay(t, sess, got)

		// Second round with standalone AppendAskQuestion + AppendAskAnswer.
		_, _ = sess.AppendMessage(llm.NewToolMessage("AskUser", "ask2", `{}`, "pending2"))
		if _, err := sess.GetMessages(); err != nil {
			t.Fatalf("warm before AppendAskQuestion: %v", err)
		}
		if _, err := sess.AppendAskQuestion(map[string]string{"q": "again?"}); err != nil {
			t.Fatalf("AppendAskQuestion: %v", err)
		}
		if _, err := sess.AppendAskAnswer("no"); err != nil {
			t.Fatalf("AppendAskAnswer: %v", err)
		}
		got, err = sess.GetMessages()
		if err != nil {
			t.Fatalf("GetMessages after AppendAskAnswer: %v", err)
		}
		if len(got) != 5 || got[4].Content != "no" {
			t.Fatalf("expected answered tool content 'no', got %+v", got)
		}
		assertMessagesEqualReplay(t, sess, got)
	})

	t.Run("rewind_and_clear", func(t *testing.T) {
		mt, sess := newTestHistoryCacheSession(t)
		_, _ = sess.AppendMessage(llm.NewUserMessage("turn1"))
		_, _ = sess.AppendMessage(llm.NewAssistantMessage("reply1"))
		u2, _ := sess.AppendMessage(llm.NewUserMessage("turn2"))
		_, _ = sess.AppendMessage(llm.NewAssistantMessage("reply2"))
		u3, _ := sess.AppendMessage(llm.NewUserMessage("turn3"))
		_, _ = sess.AppendMessage(llm.NewAssistantMessage("reply3"))

		// Warm cache.
		if msgs, err := sess.GetMessages(); err != nil || len(msgs) != 6 {
			t.Fatalf("warm GetMessages: len=%d err=%v", len(msgs), err)
		}

		// RewindToHistoryID on TenantSession.
		if _, _, err := sess.RewindToHistoryID(u3); err != nil {
			t.Fatalf("RewindToHistoryID: %v", err)
		}
		got, err := sess.GetMessages()
		if err != nil {
			t.Fatalf("GetMessages after RewindToHistoryID: %v", err)
		}
		if len(got) != 4 {
			t.Fatalf("expected 4 msgs after rewind to u3, got %d", len(got))
		}
		assertMessagesEqualReplay(t, sess, got)

		// RewindHistory via MultiTenantSession (bypasses TenantSession methods).
		if _, _, err := mt.RewindHistory("web", "chat-cache", u2); err != nil {
			t.Fatalf("mt.RewindHistory: %v", err)
		}
		got, err = sess.GetMessages()
		if err != nil {
			t.Fatalf("GetMessages after mt.RewindHistory: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("expected 2 msgs after mt.RewindHistory to u2, got %d", len(got))
		}
		assertMessagesEqualReplay(t, sess, got)

		// Clear on TenantSession.
		if err := sess.Clear(); err != nil {
			t.Fatalf("Clear: %v", err)
		}
		got, err = sess.GetMessages()
		if err != nil {
			t.Fatalf("GetMessages after Clear: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected 0 msgs after Clear, got %d", len(got))
		}

		// ClearMemory via MultiTenantSession.
		_, _ = sess.AppendMessage(llm.NewUserMessage("after-clear"))
		if msgs, err := sess.GetMessages(); err != nil || len(msgs) != 1 {
			t.Fatalf("warm after re-append: len=%d err=%v", len(msgs), err)
		}
		if err := mt.ClearMemory(context.Background(), "web", "chat-cache", "session", "u1"); err != nil {
			t.Fatalf("ClearMemory: %v", err)
		}
		got, err = sess.GetMessages()
		if err != nil {
			t.Fatalf("GetMessages after ClearMemory: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected 0 msgs after ClearMemory, got %d", len(got))
		}
	})
}

func TestHistoryCache_DirectDBBypassConsistency(t *testing.T) {
	mt, sess := newTestHistoryCacheSession(t)
	tid := sess.TenantID()

	id1, err := sess.AppendMessage(llm.NewUserMessage("first"))
	if err != nil {
		t.Fatalf("AppendMessage first: %v", err)
	}
	id2, err := sess.AppendMessage(llm.NewAssistantMessage("second"))
	if err != nil {
		t.Fatalf("AppendMessage second: %v", err)
	}

	// Warm cache.
	got, err := sess.GetMessages()
	if err != nil || len(got) != 2 {
		t.Fatalf("warm GetMessages: len=%d err=%v", len(got), err)
	}
	// Confirm cache is hot.
	hitsBefore := sess.historyCacheHits.Load()
	if _, err := sess.GetMessages(); err != nil {
		t.Fatalf("warm check: %v", err)
	}
	if sess.historyCacheHits.Load() != hitsBefore+1 {
		t.Fatalf("expected cache hit before bypass test")
	}

	sdb, err := mt.SessionDBFor(tid)
	if err != nil {
		t.Fatalf("SessionDBFor: %v", err)
	}

	// 1. Direct SQL INSERT bypassing TenantSession completely.
	_, err = sdb.Conn().Exec(`
		INSERT INTO session_messages (tenant_id, role, content, display_only, record_type, created_at)
		VALUES (?, 'user', 'direct-sql-insert', 0, 'message', '2026-12-06T04:00:00Z')
	`, tid)
	if err != nil {
		t.Fatalf("direct SQL INSERT: %v", err)
	}
	got, err = sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages after direct SQL INSERT: %v", err)
	}
	if len(got) != 3 || got[2].Content != "direct-sql-insert" {
		t.Fatalf("cache failed to detect direct SQL INSERT: %+v", got)
	}
	assertMessagesEqualReplay(t, sess, got)

	// 2. Direct SQL DELETE of an EARLIER row (MAX(id) stays unchanged, only COUNT(*) drops!).
	if _, err := sdb.Conn().Exec(`DELETE FROM session_messages WHERE tenant_id = ? AND id = ?`, tid, id1); err != nil {
		t.Fatalf("direct SQL DELETE earlier row: %v", err)
	}
	got, err = sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages after direct SQL DELETE earlier row: %v", err)
	}
	if len(got) != 2 || got[0].ID != id2 {
		t.Fatalf("cache failed to detect direct SQL DELETE of earlier row: %+v", got)
	}
	assertMessagesEqualReplay(t, sess, got)

	// 3. Direct write via sess.SessionService().AppendStructuredMessage (kind=answer -> active; kind=event -> hidden).
	svc := sess.SessionService()
	if _, _, err := svc.AppendStructuredMessage(tid, sqlite.StructuredMessage{
		ChatID:  "chat-cache",
		Kind:    sqlite.StructuredKindAnswer,
		Content: "structured-answer",
	}); err != nil {
		t.Fatalf("AppendStructuredMessage(answer): %v", err)
	}
	got, err = sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages after AppendStructuredMessage(answer): %v", err)
	}
	if len(got) != 3 || got[2].Content != "structured-answer" {
		t.Fatalf("cache failed to detect AppendStructuredMessage(answer): %+v", got)
	}
	assertMessagesEqualReplay(t, sess, got)

	if _, _, err := svc.AppendStructuredMessage(tid, sqlite.StructuredMessage{
		ChatID:  "chat-cache",
		Kind:    sqlite.StructuredKindEvent,
		Content: "structured-event-hidden",
	}); err != nil {
		t.Fatalf("AppendStructuredMessage(event): %v", err)
	}
	got, err = sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages after AppendStructuredMessage(event): %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("structured event should stay hidden from active view: %+v", got)
	}
	assertMessagesEqualReplay(t, sess, got)

	// 4. Direct compress snapshot via SessionServiceFor (bypassing TenantSession).
	directSvc, err := mt.SessionServiceFor(tid)
	if err != nil {
		t.Fatalf("SessionServiceFor: %v", err)
	}
	if _, err := directSvc.AppendContextSnapshot(tid, sqlite.HistoryRecordCompress, []llm.ChatMessage{
		{Role: "user", Content: "[Compacted context] direct compress"},
	}); err != nil {
		t.Fatalf("direct AppendContextSnapshot: %v", err)
	}
	got, err = sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages after direct compress: %v", err)
	}
	if len(got) != 1 || got[0].Content != "[Compacted context] direct compress" {
		t.Fatalf("cache failed to detect direct compress snapshot: %+v", got)
	}
	assertMessagesEqualReplay(t, sess, got)

	// 5. Direct Clear via SessionServiceFor.
	if err := directSvc.Clear(tid); err != nil {
		t.Fatalf("direct Clear: %v", err)
	}
	got, err = sess.GetMessages()
	if err != nil {
		t.Fatalf("GetMessages after direct Clear: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("cache failed to detect direct Clear: %+v", got)
	}
}

func TestHistoryCache_ConcurrentRace(t *testing.T) {
	mt, sess := newTestHistoryCacheSession(t)
	tid := sess.TenantID()

	if _, err := sess.AppendMessage(llm.NewUserMessage("seed")); err != nil {
		t.Fatalf("seed AppendMessage: %v", err)
	}
	if _, err := sess.GetMessages(); err != nil {
		t.Fatalf("initial GetMessages: %v", err)
	}

	directSvc, err := mt.SessionServiceFor(tid)
	if err != nil {
		t.Fatalf("SessionServiceFor: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 32)

	// Readers hammering GetMessages concurrently.
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				msgs, err := sess.GetMessages()
				if err != nil {
					errCh <- fmt.Errorf("GetMessages: %w", err)
					return
				}
				// Verify monotonic IDs and mutate returned copy to test isolation under race.
				var prevID int64
				for j := range msgs {
					if msgs[j].ID <= prevID {
						errCh <- fmt.Errorf("non-monotonic IDs in GetMessages: prev=%d cur=%d", prevID, msgs[j].ID)
						return
					}
					prevID = msgs[j].ID
					msgs[j].Content = "mutated"
				}
			}
		}()
	}

	// Writers via TenantSession.AppendMessage / AppendMessages / AppendCommandRow.
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if _, err := sess.AppendMessage(llm.ChatMessage{
					Role:    "user",
					Content: fmt.Sprintf("w%d-m%d", worker, i),
				}); err != nil {
					errCh <- fmt.Errorf("AppendMessage: %w", err)
					return
				}
				if i%4 == 0 {
					if _, err := sess.AppendMessages([]llm.ChatMessage{
						{Role: "assistant", Content: fmt.Sprintf("w%d-b%d", worker, i)},
						{Role: "assistant", Content: "display", DisplayOnly: true},
					}); err != nil {
						errCh <- fmt.Errorf("AppendMessages: %w", err)
						return
					}
				}
				if i%5 == 0 {
					if _, err := sess.AppendCommandRow("user", "!pwd"); err != nil {
						errCh <- fmt.Errorf("AppendCommandRow: %w", err)
						return
					}
				}
			}
		}(w)
	}

	// External bypass writer via directSvc.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			if _, err := directSvc.AppendMessage(tid, llm.NewUserMessage(fmt.Sprintf("bypass-%d", i))); err != nil {
				errCh <- fmt.Errorf("direct AppendMessage: %w", err)
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Final state must match authoritative Replay() 100%.
	finalMsgs, err := sess.GetMessages()
	if err != nil {
		t.Fatalf("final GetMessages: %v", err)
	}
	assertMessagesEqualReplay(t, sess, finalMsgs)
}

func BenchmarkTenantSession_GetMessages_Cached(b *testing.B) {
	dbPath := filepath.Join(b.TempDir(), "bench_history_cache.db")
	mt, err := NewMultiTenant(dbPath, WithMemoryProvider("none"))
	if err != nil {
		b.Fatalf("NewMultiTenant: %v", err)
	}
	defer func() { _ = mt.Close() }()

	sess, err := mt.GetOrCreateSession("web", "bench-chat")
	if err != nil {
		b.Fatalf("GetOrCreateSession: %v", err)
	}

	// Seed 200 realistic messages (~2KB tool outputs + assistant tool calls ≈ 300KB history).
	payload := strings.Repeat("line of realistic tool output from shell execution\n", 40)
	batch := make([]llm.ChatMessage, 0, 200)
	for i := 0; i < 50; i++ {
		turn := uint64(i + 1)
		batch = append(batch,
			llm.ChatMessage{Role: "user", Content: fmt.Sprintf("user prompt turn %d", i), TurnID: turn},
			llm.ChatMessage{
				Role:             "assistant",
				Content:          "running command",
				ReasoningContent: "checking workspace state",
				ToolCalls:        []llm.ToolCall{{ID: fmt.Sprintf("call_%d", i), Name: "Shell", Arguments: `{"cmd":"go test ./..."}`}},
				TurnID:           turn,
				Iteration:        1,
			},
			llm.ChatMessage{
				Role:          "tool",
				Content:       payload,
				ToolCallID:    fmt.Sprintf("call_%d", i),
				ToolName:      "Shell",
				ToolArguments: `{"cmd":"go test ./..."}`,
				TurnID:        turn,
				Iteration:     1,
			},
			llm.ChatMessage{Role: "assistant", Content: fmt.Sprintf("completed turn %d summary", i), TurnID: turn, Iteration: 2},
		)
	}
	if _, err := sess.AppendMessages(batch); err != nil {
		b.Fatalf("seed AppendMessages: %v", err)
	}

	b.Run("Cold_UncachedReplay", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			sess.invalidateHistoryCache()
			msgs, err := sess.GetMessages()
			if err != nil {
				b.Fatalf("GetMessages: %v", err)
			}
			if len(msgs) != 200 {
				b.Fatalf("unexpected len %d", len(msgs))
			}
		}
	})

	b.Run("Warm_CachedHit", func(b *testing.B) {
		// Prime cache once.
		if msgs, err := sess.GetMessages(); err != nil || len(msgs) != 200 {
			b.Fatalf("prime GetMessages: len=%d err=%v", len(msgs), err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			msgs, err := sess.GetMessages()
			if err != nil {
				b.Fatalf("GetMessages: %v", err)
			}
			if len(msgs) != 200 {
				b.Fatalf("unexpected len %d", len(msgs))
			}
		}
	})
}
