// UAT row 84 — the stranger's sign-in at checkout: enter email, get a code,
// type it, end up signed in with the Org confirmed.
//
// Two things about that step were wrong in a way that had nothing to do with
// whether the mail itself got delivered, and both bit at the last screen
// before a purchase.
//
// 1. THE PAGE PROMISED TEN MINUTES AND THE SERVER GAVE FIVE. The notice under
//    the 6-digit boxes read "Codes expire after 10 minutes" as a hardcoded
//    sentence, while core/services/auth issued codes with a 5-minute TTL. A
//    customer who took six minutes — ordinary when the sign-in mail is relayed
//    off-Sovereign (#5921) and can queue — typed a code the page still showed
//    as good and was told it was invalid. The server constant moved to 10 to
//    match, and the send response now reports the expiry so this page can
//    render the truth rather than a sentence nobody re-checks.
//
// 2. AN EXPIRED CODE WAS A DEAD END. `authMode` went 'login' -> 'verify' when
//    the code was sent and was never set back, anywhere. There was no resend,
//    no "wrong address?", no way back to the email field. Once the code
//    expired — which, per (1), happened twice as fast as advertised — every
//    further attempt returned "invalid or expired code", the 5-attempt cap
//    then invalidated the code outright, and the only escape was reloading the
//    page. The customer's own words for this is that the site is broken.
//
// These helpers are the shared definition of both, so the component and the
// test that pins its call sites agree by construction.

/**
 * The code lifetime this page assumes when the server does not report one —
 * an older `POST /auth/magic-link` that predates the `expires_in_sec` field.
 *
 * MUST equal `magicCodeTTL` in core/services/auth/handlers/handlers.go.
 * `checkoutSignIn.test.ts` reads that constant out of the Go source and fails
 * if these two drift, which is the whole reason the number is named here
 * instead of being written into a sentence.
 */
export const DEFAULT_CODE_TTL_SECONDS = 600;

/**
 * The sentence shown under the 6-digit boxes.
 *
 * Derived from the server's reported expiry so it cannot go stale the next
 * time the TTL moves. A non-positive or missing value falls back to
 * `DEFAULT_CODE_TTL_SECONDS` rather than rendering "0 minutes".
 */
export function codeExpiryNotice(expiresInSec?: number | null): string {
  const seconds =
    typeof expiresInSec === 'number' && Number.isFinite(expiresInSec) && expiresInSec > 0
      ? expiresInSec
      : DEFAULT_CODE_TTL_SECONDS;
  const minutes = Math.max(1, Math.round(seconds / 60));
  const unit = minutes === 1 ? 'minute' : 'minutes';
  return `Codes expire after ${minutes} ${unit} — check your spam folder.`;
}

/**
 * `true` when the error the verify call came back with means the code is gone
 * (expired, or burned by the attempt cap) rather than merely mistyped.
 *
 * The server's wording for these is "invalid or expired code" and "code
 * invalidated after too many attempts" (core/services/auth/handlers/
 * handlers.go); `refusedCodeMessage` turns them into the sentences below, which
 * count too. In both cases retyping cannot possibly work and the customer
 * needs a fresh code — so the page leads with that instead of leaving them to
 * guess. "Code incorrect" (wrong digits, code still live) is NOT in this
 * set: there the right move is to retype, and pushing a resend would throw
 * away a code that still works.
 */
export function needsFreshCode(message: string | null | undefined): boolean {
  if (!message) return false;
  const m = message.toLowerCase();
  return m.includes('expired') || m.includes('invalidated') || m.includes('too many wrong attempts');
}

/** The sentence for a sign-in step that got no usable answer. */
export function signInUnansweredMessage(subject: 'code-request' | 'code-entry'): string {
  return subject === 'code-request'
    ? 'We could not send the code. Please try again in a minute.'
    : 'We could not check the code. Please try again in a minute.';
}

/**
 * The sentence for a refusal on one of the two sign-in code routes. `body` is
 * the raw answer: a refused code and a refused address have their own words,
 * everything else says what did not work and when to try again.
 */
export function signInRefusalMessage(status: number, body: string, subject: 'code-request' | 'code-entry'): string {
  const refused = status === 401 ? refusedCodeMessage(body) : null;
  if (refused) return refused;
  if (status === 400 && /"error":\s*"invalid-email"/.test(body)) {
    return 'This is not a mail address we can use. Please write it like name@example.com.';
  }
  return signInUnansweredMessage(subject);
}

/**
 * The sentence for a sign-in code the server refused with a 401, in the words
 * of the console's own sign-in page; null when the answer is about anything else.
 *
 * `body` is the raw answer. An older server gives no `attemptsRemaining` or
 * says only "invalid code": both read as "Code incorrect." without a number.
 */
export function refusedCodeMessage(body: string): string | null {
  let answer: { error?: unknown; attemptsRemaining?: unknown } | null;
  try {
    answer = JSON.parse(body);
  } catch {
    return null;
  }
  switch (answer?.error) {
    case 'pin-invalid':
    case 'invalid code': {
      const left = answer.attemptsRemaining;
      if (typeof left !== 'number' || !Number.isInteger(left) || left < 1) return 'Code incorrect.';
      return `Code incorrect. ${left} ${left === 1 ? 'attempt' : 'attempts'} remaining.`;
    }
    case 'code invalidated after too many attempts':
      return 'Too many wrong attempts. Request a new code.';
    case 'invalid or expired code':
      return 'Your sign-in code expired. Request a new one.';
    default:
      return null;
  }
}
