package tools

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"xbot/internal/cmdbuilder"

	log "xbot/logger"
)

// NoneSandbox implements Sandbox with direct os.* calls (no containerization).
type NoneSandbox struct{}

// maxNoneDownloadSize is the maximum download size for NoneSandbox (100MB).
const maxNoneDownloadSize = 100 * 1024 * 1024

// maxNoneExecOutputBytes caps stdout/stderr capture per Exec/execKeepAlive call (4MB).
const maxNoneExecOutputBytes = 4 * 1024 * 1024

// cappedBuffer is a thread-safe bytes.Buffer that stores up to max bytes and
// discards excess bytes while still returning len(p), nil so pipe readers keep
// draining and never block the child process.
type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func newCappedBuffer(max int) *cappedBuffer {
	return &cappedBuffer{max: max}
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if b.max <= 0 {
		return n, nil
	}
	rem := b.max - b.buf.Len()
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

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.truncated {
		return b.buf.String()
	}
	return b.buf.String() + "\n... [output truncated at 4MB]"
}

func (b *cappedBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

// noneDownloadHTTPClient is a dedicated HTTP client for NoneSandbox downloads.
var noneDownloadHTTPClient = &http.Client{Timeout: 0} // use context timeout

func (s *NoneSandbox) Name() string              { return "none" }
func (s *NoneSandbox) Workspace(_ string) string { return "" }

func (s *NoneSandbox) Close() error                        { return nil }
func (s *NoneSandbox) CloseForUser(userID string) error    { return nil }
func (s *NoneSandbox) ExportAndImport(userID string) error { return nil }

func (s *NoneSandbox) GetShell(userID string, workspace string) (string, error) {
	return defaultShell(), nil
}

func (s *NoneSandbox) Exec(ctx context.Context, spec ExecSpec) (*ExecResult, error) {
	// Apply timeout to context before creating the command (avoid duplicate cmd creation).
	if spec.Timeout > 0 && !spec.KeepAlive {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, spec.Timeout)
		defer cancel()
	}

	// managedCtx=false (plain exec.Command): exec.CommandContext's internal
	// watchCtx goroutine ONLY exits when cmd.Wait() delivers the wait result.
	// The none-sandbox paths below intentionally call cmd.Process.Wait() to
	// avoid the io.Copy EOF hang, so cmd.Wait() is never called and watchCtx
	// would block forever on its result-channel send — one leaked goroutine
	// (plus the os pipe FDs) per Shell call (production dump 2026-10-03:
	// 4085 leaked watchCtx goroutines). Context cancellation is enforced
	// explicitly below via killProcessGroup, which (unlike CommandContext's
	// default Kill) takes down the whole process tree.
	cmd, err := buildCmdFromSpec(ctx, spec, false)
	if err != nil {
		return nil, err
	}

	// Always use process group so we can kill the entire tree on cancel.
	setProcessAttrs(cmd)

	if spec.Stdin != "" {
		cmd.Stdin = bytes.NewBufferString(spec.Stdin)
	} else {
		// Ensure stdin is never nil — prevents commands (e.g. sudo) from
		// opening /dev/tty and blocking the terminal in none-sandbox mode.
		// In remote sandboxes the process is isolated so this isn't needed.
		cmd.Stdin = bytes.NewReader(nil)
	}

	// KeepAlive mode: use pipes so we can detach on timeout without killing the process.
	if spec.KeepAlive {
		return s.execKeepAlive(ctx, cmd, spec.Timeout)
	}

	// Use pipe-based execution (same pattern as execKeepAlive) to avoid cmd.Run()
	// blocking on pipe EOF when child processes inherit FDs. cmd.Run() uses cmd.Wait()
	// internally, which blocks until all IO copying completes. If a child process
	// forks background processes that inherit stdout/stderr pipe FDs, io.Copy never
	// gets EOF and cmd.Run() hangs forever — even after context timeout kills the
	// main process. Using cmd.Process.Wait() + separate pipe capture goroutines
	// avoids this: we wait only for the direct child, then close pipes to unblock
	// the capture goroutines.
	stdoutPipe, stderrPipe, err := setupPipes(cmd)
	if err != nil {
		return nil, err
	}

	stdoutBuf := newCappedBuffer(maxNoneExecOutputBytes)
	stderrBuf := newCappedBuffer(maxNoneExecOutputBytes)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if _, err := io.Copy(stdoutBuf, stdoutPipe); err != nil {
			log.WithError(err).Debug("sandbox: stdout capture incomplete")
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := io.Copy(stderrBuf, stderrPipe); err != nil {
			log.WithError(err).Debug("sandbox: stderr capture incomplete")
		}
	}()

	// Explicit cancellation watcher: kill the whole process group on context
	// cancel (replaces exec.CommandContext's internal watcher, which leaked —
	// see buildCmdFromSpec comment). procDone releases the watcher as soon as
	// the process exits, so it never outlives the command.
	procDone := make(chan struct{})
	defer close(procDone)
	go func() {
		select {
		case <-ctx.Done():
			killProcessGroup(cmd.Process)
		case <-procDone:
		}
	}()

	// Wait for the direct child process to exit.
	// Use cmd.Process.Wait() (not cmd.Wait()) to avoid blocking on IO completion.
	state, waitErr := cmd.Process.Wait()
	// Kill the process group first to release pipe FDs held by background
	// children, then let capture goroutines drain already-written output.
	killProcessGroup(cmd.Process)
	waitForPipeCapture(&wg, stdoutPipe, stderrPipe)

	result := &ExecResult{
		Stdout: stdoutBuf.String(),
		Stderr: stderrBuf.String(),
	}

	if waitErr == nil && state != nil {
		result.ExitCode = extractExitCodeFromState(state)
	} else if waitErr != nil {
		result.ExitCode = -1
	}

	if ctx.Err() == context.DeadlineExceeded {
		result.TimedOut = true
	} else if waitErr != nil && result.ExitCode == -1 && ctx.Err() == nil {
		// Non-timeout, non-exit-code error (e.g. signal kill from process group)
		return nil, waitErr
	}

	return result, nil
}

// waitForPipeCapture waits for the pipe-capture goroutines to drain, with a
// HARD upper bound.
//
// ⛔ 2026-10-22（用户：「shell 要 100ms 内被杀」的真根因）：采集 goroutine 只在
// read 返回 EOF 时退出，而 EOF 取决于**管道写端全部关闭**。一个脱离了进程组的
// 孙进程（daemonize / setsid）如果继承了 stdout/stderr，父进程被杀之后它仍握着
// 写端 ⇒ 永远没有 EOF ⇒ 这里永久阻塞 ⇒ sandboxExecAsync 不返回 ⇒
// ShellTool.executeForeground 的 `<-execDone` 不返回 ⇒ **cancel 之后 turn 永远
// 结束不了**（goroutine dump 证据：none_sandbox.go:532 wg.Wait）。
//
// 因此：先给 50ms 正常排空窗口；超时即强关管道（解除 Read 阻塞），再给 200ms
// 上限；仍未退出就放弃采集 —— 工具调用/取消绝不允许被"读管道"无限期拖住。
func waitForPipeCapture(wg *sync.WaitGroup, stdoutPipe, stderrPipe io.Closer) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return
	case <-time.After(50 * time.Millisecond):
	}

	if err := stdoutPipe.Close(); err != nil {
		log.WithError(err).Debug("sandbox: force-close stdout pipe failed")
	}
	if err := stderrPipe.Close(); err != nil {
		log.WithError(err).Debug("sandbox: force-close stderr pipe failed")
	}
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		log.Warn("sandbox: pipe capture still blocked after force-close — abandoning capture (escaped pipe holder)")
	}
}

// execKeepAlive runs a command with streaming output via pipes.
// On timeout, the process is NOT killed — it continues running and
// the caller takes ownership via ExecResult.Process.
func (s *NoneSandbox) execKeepAlive(ctx context.Context, cmd *exec.Cmd, timeout time.Duration) (*ExecResult, error) {
	// Setpgid so we can kill the process group independently
	setProcessAttrs(cmd)

	stdoutPipe, stderrPipe, err := setupPipes(cmd)
	if err != nil {
		return nil, err
	}

	// Collect output from pipes into thread-safe capped buffers (4MB each) to
	// prevent OOM from noisy commands and avoid data races with OngoingOutput.
	stdoutBuf := newCappedBuffer(maxNoneExecOutputBytes)
	stderrBuf := newCappedBuffer(maxNoneExecOutputBytes)
	var pipesClosed bool   // guards against double pipe close
	var pipesMu sync.Mutex // protects pipesClosed
	var wg sync.WaitGroup
	wg.Add(2)

	closePipes := func() {
		pipesMu.Lock()
		defer pipesMu.Unlock()
		if pipesClosed {
			return
		}
		pipesClosed = true
		if err := stdoutPipe.Close(); err != nil {
			log.WithError(err).Debug("sandbox: close stdout pipe failed")
		}
		if err := stderrPipe.Close(); err != nil {
			log.WithError(err).Debug("sandbox: close stderr pipe failed")
		}
	}

	capture := func(dst *cappedBuffer, r io.Reader) {
		defer wg.Done()
		if _, err := io.Copy(dst, r); err != nil {
			log.WithError(err).Debug("sandbox: stdout/stderr capture incomplete")
		}
	}
	go capture(stdoutBuf, stdoutPipe)
	go capture(stderrBuf, stderrPipe)

	// snapshotOutput returns the CURRENT stdout+stderr content without waiting
	// for the capture goroutines (safe to call while the process runs).
	snapshotOutput := func() string {
		outStr := stdoutBuf.String()
		errStr := stderrBuf.String()
		if errStr == "" {
			return outStr
		}
		if outStr == "" {
			return errStr
		}
		return outStr + "\n" + errStr
	}

	// Wait for the command to finish or timeout/cancel.
	// NOTE: Use cmd.Process.Wait() instead of cmd.Wait() because cmd.Wait()
	// blocks until all IO copying completes. If child processes (e.g. from
	// login shell profile sourcing) inherit pipe FDs, io.Copy never gets EOF
	// and cmd.Wait() hangs forever. cmd.Process.Wait() only waits for the
	// direct child process to exit, then we explicitly close pipes to
	// unblock the IO goroutines.
	waitCh := make(chan int, 1)
	go func() {
		state, err := cmd.Process.Wait()
		code := -1
		if err == nil && state != nil {
			code = extractExitCodeFromState(state)
		}
		// Close pipes to unblock IO goroutines (even if grandchildren hold FDs).
		// Bounded: waitForPipeCapture force-closes again and gives up after a
		// hard cap, so a keepalive command can never wedge its waiter forever.
		closePipes()
		waitForPipeCapture(&wg, stdoutPipe, stderrPipe)
		waitCh <- code
	}()

	// Build cancellation channel from context
	cancelCh := ctx.Done()

	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()

		select {
		case exitCode := <-waitCh:
			// Command finished before timeout
			result := &ExecResult{
				Stdout:   stdoutBuf.String(),
				Stderr:   stderrBuf.String(),
				ExitCode: exitCode,
			}
			return result, nil

		case <-timer.C:
			// Timeout — do NOT kill the process. Return it to the caller.
			// The background goroutine is still running (cmd.Process.Wait()).
			// Capture goroutines continue writing to stdoutBuf/stderrBuf.
			// OngoingOutput returns a LOCKED, NON-BLOCKING snapshot of the
			// current output: safe to call while the process still runs
			// (Adopt polls it for real-time progress on /api/tasks/list) and
			// after exit (Adopt's completion path reads the final full output —
			// exitCodeCh fired means wg.Wait already returned, snapshot is final).
			exitCodeCh := make(chan int, 1)
			go func() {
				exitCodeCh <- <-waitCh
			}()
			result := &ExecResult{
				Stdout:        stdoutBuf.String(),
				Stderr:        stderrBuf.String(),
				ExitCode:      -1,
				TimedOut:      true,
				Process:       cmd.Process,
				ExitCodeCh:    exitCodeCh,
				OngoingOutput: snapshotOutput,
			}
			return result, nil

		case <-cancelCh:
			// Context canceled (e.g. Ctrl+C) — kill entire process group immediately
			killProcessGroup(cmd.Process)
			closePipes()
			exitCode := <-waitCh
			result := &ExecResult{
				Stdout:   stdoutBuf.String(),
				Stderr:   stderrBuf.String(),
				ExitCode: exitCode,
			}
			return result, nil
		}
	}

	// No timeout — wait for completion or context cancel
	select {
	case exitCode := <-waitCh:
		result := &ExecResult{
			Stdout:   stdoutBuf.String(),
			Stderr:   stderrBuf.String(),
			ExitCode: exitCode,
		}
		return result, nil

	case <-cancelCh:
		// Context canceled (e.g. Ctrl+C) — kill entire process group immediately
		killProcessGroup(cmd.Process)
		closePipes()
		exitCode := <-waitCh
		result := &ExecResult{
			Stdout:   stdoutBuf.String(),
			Stderr:   stderrBuf.String(),
			ExitCode: exitCode,
		}
		return result, nil
	}
}

// killProcessGroup sends a kill signal to the entire process tree.
// This is a legacy wrapper — callers should use killProcessTree directly.
func killProcessGroup(proc *os.Process) {
	killProcessTree(proc)
}

func (s *NoneSandbox) ReadFile(ctx context.Context, path string, userID string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > MaxSandboxFileSize {
		return nil, fmt.Errorf("file exceeds maximum size of %d bytes (actual: %d)", MaxSandboxFileSize, info.Size())
	}
	return os.ReadFile(path)
}

func (s *NoneSandbox) WriteFile(ctx context.Context, path string, data []byte, perm os.FileMode, userID string) error {
	if int64(len(data)) > MaxSandboxFileSize {
		return fmt.Errorf("data exceeds maximum size of %d bytes", MaxSandboxFileSize)
	}
	return os.WriteFile(path, data, perm)
}

func (s *NoneSandbox) Stat(ctx context.Context, path string, userID string) (*SandboxFileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	return &SandboxFileInfo{
		Name:    info.Name(),
		Size:    info.Size(),
		Mode:    info.Mode(),
		ModTime: info.ModTime(),
		IsDir:   info.IsDir(),
	}, nil
}

func (s *NoneSandbox) ReadDir(ctx context.Context, path string, userID string) ([]DirEntry, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	result := make([]DirEntry, len(entries))
	for i, e := range entries {
		info, err := e.Info()
		if err != nil {
			return nil, err
		}
		result[i] = DirEntry{
			Name:  e.Name(),
			IsDir: info.IsDir(),
			Size:  info.Size(),
		}
	}
	return result, nil
}

func (s *NoneSandbox) MkdirAll(ctx context.Context, path string, perm os.FileMode, userID string) error {
	return os.MkdirAll(path, perm)
}

func (s *NoneSandbox) Remove(ctx context.Context, path string, userID string) error {
	return os.Remove(path)
}

func (s *NoneSandbox) RemoveAll(ctx context.Context, path string, userID string) error {
	return os.RemoveAll(path)
}

func (s *NoneSandbox) DownloadFile(ctx context.Context, url, outputPath, userID string) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	resp, err := noneDownloadHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("download request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download failed: HTTP %d", resp.StatusCode)
	}

	if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
		return fmt.Errorf("create dir: %w", err)
	}

	f, err := os.Create(outputPath)
	if err != nil {
		return fmt.Errorf("create file: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()

	written, err := io.Copy(f, io.LimitReader(resp.Body, maxNoneDownloadSize))
	if err != nil {
		return fmt.Errorf("write file: %w", err)
	}
	if written >= maxNoneDownloadSize {
		return fmt.Errorf("downloaded file exceeds maximum size (%d bytes)", maxNoneDownloadSize)
	}
	if err := f.Close(); err != nil {
		closed = true
		return fmt.Errorf("close file: %w", err)
	}
	closed = true

	log.WithFields(log.Fields{"url": url, "output_path": outputPath, "size": written}).Info("File downloaded (none sandbox)")
	return nil
}

// noneSandboxExecAsync runs a command asynchronously with streaming output.
// Uses Setpgid to ensure all child processes are killed on context cancel.
func noneSandboxExecAsync(ctx context.Context, spec ExecSpec, outputBuf func(string)) (int, error) {
	if spec.PTY && shellPTYSupported() {
		return noneSandboxExecAsyncPTY(ctx, spec, outputBuf)
	}
	// managedCtx=false (plain exec.Command): the CommandContext internal
	// watcher leaks here too (see buildCmdFromSpec comment) because we wait
	// via cmd.Process.Wait() below. Cancellation is enforced by the explicit
	// killer goroutine (which also kills the whole process tree, not just the
	// direct child like CommandContext's default Kill would).
	cmd, err := buildCmdFromSpec(ctx, spec, false)
	if err != nil {
		return -1, err
	}
	if spec.Stdin != "" {
		cmd.Stdin = bytes.NewBufferString(spec.Stdin)
	} else {
		cmd.Stdin = bytes.NewReader(nil)
	}

	// Setpgid: create new process group so kill kills all children
	setProcessAttrs(cmd)

	stdoutPipe, stderrPipe, err := setupPipes(cmd)
	if err != nil {
		return -1, err
	}

	// Stream stdout and stderr concurrently
	var wg sync.WaitGroup
	wg.Add(2)

	stream := func(r io.Reader) {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, readErr := r.Read(buf)
			if n > 0 && outputBuf != nil {
				outputBuf(string(buf[:n]))
			}
			if readErr != nil {
				return
			}
		}
	}

	go stream(stdoutPipe)
	go stream(stderrPipe)

	// Watch for context cancellation: exec.CommandContext only kills the direct
	// child process (the shell), not its entire process tree. When the context
	// is cancelled (e.g. by task_kill), we must kill the whole process group
	// that setProcessAttrs created, so all child processes terminate.
	// procDone releases the watcher when the process exits: previously the
	// goroutine ONLY waited on ctx.Done(), so every async exec whose caller
	// never cancelled its ctx leaked one goroutine (production dump
	// 2026-10-03: 30 leaked killers).
	procDone := make(chan struct{})
	defer close(procDone)
	var killOnce sync.Once
	go func() {
		select {
		case <-ctx.Done():
			killOnce.Do(func() {
				if cmd.Process != nil {
					killProcessTree(cmd.Process)
				}
			})
		case <-procDone:
		}
	}()

	// Wait for process exit. Use cmd.Process.Wait() instead of cmd.Wait()
	// because cmd.Wait() blocks until all IO copying completes. If login shell
	// profile sourcing spawns background children that inherit pipe FDs,
	// io.Copy never gets EOF and cmd.Wait() hangs forever.
	state, _ := cmd.Process.Wait()
	// Kill the process TREE (group + escaped descendants) BEFORE draining: a
	// `setsid`-ed grandchild keeps the pipe write ends open, so without this the
	// capture goroutines never see EOF and this call hangs forever after a
	// cancel (see waitForPipeCapture).
	killProcessTree(cmd.Process)
	waitForPipeCapture(&wg, stdoutPipe, stderrPipe)

	exitCode := extractExitCodeFromState(state)

	if ctx.Err() != nil {
		return exitCode, ctx.Err()
	}
	return exitCode, nil
}

// --- Shared helpers for command execution ---

// buildCmdFromSpec creates an *exec.Cmd from an ExecSpec.
// If managedCtx is true, uses exec.CommandContext (context cancel kills the process).
// If false, uses exec.Command (caller manages process lifecycle manually, e.g. KeepAlive).
func buildCmdFromSpec(ctx context.Context, spec ExecSpec, managedCtx bool) (*exec.Cmd, error) {
	// When managedCtx=false, pass nil context to get exec.Command (no context-based kill)
	buildCtx := ctx
	if !managedCtx {
		buildCtx = nil
	}
	cmd, err := cmdbuilder.Build(buildCtx, spec.Shell, spec.Command, spec.Args,
		spec.Dir, spec.Env, cmdbuilder.Config{RunAsUser: spec.RunAsUser})
	if err != nil {
		return nil, err
	}
	return cmd, nil
}

// setupPipes creates stdout and stderr pipes for a command, then starts it.
func setupPipes(cmd *exec.Cmd) (stdoutPipe, stderrPipe io.ReadCloser, err error) {
	stdoutPipe, err = cmd.StdoutPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderrPipe, err = cmd.StderrPipe()
	if err != nil {
		if closeErr := stdoutPipe.Close(); closeErr != nil {
			log.WithError(closeErr).Debug("sandbox: close stdout pipe failed")
		}
		return nil, nil, fmt.Errorf("stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		if closeErr := stdoutPipe.Close(); closeErr != nil {
			log.WithError(closeErr).Debug("sandbox: close stdout pipe failed")
		}
		if closeErr := stderrPipe.Close(); closeErr != nil {
			log.WithError(closeErr).Debug("sandbox: close stderr pipe failed")
		}
		// os/exec reports a failed chdir as "fork/exec <shell>: <err>", hiding
		// the working directory. Keep the cwd in the message so the agent knows
		// the real cause (issue #457). cmdbuilder.Build pre-validates Dir; this
		// covers races and permission failures that stat cannot detect.
		if cmd.Dir != "" {
			return nil, nil, fmt.Errorf("failed to start %q in working directory %q: %w; use the Cd tool to change to an existing directory", cmd.Args[0], cmd.Dir, err)
		}
		return nil, nil, err
	}
	return stdoutPipe, stderrPipe, nil
}

// extractExitCodeFromState returns the exit code from an os.ProcessState.
func extractExitCodeFromState(state *os.ProcessState) int {
	if state == nil {
		return -1
	}
	if state.Success() {
		return 0
	}
	return state.ExitCode()
}
