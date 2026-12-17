package channel

import (
	"encoding/json"
	"testing"

	"xbot/storage/common"
)

func TestExtractTurnArtifacts_DedupAndFields(t *testing.T) {
	iter1Tools, _ := json.Marshal([]regionToolSnap{
		{
			Name:    "WriteArtifact",
			Label:   `WriteArtifact: {"content":"<!doctype html>..."}`,
			Status:  "done",
			Args:    `{"slug":"ferrite-prefill","title":"Ferrite v2 Prefill","summary":"Initial v1 diagram","file_name":"ferrite-prefill.html","content":"<!doctype html>"}`,
			Summary: "Artifact published (id=art-1, slug=ferrite-prefill, file=ferrite-prefill.html, kind=html, version=v1, request_feedback=false).",
		},
		{
			Name:    "WriteArtifact",
			Status:  "error",
			Args:    `{"slug":"failed-one","title":"Should Ignore","file_name":"bad.md"}`,
			Summary: "WriteArtifact failed: disk full",
		},
	})
	iter2Tools, _ := json.Marshal([]regionToolSnap{
		{
			Name:    "WriteArtifact",
			Label:   "WriteArtifact: Ferrite v2 Prefill — 混合调度",
			Status:  "done",
			Args:    `{"slug":"ferrite-prefill","title":"Ferrite v2 Prefill — 混合调度","summary":"v3 diagram with 6 panels","file_name":"ferrite-prefill.html","request_feedback":true}`,
			Summary: "Artifact published (id=art-1, slug=ferrite-prefill, file=ferrite-prefill.html, kind=html, version=v3, request_feedback=true).",
		},
		{
			Name:    "WriteArtifact",
			Status:  "done",
			Args:    `{"slug":"latency-chart","title":"Latency Chart","file_name":"latency.png"}`,
			Summary: "Artifact published (id=art-2, slug=latency-chart, file=latency.png, kind=image, version=v1, request_feedback=false).",
		},
	})

	recs := []common.IterationRecord{
		{Iteration: 1, Tools: string(iter1Tools)},
		{Iteration: 2, Tools: string(iter2Tools)},
	}

	got := ExtractTurnArtifacts(recs)
	if len(got) != 2 {
		t.Fatalf("expected 2 deduplicated artifacts, got %d: %+v", len(got), got)
	}
	if got[0].ID != "art-1" || got[0].Version != 3 || !got[0].RequestFeedback || got[0].Title != "Ferrite v2 Prefill — 混合调度" || got[0].Summary != "v3 diagram with 6 panels" || got[0].Kind != "html" {
		t.Fatalf("unexpected first artifact: %+v", got[0])
	}
	if got[1].ID != "art-2" || got[1].Kind != "image" || got[1].Version != 1 || got[1].RequestFeedback {
		t.Fatalf("unexpected second artifact: %+v", got[1])
	}

	// Verify MapIterationRecord normalizes legacy raw-JSON WriteArtifact label.
	mapped := MapIterationRecord(recs[0], true)
	if len(mapped.Tools) == 0 || mapped.Tools[0].Label != "WriteArtifact: Ferrite v2 Prefill" {
		t.Fatalf("expected normalized WriteArtifact label, got %q", mapped.Tools[0].Label)
	}
}
