/**
 * WipeDeploymentModal — deployment-level destructive op (issue #318).
 *
 * The console deletes no single infrastructure resource (region,
 * cluster, vCluster, pool, load balancer): it only reads them.
 *
 * • WipeDeploymentModal (this file) — PHASE-0 RECOVERY path. The
 *   deployment failed before handover (catalyst-api restarted mid-apply,
 *   bootstrap-kit wedged, etc). No XRCs exist because Crossplane never
 *   adopted the resources. The wipe endpoint runs `tofu destroy` against
 *   the per-deployment workdir AND the cloud adapter's orphan purge as a
 *   safety net (also drains PDM allocation + parent-zone NS for pool
 *   subdomains, deletes kubeconfig + on-disk record). This is the
 *   sanctioned Phase-0 fallback per feedback_idempotent_iac_purge.md.
 *
 * CLD-124 — the credential inputs are the credential fields of the cloud
 * profile of the deployment (lib/wipe.api.ts) and the body carries them in
 * the credentials map. The wipe answers 202 and runs on; the report is the
 * lastWipeReport of the deployment once its status reads wiped, shown by
 * the resource kinds the cloud's adapter names.
 *
 * It shares the ModalShell and its testid prefix with
 * DeleteDeploymentModal. The surfaces that open it are the wizard's
 * failed-state banner (AppsPage FailureCard) and the Cloud →
 * Architecture canvas's `cloud` node detail panel.
 */

import { useEffect, useRef, useState } from 'react'
import { ModalShell } from './_shared'
import { API_BASE } from '@/shared/config/urls'
import { credentialMap, type CloudProfile, type Loaded } from '@/lib/providers.api'
import {
  awaitWipeReport,
  credentialsReady,
  purgeLines,
  useWipeProfile,
  type DeploymentCloud,
  type WipeReport,
} from '@/lib/wipe.api'

export type { WipeReport } from '@/lib/wipe.api'

export interface WipeDeploymentModalProps {
  open: boolean
  deploymentId: string
  sovereignFQDN: string | null
  onClose: () => void
  /** Called after the operator clicks "Start fresh deployment" on the
   *  success view. Typically navigates back to /wizard. */
  onWiped: () => void
}

const inputStyle = {
  marginTop: 4, width: '100%', padding: '4px 8px', fontFamily: 'monospace', fontSize: 13,
  background: 'var(--color-bg-2)', color: 'var(--color-text)',
  border: '1px solid var(--color-border)', borderRadius: 4,
} as const

const noteStyle = { marginTop: 12, fontSize: 12, color: 'var(--color-text-dim)' } as const

/**
 * The credential inputs of a wipe: the credential fields of the cloud
 * profile of the deployment. The parent keeps the values. Shared by the
 * wipe, delete and decommission screens; testIdPrefix keeps their test ids.
 */
export function WipeCredentialFields({
  cloud,
  profile,
  values,
  onChange,
  disabled,
  testIdPrefix,
}: {
  cloud: Loaded<DeploymentCloud | null> | null
  profile: Loaded<CloudProfile> | null
  values: Record<string, string>
  onChange: (key: string, value: string) => void
  disabled: boolean
  testIdPrefix: string
}) {
  if (cloud?.state === 'error') {
    return <p role="alert" data-testid={`${testIdPrefix}-credentials-error`} style={noteStyle}>The deployment cannot be read: {cloud.error.message}</p>
  }
  if (cloud?.state === 'ready' && cloud.value === null) {
    return (
      <p role="alert" data-testid={`${testIdPrefix}-credentials-error`} style={noteStyle}>
        Cloud: unknown. The deployment record names no cloud, so this screen cannot wipe it.
      </p>
    )
  }
  if (profile?.state === 'error') {
    return <p role="alert" data-testid={`${testIdPrefix}-credentials-error`} style={noteStyle}>The profile of the cloud cannot be read: {profile.error.message}</p>
  }
  if (profile?.state !== 'ready') {
    return <p data-testid={`${testIdPrefix}-credentials-loading`} style={noteStyle}>Loading the cloud of the deployment…</p>
  }
  const { displayName, credentials } = profile.value
  if (credentials.source === 'operator') {
    return (
      <p data-testid={`${testIdPrefix}-credentials-operator`} style={noteStyle}>
        {displayName} is wiped with the operator's credentials. There is nothing to enter.
      </p>
    )
  }
  return (
    <>
      {credentials.fields.map((f) => (
        <label key={f.key} style={{ display: 'block', marginTop: 12 }}>
          <span style={{ fontSize: 12, color: 'var(--color-text-dim)' }}>
            {displayName} · {f.label} ({credentials.source === 'user' && f.required ? 'required' : 'optional'}; re-prompted for security, never logged):
          </span>
          <input
            type={f.secret ? 'password' : 'text'}
            autoComplete="off"
            value={values[f.key] ?? ''}
            onChange={(e) => onChange(f.key, e.target.value)}
            disabled={disabled}
            data-testid={`${testIdPrefix}-credential-${f.key}`}
            style={inputStyle}
          />
        </label>
      ))}
    </>
  )
}

/** The report of a finished wipe: the purge by resource kind, the steps, and the errors. */
export function WipeReportView({ report, testIdPrefix }: { report: WipeReport; testIdPrefix: string }) {
  const lines = purgeLines(report)
  return (
    <>
      <p style={{ marginTop: 0, fontSize: 12, color: 'var(--color-text-dim)' }}>
        {lines.length > 0 ? 'Resources the orphan purge removed, by kind:' : 'The orphan purge removed no resource.'}
      </p>
      {lines.length > 0 ? (
        <ul data-testid={`${testIdPrefix}-purge`} style={{ margin: '4px 0', paddingLeft: 20, fontSize: 12, color: 'var(--color-text-dim)' }}>
          {lines.map((l) => <li key={l}>{l}</li>)}
        </ul>
      ) : null}
      <p style={{ marginTop: 4, fontSize: 12, color: 'var(--color-text-dim)' }}>
        Tofu destroy: {report.tofuDestroyed ? '✓' : '✗'} · PDM released: {report.pdmReleased ? '✓' : 'n/a'} · Local state cleaned: {report.localCleaned ? '✓' : '✗'}
      </p>
      {report.errors && report.errors.length > 0 ? (
        <pre
          data-testid={`${testIdPrefix}-report-errors`}
          style={{ marginTop: 8, padding: 8, fontSize: 11, background: 'var(--color-bg-2)', color: 'var(--color-warn)', borderRadius: 4, overflowX: 'auto' }}
        >
          {report.errors.join('\n')}
        </pre>
      ) : null}
    </>
  )
}

export function WipeDeploymentModal({
  open,
  deploymentId,
  sovereignFQDN,
  onClose,
  onWiped,
}: WipeDeploymentModalProps) {
  const [confirmText, setConfirmText] = useState('')
  const [credentials, setCredentials] = useState<Record<string, string>>({})
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [report, setReport] = useState<WipeReport | null>(null)
  const { cloud, profile } = useWipeProfile(deploymentId, open)
  const live = useRef(true)
  useEffect(() => {
    live.current = true
    return () => { live.current = false }
  }, [])

  const requiredText = sovereignFQDN ?? deploymentId
  const ready = confirmText.trim() === requiredText && credentialsReady(profile, credentials) && !busy

  async function performWipe() {
    setBusy(true)
    setError(null)
    try {
      const res = await fetch(
        `${API_BASE}/v1/deployments/${encodeURIComponent(deploymentId)}/wipe`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json', Accept: 'application/json', 'X-Confirm-Sovereign-FQDN': confirmText.trim() },
          body: JSON.stringify({ credentials: credentialMap(credentials) }),
        },
      )
      if (!res.ok) {
        const text = await res.text()
        setError(`HTTP ${res.status}: ${text.slice(0, 400)}`)
        return
      }
      const finished = await awaitWipeReport(deploymentId, () => live.current)
      if (finished) setReport(finished)
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      setBusy(false)
    }
  }

  if (!open) return null

  // Two-stage modal: pre-wipe confirmation, post-wipe summary.
  if (!report) {
    return (
      <ModalShell
        id="wipe-deployment"
        open={open}
        title="Cancel & Wipe deployment"
        subtitle={requiredText}
        onClose={() => { if (!busy) onClose() }}
        primary={{
          label: busy ? 'Wiping…' : 'Wipe everything',
          onClick: performWipe,
          disabled: !ready,
          loading: busy,
          danger: true,
        }}
        secondary={{ label: 'Keep deployment', onClick: onClose }}
      >
        <p style={{ marginTop: 0 }}>
          This destroys every cloud resource tagged{' '}
          <code style={{ background: 'var(--color-bg-2)', padding: '0 4px', borderRadius: 3 }}>
            catalyst-deployment-id={deploymentId.slice(0, 12)}…
          </code>{' '}
          and removes all local state on Catalyst-Zero. Per the founder's
          minimum-retention principle, no operational footprint of this
          deployment will remain on console.openova.io.
        </p>
        <ul style={{ margin: '8px 0', paddingLeft: 20, fontSize: 12, color: 'var(--color-text-dim)' }}>
          <li>tofu destroy against the per-deployment workdir</li>
          <li>Orphan force-purge of the cloud's resources, reported by kind</li>
          <li>PDM allocation release (pool-subdomain only)</li>
          <li>Every virtual machine the Sovereign created itself</li>
          <li>Kubeconfig + workdir + on-disk record removed</li>
        </ul>
        <label style={{ display: 'block', marginTop: 12 }}>
          <span style={{ fontSize: 12, color: 'var(--color-text-dim)' }}>
            Type <code style={{ background: 'var(--color-bg-2)', padding: '0 4px', borderRadius: 3 }}>{requiredText}</code> to confirm:
          </span>
          <input
            type="text"
            value={confirmText}
            onChange={(e) => setConfirmText(e.target.value)}
            disabled={busy}
            data-testid="wipe-deployment-confirm-text"
            style={inputStyle}
          />
        </label>
        <WipeCredentialFields
          cloud={cloud}
          profile={profile}
          values={credentials}
          onChange={(key, value) => setCredentials((c) => ({ ...c, [key]: value }))}
          disabled={busy}
          testIdPrefix="wipe-deployment"
        />
        {error ? (
          <pre
            data-testid="wipe-deployment-error"
            style={{ marginTop: 8, padding: 8, fontSize: 11, background: 'var(--color-bg-2)', color: 'var(--color-danger)', borderRadius: 4, overflowX: 'auto' }}
          >
            {error}
          </pre>
        ) : null}
      </ModalShell>
    )
  }

  // Success view.
  return (
    <ModalShell
      id="wipe-deployment"
      open={open}
      title="Wipe complete"
      subtitle={report.sovereignFQDN}
      onClose={onWiped}
      primary={{
        label: 'Start fresh deployment',
        onClick: onWiped,
      }}
    >
      <WipeReportView report={report} testIdPrefix="wipe-deployment" />
    </ModalShell>
  )
}
