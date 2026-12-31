<script lang="ts">
  import PortalShell from './PortalShell.svelte';
  import TeamMembers from './TeamMembers.svelte';
  import type { User, Org } from '../lib/api';
</script>

<PortalShell activePage="team">
  {#snippet children(_user: User, org: Org | null)}
    <h1 class="text-2xl font-bold text-[var(--color-text-strong)]">Team</h1>
    <p class="mt-1 text-sm text-[var(--color-text-dim)]">Manage organization members</p>

    <TeamMembers {org} />
  {/snippet}
</PortalShell>
