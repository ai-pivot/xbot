package serverapp

import (
	"fmt"
	"sort"
	"strings"

	"xbot/agent"
	"xbot/channel/web"
	"xbot/storage"
	"xbot/storage/common"
)

func resolveNodeDisplayLabel(store storage.Storage, lin common.TenantLineage) string {
	if lin.Label != "" {
		return lin.Label
	}
	if store != nil {
		if cat := store.SessionCatalog(); cat != nil {
			if e, err := cat.Get(lin.Channel, lin.ChatID); err == nil && e != nil && e.Label != "" {
				return displayLabelForTenant(lin.Channel, lin.ChatID, e.Label)
			}
		}
		if lbl, err := store.Tenant().GetChatLabel(lin.Channel, lin.ChatID); err == nil && lbl != "" {
			return displayLabelForTenant(lin.Channel, lin.ChatID, lbl)
		}
	}
	return displayLabelForTenant(lin.Channel, lin.ChatID, "")
}

func resolveVisibleParentForLineage(
	store storage.Storage,
	lin common.TenantLineage,
	family []common.TenantLineage,
) (parentChannel, parentChatID, parentLabel string) {
	if lin.ParentTenantID <= 0 {
		return "", "", ""
	}
	// A rewound session pointing to its own archived timeline has no external parent
	// session — never return self as parent (which would open duplicate split panes
	// and render bogus InheritedHorizonDivider bars).
	if lin.ForkKind == common.ForkKindRewind &&
		strings.HasPrefix(lin.ParentChatID, fmt.Sprintf("rewind_%d_", lin.TenantID)) {
		return "", "", ""
	}
	// First check if a direct live ancestor resolved cleanly.
	byID := make(map[int64]common.TenantLineage, len(family))
	for _, f := range family {
		byID[f.TenantID] = f
	}
	if p, ok := byID[lin.ParentTenantID]; ok && p.TenantID != lin.TenantID &&
		(p.Visibility == common.VisibilityNormal || p.Visibility == common.VisibilitySide) {
		return p.Channel, p.ChatID, resolveNodeDisplayLabel(store, p)
	}
	// Otherwise map archived branch back to its owning live root session in family (never self).
	if strings.HasPrefix(lin.ParentChatID, "rewind_") {
		var ownerID int64
		if _, scanErr := fmt.Sscanf(lin.ParentChatID, "rewind_%d_", &ownerID); scanErr == nil && ownerID > 0 {
			if ownerID == lin.TenantID {
				return "", "", ""
			}
			if owner, ok := byID[ownerID]; ok && owner.Visibility != common.VisibilityTombstone {
				return owner.Channel, owner.ChatID, resolveNodeDisplayLabel(store, owner)
			}
		}
	}
	if rootID := lin.LineageRootID; rootID > 0 {
		if root, ok := byID[rootID]; ok && root.TenantID != lin.TenantID && root.Visibility != common.VisibilityTombstone {
			return root.Channel, root.ChatID, resolveNodeDisplayLabel(store, root)
		}
	}
	return lin.ParentChannel, lin.ParentChatID, resolveNodeDisplayLabel(store, common.TenantLineage{
		Channel: lin.ParentChannel, ChatID: lin.ParentChatID,
	})
}

func maxRawHistoryIDForTenant(ag *agent.Agent, tenantID int64) int64 {
	if ag == nil || ag.MultiSession() == nil || tenantID <= 0 {
		return 0
	}
	raw, err := ag.MultiSession().Store().Session(tenantID)
	if err != nil {
		return 0
	}
	if seeder, ok := raw.(storage.HistorySequenceSeeder); ok {
		if m, mErr := seeder.MaxRawHistoryID(tenantID); mErr == nil {
			return m
		}
	}
	return 0
}

func maxStitchedHistoryIDForTenant(ag *agent.Agent, tenantID int64) int64 {
	if ag == nil || ag.MultiSession() == nil || tenantID <= 0 {
		return 0
	}
	svc, err := ag.MultiSession().SessionServiceFor(tenantID)
	if err != nil {
		return 0
	}
	type stitchedMaxIDReader interface {
		MaxStitchedHistoryID(tenantID int64) (int64, error)
	}
	if fast, ok := svc.(stitchedMaxIDReader); ok {
		if maxID, mErr := fast.MaxStitchedHistoryID(tenantID); mErr == nil {
			return maxID
		}
	}
	if seeder, ok := svc.(storage.HistorySequenceSeeder); ok {
		if maxID, mErr := seeder.MaxRawHistoryID(tenantID); mErr == nil {
			return maxID
		}
	}
	recs, err := svc.GetFullHistory(tenantID)
	if err != nil || len(recs) == 0 {
		return 0
	}
	return recs[len(recs)-1].HistoryID
}

func buildChatLineageResponse(store storage.Storage, ag *agent.Agent, sel web.SessionSelector) (web.ChatLineageResponse, error) {
	if ag == nil || ag.MultiSession() == nil {
		return web.ChatLineageResponse{Nodes: []web.LineageNode{}}, nil
	}
	current, family, err := ag.MultiSession().GetLineageChain(sel.Channel, sel.ChatID)
	if err != nil || current.TenantID == 0 {
		return web.ChatLineageResponse{Nodes: []web.LineageNode{}}, err
	}
	rootID := current.LineageRootID
	if rootID == 0 {
		rootID = current.TenantID
	}

	byID := make(map[int64]common.TenantLineage, len(family))
	for _, f := range family {
		byID[f.TenantID] = f
	}

	// Identify rewind_archived rows superseded by an active session currently sitting empty at their exact tip.
	supersededArch := make(map[int64]common.TenantLineage)
	liveMaxRaw := make(map[int64]int64, len(family))
	for _, f := range family {
		if f.Visibility == common.VisibilityNormal || f.Visibility == common.VisibilitySide {
			maxRaw := maxRawHistoryIDForTenant(ag, f.TenantID)
			liveMaxRaw[f.TenantID] = maxRaw
			if maxRaw == 0 && f.ParentTenantID > 0 {
				ownerPrefix := fmt.Sprintf("rewind_%d_", f.TenantID)
				if p, ok := byID[f.ParentTenantID]; ok && p.Visibility == common.VisibilityRewindArchived && strings.HasPrefix(p.ChatID, ownerPrefix) {
					archMax := maxStitchedHistoryIDForTenant(ag, p.TenantID)
					if f.ForkUpToHistoryID >= archMax && archMax > 0 {
						supersededArch[p.TenantID] = f
					}
				}
			}
		}
	}

	resolveDisplayParent := func(f common.TenantLineage) (int64, string, string) {
		pID := f.ParentTenantID
		if pID <= 0 {
			return 0, "", ""
		}
		if rep, ok := supersededArch[pID]; ok {
			pID = rep.TenantID
		}
		if p, ok := byID[pID]; ok {
			if p.Visibility == common.VisibilityRewindArchived && strings.HasPrefix(p.ChatID, "rewind_") {
				var ownerID int64
				if _, sErr := fmt.Sscanf(p.ChatID, "rewind_%d_", &ownerID); sErr == nil && ownerID > 0 {
					if ownerID == f.TenantID {
						return 0, "", ""
					}
					if owner, ok2 := byID[ownerID]; ok2 {
						return owner.TenantID, owner.Channel, owner.ChatID
					}
				}
			}
			if p.TenantID == f.TenantID {
				return 0, "", ""
			}
			return p.TenantID, p.Channel, p.ChatID
		}
		return pID, f.ParentChannel, f.ParentChatID
	}

	toWebNode := func(f common.TenantLineage) web.LineageNode {
		pID, pCh, pCID := resolveDisplayParent(f)
		lbl := resolveNodeDisplayLabel(store, f)
		if f.Visibility == common.VisibilityRewindArchived {
			lbl = strings.TrimSpace(f.Preview)
			if lbl == "" {
				lbl = fmt.Sprintf("Branch #%d", f.TenantID)
			} else if r := []rune(lbl); len(r) > 36 {
				lbl = string(r[:36]) + "…"
			}
		}
		return web.LineageNode{
			TenantID:          f.TenantID,
			Channel:           f.Channel,
			ChatID:            f.ChatID,
			Label:             lbl,
			ParentTenantID:    pID,
			ParentChannel:     pCh,
			ParentChatID:      pCID,
			ForkUpToHistoryID: f.ForkUpToHistoryID,
			ForkTurnID:        f.ForkTurnID,
			ForkKind:          f.ForkKind,
			Visibility:        f.Visibility,
			LineageRootID:     f.LineageRootID,
			LineageDepth:      f.LineageDepth,
			Preview:           f.Preview,
			LastActiveNs:      f.LastActive,
			Running:           ag.IsProcessingByChannel(f.Channel, f.ChatID),
			IsCurrent:         f.TenantID == current.TenantID,
			Deleted:           f.Visibility == common.VisibilityTombstone,
		}
	}

	branchPoints := make(map[uint64]web.TurnBranchPoint)
	ensureBP := func(turnID uint64) web.TurnBranchPoint {
		if bp, ok := branchPoints[turnID]; ok {
			return bp
		}
		return web.TurnBranchPoint{TurnID: turnID}
	}

	var nodes []web.LineageNode
	var sideSessions []web.LineageNode

	rewindOwnerPrefix := fmt.Sprintf("rewind_%d_", current.TenantID)
	var currentArchives []common.TenantLineage

	for _, f := range family {
		if _, hiddenAsDup := supersededArch[f.TenantID]; hiddenAsDup {
			continue
		}
		if f.Visibility == common.VisibilityTombstone {
			// Skip deleted tombstone leaves unless children still depend on them.
			childrenCnt, _ := store.Tenant().(storage.TenantLineageStore).CountLiveChildren(f.TenantID)
			if childrenCnt == 0 {
				continue
			}
		}
		wn := toWebNode(f)
		nodes = append(nodes, wn)

		if f.TenantID != current.TenantID {
			if f.Visibility == common.VisibilitySide {
				if (wn.ParentChannel == sel.Channel && wn.ParentChatID == sel.ChatID) ||
					strings.HasPrefix(f.ParentChatID, rewindOwnerPrefix) {
					sideSessions = append(sideSessions, wn)
				}
			}
			if (f.Visibility == common.VisibilityNormal || f.Visibility == common.VisibilitySide) &&
				(f.ForkKind == common.ForkKindFork || f.ForkKind == common.ForkKindSide) {
				bp := ensureBP(f.ForkTurnID)
				bp.Forks = append(bp.Forks, wn)
				branchPoints[f.ForkTurnID] = bp
			}
		}

		if f.Visibility == common.VisibilityRewindArchived && strings.HasPrefix(f.ChatID, rewindOwnerPrefix) {
			currentArchives = append(currentArchives, f)
		}
	}

	// Build TurnFooter ‹ i/N › rewind siblings anchored cleanly at each branch point.
	if len(currentArchives) > 0 {
		// For legacy root rewind_archived rows with ForkTurnID == 0, infer the split
		// turn from the earliest child branch pointing to them so all siblings stay
		// grouped at the real divergence turn even across branch switches.
		inferredSplitByParent := make(map[int64]uint64)
		for _, f := range family {
			if f.ParentTenantID > 0 && f.ForkTurnID > 0 &&
				(f.ForkKind == common.ForkKindRewind || f.ForkKind == common.ForkKindRewindArchived) {
				if prev, ok := inferredSplitByParent[f.ParentTenantID]; !ok || f.ForkTurnID < prev {
					inferredSplitByParent[f.ParentTenantID] = f.ForkTurnID
				}
			}
		}
		// Group siblings by the branch point where they diverged from current or another branch.
		bySplit := make(map[uint64][]web.RewindSibling)
		for _, a := range currentArchives {
			splitTurn := a.ForkTurnID
			if splitTurn == 0 {
				splitTurn = inferredSplitByParent[a.TenantID]
			}
			if splitTurn == 0 {
				splitTurn = current.ForkTurnID
			}
			prev := strings.TrimSpace(a.Preview)
			if prev == "" {
				prev = fmt.Sprintf("Branch #%d", a.TenantID)
			}
			bySplit[splitTurn] = append(bySplit[splitTurn], web.RewindSibling{
				TenantID: a.TenantID,
				ChatID:   a.ChatID,
				Label:    prev,
				Preview:  prev,
				Active:   false,
			})
		}
		for splitTurn, sibs := range bySplit {
			// Also include the current active session as a selectable option at this split point.
			curPreview := strings.TrimSpace(current.Preview)
			if curPreview == "" {
				curPreview = resolveNodeDisplayLabel(store, current)
			}
			sibs = append(sibs, web.RewindSibling{
				TenantID: current.TenantID,
				ChatID:   current.ChatID,
				Label:    curPreview,
				Preview:  curPreview,
				Active:   true,
			})
			// Order so active stays in deterministic position relative to sibling TenantIDs.
			sort.Slice(sibs, func(i, j int) bool {
				ti := sibs[i].TenantID
				tj := sibs[j].TenantID
				if sibs[i].Active {
					if rep, ok := byID[current.ParentTenantID]; ok && rep.Visibility == common.VisibilityRewindArchived && liveMaxRaw[current.TenantID] == 0 {
						ti = rep.TenantID
					}
				}
				if sibs[j].Active {
					if rep, ok := byID[current.ParentTenantID]; ok && rep.Visibility == common.VisibilityRewindArchived && liveMaxRaw[current.TenantID] == 0 {
						tj = rep.TenantID
					}
				}
				return ti < tj
			})
			bp := ensureBP(splitTurn)
			bp.RewindSiblings = sibs
			branchPoints[splitTurn] = bp
		}
	}

	curNode := toWebNode(current)
	_, _, pLbl := resolveVisibleParentForLineage(store, current, family)

	return web.ChatLineageResponse{
		RootID:       rootID,
		Current:      &curNode,
		ParentLabel:  pLbl,
		Nodes:        nodes,
		SideSessions: sideSessions,
		BranchPoints: branchPoints,
	}, nil
}
