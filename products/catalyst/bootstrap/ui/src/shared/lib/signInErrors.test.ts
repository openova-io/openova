/** signInErrors.test.ts — the cases of the table that no screen's test shows. */
import { describe, expect, it } from 'vitest'
import { isAddress, refusalText } from './signInErrors'

describe('signInErrors', () => {
  it.each([undefined, '', 'a-code-of-tomorrow', 'constructor'])(
    'says that sign-in is not working for the code %s',
    (error) => {
      expect(refusalText({ error })).toMatch(/^Sign-in is not working right now\./)
    },
  )

  it('names a wait and a next step also when the API gives no number', () => {
    expect(refusalText({ error: 'pin-rate-limited' })).toBe(
      'Please wait 60s before requesting another code.',
    )
    expect(refusalText({ error: 'pin-invalid' })).toBe(
      'Code incorrect. Check the code in the mail, or request a new one.',
    )
  })

  it.each([
    ['person@example.test', true],
    ['person@example', false],
    ['person', false],
  ])('knows whether %s is an address: %s', (value, yes) => {
    expect(isAddress(value)).toBe(yes)
  })
})
