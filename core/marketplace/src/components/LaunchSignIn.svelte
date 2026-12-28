<script lang="ts">
  // LaunchSignIn (ACC-642): the launch page can no longer read the launch
  // because its sign-in was refused. It says so, and offers the storefront's
  // own sign-in (email, then the 6-digit code) in place, so the customer does
  // not have to leave the page that follows the order.
  import { untrack } from 'svelte';
  import { RateLimitError, RequestError, sendMagicLink, setAuthTokens, verifyMagicLink } from '../lib/api';
  import { codeExpiryNotice } from '../lib/checkoutSignIn';
  import PinInput6 from './PinInput6.svelte';

  // The status the last read was refused with: 401 the sign-in has ended,
  // 403 the signed-in account is not a member of this Organization.
  // renewing: a 401 while the sign-in still stands, its renewal just did not
  // go through. readsAgain: the page reads again by itself.
  let { refused, renewing = false, readsAgain = false, onSignedIn }: {
    refused: number; renewing?: boolean; readsAgain?: boolean; onSignedIn: () => void;
  } = $props();

  let email = $state('');
  let sent = $state(false);
  let expiresIn = $state<number | null>(null);
  let busy = $state(false);
  let problem = $state('');
  let pinReset = $state(0);

  async function send() {
    busy = true;
    problem = '';
    try {
      const res = await sendMagicLink(email);
      expiresIn = typeof res?.expires_in_sec === 'number' ? res.expires_in_sec : null;
      sent = true;
    } catch (e) {
      problem = e instanceof RateLimitError ? e.message : 'We could not send the code. Please try again in a minute.';
    }
    busy = false;
  }

  async function verify(code: string) {
    if (busy) return;
    busy = true;
    problem = '';
    try {
      const res = await verifyMagicLink(email, code);
      setAuthTokens(res.token, res.refresh_token);
      sent = false;
      onSignedIn();
    } catch (e) {
      problem = e instanceof RateLimitError
        ? e.message
        : e instanceof RequestError && (e.status === 400 || e.status === 401)
          ? 'That code is wrong or has expired. Type it again or ask for a new one.'
          : 'We could not check the code. Please try again in a minute.';
    }
    pinReset += 1;
    busy = false;
  }
</script>

<section
  data-testid="launching-signed-out"
  aria-label="Sign in to follow the launch"
  class="mt-6 rounded-xl border border-[var(--color-border)] bg-[var(--color-bg)] p-5"
>
  <div role="status">
    <h2 class="text-sm font-semibold text-[var(--color-text-strong)]">
      {renewing ? 'This page cannot read your launch just now' : 'This page no longer follows your launch'}
    </h2>
    <p class="mt-1 text-sm text-[var(--color-text-dim)]">
      {refused === 403
        ? 'The account you are signed in with cannot see this Organization.'
        : renewing
          ? 'Your sign-in could not be renewed just now.'
          : 'Your sign-in has ended.'}
      The launch itself goes on.
      {renewing && readsAgain
        ? 'This page tries again by itself; you can also sign in again.'
        : 'Sign in to see its current stage.'}
    </p>
  </div>
  {#if !sent}
    <form class="mt-4" onsubmit={(e) => { e.preventDefault(); void send(); }}>
      <input
        type="email"
        bind:value={email}
        aria-label="Email address"
        autocomplete="email"
        placeholder="you@company.com"
        required
        class="mb-3 w-full rounded-xl border border-[var(--color-border)] bg-[var(--color-bg)] px-4 py-3 text-sm text-[var(--color-text)] placeholder-[var(--color-text-dimmer)] focus:border-[var(--color-accent)]"
      />
      <button
        type="submit"
        disabled={busy}
        class="flex w-full items-center justify-center rounded-xl bg-[var(--color-accent)] px-4 py-3 text-sm font-semibold text-white transition-colors hover:bg-[var(--color-accent-hover)] disabled:opacity-50"
      >
        {busy ? 'Sending...' : 'Send sign-in code'}
      </button>
    </form>
  {:else}
    <p class="mb-3 mt-4 text-sm text-[var(--color-text-dim)]">
      A 6-digit code was sent to <span class="font-medium text-[var(--color-text)]">{email}</span>
    </p>
    <PinInput6 resetKey={pinReset} disabled={busy} onComplete={(pin) => { void untrack(() => verify(pin)); }} testId="launching-pin" />
    <p class="mt-3 text-xs text-[var(--color-text-dimmer)]">
      {codeExpiryNotice(expiresIn)}
      <button
        type="button"
        onclick={() => { sent = false; problem = ''; }}
        class="ml-1 font-semibold text-[var(--color-accent)] underline underline-offset-2 hover:text-[var(--color-accent-hover)]"
      >
        Send a new code
      </button>
    </p>
  {/if}
  {#if problem}
    <p role="alert" class="mt-3 text-sm text-[var(--color-danger)]">{problem}</p>
  {/if}
</section>
