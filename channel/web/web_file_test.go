// xbot Web Channel - File upload tests

package web

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xbot/bus"
)

// fakeOSSProvider accepts any upload (in-memory) — mirrors OSSProvider for tests.
type fakeOSSProvider struct {
	uploaded map[string][]byte
}

func (f *fakeOSSProvider) Name() string { return "fake" }

func (f *fakeOSSProvider) Domain() string { return "https://fake.example" }

func (f *fakeOSSProvider) Upload(key string, data []byte) error {
	f.uploaded[key] = data
	return nil
}

func (f *fakeOSSProvider) GetDownloadURL(key string) (string, error) {
	return "https://fake.example/" + key + "?attname=1", nil
}

func (f *fakeOSSProvider) GetViewURL(key string) (string, error) {
	return "https://fake.example/" + key, nil
}

func newUploadTestChannel() (*WebChannel, *fakeOSSProvider) {
	wc := NewWebChannel(WebChannelConfig{}, bus.NewMessageBus())
	oss := &fakeOSSProvider{uploaded: map[string][]byte{}}
	wc.ossProvider = oss
	return wc, oss
}

func multipartUploadRequest(filename, contentType string, body []byte) *http.Request {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, _ := w.CreateFormFile("file", filename)
	_, _ = part.Write(body)
	_ = w.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/files/upload", &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	_ = contentType
	return req
}

// Regression: uploads must have NO file-type restrictions — .html, .exe, .sh
// and extensionless files are all valid inputs for the agent. The old
// isAllowedExtension whitelist + isBlockedMIME blacklist rejected them.
func TestFileUploadAcceptsAnyFileType(t *testing.T) {
	wc, oss := newUploadTestChannel()

	cases := []struct {
		name     string
		filename string
		body     []byte
	}{
		{"html previously blocked by MIME sniffing", "page.html", []byte("<html><body>hi</body></html>")},
		{"exe previously blocked by extension whitelist", "tool.exe", []byte{0x4d, 0x5a, 0x00, 0x01}},
		{"php previously blocked by MIME sniffing", "index.php", []byte("<?php echo 1;")},
		{"shell script previously allowed", "run.sh", []byte("#!/bin/sh\ntrue\n")},
		{"svg (image but xml-ish)", "logo.svg", []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"></svg>")},
		{"no extension at all", "Makefile", []byte("all:\n\ttrue\n")},
		{"binary archive", "data.zip", []byte{0x50, 0x4b, 0x03, 0x04}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			wc.handleFileUpload(rec, multipartUploadRequest(tc.filename, "", tc.body))

			if rec.Code != http.StatusOK {
				t.Fatalf("upload of %q rejected: status=%d body=%s — type restrictions must not exist", tc.filename, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "upload_key") {
				t.Fatalf("upload of %q missing upload_key: %s", tc.filename, rec.Body.String())
			}
			if len(oss.uploaded) != 1 {
				t.Fatalf("upload of %q did not reach OSS provider (stored=%d)", tc.filename, len(oss.uploaded))
			}
			for _, data := range oss.uploaded {
				if !bytes.Equal(data, tc.body) {
					t.Fatalf("stored payload differs from uploaded body for %q", tc.filename)
				}
			}
			// reset between cases
			oss.uploaded = map[string][]byte{}
		})
	}
}

// Streamed upload cap defaults to 200MB and still enforces 413 when exceeded.
func TestFileUploadSizeLimitStillEnforced(t *testing.T) {
	t.Setenv("XBOT_HOME", t.TempDir())
	wc, _ := newUploadTestChannel()
	wc.ossProvider = nil // exercise local streaming upload path

	// Under the default 200MB limit, >10MB (12MB) succeeds without hitting old 10MB cap.
	twelveMB := make([]byte, 12<<20)
	recOK := httptest.NewRecorder()
	wc.handleFileUpload(recOK, multipartUploadRequest("clip.mp4", "video/mp4", twelveMB))
	if recOK.Code != http.StatusOK {
		t.Fatalf("12MB upload under 200MB cap must succeed, got %d body=%s", recOK.Code, recOK.Body.String())
	}
	var envelope struct {
		OK   bool           `json:"ok"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(recOK.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode upload json: %v", err)
	}
	if !envelope.OK || envelope.Data["kind"] != "video" || envelope.Data["sha256"] == "" {
		t.Fatalf("expected kind=video + sha256 in upload response: %+v", envelope)
	}

	// Verify 413 enforcement cleanly with a temporary 1MB limit.
	origLimit := maxUploadFileSize
	maxUploadFileSize = 1 << 20
	t.Cleanup(func() { maxUploadFileSize = origLimit })

	over := make([]byte, (1<<20)+4096)
	rec := httptest.NewRecorder()
	wc.handleFileUpload(rec, multipartUploadRequest("big.bin", "", over))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload should return 413, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestLocalFileDownload_RangePartialContent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XBOT_HOME", home)
	wc := NewWebChannel(WebChannelConfig{}, bus.NewMessageBus())

	payload := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	dst := filepath.Join(LocalUploadRoot(home), "uploads", "1", "demo.mp4")
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/files/download?key=uploads%2F1%2Fdemo.mp4&inline=1", nil)
	req.Header.Set("Range", "bytes=0-9")
	rec := httptest.NewRecorder()
	wc.handleFileDownload(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("expected HTTP 206 Partial Content for Range request, got %d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "0123456789" {
		t.Fatalf("unexpected range slice %q", rec.Body.String())
	}
	if got := rec.Header().Get("Content-Range"); !strings.HasPrefix(got, "bytes 0-9/") {
		t.Fatalf("missing Content-Range header, got %q", got)
	}
}

func TestAppendUploadRef_MediaTagsAndDeduplication(t *testing.T) {
	wc := NewWebChannel(WebChannelConfig{}, bus.NewMessageBus())

	videoOut := wc.appendUploadRef("watch", "uploads/1/clip.mp4", `demo"1.mp4`, 4096)
	if !strings.Contains(videoOut, `<media kind="video" name="demo'1.mp4" url="/api/files/download?key=uploads%2F1%2Fclip.mp4&inline=1" mime="video/mp4" size="4096" />`) {
		t.Fatalf("expected canonical <media> video tag, got: %q", videoOut)
	}
	// If the composer already embedded the key inline, appendUploadRef must NOT duplicate it.
	if deduped := wc.appendUploadRef(videoOut, "uploads/1/clip.mp4", "demo.mp4", 4096); deduped != videoOut {
		t.Fatalf("appendUploadRef duplicated already-referenced media tag:\n got: %q\nwant: %q", deduped, videoOut)
	}

	audioOut := wc.appendUploadRef("hear", "uploads/1/voice.mp3", "voice.mp3", 1024)
	if !strings.Contains(audioOut, `<media kind="audio" name="voice.mp3"`) || !strings.Contains(audioOut, `mime="audio/mpeg"`) {
		t.Fatalf("expected canonical <media> audio tag, got: %q", audioOut)
	}
}
