/**
 * Session-scoped event dispatch — the ONLY sanctioned way for per-session
 * panels/hooks to signal cross-cutting state (sidebar busy/idle etc.).
 *
 * ARCHITECTURAL CONTRACT (user-mandated: "session 的面板禁止加全局状态"):
 * per-session components (useProgressStream, AgentPanel, useChatMessages, …)
 * MUST NOT touch global state directly — window.dispatchEvent /
 * window.addEventListener are BANNED in those files by ESLint
 * (`no-restricted-properties` on window, see eslint.config.js). Route every
 * global signal through this module, which enforces the session identity
 * at the type level:
 *
 *   - dispatchAgentIdle(chatID, channel) — chatID is REQUIRED. Identity-less
 *     dispatches are a bug: useSessionStore's listener used to fall back to
 *     "clear the ACTIVE session", so a background session's PhaseDone/text-end
 *     (whose inner progress payload carries no chat_id) corrupted whatever the
 *     user was viewing — cancelling session A idled busy session B (the
 *     active one) for 15s (fresh idle intent beat HTTP running in
 *     mergeStatus). The fallback is deleted; identity is enforced here.
 *
 * The global listener (useSessionStore) ignores identity-less events —
 * routing them to "the active session" was the cross-session pollution.
 */

export interface AgentIdleDetail {
  chatID: string
  channel?: string
}

/** Dispatch agent-idle for a SPECIFIC session (its turn ended / PhaseDone).
 * chatID is required — an empty/missing chatID is a caller bug and is
 * dropped with a console.error (never routed to "the active session"). */
export function dispatchAgentIdle(chatID: string, channel?: string): void {
  if (!chatID) {
    console.error('[sessionEvents] dispatchAgentIdle called without chatID — dropping (identity-less agent-idle must never resolve to the active session)')
    return
  }
  window.dispatchEvent(new CustomEvent('agent-idle', { detail: { chatID, channel } }))
}

/** Dispatch sessions-resync (HTTP reconcile request). This one is
 * connection-level (SSE layer / reconnect / resync_required), NOT per-panel —
 * panels never call it. Exported for the SSE provider; banned in panel files. */
export function dispatchSessionsResync(): void {
  window.dispatchEvent(new CustomEvent('sessions-resync'))
}

/**
 * Dispatch bg-task-promoted: a foreground shell was moved to the background
 * (promote-to-background). Task panels (useTasks) refresh immediately instead
 * of waiting for the 30s poll tick. NOT per-session state — the event carries
 * no session identity and listeners (useTasks) scope by their own session
 * selector. Same dispatch pattern as the SSE-bridged 'bg-task-output' event
 * (BackgroundPanel listens for that one directly).
 */
export function dispatchBgTaskPromoted(): void {
  window.dispatchEvent(new CustomEvent('bg-task-promoted'))
}

/** 订阅 agent-idle（**唯一**合法入口）—— 面板/hook 严禁直接 window.addEventListener
 *（eslint 的 no-restricted-properties 对此有约束）。chatID 为空的事件直接丢弃。 */
export function subscribeAgentIdle(handler: (d: AgentIdleDetail) => void): () => void {
  const listener = (e: Event): void => {
    const d = (e as CustomEvent<AgentIdleDetail>).detail
    if (!d || !d.chatID) return
    handler(d)
  }
  window.addEventListener('agent-idle', listener)
  return () => window.removeEventListener('agent-idle', listener)
}

/* ── ask_user 答题完成（会话内有界信号）──────────────────────────────────── */

export interface AskAnsweredDetail {
  /** `channel:chatID` —— 必填，跨会话广播靠它过滤（无身份事件一律丢弃）。 */
  sessionKey: string
}

/** 某个会话里的一条 ask_user 已被回答：同一会话的全部 AskUser 入口实例都该重拉收件箱。 */
export function dispatchAskAnswered(sessionKey: string): void {
  if (!sessionKey) {
    console.error('[sessionEvents] dispatchAskAnswered called without sessionKey — dropping')
    return
  }
  window.dispatchEvent(new CustomEvent('ask-answered', { detail: { sessionKey } }))
}

/** 订阅 ask-answered；`sessionKey` 为空的事件直接丢弃（不做"落到当前会话"的兜底）。 */
export function subscribeAskAnswered(handler: (d: AskAnsweredDetail) => void): () => void {
  const listener = (e: Event): void => {
    const d = (e as CustomEvent<AskAnsweredDetail>).detail
    if (!d || !d.sessionKey) return
    handler(d)
  }
  window.addEventListener('ask-answered', listener)
  return () => window.removeEventListener('ask-answered', listener)
}

/* ── 会话时光机：打开并定位到指定 Turn / Message（会话身份强制校验）──────────── */

export interface FocusSessionTurnDetail {
  channel: string
  chatID: string
  turnID: number
  messageID?: number
}

let pendingFocusTurn: (FocusSessionTurnDetail & { expiresAt: number }) | null = null

export function dispatchFocusSessionTurn(detail: FocusSessionTurnDetail): void {
  if (!detail.chatID || detail.turnID <= 0) return
  const normalized: FocusSessionTurnDetail = {
    channel: detail.channel || 'web',
    chatID: detail.chatID,
    turnID: detail.turnID,
    messageID: detail.messageID,
  }
  pendingFocusTurn = { ...normalized, expiresAt: Date.now() + 15_000 }
  window.dispatchEvent(
    new CustomEvent<FocusSessionTurnDetail>('session-focus-turn', {
      detail: normalized,
    }),
  )
}

/**
 * Consume a pending turn-focus intent for a newly mounted session panel
 * (e.g. when SessionTimeMachine opens a session tab and dispatches focus
 * before AgentPanel's MessageList has mounted).
 */
export function consumePendingFocusTurn(channel: string, chatID: string): FocusSessionTurnDetail | null {
  if (!pendingFocusTurn) return null
  if (Date.now() > pendingFocusTurn.expiresAt) {
    pendingFocusTurn = null
    return null
  }
  const ch = channel || 'web'
  if (pendingFocusTurn.channel !== ch || pendingFocusTurn.chatID !== chatID) {
    return null
  }
  const { expiresAt: _exp, ...rest } = pendingFocusTurn
  void _exp
  pendingFocusTurn = null
  return rest
}

export function subscribeFocusSessionTurn(handler: (d: FocusSessionTurnDetail) => void): () => void {
  const listener = (e: Event): void => {
    const d = (e as CustomEvent<FocusSessionTurnDetail>).detail
    if (!d || !d.chatID || !(d.turnID > 0)) return
    handler(d)
  }
  window.addEventListener('session-focus-turn', listener)
  return () => window.removeEventListener('session-focus-turn', listener)
}

export interface OpenSessionTimeMachineDetail {
  initialQuery?: string
  deep?: boolean
}

export function dispatchOpenSessionTimeMachine(detail: OpenSessionTimeMachineDetail = {}): void {
  window.dispatchEvent(new CustomEvent<OpenSessionTimeMachineDetail>('open-session-time-machine', { detail }))
}

export function subscribeOpenSessionTimeMachine(
  handler: (d: OpenSessionTimeMachineDetail) => void,
): () => void {
  const listener = (e: Event): void => {
    const d = (e as CustomEvent<OpenSessionTimeMachineDetail>).detail ?? {}
    handler(d)
  }
  window.addEventListener('open-session-time-machine', listener)
  return () => window.removeEventListener('open-session-time-machine', listener)
}

export function dispatchOpenInboxDrawer(): void {
  window.dispatchEvent(new CustomEvent('open-inbox-drawer'))
}

export function subscribeOpenInboxDrawer(handler: () => void): () => void {
  const listener = (): void => handler()
  window.addEventListener('open-inbox-drawer', listener)
  return () => window.removeEventListener('open-inbox-drawer', listener)
}

export function notifyLineageChanged(): void {
  window.dispatchEvent(new CustomEvent('xbot:lineage-changed'))
}

export function subscribeLineageChanged(handler: () => void): () => void {
  const listener = (): void => handler()
  window.addEventListener('xbot:lineage-changed', listener)
  return () => window.removeEventListener('xbot:lineage-changed', listener)
}

export interface SessionHistoryInvalidatedDetail {
  channel: string
  chatID: string
  sourceId?: string
}

/**
 * Notify all mounted panels viewing `(channel, chatID)` that the backend
 * timeline changed destructively (e.g. non-destructive rewind branch switch
 * from LineagePopover, RightContextDrawer, or a sibling split pane) and they
 * must clear local rows and reload authoritative history.
 */
export function dispatchSessionHistoryInvalidated(
  channel: string,
  chatID: string,
  sourceId?: string,
): void {
  if (!chatID) {
    console.error('[sessionEvents] dispatchSessionHistoryInvalidated called without chatID — dropping')
    return
  }
  window.dispatchEvent(
    new CustomEvent<SessionHistoryInvalidatedDetail>('xbot:session-history-invalidated', {
      detail: { channel: channel || 'web', chatID, sourceId },
    }),
  )
}

export function subscribeSessionHistoryInvalidated(
  handler: (d: SessionHistoryInvalidatedDetail) => void,
): () => void {
  const listener = (e: Event): void => {
    const d = (e as CustomEvent<SessionHistoryInvalidatedDetail>).detail
    if (!d || !d.chatID) return
    handler(d)
  }
  window.addEventListener('xbot:session-history-invalidated', listener)
  return () => window.removeEventListener('xbot:session-history-invalidated', listener)
}

/* ── Focus Reading Mode（⤢ 专注阅读：收起左栏与右抽屉，给 Artifact/Review 极致宽度）── */

let focusReadingActive = false

export function isFocusReadingMode(): boolean {
  return focusReadingActive
}

export function setFocusReadingModeState(active: boolean): void {
  focusReadingActive = active
  window.dispatchEvent(new CustomEvent<boolean>('xbot:focus-reading-changed', { detail: active }))
}

export function dispatchToggleFocusReadingMode(): void {
  window.dispatchEvent(new CustomEvent('xbot:toggle-focus-reading'))
}

export function subscribeToggleFocusReadingMode(handler: () => void): () => void {
  const listener = (): void => handler()
  window.addEventListener('xbot:toggle-focus-reading', listener)
  return () => window.removeEventListener('xbot:toggle-focus-reading', listener)
}

export function subscribeFocusReadingChanged(handler: (active: boolean) => void): () => void {
  const listener = (e: Event): void => handler(Boolean((e as CustomEvent<boolean>).detail))
  window.addEventListener('xbot:focus-reading-changed', listener)
  return () => window.removeEventListener('xbot:focus-reading-changed', listener)
}
