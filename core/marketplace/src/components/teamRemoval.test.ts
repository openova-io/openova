// teamRemoval.test.ts — a removal on the Team page of the Organization console, mounted in
// jsdom with a stand-in fetch. The first owner's row of an Organization made
// through the storefront holds no e-mail address: the list still shows, and
// each other member can be removed.

import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import TeamPage from '../../../console/src/components/TeamPage.svelte';

const MEMBERS = '/api/organizations/o-1/members';
const owner = { id: 'r-owner', user_id: 'u-1', email: '', role: 'owner' };
const viewer = { id: 'r-viewer', user_id: 'u-2', email: 'vera@example.com', role: 'viewer' };

let rows: object[] = [];
let removed: string[] = [];
let asked: string[] = [];
let page: ReturnType<typeof mount> | undefined;

async function open(list: object[]) {
  rows = list;
  page = mount(TeamPage, { target: document.body });
  for (let i = 0; i < 60; i++) await Promise.resolve();
  flushSync();
}
const text = () => document.body.textContent ?? '';
const removeButtons = () => [...document.querySelectorAll<HTMLButtonElement>('button[aria-label^="Remove "]')];

beforeEach(() => {
  removed = [];
  asked = [];
  localStorage.setItem('org-token', 'tok-1');
  vi.stubGlobal('confirm', (question: string) => {
    asked.push(question);
    return true;
  });
  vi.stubGlobal('fetch', async (input: string, init?: RequestInit) => {
    const path = new URL(input, 'https://x').pathname;
    let body: unknown;
    if (path.endsWith('/auth/me')) body = { user: { id: 'u-1', email: 'olga@example.com', name: 'Olga' } };
    else if (path.endsWith('/api/organizations')) body = [{ id: 'o-1', name: 'Acme', slug: 'acme' }];
    else if (path.endsWith(MEMBERS)) body = rows;
    else if (path.includes(`${MEMBERS}/`) && init?.method === 'DELETE') {
      removed.push(path.slice(path.lastIndexOf('/') + 1));
      body = {};
    }
    const status = body === undefined ? 404 : 200;
    return { ok: status === 200, status, json: async () => body, text: async () => JSON.stringify(body ?? null) };
  });
});

afterEach(() => {
  if (page) unmount(page);
  page = undefined;
  vi.unstubAllGlobals();
  localStorage.clear();
  sessionStorage.clear();
  document.body.innerHTML = '';
});

describe('TeamPage', () => {
  it('shows the list and the Remove button when the owner has no address, and removes the member', async () => {
    await open([owner, viewer]);
    expect(text()).not.toContain('Reading the members');
    expect(text()).toContain('The owner');
    expect(text()).toContain('vera@example.com');
    expect(removeButtons().map((b) => b.getAttribute('aria-label'))).toEqual(['Remove vera@example.com']);

    removeButtons()[0].click();
    for (let i = 0; i < 60; i++) await Promise.resolve();
    flushSync();
    expect(asked[0]).toContain('Remove vera@example.com from this Organization?');
    expect(removed).toEqual(['r-viewer']);
    expect(text()).not.toContain('vera@example.com');
    expect(text()).toContain('The owner');
  });

  it('shows the owner alone, with nothing to remove', async () => {
    await open([owner]);
    expect(text()).toContain('The owner');
    expect(removeButtons()).toEqual([]);
  });

  it('names a member without an address in words, never as an empty name', async () => {
    await open([owner, { ...viewer, email: undefined }]);
    expect(removeButtons().map((b) => b.getAttribute('aria-label'))).toEqual(['Remove a member without an address']);
    removeButtons()[0].click();
    for (let i = 0; i < 60; i++) await Promise.resolve();
    flushSync();
    expect(asked[0]).toContain('Remove a member without an address from this Organization?');
    expect(removed).toEqual(['r-viewer']);
    expect(text()).toContain('The owner');
  });
});
