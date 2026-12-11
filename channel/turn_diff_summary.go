package channel

import (
	"encoding/json"
	"strings"

	"xbot/protocol"
	"xbot/storage/common"
)

type structuredDiffHintPayload struct {
	Kind  string   `json:"kind"`
	Diff  string   `json:"diff"`
	Files []string `json:"files"`
}

type parsedUnifiedFile struct {
	path    string
	added   int
	removed int
	lines   []string
}

func extractDiffTextFromHints(hints string) (string, []string) {
	trimmed := strings.TrimSpace(hints)
	if trimmed == "" {
		return "", nil
	}
	if strings.HasPrefix(trimmed, "{") {
		var p structuredDiffHintPayload
		if err := json.Unmarshal([]byte(trimmed), &p); err == nil && p.Kind == "diff" && p.Diff != "" {
			return p.Diff, p.Files
		}
	}
	const openFence = "```diff\n"
	if idx := strings.Index(trimmed, openFence); idx >= 0 {
		body := trimmed[idx+len(openFence):]
		if end := strings.LastIndex(body, "\n```"); end >= 0 {
			return body[:end], nil
		}
		return body, nil
	}
	if strings.Contains(trimmed, "\n@@ ") || strings.HasPrefix(trimmed, "--- ") || strings.HasPrefix(trimmed, "@@ ") {
		return trimmed, nil
	}
	return "", nil
}

func normalizeTurnDiffPath(raw string, known []string) string {
	p := strings.TrimSpace(raw)
	if strings.HasPrefix(p, "b/") || strings.HasPrefix(p, "a/") {
		p = p[2:]
	}
	if p == "" || p == "/dev/null" {
		return ""
	}
	if strings.HasPrefix(p, "/") {
		return p
	}
	for _, kp := range known {
		if strings.HasPrefix(kp, "/") && strings.TrimLeft(kp, "/") == p {
			return kp
		}
	}
	for _, root := range []string{"home/", "Users/", "root/", "tmp/", "var/", "etc/", "opt/", "usr/", "workspace/", "mnt/", "srv/"} {
		if strings.HasPrefix(p, root) {
			return "/" + p
		}
	}
	return p
}

func parseUnifiedDiffFiles(diff string, known []string) []parsedUnifiedFile {
	var files []parsedUnifiedFile
	var cur *parsedUnifiedFile
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "+++ ") {
			p := normalizeTurnDiffPath(strings.TrimPrefix(line, "+++ "), known)
			if p == "" && len(known) == 1 {
				p = known[0]
			}
			files = append(files, parsedUnifiedFile{path: p})
			cur = &files[len(files)-1]
			continue
		}
		if strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "diff ") || strings.HasPrefix(line, "index ") {
			continue
		}
		if cur == nil {
			continue
		}
		if strings.HasPrefix(line, "@@ ") {
			cur.lines = append(cur.lines, line)
		} else if strings.HasPrefix(line, "+") {
			cur.added++
			cur.lines = append(cur.lines, line)
		} else if strings.HasPrefix(line, "-") {
			cur.removed++
			cur.lines = append(cur.lines, line)
		} else if strings.HasPrefix(line, " ") {
			cur.lines = append(cur.lines, line)
		}
	}
	return files
}

// ExtractTurnChangedFiles aggregates compact per-file (+added/-removed) stats
// across all iteration records of a turn before foldView strips tool_hints.
func ExtractTurnChangedFiles(recs []common.IterationRecord) []protocol.ChangedFileStat {
	if len(recs) == 0 {
		return nil
	}
	var order []string
	byPath := make(map[string]*protocol.ChangedFileStat)

	for _, rec := range recs {
		snaps := parseRegionTools(rec)
		for _, t := range snaps {
			diffText, known := extractDiffTextFromHints(t.ToolHints)
			if diffText == "" {
				diffText, known = extractDiffTextFromHints(t.Detail)
			}
			if diffText == "" {
				continue
			}
			for _, f := range parseUnifiedDiffFiles(diffText, known) {
				if f.path == "" || (f.added == 0 && f.removed == 0) {
					continue
				}
				if existing, ok := byPath[f.path]; ok {
					existing.Added += f.added
					existing.Removed += f.removed
				} else {
					stat := &protocol.ChangedFileStat{
						Path:    f.path,
						Added:   f.added,
						Removed: f.removed,
					}
					byPath[f.path] = stat
					order = append(order, f.path)
				}
			}
		}
	}

	if len(order) == 0 {
		return nil
	}
	out := make([]protocol.ChangedFileStat, 0, len(order))
	for _, p := range order {
		out = append(out, *byPath[p])
	}
	return out
}

// ExtractTurnFileDiff reconstructs the concatenated unified diff for targetPath
// across all iteration records of a turn (used by GET /api/turn-diff to hydrate
// folded historical turns on demand).
func ExtractTurnFileDiff(recs []common.IterationRecord, targetPath string) string {
	targetNorm := strings.TrimLeft(strings.TrimSpace(targetPath), "/")
	if targetNorm == "" || len(recs) == 0 {
		return ""
	}
	var chunks []string
	for _, rec := range recs {
		snaps := parseRegionTools(rec)
		for _, t := range snaps {
			diffText, known := extractDiffTextFromHints(t.ToolHints)
			if diffText == "" {
				diffText, known = extractDiffTextFromHints(t.Detail)
			}
			if diffText == "" {
				continue
			}
			for _, f := range parseUnifiedDiffFiles(diffText, known) {
				if f.path == "" || len(f.lines) == 0 {
					continue
				}
				fNorm := strings.TrimLeft(f.path, "/")
				if fNorm == targetNorm || strings.HasSuffix(fNorm, "/"+targetNorm) || strings.HasSuffix(targetNorm, "/"+fNorm) {
					var b strings.Builder
					b.WriteString("--- a/")
					b.WriteString(fNorm)
					b.WriteString("\n+++ b/")
					b.WriteString(fNorm)
					b.WriteByte('\n')
					b.WriteString(strings.Join(f.lines, "\n"))
					chunks = append(chunks, b.String())
				}
			}
		}
	}
	return strings.Join(chunks, "\n")
}
