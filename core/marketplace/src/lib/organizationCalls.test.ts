// organizationCalls.test.ts — the per-Organization console's calls about an
// Organization, held to core/console/src/lib/organization-calls.json: each
// function of its API helper sends exactly the method and path of that file,
// and the buttons rename, delete, install and uninstall send theirs. The
// gateway's and the tenant service's organization_calls_test.go drive their
// real routes with the same file, so console, gateway and service cannot part.
// It lies here because this suite compiles the console's source; the console
// has no test runner of its own.

import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import AppsPage from '../../../console/src/components/AppsPage.svelte';
import SettingsPage from '../../../console/src/components/SettingsPage.svelte';
import * as api from '../../../console/src/lib/api';
import source from '../../../console/src/lib/api.ts?raw';
import calls from '../../../console/src/lib/organization-calls.json';
import { getAppStateStore } from '../../../console/src/lib/stores/appState.svelte';

const sends: Record<string, () => Promise<unknown>> = {
  getMyOrgs: () => api.getMyOrgs(),
  getOrg: () => api.getOrg('org-a'),
  updateOrg: () => api.updateOrg('org-a', { name: 'New name' }),
  deleteOrg: () => api.deleteOrg('org-a'),
  getMembers: () => api.getMembers('org-a'),
  inviteMember: () => api.inviteMember('org-a', 'b@example.com', 'member'),
  removeMember: () => api.removeMember('org-a', 'm-1'),
  getEnvironments: () => api.getEnvironments('org-a'),
  getUninstallPreview: () => api.getUninstallPreview('org-a', 'wordpress'),
  installApp: () => api.installApp('org-a', 'wordpress'),
  uninstallApp: () => api.uninstallApp('org-a', 'wordpress'),
  getBackingServices: () => api.getBackingServices('org-a'),
  getAppStatuses: () => api.getAppStatuses('org-a'),
};
// what the file says a function sends, as the browser sends it
const listed = (name: string) => {
  const c = calls.find((x) => x.call === name);
  return c ? `${c.method} /api${c.path}` : `${name} is not listed`;
};

// the state stream: AppsPage shows its list once the ready frame has arrived
class Source {
  static all: Source[] = [];
  readyState = 1;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  constructor() {
    Source.all.push(this);
  }
  close() {
    this.readyState = 2;
  }
}
async function openApps() {
  // the store lives as long as the module: read this test's Organization into it
  await getAppStateStore('org-a').refreshNow();
  const page = mount(AppsPage, { target: document.body });
  await settle();
  const data = JSON.stringify({ type: 'ready', cluster: 'c1', kinds: ['pod'], at: '2026-12-07T10:00:00Z' });
  for (const s of Source.all) s.onmessage?.({ data } as MessageEvent);
  await settle();
  return page;
}

let org: Record<string, unknown>;
let sent: { line: string; body: unknown }[] = [];
const lines = () => sent.map((s) => s.line);
const bodyOf = (line: string) => sent.find((s) => s.line === line)?.body;

async function settle() {
  for (let i = 0; i < 30; i++) await Promise.resolve();
  flushSync();
}
const button = (selector: string, label = '') => {
  const all = [...document.querySelectorAll<HTMLButtonElement>(selector)];
  const found = all.find((b) => (b.textContent ?? '').includes(label));
  if (!found) throw new Error(`no ${selector} "${label}" on the page: ${document.body.textContent}`);
  return found;
};
async function click(selector: string, label = '') {
  button(selector, label).click();
  await settle();
}
async function type(input: HTMLInputElement | undefined, value: string) {
  if (!input) throw new Error('no text field on the page');
  input.value = value;
  input.dispatchEvent(new Event('input', { bubbles: true }));
  await settle();
}
const fields = () => [...document.querySelectorAll<HTMLInputElement>('input[type=text]')];

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] });
  sent = [];
  Source.all = [];
  org = { id: 'org-a', name: 'Acme', slug: 'acme', plan_id: 'p', apps: [], status: 'active', created_at: '2026-12-01T00:00:00Z' };
  vi.stubGlobal('EventSource', Source);
  vi.stubGlobal('fetch', async (input: string, init?: RequestInit) => {
    const path = new URL(input, 'https://x').pathname;
    const line = `${init?.method ?? 'GET'} ${path}`;
    const body = init?.body ? JSON.parse(String(init.body)) : undefined;
    sent.push({ line, body });
    const answers: Record<string, unknown> = {
      'GET /api/auth/me': { user: { id: 'u-1', email: 'a@example.com', name: 'A' } },
      'GET /api/organizations': [org],
      'GET /api/organizations/org-a': org,
      'PUT /api/organizations/org-a': { ...org, ...(body as object) },
      'GET /api/organizations/org-a/app-statuses': { apps: [{ id: 'wp', pod_status: 'Running', ready_replicas: 1, total_replicas: 1 }] },
      'GET /api/organizations/org-a/backing-services': { services: [] },
      'GET /api/catalog/apps': [{ id: 'wp', slug: 'wordpress', name: 'WordPress' }],
      'GET /api/provisioning/jobs': [],
    };
    const answer = answers[line] ?? {};
    return { ok: true, status: 200, json: async () => answer, text: async () => JSON.stringify(answer) };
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

describe('the API helper of the console', () => {
  it('has every one of its /organizations calls in organization-calls.json', () => {
    expect(source.match(/^(?!\s*\/\/).*[`']\/organizations/gm)).toHaveLength(calls.length);
    expect(calls.map((c) => c.call).sort()).toEqual(Object.keys(sends).sort());
  });

  it.each(calls)('$call sends $method $path', async ({ call, method, path }) => {
    await sends[call]();
    expect(lines()).toEqual([`${method} /api${path}`]);
  });
});

describe('the buttons of the console', () => {
  it('Save Changes renames the Organization', async () => {
    const page = mount(SettingsPage, { target: document.body });
    await settle();
    await type(fields()[0], 'New name');
    await click('button', 'Save Changes');
    expect(bodyOf(listed('updateOrg'))).toEqual({ name: 'New name' });
    expect(document.body.textContent).toContain('Saved');
    unmount(page);
  });

  it('Delete Organization deletes it once its slug is typed', async () => {
    const page = mount(SettingsPage, { target: document.body });
    await settle();
    await click('button', 'Delete Organization');
    await type(fields().at(-1), 'acme');
    expect(lines()).not.toContain(listed('deleteOrg'));
    const all = [...document.querySelectorAll('button')].filter((b) => b.textContent?.trim() === 'Delete Organization');
    all.at(-1)?.click();
    await settle();
    expect(lines()).toContain(listed('deleteOrg'));
    unmount(page);
  });

  it('Install asks for the Application', async () => {
    const page = await openApps();
    await click('button.tab', 'Catalog');
    await click('button.icon-btn.add');
    await click('button.btn-primary', 'Install');
    expect(bodyOf(listed('installApp'))).toMatchObject({ slug: 'wordpress' });
    expect(document.body.textContent).toContain('WordPress queued for install');
    unmount(page);
  });

  it.each([['viewer', 0], ['member', 0], ['admin', 1], ['owner', 1], [undefined, 1]])('a person with the role %s is offered %i times to install and to remove', async (role, offered) => {
    Object.assign(org, { apps: ['wp'], role });
    const page = await openApps();
    expect(document.querySelectorAll('button.icon-btn.open')).toHaveLength(1);
    expect(document.querySelectorAll('button.icon-btn.del')).toHaveLength(offered);
    unmount(page);
    org = { ...org, apps: [] };
    const catalog = await openApps();
    await click('button.tab', 'Catalog');
    expect(document.body.textContent).toContain('WordPress');
    expect(document.querySelectorAll('button.icon-btn.add')).toHaveLength(offered);
    unmount(catalog);
  });

  it('Remove uninstalls the Application', async () => {
    org.apps = ['wp'];
    const page = await openApps();
    await click('button.icon-btn.del');
    await click('button.btn-danger', 'Remove');
    expect(lines()).toContain(listed('uninstallApp'));
    expect(document.body.textContent).toContain('WordPress removed');
    unmount(page);
  });
});
