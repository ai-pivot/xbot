// Package runnerclient provides the executor implementations for sandboxed code execution.
package runnerclient

import (
	"context"
	"errors"
	"os/exec"
)

// extractExitInfo examines the command execution error and context error to determine
// exit code, timeout status, and any unexpected error.
//
// Returns:
//   - exitCode: the process exit code (-1 for timeout, 0 for success)
//   - timedOut: true if the context deadline was exceeded
//   - rawErr: non-nil when the error is not a known exit/timeout case (should be returned to caller)
func extractExitInfo(err error, ctxErr error) (exitCode int, timedOut bool, rawErr error) {
	// Check err first: when a process is killed by SIGKILL due to timeout,
	// both err (*exec.ExitError) and ctxErr (DeadlineExceeded) are non-nil.
	// The actual exit code from ExitError is more informative than a blanket -1.
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), false, nil
		}
		return 0, false, err
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return -1, true, nil
	}
	return 0, false, nil
}
