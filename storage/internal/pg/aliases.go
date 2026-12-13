package pg

// Contract/type aliases: the canonical definitions live in storage/common, so
// the PG implementation can keep using the same short names it always did
// without importing a sibling backend.

import common "xbot/storage/common"

type Storage = common.Storage
type SessionStore = common.SessionStore
type TenantBackend = common.TenantBackend
type TenantStore = common.TenantStore
type TenantLineageStore = common.TenantLineageStore
type HistorySequenceSeeder = common.HistorySequenceSeeder
type TenantLineage = common.TenantLineage

const (
	VisibilityNormal         = common.VisibilityNormal
	VisibilitySide           = common.VisibilitySide
	VisibilityRewindArchived = common.VisibilityRewindArchived
	VisibilityTombstone      = common.VisibilityTombstone

	ForkKindNone           = common.ForkKindNone
	ForkKindFork           = common.ForkKindFork
	ForkKindSide           = common.ForkKindSide
	ForkKindRewind         = common.ForkKindRewind
	ForkKindRewindArchived = common.ForkKindRewindArchived
)

type MemoryStore = common.MemoryStore
type AgentMemoryStore = common.AgentMemoryStore
type CronStore = common.CronStore
type WebAuthStore = common.WebAuthStore
type WebUserInfo = common.WebUserInfo
type SubscriptionBackend = common.SubscriptionBackend
type ConfigStore = common.ConfigStore
type PushTarget = common.PushTarget
type PushStore = common.PushStore
type OAuthToken = common.OAuthToken
type OAuthTokenStore = common.OAuthTokenStore
type InteractiveAgentStore = common.InteractiveAgentStore
type HistoryEntry = common.HistoryEntry

type HistoryRecordType = common.HistoryRecordType
type HistoryRecord = common.HistoryRecord
type ReplayResult = common.ReplayResult
type IterationRecord = common.IterationRecord
type UsageBucket = common.UsageBucket
type CronJob = common.CronJob
type LLMSubscription = common.LLMSubscription
type SubscriptionModel = common.SubscriptionModel
type UserDefaultModel = common.UserDefaultModel
type PerModelConfig = common.PerModelConfig
type TenantInfo = common.TenantInfo
type TenantDBInfo = common.TenantDBInfo
type UserChatWithPreview = common.UserChatWithPreview
type PendingResume = common.PendingResume
type SharedArtifact = common.SharedArtifact
type UserTokenUsage = common.UserTokenUsage
type DailyTokenUsage = common.DailyTokenUsage
type InteractiveAgentRecord = common.InteractiveAgentRecord
type AgentActivity = common.AgentActivity
type SessionAgentItem = common.SessionAgentItem
type SessionAgentsQuery = common.SessionAgentsQuery
type SessionAgentsPage = common.SessionAgentsPage
type BackgroundTaskStore = common.BackgroundTaskStore
type BackgroundTaskRecord = common.BackgroundTaskRecord
type BackgroundTaskListQuery = common.BackgroundTaskListQuery
type BackgroundTaskPage = common.BackgroundTaskPage
type LLMFileStore = common.LLMFileStore
type LLMFileHandle = common.LLMFileHandle
type GroupStore = common.GroupStore
type ActivityStore = common.ActivityStore
type RunnerStore = common.RunnerStore
type MailboxStore = common.MailboxStore
type MailboxItem = common.MailboxItem
type MailboxDestination = common.MailboxDestination
type SessionCatalogStore = common.SessionCatalogStore
type SessionCatalogKey = common.SessionCatalogKey
type SessionCatalogEntry = common.SessionCatalogEntry
type SessionCatalogCursor = common.SessionCatalogCursor
type SessionCatalogProjectStat = common.SessionCatalogProjectStat
type SessionCatalogListQuery = common.SessionCatalogListQuery
type SessionCatalogListResult = common.SessionCatalogListResult
type SessionCatalogSearchQuery = common.SessionCatalogSearchQuery
type SessionCatalogSearchHit = common.SessionCatalogSearchHit
type SessionMessageMatch = common.SessionMessageMatch
type SessionPeekMessage = common.SessionPeekMessage
type TimelineStore = common.TimelineStore
type TimelineBlock = common.TimelineBlock
type TimelineBlockKind = common.TimelineBlockKind

const (
	TimelineBlockUser           = common.TimelineBlockUser
	TimelineBlockAssistantIter  = common.TimelineBlockAssistantIter
	TimelineBlockAssistantReply = common.TimelineBlockAssistantReply
	TimelineBlockCompaction     = common.TimelineBlockCompaction
	TimelineBlockCommand        = common.TimelineBlockCommand

	MailboxStatusPending = common.MailboxStatusPending
	MailboxStatusAcked   = common.MailboxStatusAcked
)

type GroupRow = common.GroupRow
type GroupMemberRow = common.GroupMemberRow
type GroupMessageRow = common.GroupMessageRow
type GroupMessageEnvelope = common.GroupMessageEnvelope
type StructuredMessage = common.StructuredMessage
type ActivityItem = common.ActivityItem
type RunnerInfo = common.RunnerInfo
type RunnerLLMSettings = common.RunnerLLMSettings

const (
	HistoryRecordMessage     = common.HistoryRecordMessage
	HistoryRecordCommand     = common.HistoryRecordCommand
	HistoryRecordCompress    = common.HistoryRecordCompress
	HistoryRecordPrune       = common.HistoryRecordPrune
	HistoryRecordContextEdit = common.HistoryRecordContextEdit
	HistoryRecordAskQuestion = common.HistoryRecordAskQuestion
	HistoryRecordAskAnswer   = common.HistoryRecordAskAnswer
	HistoryRecordMask        = common.HistoryRecordMask
	HistoryRecordNotice      = common.HistoryRecordNotice

	InteractiveAgentIdle        = common.InteractiveAgentIdle
	InteractiveAgentRunning     = common.InteractiveAgentRunning
	InteractiveAgentInterrupted = common.InteractiveAgentInterrupted
	InteractiveAgentUnloaded    = common.InteractiveAgentUnloaded
)

var ErrInteractiveAgentNotFound = common.ErrInteractiveAgentNotFound
