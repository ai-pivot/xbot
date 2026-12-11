//go:build !windows

package plugin

import (
	"os/exec"
	"syscall"
)

// configureScriptProcessGroup isolates script subprocesses in their own process
// group and kills the entire group on context cancellation/timeout so child
// processes never leak as orphans.
func configureScriptProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
