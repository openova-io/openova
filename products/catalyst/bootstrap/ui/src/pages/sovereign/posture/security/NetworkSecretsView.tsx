/**
 * NetworkSecretsView — a screen of the posture hub (CMP-093), Security ›
 * Network and secrets: is traffic limited, and are secrets kept out of
 * images and manifests?
 *
 * Reads: route R2 (the checks of the axes zero-trust and secrets, every
 * region of the request or the one region= names) and route R3 (the failing
 * findings of a check, and of exposed-secret-none for the view Found in
 * images). The finding of a secret names the rules that found it, never the
 * secret: the route serves no image and no file path of a secret, and the
 * view says so.
 *
 * Tiles: checks failing (a filter, tile=checks-failing), secrets found in
 * images. Views (view=): Checks, Found in images. A check opens its failing
 * workloads (open=<check>).
 */
import type { CheckRow } from '../api'
import { errorSentence } from '../api'
import { toggleTile } from '../state'
import type { Hub } from '../PostureLayout'
import { Tile, Tiles } from '../kit/Tile'
import { CheckDrawer, CheckTable, FailingTable } from './CheckList'
import { failingOf, measured, useCheckAnswer, useFailing } from './reads'

/** The axes of this screen and the check of the scanner's secret reports. */
const AXES = ['zero-trust', 'secrets'] as const
export const SECRET_CHECK = 'exposed-secret-none'

/** What the route does not serve of a secret found in an image. */
export const NO_IMAGE_PATH = 'The route names the rules that found a secret in the images of a workload; it serves no image and no file path of a secret.'

const VIEWS: Array<['' | 'found', string]> = [
  ['', 'Checks'],
  ['found', 'Found in images'],
]

/** The checks failing among rows: a number only when one or more of them has a measured result. */
function checksFailing(rows: CheckRow[]): { value: number | null; reason: string } {
  if (rows.length === 0) return { value: null, reason: 'The compliance model has no check of the axes zero-trust and secrets.' }
  if (!rows.some((r) => measured(r.counts))) return { value: null, reason: 'No result of a check of these axes is measured in this scope.' }
  return { value: rows.filter((r) => r.counts.fail > 0).length, reason: '' }
}

export function NetworkSecretsView({ hub }: { hub: Hub }) {
  const { sov, state: s, scope, region, go } = hub
  const answer = useCheckAnswer(sov, scope, region)
  const view = VIEWS.find(([v]) => v === s.view)?.[0] ?? ''
  const rows = answer.data?.items.filter((c) => (AXES as readonly string[]).includes(c.axis)) ?? []
  const secretRow = rows.find((c) => c.id === SECRET_CHECK)
  const found = useFailing(sov, scope, region, view === 'found' && secretRow && measured(secretRow.counts) ? SECRET_CHECK : '')
  const error = answer.error ? errorSentence(answer.error) : ''
  const failing = error ? { value: null, reason: error } : answer.data ? checksFailing(rows) : { value: undefined, reason: '' }
  const secrets = error ? { value: null, reason: error } : answer.data ? failingOf(secretRow, SECRET_CHECK) : { value: undefined, reason: '' }
  const shown = s.tile === 'checks-failing' ? rows.filter((r) => r.counts.fail > 0) : rows

  return (
    <div data-testid="posture-network-secrets">
      <Tiles>
        <Tile
          id="ns-checks-failing"
          label="Checks failing"
          value={failing.value}
          reason={failing.reason}
          hint="checks of the axes zero-trust and secrets with a failing workload"
          active={s.tile === 'checks-failing'}
          onToggle={() => go({ ...toggleTile(s, 'checks-failing'), view: '' })}
        />
        <Tile id="ns-secrets" label="Secrets found in images" value={secrets.value} reason={secrets.reason} hint="workloads whose images hold a secret" />
      </Tiles>
      <div role="tablist" className="mb-2 flex gap-2 text-xs">
        {VIEWS.map(([v, label]) => (
          <button key={label} type="button" role="tab" aria-selected={view === v} data-testid={`posture-ns-view-${v || 'checks'}`} onClick={() => go({ view: v, group: '', sort: '', cols: '', open: '' })}>
            {label}
          </button>
        ))}
      </div>
      {error ? (
        <p data-testid="posture-error" className="text-sm text-[var(--color-text-dim)]">{error}</p>
      ) : view === '' ? (
        <CheckTable
          testId="posture-ns-checks"
          rows={shown}
          read={!!answer.data}
          s={s}
          go={go}
          empty={rows.length === 0 ? 'The compliance model has no check of the axes zero-trust and secrets.' : 'No check of this view matches the filters.'}
        />
      ) : (
        <div data-testid="posture-ns-found">
          <p className="mb-2 text-xs text-[var(--color-text-dim)]">{NO_IMAGE_PATH}</p>
          {!answer.data ? (
            <p className="text-sm">Reading the secrets found…</p>
          ) : secrets.value === null ? (
            <p data-testid="posture-ns-found-unknown" className="text-sm text-[var(--color-text-dim)]">Not known: {secrets.reason}</p>
          ) : found.error ? (
            <p data-testid="posture-error" className="text-sm text-[var(--color-text-dim)]">{errorSentence(found.error)}</p>
          ) : !found.data ? (
            <p className="text-sm">Reading the secrets found…</p>
          ) : found.data.length === 0 ? (
            <p data-testid="posture-ns-found-none" className="text-sm">No secret was found in the images of the workloads of this scope.</p>
          ) : (
            <FailingTable testId="posture-ns-secret" rows={found.data} />
          )}
        </div>
      )}
      <CheckDrawer hub={hub} rows={rows} read={!!answer.data} error={error} />
    </div>
  )
}
