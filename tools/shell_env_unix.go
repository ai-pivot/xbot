//go:build !windows

package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// shellEnvSnapshotPath returns a deterministic per-session env snapshot file path
// under os.TempDir(). Using a hash avoids path-separator or length issues in sessionKey.
func shellEnvSnapshotPath(sessionKey string) string {
	sum := sha256.Sum256([]byte(sessionKey))
	return filepath.Join(os.TempDir(), "xbot-shell-env-"+hex.EncodeToString(sum[:8])+".sh")
}

// ClearShellEnv removes the persisted shell environment snapshot for sessionKey.
func ClearShellEnv(sessionKey string) {
	if sessionKey == "" {
		return
	}
	_ = os.Remove(shellEnvSnapshotPath(sessionKey))
}

// CloneShellEnv copies the persisted shell environment snapshot from srcKey to
// dstKey (if srcKey has one) so forked / side-question sessions start with the
// parent's exported env vars, venv, PATH, etc. without sharing future mutations.
func CloneShellEnv(srcKey, dstKey string) {
	if srcKey == "" || dstKey == "" || srcKey == dstKey {
		return
	}
	data, err := os.ReadFile(shellEnvSnapshotPath(srcKey))
	if err != nil || len(data) == 0 {
		return
	}
	dst := shellEnvSnapshotPath(dstKey)
	tmp := fmt.Sprintf("%s.tmp.%d", dst, os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
	}
}

// wrapWithPersistentShellEnv builds shell args that:
//  1. On first run in a session (no snapshot yet): runs a login shell so the user's
//     profile (~/.bash_profile, ~/.bashrc, ~/.zshrc, conda/nvm/PATH) initializes once.
//  2. On subsequent runs: uses a fast non-login shell and sources the saved snapshot,
//     preserving exported env vars / conda / venv / PATH across Shell calls while
//     avoiding repeated slow profile re-initialization.
//  3. Sets PYTHONUNBUFFERED=1 by default so Python scripts flush stdout/stderr immediately.
//  4. When saveEnv is true (foreground commands), atomically dumps updated exported
//     env vars back to the snapshot file (0600) while preserving the command's exit code.
func wrapWithPersistentShellEnv(shell, command, sessionKey string, saveEnv bool) ([]string, bool) {
	if sessionKey == "" {
		return nil, false
	}
	base := filepath.Base(shell)
	if base != "bash" && base != "zsh" {
		return nil, false
	}

	snapPath := shellEnvSnapshotPath(sessionKey)
	_, err := os.Stat(snapPath)
	hasSnap := err == nil

	var script strings.Builder
	if hasSnap {
		fmt.Fprintf(&script, "source '%s' 2>/dev/null\n", snapPath)
	}
	// Default unbuffered Python output so pipe/streaming captures don't stall on 4KB-8KB buffers.
	script.WriteString(": \"${PYTHONUNBUFFERED:=1}\"; export PYTHONUNBUFFERED\n")

	if saveEnv {
		// Run user command in current shell (so export/unset/source/conda activate take effect),
		// capture its exact exit code, and atomically persist exported vars (filtering readonly/internal vars).
		script.WriteString("{\n")
		script.WriteString(command)
		script.WriteString("\n}\n__xbot_rc=$?\n")
		fmt.Fprintf(&script,
			"(umask 077; export -p 2>/dev/null | grep -Ev '^(declare -x|typeset -x|export) (PWD|OLDPWD|SHLVL|_|UID|EUID|PPID|BASH.*|SHELLOPTS|FUNCNAME|PIPESTATUS|RANDOM|SECONDS|LINENO|GROUPS|OSTYPE|MACHTYPE|HOSTTYPE|OPTIND|IFS|__xbot_rc|AWS_.*|OPENAI_.*|ANTHROPIC_.*|DEEPSEEK_.*|GEMINI_.*|[A-Za-z0-9_]*(API_KEY|SECRET|TOKEN|PASSWORD|PASSWD|CREDENTIAL|PRIVATE_KEY)[A-Za-z0-9_]*)=' > '%s.tmp.'$$ && mv -f '%s.tmp.'$$ '%s') 2>/dev/null || true\n",
			snapPath, snapPath, snapPath,
		)
		script.WriteString("exit $__xbot_rc\n")
	} else {
		script.WriteString(command)
	}

	wrapped := script.String()
	if hasSnap {
		// Fast path: snapshot already has initialized login PATH/profile — skip slow login rc.
		return []string{shell, "-c", wrapped}, true
	}
	return LoginShellArgs(shell, wrapped), true
}
