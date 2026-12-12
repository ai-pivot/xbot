//go:build windows

package tools

// ClearShellEnv is a no-op on Windows (PowerShell sessions do not use POSIX env snapshots).
func ClearShellEnv(_ string) {}

// CloneShellEnv is a no-op on Windows.
func CloneShellEnv(_, _ string) {}

// wrapWithPersistentShellEnv is not used on Windows; falls back to LoginShellArgs.
func wrapWithPersistentShellEnv(_, _, _ string, _ bool) ([]string, bool) {
	return nil, false
}
