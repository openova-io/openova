// A refused sign-in code at the checkout. The page used to show the raw answer
// (`401: {"error":"invalid code"}`); these tests drive the real `verifyMagicLink`
// through a mocked fetch and assert the sentence the customer reads.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';

import { RateLimitError, RequestError, sendMagicLink, verifyMagicLink } from './api';
import { needsFreshCode } from './checkoutSignIn';

const AUTH_SOURCE = readFileSync(join(process.cwd(), '../services/auth/handlers/handlers.go'), 'utf8');
const CONSOLE_SOURCE = readFileSync(
  join(process.cwd(), '../../products/catalyst/bootstrap/ui/src/shared/lib/signInErrors.ts'),
  'utf8',
);

const COMPONENT = readFileSync(join(process.cwd(), 'src/components/CheckoutStep.svelte'), 'utf8');

const typeCode = () => verifyMagicLink('buyer@example.test', '000000');
const askForCode = () => sendMagicLink('buyer@example.test');

/** The error of a step when the server gives this answer. */
async function failure(step: () => Promise<unknown>, status: number, body: string, headers?: HeadersInit): Promise<Error> {
  vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(body, { status, headers })));
  try {
    await step();
  } catch (e) {
    return e as Error;
  }
  throw new Error('the refused step went through');
}

/** What the customer reads when the server gives this answer to a code. */
const shown = async (status: number, body: string) => (await failure(typeCode, status, body)).message;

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

describe('too many tries', () => {
  // The answers of the auth service (tooMany, handlers.go) and of the gateway.
  const wait = (seconds: number) => JSON.stringify({ error: 'too many attempts, please try again later', retry_after: seconds });

  it('says how long to wait before the next code is typed', async () => {
    const err = await failure(typeCode, 429, wait(42), { 'Retry-After': '42' });
    expect(err.message).toBe('You have entered several sign-in codes in a short time. Wait 42 seconds, then try again.');
    expect(err).toBeInstanceOf(RateLimitError);
    expect((err as RateLimitError).retryAfterSec).toBe(42);
  });

  it('says how long to wait before the next code is asked for', async () => {
    const err = await failure(askForCode, 429, wait(1));
    expect(err.message).toBe('You have asked for several sign-in codes in a short time. Wait 1 second, then ask again.');
  });

  it('reads the wait from the header when the answer has no body', async () => {
    expect((await failure(typeCode, 429, '', { 'Retry-After': '17' })).message).toContain('Wait 17 seconds');
  });
});

describe('any other refusal is a sentence too', () => {
  it.each([
    [401, '{"error":"unauthorized"}'],
    [401, 'not json'],
    [401, 'null'],
    [400, '{"error":"email and code are required"}'],
    [500, '{"error":"pin-invalid","attemptsRemaining":4}'],
    [500, '{"error":"internal error"}'],
    [502, ''],
  ])('%i %s', async (status, body) => {
    const typed = await failure(typeCode, status, body);
    expect(typed.message).toBe('We could not check the code. Please try again in a minute.');
    expect((typed as RequestError).status).toBe(status);
    expect((typed as RequestError).body).toBe(body);
    expect((await failure(askForCode, status, body)).message).toBe(
      'We could not send the code. Please try again in a minute.',
    );
  });

  it('says so when no answer came at all', async () => {
    vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new TypeError('Failed to fetch')));
    await expect(typeCode()).rejects.toThrow('We could not check the code. Please try again in a minute.');
    await expect(askForCode()).rejects.toThrow('We could not send the code. Please try again in a minute.');
  });

  it('names a refused address', async () => {
    const body = '{"detail":"...","error":"invalid-email"}';
    for (const step of [typeCode, askForCode]) {
      expect((await failure(step, 400, body)).message).toBe(
        'This is not a mail address we can use. Please write it like name@example.com.',
      );
    }
  });

  it('the page shows the sentence of the error, in both steps', () => {
    // sendCodeProblem gives the message of every refusal as it is (addressRefused.test.ts).
    const says = { handleSendCode: 'authError = sendCodeProblem(e);', handleVerify: 'authError = e.message;' };
    for (const [step, line] of Object.entries(says)) {
      const start = COMPONENT.indexOf(`async function ${step}()`);
      const body = COMPONENT.slice(start, COMPONENT.indexOf('\n  }\n', start));
      expect(body, step).toContain(line);
    }
    expect(COMPONENT).toContain('>{authError}</p>');
  });
});

describe('both sides keep the same words', () => {
  it('the auth service still sends what the page reads', () => {
    for (const word of [
      '"pin-invalid"',
      '"attemptsRemaining"',
      '"code invalidated after too many attempts"',
      '"invalid or expired code"',
      '"invalid-email"',
      '"retry_after"',
    ]) {
      expect(AUTH_SOURCE).toContain(word);
    }
  });

  it('the console still says the same sentence', () => {
    expect(CONSOLE_SOURCE).toContain(
      "`Code incorrect. ${left} ${left === 1 ? 'attempt' : 'attempts'} remaining.`",
    );
  });
});
