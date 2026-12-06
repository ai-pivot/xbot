//go:build windows

package plugin

import "os/exec"

func configureScriptProcessGroup(cmd *exec.Cmd) {
	// Windows does not support POSIX Setpgid; exec.CommandContext terminates the process.
}
