//go:build windows

package tools

import "context"

func shellPTYSupported() bool {
	return false
}

func noneSandboxExecAsyncPTY(_ context.Context, _ ExecSpec, _ func(string)) (int, error) {
	return -1, nil
}
