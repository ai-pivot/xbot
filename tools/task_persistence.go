package tools

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"xbot/internal/sessionaddr"
	log "xbot/logger"
	"xbot/storage/common"
)

// InterruptedTaskNotice carries a server-restart-interrupted background task notification
// delivered to the session when it next enters a Run loop.
type InterruptedTaskNotice struct {
	Record common.BackgroundTaskRecord
}

func (n *InterruptedTaskNotice) SessionKey() string {
	if n == nil {
		return ""
	}
	return sessionaddr.Key(n.Record.Channel, n.Record.ChatID)
}

func (n *InterruptedTaskNotice) SenderID() string {
	if n == nil {
		return ""
	}
	return n.Record.SenderID
}

// FormatNotification renders a clear [System Notification] explaining the restart interruption.
func (n *InterruptedTaskNotice) FormatNotification() string {
	if n == nil {
		return ""
	}
	r := n.Record
	var sb strings.Builder
	fmt.Fprintf(&sb, "[System Notification] Background task %s was interrupted when xbot-server restarted.\n", r.ID)
	if r.Kind == "subagent" && r.RoleName != "" {
		fmt.Fprintf(&sb, "Kind: subagent (%s/%s)\n", r.RoleName, r.Instance)
	}
	if r.Command != "" {
		fmt.Fprintf(&sb, "Command: %s\n", r.Command)
	}
	fmt.Fprintf(&sb, "Status: interrupted\n")
	if r.FinishedAt != "" {
		fmt.Fprintf(&sb, "Interrupted At: %s\n", r.FinishedAt)
	}
	if r.Error != "" {
		fmt.Fprintf(&sb, "Reason: %s\n", r.Error)
	}
	if tail := strings.TrimSpace(r.OutputTail); tail != "" {
		sanitized := SanitizeOutput(tail)
		if len(sanitized) > 2000 {
			sanitized = TruncateTailPreview(sanitized, 2000)
		}
		fmt.Fprintf(&sb, "\nLast output before restart:\n%s\n", sanitized)
		if r.LogBytes > 2000 {
			fmt.Fprintf(&sb, "\nUse task_read(task_id=%q) to inspect the preserved output log.", r.ID)
		}
	} else {
		sb.WriteString("\n(no output recorded before restart)")
	}
	return sb.String()
}

func splitTaskSessionKey(sessionKey string) (string, string) {
	ch, chatID, ok := strings.Cut(sessionKey, ":")
	if !ok {
		return "", sessionKey
	}
	return ch, chatID
}

// ComputeOutputPreview returns the last 3 non-empty sanitized lines capped at maxBgTaskPreviewBytes.
func ComputeOutputPreview(raw string) string {
	if raw == "" {
		return ""
	}
	s := SanitizeOutput(raw)
	lines := strings.Split(s, "\n")
	var kept []string
	for i := len(lines) - 1; i >= 0 && len(kept) < 3; i-- {
		line := strings.TrimRight(lines[i], "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		kept = append(kept, line)
	}
	if len(kept) == 0 {
		return ""
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	joined := strings.Join(kept, "\n")
	if len(joined) > maxBgTaskPreviewBytes {
		return truncateTailUTF8(joined, maxBgTaskPreviewBytes)
	}
	return joined
}

func (m *BackgroundTaskManager) openTaskLogFileLocked(task *BackgroundTask, initialOutput string) {
	_, logRoot := m.persistence()
	if logRoot == "" || task == nil {
		return
	}
	dayDir := filepath.Join(logRoot, task.StartedAt.UTC().Format("2006-01-02"))
	if err := os.MkdirAll(dayDir, 0o700); err != nil {
		log.WithError(err).WithField("dir", dayDir).Warn("Failed to create bg task log dir")
		return
	}
	p := filepath.Join(dayDir, task.ID+".log")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		log.WithError(err).WithField("path", p).Warn("Failed to open bg task log file")
		return
	}
	task.logPath = p
	task.logFile = f
	if initialOutput != "" {
		n, werr := f.WriteString(initialOutput)
		if werr == nil {
			task.logBytes += int64(n)
		}
	}
}

func (m *BackgroundTaskManager) persistTaskStarted(task *BackgroundTask, kind, subKey, roleName, instance, initialOutput string) {
	store, logRoot := m.persistence()
	if store == nil && logRoot == "" {
		return
	}
	if task == nil {
		return
	}

	task.logMu.Lock()
	m.openTaskLogFileLocked(task, initialOutput)
	logPath := task.logPath
	logBytes := task.logBytes
	task.lastCheckpoint = time.Now()
	task.logMu.Unlock()

	if store == nil {
		return
	}
	ch, chatID := splitTaskSessionKey(task.sessionKey)
	pid := 0
	if task.process != nil {
		pid = task.process.Pid
	}
	preview := ComputeOutputPreview(initialOutput)
	tail := truncateTailUTF8(initialOutput, maxBgTaskTailDBBytes)
	now := task.StartedAt.UTC().Format(common.BgTaskTimeLayout)
	err := store.UpsertBackgroundTask(common.BackgroundTaskRecord{
		ID:            task.ID,
		Kind:          kind,
		Channel:       ch,
		ChatID:        chatID,
		SenderID:      task.senderID,
		Command:       task.Command,
		SubAgentKey:   subKey,
		RoleName:      roleName,
		Instance:      instance,
		PID:           pid,
		Status:        string(BgTaskRunning),
		ExitCode:      -1,
		OutputPreview: preview,
		OutputTail:    tail,
		LogPath:       logPath,
		LogBytes:      logBytes,
		NotifiedAgent: 1, // live session receives NotifyCh on normal completion
		StartedAt:     now,
		UpdatedAt:     now,
	})
	if err != nil {
		log.WithError(err).WithField("task_id", task.ID).Warn("Failed to persist started background task")
	}
}

func (m *BackgroundTaskManager) appendTaskLogAndCheckpoint(task *BackgroundTask, delta, currentOutput string) {
	store, logRoot := m.persistence()
	if store == nil && logRoot == "" {
		return
	}
	if task == nil {
		return
	}

	var shouldCheckpoint bool
	var logBytes int64
	task.logMu.Lock()
	if task.logFile != nil && delta != "" {
		if n, err := task.logFile.WriteString(delta); err == nil {
			task.logBytes += int64(n)
		}
	}
	logBytes = task.logBytes
	if store != nil && delta != "" && time.Since(task.lastCheckpoint) >= bgProgressCheckpointInterval {
		task.lastCheckpoint = time.Now()
		shouldCheckpoint = true
	}
	task.logMu.Unlock()

	if shouldCheckpoint {
		preview := ComputeOutputPreview(currentOutput)
		tail := truncateTailUTF8(currentOutput, maxBgTaskTailDBBytes)
		if err := store.UpdateBackgroundTaskProgress(task.ID, preview, tail, logBytes, time.Now().UTC().Format(common.BgTaskTimeLayout)); err != nil {
			log.WithError(err).WithField("task_id", task.ID).Debug("Failed to checkpoint background task progress")
		}
	}
}

// AppendRunningDelta records an incremental stdout/stderr chunk from a promoted
// foreground shell, writes it to the disk log, checkpoints DB periodically, and
// emits live WS/SSE output events.
func (m *BackgroundTaskManager) AppendRunningDelta(sessionKey, taskID, delta string) {
	if delta == "" {
		return
	}
	m.mu.RLock()
	task := m.tasks[taskID]
	m.mu.RUnlock()
	if task != nil {
		task.mu.Lock()
		cur := task.Output
		if len(cur) < maxBgOutputSize {
			cur += delta
			if len(cur) > maxBgOutputSize {
				cur = truncateTailUTF8(cur, maxBgOutputSize)
			}
			task.Output = cur
		}
		task.mu.Unlock()
		m.appendTaskLogAndCheckpoint(task, delta, cur)
	}
	m.fireOutput(sessionKey, taskID, delta)
}

func (m *BackgroundTaskManager) finishPersistedTask(task *BackgroundTask, status string, exitCode int, errText, memOutput string, finishedAt time.Time) {
	store, _ := m.persistence()
	if task == nil {
		return
	}

	task.logMu.Lock()
	if task.logFile != nil {
		_ = task.logFile.Sync()
		_ = task.logFile.Close()
		task.logFile = nil
	}
	logPath := task.logPath
	logBytes := task.logBytes
	task.logMu.Unlock()

	if store == nil {
		return
	}
	tailSource := memOutput
	if logPath != "" {
		if diskTail, statSize, err := readFileTailUTF8(logPath, maxBgTaskTailDBBytes); err == nil {
			if diskTail != "" {
				tailSource = diskTail
			}
			if statSize > logBytes {
				logBytes = statSize
			}
		}
	}
	preview := ComputeOutputPreview(tailSource)
	tail := truncateTailUTF8(tailSource, maxBgTaskTailDBBytes)
	if err := store.FinishBackgroundTask(
		task.ID, status, exitCode, errText, preview, tail, logBytes,
		finishedAt.UTC().Format(common.BgTaskTimeLayout), 1,
	); err != nil {
		log.WithError(err).WithField("task_id", task.ID).Warn("Failed to persist finished background task")
	}
}

func (m *BackgroundTaskManager) persistSubAgentStarted(task *SubAgentTask) {
	store, _ := m.persistence()
	if store == nil || task == nil {
		return
	}
	ch, chatID := splitTaskSessionKey(task.sessionKey)
	now := task.StartedAt.UTC().Format(common.BgTaskTimeLayout)
	label := task.Role
	if task.Instance != "" {
		label = task.Role + "/" + task.Instance
	}
	err := store.UpsertBackgroundTask(common.BackgroundTaskRecord{
		ID:            task.ID,
		Kind:          "subagent",
		Channel:       ch,
		ChatID:        chatID,
		SenderID:      task.senderID,
		Command:       "SubAgent: " + label,
		RoleName:      task.Role,
		Instance:      task.Instance,
		Status:        string(BgTaskRunning),
		ExitCode:      -1,
		NotifiedAgent: 1,
		StartedAt:     now,
		UpdatedAt:     now,
	})
	if err != nil {
		log.WithError(err).WithField("task_id", task.ID).Warn("Failed to persist sub-agent background task")
	}
}

func (m *BackgroundTaskManager) finishPersistedSubAgent(task *SubAgentTask, status BgTaskStatus, content string, finishedAt time.Time) {
	store, _ := m.persistence()
	if store == nil || task == nil {
		return
	}
	preview := ComputeOutputPreview(content)
	tail := truncateTailUTF8(content, maxBgTaskTailDBBytes)
	exitCode := 0
	if status == BgTaskError || status == BgTaskKilled {
		exitCode = -1
	}
	err := store.FinishBackgroundTask(
		task.ID, string(status), exitCode, "", preview, tail, int64(len(content)),
		finishedAt.UTC().Format(common.BgTaskTimeLayout), 1,
	)
	if err != nil {
		log.WithError(err).WithField("task_id", task.ID).Warn("Failed to persist finished sub-agent task")
	}
}

// ReconcileOnStartup marks any tasks left in status='running' from a previous
// xbot-server process as 'interrupted', harvests any last disk log bytes, and
// prunes aged logs asynchronously.
func (m *BackgroundTaskManager) ReconcileOnStartup() error {
	store, logRoot := m.persistence()
	if store == nil {
		return nil
	}
	now := time.Now().UTC()
	interrupted, err := store.MarkAllRunningTasksInterrupted(
		now.Format(common.BgTaskTimeLayout),
		"interrupted by xbot-server restart",
	)
	if err != nil {
		return err
	}
	for _, rec := range interrupted {
		if rec.LogPath == "" {
			continue
		}
		if tail, totalBytes, rerr := readFileTailUTF8(rec.LogPath, maxBgTaskTailDBBytes); rerr == nil {
			_ = store.FinishBackgroundTask(
				rec.ID, string(BgTaskInterrupted), rec.ExitCode, rec.Error,
				ComputeOutputPreview(tail), tail, totalBytes, rec.FinishedAt, 0,
			)
		}
	}
	if len(interrupted) > 0 {
		log.WithField("count", len(interrupted)).Info("Startup reconcile: marked previously running background tasks as interrupted")
	}

	go m.pruneOldLogs(logRoot, now)
	return nil
}

func (m *BackgroundTaskManager) pruneOldLogs(logRoot string, now time.Time) {
	cutoff := now.Add(-bgTaskLogRetention)
	store, _ := m.persistence()
	if store != nil {
		_, _ = store.PruneBackgroundTasksBefore(cutoff.Format(common.BgTaskTimeLayout))
	}
	if logRoot == "" {
		return
	}
	entries, err := os.ReadDir(logRoot)
	if err != nil {
		return
	}
	cutoffDate := cutoff.UTC().Format("2006-01-02")
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if len(name) == len("2006-01-02") && name < cutoffDate {
			_ = os.RemoveAll(filepath.Join(logRoot, name))
		}
	}
}

// ClaimInterruptedNotices atomically claims unnotified restart-interrupted tasks
// for (channel, chatID) so the session receives them once on its next active turn.
func (m *BackgroundTaskManager) ClaimInterruptedNotices(channel, chatID string) []BgNotification {
	store, _ := m.persistence()
	if store == nil || channel == "" || chatID == "" {
		return nil
	}
	rows, err := store.ClaimInterruptedTaskNotices(channel, chatID)
	if err != nil {
		log.WithError(err).WithFields(log.Fields{"channel": channel, "chat_id": chatID}).Warn("Failed to claim interrupted task notices")
		return nil
	}
	if len(rows) == 0 {
		return nil
	}
	out := make([]BgNotification, 0, len(rows))
	for _, r := range rows {
		out = append(out, &InterruptedTaskNotice{Record: r})
	}
	return out
}

// PersistedRecord queries persistent storage when taskID is no longer in RAM.
func (m *BackgroundTaskManager) PersistedRecord(taskID string) (*common.BackgroundTaskRecord, error) {
	store, _ := m.persistence()
	if store == nil {
		return nil, nil
	}
	return store.GetBackgroundTask(taskID)
}

// ListPersistedPage returns paginated task records from persistent storage for web APIs.
func (m *BackgroundTaskManager) ListPersistedPage(q common.BackgroundTaskListQuery) (common.BackgroundTaskPage, error) {
	store, _ := m.persistence()
	if store == nil {
		return common.BackgroundTaskPage{}, nil
	}
	return store.ListBackgroundTasks(q)
}

// ReadTaskOutput reads task output with byte-offset slicing from live disk log,
// memory buffer, or persisted restart logs.
func (m *BackgroundTaskManager) ReadTaskOutput(taskID string, tailBytes int, beforeOffset int64) (content string, startOff, endOff, totalBytes int64, hasMoreBefore bool, rec *common.BackgroundTaskRecord, err error) {
	if tailBytes <= 0 {
		tailBytes = 128 * 1024
	}
	m.mu.RLock()
	live := m.tasks[taskID]
	m.mu.RUnlock()

	if live != nil {
		live.mu.Lock()
		ch, chatID := splitTaskSessionKey(live.sessionKey)
		r := common.BackgroundTaskRecord{
			ID:        live.ID,
			Kind:      "shell",
			Channel:   ch,
			ChatID:    chatID,
			SenderID:  live.senderID,
			Command:   live.Command,
			Status:    string(live.Status),
			ExitCode:  live.ExitCode,
			Error:     live.Error,
			StartedAt: live.StartedAt.UTC().Format(common.BgTaskTimeLayout),
		}
		if live.FinishedAt != nil {
			r.FinishedAt = live.FinishedAt.UTC().Format(common.BgTaskTimeLayout)
		}
		memOut := live.Output
		live.mu.Unlock()

		live.logMu.Lock()
		logPath := live.logPath
		live.logMu.Unlock()
		r.LogPath = logPath

		if logPath != "" {
			if c, sOff, eOff, tot, more, ferr := readFileRangeUTF8(logPath, tailBytes, beforeOffset); ferr == nil {
				r.LogBytes = tot
				return c, sOff, eOff, tot, more, &r, nil
			}
		}
		content, startOff, endOff, totalBytes, hasMoreBefore = sliceStringRangeUTF8(memOut, tailBytes, beforeOffset)
		r.LogBytes = totalBytes
		return content, startOff, endOff, totalBytes, hasMoreBefore, &r, nil
	}

	store, _ := m.persistence()
	if store == nil {
		return "", 0, 0, 0, false, nil, fmt.Errorf("task %s not found", taskID)
	}
	persisted, perr := store.GetBackgroundTask(taskID)
	if perr != nil {
		return "", 0, 0, 0, false, nil, perr
	}
	if persisted == nil {
		return "", 0, 0, 0, false, nil, fmt.Errorf("task %s not found", taskID)
	}
	if persisted.LogPath != "" {
		if c, sOff, eOff, tot, more, ferr := readFileRangeUTF8(persisted.LogPath, tailBytes, beforeOffset); ferr == nil {
			return c, sOff, eOff, tot, more, persisted, nil
		}
	}
	content, startOff, endOff, totalBytes, hasMoreBefore = sliceStringRangeUTF8(persisted.OutputTail, tailBytes, beforeOffset)
	return content, startOff, endOff, totalBytes, hasMoreBefore, persisted, nil
}

func readFileTailUTF8(path string, maxBytes int) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	size := st.Size()
	if size == 0 {
		return "", 0, nil
	}
	offset := int64(0)
	if int64(maxBytes) > 0 && size > int64(maxBytes) {
		offset = size - int64(maxBytes)
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", size, err
	}
	buf, err := io.ReadAll(f)
	if err != nil {
		return "", size, err
	}
	for len(buf) > 0 && offset > 0 && !utf8.RuneStart(buf[0]) {
		buf = buf[1:]
	}
	return string(buf), size, nil
}

func readFileRangeUTF8(path string, tailBytes int, beforeOffset int64) (content string, startOff, endOff, totalBytes int64, hasMoreBefore bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, 0, 0, false, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return "", 0, 0, 0, false, err
	}
	totalBytes = st.Size()
	if totalBytes == 0 {
		return "", 0, 0, 0, false, nil
	}
	endOff = totalBytes
	if beforeOffset >= 0 && beforeOffset < endOff {
		endOff = beforeOffset
	}
	startOff = endOff - int64(tailBytes)
	if startOff < 0 {
		startOff = 0
	}
	if _, err := f.Seek(startOff, io.SeekStart); err != nil {
		return "", 0, 0, totalBytes, false, err
	}
	n := endOff - startOff
	buf := make([]byte, n)
	readN, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", 0, 0, totalBytes, false, err
	}
	buf = buf[:readN]
	for len(buf) > 0 && startOff > 0 && !utf8.RuneStart(buf[0]) {
		buf = buf[1:]
		startOff++
	}
	for len(buf) > 0 && !utf8.Valid(buf) {
		_, rsize := utf8.DecodeLastRune(buf)
		if rsize <= 0 {
			buf = buf[:len(buf)-1]
			endOff--
		} else {
			break
		}
	}
	return string(buf), startOff, endOff, totalBytes, startOff > 0, nil
}

func sliceStringRangeUTF8(s string, tailBytes int, beforeOffset int64) (content string, startOff, endOff, totalBytes int64, hasMoreBefore bool) {
	totalBytes = int64(len(s))
	if totalBytes == 0 {
		return "", 0, 0, 0, false
	}
	endOff = totalBytes
	if beforeOffset >= 0 && beforeOffset < endOff {
		endOff = beforeOffset
	}
	startOff = endOff - int64(tailBytes)
	if startOff < 0 {
		startOff = 0
	}
	slice := s[startOff:endOff]
	for len(slice) > 0 && startOff > 0 && !utf8.RuneStart(slice[0]) {
		slice = slice[1:]
		startOff++
	}
	return slice, startOff, endOff, totalBytes, startOff > 0
}
