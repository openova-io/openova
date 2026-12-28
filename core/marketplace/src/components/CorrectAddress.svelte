<script lang="ts">
  // The one form that corrects the address of an order the sign-in does not
  // take. The sentence comes from the order itself (`owner_email_problem`), the
  // answer to a new address from the server: no rule about addresses is
  // written a second time here.
  import { correctOwnerEmail, type Tenant } from '../lib/api';

  let { orgId, problem, onCorrected }: {
    orgId: string;
    problem: string;
    onCorrected: (org: Tenant) => void;
  } = $props();

  let address = $state('');
  let refusal = $state('');
  let saving = $state(false);

  async function save(ev: SubmitEvent) {
    ev.preventDefault();
    if (saving) return;
    saving = true;
    refusal = '';
    try {
      onCorrected(await correctOwnerEmail(orgId, address.trim()));
    } catch (e) {
      refusal = e instanceof Error ? e.message : String(e);
    } finally {
      saving = false;
    }
  }
</script>

<!-- novalidate: the browser's own rule for an address is a different one. -->
<form onsubmit={save} novalidate class="text-left" data-testid="correct-address">
  <p class="mb-4 text-sm text-[var(--color-text)]" role="status" data-testid="correct-address-problem">{problem}</p>
  <label for="correct-address-field" class="mb-1 block text-sm font-medium text-[var(--color-text)]">Your new address</label>
  <input
    id="correct-address-field"
    type="email"
    autocomplete="email"
    placeholder="name@example.com"
    bind:value={address}
    aria-invalid={refusal !== ''}
    aria-describedby={refusal ? 'correct-address-refusal' : undefined}
    class="mb-3 w-full rounded-xl border border-[var(--color-border)] bg-[var(--color-bg)] px-4 py-3 text-sm text-[var(--color-text)] placeholder-[var(--color-text-dimmer)] focus:border-[var(--color-accent)] focus:outline-none"
  />
  {#if refusal}
    <p id="correct-address-refusal" class="mb-3 text-sm text-[var(--color-danger)]" role="alert">{refusal}</p>
  {/if}
  <button
    type="submit"
    disabled={saving || address.trim() === ''}
    class="inline-flex w-full items-center justify-center gap-2 rounded-xl bg-[var(--color-accent)] px-5 py-2.5 text-sm font-semibold text-white transition-colors hover:bg-[var(--color-accent-hover)] disabled:cursor-not-allowed disabled:opacity-50"
  >
    {saving ? 'Saving…' : 'Use this address'}
  </button>
</form>
