/**
 * PostureLayout — the posture hub of the sovereign-admin console (CMP-052),
 * routes /posture (Overview), /posture/readiness (Readiness),
 * /posture/security/vulnerabilities, /hardening and /network-secrets (Security ›
 * Vulnerabilities, Hardening, Network and secrets, CMP-093),
 * /posture/security/runtime (Security › Runtime, CMP-101), /posture/frameworks and
 * /posture/frameworks/$fid (Frameworks and one framework, CMP-123), /posture/decisions
 * (Decisions, CMP-082), /posture/clusters (Clusters, CMP-150), /posture/policies
 * (Policies, CMP-072), /posture/history (History, CMP-131) and /posture/resilience
 * (Resilience, CMP-113).
 *
 * The grammar every screen shares: a header with the question the screen
 * answers and its oldest input; one filter bar; one tab bar; then the
 * screen. The header reads route R18 (InputsLine): the oldest last report of
 * the producers of the regions in view, each producer that is stale (rule
 * 9: the figures still show, with the mark), and each region in view whose
 * findings the figures leave out, with its reason. The whole view is in the address (state.ts). wl= narrows the
 * hub to one workload: the Overview then shows that workload (S2) and every
 * other screen reads the workload's scope.
 *
 * On the host of an Organization (an Organization session, CMP-141) the hub
 * reads the routes of the Organization (ORGANIZATION_HUB): the API forces the
 * scope to the Organization of the session, so every figure is of that
 * Organization. The regions (route R18) and the policies and their modes are
 * the Sovereign's: their tabs, the header line and the Organization filter
 * are not shown, and a sentence says why.
 */
import { useNavigate, useParams, useSearch } from '@tanstack/react-router'
import { useResolvedDeploymentId } from '@/shared/lib/useResolvedDeploymentId'
import { useConsoleScope } from '@/shared/lib/useConsoleScope'
import { ORGANIZATION_HUB } from '@/lib/liveStream'
import type { ComplianceScopeRef } from '@/lib/useLiveQuery'
import { errorSentence, RESULTS, SOVEREIGN, useAllSubjects, useClusters, type SubjectRow } from './api'
import { chooseScope, patch, readState, scopeOf, writeState, type PostureState, type PostureTab } from './state'
import { OverviewTab } from './OverviewTab'
import { ReadinessTab } from './ReadinessTab'
import { ClustersTab, PRODUCER_TITLES } from './ClustersTab'
import { DecisionsTab } from './DecisionsTab'
import { FrameworksTab } from './FrameworksTab'
import { PoliciesTab } from './PoliciesTab'
import { HistoryTab } from './HistoryTab'
import { ResilienceTab } from './ResilienceTab'
import { RuntimeView } from './security/RuntimeView'
import { VulnerabilitiesView } from './security/VulnerabilitiesView'
import { HardeningView } from './security/HardeningView'
import { NetworkSecretsView } from './security/NetworkSecretsView'
import { WorkloadPanel } from './WorkloadPanel'

/** What a screen of the hub reads and how it changes the address. */
export interface Hub {
  sov: string
  state: PostureState
  /** The scope the routes read; null while a namespace waits for its cluster. */
  scope: ComplianceScopeRef | null
  region: string
  /** The framework the path /posture/frameworks/$fid names; '' on every other path. */
  fid: string
  /** framework: the framework the tab Frameworks opens; by default the one open while the tab stays, none when it changes. */
  go: (change: Partial<PostureState>, tab?: PostureTab, framework?: string) => void
}

const QUESTIONS = {
  overview: 'How ready and how secure is this scope, and where is the biggest gap?',
  readiness: 'Which control fails most, and where?',
  vulnerabilities: 'Which fix removes the most risk, and what is late?',
  runtime: 'What happened inside containers?',
  hardening: 'Can a compromised container escape, and are guardrails on?',
  'network-secrets': 'Is traffic limited, and are secrets kept out of images and manifests?',
  frameworks: 'How do we stand against a named framework, and what is the evidence?',
  decisions: 'What have I asked for, and what waits for me?',
  clusters: 'Is every region equipped and reporting?',
  policies: 'Which guardrails are on, and what would enforcing one break?',
  history: 'How has the posture of this scope moved day by day, and what changed between two days?',
  resilience: 'Can this scope be restored, and does each Application run where it should?',
  workload: 'Why does this workload score what it scores?',
}

/** The path of each tab. */
const PATHS: Record<PostureTab, string> = {
  overview: '/posture',
  readiness: '/posture/readiness',
  vulnerabilities: '/posture/security/vulnerabilities',
  runtime: '/posture/security/runtime',
  hardening: '/posture/security/hardening',
  'network-secrets': '/posture/security/network-secrets',
  frameworks: '/posture/frameworks',
  decisions: '/posture/decisions',
  clusters: '/posture/clusters',
  policies: '/posture/policies',
  history: '/posture/history',
  resilience: '/posture/resilience',
}

const TABS: Array<[PostureTab, string]> = [
  ['overview', 'Overview'],
  ['readiness', 'Readiness'],
  ['vulnerabilities', 'Security › Vulnerabilities'],
  ['runtime', 'Security › Runtime'],
  ['hardening', 'Security › Hardening'],
  ['network-secrets', 'Security › Network and secrets'],
  ['frameworks', 'Frameworks'],
  ['decisions', 'Decisions'],
  ['clusters', 'Clusters'],
  ['policies', 'Policies'],
  ['history', 'History'],
  ['resilience', 'Resilience'],
]

/** The tabs of the Sovereign's own: not shown on the host of an Organization. */
const SOVEREIGN_TABS: ReadonlySet<PostureTab> = new Set<PostureTab>(['clusters', 'policies'])

/** The keys of one screen, left behind when the tab changes. */
const SCREEN_KEYS: Partial<PostureState> = { view: '', tile: '', open: '', check: '', sort: '', group: '', cols: '', from: '', to: '' }

export function PostureLayout({ tab }: { tab: PostureTab }) {
  const { deploymentId } = useResolvedDeploymentId()
  const session = useConsoleScope()
  // Nothing is read until the scope of the session is known: an Organization session reads only the routes of its Organization.
  const orgHub = !session.loading && session.orgScoped
  const sov = session.loading ? '' : orgHub ? ORGANIZATION_HUB : (deploymentId ?? '')
  const state = readState(useSearch({ strict: false }) as Record<string, unknown>)
  const navigate = useNavigate()
  const { fid = '' } = useParams({ strict: false }) as { fid?: string }
  // Every subject of the Sovereign gives the choices of the filter bar and the cluster of a namespace.
  const facets = useAllSubjects(sov, SOVEREIGN, '', { sort: 'name' })
  const rows = facets.data ?? []
  const hub: Hub = {
    sov,
    state,
    scope: scopeOf(state, rows[0]?.subject.cluster ?? ''),
    region: state.region,
    fid,
    go: (change, next = tab, framework = next === tab ? fid : '') =>
      void navigate({
        to: next === 'frameworks' && framework ? `${PATHS.frameworks}/${encodeURIComponent(framework)}` : PATHS[next],
        search: writeState(patch(state, change)) as never,
      }),
  }
  // A namespace without a region takes its cluster from that read: one that failed or found no subject names none.
  const unscoped = hub.scope === null && !facets.isPending ? `The namespace ${state.ns} is not read: ${facets.error ? errorSentence(facets.error) : 'no subject names its cluster; choose a region.'}` : ''
  return (
    <div data-testid="posture-hub" data-tab={tab} className="p-4">
      <header className="mb-3">
        <h1 className="text-lg font-semibold text-[var(--color-text-strong)]">Posture</h1>
        <p data-testid="posture-question" className="text-sm text-[var(--color-text)]">
          {state.wl && tab === 'overview' ? QUESTIONS.workload : QUESTIONS[tab]}
        </p>
        {orgHub ? (
          <p data-testid="posture-org-hidden" className="text-xs text-[var(--color-text-dim)]">
            The posture of the Organization {session.org ?? 'of this session'}. The regions, the policies and their modes are the Sovereign&apos;s: its sovereign-admin reads them.
          </p>
        ) : (
          <InputsLine sov={sov} region={state.region} />
        )}
      </header>
      <FilterBar hub={hub} rows={rows} orgHub={orgHub} />
      {facets.error ? <p data-testid="posture-filters-error" className="mb-2 text-xs text-[var(--color-text-dim)]">The choices of the filter bar are not read: {errorSentence(facets.error)}</p> : null}
      <nav role="tablist" className="mb-4 flex gap-2 border-b border-[var(--color-border)]">
        {TABS.filter(([t]) => !orgHub || !SOVEREIGN_TABS.has(t)).map(([t, label]) => (
          <button
            key={t}
            type="button"
            role="tab"
            aria-selected={t === tab}
            data-testid={`posture-tab-${t}`}
            onClick={() => hub.go(SCREEN_KEYS, t, '')}
            className={`px-3 py-1.5 text-sm ${t === tab ? 'border-b-2 border-[var(--color-accent)] font-semibold' : 'text-[var(--color-text-dim)]'}`}
          >
            {label}
          </button>
        ))}
      </nav>
      {orgHub && SOVEREIGN_TABS.has(tab) ? <p data-testid="posture-tab-sovereign-only" className="text-sm text-[var(--color-text-dim)]">This screen is the Sovereign&apos;s and is not read for an Organization: choose another tab.</p> : null}
      {unscoped ? <p data-testid="posture-scope-error" className="text-sm text-[var(--color-text-dim)]">{unscoped}</p> : null}
      {unscoped || (orgHub && SOVEREIGN_TABS.has(tab)) ? null : tab === 'readiness' ? <ReadinessTab hub={hub} /> : tab === 'vulnerabilities' ? <VulnerabilitiesView hub={hub} /> : tab === 'runtime' ? <RuntimeView hub={hub} /> : tab === 'hardening' ? <HardeningView hub={hub} /> : tab === 'network-secrets' ? <NetworkSecretsView hub={hub} /> : tab === 'frameworks' ? <FrameworksTab hub={hub} /> : tab === 'decisions' ? <DecisionsTab hub={hub} /> : tab === 'clusters' ? <ClustersTab hub={hub} /> : tab === 'policies' ? <PoliciesTab hub={hub} /> : tab === 'history' ? <HistoryTab hub={hub} /> : tab === 'resilience' ? <ResilienceTab hub={hub} /> : state.wl ? <WorkloadPanel hub={hub} /> : <OverviewTab hub={hub} />}
    </div>
  )
}

const uniq = (xs: string[]) => [...new Set(xs.filter(Boolean))].sort()

function Select({ id, label, value, options, onChange }: { id: string; label: string; value: string; options: string[]; onChange: (v: string) => void }) {
  return (
    <label className="text-xs text-[var(--color-text-dim)]">
      {label}{' '}
      <select data-testid={`posture-filter-${id}`} value={value} onChange={(e) => onChange(e.target.value)}>
        <option value="">all</option>
        {uniq([...options, value]).map((o) => (
          <option key={o} value={o}>{o}</option>
        ))}
      </select>
    </label>
  )
}

/** The one filter bar (no Organization on the host of an Organization): Organization, Environment, Application, Region, Namespace, Kind, Result, Owner side, free text. A scope filter is chosen with chooseScope, which leaves behind the scope filters the reads would not honour beside it. */
function FilterBar({ hub, rows, orgHub }: { hub: Hub; rows: SubjectRow[]; orgHub: boolean }) {
  const { state: s, go } = hub
  return (
    <div data-testid="posture-filters" className="mb-3 flex flex-wrap items-center gap-3">
      {orgHub ? null : <Select id="org" label="Organization" value={s.org} options={rows.map((r) => r.organization)} onChange={(v) => go(chooseScope('org', v))} />}
      <Select
        id="env"
        label="Environment"
        value={s.env}
        options={rows.filter((r) => !s.org || r.organization === s.org).map((r) => r.environment)}
        onChange={(v) => go(chooseScope('env', v))}
      />
      <Select
        id="app"
        label="Application"
        value={s.app ? `${s.org}/${s.app}` : ''}
        options={rows.filter((r) => r.application).map((r) => `${r.organization}/${r.application}`)}
        onChange={(v) => go(chooseScope('app', v))}
      />
      <Select id="region" label="Region" value={s.region} options={rows.map((r) => r.subject.cluster)} onChange={(region) => go({ region })} />
      <Select
        id="ns"
        label="Namespace"
        value={s.ns ? `${s.region}/${s.ns}` : ''}
        options={rows.filter((r) => r.subject.namespace).map((r) => `${r.subject.cluster}/${r.subject.namespace}`)}
        onChange={(v) => go(chooseScope('ns', v))}
      />
      <Select id="kind" label="Kind" value={s.kind} options={rows.map((r) => r.subject.kind)} onChange={(kind) => go({ kind })} />
      <Select id="result" label="Result" value={s.result} options={[...RESULTS]} onChange={(result) => go({ result })} />
      <Select id="owner" label="Owner side" value={s.owner} options={['organization', 'sovereign']} onChange={(owner) => go({ owner })} />
      <input
        key={s.q}
        data-testid="posture-filter-q"
        placeholder="Subject name"
        defaultValue={s.q}
        onKeyDown={(e) => e.key === 'Enter' && go({ q: e.currentTarget.value.trim() })}
        onBlur={(e) => e.currentTarget.value.trim() !== s.q && go({ q: e.currentTarget.value.trim() })}
        className="rounded border border-[var(--color-border)] bg-[var(--color-bg)] px-2 py-0.5 text-xs"
      />
      {s.wl ? (
        <button type="button" data-testid="posture-filter-wl" onClick={() => go({ wl: '', open: '' })} className="text-xs">
          Workload {s.wl} ✕
        </button>
      ) : null}
    </div>
  )
}

/**
 * The inputs of the screen, from route R18 for the regions in view: the
 * oldest last report of their producers; each stale producer (its figures
 * still show, with this mark); each region whose findings the figures leave
 * out, with the reason. A failed read says so.
 */
function InputsLine({ sov, region }: { sov: string; region: string }) {
  const clusters = useClusters(sov)
  const items = (clusters.data?.items ?? []).filter((i) => !region || i.cluster === region)
  const cells = items.flatMap((i) => i.producers.map((p) => ({ ...p, region: i.cluster })))
  const oldest = cells.filter((c) => c.lastReport).sort((a, b) => Date.parse(a.lastReport ?? '') - Date.parse(b.lastReport ?? ''))[0]
  const text = clusters.error
    ? `Oldest input: not read — ${errorSentence(clusters.error)}`
    : !clusters.data
      ? 'Oldest input: …'
      : oldest
        ? `Oldest input: ${PRODUCER_TITLES[oldest.producer]} in ${oldest.region}, last report ${oldest.lastReport}.`
        : 'Oldest input: n/a — no producer of the regions in view has reported.'
  return (
    <>
      <p data-testid="posture-oldest-input" className="text-xs text-[var(--color-text-dim)]">{text}</p>
      {cells.filter((c) => c.state === 'stale').map((c) => (
        <p key={`${c.region}|${c.producer}`} data-testid="posture-stale" className="text-xs text-[var(--color-text-dim)]">
          Stale: {PRODUCER_TITLES[c.producer]} in {c.region}. {c.reason}.
        </p>
      ))}
      {items.filter((i) => i.state !== 'delivered').map((i) => (
        <p key={i.cluster} data-testid="posture-region-left-out" className="text-xs text-[var(--color-text-dim)]">
          {i.cluster} is not in these figures: {i.reason}.
        </p>
      ))}
    </>
  )
}
