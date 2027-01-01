// streamPages.test.ts — the pages that follow the state stream of the
// Organization (CTL-710), mounted in jsdom with a stand-in EventSource and
// fetch under fake timers: the ready frame gives the first read, a change
// frame one read, no frame no read while connected, a provision frame shows
// the failed stage, and a late answer never overwrites a newer one.

import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import AppsPage from '../../../console/src/components/AppsPage.svelte';
import JobsPage from '../../../console/src/components/JobsPage.svelte';
import { ownerEmailCorrected } from '../lib/api';
import LaunchingStep from './LaunchingStep.svelte';

class Source {
  static all: Source[] = [];
  readyState = 0;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  constructor(public url: string) {
    Source.all.push(this);
  }
  close() {
    this.readyState = 2;
  }
  send(frame: object) {
    this.readyState = 1;
    this.onmessage?.({ data: JSON.stringify(frame) } as MessageEvent);
  }
}
const READY = { type: 'ready', cluster: 'c1', kinds: ['pod'], at: '2026-12-07T10:00:00Z' };
const POD = { cluster: 'c1', kind: 'pod', type: 'MODIFIED', object: { metadata: { name: 'wp-0', namespace: 'acme' } }, at: '2026-12-07T10:00:01Z' };
const PROVISION = { cluster: 'c1', kind: 'provision', type: 'MODIFIED', object: null, at: '2026-12-07T10:00:02Z' };
const MIN = 60_000;
const SIGN_IN = 'Preparing sign-in for your Organization. The app installs by itself as soon as sign-in is ready.';
const PROV = '/api/provisioning/tenant/t-1';
const ORG = '/api/tenant/orgs/t-1';
const STATUSES = '/api/organizations/t-1/app-statuses';

// answers: path → the body of a 200, or a function that gives it later;
// a path without an answer is a 404.
let answers: Record<string, unknown> = {};
let reads: string[] = [];
// The Authorization of each read, and the paths that refuse an ended token.
let bearers: Array<[string, string | undefined]> = [];
const bearerOf = (path: string) => bearers.filter(([p]) => p === path).map(([, b]) => b);
let ended = '';
const count = (path: string) => reads.filter((p) => p === path).length;
const later = () => {
  let answer!: (body: unknown) => void;
  return { body: () => new Promise((res) => (answer = res)), answer: (body: unknown) => answer(body) };
};

async function settle() {
  for (let i = 0; i < 30; i++) await Promise.resolve();
  flushSync();
}
async function wait(ms: number) {
  await vi.advanceTimersByTimeAsync(ms);
  await settle();
}
const text = () => document.body.textContent ?? '';
// the path and the token a stream was opened with
const opened = (s: Source) => {
  const u = new URL(s.url, 'https://x');
  return [u.pathname, u.searchParams.get('access_token')];
};

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval', 'Date'] });
  Source.all = [];
  reads = [];
  bearers = [];
  ended = '';
  vi.stubGlobal('EventSource', Source);
  vi.stubGlobal('fetch', async (input: string, init?: RequestInit) => {
    const path = new URL(input, 'https://x').pathname;
    reads.push(path);
    const bearer = (init?.headers as Record<string, string> | undefined)?.Authorization;
    bearers.push([path, bearer]);
    if (ended && bearer === `Bearer ${ended}`) {
      return { ok: false, status: 401, headers: new Headers(), json: async () => ({}), text: async () => '{}' };
    }
    const a = answers[path];
    const body = typeof a === 'function' ? await a() : a;
    const status = body === undefined ? 404 : 200;
    return { ok: status === 200, status, json: async () => body, text: async () => JSON.stringify(body ?? null) };
  });
  localStorage.setItem('org-token', 'tok-1');
});

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
  localStorage.clear();
  sessionStorage.clear();
  document.body.innerHTML = '';
});

describe('LaunchingStep', () => {
  beforeEach(() => {
    window.history.replaceState({}, '', '/launching/?host=https%3A%2F%2Fconsole.acme.omani.homes&token=tok-hand&tenant=t-1');
    answers = { '/api/provisioning/console-ready': { ready: false }, [PROV]: { status: 'provisioning', steps: [{ name: 'Creating Organization', status: 'running' }] } };
  });

  const PROBLEM = 'Your order cannot be finished with the address a@b.example. Please enter another address of yours.';
  const form = () => document.querySelector('[data-testid="correct-address"]') as HTMLFormElement | null;

  // the two steps of the form: the address, and the code mailed to it
  async function fill(value: string) {
    const field = form()!.querySelector('input')!;
    field.value = value;
    field.dispatchEvent(new Event('input', { bubbles: true }));
    flushSync();
    form()!.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await settle();
  }
  async function correct(address: string) {
    answers['/api/auth/magic-link'] = { message: 'sent' };
    answers['/api/auth/verify'] = { token: 'tok-new', refresh_token: 'ref-new' };
    await fill(address);
    await fill('123456');
  }

  it('shows an order that waits for another address, and follows it again after the correction', async () => {
    answers[ORG] = { id: 't-1', status: 'provisioning', owner_email_problem: PROBLEM };
    const page = mount(LaunchingStep, { target: document.body });
    await settle();
    expect(document.querySelector('[data-testid="correct-address-problem"]')?.textContent).toBe(PROBLEM);
    const probes = count('/api/provisioning/console-ready');
    await wait(MIN);
    expect(count('/api/provisioning/console-ready')).toBe(probes);

    answers[ORG] = { id: 't-1', status: 'provisioning' };
    await correct('new@example.com');
    expect(form() === null).toBe(true);
    expect(text()).toContain('Setting up your console');
    expect(count('/api/provisioning/console-ready')).toBe(probes + 1);
    // the session still names the old address: the console asks for a sign-in
    expect(ownerEmailCorrected('t-1')).toBe(true);
    unmount(page);
  });

  const RUN = '1760000000002'; // the launch the correction started
  const FAILED = { status: 'failed', steps: [{ name: 'Provisioning vCluster', status: 'failed' }] };

  it.each([true, false])('does not show the failure of the first attempt after a correction, storage open: %s', async (open) => {
    if (!open) vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new Error('blocked'); });
    answers[ORG] = { id: 't-1', status: 'failed', owner_email_problem: PROBLEM };
    answers[PROV] = FAILED;
    const page = mount(LaunchingStep, { target: document.body });
    await settle();
    answers[ORG] = { id: 't-1', status: 'provisioning', launch_run: RUN };
    await correct('new@example.com');
    const stream = Source.all[Source.all.length - 1];
    stream.send(READY);
    await settle();
    expect(text()).not.toContain("Provisioning didn't finish");
    expect(text()).toContain('Setting up your console');

    // nor that of an earlier launch again
    answers[PROV] = { ...FAILED, launch_run: '1760000000001' };
    stream.send(PROVISION);
    await wait(500);
    expect(text()).not.toContain("Provisioning didn't finish");

    // the end of the new attempt is told
    answers[PROV] = { ...FAILED, launch_run: RUN };
    stream.send(PROVISION);
    await wait(500);
    expect(text()).toContain("Provisioning didn't finish");
    unmount(page);
  });

  it.each([
    ['1760000000002', false],
    ['before-payment', true],
  ])('opened after a correction at the checkout (%s), tells a failure without a correction: %s', async (mark, told) => {
    localStorage.setItem('org-owner-corrected:t-1', mark);
    answers[PROV] = FAILED;
    const page = mount(LaunchingStep, { target: document.body });
    await settle();
    Source.all[0].send(READY);
    await settle();
    expect(text().includes("Provisioning didn't finish")).toBe(told);
    unmount(page);
  });

  it('asks once more when the order failed and the first answer was not read', async () => {
    const page = mount(LaunchingStep, { target: document.body });
    await settle();
    answers[ORG] = { id: 't-1', status: 'failed', owner_email_problem: PROBLEM };
    answers[PROV] = { status: 'failed', steps: [] };
    Source.all[0].send(READY);
    await settle();
    expect(form() === null).toBe(false);
    unmount(page);
  });

  it.each([
    [false, 'https://console.acme.omani.homes/auth/org-handover?token=tok-hand'],
    [true, 'https://console.acme.omani.homes/login'],
  ])('opens the console, corrected before: %s', async (corrected, url) => {
    if (corrected) localStorage.setItem('org-owner-corrected:t-1', '1760000000002');
    answers['/api/provisioning/console-ready'] = { ready: true };
    const replace = vi.fn();
    vi.stubGlobal('window', new Proxy(window, {
      get: (w, key) => (key === 'location' ? { search: w.location.search, replace } : Reflect.get(w, key, w)),
    }));
    const page = mount(LaunchingStep, { target: document.body });
    await settle();
    expect(replace.mock.calls).toEqual([[url]]);
    unmount(page);
  });

  it('reads on the ready frame, once per change frame, and never while connected without one', async () => {
    const page = mount(LaunchingStep, { target: document.body });
    await settle();
    // the session the storefront holds wins over the handed token
    expect(opened(Source.all[0])).toEqual(['/api/stream/organizations/t-1', 'tok-1']);
    expect(count(PROV)).toBe(0);
    Source.all[0].send(READY);
    await settle();
    expect(count(PROV)).toBe(1);
    await wait(4 * MIN);
    expect(count(PROV)).toBe(1);
    Source.all[0].send(POD);
    await wait(499);
    expect(count(PROV)).toBe(1);
    await wait(1);
    expect(count(PROV)).toBe(2);
    // the settle read, 35 s after the last frame, and nothing before it
    await wait(34_499);
    expect(count(PROV)).toBe(2);
    await wait(1);
    expect(count(PROV)).toBe(3);
    unmount(page);
  });

  it('says that an app waits for the sign-in of its Organization', async () => {
    answers[PROV] = { status: 'provisioning', steps: [{ name: 'Deploying WordPress', status: 'running', message: SIGN_IN }] };
    const page = mount(LaunchingStep, { target: document.body });
    await settle();
    Source.all[0].send(READY);
    await settle();
    expect(document.querySelector('[data-testid="stage-waits"]')?.textContent).toBe(SIGN_IN);
    // and a screen reader is told it, in the region that stands from the start
    expect(document.querySelector('[role="status"]')?.textContent).toBe(SIGN_IN);
    answers[PROV] = { status: 'provisioning', steps: [{ name: 'Deploying WordPress', status: 'running' }] };
    Source.all[0].send(PROVISION);
    await wait(500);
    expect(text()).not.toContain(SIGN_IN);
    unmount(page);
  });

  it('shows the failed stage when a provision frame announces the failure', async () => {
    localStorage.removeItem('org-token');
    const page = mount(LaunchingStep, { target: document.body });
    await settle();
    // no session held: the token handed for the console handover
    expect(opened(Source.all[0])).toEqual(['/api/stream/organizations/t-1', 'tok-hand']);
    Source.all[0].send(READY);
    await settle();
    answers[PROV] = { status: 'failed', steps: [{ name: 'Provisioning vCluster', status: 'failed' }] };
    Source.all[0].send(PROVISION);
    await wait(500);
    expect(text()).toContain('Something went wrong at the Provisioning vCluster stage');
    // what happens next, and no way that leads to a second order
    expect(text()).toContain('Your order stays on record: please do not order or pay again.');
    expect(text()).toContain('they can start the setup again');
    expect(document.querySelector('a[href="/checkout"]')).toBeNull();
    expect(Source.all[0].readyState).toBe(2);
    expect(bearerOf(PROV)).toEqual(['Bearer tok-hand', 'Bearer tok-hand']);
    unmount(page);
  });

  it('reads the launch in the name of the signed-in customer, also after the session was renewed', async () => {
    localStorage.setItem('org-refresh-token', 'r-1');
    answers['/api/auth/refresh'] = { token: 'tok-2', refresh_token: 'r-2' };
    const page = mount(LaunchingStep, { target: document.body });
    await settle();
    Source.all[0].send(READY);
    await settle();
    expect(bearerOf(PROV)).toEqual(['Bearer tok-1']);
    ended = 'tok-1';
    answers[PROV] = { status: 'provisioning', steps: [{ name: 'Deploying WordPress', status: 'running' }] };
    Source.all[0].send(PROVISION);
    await wait(500);
    await settle();
    expect(bearerOf(PROV)).toEqual(['Bearer tok-1', 'Bearer tok-1', 'Bearer tok-2']);
    expect(text()).toContain('Deploying WordPress');
    unmount(page);
  });

  it('says that it no longer follows once its token is refused, and follows again after a sign-in in another tab', async () => {
    localStorage.clear();
    ended = 'tok-hand';
    const page = mount(LaunchingStep, { target: document.body });
    await settle();
    Source.all[0].send(READY);
    await settle();
    expect(text()).toContain('no longer follows your launch');
    localStorage.setItem('org-token', 'tok-3');
    answers[PROV] = { status: 'provisioning', steps: [{ name: 'Deploying WordPress', status: 'running' }] };
    window.dispatchEvent(new StorageEvent('storage', { key: 'org-token', oldValue: null, newValue: 'tok-3' }));
    await settle();
    Source.all[Source.all.length - 1].send(READY);
    await settle();
    expect(bearerOf(PROV).at(-1)).toBe('Bearer tok-3');
    expect(text()).toContain('Deploying WordPress');
    expect(text()).not.toContain('no longer follows your launch');
    unmount(page);
  });

  it('says that the renewal did not go through while the session still stands, and reads again by itself', async () => {
    localStorage.setItem('org-refresh-token', 'r-1');
    ended = 'tok-1'; // and /api/auth/refresh has no answer: not a refusal
    const page = mount(LaunchingStep, { target: document.body });
    await settle();
    Source.all[0].send(READY);
    await settle();
    expect(text()).toContain('Your sign-in could not be renewed just now.');
    expect(text()).toContain('tries again by itself');
    expect(text()).not.toContain('Your sign-in has ended');
    expect(localStorage.getItem('org-token')).toBe('tok-1');
    answers['/api/auth/refresh'] = { token: 'tok-2', refresh_token: 'r-2' };
    answers[PROV] = { status: 'provisioning', steps: [{ name: 'Deploying WordPress', status: 'running' }] };
    await wait(30_000);
    expect(text()).toContain('Deploying WordPress');
    expect(text()).not.toContain('could not be renewed');
    // answered again: no further read without a frame
    const reached = count(PROV);
    await wait(2 * MIN);
    expect(count(PROV)).toBe(reached);
    unmount(page);
  });

  it('keeps the newest status when two reads answer out of order', async () => {
    const page = mount(LaunchingStep, { target: document.body });
    await settle();
    const first = later();
    answers[PROV] = first.body;
    Source.all[0].send(READY);
    await settle();
    answers[PROV] = { status: 'provisioning', steps: [{ name: 'Deploying WordPress', status: 'running' }] };
    Source.all[0].send(POD);
    await wait(500);
    first.answer({ status: 'failed', steps: [{ name: 'Creating Organization', status: 'failed' }] });
    await settle();
    expect(text()).toContain('Deploying WordPress');
    expect(text()).not.toContain('Something went wrong');
    unmount(page);
  });
});

describe('the console pages', () => {
  const ORG = { id: 't-1', name: 'Acme', slug: 'acme', plan_id: 'p', apps: ['wp'], status: 'active', created_at: '2026-12-01T00:00:00Z' };
  const serving = (ready: number) => ({ apps: [{ id: 'wp', pod_status: 'Running', ready_replicas: ready, total_replicas: 1 }] });
  beforeEach(() => {
    window.history.replaceState({}, '', '/apps');
    answers = {
      '/api/auth/me': { user: { id: 'u-1', email: 'a@acme.omani.homes', name: 'A' } },
      '/api/organizations': [ORG],
      '/api/organizations/t-1': ORG,
      '/api/catalog/apps': [{ id: 'wp', slug: 'wordpress', name: 'WordPress' }],
      '/api/provisioning/jobs': [],
      [STATUSES]: serving(1),
      [PROV]: { status: 'provisioning', progress: 10, steps: [] },
    };
  });

  it('AppsPage reads the statuses and the provision on the ready frame and once per change frame', async () => {
    const page = mount(AppsPage, { target: document.body });
    await settle();
    expect(opened(Source.all[0])).toEqual(['/api/stream/organizations/t-1', 'tok-1']);
    expect([count(STATUSES), count(PROV)]).toEqual([0, 0]);
    Source.all[0].send(READY);
    await settle();
    expect([count(STATUSES), count(PROV)]).toEqual([1, 1]);
    await wait(10 * MIN);
    expect([count(STATUSES), count(PROV)]).toEqual([1, 1]);
    Source.all[0].send(POD);
    await wait(500);
    expect([count(STATUSES), count(PROV)]).toEqual([2, 2]);
    unmount(page);
  });

  it('AppsPage says on the card that an app waits for the sign-in of its Organization', async () => {
    answers[PROV] = { status: 'provisioning', progress: 50, steps: [{ name: 'Deploying WordPress', status: 'running', message: SIGN_IN }] };
    const page = mount(AppsPage, { target: document.body });
    await settle();
    Source.all[0].send(READY);
    await settle();
    expect(document.querySelector('.app-waits')?.textContent).toBe(SIGN_IN);
    expect(text()).toContain('INSTALLING');
    unmount(page);
  });

  it('AppsPage keeps the newest statuses and provision when two reads answer out of order', async () => {
    const page = mount(AppsPage, { target: document.body });
    await settle();
    const statuses = later();
    const provision = later();
    answers[STATUSES] = statuses.body;
    answers[PROV] = provision.body;
    Source.all[0].send(READY);
    await settle();
    answers[STATUSES] = serving(1);
    answers[PROV] = { status: 'provisioning', progress: 50, steps: [] };
    Source.all[0].send(POD);
    await wait(500);
    statuses.answer(serving(0));
    provision.answer({ status: 'provisioning', progress: 10, steps: [] });
    await settle();
    expect(text()).toContain('Provisioning · 50%');
    expect(text()).toContain('INSTALLED');
    expect(text()).not.toContain('NOT SERVING');
    unmount(page);
  });

  it('JobsPage follows an in-flight provision: one read per change frame, none while connected without one', async () => {
    const page = mount(JobsPage, { target: document.body });
    await settle();
    // the first read decides whether to follow; the ready frame reads once more
    expect(count(PROV)).toBe(1);
    expect(opened(Source.all[0])).toEqual(['/api/stream/organizations/t-1', 'tok-1']);
    Source.all[0].send(READY);
    await settle();
    expect(count(PROV)).toBe(2);
    await wait(10 * MIN);
    expect(count(PROV)).toBe(2);
    answers[PROV] = { status: 'completed', progress: 100, steps: [] };
    Source.all[0].send(PROVISION);
    await wait(500);
    expect(count(PROV)).toBe(3);
    // completed: the stream is closed and nothing reads any more
    expect(Source.all[0].readyState).toBe(2);
    await wait(10 * MIN);
    expect(count(PROV)).toBe(3);
    unmount(page);
  });

  it('JobsPage keeps the newest provision when two reads answer out of order', async () => {
    const page = mount(JobsPage, { target: document.body });
    await settle();
    const first = later();
    answers[PROV] = first.body;
    Source.all[0].send(READY);
    await settle();
    answers[PROV] = { status: 'provisioning', progress: 50, steps: [{ name: 'Deploying WordPress', status: 'running' }] };
    Source.all[0].send(PROVISION);
    await wait(500);
    first.answer({ status: 'failed', progress: 10, steps: [{ name: 'Creating Organization', status: 'failed' }] });
    await settle();
    expect(Source.all[0].readyState).toBe(1);
    expect(text()).toContain('Deploying WordPress');
    unmount(page);
  });
});
