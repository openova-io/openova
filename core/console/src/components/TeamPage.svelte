<script lang="ts">
  import PortalShell from './PortalShell.svelte';
  import TeamMembers from './TeamMembers.svelte';
  import type { User, Org } from '../lib/api';
  import { SIGN_IN_NOTE } from '../lib/team';
</script>

<PortalShell activePage="team">
  {#snippet children(_user: User, org: Org | null)}
    <h1 class="text-2xl font-bold text-[var(--color-text-strong)]">Team</h1>
    <p class="mt-1 text-sm text-[var(--color-text-dim)]">Manage organization members</p>
    <p class="mt-1 text-sm text-[var(--color-text-dim)]" data-testid="team-sign-in-note">{SIGN_IN_NOTE}</p>

    <TeamMembers {org} />
  {/snippet}
</PortalShell>
