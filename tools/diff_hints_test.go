package tools

import (
	"encoding/json"
	"testing"
)

func TestEncodeDiffToolHints_PreservesAbsPathsAndInnerBackticks(t *testing.T) {
	rawDiff := "--- a/home/smith/docs/README.md\n+++ b/home/smith/docs/README.md\n@@ -1,2 +1,4 @@\n ```bash\n+echo hi\n ```\n"
	encoded := EncodeDiffToolHints(rawDiff, []string{"/home/smith/docs/README.md"})
	var got StructuredDiffHints
	if err := json.Unmarshal([]byte(encoded), &got); err != nil {
		t.Fatalf("unmarshal structured diff hints: %v", err)
	}
	if got.Kind != "diff" {
		t.Fatalf("kind = %q, want diff", got.Kind)
	}
	if got.Diff != rawDiff {
		t.Fatalf("diff mismatch:\ngot:  %q\nwant: %q", got.Diff, rawDiff)
	}
	if len(got.Files) != 1 || got.Files[0] != "/home/smith/docs/README.md" {
		t.Fatalf("files = %v, want [/home/smith/docs/README.md]", got.Files)
	}
}
