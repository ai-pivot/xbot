package sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"xbot/storage/common"
)

const (
	defaultBgTaskPageLimit = 20
	maxBgTaskPageLimit     = 100
)

// BackgroundTaskService implements common.BackgroundTaskStore on SQLite.
type BackgroundTaskService struct {
	sqliteDB *DB
	db       *sql.DB
}

// NewBackgroundTaskServiceFromDB binds to *DB (shares writeMu and walguard pool swaps).
func NewBackgroundTaskServiceFromDB(db *DB) *BackgroundTaskService {
	if db == nil {
		return &BackgroundTaskService{}
	}
	return &BackgroundTaskService{sqliteDB: db, db: db.Conn()}
}

func (s *BackgroundTaskService) conn() *sql.DB {
	if s == nil {
		return nil
	}
	if s.sqliteDB != nil {
		if c := s.sqliteDB.Conn(); c != nil {
			return c
		}
	}
	return s.db
}

func (s *BackgroundTaskService) writeLock() func() {
	if s != nil && s.sqliteDB != nil {
		mu := s.sqliteDB.writeMutex()
		mu.Lock()
		return mu.Unlock
	}
	return func() {}
}

const backgroundTaskColumns = `id, kind, channel, chat_id, sender_id, command,
	subagent_key, role_name, instance, pid, status, exit_code, error,
	output_preview, output_tail, log_path, log_bytes, notified_agent,
	started_at, finished_at, updated_at`

func scanBackgroundTask(sc interface{ Scan(...any) error }) (BackgroundTaskRecord, error) {
	var rec BackgroundTaskRecord
	err := sc.Scan(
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

func (s *BackgroundTaskService) UpsertBackgroundTask(rec BackgroundTaskRecord) error {
	conn := s.conn()
	if s == nil || conn == nil {
		return nil
	}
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
	defer s.writeLock()()
	_, err := conn.Exec(`
		INSERT INTO background_tasks (
			id, kind, channel, chat_id, sender_id, command,
			subagent_key, role_name, instance, pid, status, exit_code, error,
			output_preview, output_tail, log_path, log_bytes, notified_agent,
			started_at, finished_at, updated_at
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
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

func (s *BackgroundTaskService) UpdateBackgroundTaskProgress(id, outputPreview, outputTail string, logBytes int64, updatedAt string) error {
	conn := s.conn()
	if s == nil || conn == nil {
		return nil
	}
	if updatedAt == "" {
		updatedAt = nowBgTaskUTC()
	}
	defer s.writeLock()()
	_, err := conn.Exec(`
		UPDATE background_tasks
		   SET output_preview = ?, output_tail = ?, log_bytes = ?, updated_at = ?
		 WHERE id = ? AND status = 'running'`,
		outputPreview, outputTail, logBytes, updatedAt, id,
	)
	if err != nil {
		return fmt.Errorf("update background task progress %s: %w", id, err)
	}
	return nil
}

func (s *BackgroundTaskService) FinishBackgroundTask(id, status string, exitCode int, errText, outputPreview, outputTail string, logBytes int64, finishedAt string, notified int) error {
	conn := s.conn()
	if s == nil || conn == nil {
		return nil
	}
	if finishedAt == "" {
		finishedAt = nowBgTaskUTC()
	}
	defer s.writeLock()()
	_, err := conn.Exec(`
		UPDATE background_tasks
		   SET status = ?, exit_code = ?, error = ?, output_preview = ?, output_tail = ?,
		       log_bytes = ?, finished_at = ?, notified_agent = ?, updated_at = ?
		 WHERE id = ?`,
		status, exitCode, errText, outputPreview, outputTail, logBytes, finishedAt, notified, finishedAt, id,
	)
	if err != nil {
		return fmt.Errorf("finish background task %s: %w", id, err)
	}
	return nil
}

func (s *BackgroundTaskService) GetBackgroundTask(id string) (*BackgroundTaskRecord, error) {
	conn := s.conn()
	if s == nil || conn == nil {
		return nil, nil
	}
	row := conn.QueryRow(`SELECT `+backgroundTaskColumns+` FROM background_tasks WHERE id = ?`, id)
	rec, err := scanBackgroundTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get background task %s: %w", id, err)
	}
	return &rec, nil
}

func (s *BackgroundTaskService) ListBackgroundTasks(q BackgroundTaskListQuery) (BackgroundTaskPage, error) {
	var page BackgroundTaskPage
	conn := s.conn()
	if s == nil || conn == nil {
		return page, nil
	}

	limit := q.Limit
	if limit <= 0 {
		limit = defaultBgTaskPageLimit
	}
	if limit > maxBgTaskPageLimit {
		limit = maxBgTaskPageLimit
	}

	whereBase := strings.Builder{}
	baseArgs := make([]any, 0, 4)
	whereBase.WriteString(`channel = ? AND chat_id = ?`)
	baseArgs = append(baseArgs, q.Channel, q.ChatID)
	if q.Kind != "" {
		whereBase.WriteString(` AND kind = ?`)
		baseArgs = append(baseArgs, q.Kind)
	}

	if q.StatusFilter != "history" {
		runRows, err := conn.Query(
			`SELECT `+backgroundTaskColumns+` FROM background_tasks WHERE `+whereBase.String()+` AND status = 'running' ORDER BY started_at DESC, id DESC`,
			baseArgs...,
		)
		if err != nil {
			return page, fmt.Errorf("list running background tasks: %w", err)
		}
		for runRows.Next() {
			rec, err := scanBackgroundTask(runRows)
			if err != nil {
				_ = runRows.Close()
				return page, err
			}
			page.Running = append(page.Running, rec)
		}
		if err := runRows.Err(); err != nil {
			_ = runRows.Close()
			return page, err
		}
		_ = runRows.Close()
	}

	if q.StatusFilter != "running" {
		if err := conn.QueryRow(
			`SELECT COUNT(*) FROM background_tasks WHERE `+whereBase.String()+` AND status <> 'running'`,
			baseArgs...,
		).Scan(&page.TotalHistory); err != nil {
			return page, fmt.Errorf("count history background tasks: %w", err)
		}

		histQuery := strings.Builder{}
		histQuery.WriteString(`SELECT ` + backgroundTaskColumns + ` FROM background_tasks WHERE ` + whereBase.String() + ` AND status <> 'running'`)
		histArgs := append([]any(nil), baseArgs...)
		if q.CursorStartedAt != "" {
			histQuery.WriteString(` AND (started_at < ? OR (started_at = ? AND id < ?))`)
			histArgs = append(histArgs, q.CursorStartedAt, q.CursorStartedAt, q.CursorID)
		}
		histQuery.WriteString(` ORDER BY started_at DESC, id DESC LIMIT ?`)
		histArgs = append(histArgs, limit+1)

		rows, err := conn.Query(histQuery.String(), histArgs...)
		if err != nil {
			return page, fmt.Errorf("list history background tasks: %w", err)
		}
		defer func() { _ = rows.Close() }()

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

func (s *BackgroundTaskService) MarkAllRunningTasksInterrupted(nowUTC, reason string) ([]BackgroundTaskRecord, error) {
	conn := s.conn()
	if s == nil || conn == nil {
		return nil, nil
	}
	if nowUTC == "" {
		nowUTC = nowBgTaskUTC()
	}
	if reason == "" {
		reason = "interrupted by xbot-server restart"
	}

	defer s.writeLock()()
	tx, err := conn.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin mark interrupted tasks: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(`SELECT ` + backgroundTaskColumns + ` FROM background_tasks WHERE status = 'running' ORDER BY started_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("query running background tasks: %w", err)
	}
	var affected []BackgroundTaskRecord
	for rows.Next() {
		rec, err := scanBackgroundTask(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		rec.Status = "interrupted"
		rec.FinishedAt = nowUTC
		rec.UpdatedAt = nowUTC
		if rec.Error == "" {
			rec.Error = reason
		}
		rec.NotifiedAgent = 0
		affected = append(affected, rec)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	if len(affected) == 0 {
		return nil, nil
	}

	if _, err := tx.Exec(`
		UPDATE background_tasks
		   SET status = 'interrupted',
		       finished_at = ?,
		       updated_at = ?,
		       error = CASE WHEN error = '' THEN ? ELSE error END,
		       notified_agent = 0
		 WHERE status = 'running'`,
		nowUTC, nowUTC, reason,
	); err != nil {
		return nil, fmt.Errorf("update interrupted tasks: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit interrupted tasks: %w", err)
	}
	return affected, nil
}

func (s *BackgroundTaskService) ClaimInterruptedTaskNotices(channel, chatID string) ([]BackgroundTaskRecord, error) {
	conn := s.conn()
	if s == nil || conn == nil || channel == "" || chatID == "" {
		return nil, nil
	}
	now := nowBgTaskUTC()
	defer s.writeLock()()
	tx, err := conn.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin claim interrupted notices: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(`
		SELECT `+backgroundTaskColumns+`
		  FROM background_tasks
		 WHERE channel = ? AND chat_id = ? AND status = 'interrupted' AND notified_agent = 0
		 ORDER BY started_at ASC`,
		channel, chatID,
	)
	if err != nil {
		return nil, fmt.Errorf("query unnotified interrupted tasks: %w", err)
	}
	var claimed []BackgroundTaskRecord
	for rows.Next() {
		rec, err := scanBackgroundTask(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		claimed = append(claimed, rec)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	if len(claimed) == 0 {
		return nil, nil
	}

	if _, err := tx.Exec(`
		UPDATE background_tasks
		   SET notified_agent = 1, updated_at = ?
		 WHERE channel = ? AND chat_id = ? AND status = 'interrupted' AND notified_agent = 0`,
		now, channel, chatID,
	); err != nil {
		return nil, fmt.Errorf("mark interrupted notices claimed: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit claim interrupted notices: %w", err)
	}
	return claimed, nil
}

func (s *BackgroundTaskService) PruneBackgroundTasksBefore(cutoffUTC string) (int64, error) {
	conn := s.conn()
	if s == nil || conn == nil || cutoffUTC == "" {
		return 0, nil
	}
	defer s.writeLock()()
	res, err := conn.Exec(`
		DELETE FROM background_tasks
		 WHERE status <> 'running' AND started_at < ?`,
		cutoffUTC,
	)
	if err != nil {
		return 0, fmt.Errorf("prune background tasks: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

var _ BackgroundTaskStore = (*BackgroundTaskService)(nil)
