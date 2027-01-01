import { describe, expect, it } from 'vitest'

import { ReadError, isRefused, unreadableText } from './refusedRead'

describe('unreadableText', () => {
  it('says that the role may not see the list on a 403', () => {
    const err = new ReadError(403, 'list vouchers: HTTP 403 {"error":"forbidden"}')
    expect(isRefused(err)).toBe(true)
    expect(unreadableText(err, 'vouchers')).toBe('Your role may not see the vouchers.')
  })

  it('asks to sign in again on a 401', () => {
    const err = new ReadError(401, 'x')
    expect(isRefused(err)).toBe(false)
    expect(unreadableText(err, 'jobs')).toBe('You are signed out. Sign in again to see the jobs.')
  })

  it('names a failure of the server without blaming the role', () => {
    expect(unreadableText(new ReadError(502, 'x'), 'jobs')).toBe(
      'The jobs could not be read: the server answered 502.',
    )
  })

  it('never shows the text of an unknown error', () => {
    expect(unreadableText(new TypeError('Failed to fetch'), 'jobs')).toBe('The jobs could not be read.')
  })
})
