<script lang="ts">
  import { getDomains, type Domain } from '../lib/api';
  import { latest } from '../lib/orgStream';

  // Takes the id, not the Organization: the shell replaces that object after
  // each of its own reads, and an equal id starts no second read here.
  let { orgId }: { orgId: string } = $props();

  let domains = $state<Domain[]>([]);
  let phase = $state<'loading' | 'ready' | 'failed'>('loading');

  const read = latest();
  $effect(() => {
    const current = read();
    phase = 'loading';
    getDomains(orgId)
      .then((list) => { if (current()) { domains = list; phase = 'ready'; } })
      .catch(() => { if (current()) phase = 'failed'; });
  });
</script>

{#if phase === 'loading'}
  <p class="mt-4 text-sm text-[var(--color-text-dim)]" role="status">Loading domains...</p>
{:else if phase === 'failed'}
  <p class="mt-4 text-sm text-[var(--color-warn)]" role="alert" data-testid="domains-error">
    The domains could not be read. Reload the page to try again.
  </p>
{:else if domains.length === 0}
  <p class="mt-4 text-sm text-[var(--color-text-dim)]" data-testid="domains-empty">No other domains yet.</p>
{:else}
  <div class="mt-4 flex flex-col gap-3">
    {#each domains as domain (domain.id)}
      <div class="rounded-xl border border-[var(--color-border)] bg-[var(--color-surface)] p-5" data-testid="domain-row">
        <div class="flex items-center justify-between">
          <div>
            <p class="font-mono text-sm text-[var(--color-text-strong)]">{domain.domain}</p>
            <p class="text-xs text-[var(--color-text-dim)]">{domain.type === 'subdomain' ? 'Subdomain' : 'Custom domain'}</p>
          </div>
          <span class="rounded-full px-2.5 py-0.5 text-xs
            {domain.dns_status === 'verified' ? 'bg-[var(--color-success)]/15 text-[var(--color-success)]' : 'bg-[var(--color-warn)]/15 text-[var(--color-warn)]'}">
            {domain.dns_status}
          </span>
        </div>
      </div>
    {/each}
  </div>
{/if}
