import { useState } from 'react'
import { Eye, EyeOff, CheckCircle2, XCircle, Loader2, AlertCircle, RotateCw, Copy } from 'lucide-react'
import { useWizardStore } from '@/entities/deployment/store'
import { API_BASE } from '@/shared/config/urls'
import { useProfile, credentialMap, type CloudProfile } from '@/lib/providers.api'
import { SharedKeyQuestion } from '@/widgets/sovereignty/SharedKeyQuestion'
import { PinSignInModal } from '@/widgets/auth/PinSignInModal'
import { StepShell, useStepNav } from './_shared'

type ValidationState = 'idle' | 'validating' | 'valid' | 'invalid'

/**
 * Specific failure mode reported by the validator. Used to render a
 * targeted error UI per docs/INVIOLABLE-PRINCIPLES.md #2 ("never compromise
 * from quality") — generic "rejected" messages cost the user a support
 * ticket; a specific reason lets them self-recover.
 *
 * Closes #123.
 */
type FailureKind =
  | 'rejected'      // the cloud refused the credentials (200, valid false)
  | 'signed-out'    // this cloud is tried with a session, and there is none (401)
  | 'forbidden'     // the person who is signed in may not try this cloud (403)
  | 'invalid-field' // the API names a field that is missing or does not match its pattern (400)
  | 'unreachable'   // the API could not reach the cloud (503)
  | 'network'       // could not reach catalyst-api (CORS, offline, DNS)
  | 'parse'         // backend response was malformed
  | 'http'          // any other non-2xx HTTP status

interface FailureDetail {
  kind: FailureKind
  /** Short human-readable summary (one line). */
  summary: string
  /** Detailed remediation hint (multi-line, may include link). */
  hint: string
  /** Raw backend message verbatim, when available. */
  rawMessage?: string
  /** HTTP status code, when relevant. */
  status?: number
}

const FAILURE_HINTS: Record<FailureKind, { summary: string; hint: string }> = {
  rejected: {
    summary: 'Credentials rejected by the cloud',
    hint:
      'The credentials reached the cloud but do not have the access provisioning needs. ' +
      'Check that they are current and allow read and write access, then validate again.',
  },
  'signed-out': {
    summary: 'Sign in to validate',
    hint: 'These credentials name the machine to connect to, so only a signed-in person can try them. Sign in, then validate again.',
  },
  forbidden: {
    summary: 'Your role may not try this server',
    hint:
      'These credentials name the machine to connect to, so only a person who may create an installation can try them. ' +
      'Sign in as such a person, or ask a sovereign-admin for a higher role, then validate again.',
  },
  'invalid-field': {
    summary: 'A credential field is missing or malformed',
    hint: 'The provisioning API names the field below. Correct it and validate again.',
  },
  unreachable: {
    // The API says what to look at; this hint stands in when it says nothing.
    summary: 'No answer',
    hint: 'The cloud or the server of these credentials did not answer. Check that it can be reached, then validate again.',
  },
  network: {
    summary: 'Could not reach the validation service',
    hint:
      'The wizard could not POST to /api/v1/credentials/validate. ' +
      'You may be offline, behind a captive portal, or the catalyst-api is down. ' +
      'Reload the page and try again — the wizard preserves your inputs.',
  },
  parse: {
    summary: 'Validation service returned a malformed response',
    hint:
      "The backend's response could not be parsed as JSON. This is a backend bug — " +
      'open a support ticket with the diagnostic JSON below and the wizard team will investigate.',
  },
  http: {
    summary: 'Validation service returned an unexpected status',
    hint:
      'The validation endpoint returned a non-2xx status that the wizard does not handle. ' +
      'Retry — if it persists, copy the diagnostic and file a support ticket.',
  },
}

/* ── The credential fields of the cloud profile ─────────────────────── */
function CredentialsSection({ profile, optional }: { profile: CloudProfile; optional: boolean }) {
  const store = useWizardStore()
  const [state, setState] = useState<ValidationState>(store.credentialValidated ? 'valid' : 'idle')
  /**
   * Specific failure detail — populated when validate() determines the
   * credentials are invalid OR validation itself failed. Displays a targeted
   * error card with remediation steps + retry button.
   */
  const [failure, setFailure] = useState<FailureDetail | null>(null)
  const [shown, setShown] = useState<Record<string, boolean>>({})
  const [signIn, setSignIn] = useState(false)
  const fields = profile.credentials.fields
  const missing = fields.some((f) => f.required && !(store.credentials[f.key] ?? '').trim())

  function change(key: string, value: string) {
    store.setCredential(key, value)
    setFailure(null)
    setState('idle')
  }

  function fail(kind: FailureKind, rawMessage?: string, status?: number) {
    const text = FAILURE_HINTS[kind]
    setFailure({ kind, ...text, hint: (kind === 'unreachable' && rawMessage) || text.hint, rawMessage, status })
    setState('invalid')
    store.setCredentialValidated(false)
  }

  /**
   * validate() — POSTs the credential map to /api/v1/credentials/validate
   * ({provider, installation, credentials}) and surfaces the exact failure
   * mode the backend reports: per docs/INVIOLABLE-PRINCIPLES.md #1, ANY
   * validation error is a hard "invalid".
   *
   * Backend wire format (handler/credentials.go):
   *   200 + valid=true   → the cloud accepted the credentials
   *   200 + valid=false  → the cloud refused them
   *   400 + field        → a field is missing or does not match its pattern
   *   401                → this pack is tried with a session only
   *   403 + detail       → the role of the person may not try this pack
   *   503                → no answer; the message says what to look at
   *   anything else      → unhandled
   */
  async function validate() {
    setState('validating')
    setFailure(null)
    const s = useWizardStore.getState()
    let res: Response
    try {
      res = await fetch(`${API_BASE}/v1/credentials/validate`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ provider: s.provider, installation: s.installation, credentials: credentialMap(s.credentials) }),
      })
    } catch (err) {
      fail('network', String(err))
      return
    }
    let data: { valid?: boolean; field?: string; message?: string; detail?: string }
    try {
      data = (await res.json()) as typeof data
    } catch (err) {
      fail('parse', String(err), res.status)
      return
    }
    if (res.ok && data.valid === true) {
      setState('valid')
      store.setCredentialValidated(true)
      return
    }
    const kind: FailureKind = res.status === 401 ? 'signed-out' : res.status === 403 ? 'forbidden' : res.status === 503 ? 'unreachable' : res.status === 400 ? 'invalid-field' : res.ok ? 'rejected' : 'http'
    fail(kind, data.field ? `${data.field}: ${data.message ?? ''}` : (data.message ?? data.detail), res.status)
  }

  return (
    <div data-testid="credentials-section" style={{
      borderRadius: 12, overflow: 'hidden',
      border: state === 'valid'
        ? '1.5px solid rgba(74,222,128,0.3)'
        : '1.5px solid var(--wiz-border-sub)',
      background: state === 'valid' ? 'rgba(74,222,128,0.03)' : 'var(--wiz-bg-xs)',
      transition: 'all 0.2s',
    }}>
      {/* Cloud header */}
      <div style={{ padding: '10px 14px', borderBottom: '1px solid var(--wiz-border-sub)' }}>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
          <span style={{ fontSize: 13, fontWeight: 600, color: 'var(--wiz-text-hi)' }}>{profile.displayName}</span>
          {state === 'valid' && <CheckCircle2 size={13} style={{ color: '#4ADE80' }} />}
        </div>
        <div style={{ fontSize: 11, color: 'var(--wiz-text-sub)', marginTop: 2 }}>
          {optional
            ? "Optional: leave every field empty to provision with the operator's credentials."
            : 'The credentials of your cloud account.'}
        </div>
      </div>

      <div style={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 8 }}>
        {fields.map((f) => (
          <label key={f.key} style={{ display: 'flex', flexDirection: 'column', gap: 5 }}>
            <span style={{ fontSize: 11, fontWeight: 500, color: 'var(--wiz-text-sub)' }}>
              {f.label} <span style={{ color: 'var(--wiz-text-hint)', marginLeft: 6 }}>{f.required ? 'required' : 'optional'}</span>
            </span>
            <div style={{ position: 'relative' }}>
              <input
                data-testid={`credential-${f.key}`}
                type={f.secret && !shown[f.key] ? 'password' : 'text'}
                autoComplete="off"
                value={store.credentials[f.key] ?? ''}
                onChange={(e) => change(f.key, e.target.value)}
                aria-invalid={state === 'invalid'}
                style={{
                  width: '100%', height: 38, borderRadius: 7,
                  border: `1.5px solid ${failure ? 'rgba(248,113,113,0.5)' : 'var(--wiz-border)'}`,
                  background: 'var(--wiz-bg-input)',
                  color: 'var(--wiz-text-hi)', fontSize: 13, paddingLeft: 10, paddingRight: 38,
                  outline: 'none', fontFamily: 'Inter, monospace',
                }}
              />
              {f.secret && (
                <button
                  type="button"
                  aria-label={`Show ${f.label}`}
                  onClick={() => setShown((m) => ({ ...m, [f.key]: !m[f.key] }))}
                  style={{ position: 'absolute', right: 10, top: '50%', transform: 'translateY(-50%)', background: 'none', border: 'none', color: 'var(--wiz-text-sub)', cursor: 'pointer', padding: 0, display: 'flex' }}
                >
                  {shown[f.key] ? <EyeOff size={14} /> : <Eye size={14} />}
                </button>
              )}
            </div>
          </label>
        ))}

        {(!optional || Object.keys(credentialMap(store.credentials)).length > 0) && (
          <SharedKeyQuestion
            className="text-xs text-[var(--wiz-text-md)]"
            value={store.credentialShared}
            onChange={store.setCredentialShared}
            hint="With “No” the Sovereign replaces this key by itself after the cutover and ends it. With “Yes” or “I do not know” it never touches it."
          />
        )}

        {/* Validate button */}
        <button
          type="button"
          data-testid="credentials-validate"
          onClick={validate}
          disabled={missing || state === 'validating' || state === 'valid'}
          style={{
            alignSelf: 'flex-start', height: 34, padding: '0 14px', borderRadius: 7,
            border: state === 'valid' ? '1.5px solid rgba(74,222,128,0.35)' : '1.5px solid var(--wiz-border)',
            background: state === 'valid' ? 'rgba(74,222,128,0.07)' : 'var(--wiz-bg-input)',
            color: state === 'valid' ? '#4ADE80' : 'var(--wiz-text-sub)',
            fontSize: 12, fontWeight: 600, cursor: missing || state === 'validating' || state === 'valid' ? 'default' : 'pointer',
            display: 'flex', alignItems: 'center', gap: 5, fontFamily: 'Inter, sans-serif',
          }}
        >
          {state === 'validating' && <Loader2 size={12} className="animate-spin" />}
          {state === 'valid'      && <CheckCircle2 size={12} />}
          {state === 'idle'       ? 'Validate' :
           state === 'invalid'    ? 'Retry' :
           state === 'validating' ? 'Checking…' : 'Validated'}
        </button>

        {/* Feedback */}
        {state === 'valid' && (
          <div style={{ display: 'flex', gap: 6, fontSize: 11, color: '#4ADE80', alignItems: 'center' }}>
            <CheckCircle2 size={12} /> Credentials validated — access confirmed
          </div>
        )}
        {failure && state === 'invalid' && (
          <ValidationErrorCard id="credentials-validation-err" failure={failure} onRetry={validate} disabled={missing} />
        )}
        {(failure?.kind === 'signed-out' || failure?.kind === 'forbidden') && (
          <button
            type="button"
            data-testid="credentials-sign-in"
            onClick={() => setSignIn(true)}
            style={{
              alignSelf: 'flex-start', height: 34, padding: '0 14px', borderRadius: 7,
              border: '1.5px solid var(--wiz-border)', background: 'var(--wiz-bg-input)', color: 'var(--wiz-accent)',
              fontSize: 12, fontWeight: 600, cursor: 'pointer', fontFamily: 'Inter, sans-serif',
            }}
          >
            {failure.kind === 'forbidden' ? 'Sign in as another person' : 'Sign in'}
          </button>
        )}
        {signIn && (
          <PinSignInModal
            open
            onClose={() => setSignIn(false)}
            title="Sign in to validate"
            onAuthenticated={() => {
              setSignIn(false)
              void validate()
            }}
          />
        )}
      </div>
    </div>
  )
}

export function StepCredentials() {
  const store = useWizardStore()
  const { next, back } = useStepNav()
  const loaded = useProfile(store.provider, store.installation)
  const profile = loaded?.state === 'ready' ? loaded.value : null
  const source = profile?.credentials.source

  // A cloud whose profile takes the operator's credentials asks for none;
  // one that takes either needs them validated only when some are typed.
  const typed = Object.keys(credentialMap(store.credentials)).length > 0
  const credentialsOk = source === 'operator' || (source === 'either' && !typed) || (!!source && store.credentialValidated)
  // No SSH key is asked for: catalyst-api plants a key on the nodes whose
  // private half no one holds, so no one logs in to a node with it.
  // Nothing is assumed about a typed key: the question has to be answered.
  const canProceed = credentialsOk && (source === 'operator' || !typed || store.credentialShared !== null)

  return (
    <StepShell
      title="Cloud credentials"
      description="Provide the credentials the profile of your cloud asks for. The Sovereign takes them over, and the copies made during provisioning are deleted after the hand-over."
      onNext={() => { if (canProceed) next() }}
      onBack={back}
      nextDisabled={!canProceed}
    >
      {!store.provider && (
        <div role="alert" style={{ fontSize: 12, color: '#F59E0B' }}>Choose a cloud on the provider step first.</div>
      )}
      {loaded?.state === 'loading' && <div style={{ fontSize: 12, color: 'var(--wiz-text-sub)' }}>Loading the profile of the cloud…</div>}
      {loaded?.state === 'error' && (
        <div role="alert" data-testid="credentials-profile-error" style={{ fontSize: 12, color: '#F87171' }}>
          The profile of the cloud cannot be read: {loaded.error.message}
        </div>
      )}
      {profile && source === 'operator' && (
        <div data-testid="credentials-operator" style={{ fontSize: 12, color: 'var(--wiz-text-sub)' }}>
          {profile.displayName} is provisioned with the operator's credentials. There is nothing to enter.
        </div>
      )}
      {profile && source !== 'operator' && <CredentialsSection profile={profile} optional={source === 'either'} />}
    </StepShell>
  )
}

/**
 * ValidationErrorCard — inline error banner shown beneath the credential
 * input when validate() determines the token is invalid OR validation
 * itself failed.
 *
 * Per docs/INVIOLABLE-PRINCIPLES.md #2 ("never compromise from quality")
 * we surface the exact failure mode + remediation hint + the raw backend
 * message verbatim so the operator can self-recover without filing a
 * support ticket.
 *
 * Closes #123 ([I] ux: error handling — what happens if the cloud
 * rejects the credentials).
 */
function ValidationErrorCard({
  id,
  failure,
  onRetry,
  disabled,
}: {
  id: string
  failure: FailureDetail
  onRetry: () => void | Promise<void>
  disabled: boolean
}) {
  const [retrying, setRetrying] = useState(false)
  const [copied, setCopied] = useState(false)

  async function retry() {
    setRetrying(true)
    try {
      await onRetry()
    } finally {
      setRetrying(false)
    }
  }

  async function copyDiagnostic() {
    const blob = JSON.stringify(
      {
        kind: failure.kind,
        summary: failure.summary,
        status: failure.status,
        rawMessage: failure.rawMessage,
      },
      null,
      2,
    )
    await navigator.clipboard.writeText(blob)
    setCopied(true)
    setTimeout(() => setCopied(false), 2000)
  }

  return (
    <div
      id={id}
      role="alert"
      style={{
        borderRadius: 8,
        border: '1px solid rgba(248,113,113,0.35)',
        background: 'rgba(248,113,113,0.05)',
        padding: '10px 12px',
        display: 'flex',
        flexDirection: 'column',
        gap: 8,
      }}
    >
      <div style={{ display: 'flex', alignItems: 'flex-start', gap: 8 }}>
        <AlertCircle size={14} style={{ color: '#F87171', flexShrink: 0, marginTop: 1 }} />
        <div style={{ flex: 1, minWidth: 0 }}>
          <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
            <span style={{ fontSize: 12, fontWeight: 700, color: '#F87171' }}>{failure.summary}</span>
            {failure.status !== undefined && (
              <span
                style={{
                  fontSize: 9,
                  fontWeight: 700,
                  fontFamily: 'JetBrains Mono, monospace',
                  color: '#F87171',
                  background: 'rgba(248,113,113,0.12)',
                  padding: '1px 6px',
                  borderRadius: 3,
                }}
              >
                HTTP {failure.status}
              </span>
            )}
          </div>
          <p style={{ margin: '4px 0 0', fontSize: 11, color: 'var(--wiz-text-md)', lineHeight: 1.5 }}>
            {failure.hint}
          </p>
          {failure.rawMessage && failure.rawMessage !== failure.hint && (
            <pre
              style={{
                margin: '6px 0 0',
                padding: '6px 8px',
                fontSize: 10.5,
                fontFamily: 'JetBrains Mono, monospace',
                color: 'var(--wiz-text-md)',
                background: 'rgba(0,0,0,0.25)',
                borderRadius: 5,
                whiteSpace: 'pre-wrap',
                wordBreak: 'break-word',
              }}
            >
              {failure.rawMessage}
            </pre>
          )}
        </div>
      </div>

      <div style={{ display: 'flex', gap: 6, alignItems: 'center', flexWrap: 'wrap' }}>
        <button
          type="button"
          onClick={retry}
          disabled={disabled || retrying}
          style={{
            display: 'inline-flex',
            alignItems: 'center',
            gap: 5,
            height: 28,
            padding: '0 10px',
            borderRadius: 6,
            border: '1px solid rgba(56,189,248,0.4)',
            background: 'rgba(56,189,248,0.1)',
            color: 'var(--wiz-accent)',
            fontSize: 11,
            fontWeight: 600,
            cursor: disabled || retrying ? 'default' : 'pointer',
            opacity: disabled ? 0.5 : 1,
            fontFamily: 'Inter, sans-serif',
          }}
        >
          {retrying ? <Loader2 size={11} className="animate-spin" /> : <RotateCw size={11} />}
          Retry validation
        </button>

        <button
          type="button"
          onClick={copyDiagnostic}
          style={{
            display: 'inline-flex',
            alignItems: 'center',
            gap: 5,
            height: 28,
            padding: '0 10px',
            borderRadius: 6,
            border: '1px solid var(--wiz-border)',
            background: 'transparent',
            color: 'var(--wiz-text-md)',
            fontSize: 11,
            fontWeight: 500,
            cursor: 'pointer',
            fontFamily: 'Inter, sans-serif',
          }}
        >
          <Copy size={11} />
          {copied ? 'Copied' : 'Copy diagnostic'}
        </button>

        <span style={{ fontSize: 10, color: 'var(--wiz-text-hint)', marginLeft: 'auto', display: 'inline-flex', alignItems: 'center', gap: 4 }}>
          <XCircle size={10} /> Token will not be persisted on our servers either way
        </span>
      </div>
    </div>
  )
}
