package tools

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"xbot/llm"
)

// DefaultMaxReadLines: no default truncation — offload handles large results.
// Only applies when the user explicitly passes max_lines > 0.
const DefaultMaxReadLines = 0

// ReadTool 读取文件工具
type ReadTool struct{}

func (t *ReadTool) Name() string {
	return "Read"
}

func (t *ReadTool) Description() string {
	return `Read a file and return its content.
For text files, each output line is prefixed with its line number (1-based) for accurate code navigation and ApplyPatch edits.
When vision is enabled, Read also natively loads image files (PNG/JPEG/GIF/WebP/BMP/TIFF) directly into context and renders PDF pages when a local rasterizer (pdftoppm/mutool/PyMuPDF) is available.
Parameters (JSON):
  - path: string, the file path to read (relative to working directory or absolute)
  - max_lines: number, maximum lines (or PDF pages) to return (0 or omit = no limit for text, up to 5 pages for PDF)
  - offset: number, start reading from this line (or PDF page) number (1-based, 0 or omit = start from beginning)
Example: {"path": "hello.txt"}
Example: {"path": "hello.txt", "offset": 100, "max_lines": 50}`
}

func (t *ReadTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		{Name: "path", Type: "string", Description: "The file path to read", Required: true},
		{Name: "max_lines", Type: "integer", Description: "Maximum lines to return (0 or omit = no limit)"},
		{Name: "offset", Type: "integer", Description: "Start reading from this line number (1-based, 0 or omit = start from beginning)"},
	}
}

func (t *ReadTool) Execute(ctx *ToolContext, input string) (*ToolResult, error) {
	params, err := parseToolArgs[struct {
		Path string `json:"path"`
		// file_path alias: some models trained on OpenAI function-calling
		// conventions pass {"file_path": "..."} instead of {"path": "..."}.
		// Fallback below maps it so the call works instead of failing with
		// "path is required".
		FilePath string `json:"file_path"`
		MaxLines int    `json:"max_lines"`
		Offset   int    `json:"offset"`
	}](input)
	if err != nil {
		return nil, err
	}

	// file_path → path fallback (the tool's canonical parameter is `path`).
	if params.Path == "" && params.FilePath != "" {
		params.Path = params.FilePath
	}

	if params.Path == "" {
		return nil, fmt.Errorf("path is required")
	}

	// 沙箱模式：在容器内执行读取（支持 Stat 大小保护与分页拉取）
	if shouldUseSandbox(ctx) {
		result, prePaginated, err := t.executeInSandbox(ctx, params.Path, params.Offset, params.MaxLines)
		if err != nil {
			return nil, err
		}
		if prePaginated {
			return result, nil
		}
		return applyLineLimit(result, params.MaxLines, params.Offset), nil
	}

	// 非沙箱模式：本地读取
	result, prePaginated, err := t.executeLocal(ctx, params.Path, params.MaxLines, params.Offset)
	if err != nil {
		return nil, err
	}
	if prePaginated {
		return result, nil
	}
	return applyLineLimit(result, params.MaxLines, params.Offset), nil
}

// applyLineLimit applies offset and maxLines to the tool result.
// offset is 1-based: offset=10 means skip the first 9 lines, start from line 10.
// Only applies when the respective parameter is > 0 (explicitly requested by user).
// Large results without explicit truncation are handled by the offload system.
func applyLineLimit(result *ToolResult, maxLines, offset int) *ToolResult {
	if result == nil {
		return result
	}
	if result.Summary == "" {
		return result
	}

	lines := strings.Split(result.Summary, "\n")
	totalLines := len(lines)

	// Determine the starting line number (1-based) before slicing
	startLineNum := 1

	// Apply offset (1-based): offset=N means skip first N-1 lines
	if offset > 0 {
		startLineNum = offset
		// Convert to 0-based: if offset=10, we want lines[9:]
		startIdx := offset - 1
		if startIdx < 0 {
			startIdx = 0
		}
		if startIdx >= totalLines {
			// offset beyond file end — return empty with a hint
			result.Summary = fmt.Sprintf("(offset %d exceeds file length %d — file has no content from this line)", offset, totalLines)
			return result
		}
		lines = lines[startIdx:]
	}

	// Apply maxLines truncation
	var truncatedMsg string
	if maxLines > 0 && len(lines) > maxLines {
		lines = lines[:maxLines]
		truncatedMsg = fmt.Sprintf("\n\n... [truncated: showing %d of %d lines, use max_lines parameter to see more]", maxLines, totalLines)
	}

	// Add line numbers to each line
	maxLineNum := startLineNum + len(lines) - 1
	width := len(fmt.Sprintf("%d", maxLineNum))
	numbered := make([]string, len(lines))
	for i, line := range lines {
		numbered[i] = fmt.Sprintf("%*d\t%s", width, startLineNum+i, line)
	}

	result.Summary = strings.Join(numbered, "\n") + truncatedMsg
	return result
}

// executeInSandbox 在沙箱容器内读取文件，先检查文件大小避免大文件 cat OOM。
// 当文件超限且传入 offset/max_lines 时在沙箱侧使用 sed 分页拉取，返回 prePaginated=true。
func (t *ReadTool) executeInSandbox(ctx *ToolContext, filePath string, offset, maxLines int) (*ToolResult, bool, error) {
	sandboxBase := sandboxBaseDir(ctx)

	// 将用户输入的路径转换为容器内路径
	sandboxPath := filePath
	if !strings.HasPrefix(filePath, sandboxBase+"/") && filePath != sandboxBase && !strings.HasPrefix(filePath, "/") {
		// 相对路径：优先基于 CurrentDir（Cd 后的沙箱路径），否则 sandboxBase
		sandboxCWD := resolveSandboxCWD(ctx, sandboxBase)
		if sandboxCWD != "" {
			sandboxPath = path.Join(sandboxCWD, filePath)
		} else {
			sandboxPath = sandboxBase + "/" + filePath
		}
	} else if strings.HasPrefix(filePath, sandboxBase+"/") || filePath == sandboxBase {
		sandboxPath = filePath
	} else if strings.HasPrefix(filePath, "/") {
		if ctx.WorkspaceRoot != "" {
			rel, err := filepath.Rel(ctx.WorkspaceRoot, filePath)
			if err == nil && !strings.HasPrefix(rel, "..") {
				sandboxPath = sandboxBase + "/" + rel
			}
		}
	}

	// Pre-check file size via Sandbox.Stat to prevent OOM from `cat` on huge files.
	userID := ctx.OriginUserID
	if userID == "" {
		userID = ctx.SenderID
	}
	parentCtx := context.Background()
	if ctx != nil && ctx.Ctx != nil {
		parentCtx = ctx.Ctx
	}
	statCtx, statCancel := context.WithTimeout(parentCtx, ReadLocalTimeout)
	info, statErr := ctx.Sandbox.Stat(statCtx, sandboxPath, userID)
	statCancel()
	if statErr == nil && info != nil {
		if info.IsDir {
			return nil, false, fmt.Errorf("path is a directory: %s", filePath)
		}
		if VisionEnabled() && isImageFileExt(sandboxPath) && ctx.Sandbox != nil {
			readCtx, readCancel := SandboxCtx()
			data, rerr := ctx.Sandbox.ReadFile(readCtx, sandboxPath, userID)
			readCancel()
			if rerr == nil && sniffImageExt(data) != "" {
				res, perr := persistImageBytes(sandboxPath, data)
				return res, true, perr
			}
		}
		if info.Size > MaxReadFileSize {
			if offset <= 0 && maxLines <= 0 {
				return nil, false, fmt.Errorf("file too large (%d bytes, max %d bytes): %s — specify offset and max_lines to read a slice, or use Shell with head/tail", info.Size, MaxReadFileSize, sandboxPath)
			}
			startLine := offset
			if startLine <= 0 {
				startLine = 1
			}
			limit := maxLines
			if limit <= 0 {
				limit = 500
			}
			endLine := startLine + limit - 1
			cmd := fmt.Sprintf("sed -n '%d,%dp' '%s'", startLine, endLine, shellEscape(sandboxPath))
			output, err := RunInSandboxWithShellTimeout(ctx, cmd, ReadLocalTimeout)
			if err != nil {
				return nil, false, fmt.Errorf("failed to read file in sandbox: %w, output: %s", err, output)
			}
			if reason := detectBinary(output); reason != "" {
				return nil, false, binaryFileError(filePath, reason)
			}
			if output == "" {
				return NewResult(fmt.Sprintf("(offset %d exceeds file length — file has no content from this line)", startLine)), true, nil
			}
			lines := strings.Split(output, "\n")
			maxLineNum := startLine + len(lines) - 1
			width := len(fmt.Sprintf("%d", maxLineNum))
			numbered := make([]string, len(lines))
			for i, line := range lines {
				numbered[i] = fmt.Sprintf("%*d\t%s", width, startLine+i, line)
			}
			summary := strings.Join(numbered, "\n") + fmt.Sprintf("\n\n... [paginated from large file (%d bytes): lines %d-%d]", info.Size, startLine, maxLineNum)
			return NewResult(summary), true, nil
		}
	}

	// 在容器内执行 cat
	cmd := fmt.Sprintf("cat '%s'", shellEscape(sandboxPath))
	output, err := RunInSandboxWithShellTimeout(ctx, cmd, ReadLocalTimeout)
	if err != nil {
		return nil, false, fmt.Errorf("failed to read file in sandbox: %w, output: %s", err, output)
	}

	// Same binary gate as the local path: `cat` on an ELF/PNG returns raw bytes
	// whose NULs would otherwise poison the context and the PG write.
	if reason := detectBinary(output); reason != "" {
		return nil, false, binaryFileError(filePath, reason)
	}

	return NewResult(output), false, nil
}

// executeLocal 在本地读取文件
func (t *ReadTool) executeLocal(ctx *ToolContext, filePath string, maxLines, offset int) (*ToolResult, bool, error) {
	// Per-tool timeout: 10s for single file I/O
	parentCtx := context.Background()
	if ctx != nil && ctx.Ctx != nil {
		parentCtx = ctx.Ctx
	}
	readCtx, cancel := context.WithTimeout(parentCtx, ReadLocalTimeout)
	defer cancel()

	// Resolve same-origin web upload references (/api/files/download?key=uploads/...)
	// directly to their spilled local disk copy so Read works uniformly on uploads.
	if local, ok := LocalUploadRefPath(filePath); ok {
		filePath = local
	}

	// ResolveReadPath 内部已支持 CurrentDir 优先解析。
	// 若 CurrentDir 下文件不存在，fallthrough 到 WorkspaceRoot 解析——
	// 这使得 agent cd 到子目录后仍能读取 workspace root 下的文件。
	resolvedPath, err := ResolveReadPath(ctx, filePath)
	if err == nil {
		if _, statErr := os.Stat(resolvedPath); statErr != nil && ctx != nil && ctx.CurrentDir != "" && !filepath.IsAbs(filePath) {
			// CurrentDir 下找不到，尝试从 workspace root 解析
			root, rootErr := resolveScopedBase(ctx)
			if rootErr == nil {
				rootPath := filepath.Join(root, filePath)
				if fallback, fbErr := ResolveReadPath(ctx, rootPath); fbErr == nil {
					if _, fbStatErr := os.Stat(fallback); fbStatErr == nil {
						resolvedPath = fallback
						err = nil
					}
				}
			}
		}
	}
	if err != nil {
		return nil, false, err
	}

	// File size check to prevent OOM on large files
	info, err := os.Stat(resolvedPath)
	if err != nil {
		return nil, false, fmt.Errorf("failed to stat file: %w", err)
	}
	// Probe file magic bytes BEFORE the text size cap so images up to 20MB
	// and PDFs can be handled natively when vision is enabled.
	if f, ferr := os.Open(resolvedPath); ferr == nil {
		head := make([]byte, 512)
		n, _ := io.ReadFull(f, head)
		_ = f.Close()
		if ext := sniffImageExt(head[:n]); ext != "" {
			if VisionEnabled() {
				res, ierr := readImageLocal(resolvedPath, info.Size())
				return res, true, ierr
			}
			return imageReadHint(resolvedPath, ext, info.Size()), true, nil
		}
		if isPDFHeader(head[:n]) {
			res, perr := readPDFLocal(readCtx, resolvedPath, info.Size(), offset, maxLines)
			return res, true, perr
		}
	}

	if info.Size() > MaxReadFileSize {
		if offset <= 0 && maxLines <= 0 {
			return nil, false, fmt.Errorf("file too large (>%d bytes): %s — pass offset and max_lines to read a slice", MaxReadFileSize, resolvedPath)
		}
		res, streamErr := readLocalLargeSlice(resolvedPath, info.Size(), offset, maxLines)
		return res, true, streamErr
	}

	// Read file with context-aware cancellation.
	// os.Open + io.ReadAll allows closing the fd on context cancel,
	// which interrupts the blocking read (unlike os.ReadFile).
	type readResult struct {
		data []byte
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		f, err := os.Open(resolvedPath)
		if err != nil {
			ch <- readResult{nil, err}
			return
		}
		defer func() { _ = f.Close() }()
		data, err := io.ReadAll(f)
		ch <- readResult{data, err}
	}()

	// Check context BEFORE reading. This ensures a pre-cancelled context
	// (e.g. test with cancel() before Execute) always returns an error,
	// even if the file read would complete instantly. Without this check,
	// the select below randomly picks between readCtx.Done() and ch when
	// both are ready — causing a flaky test on fast CI runners.
	if readCtx.Err() != nil {
		return nil, false, fmt.Errorf("read timed out or cancelled: %w", readCtx.Err())
	}

	select {
	case <-readCtx.Done():
		// Context cancelled — the goroutine will leak if I/O is truly stuck
		// (NFS hang), but this is rare. The fd is closed by defer when the
		// goroutine eventually returns.
		return nil, false, fmt.Errorf("read timed out or cancelled: %w", readCtx.Err())
	case res := <-ch:
		if res.err != nil {
			return nil, false, fmt.Errorf("failed to read file: %w", res.err)
		}
		content := string(res.data)
		if reason := detectBinary(content); reason != "" {
			return nil, false, binaryFileError(resolvedPath, reason)
		}
		RecordFileRead(ctx, resolvedPath, res.data)
		return NewResult(content), false, nil
	}
}

func readLocalLargeSlice(resolvedPath string, fileSize int64, offset, maxLines int) (*ToolResult, error) {
	f, err := os.Open(resolvedPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open large file: %w", err)
	}
	defer func() { _ = f.Close() }()

	// Probe head for binary/image before streaming lines.
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	if ext := sniffImageExt(head[:n]); ext != "" {
		if VisionEnabled() {
			return readImageLocal(resolvedPath, fileSize)
		}
		return imageReadHint(resolvedPath, ext, fileSize), nil
	}
	if reason := detectBinary(string(head[:n])); reason != "" {
		return nil, binaryFileError(resolvedPath, reason)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("seek large file: %w", err)
	}

	startLine := offset
	if startLine <= 0 {
		startLine = 1
	}
	limit := maxLines
	if limit <= 0 {
		limit = 500
	}
	endLine := startLine + limit - 1

	reader := bufio.NewReaderSize(f, 64*1024)
	var collected []string
	lineNum := 0
	for {
		line, readErr := reader.ReadString('\n')
		if readErr != nil && readErr != io.EOF {
			return nil, fmt.Errorf("stream read large file: %w", readErr)
		}
		if line != "" || readErr != io.EOF {
			lineNum++
			if lineNum >= startLine && lineNum <= endLine {
				collected = append(collected, strings.TrimRight(line, "\r\n"))
			}
			if lineNum >= endLine {
				break
			}
		}
		if readErr == io.EOF {
			break
		}
	}
	if len(collected) == 0 {
		return NewResult(fmt.Sprintf("(offset %d exceeds file length — file has %d lines)", startLine, lineNum)), nil
	}
	maxLineNum := startLine + len(collected) - 1
	width := len(fmt.Sprintf("%d", maxLineNum))
	numbered := make([]string, len(collected))
	for i, l := range collected {
		numbered[i] = fmt.Sprintf("%*d\t%s", width, startLine+i, l)
	}
	summary := strings.Join(numbered, "\n") + fmt.Sprintf("\n\n... [paginated from large file (%d bytes): lines %d-%d]", fileSize, startLine, maxLineNum)
	return NewResult(summary), nil
}

// binaryProbeBytes is how much of a file Read inspects when deciding whether it
// is text. 8 KiB matches git's heuristic and keeps checking huge files cheap.
const binaryProbeBytes = 8192

// detectBinary reports why content looks like a binary blob instead of UTF-8
// text ("" means it looks like text). Both markers are evaluated on the first
// 8 KiB only, so a long text file is never rejected for a late stray byte:
//
//   - a NUL byte. NUL is valid UTF-8 (U+0000) but never appears in real text
//     files, and PostgreSQL's text type cannot store it at all — a tool result
//     carrying NUL used to abort the entire turn (SQLSTATE 22021).
//   - more than 25% of the probed bytes are not valid UTF-8: catches binary
//     payloads without NULs, and UTF-16/UTF-32 text (which Read cannot present
//     as readable text anyway). One torn byte in an otherwise textual log stays
//     under the threshold and is repaired by the text pipeline downstream.
func detectBinary(content string) string {
	probe := content
	if len(probe) > binaryProbeBytes {
		probe = probe[:binaryProbeBytes]
	}
	if i := strings.IndexByte(probe, 0); i >= 0 {
		return fmt.Sprintf("NUL byte at offset %d", i)
	}
	invalid := 0
	for i := 0; i < len(probe); {
		r, size := utf8.DecodeRuneInString(probe[i:])
		if r == utf8.RuneError && size == 1 {
			invalid++
			i++
			continue
		}
		i += size
	}
	if len(probe) > 0 && invalid*4 > len(probe) {
		return fmt.Sprintf("%d%% of the first %d bytes are not valid UTF-8", invalid*100/len(probe), len(probe))
	}
	return ""
}

// binaryFileError is the single wording for both the local and sandbox read
// paths — the model must learn the file is binary (or in another encoding) and
// how to inspect it instead of retrying Read or assuming the tool is broken.
func binaryFileError(path, reason string) error {
	return fmt.Errorf("binary or non-UTF-8 file (%s): %s — Read returns UTF-8 text only; use Shell (iconv / xxd / head -c / base64) to inspect or convert it", reason, path)
}

// isImageFileExt reports whether path ends in a common image file extension.
func isImageFileExt(p string) bool {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".tif", ".tiff":
		return true
	default:
		return false
	}
}

// isPDFHeader reports whether data starts with the PDF magic header (%PDF-).
func isPDFHeader(data []byte) bool {
	return bytes.HasPrefix(bytes.TrimLeft(data, " \t\r\n"), []byte("%PDF-"))
}

// readImageLocal loads a local image file directly into context via
// persistImageBytes (20MB cap and full decode validation).
func readImageLocal(resolvedPath string, fileSize int64) (*ToolResult, error) {
	if fileSize > viewImageMaxBytes {
		return &ToolResult{
			Summary: fmt.Sprintf("Error: image %s is %dMB — exceeds the 20MB source cap. Compress or downscale it first.", filepath.Base(resolvedPath), fileSize>>20),
			IsError: true,
		}, nil
	}
	data, err := os.ReadFile(resolvedPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read image file: %w", err)
	}
	return persistImageBytes(resolvedPath, data)
}

// readPDFLocal renders PDF pages to PNG and injects them as inline tool images
// when vision is enabled and a local rasterizer (pdftoppm, mutool, or PyMuPDF)
// is available. Falls back to an actionable English message otherwise.
func readPDFLocal(ctx context.Context, resolvedPath string, fileSize int64, offset, maxPages int) (*ToolResult, error) {
	sizeStr := fmt.Sprintf("%dKB", (fileSize+1023)>>10)
	if fileSize < 1024 {
		sizeStr = fmt.Sprintf("%dB", fileSize)
	}
	if !VisionEnabled() {
		return NewResult(fmt.Sprintf(
			"PDF file: %s (%s). Vision input is disabled — extract text or render pages via Shell (pdftotext / python pypdf / pymupdf).",
			resolvedPath, sizeStr)), nil
	}

	startPage := offset
	if startPage <= 0 {
		startPage = 1
	}
	pageCount := maxPages
	if pageCount <= 0 {
		pageCount = 5
	}
	if pageCount > 10 {
		pageCount = 10
	}
	endPage := startPage + pageCount - 1

	tmpDir, err := os.MkdirTemp("", "xbot-pdf-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir for pdf render: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	renderCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	renderedPaths, rasterErr := renderPDFPagesToPNG(renderCtx, resolvedPath, tmpDir, startPage, endPage)
	if rasterErr != nil || len(renderedPaths) == 0 {
		return NewResult(fmt.Sprintf(
			"PDF file: %s (%s). No local PDF rasterizer (pdftoppm / mutool / PyMuPDF) succeeded (%v). "+
				"Render pages to PNG via Shell (e.g. `pip install pymupdf` or `pdftoppm -png -r 150`) and inspect them with Read.",
			resolvedPath, sizeStr, rasterErr)), nil
	}

	var images []ImageInjection
	var labels []string
	baseName := filepath.Base(resolvedPath)
	for i, pngPath := range renderedPaths {
		data, rerr := os.ReadFile(pngPath)
		if rerr != nil {
			continue
		}
		pageLabel := fmt.Sprintf("%s#page=%d.png", baseName, startPage+i)
		res, perr := persistImageBytes(pageLabel, data)
		if perr != nil || res == nil || res.IsError || len(res.Images) == 0 {
			continue
		}
		images = append(images, res.Images...)
		labels = append(labels, fmt.Sprintf("page %d", startPage+i))
	}
	if len(images) == 0 {
		return NewResult(fmt.Sprintf(
			"PDF file: %s (%s). Rendered pages could not be decoded — use Shell + pymupdf/pdftoppm to render and inspect PNGs.",
			resolvedPath, sizeStr)), nil
	}
	return &ToolResult{
		Summary: fmt.Sprintf("PDF rendered (%s, %s): %d page(s) loaded (%s).",
			baseName, sizeStr, len(images), strings.Join(labels, ", ")),
		Images: images,
	}, nil
}

func renderPDFPagesToPNG(ctx context.Context, pdfPath, outDir string, startPage, endPage int) ([]string, error) {
	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		prefix := filepath.Join(outDir, "page")
		cmd := exec.CommandContext(ctx, pdftoppm,
			"-png", "-r", "150",
			"-f", strconv.Itoa(startPage),
			"-l", strconv.Itoa(endPage),
			pdfPath, prefix)
		if out, rerr := cmd.CombinedOutput(); rerr == nil {
			matches, _ := filepath.Glob(filepath.Join(outDir, "page-*.png"))
			sort.Strings(matches)
			if len(matches) > 0 {
				return matches, nil
			}
		} else if len(out) > 0 {
			_ = out
		}
	}
	if mutool, err := exec.LookPath("mutool"); err == nil {
		outPattern := filepath.Join(outDir, "page-%03d.png")
		pageRange := fmt.Sprintf("%d-%d", startPage, endPage)
		cmd := exec.CommandContext(ctx, mutool, "draw", "-r", "150", "-o", outPattern, pdfPath, pageRange)
		if _, rerr := cmd.CombinedOutput(); rerr == nil {
			matches, _ := filepath.Glob(filepath.Join(outDir, "page-*.png"))
			sort.Strings(matches)
			if len(matches) > 0 {
				return matches, nil
			}
		}
	}
	if py, err := exec.LookPath("python3"); err == nil {
		script := "import sys, fitz; doc=fitz.open(sys.argv[1]); s=max(0,int(sys.argv[3])-1); e=min(len(doc),int(sys.argv[4])); " +
			"[doc[i].get_pixmap(dpi=150).save(f'{sys.argv[2]}/page-{i+1:03d}.png') for i in range(s,e)]"
		cmd := exec.CommandContext(ctx, py, "-c", script, pdfPath, outDir, strconv.Itoa(startPage), strconv.Itoa(endPage))
		if _, rerr := cmd.CombinedOutput(); rerr == nil {
			matches, _ := filepath.Glob(filepath.Join(outDir, "page-*.png"))
			sort.Strings(matches)
			if len(matches) > 0 {
				return matches, nil
			}
		}
	}
	return nil, fmt.Errorf("no rasterizer available")
}

// imageReadHint returns a fallback hint when Read encounters an image with vision disabled.
func imageReadHint(path, ext string, size int64) *ToolResult {
	var sizeStr string
	if size < 1024 {
		sizeStr = fmt.Sprintf("%dB", size)
	} else {
		sizeStr = fmt.Sprintf("%dKB", (size+1023)>>10)
	}
	if VisionEnabled() {
		return NewResult(fmt.Sprintf(
			"%s is an image file (%s, %s). Call Read({\"path\": %q}) to inspect it visually.",
			path, ext, sizeStr, path))
	}
	return NewResult(fmt.Sprintf(
		"%s is an image file (%s, %s), but vision input is currently disabled. "+
			"Either enable vision (config.json vision.enabled=true or XBOT_VISION=1) or inspect it programmatically via Shell (PIL/cv2/tesseract).",
		path, ext, sizeStr))
}
