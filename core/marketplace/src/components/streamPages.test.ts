// streamPages.test.ts — the pages that follow the state stream of the
// Organization (CTL-710), mounted in jsdom with a stand-in EventSource and
// fetch under fake timers: the ready frame gives the first read, a change
// frame one read, no frame no read while connected, a provision frame shows
// the failed stage, and a late answer never overwrites a newer one.

import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import AppsPage from '../../../console/src/components/AppsPage.svelte';
import JobsPage from '../../../console/src/components/JobsPage.svelte';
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
const PROV = '/api/provisioning/tenant/t-1';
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
