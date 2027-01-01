// changeRefused.test.ts — a change made in the Settings and the Applications
// pages of the Organization console while another change runs: the pages are
// mounted in jsdom, the change is made by clicks, and the sentence is read
// where it is announced. The Team page has its own file, teamPage.test.ts.

import { flushSync, mount, unmount, type Component } from 'svelte';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';

import AppDetail from '../../../console/src/components/AppDetail.svelte';
import AppsPage from '../../../console/src/components/AppsPage.svelte';
import SettingsPage from '../../../console/src/components/SettingsPage.svelte';

const SENTENCE = 'Another change of this Organization is still running. Please wait a moment and try again.';
const ORG = { id: 't-1', name: 'Acme', slug: 'acme', plan_id: 's', apps: ['wp'], status: 'active', created_at: '2026-12-01T00:00:00Z' };
const reads: Record<string, unknown> = {
  '/api/auth/me': { user: { id: 'u-1', email: 'owner@one.example', name: 'Owner' } },
  '/api/organizations': [ORG],
  '/api/organizations/t-1': ORG,
  '/api/catalog/apps': [{ id: 'wp', slug: 'wordpress', name: 'WordPress' }, { id: 'gh', slug: 'ghost', name: 'Ghost' }],
  '/api/provisioning/jobs': [],
  '/api/organizations/t-1/app-statuses': { apps: [] },
  '/api/organizations/t-1/apps/wordpress/uninstall-preview': { purged_services: [], retained_services: [], dependents: [] },
};
let changes: string[];
let page: ReturnType<typeof mount>;

async function settle() {
  for (let i = 0; i < 40; i++) await Promise.resolve();
  flushSync();
}
async function open(component: Component, address = '/') {
  window.history.replaceState({}, '', address);
  page = mount(component, { target: document.body });
  await settle();
}
async function click(find: string | ((b: HTMLButtonElement) => boolean)) {
  const matches = typeof find === 'string' ? (b: HTMLButtonElement) => b.textContent?.trim() === find : find;
  const found = [...document.querySelectorAll('button')].filter(matches);
  expect(found.length).toBeGreaterThan(0);
  // the button of a dialog comes after the one that opened it
  found[found.length - 1].click();
  await settle();
}
function type(input: HTMLInputElement, value: string) {
  input.value = value;
  input.dispatchEvent(new Event('input', { bubbles: true }));
  flushSync();
}
const announced = (role: string) => [...document.querySelectorAll(`[role="${role}"]`)].map((e) => e.textContent?.trim()).filter(Boolean);

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] });
  changes = [];
  // the state stream, connected: the Applications page reads on its first frame
  vi.stubGlobal('EventSource', class {
    readyState = 1;
    onmessage: ((ev: { data: string }) => void) | null = null;
    constructor() {
      void Promise.resolve().then(() => this.onmessage?.({ data: '{"type":"ready","cluster":"c1","kinds":["pod"]}' }));
    }
    close() {}
  });
  vi.stubGlobal('fetch', async (input: string, init?: RequestInit) => {
    const path = new URL(input, 'https://x').pathname;
    const method = init?.method ?? 'GET';
    if (method !== 'GET') changes.push(`${method} ${path}`);
    const status = method !== 'GET' ? 503 : path in reads ? 200 : 404;
    const body = method !== 'GET' ? { error: 'words of the server', code: 'organization-busy' } : reads[path];
    return { ok: status === 200, status, headers: new Headers(), json: async () => body, text: async () => JSON.stringify(body ?? null) };
  });
  localStorage.setItem('org-token', 'tok-1');
});

afterEach(() => {
  unmount(page);
  vi.unstubAllGlobals();
  vi.useRealTimers();
  localStorage.clear();
  sessionStorage.clear();
  document.body.innerHTML = '';
});

it('Settings: the new name is refused, and stays in the field', async () => {
  await open(SettingsPage);
  const name = [...document.querySelectorAll('input')].find((i) => i.value === 'Acme')!;
  type(name, 'Acme Two');
  await click('Save Changes');
  expect(changes).toEqual(['PUT /api/organizations/t-1']);
  expect(announced('alert')).toEqual([SENTENCE]);
  expect(name.value).toBe('Acme Two');
});

it('Settings: the deletion is refused', async () => {
  await open(SettingsPage);
  await click('Delete Organization');
  type(document.querySelector<HTMLInputElement>('input[placeholder="acme"]')!, 'acme');
  await click('Delete Organization');
  expect(changes).toEqual(['DELETE /api/organizations/t-1']);
  expect(announced('alert')).toEqual([SENTENCE]);
});

// The toast of a refusal stays long enough to be read.
async function toastStays() {
  expect(announced('status')).toEqual([SENTENCE]);
  await vi.advanceTimersByTimeAsync(9_000);
  await settle();
  expect(announced('status')).toEqual([SENTENCE]);
  await vi.advanceTimersByTimeAsync(1_000);
  await settle();
  expect(announced('status')).toEqual([]);
}

it('Apps: installing an Application is refused', async () => {
  await open(AppsPage);
  await click((b) => b.textContent?.trim().startsWith('Catalog') ?? false);
  await click((b) => b.title === 'Add to organization');
  await click('Install');
  expect(changes).toEqual(['POST /api/organizations/t-1/apps']);
  await toastStays();
});

it('Apps: removing an Application is refused', async () => {
  await open(AppsPage);
  await click((b) => /^(Remove|Uninstall)/.test(b.title));
  await click('Remove');
  expect(changes).toEqual(['DELETE /api/organizations/t-1/apps/wordpress']);
  await toastStays();
});

it('the page of an Application: installing it is refused', async () => {
  await open(AppDetail, '/app?slug=ghost');
  await click('+ Install');
  await click('Install');
  expect(changes).toEqual(['POST /api/organizations/t-1/apps']);
  await toastStays();
});

it('the page of an Application: removing it is refused', async () => {
  await open(AppDetail, '/app?slug=wordpress');
  await click('Remove');
  document.querySelector<HTMLInputElement>('.confirm-check input')!.click();
  type(document.querySelector<HTMLInputElement>('.confirm-type input')!, 'wordpress');
  await click('Remove');
  expect(changes).toEqual(['DELETE /api/organizations/t-1/apps/wordpress']);
  await toastStays();
});
