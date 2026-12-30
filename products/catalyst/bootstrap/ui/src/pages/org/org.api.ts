/**
 * org.api.ts — typed REST client for the Organization-tier user CRUD endpoints
 * (issue #802).
 *
 * Wire shapes mirror `api/internal/handler/org_users.go`:
 *
 *   POST   /api/v1/org/users            (create + fire ADR-0003 hook)
 *   GET    /api/v1/org/users            (list — scoped to current Organization)
 *   DELETE /api/v1/org/users/{uuid}     (inverse rollback)
 *
 * Organization scoping: every request carries `X-Tenant-Host:
 * window.location.host` so the back end resolves the correct Organization
 * from the registry (per [Q-mine-1] of #795). The OIDC realm claim
 * provides the additional security boundary.
 *
 * Per docs/INVIOLABLE-PRINCIPLES.md #4 (never hardcode), every URL
 * derives from `apiUrl()` in `shared/config/urls`. Per #2 (never
 * compromise on quality), the response shape is parsed through the
 * branded-types parsers (`parseOrgConsoleID` etc.) at the boundary so a
 * future server-side wire-shape drift surfaces as a runtime error
 * here, not as silent cross-Organization pollution downstream.
 */

import { apiUrl } from '@/shared/config/urls'

export type OrgStepState = 'pending' | 'done' | 'failed'

/** The user-create hook has one step: the Keycloak user. */
export interface OrgUserSteps {
  kc: OrgStepState
}

/**
 * The record's state. A record stored before the hook lost its gateway-key
 * steps may still carry one of those older state strings, so any other
 * string is admitted too; the page never branches on `state`, it renders
 * `steps`.
 */
export type OrgProvisionState =
  | 'pending'
  | 'kc_created'
  | 'done'
  | 'failed'
  | 'deleted'
  | (string & {})

export interface OrgUser {
  uuid: string
  email: string
  state: OrgProvisionState
  kc_user_id?: string
  last_error?: string
  created_at: string
  updated_at: string
  steps: OrgUserSteps
}

/** A person the Organization's own record lists, with the role it gives. */
export interface OrgOwner {
  email: string
  role: string
}

/** Everyone of the Organization: its record's people and its added users. */
export interface OrgPeople {
  owners: OrgOwner[]
  users: OrgUser[]
  /** Whether the person signed in may add and remove users. When not, the
   *  lists hold their own entry only. */
  canManage: boolean
}

export interface OrgUserCreateRequest {
  email: string
  /** Optional app → role mapping; rendered by RolesPage. */
  roles?: Record<string, string>
}

const ORG_USERS_PATH = '/v1/org/users'

function orgScopeHeaders(): HeadersInit {
  const host =
    typeof window !== 'undefined' ? window.location.host : ''
  return {
    'X-Tenant-Host': host,
    Accept: 'application/json',
  }
}

export async function listOrgPeople(): Promise<OrgPeople> {
  const res = await fetch(apiUrl(ORG_USERS_PATH), {
    method: 'GET',
    credentials: 'include',
    headers: orgScopeHeaders(),
  })
  if (!res.ok) {
    throw new Error(`list org users: HTTP ${res.status}`)
  }
  const body = (await res.json()) as { owners?: OrgOwner[] | null; items?: OrgUser[] | null; canManage?: boolean }
  return { owners: body.owners ?? [], users: body.items ?? [], canManage: body.canManage === true }
}

/** The API's own sentence for a refused change (403), or "". */
async function refusalOf(res: Response): Promise<string> {
  if (res.status !== 403) return ''
  const body = (await res.clone().json().catch(() => null)) as { detail?: string } | null
  return body?.detail ?? ''
}

export async function createOrgUser(
  req: OrgUserCreateRequest,
): Promise<OrgUser> {
  const res = await fetch(apiUrl(ORG_USERS_PATH), {
    method: 'POST',
    credentials: 'include',
    headers: { ...orgScopeHeaders(), 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  })
  if (!res.ok && res.status !== 202) {
    const refusal = await refusalOf(res)
    const detail = await res.text().catch(() => '')
    throw new Error(refusal || `create org user: HTTP ${res.status} ${detail}`)
  }
  return (await res.json()) as OrgUser
}

export async function deleteOrgUser(uuid: string): Promise<void> {
  const res = await fetch(apiUrl(`${ORG_USERS_PATH}/${encodeURIComponent(uuid)}`), {
    method: 'DELETE',
    credentials: 'include',
    headers: orgScopeHeaders(),
  })
  if (!res.ok && res.status !== 204) {
    throw new Error((await refusalOf(res)) || `delete org user: HTTP ${res.status}`)
  }
}

/* ── The Organization's own settings (ACC-623) ─────────────────────── */

const ORG_SETTINGS_PATH = '/v1/org/settings'

export interface OrgSettings {
  slug: string
  displayName: string
  defaultEnvironmentType: string
  address?: string
  kind?: string
  tier?: string
  /** The session's role in the Organization; 'member' when its record names none. */
  role: string
  canEdit: boolean
}

export interface OrgSettingsChange {
  displayName?: string
  defaultEnvironmentType?: string
}

/** The sentence the API gives for a refusal; the status when it gives none. */
async function refusal(res: Response): Promise<Error> {
  const body = (await res.json().catch(() => null)) as { detail?: string } | null
  return new Error(body?.detail || `HTTP ${res.status}`)
}

export async function getOrgSettings(): Promise<OrgSettings> {
  const res = await fetch(apiUrl(ORG_SETTINGS_PATH), { credentials: 'include', headers: orgScopeHeaders() })
  if (!res.ok) throw await refusal(res)
  return (await res.json()) as OrgSettings
}

/** Records the change. Null when it is recorded and not applied yet (202). */
export async function putOrgSettings(change: OrgSettingsChange): Promise<OrgSettings | null> {
  const res = await fetch(apiUrl(ORG_SETTINGS_PATH), {
    method: 'PUT',
    credentials: 'include',
    headers: { ...orgScopeHeaders(), 'Content-Type': 'application/json' },
    body: JSON.stringify(change),
  })
  if (!res.ok) throw await refusal(res)
  return res.status === 202 ? null : ((await res.json()) as OrgSettings)
}

/* ── Organization provisioning pipeline (issue #804) + multi-domain (#828) ── */

export type OrgDomainMode = 'free-subdomain' | 'byo'

export type OrgProvisionStepState = 'pending' | 'done' | 'failed'

export interface OrgProvisionSteps {
  /** #5489 — absent for an Organization observed as namespace-backed
   *  (authored before every plan became vCluster-backed): no vCluster was
   *  ever provisioned for it, so the API omits the step rather than
   *  reporting "done" over an object that does not exist. Render only
   *  the steps the payload carries. */
  vcluster?: OrgProvisionStepState
  bp_charts: OrgProvisionStepState
  dns: OrgProvisionStepState
  certs: OrgProvisionStepState
  keycloak_clients: OrgProvisionStepState
  registry: OrgProvisionStepState
}

export interface OrgProvisionRecord {
  /** Legacy BE wire key (store.OrganizationProvisionRecord json tag) —
   *  changes only in a BE+FE lockstep rename. */
  org_tenant_id: string
  state: string
  subdomain: string
  domain_mode: OrgDomainMode
  byo_domain?: string
  parent_domain?: string
  admin_email: string
  company_name?: string
  otech_fqdn: string
  /** #5489/#5501 — the bare slug for a vCluster-backed Organization (every
   *  one created now): the name the org-controller stamps at
   *  status.vcluster.name, never a client-side `vc-` synthesis. Absent for
   *  an Organization observed as namespace-backed (authored before every
   *  plan became vCluster-backed) or not yet measured. */
  vcluster_name?: string
  /** Legacy BE wire key — see org_tenant_id note above. */
  tenant_namespace: string
  console_host: string
  last_error?: string
  steps: OrgProvisionSteps
  /** #5501 — the OBSERVED phase of the Org's boundary as the
   *  org-controller reports it (Ready | Provisioning | Pending | Failed).
   *  Absent when the substrate has never been observed. */
  boundary_phase?: string
  /** #5501 — absent when genuinely unknown; the API no longer publishes a
   *  Go zero timestamp (0001-01-01T00:00:00Z) as a measurement. */
  created_at?: string
  updated_at?: string
}

export interface OrgCreateRequest {
  subdomain: string
  domain_mode: OrgDomainMode
  /** Required when domain_mode === 'byo'. */
  byo_domain?: string
  /** Required when domain_mode === 'free-subdomain' AND the Sovereign
   *  has more than one entry in its org-pool. Backend defaults to the
   *  first NS-flip-ready entry when omitted on a multi-entry pool. */
  parent_domain?: string
  admin_email: string
  company_name?: string
  /** The Organizations internal door (issue #3378 B1). When omitted the
   *  backend defaults to the customer shape (kind=customer, tier=org,
   *  billingMode=real) so the marketplace funnel is unaffected.
   *  kind='internal' stamps the department billing shape (showback) and
   *  skips the voucher dependency. These map onto the OrganizationSpec
   *  fields (Kind/Tier/BillingMode + Isolation).
   *
   *  `isolation` is a CONSTRAINT ASSERTION, never a default (#5857, #6135).
   *  Every Organization on every plan and of either kind is backed by a
   *  dedicated vCluster (founder direction 2026-09-10), so the only value
   *  the server accepts is 'vcluster'; anything else is refused with HTTP
   *  422 `isolation-plan-conflict`. Omit it and the server stamps 'vcluster'
   *  (the funnel path). Send it only to assert that boundary explicitly
   *  (the Advanced panel). The type admits only that one value so this door
   *  cannot ask for a boundary no plan delivers; the READ side (OrgRecord)
   *  keeps 'namespace' for Organizations authored before every plan became
   *  vCluster-backed. */
  kind?: 'internal' | 'customer'
  tier?: 'org' | 'corporate'
  billing_mode?: 'real' | 'chargeback' | 'showback'
  isolation?: 'vcluster'
  /** The PURCHASED catalog plan (s|m|l|xl|flexi) — UAT row G7, Refs
   *  #4293/#4292. The server has accepted `plan_slug` since #4292 and the
   *  org-controller sizes the ResourceQuota/LimitRange inside the
   *  Organization's vCluster from it. It does not select the boundary:
   *  every plan gets a dedicated vCluster.
   *
   *  History: while a plan-keyed tier gate existed, this request type did
   *  not carry the field, so every Organization created through the console
   *  was normalised to `s` and authored onto the host `<slug>` namespace —
   *  the dual-door clause ("both Org doors land a vcluster-isolation Org")
   *  could not pass from this door by construction. The funnel door has
   *  carried the slug since #4473.
   *
   *  Omitted ⇒ the server's `s` default (the smallest quota). */
  plan_slug?: string
}

/** Wire shape mirrors the canonical issue #829 endpoint
 *  (parent_domains.go ListParentDomains). Re-exported here so the
 *  CreateOrganizationPage can consume the same shape without depending on
 *  the admin-page module. */
export type ParentDomainFlipStatus =
  | 'queued'
  | 'flipping'
  | 'flipped'
  | 'failed'
  | 'zone-creating'
  | 'cert-issuing'
  | 'ready'

export interface SovereignParentDomain {
  name: string
  /** "primary" | "org-pool" — only org-pool entries are valid Organization
   *  parents. */
  role: 'primary' | 'org-pool'
  /** Pipeline state of the NS-flip + zone-create + cert-issue chain.
   *  Operators MUST NOT bind an Organization under a not-yet-ready parent —
   *  the back end returns 503 Retry-After. */
  flipStatus: ParentDomainFlipStatus
  flipMessage?: string
  addedAt?: string
  flippedAt?: string
  registrarKind?: string
}

/** A parent is bookable for Organizations once its NS records are
 *  authoritative on this Sovereign's PowerDNS. Anything past `flipped`
 *  is acceptable (the wildcard cert may still be issuing but the
 *  authoritative NS resolution is in place). */
export function isParentDomainReady(p: SovereignParentDomain): boolean {
  return p.flipStatus === 'ready' || p.flipStatus === 'flipped'
}

const ORGANIZATIONS_PATH = '/v1/organizations'
const SOVEREIGN_PARENT_DOMAINS_PATH = '/v1/sovereign/parent-domains'

/**
 * listSovereignParentDomains — GET /api/v1/sovereign/parent-domains.
 *
 * Backs the CreateOrganizationPage parent-domain dropdown. With
 * role=org-pool the back end answers exactly the domains its create handler
 * accepts: the pool zones this Sovereign was given, or its own domain.
 *
 * Per docs/INVIOLABLE-PRINCIPLES.md #4 the URL is composed via
 * apiUrl(); never hardcode the prefix.
 */
export async function listSovereignParentDomains(
  role?: 'primary' | 'org-pool',
): Promise<SovereignParentDomain[]> {
  const qs = role ? `?role=${encodeURIComponent(role)}` : ''
  const res = await fetch(apiUrl(`${SOVEREIGN_PARENT_DOMAINS_PATH}${qs}`), {
    method: 'GET',
    credentials: 'include',
    headers: { Accept: 'application/json' },
  })
  if (!res.ok) {
    throw new Error(`list parent domains: HTTP ${res.status}`)
  }
  const body = (await res.json()) as { items?: SovereignParentDomain[] }
  return body.items ?? []
}

/**
 * createOrganization — POST /api/v1/organizations.
 *
 * The pipeline is event-driven (NATS reconciler): the response is the
 * latest persisted record, even when the pipeline has only just kicked
 * off. The 202 response carries a steps[] map the SPA renders as a
 * progress timeline.
 */
export async function createOrganization(
  req: OrgCreateRequest,
): Promise<OrgProvisionRecord> {
  const res = await fetch(apiUrl(ORGANIZATIONS_PATH), {
    method: 'POST',
    credentials: 'include',
    headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
    body: JSON.stringify(req),
  })
  if (!res.ok && res.status !== 202) {
    const detail = await res.text().catch(() => '')
    throw new Error(`create organization: HTTP ${res.status} ${detail}`)
  }
  return (await res.json()) as OrgProvisionRecord
}

export async function listOrganizationRecords(): Promise<OrgProvisionRecord[]> {
  const res = await fetch(apiUrl(ORGANIZATIONS_PATH), {
    method: 'GET',
    credentials: 'include',
    headers: { Accept: 'application/json' },
  })
  if (!res.ok) {
    throw new Error(`list organizations: HTTP ${res.status}`)
  }
  const body = (await res.json()) as { items?: OrgProvisionRecord[] }
  return body.items ?? []
}
