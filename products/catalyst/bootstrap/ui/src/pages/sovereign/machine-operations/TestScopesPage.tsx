/**
 * TestScopesPage.tsx — the tab Test scopes of /machine-operations (INF-520):
 * every TestScope of the Sovereign with its state and a Kill, and every test
 * run an agent or a person asked for under one, with an Approve. A test run
 * waits for an approver its scope names; the one who asked never approves it.
 * Kill uses INF-515's route as it is: the scope stops its runs and starts none
 * until a sovereign-admin re-arms it. Only a sovereign-admin of tier admin or
 * owner approves or kills; an agent only asks (the tool request_machine_test).
 */

import { useState } from 'react'
import { ModalShell } from '@/components/CrudModals/_shared'
import { regionLabel } from '@/pages/sovereign/cloud-list/k8sColumns'
import { meSentence, useMe } from '@/pages/sovereign/posture/decisions'
import { NONE, sentenceOf, when, type OpsObject } from './machineOps.api'
import {
  approvalsOf,
  approveBlock,
  approveRun,
  approversOf,
  killScope,
  killState,
  scopeKey,
  scopeNameOf,
  scopeState,
  useTestScopes,
  useTestScopesRefresh,
} from './TestScopes.api'

const cell = 'px-2 py-1 align-top'
const rowClass = 'border-b border-[var(--color-border)]'
const buttonClass = 'rounded border border-[var(--color-border)] px-2 py-0.5 text-xs disabled:opacity-50'
const dimClass = 'text-xs text-[var(--color-text-dim)]'
const headClass = 'text-xs uppercase tracking-wide text-[var(--color-text-dim)]'

const idOf = (o: OpsObject) => `${o.metadata.namespace ?? ''}/${o.metadata.name}`
const rowKey = (o: OpsObject) => `${idOf(o)}@${o.cluster ?? ''}`
const text = (v: unknown) => (typeof v === 'string' && v.trim() !== '' ? v : NONE)

function Head({ cols }: { cols: string[] }) {
  return (
    <thead className={headClass}>
      <tr>
        {cols.map((h, i) => (
          <th key={`${i}-${h}`} className="px-2 py-1 text-left font-medium">
            {h}
          </th>
        ))}
      </tr>
    </thead>
  )
}

export function TestScopesPage({ id }: { id: string }) {
  const q = useTestScopes(id)
  const me = useMe()
  const refresh = useTestScopesRefresh()
  const [kill, setKill] = useState<OpsObject | null>(null)
  const [notice, setNotice] = useState('')
  const [busy, setBusy] = useState('')
  const [failed, setFailed] = useState<{ key: string; sentence: string } | null>(null)
  // The clock of the read of the scopes and runs: a render stays a function of what was read.
  const now = q.dataUpdatedAt

  let reason = ''
  if (me.error) reason = `Who you are could not be read: ${meSentence(me.error)}`
  else if (!me.data) reason = 'Reading who you are…'
  else if (!me.data.approver) reason = 'Approving a test run or killing a test scope needs a sovereign-admin of tier admin or owner.'

  if (q.isLoading) {
    return (
      <p data-testid="test-scopes-loading" className="text-sm text-[var(--color-text-dim)]">
        Reading the test scopes…
      </p>
    )
  }
  if (q.error) {
    return (
      <div data-testid="test-scopes-error" className="text-sm">
        <p className="text-[var(--color-text)]">The test scopes could not be read: {sentenceOf(q.error)}</p>
        <button type="button" data-testid="test-scopes-error-retry" onClick={() => void q.refetch()} className="mt-2 rounded border border-[var(--color-border)] px-2 py-1 text-xs">
          Read again
        </button>
      </div>
    )
  }

  const scopes = q.data?.scopes ?? []
  const runs = q.data?.runs ?? []
  const regions = [...scopes, ...runs].some((o) => !!o.cluster)
  const byKey = new Map(scopes.map((s) => [scopeKey(s.cluster, s.metadata.namespace, s.metadata.name), s]))

  const approve = async (run: OpsObject) => {
    const key = rowKey(run)
    setBusy(key)
    setFailed(null)
    setNotice('')
    try {
      const a = await approveRun(id, run)
      setNotice(
        a.approved
          ? `The test run ${idOf(run)} has the approvals it needs; it starts in its scope's window.`
          : `Your approval of the test run ${idOf(run)} is recorded; it waits for more.`,
      )
      refresh()
    } catch (e) {
      setFailed({ key, sentence: sentenceOf(e) })
    } finally {
      setBusy('')
    }
  }

  return (
    <div data-testid="test-scopes-page" className="space-y-6">
      {reason ? (
        <p data-testid="test-scopes-reason" className={dimClass}>
          {reason}
        </p>
      ) : null}
      {notice ? (
        <p data-testid="test-scopes-notice" role="status" className="text-sm text-[var(--color-text)]">
          {notice}
        </p>
      ) : null}

      <section>
        <h2 className="mb-2 text-sm font-semibold text-[var(--color-text-strong)]">Test scopes</h2>
        {scopes.length === 0 ? (
          <p data-testid="test-scopes-empty" className="text-sm text-[var(--color-text-dim)]">
            No test scope is defined.
          </p>
        ) : (
          <table data-testid="test-scopes-table" className="w-full border-collapse text-sm">
            <Head cols={['Scope', 'State', 'Approvers', 'Expires', ...(regions ? ['Region'] : []), '']} />
            <tbody>
              {scopes.map((s) => {
                const state = scopeState(s, now)
                const k = killState(s, now)
                return (
                  <tr key={rowKey(s)} data-testid="test-scope-row" data-name={idOf(s)} className={rowClass}>
                    <td className={cell}>{idOf(s)}</td>
                    <td className={cell}>
                      {state}
                      {state === 'Killed' && k.at !== null ? <span className={`block ${dimClass}`}>since {when(new Date(k.at).toISOString())}</span> : null}
                    </td>
                    <td className={cell}>{approversOf(s).join(', ') || NONE}</td>
                    <td className={cell}>{text(s.spec?.expiresAt) === NONE ? NONE : when(String(s.spec?.expiresAt))}</td>
                    {regions ? <td className={cell}>{regionLabel(s.cluster ?? '')}</td> : null}
                    <td className={cell}>
                      <button type="button" data-testid="test-scope-kill" disabled={reason !== ''} title={reason || undefined} onClick={() => setKill(s)} className={buttonClass}>
                        Kill
                      </button>
                    </td>
                  </tr>
                )
              })}
            </tbody>
          </table>
        )}
      </section>

      <section>
        <h2 className="mb-2 text-sm font-semibold text-[var(--color-text-strong)]">Test runs</h2>
        {runs.length === 0 ? (
          <p data-testid="test-runs-empty" className="text-sm text-[var(--color-text-dim)]">
            No test run has been asked for.
          </p>
        ) : (
          <table data-testid="test-runs-table" className="w-full border-collapse text-sm">
            <Head cols={['Run', 'Scope', 'Phase', 'Asked by', 'Reason', 'Approvals', ...(regions ? ['Region'] : []), '']} />
            <tbody>
              {runs.map((r) => {
                const key = rowKey(r)
                const scope = byKey.get(scopeKey(r.cluster, r.metadata.namespace, scopeNameOf(r)))
                const block = me.data ? approveBlock(r, scope, me.data, now) : reason
                return (
                  <tr key={key} data-testid="test-run-row" data-name={idOf(r)} className={rowClass}>
                    <td className={cell}>{idOf(r)}</td>
                    <td className={cell}>{scopeNameOf(r) || NONE}</td>
                    <td className={cell}>{text(r.status?.phase)}</td>
                    <td className={cell}>{text(r.spec?.requestedBy)}</td>
                    <td className={cell}>{text(r.spec?.reason)}</td>
                    <td className={cell}>{approvalsOf(r).join(', ') || NONE}</td>
                    {regions ? <td className={cell}>{regionLabel(r.cluster ?? '')}</td> : null}
                    <td className={cell}>
                      {block ? (
                        <span data-testid="test-run-block" className={dimClass}>
                          {block}
                        </span>
                      ) : (
                        <button type="button" data-testid="test-run-approve" disabled={busy !== ''} onClick={() => void approve(r)} className={buttonClass}>
                          {busy === key ? 'Approving…' : 'Approve'}
                        </button>
                      )}
                      {failed?.key === key ? (
                        <p data-testid="test-run-error" role="alert" className="mt-1 text-xs text-[var(--color-danger)]">
                          {failed.sentence}
                        </p>
                      ) : null}
                    </td>
                  </tr>
                )
              })}
            </tbody>
          </table>
        )}
      </section>

      {kill ? (
        <KillDialog
          id={id}
          scope={kill}
          onClose={() => setKill(null)}
          onKilled={(at) => {
            setKill(null)
            setNotice(`The kill of the test scope ${idOf(kill)} was asked for at ${when(at)}; its runs stop.`)
            refresh()
          }}
        />
      ) : null}
    </div>
  )
}

function KillDialog({ id, scope, onClose, onKilled }: { id: string; scope: OpsObject; onClose: () => void; onKilled: (at: string) => void }) {
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const go = async () => {
    setBusy(true)
    setError('')
    try {
      const k = await killScope(id, scope)
      onKilled(k.requestedAt)
    } catch (e) {
      setError(sentenceOf(e))
      setBusy(false)
    }
  }
  return (
    <ModalShell
      id="test-scope-kill"
      open
      title={`Kill the test scope ${idOf(scope)}`}
      onClose={onClose}
      primary={{ label: 'Kill', onClick: () => void go(), loading: busy, danger: true }}
      secondary={{ label: 'Keep it', onClick: onClose }}
    >
      <p className="text-sm">Every test run under this scope stops, and none starts until a sovereign-admin re-arms the scope.</p>
      {error ? (
        <p data-testid="test-scope-kill-error" role="alert" className="mt-2 text-sm text-[var(--color-danger)]">
          {error}
        </p>
      ) : null}
    </ModalShell>
  )
}
