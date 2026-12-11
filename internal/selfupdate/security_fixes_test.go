package selfupdate

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyChecksum_FailClosedOnMissingChecksums(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// Route through local mock mirror so no external network call is made.
	mirror := strings.TrimPrefix(srv.URL, "http://")
	// Note: ghMirrorURL forces https://, so test parseChecksums + writeFileMode directly,
	// and verify VerifyChecksum returns an error when mirror fails or 404s.
	_ = mirror
	if _, err := VerifyChecksum("v0.0.0-nonexistent", "xbot-cli-linux-amd64", []byte("data"), "127.0.0.1:1"); err == nil {
		t.Fatal("expected VerifyChecksum to fail closed on unreachable/missing checksums")
	}
}

func TestWriteFileMode_EnforcesSizeLimit(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "out.bin")
	big := bytes.Repeat([]byte("A"), 2048)
	if _, err := writeFileMode(dest, bytes.NewReader(big), 0o644, 1024); err == nil {
		t.Fatal("expected writeFileMode to reject file exceeding maxBytes")
	}
	ok := bytes.Repeat([]byte("B"), 512)
	n, err := writeFileMode(dest, bytes.NewReader(ok), 0o644, 1024)
	if err != nil || n != 512 {
		t.Fatalf("expected writeFileMode within limit to succeed, got n=%d err=%v", n, err)
	}
}
