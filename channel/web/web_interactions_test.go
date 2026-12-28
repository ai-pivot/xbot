package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"xbot/bus"
	"xbot/protocol"
	"xbot/storage/sqlite"
)

func newTestInteractionsChannel(t *testing.T) (*WebChannel, *sqlite.InteractionService) {
	t.Helper()
	dir := t.TempDir()
	db, err := sqlite.Open(filepath.Join(dir, "xbot.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	svc := sqlite.NewInteractionService(db, filepath.Join(dir, "artifacts"))

	wc := &WebChannel{
		hub: newHub(),
		callbacks: WebCallbacks{
			Interactions: &InteractionCallbacks{
				ListAsks:            svc.ListAsks,
				CountPendingAsks:    svc.CountPendingAsks,
				GetAsk:              svc.GetAsk,
				RespondAsk:          svc.RespondAsk,
				ListArtifacts:       svc.ListArtifacts,
				GetArtifact:         svc.GetArtifact,
				ListRevisions:       svc.ListArtifactRevisions,
				ResolveArtifactPath: svc.ResolveArtifactDiskPath,
				UpdateReviewStatus:  svc.UpdateArtifactReviewStatus,
				DeleteArtifact:      svc.DeleteArtifact,
				ListComments:        svc.ListReviewComments,
				CreateComment:       svc.CreateReviewComment,
				UpdateComment:       svc.UpdateReviewComment,
				DeleteComment:       svc.DeleteReviewComment,
				SubmitComments:      svc.SubmitReviewComments,
			},
		},
	}
	return wc, svc
}

func TestWebInteractions_ArtifactsContentAndCSP(t *testing.T) {
	wc, svc := newTestInteractionsChannel(t)

	art, err := svc.UpsertArtifact(sqlite.UpsertArtifactInput{
		Channel:         "web",
		ChatID:          "web-1",
		Slug:            "flamegraph",
		Title:           "Flamegraph",
		FileName:        "flamegraph.html",
		Content:         []byte("<html><body><h1>Flame</h1></body></html>"),
		RequestFeedback: true,
	})
	if err != nil {
		t.Fatalf("UpsertArtifact: %v", err)
	}

	// List artifacts
	recList := httptest.NewRecorder()
	wc.handleArtifacts(recList, authedAPIRequest(http.MethodGet, "/api/artifacts?channel=web&chat_id=web-1", nil))
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /api/artifacts status=%d body=%s", recList.Code, recList.Body.String())
	}
	if !strings.Contains(recList.Body.String(), "flamegraph.html") {
		t.Fatalf("list missing flamegraph.html: %s", recList.Body.String())
	}

	// Stream content with strict sandbox CSP header for HTML
	recContent := httptest.NewRecorder()
	wc.handleArtifactByID(recContent, authedAPIRequest(http.MethodGet, "/api/artifacts/"+art.ID+"/content?inline=1", nil))
	if recContent.Code != http.StatusOK {
		t.Fatalf("GET content status=%d body=%s", recContent.Code, recContent.Body.String())
	}
	if csp := recContent.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "frame-ancestors 'self'") {
		t.Fatalf("HTML artifact missing sandbox/frame-ancestors CSP header, got %q", csp)
	}
	if xfo := recContent.Header().Get("X-Frame-Options"); xfo != "SAMEORIGIN" {
		t.Fatalf("HTML artifact X-Frame-Options = %q, want SAMEORIGIN", xfo)
	}
	if !strings.Contains(recContent.Body.String(), "<h1>Flame</h1>") {
		t.Fatalf("unexpected content body: %s", recContent.Body.String())
	}
}

func TestWebInteractions_AskAndReviewCommentsCRUD(t *testing.T) {
	wc, svc := newTestInteractionsChannel(t)

	ask, err := svc.CreateAsk(protocol.AskCard{
		Channel: "web",
		ChatID:  "web-1",
		Title:   "Approve Deploy",
		Prompt:  "Restart xbot-server?",
		Mode:    "single",
		Options: []protocol.AskOption{{ID: "yes", Label: "Yes", Recommended: true}},
	})
	if err != nil {
		t.Fatalf("CreateAsk: %v", err)
	}

	// GET /api/asks
	rec := httptest.NewRecorder()
	wc.handleAsks(rec, authedAPIRequest(http.MethodGet, "/api/asks?status=pending", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), ask.ID) {
		t.Fatalf("GET /api/asks code=%d body=%s", rec.Code, rec.Body.String())
	}

	// POST /api/asks/{id}/respond (dismiss so dispatchUserMessage isn't required in bare unit test)
	recResp := httptest.NewRecorder()
	wc.handleAskByID(recResp, authedAPIRequest(http.MethodPost, "/api/asks/"+ask.ID+"/respond", []byte(`{"action":"dismiss"}`)))
	if recResp.Code != http.StatusOK || !strings.Contains(recResp.Body.String(), `"dismissed"`) {
		t.Fatalf("POST respond code=%d body=%s", recResp.Code, recResp.Body.String())
	}

	// POST /api/review-comments for code_diff
	recCmt := httptest.NewRecorder()
	wc.handleReviewComments(recCmt, authedAPIRequest(http.MethodPost, "/api/review-comments", []byte(`{
		"channel":"web",
		"chat_id":"web-1",
		"target_type":"code_diff",
		"target_id":"turn:9:serverapp/api.go",
		"target_version":9,
		"file_path":"serverapp/api.go",
		"anchor_type":"line_range",
		"anchor":{"line_start":84,"line_end":84,"side":"new"},
		"body":"Use atomic rename"
	}`)))
	if recCmt.Code != http.StatusCreated {
		t.Fatalf("POST review-comment code=%d body=%s", recCmt.Code, recCmt.Body.String())
	}
	var createdResp struct {
		OK   bool `json:"ok"`
		Data struct {
			Comment protocol.ReviewComment `json:"comment"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recCmt.Body.Bytes(), &createdResp); err != nil || createdResp.Data.Comment.ID == "" {
		t.Fatalf("decode created comment: %v body=%s", err, recCmt.Body.String())
	}

	// PATCH comment body
	recPatch := httptest.NewRecorder()
	wc.handleReviewCommentSubpath(recPatch, authedAPIRequest(http.MethodPatch, "/api/review-comments/"+createdResp.Data.Comment.ID, []byte(`{"body":"Use atomic temp + os.Rename"}`)))
	if recPatch.Code != http.StatusOK || !strings.Contains(recPatch.Body.String(), "os.Rename") {
		t.Fatalf("PATCH comment code=%d body=%s", recPatch.Code, recPatch.Body.String())
	}

	// DELETE comment
	recDel := httptest.NewRecorder()
	wc.handleReviewCommentSubpath(recDel, authedAPIRequest(http.MethodDelete, "/api/review-comments/"+createdResp.Data.Comment.ID, nil))
	if recDel.Code != http.StatusOK {
		t.Fatalf("DELETE comment code=%d body=%s", recDel.Code, recDel.Body.String())
	}
}

func TestWebInteractions_AskConfirmDispatchesStructuredNotificationEnvelope(t *testing.T) {
	wc, svc := newTestInteractionsChannel(t)
	wc.msgBus = bus.NewMessageBus()

	ask, err := svc.CreateAsk(protocol.AskCard{
		Channel: "web",
		ChatID:  "web-1",
		Title:   "选择评测后端",
		Prompt:  "E2B FD 耗尽，怎么继续？",
		Mode:    "single",
		Options: []protocol.AskOption{
			{ID: "docker", Label: "先用 docker 后端跑一版 v4 评测", Recommended: true},
		},
	})
	if err != nil {
		t.Fatalf("CreateAsk: %v", err)
	}

	rec := httptest.NewRecorder()
	wc.handleAskByID(rec, authedAPIRequest(http.MethodPost, "/api/asks/"+ask.ID+"/respond", []byte(`{
		"action": "confirm",
		"selected_ids": ["docker"],
		"free_text": "保留日志"
	}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST respond status=%d body=%s", rec.Code, rec.Body.String())
	}

	var captured bus.InboundMessage
	select {
	case captured = <-wc.msgBus.Inbound:
	default:
		t.Fatalf("expected inbound message on msgBus")
	}

	rawEnv := captured.Metadata[protocol.MetadataNotificationPayload]
	env, ok := protocol.ParseNotificationEnvelope(rawEnv)
	if !ok || env == nil || len(env.Items) != 1 {
		t.Fatalf("expected structured NotificationEnvelope in inbound metadata, got %q", rawEnv)
	}
	it := env.Items[0]
	if it.Kind != protocol.NotifyAskAnswer || it.ID != ask.ID || it.Title != "选择评测后端" {
		t.Fatalf("unexpected ask_answer item: %+v", it)
	}
	if len(it.Selected) != 1 || it.Selected[0] != "先用 docker 后端跑一版 v4 评测" || it.Note != "保留日志" {
		t.Fatalf("unexpected selected/note: %+v", it)
	}
}
