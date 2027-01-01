import { createRouter, createRoute, createRootRoute, redirect, isRedirect } from '@tanstack/react-router'
import { IS_SAAS } from '@/shared/constants/env'
import { isBlueprintClass, type BlueprintClass } from '@/shared/constants/classes'
import { API_BASE, isCatalystZeroURL } from '@/shared/config/urls'
import { DETECTED_MODE } from '@/shared/lib/detectMode'
import { setProvisionFlashBanner } from '@/shared/lib/flashBanner'
import { currentPathRelativeToBasepath } from '@/shared/lib/basepathRelative'

/**
 * Runtime basepath detection (issue #618).
 *
 * The same catalyst-ui image is deployed in two topologies:
 *   1. Sovereign clusters — served at console.<sov-fqdn>/ (basepath '/')
 *   2. Catalyst-Zero on contabo — served at console.openova.io/sovereign/*
 *      with a Traefik strip-prefix middleware (browser URL keeps /sovereign/).
 *
 * Vite base is '/' so the nginx bundle is always rooted at '/'. But
 * TanStack Router reads window.location.pathname, which still has the
 * '/sovereign' prefix on contabo. We detect this at module-init time:
 * if the current path starts with '/sovereign', tell the router the
 * base is '/sovereign' so it strips the prefix before matching routes.
 */
// G110-followup #2706: route through isCatalystZeroURL() (host + path), not
// path-only — on a Sovereign cluster a stale-bookmark URL like
// `console.<sov-fqdn>/sovereign/login` was setting basepath='/sovereign'
// and trapping every internal navigation under `/sovereign/*` forever.
const basepath = isCatalystZeroURL() ? '/sovereign' : '/'

/**
 * isCatalystZero — true when the UI is running on Catalyst-Zero, the
 * mothership. Used by provisionAuthGuard to decide whether to enforce
 * session-cookie auth.
 *
 * The mode comes from the catalyst-api (GET /api/v1/sovereign/self, read
 * once at start by detectMode), not from the host name, because the same
 * build image runs on Catalyst-Zero and on every Sovereign console. Only
 * Catalyst-Zero has the session middleware wired up for the wizard;
 * Sovereign clusters manage their own auth separately.
 */
const isCatalystZero = DETECTED_MODE.mode === 'catalyst-zero'

// Lazy page imports
import { RootLayout } from './layouts/RootLayout'
import { AppLayout } from './layouts/AppLayout'
import { WizardLayout } from './layouts/WizardLayout'
import { SovereignConsoleLayout } from './layouts/SovereignConsoleLayout'

import { LoginPage } from '@/pages/auth/LoginPage'
import { VerifyPinPage } from '@/pages/auth/VerifyPinPage'
import { AuthCallbackPage } from '@/pages/auth/AuthCallbackPage'
import { SignupPage } from '@/pages/auth/SignupPage'
import { ForgotPage } from '@/pages/auth/ForgotPage'
import { HandoverErrorPage } from '@/pages/auth/HandoverErrorPage'
import { DashboardPage } from '@/pages/dashboard/DashboardPage'
import { CrossSovereignView } from '@/pages/dashboard/CrossSovereignView'
import { FleetTreemap } from '@/pages/dashboard/FleetTreemap'
import { WizardPage } from '@/pages/wizard/WizardPage'
import { SuccessPage } from '@/pages/success/SuccessPage'
import { DesignShowcase } from '@/pages/designs/DesignShowcase'
import { JobsDepsVizDemo } from '@/pages/designs/JobsDepsVizDemo'
import { ProvisionPage } from '@/pages/provision/ProvisionPage'
import { AppsPage } from '@/pages/sovereign/AppsPage'
import { CatalogPage } from '@/pages/sovereign/CatalogPage'
import { AppDetail } from '@/pages/sovereign/AppDetail'
import { AppConsoleRoute } from '@/pages/sovereign/AppConsoleRoute'
import { CatalogDetail } from '@/pages/sovereign/CatalogDetail'
import { InstallPage } from '@/pages/sovereign/InstallPage'
import { JobsPage } from '@/pages/sovereign/JobsPage'
import { JobDetail } from '@/pages/sovereign/JobDetail'
import { JobsTimeline } from '@/pages/sovereign/JobsTimeline'
import { CronScheduleView } from '@/pages/sovereign/jobs-schedule/CronScheduleView'
import { Dashboard } from '@/pages/sovereign/Dashboard'
// #3958 — the standalone /reconciliation page is GONE; reconcilers now
// merge into the unified Cloud graph (/cloud?view=graph).
import { CloudPage } from '@/pages/sovereign/CloudPage'
import { ResourceDetailRoute } from '@/pages/sovereign/cloud-list/ResourceDetailRoute'
import { normaliseCloudKind } from '@/pages/sovereign/cloud-list/normaliseKind'
import { DecommissionPage } from '@/pages/sovereign/DecommissionPage'
import { UserAccessListPage } from '@/pages/admin/user-access/UserAccessListPage'
import { UserAccessEditPage } from '@/pages/admin/user-access/UserAccessEditPage'
import { MultiGrantEditPage } from '@/pages/admin/rbac/MultiGrantEditPage'
import { GroupBrowserPage } from '@/pages/admin/rbac/GroupBrowserPage'
import { RoleBrowserPage } from '@/pages/admin/rbac/RoleBrowserPage'
import { OrgMembersPage } from '@/pages/admin/rbac/OrgMembersPage'
import { AccessMatrixPage } from '@/pages/admin/rbac/AccessMatrixPage'
import { AuditPage } from '@/pages/admin/rbac/AuditPage'
import { ParentDomainsPage } from '@/pages/admin/parent-domains/ParentDomainsPage'
// EPIC-2 (#1097) slice P — Blueprint publishing + curate.
import { PublishPage as BlueprintPublishPage } from '@/pages/admin/blueprints/PublishPage'
import { CuratePage as BlueprintCuratePage } from '@/pages/admin/blueprints/CuratePage'
import { complianceRedirectRoutes } from './complianceRedirects'
import { PostureLayout } from '@/pages/sovereign/posture/PostureLayout'
import { AccessLayout } from '@/pages/sovereign/access/AccessLayout'
import { MachineOpsLayout } from '@/pages/sovereign/machine-operations/MachineOpsLayout'
import { MigrationLayout } from '@/pages/sovereign/migration/sources/MigrationLayout'
import { SessionReviewPage } from '@/pages/sovereign/access/SessionReviewPage'
import { IncidentListPage } from '@/pages/sovereign/ops/IncidentListPage'
import { IncidentRoute } from '@/pages/sovereign/ops/IncidentPage'
import { JudgementsPage } from '@/pages/sovereign/ops/JudgementsPage'
import { SettingsPage } from '@/pages/sovereign/SettingsPage'
import { NotificationsPage } from '@/pages/sovereign/NotificationsPage'
// Sovereign-mode /console/* routes use the same canonical components as
// /provision/$deploymentId/* — see the SovereignConsoleRedirect helper
// near the bottom of this file. The duplicate ConsoleDashboardPage /
// ConsoleAppsPage / ConsoleJobsPage / ConsoleCloudPage / ConsoleUsersPage
// / ConsoleSettingsPage stubs have been DELETED (issue: pixel-byte-byte
// identical UI between mothership-side /provision/$id/dashboard and
// Sovereign-side post-handover console).
// Wave 5 (2026-05-17): MarketplaceSettings standalone page retired —
// the toggle moved into SettingsPage as a `<SectionCard id="marketplace">`
// anchor section. Founder UX-polish review removed the dedicated page +
// sub-nav child. Old /settings/marketplace URL now 404s; bookmarks
// resolve via the operator clicking Settings in the sidebar then
// scrolling to the Marketplace anchor.
import { DeploymentsList } from '@/pages/sovereign/DeploymentsList'
// CreateOrganizationPage mounts as the Organizations internal door at
// /organizations/new (issue #3378). The Organization UsersPage / RolesPage keep
// their /org/users + /org/roles routes for now — their people surfaces
// fold into the org-detail page's users + roles tabs in a follow-on PR
// on the #3378 chain, and only THEN do those two paths redirect (the
// redirect destination must exist first). Until then they render live so
// no Organization-admin people surface regresses.
import { UsersPage as OrgUsersPage } from '@/pages/org/UsersPage'
import { RolesPage as OrgRolesPage } from '@/pages/org/RolesPage'
import { CreateOrganizationPage } from '@/pages/org/CreateOrganizationPage'
import { SovereigntyPreviewPage } from '@/pages/sovereignty/SovereigntyPreviewPage'
// qa-loop iter-6 Cluster-A `spa-target-state-routes-missing` —
// stub pages mounted under /app/$deploymentId/* for routes whose
// full implementations are owned by other slices. See
// pages/sovereign/stubs/README pattern in each file.
import { NetworkingPage } from '@/pages/sovereign/networking/NetworkingPage'
// qa-loop iter-12 Fix #50: Resources family — moved out of `stubs/` into
// the wired `pages/sovereign/resources/` package. Each component now
// subscribes to a real catalyst-api endpoint via TanStack Query (no
// "(pending live data)" placeholders). The legacy `stubs/Resources*`
// + `stubs/PodLogsPage` files have been deleted to prevent future
// imports from routing back to a stub. See `feedback_no_mvp_no_workarounds.md`.
import { ResourcesApplyPage } from '@/pages/sovereign/resources/ResourcesApplyPage'
import { ResourcesSearchPage } from '@/pages/sovereign/resources/ResourcesSearchPage'
import { ResourcesListPage } from '@/pages/sovereign/resources/ResourcesListPage'
import { ResourceDetailNoTabPage } from '@/pages/sovereign/stubs/ResourceDetailNoTabPage'
import { PodLogsPage } from '@/pages/sovereign/resources/PodLogsPage'
// Billing menu (issue #4196) — ONE first-class console menu, a sibling of
// Dashboard/Apps/Catalog/Jobs/Users/Organizations in the SovereignSidebar.
// Its three native React sections — Vouchers · Orders · Revenue — each hit
// the catalyst-api /api/v1/org/billing/* bridge (org_billing_vouchers.go +
// org_billing_revenue.go). Mounted at top-level /billing/* (see the
// consoleBilling* routes below); the legacy /organizations/billing/* and
// /bss/* URLs redirect into /billing.
//
// History: the surface began life (Wave 3, Family F) as a /bss iframe into
// the legacy admin app, then native-ported per-section (Wave 6), then moved
// under /organizations/billing/* (#3378). #4196 promotes it to its own
// top-level menu and DELETES the dead iframe modules (BssSectionShell,
// BssLandingPage) + the never-named Subscriptions BillingPage + the
// org-directory-superseded legacy bss roster page. Voucher issuance is the Phase-0
// sovereign-admin onboarding tool and is NEVER showback-gated (#4170).
import { OrdersPage as BillingOrdersPage } from '@/pages/sovereign/bss/OrdersPage'
import { RevenuePage as BillingRevenuePage } from '@/pages/sovereign/bss/RevenuePage'
import { VouchersPage as BillingVouchersPage } from '@/pages/sovereign/bss/VouchersPage'
// Organizations menu (issue #3378) — ONE menu replacing BSS+OSS. The
// directory's parent org is the first citizen; CreateOrganizationPage is
// the internal door (the same component as the Organization create form, mounted
// under the Organization-named route). Pages move WITH redirects (the old
// /bss*, /org/users, /org/roles, /org/tenants/new, /parent-domains URLs
// keep resolving) — see consoleOrgRedirectRoutes below.
import { OrganizationsDirectoryPage } from '@/pages/sovereign/organizations/OrganizationsDirectoryPage'
// Organizations commerce editors (issue #3378 DoD 7/8) — one kind-aware
// editor over the EXISTING /catalog/admin/* endpoints, mounted at
// /organizations/commerce/{bundles,industries,apps}. Plans and add-ons are
// packages of the committed commerce offer, edited in the BSS offer editor
// (BSS-108).
import { CommerceEditorPage } from '@/pages/sovereign/organizations/CommerceEditorPage'
// Org detail (issue #3378 §4) — identity card + consumption panel +
// Enter-org button (sub-orgs only). Wires the dead data-href-todo.
import { OrganizationDetailPage } from '@/pages/sovereign/organizations/OrganizationDetailPage'
// B4 mode-aware billing (issue #3378 DoD 5) — wraps the moved billing
// pages; payment flows render only in real mode, showback/chargeback get
// the consumption view with zero payment actions.
import { NotFoundPage } from '@/pages/sovereign/NotFoundPage'
import { BillingModeGate } from '@/pages/sovereign/organizations/BillingModeGate'
import {
  canonicalisePath,
  hasCatalystSession,
  isPublicPath,
  probeWhoamiAndCacheMarker,
  rememberWantedPath,
  reservedProvisionIdSegment,
  sanitizeNextParam,
} from './auth-gate'
import { LENSES, type LensId } from '@/widgets/architecture-graph/presets'
import { markAuthed } from './auth-gate'

// isValidLensId — closed-set guard for the cloud route's `lens` query
// param (#3996 follow-up: the reconciliation deep-link carries
// `?view=graph&lens=reconciliation`). LENSES is the single source of truth
// for valid lens ids; an unknown value is dropped at validateSearch so the
// CloudLensProvider falls back to the default Cloud lens rather than
// crashing on a missing table entry.
function isValidLensId(raw: unknown): raw is LensId {
  return typeof raw === 'string' && Object.prototype.hasOwnProperty.call(LENSES, raw)
}

/**
 * rootBeforeLoad — universal auth gate (#1090 cluster A2,
 * extended for qa-loop iter-2 cluster `spa-route-guard-rejects-pin-session`).
 *
 * Runs before EVERY route's beforeLoad in the tree. Three responsibilities:
 *
 *   1. Path canonicalisation — redirect malformed paths (//x, /x/, /X)
 *      to canonical /x so deep-link variants don't slip past the gate.
 *
 *   2. Sovereign-mode auth fast-path — when a `catalyst:authed` marker
 *      is present in sessionStorage (set by VerifyPinPage on PIN verify,
 *      /auth/handover beforeLoad, or SovereignConsoleLayout on whoami
 *      200), allow the route through without a network round-trip.
 *
 *   3. Sovereign-mode auth authoritative-check — when no marker is
 *      present, fall through to GET /api/v1/whoami to authoritatively
 *      detect the HttpOnly `catalyst_session` cookie. On 200, cache the
 *      marker and allow through. On 401, redirect to /login with the
 *      original deep-link preserved as ?next=. On 5xx/network error,
 *      fail open (let the route render so the layout's own probe can
 *      surface the failure with proper context).
 *
 *  Why responsibility 3 was added (2026-05-09): the previous gate
 *  bounced any deep-link load that lacked the `catalyst:authed` marker,
 *  even when a valid HttpOnly catalyst_session cookie was present. The
 *  cookie is set by /auth/pin/verify and /auth/handover but is invisible
 *  to JS — opening a new tab, refreshing after sessionStorage cleared,
 *  or pasting a deep-link URL into a fresh window all left the cookie
 *  intact while losing the JS-side marker, so operators with valid
 *  sessions were redirected to /login on every fresh entry. Caught on
 *  console.omantel.biz when the founder could not deep-link to
 *  /dashboard from a sibling tab after a successful PIN verify.
 *
 * Mothership (catalyst-zero) mode handles its own auth via
 * provisionAuthGuard / wizardAuthGuard for its routes — the gate is a
 * no-op in non-sovereign mode (other than canonicalisation).
 */
async function rootBeforeLoad({ location }: { location: { pathname: string } }) {
  if (typeof window === 'undefined') return
  const pathname = location.pathname
  const canonical = canonicalisePath(pathname)
  if (canonical !== pathname) {
    // TanStack Router's `location.pathname` is POST-basepath — i.e. on
    // contabo (basepath='/sovereign') a visit to
    // `/sovereign/provision/$id/jobs/install-X%3AY` arrives here with
    // pathname=`/provision/$id/jobs/install-X%3AY`. `canonicalisePath`
    // lowercases, so `%3A` → `%3a` and the comparison triggers a
    // hard-nav to `canonical`. But `window.location.replace` operates
    // on the FULL URL — calling replace(canonical) navigates to a
    // bare `/provision/...` URL without the `/sovereign/` prefix,
    // which nginx (which only serves the SPA under `/sovereign/*`)
    // 404s. Re-add the basepath here for the hard-nav target.
    //
    // Caught live on prov #82 + #84 (omani.works, 2026-05-14): the
    // canvas-row-click + open-link patterns produced `install-X%3AY`
    // URLs that the operator opened, canonicalisation lowercased the
    // hex, and the resulting hard-nav landed on a bare `/provision/`
    // path → nginx 404 "page not found". The `<Link to>` and
    // `navigate({to})` paths are fine because the router re-adds
    // basepath on internal navigation; only this hard-nav escape was
    // broken.
    // G110-followup #2706: host + path check (not path-only).
    const basepath = isCatalystZeroURL() ? '/sovereign' : ''
    const newURL = basepath + canonical + window.location.search + window.location.hash
    window.location.replace(newURL)
    throw redirect({ to: canonical as never, replace: true })
  }
  // #4704 Task B — a reserved route word in the `$deploymentId` slot
  // (`/provision/jobs`, produced by an id-less `/provision/${''}/jobs`
  // link collapsing through canonicalisePath) can never be a real
  // deployment id. Redirect to the deployments list instead of letting
  // AppsPage render the malformed-id banner + fire a doomed
  // `/api/v1/deployments/jobs` poll (HTTP 404). Genuinely malformed ids
  // (e.g. truncated hex) fall through and keep the honest error banner.
  if (reservedProvisionIdSegment(canonical)) {
    throw redirect({
      to: (DETECTED_MODE.mode === 'sovereign' ? '/dashboard' : '/deployments') as never,
      replace: true,
    })
  }
  if (DETECTED_MODE.mode !== 'sovereign') return
  if (isPublicPath(canonical)) return
  if (hasCatalystSession()) return
  // No JS-side marker — authoritatively probe /whoami to detect the
  // HttpOnly catalyst_session cookie before redirecting to /login.
  const whoami = await probeWhoamiAndCacheMarker(API_BASE)
  if (whoami === true) return
  if (whoami === null) return // 5xx / network error — fail open
  // 401 — genuinely unauthenticated.
  //
  // #3374 Layer-B (north-star #3: "NO login UI anywhere — URL → signed
  // in"): a sessionless visitor must NOT be bounced to the 6-digit-PIN
  // wall. Instead, attempt a SILENT OIDC round-trip to the Sovereign
  // Keycloak first — the realm's browser flow auto-delegates to the
  // `catalyst-pin` IdP redirector (configmap-sovereign-realm.yaml
  // identity-provider-redirector + catalyst-pin-redirector), so a
  // visitor who already has a KC session (the common case after the
  // handover, or after any app SSO in the same browser) lands straight
  // back at /auth/callback signed-in, with no PIN form. Only if the
  // silent attempt cannot be made do we fall back to /login as an
  // EXPLICIT fallback (never the default).
  //
  // Loop-safety: attemptSilentSovereignSSO sets a one-shot sessionStorage
  // guard so a KC round-trip that returns WITHOUT a session (genuinely
  // logged-out at the IdP too) lands on /login exactly once rather than
  // ping-ponging console → KC → console → KC. The guard is cleared by
  // AuthCallbackPage on a successful exchange.
  if (await attemptSilentSovereignSSO()) {
    // Navigation has been handed to Keycloak via window.location.replace
    // inside initiateLogin. Do NOT throw a router redirect here: TanStack
    // would commit a same-document history navigation, and Chromium
    // cancels any in-flight provisional document navigation the moment
    // the renderer commits a same-document one — the KC round-trip died
    // with net::ERR_ABORTED before ever leaving the page, the gate
    // re-ran, saw the one-shot guard, and dumped even LIVE-session
    // visitors on /login?next=… (#3374 row 29 — reproduced live on hw255,
    // wire trace: whoami 401 → authorize?prompt=none issued → same-doc
    // NAV → authorize ERR_ABORTED → /login). Instead, PARK this route
    // resolution while the document unloads to Keycloak. Safety net: if
    // the KC navigation somehow fails to commit (auth host unreachable),
    // fall back to /login after a grace period rather than hanging a
    // blank tab forever.
    await new Promise((resolve) => setTimeout(resolve, SILENT_SSO_NAV_GRACE_MS))
    // Still executing → the document navigation to Keycloak never
    // committed, so no KC round-trip actually happened. Clear the
    // one-shot guard to re-arm a later silent attempt, then fall through
    // to the explicit /login redirect below.
    try {
      sessionStorage.removeItem(SILENT_SSO_GUARD_KEY)
    } catch {
      /* private browsing may throw */
    }
  }
  // Silent SSO not possible (already attempted this cycle, or no FQDN) —
  // fall back to the explicit /login. Sanitize the `next` so we can never
  // construct an open-redirect payload (CWE-601). qa-loop iter-4 cluster
  // `users-page-null-map-and-open-redirect`.
  const rawNext = pathname + window.location.search
  const safeNext = sanitizeNextParam(rawNext)
  throw redirect({
    to: '/login',
    search: safeNext ? { next: safeNext } : {},
    replace: true,
  })
}

/**
 * attemptSilentSovereignSSO — #3374 Layer-B silent console front door.
 *
 * Fires the catalyst-ui PKCE authorization request against the Sovereign
 * Keycloak (which auto-delegates to the catalyst-pin IdP via the realm's
 * Identity-Provider-Redirector). Returns:
 *   - true  → a redirect to Keycloak was initiated (the browser is being
 *             navigated away); the caller must abort route resolution.
 *   - false → silent SSO is not available (no Sovereign FQDN, or already
 *             attempted this navigation cycle); the caller falls back to
 *             the explicit /login PIN form.
 *
 * The one-shot guard (`SILENT_SSO_GUARD_KEY` in sessionStorage) prevents a
 * console → KC → console → KC loop when the user is logged out at the IdP
 * too: KC bounces straight back to /auth/callback with no code, the
 * callback page navigates to /dashboard, the gate re-probes whoami=401,
 * and WITHOUT this guard would re-initiate the round-trip forever. The
 * guard is set before the redirect and cleared by AuthCallbackPage on a
 * successful token exchange (so a later genuine expiry re-arms silent SSO).
 */
export const SILENT_SSO_GUARD_KEY = 'catalyst:silent-sso-attempted'

/**
 * How long rootBeforeLoad stays parked after handing navigation to
 * Keycloak before concluding the document navigation failed to commit
 * (e.g. auth host unreachable) and falling back to /login. In the happy
 * path the page unloads to Keycloak within a few hundred ms and this
 * timer never fires. Generous on purpose: a premature fallback would
 * commit a same-document navigation, which cancels the in-flight KC
 * navigation (the exact #3374 row-29 defect this guards against).
 */
export const SILENT_SSO_NAV_GRACE_MS = 8000

// Exported for SovereignConsoleLayout's cookie-expiry path (#5460): the
// layout discovers the 401 when the stale-marker fast path has bypassed
// this gate, and must be able to run the SAME loop-guarded silent leg
// before falling back to the PIN wall.
export async function attemptSilentSovereignSSO(): Promise<boolean> {
  if (typeof window === 'undefined') return false
  // #5895 / UAT row 29 — ASK for the Sovereign FQDN, never derive it from this
  // host. `DETECTED_MODE.sovereignFQDN` strips one `console.` label, which on a
  // per-Org console yields the ORG apex; the authorize URL then targets
  // `auth.<orgslug>.<parent>`, where a walker measured 404 on 10/10 probes
  // (valid wildcard cert, cookies intact — the per-Org Gateway has a
  // `*.<slug>.<parent>` listener but no HTTPRoute for that name). The silent leg
  // then never commits, SILENT_SSO_NAV_GRACE_MS below expires, and the visitor
  // lands on the PIN wall this row exists to forbid.
  const { resolveSovereignFQDN } = await import('@/shared/lib/resolveSovereignFQDN')
  const fqdn = await resolveSovereignFQDN()
  if (!fqdn) return false
  try {
    if (sessionStorage.getItem(SILENT_SSO_GUARD_KEY) === '1') {
      // Already tried this cycle and came back unauthenticated — let the
      // explicit /login fallback take over.
      return false
    }
    sessionStorage.setItem(SILENT_SSO_GUARD_KEY, '1')
    // AuthCallbackPage takes it back on both outcomes of the attempt.
    rememberWantedPath(currentPathRelativeToBasepath())
  } catch {
    // Private browsing may throw — without a usable guard we cannot
    // safely loop-protect, so decline silent SSO and use /login.
    return false
  }
  try {
    const { initiateLogin } = await import('@/shared/lib/oidc')
    // initiateLogin calls window.location.replace(authEndpoint) — the
    // browser navigates to Keycloak. Control does not return here in
    // practice; we still return true so the caller aborts the route.
    //
    // #3374 row 29 — the attempt MUST be truly silent: `prompt=none` tells
    // Keycloak to reuse an existing SSO session (→ code, no UI) or return
    // `error=login_required` WITHOUT rendering the interactive PIN form.
    // Omitting it lets the realm's catalyst-pin redirector show a PIN wall
    // during what is supposed to be an invisible re-auth on TTL expiry.
    await initiateLogin(fqdn, { prompt: 'none' })
    return true
  } catch {
    // OIDC module failed to load / build the request — fall back.
    return false
  }
}

// Root
const rootRoute = createRootRoute({
  component: RootLayout,
  beforeLoad: rootBeforeLoad,
  notFoundComponent: NotFoundPage,
})

/**
 * Index redirect — mode-aware.
 *
 * catalyst-zero (console.openova.io): redirect to /wizard (Provisioning Wizard)
 * sovereign (console.<sov-fqdn>):     redirect to /console/dashboard (Sovereign Console)
 *
 * IS_SAAS is preserved as a higher-priority override for the Catalyst-Zero
 * SaaS variant of the platform where local auth is used.
 *
 * Per INVIOLABLE-PRINCIPLES.md #4, the mode is read at run time from the
 * catalyst-api via DETECTED_MODE — never hardcoded here.
 *
 * Related: GitHub issue #607
 */
const indexRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/',
  beforeLoad: () => {
    if (IS_SAAS) throw redirect({ to: '/login' })
    if (DETECTED_MODE.mode === 'sovereign') throw redirect({ to: '/dashboard' as never })
    throw redirect({ to: '/wizard' })
  },
})

// Auth routes
// /login — search params: `next` (deep-link target preserved across the
// PIN flow, issue #1090 cluster B), `error` (post-redirect error code
// from VerifyPinPage's expired/attempts-exceeded branch). validateSearch
// is required so TanStack Router preserves both keys on
// `redirect({ to: '/login', search: { next, error } })` calls — without
// it the search type defaults to `{}` and the params are stripped.
const loginRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/login',
  component: LoginPage,
  validateSearch: (raw: Record<string, unknown>): { next?: string; error?: string } => {
    const out: { next?: string; error?: string } = {}
    // Sanitize `next` to prevent open-redirect (CWE-601): an attacker
    // could craft /login?next=//evil.com so post-login navigation
    // sends the operator off-origin. qa-loop iter-4 cluster
    // `users-page-null-map-and-open-redirect`.
    const safeNext = sanitizeNextParam(raw.next)
    if (safeNext) out.next = safeNext
    if (typeof raw.error === 'string' && raw.error.length > 0) out.error = raw.error
    return out
  },
})
// /login/verify — PIN-entry step of the 6-digit auth flow (issue #688).
// Mounted at sibling depth (not nested under /login) so a refresh on the
// verify URL doesn't lose its email/requestId search params to a parent
// loader.
const loginVerifyRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/login/verify',
  component: VerifyPinPage,
  // Search params: `email` + `requestId` (issued by /login PIN POST),
  // and `next` (deep-link target, issue #1090 cluster B) preserved
  // across the PIN flow so VerifyPinPage can navigate back to the
  // requested deployment surface after a successful 6-digit verify
  // instead of dropping the operator on /wizard. `mail=pending` says that
  // the mail had no outcome yet when the code was issued.
  validateSearch: (raw: Record<string, unknown>): {
    email?: string
    requestId?: string
    next?: string
    mail?: 'pending'
  } => {
    const out: { email?: string; requestId?: string; next?: string; mail?: 'pending' } = {}
    if (typeof raw.email === 'string' && raw.email.length > 0) out.email = raw.email
    if (typeof raw.requestId === 'string' && raw.requestId.length > 0) {
      out.requestId = raw.requestId
    }
    if (raw.mail === 'pending') out.mail = 'pending'
    // Same open-redirect sanitization as /login (CWE-601). qa-loop
    // iter-4 cluster `users-page-null-map-and-open-redirect`.
    const safeNext = sanitizeNextParam(raw.next)
    if (safeNext) out.next = safeNext
    return out
  },
})
const signupRoute = createRoute({ getParentRoute: () => rootRoute, path: '/signup', component: SignupPage })
const forgotRoute = createRoute({ getParentRoute: () => rootRoute, path: '/forgot', component: ForgotPage })

/**
 * OIDC authorization_code callback route (issue #607).
 *
 * Keycloak redirects here after the user authenticates:
 *   GET /auth/callback?code=<code>&state=<state>
 *
 * AuthCallbackPage exchanges the code for tokens, then navigates to
 * /console/dashboard. The route is intentionally outside the
 * SovereignConsoleLayout so it runs before auth state is resolved.
 */
const authCallbackRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/auth/callback',
  component: AuthCallbackPage,
})

/**
 * Handover-token reception route (issue #607).
 *
 * The server-side (Agent C / catalyst-api on the Sovereign) handles
 * POST /auth/handover — it validates the JWT, creates a Keycloak session,
 * and returns 302 with session cookies to /console/dashboard.
 *
 * The client does NOT intercept this URL at the fetch level. If the
 * browser lands here (unlikely — the server redirect should carry the
 * browser directly to /console/dashboard), redirect immediately.
 *
 * This route exists purely as a safety net to prevent a TanStack Router
 * 404 in case the server 302 for some reason resolves to a client-side
 * navigation rather than a full HTTP redirect.
 */
const authHandoverRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/auth/handover',
  beforeLoad: () => {
    // The server-side AuthHandover handler has already set the
    // HttpOnly catalyst_session cookie before redirecting here. Mark
    // the rootRoute auth gate (#1090 cluster A2) as satisfied so the
    // next navigation to /dashboard isn't bounced to /login.
    if (typeof window !== 'undefined') {
      markAuthed()
    }
    throw redirect({ to: '/dashboard' as never, replace: true })
  },
  component: () => null,
})

// HandoverErrorPage moved to `@/pages/auth/HandoverErrorPage` 2026-05-09
// (qa-loop iter-1 cluster `auth-handover-flow-text`) so it can be
// unit-tested without booting the router and so the matrix-asserted
// "missing" token in document.body.innerText is owned by a single file.
const authHandoverErrorRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/auth/handover-error',
  validateSearch: (raw: Record<string, unknown>): { reason?: string } => {
    if (typeof raw.reason === 'string' && raw.reason.length > 0) {
      return { reason: raw.reason }
    }
    return {}
  },
  component: HandoverErrorPage,
})

// App routes
//
// DoD D17b (caught on t131 2026-05-16): the mothership `appRoute`
// claims the `/app` path PREFIX with AppLayout chrome + dozens of
// child routes (/app/$deploymentId/applications, /app/$deploymentId/
// settings, etc.). The chroot Sovereign Console ALSO has a clean
// `/app/$componentId` route (consoleAppDetailRoute → AppDetail).
//
// When the operator clicks an app card on the Sovereign Console
// `/apps`, the AppCard generates HREF `/app/<name>` (line ~720 in
// AppsPage.tsx). On chroot the URL resolves to the MOTHERSHIP
// appRoute because:
//   1. appRoute is registered first under rootRoute (line 1640+)
//   2. The mothership's children `/app/$deploymentId/...` accept
//      `bp-cnpg` as $deploymentId
//   3. AppLayout renders with the mothership Sidebar
//
// Result: clicking ANY app card on the Sovereign Console renders
// the mothership-context AppsPage with 44 cards INSTEAD of the
// AppDetail page for the clicked component.
//
// Fix: appRoute's beforeLoad redirects to the canonical Sovereign
// AppDetail route (`/app/$componentId` under consoleLayoutRoute)
// whenever DETECTED_MODE.mode === 'sovereign'. The `/app` path is
// then exclusively the mothership's territory on Catalyst-Zero, and
// the Sovereign Console resolves cleanly to consoleAppDetailRoute.
const appRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/app',
  component: AppLayout,
  beforeLoad: async ({ location }) => {
    // #3086 — catalyst-zero (console.openova.io) short-circuits the
    // central rootBeforeLoad gate (router.tsx:230 returns when
    // DETECTED_MODE.mode !== 'sovereign'), so the `/app/*` fleet
    // surfaces (dashboard / install / sre / sec compliance) rendered
    // to anonymous deep-links instead of bouncing to /login?next=.
    // Run the canonical provisionAuthGuard at the SHARED `/app` parent
    // so every child inherits the gate. The guard is a no-op on
    // Sovereign clusters (they manage their own OIDC auth), so the
    // mode-aware canonicalisation redirects below still run unchanged.
    // The already-guarded `/app/$deploymentId/*` children re-run the
    // guard redundantly — harmless (a second 401 probe just re-throws
    // the same redirect).
    await provisionAuthGuard()
    if (DETECTED_MODE.mode === 'sovereign') {
      // D17/D17b walkthrough on t132 2026-05-17: the previous
      // strip-`/app`-prefix-and-redirect logic broke /app/<componentId>
      // because no chroot route matches `/<componentId>` directly —
      // consoleAppDetailRoute is registered at `/app/$componentId` under
      // consoleLayoutRoute, so we must NOT strip the prefix. Instead,
      // only redirect when the sub-path is a mothership-only surface
      // (Fleet view dashboard, install wizard, SRE/SEC consoles,
      // blueprint catalog) — those have no Sovereign Console equivalent
      // and would 404. For any other sub-path (component name like
      // `/app/bp-cnpg`, or bare `/app`) leave routing alone so the
      // child consoleAppDetailRoute / consoleAppsRoute can claim it.
      const remainder = location.pathname.replace(/^\/app/, '')
      const motherOnly = ['/dashboard', '/install', '/sre', '/sec', '/blueprints']
      if (motherOnly.some(p => remainder.startsWith(p))) {
        throw redirect({ to: '/dashboard' as never })
      }
      // bare `/app` with nothing after → canonical apps grid
      if (remainder === '' || remainder === '/') {
        throw redirect({ to: '/apps' as never })
      }
      // Otherwise: let TanStack match the most-specific child route
      // (consoleAppDetailRoute at `/app/$componentId`). No redirect.
    }
  },
})
// /app/dashboard renders the mothership multi-Sovereign Fleet view
// (DashboardPage). On a Sovereign Console (chroot, console.<sov-fqdn>)
// this surface MUST NOT be reachable — the Sovereign owns a single
// deployment, the "fleet" concept belongs to the mothership only.
// Caught live on t129.omani.works (2026-05-16, BUG-016 / D24): the
// fleet view rendered "7 Sovereigns" with duplicate t129.omani.works
// rows and "APPS 0, ORGS 0" despite 44 apps installed.
//
// Beforeload-redirect to the canonical Sovereign dashboard at
// `/dashboard` (consoleDashboardRoute, the per-Sovereign landing).
// Mothership-side (`catalyst-zero`) keeps the fleet view as today.
const dashboardRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/dashboard',
  component: DashboardPage,
  beforeLoad: () => {
    if (DETECTED_MODE.mode === 'sovereign') {
      throw redirect({ to: '/dashboard' as never, replace: true })
    }
  },
})

// EPIC-6 (#1101) slice U-Fleet-3 — cross-Sovereign Applications view.
// Pivot from the Sovereign-card grid to the Application × Sovereign
// table. Filters: org / topology / DR posture. Each row links to the
// per-Sovereign chroot console's AppDetail.
const crossSovApplicationsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/dashboard/applications',
  component: CrossSovereignView,
})

// TBD-E14 — fleet-wide treemap surface (mothership only).
// Single-layer Sovereigns map; each cell deep-links to that Sov's
// chroot /dashboard treemap. See pages/dashboard/FleetTreemap.tsx.
const fleetTreemapRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/dashboard/treemap',
  component: FleetTreemap,
})

/**
 * provisionAuthGuard — beforeLoad for /provision/$deploymentId routes
 * (issue #689).
 *
 * The wizard surface is anonymous-first: a visitor can run the entire
 * 7-step flow without ever signing in.  But the post-launch
 * `/provision/<id>` surface is per-deployment state owned by a real
 * operator, and therefore requires a session — anonymous visitors get
 * redirected back to the wizard with an inline banner explaining why.
 *
 * Catalyst-Zero only.  Sovereign clusters handle their own auth in the
 * SovereignConsoleLayout's OIDC gate.
 *
 * Per #689 DoD: a signed-in operator who is NOT the owner of the
 * deployment id sees the canonical 404 surface (the catalyst-api
 * returns 404 for cross-Organization access — the UI does not need to
 * implement a separate "you don't have access" branch).
 */
async function provisionAuthGuard() {
  if (!isCatalystZero) return // Sovereign clusters manage their own auth
  try {
    const res = await fetch(`${API_BASE}/v1/whoami`, {
      method: 'GET',
      credentials: 'include',
      headers: { Accept: 'application/json' },
    })
    if (res.status === 401) {
      // Anonymous — flash the banner AND preserve the deep-link target as
      // ?next= so the PIN flow lands the operator BACK on the requested
      // page after verify. The flash banner is kept for the case where
      // the operator dismisses /login and clicks "Wizard" — they still
      // see a contextual hint.
      //
      // Issue #1090 (cluster B): /sovereign/provision/<id>/{jobs/timeline,
      // cloud,users,settings} previously bounced to /wizard step-1 with
      // a banner but lost the deep link entirely — no sessionStorage of
      // the path, no next= param, so post-PIN the operator landed on
      // /wizard, never on the requested deployment surface.
      //
      // The `next` value is the post-basepath route path so
      // VerifyPinPage's `navigate({ to: next })` resolves cleanly through
      // the router (basepath is added back automatically). On contabo
      // the browser URL is `/sovereign/provision/...`; we strip
      // `/sovereign` here so the round-trip doesn't double up.
      setProvisionFlashBanner('Sign in to view your deployments')
      const here = currentPathRelativeToBasepath()
      throw redirect({
        to: '/login',
        search: { next: here } as never,
        replace: true,
      })
    }
    // Any other status (200, 5xx) — allow through. A 5xx that locks the
    // user out of `/provision` would erase their post-launch progress
    // visibility, which is worse than rendering a stale page.
  } catch (err) {
    if (isRedirect(err)) throw err
    // Network errors / unreachable backend — fall through, render the
    // page; AppsPage's own 404 / 503 branch will surface the failure.
  }
}

// Wizard — guest-mode (issue #689). The wizard route renders for
// anonymous visitors; auth fires only when they click Launch on
// StepReview.  This is the Organization-marketplace pattern — the visitor can
// see the entire product surface before being asked to sign in.
const wizardLayoutRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/wizard',
  component: WizardLayout,
})
const wizardRoute = createRoute({ getParentRoute: () => wizardLayoutRoute, path: '/', component: WizardPage })

// Success (full-screen)
const successRoute = createRoute({ getParentRoute: () => rootRoute, path: '/success', component: SuccessPage })

// Deployments list (issue #747) — operator's history surface. Reachable
// via /sovereign/deployments (Catalyst-Zero) or /deployments (Sovereign
// build, though that build never exposes the wizard so this route is
// effectively Catalyst-Zero only).
//
// Issue #3086: this route is NOT under appRoute, so the #3088 deep-link
// guard never covered it. Accessed logged-out, the component-level
// `window.location.replace('/login?next=...')` dropped the `/sovereign`
// basepath and 404'd on nginx (which only serves the SPA under
// `/sovereign/*`). Gate the route with provisionAuthGuard — the SAME
// basepath-aware router redirect the sibling /provision routes use:
// `throw redirect({ to: '/login', search: { next } })` resolves through
// the configured basepath to `/sovereign/login?next=<post-basepath path>`
// on Catalyst-Zero. The component's useSession() anonymous branch stays
// as defense-in-depth for the session-expired-while-mounted case.
const deploymentsListRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/deployments',
  component: DeploymentsList,
  beforeLoad: provisionAuthGuard,
})

/**
 * Post-handover redirect (issue #319).
 *
 * After the handover finalisation flow (#317) stamps `adoptedAt` on the
 * deployment record, the customer's Sovereign is operationally self-
 * sufficient: they administer it through their own
 * `console.<sovereign-fqdn>`, not through Catalyst-Zero anymore. The
 * shell URL `console.openova.io/sovereign/<id>` therefore needs to
 * redirect to the customer-side console once that flag is set.
 *
 * We only redirect on the bare `/provision/$deploymentId` URL — the
 * deep-links (`/jobs`, `/cloud`, `/app/...`) keep rendering on
 * Catalyst-Zero so the operator retains a post-mortem audit trail for
 * the original provisioning run.
 *
 * Failure modes: a 404 from catalyst-api means the deployment was
 * wiped — fall through to the page (which renders its own "deployment
 * not found" surface). A network error means we render the page;
 * better to surface stale info than block the operator.
 */
async function maybeRedirectToCustomerConsole(deploymentId: string): Promise<void> {
  try {
    const res = await fetch(`${API_BASE}/v1/deployments/${encodeURIComponent(deploymentId)}`, {
      headers: { Accept: 'application/json' },
    })
    if (!res.ok) return
    const body = (await res.json()) as { adoptedAt?: string; sovereignFQDN?: string }
    if (!body.adoptedAt || !body.sovereignFQDN) return
    // Only redirect when both the finalisation flag AND a real FQDN are
    // present. Per docs/INVIOLABLE-PRINCIPLES.md #4 the redirect target
    // is derived from runtime data, never hardcoded.
    const target = `https://console.${body.sovereignFQDN}/`
    // Hard navigation — TanStack `redirect()` only handles in-app routes.
    if (typeof window !== 'undefined') {
      window.location.replace(target)
      // Throw to abort the route resolution so AppsPage doesn't paint
      // before the browser navigates.
      throw new Error('redirecting to customer console')
    }
  } catch (err) {
    // Re-throw the redirect-abort sentinel; swallow everything else
    // (network errors fall through to render the local page).
    if (err instanceof Error && err.message === 'redirecting to customer console') {
      throw err
    }
  }
}

// Provision — Sovereign Admin landing surface, pixel-ported from
// core/console/src/components/AppsPage.svelte (Deployments + Catalog
// tabs + auto-fit card grid). Replaces the legacy DAG view + the
// invented "AdminPage" surface with the canonical console shell.
// StepReview redirects here on submit, so the URL shape stays stable.
const provisionRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId',
  component: AppsPage,
  beforeLoad: async ({ params }) => {
    // Issue #689 — anonymous visitors get redirected to the wizard
    // with a flash banner; signed-in but cross-Organization gets 404 from
    // the API (no UI-side branch needed).
    await provisionAuthGuard()
    await maybeRedirectToCustomerConsole(params.deploymentId)
  },
})

// Per-Application detail page — pixel-ported from core/console
// AppDetail.svelte. SECTIONS, NOT TABS: hero / About / Connection /
// Bundled deps / Organization / Configuration / Jobs (Jobs section appended
// for the wizard provision context).
const provisionAppRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/app/$componentId',
  component: AppDetail,
  // Issue #689 — anonymous redirected to wizard with banner; cross-Organization 404 from API.
  beforeLoad: provisionAuthGuard,
})

// #3601 (EPIC #3597) — Catalog page in the mothership provision tree.
// Mirrors the chroot `/catalog`; renders the catalog grid as its own
// surface. Registered (and added to the tree) BEFORE the dynamic
// `/catalog/$blueprintName` so the static index wins on a bare
// `/provision/$id/catalog` visit.
const provisionCatalogRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/catalog',
  component: CatalogPage,
  beforeLoad: provisionAuthGuard,
})

// #3090 — CATALOG / class page in the mothership provision tree. Mirrors
// provisionAppRoute but renders CatalogDetail (instances list + "+ New
// instance"). The Catalog page's cards on the provision monitor surface
// build `/provision/$deploymentId/catalog/$blueprintName`; the chroot
// equivalent is consoleCatalogDetailRoute at `/catalog/$blueprintName`.
const provisionCatalogDetailRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/catalog/$blueprintName',
  component: CatalogDetail,
  beforeLoad: provisionAuthGuard,
})

// P1b (Refs #6703) — search-param contract for the /jobs List⇄Graph
// toggle + per-kind chip filter. Mirrors CloudSearch. `kind` is passed
// through as a free string (JobsPage's isValidJobKind is the closed-set
// guard at read time), matching how CloudSearch threads its `kind`.
interface JobsSearch {
  view?: 'graph' | 'list'
  kind?: string
}

// Global jobs list — table view (issue #204 founder spec). Each row is
// a clickable link that navigates to the per-job detail page.
//
// P1b (Refs #6703) — the /jobs page mirrors /cloud's UX: a List⇄Graph
// `view` toggle + a per-kind `kind` chip filter. This validateSearch is
// CRITICAL: without it TanStack Router drops the unknown `?view=`/`?kind=`
// params on navigation and the view/kind never persist across a toggle.
// Mirrors provisionCloudRoute.validateSearch (CloudSearch) above.
const provisionJobsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/jobs',
  component: JobsPage,
  beforeLoad: provisionAuthGuard,
  validateSearch: (raw: Record<string, unknown>): JobsSearch => {
    const out: JobsSearch = {}
    if (raw.view === 'graph' || raw.view === 'list') out.view = raw.view
    if (typeof raw.kind === 'string' && raw.kind.length > 0) out.kind = raw.kind
    return out
  },
})

// Jobs timeline (Gantt-style retrospective). Static segment, MUST be
// registered BEFORE the dynamic $jobId route below so TanStack Router
// resolves `/jobs/timeline` to this surface, not to JobDetail with
// jobId="timeline".
const provisionJobsTimelineRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/jobs/timeline',
  component: JobsTimeline,
  beforeLoad: provisionAuthGuard,
})

// Consolidated CronJob Schedule view (P3, Refs #6703). Static segment — MUST
// be registered BEFORE the dynamic `/jobs/$jobId` route below so TanStack
// resolves `/jobs/schedule` to this surface, not to JobDetail with
// jobId="schedule". Sibling parity with provisionJobsTimelineRoute. Reached
// from the /jobs cron chip's "View schedule" affordance; takes no search
// params (the run-history drawer selection is ephemeral UI state).
const provisionJobsScheduleRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/jobs/schedule',
  component: CronScheduleView,
  beforeLoad: provisionAuthGuard,
})

// Per-Job detail page (epic #204).
const provisionJobDetailRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/jobs/$jobId',
  component: JobDetail,
  beforeLoad: provisionAuthGuard,
})

// Sovereign Dashboard — resource-utilisation treemap (founder spec).
const provisionDashboardRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/dashboard',
  component: Dashboard,
  beforeLoad: provisionAuthGuard,
})

// Sovereign self-decommission (issue #319). Reachable from the Sovereign
// Admin Dashboard's Decommission link AND directly via deep-link from
// the customer's own console.<sovereign-fqdn> after handover. POSTs to
// the existing /api/v1/deployments/{id}/wipe endpoint with an optional
// backup destination — the same canonical seam shared with the wizard's
// pre-handover Cancel & Wipe flow.
const provisionDecommissionRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/decommission/$deploymentId',
  component: DecommissionPage,
  // #3086 — this surface renders a DESTRUCTIVE wipe form. It must never
  // be reachable by an anonymous deep-link on catalyst-zero; gate it with
  // the canonical provisionAuthGuard (401 → /login?next=, no-op on
  // Sovereign clusters which run their own OIDC auth).
  beforeLoad: provisionAuthGuard,
})

/* ── Cloud (issue #350) ─────────────────────────────────────────
 *
 * Single parent route. The graph/list dispatch is owned by
 * CloudPage.tsx via the `view` query param; the resource kind for
 * list view is the `kind` query param. The legacy P3 sub-routes
 * `/cloud/<category>/<resource>` are preserved as 301 redirects so
 * deep links and bookmarks keep working without rendering the
 * renamed surface twice.
 */

interface CloudSearch {
  view?: 'graph' | 'list'
  kind?: string
  // lens — the active Cloud lens (chip-set) to open on. #3996 follow-up:
  // the ConvergenceWizard reconciliation deep-link sends
  // `?view=graph&lens=reconciliation` so the operator lands on the
  // Reconciliation lens, not the default Cloud lens. Carried through both
  // cloud routes' validateSearch so CloudPage can seed CloudLensProvider.
  lens?: LensId
  // class — SVC-180: the class filter of Resources (a Blueprint class of
  // shared/constants/classes.ts). The lists that carry a Blueprint keep only
  // the rows of that class; the class views of the left menu open it.
  class?: BlueprintClass
}

// `normaliseCloudKind` — canonicalises the raw `kind` URL param to a valid
// CloudListKind id BEFORE either cloud route's React tree mounts (both
// `provisionCloudRoute` and `consoleCloudRoute` call it in `validateSearch`).
//
// D17 Wave-1 (2026-05-17 t10.omantel.biz) added this to stop the
// "/cloud?view=list&kind=<X>" deep-links drifting to /dashboard: without a
// canonical `kind`, CloudListView's URL-replace useEffect storms on the
// `search.kind !== activeKind` mismatch. #4820 then fixed the inverse defect:
// the alias map had stale `→ services` entries for httproutes /
// networkpolicies / ciliumnetworkpolicies / ciliumclusterwidenetworkpolicies
// that hijacked every per-kind nav to the Services list even after #3998
// first-classed those kinds. `normaliseKind.ts` now resolves KIND_IDS (the
// kinds.ts single source of truth) FIRST, so a first-class kind can never be
// shadowed by an alias again. The alias map + normaliser live next to the
// kind catalogue (kinds.ts) and are unit-tested there (normaliseKind.test.ts).

const provisionCloudRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/cloud',
  component: CloudPage,
  beforeLoad: provisionAuthGuard,
  validateSearch: (raw: Record<string, unknown>): CloudSearch => {
    const out: CloudSearch = {}
    if (raw.view === 'graph' || raw.view === 'list') out.view = raw.view
    if (typeof raw.kind === 'string' && raw.kind.length > 0) {
      out.kind = normaliseCloudKind(raw.kind)
    }
    if (isValidLensId(raw.lens)) out.lens = raw.lens
    if (isBlueprintClass(raw.class)) out.class = raw.class
    return out
  },
})

// EPIC-4 Slice R1 (#1099) — drill-down detail page (mothership tree).
// URL shape: /provision/$deploymentId/cloud/resource/$kind/$ns/$name/$tab
// `$ns` is `_` for cluster-scoped resources (matches server-side path).
const provisionResourceDetailRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/cloud/resource/$kind/$ns/$name/$tab',
  component: ResourceDetailRoute,
  beforeLoad: provisionAuthGuard,
})

// 301 redirects for the legacy P3 sub-routes. Each one redirects to
// the consolidated `/cloud?view=…&kind=…` shape and renders nothing
// itself — tanstack-router runs `beforeLoad` before the component
// resolves, so the throw happens before paint.
const NoopRedirectComponent = () => null

interface LegacyRedirect {
  /** Path appended to /provision/$deploymentId/cloud. */
  path: string
  /** Search params to apply on the redirect target. */
  search: CloudSearch
}

const LEGACY_CLOUD_REDIRECTS: readonly LegacyRedirect[] = [
  // Architecture → graph view
  { path: '/architecture', search: { view: 'graph' } },
  // Compute landing + per-resource → list view with the right kind
  { path: '/compute', search: { view: 'list', kind: 'clusters' } },
  { path: '/compute/clusters', search: { view: 'list', kind: 'clusters' } },
  { path: '/compute/vclusters', search: { view: 'list', kind: 'vclusters' } },
  { path: '/compute/node-pools', search: { view: 'list', kind: 'node-pools' } },
  { path: '/compute/worker-nodes', search: { view: 'list', kind: 'worker-nodes' } },
  // Network landing + per-resource
  { path: '/network', search: { view: 'list', kind: 'load-balancers' } },
  { path: '/network/services', search: { view: 'list', kind: 'services' } },
  { path: '/network/ingresses', search: { view: 'list', kind: 'ingresses' } },
  { path: '/network/load-balancers', search: { view: 'list', kind: 'load-balancers' } },
  { path: '/network/dns-zones', search: { view: 'list', kind: 'dns-zones' } },
  // Storage landing + per-resource
  { path: '/storage', search: { view: 'list', kind: 'pvcs' } },
  { path: '/storage/pvcs', search: { view: 'list', kind: 'pvcs' } },
  { path: '/storage/storage-classes', search: { view: 'list', kind: 'storage-classes' } },
  { path: '/storage/buckets', search: { view: 'list', kind: 'buckets' } },
  { path: '/storage/volumes', search: { view: 'list', kind: 'volumes' } },
] as const

const legacyCloudRedirectRoutes = LEGACY_CLOUD_REDIRECTS.map((r) =>
  createRoute({
    getParentRoute: () => provisionCloudRoute,
    path: r.path,
    component: NoopRedirectComponent,
    beforeLoad: ({ params }) => {
      throw redirect({
        to: '/cloud' as never,
        params: params as never,
        search: r.search as never,
        replace: true,
      })
    },
  }),
)

// Legacy /infrastructure/* — every legacy path now redirects to the
// /cloud query shape. Preserves back-compat with the original P1 of
// #309 redirect set.
const provisionInfrastructureRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/infrastructure',
  component: NoopRedirectComponent,
})

const provisionInfrastructureIndexRoute = createRoute({
  getParentRoute: () => provisionInfrastructureRoute,
  path: '/',
  beforeLoad: ({ params }) => {
    throw redirect({
      to: '/cloud' as never,
      params: params as never,
      search: { view: 'graph' } as never,
      replace: true,
    })
  },
  component: NoopRedirectComponent,
})

interface InfraLegacyRedirect {
  path: string
  search: CloudSearch
}

const INFRA_LEGACY_REDIRECTS: readonly InfraLegacyRedirect[] = [
  { path: '/topology', search: { view: 'graph' } },
  { path: '/compute', search: { view: 'list', kind: 'clusters' } },
  { path: '/storage', search: { view: 'list', kind: 'pvcs' } },
  { path: '/network', search: { view: 'list', kind: 'load-balancers' } },
] as const

const infraLegacyRedirectRoutes = INFRA_LEGACY_REDIRECTS.map((r) =>
  createRoute({
    getParentRoute: () => provisionInfrastructureRoute,
    path: r.path,
    component: NoopRedirectComponent,
    beforeLoad: ({ params }) => {
      throw redirect({
        to: '/cloud' as never,
        params: params as never,
        search: r.search as never,
        replace: true,
      })
    },
  }),
)

/* ── Sovereign IAM — User Access editor (issue #323) ─────────────
 *
 * Three routes under /provision/$deploymentId/users:
 *   • list     → /users           (UserAccessListPage)
 *   • new      → /users/new       (UserAccessEditPage with no name)
 *   • edit     → /users/$name     (UserAccessEditPage with name)
 */
const provisionUsersListRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/users',
  component: UserAccessListPage,
  beforeLoad: provisionAuthGuard,
})
const provisionUsersNewRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/users/new',
  component: UserAccessEditPage,
  beforeLoad: provisionAuthGuard,
})
const provisionUsersEditRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/users/$name',
  component: UserAccessEditPage,
  beforeLoad: provisionAuthGuard,
})

/* ── Sovereign IAM — multi-grant editor + group/role browser
 *      (EPIC-3 #1098 slice U1+U3+U4) ───────────────────────────────
 *
 * Mounted under /provision/$deploymentId/rbac/* (mothership) and
 * /rbac/* (chroot Sovereign Console — see consoleLayoutRoute below).
 * The legacy /users routes (UserAccessEditPage) stay in place during
 * the deprecation grace period; the multi-grant editor lives on a
 * dedicated path so the UI surfaces both side-by-side.
 */
const provisionRBACMultiGrantRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/rbac/grant',
  component: MultiGrantEditPage,
  beforeLoad: provisionAuthGuard,
})
const provisionRBACGroupsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/rbac/groups',
  component: GroupBrowserPage,
  beforeLoad: provisionAuthGuard,
})
const provisionRBACRolesRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/rbac/roles',
  component: RoleBrowserPage,
  beforeLoad: provisionAuthGuard,
})

// EPIC-2 (#1097) slice P — Blueprint publishing + Curate routes.
// Mounted under /provision/$deploymentId/blueprints/* (mothership) and
// /blueprints/* (chroot Sovereign Console — see consoleLayoutRoute
// children below). Publish is per-Org owner; Curate is sovereign-admin
// only.
const provisionBlueprintsPublishRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/blueprints/publish',
  component: BlueprintPublishPage,
  beforeLoad: provisionAuthGuard,
})
const provisionBlueprintsCurateRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/blueprints/curate',
  component: BlueprintCuratePage,
  beforeLoad: provisionAuthGuard,
})

// EPIC-3 (#1098) slice U5-U8 — RBAC member views (per-org Members,
// access matrix, audit trail). Per-Application Members tab lives
// inside AppDetail and so doesn't need its own route.
const provisionRBACMatrixRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/rbac/matrix',
  component: AccessMatrixPage,
  beforeLoad: provisionAuthGuard,
})
const provisionRBACAuditRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/rbac/audit',
  component: AuditPage,
  beforeLoad: provisionAuthGuard,
})
const provisionOrgMembersRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/organizations/$orgId/members',
  component: OrgMembersPage,
  beforeLoad: provisionAuthGuard,
})

/* ── Sovereign Settings (issue #516) ─────────────────────────────
 *
 * Deployment-scoped Settings surface. Replaces the legacy sidebar
 * Settings link → /wizard divert; the Settings sidebar entry now
 * targets this route instead.
 */
const provisionSettingsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/settings',
  component: SettingsPage,
  beforeLoad: provisionAuthGuard,
})

// Standalone notifications surface (#531 item 1) — same in-memory list
// the bell renders, but with room to scroll long error traces.
const provisionNotificationsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/notifications',
  component: NotificationsPage,
  beforeLoad: provisionAuthGuard,
})

// CMP-053 — the old compliance dashboards are gone; their addresses
// redirect to the posture hub (complianceRedirects.ts): here the
// mother-side /admin/compliance/sre and /admin/compliance/policy/$policyName.
const adminComplianceRedirectRoutes = complianceRedirectRoutes('root', () => rootRoute)
// Legacy DAG provision view — preserved at a sub-path so existing
// links and CI smoke tests (which still curl `/provision/legacy/...`)
// don't 404 mid-rollout.
const legacyProvisionRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/legacy/$deploymentId',
  component: ProvisionPage,
  // #3086 — the legacy DAG provision view is per-deployment operator
  // state; gate it like every other /provision/* surface so an
  // anonymous catalyst-zero deep-link bounces to /login?next= instead
  // of rendering. No-op on Sovereign clusters.
  beforeLoad: provisionAuthGuard,
})

// Design showcase
const designsRoute = createRoute({ getParentRoute: () => rootRoute, path: '/designs', component: DesignShowcase })

/**
 * Layout-free preview surface for the SovereigntyCard widget (#793).
 * Mounted outside the SovereignConsoleLayout so the Playwright spec
 * can render the card deterministically without reproducing the
 * full OIDC + sovereign-hostname auth shell. The PRODUCTION mount is
 * inside ConsoleDashboardPage; this route is the test harness.
 */
const sovereigntyPreviewRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/sovereignty/preview',
  component: SovereigntyPreviewPage,
})
const designsJobsDepsVizRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/designs/jobs-deps-viz',
  component: JobsDepsVizDemo,
})

/* ── Sovereign Console routes (issue #607) ────────────────────────────
 *
 * Route tree for Sovereign mode (console.<sov-fqdn>):
 *
 *   /console                  → redirect to /console/dashboard
 *   /console/dashboard        → ConsoleDashboardPage
 *   /console/apps             → ConsoleAppsPage
 *   /console/jobs             → ConsoleJobsPage
 *   /console/cloud            → ConsoleCloudPage
 *   /console/users            → ConsoleUsersPage
 *   /console/settings         → ConsoleSettingsPage
 *
 * All /console/* routes are children of consoleLayoutRoute, which
 * mounts the SovereignConsoleLayout (OIDC auth gate + sidebar + header).
 *
 * Auth routes (outside the layout — must be accessible before auth):
 *   /auth/callback            → AuthCallbackPage (PKCE code exchange)
 *   /auth/handover            → redirect to /console/dashboard (safety net)
 */

/**
 * Sovereign-mode /console/* — REDIRECT-ONLY shell.
 *
 * The duplicate ConsoleDashboardPage / ConsoleAppsPage / ConsoleJobsPage /
 * ConsoleCloudPage / ConsoleUsersPage / ConsoleSettingsPage stubs from
 * PR #937 have been DELETED. There is now exactly ONE canonical implementation
 * of every operator surface — Dashboard, AppsPage, JobsPage, CloudPage,
 * UserAccessListPage, SettingsPage — under the `/provision/$deploymentId/*`
 * route tree (the same the wizard renders at console.openova.io).
 *
 * For Sovereign-mode operators landing on `console.<sov-fqdn>/console/*`
 * (the URL the SovereignSidebar links to), the routes below redirect to
 * the canonical `/provision/$selfDeploymentId/*` after fetching the self
 * deployment id from `/api/v1/sovereign/self`. Same components, same
 * styling, same data — pixel-byte-byte identical to the mothership view.
 *
 * Iteration 2 will drop the `/sovereign/provision/$id/` URL prefix on
 * Sovereigns by refactoring the canonical components to read deploymentId
 * from a route-aware hook (useResolvedDeploymentId, already added).
 */
/**
 * Sovereign Console layout — mounted at the root path on Sovereign clusters
 * so operator pages live at clean URLs (`/dashboard`, `/apps`, `/jobs`,
 * `/cloud`, `/users`, `/settings`, `/parent-domains`, `/catalog`). On
 * contabo the same component renders at `/sovereign/<page>` — but the
 * mothership wizard tracks per-deployment state at `/sovereign/provision/$id/*`
 * (the transient URL pattern that's only meaningful while monitoring
 * a specific provisioning run from the wizard shell).
 */
/**
 * Pathless layout route — inherits the parent URL (root) and only adds
 * the SovereignConsoleLayout chrome. Children live at clean root paths.
 */
const consoleLayoutRoute = createRoute({
  getParentRoute: () => rootRoute,
  id: '_sovereign_console',
  component: SovereignConsoleLayout,
})
const consoleDashboardRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/dashboard',
  component: Dashboard,
})
const consoleAppsRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/apps',
  component: AppsPage,
})
const consoleJobsRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/jobs',
  component: JobsPage,
  // P1b (Refs #6703) — mirrors provisionJobsRoute.validateSearch so the
  // chroot Sovereign Console's /jobs also persists `?view=`/`?kind=`
  // across the List⇄Graph toggle + chip filter. Without it TanStack
  // Router drops the params and the view silently resets.
  validateSearch: (raw: Record<string, unknown>): JobsSearch => {
    const out: JobsSearch = {}
    if (raw.view === 'graph' || raw.view === 'list') out.view = raw.view
    if (typeof raw.kind === 'string' && raw.kind.length > 0) out.kind = raw.kind
    return out
  },
})
// #3601 (EPIC #3597) — Catalog as its OWN left-nav page (chroot Sovereign
// Console). `/catalog` renders the catalog grid that used to be the
// "Catalog" tab on /apps. Registered BEFORE the dynamic
// `/catalog/$blueprintName` so the static index wins on a bare /catalog
// visit (TanStack matches the literal segment ahead of the $param).
const consoleCatalogRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/catalog',
  component: CatalogPage,
})
// G117.2 #2741 — Catalog class drill-down (chroot Sovereign Console).
// `/catalog/$blueprintName` renders the CLASS page: header + topology
// list + per-Blueprint instance table + "+ New instance" affordance for
// multi-instance Blueprints. Distinct from `/apps` (instance grid) and
// `/app/$componentId` (single-instance detail). Ports the abandoned
// Astro+Svelte scaffold at products/catalyst/console/src/routes/catalog
// /[name]/+page.svelte to the production React UI.
const consoleCatalogDetailRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/catalog/$blueprintName',
  component: CatalogDetail,
})
// Jobs timeline (Gantt-style retrospective) — chroot Sovereign Console.
// MUST be registered BEFORE the dynamic $jobId route below so TanStack
// Router resolves `/jobs/timeline` to this surface, not to JobDetail with
// jobId="timeline" (which would render the canonical "Job not found"
// branch). Sibling parity with provisionJobsTimelineRoute on the
// /provision/$deploymentId/* tree. Caught on console.omantel.biz QA pass
// 2026-05-07 (TC-050).
const consoleJobsTimelineRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/jobs/timeline',
  component: JobsTimeline,
})
// Consolidated CronJob Schedule view (P3, Refs #6703) — chroot Sovereign
// Console. Registered BEFORE the dynamic $jobId route so `/jobs/schedule`
// resolves here, not to JobDetail. Sibling parity with the provision tree's
// provisionJobsScheduleRoute.
const consoleJobsScheduleRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/jobs/schedule',
  component: CronScheduleView,
})
const consoleJobDetailRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/jobs/$jobId',
  component: JobDetail,
})
const consoleCloudRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/cloud',
  component: CloudPage,
  // Mirrors provisionCloudRoute.validateSearch so child legacy-redirect
  // routes (TC-090..092) can pass `view` and `kind` through cleanly and
  // CloudPage's useSearch reads typed values.
  //
  // D17 Wave-1 Fix-Author Family A (2026-05-17): normalise `kind` via
  // `normaliseCloudKind` so kubectl-natural / no-hyphen / singular forms
  // (loadbalancers, services-vs-service, dnszones, httproutes, …) map
  // to canonical `KIND_IDS` BEFORE the React tree mounts. Without this,
  // CloudListView's URL-replace useEffect storms on the kind mismatch,
  // which (combined with concurrent SSE re-connect) was producing the
  // "drifts to /dashboard" symptom test agents E + C2 saw on t10.
  validateSearch: (raw: Record<string, unknown>): CloudSearch => {
    const out: CloudSearch = {}
    if (raw.view === 'graph' || raw.view === 'list') out.view = raw.view
    if (typeof raw.kind === 'string' && raw.kind.length > 0) {
      out.kind = normaliseCloudKind(raw.kind)
    }
    if (isValidLensId(raw.lens)) out.lens = raw.lens
    if (isBlueprintClass(raw.class)) out.class = raw.class
    return out
  },
})

// EPIC-4 Slice R1 (#1099) — drill-down detail page (chroot tree).
const consoleResourceDetailRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/cloud/resource/$kind/$ns/$name/$tab',
  component: ResourceDetailRoute,
})

const consoleUsersRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/users',
  component: UserAccessListPage,
})
const consoleUsersNewRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/users/new',
  component: UserAccessEditPage,
})
const consoleUsersEditRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/users/$name',
  component: UserAccessEditPage,
})

// EPIC-3 (#1098) slice U1+U3+U4 — RBAC management chroot routes.
const consoleRBACMultiGrantRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/rbac/grant',
  component: MultiGrantEditPage,
})
const consoleRBACGroupsRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/rbac/groups',
  component: GroupBrowserPage,
})
const consoleRBACRolesRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/rbac/roles',
  component: RoleBrowserPage,
})

// EPIC-2 (#1097) slice P — Blueprint publishing + Curate chroot routes.
const consoleBlueprintsPublishRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/blueprints/publish',
  component: BlueprintPublishPage,
})
const consoleBlueprintsCurateRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/blueprints/curate',
  component: BlueprintCuratePage,
})

// EPIC-3 (#1098) slice U5-U8 — RBAC member views chroot routes.
const consoleRBACMatrixRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/rbac/matrix',
  component: AccessMatrixPage,
})
const consoleRBACAuditRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/rbac/audit',
  component: AuditPage,
})
const consoleOrgMembersRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/organizations/$orgId/members',
  component: OrgMembersPage,
})

const consoleSettingsRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/settings',
  component: SettingsPage,
})
const consoleAppDetailRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/app/$componentId',
  component: AppDetail,
})
// #3370 — tab deep-link variant (`/app/shared-pg/contexts`). The
// provision tree already has the `$tab` sibling
// (provisionAppDetailTabRoute); the Sovereign console lacked it, so the
// /apps tile's ⛓ contexts badge had no route to deep-link to. AppDetail
// reads `params.tab` (AppDetail.tsx urlTab) on both trees.
const consoleAppDetailTabRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/app/$componentId/$tab',
  component: AppDetail,
})

// #6805 — the route a Blueprint declares in `spec.consoleUI.sidebarRoute`.
// products/agenity/blueprint.yaml registers `/apps/bp-agenity/dashboard` and
// products/chargeback/blueprint.yaml `/apps/bp-chargeback/dashboard`, but the
// router served nothing under `/apps/` — only `/apps` (the grid) and the
// singular `/app/$componentId[/$tab]`. Both sidebar entries therefore landed
// on Not Found (reported live on hw307, 2026-09-02). AppConsoleRoute resolves
// the application's front door (silent-SSO launch-url, then externalURL) and
// navigates there; `$view` is accepted and ignored so any view segment a
// future Blueprint declares still opens the app rather than 404ing.
const consoleAppConsoleRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/apps/$appId',
  component: AppConsoleRoute,
})
const consoleAppConsoleViewRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/apps/$appId/$view',
  component: AppConsoleRoute,
})

// EPIC-2 Slice I (#1097) — live install flow.
//
// Two sibling URL trees per the same pattern as compliance dashboards
// (slice U):
//
//   Mothership deployment operator (provision tree):
//     /provision/$deploymentId/install                — catalog landing
//     /provision/$deploymentId/install/$blueprintName — Blueprint pre-selected
//
//   Chroot Sovereign Console (consoleLayoutRoute children):
//     /install                                        — same surface, deploymentId resolved via /api/v1/sovereign/self
//     /install/$blueprintName                         — Blueprint pre-selected
//
// Per the brief the install page reads catalyst-catalog via the
// catalyst-api proxy; the InstallForm widget auto-generates the form
// from spec.configSchema (RJSF + Ajv). Submit creates the Application
// CR, status modal subscribes to the SSE stream, "Open Apps" navigates
// back to the canonical AppsPage when the operator dismisses.
const provisionInstallRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/install',
  component: InstallPage,
  beforeLoad: provisionAuthGuard,
})
const provisionInstallBlueprintRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/provision/$deploymentId/install/$blueprintName',
  component: () => {
    const { blueprintName } = provisionInstallBlueprintRoute.useParams() as { blueprintName: string }
    return <InstallPage preselectedBlueprint={blueprintName} />
  },
  beforeLoad: provisionAuthGuard,
})
const consoleInstallRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/install',
  component: InstallPage,
})
const consoleInstallBlueprintRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/install/$blueprintName',
  component: () => {
    const { blueprintName } = consoleInstallBlueprintRoute.useParams() as { blueprintName: string }
    return <InstallPage preselectedBlueprint={blueprintName} />
  },
})

/* ── Organization-tier console routes (issue #802) ────────────────────────────
 *
 * Mounted under the same /console/* tree as the otech-tier routes —
 * the same SovereignConsoleLayout owns the auth gate + chrome — but
 * the page components target the Organization unified-rbac surface.
 *
 *   /console/org/users   → OrgUsersPage (POST + GET + DELETE
 *                          /api/v1/org/users; the create form fires
 *                          the ADR-0003 3-step hook).
 *   /console/org/roles   → OrgRolesPage (read-only canonical
 *                          group → app-role map).
 *
 * Whether these routes are exposed in the sidebar is decided at
 * runtime by the org-console-aware nav (see SovereignSidebar.tsx),
 * which reads the discovery payload from `getOrgConsoleContext()`.
 * Because TanStack Router resolves on URL match (not on sidebar
 * visibility), the routes themselves are always registered — that
 * keeps the bundle a single SPA per [Q-mine-1]/#795 and lets the
 * Organization admin deep-link into either page from the welcome email.
 */
// Organizations menu move (issue #3378): /parent-domains and
// the legacy /org/…/new URL now resolve via consoleOrganizationsRedirectRoutes
// (→ /organizations/domains + /organizations/new), and the create form
// re-mounts as CreateOrganizationPage at /organizations/new.
//
// /org/users + /org/roles keep their live routes below for now — their
// people surfaces fold into the org-detail page's users + roles tabs in
// a follow-on PR on this chain, and only THEN do those two paths
// redirect (the destination must exist first). Until then they render
// live so the Organization-admin people surface (and the org-demo walk) keeps
// working.
const consoleOrgUsersRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/org/users',
  component: OrgUsersPage,
})
const consoleOrgRolesRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/org/roles',
  component: OrgRolesPage,
})

// CMP-053 — the console addresses of the deleted compliance dashboards,
// /sre/compliance and /compliance/policy/$policyName, redirect to the
// posture hub (complianceRedirects.ts).
const consoleComplianceRedirectRoutes = complianceRedirectRoutes('console', () => consoleLayoutRoute)
// CMP-052 — the posture hub: Overview (/posture) and Readiness
// (/posture/readiness). The whole view is in the query of the address,
// which the hub reads and writes itself (pages/sovereign/posture/state.ts).
const consolePostureRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/posture',
  component: () => <PostureLayout tab="overview" />,
})
const consolePostureReadinessRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/posture/readiness',
  component: () => <PostureLayout tab="readiness" />,
})
// CMP-101 — Security › Runtime (S5): the runtime detections of the sensor,
// pushed by the compliance stream. It replaces the page that polled
// /compliance/runtime, which is deleted with its panel.
const consolePostureRuntimeRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/posture/security/runtime',
  component: () => <PostureLayout tab="runtime" />,
})
// CMP-093 — Security › Vulnerabilities, Hardening and Network and secrets,
// pushed by the compliance stream.
const consolePostureVulnerabilitiesRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/posture/security/vulnerabilities',
  component: () => <PostureLayout tab="vulnerabilities" />,
})
const consolePostureHardeningRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/posture/security/hardening',
  component: () => <PostureLayout tab="hardening" />,
})
const consolePostureNetworkSecretsRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/posture/security/network-secrets',
  component: () => <PostureLayout tab="network-secrets" />,
})
// CMP-082 — Decisions (S10): what I asked for and what waits for my verdict,
// pushed by the compliance stream; the waiver request is a dialog of the
// workload view and of Readiness.
const consolePostureDecisionsRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/posture/decisions',
  component: () => <PostureLayout tab="decisions" />,
})
// CMP-150 — Clusters (S12): every region with its producers, the group
// Platform conformance and the platform exemptions, pushed by the streams.
const consolePostureClustersRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/posture/clusters',
  component: () => <PostureLayout tab="clusters" />,
})
// CMP-072 — Policies (S11): the mode of every policy in every region, from
// each region's engine, and the switch, one commit to every region.
const consolePosturePoliciesRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/posture/policies',
  component: () => <PostureLayout tab="policies" />,
})
// CMP-123 — Frameworks (S9): every framework route R15 returns, and one
// framework with its controls; the server hides the drafts from a session
// that is not a sovereign-admin's.
const consolePostureFrameworksRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/posture/frameworks',
  component: () => <PostureLayout tab="frameworks" />,
})
const consolePostureFrameworkRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/posture/frameworks/$fid',
  component: () => <PostureLayout tab="frameworks" />,
})
// CMP-131 — History (S13): the posture of the scope in each daily snapshot
// committed to Git (route R16), two snapshots compared, and the snapshot of
// the day taken now by a sovereign-admin (route R20).
const consolePostureHistoryRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/posture/history',
  component: () => <PostureLayout tab="history" />,
})
// CMP-113 — Resilience (S8): the storage locations and the backup schedules
// (rule B), and the Continuums with rule C on each (route R14); it only
// reads, and no control of it moves a Primary.
const consolePostureResilienceRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/posture/resilience',
  component: () => <PostureLayout tab="resilience" />,
})
// ACC-122 — Access: the targets a person may ask to reach, the requests that
// wait for an approval, the grants of the signed-in person with Connect, and
// the sessions of the access tool. One tab strip, one address a tab.
const consoleAccessTargetsRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/access',
  component: () => <AccessLayout tab="targets" />,
})
const consoleAccessRequestsRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/access/requests',
  component: () => <AccessLayout tab="requests" />,
})
const consoleAccessMineRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/access/mine',
  component: () => <AccessLayout tab="mine" />,
})
const consoleAccessSessionListRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/access/sessions',
  component: () => <AccessLayout tab="sessions" />,
})
// ACC-204 — the review of one recorded session: its findings, each with its
// source and its clock, and the reviewer's confirm or dismiss.
const consoleAccessSessionReviewRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/access/sessions/$namespace/$name',
  component: function ConsoleAccessSessionReview() {
    const { namespace, name } = consoleAccessSessionReviewRoute.useParams() as { namespace: string; name: string }
    return <SessionReviewPage namespace={namespace} name={name} />
  },
})
// INF-490 — Machine operations: the maintenance windows, patch and scan
// policies, hardening baselines, runs and machine sources of
// bp-machine-operations. One tab strip, one address a tab; a change is a
// commit into the folder of every region.
const consoleMachineOpsWindowsRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/machine-operations',
  component: () => <MachineOpsLayout tab="windows" />,
})
const consoleMachineOpsPatchPoliciesRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/machine-operations/patch-policies',
  component: () => <MachineOpsLayout tab="patch-policies" />,
})
const consoleMachineOpsScanPoliciesRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/machine-operations/scan-policies',
  component: () => <MachineOpsLayout tab="scan-policies" />,
})
const consoleMachineOpsBaselinesRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/machine-operations/baselines',
  component: () => <MachineOpsLayout tab="baselines" />,
})
const consoleMachineOpsRunsRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/machine-operations/runs',
  component: () => <MachineOpsLayout tab="runs" />,
})
const consoleMachineOpsSourcesRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/machine-operations/sources',
  component: () => <MachineOpsLayout tab="sources" />,
})
// INF-634 — the machines that join the cluster as workers.
const consoleMachineOpsWorkersRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/machine-operations/workers',
  component: () => <MachineOpsLayout tab="workers" />,
})
// INF-520 — the test scopes with Approve and Kill: a tab of the same strip, no
// entry of its own on the left.
const consoleMachineOpsTestScopesRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/machine-operations/test-scopes',
  component: () => <MachineOpsLayout tab="test-scopes" />,
})
// MIG-152 — Migration: the sources of machines with their logins, and the
// plans with each machine's concerns, of bp-vm-migration. One tab strip; a
// change is a commit into Git.
const consoleMigrationSourcesRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/migration/sources',
  component: () => <MigrationLayout tab="sources" />,
})
const consoleMigrationPlansRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/migration/plans',
  component: () => <MigrationLayout tab="plans" />,
})
const consoleMigrationPlanRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/migration/plans/$name',
  component: function ConsoleMigrationPlan() {
    const { name } = consoleMigrationPlanRoute.useParams() as { name: string }
    return <MigrationLayout tab="plans" plan={name} />
  },
})
// MIG-153 — Migration: the migrations of bp-vm-migration with each machine's
// phase, and the actions on one (cutover time, accept, roll back, cancel).
const consoleMigrationMigrationsRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/migration/migrations',
  component: () => <MigrationLayout tab="migrations" />,
})
const consoleMigrationMigrationRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/migration/migrations/$name',
  component: function ConsoleMigrationMigration() {
    const { name } = consoleMigrationMigrationRoute.useParams() as { name: string }
    return <MigrationLayout tab="migrations" migration={name} />
  },
})
// AIP-228 — Operations: the incidents of ops-records, one incident with its
// timeline, its signals and the actions on it, and the judgements.
const consoleOpsIncidentsRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/ops',
  component: IncidentListPage,
})
const consoleOpsIncidentRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/ops/incidents/$id',
  component: () => {
    const { id } = consoleOpsIncidentRoute.useParams() as { id: string }
    return <IncidentRoute id={id} />
  },
})
const consoleOpsJudgementsRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/ops/judgements',
  component: JudgementsPage,
})

/**
 * Standalone notifications surface for sovereign mode (TC-160 / 2026-05-07).
 *
 * Sister to `provisionNotificationsRoute` (mothership-side at
 * `/provision/$id/notifications`). On a Sovereign console the operator
 * has no `:deploymentId` in the URL — `NotificationsPage` resolves the
 * id via `useResolvedDeploymentId` (URL param, then /sovereign/self).
 *
 * Mounted under `consoleLayoutRoute` so it inherits the sidebar + header
 * + auth gate the rest of the Sovereign console pages share.
 */
const consoleNotificationsRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/notifications',
  component: NotificationsPage,
})

/* ── Family F (Wave 3 → Wave 6) — BSS-in-console routes ─────────────────
 *
 * Founder #1 requirement (2026-05-17 family-F brief):
 *   "the backed of the the mark place mutst be just aotnerh menu under
 *    console like https://console.<sov>/bss"
 *
 * Wave 6 PR 1 (2026-05-17 UX follow-up) — founder rejected the iframe
 * BssLayout's bespoke tab strip as visually clashing with the rest of
 * the Sovereign Console. The new shape:
 *
 *   /bss                → BssLandingPage (native KPI dashboard +
 *                         section-nav grid, PortalShell chrome)
 *   /bss/billing        → BillingPage (PortalShell + iframe via
 *                         BssSectionShell; native port lands in Wave 6 PR 2)
 *   /bss/orders         → OrdersPage  (PortalShell + iframe; Wave 6 PR 3)
 *   /bss/revenue        → RevenuePage (native React, Wave 6 PR 4 —
 *                         drops iframe; KPI strip + line chart +
 *                         breakdown table)
 *   /bss/vouchers       → VouchersPage(PortalShell + iframe; Wave 6 PR 5)
 *   /bss/tenants        → legacy roster page (PortalShell + iframe; Wave 6 PR 6;
 *                         URL lives on as a redirect only)
 *
 * Each section page is a sibling of the landing, not a child of a
 * shared layout — no more BssLayout wrapper. The sidebar's BSS group
 * (SovereignSidebar.tsx) is the canonical navigation; the landing's
 * inline section-nav grid is a secondary affordance.
 *
 * RBAC: still gated at two layers — the SovereignSidebar's BSS group
 * is admin-visible (unconditional for v1) and the Organization gateway enforces
 * /back-office/* tier checks server-side for the iframe content.
 */
/* ── Organizations menu (issue #3378) ──────────────────────────────────
 *
 * ONE menu — Organizations — replaces BSS and the never-built OSS. The
 * directory is the parent org's complete view of everything beneath it:
 * the parent itself is the first citizen (never an empty menu), the
 * internal door for creating departments, the commerce catalog, mode-
 * aware billing, the domain pools, and per-sub-org `Enter org` support
 * (audited impersonation). Founder-agreed model 2026-06-13.
 *
 *   /organizations        → OrganizationsDirectoryPage (the directory;
 *                           parent-first row + Create button; replaces
 *                           /bss/tenants)
 *   /organizations/new    → CreateOrganizationPage (the internal door;
 *                           reuses the Organization create form component, mounted
 *                           under the Organization-named route — #3383
 *                           naming law: banned legacy terms never name
 *                           anything new)
 *
 * The /organizations/$org detail page, the commerce + billing + domains
 * sub-routes, and the Enter-org button arrive in follow-on PRs on this
 * same #3378 chain. The redirect map below keeps every legacy URL alive.
 */
const consoleOrganizationsRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/organizations',
  component: OrganizationsDirectoryPage,
})
const consoleOrganizationsNewRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/organizations/new',
  component: CreateOrganizationPage,
})
// /organizations/$org — the org detail page (identity card + consumption
// panel + Enter-org button). The literal /organizations/{new,commerce,
// billing,domains} routes are registered too; TanStack matches the most
// specific literal segment before this $org param, so e.g.
// /organizations/new resolves to the create form, not org slug "new".
const consoleOrganizationDetailRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/organizations/$org',
  component: () => {
    const { org } = consoleOrganizationDetailRoute.useParams() as { org: string }
    return <OrganizationDetailPage org={org} />
  },
})

const consoleOrgDomainsRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/organizations/domains',
  component: ParentDomainsPage,
})

/* Commerce editors (issue #3378 DoD 7/8) — one CommerceEditorPage per
 * kind over the EXISTING /catalog/admin/* endpoints. */
const COMMERCE_KINDS = ['bundles', 'industries', 'apps'] as const
const consoleOrgCommerceRoutes = COMMERCE_KINDS.map((kind) =>
  createRoute({
    getParentRoute: () => consoleLayoutRoute,
    path: `/organizations/commerce/${kind}`,
    component: () => <CommerceEditorPage kind={kind} />,
  }),
)

/* ── Billing menu (issue #4196) ────────────────────────────────────────
 *
 * ONE first-class console menu — a sibling of Dashboard/Apps/Catalog/Jobs/
 * Users/Organizations in the SovereignSidebar (the `billing` FLAT_NAV
 * entry). Three NATIVE React sections on the catalyst-api
 * /api/v1/org/billing/* bridge:
 *
 *   /billing            → BillingVouchersPage (the default landing —
 *                         voucher list + Issue modal + Revoke)
 *   /billing/vouchers   → BillingVouchersPage (same; the explicit URL)
 *   /billing/orders     → BillingOrdersPage   (native orders table)
 *   /billing/revenue    → BillingRevenuePage  (native revenue analytics)
 *
 * Showback gate (#4170): Vouchers is NEVER BillingModeGate-wrapped —
 * voucher issuance is the Phase-0 sovereign-admin onboarding tool (the
 * sovereign-admin mints prepaid signup codes BEFORE any external customer
 * exists, while the parent org is still showback by default). Gating it
 * behind `real` mode made onboarding circular (the operator could never
 * reach the Issue-voucher CTA on a single-org Sovereign). The backend gate
 * (requireVoucherIssuer = superadmin OR sovereign-admin) is the real
 * authority on who may issue; the route just needs to render.
 *
 * Orders + Revenue KEEP the BillingModeGate — they are real-customer
 * payment surfaces (invoices / recurring revenue) that only carry meaning
 * once the marketplace sells to external organizations. On a showback
 * Sovereign they render the consumption (ShowbackPanel) view with zero
 * payment actions, which is the correct semantics for those two sections.
 *
 * The `/billing` index defaults to Vouchers because that is the section a
 * sovereign-admin needs day-one (Phase-0 onboarding). It is a redirect (not
 * a duplicate mount) so there is exactly ONE Vouchers representation.
 */
const consoleBillingIndexRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/billing',
  component: NoopRedirectComponent,
  beforeLoad: () => {
    throw redirect({ to: '/billing/vouchers' as never, replace: true })
  },
})
const consoleBillingVouchersRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/billing/vouchers',
  component: () => <BillingVouchersPage />,
})
const consoleBillingOrdersRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/billing/orders',
  component: () => (
    <BillingModeGate>
      <BillingOrdersPage />
    </BillingModeGate>
  ),
})
const consoleBillingRevenueRoute = createRoute({
  getParentRoute: () => consoleLayoutRoute,
  path: '/billing/revenue',
  component: () => (
    <BillingModeGate>
      <BillingRevenuePage />
    </BillingModeGate>
  ),
})

/* ── Organizations redirect map (issue #3378 §4) ───────────────────────
 *
 * "old URLs never break" — every legacy BSS / Organization-admin / parent-domains
 * path answers with a redirect to its new home under /organizations.
 * Pages move WITH redirects (no big-bang; the #3378 §non-negotiables
 * "pages move with redirects, page internals untouched"). Uses the same
 * beforeLoad-throw-redirect idiom as consoleLegacyCloudRedirectRoutes.
 */
interface OrgRedirect {
  /** Legacy path under consoleLayoutRoute (no /console prefix). */
  path: string
  /** New home under /organizations. */
  to: string
}
const ORGANIZATIONS_REDIRECTS: readonly OrgRedirect[] = [
  // BSS → Organizations directory / Billing menu. The legacy /bss landing
  // + /bss/tenants are the org directory; the commerce sections are the
  // Billing menu (#4196). /bss/billing was the never-named Subscriptions
  // surface (deleted in #4196) → it lands on Revenue, the closest
  // commercial-overview section.
  { path: '/bss', to: '/organizations' },
  { path: '/bss/tenants', to: '/organizations' },
  { path: '/bss/billing', to: '/billing/revenue' },
  { path: '/bss/orders', to: '/billing/orders' },
  { path: '/bss/revenue', to: '/billing/revenue' },
  { path: '/bss/vouchers', to: '/billing/vouchers' },
  // #4196 — the prior /organizations/billing/* homes for the billing
  // sections (and the dead /…/issue orphan) redirect into the top-level
  // Billing menu. /organizations/billing/billing was the deleted
  // Subscriptions surface → Revenue.
  { path: '/organizations/billing', to: '/billing/vouchers' },
  { path: '/organizations/billing/billing', to: '/billing/revenue' },
  { path: '/organizations/billing/orders', to: '/billing/orders' },
  { path: '/organizations/billing/revenue', to: '/billing/revenue' },
  { path: '/organizations/billing/vouchers', to: '/billing/vouchers' },
  { path: '/organizations/billing/vouchers/issue', to: '/billing/vouchers' },
  // /org/users + /org/roles intentionally NOT redirected yet — they keep
  // live routes until the org-detail users/roles tabs land (the redirect
  // destination must exist first; redirecting to a non-existent tab would
  // break the Organization-admin people surface + the org-demo walk).
  { path: '/org/tenants/new', to: '/organizations/new' },
  // Parent-domain pools → the Organizations Domains home.
  { path: '/parent-domains', to: '/organizations/domains' },
]
const consoleOrganizationsRedirectRoutes = ORGANIZATIONS_REDIRECTS.map((r) =>
  createRoute({
    getParentRoute: () => consoleLayoutRoute,
    path: r.path,
    component: NoopRedirectComponent,
    beforeLoad: () => {
      throw redirect({ to: r.to as never, replace: true })
    },
  }),
)

/* ── Sovereign-mode cloud legacy redirects (TC-090..092 / 2026-05-07) ─
 *
 * Sister set to LEGACY_CLOUD_REDIRECTS (which is mounted under the
 * mothership `/provision/$id/cloud` subtree). These are the SAME
 * redirects but rooted at sovereign-mode `/cloud/<legacy-path>`, so
 * deep-links / bookmarks / external links into a Sovereign console at
 * `console.<sov>/cloud/architecture`, `/cloud/compute`, etc. resolve
 * cleanly to the canonical `/cloud?view=...&kind=...` query shape
 * instead of TanStack Router's bare 404 page.
 *
 * Reuses LEGACY_CLOUD_REDIRECTS verbatim so the two redirect sets
 * cannot drift.
 */
const consoleLegacyCloudRedirectRoutes = LEGACY_CLOUD_REDIRECTS.map((r) =>
  createRoute({
    getParentRoute: () => consoleCloudRoute,
    path: r.path,
    component: NoopRedirectComponent,
    beforeLoad: () => {
      throw redirect({
        to: '/cloud' as never,
        search: r.search as never,
        replace: true,
      })
    },
  }),
)

/* ── Target-state /app/$deploymentId/* tree (qa-loop iter-6 Cluster-A) ──
 *
 * Per founder rule (`feedback_no_mvp_no_workarounds.md`): the iter-6
 * test matrix is the contract. Operator URLs must live under
 * `/app/$deploymentId/<feature>/<sub>` — `applications`, `resources`,
 * `rbac`, `users`, `blueprints`, `install`, `networking`,
 * `shells`, `organizations`, `settings`, plus mothership-level
 * `/app/dashboard` and `/app/install/*` (`/app/sre/compliance` only
 * redirects to the posture hub since CMP-053).
 *
 * These routes are mounted as ALIASES that re-use the canonical page
 * components from /provision/$deploymentId/* and /admin/* — there is
 * NO duplicated content. Pages whose feature isn't yet implemented
 * (Networking, Continuum, Resources Apply / Search / Pod logs) get
 * minimal stub pages under `pages/sovereign/stubs/` that mount the
 * canonical chrome + a section-title token; other Fix Authors will
 * grow them into full surfaces.
 *
 * Per docs/INVIOLABLE-PRINCIPLES.md #2 (no compromise) — the routes
 * use the same provisionAuthGuard the /provision/* tree uses, so the
 * auth contract is identical across both URL trees.
 */

// /app/dashboard already mounted under appRoute; nothing extra needed.

// /app/install + /app/install/$blueprintName — mothership marketplace
// install entry point (no deploymentId in URL — InstallPage falls back
// to useResolvedDeploymentId via /sovereign/self).
const appInstallRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/install',
  component: InstallPage,
})
const appInstallBlueprintRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/install/$blueprintName',
  component: () => {
    const { blueprintName } = appInstallBlueprintRoute.useParams() as { blueprintName: string }
    return <InstallPage preselectedBlueprint={blueprintName} />
  },
})

// /app/sre/compliance — the deleted mother-side compliance dashboard
// redirects to the posture hub (CMP-053, complianceRedirects.ts).
const appComplianceRedirectRoutes = complianceRedirectRoutes('app', () => appRoute)

// /app/$deploymentId — landing (re-uses AppsPage like /provision/$deploymentId).
const appDeploymentRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId',
  component: AppsPage,
  beforeLoad: provisionAuthGuard,
})

// /app/$deploymentId/applications — alias of AppsPage.
const appAppsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/applications',
  component: AppsPage,
  beforeLoad: provisionAuthGuard,
})

// /app/$deploymentId/applications/$componentId — alias of AppDetail.
const appAppDetailRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/applications/$componentId',
  component: AppDetail,
  beforeLoad: provisionAuthGuard,
})

// /app/$deploymentId/applications/$componentId/$tab — AppDetail with
// the matrix-asserted /compliance sub-path. AppDetail reads the active
// tab from useParams (already strict:false), so adding the $tab segment
// just lands on the right tab without a separate component.
const appAppDetailTabRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/applications/$componentId/$tab',
  component: AppDetail,
  beforeLoad: provisionAuthGuard,
})

// /app/$deploymentId/install + /app/$deploymentId/install/$blueprintName.
const appDeploymentInstallRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/install',
  component: InstallPage,
  beforeLoad: provisionAuthGuard,
})
const appDeploymentInstallBlueprintRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/install/$blueprintName',
  component: () => {
    const { blueprintName } = appDeploymentInstallBlueprintRoute.useParams() as {
      blueprintName: string
    }
    return <InstallPage preselectedBlueprint={blueprintName} />
  },
  beforeLoad: provisionAuthGuard,
})

// /app/$deploymentId/blueprints/{publish,curate}.
const appBlueprintsPublishRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/blueprints/publish',
  component: BlueprintPublishPage,
  beforeLoad: provisionAuthGuard,
})
const appBlueprintsCurateRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/blueprints/curate',
  component: BlueprintCuratePage,
  beforeLoad: provisionAuthGuard,
})

// /app/$deploymentId/users/{,new,$name}.
const appUsersListRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/users',
  component: UserAccessListPage,
  beforeLoad: provisionAuthGuard,
})
const appUsersNewRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/users/new',
  component: UserAccessEditPage,
  beforeLoad: provisionAuthGuard,
})
const appUsersEditRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/users/$name',
  component: UserAccessEditPage,
  beforeLoad: provisionAuthGuard,
})

// /app/$deploymentId/rbac/{grant,groups,roles,matrix,audit}.
const appRBACMultiGrantRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/rbac/grant',
  component: MultiGrantEditPage,
  beforeLoad: provisionAuthGuard,
})
const appRBACGroupsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/rbac/groups',
  component: GroupBrowserPage,
  beforeLoad: provisionAuthGuard,
})
const appRBACRolesRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/rbac/roles',
  component: RoleBrowserPage,
  beforeLoad: provisionAuthGuard,
})
const appRBACMatrixRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/rbac/matrix',
  component: AccessMatrixPage,
  beforeLoad: provisionAuthGuard,
})
const appRBACAuditRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/rbac/audit',
  component: AuditPage,
  beforeLoad: provisionAuthGuard,
})

// /app/$deploymentId/organizations/$orgId/members.
const appOrgMembersRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/organizations/$orgId/members',
  component: OrgMembersPage,
  beforeLoad: provisionAuthGuard,
})

// /app/$deploymentId/settings.
const appSettingsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/settings',
  component: SettingsPage,
  beforeLoad: provisionAuthGuard,
})

// /app/$deploymentId/networking{,/$slug} — qa-loop iter-11 Fix #48.
// The index route mounts at the bare `/networking` URL and the
// sub-route at `/networking/$slug` (policies | clustermesh | netbird |
// dmz | hubble). Both render the same NetworkingPage which dispatches
// on the URL slug.
const appNetworkingIndexRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/networking',
  component: NetworkingPage,
  beforeLoad: provisionAuthGuard,
})
const appNetworkingRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/networking/$slug',
  component: NetworkingPage,
  beforeLoad: provisionAuthGuard,
})

// /app/$deploymentId/continuum{,…} — REMOVED (desired-state switchover,
// 2026-11-07). Those stub pages were excluded from the Sovereign route tree
// (so they rendered "Not Found" there) and carried a second, imperative
// switchover/failback view. DR state lives in ONE place: Applications →
// <app> → Topology, where the Primary is a placement edit.

// /app/$deploymentId/resources/* — order matters: STATIC sub-paths
// (/apply, /search) must be registered BEFORE the dynamic $kind so
// TanStack resolves them first.
const appResourcesIndexRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/resources',
  component: ResourcesListPage,
  beforeLoad: provisionAuthGuard,
})
const appResourcesApplyRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/resources/apply',
  component: ResourcesApplyPage,
  beforeLoad: provisionAuthGuard,
})
const appResourcesSearchRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/resources/search',
  component: ResourcesSearchPage,
  beforeLoad: provisionAuthGuard,
})
const appResourcesKindRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/resources/$kind',
  component: ResourcesListPage,
  beforeLoad: provisionAuthGuard,
})
const appResourcesKindNsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/resources/$kind/$ns',
  component: ResourcesListPage,
  beforeLoad: provisionAuthGuard,
})
const appResourceDetailRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/resources/$kind/$ns/$name',
  component: ResourceDetailNoTabPage,
  beforeLoad: provisionAuthGuard,
})
// Pod-specific /logs sub-route (no $tab segment in target-state shape).
const appPodLogsRoute = createRoute({
  getParentRoute: () => appRoute,
  path: '/$deploymentId/resources/pods/$ns/$name/logs',
  component: PodLogsPage,
  beforeLoad: provisionAuthGuard,
})

const routeTree = rootRoute.addChildren([
  indexRoute,
  loginRoute,
  loginVerifyRoute,
  authCallbackRoute,
  signupRoute,
  forgotRoute,
  authHandoverRoute,
  authHandoverErrorRoute,
  appRoute.addChildren(
    // D17 PR G (2026-05-17 t136 bug fix): on Sovereign Console
    // (chroot, console.<sov-fqdn>), the `/app/$deploymentId` dynamic
    // route under appRoute catches `/app/bp-alloy` BEFORE the chroot's
    // `consoleAppDetailRoute` at `/app/$componentId` (under
    // consoleLayoutRoute), because appRoute.addChildren registers
    // earlier in the rootRoute children. TanStack matches by
    // declaration order on equally-specific dynamic routes, so the
    // Sovereign side rendered AppsPage (catalog grid) instead of
    // AppDetail. Founder caught on t136: "/app/bp-alloy still shows
    // catalog like view, individual pages are not opening".
    //
    // Fix: filter the children list to exclude the mother-only
    // `/$deploymentId` catch-alls when running on Sovereign mode. The
    // routes are defined at module load and DETECTED_MODE.mode never
    // flips during a page lifetime, so this is safe to evaluate once
    // at routeTree build time.
    DETECTED_MODE.mode === 'sovereign'
      ? [
          // Sovereign-mode appRoute children — EXCLUDES every
          // mother-only `/$deploymentId/*` route so the chroot's
          // consoleAppDetailRoute at `/app/$componentId` can claim
          // `/app/bp-alloy` etc. The few mother-only static paths
          // still listed here are no-ops on Sovereign (the beforeLoad
          // on each redirects to the per-Sovereign equivalent).
          dashboardRoute,
        ]
      : [
          dashboardRoute,
          crossSovApplicationsRoute,
          fleetTreemapRoute,
          // qa-loop iter-6 Cluster-A — target-state /app/* routes.
          // STATIC paths first so TanStack resolves them before the
          // dynamic $deploymentId catch-all.
          appInstallRoute,
          appInstallBlueprintRoute,
          ...appComplianceRedirectRoutes,
          // /app/$deploymentId tree.
          appDeploymentRoute,
          appAppsRoute,
          appAppDetailRoute,
          appAppDetailTabRoute,
          appDeploymentInstallRoute,
          appDeploymentInstallBlueprintRoute,
          appBlueprintsPublishRoute,
          appBlueprintsCurateRoute,
          appUsersListRoute,
          appUsersNewRoute,
          appUsersEditRoute,
          appRBACMultiGrantRoute,
          appRBACGroupsRoute,
          appRBACRolesRoute,
          appRBACMatrixRoute,
          appRBACAuditRoute,
          appOrgMembersRoute,
          appSettingsRoute,
          appNetworkingIndexRoute,
          appNetworkingRoute,
          // Resources — static sub-paths first.
          appResourcesApplyRoute,
          appResourcesSearchRoute,
          appResourcesIndexRoute,
          appResourcesKindRoute,
          appResourcesKindNsRoute,
          appPodLogsRoute,
          appResourceDetailRoute,
        ],
  ),
  wizardLayoutRoute.addChildren([wizardRoute]),
  successRoute,
  deploymentsListRoute,
  provisionRoute,
  provisionAppRoute,
  // #3601 — static /catalog index BEFORE /catalog/$blueprintName.
  provisionCatalogRoute,
  provisionCatalogDetailRoute,
  provisionInstallRoute,
  provisionInstallBlueprintRoute,
  provisionJobsRoute,
  provisionJobsTimelineRoute,
  provisionJobsScheduleRoute,
  provisionJobDetailRoute,
  provisionDashboardRoute,
  provisionDecommissionRoute,
  provisionCloudRoute.addChildren(legacyCloudRedirectRoutes),
  provisionResourceDetailRoute,
  provisionInfrastructureRoute.addChildren([
    provisionInfrastructureIndexRoute,
    ...infraLegacyRedirectRoutes,
  ]),
  provisionUsersListRoute,
  provisionUsersNewRoute,
  provisionUsersEditRoute,
  // EPIC-3 (#1098) slice U1+U3+U4 — multi-grant editor + group/role browsers.
  provisionRBACMultiGrantRoute,
  provisionRBACGroupsRoute,
  provisionRBACRolesRoute,
  // EPIC-3 (#1098) slice U5-U8 — member views (per-org members,
  // access matrix, audit trail). U5 (per-app Members tab) is mounted
  // inside AppDetail and so doesn't appear here.
  provisionRBACMatrixRoute,
  provisionRBACAuditRoute,
  provisionOrgMembersRoute,
  // EPIC-2 (#1097) slice P — Blueprint publishing + Curate routes.
  provisionBlueprintsPublishRoute,
  provisionBlueprintsCurateRoute,
  provisionSettingsRoute,
  provisionNotificationsRoute,
  // The deleted compliance dashboards' mother-side addresses (CMP-053).
  ...adminComplianceRedirectRoutes,
  legacyProvisionRoute,
  designsRoute,
  designsJobsDepsVizRoute,
  sovereigntyPreviewRoute,
  consoleLayoutRoute.addChildren([
    consoleDashboardRoute,
    consoleAppsRoute,
    consoleAppDetailRoute,
    consoleAppDetailTabRoute,
    consoleAppConsoleRoute,
    consoleAppConsoleViewRoute,
    // #3601 — static /catalog index BEFORE /catalog/$blueprintName so the
    // literal segment wins on a bare /catalog visit.
    consoleCatalogRoute,
    consoleCatalogDetailRoute,
    consoleInstallRoute,
    consoleInstallBlueprintRoute,
    consoleJobsRoute,
    consoleJobsTimelineRoute,
    consoleJobsScheduleRoute,
    consoleJobDetailRoute,
    consoleCloudRoute.addChildren(consoleLegacyCloudRedirectRoutes),
    consoleResourceDetailRoute,
    consoleUsersRoute,
    consoleUsersNewRoute,
    consoleUsersEditRoute,
    // EPIC-3 (#1098) slice U1+U3+U4 — RBAC management chroot routes.
    consoleRBACMultiGrantRoute,
    consoleRBACGroupsRoute,
    consoleRBACRolesRoute,
    // EPIC-3 (#1098) slice U5-U8 — RBAC member views chroot routes.
    consoleRBACMatrixRoute,
    consoleRBACAuditRoute,
    consoleOrgMembersRoute,
    // EPIC-2 (#1097) slice P — Blueprint publishing + Curate chroot routes.
    consoleBlueprintsPublishRoute,
    consoleBlueprintsCurateRoute,
    consoleSettingsRoute,
    // Organization-admin people surfaces — live until the org-detail users/roles
    // tabs land on the #3378 chain (then /org/users + /org/roles redirect).
    consoleOrgUsersRoute,
    consoleOrgRolesRoute,
    // The deleted compliance dashboards' console addresses (CMP-053).
    ...consoleComplianceRedirectRoutes,
    consolePostureRoute,
    consolePostureReadinessRoute,
    consolePostureRuntimeRoute,
    consolePostureVulnerabilitiesRoute,
    consolePostureHardeningRoute,
    consolePostureNetworkSecretsRoute,
    consolePostureDecisionsRoute,
    consolePostureClustersRoute,
    consolePosturePoliciesRoute,
    consolePostureFrameworksRoute,
    consolePostureFrameworkRoute,
    consolePostureHistoryRoute,
    consolePostureResilienceRoute,
    consoleAccessTargetsRoute,
    consoleAccessRequestsRoute,
    consoleAccessMineRoute,
    consoleAccessSessionListRoute,
    consoleAccessSessionReviewRoute,
    consoleMachineOpsWindowsRoute,
    consoleMachineOpsPatchPoliciesRoute,
    consoleMachineOpsScanPoliciesRoute,
    consoleMachineOpsBaselinesRoute,
    consoleMachineOpsRunsRoute,
    consoleMachineOpsSourcesRoute,
    consoleMachineOpsWorkersRoute,
    consoleMachineOpsTestScopesRoute,
    consoleMigrationSourcesRoute,
    consoleMigrationPlansRoute,
    consoleMigrationPlanRoute,
    consoleMigrationMigrationsRoute,
    consoleMigrationMigrationRoute,
    consoleOpsIncidentsRoute,
    consoleOpsIncidentRoute,
    consoleOpsJudgementsRoute,
    consoleNotificationsRoute,
    // Organizations menu (issue #3378) — ONE menu replacing BSS+OSS.
    // Directory (parent-first) + internal door + moved billing/domains
    // pages + the legacy-URL redirect map (every /bss*, /org/*,
    // /parent-domains path keeps resolving).
    consoleOrganizationsRoute,
    consoleOrganizationsNewRoute,
    consoleOrganizationDetailRoute,
    consoleOrgDomainsRoute,
    ...consoleOrgCommerceRoutes,
    // Billing menu (#4196) — top-level /billing/* native sections.
    consoleBillingIndexRoute,
    consoleBillingVouchersRoute,
    consoleBillingOrdersRoute,
    consoleBillingRevenueRoute,
    ...consoleOrganizationsRedirectRoutes,
  ]),
])

// basepath is resolved at runtime (see top of file).
// Catalyst-Zero (contabo): '/sovereign' — browser URL has /sovereign prefix.
// Sovereign clusters: '/' — served at the domain root.
//
// notFoundMode 'root': every unknown address, at any depth, gets the one
// NotFoundPage of the root route, which brings the signed-in frame itself.
// The default ('fuzzy') picks the nearest matching parent instead.
export const router = createRouter({ routeTree, basepath, notFoundMode: 'root' })

declare module '@tanstack/react-router' {
  interface Register {
    router: typeof router
  }
}
