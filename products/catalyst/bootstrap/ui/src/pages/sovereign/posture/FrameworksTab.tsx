/**
 * FrameworksTab — screen S9 of the posture hub (CMP-123), Frameworks: how do
 * we stand against a named framework, and what is the evidence?
 *
 * Route /posture/frameworks lists every framework route R15 returns for the
 * scope, in the model's order, each with the counts of its controls passing,
 * failing and not measured, its coverage and its score, as the route gives
 * them; the title opens the framework at /posture/frameworks/$fid
 * (FrameworkDetail). R15 judges the cluster of the request only, and a
 * benchmark framework at the scope of the Sovereign only: the screen names
 * that cluster, says "not known" for every other region, and says when the
 * scope leaves the benchmark frameworks out. A draft framework is listed
 * only when the server returns it, to a sovereign-admin, and is marked.
 */
import { errorSentence } from './api'
import type { Hub } from './PostureLayout'
import { DraftMark, FrameworkDetail, FrameworkTiles, NotAssessedLine, ScoreLine, WhereLines } from './FrameworkDetail'
import { LEAVE, typeText, useFrameworks, useWhere } from './frameworks'
import type { FrameworkRow } from './security/reads'

const dim = 'text-[var(--color-text-dim)]'

export function FrameworksTab({ hub }: { hub: Hub }) {
  return hub.fid ? <FrameworkDetail hub={hub} /> : <FrameworkList hub={hub} />
}

function FrameworkList({ hub }: { hub: Hub }) {
  const { sov, scope, go } = hub
  const where = useWhere(hub)
  const list = useFrameworks(sov, scope, where.drafts, where.ready)
  const failed = list.error ? errorSentence(list.error) : ''
  return (
    <div data-testid="posture-frameworks">
      <WhereLines where={where} />
      {scope && scope.scope !== 'sovereign' ? (
        <p data-testid="posture-fw-native-left-out" className={`text-xs ${dim}`}>
          Benchmark frameworks are judged for a whole cluster: clear the narrowing filters to list them.
        </p>
      ) : null}
      {where.gap ? (
        <p data-testid="posture-fw-unknown" className={`text-sm ${dim}`}>{where.gap}</p>
      ) : failed ? (
        <p data-testid="posture-error" className={`text-sm ${dim}`}>{failed}</p>
      ) : !list.data ? (
        <p data-testid="posture-fw-loading" className="text-sm">Reading the frameworks…</p>
      ) : list.data.length === 0 ? (
        <p data-testid="posture-fw-none" className="text-sm">The compliance model has no framework that this session may see in this scope.</p>
      ) : (
        list.data.map((f) => <FrameworkCard key={f.id} row={f} open={() => go(LEAVE, 'frameworks', f.id)} />)
      )}
    </div>
  )
}

function FrameworkCard({ row, open }: { row: FrameworkRow; open: () => void }) {
  return (
    <section data-testid="posture-fw" data-id={row.id} className="mb-4 rounded-md border border-[var(--color-border)] p-3">
      <h3 className="text-sm font-semibold text-[var(--color-text-strong)]">
        <button type="button" data-testid="posture-fw-open" onClick={open} className="underline">
          {row.title}
        </button>
        <DraftMark draft={row.draft} />
      </h3>
      <p className={`mb-2 text-xs ${dim}`}>{typeText(row)}</p>
      <FrameworkTiles id={row.id} row={row} why="" />
      <ScoreLine row={row} why="" />
      <NotAssessedLine row={row} why="" />
    </section>
  )
}
