/**
 * WSConnection — compatibility-named REST + SSE surface exposed by the provider.
 *
 * The name remains stable for existing consumers; no browser WebSocket backs it.
 */
import type {
  ProgressEvent,
  SessionEvent,
  WSClientMessage,
  WSMessage,
} from './shared'

/**
 * Response from POST /api/message — includes the DB id of the persisted user
 * message plus the turn_id allocated at queue-admission time (so the frontend
 * can bind the optimistic user row without depending on turn_started, which
 * may be lost/coalesced in SSE) and a queued flag: true when the chat was
 * already busy processing an earlier message (the message will be handled
 * after the current turn completes).
 */
export interface SendMessageResponse {
  chat_id?: string
  channel?: string
  message_id?: number
  timestamp?: number
  turn_id?: number
  queued?: boolean
  /** 命令消息（`!cmd`/slash）：后端显式标记（与 turn_id 豁免同一判据
   *  `isCommandMessage`）—— 命令没有 turn 生命周期，前端据此把命令行（输入+输出）
   *  按"到达时已知的最大 turn id"插回原位，而不是固定沉底。绝不从 turn_id 缺失推断。 */
  command?: boolean
  /** ⚡ interject was delivered into the active turn (synthetic user_interrupt
   * tool — no new turn, no queueing). The frontend renders it inside the live
   * turn, not as a user message row. */
  interrupted?: boolean
}

export interface WSConnection {
  /** True while the active session's SSE stream is open. */
  connected: boolean
  /** Map a client operation to its REST endpoint. */
  send: (msg: WSClientMessage) => Promise<SendMessageResponse | undefined>
  /** Open one EventSource for a business chatID, closing the previous stream. */
  subscribe: (chatID: string, channel?: string) => void
  /** Close the active EventSource. */
  disconnect: () => void
  /**
   * Add a persistent SSE subscription for a chatID+channel. The subscription
   * stays alive until `removeSubscription` is called with the returned ID or
   * the WSConnection is disposed. Multiple subscriptions can coexist.
   * Returns a subscription ID for later removal.
   */
  addSubscription: (chatID: string, channel: string) => string
  /** Remove a persistent SSE subscription by its ID. */
  removeSubscription: (id: string) => void
  /** Issue a REST RPC and return its unwrapped data. */
  rpc: <T = unknown>(method: string, params?: unknown) => Promise<T>
  /** The chatID currently subscribed, if any. */
  chatID: string | null
  /** The channel of the current SSE subscription, if any. */
  channel: string | null
  /** Set the last event seq from the history snapshot for SSE deduplication. */
  setLastSeq: (chatID: string, seq: number, channel?: string) => void

  /** Stream subscriptions; each returns an unsubscribe function. */
  onMessage: (handler: (msg: WSMessage) => void) => () => void
  onSession: (handler: (event: SessionEvent) => void) => () => void
  onProgress: (handler: (event: ProgressEvent) => void) => () => void
  /** Fired whenever the connection state flips. */
  onConnectionChange: (handler: (connected: boolean) => void) => () => void
}
