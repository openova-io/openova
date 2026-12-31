<script lang="ts">
  import PortalShell from './PortalShell.svelte';
  import { getMembers, inviteMember, removeMember, type User, type Org, type Member } from '../lib/api';
  import { failureText, listState, memberName, memberTitle, SIGN_IN_NOTE,withMember, withoutMember } from '../lib/team';

  let members = $state<Member[]>([]);
  let loading = $state(true);
  let loadFailure = $state('');
  let inviteEmail = $state('');
  let inviteRole = $state('member');
  let inviting = $state(false);
  let inviteFailure = $state('');
  let removing = $state(''); // the id of the row that is being removed
  let removeFailure = $state('');
  let orgId = $state('');

  const list = $derived(listState(loading, loadFailure, members));

  async function loadMembers(id: string) {
    loading = true;
    loadFailure = '';
    try {
      const read = await getMembers(id);
      if (id === orgId) members = read ?? [];
    } catch (err) {
      if (id === orgId) loadFailure = failureText('The members could not be read.', err);
    }
    if (id === orgId) loading = false;
  }

  // The shell hands the Organization over once it has read it. An action runs after the page is drawn, where
  // state may be written; in the template itself Svelte refuses the write, and the list was never read.
  function membersOf(_node: HTMLElement, id: string) {
    const read = (next: string) => {
      if (!next || next === orgId) return;
      orgId = next;
      members = [];
      removeFailure = '';
      loadMembers(next);
    };
    read(id);
    return { update: read };
  }

  async function handleInvite() {
    if (!inviteEmail || !orgId) return;
    inviting = true;
    inviteFailure = '';
    try {
      const member = await inviteMember(orgId, inviteEmail, inviteRole);
      members = withMember(members, member);
      inviteEmail = '';
    } catch (err) {
      inviteFailure = failureText('The invitation was not completed.', err);
      // The service keeps the row of an invitation it could not finish: show it.
      loadMembers(orgId);
    }
    inviting = false;
  }

  async function handleRemove(member: Member) {
    if (removing || !orgId) return;
    if (!confirm(`Remove ${memberName(member)} from this Organization? The person can then no longer sign in to it or to its applications.`)) return;
    const id = orgId;
    removing = member.id;
    removeFailure = '';
    try {
      await removeMember(id, member.id);
      if (id === orgId) members = withoutMember(members, member);
    } catch (err) {
      if (id === orgId) removeFailure = failureText(`${memberTitle(member)} was not removed.`, err);
    }
    removing = '';
  }
</script>

<PortalShell activePage="team">
  {#snippet children(user: User, org: Org | null)}
    <h1 class="text-2xl font-bold text-[var(--color-text-strong)]">Team</h1>
    <p class="mt-1 text-sm text-[var(--color-text-dim)]">Manage organization members</p>
    <p class="mt-1 text-sm text-[var(--color-text-dim)]" data-testid="team-sign-in-note">{SIGN_IN_NOTE}</p>

    <!-- Invite Form -->
    <div class="mt-6 rounded-xl border border-[var(--color-border)] bg-[var(--color-surface)] p-6">
      <h2 class="mb-4 text-base font-semibold text-[var(--color-text-strong)]">Invite a team member</h2>
      <form onsubmit={(e) => { e.preventDefault(); handleInvite(); }} class="flex gap-3">
        <input
          type="email"
          bind:value={inviteEmail}
          placeholder="colleague@company.com"
          required
          class="flex-1 rounded-lg border border-[var(--color-border)] bg-[var(--color-bg)] px-4 py-2.5 text-sm text-[var(--color-text)] placeholder-[var(--color-text-dimmer)] focus:border-[var(--color-accent)] focus:outline-none"
        />
        <select
          bind:value={inviteRole}
          class="rounded-lg border border-[var(--color-border)] bg-[var(--color-bg)] px-3 py-2.5 text-sm text-[var(--color-text)]"
        >
          <option value="admin">Admin</option>
          <option value="member">Member</option>
          <option value="viewer">Viewer</option>
        </select>
        <button
          type="submit"
          disabled={inviting}
          class="rounded-lg bg-[var(--color-accent)] px-5 py-2.5 text-sm font-semibold text-white hover:bg-[var(--color-accent-hover)] disabled:opacity-50"
        >
          {inviting ? 'Sending...' : 'Invite'}
        </button>
      </form>
      {#if inviteFailure}
        <p role="alert" class="mt-3 text-sm text-[var(--color-danger)]">{inviteFailure}</p>
      {/if}
    </div>

    <!-- Members List -->
    <div class="mt-6" use:membersOf={org?.id ?? ''}>
      <h2 class="mb-3 text-base font-semibold text-[var(--color-text-strong)]">Members</h2>
      {#if list === 'filled'}
        <div class="rounded-xl border border-[var(--color-border)] bg-[var(--color-surface)] divide-y divide-[var(--color-border)]">
          {#each members as member}
            <div class="flex items-center justify-between px-5 py-3">
              <div class="flex items-center gap-3">
                <div class="flex h-8 w-8 items-center justify-center rounded-full bg-[var(--color-accent)]/10 text-xs font-bold text-[var(--color-accent)]">
                  {memberTitle(member)[0].toUpperCase()}
                </div>
                <span class="text-sm text-[var(--color-text)]">{memberTitle(member)}</span>
              </div>
              <div class="flex items-center gap-3">
                <span class="rounded-full bg-[var(--color-bg)] px-3 py-1 text-xs text-[var(--color-text-dim)]">{member.role}</span>
                {#if member.role !== 'owner'}
                  <button
                    type="button"
                    onclick={() => handleRemove(member)}
                    disabled={removing !== ''}
                    aria-label={`Remove ${memberName(member)}`}
                    class="text-xs font-semibold text-[var(--color-danger)] disabled:opacity-50"
                  >
                    {removing === member.id ? 'Removing...' : 'Remove'}
                  </button>
                {/if}
              </div>
            </div>
          {/each}
        </div>
        {#if removeFailure}
          <p role="alert" class="mt-3 text-sm text-[var(--color-danger)]">{removeFailure}</p>
        {/if}
      {:else if list === 'failed'}
        <p role="alert" class="text-sm text-[var(--color-danger)]">{loadFailure}</p>
        <button type="button" onclick={() => loadMembers(orgId)} class="mt-2 text-sm font-semibold text-[var(--color-accent)]">Read again</button>
      {:else if list === 'loading'}
        <p class="text-sm text-[var(--color-text-dim)]">Reading the members...</p>
      {:else}
        <p class="text-sm text-[var(--color-text-dim)]">No members yet. Invite someone above.</p>
      {/if}
    </div>
  {/snippet}
</PortalShell>
