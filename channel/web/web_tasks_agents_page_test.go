package web

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xbot/storage"
	"xbot/storage/common"
	"xbot/storage/sqlite"
)

func TestRESTTasksPaginationAndLogSlicing(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	store := sqlite.NewBackgroundTaskServiceFromDB(db)
	base := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		st := "done"
		if i == 2 {
			st = "running"
		}
		if err := store.UpsertBackgroundTask(common.BackgroundTaskRecord{
			ID:        "bg-" + string(rune('a'+i)),
			Kind:      "shell",
			Channel:   "web",
			ChatID:    "web-1",
			SenderID:  "user-1",
			Command:   "cmd-" + string(rune('a'+i)),
			Status:    st,
			StartedAt: base.Add(time.Duration(i) * time.Minute).Format(common.BgTaskTimeLayout),
			OutputTail: func() string {
				if i == 0 {
					return "alpha\nbeta\ngamma\ndelta"
				}
				return "out"
			}(),
		}); err != nil {
			t.Fatalf("seed task: %v", err)
		}
	}

	wc, _ := newTestWebChannel(t, db)
	setTestCurrentSession(wc, SessionSelector{Channel: "web", ChatID: "web-1"})
	wc.SetCallbacks(WebCallbacks{
		BackgroundTasksPage: func(senderID string, sel SessionSelector, q BackgroundTasksQuery) (BackgroundTasksPageResult, error) {
			ts, id, _ := strings.Cut(q.Cursor, "|")
			page, err := store.ListBackgroundTasks(common.BackgroundTaskListQuery{
				Channel: sel.Channel, ChatID: sel.ChatID, StatusFilter: q.Status, Limit: q.Limit,
				CursorStartedAt: ts, CursorID: id,
			})
			if err != nil {
				return BackgroundTasksPageResult{}, err
			}
			var res BackgroundTasksPageResult
			for _, r := range page.Running {
				res.RunningTasks = append(res.RunningTasks, WebBgTaskItem{ID: r.ID, Command: r.Command, Status: r.Status, StartedAt: r.StartedAt})
			}
			for _, r := range page.History {
				res.HistoryTasks = append(res.HistoryTasks, WebBgTaskItem{ID: r.ID, Command: r.Command, Status: r.Status, StartedAt: r.StartedAt})
			}
			res.TotalHistory = page.TotalHistory
			res.HasMore = page.HasMore
			res.NextCursor = page.NextCursor
			return res, nil
		},
		BackgroundTaskLog: func(senderID string, sel SessionSelector, taskID string, tail int, beforeOffset int64) (BackgroundTaskLogResult, error) {
			rec, _ := store.GetBackgroundTask(taskID)
			return BackgroundTaskLogResult{
				TaskID:        rec.ID,
				Command:       rec.Command,
				Status:        rec.Status,
				Content:       rec.OutputTail,
				TotalBytes:    int64(len(rec.OutputTail)),
				EndOffset:     int64(len(rec.OutputTail)),
				HasMoreBefore: false,
			}, nil
		},
	})

	rec1 := httptest.NewRecorder()
	wc.handleTasksListPOST(rec1, authedAPIRequest(http.MethodPost, "/api/tasks/list", []byte(`{"chat_id":"web-1","limit":1}`)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("page 1 status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	_, data1 := decodeAPIResponse(t, rec1)
	if len(data1["running_tasks"].([]any)) != 1 || len(data1["history_tasks"].([]any)) != 1 || data1["has_more"] != true {
		t.Fatalf("unexpected page 1: %#v", data1)
	}

	nextCursor := data1["next_cursor"].(string)
	rec2 := httptest.NewRecorder()
	wc.handleTasksListPOST(rec2, authedAPIRequest(http.MethodPost, "/api/tasks/list", []byte(`{"chat_id":"web-1","status":"history","limit":1,"cursor":"`+nextCursor+`"}`)))
	_, data2 := decodeAPIResponse(t, rec2)
	hist2 := data2["history_tasks"].([]any)
	if len(hist2) != 1 || hist2[0].(map[string]any)["id"] != "bg-a" || data2["has_more"] != false {
		t.Fatalf("unexpected page 2: %#v", data2)
	}

	logRec := httptest.NewRecorder()
	wc.handleTaskLogGET(logRec, authedAPIRequest(http.MethodGet, "/api/tasks/log?channel=web&chat_id=web-1&task_id=bg-a", nil))
	if logRec.Code != http.StatusOK {
		t.Fatalf("log status=%d body=%s", logRec.Code, logRec.Body.String())
	}
	_, logData := decodeAPIResponse(t, logRec)
	if logData["content"] != "alpha\nbeta\ngamma\ndelta" {
		t.Fatalf("unexpected log data: %#v", logData)
	}
}

func TestAgentsEndpoint_SessionScopedPagination(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	svc := sqlite.NewInteractiveAgentServiceFromDB(db)
	for _, r := range []sqlite.InteractiveAgentRecord{
		{AgentKey: "agent:web:web-1/r1:m", ParentChannel: "web", ParentChatID: "web-1", RoleName: "r1", Instance: "m", Status: sqlite.InteractiveAgentRunning},
		{AgentKey: "agent:web:web-1/r1:m/g1:m", ParentChannel: "web", ParentChatID: "web-1/r1:m", RoleName: "g1", Instance: "m", Status: sqlite.InteractiveAgentIdle},
		{AgentKey: "agent:web:web-1/r2:m", ParentChannel: "web", ParentChatID: "web-1", RoleName: "r2", Instance: "m", Status: sqlite.InteractiveAgentUnloaded},
	} {
		if err := svc.Upsert(r); err != nil {
			t.Fatalf("upsert: %v", err)
		}
	}

	wc, _ := newTestWebChannel(t, db)
	wc.SetCallbacks(WebCallbacks{
		SessionAgentsPage: func(q storage.SessionAgentsQuery) (storage.SessionAgentsPage, error) {
			return svc.ListSessionAgentsPage(q)
		},
	})

	rec := httptest.NewRecorder()
	wc.handleAgentActivity(rec, authedAPIRequest(http.MethodGet, "/api/agents?parent_channel=web&parent_chat_id=web-1&include_unloaded=true&status=history&limit=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	_, data := decodeAPIResponse(t, rec)
	if data["active_count"] != float64(1) || data["total_history"] != float64(2) || data["has_more"] != true {
		t.Fatalf("unexpected agent page payload: %#v", data)
	}
}
