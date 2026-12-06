package pg

import (
	"encoding/hex"
	"testing"
)

func TestNewPGSharedArtifactToken(t *testing.T) {
	seen := make(map[string]struct{}, 64)
	for i := 0; i < 64; i++ {
		tok, err := newPGSharedArtifactToken()
		if err != nil {
			t.Fatalf("newPGSharedArtifactToken: %v", err)
		}
		if len(tok) != 64 {
			t.Fatalf("expected 64-char hex token (256-bit), got len=%d (%q)", len(tok), tok)
		}
		if _, err := hex.DecodeString(tok); err != nil {
			t.Fatalf("token is not valid hex: %v", err)
		}
		if _, dup := seen[tok]; dup {
			t.Fatalf("duplicate token generated: %q", tok)
		}
		seen[tok] = struct{}{}
	}
}
