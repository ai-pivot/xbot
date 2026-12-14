package serverapp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"xbot/internal/sessionaddr"

	"xbot/agent"
	"xbot/llm"
	"xbot/protocol"

	"github.com/google/uuid"

	"xbot/channel"
	cli "xbot/channel/cli"
	"xbot/channel/feishu"
	"xbot/channel/web"
	"xbot/config"
	log "xbot/logger"
	xbotmemory "xbot/memory/xbot"
	"xbot/push"
	"xbot/session"
	"xbot/storage"
	"xbot/storage/common"
	"xbot/tools"
)

// newGroupUUID 生成群组 id 的随机部分（grp_<12 hex>）。
// groupMessageStore 是本分支新增的「群组消息信封」能力（主库 v74 / 会话库 v5）。
//
// master #444 把会话存储抽象成 storage.SessionStore，但该接口没有群组消息方法
// （PG 后端未实现该特性 ⇒ **未覆盖项**）。这里按能力取用，拿不到就明确报错，
// 绝不静默降级 —— 静默降级会让群发写进不存在的表，消息凭空蒸发。
type groupMessageStore interface {
	AppendGroupMessage(tenantID int64, msg llm.ChatMessage, env common.GroupMessageEnvelope) (int64, error)
	ListGroupMessages(tenantID int64, groupID string, beforeID int64, limit int) ([]common.GroupMessageRow, bool, int64, error)
}

// groupMessagesOf 取出群组消息能力；后端不支持时返回可读错误。
func groupMessagesOf(sess *session.TenantSession) (groupMessageStore, error) {
	gm, ok := sess.SessionService().(groupMessageStore)
	if !ok {
		return nil, fmt.Errorf("group messages are not supported by this storage backend")
	}
	return gm, nil
}

func newGroupUUID() string { return uuid.NewString() }

// runnerCallbacks builds the shared Runner callback closures.
// Used by both WebCallbacks and SettingsCallbacks to avoid duplication.
func runnerCallbacks(cfg *config.Config) channel.RunnerCallbacks {
	return channel.RunnerCallbacks{
		RunnerList: func() ([]tools.RunnerInfo, error) {
			return tools.ListAllRunners()
		},
		RunnerCreate: func(name, mode, dockerImage, workspace string, llm tools.RunnerLLMSettings) (string, error) {
			db := tools.GetRunnerTokenDB()
			if db == nil {
				return "", fmt.Errorf("runner management not configured")
			}
			// Make sure the WebSocket listener is up before the machine dials in.
			if router, ok := tools.GetSandbox().(*tools.SandboxRouter); ok {
				router.EnsureRemote()
			}
			token, err := tools.NewRunnerStore(db).Create(name, mode, dockerImage, workspace, llm)
			if err != nil {
				return "", err
			}
			// ⛔ 端点自检（2026-09-18 用户实机事故根因类别）：**宣告给 runner 的端口**必须与
			// runner 端点**真实绑定**的端口一致。漂移时（如 public_url 指向 web 端口 16000，
			// 而协议端点在 8080）runner 会打到别的监听上 —— 例如网页 `/ws` 直接 401 ⇒
			// 日志里只有 `websocket: bad handshake` 无限重连，**过去没有任何一处报错**。
			if router, ok := tools.GetSandbox().(*tools.SandboxRouter); ok {
				if rs := router.Remote(); rs != nil {
					if warn := cfg.RunnerEndpointDrift(rs.BoundAddr()); warn != "" {
						log.WithFields(log.Fields{
							"runner":     name,
							"advertised": cfg.PublicWSAddr(),
							"bound":      rs.BoundAddr(),
						}).Error("RUNNER_ENDPOINT_DRIFT: " + warn)
					}
				}
			}
			return buildRunnerConnectCmd(cfg, name, token, mode, dockerImage, workspace, llm), nil
		},
		RunnerDelete: func(name string) error {
			db := tools.GetRunnerTokenDB()
			if db == nil {
				return fmt.Errorf("runner management not configured")
			}
			if router, ok := tools.GetSandbox().(*tools.SandboxRouter); ok {
				router.DisconnectRunner(name)
			}
			return tools.NewRunnerStore(db).Delete(name)
		},
		RunnerRename: func(oldName, newName string) error {
			db := tools.GetRunnerTokenDB()
			if db == nil {
				return fmt.Errorf("runner management not configured")
			}
			return tools.NewRunnerStore(db).Rename(oldName, newName)
		},
		RunnerConnectCmd: func(name string) (string, error) {
			db := tools.GetRunnerTokenDB()
			if db == nil {
				return "", fmt.Errorf("runner management not configured")
			}
			store := tools.NewRunnerStore(db)
			info, err := store.Get(name)
			if err != nil {
				return "", err
			}
			token, err := store.Token(name)
			if err != nil {
				return "", err
			}
			return buildRunnerConnectCmd(cfg, name, token, info.Mode, info.DockerImage, info.Workspace, info.LLMSettings()), nil
		},
		RunnerSessionGet: func(channelName, chatID string) (string, bool) {
			router, ok := tools.GetSandbox().(*tools.SandboxRouter)
			if !ok || router == nil || chatID == "" {
				return "", false
			}
			name := router.GetSessionRunner(sessionaddr.Key(channelName, chatID))
			return name, name != "" && router.IsRunnerOnline(name)
		},
		RunnerSessionSet: func(channelName, chatID, name string) error {
			router, ok := tools.GetSandbox().(*tools.SandboxRouter)
			if !ok || router == nil {
				return fmt.Errorf("remote runner support is not available")
			}
			if chatID == "" {
				return fmt.Errorf("chat_id is required")
			}
			return router.SetSessionRunner(sessionaddr.Key(channelName, chatID), name)
		},
	}
}

// llmCallbacks builds the shared LLM callback closures.
// canonicalModelEntries returns model entries for the single operator.
// After the multi-user removal there is exactly one operator identity
// (user_id=1): subscriptions/settings are global, queried by the operator
// sender dimension directly.
func canonicalModelEntries(ag *agent.Agent, senderID string) []protocol.ModelEntry {
	return ag.LLMFactory().ListAllModelEntriesForUser(senderID)
}

func llmCallbacks(ag *agent.Agent) channel.LLMCallbacks {
	return channel.LLMCallbacks{
		LLMList: func(senderID string) ([]protocol.ModelEntry, protocol.ModelEntry) {
			entries := canonicalModelEntries(ag, senderID)
			sub, model, err := ag.LLMFactory().ResolveActiveSubModel(senderID, "", "")
			if err != nil || sub == nil {
				return entries, protocol.ModelEntry{Model: model}
			}
			return entries, protocol.ModelEntry{SubID: sub.ID, SubName: sub.Name, Model: model}
		},
		LLMSet: func(senderID, subID, model string) error {
			return ag.SetUserModel(senderID, subID, model)
		},
		// MaxContext / MaxOutputTokens: when (subID, model) are provided
		// (feishu model tab passes them from the model selector), write
		// per-(subID, model) config directly. Empty pair (web, legacy)
		// falls back to session-level resolution.
		LLMGetMaxContext: func(senderID, subID, model string) int {
			if subID != "" && model != "" {
				return ag.GetUserMaxContextForSubModel(senderID, subID, model)
			}
			return ag.GetUserMaxContext(senderID, "", "")
		},
		LLMSetMaxContext: func(senderID, subID, model string, maxContext int) error {
			if subID != "" && model != "" {
				return ag.SetUserMaxContextForSubModel(senderID, subID, model, maxContext)
			}
			return ag.SetUserMaxContext(senderID, "", "", maxContext)
		},
		LLMGetMaxOutputTokens: func(senderID, subID, model string) int {
			if subID != "" && model != "" {
				return ag.GetUserMaxOutputTokensForSubModel(senderID, subID, model)
			}
			return ag.GetUserMaxOutputTokens(senderID, "", "")
		},
		LLMSetMaxOutputTokens: func(senderID, subID, model string, maxTokens int) error {
			if subID != "" && model != "" {
				return ag.SetUserMaxOutputTokensForSubModel(senderID, subID, model, maxTokens)
			}
			return ag.SetUserMaxOutputTokens(senderID, "", "", maxTokens)
		},
		LLMGetThinkingMode: func(senderID string) string {
			return ag.GetUserThinkingMode(senderID)
		},
		LLMSetThinkingMode: func(senderID string, mode string) error {
			return ag.SetUserThinkingMode(senderID, mode)
		},
	}
}

type structuredBroadcaster interface {
	BroadcastStructured(channel, chatID string, msg *protocol.StructuredMessage)
	BroadcastStructuredDeleted(channel, chatID string, ids []int64)
}

// buildWebCallbacks creates WebCallbacks using shared callback builders.
func buildWebCallbacks(cfg *config.Config, ag *agent.Agent, pushSvc *push.Service) web.WebCallbacks {
	return buildWebCallbacksWithWeb(cfg, ag, pushSvc, nil)
}

// buildWebCallbacksWithWeb creates WebCallbacks wired with optional real-time WebChannel broadcaster.
func buildWebCallbacksWithWeb(cfg *config.Config, ag *agent.Agent, pushSvc *push.Service, broadcaster structuredBroadcaster) web.WebCallbacks {
	rc := runnerCallbacks(cfg)
	llmc := llmCallbacks(ag)

	// Backend-agnostic storage handle — chat CRUD, cron and session discovery
	// go through it, so the same callbacks serve SQLite and PG.
	store := ag.MultiSession().Store()

	// Raw SQLite connection for the complex, SQLite-only session-browsing
	// queries (listTenantsByChannel / listCLIChatSessions / listDistinctChannels).
	// nil on PG — those cross-channel browse callbacks then report no sessions.
	// The web-channel primary path (its own chat list) uses store.Tenant() above.
	var webSQL *sql.DB
	if ms := ag.MultiSession(); ms != nil && ms.DB() != nil {
		webSQL = ms.DB().Conn()
	}

	callbacks := web.WebCallbacks{
		// Runner callbacks
		RunnerList:       rc.RunnerList,
		RunnerCreate:     rc.RunnerCreate,
		RunnerDelete:     rc.RunnerDelete,
		RunnerRename:     rc.RunnerRename,
		RunnerConnectCmd: rc.RunnerConnectCmd,
		RunnerSessionGet: rc.RunnerSessionGet,
		RunnerSessionSet: rc.RunnerSessionSet,

		// LLM callbacks (Web channel exposes only basic model/max-context via HTTP API;
		// ThinkingMode/MaxOutputTokens/PersonalConcurrency are CLI-only via RPC.)
		LLMList:          llmc.LLMList,
		LLMSet:           llmc.LLMSet,
		LLMGetMaxContext: llmc.LLMGetMaxContext,
		LLMSetMaxContext: llmc.LLMSetMaxContext,

		// SandboxWriteFile — Web-specific
		SandboxWriteFile: func(senderID string, sandboxRelPath string, data []byte, perm os.FileMode) (string, error) {
			sandbox := tools.GetSandbox()
			if sandbox == nil {
				return "", fmt.Errorf("no sandbox available")
			}
			resolver, ok := sandbox.(tools.SandboxResolver)
			if !ok {
				return "", fmt.Errorf("sandbox does not support per-user resolution")
			}
			userSbx := resolver.SandboxForSession(senderID)
			if userSbx == nil || userSbx.Name() == "none" {
				return "", fmt.Errorf("no sandbox available for user %s", senderID)
			}
			ws := userSbx.Workspace(senderID)
			absPath := filepath.Join(ws, sandboxRelPath)
			dir := filepath.Dir(absPath)
			if err := userSbx.MkdirAll(context.Background(), dir, 0755, senderID); err != nil {
				log.WithError(err).Warn("Failed to create directory in sandbox")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := userSbx.WriteFile(ctx, absPath, data, perm, senderID); err != nil {
				return "", err
			}
			return ws, nil
		},
	}

	// Wire shared artifacts (generic, plugin-facing share capability). The host
	// stays content-agnostic: it stores content_type + an opaque payload and
	// never branches on what a plugin shares. Routed through the storage layer
	// so the same wiring serves SQLite and PG.
	if store != nil {
		shareStore := store.Config()
		callbacks.ShareCreate = func(createdBy int, pluginID, contentType, payload, title, expiresAt string) (*protocol.SharedArtifact, error) {
			a := &common.SharedArtifact{
				PluginID:    pluginID,
				ContentType: contentType,
				Payload:     payload,
				Title:       title,
				CreatedBy:   int64(createdBy),
				ExpiresAt:   expiresAt,
			}
			if err := shareStore.CreateSharedArtifact(a); err != nil {
				return nil, err
			}
			return shareToProtocol(a), nil
		}
		callbacks.ShareGet = func(token string) (*protocol.SharedArtifact, error) {
			a, err := shareStore.GetSharedArtifact(token)
			if err != nil {
				return nil, err
			}
			return shareToProtocol(a), nil
		}
		callbacks.ShareRevoke = func(createdBy int, token string) error {
			return shareStore.RevokeSharedArtifact(token, int64(createdBy))
		}
		callbacks.ShareList = func(createdBy int) ([]protocol.SharedArtifact, error) {
			items, err := shareStore.ListSharedArtifactsByCreator(int64(createdBy))
			if err != nil {
				return nil, err
			}
			out := make([]protocol.SharedArtifact, 0, len(items))
			for i := range items {
				out = append(out, *shareToProtocol(&items[i]))
			}
			return out, nil
		}
	}

	// ─── Agent 通信指挥室（群组可视化）────────────────────────────────────
	// 群元数据在主库两张小表；消息仍读调用者自己的会话库（不跨库聚合）。
	if store != nil && store.Groups() != nil {
		groupSvc := store.Groups()
		callbacks.GroupList = func(memberAddr string) ([]protocol.Group, error) {
			rows, err := groupSvc.ListGroupsFor(context.Background(), memberAddr)
			if err != nil {
				return nil, err
			}
			out := make([]protocol.Group, 0, len(rows))
			for _, g := range rows {
				out = append(out, protocol.Group{
					ID: g.ID, Name: g.Name, Owner: g.Owner,
					CreatedAt: g.CreatedAt, MemberCount: g.MemberCount,
				})
			}
			return out, nil
		}
		callbacks.GroupMembers = func(memberAddr, groupID string) ([]protocol.GroupMember, error) {
			if ok, err := groupSvc.IsAliveMember(context.Background(), groupID, memberAddr); err != nil {
				return nil, err
			} else if !ok {
				return nil, common.ErrNotGroupMember
			}
			rows, err := groupSvc.ListMembers(context.Background(), groupID)
			if err != nil {
				return nil, err
			}
			out := make([]protocol.GroupMember, 0, len(rows))
			for _, m := range rows {
				out = append(out, protocol.GroupMember{
					GroupID: m.GroupID, MemberAddr: m.MemberAddr, Status: m.Status,
					JoinedAt: m.JoinedAt, Name: m.Name, Role: m.Role, Instance: m.Instance,
				})
			}
			return out, nil
		}
		callbacks.GroupMessages = func(memberAddr, groupID, channelName, chatID string, cursor int64, limit int) ([]protocol.GroupMessage, int64, bool, error) {
			if ok, err := groupSvc.IsAliveMember(context.Background(), groupID, memberAddr); err != nil {
				return nil, 0, false, err
			} else if !ok {
				return nil, 0, false, common.ErrNotGroupMember
			}
			if channelName == "" || chatID == "" {
				return nil, 0, false, fmt.Errorf("session selector is required")
			}
			sess, err := ag.MultiSession().GetOrCreateSession(channelName, chatID)
			if err != nil {
				return nil, 0, false, err
			}
			gm, gerr := groupMessagesOf(sess)
			if gerr != nil {
				return nil, 0, false, gerr
			}
			rows, hasMore, next, err := gm.ListGroupMessages(sess.TenantID(), groupID, cursor, limit)
			if err != nil {
				return nil, 0, false, err
			}
			out := make([]protocol.GroupMessage, 0, len(rows))
			for _, r := range rows {
				out = append(out, protocol.GroupMessage{
					ID: r.ID, GroupID: r.GroupID, Kind: r.Kind, CorrelationID: r.CorrelationID,
					SenderType: r.SenderType, SenderID: r.SenderID, SenderName: r.SenderName,
					Role: r.Role, Content: r.Content, To: r.To, Payload: r.Payload, CreatedAt: r.CreatedAt,
				})
			}
			return out, next, hasMore, nil
		}
		callbacks.GroupCreate = func(memberAddr, name string, members []string) (*protocol.Group, error) {
			id := "grp_" + strings.ReplaceAll(newGroupUUID(), "-", "")[:12]
			g, err := groupSvc.CreateGroup(context.Background(), id, name, memberAddr, members)
			if err != nil {
				return nil, err
			}
			return &protocol.Group{ID: g.ID, Name: g.Name, Owner: g.Owner, CreatedAt: g.CreatedAt, MemberCount: g.MemberCount}, nil
		}
		callbacks.GroupAddMember = func(memberAddr, groupID, addr string) (*protocol.GroupMember, error) {
			if ok, err := groupSvc.IsAliveMember(context.Background(), groupID, memberAddr); err != nil {
				return nil, err
			} else if !ok {
				return nil, common.ErrNotGroupMember
			}
			m, err := groupSvc.AddMember(context.Background(), groupID, addr)
			if err != nil {
				return nil, err
			}
			return &protocol.GroupMember{
				GroupID: m.GroupID, MemberAddr: m.MemberAddr, Status: m.Status,
				JoinedAt: m.JoinedAt, Name: m.Name, Role: m.Role, Instance: m.Instance,
			}, nil
		}
		callbacks.GroupAppendMessage = func(memberAddr, groupID, channelName, chatID string, input protocol.GroupMessageInput) (*protocol.GroupMessage, error) {
			if ok, err := groupSvc.IsAliveMember(context.Background(), groupID, memberAddr); err != nil {
				return nil, err
			} else if !ok {
				return nil, common.ErrNotGroupMember
			}
			if channelName == "" || chatID == "" {
				return nil, fmt.Errorf("session selector is required")
			}
			sess, err := ag.MultiSession().GetOrCreateSession(channelName, chatID)
			if err != nil {
				return nil, err
			}
			role := "assistant"
			if input.SenderType == "user" {
				role = "user"
			}
			now := time.Now()
			env := common.GroupMessageEnvelope{
				GroupID: groupID, Kind: input.Kind, CorrelationID: input.CorrelationID,
				To: input.To, Payload: input.Payload,
				SenderType: input.SenderType, SenderID: input.SenderID, SenderName: input.SenderName,
			}
			gm, gerr := groupMessagesOf(sess)
			if gerr != nil {
				return nil, gerr
			}
			id, err := gm.AppendGroupMessage(sess.TenantID(), llm.ChatMessage{
				Role: role, Content: input.Content, SenderType: input.SenderType,
				SenderID: input.SenderID, SenderName: input.SenderName, Timestamp: now,
			}, env)
			if err != nil {
				return nil, err
			}
			return &protocol.GroupMessage{
				ID: id, GroupID: groupID, Kind: input.Kind, CorrelationID: input.CorrelationID,
				SenderType: input.SenderType, SenderID: input.SenderID, SenderName: input.SenderName,
				Role: role, Content: input.Content, To: input.To, Payload: input.Payload,
				CreatedAt: now.UTC().Format(time.RFC3339),
			}, nil
		}
	}

	// Wire GetActiveProgress
	// 折叠视图（2026-09-30 收尾）：本回调的**全部消费方都是 Web SSE/WS 推送**（web_sse.go:266
	// SSE fallback 发布 / :756 心跳快照入 ring（断线重连重放）/ web.go:1477 重连 replay 补发）——
	// FetchAll 全量快照会把 busy 大 turn 的全部已完成迭代（1,661 迭代 ≈ MB 级）经 SSE 推给
	// 浏览器。改走 GetActiveProgressFolded：尾部 HistoryRegionWindow 个展示区域 + tools_folded
	// 轻字段 + iteration_regions_before 声明（前端消费链已闭环：normalize → snapshotToLive →
	// live/frozen 行顶「更早区域」分隔条）。CLI 零影响：CLI 走 RPC get_active_progress
	// （rpc_table.go:1662 直接调 Ag.GetActiveProgress 原方法，不经此回调）。
	callbacks.GetActiveProgress = func(channel, chatID string) *protocol.ProgressEvent {
		return ag.GetActiveProgressFolded(channel, chatID, protocol.FetchAll()) // -1 = include iteration 0
	}
	// Blocking cancel (2026-10-22): POST /api/cancel must not answer "cancelled"
	// while the turn is still running a tool — it waits on this channel.
	callbacks.ActiveRunDone = ag.ActiveRunDone
	// 状态机权威读取（STATE-MODEL §2.4/§3.5）：按对象拉权威，替代帧重放。
	// 三个端点共用同一批只读访问器；属主校验在 web 层（resolveAPISession）。
	callbacks.IterationBlock = func(channel, chatID string, turnID uint64, iteration int) (*protocol.IterationBlock, error) {
		return ag.IterationBlock(channel, chatID, turnID, iteration)
	}
	callbacks.TurnSnapshot = func(channel, chatID string, turnID uint64) (*protocol.TurnSnapshot, error) {
		return ag.TurnSnapshot(channel, chatID, turnID)
	}
	callbacks.SessionState = func(channel, chatID string) (*protocol.SessionStateSnapshot, error) {
		return ag.SessionState(channel, chatID)
	}
	callbacks.GetPendingAskUser = func(channel, chatID string) *protocol.ProgressEvent {
		return ag.GetPendingAskUser(channel, chatID)
	}
	callbacks.WithPendingAskUser = ag.WithPendingAskUser
	// Session-scope callbacks below (HistorySnapshot/RewindHistory/GetCWD/
	// GetTodos/SetCWD) are gated at the web layer: every REST entry
	// (handleHistory/handleHistoryRewind/handleSessionStatus) routes through
	// resolveAPISession → canAccessSession (user_chats/tenant ownership + admin
	// exemption) before invoking the callback — single point of defense,
	// verified 2026-08 Loop 3. BackgroundTasks additionally re-checks
	// ownership here because its output (bg task shell output) is extra
	// sensitive and the selector must not be trusted on any path.
	callbacks.HistorySnapshot = func(senderID string, sel web.SessionSelector, limit int, beforeID int64) (web.HistorySnapshot, error) {
		if ag.MultiSession() == nil {
			return web.HistorySnapshot{}, fmt.Errorf("multi-session not available")
		}
		// NOTE: reading history MUST NOT touch the tenant. This used to call
		// TouchTenantID here, which meant that merely opening/refreshing the web
		// UI re-stamped last_active_at for every session it loaded — after a
		// laptop slept overnight, every one of yesterday's sessions showed up as
		// "active today" in the sidebar (TODAY/YESTERDAY grouping is derived
		// from last_active_at). last_active_at is now bumped only by real user
		// activity (a user message reaching processMessage), see the eager-save
		// in agent.processMessage.
		sess, err := ag.MultiSession().GetOrCreateSession(sel.Channel, sel.ChatID)
		if err != nil {
			return web.HistorySnapshot{}, err
		}
		// Paginated history: GetHistoryBeforeForDisplay returns up to `limit`
		// messages (including pre-compression) before beforeID, plus the
		// total display message count. Unlike GetHistoryBefore (which uses
		// Replay() and hides pre-compression messages), this shows the full
		// append-only history from session_messages.
		msgs, total, err := sess.GetHistoryBeforeForDisplay(beforeID, limit)
		if err != nil {
			return web.HistorySnapshot{}, err
		}
		// Determine has_more: total is the count of messages before beforeID
		// (after ReplayForDisplay filtering). hasMore converges to false at
		// the earliest page when all remaining messages fit in one page.
		hasMore := false
		oldestID := int64(0)
		if len(msgs) > 0 {
			oldestID = msgs[0].ID
			if total > len(msgs) {
				hasMore = true
			}
		}
		// Only include active_progress on initial load (beforeID == 0).
		// On scroll-up load (beforeID > 0), skip it — the live progress
		// hasn't changed and we don't want to re-trigger progress restoration.
		var progress *protocol.ProgressEvent
		if beforeID == 0 {
			progress = ag.GetActiveProgressFolded(sel.Channel, sel.ChatID, protocol.FetchAll())
			// Keep the done event even with an empty Todos list. The frontend
			// hydrates from active_progress to restore todos on refresh;
			// dropping `done + todos:[]` made the client unable to learn that
			// the server cleared its todos, so stale items survived reloads.
		}
		// v55: load structured iteration_history by turn_id.
		// Each turn's iterations are spread across multiple messages (one per
		// intermediate assistant + one final). Querying by turn_id merges them
		// into a complete list. Falls back to Detail JSON when no structured
		// data exists (old data pre-v55).
		var turnIterMap map[uint64][]common.IterationRecord
		tenantID := sess.TenantID()
		if tenantID > 0 {
			// Collect unique turn_ids
			turnSet := make(map[uint64]bool)
			for _, m := range msgs {
				if m.Role == "assistant" && m.TurnID > 0 {
					turnSet[m.TurnID] = true
				}
			}
			if len(turnSet) > 0 {
				// v71（每会话一个 DB）：iteration_history 在会话库 —— 经
				// TenantSession.SessionService()（绑定会话库）查询，绝不再
				// NewSessionService(主库)（那会读主库的旧数据）。
				svc := sess.SessionService()
				// 批量查询所有 turn 的 iteration_history —— 一次 IN 查询替代
				// 循环单查（每 turn 一次 DB 查询是 history 接口慢的主要根源：
				// 100 条消息可能 10-30 个 turn → 10-30 次 SQLite 查询）。
				turnIDs := make([]uint64, 0, len(turnSet))
				for turnID := range turnSet {
					turnIDs = append(turnIDs, turnID)
				}
				batch, _ := svc.GetIterationHistoryByTurns(tenantID, turnIDs)
				if len(batch) > 0 {
					turnIterMap = make(map[uint64][]common.IterationRecord, len(batch))
					for turnID, recs := range batch {
						if len(recs) > 0 {
							turnIterMap[turnID] = recs
						}
					}
				}
			}
		}
		snap := web.HistorySnapshot{
			// REST 历史走**折叠视图**（区域窗口 + 工具轻字段化，方案 §3.2/§3.3）：
			// 每个 turn 只下发尾部 HistoryRegionWindow 个区域 + RegionsBefore 声明，
			// 详情经 /api/iteration_detail 按需取回。CLI/RPC（get_history）仍走
			// ConvertMessagesToHistoryWithIterations（foldView=false，零变化）。
			Messages:       channel.ConvertMessagesToHistoryWithIterationsView(msgs, turnIterMap, true),
			Processing:     ag.IsProcessingByChannel(sel.Channel, sel.ChatID),
			ActiveProgress: progress,
			ChatID:         sel.ChatID,
			Channel:        sel.Channel,
			HasMore:        hasMore,
			OldestID:       oldestID,
		}
		if ag.MultiSession() != nil {
			if lin, fam, lErr := ag.MultiSession().GetLineageChain(sel.Channel, sel.ChatID); lErr == nil && lin.TenantID > 0 {
				snap.ForkUpToHistoryID = lin.ForkUpToHistoryID
				snap.ForkTurnID = lin.ForkTurnID
				snap.ForkKind = lin.ForkKind
				snap.Visibility = lin.Visibility
				pCh, pCID, pLabel := resolveVisibleParentForLineage(store, lin, fam)
				snap.ParentChannel = pCh
				snap.ParentChatID = pCID
				snap.ParentLabel = pLabel
			}
		}
		return snap, nil
	}
	// Read-only timeline snapshot for a specific lineage family tenant (e.g. a rewind_archived branch
	// opened in a right split pane for side-by-side comparison without creating a sidebar session).
	callbacks.HistorySnapshotForTenant = func(_ string, sel web.SessionSelector, snapshotTenantID int64, limit int, beforeID int64) (web.HistorySnapshot, error) {
		if ag.MultiSession() == nil {
			return web.HistorySnapshot{}, fmt.Errorf("multi-session not available")
		}
		curLin, family, err := ag.MultiSession().GetLineageChain(sel.Channel, sel.ChatID)
		if err != nil || curLin.TenantID == 0 {
			return web.HistorySnapshot{}, fmt.Errorf("session %s:%s not found", sel.Channel, sel.ChatID)
		}
		var targetLin common.TenantLineage
		found := false
		for _, f := range family {
			if f.TenantID == snapshotTenantID {
				targetLin = f
				found = true
				break
			}
		}
		if !found {
			return web.HistorySnapshot{}, fmt.Errorf("snapshot branch %d does not belong to session lineage", snapshotTenantID)
		}
		svc, err := ag.MultiSession().SessionServiceFor(snapshotTenantID)
		if err != nil {
			return web.HistorySnapshot{}, err
		}
		msgs, total, err := svc.GetHistoryBeforeForDisplay(snapshotTenantID, beforeID, limit)
		if err != nil {
			return web.HistorySnapshot{}, err
		}
		hasMore := false
		oldestID := int64(0)
		if len(msgs) > 0 {
			oldestID = msgs[0].ID
			if total > len(msgs) {
				hasMore = true
			}
		}
		var turnIterMap map[uint64][]common.IterationRecord
		turnSet := make(map[uint64]bool)
		for _, m := range msgs {
			if m.Role == "assistant" && m.TurnID > 0 {
				turnSet[m.TurnID] = true
			}
		}
		if len(turnSet) > 0 {
			turnIDs := make([]uint64, 0, len(turnSet))
			for turnID := range turnSet {
				turnIDs = append(turnIDs, turnID)
			}
			batch, _ := svc.GetIterationHistoryByTurns(snapshotTenantID, turnIDs)
			if len(batch) > 0 {
				turnIterMap = make(map[uint64][]common.IterationRecord, len(batch))
				for turnID, recs := range batch {
					if len(recs) > 0 {
						turnIterMap[turnID] = recs
					}
				}
			}
		}
		return web.HistorySnapshot{
			Messages:          channel.ConvertMessagesToHistoryWithIterationsView(msgs, turnIterMap, true),
			Processing:        false,
			ActiveProgress:    nil,
			ChatID:            sel.ChatID,
			Channel:           sel.Channel,
			HasMore:           hasMore,
			OldestID:          oldestID,
			ForkUpToHistoryID: targetLin.ForkUpToHistoryID,
			ForkTurnID:        targetLin.ForkTurnID,
			ForkKind:          targetLin.ForkKind,
			Visibility:        targetLin.Visibility,
		}, nil
	}
	// POST /api/regions —— 内层区域分页取回（方案 §3.2 D2）：返回 `iteration < beforeIter`
	// 的记录中**尾部 regionLimit 个展示区域**组成的段（区域原子 ⇒ 段边界永不对齐到
	// 工具组中间），以及段外更早的区域数（0 = 已经到该 turn 头部）。
	//
	// 属主校验与 HistorySnapshot 同款：REST 入口已过 resolveAPISession → canAccessSession；
	// 这里只做会话解析 + **会话库收口**（TenantSession.SessionService()，绝不用
	// NewSessionService(主库) —— 那会读到主库的旧数据）。READ 路径不 touch tenant
	// （与 HistorySnapshot 同一纪律：读不能改 last_active_at）。
	callbacks.HistoryRegions = func(senderID string, sel web.SessionSelector, turnID uint64, beforeIter, regionLimit int) ([]protocol.HistoryIteration, int, error) {
		if ag.MultiSession() == nil {
			return nil, 0, fmt.Errorf("multi-session not available")
		}
		sess, err := ag.MultiSession().GetOrCreateSession(sel.Channel, sel.ChatID)
		if err != nil {
			return nil, 0, err
		}
		tenantID := sess.TenantID()
		if tenantID <= 0 {
			return nil, 0, nil
		}
		// 后端无关：会话数据一律经 SessionStore（SQLite 会话库 / PG 共享连接）。
		svc, err := ag.MultiSession().SessionServiceFor(tenantID)
		if err != nil {
			return nil, 0, err
		}
		recs, err := svc.GetIterationHistoryBeforeRange(tenantID, turnID, beforeIter)
		if err != nil {
			return nil, 0, err
		}
		// 旧数据修复（2026-09-30 事故）：注入型工具对合并回段内迭代记录 —— 与
		// 主历史快照（View 路径）同一锚定/去重实现，段边界与 pill 渲染两侧一致。
		recs, err = legacySyntheticPairRepair(svc, tenantID, turnID, recs)
		if err != nil {
			return nil, 0, err
		}
		iterations, regionsBefore := historyRegionSegment(recs, regionLimit)
		return iterations, regionsBefore, nil
	}
	// POST /api/iteration_detail —— 折叠视图的按需详情（方案 §3.3 D3）：一条迭代的
	// **完整**工具详情（不折叠）。未命中返回 (zero, false, nil) —— 「不存在」是正常
	// 业务结果，handler 据此 404（与属主校验失败同状态码，防探测）。
	callbacks.IterationDetail = func(senderID string, sel web.SessionSelector, turnID uint64, iteration int) (protocol.HistoryIteration, bool, error) {
		if ag.MultiSession() == nil {
			return protocol.HistoryIteration{}, false, fmt.Errorf("multi-session not available")
		}
		sess, err := ag.MultiSession().GetOrCreateSession(sel.Channel, sel.ChatID)
		if err != nil {
			return protocol.HistoryIteration{}, false, err
		}
		tenantID := sess.TenantID()
		if tenantID <= 0 {
			return protocol.HistoryIteration{}, false, nil
		}
		// 后端无关：会话数据一律经 SessionStore（SQLite 会话库 / PG 共享连接）。
		svc, err := ag.MultiSession().SessionServiceFor(tenantID)
		if err != nil {
			return protocol.HistoryIteration{}, false, err
		}
		rec, found, err := svc.GetIterationHistoryByNumber(tenantID, turnID, iteration)
		if err != nil || !found {
			return protocol.HistoryIteration{}, false, err
		}
		// 旧数据修复（2026-09-30 事故）：锚定到该迭代的注入型工具对补进详情
		//（新数据由 Fix A 持久化，去重短路）。foldTools=false ⇒ 完整字段（这是
		//「完整覆盖轻字段」的唯一来源）。
		recs, err := legacySyntheticPairRepair(svc, tenantID, turnID, []common.IterationRecord{rec})
		if err != nil {
			return protocol.HistoryIteration{}, false, err
		}
		return channel.MapIterationRecord(recs[0], false), true, nil
	}
	callbacks.HistoryOutline = func(senderID string, sel web.SessionSelector, beforeID int64, limit int) ([]protocol.HistoryTurnOutline, int, bool, error) {
		if ag.MultiSession() == nil {
			return nil, 0, false, fmt.Errorf("multi-session not available")
		}
		sess, err := ag.MultiSession().GetOrCreateSession(sel.Channel, sel.ChatID)
		if err != nil {
			return nil, 0, false, err
		}
		tenantID := sess.TenantID()
		if tenantID <= 0 {
			return nil, 0, false, nil
		}
		svc, err := ag.MultiSession().SessionServiceFor(tenantID)
		if err != nil {
			return nil, 0, false, err
		}
		type turnOutlinePagedReader interface {
			GetTurnOutlineBefore(tenantID int64, beforeID int64, limit int) ([]common.TurnOutlineEntry, int, bool, error)
		}
		reader, ok := svc.(turnOutlinePagedReader)
		if !ok {
			return nil, 0, false, nil
		}
		entries, total, hasMore, err := reader.GetTurnOutlineBefore(tenantID, beforeID, limit)
		if err != nil {
			return nil, 0, false, err
		}
		out := make([]protocol.HistoryTurnOutline, len(entries))
		for i, e := range entries {
			out[i] = protocol.HistoryTurnOutline{
				Seq:           e.Seq,
				TurnID:        e.TurnID,
				DBID:          e.DBID,
				UserText:      e.UserText,
				AssistantText: e.AssistantText,
				Timestamp:     e.Timestamp,
			}
		}
		return out, total, hasMore, nil
	}
	callbacks.HistoryAround = func(senderID string, sel web.SessionSelector, limit int, aroundID int64, aroundTurnID uint64) (web.HistorySnapshot, error) {
		if ag.MultiSession() == nil {
			return web.HistorySnapshot{}, fmt.Errorf("multi-session not available")
		}
		sess, err := ag.MultiSession().GetOrCreateSession(sel.Channel, sel.ChatID)
		if err != nil {
			return web.HistorySnapshot{}, err
		}
		tenantID := sess.TenantID()
		var beforeID int64
		var hasNewer bool
		if tenantID > 0 {
			if svc, sErr := ag.MultiSession().SessionServiceFor(tenantID); sErr == nil {
				type windowBoundResolver interface {
					ResolveDisplayWindowBoundAfter(tenantID int64, targetDBID int64, targetTurnID uint64, afterCount int) (int64, bool, error)
				}
				if resolver, ok := svc.(windowBoundResolver); ok {
					afterCount := limit / 2
					if afterCount < 10 {
						afterCount = 10
					}
					if b, hn, rErr := resolver.ResolveDisplayWindowBoundAfter(tenantID, aroundID, aroundTurnID, afterCount); rErr == nil {
						beforeID = b
						hasNewer = hn
					}
				}
			}
		}
		snap, err := callbacks.HistorySnapshot(senderID, sel, limit, beforeID)
		if err != nil {
			return web.HistorySnapshot{}, err
		}
		snap.HasNewer = hasNewer
		return snap, nil
	}
	callbacks.HistoryAfter = func(senderID string, sel web.SessionSelector, limit int, afterID int64) (web.HistorySnapshot, error) {
		if ag.MultiSession() == nil {
			return web.HistorySnapshot{}, fmt.Errorf("multi-session not available")
		}
		sess, err := ag.MultiSession().GetOrCreateSession(sel.Channel, sel.ChatID)
		if err != nil {
			return web.HistorySnapshot{}, err
		}
		tenantID := sess.TenantID()
		var beforeID int64
		var hasNewer bool
		if tenantID > 0 {
			if svc, sErr := ag.MultiSession().SessionServiceFor(tenantID); sErr == nil {
				type windowBoundResolver interface {
					ResolveDisplayWindowBoundAfter(tenantID int64, targetDBID int64, targetTurnID uint64, afterCount int) (int64, bool, error)
				}
				if resolver, ok := svc.(windowBoundResolver); ok {
					if b, hn, rErr := resolver.ResolveDisplayWindowBoundAfter(tenantID, afterID, 0, limit); rErr == nil {
						beforeID = b
						hasNewer = hn
					}
				}
			}
		}
		snap, err := callbacks.HistorySnapshot(senderID, sel, limit, beforeID)
		if err != nil {
			return web.HistorySnapshot{}, err
		}
		snap.HasNewer = hasNewer
		return snap, nil
	}
	callbacks.Timeline = func(sel web.SessionSelector, q web.TimelineQuery) (web.TimelinePage, error) {
		if ag.MultiSession() == nil {
			return web.TimelinePage{}, fmt.Errorf("multi-session not available")
		}
		sess, err := ag.MultiSession().GetOrCreateSession(sel.Channel, sel.ChatID)
		if err != nil {
			return web.TimelinePage{}, err
		}
		limit := q.Limit
		if limit <= 0 {
			limit = 50
		}
		if q.AfterSeq > 0 {
			blocks, hasMore, headSeq, err := sess.GetTimelineAfter(q.AfterSeq, limit)
			if err != nil {
				return web.TimelinePage{}, err
			}
			return web.TimelinePage{Blocks: blocks, HasMore: hasMore, HeadSeq: headSeq}, nil
		}
		blocks, hasMore, headSeq, err := sess.GetTimelineBefore(q.BeforeSeq, limit)
		if err != nil {
			return web.TimelinePage{}, err
		}
		return web.TimelinePage{Blocks: blocks, HasMore: hasMore, HeadSeq: headSeq}, nil
	}
	callbacks.TimelineDetail = func(sel web.SessionSelector, seq int64) (*storage.TimelineBlock, bool, error) {
		if ag.MultiSession() == nil {
			return nil, false, fmt.Errorf("multi-session not available")
		}
		sess, err := ag.MultiSession().GetOrCreateSession(sel.Channel, sel.ChatID)
		if err != nil {
			return nil, false, err
		}
		return sess.GetTimelineDetail(seq)
	}
	callbacks.RewindHistory = func(senderID string, sel web.SessionSelector, historyID int64) (web.RewindHistoryResult, error) {
		return rewindWebHistory(ag, sel.Channel, sel.ChatID, historyID)
	}
	callbacks.GetCWD = func(senderID string, sel web.SessionSelector) (string, error) {
		return webSessionCWD(ag, sel.Channel, sel.ChatID), nil
	}
	callbacks.GetTodos = func(senderID string, sel web.SessionSelector) ([]protocol.TodoItem, error) {
		return ag.GetTodos(sel.Channel, sel.ChatID), nil
	}
	callbacks.SetCWD = func(senderID string, sel web.SessionSelector, dir string) error {
		return ag.SetCWD(sel.Channel, sel.ChatID, dir)
	}
	callbacks.BackgroundTasks = func(senderID string, sel web.SessionSelector) (any, error) {
		if ag.BgTaskManager() == nil {
			return []webBgTaskJSON{}, nil
		}
		return marshalWebBgTasks(ag.BgTaskManager().ListAllForSession(sessionaddr.Key(sel.Channel, sel.ChatID))), nil
	}
	callbacks.BackgroundTasksPage = func(senderID string, sel web.SessionSelector, q web.BackgroundTasksQuery) (web.BackgroundTasksPageResult, error) {
		var out web.BackgroundTasksPageResult
		mgr := ag.BgTaskManager()
		if mgr == nil {
			return out, nil
		}
		sessionKey := sessionaddr.Key(sel.Channel, sel.ChatID)
		liveList := mgr.ListAllForSession(sessionKey)
		liveByID := make(map[string]*tools.BackgroundTask, len(liveList))
		for _, lt := range liveList {
			liveByID[lt.ID] = lt
		}

		var cursorTS, cursorID string
		if q.Cursor != "" {
			if ts, id, ok := strings.Cut(q.Cursor, "|"); ok {
				cursorTS, cursorID = ts, id
			}
		}
		page, err := mgr.ListPersistedPage(common.BackgroundTaskListQuery{
			Channel:         sel.Channel,
			ChatID:          sel.ChatID,
			Kind:            q.Kind,
			StatusFilter:    q.Status,
			Limit:           q.Limit,
			CursorStartedAt: cursorTS,
			CursorID:        cursorID,
		})
		if err != nil {
			return out, err
		}

		// If DB persistence returned nothing (or no DB store attached, e.g. memory tests), fall back cleanly to RAM list.
		if len(page.Running) == 0 && len(page.History) == 0 && page.TotalHistory == 0 && len(liveList) > 0 {
			for _, t := range liveList {
				curOut := t.CurrentOutput()
				item := web.WebBgTaskItem{
					ID:            t.ID,
					Kind:          "shell",
					Command:       t.Command,
					Status:        string(t.Status),
					StartedAt:     t.StartedAt.UTC().Format(common.BgTaskTimeLayout),
					OutputPreview: tools.ComputeOutputPreview(curOut),
					ExitCode:      t.ExitCode,
					Error:         t.Error,
					LogBytes:      int64(len(curOut)),
				}
				if q.IncludeOutput {
					item.Output = curOut
				}
				if t.FinishedAt != nil {
					item.FinishedAt = t.FinishedAt.UTC().Format(common.BgTaskTimeLayout)
				}
				if t.Status == tools.BgTaskRunning {
					if q.Status != "history" {
						out.RunningTasks = append(out.RunningTasks, item)
					}
				} else if q.Status != "running" {
					out.HistoryTasks = append(out.HistoryTasks, item)
				}
			}
			out.TotalHistory = len(out.HistoryTasks)
			return out, nil
		}

		toItem := func(r common.BackgroundTaskRecord) web.WebBgTaskItem {
			item := web.WebBgTaskItem{
				ID:            r.ID,
				Kind:          r.Kind,
				Command:       r.Command,
				Status:        r.Status,
				StartedAt:     r.StartedAt,
				FinishedAt:    r.FinishedAt,
				OutputPreview: r.OutputPreview,
				ExitCode:      r.ExitCode,
				Error:         r.Error,
				LogBytes:      r.LogBytes,
			}
			if lt := liveByID[r.ID]; lt != nil {
				curOut := lt.CurrentOutput()
				item.OutputPreview = tools.ComputeOutputPreview(curOut)
				if q.IncludeOutput {
					item.Output = curOut
				}
				if int64(len(curOut)) > item.LogBytes {
					item.LogBytes = int64(len(curOut))
				}
			} else if q.IncludeOutput {
				item.Output = r.OutputTail
			}
			return item
		}
		for _, r := range page.Running {
			out.RunningTasks = append(out.RunningTasks, toItem(r))
		}
		for _, r := range page.History {
			out.HistoryTasks = append(out.HistoryTasks, toItem(r))
		}
		out.TotalHistory = page.TotalHistory
		out.HasMore = page.HasMore
		out.NextCursor = page.NextCursor
		return out, nil
	}
	callbacks.BackgroundTaskLog = func(senderID string, sel web.SessionSelector, taskID string, tail int, beforeOffset int64) (web.BackgroundTaskLogResult, error) {
		var res web.BackgroundTaskLogResult
		mgr := ag.BgTaskManager()
		if mgr == nil {
			return res, fmt.Errorf("background task manager unavailable")
		}
		content, startOff, endOff, totalBytes, hasMore, rec, err := mgr.ReadTaskOutput(taskID, tail, beforeOffset)
		if err != nil {
			return res, err
		}
		if rec == nil || rec.Channel != sel.Channel || rec.ChatID != sel.ChatID {
			return res, fmt.Errorf("task %s not found", taskID)
		}
		return web.BackgroundTaskLogResult{
			TaskID:        rec.ID,
			Command:       rec.Command,
			Status:        rec.Status,
			ExitCode:      rec.ExitCode,
			Error:         rec.Error,
			Content:       content,
			StartOffset:   startOff,
			EndOffset:     endOff,
			TotalBytes:    totalBytes,
			HasMoreBefore: hasMore,
		}, nil
	}
	callbacks.CronRemove = func(channel, chatID, jobID string) (bool, error) {
		if ag.MultiSession() == nil || ag.MultiSession().Store() == nil {
			return false, nil
		}
		if jobID == "" {
			return false, nil
		}
		cronSvc := ag.MultiSession().Store().Cron()
		// Session-scoped ownership check (same policy as the cron tool's
		// removeJob): only jobs belonging to THIS session may be removed, so a
		// stale panel can never delete another session's schedule. Unknown /
		// foreign ids report removed=false (no existence leak).
		jobs, err := cronSvc.ListJobsByChannelChatID(channel, chatID)
		if err != nil {
			return false, fmt.Errorf("list cron jobs: %w", err)
		}
		owned := false
		for i := range jobs {
			if jobs[i].ID == jobID {
				owned = true
				break
			}
		}
		if !owned {
			return false, nil
		}
		if err := cronSvc.RemoveJob(jobID); err != nil {
			return false, fmt.Errorf("remove cron job: %w", err)
		}
		return true, nil
	}
	callbacks.CronTasks = func(senderID string, sel web.SessionSelector) (any, error) {
		if ag.MultiSession() == nil || ag.MultiSession().Store() == nil {
			return []any{}, nil
		}
		// Session-scoped (user request 2026-08-31: "web task面板里的定时任务没做会话隔离"):
		// filter by the requested session — same policy as BackgroundTasks above.
		// The task panel shows only the active session's cron jobs, not a cross-session dump.
		jobs, err := ag.MultiSession().Store().Cron().ListJobsByChannelChatID(sel.Channel, sel.ChatID)
		if err != nil {
			return nil, fmt.Errorf("list cron jobs: %w", err)
		}
		return jobs, nil
	}
	callbacks.CommandList = func(senderID string) ([]web.CommandInfo, error) {
		byName := make(map[string]web.CommandInfo, len(channel.TUISlashCommands))
		for _, name := range channel.TUISlashCommands {
			byName[name] = web.CommandInfo{Name: name}
		}
		var agentCommands []web.CommandInfo
		if ag.Commands() != nil {
			for _, cmd := range ag.Commands().CommandList() {
				if cmd.Name == "" {
					continue
				}
				info := web.CommandInfo{Name: cmd.Name, Aliases: cmd.Aliases, Description: cmd.Description}
				byName[cmd.Name] = info
				agentCommands = append(agentCommands, info)
			}
		}
		result := make([]web.CommandInfo, 0, len(byName))
		for _, name := range channel.TUISlashCommands {
			if cmd, ok := byName[name]; ok {
				result = append(result, cmd)
				delete(byName, name)
			}
		}
		for _, cmd := range agentCommands {
			if _, ok := byName[cmd.Name]; !ok {
				continue
			}
			result = append(result, cmd)
			delete(byName, cmd.Name)
		}
		return result, nil
	}
	callbacks.SessionSubscription = func(senderID string, sel web.SessionSelector) (map[string]string, error) {
		if ag.MultiSession() != nil && ag.MultiSession().Store() != nil {
			subID, model, _ := ag.MultiSession().Store().Tenant().GetTenantSubscription(sel.Channel, sel.ChatID)
			if subID != "" {
				return map[string]string{"subscription_id": subID, "model": model}, nil
			}
		}
		if ag.LLMFactory() != nil {
			if sub, model, err := ag.LLMFactory().ResolveActiveSubModel(senderID, sel.ChatID, sel.Channel); err == nil && sub != nil {
				return map[string]string{"subscription_id": sub.ID, "model": model}, nil
			}
		}
		return map[string]string{}, nil
	}
	// Wire SessionsList
	callbacks.SessionsList = func(senderID string) []web.SessionInfo {
		sessions := ag.ListInteractiveSessions("web", senderID)
		result := make([]web.SessionInfo, len(sessions))
		for i, s := range sessions {
			result[i] = web.ChatRoom{
				ID:       s.Role + "/" + s.Instance,
				Type:     "subagent",
				Label:    s.Role + "/" + s.Instance,
				Role:     s.Role,
				Instance: s.Instance,
				Running:  s.Running,
				Preview:  s.Preview,
				Members:  "Agent ↔ " + s.Role,
			}
		}
		return result
	}
	// Wire SessionMessages
	callbacks.SessionMessages = func(senderID, roleName, instance string) ([]channel.SessionChatMessage, bool) {
		msgs, ok := ag.GetSessionMessages("web", senderID, roleName, instance)
		if !ok {
			return nil, false
		}
		result := make([]channel.SessionChatMessage, len(msgs))
		for i, m := range msgs {
			result[i] = channel.SessionChatMessage{Role: m.Role, Content: m.Content}
		}
		return result, true
	}
	// Wire Chat CRUD
	callbacks.ChatList = func(senderID, currentChatID, channel string) ([]web.UserChatWithPreview, error) {
		// For web channel: use TenantStore.ListUserChats (includes user-created chatrooms).
		if channel == "" || channel == "web" {
			chats, _, err := store.Tenant().ListUserChats("web", senderID, currentChatID, 0, -1)
			if err != nil {
				return nil, err
			}
			result := make([]web.UserChatWithPreview, len(chats))
			for i, c := range chats {
				result[i] = web.UserChatWithPreview{
					ChatID:     c.ChatID,
					Channel:    "web",
					Label:      c.Label,
					LastActive: c.LastActive.Format(time.RFC3339),
					Preview:    c.Preview,
					IsCurrent:  c.IsCurrent,
				}
				applyWebRunningStatus(ag, &result[i])
			}
			return result, nil
		}
		if channel == "web" {
			// Use store for web channel (PG-compatible)
			sqliteChats, _, err := store.Tenant().ListUserChats("web", senderID, currentChatID, 0, 9999)
			if err != nil {
				return nil, err
			}
			chats := make([]web.UserChatWithPreview, len(sqliteChats))
			for i, c := range sqliteChats {
				chats[i] = web.UserChatWithPreview{
					ChatID:     c.ChatID,
					Channel:    "web",
					Label:      c.Label,
					LastActive: c.LastActive.Format(time.RFC3339),
					Preview:    c.Preview,
					IsCurrent:  c.IsCurrent,
					CreatedAt:  c.CreatedAt.Format(time.RFC3339),
					SortOrder:  c.SortOrder,
				}
			}
			applyWebRunningStatusesFast(ag, chats)
			return chats, err
		}
		if webSQL == nil {
			return nil, nil
		}
		// For non-web channels (admin only): list all tenants in that channel.
		if channel == "cli" {
			rows, err := listCLIChatSessions(webSQL, currentChatID)
			applyWebRunningStatusesFast(ag, rows)
			return rows, err
		}
		rows, err := listTenantsByChannel(webSQL, channel, currentChatID)
		applyWebRunningStatusesFast(ag, rows)
		return rows, err
	}
	callbacks.SubAgentList = func(senderID string, admin bool) ([]web.UserChatWithPreview, error) {
		if webSQL == nil {
			return nil, nil
		}
		// v63 single-operator: always use the full unfiltered view.
		rows, err := listTenantsByChannel(webSQL, "agent", "")
		if err != nil {
			return nil, err
		}
		index := make(map[string]int, len(rows)+64)
		for i, row := range rows {
			index[subAgentRowKey(row)] = i
		}
		// 一次遍历拿到全部 channel（旧路径三次 ListInteractiveSessions ⇒ 三次
		// cleanupExpiredSessions + 三次全量 Range，2026-11-09 合并）。
		byChannel := ag.ListAllInteractiveSessions()
		for _, ch := range []string{"web", "cli", "agent"} {
			for _, s := range byChannel[ch] {
				rows = upsertSubAgentRow(rows, index, ch, s)
			}
		}
		applyWebRunningStatusesFast(ag, rows)
		return rows, nil
	}
	callbacks.SessionTree = func(senderID string, current web.SessionSelector, admin bool, offset, limit int) (web.SessionTreeResult, error) {
		var mains []web.UserChatWithPreview

		var hasMore bool
		var nextOffset int

		// v63 single-operator: always use the full cross-channel view.
		// (The non-admin per-sender pagination path was removed — there is
		// no non-admin user in single-operator mode.)
		// 分段计时（2026-11-09）：/api/session-tree 曾出现 1.6-3.5s，而 SQL 层实测仅
		// ~14ms —— 必须用数据定位而不是猜。超过 300ms 打印各段耗时，永久保留为可观测性。
		treeStart := time.Now()
		channels, err := store.Tenant().ListDistinctChannels()
		tChannels := time.Since(treeStart)
		if err != nil {
			return web.SessionTreeResult{}, err
		}
		// Split channels: cli rows come from the chat-session reader (different
		// row source), everything else is a tenants query.
		var tenantChannels []string
		hasCLI := false
		for _, ch := range channels {
			switch ch {
			case "agent":
				// Sub-agent tenants are surfaced through the subagent list.
			case "cli":
				hasCLI = true
			default:
				tenantChannels = append(tenantChannels, ch)
			}
		}

		tCLI := time.Duration(0)
		if hasCLI && webSQL != nil {
			cliStart := time.Now()
			cliChats, err := listCLIChatSessions(webSQL, "")
			tCLI = time.Since(cliStart)
			if err != nil {
				return web.SessionTreeResult{}, err
			}
			mains = appendMissingSessionRows(mains, cliChats)
		}

		// ONE query for every remaining channel instead of one per channel.
		tTenants := time.Duration(0)
		if len(tenantChannels) > 0 {
			var tenants []web.UserChatWithPreview
			if webSQL != nil {
				tenantsStart := time.Now()
				tenants, err = listTenantsByChannels(webSQL, tenantChannels)
				tTenants = time.Since(tenantsStart)
			} else {
				// PG path: use TenantStore (already a single full read).
				allTenants, tErr := store.Tenant().ListTenants()
				if tErr != nil {
					log.WithError(tErr).Warn("Failed to list tenants")
				} else {
					want := make(map[string]bool, len(tenantChannels))
					for _, ch := range tenantChannels {
						want[ch] = true
					}
					for _, t := range allTenants {
						if !want[t.Channel] {
							continue
						}
						tenants = append(tenants, web.UserChatWithPreview{
							ChatID:     t.ChatID,
							Channel:    t.Channel,
							Label:      t.Label,
							LastActive: t.LastActiveAt.Format(time.RFC3339),
							Preview:    "",
						})
					}
				}
			}
			if err != nil {
				log.WithError(err).Warn("Failed to list tenants")
			} else {
				mains = appendMissingSessionRows(mains, tenants)
			}
		}

		// Sort + paginate BEFORE probing per-row runtime state.
		// sortSessionTreeMains only needs LastActive/SortOrder/CreatedAt, and
		// appendMissingSessionRows only reads Channel/ChatID — neither depends on
		// Running/Status/WorkDir. Probing all ~1300 tenant rows (3 map lookups +
		// a session cache lookup each) cost 400–700ms per request and made
		// /api/session-tree the slowest endpoint in the log; only the rows that
		// are actually returned need it.
		var tSort time.Duration
		sortStart := time.Now()
		sortSessionTreeMains(mains)
		tSort = time.Since(sortStart)
		total := len(mains)
		if limit < 0 {
			limit = total
		}
		if offset > total {
			offset = total
		}
		end := offset + limit
		if end > total {
			end = total
		}
		mains = mains[offset:end]
		hasMore = end < total
		nextOffset = end

		// IsCurrent MUST be set here, once, for the rows we return.
		//
		// 2026-10-27 回归：IsCurrent 原先由 listTenantsByChannel 逐 channel 设置，
		// 改成统一的 listTenantsByChannels（不再接收 currentChatID）后，这个赋值
		// 就没人做了 —— 全 false。前端 useSessionStore.ts:947 靠它恢复当前会话，
		// 于是冷启动退化成"选中第一行"。门下省探针实测：
		//   HEAD 82794d3b      → IsCurrent 全 false → FAIL
		//   对照 d932b2e0      → PASS
		// 一次性统一赋值比每条来源各自设置更可靠：行可能来自 tenants 查询，也可能
		// 来自 listCLIChatSessions，还有 PG 路径，任何一条漏设都会重现这个 bug。
		markCurrentSession(mains, current)

		// Runtime state is only needed for the page we return, and it is
		// classified from one in-memory snapshot rather than a DB probe per row.
		runStart := time.Now()
		applyWebRunningStatusesFast(ag, mains)
		tRun := time.Since(runStart)

		subStart := time.Now()
		subagents, err := callbacks.SubAgentList(senderID, admin)
		tSub := time.Since(subStart)
		if err != nil {
			return web.SessionTreeResult{}, err
		}
		// 同样走快照版：旧版逐行调 HasPendingAskUserFast，内存 miss 时会打库
		// （GetTenantIDByChannelChatID + LatestAskControlRecord），而后者经
		// SessionServiceFor 打开该会话的库。子代理有上百个，每次 session-tree
		// 请求就要开上百个会话库 —— 生产实测 7 分钟内累积 620 个打开的库。
		applyWebRunningStatusesFast(ag, subagents)
		buildStart := time.Now()
		result := buildSessionTree(mains, subagents)
		tBuild := time.Since(buildStart)
		result.HasMore = hasMore
		result.NextOffset = nextOffset

		if tot := time.Since(treeStart); tot > 300*time.Millisecond {
			log.WithFields(log.Fields{
				"total_ms":     tot.Milliseconds(),
				"channels_ms":  tChannels.Milliseconds(),
				"cli_ms":       tCLI.Milliseconds(),
				"tenants_ms":   tTenants.Milliseconds(),
				"sort_ms":      tSort.Milliseconds(),
				"running_ms":   tRun.Milliseconds(),
				"subagents_ms": tSub.Milliseconds(),
				"build_ms":     tBuild.Milliseconds(),
				"mains":        len(mains),
				"subagents":    len(subagents),
				"total_mains":  total,
				"limit":        limit,
				"offset":       offset,
			}).Warn("session-tree slow — segment breakdown")
		}
		return result, nil
	}
	callbacks.ChatCreate = func(senderID, label string, subscriptionID, model string) (string, error) {
		tenantStore := store.Tenant()
		chatID, err := tenantStore.CreateChat("web", senderID, label)
		if err != nil {
			return "", err
		}
		// Immediately create a session-level model binding for the new session.
		// This prevents cross-session model leak: without this, the new session
		// has no per-session binding until the first ResolveLLM call. If the user
		// switches model in another session (which calls SetUserDefaultModel),
		// this session inherits the wrong model via ensureSessionModel.
		// ensureSessionModel is idempotent — it checks GetSessionSubscription
		// first and returns immediately if a binding already exists.
		if model != "" {
			// Explicit model override. Model-subscription integration: the caller
			// passes the (subscriptionID, model) pair (frontend inheritance sends
			// both). ⛔ A bare model name is NOT resolved — resolving by model name
			// alone has to guess a provider when the same name exists under
			// several subscriptions. Without a subscription id we refuse the
			// override and fall back to the configured default binding.
			llmFactory := ag.LLMFactory()
			subID := subscriptionID
			if subID == "" {
				log.WithField("model", model).Error("ChatCreate: model override without a subscription id — refusing bare-name resolution (pass 'subID|model'); using the default binding")
				llmFactory.EnsureSessionModelBinding(senderID, chatID, "web")
				return chatID, nil
			}
			if serr := llmFactory.SelectModel(senderID, chatID, "web", subID, model); serr != nil {
				log.WithError(serr).WithFields(log.Fields{"model": model, "sub_id": subID}).Warn("ChatCreate: failed to bind explicit model, falling back to default")
				llmFactory.EnsureSessionModelBinding(senderID, chatID, "web")
			}
		} else {
			ag.LLMFactory().EnsureSessionModelBinding(senderID, chatID, "web")
		}
		return chatID, nil
	}
	callbacks.ChatDelete = func(senderID, channel, chatID string) error {
		tenantStore := store.Tenant()
		removedLocal := false
		if channel == "cli" {
			var err error
			removedLocal, err = cli.RemoveStoredSessionByChatID(chatID)
			if err != nil {
				return fmt.Errorf("remove CLI session metadata: %w", err)
			}
		}
		if err := tenantStore.DeleteChat(channel, senderID, chatID); err != nil {
			if !removedLocal || !errors.Is(err, common.ErrChatNotFound) {
				return err
			}
		}
		ag.CleanupSessionFiles(channel, chatID)
		session.DeletePersistedCWD(channel, chatID)
		_ = ag.MultiSession().DeleteOrTombstoneSession(channel, chatID)
		return nil
	}
	callbacks.ChatRename = func(senderID, channel, chatID, label string) error {
		tenantStore := store.Tenant()
		if channel == "cli" {
			if _, err := cli.RenameStoredSessionByChatID(chatID, label); err != nil {
				return fmt.Errorf("rename CLI session metadata: %w", err)
			}
		}
		return tenantStore.RenameChat(channel, senderID, chatID, label)
	}
	callbacks.ChatReorder = func(senderID, channel string, orders map[string]int) error {
		return store.Tenant().UpdateChatSortOrders(channel, senderID, orders)
	}
	forkWithOpts := func(senderID string, req web.ChatForkRequest) (web.ChatForkResponse, error) {
		tenantStore := store.Tenant()
		sourceChannel := req.SourceChannel
		if sourceChannel == "" {
			sourceChannel = "web"
		}
		mode := req.Mode
		if mode != common.ForkKindSide {
			mode = common.ForkKindFork
		}
		label := strings.TrimSpace(req.Label)
		if label == "" && mode == common.ForkKindSide {
			label = "Side"
		}
		newChatID, err := tenantStore.CreateChat("web", senderID, label)
		if err != nil {
			return web.ChatForkResponse{}, fmt.Errorf("create fork session: %w", err)
		}
		// Inherit source session's model/subscription binding cleanly (preserves KV-cache!).
		if subID, model, gErr := tenantStore.GetTenantSubscription(sourceChannel, req.SourceChatID); gErr == nil && subID != "" && model != "" {
			if serr := ag.LLMFactory().SelectModel(senderID, newChatID, "web", subID, model); serr != nil {
				ag.LLMFactory().EnsureSessionModelBinding(senderID, newChatID, "web")
			}
		} else {
			ag.LLMFactory().EnsureSessionModelBinding(senderID, newChatID, "web")
		}
		lin, err := ag.ForkSessionWithOptions(sourceChannel, req.SourceChatID, "web", newChatID, session.PointerForkOptions{
			UpToHistoryID: req.UpToHistoryID,
			Mode:          mode,
		})
		if err != nil {
			log.WithError(err).Error("ChatFork: pointer fork failed — rolling back")
			_ = tenantStore.DeleteChat("web", senderID, newChatID)
			return web.ChatForkResponse{}, fmt.Errorf("fork failed: %w", err)
		}
		if cat := store.SessionCatalog(); cat != nil {
			nowNs := time.Now().UnixNano()
			var fp, lp, wd, mdl string
			var mc int
			if srcEntry, srcErr := cat.Get(sourceChannel, req.SourceChatID); srcErr == nil && srcEntry != nil {
				fp = srcEntry.FirstPrompt
				lp = srcEntry.LastPreview
				wd = srcEntry.WorkDir
				mc = srcEntry.MessageCount
				mdl = srcEntry.Model
			}
			_ = cat.Upsert(common.SessionCatalogEntry{
				TenantID:          lin.TenantID,
				Channel:           "web",
				ChatID:            newChatID,
				SenderID:          senderID,
				Label:             label,
				FirstPrompt:       fp,
				LastPreview:       lp,
				WorkDir:           wd,
				Model:             mdl,
				MessageCount:      mc,
				CreatedAtNs:       nowNs,
				LastActiveNs:      nowNs,
				ParentTenantID:    lin.ParentTenantID,
				ParentChannel:     lin.ParentChannel,
				ParentChatID:      lin.ParentChatID,
				ForkUpToHistoryID: lin.ForkUpToHistoryID,
				ForkTurnID:        lin.ForkTurnID,
				ForkKind:          lin.ForkKind,
				Visibility:        lin.Visibility,
				LineageRootID:     lin.LineageRootID,
				LineageDepth:      lin.LineageDepth,
			})
		}
		return web.ChatForkResponse{
			ChatID:            newChatID,
			Channel:           "web",
			Mode:              mode,
			ForkUpToHistoryID: lin.ForkUpToHistoryID,
			ForkTurnID:        lin.ForkTurnID,
			LineageRootID:     lin.LineageRootID,
			ParentChannel:     lin.ParentChannel,
			ParentChatID:      lin.ParentChatID,
		}, nil
	}
	callbacks.ChatForkWithOptions = forkWithOpts
	callbacks.ChatFork = func(senderID, sourceChannel, sourceChatID, label string) (string, error) {
		resp, err := forkWithOpts(senderID, web.ChatForkRequest{
			SourceChannel: sourceChannel,
			SourceChatID:  sourceChatID,
			Label:         label,
			Mode:          common.ForkKindFork,
		})
		return resp.ChatID, err
	}
	callbacks.ChatPromote = func(senderID, channelName, chatID, label string) error {
		tenantStore := store.Tenant()
		tenantID, err := tenantStore.GetTenantIDByChannelChatID(channelName, chatID)
		if err != nil || tenantID == 0 {
			return fmt.Errorf("session %s:%s not found", channelName, chatID)
		}
		ls, ok := tenantStore.(storage.TenantLineageStore)
		if !ok {
			return fmt.Errorf("lineage store not available")
		}
		if err := ls.SetTenantVisibility(tenantID, common.VisibilityNormal, common.ForkKindFork); err != nil {
			return err
		}
		if label != "" {
			_ = tenantStore.RenameChat(channelName, senderID, chatID, label)
		}
		return nil
	}
	callbacks.ChatSwitchBranch = func(_ string, sel web.SessionSelector, targetTenantID int64) error {
		return ag.SwitchRewindBranch(sel.Channel, sel.ChatID, targetTenantID)
	}
	callbacks.ChatRenameBranch = func(senderID string, sel web.SessionSelector, targetTenantID int64, label string) error {
		return ag.RenameLineageBranch(sel.Channel, sel.ChatID, senderID, targetTenantID, label)
	}
	callbacks.ChatDeleteBranch = func(_ string, sel web.SessionSelector, targetTenantID int64) error {
		return ag.DeleteRewindArchive(sel.Channel, sel.ChatID, targetTenantID)
	}
	callbacks.ChatPromoteBranch = func(senderID string, sel web.SessionSelector, targetTenantID int64, label string) (web.ChatForkResponse, error) {
		if ag.MultiSession() == nil {
			return web.ChatForkResponse{}, fmt.Errorf("multi-session not available")
		}
		tenantStore := store.Tenant()
		trimmed := strings.TrimSpace(label)
		if trimmed == "" {
			if curLin, fam, lErr := ag.MultiSession().GetLineageChain(sel.Channel, sel.ChatID); lErr == nil && curLin.TenantID > 0 {
				for _, f := range fam {
					if f.TenantID == targetTenantID {
						if cl, _ := tenantStore.GetChatLabel(f.Channel, f.ChatID); strings.TrimSpace(cl) != "" {
							trimmed = strings.TrimSpace(cl)
						} else if strings.TrimSpace(f.Preview) != "" {
							trimmed = strings.TrimSpace(f.Preview)
						}
						break
					}
				}
			}
		}
		if trimmed == "" {
			trimmed = fmt.Sprintf("Branch #%d", targetTenantID)
		}
		newChatID, err := tenantStore.CreateChat("web", senderID, trimmed)
		if err != nil {
			return web.ChatForkResponse{}, fmt.Errorf("create promoted fork session: %w", err)
		}
		if subID, model, gErr := tenantStore.GetTenantSubscription(sel.Channel, sel.ChatID); gErr == nil && subID != "" && model != "" {
			if serr := ag.LLMFactory().SelectModel(senderID, newChatID, "web", subID, model); serr != nil {
				ag.LLMFactory().EnsureSessionModelBinding(senderID, newChatID, "web")
			}
		} else {
			ag.LLMFactory().EnsureSessionModelBinding(senderID, newChatID, "web")
		}
		lin, err := ag.MultiSession().PromoteRewindArchiveToFork(sel.Channel, sel.ChatID, targetTenantID, "web", newChatID)
		if err != nil {
			_ = tenantStore.DeleteChat("web", senderID, newChatID)
			return web.ChatForkResponse{}, err
		}
		if cat := store.SessionCatalog(); cat != nil {
			nowNs := time.Now().UnixNano()
			var wd, mdl string
			if srcEntry, srcErr := cat.Get(sel.Channel, sel.ChatID); srcErr == nil && srcEntry != nil {
				wd = srcEntry.WorkDir
				mdl = srcEntry.Model
			}
			_ = cat.Upsert(common.SessionCatalogEntry{
				TenantID:          lin.TenantID,
				Channel:           "web",
				ChatID:            newChatID,
				SenderID:          senderID,
				Label:             trimmed,
				WorkDir:           wd,
				Model:             mdl,
				CreatedAtNs:       nowNs,
				LastActiveNs:      nowNs,
				ParentTenantID:    lin.ParentTenantID,
				ParentChannel:     lin.ParentChannel,
				ParentChatID:      lin.ParentChatID,
				ForkUpToHistoryID: lin.ForkUpToHistoryID,
				ForkTurnID:        lin.ForkTurnID,
				ForkKind:          lin.ForkKind,
				Visibility:        lin.Visibility,
				LineageRootID:     lin.LineageRootID,
				LineageDepth:      lin.LineageDepth,
			})
		}
		return web.ChatForkResponse{
			ChatID:            newChatID,
			Channel:           "web",
			Mode:              common.ForkKindFork,
			ForkUpToHistoryID: lin.ForkUpToHistoryID,
			ForkTurnID:        lin.ForkTurnID,
			LineageRootID:     lin.LineageRootID,
			ParentChannel:     sel.Channel,
			ParentChatID:      sel.ChatID,
		}, nil
	}
	callbacks.ChatLineage = func(_ string, sel web.SessionSelector) (web.ChatLineageResponse, error) {
		return buildChatLineageResponse(store, ag, sel)
	}
	wireSessionCatalogCallbacks(&callbacks, store, webSQL, ag)
	callbacks.LocalSessionExists = func(channel, chatID string) bool {
		return channel == "cli" && cli.StoredSessionExists(chatID)
	}
	// SessionExists — read paths use this to REJECT unknown ids instead of
	// materializing a tenant (the phantom-session root cause). A session exists
	// if it has a tenant row (it ran before) or, for web, a user_chats row (the
	// user created that chatroom). The implicit default session
	// (chatID == senderID) is exempted at the call site, not here.
	sessionExists := func(channel, chatID string) bool {
		if channel == "" || chatID == "" {
			return false
		}
		if channel == "cli" {
			return cli.StoredSessionExists(chatID)
		}
		if store == nil {
			return false
		}
		if id, err := store.Tenant().GetTenantIDByChannelChatID(channel, chatID); err == nil && id != 0 {
			return true
		}
		if channel == "web" {
			if sender, err := store.Tenant().GetSenderForChat(channel, chatID); err == nil && sender != "" {
				return true
			}
		}
		return false
	}
	callbacks.SessionExists = sessionExists

	// MatchesCommand — the REST layer decides whether a user message needs a
	// turn_id by asking whether it is a COMMAND. That judgement must be the same
	// one the dispatch uses (agent.CommandRegistry.Match), otherwise they drift:
	// the old "/" prefix heuristic excluded the `!cmd` bang shell command, so
	// every bang command was rejected with "message accepted without a turn_id"
	// and its output never reached the browser (user report: "! 开头的命令没生效").
	callbacks.MatchesCommand = func(content string) bool {
		if ag == nil || ag.Commands() == nil {
			return strings.HasPrefix(strings.TrimSpace(content), "/")
		}
		return ag.Commands().Match(content) != nil
	}

	// Phantom-session gate at the choke point EVERY read path funnels through:
	// SSE, REST and RPC (handleRPC forwards straight to RPCHandler, bypassing
	// resolveAPISession) all end up in MultiTenantSession.GetOrCreateSession.
	//
	// Deliberately narrow: only web ids shaped like user chatrooms ("chat_...")
	// are gated, and only when they do not already exist. The implicit default
	// session ("web-4", chatID == senderID) carries no chat_ prefix and passes
	// untouched, so nothing else changes behaviour.
	if ms := ag.MultiSession(); ms != nil {
		ms.SetSessionCreateGuard(func(channel, chatID string) bool {
			if channel != "web" || !strings.HasPrefix(chatID, "chat_") {
				return true
			}
			return sessionExists(channel, chatID)
		})
	}

	// ─── Session queue (v3 staging tray + ⚡ interject) ───
	// All three route to the agent's per-session queue state (session_queue.go).
	// InjectInterrupt delivers a ⚡ interject into the ACTIVE turn (synthetic
	// user_interrupt tool — no new turn, no queueing); idle sessions degrade
	// to a normal message and the REST response reports interrupted=false.
	callbacks.InjectInterrupt = func(channel, chatID, senderID, content string) bool {
		return ag.InjectUserInterrupt(channel, chatID, senderID, content)
	}
	callbacks.GetQueueState = func(channel, chatID string) []protocol.QueueItemPayload {
		return ag.QueueSnapshotFor(channel, chatID)
	}
	callbacks.CancelQueued = func(channel, chatID, msgID string) bool {
		return ag.CancelQueuedMessage(channel, chatID, msgID)
	}
	callbacks.ReorderQueued = func(channel, chatID string, msgIDs []string) bool {
		return ag.ReorderQueue(channel, chatID, msgIDs)
	}

	// ─── 结构化消息（sendmessage-structured）───
	sh := structuredCallbacksWithBroadcaster(ag, broadcaster)
	callbacks.StructuredAppend = sh.Append
	callbacks.StructuredAnswer = sh.Answer
	callbacks.StructuredInbox = sh.Inbox
	callbacks.StructuredCount = sh.Count
	callbacks.StructuredMessages = sh.List
	callbacks.StructuredResolve = sh.Resolve
	callbacks.StructuredDelete = sh.Delete
	// ─── Unified v6 Interactions (Ask + Multi-Type Artifact + ReviewComments) ───
	callbacks.Interactions = wireInteractionCallbacks(ag, broadcaster)

	// ─── 跨会话活动流（通信视图性能重构）───
	// 只绑主库连接（webSQL）。PG 后端没有 activity_index/interactive_agents 的
	// 兼容实现 ⇒ 两个回调保持 nil，web 层回 503（显式不可用，不静默给空列表）。
	if store != nil && store.Activity() != nil && store.InteractiveAgents() != nil {
		activityIdx := store.Activity()
		agentSvc := store.InteractiveAgents()
		callbacks.ActivityList = func(limit int, within time.Duration, kinds []string) ([]web.ActivityEntry, bool, error) {
			rows, hasMore, err := activityIdx.List(limit, within, kinds)
			if err != nil {
				return nil, false, err
			}
			out := make([]web.ActivityEntry, 0, len(rows))
			for _, r := range rows {
				out = append(out, web.ActivityEntry{
					ChatID:     r.ChatID,
					Channel:    r.Channel,
					MessageID:  r.MessageID,
					Kind:       r.Kind,
					SenderName: r.SenderName,
					Summary:    r.Summary,
					CreatedAt:  r.CreatedAt,
				})
			}
			return out, hasMore, nil
		}
		callbacks.AgentActivityList = func(within time.Duration, includeUnloaded bool) ([]web.AgentActivityEntry, error) {
			cutoff := time.Now().Add(-common.NormalizeActivityWindow(within))
			rows, err := agentSvc.ListActive(cutoff, includeUnloaded)
			if err != nil {
				return nil, err
			}
			out := make([]web.AgentActivityEntry, 0, len(rows))
			for _, r := range rows {
				out = append(out, web.AgentActivityEntry{
					AgentKey:    r.AgentKey,
					RoleName:    r.RoleName,
					Instance:    r.Instance,
					Status:      r.Status,
					UpdatedAt:   r.UpdatedAt,
					LastReplyAt: r.LastReplyAt,
				})
			}
			return out, nil
		}
		callbacks.SessionAgentsPage = func(q common.SessionAgentsQuery) (common.SessionAgentsPage, error) {
			return agentSvc.ListSessionAgentsPage(q)
		}
	}

	// ─── Unified push (system notifications) ───
	// Callbacks are wired whenever the push service exists (even if currently
	// disabled), so the Web UI can enable providers at runtime without a
	// restart. The service itself no-ops / returns "not enabled" while off.
	if pushSvc != nil {
		callbacks.PushNotify = func(ev web.PushEvent) {
			pushSvc.Notify(push.Event{
				Kind:         push.Kind(ev.Kind),
				Action:       ev.Action,
				Channel:      ev.Channel,
				ChatID:       ev.ChatID,
				SenderID:     ev.SenderID,
				Title:        ev.Title,
				Body:         ev.Body,
				RequestID:    ev.RequestID,
				HighPriority: ev.HighPriority,
			})
		}
		callbacks.PushRegister = pushSvc.Register
		callbacks.PushUnregister = pushSvc.Unregister
		callbacks.PushPresence = pushSvc.Presence
		callbacks.PushTest = pushSvc.Test
	}
	// The config endpoint answers even when WebPush is disabled, so the web
	// client can hide the toggle instead of seeing an error.
	if pushSvc != nil {
		callbacks.PushConfig = pushSvc.PushConfig
		callbacks.PushSettings = pushSvc.SettingsView
		callbacks.PushSaveSettings = pushSvc.SaveSettingsJSON
	}

	// ── 长期记忆面板（/api/memory）──────────────────────────────────
	// 这三个回调此前**从未接线**：handler 只判断 nil 并返回 503
	// "memory panel unavailable"，所以前端「记忆」面板一直是报错状态
	// （2026-11-17 用户实测）。这里按会话解析出 tenant session 的 memory
	// provider —— 只有 xbot 提供者支持面板的列/改/删（flat/letta 是注入式
	// 记忆，没有可编辑的行，明确报错而不是静默返回空）。
	memoryForSession := func(sel web.SessionSelector) (*xbotmemory.XbotMemory, error) {
		if ag.MultiSession() == nil {
			return nil, fmt.Errorf("multiple sessions are not enabled")
		}
		sess, err := ag.MultiSession().GetOrCreateSession(sel.Channel, sel.ChatID)
		if err != nil {
			return nil, err
		}
		prov := sess.Memory()
		if prov == nil {
			return nil, fmt.Errorf("no memory provider for this session")
		}
		xm, ok := prov.(*xbotmemory.XbotMemory)
		if !ok {
			return nil, fmt.Errorf("memory panel needs the xbot memory provider (current: %s)", prov.Name())
		}
		return xm, nil
	}
	callbacks.MemoryList = func(sel web.SessionSelector, memType string, limit int) ([]web.MemoryItem, error) {
		xm, err := memoryForSession(sel)
		if err != nil {
			return nil, err
		}
		entries, err := xm.ListMemories(context.Background(), memType, limit)
		if err != nil {
			return nil, err
		}
		items := make([]web.MemoryItem, 0, len(entries))
		for _, e := range entries {
			items = append(items, web.MemoryItem{
				ID: e.ID, Type: e.Type, Content: e.Content, Keywords: e.Keywords,
				Tags: e.Tags, Importance: e.Importance, Scope: e.Scope, CreatedAt: e.CreatedAt,
			})
		}
		return items, nil
	}
	callbacks.MemoryUpdate = func(sel web.SessionSelector, id int64, content, keywords, tags string, importance float64) error {
		xm, err := memoryForSession(sel)
		if err != nil {
			return err
		}
		return xm.UpdateMemory(context.Background(), id, content, keywords, tags, importance)
	}
	callbacks.MemoryDelete = func(sel web.SessionSelector, id int64) error {
		xm, err := memoryForSession(sel)
		if err != nil {
			return err
		}
		return xm.DeleteMemory(context.Background(), id)
	}

	return callbacks
}

// applyWebRunningStatus sets one row's running status from the agent's live
// state. 注：曾有一个批量版 applyWebRunningStatuses(rows) 包装（a089a9359 加入），
// 自 82794d3b/07bde7cd 起所有列表接口改用 applyWebRunningStatusesFast（预计算快照），
// 该包装已无调用方 → 2026-10-29 依 golangci-lint unused 删除（纯死代码，无行为变化）。
func applyWebRunningStatus(ag *agent.Agent, row *web.UserChatWithPreview) {
	if row == nil {
		return
	}
	ch := row.Channel
	if ch == "" {
		ch = "web"
	}
	chatID := row.ChatID
	if row.FullKey != "" && (ch == "agent" || row.Type == "agent") {
		chatID = row.FullKey
	}
	if ch != "agent" && row.Type != "agent" {
		row.WorkDir = webSessionCWD(ag, ch, chatID)
	}
	if ag != nil {
		row.Running = ag.IsProcessingByChannel(ch, chatID)
		if row.Running {
			row.Status = "running"
		} else if ag.HasPendingAskUserFast(ch, chatID) {
			// waiting_input: the turn is paused for an AskUser answer — the
			// session is NOT running (busy ⇔ iterating; the WaitingUser pause
			// keeps lastProgressSnapshot for reconnect recovery but processes
			// nothing). Report Status="waiting_input" WITHOUT claiming
			// running, so the sidebar renders the distinct waiting state
			// instead of a fake busy row.
			row.Status = "waiting_input"
		} else if row.Status == "" {
			row.Status = "idle"
		}
	}
	for i := range row.Children {
		applyWebRunningStatus(ag, &row.Children[i])
	}
}

// applyWebRunningStatusesFast classifies rows using a precomputed in-memory
// snapshot instead of probing per row.
//
// The original per-row path calls HasPendingAskUserFast, which on a memory miss
// hits the database (tenant lookup + LatestAskControlRecord). With 705 rows
// that is >1000 round-trips per request — measured p50 639ms and 33s under six
// concurrent polls.
//
// Behaviour difference on purpose: this uses the in-memory waiting set only.
// A prompt that exists solely in the DB reads as idle here; the authoritative
// check still runs when the session is opened. For a listing endpoint that is
// the correct trade — the alternative is a database round-trip per row.
func applyWebRunningStatusesFast(ag *agent.Agent, rows []web.UserChatWithPreview) {
	if ag == nil {
		for i := range rows {
			applyWebRunningStatus(ag, &rows[i])
		}
		return
	}
	running, waiting := ag.RuntimeStateSnapshot()
	var walk func(row *web.UserChatWithPreview)
	walk = func(row *web.UserChatWithPreview) {
		if row == nil {
			return
		}
		ch := row.Channel
		if ch == "" {
			ch = "web"
		}
		chatID := row.ChatID
		if row.FullKey != "" && (ch == "agent" || row.Type == "agent") {
			chatID = row.FullKey
		}
		if ch != "agent" && row.Type != "agent" {
			row.WorkDir = webSessionCWDWithPersisted(ag, ch, chatID, row.WorkDir)
		}
		key := sessionaddr.Key(ch, chatID)
		if ch == "agent" || row.Type == "agent" {
			// Sub-agents do not register chatCancelCh; their running flag lives
			// on the interactive session. Row counts here are small.
			row.Running = ag.InteractiveSubAgentRunning(chatID)
		} else {
			row.Running = running[key]
		}
		switch {
		case row.Running:
			row.Status = "running"
		case waiting[key]:
			// Paused for an AskUser answer: NOT running (busy ⇔ iterating).
			row.Status = "waiting_input"
		case row.Status == "":
			row.Status = "idle"
		}
		for i := range row.Children {
			walk(&row.Children[i])
		}
	}
	for i := range rows {
		walk(&rows[i])
	}
}

func webSessionCWD(ag *agent.Agent, channelName, chatID string) string {
	return webSessionCWDWithPersisted(ag, channelName, chatID, "")
}

func webSessionCWDWithPersisted(ag *agent.Agent, channelName, chatID, persistedDir string) string {
	// CWD is restored from the DB (tenants.cwd) when the session is created
	// (GetOrCreateSession → loadPersistedCWD reads the DB). Read it from the
	// session directly — no file access (session_cwd files are retired).
	var dir string
	if ag != nil && ag.MultiSession() != nil {
		if sess, ok := ag.MultiSession().GetSession(channelName, chatID); ok && sess != nil {
			dir = sess.GetCurrentDir()
		}
	}
	if dir == "" && persistedDir != "" {
		dir = persistedDir
	}
	if dir == "" && channelName == "cli" {
		if workDir, _ := parseCLIChatID(chatID); workDir != "" {
			dir = workDir
		}
	}
	// Final fallback: use the server's workDir. This ensures new web sessions
	// (which have no persisted CWD) start in the project root, not the home
	// directory. Without this, CwdProvider returns "" → frontend shows ~,
	// and the agent can't find AGENTS.md.
	if dir == "" && ag != nil {
		dir = ag.WorkDir()
	}
	return dir
}

func rewindWebHistory(ag *agent.Agent, channelName, chatID string, historyID int64) (web.RewindHistoryResult, error) {
	if ag == nil || ag.MultiSession() == nil {
		return web.RewindHistoryResult{}, fmt.Errorf("multi-session not available")
	}
	result, err := ag.RewindHistory(channelName, chatID, historyID)
	if err != nil {
		return web.RewindHistoryResult{}, err
	}
	return web.RewindHistoryResult{HistoryRewindResult: result}, nil
}

type webBgTaskJSON struct {
	ID         string `json:"id"`
	Command    string `json:"command"`
	Status     string `json:"status"`
	StartedAt  string `json:"started_at"`
	FinishedAt string `json:"finished_at,omitempty"`
	Output     string `json:"output"`
	ExitCode   int    `json:"exit_code"`
	Error      string `json:"error,omitempty"`
}

func marshalWebBgTasks(tasks []*tools.BackgroundTask) []webBgTaskJSON {
	result := make([]webBgTaskJSON, len(tasks))
	for i, t := range tasks {
		result[i] = webBgTaskJSON{t.ID, t.Command, string(t.Status), t.StartedAt.Format(time.RFC3339), "", t.CurrentOutput(), t.ExitCode, t.Error}
		if t.FinishedAt != nil {
			result[i].FinishedAt = t.FinishedAt.Format(time.RFC3339)
		}
	}
	return result
}

func appendMissingSessionRows(base, extra []web.UserChatWithPreview) []web.UserChatWithPreview {
	seen := make(map[string]bool, len(base))
	for _, row := range base {
		seen[sessionTreeKey(row.Channel, row.ChatID)] = true
	}
	for _, row := range extra {
		key := sessionTreeKey(row.Channel, row.ChatID)
		if seen[key] {
			continue
		}
		seen[key] = true
		base = append(base, row)
	}
	return base
}

func listWebChatIDsForSender(db *sql.DB, senderID string) (map[string]bool, error) {
	result := map[string]bool{senderID: true}
	rows, err := db.Query("SELECT chat_id FROM user_chats WHERE channel = 'web' AND sender_id = ?", senderID)
	if err != nil {
		return nil, fmt.Errorf("list web chat ids: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var chatID string
		if err := rows.Scan(&chatID); err != nil {
			return nil, fmt.Errorf("scan web chat id: %w", err)
		}
		result[chatID] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate web chat ids: %w", err)
	}
	return result, nil
}

// userChatsLatestCTE 一次预取 user_chats 里「每个 (channel, chat_id) 的最新一行」
// 与「每个 chat_id 的最新非空 label 行」。
//
// 改造前这两件事由 3 条【逐租户行执行】的相关子查询完成：EXPLAIN QUERY PLAN 里
// 每条 tenants 行都要把每条子查询跑一遍（其中跨 channel 的 label 兜底退化成
// SCAN uc）。现在压成两次 GROUP BY（各走一次索引），再 LEFT JOIN 回 tenants：
// 一次查询里 user_chats 的扫描次数从 O(租户行数) 降到 O(1)。
//
// 语义与旧的 COALESCE 链逐字等价：
//
//	label      = (channel, chat_id) 匹配的最新【非空】label
//	             → 退化为该 chat_id 跨 channel 的最新非空 label → 再退化为 ''
//	sort_order = (channel, chat_id) 匹配的最新一行（不筛 label）的 sort_order → 0
//
// 「最新」= id 最大。SQLite 的 id 是 INTEGER PRIMARY KEY（rowid 别名），与旧的
// ORDER BY rowid DESC 同序；用 id 而非 rowid 还能让同一段 SQL 在 PG 上执行
// （PG 没有 rowid）。
//
// ⛔ 别名不要用 uc：测试用「plan 里不得出现 SCAN uc」钉住「不再逐行全扫」。
const userChatsLatestCTE = `
WITH latest_by_chat AS (
    SELECT chat_rows.channel, chat_rows.chat_id,
           MAX(chat_rows.id) AS latest_id,
           MAX(CASE WHEN chat_rows.label != '' THEN chat_rows.id END) AS latest_label_id
    FROM user_chats chat_rows
    GROUP BY chat_rows.channel, chat_rows.chat_id
),
latest_any_channel AS (
    SELECT chat_rows.chat_id, MAX(chat_rows.id) AS latest_label_id
    FROM user_chats chat_rows
    WHERE chat_rows.label != ''
    GROUP BY chat_rows.chat_id
)`

// userChatsJoinCTE 把 userChatsLatestCTE 的预取结果接回 tenants（别名 t）。
// 三次 user_chats 自连接都落在主键上（id = ...），是 O(1) 的点查。
const userChatsJoinCTE = `
LEFT JOIN latest_by_chat lbc ON lbc.channel = t.channel AND lbc.chat_id = t.chat_id
LEFT JOIN user_chats lbl ON lbl.id = lbc.latest_label_id
LEFT JOIN user_chats srt ON srt.id = lbc.latest_id
LEFT JOIN latest_any_channel lac ON lac.chat_id = t.chat_id
LEFT JOIN user_chats albl ON albl.id = lac.latest_label_id`

// userChatsLabelColumns 是 label/sort_order 两列的取值表达式（见 CTE 注释）。
const userChatsLabelColumns = `
       COALESCE(lbl.label, albl.label, '') AS label,
       COALESCE(srt.sort_order, 0) AS sort_order`

// listTenantsByChannelSQL 供 listTenantsByChannel 使用；测试直接拿它跑
// EXPLAIN QUERY PLAN，断言计划里不再出现逐行全扫。
const listTenantsByChannelSQL = userChatsLatestCTE + `
SELECT t.id, t.chat_id, t.created_at, t.last_active_at,` + userChatsLabelColumns + `,
       COALESCE(t.preview, '') AS preview
FROM tenants t` + userChatsJoinCTE + `
WHERE t.channel = ? AND t.chat_id != '_shared' AND COALESCE(t.visibility, 'normal') = 'normal'
ORDER BY t.last_active_at DESC`

// listTenantsByChannelsSQLTemplate 是 listTenantsByChannels 的多 channel 形式，
// %s 处填 IN 列表的占位符。
const listTenantsByChannelsSQLTemplate = userChatsLatestCTE + `
SELECT t.channel, t.id, t.chat_id, t.created_at, t.last_active_at,` + userChatsLabelColumns + `,
       COALESCE(t.preview, '') AS preview
FROM tenants t` + userChatsJoinCTE + `
WHERE t.channel IN (%s) AND t.chat_id != '_shared' AND COALESCE(t.visibility, 'normal') = 'normal'
ORDER BY t.last_active_at DESC`

// listTenantsByChannelsQuery 渲染 n 个 channel 的 IN 列表查询及其参数。
func listTenantsByChannelsQuery(channels []string) (string, []any) {
	placeholders := make([]string, len(channels))
	args := make([]any, len(channels))
	for i, ch := range channels {
		placeholders[i] = "?"
		args[i] = ch
	}
	return fmt.Sprintf(listTenantsByChannelsSQLTemplate, strings.Join(placeholders, ",")), args
}

// listTenantsByChannel lists all tenants for a given channel (e.g. "cli", "feishu").
// Used by admin to browse sessions from other channels in the Web UI.
// Returns the last user/assistant message as preview.
// v71（每会话一个 DB）：preview 改读 tenants.preview 列（写入路径维护 ——
// TenantSession 的 append 钩子 / 迁移回填 / rewind/clear 重算都写这一列）。
// 旧子查询 JOIN session_messages（拆库后主库没有消息数据 —— 消息在每会话
// 独立库里，跨库 JOIN 不可能）。
func listTenantsByChannel(db *sql.DB, channel, currentChatID string) ([]web.UserChatWithPreview, error) {
	rows, err := db.Query(listTenantsByChannelSQL, channel)
	if err != nil {
		return nil, fmt.Errorf("list tenants by channel: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var result []web.UserChatWithPreview
	for rows.Next() {
		var tenantID int64
		var chatID, createdAtStr, lastActiveStr, label string
		var sortOrder int
		var preview sql.NullString
		if err := rows.Scan(&tenantID, &chatID, &createdAtStr, &lastActiveStr, &label, &sortOrder, &preview); err != nil {
			log.WithError(err).Warn("Failed to scan tenant row in listTenantsByChannel")
			continue
		}
		previewStr := preview.String
		if runes := []rune(previewStr); len(runes) > 80 {
			previewStr = string(runes[:80])
		}

		lastActive := parseTenantTime(lastActiveStr)
		createdAt := parseTenantTime(createdAtStr)
		if createdAt.IsZero() {
			createdAt = lastActive
		}

		chat := web.UserChatWithPreview{
			ChatID:     chatID,
			Channel:    channel,
			Label:      displayLabelForTenant(channel, chatID, label),
			LastActive: lastActive.Format(time.RFC3339),
			CreatedAt:  createdAt.Format(time.RFC3339),
			SortOrder:  sortOrder,
			Preview:    previewStr,
			IsCurrent:  chatID == currentChatID,
		}
		if channel == "agent" {
			normalized, ok := normalizeSubAgentRow(chat, previewStr)
			if !ok {
				continue
			}
			chat = normalized
		} else if isInteractiveSubAgentTenant(channel, chatID) {
			continue
		}
		result = append(result, chat)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tenants: %w", err)
	}
	return result, nil
}

// listTenantsByChannels is the multi-channel form of listTenantsByChannel.
//
// /api/session-tree used to call listTenantsByChannel once per distinct channel
// (9 on the production DB: cli, web, github, feishu, qq, gitlab, chat, echo, tg)
// — the same row shape queried in a loop over the same table, costing ~9x the
// necessary round-trips. One IN-list query returns the identical rows; channel
// ordering is irrelevant because the caller sorts by last_active_at afterwards.
func listTenantsByChannels(db *sql.DB, channels []string) ([]web.UserChatWithPreview, error) {
	if len(channels) == 0 {
		return nil, nil
	}
	query, args := listTenantsByChannelsQuery(channels)
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list tenants by channels: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var result []web.UserChatWithPreview
	for rows.Next() {
		var tenantID int64
		var channel, chatID, createdAtStr, lastActiveStr, label string
		var sortOrder int
		var preview sql.NullString
		if err := rows.Scan(&channel, &tenantID, &chatID, &createdAtStr, &lastActiveStr, &label, &sortOrder, &preview); err != nil {
			log.WithError(err).Warn("Failed to scan tenant row in listTenantsByChannels")
			continue
		}
		previewStr := preview.String
		if runes := []rune(previewStr); len(runes) > 80 {
			previewStr = string(runes[:80])
		}
		lastActive := parseTenantTime(lastActiveStr)
		createdAt := parseTenantTime(createdAtStr)
		if createdAt.IsZero() {
			createdAt = lastActive
		}
		// Sub-agent tenant rows are surfaced through the subagent list instead.
		if isInteractiveSubAgentTenant(channel, chatID) {
			continue
		}
		result = append(result, web.UserChatWithPreview{
			ChatID:     chatID,
			Channel:    channel,
			Label:      displayLabelForTenant(channel, chatID, label),
			LastActive: lastActive.Format(time.RFC3339),
			CreatedAt:  createdAt.Format(time.RFC3339),
			SortOrder:  sortOrder,
			Preview:    previewStr,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tenants: %w", err)
	}
	return result, nil
}

// listDistinctChannels returns all distinct channel values from the tenants
// table, excluding the internal "_shared" chat. Used to dynamically discover
// all channels (including plugin channels) without hardcoding.
func listDistinctChannels(db *sql.DB) ([]string, error) {
	rows, err := db.Query(`SELECT DISTINCT channel FROM tenants WHERE chat_id != '_shared' ORDER BY channel`)
	if err != nil {
		return nil, fmt.Errorf("list distinct channels: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var channels []string
	for rows.Next() {
		var ch string
		if err := rows.Scan(&ch); err != nil {
			return nil, fmt.Errorf("scan channel: %w", err)
		}
		channels = append(channels, ch)
	}
	return channels, rows.Err()
}

// listTenantsForSender lists all tenants for a given sender_id across all
// non-web channels. Used by non-admin users to see their own sessions on
// channels they have interacted with (e.g. feishu, qq).
// Joins with user_chats to filter by sender_id since tenants table does
// not have a sender_id column.
// v71（每会话一个 DB）：preview 改读 tenants.preview 列（写入路径维护 ——
// TenantSession 的 append 钩子 / 迁移回填 / rewind/clear 重算都写这一列）。
// 旧子查询 JOIN session_messages（拆库后主库没有消息数据 —— 消息在每会话
// 独立库里，跨库 JOIN 不可能）。
func listTenantsForSender(db *sql.DB, senderID, currentChatID string) ([]web.UserChatWithPreview, error) {
	rows, err := db.Query(`
		SELECT DISTINCT t.id, t.chat_id, t.channel, t.last_active_at,
		       COALESCE((SELECT uc2.label FROM user_chats uc2
			         WHERE uc2.channel = t.channel AND uc2.chat_id = t.chat_id AND uc2.label != ''
			         ORDER BY uc2.rowid DESC LIMIT 1), '') AS label,
		       COALESCE(t.preview, '') AS preview
		FROM tenants t
		INNER JOIN user_chats uc ON t.channel = uc.channel AND t.chat_id = uc.chat_id
		WHERE uc.sender_id = ? AND t.channel != 'web' AND t.chat_id != '_shared'
		ORDER BY t.last_active_at DESC`, senderID)
	if err != nil {
		return nil, fmt.Errorf("list tenants for sender: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var result []web.UserChatWithPreview
	for rows.Next() {
		var tenantID int64
		var chatID, channel, lastActiveStr, label string
		var preview sql.NullString
		if err := rows.Scan(&tenantID, &chatID, &channel, &lastActiveStr, &label, &preview); err != nil {
			log.WithError(err).Warn("Failed to scan tenant row in listTenantsForSender")
			continue
		}
		if isInteractiveSubAgentTenant(channel, chatID) {
			continue
		}
		previewStr := preview.String
		if runes := []rune(previewStr); len(runes) > 80 {
			previewStr = string(runes[:80])
		}
		lastActive := parseTenantTime(lastActiveStr)
		result = append(result, web.UserChatWithPreview{
			ChatID:     chatID,
			Channel:    channel,
			Label:      displayLabelForTenant(channel, chatID, label),
			LastActive: lastActive.Format(time.RFC3339),
			Preview:    previewStr,
			IsCurrent:  chatID == currentChatID,
		})
	}
	return result, rows.Err()
}

type cliDirSessionsFile struct {
	Dir      string              `json:"dir"`
	Sessions []cliDirSessionFile `json:"sessions"`
}

type cliDirSessionFile struct {
	Name      string    `json:"name"`
	ChatID    string    `json:"chat_id"`
	CreatedAt time.Time `json:"created_at"`
}

func listCLIChatSessions(db *sql.DB, currentChatID string) ([]web.UserChatWithPreview, error) {
	tenantRows, err := listTenantsByChannel(db, "cli", currentChatID)
	if err != nil {
		return nil, err
	}
	tenantByChatID := make(map[string]web.UserChatWithPreview, len(tenantRows))
	for _, row := range tenantRows {
		tenantByChatID[row.ChatID] = row
	}

	localRows, err := listCLISessionsFromLocalStore(currentChatID, tenantByChatID)
	if err != nil {
		log.WithError(err).Warn("Failed to list CLI sessions from local store; falling back to tenant list")
		return tenantRows, nil
	}
	if len(localRows) == 0 {
		return tenantRows, nil
	}
	merged := make([]web.UserChatWithPreview, 0, len(localRows)+len(tenantRows))
	seen := make(map[string]bool, len(localRows))
	for _, row := range localRows {
		merged = append(merged, row)
		seen[row.ChatID] = true
	}
	for _, row := range tenantRows {
		if seen[row.ChatID] || isInteractiveSubAgentTenant("cli", row.ChatID) {
			continue
		}
		merged = append(merged, row)
	}
	sortUserChats(merged)
	return merged, nil
}

func listCLISessionsFromLocalStore(currentChatID string, tenantByChatID map[string]web.UserChatWithPreview) ([]web.UserChatWithPreview, error) {
	paths, err := filepath.Glob(filepath.Join(config.XbotHome(), "sessions", "*.json"))
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var rows []web.UserChatWithPreview
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var file cliDirSessionsFile
		if err := json.Unmarshal(data, &file); err != nil {
			continue
		}
		if shouldSkipWebCLISessionDir(file.Dir) {
			continue
		}
		for _, sess := range file.Sessions {
			if sess.ChatID == "" || seen[sess.ChatID] || isInteractiveSubAgentTenant("cli", sess.ChatID) {
				continue
			}
			seen[sess.ChatID] = true
			row := web.UserChatWithPreview{
				ChatID:     sess.ChatID,
				Channel:    "cli",
				Label:      displayLabelForCLILocalSession(sess, file.Dir),
				LastActive: sess.CreatedAt.Format(time.RFC3339),
				CreatedAt:  sess.CreatedAt.Format(time.RFC3339),
				IsCurrent:  sess.ChatID == currentChatID,
			}
			if tenant, ok := tenantByChatID[sess.ChatID]; ok {
				row.LastActive = tenant.LastActive
				row.Preview = tenant.Preview
				row.IsCurrent = tenant.IsCurrent
				if tenant.Label != "" {
					row.Label = tenant.Label
				}
				// Tenant rows carry the authoritative sort_order / created_at
				// (from user_chats); inherit them so cli rows share the same
				// uniform sort key as every other channel during pagination.
				row.SortOrder = tenant.SortOrder
				if tenant.CreatedAt != "" {
					row.CreatedAt = tenant.CreatedAt
				}
			}
			rows = append(rows, row)
		}
	}
	sortUserChats(rows)
	return rows, nil
}

func shouldSkipWebCLISessionDir(dir string) bool {
	if dir == "" {
		return true
	}
	// Skip Go test temp directories across platforms:
	//   Linux:   /tmp/Test<Name>/001
	//   macOS:   /var/folders/.../T/Test<Name>/001
	// Both contain a path segment starting with "Test" inside the system temp.
	return strings.Contains(dir, "/T/Test") || strings.Contains(dir, "/tmp/Test")
}

func displayLabelForCLILocalSession(sess cliDirSessionFile, dir string) string {
	if sess.Name != "" && sess.Name != "default" {
		return sess.Name
	}
	if base := filepath.Base(strings.TrimRight(dir, string(filepath.Separator))); base != "" && base != "." {
		return base
	}
	if dir != "" {
		return dir
	}
	return sess.ChatID
}

// sortUserChats orders chat rows by last-active descending.
//
// LastActive timestamps are RFC3339 strings that may carry MIXED timezone
// offsets (CLI-local sessions write "+08:00" offsets, server-side rows write
// "Z" UTC). Lexicographic string comparison is wrong across offsets:
// "2026-08-29T12:00:00+08:00" sorts after "2026-08-29T10:00:00Z" even though
// 04:00Z is 6 hours EARLIER than 10:00Z. Compare parsed time.Time values
// (parseTenantTime tolerates RFC3339/RFC3339Nano/legacy layouts; unparseable
// values become the zero time and sort last).
func sortUserChats(rows []web.UserChatWithPreview) {
	sort.SliceStable(rows, func(i, j int) bool {
		return parseTenantTime(rows[i].LastActive).After(parseTenantTime(rows[j].LastActive))
	})
}

// sortSessionTreeMains orders admin main sessions by the frontend sidebar's
// effective ordering: most recently active first (last_active desc), then
// pinned (sort_order > 0, ascending), then created_at ascending as a stable
// tiebreaker.
//
// The sidebar groups by time bucket (today → yesterday → earlier) — a
// last-active-desc ordering — NOT created-at-asc. Paginating by created_at asc
// put the OLDEST sessions on page one and pushed the current session to the
// last page.
//
// Starred is deliberately ignored — it is a frontend-only localStorage state
// the backend cannot page over.
//
// LastActive/CreatedAt are RFC3339 strings with MIXED timezone offsets
// (CLI-local "+08:00" vs server "Z") — lexicographic comparison mis-orders
// across offsets (see sortUserChats). Compare parsed time.Time values; equal
// instants expressed with different offsets tiebreak on SortOrder/CreatedAt.
// markCurrentSession sets IsCurrent on exactly the row the caller currently has
// selected. IsCurrent is a per-caller flag, so it can never be baked into a
// shared row set — it must be applied to the rows being returned.
//
// Regression this fixes (2026-10-27): row construction moved to a single
// listTenantsByChannels call that no longer receives currentChatID, so the flag
// silently became false everywhere. The web frontend (useSessionStore.ts:947)
// restores the active session from it, so cold start degraded to "select the
// first row". Menxia's probe: HEAD 82794d3b FAIL / d932b2e0 PASS.
func markCurrentSession(rows []web.UserChatWithPreview, current web.SessionSelector) {
	for i := range rows {
		rows[i].IsCurrent = rows[i].Channel == current.Channel && rows[i].ChatID == current.ChatID
	}
}

func sortSessionTreeMains(rows []web.UserChatWithPreview) {
	if len(rows) == 0 {
		return
	}
	// Pre-parse the timestamps ONCE.
	//
	// The comparator used to call parseTenantTime twice per comparison, and
	// parseTenantTime tries up to four layouts with time.Parse. Sorting 705 rows
	// is ~6,700 comparisons ⇒ ~13,400 parse calls ⇒ tens of thousands of
	// time.Parse attempts. That was a large share of the endpoint's 639ms p50.
	// Parsing once per row drops it to 1,410.
	type sortKey struct{ last, created time.Time }
	keys := make([]sortKey, len(rows))
	for i := range rows {
		keys[i] = sortKey{
			last:    parseTenantTime(rows[i].LastActive),
			created: parseTenantTime(rows[i].CreatedAt),
		}
	}

	idx := make([]int, len(rows))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		i, j := idx[a], idx[b]
		// Primary: last_active desc (matches the frontend time buckets).
		ti, tj := keys[i].last, keys[j].last
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		// Secondary: pinned first (sort_order > 0), then ascending.
		oi, oj := rows[i].SortOrder, rows[j].SortOrder
		gi, gj := 1, 1
		if oi > 0 {
			gi = 0
		}
		if oj > 0 {
			gj = 0
		}
		if gi != gj {
			return gi < gj
		}
		if oi != oj {
			return oi < oj
		}
		return keys[i].created.Before(keys[j].created)
	})

	// Apply the permutation in place using a scratch buffer.
	sorted := make([]web.UserChatWithPreview, len(rows))
	for i, j := range idx {
		sorted[i] = rows[j]
	}
	copy(rows, sorted)
}

func parseTenantTime(raw string) time.Time {
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02 15:04:05.999999999 -0700 MST",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t
		}
	}
	if idx := strings.Index(raw, " m="); idx > 0 {
		return parseTenantTime(raw[:idx])
	}
	log.WithField("raw", raw).Warn("Failed to parse last_active_at in listTenantsByChannel")
	return time.Time{}
}

func buildSessionTree(mains, subagents []web.UserChatWithPreview) web.SessionTreeResult {
	builder := newSessionTreeBuilder(len(mains))
	allSubagents := make([]web.UserChatWithPreview, 0, len(subagents))
	allSubagents = append(allSubagents, subagents...)
	for _, main := range mains {
		if rowLooksLikeSubAgent(main) {
			allSubagents = append(allSubagents, main)
			continue
		}
		builder.addMain(main)
	}
	normalized := make([]web.UserChatWithPreview, 0, len(allSubagents))
	for _, sa := range allSubagents {
		row, ok := normalizeSubAgentRow(sa, sa.Preview)
		if !ok {
			continue
		}
		normalized = append(normalized, row)
	}
	// Compute topological depth across normalized subagents so parents ALWAYS
	// attach before children even at depth >= 3 where grandchildren share a
	// flat root-prefixed key (e.g. "web:web-4/role:inst") and only carry their
	// direct parent via ParentChannel="agent", ParentChatID="web:web-4/parent:inst".
	byCanonKey := make(map[string]int, len(normalized))
	for i := range normalized {
		canon := sessionaddr.TrimAgentLayers(subAgentRowKey(normalized[i]))
		if canon != "" {
			if _, exists := byCanonKey[canon]; !exists {
				byCanonKey[canon] = i
			}
		}
	}
	depths := make([]int, len(normalized))
	var resolveDepth func(idx int, visiting map[int]bool) int
	resolveDepth = func(idx int, visiting map[int]bool) int {
		if depths[idx] > 0 {
			return depths[idx]
		}
		row := normalized[idx]
		d := agentTreeDepth(row)
		if row.ParentChannel == "agent" && row.ParentChatID != "" {
			parentCanon := sessionaddr.TrimAgentLayers(row.ParentChatID)
			if pIdx, ok := byCanonKey[parentCanon]; ok && pIdx != idx && !visiting[pIdx] {
				visiting[idx] = true
				pd := resolveDepth(pIdx, visiting)
				delete(visiting, idx)
				if pd+1 > d {
					d = pd + 1
				}
			}
		}
		depths[idx] = d
		return d
	}
	visiting := make(map[int]bool, 8)
	for i := range normalized {
		resolveDepth(i, visiting)
	}
	order := make([]int, len(normalized))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return depths[order[a]] < depths[order[b]]
	})
	sortedAgents := make([]web.UserChatWithPreview, len(normalized))
	for i, j := range order {
		sortedAgents[i] = normalized[j]
	}
	normalized = sortedAgents
	var orphans []web.UserChatWithPreview
	for _, sa := range normalized {
		sa.Channel = "agent"
		sa.Type = "agent"
		if !builder.attachAgent(sa) {
			orphans = append(orphans, sa)
		}
	}
	return web.SessionTreeResult{Sessions: builder.nodes, OrphanSubAgents: orphans}
}

func agentTreeDepth(row web.UserChatWithPreview) int {
	if row.ParentChannel == "agent" && row.ParentChatID != "" {
		parent := row.ParentChatID
		depth := 1
		for depth < 32 {
			info, ok := parseAgentTenantChatID(parent)
			if !ok {
				return depth
			}
			depth++
			if info.parentChannel != "agent" {
				return depth
			}
			parent = info.parentChatID
		}
		return depth
	}
	key := row.FullKey
	if key == "" {
		key = row.ChatID
	}
	depth := 0
	for depth < 32 {
		info, ok := parseAgentTenantChatID(key)
		if !ok {
			return depth
		}
		depth++
		if info.parentChannel != "agent" {
			return depth
		}
		key = info.parentChatID
	}
	return depth
}

func rowLooksLikeSubAgent(row web.UserChatWithPreview) bool {
	if row.Channel == "agent" || row.Type == "agent" || row.Type == "subagent" {
		return true
	}
	if row.Channel == "web" && isWebSubAgentChatID(row.ChatID) {
		return true
	}
	if (row.Role == "" && row.Instance == "") && (row.ForkKind != "" || row.ForkUpToHistoryID > 0 || row.LineageDepth > 0 || row.LineageRootID > 0) {
		return false
	}
	if (row.ParentChannel != "" && row.ParentChannel != "_shared") || (row.ParentChatID != "" && row.ParentChatID != "_shared") || row.Role != "" || row.Instance != "" {
		return true
	}
	fullKey := row.FullKey
	if fullKey == "" {
		fullKey = row.ChatID
	}
	_, ok := parseAgentTenantChatID(fullKey)
	return ok
}

func canSynthesizeSessionTreeParent(sa web.UserChatWithPreview) bool {
	if sa.ParentChannel == "" || sa.ParentChatID == "" {
		return false
	}
	if sa.ParentChannel == "cli" {
		return looksLikeCLIChatID(sa.ParentChatID)
	}
	if sa.ParentChannel == "web" {
		return !isWebSubAgentChatID(sa.ParentChatID)
	}
	return false
}

func synthesizedParentRow(sa web.UserChatWithPreview) web.UserChatWithPreview {
	label := displayLabelForTenant(sa.ParentChannel, sa.ParentChatID, "")
	return web.UserChatWithPreview{
		ChatID:     sa.ParentChatID,
		Channel:    sa.ParentChannel,
		Label:      label,
		LastActive: sa.LastActive,
		Preview:    "",
		Type:       "main",
		Synthetic:  true,
	}
}

type sessionTreeNodeRef struct {
	channel   string
	chatID    string
	mainIndex int
	childPath []int
}

type sessionTreeBuilder struct {
	nodes             []web.SessionTreeNode
	aliases           map[string]sessionTreeNodeRef
	ambiguousAliases  map[string]bool
	fallbackAliases   map[string]sessionTreeNodeRef
	ambiguousFallback map[string]bool
}

func newSessionTreeBuilder(capacity int) *sessionTreeBuilder {
	return &sessionTreeBuilder{
		nodes:             make([]web.SessionTreeNode, 0, capacity),
		aliases:           make(map[string]sessionTreeNodeRef, capacity*2),
		ambiguousAliases:  make(map[string]bool),
		fallbackAliases:   make(map[string]sessionTreeNodeRef),
		ambiguousFallback: make(map[string]bool),
	}
}

func (b *sessionTreeBuilder) addMain(main web.UserChatWithPreview) *web.UserChatWithPreview {
	main.Type = "main"
	if main.Channel == "" {
		main.Channel = "web"
	}
	b.nodes = append(b.nodes, web.SessionTreeNode{UserChatWithPreview: main})
	idx := len(b.nodes) - 1
	b.indexMain(idx)
	return &b.nodes[idx].UserChatWithPreview
}

func (b *sessionTreeBuilder) indexMain(idx int) {
	node := &b.nodes[idx].UserChatWithPreview
	ref := sessionTreeNodeRef{channel: node.Channel, chatID: node.ChatID, mainIndex: idx}
	b.setAlias(sessionTreeKey(node.Channel, node.ChatID), ref)
	for _, key := range sessionTreeFallbackKeys(node.Channel, node.ChatID) {
		if existing, ok := b.fallbackAliases[key]; ok && !sameSessionTreeRef(existing, ref) {
			b.ambiguousFallback[key] = true
			continue
		}
		b.fallbackAliases[key] = ref
	}
}

func (b *sessionTreeBuilder) attachAgent(agent web.UserChatWithPreview) bool {
	parent, ok := b.resolveParent(agent)
	if !ok {
		return false
	}
	parentNode := b.nodeForRef(parent)
	if parentNode == nil {
		return false
	}
	agent.ParentChannel = parent.channel
	agent.ParentChatID = parent.chatID
	parentNode.Children = append(parentNode.Children, agent)
	b.indexAgent(parent, len(parentNode.Children)-1)
	return true
}

func (b *sessionTreeBuilder) indexAgent(parent sessionTreeNodeRef, childIndex int) {
	node := b.nodeForRef(parent)
	if node == nil || childIndex < 0 || childIndex >= len(node.Children) {
		return
	}
	child := &node.Children[childIndex]
	path := append([]int(nil), parent.childPath...)
	path = append(path, childIndex)
	ref := sessionTreeNodeRef{channel: "agent", chatID: child.ChatID, mainIndex: parent.mainIndex, childPath: path}
	b.setAlias(sessionTreeKey("agent", child.ChatID), ref)
	if canon := sessionaddr.TrimAgentLayers(child.ChatID); canon != "" && canon != child.ChatID {
		b.setAlias(sessionTreeKey("agent", canon), ref)
	}
	if child.FullKey != "" {
		b.setAlias(sessionTreeKey("agent", child.FullKey), ref)
		if canon := sessionaddr.TrimAgentLayers(child.FullKey); canon != "" && canon != child.FullKey {
			b.setAlias(sessionTreeKey("agent", canon), ref)
		}
	}
}

func (b *sessionTreeBuilder) setAlias(key string, ref sessionTreeNodeRef) {
	if existing, ok := b.aliases[key]; ok && !sameSessionTreeRef(existing, ref) {
		b.ambiguousAliases[key] = true
		return
	}
	b.aliases[key] = ref
}

func (b *sessionTreeBuilder) resolveParent(agent web.UserChatWithPreview) (sessionTreeNodeRef, bool) {
	// An existing agent node is authoritative when ParentChannel == "agent".
	// Check lookupAgent FIRST, and only fall back to lookupMainParent for root
	// mirrors (e.g. "agent:web:web-4" or "agent:cli:/repo:name"), NEVER for a
	// subagent-shaped target like legacy ("web", "web-4/court.shoufu:main").
	if agent.ParentChannel == "agent" {
		if parent, ok := b.lookupAgent(agent.ParentChatID); ok {
			return parent, true
		}
		if address, ok := sessionaddr.Parse(agent.ParentChatID); ok && !isInteractiveSubAgentTenant(address.Channel, address.ChatID) {
			if root, exists := b.lookupMainParent(address.Channel, address.ChatID); exists {
				return root, true
			}
		}
	}
	_, childAddress := parseAgentTenantChatID(agent.ParentChatID)
	_, liveAlias := b.lookupAgent(agent.ParentChatID)
	if agent.ParentChannel == "agent" && !childAddress && !liveAlias {
		parent := sessionaddr.NormalizeStoredParent(sessionaddr.Key(agent.ParentChannel, agent.ParentChatID))
		if address, ok := sessionaddr.Parse(parent); ok {
			agent.ParentChannel, agent.ParentChatID = address.Channel, address.ChatID
		}
	}

	if agent.ParentChannel == "agent" {
		return b.resolveAgentParent(agent.ParentChatID, agent.LastActive)
	}
	if parent, ok := b.lookupMainParent(agent.ParentChannel, agent.ParentChatID); ok {
		return parent, true
	}
	if !canSynthesizeSessionTreeParent(agent) {
		return sessionTreeNodeRef{}, false
	}
	node := b.addMain(synthesizedParentRow(agent))
	return sessionTreeNodeRef{channel: node.Channel, chatID: node.ChatID, mainIndex: len(b.nodes) - 1}, true
}

func (b *sessionTreeBuilder) resolveAgentParent(agentChatID, lastActive string) (sessionTreeNodeRef, bool) {
	if parent, ok := b.lookupAgent(agentChatID); ok {
		return parent, true
	}
	parent, ok := normalizeSubAgentRow(web.UserChatWithPreview{
		ChatID:     agentChatID,
		Channel:    "agent",
		LastActive: lastActive,
		Synthetic:  true,
	}, "")
	if !ok {
		return sessionTreeNodeRef{}, false
	}
	parent.Synthetic = true
	if !b.attachAgent(parent) {
		return sessionTreeNodeRef{}, false
	}
	return b.lookupAgent(agentChatID)
}

func (b *sessionTreeBuilder) lookupAgent(chatID string) (sessionTreeNodeRef, bool) {
	for _, candidate := range []string{chatID, sessionaddr.TrimAgentLayers(chatID)} {
		if candidate == "" {
			continue
		}
		key := sessionTreeKey("agent", candidate)
		if b.ambiguousAliases[key] {
			return sessionTreeNodeRef{}, false
		}
		if ref, ok := b.aliases[key]; ok {
			return ref, true
		}
	}
	return sessionTreeNodeRef{}, false
}

func (b *sessionTreeBuilder) lookupMainParent(channel, chatID string) (sessionTreeNodeRef, bool) {
	key := sessionTreeKey(channel, chatID)
	if !b.ambiguousAliases[key] {
		if ref, ok := b.aliases[key]; ok {
			return ref, true
		}
	}
	if b.ambiguousAliases[key] {
		return sessionTreeNodeRef{}, false
	}
	explicitChannel, explicitChatID, hasExplicit := splitQualifiedSessionKey(chatID)
	if hasExplicit {
		explicitKey := sessionTreeKey(explicitChannel, explicitChatID)
		if b.ambiguousAliases[explicitKey] {
			return sessionTreeNodeRef{}, false
		}
		if ref, ok := b.aliases[explicitKey]; ok {
			return ref, true
		}
		channel = explicitChannel
		chatID = explicitChatID
	}
	for _, key := range sessionTreeFallbackKeys(channel, chatID) {
		if b.ambiguousFallback[key] {
			continue
		}
		if ref, ok := b.fallbackAliases[key]; ok {
			return ref, true
		}
	}
	return sessionTreeNodeRef{}, false
}

func (b *sessionTreeBuilder) nodeForRef(ref sessionTreeNodeRef) *web.UserChatWithPreview {
	if ref.mainIndex < 0 || ref.mainIndex >= len(b.nodes) {
		return nil
	}
	node := &b.nodes[ref.mainIndex].UserChatWithPreview
	for _, idx := range ref.childPath {
		if idx < 0 || idx >= len(node.Children) {
			return nil
		}
		node = &node.Children[idx]
	}
	return node
}

func sameSessionTreeRef(a, b sessionTreeNodeRef) bool {
	if a.channel != b.channel || a.chatID != b.chatID || a.mainIndex != b.mainIndex || len(a.childPath) != len(b.childPath) {
		return false
	}
	for i := range a.childPath {
		if a.childPath[i] != b.childPath[i] {
			return false
		}
	}
	return true
}

func looksLikeCLIChatID(chatID string) bool {
	workDir, name := parseCLIChatID(chatID)
	return looksLikeWorkDir(workDir) || name != "default"
}

func sessionTreeFallbackKeys(channel, chatID string) []string {
	if channel == "" {
		channel = "web"
	}
	keys := []string{}
	if channel == "cli" {
		name := cliSessionNameFromChatID(chatID)
		if name != "" && name != "default" {
			keys = append(keys, sessionTreeKey(channel, name))
		}
	}
	return keys
}

func cliSessionNameFromChatID(chatID string) string {
	idx := strings.LastIndex(chatID, ":")
	if idx <= 0 || idx == len(chatID)-1 {
		return chatID
	}
	return chatID[idx+1:]
}

func splitQualifiedSessionKey(value string) (channel, chatID string, ok bool) {
	idx := strings.Index(value, ":")
	if idx <= 0 || idx == len(value)-1 {
		return "", "", false
	}
	channel = value[:idx]
	for _, r := range channel {
		if (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return "", "", false
		}
	}
	return channel, value[idx+1:], true
}

func sessionTreeKey(channel, chatID string) string {
	if channel == "" {
		channel = "web"
	}
	return sessionaddr.Key(channel, chatID)
}

type agentTenantInfo struct {
	parentChannel string
	parentChatID  string
	role          string
	instance      string
}

func normalizeSubAgentRow(row web.UserChatWithPreview, preview string) (web.UserChatWithPreview, bool) {
	fullKey := row.FullKey
	if fullKey == "" {
		fullKey = row.ChatID
	}
	explicitParentChannel := row.ParentChannel
	explicitParentChatID := row.ParentChatID
	info, ok := parseAgentTenantChatID(fullKey)
	if !ok {
		return web.UserChatWithPreview{}, false
	}
	row.Channel = "agent"
	row.Type = "agent"
	row.ChatID = fullKey
	row.FullKey = fullKey
	row.Role = info.role
	row.Instance = info.instance
	row.ParentChannel = info.parentChannel
	row.ParentChatID = info.parentChatID
	if explicitParentChannel == "agent" && explicitParentChatID != "" {
		row.ParentChannel = explicitParentChannel
		row.ParentChatID = explicitParentChatID
	}
	row.Historical = !row.Running
	row.Label = subAgentDisplayLabel(row.Role, row.Instance, preview)
	return row, true
}

func subAgentRowKey(row web.UserChatWithPreview) string {
	if row.FullKey != "" {
		return row.FullKey
	}
	return row.ChatID
}

// upsertSubAgentRow 在 rows 里插入/更新一行子代理记录。
//
// 2026-11-09 性能修复：旧实现用 `seen map[string]bool` + **线性扫描 rows** 找命中行，
// 并且每次比较都重算 subAgentRowKey（字符串）。471 个子代理 × 数百行 = 十几万次
// 字符串操作，是 /api/session-tree 1-3s 的主要来源之一。改为 `index map[string]int`
// （key → 行下标），命中即 O(1) 原地更新，缺失则 append 并登记新下标。
// 注意：index 存的是下标而非指针，append 触发的底层数组扩容不会让它失效。
func upsertSubAgentRow(rows []web.UserChatWithPreview, index map[string]int, parentChannel string, s agent.InteractiveSessionInfo) []web.UserChatWithPreview {
	row := subAgentRowFromInteractiveSession(parentChannel, s)
	key := subAgentRowKey(row)
	canon := sessionaddr.TrimAgentLayers(key)
	if i, ok := index[key]; ok && i < len(rows) {
		lastActive := rows[i].LastActive
		rows[i] = row
		rows[i].LastActive = lastActive
		if canon != "" {
			index[canon] = i
		}
		return rows
	}
	if canon != "" && canon != key {
		if i, ok := index[canon]; ok && i < len(rows) {
			lastActive := rows[i].LastActive
			rows[i] = row
			rows[i].LastActive = lastActive
			index[key] = i
			return rows
		}
	}
	idx := len(rows)
	index[key] = idx
	if canon != "" {
		index[canon] = idx
	}
	return append(rows, row)
}

func subAgentRowFromInteractiveSession(parentChannel string, s agent.InteractiveSessionInfo) web.UserChatWithPreview {
	chatID := s.Key
	if chatID == "" {
		chatID = fmt.Sprintf("%s:%s/%s", parentChannel, s.ChatID, s.Role)
		if s.Instance != "" {
			chatID += ":" + s.Instance
		}
	}
	row, ok := normalizeSubAgentRow(web.UserChatWithPreview{
		ChatID:     chatID,
		FullKey:    chatID,
		Channel:    "agent",
		Label:      subAgentDisplayLabel(s.Role, s.Instance, s.Preview),
		LastActive: time.Now().Format(time.RFC3339),
		Preview:    s.Preview,
		Running:    s.Running,
	}, s.Preview)
	if !ok {
		return web.UserChatWithPreview{}
	}
	row.Running = s.Running
	row.Historical = false
	if s.ParentChannel != "" && s.ParentChatID != "" {
		if s.ParentChannel == "web" && isWebSubAgentChatID(s.ParentChatID) {
			row.ParentChannel = "agent"
			row.ParentChatID = sessionaddr.Key("web", s.ParentChatID)
		} else {
			row.ParentChannel = s.ParentChannel
			row.ParentChatID = s.ParentChatID
		}
	}
	return row
}

func subAgentRowBelongsToAllowedWebParent(row web.UserChatWithPreview, allowedWebParents map[string]bool) bool {
	parentChannel := row.ParentChannel
	parentChatID := row.ParentChatID
	for depth := 0; depth < 32; depth++ {
		if parentChannel == "web" {
			return allowedWebParents[parentChatID]
		}
		if parentChannel != "agent" {
			return false
		}
		info, ok := parseAgentTenantChatID(parentChatID)
		if !ok {
			return false
		}
		parentChannel = info.parentChannel
		parentChatID = info.parentChatID
	}
	return false
}

func parseAgentTenantChatID(chatID string) (agentTenantInfo, bool) {
	slash := strings.LastIndex(chatID, "/")
	if slash <= 0 || slash == len(chatID)-1 {
		return agentTenantInfo{}, false
	}
	parent := chatID[:slash]
	roleInstance := chatID[slash+1:]
	colon := strings.LastIndex(roleInstance, ":")
	role := roleInstance
	instance := ""
	if colon > 0 && colon < len(roleInstance)-1 {
		role = roleInstance[:colon]
		instance = roleInstance[colon+1:]
	}
	channelSep := strings.Index(parent, ":")
	if channelSep <= 0 || channelSep == len(parent)-1 {
		return agentTenantInfo{}, false
	}
	return agentTenantInfo{
		parentChannel: parent[:channelSep],
		parentChatID:  parent[channelSep+1:],
		role:          role,
		instance:      instance,
	}, true
}

func subAgentDisplayLabel(role, instance, _ string) string {
	base := role
	if base == "" {
		base = instance
	}
	if base == "" {
		base = "SubAgent"
	}
	if instance != "" {
		return base + "/" + instance
	}
	return base
}

func isWebSubAgentChatID(chatID string) bool {
	if strings.HasPrefix(chatID, "/") {
		return false
	}
	slash := strings.LastIndex(chatID, "/")
	if slash <= 0 || slash == len(chatID)-1 {
		return false
	}
	tail := chatID[slash+1:]
	colon := strings.Index(tail, ":")
	return colon > 0 && colon < len(tail)-1
}

func isInteractiveSubAgentTenant(channel, chatID string) bool {
	if channel == "agent" || strings.HasPrefix(chatID, "agent:") {
		return true
	}
	if channel == "web" && isWebSubAgentChatID(chatID) {
		return true
	}
	if _, ok := parseAgentTenantChatID(chatID); ok {
		return true
	}
	prefix := channel + ":"
	return strings.HasPrefix(chatID, prefix) && strings.Contains(chatID[len(prefix):], "/")
}

func displayLabelForTenant(channel, chatID, label string) string {
	if label != "" {
		return label
	}
	if channel != "cli" {
		return chatID
	}
	workDir, name := parseCLIChatID(chatID)
	if name == "" || name == "default" {
		if base := filepath.Base(strings.TrimRight(workDir, string(filepath.Separator))); base != "" && base != "." {
			return base
		}
		return workDir
	}
	return name
}

func parseCLIChatID(chatID string) (workDir, sessionName string) {
	idx := strings.LastIndex(chatID, ":")
	if idx <= 0 || idx == len(chatID)-1 {
		return chatID, "default"
	}
	prefix := chatID[:idx]
	suffix := chatID[idx+1:]
	if !looksLikeWorkDir(prefix) {
		return chatID, "default"
	}
	return prefix, suffix
}

func looksLikeWorkDir(s string) bool {
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, ".") || strings.HasPrefix(s, "~") {
		return true
	}
	return len(s) >= 3 && s[1] == ':' && (s[2] == '\\' || s[2] == '/')
}

// buildFeishuSettingsCallbacks builds SettingsCallbacks for Feishu using shared builders.
func buildFeishuSettingsCallbacks(cfg *config.Config, ag *agent.Agent) feishu.SettingsCallbacks {
	rc := runnerCallbacks(cfg)
	llmc := llmCallbacks(ag)

	return feishu.SettingsCallbacks{
		// LLM basic callbacks
		LLMList:               llmc.LLMList,
		LLMSet:                llmc.LLMSet,
		LLMGetMaxContext:      llmc.LLMGetMaxContext,
		LLMSetMaxContext:      llmc.LLMSetMaxContext,
		LLMGetMaxOutputTokens: llmc.LLMGetMaxOutputTokens,
		LLMSetMaxOutputTokens: llmc.LLMSetMaxOutputTokens,
		LLMGetThinkingMode:    llmc.LLMGetThinkingMode,
		LLMSetThinkingMode:    llmc.LLMSetThinkingMode,

		// LLM config (Feishu-specific — uses channel.Subscription directly)
		LLMGetConfig: func(senderID string) (provider, baseURL, model string, ok bool) {
			return "", "", "", false
		},
		LLMSetConfig: func(senderID, provider, baseURL, apiKey, model string, maxOutputTokens int, thinkingMode string) error {
			return fmt.Errorf("not supported in server mode")
		},
		LLMDelete: func(senderID string) error {
			return fmt.Errorf("not supported in server mode")
		},

		// Subscription management — single operator (multi-user removal): the
		// sender dimension IS the operator dimension after v63 migration.
		LLMListSubscriptions: func(senderID string) ([]channel.Subscription, error) {
			svc := ag.LLMFactory().GetSubscriptionSvc()
			subs, err := svc.List(senderID)
			if err != nil {
				return nil, err
			}
			result := make([]channel.Subscription, len(subs))
			for i, s := range subs {
				result[i] = subToChannel(s)
			}
			return result, nil
		},
		LLMGetDefaultSubscription: func(senderID string) (*channel.Subscription, error) {
			svc := ag.LLMFactory().GetSubscriptionSvc()
			sub, err := svc.GetDefault(senderID)
			if err != nil || sub == nil {
				return nil, err
			}
			// Return raw APIKey (not masked) — this is used for editing,
			// and matches the original master behavior.
			ch := channel.Subscription{
				ID: sub.ID, Name: sub.Name, Provider: sub.Provider,
				BaseURL: sub.BaseURL, APIKey: sub.APIKey,
				Model: sub.Model, Active: sub.IsDefault, Enabled: sub.Enabled,
				MaxOutputTokens: sub.MaxOutputTokens, ThinkingMode: sub.ThinkingMode,
			}
			return &ch, nil
		},
		LLMAddSubscription: func(senderID string, sub *channel.Subscription) error {
			svc := ag.LLMFactory().GetSubscriptionSvc()
			newSub := &common.LLMSubscription{
				SenderID: senderID,
				Name:     sub.Name,
				Provider: sub.Provider,
				BaseURL:  sub.BaseURL,
				APIKey:   sub.APIKey,
				Model:    sub.Model,
			}
			// If user has no default subscription yet, auto-set the first one.
			existing, _ := svc.List(senderID)
			if len(existing) == 0 {
				newSub.IsDefault = true
			}
			if err := svc.Add(newSub); err != nil {
				return err
			}
			ag.LLMFactory().InvalidateSender(senderID)
			ag.LLMFactory().InvalidateSubscription(newSub.ID)
			return nil
		},
		LLMRemoveSubscription: func(id string) error {
			svc := ag.LLMFactory().GetSubscriptionSvc()
			sub, err := svc.Get(id)
			if err != nil {
				return err
			}
			// Remove cascades: deletes subscription_models + user_default_model
			// (if pointing to this sub) in a single transaction.
			if err := svc.Remove(id); err != nil {
				return err
			}
			// Clear stale tenant entries pointing to the deleted subscription.
			// Without this, every ResolveLLM call wastes cycles looking up a
			// non-existent subscription before falling back to system default.
			if ts := ag.LLMFactory().GetTenantSvc(); ts != nil {
				if err := ts.ClearSubscriptionFromTenants(id); err != nil {
					log.WithError(err).WithField("sub_id", id).Warn("Failed to clear tenant subscription references")
				}
			}
			ag.LLMFactory().InvalidateSender(sub.SenderID)
			ag.LLMFactory().InvalidateSubscription(sub.ID)
			return nil
		},
		LLMSetDefaultSubscription: func(id string) error {
			svc := ag.LLMFactory().GetSubscriptionSvc()
			if err := svc.SetDefault(id); err != nil {
				return err
			}
			sub, err := svc.Get(id)
			if err == nil && sub != nil {
				// Use InvalidateSender to preserve per-session entries.
				// Invalidate() would wipe every session's LLM override.
				ag.LLMFactory().InvalidateSender(sub.SenderID)
				ag.LLMFactory().InvalidateSubscription(sub.ID)
				_ = ag.LLMFactory().SwitchSubscription(sub.SenderID, sub, "")
			}
			return nil
		},
		LLMRenameSubscription: func(id, name string) error {
			return ag.LLMFactory().GetSubscriptionSvc().Rename(id, name)
		},
		LLMSetSubscriptionEnabled: func(id string, enabled bool) error {
			svc := ag.LLMFactory().GetSubscriptionSvc()
			if err := svc.SetSubscriptionEnabled(id, enabled); err != nil {
				return err
			}
			// Invalidate cache so the change takes effect immediately.
			sub, err := svc.Get(id)
			if err == nil && sub != nil {
				ag.LLMFactory().InvalidateSender(sub.SenderID)
				ag.LLMFactory().InvalidateSubscription(sub.ID)
			}
			return nil
		},

		LLMUpdateSubscription: func(id string, sub *channel.Subscription) error {
			svc := ag.LLMFactory().GetSubscriptionSvc()
			existing, err := svc.Get(id)
			if err != nil {
				return err
			}
			existing.Name = sub.Name
			// Masked-key protection: never overwrite credential fields with masked values.
			// This matches the updateSubscription RPC handler in rpc_table.go.
			if sub.Provider != "" && !strings.Contains(sub.Provider, "****") {
				existing.Provider = sub.Provider
			}
			if sub.BaseURL != "" && !strings.Contains(sub.BaseURL, "****") {
				existing.BaseURL = sub.BaseURL
			}
			if sub.APIKey != "" && !strings.HasSuffix(sub.APIKey, "****") {
				existing.APIKey = sub.APIKey
			}
			if err := svc.Update(existing); err != nil {
				return err
			}
			ag.LLMFactory().InvalidateSender(existing.SenderID)
			ag.LLMFactory().InvalidateSubscription(existing.ID)
			return nil
		},

		// Model tier — per-user, stored in user_settings DB (same pattern as
		// thinking_mode). No global config fallback — tier is purely per-user.
		LLMGetModelTier: func(senderID, tier string) (subID, model string) {
			return ag.GetUserTierModel(senderID, tier)
		},
		LLMSetModelTier: func(senderID, tier, subID, model string) error {
			return ag.SetUserTierModel(senderID, tier, subID, model)
		},
		LLMListAllModels: func(senderID string) []protocol.ModelEntry {
			// Subscriptions are bound to the canonical user_id (v45+); a Feishu
			// identity (ou_xxx) linked to the admin user must see the SAME
			// subscriptions as web/cli — resolve canonical user like the RPC layer.
			return canonicalModelEntries(ag, senderID)
		},

		// Context mode
		ContextModeGet: func() string {
			return ag.GetContextMode()
		},
		ContextModeSet: func(mode string) error {
			return ag.SetContextMode(mode)
		},

		// Metrics
		MetricsGet: func() string {
			return agent.GlobalMetrics.Snapshot().FormatMarkdown()
		},

		// Runner callbacks
		RunnerList:       rc.RunnerList,
		RunnerCreate:     rc.RunnerCreate,
		RunnerDelete:     rc.RunnerDelete,
		RunnerConnectCmd: rc.RunnerConnectCmd,
		RunnerSessionGet: rc.RunnerSessionGet,
		RunnerSessionSet: rc.RunnerSessionSet,

		// Memory
		MemoryClear: func(senderID, chatID, targetType string) error {
			return ag.MultiSession().ClearMemory(context.Background(), "feishu", chatID, targetType, senderID)
		},
		MemoryGetStats: func(senderID, chatID string) map[string]string {
			return ag.MultiSession().GetMemoryStats(context.Background(), "feishu", chatID, senderID)
		},
	}
}

// shareToProtocol converts a storage row into the wire contract. The two types
// stay separate on purpose: the wire contract must not drag storage concerns
// (or a storage import) into channel/web.
func shareToProtocol(a *common.SharedArtifact) *protocol.SharedArtifact {
	if a == nil {
		return nil
	}
	return &protocol.SharedArtifact{
		Token:       a.Token,
		PluginID:    a.PluginID,
		ContentType: a.ContentType,
		Payload:     a.Payload,
		Title:       a.Title,
		CreatedAt:   a.CreatedAt,
		CreatedBy:   a.CreatedBy,
		ExpiresAt:   a.ExpiresAt,
		RevokedAt:   a.RevokedAt,
	}
}

// ---------------------------------------------------------------------------
// Fold view（docs/plan-history-fold-windowing.md §3.2 D2）：区域段取回
// ---------------------------------------------------------------------------

const (
	// DefaultHistoryRegionRequest = POST /api/regions 未指定 region_limit 时
	// 单次返回的区域数（= 与初始窗口 HistoryRegionWindow 同量级）。
	DefaultHistoryRegionRequest = 100
	// MaxHistoryRegionRequest = 单次请求服务端返回的区域数**硬上限**（R3：巨型
	// 区域段单次过大）。客户端传多大都被钳到这里。
	MaxHistoryRegionRequest = 100
)

// legacySyntheticPairRepair 为折叠视图的按需取回端点（/api/regions、
// /api/iteration_detail）补 Fix A 之前旧数据缺的注入型工具：pre_turn_end /
// bg task / cron 这类工具对落进了 session_messages，但旧代码下
// iteration_history 的 tools JSON 永远缺它（注入发生在迭代快照落库之后，
// 2026-09-30 chat_D3D0 turn 19 事故）。从 session_messages 的工具对按注入
// 时间戳锚定补回 —— 锚定/去重与 View 主路径（channel.MergeSyntheticToolPairs）
// 同一实现：主快照与本段对同一 recs 合并出同一 tools JSON ⇒ 区域边界与
// pill 详情两侧渲染一致。
//
// 新数据（Fix A 已把工具持久化进 tools JSON）经 (name, detail) 去重自动
// 短路 —— 零合并零改动，copy-on-write 返回原切片。
//
// 错误冒泡（绝不静默降级）：修复查询失败让端点显式失败，而不是返回与主
// 快照不一致的未修复段。
func legacySyntheticPairRepair(svc storage.SessionStore, tenantID int64, turnID uint64, recs []common.IterationRecord) ([]common.IterationRecord, error) {
	rows, err := svc.GetSyntheticPairRowsByTurn(tenantID, turnID)
	if err != nil {
		return nil, err
	}
	pairs := channel.CollectSyntheticToolPairs(rows, channel.BuildToolResults(rows))
	if len(pairs) == 0 {
		return recs, nil
	}
	anchors, err := svc.GetIterationAnchorsByTurn(tenantID, turnID)
	if err != nil {
		return nil, err
	}
	return channel.MergeSyntheticPairsIntoSegment(recs, pairs, anchors), nil
}

// historyRegionSegment 从「严格早于 beforeIter 的迭代记录（升序）」中取**尾部**
// regionLimit 个展示区域组成的段，返回 (段内迭代, 段外更早区域数)。
//
// 语义（方案 §3.2）：
//   - 区域总数 ≤ regionLimit ⇒ 全部返回 + regionsBefore=0（已到该 turn 头部）；
//   - 否则取尾部 regionLimit 个区域，regionsBefore = 总数 - regionLimit。
//
// 区域原子：切分按**区域覆盖的迭代个数之和**取下标（与 channel.RegionWindow 同一
// 手法），任何输入下都严格落在区域边界上 —— 绝不从折叠工具组中间切开。
// 段内迭代为**轻字段形态**（MapIterationRecord(rec, channel.FoldToolsForRecord(rec))，ToolsFolded 标记），
// 详情由 /api/iteration_detail 按需补齐。
//
// regionLimit <= 0 ⇒ DefaultHistoryRegionRequest；> MaxHistoryRegionRequest ⇒ 钳到上限。
func historyRegionSegment(recs []common.IterationRecord, regionLimit int) ([]protocol.HistoryIteration, int) {
	limit := regionLimit
	if limit <= 0 {
		limit = DefaultHistoryRegionRequest
	}
	if limit > MaxHistoryRegionRequest {
		limit = MaxHistoryRegionRequest
	}
	if len(recs) == 0 {
		return nil, 0
	}
	runs := channel.RegionRuns(recs)
	if len(runs) <= limit {
		return foldHistoryIterations(recs), 0
	}
	start := 0
	for _, run := range runs[:len(runs)-limit] {
		start += run.IterationCount
	}
	return foldHistoryIterations(recs[start:]), len(runs) - limit
}

// foldHistoryIterations 把一段记录映射为折叠视图的迭代形态（轻字段 + ToolsFolded）。
func foldHistoryIterations(recs []common.IterationRecord) []protocol.HistoryIteration {
	out := make([]protocol.HistoryIteration, 0, len(recs))
	for _, rec := range recs {
		out = append(out, channel.MapIterationRecord(rec, channel.FoldToolsForRecord(rec)))
	}
	return out
}
