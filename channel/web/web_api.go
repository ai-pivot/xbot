package web

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"xbot/internal/sessionaddr"

	log "github.com/sirupsen/logrus"

	ch "xbot/channel"
	"xbot/protocol"
	"xbot/storage"
	"xbot/tools"
)

// ---------------------------------------------------------------------------
// Web-only session APIs
// ---------------------------------------------------------------------------

// isUnknownSession reports whether (channel, chatID) is NOT a known session and
// must therefore NOT be materialized by a read path.
//
// This is the single guard against "phantom sessions": every session lookup
// funnels into GetOrCreateSession, so any read request carrying a DELETED
// chatID (stale tab, cached layout, second device) used to recreate the tenant
// — sessions the user deleted kept coming back.
//
// Exemptions (never treated as unknown):
//   - the implicit default session (chatID == senderID, e.g. "web-4"), which is
//     deliberately never created explicitly and must stay usable;
//   - non-database session ids (sub-agent style "role:instance" / "role/inst"),
//     which have their own registries;
//   - when no probe is wired (callback nil), to preserve previous behaviour.
func (wc *WebChannel) isUnknownSession(senderID, channelName, chatID string) bool {
	if wc.callbacks.SessionExists == nil || chatID == "" {
		return false
	}
	// 规范化后再探测：全键（`web:chat_X`）必须先剥成裸 id，否则会被当成
	// "未知会话"（404）或去探测 `web:web:chat_X`。
	chatID = canonicalChatID(channelName, chatID)
	if chatID == "" {
		return false
	}
	if chatID == senderID {
		return false
	}
	// ⛔ agent 会话的 key 天然含冒号（`web:chat/role:inst`）与斜杠，必须**先**探测再走
	// 下面的 "含冒号即视为已知" 快捷路径。旧实现在这里被 `strings.Contains(chatID, ":")`
	// 短路 ⇒ 任何拼错/带 `agent:` 前缀的 key 都被当成「已知会话」，history 返回
	// **200 + 0 条消息**（前端看起来"这个子代理没有历史"，而不是报错）——2026-11-14
	// 用户报「子代理 history 接口有问题」的根因。
	if channelName == "agent" {
		return !wc.callbacks.SessionExists("agent", chatID)
	}
	if strings.Contains(chatID, ":") || webChatIDLooksLikeSubAgent(chatID) {
		return false
	}
	return !wc.callbacks.SessionExists(channelName, chatID)
}

// canonicalAgentChatID 把外部可能传来的 agent 会话 key 归一到 interactive map key。
//
// 前端/旧缓存在不同路径上会写成 `agent:web:chat/role:inst`（多一层路由前缀），而
// 真实 map key 是 `web:chat/role:inst`。**优先精确匹配**，只有精确 key 不存在时才
// 逐层剥 `agent:`（嵌套子代理的 map key 自身可能以 agent: 开头，所以必须探测而不是
// 无条件剥）。全部都不存在时返回最后一层，让 isUnknownSession 走 404 —— 绝不让
// 非法 key 变成"空历史"。
func (wc *WebChannel) canonicalAgentChatID(chatID string) string {
	raw := strings.TrimSpace(chatID)
	if raw == "" || wc.callbacks.SessionExists == nil {
		return raw
	}
	// 嵌套子代理的 map key 可能**本身**以 agent: 开头 ⇒ 精确匹配优先。
	if wc.callbacks.SessionExists("agent", raw) {
		return raw
	}
	norm := sessionaddr.Normalize(raw)
	if norm != raw && wc.callbacks.SessionExists("agent", norm) {
		return norm
	}
	return norm
}

func (wc *WebChannel) resolveAPISession(w http.ResponseWriter, r *http.Request, senderID, channelName, chatID string) (SessionSelector, bool) {
	if channelName == "" && chatID == "" {
		return wc.GetCurrentSession(senderID), true
	}
	if channelName == "" {
		channelName = wc.inferAPISessionChannel(senderID, chatID)
	}
	// ⛔ 读路径同样规范化：客户端缓存的旧 chatID 可能是全键（`web:chat_X`）⇒
	//    不剥前缀会查/建 `web:web:chat_X` 幽灵会话（DELETE/status/history 全中招）。
	chatID = canonicalChatID(channelName, chatID)
	if channelName == "agent" {
		chatID = wc.canonicalAgentChatID(chatID)
	}
	if chatID == "" {
		chatID = senderID
	}
	// 读路径绝不 materialize 未知会话（幽灵会话根因；前端每次加载都会调
	// /api/session/status 等，带着本地缓存的旧 chatID）。
	if wc.isUnknownSession(senderID, channelName, chatID) {
		jsonErrorResponse(w, http.StatusNotFound, "session not found")
		return SessionSelector{}, false
	}
	if !wc.canAccessSession(r.Context(), userIDFromContext(r.Context()), senderID, channelName, chatID) {
		jsonErrorResponse(w, http.StatusForbidden, "access denied")
		return SessionSelector{}, false
	}
	return SessionSelector{Channel: channelName, ChatID: chatID}, true
}

// inferAPISessionChannel 推断 chatID 所属的 channel（REST 读路径用）。
//
// ⛔ 2026-11-13（用户报「非 web channel 会话在 Web 上看不到 SSE，busy 也不对」）：
// 旧实现是**猜** —— 只有 agent 有专用判据（webChatIDLooksLikeSubAgent），
// 其余一律 `return "web"`。于是 cli / feishu 会话被当成 web 路由，
// 订阅键 `web\x00chatID` 与事件键 `cli\x00chatID` 永不相交 ⇒ 一条事件都收不到；
// 更糟的是 isUnknownSession 会用猜出来的 channel 探测存在性，CLI 会话的
// chatID 是文件路径、查 web 租户必然 false ⇒ SSE 直接 404。
// 现在改为**探测**（resolveChannelForChatID），探测不到才回落 web。
func (wc *WebChannel) inferAPISessionChannel(senderID, chatID string) string {
	current := wc.GetCurrentSession(senderID)
	bare := canonicalChatID(current.Channel, chatID)
	if chatID == "" || current.ChatID == bare {
		return current.Channel
	}
	if ch := wc.resolveChannelForChatID(senderID, bare); ch != "" {
		return ch
	}
	if webChatIDLooksLikeSubAgent(bare) {
		return "agent"
	}
	log.WithFields(log.Fields{
		"chat_id": bare, "sender_id": senderID,
	}).Warn("inferAPISessionChannel: channel undetectable, falling back to web")
	return "web"
}

// resolveChannelForChatID 按 chatID **反查真实 channel**，不做任何猜测。
//
// 顺序（强 → 弱）：
//  1. 当前会话就是它 ⇒ 用当前会话的 channel（用户此刻正看着这个会话，最强信号）；
//  2. 逐个候选 channel 用 SessionExists / LocalSessionExists 探测，**唯一命中**即用；
//  3. 多命中时优先当前会话 channel，否则取候选顺序里的第一个并 warn（记录歧义）；
//  4. 零命中返回 ""（调用方决定：SSE 侧交给 404 判定，REST 侧回落 web 并 warn）。
//
// 候选顺序把当前会话的 channel 提到最前，避免「同名 chatID 同时存在于 web 与 cli」
// 时静默选错（路由键是 channel-qualified 的，选错就等于订阅到另一条通道）。
func (wc *WebChannel) resolveChannelForChatID(senderID, chatID string) string {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return ""
	}
	current := wc.GetCurrentSession(senderID)
	if current.ChatID == chatID && current.Channel != "" {
		return current.Channel
	}
	base := []string{"web", "cli", "feishu", "agent"}
	candidates := make([]string, 0, len(base)+1)
	if current.Channel != "" {
		candidates = append(candidates, current.Channel)
	}
	candidates = append(candidates, base...)

	exists := func(ch string) bool {
		if wc.callbacks.SessionExists != nil && wc.callbacks.SessionExists(ch, chatID) {
			return true
		}
		return wc.callbacks.LocalSessionExists != nil && wc.callbacks.LocalSessionExists(ch, chatID)
	}

	hits := make([]string, 0, 2)
	seen := make(map[string]bool, len(candidates))
	for _, ch := range candidates {
		if ch == "" || seen[ch] {
			continue
		}
		seen[ch] = true
		if exists(ch) {
			hits = append(hits, ch)
			if len(hits) == 1 && ch == current.Channel {
				// 当前会话通道命中即最优，无需继续探测。
				return ch
			}
		}
	}
	switch len(hits) {
	case 0:
		return ""
	case 1:
		return hits[0]
	default:
		log.WithFields(log.Fields{
			"chat_id": chatID, "hits": hits, "picked": hits[0],
		}).Warn("resolveChannelForChatID: ambiguous chatID across channels, picking first")
		return hits[0]
	}
}

// handleHistory handles POST /api/history for Web session snapshots.
// Parameters (channel, chat_id, limit, before_id) are in the JSON body.
func (wc *WebChannel) handleHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Channel          string `json:"channel"`
		ChatID           string `json:"chat_id"`
		Limit            int    `json:"limit"`
		BeforeID         int64  `json:"before_id"`
		AfterID          int64  `json:"after_id"`
		AroundID         int64  `json:"around_id"`
		AroundTurnID     uint64 `json:"around_turn_id"`
		SnapshotTenantID int64  `json:"snapshot_tenant_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	sel, ok := wc.resolveAPISession(w, r, senderID, body.Channel, body.ChatID)
	if !ok {
		return
	}
	limit := 30
	if body.Limit > 0 {
		limit = body.Limit
	}
	lastSeq := wc.getEventStream(sessionRouteKey(sel.Channel, sel.ChatID)).lastSeq()
	if wc.callbacks.HistorySnapshot == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "messages": []any{}, "last_seq": lastSeq, "server_epoch": ServerEpoch(), "chat_id": sel.ChatID, "channel": sel.Channel, "has_more": false, "has_newer": false, "oldest_id": 0})
		return
	}
	var snapshot HistorySnapshot
	var err error
	if body.SnapshotTenantID > 0 && wc.callbacks.HistorySnapshotForTenant != nil {
		snapshot, err = wc.callbacks.HistorySnapshotForTenant(senderID, sel, body.SnapshotTenantID, limit, body.BeforeID)
	} else if body.AfterID > 0 && wc.callbacks.HistoryAfter != nil {
		snapshot, err = wc.callbacks.HistoryAfter(senderID, sel, limit, body.AfterID)
	} else if (body.AroundID > 0 || body.AroundTurnID > 0) && wc.callbacks.HistoryAround != nil {
		snapshot, err = wc.callbacks.HistoryAround(senderID, sel, limit, body.AroundID, body.AroundTurnID)
	} else {
		snapshot, err = wc.callbacks.HistorySnapshot(senderID, sel, limit, body.BeforeID)
	}
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	snapshot.ChatID = sel.ChatID
	snapshot.Channel = sel.Channel
	snapshot.LastSeq = lastSeq
	payload := map[string]any{
		"ok":              true,
		"messages":        snapshot.Messages,
		"processing":      snapshot.Processing,
		"active_progress": snapshot.ActiveProgress,
		"last_seq":        snapshot.LastSeq,
		"server_epoch":    ServerEpoch(),
		"chat_id":         snapshot.ChatID,
		"channel":         snapshot.Channel,
		"has_more":        snapshot.HasMore,
		"has_newer":       snapshot.HasNewer,
		"oldest_id":       snapshot.OldestID,
	}
	if snapshot.ForkUpToHistoryID > 0 {
		payload["fork_upto_history_id"] = snapshot.ForkUpToHistoryID
	}
	if snapshot.ForkTurnID > 0 {
		payload["fork_turn_id"] = snapshot.ForkTurnID
	}
	if snapshot.ParentChannel != "" {
		payload["parent_channel"] = snapshot.ParentChannel
	}
	if snapshot.ParentChatID != "" {
		payload["parent_chat_id"] = snapshot.ParentChatID
	}
	if snapshot.ParentLabel != "" {
		payload["parent_label"] = snapshot.ParentLabel
	}
	if snapshot.ForkKind != "" {
		payload["fork_kind"] = snapshot.ForkKind
	}
	if snapshot.Visibility != "" {
		payload["visibility"] = snapshot.Visibility
	}
	if body.SnapshotTenantID > 0 {
		payload["snapshot_tenant_id"] = body.SnapshotTenantID
	}
	writeJSON(w, http.StatusOK, payload)
}

func (wc *WebChannel) handleTimeline(w http.ResponseWriter, r *http.Request) {
	var (
		channel string
		chatID  string
		query   TimelineQuery
	)
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		channel = q.Get("channel")
		chatID = q.Get("chat_id")
		if v := strings.TrimSpace(q.Get("before_seq")); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				jsonErrorResponse(w, http.StatusBadRequest, "invalid before_seq")
				return
			}
			query.BeforeSeq = n
		}
		if v := strings.TrimSpace(q.Get("after_seq")); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				jsonErrorResponse(w, http.StatusBadRequest, "invalid after_seq")
				return
			}
			query.AfterSeq = n
		}
		if v := strings.TrimSpace(q.Get("limit")); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				jsonErrorResponse(w, http.StatusBadRequest, "invalid limit")
				return
			}
			query.Limit = n
		}
	case http.MethodPost:
		var body struct {
			Channel string `json:"channel"`
			ChatID  string `json:"chat_id"`
			TimelineQuery
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
			return
		}
		channel = body.Channel
		chatID = body.ChatID
		query = body.TimelineQuery
	default:
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if query.BeforeSeq > 0 && query.AfterSeq > 0 {
		jsonErrorResponse(w, http.StatusBadRequest, "before_seq and after_seq are mutually exclusive")
		return
	}
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	sel, ok := wc.resolveAPISession(w, r, senderID, channel, chatID)
	if !ok {
		return
	}
	if wc.callbacks.Timeline == nil {
		jsonErrorResponse(w, http.StatusNotImplemented, "timeline not available")
		return
	}
	page, err := wc.callbacks.Timeline(sel, query)
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	blocks := page.Blocks
	if blocks == nil {
		blocks = []storage.TimelineBlock{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"blocks":       blocks,
		"has_more":     page.HasMore,
		"head_seq":     page.HeadSeq,
		"server_epoch": ServerEpoch(),
	})
}

func (wc *WebChannel) handleTimelineDetail(w http.ResponseWriter, r *http.Request) {
	var (
		channel string
		chatID  string
		seq     int64
	)
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		channel = q.Get("channel")
		chatID = q.Get("chat_id")
		rawSeq := strings.TrimSpace(r.PathValue("seq"))
		if rawSeq == "" {
			rawSeq = strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/api/timeline/"))
		}
		n, err := strconv.ParseInt(rawSeq, 10, 64)
		if err != nil || n <= 0 {
			jsonErrorResponse(w, http.StatusBadRequest, "valid timeline seq is required")
			return
		}
		seq = n
	case http.MethodPost:
		var body struct {
			Channel string `json:"channel"`
			ChatID  string `json:"chat_id"`
			Seq     int64  `json:"seq"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if body.Seq <= 0 {
			jsonErrorResponse(w, http.StatusBadRequest, "valid timeline seq is required")
			return
		}
		channel = body.Channel
		chatID = body.ChatID
		seq = body.Seq
	default:
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	sel, ok := wc.resolveAPISession(w, r, senderID, channel, chatID)
	if !ok {
		return
	}
	if wc.callbacks.TimelineDetail == nil {
		jsonErrorResponse(w, http.StatusNotImplemented, "timeline detail not available")
		return
	}
	blk, found, err := wc.callbacks.TimelineDetail(sel, seq)
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !found || blk == nil {
		jsonErrorResponse(w, http.StatusNotFound, "timeline block not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"block":        blk,
		"server_epoch": ServerEpoch(),
	})
}

// handleRegions handles POST /api/regions — the INNER (display-region) pagination
// endpoint of the fold view (docs/plan-history-fold-windowing.md §3.2 D2).
//
// Body: {channel, chat_id, turn_id, before_iteration, region_limit}.
// Response: {iterations, regions_before}. It returns the next OLDER segment of a
// turn's regions — segment boundaries always align with display regions, so a
// folded tool group is never split; the iterations are the light (tools_folded)
// shape, details come from /api/iteration_detail on demand.
//
// Deliberately NOT an SSE envelope: per-route seq and per-Run seq must not be
// mixed — the client unions the segment into its existing window.
func (wc *WebChannel) handleRegions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Channel     string `json:"channel"`
		ChatID      string `json:"chat_id"`
		TurnID      uint64 `json:"turn_id"`
		BeforeIter  int    `json:"before_iteration"`
		RegionLimit int    `json:"region_limit"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	// turn_id + before_iteration 是「往哪个 turn、从哪一迭代往前取」的唯一坐标，
	// 缺一不可：没有 before_iteration 就无从判断当前窗口边界（会重复下发或劈开区域）。
	// region_limit 可省略（0 ⇒ 服务端默认；硬上限在 serverapp 侧钳制）。
	if body.TurnID == 0 || body.BeforeIter <= 0 {
		jsonErrorResponse(w, http.StatusBadRequest, "turn_id and before_iteration are required")
		return
	}
	sel, ok := wc.resolveAPISession(w, r, senderID, body.Channel, body.ChatID)
	if !ok {
		return
	}
	if wc.callbacks.HistoryRegions == nil {
		jsonErrorResponse(w, http.StatusNotImplemented, "history regions not available")
		return
	}
	iterations, regionsBefore, err := wc.callbacks.HistoryRegions(senderID, sel, body.TurnID, body.BeforeIter, body.RegionLimit)
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"iterations":     iterations,
		"regions_before": regionsBefore,
	})
}

// handleIterationDetail handles POST /api/iteration_detail — the fold view's
// on-demand detail path (docs/plan-history-fold-windowing.md §3.3 D3).
//
// Body: {channel, chat_id, turn_id, iteration} → {iteration: HistoryIteration}
// with FULL tool details (summary/args/detail). The client merges it over the
// light shape by iteration number (同号覆盖，迭代号不变)。
//
// 未命中一律 404 —— 与属主校验失败（未知会话/不可访问）同状态码，防迭代号探测。
func (wc *WebChannel) handleIterationDetail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Channel   string `json:"channel"`
		ChatID    string `json:"chat_id"`
		TurnID    uint64 `json:"turn_id"`
		Iteration int    `json:"iteration"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.TurnID == 0 || body.Iteration <= 0 {
		jsonErrorResponse(w, http.StatusBadRequest, "turn_id and iteration are required")
		return
	}
	sel, ok := wc.resolveAPISession(w, r, senderID, body.Channel, body.ChatID)
	if !ok {
		return
	}
	if wc.callbacks.IterationDetail == nil {
		jsonErrorResponse(w, http.StatusNotImplemented, "iteration detail not available")
		return
	}
	iteration, found, err := wc.callbacks.IterationDetail(senderID, sel, body.TurnID, body.Iteration)
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !found {
		jsonErrorResponse(w, http.StatusNotFound, "iteration not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "iteration": iteration})
}

// handleHistoryOutline handles POST /api/history/outline — returns lightweight
// user turn summaries across the whole session so the scrubber can preview and
// jump to unloaded historical turns.
func (wc *WebChannel) handleHistoryOutline(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Channel  string `json:"channel"`
		ChatID   string `json:"chat_id"`
		BeforeID int64  `json:"before_id"`
		Limit    int    `json:"limit"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	sel, ok := wc.resolveAPISession(w, r, senderID, body.Channel, body.ChatID)
	if !ok {
		return
	}
	if wc.callbacks.HistoryOutline == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "turns": []protocol.HistoryTurnOutline{}, "total": 0, "has_more": false})
		return
	}
	turns, total, hasMore, err := wc.callbacks.HistoryOutline(senderID, sel, body.BeforeID, body.Limit)
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	if turns == nil {
		turns = []protocol.HistoryTurnOutline{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "turns": turns, "total": total, "has_more": hasMore})
}

// handleHistoryRewind handles POST /api/history/rewind.
func (wc *WebChannel) handleHistoryRewind(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Channel   string `json:"channel"`
		ChatID    string `json:"chat_id"`
		HistoryID int64  `json:"history_id"`
	}
	if err := decodeJSONBody(r, &body, false); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid body")
		return
	}
	if body.HistoryID <= 0 {
		jsonErrorResponse(w, http.StatusBadRequest, "history_id is required")
		return
	}
	sel, ok := wc.resolveAPISession(w, r, senderID, body.Channel, body.ChatID)
	if !ok {
		return
	}
	if wc.callbacks.RewindHistory == nil {
		jsonErrorResponse(w, http.StatusNotImplemented, "rewind not available")
		return
	}
	result, err := wc.callbacks.RewindHistory(senderID, sel, body.HistoryID)
	if err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "target_history_id": result.TargetHistoryID,
		"draft": result.Draft, "history_rewound": result.HistoryRewound, "files_rewound": result.FilesRewound,
		"rewind_result": result.Checkpoint, "checkpoint_error": result.CheckpointError})
}

// ---------------------------------------------------------------------------
// Settings API
// ---------------------------------------------------------------------------

type settingsResponse struct {
	OK       bool              `json:"ok"`
	Settings map[string]string `json:"settings,omitempty"`
	Error    string            `json:"error,omitempty"`
}

type updateSettingsRequest struct {
	Settings map[string]interface{} `json:"settings"`
}

// handleSettings handles GET/PUT /api/settings
func (wc *WebChannel) handleSettings(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		writeJSON(w, http.StatusUnauthorized, settingsResponse{OK: false, Error: "unauthorized"})
		return
	}

	switch r.Method {
	case http.MethodGet:
		wc.handleGetSettings(w, r, senderID)
	case http.MethodPut:
		wc.handleUpdateSettings(w, r, senderID)
	default:
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleGetSettings returns all settings for the current user
func (wc *WebChannel) handleGetSettings(w http.ResponseWriter, r *http.Request, senderID string) {
	all, err := wc.store.Config().GetUserSettings("web", senderID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, settingsResponse{OK: false, Error: "query failed"})
		return
	}

	settings := make(map[string]string, len(all))
	for k, v := range all {
		// Mask sensitive values — never expose credentials to the browser
		if isSensitiveSettingKey(k) {
			settings[k] = "***"
		} else {
			settings[k] = v
		}
	}

	writeJSON(w, http.StatusOK, settingsResponse{OK: true, Settings: settings})
}

// handleUpdateSettings upserts settings for the current user
func (wc *WebChannel) handleUpdateSettings(w http.ResponseWriter, r *http.Request, senderID string) {
	var req updateSettingsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, settingsResponse{OK: false, Error: "invalid request body"})
		return
	}

	if len(req.Settings) == 0 {
		writeJSON(w, http.StatusBadRequest, settingsResponse{OK: false, Error: "no settings provided"})
		return
	}

	// Validate request size
	const maxSettingKeys = 20
	if len(req.Settings) > maxSettingKeys {
		writeJSON(w, http.StatusBadRequest, settingsResponse{
			OK: false, Error: fmt.Sprintf("too many settings (max %d)", maxSettingKeys),
		})
		return
	}

	// Convert all values to strings (front-end may send numbers/bools)
	settings := make(map[string]string, len(req.Settings))
	for k, v := range req.Settings {
		var sv string
		switch val := v.(type) {
		case string:
			sv = val
		case float64, int, int64, bool:
			sv = fmt.Sprintf("%v", val)
		case nil:
			sv = ""
		default:
			sv = fmt.Sprintf("%v", val)
		}
		if len(sv) > 32768 {
			writeJSON(w, http.StatusBadRequest, settingsResponse{
				OK:    false,
				Error: fmt.Sprintf("setting %q value too large (max 32768 bytes)", k),
			})
			return
		}
		settings[k] = sv
	}

	for k, v := range settings {
		if err := wc.store.Config().SetUserSetting("web", senderID, k, v); err != nil {
			writeJSON(w, http.StatusInternalServerError, settingsResponse{OK: false, Error: "update failed"})
			return
		}
	}

	writeJSON(w, http.StatusOK, settingsResponse{OK: true})
}

// ---------------------------------------------------------------------------
// Multi-Runner API
// ---------------------------------------------------------------------------

// handleRunners handles GET /api/runners (list) and POST /api/runners (create).

// handleRunnerActive handles GET /api/runners/active (get) and PUT /api/runners/active (set).

// handleRunnerByName handles DELETE /api/runners/{name}.

// ---------------------------------------------------------------------------
// Market API
// ---------------------------------------------------------------------------
// App Pack / Install-File API
// ---------------------------------------------------------------------------

type marketResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// handlePluginInstallFile handles POST /api/plugin/install-file.
// Accepts multipart/form-data with a "file" field containing a single-plugin
// zip (plugin.json at root or wrapped in one directory). The zip is saved to a
// temp file, passed to plugin_install_file RPC (which extracts + installs), then
// cleaned up — no OSS round-trip, no cloud dependency.
func (wc *WebChannel) handlePluginInstallFile(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.RPCHandler == nil {
		writeJSON(w, http.StatusServiceUnavailable, marketResponse{OK: false, Error: "RPC handler not configured"})
		return
	}

	// Plugin install executes arbitrary code (stdio/script runtime) — admin only.
	// rpcCall below uses RPCIdentity{SenderID:"web_admin"} which bypasses RPC-layer
	// auth, so the admin check MUST happen here in the handler.
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		writeJSON(w, http.StatusUnauthorized, marketResponse{OK: false, Error: "unauthorized"})
		return
	}
	if !wc.isAdmin(r.Context(), senderID) {
		writeJSON(w, http.StatusForbidden, marketResponse{OK: false, Error: "admin required"})
		return
	}

	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, marketResponse{OK: false, Error: "failed to parse multipart form"})
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, marketResponse{OK: false, Error: "no file uploaded"})
		return
	}
	defer func() { _ = file.Close() }()

	tmpPath, errMsg := writeUploadedTempFile(file, "xbot-plugin-*.zip")
	if errMsg != "" {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: errMsg})
		return
	}
	defer func() { _ = os.Remove(tmpPath) }()

	_ = header // filename is informational; extraction derives plugin.json path

	var resp struct {
		ID  string `json:"id"`
		Dir string `json:"dir"`
	}
	if err := wc.rpcCall("plugin_install_file", map[string]any{
		"zip_path": tmpPath,
	}, &resp); err != nil {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":  true,
		"id":  resp.ID,
		"dir": resp.Dir,
	})
}

// ---------------------------------------------------------------------------

type llmConfigResponse struct {
	OK              bool                  `json:"ok"`
	IsGlobal        bool                  `json:"is_global,omitempty"`
	Provider        string                `json:"provider,omitempty"`
	BaseURL         string                `json:"base_url,omitempty"`
	Model           string                `json:"model,omitempty"`
	Models          []string              `json:"models,omitempty"`
	ModelEntries    []protocol.ModelEntry `json:"model_entries,omitempty"`
	MaxContext      int                   `json:"max_context,omitempty"`
	MaxOutputTokens int                   `json:"max_output_tokens,omitempty"`
	ThinkingMode    string                `json:"thinking_mode,omitempty"`
	Error           string                `json:"error,omitempty"`
}

type llmConfigSetRequest struct {
	Provider        string `json:"provider"`
	BaseURL         string `json:"base_url"`
	APIKey          string `json:"api_key"`
	Model           string `json:"model"`
	MaxContext      int    `json:"max_context"`
	MaxOutputTokens int    `json:"max_output_tokens"`
	ThinkingMode    string `json:"thinking_mode"`
}

type llmModelSetRequest struct {
	SubID string `json:"sub_id"`
	Model string `json:"model"`
}

type llmMaxContextRequest struct {
	MaxContext int `json:"max_context"`
}

// handleLLMConfig handles GET/POST/DELETE /api/llm-config
func (wc *WebChannel) handleLLMConfig(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		writeJSON(w, http.StatusUnauthorized, llmConfigResponse{OK: false, Error: "unauthorized"})
		return
	}

	switch r.Method {
	case http.MethodGet:
		wc.handleLLMConfigGet(w, senderID)
	case http.MethodPost:
		wc.handleLLMConfigSet(w, r, senderID)
	case http.MethodDelete:
		wc.handleLLMConfigDelete(w, senderID)
	default:
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (wc *WebChannel) handleLLMConfigGet(w http.ResponseWriter, senderID string) {
	if wc.callbacks.LLMGetConfig == nil {
		writeJSON(w, http.StatusOK, llmConfigResponse{OK: true})
		return
	}

	provider, baseURL, model, ok := wc.callbacks.LLMGetConfig(senderID)

	// Also fetch available models if a list callback exists
	var modelEntries []protocol.ModelEntry
	if wc.callbacks.LLMList != nil {
		entries, currentEntry := wc.callbacks.LLMList(senderID)
		modelEntries = entries
		if currentEntry.Model != "" {
			model = currentEntry.Model
		}
	}

	resp := llmConfigResponse{
		OK:           true,
		IsGlobal:     !ok,
		Provider:     provider,
		BaseURL:      baseURL,
		Model:        model,
		ModelEntries: modelEntries,
	}
	// Also populate the legacy Models []string field for backward compat
	for _, e := range modelEntries {
		resp.Models = append(resp.Models, e.Model)
	}
	// Also fetch max context if callback exists
	if wc.callbacks.LLMGetMaxContext != nil {
		resp.MaxContext = wc.callbacks.LLMGetMaxContext(senderID, "", "")
	}
	writeJSON(w, http.StatusOK, resp)

}

func (wc *WebChannel) handleLLMConfigSet(w http.ResponseWriter, r *http.Request, senderID string) {
	if wc.callbacks.LLMSetConfig == nil {
		writeJSON(w, http.StatusServiceUnavailable, llmConfigResponse{OK: false, Error: "not configured"})
		return
	}

	var req llmConfigSetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, llmConfigResponse{OK: false, Error: "invalid request body"})
		return
	}

	if req.Provider == "" || req.BaseURL == "" || req.APIKey == "" {
		writeJSON(w, http.StatusBadRequest, llmConfigResponse{OK: false, Error: "provider, base_url, api_key are required"})
		return
	}

	if err := wc.callbacks.LLMSetConfig(senderID, req.Provider, req.BaseURL, req.APIKey, req.Model, req.MaxOutputTokens, req.ThinkingMode); err != nil {
		writeJSON(w, http.StatusInternalServerError, llmConfigResponse{OK: false, Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, llmConfigResponse{OK: true})
}

func (wc *WebChannel) handleLLMConfigDelete(w http.ResponseWriter, senderID string) {
	if wc.callbacks.LLMDelete == nil {
		writeJSON(w, http.StatusServiceUnavailable, llmConfigResponse{OK: false, Error: "not configured"})
		return
	}

	if err := wc.callbacks.LLMDelete(senderID); err != nil {
		writeJSON(w, http.StatusInternalServerError, llmConfigResponse{OK: false, Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, llmConfigResponse{OK: true})
}

// handleLLMMaxContext handles GET/POST /api/llm-max-context
func (wc *WebChannel) handleLLMMaxContext(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		writeJSON(w, http.StatusUnauthorized, llmConfigResponse{OK: false, Error: "unauthorized"})
		return
	}

	switch r.Method {
	case http.MethodGet:
		if wc.callbacks.LLMGetMaxContext == nil {
			writeJSON(w, http.StatusOK, llmConfigResponse{OK: true})
			return
		}
		maxCtx := wc.callbacks.LLMGetMaxContext(senderID, "", "")
		writeJSON(w, http.StatusOK, llmConfigResponse{OK: true, MaxContext: maxCtx})

	case http.MethodPost:
		if wc.callbacks.LLMSetMaxContext == nil {
			writeJSON(w, http.StatusServiceUnavailable, llmConfigResponse{OK: false, Error: "not configured"})
			return
		}
		var req llmMaxContextRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, llmConfigResponse{OK: false, Error: "invalid request body"})
			return
		}
		if req.MaxContext < 0 {
			writeJSON(w, http.StatusBadRequest, llmConfigResponse{OK: false, Error: "max_context must be >= 0"})
			return
		}
		if err := wc.callbacks.LLMSetMaxContext(senderID, "", "", req.MaxContext); err != nil {
			writeJSON(w, http.StatusInternalServerError, llmConfigResponse{OK: false, Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, llmConfigResponse{OK: true})

	default:
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleLLMModelSet handles POST /api/llm-config/model (switch model only)
func (wc *WebChannel) handleLLMModelSet(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		writeJSON(w, http.StatusUnauthorized, llmConfigResponse{OK: false, Error: "unauthorized"})
		return
	}

	if wc.callbacks.LLMSet == nil {
		writeJSON(w, http.StatusServiceUnavailable, llmConfigResponse{OK: false, Error: "not configured"})
		return
	}

	var req llmModelSetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, llmConfigResponse{OK: false, Error: "invalid request body"})
		return
	}

	if req.Model == "" {
		writeJSON(w, http.StatusBadRequest, llmConfigResponse{OK: false, Error: "model is required"})
		return
	}

	if err := wc.callbacks.LLMSet(senderID, req.SubID, req.Model); err != nil {
		writeJSON(w, http.StatusInternalServerError, llmConfigResponse{OK: false, Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, llmConfigResponse{OK: true})
}

type skillsExportRequest struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

// handleSkillsExport handles POST /api/skills/export — downloads a skill directory as a zip.
func (wc *WebChannel) handleSkillsExport(w http.ResponseWriter, r *http.Request) {
	var req skillsExportRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, marketResponse{OK: false, Error: "invalid request body"})
		return
	}
	if req.Path == "" {
		writeJSON(w, http.StatusBadRequest, marketResponse{OK: false, Error: "path is required"})
		return
	}

	// Validate the path through the core RPC before exporting to prevent arbitrary directory access.
	var validResult struct {
		Valid bool `json:"valid"`
	}
	if err := wc.rpcCallAs(r, "skill_validate_path", map[string]any{"path": req.Path}, &validResult); err != nil {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
		return
	}
	if !validResult.Valid {
		writeJSON(w, http.StatusBadRequest, marketResponse{OK: false, Error: "invalid skill path"})
		return
	}

	name := req.Name
	if name == "" {
		name = "skill"
	}
	name = sanitizeExportName(name)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	zwClosed := false
	defer func() {
		if !zwClosed {
			_ = zw.Close()
		}
	}()

	if strings.HasPrefix(req.Path, "embedded:") {
		embDir := strings.TrimPrefix(req.Path, "embedded:")
		files, err := tools.ListEmbeddedSkillFiles(embDir)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
			return
		}
		for _, f := range files {
			content, err := tools.ReadEmbeddedSkillFile(embDir, f)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
				return
			}
			entry, err := safeZipEntryPath(name, f)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
				return
			}
			wf, err := zw.Create(entry)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
				return
			}
			if _, err := wf.Write(content); err != nil {
				writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
				return
			}
		}
	} else {
		err := filepath.Walk(req.Path, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(req.Path, path)
			if err != nil {
				return err
			}
			src, err := os.Open(path)
			if err != nil {
				return err
			}
			defer func() { _ = src.Close() }()
			entry, err := safeZipEntryPath(name, rel)
			if err != nil {
				return err
			}
			wf, err := zw.Create(entry)
			if err != nil {
				return err
			}
			_, err = io.Copy(wf, src)
			return err
		})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
			return
		}
	}

	zwClosed = true
	if err := zw.Close(); err != nil {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name+".zip"))
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	_, _ = w.Write(buf.Bytes())
}

// handleSkillsInstallFile handles POST /api/skills/install-file — installs a
// skill from a plain zip (no xbot.json manifest). The zip must contain a
// top-level directory with SKILL.md.
func (wc *WebChannel) handleSkillsInstallFile(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.RPCHandler == nil {
		writeJSON(w, http.StatusServiceUnavailable, marketResponse{OK: false, Error: "RPC handler not configured"})
		return
	}

	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, marketResponse{OK: false, Error: "failed to parse multipart form"})
		return
	}

	file, _, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, marketResponse{OK: false, Error: "no file uploaded"})
		return
	}
	defer func() { _ = file.Close() }()

	tmpPath, errMsg := writeUploadedTempFile(file, "xbot-skill-install-*.zip")
	if errMsg != "" {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: errMsg})
		return
	}
	defer func() { _ = os.Remove(tmpPath) }()

	var result struct {
		Name string `json:"name"`
	}
	if err := wc.rpcCallAs(r, "skill_install_file", map[string]any{
		"zip_path": tmpPath,
		"force":    r.URL.Query().Get("force") == "true",
	}, &result); err != nil {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": result.Name})
}

// handleSkillUninstall handles POST /api/skills/uninstall — removes a
// user-installed skill by name.
func (wc *WebChannel) handleSkillUninstall(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.RPCHandler == nil {
		writeJSON(w, http.StatusServiceUnavailable, marketResponse{OK: false, Error: "RPC handler not configured"})
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, marketResponse{OK: false, Error: "invalid request body"})
		return
	}

	if err := wc.rpcCallAs(r, "skill_uninstall", map[string]any{
		"name": req.Name,
	}, nil); err != nil {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, marketResponse{OK: true})
}

// handleAgentInstallFile handles POST /api/agents/install-file — installs an
// agent from a .md file upload. The filename (without .md) becomes the agent name.
func (wc *WebChannel) handleAgentInstallFile(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.RPCHandler == nil {
		writeJSON(w, http.StatusServiceUnavailable, marketResponse{OK: false, Error: "RPC handler not configured"})
		return
	}

	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, marketResponse{OK: false, Error: "failed to parse multipart form"})
		return
	}

	file, handler, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, marketResponse{OK: false, Error: "no file uploaded"})
		return
	}
	defer func() { _ = file.Close() }()

	// Derive agent name from uploaded filename (without .md extension).
	agentName := strings.TrimSuffix(handler.Filename, ".md")
	if agentName == "" || agentName == handler.Filename {
		writeJSON(w, http.StatusBadRequest, marketResponse{OK: false, Error: "file must have .md extension"})
		return
	}

	tmpPath, errMsg := writeUploadedTempFile(file, "xbot-agent-install-*.md")
	if errMsg != "" {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: errMsg})
		return
	}
	defer func() { _ = os.Remove(tmpPath) }()

	var result struct {
		Name string `json:"name"`
	}
	if err := wc.rpcCallAs(r, "agent_install_file", map[string]any{
		"md_path": tmpPath,
		"name":    agentName,
		"force":   r.URL.Query().Get("force") == "true",
	}, &result); err != nil {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": result.Name})
}

func writeUploadedTempFile(src io.Reader, pattern string) (string, string) {
	tmpFile, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", "failed to create temp file"
	}
	tmpPath := tmpFile.Name()
	if _, err := io.Copy(tmpFile, src); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return "", "failed to save uploaded file"
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", "failed to save uploaded file"
	}
	return tmpPath, ""
}

// handleAgentUninstall handles POST /api/agents/uninstall — removes a
// user-installed agent by name.
func (wc *WebChannel) handleAgentUninstall(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.RPCHandler == nil {
		writeJSON(w, http.StatusServiceUnavailable, marketResponse{OK: false, Error: "RPC handler not configured"})
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, marketResponse{OK: false, Error: "invalid request body"})
		return
	}

	if err := wc.rpcCallAs(r, "agent_uninstall", map[string]any{
		"name": req.Name,
	}, nil); err != nil {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, marketResponse{OK: true})
}

// --- Registry marketplace handlers ---

// handleRegistrySearch handles POST /api/registry/search
func (wc *WebChannel) handleRegistrySearch(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.RPCHandler == nil {
		writeJSON(w, http.StatusServiceUnavailable, marketResponse{OK: false, Error: "RPC handler not configured"})
		return
	}
	var req struct {
		Query   string `json:"query"`
		Type    string `json:"type"`
		Refresh bool   `json:"refresh"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	var result struct {
		Items []struct {
			Type        string `json:"type"`
			Name        string `json:"name"`
			Description string `json:"description"`
			Author      string `json:"author"`
			Version     string `json:"version"`
			Registry    string `json:"registry"`
		} `json:"items"`
	}
	if err := wc.rpcCallAs(r, "registry_search", map[string]any{
		"query":   req.Query,
		"type":    req.Type,
		"refresh": req.Refresh,
	}, &result); err != nil {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handleRegistryInstall handles POST /api/registry/install
func (wc *WebChannel) handleRegistryInstall(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.RPCHandler == nil {
		writeJSON(w, http.StatusServiceUnavailable, marketResponse{OK: false, Error: "RPC handler not configured"})
		return
	}
	var req struct {
		Name  string `json:"name"`
		Force bool   `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, marketResponse{OK: false, Error: "invalid request body"})
		return
	}
	var result struct {
		Type    string `json:"type"`
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := wc.rpcCallAs(r, "registry_install", map[string]any{
		"name":  req.Name,
		"force": req.Force,
	}, &result); err != nil {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "type": result.Type, "name": result.Name, "version": result.Version})
}

// handleRegistryListInstalled handles POST /api/registry/list-installed
func (wc *WebChannel) handleRegistryListInstalled(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.RPCHandler == nil {
		writeJSON(w, http.StatusServiceUnavailable, marketResponse{OK: false, Error: "RPC handler not configured"})
		return
	}
	var req struct {
		Type string `json:"type"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	var result struct {
		Items []struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"items"`
	}
	if err := wc.rpcCallAs(r, "registry_list_installed", map[string]any{
		"type": req.Type,
	}, &result); err != nil {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handleRegistryConfigList handles POST /api/registry/config-list
func (wc *WebChannel) handleRegistryConfigList(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.RPCHandler == nil {
		writeJSON(w, http.StatusServiceUnavailable, marketResponse{OK: false, Error: "RPC handler not configured"})
		return
	}
	var result struct {
		Registries []struct {
			Name   string `json:"name"`
			URL    string `json:"url"`
			Branch string `json:"branch,omitempty"`
		} `json:"registries"`
	}
	if err := wc.rpcCallAs(r, "registry_config_list", map[string]any{}, &result); err != nil {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handleRegistryConfigAdd handles POST /api/registry/config-add
func (wc *WebChannel) handleRegistryConfigAdd(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.RPCHandler == nil {
		writeJSON(w, http.StatusServiceUnavailable, marketResponse{OK: false, Error: "RPC handler not configured"})
		return
	}
	var req struct {
		Name   string `json:"name"`
		URL    string `json:"url"`
		Branch string `json:"branch"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, marketResponse{OK: false, Error: "invalid request body"})
		return
	}
	if err := wc.rpcCallAs(r, "registry_config_add", map[string]any{
		"name": req.Name, "url": req.URL, "branch": req.Branch,
	}, nil); err != nil {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, marketResponse{OK: true})
}

// handleRegistryConfigRemove handles POST /api/registry/config-remove
func (wc *WebChannel) handleRegistryConfigRemove(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.RPCHandler == nil {
		writeJSON(w, http.StatusServiceUnavailable, marketResponse{OK: false, Error: "RPC handler not configured"})
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, marketResponse{OK: false, Error: "invalid request body"})
		return
	}
	if err := wc.rpcCallAs(r, "registry_config_remove", map[string]any{
		"name": req.Name,
	}, nil); err != nil {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, marketResponse{OK: true})
}

// handleRegistryUninstall handles POST /api/registry/uninstall — removes an
// installed component (skill/agent/plugin) by type and name.
func (wc *WebChannel) handleRegistryUninstall(w http.ResponseWriter, r *http.Request) {
	if wc.callbacks.RPCHandler == nil {
		writeJSON(w, http.StatusServiceUnavailable, marketResponse{OK: false, Error: "RPC handler not configured"})
		return
	}
	var req struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, marketResponse{OK: false, Error: "invalid request body"})
		return
	}
	if err := wc.rpcCallAs(r, "registry_uninstall", map[string]any{
		"type": req.Type,
		"name": req.Name,
	}, nil); err != nil {
		writeJSON(w, http.StatusInternalServerError, marketResponse{OK: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, marketResponse{OK: true})
}

// sanitizeExportName keeps only alphanumerics, '-', '_', '.' — everything else becomes '_'.
// A result of "." or ".." (or anything that would traverse out of the zip root) is
// replaced with "skill" — such a name would otherwise produce a path-traversal zip
// entry (zip-slip) via filepath.Join(name, rel).
func sanitizeExportName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	if b.Len() == 0 {
		return "skill"
	}
	res := b.String()
	if res == "." || res == ".." {
		return "skill"
	}
	return res
}

// safeZipEntryPath builds a zip entry path that stays inside the named directory.
// It returns an error when the combination would escape the zip root (zip-slip
// defense-in-depth on top of sanitizeExportName). Entry paths always use "/"
// separators (zip spec), regardless of the host OS.
func safeZipEntryPath(dir, rel string) (string, error) {
	if dir == "" || dir == "." || dir == ".." || strings.ContainsAny(dir, `/\`) {
		return "", fmt.Errorf("unsafe zip entry directory %q", dir)
	}
	// Normalize to "/" separators regardless of host OS (zip spec); filepath.ToSlash
	// only converts the native separator, so a literal backslash on Linux would leak.
	rel = strings.ReplaceAll(rel, "\\", "/")
	// Reject any ".." segment outright — path.Join would silently clean
	// "skill/../SKILL.md" into "SKILL.md", masking a traversal attempt.
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." {
			return "", fmt.Errorf("unsafe zip entry path %q", rel)
		}
	}
	entry := path.Join(dir, rel)
	if entry == "." || entry == ".." || strings.HasPrefix(entry, "../") {
		return "", fmt.Errorf("unsafe zip entry path %q", entry)
	}
	return entry, nil
}

// ---------------------------------------------------------------------------
// Search API
// ---------------------------------------------------------------------------

type searchResponse struct {
	OK      bool        `json:"ok"`
	Results []searchHit `json:"results,omitempty"`
	Error   string      `json:"error,omitempty"`
}

type searchHit struct {
	ID        int64  `json:"id"`
	Role      string `json:"role"`
	CreatedAt string `json:"created_at,omitempty"`
	Snippet   string `json:"snippet"`
}

// handleSearch handles GET /api/search?q=keyword&limit=20
func (wc *WebChannel) handleSearch(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		writeJSON(w, http.StatusUnauthorized, searchResponse{OK: false, Error: "unauthorized"})
		return
	}

	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, searchResponse{OK: false, Error: "method not allowed"})
		return
	}

	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusOK, searchResponse{OK: true, Results: nil})
		return
	}

	limit := 20
	if l := r.URL.Query().Get("limit"); l != "" {
		if n, err := strconv.Atoi(l); err == nil && n > 0 && n <= 100 {
			limit = n
		}
	}

	// Find tenant ID for this user's active session
	sel := wc.GetCurrentSession(senderID)
	// Cross-channel access requires admin.
	if sel.Channel != "web" && !wc.isAdmin(r.Context(), senderID) {
		jsonErrorResponse(w, http.StatusForbidden, "access denied")
		return
	}
	var tenantID int64
	tenantID, err := wc.store.Tenant().GetTenantIDByChannelChatID(sel.Channel, sel.ChatID)
	if err != nil || tenantID == 0 {
		writeJSON(w, http.StatusOK, searchResponse{OK: true, Results: nil})
		return
	}

	// The store surface has no search method — load the session's messages
	// (via its per-session DB, v71) and match in Go. Newest first, capped at
	// limit, mirroring the previous SQL (role IN ('user','assistant'),
	// case-insensitive, ORDER BY id DESC LIMIT ?).
	sess, err := wc.store.Session(tenantID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, searchResponse{OK: false, Error: "search failed"})
		return
	}
	msgs, err := sess.GetAllMessages(tenantID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, searchResponse{OK: false, Error: "search failed"})
		return
	}

	qLower := strings.ToLower(q)
	results := make([]searchHit, 0, limit)
	for i := len(msgs) - 1; i >= 0 && len(results) < limit; i-- {
		m := msgs[i]
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		if !strings.Contains(strings.ToLower(m.Content), qLower) {
			continue
		}
		results = append(results, searchHit{
			ID:        m.ID,
			Role:      m.Role,
			Snippet:   snippetAround(m.Content, qLower),
			CreatedAt: m.Timestamp.Format(time.RFC3339),
		})
	}

	writeJSON(w, http.StatusOK, searchResponse{OK: true, Results: results})
}

// snippetAround returns a snippet of text around the first occurrence of the
// query keyword (case-insensitive), with up to 50 runes before and after.
// Uses []rune to avoid truncating multi-byte characters (CJK, emoji, etc.).
func snippetAround(content, queryLower string) string {
	runes := []rune(content)
	queryRunes := []rune(queryLower)
	contentLower := strings.ToLower(content)

	// Find byte offset of match, then convert to rune index
	byteIdx := strings.Index(contentLower, queryLower)
	if byteIdx == -1 {
		// Fallback: return first 150 runes
		if len(runes) <= 150 {
			return content
		}
		return "..." + string(runes[len(runes)-147:])
	}

	runeIdx := len([]rune(content[:byteIdx]))

	start := runeIdx - 50
	if start < 0 {
		start = 0
	} else {
		// Break at space to avoid cutting words
		for start < runeIdx && runes[start] != ' ' && runes[start] != '\n' {
			start++
		}
		if start < runeIdx {
			start++ // skip the space/newline
		}
	}

	end := runeIdx + len(queryRunes) + 50
	if end > len(runes) {
		end = len(runes)
	} else {
		// Break at space to avoid cutting words
		for end < len(runes) && runes[end] != ' ' && runes[end] != '\n' {
			end++
		}
	}

	snippet := string(runes[start:end])
	if start > 0 {
		snippet = "..." + snippet
	}
	if end < len(runes) {
		snippet = snippet + "..."
	}
	return snippet
}

// ── Chatroom Management APIs ──

// handleChats handles GET/POST /api/chats — list or create chatrooms.
func (wc *WebChannel) handleChats(w http.ResponseWriter, r *http.Request) {
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	switch r.Method {
	case http.MethodGet:
		if wc.callbacks.ChatList == nil && wc.callbacks.SessionTree == nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "chats": []any{}})
			return
		}
		sel := wc.GetCurrentSession(senderID)

		// No channel parameter means the Web admin view: show web + cli in one
		// list. Keep ?channel=... for compatibility with older clients.
		if _, ok := r.URL.Query()["channel"]; !ok {
			if wc.callbacks.SessionTree != nil {
				result, err := wc.callbacks.SessionTree(senderID, sel, wc.isAdmin(r.Context(), senderID), 0, -1)
				if err != nil {
					jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
					return
				}
				chats := make([]UserChatWithPreview, 0, len(result.Sessions))
				for _, node := range result.Sessions {
					chats = append(chats, node.UserChatWithPreview)
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"ok":               true,
					"chats":            chats, // compatibility for older Web builds
					"sessions":         result.Sessions,
					"orphan_subagents": result.OrphanSubAgents,
				})
				return
			}
			var all []UserChatWithPreview
			webCurrent := ""
			if sel.Channel == "web" {
				webCurrent = sel.ChatID
			}
			webChats, err := wc.callbacks.ChatList(senderID, webCurrent, "web")
			if err != nil {
				jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
				return
			}
			all = append(all, webChats...)

			if wc.isAdmin(r.Context(), senderID) {
				cliCurrent := ""
				if sel.Channel == "cli" {
					cliCurrent = sel.ChatID
				}
				cliChats, err := wc.callbacks.ChatList(senderID, cliCurrent, "cli")
				if err != nil {
					jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
					return
				}
				all = append(all, cliChats...)
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "chats": all})
			return
		}

		channel := r.URL.Query().Get("channel")
		if channel == "" {
			channel = "web"
		}
		if channel == "agent" {
			jsonErrorResponse(w, http.StatusBadRequest, "agent sessions are only available via /api/session-tree")
			return
		}
		if !wc.isAdmin(r.Context(), senderID) && channel != "web" {
			jsonErrorResponse(w, http.StatusForbidden, "access denied")
			return
		}
		currentChatID := ""
		if sel.Channel == channel {
			currentChatID = sel.ChatID
		}
		chats, err := wc.callbacks.ChatList(senderID, currentChatID, channel)
		if err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		chats = filterSubAgentChatRows(chats)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "chats": chats})

	case http.MethodPost:
		if wc.callbacks.ChatCreate == nil {
			jsonErrorResponse(w, http.StatusNotImplemented, "chat creation not available")
			return
		}
		var body struct {
			Label string `json:"label"`
			// Model-subscription integration: the pair travels together. A bare
			// model name is resolved server-side to its owning subscription.
			SubscriptionID string `json:"subscription_id"`
			Model          string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErrorResponse(w, http.StatusBadRequest, "invalid body")
			return
		}
		chatID, err := wc.callbacks.ChatCreate(senderID, body.Label, body.SubscriptionID, body.Model)
		if err != nil {
			jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
		wc.userCurrentSessionMu.Lock()
		wc.userCurrentSession[senderID] = SessionSelector{Channel: "web", ChatID: chatID}
		wc.userCurrentSessionMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "chat_id": chatID})

	default:
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func filterSubAgentChatRows(rows []UserChatWithPreview) []UserChatWithPreview {
	if len(rows) == 0 {
		return rows
	}
	filtered := rows[:0]
	for _, row := range rows {
		if webChatRowLooksLikeSubAgent(row) {
			continue
		}
		filtered = append(filtered, row)
	}
	return filtered
}

func webChatRowLooksLikeSubAgent(row UserChatWithPreview) bool {
	if row.Channel == "agent" || row.Type == "agent" || row.Type == "subagent" {
		return true
	}
	if row.ParentChannel != "" || row.ParentChatID != "" || row.Role != "" || row.Instance != "" {
		return true
	}
	fullKey := row.FullKey
	if fullKey == "" {
		fullKey = row.ChatID
	}
	return webChatIDLooksLikeSubAgent(fullKey)
}

func webChatIDLooksLikeSubAgent(chatID string) bool {
	_, ok := parseWebAgentTenantChatID(chatID)
	return ok
}

type webAgentTenantInfo struct {
	parentChannel string
	parentChatID  string
}

func parseWebAgentTenantChatID(chatID string) (webAgentTenantInfo, bool) {
	slash := strings.LastIndex(chatID, "/")
	if slash <= 0 || slash == len(chatID)-1 {
		return webAgentTenantInfo{}, false
	}
	parent := chatID[:slash]
	channelSep := strings.Index(parent, ":")
	if channelSep <= 0 || channelSep == len(parent)-1 {
		return webAgentTenantInfo{}, false
	}
	channel := parent[:channelSep]
	for _, r := range channel {
		if (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return webAgentTenantInfo{}, false
		}
	}
	return webAgentTenantInfo{parentChannel: channel, parentChatID: parent[channelSep+1:]}, true
}

// handleSessionTree handles GET /api/session-tree. This is Web-only and keeps
// the sidebar's parent/child matching on the server, aligned with TUI session
// entry construction.
func (wc *WebChannel) handleSessionTree(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if wc.callbacks.SessionTree == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "sessions": []any{}})
		return
	}

	// Parse pagination params (default: no pagination). Limit < 0 means "all".
	offset := 0
	limit := -1
	if v := r.URL.Query().Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			offset = n
		}
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}

	result, err := wc.callbacks.SessionTree(senderID, wc.GetCurrentSession(senderID), wc.isAdmin(r.Context(), senderID), offset, limit)
	if err != nil {
		jsonErrorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"sessions":         result.Sessions,
		"orphan_subagents": result.OrphanSubAgents,
		"has_more":         result.HasMore,
		"next_offset":      result.NextOffset,
	})
}

// handleChatSwitch handles POST /api/chats/{chatID}/switch — switch active chatroom.
// Optional ?channel=cli query param switches to a non-web channel (admin only).
func (wc *WebChannel) handleChatSwitch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	chatID := r.PathValue("chatID")
	if chatID == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "chat_id is required")
		return
	}
	channel := r.URL.Query().Get("channel")
	if channel == "" {
		channel = "web"
	}

	// Non-admin users can only switch within web channel.
	if !wc.isAdmin(r.Context(), senderID) && channel != "web" {
		jsonErrorResponse(w, http.StatusForbidden, "access denied")
		return
	}

	if !wc.canAccessSession(r.Context(), userIDFromContext(r.Context()), senderID, channel, chatID) {
		jsonErrorResponse(w, http.StatusForbidden, "not your chat")
		return
	}

	wc.userCurrentSessionMu.Lock()
	wc.userCurrentSession[senderID] = SessionSelector{Channel: channel, ChatID: chatID}
	wc.userCurrentSessionMu.Unlock()

	// Return todos so the frontend can restore the TODO list immediately on
	// session switch — without this, switching to a session that used TodoWrite
	// shows no todos until the next TodoWrite call or page refresh.
	todos := []protocol.TodoItem{}
	if wc.callbacks.GetTodos != nil {
		todos, _ = wc.callbacks.GetTodos(senderID, SessionSelector{Channel: channel, ChatID: chatID})
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "chat_id": chatID, "channel": channel, "todos": todos})
}

// handleChatDelete handles DELETE /api/chats/{chatID} — delete a chatroom.
func (wc *WebChannel) handleChatDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	chatID := r.PathValue("chatID")
	if chatID == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "chat_id is required")
		return
	}
	channelName := strings.TrimSpace(r.URL.Query().Get("channel"))
	if channelName == "" {
		channelName = "web"
	}

	if wc.callbacks.ChatDelete == nil {
		jsonErrorResponse(w, http.StatusNotImplemented, "chat deletion not available")
		return
	}

	if !wc.canAccessSession(r.Context(), userIDFromContext(r.Context()), senderID, channelName, chatID) {
		jsonErrorResponse(w, http.StatusForbidden, "not your chat")
		return
	}

	if err := wc.callbacks.ChatDelete(senderID, channelName, chatID); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, err.Error())
		return
	}
	// Destroy any PTY sessions belonging to this chat.
	wc.ptyMgr.CleanupChat(chatID)
	wc.clearSessionTransportState(channelName, chatID)

	// If deleting current chat, reset to default session
	wc.userCurrentSessionMu.Lock()
	if sel, ok := wc.userCurrentSession[senderID]; ok && sel.Channel == channelName && sel.ChatID == chatID {
		delete(wc.userCurrentSession, senderID)
	}
	wc.userCurrentSessionMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleChatRename handles POST /api/chats/{chatID}/rename — rename a chatroom.
func (wc *WebChannel) handleChatRename(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	senderID := senderIDFromContext(r.Context())
	if senderID == "" {
		jsonErrorResponse(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	chatID := r.PathValue("chatID")
	if chatID == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "chat_id is required")
		return
	}

	var req struct {
		Channel string `json:"channel"`
		Label   string `json:"label"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Label == "" {
		jsonErrorResponse(w, http.StatusBadRequest, "label is required")
		return
	}
	if req.Channel == "" {
		req.Channel = "web"
	}

	if !wc.canAccessSession(r.Context(), userIDFromContext(r.Context()), senderID, req.Channel, chatID) {
		jsonErrorResponse(w, http.StatusForbidden, "not your chat")
		return
	}

	if wc.callbacks.ChatRename == nil {
		jsonErrorResponse(w, http.StatusNotImplemented, "chat rename not available")
		return
	}

	if err := wc.callbacks.ChatRename(senderID, req.Channel, chatID, req.Label); err != nil {
		jsonErrorResponse(w, http.StatusBadRequest, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// canAccessSession checks whether a browser-authenticated user may address a
// session. Web UUID chats are owned through user_chats; non-web sessions are
// admin-only unless canonical ownership is recorded. CLI metadata-only rows
// surfaced in the session tree are also addressable by admins.
func (wc *WebChannel) canAccessSession(ctx context.Context, webUserID int, senderID, channelName, chatID string) bool {
	// Multi-user removal: every web login IS the single operator (password
	// authentication is the trust boundary). Session ownership checks are
	// obsolete — access is always granted.
	return true
}

type sessionAccessIdentity struct {
	senderID  string
	webUserID int
}

func (wc *WebChannel) canAccessClientSession(client *Client, channelName, chatID string, allowCreate bool) bool {
	if client == nil {
		return false
	}
	if channelName == "cli" {
		if _, agentShaped := parseWebAgentTenantChatID(chatID); agentShaped {
			return false
		}
	}
	// Multi-user removal: single operator — every authenticated client
	// (web password login or CLI WS) may access every session.
	return true
}

func (wc *WebChannel) canAccessSessionAs(identity sessionAccessIdentity, channelName, chatID string) bool {
	// Multi-user removal: single operator — access always granted.
	return true
}

func (wc *WebChannel) tenantExists(channelName, chatID string) bool {
	if wc.store == nil {
		return false
	}
	id, err := wc.store.Tenant().GetTenantIDByChannelChatID(channelName, chatID)
	return err == nil && id != 0
}

// IsAdminIdentity reports whether a Web senderID belongs to an admin web user.
// It is used by the server RPC bridge, where only the senderID survives after
// WebSocket auth and the original HTTP request context is no longer available.
// Multi-user removal: every authenticated web user IS the operator — always
// admin.
func (wc *WebChannel) IsAdminIdentity(senderID string) bool {
	return true
}

// GetCurrentSession returns the active SessionSelector (channel + chatID).
// Used internally by web_api.go and web.go for session routing.
func (wc *WebChannel) GetCurrentSession(senderID string) SessionSelector {
	wc.userCurrentSessionMu.RLock()
	defer wc.userCurrentSessionMu.RUnlock()
	if sel, ok := wc.userCurrentSession[senderID]; ok {
		return sel
	}
	return SessionSelector{Channel: "web", ChatID: senderID}
}

// isAdmin returns true if the user is an admin.
// Multi-user removal: every web login IS the operator (password
// authentication is the trust boundary) — always admin.
func (wc *WebChannel) isAdmin(ctx context.Context, senderID string) bool {
	return true
}

// sensitiveSettingKeys caches the set of keys marked Sensitive in ch.AllSettingDefs.
var sensitiveSettingKeys = func() map[string]bool {
	m := make(map[string]bool)
	for _, def := range ch.AllSettingDefs {
		if def.Sensitive {
			m[def.Key] = true
		}
	}
	return m
}()

// isSensitiveSettingKey returns true if the key is marked sensitive in setting definitions.
func isSensitiveSettingKey(key string) bool {
	return sensitiveSettingKeys[key]
}
