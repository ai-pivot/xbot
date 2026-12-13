package pg

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"xbot/storage/common"
	"xbot/storage/sqlite"
)

type tenantStore struct {
	pool *pgxpool.Pool
}

func newTenantStore(pool *pgxpool.Pool) TenantStore {
	return &tenantStore{pool: pool}
}

func (s *tenantStore) GetOrCreateTenantID(channel, chatID string) (int64, error) {
	ctx := context.Background()
	var id int64
	err := s.pool.QueryRow(ctx,
		`INSERT INTO tenants (channel, chat_id) VALUES ($1, $2)
		 ON CONFLICT (channel, chat_id) DO UPDATE SET last_active_at = now()
		 RETURNING id`, channel, chatID).Scan(&id)
	return id, err
}

func (s *tenantStore) GetTenantIDByChannelChatID(channel, chatID string) (int64, error) {
	ctx := context.Background()
	var id int64
	err := s.pool.QueryRow(ctx,
		`SELECT id FROM tenants WHERE channel = $1 AND chat_id = $2`, channel, chatID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

func (s *tenantStore) GetTenantInfo(tenantID int64) (string, string, error) {
	ctx := context.Background()
	var ch, cid string
	err := s.pool.QueryRow(ctx,
		`SELECT channel, chat_id FROM tenants WHERE id = $1`, tenantID).Scan(&ch, &cid)
	return ch, cid, err
}

func (s *tenantStore) DeleteTenant(tenantID int64) error {
	ctx := context.Background()
	_, err := s.pool.Exec(ctx, `DELETE FROM tenants WHERE id = $1`, tenantID)
	return err
}

func (s *tenantStore) DeleteTenantHistory(tenantID int64) error {
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `DELETE FROM iteration_history WHERE tenant_id = $1`, tenantID); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM session_messages WHERE tenant_id = $1`, tenantID)
	return err
}

func (s *tenantStore) TouchTenantID(channel, chatID string) error {
	ctx := context.Background()
	_, err := s.pool.Exec(ctx,
		`UPDATE tenants SET last_active_at = now() WHERE channel = $1 AND chat_id = $2`,
		channel, chatID)
	return err
}

func (s *tenantStore) SetTenantDBPath(tenantID int64, dbPath string) error {
	ctx := context.Background()
	_, err := s.pool.Exec(ctx, `UPDATE tenants SET db_path = $1 WHERE id = $2`, dbPath, tenantID)
	return err
}

func (s *tenantStore) SetTenantMigrated(tenantID int64) error {
	ctx := context.Background()
	_, err := s.pool.Exec(ctx, `UPDATE tenants SET migrated = true WHERE id = $1`, tenantID)
	return err
}

func (s *tenantStore) GetTenantDBInfo(tenantID int64) (sqlite.TenantDBInfo, error) {
	ctx := context.Background()
	var info sqlite.TenantDBInfo
	var migrated bool
	err := s.pool.QueryRow(ctx,
		`SELECT db_path, migrated FROM tenants WHERE id = $1`, tenantID).Scan(&info.DBPath, &migrated)
	if err != nil {
		return info, err
	}
	info.Migrated = migrated
	return info, nil
}

func (s *tenantStore) SetTenantSubscription(channel, chatID, subscriptionID, model string) error {
	ctx := context.Background()
	_, err := s.pool.Exec(ctx,
		`UPDATE tenants SET subscription_id = $1, model = $2 WHERE channel = $3 AND chat_id = $4`,
		subscriptionID, model, channel, chatID)
	return err
}

func (s *tenantStore) GetTenantSubscription(channel, chatID string) (string, string, error) {
	ctx := context.Background()
	var subID, model string
	err := s.pool.QueryRow(ctx,
		`SELECT subscription_id, model FROM tenants WHERE channel = $1 AND chat_id = $2`,
		channel, chatID).Scan(&subID, &model)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	return subID, model, err
}

func (s *tenantStore) SetTenantRunner(channel, chatID, runnerID string) error {
	ctx := context.Background()
	_, err := s.pool.Exec(ctx,
		`UPDATE tenants SET runner_id = $1 WHERE channel = $2 AND chat_id = $3`,
		runnerID, channel, chatID)
	return err
}

func (s *tenantStore) GetTenantRunner(channel, chatID string) (string, error) {
	ctx := context.Background()
	var runnerID string
	err := s.pool.QueryRow(ctx,
		`SELECT runner_id FROM tenants WHERE channel = $1 AND chat_id = $2`,
		channel, chatID).Scan(&runnerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return runnerID, err
}

func (s *tenantStore) ClearSubscriptionFromTenants(subID string) error {
	ctx := context.Background()
	_, err := s.pool.Exec(ctx,
		`UPDATE tenants SET subscription_id = '', model = '' WHERE subscription_id = $1`, subID)
	return err
}

func (s *tenantStore) SetTenantCWD(tenantID int64, cwd string) error {
	ctx := context.Background()
	_, err := s.pool.Exec(ctx, `UPDATE tenants SET cwd = $1 WHERE id = $2`, cwd, tenantID)
	return err
}

func (s *tenantStore) GetTenantCWD(tenantID int64) (string, error) {
	ctx := context.Background()
	var cwd string
	err := s.pool.QueryRow(ctx, `SELECT cwd FROM tenants WHERE id = $1`, tenantID).Scan(&cwd)
	return cwd, err
}

func (s *tenantStore) SetTenantPreview(tenantID int64, content string) error {
	ctx := context.Background()
	_, err := s.pool.Exec(ctx, `UPDATE tenants SET preview = $1 WHERE id = $2`, sanitizeText(content), tenantID)
	return err
}

func (s *tenantStore) CreateChat(channel, senderID, label string) (string, error) {
	ctx := context.Background()
	chatID := fmt.Sprintf("chat_%016X", time.Now().UnixNano())
	_, err := s.pool.Exec(ctx,
		`INSERT INTO user_chats (channel, sender_id, chat_id, label) VALUES ($1, $2, $3, $4)`,
		channel, senderID, chatID, label)
	return chatID, err
}

func (s *tenantStore) DeleteChat(channel, senderID, chatID string) error {
	ctx := context.Background()
	_, err := s.pool.Exec(ctx,
		`DELETE FROM user_chats WHERE channel = $1 AND sender_id = $2 AND chat_id = $3`,
		channel, senderID, chatID)
	return err
}

func (s *tenantStore) RenameChat(channel, senderID, chatID, label string) error {
	ctx := context.Background()
	_, err := s.pool.Exec(ctx,
		`UPDATE user_chats SET label = $1 WHERE channel = $2 AND sender_id = $3 AND chat_id = $4`,
		label, channel, senderID, chatID)
	return err
}

func (s *tenantStore) ListUserChats(channel, senderID, currentChatID string, offset, limit int) ([]sqlite.UserChatWithPreview, bool, error) {
	ctx := context.Background()
	rows, err := s.pool.Query(ctx,
		`SELECT uc.chat_id, uc.label, uc.created_at, uc.sort_order,
		        COALESCE(t.preview, '') AS preview,
		        COALESCE(t.last_active_at, uc.created_at) AS last_active
		 FROM user_chats uc
		 LEFT JOIN tenants t ON t.channel = uc.channel AND t.chat_id = uc.chat_id
		 WHERE uc.channel = $1 AND uc.sender_id = $2
		   AND COALESCE(t.visibility, 'normal') = 'normal'
		 ORDER BY last_active DESC NULLS LAST, uc.sort_order ASC, uc.created_at ASC
		 LIMIT $3 OFFSET $4`,
		channel, senderID, limit+1, offset)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var result []sqlite.UserChatWithPreview
	for rows.Next() {
		var r sqlite.UserChatWithPreview
		var createdAt, lastActive time.Time
		if err := rows.Scan(&r.ChatID, &r.Label, &createdAt, &r.SortOrder, &r.Preview, &lastActive); err != nil {
			return nil, false, err
		}
		r.LastActive = lastActive
		r.CreatedAt = createdAt
		r.IsCurrent = r.ChatID == currentChatID
		result = append(result, r)
	}
	hasMore := len(result) > limit
	if hasMore {
		result = result[:limit]
	}
	return result, hasMore, rows.Err()
}

func (s *tenantStore) UpdateChatSortOrders(channel, senderID string, orders map[string]int) error {
	ctx := context.Background()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for chatID, order := range orders {
		if _, err := tx.Exec(ctx,
			`UPDATE user_chats SET sort_order = $1 WHERE channel = $2 AND sender_id = $3 AND chat_id = $4`,
			order, channel, senderID, chatID); err != nil {
			return fmt.Errorf("update sort_order for %s: %w", chatID, err)
		}
	}
	return tx.Commit(ctx)
}

func (s *tenantStore) ListDistinctChannels() ([]string, error) {
	ctx := context.Background()
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT channel FROM tenants WHERE chat_id != '_shared' ORDER BY channel`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var channels []string
	for rows.Next() {
		var ch string
		if err := rows.Scan(&ch); err != nil {
			return nil, err
		}
		channels = append(channels, ch)
	}
	return channels, rows.Err()
}

func (s *tenantStore) ListTenants() ([]sqlite.TenantInfo, error) {
	ctx := context.Background()
	rows, err := s.pool.Query(ctx,
		`SELECT t.id, t.channel, t.chat_id, COALESCE(c.label, '') AS label,
		        t.subscription_id, t.model, COALESCE(t.runner_id, '') AS runner_id,
		        t.created_at, t.last_active_at,
		        COALESCE(t.preview, '') AS preview, COALESCE(c.sort_order, 0) AS sort_order
		 FROM tenants t
		 LEFT JOIN user_chats c ON c.channel = t.channel AND c.chat_id = t.chat_id
		 WHERE t.channel != '_shared' AND COALESCE(t.visibility, 'normal') = 'normal'
		 ORDER BY t.last_active_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("list tenants: %w", err)
	}
	defer rows.Close()
	var tenants []sqlite.TenantInfo
	for rows.Next() {
		var t sqlite.TenantInfo
		if err := rows.Scan(&t.ID, &t.Channel, &t.ChatID, &t.Label,
			&t.SubscriptionID, &t.Model, &t.RunnerID, &t.CreatedAt, &t.LastActiveAt,
			&t.Preview, &t.SortOrder); err != nil {
			return nil, fmt.Errorf("scan tenant: %w", err)
		}
		tenants = append(tenants, t)
	}
	return tenants, rows.Err()
}

func (s *tenantStore) GetSenderForChat(channel, chatID string) (string, error) {
	ctx := context.Background()
	var senderID string
	err := s.pool.QueryRow(ctx,
		`SELECT sender_id FROM user_chats WHERE channel = $1 AND chat_id = $2 ORDER BY created_at DESC LIMIT 1`,
		channel, chatID).Scan(&senderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return senderID, err
}

// GetChatOwner resolves the channel and sender owning a session. chat_id is unique
// in practice, so the lookup spans channels; empty results mean "not registered".
func (s *tenantStore) GetChatOwner(chatID string) (string, string, error) {
	ctx := context.Background()
	var channel, senderID string
	err := s.pool.QueryRow(ctx,
		`SELECT channel, sender_id FROM user_chats WHERE chat_id = $1
		 ORDER BY created_at DESC LIMIT 1`, chatID).Scan(&channel, &senderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("get chat owner: %w", err)
	}
	return channel, senderID, nil
}

// GetChatLabel returns the user-assigned label of a session ("" when unset or
// unknown) — the backend-agnostic replacement for the direct user_chats SELECT.
func (s *tenantStore) GetChatLabel(channel, chatID string) (string, error) {
	ctx := context.Background()
	var label string
	err := s.pool.QueryRow(ctx,
		`SELECT label FROM user_chats WHERE channel = $1 AND chat_id = $2 AND label != ''
		 ORDER BY created_at DESC LIMIT 1`,
		channel, chatID).Scan(&label)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get chat label: %w", err)
	}
	return label, nil
}

func (s *tenantStore) AddPendingResume(channel, chatID, senderID string) error {
	ctx := context.Background()
	_, err := s.pool.Exec(ctx,
		`INSERT INTO pending_resumes (channel, chat_id, sender_id, content)
		 VALUES ($1, $2, $3, '')
		 ON CONFLICT (channel, chat_id) DO UPDATE SET sender_id = $3`,
		channel, chatID, senderID)
	return err
}

func (s *tenantStore) GetSessionSenderID(channel, chatID string) (string, error) {
	ctx := context.Background()
	var senderID string
	err := s.pool.QueryRow(ctx,
		`SELECT sender_id FROM user_chats WHERE channel = $1 AND chat_id = $2 ORDER BY created_at DESC LIMIT 1`,
		channel, chatID).Scan(&senderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return senderID, err
}

func (s *tenantStore) ListPendingResumes() ([]sqlite.PendingResume, error) {
	ctx := context.Background()
	rows, err := s.pool.Query(ctx,
		`SELECT channel, chat_id, sender_id, created_at::text FROM pending_resumes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []sqlite.PendingResume
	for rows.Next() {
		var r sqlite.PendingResume
		if err := rows.Scan(&r.Channel, &r.ChatID, &r.SenderID, &r.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

func (s *tenantStore) ClearPendingResume(channel, chatID string) error {
	ctx := context.Background()
	_, err := s.pool.Exec(ctx, `DELETE FROM pending_resumes WHERE channel = $1 AND chat_id = $2`, channel, chatID)
	return err
}

func (s *tenantStore) GetTenantLineage(tenantID int64) (TenantLineage, error) {
	ctx := context.Background()
	var lin TenantLineage
	var forkTurnID int64
	var lastActive time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT t.id, t.channel, t.chat_id,
		       COALESCE((SELECT uc.label FROM user_chats uc WHERE uc.channel = t.channel AND uc.chat_id = t.chat_id AND uc.label != '' ORDER BY uc.id DESC LIMIT 1), ''),
		       COALESCE(t.parent_tenant_id, 0),
		       COALESCE(p.channel, ''), COALESCE(p.chat_id, ''),
		       COALESCE(t.fork_upto_history_id, 0), COALESCE(t.fork_turn_id, 0),
		       COALESCE(t.fork_kind, ''), COALESCE(t.visibility, 'normal'),
		       COALESCE(t.lineage_root_id, 0), COALESCE(t.lineage_depth, 0),
		       COALESCE(t.preview, ''), t.last_active_at
		  FROM tenants t
		  LEFT JOIN tenants p ON t.parent_tenant_id > 0 AND p.id = t.parent_tenant_id AND p.channel <> '_shared' AND p.chat_id <> '_shared'
		 WHERE t.id = $1
	`, tenantID).Scan(
		&lin.TenantID, &lin.Channel, &lin.ChatID, &lin.Label,
		&lin.ParentTenantID, &lin.ParentChannel, &lin.ParentChatID,
		&lin.ForkUpToHistoryID, &forkTurnID,
		&lin.ForkKind, &lin.Visibility,
		&lin.LineageRootID, &lin.LineageDepth,
		&lin.Preview, &lastActive,
	)
	if err != nil {
		return TenantLineage{}, err
	}
	if forkTurnID > 0 {
		lin.ForkTurnID = uint64(forkTurnID)
	}
	lin.LastActive = lastActive.UnixNano()
	return lin, nil
}

func (s *tenantStore) SetTenantLineage(lin TenantLineage) error {
	ctx := context.Background()
	vis := lin.Visibility
	if vis == "" {
		vis = common.VisibilityNormal
	}
	if _, err := s.pool.Exec(ctx, `
		UPDATE tenants
		   SET parent_tenant_id = $1, fork_upto_history_id = $2, fork_turn_id = $3,
		       fork_kind = $4, visibility = $5, lineage_root_id = $6, lineage_depth = $7
		 WHERE id = $8
	`, lin.ParentTenantID, lin.ForkUpToHistoryID, int64(lin.ForkTurnID),
		lin.ForkKind, vis, lin.LineageRootID, lin.LineageDepth, lin.TenantID); err != nil {
		return err
	}
	_, _ = s.pool.Exec(ctx, `
		UPDATE session_catalog
		   SET parent_tenant_id = $1, parent_channel = $2, parent_chat_id = $3,
		       fork_upto_history_id = $4, fork_turn_id = $5, fork_kind = $6,
		       visibility = $7, lineage_root_id = $8, lineage_depth = $9
		 WHERE tenant_id = $10 OR (channel = $11 AND chat_id = $12)
	`, lin.ParentTenantID, lin.ParentChannel, lin.ParentChatID,
		lin.ForkUpToHistoryID, int64(lin.ForkTurnID), lin.ForkKind,
		vis, lin.LineageRootID, lin.LineageDepth,
		lin.TenantID, lin.Channel, lin.ChatID)
	return nil
}

func (s *tenantStore) SetTenantVisibility(tenantID int64, visibility, forkKind string) error {
	ctx := context.Background()
	if visibility == "" {
		visibility = common.VisibilityNormal
	}
	if _, err := s.pool.Exec(ctx, `UPDATE tenants SET visibility = $1, fork_kind = $2 WHERE id = $3`, visibility, forkKind, tenantID); err != nil {
		return err
	}
	_, _ = s.pool.Exec(ctx, `UPDATE session_catalog SET visibility = $1, fork_kind = $2 WHERE tenant_id = $3`, visibility, forkKind, tenantID)
	return nil
}

func (s *tenantStore) ListLineageFamily(lineageRootID int64) ([]TenantLineage, error) {
	if lineageRootID <= 0 {
		return nil, nil
	}
	ctx := context.Background()
	rows, err := s.pool.Query(ctx, `
		SELECT t.id, t.channel, t.chat_id,
		       COALESCE((SELECT uc.label FROM user_chats uc WHERE uc.channel = t.channel AND uc.chat_id = t.chat_id AND uc.label != '' ORDER BY uc.id DESC LIMIT 1), ''),
		       COALESCE(t.parent_tenant_id, 0),
		       COALESCE(p.channel, ''), COALESCE(p.chat_id, ''),
		       COALESCE(t.fork_upto_history_id, 0), COALESCE(t.fork_turn_id, 0),
		       COALESCE(t.fork_kind, ''), COALESCE(t.visibility, 'normal'),
		       COALESCE(t.lineage_root_id, 0), COALESCE(t.lineage_depth, 0),
		       COALESCE(t.preview, ''), t.last_active_at
		  FROM tenants t
		  LEFT JOIN tenants p ON t.parent_tenant_id > 0 AND p.id = t.parent_tenant_id AND p.channel <> '_shared' AND p.chat_id <> '_shared'
		 WHERE t.lineage_root_id = $1 OR t.id = $1
		 ORDER BY t.lineage_depth ASC, t.id ASC
	`, lineageRootID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPGLineages(rows)
}

func (s *tenantStore) ListDirectChildren(parentTenantID int64) ([]TenantLineage, error) {
	if parentTenantID <= 0 {
		return nil, nil
	}
	ctx := context.Background()
	rows, err := s.pool.Query(ctx, `
		SELECT t.id, t.channel, t.chat_id,
		       COALESCE((SELECT uc.label FROM user_chats uc WHERE uc.channel = t.channel AND uc.chat_id = t.chat_id AND uc.label != '' ORDER BY uc.id DESC LIMIT 1), ''),
		       COALESCE(t.parent_tenant_id, 0),
		       COALESCE(p.channel, ''), COALESCE(p.chat_id, ''),
		       COALESCE(t.fork_upto_history_id, 0), COALESCE(t.fork_turn_id, 0),
		       COALESCE(t.fork_kind, ''), COALESCE(t.visibility, 'normal'),
		       COALESCE(t.lineage_root_id, 0), COALESCE(t.lineage_depth, 0),
		       COALESCE(t.preview, ''), t.last_active_at
		  FROM tenants t
		  LEFT JOIN tenants p ON t.parent_tenant_id > 0 AND p.id = t.parent_tenant_id AND p.channel <> '_shared' AND p.chat_id <> '_shared'
		 WHERE t.parent_tenant_id = $1
		 ORDER BY t.id ASC
	`, parentTenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPGLineages(rows)
}

func scanPGLineages(rows pgx.Rows) ([]TenantLineage, error) {
	var out []TenantLineage
	for rows.Next() {
		var lin TenantLineage
		var forkTurnID int64
		var lastActive time.Time
		if scanErr := rows.Scan(
			&lin.TenantID, &lin.Channel, &lin.ChatID, &lin.Label,
			&lin.ParentTenantID, &lin.ParentChannel, &lin.ParentChatID,
			&lin.ForkUpToHistoryID, &forkTurnID,
			&lin.ForkKind, &lin.Visibility,
			&lin.LineageRootID, &lin.LineageDepth,
			&lin.Preview, &lastActive,
		); scanErr != nil {
			continue
		}
		if forkTurnID > 0 {
			lin.ForkTurnID = uint64(forkTurnID)
		}
		lin.LastActive = lastActive.UnixNano()
		out = append(out, lin)
	}
	return out, rows.Err()
}

func (s *tenantStore) RepointChildren(oldParentTenantID, newParentTenantID int64, newParentChannel, newParentChatID string) error {
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `UPDATE tenants SET parent_tenant_id = $1 WHERE parent_tenant_id = $2 AND id != $1`, newParentTenantID, oldParentTenantID); err != nil {
		return err
	}
	_, _ = s.pool.Exec(ctx, `
		UPDATE session_catalog SET parent_tenant_id = $1, parent_channel = $2, parent_chat_id = $3 WHERE parent_tenant_id = $4
	`, newParentTenantID, newParentChannel, newParentChatID, oldParentTenantID)
	return nil
}

func (s *tenantStore) CountLiveChildren(parentTenantID int64) (int, error) {
	var cnt int
	err := s.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM tenants WHERE parent_tenant_id = $1`, parentTenantID).Scan(&cnt)
	return cnt, err
}

func (s *tenantStore) CreateSyntheticTenant(channel, chatID string) (int64, error) {
	var id int64
	err := s.pool.QueryRow(context.Background(), `
		INSERT INTO tenants (channel, chat_id, visibility, fork_kind)
		VALUES ($1, $2, $3, $4)
		RETURNING id
	`, channel, chatID, common.VisibilityRewindArchived, common.ForkKindRewindArchived).Scan(&id)
	return id, err
}

var _ TenantLineageStore = (*tenantStore)(nil)
