/**
 * Filter for benign asynchronous promise rejections that should NOT trigger
 * the full-screen crash overlay in `main.tsx`.
 *
 * Primarily handles:
 *   1. Monaco Editor internal cancellation (`vs/base/common/errors.ts`
 *      `CancellationError`: `name === 'Canceled'` / `message === 'Canceled'`)
 *      thrown when `Delayer.dispose()` cancels a pending background task during
 *      normal tab switch, layout restore, or unmount.
 *   2. `@monaco-editor/react` loader cancelation (`{ type: 'cancelation' }`).
 *   3. Standard `AbortError` from canceled `fetch` / `AbortController` flows.
 */
export function isBenignRejection(reason: unknown): boolean {
  if (reason == null) return false
  if (typeof reason === 'string') {
    return reason === 'Canceled'
  }
  if (typeof reason === 'object') {
    const rec = reason as { name?: unknown; message?: unknown; type?: unknown }
    if (rec.name === 'Canceled' || rec.message === 'Canceled') return true
    if (rec.type === 'cancelation') return true
    if (rec.name === 'AbortError') return true
  }
  return false
}
