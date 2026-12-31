// teamPage.test.ts — the Team page of the Organization console, mounted in
// jsdom with a stand-in for the API. The console tree has no test runner of its
// own, so its pages are mounted here, as in streamPages.test.ts.
//
// The members were once read by a template constant that nothing used. Svelte
// never evaluates one, so the page knew no Organization and Invite did nothing,
// without a word. These tests therefore count requests and read what is shown.

import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import TeamPage from '../../../console/src/components/TeamPage.svelte';

const ORG = { id: 't-1', name: 'Acme', slug: 'acme', plan_id: 's', apps: [], status: 'active', created_at: '2026-12-01T00:00:00Z', owner_email: 'owner@one.example' };
const USER = { id: 'u-1', email: 'owner@one.example', name: 'Owner' };
const MEMBERS = '/api/organizations/t-1/members';
const person = (id: string, email: string, role: string) => ({ id, user_id: '', email, role, joined_at: '2026-12-01T00:00:00Z' });
const OWNER = person('m-1', 'owner@one.example', 'owner');
const NEW = 'new@one.example';

type Answer = { status: number; body?: unknown } | 'no answer';
let organizations: Answer | Promise<Answer>;
let members: Answer | Promise<Answer>;
let invitation: Answer | Promise<Answer>;
let calls: Array<{ call: string; body?: unknown }>;
let page: ReturnType<typeof mount>;

const made = (call: string) => calls.filter((c) => c.call === call);
const text = () => document.body.textContent?.replace(/\s+/g, ' ') ?? '';
const alerts = () => [...document.querySelectorAll('[role="alert"]')].map((a) => a.textContent?.trim());
const statuses = () => [...document.querySelectorAll('[role="status"]')].map((s) => s.textContent?.trim()).join(' ');
const list = () => document.querySelector('[data-testid="members"]')?.textContent ?? '';
const field = <T extends HTMLElement>(label: string) => {
  const found = [...document.querySelectorAll('label')].find((l) => l.textContent?.trim() === label);
  return document.getElementById(found?.htmlFor ?? '') as T;
};
const button = () => document.querySelector<HTMLButtonElement>('form button[type="submit"]')!;
const later = () => {
  let give!: (a: Answer) => void;
  return { answer: new Promise<Answer>((res) => (give = res)), give: (a: Answer) => give(a) };
};

async function settle() {
  for (let i = 0; i < 40; i++) await Promise.resolve();
  flushSync();
}
async function open() {
  page = mount(TeamPage, { target: document.body });
  flushSync();
  await settle();
}
async function invite(email = NEW, role?: string) {
  const input = document.querySelector<HTMLInputElement>('input[type="email"]')!;
  input.value = email;
  input.dispatchEvent(new Event('input', { bubbles: true }));
  if (role) {
    const select = document.querySelector('select')!;
    select.value = role;
    select.dispatchEvent(new Event('change', { bubbles: true }));
  }
  flushSync();
  button().click();
  await settle();
}

beforeEach(() => {
  calls = [];
  organizations = { status: 200, body: [ORG] };
  members = { status: 200, body: [OWNER] };
  invitation = { status: 201, body: person('m-2', NEW, 'viewer') };
  vi.stubGlobal('fetch', async (input: string, init?: RequestInit) => {
    const path = new URL(input, 'https://x').pathname;
    const method = init?.method ?? 'GET';
    calls.push({ call: `${method} ${path}`, body: init?.body ? JSON.parse(String(init.body)) : undefined });
    const answer = await (method === 'POST' ? invitation
      : path === '/api/auth/me' ? { status: 200, body: { user: USER } }
      : path === '/api/organizations' ? organizations
      : path === MEMBERS ? members
      : { status: 404 });
    if (answer === 'no answer') throw new TypeError('Failed to fetch');
    return {
      ok: answer.status < 400,
      status: answer.status,
      json: async () => answer.body,
      text: async () => JSON.stringify(answer.body ?? null),
    };
  });
  localStorage.setItem('org-token', 'tok-1');
});

afterEach(() => {
  if (page) unmount(page);
  vi.unstubAllGlobals();
  localStorage.clear();
  sessionStorage.clear();
  document.body.innerHTML = '';
});

describe('the members', () => {
  it('are read once for the Organization, also when the session came from the cache first', async () => {
    sessionStorage.setItem('org-session-cache-v1', JSON.stringify({ user: USER, orgs: [ORG] }));
    await open();
    expect(made(`GET ${MEMBERS}`)).toHaveLength(1);
    expect(list()).toContain('owner@one.example');
  });

  it('are said to be loading until the answer is there, never to be none', async () => {
    const read = later();
    members = read.answer;
    await open();
    expect(statuses()).toContain('Loading the members');
    expect(text()).not.toContain('No members yet');
    read.give({ status: 200, body: [OWNER] });
    await settle();
    expect(statuses()).not.toContain('Loading the members');
    expect(list()).toContain('owner@one.example');
  });

  it('that could not be read are said so, and are read again on request', async () => {
    members = { status: 500, body: { error: 'failed to list members' } };
    await open();
    expect(alerts()).toEqual(['The members of your Organization could not be loaded.']);
    expect(text()).not.toMatch(/No members yet|500|failed to list/);
    members = { status: 200, body: [OWNER] };
    [...document.querySelectorAll('button')].find((b) => b.textContent === 'Load again')!.click();
    await settle();
    expect(alerts()).toEqual([]);
    expect(list()).toContain('owner@one.example');
  });

  it('that are none have their own sentence, after the service said so', async () => {
    members = { status: 200, body: [] };
    await open();
    expect(made(`GET ${MEMBERS}`)).toHaveLength(1);
    expect(text()).toContain('No members yet. Invite someone above.');
    expect(alerts()).toEqual([]);
  });

  it('show the owner with the address of the Organization when his row holds none', async () => {
    members = { status: 200, body: [person('m-1', '', 'owner'), person('m-3', '', 'member')] };
    await open();
    expect(list()).toContain('owner@one.example');
    expect(list()).toContain('No mail address');
  });
});

describe('an invitation', () => {
  it('is sent once with the address and the role, and the person is in the list at once and after the answer', async () => {
    const sent = later();
    invitation = sent.answer;
    await open();
    await invite(NEW, 'viewer');
    expect(list()).toMatch(/new@one\.example\s*Inviting/);
    expect(statuses()).toContain(`Inviting ${NEW}`);
    button().click(); // a second click while it is sent
    await settle();
    expect(made(`POST ${MEMBERS}`)).toEqual([{ call: `POST ${MEMBERS}`, body: { email: NEW, role: 'viewer' } }]);
    sent.give({ status: 201, body: person('m-2', NEW, 'viewer') });
    await settle();
    expect(list()).toMatch(/new@one\.example\s*viewer/);
    expect(list().match(/new@one\.example/g)).toHaveLength(1);
    expect(statuses()).toContain(`${NEW} is now in your team as viewer.`);
    expect(document.querySelector<HTMLInputElement>('input[type="email"]')!.value).toBe('');
    expect(alerts()).toEqual([]);
  });

  const UNCLEAR = 'The service did not answer. Please look at the members below before you try again.';
  it.each<[string, Answer, string, number]>([
    ['another change runs', { status: 503, body: { code: 'organization-busy', error: 'words of the server' } }, 'Another change of this Organization is still running. Please wait a moment and try again.', 2],
    ['the applications do not know the person yet', { status: 502, body: { code: 'invitation-unfinished', error: 'words of the server' } }, `${NEW} is not finished: the applications do not know the person or the new role yet. Please send the invitation again in a moment.`, 2],
    ['already a member', { status: 409, body: { error: 'words of the server' } }, `${NEW} is already a member of this Organization.`, 1],
    ['the address is not valid', { status: 400, body: { error: 'words of the server' } }, `The mail address ${NEW} was not accepted. Please check it and try again.`, 1],
    ['the limit of the plan', { status: 409, body: { upgrade_suggestion: 'm' } }, 'Your plan does not include more members. Please upgrade the plan to invite more people.', 1],
    ['refused', { status: 403, body: { error: 'words of the server' } }, 'Only the owner or an admin of this Organization can invite people.', 1],
    ['the service failed', { status: 500, body: { error: 'words of the server' } }, 'The invitation failed. Please look at the members below before you try again.', 2],
    ['the gateway got no answer', { status: 502, body: 'words of the server' }, UNCLEAR, 2],
    ['no answer', 'no answer', UNCLEAR, 2],
  ])('%s: its sentence is announced, the person leaves the list and the address stays', async (_, answer, sentence, reads) => {
    invitation = answer;
    await open();
    await invite();
    expect(made(`POST ${MEMBERS}`)).toHaveLength(1);
    expect(alerts()).toEqual([sentence]);
    expect(text()).not.toMatch(/words of the server|is now in your team/);
    expect(list()).toContain('owner@one.example');
    expect(list()).not.toContain(NEW);
    expect(document.querySelector<HTMLInputElement>('input[type="email"]')!.value).toBe(NEW);
    // an answer that leaves it open whether the person was added: the list is read again
    expect(made(`GET ${MEMBERS}`)).toHaveLength(reads);
  });

  it('that landed although nothing answered shows in the list, and sent again keeps the person there once', async () => {
    await open();
    invitation = 'no answer';
    members = { status: 200, body: [OWNER, person('m-2', NEW, 'member')] };
    await invite();
    expect(list()).toMatch(/new@one\.example\s*member/);
    invitation = { status: 201, body: person('m-2', NEW, 'viewer') };
    await invite('New@one.example', 'viewer');
    expect(made(`POST ${MEMBERS}`)).toHaveLength(2);
    expect(alerts()).toEqual([]);
    expect(list()).toMatch(/new@one\.example\s*viewer/);
    expect(list().match(/new@one\.example/g)).toHaveLength(1);
  });

  it('of the owner is refused on the page', async () => {
    await open();
    await invite('Owner@one.example');
    expect(made(`POST ${MEMBERS}`)).toHaveLength(0);
    expect(alerts()).toEqual(['Owner@one.example is already a member of this Organization.']);
  });

  it('waits for the Organization: the page says so, and the button works once it is there', async () => {
    organizations = { status: 200, body: [] };
    await open();
    expect(button().disabled).toBe(true);
    expect(statuses()).toContain('Your Organization is not loaded yet.');
    // a submit that does not come from the button is answered too
    document.querySelector('form')!.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await settle();
    expect(alerts()).toEqual(['This page has not loaded your Organization yet. Please wait a moment and try again.']);
    expect(made(`POST ${MEMBERS}`)).toHaveLength(0);

    organizations = { status: 200, body: [ORG] };
    window.dispatchEvent(new Event('org-auth-changed'));
    await settle();
    expect(button().disabled).toBe(false);
    await invite();
    expect(made(`POST ${MEMBERS}`)).toHaveLength(1);
  });

  it('has a label at each field', async () => {
    await open();
    expect(field<HTMLInputElement>('Mail address')?.type).toBe('email');
    expect(field('Role')?.tagName).toBe('SELECT');
  });
});
