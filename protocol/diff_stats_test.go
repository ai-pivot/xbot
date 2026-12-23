package protocol

import "testing"

func TestComputeToolDiffStats(t *testing.T) {
	tests := []struct {
		name      string
		tool      string
		toolHints string
		detail    string
		args      string
		wantAdds  int
		wantDels  int
	}{
		{
			name:     "non-edit tool ignored",
			tool:     "Read",
			detail:   "@@ -1,2 +1,2 @@\n-old\n+new\n",
			wantAdds: 0,
			wantDels: 0,
		},
		{
			name:      "unified diff in tool_hints",
			tool:      "ApplyPatch",
			toolHints: "--- a/foo.go\n+++ b/foo.go\n@@ -1,3 +1,4 @@\n ctx\n-old\n+new1\n+new2\n",
			wantAdds:  2,
			wantDels:  1,
		},
		{
			name:     "codex begin patch in args JSON",
			tool:     "ApplyPatch",
			args:     `{"patch":"*** Begin Patch\n*** Update File: a.py\n@@\n-x = 1\n+x = 2\n+y = 3\n*** End Patch"}`,
			wantAdds: 2,
			wantDels: 1,
		},
		{
			name:     "file replace old_string/new_string",
			tool:     "FileReplace",
			args:     `{"path":"a.ts","old_string":"a\nb\n","new_string":"a\nb\nc\nd\n"}`,
			wantAdds: 4,
			wantDels: 2,
		},
		{
			name:     "file create content",
			tool:     "FileCreate",
			args:     `{"path":"new.rs","content":"fn main() {\n    println!(\"hi\");\n}\n"}`,
			wantAdds: 3,
			wantDels: 0,
		},
		{
			name:      "structured JSON diff hints with authoritative pre-truncation stats",
			tool:      "ApplyPatch",
			toolHints: `{"kind":"diff","diff":"--- a/app.tsx\n+++ b/app.tsx\n@@ -1,3 +1,5 @@\n-old\n+new\n... (300 more lines truncated)","files":["/app.tsx"],"adds":320,"dels":145,"file_stats":[{"path":"/app.tsx","adds":320,"dels":145}]}`,
			wantAdds:  320,
			wantDels:  145,
		},
		{
			name:      "legacy JSON diff hints without stats recovers truncated pure-del + pure-add hunks",
			tool:      "ApplyPatch",
			toolHints: `{"kind":"diff","diff":"--- a/page.tsx\n+++ b/page.tsx\n@@ -1,548 +0,0 @@\n-line1\n-line2\n... (351 more lines truncated)\n--- a/page.tsx\n+++ b/page.tsx\n@@ -0,0 +1,523 @@\n+line1\n+line2\n... (326 more lines truncated)","files":["/page.tsx"]}`,
			args:      `{"patch":"*** Begin Patch\n*** Delete File: /page.tsx\n*** Add File: /page.tsx\n+line1\n+line2\n*** End Patch"}`,
			wantAdds:  523,
			wantDels:  548,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			adds, dels := ComputeToolDiffStats(tc.tool, tc.toolHints, tc.detail, tc.args)
			if adds != tc.wantAdds || dels != tc.wantDels {
				t.Fatalf("ComputeToolDiffStats(%q) = (+%d, -%d), want (+%d, -%d)",
					tc.tool, adds, dels, tc.wantAdds, tc.wantDels)
			}
		})
	}
}
