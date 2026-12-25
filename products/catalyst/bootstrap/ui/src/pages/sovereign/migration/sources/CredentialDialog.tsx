/**
 * CredentialDialog.tsx — stores the login of a vCenter source at one epoch.
 *
 * The login goes to the secret store through its own route and is never read
 * back or shown again. A login at a higher epoch than the source names
 * replaces the credential: the source's spec is then committed with the new
 * epoch, so the workers mount the new entry. Each opening mounts a fresh
 * form, so nothing typed for one source is left for the next.
 */
import { useState } from 'react'
import { ModalShell } from '@/components/CrudModals/_shared'
import { putCredential, putObject, rec, sentenceOf } from './migration.api'
import { Field, Problems, inputClass } from './fields'
import { credentialProblems, epochOf, intOf, type CredentialTarget } from './model'

export function CredentialDialog({ target, onClose, onSaved }: { target: CredentialTarget | null; onClose: () => void; onSaved: () => void }) {
  if (!target) return null
  return <LoginForm key={`${target.name}:${target.epoch}`} target={target} onClose={onClose} onSaved={onSaved} />
}

function LoginForm({ target, onClose, onSaved }: { target: CredentialTarget; onClose: () => void; onSaved: () => void }) {
  const [epoch, setEpoch] = useState(String(target.epoch))
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [shown, setShown] = useState(false)
  const [busy, setBusy] = useState(false)
  const [failed, setFailed] = useState('')
  // The epoch whose login this form already stored: a retry after a failed
  // spec commit stores nothing again (the route refuses a stored epoch) and
  // only commits the spec.
  const [storedAt, setStoredAt] = useState(0)

  const current = epochOf(target.spec)
  const problems = credentialProblems(current, epoch, username, password, storedAt)

  async function save() {
    setShown(true)
    setFailed('')
    if (problems.length) return
    setBusy(true)
    const e = intOf(epoch)
    if (e !== storedAt) {
      try {
        await putCredential(target.name, { epoch: e, username: username.trim(), password })
      } catch (err) {
        setFailed(sentenceOf(err))
        setBusy(false)
        return
      }
      setStoredAt(e)
    }
    setPassword('')
    if (e > current) {
      try {
        await putObject('sourceprovider', target.name, { ...target.spec, credentials: { ...rec(target.spec.credentials), name: target.name, epoch: e } })
      } catch (err) {
        setFailed(`The login is stored at epoch ${e}, but the source still names epoch ${current}: ${sentenceOf(err)}`)
        setBusy(false)
        return
      }
    }
    setBusy(false)
    onSaved()
  }

  return (
    <ModalShell
      id="migration-credential"
      open
      title={`Login of ${target.name}`}
      subtitle={current ? `The source names epoch ${current}.` : undefined}
      onClose={onClose}
      primary={{ label: storedAt && intOf(epoch) === storedAt ? 'Commit the epoch' : 'Store', onClick: () => void save(), loading: busy, disabled: busy }}
      secondary={{ label: 'Cancel', onClick: onClose }}
    >
      <Field label="Epoch" hint="A higher epoch than the source names replaces the login; the source is then committed with it.">
        <input data-testid="migration-credential-epoch" className={inputClass} value={epoch} onChange={(e) => setEpoch(e.target.value)} />
      </Field>
      <Field label="User name">
        <input data-testid="migration-credential-username" autoComplete="off" className={inputClass} value={username} onChange={(e) => setUsername(e.target.value)} />
      </Field>
      <Field label="Password" hint="Stored in the secret store; never shown again.">
        <input
          data-testid="migration-credential-password"
          type="password"
          autoComplete="new-password"
          className={inputClass}
          value={password}
          onChange={(e) => setPassword(e.target.value)}
        />
      </Field>
      <Problems id="migration-credential-problems" problems={shown ? problems : []} />
      {failed ? (
        <p data-testid="migration-credential-failed" role="alert" className="mt-2 text-xs text-[var(--color-danger,#b91c1c)]">
          {failed}
        </p>
      ) : null}
    </ModalShell>
  )
}
