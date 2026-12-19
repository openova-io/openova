/**
 * SourceDialog.tsx — registers a source: a vCenter server read through the
 * disk library, or disk image files fetched by address (cold only). Save
 * commits the spec; the login of a vCenter server is stored next, by the
 * credential dialog, at the epoch the spec names.
 */
import { useState } from 'react'
import { ModalShell } from '@/components/CrudModals/_shared'
import { putObject, sentenceOf } from './migration.api'
import { Field, Problems, inputClass } from './fields'
import { EMPTY_SOURCE, sourceProblems, sourceSpec, type SourceForm } from './model'

export function SourceDialog({
  open,
  onClose,
  onSaved,
}: {
  open: boolean
  onClose: () => void
  /** The committed source, by name and spec. */
  onSaved: (name: string, spec: Record<string, unknown>) => void
}) {
  const [f, setF] = useState<SourceForm>(EMPTY_SOURCE)
  const [shown, setShown] = useState(false)
  const [busy, setBusy] = useState(false)
  const [failed, setFailed] = useState('')
  const problems = sourceProblems(f)
  const set = (k: keyof SourceForm) => (e: { target: { value: string } }) => setF((p) => ({ ...p, [k]: e.target.value }))

  function close() {
    setF(EMPTY_SOURCE)
    setShown(false)
    setFailed('')
    onClose()
  }

  async function save() {
    setShown(true)
    setFailed('')
    if (problems.length) return
    setBusy(true)
    const spec = sourceSpec(f)
    try {
      await putObject('sourceprovider', f.name, spec)
      const name = f.name
      setF(EMPTY_SOURCE)
      setShown(false)
      onSaved(name, spec)
    } catch (e) {
      setFailed(sentenceOf(e))
    } finally {
      setBusy(false)
    }
  }

  const vsphere = f.type === 'vsphere'
  return (
    <ModalShell
      id="migration-source"
      open={open}
      title="New source"
      subtitle="A vCenter server, or disk image files fetched by address."
      onClose={close}
      primary={{ label: 'Save', onClick: () => void save(), loading: busy, disabled: busy }}
      secondary={{ label: 'Cancel', onClick: close }}
    >
      <Field label="Name">
        <input data-testid="migration-source-name" className={inputClass} value={f.name} onChange={set('name')} />
      </Field>
      <Field label="Type">
        <select data-testid="migration-source-type" className={inputClass} value={f.type} onChange={set('type')}>
          <option value="vsphere">vCenter server</option>
          <option value="image">Disk image files (cold migration only)</option>
        </select>
      </Field>
      {vsphere ? (
        <>
          <Field label="Address of the server" hint="The SDK endpoint, for example https://vcenter.example.test/sdk.">
            <input data-testid="migration-source-url" className={inputClass} value={f.url} onChange={set('url')} />
          </Field>
          <Field label="Thumbprint" hint="The SHA-1 fingerprint of the server's certificate.">
            <input data-testid="migration-source-thumbprint" className={inputClass} value={f.thumbprint} onChange={set('thumbprint')} />
          </Field>
          <Field label="Certificate authorities (optional)" hint="PEM certificates that sign the server's certificate. Empty: the system trust store.">
            <textarea data-testid="migration-source-ca" rows={3} className={inputClass} value={f.caBundle} onChange={set('caBundle')} />
          </Field>
          <Field label="Credential name" hint="The login itself is stored after Save, never in Git.">
            <input data-testid="migration-source-credential" className={inputClass} value={f.credentialName} onChange={set('credentialName')} />
          </Field>
          <Field label="Credential epoch">
            <input data-testid="migration-source-epoch" className={inputClass} value={f.epoch} onChange={set('epoch')} />
          </Field>
          <Field label="Disk library image" hint="From the Sovereign's own registry, pinned by digest.">
            <input data-testid="migration-source-library" className={inputClass} value={f.libraryImage} onChange={set('libraryImage')} />
          </Field>
          <Field label="Address ranges of the server and its hosts" hint="One a line, for example 192.0.2.10/32.">
            <textarea data-testid="migration-source-cidrs" rows={2} className={inputClass} value={f.networkCIDRs} onChange={set('networkCIDRs')} />
          </Field>
        </>
      ) : null}
      <Field label="Disks read at once from one host">
        <input data-testid="migration-source-connections" className={inputClass} value={f.connectionsPerHost} onChange={set('connectionsPerHost')} />
      </Field>
      <Field label="Machines in flight">
        <input data-testid="migration-source-inflight" className={inputClass} value={f.machinesInFlight} onChange={set('machinesInFlight')} />
      </Field>
      <Problems id="migration-source-problems" problems={shown ? problems : []} />
      {failed ? (
        <p data-testid="migration-source-failed" role="alert" className="mt-2 text-xs text-[var(--color-danger,#b91c1c)]">
          {failed}
        </p>
      ) : null}
    </ModalShell>
  )
}
