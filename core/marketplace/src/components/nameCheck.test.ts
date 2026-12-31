// What a customer reads under the name of his Organization: the real steps
// against a stand-in that answers as the Organization service does.
import { readFileSync } from 'node:fs';
import { join } from 'node:path';

import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { ADDRESS_STRINGS } from '../lib/address';
import AddonsStep from './AddonsStep.svelte';
import CheckoutStep from './CheckoutStep.svelte';

const OFFER = JSON.parse(readFileSync(join(__dirname, '..', '..', 'fixtures', 'public-packages.json'), 'utf8'));
const CART = {
  plan: 'm', planName: 'M', packageSku: 'plan.m', apps: ['1'], addons: [], orgName: 'Demo Co',
  subdomain: 'demo-co', email: 'demo@example.com', tld: 'example.com',
};
const YOURS = ADDRESS_STRINGS.yours;
const TAKEN = 'is already taken';
const FREE = 'is available';

type Org = { id: string; slug: string; status: string; owner_id: string; parent_domain: string; members: string[] };
let orgs: Org[];
let sessions: Record<string, string>; // token -> user
let renewed: string | null; // the token a refresh gives
let orgsFail: boolean;
let asked: string[];
let held: { path: string; until: Promise<unknown>; fails?: true }[]; // the next answer on a path comes late

function answer(path: string, token: string | null): Response {
  const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status });
  asked.push(path);
  if (path.startsWith('/api/tenant/check-slug/')) {
    return json(200, { available: !orgs.some((o) => path.endsWith('/' + o.slug)) });
  }
  if (path === '/order-domains.json') return json(200, { domains: [CART.tld] });
  if (path === '/api/billing/offer') return json(200, OFFER);
  if (path === '/api/auth/magic-link') return json(200, { message: 'sent', expires_in_sec: 600 });
  if (path === '/api/auth/verify') return json(200, { token: 'token-1', refresh_token: 'r1', user: { id: 'user-1', email: 'demo@example.com', name: 'Demo' } });
  if (path === '/api/auth/refresh') return renewed ? json(200, { token: renewed, refresh_token: 'r2' }) : json(401, { error: 'x' });
  const user = token ? sessions[token] : undefined;
  if (path === '/api/auth/me' || path === '/api/tenant/orgs' || path === '/api/billing/balance') {
    if (!user) return json(401, { error: 'the session is over' });
    if (path === '/api/auth/me') return json(200, { user: { id: user, email: 'demo@example.com', name: 'Demo' } });
    if (path === '/api/billing/balance') return json(200, { credit_baisa: 0, entries: [] });
    if (orgsFail) return json(503, { error: 'x' });
    return json(200, orgs.filter((o) => o.members.includes(user)));
  }
  return json(404, { error: 'not found' });
}

async function settle() {
  for (let r = 0; r < 6; r++) {
    for (let i = 0; i < 40; i++) await Promise.resolve();
    flushSync();
  }
}

let component: ReturnType<typeof mount> | null = null;
async function read(step: typeof CheckoutStep | typeof AddonsStep): Promise<string> {
  component = mount(step as typeof CheckoutStep, { target: document.body });
  await settle();
  vi.advanceTimersByTime(500);
  await settle();
  return document.body.textContent ?? '';
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  sessions = { 'token-1': 'user-1' };
  renewed = null; orgsFail = false; asked = []; held = [];
  orgs = [{ id: 'tenant-1', slug: 'demo-co', status: 'pending_payment', owner_id: 'user-1', parent_domain: CART.tld, members: ['user-1'] }];
  localStorage.clear();
  localStorage.setItem('org-cart', JSON.stringify(CART));
  localStorage.setItem('org-token', 'token-1');
  vi.stubGlobal('fetch', async (input: string, init?: RequestInit) => {
    const path = new URL(input, 'https://x').pathname;
    const late = held.find((h) => h.path === path);
    held = held.filter((h) => h !== late);
    await late?.until;
    if (late?.fails) return new Response('{"error":"x"}', { status: 503 });
    return answer(path, new Headers(init?.headers).get('Authorization')?.replace('Bearer ', '') ?? null);
  });
});

afterEach(() => {
  if (component) unmount(component);
  component = null;
  document.body.innerHTML = '';
  localStorage.clear();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

// The checkout has a field for the name only when the add-ons step was passed over.
describe.each([['the add-ons step', AddonsStep, 'demo-co'], ['the checkout', CheckoutStep, '']] as const)('the name check of %s', (_name, step, subdomain) => {
  const reads = async (wanted: string) => {
    localStorage.setItem('org-cart', JSON.stringify({ ...CART, subdomain }));
    const text = await read(step as typeof CheckoutStep);
    expect(asked).toContain('/api/tenant/check-slug/demo-co');
    for (const t of [YOURS, TAKEN, FREE]) {
      expect(text.includes(`demo-co.example.com ${t}`), t).toBe(t === wanted);
    }
  };

  it('his own name that nobody paid: it is his, and he goes on', () => reads(YOURS));

  it('a name nobody has: it is free', async () => {
    orgs = [];
    await reads(FREE);
  });

  it('the name of a stranger, paid or not: taken, and no word more', async () => {
    orgs[0] = { ...orgs[0], owner_id: 'user-2', members: ['user-2'] };
    await reads(TAKEN);
  });

  it('his own name that is paid: taken', async () => {
    orgs[0].status = 'active';
    await reads(TAKEN);
  });

  it('the unpaid name of a colleague: taken, because only its owner gets it again', async () => {
    orgs[0] = { ...orgs[0], owner_id: 'user-2', members: ['user-2', 'user-1'] };
    await reads(TAKEN);
  });

  it('his Organizations cannot be read: taken, as before', async () => {
    orgsFail = true;
    await reads(TAKEN);
  });
});

it('nobody is signed in: taken, and nothing else is asked', async () => {
  localStorage.removeItem('org-token');
  expect(await read(AddonsStep as typeof CheckoutStep)).toContain(TAKEN);
  expect(asked).not.toContain('/api/tenant/orgs');
});

describe('he signs in at the checkout, with the name he typed before', () => {
  const OWN = `demo-co.example.com ${YOURS}`;
  const signsIn = async () => {
    localStorage.removeItem('org-token');
    expect(await read(CheckoutStep)).not.toContain(OWN);
    document.querySelector('form')!.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await settle();
    const pin = document.querySelector('[data-testid="checkout-pin-input"]') as HTMLInputElement;
    pin.value = '123456';
    pin.dispatchEvent(new Event('input', { bubbles: true }));
    await settle();
    vi.advanceTimersByTime(500);
    await settle();
    expect(document.body.textContent).toContain('demo-co.example.com');
    return document.body.textContent;
  };

  it('it is his own and not paid: the page says so', async () => {
    expect(await signsIn()).toContain(OWN);
  });

  it('it is a stranger\'s: the page does not say so', async () => {
    orgs[0] = { ...orgs[0], owner_id: 'user-2', members: ['user-2'] };
    expect(await signsIn()).not.toContain(OWN);
  });

  it('an older answer that comes after the newer one does not replace it', async () => {
    let meComes = () => {};
    let listFails = () => {};
    held = [
      { path: '/api/auth/me', until: new Promise<void>((r) => { meComes = r; }) },
      { path: '/api/tenant/orgs', until: new Promise<void>((r) => { listFails = r; }), fails: true },
    ];
    await read(CheckoutStep); // the first check waits for his list
    expect(held).toEqual([]);
    meComes(); // the page knows him now and checks again
    await settle();
    vi.advanceTimersByTime(500);
    await settle();
    expect(document.body.textContent).toContain(OWN);
    listFails();
    await settle();
    expect(document.body.textContent).toContain(OWN);
  });
});

it('the add-ons step renews a session that ran out and still knows him', async () => {
  localStorage.setItem('org-token', 'old');
  localStorage.setItem('org-refresh-token', 'r1');
  renewed = 'token-1';
  expect(await read(AddonsStep as typeof CheckoutStep)).toContain(YOURS);
});
