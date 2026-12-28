// The sign-out of the three front ends: both sessions are ended on the server,
// a failure is an error the person sees, and a server that is only not reached
// ends no session. The components are read as text where they only pass it on.
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import * as admin from '../../../admin/src/lib/api';
import * as organization from '../../../console/src/lib/api';
import * as storefront from './api';
import { SIGN_OUT_FAILED, controlPlaneSessionURL, endBothSessions } from './signOut';

const core = join(__dirname, '..', '..', '..');
const CONTROL_PLANE = 'https://console.example.org/api/v1/auth/session';

type Answer = number | 'unreachable';
let calls: { url: string; init: RequestInit }[] = [];
let answers: Record<string, Answer> = {};

beforeEach(() => {
  calls = [];
  answers = {};
  localStorage.clear();
  vi.stubGlobal('fetch', async (url: string, init: RequestInit = {}) => {
    calls.push({ url, init });
    const answer = Object.entries(answers).find(([part]) => url.includes(part))?.[1] ?? 200;
    if (answer === 'unreachable') throw new TypeError('failed to fetch');
    return new Response('{}', { status: answer });
  });
  vi.stubGlobal('window', {
    location: { protocol: 'https:', host: 'marketplace.example.org', pathname: '/', href: '' },
    dispatchEvent: () => true,
  });
});

afterEach(() => vi.unstubAllGlobals());

describe('the control plane of a page', () => {
  const parent = ['openova', 'io'].join('.');
  it.each([
    ['marketplace.example.org', CONTROL_PLANE],
    ['acme.example.org', CONTROL_PLANE],
    ['console.example.org', CONTROL_PLANE],
    [`marketplace.${parent}`, `https://console.${parent}/sovereign/api/v1/auth/session`],
    ['localhost', null],
    ['localhost:4321', null],
    ['127.0.0.1', null],
    ['example.org', null],
  ])('%s', (host, want) => {
    expect(controlPlaneSessionURL({ protocol: 'https:', host })).toBe(want);
  });
  it('never over plain http', () => {
    expect(controlPlaneSessionURL({ protocol: 'http:', host: 'marketplace.example.org' })).toBeNull();
  });
});

describe('ending both sessions', () => {
  it('asks nothing of the Organization services when the page holds no token', async () => {
    await endBothSessions('/api', null, null);
    expect(calls.map((c) => c.url)).toEqual([CONTROL_PLANE]);
  });
  it('ends the session of an access token without a refresh token', async () => {
    await endBothSessions('/api', 'access', null);
    expect(calls[1].init.headers).toMatchObject({ Authorization: 'Bearer access' });
  });
});

describe.each([
  { tree: 'marketplace', logout: storefront.logout, getMe: storefront.getMe, prefix: 'org-' },
  { tree: 'console', logout: organization.logout, getMe: organization.getMe, prefix: 'org-' },
  { tree: 'admin', logout: admin.logout, getMe: admin.getMe, prefix: 'org-admin-' },
])('core/$tree', ({ tree, logout, getMe, prefix }) => {
  const held = () => [localStorage.getItem(`${prefix}token`), localStorage.getItem(`${prefix}refresh-token`)];
  beforeEach(() => {
    localStorage.setItem(`${prefix}token`, 'access');
    localStorage.setItem(`${prefix}refresh-token`, 'refresh');
  });

  it('runs the same sign-out as the storefront', () => {
    expect(readFileSync(join(core, tree, 'src/lib/signOut.ts'), 'utf8')).toBe(readFileSync(join(__dirname, 'signOut.ts'), 'utf8'));
  });

  it('ends the control plane session and the Organization session, then forgets the tokens', async () => {
    await logout();
    expect(calls).toHaveLength(2);
    expect(calls[0]).toMatchObject({ url: CONTROL_PLANE, init: { method: 'DELETE', credentials: 'include' } });
    expect(calls[1].url).toMatch(/\/auth\/logout$/);
    expect(calls[1].init).toMatchObject({ method: 'POST', headers: { Authorization: 'Bearer access' }, body: '{"refresh_token":"refresh"}' });
    expect(held()).toEqual([null, null]);
  });

  it.each<[string, Answer]>([
    ['/auth/session', 503],
    ['/auth/session', 'unreachable'],
    ['/auth/logout', 503],
    ['/auth/logout', 500],
    ['/auth/logout', 'unreachable'],
  ])('says so when %s answers %s, and can try again', async (part, answer) => {
    answers = { [part]: answer };
    await expect(logout()).rejects.toThrow(SIGN_OUT_FAILED);
    expect(held()).toEqual(['access', 'refresh']);
    expect(window.location.href).toBe('');
    answers = {};
    await logout();
    expect(held()).toEqual([null, null]);
  });

  it.each<Answer>([503, 'unreachable'])('stays signed in when the refresh answers %s', async (answer) => {
    answers = { '/auth/me': 401, '/auth/refresh': answer };
    await expect(getMe()).rejects.toThrow();
    expect(held()).toEqual(['access', 'refresh']);
    expect(window.location.href).toBe('');
  });

  it('is signed out when the refresh is refused', async () => {
    answers = { '/auth/me': 401, '/auth/refresh': 401 };
    await expect(getMe()).rejects.toThrow();
    expect(held()).toEqual([null, null]);
  });
});

describe('the person sees a failed sign-out', () => {
  it.each([
    ['marketplace/src/components/Header.svelte', 'await apiLogout()', '{signOutError}</p>'],
    ['console/src/components/Sidebar.svelte', 'await logout()', '{signOutError}</p>'],
    ['admin/src/components/AdminShell.svelte', 'await logout()', '{signOutError}</p>'],
    ['console/src/components/SettingsPage.svelte', 'await logout()', '{logoutAllError}'],
  ])('%s', (file, awaited, shown) => {
    const source = readFileSync(join(core, file), 'utf8');
    expect(source).toContain(awaited);
    expect(source).toContain(shown);
    expect(source).not.toMatch(/onclick=\{(api)?[lL]ogout\}/);
  });
});
