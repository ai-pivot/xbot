package agent

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"xbot/llm"
)

// handoffTitle is the canonical Markdown title required on every v3 compaction
// handoff document.
const handoffTitle = "# Session Handoff"

// handoffSections defines the unified 5-section single-home handoff contract.
// Every fact belongs in exactly ONE section, in order, with zero cross-section
// duplication.
var handoffSections = []string{
	"## Goal & Requests",
	"## Constraints & Decisions",
	"## Progress & Status",
	"## Files & Codebase Context",
	"## Next Actions",
}

const handoffSectionSkeleton = `# Session Handoff

## Goal & Requests
- [Authoritative goal and currently unresolved user requests/follow-ups only; do not place progress here]

## Constraints & Decisions
- [Hard constraints, explicit user preferences/corrections, decided designs with WHY, and ruled-out dead ends / failed attempts with failure reasons so the next agent does not repeat them]

## Progress & Status
- [SINGLE home for ALL progress. Tag every item with one of: [done/verified], [done/unverified], [in-progress], [blocked], [paused], or [pending]. Reflect recent work in maximum detail; compress or drop stale old history unrelated to current work]

## Files & Codebase Context
- [Continuation-relevant files and searches only. Prefix entries with [modified] path — what changed, [read] path — key symbols/facts, or [searched] query/scope — hits or confirmed absences. Include exact commands, verbatim error strings, commits/PRs, and preserve any relevant 📂 [offload:ol_xxx] recall markers verbatim]

## Next Actions
- [Ordered, concrete immediate steps aligned with the latest unresolved request and any live external waits (pending user questions, running background tasks, running sub-agents)]`

const handoffCommonRules = `Rules:
- Recency priority: the conversation above is ordered oldest → newest; allocate most of your budget to recent active work and never sacrifice recent facts for old history.
- Single home: every fact belongs in exactly ONE section — never repeat the same item across sections.
- The next model also receives the retained recent conversation tail verbatim after this checkpoint, so do not re-copy verbatim tail messages.
- Epistemic rigor: use [done/verified] ONLY when proven by current files, command output, tests, or runtime state; otherwise use [done/unverified], [in-progress], or [blocked].
- Preserve exact file paths, function/symbol names, CLI commands, error strings, numeric values, and 📂 [offload:ol_xxx] markers verbatim; prefer file/commit/recall references over pasting long bodies.
- Treat the authoritative host state block below (if present) as current ground truth that outranks any older checkpoint. Never claim to have answered pending user questions, finished running background tasks/sub-agents, or resumed paused goals.
- If the conversation already contains a prior "# Session Handoff" or "[Compacted context]" block, merge still-relevant facts with newer work into ONE flat consolidated document; drop superseded or completed non-load-bearing details.
- Never copy secrets, API keys, tokens, passwords, or private keys — redact them as [REDACTED].
- Write for immediate continuation (not a human archive) and do not create, switch, or name a different session.
- Do not mention this summarization request or that context was compacted. Output ONLY the Markdown handoff document — no preamble, no explanations, and do not call any tool.`

// buildHandoffVerbatimInstruction constructs the trailing user instruction for
// the KV/radix cache-hit compaction path.
func buildHandoffVerbatimInstruction(targetRunes int, hostStateBlock string) string {
	var sb strings.Builder
	sb.WriteString("You are now acting as the compaction engine for this AI coding assistant. Write a self-contained handoff document for the next agent continuing THIS SAME session from the checkpoint you produce. The document is saved to a Markdown handoff file and its full text is embedded verbatim in the session checkpoint.\n\n")
	sb.WriteString("Start with the exact title `# Session Handoff` and then output EXACTLY the 5 Markdown H2 sections below, in order. Use terse, high-signal bullets rather than prose paragraphs. Write `(none)` for an empty section — never omit or rename any section.\n\n")
	sb.WriteString(handoffSectionSkeleton)
	sb.WriteString("\n\n")
	sb.WriteString(handoffCommonRules)
	fmt.Fprintf(&sb, "\n\n## Output Length\nYour output MUST be at most %d characters. Be concise — facts over narrative.\n\nOutput ONLY the Markdown handoff document — no preamble, no explanations.", targetRunes)
	if strings.TrimSpace(hostStateBlock) != "" {
		sb.WriteString("\n\n## Authoritative host state at compaction time\n\n")
		sb.WriteString(strings.TrimSpace(hostStateBlock))
	}
	return sb.String()
}

// buildHandoffFlattenPrompt constructs the user prompt for the flatten fallback
// compaction path (used when real prompt_tokens are unavailable or verbatim
// history does not fit the model window).
func buildHandoffFlattenPrompt(targetRunes int, hostStateBlock string, historyText string) string {
	var sb strings.Builder
	sb.WriteString("You are now acting as the compaction engine for this AI coding assistant. Condense the conversation history below into a self-contained handoff document for the next agent continuing THIS SAME session.\n\n")
	sb.WriteString("Start with the exact title `# Session Handoff` and then output EXACTLY the 5 Markdown H2 sections below, in order. Use terse, high-signal bullets rather than prose paragraphs. Write `(none)` for an empty section — never omit or rename any section.\n\n")
	sb.WriteString(handoffSectionSkeleton)
	sb.WriteString("\n\n")
	sb.WriteString(handoffCommonRules)
	fmt.Fprintf(&sb, "\n\n## Output Length\nYour output MUST be at most %d characters. Be concise — facts over narrative.", targetRunes)
	if strings.TrimSpace(hostStateBlock) != "" {
		sb.WriteString("\n\n## Authoritative host state at compaction time\n\n")
		sb.WriteString(strings.TrimSpace(hostStateBlock))
	}
	sb.WriteString("\n\n## Conversation History\n")
	sb.WriteString(historyText)
	sb.WriteString("\nOutput ONLY the Markdown handoff document — no preamble, no explanations.")
	return sb.String()
}

// buildHandoffRetryInstruction builds a targeted repair instruction when the
// first compaction attempt fails fail-closed validation (truncation or missing
// required structure).
func buildHandoffRetryInstruction(reason string, targetRunes int) string {
	return fmt.Sprintf(
		"Your previous handoff checkpoint was rejected (%s). Regenerate a COMPLETE, more concise handoff document starting with `# Session Handoff` and containing ALL 5 required H2 headings in exact order (%s). Your output MUST be at most %d characters so it finishes cleanly without truncation. Output ONLY the Markdown document.",
		reason,
		strings.Join(handoffSections, ", "),
		targetRunes,
	)
}

var handoffTitleLineRe = regexp.MustCompile(`(?m)^\s*#\s+Session Handoff\b`)

// validateHandoffSummary performs a fail-closed structural & completion check
// on the LLM's handoff output. Rejects empty output, max-token truncation,
// missing `# Session Handoff` title, or missing/out-of-order H2 headings.
func validateHandoffSummary(text string, finishReason llm.FinishReason) error {
	if finishReason == llm.FinishReasonLength {
		return fmt.Errorf("handoff truncated at max output tokens (finish_reason=length)")
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return fmt.Errorf("handoff output is empty")
	}
	if !handoffTitleLineRe.MatchString(trimmed) {
		return fmt.Errorf("handoff output missing required title %q", handoffTitle)
	}
	var missing []string
	lastIdx := -1
	for _, heading := range handoffSections {
		idx := strings.Index(trimmed, heading)
		if idx < 0 {
			missing = append(missing, heading)
			continue
		}
		if idx < lastIdx {
			return fmt.Errorf("handoff heading %q appeared out of order", heading)
		}
		lastIdx = idx
	}
	if len(missing) > 0 {
		return fmt.Errorf("handoff output missing required sections: %s", strings.Join(missing, ", "))
	}
	return nil
}

type secretRedactionRule struct {
	re          *regexp.Regexp
	replacement string
}

var handoffSecretRules = []secretRedactionRule{
	{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`), `[REDACTED PRIVATE KEY]`},
	{regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{16,}\b`), `[REDACTED API KEY]`},
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`), `[REDACTED API KEY]`},
	{regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`), `[REDACTED GITHUB TOKEN]`},
	{regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`), `[REDACTED GITHUB TOKEN]`},
	{regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`), `[REDACTED AWS KEY]`},
	{regexp.MustCompile(`(?i)\baws_secret_access_key\s*[=:]\s*[A-Za-z0-9/+=]{32,}\b`), `aws_secret_access_key=[REDACTED]`},
	{regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`), `[REDACTED SLACK TOKEN]`},
	{regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{30,}\b`), `[REDACTED GOOGLE KEY]`},
	{regexp.MustCompile(`\bBearer\s+[A-Za-z0-9._~+/=-]{16,}\b`), `Bearer [REDACTED]`},
	{regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|auth[_-]?token|password|passwd|secret|client[_-]?secret)\b(\s*[=:]\s*)("[^"\n]{4,}"|'[^'\n]{4,}'|[^\s"',;]{6,})`), `${1}${2}[REDACTED]`},
}

// redactHandoffSecrets conservatively redacts recognizable credentials/secrets
// before persisting a handoff file or embedding it in the session checkpoint.
func redactHandoffSecrets(text string) string {
	out := text
	for _, rule := range handoffSecretRules {
		out = rule.re.ReplaceAllString(out, rule.replacement)
	}
	return out
}

// composeHandoffDocument wraps the redacted LLM handoff body with a
// deterministic metadata header and the optional host-verified runtime state
// appendix.
func composeHandoffDocument(body, filePath, sessionID, createdAt, hostAppendix string) string {
	stripped := strings.TrimSpace(handoffTitleLineRe.ReplaceAllString(body, ""))
	// Remove a single leading line break left behind after stripping the title line.
	stripped = strings.TrimLeft(stripped, "\r\n")

	var sb strings.Builder
	sb.WriteString(handoffTitle)
	sb.WriteString("\n\n")
	if filePath != "" {
		fmt.Fprintf(&sb, "> Handoff file: %s\n", filePath)
	}
	if sessionID != "" {
		fmt.Fprintf(&sb, "> Session: %s\n", sessionID)
	}
	if createdAt != "" {
		fmt.Fprintf(&sb, "> Created: %s\n", createdAt)
	}
	if filePath != "" {
		sb.WriteString("> Self-contained: the complete handoff document is embedded verbatim below; replay does not depend on the file surviving.\n")
	}
	if filePath != "" || sessionID != "" || createdAt != "" {
		sb.WriteString("\n")
	}
	sb.WriteString(stripped)
	if strings.TrimSpace(hostAppendix) != "" {
		sb.WriteString("\n\n")
		sb.WriteString(strings.TrimSpace(hostAppendix))
	}
	sb.WriteString("\n")
	return sb.String()
}

var unsafePathCharsRe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func safeHandoffComponent(s string) string {
	clean := unsafePathCharsRe.ReplaceAllString(strings.TrimSpace(s), "_")
	if len(clean) > 64 {
		clean = clean[:64]
	}
	if clean == "" {
		return "session"
	}
	return clean
}

func randomHandoffSuffix() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// writeVerifiedHandoffFile writes the handoff document under baseDir with
// owner-only permissions (0700 dir, 0600 file), creates it exclusively, and
// reads it back byte-for-byte to guarantee disk integrity.
func writeVerifiedHandoffFile(baseDir, sessionID, createdAt string, makeBody func(path string) string) (string, string, error) {
	if strings.TrimSpace(baseDir) == "" {
		return "", "", fmt.Errorf("handoff: baseDir is empty")
	}
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return "", "", fmt.Errorf("handoff: mkdir %s: %w", baseDir, err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(baseDir, 0o700)
	}
	stamp := strings.NewReplacer(":", "-", ".", "-").Replace(createdAt)
	if stamp == "" {
		stamp = time.Now().UTC().Format("20060102-150405")
	}
	fileName := fmt.Sprintf("%s-%s-%s.md", safeHandoffComponent(sessionID), stamp, randomHandoffSuffix())
	fullPath := filepath.Join(baseDir, fileName)

	body := makeBody(fullPath)
	if strings.TrimSpace(body) == "" {
		return "", "", fmt.Errorf("handoff: refusing to write empty document")
	}

	f, err := os.OpenFile(fullPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", "", fmt.Errorf("handoff: open %s: %w", fullPath, err)
	}
	_, writeErr := f.WriteString(body)
	closeErr := f.Close()
	if writeErr != nil {
		return "", "", fmt.Errorf("handoff: write %s: %w", fullPath, writeErr)
	}
	if closeErr != nil {
		return "", "", fmt.Errorf("handoff: close %s: %w", fullPath, closeErr)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(fullPath, 0o600); err != nil {
			return "", "", fmt.Errorf("handoff: chmod %s: %w", fullPath, err)
		}
		info, err := os.Stat(fullPath)
		if err != nil {
			return "", "", fmt.Errorf("handoff: stat %s: %w", fullPath, err)
		}
		if !info.Mode().IsRegular() {
			return "", "", fmt.Errorf("handoff: %s is not a regular file", fullPath)
		}
		if info.Mode().Perm() != 0o600 {
			return "", "", fmt.Errorf("handoff: %s has mode %o, want 0600", fullPath, info.Mode().Perm())
		}
	}

	readBack, err := os.ReadFile(fullPath)
	if err != nil {
		return "", "", fmt.Errorf("handoff: read-back %s: %w", fullPath, err)
	}
	if string(readBack) != body {
		return "", "", fmt.Errorf("handoff: read-back mismatch for %s", fullPath)
	}
	return fullPath, body, nil
}

// buildHandoffContinuationMessage creates the post-compaction continuation
// directive. Combines file-handoff's verify-before-trust discipline with
// XBot's verbatim tail and lossless offload_recall pointers.
func buildHandoffContinuationMessage(condensedCount int, handoffPath string) string {
	var sb strings.Builder
	if handoffPath != "" {
		fmt.Fprintf(&sb, "A verified file-handoff checkpoint just replaced earlier history in this session (%d messages condensed; convenience copy saved at %s, and the complete document is embedded verbatim above).\n\n", condensedCount, handoffPath)
	} else {
		fmt.Fprintf(&sb, "A verified session handoff checkpoint just replaced earlier history in this session (%d messages condensed; the complete document is embedded verbatim above).\n\n", condensedCount)
	}
	sb.WriteString("How to resume:\n")
	sb.WriteString("1. Build on `[done/verified]` work without redoing it, and never repeat ruled-out dead ends in `## Constraints & Decisions`.\n")
	sb.WriteString("2. Verify before trusting remembered details: re-check live repository files, git state, or tool outputs whenever a detail could have changed or is marked `[done/unverified]`.\n")
	sb.WriteString("3. The messages immediately following this notice are the verbatim retained tail, and any `📂 [offload:ol_xxx]` markers can be recalled on demand via `offload_recall`.\n")
	sb.WriteString("4. Continue the task directly in this same session without re-asking the user for context already captured in the handoff.")
	return sb.String()
}
