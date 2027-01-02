/**
 * catalog.api.ts — typed REST client wrappers for the catalyst-catalog
 * proxy hop on catalyst-api (EPIC-2 slice I, #1097).
 *
 * Wire path:
 *
 *   browser ──/api/v1/sovereigns/{id}/catalog/...──▶ catalyst-api ──▶ catalyst-catalog
 *
 * The proxy is the only sanctioned path from the UI: catalyst-catalog
 * runs behind the catalyst-api Cilium-Gateway HTTPRoute (per slice L's
 * DESIGN.md §"Auth model"). A direct browser-to-catalog call would
 * force CORS + duplicate token-handling for no architectural gain.
 *
 * For slice I we ship the install + preview endpoints, plus the
 * catalog list/get/get-by-version endpoints under the same /sovereigns/{id}
 * path. catalyst-api exposes:
 *
 *   GET  /api/v1/catalog                         — list (per slice L)
 *   GET  /api/v1/catalog/{name}                  — get
 *   GET  /api/v1/catalog/{name}/versions/{ver}   — get version
 *   POST /api/v1/sovereigns/{id}/applications              — install
 *   POST /api/v1/sovereigns/{id}/applications/preview      — preview
 *   GET  /api/v1/sovereigns/{id}/applications/{name}/status — status
 *
 * Per docs/INVIOLABLE-PRINCIPLES.md #4 every URL derives from
 * `API_BASE` so the contabo strip-sovereign / direct-Sovereign
 * distinction is resolved at config-time, not in components.
 */

import type { ObjectStatus } from './objectStatus'
import { API_BASE, BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'
import { recordCommitted, type CommittedChange } from './liveApps'

/* ── Wire types ──────────────────────────────────────────────────── */

export type CatalogOrigin = 1 | 2 | 3
export type CatalogSource = 'public' | 'sovereign' | 'org-private'

/**
 * BlueprintCard mirrors `Blueprint.spec.card` per the CRD shape.
 */
export interface BlueprintCard {
  title: string
  summary?: string
  description?: string
  tagline?: string
  icon?: string
  /**
   * #3668 — theme-aware icons sourced from the blueprint IaC
   * (`spec.card.iconLight` / `iconDark`). The Go API emits these as
   * `iconLight` / `iconDark` (CatalogBlueprintCard). The console resolves
   * the IaC icon FIRST (theme-aware), then the build-time vendored asset,
   * then the letter-mark — so an admin edit to the icon actually renders
   * (it previously round-tripped to storage but never to the screen).
   */
  iconLight?: string
  iconDark?: string
  category?: string
  family?: string
  tags?: string[]
  license?: string
  docs?: string
}

/**
 * BlueprintPlacement mirrors the placement-schema subset surfaced on
 * each catalog item.
 */
export interface BlueprintPlacement {
  modes?: string[]
  default?: string
  minRegions?: number
  maxRegions?: number
}

/**
 * CatalogItem — wire shape returned by `GET /api/v1/catalog`. Mirrors
 * `core/services/catalyst-catalog/internal/source.Blueprint`.
 *
 * `raw` is populated only by the per-version endpoint
 * (`GET /api/v1/catalog/{name}/versions/{version}`) — that's the one
 * the install flow uses to pull `spec.configSchema` for the auto-form.
 */
export interface CatalogItem {
  name: string
  version: string
  visibility?: string
  card: BlueprintCard
  placementSchema?: BlueprintPlacement
  upgradeFrom?: string[]
  upgradeBlocks?: string[]
  origin: CatalogOrigin
  source: CatalogSource
  org?: string
  raw?: Record<string, unknown>
}

export interface CatalogListResponse {
  items: CatalogItem[]
}

export interface CatalogVersionsResponse {
  name: string
  versions: { version: string; origin: string; org?: string }[]
  upgradeMatrix: Record<string, string[]>
}

/* ── Endpoint helpers ────────────────────────────────────────────── */

function catalogBase(): string {
  return `${API_BASE}/v1/catalog`
}

function applicationsBase(sovereignId: string): string {
  return `${API_BASE}/v1/sovereigns/${encodeURIComponent(sovereignId)}/applications`
}

/**
 * Who reads or changes one Application. A Sovereign session uses
 * /sovereigns/{id}/applications/{name}; an Organization session
 * (useConsoleScope().orgScoped — console.<org>.<pool>) is refused there
 * by the API's OrgScopeGuard and manages its OWN Applications under
 * /org/applications/{name}, where the API fixes the namespace to the
 * caller's Organization (so no ?namespace= is sent).
 */
export interface ApplicationScope {
  orgScoped?: boolean
}

/** URL of one Application's route: `suffix` is '' | '/status' | '/upgrade/preview' | … */
export function applicationUrl(
  sovereignId: string,
  name: string,
  suffix: string,
  params: URLSearchParams,
  scope: ApplicationScope = {},
): string {
  if (scope.orgScoped) {
    params.delete('namespace')
    const qs = params.toString()
    return `${API_BASE}/v1/org/applications/${encodeURIComponent(name)}${suffix}${qs ? '?' + qs : ''}`
  }
  const qs = params.toString()
  return `${applicationsBase(sovereignId)}/${encodeURIComponent(name)}${suffix}${qs ? '?' + qs : ''}`
}

/**
 * Request headers of one Application's route. The Organization route
 * resolves the caller's own Organization from X-Tenant-Host (the API answers
 * 400 tenant-required without it), so an Organization session sends the
 * page's host, as the Apps grid (AppsPage) and org.api.ts do.
 */
export function applicationHeaders(
  headers: Record<string, string>,
  scope: ApplicationScope = {},
): Record<string, string> {
  if (!scope.orgScoped) return headers
  return { ...headers, 'X-Tenant-Host': typeof window !== 'undefined' ? window.location.host : '' }
}

/* ── REST calls (catalog read) ───────────────────────────────────── */

export async function listCatalog(opts: { org?: string } = {}): Promise<CatalogListResponse> {
  const params = new URLSearchParams()
  if (opts.org) params.set('org', opts.org)
  const qs = params.toString()
  const url = `${catalogBase()}${qs ? '?' + qs : ''}`
  const res = await authedFetch(url, { headers: { Accept: 'application/json' } })
  if (!res.ok) {
    throw new Error(`catalog list: HTTP ${res.status}`)
  }
  return res.json()
}

export async function getCatalogItem(name: string): Promise<CatalogItem> {
  const url = `${catalogBase()}/${encodeURIComponent(name)}`
  const res = await authedFetch(url, { headers: { Accept: 'application/json' } })
  if (!res.ok) {
    throw new Error(`catalog get: HTTP ${res.status}`)
  }
  return res.json()
}

/**
 * #3668 §5D — the full-CR catalog IaC editor save. Commits the WHOLE
 * blueprint.yaml the admin edited (spec.source / manifests / sso /
 * placementSchema / endpoints / shareable / contextSchema — fields the
 * 7-field card form can never touch) to the SAME catalog-sovereign Gitea
 * file the card-edit path writes, via `PUT /api/v1/catalog/{name}/iac`. The
 * git write is the success criterion: a non-2xx means the IaC source did not
 * accept it, so the editor must surface the failure (never a false "Saved").
 */
export interface CatalogIaCEditResponse {
  slug: string
  path: string
  committed: boolean
  reason?: string
}

export async function saveCatalogBlueprintIaC(
  name: string,
  blueprintYaml: string,
): Promise<CatalogIaCEditResponse> {
  const url = `${catalogBase()}/${encodeURIComponent(name)}/iac`
  const res = await authedFetch(url, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
    body: JSON.stringify({ blueprintYaml }),
  })
  const detail = await res.text().catch(() => '')
  if (!res.ok) {
    throw new Error(`catalog IaC edit: HTTP ${res.status} ${detail}`.trim())
  }
  try {
    return JSON.parse(detail) as CatalogIaCEditResponse
  } catch {
    return { slug: name.replace(/^bp-/, ''), path: '', committed: true }
  }
}

/**
 * getCatalogBlueprintIaC — read the CURRENTLY-COMMITTED
 * catalog-sovereign/<repo>/blueprint.yaml via `GET /api/v1/catalog/{name}/iac`,
 * the source of truth the PUT save writes (#5124). The Edit-IaC editor seeds
 * from this so committing never silently reverts card-form edits already in the
 * committed file. Returns `null` on 404 (nothing committed yet) or any transport
 * error so the caller can fall back to its store `raw` — the seed is then never
 * WORSE than today, only better when a committed file exists.
 */
export async function getCatalogBlueprintIaC(name: string): Promise<string | null> {
  const url = `${catalogBase()}/${encodeURIComponent(name)}/iac`
  try {
    const res = await authedFetch(url, { headers: { Accept: 'application/json' } })
    if (!res.ok) {
      return null
    }
    const body = (await res.json()) as { blueprintYaml?: string }
    return typeof body.blueprintYaml === 'string' && body.blueprintYaml.length > 0
      ? body.blueprintYaml
      : null
  } catch {
    return null
  }
}

export async function getCatalogVersions(name: string): Promise<CatalogVersionsResponse> {
  const url = `${catalogBase()}/${encodeURIComponent(name)}/versions`
  const res = await authedFetch(url, { headers: { Accept: 'application/json' } })
  if (!res.ok) {
    throw new Error(`catalog versions: HTTP ${res.status}`)
  }
  return res.json()
}

export async function getCatalogItemVersion(name: string, version: string): Promise<CatalogItem> {
  const url = `${catalogBase()}/${encodeURIComponent(name)}/versions/${encodeURIComponent(version)}`
  const res = await authedFetch(url, { headers: { Accept: 'application/json' } })
  if (!res.ok) {
    throw new Error(`catalog get-version: HTTP ${res.status}`)
  }
  return res.json()
}

/* ── G117.2 #2741 — Blueprint-class drill-down ────────────────────── */

/**
 * GET /catalyst/v1/catalog/{blueprint}/instances → ApplicationInstanceSummary[].
 * The wire envelope type `ListBlueprintInstancesResponse` is declared
 * below alongside `ApplicationInstanceSummary` (line ~748); this fn
 * unwraps the `items` field for callers that just want the list.
 */
export async function listBlueprintInstancesByName(
  blueprint: string,
  opts: { org?: string } = {},
): Promise<ApplicationInstanceSummary[]> {
  const bare = blueprint.replace(/^bp-/, '')
  const params = new URLSearchParams()
  if (opts.org) params.set('org', opts.org)
  const qs = params.toString()
  // The /catalyst/v1/... route group is registered WITHOUT the /api/
  // prefix at cmd/api/main.go:1412 (HandleListBlueprintInstances). Use
  // BASE (not API_BASE) so we don't ship /api/catalyst/v1/... which chi
  // doesn't match and which returns 404 (caught live on hw86 walk
  // 2026-06-03 after #2876 deploy — CatalogDetail's instancesQuery
  // surfaced the 404 in the rendered error state).
  const url = `${BASE}catalyst/v1/catalog/${encodeURIComponent(bare)}/instances${qs ? '?' + qs : ''}`
  const res = await authedFetch(url, { headers: { Accept: 'application/json' } })
  if (!res.ok) {
    throw new Error(`listBlueprintInstancesByName: HTTP ${res.status}`)
  }
  const body = (await res.json()) as ListBlueprintInstancesResponse
  return body.items ?? []
}

/* ── REST calls (install + preview + status) ─────────────────────── */

/**
 * ApplicationInstallRequest mirrors the catalyst-api wire shape per
 * EPIC-2 brief §I3.
 */
export interface ApplicationInstallRequest {
  blueprintRef: { name: string; version: string }
  name: string
  organizationRef: string
  environmentRef: string
  parameters?: Record<string, unknown>
  placement: { mode: string; regions: string[] }
}

/**
 * ApplicationInstallResponse — body of 201 Created. A 202 (the change is
 * committed to Git and not applied yet: the intent routes of CTL-162)
 * answers the name and namespace of its Application target, the change
 * identifier and state "committed", and no uid: the object does not exist yet.
 */
export interface ApplicationInstallResponse {
  name: string
  namespace: string
  uid?: string
  status?: Record<string, unknown>
  changeId?: string
  state?: string
}

/** ApplicationStatusResponse — body of GET status. */
export interface ApplicationStatusResponse {
  name: string
  namespace: string
  phase?: string
  /** ADR-0015 D7 — statusOf(object), incl. perRegion[]. */
  objectStatus?: ObjectStatus
  status?: Record<string, unknown>
  /**
   * #3599 — the create-time placement projected from the Application
   * CR's spec so the Topology tab reflects it without waiting for the
   * controller to populate status.placement.
   *
   * `placement` is DUAL-FORM, exactly as `Application.spec.placement` is
   * (#3373): the posture STRING on its own, or the #3969 object
   * `{mode, vcluster, regions, clusters, targets, ownedDependencies}`.
   *
   * This type said `string` while the endpoint really did flatten the
   * object form to a posture token — so it was accurate, and the pair of
   * them silently made the Topology tab's `spec.placement.targets` read
   * (its rung 2, the DESIRED placement an operator just Saved) unreachable
   * (UAT row 16). Both sides now carry the CR's real shape; consumers must
   * branch on `typeof`, which TopologyTab already does.
   */
  spec?: {
    placement?: string | Record<string, unknown>
    regions?: string[]
    environmentRef?: string
    blueprintRef?: { name?: string; version?: string }
  }
}

/**
 * ApplicationDetailResponse — body of GET
 * /sovereigns/{id}/applications/{name}. Lifts the same fields the
 * Sovereign Console's AppDetail page reads in one round-trip:
 * identity + spec + roll-up status. Stable shape so the matrix-asserted
 * contract (TC-068, TC-095, TC-106) and the SPA's
 * findApplicationByName fallback consume the same JSON without
 * per-caller post-processing.
 *
 * qa-loop iter-11 Fix #45 Cluster-C.
 */
export interface ApplicationDetailResponse {
  name: string
  namespace: string
  blueprint?: string
  version?: string
  environmentRef?: string
  placement?: string
  regions?: string[]
  parameters?: Record<string, unknown>
  phase?: string
  primaryRegion?: string
  giteaRepo?: string
  lastReconciledAt?: string
  conditions: Array<Record<string, unknown>>
  regionStatuses?: Array<Record<string, unknown>>
  installedBlueprint?: Record<string, unknown>
  /**
   * Family B (2026-05-17 t10 founder bugs C4-005/007): Actual K8s
   * install location + label selector. Use these for ResourcesTab /
   * LogsTab queries instead of guessing "default" + `instance=<name>`.
   * Backend populates from HR `spec.targetNamespace` / `spec.releaseName`
   * / chart name (bootstrap-kit) or Application CR `spec.targetNamespace`
   * (wizard installs).
   */
  targetNamespace?: string
  releaseName?: string
  installLabelSelector?: string
  /**
   * Family B (C4-004): true when synthesised from a HelmRelease with
   * no companion Application CR — i.e. bootstrap-kit installs that
   * are NOT expected to exist in /catalog/apps/<slug>. The SPA uses
   * this to render the publish chip as "Bootstrap blueprint (not in
   * marketplace)" instead of "Catalog status unavailable".
   */
  bootstrap?: boolean
  /**
   * ADR-0015 D7 — the ONE status contract: catalyst-api statusOf(object)
   * read off the object's own conditions, rendered verbatim by
   * StatusBadge/StatusReason. Replaces the deleted hrReady/phaseFromCR
   * overlay telemetry. Absent => the console renders "Unknown".
   */
  objectStatus?: ObjectStatus
  /**
   * G90 (2026-06-01, founder UX gap on hw86): front-door URL the
   * operator clicks to open this installed Application in a new browser
   * tab with their Keycloak SSO session active. Backend resolves by
   * joining (targetNamespace, releaseName) against the cluster's
   * HTTPRoute set; empty when the app has no externally-exposed route
   * (controllers, operators, internal components). FE renders an
   * "External URL" row on AppDetail Overview when non-empty.
   */
  externalURL?: string
  /**
   * G117.4 #2743 AC3 (2026-06-03): Application CR's metadata.uid.
   * Required by catalyst-api `GET /catalyst/v1/apps/{uid}/launch-url`
   * (per endpoint_handler.go:529 HandleGetLaunchURL — findApplicationByUID).
   * Backend MUST populate this from `obj.GetUID()` on the GET-Application
   * response so the FE's Launch button can mint a silent-SSO URL with
   * `prompt=none&kc_idp_hint=catalyst-pin`. Empty/undefined → FE falls
   * back to the legacy `externalURL` direct link.
   */
  uid?: string
  /**
   * #3370 — Contexts on a SHAREABLE instance (the first-class child
   * entities consumer applications occupy), projected generically from
   * the instance's declared IaC values per the Blueprint's
   * contextSchema. Drives the AppDetail Contexts tab; absent for
   * non-shareable blueprints.
   */
  contexts?: InstanceContext[]
  /**
   * #3370 — consumer-side backing edges: which instance this
   * Application depends on and which Context it occupies there
   * (`Depends on: shared-pg / db:gitea`). From the Application CR's
   * spec.dependsOn, or derived from the Flux HR dependsOn graph for
   * bootstrap consumers.
   */
  dependsOn?: AppDependsOn[]
}

/** Mirrors the Go `dependsOnDetail` (#3370). */
export interface AppDependsOn {
  instance: string
  namespace?: string
  /** The occupied Context as `<kind>/<name>` (e.g. db/gitea). */
  context?: string
}

/**
 * G117.4 #2743 AC3 — response body of GET
 * /catalyst/v1/apps/{uid}/launch-url[?endpoint=<name>]. Backend appends
 * `prompt=none&kc_idp_hint=catalyst-pin` so the operator lands inside
 * the app without a Keycloak login form (silent-SSO budget &lt;500ms per
 * locked decision #3). 60s expiry.
 */
export interface LaunchURLResponse {
  url: string
  expiresAt: string
  endpoint: string
}

/**
 * What the launch route answered: the address, or the code of its refusal
 * ('' when the answer carries none).
 */
export type LaunchAnswer = { launch: LaunchURLResponse } | { refused: string }

/**
 * The refusal of an application whose address is the one of an Organization,
 * when the request names none (api/internal/launchapp, CodeOrganizationRequired).
 */
export const ORGANIZATION_REQUIRED = 'organization-required'

/** PreviewManifest — one rendered file in the preview output. */
export interface PreviewManifest {
  path: string
  content: string
}

/**
 * ApplicationPreviewResponse — body of POST .../applications/preview.
 *
 * EPIC-2 T (topology editor) reuses this contract for "preview before
 * topology change". The shape is intentionally future-proof: `diff`
 * may be empty when no current state exists, and `warnings` carries
 * non-fatal advisory messages.
 */
export interface ApplicationPreviewResponse {
  manifests: PreviewManifest[]
  diff: string
  blueprint: { name: string; version: string }
  warnings: string[]
}

/** Refusals whose detail is a sentence for the person who ordered (planstorage.go writes the last two). */
const WRITTEN_REFUSALS = ['invalid-parameters', 'plan-storage-exceeded', 'plan-storage-unknown']

/** The sentence the API wrote for the person who ordered, when a value was refused. */
function refusalOf(body: string): string | undefined {
  try {
    const answer = JSON.parse(body) as { error?: string; detail?: string }
    return WRITTEN_REFUSALS.includes(answer.error ?? '') && answer.detail ? answer.detail : undefined
  } catch {
    return undefined // not the API's JSON: the caller shows the answer as it came
  }
}

export async function installApplication(
  sovereignId: string,
  body: ApplicationInstallRequest,
): Promise<ApplicationInstallResponse> {
  const res = await authedFetch(applicationsBase(sovereignId), {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
    body: JSON.stringify(body),
  })
  if (!res.ok) {
    const detail = await res.text().catch(() => '')
    throw new Error(refusalOf(detail) ?? `install: HTTP ${res.status} ${detail}`)
  }
  if (res.status === 202) {
    // CTL-360 — the row shows at once with the chip "Committed"
    // until the Application arrives on the state stream.
    const change = (await res.json()) as CommittedChange
    recordCommitted(change, { name: body.name, blueprint: body.blueprintRef.name, environment: body.environmentRef })
    const app = (change.targets ?? []).find((t) => t.kind === 'Application' && t.name === body.name)
    return { name: body.name, namespace: app?.namespace ?? '', changeId: change.changeId, state: change.state }
  }
  return res.json()
}

export async function previewApplication(
  sovereignId: string,
  body: ApplicationInstallRequest,
): Promise<ApplicationPreviewResponse> {
  const res = await authedFetch(`${applicationsBase(sovereignId)}/preview`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
    body: JSON.stringify(body),
  })
  if (!res.ok) {
    const detail = await res.text().catch(() => '')
    throw new Error(refusalOf(detail) ?? `preview: HTTP ${res.status} ${detail}`)
  }
  return res.json()
}

/**
 * getApplication — fetch full Application detail by name.
 * Returns null on 404 (not-an-error in the SPA-fallback context).
 * qa-loop iter-11 Fix #45 Cluster-C.
 */
export async function getApplication(
  sovereignId: string,
  name: string,
  namespace?: string,
  scope: ApplicationScope = {},
): Promise<ApplicationDetailResponse | null> {
  const params = new URLSearchParams()
  if (namespace) params.set('namespace', namespace)
  const url = applicationUrl(sovereignId, name, '', params, scope)
  const res = await authedFetch(url, { headers: applicationHeaders({ Accept: 'application/json' }, scope) })
  if (res.status === 404) return null
  if (!res.ok) {
    throw new Error(`getApplication: HTTP ${res.status}`)
  }
  return res.json()
}

/**
 * G117.4 #2743 AC3 — fetch a one-shot silent-SSO Launch URL for an
 * installed Application instance. Returns null on 404 / 409 (sso-not-
 * enabled) / 503 (cluster-unavailable) so callers can gracefully fall
 * back to the legacy `externalURL` direct link without surfacing a
 * scary error toast for the common no-SSO case (controllers, scaffolds).
 * Throws on other 4xx/5xx so genuine network/auth issues surface.
 */
export async function getLaunchURL(
  uid: string,
  endpoint?: string,
): Promise<LaunchURLResponse | null> {
  const answer = await getLaunchAnswer(uid, endpoint)
  return 'launch' in answer ? answer.launch : null
}

/**
 * The same read with the refusal kept: a page that has to say WHY there is no
 * address needs the code that getLaunchURL folds into null.
 */
export async function getLaunchAnswer(uid: string, endpoint?: string): Promise<LaunchAnswer> {
  const qs = endpoint ? `?endpoint=${encodeURIComponent(endpoint)}` : ''
  // G117.4 #2878-followup (2026-06-03): the /catalyst/v1/... route group
  // is registered at cmd/api/main.go:1410 (HandleGetLaunchURL) WITHOUT
  // the /api/ prefix. `${API_BASE}/...` produces /api/catalyst/v1/...
  // which chi 404s — getLaunchURL then returns null per the 404 branch
  // below, and LaunchButton falls through to fallbackURL with NO
  // prompt=none&kc_idp_hint=catalyst-pin appended. Caught live on hw86
  // 2026-06-03 via authenticated Playwright walk: API returned the
  // correct silent-SSO URL when called WITHOUT /api/ prefix, but the
  // bundle was calling /api/catalyst/v1/.../launch-url which 404'd.
  // Mirrors the PR #2878 fix for listBlueprintInstancesByName.
  const url = `${BASE}catalyst/v1/apps/${encodeURIComponent(uid)}/launch-url${qs}`
  const res = await authedFetch(url, { headers: { Accept: 'application/json' } })
  if (res.status === 404 || res.status === 409 || res.status === 503) {
    const body = (await res.json().catch(() => null)) as { code?: unknown } | null
    return { refused: typeof body?.code === 'string' ? body.code : '' }
  }
  if (!res.ok) {
    throw new Error(`getLaunchURL: HTTP ${res.status}`)
  }
  return { launch: (await res.json()) as LaunchURLResponse }
}

export async function getApplicationStatus(
  sovereignId: string,
  name: string,
  namespace?: string,
  scope: ApplicationScope = {},
): Promise<ApplicationStatusResponse> {
  const params = new URLSearchParams()
  if (namespace) params.set('namespace', namespace)
  const url = applicationUrl(sovereignId, name, '/status', params, scope)
  const res = await authedFetch(url, { headers: applicationHeaders({ Accept: 'application/json' }, scope) })
  if (!res.ok) {
    throw new Error(`status: HTTP ${res.status}`)
  }
  return res.json()
}

/**
 * RuntimePlacementResponse — #3982: the REAL placement targets derived
 * from where the component's workloads actually run, across BOTH region
 * clusters the catalyst-api holds in k8scache. Body of GET
 * /sovereigns/{id}/applications/{name}/placement.
 *
 * `targets[]` is the #3969 PlacementTarget shape (region × cluster ×
 * vCluster × role Primary|Standby, standby type Hot|Cold). The FE feeds it
 * straight into `derivePattern` so the Topology tab renders the TRUE
 * pattern (active-active for grafana/keycloak across 2 regions,
 * active-hot-standby for a CNPG pair, singleton ONLY for a genuinely
 * single-region component). Works for bootstrap HelmReleases (no
 * Application CR) AND Application-CR installs because it keys on live Pods.
 */
export interface RuntimePlacementResponse {
  targets: Array<{
    region: string
    cluster: string
    vcluster?: string
    role: 'Primary' | 'Standby'
    standbyType?: 'Hot' | 'Cold'
  }>
  derivedFromRuntime: boolean
}

/**
 * getApplicationPlacement — #3982. Fetch the runtime-derived placement
 * targets for a component. Generic across every component the Topology tab
 * renders. Returns null on any non-OK status so the caller can fall back to
 * the legacy spec/status projection without throwing (the endpoint 200s
 * with empty targets when the data plane is unavailable, so a thrown error
 * here means a genuine transport failure).
 */
export async function getApplicationPlacement(
  sovereignId: string,
  name: string,
  namespace?: string,
): Promise<RuntimePlacementResponse | null> {
  const params = new URLSearchParams()
  if (namespace) params.set('namespace', namespace)
  const qs = params.toString()
  const url = `${applicationsBase(sovereignId)}/${encodeURIComponent(name)}/placement${qs ? '?' + qs : ''}`
  const res = await authedFetch(url, { headers: { Accept: 'application/json' } })
  if (!res.ok) return null
  return res.json()
}

/* ── EPIC-2 Slice T+O+P (#1097) — update / delete / topology /
 *      upgrade / publish / curate ────────────────────────────────── */

/**
 * ApplicationUpdateRequest — partial body of PUT
 * /api/v1/sovereigns/{id}/applications/{name}.
 *
 * All fields optional; missing fields leave the existing value
 * unchanged. The server enforces topology safety rules (active-active →
 * single-region requires `?force=true`).
 */
export interface ApplicationUpdateRequest {
  blueprintRef?: { name?: string; version: string }
  parameters?: Record<string, unknown>
  /**
   * #3969 — the placement desired state. `targets[]` is the canonical
   * shape (region × cluster × vCluster × role Primary|Standby, standby
   * type Hot|Cold) plus per-owned-dep cascade overrides. `mode`/`regions`
   * remain accepted for back-compat with older clients; the server projects
   * whichever is present. The pattern is DERIVED, never sent.
   */
  placement?: {
    mode?: string
    regions?: string[]
    targets?: Array<{
      region: string
      cluster: string
      vcluster?: string
      role: 'Primary' | 'Standby'
      standbyType?: 'Hot' | 'Cold'
    }>
    ownedDependencies?: Array<{ name: string; follow: boolean }>
  }
}

export interface ApplicationUpdateResponse {
  name: string
  namespace: string
  uid: string
  status?: Record<string, unknown>
}

/**
 * DELETE answer. `status` is "uninstalling" (HTTP 202, deleted:false —
 * the application-controller still holds the object while it removes it
 * from every region; read the status route for progress), "deleted"
 * (HTTP 200, the object is gone) or "already-deleted".
 */
export interface ApplicationDeleteResponse {
  name: string
  namespace: string
  message: string
  status?: 'uninstalling' | 'deleted' | 'already-deleted'
  deleted?: boolean
  phase?: string
}

export async function updateApplication(
  sovereignId: string,
  name: string,
  body: ApplicationUpdateRequest,
  opts: { namespace?: string; force?: boolean } & ApplicationScope = {},
): Promise<ApplicationUpdateResponse> {
  const params = new URLSearchParams()
  if (opts.namespace) params.set('namespace', opts.namespace)
  if (opts.force) params.set('force', 'true')
  const url = applicationUrl(sovereignId, name, '', params, opts)
  const res = await authedFetch(url, {
    method: 'PUT',
    headers: applicationHeaders({ 'Content-Type': 'application/json', Accept: 'application/json' }, opts),
    body: JSON.stringify(body),
  })
  if (!res.ok) {
    const detail = await res.text().catch(() => '')
    throw new Error(refusalOf(detail) ?? `update: HTTP ${res.status} ${detail}`)
  }
  return res.json()
}

export async function deleteApplication(
  sovereignId: string,
  name: string,
  opts: { namespace?: string } & ApplicationScope = {},
): Promise<ApplicationDeleteResponse> {
  const params = new URLSearchParams()
  if (opts.namespace) params.set('namespace', opts.namespace)
  const url = applicationUrl(sovereignId, name, '', params, opts)
  const res = await authedFetch(url, {
    method: 'DELETE',
    headers: applicationHeaders({ Accept: 'application/json' }, opts),
  })
  if (!res.ok) {
    const detail = await res.text().catch(() => '')
    throw new Error(`delete: HTTP ${res.status} ${detail}`)
  }
  return res.json()
}

/**
 * Topology / upgrade preview body — fields default to the existing
 * CR's values server-side. The shape is forward-compatible with the
 * install preview (intentionally identical response).
 */
export interface ApplicationChangePreviewRequest {
  placement?: { mode: string; regions: string[] }
  parameters?: Record<string, unknown>
  blueprintRef?: { name?: string; version: string }
  environmentRef?: string
}

export async function previewTopologyChange(
  sovereignId: string,
  name: string,
  body: ApplicationChangePreviewRequest,
  opts: { namespace?: string } & ApplicationScope = {},
): Promise<ApplicationPreviewResponse> {
  const params = new URLSearchParams()
  if (opts.namespace) params.set('namespace', opts.namespace)
  const url = applicationUrl(sovereignId, name, '/topology/preview', params, opts)
  const res = await authedFetch(url, {
    method: 'POST',
    headers: applicationHeaders({ 'Content-Type': 'application/json', Accept: 'application/json' }, opts),
    body: JSON.stringify(body),
  })
  if (!res.ok) {
    const detail = await res.text().catch(() => '')
    throw new Error(`topology-preview: HTTP ${res.status} ${detail}`)
  }
  return res.json()
}

export async function previewUpgrade(
  sovereignId: string,
  name: string,
  targetVersion: string,
  body: ApplicationChangePreviewRequest = {},
  opts: { namespace?: string } & ApplicationScope = {},
): Promise<ApplicationPreviewResponse> {
  const params = new URLSearchParams()
  params.set('targetVersion', targetVersion)
  if (opts.namespace) params.set('namespace', opts.namespace)
  const url = applicationUrl(sovereignId, name, '/upgrade/preview', params, opts)
  const res = await authedFetch(url, {
    method: 'POST',
    headers: applicationHeaders({ 'Content-Type': 'application/json', Accept: 'application/json' }, opts),
    body: JSON.stringify(body),
  })
  if (!res.ok) {
    const detail = await res.text().catch(() => '')
    throw new Error(`upgrade-preview: HTTP ${res.status} ${detail}`)
  }
  return res.json()
}

/* ── Blueprint publish + curate (slice P) ──────────────────────── */

function blueprintsBase(sovereignId: string): string {
  return `${API_BASE}/v1/sovereigns/${encodeURIComponent(sovereignId)}/blueprints`
}

export interface BlueprintPublishRequest {
  org: string
  name: string
  version: string
  blueprintYaml: string
  chartTarball?: string
}

export interface BlueprintPublishResponse {
  org: string
  name: string
  version: string
  repo: string
  path: string
  url: string
  message: string
}

export async function publishBlueprint(
  sovereignId: string,
  body: BlueprintPublishRequest,
): Promise<BlueprintPublishResponse> {
  const res = await authedFetch(`${blueprintsBase(sovereignId)}/publish`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
    body: JSON.stringify(body),
  })
  if (!res.ok) {
    const detail = await res.text().catch(() => '')
    throw new Error(`publish: HTTP ${res.status} ${detail}`)
  }
  return res.json()
}

export interface BlueprintCurateRequest {
  sourceOrg: string
  blueprintName: string
}

export interface BlueprintCurateResponse {
  blueprintName: string
  sourceOrg: string
  targetOrg: string
  message: string
}

export async function curateBlueprint(
  sovereignId: string,
  body: BlueprintCurateRequest,
): Promise<BlueprintCurateResponse> {
  const res = await authedFetch(`${blueprintsBase(sovereignId)}/curate`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
    body: JSON.stringify(body),
  })
  if (!res.ok) {
    const detail = await res.text().catch(() => '')
    throw new Error(`curate: HTTP ${res.status} ${detail}`)
  }
  return res.json()
}

export interface CuratableBlueprint {
  org: string
  name: string
  version: string
  title?: string
}

export interface CuratableBlueprintsResponse {
  items: CuratableBlueprint[]
}

export async function listCuratableBlueprints(
  sovereignId: string,
  orgs: string[],
): Promise<CuratableBlueprintsResponse> {
  const params = new URLSearchParams()
  if (orgs.length > 0) params.set('orgs', orgs.join(','))
  const url = `${blueprintsBase(sovereignId)}/curatable?${params.toString()}`
  const res = await authedFetch(url, { headers: { Accept: 'application/json' } })
  if (!res.ok) {
    throw new Error(`curatable: HTTP ${res.status}`)
  }
  return res.json()
}

/* ── Edit-PR (slice Z3 follow-up) ──────────────────────────────── */

export interface BlueprintEditPRRequest {
  org: string
  path: string
  content: string
  message?: string
  title?: string
}

export interface BlueprintEditPRResponse {
  prURL: string
  prNumber: number
  branch: string
  repo: string
  path: string
  message: string
}

/**
 * editPRBlueprint — opens a Gitea PR with the supplied content for a
 * flux-managed K8s resource. Wired by YamlEditor's flux branch (per
 * `widgets/cloud-list/YamlEditor.tsx`) so the operator's edit lands via
 * the GitOps flow rather than side-stepping flux with a direct /apply.
 *
 * Server-side gates: tier-admin or higher (mirrors /blueprints/publish);
 * server is the authoritative gate even though the UI hides "Apply" for
 * unauthorised callers.
 */
export async function editPRBlueprint(
  sovereignId: string,
  body: BlueprintEditPRRequest,
): Promise<BlueprintEditPRResponse> {
  const res = await authedFetch(`${blueprintsBase(sovereignId)}/edit-pr`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
    body: JSON.stringify(body),
  })
  if (!res.ok) {
    const detail = await res.text().catch(() => '')
    throw new Error(`edit-pr: HTTP ${res.status} ${detail}`)
  }
  return res.json()
}

/* ── G117.2 #2741 — Multi-instance Application surface ─────────────
 *
 * Wire shapes mirror catalyst-api's `internal/instances.CreateInstanceRequest`
 * and the OpenAPI `Application` / `ApplicationSummary` projections at
 * `internal/handler/endpoint_handler.go:117-142`.
 *
 *   GET  /catalyst/v1/catalog/{blueprint}/instances[?org=]
 *        → ListBlueprintInstancesResponse
 *
 *   POST /catalyst/v1/apps/instances
 *        body: CreateApplicationInstanceRequest
 *        → CreateApplicationInstanceResponse
 *
 * The path lives under /catalyst/v1/ (not /api/v1/) — the bp-catalyst-
 * platform HTTPRoute (PR #2741 chart bump 1.4.447) wires
 * PathPrefix /catalyst/ on the console hostname to forward to the
 * catalyst-api Service. Prior to that bump the prefix fell through to
 * the React shell and returned index.html.
 */

/** Mirrors `applicationSummary` at endpoint_handler.go:117. */
export interface ApplicationInstanceSummary {
  id: string
  name: string
  blueprint: string
  org: string
  topology: string
  status: string
  createdAt?: string
  /**
   * Mirrors Go `Contexts []contextRow` (`contexts,omitempty`) — #3370.
   * The Contexts on a SHAREABLE instance, projected generically from
   * the instance's declared IaC values per the Blueprint's
   * contextSchema. Absent for non-shareable blueprints.
   */
  contexts?: InstanceContext[]
}

/**
 * Mirrors the Go `contextRow` (endpoint_handler.go) VERBATIM —
 * lowercase camelCase per the `json:` tags (memory
 * feedback_ts_field_casing_vs_go_json_tag). One Context on a shareable
 * instance: the first-class child entity one consumer application
 * occupies (#3370).
 */
export interface InstanceContext {
  name: string
  /** Kind label from the Blueprint contextSchema (db | topic | bucket | keyspace). */
  kind: string
  /** Consumer blueprint (bp- prefix stripped); empty when undeclared. */
  occupiedBy?: string
  /** Reflected credential Secret declared by the context entry. */
  credential?: string
  /** ready | pending | declared — derived from the materialized IaC. */
  status: string
}

/** Mirrors `application` at endpoint_handler.go:130 (Summary + perCluster). */
export interface ApplicationInstance extends ApplicationInstanceSummary {
  perCluster?: ApplicationClusterStatus[]
}

/** Mirrors `applicationClusterStatus` at endpoint_handler.go:136. */
export interface ApplicationClusterStatus {
  cluster: string
  role: string
  status: string
  hr?: string
  message?: string
}

/** Mirrors `listInstancesResponse` at endpoint_handler.go:153. */
export interface ListBlueprintInstancesResponse {
  items: ApplicationInstanceSummary[]
}

/**
 * Mirrors `instances.CreateInstanceRequest` at
 * products/catalyst/bootstrap/api/internal/instances/create.go.
 *
 * `blueprint`, `org`, `name` are required. `topology` is optional —
 * server falls back to the Blueprint's per-Sovereign topology default
 * (single-region vs multi-region per locked decision #7). `values`
 * carries the Blueprint configSchema parameters; per-app form
 * surfaces those in the topology-picker dialog as a JSON-Schema-driven
 * form (out of scope for the v1 dialog — see PR follow-up TBD).
 */
export interface CreateApplicationInstanceRequest {
  /** The Blueprint CR name, exactly (e.g. `bp-wordpress-tenant`). */
  blueprint: string
  /** The Organization CR name (GET /api/v1/refs/organizations). */
  org: string
  /**
   * ADR-0015 D4 — the Environment CR name, one of the chosen Org's
   * Environments (GET /api/v1/refs/organizations/{org}/environments).
   */
  environment: string
  name: string
  topology?: string
  isolationLevel?: 'namespace' | 'vcluster'
  values?: Record<string, unknown>
  /**
   * #3373 / #3599 — instance placement (WHERE the instance runs). Maps to
   * the OBJECT form of the Application CR's `spec.placement`. When set,
   * the backend stamps `spec.placement = {mode: topology, vcluster,
   * regions, clusters}` + `spec.regions = regions`, which the post-create
   * Topology tab reads back. `vcluster` ∈ {host, mgmt, dmz, rtz}.
   */
  placement?: InstancePlacement
  /**
   * #3370 — backing-service selections, one per required backing
   * service (the generic Create new / Reuse existing selector).
   */
  backing?: BackingSelection[]
}

/** Mirrors the Go `instances.InstancePlacementRequest` (#3373). */
export interface InstancePlacement {
  /** Target vCluster/zone: "" | host | mgmt | dmz | rtz. */
  vcluster?: string
  /** Catalyst region ids the instance runs in (spec.regions). */
  regions?: string[]
  /** Explicit cluster ids (advanced; usually derived from regions). */
  clusters?: string[]
}

/** Mirrors `instances.BackingSelection` (#3370). */
export interface BackingSelection {
  /** Backing Blueprint id (bp- prefix optional): a depends[] entry on a shareable Blueprint. Unset when capability is set. */
  blueprint?: string
  /** SVC-280 — a requires[] entry of the consumer Blueprint: its capability and alias. */
  capability?: string
  alias?: string
  /** SVC-280 — the chosen implementation Blueprint of that capability. */
  implementation?: string
  /** "create" (default) — own card auto-created; "reuse" — Context on an existing instance. */
  mode?: 'create' | 'reuse'
  /** Existing instance name (required when mode=reuse). */
  instance?: string
}

/** SVC-280 — one entry of a consumer Blueprint's spec.requires. */
export interface CapabilityRequirement {
  capability: string
  contract: string
  alias: string
  optional?: boolean
  /** The database of the Application whose backup the bucket of this entry holds. */
  backupOf?: string
  /** The Application's own part of the bucket the regions copy; the platform orders it. */
  replicated?: boolean
}

/** SVC-280 — one Blueprint that provides a capability (GET /api/v1/catalog/capabilities/{name}). */
export interface CapabilityImplementation {
  blueprint: string
  title: string
  implementation: string
  lifecycle: string
  offered: boolean
  available: boolean
  unavailableReason: string
}

/** SVC-280 — one capability: its current contract, the effective default and its implementations. */
export interface CapabilityItem {
  name: string
  title: string
  contract: string
  default: string
  organizationChoice: 'allowed' | 'fixed'
  implementations: CapabilityImplementation[]
}

/** SVC-280 — GET /api/v1/catalog/capabilities/{name}. Throws on any non-2xx answer. */
export async function getCapability(name: string): Promise<CapabilityItem> {
  const url = `${catalogBase()}/capabilities/${encodeURIComponent(name)}`
  const res = await authedFetch(url, { headers: { Accept: 'application/json' } })
  if (!res.ok) {
    throw new Error(`capability ${name}: HTTP ${res.status}`)
  }
  return res.json()
}

/** SVC-300 — GET /api/v1/catalog/capabilities: every capability. A sovereign-admin sees every implementation. */
export async function listCapabilities(): Promise<CapabilityItem[]> {
  const res = await authedFetch(`${catalogBase()}/capabilities`, { headers: { Accept: 'application/json' } })
  if (!res.ok) {
    throw new Error(await refusalMessage(res, 'capabilities'))
  }
  const body = (await res.json()) as { items?: CapabilityItem[] }
  if (!Array.isArray(body.items)) {
    throw new Error('capabilities: the answer has no items list')
  }
  return body.items
}

/** SVC-300 — one catalogue choice of the Sovereign (spec.catalog.capabilities[]). */
export interface CatalogChoice {
  name: string
  offered: string[]
  default: string
  organizationChoice: 'allowed' | 'fixed'
}

/** SVC-300 — the catalogue choices of the Sovereign. */
export interface CatalogPolicy {
  capabilities: CatalogChoice[]
}

/** SVC-300 — GET /api/v1/catalog/policy. Throws on any non-2xx answer, with the server's reason. */
export async function getCatalogPolicy(): Promise<CatalogPolicy> {
  const res = await authedFetch(`${catalogBase()}/policy`, { headers: { Accept: 'application/json' } })
  if (!res.ok) {
    throw new Error(await refusalMessage(res, 'catalogue choices'))
  }
  const body = (await res.json()) as Partial<CatalogPolicy>
  if (!Array.isArray(body.capabilities)) {
    throw new Error('catalogue choices: the answer has no capabilities list')
  }
  return { capabilities: body.capabilities }
}

/**
 * SVC-300 — PUT /api/v1/catalog/policy. applied is true when the answer is 200 (the cluster holds the change),
 * false on 202 (committed, not applied yet). Throws on any other answer, with the server's reason.
 */
export async function putCatalogPolicy(policy: CatalogPolicy): Promise<{ applied: boolean }> {
  const res = await authedFetch(`${catalogBase()}/policy`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
    body: JSON.stringify(policy),
  })
  if (res.status !== 200 && res.status !== 202) {
    throw new Error(await refusalMessage(res, 'save'))
  }
  return { applied: res.status === 200 }
}

/** The reason of a refused request: {"error": {"code", "message"}}, {"error", "message"} or the status. */
async function refusalMessage(res: Response, what: string): Promise<string> {
  let reason = ''
  try {
    const body = (await res.json()) as { error?: unknown; message?: unknown }
    if (body.error && typeof body.error === 'object') {
      const e = body.error as { message?: unknown; code?: unknown }
      reason = String(e.message ?? e.code ?? '')
    } else {
      reason = String(body.message ?? body.error ?? '')
    }
  } catch {
    // no JSON body: the status says it
  }
  return reason ? `${what}: ${reason} (HTTP ${res.status})` : `${what}: HTTP ${res.status}`
}

/** Mirrors `application` 201-response body at endpoint_handler.go:729. */
export type CreateApplicationInstanceResponse = ApplicationInstance

/**
 * getApplicationInstances — list every Application installed from a
 * given Blueprint. Returns the empty-items envelope on 404. Throws on
 * other 4xx/5xx so genuine network / auth issues surface.
 *
 * `appUID` is unused by the wire path (the listing is per-Blueprint,
 * not per-Application) but the FE call-site threads it as a stable
 * cache key so multiple AppDetail tabs with the same Blueprint share
 * the same in-flight request.
 */
export async function getApplicationInstances(
  blueprint: string,
  opts: { org?: string } = {},
): Promise<ListBlueprintInstancesResponse> {
  const bp = blueprint.replace(/^bp-/, '')
  const params = new URLSearchParams()
  if (opts.org) params.set('org', opts.org)
  const qs = params.toString()
  // Same /api/ prefix bug pattern as PR #2878 (listBlueprintInstancesByName)
  // and PR #2884 (getLaunchURL): the /catalyst/v1/... route group at
  // cmd/api/main.go:1412 is registered WITHOUT the /api/ prefix.
  // ${API_BASE}/... produces /api/catalyst/v1/... which chi 404s — pre-fix
  // every call returned the 404-empty-items path silently. Use BASE.
  const url = `${BASE}catalyst/v1/catalog/${encodeURIComponent(bp)}/instances${qs ? '?' + qs : ''}`
  const res = await authedFetch(url, { headers: { Accept: 'application/json' } })
  if (res.status === 404) return { items: [] }
  if (!res.ok) {
    throw new Error(`getApplicationInstances: HTTP ${res.status}`)
  }
  return res.json()
}

/**
 * createApplicationInstance — POST /catalyst/v1/apps/instances.
 *
 * On 4xx the server returns a typed error body
 * `{code: string, message: string}`. The error message surfaces verbatim
 * so the dialog can render the operator-meaningful copy (e.g.
 * "max instances per Org exceeded", "isolationLevel not in {namespace,
 * vcluster}").
 */
export async function createApplicationInstance(
  body: CreateApplicationInstanceRequest,
): Promise<CreateApplicationInstanceResponse> {
  // #3370 — same /api/ prefix bug class as PR #2878 (GET instances) and
  // PR #2884 (launch-url): the /catalyst/v1/* route group is registered
  // WITHOUT the /api prefix, so `${API_BASE}/catalyst/...` produced
  // /api/catalyst/v1/apps/instances which chi 404s. Every dialog submit
  // failed silently with HTTP 404 until the #3370 local walk exercised
  // the POST through the wire. Use BASE like getApplicationInstances.
  const res = await authedFetch(`${BASE}catalyst/v1/apps/instances`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
    body: JSON.stringify(body),
  })
  if (!res.ok) {
    let code = ''
    let message = `HTTP ${res.status}`
    try {
      const detail = (await res.json()) as { code?: string; message?: string }
      if (detail?.code) code = detail.code
      if (detail?.message) message = detail.message
    } catch {
      /* fall through */
    }
    const err = new Error(message) as Error & { status?: number; code?: string }
    err.status = res.status
    err.code = code
    throw err
  }
  if (res.status === 202) {
    // CTL-360 — committed, not applied yet: the row shows with
    // the chip "Committed" until the Application arrives on the state stream.
    const change = (await res.clone().json()) as CommittedChange
    recordCommitted(change, { name: body.name, blueprint: body.blueprint, environment: body.environment })
  }
  return res.json()
}

/* ─── #2742 (G117.3) Endpoints / Ingress (read-only) ───────────────────
 *
 * Backed by catalyst-api's endpoint_handler.go:
 *
 *   GET    /catalyst/v1/apps/{id}/endpoints         → { items: ResolvedEndpoint[] }
 *
 * CRITICAL (per memory feedback_ts_field_casing_vs_go_json_tag): every
 * field name below MUST match the Go `json:"..."` tag VERBATIM —
 * `res.json()` returns wire keys exactly, so a casing mismatch yields a
 * silently-undefined field. The Go shape is `resolvedEndpoint` in
 * endpoint_handler.go.
 */

export type EndpointProtocol = 'https' | 'http' | 'grpc' | 'tcp' | 'udp'
export type EndpointVisibility = 'public' | 'private' | 'internal'

/**
 * ResolvedEndpoint mirrors the Go `resolvedEndpoint` (endpoint_handler.go:102)
 * VERBATIM. `name`/`hostname` are always present; an absent field is not
 * known and is shown so.
 */
export interface ResolvedEndpoint {
  name: string
  hostnameTemplate: string
  hostname: string
  port?: number
  protocol?: EndpointProtocol
  tls?: boolean
  visibility?: EndpointVisibility
  launchDefault?: boolean
  ssoEnabled?: boolean
  status?: string
  certificateStatus?: string
  launchURL?: string
}

/**
 * EndpointSummary — retained as a back-compat alias of ResolvedEndpoint
 * for any existing importer. New code should use ResolvedEndpoint.
 */
export type EndpointSummary = ResolvedEndpoint

/** Mirrors Go `listEndpointsResponse` (endpoint_handler.go:157). */
export interface ListEndpointsResponse {
  items: ResolvedEndpoint[]
}

/**
 * listEndpoints — GET /catalyst/v1/apps/{id}/endpoints.
 * BASE (not API_BASE) per the /catalyst/v1 no-/api/-prefix rule
 * (same fix as getApplicationInstances / getLaunchURL). 404 → empty.
 */
export async function listEndpoints(appId: string): Promise<ListEndpointsResponse> {
  const url = `${BASE}catalyst/v1/apps/${encodeURIComponent(appId)}/endpoints`
  const res = await authedFetch(url, { headers: { Accept: 'application/json' } })
  if (res.status === 404) return { items: [] }
  if (!res.ok) throw new Error(`listEndpoints: HTTP ${res.status}`)
  return res.json()
}
