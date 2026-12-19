import { describe, expect, it } from 'vitest'

import { ApiError, assertOk, featureUnavailableReason, instanceUnavailableReason } from '../api'

function errorOf(status: number, data: unknown): unknown {
  try {
    assertOk({ status, data })
  } catch (err) {
    return err
  }
  return null
}

describe('featureUnavailableReason', () => {
  it('reads the reason of a 501', () => {
    expect(featureUnavailableReason(errorOf(501, { reason: 'unsupported_version' }), 'no_storage')).toBe(
      'unsupported_version',
    )
  })

  it('falls back when the 501 has no known reason', () => {
    expect(featureUnavailableReason(errorOf(501, { message: 'HTTP 501' }), 'no_storage')).toBe('no_storage')
  })

  it('ignores other errors', () => {
    expect(featureUnavailableReason(errorOf(500, {}), 'no_storage')).toBeNull()
    expect(featureUnavailableReason(new Error('x'), 'no_storage')).toBeNull()
    expect(errorOf(404, { message: 'nope' })).toBeInstanceOf(ApiError)
  })
})

describe('instanceUnavailableReason', () => {
  it('reads the reason of a 503', () => {
    expect(instanceUnavailableReason(errorOf(503, { message: 'm', reason: 'starting_up' }))).toBe('starting_up')
    expect(instanceUnavailableReason(errorOf(503, { message: 'm', reason: 'not_responding' }))).toBe('not_responding')
  })

  it('gives null for a 503 without a known reason', () => {
    expect(instanceUnavailableReason(errorOf(503, { message: 'busy' }))).toBeNull()
    expect(instanceUnavailableReason(errorOf(503, { message: 'm', reason: 'on_fire' }))).toBeNull()
    expect(instanceUnavailableReason(errorOf(503, null))).toBeNull()
  })

  it('ignores other errors', () => {
    expect(instanceUnavailableReason(errorOf(500, { reason: 'starting_up' }))).toBeNull()
    expect(instanceUnavailableReason(new Error('x'))).toBeNull()
  })
})
