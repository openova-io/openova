<script lang="ts">
  import { untrack } from 'svelte';
  import { getApps, sendMagicLink, verifyMagicLink, getMe, createTenant, getMyOrgs, askWhetherOrdered, createCheckout, getQuote, startProvisioning, getCreditBalance, redeemVoucherPreview, setAuthTokens, setActiveOrg, setActiveOrgSlug, setActiveOrgConsoleHost, sendCodeProblem, NO_PACKAGE_MESSAGE, InsufficientCreditError, RateLimitError, VoucherRefusedError, type CheckoutRequest, type PurchaseContent, type Tenant, type User, type QuoteResponse } from '../lib/api';
  import { keepOfferedApps, readCart, clearCart, cartForOrder, settleCart, tenantCacheKey, CART_STRINGS } from '../lib/cart';
  import LeftOutNotice from './LeftOutNotice.svelte';
  import { ADDRESS_STRINGS as AS, checkAddress, isAlreadyPaid, loadPool, normalizeSlug, orderRefusal, otherAddress, poolProblem, type AddressCheck, type Pool } from '../lib/address';
  import { CREDIT_CURRENCY, formatMoney } from '../lib/currency';
  import { overageFieldsFor, overageSummary, quoteRequestFor, quoteable, topologyFor, QUOTE_STRINGS } from '../lib/quote';
  import { documentOf, loadPublicPackages, packageForCart, PACKAGE_STRINGS, type PublicPackages } from '../lib/packages';
  import { consoleHandoffHref, consoleLaunchHref } from '../lib/config';
  import { alreadyOrdered, anotherCreditCurrency, ATTEMPT_STRINGS, changedTotal, ColleaguesOrganization, endCheckoutAttempt, keepCheckoutAttempt, provesNoOrder, questionAbout, refusesRepeat, saysAlreadyPaid, saysNotPlaced, unansweredCheckout, type CheckoutAttempt, type EarlierOrder } from '../lib/checkoutAttempt';
  import { creditCoversOrder, creditCurrencyProblem, currencyCode, paymentProblem, voucherCredit, voucherNeededMessage, voucherTooSmallMessage, type Credits, type Voucher } from '../lib/checkoutPaymentGate';
  import { codeExpiryNotice, needsFreshCode } from '../lib/checkoutSignIn';
  import CorrectAddress from './CorrectAddress.svelte';
  import PinInput6 from './PinInput6.svelte';

  let cart = $state(readCart());
  // The offer is the one source of packages: the cart is settled against it
  // on load (a stored cart that names no package of the offer is re-priced or
  // emptied) and the plan name shown is the package's.
  let doc = $state<PublicPackages | null>(null);
  let planNotice = $state<string | null>(null);
  const selectedPackage = $derived(doc ? packageForCart(doc, cart) : null);
  // #5104 facet B — the BCP step stores the choice at
  // cart.appConfigs.postgres.active_hot_standby; the same derivation feeds
  // the quote and the checkout POST (topologyFor), so what is shown is what
  // is billed.
  const hotStandby = $derived(topologyFor(cart) === 'active-hot-standby');

  // #6971 — the order summary and the total come from POST /billing/quote,
  // the pricing seam /billing/checkout bills through: the plan from the
  // offer package, one line per add-on in the cart's one list (the chosen
  // package's optional features as offer SKUs), the #5104 topology
  // surcharge. Nothing here sums money
  // and no add-on list is resolved client-side — the server names and prices
  // every line. Until the quote answers — or when it cannot — the total
  // reads as unavailable and the purchase button stays disabled: the amount
  // is what the customer is agreeing to. Nothing is priced before the offer
  // is in hand: the cart is settled against it first, and a cart that could
  // not be checked against the offer is not one the customer may buy.
  let quote = $state<QuoteResponse | null>(null);
  let quoteError = $state<string | null>(null);
  // The request the shown quote priced (not reactive: only compared). The
  // order goes out only for this request; Purchase re-reads the cart and stops
  // when it differs.
  let quotedKey: string | null = null;
  $effect(() => {
    const req = quoteRequestFor(cart);
    if (!doc || !quoteable(req)) { quote = null; quoteError = null; quotedKey = null; return; }
    const key = JSON.stringify(req);
    if (key !== quotedKey) { quote = null; quotedKey = null; }
    let stale = false;
    getQuote(req)
      .then(q => { if (!stale) { quote = q; quoteError = null; quotedKey = key; } })
      .catch(e => { if (!stale) { quote = null; quotedKey = null; quoteError = e instanceof Error ? e.message : String(e); } });
    return () => { stale = true; };
  });
  const totalCost = $derived(quote?.amount_baisa ?? 0);
  // A figure of the quote, in the quote's own currency.
  const priced = (amount: number) => formatMoney(amount, quote?.currency ?? 'OMR');
  // #6971 — the grow choice as the quote echoed it (the cart's until it answers).
  const overage = $derived(overageSummary(quote, cart, null, priced));

  // The applications as the catalog offers them now. Without an answer the
  // order goes on as it is: the services judge its applications.
  $effect(() => {
    getApps().then((apps) => { cart = keepOfferedApps(apps); }).catch(() => {});
  });

  let offerReads = $state(0); // raised to read the offer again
  $effect(() => {
    void offerReads;
    loadPublicPackages().then(documentOf).then(d => {
      doc = d;
      if (!d) { planNotice = PACKAGE_STRINGS.pricesUnavailable; return; }
      const settled = settleCart(d);
      cart = settled.cart;
      if (settled.reset) planNotice = settled.message;
      else planNotice = packageForCart(d, cart) ? null : NO_PACKAGE_MESSAGE;
    }).catch(() => { planNotice = PACKAGE_STRINGS.pricesUnavailable; });
  });

  // #85 — checkout renders all OMR values via the shared helper so they
  // match the plan cards, review sidebar, and console billing page exactly.
  let user = $state<User | null>(null);
  let authMode = $state<'login' | 'verify'>('login');
  let email = $state(cart.email || '');
  let code = $state('');
  let authError = $state('');
  let authLoading = $state(false);
  // UAT row 84 — how long the server says this code is good for. Rendered
  // instead of a hardcoded sentence, which had drifted to twice the real TTL.
  // Null until the send call answers; codeExpiryNotice falls back then.
  let codeExpiresInSec = $state<number | null>(null);
  let checkoutLoading = $state(false);
  let provisionError = $state('');
  // Billing refused an order for its total: from then on the button names the
  // total, so the press that agrees to the new one is a press on a named price.
  let namesTotal = $state(false);
  // The stored order that waits for another address of its owner.
  let refusedOrder = $state<{ id: string; problem: string } | null>(null);
  // This customer's order that was sent and has no answer yet. While there is
  // one, the page offers only to ask for its answer: any other order now could
  // be a second payment for the same purchase.
  let unanswered = $state.raw<CheckoutAttempt | null>(null);
  // The Organization that already is what the customer orders: billing found his
  // order of this same purchase, or the name he typed is a colleague's. He opens
  // it, or says that he wants one more.
  type Ordered = {
    // The earlier order of his that the next one comes on top of, if any.
    orderId?: string;
    // Null: it exists but is not in his list, so it cannot be opened here.
    tenant: CheckoutAttempt['tenant'] | null;
    sameOrganization: boolean;
    unpaid?: boolean; // a colleague started it and nobody paid yet
  };
  let ordered = $state.raw<Ordered | null>(null);
  $effect(() => {
    unanswered = user ? unansweredCheckout(user.id) : null;
    ordered = null;
    refusedOrder = null;
    startDelayed = null;
  });
  // The Organization whose order is paid and whose direct start failed. While it
  // is set, the page offers nothing but to open it: no button pays again.
  let startDelayed = $state.raw<CheckoutAttempt['tenant'] | null>(null);
  // The button that was pressed is gone, so the focus goes to what replaced it.
  const takeFocus = (node: HTMLElement) => node.focus();
  let tenantId = $state('');
  // The Organization whose order turned out to be paid already.
  type Prepared = { id: string; slug: string; parent_domain?: string; console_host?: string; owner_email_problem?: string };
  let paidOrganization = $state<Prepared | null>(null);
  let orgName = $state(cart.orgName || '');
  // Subdomain is validated in AddonsStep and persisted to cart there. Trust
  // cart.subdomain as the source of truth when present; the inline editor only
  // shows up as a fallback when the user skipped add-ons.
  let subdomain = $state(cart.subdomain || '');
  let userEditedSubdomain = $state(!!cart.subdomain);
  // #116 — pre-fill the promo code field if the redeemer arrived via the
  // public /redeem?code=... landing. The redeem page stashes the code
  // under `org-pending-voucher` and redirects to /plans; by the time the
  // user reaches checkout, this state is hydrated. The slot is cleared
  // after a successful checkout (in submit() below) so a returning
  // customer doesn't have a stale code stuck in their UI.
  let promoCode = $state(
    (typeof localStorage !== 'undefined' && localStorage.getItem('org-pending-voucher')) || '',
  );

  // ── PIN UX ────────────────────────────────────────────────────────────
  // Single PinInput6 component (Svelte 5 port of the canonical React
  // component on the Sovereign wizard side, products/catalyst/bootstrap/
  // ui/src/components/PinInput6.tsx). One hidden <input maxlength=6>
  // overlaid on 6 decorative boxes — auto-focused on mount + tab-back,
  // so paste anywhere just works. #1010.
  let pinResetCounter = $state(0);
  function onPinChange(v: string) { code = v; }
  function onPinComplete(v: string) {
    code = v;
    if (!authLoading) handleVerify();
  }

  // Email pill — copy-on-click for one-shot copy of the address the code
  // was sent to, so the operator can pivot to their email client and
  // paste it into the search bar.
  let emailCopied = $state(false);
  let emailCopyTimer: ReturnType<typeof setTimeout> | null = null;
  async function copyEmail() {
    try {
      await navigator.clipboard.writeText(email);
      emailCopied = true;
      if (emailCopyTimer) clearTimeout(emailCopyTimer);
      emailCopyTimer = setTimeout(() => { emailCopied = false; }, 1500);
    } catch {
      // Fallback: select the pill text so the user can Cmd-C.
      const sel = window.getSelection();
      const range = document.createRange();
      const tgt = document.getElementById('checkout-email-pill-text');
      if (tgt && sel) {
        range.selectNodeContents(tgt);
        sel.removeAllRanges();
        sel.addRange(range);
      }
    }
  }
  // The address is ordered as it stands on this page or not at all. The
  // domain is the one chosen on /addons; a customer who skipped that step gets
  // the installation's first, shown before he orders.
  let pool = $state<Pool>({ state: 'loading' });
  function readPool() {
    pool = { state: 'loading' };
    void loadPool().then(p => { pool = p; });
  }
  $effect(() => { untrack(readPool); });
  const tld = $derived(cart.tld || (pool.state === 'ready' ? pool.domains[0] : ''));
  let slugCheck = $state<AddressCheck>({ status: 'idle' });
  let slugChecked = $state('');
  let slugTimer: ReturnType<typeof setTimeout> | null = null;

  function derivedSlug(): string {
    // Subdomain wins only if the user has actually edited it. Otherwise we
    // derive purely from orgName, which keeps the URL in sync with what
    // appears on screen and prevents stale cart state from winning.
    const src = userEditedSubdomain ? (subdomain || orgName) : orgName;
    return normalizeSlug(src) || '';
  }

  // Auto-mirror orgName → subdomain while the user hasn't taken manual control.
  $effect(() => {
    if (!userEditedSubdomain) {
      subdomain = normalizeSlug(orgName);
    }
  });

  // Debounced subdomain availability check. Tracks both fields so that users
  // who only type a workspace name (leaving subdomain blank) still see whether
  // the derived slug is available.
  $effect(() => {
    // Track all, so Svelte re-runs this effect when one changes. The visitor
    // too: a name his own unpaid order holds is free for him once he signs in.
    void subdomain; void orgName; void user;
    const domain = tld;
    if (slugTimer) { clearTimeout(slugTimer); slugTimer = null; }
    const s = derivedSlug();
    if (!s || !domain || pool.state !== 'ready') { slugCheck = { status: 'idle' }; slugChecked = ''; return; }
    const domains = pool.domains;
    slugChecked = s;
    if (s.length < 3) { slugCheck = { status: 'invalid' }; return; }
    slugCheck = { status: 'checking' };
    // The answer to an older question says nothing once a newer one was asked,
    // also when only the customer changed and the address did not.
    let stale = false;
    slugTimer = setTimeout(async () => {
      const answer = await checkAddress(s, domain, domains);
      if (!stale) slugCheck = answer;
    }, 400);
    return () => { stale = true; };
  });

  // Why the address on the page cannot be ordered, or null. It holds
  // Purchase. A check that is under way or failed does not: the tenant
  // service judges the address again before anything is charged.
  const addressProblem = $derived.by(() => {
    if (pool.state === 'loading') return null;
    const p = poolProblem(pool, tld);
    if (p) return p;
    if (derivedSlug().length < 3) return AS.tooShort;
    return slugCheck.status === 'taken' ? slugCheck.reason : null;
  });
  // A colleague's Organization is shown when he presses Purchase, so that he can
  // open it: nothing is ordered under its name.
  const purchaseHeld = $derived(addressProblem !== null && !(slugCheck.status === 'taken' && slugCheck.colleagues));

  // Check if already authenticated
  $effect(() => {
    const token = localStorage.getItem('org-token');
    if (token) {
      getMe()
        .then((u) => { user = u; })
        .catch(() => { localStorage.removeItem('org-token'); });
    }
  });

  // Credit (shown only when signed in): the customer's balance, and what the
  // code in the voucher field adds to it. Billing redeems the code only inside
  // the /billing/checkout transaction, so a voucher never shows in the balance
  // beforehand: its worth comes from the redeem preview (#3057). Both are in
  // thousandths, like `totalCost`, and each has a currency: only what is in the
  // currency of the offer is counted. null = not read: still being read, or the
  // read failed and `balanceError` / `voucherError` says why. A failed read is
  // not "no credit".
  let credits = $state<Credits | null>(null);
  let balanceError = $state<string | null>(null);
  let balanceReads = $state(0); // raised to read the balance again
  $effect(() => {
    void balanceReads;
    if (!user) return;
    credits = null;
    balanceError = null;
    let stale = false;
    getCreditBalance()
      .then(b => { if (!stale) credits = b.credits; })
      .catch(e => { if (!stale) balanceError = e instanceof Error ? e.message : String(e); });
    return () => { stale = true; };
  });

  let voucher = $state<Voucher | null>({ kind: 'none' });
  let voucherError = $state<string | null>(null);
  const broughtCode = promoCode.trim(); // from /redeem: complete, read at once
  $effect(() => {
    const code = promoCode.trim();
    if (!user) return;
    voucherError = null;
    if (!code) { voucher = { kind: 'none' }; return; }
    voucher = null;
    let stale = false;
    const read = () => {
      redeemVoucherPreview(code)
        .then(v => { if (!stale) voucher = v; })
        .catch(e => { if (!stale) voucherError = e instanceof Error ? e.message : String(e); });
    };
    // A code being typed is read once the customer pauses: one read per key
    // would call every prefix invalid and use up the preview's rate limit.
    const timer = code !== broughtCode ? setTimeout(read, 400) : null;
    if (!timer) read();
    return () => { stale = true; if (timer) clearTimeout(timer); };
  });

  const currency = $derived(quote ? currencyCode(quote.currency) : CREDIT_CURRENCY);
  const balanceBaisa = $derived(credits && (credits[currency] ?? 0));
  const otherCredits = $derived(Object.entries(credits ?? {}).filter(([c, amount]) => c !== currency && amount > 0));
  const creditReading = $derived((balanceBaisa === null && !balanceError) || (voucher === null && !voucherError));
  const creditError = $derived(balanceError ?? voucherError);
  const creditBaisa = $derived((balanceBaisa ?? 0) + voucherCredit(voucher, currency));
  const creditCovers = $derived(creditCoversOrder(totalCost, creditBaisa));
  // Why billing would refuse this order (lib/checkoutPaymentGate states its
  // rules), or null. It holds Purchase: the order could only be refused. When
  // the credit could not be read there is no answer here and billing decides.
  const problem = $derived(quote && !creditReading ? paymentProblem(totalCost, balanceBaisa, voucher, currency) : null);
  // The customer's credit is in another currency than this offer: the page has no
  // button that orders until a voucher in the offer's currency is entered, which
  // does not help a grow order.
  const unpayable = $derived(creditCurrencyProblem(quote, credits, voucher));
  const grows = $derived(quote?.overage_mode === 'grow');
  // What the one alert says. The page may open with an offer that cannot be paid:
  // it is said when the credit is read, so the alert has stood in the page before.
  const refusal = $derived(unpayable && !unanswered ? (creditReading ? '' : unpayable) : provisionError);

  function redirectToConsole(slug?: string) {
    const tok = localStorage.getItem('org-token') || '';
    const refresh = localStorage.getItem('org-refresh-token') || '';
    // TBD-V10 #2001: pass the tenant slug so `deriveConsoleURL` composes
    // `console.<slug>.<sov-fqdn>` (per-tenant) instead of
    // `console.<sov-fqdn>` (operator). If `slug` is undefined the helper
    // falls back to the slug persisted in localStorage by
    // `setActiveOrgSlug` (see api.ts) when the function is called without
    // an explicit argument.
    //
    // #4182/#4186: hand off via the SECURE /auth/org-handover endpoint —
    // catalyst-api burns the token into an HttpOnly cookie and 302s to a
    // clean /jobs. NO token/refresh ever lands in the browser address bar
    // after the hop; the refresh token stays in client storage.
    //
    // #4273: for a per-Org Sovereign console the host's DNS/TLS/HTTPRoute are
    // still provisioning at this instant — an immediate cross-host bounce
    // raced them and landed the FIRST click on NXDOMAIN. `consoleLaunchHref`
    // routes through the marketplace-origin `/launching` interstitial which
    // polls the per-Org `/healthz` and only forwards to `/auth/org-handover`
    // once the host serves a response. The mothership `/nova` console always
    // resolves, so there `consoleLaunchHref` is a pass-through to the direct
    // handoff (no extra hop).
    window.location.href = consoleLaunchHref(tok, refresh, { slug });
  }

  async function handleSendCode() {
    authLoading = true;
    authError = '';
    try {
      const res = await sendMagicLink(email);
      // Render the expiry the server actually granted. An older server that
      // does not report it leaves this null and the notice falls back.
      codeExpiresInSec = typeof res?.expires_in_sec === 'number' ? res.expires_in_sec : null;
      authMode = 'verify';
    } catch (e: any) {
      authError = sendCodeProblem(e);
    }
    authLoading = false;
  }

  // UAT row 84 — the way OUT of the 6-digit screen.
  //
  // `authMode` used to go 'login' -> 'verify' and stop there: nothing in this
  // component ever set it back. A customer whose code expired (or who mistyped
  // their address, or who burned the 5-attempt cap) had no resend, no edit, no
  // back — every further guess returned "invalid or expired code" and the only
  // escape was reloading the page and losing the funnel state. That is the
  // last screen before a purchase.
  //
  // Returning to the email stage rather than silently re-sending is deliberate:
  // the most common reason a code never arrives is a typo in the address, and a
  // blind resend would post a second code to the same wrong mailbox. The field
  // is pre-filled, so for a genuine expiry it is one extra click.
  function requestNewCode() {
    authMode = 'login';
    code = '';
    pinResetCounter += 1;
    authError = '';
    codeExpiresInSec = null;
  }

  async function handleVerify() {
    authLoading = true;
    authError = '';
    try {
      const res = await verifyMagicLink(email, code);
      setAuthTokens(res.token, res.refresh_token);
      // Clear the PIN from local state immediately on success — credential
      // hygiene #10 (never linger longer than necessary).
      code = '';
      pinResetCounter += 1;
      user = res.user;
    } catch (e: any) {
      authError = e.message;
      // Clear the boxes so the user can retype without backspace-chasing.
      code = '';
      pinResetCounter += 1;
    }
    authLoading = false;
  }

  // Billing is not asked about it: for a member who may pay there the question
  // would be an order. His own list already says whose it is.
  async function refuseColleaguesName(slug: string) {
    const theirs = (await readMyOrgs()).find((o) =>
      o.slug === slug && o.status !== 'deleted' && o.owner_id && o.owner_id !== user?.id);
    if (theirs) throw new ColleaguesOrganization(theirs);
  }

  // Creates the Organization under exactly the address on the page. A taken
  // name is refused, never replaced by a numbered one.
  async function createOrganization(slug: string, parentDomain: string, name: string, order: { packageSku: string; planId: string }, content: PurchaseContent): Promise<Prepared> {
    let t: Awaited<ReturnType<typeof createTenant>>;
    try {
      t = await createTenantFor(slug, parentDomain, name, order);
    } catch (e: any) {
      const msg = String(e?.message || '');
      if (msg.startsWith('409') && (msg.includes('slug is already taken') || isAlreadyPaid(e))) {
        // The name may be taken by this very purchase, paid in another tab
        // since it was asked for: then billing's answer names that order.
        await refuseWhenOrdered(content);
        // Or by a colleague: then he is shown that Organization.
        await refuseColleaguesName(slug);
      }
      throw e;
    }
    return { id: t.id, slug: t.slug || slug, parent_domain: t.parent_domain, console_host: t.console_host, owner_email_problem: t.owner_email_problem };
  }

  function createTenantFor(slug: string, parentDomain: string, name: string, order: { packageSku: string; planId: string }) {
    return createTenant({
      slug,
      name,
      plan_id: order.planId,
      apps: cart.apps,
      addons: cart.addons,
      // #6971 — the offer package sku rides beside plan_id on every
      // order; `addons` above holds the package's add-on SKUs.
      package_sku: order.packageSku,
      // #4176/#4179 — forward the customer-chosen org-pool parent apex
      // so the tenant-service composes + returns the correct per-Org console
      // host `console.<slug>.<parent_domain>`. WITHOUT this, the server
      // returns no console_host and the redirect falls back to
      // console.<slug>.<marketplace-host-domain>, which nothing serves where
      // the marketplace and the Organizations have different domains.
      parent_domain: parentDomain,
      // TBD-V18-D (follow-up to PR #2038) — thread the
      // customer-chosen configSchema values into the install POST
      // body, keyed by app slug. Tenant-service persists this on
      // store.Tenant.AppConfigs and re-emits it on the
      // tenant.created event so any downstream consumer (Path A
      // Organization-controller-via-Org-CR, Path B
      // gitops-commit-to-tenant-repo, per TBD-V26 #2040) can read
      // the values when materialising the HelmRelease values.
      // Empty record when no app in the cart exposes a
      // configSchema (Ghost / Nextcloud today).
      app_configs: cart.appConfigs || {},
      // #4956 — DEFER the Org launch until billing settles. The tenant
      // service persists the Org shell (so billing can reference its id)
      // but does NOT mint the Organization CR / dispatch the cart apps
      // until /billing/checkout succeeds and calls the internal launch
      // endpoint. This closes the funnel integrity gap where a checkout
      // that 400'd on a bad voucher still left a provisioned Org with no
      // purchased apps. The purchased app stack attaches on settlement
      // (from the persisted cart), so it lands regardless of the re-nav
      // path that previously skipped createTenant's inline dispatch.
      defer_launch: true,
    });
  }

  // The order is paid: the customer watches the progress in the console.
  function openOrganization(tenant: Prepared) {
    setActiveOrg(tenant.id);
    // TBD-V10 #2001: persist the slug so `deriveConsoleURL` can compose
    // `console.<slug>.<sov-fqdn>` instead of bouncing to the operator
    // console at `console.<sov-fqdn>`.
    setActiveOrgSlug(tenant.slug);
    // #4176 — persist the SERVER-AUTHORITATIVE console host (console.<slug>.<chosen
    // pool domain>) so the redirect goes to the Org's selected domain, NOT
    // console.<slug>.<marketplace-host-domain> (= the Sovereign domain → unreachable).
    if (tenant.console_host) setActiveOrgConsoleHost(tenant.console_host);
    clearCart();
    redirectToConsole(tenant.slug);
  }

  // Throws billing's refusal when this customer already ordered this purchase.
  // Asked before every order, and before an Organization is created, so that
  // none is left over. Without an answer nothing is created or ordered: it could
  // be the second one, and a billing that does not know the question does not
  // recognise a repeat either.
  async function refuseWhenOrdered(content: PurchaseContent) {
    try {
      await askWhetherOrdered(content);
    } catch (e: any) {
      const status = e?.status ?? 0;
      throw e instanceof RateLimitError || (status >= 400 && status < 500) ? e : new Error(ATTEMPT_STRINGS.ordersUnread);
    }
  }

  // A repeat that is refused for its content says nothing about the first
  // sending, which may still be on its way. So the question about the key follows
  // at once, and its answer counts.
  // Before a repeat the page asks, as before every order: a billing that does not
  // know the question does not know the key either and would take the money again.
  // "Ordered", for this Organization, is the answer already. Any other refusal of
  // the question leaves only the question about the key, which never pays. Without
  // an answer nothing is sent, and the order stays kept.
  async function sendAgain(attempt: CheckoutAttempt) {
    if (!attempt.asksOnly) {
      const { tenant_id, promo_code, expected_total_baisa, expected_currency, expected_offer_version, ...content } = attempt.purchase;
      try {
        await askWhetherOrdered(content);
      } catch (e: any) {
        if (!refusesRepeat(e) || alreadyOrdered(e)?.tenantId === attempt.tenant.id) throw e;
        return await createCheckout(questionAbout(attempt).purchase, attempt.key);
      }
    }
    try {
      return await createCheckout(attempt.purchase, attempt.key);
    } catch (e: any) {
      if (attempt.asksOnly || !refusesRepeat(e) || alreadyOrdered(e)?.tenantId === attempt.tenant.id) throw e;
      return await createCheckout(questionAbout(attempt).purchase, attempt.key);
    }
  }

  // Send one kept order, the first time or again, and go to its Organization.
  // It stays kept until an answer says what became of it: "paid", "not placed",
  // or a refusal of the first sending that provesNoOrder.
  async function sendAttempt(userId: string, attempt: CheckoutAttempt, repeated: boolean) {
    let billing: Awaited<ReturnType<typeof createCheckout>>;
    try {
      billing = repeated ? await sendAgain(attempt) : await createCheckout(attempt.purchase, attempt.key);
    } catch (e: any) {
      // A customer orders an Organization once: this one is paid for by them.
      const paid = saysAlreadyPaid(e) || (repeated && alreadyOrdered(e)?.tenantId === attempt.tenant.id);
      if (!paid && !(repeated ? saysNotPlaced(e) : provesNoOrder(e))) {
        // As it is stored: a session that ended meanwhile took the code out.
        unanswered = unansweredCheckout(userId) ?? attempt;
        throw e;
      }
      endCheckoutAttempt(userId, attempt.key);
      // Only his own payment spent the code, not the order of a colleague.
      if (saysAlreadyPaid(e) && attempt.purchase.promo_code) localStorage.removeItem('org-pending-voucher');
      // Billing also answers for an Organization that was deleted meanwhile.
      const gone = repeated && await organizationGone(attempt.tenant.id);
      if (paid && !gone) {
        // Billing started its Organization with that order.
        openOrganization(attempt.tenant);
        return;
      }
      unanswered = unansweredCheckout(userId);
      throw gone ? new Error(ATTEMPT_STRINGS.organizationGone) : e;
    }
    // Only billing's own "paid" is the answer. A 200 that does not say so (a
    // proxy's page, an empty body) leaves the order kept.
    if (billing?.paid_by_credit !== true) {
      unanswered = unansweredCheckout(userId) ?? attempt;
      throw new Error('Checkout did not complete. Please try again.');
    }
    endCheckoutAttempt(userId, attempt.key);
    // The stash of the /redeem landing (#116) is spent with the order, so a
    // future signup does not silently carry over somebody else's voucher.
    if (attempt.purchase.promo_code) localStorage.removeItem('org-pending-voucher');

    // Credit-covered: trigger provisioning directly. The order is placed and
    // paid, and billing starts the Organization from it too (order.placed),
    // so a failure here is not the order's: shown as one, it would make the
    // customer press Purchase again and pay a second order. The page says that
    // the payment is kept and what happens next (startDelayed).
    // Not after a repeat: the order may be old, its Organization running, and
    // an app of that order removed since. A new run would wait for it and fail.
    if (!repeated) {
      try {
        await startProvisioning({
          tenant_id: attempt.tenant.id,
          order_id: billing.order_id || ('direct-' + attempt.tenant.id),
          plan_id: attempt.purchase.plan_id,
          apps: attempt.purchase.apps,
          subdomain: attempt.tenant.slug,
        });
      } catch (e) {
        console.warn('checkout: the direct start failed; the placed order starts the Organization', e);
        clearCart();
        checkoutLoading = false;
        startDelayed = attempt.tenant;
        return;
      }
    }
    openOrganization(attempt.tenant);
  }

  // An unreadable list proves nothing.
  async function organizationGone(id: string): Promise<boolean> {
    try {
      return !(await getMyOrgs()).some((o) => o.id === id && o.status !== 'deleted');
    } catch {
      return false;
    }
  }

  // Billing found the same purchase: show the newest one the customer still has.
  // Only when none of their Organizations exists is there no reason to refuse a
  // new one, so then the order goes on by itself. An Organization that is not in
  // his list although billing knows that it exists is such a reason: a second
  // payment needs his press. "asked" is the Organization this order was for, if
  // it had one; "agreed" is the quote he pressed at, which the order that goes on
  // by itself keeps: a new price needs his press too.
  async function showOrdered(earlier: EarlierOrder, agreed: QuoteResponse, asked?: string) {
    const ids = [earlier.tenantId, ...earlier.olderTenantIds];
    let tenant: Tenant | undefined;
    try {
      const living = (await readMyOrgs()).filter((o) => o.status !== 'deleted');
      for (const id of ids) tenant ??= living.find((o) => o.id === id);
    } catch (e: any) {
      provisionError = e.message;
      checkoutLoading = false;
      return;
    }
    checkoutLoading = false;
    if (tenant) {
      ordered = {
        orderId: earlier.orderId,
        tenant: { id: tenant.id, slug: tenant.slug, console_host: tenant.console_host },
        sameOrganization: tenant.id === asked,
      };
    }
    else if (ids.some((id) => earlier.livingTenantIds.includes(id))) {
      ordered = { orderId: earlier.orderId, tenant: null, sameOrganization: false };
    }
    else await handleCheckout(earlier.orderId, agreed);
  }

  async function readMyOrgs() {
    try {
      return (await getMyOrgs()) ?? [];
    } catch {
      throw new Error(ATTEMPT_STRINGS.orgsUnread);
    }
  }

  // Another tab may have sent or finished an order since this page was drawn.
  // Then nothing is sent: the customer first sees what the button now means.
  function changedElsewhere(userId: string): boolean {
    const kept = unansweredCheckout(userId);
    if (kept?.key === unanswered?.key) return false;
    unanswered = kept;
    provisionError = ATTEMPT_STRINGS.settledElsewhere;
    return true;
  }

  // Ask again for the order that has no answer: exactly what was sent, under
  // its own key, whatever the cart and the voucher field say by now.
  async function handleUnanswered() {
    if (!user || !unanswered || checkoutLoading) return;
    provisionError = '';
    if (changedElsewhere(user.id)) return;
    const attempt = unanswered;
    checkoutLoading = true;
    try {
      await sendAttempt(user.id, attempt, true);
      return;
    } catch (e: any) {
      if (unanswered?.key !== attempt.key) {
        provisionError = e?.message === ATTEMPT_STRINGS.organizationGone ? e.message : ATTEMPT_STRINGS.neverPlaced;
        balanceReads += 1;
        offerReads += 1; // it may be what refused the repeat
      } else if (e instanceof RateLimitError) {
        provisionError = e.message;
      } else {
        provisionError = ATTEMPT_STRINGS.stillNoAnswer;
      }
    }
    checkoutLoading = false;
  }

  // Said before the payment: the order could not be finished after it.
  function asksForAddress(org: Prepared): boolean {
    if (!org.owner_email_problem) return false;
    refusedOrder = { id: org.id, problem: org.owner_email_problem };
    checkoutLoading = false;
    return true;
  }

  // An order that was paid before goes on by itself: it is followed, never
  // paid a second time. One that was not is paid with the Purchase button.
  function addressCorrected(org: Tenant) {
    refusedOrder = null;
    if (org.status !== 'pending_payment') openOrganization(org);
  }

  // "besides" is the earlier order of this purchase that this one comes on top of.
  // "agreed" is the quote the customer said yes to: the one on the page at his
  // press. It is read here, before the cart below is priced again.
  async function handleCheckout(besides?: string, agreed = quote) {
    if (!user) return;
    // The second press of a double click arrives before the button is redrawn
    // as disabled: the first one is already ordering.
    if (checkoutLoading) return;
    provisionError = '';
    paidOrganization = null;
    if (changedElsewhere(user.id)) return;
    const offered = ordered; // the panel with "Order one more", if that was pressed
    ordered = null;
    refusedOrder = null;
    const slug = derivedSlug();
    const domain = tld;
    const address = `${slug}.${domain}`;
    // The cart is read again at the moment of ordering (another tab, the back
    // button or a cart stored before the storefront read the offer may have
    // changed it) and is never sent without an offer package.
    const order = cartForOrder(doc);
    cart = order.cart;
    if (!order.ok) {
      provisionError = order.message;
      planNotice = order.message;
      return;
    }
    // The total on the page priced one request; an order for any other cart
    // (another tab changed it after the quote) is not sent. The cart assigned
    // above prices again; the customer reads the new total and presses again.
    const pricedKey = JSON.stringify(quoteRequestFor(order.cart));
    if (!agreed || pricedKey !== quotedKey) {
      provisionError = CART_STRINGS.changed;
      return;
    }
    // Nor is one whose domain was changed since: the page now shows it.
    if (tld !== domain) {
      provisionError = AS.changed;
      return;
    }
    if (purchaseHeld) {
      provisionError = addressProblem ?? '';
      return;
    }
    checkoutLoading = true;
    let tenant: Prepared | null = null;
    let sent: CheckoutAttempt | null = null;
    let askedFor: string | undefined; // the Organization this order is for
    try {
      const content: PurchaseContent = {
        plan_id: order.planId,
        apps: cart.apps,
        addons: cart.addons,
        // #6971 — same sku as the Organization create below, so the order row
        // records the package beside the plan.
        package_sku: order.packageSku,
        // #5104 facet B — the topology must reach billing explicitly; it
        // used to travel only inside the tenant-create app_configs, so the
        // order billed the plan alone while the Org got hot-standby free.
        topology: topologyFor(cart),
        // #6971 — the grow choice, the same fields the quote priced.
        ...overageFieldsFor(cart),
        ...(besides ? { besides_order: besides } : {}),
      };
      // Step 1: Create the tenant (workspace). Re-use a previously created
      // tenant for this cart — but only after verifying it still exists on the
      // backend. Stale localStorage from a wiped DB otherwise silently ships a
      // phantom tenant_id to billing and produces an orphan provision.
      const cartKey = tenantCacheKey(user.id, order.planId, slug, domain);
      // One more order is for another Organization, never the one ordered before.
      if (besides) localStorage.removeItem(cartKey);
      const cachedTenantId = localStorage.getItem(cartKey);
      if (cachedTenantId) {
        // A list that cannot be read says nothing about the Organization:
        // stop here. Creating another one would order it a second time.
        const match = (await readMyOrgs()).find(o => o.id === cachedTenantId && o.status !== 'deleted');
        if (match) {
          if (asksForAddress(match)) return;
          tenant = { id: match.id, slug: match.slug || slug, parent_domain: match.parent_domain, console_host: match.console_host };
        } else {
          localStorage.removeItem(cartKey);
        }
      }
      askedFor = tenant?.id;
      await refuseWhenOrdered(content);
      if (!tenant) {
        tenant = await createOrganization(
          slug,
          domain,
          orgName || user.email.split('@')[0] + "'s Organization",
          order,
          content,
        );
      }
      // Nothing is paid for an address other than the one ordered.
      const other = otherAddress(tenant, slug, domain);
      if (other) {
        localStorage.removeItem(cartKey);
        throw new Error(AS.notAsOrdered(address, other));
      }
      localStorage.setItem(cartKey, tenant.id);
      tenantId = askedFor = tenant.id;
      if (asksForAddress(tenant)) return;

      // Step 2: Billing checkout — billing redeems the voucher into the credit
      // balance and settles the order from credit, or refuses the order and
      // leaves the voucher unredeemed (the catch below says why). Always send
      // the code if the user entered one, as billing stores it when the
      // preview told us.
      const trimmedPromo = voucher?.kind === 'usable' ? voucher.code : promoCode.trim();
      const purchase: CheckoutRequest = {
        ...content, tenant_id: tenant.id, promo_code: trimmedPromo || undefined,
        expected_total_baisa: agreed.amount_baisa, expected_currency: agreed.currency, expected_offer_version: agreed.offer_version,
      };
      // Another tab may have ordered while this one read and created.
      if (changedElsewhere(user.id)) {
        checkoutLoading = false;
        return;
      }
      sent = keepCheckoutAttempt(user.id, purchase, tenant);
      await sendAttempt(user.id, sent, false);
    } catch (e: any) {
      if (e instanceof ColleaguesOrganization) {
        const { id, slug, console_host, status } = e.tenant;
        ordered = {
          orderId: besides,
          tenant: { id, slug, console_host },
          sameOrganization: true,
          unpaid: status === 'pending_payment',
        };
        checkoutLoading = false;
        return;
      }
      const earlier = alreadyOrdered(e);
      if (earlier && earlier.orderId !== besides) {
        await showOrdered(earlier, agreed, askedFor);
        return;
      }
      // The panel of the unanswered order says what happened and what to do.
      const kept = sent !== null && unanswered?.key === sent.key;
      provisionError = kept && !(e instanceof RateLimitError) ? '' : orderRefusal(e, address);
      if (isAlreadyPaid(e)) paidOrganization = tenant;
      if (e instanceof InsufficientCreditError) {
        // What is missing after the voucher that was sent, if one was. The
        // credit on the page was out of date: read it again.
        if (voucher?.kind === 'none') provisionError = voucherNeededMessage(e.missingBaisa, e.currency);
        else if (voucher?.kind === 'usable') provisionError = voucherTooSmallMessage(voucherCredit(voucher, e.currency), e.missingBaisa, e.currency);
        balanceReads += 1;
      } else if (e instanceof VoucherRefusedError) {
        // The preview does not know the customer, so only the order finds a
        // code this customer already used: count it no longer.
        voucher = { kind: 'refused', problem: e.problem };
        voucherError = null;
      }
      const otherCurrency = anotherCreditCurrency(e);
      // The credit on the page was out of date: read it again.
      if (otherCurrency) balanceReads += 1;
      const now = changedTotal(e) ?? otherCurrency?.quote;
      if (now) {
        // Nothing is ordered until the customer presses at the new total.
        if (JSON.stringify(quoteRequestFor(cart)) === pricedKey) {
          quote = now;
          quotedKey = pricedKey;
        }
        namesTotal = true;
        const [from, to] = [agreed, now].map((q) => formatMoney(q.amount_baisa, q.currency));
        const unitWord: Record<string, string> = PACKAGE_STRINGS.grow.unitWord;
        const rates = now.overage_mode === 'grow' ? now.overage_rates ?? [] : [];
        provisionError = creditCurrencyProblem(now, credits, voucher) ?? otherCurrency?.sentence ?? [
          from === to ? CART_STRINGS.offerChanged(to) : CART_STRINGS.totalChanged(from, to),
          ...(rates.length ? [CART_STRINGS.usageRates(rates.map((r) => `${now.currency} ${r.price_month} per ${unitWord[r.key] ?? r.unit}`))] : []),
        ].join(' ');
        ordered = offered;
      }
      checkoutLoading = false;
    }
  }

  // #1010 — Google sign-in removed. Email + PIN only. The `/auth/callback`
  // route is preserved as a passive redirect to /checkout in case any
  // stale Google-issued redirect URI fires.
</script>

<div class="py-4">
  <!-- Wayfinding: back link sits top-left where users instinctively look,
       not bottom-left of the form (issue #721). -->
  <div class="mb-4">
    <a href="/review" class="inline-flex items-center gap-1 text-sm text-[var(--color-text-dim)] hover:text-[var(--color-text)] no-underline">
      <svg class="h-4 w-4" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><polyline points="15 18 9 12 15 6"/></svg>
      Back to Review
    </a>
  </div>
  <div class="mb-8 text-center">
    <h1 class="text-3xl font-bold text-[var(--color-text-strong)]">Checkout</h1>
    <p class="mt-2 text-[var(--color-text-dim)]">
      {#if !user}
        Sign in to complete your order
      {:else}
        Review and launch your Organization
      {/if}
    </p>
  </div>

  <div class="mx-auto max-w-lg">
    <!-- Auth Section -->
    {#if !user}
      <div class="rounded-2xl border border-[var(--color-border)] bg-[var(--color-surface)] p-8">
        <h2 class="mb-6 text-center text-lg font-semibold text-[var(--color-text-strong)]">Sign in to continue</h2>

        <!-- Email + 6-digit PIN — same flow as the Sovereign wizard sign-in
             modal at console.openova.io/sovereign/wizard. (#1010) -->
        {#if authMode === 'login'}
          <form onsubmit={(e) => { e.preventDefault(); handleSendCode(); }}>
            <input
              type="email"
              bind:value={email}
              placeholder="you@company.com"
              required
              class="mb-3 w-full rounded-xl border border-[var(--color-border)] bg-[var(--color-bg)] px-4 py-3 text-sm text-[var(--color-text)] placeholder-[var(--color-text-dimmer)] focus:border-[var(--color-accent)] focus:outline-none"
            />
            <button
              type="submit"
              disabled={authLoading}
              class="flex w-full items-center justify-center rounded-xl bg-[var(--color-accent)] px-4 py-3 text-sm font-semibold text-white transition-colors hover:bg-[var(--color-accent-hover)] disabled:opacity-50"
            >
              {authLoading ? 'Sending...' : 'Send sign-in code'}
            </button>
          </form>
        {:else}
          <form onsubmit={(e) => { e.preventDefault(); handleVerify(); }}>
            <p class="mb-2 text-center text-sm text-[var(--color-text-dim)]">
              A 6-digit code was sent to
            </p>
            <div class="mb-5 flex justify-center">
              <button
                type="button"
                onclick={copyEmail}
                title={emailCopied ? 'Copied' : 'Copy email'}
                class="group inline-flex items-center gap-2 rounded-full border border-[var(--color-border)] bg-[var(--color-bg)] px-3.5 py-1.5 text-sm font-medium text-[var(--color-text)] hover:border-[var(--color-accent)]/60 hover:bg-[var(--color-surface)] transition-colors"
              >
                <span id="checkout-email-pill-text" class="select-all">{email}</span>
                {#if emailCopied}
                  <svg class="h-3.5 w-3.5 text-green-500" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round" stroke-linejoin="round" aria-label="Copied"><polyline points="20 6 9 17 4 12"/></svg>
                {:else}
                  <svg class="h-3.5 w-3.5 text-[var(--color-text-dim)] group-hover:text-[var(--color-accent)] transition-colors" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-label="Copy email"><rect x="9" y="9" width="13" height="13" rx="2" ry="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/></svg>
                {/if}
              </button>
            </div>

            <div class="mb-5">
              <PinInput6
                resetKey={pinResetCounter}
                disabled={authLoading}
                onChange={onPinChange}
                onComplete={onPinComplete}
                testId="checkout-pin"
              />
            </div>

            <button
              type="submit"
              disabled={authLoading || code.length !== 6}
              class="flex w-full items-center justify-center rounded-xl bg-[var(--color-accent)] px-4 py-3 text-sm font-semibold text-white transition-colors hover:bg-[var(--color-accent-hover)] disabled:opacity-50"
            >
              {authLoading ? 'Verifying...' : 'Verify & Continue'}
            </button>
            <p class="mt-3 text-center text-xs text-[var(--color-text-dimmer)]">
              {codeExpiryNotice(codeExpiresInSec)}
            </p>
            <!-- The exit from this screen. Always present, because a code that
                 never arrives looks identical to one that arrived late; when
                 the server says the code is gone we lead with it instead of
                 leaving the customer retyping something that cannot work. -->
            <p class="mt-2 text-center text-xs">
              {#if needsFreshCode(authError)}
                <span class="text-[var(--color-text-dim)]">That code has expired.</span>
              {:else}
                <span class="text-[var(--color-text-dimmer)]">Didn't get it?</span>
              {/if}
              <button
                type="button"
                onclick={requestNewCode}
                data-testid="checkout-request-new-code"
                class="ml-1 font-semibold text-[var(--color-accent)] underline underline-offset-2 hover:text-[var(--color-accent-hover)]"
              >
                Send a new code
              </button>
            </p>
          </form>
        {/if}

        <!-- Empty from the start, as the alert below for a refused order. -->
        <p class={[authError && 'mt-3', 'text-center text-sm text-[var(--color-danger)]']} role="alert" data-testid="checkout-signin-error">{authError}</p>
      </div>

    <!-- Launch Section -->
    {:else}
      <div class="rounded-2xl border border-[var(--color-border)] bg-[var(--color-surface)] p-8">
        <div class="mb-6 flex items-center gap-3 rounded-xl bg-[var(--color-bg)] p-4">
          <div class="flex h-10 w-10 items-center justify-center rounded-full bg-[var(--color-accent)]/20 text-sm font-bold text-[var(--color-accent)]">
            {user.name?.[0]?.toUpperCase() || user.email[0].toUpperCase()}
          </div>
          <div>
            <p class="text-sm font-medium text-[var(--color-text-strong)]">{user.name || user.email}</p>
            <p class="text-xs text-[var(--color-text-dim)]">{user.email}</p>
          </div>
        </div>

        {#if startDelayed}
          <div class="mb-6 rounded-xl border border-[var(--color-border)] bg-[var(--color-bg)] p-4" role="status" data-testid="checkout-start-delayed">
            <h2 tabindex="-1" use:takeFocus class="text-sm font-medium text-[var(--color-text-strong)]">{ATTEMPT_STRINGS.startDelayedTitle}</h2>
            <p class="mt-2 text-sm text-[var(--color-text)]">Organization: <span class="font-medium">{startDelayed.slug}</span></p>
            <p class="mt-2 text-sm text-[var(--color-text)]">{ATTEMPT_STRINGS.startDelayedDetail}</p>
          </div>
        {:else if unanswered}
          <div class="mb-6 rounded-xl border border-[var(--color-border)] bg-[var(--color-bg)] p-4" role="status" data-testid="checkout-unanswered">
            <p class="text-sm font-medium text-[var(--color-text-strong)]">{ATTEMPT_STRINGS.title}</p>
            <p class="mt-2 text-sm text-[var(--color-text)]">Organization: <span class="font-medium">{unanswered.tenant.slug}</span></p>
            <p class="mt-2 text-xs text-[var(--color-text-dim)]">{unanswered.asksOnly ? ATTEMPT_STRINGS.signedOut : ATTEMPT_STRINGS.detail}</p>
          </div>
        {:else}
        {#if ordered}
          <div class="mb-6 rounded-xl border border-[var(--color-border)] bg-[var(--color-bg)] p-4" role="status" data-testid="checkout-ordered">
            <p class="text-sm font-medium text-[var(--color-text-strong)]">{ordered.unpaid ? ATTEMPT_STRINGS.organizationUnpaidTitle : ordered.sameOrganization ? ATTEMPT_STRINGS.organizationOrderedTitle : ATTEMPT_STRINGS.orderedTitle}</p>
            {#if ordered.tenant}
            <p class="mt-2 text-sm text-[var(--color-text)]">Organization: <span class="font-medium">{ordered.tenant.slug}</span></p>
            <p class="mt-2 text-xs text-[var(--color-text-dim)]">{ordered.unpaid ? ATTEMPT_STRINGS.organizationUnpaidDetail : ordered.sameOrganization ? ATTEMPT_STRINGS.organizationOrderedDetail : ATTEMPT_STRINGS.orderedDetail}</p>
            {:else}
            <p class="mt-2 text-xs text-[var(--color-text-dim)]">{ATTEMPT_STRINGS.orderedUnlistedDetail}</p>
            {/if}
          </div>
        {/if}
        <!-- Workspace details — single source of truth for subdomain is AddonsStep.
             We show a compact read-only summary here with a link back to edit, so
             the user never re-enters what they already chose. The address is
             checked again here: it may have been taken since. -->
        {#snippet addressStatus()}
          {#if pool.state === 'loading'}
            <span class="text-[var(--color-text-dim)]">{AS.loading}</span>
          {:else if addressProblem}
            <span class="text-[var(--color-danger)]" data-testid="checkout-address-problem">✗ {addressProblem}</span>
            {#if pool.state === 'error'}
              <button type="button" class="ml-2 cursor-pointer border-0 bg-transparent p-0 text-[var(--color-accent)] underline" onclick={readPool}>{AS.retry}</button>
            {/if}
          {:else if slugCheck.status === 'checking'}
            <span class="text-[var(--color-text-dim)]">Checking availability…</span>
          {:else if slugCheck.status === 'available'}
            <span class="text-[var(--color-success)]">✓ {slugChecked}.{tld} is available</span>
          {:else if slugCheck.status === 'yours'}
            <span class="text-[var(--color-success)]">✓ {slugChecked}.{tld} {AS.yours}</span>
          {:else if slugCheck.status === 'error'}
            <span class="text-[var(--color-danger)]">{AS.checkFailed}</span>
          {/if}
        {/snippet}
        <div class="mb-4 space-y-3">
          <div>
            <label class="text-xs font-medium text-[var(--color-text-dim)]">Organization name</label>
            <input
              bind:value={orgName}
              placeholder="My Company"
              class="mt-1 w-full rounded-lg border border-[var(--color-border)] bg-[var(--color-bg)] px-3 py-2 text-sm text-[var(--color-text)] outline-none focus:border-[var(--color-accent)]"
            />
          </div>
          {#if cart.subdomain}
            <div>
              <div class="flex items-baseline justify-between">
                <label class="text-xs font-medium text-[var(--color-text-dim)]">Subdomain</label>
                <a href="/addons" class="text-xs text-[var(--color-accent)] no-underline hover:underline">Change</a>
              </div>
              <div class="mt-1 rounded-lg border border-[var(--color-border)] bg-[var(--color-bg)] px-3 py-2 font-mono text-sm text-[var(--color-text)]">
                {derivedSlug()}{tld ? `.${tld}` : ''}
              </div>
              <div class="mt-1 text-xs" role="status">{@render addressStatus()}</div>
            </div>
          {:else}
            <!-- Fallback: user landed on checkout without going through add-ons. -->
            <div>
              <label class="text-xs font-medium text-[var(--color-text-dim)]">Subdomain</label>
              <div class="mt-1 flex items-center gap-0">
                <input
                  bind:value={subdomain}
                  oninput={() => { userEditedSubdomain = true; }}
                  placeholder="my-company"
                  class="w-full rounded-l-lg border border-r-0 border-[var(--color-border)] bg-[var(--color-bg)] px-3 py-2 text-sm text-[var(--color-text)] outline-none focus:border-[var(--color-accent)]"
                />
                <span class="rounded-r-lg border border-[var(--color-border)] bg-[var(--color-surface)] px-3 py-2 text-sm text-[var(--color-text-dim)]">{tld ? `.${tld}` : ''}</span>
              </div>
              <div class="mt-1 text-xs" role="status">
                {@render addressStatus()}
                {#if !userEditedSubdomain}
                  <span class="block text-[var(--color-text-dimmer)]">Auto-synced from Organization name — edit to override</span>
                {/if}
              </div>
            </div>
          {/if}
        </div>

        <!-- Order summary -->
        <div class="mb-4 rounded-xl border border-[var(--color-border)] bg-[var(--color-bg)] p-4">
          <div class="mb-2 text-xs font-semibold uppercase tracking-wide text-[var(--color-text-dim)]">Order summary</div>
          <LeftOutNotice {cart} />
          {#if planNotice}
            <p class="mb-2 text-xs text-[var(--color-danger)]" data-testid="checkout-plan-notice" role="status">{planNotice}</p>
          {/if}
          <div class="flex flex-col gap-2 text-sm">
            <div class="flex justify-between">
              <span class="text-[var(--color-text-dim)]">Plan · {selectedPackage?.name || cart.planName || '—'}</span>
              <span class="text-[var(--color-text)]" data-testid="checkout-plan-amount">{quote ? priced(quote.plan_amount_baisa) : QUOTE_STRINGS.pending}</span>
            </div>
            <div class="flex justify-between">
              <span class="text-[var(--color-text-dim)]">Apps ({cart.apps.length})</span>
              <span class="text-[var(--color-text-dim)]">Free</span>
            </div>
            {#if quote}
              {#each quote.lines as line (line.sku)}
                <div class="flex justify-between" data-testid="checkout-package-addon-{line.sku}">
                  <span class="text-[var(--color-text-dim)]">+ {line.name}</span>
                  <span class="text-[var(--color-text)]">{line.redundant ? QUOTE_STRINGS.included : priced(line.amount_baisa)}</span>
                </div>
              {/each}
              {#if quote.topology_amount_baisa > 0}
                <div class="flex justify-between">
                  <span class="text-[var(--color-text-dim)]">+ Active hot-standby (BCP)</span>
                  <span class="text-[var(--color-text)]">{priced(quote.topology_amount_baisa)}</span>
                </div>
              {/if}
            {/if}
            <div class="mt-1 flex justify-between border-t border-dashed border-[var(--color-border)] pt-2 font-semibold">
              <span class="text-[var(--color-text-strong)]">Total (monthly)</span>
              <span class="text-[var(--color-text-strong)]" data-testid="checkout-total">{quote ? priced(quote.amount_baisa) : QUOTE_STRINGS.pending}</span>
            </div>
            {#if quoteError}
              <p class="text-xs text-[var(--color-danger)]" data-testid="checkout-quote-error">{QUOTE_STRINGS.unavailable}</p>
            {/if}
            {#if quote && overage.mode === 'grow'}
              <div class="flex flex-col gap-0.5 rounded-lg border border-dashed border-[var(--color-success)] px-3 py-2 text-xs" data-testid="checkout-overage" data-mode="grow">
                <span class="font-semibold text-[var(--color-text-strong)]">{overage.title}</span>
                <span class="text-[var(--color-text-dim)]">{overage.detail.join(' · ')}</span>
              </div>
            {:else if quote?.overage_mode}
              <p class="text-xs text-[var(--color-text-dim)]" data-testid="checkout-overage" data-mode="capped">{overage.title}</p>
            {/if}
            {#if creditBaisa < 0}
              <div class="flex justify-between text-[var(--color-danger)]">
                <span>Balance owed</span>
                <span>{formatMoney(-creditBaisa, currency)}</span>
              </div>
            {/if}
            {#if creditBaisa > 0}
              <div class="flex justify-between text-[var(--color-success)]">
                <span>Credit available</span>
                <span>{formatMoney(-creditBaisa, currency)}</span>
              </div>
              <div class="flex justify-between border-t border-dashed border-[var(--color-border)] pt-2 text-sm font-semibold">
                <span class="text-[var(--color-text-strong)]">{problem && !creditCovers ? 'Still missing' : 'Due now'}</span>
                <span class="text-[var(--color-text-strong)]">
                  {priced(Math.max(0, totalCost - creditBaisa))}
                </span>
              </div>
              {#if creditCovers}
                <p class="text-xs text-[var(--color-success)]">✓ Credit covers this order — no card charge needed.</p>
              {/if}
            {/if}
            {#each otherCredits as [kept, amount] (kept)}
              <div class="flex justify-between text-[var(--color-text-dim)]" data-testid="checkout-other-credit">
                <span>Credit in {kept}, not for this offer</span>
                <span>{formatMoney(amount, kept)}</span>
              </div>
            {/each}
            {#if creditError}
              <p class="text-xs text-[var(--color-danger)]">
                {balanceError ? "Couldn't load your credit balance" : "Couldn't check this voucher"} ({creditError}), so it is not counted above. It is checked again when you place the order.
              </p>
            {/if}
          </div>
        </div>

        <!-- How the order is paid: from credit — the balance plus this voucher,
             the only payment billing takes. Stays visible on a fully-covered
             order so a mistyped code can still be corrected or cleared. -->
        {#if !(unpayable && grows) && (totalCost > 0 || problem)}
          <div class="mb-6">
            <div class="mt-4 rounded-xl border border-dashed border-[var(--color-border)] bg-[var(--color-bg)] p-3">
              <label class="flex items-center gap-2 text-xs font-medium text-[var(--color-text-dim)]">
                <svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="1.5">
                  <path stroke-linecap="round" stroke-linejoin="round" d="M9 12h6m2 5H7a2 2 0 01-2-2V5a2 2 0 012-2h5.586a1 1 0 01.707.293l5.414 5.414a1 1 0 01.293.707V19a2 2 0 01-2 2z"/>
                </svg>
                Voucher or promo code {#if !problem}<span class="opacity-60">(optional)</span>{/if}
              </label>
              <div class="mt-2 flex gap-2">
                <input
                  bind:value={promoCode}
                  disabled={checkoutLoading}
                  placeholder="e.g. OPENOVA-DEV-2026"
                  class="flex-1 rounded-lg border border-[var(--color-border)] bg-[var(--color-bg)] px-3 py-2 text-sm text-[var(--color-text)] outline-none focus:border-[var(--color-accent)]"
                />
              </div>
              <p class="mt-1 text-[11px] text-[var(--color-text-dimmer)]">Orders are paid from your credit: your balance plus one voucher.</p>
              {#if problem}
                <p class="mt-2 text-xs text-[var(--color-danger)]" role="status" data-testid="checkout-voucher-needed">{problem}</p>
              {/if}
            </div>
          </div>
        {/if}

        {/if}

        <!-- The one place of a refusal. It stands here empty from the start and
             only its text changes: a screen reader announces a change inside an
             alert it knows, not surely an alert that arrives with its text. -->
        <p class={[refusal && 'mb-4', 'text-center text-sm text-[var(--color-danger)]']} role="alert" data-testid="checkout-error">{refusal}</p>
        {#if paidOrganization}
          {@const paid = paidOrganization}
          <div class="mb-4 text-center text-sm text-[var(--color-text)]" role="status" data-testid="checkout-paid-next">
            <p>{AS.paidNext}</p>
            <button
              type="button"
              onclick={() => openOrganization(paid)}
              class="mt-2 rounded-lg border border-[var(--color-accent)] px-4 py-2 font-semibold text-[var(--color-accent)]"
            >{AS.openPaid}</button>
          </div>
        {/if}

        {#if startDelayed}
        <button
          type="button"
          onclick={() => startDelayed && openOrganization(startDelayed)}
          class="flex w-full items-center justify-center gap-2 rounded-xl bg-[var(--color-accent)] px-6 py-3.5 text-sm font-semibold text-white transition-colors hover:bg-[var(--color-accent-hover)]"
        >
          {ATTEMPT_STRINGS.openOrdered}
        </button>
        {:else if refusedOrder}
          <div class="mb-4">
            <CorrectAddress orgId={refusedOrder.id} problem={refusedOrder.problem} onCorrected={addressCorrected} />
          </div>
        {:else if unanswered}
        <button
          onclick={handleUnanswered}
          disabled={checkoutLoading}
          class="flex w-full items-center justify-center gap-2 rounded-xl bg-[var(--color-accent)] px-6 py-3.5 text-sm font-semibold text-white transition-colors hover:bg-[var(--color-accent-hover)] disabled:cursor-not-allowed disabled:opacity-50"
        >
          {checkoutLoading ? 'Processing…' : ATTEMPT_STRINGS.button}
        </button>
        {:else if ordered}
        {#if ordered.tenant && !ordered.unpaid}
        <button
          onclick={() => ordered?.tenant && openOrganization(ordered.tenant)}
          class="flex w-full items-center justify-center gap-2 rounded-xl bg-[var(--color-accent)] px-6 py-3.5 text-sm font-semibold text-white transition-colors hover:bg-[var(--color-accent-hover)]"
        >
          {ATTEMPT_STRINGS.openOrdered}
        </button>
        {/if}
        {#if !unpayable}
        <button
          onclick={() => handleCheckout(ordered?.orderId)}
          disabled={!quote || creditReading || problem !== null || pool.state === 'loading' || addressProblem !== null}
          class="mt-3 flex w-full items-center justify-center gap-2 rounded-xl border border-[var(--color-border)] px-6 py-3.5 text-sm font-semibold text-[var(--color-text)] transition-colors hover:bg-[var(--color-bg)] disabled:cursor-not-allowed disabled:opacity-50"
        >
          {ATTEMPT_STRINGS.orderOneMore} · {priced(totalCost)}
        </button>
        {/if}
        {:else if !unpayable}
        <button
          onclick={() => handleCheckout()}
          disabled={checkoutLoading || !cart.packageSku || cart.apps.length === 0 || !quote || creditReading || problem !== null || pool.state === 'loading' || purchaseHeld}
          class="flex w-full items-center justify-center gap-2 rounded-xl bg-[var(--color-accent)] px-6 py-3.5 text-sm font-semibold text-white transition-colors hover:bg-[var(--color-accent-hover)] disabled:cursor-not-allowed disabled:opacity-50"
        >
          {#if checkoutLoading}
            <div class="h-4 w-4 animate-spin rounded-full border-2 border-white border-t-transparent"></div>
            Processing…
          {:else if !quote}
            {QUOTE_STRINGS.pricing}
          {:else if creditReading}
            Checking your credit…
          {:else if totalCost === 0 || creditCovers}
            Launch my Organization{namesTotal ? ` · ${priced(totalCost)}` : ''}
            <svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2">
              <path stroke-linecap="round" stroke-linejoin="round" d="M13 7l5 5m0 0l-5 5m5-5H6"/>
            </svg>
          {:else}
            <svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2">
              <path stroke-linecap="round" stroke-linejoin="round" d="M5 13l4 4L19 7"/>
            </svg>
            Purchase · {priced(totalCost)}
          {/if}
        </button>
        <p class="mt-3 text-center text-[11px] text-[var(--color-text-dimmer)]">
          Once your credit covers the order, your Organization is created automatically.
        </p>
        {/if}
      </div>
    {/if}
  </div>

  <!-- Bottom-left "Back to Review" removed (issue #721) — moved to top-left
       above the Checkout heading where wayfinding belongs. -->
</div>
