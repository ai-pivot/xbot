package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"xbot/llm"
	"xbot/storage/internal"
)

const contextSnapshotVersion = 1

func isControlRecordType(recordType HistoryRecordType) bool {
	switch recordType {
	case HistoryRecordCompress, HistoryRecordPrune, HistoryRecordContextEdit,
		HistoryRecordAskQuestion, HistoryRecordAskAnswer, HistoryRecordMask:
		return true
	default:
		return false
	}
}

type historyExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

type historyQueryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

type historyQueryExecer interface {
	historyExecer
	historyQueryer
}

type immediateHistoryConn struct {
	ctx  context.Context
	conn *sql.Conn
}

func (c *immediateHistoryConn) Exec(query string, args ...any) (sql.Result, error) {
	return c.conn.ExecContext(c.ctx, query, args...)
}

func (c *immediateHistoryConn) Query(query string, args ...any) (*sql.Rows, error) {
	return c.conn.QueryContext(c.ctx, query, args...)
}

func (c *immediateHistoryConn) QueryRow(query string, args ...any) *sql.Row {
	return c.conn.QueryRowContext(c.ctx, query, args...)
}

// splitHistoryStore implements historyQueryExecer with split read/write phases:
// reads go to a plain pooled connection (**no SQLite write lock held**), and the
// write transaction is opened lazily — only on the first Exec — as a short
// BEGIN IMMEDIATE.
//
// Why this is safe (2026-09-18 P0, "缩短写事务"):
//   - Validation atomicity comes from the process-wide gate (db.writeMu), which
//     every write path holds for its whole operation — no in-process writer can
//     interleave between the read/validation phase and the writes. That is the
//     same guarantee the old "replay inside BEGIN IMMEDIATE" provided.
//   - The SQLite write lock now covers ONLY the writes: hold time drops from
//     O(history length) (replay/validation reads) to O(rows written), so the
//     collision probability no longer grows with database size (user report:
//     SQLITE_BUSY frequency rising with uptime).
//   - A validation failure opens NO write transaction at all (the old code
//     opened an empty BEGIN IMMEDIATE and held the write lock for nothing).
//
// ⛔ Precondition: the caller's fn must be strictly READ-THEN-WRITE (no read may
// depend on this transaction's own uncommitted writes). RewindToHistoryID is
// READ→WRITE→READ and therefore keeps using withImmediateHistoryWrite.
type splitHistoryStore struct {
	ctx   context.Context
	pool  *sql.DB
	read  *sql.Conn
	write *sql.Conn
	begun bool
}

func (c *splitHistoryStore) Query(query string, args ...any) (*sql.Rows, error) {
	return c.read.QueryContext(c.ctx, query, args...)
}

func (c *splitHistoryStore) QueryRow(query string, args ...any) *sql.Row {
	return c.read.QueryRowContext(c.ctx, query, args...)
}

func (c *splitHistoryStore) Exec(query string, args ...any) (sql.Result, error) {
	if !c.begun {
		conn, err := c.pool.Conn(c.ctx)
		if err != nil {
			return nil, fmt.Errorf("acquire history write connection: %w", err)
		}
		if _, err := conn.ExecContext(c.ctx, "BEGIN IMMEDIATE"); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("begin immediate history write: %w", err)
		}
		c.write, c.begun = conn, true
	}
	return c.write.ExecContext(c.ctx, query, args...)
}

// commit commits the lazily-opened write transaction (no-op when the operation
// turned out to be read-only, e.g. a validation error).
func (c *splitHistoryStore) commit() error {
	if !c.begun {
		return nil
	}
	if _, err := c.write.ExecContext(c.ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit history write: %w", err)
	}
	c.begun = false
	return nil
}

// cleanup rolls back an uncommitted write transaction and returns the write
// connection to the pool. Idempotent — always deferred by the driver.
func (c *splitHistoryStore) cleanup() {
	if c.write == nil {
		return
	}
	if c.begun {
		_, _ = c.write.ExecContext(c.ctx, "ROLLBACK")
		c.begun = false
	}
	_ = c.write.Close()
}

// withSplitHistoryWrite is the shortened-transaction driver: reads (replay /
// validation) run on a pooled read connection WITHOUT the SQLite write lock;
// writes open a short IMMEDIATE transaction lazily. Process-wide atomicity comes
// from db.writeMu, held across both phases.
func (s *SessionService) withSplitHistoryWrite(fn func(historyQueryExecer) error) error {
	pool, err := s.conn()
	if err != nil {
		return err
	}
	ctx := context.Background()
	// Gate BEFORE taking pooled connections: waiting writers must not pin
	// connections (the pool has only 4).
	mu := s.db.writeMutex()
	mu.Lock()
	defer mu.Unlock()

	readConn, err := pool.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire history read connection: %w", err)
	}
	defer func() { _ = readConn.Close() }()

	store := &splitHistoryStore{ctx: ctx, pool: pool, read: readConn}
	defer store.cleanup()
	if err := fn(store); err != nil {
		return err
	}
	return store.commit()
}

// withImmediateHistoryWrite binds the whole semantic operation to one SQLite
// connection and acquires the write lock before any replay or validation read.
//
// ⛔ The ENTIRE BEGIN..COMMIT window holds the process-wide write gate
// (db.writeMu). SQLite allows exactly one writer, and the modernc driver can
// return SQLITE_BUSY on the write-lock acquisition path WITHOUT consulting
// busy_timeout (see db.writeMu). Serializing in-process removes the collision
// at the SOURCE — no retries, no fallbacks. 2026-09-18 P0: a transient lock
// used to abort a whole SubAgent turn (20 iterations lost).
func (s *SessionService) withImmediateHistoryWrite(fn func(historyQueryExecer) error) error {
	db, err := s.conn()
	if err != nil {
		return err
	}
	ctx := context.Background()
	// Gate BEFORE taking a pooled connection: waiting writers must not pin
	// connections (the pool has only 4).
	mu := s.db.writeMutex()
	mu.Lock()
	defer mu.Unlock()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire history write connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin immediate history write: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
		}
	}()
	store := &immediateHistoryConn{ctx: ctx, conn: conn}
	if err := fn(store); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit history write: %w", err)
	}
	committed = true
	return nil
}

func appendMessageWith(execer historyExecer, tenantID int64, msg llm.ChatMessage) (int64, error) {
	// 写入侧脱敏（W4）：会话库是 LLM 上下文的回放源，也是记忆自动抽取（W1）的上游源头。
	// INSERT 一次绑定**四个**可能承载凭据的字符串列，逐个在绑定前洗：
	//   content / tool_arguments / tool_calls（洗每个 Arguments）/ detail（+ reasoning_content）。
	// 这是行为变更（回放时模型看到的是 ***，不再是原凭据）—— 兵部 ORDER §5.1 的口径 (a)。
	//
	// ⛔ 明确**不动**的列及理由（防后人"顺手也洗了"）：
	//   - reasoning_items：Responses API 的 encrypted_content 必须原样回传，洗了直接破 API 语义；
	//   - tool_call_id / tool_name / role / 时间戳：结构性字段，不是内容，动了会断关联与回放。
	// 2026-11-10 用户裁定：**存储原版**。脱敏只在「出站到前端/飞书」时做，
	// 落库必须保持原文 —— 模型回放需要真值（原 §5.1 口径 (a)「回放时模型看到 ***」
	// 已作废）。此前这里是写入侧脱敏的 4 处调用点。
	content := msg.Content
	toolArguments := msg.ToolArguments
	detail := msg.Detail
	reasoningContent := msg.ReasoningContent
	var toolCallsJSON sql.NullString
	if len(msg.ToolCalls) > 0 {
		// tool_calls 是同一批参数的又一份副本（每个 ToolCall.Arguments 是一段 JSON）。
		// **深拷贝后再洗**：绝不原地改 msg.ToolCalls —— 调用方持有该切片，内存侧与
		// 下一轮 LLM 请求都读它。llm.ToolCall 全是值类型字段，copy 即深拷贝；
		// 只洗 Arguments，name/id 不动。
		// 存储原版：直接序列化调用方传入的 ToolCalls（不再逐 Arguments 洗）。
		redactedCalls := make([]llm.ToolCall, len(msg.ToolCalls))
		copy(redactedCalls, msg.ToolCalls)
		for i := range redactedCalls {
			_ = i
			// 存储原版：不再洗 Arguments（2026-11-10 用户裁定）
		}
		data, err := json.Marshal(redactedCalls)
		if err != nil {
			return 0, fmt.Errorf("marshal tool_calls: %w", err)
		}
		toolCallsJSON = sql.NullString{String: string(data), Valid: true}
	}
	ts := msg.Timestamp
	if ts.IsZero() {
		ts = time.Now()
	}
	displayOnly := 0
	if msg.DisplayOnly {
		displayOnly = 1
	}
	// Internal = 模型侧载体（如 view_image 的多模态注入）：进 LLM 上下文，但
	// 绝不渲染成用户可见消息（与 display_only 相反，见 llm.ChatMessage.Internal）。
	internalOnly := 0
	if msg.Internal {
		internalOnly = 1
	}
	// Responses API reasoning items（含 encrypted_content）——必须原样回传，
	// 因此随消息一起持久化（见 llm/openai_responses.go 与 v66 迁移）。
	reasoningItemsJSON, err := marshalReasoningItems(msg.ReasoningItems)
	if err != nil {
		return 0, err
	}
	result, err := execer.Exec(`
		INSERT INTO session_messages
		(tenant_id, role, content, tool_call_id, tool_name, tool_arguments, tool_calls,
		 detail, display_only, internal_only, reasoning_content, reasoning_items, record_type, record_data,
		 group_id, sender_type, sender_id, sender_name, created_at, turn_id, iteration)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'message', ?, ?, ?, ?, ?, ?, ?, ?)
	`, tenantID, msg.Role, content, msg.ToolCallID, msg.ToolName, toolArguments,
		toolCallsJSON, detail, displayOnly, internalOnly, reasoningContent, reasoningItemsJSON,
		msg.RecordData, msg.GroupID, msg.SenderType, msg.SenderID, msg.SenderName,
		canonicalTimestamp(ts), msg.TurnID, msg.Iteration)
	if err != nil {
		return 0, fmt.Errorf("insert session message: %w", err)
	}
	historyID, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("read inserted history id: %w", err)
	}
	if !msg.DisplayOnly && !msg.Internal {
		switch {
		case msg.Role == "user":
			if _, err := appendTimelineBlockWith(execer, tenantID, TimelineBlock{
				TenantID:    tenantID,
				TurnID:      msg.TurnID,
				Iteration:   msg.Iteration,
				BlockKind:   TimelineBlockUser,
				HistoryID:   historyID,
				SummaryJSON: marshalTimelineJSON(timelineSummaryPayload{Role: "user", Content: content}, "{}"),
				CreatedAt:   ts,
			}); err != nil {
				return 0, err
			}
		case msg.Role == "assistant" && len(msg.ToolCalls) == 0 && strings.TrimSpace(content) != "":
			if _, err := appendTimelineBlockWith(execer, tenantID, TimelineBlock{
				TenantID:    tenantID,
				TurnID:      msg.TurnID,
				Iteration:   msg.Iteration,
				BlockKind:   TimelineBlockAssistantReply,
				HistoryID:   historyID,
				SummaryJSON: marshalTimelineJSON(timelineSummaryPayload{Role: "assistant", Content: content}, "{}"),
				CreatedAt:   ts,
			}); err != nil {
				return 0, err
			}
		}
	}
	return historyID, nil
}

func (s *SessionService) appendMessage(tenantID int64, msg llm.ChatMessage) (int64, error) {
	conn, err := s.conn()
	if err != nil {
		return 0, err
	}
	return appendMessageWith(conn, tenantID, msg)
}

// AppendCommandMessage 持久化一行命令行（`!cmd` / slash 的输入或输出）。
//
// 命令没有 turn（不走 processMessage），但**必须落库**，否则刷新即消失（用户报告
// 2026-09-21：「为什么 !cmd 消息的输入输出在页面刷新之后就消失了？」—— 刷新 = 从 DB
// 重建渲染状态，而命令此前只活在内存里）。落库语义（三件套）：
//   - record_type='command' ⇒ 展示回放包含它、LLM 回放跳过（replayWith 只认 'message'）；
//   - display_only=1 ⇒ 第二道保险（LLM 侧 display_only=0 过滤同样排除它）；
//   - turn_id=0 ⇒ 命令按设计无 turn；前端靠 protocol.HistoryMessage.Standalone +
//     AnchorTurnID（转换层按"走到该行时已知的最新 turn"计算）把它插回原位。
func (s *SessionService) AppendCommandMessage(tenantID int64, role, content string) (int64, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	now := time.Now()
	var historyID int64
	err := s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		res, err := store.Exec(`
			INSERT INTO session_messages
			(tenant_id, role, content, display_only, record_type, created_at, turn_id)
			VALUES (?, ?, ?, 1, 'command', ?, 0)
		`, tenantID, role, content, canonicalTimestamp(now))
		if err != nil {
			return fmt.Errorf("insert command history row: %w", err)
		}
		historyID, err = res.LastInsertId()
		if err != nil {
			return fmt.Errorf("read inserted command history id: %w", err)
		}
		_, err = appendTimelineBlockWith(store, tenantID, TimelineBlock{
			TenantID:    tenantID,
			BlockKind:   TimelineBlockCommand,
			HistoryID:   historyID,
			SummaryJSON: marshalTimelineJSON(timelineSummaryPayload{Role: role, Content: content}, "{}"),
			CreatedAt:   now,
		})
		return err
	})
	return historyID, err
}

func (s *SessionService) AppendMessage(tenantID int64, msg llm.ChatMessage) (int64, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	return s.appendMessage(tenantID, msg)
}

// AppendMessages atomically appends a related message batch.
func (s *SessionService) AppendMessages(tenantID int64, messages []llm.ChatMessage) ([]int64, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	var ids []int64
	err := s.withSplitHistoryWrite(func(store historyQueryExecer) error {
		ids = make([]int64, len(messages))
		for i, msg := range messages {
			id, err := appendMessageWith(store, tenantID, msg)
			if err != nil {
				return fmt.Errorf("append message batch item %d: %w", i, err)
			}
			ids[i] = id
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// AppendMessagesAndAskQuestion atomically persists an AskUser tool exchange and
// its pending-question control record. A failed control insert rolls back the
// entire message batch, so restart can never observe a half-created prompt.
func (s *SessionService) AppendMessagesAndAskQuestion(tenantID int64, messages []llm.ChatMessage, metadata map[string]string) ([]int64, int64, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()

	toolIndex := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "tool" && messages[i].ToolName == "AskUser" {
			toolIndex = i
			break
		}
	}
	if toolIndex < 0 {
		return nil, 0, fmt.Errorf("append AskUser question: message batch has no AskUser tool result")
	}
	var ids []int64
	var questionID int64
	err := s.withSplitHistoryWrite(func(store historyQueryExecer) error {
		ids = make([]int64, len(messages))
		for i, msg := range messages {
			id, err := appendMessageWith(store, tenantID, msg)
			if err != nil {
				return fmt.Errorf("append AskUser message batch item %d: %w", i, err)
			}
			ids[i] = id
		}
		qID, err := appendAskQuestionWith(store, tenantID, ids[toolIndex], metadata)
		if err != nil {
			return err
		}
		questionID = qID
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return ids, questionID, nil
}

func (s *SessionService) AppendControl(tenantID int64, recordType HistoryRecordType, targetHistoryID int64, data any) (int64, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	return s.appendControlLocked(tenantID, recordType, targetHistoryID, data)
}

func (s *SessionService) appendControlLocked(tenantID int64, recordType HistoryRecordType, targetHistoryID int64, data any) (int64, error) {
	var historyID int64
	err := s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		var err error
		historyID, err = appendControlWith(store, tenantID, recordType, targetHistoryID, data)
		return err
	})
	return historyID, err
}

func appendControlWith(store historyQueryExecer, tenantID int64, recordType HistoryRecordType, targetHistoryID int64, data any) (int64, error) {
	if !isControlRecordType(recordType) {
		return 0, fmt.Errorf("unknown history record type %q", recordType)
	}
	if recordType == HistoryRecordCompress || recordType == HistoryRecordPrune ||
		recordType == HistoryRecordAskQuestion || recordType == HistoryRecordAskAnswer || recordType == HistoryRecordMask {
		return 0, fmt.Errorf("history record type %q requires its atomic append method", recordType)
	}
	if targetHistoryID != 0 {
		var exists int
		if err := store.QueryRow(`SELECT 1 FROM session_messages WHERE tenant_id = ? AND id = ?`, tenantID, targetHistoryID).Scan(&exists); err != nil {
			if err == sql.ErrNoRows {
				return 0, fmt.Errorf("target history_id %d does not exist for tenant %d", targetHistoryID, tenantID)
			}
			return 0, fmt.Errorf("validate target history_id %d: %w", targetHistoryID, err)
		}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return 0, fmt.Errorf("marshal %s history data: %w", recordType, err)
	}
	if recordType == HistoryRecordContextEdit {
		var mutations MessageMutations
		if err := json.Unmarshal(raw, &mutations); err != nil {
			return 0, fmt.Errorf("decode context edit targets: %w", err)
		}
		if len(mutations.Mutations) == 0 {
			return 0, fmt.Errorf("context edit has no mutations")
		}
		replay, err := replayWith(store, tenantID)
		if err != nil {
			return 0, err
		}
		for _, mutation := range mutations.Mutations {
			var exists int
			if mutation.TargetHistoryID == 0 {
				return 0, fmt.Errorf("context edit target has no history_id")
			}
			if err := store.QueryRow(`SELECT 1 FROM session_messages WHERE tenant_id = ? AND id = ?`, tenantID, mutation.TargetHistoryID).Scan(&exists); err != nil {
				if err == sql.ErrNoRows {
					return 0, fmt.Errorf("context edit target history_id %d does not exist for tenant %d", mutation.TargetHistoryID, tenantID)
				}
				return 0, fmt.Errorf("validate context edit target %d: %w", mutation.TargetHistoryID, err)
			}
			if activeMessageIndexOccurrence(replay.Messages, mutation.TargetHistoryID, mutation.TargetOccurrence) < 0 {
				return 0, fmt.Errorf("context edit target history_id %d is not active", mutation.TargetHistoryID)
			}
		}
	}
	result, err := store.Exec(`
		INSERT INTO session_messages
		(tenant_id, role, content, display_only, record_type, target_history_id, record_data, created_at)
		VALUES (?, 'control', '', 1, ?, NULLIF(?, 0), ?, ?)
	`, tenantID, recordType, targetHistoryID, string(raw), canonicalTimestamp(time.Now()))
	if err != nil {
		return 0, fmt.Errorf("append %s history record: %w", recordType, err)
	}
	historyID, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("read inserted history id: %w", err)
	}
	return historyID, nil
}

// BuildValidatedContextSnapshot filters system/display-only messages, validates
// every non-zero history_id occurrence against replay.Messages, verifies any
// pending AskUser tool target is retained, and builds the ContextSnapshot payload.
// Exported so lineageSessionStore validates branched snapshots against the full
// stitched replay with the exact same rules as single-DB SQLite.
func BuildValidatedContextSnapshot(replay *ReplayResult, recordType HistoryRecordType, messages []llm.ChatMessage) (ContextSnapshot, error) {
	if recordType != HistoryRecordCompress && recordType != HistoryRecordPrune {
		return ContextSnapshot{}, fmt.Errorf("record type %q does not accept a context snapshot", recordType)
	}
	active := make([]llm.ChatMessage, 0, len(messages))
	historyIDs := make([]int64, 0, len(messages))
	occurrences := make(map[int64]int)
	for _, msg := range messages {
		if msg.Role != "system" && !msg.DisplayOnly {
			if msg.ID != 0 {
				occurrence := occurrences[msg.ID]
				if activeMessageIndexOccurrence(replay.Messages, msg.ID, occurrence) < 0 {
					return ContextSnapshot{}, fmt.Errorf("%s snapshot history_id %d occurrence %d is not active", recordType, msg.ID, occurrence)
				}
				occurrences[msg.ID] = occurrence + 1
			}
			active = append(active, msg)
			historyIDs = append(historyIDs, msg.ID)
		}
	}
	if replay.PendingAskUser != nil && activeMessageIndex(active, replay.PendingAskUser.ToolHistoryID) < 0 {
		return ContextSnapshot{}, fmt.Errorf("%s snapshot removes pending AskUser tool target %d", recordType, replay.PendingAskUser.ToolHistoryID)
	}
	return ContextSnapshot{
		Version:        contextSnapshotVersion,
		Messages:       active,
		HistoryIDs:     historyIDs,
		PendingAskUser: clonePendingAskUser(replay.PendingAskUser),
	}, nil
}

// ValidateContextEditData marshals and validates a HistoryRecordContextEdit
// payload against replay.Messages. Exported for lineageSessionStore.
func ValidateContextEditData(replay *ReplayResult, data any) (json.RawMessage, []int64, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal %s history data: %w", HistoryRecordContextEdit, err)
	}
	var mutations MessageMutations
	if err := json.Unmarshal(raw, &mutations); err != nil {
		return nil, nil, fmt.Errorf("decode context edit targets: %w", err)
	}
	if len(mutations.Mutations) == 0 {
		return nil, nil, fmt.Errorf("context edit has no mutations")
	}
	targetIDs := make([]int64, 0, len(mutations.Mutations))
	for _, mutation := range mutations.Mutations {
		if mutation.TargetHistoryID == 0 {
			return nil, nil, fmt.Errorf("context edit target has no history_id")
		}
		if activeMessageIndexOccurrence(replay.Messages, mutation.TargetHistoryID, mutation.TargetOccurrence) < 0 {
			return nil, nil, fmt.Errorf("context edit target history_id %d is not active", mutation.TargetHistoryID)
		}
		targetIDs = append(targetIDs, mutation.TargetHistoryID)
	}
	return raw, targetIDs, nil
}

func (s *SessionService) AppendContextSnapshot(tenantID int64, recordType HistoryRecordType, messages []llm.ChatMessage) (int64, error) {
	return s.AppendContextSnapshotAt(tenantID, recordType, 0, 0, messages)
}

func (s *SessionService) AppendContextSnapshotAt(tenantID int64, recordType HistoryRecordType, turnID uint64, afterIter int, messages []llm.ChatMessage) (int64, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	if recordType != HistoryRecordCompress && recordType != HistoryRecordPrune {
		return 0, fmt.Errorf("record type %q does not accept a context snapshot", recordType)
	}
	var historyID int64
	err := s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		replay, err := replayWith(store, tenantID)
		if err != nil {
			return err
		}
		snapshot, err := BuildValidatedContextSnapshot(replay, recordType, messages)
		if err != nil {
			return err
		}
		historyID, err = appendSnapshotWith(store, tenantID, recordType, turnID, afterIter, snapshot)
		return err
	})
	return historyID, err
}

// AppendValidatedContextSnapshotAt appends a pre-validated ContextSnapshot to
// the leaf DB without re-running leaf-only replayWith validation. Used by
// lineageSessionStore after validating against the full stitched lineage replay.
func (s *SessionService) AppendValidatedContextSnapshotAt(tenantID int64, recordType HistoryRecordType, turnID uint64, afterIter int, snapshot ContextSnapshot) (int64, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	if recordType != HistoryRecordCompress && recordType != HistoryRecordPrune {
		return 0, fmt.Errorf("record type %q does not accept a context snapshot", recordType)
	}
	var historyID int64
	err := s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		var err error
		historyID, err = appendSnapshotWith(store, tenantID, recordType, turnID, afterIter, snapshot)
		return err
	})
	return historyID, err
}

// AppendValidatedControl appends a lineage-validated control record (such as
// HistoryRecordContextEdit referencing an inherited ancestor row) to the leaf DB.
func (s *SessionService) AppendValidatedControl(tenantID int64, recordType HistoryRecordType, targetHistoryID int64, data any) (int64, error) {
	if !isControlRecordType(recordType) {
		return 0, fmt.Errorf("unknown history record type %q", recordType)
	}
	if recordType == HistoryRecordCompress || recordType == HistoryRecordPrune ||
		recordType == HistoryRecordAskQuestion || recordType == HistoryRecordAskAnswer || recordType == HistoryRecordMask {
		return 0, fmt.Errorf("history record type %q requires its atomic append method", recordType)
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return 0, fmt.Errorf("marshal %s history data: %w", recordType, err)
	}
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	var historyID int64
	err = s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		result, err := store.Exec(`
			INSERT INTO session_messages
			(tenant_id, role, content, display_only, record_type, target_history_id, record_data, created_at)
			VALUES (?, 'control', '', 1, ?, NULLIF(?, 0), ?, ?)
		`, tenantID, recordType, targetHistoryID, string(raw), canonicalTimestamp(time.Now()))
		if err != nil {
			return fmt.Errorf("append %s history record: %w", recordType, err)
		}
		historyID, err = result.LastInsertId()
		if err != nil {
			return fmt.Errorf("read inserted history id: %w", err)
		}
		return nil
	})
	return historyID, err
}

// AppendValidatedAskAnswer atomically appends an ask_answer control record (and
// optional answer user message) for a lineage-validated inherited AskUser question.
func (s *SessionService) AppendValidatedAskAnswer(tenantID int64, questionHistoryID, toolHistoryID int64, answer string, answerMsg *llm.ChatMessage) (int64, error) {
	if questionHistoryID <= 0 || toolHistoryID <= 0 {
		return 0, fmt.Errorf("AskUser question is no longer pending")
	}
	payload, err := json.Marshal(AskAnswerRecord{Answer: answer, ToolHistoryID: toolHistoryID})
	if err != nil {
		return 0, fmt.Errorf("marshal AskUser answer: %w", err)
	}
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	var historyID int64
	err = s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		result, err := store.Exec(`
			INSERT INTO session_messages
			(tenant_id, role, content, display_only, record_type, target_history_id, record_data, created_at)
			SELECT ?, 'control', '', 1, 'ask_answer', ?, ?, ?
			WHERE NOT EXISTS (
				SELECT 1 FROM session_messages
				WHERE tenant_id = ? AND record_type = 'ask_answer' AND target_history_id = ?
			)
		`, tenantID, questionHistoryID, string(payload), canonicalTimestamp(time.Now()),
			tenantID, questionHistoryID)
		if err != nil {
			return fmt.Errorf("append AskUser answer: %w", err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if rows != 1 {
			return fmt.Errorf("AskUser question is no longer pending")
		}
		id, err := result.LastInsertId()
		if err != nil {
			return fmt.Errorf("read AskUser answer history id: %w", err)
		}
		historyID = id
		if answerMsg != nil {
			if _, err := appendMessageWith(store, tenantID, *answerMsg); err != nil {
				return fmt.Errorf("append AskUser answer user message: %w", err)
			}
		}
		return nil
	})
	return historyID, err
}

func clonePendingAskUser(pending *PendingAskUser) *PendingAskUser {
	if pending == nil {
		return nil
	}
	clone := *pending
	if pending.Metadata != nil {
		clone.Metadata = make(map[string]string, len(pending.Metadata))
		for key, value := range pending.Metadata {
			clone.Metadata[key] = value
		}
	}
	return &clone
}

func appendSnapshotWith(execer historyExecer, tenantID int64, recordType HistoryRecordType, turnID uint64, afterIter int, snapshot ContextSnapshot) (int64, error) {
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return 0, fmt.Errorf("marshal %s history data: %w", recordType, err)
	}
	var markerContents []string
	for i, msg := range snapshot.Messages {
		if i < len(snapshot.HistoryIDs) && snapshot.HistoryIDs[i] == 0 &&
			strings.HasPrefix(msg.Content, "[Compacted context]") {
			markerContents = append(markerContents, msg.Content)
		}
	}
	now := time.Now()
	result, err := execer.Exec(`
		INSERT INTO session_messages
		(tenant_id, role, content, display_only, record_type, record_data, created_at, turn_id, iteration)
		VALUES (?, 'control', ?, 1, ?, ?, ?, ?, ?)
	`, tenantID, strconv.Itoa(len(markerContents)), recordType, string(raw), canonicalTimestamp(now), int64(turnID), afterIter)
	if err != nil {
		return 0, fmt.Errorf("append %s history record: %w", recordType, err)
	}
	historyID, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("read inserted history id: %w", err)
	}
	for _, mc := range markerContents {
		if _, err := appendTimelineBlockWith(execer, tenantID, TimelineBlock{
			TenantID:    tenantID,
			TurnID:      turnID,
			Iteration:   afterIter,
			BlockKind:   TimelineBlockCompaction,
			HistoryID:   historyID,
			SummaryJSON: marshalTimelineJSON(timelineSummaryPayload{Role: "system", Content: mc, AfterIteration: afterIter}, "{}"),
			CreatedAt:   now,
		}); err != nil {
			return 0, err
		}
	}
	return historyID, nil
}

func (s *SessionService) AppendAskQuestion(tenantID int64, metadata map[string]string) (int64, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	return s.appendAskQuestionLocked(tenantID, metadata)
}

func (s *SessionService) appendAskQuestionLocked(tenantID int64, metadata map[string]string) (int64, error) {
	var historyID int64
	err := s.withSplitHistoryWrite(func(store historyQueryExecer) error {
		var err error
		historyID, err = validateAndAppendAskQuestionWith(store, tenantID, metadata)
		return err
	})
	return historyID, err
}

func validateAndAppendAskQuestionWith(store historyQueryExecer, tenantID int64, metadata map[string]string) (int64, error) {
	replay, err := replayWith(store, tenantID)
	if err != nil {
		return 0, err
	}
	if replay.PendingAskUser != nil {
		return 0, fmt.Errorf("AskUser question %d is still pending", replay.PendingAskUser.HistoryID)
	}
	var toolHistoryID int64
	for i := len(replay.Messages) - 1; i >= 0; i-- {
		if replay.Messages[i].Role == "tool" && replay.Messages[i].ToolName == "AskUser" {
			toolHistoryID = replay.Messages[i].ID
			break
		}
	}
	if toolHistoryID == 0 {
		return 0, fmt.Errorf("append AskUser question: matching active tool result not found")
	}
	return appendAskQuestionWith(store, tenantID, toolHistoryID, metadata)
}

func appendAskQuestionWith(execer historyExecer, tenantID, toolHistoryID int64, metadata map[string]string) (int64, error) {
	payload, err := json.Marshal(AskQuestionRecord{Metadata: metadata, ToolHistoryID: toolHistoryID})
	if err != nil {
		return 0, fmt.Errorf("marshal AskUser question: %w", err)
	}
	result, err := execer.Exec(`
		INSERT INTO session_messages
		(tenant_id, role, content, display_only, record_type, target_history_id, record_data, created_at)
		SELECT ?, 'control', '', 1, 'ask_question', ?, ?, ?
		WHERE EXISTS (SELECT 1 FROM session_messages WHERE tenant_id = ? AND id = ?)
		AND NOT EXISTS (
			SELECT 1 FROM session_messages q
			WHERE q.tenant_id = ? AND q.record_type = 'ask_question'
			AND NOT EXISTS (
				SELECT 1 FROM session_messages a
				WHERE a.tenant_id = q.tenant_id AND a.record_type = 'ask_answer' AND a.target_history_id = q.id
			)
		)
	`, tenantID, toolHistoryID, string(payload), canonicalTimestamp(time.Now()), tenantID, toolHistoryID, tenantID)
	if err != nil {
		return 0, fmt.Errorf("append AskUser question: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if rows != 1 {
		return 0, fmt.Errorf("AskUser question is no longer valid or another question is pending")
	}
	historyID, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("read AskUser question history id: %w", err)
	}
	return historyID, nil
}

func (s *SessionService) AppendMasks(tenantID int64, mutations []MaskMutation) error {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	if len(mutations) == 0 {
		return nil
	}
	for _, mutation := range mutations {
		if mutation.TargetHistoryID == 0 {
			return fmt.Errorf("mask target has no history_id")
		}
	}
	raw, err := json.Marshal(MaskMutations{Mutations: mutations})
	if err != nil {
		return fmt.Errorf("marshal mask history data: %w", err)
	}
	return s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		replay, err := replayWith(store, tenantID)
		if err != nil {
			return err
		}
		for _, mutation := range mutations {
			if activeMessageIndexOccurrence(replay.Messages, mutation.TargetHistoryID, mutation.TargetOccurrence) < 0 {
				return fmt.Errorf("mask target history_id %d is not active", mutation.TargetHistoryID)
			}
		}
		result, err := store.Exec(`
				INSERT INTO session_messages
				(tenant_id, role, content, display_only, record_type, record_data, created_at)
				SELECT ?, 'control', '', 1, 'mask', ?, ?
				WHERE NOT EXISTS (
					SELECT 1 FROM json_each(json_extract(?, '$.mutations')) m
					WHERE NOT EXISTS (
						SELECT 1 FROM session_messages sm
						WHERE sm.tenant_id = ? AND sm.id = json_extract(m.value, '$.target_history_id')
					)
				)
			`, tenantID, string(raw), canonicalTimestamp(time.Now()), string(raw), tenantID)
		if err != nil {
			return fmt.Errorf("append mask history record: %w", err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("read mask append result: %w", err)
		}
		if rows != 1 {
			return fmt.Errorf("append mask history record: one or more targets do not exist")
		}
		return nil
	})
}

func (s *SessionService) AppendAskAnswer(tenantID int64, answer string) (int64, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	return s.appendAskAnswerLocked(tenantID, answer)
}

// AppendAskAnswerWithUserMessage atomically appends the ask_answer control record
// AND the answer user message in ONE immediate transaction. Crash-consistency:
// without this, a crash between the two separate writes leaves an ask_answer
// control (Replay clears PendingAskUser, rewrites tool content) but NO answer
// user row — history shows the answer only inside the tool message with no
// user anchor.
func (s *SessionService) AppendAskAnswerWithUserMessage(tenantID int64, answer string, answerMsg llm.ChatMessage) (int64, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	var historyID int64
	err := s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		id, err := validateAndAppendAskAnswerWith(store, tenantID, answer)
		if err != nil {
			return err
		}
		historyID = id
		if _, err := appendMessageWith(store, tenantID, answerMsg); err != nil {
			return fmt.Errorf("append AskUser answer user message: %w", err)
		}
		return nil
	})
	return historyID, err
}

func (s *SessionService) appendAskAnswerLocked(tenantID int64, answer string) (int64, error) {
	var historyID int64
	err := s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		var err error
		historyID, err = validateAndAppendAskAnswerWith(store, tenantID, answer)
		return err
	})
	return historyID, err
}

func validateAndAppendAskAnswerWith(store historyQueryExecer, tenantID int64, answer string) (int64, error) {
	replay, err := replayWith(store, tenantID)
	if err != nil {
		return 0, err
	}
	if replay.PendingAskUser == nil {
		return 0, fmt.Errorf("AskUser question is no longer pending")
	}
	records, err := getHistoryFromWith(store, tenantID, 0, 0, true)
	if err != nil {
		return 0, err
	}
	var toolHistoryID int64
	for _, record := range records {
		if record.HistoryID != replay.PendingAskUser.HistoryID {
			continue
		}
		var question AskQuestionRecord
		if err := json.Unmarshal(record.Data, &question); err != nil {
			return 0, fmt.Errorf("history_id %d: decode AskUser question: %w", record.HistoryID, err)
		}
		toolHistoryID = question.ToolHistoryID
		break
	}
	if toolHistoryID == 0 {
		return 0, fmt.Errorf("history_id %d: AskUser question has no tool target", replay.PendingAskUser.HistoryID)
	}
	payload, err := json.Marshal(AskAnswerRecord{Answer: answer, ToolHistoryID: toolHistoryID})
	if err != nil {
		return 0, fmt.Errorf("marshal AskUser answer: %w", err)
	}
	result, err := store.Exec(`
		INSERT INTO session_messages
		(tenant_id, role, content, display_only, record_type, target_history_id, record_data, created_at)
		SELECT ?, 'control', '', 1, 'ask_answer', ?, ?, ?
		WHERE NOT EXISTS (
			SELECT 1 FROM session_messages
			WHERE tenant_id = ? AND record_type = 'ask_answer' AND target_history_id = ?
		)
		AND EXISTS (
			SELECT 1 FROM session_messages q
			WHERE q.tenant_id = ? AND q.id = ? AND q.record_type = 'ask_question'
		)
		AND EXISTS (
			SELECT 1 FROM session_messages tool
			WHERE tool.tenant_id = ? AND tool.id = ?
		)
	`, tenantID, replay.PendingAskUser.HistoryID, string(payload), canonicalTimestamp(time.Now()),
		tenantID, replay.PendingAskUser.HistoryID, tenantID, replay.PendingAskUser.HistoryID, tenantID, toolHistoryID)
	if err != nil {
		return 0, fmt.Errorf("append AskUser answer: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if rows != 1 {
		return 0, fmt.Errorf("AskUser question is no longer pending")
	}
	historyID, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("read AskUser answer history id: %w", err)
	}
	return historyID, nil
}

func (s *SessionService) GetFullHistory(tenantID int64) ([]HistoryRecord, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	return s.getFullHistoryLocked(tenantID)
}

func (s *SessionService) getFullHistoryLocked(tenantID int64) ([]HistoryRecord, error) {
	return s.getHistoryFromLocked(tenantID, 0, true)
}

func (s *SessionService) getHistoryFromLocked(tenantID, fromHistoryID int64, decorate bool) ([]HistoryRecord, error) {
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}
	return getHistoryFromWith(conn, tenantID, fromHistoryID, 0, decorate)
}

// getHistoryFromWith loads history records for tenantID ordered by id ASC.
// fromHistoryID/toHistoryID bound the id range (0 = unbounded on that side).
func getHistoryFromWith(queryer historyQueryer, tenantID, fromHistoryID, toHistoryID int64, decorate bool) ([]HistoryRecord, error) {
	query := `
		SELECT id, record_type, COALESCE(target_history_id, 0), COALESCE(record_data, ''),
		       role, content, tool_call_id, tool_name, tool_arguments, tool_calls, detail,
		       reasoning_content, reasoning_items, display_only, internal_only, created_at, turn_id,
		       COALESCE(iteration, 0), COALESCE(context_tokens, 0),
		       COALESCE(kind, ''), COALESCE(correlation_id, ''), COALESCE(reply_to, ''),
		       COALESCE(structured_json, ''), COALESCE(direction, ''),
		       COALESCE(answered, 0), COALESCE(cancelled, 0)
		FROM session_messages WHERE tenant_id = ?`
	args := []any{tenantID}
	if fromHistoryID > 0 {
		query += ` AND id >= ?`
		args = append(args, fromHistoryID)
	}
	if toHistoryID > 0 {
		query += ` AND id < ?`
		args = append(args, toHistoryID)
	}
	query += ` ORDER BY id ASC`
	rows, err := queryer.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query full session history: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var records []HistoryRecord
	for rows.Next() {
		var record HistoryRecord
		var rawData, role, content, createdAt string
		var toolCallID, toolName, toolArguments, toolCallsJSON, detail, reasoning, reasoningItems sql.NullString
		var displayOnly int
		var internalOnly int
		var turnID sql.NullInt64
		var iterCol int
		var ctxTokCol int64
		var kind, correlationID, replyTo, structuredJSON, direction string
		var answered, cancelled int
		if err := rows.Scan(&record.HistoryID, &record.Type, &record.TargetHistoryID, &rawData,
			&role, &content, &toolCallID, &toolName, &toolArguments, &toolCallsJSON, &detail,
			&reasoning, &reasoningItems, &displayOnly, &internalOnly, &createdAt, &turnID, &iterCol, &ctxTokCol,
			&kind, &correlationID, &replyTo, &structuredJSON, &direction, &answered, &cancelled); err != nil {
			return nil, fmt.Errorf("scan history record: %w", err)
		}
		record.ContextTokens = ctxTokCol
		record.CreatedAt = internal.ParseTimestamp(createdAt)
		record.Data = json.RawMessage(rawData)
		if turnID.Valid && turnID.Int64 > 0 {
			record.TurnID = uint64(turnID.Int64)
		}
		record.Iteration = iterCol
		if record.Type == HistoryRecordMessage || record.Type == HistoryRecordCommand {
			record.Message = llm.ChatMessage{ID: record.HistoryID, Role: role, Content: content,
				DisplayOnly: displayOnly != 0, Internal: internalOnly != 0,
				CommandRow: record.Type == HistoryRecordCommand, Timestamp: record.CreatedAt,
				Iteration: iterCol, RecordData: rawData,
				Kind: kind, CorrelationID: correlationID, ReplyTo: replyTo,
				StructuredJSON: structuredJSON, Direction: direction,
				Answered: answered != 0, Cancelled: cancelled != 0}
			if turnID.Valid {
				record.Message.TurnID = uint64(turnID.Int64)
			}
			if toolCallID.Valid {
				record.Message.ToolCallID = toolCallID.String
			}
			if toolName.Valid {
				record.Message.ToolName = toolName.String
			}
			if toolArguments.Valid {
				record.Message.ToolArguments = toolArguments.String
			}
			if detail.Valid {
				record.Message.Detail = detail.String
			}
			if reasoning.Valid {
				record.Message.ReasoningContent = reasoning.String
			}
			if reasoningItems.Valid && reasoningItems.String != "" {
				if err := json.Unmarshal([]byte(reasoningItems.String), &record.Message.ReasoningItems); err != nil {
					return nil, fmt.Errorf("history_id %d: decode reasoning_items: %w", record.HistoryID, err)
				}
			}
			if toolCallsJSON.Valid && toolCallsJSON.String != "" {
				if err := json.Unmarshal([]byte(toolCallsJSON.String), &record.Message.ToolCalls); err != nil {
					return nil, fmt.Errorf("history_id %d: decode tool_calls: %w", record.HistoryID, err)
				}
			}
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate full session history: %w", err)
	}
	if decorate {
		decorateCompressionRanges(records)
	}
	return records, nil
}

// marshalReasoningItems 序列化 Responses API 的 reasoning items（空列表 ⇒ ""）。
// 它们必须**原样**回传给后续请求（见 llm/openai_responses.go），故随消息持久化。
func marshalReasoningItems(items []llm.ReasoningItem) (string, error) {
	if len(items) == 0 {
		return "", nil
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "", fmt.Errorf("marshal reasoning_items: %w", err)
	}
	return string(b), nil
}

func decorateCompressionRanges(records []HistoryRecord) {
	active := make([]int64, 0, len(records))
	byID := make(map[int64]int, len(records))
	for i := range records {
		record := &records[i]
		byID[record.HistoryID] = i
		switch record.Type {
		case HistoryRecordMessage:
			if !record.Message.DisplayOnly {
				active = append(active, record.HistoryID)
			}
		case HistoryRecordCompress, HistoryRecordPrune:
			var snapshot ContextSnapshot
			if err := json.Unmarshal(record.Data, &snapshot); err != nil || len(snapshot.HistoryIDs) != len(snapshot.Messages) {
				continue
			}
			kept := make(map[int64]struct{}, len(snapshot.HistoryIDs))
			next := make([]int64, 0, len(snapshot.HistoryIDs))
			for _, id := range snapshot.HistoryIDs {
				if id == 0 {
					id = record.HistoryID
				}
				kept[id] = struct{}{}
				next = append(next, id)
			}
			if record.Type == HistoryRecordCompress {
				source := make([]int64, 0, len(active))
				for _, id := range active {
					if _, ok := kept[id]; ok {
						continue
					}
					if idx, ok := byID[id]; ok {
						if records[idx].CompactedBy == 0 {
							records[idx].CompactedBy = record.HistoryID
						}
						// Public history exposes raw messages and compression markers
						// only. A prune snapshot may introduce a synthetic ID equal to
						// its hidden control row; do not leak that dangling relation.
						if records[idx].Type != HistoryRecordMessage && records[idx].Type != HistoryRecordCompress {
							continue
						}
					}
					source = append(source, id)
				}
				if len(source) > 0 {
					record.Compression = &CompressionRange{
						StartHistoryID: source[0], EndHistoryID: source[len(source)-1], SourceHistoryIDs: source,
					}
				}
			}
			active = next
		}
	}
}

// RewindToHistoryID validates a user node and atomically truncates that node
// plus every later record for the same tenant. The selected content is returned
// for the caller's existing edit/resend flow.
//
// v71（每会话一个 DB）：本方法只操作会话库表（session_messages +
// iteration_history）。tenant_state（主库表）的 token 水位恢复**拆出**——
// 返回 promptTokens，由调用方（TenantSession，持有主库 MemoryService）写
// tenant_state。跨库无法原子（SQLite ATTACH 事务复杂度不值当）：token 水位是
// 派生缓存（下一条用户消息的 SaveContextTokens 自愈），截断成功但水位写失败
// 的窗口是良性的。
func (s *SessionService) RewindToHistoryID(tenantID, historyID int64) (llm.ChatMessage, int, int64, error) {
	if historyID <= 0 {
		return llm.ChatMessage{}, 0, 0, fmt.Errorf("history_id is required")
	}
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	var role, recordType, content, createdAt string
	var displayOnly int
	var turnIdx int
	var promptTokens int64
	err := s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		if err := store.QueryRow(`
				SELECT role, record_type, content, created_at, display_only
				FROM session_messages WHERE tenant_id = ? AND id = ?
			`, tenantID, historyID).Scan(&role, &recordType, &content, &createdAt, &displayOnly); err != nil {
			if err == sql.ErrNoRows {
				return fmt.Errorf("rewind target history_id %d not found", historyID)
			}
			return fmt.Errorf("load rewind target: %w", err)
		}
		if displayOnly != 0 || role != "user" || HistoryRecordType(recordType) != HistoryRecordMessage {
			return fmt.Errorf("history_id %d is not a rewindable user message", historyID)
		}
		if err := store.QueryRow(`
				SELECT COUNT(*) FROM session_messages
				WHERE tenant_id = ? AND id <= ? AND record_type = 'message' AND role = 'user' AND display_only = 0
			`, tenantID, historyID).Scan(&turnIdx); err != nil {
			return fmt.Errorf("resolve rewind turn: %w", err)
		}
		// Delete iteration_history for the truncated turns first (no FK cascade
		// when foreign_keys=OFF). iteration_history rows are written with
		// message_id=0 (queried by turn_id on read — see writeIterationHistory in
		// engine_run_tools.go), so the message_id-based delete alone never matches
		// them and they leak across rewind. Delete by turn_id (the authoritative
		// association), with a message_id fallback for legacy rows carrying a real id.
		_, _ = store.Exec(`DELETE FROM session_timeline WHERE tenant_id = ? AND (
			history_id >= ?
			OR (turn_id > 0 AND turn_id IN (SELECT turn_id FROM session_messages WHERE tenant_id = ? AND id >= ? AND turn_id > 0))
		)`, tenantID, historyID, tenantID, historyID)
		_, _ = store.Exec(`DELETE FROM iteration_history WHERE tenant_id = ? AND (
			turn_id IN (SELECT turn_id FROM session_messages WHERE tenant_id = ? AND id >= ? AND turn_id > 0)
			OR message_id IN (SELECT id FROM session_messages WHERE tenant_id = ? AND id >= ?)
		)`, tenantID, tenantID, historyID, tenantID, historyID)
		result, err := store.Exec(`DELETE FROM session_messages WHERE tenant_id = ? AND id >= ?`, tenantID, historyID)
		if err != nil {
			return fmt.Errorf("truncate history at history_id %d: %w", historyID, err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("count truncated history rows at history_id %d: %w", historyID, err)
		}
		if rows == 0 {
			return fmt.Errorf("truncate history at history_id %d changed no records", historyID)
		}
		// 读取截断后剩余历史的最后一条用户消息的 context_tokens（token 水位恢复值）。
		// 只读会话库 —— tenant_state 写由调用方完成（见方法注释）。
		var lastContextTokens sql.NullInt64
		if err := store.QueryRow(`
				SELECT context_tokens FROM session_messages
				WHERE tenant_id = ? AND record_type = 'message' AND role = 'user' AND COALESCE(display_only, 0) = 0
				ORDER BY id DESC LIMIT 1
			`, tenantID).Scan(&lastContextTokens); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("restore rewind token state: %w", err)
		}
		if lastContextTokens.Valid {
			promptTokens = lastContextTokens.Int64
		}
		return nil
	})
	if err != nil {
		return llm.ChatMessage{}, 0, 0, err
	}
	return llm.ChatMessage{ID: historyID, Role: role, Content: content, Timestamp: internal.ParseTimestamp(createdAt)}, turnIdx, promptTokens, nil
}

func (s *SessionService) Replay(tenantID int64) (*ReplayResult, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	return s.replayLocked(tenantID)
}

// ReplayForDisplay returns the full message history including pre-compression
// messages, unlike Replay() which replaces them with the compress snapshot.
//
// session_messages is append-only — compression appends a control record
// without deleting original messages. Replay() is designed for LLM context
// (show summary, not all old messages). ReplayForDisplay is for the web
// frontend's history display: it shows ALL messages, with a [Compacted context]
// marker inserted at each compression point.
//
// Mask and context_edit records are NOT applied — display shows original
// content (the LLM sees masked/edited content via Replay()).
func (s *SessionService) ReplayForDisplay(tenantID int64) (*ReplayResult, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}
	return replayForDisplay(conn, tenantID)
}

// replayForDisplay iterates all history records and returns every message
// record, inserting a [Compacted context] marker at each compress point.
// Control records (compress, mask, context_edit, AskUser) are skipped —
// the display shows the raw, unmodified conversation.
func replayForDisplay(queryer historyQueryer, tenantID int64) (*ReplayResult, error) {
	records, err := getHistoryFromWith(queryer, tenantID, 0, 0, false)
	if err != nil {
		return nil, err
	}
	return replayDisplayRecords(records)
}

// ReplayDisplayRecords folds history records into the display message list
// (pre-compression messages included, [Compacted context] markers inserted).
func ReplayDisplayRecords(records []HistoryRecord) (*ReplayResult, error) {
	return replayDisplayRecords(records)
}

// replayDisplayRecords folds history records into the display message list.
// Pure function shared by replayForDisplay (full history) and
// replayForDisplayWindow (bounded window) — both must produce identical
// output for the same record sequence.
func replayDisplayRecords(records []HistoryRecord) (*ReplayResult, error) {
	result := &ReplayResult{}
	for _, record := range records {
		switch record.Type {
		case HistoryRecordMessage:
			if !record.Message.DisplayOnly {
				result.Messages = append(result.Messages, record.Message)
			}
		case HistoryRecordCommand:
			// 命令行（`!cmd`/slash）的输入与输出：**display_only 也要包含** —— 它就是
			// 给 UI 看的（见 HistoryRecordCommand 注释）。CommandRow 标记随消息带给
			// 转换层，由它写出 Standalone/AnchorTurnID 供前端插回原位。
			result.Messages = append(result.Messages, record.Message)
		case HistoryRecordNotice:
			// 用户看板卡片：出流。聊天流里一条都不出现（用户要在看板上看，
			// 不是被消息淹没），因此这里不追加。
		case HistoryRecordCompress, HistoryRecordPrune:
			// Insert the [Compacted context] summary as a marker.
			// Don't replace existing messages — keep the full history.
			var snapshot ContextSnapshot
			if err := decodeHistoryData(record, &snapshot); err != nil {
				// Corrupted/partially-written record — skip it, same tolerant
				// policy as countDisplayRowsBefore: one bad record must not
				// take down the whole history read.
				continue
			}
			// Guard against mismatched arrays — same validation as replayWith.
			// A corrupted/partially-written record could have HistoryIDs and
			// Messages of different lengths, causing an index out of range panic.
			if snapshot.Messages == nil || snapshot.HistoryIDs == nil ||
				len(snapshot.HistoryIDs) != len(snapshot.Messages) {
				continue
			}
			for i, msg := range snapshot.Messages {
				// Only insert new messages (history_id == 0) that are the
				// [Compacted context] summary. Skip the instruction message
				// ("This conversation was compacted...") and reference
				// messages (history_id != 0, already in the list).
				if snapshot.HistoryIDs[i] == 0 &&
					strings.HasPrefix(msg.Content, "[Compacted context]") {
					msg.ID = record.HistoryID
					// ⚠️ Timestamp 必须显式从 compress 记录补上：`llm.ChatMessage.Timestamp`
					// 的 tag 是 `json:"-"`（snapshot JSON 不持久化它）⇒ 反序列化后是零值 ⇒
					// 下游 `compactionIteration`（按 created_at 定位「压缩发生在哪个迭代
					// 之后」）会因 ts.IsZero() 永远回落 ⇒ 内联渲染永不生效。
					msg.Timestamp = record.CreatedAt
					if record.TurnID > 0 {
						msg.TurnID = record.TurnID
					}
					if record.Iteration > 0 {
						msg.Iteration = record.Iteration
					}
					result.Messages = append(result.Messages, msg)
				}
			}
		}
	}
	return result, nil
}

// replayForDisplayWindow returns the display messages for the last window of
// render rows before beforeID (0 = unbounded) — at least `limit` message rows,
// extended down to the first row of the turn that owns the limit-th row from
// the tail — plus the total render row count before beforeID.
//
// The old path loaded the FULL append-only history on every loadMore page
// (O(entire table) per call + shared historyLock). This walks three bounded
// queries instead: (1) the id of the limit-th message from the tail
// (descending, index-backed) plus the turn-boundary anchor below it,
// (2) records in [minID, beforeID) — the window includes compress records so
// [Compacted context] markers land at their stream position, (3) two counts for
// the total (message rows + markers from compress/prune records).
//
// TURN-BOUNDARY ALIGNMENT (why the window is not exactly `limit` rows): the
// display fold collapses a whole turn into ONE render row that carries the
// turn's COMPLETE structured iteration list (ConvertMessagesToHistoryWithIterations).
// A window that starts mid-turn therefore re-emits a turn the client already
// received: the response is non-empty, but merging it back by turn_id changes
// nothing on screen while has_more stays true — the user scrolls and sees no
// new content ("前几次翻页 api 请求没有实际加载更多信息"). Measured on the
// production DB: 10 consecutive such pages in one session (turn spanning 1243
// rows = 13 pages of 100). Aligning the lower bound to the turn's first row
// makes every page deliver WHOLE, strictly older turns, so each page adds
// content and the returned cursor (always a turn's first row) advances
// strictly. Cost is bounded by one turn (the fold's records), and the response
// carries each touched turn's iteration list at most as often as before.
//
// Equivalence with the full scan: the display fold is order-deterministic and
// prefix-independent, so the window fold equals the corresponding slice of the
// full fold; markers carry their compress record's id so the id < beforeID
// bound matches the old in-memory m.ID >= beforeID cut; total counts
// non-display-only message rows plus markers — exactly the rows the full fold
// emits before beforeID.
//
// Display-window queries. beforeID is normalized to math.MaxInt64 by the
// caller (replayForDisplayWindow) so a single `id < ?` predicate covers the
// unbounded case without dynamic WHERE construction.
const displayTailBoundQuery = `SELECT id, COALESCE(turn_id, 0) FROM session_messages
	WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0 AND id < ?
	ORDER BY id DESC LIMIT ?`

// displayTurnStartByTurnQuery returns the id of the FIRST user message of the
// given turn: the turn boundary the display fold derives turn ids from. A turn
// can carry more than one user message (queued / injected user input shares the
// turn), so "the nearest user message below the bound" is NOT a turn boundary
// for those turns — it lands inside the turn and the window still splits it.
// Index-backed by idx_sm_tenant_role_id. Returns 0 when the turn has no user
// row of its own (malformed / legacy-derived).
const displayTurnStartByTurnQuery = `SELECT COALESCE(MIN(id), 0) FROM session_messages
	WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0 AND role = 'user' AND turn_id = ? AND id <= ?`

// displayTurnStartQuery is the legacy fallback (turn_id = 0 rows have no
// structured turn): the nearest user message at or below `id` opens the turn.
// Returns 0 when no user row exists at or below `id` (corrupt/partial history)
// — callers then keep the unaligned bound.
const displayTurnStartQuery = `SELECT COALESCE(MAX(id), 0) FROM session_messages
	WHERE tenant_id = ? AND record_type = 'message' AND display_only = 0 AND role = 'user' AND id <= ?`

const displayMessageCountQuery = `SELECT COUNT(*) FROM session_messages
	WHERE tenant_id = ? AND ((record_type = 'message' AND display_only = 0) OR record_type = 'command') AND id < ?`

const displayMarkerRecordsQuery = `SELECT COALESCE(record_data, '') FROM session_messages
	WHERE tenant_id = ? AND record_type IN ('compress', 'prune') AND content = '' AND id < ?`

func replayForDisplayWindow(queryer historyQueryer, tenantID, beforeID, limit int64) (*ReplayResult, int, error) {
	// Normalize beforeID: 0 (unbounded) becomes MaxInt64 so every id matches.
	if beforeID <= 0 {
		beforeID = math.MaxInt64
	}
	// 1. Find the window's lower bound: the id of the limit-th message row
	// counting from the tail (before beforeID). Fewer rows than limit means
	// the window covers the whole history. minTurnID is that row's structured
	// turn id (0 for legacy rows) — the alignment below uses it instead of a
	// second round trip.
	minID := int64(0)
	minTurnID := uint64(0)
	if limit > 0 {
		rows, err := queryer.Query(displayTailBoundQuery, tenantID, beforeID, limit)
		if err != nil {
			return nil, 0, fmt.Errorf("query display tail bound: %w", err)
		}
		count := 0
		for rows.Next() {
			count++
			if err := rows.Scan(&minID, &minTurnID); err != nil {
				_ = rows.Close()
				return nil, 0, fmt.Errorf("scan display tail bound: %w", err)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, 0, fmt.Errorf("iterate display tail bound: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, 0, fmt.Errorf("close display tail bound rows: %w", err)
		}
		if count < int(limit) {
			minID = 0 // fewer messages than limit — cover everything
			minTurnID = 0
		}
	}

	// 1b. Turn-boundary alignment: never split a turn (see the doc comment).
	// Without this, a window that starts mid-turn folds a turn the client
	// already has — a page that adds no visible content while has_more is true.
	if minID > 0 {
		anchor := int64(0)
		if minTurnID > 0 {
			// Structured turn: the turn's own first user message is its boundary.
			if err := queryer.QueryRow(displayTurnStartByTurnQuery, tenantID, minTurnID, minID).Scan(&anchor); err != nil {
				return nil, 0, fmt.Errorf("query display turn start by turn: %w", err)
			}
		}
		if anchor == 0 {
			// Legacy rows (turn_id = 0) or a turn without its own user row: the
			// nearest user message at or below the bound opens the turn.
			if err := queryer.QueryRow(displayTurnStartQuery, tenantID, minID).Scan(&anchor); err != nil {
				return nil, 0, fmt.Errorf("query display turn start: %w", err)
			}
		}
		if anchor > 0 && anchor < minID {
			minID = anchor
		}
	}

	// 2. Fold the bounded record window (all record types — compress records
	// inside the window produce markers at their stream position).
	records, err := getHistoryFromWith(queryer, tenantID, minID, beforeID, false)
	if err != nil {
		return nil, 0, err
	}
	result, err := replayDisplayRecords(records)
	if err != nil {
		return nil, 0, err
	}

	// 3. Total render rows before beforeID: message rows + markers.
	total, err := countDisplayRowsBefore(queryer, tenantID, beforeID)
	if err != nil {
		return nil, 0, err
	}

	// NO tail-slice: the window now ends on a turn boundary, and truncating the
	// oldest rows would (a) re-split the turn (reintroducing the no-op page)
	// and (b) advance the cursor past rows that were never returned, losing
	// them. The window's size is whatever the whole turns in it need
	// (>= `limit` message rows, + marker rows from compress/prune records).
	return result, total, nil
}

// countDisplayRowsBefore counts the render rows the display fold emits for
// records with id < beforeID: non-display-only message rows plus the
// [Compacted context] markers carried by compress/prune records.
func countDisplayRowsBefore(queryer historyQueryer, tenantID, beforeID int64) (int, error) {
	total := 0
	err := queryer.QueryRow(displayMessageCountQuery, tenantID, beforeID).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("count display messages: %w", err)
	}
	var cachedMarkers int
	if err := queryer.QueryRow(`
		SELECT COALESCE(SUM(CAST(content AS INTEGER)), 0) FROM session_messages
		WHERE tenant_id = ? AND record_type IN ('compress', 'prune') AND content <> '' AND id < ?
	`, tenantID, beforeID).Scan(&cachedMarkers); err != nil {
		return 0, fmt.Errorf("count cached display markers: %w", err)
	}
	total += cachedMarkers
	// Legacy markers (content = ''): fall back to decoding record_data JSON.
	// summary rows (history_id == 0 + [Compacted context] prefix).
	rows, err := queryer.Query(displayMarkerRecordsQuery, tenantID, beforeID)
	if err != nil {
		return 0, fmt.Errorf("query display markers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return 0, fmt.Errorf("scan display marker: %w", err)
		}
		var record HistoryRecord
		record.Data = json.RawMessage(data)
		var snapshot ContextSnapshot
		if err := decodeHistoryData(record, &snapshot); err != nil {
			continue // corrupted marker record — replayDisplayRecords skips it too
		}
		if snapshot.Messages == nil || snapshot.HistoryIDs == nil ||
			len(snapshot.HistoryIDs) != len(snapshot.Messages) {
			continue // mismatched arrays — replayDisplayRecords skips it too
		}
		for i, msg := range snapshot.Messages {
			if snapshot.HistoryIDs[i] == 0 &&
				strings.HasPrefix(msg.Content, "[Compacted context]") {
				total++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate display markers: %w", err)
	}
	return total, nil
}

func (s *SessionService) replayLocked(tenantID int64) (*ReplayResult, error) {
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}
	return replayWith(conn, tenantID)
}

// structuredKindHiddenFromLLM 判断某个结构化 kind 是否**只用于展示/控制**、永不进入
// LLM 上下文（唯一过滤点：本文件 replayWith）。
//
//   - event：状态事件（UI 时间线/监控），语义上不是对话输入。若进上下文，一次
//     1000 条的批量事件会直接把 prompt 撑爆并烧 token（实测事故：e2e 批量事件
//     随后作为 user 消息进入下一次请求）。
//   - command：控制平面指令（spawn/kill/pause/cancel…），已通过插队队列投递给
//     agent 执行，不属于对话历史，重复回放只会让模型误以为用户在说话。
//
// 其余 kind（text/ask_user/answer/report/decision）都是真实对话回合，必须进上下文。
//
// 注意：这里只影响 **LLM 回放**。UI 的 replayForDisplay / replayForDisplayRecords
// 与 /api/messages 不做过滤 —— 事件必须仍然可见（「可见但不进上下文」）。
func structuredKindHiddenFromLLM(kind string) bool {
	return kind == StructuredKindEvent || kind == StructuredKindCommand
}

func replayWith(queryer historyQueryer, tenantID int64) (*ReplayResult, error) {
	checkpoint, hasCheckpoint, err := latestCheckpointWith(queryer, tenantID)
	if err != nil {
		return nil, err
	}
	fromHistoryID := int64(0)
	if hasCheckpoint {
		fromHistoryID = checkpoint.HistoryID
	}
	records, err := getHistoryFromWith(queryer, tenantID, fromHistoryID, 0, false)
	if err != nil {
		return nil, err
	}
	return ApplyHistoryRecords(records, hasCheckpoint)
}

// ApplyHistoryRecords folds an ordered slice of append-only history records into
// the LLM-visible replay result: compression snapshots, masks, context edits and
// AskUser control records are applied in order, keyed off each record's own
// history id. This is the ONE implementation of the replay semantics — replayWith
// (SQLite) and the PostgreSQL backend both drive it, so the two backends cannot
// drift.
//
// hasCheckpoint must be true when records[0] is the checkpoint snapshot itself:
// its history references predate the slice and therefore cannot be validated
// against it.
func ApplyHistoryRecords(records []HistoryRecord, hasCheckpoint bool) (*ReplayResult, error) {
	result := &ReplayResult{}
	known := make(map[int64]struct{}, len(records))
	msgIdx := newMessageIndex(nil)
	for recordIndex, record := range records {
		switch record.Type {
		case HistoryRecordCommand:
			// 命令行（`!cmd` / slash）落库行：只给 UI 展示（display_only=1 +
			// record_type='command'），**永不进 LLM 上下文** —— LLM 回放必须显式忽略它
			//（default 分支对未知类型直接报错，不能靠 default 兜底）。这里什么都不做，
			// 仍走循环尾部的 known 记账，供后续控制记录的 target 校验。
		case HistoryRecordMessage:
			if !record.Message.DisplayOnly && !structuredKindHiddenFromLLM(record.Message.Kind) {
				result.Messages = append(result.Messages, record.Message)
				msgIdx.add(record.Message.ID, len(result.Messages)-1)
			}
		case HistoryRecordCompress, HistoryRecordPrune:
			var snapshot ContextSnapshot
			if err := decodeHistoryData(record, &snapshot); err != nil {
				return nil, err
			}
			if snapshot.Version != 0 && snapshot.Version != contextSnapshotVersion {
				return nil, fmt.Errorf("history_id %d: unsupported %s snapshot version %d", record.HistoryID, record.Type, snapshot.Version)
			}
			if snapshot.Messages == nil || snapshot.HistoryIDs == nil || len(snapshot.HistoryIDs) != len(snapshot.Messages) {
				return nil, fmt.Errorf("history_id %d: invalid %s snapshot shape", record.HistoryID, record.Type)
			}
			prevMsgIdx := msgIdx // previousMessages 的 O(1) 索引（ID 覆盖前）
			result.Messages = append([]llm.ChatMessage(nil), snapshot.Messages...)
			occurrences := make(map[int64]int)
			for i := range result.Messages {
				result.Messages[i].ID = snapshot.HistoryIDs[i]
				if result.Messages[i].ID == 0 {
					result.Messages[i].ID = record.HistoryID
				} else if !hasCheckpoint || recordIndex != 0 {
					if _, ok := known[result.Messages[i].ID]; !ok {
						return nil, fmt.Errorf("history_id %d: snapshot references unknown history_id %d", record.HistoryID, result.Messages[i].ID)
					}
					occurrence := occurrences[result.Messages[i].ID]
					if prevMsgIdx.occurrence(result.Messages[i].ID, occurrence) < 0 {
						return nil, fmt.Errorf("history_id %d: snapshot references inactive history_id %d occurrence %d", record.HistoryID, result.Messages[i].ID, occurrence)
					}
					occurrences[result.Messages[i].ID] = occurrence + 1
				}
				known[result.Messages[i].ID] = struct{}{}
			}
			msgIdx = newMessageIndex(result.Messages) // 重建索引（覆盖后的新 ID）
			if hasCheckpoint && recordIndex == 0 {
				result.PendingAskUser = clonePendingAskUser(snapshot.PendingAskUser)
				if result.PendingAskUser != nil {
					known[result.PendingAskUser.HistoryID] = struct{}{}
					known[result.PendingAskUser.ToolHistoryID] = struct{}{}
				}
			} else if result.PendingAskUser != nil && msgIdx.last(result.PendingAskUser.ToolHistoryID) < 0 {
				return nil, fmt.Errorf("history_id %d: snapshot removes pending AskUser tool target %d", record.HistoryID, result.PendingAskUser.ToolHistoryID)
			}
		case HistoryRecordContextEdit:
			var mutations MessageMutations
			if err := decodeHistoryData(record, &mutations); err != nil {
				return nil, err
			}
			if len(mutations.Mutations) == 0 {
				return nil, fmt.Errorf("history_id %d: context edit has no mutations", record.HistoryID)
			}
			if record.TargetHistoryID == 0 || record.TargetHistoryID != mutations.Mutations[0].TargetHistoryID {
				return nil, fmt.Errorf("history_id %d: context edit target metadata mismatch", record.HistoryID)
			}
			for _, mutation := range mutations.Mutations {
				if _, ok := known[mutation.TargetHistoryID]; !ok {
					return nil, fmt.Errorf("history_id %d: context edit targets unknown history_id %d", record.HistoryID, mutation.TargetHistoryID)
				}
				idx := msgIdx.occurrence(mutation.TargetHistoryID, mutation.TargetOccurrence)
				if idx < 0 {
					return nil, fmt.Errorf("history_id %d: context edit target %d is not active", record.HistoryID, mutation.TargetHistoryID)
				}
				mutation.Message.ID = mutation.TargetHistoryID
				result.Messages[idx] = mutation.Message
			}
		case HistoryRecordMask:
			var mutations MaskMutations
			if err := decodeHistoryData(record, &mutations); err != nil {
				return nil, err
			}
			if len(mutations.Mutations) == 0 {
				return nil, fmt.Errorf("history_id %d: mask has no mutations", record.HistoryID)
			}
			// Observation masking 已于 2026-11-20 永久下线：历史里遗留的 mask 记录
			// 只做解码校验，**不再应用**到消息内容上。
			//
			// 保留这段解码是为了让旧会话仍能 replay（否则老库里已有的
			// HistoryRecordMask 会让 replay 直接报错），但内容一律保持原始
			// tool result，不再替换成 `📂 [masked:...]` 或 `📂 [batch: N tool
			// calls folded] ...`——那是不可逆的历史改写，也是训练数据被污染的源头。
			_ = mutations
		case HistoryRecordAskQuestion:
			var question AskQuestionRecord
			if err := decodeHistoryData(record, &question); err != nil {
				return nil, err
			}
			if result.PendingAskUser != nil {
				return nil, fmt.Errorf("history_id %d: another AskUser question %d is still pending", record.HistoryID, result.PendingAskUser.HistoryID)
			}
			if record.TargetHistoryID == 0 || record.TargetHistoryID != question.ToolHistoryID {
				return nil, fmt.Errorf("history_id %d: AskUser question target metadata mismatch", record.HistoryID)
			}
			idx := msgIdx.last(question.ToolHistoryID)
			if idx < 0 {
				return nil, fmt.Errorf("history_id %d: AskUser tool target %d is not active", record.HistoryID, question.ToolHistoryID)
			}
			if result.Messages[idx].Role != "tool" || result.Messages[idx].ToolName != "AskUser" {
				return nil, fmt.Errorf("history_id %d: AskUser target %d is not an AskUser tool result", record.HistoryID, question.ToolHistoryID)
			}
			result.PendingAskUser = &PendingAskUser{HistoryID: record.HistoryID, ToolHistoryID: question.ToolHistoryID, Metadata: question.Metadata}
		case HistoryRecordAskAnswer:
			var answer AskAnswerRecord
			if err := decodeHistoryData(record, &answer); err != nil {
				return nil, err
			}
			if answer.ToolHistoryID == 0 {
				return nil, fmt.Errorf("history_id %d: AskUser answer has no tool target", record.HistoryID)
			}
			if result.PendingAskUser == nil || result.PendingAskUser.HistoryID != record.TargetHistoryID {
				return nil, fmt.Errorf("history_id %d: AskUser answer targets non-pending question %d", record.HistoryID, record.TargetHistoryID)
			}
			if answer.ToolHistoryID != result.PendingAskUser.ToolHistoryID {
				return nil, fmt.Errorf("history_id %d: AskUser answer tool target %d does not match pending target %d", record.HistoryID, answer.ToolHistoryID, result.PendingAskUser.ToolHistoryID)
			}
			idx := msgIdx.last(answer.ToolHistoryID)
			if idx < 0 {
				return nil, fmt.Errorf("history_id %d: AskUser answer tool target %d is not active", record.HistoryID, answer.ToolHistoryID)
			}
			result.Messages[idx].Content = answer.Answer
			result.PendingAskUser = nil
		case HistoryRecordNotice:
			// 用户看板卡片：只在看板上出现，**不进任何回放**（display 与 LLM 都跳过）。
			// 这里刻意不 continue —— 让它在 known 里登记，语义上仍是合法的历史记录。
		default:
			return nil, fmt.Errorf("history_id %d: unknown history record type %q", record.HistoryID, record.Type)
		}
		known[record.HistoryID] = struct{}{}
	}
	return result, nil
}

// latestCheckpointWith returns the newest self-contained snapshot that this
// binary understands. Legacy snapshots have no version and intentionally fall
// back to full replay so their historical references can still be validated.
func latestCheckpointWith(queryer historyQueryer, tenantID int64) (HistoryRecord, bool, error) {
	rows, err := queryer.Query(`
		SELECT id, record_type, COALESCE(record_data, ''), created_at
		FROM session_messages
		WHERE tenant_id = ? AND record_type IN ('compress', 'prune')
		ORDER BY id DESC
	`, tenantID)
	if err != nil {
		return HistoryRecord{}, false, fmt.Errorf("query replay checkpoints: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var record HistoryRecord
		var rawData, createdAt string
		if err := rows.Scan(&record.HistoryID, &record.Type, &rawData, &createdAt); err != nil {
			return HistoryRecord{}, false, fmt.Errorf("scan replay checkpoint: %w", err)
		}
		record.Data = json.RawMessage(rawData)
		record.CreatedAt = internal.ParseTimestamp(createdAt)
		var snapshot ContextSnapshot
		if json.Unmarshal(record.Data, &snapshot) != nil || !ValidCheckpointSnapshot(record.HistoryID, snapshot) {
			continue
		}
		return record, true, nil
	}
	if err := rows.Err(); err != nil {
		return HistoryRecord{}, false, fmt.Errorf("iterate replay checkpoints: %w", err)
	}
	return HistoryRecord{}, false, nil
}

// LatestAskControlRecord returns the newest AskUser control record
// (ask_question / ask_answer) for a tenant, or (0, "", nil) when the tenant
// has none. The query is served by the partial index idx_sm_tenant_record
// (only non-'message' rows are indexed) with LIMIT 1 — no full replay.
//
// It is the persisted authority for the pending-AskUser state: latest
// record ask_question => the prompt is still pending; ask_answer => the
// prompt has been resolved and any in-memory or client-side copy is stale.
func (s *SessionService) LatestAskControlRecord(tenantID int64) (int64, HistoryRecordType, error) {
	conn, err := s.conn()
	if err != nil {
		return 0, "", err
	}
	var (
		id         int64
		recordType string
	)
	err = conn.QueryRow(`
		SELECT id, record_type
		FROM session_messages
		WHERE tenant_id = ? AND record_type IN ('ask_question', 'ask_answer')
		ORDER BY id DESC
		LIMIT 1
	`, tenantID).Scan(&id, &recordType)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("query latest ask control record: %w", err)
	}
	return id, HistoryRecordType(recordType), nil
}

// ValidCheckpointSnapshot reports whether a compress/prune payload is a
// self-contained snapshot this binary can fold in without replaying everything
// before it. Exported so the PostgreSQL backend selects checkpoints with the
// exact same rule as SQLite.
func ValidCheckpointSnapshot(historyID int64, snapshot ContextSnapshot) bool {
	if snapshot.Version != contextSnapshotVersion || snapshot.Messages == nil || snapshot.HistoryIDs == nil || len(snapshot.Messages) != len(snapshot.HistoryIDs) {
		return false
	}
	for i, sourceID := range snapshot.HistoryIDs {
		if sourceID < 0 || sourceID >= historyID {
			return false
		}
		if snapshot.Messages[i].Role == "system" || snapshot.Messages[i].DisplayOnly {
			return false
		}
	}
	if snapshot.PendingAskUser == nil {
		return true
	}
	pending := snapshot.PendingAskUser
	if pending.HistoryID <= 0 || pending.HistoryID >= historyID || pending.ToolHistoryID <= 0 || pending.ToolHistoryID >= historyID {
		return false
	}
	for i, sourceID := range snapshot.HistoryIDs {
		if sourceID == pending.ToolHistoryID && snapshot.Messages[i].Role == "tool" && snapshot.Messages[i].ToolName == "AskUser" {
			return true
		}
	}
	return false
}

func decodeHistoryData(record HistoryRecord, dst any) error {
	if len(record.Data) == 0 || !json.Valid(record.Data) {
		return fmt.Errorf("history_id %d: invalid %s control data", record.HistoryID, record.Type)
	}
	if err := json.Unmarshal(record.Data, dst); err != nil {
		return fmt.Errorf("history_id %d: decode %s control data: %w", record.HistoryID, record.Type, err)
	}
	return nil
}

func activeMessageIndex(messages []llm.ChatMessage, historyID int64) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].ID == historyID {
			return i
		}
	}
	return -1
}

// countActiveMessages returns the count of active messages for a tenant
// without performing a full Replay(). It finds the latest checkpoint
// (compress/prune), counts the snapshot messages from it, then counts
// message records appended after the checkpoint. If no checkpoint exists,
// it counts all message records directly.
//
// userOnly: if true, count only user-role messages; otherwise count all
// non-display-only messages.
func (s *SessionService) countActiveMessages(tenantID int64, userOnly bool) (int, error) {
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()

	conn, err := s.conn()
	if err != nil {
		return 0, err
	}

	// Find the latest valid checkpoint.
	checkpoint, found, err := latestCheckpointWith(conn, tenantID)
	if err != nil {
		return 0, err
	}

	count := 0
	if found {
		// Count messages in the checkpoint snapshot.
		var snapshot ContextSnapshot
		if json.Unmarshal(checkpoint.Data, &snapshot) == nil {
			for _, msg := range snapshot.Messages {
				if msg.DisplayOnly {
					continue
				}
				if userOnly && msg.Role != "user" {
					continue
				}
				count++
			}
		}
		// Count message records appended after the checkpoint.
		// When userOnly, filter by role='user' — the checkpoint snapshot
		// already filtered, but appended records need the same filter.
		roleFilter := ""
		if userOnly {
			roleFilter = " AND role = 'user'"
		}
		row := conn.QueryRow(`
			SELECT COUNT(*) FROM session_messages
			WHERE tenant_id = ? AND record_type = 'message'
			  AND COALESCE(display_only, 0) = 0
			  AND id > ?`+roleFilter,
			tenantID, checkpoint.HistoryID)
		var afterCount int
		if err := row.Scan(&afterCount); err != nil {
			return 0, fmt.Errorf("count messages after checkpoint: %w", err)
		}
		count += afterCount
	} else {
		// No checkpoint — count all message records.
		row := conn.QueryRow(`
			SELECT COUNT(*) FROM session_messages
			WHERE tenant_id = ? AND record_type = 'message'
			  AND COALESCE(display_only, 0) = 0
		`, tenantID)
		if err := row.Scan(&count); err != nil {
			return 0, fmt.Errorf("count messages: %w", err)
		}
		if userOnly {
			// Re-count filtering by role — no checkpoint so all are raw records.
			row := conn.QueryRow(`
				SELECT COUNT(*) FROM session_messages
				WHERE tenant_id = ? AND record_type = 'message'
				  AND COALESCE(display_only, 0) = 0
				  AND role = 'user'
			`, tenantID)
			if err := row.Scan(&count); err != nil {
				return 0, fmt.Errorf("count user messages: %w", err)
			}
		}
	}

	return count, nil
}

func activeMessageIndexOccurrence(messages []llm.ChatMessage, historyID int64, occurrence int) int {
	seen := 0
	for i := range messages {
		if messages[i].ID != historyID {
			continue
		}
		if seen == occurrence {
			return i
		}
		seen++
	}
	return -1
}

// messageIndex 是 Replay 内 HistoryID → 出现位置列表 的 O(1) 查找索引。
// Replay 处理大量 mask/context_edit 记录时，activeMessageIndexOccurrence 的
// O(N) 线性扫描构成 O(N²) 瓶颈（1169 条 mask × 27442 条消息 = 秒级延迟，
// 用户报告"切会话时历史过几秒才渲染"——每次 fetchHistory 都全量 Replay）。
// 索引在消息追加/压缩重建时同步维护，查找从 O(N) 降到 O(1)。
type messageIndex struct {
	byID map[int64][]int // HistoryID → 所有出现位置（升序）
}

func newMessageIndex(messages []llm.ChatMessage) *messageIndex {
	mi := &messageIndex{byID: make(map[int64][]int, len(messages))}
	for i, m := range messages {
		mi.byID[m.ID] = append(mi.byID[m.ID], i)
	}
	return mi
}

func (mi *messageIndex) add(id int64, index int) {
	mi.byID[id] = append(mi.byID[id], index)
}

// occurrence 返回第 occurrence 次出现的 index（与 activeMessageIndexOccurrence 等价）。
func (mi *messageIndex) occurrence(historyID int64, occurrence int) int {
	idxs := mi.byID[historyID]
	if occurrence < 0 || occurrence >= len(idxs) {
		return -1
	}
	return idxs[occurrence]
}

// last 返回最后一次出现的 index（与 activeMessageIndex 等价）。
func (mi *messageIndex) last(historyID int64) int {
	idxs := mi.byID[historyID]
	if len(idxs) == 0 {
		return -1
	}
	return idxs[len(idxs)-1]
}

// SeedHistorySequence guarantees that subsequent INSERTs into session_messages
// receive autoincrement IDs strictly greater than minHistoryID (so pointer-forked
// child DBs never collide with inherited ancestor history IDs).
func (s *SessionService) SeedHistorySequence(tenantID, minHistoryID int64) error {
	if minHistoryID <= 0 {
		return nil
	}
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()
	return s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		if _, err := store.Exec(
			`UPDATE sqlite_sequence SET seq = ? WHERE name = 'session_messages' AND seq < ?`,
			minHistoryID, minHistoryID,
		); err != nil {
			return fmt.Errorf("update sqlite_sequence: %w", err)
		}
		if _, err := store.Exec(
			`INSERT INTO sqlite_sequence(name, seq)
			 SELECT 'session_messages', ?
			 WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name = 'session_messages')`,
			minHistoryID,
		); err != nil {
			return fmt.Errorf("insert sqlite_sequence: %w", err)
		}
		return nil
	})
}

// MaxRawHistoryID returns the highest raw session_messages.id stored directly
// inside this DB for tenantID (0 when empty).
func (s *SessionService) MaxRawHistoryID(tenantID int64) (int64, error) {
	conn, err := s.conn()
	if err != nil {
		return 0, err
	}
	var maxID sql.NullInt64
	if err := conn.QueryRow(
		`SELECT COALESCE(MAX(id), 0) FROM session_messages WHERE tenant_id = ?`,
		tenantID,
	).Scan(&maxID); err != nil {
		return 0, fmt.Errorf("query max raw history id: %w", err)
	}
	return maxID.Int64, nil
}

// RewriteAllRowsTenantID reassigns all session tables in this DB from oldTenantID
// to newTenantID inside a single transaction (used during non-destructive rewind archival).
func (s *SessionService) RewriteAllRowsTenantID(oldTenantID, newTenantID int64) error {
	if oldTenantID == newTenantID {
		return nil
	}
	lock := s.db.historyLock(oldTenantID)
	lock.Lock()
	defer lock.Unlock()
	err := s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		for _, table := range []string{"session_messages", "iteration_history", "session_timeline"} {
			if _, err := store.Exec(
				fmt.Sprintf(`UPDATE %s SET tenant_id = ? WHERE tenant_id = ?`, table),
				newTenantID, oldTenantID,
			); err != nil {
				return fmt.Errorf("rewrite %s tenant_id: %w", table, err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Checkpoint immediately so rewriting a large session DB does not leave a
	// multi-hundred-MB WAL file behind that slows every subsequent read.
	if conn, cErr := s.conn(); cErr == nil && conn != nil {
		_, _ = conn.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	return nil
}
