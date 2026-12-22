package agent

import (
	"context"
	"strings"

	"xbot/llm"
	"xbot/memory"
	"xbot/tools"
)

// compactionCacheTools carries the active conversation's tool-definition context
// into compactMessages so the verbatim compaction request keeps the exact same
// tool-schema prefix as the main conversation (true KV/radix cache hit) while
// enforcing tool_choice="none" via llm.WithToolChoiceNone.
type compactionCacheTools struct {
	Tools      *tools.Registry
	SessionKey string
	TenantID   int64
	PermUsers  *PermUsersConfig
	Channel    string
}

type compactionCacheToolsKey struct{}

func withCompactionCacheTools(ctx context.Context, ct compactionCacheTools) context.Context {
	return context.WithValue(ctx, compactionCacheToolsKey{}, ct)
}

func compactionCacheToolsFrom(ctx context.Context) (compactionCacheTools, bool) {
	if ctx == nil {
		return compactionCacheTools{}, false
	}
	v, ok := ctx.Value(compactionCacheToolsKey{}).(compactionCacheTools)
	return v, ok && v.Tools != nil
}

// CompressPipelineParams holds the inputs for a compression pipeline execution.
type CompressPipelineParams struct {
	// CM is the context manager that performs the compression.
	CM ContextManager
	// Messages are the current conversation messages.
	Messages []llm.ChatMessage
	// LLMClient is the LLM client for compression calls.
	LLMClient llm.LLM
	// Model is the model name for token counting.
	Model string
	// UseManual selects ManualCompress (true) or Compress (false).
	UseManual bool
	// RealPromptTokens is the REAL API prompt_tokens of the most recent LLM
	// call (TokenTracker / usage) — the compactMessages verbatim budget check
	// uses it (Never-Estimate-Tokens rule, AGENTS.md). 0 = unknown (error
	// paths without usage) → the flatten fallback.
	RealPromptTokens int64
	// TokenTracker receives the ResetAfterCompress call.
	TokenTracker *TokenTracker
	// Persistence receives the RewriteAfterCompressAt call.
	Persistence *PersistenceBridge
	// AfterIteration is the causal iteration index before this compression
	// (0 = before first iteration, k = after iteration k).
	AfterIteration int
	// OnCompaction is invoked after persistence succeeds with the [Compacted context]
	// marker content and afterIter.
	OnCompaction func(summary string, afterIter int)
	// OffloadStore is cleaned after compression (nil = skip).
	OffloadStore *OffloadStore
	// OffloadSessionKey is the key for offload store cleaning.
	OffloadSessionKey string
	// OffloadOwnerKey is the RUN that owns the offload entries being cleaned
	// (main agent = canonical root key, SubAgent = its own session key). The
	// store directory is shared between a main agent and its SubAgents, so the
	// post-compression cleanup must only remove entries this run produced.
	OffloadOwnerKey string
	// AccumulateUsage is called with the compress result to add to local metrics.
	AccumulateUsage func(*CompressResult)
	// SyncMessages syncs the ContextEditor reference when messages change.
	SyncMessages func([]llm.ChatMessage) []llm.ChatMessage

	// --- Memory system integration (xbot provider only) ---

	// Memory is the memory provider (used for CompressionAware interface).
	// nil for flat/letta/none providers — compression behavior is unchanged.
	Memory memory.MemoryProvider
	// SessionID is the current session ID (for memory PreCompress/PostCompress).
	SessionID string

	// --- Prompt-cache alignment for verbatim compaction ---
	// When CacheTools is set, verbatim compaction forwards the exact same tool
	// definitions as the main loop together with llm.WithToolChoiceNone(ctx) so
	// provider prefix/radix caches stay warm instead of missing at token 0.
	CacheTools      *tools.Registry
	CacheSessionKey string
	CacheTenantID   int64
	CachePermUsers  *PermUsersConfig
	CacheChannel    string

	// HostState carries live authoritative runtime state (Goal, Todos,
	// RunningBgTasks, RunningSubAgents, CWD, HandoffDir) into Compaction v3.
	HostState *CompactionHostState
}

// CompressPipelineResult holds the outputs of a compression pipeline execution.
type CompressPipelineResult struct {
	// NewMessages is the compressed message slice (after SyncMessages).
	NewMessages []llm.ChatMessage
	// NewTokenCount is the estimated token count of the compressed messages.
	NewTokenCount int64
	// CompressOutput is the raw result from ContextManager.Compress/ManualCompress.
	CompressOutput *CompressResult
}

// ApplyCompress executes the common compress→persist→cleanup pipeline.
// It:
//  1. Calls CM.Compress or CM.ManualCompress
//  2. Accumulates usage metrics
//  3. Updates messages via SyncMessages
//  4. Estimates new token count and resets TokenTracker
//  5. Persists via Persistence.RewriteAfterCompress
//  6. Cleans unreferenced OffloadStore entries
//
// Returns the pipeline result or the compression error.
// Persistence is fail-closed: the caller must not install the compressed
// in-memory view unless its control record was appended successfully.
func ApplyCompress(ctx context.Context, params CompressPipelineParams) (*CompressPipelineResult, error) {
	var result *CompressResult
	var err error

	compressCtx := ctx
	if params.CacheTools != nil {
		compressCtx = withCompactionCacheTools(ctx, compactionCacheTools{
			Tools:      params.CacheTools,
			SessionKey: params.CacheSessionKey,
			TenantID:   params.CacheTenantID,
			PermUsers:  params.CachePermUsers,
			Channel:    params.CacheChannel,
		})
	}
	if params.HostState != nil {
		compressCtx = withCompactionHostState(compressCtx, params.HostState)
	}

	if params.UseManual {
		result, err = params.CM.ManualCompress(compressCtx, params.Messages, params.LLMClient, params.Model, params.RealPromptTokens)
	} else {
		result, err = params.CM.Compress(compressCtx, params.Messages, params.LLMClient, params.Model, params.RealPromptTokens)
	}
	if err != nil {
		return nil, err
	}

	if params.AccumulateUsage != nil {
		params.AccumulateUsage(result)
	}

	newMessages := llm.SanitizeMessages(result.LLMView)

	// Use the locally-estimated token count of the compressed LLMView.
	// This represents the actual size of the new context — what the NEXT LLM call
	// will see as input.  result.InputTokens is the compress LLM's API cost, NOT
	// the compressed context size (that was the root cause of the "117k → 259k" bug).
	newTokenCount := int64(result.CompressedTokens)

	if params.Persistence != nil {
		// Persist LLMView (not SessionView) to preserve complete tool call/result
		// structure. SessionView folds tool messages into flat text summaries,
		// which loses the original tool structure that TUI needs to render properly.
		// Strip system messages before persisting — session storage must never
		// contain system messages (they are rebuilt from scratch by buildPrompt).
		persistView := make([]llm.ChatMessage, 0, len(newMessages))
		for _, msg := range newMessages {
			if msg.Role != "system" {
				persistView = append(persistView, msg)
			}
		}
		historyID, persistErr := params.Persistence.RewriteAfterCompressAt(persistView, len(newMessages), params.AfterIteration)
		if persistErr != nil {
			return nil, persistErr
		}
		if historyID != 0 {
			for i := range newMessages {
				if newMessages[i].Role != "system" && !newMessages[i].DisplayOnly && newMessages[i].ID == 0 {
					newMessages[i].ID = historyID
				}
			}
		}
	}
	if params.SyncMessages != nil {
		newMessages = params.SyncMessages(newMessages)
	}
	if params.OnCompaction != nil {
		compactContent := ""
		for _, msg := range newMessages {
			if msg.Role == "user" && strings.HasPrefix(strings.TrimSpace(msg.Content), "[Compacted context]") {
				compactContent = msg.Content
				break
			}
		}
		if compactContent != "" {
			params.OnCompaction(compactContent, params.AfterIteration)
		}
	}

	// Smart cleanup: only clean offload entries that are NOT referenced
	// by any message in the compressed LLMView. This ensures that offload
	// references in tail messages and the compaction handoff remain loadable
	// after compression.
	if params.TokenTracker != nil {
		params.TokenTracker.ResetAfterCompress()
	}
	referencedIDs := extractOffloadIDs(newMessages)
	if params.OffloadStore != nil {
		params.OffloadStore.CleanUnreferencedEntries(params.OffloadSessionKey, params.OffloadOwnerKey, referencedIDs)
	}

	return &CompressPipelineResult{
		NewMessages:    newMessages,
		NewTokenCount:  newTokenCount,
		CompressOutput: result,
	}, nil
}
