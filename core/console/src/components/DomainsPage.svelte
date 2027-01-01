<script lang="ts">
  import PortalShell from './PortalShell.svelte';
  import DomainList from './DomainList.svelte';
  import { ADDRESS_UNKNOWN, orgAddress } from '../lib/orgAddress';
  import type { User, Org } from '../lib/api';
</script>

<PortalShell activePage="domains">
  {#snippet children(user: User, org: Org | null)}
    <h1 class="text-2xl font-bold text-[var(--color-text-strong)]">Domains</h1>
    <p class="mt-1 text-sm text-[var(--color-text-dim)]">Manage your organization domains</p>

    {#if org}
      <!-- Default domain -->
      <div class="mt-6 rounded-xl border border-[var(--color-border)] bg-[var(--color-surface)] p-5">
        <div class="flex items-center justify-between">
          <div>
            <p class="font-mono text-sm text-[var(--color-accent)]">{orgAddress(org) ?? ADDRESS_UNKNOWN}</p>
            <p class="text-xs text-[var(--color-text-dim)]">Default subdomain</p>
          </div>
          <span class="flex items-center gap-1 text-xs text-[var(--color-success)]">
            <span class="h-1.5 w-1.5 rounded-full bg-[var(--color-success)]"></span>
            Active
          </span>
        </div>
      </div>

      <DomainList orgId={org.id} />

      <button class="mt-4 rounded-xl border border-dashed border-[var(--color-border)] bg-[var(--color-surface)] px-6 py-4 text-sm text-[var(--color-text-dim)] hover:border-[var(--color-accent)] hover:text-[var(--color-accent)] w-full transition-colors">
        + Connect Custom Domain
      </button>
    {/if}
  {/snippet}
</PortalShell>
