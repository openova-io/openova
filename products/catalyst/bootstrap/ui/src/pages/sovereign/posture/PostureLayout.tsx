/**
 * PostureLayout — the posture hub of the sovereign-admin console (CMP-052),
 * routes /posture (Overview), /posture/readiness (Readiness) and
 * /posture/security/runtime (Security › Runtime, CMP-101).
 *
 * The grammar every screen shares: a header with the question the screen
 * answers and the age of its oldest input; one filter bar; one tab bar; then
 * the screen. The whole view is in the address (state.ts). wl= narrows the
 * hub to one workload: the Overview then shows that workload (S2) and every
 * other screen reads the workload's scope.
 */
import { useNavigate, useSearch } from '@tanstack/react-router'
import { useResolvedDeploymentId } from '@/shared/lib/useResolvedDeploymentId'
import type { ComplianceScopeRef } from '@/lib/useLiveQuery'
import { errorSentence, RESULTS, SOVEREIGN, useAllSubjects, type SubjectRow } from './api'
import { chooseScope, patch, readState, scopeOf, writeState, type PostureState, type PostureTab } from './state'
import { OverviewTab } from './OverviewTab'
import { ReadinessTab } from './ReadinessTab'
import { RuntimeView } from './security/RuntimeView'
import { WorkloadPanel } from './WorkloadPanel'

/** What a screen of the hub reads and how it changes the address. */
export interface Hub {
  sov: string
  state: PostureState
  /** The scope the routes read; null while a namespace waits for its cluster. */
  scope: ComplianceScopeRef | null
  region: string
  go: (change: Partial<PostureState>, tab?: PostureTab) => void
}

const QUESTIONS = {
  overview: 'How ready and how secure is this scope, and where is the biggest gap?',
  readiness: 'Which control fails most, and where?',
  runtime: 'What happened inside containers?',
  workload: 'Why does this workload score what it scores?',
}

/** The path of each tab. */
const PATHS: Record<PostureTab, string> = { overview: '/posture', readiness: '/posture/readiness', runtime: '/posture/security/runtime' }

const TABS: Array<[PostureTab, string]> = [
  ['overview', 'Overview'],
  ['readiness', 'Readiness'],
  ['runtime', 'Security › Runtime'],
]

/** The keys of one screen, left behind when the tab changes. */
const SCREEN_KEYS: Partial<PostureState> = { view: '', tile: '', open: '', check: '', sort: '', group: '', cols: '' }

export function PostureLayout({ tab }: { tab: PostureTab }) {
  const { deploymentId } = useResolvedDeploymentId()
  const sov = deploymentId ?? ''
  const state = readState(useSearch({ strict: false }) as Record<string, unknown>)
  const navigate = useNavigate()
  // Every subject of the Sovereign gives the choices of the filter bar and the cluster of a namespace.
  const facets = useAllSubjects(sov, SOVEREIGN, '', { sort: 'name' })
  const rows = facets.data ?? []
  const hub: Hub = {
    sov,
    state,
    scope: scopeOf(state, rows[0]?.subject.cluster ?? ''),
    region: state.region,
    go: (change, next = tab) =>
      void navigate({ to: PATHS[next], search: writeState(patch(state, change)) as never }),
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
        <p data-testid="posture-oldest-input" className="text-xs text-[var(--color-text-dim)]">
          Oldest input: n/a — the API does not serve the report times of the producers yet.
        </p>
      </header>
      <FilterBar hub={hub} rows={rows} />
      {facets.error ? <p data-testid="posture-filters-error" className="mb-2 text-xs text-[var(--color-text-dim)]">The choices of the filter bar are not read: {errorSentence(facets.error)}</p> : null}
      <nav role="tablist" className="mb-4 flex gap-2 border-b border-[var(--color-border)]">
        {TABS.map(([t, label]) => (
          <button
            key={t}
            type="button"
            role="tab"
            aria-selected={t === tab}
            data-testid={`posture-tab-${t}`}
            onClick={() => hub.go(SCREEN_KEYS, t)}
            className={`px-3 py-1.5 text-sm ${t === tab ? 'border-b-2 border-[var(--color-accent)] font-semibold' : 'text-[var(--color-text-dim)]'}`}
          >
            {label}
          </button>
        ))}
      </nav>
      {unscoped ? <p data-testid="posture-scope-error" className="text-sm text-[var(--color-text-dim)]">{unscoped}</p> : null}
      {unscoped ? null : tab === 'readiness' ? <ReadinessTab hub={hub} /> : tab === 'runtime' ? <RuntimeView hub={hub} /> : state.wl ? <WorkloadPanel hub={hub} /> : <OverviewTab hub={hub} />}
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

/** The one filter bar: Organization, Environment, Application, Region, Namespace, Kind, Result, Owner side, free text. A scope filter is chosen with chooseScope, which leaves behind the scope filters the reads would not honour beside it. */
function FilterBar({ hub, rows }: { hub: Hub; rows: SubjectRow[] }) {
  const { state: s, go } = hub
  return (
    <div data-testid="posture-filters" className="mb-3 flex flex-wrap items-center gap-3">
      <Select id="org" label="Organization" value={s.org} options={rows.map((r) => r.organization)} onChange={(v) => go(chooseScope('org', v))} />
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
