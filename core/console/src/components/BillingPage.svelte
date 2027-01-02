<script lang="ts">
  import PortalShell from './PortalShell.svelte';
  import PlanChange from './PlanChange.svelte';
  import { getOffer, getCreditBalance, type User, type Org, type Plan, type CreditBalance } from '../lib/api';
  import { formatMoney } from '../lib/currency';
  import { orderSettled, pendingChange, planLabel, plansFromOffer } from '../lib/offer';

  let offer = $state.raw<unknown>(null);
  const plans = $derived<Plan[]>(plansFromOffer(offer));
  let plansError = $state(false);
  let balance = $state<CreditBalance | null>(null);
  let balanceError = $state(false);

  function readBalance() {
    getCreditBalance().then(b => { balance = b; balanceError = false; }).catch(() => { balanceError = true; });
  }

  $effect(() => {
    getOffer().then(o => { offer = o; }).catch(() => { plansError = true; });
    readBalance();
  });

  // #85 — amounts in state are already thousandths of their currency's unit,
  // normalized by lib/api.ts. Amounts of two currencies are never added.

  function entryLabel(reason: string): string {
    if (reason.startsWith('promo:')) return `Promo · ${reason.slice(6)}`;
    if (reason === 'order-payment') return 'Order payment';
    if (reason === 'order-paid-back') return 'Order payment returned';
    if (reason === 'voucher-returned') return 'Voucher credit returned to the voucher';
    return reason;
  }
</script>

<PortalShell activePage="billing">
  {#snippet children(user: User, org: Org | null)}
    <h1 class="text-2xl font-bold text-[var(--color-text-strong)]">Billing</h1>
    <p class="mt-1 text-sm text-[var(--color-text-dim)]">Your plan and your credit balance</p>

    <!-- Credit balance -->
    <div class="mt-6 rounded-xl border border-[var(--color-border)] bg-[var(--color-surface)] p-6">
      <div class="flex items-center justify-between">
        <div>
          <h2 class="text-base font-semibold text-[var(--color-text-strong)]">Credit balance</h2>
          <p class="mt-1 text-sm text-[var(--color-text-dim)]">
            Credits from promos and refunds — checkout is paid from this balance; an order it does not cover is refused.
          </p>
        </div>
        <div class="text-right">
          {#if balanceError}
            <p class="text-sm text-[var(--color-warn)]">The credit balance could not be read.</p>
          {:else if balance}
            {#each balance.credits as credit (credit.currency)}
              <p class="text-3xl font-bold text-[var(--color-accent)]">{formatMoney(credit.credit_baisa, credit.currency)}</p>
            {/each}
            <p class="text-xs text-[var(--color-text-dim)]">available</p>
          {/if}
        </div>
      </div>

      {#if balance && balance.entries.length > 0}
        <div class="mt-5 border-t border-[var(--color-border)] pt-4">
          <p class="mb-2 text-xs font-semibold uppercase tracking-wide text-[var(--color-text-dim)]">Recent activity</p>
          <div class="divide-y divide-[var(--color-border)]">
            {#each balance.entries as entry}
              <div class="flex items-center justify-between py-2">
                <div>
                  <p class="text-sm text-[var(--color-text)]">{entryLabel(entry.reason)}</p>
                  <p class="text-xs text-[var(--color-text-dim)]">{new Date(entry.created_at).toLocaleString()}</p>
                </div>
                <span class="text-sm font-semibold {entry.amount_baisa > 0 ? 'text-[var(--color-success)]' : 'text-[var(--color-text)]'}">
                  {formatMoney(entry.amount_baisa, entry.currency, { signed: true })}
                </span>
              </div>
            {/each}
          </div>
        </div>
      {/if}
    </div>

    <!-- Plan: the Organization's own record of what was bought -->
    <div class="mt-6 rounded-xl border border-[var(--color-border)] bg-[var(--color-surface)] p-6">
      <h2 class="mb-4 text-base font-semibold text-[var(--color-text-strong)]">Current Plan</h2>
      {#if org && !orderSettled(org)}
        <p class="text-sm text-[var(--color-text-dim)]">Your order is not paid yet. Your plan appears here as soon as it is.</p>
      {:else if org && planLabel(plans, org)}
        <p class="text-lg font-bold text-[var(--color-accent)]">{planLabel(plans, org)}</p>
        {#if plansError}
          <p class="mt-1 text-sm text-[var(--color-warn)]">The plan catalog could not be read, so the plan is shown by its code.</p>
        {/if}
      {:else}
        <p class="text-sm text-[var(--color-text-dim)]">No plan on this Organization.</p>
      {/if}
      {#if org?.pending_order}
        <p class="mt-3 text-sm text-[var(--color-warn)]" role="status">{pendingChange(plans, org)}</p>
      {/if}
    </div>

    {#if org && org.status === 'active' && plans.length > 0}
      {#key org.id}
        <PlanChange {org} {offer} {plans} onOrdered={readBalance} />
      {/key}
    {/if}
  {/snippet}
</PortalShell>
