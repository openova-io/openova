<script lang="ts">
  // The members of one Organization and the form that invites another one.
  // A component of its own, so that an $effect can follow the Organization:
  // PortalShell hands it only to its snippet, and a snippet cannot hold one.
  import EnvironmentChoice from './EnvironmentChoice.svelte';
  import { getEnvironments, getMembers, inviteMember, removeMember, type Org, type Member } from '../lib/api';
  import { environmentsNote, invitationNote, mayChange } from '../lib/team';
  import { mayHaveLanded, refusedInvitation, refusedRemoval } from '../lib/refusedChange';

  let { org }: { org: Org | null } = $props();
  // The id, not the object: the shell replaces the object when it reads again.
  const orgId = $derived(org?.id ?? '');

  let members = $state<Member[]>([]);
  let list = $state<'loading' | 'loaded' | 'failed'>('loading');
  let newestRead = 0;

  async function loadMembers(id: string) {
    const read = ++newestRead;
    try {
      const answer = await getMembers(id);
      if (read !== newestRead) return;
      members = answer;
      list = 'loaded';
    } catch {
      if (read === newestRead) list = 'failed';
    }
  }

  function readAgain() {
    list = 'loading';
    void loadMembers(orgId);
  }

  $effect(() => {
    if (!orgId) return;
    members = [];
    list = 'loading';
    void loadMembers(orgId);
    return () => { newestRead++; };
  });

  // The Environments an owner or an administrator can give a member. null: not
  // read, and then the page sends none, so that the record keeps what it has.
  let environments = $state<string[] | null>(null);
  let environmentsFailed = $state(false);
  let environmentsRead = 0;

  async function loadEnvironments(id: string) {
    const read = ++environmentsRead;
    environmentsFailed = false;
    try {
      const answer = await getEnvironments(id);
      if (read === environmentsRead) environments = answer;
    } catch {
      if (read === environmentsRead) environmentsFailed = true;
    }
  }

  const gives = $derived(mayChange(org));
  $effect(() => {
    environments = null;
    environmentsFailed = false;
    given = [];
    choosing = null;
    if (!orgId || !gives) return;
    void loadEnvironments(orgId);
    return () => { environmentsRead++; };
  });

  // Those ticked in the form.
  let given = $state<string[]>([]);
  // The member whose Environments are being changed on the row, and those ticked.
  let choosing = $state<{ id: string; chosen: string[] } | null>(null);
  const existing = (names: string[] | undefined) => (names ?? []).filter((name) => environments?.includes(name));

  async function saveEnvironments(member: Member) {
    if (sending || !choosing) return;
    const { chosen } = choosing;
    await send(addressOf(member), member.role, chosen);
    if (inviteDone) choosing = null;
  }

  let inviteEmail = $state('');
  let inviteRole = $state('member');
  // The invitation under way: in the list at once, out of it when refused.
  let sending = $state<{ email: string; role: string } | null>(null);
  let inviteError = $state('');
  let inviteDone = $state('');

  // An owner's row that was restored carries no mail address; the Organization does.
  const addressOf = (m: Member) => m.email || (m.role === 'owner' ? (org?.owner_email ?? '') : '');
  const sameAddress = (a: string, b: string) => a.toLowerCase() === b.toLowerCase();
  // A person who has not accepted yet can be invited again.
  const isMember = (email: string) => members.some((m) => !m.invitation && sameAddress(addressOf(m), email));

  async function handleInvite() {
    if (sending) return; // the page says that it is being sent
    inviteError = '';
    inviteDone = '';
    const email = inviteEmail.trim();
    if (!orgId) {
      inviteError = 'This page has not loaded your Organization yet. Please wait a moment and try again.';
      return;
    }
    if (!email) {
      inviteError = 'Please enter the mail address of the person.';
      return;
    }
    if (isMember(email)) {
      inviteError = `${email} is already a member of this Organization.`;
      return;
    }
    await send(email, inviteRole, inviteRole === 'member' && environments ? [...given] : undefined);
    if (inviteDone && inviteEmail.trim() === email) {
      inviteEmail = '';
      given = [];
    }
  }

  async function send(email: string, role: string, inEnvironments?: string[]) {
    if (sending) return;
    const id = orgId;
    inviteError = '';
    inviteDone = '';
    sending = { email, role };
    try {
      const member = await inviteMember(id, email, role, inEnvironments);
      if (id !== orgId) return; // another Organization is shown by now
      // A list that is not there yet, or was not read, is read with the new member in it.
      if (list === 'loaded') members = [...members.filter((m) => !sameAddress(addressOf(m), email)), member];
      else void loadMembers(id);
      const may = role === 'member' ? environmentsNote(member.environments) : '';
      inviteDone = [member.invitation
        ? `${email} is invited as ${role}. ${invitationNote(member.invitation)}`
        : `${email} is now in your team as ${role}.`, may].filter(Boolean).join(' ');
    } catch (e) {
      if (id !== orgId) return;
      inviteError = refusedInvitation(e, email);
      // The answer does not say whether the person was added: the list does.
      if (mayHaveLanded(e)) void loadMembers(id);
    } finally {
      sending = null;
    }
  }

  // The id of the row whose removal is under way.
  let removing = $state('');
  let removeError = $state('');
  let removeDone = $state('');
  const nameOf = (m: Member) => addressOf(m) || 'the member without a mail address';

  async function handleRemove(member: Member) {
    if (removing) return;
    const id = orgId;
    const person = nameOf(member);
    if (!confirm(`Remove ${person} from this Organization? The person can then no longer sign in to it or to its applications.`)) return;
    removing = member.id;
    removeError = '';
    removeDone = '';
    try {
      // The row, not the account: a person who never signed in has none.
      await removeMember(id, member.id);
      if (id === orgId) {
        // Every row of the person goes, as in the service.
        const address = member.email.toLowerCase();
        members = members.filter((m) => m.id !== member.id && (!address || m.email.toLowerCase() !== address));
        removeDone = `${person} is no longer in your team.`;
      }
    } catch (e) {
      if (id === orgId) {
        removeError = refusedRemoval(e, person);
        void loadMembers(id);
      }
    }
    removing = '';
  }
</script>

{#snippet row(email: string, role: string, waiting: boolean, member: Member | null)}
  <div class="flex items-center justify-between px-5 py-3" class:opacity-60={waiting}>
    <div class="flex items-center gap-3">
      <div aria-hidden="true" class="flex h-8 w-8 items-center justify-center rounded-full bg-[var(--color-accent)]/10 text-xs font-bold text-[var(--color-accent)]">
        {(email[0] ?? '?').toUpperCase()}
      </div>
      <div>
        <span class="text-sm text-[var(--color-text)]">{email || 'No mail address'}</span>
        {#if member?.invitation}
          <p class="text-xs text-[var(--color-text-dim)]">Invited. {invitationNote(member.invitation)}</p>
        {/if}
        {#if member?.role === 'member' && member.environments}
          <p class="text-xs text-[var(--color-text-dim)]">{environmentsNote(member.environments)}</p>
        {/if}
      </div>
    </div>
    <div class="flex items-center gap-3">
      <span class="rounded-full bg-[var(--color-bg)] px-3 py-1 text-xs text-[var(--color-text-dim)]">{waiting ? 'Inviting…' : role}</span>
      {#if member?.role === 'member' && member.environments && email && environments && (environments.length > 0 || member.environments.length > 0)}
        <button
          type="button"
          onclick={() => (choosing = choosing?.id === member.id ? null : { id: member.id, chosen: existing(member.environments) })}
          aria-expanded={choosing?.id === member.id}
          aria-label={`Environments of ${email}`}
          class="rounded-lg border border-[var(--color-border)] px-3 py-1 text-xs text-[var(--color-text)] hover:bg-[var(--color-surface-hover)]"
        >
          Environments
        </button>
      {/if}
      {#if member?.invitation && email}
        <button
          type="button"
          onclick={() => void send(email, role)}
          aria-disabled={sending !== null}
          aria-label={`Invite ${email} again`}
          class="rounded-lg border border-[var(--color-border)] px-3 py-1 text-xs text-[var(--color-text)] hover:bg-[var(--color-surface-hover)] aria-disabled:opacity-50"
        >
          Invite again
        </button>
      {/if}
      {#if member && member.role !== 'owner'}
        <button
          type="button"
          onclick={() => void handleRemove(member)}
          aria-disabled={removing !== ''}
          aria-label={`Remove ${nameOf(member)}`}
          class="rounded-lg border border-[var(--color-border)] px-3 py-1 text-xs text-[var(--color-danger)] hover:bg-[var(--color-surface-hover)] aria-disabled:opacity-50"
        >
          {removing === member.id ? 'Removing…' : 'Remove'}
        </button>
      {/if}
    </div>
  </div>
  {#if member && choosing?.id === member.id && environments}
    <form onsubmit={(e) => { e.preventDefault(); void saveEnvironments(member); }} class="flex flex-wrap items-end gap-3 px-5 pb-4">
      <EnvironmentChoice legend={`Where ${email} installs, upgrades and removes applications`} names={environments} bind:chosen={choosing.chosen} />
      <button
        type="submit"
        aria-disabled={sending !== null}
        class="rounded-lg bg-[var(--color-accent)] px-3 py-1 text-xs font-semibold text-white hover:bg-[var(--color-accent-hover)] aria-disabled:opacity-50"
      >
        Save
      </button>
    </form>
  {/if}
{/snippet}

<!-- Invite Form -->
<div class="mt-6 rounded-xl border border-[var(--color-border)] bg-[var(--color-surface)] p-6">
  <h2 class="mb-4 text-base font-semibold text-[var(--color-text-strong)]">Invite a team member</h2>
  <form onsubmit={(e) => { e.preventDefault(); void handleInvite(); }} class="flex flex-wrap items-end gap-3">
    <div class="min-w-0 flex-1">
      <label for="invite-email" class="mb-1 block text-sm text-[var(--color-text-dim)]">Mail address</label>
      <input
        id="invite-email"
        type="email"
        bind:value={inviteEmail}
        placeholder="colleague@company.com"
        required
        aria-describedby={inviteError ? 'invite-error' : undefined}
        class="w-full rounded-lg border border-[var(--color-border)] bg-[var(--color-bg)] px-4 py-2.5 text-sm text-[var(--color-text)] placeholder-[var(--color-text-dimmer)] focus:border-[var(--color-accent)]"
      />
    </div>
    <div>
      <label for="invite-role" class="mb-1 block text-sm text-[var(--color-text-dim)]">Role</label>
      <select
        id="invite-role"
        bind:value={inviteRole}
        class="rounded-lg border border-[var(--color-border)] bg-[var(--color-bg)] px-3 py-2.5 text-sm text-[var(--color-text)]"
      >
        <option value="admin">Admin</option>
        <option value="member">Member</option>
        <option value="viewer">Viewer</option>
      </select>
    </div>
    <!-- aria-disabled while it is sent: a disabled button would lose the keyboard focus -->
    <button
      type="submit"
      disabled={!orgId}
      aria-disabled={sending !== null}
      class="rounded-lg bg-[var(--color-accent)] px-5 py-2.5 text-sm font-semibold text-white hover:bg-[var(--color-accent-hover)] disabled:opacity-50 aria-disabled:opacity-50"
    >
      {sending ? 'Sending...' : 'Invite'}
    </button>
    {#if inviteRole === 'member' && gives && environments && environments.length > 0}
      <div class="w-full">
        <EnvironmentChoice legend="Where the person installs, upgrades and removes applications. Without any, the person reads only." names={environments} bind:chosen={given} />
      </div>
    {/if}
  </form>
  {#if inviteRole === 'member' && environmentsFailed}
    <p class="mt-2 text-xs text-[var(--color-text-dim)]">
      The Environments of your Organization could not be loaded. A person you invite now reads only until you give Environments.
      <button type="button" onclick={() => void loadEnvironments(orgId)} class="underline">Load the Environments again</button>
    </p>
  {/if}
  <p class="mt-2 text-xs text-[var(--color-text-dim)]" role="status" aria-live="polite">
    {#if !orgId}
      Your Organization is not loaded yet. You can invite people as soon as it is here.
    {:else if sending}
      Inviting {sending.email}…
    {:else}
      {inviteDone}
    {/if}
  </p>
  {#if inviteError}
    <p id="invite-error" class="mt-2 text-xs text-[var(--color-danger)]" role="alert">{inviteError}</p>
  {/if}
</div>

<!-- Members List -->
<div class="mt-6">
  <h2 class="mb-3 text-base font-semibold text-[var(--color-text-strong)]">Members</h2>
  {#if members.length > 0 || sending}
    <div class="rounded-xl border border-[var(--color-border)] bg-[var(--color-surface)] divide-y divide-[var(--color-border)]" data-testid="members">
      {#each members as member}
        {#if !sending || !sameAddress(addressOf(member), sending.email)}
          {@render row(addressOf(member), member.role, false, member)}
        {/if}
      {/each}
      {#if sending}
        {@render row(sending.email, sending.role, true, null)}
      {/if}
    </div>
  {/if}
  <p class="mt-2 text-xs text-[var(--color-text-dim)]" role="status" aria-live="polite">{removeDone}</p>
  {#if removeError}
    <p class="mt-2 text-xs text-[var(--color-danger)]" role="alert">{removeError}</p>
  {/if}
  {#if list === 'failed'}
    <div class="mt-2 flex items-center gap-3">
      <p class="text-sm text-[var(--color-danger)]" role="alert">The members of your Organization could not be loaded.</p>
      <button type="button" onclick={readAgain} class="rounded-lg border border-[var(--color-border)] px-3 py-1.5 text-sm text-[var(--color-text)] hover:bg-[var(--color-surface-hover)]">Load again</button>
    </div>
  {:else if list === 'loading' && members.length === 0}
    <p class="text-sm text-[var(--color-text-dim)]" role="status">Loading the members…</p>
  {:else if members.length === 0 && !sending}
    <p class="text-sm text-[var(--color-text-dim)]">No members yet. Invite someone above.</p>
  {/if}
</div>
