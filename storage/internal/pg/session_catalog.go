package pg

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"xbot/internal/ftsutil"
	"xbot/storage/common"
)

type sessionCatalogStore struct {
	pool *pgxpool.Pool
}

func newSessionCatalogStore(pool *pgxpool.Pool) SessionCatalogStore {
	return &sessionCatalogStore{pool: pool}
}

func pgIsCatalogExcluded(channel, chatID string) bool {
	if channel == "" || chatID == "" || channel == "_shared" || chatID == "_shared" {
		return true
	}
	if channel == "agent" || strings.HasPrefix(chatID, "agent:") {
		return true
	}
	slash := strings.LastIndex(chatID, "/")
	if slash > 0 && slash < len(chatID)-1 {
		parent := chatID[:slash]
		sep := strings.Index(parent, ":")
		if sep > 1 && sep < len(parent)-1 {
			return true
		}
	}
	prefix := channel + ":"
	return strings.HasPrefix(chatID, prefix) && strings.Contains(chatID[len(prefix):], "/")
}

func pgDefaultCatalogLabel(channel, chatID, label string) string {
	if label != "" {
		return label
	}
	if channel != "cli" {
		return chatID
	}
	idx := strings.LastIndex(chatID, ":")
	workDir := chatID
	name := "default"
	if idx > 0 && idx < len(chatID)-1 && (strings.HasPrefix(chatID[:idx], "/") || strings.HasPrefix(chatID[:idx], "~")) {
		workDir = chatID[:idx]
		name = chatID[idx+1:]
	}
	if name == "" || name == "default" {
		if base := filepath.Base(strings.TrimRight(workDir, string(filepath.Separator))); base != "" && base != "." {
			return base
		}
		return workDir
	}
	return name
}

func pgCatalogSearchText(channel, chatID, label, firstPrompt, lastPreview, workDir string) string {
	return sanitizeText(ftsutil.SpaceCJKRuns(strings.Join([]string{label, firstPrompt, lastPreview, workDir, chatID, channel}, " ")))
}

func (s *sessionCatalogStore) Sync(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return nil
	}
	// Backfill any tenants or user_chats missing from session_catalog.
	rows, err := s.pool.Query(ctx, `
		SELECT t.id, t.channel, t.chat_id,
		       COALESCE((SELECT uc.sender_id FROM user_chats uc WHERE uc.channel = t.channel AND uc.chat_id = t.chat_id ORDER BY uc.id DESC LIMIT 1), ''),
		       COALESCE((SELECT uc.label FROM user_chats uc WHERE uc.channel = t.channel AND uc.chat_id = t.chat_id AND uc.label <> '' ORDER BY uc.id DESC LIMIT 1), ''),
		       COALESCE(t.preview, ''),
		       COALESCE(t.cwd, ''),
		       COALESCE(t.model, ''),
		       COALESCE((SELECT uc.sort_order FROM user_chats uc WHERE uc.channel = t.channel AND uc.chat_id = t.chat_id ORDER BY uc.id DESC LIMIT 1), 0),
		       t.created_at, t.last_active_at
		  FROM tenants t
		 WHERE t.channel <> '_shared' AND t.chat_id <> '_shared' AND t.channel <> 'agent'
		   AND NOT EXISTS (SELECT 1 FROM session_catalog sc WHERE sc.channel = t.channel AND sc.chat_id = t.chat_id)
	`)
	if err == nil {
		var entries []SessionCatalogEntry
		for rows.Next() {
			var e SessionCatalogEntry
			var createdAt, activeAt time.Time
			if rows.Scan(&e.TenantID, &e.Channel, &e.ChatID, &e.SenderID, &e.Label, &e.LastPreview, &e.WorkDir, &e.Model, &e.SortOrder, &createdAt, &activeAt) == nil {
				if pgIsCatalogExcluded(e.Channel, e.ChatID) {
					continue
				}
				e.Pinned = e.SortOrder > 0
				e.CreatedAtNs = createdAt.UnixNano()
				e.LastActiveNs = activeAt.UnixNano()
				entries = append(entries, e)
			}
		}
		rows.Close()
		for _, e := range entries {
			_ = s.Upsert(e)
		}
	}

	cRows, cErr := s.pool.Query(ctx, `
		SELECT uc.channel, uc.chat_id, uc.sender_id, COALESCE(uc.label, ''), COALESCE(uc.sort_order, 0), uc.created_at
		  FROM user_chats uc
		 WHERE uc.channel <> '_shared' AND uc.chat_id <> '_shared' AND uc.channel <> 'agent'
		   AND NOT EXISTS (SELECT 1 FROM session_catalog sc WHERE sc.channel = uc.channel AND sc.chat_id = uc.chat_id)
	`)
	if cErr == nil {
		var chatEntries []SessionCatalogEntry
		for cRows.Next() {
			var e SessionCatalogEntry
			var createdAt time.Time
			if cRows.Scan(&e.Channel, &e.ChatID, &e.SenderID, &e.Label, &e.SortOrder, &createdAt) == nil {
				if pgIsCatalogExcluded(e.Channel, e.ChatID) {
					continue
				}
				e.Pinned = e.SortOrder > 0
				e.CreatedAtNs = createdAt.UnixNano()
				e.LastActiveNs = createdAt.UnixNano()
				chatEntries = append(chatEntries, e)
			}
		}
		cRows.Close()
		for _, e := range chatEntries {
			_ = s.Upsert(e)
		}
	}
	return nil
}

func (s *sessionCatalogStore) Upsert(entry SessionCatalogEntry) error {
	if s == nil || s.pool == nil || pgIsCatalogExcluded(entry.Channel, entry.ChatID) {
		return nil
	}
	now := time.Now().UnixNano()
	if entry.CreatedAtNs <= 0 {
		entry.CreatedAtNs = now
	}
	if entry.LastActiveNs <= 0 {
		entry.LastActiveNs = entry.CreatedAtNs
	}
	label := sanitizeText(pgDefaultCatalogLabel(entry.Channel, entry.ChatID, entry.Label))
	firstPrompt := sanitizeText(common.NormalizeCatalogText(entry.FirstPrompt, common.SessionCatalogPromptMaxRunes))
	lastPreview := sanitizeText(common.NormalizeCatalogText(entry.LastPreview, common.SessionCatalogPreviewMaxRunes))
	workDir := sanitizeText(entry.WorkDir)
	model := sanitizeText(entry.Model)
	pinned := entry.Pinned || entry.SortOrder > 0
	searchText := pgCatalogSearchText(entry.Channel, entry.ChatID, label, firstPrompt, lastPreview, workDir)

	vis := strings.TrimSpace(entry.Visibility)
	if vis == "" {
		vis = common.VisibilityNormal
	}

	_, err := s.pool.Exec(context.Background(), `
		INSERT INTO session_catalog (
			channel, chat_id, tenant_id, sender_id, label, first_prompt, last_preview,
			work_dir, model, pinned, sort_order, archived_at, message_count,
			created_at_ns, last_active_ns, search_text,
			parent_tenant_id, parent_channel, parent_chat_id,
			fork_upto_history_id, fork_turn_id, fork_kind, visibility,
			lineage_root_id, lineage_depth
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25)
		ON CONFLICT (channel, chat_id) DO UPDATE SET
			tenant_id             = CASE WHEN EXCLUDED.tenant_id > 0 THEN EXCLUDED.tenant_id ELSE session_catalog.tenant_id END,
			sender_id             = CASE WHEN EXCLUDED.sender_id <> '' THEN EXCLUDED.sender_id ELSE session_catalog.sender_id END,
			label                 = CASE WHEN EXCLUDED.label <> '' AND EXCLUDED.label <> EXCLUDED.chat_id THEN EXCLUDED.label ELSE session_catalog.label END,
			first_prompt          = CASE WHEN session_catalog.first_prompt = '' AND EXCLUDED.first_prompt <> '' THEN EXCLUDED.first_prompt ELSE session_catalog.first_prompt END,
			last_preview          = CASE WHEN EXCLUDED.last_preview <> '' THEN EXCLUDED.last_preview ELSE session_catalog.last_preview END,
			work_dir              = CASE WHEN EXCLUDED.work_dir <> '' THEN EXCLUDED.work_dir ELSE session_catalog.work_dir END,
			model                 = CASE WHEN EXCLUDED.model <> '' THEN EXCLUDED.model ELSE session_catalog.model END,
			last_active_ns        = GREATEST(session_catalog.last_active_ns, EXCLUDED.last_active_ns),
			search_text           = EXCLUDED.search_text,
			parent_tenant_id      = CASE WHEN EXCLUDED.parent_tenant_id > 0 THEN EXCLUDED.parent_tenant_id ELSE session_catalog.parent_tenant_id END,
			parent_channel        = CASE WHEN EXCLUDED.parent_channel <> '' THEN EXCLUDED.parent_channel ELSE session_catalog.parent_channel END,
			parent_chat_id        = CASE WHEN EXCLUDED.parent_chat_id <> '' THEN EXCLUDED.parent_chat_id ELSE session_catalog.parent_chat_id END,
			fork_upto_history_id  = CASE WHEN EXCLUDED.fork_upto_history_id > 0 THEN EXCLUDED.fork_upto_history_id ELSE session_catalog.fork_upto_history_id END,
			fork_turn_id          = CASE WHEN EXCLUDED.fork_turn_id > 0 THEN EXCLUDED.fork_turn_id ELSE session_catalog.fork_turn_id END,
			fork_kind             = CASE WHEN EXCLUDED.fork_kind <> '' THEN EXCLUDED.fork_kind ELSE session_catalog.fork_kind END,
			visibility            = COALESCE(NULLIF($26, ''), NULLIF(session_catalog.visibility, ''), 'normal'),
			lineage_root_id       = CASE WHEN EXCLUDED.lineage_root_id > 0 THEN EXCLUDED.lineage_root_id ELSE session_catalog.lineage_root_id END,
			lineage_depth         = CASE WHEN EXCLUDED.lineage_depth > 0 THEN EXCLUDED.lineage_depth ELSE session_catalog.lineage_depth END
	`, sanitizeText(entry.Channel), sanitizeText(entry.ChatID), entry.TenantID, sanitizeText(entry.SenderID),
		label, firstPrompt, lastPreview, workDir, model, pinned, entry.SortOrder,
		entry.ArchivedAt, entry.MessageCount, entry.CreatedAtNs, entry.LastActiveNs, searchText,
		entry.ParentTenantID, sanitizeText(entry.ParentChannel), sanitizeText(entry.ParentChatID),
		entry.ForkUpToHistoryID, int64(entry.ForkTurnID), sanitizeText(entry.ForkKind), vis,
		entry.LineageRootID, entry.LineageDepth, strings.TrimSpace(entry.Visibility))
	return err
}

func (s *sessionCatalogStore) RecordMessage(tenantID int64, role, content string, at time.Time) error {
	if s == nil || s.pool == nil || tenantID <= 0 {
		return nil
	}
	ctx := context.Background()
	_ = s.Sync(ctx)
	if at.IsZero() {
		at = time.Now()
	}
	atNs := at.UnixNano()
	preview := sanitizeText(common.NormalizeCatalogText(content, common.SessionCatalogPreviewMaxRunes))
	prompt := ""
	if role == "user" {
		prompt = sanitizeText(common.NormalizeCatalogText(content, common.SessionCatalogPromptMaxRunes))
	}
	var channel, chatID, label, firstPrompt, workDir string
	err := s.pool.QueryRow(ctx, `
		SELECT channel, chat_id, label, first_prompt, work_dir
		  FROM session_catalog WHERE tenant_id = $1 LIMIT 1
	`, tenantID).Scan(&channel, &chatID, &label, &firstPrompt, &workDir)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if firstPrompt == "" && prompt != "" {
		firstPrompt = prompt
	}
	searchText := pgCatalogSearchText(channel, chatID, label, firstPrompt, preview, workDir)
	_, err = s.pool.Exec(ctx, `
		UPDATE session_catalog
		   SET first_prompt   = $1,
		       last_preview   = $2,
		       archived_at    = CASE WHEN $3 = 'user' THEN 0 ELSE archived_at END,
		       message_count  = message_count + 1,
		       last_active_ns = GREATEST(last_active_ns, $4),
		       search_text    = $5
		 WHERE channel = $6 AND chat_id = $7
	`, firstPrompt, preview, role, atNs, searchText, channel, chatID)
	return err
}

func (s *sessionCatalogStore) RecomputePreview(tenantID int64, preview string) error {
	if s == nil || s.pool == nil || tenantID <= 0 {
		return nil
	}
	ctx := context.Background()
	norm := sanitizeText(common.NormalizeCatalogText(preview, common.SessionCatalogPreviewMaxRunes))
	var channel, chatID, label, firstPrompt, workDir string
	if err := s.pool.QueryRow(ctx, `
		SELECT channel, chat_id, label, first_prompt, work_dir FROM session_catalog WHERE tenant_id = $1 LIMIT 1
	`, tenantID).Scan(&channel, &chatID, &label, &firstPrompt, &workDir); err != nil {
		return nil
	}
	if norm == "" {
		firstPrompt = ""
	}
	searchText := pgCatalogSearchText(channel, chatID, label, firstPrompt, norm, workDir)
	_, err := s.pool.Exec(ctx, `
		UPDATE session_catalog SET first_prompt = $1, last_preview = $2, search_text = $3
		 WHERE channel = $4 AND chat_id = $5
	`, firstPrompt, norm, searchText, channel, chatID)
	return err
}

func (s *sessionCatalogStore) SetLabel(channel, chatID, senderID, label string) error {
	if s == nil || s.pool == nil || chatID == "" {
		return nil
	}
	ctx := context.Background()
	_ = s.Sync(ctx)
	if channel == "" {
		channel = "web"
	}
	var resolvedChannel, firstPrompt, lastPreview, workDir string
	err := s.pool.QueryRow(ctx, `
		SELECT channel, first_prompt, last_preview, work_dir FROM session_catalog WHERE channel = $1 AND chat_id = $2
	`, channel, chatID).Scan(&resolvedChannel, &firstPrompt, &lastPreview, &workDir)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.Upsert(SessionCatalogEntry{Channel: channel, ChatID: chatID, SenderID: senderID, Label: label})
	}
	if err != nil {
		return err
	}
	finalLabel := sanitizeText(pgDefaultCatalogLabel(resolvedChannel, chatID, label))
	searchText := pgCatalogSearchText(resolvedChannel, chatID, finalLabel, firstPrompt, lastPreview, workDir)
	_, err = s.pool.Exec(ctx, `
		UPDATE session_catalog SET label = $1, search_text = $2 WHERE channel = $3 AND chat_id = $4
	`, finalLabel, searchText, resolvedChannel, chatID)
	return err
}

func (s *sessionCatalogStore) SetWorkDir(tenantID int64, cwd string) error {
	if s == nil || s.pool == nil || tenantID <= 0 {
		return nil
	}
	ctx := context.Background()
	var channel, chatID, label, firstPrompt, lastPreview string
	if err := s.pool.QueryRow(ctx, `
		SELECT channel, chat_id, label, first_prompt, last_preview FROM session_catalog WHERE tenant_id = $1 LIMIT 1
	`, tenantID).Scan(&channel, &chatID, &label, &firstPrompt, &lastPreview); err != nil {
		return nil
	}
	cleanCWD := sanitizeText(cwd)
	searchText := pgCatalogSearchText(channel, chatID, label, firstPrompt, lastPreview, cleanCWD)
	_, err := s.pool.Exec(ctx, `
		UPDATE session_catalog SET work_dir = $1, search_text = $2 WHERE channel = $3 AND chat_id = $4
	`, cleanCWD, searchText, channel, chatID)
	return err
}

func (s *sessionCatalogStore) SetModel(channel, chatID, model string) error {
	if s == nil || s.pool == nil {
		return nil
	}
	_, err := s.pool.Exec(context.Background(), `
		UPDATE session_catalog SET model = $1 WHERE channel = $2 AND chat_id = $3
	`, sanitizeText(model), channel, chatID)
	return err
}

func (s *sessionCatalogStore) Touch(channel, chatID string, at time.Time) error {
	if s == nil || s.pool == nil || pgIsCatalogExcluded(channel, chatID) {
		return nil
	}
	if at.IsZero() {
		at = time.Now()
	}
	_, err := s.pool.Exec(context.Background(), `
		UPDATE session_catalog SET last_active_ns = GREATEST(last_active_ns, $1) WHERE channel = $2 AND chat_id = $3
	`, at.UnixNano(), channel, chatID)
	return err
}

func (s *sessionCatalogStore) SetSortOrders(channel, _ string, orders map[string]int) error {
	if s == nil || s.pool == nil || len(orders) == 0 {
		return nil
	}
	if channel == "" {
		channel = "web"
	}
	ctx := context.Background()
	for chatID, order := range orders {
		_, err := s.pool.Exec(ctx, `
			UPDATE session_catalog SET sort_order = $1, pinned = ($1 > 0) WHERE channel = $2 AND chat_id = $3
		`, order, channel, chatID)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *sessionCatalogStore) SetPinned(channel, chatID string, pinned bool) error {
	if s == nil || s.pool == nil {
		return nil
	}
	ctx := context.Background()
	_ = s.Sync(ctx)
	if channel == "" {
		channel = "web"
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE session_catalog
		   SET pinned = $1,
		       sort_order = CASE WHEN $1 = true AND sort_order <= 0 THEN 1 WHEN $1 = false THEN 0 ELSE sort_order END
		 WHERE channel = $2 AND chat_id = $3
	`, pinned, channel, chatID)
	return err
}

func (s *sessionCatalogStore) SetArchived(channel, chatID string, archived bool, at time.Time) error {
	if s == nil || s.pool == nil {
		return nil
	}
	ctx := context.Background()
	_ = s.Sync(ctx)
	if channel == "" {
		channel = "web"
	}
	ts := int64(0)
	if archived {
		if at.IsZero() {
			at = time.Now()
		}
		ts = at.UnixNano()
	}
	_, err := s.pool.Exec(ctx, `UPDATE session_catalog SET archived_at = $1 WHERE channel = $2 AND chat_id = $3`, ts, channel, chatID)
	return err
}

func (s *sessionCatalogStore) ArchiveBatch(keys []SessionCatalogKey, idleBeforeNs int64, archived bool, at time.Time) (int64, error) {
	if s == nil || s.pool == nil {
		return 0, nil
	}
	ctx := context.Background()
	_ = s.Sync(ctx)
	ts := int64(0)
	if archived {
		if at.IsZero() {
			at = time.Now()
		}
		ts = at.UnixNano()
	}
	if len(keys) > 0 {
		var changed int64
		for _, k := range keys {
			ch := k.Channel
			if ch == "" {
				ch = "web"
			}
			tag, err := s.pool.Exec(ctx, `UPDATE session_catalog SET archived_at = $1 WHERE channel = $2 AND chat_id = $3`, ts, ch, k.ChatID)
			if err != nil {
				return 0, err
			}
			changed += tag.RowsAffected()
		}
		return changed, nil
	}
	if idleBeforeNs > 0 && archived {
		tag, err := s.pool.Exec(ctx, `
			UPDATE session_catalog SET archived_at = $1
			 WHERE archived_at = 0 AND pinned = false AND sort_order <= 0 AND last_active_ns < $2
		`, ts, idleBeforeNs)
		if err != nil {
			return 0, err
		}
		return tag.RowsAffected(), nil
	}
	return 0, nil
}

func (s *sessionCatalogStore) Delete(channel, chatID string) error {
	if s == nil || s.pool == nil {
		return nil
	}
	_, err := s.pool.Exec(context.Background(), `DELETE FROM session_catalog WHERE channel = $1 AND chat_id = $2`, channel, chatID)
	return err
}

const pgCatalogCols = `
	tenant_id, channel, chat_id, sender_id, label, first_prompt, last_preview,
	work_dir, model, pinned, sort_order, archived_at, message_count,
	created_at_ns, last_active_ns,
	COALESCE(parent_tenant_id, 0), COALESCE(parent_channel, ''), COALESCE(parent_chat_id, ''),
	COALESCE(fork_upto_history_id, 0), COALESCE(fork_turn_id, 0),
	COALESCE(fork_kind, ''), COALESCE(visibility, 'normal'),
	COALESCE(lineage_root_id, 0), COALESCE(lineage_depth, 0)
`

func scanPGCatalogEntry(scanner interface{ Scan(dest ...any) error }) (SessionCatalogEntry, error) {
	var e SessionCatalogEntry
	var forkTurnID int64
	err := scanner.Scan(
		&e.TenantID, &e.Channel, &e.ChatID, &e.SenderID, &e.Label,
		&e.FirstPrompt, &e.LastPreview, &e.WorkDir, &e.Model,
		&e.Pinned, &e.SortOrder, &e.ArchivedAt, &e.MessageCount,
		&e.CreatedAtNs, &e.LastActiveNs,
		&e.ParentTenantID, &e.ParentChannel, &e.ParentChatID,
		&e.ForkUpToHistoryID, &forkTurnID,
		&e.ForkKind, &e.Visibility,
		&e.LineageRootID, &e.LineageDepth,
	)
	if forkTurnID > 0 {
		e.ForkTurnID = uint64(forkTurnID)
	}
	if e.SortOrder > 0 {
		e.Pinned = true
	}
	return e, err
}

func (s *sessionCatalogStore) Get(channel, chatID string) (*SessionCatalogEntry, error) {
	if s == nil || s.pool == nil {
		return nil, nil
	}
	ctx := context.Background()
	_ = s.Sync(ctx)
	e, err := scanPGCatalogEntry(s.pool.QueryRow(ctx, `SELECT `+pgCatalogCols+` FROM session_catalog WHERE channel = $1 AND chat_id = $2`, channel, chatID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

func (s *sessionCatalogStore) List(q SessionCatalogListQuery) (SessionCatalogListResult, error) {
	var out SessionCatalogListResult
	if s == nil || s.pool == nil {
		return out, nil
	}
	ctx := context.Background()
	_ = s.Sync(ctx)

	limit := q.Limit
	if !q.Unlimited {
		if limit <= 0 {
			limit = common.SessionCatalogListLimitDefault
		}
		if limit > common.SessionCatalogListLimitMax {
			limit = common.SessionCatalogListLimitMax
		}
	}

	var conds []string
	var args []any
	nextArg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if q.Archived {
		conds = append(conds, "archived_at > 0 AND COALESCE(visibility, 'normal') = 'normal'")
	} else {
		conds = append(conds, "archived_at = 0 AND COALESCE(visibility, 'normal') = 'normal'")
	}
	if q.Channel != "" {
		conds = append(conds, "channel = "+nextArg(q.Channel))
	}
	if q.WorkDir != "" {
		conds = append(conds, "work_dir = "+nextArg(q.WorkDir))
	}
	baseWhere := strings.Join(conds, " AND ")
	baseArgs := append([]any(nil), args...)

	excludePinned := false
	if q.IncludePinnedTop && !q.Archived && q.Cursor == nil && q.Offset == 0 {
		excludePinned = true
		pRows, pErr := s.pool.Query(ctx, `SELECT `+pgCatalogCols+` FROM session_catalog WHERE `+baseWhere+` AND (pinned = true OR sort_order > 0) ORDER BY last_active_ns DESC, chat_id DESC, channel DESC`, baseArgs...)
		if pErr == nil {
			for pRows.Next() {
				if e, err := scanPGCatalogEntry(pRows); err == nil {
					out.Pinned = append(out.Pinned, e)
				}
			}
			pRows.Close()
		}
	}

	itemConds := append([]string(nil), conds...)
	if excludePinned {
		itemConds = append(itemConds, "pinned = false AND sort_order <= 0")
	}
	if q.Cursor != nil {
		pTs := nextArg(q.Cursor.LastActiveNs)
		pChat := nextArg(q.Cursor.ChatID)
		if q.Cursor.Channel == "" {
			itemConds = append(itemConds, fmt.Sprintf("(last_active_ns < %s OR (last_active_ns = %s AND chat_id < %s))", pTs, pTs, pChat))
		} else {
			pCh := nextArg(q.Cursor.Channel)
			itemConds = append(itemConds, fmt.Sprintf("(last_active_ns, chat_id, channel) < (%s, %s, %s)", pTs, pChat, pCh))
		}
	}

	sqlStr := `SELECT ` + pgCatalogCols + ` FROM session_catalog WHERE ` + strings.Join(itemConds, " AND ") + ` ORDER BY last_active_ns DESC, chat_id DESC, channel DESC`
	if !q.Unlimited {
		sqlStr += " LIMIT " + nextArg(limit+1)
		if q.Cursor == nil && q.Offset > 0 {
			sqlStr += " OFFSET " + nextArg(q.Offset)
		}
	}
	rows, err := s.pool.Query(ctx, sqlStr, args...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		if e, scanErr := scanPGCatalogEntry(rows); scanErr == nil {
			out.Items = append(out.Items, e)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}

	if !q.Unlimited && len(out.Items) > limit {
		out.HasMore = true
		out.Items = out.Items[:limit]
	}
	if out.HasMore && len(out.Items) > 0 {
		last := out.Items[len(out.Items)-1]
		out.NextCursor = &SessionCatalogCursor{
			LastActiveNs: last.LastActiveNs,
			ChatID:       last.ChatID,
			Channel:      last.Channel,
		}
	}
	out.NextOffset = q.Offset + len(out.Items)

	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM session_catalog WHERE archived_at > 0`).Scan(&out.ArchivedCount)
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM session_catalog WHERE `+baseWhere, baseArgs...).Scan(&out.TotalCount)
	return out, nil
}

func (s *sessionCatalogStore) Search(q SessionCatalogSearchQuery) ([]SessionCatalogSearchHit, error) {
	if s == nil || s.pool == nil {
		return nil, nil
	}
	ctx := context.Background()
	_ = s.Sync(ctx)

	limit := q.Limit
	if limit <= 0 {
		limit = common.SessionCatalogSearchLimitDefault
	}
	if limit > common.SessionCatalogSearchLimitMax {
		limit = common.SessionCatalogSearchLimitMax
	}

	var conds []string
	var args []any
	nextArg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	switch {
	case q.ArchivedOnly:
		conds = append(conds, "archived_at > 0 AND COALESCE(visibility, 'normal') = 'normal'")
	case q.IncludeArchived:
		conds = append(conds, "COALESCE(visibility, 'normal') = 'normal'")
	default:
		conds = append(conds, "archived_at = 0 AND COALESCE(visibility, 'normal') = 'normal'")
	}
	if q.Channel != "" {
		conds = append(conds, "channel = "+nextArg(q.Channel))
	}
	if q.WorkDir != "" {
		conds = append(conds, "work_dir = "+nextArg(q.WorkDir))
	}
	if q.SinceNs > 0 {
		conds = append(conds, "last_active_ns >= "+nextArg(q.SinceNs))
	}
	if q.UntilNs > 0 {
		conds = append(conds, "last_active_ns <= "+nextArg(q.UntilNs))
	}

	raw := strings.TrimSpace(q.Query)
	tokens := ftsutil.RawTokens(raw)
	if raw != "" {
		var tokenConds []string
		for _, tok := range tokens {
			p := nextArg("%" + tok + "%")
			tokenConds = append(tokenConds, fmt.Sprintf("(label ILIKE %s OR first_prompt ILIKE %s OR last_preview ILIKE %s OR work_dir ILIKE %s OR chat_id ILIKE %s)", p, p, p, p, p))
		}
		if len(tokenConds) > 0 {
			conds = append(conds, "("+strings.Join(tokenConds, " OR ")+")")
		}
	}
	sqlStr := `SELECT ` + pgCatalogCols + ` FROM session_catalog WHERE ` + strings.Join(conds, " AND ") + ` ORDER BY last_active_ns DESC LIMIT ` + nextArg(limit)
	rows, err := s.pool.Query(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hits []SessionCatalogSearchHit
	for rows.Next() {
		e, scanErr := scanPGCatalogEntry(rows)
		if scanErr != nil {
			continue
		}
		snippet := e.LastPreview
		if snippet == "" {
			snippet = e.FirstPrompt
		}
		hits = append(hits, SessionCatalogSearchHit{
			Entry:     e,
			MatchedIn: "label",
			Snippet:   common.ExtractMatchSnippet(snippet, raw, tokens, common.SessionCatalogSnippetMaxRunes),
			Score:     1.0,
		})
	}
	sort.SliceStable(hits, func(i, j int) bool {
		return hits[i].Entry.LastActiveNs > hits[j].Entry.LastActiveNs
	})
	return hits, rows.Err()
}

func (s *sessionCatalogStore) ListCandidatesForDeepSearch(
	q SessionCatalogSearchQuery,
	exclude map[SessionCatalogKey]bool,
	maxCandidates int,
) ([]SessionCatalogEntry, error) {
	if s == nil || s.pool == nil {
		return nil, nil
	}
	ctx := context.Background()
	_ = s.Sync(ctx)
	if maxCandidates <= 0 {
		maxCandidates = 120
	}
	rows, err := s.pool.Query(ctx, `SELECT `+pgCatalogCols+` FROM session_catalog WHERE tenant_id > 0 AND COALESCE(visibility, 'normal') = 'normal' ORDER BY last_active_ns DESC LIMIT $1`, maxCandidates+len(exclude))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionCatalogEntry
	for rows.Next() && len(out) < maxCandidates {
		e, scanErr := scanPGCatalogEntry(rows)
		if scanErr != nil {
			continue
		}
		if exclude[SessionCatalogKey{Channel: e.Channel, ChatID: e.ChatID}] {
			continue
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
