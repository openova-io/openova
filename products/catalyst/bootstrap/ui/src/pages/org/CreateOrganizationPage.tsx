/**
 * CreateOrganizationPage — operator-facing Organization create form (issue
 * #828, parent epic #825 / Multi-domain Sovereign).
 *
 * The page extends the #804 Organization provisioning pipeline with operator choice
 * over which parent domain hosts the new Organization's free subdomain. A
 * Sovereign at signup brings N parent domains; one is `role: primary`
 * (host of `console.<sovereign>`) and zero-or-more are `role:
 * org-pool` (offered to Organizations). When the operator picks
 * domain_mode=free-subdomain they choose one org-pool parent from the
 * dropdown; the resulting URL is `console.<org-subdomain>.<chosen-parent>`.
 *
 * For domain_mode=byo the operator types the Organization's own apex (e.g.
 * "acme.com") and the back end validates the CNAME points at any
 * parent in the pool.
 *
 * Per docs/INVIOLABLE-PRINCIPLES.md:
 *   #2 (never compromise on quality): the page paints partial state
 *      after submit, surfacing the orchestrator's per-step badges so
 *      the operator knows exactly which gate failed.
 *   #4 (never hardcode): every URL flows through apiUrl() in
 *      org.api.ts; the parent-domain pool is wholly data-driven from
 *      the back end.
 */

import { useEffect, useRef, useState } from 'react'
import { Link } from '@tanstack/react-router'
import { Globe, ServerCog, Plus } from 'lucide-react'
import {
  createOrganization,
  isParentDomainReady,
  listOrganizationRecords,
  listSovereignParentDomains,
  type OrgProvisionRecord,
  type OrgProvisionStepState,
  type OrgDomainMode,
  type SovereignParentDomain,
} from './org.api'
import { useResolvedDeploymentId } from '@/shared/lib/useResolvedDeploymentId'
import {
  useK8sCacheStream,
  type K8sObject,
  type K8sSnapshot,
} from '@/widgets/architecture-graph/useK8sCacheStream'
// Organizations model (issue #3378 B1) — the kind-derived billing default
// that drives the internal door's rendering, plus the one boundary every
// Organization gets.
import {
  kindDefaults,
  ORG_PLAN_SLUGS,
  type OrgBillingMode,
  type OrgKind,
  type OrgPlanSlug,
} from '@/lib/organizations.api'

export interface CreateOrganizationPageProps {
  /** Test seam — supplies the parent-domain pool synchronously. */
  initialParentDomains?: SovereignParentDomain[]
  /** Test seam — disables the parent-domain fetch effect entirely. */
  disableFetch?: boolean
}

export function CreateOrganizationPage({
  initialParentDomains,
  disableFetch = false,
}: CreateOrganizationPageProps = {}) {
  const [pool, setPool] = useState<SovereignParentDomain[]>(
    initialParentDomains?.filter((p) => p.role === 'org-pool') ?? [],
  )
  const [poolLoading, setPoolLoading] = useState<boolean>(
    !initialParentDomains && !disableFetch,
  )
  const [poolError, setPoolError] = useState<string | null>(null)

  const [subdomain, setSubdomain] = useState<string>('')
  const [companyName, setCompanyName] = useState<string>('')
  const [adminEmail, setAdminEmail] = useState<string>('')
  const [domainMode, setDomainMode] =
    useState<OrgDomainMode>('free-subdomain')
  const [parentDomain, setParentDomain] = useState<string>('')
  const [byoDomain, setByoDomain] = useState<string>('')

  // ── Organizations internal door (issue #3378 B1) ──
  // kind drives the kind-derived billingMode default (internal → showback;
  // customer → real). The advanced override exposes billing for the rare org
  // that needs a non-default shape (§2.1 advanced-view override). kind
  // defaults to 'customer' so this page behaves exactly as the legacy
  // Organization create form until the operator picks Internal. Isolation is
  // NOT kind-derived: every Organization gets a dedicated vCluster.
  const [orgKind, setOrgKind] = useState<OrgKind>('customer')
  const [advancedOpen, setAdvancedOpen] = useState<boolean>(false)
  const derived = kindDefaults(orgKind)
  const [billingMode, setBillingMode] = useState<OrgBillingMode>(derived.billingMode)

  // ── The PURCHASED plan (UAT row G7, Refs #4293/#4292) ──
  // The plan sizes the ResourceQuota/LimitRange inside the Organization's
  // vCluster. It does not select the boundary: every plan gets a dedicated
  // vCluster (founder direction 2026-09-10). Options come from ORG_PLAN_SLUGS,
  // the same list the server normalises against, so nothing offered here can
  // be silently coerced on submit.
  //
  // History: while a plan-keyed tier gate existed (free/S → host namespace,
  // M+ → vCluster), this form had no plan input, so every Organization it
  // created was normalised server-side to `s` and could only ever be
  // namespace-backed — the dual-door clause was unsatisfiable from this door.
  //
  // Defaults to `s` — the value the server already substituted — so an operator
  // who ignores this control gets byte-identical behaviour to before.
  const [planSlug, setPlanSlug] = useState<OrgPlanSlug>('s')

  // Isolation is the ONE boundary every Organization gets — shown as a badge,
  // never a choice. A form that let a picked value drift from what the
  // org-controller authors is exactly how a create returned 202 saying
  // `vcluster` while a host namespace was authored (#5857/#6135); with one
  // boundary on every plan there is nothing left to pick.
  const isolation = derived.isolation

  // When kind flips, re-seed billingMode to the kind default UNLESS the
  // operator has opened the advanced override (then their explicit choice
  // sticks). This is what makes "internal → showback render" the moment
  // Internal is selected (DoD-4). Isolation is not re-seeded because it never
  // changes: `kind` never selected the boundary primitive (#4539 / UAT row
  // 100) and the plan no longer does either.
  useEffect(() => {
    if (advancedOpen) return
    setBillingMode(kindDefaults(orgKind).billingMode)
  }, [orgKind, advancedOpen])

  const isInternal = orgKind === 'internal'

  const [submitting, setSubmitting] = useState<boolean>(false)
  const [submitError, setSubmitError] = useState<string | null>(null)
  const [created, setCreated] = useState<OrgProvisionRecord | null>(null)

  useEffect(() => {
    if (disableFetch) return
    let cancelled = false
    setPoolLoading(true)
    listSovereignParentDomains('org-pool')
      .then((items) => {
        if (cancelled) return
        // Filter to org-pool entries only. The back end's
        // /sovereign/parent-domains endpoint accepts ?role= but also
        // surfaces the implicit primary; the Organization create form is only
        // concerned with role=org-pool entries.
        const orgPool = items.filter((p) => p.role === 'org-pool')
        setPool(orgPool)
        // Default the parent-domain dropdown to the first NS-flip-ready
        // entry. Falls back to the first entry when none are ready (the
        // back end will return 503 Retry-After in that case).
        const firstReady =
          orgPool.find((p) => isParentDomainReady(p)) ?? orgPool[0]
        if (firstReady) setParentDomain(firstReady.name)
        setPoolError(null)
      })
      .catch((err: Error) => {
        if (!cancelled) setPoolError(err.message)
      })
      .finally(() => {
        if (!cancelled) setPoolLoading(false)
      })
    return () => {
      cancelled = true
    }
  }, [disableFetch])

  // Pre-select the first parent on initial render when initialParentDomains
  // is supplied (the test seam path).
  useEffect(() => {
    if (initialParentDomains && initialParentDomains.length > 0 && !parentDomain) {
      const orgPool = initialParentDomains.filter((p) => p.role === 'org-pool')
      const firstReady =
        orgPool.find((p) => isParentDomainReady(p)) ?? orgPool[0]
      if (firstReady) setParentDomain(firstReady.name)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [initialParentDomains])

  const consolePreview =
    domainMode === 'free-subdomain'
      ? subdomain && parentDomain
        ? `console.${subdomain}.${parentDomain}`
        : ''
      : byoDomain
        ? `console.${byoDomain}`
        : ''

  async function onSubmit(e: React.FormEvent) {
    e.preventDefault()
    setSubmitError(null)
    setCreated(null)
    setSubmitting(true)
    try {
      const result = await createOrganization({
        subdomain: subdomain.trim().toLowerCase(),
        admin_email: adminEmail.trim(),
        company_name: companyName.trim(),
        domain_mode: domainMode,
        parent_domain:
          domainMode === 'free-subdomain'
            ? parentDomain.trim().toLowerCase()
            : undefined,
        byo_domain:
          domainMode === 'byo' ? byoDomain.trim().toLowerCase() : undefined,
        // Organizations model (issue #3378 B1) — send the resolved shape.
        // The backend re-derives + validates; we send the explicit values
        // so the advanced override round-trips.
        kind: orgKind,
        billing_mode: billingMode,
        // UAT row G7 — the purchased plan. It sizes the ResourceQuota/
        // LimitRange inside the Organization's vCluster; the boundary itself
        // is the same dedicated vCluster on every plan.
        plan_slug: planSlug,
        // #5857 / #6135 (UAT row G7) — send `isolation` ONLY as an explicit
        // assertion when the operator opened Advanced, never as the form's
        // own default. Omitted, the server stamps 'vcluster' (the funnel
        // path, byte-unchanged). Declared, it is a CONSTRAINT ASSERTION: the
        // server accepts 'vcluster' — the boundary every Organization gets —
        // and refuses anything else with HTTP 422 `isolation-plan-conflict`,
        // surfaced verbatim at `org-create-submit-error` (org.api.ts throws
        // with the response body). This form can only ever send 'vcluster'
        // (the request type admits nothing else), so the assertion always
        // agrees.
        //
        // History: `resolveOrgShape` used to let a declared `isolation`
        // override a plan-keyed tier gate, which is how a plan-less create
        // returned 202 saying `vcluster` while a host namespace was authored.
        ...(advancedOpen ? { isolation } : {}),
      })
      setCreated(result)
    } catch (err) {
      setSubmitError((err as Error).message)
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <div data-testid="org-create-page" className="px-6 py-4">
      <div className="mb-4 flex items-center justify-between">
        <div>
          <h1
            data-testid="create-org-title"
            className="text-xl font-semibold text-[var(--color-text-strong)]"
          >
            Create organization
          </h1>
          <p className="text-sm text-[var(--color-text-dim)]">
            {isInternal
              ? 'An internal department — a people, app, and cost boundary on this Sovereign. No marketplace voucher; consumption attributes to the org via showback.'
              : 'A customer organization — provisions its own isolated runtime (per the isolation shown under Defaults, validated server-side at provision time), blueprint charts, DNS, certs, Keycloak realm, and registry entry. Choose a free subdomain under one of this Sovereign’s parent domains or bring an org-owned apex.'}
          </p>
        </div>
      </div>

      {poolError && (
        <div
          data-testid="org-create-pool-error"
          className="mb-4 rounded-md border border-[var(--color-danger)] bg-[var(--color-danger-soft)] p-3 text-sm text-[var(--color-danger)]"
        >
          Failed to load parent-domain pool: {poolError}
        </div>
      )}

      {/* Once the Organization is accepted the form gives way to its
          progress: the same name cannot be sent a second time. */}
      {created ? (
        <CreatedOrganizationProgress accepted={created} />
      ) : (
        <form
          data-testid="org-create-form"
          onSubmit={onSubmit}
          className="grid max-w-2xl gap-4 rounded-md border border-[var(--color-border)] bg-[var(--color-surface)] p-5"
        >
          {/* ── Organizations internal door (issue #3378 B1) ──
              The kind toggle: Internal = a department (this menu's Create),
              Customer = the external door the marketplace funnel uses. The
              kind-derived billingMode and the fixed vCluster boundary render
              beneath, with an advanced override for billing. */}
          <fieldset className="grid gap-2 text-sm" data-testid="create-org-kind">
            <legend className="text-[var(--color-text-dim)]">Organization kind</legend>
            <div className="flex gap-2">
              {(['internal', 'customer'] as OrgKind[]).map((k) => {
                const active = orgKind === k
                return (
                  <button
                    key={k}
                    type="button"
                    data-testid={`create-org-kind-${k}`}
                    aria-pressed={active}
                    onClick={() => setOrgKind(k)}
                    className={`flex-1 rounded-md border px-3 py-2 text-left transition-colors ${
                      active
                        ? 'border-[var(--color-accent)] bg-[var(--color-accent)]/10 text-[var(--color-text-strong)]'
                        : 'border-[var(--color-border)] bg-[var(--color-input)] text-[var(--color-text-dim)] hover:border-[var(--color-accent)]'
                    }`}
                  >
                    <span className="block font-medium capitalize">{k}</span>
                    <span className="block text-xs text-[var(--color-text-dim)]">
                      {k === 'internal'
                        ? 'Department — people/app/cost boundary'
                        : 'Customer — externally billed, own isolated runtime'}
                    </span>
                  </button>
                )
              })}
            </div>
            {/* ── Plan (UAT row G7, Refs #4293/#4292) ──
                The purchased plan. It sizes the ResourceQuota and LimitRange
                inside the Organization's vCluster; the boundary is the same
                dedicated vCluster on every plan. Options come from
                ORG_PLAN_SLUGS — the same list the server normalises against,
                so nothing offered here can be silently coerced on submit. */}
            <label className="grid gap-1 text-sm">
              <span className="text-[var(--color-text-dim)]">Plan</span>
              <select
                data-testid="create-org-plan-select"
                value={planSlug}
                onChange={(e) => setPlanSlug(e.target.value as OrgPlanSlug)}
                className="rounded-md border border-[var(--color-border)] bg-[var(--color-input)] px-3 py-2 text-sm"
              >
                {ORG_PLAN_SLUGS.map((p) => (
                  <option key={p} value={p}>
                    {p.toUpperCase()}
                  </option>
                ))}
              </select>
              <span className="text-xs text-[var(--color-text-dim)]">
                Every plan is built on a dedicated vCluster. The plan sets the
                ResourceQuota and LimitRange that cap it.
              </span>
            </label>
            {/* Kind-derived defaults — the §2.3 values that render the
                moment Internal/Customer is selected. */}
            <div
              data-testid="create-org-defaults"
              className="flex flex-wrap items-center gap-2 rounded-md border border-[var(--color-border)] bg-[var(--color-input)] px-3 py-2 text-xs"
            >
              <span className="text-[var(--color-text-dim)]">Defaults:</span>
              <span
                data-testid="create-org-billing-mode"
                data-mode={billingMode}
                className="rounded-full border border-[var(--color-border)] px-2 py-0.5 font-medium text-[var(--color-text)]"
              >
                billing: {billingMode}
              </span>
              <span
                data-testid="create-org-isolation"
                data-isolation={isolation}
                className="rounded-full border border-[var(--color-border)] px-2 py-0.5 font-medium text-[var(--color-text)]"
              >
                isolation: {isolation}
              </span>
              <button
                type="button"
                data-testid="create-org-advanced-toggle"
                onClick={() => setAdvancedOpen((v) => !v)}
                className="ml-auto text-[var(--color-accent)] hover:underline"
              >
                {advancedOpen ? 'Hide advanced' : 'Advanced override'}
              </button>
            </div>
            {advancedOpen ? (
              <div
                data-testid="create-org-advanced"
                className="grid gap-2 rounded-md border border-[var(--color-border)] bg-[var(--color-input)] p-3 sm:grid-cols-2"
              >
                <label className="grid gap-1">
                  <span className="text-[var(--color-text-dim)]">Billing mode</span>
                  <select
                    data-testid="create-org-billing-select"
                    value={billingMode}
                    onChange={(e) => setBillingMode(e.target.value as OrgBillingMode)}
                    className="rounded-md border border-[var(--color-border)] bg-[var(--color-surface)] px-2 py-1.5"
                  >
                    <option value="real">real</option>
                    <option value="chargeback">chargeback</option>
                    <option value="showback">showback</option>
                  </select>
                </label>
                {/* No isolation picker: every organization gets a dedicated
                    vCluster on every plan, so there is no other boundary to
                    choose. Opening Advanced sends `isolation: vcluster` as an
                    explicit assertion (see the submit body). */}
                <div className="grid gap-1" data-testid="create-org-isolation-fixed">
                  <span className="text-[var(--color-text-dim)]">Isolation</span>
                  <span className="rounded-md border border-[var(--color-border)] bg-[var(--color-surface)] px-2 py-1.5">
                    {isolation} — every organization gets a dedicated vCluster
                  </span>
                </div>
              </div>
            ) : null}
          </fieldset>

          <label className="grid gap-1 text-sm">
            <span className="text-[var(--color-text-dim)]">
              Organization slug
            </span>
            <input
              data-testid="org-create-subdomain"
              type="text"
              required
              pattern="[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?"
              value={subdomain}
              onChange={(e) => setSubdomain(e.target.value)}
              placeholder="acme"
              className="rounded-md border border-[var(--color-border)] bg-[var(--color-input)] px-3 py-2 text-sm"
            />
            <span className="text-xs text-[var(--color-text-dim)]">
              Used in resource names (namespace and per-Org resources) and the
              URL when the organization picks free-subdomain mode.
            </span>
          </label>

          <label className="grid gap-1 text-sm">
            <span className="text-[var(--color-text-dim)]">Company name</span>
            <input
              data-testid="org-create-company"
              type="text"
              value={companyName}
              onChange={(e) => setCompanyName(e.target.value)}
              placeholder="Acme Corp"
              className="rounded-md border border-[var(--color-border)] bg-[var(--color-input)] px-3 py-2 text-sm"
            />
          </label>

          <label className="grid gap-1 text-sm">
            <span className="text-[var(--color-text-dim)]">Admin email</span>
            <input
              data-testid="org-create-email"
              type="email"
              required
              value={adminEmail}
              onChange={(e) => setAdminEmail(e.target.value)}
              placeholder="admin@acme.com"
              className="rounded-md border border-[var(--color-border)] bg-[var(--color-input)] px-3 py-2 text-sm"
            />
          </label>

          <fieldset className="grid gap-2">
            <legend className="text-sm text-[var(--color-text-dim)]">
              Domain mode
            </legend>
            <label
              className="flex cursor-pointer items-start gap-3 rounded-md border border-[var(--color-border)] p-3 hover:bg-[var(--color-surface-strong,_rgba(255,255,255,0.04))]"
              data-testid="org-create-mode-free"
            >
              <input
                type="radio"
                name="domain-mode"
                value="free-subdomain"
                checked={domainMode === 'free-subdomain'}
                onChange={() => setDomainMode('free-subdomain')}
                className="mt-1"
              />
              <span className="grid gap-1">
                <span className="flex items-center gap-2 text-sm font-medium">
                  <Globe className="h-4 w-4" />
                  Free subdomain on a Sovereign parent
                </span>
                <span className="text-xs text-[var(--color-text-dim)]">
                  Console URL becomes
                  <code className="ml-1 rounded bg-[var(--color-input)] px-1">
                    console.&lt;slug&gt;.&lt;parent&gt;
                  </code>
                  . Pick the parent below.
                </span>
              </span>
            </label>

            <label
              className="flex cursor-pointer items-start gap-3 rounded-md border border-[var(--color-border)] p-3 hover:bg-[var(--color-surface-strong,_rgba(255,255,255,0.04))]"
              data-testid="org-create-mode-byo"
            >
              <input
                type="radio"
                name="domain-mode"
                value="byo"
                checked={domainMode === 'byo'}
                onChange={() => setDomainMode('byo')}
                className="mt-1"
              />
              <span className="grid gap-1">
                <span className="flex items-center gap-2 text-sm font-medium">
                  <ServerCog className="h-4 w-4" />
                  Bring your own domain
                </span>
                <span className="text-xs text-[var(--color-text-dim)]">
                  The organization owns an apex (e.g.
                  <code className="mx-1 rounded bg-[var(--color-input)] px-1">
                    acme.com
                  </code>
                  ) and CNAMEs
                  <code className="mx-1 rounded bg-[var(--color-input)] px-1">
                    console.acme.com
                  </code>
                  at any parent in this Sovereign&apos;s pool.
                </span>
              </span>
            </label>
          </fieldset>

          {domainMode === 'free-subdomain' && (
            <label className="grid gap-1 text-sm" data-testid="org-create-parent-row">
              <span className="text-[var(--color-text-dim)]">Parent domain</span>
              <select
                data-testid="org-create-parent-select"
                value={parentDomain}
                onChange={(e) => setParentDomain(e.target.value)}
                disabled={poolLoading || pool.length === 0}
                className="rounded-md border border-[var(--color-border)] bg-[var(--color-input)] px-3 py-2 text-sm"
                required
              >
                {poolLoading && <option value="">Loading…</option>}
                {!poolLoading && pool.length === 0 && (
                  <option value="">
                    No pool parents available — contact the Sovereign
                    operator
                  </option>
                )}
                {pool.map((p) => {
                  const ready = isParentDomainReady(p)
                  return (
                    <option
                      key={p.name}
                      value={p.name}
                      disabled={!ready}
                      data-testid={`org-create-parent-option-${p.name}`}
                    >
                      {p.name}
                      {ready ? '' : ` (${p.flipStatus.replace('-', ' ')})`}
                    </option>
                  )
                })}
              </select>
            </label>
          )}

          {domainMode === 'byo' && (
            <label className="grid gap-1 text-sm">
              <span className="text-[var(--color-text-dim)]">Organization apex domain</span>
              <input
                data-testid="org-create-byo"
                type="text"
                required
                value={byoDomain}
                onChange={(e) => setByoDomain(e.target.value)}
                placeholder="acme.com"
                className="rounded-md border border-[var(--color-border)] bg-[var(--color-input)] px-3 py-2 text-sm"
              />
              <span className="text-xs text-[var(--color-text-dim)]">
                Ask the Organization to add a CNAME from
                <code className="mx-1 rounded bg-[var(--color-input)] px-1">
                  console.{byoDomain || '<their-domain>'}
                </code>
                to any of this Sovereign&apos;s parent domains in the pool
                before submitting; the orchestrator validates the CNAME
                and refuses to advance until it points here.
              </span>
            </label>
          )}

          <div className="rounded-md border border-dashed border-[var(--color-border)] bg-[var(--color-input)] p-3 text-sm">
            <span className="text-[var(--color-text-dim)]">Console URL preview: </span>
            <code data-testid="org-create-url-preview" className="font-mono text-[var(--color-text-strong)]">
              {consolePreview || '—'}
            </code>
          </div>

          {submitError && (
            <div
              data-testid="org-create-submit-error"
              className="rounded-md border border-[var(--color-danger)] bg-[var(--color-danger-soft)] p-3 text-sm text-[var(--color-danger)]"
            >
              {submitError}
            </div>
          )}

          <button
            type="submit"
            disabled={submitting}
            data-testid="org-create-submit"
            className="inline-flex items-center justify-center gap-2 rounded-md bg-[var(--color-accent)] px-4 py-2 text-sm font-medium text-white disabled:opacity-50"
          >
            <Plus className="h-4 w-4" />
            {submitting ? 'Provisioning…' : 'Create organization'}
          </button>
        </form>
      )}
    </div>
  )
}

/* The kinds whose events say that the new Organization moved on. A module
 * constant: the stream hook reopens when the array's identity changes. */
const PROGRESS_KINDS = ['organization', 'namespace'] as const

function observed(snapshot: K8sSnapshot, kind: string, name: string): K8sObject[] {
  return [...snapshot.entries()]
    .filter(([key, obj]) => key.startsWith(`${kind}:`) && obj.metadata?.name === name)
    .map(([, obj]) => obj)
}

/* The phase the Organization resource itself reports: the field the API's
 * directory reads too (`status.vcluster.phase`, else the Ready condition). */
function organizationPhase(obj: K8sObject): string {
  const status = obj.status as
    | {
        vcluster?: { phase?: string }
        conditions?: { type?: string; status?: string }[]
      }
    | undefined
  if (status?.vcluster?.phase) return status.vcluster.phase
  const ready = status?.conditions?.find((c) => c.type === 'Ready')
  return ready?.status === 'True' ? 'Ready' : ''
}

/**
 * CreatedOrganizationProgress — what the page shows once the API accepted the
 * Organization. It follows the real state: every event of the Organization on
 * the console's resource stream reads its record once, no timer.
 */
function CreatedOrganizationProgress({ accepted }: { accepted: OrgProvisionRecord }) {
  const [record, setRecord] = useState(accepted)
  const regionRef = useRef<HTMLElement>(null)
  const { deploymentId } = useResolvedDeploymentId()
  const { snapshot, status } = useK8sCacheStream(deploymentId ?? '', {
    enabled: !!deploymentId,
    kinds: PROGRESS_KINDS,
  })

  // The button that had the focus is gone with the form: the progress takes it
  // (and the browser scrolls to it).
  useEffect(() => {
    regionRef.current?.focus()
  }, [])

  const organizations = observed(snapshot, 'organization', accepted.subdomain)
  const namespaces = observed(snapshot, 'namespace', accepted.tenant_namespace)
  const seen = [...organizations, ...namespaces]
    .map((o) => o.metadata?.resourceVersion ?? '')
    .join(',')

  useEffect(() => {
    let superseded = false
    listOrganizationRecords()
      .then((records) => {
        const current = records.find((r) => r.subdomain === accepted.subdomain)
        if (!superseded && current) setRecord({ ...current, steps: current.steps ?? {} })
      })
      .catch(() => {
        // The last known state stays on the page; the next event reads again.
      })
    return () => {
      superseded = true
    }
  }, [accepted.subdomain, seen, status])

  const phases = organizations.map(organizationPhase)
  const ready = record.state === 'done' || phases.includes('Ready')
  const failed = !ready && (record.state === 'failed' || phases.includes('Failed'))
  const title = ready
    ? `${record.subdomain} is ready`
    : failed
      ? `Provisioning ${record.subdomain} failed`
      : `Provisioning ${record.subdomain}`

  return (
    <section
      ref={regionRef}
      tabIndex={-1}
      aria-labelledby="org-create-result-title"
      data-testid="org-create-result"
      data-state={ready ? 'ready' : failed ? 'failed' : 'provisioning'}
      className="max-w-2xl rounded-md border border-[var(--color-border)] bg-[var(--color-surface)] p-4"
    >
      <div aria-live="polite" className="mb-3">
        <h2
          id="org-create-result-title"
          data-testid="org-create-result-title"
          className="text-sm font-medium"
        >
          {title}
        </h2>
        {!ready && !failed && (
          <p className="text-xs text-[var(--color-text-dim)]">
            This takes a few minutes. The steps below update by themselves; you
            can leave this page, the work goes on.
          </p>
        )}
      </div>
      <dl className="mb-3 grid grid-cols-2 gap-2 text-xs">
        <dt className="text-[var(--color-text-dim)]">Console URL</dt>
        <dd className="font-mono">
          <a
            data-testid="org-create-result-console-href"
            href={`https://${accepted.console_host}`}
            target="_blank"
            rel="noopener noreferrer"
            className="text-[var(--color-accent)] hover:underline"
          >
            {accepted.console_host}
          </a>
        </dd>
        {accepted.parent_domain && (
          <>
            <dt className="text-[var(--color-text-dim)]">Parent domain</dt>
            <dd className="font-mono" data-testid="org-create-result-parent">
              {accepted.parent_domain}
            </dd>
          </>
        )}
        <dt className="text-[var(--color-text-dim)]">Organization ID</dt>
        <dd className="font-mono">{accepted.org_tenant_id}</dd>
      </dl>
      <ProvisionSteps steps={record.steps} />
      {record.last_error && (
        <div className="mt-2 text-xs text-[var(--color-danger)]">{record.last_error}</div>
      )}
      <div className="mt-4 flex gap-4 text-sm">
        {ready && (
          <Link
            to={'/organizations/$org' as never}
            params={{ org: record.subdomain } as never}
            data-testid="org-create-result-open"
            className="font-medium text-[var(--color-accent)] hover:underline"
          >
            Open {record.subdomain}
          </Link>
        )}
        <Link
          to={'/organizations' as never}
          data-testid="org-create-result-list"
          className="text-[var(--color-accent)] hover:underline"
        >
          All organizations
        </Link>
      </div>
    </section>
  )
}

// provisionStepItems — the ordered timeline entries for a provisioning
// payload. #5489: the API omits `steps.vcluster` for an Organization
// observed as namespace-backed (authored before every plan became
// vCluster-backed; no vCluster was ever provisioned for it), so only the
// steps the payload actually carries render — the old fixed list painted a
// "vCluster: done" dot over an object that does not exist. Exported for
// the unit test; the render below is a straight map over this.
export function provisionStepItems(
  steps: OrgProvisionRecord['steps'],
): { key: keyof OrgProvisionRecord['steps']; label: string; state: OrgProvisionStepState }[] {
  const ordered: { key: keyof OrgProvisionRecord['steps']; label: string }[] = [
    { key: 'vcluster', label: 'vCluster' },
    { key: 'bp_charts', label: 'Charts' },
    { key: 'dns', label: 'DNS' },
    { key: 'certs', label: 'Certs' },
    { key: 'keycloak_clients', label: 'Keycloak' },
    { key: 'registry', label: 'Registry' },
  ]
  return ordered.flatMap((s) => {
    const state = steps[s.key]
    return state ? [{ ...s, state }] : []
  })
}

function ProvisionSteps({
  steps,
}: {
  steps: OrgProvisionRecord['steps']
}) {
  const items = provisionStepItems(steps)
  return (
    <div className="flex flex-wrap items-center gap-2">
      {items.map((s, i) => {
        const state = s.state
        const cls =
          state === 'done'
            ? 'bg-[var(--color-success,#16a34a)]'
            : state === 'failed'
              ? 'bg-[var(--color-danger,#dc2626)]'
              : 'bg-[var(--color-text-dim,#9ca3af)]'
        return (
          <span key={s.key} className="flex items-center gap-1 text-xs">
            <span
              className={`inline-block h-2 w-2 rounded-full ${cls}`}
              data-testid={`org-create-step-${s.key}-${state}`}
              aria-label={`${s.label}: ${state}`}
            />
            <span>{s.label}</span>
            {i < items.length - 1 && (
              <span className="text-[var(--color-text-dim)]">→</span>
            )}
          </span>
        )
      })}
    </div>
  )
}
