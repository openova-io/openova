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
const ENVIRONMENTS = '/api/organizations/t-1/environments';
const person = (id: string, email: string, role: string) => ({ id, user_id: '', email, role, joined_at: '2026-12-01T00:00:00Z' });
const OWNER = person('m-1', 'owner@one.example', 'owner');
const NEW = 'new@one.example';

type Answer = { status: number; body?: unknown } | 'no answer';
let organizations: Answer | Promise<Answer>;
let members: Answer | Promise<Answer>;
let invitation: Answer | Promise<Answer>;
let removal: Answer | Promise<Answer>;
let environments: Answer | Promise<Answer>;
let confirmed: string[];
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
  removal = { status: 200, body: { status: 'removed' } };
  environments = { status: 200, body: { environments: [] } };
  confirmed = [];
  vi.stubGlobal('confirm', (question: string) => confirmed.push(question) > 0);
  vi.stubGlobal('fetch', async (input: string, init?: RequestInit) => {
    const path = new URL(input, 'https://x').pathname;
    const method = init?.method ?? 'GET';
    calls.push({ call: `${method} ${path}`, body: init?.body ? JSON.parse(String(init.body)) : undefined });
    const answer = await (method === 'POST' ? invitation
      : method === 'DELETE' ? removal
      : path === '/api/auth/me' ? { status: 200, body: { user: USER } }
      : path === '/api/organizations' ? organizations
      : path === MEMBERS ? members
      : path === ENVIRONMENTS ? environments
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

describe('the page', () => {
  it('says what an invitation gives and what a removal takes', async () => {
    await open();
    expect(text()).toContain('A person you invite accepts by signing in to this console with the invited e-mail address. From then on the person can also sign in to the applications of the Organization. Removing the person here takes both away.');
  });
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
    ['already a member', { status: 409, body: { error: 'words of the server' } }, `${NEW} is already a member of this Organization.`, 1],
    ['the address is not valid', { status: 400, body: { error: 'words of the server' } }, `The mail address ${NEW} was not accepted. Please check it and try again.`, 1],
    ['the limit of the plan', { status: 409, body: { upgrade_suggestion: 'm' } }, 'Your plan does not include more members. Please upgrade the plan to invite more people.', 1],
    ['the record refuses the person', { status: 409, body: { code: 'refused-by-the-record', error: 'This person already has access.' } }, 'This person already has access.', 1],
    ['the record was not reached', { status: 502, body: { code: 'invitation-incomplete', error: 'words of the server' } }, `${NEW} is on the list, but cannot sign in to the applications yet. Please remove the person below and send the invitation again.`, 2],
    ['invited too often', { status: 429, body: { code: 'invited-too-often', minutes: 12, error: 'words of the server' } }, `${NEW} was invited several times within an hour. You can invite the person again in 12 minutes.`, 1],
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

  it('that landed although nothing answered shows in the list, and is not sent a second time', async () => {
    await open();
    invitation = 'no answer';
    members = { status: 200, body: [OWNER, person('m-2', NEW, 'member')] };
    await invite();
    expect(list()).toMatch(/new@one\.example\s*member/);
    await invite('New@one.example');
    expect(made(`POST ${MEMBERS}`)).toHaveLength(1);
    expect(alerts()).toEqual(['New@one.example is already a member of this Organization.']);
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

  it('says until when it can be accepted, or that it ended, and is sent again', async () => {
    const waiting = (id: string, email: string, invitation: unknown) => ({ ...person(id, email, 'viewer'), invitation });
    members = { status: 200, body: [OWNER, waiting('m-2', NEW, { state: 'ended', until: '2026-12-31' }),
      waiting('m-3', 'open@one.example', { state: 'open', until: '2027-01-16' }),
      waiting('m-4', 'half@one.example', { state: 'incomplete' }), waiting('m-5', 'away@one.example', { state: 'unknown' })] };
    await open();
    expect(list()).toContain('The invitation ended on 31 December 2026.');
    expect(list()).toContain('It can be accepted until 16 January 2027.');
    expect(list()).toContain('The invitation cannot be accepted yet. Please invite the person again.');
    expect(list()).toContain('The invitation is not accepted yet.');
    const again = [...document.querySelectorAll<HTMLButtonElement>('button[aria-label$=" again"]')];
    expect(again.map((b) => b.getAttribute('aria-label'))).toEqual([NEW, 'open@one.example', 'half@one.example', 'away@one.example'].map((a) => `Invite ${a} again`));

    invitation = { status: 201, body: waiting('m-2', NEW, { state: 'open', until: '2027-01-20' }) };
    again[0].click();
    await settle();
    expect(made(`POST ${MEMBERS}`)).toEqual([{ call: `POST ${MEMBERS}`, body: { email: NEW, role: 'viewer' } }]);
    expect(list().match(/new@one\.example/g)).toHaveLength(1);
    expect(list()).not.toContain('31 December');
    expect(statuses()).toContain(`${NEW} is invited as viewer. It can be accepted until 20 January 2027.`);

    // The form sends it again too, in another role.
    await invite(NEW.toUpperCase(), 'admin');
    expect(made(`POST ${MEMBERS}`)).toHaveLength(2);
  });

  it('has a label at each field', async () => {
    await open();
    expect(field<HTMLInputElement>('Mail address')?.type).toBe('email');
    expect(field('Role')?.tagName).toBe('SELECT');
  });
});

describe('the Environments of a member', () => {
  const ticks = (within = 'fieldset') => [...document.querySelectorAll<HTMLInputElement>(`${within} input[type="checkbox"]`)];
  const tick = async (name: string) => {
    ticks().find((box) => box.value === name)!.click();
    await settle();
  };
  const sent = () => made(`POST ${MEMBERS}`).map((c) => c.body);
  const named = (name: string) => [...document.querySelectorAll<HTMLButtonElement>('button')].find((b) => (b.getAttribute('aria-label') ?? b.textContent?.trim()) === name);
  const member = (given?: string[]) => ({ ...person('m-2', NEW, 'member'), environments: given });

  beforeEach(() => {
    environments = { status: 200, body: { environments: ['dev', 'prod'] } };
  });

  it('are ticked with the invitation, and the page says what the person may do', async () => {
    await open();
    expect(ticks().map((box) => box.value)).toEqual(['dev', 'prod']);
    invitation = { status: 201, body: member(['prod']) };
    await tick('prod');
    await invite();
    expect(sent()).toEqual([{ email: NEW, role: 'member', environments: ['prod'] }]);
    expect(list()).toContain('Installs, upgrades and removes applications in prod. Reads everywhere else.');
    expect(ticks().some((box) => box.checked)).toBe(false);
  });

  it('are not offered with another role, and none are sent', async () => {
    await open();
    await tick('dev');
    await invite(NEW, 'viewer');
    expect(ticks()).toHaveLength(0);
    expect(sent()).toEqual([{ email: NEW, role: 'viewer' }]);
  });

  it('are changed on the row; one that is gone is not sent again', async () => {
    members = { status: 200, body: [OWNER, member(['gone', 'dev'])] };
    await open();
    named(`Environments of ${NEW}`)!.click();
    await settle();
    const row = '[data-testid="members"] fieldset';
    expect(ticks(row).map((box) => [box.value, box.checked])).toEqual([['dev', true], ['prod', false]]);
    ticks(row).forEach((box) => box.click());
    await settle();
    invitation = { status: 201, body: member(['prod']) };
    named('Save')!.click();
    await settle();
    expect(sent()).toEqual([{ email: NEW, role: 'member', environments: ['prod'] }]);
    expect(list()).toContain('applications in prod.');
    expect(named('Save')).toBeUndefined();
  });

  it('that are taken away are sent as none, and a refusal leaves the choice open', async () => {
    members = { status: 200, body: [OWNER, member(['dev'])] };
    await open();
    named(`Environments of ${NEW}`)!.click();
    await settle();
    ticks('[data-testid="members"] fieldset')[0].click();
    await settle();
    invitation = { status: 409, body: { code: 'refused-by-the-record', error: '"dev" is not an Environment of this Organization' } };
    named('Save')!.click();
    await settle();
    expect(sent()).toEqual([{ email: NEW, role: 'member', environments: [] }]);
    expect(alerts()).toEqual(['"dev" is not an Environment of this Organization']);
    expect(named('Save')).toBeDefined();
    expect(list()).toContain('applications in dev.');
  });

  it('that the record could not say are not claimed, and cannot be overwritten', async () => {
    members = { status: 200, body: [OWNER, member()] };
    await open();
    expect(list()).not.toMatch(/Reads only|Installs, upgrades/);
    expect(named(`Environments of ${NEW}`)).toBeUndefined();
  });

  it('that could not be loaded are said so, none are sent, and they are read again', async () => {
    environments = { status: 502, body: { error: 'words of the server' } };
    await open();
    expect(text()).toContain('The Environments of your Organization could not be loaded.');
    await invite();
    expect(sent()).toEqual([{ email: NEW, role: 'member' }]);
    environments = { status: 200, body: { environments: ['dev'] } };
    named('Load the Environments again')!.click();
    await settle();
    expect(ticks().map((box) => box.value)).toEqual(['dev']);
  });

  it('are not asked for by a person who cannot give them', async () => {
    organizations = { status: 200, body: [{ ...ORG, role: 'member' }] };
    members = { status: 200, body: [OWNER, member(['dev'])] };
    await open();
    expect(made(`GET ${ENVIRONMENTS}`)).toHaveLength(0);
    expect(list()).toContain('applications in dev.');
    expect(ticks()).toHaveLength(0);
    expect(named(`Environments of ${NEW}`)).toBeUndefined();
  });
});

describe('a removal', () => {
  const VIEWER = person('m-2', NEW, 'viewer');
  const removeButtons = () => [...document.querySelectorAll<HTMLButtonElement>('button[aria-label^="Remove"]')];
  const remove = async () => {
    removeButtons()[0].click();
    await settle();
  };

  it('names the row of the person, is asked about first and takes the person off the list', async () => {
    members = { status: 200, body: [OWNER, VIEWER] };
    await open();
    expect(removeButtons().map((b) => b.getAttribute('aria-label'))).toEqual([`Remove ${NEW}`]);
    await remove();
    expect(confirmed).toEqual([`Remove ${NEW} from this Organization? The person can then no longer sign in to it or to its applications.`]);
    expect(calls.filter((c) => c.call.startsWith('DELETE'))).toEqual([{ call: `DELETE ${MEMBERS}/m-2`, body: undefined }]);
    expect(list()).not.toContain(NEW);
    expect(list()).toContain('owner@one.example');
    expect(statuses()).toContain(`${NEW} is no longer in your team.`);
  });

  it('that is not confirmed sends nothing', async () => {
    members = { status: 200, body: [OWNER, VIEWER] };
    vi.stubGlobal('confirm', () => false);
    await open();
    await remove();
    expect(calls.filter((c) => c.call.startsWith('DELETE'))).toEqual([]);
    expect(list()).toContain(NEW);
  });

  it('is sent once, also after a second click', async () => {
    members = { status: 200, body: [OWNER, VIEWER] };
    const sent = later();
    removal = sent.answer;
    await open();
    await remove();
    await remove();
    expect(text()).toContain('Removing…');
    expect(made(`DELETE ${MEMBERS}/m-2`)).toHaveLength(1);
    sent.give({ status: 200, body: { status: 'removed' } });
    await settle();
    expect(list()).not.toContain(NEW);
  });

  it('is offered for a member without an address, in words, and never for an owner', async () => {
    members = { status: 200, body: [OWNER, person('m-3', '', 'member')] };
    await open();
    expect(removeButtons().map((b) => b.getAttribute('aria-label'))).toEqual(['Remove the member without a mail address']);
  });

  it.each<[string, Answer, string]>([
    ['another change runs', { status: 503, body: { code: 'organization-busy' } }, 'Another change of this Organization is still running. Please wait a moment and try again.'],
    ['the record was not reached', { status: 502, body: { error: 'words of the server' } }, `It is not certain that ${NEW} was removed. Please look at the members below and remove the person again.`],
    ['no answer', 'no answer', `It is not certain that ${NEW} was removed. Please look at the members below and remove the person again.`],
    ['the record refuses', { status: 409, body: { code: 'refused-by-the-record', error: 'This person is an owner.' } }, 'This person is an owner.'],
    ['not allowed', { status: 403, body: { error: 'words of the server' } }, 'Only the owner or an admin of this Organization can remove people, and an owner cannot be removed.'],
    ['already gone', { status: 404, body: { error: 'words of the server' } }, `${NEW} is no longer a member of this Organization.`],
  ])('%s: its sentence is announced and the list is read again', async (_, answer, sentence) => {
    members = { status: 200, body: [OWNER, VIEWER] };
    removal = answer;
    await open();
    await remove();
    expect(alerts()).toEqual([sentence]);
    expect(text()).not.toMatch(/words of the server|no longer in your team/);
    expect(list()).toContain(NEW);
    expect(made(`GET ${MEMBERS}`)).toHaveLength(2);
  });
});
