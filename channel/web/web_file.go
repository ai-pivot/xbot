// xbot Web Channel - File upload handlers

package web

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"xbot/config"
	"xbot/llm"
	log "xbot/logger"

	"github.com/google/uuid"
)

var (
	// maxUploadFileSize caps streamed uploads at 200MB (overridable in unit tests).
	maxUploadFileSize int64 = 200 << 20
)

// handleFileUpload handles POST /api/files/upload
// isActiveWebContentType reports whether contentType (ignoring parameters)
// can execute scripts in a browser if served inline on the same origin.
func isActiveWebContentType(contentType string) bool {
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	switch mediaType {
	case "text/html", "application/xhtml+xml", "image/svg+xml":
		return true
	default:
		return false
	}
}

// setInlineContentSecurityHeaders enforces nosniff and, for active web content
// types (HTML/XHTML/SVG), adds Content-Security-Policy: sandbox so browsers can
// still preview the file without executing same-origin scripts.
func setInlineContentSecurityHeaders(w http.ResponseWriter, contentType string) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if isActiveWebContentType(contentType) {
		w.Header().Set("Content-Security-Policy", "sandbox")
	}
}

func (wc *WebChannel) handleFileUpload(w http.ResponseWriter, r *http.Request) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	limit := maxUploadFileSize
	r.Body = http.MaxBytesReader(w, r.Body, limit+64*1024)

	mr, err := r.MultipartReader()
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			jsonErrorResponse(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("file too large (max %dMB)", limit>>20))
			return
		}
		jsonErrorResponse(w, http.StatusBadRequest, "invalid multipart form")
		return
	}

	var (
		filename   string
		headerMIME string
		tmpFile    *os.File
		tmpPath    string
		size       int64
		shaHex     string
		foundFile  bool
	)
	defer func() {
		if tmpFile != nil {
			_ = tmpFile.Close()
		}
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	for {
		part, perr := mr.NextPart()
		if errors.Is(perr, io.EOF) {
			break
		}
		if perr != nil {
			var maxErr *http.MaxBytesError
			if errors.As(perr, &maxErr) {
				jsonErrorResponse(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("file too large (max %dMB)", limit>>20))
				return
			}
			jsonErrorResponse(w, http.StatusBadRequest, "malformed multipart stream")
			return
		}
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}
		foundFile = true
		filename = part.FileName()
		headerMIME = part.Header.Get("Content-Type")

		var createErr error
		if home := config.XbotHome(); home != "" {
			tmpDir := filepath.Join(LocalUploadRoot(home), ".tmp")
			if mkErr := os.MkdirAll(tmpDir, 0o700); mkErr == nil {
				tmpFile, createErr = os.CreateTemp(tmpDir, "upload-*")
			}
		}
		if tmpFile == nil {
			tmpFile, createErr = os.CreateTemp("", "xbot-upload-*")
		}
		if createErr != nil {
			_ = part.Close()
			jsonErrorResponse(w, http.StatusInternalServerError, "failed to allocate temp file")
			return
		}
		tmpPath = tmpFile.Name()

		hasher := sha256.New()
		limited := io.LimitReader(part, limit+1)
		buf := make([]byte, 64*1024)
		written, copyErr := io.CopyBuffer(tmpFile, io.TeeReader(limited, hasher), buf)
		_ = part.Close()
		if copyErr != nil {
			var maxErr *http.MaxBytesError
			if errors.As(copyErr, &maxErr) {
				jsonErrorResponse(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("file too large (max %dMB)", limit>>20))
				return
			}
			jsonErrorResponse(w, http.StatusInternalServerError, "failed to read file")
			return
		}
		if written > limit {
			jsonErrorResponse(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("file too large (max %dMB)", limit>>20))
			return
		}
		size = written
		shaHex = hex.EncodeToString(hasher.Sum(nil))
		break
	}

	if !foundFile || tmpFile == nil {
		jsonErrorResponse(w, http.StatusBadRequest, "missing file field")
		return
	}

	ext := strings.ToLower(filepath.Ext(filename))
	_, _ = tmpFile.Seek(0, io.SeekStart)
	var head [512]byte
	headN, _ := io.ReadFull(tmpFile, head[:])
	_, _ = tmpFile.Seek(0, io.SeekStart)

	meta := llm.SniffMediaMetadata(tmpFile, filename, headerMIME)
	_, _ = tmpFile.Seek(0, io.SeekStart)

	mimeType := meta.MIMEType
	if mimeType == "" || mimeType == "application/octet-stream" {
		if byExt := mime.TypeByExtension(ext); byExt != "" {
			mimeType = byExt
		} else {
			mimeType = http.DetectContentType(head[:headN])
		}
	}

	// Non-blocking observability (CR security note, PR #345): uploads are
	// type-unrestricted BY DESIGN (user requirement 2026-09-05 — never
	// reintroduce a whitelist/blacklist). Flag executable/web content types
	// in the log stream for downstream security auditing — a log line only,
	// NEVER a gate. Download-side mitigation: OSS URLs force
	// Content-Disposition: attachment (oss.go GetDownloadURL attname).
	if isExecutableLikeUpload(ext, mimeType) {
		log.WithFields(log.Fields{
			"filename":  filename,
			"mime_type": mimeType,
			"size":      size,
		}).Info("Accepted executable-like upload (unrestricted by design; forced attachment download on serve)")
	}

	// 存储后端（2026-09-16 用户要求："默认 storage 应该是本地 static server，不要默认没有"）：
	//   · 未配置云 OSS（provider 为 nil）或显式 `oss.provider == "local"` ⇒ **本地 static**：
	//     写到 <xbotHome>/uploads/<key>，由同源 /api/files/download 读盘返回（免配置即可用）。
	//   · 配置了 qiniu/s3 ⇒ 走云（云端是 source of truth，本地另留一份 spill 供模型拿真实路径）。
	// 安全语义两侧一致：默认强制 attachment，只有 ?inline=1 才内联（云侧靠 attname 参数）。
	if wc.ossProvider == nil || wc.ossProvider.Name() == "local" {
		wc.handleLocalUploadFile(w, r, filename, ext, tmpFile, &tmpPath, size, mimeType, shaHex, meta)
		return
	}

	wc.handleCloudUploadFile(w, r, filename, ext, tmpFile, &tmpPath, size, mimeType, shaHex, meta)
}

// isExecutableLikeUpload reports whether the uploaded file is executable- or
// web-content-like — used ONLY for a non-blocking observability log (audit
// trail), never as a gate. Uploads stay type-unrestricted by design.
func isExecutableLikeUpload(ext, mimeType string) bool {
	switch mimeType {
	case "text/html", "application/xhtml+xml", "application/x-httpd-php",
		"application/javascript", "text/javascript", "application/x-sh",
		"application/x-msdownload", "application/x-dosexec", "application/x-sharedlib":
		return true
	}
	switch ext {
	case ".exe", ".msi", ".bat", ".cmd", ".com", ".scr", ".ps1",
		".sh", ".bash", ".zsh", ".fish", ".ksh",
		".php", ".jsp", ".asp", ".aspx",
		".html", ".htm", ".xhtml", ".svg", ".xml",
		".so", ".dylib", ".dll", ".app", ".deb", ".rpm", ".apk", ".jar":
		return true
	}
	return false
}

// handleFileDownload handles GET /api/files/download?key=<upload_key>&inline=1
// — resolves the OSS signed URL and 302-redirects. Two modes:
//   - default: attachment download (GetDownloadURL — qiniu attname forces
//     Content-Disposition: attachment, the CR security mitigation)
//   - ?inline=1: inline rendering (GetViewURL — no attname) for composer
//     <img> src (pasted images render inline in the tiptap editor).
//
// Same-origin + cookie auth: the URL is embedded in composer markdown
// ([name](/api/files/download?key=...)) — works in editor rendering AND in
// rendered chat history; the agent receives the semantic payload separately
// via the attachments upload_key array.
func (wc *WebChannel) handleFileDownload(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	if key == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "key is required")
		return
	}
	// Only upload-issued or agent-published keys are addressable
	// (uploads/<uid>/<uuid><ext> or agent/<uuid>/<name>) —
	// blocks arbitrary object probing of the OSS bucket.
	if (!strings.HasPrefix(key, "uploads/") && !strings.HasPrefix(key, "agent/")) || strings.Contains(key, "..") {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid key")
		return
	}
	// 默认本地 static（见 handleFileUpload 的说明）：同源读盘返回字节，不再 302 到签名 URL。
	if wc.ossProvider == nil || wc.ossProvider.Name() == "local" {
		wc.serveLocalFile(w, r, key)
		return
	}
	var (
		target string
		err    error
	)
	if r.URL.Query().Get("inline") == "1" {
		target, err = wc.ossProvider.GetViewURL(key)
	} else {
		target, err = wc.ossProvider.GetDownloadURL(key)
	}
	if err != nil {
		log.WithError(err).WithField("key", key).Warn("File download URL resolve failed")
		jsonErrorResponse(w, http.StatusInternalServerError, "failed to resolve download URL")
		return
	}
	log.WithFields(log.Fields{
		"key":    key,
		"inline": r.URL.Query().Get("inline") == "1",
	}).Debug("File download redirect")
	http.Redirect(w, r, target, http.StatusFound)
}

func moveUploadTempFile(tmpFile *os.File, tmpPath *string, dstPath string) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return err
	}
	if tmpPath != nil && *tmpPath != "" {
		_ = os.Chmod(*tmpPath, 0o600)
		_ = tmpFile.Close()
		if err := os.Rename(*tmpPath, dstPath); err == nil {
			*tmpPath = ""
			return nil
		}
		// Cross-device fallback: copy contents then unlink source.
		src, err := os.Open(*tmpPath)
		if err != nil {
			return err
		}
		defer func() { _ = src.Close() }()
		dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		if _, err := io.CopyBuffer(dst, src, make([]byte, 64*1024)); err != nil {
			_ = dst.Close()
			return err
		}
		return dst.Close()
	}
	return fmt.Errorf("temp file missing")
}

func buildUploadJSONResponse(key, filename string, size int64, mimeType, shaHex string, meta llm.MediaMetadata) map[string]any {
	resp := map[string]any{
		"upload_key": key,
		"key":        key,
		"name":       filename,
		"size":       size,
		"mime":       mimeType,
		"url":        "/api/files/download?key=" + url.QueryEscape(key) + "&inline=1",
		"sha256":     shaHex,
		"kind":       meta.Kind,
	}
	if meta.DurationSec > 0 {
		resp["duration_sec"] = meta.DurationSec
	}
	if meta.Summary != "" {
		resp["meta"] = meta.Summary
	}
	return resp
}

// handleCloudUploadFile uploads a file to cloud OSS (e.g., Qiniu) and returns the upload metadata.
func (wc *WebChannel) handleCloudUploadFile(w http.ResponseWriter, r *http.Request, filename, ext string, tmpFile *os.File, tmpPath *string, size int64, mimeType, shaHex string, meta llm.MediaMetadata) {
	userID := "anonymous"
	if si := wc.validateSession(r); si != nil {
		userID = fmt.Sprintf("%d", si.userID)
	}

	key := fmt.Sprintf("uploads/%s/%s%s", userID, uuid.New().String(), ext)

	_, _ = tmpFile.Seek(0, io.SeekStart)
	data, err := io.ReadAll(tmpFile)
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, "failed to read uploaded file")
		return
	}
	if err := wc.ossProvider.Upload(key, data); err != nil {
		log.WithError(err).WithFields(log.Fields{
			"key":      key,
			"filename": filename,
		}).Error("Failed to upload file to cloud OSS")
		jsonErrorResponse(w, http.StatusInternalServerError, "failed to upload to cloud storage")
		return
	}

	// Spill a local copy so the model can be handed a REAL path (see
	// webImageResolver.LocalPath). Best-effort: a failure here must not fail the upload.
	if home := config.XbotHome(); home != "" {
		uploadRoot := LocalUploadRoot(home)
		localPath := filepath.Join(uploadRoot, key)
		if err := moveUploadTempFile(tmpFile, tmpPath, localPath); err != nil {
			log.WithError(err).WithField("path", localPath).Warn("Failed to spill local copy of upload")
		} else {
			pruneLocalUploads(uploadRoot, maxLocalUploads)
		}
	}

	log.WithFields(log.Fields{
		"key":      key,
		"filename": filename,
		"size":     size,
		"kind":     meta.Kind,
		"provider": wc.ossProvider.Name(),
	}).Info("File uploaded to cloud OSS")

	writeJSON(w, http.StatusOK, buildUploadJSONResponse(key, filename, size, mimeType, shaHex, meta))
}

// handleLocalUploadFile stores a streamed upload on LOCAL disk — the DEFAULT storage backend.
func (wc *WebChannel) handleLocalUploadFile(w http.ResponseWriter, r *http.Request, filename, ext string, tmpFile *os.File, tmpPath *string, size int64, mimeType, shaHex string, meta llm.MediaMetadata) {
	home := config.XbotHome()
	if home == "" {
		jsonErrorResponse(w, http.StatusInternalServerError, "xbot home not resolved")
		return
	}
	userID := "anonymous"
	if si := wc.validateSession(r); si != nil {
		userID = fmt.Sprintf("%d", si.userID)
	}
	key := fmt.Sprintf("uploads/%s/%s%s", userID, uuid.New().String(), ext)
	root := LocalUploadRoot(home)
	localPath := filepath.Join(root, key)
	if err := moveUploadTempFile(tmpFile, tmpPath, localPath); err != nil {
		log.WithError(err).WithField("path", localPath).Error("Failed to store local upload")
		jsonErrorResponse(w, http.StatusInternalServerError, "failed to store upload")
		return
	}
	pruneLocalUploads(root, maxLocalUploads)
	log.WithFields(log.Fields{
		"key": key, "filename": filename, "size": size, "kind": meta.Kind, "provider": "local",
	}).Info("File uploaded to local storage")
	writeJSON(w, http.StatusOK, buildUploadJSONResponse(key, filename, size, mimeType, shaHex, meta))
}

// serveLocalFile serves an upload straight from local disk with native Range / 206 Partial Content support.
func (wc *WebChannel) serveLocalFile(w http.ResponseWriter, r *http.Request, key string) {
	home := config.XbotHome()
	if home == "" {
		jsonErrorResponse(w, http.StatusInternalServerError, "xbot home not resolved")
		return
	}
	localPath := filepath.Join(LocalUploadRoot(home), key)
	f, err := os.Open(localPath)
	if err != nil {
		jsonErrorResponse(w, http.StatusNotFound, "file not found")
		return
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || info.IsDir() {
		jsonErrorResponse(w, http.StatusNotFound, "file not found")
		return
	}

	ext := strings.ToLower(filepath.Ext(localPath))
	mimeType := llm.CanonicalMediaMIME(ext, "")
	if mimeType == "" || mimeType == "application/octet-stream" {
		if byExt := mime.TypeByExtension(ext); byExt != "" {
			mimeType = byExt
		} else {
			var head [512]byte
			n, _ := io.ReadFull(f, head[:])
			mimeType = http.DetectContentType(head[:n])
			_, _ = f.Seek(0, io.SeekStart)
		}
	}

	inline := r.URL.Query().Get("inline") == "1"
	if inline {
		w.Header().Set("Content-Disposition", "inline")
		setInlineContentSecurityHeaders(w, mimeType)
	} else {
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(localPath)))
		w.Header().Set("X-Content-Type-Options", "nosniff")
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Cache-Control", "private, max-age=60")
	http.ServeContent(w, r, filepath.Base(localPath), info.ModTime(), f)
}

// maxLocalUploads bounds the spill-to-disk directory. These copies are a CACHE
// (they exist so the model can be handed a real path) — OSS stays the source of
// truth — and without a cap the directory would grow without bound.
const maxLocalUploads = 500

// pruneLocalUploads keeps the newest `keep` files under root (recursively) and
// removes older ones. Best-effort: the upload has already succeeded, so nothing
// here is surfaced to the caller.
func pruneLocalUploads(root string, keep int) {
	type entry struct {
		path string
		mod  time.Time
	}
	var files []entry
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			files = append(files, entry{path: p, mod: info.ModTime()})
		}
		return nil
	})
	if len(files) <= keep {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	removed := 0
	for _, f := range files[:len(files)-keep] {
		if err := os.Remove(f.path); err == nil {
			removed++
		}
	}
	// 观测：全静默时「根目录不可读 → 永远剪不掉 → 无界增长」将无从发现。
	log.WithFields(log.Fields{"root": root, "kept": keep, "removed": removed, "seen": len(files)}).
		Debug("Pruned local upload spills")
}

// LocalUploadRoot is the single definition of the local spill root
// (<xbotHome>/uploads). serverapp's image resolver must derive the same path —
// see webImageResolver.LocalPath — so the two sides cannot drift apart and
// silently stop mapping uploads to real files.
func LocalUploadRoot(xbotHome string) string {
	return filepath.Join(xbotHome, "uploads")
}
