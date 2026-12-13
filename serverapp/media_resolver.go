package serverapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"xbot/llm"
	log "xbot/logger"
	"xbot/storage/common"
)

const (
	googleImageFilesThresholdBytes = 256 * 1024
	anthImageFilesThresholdBytes   = 256 * 1024
	openAIImageFilesThresholdBytes = 512 * 1024

	inlinePDFMaxBytes   = 20 << 20
	inlineAudioMaxBytes = 25 << 20
	inlineVideoMaxBytes = 20 << 20

	googleFilesTTL   = 47 * time.Hour
	providerFilesTTL = 24 * time.Hour
)

var errFilesAPIUnsupported = errors.New("provider files api unsupported")

func (r *webImageResolver) uploadHTTPClient() *http.Client {
	if r.uploadHTTP != nil {
		return r.uploadHTTP
	}
	if r.http != nil {
		return r.http
	}
	return http.DefaultClient
}

// ResolveMedia implements llm.MediaResolver with:
//   - PNG -> JPEG optimization for opaque Retina images
//   - Persistent Provider Files API upload & SHA-256 handle reuse (llm_file_handles)
//   - Per-subscription circuit breaker on 404/405/501/403 proxy responses
//   - Inline & caption fallbacks so multimodal requests never fail unnecessarily
func (r *webImageResolver) ResolveMedia(ctx context.Context, kind, ref, mimeHint string, hint *llm.MediaProviderHint) (llm.ResolvedMedia, error) {
	if ref == "" {
		return llm.ResolvedMedia{}, fmt.Errorf("empty media reference")
	}
	localPath, _ := r.LocalPath(ref)

	// Already inline data URLs pass cleanly without hitting network or DB cache.
	if strings.HasPrefix(ref, "data:") {
		return llm.ResolvedMedia{
			Kind:      kind,
			MIMEType:  mimeHint,
			DataURL:   ref,
			LocalPath: localPath,
		}, nil
	}

	raw, loadedMIME, err := r.load(ctx, ref)
	if err != nil {
		return llm.ResolvedMedia{}, err
	}

	nameHint := inferMediaFilename(ref, localPath, kind)
	meta := llm.SniffMediaMetadata(bytes.NewReader(raw), nameHint, firstNonEmpty(mimeHint, loadedMIME))
	if kind == "" {
		kind = meta.Kind
	}
	mimeType := firstNonEmpty(meta.MIMEType, mimeHint, loadedMIME, "application/octet-stream")
	if kind == "pdf" {
		mimeType = "application/pdf"
	}

	// For images, run compression/rescaling FIRST so a 3.8MB Retina PNG becomes
	// a ~150KB JPEG instead of burning unnecessary Files API round-trips.
	payload := raw
	if kind == "image" {
		if proc, outMIME, _, perr := processImage(raw, mimeType); perr == nil && len(proc) > 0 {
			payload = proc
			if outMIME != "" {
				mimeType = outMIME
			}
		}
	}

	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])

	// Tier 1: Persistent Provider Files API handle lookup & upload (when eligible).
	if hint != nil && r.shouldUseFilesAPI(kind, len(payload), hint) {
		nowUnix := time.Now().Unix()
		if r.fileStore != nil {
			if cached, cerr := r.fileStore.GetLLMFileHandle(hint.Provider, hint.SubscriptionID, shaHex, nowUnix); cerr == nil && cached != nil {
				if cached.FileURI != "" || cached.FileID != "" {
					return llm.ResolvedMedia{
						Kind:        kind,
						MIMEType:    firstNonEmpty(cached.MIMEType, mimeType),
						FileID:      cached.FileID,
						FileURI:     cached.FileURI,
						LocalPath:   localPath,
						MetaSummary: meta.Summary,
					}, nil
				}
			}
		}

		handle, uerr := r.uploadToProviderFiles(ctx, nameHint, mimeType, payload, hint)
		if uerr == nil && (handle.FileID != "" || handle.FileURI != "") {
			handle.Provider = hint.Provider
			handle.SubscriptionID = hint.SubscriptionID
			handle.SHA256 = shaHex
			handle.MIMEType = mimeType
			handle.SizeBytes = int64(len(payload))
			handle.CreatedAt = nowUnix
			if r.fileStore != nil {
				if perr := r.fileStore.PutLLMFileHandle(handle); perr != nil {
					log.Ctx(ctx).WithError(perr).Warn("Failed to cache LLM file handle")
				}
			}
			return llm.ResolvedMedia{
				Kind:        kind,
				MIMEType:    mimeType,
				FileID:      handle.FileID,
				FileURI:     handle.FileURI,
				LocalPath:   localPath,
				MetaSummary: meta.Summary,
			}, nil
		}
		if uerr != nil && errors.Is(uerr, errFilesAPIUnsupported) {
			breakerKey := filesBreakerKey(hint)
			if _, loaded := r.filesCircuit.LoadOrStore(breakerKey, true); !loaded {
				log.Ctx(ctx).WithFields(log.Fields{
					"provider":        hint.Provider,
					"subscription_id": hint.SubscriptionID,
				}).Info("Provider Files API unsupported for subscription; tripping circuit breaker and falling back inline")
			}
		} else if uerr != nil {
			log.Ctx(ctx).WithError(uerr).WithField("ref", truncRef(ref)).Debug("Provider Files API upload failed; falling back")
		}
	}

	// Tier 2 / Fallback: inline base64 within conservative payload limits, else descriptor only.
	res := llm.ResolvedMedia{
		Kind:        kind,
		MIMEType:    mimeType,
		LocalPath:   localPath,
		MetaSummary: meta.Summary,
	}
	switch kind {
	case "image":
		if len(payload) > maxImageBytes {
			return llm.ResolvedMedia{}, fmt.Errorf("image too large after preprocessing (%d bytes, budget %d)", len(payload), maxImageBytes)
		}
		b64 := base64.StdEncoding.EncodeToString(payload)
		res.RawBase64 = b64
		res.DataURL = fmt.Sprintf("data:%s;base64,%s", mimeType, b64)
	case "pdf":
		if len(payload) <= inlinePDFMaxBytes {
			b64 := base64.StdEncoding.EncodeToString(payload)
			res.RawBase64 = b64
			res.DataURL = fmt.Sprintf("data:%s;base64,%s", mimeType, b64)
		}
	case "audio":
		if len(payload) <= inlineAudioMaxBytes {
			b64 := base64.StdEncoding.EncodeToString(payload)
			res.RawBase64 = b64
			res.DataURL = fmt.Sprintf("data:%s;base64,%s", mimeType, b64)
		}
	case "video":
		if hint != nil && hint.Provider == "google" && len(payload) <= inlineVideoMaxBytes {
			res.RawBase64 = base64.StdEncoding.EncodeToString(payload)
			res.DataURL = fmt.Sprintf("data:%s;base64,%s", mimeType, res.RawBase64)
		}
	}
	return res, nil
}

func filesBreakerKey(hint *llm.MediaProviderHint) string {
	return hint.Provider + "|" + hint.SubscriptionID
}

func (r *webImageResolver) shouldUseFilesAPI(kind string, size int, hint *llm.MediaProviderHint) bool {
	if hint == nil || hint.BaseURL == "" || hint.APIKey == "" {
		return false
	}
	if _, tripped := r.filesCircuit.Load(filesBreakerKey(hint)); tripped {
		return false
	}
	switch hint.Provider {
	case "google":
		return kind == "video" || kind == "audio" || kind == "pdf" || (kind == "image" && size > googleImageFilesThresholdBytes)
	case "anthropic":
		return kind == "pdf" || (kind == "image" && size > anthImageFilesThresholdBytes)
	case "openai-responses":
		return kind == "pdf" || (kind == "image" && size > openAIImageFilesThresholdBytes)
	default:
		return false
	}
}

func (r *webImageResolver) uploadToProviderFiles(ctx context.Context, filename, mimeType string, data []byte, hint *llm.MediaProviderHint) (common.LLMFileHandle, error) {
	switch hint.Provider {
	case "google":
		return r.uploadGoogleFile(ctx, filename, mimeType, data, hint)
	case "anthropic":
		return r.uploadAnthropicFile(ctx, filename, mimeType, data, hint)
	case "openai-responses":
		return r.uploadOpenAIFile(ctx, filename, mimeType, data, hint)
	default:
		return common.LLMFileHandle{}, fmt.Errorf("provider %q does not support Files API", hint.Provider)
	}
}

func isUnsupportedFilesStatus(code int) bool {
	return code == http.StatusNotFound ||
		code == http.StatusMethodNotAllowed ||
		code == http.StatusNotImplemented ||
		code == http.StatusForbidden
}

func (r *webImageResolver) uploadGoogleFile(ctx context.Context, filename, mimeType string, data []byte, hint *llm.MediaProviderHint) (common.LLMFileHandle, error) {
	base := strings.TrimRight(hint.BaseURL, "/")
	base = strings.TrimSuffix(base, "/v1beta")

	metaBody, _ := json.Marshal(map[string]any{
		"file": map[string]any{
			"display_name": filename,
		},
	})
	startReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/upload/v1beta/files", bytes.NewReader(metaBody))
	if err != nil {
		return common.LLMFileHandle{}, err
	}
	startReq.Header.Set("x-goog-api-key", hint.APIKey)
	startReq.Header.Set("X-Goog-Upload-Protocol", "resumable")
	startReq.Header.Set("X-Goog-Upload-Command", "start")
	startReq.Header.Set("X-Goog-Upload-Header-Content-Length", fmt.Sprintf("%d", len(data)))
	startReq.Header.Set("X-Goog-Upload-Header-Content-Type", mimeType)
	startReq.Header.Set("Content-Type", "application/json")

	client := r.uploadHTTPClient()
	startResp, err := client.Do(startReq)
	if err != nil {
		return common.LLMFileHandle{}, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(startResp.Body, 4096))
	_ = startResp.Body.Close()

	if isUnsupportedFilesStatus(startResp.StatusCode) {
		return common.LLMFileHandle{}, fmt.Errorf("%w: status=%d", errFilesAPIUnsupported, startResp.StatusCode)
	}
	if startResp.StatusCode < 200 || startResp.StatusCode >= 300 {
		return common.LLMFileHandle{}, fmt.Errorf("google files start status=%d", startResp.StatusCode)
	}
	uploadURL := firstNonEmpty(startResp.Header.Get("X-Goog-Upload-URL"), startResp.Header.Get("Location"))
	if uploadURL == "" {
		return common.LLMFileHandle{}, fmt.Errorf("google files start missing X-Goog-Upload-URL")
	}

	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, bytes.NewReader(data))
	if err != nil {
		return common.LLMFileHandle{}, err
	}
	upReq.Header.Set("x-goog-api-key", hint.APIKey)
	upReq.Header.Set("X-Goog-Upload-Offset", "0")
	upReq.Header.Set("X-Goog-Upload-Command", "upload, finalize")
	upReq.Header.Set("Content-Type", mimeType)

	upResp, err := client.Do(upReq)
	if err != nil {
		return common.LLMFileHandle{}, err
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(upResp.Body, 1<<20))
	_ = upResp.Body.Close()

	if isUnsupportedFilesStatus(upResp.StatusCode) {
		return common.LLMFileHandle{}, fmt.Errorf("%w: upload status=%d", errFilesAPIUnsupported, upResp.StatusCode)
	}
	if upResp.StatusCode < 200 || upResp.StatusCode >= 300 {
		return common.LLMFileHandle{}, fmt.Errorf("google files finalize status=%d body=%s", upResp.StatusCode, string(bodyBytes))
	}

	fileObj, err := parseGoogleFileObject(bodyBytes)
	if err != nil {
		return common.LLMFileHandle{}, err
	}

	// Large videos/audio may enter PROCESSING state briefly before ACTIVE.
	if fileObj.State == "PROCESSING" && fileObj.Name != "" {
		deadline := time.Now().Add(15 * time.Second)
		delay := 150 * time.Millisecond
		for fileObj.State == "PROCESSING" && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return common.LLMFileHandle{}, ctx.Err()
			case <-time.After(delay):
			}
			pollURL := base + "/v1beta/" + strings.TrimLeft(fileObj.Name, "/")
			pollReq, perr := http.NewRequestWithContext(ctx, http.MethodGet, pollURL, nil)
			if perr != nil {
				break
			}
			pollReq.Header.Set("x-goog-api-key", hint.APIKey)
			pollResp, perr := client.Do(pollReq)
			if perr != nil {
				break
			}
			pBody, _ := io.ReadAll(io.LimitReader(pollResp.Body, 1<<20))
			_ = pollResp.Body.Close()
			if pollResp.StatusCode >= 200 && pollResp.StatusCode < 300 {
				if nextObj, perr := parseGoogleFileObject(pBody); perr == nil {
					fileObj = nextObj
				}
			}
			if delay < 1500*time.Millisecond {
				delay *= 2
			}
		}
		if fileObj.State == "FAILED" || fileObj.State == "PROCESSING" {
			return common.LLMFileHandle{}, fmt.Errorf("google file %s not active (state=%s)", fileObj.Name, fileObj.State)
		}
	}

	if fileObj.URI == "" {
		return common.LLMFileHandle{}, fmt.Errorf("google files response missing uri")
	}
	return common.LLMFileHandle{
		FileID:    fileObj.Name,
		FileURI:   fileObj.URI,
		ExpiresAt: time.Now().Add(googleFilesTTL).Unix(),
	}, nil
}

type googleFileObject struct {
	Name  string `json:"name"`
	URI   string `json:"uri"`
	State string `json:"state"`
}

func parseGoogleFileObject(raw []byte) (googleFileObject, error) {
	var wrapped struct {
		File  *googleFileObject `json:"file"`
		Name  string            `json:"name"`
		URI   string            `json:"uri"`
		State string            `json:"state"`
	}
	if err := json.Unmarshal(raw, &wrapped); err != nil {
		return googleFileObject{}, err
	}
	if wrapped.File != nil {
		return *wrapped.File, nil
	}
	return googleFileObject{Name: wrapped.Name, URI: wrapped.URI, State: wrapped.State}, nil
}

func (r *webImageResolver) uploadAnthropicFile(ctx context.Context, filename, mimeType string, data []byte, hint *llm.MediaProviderHint) (common.LLMFileHandle, error) {
	base := strings.TrimRight(hint.BaseURL, "/")
	base = strings.TrimSuffix(base, "/v1")

	body, contentType, err := buildFileMultipartBody(filename, mimeType, data, nil)
	if err != nil {
		return common.LLMFileHandle{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/files", bytes.NewReader(body))
	if err != nil {
		return common.LLMFileHandle{}, err
	}
	req.Header.Set("x-api-key", hint.APIKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", "files-api-2025-04-14")
	req.Header.Set("Content-Type", contentType)

	resp, err := r.uploadHTTPClient().Do(req)
	if err != nil {
		return common.LLMFileHandle{}, err
	}
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()

	if isUnsupportedFilesStatus(resp.StatusCode) {
		return common.LLMFileHandle{}, fmt.Errorf("%w: status=%d", errFilesAPIUnsupported, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return common.LLMFileHandle{}, fmt.Errorf("anthropic files status=%d body=%s", resp.StatusCode, string(respBytes))
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(respBytes, &out); err != nil || out.ID == "" {
		return common.LLMFileHandle{}, fmt.Errorf("anthropic files invalid response: %s", string(respBytes))
	}
	return common.LLMFileHandle{
		FileID:    out.ID,
		ExpiresAt: time.Now().Add(providerFilesTTL).Unix(),
	}, nil
}

func (r *webImageResolver) uploadOpenAIFile(ctx context.Context, filename, mimeType string, data []byte, hint *llm.MediaProviderHint) (common.LLMFileHandle, error) {
	base := strings.TrimRight(hint.BaseURL, "/")
	base = strings.TrimSuffix(base, "/v1")

	body, contentType, err := buildFileMultipartBody(filename, mimeType, data, map[string]string{"purpose": "user_data"})
	if err != nil {
		return common.LLMFileHandle{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/files", bytes.NewReader(body))
	if err != nil {
		return common.LLMFileHandle{}, err
	}
	req.Header.Set("Authorization", "Bearer "+hint.APIKey)
	req.Header.Set("Content-Type", contentType)

	resp, err := r.uploadHTTPClient().Do(req)
	if err != nil {
		return common.LLMFileHandle{}, err
	}
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()

	if isUnsupportedFilesStatus(resp.StatusCode) {
		return common.LLMFileHandle{}, fmt.Errorf("%w: status=%d", errFilesAPIUnsupported, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return common.LLMFileHandle{}, fmt.Errorf("openai files status=%d body=%s", resp.StatusCode, string(respBytes))
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(respBytes, &out); err != nil || out.ID == "" {
		return common.LLMFileHandle{}, fmt.Errorf("openai files invalid response: %s", string(respBytes))
	}
	return common.LLMFileHandle{
		FileID:    out.ID,
		ExpiresAt: time.Now().Add(providerFilesTTL).Unix(),
	}, nil
}

func buildFileMultipartBody(filename, mimeType string, data []byte, fields map[string]string) ([]byte, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			return nil, "", err
		}
	}
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, strings.ReplaceAll(filepath.Base(filename), `"`, `_`)))
	if mimeType != "" {
		hdr.Set("Content-Type", mimeType)
	}
	part, err := mw.CreatePart(hdr)
	if err != nil {
		return nil, "", err
	}
	if _, err := part.Write(data); err != nil {
		return nil, "", err
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

func inferMediaFilename(ref, localPath, kind string) string {
	if localPath != "" {
		if base := filepath.Base(localPath); base != "" && base != "." {
			return base
		}
	}
	if u, err := url.Parse(ref); err == nil {
		if k := u.Query().Get("key"); k != "" {
			if base := filepath.Base(k); base != "" && base != "." {
				return base
			}
		}
		if base := filepath.Base(u.Path); base != "" && base != "." && base != "/" {
			return base
		}
	}
	switch kind {
	case "video":
		return "video.mp4"
	case "audio":
		return "audio.mp3"
	case "pdf":
		return "document.pdf"
	default:
		return "image.png"
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// compile-time check: webImageResolver implements llm.MediaResolver.
var _ llm.MediaResolver = (*webImageResolver)(nil)
