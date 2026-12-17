package channel

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"xbot/protocol"
	"xbot/storage/common"
)

var writeArtifactSummaryRE = regexp.MustCompile(
	`Artifact published \(id=([^,\s)]+),\s*slug=([^,\s)]+),\s*file=(.+?),\s*kind=([^,\s)]+),\s*version=v(\d+),\s*request_feedback=(true|false)\)`,
)

type writeArtifactArgs struct {
	Slug            string `json:"slug"`
	Title           string `json:"title"`
	Summary         string `json:"summary"`
	FileName        string `json:"file_name"`
	RequestFeedback bool   `json:"request_feedback"`
}

func parseWriteArtifactArgs(raw string) (writeArtifactArgs, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return writeArtifactArgs{}, false
	}
	var out writeArtifactArgs
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return writeArtifactArgs{}, false
	}
	return out, true
}

// formatWriteArtifactLabel returns a clean pill label ("WriteArtifact: <title>")
// instead of dumping raw HTML/Markdown JSON args into the tool pill.
func formatWriteArtifactLabel(argsJSON string) string {
	args, ok := parseWriteArtifactArgs(argsJSON)
	if !ok {
		return ""
	}
	target := strings.TrimSpace(args.Title)
	if target == "" {
		target = strings.TrimSpace(args.FileName)
	}
	if target == "" {
		target = strings.TrimSpace(args.Slug)
	}
	if target == "" {
		return ""
	}
	return "WriteArtifact: " + truncateLabel(target, 120)
}

// ExtractTurnArtifacts aggregates compact WriteArtifact deliverable refs across
// all iteration records of a turn before foldView strips tool args/summaries.
// Repeated writes to the same artifact (by id or slug) within a turn are
// deduplicated, keeping the latest version and metadata.
func ExtractTurnArtifacts(recs []common.IterationRecord) []protocol.TurnArtifactRef {
	if len(recs) == 0 {
		return nil
	}
	var order []string
	byKey := make(map[string]*protocol.TurnArtifactRef)

	for _, rec := range recs {
		snaps := parseRegionTools(rec)
		for _, t := range snaps {
			if t.Name != "WriteArtifact" {
				continue
			}
			status := strings.ToLower(strings.TrimSpace(t.Status))
			if status == "error" || status == "killed" || status == "aborted" || status == "cancelled" {
				continue
			}

			var ref protocol.TurnArtifactRef
			if m := writeArtifactSummaryRE.FindStringSubmatch(t.Summary); len(m) == 7 {
				ref.ID = strings.TrimSpace(m[1])
				ref.Slug = strings.TrimSpace(m[2])
				ref.FileName = strings.TrimSpace(m[3])
				ref.Kind = strings.TrimSpace(m[4])
				if v, err := strconv.Atoi(m[5]); err == nil {
					ref.Version = v
				}
				ref.RequestFeedback = m[6] == "true"
			}
			if args, ok := parseWriteArtifactArgs(t.Args); ok {
				if ref.Slug == "" {
					ref.Slug = strings.TrimSpace(args.Slug)
				}
				if ref.FileName == "" {
					ref.FileName = strings.TrimSpace(args.FileName)
				}
				ref.Title = strings.TrimSpace(args.Title)
				ref.Summary = strings.TrimSpace(args.Summary)
				if !ref.RequestFeedback {
					ref.RequestFeedback = args.RequestFeedback
				}
			}
			if ref.ID == "" && ref.Slug == "" && ref.FileName == "" && ref.Title == "" {
				continue
			}
			if ref.Title == "" {
				if ref.FileName != "" {
					ref.Title = ref.FileName
				} else {
					ref.Title = ref.Slug
				}
			}

			key := ref.ID
			if key == "" {
				key = "slug:" + ref.Slug
			}
			if key == "slug:" {
				key = "file:" + ref.FileName
			}

			if existing, ok := byKey[key]; ok {
				// Update to latest version/metadata written in this turn.
				if ref.ID != "" {
					existing.ID = ref.ID
				}
				if ref.Slug != "" {
					existing.Slug = ref.Slug
				}
				if ref.Title != "" {
					existing.Title = ref.Title
				}
				if ref.Summary != "" {
					existing.Summary = ref.Summary
				}
				if ref.FileName != "" {
					existing.FileName = ref.FileName
				}
				if ref.Kind != "" {
					existing.Kind = ref.Kind
				}
				if ref.Version > existing.Version {
					existing.Version = ref.Version
				}
				existing.RequestFeedback = ref.RequestFeedback
			} else {
				cp := ref
				byKey[key] = &cp
				order = append(order, key)
			}
		}
	}

	if len(order) == 0 {
		return nil
	}
	out := make([]protocol.TurnArtifactRef, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	return out
}
