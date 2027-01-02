<script lang="ts">
  // #4273 — provisioning interstitial.
  //
  // The funnel used to HARD-REDIRECT to the per-Org console host
  // (`console.<slug>.<sov-fqdn>/auth/org-handover?token=…`) the instant
  // checkout succeeded. But that host's DNS A-record (#4236), TLS cert
  // (#4241/#4242) and `cilium-gateway-console` HTTPRoute are provisioned
  // ASYNCHRONOUSLY by the organization-controller AFTER the Org CR is created
  // — they land over seconds-to-minutes. The customer's FIRST click therefore
  // hit ERR_NAME_NOT_RESOLVED (NXDOMAIN), which the browser negative-caches
  // for the 300s pool-zone SOA minimum: a dead-end "This site can't be
  // reached".
  //
  // This page is served from the marketplace origin (`marketplace.<sov>`),
  // which ALWAYS resolves. It shows a branded "Setting up your console…"
  // state, polls the per-Org console readiness, and only then forwards to the
  // existing secure `/auth/org-handover` endpoint. The handover token is
  // carried THROUGH unchanged and handed to the server at the end of the
  // wait, preserving the #4182/#4186 contract (token → HttpOnly cookie
  // server-side; never logged; refresh token never in a URL).
  //
  // BSS-610, SOV-659: the wait has no end of its own. The page used to stop
  // asking after five minutes, while the console answered 6 to 8 minutes after
  // the order (its certificate comes last), and offered "Open console anyway":
  // the customer who took it met a connection error seconds before the
  // certificate stood. The page now asks until the console answers over https
  // with a valid certificate, which is exactly what `ready:true` means (see
  // console_ready.go), and forwards by itself. Only a failed provision ends
  // the wait.
  //
  // What the customer can do in each state:
  //   waiting            nothing to click: the console is not there yet.
  //   waiting for longer than was ever measured: a link to the console's
  //                      sign-in in a NEW tab, with what to do if it does not
  //                      open. The probe runs in the cluster and can miss a
  //                      console that a browser reaches, so the page must not
  //                      be the only way in. The link carries no token (the
  //                      host has not answered yet) and this page goes on
  //                      asking behind it.
  //   forwarding         nothing: it happens by itself.
  //   failed             "Check again" alone. The order is paid, and only
  //                      support can start its setup again: the button reads the
  //                      status anew and goes on waiting once that has happened.
  //                      No way back to checkout, where a second order under
  //                      another address would be paid a second time.
  //   address            the form that corrects the address of the order.
  //   left out           an application of the order was not installed: the page
  //                      does not leave by itself before the customer has read
  //                      that, "Open your console" does.
  //   paid back          "Order again": the money is back, so a new order pays
  //                      nothing twice.
  //   no console address "Back to checkout".
  //
  // #5205 — the readiness probe used to `fetch(console.<slug>.<sov>/healthz,
  // {mode:'no-cors'})` DIRECTLY from the browser. A no-cors cross-origin
  // fetch always returns an OPAQUE Response — its status is unreadable by
  // design — so the only signal available was "did the fetch promise resolve
  // at all", which a live hw270 funnel walk proved unreliable: a real signup
  // had the backend (Org+cert+DNS+WordPress) Ready in ~35s, but the opaque
  // probe never observed success and the interstitial rode out the full
  // 5-minute timeout, stranding the customer on a manual "Open console
  // anyway" click even though a direct curl/browser-nav to the same host
  // returned 200 within seconds. The fix routes the probe through the
  // marketplace's OWN same-origin `/api/provisioning/console-ready` endpoint
  // (core/services/provisioning/handlers/console_ready.go) — a plain,
  // fully-readable JSON `{ready: boolean}` computed by a server-side GET
  // /healthz against the per-Org host, with no browser CORS/opaque-response
  // restriction in the way at all.

  import { ACTIVE_CONSOLE_HOST_KEY, API_BASE } from '../lib/config';
  import { RequestError, correctedLaunchRun, getOrg, getPaidBack, getProvisionByTenant, ownerEmailCorrected, refreshSession } from '../lib/api';
  import { handoverToken } from '../lib/handoverToken';
  import { latest, openOrgStream } from '../lib/orgStream';
  import ProvisioningTimeline from './ProvisioningTimeline.svelte';
  import CorrectAddress from './CorrectAddress.svelte';
  import LaunchSignIn from './LaunchSignIn.svelte';
  import { formatMoney } from '../lib/currency';
  import type { PaidBack, ProvisionStep, Tenant } from '../lib/api';

  // 'address': the order waits for another address of its owner.
  // 'ready': the console answers, and an application was left out.
  type Phase = 'provisioning' | 'ready' | 'forwarding' | 'error' | 'failed' | 'address';
  let phase = $state<Phase>('provisioning');
  let elapsedMs = $state(0);

  // #3860 / UAT row 86 — live provisioning-stage timeline.
  //
  // While this interstitial waits for the per-Org console HOST to become
  // reachable (the console-ready probe below), it ALSO reads the provisioning
  // service for the backend workflow's per-stage status and renders it, so the
  // customer watches named stages advance (Creating Organization → Committing
  // manifests → Provisioning vCluster → Deploying <app> → TLS → Health)
  // instead of a bare, indefinite spinner. Host-readiness stays the forward
  // trigger (the host's async DNS/TLS/HTTPRoute can still be landing after the
  // workflow itself completes — #4273/#5205); the timeline is the honest
  // progress surface during that wait. A TERMINAL backend failure ends the
  // wait and shows WHICH stage failed.
  let stages = $state<ProvisionStep[]>([]);
  let provisionStatus = $state<string>('');
  // The status the last read of the launch was refused with (401, 403), or 0:
  // the page is not following the launch, says so and offers the sign-in.
  let refused = $state(0);
  // The refusal is one of the renewal only, for a moment: the storefront still
  // holds its session, and the page reads again by itself after RENEW_WAIT_MS.
  let renewing = $state(false);
  const RENEW_WAIT_MS = 30_000;
  let renewTimer: ReturnType<typeof setTimeout> | null = null;
  // CTL-710 — the status is read again when the state stream of the
  // Organization says that the Organization, an Application, a HelmRelease or
  // a pod of it changed, not every 2 seconds (lib/orgStream.ts).
  const STREAM_KINDS = ['organization', 'application', 'helmrelease', 'pod'];
  let closeStream: (() => void) | null = null;
  let orgId: string | null = null;
  let addressProblem = $state('');

  // What billing says about an order that was paid back; null while it says nothing.
  let paidBack = $state<PaidBack | null>(null);

  const leftOut = $derived(stages.filter((s) => s.left_out));
  const failedStage = $derived(stages.find((s) => s.status === 'failed' && !s.left_out) ?? null);

  // The provisioning workflow does not wait for the console's certificate, so
  // all its stages can be done while the console does not answer yet. This last
  // stage is the page's own: it says what the customer still waits for, and it
  // is completed only when the readiness probe has seen the console answer.
  const shownStages = $derived.by<ProvisionStep[]>(() => {
    if (stages.length === 0) return stages;
    const backendDone = provisionStatus === 'completed' || stages.every((s) => s.status === 'completed' || s.left_out);
    const status = phase === 'forwarding' || phase === 'ready' ? 'completed' : backendDone ? 'running' : 'pending';
    return [...stages, { name: "Securing your console's address", status }];
  });

  // Polling schedule: fast at first, then backs off to one probe per
  // MAX_INTERVAL_MS, and goes on until the console answers.
  const MIN_INTERVAL_MS = 1500;
  const MAX_INTERVAL_MS = 8000;
  // The upper end of what was measured from the order to the console's answer:
  // 6 to 8 minutes (BSS-610), taken before SOV-659 shortened the wait for the
  // certificate. Past it the page says that it takes longer. The number is not
  // told to the customer: nobody has measured the time since.
  const EXPECTED_MS = 8 * 60 * 1000;
  // Per-probe network timeout so a hung TLS handshake / slow DNS doesn't stall
  // the whole schedule.
  const PROBE_TIMEOUT_MS = 5000;

  let startedAt = 0;
  let pollTimer: ReturnType<typeof setTimeout> | null = null;
  let tickTimer: ReturnType<typeof setInterval> | null = null;
  let cancelled = false;
  // The wait is over: the provision failed, or the page forwards. Kept as a
  // PLAIN (non-reactive) let — NOT $state — deliberately: the poll guards below run synchronously inside start(),
  // which the mount $effect invokes. Reading a $state (e.g. `phase`) there
  // would make the effect re-subscribe and re-run whenever that state changed,
  // resetting the whole interstitial in a loop. `terminated` mirrors
  // `cancelled` (also plain) so the guards never re-trigger the effect.
  let terminated = false;
  // Plain for the same reason: the browser is on its way to the console.
  let forwarded = false;

  interface LaunchParams {
    host: string;   // full origin, e.g. https://console.abc.omani.trade
    token: string;  // session JWT for /auth/org-handover
    next: string;   // post-handover path, default /jobs
  }

  // Parse + VALIDATE the query params. Security: the interstitial only ever
  // forwards to a `console.*` host on the SAME registrable apex as the
  // marketplace origin — this is a per-Org Sovereign console, never an
  // arbitrary attacker-supplied URL (guards open-redirect / token-leak).
  function parseParams(): LaunchParams | null {
    if (typeof window === 'undefined') return null;
    const qs = new URLSearchParams(window.location.search);
    const rawHost = (qs.get('host') || '').trim();
    const token = (qs.get('token') || '').trim();
    let next = (qs.get('next') || '/jobs').trim();
    if (!rawHost || !token) return null;
    // next must be a same-origin path on the console (no scheme / host).
    if (!next.startsWith('/') || next.startsWith('//')) next = '/jobs';
    let target: URL;
    try {
      target = new URL(rawHost);
    } catch {
      return null;
    }
    if (target.protocol !== 'https:') return null;
    const targetHost = target.hostname.toLowerCase();
    // The marketplace runs at `marketplace.<sov-fqdn>`; per-Org consoles live
    // at `console.<slug>.<pool-apex>`. Both share the Sovereign's registrable
    // apex but the POOL apex can differ from the Sovereign apex (e.g.
    // marketplace.omantel.biz → console.abc.omani.trade). So we cannot pin to
    // the marketplace's own apex; instead we require the canonical
    // `console.` left-most label, which the funnel always composes. Reject
    // anything that is not a `console.*` host.
    if (!(targetHost === 'console' || targetHost.startsWith('console.'))) return null;
    return { host: target.origin, token, next };
  }

  let params = $state<LaunchParams | null>(null);

  // Resolve the Org id (tenant_id) to poll provisioning status for. Prefer the
  // `tenant` query param the funnel threads through consoleLaunchHref /
  // Layout's inline launch; fall back to the id setActiveOrg persisted in
  // localStorage before this redirect. Absent → no timeline (the interstitial
  // degrades to spinner + host-readiness wait, never worse than before).
  function resolveOrgId(): string | null {
    if (typeof window === 'undefined') return null;
    const fromQuery = (new URLSearchParams(window.location.search).get('tenant') || '').trim();
    if (fromQuery) return fromQuery;
    try {
      const stored = (localStorage.getItem('org-active-org') || '').trim();
      return stored || null;
    } catch {
      return null;
    }
  }

  // Probe the per-Org console's readiness via the marketplace's OWN
  // same-origin proxy (#5205). Unlike the retired cross-origin
  // `fetch(console.<slug>/healthz, {mode:'no-cors'})` — whose opaque Response
  // gave the browser no readable status at all — this is a plain same-origin
  // fetch to `${API_BASE}/provisioning/console-ready`, so `res.ok` and the
  // JSON body are both fully readable. The provisioning-service handler does
  // the actual cross-host GET /healthz server-side and reports back a REAL
  // `{ready: boolean}`. ANY failure (this request's own network error, a
  // non-OK response, or an upstream ready:false) is treated as "still
  // provisioning" and swallowed — we keep polling until ready,
  // preserving the original probe's tolerant contract.
  async function probeReady(host: string): Promise<boolean> {
    const ctrl = new AbortController();
    const t = setTimeout(() => ctrl.abort(), PROBE_TIMEOUT_MS);
    try {
      const res = await fetch(
        `${API_BASE}/provisioning/console-ready?host=${encodeURIComponent(host)}`,
        { method: 'GET', cache: 'no-store', signal: ctrl.signal },
      );
      if (!res.ok) return false;
      const data = (await res.json().catch(() => null)) as { ready?: boolean } | null;
      return data?.ready === true;
    } catch {
      return false;
    } finally {
      clearTimeout(t);
    }
  }

  // Read the provisioning service for the backend workflow's per-stage status
  // (#3860): on the ready frame of the state stream of the Organization (or
  // its failing first), on each change it reports (CTL-710), and every 60
  // seconds while it is not connected. Each read is numbered (latest): a late
  // answer never overwrites a newer one. Tolerant like probeReady: a 404 (the
  // provision row not created yet) or any network/parse error is swallowed —
  // we keep the last-known stages and read again on the next change. Contract
  // (store.Provision):
  //   status ∈ pending | provisioning | completed | failed
  //   steps[].status ∈ pending | running | completed | failed
  // A terminal `failed` stops the wait and surfaces which stage broke;
  // `completed` does NOT forward here — the console host's DNS/TLS/HTTPRoute
  // can still be landing, so forwarding stays gated on the readiness probe.
  //
  // The record is for members of the Organization. The storefront's own session
  // is renewed by the shared client when it ends during a long launch; without
  // one the read carries the token this page was handed, which nothing renews:
  // a refused read shows LaunchSignIn until a read is answered again.
  //
  // An order sent again with a corrected address is a new launch, whose record
  // carries the mark of it (`launch_run`). Until that record is there, the read
  // gives the one of an earlier launch: usually failed, and never this one's end.
  let correctedRun = '';
  const statusRead = latest();
  let reading: Promise<void> = Promise.resolve(); // the newest read
  function readStatus(id: string, p: LaunchParams) {
    reading = readStatusOnce(id, p);
  }

  // Reads the status and waits for the answer. A change reported meanwhile
  // starts a newer read, which drops this one's answer: then that one counts.
  async function statusNow(id: string, p: LaunchParams) {
    readStatus(id, p);
    for (let seen: Promise<void> | null = null; seen !== reading;) {
      seen = reading;
      await seen;
    }
  }

  async function readStatusOnce(id: string, p: LaunchParams) {
    if (cancelled || terminated) return;
    if (renewTimer) { clearTimeout(renewTimer); renewTimer = null; }
    const current = statusRead();
    try {
      let data: { status?: string; steps?: ProvisionStep[]; launch_run?: string } | null = null;
      data = storedToken()
        ? await getProvisionByTenant(encodeURIComponent(id))
        : await readWithHandedToken(`/provisioning/tenant/${encodeURIComponent(id)}`, p);
      if (data) {
        if (!current() || cancelled || terminated) return;
        refused = 0;
        renewing = false;
        if ((data.launch_run ?? '') < (correctedRun || correctedLaunchRun(id))) return;
        if (Array.isArray(data.steps)) stages = data.steps;
        if (typeof data.status === 'string') provisionStatus = data.status;
        if (data.status === 'failed') {
          terminated = true;
          phase = 'failed';
          cleanup();
          void checkAddress(id);
          void checkPaidBack(id, p);
          return;
        }
      }
    } catch (e) {
      // Keep the last-known stages and read again on the next change.
      const status = e instanceof RequestError ? e.status : 0;
      // The record may be gone with the Organization, and the order paid back.
      if (current() && (status === 403 || status === 404)) void checkPaidBack(id, p);
      if (!current() || cancelled || terminated || (status !== 401 && status !== 403)) return;
      refused = status;
      renewing = status === 401 && storedToken() !== '' && stored('org-refresh-token') !== '';
      if (renewing) {
        renewTimer = setTimeout(() => { readStatus(id, p); }, RENEW_WAIT_MS);
      }
    }
  }

  async function readWithHandedToken(path: string, p: LaunchParams) {
    const res = await fetch(`${API_BASE}${path}`,
      { method: 'GET', cache: 'no-store', headers: { Authorization: `Bearer ${p.token}` } });
    if (!res.ok) throw new RequestError('', res.status, '');
    return res.json().catch(() => null);
  }

  // Asks billing whether the order was paid back, which ends the wait. No
  // answer, or one of a billing that does not know the question, changes nothing.
  const paidBackRead = latest();
  async function checkPaidBack(id: string, p: LaunchParams) {
    const current = paidBackRead();
    const path = encodeURIComponent(id);
    const back: PaidBack | null = await (storedToken()
      ? getPaidBack(path)
      : readWithHandedToken(`/billing/tenants/${path}/paid-back`, p)).catch(() => null);
    if (cancelled || forwarded || !current() || phase === 'address' || !back?.order_id) return;
    terminated = true;
    paidBack = back;
    refused = 0;
    phase = 'failed';
    cleanup();
  }

  // A value the storefront holds, or '' (none, or the storage is blocked).
  function stored(key: string): string {
    try {
      return (localStorage.getItem(key) || '').trim();
    } catch {
      return '';
    }
  }
  const storedToken = () => stored('org-token');

  // Signed in again, here or in another tab: follow the launch at once.
  function resume() {
    if (!refused || !params || phase !== 'provisioning') return;
    follow(params);
    if (orgId) void checkAddress(orgId);
  }

  // Another tab signed in: a session where there was none. A mere renewal is
  // left to the next read; it must not make two pages wake each other in turn.
  function onStorage(e: StorageEvent) {
    if (e.key === 'org-token' && !e.oldValue && e.newValue) resume();
  }

  // Asks whether the order waits for another address of its owner, which no
  // waiting and no retry would finish. The stored order knows it from the
  // start, so it is read once at the start, and once more where the wait ends
  // without a console, in case the first read failed. An answer that cannot be
  // read changes nothing.
  const addressRead = latest();
  async function checkAddress(id: string) {
    const current = addressRead();
    const org = await getOrg(id).catch(() => null);
    if (cancelled || forwarded || !current() || !org?.owner_email_problem) return;
    terminated = true;
    addressProblem = org.owner_email_problem;
    phase = 'address';
    cleanup();
  }

  // The stream's token: the session the storefront holds, else the one this
  // page was handed for the console handover (the same session token).
  function streamToken(p: LaunchParams): string | null {
    return storedToken() || p.token || null;
  }

  // Whether this is the console the server named for the active Organization
  // (setActiveOrgConsoleHost). The storefront's own session goes to no other
  // address: the host of this page comes from its link.
  function isNamedConsole(p: LaunchParams): boolean {
    const named = stored(ACTIVE_CONSOLE_HOST_KEY).toLowerCase();
    return named !== '' && p.host === `https://${named}`;
  }

  async function forward(p: LaunchParams) {
    // A probe or a status read still under way must not start the wait again.
    terminated = true;
    phase = 'forwarding';
    forwarded = true;
    cleanup();
    // After a correction the session names the old address, which is not in the
    // Organization: the console's own sign-in proves the new one.
    if (orgId && ownerEmailCorrected(orgId)) {
      window.location.replace(`${p.host}/login`);
      return;
    }
    const own = isNamedConsole(p);
    const token = await handoverToken(
      p.token,
      () => (own ? localStorage.getItem('org-token') : null),
      () => (own ? renewSession() : Promise.resolve()),
    )
      .catch(() => null);
    if (cancelled) return;
    if (!token) {
      // The handed token ended during the wait and there is no session to hand
      // on in its place: an expired token would only meet a refusal, so the
      // console asks for a sign-in.
      window.location.replace(`${p.host}/login`);
      return;
    }
    // Hand the token to the secure server-side handoff. catalyst-api validates
    // it, mints the HttpOnly catalyst_session cookie, and 302s to `next`.
    // consoleHandoffHref is built from the SAME validated host (slug derivation
    // is bypassed by passing the host through the already-validated origin).
    const url = `${p.host}/auth/org-handover?token=${encodeURIComponent(token)}`;
    window.location.replace(url);
  }

  // The renewal, bounded so that a request that hangs does not hold the forward.
  function renewSession(): Promise<void> {
    return new Promise((done) => {
      const t = setTimeout(done, PROBE_TIMEOUT_MS);
      void refreshSession().finally(() => { clearTimeout(t); done(); });
    });
  }

  async function pollOnce(p: LaunchParams) {
    if (cancelled || terminated) return;
    const ready = await probeReady(p.host);
    // A terminal provisioning failure (surfaced by readStatus) wins over a
    // late host-ready — never forward into a dead provision.
    if (cancelled || terminated) return;
    if (ready) {
      // The last word on the steps, if it comes soon: once the page has left,
      // nobody reads what was left out.
      if (orgId) {
        let timer: ReturnType<typeof setTimeout> | undefined;
        await Promise.race([statusNow(orgId, p), new Promise((done) => { timer = setTimeout(done, PROBE_TIMEOUT_MS); })]);
        clearTimeout(timer);
        if (cancelled || terminated) return;
      }
      if (leftOut.length > 0) {
        terminated = true;
        phase = 'ready';
        cleanup();
        return;
      }
      void forward(p);
      return;
    }
    // Linear-ish backoff toward MAX_INTERVAL_MS as elapsed time grows.
    const frac = Math.min(1, (Date.now() - startedAt) / 60_000);
    const interval = Math.round(MIN_INTERVAL_MS + frac * (MAX_INTERVAL_MS - MIN_INTERVAL_MS));
    pollTimer = setTimeout(() => pollOnce(p), interval);
  }

  function cleanup() {
    if (pollTimer) { clearTimeout(pollTimer); pollTimer = null; }
    if (tickTimer) { clearInterval(tickTimer); tickTimer = null; }
    if (renewTimer) { clearTimeout(renewTimer); renewTimer = null; }
    if (closeStream) { closeStream(); closeStream = null; }
  }

  function start() {
    const p = parseParams();
    params = p;
    if (!p) { phase = 'error'; return; }
    cancelled = false;
    terminated = false;
    forwarded = false;
    phase = 'provisioning';
    startedAt = Date.now();
    elapsedMs = 0;
    stages = [];
    provisionStatus = '';
    paidBack = null;
    orgId = resolveOrgId();
    tickTimer = setInterval(() => { elapsedMs = Date.now() - startedAt; }, 1000);
    pollOnce(p);
    // Read the provisioning-stage timeline in parallel with the host-readiness
    // probe, and again on each change of the Organization. Only when we know
    // which Org to read.
    follow(p);
    if (orgId) void checkAddress(orgId);
  }

  function follow(p: LaunchParams) {
    closeStream?.();
    closeStream = null;
    if (!orgId) return;
    const id = orgId;
    closeStream = openOrgStream({
      apiBase: API_BASE,
      orgId: id,
      kinds: STREAM_KINDS,
      token: () => streamToken(p),
      onChange: () => { readStatus(id, p); },
    });
  }

  function retry() {
    cleanup();
    start();
  }

  function followCorrected(org: Tenant) {
    correctedRun = org.launch_run ?? '';
    retry();
  }

  $effect(() => {
    start();
    window.addEventListener('storage', onStorage);
    return () => {
      cancelled = true;
      cleanup();
      window.removeEventListener('storage', onStorage);
    };
  });

  const elapsedLabel = $derived.by(() => {
    const s = Math.floor(elapsedMs / 1000);
    if (s < 60) return `${s}s`;
    return `${Math.floor(s / 60)}m ${s % 60}s`;
  });

  const takesLonger = $derived(phase === 'provisioning' && elapsedMs > EXPECTED_MS);
  const failure = $derived(failedStage
    ? `Something went wrong at the ${failedStage.name} stage.`
    : 'Something went wrong while setting up your Organization.');

  const PAID_BACK_TITLE = 'Your order was paid back';
  const paidBackLines = $derived.by(() => {
    if (!paidBack) return [];
    const why = `Reason: ${paidBack.reason.replace(/([^.!?])$/, '$1.')}`;
    if (!paidBack.paid_at) return ['The payment of your order is on its way back to your credit.', why];
    const when = new Date(paidBack.paid_at).toLocaleString('en-GB', { dateStyle: 'long', timeStyle: 'short' });
    const lines = [`${formatMoney(paidBack.amount_micro_omr / 1000, paidBack.currency)} went back to your credit on ${when}.`, why];
    if (paidBack.voucher_code) lines.push(`The voucher ${paidBack.voucher_code} took its own credit back: you can use it again.`);
    return lines;
  });

  // What a screen reader is told when the page changes by itself. The region
  // that holds it stands in the page from the start: a region that arrives
  // together with its text is not read by every screen reader.
  const announcement = $derived.by(() => {
    if (phase === 'forwarding') return 'Opening your console…';
    if (phase === 'address') return 'Your order needs another address.';
    if (paidBack) return [PAID_BACK_TITLE, ...paidBackLines].join(' ');
    if (phase === 'failed') return `Provisioning didn't finish. ${failure}`;
    const waits = stages.filter((s) => (s.status === 'running' || s.left_out) && s.message).map((s) => s.message);
    if (phase === 'ready') waits.push('Your console is ready.');
    if (takesLonger) waits.push('This is taking longer than usual. You can now open your console yourself.');
    return [...new Set(waits)].join(' ');
  });
</script>

<div class="mx-auto max-w-lg py-12">
  <p class="sr-only" role="status" data-testid="launching-announcement">{announcement}</p>
  <div class="rounded-2xl border border-[var(--color-border)] bg-[var(--color-surface)] p-8 text-center">
    {#if phase === 'provisioning' || phase === 'forwarding'}
      <!-- Bare spinner only until the first stage payload lands; once we have
           named stages the timeline (with its own per-stage running spinner)
           is the progress surface. -->
      {#if stages.length === 0}
        <div class="mx-auto mb-5 h-14 w-14 animate-spin rounded-full border-4 border-[var(--color-accent)] border-t-transparent"></div>
      {/if}
      <h1 class="text-xl font-bold text-[var(--color-text-strong)]">
        {phase === 'forwarding' ? 'Opening your console…' : 'Setting up your console…'}
      </h1>
      <p class="mt-2 text-sm text-[var(--color-text-dim)]">
        This usually takes several minutes. You don't need to do anything: keep
        this page open and your console opens by itself as soon as it's ready.
      </p>
      {#if stages.length > 0}
        <div class="mt-6 text-left">
          <ProvisioningTimeline steps={shownStages} status={provisionStatus} />
        </div>
      {/if}
      {#if takesLonger && params}
        <div class="mt-6 rounded-xl border border-[var(--color-border)] p-4" data-testid="launching-longer">
          <p class="text-sm text-[var(--color-text)]">
            This is taking longer than usual. We keep checking, and your console
            still opens by itself the moment it answers.
          </p>
          <p class="mt-3 text-sm">
            <a
              href={`${params.host}/login`}
              target="_blank"
              rel="noopener noreferrer"
              data-testid="launching-open-console"
              class="font-medium text-[var(--color-accent)] underline"
            >Open your console in a new tab</a>
          </p>
          <p class="mt-2 text-xs text-[var(--color-text-dim)]">
            If that tab shows an error, your console isn't ready yet: close the
            tab, keep this page open and try the link again in a few minutes.
          </p>
        </div>
      {/if}
      {#if phase === 'provisioning' && elapsedMs >= 5000}
        <p class="mt-4 text-xs text-[var(--color-text-dimmer)]">
          Still working… ({elapsedLabel})
        </p>
      {/if}
    {:else if phase === 'ready' && params}
      {@const p = params}
      <h1 class="text-xl font-bold text-[var(--color-text-strong)]">Your console is ready</h1>
      <p class="mt-2 text-sm text-[var(--color-text-dim)]">
        Not every application of your order was installed. The list below says
        which one was left out and why.
      </p>
      <div class="mt-6 text-left">
        <ProvisioningTimeline steps={shownStages} status={provisionStatus} />
      </div>
      <button
        type="button"
        onclick={() => { void forward(p); }}
        data-testid="launching-open"
        class="mt-6 inline-flex items-center justify-center gap-2 rounded-xl bg-[var(--color-accent)] px-5 py-2.5 text-sm font-semibold text-white transition-colors hover:bg-[var(--color-accent-hover)]"
      >
        Open your console
      </button>
    {:else if phase === 'failed' && paidBack}
      <h1 class="text-xl font-bold text-[var(--color-text-strong)]">{PAID_BACK_TITLE}</h1>
      <div class="mt-2 flex flex-col gap-2 text-sm text-[var(--color-text)]" data-testid="launching-paid-back">
        {#each paidBackLines as line}<p class="break-words">{line}</p>{/each}
      </div>
      <div class="mt-6 flex flex-col gap-2 sm:flex-row sm:justify-center">
        {#if paidBack.paid_at}
          <a href="/plans" class="inline-flex items-center justify-center gap-2 rounded-xl bg-[var(--color-accent)] px-5 py-2.5 text-sm font-semibold text-white no-underline transition-colors hover:bg-[var(--color-accent-hover)]">Order again</a>
        {:else}
          <button
            type="button"
            onclick={retry}
            class="inline-flex items-center justify-center gap-2 rounded-xl bg-[var(--color-accent)] px-5 py-2.5 text-sm font-semibold text-white transition-colors hover:bg-[var(--color-accent-hover)]"
          >Check again</button>
        {/if}
      </div>
    {:else if phase === 'address' && orgId}
      <h1 class="mb-2 text-xl font-bold text-[var(--color-text-strong)]">Your order needs another address</h1>
      <CorrectAddress {orgId} problem={addressProblem} onCorrected={followCorrected} />
    {:else if phase === 'failed'}
      <!-- Terminal backend failure (#3860). Show WHICH stage failed and STOP —
           never a premature success, never an indefinite spinner on a dead
           provision. Forwarding is suppressed (pollOnce/readStatus bail on
           terminated, and the stream is closed). -->
      <div class="mx-auto mb-4 flex h-14 w-14 items-center justify-center rounded-full bg-[var(--color-danger)]/15">
        <svg class="h-7 w-7 text-[var(--color-danger)]" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="1.8">
          <path stroke-linecap="round" stroke-linejoin="round" d="M12 9v3.75m9-.75a9 9 0 11-18 0 9 9 0 0118 0zm-9 3.75h.008v.008H12v-.008z"/>
        </svg>
      </div>
      <h1 class="text-xl font-bold text-[var(--color-text-strong)]">Provisioning didn't finish</h1>
      <p class="mt-2 text-sm text-[var(--color-text-dim)]">
        {failure}
      </p>
      <p class="mt-2 text-sm text-[var(--color-text-dim)]" data-testid="launching-failed-next">
        Your order stays on record: please do not order or pay again. Write to
        support, they can start the setup again. We email you when your
        Organization is ready, and this page shows it too.
      </p>
      {#if stages.length > 0}
        <div class="mt-6 text-left">
          <ProvisioningTimeline steps={stages} status={provisionStatus} />
        </div>
      {/if}
      <div class="mt-6 flex flex-col gap-2 sm:flex-row sm:justify-center">
        <button
          type="button"
          onclick={retry}
          data-testid="launching-retry"
          class="inline-flex items-center justify-center gap-2 rounded-xl bg-[var(--color-accent)] px-5 py-2.5 text-sm font-semibold text-white transition-colors hover:bg-[var(--color-accent-hover)]"
        >
          Check again
        </button>
      </div>
    {:else}
      <!-- error: missing/invalid params -->
      <div class="mx-auto mb-4 flex h-14 w-14 items-center justify-center rounded-full bg-[var(--color-danger)]/15">
        <svg class="h-7 w-7 text-[var(--color-danger)]" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="1.8">
          <path stroke-linecap="round" stroke-linejoin="round" d="M12 9v3.75m9-.75a9 9 0 11-18 0 9 9 0 0118 0zm-9 3.75h.008v.008H12v-.008z"/>
        </svg>
      </div>
      <h1 class="text-xl font-bold text-[var(--color-text-strong)]">Something went wrong</h1>
      <p class="mt-2 text-sm text-[var(--color-text-dim)]">
        We couldn't determine your console address. Head back to your account
        and try opening your console again.
      </p>
      <a
        href="/checkout"
        class="mt-6 inline-flex items-center justify-center gap-2 rounded-xl bg-[var(--color-accent)] px-5 py-2.5 text-sm font-semibold text-white transition-colors hover:bg-[var(--color-accent-hover)] no-underline"
      >
        Back to checkout
      </a>
    {/if}
    {#if refused && phase === 'provisioning'}
      <LaunchSignIn {refused} {renewing} onSignedIn={resume} />
    {/if}
  </div>
</div>
