package channel

import (
	"strings"
	"testing"

	"xbot/storage/common"
)

func TestExtractTurnChangedFilesAndFileDiff(t *testing.T) {
	recs := []common.IterationRecord{
		{
			Iteration: 1,
			Tools:     `[{"name":"FileReplace","label":"edit doc","status":"done","tool_hints":"{\"kind\":\"diff\",\"diff\":\"--- a/home/smith/docs/a.md\\n+++ b/home/smith/docs/a.md\\n@@ -1,3 +1,4 @@\\n line1\\n-old\\n+new1\\n+new2\\n line3\",\"files\":[\"/home/smith/docs/a.md\"]}"}]`,
		},
		{
			Iteration: 2,
			Tools:     `[{"name":"FileReplace","label":"edit doc again","status":"done","tool_hints":"{\"kind\":\"diff\",\"diff\":\"--- a/home/smith/docs/a.md\\n+++ b/home/smith/docs/a.md\\n@@ -10,2 +11,3 @@\\n tail\\n+extra\",\"files\":[\"/home/smith/docs/a.md\"]}"}]`,
		},
	}

	stats := ExtractTurnChangedFiles(recs)
	if len(stats) != 1 {
		t.Fatalf("expected 1 file stat, got %+v", stats)
	}
	if stats[0].Path != "/home/smith/docs/a.md" || stats[0].Added != 3 || stats[0].Removed != 1 {
		t.Fatalf("unexpected stat: %+v", stats[0])
	}

	diff := ExtractTurnFileDiff(recs, "/home/smith/docs/a.md")
	if !strings.Contains(diff, "+new2") || !strings.Contains(diff, "+extra") {
		t.Fatalf("expected merged hunks in ExtractTurnFileDiff, got:\n%s", diff)
	}
}
