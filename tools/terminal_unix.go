//go:build !windows

package tools

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
)

type ptyProcess struct {
	cmd          *exec.Cmd
	ptmx         *os.File
	closeFDOnce  sync.Once
	killTermWait time.Duration
}

func terminalPlatformSupported() bool {
	return true
}

func startPTYProcess(command, cwd string, cols, rows int) (*ptyProcess, error) {
	shellPath, err := exec.LookPath("bash")
	if err != nil {
		shellPath = "/bin/sh"
	}

	cmd := exec.Command(shellPath, "-c", command)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = buildPTYEnv(os.Environ())

	ws := &pty.Winsize{
		Cols: uint16(cols),
		Rows: uint16(rows),
	}
	// pty.StartWithSize starts the child in a new session (Setsid=true) with
	// the slave PTY as its controlling terminal (Setctty=true), making
	// cmd.Process.Pid both the session leader and process group leader.
	ptmx, err := pty.StartWithSize(cmd, ws)
	if err != nil {
		return nil, fmt.Errorf("start pty: %w", err)
	}

	return &ptyProcess{
		cmd:          cmd,
		ptmx:         ptmx,
		killTermWait: 250 * time.Millisecond,
	}, nil
}

func buildPTYEnv(base []string) []string {
	env := make([]string, 0, len(base)+1)
	hasTerm := false
	for _, kv := range base {
		if strings.HasPrefix(kv, "TERM=") {
			hasTerm = true
			// Replace "dumb" or empty TERM so interactive programs work cleanly.
			val := strings.TrimPrefix(kv, "TERM=")
			if val == "" || val == "dumb" {
				env = append(env, "TERM=xterm-256color")
				continue
			}
		}
		env = append(env, kv)
	}
	if !hasTerm {
		env = append(env, "TERM=xterm-256color")
	}
	return env
}

func ptyProcessRead(proc *ptyProcess, buf []byte) (int, error) {
	if proc == nil || proc.ptmx == nil {
		return 0, os.ErrClosed
	}
	return proc.ptmx.Read(buf)
}

func ptyProcessWrite(proc *ptyProcess, data []byte) (int, error) {
	if proc == nil || proc.ptmx == nil {
		return 0, os.ErrClosed
	}
	return proc.ptmx.Write(data)
}

func ptyProcessCloseFD(proc *ptyProcess) {
	if proc == nil || proc.ptmx == nil {
		return
	}
	proc.closeFDOnce.Do(func() {
		_ = proc.ptmx.Close()
	})
}

func ptyProcessWait(proc *ptyProcess) (int, error) {
	if proc == nil || proc.cmd == nil {
		return -1, nil
	}
	err := proc.cmd.Wait()
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if code := exitErr.ExitCode(); code >= 0 {
			return code, nil
		}
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), nil
		}
		return -1, nil
	}
	return -1, err
}

// stopPTYProcess terminates the entire PTY process group gracefully with
// SIGTERM, waits briefly for exit, and escalates to SIGKILL on both the
// process group and any detached descendants before closing the PTY master fd.
func stopPTYProcess(proc *ptyProcess, exitedCh <-chan struct{}) {
	if proc == nil {
		return
	}
	if proc.cmd != nil && proc.cmd.Process != nil {
		pid := proc.cmd.Process.Pid
		if pid > 0 {
			// Snapshot descendants before signaling so double-forked children
			// that called setsid() can still be cleaned up.
			victims := descendantPids(pid)
			_ = syscall.Kill(-pid, syscall.SIGTERM)

			waitDur := proc.killTermWait
			if waitDur <= 0 {
				waitDur = 250 * time.Millisecond
			}
			select {
			case <-exitedCh:
			case <-time.After(waitDur):
				more := descendantPids(pid)
				seen := make(map[int]bool, len(victims)+len(more))
				for _, v := range victims {
					seen[v] = true
				}
				for _, v := range more {
					seen[v] = true
				}
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				for v := range seen {
					if v == pid || v <= 0 {
						continue
					}
					_ = syscall.Kill(v, syscall.SIGKILL)
				}
				_ = proc.cmd.Process.Kill()
			}
		}
	}

	ptyProcessCloseFD(proc)

	// Wait briefly for the waiter goroutine to reap the process.
	select {
	case <-exitedCh:
	case <-time.After(2 * time.Second):
	}
}
