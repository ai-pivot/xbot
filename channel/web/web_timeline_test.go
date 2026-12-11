package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"xbot/storage"
)

func TestHandleHistoryAndTimelineEndpoints(t *testing.T) {
	db := newTestDB(t)
	wc, _ := newTestWebChannel(t, db)
	if _, err := db.Conn().Exec("INSERT INTO tenants (channel, chat_id) VALUES (?, ?)", "web", "web-1"); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	sampleBlocks := []storage.TimelineBlock{
		{Seq: 1, TurnID: 1, BlockKind: storage.TimelineBlockUser, Iteration: 0, SummaryJSON: `{"text":"hi"}`, CreatedAt: now},
		{Seq: 2, TurnID: 1, BlockKind: storage.TimelineBlockAssistantIter, Iteration: 1, SummaryJSON: `{"iter":1}`, DetailJSON: `{"full":"detail-2"}`, CreatedAt: now},
		{Seq: 3, TurnID: 1, BlockKind: storage.TimelineBlockAssistantReply, Iteration: 0, SummaryJSON: `{"text":"done"}`, CreatedAt: now},
	}

	wc.SetCallbacks(WebCallbacks{
		Timeline: func(sel SessionSelector, q TimelineQuery) (TimelinePage, error) {
			if sel.Channel != "web" || sel.ChatID != "web-1" {
				t.Fatalf("unexpected selector %+v", sel)
			}
			if q.AfterSeq > 0 {
				var out []storage.TimelineBlock
				for _, b := range sampleBlocks {
					if b.Seq > q.AfterSeq {
						out = append(out, b)
					}
				}
				return TimelinePage{Blocks: out, HasMore: false, HeadSeq: 3}, nil
			}
			return TimelinePage{Blocks: sampleBlocks[:2], HasMore: true, HeadSeq: 3}, nil
		},
		TimelineDetail: func(sel SessionSelector, seq int64) (*storage.TimelineBlock, bool, error) {
			if sel.Channel != "web" || sel.ChatID != "web-1" {
				t.Fatalf("unexpected selector %+v", sel)
			}
			for i := range sampleBlocks {
				if sampleBlocks[i].Seq == seq {
					blk := sampleBlocks[i]
					return &blk, true, nil
				}
			}
			return nil, false, nil
		},
	})

	// /api/history exposes non-empty server_epoch even when HistorySnapshot is nil.
	histRec := httptest.NewRecorder()
	wc.handleHistory(histRec, authedAPIRequest(http.MethodPost, "/api/history", []byte(`{"channel":"web","chat_id":"web-1"}`)))
	if histRec.Code != http.StatusOK {
		t.Fatalf("/api/history status = %d, want 200 (body=%s)", histRec.Code, histRec.Body.String())
	}
	_, histData := decodeAPIResponse(t, histRec)
	if histData["server_epoch"] != ServerEpoch() || ServerEpoch() == "" {
		t.Fatalf("/api/history server_epoch = %v, want %q", histData["server_epoch"], ServerEpoch())
	}

	// GET /api/timeline backward page.
	getRec := httptest.NewRecorder()
	wc.handleTimeline(getRec, authedAPIRequest(http.MethodGet, "/api/timeline?channel=web&chat_id=web-1&before_seq=3&limit=2", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/timeline status = %d, want 200 (body=%s)", getRec.Code, getRec.Body.String())
	}
	var getPayload struct {
		Blocks      []storage.TimelineBlock `json:"blocks"`
		HasMore     bool                    `json:"has_more"`
		HeadSeq     int64                   `json:"head_seq"`
		ServerEpoch string                  `json:"server_epoch"`
	}
	env := decodeAPIData(t, getRec.Body, &getPayload)
	if !env.OK || len(getPayload.Blocks) != 2 || !getPayload.HasMore || getPayload.HeadSeq != 3 || getPayload.ServerEpoch != ServerEpoch() {
		t.Fatalf("GET /api/timeline env=%+v payload = %+v", env, getPayload)
	}

	// GET /api/timeline incremental after_seq.
	afterRec := httptest.NewRecorder()
	wc.handleTimeline(afterRec, authedAPIRequest(http.MethodGet, "/api/timeline?channel=web&chat_id=web-1&after_seq=1&limit=10", nil))
	if afterRec.Code != http.StatusOK {
		t.Fatalf("GET /api/timeline after_seq status = %d, want 200", afterRec.Code)
	}
	var afterPayload struct {
		Blocks []storage.TimelineBlock `json:"blocks"`
	}
	decodeAPIData(t, afterRec.Body, &afterPayload)
	if len(afterPayload.Blocks) != 2 || afterPayload.Blocks[0].Seq != 2 || afterPayload.Blocks[1].Seq != 3 {
		t.Fatalf("after_seq blocks = %+v, want seq 2..3", afterPayload.Blocks)
	}

	// GET /api/timeline/{seq} & POST /api/timeline/detail found + 404.
	detailGetRec := httptest.NewRecorder()
	detailGetReq := authedAPIRequest(http.MethodGet, "/api/timeline/2?channel=web&chat_id=web-1", nil)
	detailGetReq.SetPathValue("seq", "2")
	wc.handleTimelineDetail(detailGetRec, detailGetReq)
	if detailGetRec.Code != http.StatusOK {
		t.Fatalf("GET /api/timeline/2 status = %d, want 200 (body=%s)", detailGetRec.Code, detailGetRec.Body.String())
	}
	var detailPayload struct {
		Block storage.TimelineBlock `json:"block"`
	}
	detailEnv := decodeAPIData(t, detailGetRec.Body, &detailPayload)
	if !detailEnv.OK || detailPayload.Block.DetailJSON != `{"full":"detail-2"}` {
		t.Fatalf("GET detail env=%+v block = %+v", detailEnv, detailPayload.Block)
	}

	postRec := httptest.NewRecorder()
	wc.handleTimelineDetail(postRec, authedAPIRequest(http.MethodPost, "/api/timeline/detail", []byte(`{"channel":"web","chat_id":"web-1","seq":2}`)))
	if postRec.Code != http.StatusOK {
		t.Fatalf("POST /api/timeline/detail status = %d, want 200", postRec.Code)
	}

	missRec := httptest.NewRecorder()
	missReq := authedAPIRequest(http.MethodGet, "/api/timeline/999?channel=web&chat_id=web-1", nil)
	missReq.SetPathValue("seq", "999")
	wc.handleTimelineDetail(missRec, missReq)
	if missRec.Code != http.StatusNotFound {
		t.Fatalf("missing timeline seq status = %d, want 404", missRec.Code)
	}

	// Mutually exclusive before_seq and after_seq -> 400.
	badRec := httptest.NewRecorder()
	wc.handleTimeline(badRec, authedAPIRequest(http.MethodGet, "/api/timeline?channel=web&chat_id=web-1&before_seq=5&after_seq=1", nil))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("conflicting cursors status = %d, want 400", badRec.Code)
	}
}
