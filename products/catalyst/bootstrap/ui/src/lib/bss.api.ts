/**
 * lib/bss.api.ts — typed REST client for the Sovereign-side BSS surfaces.
 *
 * Wire paths:
 *
 *   browser ──/api/v1/org/bss/overview──▶ catalyst-api ──▶ per-Org rollups
 *   browser ──/api/v1/org/billing/revenue──▶ catalyst-api ──▶ rollup
 *   browser ──/api/v1/org/billing/vouchers/{issue,list,revoke}──▶ catalyst-api
 *           ──▶ billing service (#117 — core/services/billing/handlers/vouchers.go)
 *   browser ──/api/v1/org/orders──▶ catalyst-api ──▶ org orders rollup
 *   browser ──/api/v1/organizations──▶ catalyst-api ──▶ HandleListOrganizations
 *
 * The overview / revenue / orders endpoints are FE-facing rollups for
 * the matching BSS sections. The vouchers endpoints back the Wave 6 PR 5
 * vouchers surface. The roster endpoint backs Wave 6 PR 6 and ships
 * today via HandleListOrganizations in organization_provisioning.go. All endpoints
 * gracefully tolerate 404 / 5xx so the page still renders its target-
 * state chrome on first paint (per INVIOLABLE-PRINCIPLES.md #1) —
 * overview / revenue / orders / roster return zero-filled / empty
 * with the FE flagging "API pending" where the page wants that pill;
 * voucher list throws so the page can surface the API error inline.
 */

import { API_BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'
import { ReadError } from '@/shared/lib/refusedRead'

export interface BssOverview {
  /** Set when the BE returned a non-2xx — the cards still render but
   *  surface the "API pending" pill mirroring SettingsPage's pattern. */
  pendingApi: boolean
  billing: {
    /** Monthly recurring revenue, in cents (BE always returns integer
     *  cents; the FE formats to display currency). */
    mrrCents: number
    /** Period-over-period delta, signed percentage with 1-decimal
     *  precision. Positive = growth. Null when prior period is empty. */
    deltaPct: number | null
  }
  orders: {
    pending: number
    /** Age of the oldest pending order in whole days. Null when the
     *  pending queue is empty. */
    oldestDays: number | null
  }
  vouchers: {
    active: number
    /** Lifetime redemption rate (redeemed / issued), 0-100. Null when
     *  no vouchers have been issued. */
    redeemRate: number | null
  }
  /** Organization KPIs. The BE wire key is the legacy `tenants`
   *  (org_bss_overview.go json tag) — mapped here at the parse boundary. */
  orgs: {
    active: number
    newThisWeek: number
  }
  revenue: {
    /** Trailing 30-day revenue, in cents. */
    last30dCents: number
    /** Delta vs the prior 30-day window, signed percentage. */
    deltaPct: number | null
    /** Up to 30 daily revenue points for the inline sparkline, oldest
     *  first. Empty array is a valid signal (no revenue yet). */
    sparkline: number[]
  }
}

const ZERO_OVERVIEW: BssOverview = {
  pendingApi: true,
  billing: { mrrCents: 0, deltaPct: null },
  orders: { pending: 0, oldestDays: null },
  vouchers: { active: 0, redeemRate: null },
  orgs: { active: 0, newThisWeek: 0 },
  revenue: { last30dCents: 0, deltaPct: null, sparkline: [] },
}

/**
 * getBssOverview — fetch the KPI rollup for the BSS landing.
 *
 * Returns a fully-shaped object even on backend failure (404 / 5xx /
 * network error), with `pendingApi=true` so the page can flag the
 * "API pending" state to the operator without crashing the surface.
 */
export async function getBssOverview(): Promise<BssOverview> {
  let res: Response
  try {
    res = await authedFetch(`${API_BASE}/v1/org/bss/overview`, {
      headers: { Accept: 'application/json' },
    })
  } catch {
    return ZERO_OVERVIEW
  }
  if (!res.ok) {
    return ZERO_OVERVIEW
  }
  try {
    // Wire mirror: the BE emits the org KPIs under the legacy `tenants`
    // JSON key (org_bss_overview.go); everything else matches the model.
    const body = (await res.json()) as
      | (Partial<Omit<BssOverview, 'orgs'>> & {
          tenants?: { active?: number; newThisWeek?: number }
        })
      | null
    if (!body || typeof body !== 'object') return ZERO_OVERVIEW
    return {
      pendingApi: false,
      billing: {
        mrrCents: Number(body.billing?.mrrCents ?? 0),
        deltaPct:
          body.billing?.deltaPct === null || body.billing?.deltaPct === undefined
            ? null
            : Number(body.billing.deltaPct),
      },
      orders: {
        pending: Number(body.orders?.pending ?? 0),
        oldestDays:
          body.orders?.oldestDays === null || body.orders?.oldestDays === undefined
            ? null
            : Number(body.orders.oldestDays),
      },
      vouchers: {
        active: Number(body.vouchers?.active ?? 0),
        redeemRate:
          body.vouchers?.redeemRate === null || body.vouchers?.redeemRate === undefined
            ? null
            : Number(body.vouchers.redeemRate),
      },
      orgs: {
        active: Number(body.tenants?.active ?? 0),
        newThisWeek: Number(body.tenants?.newThisWeek ?? 0),
      },
      revenue: {
        last30dCents: Number(body.revenue?.last30dCents ?? 0),
        deltaPct:
          body.revenue?.deltaPct === null || body.revenue?.deltaPct === undefined
            ? null
            : Number(body.revenue.deltaPct),
        sparkline: Array.isArray(body.revenue?.sparkline)
          ? body.revenue!.sparkline.map((n) => Number(n))
          : [],
      },
    }
  } catch {
    return ZERO_OVERVIEW
  }
}

/* ── Revenue (Wave 6 PR 4) ──────────────────────────────────────────
 *
 * Deeper cut of the BSS revenue rollup. The landing's overview surfaces
 * a single MRR number + 30-day sparkline; the /bss/revenue page exposes
 * per-day points for a richer chart and a per-plan breakdown table with
 * Organization count + MRR + YoY delta. Wire shape mirrors getBssOverview:
 * zero-filled fallback + pendingApi=true on 404 / 5xx / network error
 * so the page renders the full target-state surface on first paint
 * (per INVIOLABLE-PRINCIPLES.md #1 — waterfall).
 */

export interface PlanBreakdown {
  /** Stable plan id used as the React key + sort tiebreaker. */
  id: string
  /** Operator-facing plan label (e.g. "Starter", "Growth", "Enterprise"). */
  plan: string
  /** Number of Organizations currently subscribed to this plan. The BE
   *  wire key is the legacy `tenants` — mapped at the parse boundary. */
  orgs: number
  /** Monthly recurring revenue contribution from this plan, in cents. */
  mrrCents: number
  /** Year-over-year delta, signed percentage with 1-decimal precision.
   *  Null when this plan has no prior-year baseline (new plan). */
  yoyPct: number | null
}

export interface RevenueKpi {
  /** Trailing 30-day revenue, in cents. */
  last30dCents: number
  /** Month-over-month delta, signed percentage. Null when no prior window. */
  momPct: number | null
  /** Highest-MRR Organization label; empty when none. The BE wire key
   *  is the legacy `topTenant` — mapped at the parse boundary. */
  topOrg: string
  /** Highest-MRR plan label; empty when no plans. */
  topPlan: string
}

export interface BssRevenue {
  /** Set when the BE returned a non-2xx — page still renders but the
   *  "API pending" pill is shown, mirroring the overview pattern. */
  pendingApi: boolean
  kpi: RevenueKpi
  /** Up to 30 daily revenue points (cents), oldest first. */
  sparkline: number[]
  breakdown: PlanBreakdown[]
}

const ZERO_REVENUE: BssRevenue = {
  pendingApi: true,
  kpi: { last30dCents: 0, momPct: null, topOrg: '', topPlan: '' },
  sparkline: [],
  breakdown: [],
}

/**
 * getRevenue — fetch the /bss/revenue analytics payload.
 *
 * Tolerates 404 / 5xx / network error by returning ZERO_REVENUE so the
 * page can render its full target-state shape + the "API pending" pill
 * without crashing (mirrors getBssOverview).
 *
 * Backend wire path (when shipped):
 *   browser ──/api/v1/org/billing/revenue──▶ catalyst-api ──▶ rollup
 */
export async function getRevenue(): Promise<BssRevenue> {
  let res: Response
  try {
    res = await authedFetch(`${API_BASE}/v1/org/billing/revenue`, {
      headers: { Accept: 'application/json' },
    })
  } catch {
    return ZERO_REVENUE
  }
  if (!res.ok) {
    return ZERO_REVENUE
  }
  try {
    // Wire mirror: `kpi.topTenant` + per-row `tenants` are the legacy BE
    // JSON keys — mapped onto topOrg / orgs at this parse boundary.
    const body = (await res.json()) as
      | {
          pendingApi?: boolean
          kpi?: Partial<Omit<RevenueKpi, 'topOrg'>> & { topTenant?: string }
          sparkline?: unknown
          breakdown?: (Partial<Omit<PlanBreakdown, 'orgs'>> & {
            tenants?: number
          })[]
        }
      | null
    if (!body || typeof body !== 'object') return ZERO_REVENUE
    const breakdown = Array.isArray(body.breakdown)
      ? body.breakdown.map((row, i) => ({
          id: String(row?.id ?? `row-${i}`),
          plan: String(row?.plan ?? ''),
          orgs: Number(row?.tenants ?? 0),
          mrrCents: Number(row?.mrrCents ?? 0),
          yoyPct:
            row?.yoyPct === null || row?.yoyPct === undefined
              ? null
              : Number(row.yoyPct),
        }))
      : []
    return {
      pendingApi: false,
      kpi: {
        last30dCents: Number(body.kpi?.last30dCents ?? 0),
        momPct:
          body.kpi?.momPct === null || body.kpi?.momPct === undefined
            ? null
            : Number(body.kpi.momPct),
        topOrg: String(body.kpi?.topTenant ?? ''),
        topPlan: String(body.kpi?.topPlan ?? ''),
      },
      sparkline: Array.isArray(body.sparkline)
        ? body.sparkline.map((n) => Number(n))
        : [],
      breakdown,
    }
  } catch {
    return ZERO_REVENUE
  }
}

/* ── Vouchers (Wave 6 PR 5) ──────────────────────────────────────────
 *
 * Wire shape mirrors core/services/billing/store.PromoCode (the BE
 * "voucher" is the user-facing label for what the storage layer calls
 * a "PromoCode" — same row in promo_codes). Snake_case keys match the
 * Go json tags verbatim.
 *
 * Status is derived FE-side from the row fields rather than persisted
 * server-side — `revoked` when DeletedAt is set, `inactive` when Active
 * is false, `exhausted` when MaxRedemptions>0 && TimesRedeemed>=Max,
 * `active` otherwise. This keeps the table semantics on a single source
 * of truth (the row) without a server round-trip per filter.
 */

export interface Voucher {
  /** Canonical uppercase voucher code (BE normalises on upsert). */
  code: string
  /** Credit amount in OMR (integer; BE stores OMR not cents). */
  credit_omr: number
  description: string
  /** Catalog plan slug this voucher targets (s/m/l/xl — BE lowercases;
   *  #5223 UAT row 72). Omitted/empty = credit-only voucher (any plan). */
  plan_tier?: string
  /** Operator-toggleable enable flag (separate from soft-delete). */
  active: boolean
  /** 0 = unlimited; otherwise hard cap on redemptions. */
  max_redemptions: number
  /** Lifetime redeemed count. */
  times_redeemed: number
  /** RFC3339 issue timestamp. */
  created_at: string
  /** Soft-delete timestamp (revoke); omitted while voucher is live. */
  deleted_at?: string
  /** The person who revoked it; omitted while live, and on a voucher
   *  revoked before the person was recorded. */
  revoked_by?: string
}

/**
 * Derived status pill for the table. Combines the four BE fields into
 * a single bucket so the operator can scan + filter without translating
 * `active=false + deleted_at=null` themselves.
 */
export type VoucherStatus = 'active' | 'inactive' | 'exhausted' | 'revoked'

export function voucherStatus(v: Voucher): VoucherStatus {
  if (v.deleted_at) return 'revoked'
  if (!v.active) return 'inactive'
  if (v.max_redemptions > 0 && v.times_redeemed >= v.max_redemptions) {
    return 'exhausted'
  }
  return 'active'
}

export interface IssueVoucherRequest {
  /** Voucher code (uppercased server-side on save). OPTIONAL — when
   *  omitted/blank the billing service auto-generates a high-entropy
   *  `VCH-XXXXXXXXXXXX` code (core/services/shared/voucher GenerateCode,
   *  ~60 bits; UAT row 74). A supplied code must clear the server's
   *  strength minimum (>=12 chars, >=6 distinct — row 73). */
  code?: string
  /** Credit amount in OMR (integer). */
  credit_omr: number
  description?: string
  /** Catalog plan slug the voucher targets (#5223 UAT row 72). Omitted =
   *  credit-only voucher usable with any plan. BE lowercases on save. */
  plan_tier?: string
  active?: boolean
  /** 0 = unlimited (server default). */
  max_redemptions?: number
  /** Optional — fires a one-shot "voucher-issued" email via notification
   *  service. Not persisted on the row. */
  recipient_email?: string
}

const VOUCHERS_BASE = `${API_BASE}/v1/org/billing/vouchers`

/**
 * listVouchers — GET /v1/org/billing/vouchers/list. Returns live and
 * revoked rows; a revoked one carries `deleted_at` and `revoked_by`.
 * Throws on non-2xx so the page can render the error inline.
 */
export async function listVouchers(): Promise<Voucher[]> {
  const res = await authedFetch(`${VOUCHERS_BASE}/list`, {
    headers: { Accept: 'application/json' },
  })
  if (!res.ok) {
    throw new ReadError(res.status, `list vouchers: HTTP ${res.status}`)
  }
  const body = (await res.json()) as Voucher[] | { items?: Voucher[] } | null
  if (!body) return []
  if (Array.isArray(body)) return body
  return body.items ?? []
}

/**
 * issueVoucher — POST /v1/org/billing/vouchers/issue. Upserts (re-issue
 * of the same code resurrects a soft-deleted row per #91). Returns the
 * persisted Voucher row on success. Surfaces the BE's `detail` / `error`
 * field on non-2xx so the modal shows the registrar's actual message.
 */
export async function issueVoucher(req: IssueVoucherRequest): Promise<Voucher> {
  const res = await authedFetch(`${VOUCHERS_BASE}/issue`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
    body: JSON.stringify(req),
  })
  if (!res.ok) {
    let detail = `HTTP ${res.status}`
    try {
      const body = (await res.json()) as { detail?: string; error?: string }
      detail = body.detail ?? body.error ?? detail
    } catch {
      // non-JSON body — keep the status-line message
    }
    throw new Error(`issue voucher: ${detail}`)
  }
  return (await res.json()) as Voucher
}

/**
 * revokeVoucher — DELETE /v1/org/billing/vouchers/revoke/{code}. Soft-
 * deletes (preserves the audit trail for promo_redemptions FK). Past
 * redemptions remain attributed; only NEW redemptions are blocked.
 */
export async function revokeVoucher(code: string): Promise<void> {
  const res = await authedFetch(
    `${VOUCHERS_BASE}/revoke/${encodeURIComponent(code)}`,
    {
      method: 'DELETE',
      headers: { Accept: 'application/json' },
    },
  )
  if (!res.ok && res.status !== 204) {
    let detail = `HTTP ${res.status}`
    try {
      const body = (await res.json()) as { detail?: string; error?: string }
      detail = body.detail ?? body.error ?? detail
    } catch {
      // ignore
    }
    throw new Error(`revoke voucher: ${detail}`)
  }
}

/* ── Orders (Wave 6 PR 3) ────────────────────────────────────────── */

export type OrderStatus = 'pending' | 'completed' | 'failed' | 'cancelled'

export interface Order {
  /** Stable per-order id (e.g. `ord_01HX...`); used as the row key
   *  and as the drill-in URL slug. */
  id: string
  /** Organization that placed the order. Empty string when the BE hasn't
   *  projected the org join yet (rare; renders an em-dash). The BE wire
   *  key is the legacy `tenantOrg` — mapped at the parse boundary. */
  org: string
  /** Marketplace catalogue item the order is for. */
  product: string
  status: OrderStatus
  /** ISO-8601 creation timestamp. Empty string is tolerated and renders
   *  as an em-dash so the table never blows up on malformed rows. */
  createdAt: string
  /** ISO-8601 last-status-change timestamp. Empty string tolerated. */
  updatedAt: string
  /** Order total in the currency's minor unit. The Sovereign billing
   *  service is OMR-denominated and emits BAISA (1/1000 OMR), so for OMR
   *  this is baisa, not cents — OrdersPage's formatCurrency scales by the
   *  per-currency minor-unit divisor. The `Cents` suffix is the generic
   *  minor-unit label kept for type stability. */
  totalCents: number
  /** ISO-4217 currency code; defaults to OMR (the Sovereign billing
   *  currency) when absent so an omitted code never mis-renders the baisa
   *  amount as 10×-inflated USD. */
  currency: string
  /** The order is paid and its Organization is not launched yet. */
  launchWaits: boolean
  /** Why a paid change of a running Organization is not in force; empty on every other order. */
  changeFailure: string
  /** The order is paid and its Organization was deleted after its launch. */
  deletedAfterLaunch: boolean
  /** Its pay-back began and the money has not moved yet. */
  payingBack: boolean
}

export interface OrdersResponse {
  /** True when the BE returned a non-2xx — the table still renders but
   *  surfaces the "API pending" pill (mirrors BssLandingPage). */
  pendingApi: boolean
  orders: Order[]
}

const EMPTY_ORDERS: OrdersResponse = { pendingApi: true, orders: [] }

/**
 * getOrders — fetch the BSS Orders list for the per-section page.
 *
 * Mirrors getBssOverview: tolerates 404 / 5xx / network error by
 * returning `{ pendingApi: true, orders: [] }` so OrdersPage renders
 * its full table chrome + empty state on first paint with the "API
 * pending" pill in the toolbar (per INVIOLABLE-PRINCIPLES.md #1 —
 * waterfall, first paint is the target-state shape).
 *
 * Backend wire path (when shipped):
 *   browser ──/api/v1/org/orders──▶ catalyst-api ──▶ org orders rollup
 */
export async function getOrders(): Promise<OrdersResponse> {
  let res: Response
  try {
    res = await authedFetch(`${API_BASE}/v1/org/orders`, {
      headers: { Accept: 'application/json' },
    })
  } catch {
    return EMPTY_ORDERS
  }
  if (!res.ok) {
    return EMPTY_ORDERS
  }
  try {
    const body = (await res.json()) as { orders?: unknown } | null
    if (!body || typeof body !== 'object' || !Array.isArray(body.orders)) {
      return { pendingApi: false, orders: [] }
    }
    const orders: Order[] = body.orders
      .map((raw): Order | null => {
        if (!raw || typeof raw !== 'object') return null
        const r = raw as Record<string, unknown>
        const id = typeof r.id === 'string' ? r.id : ''
        if (id === '') return null
        const status = normalizeOrderStatus(r.status)
        return {
          id,
          org: typeof r.tenantOrg === 'string' ? r.tenantOrg : '',
          product: typeof r.product === 'string' ? r.product : '',
          status,
          createdAt: typeof r.createdAt === 'string' ? r.createdAt : '',
          updatedAt: typeof r.updatedAt === 'string' ? r.updatedAt : '',
          totalCents:
            typeof r.totalCents === 'number' && Number.isFinite(r.totalCents)
              ? r.totalCents
              : 0,
          currency:
            typeof r.currency === 'string' && r.currency !== '' ? r.currency : 'OMR',
          launchWaits: r.launchWaits === true,
          changeFailure: typeof r.changeFailure === 'string' ? r.changeFailure : '',
          deletedAfterLaunch: r.deletedAfterLaunch === true,
          payingBack: r.payingBack === true,
        }
      })
      .filter((o): o is Order => o !== null)
    return { pendingApi: false, orders }
  } catch {
    return EMPTY_ORDERS
  }
}

function normalizeOrderStatus(raw: unknown): OrderStatus {
  if (typeof raw !== 'string') return 'pending'
  const s = raw.toLowerCase()
  if (s === 'pending' || s === 'completed' || s === 'failed' || s === 'cancelled') {
    return s
  }
  return 'pending'
}

/* ── Organization roster — Wave 6 PR 6 ───────────────────────────────
 *
 * Source-of-truth: GET /api/v1/organizations (HandleListOrganizations in
 * products/catalyst/bootstrap/api/internal/handler/organization_provisioning.go).
 * That handler returns `{items: [...]}` where each row mirrors
 * store.OrganizationProvisionRecord — id, state, subdomain,
 * domain mode, parent domain, admin email, company name, OTECH FQDN,
 * vCluster name, console host, timestamps.
 *
 * Wave 6 maps that wire shape onto a flatter `OrgRecord` UI type that
 * the Organizations directory consumes. Per ADR-0001 §2.7 (K8s-native
 * multi-Org isolation) the same orchestrator also reconciles an
 * Organization CR (orgs.openova.io/v1), but for the operator's BSS
 * landing view the provisioning-pipeline record is the richer +
 * already-listed source.
 *
 * `plan` and `region` are sourced from the response where the backend
 * populates them; on the current pipeline they are not yet wired so the
 * UI treats them as optional and renders "—" when empty. The list
 * endpoint never 5xxs on an empty store (returns `{items: []}`), so the
 * client returns `[]` on transport failure rather than a zero-filled
 * row to avoid faking presence.
 */

/** Provisioning lifecycle state mirroring store.OrganizationProvisionState. */
export type OrgStatus =
  | 'active'
  | 'trial'
  | 'provisioning'
  | 'suspended'
  | 'failed'
  | 'unknown'

export interface OrgRecord {
  /** Stable identifier (the orchestrator's legacy `org_tenant_id` wire key). */
  id: string
  /** Display name, falling back to the slug when company name absent. */
  orgName: string
  /** Console FQDN (e.g. console.acme.omani.homes). */
  consoleHost: string
  /**
   * Subdomain leaf (e.g. "acme" → acme.omani.homes). Empty for BYO
   * Organizations whose console FQDN doesn't decompose into the pool form.
   */
  subdomain: string
  /** Parent zone (e.g. omani.homes) used to compose the subdomain. */
  parentDomain: string
  /** Plan tier (free|pro|enterprise|...) — null until BE wires it. This is a
   *  LEGACY member on the `plan` wire key that no producer has ever written;
   *  the purchased plan lives on planSlug below. Kept so existing readers
   *  keep compiling, but nothing should bind it. */
  plan: string | null
  /**
   * PlanSlug — the PURCHASED plan (s|m|l|xl|flexi), off the Organization CR's
   * spec.planSlug via the `plan_slug` wire key (#4292, UAT row 7).
   *
   * Distinct from `tier`: tier is the isolation CLASS the Org was created
   * under, planSlug is what the customer bought, and the org-controller sizes
   * the ResourceQuota/LimitRange from this field alone. Empty string when the
   * record declares none — never a fabricated default, because row 7 asserts
   * the CANONICAL value and an invented "s" would be wrong data rather than a
   * safe fallback.
   */
  planSlug: string
  /**
   * Organizations-model spec fields (issue #3378 B1). The orchestrator
   * stamps these on the OrganizationProvisionRecord and the roster feed
   * surfaces them as kind / tier / billing_mode / isolation. Empty string
   * when the record predates the B1 fields (older provisioning runs) — the
   * Organizations directory then falls back to kind-derived defaults so a
   * legacy row still badges sensibly rather than rendering blanks.
   */
  kind: string
  tier: string
  billingMode: string
  isolation: string
  /** Lifecycle status normalized to the UI vocabulary. */
  status: OrgStatus
  /** Hetzner region key (fsn1 / hel1 / ...) — null until BE wires it. */
  region: string | null
  /** Owner email (admin_email from the create call). */
  ownerEmail: string
  /** Provisioned timestamp (ISO 8601). */
  createdAt: string
  /** Last reconcile / update timestamp (ISO 8601). */
  updatedAt: string
  /** Failure detail surfaced for the Status column tooltip. */
  lastError: string
}

/**
 * mapStateToStatus — collapse the pipeline's 9-state machine onto the
 * operator-facing 5-state vocabulary the BSS table renders. The
 * mapping mirrors what an operator wants to see at a glance:
 *
 *   pending|*_provisioned|*_installed|*_created|*_issued → provisioning
 *   tenant_registered|done                                → active
 *   failed                                                → failed
 *   deleted                                               → suspended
 *   anything else                                         → unknown
 */
export function mapStateToStatus(state: string): OrgStatus {
  switch (state) {
    case 'done':
    case 'tenant_registered':
      return 'active'
    case 'failed':
      return 'failed'
    case 'deleted':
      return 'suspended'
    case 'pending':
    case 'vcluster_created':
    case 'bp_charts_installed':
    case 'dns_provisioned':
    case 'certs_issued':
    case 'keycloak_clients_provisioned':
      return 'provisioning'
    default:
      return 'unknown'
  }
}

/** Wire-shape mirror of the BE list-organizations row (the legacy
 *  `org_tenant_id` / `tenant_namespace` JSON keys are the wire contract)
 *  — Partial so future BE additions don't break the FE parse. */
interface OrgRecordWire {
  org_tenant_id?: string
  state?: string
  subdomain?: string
  domain_mode?: string
  byo_domain?: string
  parent_domain?: string
  admin_email?: string
  company_name?: string
  otech_fqdn?: string
  vcluster_name?: string
  tenant_namespace?: string
  console_host?: string
  plan?: string
  // #4292 / UAT row 7 — the purchased plan. The BE emits `plan_slug` (it is
  // the store record's key and mirrors the CR's spec.planSlug). The `plan`
  // key above is a different, never-populated name; reading that one is why
  // the plan stayed null even once the API began emitting the field.
  plan_slug?: string
  region?: string
  // Organizations-model spec fields (issue #3378 B1) — already emitted by
  // the BE row (products/catalyst/bootstrap/api/internal/handler/
  // organization_provisioning.go). Optional so older payloads still parse.
  kind?: string
  tier?: string
  billing_mode?: string
  isolation?: string
  last_error?: string
  created_at?: string
  updated_at?: string
}

function mapOrgRecord(raw: OrgRecordWire): OrgRecord {
  const subdomain = String(raw.subdomain ?? '')
  const parentDomain = String(raw.parent_domain ?? '')
  const companyName = String(raw.company_name ?? '').trim()
  const orgName = companyName !== '' ? companyName : subdomain || String(raw.org_tenant_id ?? '')
  return {
    id: String(raw.org_tenant_id ?? ''),
    orgName,
    consoleHost: String(raw.console_host ?? ''),
    subdomain,
    parentDomain,
    plan: raw.plan && raw.plan !== '' ? String(raw.plan) : null,
    planSlug: String(raw.plan_slug ?? '').trim(),
    kind: String(raw.kind ?? '').trim(),
    tier: String(raw.tier ?? '').trim(),
    billingMode: String(raw.billing_mode ?? '').trim(),
    isolation: String(raw.isolation ?? '').trim(),
    status: mapStateToStatus(String(raw.state ?? '')),
    region: raw.region && raw.region !== '' ? String(raw.region) : null,
    ownerEmail: String(raw.admin_email ?? ''),
    createdAt: String(raw.created_at ?? ''),
    updatedAt: String(raw.updated_at ?? ''),
    lastError: String(raw.last_error ?? ''),
  }
}

/**
 * listOrgRecords — fetch the Organization roster (directory feed).
 *
 * Returns `[]` on network failure or non-2xx so the table renders its
 * empty state rather than crashing the surface (per
 * INVIOLABLE-PRINCIPLES.md #1 — waterfall, target-state shape first
 * time). The handler already returns `{items: []}` on an empty store,
 * so the empty array is the natural happy-path signal too.
 */
export async function listOrgRecords(): Promise<OrgRecord[]> {
  let res: Response
  try {
    res = await authedFetch(`${API_BASE}/v1/organizations`, {
      headers: { Accept: 'application/json' },
    })
  } catch {
    return []
  }
  if (!res.ok) {
    return []
  }
  try {
    const body = (await res.json()) as { items?: OrgRecordWire[] } | null
    if (!body || !Array.isArray(body.items)) return []
    return body.items.map(mapOrgRecord)
  } catch {
    return []
  }
}

/** What a pay-back of an order would do, as read at the moment of the answer. */
export interface PayBackPreview {
  /** Why the order cannot be paid back now; empty when it can. */
  refused: string
  /** The Organization and its data are deleted for good. */
  deletes: boolean
  /** The order changes an Organization that runs: the change is withdrawn, the Organization stays. */
  change: boolean
  /** Why that change failed; empty when nothing is known. */
  failedFor: string
  /** Null when billing refuses the order without asking for its Organization. */
  organization: { name: string; slug: string; status: string } | null
  /** When a launch was first taken; null when none ever was. */
  launchStartedAt: string | null
}

/** What the API said went wrong, or the status when it said nothing. */
async function refusalOf(res: Response): Promise<Error> {
  let detail = `HTTP ${res.status}`
  try {
    const body = (await res.json()) as { detail?: string; error?: string }
    detail = body.detail ?? body.error ?? detail
  } catch {
    // ignore
  }
  return new Error(detail)
}

const payBackPath = (id: string) => `${API_BASE}/v1/org/orders/${encodeURIComponent(id)}/pay-back`

/**
 * previewPayBack — GET /v1/org/orders/{id}/pay-back. Changes nothing. An answer
 * that does not say what would be deleted is an error, never a "nothing".
 */
export async function previewPayBack(id: string): Promise<PayBackPreview> {
  const res = await authedFetch(payBackPath(id), { headers: { Accept: 'application/json' } })
  if (!res.ok) throw await refusalOf(res)
  const body = (await res.json()) as {
    refused?: string
    deletes?: boolean
    change?: boolean
    failed_for?: string
    organization?: { name: string; slug: string; status: string } | null
    launch_started_at?: string | null
  }
  const organization = body.organization ?? null
  if (typeof body.deletes !== 'boolean' || typeof body.refused !== 'string' || (body.deletes && !organization?.name)) {
    throw new Error('The answer does not say what the pay-back would do.')
  }
  return {
    refused: body.refused,
    deletes: body.deletes,
    change: body.change === true,
    failedFor: body.failed_for ?? '',
    organization,
    launchStartedAt: body.launch_started_at ?? null,
  }
}

/**
 * payBackOrder — POST /v1/org/orders/{id}/pay-back. Pays an order back whose
 * launch failed for good. `organization` is the name the person typed; billing
 * compares it. A repeat moves no money. Resolves also when the pay-back only
 * began: billing then finishes it by itself.
 */
export async function payBackOrder(id: string, reason: string, organization: string): Promise<void> {
  const res = await authedFetch(payBackPath(id), {
    method: 'POST',
    headers: { Accept: 'application/json', 'Content-Type': 'application/json' },
    body: JSON.stringify({ reason, organization }),
  })
  if (!res.ok) throw await refusalOf(res)
}
