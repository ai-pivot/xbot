//go:build !windows

package tools

import (
	"context"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"
)

func shellPTYSupported() bool {
	return true
}

// noneSandboxExecAsyncPTY runs a command attached to a real Unix PTY so programs
// that check isatty() (progress bars, colorized test runners, line-buffered CLIs)
// stream output immediately instead of block-buffering on a pipe.
func noneSandboxExecAsyncPTY(ctx context.Context, spec ExecSpec, outputBuf func(string)) (int, error) {
	cmd, err := buildCmdFromSpec(ctx, spec, false)
	if err != nil {
		return -1, err
	}

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{
		Cols: defaultTerminalCols,
		Rows: defaultTerminalRows,
	})
	if err != nil {
		return -1, err
	}

	var closeOnce sync.Once
	closePTY := func() {
		closeOnce.Do(func() {
			_ = ptmx.Close()
		})
	}
	defer closePTY()

	if spec.Stdin != "" {
		_, _ = io.WriteString(ptmx, spec.Stdin)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, readErr := ptmx.Read(buf)
			if n > 0 && outputBuf != nil {
				// Normalize PTY CRLF to LF for clean display in LLM tool output and web AnsiText.
				chunk := strings.ReplaceAll(string(buf[:n]), "\r\n", "\n")
				outputBuf(chunk)
			}
			if readErr != nil {
				return
			}
		}
	}()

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
				closePTY()
			})
		case <-procDone:
		}
	}()

	state, _ := cmd.Process.Wait()
	killProcessTree(cmd.Process)

	// Drain remaining buffered PTY bytes briefly before closing master to avoid hanging.
	drainDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(drainDone)
	}()
	select {
	case <-drainDone:
	case <-time.After(50 * time.Millisecond):
		closePTY()
		select {
		case <-drainDone:
		case <-time.After(200 * time.Millisecond):
		}
	}

	exitCode := extractExitCodeFromState(state)
	if ctx.Err() != nil {
		return exitCode, ctx.Err()
	}
	return exitCode, nil
}
