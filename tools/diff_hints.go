package tools

import "encoding/json"

// DiffFileStat holds authoritative pre-truncation line addition/deletion counts
// for a single file inside a tool's unified diff.
type DiffFileStat struct {
	Path string `json:"path"`
	Adds int    `json:"adds"`
	Dels int    `json:"dels"`
}

// StructuredDiffHints is the canonical JSON payload stored in ToolProgress.ToolHints
// for file-editing tools (ApplyPatch, FileCreate, FileReplace).
// Carrying raw unified diff + canonical file paths + pre-truncation stats eliminates
// Markdown fence truncation, stripped-leading-slash heuristics, and truncated-line
// count mismatches across Web, HarmonyOS, and CLI.
type StructuredDiffHints struct {
	Kind      string         `json:"kind"`
	Diff      string         `json:"diff"`
	Files     []string       `json:"files,omitempty"`
	Adds      int            `json:"adds,omitempty"`
	Dels      int            `json:"dels,omitempty"`
	FileStats []DiffFileStat `json:"file_stats,omitempty"`
}

// EncodeDiffToolHints marshals a structured diff hint JSON string without explicit stats.
// Returns "" when diff is empty.
func EncodeDiffToolHints(diff string, files []string) string {
	return EncodeDiffToolHintsWithStats(diff, files, nil)
}

// EncodeDiffToolHintsWithStats marshals a structured diff hint JSON string carrying
// pre-truncation total and per-file (+adds, -dels) counts.
func EncodeDiffToolHintsWithStats(diff string, files []string, fileStats []DiffFileStat) string {
	if diff == "" {
		return ""
	}
	var totalAdds, totalDels int
	for _, st := range fileStats {
		totalAdds += st.Adds
		totalDels += st.Dels
	}
	b, err := json.Marshal(StructuredDiffHints{
		Kind:      "diff",
		Diff:      diff,
		Files:     files,
		Adds:      totalAdds,
		Dels:      totalDels,
		FileStats: fileStats,
	})
	if err != nil {
		return "```diff\n" + diff + "\n```"
	}
	return string(b)
}

// diffMetadataWithStats builds ToolResult.Metadata carrying raw unified diff,
// canonical file paths ("diff_files"), and authoritative pre-truncation per-file
// line counts ("diff_stats").
func diffMetadataWithStats(diff string, fileStats []DiffFileStat, files ...string) map[string]string {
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
	if len(fileStats) > 0 {
		if b, err := json.Marshal(fileStats); err == nil {
			meta["diff_stats"] = string(b)
		}
	}
	return meta
}
