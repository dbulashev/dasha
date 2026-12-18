import { describe, expect, it } from 'vitest'

import { ApiError } from '../api'
import { apiErrorText, statusMessageKey } from '../error'

const t = (key: string) => `t:${key}`

describe('statusMessageKey', () => {
  it('picks the text by the reason of a 503', () => {
    expect(statusMessageKey(503, 'starting_up')).toBe('errorInstanceStartingUp')
    expect(statusMessageKey(503, 'too_many_connections')).toBe('errorInstanceNoConnections')
    expect(statusMessageKey(503, 'not_responding')).toBe('errorInstanceNotResponding')
  })

  it('has no text for a 503 without a known reason', () => {
    expect(statusMessageKey(503)).toBeUndefined()
    expect(statusMessageKey(503, null)).toBeUndefined()
    expect(statusMessageKey(503, 'on_fire')).toBeUndefined()
  })

  it('keeps 423 and 504', () => {
    expect(statusMessageKey(423)).toBe('errorObjectLocked')
    expect(statusMessageKey(504)).toBe('errorQueryTimeout')
    expect(statusMessageKey(500)).toBeUndefined()
  })
})

describe('apiErrorText', () => {
  it('localizes a 503 with a reason', () => {
    const err = new ApiError(503, 'server text', { message: 'server text', reason: 'not_responding' })
    expect(apiErrorText(err, t)).toBe('t:errorInstanceNotResponding')
  })

  it('shows the server message for a 503 without a known reason', () => {
    expect(apiErrorText(new ApiError(503, 'busy', { message: 'busy' }), t)).toBe('busy')
    expect(apiErrorText(new ApiError(503, 'new', { message: 'new', reason: 'on_fire' }), t)).toBe('new')
  })

  it('localizes 504 and passes other errors through', () => {
    expect(apiErrorText(new ApiError(504, 'timeout'), t)).toBe('t:errorQueryTimeout')
    expect(apiErrorText(new ApiError(500, 'boom'), t)).toBe('boom')
    expect(apiErrorText(new Error('plain'), t)).toBe('plain')
  })
})
