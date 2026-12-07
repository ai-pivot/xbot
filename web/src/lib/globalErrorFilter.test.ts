import { describe, expect, it } from 'vitest'
import { isBenignRejection } from './globalErrorFilter'

describe('isBenignRejection', () => {
  it('treats Monaco CancellationError (Canceled: Canceled) as benign', () => {
    const err = new Error('Canceled')
    err.name = 'Canceled'
    expect(isBenignRejection(err)).toBe(true)
    expect(isBenignRejection(new Error('Canceled'))).toBe(true)
    expect(isBenignRejection('Canceled')).toBe(true)
  })

  it('treats @monaco-editor/react loader cancelation object as benign', () => {
    expect(isBenignRejection({ type: 'cancelation', msg: 'operation is manually canceled' })).toBe(true)
  })

  it('treats AbortError as benign', () => {
    const abort = new Error('The operation was aborted')
    abort.name = 'AbortError'
    expect(isBenignRejection(abort)).toBe(true)
  })

  it('does NOT suppress genuine application errors', () => {
    expect(isBenignRejection(new TypeError('Cannot read properties of undefined'))).toBe(false)
    expect(isBenignRejection(new Error('HTTP 500'))).toBe(false)
    expect(isBenignRejection('boom')).toBe(false)
    expect(isBenignRejection(null)).toBe(false)
    expect(isBenignRejection(undefined)).toBe(false)
  })
})
