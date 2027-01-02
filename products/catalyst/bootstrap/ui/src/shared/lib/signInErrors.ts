/**
 * signInErrors — what a sign-in screen says when a request fails: what
 * happened and what to do next. The sign-in page, the page for the code and
 * the sign-in dialog all take their words from here.
 *
 * The server's own words are for its log and are never shown; a code this
 * table does not know gets SIGN_IN_DOWN.
 */

import { z } from 'zod'

// The API refuses a malformed address too; this only answers without a request.
export const INVALID_ADDRESS = 'Enter a valid email address'
const addressSchema = z.string().email()

export function isAddress(value: string): boolean {
  return addressSchema.safeParse(value).success
}

/** The request got no answer at all. */
export const UNREACHABLE =
  'We could not reach the sign-in service. Check your connection and try again.'

const SIGN_IN_DOWN =
  'Sign-in is not working right now. Try again in a few minutes. If it goes on, tell your administrator.'

const REFUSALS = new Map([
  ['email-required', INVALID_ADDRESS],
  ['email-invalid', INVALID_ADDRESS],
  [
    'email-rejected',
    'We could not send a code to this address. Check the address, or ask your administrator.',
  ],
  ['email-send-failed', 'We could not send the code. Try again in a few minutes.'],
  ['pin-expired', 'Your sign-in code expired. Request a new one.'],
  ['attempts-exceeded', 'Too many wrong attempts. Request a new code.'],
  [
    'org-membership-required',
    'This address does not belong to this Organization. Use another address, or ask an owner of the Organization to add you.',
  ],
  [
    'invitation-ended',
    'Your invitation to this Organization has ended. Ask an owner or an administrator of the Organization to invite you again.',
  ],
  [
    // The code is used up by then.
    'org-membership-unavailable',
    'We could not check your access to this Organization. Wait a moment, then request a new code.',
  ],
])

/** The fields of a refusal that the words depend on. */
export interface Refusal {
  error?: string
  retryAfterSec?: number
  attemptsRemaining?: number
}

export function refusalText(reply: Refusal): string {
  if (reply.error === 'pin-rate-limited') {
    return `Please wait ${Number(reply.retryAfterSec) || 60}s before requesting another code.`
  }
  if (reply.error === 'pin-invalid') {
    const left = Number(reply.attemptsRemaining) || 0
    return left > 0
      ? `Code incorrect. ${left} ${left === 1 ? 'attempt' : 'attempts'} remaining.`
      : 'Code incorrect. Check the code in the mail, or request a new one.'
  }
  return REFUSALS.get(reply.error ?? '') ?? SIGN_IN_DOWN
}
