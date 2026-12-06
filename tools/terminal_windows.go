//go:build windows

package tools

import (
	"fmt"
	"io"
)

type ptyProcess struct{}

func terminalPlatformSupported() bool {
	return false
}

func startPTYProcess(_, _ string, _, _ int) (*ptyProcess, error) {
	return nil, fmt.Errorf("interactive PTY terminal is not supported on Windows; please use the Shell tool instead")
}

func ptyProcessRead(_ *ptyProcess, _ []byte) (int, error) {
	return 0, io.EOF
}

func ptyProcessWrite(_ *ptyProcess, _ []byte) (int, error) {
	return 0, fmt.Errorf("interactive PTY terminal is not supported on Windows")
}

func ptyProcessCloseFD(_ *ptyProcess) {}

func ptyProcessWait(_ *ptyProcess) (int, error) {
	return -1, nil
}

func stopPTYProcess(_ *ptyProcess, _ <-chan struct{}) {}
