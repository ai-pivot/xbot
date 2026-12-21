package sqlite

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	log "xbot/logger"
)

var ErrChatNotFound = errors.New("chat not found")

// UserChat represents a chatroom owned by a user.
type UserChat struct {
	ID        int64
	Channel   string
	SenderID  string
	ChatID    string
	Label     string
	CreatedAt time.Time
}

// UserChatWithPreview extends UserChat with tenant metadata (last active, message preview).

// ChatService manages user chatrooms (multi-chat support).
type ChatService struct {
	db *DB
}

// NewChatService creates a new ChatService.
func NewChatService(db *DB) *ChatService {
	return &ChatService{db: db}
}

// ListUserChats returns all chatrooms for a user in a given channel.
// Includes the default chat (chatID=senderID) even if not in user_chats table.
// If currentChatID is non-empty, marks that chat as current.
// Uses a single SQL query with LEFT JOIN to avoid N+1 per-chatID queries.
//
// Pagination: offset/limit page over the user_chats rows ONLY. The default chat
// (chat_id == senderID, not stored in user_chats) is always returned first and
// never counts toward offset/limit. Rows are ordered by last_active desc
// (matching the frontend time buckets today→yesterday→earlier), then pinned
// (sort_order>0 ascending), then created_at desc. This keeps the most recently
// active sessions on page one — NOT the oldest.
// hasMore reports whether more user_chats rows exist beyond offset+limit.
func (s *ChatService) ListUserChats(channel, senderID, currentChatID string, offset, limit int) ([]UserChatWithPreview, bool, error) {
	conn := s.db.Conn()

	// Default chat (chat_id == senderID) is always first and not paginated.
	chatIDs := []string{senderID}

	// Count user_chats rows (excluding the default chat and hidden side/archived/tombstone tenants) for hasMore.
	var totalRows int
	if err := conn.QueryRow(
		`SELECT COUNT(*) FROM user_chats uc
		 LEFT JOIN tenants t ON t.channel = uc.channel AND t.chat_id = uc.chat_id
		 WHERE uc.channel = ? AND uc.sender_id = ? AND uc.chat_id != ?
		   AND COALESCE(t.visibility, 'normal') = 'normal'`,
		channel, senderID, senderID,
	).Scan(&totalRows); err != nil {
		return nil, false, fmt.Errorf("count user chats: %w", err)
	}

	rows, err := conn.Query(
		`SELECT uc.chat_id, uc.label, uc.created_at, uc.sort_order
		 FROM user_chats uc
		 LEFT JOIN tenants t ON t.channel = uc.channel AND t.chat_id = uc.chat_id
		 WHERE uc.channel = ? AND uc.sender_id = ? AND uc.chat_id != ?
		   AND COALESCE(t.visibility, 'normal') = 'normal'
		 ORDER BY
		   t.last_active_at DESC,
		   CASE WHEN uc.sort_order > 0 THEN 0 ELSE 1 END,
		   uc.sort_order ASC,
		   uc.created_at ASC
		 LIMIT ? OFFSET ?`,
		channel, senderID, senderID, limit, offset,
	)
	if err != nil {
		return nil, false, fmt.Errorf("list user chats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type chatMeta struct {
		label     string
		createdAt time.Time
		sortOrder int
	}
	chatMap := map[string]chatMeta{}
	for rows.Next() {
		var cid, label string
		var createdAt time.Time
		var sortOrder int
		if err := rows.Scan(&cid, &label, &createdAt, &sortOrder); err != nil {
			continue
		}
		chatIDs = append(chatIDs, cid)
		chatMap[cid] = chatMeta{label: label, createdAt: createdAt, sortOrder: sortOrder}
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterate user chats: %w", err)
	}

	// hasMore: whether more user_chats rows exist beyond offset+limit.
	// limit < 0 means "no pagination" (used by ChatList / admin full views), so
	// hasMore is always false in that mode.
	hasMore := limit >= 0 && offset+limit < totalRows

	if len(chatIDs) == 0 {
		return nil, hasMore, nil
	}

	// Single query: LEFT JOIN tenants + latest session message preview for all chatIDs.
	placeholders := make([]string, len(chatIDs))
	args := make([]any, 0, len(chatIDs)+1)
	args = append(args, channel)
	for i, cid := range chatIDs {
		placeholders[i] = "?"
		args = append(args, cid)
	}

	// v71（每会话一个 DB）：preview 改读 tenants.preview 列（写入路径维护 ——
	// TenantSession 的 append 钩子 / 迁移回填 / rewind/clear 重算都写这一列）。
	// 旧子查询 JOIN session_messages（拆库后主库没有消息数据 —— 消息在每会话
	// 独立库里，跨库 JOIN 不可能）。语义以 eligible 追加为准：最新一条
	// role IN (user,assistant) 且非 display_only 的**钩子路径**追加消息，
	// substr 256（写入侧截断），读取侧 Go truncate 80 runes 不变。
	// ⚠️ TenantSession.AddMessage / AddMessageWithID 不走钩子（卡片回复/
	// persistMsg 用），preview 不由它们更新 —— 与旧子查询（拿最新行）非逐字
	// 等价，但通常更好（旧子查询会拿到空 content 的收尾行）。
	query := fmt.Sprintf(`
		SELECT t.chat_id, t.last_active_at,
			COALESCE(t.preview, '') AS preview
		FROM tenants t
		WHERE t.channel = ? AND t.chat_id IN (%s)
	`, strings.Join(placeholders, ","))

	rows2, err := conn.Query(query, args...)
	if err != nil {
		return nil, false, fmt.Errorf("query tenant metadata: %w", err)
	}
	defer func() { _ = rows2.Close() }()

	tenantInfo := map[string]struct {
		lastActive time.Time
		preview    string
	}{}
	for rows2.Next() {
		var cid string
		var lastActive time.Time
		var preview sql.NullString
		if err := rows2.Scan(&cid, &lastActive, &preview); err != nil {
			continue
		}
		tenantInfo[cid] = struct {
			lastActive time.Time
			preview    string
		}{lastActive: lastActive, preview: preview.String}
	}
	if err := rows2.Err(); err != nil {
		return nil, false, fmt.Errorf("iterate tenant metadata: %w", err)
	}

	// Build result preserving chatIDs order
	var result []UserChatWithPreview
	for _, cid := range chatIDs {
		info, hasTenant := tenantInfo[cid]
		lastActive := time.Time{}
		preview := ""
		if hasTenant {
			lastActive = info.lastActive
			preview = info.preview
		}

		meta := chatMap[cid]
		label := meta.label
		if label == "" && cid == senderID {
			label = "默认会话"
		}

		result = append(result, UserChatWithPreview{
			ChatID:     cid,
			Label:      label,
			LastActive: lastActive,
			Preview:    truncate(preview, 80),
			IsCurrent:  cid == currentChatID,
			CreatedAt:  meta.createdAt,
			SortOrder:  meta.sortOrder,
		})
	}

	return result, hasMore, nil
}

// CreateChat creates a new chatroom for a user. Returns the new chatID.
func (s *ChatService) CreateChat(channel, senderID, label string) (string, error) {
	return s.createChat(channel, senderID, label)
}

func (s *ChatService) createChat(channel, senderID, label string) (string, error) {
	conn := s.db.Conn()

	// Generate a unique chat ID
	var chatID string
	for i := 0; i < 10; i++ {
		var hex string
		err := conn.QueryRow("SELECT hex(randomblob(6))").Scan(&hex)
		if err != nil {
			return "", fmt.Errorf("generate chat id: %w", err)
		}
		chatID = "chat_" + hex

		// Check uniqueness
		var count int
		err = conn.QueryRow(
			"SELECT COUNT(*) FROM user_chats WHERE channel = ? AND sender_id = ? AND chat_id = ?",
			channel, senderID, chatID,
		).Scan(&count)
		if err == nil && count == 0 {
			break
		}
		chatID = ""
	}
	if chatID == "" {
		return "", fmt.Errorf("failed to generate unique chat id")
	}

	if label == "" {
		autoName, err := generateChatLabel()
		if err != nil {
			label = "新会话"
		} else {
			label = autoName
		}
	}

	_, err := conn.Exec(
		"INSERT INTO user_chats (channel, sender_id, chat_id, label) VALUES (?, ?, ?, ?)",
		channel, senderID, chatID, label,
	)
	if err != nil {
		return "", fmt.Errorf("create chat: %w", err)
	}

	log.WithFields(log.Fields{
		"channel": channel, "sender": senderID, "chat_id": chatID, "label": label,
	}).Info("Chat created")
	return chatID, nil
}

// UpdateChatSortOrders batch-updates sort_order for multiple chats.
// orders is a map of chatID → sort_order. Only web-channel chats are updated.
func (s *ChatService) UpdateChatSortOrders(channel, senderID string, orders map[string]int) error {
	// Process-wide write gate — see db.writeMutex.
	mu := s.db.writeMutex()
	mu.Lock()
	defer mu.Unlock()

	conn := s.db.Conn()
	tx, err := conn.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for chatID, order := range orders {
		if _, err := tx.Exec(
			"UPDATE user_chats SET sort_order = ? WHERE channel = ? AND sender_id = ? AND chat_id = ?",
			order, channel, senderID, chatID,
		); err != nil {
			return fmt.Errorf("update sort_order for %s: %w", chatID, err)
		}
	}
	return tx.Commit()
}

// DeleteChat removes a chatroom. Deletes the tenant and all associated data (cascading).
func (s *ChatService) DeleteChat(channel, senderID, chatID string) error {

	conn := s.db.Conn()

	// Verify ownership via user_chats table
	var count int
	err := conn.QueryRow(
		"SELECT COUNT(*) FROM user_chats WHERE channel = ? AND sender_id = ? AND chat_id = ?",
		channel, senderID, chatID,
	).Scan(&count)
	if err != nil {
		return fmt.Errorf("check chat ownership: %w", err)
	}

	// Resolve the tenant id BEFORE deleting the tenant row: iteration_history
	// has no FK to tenants (removed on purpose in v56), so it must be deleted
	// explicitly by tenant_id. ErrNoRows (no tenant — CLI session without
	// persistence yet) leaves tenantID 0, matching DeleteTenant's behavior.
	var tenantID int64
	_ = conn.QueryRow(
		"SELECT id FROM tenants WHERE channel = ? AND chat_id = ?",
		channel, chatID,
	).Scan(&tenantID)

	// Process-wide write gate — see db.writeMutex.
	mu := s.db.writeMutex()
	mu.Lock()
	defer mu.Unlock()

	tx, err := conn.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Delete iteration_history (no FK cascade — see tenant id resolution above).
	if _, err := tx.Exec("DELETE FROM iteration_history WHERE tenant_id = ?", tenantID); err != nil {
		return fmt.Errorf("delete iteration history: %w", err)
	}
	// Delete chat-scoped rows that have no FK cascade: otherwise a deleted
	// chat's cron job keeps firing (GetOrCreateSession resurrects the tenant)
	// and its event triggers / pending resumes keep targeting a dead session.
	if _, err := tx.Exec("DELETE FROM cron_jobs WHERE channel = ? AND chat_id = ?", channel, chatID); err != nil {
		return fmt.Errorf("delete cron jobs: %w", err)
	}
	if _, err := tx.Exec("DELETE FROM event_triggers WHERE channel = ? AND chat_id = ?", channel, chatID); err != nil {
		return fmt.Errorf("delete event triggers: %w", err)
	}
	if _, err := tx.Exec("DELETE FROM pending_resumes WHERE channel = ? AND chat_id = ?", channel, chatID); err != nil {
		return fmt.Errorf("delete pending resumes: %w", err)
	}
	// Clean up v6 interaction rows (ask_cards, review_comments, artifacts) so
	// deleted sessions leave zero ghost pending asks in GlobalAsksBadge.
	_, _ = tx.Exec("DELETE FROM ask_cards WHERE channel = ? AND chat_id = ?", channel, chatID)
	_, _ = tx.Exec("DELETE FROM review_comments WHERE channel = ? AND chat_id = ?", channel, chatID)
	_, _ = tx.Exec("DELETE FROM artifact_revisions WHERE artifact_id IN (SELECT id FROM session_artifacts WHERE (channel = ? AND chat_id = ?) OR (root_channel = ? AND root_chat_id = ?))", channel, chatID, channel, chatID)
	_, _ = tx.Exec("DELETE FROM session_artifacts WHERE (channel = ? AND chat_id = ?) OR (root_channel = ? AND root_chat_id = ?)", channel, chatID, channel, chatID)

	// A session can acquire labels from more than one authenticated surface
	// (for example cli_user plus an admin Web identity). Delete them together
	// so a later session with the same key cannot inherit stale metadata.
	_, err = tx.Exec(
		"DELETE FROM user_chats WHERE channel = ? AND chat_id = ?",
		channel, chatID,
	)
	if err != nil {
		return fmt.Errorf("delete chat record: %w", err)
	}

	// Delete tenant (cascades to session_messages, memory, etc.) regardless of user_chats.
	// CLI sessions may not have a user_chats entry but still have tenant data.
	result, err := tx.Exec(
		"DELETE FROM tenants WHERE channel = ? AND chat_id = ?",
		channel, chatID,
	)
	if err != nil {
		return fmt.Errorf("delete tenant: %w", err)
	}

	rows, _ := result.RowsAffected()
	if rows == 0 && count == 0 {
		return ErrChatNotFound
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit chat deletion: %w", err)
	}

	log.WithFields(log.Fields{
		"channel": channel, "sender": senderID, "chat_id": chatID,
	}).Info("Chat deleted")
	return nil
}

// RenameChat updates the label of a chatroom.
func (s *ChatService) RenameChat(channel, senderID, chatID, label string) error {
	// Upsert: try UPDATE first (any channel), then INSERT if no row exists.
	// This handles renaming CLI/feishu sessions from the Web UI, where the
	// caller passes channel="web" but the session lives under a different channel.
	conn := s.db.Conn()
	_, err := conn.Exec(`
		INSERT INTO user_chats (channel, sender_id, chat_id, label)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(channel, sender_id, chat_id) DO UPDATE SET
			label = excluded.label`,
		channel, senderID, chatID, label,
	)
	return err
}

// generateChatLabel creates a random session label like "Agent-brave-fox".
// Mirrors channel.GenerateSessionName to avoid import cycles.
func generateChatLabel() (string, error) {
	adjs := []string{
		"brave", "calm", "swift", "keen", "warm", "witty", "sage", "brisk",
		"cool", "bold", "sharp", "lucid", "sunny", "frank", "deft", "astute",
	}
	nouns := []string{
		"fox", "hawk", "lynx", "dove", "panda", "otter", "falcon", "heron",
		"stone", "flame", "brook", "cedar", "comet", "coral", "ember", "zephyr",
	}
	adjIdx, err := rand.Int(rand.Reader, big.NewInt(int64(len(adjs))))
	if err != nil {
		return "", err
	}
	nounIdx, err := rand.Int(rand.Reader, big.NewInt(int64(len(nouns))))
	if err != nil {
		return "", err
	}
	return "Agent-" + adjs[adjIdx.Int64()] + "-" + nouns[nounIdx.Int64()], nil
}

func truncate(s string, maxRunes int) string {
	// Guard: maxRunes < 4 makes maxRunes-3 negative — runes[:negative] panics.
	// Nothing sensible to clip; return the input unchanged.
	if maxRunes < 4 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes-3]) + "..."
}

// GetSenderForChat looks up the sender_id (user) that owns a given chat session.
// Returns ("", nil) if no owner found (session not in DB).
func (s *ChatService) GetSenderForChat(channel, chatID string) (string, error) {
	var senderID string
	err := s.db.Conn().QueryRow(
		"SELECT sender_id FROM user_chats WHERE channel = ? AND chat_id = ? LIMIT 1",
		channel, chatID,
	).Scan(&senderID)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", nil
		}
		return "", fmt.Errorf("get sender for chat: %w", err)
	}
	return senderID, nil
}

// GetChatOwner resolves the channel and sender owning a session. chat_id is unique
// in practice, so the lookup spans channels; empty results mean "not registered".
func (s *ChatService) GetChatOwner(chatID string) (string, string, error) {
	var channel, senderID string
	err := s.db.Conn().QueryRow(
		"SELECT channel, sender_id FROM user_chats WHERE chat_id = ? ORDER BY created_at DESC LIMIT 1",
		chatID,
	).Scan(&channel, &senderID)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", "", nil
		}
		return "", "", fmt.Errorf("get chat owner: %w", err)
	}
	return channel, senderID, nil
}

// GetChatLabel returns the user-assigned label of a session, or "" when the
// session has no label (or is unknown). Same shape as GetSenderForChat.
func (s *ChatService) GetChatLabel(channel, chatID string) (string, error) {
	var label string
	err := s.db.Conn().QueryRow(
		"SELECT label FROM user_chats WHERE channel = ? AND chat_id = ? AND label != '' LIMIT 1",
		channel, chatID,
	).Scan(&label)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", nil
		}
		return "", fmt.Errorf("get chat label: %w", err)
	}
	return label, nil
}
