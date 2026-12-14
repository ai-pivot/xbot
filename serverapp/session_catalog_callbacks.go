package serverapp

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"xbot/agent"
	"xbot/channel/web"
	"xbot/config"
	"xbot/internal/sessionaddr"
	"xbot/storage"
	"xbot/storage/common"
)

const (
	defaultDeepSearchCandidates = 120
	deepSearchWorkers           = 4
)

var cliLocalSyncState struct {
	mu       sync.Mutex
	homeDir  string
	modUnix  int64
	fileCnt  int
	syncedAt time.Time
}

// syncLocalCLIToCatalog imports local CLI session metadata JSON files (if any)
// into session_catalog without clobbering existing DB-backed catalog entries.
// Stat-guarded so repeated list/search calls avoid redundant disk reads.
func syncLocalCLIToCatalog(store storage.Storage) {
	if store == nil || store.SessionCatalog() == nil {
		return
	}
	sessDir := filepath.Join(config.XbotHome(), "sessions")
	info, err := os.Stat(sessDir)
	if err != nil || !info.IsDir() {
		return
	}
	entries, err := os.ReadDir(sessDir)
	if err != nil {
		return
	}
	modUnix := info.ModTime().UnixNano()
	fileCnt := len(entries)

	cliLocalSyncState.mu.Lock()
	unchanged := cliLocalSyncState.homeDir == sessDir &&
		cliLocalSyncState.modUnix == modUnix &&
		cliLocalSyncState.fileCnt == fileCnt &&
		time.Since(cliLocalSyncState.syncedAt) < 5*time.Second
	if unchanged {
		cliLocalSyncState.mu.Unlock()
		return
	}
	cliLocalSyncState.homeDir = sessDir
	cliLocalSyncState.modUnix = modUnix
	cliLocalSyncState.fileCnt = fileCnt
	cliLocalSyncState.syncedAt = time.Now()
	cliLocalSyncState.mu.Unlock()

	localRows, err := listCLISessionsFromLocalStore("", nil)
	if err != nil || len(localRows) == 0 {
		return
	}
	cat := store.SessionCatalog()
	for _, row := range localRows {
		if row.ChatID == "" || isInteractiveSubAgentTenant("cli", row.ChatID) {
			continue
		}
		existing, getErr := cat.Get("cli", row.ChatID)
		if getErr == nil && existing != nil {
			continue
		}
		workDir, _ := parseCLIChatID(row.ChatID)
		if !looksLikeWorkDir(workDir) {
			workDir = ""
		}
		tsNs := parseTenantTime(row.CreatedAt).UnixNano()
		if tsNs <= 0 {
			tsNs = time.Now().UnixNano()
		}
		_ = cat.Upsert(common.SessionCatalogEntry{
			Channel:      "cli",
			ChatID:       row.ChatID,
			Label:        row.Label,
			WorkDir:      workDir,
			CreatedAtNs:  tsNs,
			LastActiveNs: tsNs,
		})
	}
}

func catalogEntryToWebRow(entry common.SessionCatalogEntry) web.UserChatWithPreview {
	lastActive := ""
	if entry.LastActiveNs > 0 {
		lastActive = time.Unix(0, entry.LastActiveNs).UTC().Format(time.RFC3339)
	}
	createdAt := ""
	if entry.CreatedAtNs > 0 {
		createdAt = time.Unix(0, entry.CreatedAtNs).UTC().Format(time.RFC3339)
	}
	return web.UserChatWithPreview{
		ChatID:            entry.ChatID,
		Channel:           entry.Channel,
		Label:             displayLabelForTenant(entry.Channel, entry.ChatID, entry.Label),
		FirstPrompt:       entry.FirstPrompt,
		WorkDir:           entry.WorkDir,
		Model:             entry.Model,
		LastActive:        lastActive,
		LastActiveNs:      entry.LastActiveNs,
		Preview:           entry.LastPreview,
		CreatedAt:         createdAt,
		CreatedAtNs:       entry.CreatedAtNs,
		SortOrder:         entry.SortOrder,
		Pinned:            entry.Pinned,
		ArchivedAt:        entry.ArchivedAt,
		MessageCount:      entry.MessageCount,
		ParentChannel:     entry.ParentChannel,
		ParentChatID:      entry.ParentChatID,
		ForkUpToHistoryID: entry.ForkUpToHistoryID,
		ForkTurnID:        entry.ForkTurnID,
		ForkKind:          entry.ForkKind,
		LineageRootID:     entry.LineageRootID,
		LineageDepth:      entry.LineageDepth,
	}
}

func hasLiveSubAgentChild(row web.UserChatWithPreview) bool {
	for i := range row.Children {
		c := &row.Children[i]
		if c.Running || c.Status == "waiting_input" || hasLiveSubAgentChild(*c) {
			return true
		}
	}
	return false
}

func isRowLiveActive(row web.UserChatWithPreview) bool {
	return row.Running || row.Status == "waiting_input" || hasLiveSubAgentChild(row)
}

func matchesCatalogFilter(row web.UserChatWithPreview, channelFilter, workDirFilter string) bool {
	if channelFilter != "" && row.Channel != channelFilter {
		return false
	}
	if workDirFilter != "" && row.WorkDir != workDirFilter {
		return false
	}
	return true
}

func resolveRootParentFromAgentKey(chatID string) (channel, parentChatID string, ok bool) {
	cur := chatID
	for depth := 0; depth < 32; depth++ {
		info, parsed := parseAgentTenantChatID(cur)
		if !parsed {
			return "", "", false
		}
		if info.parentChannel != "agent" {
			return info.parentChannel, info.parentChatID, true
		}
		norm := sessionaddr.NormalizeStoredParent(sessionaddr.Key(info.parentChannel, info.parentChatID))
		if addr, addrOK := sessionaddr.Parse(norm); addrOK && addr.Channel != "agent" {
			if _, stillChild := parseAgentTenantChatID(info.parentChatID); !stillChild {
				return addr.Channel, addr.ChatID, true
			}
		}
		cur = info.parentChatID
	}
	return "", "", false
}

// listScopedSubAgents loads historical SubAgent tenant rows ONLY for the given
// main-session parents (via B-tree range predicates on UNIQUE(channel, chat_id))
// and merges currently live interactive sessions.
func listScopedSubAgents(webSQL *sql.DB, ag *agent.Agent, parents []web.UserChatWithPreview, includeOrphans bool) ([]web.UserChatWithPreview, error) {
	prefixSet := make(map[string]struct{}, len(parents)*4)
	parentKeys := make(map[string]bool, len(parents)*2)
	addParentPrefixes := func(ch, chatID string) {
		if ch == "" || chatID == "" || ch == "agent" || isInteractiveSubAgentTenant(ch, chatID) {
			return
		}
		base := sessionaddr.Key(ch, chatID)
		parentKeys[sessionTreeKey(ch, chatID)] = true
		prefixSet[base] = struct{}{}
		prefixSet["agent:"+base] = struct{}{}
		prefixSet["agent:agent:"+base] = struct{}{}
		for _, fb := range sessionTreeFallbackKeys(ch, chatID) {
			parentKeys[fb] = true
			prefixSet[fb] = struct{}{}
			prefixSet["agent:"+fb] = struct{}{}
		}
	}
	for _, p := range parents {
		ch := p.Channel
		if ch == "" {
			ch = "web"
		}
		addParentPrefixes(ch, p.ChatID)
	}

	var rows []web.UserChatWithPreview
	if webSQL != nil && len(prefixSet) > 0 {
		prefixes := make([]string, 0, len(prefixSet))
		for p := range prefixSet {
			prefixes = append(prefixes, p)
		}
		sort.Strings(prefixes)

		const chunkSize = 80
		for start := 0; start < len(prefixes); start += chunkSize {
			end := start + chunkSize
			if end > len(prefixes) {
				end = len(prefixes)
			}
			chunk := prefixes[start:end]
			var clauses []string
			args := make([]any, 0, len(chunk)*2)
			for _, p := range chunk {
				// '/' is ASCII 0x2F and '0' is ASCII 0x30: [p+"/", p+"0") is an exact
				// B-tree prefix range scan with zero LIKE wildcard ambiguity on '_' or '%'.
				clauses = append(clauses, "(t.chat_id >= ? AND t.chat_id < ?)")
				args = append(args, p+"/", p+"0")
			}
			q := `
				SELECT t.id, t.chat_id, t.created_at, t.last_active_at, COALESCE(t.preview, '')
				  FROM tenants t
				 WHERE t.channel = 'agent' AND (` + strings.Join(clauses, " OR ") + `)
				 ORDER BY t.last_active_at DESC
			`
			dbRows, err := webSQL.Query(q, args...)
			if err != nil {
				return nil, fmt.Errorf("list scoped subagents: %w", err)
			}
			for dbRows.Next() {
				var tenantID int64
				var chatID, createdStr, activeStr, preview string
				if scanErr := dbRows.Scan(&tenantID, &chatID, &createdStr, &activeStr, &preview); scanErr != nil {
					continue
				}
				if runes := []rune(preview); len(runes) > 80 {
					preview = string(runes[:80])
				}
				lastActive := parseTenantTime(activeStr)
				createdAt := parseTenantTime(createdStr)
				if createdAt.IsZero() {
					createdAt = lastActive
				}
				rows = append(rows, web.UserChatWithPreview{
					ChatID:     chatID,
					FullKey:    chatID,
					Channel:    "agent",
					Type:       "agent",
					Label:      displayLabelForTenant("agent", chatID, ""),
					LastActive: lastActive.Format(time.RFC3339),
					CreatedAt:  createdAt.Format(time.RFC3339),
					Preview:    preview,
				})
			}
			_ = dbRows.Close()
		}
	}

	if ag != nil {
		index := make(map[string]int, len(rows)*2+32)
		for i, row := range rows {
			k := subAgentRowKey(row)
			index[k] = i
			if canon := sessionaddr.TrimAgentLayers(k); canon != "" && canon != k {
				if _, exists := index[canon]; !exists {
					index[canon] = i
				}
			}
		}
		byChannel := ag.ListAllInteractiveSessions()
		for _, ch := range []string{"web", "cli", "agent"} {
			for _, s := range byChannel[ch] {
				cand := subAgentRowFromInteractiveSession(ch, s)
				if cand.ChatID == "" {
					continue
				}
				rootCh, rootChatID, ok := cand.ParentChannel, cand.ParentChatID, true
				if rootCh == "agent" {
					rootCh, rootChatID, ok = resolveRootParentFromAgentKey(cand.ChatID)
				}
				if ok {
					if parentKeys[sessionTreeKey(rootCh, rootChatID)] {
						rows = upsertSubAgentRow(rows, index, ch, s)
					}
				} else if includeOrphans && s.Running {
					rows = upsertSubAgentRow(rows, index, ch, s)
				}
			}
		}
		applyWebRunningStatusesFast(ag, rows)
	}
	return rows, nil
}

func collectLiveMainCandidates(store storage.Storage, ag *agent.Agent, channelFilter, workDirFilter string) []web.UserChatWithPreview {
	if ag == nil {
		return nil
	}
	running, waiting := ag.RuntimeStateSnapshot()
	liveKeys := make(map[string]web.SessionSelector)
	addLive := func(ch, chatID string) {
		if ch == "" || chatID == "" || ch == "agent" || isInteractiveSubAgentTenant(ch, chatID) {
			return
		}
		liveKeys[sessionTreeKey(ch, chatID)] = web.SessionSelector{Channel: ch, ChatID: chatID}
	}
	for k := range running {
		if addr, ok := sessionaddr.Parse(k); ok {
			if addr.Channel == "agent" {
				if rCh, rChat, rOK := resolveRootParentFromAgentKey(addr.ChatID); rOK {
					addLive(rCh, rChat)
				}
			} else {
				addLive(addr.Channel, addr.ChatID)
			}
		}
	}
	for k := range waiting {
		if addr, ok := sessionaddr.Parse(k); ok && addr.Channel != "agent" {
			addLive(addr.Channel, addr.ChatID)
		}
	}
	byChannel := ag.ListAllInteractiveSessions()
	for _, ch := range []string{"web", "cli", "agent"} {
		for _, s := range byChannel[ch] {
			if !s.Running {
				continue
			}
			cand := subAgentRowFromInteractiveSession(ch, s)
			rCh, rChat := cand.ParentChannel, cand.ParentChatID
			if rCh == "agent" {
				var ok bool
				rCh, rChat, ok = resolveRootParentFromAgentKey(cand.ChatID)
				if !ok {
					continue
				}
			}
			addLive(rCh, rChat)
		}
	}

	if len(liveKeys) == 0 {
		return nil
	}
	var out []web.UserChatWithPreview
	cat := store.SessionCatalog()
	var ls storage.TenantLineageStore
	if store != nil {
		ls, _ = store.Tenant().(storage.TenantLineageStore)
	}
	for _, sel := range liveKeys {
		// Hide active 'side' / 'rewind_archived' / 'tombstone' sessions from normal sidebar live list.
		if ls != nil {
			if tid, err := store.Tenant().GetTenantIDByChannelChatID(sel.Channel, sel.ChatID); err == nil && tid > 0 {
				if lin, lErr := ls.GetTenantLineage(tid); lErr == nil && lin.Visibility != "" && lin.Visibility != common.VisibilityNormal {
					continue
				}
			}
		}
		var row web.UserChatWithPreview
		if cat != nil {
			if entry, err := cat.Get(sel.Channel, sel.ChatID); err == nil && entry != nil {
				row = catalogEntryToWebRow(*entry)
			}
		}
		if row.ChatID == "" {
			now := time.Now().UTC()
			row = web.UserChatWithPreview{
				ChatID:       sel.ChatID,
				Channel:      sel.Channel,
				Label:        displayLabelForTenant(sel.Channel, sel.ChatID, ""),
				LastActive:   now.Format(time.RFC3339),
				LastActiveNs: now.UnixNano(),
				CreatedAt:    now.Format(time.RFC3339),
				CreatedAtNs:  now.UnixNano(),
			}
		}
		row.WorkDir = webSessionCWDWithPersisted(ag, sel.Channel, sel.ChatID, row.WorkDir)
		if !matchesCatalogFilter(row, channelFilter, workDirFilter) {
			continue
		}
		out = append(out, row)
	}
	sortSessionTreeMains(out)
	return out
}

func wireSessionCatalogCallbacks(callbacks *web.WebCallbacks, store storage.Storage, webSQL *sql.DB, ag *agent.Agent) {
	if callbacks == nil || store == nil {
		return
	}

	callbacks.SessionsCatalogList = func(senderID string, current web.SessionSelector, req web.SessionsListRequest) (web.SessionsListResponse, error) {
		cat := store.SessionCatalog()
		if cat == nil {
			return web.SessionsListResponse{Sessions: []web.SessionTreeNode{}}, nil
		}
		syncLocalCLIToCatalog(store)

		archivedOnly := false
		switch strings.ToLower(strings.TrimSpace(req.Archived)) {
		case "only", "archived", "true":
			archivedOnly = true
		}

		var cursor *common.SessionCatalogCursor
		if req.Cursor != nil && req.Cursor.LastActiveNs > 0 {
			cursor = &common.SessionCatalogCursor{
				LastActiveNs: req.Cursor.LastActiveNs,
				ChatID:       req.Cursor.ChatID,
				Channel:      req.Cursor.Channel,
			}
		}
		isFirstPage := cursor == nil

		listRes, err := cat.List(common.SessionCatalogListQuery{
			Cursor:           cursor,
			Limit:            req.Limit,
			Channel:          strings.TrimSpace(req.Channel),
			WorkDir:          strings.TrimSpace(req.WorkDir),
			Archived:         archivedOnly,
			IncludePinnedTop: isFirstPage && !archivedOnly,
		})
		if err != nil {
			return web.SessionsListResponse{}, err
		}

		seen := make(map[string]bool, len(listRes.Items)+len(listRes.Pinned)+8)
		var combinedMains []web.UserChatWithPreview

		if isFirstPage && !archivedOnly {
			for _, row := range collectLiveMainCandidates(store, ag, strings.TrimSpace(req.Channel), strings.TrimSpace(req.WorkDir)) {
				key := sessionTreeKey(row.Channel, row.ChatID)
				if seen[key] {
					continue
				}
				seen[key] = true
				combinedMains = append(combinedMains, row)
			}
			for _, entry := range listRes.Pinned {
				row := catalogEntryToWebRow(entry)
				key := sessionTreeKey(row.Channel, row.ChatID)
				if seen[key] {
					continue
				}
				seen[key] = true
				combinedMains = append(combinedMains, row)
			}
		}

		for _, entry := range listRes.Items {
			row := catalogEntryToWebRow(entry)
			key := sessionTreeKey(row.Channel, row.ChatID)
			if seen[key] {
				continue
			}
			seen[key] = true
			combinedMains = append(combinedMains, row)
		}

		ls, _ := store.Tenant().(storage.TenantLineageStore)
		for i := range combinedMains {
			combinedMains[i].WorkDir = webSessionCWDWithPersisted(ag, combinedMains[i].Channel, combinedMains[i].ChatID, combinedMains[i].WorkDir)
			if strings.HasPrefix(combinedMains[i].ParentChatID, "rewind_") && ls != nil {
				var ownerID int64
				if _, sErr := fmt.Sscanf(combinedMains[i].ParentChatID, "rewind_%d_", &ownerID); sErr == nil && ownerID > 0 {
					if ownerLin, lErr := ls.GetTenantLineage(ownerID); lErr == nil && ownerLin.Visibility != common.VisibilityTombstone {
						combinedMains[i].ParentChannel = ownerLin.Channel
						combinedMains[i].ParentChatID = ownerLin.ChatID
					}
				}
			}
		}
		markCurrentSession(combinedMains, current)
		applyWebRunningStatusesFast(ag, combinedMains)

		includeOrphans := isFirstPage && !archivedOnly && strings.TrimSpace(req.WorkDir) == "" && strings.TrimSpace(req.Channel) == ""
		subagents, err := listScopedSubAgents(webSQL, ag, combinedMains, includeOrphans)
		if err != nil {
			return web.SessionsListResponse{}, err
		}
		tree := buildSessionTree(combinedMains, subagents)

		var activeLive, pinnedNodes, streamNodes []web.SessionTreeNode
		for _, node := range tree.Sessions {
			if isFirstPage && !archivedOnly && isRowLiveActive(node.UserChatWithPreview) {
				activeLive = append(activeLive, node)
				continue
			}
			if isFirstPage && !archivedOnly && (node.Pinned || node.SortOrder > 0) {
				pinnedNodes = append(pinnedNodes, node)
				continue
			}
			streamNodes = append(streamNodes, node)
		}
		if streamNodes == nil {
			streamNodes = []web.SessionTreeNode{}
		}

		var nextCursor *web.SessionsListCursor
		if listRes.NextCursor != nil {
			nextCursor = &web.SessionsListCursor{
				LastActiveNs: listRes.NextCursor.LastActiveNs,
				ChatID:       listRes.NextCursor.ChatID,
				Channel:      listRes.NextCursor.Channel,
			}
		}

		projects := make([]web.SessionProjectStat, 0, len(listRes.Projects))
		for _, p := range listRes.Projects {
			projects = append(projects, web.SessionProjectStat{
				WorkDir: p.WorkDir,
				Count:   p.Count,
			})
		}

		return web.SessionsListResponse{
			ActiveLive:      activeLive,
			Pinned:          pinnedNodes,
			Sessions:        streamNodes,
			OrphanSubAgents: tree.OrphanSubAgents,
			HasMore:         listRes.HasMore,
			NextCursor:      nextCursor,
			ArchivedCount:   listRes.ArchivedCount,
			Projects:        projects,
		}, nil
	}

	callbacks.SessionsCatalogSearch = func(ctx context.Context, senderID string, req web.SessionsSearchRequest) (web.SessionsSearchResponse, error) {
		cat := store.SessionCatalog()
		if cat == nil {
			return web.SessionsSearchResponse{Hits: []web.SessionSearchHit{}}, nil
		}
		syncLocalCLIToCatalog(store)

		limit := req.Limit
		if limit <= 0 {
			limit = common.SessionCatalogSearchLimitDefault
		} else if limit > common.SessionCatalogSearchLimitMax {
			limit = common.SessionCatalogSearchLimitMax
		}
		var sinceNs int64
		if req.SinceDays > 0 {
			sinceNs = time.Now().Add(-time.Duration(req.SinceDays) * 24 * time.Hour).UnixNano()
		}

		searchQ := common.SessionCatalogSearchQuery{
			Query:           req.Query,
			Channel:         strings.TrimSpace(req.Channel),
			WorkDir:         strings.TrimSpace(req.WorkDir),
			IncludeArchived: req.IncludeArchived,
			ArchivedOnly:    req.ArchivedOnly,
			SinceNs:         sinceNs,
			Limit:           limit,
		}
		layer1Hits, err := cat.Search(searchQ)
		if err != nil {
			return web.SessionsSearchResponse{}, err
		}

		excludeKeys := make(map[common.SessionCatalogKey]bool, len(layer1Hits))
		rows := make([]web.UserChatWithPreview, len(layer1Hits))
		for i, h := range layer1Hits {
			rows[i] = catalogEntryToWebRow(h.Entry)
			excludeKeys[common.SessionCatalogKey{Channel: h.Entry.Channel, ChatID: h.Entry.ChatID}] = true
		}
		applyWebRunningStatusesFast(ag, rows)

		hits := make([]web.SessionSearchHit, 0, len(layer1Hits)+16)
		for i, h := range layer1Hits {
			hits = append(hits, web.SessionSearchHit{
				Session:   rows[i],
				MatchedIn: h.MatchedIn,
				Snippet:   h.Snippet,
				TurnID:    h.TurnID,
				MessageID: h.MessageID,
				Score:     h.Score,
			})
		}

		var deepScanned int32
		queryTrim := strings.TrimSpace(req.Query)
		if req.Deep && queryTrim != "" && len(hits) < limit && ag != nil && ag.MultiSession() != nil {
			candidates, candErr := cat.ListCandidatesForDeepSearch(searchQ, excludeKeys, defaultDeepSearchCandidates)
			if candErr == nil && len(candidates) > 0 {
				type indexedHit struct {
					idx int
					hit web.SessionSearchHit
				}
				jobs := make(chan int, len(candidates))
				for i := range candidates {
					jobs <- i
				}
				close(jobs)

				var mu sync.Mutex
				var deepHits []indexedHit
				var wg sync.WaitGroup
				workers := deepSearchWorkers
				if len(candidates) < workers {
					workers = len(candidates)
				}
				for w := 0; w < workers; w++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						for idx := range jobs {
							if ctx.Err() != nil {
								return
							}
							cand := candidates[idx]
							atomic.AddInt32(&deepScanned, 1)
							matches, searchErr := ag.MultiSession().SearchSessionMessagesReadOnly(ctx, cand.TenantID, queryTrim, 1)
							if searchErr != nil || len(matches) == 0 {
								continue
							}
							m := matches[0]
							row := catalogEntryToWebRow(cand)
							mu.Lock()
							deepHits = append(deepHits, indexedHit{
								idx: idx,
								hit: web.SessionSearchHit{
									Session:   row,
									MatchedIn: "message",
									Snippet:   m.Snippet,
									TurnID:    m.TurnID,
									MessageID: m.MessageID,
									Score:     10,
								},
							})
							mu.Unlock()
						}
					}()
				}
				wg.Wait()

				sort.Slice(deepHits, func(i, j int) bool {
					return deepHits[i].idx < deepHits[j].idx
				})
				deepRows := make([]web.UserChatWithPreview, len(deepHits))
				for i := range deepHits {
					deepRows[i] = deepHits[i].hit.Session
				}
				applyWebRunningStatusesFast(ag, deepRows)
				for i := range deepHits {
					if len(hits) >= limit {
						break
					}
					deepHits[i].hit.Session = deepRows[i]
					hits = append(hits, deepHits[i].hit)
				}
			}
		}

		return web.SessionsSearchResponse{
			Hits:        hits,
			DeepScanned: int(atomic.LoadInt32(&deepScanned)),
		}, nil
	}

	callbacks.SessionCatalogPeek = func(ctx context.Context, senderID string, req web.SessionPeekRequest) (web.SessionPeekResponse, error) {
		channelName := strings.TrimSpace(req.Channel)
		if channelName == "" {
			channelName = "web"
		}
		chatID := strings.TrimSpace(req.ChatID)
		if chatID == "" {
			return web.SessionPeekResponse{}, fmt.Errorf("chat_id is required")
		}

		var sessionRow web.UserChatWithPreview
		var foundCatalog bool
		if cat := store.SessionCatalog(); cat != nil {
			if entry, err := cat.Get(channelName, chatID); err == nil && entry != nil {
				sessionRow = catalogEntryToWebRow(*entry)
				foundCatalog = true
			}
		}

		tenantID, _ := store.Tenant().GetTenantIDByChannelChatID(channelName, chatID)
		if !foundCatalog && tenantID <= 0 {
			return web.SessionPeekResponse{}, fmt.Errorf("session not found")
		}
		if !foundCatalog {
			sessionRow = web.UserChatWithPreview{
				ChatID:  chatID,
				Channel: channelName,
				Label:   displayLabelForTenant(channelName, chatID, ""),
			}
		}
		rows := []web.UserChatWithPreview{sessionRow}
		applyWebRunningStatusesFast(ag, rows)
		sessionRow = rows[0]

		var peekMsgs []web.SessionPeekMessage
		if tenantID > 0 && ag != nil && ag.MultiSession() != nil {
			rawMsgs, err := ag.MultiSession().PeekSessionTurnReadOnly(ctx, tenantID, req.TurnID, req.Radius)
			if err != nil {
				return web.SessionPeekResponse{}, err
			}
			peekMsgs = make([]web.SessionPeekMessage, 0, len(rawMsgs))
			for _, m := range rawMsgs {
				peekMsgs = append(peekMsgs, web.SessionPeekMessage{
					ID:        m.ID,
					Role:      m.Role,
					Content:   m.Content,
					TurnID:    m.TurnID,
					Timestamp: m.CreatedAt,
					Matched:   m.Matched,
				})
			}
		}
		if peekMsgs == nil {
			peekMsgs = []web.SessionPeekMessage{}
		}
		return web.SessionPeekResponse{
			Session:  sessionRow,
			Messages: peekMsgs,
			TurnID:   req.TurnID,
		}, nil
	}

	callbacks.ChatSetPinned = func(senderID, channel, chatID string, pinned bool) error {
		cat := store.SessionCatalog()
		if cat == nil {
			return fmt.Errorf("session catalog not available")
		}
		return cat.SetPinned(channel, chatID, pinned)
	}

	callbacks.ChatSetArchived = func(senderID, channel, chatID string, archived bool) error {
		cat := store.SessionCatalog()
		if cat == nil {
			return fmt.Errorf("session catalog not available")
		}
		return cat.SetArchived(channel, chatID, archived, time.Now())
	}

	callbacks.SessionsArchiveBatch = func(senderID string, req web.SessionsArchiveBatchRequest) (int64, error) {
		cat := store.SessionCatalog()
		if cat == nil {
			return 0, fmt.Errorf("session catalog not available")
		}
		var refs []common.SessionCatalogKey
		for _, sel := range req.Chats {
			ch := strings.TrimSpace(sel.Channel)
			if ch == "" {
				ch = "web"
			}
			if strings.TrimSpace(sel.ChatID) == "" {
				continue
			}
			refs = append(refs, common.SessionCatalogKey{Channel: ch, ChatID: strings.TrimSpace(sel.ChatID)})
		}
		var beforeNs int64
		if len(refs) == 0 && !req.Unarchive {
			days := req.IdleDays
			if days <= 0 {
				days = 30
			}
			beforeNs = time.Now().Add(-time.Duration(days) * 24 * time.Hour).UnixNano()
		}
		return cat.ArchiveBatch(refs, beforeNs, !req.Unarchive, time.Now())
	}
}
