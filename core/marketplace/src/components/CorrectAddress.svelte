<script lang="ts">
  // The one form that corrects the address of an order the sign-in does not
  // take. The new address becomes the owner of the order for good, so it is
  // sent only with a proof of its mailbox: the code mailed to it. The sentence
  // comes from the order itself (`owner_email_problem`), the answers to an
  // address and to a code from the server: no rule about addresses is written
  // a second time here.
  import { correctOwnerEmail, proveAddress, sendCodeProblem, sendMagicLink, type Tenant } from '../lib/api';
  import PinInput6 from './PinInput6.svelte';

  let { orgId, problem, onCorrected }: {
    orgId: string;
    problem: string;
    onCorrected: (org: Tenant) => void;
  } = $props();

  let address = $state('');
  // The address the code went to; empty while an address is asked for.
  let mailed = $state('');
  let code = $state('');
  let codeReset = $state(0);
  // A code works once: its proof is kept for a second try of the correction.
  let proof = $state('');
  let refusal = $state('');
  let busy = $state(false);

  async function step(action: () => Promise<void>) {
    if (busy) return;
    busy = true;
    refusal = '';
    try {
      await action();
    } catch (e) {
      refusal = e instanceof Error ? e.message : String(e);
    } finally {
      busy = false;
    }
  }

  async function sendCode(to: string) {
    try {
      await sendMagicLink(to);
    } catch (e) {
      throw new Error(sendCodeProblem(e));
    }
    mailed = to;
    proof = '';
    codeReset++;
  }

  async function correct() {
    if (!proof) {
      try {
        proof = await proveAddress(mailed, code);
      } catch (e) {
        codeReset++;
        throw e;
      }
    }
    onCorrected(await correctOwnerEmail(orgId, mailed, proof));
  }

  function submit(ev: SubmitEvent) {
    ev.preventDefault();
    if (!mailed) {
      // In lower case, as the code is sent and proven.
      void step(() => sendCode(address.trim().toLowerCase()));
    } else if (proof || code.length === 6) {
      void step(correct);
    }
  }

  function otherAddress() {
    mailed = '';
    proof = '';
    refusal = '';
  }

  const primary = 'inline-flex w-full items-center justify-center gap-2 rounded-xl bg-[var(--color-accent)] px-5 py-2.5 text-sm font-semibold text-white transition-colors hover:bg-[var(--color-accent-hover)] disabled:cursor-not-allowed disabled:opacity-50';
  const link = 'font-semibold text-[var(--color-accent)] underline underline-offset-2 hover:text-[var(--color-accent-hover)] disabled:opacity-50';
</script>

{#snippet refused()}
  {#if refusal}
    <p id="correct-address-refusal" class="mb-3 text-sm text-[var(--color-danger)]" role="alert">{refusal}</p>
  {/if}
{/snippet}

<!-- novalidate: the browser's own rule for an address is a different one. -->
<form onsubmit={submit} novalidate class="text-left" data-testid="correct-address">
  <p class="mb-4 text-sm text-[var(--color-text)]" role="status" data-testid="correct-address-problem">{problem}</p>
  {#if !mailed}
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
    {@render refused()}
    <button type="submit" disabled={busy || address.trim() === ''} class={primary}>
      {busy ? 'Sending…' : 'Send a code to this address'}
    </button>
  {:else}
    <p class="mb-3 text-sm text-[var(--color-text)]" role="status" data-testid="correct-address-mailed">
      We sent a 6-digit code to <strong>{mailed}</strong>. Enter it to use this address for your order.
    </p>
    {#if !proof}
      <div class="mb-3">
        <PinInput6 resetKey={codeReset} disabled={busy} onChange={(pin) => { code = pin; }} testId="correct-address-code" />
      </div>
    {/if}
    {@render refused()}
    <button type="submit" disabled={busy || (!proof && code.length !== 6)} class={primary}>
      {busy ? 'Saving…' : 'Use this address'}
    </button>
    <p class="mt-3 flex justify-between text-xs">
      <button type="button" disabled={busy} onclick={otherAddress} class={link} data-testid="correct-address-other">Use another address</button>
      <button type="button" disabled={busy} onclick={() => step(() => sendCode(mailed))} class={link} data-testid="correct-address-new-code">Send a new code</button>
    </p>
  {/if}
</form>
