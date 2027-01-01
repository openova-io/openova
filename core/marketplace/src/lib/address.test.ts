// address.test.ts — the domains and the address a customer is sold are the
// installation's, and nothing about them is replaced without a sentence.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { ADDRESS_STRINGS as AS, checkAddress, isAlreadyPaid, loadPool, normalizeSlug, orderRefusal, otherAddress, poolProblem, settleDomain } from './address';
import { RequestError } from './api';

let answers: Record<string, { status: number; body: unknown }>;
let calls: string[];

beforeEach(() => {
  answers = {};
  calls = [];
  vi.stubGlobal('fetch', async (input: string) => {
    const path = new URL(input, 'https://x').pathname;
    calls.push(path);
    const a = answers[path] ?? { status: 500, body: { error: 'down' } };
    return new Response(JSON.stringify(a.body), { status: a.status });
  });
});

afterEach(() => {
  vi.unstubAllGlobals();
  localStorage.clear();
});

describe('loadPool — the domains on offer are read from the installation', () => {
  it('answers exactly its list, in its order', async () => {
    answers['/order-domains.json'] = { status: 200, body: { domains: ['two.example', 'one.example'] } };
    expect(await loadPool()).toEqual({ state: 'ready', domains: ['two.example', 'one.example'] });
  });

  it('tells no domains apart from a list that could not be read', async () => {
    answers['/order-domains.json'] = { status: 200, body: { domains: [] } };
    expect(await loadPool()).toEqual({ state: 'empty' });
    answers['/order-domains.json'] = { status: 200, body: {} };
    expect(await loadPool()).toEqual({ state: 'error' });
    delete answers['/order-domains.json'];
    expect(await loadPool()).toEqual({ state: 'error' });
  });

  it('takes a page in the place of the list for an error', async () => {
    vi.stubGlobal('fetch', async () => new Response('<!doctype html><title>Store</title>', { status: 200 }));
    expect(await loadPool()).toEqual({ state: 'error' });
  });
});

describe('settleDomain', () => {
  const domains = ['one.example', 'two.example'];
  it('keeps a served choice', () => {
    expect(settleDomain(domains, 'two.example')).toEqual({ tld: 'two.example', notice: null });
  });
  it('starts with the first one, without a notice, when nothing was chosen', () => {
    expect(settleDomain(domains, '')).toEqual({ tld: 'one.example', notice: null });
  });
  it('says so when a choice had to be given up', () => {
    expect(settleDomain(domains, 'elsewhere.example')).toEqual({
      tld: 'one.example',
      notice: 'Addresses under ".elsewhere.example" are not offered here. Your address is now under ".one.example".',
    });
  });
});

describe('poolProblem', () => {
  it('names why no address can be ordered, and nothing for a served domain', () => {
    const ready = { state: 'ready' as const, domains: ['one.example'] };
    expect(poolProblem(ready, 'one.example')).toBeNull();
    expect(poolProblem(ready, 'elsewhere.example')).toBe(AS.notOffered('elsewhere.example'));
    expect(poolProblem({ state: 'empty' }, 'one.example')).toBe(AS.empty);
    expect(poolProblem({ state: 'error' }, 'one.example')).toBe(AS.unreadable);
  });
});

describe('checkAddress', () => {
  const offered = ['one.example', 'two.example'];
  const taken = { status: 200, body: { available: false } };
  const held = (over: object) => ({
    status: 200,
    body: [{ id: 't1', slug: 'acme', status: 'pending_payment', owner_id: 'u1', parent_domain: 'one.example', ...over }],
  });
  beforeEach(() => { answers['/api/auth/me'] = { status: 200, body: { user: { id: 'u1' } } }; });

  it('free, taken, and not checked are three answers', async () => {
    answers['/api/tenant/check-slug/acme'] = { status: 200, body: { available: true } };
    expect(await checkAddress('acme', 'one.example', offered)).toEqual({ status: 'available' });
    answers['/api/tenant/check-slug/acme'] = taken;
    expect(await checkAddress('acme', 'one.example', offered)).toEqual({ status: 'taken', reason: AS.taken('acme.one.example') });
    delete answers['/api/tenant/check-slug/acme'];
    expect(await checkAddress('acme', 'one.example', offered)).toEqual({ status: 'error' });
  });

  it('does not ask for the organizations of a visitor who is not signed in', async () => {
    answers['/api/tenant/check-slug/acme'] = taken;
    await checkAddress('acme', 'one.example', offered);
    expect(calls).not.toContain('/api/tenant/orgs');
  });

  it('a name held by the customer\'s own unpaid order is his, under the domain he ordered', async () => {
    localStorage.setItem('org-token', 'signed-in');
    answers['/api/tenant/check-slug/acme'] = taken;
    answers['/api/tenant/orgs'] = held({});
    expect(await checkAddress('acme', 'one.example', offered)).toEqual({ status: 'yours' });
    expect(await checkAddress('acme', 'two.example', offered)).toEqual({ status: 'taken', reason: AS.heldUnder('acme', 'one.example') });
  });

  it('a domain that is no longer offered is never advised, and an old order without one names none', async () => {
    localStorage.setItem('org-token', 'signed-in');
    answers['/api/tenant/check-slug/acme'] = taken;
    answers['/api/tenant/orgs'] = held({ parent_domain: 'gone.example' });
    expect(await checkAddress('acme', 'one.example', offered)).toEqual({
      status: 'taken',
      reason: 'You already hold "acme" from an order that is not paid yet, under a domain that is no longer offered. Choose another name.',
    });
    for (const parent_domain of ['', undefined]) {
      answers['/api/tenant/orgs'] = held({ parent_domain });
      expect(await checkAddress('acme', 'one.example', offered)).toEqual({
        status: 'taken',
        reason: 'You already hold "acme" from an order that is not paid yet and names no domain. Choose another name.',
      });
    }
  });

  it('a name held by a colleague\'s unpaid order is taken, under any domain', async () => {
    localStorage.setItem('org-token', 'signed-in');
    answers['/api/tenant/check-slug/acme'] = taken;
    answers['/api/tenant/orgs'] = held({ owner_id: 'u2' });
    for (const tld of ['one.example', 'two.example']) {
      expect(await checkAddress('acme', tld, offered)).toEqual({ status: 'taken', reason: AS.taken(`acme.${tld}`), colleagues: true });
    }
  });

  it('who the customer is cannot be read: the name is taken', async () => {
    localStorage.setItem('org-token', 'signed-in');
    answers['/api/tenant/check-slug/acme'] = taken;
    answers['/api/tenant/orgs'] = held({});
    delete answers['/api/auth/me'];
    expect(await checkAddress('acme', 'one.example', offered)).toEqual({ status: 'taken', reason: AS.taken('acme.one.example') });
  });

  it('tells the owner that his order is paid while it waits for its installation, under any domain', async () => {
    localStorage.setItem('org-token', 'signed-in');
    answers['/api/tenant/check-slug/acme'] = taken;
    const paid = 'Your order for acme.one.example is already paid and waits for its installation. You do not need to pay again.';
    for (const status of ['pending_payment', 'provisioning', 'failed']) {
      answers['/api/tenant/orgs'] = held({ status, paid_not_installed: true });
      for (const tld of offered) expect(await checkAddress('acme', tld, offered)).toEqual({ status: 'taken', reason: paid });
    }
    // A colleague hears nothing about the payment.
    answers['/api/tenant/orgs'] = held({ owner_id: 'u2', status: 'provisioning', paid_not_installed: true });
    expect(await checkAddress('acme', 'one.example', offered)).toEqual({ status: 'taken', reason: AS.taken('acme.one.example'), colleagues: true });
  });

  it('a name of an Organization that is already paid is taken, also for its owner', async () => {
    localStorage.setItem('org-token', 'signed-in');
    answers['/api/tenant/check-slug/acme'] = taken;
    answers['/api/tenant/orgs'] = held({ status: 'active' });
    expect(await checkAddress('acme', 'one.example', offered)).toEqual({ status: 'taken', reason: AS.taken('acme.one.example') });
  });
});

describe('otherAddress', () => {
  it('is null only for the address that was ordered', () => {
    expect(otherAddress({ slug: 'acme', parent_domain: 'one.example' }, 'acme', 'one.example')).toBeNull();
    expect(otherAddress({ slug: 'acme' }, 'acme', 'one.example')).toBeNull();
    expect(otherAddress({ slug: 'acme', parent_domain: 'two.example' }, 'acme', 'one.example')).toBe('acme.two.example');
    expect(otherAddress({ slug: 'acme-2', parent_domain: 'one.example' }, 'acme', 'one.example')).toBe('acme-2.one.example');
  });
});

describe('orderRefusal', () => {
  const refused = (status: number, error: string) => new RequestError(`${status}: raw`, status, JSON.stringify({ error }));
  it('shows the sentence of the service', () => {
    const reason = 'Addresses under "x.example" cannot be made here. Choose one of: one.example.';
    expect(orderRefusal(refused(422, reason), 'acme.x.example')).toBe(reason);
    expect(orderRefusal(refused(409, 'slug is already taken'), 'acme.one.example')).toBe(AS.taken('acme.one.example'));
  });
  it('tells the customer that the order is already paid', () => {
    const paid = 'This order is already paid. Nothing was charged now.';
    expect(orderRefusal(refused(409, paid), 'acme.one.example')).toBe(paid);
    expect(isAlreadyPaid(refused(409, paid))).toBe(true);
  });
  it('takes no other refusal for a paid order', () => {
    const gone = 'This Organization does not exist any more. Nothing was charged.';
    expect(orderRefusal(refused(409, gone), 'acme.one.example')).toBe(gone);
    expect(isAlreadyPaid(refused(409, gone))).toBe(false);
    expect(isAlreadyPaid(refused(503, 'This order is already paid.'))).toBe(false);
    expect(isAlreadyPaid(new RequestError('409: raw', 409, 'not json'))).toBe(false);
    expect(isAlreadyPaid(new Error('This order is already paid.'))).toBe(false);
  });
  it('tells him in the page\'s own words that another change is still running', () => {
    const body = { error: 'words of the server', code: 'organization-busy' };
    expect(orderRefusal(new RequestError('503: raw', 503, JSON.stringify(body)), 'acme.one.example')).toBe(
      'Another change of this Organization is still running. Please wait a moment and try again.',
    );
  });
  it('tells that the catalog does not answer', () => {
    const unread = 'The applications cannot be checked right now. Please try again.';
    expect(orderRefusal(refused(502, unread), 'a.b')).toBe(unread);
  });
  it('keeps the error\'s own message for a code, another status or an unreadable body', () => {
    expect(orderRefusal(refused(503, 'offer-unavailable'), 'a.b')).toBe('503: raw');
    expect(orderRefusal(refused(500, 'some inner fault'), 'a.b')).toBe('500: raw');
    expect(orderRefusal(refused(502, 'dial tcp internal:8083'), 'a.b')).toBe('502: raw');
    expect(orderRefusal(new RequestError('422: raw', 422, 'not json'), 'a.b')).toBe('422: raw');
  });
});

it('normalizeSlug makes one DNS label', () => {
  expect(normalizeSlug('  My Company! ')).toBe('my-company');
});
