package session

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"xbot/llm"
	log "xbot/logger"
	"xbot/storage"
	"xbot/storage/common"
	"xbot/storage/sqlite"
	"xbot/tools"
)

// PointerForkOptions controls O(1) pointer branching behavior.
type PointerForkOptions struct {
	// UpToHistoryID branches at or before this history row (0 = latest persisted row of source).
	UpToHistoryID int64
	// Mode selects "fork" (visible in sidebar) or "side" (hidden Side Question deck).
	Mode string
}

func normalizeForkMode(mode string) (forkKind, visibility string) {
	if mode == storage.ForkKindSide {
		return storage.ForkKindSide, storage.VisibilitySide
	}
	return storage.ForkKindFork, storage.VisibilityNormal
}

func (m *MultiTenantSession) maxFamilyHistoryID(lineageStore storage.TenantLineageStore, rootID int64, extras ...int64) int64 {
	var maxID int64
	for _, x := range extras {
		if x > maxID {
			maxID = x
		}
	}
	if lineageStore != nil && rootID > 0 {
		if family, err := lineageStore.ListLineageFamily(rootID); err == nil {
			for _, member := range family {
				if member.ForkUpToHistoryID > maxID {
					maxID = member.ForkUpToHistoryID
				}
				if raw, rErr := m.rawSessionStoreFor(member.TenantID); rErr == nil {
					if seeder, ok := raw.(storage.HistorySequenceSeeder); ok {
						if rMax, mErr := seeder.MaxRawHistoryID(member.TenantID); mErr == nil && rMax > maxID {
							maxID = rMax
						}
					}
				}
			}
		}
	}
	return maxID
}

// resolveCompressedAncestor walks srcTenantID's segment chain to find the earliest
// segment whose own DB actually owns uptoID, avoiding deeper chains when branching
// at an older turn or from an empty leaf that already points to an archive.
func (m *MultiTenantSession) resolveCompressedAncestor(
	lineageStore storage.TenantLineageStore,
	srcTenantID, uptoID int64,
) (parentTenantID int64, parentChannel, parentChatID string, depth int) {
	ls := lineageSessionStore{mt: m, leafTenantID: srcTenantID}
	segs, err := ls.resolveSegments()
	if err != nil || len(segs) == 0 {
		lin, _ := lineageStore.GetTenantLineage(srcTenantID)
		return srcTenantID, lin.Channel, lin.ChatID, lin.LineageDepth + 1
	}
	for idx, seg := range segs {
		var segMax int64
		if raw, rErr := m.rawSessionStoreFor(seg.tenantID); rErr == nil {
			if seeder, ok := raw.(storage.HistorySequenceSeeder); ok {
				segMax, _ = seeder.MaxRawHistoryID(seg.tenantID)
			}
		}
		// If this segment owns rows up to uptoID (or is the root segment), point here.
		limit := seg.uptoID
		if segMax > 0 && (uptoID <= limit && uptoID <= segMax) {
			lin, _ := lineageStore.GetTenantLineage(seg.tenantID)
			return seg.tenantID, lin.Channel, lin.ChatID, idx + 1
		}
	}
	lin, _ := lineageStore.GetTenantLineage(srcTenantID)
	return srcTenantID, lin.Channel, lin.ChatID, len(segs)
}

// PointerForkSession branches (srcChannel, srcChatID) into (dstChannel, dstChatID)
// using an O(1) read-only parent pointer instead of copying session_messages or
// iteration_history. Preserves full tool fidelity, KV-cache prefix, CWD, and shell env.
func (m *MultiTenantSession) PointerForkSession(
	srcChannel, srcChatID, dstChannel, dstChatID string,
	opts PointerForkOptions,
) (storage.TenantLineage, error) {
	if m == nil || m.store == nil {
		return storage.TenantLineage{}, fmt.Errorf("multi-session store not initialized")
	}
	lineageStore, ok := m.store.Tenant().(storage.TenantLineageStore)
	if !ok {
		return storage.TenantLineage{}, fmt.Errorf("storage backend does not support pointer fork")
	}

	// Reject nonexistent source without materializing a phantom tenant.
	if _, cached := m.GetSession(srcChannel, srcChatID); !cached {
		id, err := m.store.Tenant().GetTenantIDByChannelChatID(srcChannel, srcChatID)
		if err != nil || id == 0 {
			return storage.TenantLineage{}, fmt.Errorf("source session %s:%s not found", srcChannel, srcChatID)
		}
	}

	srcSess, err := m.GetOrCreateSession(srcChannel, srcChatID)
	if err != nil {
		return storage.TenantLineage{}, fmt.Errorf("open source session %s:%s: %w", srcChannel, srcChatID, err)
	}
	dstSess, err := m.GetOrCreateSession(dstChannel, dstChatID)
	if err != nil {
		return storage.TenantLineage{}, fmt.Errorf("open destination session %s:%s: %w", dstChannel, dstChatID, err)
	}

	srcTenantID := srcSess.TenantID()
	dstTenantID := dstSess.TenantID()

	srcLin, err := lineageStore.GetTenantLineage(srcTenantID)
	if err != nil {
		srcLin = storage.TenantLineage{TenantID: srcTenantID, Channel: srcChannel, ChatID: srcChatID}
	}
	rootID := srcLin.LineageRootID
	if rootID == 0 {
		rootID = srcTenantID
		srcLin.LineageRootID = rootID
		_ = lineageStore.SetTenantLineage(srcLin)
	}

	forkKind, visibility := normalizeForkMode(opts.Mode)

	// Inspect source's bounded metadata in O(segments) to anchor exact uptoID and forkTurnID
	// without loading the full append-only history table into memory.
	uptoID, forkTurnID, err := m.resolveForkAnchorMeta(srcSess.SessionService(), srcTenantID, opts.UpToHistoryID)
	if err != nil {
		return storage.TenantLineage{}, fmt.Errorf("read source history %s:%s: %w", srcChannel, srcChatID, err)
	}

	dstLin := storage.TenantLineage{
		TenantID:          dstTenantID,
		Channel:           dstChannel,
		ChatID:            dstChatID,
		ParentChannel:     srcChannel,
		ParentChatID:      srcChatID,
		ForkUpToHistoryID: uptoID,
		ForkTurnID:        forkTurnID,
		ForkKind:          forkKind,
		Visibility:        visibility,
		LineageRootID:     rootID,
	}

	if uptoID > 0 {
		effParentID, effParentCh, effParentCID, effDepth := m.resolveCompressedAncestor(lineageStore, srcTenantID, uptoID)
		maxFamID := m.maxFamilyHistoryID(lineageStore, rootID, uptoID)
		if seeder, ok := dstSess.SessionService().(storage.HistorySequenceSeeder); ok {
			if sErr := seeder.SeedHistorySequence(dstTenantID, maxFamID); sErr != nil {
				return storage.TenantLineage{}, fmt.Errorf("seed child sequence: %w", sErr)
			}
		}

		if effDepth > maxPointerForkDepth {
			// Depth cap: materialize flattened base once so lookup never exceeds maxPointerForkDepth.
			srcStore := lineageSessionStore{SessionStore: dstSess.SessionService(), mt: m, leafTenantID: effParentID}
			_ = srcStore
			msgs, gErr := srcSess.GetMessages()
			if gErr == nil && len(msgs) > 0 {
				var uptoMsgs []llm.ChatMessage
				for _, msg := range msgs {
					if msg.ID == 0 || msg.ID <= uptoID {
						msg.ID = 0
						if len(msg.ToolCalls) > 0 {
							msg.ToolCalls = append([]llm.ToolCall(nil), msg.ToolCalls...)
						}
						uptoMsgs = append(uptoMsgs, msg)
					}
				}
				uptoMsgs = llm.SanitizeMessages(uptoMsgs)
				if len(uptoMsgs) > 0 {
					_, _ = dstSess.AppendMessages(uptoMsgs)
				}
			}
			dstLin.ParentTenantID = 0
			dstLin.LineageDepth = 0
		} else {
			dstLin.ParentTenantID = effParentID
			dstLin.ParentChannel = effParentCh
			dstLin.ParentChatID = effParentCID
			dstLin.LineageDepth = effDepth
		}
	}

	if err := lineageStore.SetTenantLineage(dstLin); err != nil {
		return storage.TenantLineage{}, fmt.Errorf("persist pointer lineage: %w", err)
	}
	m.syncCachedSessionStore(dstChannel, dstChatID, dstTenantID)

	// Inherit CWD and shell env snapshot (isolated copy, future mutations stay local).
	if cwd := srcSess.GetCurrentDir(); cwd != "" {
		dstSess.SetCurrentDir(cwd)
	}
	tools.CloneShellEnv(sessKey(srcChannel, srcChatID), sessKey(dstChannel, dstChatID))

	// Clone session artifacts so historical TurnArtifactCards inside the forked
	// timeline remain openable instead of appearing as "deleted".
	if prov, ok := m.store.(interface {
		Interactions() common.InteractionStore
	}); ok {
		if isvc := prov.Interactions(); isvc != nil {
			_ = isvc.CopySessionArtifactsForFork(srcChannel, srcChatID, dstChannel, dstChatID)
		}
	}

	dstSess.invalidateHistoryCache()
	m.refreshTenantPreview(dstTenantID)
	return dstLin, nil
}

// archiveLeafSessionDB moves tenantID's own leaf rows into a new rewind_archived
// synthetic tenant and gives tenantID a fresh empty leaf DB seeded above maxFamilyID.
// Any existing pointer-children pointing directly to tenantID are repointed to the archive.
func (m *MultiTenantSession) archiveLeafSessionDB(
	lineageStore storage.TenantLineageStore,
	channel, chatID string,
	tenantID int64,
	oldLin storage.TenantLineage,
	maxFamilyID int64,
) (int64, string, error) {
	archChatID := fmt.Sprintf("rewind_%d_%x", tenantID, time.Now().UnixNano()&0xfffffff)
	archTenantID, err := lineageStore.CreateSyntheticTenant(channel, archChatID)
	if err != nil {
		return 0, "", fmt.Errorf("create rewind archive tenant: %w", err)
	}

	rootID := oldLin.LineageRootID
	if rootID == 0 {
		rootID = tenantID
	}

	if m.db != nil {
		key := sessKey(channel, chatID)
		m.mu.Lock()
		oldInfo, infoErr := m.tenantSvc.GetTenantDBInfo(tenantID)
		oldDBPath := ""
		if infoErr == nil {
			oldDBPath = oldInfo.DBPath
		}
		if oldDBPath == "" {
			oldDBPath = sqlite.SessionDBRelPath(channel, chatID)
		}
		m.closeSessionDB(tenantID)

		if err := m.tenantSvc.SetTenantDBPath(archTenantID, oldDBPath); err != nil {
			m.mu.Unlock()
			return 0, "", fmt.Errorf("assign archive db_path: %w", err)
		}
		if err := m.tenantSvc.SetTenantMigrated(archTenantID); err != nil {
			m.mu.Unlock()
			return 0, "", fmt.Errorf("mark archive migrated: %w", err)
		}

		archDB, aErr := m.sessionDB(archTenantID)
		if aErr != nil {
			m.mu.Unlock()
			return 0, "", fmt.Errorf("open archive db: %w", aErr)
		}
		if err := sqlite.NewSessionService(archDB).RewriteAllRowsTenantID(tenantID, archTenantID); err != nil {
			m.mu.Unlock()
			return 0, "", fmt.Errorf("rewrite archive tenant_id: %w", err)
		}

		newRelPath := sqlite.SessionDBRelPath(channel, fmt.Sprintf("%s__r%d", chatID, archTenantID))
		if err := m.tenantSvc.SetTenantDBPath(tenantID, newRelPath); err != nil {
			m.mu.Unlock()
			return 0, "", fmt.Errorf("assign fresh db_path: %w", err)
		}
		if err := m.tenantSvc.SetTenantMigrated(tenantID); err != nil {
			m.mu.Unlock()
			return 0, "", fmt.Errorf("mark fresh db migrated: %w", err)
		}
		newDB, nErr := m.sessionDB(tenantID)
		if nErr != nil {
			m.mu.Unlock()
			return 0, "", fmt.Errorf("open fresh session db: %w", nErr)
		}
		newSvc := sqlite.NewSessionService(newDB)
		if maxFamilyID > 0 {
			_ = newSvc.SeedHistorySequence(tenantID, maxFamilyID)
		}
		if sess, ok := m.tenantCache[key]; ok && sess != nil {
			sess.historyCacheMu.Lock()
			sess.sessionDB = newDB
			sess.sessionStore = m.wrapLineageSessionStore(tenantID, newSvc)
			sess.invalidateHistoryCacheLocked()
			sess.historyCacheMu.Unlock()
		}
		m.mu.Unlock()
	} else {
		raw, rErr := m.rawSessionStoreFor(tenantID)
		if rErr != nil {
			return 0, "", rErr
		}
		if seeder, ok := raw.(storage.HistorySequenceSeeder); ok {
			if err := seeder.RewriteAllRowsTenantID(tenantID, archTenantID); err != nil {
				return 0, "", err
			}
			if maxFamilyID > 0 {
				_ = seeder.SeedHistorySequence(tenantID, maxFamilyID)
			}
		}
		if sess, ok := m.GetSession(channel, chatID); ok {
			sess.invalidateHistoryCache()
		}
	}

	archLin := storage.TenantLineage{
		TenantID:          archTenantID,
		Channel:           channel,
		ChatID:            archChatID,
		ParentTenantID:    oldLin.ParentTenantID,
		ParentChannel:     oldLin.ParentChannel,
		ParentChatID:      oldLin.ParentChatID,
		ForkUpToHistoryID: oldLin.ForkUpToHistoryID,
		ForkTurnID:        oldLin.ForkTurnID,
		ForkKind:          storage.ForkKindRewindArchived,
		Visibility:        storage.VisibilityRewindArchived,
		LineageRootID:     rootID,
		LineageDepth:      oldLin.LineageDepth,
	}
	if err := lineageStore.SetTenantLineage(archLin); err != nil {
		return 0, "", fmt.Errorf("persist archive lineage: %w", err)
	}
	if oldLin.Preview != "" {
		_ = m.store.Tenant().SetTenantPreview(archTenantID, oldLin.Preview)
	}
	if err := lineageStore.RepointChildren(tenantID, archTenantID, channel, archChatID); err != nil {
		return 0, "", fmt.Errorf("repoint children to archive: %w", err)
	}
	return archTenantID, archChatID, nil
}

// treeRewindHistory performs a non-destructive rewind: archives any pre-rewind leaf
// timeline (and repoints all child forks / side questions onto the archive) before
// moving the session pointer to prevHistoryID (the row immediately preceding historyID).
func (m *MultiTenantSession) treeRewindHistory(channel, chatID string, historyID int64) (llm.ChatMessage, int, error) {
	if historyID <= 0 {
		return llm.ChatMessage{}, 0, fmt.Errorf("history_id is required")
	}
	tenantID, err := m.store.Tenant().GetTenantIDByChannelChatID(channel, chatID)
	if err != nil {
		return llm.ChatMessage{}, 0, fmt.Errorf("get tenant: %w", err)
	}
	if tenantID == 0 {
		return llm.ChatMessage{}, 0, fmt.Errorf("session %s:%s not found", channel, chatID)
	}
	lineageStore, ok := m.store.Tenant().(storage.TenantLineageStore)
	if !ok {
		return m.legacyDestructiveRewind(channel, chatID, tenantID, historyID)
	}

	svc, err := m.SessionServiceFor(tenantID)
	if err != nil {
		return llm.ChatMessage{}, 0, fmt.Errorf("open session store for rewind: %w", err)
	}
	targetRec, prevHistoryID, prevTurnID, turnIdx, restoredPromptTokens, stitchedMaxID, err := m.resolveRewindTargetMeta(svc, tenantID, historyID)
	if err != nil {
		return llm.ChatMessage{}, 0, err
	}

	oldLin, err := lineageStore.GetTenantLineage(tenantID)
	if err != nil {
		oldLin = storage.TenantLineage{TenantID: tenantID, Channel: channel, ChatID: chatID, Visibility: storage.VisibilityNormal}
	}
	rootID := oldLin.LineageRootID
	if rootID == 0 {
		rootID = tenantID
	}

	var maxRaw int64
	if raw, rErr := m.rawSessionStoreFor(tenantID); rErr == nil {
		if seeder, ok := raw.(storage.HistorySequenceSeeder); ok {
			maxRaw, _ = seeder.MaxRawHistoryID(tenantID)
		}
	}
	famMaxID := m.maxFamilyHistoryID(lineageStore, rootID, maxRaw)
	if stitchedMaxID > famMaxID {
		famMaxID = stitchedMaxID
	}

	var parentCandidateID int64
	if maxRaw > 0 {
		archOldLin := oldLin
		if archOldLin.ForkTurnID == 0 && prevTurnID > 0 {
			// Anchor the original root timeline at its rewind split turn so sibling
			// branch switchers (< i/N >) remain stably pinned to prevTurnID even
			// after switching back and forth between branches.
			archOldLin.ForkTurnID = prevTurnID
		}
		archID, _, aErr := m.archiveLeafSessionDB(lineageStore, channel, chatID, tenantID, archOldLin, famMaxID)
		if aErr != nil {
			return llm.ChatMessage{}, 0, aErr
		}
		parentCandidateID = archID
	} else {
		// Leaf DB had 0 own rows (e.g. rewinding deeper into an ancestor). Preserve any children first.
		if oldLin.ParentTenantID > 0 {
			_ = lineageStore.RepointChildren(tenantID, oldLin.ParentTenantID, oldLin.ParentChannel, oldLin.ParentChatID)
		}
		parentCandidateID = oldLin.ParentTenantID
	}

	newLin := storage.TenantLineage{
		TenantID:      tenantID,
		Channel:       channel,
		ChatID:        chatID,
		ForkKind:      storage.ForkKindRewind,
		Visibility:    oldLin.Visibility,
		LineageRootID: rootID,
	}
	if newLin.Visibility == "" {
		newLin.Visibility = storage.VisibilityNormal
	}
	if prevHistoryID > 0 && parentCandidateID > 0 {
		effID, effCh, effCID, effDepth := m.resolveCompressedAncestor(lineageStore, parentCandidateID, prevHistoryID)
		newLin.ParentTenantID = effID
		newLin.ParentChannel = effCh
		newLin.ParentChatID = effCID
		newLin.ForkUpToHistoryID = prevHistoryID
		newLin.ForkTurnID = prevTurnID
		newLin.LineageDepth = effDepth
	}
	if err := lineageStore.SetTenantLineage(newLin); err != nil {
		return llm.ChatMessage{}, 0, fmt.Errorf("update rewound lineage: %w", err)
	}
	m.syncCachedSessionStore(channel, chatID, tenantID)

	if sess, ok := m.GetSession(channel, chatID); ok {
		sess.invalidateHistoryCache()
	}
	if err := m.store.Memory().SetTokenState(context.Background(), tenantID, restoredPromptTokens, 0); err != nil {
		log.WithError(err).WithField("tenant_id", tenantID).Warn("rewind: restore tenant_state token watermark failed")
	}
	m.refreshTenantPreview(tenantID)

	target := llm.ChatMessage{
		ID:        targetRec.HistoryID,
		Role:      targetRec.Message.Role,
		Content:   targetRec.Message.Content,
		Timestamp: targetRec.CreatedAt,
		TurnID:    targetRec.TurnID,
	}
	return target, turnIdx, nil
}

// resolveForkAnchorMeta finds (maxHistoryID, maxTurnID) <= limitUpToID using
// indexed SQL queries when supported, falling back to GetFullHistory otherwise.
func (m *MultiTenantSession) resolveForkAnchorMeta(svc storage.SessionStore, tenantID, limitUpToID int64) (int64, uint64, error) {
	ls := lineageSessionStore{SessionStore: unwrapRawSessionStore(svc), mt: m, leafTenantID: tenantID}
	segs, err := ls.resolveSegments()
	if err == nil && len(segs) > 0 {
		allBounded := true
		var maxID int64
		var maxTurn uint64
		for _, seg := range segs {
			rs, rErr := ls.rawStoreForSegment(seg)
			if rErr != nil {
				allBounded = false
				break
			}
			br, ok := rs.(lineageBoundedReader)
			if !ok {
				allBounded = false
				break
			}
			effUpTo := seg.uptoID
			if limitUpToID > 0 && limitUpToID < effUpTo {
				effUpTo = limitUpToID
			}
			id, turn, mErr := br.GetLatestHistoryMetaUpTo(seg.tenantID, effUpTo)
			if mErr != nil {
				return 0, 0, mErr
			}
			if id > maxID {
				maxID = id
			}
			if turn > maxTurn {
				maxTurn = turn
			}
		}
		if allBounded {
			return maxID, maxTurn, nil
		}
	}

	recs, err := svc.GetFullHistory(tenantID)
	if err != nil {
		return 0, 0, err
	}
	var uptoID int64
	var forkTurnID uint64
	for _, r := range recs {
		if limitUpToID > 0 && r.HistoryID > limitUpToID {
			break
		}
		if r.HistoryID > uptoID {
			uptoID = r.HistoryID
		}
		if r.TurnID > forkTurnID {
			forkTurnID = r.TurnID
		}
	}
	return uptoID, forkTurnID, nil
}

// resolveRewindTargetMeta resolves target record + previous history/turn/token
// watermarks around historyID using indexed SQL probes (O(segments)) instead of
// loading the entire append-only history table on large sessions.
func (m *MultiTenantSession) resolveRewindTargetMeta(
	svc storage.SessionStore,
	tenantID, historyID int64,
) (targetRec *storage.HistoryRecord, prevHistoryID int64, prevTurnID uint64, turnIdx int, restoredPromptTokens int64, stitchedMaxID int64, err error) {
	ls := lineageSessionStore{SessionStore: unwrapRawSessionStore(svc), mt: m, leafTenantID: tenantID}
	segs, sErr := ls.resolveSegments()
	if sErr == nil && len(segs) > 0 {
		allBounded := true
		rawStores := make([]lineageBoundedReader, len(segs))
		for i, seg := range segs {
			rs, rErr := ls.rawStoreForSegment(seg)
			if rErr != nil {
				allBounded = false
				break
			}
			br, ok := rs.(lineageBoundedReader)
			if !ok {
				allBounded = false
				break
			}
			rawStores[i] = br
		}
		if allBounded {
			for i := len(segs) - 1; i >= 0; i-- {
				seg := segs[i]
				if maxID, _, mErr := rawStores[i].GetLatestHistoryMetaUpTo(seg.tenantID, seg.uptoID); mErr == nil && maxID > stitchedMaxID {
					stitchedMaxID = maxID
				}
				if targetRec == nil && (seg.uptoID == math.MaxInt64 || historyID <= seg.uptoID) {
					if rec, found, fErr := rawStores[i].GetHistoryRowByID(seg.tenantID, historyID); fErr == nil && found {
						recCopy := rec
						targetRec = &recCopy
					}
				}
			}
			if targetRec == nil {
				return nil, 0, 0, 0, 0, 0, fmt.Errorf("rewind target history_id %d not found", historyID)
			}
			if targetRec.Type != storage.HistoryRecordMessage || targetRec.Message.DisplayOnly || targetRec.Message.Role != "user" {
				return nil, 0, 0, 0, 0, 0, fmt.Errorf("history_id %d is not a rewindable user message", historyID)
			}
			beforeTarget := historyID - 1
			if beforeTarget > 0 {
				for i, seg := range segs {
					eff := seg.uptoID
					if beforeTarget < eff {
						eff = beforeTarget
					}
					id, turn, mErr := rawStores[i].GetLatestHistoryMetaUpTo(seg.tenantID, eff)
					if mErr != nil {
						return nil, 0, 0, 0, 0, 0, mErr
					}
					if id > prevHistoryID {
						prevHistoryID = id
					}
					if turn > prevTurnID {
						prevTurnID = turn
					}
					if cnt, cErr := rawStores[i].CountVisibleUserMessagesUpTo(seg.tenantID, eff); cErr == nil {
						turnIdx += cnt
					}
				}
				for i := len(segs) - 1; i >= 0; i-- {
					seg := segs[i]
					eff := seg.uptoID
					if beforeTarget < eff {
						eff = beforeTarget
					}
					if tok, found, tErr := rawStores[i].GetLastUserMessageContextTokensUpTo(seg.tenantID, eff); tErr == nil && found {
						if tok > 0 {
							restoredPromptTokens = tok
						}
						break
					}
				}
			}
			turnIdx++
			return targetRec, prevHistoryID, prevTurnID, turnIdx, restoredPromptTokens, stitchedMaxID, nil
		}
	}

	records, gErr := svc.GetFullHistory(tenantID)
	if gErr != nil {
		return nil, 0, 0, 0, 0, 0, fmt.Errorf("load history for rewind: %w", gErr)
	}
	if len(records) > 0 {
		stitchedMaxID = records[len(records)-1].HistoryID
	}
	for i := range records {
		r := &records[i]
		if r.HistoryID == historyID {
			targetRec = r
			if r.Type != storage.HistoryRecordMessage || r.Message.DisplayOnly || r.Message.Role != "user" {
				return nil, 0, 0, 0, 0, 0, fmt.Errorf("history_id %d is not a rewindable user message", historyID)
			}
			turnIdx++
			break
		}
		if r.HistoryID < historyID {
			prevHistoryID = r.HistoryID
			if r.TurnID > prevTurnID {
				prevTurnID = r.TurnID
			}
			if r.Type == storage.HistoryRecordMessage && !r.Message.DisplayOnly && r.Message.Role == "user" {
				turnIdx++
				if r.ContextTokens > 0 {
					restoredPromptTokens = r.ContextTokens
				}
			}
		}
	}
	if targetRec == nil {
		return nil, 0, 0, 0, 0, 0, fmt.Errorf("rewind target history_id %d not found", historyID)
	}
	return targetRec, prevHistoryID, prevTurnID, turnIdx, restoredPromptTokens, stitchedMaxID, nil
}

func (m *MultiTenantSession) legacyDestructiveRewind(channel, chatID string, tenantID, historyID int64) (llm.ChatMessage, int, error) {
	svc, err := m.SessionServiceFor(tenantID)
	if err != nil {
		return llm.ChatMessage{}, 0, fmt.Errorf("open session store for rewind: %w", err)
	}
	target, turnIdx, promptTokens, err := svc.RewindToHistoryID(tenantID, historyID)
	if err != nil {
		return llm.ChatMessage{}, 0, err
	}
	if sess, ok := m.GetSession(channel, chatID); ok {
		sess.invalidateHistoryCache()
	}
	if err := m.store.Memory().SetTokenState(context.Background(), tenantID, promptTokens, 0); err != nil {
		log.WithError(err).WithField("tenant_id", tenantID).Warn("rewind: restore tenant_state token watermark failed")
	}
	m.refreshTenantPreview(tenantID)
	return target, turnIdx, nil
}

// SwitchRewindBranch switches (channel, chatID) onto another timeline branch within
// its lineage family (archiving any non-empty current leaf first so nothing is lost).
func (m *MultiTenantSession) SwitchRewindBranch(channel, chatID string, targetBranchTenantID int64) error {
	if m == nil || m.store == nil {
		return fmt.Errorf("multi-session store not initialized")
	}
	lineageStore, ok := m.store.Tenant().(storage.TenantLineageStore)
	if !ok {
		return fmt.Errorf("storage backend does not support branch switching")
	}
	tenantID, err := m.store.Tenant().GetTenantIDByChannelChatID(channel, chatID)
	if err != nil || tenantID == 0 {
		return fmt.Errorf("session %s:%s not found", channel, chatID)
	}
	if targetBranchTenantID == tenantID || targetBranchTenantID <= 0 {
		return nil
	}

	curLin, err := lineageStore.GetTenantLineage(tenantID)
	if err != nil {
		return fmt.Errorf("read current lineage: %w", err)
	}
	targetLin, err := lineageStore.GetTenantLineage(targetBranchTenantID)
	if err != nil {
		return fmt.Errorf("target branch %d not found: %w", targetBranchTenantID, err)
	}

	curRoot := curLin.LineageRootID
	if curRoot == 0 {
		curRoot = curLin.TenantID
	}
	targetRoot := targetLin.LineageRootID
	if targetRoot == 0 {
		targetRoot = targetLin.TenantID
	}
	if curRoot != targetRoot {
		return fmt.Errorf("target branch %d does not belong to session lineage root %d", targetBranchTenantID, curRoot)
	}

	var maxRaw int64
	if raw, rErr := m.rawSessionStoreFor(tenantID); rErr == nil {
		if seeder, ok := raw.(storage.HistorySequenceSeeder); ok {
			maxRaw, _ = seeder.MaxRawHistoryID(tenantID)
		}
	}
	famMaxID := m.maxFamilyHistoryID(lineageStore, curRoot, maxRaw)

	if maxRaw > 0 {
		if _, _, aErr := m.archiveLeafSessionDB(lineageStore, channel, chatID, tenantID, curLin, famMaxID); aErr != nil {
			return aErr
		}
	}

	// Resolve target branch's stitched tail metadata (history_id, turn_id, prompt tokens) in O(segments).
	targetStore, err := m.SessionServiceFor(targetBranchTenantID)
	if err != nil {
		return fmt.Errorf("open target branch %d: %w", targetBranchTenantID, err)
	}
	targetMaxID, targetMaxTurn, err := m.resolveForkAnchorMeta(targetStore, targetBranchTenantID, 0)
	if err != nil {
		return fmt.Errorf("read target branch %d metadata: %w", targetBranchTenantID, err)
	}
	restoredPromptTokens, _ := targetStore.GetLastUserMessageContextTokens(targetBranchTenantID)

	if raw, rErr := m.rawSessionStoreFor(tenantID); rErr == nil {
		if seeder, ok := raw.(storage.HistorySequenceSeeder); ok && famMaxID > 0 {
			_ = seeder.SeedHistorySequence(tenantID, famMaxID)
		}
	}

	vis := curLin.Visibility
	if vis == "" {
		vis = storage.VisibilityNormal
	}
	// Preserve the divergence split turn (not targetMaxTurn) so sibling switchers
	// stay anchored at the exact turn where these timelines forked.
	splitTurn := targetLin.ForkTurnID
	if splitTurn == 0 {
		splitTurn = curLin.ForkTurnID
	}
	if splitTurn == 0 {
		splitTurn = targetMaxTurn
	}
	newLin := storage.TenantLineage{
		TenantID:          tenantID,
		Channel:           channel,
		ChatID:            chatID,
		ParentTenantID:    targetBranchTenantID,
		ParentChannel:     targetLin.Channel,
		ParentChatID:      targetLin.ChatID,
		ForkUpToHistoryID: targetMaxID,
		ForkTurnID:        splitTurn,
		ForkKind:          storage.ForkKindRewind,
		Visibility:        vis,
		LineageRootID:     curRoot,
		LineageDepth:      targetLin.LineageDepth + 1,
	}
	if err := lineageStore.SetTenantLineage(newLin); err != nil {
		return fmt.Errorf("update switched branch lineage: %w", err)
	}
	m.syncCachedSessionStore(channel, chatID, tenantID)

	if sess, ok := m.GetSession(channel, chatID); ok {
		sess.invalidateHistoryCache()
	}
	_ = m.store.Memory().SetTokenState(context.Background(), tenantID, restoredPromptTokens, 0)
	m.refreshTenantPreview(tenantID)
	return nil
}

// GetTenantDivergenceDigest returns an O(1) summary of activity on tenantID
// strictly after afterHistoryID using indexed SQL on tenantID's own DB.
func (m *MultiTenantSession) GetTenantDivergenceDigest(tenantID, afterHistoryID int64) common.BranchDivergenceDigest {
	if m == nil || tenantID <= 0 {
		return common.BranchDivergenceDigest{}
	}
	raw, err := m.rawSessionStoreFor(tenantID)
	if err != nil {
		return common.BranchDivergenceDigest{}
	}
	type digestReader interface {
		GetBranchDivergenceDigest(tenantID, afterHistoryID int64) (common.BranchDivergenceDigest, error)
	}
	if dr, ok := raw.(digestReader); ok {
		if d, dErr := dr.GetBranchDivergenceDigest(tenantID, afterHistoryID); dErr == nil {
			return d
		}
	}
	return common.BranchDivergenceDigest{}
}

// DeleteRewindArchive removes (or tombstones when still referenced by live children)
// an archived rewind timeline owned by (channel, chatID).
func (m *MultiTenantSession) DeleteRewindArchive(channel, chatID string, archiveTenantID int64) error {
	if m == nil || m.store == nil {
		return fmt.Errorf("multi-session store not initialized")
	}
	lineageStore, ok := m.store.Tenant().(storage.TenantLineageStore)
	if !ok {
		return fmt.Errorf("storage backend does not support branch deletion")
	}
	ownerID, err := m.store.Tenant().GetTenantIDByChannelChatID(channel, chatID)
	if err != nil || ownerID == 0 {
		return fmt.Errorf("session %s:%s not found", channel, chatID)
	}
	if archiveTenantID <= 0 || archiveTenantID == ownerID {
		return fmt.Errorf("cannot delete active session as archive")
	}
	ownerLin, err := lineageStore.GetTenantLineage(ownerID)
	if err != nil {
		return fmt.Errorf("read session lineage: %w", err)
	}
	archLin, err := lineageStore.GetTenantLineage(archiveTenantID)
	if err != nil {
		return fmt.Errorf("archive branch %d not found: %w", archiveTenantID, err)
	}
	ownerRoot := ownerLin.LineageRootID
	if ownerRoot == 0 {
		ownerRoot = ownerID
	}
	archRoot := archLin.LineageRootID
	if archRoot == 0 {
		archRoot = archLin.TenantID
	}
	if ownerRoot != archRoot {
		return fmt.Errorf("archive branch %d does not belong to session lineage", archiveTenantID)
	}
	if archLin.Visibility != storage.VisibilityRewindArchived {
		return fmt.Errorf("target branch %d is not a rewind archive", archiveTenantID)
	}
	expectedPrefix := fmt.Sprintf("rewind_%d_", ownerID)
	if !strings.HasPrefix(archLin.ChatID, expectedPrefix) {
		return fmt.Errorf("archive branch %d is not owned by this session", archiveTenantID)
	}
	// Prevent deleting the branch the user is currently standing on (empty leaf at archive tip).
	var ownerMaxRaw int64
	if raw, rErr := m.rawSessionStoreFor(ownerID); rErr == nil {
		if seeder, ok := raw.(storage.HistorySequenceSeeder); ok {
			ownerMaxRaw, _ = seeder.MaxRawHistoryID(ownerID)
		}
	}
	if ownerMaxRaw == 0 && ownerLin.ParentTenantID == archiveTenantID {
		archMax := int64(0)
		if svc, sErr := m.SessionServiceFor(archiveTenantID); sErr == nil {
			if mID, _, mErr := m.resolveForkAnchorMeta(svc, archiveTenantID, 0); mErr == nil {
				archMax = mID
			}
		}
		if ownerLin.ForkUpToHistoryID >= archMax && archMax > 0 {
			return fmt.Errorf("cannot delete the currently active timeline branch")
		}
	}
	return m.DeleteOrTombstoneSession(archLin.Channel, archLin.ChatID)
}

// PromoteRewindArchiveToFork creates a new normal sidebar session pointing O(1)
// at archiveTenantID's full stitched history so the user can continue chatting on
// that historical timeline independently without losing the main session.
func (m *MultiTenantSession) PromoteRewindArchiveToFork(
	channel, chatID string,
	archiveTenantID int64,
	dstChannel, dstChatID string,
) (storage.TenantLineage, error) {
	if m == nil || m.store == nil {
		return storage.TenantLineage{}, fmt.Errorf("multi-session store not initialized")
	}
	lineageStore, ok := m.store.Tenant().(storage.TenantLineageStore)
	if !ok {
		return storage.TenantLineage{}, fmt.Errorf("storage backend does not support branch promotion")
	}
	ownerID, err := m.store.Tenant().GetTenantIDByChannelChatID(channel, chatID)
	if err != nil || ownerID == 0 {
		return storage.TenantLineage{}, fmt.Errorf("session %s:%s not found", channel, chatID)
	}
	ownerLin, err := lineageStore.GetTenantLineage(ownerID)
	if err != nil {
		return storage.TenantLineage{}, fmt.Errorf("read session lineage: %w", err)
	}
	archLin, err := lineageStore.GetTenantLineage(archiveTenantID)
	if err != nil {
		return storage.TenantLineage{}, fmt.Errorf("archive branch %d not found: %w", archiveTenantID, err)
	}
	ownerRoot := ownerLin.LineageRootID
	if ownerRoot == 0 {
		ownerRoot = ownerID
	}
	archRoot := archLin.LineageRootID
	if archRoot == 0 {
		archRoot = archLin.TenantID
	}
	if ownerRoot != archRoot {
		return storage.TenantLineage{}, fmt.Errorf("archive branch %d does not belong to session lineage", archiveTenantID)
	}
	if dstChannel == "" {
		dstChannel = channel
	}
	lin, err := m.PointerForkSession(archLin.Channel, archLin.ChatID, dstChannel, dstChatID, PointerForkOptions{
		Mode: storage.ForkKindFork,
	})
	if err != nil {
		return storage.TenantLineage{}, err
	}
	// Preserve the original split turn if the archive had one so sidebar #turn stays meaningful.
	if archLin.ForkTurnID > 0 && lin.ForkTurnID != archLin.ForkTurnID {
		lin.ForkTurnID = archLin.ForkTurnID
		_ = lineageStore.SetTenantLineage(lin)
	}
	// Inherit CWD & shell env from owner session when archive has none.
	if ownerSess, ok := m.GetSession(channel, chatID); ok {
		if dstSess, ok2 := m.GetSession(dstChannel, dstChatID); ok2 && dstSess.GetCurrentDir() == "" {
			if cwd := ownerSess.GetCurrentDir(); cwd != "" {
				dstSess.SetCurrentDir(cwd)
			}
		}
		tools.CloneShellEnv(sessKey(channel, chatID), sessKey(dstChannel, dstChatID))
	}
	return lin, nil
}

// RenameLineageBranch assigns a user-friendly custom label to any branch node
// within (channel, chatID)'s lineage family without leaking hidden archive/side
// nodes into the visible session catalog.
func (m *MultiTenantSession) RenameLineageBranch(channel, chatID, senderID string, targetTenantID int64, label string) error {
	if m == nil || m.store == nil {
		return fmt.Errorf("multi-session store not initialized")
	}
	lineageStore, ok := m.store.Tenant().(storage.TenantLineageStore)
	if !ok {
		return fmt.Errorf("storage backend does not support branch rename")
	}
	ownerID, err := m.store.Tenant().GetTenantIDByChannelChatID(channel, chatID)
	if err != nil || ownerID == 0 {
		return fmt.Errorf("session %s:%s not found", channel, chatID)
	}
	ownerLin, err := lineageStore.GetTenantLineage(ownerID)
	if err != nil {
		return fmt.Errorf("read session lineage: %w", err)
	}
	targetLin, err := lineageStore.GetTenantLineage(targetTenantID)
	if err != nil {
		return fmt.Errorf("target branch %d not found: %w", targetTenantID, err)
	}
	ownerRoot := ownerLin.LineageRootID
	if ownerRoot == 0 {
		ownerRoot = ownerID
	}
	targetRoot := targetLin.LineageRootID
	if targetRoot == 0 {
		targetRoot = targetLin.TenantID
	}
	if ownerRoot != targetRoot {
		return fmt.Errorf("target branch %d does not belong to session lineage", targetTenantID)
	}
	label = strings.TrimSpace(label)
	if err := m.store.Tenant().RenameChat(targetLin.Channel, senderID, targetLin.ChatID, label); err != nil {
		return fmt.Errorf("rename branch: %w", err)
	}
	// Never let hidden rewind_archived / side nodes leak into session_catalog as normal rows.
	if targetLin.Visibility == storage.VisibilityRewindArchived {
		if cat := m.store.SessionCatalog(); cat != nil {
			_ = cat.Delete(targetLin.Channel, targetLin.ChatID)
		}
	} else if targetLin.Visibility != "" && targetLin.Visibility != storage.VisibilityNormal {
		_ = lineageStore.SetTenantVisibility(targetLin.TenantID, targetLin.Visibility, targetLin.ForkKind)
	}
	return nil
}

// DeleteOrTombstoneSession hides and preserves a deleted session as a tombstone if
// live pointer-children still depend on it, and garbage-collects unreachable tombstone
// or orphaned rewind_archived ancestors bottom-up once their last child is deleted.
func (m *MultiTenantSession) DeleteOrTombstoneSession(channel, chatID string) error {
	if m == nil || m.store == nil {
		return nil
	}
	if prov, ok := m.store.(interface {
		Interactions() common.InteractionStore
	}); ok {
		if isvc := prov.Interactions(); isvc != nil {
			_ = isvc.DeleteSessionInteractions(channel, chatID)
		}
	}
	lineageStore, ok := m.store.Tenant().(storage.TenantLineageStore)
	if !ok {
		return m.DestroySession(channel, chatID)
	}
	tenantID, err := m.store.Tenant().GetTenantIDByChannelChatID(channel, chatID)
	if err != nil || tenantID == 0 {
		return nil
	}

	childrenCnt, err := lineageStore.CountLiveChildren(tenantID)
	if err == nil && childrenCnt > 0 {
		lin, _ := lineageStore.GetTenantLineage(tenantID)
		m.evictCachedSession(sessKey(channel, chatID))
		if err := lineageStore.SetTenantVisibility(tenantID, storage.VisibilityTombstone, lin.ForkKind); err != nil {
			return err
		}
		if cat := m.store.SessionCatalog(); cat != nil {
			_ = cat.Delete(channel, chatID)
		}
		return nil
	}

	lin, linErr := lineageStore.GetTenantLineage(tenantID)
	if err := m.DestroySession(channel, chatID); err != nil {
		return err
	}
	if cat := m.store.SessionCatalog(); cat != nil {
		_ = cat.Delete(channel, chatID)
	}
	if linErr != nil {
		return nil
	}

	// Bottom-up tombstone / unreachable-archive refcount GC.
	currParent := lin.ParentTenantID
	for steps := 0; steps < maxLineageChainWalk && currParent > 0; steps++ {
		pLin, pErr := lineageStore.GetTenantLineage(currParent)
		if pErr != nil {
			break
		}
		if pLin.Visibility != storage.VisibilityTombstone && pLin.Visibility != storage.VisibilityRewindArchived {
			break
		}
		cnt, cErr := lineageStore.CountLiveChildren(currParent)
		if cErr != nil || cnt > 0 {
			break
		}
		nextParent := pLin.ParentTenantID
		_ = m.DestroySession(pLin.Channel, pLin.ChatID)
		if cat := m.store.SessionCatalog(); cat != nil {
			_ = cat.Delete(pLin.Channel, pLin.ChatID)
		}
		currParent = nextParent
	}

	// Also clean up any orphaned rewind_archived nodes in the family when zero live normal/side sessions remain.
	if lin.LineageRootID > 0 {
		if fam, fErr := lineageStore.ListLineageFamily(lin.LineageRootID); fErr == nil {
			hasLive := false
			for _, f := range fam {
				if f.Visibility == storage.VisibilityNormal || f.Visibility == storage.VisibilitySide {
					hasLive = true
					break
				}
			}
			if !hasLive {
				// Destroy deepest nodes first so leaf-to-root children count drops cleanly.
				slices.Reverse(fam)
				for _, f := range fam {
					if f.Visibility == storage.VisibilityTombstone || f.Visibility == storage.VisibilityRewindArchived {
						if cnt, _ := lineageStore.CountLiveChildren(f.TenantID); cnt == 0 {
							_ = m.DestroySession(f.Channel, f.ChatID)
						}
					}
				}
			}
		}
	}
	return nil
}

// GetLineageChain returns the resolved lineage metadata and optional family nodes for (channel, chatID).
func (m *MultiTenantSession) GetLineageChain(channel, chatID string) (current storage.TenantLineage, family []storage.TenantLineage, err error) {
	if m == nil || m.store == nil {
		return storage.TenantLineage{}, nil, nil
	}
	lineageStore, ok := m.store.Tenant().(storage.TenantLineageStore)
	if !ok {
		return storage.TenantLineage{}, nil, nil
	}
	tenantID, err := m.store.Tenant().GetTenantIDByChannelChatID(channel, chatID)
	if err != nil || tenantID == 0 {
		return storage.TenantLineage{}, nil, nil
	}
	current, err = lineageStore.GetTenantLineage(tenantID)
	if err != nil {
		return storage.TenantLineage{}, nil, nil
	}
	rootID := current.LineageRootID
	if rootID == 0 {
		rootID = current.TenantID
	}
	family, _ = lineageStore.ListLineageFamily(rootID)
	if len(family) == 0 {
		family = []storage.TenantLineage{current}
	}
	// Resolve nearest non-archived ancestor as user-facing parent for UI navigation.
	if current.ParentTenantID > 0 {
		visited := map[int64]bool{current.TenantID: true}
		pID := current.ParentTenantID
		for steps := 0; steps < maxLineageChainWalk && pID > 0; steps++ {
			if visited[pID] {
				break
			}
			visited[pID] = true
			pLin, pErr := lineageStore.GetTenantLineage(pID)
			if pErr != nil {
				break
			}
			if pLin.Visibility == storage.VisibilityNormal || pLin.Visibility == storage.VisibilitySide {
				current.ParentChannel = pLin.Channel
				current.ParentChatID = pLin.ChatID
				current.ParentTenantID = pLin.TenantID
				break
			}
			// If an archive has no remaining normal session above it, point parent_channel/chat_id to sibling live node with same root if it matches.
			if pLin.ParentTenantID == 0 {
				break
			}
			pID = pLin.ParentTenantID
		}
	}
	return current, family, nil
}

// unused math guard
var _ = math.MaxInt64
