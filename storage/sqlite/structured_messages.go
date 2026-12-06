package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"xbot/storage/common"
)

// structured_messages.go — v5 结构化消息存储层（sendmessage-structured 设计 §7）。
//
// 铁律：消息只落会话分库（本文件操作的 session_messages 属于某个会话库）。
// 每条结构化消息就是一行：kind / correlation_id / reply_to / idempotency_key /
// structured_json / direction / answered / cancelled 列 + 既有 role/content/sender_*。
//
// 可见性：record_type 保持 'message'，因此既有历史回放/展示路径天然包含这些行；
// LLM 回放通过 role/content 看到 answer/decision（真回调），ask_user/report 则以
// assistant 文本进入上下文。

func structuredRole(m StructuredMessage) string { return common.StructuredRole(m) }

// structuredRecordType 归一化 RecordType（空串 = message）。
func structuredRecordType(m StructuredMessage) string {
	if m.RecordType == "" {
		return string(HistoryRecordMessage)
	}
	return string(m.RecordType)
}

func (s *SessionService) AppendStructuredMessage(tenantID int64, m StructuredMessage) (id int64, created bool, err error) {
	if m.Kind == "" {
		m.Kind = StructuredKindText
	}
	if !StructuredMessageKinds[m.Kind] {
		return 0, false, fmt.Errorf("invalid structured message kind %q", m.Kind)
	}
	if m.Direction == "" {
		m.Direction = "in"
	}
	if m.Direction != "in" && m.Direction != "out" {
		return 0, false, fmt.Errorf("invalid direction %q", m.Direction)
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now()
	}
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()

	err = s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		if m.IdempotencyKey != "" {
			var existing int64
			qerr := store.QueryRow(`
				SELECT id FROM session_messages
				 WHERE tenant_id = ? AND chat_id = ? AND idempotency_key = ?
				 LIMIT 1`, tenantID, m.ChatID, m.IdempotencyKey).Scan(&existing)
			if qerr == nil {
				id = existing
				created = false
				return nil
			}
			if !errors.Is(qerr, sql.ErrNoRows) {
				return fmt.Errorf("lookup idempotency key: %w", qerr)
			}
		}
		res, ierr := store.Exec(`
			INSERT INTO session_messages
			(tenant_id, role, content, display_only, record_type, created_at, turn_id,
			 chat_id, kind, correlation_id, reply_to, idempotency_key, structured_json,
			 direction, answered, cancelled, sender_type, sender_id, sender_name)
			VALUES (?, ?, ?, ?, ?, ?, 0,
			        ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			tenantID, structuredRole(m), m.Content, boolInt(m.RecordType == HistoryRecordNotice), structuredRecordType(m), canonicalTimestamp(m.CreatedAt),
			m.ChatID, m.Kind, m.CorrelationID, m.ReplyTo, m.IdempotencyKey, m.StructuredJSON,
			m.Direction, boolInt(m.Answered), boolInt(m.Cancelled),
			m.SenderType, m.SenderID, m.SenderName)
		if ierr != nil {
			// UNIQUE(chat_id, idempotency_key) 并发冲突：回读已有行，保持幂等。
			if m.IdempotencyKey != "" && strings.Contains(strings.ToLower(ierr.Error()), "unique") {
				var existing int64
				if qerr := store.QueryRow(`
					SELECT id FROM session_messages
					 WHERE tenant_id = ? AND chat_id = ? AND idempotency_key = ?
					 LIMIT 1`, tenantID, m.ChatID, m.IdempotencyKey).Scan(&existing); qerr == nil {
					id, created = existing, false
					return nil
				}
			}
			return fmt.Errorf("insert structured message: %w", ierr)
		}
		id, ierr = res.LastInsertId()
		if ierr != nil {
			return fmt.Errorf("read structured message id: %w", ierr)
		}
		created = true
		return nil
	})
	return id, created, err
}

// AppendDecision 原子地写入一条批复（kind=decision）并把目标行置 answered。
//
// 与 AnswerAskUser 共用同一套 CAS 闭环，语义逐条对齐：
//   - 目标行（m.ReplyTo 指向的 message_id）不存在 → ErrStructuredNotFound（HTTP 404）
//   - 目标行已 answered → ErrAskUserAnswered（HTTP 409；**不同 idempotency_key 也必须拒绝**，
//     不能只靠幂等键去重）
//   - 目标行已 cancelled → ErrAskUserCancelled（HTTP 409）
//   - 同一 (chat_id, idempotency_key) 重复提交 → 返回已有行，created=false（HTTP 200 duplicate）
//
// 「先查幂等、再 CAS」的顺序很关键：双击同键要返回原 decision 行（200），
// 而不是因为目标已被自己置 answered 而报 409。
func (s *SessionService) AppendDecision(tenantID int64, m StructuredMessage) (id int64, created bool, err error) {
	if m.Kind == "" {
		m.Kind = StructuredKindDecision
	}
	if m.Kind != StructuredKindDecision {
		return 0, false, fmt.Errorf("invalid decision kind %q", m.Kind)
	}
	targetID, perr := strconv.ParseInt(strings.TrimSpace(m.ReplyTo), 10, 64)
	if perr != nil || targetID <= 0 {
		return 0, false, fmt.Errorf("invalid decision target %q", m.ReplyTo)
	}
	if m.Direction == "" {
		m.Direction = "in"
	}
	if m.Direction != "in" && m.Direction != "out" {
		return 0, false, fmt.Errorf("invalid direction %q", m.Direction)
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now()
	}
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()

	err = s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		// 1. 幂等：同 key 重复提交直接返回已有行，不再动目标状态。
		if m.IdempotencyKey != "" {
			var existing int64
			qerr := store.QueryRow(`
				SELECT id FROM session_messages
				 WHERE tenant_id = ? AND chat_id = ? AND idempotency_key = ?
				 LIMIT 1`, tenantID, m.ChatID, m.IdempotencyKey).Scan(&existing)
			if qerr == nil {
				id, created = existing, false
				return nil
			}
			if !errors.Is(qerr, sql.ErrNoRows) {
				return fmt.Errorf("lookup decision idempotency key: %w", qerr)
			}
		}

		// 2. 目标必须存在且仍然开着。
		var answered, cancelledCol int
		var targetKind, targetSender, targetChat, targetRecordType, targetCorrID string
		// chat_id 也要取出来：id 只在会话库内自增、跨会话不唯一，只按
		// (tenant_id,id) 会让 A 会话的批复关掉 B 会话的同号 report
		// （decision 写进 A，B 的收件箱却被静默收敛）—— P0 批复错位的一半根因。
		qerr := store.QueryRow(`
			SELECT COALESCE(answered, 0), COALESCE(cancelled, 0), COALESCE(kind, ''), COALESCE(sender_id, ''), COALESCE(chat_id, ''),
			       COALESCE(record_type, 'message'), COALESCE(correlation_id, '')
			  FROM session_messages WHERE tenant_id = ? AND id = ?`,
			tenantID, targetID).Scan(&answered, &cancelledCol, &targetKind, &targetSender, &targetChat, &targetRecordType, &targetCorrID)
		if errors.Is(qerr, sql.ErrNoRows) {
			return ErrStructuredNotFound
		}
		if qerr != nil {
			return fmt.Errorf("lookup decision target: %w", qerr)
		}
		if targetKind != StructuredKindReport && targetKind != StructuredKindAskUser {
			return fmt.Errorf("%w (target %d has kind=%q)", ErrDecisionTargetNotDecidable, targetID, targetKind)
		}
		// 跨会话保护：两侧都有 chat_id 时必须一致。历史行（2026-10-22 之前写入、
		// chat_id 为空）放行以保持兼容，否则会误杀既有批复数据。
		if targetChat != "" && m.ChatID != "" && targetChat != m.ChatID {
			return ErrStructuredNotFound
		}
		// 自批禁止：安全约束「发送方不能批复自己发出的 report」。
		// 2026-10-22 安全审计可复现：子代理 A 发 report 拿到 id 后自己发 decision，
		// 因租户相同、目标不是"自身会话"，以前会通过 —— 等于自己盖章。
		// 只在发送者身份可辨（agent: 前缀）时判自批。2026-10-21 之前的历史行
		// 一律记成 "web-4"，无法区分"子代理自批"与"主会话代批"，故不触发。
		if strings.HasPrefix(targetSender, "agent:") && targetSender == m.SenderID {
			return fmt.Errorf("%w (target %d was submitted by %q)", ErrDecisionSelfApproval, targetID, targetSender)
		}
		if cancelledCol != 0 {
			return ErrAskUserCancelled
		}
		if answered != 0 {
			return ErrAskUserAnswered
		}

		// 3. CAS：只有未批复未取消才推进（并发批复只有一次成功）。
		res, uerr := store.Exec(`
			UPDATE session_messages SET answered = 1
			 WHERE tenant_id = ? AND id = ? AND (chat_id = ? OR chat_id = '')
			   AND answered = 0 AND cancelled = 0 AND kind IN (?, ?)`,
			tenantID, targetID, m.ChatID, StructuredKindReport, StructuredKindAskUser)
		if uerr != nil {
			return fmt.Errorf("mark decision target answered: %w", uerr)
		}
		affected, rerr := res.RowsAffected()
		if rerr != nil {
			return fmt.Errorf("read decision target update rows: %w", rerr)
		}
		if affected == 0 {
			return ErrAskUserAnswered
		}

		decRecordType := structuredRecordType(m)
		if targetRecordType == string(HistoryRecordNotice) {
			decRecordType = string(HistoryRecordNotice)
		}
		decDisplayOnly := boolInt(decRecordType == string(HistoryRecordNotice))
		decCorrID := m.CorrelationID
		if decCorrID == "" {
			decCorrID = targetCorrID
		}

		// 4. 写 decision 行（reply_to 指向被批目标，线程可回溯）。
		ires, ierr := store.Exec(`
			INSERT INTO session_messages
			(tenant_id, role, content, display_only, record_type, created_at, turn_id,
			 chat_id, kind, correlation_id, reply_to, idempotency_key, structured_json,
			 direction, answered, cancelled, sender_type, sender_id, sender_name)
			VALUES (?, ?, ?, ?, ?, ?, 0,
			        ?, 'decision', ?, ?, ?, ?, ?, 0, 0, ?, ?, ?)`,
			tenantID, structuredRole(m), m.Content, decDisplayOnly, decRecordType, canonicalTimestamp(m.CreatedAt),
			m.ChatID, decCorrID, m.ReplyTo, m.IdempotencyKey, m.StructuredJSON,
			m.Direction, m.SenderType, m.SenderID, m.SenderName)
		if ierr != nil {
			// UNIQUE(chat_id, idempotency_key) 并发冲突：回读已有行，保持幂等。
			if m.IdempotencyKey != "" && strings.Contains(strings.ToLower(ierr.Error()), "unique") {
				var existing int64
				if qerr := store.QueryRow(`
					SELECT id FROM session_messages
					 WHERE tenant_id = ? AND chat_id = ? AND idempotency_key = ?
					 LIMIT 1`, tenantID, m.ChatID, m.IdempotencyKey).Scan(&existing); qerr == nil {
					id, created = existing, false
					return nil
				}
			}
			return fmt.Errorf("insert decision: %w", ierr)
		}
		id, ierr = ires.LastInsertId()
		if ierr != nil {
			return fmt.Errorf("read decision id: %w", ierr)
		}
		created = true
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return id, created, nil
}

// AnswerAskUser 原子地把某条 ask_user 标记为已回答/已取消，并写入一行
// kind=answer 的记录。返回 (answerID, questionID, created, error)。
//
// 幂等（双击/重复提交只生效一次）：
//   - 同一 correlation 已有 answer 行：
//     · idempotency_key 相同 → 返回已有 answer（created=false），不重复写；
//     · 不同/为空 → ErrAskUserAnswered。
//   - 已取消 → ErrAskUserCancelled（取消请求本身幂等：同 key 返回已有行）。
func (s *SessionService) AnswerAskUser(tenantID int64, chatID, correlationID, answerText, structuredJSON, idempotencyKey, senderID, senderName string, cancelled bool) (answerID, questionID int64, created bool, err error) {
	if strings.TrimSpace(correlationID) == "" {
		return 0, 0, false, ErrStructuredNotFound
	}
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()

	err = s.withImmediateHistoryWrite(func(store historyQueryExecer) error {
		// 1. 定位问题行（同一 correlation 可能被重复投递，取最新一条）。
		var answered, cancelledCol int
		var qChat, qRecordType string
		qerr := store.QueryRow(`
			SELECT id, COALESCE(chat_id, ''), COALESCE(answered, 0), COALESCE(cancelled, 0), COALESCE(record_type, 'message')
			  FROM session_messages
			 WHERE tenant_id = ? AND kind = 'ask_user' AND correlation_id = ?
			 ORDER BY id DESC LIMIT 1`, tenantID, correlationID).
			Scan(&questionID, &qChat, &answered, &cancelledCol, &qRecordType)
		if errors.Is(qerr, sql.ErrNoRows) {
			return ErrStructuredNotFound
		}
		if qerr != nil {
			return fmt.Errorf("lookup ask_user: %w", qerr)
		}
		if chatID == "" {
			chatID = qChat
		}

		// 2. 已有 answer 行 → 幂等或拒绝。
		var existingAnswerID int64
		var existingKey string
		var existingCancelled int
		aerr := store.QueryRow(`
			SELECT id, COALESCE(idempotency_key, ''), COALESCE(cancelled, 0) FROM session_messages
			 WHERE tenant_id = ? AND kind = 'answer' AND correlation_id = ?
			 ORDER BY id DESC LIMIT 1`, tenantID, correlationID).
			Scan(&existingAnswerID, &existingKey, &existingCancelled)
		if aerr == nil {
			if idempotencyKey != "" && existingKey == idempotencyKey {
				answerID, created = existingAnswerID, false
				return nil
			}
			if existingCancelled != 0 {
				return ErrAskUserCancelled
			}
			return ErrAskUserAnswered
		}
		if !errors.Is(aerr, sql.ErrNoRows) {
			return fmt.Errorf("lookup answer: %w", aerr)
		}

		// 3. 已取消 → 拒绝回答；取消请求本身幂等（返回原问题行）。
		if cancelledCol != 0 {
			if cancelled {
				answerID, created = questionID, false
				return nil
			}
			return ErrAskUserCancelled
		}

		// 4. CAS：只有未答未取消才推进状态（并发双击只有一次成功）。
		flagCol := "answered"
		if cancelled {
			flagCol = "cancelled"
		}
		res, uerr := store.Exec(fmt.Sprintf(`
			UPDATE session_messages SET %s = 1
			 WHERE tenant_id = ? AND id = ? AND answered = 0 AND cancelled = 0`, flagCol),
			tenantID, questionID)
		if uerr != nil {
			return fmt.Errorf("mark ask_user %s: %w", flagCol, uerr)
		}
		affected, rerr := res.RowsAffected()
		if rerr != nil {
			return fmt.Errorf("read ask_user update rows: %w", rerr)
		}
		if affected == 0 {
			return ErrAskUserAnswered
		}

		// 5. 写 answer 行（已存在则幂等返回）。
		if senderName == "" {
			senderName = senderID
		}
		ansDisplayOnly := 0
		ansRecordType := string(HistoryRecordMessage)
		if qRecordType == string(HistoryRecordNotice) {
			ansDisplayOnly = 1
			ansRecordType = string(HistoryRecordNotice)
		}
		ares, ierr := store.Exec(`
			INSERT INTO session_messages
			(tenant_id, role, content, display_only, record_type, created_at, turn_id,
			 chat_id, kind, correlation_id, reply_to, idempotency_key, structured_json,
			 direction, answered, cancelled, sender_type, sender_id, sender_name)
			VALUES (?, 'user', ?, ?, ?, ?, 0,
			        ?, 'answer', ?, ?, ?, ?, 'in', 0, ?, 'user', ?, ?)`,
			tenantID, answerText, ansDisplayOnly, ansRecordType, canonicalTimestamp(time.Now()),
			chatID, correlationID, fmt.Sprintf("%d", questionID), idempotencyKey, structuredJSON,
			boolInt(cancelled), senderID, senderName)
		if ierr != nil {
			if idempotencyKey != "" && strings.Contains(strings.ToLower(ierr.Error()), "unique") {
				if qerr := store.QueryRow(`
					SELECT id FROM session_messages
					 WHERE tenant_id = ? AND chat_id = ? AND idempotency_key = ? LIMIT 1`,
					tenantID, chatID, idempotencyKey).Scan(&existingAnswerID); qerr == nil {
					answerID, created = existingAnswerID, false
					return nil
				}
			}
			return fmt.Errorf("insert answer: %w", ierr)
		}
		answerID, ierr = ares.LastInsertId()
		if ierr != nil {
			return fmt.Errorf("read answer id: %w", ierr)
		}
		created = true
		return nil
	})
	if err != nil {
		return 0, 0, false, err
	}
	return answerID, questionID, created, nil
}

// MarkAskUserCancelled 取消一条未回答的 ask_user（写 kind=answer, cancelled=1）。
func (s *SessionService) MarkAskUserCancelled(tenantID int64, chatID, correlationID, reason, idempotencyKey, senderID string) (int64, int64, bool, error) {
	// 键名统一为 cancel_reason（D-03 契约）：此前是 "reason"，与
	// protocol.AskUserResolvedEvent 的 cancel_reason 不一致，前端/日志要按两套键取。
	payload, _ := json.Marshal(map[string]any{
		"answers":       []any{},
		"cancelled":     true,
		"answered_by":   senderID,
		"cancel_reason": reason,
	})
	return s.AnswerAskUser(tenantID, chatID, correlationID, "已取消", string(payload), idempotencyKey, senderID, senderID, true)
}

// ListStructuredMessages 按 kind（空 = 全部结构化消息）做 keyset 分页。
// cursor 是上一页最后一条的 id；返回按 id DESC（最新在前）。
func (s *SessionService) ListStructuredMessages(tenantID int64, kind string, cursor int64, limit int) ([]StructuredMessage, bool, int64, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	conn, err := s.conn()
	if err != nil {
		return nil, false, 0, err
	}
	q := `SELECT id, COALESCE(chat_id,''), COALESCE(kind,''), COALESCE(correlation_id,''),
	             COALESCE(reply_to,''), COALESCE(idempotency_key,''), COALESCE(structured_json,''),
	             COALESCE(direction,''), COALESCE(answered,0), COALESCE(cancelled,0),
	             role, content, COALESCE(sender_type,''), COALESCE(sender_id,''),
	             COALESCE(sender_name,''), created_at
	        FROM session_messages
	       WHERE tenant_id = ? AND kind <> ''`
	args := []any{tenantID}
	if kind != "" {
		q += ` AND kind = ?`
		args = append(args, kind)
	}
	if cursor > 0 {
		q += ` AND id < ?`
		args = append(args, cursor)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := conn.QueryContext(context.Background(), q, args...)
	if err != nil {
		return nil, false, 0, fmt.Errorf("query structured messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]StructuredMessage, 0, limit)
	for rows.Next() {
		m, err := scanStructuredRow(rows)
		if err != nil {
			return nil, false, 0, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, 0, err
	}
	hasMore := len(out) > limit
	if hasMore {
		out = out[:limit]
	}
	next := int64(0)
	if len(out) > 0 {
		next = out[len(out)-1].ID
	}
	return out, hasMore, next, nil
}

// ListStructuredMessagesAfter 返回 id > afterID 的结构化消息，按 id 升序。
//
// 供 SSE 断线重连做增量补齐：客户端带上已加载的最大 id，精确拉取缺口。
// 「只拉最新一页」在深历史下会丢掉中间的 answer/decision 行，而派生状态
// （answered 由消息流投影得出）依赖这些行 —— 丢一条 decision 就会让已批复
// 的卡片在重连后回退成「待批复」，破坏跨端一致性。所以这里按 id 单调补齐。
func (s *SessionService) ListStructuredMessagesAfter(tenantID int64, kind string, afterID int64, limit int) ([]StructuredMessage, bool, int64, error) {
	if limit <= 0 {
		limit = 200
	}
	if limit > 200 {
		limit = 200
	}
	conn, err := s.conn()
	if err != nil {
		return nil, false, 0, err
	}
	q := `SELECT id, COALESCE(chat_id,''), COALESCE(kind,''), COALESCE(correlation_id,''),
	             COALESCE(reply_to,''), COALESCE(idempotency_key,''), COALESCE(structured_json,''),
	             COALESCE(direction,''), COALESCE(answered,0), COALESCE(cancelled,0),
	             role, content, COALESCE(sender_type,''), COALESCE(sender_id,''),
	             COALESCE(sender_name,''), created_at
	        FROM session_messages
	       WHERE tenant_id = ? AND kind <> '' AND id > ?`
	args := []any{tenantID, afterID}
	if kind != "" {
		q += ` AND kind = ?`
		args = append(args, kind)
	}
	q += ` ORDER BY id ASC LIMIT ?`
	args = append(args, limit+1)

	rows, err := conn.QueryContext(context.Background(), q, args...)
	if err != nil {
		return nil, false, 0, fmt.Errorf("query structured messages after %d: %w", afterID, err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]StructuredMessage, 0, limit)
	for rows.Next() {
		m, err := scanStructuredRow(rows)
		if err != nil {
			return nil, false, 0, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, 0, err
	}
	hasMore := len(out) > limit
	if hasMore {
		out = out[:limit]
	}
	next := afterID
	if len(out) > 0 {
		next = out[len(out)-1].ID
	}
	return out, hasMore, next, nil
}

// ListInbox 返回当前会话待人工处理的结构化消息（收件箱）：
// ask_user（等你回答）+ report（等你批复）。两者都靠 answered/cancelled 出库。
// 按 id DESC（最新在前），cursor = 上一页最后一条 id。
func (s *SessionService) ListInbox(tenantID int64, cursor int64, limit int) ([]StructuredMessage, bool, int64, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	conn, err := s.conn()
	if err != nil {
		return nil, false, 0, err
	}
	q := `SELECT id, COALESCE(chat_id,''), COALESCE(kind,''), COALESCE(correlation_id,''),
	             COALESCE(reply_to,''), COALESCE(idempotency_key,''), COALESCE(structured_json,''),
	             COALESCE(direction,''), COALESCE(answered,0), COALESCE(cancelled,0),
	             role, content, COALESCE(sender_type,''), COALESCE(sender_id,''),
	             COALESCE(sender_name,''), created_at
	        FROM session_messages
	       WHERE tenant_id = ?
	         AND kind IN ('ask_user', 'report')
	         AND answered = 0 AND cancelled = 0`
	args := []any{tenantID}
	if cursor > 0 {
		q += ` AND id < ?`
		args = append(args, cursor)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := conn.QueryContext(context.Background(), q, args...)
	if err != nil {
		return nil, false, 0, fmt.Errorf("query inbox: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]StructuredMessage, 0, limit)
	for rows.Next() {
		m, err := scanStructuredRow(rows)
		if err != nil {
			return nil, false, 0, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, 0, err
	}
	hasMore := len(out) > limit
	if hasMore {
		out = out[:limit]
	}
	next := int64(0)
	if len(out) > 0 {
		next = out[len(out)-1].ID
	}
	return out, hasMore, next, nil
}

// CountInbox 返回待处理结构化消息数量（未读徽标）：ask_user + report。
func (s *SessionService) CountInbox(tenantID int64) (int, error) {
	conn, err := s.conn()
	if err != nil {
		return 0, err
	}
	var n int
	if err := conn.QueryRow(`
		SELECT COUNT(1) FROM session_messages
		 WHERE tenant_id = ?
		   AND kind IN ('ask_user', 'report')
		   AND answered = 0 AND cancelled = 0`,
		tenantID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count inbox: %w", err)
	}
	return n, nil
}

// GetStructuredMessageByID 读取一行结构化消息（测试/线程用）。
func (s *SessionService) GetStructuredMessageByID(tenantID, id int64) (*StructuredMessage, error) {
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}
	row := conn.QueryRow(`
		SELECT id, COALESCE(chat_id,''), COALESCE(kind,''), COALESCE(correlation_id,''),
		       COALESCE(reply_to,''), COALESCE(idempotency_key,''), COALESCE(structured_json,''),
		       COALESCE(direction,''), COALESCE(answered,0), COALESCE(cancelled,0),
		       role, content, COALESCE(sender_type,''), COALESCE(sender_id,''),
		       COALESCE(sender_name,''), created_at
		  FROM session_messages WHERE tenant_id = ? AND id = ?`, tenantID, id)
	m, err := scanStructuredRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrStructuredNotFound
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// GetAskUserByCorrelationID 按「回答钥匙」精确定位提问行（见 common.StructuredStore）。
//
// 定位判据与 AnswerAskUser 逐字一致（kind='ask_user' AND correlation_id，多行取最新），
// 这样「回执正文里引用的卡片」与「CAS 真正推进的那一行」永远是同一张卡。
func (s *SessionService) GetAskUserByCorrelationID(tenantID int64, correlationID string) (*StructuredMessage, error) {
	if strings.TrimSpace(correlationID) == "" {
		return nil, ErrStructuredNotFound
	}
	conn, err := s.conn()
	if err != nil {
		return nil, err
	}
	var id int64
	qerr := conn.QueryRow(`
		SELECT id FROM session_messages
		 WHERE tenant_id = ? AND kind = 'ask_user' AND correlation_id = ?
		 ORDER BY id DESC LIMIT 1`, tenantID, correlationID).Scan(&id)
	if errors.Is(qerr, sql.ErrNoRows) {
		return nil, ErrStructuredNotFound
	}
	if qerr != nil {
		return nil, fmt.Errorf("lookup ask_user by correlation: %w", qerr)
	}
	return s.GetStructuredMessageByID(tenantID, id)
}

// structuredScanner 同时被 *sql.Rows 与 *sql.Row 满足。
type structuredScanner interface {
	Scan(dest ...any) error
}

func scanStructuredRow(sc structuredScanner) (StructuredMessage, error) {
	var m StructuredMessage
	var answered, cancelled int
	var created string
	if err := sc.Scan(&m.ID, &m.ChatID, &m.Kind, &m.CorrelationID, &m.ReplyTo, &m.IdempotencyKey,
		&m.StructuredJSON, &m.Direction, &answered, &cancelled,
		&m.Role, &m.Content, &m.SenderType, &m.SenderID, &m.SenderName, &created); err != nil {
		return StructuredMessage{}, err
	}
	m.Answered = answered != 0
	m.Cancelled = cancelled != 0
	m.CreatedAt = parseStructuredTimestamp(created)
	return m, nil
}

// parseStructuredTimestamp 宽松解析 SQLite 时间列（与 internal.ParseTimestamp 同口径，
// 但避免跨包依赖造成循环；失败时返回零值，由调用方回落到当前时间）。
func parseStructuredTimestamp(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05", "2006-01-02T15:04:05Z",
	} {
		if ts, err := time.Parse(layout, s); err == nil {
			return ts
		}
	}
	return time.Time{}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// maxStructuredDeleteIDs 单次批量删除的上限（收件箱「一键删除」最多一次清这么多行）。
const maxStructuredDeleteIDs = 500

// DeleteStructuredMessages 见 common.StructuredStore 的契约。
//
// 只删 kind != ” 的结构化行：清收件箱绝不该顺手删掉普通聊天消息。
// 与其它写路径一致，先拿 tenant 的 historyLock，避免与回放/压缩并发。
func (s *SessionService) DeleteStructuredMessages(tenantID int64, ids []int64) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	if len(ids) > maxStructuredDeleteIDs {
		return 0, fmt.Errorf("too many ids (%d > %d)", len(ids), maxStructuredDeleteIDs)
	}
	lock := s.db.historyLock(tenantID)
	lock.Lock()
	defer lock.Unlock()

	mu := s.db.writeMutex()
	mu.Lock()
	defer mu.Unlock()

	conn, err := s.conn()
	if err != nil {
		return 0, err
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, 0, len(ids)+1)
	args = append(args, tenantID)
	for _, id := range ids {
		args = append(args, id)
	}
	res, err := conn.ExecContext(context.Background(),
		fmt.Sprintf(`DELETE FROM session_messages WHERE tenant_id = ? AND kind != '' AND id IN (%s)`, ph),
		args...)
	if err != nil {
		return 0, fmt.Errorf("delete structured messages: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}
