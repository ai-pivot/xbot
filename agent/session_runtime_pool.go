package agent

import "time"

// defaultChatWorkerIdleTTL controls how long an idle per-chat worker pair
// (chatWorker + chatProcessLoop) stays alive with no queued messages or
// notifications before exiting cleanly to reclaim goroutines and memory.
const defaultChatWorkerIdleTTL = 30 * time.Minute

// CleanupSessionRuntime releases all per-session transient runtime state stored
// in Agent's sync.Maps for sessionKey (e.g. "web:chat-1"). Called when a
// session is deleted or evicted so long-running servers do not leak unbounded
// per-session map entries.
func (a *Agent) CleanupSessionRuntime(sessionKey string) {
	if a == nil || sessionKey == "" {
		return
	}
	a.progressSeq.Delete(sessionKey)
	a.structuredQueues.Delete(sessionKey)
	a.checkpointStores.Delete(sessionKey)
	if a.checkpointState != nil {
		a.checkpointState.RemoveSession(sessionKey)
	}
	a.lastStreamStats.Delete(sessionKey)
	a.maskStores.Delete(sessionKey)
	a.lastProgressSnapshot.Delete(sessionKey)
	a.iterationHistories.Delete(sessionKey)
	a.activeTurnCompactions.Delete(sessionKey)
	a.clearStreamState(sessionKey)
	a.sessionMsgIDs.Delete(sessionKey)
	a.sessionReplyTo.Delete(sessionKey)
	a.sessionFinalSent.Delete(sessionKey)
	a.pendingCancel.Delete(sessionKey)

	a.bgRunPendingMu.Lock()
	delete(a.bgRunPending, sessionKey)
	a.bgRunPendingMu.Unlock()

	a.runGenMu.Lock()
	delete(a.runGen, sessionKey)
	a.runGenMu.Unlock()
}
