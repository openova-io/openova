/**
 * ModeDialog — the step in the page that switches a policy's mode (CMP-072):
 * never a browser dialog. It names the policy, the regions and how many
 * workloads each region's own findings say would be refused under enforce,
 * lists them, and says for each region whose list is not known that the
 * switch may refuse workloads the list does not show. A switch to enforce
 * needs the policy's name typed. The request is route R7 with the etag of the
 * document the page read; the answer's refusal is said in a sentence.
 */
import { useState } from 'react'
import { PostureError, errorSentence, putMode, targetOf, type PolicyRow } from './api'

/** The sentence of a refused switch. */
function refusal(e: unknown): string {
  if (!(e instanceof PostureError)) return errorSentence(e)
  if (e.status === 401) return 'Your session has ended: sign in again. Nothing was switched.'
  if (e.status === 403) return `Your role may not switch the mode of a policy: ${e.detail}`
  if (e.code === 'conflict') return 'Someone switched a policy after this page read them. The page reads them again: check their change, then switch again.'
  return e.detail || errorSentence(e)
}

export function ModeDialog({ sov, policy, onDone, onCancel, onStale }: { sov: string; policy: PolicyRow; onDone: (sentence: string) => void; onCancel: () => void; onStale: () => void }) {
  const [typed, setTyped] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const to = targetOf(policy)
  const regions = policy.regions ?? []
  const refused = regions.reduce((n, r) => n + (r.failing ?? 0), 0)
  const ready = !busy && (to === 'audit' || typed === policy.name)
  const confirm = async () => {
    setBusy(true)
    setError('')
    try {
      const a = await putMode(sov, policy.name, to, policy.etag ?? '')
      onDone(a.noop
        ? `${policy.name} already requests ${to}: nothing was committed.`
        : `Committed ${policy.name} to ${to} in every region (change ${a.changeId}). A region shows it in force only when its engine carries it.`)
    } catch (e) {
      setError(refusal(e))
      if (e instanceof PostureError && e.code === 'conflict') onStale()
    } finally {
      setBusy(false)
    }
  }
  return (
    <section data-testid="posture-mode-dialog" aria-label={`Switch ${policy.name}`} className="mb-3 rounded border border-[var(--color-border)] p-3 text-sm">
      <h2 className="font-semibold">Switch {policy.name} to {to} in every region</h2>
      <p data-testid="posture-mode-regions">Regions: {regions.map((r) => r.region).join(', ') || 'none is read'}.</p>
      {to === 'enforce' ? (
        <>
          <p data-testid="posture-mode-count">
            {refused === 1 ? '1 workload' : `${refused} workloads`} would be refused on their next change{refused ? ':' : '.'}
          </p>
          <ul className="text-xs">
            {regions.flatMap((r) => r.subjects.map((s) => (
              <li key={`${r.region}|${s.namespace}|${s.kind}|${s.name}`} data-testid="posture-mode-refused">
                {r.region}: {s.namespace || '_'}/{s.kind}/{s.name}
              </li>
            )))}
            {regions.filter((r) => r.failing !== null && r.failing > r.subjects.length).map((r) => (
              <li key={`${r.region}|more`} data-testid="posture-mode-refused-more">{r.region}: and {(r.failing ?? 0) - r.subjects.length} more</li>
            ))}
          </ul>
          {regions.filter((r) => r.failing === null).map((r) => (
            <p key={r.region} data-testid="posture-mode-not-known">
              Not known in {r.region}: the switch may refuse workloads this list does not show ({r.failingReason}).
            </p>
          ))}
          <label className="text-xs">
            Type the policy name to confirm{' '}
            <input data-testid="posture-mode-typed" value={typed} onChange={(e) => setTyped(e.target.value)} />
          </label>
        </>
      ) : (
        <p data-testid="posture-mode-count">Under audit the engine admits every workload and reports what fails.</p>
      )}
      {error ? <p data-testid="posture-mode-error">{error}</p> : null}
      <div className="mt-2 flex gap-2">
        <button type="button" data-testid="posture-mode-confirm" disabled={!ready} onClick={() => void confirm()}>
          Switch to {to}
        </button>
        <button type="button" data-testid="posture-mode-cancel" onClick={onCancel}>Cancel</button>
      </div>
    </section>
  )
}
