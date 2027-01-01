/**
 * DeleteDeploymentModal — operator-facing delete from the deployments
 * admin list (issue #178). Reuses the same ModalShell scaffold +
 * type-to-confirm pattern as WipeDeploymentModal, but offers TWO modes
 * via a radio group:
 *
 *   1. record-only — calls DELETE /api/v1/deployments/{id}. Removes the
 *      catalyst-api state (in-memory map + on-disk store + the access
 *      files of every region + the work folders of every provider) but
 *      LEAVES THE SOVEREIGN RUNNING IN ITS CLOUD. The answer names each
 *      machine it left and each file that stays. Useful when the
 *      Sovereign is fine but the breadcrumb row is no longer wanted.
 *
 *   2. deep — calls POST /api/v1/deployments/{id}/wipe (which destroys
 *      every cloud resource tagged for this deployment AND deletes the
 *      on-disk record on success), then no second call is needed. The
 *      credentials of the deployment's cloud profile are collected
 *      up-front so the wipe handler can authenticate `tofu destroy` + the
 *      orphan purge (CLD-124: WipeCredentialFields, the credentials map).
 *
 * Both modes require typing the deployment FQDN to confirm — the
 * destructive deep-delete additionally requires the credentials its
 * cloud profile asks for, mirroring WipeDeploymentModal's defensive
 * posture (issue #166 + #914).
 *
 * The "deep" mode is the founder's "kill the kid delivered by the
 * mother" semantic; record-only is "remove the records from the
 * mother only".
 */

import { useEffect, useRef, useState } from 'react'
import { ModalShell } from './_shared'
import { API_BASE } from '@/shared/config/urls'
import { credentialMap } from '@/lib/providers.api'
import { awaitWipeReport, credentialsReady, useWipeProfile, type WipeReport } from '@/lib/wipe.api'
import { WipeCredentialFields, WipeReportView } from './WipeDeploymentModal'

export type DeleteMode = 'record-only' | 'deep'

export interface DeleteDeploymentModalProps {
  open: boolean
  deploymentId: string
  sovereignFQDN: string | null
  onClose: () => void
  /** Fired after a successful delete (either mode) so the caller can
   *  refresh the list. */
  onDeleted: (mode: DeleteMode) => void
}

interface DeleteResponse {
  deploymentId: string
  sovereignFQDN?: string
  mode: string
  storeDeleted: boolean
  /** True only when the server read its files again and found none. */
  localCleaned: boolean
  /** Each file or folder that stays on the server, and why. */
  remains?: { what: string; why: string }[]
  /** The machines the state named; the removal destroyed none of them. */
  machines?: { name: string; id?: string; type: string }[]
  note?: string
}

/** The sentence of a request that did not succeed: the server's note, else its raw text. A 409 or 422 removed nothing. */
function refusal(status: number, text: string): string {
  try {
    const { note } = JSON.parse(text) as { note?: unknown }
    if (typeof note === 'string' && note) return `${status < 500 ? 'Nothing was removed' : 'The removal is not complete'} (HTTP ${status}): ${note}`
  } catch {
    // Not JSON: a plain-text refusal.
  }
  return `HTTP ${status}: ${text.slice(0, 400)}`
}

function RecordReportView({ report, name }: { report: DeleteResponse; name: string }) {
  const machines = report.machines ?? []
  const remains = report.remains ?? []
  return (
    <div style={{ fontSize: 12, color: 'var(--color-text-dim)' }}>
      <p style={{ marginTop: 0 }} data-testid="delete-deployment-files">
        {report.storeDeleted
          ? 'The deployment record was removed.'
          : 'The deployment left the list, but its record file could not be removed.'}{' '}
        {report.localCleaned
          ? 'Its access files and work folders are gone.'
          : 'Not everything that belongs to it is gone. This stays on the server:'}
      </p>
      {remains.length > 0 ? (
        <ul data-testid="delete-deployment-remains">
          {remains.map((r) => (
            <li key={`${r.what} ${r.why}`}><code>{r.what}</code>: {r.why}</li>
          ))}
        </ul>
      ) : null}
      <p>
        No cloud resource of <code>{name}</code> was destroyed.
        {machines.length > 0
          ? ' These machines were part of it. Destroy them from the cloud\u2019s console if you want to release them:'
          : ' Whatever still runs in its cloud keeps running.'}
      </p>
      {machines.length > 0 ? (
        <ul data-testid="delete-deployment-machines">
          {machines.map((m, i) => (
            <li key={`${m.type} ${m.id ?? ''} ${i}`}>
              <code>{m.name}</code> ({m.type}{m.id ? `, ${m.id}` : ''})
            </li>
          ))}
        </ul>
      ) : null}
      {report.note ? <p data-testid="delete-deployment-note">{report.note}</p> : null}
    </div>
  )
}

export function DeleteDeploymentModal({
  open,
  deploymentId,
  sovereignFQDN,
  onClose,
  onDeleted,
}: DeleteDeploymentModalProps) {
  const [mode, setMode] = useState<DeleteMode>('record-only')
  const [confirmText, setConfirmText] = useState('')
  const [credentials, setCredentials] = useState<Record<string, string>>({})
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [wipeReport, setWipeReport] = useState<WipeReport | null>(null)
  const [recordReport, setRecordReport] = useState<DeleteResponse | null>(null)
  // The cloud and its profile are read only once deep mode is chosen.
  const { cloud, profile } = useWipeProfile(deploymentId, open && mode === 'deep')
  const live = useRef(true)
  useEffect(() => {
    live.current = true
    return () => { live.current = false }
  }, [])

  const requiredText = sovereignFQDN ?? deploymentId
  // record-only mode: only the FQDN gate. deep mode: FQDN gate AND the
  // credentials the cloud profile asks for (same rule as WipeDeploymentModal).
  const ready =
    !busy &&
    confirmText.trim() === requiredText &&
    (mode === 'record-only' || credentialsReady(profile, credentials))

  async function performDelete() {
    setBusy(true)
    setError(null)
    try {
      if (mode === 'deep') {
        // Deep delete: POST /wipe — that handler runs tofu destroy +
        // the cloud's orphan purge + PDM release + record delete in one
        // pass. No separate record-only DELETE call afterwards. It
        // answers 202; the report is read once the status is wiped.
        const res = await fetch(
          `${API_BASE}/v1/deployments/${encodeURIComponent(deploymentId)}/wipe`,
          {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', Accept: 'application/json', 'X-Confirm-Sovereign-FQDN': confirmText.trim() },
            credentials: 'include',
            body: JSON.stringify({ credentials: credentialMap(credentials) }),
          },
        )
        if (!res.ok) {
          const text = await res.text()
          setError(`HTTP ${res.status}: ${text.slice(0, 400)}`)
          return
        }
        const finished = await awaitWipeReport(deploymentId, () => live.current)
        if (finished) setWipeReport(finished)
      } else {
        // record-only delete: DELETE /api/v1/deployments/{id}.
        const res = await fetch(
          `${API_BASE}/v1/deployments/${encodeURIComponent(deploymentId)}`,
          {
            method: 'DELETE',
            headers: { Accept: 'application/json' },
            credentials: 'include',
          },
        )
        const text = await res.text()
        if (!res.ok) {
          setError(refusal(res.status, text))
          setBusy(false)
          return
        }
        const parsed = JSON.parse(text) as DeleteResponse
        setRecordReport(parsed)
      }
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      setBusy(false)
    }
  }

  if (!open) return null

  // Success view — render after either mode succeeds.
  if (wipeReport || recordReport) {
    const isDeep = wipeReport != null
    return (
      <ModalShell
        id="delete-deployment"
        open={open}
        title={isDeep ? 'Deployment wiped' : 'Record deleted'}
        subtitle={requiredText}
        onClose={() => onDeleted(isDeep ? 'deep' : 'record-only')}
        primary={{
          label: 'Done',
          onClick: () => onDeleted(isDeep ? 'deep' : 'record-only'),
        }}
      >
        {isDeep && wipeReport ? (
          <WipeReportView report={wipeReport} testIdPrefix="delete-deployment" />
        ) : recordReport ? (
          <RecordReportView report={recordReport} name={requiredText} />
        ) : null}
      </ModalShell>
    )
  }

  // Pre-delete confirmation view.
  return (
    <ModalShell
      id="delete-deployment"
      open={open}
      title="Delete deployment"
      subtitle={requiredText}
      onClose={() => { if (!busy) onClose() }}
      primary={{
        label: busy ? 'Working…' : (mode === 'deep' ? 'Wipe Sovereign and delete record' : 'Delete record only'),
        onClick: performDelete,
        disabled: !ready,
        loading: busy,
        danger: mode === 'deep',
      }}
      secondary={{ label: 'Cancel', onClick: onClose }}
    >
      <fieldset
        data-testid="delete-deployment-mode"
        style={{ border: 'none', padding: 0, margin: 0, marginBottom: 12 }}
      >
        <legend style={{ fontSize: 12, color: 'var(--color-text-dim)', marginBottom: 6 }}>
          What should I delete?
        </legend>
        <label
          style={{
            display: 'flex', alignItems: 'flex-start', gap: 8, padding: 8,
            border: '1px solid var(--color-border)', borderRadius: 4,
            marginBottom: 6, cursor: 'pointer',
            background: mode === 'record-only' ? 'var(--color-bg-2)' : 'transparent',
          }}
        >
          <input
            type="radio"
            name="delete-mode"
            value="record-only"
            checked={mode === 'record-only'}
            onChange={() => setMode('record-only')}
            disabled={busy}
            data-testid="delete-deployment-mode-record-only"
            style={{ marginTop: 3 }}
          />
          <span>
            <strong style={{ display: 'block', fontSize: 13 }}>
              Delete record only (mother)
            </strong>
            <span style={{ fontSize: 11, color: 'var(--color-text-dim)' }}>
              Removes the deployment from catalyst-api (its record, the
              access files of every region and the work folders of every
              provider). The Sovereign cluster KEEPS RUNNING in
              its cloud — you'll need to destroy it from the cloud's console
              separately if you want to release the cloud resources.
            </span>
          </span>
        </label>
        <label
          style={{
            display: 'flex', alignItems: 'flex-start', gap: 8, padding: 8,
            border: '1px solid var(--color-border)', borderRadius: 4,
            cursor: 'pointer',
            background: mode === 'deep' ? 'var(--color-bg-2)' : 'transparent',
          }}
        >
          <input
            type="radio"
            name="delete-mode"
            value="deep"
            checked={mode === 'deep'}
            onChange={() => setMode('deep')}
            disabled={busy}
            data-testid="delete-deployment-mode-deep"
            style={{ marginTop: 3 }}
          />
          <span>
            <strong style={{ display: 'block', fontSize: 13, color: 'var(--color-danger)' }}>
              Delete record AND wipe Sovereign (kill the kid)
            </strong>
            <span style={{ fontSize: 11, color: 'var(--color-text-dim)' }}>
              Runs tofu destroy + the cloud's orphan purge + PDM release +
              record cleanup. Every cloud resource tagged{' '}
              <code style={{ background: 'var(--color-bg-2)', padding: '0 4px', borderRadius: 3 }}>
                catalyst-deployment-id={deploymentId.slice(0, 12)}…
              </code>{' '}
              is destroyed, and so is every virtual machine the Sovereign
              created itself. THIS CANNOT BE UNDONE.
            </span>
          </span>
        </label>
      </fieldset>

      <label style={{ display: 'block', marginTop: 8 }}>
        <span style={{ fontSize: 12, color: 'var(--color-text-dim)' }}>
          Type{' '}
          <code style={{ background: 'var(--color-bg-2)', padding: '0 4px', borderRadius: 3 }}>
            {requiredText}
          </code>{' '}
          to confirm:
        </span>
        <input
          type="text"
          value={confirmText}
          onChange={(e) => setConfirmText(e.target.value)}
          disabled={busy}
          data-testid="delete-deployment-confirm-text"
          style={{
            marginTop: 4, width: '100%', padding: '4px 8px',
            fontFamily: 'monospace', fontSize: 13,
            background: 'var(--color-bg-2)', color: 'var(--color-text)',
            border: '1px solid var(--color-border)', borderRadius: 4,
          }}
        />
      </label>

      {mode === 'deep' ? (
        <WipeCredentialFields
          cloud={cloud}
          profile={profile}
          values={credentials}
          onChange={(key, value) => setCredentials((c) => ({ ...c, [key]: value }))}
          disabled={busy}
          testIdPrefix="delete-deployment"
        />
      ) : null}

      {error ? (
        <pre
          data-testid="delete-deployment-error"
          style={{
            marginTop: 8, padding: 8, fontSize: 11,
            background: 'var(--color-bg-2)', color: 'var(--color-danger)',
            borderRadius: 4, overflowX: 'auto',
          }}
        >
          {error}
        </pre>
      ) : null}
    </ModalShell>
  )
}
