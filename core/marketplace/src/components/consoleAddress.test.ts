// consoleAddress.test.ts — BSS-604: the pages of the Organization console show
// and open the address the Organization was sold, mounted in jsdom like
// streamPages.test.ts.

import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import AppDetail from '../../../console/src/components/AppDetail.svelte';
import AppsPage from '../../../console/src/components/AppsPage.svelte';
import DashboardPage from '../../../console/src/components/DashboardPage.svelte';
import DomainsPage from '../../../console/src/components/DomainsPage.svelte';
import SettingsPage from '../../../console/src/components/SettingsPage.svelte';
import { ADDRESS_UNKNOWN } from '../../../console/src/lib/orgAddress';

const ORG = {
  id: 't-1', name: 'Acme', slug: 'acme', subdomain: 'acme', plan_id: 'p', apps: ['wp'],
  status: 'active', created_at: '2026-12-01T00:00:00Z',
};
const SOLD = { ...ORG, parent_domain: 'two.example' };
const open = vi.fn();
let page: Record<string, unknown> | undefined;

async function show(component: unknown, org: typeof ORG, url = '/') {
  window.history.replaceState({}, '', url);
  const answers: Record<string, unknown> = {
    '/api/auth/me': { user: { id: 'u-1', email: 'a@one.example', name: 'A' } },
    '/api/organizations': [org],
    [`/api/organizations/${org.id}`]: org,
    '/api/domain/list': [],
    '/api/catalog/apps': [{ id: 'wp', slug: 'wordpress', name: 'WordPress' }],
    '/api/provisioning/jobs': [],
    [`/api/organizations/${org.id}/app-statuses`]: { apps: [{ id: 'wp', pod_status: 'Running', ready_replicas: 1, total_replicas: 1 }] },
    [`/api/provisioning/tenant/${org.id}`]: { status: 'completed', progress: 100, steps: [], apps: ['wp'] },
  };
  vi.stubGlobal('fetch', async (input: string) => {
    const body = answers[new URL(input, 'https://x').pathname];
    const status = body === undefined ? 404 : 200;
    return { ok: status === 200, status, json: async () => body, text: async () => JSON.stringify(body ?? null) };
  });
  page = mount(component as typeof AppsPage, { target: document.body }) as Record<string, unknown>;
  await settle();
}
async function settle() {
  for (let i = 0; i < 60; i++) await Promise.resolve();
  flushSync();
}
const text = () => document.body.textContent ?? '';

beforeEach(() => {
  open.mockReset();
  vi.stubGlobal('open', open);
  // the stream says ready at once: a page reads only after that frame
  vi.stubGlobal('EventSource', class {
    onmessage: ((ev: { data: string }) => void) | null = null;
    constructor() { queueMicrotask(() => this.onmessage?.({ data: JSON.stringify({ type: 'ready', kinds: ['pod'] }) })); }
    close() {}
  });
  localStorage.setItem('org-token', 'tok-1');
});
afterEach(() => {
  if (page) unmount(page);
  page = undefined;
  vi.unstubAllGlobals();
  localStorage.clear();
  sessionStorage.clear();
  document.body.innerHTML = '';
});

describe('the console shows the address that was sold', () => {
  it('on the dashboard', async () => {
    await show(DashboardPage, SOLD);
    expect(text()).toContain('acme.two.example');
  });

  it('on the domains page, and says when it is not known', async () => {
    await show(DomainsPage, SOLD);
    expect(text()).toContain('acme.two.example');
    unmount(page!);
    document.body.innerHTML = '';
    await show(DomainsPage, ORG);
    expect(text()).toContain(ADDRESS_UNKNOWN);
  });

  it('in the settings', async () => {
    await show(SettingsPage, SOLD);
    expect([...document.querySelectorAll('input')].map((i) => i.value)).toContain('acme.two.example');
  });
});

describe('the console opens an app under the address that was sold', () => {
  const openButton = () => document.querySelector<HTMLButtonElement>('button.icon-btn.open')!;

  it('from the list of apps', async () => {
    await show(AppsPage, SOLD, '/apps');
    openButton().click();
    expect(open.mock.calls[0][0]).toBe('https://acme.two.example/wordpress');
  });

  it('and opens nothing from the list when the address is not known', async () => {
    await show(AppsPage, { ...ORG, id: 't-2' }, '/apps'); // the shared store keeps an Organization by its id
    expect(openButton().disabled).toBe(true);
    expect(openButton().title).toBe(ADDRESS_UNKNOWN);
  });

  it('from the page of the app, when no launch address was answered', async () => {
    await show(AppDetail, SOLD, '/app?slug=wordpress');
    document.querySelector<HTMLButtonElement>('[data-testid="btn-launch-app"]')!.click();
    await settle();
    // a 404 of the launch route is told, a failed read falls back to the address
    expect(open).not.toHaveBeenCalled();
    vi.stubGlobal('fetch', async () => { throw new Error('network'); });
    document.querySelector<HTMLButtonElement>('[data-testid="btn-launch-app"]')!.click();
    await settle();
    expect(open.mock.calls[0][0]).toBe('https://acme.two.example/wordpress');
  });

  it('and the page of the app says when the address is not known', async () => {
    await show(AppDetail, ORG, '/app?slug=wordpress');
    vi.stubGlobal('fetch', async () => { throw new Error('network'); });
    document.querySelector<HTMLButtonElement>('[data-testid="btn-launch-app"]')!.click();
    await settle();
    expect(open).not.toHaveBeenCalled();
    expect(text()).toContain(ADDRESS_UNKNOWN);
  });
});
