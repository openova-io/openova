// launchingWait.test.ts — the wait after "Launch my Organization" (BSS-610):
// the page shows the step that runs, asks until the console answers and
// forwards by itself with a token that is still valid. After the longest time
// that was measured it also offers a way in of the customer's own (SOV-659).

import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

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

const MIN = 60_000;
const START = Date.parse('2026-12-07T10:00:00Z');
const HOST = 'https://console.acme.example.com';
const PROV = '/api/provisioning/tenant/t-1';
const READY = '/api/provisioning/console-ready';
const REFRESH = '/api/auth/refresh';
const ADDRESS = "Securing your console's address";

/** An access token of `sub` that ends `minutes` after the page was opened. */
function jwt(sub: string, minutes: number): string {
  const part = (o: object) => btoa(JSON.stringify(o)).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
  return `${part({ alg: 'HS256' })}.${part({ sub, exp: START / 1000 + minutes * 60 })}.sig`;
}
const forwardOf = (token: string) => `${HOST}/auth/org-handover?token=${encodeURIComponent(token)}`;

type Answer = { status?: number; body?: unknown } | (() => Promise<unknown>);
let answers: Record<string, Answer> = {};
let reads: string[] = [];
let forwards: string[] = [];
let page: ReturnType<typeof mount> | null = null;

const count = (path: string) => reads.filter((p) => p === path).length;
const text = () => (document.body.textContent ?? '').replace(/\s+/g, ' ');
const stages = () =>
  [...document.querySelectorAll('[data-testid="provisioning-stage"]')].map((e) => [
    (e.textContent ?? '').replace(/\s+/g, ' ').trim(),
    e.getAttribute('data-status'),
  ]);
const announced = () => (document.querySelector('[role="status"]')?.textContent ?? '').trim();
const wayIn = () => document.querySelector<HTMLAnchorElement>('[data-testid="launching-open-console"]');
const actions = () => [...document.querySelectorAll('a, button')].map((e) => e.textContent!.trim());
const statusOf = (name: string) => stages().find(([t]) => t!.includes(name))?.[1];

async function settle() {
  for (let i = 0; i < 40; i++) await Promise.resolve();
  flushSync();
}
async function wait(ms: number) {
  await vi.advanceTimersByTimeAsync(ms);
  await settle();
}
async function open(token = 'tok-hand', search?: string) {
  vi.stubGlobal('location', {
    search: search ?? `?host=${encodeURIComponent(HOST)}&token=${token}&tenant=t-1`,
    replace: (url: string) => forwards.push(url),
  });
  page = mount(LaunchingStep, { target: document.body });
  await settle();
}
/** The ready frame of the state stream: the page reads the status. */
async function connect() {
  Source.all[0].send({ type: 'ready', cluster: 'c1', kinds: ['pod'], at: '2026-12-07T10:00:00Z' });
  await settle();
}
const provision = (status: string, ...steps: [string, string][]) => ({
  body: { status, steps: steps.map(([name, s]) => ({ name, status: s })) },
});
const consoleAnswers = () => (answers[READY] = { body: { ready: true } });

beforeEach(() => {
  vi.useFakeTimers({ now: START, toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval', 'Date'] });
  Source.all = [];
  reads = [];
  forwards = [];
  answers = {
    [READY]: { body: { ready: false } },
    [PROV]: provision('provisioning', ['Creating Organization', 'completed'], ['Provisioning vCluster', 'running']),
  };
  vi.stubGlobal('EventSource', Source);
  vi.stubGlobal('fetch', async (input: string) => {
    const path = new URL(input, 'https://x').pathname;
    reads.push(path);
    const a = answers[path] ?? { status: 404 };
    const body = typeof a === 'function' ? await a() : a.body;
    const status = typeof a === 'function' ? 200 : (a.status ?? 200);
    return { ok: status === 200, status, json: async () => body, text: async () => JSON.stringify(body ?? null) };
  });
});

afterEach(() => {
  if (page) unmount(page);
  page = null;
  vi.unstubAllGlobals();
  vi.useRealTimers();
  localStorage.clear();
  document.body.innerHTML = '';
});

describe('the wait for the console', () => {
  it.each([7, 25])('forwards by itself when the console answers after %i minutes', async (minutes) => {
    await open();
    await connect();
    await wait(minutes * MIN);
    expect(forwards).toEqual([]);
    expect(Source.all[0].readyState).toBe(1);
    consoleAnswers();
    await wait(8_000);
    expect(forwards).toEqual([forwardOf('tok-hand')]);
    // and only once, with nothing left running
    const asked = count(READY);
    await wait(5 * MIN);
    expect(forwards).toHaveLength(1);
    expect(count(READY)).toBe(asked);
  });

  it('promises no number of minutes and no mail, and says when it takes longer', async () => {
    await open();
    await connect();
    expect(text()).toContain('usually takes several minutes');
    expect(text()).not.toContain('taking longer than usual');
    await wait(8 * MIN);
    expect(text()).not.toContain('taking longer than usual');
    await wait(2_000);
    expect(text()).toContain('taking longer than usual');
    expect(text()).toContain('opens by itself the moment it answers');
    // the step that runs stays in sight
    expect(statusOf('Provisioning vCluster')).toBe('running');
    expect(text()).not.toMatch(/under a minute|\d+ (to \d+ )?minutes|email/i);
  });

  it('shows what is still awaited when the workflow is done and the certificate is not', async () => {
    await open();
    await connect();
    expect(statusOf('Provisioning vCluster')).toBe('running');
    expect(statusOf(ADDRESS)).toBe('pending');
    answers[PROV] = provision('completed', ['Creating Organization', 'completed'], ['Provisioning vCluster', 'completed']);
    Source.all[0].send({ cluster: 'c1', kind: 'provision', type: 'MODIFIED', object: null, at: '2026-12-07T10:00:02Z' });
    await wait(500);
    expect(statusOf(ADDRESS)).toBe('running');
    expect(forwards).toEqual([]);
    consoleAnswers();
    await wait(8_000);
    expect(statusOf(ADDRESS)).toBe('completed');
    expect(forwards).toHaveLength(1);
  });

  it('offers no way in before the longest measured time, then a link beside the wait (SOV-659)', async () => {
    await open();
    await wait(8 * MIN);
    expect(document.querySelectorAll('a, button')).toHaveLength(0);
    await wait(2_000);
    const link = wayIn()!;
    // the sign-in of the console, in a new tab, and no token for a host that
    // has not answered
    expect(link.href).toBe(`${HOST}/login`);
    expect(link.target).toBe('_blank');
    expect(link.rel).toContain('noopener');
    expect(text()).toContain("If that tab shows an error, your console isn't ready yet");
    // a console the probe never sees: the link stays and the page keeps asking
    const asked = count(READY);
    await wait(60 * MIN);
    expect(wayIn()).not.toBeNull();
    expect(count(READY)).toBeGreaterThan(asked);
    expect(forwards).toEqual([]);
    consoleAnswers();
    await wait(8_000);
    expect(forwards).toEqual([forwardOf('tok-hand')]);
    expect(wayIn()).toBeNull();
  });

  it('tells a screen reader each change the page makes by itself', async () => {
    await open();
    const region = document.querySelector('[role="status"]');
    expect(region).not.toBeNull();
    expect(announced()).toBe('');
    await wait(8 * MIN + 2_000);
    expect(announced()).toContain('taking longer than usual');
    consoleAnswers();
    await wait(8_000);
    expect(announced()).toBe('Opening your console…');
    // one region for the whole wait, not a new one with each text
    expect(document.querySelector('[role="status"]')).toBe(region);
  });

  it('shows no invented step while no status is known, and still forwards', async () => {
    delete answers[PROV];
    await open();
    await connect();
    await wait(6 * MIN);
    expect(stages()).toEqual([]);
    expect(text()).toContain('Setting up your console');
    consoleAnswers();
    await wait(8_000);
    expect(forwards).toHaveLength(1);
  });

  it('stops at a failed provision and does not forward', async () => {
    await open();
    answers[PROV] = provision('failed', ['Provisioning vCluster', 'failed']);
    await connect();
    expect(text()).toContain('Something went wrong at the Provisioning vCluster stage');
    expect(stages()).toHaveLength(1);
    expect(announced()).toBe("Provisioning didn't finish. Something went wrong at the Provisioning vCluster stage.");
    // the order is paid: nothing here leads to a second one
    expect(text()).toContain('please do not order or pay again');
    expect(actions()).toEqual(['Check again']);
    consoleAnswers();
    await wait(10 * MIN);
    expect(forwards).toEqual([]);
  });

  it('checks a failed provision again: still failed, then started again by support, then forwards', async () => {
    const checkAgain = async () => {
      document.querySelector<HTMLButtonElement>('[data-testid="launching-retry"]')!.click();
      await settle();
      Source.all.at(-1)!.send({ type: 'ready', cluster: 'c1', kinds: ['pod'], at: '2026-12-07T10:00:00Z' });
      await settle();
    };
    await open();
    answers[PROV] = provision('failed', ['Provisioning vCluster', 'failed']);
    await connect();
    await checkAgain();
    expect(text()).toContain("Provisioning didn't finish");
    expect(actions()).toEqual(['Check again']);
    answers[PROV] = provision('provisioning', ['Provisioning vCluster', 'running']);
    await checkAgain();
    expect(text()).toContain('Setting up your console');
    expect(statusOf('Provisioning vCluster')).toBe('running');
    expect(actions()).toEqual([]);
    consoleAnswers();
    await wait(8_000);
    expect(forwards).toEqual([forwardOf('tok-hand')]);
  });

  it('keeps forwarding when a status read that was under way reports a failure', async () => {
    let answer!: (body: unknown) => void;
    answers[PROV] = () => new Promise((res) => (answer = res));
    await open();
    await connect();
    consoleAnswers();
    await wait(8_000);
    expect(forwards).toHaveLength(1);
    answer(provision('failed', ['Provisioning vCluster', 'failed']).body);
    await settle();
    expect(text()).toContain('Opening your console');
  });

  it('says so when the address of the console is missing, and asks nothing', async () => {
    await open('', '');
    await wait(MIN);
    expect(text()).not.toContain('several minutes');
    expect(reads).toEqual([]);
    expect(forwards).toEqual([]);
  });
});

describe('the token of the forward', () => {
  // The console the server named for the Organization (setActiveOrgConsoleHost).
  beforeEach(() => localStorage.setItem('org-active-console-host', 'console.acme.example.com'));

  const late = async (token: string) => {
    await open(token);
    await wait(16 * MIN);
    consoleAnswers();
    await wait(8_000);
  };

  it('hands on the token of the order while it is valid, without a renewal', async () => {
    localStorage.setItem('org-refresh-token', 'r-1');
    const token = jwt('u-1', 15);
    await open(token);
    await wait(7 * MIN);
    consoleAnswers();
    await wait(8_000);
    expect(forwards).toEqual([forwardOf(token)]);
    expect(count(REFRESH)).toBe(0);
  });

  it('takes the session of the storefront when that one is still valid', async () => {
    const held = jwt('u-1', 40);
    localStorage.setItem('org-token', held);
    await late(jwt('u-1', 15));
    expect(forwards).toEqual([forwardOf(held)]);
    expect(count(REFRESH)).toBe(0);
  });

  it.each([
    ['ended', 31],
    ['ended by the clock of the device', 5],
  ])('renews a session that has %s, once, and never puts the refresh token in the address', async (_, minutes) => {
    const renewed = jwt('u-1', minutes);
    localStorage.setItem('org-token', jwt('u-1', 14));
    localStorage.setItem('org-refresh-token', 'r-1');
    answers[REFRESH] = { body: { token: renewed, refresh_token: 'r-2' } };
    await late(jwt('u-1', 14));
    expect(count(REFRESH)).toBe(1);
    expect(forwards).toEqual([forwardOf(renewed)]);
  });

  it.each([401, 503])('opens the sign-in of the console when the renewal answers %i', async (status) => {
    localStorage.setItem('org-token', jwt('u-1', 15));
    localStorage.setItem('org-refresh-token', 'r-1');
    answers[REFRESH] = { status, body: {} };
    await late(jwt('u-1', 15));
    expect(forwards).toEqual([`${HOST}/login`]);
  });

  it('never hands over the session of another person', async () => {
    localStorage.setItem('org-token', jwt('u-2', 40));
    await late(jwt('u-1', 15));
    expect(forwards).toEqual([`${HOST}/login`]);
  });

  it.each([
    ['another console', 'console.other.example.net'],
    ['a longer name that begins the same', 'console.acme.example.com.example.net'],
    ['no console', ''],
  ])('hands the session to no address but the one the server named: %s was named', async (_, named) => {
    localStorage.setItem('org-active-console-host', named);
    localStorage.setItem('org-token', jwt('u-1', 40));
    localStorage.setItem('org-refresh-token', 'r-1');
    await late(jwt('u-1', 15));
    expect(forwards).toEqual([`${HOST}/login`]);
    expect(count(REFRESH)).toBe(0);
  });

  it('does not let a renewal that hangs hold the forward', async () => {
    localStorage.setItem('org-refresh-token', 'r-1');
    answers[REFRESH] = () => new Promise(() => {});
    await late(jwt('u-1', 15));
    await wait(5_000);
    expect(forwards).toEqual([`${HOST}/login`]);
  });
});
