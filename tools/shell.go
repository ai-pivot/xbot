package tools

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"xbot/internal/sessionaddr"
	"xbot/llm"

	log "xbot/logger"
)

// ShellTool 执行命令工具
type ShellTool struct{}

func (t *ShellTool) Name() string {
	return "Shell"
}

func (t *ShellTool) Description() string {
	return `Execute a command and return its output.
The command will be executed in the agent's working directory.
IMPORTANT: Commands are executed non-interactively with a timeout. Do NOT run interactive commands (e.g. vim, top, htop) or commands that require manual input. For commands that might prompt for input, use non-interactive flags (e.g. "apt-get -y", "yes |", "ssh -o BatchMode=yes"). For sudo, use NOPASSWD or "echo password | sudo -S".

PROCESS CLEANUP: Non-background commands are killed (including all child processes) when they return. Do NOT use nohup, disown, or trailing & — they create orphaned processes that waste resources and cause confusion. If a command needs to outlive the tool call, use "background": true instead.

⛔ DO NOT SLEEP. Never run "sleep N" (in a command, a poll loop, or a foreground wait) just to wait for something to become ready — nothing useful happens while the agent is blocked, and the user sees nothing. Instead:
  - start the long work with "background": true and continue with OTHER useful work (build, tests, reading code) — its completion is delivered to you automatically as a notification;
  - or pass a realistic "timeout" and let the command finish (a timeout auto-promotes it to a background task; nothing is lost).
Polling with sleep inside a loop is only acceptable when the loop itself is the background task (see the example below).

BACKGROUND MODE: Set "background": true to run long-running commands (dev servers, build processes) without blocking. Returns a task ID immediately. The agent continues working while the command runs in the background. When the command finishes, its output is automatically injected into the conversation. Use task_status for a quick non-blocking check, or task_wait when your next step depends on the command's result.

AUTO-BACKGROUND: If a command times out (default 2 min), it is automatically converted to a background task so no work is lost. The agent receives the task ID and can continue. Its completion arrives as a <task-notification> event.

Example — poll a health endpoint until ready (the loop itself is the background task):
  {"command": "for i in $(seq 1 60); do curl -sf http://localhost:8080/health && exit 0; sleep 2; done; exit 1", "background": true}
Then keep doing other work — the result is delivered to you when it finishes.

Parameters (JSON):
  - command: string, the command to execute
  - timeout: number (optional), timeout in seconds (default: 120 = 2 min, max: 600)
  - background: boolean (optional), run in background mode

Environment Variables:
- Commands run in a login shell (detected from container's /etc/passwd), which automatically sources /etc/profile, ~/.bash_profile, ~/.bashrc, etc.`
}

func (t *ShellTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		{Name: "command", Type: "string", Description: "The command to execute", Required: true},
		{Name: "timeout", Type: "number", Description: "Timeout in seconds (default: 120 = 2 min, max: 600). On timeout the command is auto-promoted to a background task (it keeps running; you get a <task-notification> when it finishes).", Required: false},
		{Name: "background", Type: "boolean", Description: "Run command in background (for long-running tasks like dev servers). Returns task ID immediately.", Required: false},
		{Name: "pty", Type: "boolean", Description: "Optional (Unix local mode): allocate a real pseudo-terminal (PTY) so programs checking isatty() flush output immediately instead of block-buffering.", Required: false},
		{Name: "run_as", Type: "string", Description: "OS username to execute as. Requires permission control to be enabled. Only effective in none sandbox mode.", Required: false},
		{Name: "reason", Type: "string", Description: "Optional human-readable reason shown in approval requests when approval is required.", Required: false},
	}
}

func (t *ShellTool) Execute(toolCtx *ToolContext, input string) (*ToolResult, error) {
	params, err := parseToolArgs[struct {
		Command    string  `json:"command"`
		Timeout    float64 `json:"timeout"`
		Background bool    `json:"background"`
		PTY        bool    `json:"pty"`
		RunAs      string  `json:"run_as"`
		Reason     string  `json:"reason"`
	}](input)
	if err != nil {
		return nil, err
	}

	if params.Command == "" {
		return nil, fmt.Errorf("command is required")
	}

	// When permission control is disabled, ignore any stale run_as/reason
	// the LLM might send from cached context.
	if !isPermControlActiveFromCtx(toolCtx.Ctx) {
		params.RunAs = ""
		params.Reason = ""
	}

	if err := validateRunAsReason(params.RunAs, params.Reason); err != nil {
		return nil, err
	}

	// 检测命令中的控制字符和 null bytes
	if strings.ContainsAny(params.Command, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x0b\x0c\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f") {
		return nil, fmt.Errorf("command contains control characters (null bytes or other non-printable characters)")
	}

	timeout := resolveDefaultShellTimeout()
	if params.Timeout > 0 {
		timeout = time.Duration(params.Timeout) * time.Second
		if timeout > MaxShellTimeout {
			log.WithFields(log.Fields{
				"requested": timeout,
				"max":       MaxShellTimeout,
			}).Warn("Shell timeout exceeds maximum, capping")
			timeout = MaxShellTimeout
		}
	}

	// 使用传入的 context 作为父 context，支持外部取消（如用户 stop）
	parentCtx := context.Background()
	if toolCtx != nil && toolCtx.Ctx != nil {
		parentCtx = toolCtx.Ctx
	}

	userID := ""
	workspaceRoot := ""
	execDir := ""
	if toolCtx != nil {
		workspaceRoot = toolCtx.WorkspaceRoot
		if toolCtx.CurrentDir != "" {
			execDir = toolCtx.CurrentDir
		} else if toolCtx.WorkspaceRoot != "" {
			execDir = toolCtx.WorkspaceRoot
		} else {
			execDir = toolCtx.WorkingDir
		}
		userID = toolCtx.SessionKey
		if userID == "" {
			userID = toolCtx.SenderID // fallback
		}
	}

	// 沙箱模式：workspace 必须用宿主机路径（用于 bind mount / 容器查找），
	// 不能用容器内路径（CurrentDir），否则会导致容器 mount 校验失败并重建。
	sandboxWorkspace := workspaceRoot
	if sandboxWorkspace == "" {
		sandboxWorkspace = execDir
	}

	// 使用 ToolContext 中的沙箱实例（由 SandboxRouter 按用户路由注入）
	sandbox := toolCtx.Sandbox
	if sandbox == nil {
		sandbox = GetSandbox()
	}

	// 获取容器默认 shell 并使用 login shell 执行命令
	shell, err := sandbox.GetShell(userID, sandboxWorkspace)
	if err != nil {
		return nil, fmt.Errorf("failed to get shell: %w", err)
	}

	// 构建登录 shell 命令
	shellCmd := params.Command

	// 审计日志：记录每次 shell 执行
	log.WithFields(log.Fields{
		"command":    params.Command,
		"timeout":    timeout,
		"background": params.Background,
	}).Debug("Shell command executing")

	// Build ExecSpec based on sandbox mode
	buildSpec := func() ExecSpec {
		switch sandbox.Name() {
		case "remote":
			remoteDir := ""
			if toolCtx != nil && toolCtx.CurrentDir != "" {
				remoteDir = toolCtx.CurrentDir
			} else if rs, ok := sandbox.(*RemoteSandbox); ok {
				remoteDir = rs.Workspace(userID)
			}
			return ExecSpec{
				Command:    shell,
				Args:       []string{shell, "-l", "-c", shellCmd},
				Shell:      false,
				Dir:        remoteDir,
				Timeout:    timeout,
				SessionKey: userID,
			}
		default:
			// None sandbox: use per-session persistent shell env snapshot on Unix
			// (preserves export/PATH/conda/venv across calls and avoids slow login
			// rc re-sourcing on 2nd+ calls), falling back to LoginShellArgs when
			// unavailable (Windows, run_as, non-bash/zsh, or empty sessionKey).
			var args []string
			if params.RunAs == "" {
				if wrappedArgs, ok := wrapWithPersistentShellEnv(shell, shellCmd, userID, !params.Background); ok {
					args = wrappedArgs
				}
			}
			if len(args) == 0 {
				args = LoginShellArgs(shell, shellCmd)
			}
			return ExecSpec{
				Command:    shell,
				Args:       args,
				Shell:      false,
				Dir:        execDir,
				Timeout:    timeout,
				SessionKey: userID,
				RunAsUser:  params.RunAs,
				PTY:        params.PTY,
			}
		}
	}

	// Background mode: launch task in goroutine, return task ID immediately
	if params.Background {
		return t.executeBackground(toolCtx, shellCmd, sandbox, buildSpec)
	}

	// Foreground mode: synchronous execution with auto-promote on timeout
	return t.executeForeground(toolCtx, shellCmd, sandbox, parentCtx, timeout, buildSpec)
}

// bgTaskTips is the SINGLE source of the model-facing guidance attached to every
// background task (shell background start + timeout auto-promote). Do NOT
// duplicate this text at call sites — a second copy drifts.
func bgTaskTips(taskID string) string {
	return fmt.Sprintf(
		"When it completes, its output is automatically delivered to you as a notification.\n"+
			"- Keep working on other independent tasks if you have any (never sleep to poll it)\n"+
			"- When your next step depends on this result, call task_wait (task_id=[%q]) to wait cleanly\n"+
			"- Quick status check (non-blocking): task_status (task_id=[%q])\n"+
			"- Use task_kill (task_id=[%q]) to terminate",
		taskID, taskID, taskID,
	)
}

// executeBackground launches a command as a background task.
func (t *ShellTool) executeBackground(
	toolCtx *ToolContext,
	command string,
	sandbox Sandbox,
	buildSpec func() ExecSpec,
) (*ToolResult, error) {
	if toolCtx == nil || toolCtx.BgTaskManager == nil {
		return nil, fmt.Errorf("background tasks not supported (BgTaskManager not configured)")
	}

	sessionKey := toolCtx.BgSessionKey
	if sessionKey == "" {
		sessionKey = sessionaddr.Key(toolCtx.Channel, toolCtx.ChatID)
	}
	senderID := toolCtx.OriginUserID

	task := toolCtx.BgTaskManager.Start(sessionKey, senderID, command,
		func(ctx context.Context, outputBuf func(string)) (int, error) {
			spec := buildSpec()
			spec.Timeout = 0 // no timeout for background
			return sandboxExecAsync(ctx, sandbox, spec, outputBuf)
		},
	)

	result := fmt.Sprintf(
		"Background task started [task_id: %q]\nCommand: %s\n\n"+
			"The task is running in the background. You can continue working.\n%s",
		task.ID, task.Command, bgTaskTips(task.ID),
	)

	return NewResultWithTips(result, fmt.Sprintf("Background task running (task_id=%q) — its result will be injected automatically when it finishes; keep working, no need to wait.", task.ID)), nil
}

// executeForeground runs a command synchronously with promote-to-background
// support. The execution itself runs in a streaming goroutine (same core as
// background tasks — sandboxExecAsync); the foreground wait selects on:
//   - completion      → normal tool result
//   - timeout         → auto-promote to a background task (no re-exec, the
//     already-running process is adopted)
//   - user promote    → manual promote (web UI button), same adoption path
//   - tool ctx cancel → kill the process (user stop), return error
//
// The exec context is independent of the tool ctx so a promoted process
// keeps running after the tool call returns.
func (t *ShellTool) executeForeground(
	toolCtx *ToolContext,
	command string,
	sandbox Sandbox,
	parentCtx context.Context,
	timeout time.Duration,
	buildSpec func() ExecSpec,
) (*ToolResult, error) {
	spec := buildSpec()
	// Lifetime is managed by the select below (timeout → promote, not kill);
	// sandboxExecAsync's per-sandbox cores all treat Timeout=0 as unlimited.
	spec.Timeout = 0

	// Shared output buffer: written by the streaming goroutine, snapshotted
	// by the foreground wait and the background task (after promote).
	var outMu sync.Mutex
	var outBuf strings.Builder
	snapshotOutput := func() string {
		outMu.Lock()
		defer outMu.Unlock()
		return outBuf.String()
	}

	// Independent execution context: survives promote (the process keeps
	// running under BgTaskManager after this tool call returns). On every
	// non-promote exit path the deferred cancel kills the process group.
	execCtx, cancelExec := context.WithCancel(context.Background())
	var promoted atomic.Bool
	defer func() {
		if !promoted.Load() {
			cancelExec()
		}
	}()

	// Adoption handle: created up-front so the streaming output closure can
	// fan output deltas into the background task's SSE push (set on promote).
	execHandle := &RunningExecHandle{
		Output: snapshotOutput,
		Cancel: cancelExec,
	}

	type fgExecResult struct {
		exitCode int
		err      error
	}
	execDone := make(chan fgExecResult, 1)
	execDoneSig := make(chan struct{})
	execHandle.Done = execDoneSig
	execHandle.Result = func() (int, error) {
		r := <-execDone
		return r.exitCode, r.err
	}

	const liveOutputThrottle = 150 * time.Millisecond
	const liveOutputMaxBytes = 8 * 1024
	liveCb := ToolOutputCallbackFromCtx(parentCtx)
	var livePushMu sync.Mutex
	var lastLivePush time.Time

	outputBuf := func(s string) {
		if s == "" {
			return
		}
		outMu.Lock()
		outBuf.WriteString(s)
		// Tail-trim at write time: a promoted (background) command can run
		// indefinitely (tail -f / training logs) and the buffer previously only
		// got truncated at task END — unbounded growth while running (CR: 输出
		// 缓冲无上限). Keep the newest maxBgOutputSize bytes, same semantics as
		// the background task output cap.
		if outBuf.Len() > maxBgOutputSize {
			// rune-boundary-safe tail truncation: a raw byte slice can split a
			// multi-byte character and emit invalid UTF-8 into task.Output /
			// task_read / the web xterm (CR: 截断按字节切片会把多字节 UTF-8
			// 字符切开).
			trimmed := TruncateTailPreview(outBuf.String(), maxBgOutputSize)
			outBuf.Reset()
			outBuf.WriteString(trimmed)
		}
		var liveSnap string
		if liveCb != nil && !promoted.Load() {
			now := time.Now()
			livePushMu.Lock()
			if lastLivePush.IsZero() || now.Sub(lastLivePush) >= liveOutputThrottle {
				lastLivePush = now
				liveSnap = TruncateTailPreview(outBuf.String(), liveOutputMaxBytes)
			}
			livePushMu.Unlock()
		}
		outMu.Unlock()
		if liveSnap != "" {
			liveCb(liveSnap)
		}
		execHandle.fireDelta(s)
	}

	go func() {
		code, err := sandboxExecAsync(execCtx, sandbox, spec, outputBuf)
		execDone <- fgExecResult{exitCode: code, err: err}
		close(execDoneSig)
	}()

	// Registry entry: web promote_shell RPC finds the running shell by
	// (sessionKey, tool call id) and fires the signal. Only registered when
	// a BgTaskManager exists (promote/timeout adoption needs it).
	var mgr *BackgroundTaskManager
	var sessionKey string
	var senderID string
	if toolCtx != nil {
		mgr = toolCtx.BgTaskManager
		sessionKey = toolCtx.BgSessionKey
		if sessionKey == "" {
			sessionKey = sessionaddr.Key(toolCtx.Channel, toolCtx.ChatID)
		}
		senderID = toolCtx.OriginUserID
	}
	var fgHandle *ForegroundShellHandle
	var promoteCh <-chan struct{}
	if mgr != nil {
		fgHandle = registerForegroundShell(sessionKey, toolCallIDOf(toolCtx), command)
		defer unregisterForegroundShell(fgHandle)
		promoteCh = fgHandle.promoteCh
	}
	startedAt := time.Now()

	// promote adopts the running execution as a background task and builds
	// the tool result for the LLM. manual=true is the user action, false is
	// the timeout auto-promote.
	promote := func(manual bool) (*ToolResult, error) {
		promoted.Store(true)
		task := mgr.AdoptRunning(sessionKey, senderID, command, startedAt, execHandle)
		// Stream subsequent output to the web task panel (bg_task_output SSE).
		taskID := task.ID
		execHandle.SetOnDelta(func(delta string) {
			mgr.AppendRunningDelta(sessionKey, taskID, delta)
		})
		if fgHandle != nil {
			if manual {
				notifyPromoteResult(fgHandle, task.ID, nil)
			}
			logPromote(sessionKey, fgHandle.CallID, task.ID, manual)
		}

		output := snapshotOutput()
		var headline, tips string
		if manual {
			headline = fmt.Sprintf(
				"[PROMOTED to background by user] Command moved to the background [task_id: %q]\n"+
					"Partial output so far:\n%s",
				task.ID, output)
		} else {
			headline = fmt.Sprintf(
				"[TIMEOUT after %s] Command timed out. Auto-promoted to background task [task_id: %q]\n"+
					"Partial output before timeout:\n%s",
				timeout, task.ID, output)
		}
		tips = fmt.Sprintf("Promoted to background task (task_id=%q) — its result will be injected automatically when it finishes; keep working, no need to wait.", task.ID)
		body := fmt.Sprintf(
			"%s\n\nThe command continues running in the background.\n%s",
			headline, bgTaskTips(task.ID))
		return NewResultWithTips(body, tips), nil
	}

	timeoutTimer := time.NewTimer(timeout)
	defer timeoutTimer.Stop()

	select {
	case r := <-execDone:
		// Normal completion (or user-stop kill: execCtx cancelled by the
		// tool ctx branch below — that branch waits on execDone itself, so
		// this case is always a natural completion or a stray cancel race
		// where output is still the best we have).
		if r.err != nil && execCtx.Err() != nil {
			// The only cancel source outside promote is the tool ctx branch,
			// which returns before waiting here. A stray cancel (safety
			// sandbox) surfaces as an error — mirror the old sandbox.Exec
			// error semantics.
			return nil, fmt.Errorf("sandbox exec: %w", r.err)
		}
		output := strings.TrimSpace(snapshotOutput())
		if r.err != nil {
			// Execution error (start failure, remote kill, …).
			if output != "" {
				return nil, fmt.Errorf("sandbox exec: %w\n%s", r.err, output)
			}
			return nil, fmt.Errorf("sandbox exec: %w", r.err)
		}
		if r.exitCode != 0 {
			errMsg := fmt.Sprintf("[EXIT %d] %s", r.exitCode, command)
			if output != "" {
				errMsg += "\n" + formatShellOutput(output)
			}
			log.WithFields(log.Fields{
				"command":  command,
				"exitCode": r.exitCode,
			}).Warn("Shell command failed")
			return NewErrorResult(errMsg), nil
		}
		if output == "" {
			return NewResult("Command executed successfully (no output)"), nil
		}
		res := NewResult(formatShellOutput(output))
		if tip := detectCdTip(command); tip != "" {
			res = res.WithTips(tip)
		}
		return res, nil

	case <-parentCtx.Done():
		// User stop: kill the process group, wait for the kill to settle,
		// then surface the cancel (same semantics as the old sandbox.Exec
		// returning a context error on stop).
		cancelExec()
		<-execDone
		return nil, fmt.Errorf("sandbox exec: %w", parentCtx.Err())

	case <-promoteCh:
		// User promote from the web UI — adopt the running execution.
		return promote(true)

	case <-timeoutTimer.C:
		// Timeout — auto-promote when possible (no re-exec: the process is
		// adopted in place), else the old timeout error.
		if mgr == nil {
			output := snapshotOutput()
			timeoutErr := fmt.Sprintf("[TIMEOUT after %s] Command timed out", timeout)
			if output != "" {
				timeoutErr = fmt.Sprintf("[TIMEOUT after %s] Partial output:\n%s", timeout, output)
			}
			cancelExec()
			<-execDone
			log.WithFields(log.Fields{
				"command": command,
				"timeout": timeout,
				"output":  output,
			}).Warn("Shell command timed out")
			return NewErrorResult(timeoutErr), nil
		}
		return promote(false)
	}
}

// toolCallIDOf returns the tool call id from the context ("" when absent —
// e.g. internal invocations without an LLM tool call).
func toolCallIDOf(toolCtx *ToolContext) string {
	if toolCtx == nil {
		return ""
	}
	return toolCtx.ToolCallID
}

// sandboxExecAsync runs a sandbox command asynchronously, streaming output via outputBuf.
func sandboxExecAsync(
	ctx context.Context,
	sandbox Sandbox,
	spec ExecSpec,
	outputBuf func(string),
) (int, error) {
	switch sandbox.Name() {
	case "none":
		return noneSandboxExecAsync(ctx, spec, outputBuf)
	case "remote":
		return remoteSandboxExecAsync(ctx, sandbox, spec, outputBuf)
	default:
		result, err := sandbox.Exec(ctx, spec)
		if outputBuf != nil && result != nil {
			if result.Stdout != "" {
				outputBuf(result.Stdout)
			}
			if result.Stderr != "" {
				outputBuf("[stderr] " + result.Stderr)
			}
		}
		if err != nil {
			if result != nil {
				return result.ExitCode, err
			}
			return -1, err
		}
		return result.ExitCode, nil
	}
}

// remoteSandboxExecAsync runs a command on a remote runner asynchronously.
// It starts the command via bg_exec protocol, then polls status until completion.
func remoteSandboxExecAsync(
	ctx context.Context,
	sandbox Sandbox,
	spec ExecSpec,
	outputBuf func(string),
) (int, error) {
	rs, ok := sandbox.(*RemoteSandbox)
	if !ok {
		return -1, fmt.Errorf("remote sandbox type assertion failed")
	}

	// Generate a unique task ID for the runner.
	taskID := "remote-" + generateID()

	// Start the background task on the runner.
	if err := rs.ExecBg(ctx, spec, taskID); err != nil {
		return -1, fmt.Errorf("remote bg_exec: %w", err)
	}

	// Poll until the task completes or context is cancelled.
	const pollInterval = 2 * time.Second
	for {
		select {
		case <-ctx.Done():
			// Try to kill the task on the runner before returning.
			killCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if killErr := rs.KillBg(killCtx, spec.SessionKey, taskID); killErr != nil {
				log.WithError(killErr).WithField("task_id", taskID).Warn("Failed to kill remote background task on cancel")
			}
			cancel()
			return -1, ctx.Err()
		case <-time.After(pollInterval):
		}

		status, err := rs.StatusBg(ctx, spec.SessionKey, taskID)
		if err != nil {
			return -1, fmt.Errorf("remote bg_status: %w", err)
		}

		// Stream any new output.
		if outputBuf != nil {
			if status.Stdout != "" {
				outputBuf(status.Stdout)
			}
			if status.Stderr != "" {
				outputBuf("[stderr] " + status.Stderr)
			}
		}

		switch status.Status {
		case "completed":
			return status.ExitCode, nil
		case "failed":
			return remoteTaskOutcome(status.Status, status.ExitCode)
		case "killed":
			return remoteTaskOutcome(status.Status, status.ExitCode)
		case "running":
			// Continue polling.
		default:
			return remoteTaskOutcome(status.Status, status.ExitCode)
		}
	}
}

// remoteTaskOutcome maps a runner bg-task status to the (exitCode, error)
// pair, following LOCAL sandbox semantics (noneSandboxExecAsync): a command
// that RAN and exited non-zero is a NORMAL completion — the caller
// (executeForeground) formats it as "[EXIT N] <cmd>\n<output>" exactly like a
// local command. Only execution failures (the command never ran — the runner
// reports a negative exit code for start/chdir errors) are errors.
//
// ⛔ 2026-09-22 parity fix: the remote path used to return a Go error for
// every non-zero exit ("remote task failed with exit code N"), producing a
// different tool-result shape than local for the same failing command.
func remoteTaskOutcome(status string, exitCode int) (int, error) {
	switch status {
	case "completed":
		return exitCode, nil
	case "failed":
		if exitCode >= 0 {
			// The command ran and exited non-zero — same semantics as local.
			return exitCode, nil
		}
		return exitCode, fmt.Errorf("remote task failed with exit code %d", exitCode)
	case "killed":
		return -1, fmt.Errorf("remote task was killed")
	default:
		return -1, fmt.Errorf("unknown remote task status: %s", status)
	}
}

// cdTrailingPattern detects a standalone or trailing `cd <dir>` with no
// subsequent command (e.g. "cd /tmp", "ls && cd subdir"). Self-contained
// one-liners like "cd /app && python3 solve.py" intentionally scope cd to that
// single invocation and should not spam repetitive reminders.
var cdTrailingPattern = regexp.MustCompile(`(?:^|&&|\|\||;)\s*cd(?:\s+[^;&|\n]+)?\s*$`)

// resolveDefaultShellTimeout returns DefaultShellTimeout unless overridden by
// XBOT_SHELL_DEFAULT_TIMEOUT (seconds, clamped to MaxShellTimeout).
func resolveDefaultShellTimeout() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("XBOT_SHELL_DEFAULT_TIMEOUT")); raw != "" {
		if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
			d := time.Duration(secs) * time.Second
			if d > MaxShellTimeout {
				return MaxShellTimeout
			}
			return d
		}
	}
	return DefaultShellTimeout
}

// detectCdTip returns a tip string if the command ends with a standalone cd that won't persist.
func detectCdTip(command string) string {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" || !cdTrailingPattern.MatchString(trimmed) {
		return ""
	}
	return `NOTE: "cd" inside Shell only affects this single command — the working directory resets on the next tool call. Use the Cd tool to persistently change directory.`
}
