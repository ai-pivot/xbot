package runnerclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"xbot/internal/runnerproto"
)

const (
	// maxRunnerOutputBytes caps per-stream output capture for runner exec/bg tasks (4MB).
	maxRunnerOutputBytes = 4 * 1024 * 1024
	// maxCompletedBgTasks caps retained completed bg tasks on the runner.
	maxCompletedBgTasks = 100
	// completedBgTaskTTL is the TTL for finished bg tasks before eviction.
	completedBgTaskTTL = 30 * time.Minute
)

// cappedOutputBuf is a thread-safe bounded buffer that supports both full
// snapshots and incremental delta reads (ReadDelta). Excess writes beyond max
// are discarded while returning len(p), nil so pipe writers never block.
type cappedOutputBuf struct {
	mu           sync.Mutex
	buf          bytes.Buffer
	max          int
	readOff      int
	truncated    bool
	truncEmitted bool
}

func newCappedOutputBuf(max int) *cappedOutputBuf {
	return &cappedOutputBuf{max: max}
}

func (b *cappedOutputBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	limit := b.max
	if limit <= 0 {
		limit = maxRunnerOutputBytes
	}
	rem := limit - b.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			b.buf.Write(p)
		} else {
			b.buf.Write(p[:rem])
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return n, nil
}

// ReadDelta returns bytes written since the previous ReadDelta call.
func (b *cappedOutputBuf) ReadDelta() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	data := b.buf.Bytes()
	var delta string
	if b.readOff < len(data) {
		delta = string(data[b.readOff:])
		b.readOff = len(data)
	}
	if b.truncated && !b.truncEmitted {
		b.truncEmitted = true
		delta += "\n... [output truncated at 4MB]"
	}
	return delta
}

// String returns the full captured content.
func (b *cappedOutputBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.truncated {
		return b.buf.String()
	}
	return b.buf.String() + "\n... [output truncated at 4MB]"
}

// Len returns the number of stored bytes.
func (b *cappedOutputBuf) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

// bgTask 表示一个后台任务。
type bgTask struct {
	id         string
	command    string
	req        runnerproto.BgExecRequest
	cmd        *exec.Cmd
	mu         sync.Mutex
	stdout     cappedOutputBuf
	stderr     cappedOutputBuf
	exitCode   int
	status     string // "running", "completed", "failed", "killed"
	startedAt  time.Time
	finishedAt *time.Time
	pidFile    string // Docker 模式容器内 PID 文件路径
}

// bgTaskManager 管理后台任务。
type bgTaskManager struct {
	mu      sync.RWMutex
	tasks   map[string]*bgTask
	verbose bool

	// 用于构建 docker 命令
	dockerMode bool
	workspace  string
	executor   Executor
	logf       LogFunc
}

func newBgTaskManager(verbose, dockerMode bool, workspace string, logf LogFunc) *bgTaskManager {
	return &bgTaskManager{
		tasks:      make(map[string]*bgTask),
		verbose:    verbose,
		dockerMode: dockerMode,
		workspace:  workspace,
		logf:       logf,
	}
}

// sanitizePIDTag returns a safe alphanumeric identifier for container pidfiles.
func sanitizePIDTag(id string) string {
	var sb strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			sb.WriteRune(r)
		}
	}
	if sb.Len() == 0 {
		return "task"
	}
	return sb.String()
}

// evictCompletedLocked removes finished tasks older than completedBgTaskTTL or
// exceeding maxCompletedBgTasks. Caller holds m.mu.
func (m *bgTaskManager) evictCompletedLocked(now time.Time) {
	type doneEntry struct {
		id         string
		finishedAt time.Time
	}
	var finished []doneEntry
	for id, t := range m.tasks {
		t.mu.Lock()
		st := t.status
		fin := t.finishedAt
		t.mu.Unlock()
		if st == "running" || fin == nil {
			continue
		}
		if now.Sub(*fin) > completedBgTaskTTL {
			delete(m.tasks, id)
		} else {
			finished = append(finished, doneEntry{id: id, finishedAt: *fin})
		}
	}
	if len(finished) > maxCompletedBgTasks {
		sort.Slice(finished, func(i, j int) bool {
			return finished[i].finishedAt.Before(finished[j].finishedAt)
		})
		for i := 0; i < len(finished)-maxCompletedBgTasks; i++ {
			delete(m.tasks, finished[i].id)
		}
	}
}

// Start 启动一个后台命令（native 模式直接后台运行，docker 模式用 goroutine 包装）。
func (m *bgTaskManager) Start(req runnerproto.BgExecRequest) (*runnerproto.BgStartedResponse, error) {
	t := &bgTask{
		id:        req.TaskID,
		command:   req.Command,
		req:       req,
		stdout:    cappedOutputBuf{max: maxRunnerOutputBytes},
		stderr:    cappedOutputBuf{max: maxRunnerOutputBytes},
		status:    "running",
		startedAt: time.Now(),
	}
	if m.dockerMode {
		t.pidFile = "/tmp/.xbot-bg-" + sanitizePIDTag(req.TaskID) + ".pid"
	}

	m.mu.Lock()
	m.evictCompletedLocked(time.Now())
	m.tasks[req.TaskID] = t
	m.mu.Unlock()

	go t.run(m)

	callLogf(m.logf, "  bg_exec started [id=%s]: %s", req.TaskID, req.Command)
	return &runnerproto.BgStartedResponse{TaskID: req.TaskID}, nil
}

// run 执行命令并在完成时更新任务状态。
func (t *bgTask) run(m *bgTaskManager) {
	var exitCode int
	var status string

	if m.dockerMode {
		exitCode, status = t.runDocker(m)
	} else {
		exitCode, status = t.runNative(m)
	}

	now := time.Now()
	t.mu.Lock()
	t.exitCode = exitCode
	if t.status != "killed" {
		t.status = status
	}
	finalStatus := t.status
	t.finishedAt = &now
	t.mu.Unlock()

	callLogf(m.logf, "  bg_exec done [id=%s] status=%s exit=%d stdout=%dB stderr=%dB",
		t.id, finalStatus, exitCode, t.stdout.Len(), t.stderr.Len())
}

// runNative 以原生方式执行命令，支持进程组。
func (t *bgTask) runNative(m *bgTaskManager) (int, string) {
	var cmd *exec.Cmd
	if t.req.Shell {
		cmd = exec.Command("sh", "-c", t.req.Command)
	} else {
		if len(t.req.Args) == 0 {
			return -1, "failed"
		}
		cmd = exec.Command(t.req.Args[0], t.req.Args[1:]...)
	}

	// 创建进程组以便 kill 整个进程树
	setProcessAttrs(cmd)

	// ⛔ 2026-09-22 parity fix: the work dir must NEVER fail the command.
	// NativeExecutor.Exec (the sync path) resolves a usable dir with fallbacks
	// (requested → workspace → home → nearest existing ancestor); the bg path
	// used to hard-set cmd.Dir — a session CWD that exists on the server but
	// not on the runner made chdir fail → the command never started →
	// "remote task failed with exit code -1". Same resolution rules here.
	dir, dirWarn := resolveBgWorkDir(t.req.Dir, m.workspace)
	if dir != "" {
		cmd.Dir = dir
	}
	if dirWarn != "" {
		// Never silently replace the dir: surface WHY in stderr.
		_, _ = fmt.Fprintf(&t.stderr, "[runner] %s\n", dirWarn)
	}

	if len(t.req.Env) > 0 {
		cmd.Env = append(getBaseEnv(), t.req.Env...)
	} else {
		cmd.Env = getBaseEnv()
	}
	if t.req.Stdin != "" {
		cmd.Stdin = strings.NewReader(t.req.Stdin)
	}

	cmd.Stdout = &t.stdout
	cmd.Stderr = &t.stderr

	t.mu.Lock()
	if t.status == "killed" {
		t.mu.Unlock()
		return -1, "killed"
	}
	t.cmd = cmd
	t.mu.Unlock()

	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), "failed"
		}
		return -1, "failed"
	}
	return 0, "completed"
}

// resolveBgWorkDir resolves a USABLE working directory for bg-task execution —
// same contract as NativeExecutor.resolveWorkDir (never fail a command because
// the requested dir is missing): requested → workspace → home, each level
// used when present (created when missing), falling back to the nearest
// existing ancestor. Returns a warning when a replacement happened.
func resolveBgWorkDir(requested, workspace string) (string, string) {
	candidates := make([]string, 0, 3)
	cleaned := ""
	if requested != "" {
		cleaned = filepath.Clean(requested)
		candidates = append(candidates, cleaned)
	}
	if workspace != "" {
		candidates = append(candidates, filepath.Clean(workspace))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, home)
	}

	firstErr := ""
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil {
			if st.IsDir() {
				return c, ""
			}
			if firstErr == "" {
				firstErr = c + " exists but is not a directory"
			}
			continue
		}
		if err := os.MkdirAll(c, 0o755); err == nil {
			return c, "created missing work dir " + c
		} else if firstErr == "" {
			firstErr = err.Error()
		}
	}

	// All unusable: nearest existing ancestor (the command still runs).
	if cleaned != "" {
		for d := filepath.Dir(cleaned); d != "" && d != "." && d != string(filepath.Separator); d = filepath.Dir(d) {
			if st, err := os.Stat(d); err == nil && st.IsDir() {
				return d, fmt.Sprintf("work dir %s unusable (%s); fell back to nearest existing ancestor %s", cleaned, firstErr, d)
			}
		}
	}
	return "", fmt.Sprintf("no usable work dir for %q (%s); running in the runner's inherited cwd", requested, firstErr)
}

// runDocker 在 docker 容器内同步执行命令，记录容器内 PID 以便 Kill 时避免孤儿进程。
func (t *bgTask) runDocker(m *bgTaskManager) (int, string) {
	de := m.executor.(*DockerExecutor)
	pidFile := t.pidFile

	var args []string
	if t.req.Shell {
		// Record container PID before exec-ing the shell command so Kill() can
		// terminate the in-container process instead of leaving an orphan.
		wrapper := fmt.Sprintf("echo $$ > '%s'; exec sh -c \"$1\"", shellEscape(pidFile))
		args = []string{"exec", "-i", de.ContainerName, "sh", "-c", wrapper, "_", t.req.Command}
	} else {
		if len(t.req.Args) == 0 {
			return -1, "failed"
		}
		wrapper := fmt.Sprintf("echo $$ > '%s'; exec \"$@\"", shellEscape(pidFile))
		args = append([]string{"exec", "-i", de.ContainerName, "sh", "-c", wrapper, "_"}, t.req.Args...)
	}

	exitCode, status := t.dockerRun(de, args, t.req.Stdin)
	// Best-effort cleanup of pidfile on exit.
	if pidFile != "" {
		_, _ = de.dockerExec("exec", "-i", de.ContainerName, "rm", "-f", "--", pidFile)
	}
	return exitCode, status
}

// dockerRun 执行 docker 命令并捕获输出。
func (t *bgTask) dockerRun(de *DockerExecutor, args []string, stdin string) (int, string) {
	cmd := exec.Command("docker", args...)
	cmd.Dir = de.HostWorkspace
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	cmd.Stdout = &t.stdout
	cmd.Stderr = &t.stderr

	t.mu.Lock()
	if t.status == "killed" {
		t.mu.Unlock()
		return -1, "killed"
	}
	t.cmd = cmd
	t.mu.Unlock()

	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), "failed"
		}
		return -1, "failed"
	}
	return 0, "completed"
}

// killDockerTask terminates the in-container process recorded in pidFile.
func (m *bgTaskManager) killDockerTask(pidFile string) {
	if pidFile == "" || m.executor == nil {
		return
	}
	de, ok := m.executor.(*DockerExecutor)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	killScript := fmt.Sprintf(
		"if [ -f '%s' ]; then pid=$(cat '%s'); kill -9 -$pid $pid 2>/dev/null || kill -9 $pid 2>/dev/null; rm -f '%s'; fi",
		shellEscape(pidFile), shellEscape(pidFile), shellEscape(pidFile),
	)
	_ = exec.CommandContext(ctx, "docker", "exec", "-i", de.ContainerName, "sh", "-c", killScript).Run()
}

// Kill 发送 SIGKILL 给后台任务的进程组（native）或容器内进程 + docker exec 进程（docker）。
func (m *bgTaskManager) Kill(req runnerproto.BgKillRequest) error {
	m.mu.RLock()
	t, ok := m.tasks[req.TaskID]
	m.mu.RUnlock()
	if !ok {
		return fmt.Errorf("task %s not found", req.TaskID)
	}

	t.mu.Lock()
	if t.status != "running" {
		st := t.status
		t.mu.Unlock()
		return fmt.Errorf("task %s is not running (status=%s)", req.TaskID, st)
	}

	now := time.Now()
	t.status = "killed"
	t.finishedAt = &now
	proc := (*os.Process)(nil)
	if t.cmd != nil {
		proc = t.cmd.Process
	}
	pidFile := t.pidFile
	t.mu.Unlock()

	if m.dockerMode {
		m.killDockerTask(pidFile)
		if proc != nil {
			_ = proc.Kill()
		}
	} else if proc != nil {
		// Kill 整个进程组
		killProcessTree(proc.Pid)
	}
	callLogf(m.logf, "  bg_kill [id=%s]: killed", req.TaskID)

	return nil
}

// Status 返回后台任务的当前状态和自上次查询以来的增量输出。
func (m *bgTaskManager) Status(req runnerproto.BgStatusRequest) (*runnerproto.BgOutputResponse, error) {
	m.mu.RLock()
	t, ok := m.tasks[req.TaskID]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("task %s not found", req.TaskID)
	}

	t.mu.Lock()
	status := t.status
	exitCode := t.exitCode
	id := t.id
	t.mu.Unlock()

	return &runnerproto.BgOutputResponse{
		TaskID:   id,
		Status:   status,
		ExitCode: exitCode,
		Stdout:   t.stdout.ReadDelta(),
		Stderr:   t.stderr.ReadDelta(),
	}, nil
}

// Cleanup 杀死所有运行中的后台任务（断开连接时调用）。
func (m *bgTaskManager) Cleanup() {
	m.mu.Lock()
	tasks := make([]*bgTask, 0, len(m.tasks))
	for id, t := range m.tasks {
		tasks = append(tasks, t)
		delete(m.tasks, id)
	}
	m.mu.Unlock()

	for _, t := range tasks {
		t.mu.Lock()
		running := t.status == "running"
		var proc *os.Process
		if t.cmd != nil {
			proc = t.cmd.Process
		}
		pidFile := t.pidFile
		if running {
			t.status = "killed"
		}
		t.mu.Unlock()

		if running {
			if m.dockerMode {
				m.killDockerTask(pidFile)
				if proc != nil {
					_ = proc.Kill()
				}
			} else if proc != nil {
				killProcessTree(proc.Pid)
			}
		}
	}
	callLogf(m.logf, "  bg_tasks: cleaned up all tasks on disconnect")
}

// runnerInternalEnvKeys lists runner-only secret env vars that must not leak
// into user background task environments.
var runnerInternalEnvKeys = map[string]bool{
	"XBOT_RUNNER_TOKEN": true,
	"XBOT_AUTH_TOKEN":   true,
	"RUNNER_TOKEN":      true,
}

// getBaseEnv 返回原生命令执行的基础环境（保留 PATH/HOME 等，过滤 runner 内部密钥）。
func getBaseEnv() []string {
	raw := os.Environ()
	filtered := make([]string, 0, len(raw))
	for _, kv := range raw {
		key := kv
		if idx := strings.IndexByte(kv, '='); idx >= 0 {
			key = kv[:idx]
		}
		if runnerInternalEnvKeys[strings.ToUpper(key)] {
			continue
		}
		filtered = append(filtered, kv)
	}
	return filtered
}
