package protocol

import (
	"encoding/json"
	"strings"
)

// ComputeToolDiffStats extracts compact (+adds, -dels) line counts for file-editing
// tools so collapsed tool pills (including folded history turns) can display +N -M
// badges without loading full tool detail payloads.
func ComputeToolDiffStats(name, toolHints, detail, args string) (int, int) {
	switch name {
	case "ApplyPatch", "Edit", "FileReplace", "FileCreate":
	default:
		return 0, 0
	}
	if a, d := countUnifiedDiffLines(toolHints); a > 0 || d > 0 {
		return a, d
	}
	if a, d := countUnifiedDiffLines(detail); a > 0 || d > 0 {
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
	inHunk := false
	adds, dels := 0, 0
	for _, line := range strings.Split(src, "\n") {
		if strings.HasPrefix(line, "@@") {
			inHunk = true
			continue
		}
		if strings.HasPrefix(line, "diff --git ") || strings.HasPrefix(line, "```") {
			inHunk = false
			continue
		}
		if !inHunk {
			continue
		}
		if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
			adds++
		} else if strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---") {
			dels++
		}
	}
	return adds, dels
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
