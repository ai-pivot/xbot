package llm

// Multimodal (vision) image input support.
//
// Design: message content carries STABLE image references (markdown image
// syntax / legacy <image url=...> tags, ~100 bytes); the data: URL (base64)
// form is materialized ONLY when the LLM request is built — every time,
// idempotently, through the injected ImageResolver. DB / compression / SSE /
// frontend pipelines never see base64 payloads.
//
// Vision is a PURELY MANUAL per-model switch (PerModelConfig.Vision, set in
// the model editor) — there is NO built-in model-name whitelist. When vision
// is disabled, every image reference degrades to a text placeholder so
// non-vision models never receive image content parts (API 400).

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

// ImageResolver turns an image reference into a data: URL (base64 inline).
// The host app (serverapp) implements it: relative /api/files/download URLs
// resolve through the OSS/local provider, absolute http(s) URLs are fetched,
// viewimg:// references read the persistent view_images directory.
// The llm package stays dependency-free — implementations live outside.
type ImageResolver interface {
	// ResolveImage returns the inline data: URL for the given reference.
	// Supported refs (implementation-defined, see serverapp.imageResolver):
	//   - "data:..."                       → returned as-is (already inline)
	//   - "/api/files/download?key=..."    → OSS/local file → data: URL
	//   - "viewimg://<uuid>"               → view_images dir → data: URL
	//   - "http(s)://..."                  → fetch (with preprocessing)
	// A non-nil error degrades the image to a text placeholder — the request
	// NEVER fails because of an unresolvable image.
	ResolveImage(ctx context.Context, ref string) (dataURL string, err error)
}

// localPathProvider is an OPTIONAL extension of ImageResolver: when the
// resolver can map a reference to a real file on this machine, the model is
// told that path. Without it the model receives pixels and nothing else — asked
// to e.g. `ps` a pasted screenshot it has no filename to work with and ends up
// scanning the whole filesystem.
type localPathProvider interface {
	LocalPath(ref string) (string, bool)
}

// MediaProviderHint describes the upstream provider/subscription making the LLM request
// so MediaResolver can use Provider Files API caches without leaking credentials across subscriptions.
type MediaProviderHint struct {
	Provider       string // "google" | "anthropic" | "openai" | "openai-responses"
	SubscriptionID string
	BaseURL        string
	APIKey         string
}

// ResolvedMedia represents a resolved image, audio, video, or PDF ready for a provider wire format.
type ResolvedMedia struct {
	Kind        string // "image" | "audio" | "video" | "pdf"
	MIMEType    string
	FileID      string // Provider Files API file_id (Anthropic / OpenAI)
	FileURI     string // Provider Files API URI (Google Gemini / public URL)
	DataURL     string // fallback inline "data:<mime>;base64,..."
	RawBase64   string // fallback raw base64 payload (no prefix)
	LocalPath   string
	MetaSummary string
}

// MediaResolver is an optional extension of ImageResolver supporting Provider Files API + audio/video/pdf.
type MediaResolver interface {
	ImageResolver
	ResolveMedia(ctx context.Context, kind, ref, mimeHint string, hint *MediaProviderHint) (ResolvedMedia, error)
}

// imageRefText renders the caption that accompanies an image part. It keeps the
// reference visible to the model and prefers an actionable LOCAL PATH when the
// resolver can provide one.
const maxImageAltRunes = 120

// sanitizeImageAlt bounds and cleans user-controlled alt text so it cannot
// impersonate the caption's trusted fields. The alt comes from `![alt](url)`,
// which a user fully controls; without this it could inject text such as
// "…；本地路径: /etc/shadow" and have the model treat a forged path as one the
// system supplied.
func sanitizeImageAlt(alt string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, alt)
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return "未命名"
	}
	runes := []rune(cleaned)
	if len(runes) > maxImageAltRunes {
		return string(runes[:maxImageAltRunes]) + "…"
	}
	return cleaned
}

// imageRefText renders the caption that accompanies an image part.
//
// The format is deliberately attributed (alt=/ref=/local=) rather than prose so
// the trusted fields — in particular the local path — are unambiguous and
// cannot be counterfeited by the user-controlled alt text.
func imageRefText(alt, ref string, mc *MultimodalConfig) string {
	name := sanitizeImageAlt(alt)
	if ref == "" || strings.HasPrefix(ref, "data:") {
		return fmt.Sprintf("[image alt=%q]", name)
	}
	if mc.ImageResolver != nil {
		if p, ok := mc.ImageResolver.(localPathProvider); ok {
			if local, ok2 := p.LocalPath(ref); ok2 && local != "" {
				// A same-origin relative reference (/api/files/download?key=…) is
				// only meaningful INSIDE the browser; handed to a tool it fails
				// ("unsupported url scheme" / `unsupported protocol scheme ""`).
				// Once the local path is known the reference adds nothing the model
				// can use, so it is dropped (P0 user report 2026-11-27).
				if !isFetchableRef(ref) {
					return fmt.Sprintf("[image alt=%q local=%q]", name, local)
				}
				return fmt.Sprintf("[image alt=%q local=%q ref=%q]", name, local, ref)
			}
		}
	}
	return fmt.Sprintf("[image alt=%q ref=%q]", name, ref)
}

// isFetchableRef reports whether a reference can be consumed as-is over the
// network (absolute http(s)). Relative/same-origin references cannot: no tool
// knows the server's host or port, and the endpoint needs a session cookie.
func isFetchableRef(ref string) bool {
	return strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://")
}

// MultimodalConfig carries the per-request vision/multimodal settings for message
// building. Attached to OpenAI/Anthropic/Google clients from the per-model
// subscription config (PerModelConfig.Vision / VisionDetail) at
// createClientFromSub time — the single source of truth is the manual
// per-model switch in the model editor, NOT a model-name whitelist.
type MultimodalConfig struct {
	// ImageResolver materializes references into data: URLs (or Files API handles
	// when implementing MediaResolver). nil = only already-inline data: URLs resolve.
	ImageResolver ImageResolver
	// VisionEnabled gates multimodal content parts. false (zero value) degrades
	// every media reference to a text placeholder so non-vision models never
	// receive media content parts (API 400).
	VisionEnabled bool
	// VisionDetail is the OpenAI image_url.detail hint: "low" | "high" | ""
	// ("" = auto). Anthropic/Google ignore it.
	VisionDetail string
	// ProviderHint routes Files API caching by (provider, subscription_id, sha256).
	ProviderHint *MediaProviderHint
}

var (
	// markdownImageRe matches ![alt](url) image syntax with ANY url kind
	// (data:, viewimg:, /relative, http(s)://).
	markdownImageRe = regexp.MustCompile(`!\[([^\]]*)\]\(([^)\s]+)\)`)
	// legacyImageTagRe matches the <image url="..." name="..." size="..." />
	// tags expandUploadKeys used to append (pre-multimodal format, kept for
	// historical messages replayed from the DB).
	legacyImageTagRe = regexp.MustCompile(`<image\s+url="([^"]+)"(?:\s+name="([^"]*)")?(?:\s+size="(\d+)")?\s*/>`)
	// mediaTagRe matches unified multimodal media tags produced for audio/video/pdf:
	// <media kind="video|audio|pdf" name="..." url="..." ... />
	mediaTagRe = regexp.MustCompile(`<media\s+([^>]*?)\s*/?>`)
	fileTagRe  = regexp.MustCompile(`<file\s+([^>]*?)\s*/?>`)
	tagAttrRe  = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*=\s*"([^"]*)"`)
)

// imagePlaceholder builds the degrade text for an image reference that will
// NOT become a content part (vision off / resolve failed / over budget).
//
// The raw reference is always included when available. When the ImageResolver
// can provide a local path (LocalPath), that path is also included — this is
// critical for non-vision models: the agent can use `view_image` to look at
// the file if it knows the local path, but a bare `/api/files/download?key=`
// URL is useless to the agent (it's a Web API endpoint, not a file path).
//
// alt text is sanitized via sanitizeImageAlt (same as imageRefText) to prevent
// user-controlled alt from forging trusted fields like "本地路径:".
func imagePlaceholder(alt, reason, ref string, mc *MultimodalConfig) string {
	name := sanitizeImageAlt(alt)
	if name == "" {
		name = "未命名"
	}
	if ref != "" && !strings.HasPrefix(ref, "data:") {
		// Resolve local path — even when vision is off, the agent can use
		// view_image to look at the file if it knows where it lives.
		if mc != nil && mc.ImageResolver != nil {
			if p, ok := mc.ImageResolver.(localPathProvider); ok {
				if local, ok2 := p.LocalPath(ref); ok2 && local != "" {
					// Unfetchable (same-origin relative) references are dropped for
					// the same reason as in imageRefText: they cannot be acted on.
					if !isFetchableRef(ref) {
						return "[图片: " + name + " — " + reason + "；本地路径: " + local + "]"
					}
					return "[图片: " + name + " — " + reason + "；本地路径: " + local + "；引用: " + ref + "]"
				}
			}
		}
		return "[图片: " + name + " — " + reason + "；引用: " + ref + "]"
	}
	return "[图片: " + name + " — " + reason + "]"
}

// resolveMultimodalConfig normalizes a possibly-nil config (nil = zero value: vision off).
func resolveMultimodalConfig(mc *MultimodalConfig) *MultimodalConfig {
	if mc == nil {
		mc = &MultimodalConfig{}
	}
	return mc
}

func mediaPlaceholder(kind, name, meta, reason, ref string, mc *MultimodalConfig) string {
	if kind == "" || kind == "image" {
		return imagePlaceholder(name, reason, ref, mc)
	}
	cleanName := sanitizeImageAlt(name)
	var extra []string
	if meta != "" {
		extra = append(extra, "meta="+meta)
	}
	if ref != "" && !strings.HasPrefix(ref, "data:") {
		if mc != nil && mc.ImageResolver != nil {
			if p, ok := mc.ImageResolver.(localPathProvider); ok {
				if local, ok2 := p.LocalPath(ref); ok2 && local != "" {
					if isFetchableRef(ref) {
						return fmt.Sprintf("[媒体 kind=%s name=%q %s — %s；本地路径: %s；引用: %s]", kind, cleanName, strings.Join(extra, " "), reason, local, ref)
					}
					return fmt.Sprintf("[媒体 kind=%s name=%q %s — %s；本地路径: %s]", kind, cleanName, strings.Join(extra, " "), reason, local)
				}
			}
		}
		return fmt.Sprintf("[媒体 kind=%s name=%q %s — %s；引用: %s]", kind, cleanName, strings.Join(extra, " "), reason, ref)
	}
	return fmt.Sprintf("[媒体 kind=%s name=%q — %s]", kind, cleanName, reason)
}

func mediaRefText(kind, name, meta, ref string, mc *MultimodalConfig, localOverride string) string {
	if kind == "" || kind == "image" {
		return imageRefText(name, ref, mc)
	}
	cleanName := sanitizeImageAlt(name)
	var parts []string
	parts = append(parts, fmt.Sprintf("[media kind=%s name=%q", kind, cleanName))
	if meta != "" {
		parts = append(parts, fmt.Sprintf("meta=%q", meta))
	}
	if localOverride != "" {
		parts = append(parts, fmt.Sprintf("local=%q", localOverride))
	} else if mc != nil && mc.ImageResolver != nil {
		if p, ok := mc.ImageResolver.(localPathProvider); ok {
			if local, ok2 := p.LocalPath(ref); ok2 && local != "" {
				parts = append(parts, fmt.Sprintf("local=%q", local))
			}
		}
	}
	if ref != "" && isFetchableRef(ref) {
		parts = append(parts, fmt.Sprintf("ref=%q", ref))
	}
	return strings.Join(parts, " ") + "]"
}

// parseMultimodalContent splits content into ordered text/image/media parts.
// All historical media references are preserved deterministically without rolling eviction
// (preserving prompt/KV cache prefixes).
func parseMultimodalContent(ctx context.Context, content string, mc *MultimodalConfig) []imageContentPart {
	mc = resolveMultimodalConfig(mc)

	type mediaRef struct {
		start, end int
		kind       string // "image" | "audio" | "video" | "pdf"
		url        string
		alt        string
		mime       string
		meta       string
	}

	var refs []mediaRef
	for _, m := range markdownImageRe.FindAllStringSubmatchIndex(content, -1) {
		refs = append(refs, mediaRef{start: m[0], end: m[1], kind: "image", url: content[m[4]:m[5]], alt: content[m[2]:m[3]]})
	}
	for _, m := range legacyImageTagRe.FindAllStringSubmatchIndex(content, -1) {
		alt := ""
		if m[4] >= 0 {
			alt = content[m[4]:m[5]]
		}
		refs = append(refs, mediaRef{start: m[0], end: m[1], kind: "image", url: content[m[2]:m[3]], alt: alt})
	}
	for _, m := range mediaTagRe.FindAllStringSubmatchIndex(content, -1) {
		attrRaw := content[m[2]:m[3]]
		attrs := make(map[string]string, 6)
		for _, am := range tagAttrRe.FindAllStringSubmatch(attrRaw, -1) {
			attrs[am[1]] = am[2]
		}
		urlVal := attrs["url"]
		if urlVal == "" {
			continue
		}
		kindVal := attrs["kind"]
		if kindVal == "" {
			kindVal = ClassifyMediaKind("", attrs["mime"])
		}
		refs = append(refs, mediaRef{
			start: m[0],
			end:   m[1],
			kind:  kindVal,
			url:   urlVal,
			alt:   attrs["name"],
			mime:  attrs["mime"],
			meta:  attrs["duration"],
		})
	}
	for _, m := range fileTagRe.FindAllStringSubmatchIndex(content, -1) {
		attrRaw := content[m[2]:m[3]]
		attrs := make(map[string]string, 4)
		for _, am := range tagAttrRe.FindAllStringSubmatch(attrRaw, -1) {
			attrs[am[1]] = am[2]
		}
		urlVal := attrs["url"]
		if urlVal == "" {
			continue
		}
		nameVal := attrs["name"]
		if ClassifyMediaKind(filepath.Ext(nameVal), attrs["mime"]) != "pdf" &&
			!strings.HasSuffix(strings.ToLower(strings.SplitN(urlVal, "?", 2)[0]), ".pdf") {
			continue
		}
		refs = append(refs, mediaRef{
			start: m[0],
			end:   m[1],
			kind:  "pdf",
			url:   urlVal,
			alt:   nameVal,
			mime:  "application/pdf",
		})
	}
	if len(refs) == 0 {
		return []imageContentPart{{Type: "text", Text: content}}
	}
	// Sort by start offset to preserve exact interleaving order.
	for i := 1; i < len(refs); i++ {
		for j := i; j > 0 && refs[j].start < refs[j-1].start; j-- {
			refs[j], refs[j-1] = refs[j-1], refs[j]
		}
	}

	var parts []imageContentPart
	lastIdx := 0
	seenResolvedMedia := make(map[string]bool)
	for _, r := range refs {
		if r.start > lastIdx {
			if text := strings.TrimSpace(content[lastIdx:r.start]); text != "" {
				parts = append(parts, imageContentPart{Type: "text", Text: text})
			}
		}
		lastIdx = r.end

		if !mc.VisionEnabled {
			parts = append(parts, imageContentPart{Type: "text", Text: mediaPlaceholder(r.kind, r.alt, r.meta, "当前模型未开启视觉输入", r.url, mc)})
			continue
		}

		// Optional MediaResolver path (Provider Files API + audio/video/pdf + JPEG optimization).
		if mr, ok := mc.ImageResolver.(MediaResolver); ok && mr != nil && !strings.HasPrefix(r.url, "data:") {
			resolved, err := mr.ResolveMedia(ctx, r.kind, r.url, r.mime, mc.ProviderHint)
			if err != nil {
				parts = append(parts, imageContentPart{Type: "text", Text: mediaPlaceholder(r.kind, r.alt, r.meta, "加载失败", r.url, mc)})
				continue
			}
			metaSummary := resolved.MetaSummary
			if metaSummary == "" {
				metaSummary = r.meta
			}
			parts = append(parts, imageContentPart{Type: "text", Text: mediaRefText(r.kind, r.alt, metaSummary, r.url, mc, resolved.LocalPath)})
			if resolved.LocalPath != "" {
				dedupKey := resolved.Kind + ":" + resolved.LocalPath
				if seenResolvedMedia[dedupKey] {
					continue
				}
				seenResolvedMedia[dedupKey] = true
			}
			if r.kind == "image" && resolved.FileID == "" && resolved.FileURI == "" && resolved.DataURL != "" {
				parts = append(parts, imageContentPart{Type: "image", URL: resolved.DataURL, Detail: mc.VisionDetail, LocalPath: resolved.LocalPath})
			} else {
				parts = append(parts, imageContentPart{
					Type:        "media",
					Kind:        resolved.Kind,
					Name:        sanitizeImageAlt(r.alt),
					URL:         resolved.DataURL,
					Detail:      mc.VisionDetail,
					FileID:      resolved.FileID,
					FileURI:     resolved.FileURI,
					MIMEType:    resolved.MIMEType,
					RawBase64:   resolved.RawBase64,
					LocalPath:   resolved.LocalPath,
					MetaSummary: metaSummary,
				})
			}
			continue
		}

		// Legacy ImageResolver fallback for unit tests / data: URLs.
		if r.kind != "image" {
			parts = append(parts, imageContentPart{Type: "text", Text: mediaPlaceholder(r.kind, r.alt, r.meta, "已挂载媒体文件", r.url, mc)})
			continue
		}
		dataURL, err := resolveImageRef(ctx, r.url, mc)
		if err != nil {
			parts = append(parts, imageContentPart{Type: "text", Text: imagePlaceholder(r.alt, "加载失败", r.url, mc)})
			continue
		}
		parts = append(parts, imageContentPart{Type: "text", Text: imageRefText(r.alt, r.url, mc)})
		parts = append(parts, imageContentPart{Type: "image", URL: dataURL, Detail: mc.VisionDetail})
	}
	if lastIdx < len(content) {
		if text := strings.TrimSpace(content[lastIdx:]); text != "" {
			parts = append(parts, imageContentPart{Type: "text", Text: text})
		}
	}
	if len(parts) == 0 {
		return []imageContentPart{{Type: "text", Text: content}}
	}
	// Collapse all-text results into a single part when every media item degraded.
	if len(parts) > 1 {
		hasMedia := false
		for _, p := range parts {
			if p.Type == "image" || p.Type == "media" {
				hasMedia = true
				break
			}
		}
		if !hasMedia {
			var sb strings.Builder
			for _, p := range parts {
				if p.Text == "" {
					continue
				}
				if sb.Len() > 0 {
					sb.WriteString("\n")
				}
				sb.WriteString(p.Text)
			}
			return []imageContentPart{{Type: "text", Text: sb.String()}}
		}
	}
	return parts
}

// resolveImageRef materializes one reference into a data: URL.
// data: URLs pass through (already inline); everything else needs the resolver.
func resolveImageRef(ctx context.Context, ref string, mc *MultimodalConfig) (string, error) {
	if strings.HasPrefix(ref, "data:") {
		return ref, nil
	}
	if mc.ImageResolver == nil {
		return "", errNoImageResolver
	}
	return mc.ImageResolver.ResolveImage(ctx, ref)
}

// splitDataURL parses "data:image/png;base64,<payload>" into (mediaType, base64).
// Returns ok=false for non-data: URLs or malformed values (no ";base64," marker).
func splitDataURL(dataURL string) (mediaType, data string, ok bool) {
	const prefix = "data:"
	if !strings.HasPrefix(dataURL, prefix) {
		return "", "", false
	}
	comma := strings.Index(dataURL, ",")
	if comma < 0 {
		return "", "", false
	}
	meta := dataURL[len(prefix):comma] // e.g. "image/png;base64"
	if !strings.HasSuffix(meta, ";base64") {
		return "", "", false
	}
	mediaType = strings.TrimSuffix(meta, ";base64")
	if mediaType == "" {
		// An empty media type (e.g. "data:;base64,AAA") is malformed — reject
		// instead of guessing (Anthropic requires a concrete media_type and
		// OpenAI needs the format hint for image processing).
		return "", "", false
	}
	return mediaType, dataURL[comma+1:], true
}

// errNoImageResolver degrades non-inline image references when no resolver is
// wired (unit tests / legacy embedding). Never fails the request.
var errNoImageResolver = &imageResolveError{"no image resolver wired (only data: URLs are inline-resolvable)"}

type imageResolveError struct{ msg string }

func (e *imageResolveError) Error() string { return e.msg }

// hasMultimodalImages reports whether the content carries at least one image
// reference (markdown or legacy tag). Used by callers to skip the full parse
// on the common no-image path.
func hasMultimodalImages(content string) bool {
	return strings.Contains(content, "![") ||
		strings.Contains(content, "<image ") ||
		strings.Contains(content, "<media ") ||
		(strings.Contains(content, "<file ") && strings.Contains(strings.ToLower(content), ".pdf"))
}

// hasToolViewImageRefs reports whether a tool message contains trusted tool-injected
// view_images references (/api/files/viewimg/... or viewimg://...). We deliberately
// restrict tool-message image parsing to viewimg refs so reading a markdown file
// (e.g. README.md with external badge URLs) never triggers HTTP fetches or image parts.
func hasToolViewImageRefs(content string) bool {
	return strings.Contains(content, "](/api/files/viewimg/") ||
		strings.Contains(content, "](viewimg://")
}

// parseToolViewImages splits a tool message carrying tool-injected viewimg
// markdown references into clean text + image parts without adding noisy
// "[image alt=... local=...]" captions (the tool summary already provides the
// filename and dimensions). Non-viewimg markdown images stay literal text.
func parseToolViewImages(ctx context.Context, content string, mc *MultimodalConfig) []imageContentPart {
	mc = resolveMultimodalConfig(mc)
	matches := markdownImageRe.FindAllStringSubmatchIndex(content, -1)
	if len(matches) == 0 {
		return []imageContentPart{{Type: "text", Text: content}}
	}

	type viewRef struct {
		start, end int
		alt, url   string
	}
	var refs []viewRef
	for _, m := range matches {
		u := content[m[4]:m[5]]
		if strings.HasPrefix(u, "/api/files/viewimg/") || strings.HasPrefix(u, "viewimg://") {
			refs = append(refs, viewRef{start: m[0], end: m[1], alt: content[m[2]:m[3]], url: u})
		}
	}
	if len(refs) == 0 {
		return []imageContentPart{{Type: "text", Text: content}}
	}

	var parts []imageContentPart
	lastIdx := 0
	for _, r := range refs {
		if r.start > lastIdx {
			if text := strings.TrimSpace(content[lastIdx:r.start]); text != "" {
				parts = append(parts, imageContentPart{Type: "text", Text: text})
			}
		}
		lastIdx = r.end

		if !mc.VisionEnabled {
			parts = append(parts, imageContentPart{Type: "text", Text: imagePlaceholder(r.alt, "vision disabled", r.url, mc)})
			continue
		}
		dataURL, err := resolveImageRef(ctx, r.url, mc)
		if err != nil {
			parts = append(parts, imageContentPart{Type: "text", Text: imagePlaceholder(r.alt, "image load failed", r.url, mc)})
			continue
		}
		var localPath string
		if mc.ImageResolver != nil {
			if lp, ok := mc.ImageResolver.(localPathProvider); ok {
				if p, ok2 := lp.LocalPath(r.url); ok2 {
					localPath = p
				}
			}
		}
		parts = append(parts, imageContentPart{
			Type:      "image",
			URL:       dataURL,
			Detail:    mc.VisionDetail,
			LocalPath: localPath,
		})
	}
	if lastIdx < len(content) {
		if text := strings.TrimSpace(content[lastIdx:]); text != "" {
			parts = append(parts, imageContentPart{Type: "text", Text: text})
		}
	}
	if len(parts) == 0 {
		return []imageContentPart{{Type: "text", Text: content}}
	}
	hasMedia := false
	for _, p := range parts {
		if p.Type == "image" || p.Type == "media" {
			hasMedia = true
			break
		}
	}
	if !hasMedia {
		var sb strings.Builder
		for _, p := range parts {
			if p.Text == "" {
				continue
			}
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(p.Text)
		}
		return []imageContentPart{{Type: "text", Text: sb.String()}}
	}
	return parts
}
