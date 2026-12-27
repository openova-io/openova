// A refused sign-in code at the checkout. The page used to show the raw answer
// (`401: {"error":"invalid code"}`); these tests drive the real `verifyMagicLink`
// through a mocked fetch and assert the sentence the customer reads.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';

import { RequestError, verifyMagicLink } from './api';
import { needsFreshCode } from './checkoutSignIn';

const AUTH_SOURCE = readFileSync(join(process.cwd(), '../services/auth/handlers/handlers.go'), 'utf8');
const CONSOLE_SOURCE = readFileSync(
  join(process.cwd(), '../../products/catalyst/bootstrap/ui/src/pages/auth/VerifyPinPage.tsx'),
  'utf8',
);

/** What the customer reads when the server gives this answer. */
async function shown(status: number, body: string): Promise<string> {
  vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(body, { status })));
  try {
    await verifyMagicLink('buyer@example.test', '000000');
  } catch (e) {
    return (e as Error).message;
  }
  throw new Error('the refused code signed in');
}

const wrong = (attemptsRemaining?: unknown) =>
  JSON.stringify({ error: 'pin-invalid', detail: 'code incorrect', attemptsRemaining });

beforeEach(() => {
  localStorage.clear();
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('a wrong code', () => {
  it('says that the code is incorrect and how many attempts are left', async () => {
    expect(await shown(401, wrong(4))).toBe('Code incorrect. 4 attempts remaining.');
    expect(await shown(401, wrong(3))).toBe('Code incorrect. 3 attempts remaining.');
    expect(await shown(401, wrong(1))).toBe('Code incorrect. 1 attempt remaining.');
  });

  it('names no number the server did not give', async () => {
    expect(await shown(401, wrong())).toBe('Code incorrect.');
    expect(await shown(401, wrong(0))).toBe('Code incorrect.');
    expect(await shown(401, wrong('4'))).toBe('Code incorrect.');
    // An auth service from before the count.
    expect(await shown(401, '{"error":"invalid code"}')).toBe('Code incorrect.');
  });

  it('does not offer a new code while this one still works', async () => {
    expect(needsFreshCode(await shown(401, wrong(4)))).toBe(false);
  });

  it('keeps the status and the raw answer on the error', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(wrong(2), { status: 401 })));
    const err = await verifyMagicLink('buyer@example.test', '000000').catch((e: unknown) => e);
    expect(err).toBeInstanceOf(RequestError);
    expect((err as RequestError).status).toBe(401);
    expect((err as RequestError).body).toBe(wrong(2));
  });
});

describe('a code that is gone', () => {
  it('reads as a sentence and offers a new one', async () => {
    const burned = await shown(401, '{"error":"code invalidated after too many attempts"}');
    expect(burned).toBe('Too many wrong attempts. Request a new code.');
    expect(needsFreshCode(burned)).toBe(true);

    const expired = await shown(401, '{"error":"invalid or expired code"}');
    expect(expired).toBe('Your sign-in code expired. Request a new one.');
    expect(needsFreshCode(expired)).toBe(true);
  });
});

describe('any other answer keeps its own text', () => {
  it.each([
    [401, '{"error":"unauthorized"}'],
    [401, 'not json'],
    [401, 'null'],
    [500, '{"error":"pin-invalid","attemptsRemaining":4}'],
    [500, '{"error":"internal error"}'],
  ])('%i %s', async (status, body) => {
    expect(await shown(status, body)).toBe(`${status}: ${body}`);
  });
});

describe('both sides keep the same words', () => {
  it('the auth service still sends what the page reads', () => {
    for (const word of [
      '"pin-invalid"',
      '"attemptsRemaining"',
      '"code invalidated after too many attempts"',
      '"invalid or expired code"',
    ]) {
      expect(AUTH_SOURCE).toContain(word);
    }
  });

  it('the console still says the same sentence', () => {
    expect(CONSOLE_SOURCE).toContain(
      "`Code incorrect. ${remaining} ${remaining === 1 ? 'attempt' : 'attempts'} remaining.`",
    );
  });
});
