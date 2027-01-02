<script lang="ts">
  // The owner orders another plan, other add-ons or other applications for the
  // Organization that is open. The order is paid from the credit balance and
  // carries the Organization's id, so no second Organization is made. The plan
  // on the Organization changes once the order is settled, not before.
  import { onDestroy, untrack } from 'svelte';
  import {
    getApps, getOrg, notifyAuthChanged, orderChange, quoteChange,
    planFor, type CatalogApp, type Org, type Plan,
  } from '../lib/api';
  import { API_BASE } from '../lib/config';
  import { addonsFromOffer, plansToOrder } from '../lib/offer';
  import { agreedPrice, appsOf, changeOrder, changesAnything, endingAddons, OrderKey, refusalOf, type ChangeQuote } from '../lib/planChange';
  import { formatMoney } from '../lib/currency';
  import { openOrgStream } from '../lib/orgStream';

  let { org, offer, plans, onOrdered }: {
    org: Org;
    offer: unknown;
    plans: Plan[];
    onOrdered: () => void;
  } = $props();

  // "Upgrade" on an application arrives as ?plan=<plan id>&app=<slug>.
  const asked = new URLSearchParams(window.location.search);
  const start = untrack(() => {
    const has = planFor(plans, org.plan_id, org.package_sku);
    return planFor(plansToOrder(plans, has), asked.get('plan')) ?? has;
  });

  let sku = $state(start?.sku ?? '');
  let addons = $state<string[]>(untrack(() => [...(org.addons ?? [])]));
  let removeApps = $state<string[]>([]);
  let installApps = $state<string[]>([]);
  let removalConfirmed = $state(false);
  let catalog = $state<CatalogApp[]>([]);
  let catalogRead = $state(false);
  let catalogError = $state(false);
  let quoted = $state<{ key: string; quote: ChangeQuote } | null>(null);
  let reading = $state(0);
  let quoteError = $state('');
  let ordering = $state(false);
  let orderError = $state('');
  let placed = $state<'' | 'waiting' | 'settled' | 'late' | 'unanswered'>('');

  const current = $derived(planFor(plans, org.plan_id, org.package_sku));
  const choices = $derived(plansToOrder(plans, current));
  const chosen = $derived(choices.find(p => p.sku === sku) ?? current ?? plans[0]);
  const offeredAddons = $derived(addonsFromOffer(offer, chosen.sku));
  const ending = $derived(endingAddons(offer, org, chosen.sku));
  const ownApps = $derived(appsOf(org, catalog));
  const order = $derived(changeOrder(offer, org, current, { plan: chosen, addons, installApps, removeApps }));
  const priceKey = $derived(JSON.stringify([order.package_sku, order.addons, order.topology, order.overage_mode, order.grow_ceiling, order.spend_limit_month]));
  const price = $derived(quoted?.key === priceKey ? quoted.quote : null);
  // An order is under way: until this page has seen it settled, another one
  // would be paid in full on top of it. After a reload billing refuses it.
  const underWay = $derived(ordering || placed === 'waiting' || placed === 'late' || placed === 'unanswered');
  const ready = $derived(
    catalogRead && current !== undefined && changesAnything(order, org, current, ownApps) && price !== null && !underWay
      && (removeApps.length === 0 || removalConfirmed),
  );

  const keys = new OrderKey(() => crypto.randomUUID());
  // After this time the page says that the order is not settled yet.
  const LATE_MS = 120_000;
  let stopFollowing = () => {};
  onDestroy(() => stopFollowing());

  getApps().then(all => {
    catalog = all;
    const app = all.find(a => a.slug === asked.get('app') && a.kind !== 'service');
    if (app && !appsOf(org, all).includes(app)) installApps = [app.slug];
  }).catch(() => { catalogError = true; }).finally(() => { catalogRead = true; });

  $effect(() => {
    const key = priceKey;
    void reading;
    quoteError = '';
    quoteChange(untrack(() => order))
      .then(q => { if (key === priceKey) quoted = { key, quote: q }; })
      .catch(err => {
        if (key === priceKey) quoteError = refusalOf(err).message || 'The price could not be read. Please try again.';
      });
  });

  function nameOfAddon(addon: string): string {
    return addonsFromOffer(offer, current?.sku ?? '').find(a => a.sku === addon)?.name ?? addon;
  }

  function toggled(list: string[], value: string, on: boolean): string[] {
    return on ? [...list.filter(v => v !== value), value] : list.filter(v => v !== value);
  }

  async function submit() {
    if (!price) return;
    const agreed = agreedPrice(price);
    ordering = true;
    orderError = '';
    const body = $state.snapshot(order) as typeof order;
    try {
      const result = await orderChange(body, agreed, keys.for(body));
      keys.placed();
      placed = 'waiting';
      onOrdered();
      followSettlement(result.order_id);
    } catch (err) {
      const refusal = refusalOf(err);
      if (refusal.repriced) {
        quoted = null;
        reading += 1;
        orderError = 'The price changed since this page read it. Nothing was ordered; look at the new price and order again.';
      } else if (refusal.missing_baisa > 0) {
        orderError = `Your credit balance is ${formatMoney(refusal.missing_baisa, agreed.expected_currency)} short. Nothing was ordered and your plan stays as it is.`;
      } else if (refusal.message) {
        orderError = refusal.message;
      } else {
        placed = 'unanswered';
      }
    } finally {
      ordering = false;
    }
  }

  // The order is settled after it is paid: the Organization's own record is read
  // when its state stream says that it changed (lib/orgStream.ts), until it
  // names this order; then the page reads everything again.
  function followSettlement(orderID: string) {
    stopFollowing();
    const late = setTimeout(() => { placed = 'late'; }, LATE_MS);
    const close = openOrgStream({
      apiBase: API_BASE,
      orgId: org.id,
      kinds: ['organization', 'application'],
      token: () => localStorage.getItem('org-token'),
      onChange: async () => {
        const now = await getOrg(org.id).catch(() => null);
        if (now?.order_id !== orderID || placed === 'settled') return;
        stopFollowing();
        removeApps = [];
        installApps = [];
        removalConfirmed = false;
        placed = 'settled';
        notifyAuthChanged();
      },
    });
    stopFollowing = () => { clearTimeout(late); close(); };
  }
</script>

<section
  aria-labelledby="change-plan"
  class="mt-6 rounded-xl border border-[var(--color-border)] bg-[var(--color-surface)] p-6"
>
  <h2 id="change-plan" class="text-base font-semibold text-[var(--color-text-strong)]">Change the plan of {org.name}</h2>
  <p class="mt-1 text-sm text-[var(--color-text-dim)]">
    The new monthly price is paid now, in full, from your credit balance. What you already paid for this month is credited on your statements.
    Your plan changes once the order is settled. A plan can be changed to a larger one.
  </p>

  <fieldset class="mt-4" disabled={underWay}>
    <legend class="mb-2 text-sm font-semibold text-[var(--color-text-strong)]">Plan</legend>
    <div class="grid gap-2 sm:grid-cols-2">
      {#each choices as plan (plan.sku)}
        <label class="flex cursor-pointer items-center gap-3 rounded-lg border border-[var(--color-border)] p-3 text-sm text-[var(--color-text)]">
          <input type="radio" name="plan" value={plan.sku} bind:group={sku} />
          <span class="flex-1">{plan.name}{plan.sku === current?.sku ? ' (current)' : ''}</span>
          <span>{formatMoney(plan.price_minor, plan.currency)} / month</span>
        </label>
      {/each}
    </div>
    {#if !current}
      <p class="text-sm text-[var(--color-warn)]">Your present plan is not in the offer any more, so it cannot be changed here. Contact support; your Organization keeps running as it is.</p>
    {:else if choices.length === 1}
      <p class="mt-2 text-sm text-[var(--color-text-dim)]">There is no larger plan than yours in the offer.</p>
    {/if}
  </fieldset>

  {#if offeredAddons.length > 0}
    <fieldset class="mt-4" disabled={underWay}>
      <legend class="mb-2 text-sm font-semibold text-[var(--color-text-strong)]">Add-ons</legend>
      {#each offeredAddons as addon (addon.sku)}
        <label class="flex cursor-pointer items-center gap-3 py-1 text-sm text-[var(--color-text)]">
          <input
            type="checkbox"
            checked={addons.includes(addon.sku)}
            onchange={e => { addons = toggled(addons, addon.sku, e.currentTarget.checked); }}
          />
          <span class="flex-1">{addon.name}</span>
          <span>{formatMoney(addon.price_minor, chosen.currency)} / month</span>
        </label>
      {/each}
    </fieldset>
  {/if}
  {#if ending.length > 0}
    <p class="mt-2 text-sm text-[var(--color-warn)]">
      Not sold as an add-on with {chosen.name}, so it ends as one with this order: {ending.map(nameOfAddon).join(', ')}.
    </p>
  {/if}
  {#if org.overage_mode === 'grow' && order.overage_mode === 'capped'}
    <p class="mt-2 text-sm text-[var(--color-warn)]">{chosen.name} does not grow above its allowance; your Organization is capped with it.</p>
  {/if}

  {#if ownApps.length > 0 || installApps.length > 0}
    <fieldset class="mt-4" disabled={underWay}>
      <legend class="mb-2 text-sm font-semibold text-[var(--color-text-strong)]">Applications</legend>
      {#each ownApps as app (app.id)}
        <label class="flex cursor-pointer items-center gap-3 py-1 text-sm text-[var(--color-text)]">
          <input
            type="checkbox"
            checked={!removeApps.includes(app.slug)}
            onchange={e => { removeApps = toggled(removeApps, app.slug, !e.currentTarget.checked); removalConfirmed = false; }}
          />
          <span>{app.name}</span>
        </label>
      {/each}
      {#each installApps as slug (slug)}
        <p class="py-1 text-sm text-[var(--color-text)]">
          {catalog.find(a => a.slug === slug)?.name ?? slug} is installed with this order.
          <button type="button" class="underline" onclick={() => { installApps = toggled(installApps, slug, false); }}>Leave it out</button>
        </p>
      {/each}
    </fieldset>
  {/if}
  {#if catalogError}
    <p class="mt-2 text-sm text-[var(--color-warn)]">The applications could not be read; they stay as they are.</p>
  {/if}
  {#if removeApps.length > 0}
    <label class="mt-2 flex cursor-pointer items-start gap-3 text-sm text-[var(--color-danger)]">
      <input type="checkbox" class="mt-1" bind:checked={removalConfirmed} />
      <span>
        Remove {ownApps.filter(a => removeApps.includes(a.slug)).map(a => a.name).join(', ')} and delete the data.
        This cannot be undone.
      </span>
    </label>
  {/if}

  <div class="mt-5 flex flex-wrap items-center justify-between gap-3 border-t border-[var(--color-border)] pt-4">
    <p class="text-sm text-[var(--color-text)]" aria-live="polite">
      {#if quoteError}
        <span class="text-[var(--color-warn)]">{quoteError}</span>
      {:else if price !== null}
        To pay now: <strong>{formatMoney(price.amount_baisa, price.currency)}</strong>
      {:else}
        Reading the price…
      {/if}
    </p>
    <button
      type="button"
      class="rounded-lg bg-[var(--color-accent)] px-4 py-2 text-sm font-semibold text-white disabled:cursor-not-allowed disabled:opacity-50"
      disabled={!ready}
      onclick={submit}
    >
      {ordering ? 'Ordering…' : 'Order and pay from balance'}
    </button>
  </div>
  <div role="status" class="mt-3 text-sm">
    {#if orderError}
      <p class="text-[var(--color-danger)]">{orderError}</p>
    {:else if placed === 'waiting'}
      <p class="text-[var(--color-text)]">Your order is paid. {org.name} changes as soon as it is settled.</p>
    {:else if placed === 'settled'}
      <p class="text-[var(--color-success)]">Your order is settled. {org.name} has what you ordered; its resources follow within minutes.</p>
    {:else if placed === 'late'}
      <p class="text-[var(--color-text)]">Your order is paid and not settled yet. Nothing more is needed from you; you can order another change once it is. If your plan has not changed by tomorrow, contact support.</p>
    {:else if placed === 'unanswered'}
      <p class="text-[var(--color-danger)]">The answer did not arrive, so your order may be paid. Reload this page and look at your balance and your plan before you order again.</p>
    {/if}
  </div>
</section>
