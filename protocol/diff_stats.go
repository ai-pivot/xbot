package protocol

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

var hunkHeaderRE = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

type structuredDiffHintsPayload struct {
	Kind      string `json:"kind"`
	Diff      string `json:"diff"`
	Adds      int    `json:"adds"`
	Dels      int    `json:"dels"`
	FileStats []struct {
		Adds int `json:"adds"`
		Dels int `json:"dels"`
	} `json:"file_stats"`
}

// ComputeToolDiffStats extracts compact (+adds, -dels) line counts for file-editing
// tools so collapsed tool pills (including folded history turns) can display +N -M
// badges without loading full tool detail payloads.
func ComputeToolDiffStats(name, toolHints, detail, args string) (int, int) {
	switch name {
	case "ApplyPatch", "Edit", "FileReplace", "FileCreate":
	default:
		return 0, 0
	}
	if a, d := countDiffHints(toolHints); a > 0 || d > 0 {
		return a, d
	}
	if a, d := countDiffHints(detail); a > 0 || d > 0 {
		return a, d
	}
	if args == "" {
		return 0, 0
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(args), &obj); err != nil {
		return countCodexPatchLines(args)
	}
	if patch, ok := obj["patch"].(string); ok && patch != "" {
		if a, d := countCodexPatchLines(patch); a > 0 || d > 0 {
			return a, d
		}
	}
	if input, ok := obj["input"].(string); ok && strings.Contains(input, "*** Begin Patch") {
		if a, d := countCodexPatchLines(input); a > 0 || d > 0 {
			return a, d
		}
	}
	if name == "FileCreate" {
		if content, ok := obj["content"].(string); ok && content != "" {
			return countLines(content), 0
		}
	}
	oldStr, hasOld := obj["old_string"].(string)
	newStr, hasNew := obj["new_string"].(string)
	if hasOld || hasNew {
		return countLines(newStr), countLines(oldStr)
	}
	return 0, 0
}

// countDiffHints extracts (+adds, -dels) from either:
//  1. Structured JSON hints (`{"kind":"diff","diff":...,"adds":...,"dels":...,"file_stats":[...]}`)
//  2. Raw or Markdown-fenced unified diff text.
func countDiffHints(src string) (int, int) {
	trimmed := strings.TrimSpace(src)
	if trimmed == "" {
		return 0, 0
	}
	if strings.HasPrefix(trimmed, "{") {
		var payload structuredDiffHintsPayload
		if err := json.Unmarshal([]byte(trimmed), &payload); err == nil && payload.Kind == "diff" {
			if payload.Adds > 0 || payload.Dels > 0 {
				return payload.Adds, payload.Dels
			}
			if len(payload.FileStats) > 0 {
				adds, dels := 0, 0
				for _, fs := range payload.FileStats {
					adds += fs.Adds
					dels += fs.Dels
				}
				if adds > 0 || dels > 0 {
					return adds, dels
				}
			}
			return countUnifiedDiffLines(payload.Diff)
		}
	}
	return countUnifiedDiffLines(src)
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n") + 1
	if strings.HasSuffix(s, "\n") {
		n--
	}
	return n
}

func countUnifiedDiffLines(src string) (int, int) {
	if src == "" || (!strings.Contains(src, "@@") && !strings.Contains(src, "+++ ")) {
		return 0, 0
	}

	type fileSection struct {
		adds, dels      int
		hunkCount       int
		singleOldCount  int
		singleNewCount  int
		hasTruncateLine bool
	}

	var sections []*fileSection
	var cur *fileSection
	ensureSection := func() *fileSection {
		if cur == nil {
			cur = &fileSection{}
			sections = append(sections, cur)
		}
		return cur
	}

	inHunk := false
	for _, line := range strings.Split(src, "\n") {
		if strings.HasPrefix(line, "+++ ") {
			cur = &fileSection{}
			sections = append(sections, cur)
			inHunk = false
			continue
		}
		if strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "diff --git ") || strings.HasPrefix(line, "```") {
			inHunk = false
			continue
		}
		if strings.HasPrefix(line, "@@") {
			sec := ensureSection()
			inHunk = true
			sec.hunkCount++
			if sec.hunkCount == 1 {
				if m := hunkHeaderRE.FindStringSubmatch(line); m != nil {
					sec.singleOldCount = parseHunkCount(m[1], m[2])
					sec.singleNewCount = parseHunkCount(m[3], m[4])
				}
			}
			continue
		}
		if !inHunk {
			continue
		}
		if strings.HasPrefix(line, "... (") && strings.HasSuffix(line, "more lines truncated)") {
			ensureSection().hasTruncateLine = true
			continue
		}
		if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
			ensureSection().adds++
		} else if strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---") {
			ensureSection().dels++
		}
	}

	totalAdds, totalDels := 0, 0
	for _, sec := range sections {
		adds, dels := sec.adds, sec.dels
		// For legacy diffs truncated at 200 lines before pre-truncation stats existed:
		// pure-add (@@ -0,0 +1,N @@) and pure-del (@@ -1,M +0,0 @@) single-hunk files
		// carry their exact line count in the hunk header.
		if sec.hasTruncateLine && sec.hunkCount == 1 {
			if sec.singleOldCount == 0 && sec.singleNewCount > adds && dels == 0 {
				adds = sec.singleNewCount
			} else if sec.singleNewCount == 0 && sec.singleOldCount > dels && adds == 0 {
				dels = sec.singleOldCount
			}
		}
		totalAdds += adds
		totalDels += dels
	}
	return totalAdds, totalDels
}

func parseHunkCount(startStr, countStr string) int {
	if countStr != "" {
		n, _ := strconv.Atoi(countStr)
		return n
	}
	// Unified diff omits ",count" when count is 1 (unless start is 0, e.g. -0).
	if startStr == "0" {
		return 0
	}
	return 1
}

func countCodexPatchLines(src string) (int, int) {
	if !strings.Contains(src, "*** Begin Patch") {
		return 0, 0
	}
	adds, dels := 0, 0
	inFile := false
	for _, line := range strings.Split(src, "\n") {
		if strings.HasPrefix(line, "*** Add File:") || strings.HasPrefix(line, "*** Update File:") || strings.HasPrefix(line, "*** Delete File:") {
			inFile = true
			continue
		}
		if strings.HasPrefix(line, "*** End Patch") {
			break
		}
		if !inFile || strings.HasPrefix(line, "@@") || strings.HasPrefix(line, "*** ") {
			continue
		}
		if strings.HasPrefix(line, "+") {
			adds++
		} else if strings.HasPrefix(line, "-") {
			dels++
		}
	}
	return adds, dels
}
