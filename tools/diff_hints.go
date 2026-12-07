package tools

import "encoding/json"

// StructuredDiffHints is the canonical JSON payload stored in ToolProgress.ToolHints
// for file-editing tools (ApplyPatch, FileCreate, FileReplace).
// Carrying raw unified diff + canonical file paths eliminates Markdown fence
// truncation and stripped-leading-slash heuristics across Web, HarmonyOS, and CLI.
type StructuredDiffHints struct {
	Kind  string   `json:"kind"`
	Diff  string   `json:"diff"`
	Files []string `json:"files,omitempty"`
}

// EncodeDiffToolHints marshals a structured diff hint JSON string.
// Returns "" when diff is empty.
func EncodeDiffToolHints(diff string, files []string) string {
	if diff == "" {
		return ""
	}
	b, err := json.Marshal(StructuredDiffHints{
		Kind:  "diff",
		Diff:  diff,
		Files: files,
	})
	if err != nil {
		return "```diff\n" + diff + "\n```"
	}
	return string(b)
}

// diffMetadata builds ToolResult.Metadata carrying both raw unified diff and
// canonical file paths (JSON-encoded under "diff_files").
func diffMetadata(diff string, files ...string) map[string]string {
	meta := map[string]string{"diff": diff}
	var clean []string
	seen := make(map[string]struct{}, len(files))
	for _, f := range files {
		if f == "" {
			continue
		}
		if _, ok := seen[f]; ok {
			continue
		}
		seen[f] = struct{}{}
		clean = append(clean, f)
	}
	if len(clean) > 0 {
		if b, err := json.Marshal(clean); err == nil {
			meta["diff_files"] = string(b)
		}
	}
	return meta
}
