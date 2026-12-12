package tools

import (
	"fmt"
	"os"
	"unicode/utf8"
)

const (
	// maxShellResultBytes is the threshold above which foreground Shell output
	// is summarized as head + tail while the full output is persisted to a temp file.
	maxShellResultBytes = 64 * 1024
	shellHeadBytes      = 16 * 1024
	shellTailBytes      = 40 * 1024
)

// formatShellOutput preserves both the head (initial context/first compile error)
// and tail (final summary/traceback) when a Shell command produces huge output,
// saving the full raw output to a temporary file so the agent can inspect it
// precisely with Read or Grep without blowing up context tokens.
func formatShellOutput(raw string) string {
	if len(raw) <= maxShellResultBytes {
		return raw
	}
	head := truncateHeadUTF8(raw, shellHeadBytes)
	tail := TruncateTailPreview(raw, shellTailBytes)
	omitted := len(raw) - len(head) - len(tail)
	if omitted <= 0 {
		return raw
	}

	spillNote := ""
	if f, err := os.CreateTemp("", "xbot-shell-output-*.log"); err == nil {
		path := f.Name()
		_ = f.Chmod(0o600)
		_, writeErr := f.WriteString(raw)
		closeErr := f.Close()
		if writeErr == nil && closeErr == nil {
			spillNote = fmt.Sprintf("; full output (%d bytes) saved to %s — use Read or Grep to inspect", len(raw), path)
		} else {
			_ = os.Remove(path)
		}
	}

	return fmt.Sprintf("%s\n\n... [%d bytes omitted%s] ...\n\n%s", head, omitted, spillNote, tail)
}

func truncateHeadUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}
