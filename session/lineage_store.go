package session

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"xbot/llm"
	"xbot/storage"
	"xbot/storage/common"
	"xbot/storage/sqlite"
)

// lineageBoundedReader is optionally implemented by storage backends (SQLite)
// to serve bounded ancestor queries via indexes in O(log N) instead of loading
// the full append-only history table into memory.
type lineageBoundedReader interface {
	GetReplayRecordsUpTo(tenantID, uptoID int64) ([]storage.HistoryRecord, bool, error)
	GetHistoryBeforeForDisplayUpTo(tenantID, beforeID, uptoID int64, limit int) ([]llm.ChatMessage, int, error)
	GetLatestHistoryMetaUpTo(tenantID, uptoID int64) (int64, uint64, error)
	GetMaxTurnIDUpTo(tenantID, uptoID int64) (uint64, error)
	GetLastUserTurnIDUpTo(tenantID, uptoID int64) (uint64, error)
	GetLastUserMessageContextTokensUpTo(tenantID, uptoID int64) (int64, bool, error)
	LatestAskControlRecordUpTo(tenantID, uptoID int64) (int64, storage.HistoryRecordType, error)
	HasTurnsUpTo(tenantID, uptoID int64, turnIDs []uint64) (map[uint64]bool, error)
	GetHistoryRowByID(tenantID, historyID int64) (storage.HistoryRecord, bool, error)
	CountVisibleUserMessagesUpTo(tenantID, uptoID int64) (int, error)
	GetTurnOutlineBeforeUpTo(tenantID, beforeID, uptoID int64, limit int) ([]common.TurnOutlineEntry, int, bool, error)
	ResolveDisplayWindowBoundAfterUpTo(tenantID, targetDBID int64, targetTurnID uint64, uptoID int64, afterCount int) (int64, bool, error)
}

// lineageControlWriter is optionally implemented by storage backends (SQLite)
// to persist lineage-validated control/snapshot records into the leaf DB when
// those records legitimately reference active inherited ancestor history IDs.
type lineageControlWriter interface {
	AppendValidatedContextSnapshotAt(tenantID int64, recordType storage.HistoryRecordType, turnID uint64, afterIter int, snapshot storage.ContextSnapshot) (int64, error)
	AppendValidatedControl(tenantID int64, recordType storage.HistoryRecordType, targetHistoryID int64, data any) (int64, error)
	AppendValidatedAskAnswer(tenantID int64, questionHistoryID, toolHistoryID int64, answer string, answerMsg *llm.ChatMessage) (int64, error)
}

const (
	// maxLineageChainWalk guards against accidental cycles or pathological chains.
	maxLineageChainWalk = 16
	// maxPointerForkDepth caps live pointer chains before materializing a clean snapshot.
	maxPointerForkDepth = 8
)

type lineageSegment struct {
	tenantID int64
	channel  string
	chatID   string
	uptoID   int64 // math.MaxInt64 means unbounded (the leaf segment itself)
}

// lineageSessionStore wraps a leaf tenant's storage.SessionStore to transparently
// stitch read-only ancestor history slices [1..fork_upto_history_id] in O(1) without
// SQLite ATTACH or copying rows. Every write continues directly to leafStore.
type lineageSessionStore struct {
	storage.SessionStore
	mt           *MultiTenantSession
	leafTenantID int64
}

func unwrapRawSessionStore(raw storage.SessionStore) storage.SessionStore {
	if l, ok := raw.(*lineageSessionStore); ok {
		return l.SessionStore
	}
	return raw
}

func (m *MultiTenantSession) rawSessionStoreFor(tenantID int64) (storage.SessionStore, error) {
	if m == nil || m.store == nil {
		return nil, fmt.Errorf("storage not initialized")
	}
	return m.store.Session(tenantID)
}

func (m *MultiTenantSession) wrapLineageSessionStore(tenantID int64, raw storage.SessionStore) storage.SessionStore {
	base := unwrapRawSessionStore(raw)
	if m == nil || m.store == nil || base == nil {
		return base
	}
	ls, ok := m.store.Tenant().(storage.TenantLineageStore)
	if !ok {
		return base
	}
	lin, err := ls.GetTenantLineage(tenantID)
	if err != nil || lin.ParentTenantID <= 0 || lin.ForkUpToHistoryID <= 0 {
		return base
	}
	return &lineageSessionStore{
		SessionStore: base,
		mt:           m,
		leafTenantID: tenantID,
	}
}

func (m *MultiTenantSession) syncCachedSessionStore(channel, chatID string, tenantID int64) {
	if m == nil {
		return
	}
	if sess, ok := m.GetSession(channel, chatID); ok && sess != nil {
		sess.historyCacheMu.Lock()
		sess.sessionStore = m.wrapLineageSessionStore(tenantID, sess.sessionStore)
		sess.invalidateHistoryCacheLocked()
		sess.historyCacheMu.Unlock()
	}
}

func (s *lineageSessionStore) resolveSegments() ([]lineageSegment, error) {
	ls, ok := s.mt.store.Tenant().(storage.TenantLineageStore)
	if !ok {
		return []lineageSegment{{tenantID: s.leafTenantID, uptoID: math.MaxInt64}}, nil
	}
	lin, err := ls.GetTenantLineage(s.leafTenantID)
	if err != nil || lin.ParentTenantID <= 0 || lin.ForkUpToHistoryID <= 0 {
		return []lineageSegment{{tenantID: s.leafTenantID, uptoID: math.MaxInt64}}, nil
	}

	// Build leaf -> root reversed, monotonically bounding each ancestor's uptoID.
	rev := []lineageSegment{{
		tenantID: lin.TenantID,
		channel:  lin.Channel,
		chatID:   lin.ChatID,
		uptoID:   math.MaxInt64,
	}}
	visited := map[int64]bool{lin.TenantID: true}
	bound := lin.ForkUpToHistoryID
	currParent := lin.ParentTenantID

	for depth := 0; depth < maxLineageChainWalk && currParent > 0 && bound > 0; depth++ {
		if visited[currParent] {
			break
		}
		visited[currParent] = true
		pLin, pErr := ls.GetTenantLineage(currParent)
		if pErr != nil {
			// Still attempt reading parent segment at current bound if row exists sparsely.
			rev = append(rev, lineageSegment{tenantID: currParent, uptoID: bound})
			break
		}
		rev = append(rev, lineageSegment{
			tenantID: pLin.TenantID,
			channel:  pLin.Channel,
			chatID:   pLin.ChatID,
			uptoID:   bound,
		})
		if pLin.ParentTenantID <= 0 || pLin.ForkUpToHistoryID <= 0 {
			break
		}
		if pLin.ForkUpToHistoryID < bound {
			bound = pLin.ForkUpToHistoryID
		}
		currParent = pLin.ParentTenantID
	}

	slices.Reverse(rev)
	return rev, nil
}

func (s *lineageSessionStore) isBranched(tenantID int64) (bool, []lineageSegment, error) {
	if tenantID != s.leafTenantID {
		return false, nil, nil
	}
	segs, err := s.resolveSegments()
	if err != nil {
		return false, nil, err
	}
	return len(segs) > 1, segs, nil
}

func (s *lineageSessionStore) rawStoreForSegment(seg lineageSegment) (storage.SessionStore, error) {
	if seg.tenantID == s.leafTenantID {
		return s.SessionStore, nil
	}
	return s.mt.rawSessionStoreFor(seg.tenantID)
}

func (s *lineageSessionStore) readSegmentFullHistory(seg lineageSegment) ([]storage.HistoryRecord, error) {
	rawStore, err := s.rawStoreForSegment(seg)
	if err != nil {
		return nil, err
	}
	recs, err := rawStore.GetFullHistory(seg.tenantID)
	if err != nil {
		return nil, err
	}
	if seg.uptoID == math.MaxInt64 {
		return recs, nil
	}
	filtered := recs[:0]
	for _, r := range recs {
		if r.HistoryID <= seg.uptoID {
			filtered = append(filtered, r)
		}
	}
	return filtered, nil
}

// MaxStitchedHistoryID returns the highest visible HistoryID across the lineage
// chain in O(segments) using indexed MAX(id) probes instead of full history scan.
func (s *lineageSessionStore) MaxStitchedHistoryID(tenantID int64) (int64, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		if seeder, ok := s.SessionStore.(storage.HistorySequenceSeeder); ok {
			return seeder.MaxRawHistoryID(tenantID)
		}
		recs, gErr := s.SessionStore.GetFullHistory(tenantID)
		if gErr != nil || len(recs) == 0 {
			return 0, gErr
		}
		return recs[len(recs)-1].HistoryID, nil
	}
	for i := len(segs) - 1; i >= 0; i-- {
		seg := segs[i]
		rawStore, rErr := s.rawStoreForSegment(seg)
		if rErr != nil {
			continue
		}
		if br, ok := rawStore.(lineageBoundedReader); ok {
			maxID, _, mErr := br.GetLatestHistoryMetaUpTo(seg.tenantID, seg.uptoID)
			if mErr == nil && maxID > 0 {
				return maxID, nil
			}
			continue
		}
		recs, rErr := s.readSegmentFullHistory(seg)
		if rErr == nil && len(recs) > 0 {
			return recs[len(recs)-1].HistoryID, nil
		}
	}
	return 0, nil
}

// GetHistoryState delegates O(1) probe on the leaf store (ancestor slices <= uptoID are immutable).
func (s *lineageSessionStore) GetHistoryState(tenantID int64) (rowCount int64, maxID int64, err error) {
	if seeder, ok := s.SessionStore.(storage.HistorySequenceSeeder); ok {
		if m, merr := seeder.MaxRawHistoryID(tenantID); merr == nil {
			maxID = m
		}
	}
	if prober, ok := s.SessionStore.(historyStateProber); ok {
		return prober.GetHistoryState(tenantID)
	}
	return 0, maxID, nil
}

func (s *lineageSessionStore) SeedHistorySequence(tenantID, minHistoryID int64) error {
	if seeder, ok := s.SessionStore.(storage.HistorySequenceSeeder); ok {
		return seeder.SeedHistorySequence(tenantID, minHistoryID)
	}
	return nil
}

func (s *lineageSessionStore) MaxRawHistoryID(tenantID int64) (int64, error) {
	if seeder, ok := s.SessionStore.(storage.HistorySequenceSeeder); ok {
		return seeder.MaxRawHistoryID(tenantID)
	}
	return 0, nil
}

func (s *lineageSessionStore) RewriteAllRowsTenantID(oldTenantID, newTenantID int64) error {
	if seeder, ok := s.SessionStore.(storage.HistorySequenceSeeder); ok {
		return seeder.RewriteAllRowsTenantID(oldTenantID, newTenantID)
	}
	return nil
}

func (s *lineageSessionStore) Clear(tenantID int64) error {
	if err := s.SessionStore.Clear(tenantID); err != nil {
		return err
	}
	if ls, ok := s.mt.store.Tenant().(storage.TenantLineageStore); ok && tenantID == s.leafTenantID {
		if lin, err := ls.GetTenantLineage(tenantID); err == nil && (lin.ParentTenantID > 0 || lin.ForkUpToHistoryID > 0) {
			if lin.ParentTenantID > 0 {
				_ = ls.RepointChildren(tenantID, lin.ParentTenantID, lin.ParentChannel, lin.ParentChatID)
			}
			lin.ParentTenantID = 0
			lin.ParentChannel = ""
			lin.ParentChatID = ""
			lin.ForkUpToHistoryID = 0
			lin.ForkTurnID = 0
			lin.LineageDepth = 0
			_ = ls.SetTenantLineage(lin)
		}
	}
	return nil
}

func (s *lineageSessionStore) GetFullHistory(tenantID int64) ([]storage.HistoryRecord, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetFullHistory(tenantID)
	}
	var all []storage.HistoryRecord
	for _, seg := range segs {
		recs, rErr := s.readSegmentFullHistory(seg)
		if rErr != nil {
			return nil, rErr
		}
		all = append(all, recs...)
	}
	return all, nil
}

func latestValidCheckpointIdx(recs []storage.HistoryRecord) (int, bool) {
	for i := len(recs) - 1; i >= 0; i-- {
		r := recs[i]
		if r.Type != storage.HistoryRecordCompress && r.Type != storage.HistoryRecordPrune {
			continue
		}
		var snap storage.ContextSnapshot
		if len(r.Data) == 0 || json.Unmarshal(r.Data, &snap) != nil {
			continue
		}
		if sqlite.ValidCheckpointSnapshot(r.HistoryID, snap) {
			return i, true
		}
	}
	return -1, false
}

func trimDanglingBoundaryToolCalls(prefix []llm.ChatMessage) []llm.ChatMessage {
	for len(prefix) > 0 {
		// Walk backward past any trailing tool outputs to inspect the latest assistant tool-call batch.
		i := len(prefix) - 1
		answered := make(map[string]struct{})
		for i >= 0 && prefix[i].Role == "tool" {
			if prefix[i].ToolCallID != "" {
				answered[prefix[i].ToolCallID] = struct{}{}
			}
			i--
		}
		if i < 0 || prefix[i].Role != "assistant" || len(prefix[i].ToolCalls) == 0 {
			break
		}
		allAnswered := true
		for _, tc := range prefix[i].ToolCalls {
			if _, ok := answered[tc.ID]; !ok {
				allAnswered = false
				break
			}
		}
		if allAnswered {
			break
		}
		// Dangling in-flight tool call at the inherited prefix boundary: strip only
		// this incomplete trailing tool batch, leaving all earlier history untouched.
		kept := prefix[i]
		prefix = prefix[:i]
		if kept.Content != "" {
			kept.ToolCalls = nil
			prefix = append(prefix, kept)
		}
	}
	return prefix
}

func applyInFlightParentGuard(msgs []llm.ChatMessage, inheritedMaxID int64) []llm.ChatMessage {
	if inheritedMaxID <= 0 || inheritedMaxID == math.MaxInt64 || len(msgs) == 0 {
		return msgs
	}
	splitIdx := -1
	for i, m := range msgs {
		if m.ID > inheritedMaxID {
			splitIdx = i
			break
		}
	}
	if splitIdx <= 0 {
		return msgs
	}
	prefix := append([]llm.ChatMessage(nil), msgs[:splitIdx]...)
	leafMsgs := msgs[splitIdx:]

	// Guard ONLY the inherited boundary tail (never re-sanitize the entire prefix,
	// which preserves structured empty-content assistant rows and avoids O(N) churn).
	prefix = trimDanglingBoundaryToolCalls(prefix)
	if len(prefix) > 0 && len(leafMsgs) > 0 {
		if prefix[len(prefix)-1].Role == "user" && leafMsgs[0].Role == "user" {
			prefix = append(prefix, llm.NewAssistantMessage("[Branched while parent turn was in progress.]"))
		}
	}
	out := make([]llm.ChatMessage, 0, len(prefix)+len(leafMsgs))
	out = append(out, prefix...)
	out = append(out, leafMsgs...)
	return out
}

func (s *lineageSessionStore) Replay(tenantID int64) (*storage.ReplayResult, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.Replay(tenantID)
	}

	// Walk segments backward from leaf; stop as soon as we hit a segment carrying a valid checkpoint.
	type segSlice struct {
		recs []storage.HistoryRecord
	}
	collected := make([]segSlice, 0, len(segs))
	hasCheckpoint := false
	for i := len(segs) - 1; i >= 0; i-- {
		seg := segs[i]
		rawStore, rErr := s.rawStoreForSegment(seg)
		if rErr != nil {
			return nil, rErr
		}
		if br, ok := rawStore.(lineageBoundedReader); ok {
			recs, segHasCP, bErr := br.GetReplayRecordsUpTo(seg.tenantID, seg.uptoID)
			if bErr != nil {
				return nil, bErr
			}
			collected = append(collected, segSlice{recs: recs})
			if segHasCP {
				hasCheckpoint = true
				break
			}
			continue
		}
		recs, rErr := s.readSegmentFullHistory(seg)
		if rErr != nil {
			return nil, rErr
		}
		if cpIdx, ok := latestValidCheckpointIdx(recs); ok {
			collected = append(collected, segSlice{recs: recs[cpIdx:]})
			hasCheckpoint = true
			break
		}
		collected = append(collected, segSlice{recs: recs})
	}
	var stitched []storage.HistoryRecord
	for i := len(collected) - 1; i >= 0; i-- {
		stitched = append(stitched, collected[i].recs...)
	}
	res, err := sqlite.ApplyHistoryRecords(stitched, hasCheckpoint)
	if err != nil {
		return nil, err
	}
	if len(collected) > 1 {
		inheritedMaxID := segs[len(segs)-2].uptoID
		res.Messages = applyInFlightParentGuard(res.Messages, inheritedMaxID)
	}
	return res, nil
}

func (s *lineageSessionStore) historyRowExistsInSegments(segs []lineageSegment, historyID int64) (bool, error) {
	if historyID <= 0 {
		return false, nil
	}
	for i := len(segs) - 1; i >= 0; i-- {
		seg := segs[i]
		if seg.uptoID != math.MaxInt64 && historyID > seg.uptoID {
			continue
		}
		rawStore, err := s.rawStoreForSegment(seg)
		if err != nil {
			return false, err
		}
		if br, ok := rawStore.(lineageBoundedReader); ok {
			_, found, err := br.GetHistoryRowByID(seg.tenantID, historyID)
			if err != nil {
				return false, err
			}
			if found {
				return true, nil
			}
			continue
		}
		recs, err := s.readSegmentFullHistory(seg)
		if err != nil {
			return false, err
		}
		for _, r := range recs {
			if r.HistoryID == historyID {
				return true, nil
			}
		}
	}
	return false, nil
}

func (s *lineageSessionStore) AppendContextSnapshot(tenantID int64, recordType storage.HistoryRecordType, messages []llm.ChatMessage) (int64, error) {
	return s.AppendContextSnapshotAt(tenantID, recordType, 0, 0, messages)
}

func (s *lineageSessionStore) AppendContextSnapshotAt(tenantID int64, recordType storage.HistoryRecordType, turnID uint64, afterIter int, messages []llm.ChatMessage) (int64, error) {
	branched, _, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.AppendContextSnapshotAt(tenantID, recordType, turnID, afterIter, messages)
	}
	cw, ok := s.SessionStore.(lineageControlWriter)
	if !ok {
		return s.SessionStore.AppendContextSnapshotAt(tenantID, recordType, turnID, afterIter, messages)
	}
	replay, err := s.Replay(tenantID)
	if err != nil {
		return 0, err
	}
	snapshot, err := sqlite.BuildValidatedContextSnapshot(replay, recordType, messages)
	if err != nil {
		return 0, err
	}
	return cw.AppendValidatedContextSnapshotAt(tenantID, recordType, turnID, afterIter, snapshot)
}

func (s *lineageSessionStore) AppendControl(tenantID int64, recordType storage.HistoryRecordType, targetHistoryID int64, data any) (int64, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.AppendControl(tenantID, recordType, targetHistoryID, data)
	}
	cw, ok := s.SessionStore.(lineageControlWriter)
	if !ok {
		return s.SessionStore.AppendControl(tenantID, recordType, targetHistoryID, data)
	}
	if targetHistoryID != 0 {
		exists, err := s.historyRowExistsInSegments(segs, targetHistoryID)
		if err != nil {
			return 0, fmt.Errorf("validate target history_id %d: %w", targetHistoryID, err)
		}
		if !exists {
			return 0, fmt.Errorf("target history_id %d does not exist for tenant %d", targetHistoryID, tenantID)
		}
	}
	if recordType == storage.HistoryRecordContextEdit {
		replay, err := s.Replay(tenantID)
		if err != nil {
			return 0, err
		}
		_, targetIDs, err := sqlite.ValidateContextEditData(replay, data)
		if err != nil {
			return 0, err
		}
		for _, tid := range targetIDs {
			exists, err := s.historyRowExistsInSegments(segs, tid)
			if err != nil {
				return 0, fmt.Errorf("validate context edit target %d: %w", tid, err)
			}
			if !exists {
				return 0, fmt.Errorf("context edit target history_id %d does not exist for tenant %d", tid, tenantID)
			}
		}
	}
	return cw.AppendValidatedControl(tenantID, recordType, targetHistoryID, data)
}

func (s *lineageSessionStore) AppendAskAnswer(tenantID int64, answer string) (int64, error) {
	return s.appendLineageAskAnswer(tenantID, answer, nil)
}

func (s *lineageSessionStore) AppendAskAnswerWithUserMessage(tenantID int64, answer string, answerMsg llm.ChatMessage) (int64, error) {
	return s.appendLineageAskAnswer(tenantID, answer, &answerMsg)
}

func (s *lineageSessionStore) appendLineageAskAnswer(tenantID int64, answer string, answerMsg *llm.ChatMessage) (int64, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		if answerMsg != nil {
			return s.SessionStore.AppendAskAnswerWithUserMessage(tenantID, answer, *answerMsg)
		}
		return s.SessionStore.AppendAskAnswer(tenantID, answer)
	}
	cw, ok := s.SessionStore.(lineageControlWriter)
	if !ok {
		if answerMsg != nil {
			return s.SessionStore.AppendAskAnswerWithUserMessage(tenantID, answer, *answerMsg)
		}
		return s.SessionStore.AppendAskAnswer(tenantID, answer)
	}
	replay, err := s.Replay(tenantID)
	if err != nil {
		return 0, err
	}
	if replay.PendingAskUser == nil {
		return 0, fmt.Errorf("AskUser question is no longer pending")
	}
	inheritedMaxID := segs[len(segs)-2].uptoID
	if replay.PendingAskUser.HistoryID > inheritedMaxID {
		if answerMsg != nil {
			return s.SessionStore.AppendAskAnswerWithUserMessage(tenantID, answer, *answerMsg)
		}
		return s.SessionStore.AppendAskAnswer(tenantID, answer)
	}
	return cw.AppendValidatedAskAnswer(tenantID, replay.PendingAskUser.HistoryID, replay.PendingAskUser.ToolHistoryID, answer, answerMsg)
}

func (s *lineageSessionStore) GetAllMessages(tenantID int64) ([]llm.ChatMessage, error) {
	branched, _, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetAllMessages(tenantID)
	}
	res, err := s.Replay(tenantID)
	if err != nil {
		return nil, err
	}
	return res.Messages, nil
}

func (s *lineageSessionStore) GetHistory(tenantID int64, limit int) ([]llm.ChatMessage, error) {
	branched, _, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetHistory(tenantID, limit)
	}
	msgs, err := s.GetAllMessages(tenantID)
	if err != nil {
		return nil, err
	}
	if limit > 0 && len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	return msgs, nil
}

func (s *lineageSessionStore) GetHistoryBefore(tenantID int64, beforeID int64, limit int) ([]llm.ChatMessage, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetHistoryBefore(tenantID, beforeID, limit)
	}
	all, err := s.GetAllMessages(tenantID)
	if err != nil {
		return nil, err
	}
	var out []llm.ChatMessage
	_ = segs
	for _, m := range all {
		if beforeID > 0 && m.ID >= beforeID {
			continue
		}
		out = append(out, m)
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

func (s *lineageSessionStore) GetHistoryBeforeForDisplay(tenantID int64, beforeID int64, limit int) ([]llm.ChatMessage, int, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetHistoryBeforeForDisplay(tenantID, beforeID, limit)
	}
	if limit <= 0 {
		return nil, 0, nil
	}
	// Fast indexed path: walk segments from newest to oldest using bounded
	// SQLite window queries so large ancestor DBs (hundreds of MB) are never full-scanned.
	allBounded := true
	rawStores := make([]storage.SessionStore, len(segs))
	for i, seg := range segs {
		rs, rErr := s.rawStoreForSegment(seg)
		if rErr != nil {
			return nil, 0, rErr
		}
		rawStores[i] = rs
		if _, ok := rs.(lineageBoundedReader); !ok {
			allBounded = false
		}
	}
	if allBounded {
		chunks := make([][]llm.ChatMessage, 0, len(segs))
		total := 0
		remaining := limit
		for i := len(segs) - 1; i >= 0; i-- {
			br := rawStores[i].(lineageBoundedReader)
			seg := segs[i]
			want := remaining
			if want < 0 {
				want = 0
			}
			segMsgs, segTotal, gErr := br.GetHistoryBeforeForDisplayUpTo(seg.tenantID, beforeID, seg.uptoID, want)
			if gErr != nil {
				return nil, 0, gErr
			}
			total += segTotal
			if len(segMsgs) > 0 {
				chunks = append(chunks, segMsgs)
				remaining -= len(segMsgs)
			}
		}
		if total == 0 {
			return nil, 0, nil
		}
		var out []llm.ChatMessage
		for i := len(chunks) - 1; i >= 0; i-- {
			out = append(out, chunks[i]...)
		}
		return out, total, nil
	}

	var recs []storage.HistoryRecord
	for _, seg := range segs {
		segRecs, rErr := s.readSegmentFullHistory(seg)
		if rErr != nil {
			return nil, 0, rErr
		}
		for _, r := range segRecs {
			if beforeID > 0 && r.HistoryID >= beforeID {
				continue
			}
			recs = append(recs, r)
		}
	}
	res, err := sqlite.ReplayDisplayRecords(recs)
	if err != nil {
		return nil, 0, err
	}
	msgs := res.Messages
	total := len(msgs)
	if limit > 0 && len(msgs) > limit {
		start := len(msgs) - limit
		// Align to turn boundary so pages never split a turn in half.
		targetTurn := msgs[start].TurnID
		if targetTurn > 0 {
			for i := 0; i <= start; i++ {
				if msgs[i].TurnID == targetTurn {
					start = i
					break
				}
			}
		} else {
			for i := start; i >= 0; i-- {
				if msgs[i].Role == "user" && !msgs[i].DisplayOnly {
					start = i
					break
				}
			}
		}
		msgs = msgs[start:]
	}
	return msgs, total, nil
}

func (s *lineageSessionStore) GetMessagesCount(tenantID int64) (int, error) {
	branched, _, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetMessagesCount(tenantID)
	}
	msgs, err := s.GetAllMessages(tenantID)
	if err != nil {
		return 0, err
	}
	return len(msgs), nil
}

func (s *lineageSessionStore) GetUserMessageCount(tenantID int64) (int, error) {
	branched, _, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetUserMessageCount(tenantID)
	}
	msgs, err := s.GetAllMessages(tenantID)
	if err != nil {
		return 0, err
	}
	cnt := 0
	for _, m := range msgs {
		if m.Role == "user" {
			cnt++
		}
	}
	return cnt, nil
}

func (s *lineageSessionStore) GetMaxTurnID(tenantID int64) (uint64, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetMaxTurnID(tenantID)
	}
	var maxTurn uint64
	for i := len(segs) - 1; i >= 0; i-- {
		seg := segs[i]
		if seg.uptoID == math.MaxInt64 {
			if t, tErr := s.SessionStore.GetMaxTurnID(seg.tenantID); tErr == nil && t > maxTurn {
				maxTurn = t
			}
			continue
		}
		if rawStore, rErr := s.rawStoreForSegment(seg); rErr == nil {
			if br, ok := rawStore.(lineageBoundedReader); ok {
				if t, tErr := br.GetMaxTurnIDUpTo(seg.tenantID, seg.uptoID); tErr == nil && t > maxTurn {
					maxTurn = t
				}
				continue
			}
		}
		recs, rErr := s.readSegmentFullHistory(seg)
		if rErr != nil {
			continue
		}
		for _, r := range recs {
			if r.TurnID > maxTurn {
				maxTurn = r.TurnID
			}
		}
	}
	return maxTurn, nil
}

func (s *lineageSessionStore) GetLastUserTurnID(tenantID int64) (uint64, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetLastUserTurnID(tenantID)
	}
	for i := len(segs) - 1; i >= 0; i-- {
		seg := segs[i]
		if seg.uptoID == math.MaxInt64 {
			if t, tErr := s.SessionStore.GetLastUserTurnID(seg.tenantID); tErr == nil && t > 0 {
				return t, nil
			}
			continue
		}
		if rawStore, rErr := s.rawStoreForSegment(seg); rErr == nil {
			if br, ok := rawStore.(lineageBoundedReader); ok {
				if t, tErr := br.GetLastUserTurnIDUpTo(seg.tenantID, seg.uptoID); tErr == nil && t > 0 {
					return t, nil
				}
				continue
			}
		}
		recs, rErr := s.readSegmentFullHistory(seg)
		if rErr != nil {
			continue
		}
		for j := len(recs) - 1; j >= 0; j-- {
			r := recs[j]
			if r.Type == storage.HistoryRecordMessage && r.Message.Role == "user" && !r.Message.DisplayOnly && r.TurnID > 0 {
				return r.TurnID, nil
			}
		}
	}
	return 0, nil
}

func (s *lineageSessionStore) GetLastUserMessageContent(tenantID int64) (string, error) {
	branched, _, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetLastUserMessageContent(tenantID)
	}
	if v, err := s.SessionStore.GetLastUserMessageContent(tenantID); err == nil && v != "" {
		return v, nil
	}
	msgs, err := s.GetAllMessages(tenantID)
	if err != nil {
		return "", err
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" && !msgs[i].DisplayOnly {
			return msgs[i].Content, nil
		}
	}
	return "", nil
}

func (s *lineageSessionStore) GetLastAssistantPreview(tenantID int64, maxRunes int) (string, error) {
	branched, _, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetLastAssistantPreview(tenantID, maxRunes)
	}
	if v, err := s.SessionStore.GetLastAssistantPreview(tenantID, maxRunes); err == nil && v != "" {
		return v, nil
	}
	msgs, err := s.GetAllMessages(tenantID)
	if err != nil {
		return "", err
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role == "assistant" && !m.DisplayOnly && len(m.ToolCalls) == 0 && strings.TrimSpace(m.Content) != "" {
			if maxRunes <= 0 {
				return m.Content, nil
			}
			runes := []rune(strings.TrimSpace(m.Content))
			if len(runes) <= maxRunes {
				return string(runes), nil
			}
			return string(runes[:maxRunes]) + "…", nil
		}
	}
	return "", nil
}

func (s *lineageSessionStore) HasAssistantReplyAfterLastUser(tenantID int64) (bool, error) {
	branched, _, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.HasAssistantReplyAfterLastUser(tenantID)
	}
	msgs, err := s.GetAllMessages(tenantID)
	if err != nil {
		return false, err
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.DisplayOnly {
			continue
		}
		if m.Role == "user" {
			return false, nil
		}
		if m.Role == "assistant" && len(m.ToolCalls) == 0 {
			if m.Interrupted || m.Content == "[interrupted]" || strings.HasPrefix(m.Content, "[interrupted] ") {
				continue
			}
			return true, nil
		}
	}
	return false, nil
}

func (s *lineageSessionStore) LatestPreview(tenantID int64) (string, error) {
	branched, _, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.LatestPreview(tenantID)
	}
	if v, err := s.SessionStore.LatestPreview(tenantID); err == nil && v != "" {
		return v, nil
	}
	msgs, _, err := s.GetHistoryBeforeForDisplay(tenantID, 0, 20)
	if err != nil {
		return "", err
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if (m.Role == "user" || m.Role == "assistant") && !m.DisplayOnly && strings.TrimSpace(m.Content) != "" {
			runes := []rune(m.Content)
			if len(runes) > 256 {
				return string(runes[:256]), nil
			}
			return m.Content, nil
		}
	}
	return "", nil
}

func (s *lineageSessionStore) GetLastUserMessageContextTokens(tenantID int64) (int64, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetLastUserMessageContextTokens(tenantID)
	}
	tok, err := s.SessionStore.GetLastUserMessageContextTokens(tenantID)
	if err == nil && tok > 0 {
		return tok, nil
	}
	// If leaf has own user messages, check leaf before falling back.
	hasLeafUser := false
	if br, ok := s.SessionStore.(lineageBoundedReader); ok {
		if _, found, cErr := br.GetLastUserMessageContextTokensUpTo(tenantID, math.MaxInt64); cErr == nil && found {
			hasLeafUser = true
		}
	} else if leafRecs, lErr := s.SessionStore.GetFullHistory(tenantID); lErr == nil {
		for _, r := range leafRecs {
			if r.Type == storage.HistoryRecordMessage && r.Message.Role == "user" && !r.Message.DisplayOnly {
				hasLeafUser = true
				break
			}
		}
	}
	if hasLeafUser {
		return tok, err
	}
	for i := len(segs) - 2; i >= 0; i-- {
		seg := segs[i]
		if rawStore, rErr := s.rawStoreForSegment(seg); rErr == nil {
			if br, ok := rawStore.(lineageBoundedReader); ok {
				if t, found, tErr := br.GetLastUserMessageContextTokensUpTo(seg.tenantID, seg.uptoID); tErr == nil && found {
					return t, nil
				}
				continue
			}
		}
		recs, rErr := s.readSegmentFullHistory(seg)
		if rErr != nil {
			continue
		}
		for j := len(recs) - 1; j >= 0; j-- {
			r := recs[j]
			if r.Type == storage.HistoryRecordMessage && r.Message.Role == "user" && !r.Message.DisplayOnly {
				if r.ContextTokens > 0 {
					return r.ContextTokens, nil
				}
				return 0, nil
			}
		}
	}
	return 0, nil
}

func (s *lineageSessionStore) UpdateMessageContentNonDisplayOnly(tenantID int64, messageIndex int, content string) error {
	branched, _, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.UpdateMessageContentNonDisplayOnly(tenantID, messageIndex, content)
	}
	res, err := s.Replay(tenantID)
	if err != nil {
		return err
	}
	if messageIndex < 0 || messageIndex >= len(res.Messages) {
		return fmt.Errorf("no non-display-only message found at index %d for tenant %d", messageIndex, tenantID)
	}
	target := res.Messages[messageIndex]
	if seeder, ok := s.SessionStore.(storage.HistorySequenceSeeder); ok {
		if rawMax, _ := seeder.MaxRawHistoryID(tenantID); rawMax >= target.ID && target.ID > 0 {
			// Check if row is actually in leaf.
			leafRecs, lErr := s.SessionStore.GetFullHistory(tenantID)
			if lErr == nil {
				for _, r := range leafRecs {
					if r.HistoryID == target.ID {
						return s.SessionStore.UpdateMessageContentNonDisplayOnly(tenantID, messageIndex, content)
					}
				}
			}
		}
	}
	target.Content = content
	occurrence := 0
	for i := 0; i < messageIndex; i++ {
		if res.Messages[i].ID == target.ID {
			occurrence++
		}
	}
	_, err = s.AppendControl(tenantID, storage.HistoryRecordContextEdit, target.ID,
		storage.MessageMutations{Mutations: []storage.MessageMutation{{
			TargetHistoryID:  target.ID,
			TargetOccurrence: occurrence,
			Message:          target,
		}}})
	return err
}

func (s *lineageSessionStore) allowedTurnsInSegments(segs []lineageSegment, turnIDs []uint64) map[uint64]bool {
	allowed := make(map[uint64]bool, len(turnIDs))
	if len(turnIDs) == 0 {
		return allowed
	}
	for _, seg := range segs {
		rawStore, rErr := s.rawStoreForSegment(seg)
		if rErr != nil {
			continue
		}
		if br, ok := rawStore.(lineageBoundedReader); ok {
			if found, fErr := br.HasTurnsUpTo(seg.tenantID, seg.uptoID, turnIDs); fErr == nil {
				for tid := range found {
					allowed[tid] = true
				}
				continue
			}
		}
		recs, err := s.readSegmentFullHistory(seg)
		if err != nil {
			continue
		}
		for _, r := range recs {
			if r.TurnID > 0 {
				allowed[r.TurnID] = true
			}
		}
	}
	return allowed
}

func (s *lineageSessionStore) allowedTurnIDsInSegments(segs []lineageSegment) map[uint64]bool {
	allowed := make(map[uint64]bool)
	for _, seg := range segs {
		recs, err := s.readSegmentFullHistory(seg)
		if err != nil {
			continue
		}
		for _, r := range recs {
			if r.TurnID > 0 {
				allowed[r.TurnID] = true
			}
		}
	}
	return allowed
}

func (s *lineageSessionStore) GetIterationHistoryByTurn(tenantID int64, turnID uint64) ([]storage.IterationRecord, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetIterationHistoryByTurn(tenantID, turnID)
	}
	recs, err := s.SessionStore.GetIterationHistoryByTurn(tenantID, turnID)
	if err == nil && len(recs) > 0 {
		return recs, nil
	}
	if !s.allowedTurnsInSegments(segs, []uint64{turnID})[turnID] {
		return recs, err
	}
	for i := len(segs) - 2; i >= 0; i-- {
		raw, rErr := s.mt.rawSessionStoreFor(segs[i].tenantID)
		if rErr != nil {
			continue
		}
		ancRecs, aErr := raw.GetIterationHistoryByTurn(segs[i].tenantID, turnID)
		if aErr == nil && len(ancRecs) > 0 {
			return ancRecs, nil
		}
	}
	return recs, err
}

func (s *lineageSessionStore) GetIterationHistoryByTurns(tenantID int64, turnIDs []uint64) (map[uint64][]storage.IterationRecord, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetIterationHistoryByTurns(tenantID, turnIDs)
	}
	out, err := s.SessionStore.GetIterationHistoryByTurns(tenantID, turnIDs)
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = make(map[uint64][]storage.IterationRecord)
	}
	var missing []uint64
	for _, tid := range turnIDs {
		if len(out[tid]) == 0 {
			missing = append(missing, tid)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	allowed := s.allowedTurnsInSegments(segs, missing)
	filteredMissing := make([]uint64, 0, len(missing))
	for _, tid := range missing {
		if allowed[tid] {
			filteredMissing = append(filteredMissing, tid)
		}
	}
	for i := len(segs) - 2; i >= 0 && len(filteredMissing) > 0; i-- {
		raw, rErr := s.mt.rawSessionStoreFor(segs[i].tenantID)
		if rErr != nil {
			continue
		}
		ancMap, aErr := raw.GetIterationHistoryByTurns(segs[i].tenantID, filteredMissing)
		if aErr != nil {
			continue
		}
		var stillMissing []uint64
		for _, tid := range filteredMissing {
			if len(ancMap[tid]) > 0 {
				out[tid] = ancMap[tid]
			} else {
				stillMissing = append(stillMissing, tid)
			}
		}
		filteredMissing = stillMissing
	}
	return out, nil
}

func (s *lineageSessionStore) GetIterationHistoryBeforeRange(tenantID int64, turnID uint64, beforeIter int) ([]storage.IterationRecord, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetIterationHistoryBeforeRange(tenantID, turnID, beforeIter)
	}
	recs, err := s.SessionStore.GetIterationHistoryBeforeRange(tenantID, turnID, beforeIter)
	if err == nil && len(recs) > 0 {
		return recs, nil
	}
	if !s.allowedTurnsInSegments(segs, []uint64{turnID})[turnID] {
		return recs, err
	}
	for i := len(segs) - 2; i >= 0; i-- {
		raw, rErr := s.mt.rawSessionStoreFor(segs[i].tenantID)
		if rErr != nil {
			continue
		}
		ancRecs, aErr := raw.GetIterationHistoryBeforeRange(segs[i].tenantID, turnID, beforeIter)
		if aErr == nil && len(ancRecs) > 0 {
			return ancRecs, nil
		}
	}
	return recs, err
}

func (s *lineageSessionStore) GetIterationHistoryByNumber(tenantID int64, turnID uint64, iteration int) (storage.IterationRecord, bool, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetIterationHistoryByNumber(tenantID, turnID, iteration)
	}
	rec, found, err := s.SessionStore.GetIterationHistoryByNumber(tenantID, turnID, iteration)
	if err == nil && found {
		return rec, true, nil
	}
	if !s.allowedTurnsInSegments(segs, []uint64{turnID})[turnID] {
		return rec, found, err
	}
	for i := len(segs) - 2; i >= 0; i-- {
		raw, rErr := s.mt.rawSessionStoreFor(segs[i].tenantID)
		if rErr != nil {
			continue
		}
		ancRec, ancFound, aErr := raw.GetIterationHistoryByNumber(segs[i].tenantID, turnID, iteration)
		if aErr == nil && ancFound {
			return ancRec, true, nil
		}
	}
	return rec, found, err
}

func (s *lineageSessionStore) GetSyntheticPairRowsByTurn(tenantID int64, turnID uint64) ([]llm.ChatMessage, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetSyntheticPairRowsByTurn(tenantID, turnID)
	}
	rows, err := s.SessionStore.GetSyntheticPairRowsByTurn(tenantID, turnID)
	if err == nil && len(rows) > 0 {
		return rows, nil
	}
	for i := len(segs) - 2; i >= 0; i-- {
		raw, rErr := s.mt.rawSessionStoreFor(segs[i].tenantID)
		if rErr != nil {
			continue
		}
		ancRows, aErr := raw.GetSyntheticPairRowsByTurn(segs[i].tenantID, turnID)
		if aErr == nil && len(ancRows) > 0 {
			filtered := ancRows[:0]
			for _, m := range ancRows {
				if m.ID <= segs[i].uptoID {
					filtered = append(filtered, m)
				}
			}
			if len(filtered) > 0 {
				return filtered, nil
			}
		}
	}
	return rows, err
}

func (s *lineageSessionStore) GetIterationAnchorsByTurn(tenantID int64, turnID uint64) ([]storage.IterationRecord, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetIterationAnchorsByTurn(tenantID, turnID)
	}
	recs, err := s.SessionStore.GetIterationAnchorsByTurn(tenantID, turnID)
	if err == nil && len(recs) > 0 {
		return recs, nil
	}
	if !s.allowedTurnsInSegments(segs, []uint64{turnID})[turnID] {
		return recs, err
	}
	for i := len(segs) - 2; i >= 0; i-- {
		raw, rErr := s.mt.rawSessionStoreFor(segs[i].tenantID)
		if rErr != nil {
			continue
		}
		ancRecs, aErr := raw.GetIterationAnchorsByTurn(segs[i].tenantID, turnID)
		if aErr == nil && len(ancRecs) > 0 {
			return ancRecs, nil
		}
	}
	return recs, err
}

func (s *lineageSessionStore) GetMaxIterationForTurn(tenantID int64, turnID uint64) (int, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetMaxIterationForTurn(tenantID, turnID)
	}
	maxIter, err := s.SessionStore.GetMaxIterationForTurn(tenantID, turnID)
	if err == nil && maxIter > 0 {
		return maxIter, nil
	}
	if !s.allowedTurnsInSegments(segs, []uint64{turnID})[turnID] {
		return maxIter, err
	}
	for i := len(segs) - 2; i >= 0; i-- {
		raw, rErr := s.mt.rawSessionStoreFor(segs[i].tenantID)
		if rErr != nil {
			continue
		}
		if ancMax, aErr := raw.GetMaxIterationForTurn(segs[i].tenantID, turnID); aErr == nil && ancMax > maxIter {
			maxIter = ancMax
		}
	}
	return maxIter, nil
}

func (s *lineageSessionStore) GetAllIterationHistory(tenantID int64) ([]storage.IterationRecord, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetAllIterationHistory(tenantID)
	}
	allowed := s.allowedTurnIDsInSegments(segs)
	seen := make(map[string]bool)
	var out []storage.IterationRecord
	for _, seg := range segs {
		var raw storage.SessionStore
		if seg.tenantID == s.leafTenantID {
			raw = s.SessionStore
		} else {
			raw, _ = s.mt.rawSessionStoreFor(seg.tenantID)
		}
		if raw == nil {
			continue
		}
		recs, rErr := raw.GetAllIterationHistory(seg.tenantID)
		if rErr != nil {
			continue
		}
		for _, r := range recs {
			if r.TurnID > 0 && !allowed[r.TurnID] {
				continue
			}
			key := fmt.Sprintf("%d:%d", r.TurnID, r.Iteration)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *lineageSessionStore) SearchMessages(ctx context.Context, tenantID int64, query string, limit int) ([]storage.SessionMessageMatch, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.SearchMessages(ctx, tenantID, query, limit)
	}
	seenID := make(map[int64]bool)
	var all []storage.SessionMessageMatch
	for i := len(segs) - 1; i >= 0; i-- {
		seg := segs[i]
		var raw storage.SessionStore
		if seg.tenantID == s.leafTenantID {
			raw = s.SessionStore
		} else {
			raw, _ = s.mt.rawSessionStoreFor(seg.tenantID)
		}
		if raw == nil {
			continue
		}
		matches, mErr := raw.SearchMessages(ctx, seg.tenantID, query, limit)
		if mErr != nil {
			continue
		}
		for _, m := range matches {
			if seg.uptoID != math.MaxInt64 && m.MessageID > seg.uptoID {
				continue
			}
			if seenID[m.MessageID] {
				continue
			}
			seenID[m.MessageID] = true
			all = append(all, m)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].MessageID > all[j].MessageID })
	if limit > 0 && len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

func (s *lineageSessionStore) PeekMessagesAroundTurn(ctx context.Context, tenantID int64, turnID uint64, radius int) ([]storage.SessionPeekMessage, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.PeekMessagesAroundTurn(ctx, tenantID, turnID, radius)
	}
	for i := len(segs) - 1; i >= 0; i-- {
		seg := segs[i]
		var raw storage.SessionStore
		if seg.tenantID == s.leafTenantID {
			raw = s.SessionStore
		} else {
			raw, _ = s.mt.rawSessionStoreFor(seg.tenantID)
		}
		if raw == nil {
			continue
		}
		peek, pErr := raw.PeekMessagesAroundTurn(ctx, seg.tenantID, turnID, radius)
		if pErr == nil && len(peek) > 0 {
			var filtered []storage.SessionPeekMessage
			for _, m := range peek {
				if seg.uptoID != math.MaxInt64 && m.ID > seg.uptoID {
					continue
				}
				filtered = append(filtered, m)
			}
			if len(filtered) > 0 {
				return filtered, nil
			}
		}
	}
	return nil, nil
}

func (s *lineageSessionStore) LatestAskControlRecord(tenantID int64) (int64, storage.HistoryRecordType, error) {
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.LatestAskControlRecord(tenantID)
	}
	id, rt, err := s.SessionStore.LatestAskControlRecord(tenantID)
	if err == nil && id > 0 {
		return id, rt, nil
	}
	// Check ancestors bounded by segs[i].uptoID using indexed SQL where supported.
	for i := len(segs) - 2; i >= 0; i-- {
		seg := segs[i]
		if rawStore, rErr := s.rawStoreForSegment(seg); rErr == nil {
			if br, ok := rawStore.(lineageBoundedReader); ok {
				if aid, art, aErr := br.LatestAskControlRecordUpTo(seg.tenantID, seg.uptoID); aErr == nil && aid > 0 {
					return aid, art, nil
				}
				continue
			}
		}
		recs, rErr := s.readSegmentFullHistory(seg)
		if rErr != nil {
			continue
		}
		for j := len(recs) - 1; j >= 0; j-- {
			if recs[j].Type == storage.HistoryRecordAskQuestion || recs[j].Type == storage.HistoryRecordAskAnswer {
				return recs[j].HistoryID, recs[j].Type, nil
			}
		}
	}
	return id, rt, err
}

// GetTurnOutlineBefore stitches paged user-turn outline entries across lineage
// segments in O(limit) indexed SQL queries so /api/history/outline and the jump
// rail stay fast and complete after rewind/fork.
func (s *lineageSessionStore) GetTurnOutlineBefore(tenantID int64, beforeID int64, limit int) ([]common.TurnOutlineEntry, int, bool, error) {
	type outlineReader interface {
		GetTurnOutlineBefore(tenantID int64, beforeID int64, limit int) ([]common.TurnOutlineEntry, int, bool, error)
	}
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		if r, ok := s.SessionStore.(outlineReader); ok {
			return r.GetTurnOutlineBefore(tenantID, beforeID, limit)
		}
		return nil, 0, false, nil
	}
	if limit <= 0 {
		limit = 60
	}
	if limit > 500 {
		limit = 500
	}

	type segOutline struct {
		entries []common.TurnOutlineEntry
		total   int
		hasMore bool
	}
	perSeg := make([]segOutline, len(segs))
	remaining := limit
	total := 0
	for i := len(segs) - 1; i >= 0; i-- {
		seg := segs[i]
		rawStore, rErr := s.rawStoreForSegment(seg)
		if rErr != nil {
			continue
		}
		br, ok := rawStore.(lineageBoundedReader)
		if !ok {
			continue
		}
		if remaining > 0 {
			entries, segTotal, segHasMore, oErr := br.GetTurnOutlineBeforeUpTo(seg.tenantID, beforeID, seg.uptoID, remaining)
			if oErr != nil {
				return nil, 0, false, oErr
			}
			perSeg[i] = segOutline{entries: entries, total: segTotal, hasMore: segHasMore}
			total += segTotal
			remaining -= len(entries)
		} else {
			_, segTotal, _, oErr := br.GetTurnOutlineBeforeUpTo(seg.tenantID, 0, seg.uptoID, 1)
			if oErr != nil {
				return nil, 0, false, oErr
			}
			perSeg[i] = segOutline{total: segTotal}
			total += segTotal
		}
	}

	// Recompute exact 1-based global Seq across all segments and determine hasMore.
	prefixBefore := 0
	hasMore := false
	var out []common.TurnOutlineEntry
	for i := range perSeg {
		if len(perSeg[i].entries) > 0 {
			if len(out) == 0 && (prefixBefore > 0 || perSeg[i].hasMore) {
				hasMore = true
			}
			for _, e := range perSeg[i].entries {
				e.Seq += prefixBefore
				out = append(out, e)
			}
		}
		prefixBefore += perSeg[i].total
	}
	return out, total, hasMore, nil
}

// ResolveDisplayWindowBoundAfter resolves a localized jump-to-turn window cursor
// across lineage segments so jumping to an older turn works seamlessly after rewind/fork.
func (s *lineageSessionStore) ResolveDisplayWindowBoundAfter(tenantID int64, targetDBID int64, targetTurnID uint64, afterCount int) (int64, bool, error) {
	type boundResolver interface {
		ResolveDisplayWindowBoundAfter(tenantID int64, targetDBID int64, targetTurnID uint64, afterCount int) (int64, bool, error)
	}
	branched, segs, err := s.isBranched(tenantID)
	if err != nil || !branched {
		if r, ok := s.SessionStore.(boundResolver); ok {
			return r.ResolveDisplayWindowBoundAfter(tenantID, targetDBID, targetTurnID, afterCount)
		}
		return 0, false, nil
	}
	if afterCount <= 0 {
		afterCount = 15
	}
	// Walk from newest to oldest to find the segment owning targetDBID / targetTurnID.
	for i := len(segs) - 1; i >= 0; i-- {
		seg := segs[i]
		if targetDBID > 0 && seg.uptoID != math.MaxInt64 && targetDBID > seg.uptoID {
			continue
		}
		rawStore, rErr := s.rawStoreForSegment(seg)
		if rErr != nil {
			continue
		}
		br, ok := rawStore.(lineageBoundedReader)
		if !ok {
			continue
		}
		boundID, hasNewer, rErr := br.ResolveDisplayWindowBoundAfterUpTo(seg.tenantID, targetDBID, targetTurnID, seg.uptoID, afterCount)
		if rErr != nil {
			continue
		}
		if hasNewer && boundID > 0 {
			return boundID, true, nil
		}
		// If target is near the tip of an ancestor segment, check if newer segments have rows.
		if i < len(segs)-1 {
			for j := i + 1; j < len(segs); j++ {
				if nextRaw, nErr := s.rawStoreForSegment(segs[j]); nErr == nil {
					if nextBR, ok2 := nextRaw.(lineageBoundedReader); ok2 {
						if msgs, cnt, mErr := nextBR.GetHistoryBeforeForDisplayUpTo(segs[j].tenantID, 0, segs[j].uptoID, afterCount); mErr == nil && cnt > 0 && len(msgs) > 0 {
							return msgs[0].ID, true, nil
						}
					}
				}
			}
		}
		// Verify whether this segment actually contained targetDBID; if so, target is within tail.
		if targetDBID > 0 {
			if _, found, fErr := br.GetHistoryRowByID(seg.tenantID, targetDBID); fErr == nil && found {
				return 0, false, nil
			}
		}
	}
	return 0, false, nil
}

func (s *lineageSessionStore) GetTimelineBefore(tenantID int64, beforeSeq int64, limit int) ([]storage.TimelineBlock, bool, int64, error) {
	branched, _, err := s.isBranched(tenantID)
	if err != nil || !branched {
		return s.SessionStore.GetTimelineBefore(tenantID, beforeSeq, limit)
	}
	blocks, hasMore, headSeq, err := s.SessionStore.GetTimelineBefore(tenantID, beforeSeq, limit)
	if err == nil && len(blocks) > 0 {
		return blocks, hasMore, headSeq, nil
	}
	// Synthesize timeline blocks from stitched display history if leaf timeline is empty.
	msgs, _, dErr := s.GetHistoryBeforeForDisplay(tenantID, 0, limit)
	if dErr != nil {
		return nil, false, 0, err
	}
	out := make([]storage.TimelineBlock, 0, len(msgs))
	for _, m := range msgs {
		kind := storage.TimelineBlockUser
		if m.CommandRow {
			kind = storage.TimelineBlockCommand
		} else if m.Role == "assistant" {
			kind = storage.TimelineBlockAssistantReply
		} else if m.Role != "user" {
			continue
		}
		sum, _ := json.Marshal(map[string]string{"role": m.Role, "content": m.Content})
		out = append(out, storage.TimelineBlock{
			Seq:         m.ID,
			TenantID:    tenantID,
			TurnID:      m.TurnID,
			Iteration:   m.Iteration,
			BlockKind:   kind,
			HistoryID:   m.ID,
			SummaryJSON: string(sum),
			CreatedAt:   m.Timestamp,
		})
	}
	return out, false, 0, nil
}

// Unused time import guard if needed later
var _ = time.Now
