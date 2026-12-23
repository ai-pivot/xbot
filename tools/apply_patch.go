package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"xbot/llm"
)

const tipPatchApplied = "补丁已原子应用。如有语法告警请立即修正。"

// ApplyPatchTool applies multi-file, multi-hunk Codex CLI format patches
// atomically in two phases (validate/compute in memory, then commit).
type ApplyPatchTool struct{}

func (t *ApplyPatchTool) Name() string {
	return "ApplyPatch"
}

func (t *ApplyPatchTool) Description() string {
	return `Apply an atomic multi-file patch using Codex CLI patch format.
All files and hunks are validated in memory first; if any file or hunk fails, zero files are modified on disk.

Required: patch

Patch format:
*** Begin Patch
*** Add File: path/to/new.go
+line1
+line2
*** Update File: path/to/existing.go
*** Move to: path/to/renamed.go
@@ optional context header
 unchanged context
-old line
+new line
*** Delete File: path/to/old.go
*** End Patch

Notes:
- "*** Move to:" is optional and may follow "*** Update File:".
- Each hunk in "*** Update File:" begins with "@@" (optional context header after "@@").
- Context lines start with " ", removed lines with "-", added lines with "+".
- Provide enough context so each hunk matches uniquely.`
}

func (t *ApplyPatchTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		{
			Name:        "patch",
			Type:        "string",
			Description: "Patch text enclosed between '*** Begin Patch' and '*** End Patch'",
			Required:    true,
		},
	}
}

type applyPatchParams struct {
	Patch string `json:"patch"`
	Input string `json:"input"` // alias fallback
}

func (t *ApplyPatchTool) Execute(ctx *ToolContext, input string) (*ToolResult, error) {
	params, err := parseToolArgs[applyPatchParams](input)
	if err != nil {
		return nil, err
	}
	patchText := params.Patch
	if patchText == "" {
		patchText = params.Input
	}
	if strings.TrimSpace(patchText) == "" {
		return nil, fmt.Errorf("patch is required")
	}

	parentCtx := context.Background()
	if ctx != nil && ctx.Ctx != nil {
		parentCtx = ctx.Ctx
	}
	if err := parentCtx.Err(); err != nil {
		return nil, fmt.Errorf("cancelled: %w", err)
	}

	// Phase 1a: parse patch syntax.
	ops, err := parseCodexPatch(patchText)
	if err != nil {
		return nil, err
	}

	useSandbox := shouldUseSandbox(ctx)
	io := patchIO{
		ctx:        ctx,
		useSandbox: useSandbox,
	}

	// Phase 1b: validate paths, read all targets, apply all hunks in memory.
	plan, err := buildPatchPlan(io, ops)
	if err != nil {
		return nil, err
	}

	// Phase 2: commit all changes and collect diffs + instant syntax diagnostics.
	return commitPatchPlan(io, plan)
}

// ============================================================================
// Patch AST & Parser
// ============================================================================

type patchOpKind int

const (
	patchOpAdd patchOpKind = iota
	patchOpUpdate
	patchOpDelete
)

type patchLine struct {
	kind byte // ' ', '-', '+'
	text string
}

type patchHunk struct {
	header string
	lines  []patchLine
	isEOF  bool
}

type patchOp struct {
	kind       patchOpKind
	path       string
	moveTo     string
	addContent string
	hunks      []patchHunk
}

const (
	markerBeginPatch = "*** Begin Patch"
	markerEndPatch   = "*** End Patch"
	prefixAddFile    = "*** Add File: "
	prefixUpdateFile = "*** Update File: "
	prefixDeleteFile = "*** Delete File: "
	prefixMoveTo     = "*** Move to: "
	markerEndOfFile  = "*** End of File"
)

func parseCodexPatch(raw string) ([]patchOp, error) {
	// Normalize CRLF -> LF for parsing.
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	// Find "*** Begin Patch", allowing only blank lines before it.
	i := 0
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	if i >= len(lines) || strings.TrimSpace(lines[i]) != markerBeginPatch {
		return nil, fmt.Errorf("invalid patch: missing %q header", markerBeginPatch)
	}
	i++

	var ops []patchOp
	foundEnd := false

	for i < len(lines) {
		line := lines[i]
		trimmed := strings.TrimSpace(line)

		if trimmed == markerEndPatch {
			foundEnd = true
			break
		}
		if trimmed == "" {
			i++
			continue
		}

		switch {
		case strings.HasPrefix(line, prefixAddFile):
			p := strings.TrimSpace(strings.TrimPrefix(line, prefixAddFile))
			if p == "" {
				return nil, fmt.Errorf("invalid patch at line %d: empty Add File path", i+1)
			}
			i++
			var addLines []string
			for i < len(lines) {
				cur := lines[i]
				if strings.HasPrefix(cur, "*** ") {
					break
				}
				if !strings.HasPrefix(cur, "+") {
					return nil, fmt.Errorf("invalid patch at line %d in Add File %q: expected '+' prefix, got %q", i+1, p, cur)
				}
				addLines = append(addLines, cur[1:])
				i++
			}
			content := ""
			if len(addLines) > 0 {
				content = strings.Join(addLines, "\n") + "\n"
			}
			ops = append(ops, patchOp{
				kind:       patchOpAdd,
				path:       p,
				addContent: content,
			})

		case strings.HasPrefix(line, prefixDeleteFile):
			p := strings.TrimSpace(strings.TrimPrefix(line, prefixDeleteFile))
			if p == "" {
				return nil, fmt.Errorf("invalid patch at line %d: empty Delete File path", i+1)
			}
			i++
			ops = append(ops, patchOp{
				kind: patchOpDelete,
				path: p,
			})

		case strings.HasPrefix(line, prefixUpdateFile):
			p := strings.TrimSpace(strings.TrimPrefix(line, prefixUpdateFile))
			if p == "" {
				return nil, fmt.Errorf("invalid patch at line %d: empty Update File path", i+1)
			}
			i++
			op := patchOp{
				kind: patchOpUpdate,
				path: p,
			}

			// Optional "*** Move to: <newPath>" immediately after "*** Update File:".
			if i < len(lines) && strings.HasPrefix(lines[i], prefixMoveTo) {
				dst := strings.TrimSpace(strings.TrimPrefix(lines[i], prefixMoveTo))
				if dst == "" {
					return nil, fmt.Errorf("invalid patch at line %d: empty Move to path", i+1)
				}
				op.moveTo = dst
				i++
			}

			// Parse hunks until next "*** " directive (other than "*** End of File").
			var curHunk *patchHunk
			flushHunk := func() {
				if curHunk != nil {
					op.hunks = append(op.hunks, *curHunk)
					curHunk = nil
				}
			}

			for i < len(lines) {
				cur := lines[i]
				if cur == markerEndOfFile {
					if curHunk == nil {
						return nil, fmt.Errorf("invalid patch at line %d: unexpected %q outside hunk", i+1, markerEndOfFile)
					}
					curHunk.isEOF = true
					i++
					continue
				}
				if strings.HasPrefix(cur, "*** ") {
					break
				}
				if strings.HasPrefix(cur, "@@") {
					flushHunk()
					hdr := strings.TrimSpace(strings.TrimPrefix(cur, "@@"))
					curHunk = &patchHunk{header: hdr}
					i++
					continue
				}
				if cur == "" {
					// Tolerate bare empty line inside a hunk as a blank context line
					// ONLY when followed by more hunk lines (not a separator before
					// the next "@@" hunk or "*** " directive).
					if curHunk != nil && isNextNonEmptyHunkLine(lines, i+1) {
						curHunk.lines = append(curHunk.lines, patchLine{kind: ' ', text: ""})
					}
					i++
					continue
				}
				prefix := cur[0]
				if prefix == ' ' || prefix == '-' || prefix == '+' {
					if curHunk == nil {
						curHunk = &patchHunk{}
					}
					curHunk.lines = append(curHunk.lines, patchLine{kind: prefix, text: cur[1:]})
					i++
					continue
				}
				return nil, fmt.Errorf("invalid patch at line %d in Update File %q: unexpected line %q (expected '@@', ' ', '-', or '+')", i+1, p, cur)
			}
			flushHunk()

			if len(op.hunks) == 0 && op.moveTo == "" {
				return nil, fmt.Errorf("invalid patch: Update File %q has no hunks and no Move to", p)
			}
			for hi, h := range op.hunks {
				if len(h.lines) == 0 {
					return nil, fmt.Errorf("invalid patch: Update File %q hunk #%d is empty", p, hi+1)
				}
			}
			ops = append(ops, op)

		default:
			return nil, fmt.Errorf("invalid patch at line %d: unexpected directive %q", i+1, line)
		}
	}

	if !foundEnd {
		return nil, fmt.Errorf("invalid patch: missing %q footer", markerEndPatch)
	}
	if len(ops) == 0 {
		return nil, fmt.Errorf("invalid patch: no file operations found")
	}
	return ops, nil
}

// isNextNonEmptyHunkLine reports whether the next non-empty line starting at
// start is a hunk body line (' ', '-', '+'), rather than a hunk header ("@@")
// or file directive ("*** ").
func isNextNonEmptyHunkLine(lines []string, start int) bool {
	for j := start; j < len(lines); j++ {
		if lines[j] == "" {
			continue
		}
		if strings.HasPrefix(lines[j], "*** ") || strings.HasPrefix(lines[j], "@@") {
			return false
		}
		c := lines[j][0]
		return c == ' ' || c == '-' || c == '+'
	}
	return false
}

// ============================================================================
// Phase 1: Path Guard, Read, and In-Memory Hunk Application
// ============================================================================

type patchIO struct {
	ctx        *ToolContext
	useSandbox bool
}

func (io patchIO) resolveWrite(rawPath string) (string, error) {
	if io.useSandbox {
		return io.resolveSandboxGuarded(rawPath)
	}
	return ResolveWritePath(io.ctx, rawPath)
}

func (io patchIO) resolveRead(rawPath string) (string, error) {
	if io.useSandbox {
		return io.resolveSandboxGuarded(rawPath)
	}
	return ResolveReadPath(io.ctx, rawPath)
}

func (io patchIO) resolveSandboxGuarded(rawPath string) (string, error) {
	if strings.TrimSpace(rawPath) == "" {
		return "", fmt.Errorf("path is required")
	}
	resolved := path.Clean(filepath.ToSlash(resolveSandboxPath(io.ctx, rawPath)))
	base := sandboxBaseDir(io.ctx)
	if base != "" && io.ctx.Sandbox.Name() != "remote" {
		cleanBase := path.Clean(filepath.ToSlash(base))
		if resolved != cleanBase && !strings.HasPrefix(resolved, cleanBase+"/") {
			return "", fmt.Errorf("write path escapes sandbox workspace: %s", rawPath)
		}
	}
	return resolved, nil
}

func (io patchIO) statAndRead(resolvedPath string) (content string, mode os.FileMode, exists bool, err error) {
	if io.useSandbox {
		sctx, cancel, userID := sandboxEditCtx(io.ctx)
		defer cancel()
		info, serr := io.ctx.Sandbox.Stat(sctx, resolvedPath, userID)
		if serr != nil {
			if errors.Is(serr, os.ErrNotExist) || strings.Contains(strings.ToLower(serr.Error()), "no such file") || strings.Contains(strings.ToLower(serr.Error()), "not exist") {
				return "", 0, false, nil
			}
			return "", 0, false, fmt.Errorf("stat %s: %w", resolvedPath, serr)
		}
		if info != nil && info.IsDir {
			return "", 0, true, fmt.Errorf("path is a directory: %s", resolvedPath)
		}
		if info != nil && info.Size > MaxEditFileSize {
			return "", 0, true, fmt.Errorf("file too large (>%d bytes): %s", MaxEditFileSize, resolvedPath)
		}
		data, rerr := io.ctx.Sandbox.ReadFile(sctx, resolvedPath, userID)
		if rerr != nil {
			return "", 0, true, fmt.Errorf("read %s: %w", resolvedPath, rerr)
		}
		m := os.FileMode(0644)
		if info != nil && info.Mode.Perm() != 0 {
			m = info.Mode.Perm()
		}
		return string(data), m, true, nil
	}

	info, serr := os.Stat(resolvedPath)
	if serr != nil {
		if os.IsNotExist(serr) {
			return "", 0, false, nil
		}
		return "", 0, false, fmt.Errorf("stat %s: %w", resolvedPath, serr)
	}
	if info.IsDir() {
		return "", 0, true, fmt.Errorf("path is a directory: %s", resolvedPath)
	}
	if info.Size() > MaxEditFileSize {
		return "", 0, true, fmt.Errorf("file too large (>%d bytes): %s", MaxEditFileSize, resolvedPath)
	}
	data, rerr := os.ReadFile(resolvedPath)
	if rerr != nil {
		return "", 0, true, fmt.Errorf("read %s: %w", resolvedPath, rerr)
	}
	return string(data), info.Mode().Perm(), true, nil
}

func (io patchIO) writeFile(resolvedPath, content string, mode os.FileMode) error {
	if mode == 0 {
		mode = 0644
	}
	if io.useSandbox {
		sctx, cancel, userID := sandboxEditCtx(io.ctx)
		defer cancel()
		dir := path.Dir(filepath.ToSlash(resolvedPath))
		if dir != "" && dir != "." && dir != "/" {
			if err := io.ctx.Sandbox.MkdirAll(sctx, dir, 0o755, userID); err != nil {
				return fmt.Errorf("mkdir %s: %w", dir, err)
			}
		}
		if err := io.ctx.Sandbox.WriteFile(sctx, resolvedPath, []byte(content), mode, userID); err != nil {
			return fmt.Errorf("write %s: %w", resolvedPath, err)
		}
		return nil
	}

	dir := filepath.Dir(resolvedPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}
	// Atomic temp-file + rename prevents half-written files on crash/disk error.
	tmp, err := os.CreateTemp(dir, ".xbot-patch-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp for %s: %w", resolvedPath, err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("write %s: %w", resolvedPath, err)
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("chmod %s: %w", resolvedPath, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close %s: %w", resolvedPath, err)
	}
	if err := os.Rename(tmpName, resolvedPath); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename %s: %w", resolvedPath, err)
	}
	RecordFileRead(io.ctx, resolvedPath, []byte(content))
	return nil
}

func (io patchIO) removeFile(resolvedPath string) error {
	if io.useSandbox {
		sctx, cancel, userID := sandboxEditCtx(io.ctx)
		defer cancel()
		if err := io.ctx.Sandbox.Remove(sctx, resolvedPath, userID); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", resolvedPath, err)
		}
		return nil
	}
	if err := os.Remove(resolvedPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", resolvedPath, err)
	}
	return nil
}

type virtualFile struct {
	resolvedPath string
	displayPath  string
	existed      bool
	origContent  string
	curContent   string
	mode         os.FileMode
	deleted      bool
	dirty        bool
}

type plannedOpSummary struct {
	action          string // "A", "M", "D", "R"
	displayPath     string
	moveToPath      string
	resolvedPath    string
	srcResolvedPath string
	oldContent      string
	newContent      string
}

type patchPlan struct {
	files     map[string]*virtualFile
	fileOrder []string
	summaries []plannedOpSummary
}

func (p *patchPlan) loadFile(io patchIO, resolvedPath, displayPath string) (*virtualFile, error) {
	if vf, ok := p.files[resolvedPath]; ok {
		return vf, nil
	}
	content, mode, exists, err := io.statAndRead(resolvedPath)
	if err != nil {
		return nil, err
	}
	vf := &virtualFile{
		resolvedPath: resolvedPath,
		displayPath:  displayPath,
		existed:      exists,
		origContent:  content,
		curContent:   content,
		mode:         mode,
		deleted:      !exists,
	}
	p.files[resolvedPath] = vf
	p.fileOrder = append(p.fileOrder, resolvedPath)
	return vf, nil
}

func buildPatchPlan(io patchIO, ops []patchOp) (*patchPlan, error) {
	plan := &patchPlan{
		files: make(map[string]*virtualFile, len(ops)),
	}

	for _, op := range ops {
		switch op.kind {
		case patchOpAdd:
			dstPath, err := io.resolveWrite(op.path)
			if err != nil {
				return nil, fmt.Errorf("add file %q: %w", op.path, err)
			}
			vf, err := plan.loadFile(io, dstPath, op.path)
			if err != nil {
				return nil, fmt.Errorf("add file %q: %w", op.path, err)
			}
			if !vf.deleted {
				return nil, fmt.Errorf("add file %q: file already exists (use Update File to modify existing files)", op.path)
			}
			vf.curContent = op.addContent
			vf.mode = 0644
			vf.deleted = false
			vf.dirty = true
			plan.summaries = append(plan.summaries, plannedOpSummary{
				action:       "A",
				displayPath:  op.path,
				resolvedPath: dstPath,
				oldContent:   "",
				newContent:   op.addContent,
			})

		case patchOpDelete:
			if _, err := io.resolveRead(op.path); err != nil {
				return nil, fmt.Errorf("delete file %q: %w", op.path, err)
			}
			targetPath, err := io.resolveWrite(op.path)
			if err != nil {
				return nil, fmt.Errorf("delete file %q: %w", op.path, err)
			}
			vf, err := plan.loadFile(io, targetPath, op.path)
			if err != nil {
				return nil, fmt.Errorf("delete file %q: %w", op.path, err)
			}
			if vf.deleted {
				return nil, fmt.Errorf("delete file %q: file does not exist", op.path)
			}
			oldContent := vf.curContent
			vf.curContent = ""
			vf.deleted = true
			vf.dirty = true
			plan.summaries = append(plan.summaries, plannedOpSummary{
				action:       "D",
				displayPath:  op.path,
				resolvedPath: targetPath,
				oldContent:   oldContent,
				newContent:   "",
			})

		case patchOpUpdate:
			if _, err := io.resolveRead(op.path); err != nil {
				return nil, fmt.Errorf("update file %q: %w", op.path, err)
			}
			srcPath, err := io.resolveWrite(op.path)
			if err != nil {
				return nil, fmt.Errorf("update file %q: %w", op.path, err)
			}
			vf, err := plan.loadFile(io, srcPath, op.path)
			if err != nil {
				return nil, fmt.Errorf("update file %q: %w", op.path, err)
			}
			if vf.deleted {
				return nil, fmt.Errorf("update file %q: file does not exist", op.path)
			}

			oldContent := vf.curContent
			updatedContent, err := applyPatchHunks(op.path, oldContent, op.hunks)
			if err != nil {
				return nil, err
			}

			if op.moveTo != "" {
				dstPath, err := io.resolveWrite(op.moveTo)
				if err != nil {
					return nil, fmt.Errorf("move to %q: %w", op.moveTo, err)
				}
				if dstPath != srcPath {
					dstVF, err := plan.loadFile(io, dstPath, op.moveTo)
					if err != nil {
						return nil, fmt.Errorf("move to %q: %w", op.moveTo, err)
					}
					if !dstVF.deleted {
						return nil, fmt.Errorf("move to %q: destination file already exists", op.moveTo)
					}
					origMode := vf.mode
					vf.curContent = ""
					vf.deleted = true
					vf.dirty = true

					dstVF.curContent = updatedContent
					dstVF.mode = origMode
					dstVF.deleted = false
					dstVF.dirty = true
					plan.summaries = append(plan.summaries, plannedOpSummary{
						action:          "R",
						displayPath:     op.path,
						moveToPath:      op.moveTo,
						resolvedPath:    dstPath,
						srcResolvedPath: srcPath,
						oldContent:      oldContent,
						newContent:      updatedContent,
					})
					continue
				}
			}

			vf.curContent = updatedContent
			vf.dirty = true
			plan.summaries = append(plan.summaries, plannedOpSummary{
				action:       "M",
				displayPath:  op.path,
				resolvedPath: srcPath,
				oldContent:   oldContent,
				newContent:   updatedContent,
			})
		}
	}

	return plan, nil
}

// ============================================================================
// Hunk Application (Exact + Fuzzy Whitespace Fallback)
// ============================================================================

func splitPatchFileLines(content string) ([]string, bool) {
	if content == "" {
		return nil, false
	}
	if strings.HasSuffix(content, "\n") {
		return strings.Split(content[:len(content)-1], "\n"), true
	}
	return strings.Split(content, "\n"), false
}

func joinPatchFileLines(lines []string, hasTrailingNL bool) string {
	if len(lines) == 0 {
		return ""
	}
	out := strings.Join(lines, "\n")
	if hasTrailingNL {
		out += "\n"
	}
	return out
}

func applyPatchHunks(fileLabel, content string, hunks []patchHunk) (string, error) {
	if len(hunks) == 0 {
		return content, nil
	}

	fileLines, hasTrailingNL := splitPatchFileLines(content)
	wasEmpty := len(fileLines) == 0

	for hi, h := range hunks {
		hunkNum := hi + 1

		var oldLines []string
		var newLines []string
		for _, pl := range h.lines {
			switch pl.kind {
			case ' ':
				oldLines = append(oldLines, pl.text)
				newLines = append(newLines, pl.text)
			case '-':
				oldLines = append(oldLines, pl.text)
			case '+':
				newLines = append(newLines, pl.text)
			}
		}

		// Pure insertion hunk (no context or deletions).
		if len(oldLines) == 0 {
			if len(fileLines) == 0 {
				fileLines = append([]string(nil), newLines...)
				if wasEmpty && len(fileLines) > 0 {
					hasTrailingNL = true
				}
				continue
			}
			if h.isEOF {
				fileLines = append(fileLines, newLines...)
				continue
			}
			return "", fmt.Errorf("patch %s hunk #%d: hunk has no context or deleted lines to locate insertion point", fileLabel, hunkNum)
		}

		// Pass 1: exact line-by-line match.
		exactMatches := findExactLineMatches(fileLines, oldLines)
		if len(exactMatches) > 1 {
			exactMatches = narrowMatchesByHeader(fileLines, exactMatches, h.header, h.isEOF, len(oldLines))
		}
		if len(exactMatches) == 1 {
			idx := exactMatches[0]
			fileLines = spliceLines(fileLines, idx, len(oldLines), newLines)
			continue
		}
		if len(exactMatches) > 1 {
			return "", fmt.Errorf("patch %s hunk #%d: ambiguous match (%d occurrences at lines %s); provide more surrounding context",
				fileLabel, hunkNum, len(exactMatches), formatMatchLineNums(exactMatches))
		}

		// Pass 2: fuzzy whitespace match (strip leading/trailing whitespace per line).
		fuzzyMatches := findFuzzyLineMatches(fileLines, oldLines)
		if len(fuzzyMatches) > 1 {
			fuzzyMatches = narrowMatchesByHeader(fileLines, fuzzyMatches, h.header, h.isEOF, len(oldLines))
		}
		if len(fuzzyMatches) == 0 {
			return "", fmt.Errorf("patch %s hunk #%d: context not found in file", fileLabel, hunkNum)
		}
		if len(fuzzyMatches) > 1 {
			return "", fmt.Errorf("patch %s hunk #%d: ambiguous fuzzy match (%d occurrences at lines %s); provide more surrounding context",
				fileLabel, hunkNum, len(fuzzyMatches), formatMatchLineNums(fuzzyMatches))
		}

		idx := fuzzyMatches[0]
		actualLines := fileLines[idx : idx+len(oldLines)]
		var adjustedNew []string
		if len(newLines) > 0 {
			adjustedStr := adjustIndentation(oldLines, actualLines, strings.Join(newLines, "\n"))
			adjustedNew = strings.Split(adjustedStr, "\n")
		}
		fileLines = spliceLines(fileLines, idx, len(oldLines), adjustedNew)
	}

	return joinPatchFileLines(fileLines, hasTrailingNL), nil
}

func findExactLineMatches(fileLines, pattern []string) []int {
	if len(pattern) == 0 || len(pattern) > len(fileLines) {
		return nil
	}
	var matches []int
	for i := 0; i <= len(fileLines)-len(pattern); i++ {
		ok := true
		for j, p := range pattern {
			if fileLines[i+j] != p {
				ok = false
				break
			}
		}
		if ok {
			matches = append(matches, i)
		}
	}
	return matches
}

func findFuzzyLineMatches(fileLines, pattern []string) []int {
	if len(pattern) == 0 || len(pattern) > len(fileLines) {
		return nil
	}
	stripped := make([]string, len(pattern))
	hasNonEmpty := false
	for i, p := range pattern {
		stripped[i] = strings.TrimSpace(p)
		if stripped[i] != "" {
			hasNonEmpty = true
		}
	}
	if !hasNonEmpty {
		return nil
	}

	var matches []int
	for i := 0; i <= len(fileLines)-len(pattern); i++ {
		ok := true
		for j, s := range stripped {
			if strings.TrimSpace(fileLines[i+j]) != s {
				ok = false
				break
			}
		}
		if ok {
			matches = append(matches, i)
		}
	}
	return matches
}

// narrowMatchesByHeader tries to disambiguate multiple matches using either
// "*** End of File" or a non-empty "@@ <header>" anchor if it uniquely selects
// a single match. If disambiguation is still ambiguous, returns the original list.
func narrowMatchesByHeader(fileLines []string, matches []int, header string, isEOF bool, patternLen int) []int {
	if isEOF {
		eofStart := len(fileLines) - patternLen
		for _, m := range matches {
			if m == eofStart {
				return []int{m}
			}
		}
	}

	// Extract optional context anchor from header.
	// Handle both "@@ func foo()" and "@@ -10,4 +10,5 @@ func foo()".
	anchor := strings.TrimSpace(header)
	if idx := strings.Index(anchor, "@@"); idx >= 0 {
		anchor = strings.TrimSpace(anchor[idx+2:])
	}
	if anchor == "" {
		return matches
	}

	// Find exact or trimmed occurrences of anchor in fileLines.
	var anchorLines []int
	for i, l := range fileLines {
		if strings.TrimSpace(l) == anchor {
			anchorLines = append(anchorLines, i)
		}
	}
	if len(anchorLines) != 1 {
		return matches
	}
	anchorPos := anchorLines[0]

	var after []int
	for _, m := range matches {
		if m >= anchorPos {
			after = append(after, m)
		}
	}
	if len(after) == 1 {
		return after
	}
	return matches
}

func spliceLines(lines []string, start, removeCount int, insert []string) []string {
	out := make([]string, 0, len(lines)-removeCount+len(insert))
	out = append(out, lines[:start]...)
	out = append(out, insert...)
	out = append(out, lines[start+removeCount:]...)
	return out
}

func formatMatchLineNums(indices []int) string {
	const maxListed = 10
	n := len(indices)
	truncated := false
	if n > maxListed {
		n = maxListed
		truncated = true
	}
	parts := make([]string, n)
	for i := 0; i < n; i++ {
		parts[i] = strconv.Itoa(indices[i] + 1)
	}
	if truncated {
		parts = append(parts, "...")
	}
	return strings.Join(parts, ", ")
}

// ============================================================================
// Phase 2: Commit & Feedback
// ============================================================================

func commitPatchPlan(io patchIO, plan *patchPlan) (*ToolResult, error) {
	// Optimistic concurrency guard (local mode): verify no externally modified
	// file is silently clobbered before committing ANY write in this multi-file patch.
	if !io.useSandbox {
		for _, p := range plan.fileOrder {
			vf := plan.files[p]
			if !vf.dirty || !vf.existed {
				continue
			}
			if err := CheckFileUnmodified(io.ctx, vf.resolvedPath); err != nil {
				return nil, err
			}
		}
	}
	// Write all created/modified files first, then remove deleted files.
	for _, p := range plan.fileOrder {
		vf := plan.files[p]
		if !vf.dirty || vf.deleted {
			continue
		}
		if err := io.writeFile(vf.resolvedPath, vf.curContent, vf.mode); err != nil {
			return nil, fmt.Errorf("failed to commit patch write %s: %w", vf.displayPath, err)
		}
	}
	for _, p := range plan.fileOrder {
		vf := plan.files[p]
		if !vf.dirty || !vf.deleted {
			continue
		}
		if err := io.removeFile(vf.resolvedPath); err != nil {
			return nil, fmt.Errorf("failed to commit patch delete %s: %w", vf.displayPath, err)
		}
		ClearFileReadStamp(io.ctx, vf.resolvedPath)
	}

	var summaryLines []string
	summaryLines = append(summaryLines, fmt.Sprintf("Successfully applied patch (%d operation(s)):", len(plan.summaries)))

	// Track rename pairs so net diff compares moved source's original content
	// against destination's final content once, without emitting a redundant
	// full-file delete diff for the moved source.
	movedSrcSet := make(map[string]bool)
	movedOrigByDst := make(map[string]string)

	for _, s := range plan.summaries {
		switch s.action {
		case "A":
			summaryLines = append(summaryLines, fmt.Sprintf("A %s", s.displayPath))
		case "M":
			summaryLines = append(summaryLines, fmt.Sprintf("M %s", s.displayPath))
		case "R":
			summaryLines = append(summaryLines, fmt.Sprintf("R %s -> %s", s.displayPath, s.moveToPath))
			if s.srcResolvedPath != "" && s.resolvedPath != "" {
				if srcVF, ok := plan.files[s.srcResolvedPath]; ok && srcVF.deleted {
					movedSrcSet[s.srcResolvedPath] = true
					movedOrigByDst[s.resolvedPath] = srcVF.origContent
				}
			}
		case "D":
			summaryLines = append(summaryLines, fmt.Sprintf("D %s", s.displayPath))
		}
	}

	// Emit ONE consolidated net diff per touched file (e.g., Delete + Add on the
	// same path produces a single minimal diff from origContent → curContent
	// instead of two contradictory full-delete + full-add diffs).
	var diffs []string
	var diffFiles []string
	var fileStats []DiffFileStat
	for _, p := range plan.fileOrder {
		vf := plan.files[p]
		if !vf.dirty {
			continue
		}
		if movedSrcSet[p] && vf.deleted {
			continue
		}
		var oldContent, newContent string
		if orig, moved := movedOrigByDst[p]; moved {
			oldContent = orig
			if !vf.deleted {
				newContent = vf.curContent
			}
		} else {
			if vf.existed {
				oldContent = vf.origContent
			}
			if !vf.deleted {
				newContent = vf.curContent
			}
		}
		if !vf.existed && vf.deleted {
			continue // created and deleted within the same patch → net no-op
		}
		diffFiles = append(diffFiles, vf.displayPath)
		if d, adds, dels := computeUnifiedDiffWithStats(vf.displayPath, oldContent, newContent); d != "" {
			diffs = append(diffs, d)
			fileStats = append(fileStats, DiffFileStat{
				Path: vf.displayPath,
				Adds: adds,
				Dels: dels,
			})
		}
	}

	// Run instant syntax check once per final live modified/created file.
	var syntaxDiags []string
	syntaxChecked := make(map[string]bool)
	for _, p := range plan.fileOrder {
		vf := plan.files[p]
		if !vf.dirty || vf.deleted || syntaxChecked[p] {
			continue
		}
		syntaxChecked[p] = true
		if diag := CheckFileSyntax(vf.displayPath, []byte(vf.curContent)); diag != "" {
			syntaxDiags = append(syntaxDiags, diag)
		}
	}

	summary := strings.Join(summaryLines, "\n")
	if len(syntaxDiags) > 0 {
		summary += "\n\n⚠️ Instant syntax check:\n" + strings.Join(syntaxDiags, "\n")
	}

	res := &ToolResult{
		Summary: summary,
		Tips:    tipPatchApplied,
	}
	if len(diffs) > 0 {
		res.Metadata = diffMetadataWithStats(strings.Join(diffs, "\n"), fileStats, diffFiles...)
	}
	return res, nil
}
