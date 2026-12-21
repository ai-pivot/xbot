package serverapp

// webImageResolver — the llm.ImageResolver implementation for the server.
//
// Materializes stable image references into data: URLs (base64 inline) at
// LLM-request-build time. Reference kinds:
//
//   - "data:..."                        → returned as-is (already inline)
//   - "viewimg://<uuid>"                → ~/.xbot/view_images/<uuid> (view_image tool)
//   - "/api/files/download?key=..."     → OSS provider (GetViewURL + HTTP GET)
//   - "http(s)://..."                   → direct HTTP GET (signed OSS URLs etc.)
//
// Every non-data image goes through processImage before inlining:
//   - max edge 2048px (Lanczos-ish scale-down; detail beyond that is wasted
//     token cost per OpenAI/Anthropic guidance)
//   - max 4MB after processing (jpeg q85 → q70 progressive squeeze)
//   - bmp/tiff → png; png with alpha stays png (transparency preserved);
//     png without alpha may re-encode to jpeg when over budget
//   - gif passes through untouched (animated, APIs support it)
//   - unknown formats (heic/avif …) pass through as-is — decode is unsupported,
//     the API either accepts or the request degrades via the caller's
//     placeholder path.
//
// Results are cached in an LRU (32 entries / 128MB) — the same reference is
// re-resolved on EVERY LLM request (agent loop iterations re-send history),
// so the cache absorbs the repeat downloads.

import (
	"bytes"
	"container/list"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	"golang.org/x/image/tiff"
	"golang.org/x/image/webp"

	"xbot/channel/web"
	"xbot/llm"
	log "xbot/logger"
	"xbot/storage/common"
)

const (
	// maxImageEdgePx caps the longest image side before sending to the API.
	// 2048px preserves crisp UI text, pixel-level layout details, and fine
	// sheet-music / CAD notation without excessive downscale blur.
	maxImageEdgePx = 2048
	// maxImageBytes caps the processed inline size (base64 inflates by 4/3 —
	// 4MB raw ≈ 5.3MB data URL; OpenAI hard limit 20MB, Anthropic 5MB).
	maxImageBytes = 4 << 20
	// HTTP fetch limits for reference resolution.
	resolveHTTPTimeout = 30 * time.Second
	resolveMaxBody     = 200 << 20 // 200MB download cap (supports large video/audio/pdf before Files API)
	// Local file read limit to prevent OOM when reading unexpectedly huge files.
	maxLocalFileReadBytes = 200 << 20 // 200MB
	// LRU budget (large enough for multi-turn visual sessions with 100+ images).
	imageCacheMaxEntries = 256
	imageCacheMaxBytes   = 512 << 20 // 512MB
)

// viewimgIDRe constrains viewimg ids to filesystem-safe characters. The id is
// joined into a filesystem path, so traversal ("../", separators) must be
// structurally impossible. The OPTIONAL trailing extension is required in
// practice: the view_image tool and the Feishu inbound path store files as
// <uuid>.<ext> and reference them as /api/files/viewimg/<uuid>.<ext>. (The web
// endpoint's viewimgIDPattern carries the same extension; the two MUST agree —
// a dot-rejecting regex here silently broke every image reference.)
var viewimgIDRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}(\.[a-zA-Z0-9]{1,8})?$`)

// webImageResolver implements llm.ImageResolver.
type webImageResolver struct {
	provider web.OSSProvider // may be nil (no OSS configured — key refs fail)
	viewDir  string          // ~/.xbot/view_images
	// uploadDir is <xbotHome>/uploads — where handleCloudUpload spills a local
	// copy of every web upload so the model can be told a REAL path.
	uploadDir string
	// workspaceRoots whitelist file:// references (absolute local paths, e.g.
	// CLI messages embedding workspace screenshots). Empty = file:// always
	// fails to resolve (degrades to a placeholder, never blocks the request).
	workspaceRoots []string
	http           *http.Client
	uploadHTTP     *http.Client
	cache          *imageLRU
	fileStore      common.LLMFileStore
	filesCircuit   sync.Map // "provider|subID" -> true when provider relay rejects Files API
}

// NewImageResolver builds the shared resolver. provider may be nil (web
// uploads without OSS are rejected anyway — key refs degrade with a clear
// error); viewimg files live under <xbotHome>/view_images; workspaceRoot
// whitelists file:// references (local-mode CLI messages may embed absolute
// image paths from the agent's own workspace).
func NewImageResolver(provider web.OSSProvider, xbotHome string, workspaceRoots ...string) *webImageResolver {
	dir := filepath.Join(xbotHome, "view_images")
	uploadDir := filepath.Join(xbotHome, "uploads")
	roots := make([]string, 0, len(workspaceRoots)+1)
	for _, r := range workspaceRoots {
		if r != "" {
			if abs, err := filepath.Abs(r); err == nil {
				roots = append(roots, abs)
			}
		}
	}
	return &webImageResolver{
		provider:       provider,
		uploadDir:      uploadDir,
		viewDir:        dir,
		workspaceRoots: roots,
		http: &http.Client{
			Timeout: resolveHTTPTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return fmt.Errorf("too many redirects")
				}
				return validateImageHTTPURL(req.URL)
			},
		},
		uploadHTTP: &http.Client{
			Timeout: 120 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return fmt.Errorf("too many redirects")
				}
				return validateImageHTTPURL(req.URL)
			},
		},
		cache: newImageLRU(imageCacheMaxEntries, imageCacheMaxBytes),
	}
}

// SetFileStore attaches the persistent Provider Files API handle cache.
func (r *webImageResolver) SetFileStore(store common.LLMFileStore) {
	if r != nil {
		r.fileStore = store
	}
}

// ViewImagesDir returns the directory view_image tool results are stored in.
// Exported for the view_image tool (Phase 5) to write into.
func ViewImagesDir(xbotHome string) string {
	return filepath.Join(xbotHome, "view_images")
}

// imageResolverSingleton is set once at server boot (registerChannels) and
// consumed by the LLM factory when building clients (Phase 6 wiring). Read
// via GetImageResolver().
var (
	imageResolverMu        sync.RWMutex
	imageResolverSingleton llm.ImageResolver
)

// SetImageResolver registers the process-wide image resolver. Called once the
// OSS provider is created (web channel init). nil clears it.
func SetImageResolver(r llm.ImageResolver) {
	imageResolverMu.Lock()
	imageResolverSingleton = r
	imageResolverMu.Unlock()
}

// GetImageResolver returns the process-wide resolver (nil when the server has
// none wired — local/test runs; callers degrade images to placeholders).
func GetImageResolver() llm.ImageResolver {
	imageResolverMu.RLock()
	defer imageResolverMu.RUnlock()
	return imageResolverSingleton
}

// LocalPath maps a reference to a REAL file on this machine so the model can
// act on it directly (open / ps / read) instead of guessing where the picture
// lives. Returns ("", false) when the ref has no local counterpart — a remote
// http URL, or an upload that never got spilled to disk.
//
// This is the actionable half of the fix for "asked to `ps` a pasted image, the
// model scans the filesystem": the image part carries pixels only, so the
// caption needs a path it can use.
//
// Existence is deliberately NOT checked (all branches behave identically): the
// spill directory is a bounded cache and viewimg files can be evicted, so a path
// may disappear before the model uses it. The caption always carries the ref as
// well, so a stale path degrades rather than failing.
func (r *webImageResolver) LocalPath(ref string) (string, bool) {
	switch {
	case strings.HasPrefix(ref, "viewimg://"):
		id := strings.TrimPrefix(ref, "viewimg://")
		if !viewimgIDRe.MatchString(id) {
			return "", false
		}
		return filepath.Join(r.viewDir, id), true
	case strings.HasPrefix(ref, "/api/files/viewimg/"):
		id := strings.TrimPrefix(ref, "/api/files/viewimg/")
		if !viewimgIDRe.MatchString(id) {
			return "", false
		}
		return filepath.Join(r.viewDir, id), true
	case strings.HasPrefix(ref, "/api/files/download"):
		u, err := url.Parse(ref)
		if err != nil {
			return "", false
		}
		key := u.Query().Get("key")
		if key == "" || !strings.HasPrefix(key, "uploads/") || strings.Contains(key, "..") {
			return "", false
		}
		// Mirror of the spill-to-disk copy written by handleCloudUpload.
		if r.uploadDir == "" {
			return "", false
		}
		return filepath.Join(r.uploadDir, key), true
	case strings.HasPrefix(ref, "file://"):
		return r.resolveFileRef(ref)
	case filepath.IsAbs(ref):
		if r.uploadDir != "" && isUnderAnyRoot(ref, r.uploadDir) {
			return filepath.Clean(ref), true
		}
	}
	return "", false
}

// ResolveImage implements llm.ImageResolver. Errors degrade to text
// placeholders in the LLM layer — never fail the request here.
func (r *webImageResolver) ResolveImage(ctx context.Context, ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("empty image reference")
	}
	// Already inline — no cache, no processing (caller materialized it).
	if strings.HasPrefix(ref, "data:") {
		return ref, nil
	}
	if cached, ok := r.cache.get(ref); ok {
		return cached, nil
	}
	dataURL, err := r.fetch(ctx, ref)
	if err != nil {
		return "", err
	}
	r.cache.put(ref, dataURL)
	return dataURL, nil
}

// fetch resolves one reference into a (possibly processed) data: URL.
func (r *webImageResolver) fetch(ctx context.Context, ref string) (string, error) {
	raw, mime, err := r.load(ctx, ref)
	if err != nil {
		return "", err
	}
	processed, mime, changed, perr := processImage(raw, mime)
	if perr != nil {
		log.Ctx(ctx).WithError(perr).WithField("ref", truncRef(ref)).Warn("image preprocess failed — passing original through")
		processed, changed = raw, false
	}
	if len(processed) > maxImageBytes {
		return "", fmt.Errorf("image too large after preprocessing (%d bytes, budget %d)", len(processed), maxImageBytes)
	}
	if changed {
		log.Ctx(ctx).WithFields(log.Fields{
			"ref":         truncRef(ref),
			"orig_bytes":  len(raw),
			"final_bytes": len(processed),
			"mime":        mime,
		}).Debug("image preprocessed for vision request")
	}
	return fmt.Sprintf("data:%s;base64,%s", mime, base64.StdEncoding.EncodeToString(processed)), nil
}

// load fetches the raw bytes for a reference (no processing).
func (r *webImageResolver) load(ctx context.Context, ref string) ([]byte, string, error) {
	// viewimg://<uuid>.<ext> — local view_images dir (view_image tool writes here).
	// Accepts the bare id form (uuid or uuid.ext — both match the id charset).
	if strings.HasPrefix(ref, "viewimg://") {
		id := strings.TrimPrefix(ref, "viewimg://")
		if !viewimgIDRe.MatchString(id) {
			return nil, "", fmt.Errorf("invalid viewimg id")
		}
		path := filepath.Join(r.viewDir, id)
		if !isUnderAnyRoot(path, r.viewDir) {
			return nil, "", fmt.Errorf("viewimg path outside viewDir")
		}
		data, err := readFileWithLimit(path, maxLocalFileReadBytes)
		if err != nil {
			return nil, "", fmt.Errorf("viewimg read: %w", err)
		}
		return data, detectImageMIME(data), nil
	}

	// /api/files/viewimg/<uuid>.<ext> — the canonical relative reference the
	// view_image tool injects (browser-renderable URL + resolver-readable in
	// one form). Same file, same validation as viewimg://.
	if strings.HasPrefix(ref, "/api/files/viewimg/") {
		id := strings.TrimPrefix(ref, "/api/files/viewimg/")
		if !viewimgIDRe.MatchString(id) {
			return nil, "", fmt.Errorf("invalid viewimg id")
		}
		path := filepath.Join(r.viewDir, id)
		if !isUnderAnyRoot(path, r.viewDir) {
			return nil, "", fmt.Errorf("viewimg path outside viewDir")
		}
		data, err := readFileWithLimit(path, maxLocalFileReadBytes)
		if err != nil {
			return nil, "", fmt.Errorf("viewimg read: %w", err)
		}
		return data, detectImageMIME(data), nil
	}

	// /api/files/download?key=<encoded> — the canonical web upload reference.
	if strings.HasPrefix(ref, "/api/files/download") {
		u, err := url.Parse(ref)
		if err != nil {
			return nil, "", fmt.Errorf("parse download ref: %w", err)
		}
		key := u.Query().Get("key")
		if key == "" {
			return nil, "", fmt.Errorf("download ref has no key")
		}
		// Same key-validation as the HTTP handler (web_file.go) — only
		// upload-issued keys are addressable, no ".." probing.
		if !strings.HasPrefix(key, "uploads/") || strings.Contains(key, "..") {
			return nil, "", fmt.Errorf("invalid upload key")
		}
		if r.provider == nil || r.provider.Name() == "local" {
			// 默认本地 static（2026-09-16 用户要求）：上传落在 <xbotHome>/uploads/<key>，
			// 这里直接读盘 —— 与 web 侧 handleLocalUpload/serveLocalFile 同一根目录
			// （web.LocalUploadRoot ≡ r.uploadDir），两侧不会漂移。
			abs := filepath.Join(r.uploadDir, filepath.FromSlash(key))
			if !isUnderAnyRoot(abs, r.uploadDir) {
				return nil, "", fmt.Errorf("upload path outside uploadDir")
			}
			data, rerr := readFileWithLimit(abs, maxLocalFileReadBytes)
			if rerr != nil {
				return nil, "", fmt.Errorf("read local upload: %w", rerr)
			}
			return data, detectImageMIME(data), nil
		}
		viewURL, err := r.provider.GetViewURL(key)
		if err != nil {
			return nil, "", fmt.Errorf("oss view url: %w", err)
		}
		return r.httpGet(ctx, viewURL)
	}

	// file:///path/to/img.png — absolute local path (CLI/local-mode messages
	// may embed workspace images). Whitelisted to the resolver's workspace
	// roots + view_images dir; anything else fails (→ placeholder degrade).
	if strings.HasPrefix(ref, "file://") {
		abs, ok := r.resolveFileRef(ref)
		if !ok {
			return nil, "", fmt.Errorf("file:// path outside whitelisted roots: %s", ref)
		}
		data, err := readFileWithLimit(abs, maxLocalFileReadBytes)
		if err != nil {
			return nil, "", fmt.Errorf("read file:// image: %w", err)
		}
		return data, detectImageMIME(data), nil
	}

	if strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
		return r.httpGet(ctx, ref)
	}

	if filepath.IsAbs(ref) {
		if r.uploadDir == "" || !isUnderAnyRoot(ref, r.uploadDir) {
			return nil, "", fmt.Errorf("local upload path outside uploadDir: %s", truncRef(ref))
		}
		data, err := readFileWithLimit(ref, maxLocalFileReadBytes)
		if err != nil {
			return nil, "", fmt.Errorf("read local upload path: %w", err)
		}
		mime := llm.CanonicalMediaMIME(strings.ToLower(filepath.Ext(ref)), "")
		if mime == "" || mime == "application/octet-stream" {
			mime = detectImageMIME(data)
		}
		return data, mime, nil
	}

	return nil, "", fmt.Errorf("unsupported image reference kind: %s", truncRef(ref))
}

// isUnderAnyRoot reports whether path is equal to or under one of the roots.
// resolveFileRef normalizes a file:// reference and validates it against the
// resolver's whitelist (workspace roots ∪ view_images dir), returning the
// absolute path.
//
// Shared by ResolveImage and LocalPath so the two can never drift: if they
// disagreed on which file:// refs are legitimate, an image would render while
// the model got no path — exactly the bug LocalPath exists to fix.
func (r *webImageResolver) resolveFileRef(ref string) (string, bool) {
	path := strings.TrimPrefix(ref, "file://")
	// file://localhost/... and file:///abs/path both appear; normalize. Windows
	// paths ("C:\dir\img.png") concatenated after "file://localhost" yield
	// "...localhostC:\..." (no slash) — the bare prefix match covers both.
	path = strings.TrimPrefix(path, "localhost")
	// URLs use forward slashes; convert to the platform separator.
	path = filepath.FromSlash(path)
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	if !isUnderAnyRoot(abs, r.workspaceRoots...) && !isUnderAnyRoot(abs, r.viewDir) {
		return "", false
	}
	return abs, true
}

// readFileWithLimit checks file size via os.Stat before reading and enforces a
// hard io.LimitReader cap to prevent OOM on oversized or special files.
func readFileWithLimit(path string, maxBytes int64) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		return nil, fmt.Errorf("path %s is a directory", path)
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("file exceeds maximum allowed size (%d > %d bytes)", fi.Size(), maxBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file exceeds maximum allowed size (%d bytes)", maxBytes)
	}
	return data, nil
}

// resolveRealPath resolves symlinks in path. If path itself does not yet exist,
// it resolves the deepest existing ancestor and appends the remaining suffix so
// symlinked parent directories are still caught.
func resolveRealPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	// Walk up until we find an existing ancestor to resolve.
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{real}, tail...)
			return filepath.Join(parts...)
		}
	}
}

func isUnderAnyRoot(path string, roots ...string) bool {
	realPath := resolveRealPath(path)
	for _, root := range roots {
		if root == "" {
			continue
		}
		realRoot := resolveRealPath(root)
		rel, err := filepath.Rel(realRoot, realPath)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)) {
			return true
		}
	}
	return false
}

// validateImageHTTPURL enforces basic SSRF hygiene on image HTTP fetches while
// preserving localhost / personal LAN image preview workflows.
func validateImageHTTPURL(u *url.URL) error {
	if u == nil {
		return fmt.Errorf("invalid image URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return fmt.Errorf("empty URL host")
	}
	// Block cloud instance metadata endpoints (AWS/GCP/Azure/Alibaba link-local).
	if host == "metadata.google.internal" || host == "metadata.goog" || host == "169.254.169.254" || host == "100.100.100.200" {
		return fmt.Errorf("blocked metadata host %q", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return fmt.Errorf("blocked link-local host %q", host)
		}
	}
	return nil
}

func (r *webImageResolver) httpGet(ctx context.Context, rawURL string) ([]byte, string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, "", fmt.Errorf("parse image URL: %w", err)
	}
	if err := validateImageHTTPURL(parsed); err != nil {
		return nil, "", fmt.Errorf("fetch image blocked: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("build request: %w", err)
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("fetch image: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("fetch image: status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, resolveMaxBody+1))
	if err != nil {
		return nil, "", fmt.Errorf("read image: %w", err)
	}
	if len(data) > resolveMaxBody {
		return nil, "", fmt.Errorf("image exceeds %d bytes download cap", resolveMaxBody)
	}
	mime := resp.Header.Get("Content-Type")
	if i := strings.Index(mime, ";"); i >= 0 {
		mime = mime[:i]
	}
	if mime == "" || mime == "application/octet-stream" {
		mime = detectImageMIME(data)
	}
	return data, mime, nil
}

// processImage resizes / re-encodes when the input exceeds the vision budget.
// Returns (bytes, mime, changed, err). Best-effort semantics:
//   - decode-able images over 2048px on the longest edge scale down
//   - still over maxImageBytes → jpeg re-encode (q85 → q70)
//   - bmp/tiff decode → png (API-safe formats)
//   - gif and unknown formats pass through untouched
func processImage(raw []byte, mime string) ([]byte, string, bool, error) {
	// gif (animated) passes through — the APIs accept it, and re-encoding
	// would collapse it to a still frame.
	if strings.HasPrefix(mime, "image/gif") {
		return raw, mime, false, nil
	}
	img, format, err := decodeImage(raw)
	if err != nil {
		// If magic bytes identify a natively supported format (png/jpeg/webp/bmp/tiff),
		// decode failure means the payload is corrupted or truncated — reject it so
		// callers degrade gracefully to a text placeholder instead of sending broken
		// bytes that cause HTTP 400 on every subsequent LLM request.
		if format != "" {
			return nil, "", false, fmt.Errorf("corrupted %s image: %w", format, err)
		}
		// Unknown format (heic/avif/...) — pass through as-is.
		return raw, mime, false, nil
	}
	_ = format

	changed := false
	b := img.Bounds()
	longest := b.Dx()
	if b.Dy() > longest {
		longest = b.Dy()
	}
	if longest > maxImageEdgePx {
		img = scaleDown(img, maxImageEdgePx)
		changed = true
	}

	// Encode: target format by transparency + source format.
	hasAlpha := hasAlphaChannel(img)
	outMime := encodeMIME(img, hasAlpha, mime)

	var buf bytes.Buffer
	if outMime == "image/jpeg" {
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 82})
	} else {
		err = png.Encode(&buf, img)
		outMime = "image/png"
	}
	if err != nil {
		return nil, "", false, fmt.Errorf("encode: %w", err)
	}
	encoded := buf.Bytes()

	// Still over budget? For PNG, fall back to JPEG q85 -> q70; for JPEG, q70.
	if len(encoded) > maxImageBytes {
		for _, q := range []int{85, 70} {
			buf.Reset()
			if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: q}); err == nil {
				if jq := buf.Bytes(); len(jq) < len(encoded) {
					encoded = jq
					outMime = "image/jpeg"
					if len(encoded) <= maxImageBytes {
						break
					}
				}
			}
		}
	}

	// Keep PNG lossless whenever it fits maxImageBytes (avoids JPEG ringing on
	// crisp UI screenshots, diagrams, CAD drawings, and sheet music).
	if !changed && strings.HasPrefix(mime, "image/png") && len(raw) <= maxImageBytes {
		return raw, mime, false, nil
	}

	// If the ORIGINAL raw bytes are smaller than what we produced AND the
	// original already fits budget AND passes the size rule, keep the raw.
	if !changed && len(raw) <= maxImageBytes && len(raw) <= len(encoded) {
		return raw, mime, false, nil
	}
	if len(encoded) >= len(raw) && len(raw) <= maxImageBytes && !changed {
		return raw, mime, false, nil
	}
	if len(encoded) > maxImageBytes && len(raw) <= maxImageBytes && !changed {
		return raw, mime, false, nil
	}
	return encoded, outMime, true, nil
}

// decodeImage sniffs and decodes the supported formats. webp needs
// x/image/webp; bmp/tiff likewise x/image. gif is NOT decoded (animated —
// passes through untouched); unknown formats return an error (callers pass
// the original bytes through).
func decodeImage(raw []byte) (image.Image, string, error) {
	switch sniffImageFormat(raw) {
	case "png":
		img, err := png.Decode(bytes.NewReader(raw))
		return img, "png", err
	case "jpeg":
		img, err := jpeg.Decode(bytes.NewReader(raw))
		return img, "jpeg", err
	case "webp":
		img, err := webp.Decode(bytes.NewReader(raw))
		return img, "webp", err
	case "bmp":
		img, err := bmp.Decode(bytes.NewReader(raw))
		return img, "bmp", err
	case "tiff":
		img, err := tiff.Decode(bytes.NewReader(raw))
		return img, "tiff", err
	default:
		return nil, "", fmt.Errorf("unsupported image format")
	}
}

func sniffImageFormat(raw []byte) string {
	switch {
	case len(raw) >= 8 && bytes.Equal(raw[:8], []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case len(raw) >= 3 && raw[0] == 0xFF && raw[1] == 0xD8 && raw[2] == 0xFF:
		return "jpeg"
	case len(raw) >= 12 && bytes.Equal(raw[:4], []byte("RIFF")) && bytes.Equal(raw[8:12], []byte("WEBP")):
		return "webp"
	case len(raw) >= 2 && raw[0] == 'B' && raw[1] == 'M':
		return "bmp"
	case len(raw) >= 4 && (bytes.Equal(raw[:4], []byte("II*\x00")) || bytes.Equal(raw[:4], []byte("MM\x00*"))):
		return "tiff"
	default:
		return ""
	}
}

// detectImageMIME sniffs the Content-Type from magic bytes when the HTTP
// response omits it (or sends application/octet-stream).
func detectImageMIME(raw []byte) string {
	switch sniffImageFormat(raw) {
	case "png":
		return "image/png"
	case "jpeg":
		return "image/jpeg"
	case "webp":
		return "image/webp"
	case "bmp":
		return "image/bmp"
	case "tiff":
		return "image/tiff"
	case "gif":
		return "image/gif"
	default:
		return "application/octet-stream"
	}
}

// scaleDown rescales img so the longest edge becomes edge, preserving aspect.
func scaleDown(img image.Image, edge int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= edge && h <= edge {
		return img
	}
	var nw, nh int
	if w >= h {
		nh = h * edge / w
		nw = edge
	} else {
		nw = w * edge / h
		nh = edge
	}
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	draw.CatmullRom.Scale(dst, dst.Bounds(), img, b, draw.Over, nil)
	return dst
}

func hasAlphaChannel(img image.Image) bool {
	// Scan actual pixel alpha instead of trusting Go's decoded NRGBA/RGBA surface
	// type: macOS/Linux PNG screenshots are commonly opaque yet decoded as NRGBA.
	b := img.Bounds()
	switch img := img.(type) {
	case *image.NRGBA:
		for y := b.Min.Y; y < b.Max.Y; y++ {
			off := img.PixOffset(b.Min.X, y)
			for x := 0; x < b.Dx(); x++ {
				if img.Pix[off+x*4+3] != 0xff {
					return true
				}
			}
		}
		return false
	case *image.RGBA:
		for y := b.Min.Y; y < b.Max.Y; y++ {
			off := img.PixOffset(b.Min.X, y)
			for x := 0; x < b.Dx(); x++ {
				if img.Pix[off+x*4+3] != 0xff {
					return true
				}
			}
		}
		return false
	case *image.NRGBA64:
		for y := b.Min.Y; y < b.Max.Y; y++ {
			off := img.PixOffset(b.Min.X, y)
			for x := 0; x < b.Dx(); x++ {
				if img.Pix[off+x*8+6] != 0xff || img.Pix[off+x*8+7] != 0xff {
					return true
				}
			}
		}
		return false
	case *image.RGBA64:
		for y := b.Min.Y; y < b.Max.Y; y++ {
			off := img.PixOffset(b.Min.X, y)
			for x := 0; x < b.Dx(); x++ {
				if img.Pix[off+x*8+6] != 0xff || img.Pix[off+x*8+7] != 0xff {
					return true
				}
			}
		}
		return false
	case *image.Gray, *image.Gray16, *image.YCbCr:
		return false
	case *image.Paletted:
		for _, c := range img.Palette {
			_, _, _, a := c.RGBA()
			if a != 0xffff {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// encodeMIME picks the output format: png/bmp/tiff → png (lossless, preserves
// crisp UI text, diagrams, and sheet music); sources with alpha → png;
// opaque jpeg/webp → jpeg.
func encodeMIME(img image.Image, hasAlpha bool, srcMIME string) string {
	switch {
	case strings.HasPrefix(srcMIME, "image/png"), strings.HasPrefix(srcMIME, "image/bmp"), strings.HasPrefix(srcMIME, "image/tiff"):
		return "image/png"
	case hasAlpha:
		return "image/png"
	default:
		return "image/jpeg"
	}
}

func truncRef(ref string) string {
	if len(ref) > 80 {
		return ref[:80] + "…"
	}
	return ref
}

// ─── LRU cache (entries + bytes budget) ─────────────────────────────────────

type imageLRUEntry struct {
	key     string
	dataURL string
	size    int
}

// imageLRU caches ref → dataURL with a dual budget (entries ≤ maxEntries,
// total bytes ≤ maxBytes). Eviction takes the least-recently-used entry
// first. The same reference is resolved on EVERY LLM request (the agent loop
// re-sends full history per iteration), so the cache absorbs repeat
// downloads/preprocessing.
type imageLRU struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int
	totalBytes int
	entries    map[string]*list.Element
	order      *list.List
}

func newImageLRU(maxEntries, maxBytes int) *imageLRU {
	return &imageLRU{
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		entries:    make(map[string]*list.Element),
		order:      list.New(),
	}
}

func (c *imageLRU) get(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		c.order.MoveToFront(el)
		return el.Value.(*imageLRUEntry).dataURL, true
	}
	return "", false
}

func (c *imageLRU) put(key, dataURL string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		entry := el.Value.(*imageLRUEntry)
		c.totalBytes += len(dataURL) - entry.size
		entry.dataURL = dataURL
		entry.size = len(dataURL)
		c.order.MoveToFront(el)
		c.evictLocked()
		return
	}
	entry := &imageLRUEntry{key: key, dataURL: dataURL, size: len(dataURL)}
	c.entries[key] = c.order.PushFront(entry)
	c.totalBytes += entry.size
	c.evictLocked()
}

func (c *imageLRU) evictLocked() {
	for c.order.Len() > 0 {
		overEntries := c.order.Len() > c.maxEntries
		overBytes := c.totalBytes > c.maxBytes
		if !overEntries && !overBytes {
			return
		}
		oldest := c.order.Back()
		if oldest == nil {
			return
		}
		entry := c.order.Remove(oldest).(*imageLRUEntry)
		delete(c.entries, entry.key)
		c.totalBytes -= entry.size
	}
}

// compile-time interface check: the resolver satisfies llm.ImageResolver.
var _ llm.ImageResolver = (*webImageResolver)(nil)
