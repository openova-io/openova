// The auth service refuses an address the identity server would not take with
// `400 {"error":"email-invalid","detail":<sentence>}`
// (core/services/auth/handlers/handlers.go, addressRefusal). The customer reads
// that sentence at the first step; any other failure keeps the general one.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { AddressRefusedError, sendCodeProblem, sendMagicLink } from './api';

const SENTENCE = 'This is not a mail address the platform can use. Please write it like name@example.com.';
const GENERAL = 'We could not send the code. Please try again in a minute.';

async function problemOf(status: number, body: string): Promise<{ error: unknown; text: string }> {
  vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(body, { status })));
  const error = await sendMagicLink('o@a.example').catch((e: unknown) => e);
  return { error, text: sendCodeProblem(error) };
}

beforeEach(() => {
  localStorage.clear();
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('the first step names a refused address', () => {
  it('shows the sentence of the service', async () => {
    const { error, text } = await problemOf(400, JSON.stringify({ error: 'email-invalid', detail: SENTENCE }));
    expect(error).toBeInstanceOf(AddressRefusedError);
    expect(text).toBe(SENTENCE);
  });

  it.each([
    [400, JSON.stringify({ error: 'invalid request body' })],
    [400, JSON.stringify({ error: 'email-invalid' })],
    [400, 'null'],
    [400, 'no json'],
    [500, JSON.stringify({ error: 'email-invalid', detail: SENTENCE })],
  ])('keeps the general sentence for %i %s', async (status, body) => {
    expect((await problemOf(status, body)).text).toBe(GENERAL);
  });
});
