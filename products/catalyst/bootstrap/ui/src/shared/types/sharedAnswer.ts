/**
 * The owner's answer to "Is this key used by anything else?" (ADR-0060). Only
 * an explicit "no" lets the Sovereign replace a key by itself and end it.
 */
export type SharedAnswer = 'yes' | 'no' | 'unknown'

/** The body field `cloudCredentialShared`. "I do not know" sends none; the API takes such a key as shared. */
export function sharedField(answer: SharedAnswer | null): boolean | undefined {
  return answer === 'no' ? false : answer === 'yes' ? true : undefined
}
