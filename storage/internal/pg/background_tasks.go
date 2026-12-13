package pg

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"xbot/storage/common"
)

const (
	defaultBgTaskPageLimit = 20
	maxBgTaskPageLimit     = 100
)

type backgroundTaskStore struct {
	pool *pgxpool.Pool
}

func newBackgroundTaskStore(pool *pgxpool.Pool) *backgroundTaskStore {
	return &backgroundTaskStore{pool: pool}
}

const backgroundTaskColumns = `id, kind, channel, chat_id, sender_id, command,
	subagent_key, role_name, instance, pid, status, exit_code, error,
	output_preview, output_tail, log_path, log_bytes, notified_agent,
	started_at, finished_at, updated_at`

func scanBackgroundTask(row pgx.Row) (BackgroundTaskRecord, error) {
	var rec BackgroundTaskRecord
	err := row.Scan(
		&rec.ID, &rec.Kind, &rec.Channel, &rec.ChatID, &rec.SenderID, &rec.Command,
		&rec.SubAgentKey, &rec.RoleName, &rec.Instance, &rec.PID, &rec.Status, &rec.ExitCode, &rec.Error,
		&rec.OutputPreview, &rec.OutputTail, &rec.LogPath, &rec.LogBytes, &rec.NotifiedAgent,
		&rec.StartedAt, &rec.FinishedAt, &rec.UpdatedAt,
	)
	return rec, err
}

func nowBgTaskUTC() string {
	return time.Now().UTC().Format(common.BgTaskTimeLayout)
}

func (s *backgroundTaskStore) UpsertBackgroundTask(rec BackgroundTaskRecord) error {
	now := nowBgTaskUTC()
	if rec.StartedAt == "" {
		rec.StartedAt = now
	}
	if rec.UpdatedAt == "" {
		rec.UpdatedAt = now
	}
	if rec.Kind == "" {
		rec.Kind = "shell"
	}
	if rec.Status == "" {
		rec.Status = "running"
	}
	_, err := s.pool.Exec(context.Background(), `
		INSERT INTO background_tasks (
			id, kind, channel, chat_id, sender_id, command,
			subagent_key, role_name, instance, pid, status, exit_code, error,
			output_preview, output_tail, log_path, log_bytes, notified_agent,
			started_at, finished_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)
		ON CONFLICT (id) DO UPDATE SET
			kind=excluded.kind,
			channel=excluded.channel,
			chat_id=excluded.chat_id,
			sender_id=excluded.sender_id,
			command=excluded.command,
			subagent_key=excluded.subagent_key,
			role_name=excluded.role_name,
			instance=excluded.instance,
			pid=excluded.pid,
			status=excluded.status,
			exit_code=excluded.exit_code,
			error=excluded.error,
			output_preview=excluded.output_preview,
			output_tail=excluded.output_tail,
			log_path=excluded.log_path,
			log_bytes=excluded.log_bytes,
			notified_agent=excluded.notified_agent,
			started_at=excluded.started_at,
			finished_at=excluded.finished_at,
			updated_at=excluded.updated_at`,
		rec.ID, rec.Kind, rec.Channel, rec.ChatID, rec.SenderID, rec.Command,
		rec.SubAgentKey, rec.RoleName, rec.Instance, rec.PID, rec.Status, rec.ExitCode, rec.Error,
		rec.OutputPreview, rec.OutputTail, rec.LogPath, rec.LogBytes, rec.NotifiedAgent,
		rec.StartedAt, rec.FinishedAt, rec.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("upsert background task %s: %w", rec.ID, err)
	}
	return nil
}

func (s *backgroundTaskStore) UpdateBackgroundTaskProgress(id, outputPreview, outputTail string, logBytes int64, updatedAt string) error {
	if updatedAt == "" {
		updatedAt = nowBgTaskUTC()
	}
	_, err := s.pool.Exec(context.Background(), `
		UPDATE background_tasks
		   SET output_preview = $1, output_tail = $2, log_bytes = $3, updated_at = $4
		 WHERE id = $5 AND status = 'running'`,
		outputPreview, outputTail, logBytes, updatedAt, id,
	)
	if err != nil {
		return fmt.Errorf("update background task progress %s: %w", id, err)
	}
	return nil
}

func (s *backgroundTaskStore) FinishBackgroundTask(id, status string, exitCode int, errText, outputPreview, outputTail string, logBytes int64, finishedAt string, notified int) error {
	if finishedAt == "" {
		finishedAt = nowBgTaskUTC()
	}
	_, err := s.pool.Exec(context.Background(), `
		UPDATE background_tasks
		   SET status = $1, exit_code = $2, error = $3, output_preview = $4, output_tail = $5,
		       log_bytes = $6, finished_at = $7, notified_agent = $8, updated_at = $9
		 WHERE id = $10`,
		status, exitCode, errText, outputPreview, outputTail, logBytes, finishedAt, notified, finishedAt, id,
	)
	if err != nil {
		return fmt.Errorf("finish background task %s: %w", id, err)
	}
	return nil
}

func (s *backgroundTaskStore) GetBackgroundTask(id string) (*BackgroundTaskRecord, error) {
	rec, err := scanBackgroundTask(s.pool.QueryRow(context.Background(),
		`SELECT `+backgroundTaskColumns+` FROM background_tasks WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get background task %s: %w", id, err)
	}
	return &rec, nil
}

func (s *backgroundTaskStore) ListBackgroundTasks(q BackgroundTaskListQuery) (BackgroundTaskPage, error) {
	var page BackgroundTaskPage
	limit := q.Limit
	if limit <= 0 {
		limit = defaultBgTaskPageLimit
	}
	if limit > maxBgTaskPageLimit {
		limit = maxBgTaskPageLimit
	}

	ctx := context.Background()
	whereBase := `channel = $1 AND chat_id = $2`
	baseArgs := []any{q.Channel, q.ChatID}
	if q.Kind != "" {
		whereBase += fmt.Sprintf(` AND kind = $%d`, len(baseArgs)+1)
		baseArgs = append(baseArgs, q.Kind)
	}

	if q.StatusFilter != "history" {
		runRows, err := s.pool.Query(ctx,
			`SELECT `+backgroundTaskColumns+` FROM background_tasks WHERE `+whereBase+` AND status = 'running' ORDER BY started_at DESC, id DESC`,
			baseArgs...,
		)
		if err != nil {
			return page, fmt.Errorf("list running background tasks: %w", err)
		}
		for runRows.Next() {
			rec, err := scanBackgroundTask(runRows)
			if err != nil {
				runRows.Close()
				return page, err
			}
			page.Running = append(page.Running, rec)
		}
		if err := runRows.Err(); err != nil {
			runRows.Close()
			return page, err
		}
		runRows.Close()
	}

	if q.StatusFilter != "running" {
		if err := s.pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM background_tasks WHERE `+whereBase+` AND status <> 'running'`,
			baseArgs...,
		).Scan(&page.TotalHistory); err != nil {
			return page, fmt.Errorf("count history background tasks: %w", err)
		}

		var histQuery strings.Builder
		histQuery.WriteString(`SELECT ` + backgroundTaskColumns + ` FROM background_tasks WHERE ` + whereBase + ` AND status <> 'running'`)
		histArgs := append([]any(nil), baseArgs...)
		if q.CursorStartedAt != "" {
			n := len(histArgs)
			fmt.Fprintf(&histQuery, ` AND (started_at < $%d OR (started_at = $%d AND id < $%d))`, n+1, n+2, n+3)
			histArgs = append(histArgs, q.CursorStartedAt, q.CursorStartedAt, q.CursorID)
		}
		fmt.Fprintf(&histQuery, ` ORDER BY started_at DESC, id DESC LIMIT $%d`, len(histArgs)+1)
		histArgs = append(histArgs, limit+1)

		rows, err := s.pool.Query(ctx, histQuery.String(), histArgs...)
		if err != nil {
			return page, fmt.Errorf("list history background tasks: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			rec, err := scanBackgroundTask(rows)
			if err != nil {
				return page, err
			}
			page.History = append(page.History, rec)
		}
		if err := rows.Err(); err != nil {
			return page, err
		}
		if len(page.History) > limit {
			page.HasMore = true
			page.History = page.History[:limit]
		}
		if page.HasMore && len(page.History) > 0 {
			last := page.History[len(page.History)-1]
			page.NextCursor = last.StartedAt + "|" + last.ID
		}
	}

	return page, nil
}

func (s *backgroundTaskStore) MarkAllRunningTasksInterrupted(nowUTC, reason string) ([]BackgroundTaskRecord, error) {
	if nowUTC == "" {
		nowUTC = nowBgTaskUTC()
	}
	if reason == "" {
		reason = "interrupted by xbot-server restart"
	}
	ctx := context.Background()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin mark interrupted tasks: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		UPDATE background_tasks
		   SET status = 'interrupted',
		       finished_at = $1,
		       updated_at = $1,
		       error = CASE WHEN error = '' THEN $2 ELSE error END,
		       notified_agent = 0
		 WHERE status = 'running'
		RETURNING `+backgroundTaskColumns,
		nowUTC, reason,
	)
	if err != nil {
		return nil, fmt.Errorf("update interrupted tasks: %w", err)
	}
	var affected []BackgroundTaskRecord
	for rows.Next() {
		rec, err := scanBackgroundTask(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		affected = append(affected, rec)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit interrupted tasks: %w", err)
	}
	return affected, nil
}

func (s *backgroundTaskStore) ClaimInterruptedTaskNotices(channel, chatID string) ([]BackgroundTaskRecord, error) {
	if channel == "" || chatID == "" {
		return nil, nil
	}
	now := nowBgTaskUTC()
	ctx := context.Background()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin claim interrupted notices: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		UPDATE background_tasks
		   SET notified_agent = 1, updated_at = $1
		 WHERE id IN (
			SELECT id FROM background_tasks
			 WHERE channel = $2 AND chat_id = $3 AND status = 'interrupted' AND notified_agent = 0
			 ORDER BY started_at ASC
		 )
		RETURNING `+backgroundTaskColumns,
		now, channel, chatID,
	)
	if err != nil {
		return nil, fmt.Errorf("claim interrupted notices: %w", err)
	}
	var claimed []BackgroundTaskRecord
	for rows.Next() {
		rec, err := scanBackgroundTask(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		claimed = append(claimed, rec)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit claim interrupted notices: %w", err)
	}
	return claimed, nil
}

func (s *backgroundTaskStore) PruneBackgroundTasksBefore(cutoffUTC string) (int64, error) {
	if cutoffUTC == "" {
		return 0, nil
	}
	res, err := s.pool.Exec(context.Background(), `
		DELETE FROM background_tasks
		 WHERE status <> 'running' AND started_at < $1`,
		cutoffUTC,
	)
	if err != nil {
		return 0, fmt.Errorf("prune background tasks: %w", err)
	}
	return res.RowsAffected(), nil
}

var _ BackgroundTaskStore = (*backgroundTaskStore)(nil)
