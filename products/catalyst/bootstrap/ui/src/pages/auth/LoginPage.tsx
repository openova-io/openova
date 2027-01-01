/**
 * LoginPage — email-entry step of the 6-digit PIN auth flow (issue #688).
 *
 * Replaces the magic-link login screen. The operator types their email,
 * we POST /api/v1/auth/pin/issue, then route them to /login/verify with
 * the email + requestId in the URL so a refresh on the verify screen
 * keeps state. The PIN itself never enters the URL.
 */

import { useEffect, useState } from 'react'
import { motion } from 'framer-motion'
import { ArrowRight } from 'lucide-react'
import { useNavigate, useSearch } from '@tanstack/react-router'
import { AuthShell } from '@/app/layouts/AuthLayout'
import { Button } from '@/shared/ui/button'
import { Input } from '@/shared/ui/input'
import { API_BASE } from '@/shared/config/urls'
import { sanitizeNextParam } from '@/app/auth-gate'
import { sessionEndNotice } from '@/shared/lib/sessionEnded'
import { INVALID_ADDRESS, UNREACHABLE, isAddress, refusalText } from '@/shared/lib/signInErrors'

type State = 'idle' | 'sending' | 'error'

interface IssueReply {
  ok?: boolean
  requestId?: string
  /** false: the mail had no outcome yet when the page was answered. */
  sent?: boolean
  error?: string
  retryAfterSec?: number
}

/**
 * The state value of the request when an application of this Sovereign sent
 * the visitor here: the trusted return address is the platform's own
 * authorize route. Null when none did. The value is for the server alone,
 * which finds the application by it; it never reaches the page.
 */
function applicationRequest(next: string | undefined): string | null {
  const trusted = sanitizeNextParam(next)
  if (!trusted) return null
  const url = new URL(trusted, window.location.origin)
  return url.pathname === '/oidc/auth' ? (url.searchParams.get('state') ?? '') : null
}

interface Application {
  name: string
  /** The application's public page, the target of the way back. */
  address: string
}

/** Plain words between single slashes, a dot only inside a word: no query, no mark, nothing encoded. */
const PUBLIC_PATH = /^\/(?:[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*\/)*(?:[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*)?$/

/** The address when it is a plain https page, else empty: it becomes a link. */
function pageAddress(address: unknown): string {
  if (typeof address !== 'string' || !address.startsWith('https://')) return ''
  try {
    const url = new URL(address)
    return address === url.origin + url.pathname && PUBLIC_PATH.test(url.pathname) ? address : ''
  } catch {
    return ''
  }
}

/**
 * The application behind a request, as it is registered at the server. Name
 * and address are empty until it answers, when it knows none, and when it
 * cannot be reached: the page is complete without them.
 */
function useApplication(request: string | null): Application {
  const [application, setApplication] = useState<Application>({ name: '', address: '' })
  useEffect(() => {
    if (!request) return
    const aborter = new AbortController()
    fetch(`${API_BASE}/v1/auth/application?state=${encodeURIComponent(request)}`, {
      signal: aborter.signal,
    })
      .then((res) => (res.ok ? res.json() : null))
      .then((body: { name?: unknown; address?: unknown } | null) => {
        if (aborter.signal.aborted) return
        setApplication({
          name: typeof body?.name === 'string' ? body.name : '',
          address: pageAddress(body?.address),
        })
      })
      .catch(() => {})
    return () => aborter.abort()
  }, [request])
  return application
}

export function LoginPage() {
  const navigate = useNavigate()
  const search = useSearch({ strict: false }) as Record<string, string | undefined>
  const next = search['next']
  const initialError = search['error']
  const request = applicationRequest(next)
  const application = useApplication(request)

  const [email, setEmail] = useState('')
  const [state, setState] = useState<State>('idle')
  // URL-driven error banner copy. Each branch contains the literal token
  // the routing matrix asserts on (TC-R-033 'flow has changed', TC-R-061
  // 'code expired', TC-R-060 'wrong attempts'). Keep these phrases
  // verbatim — they are the user-visible contract.
  const [errorMsg, setErrorMsg] = useState<string>(
    initialError === 'pin-expired' || initialError === 'attempts-exceeded'
      ? refusalText({ error: initialError })
      : initialError === 'flow_changed'
        ? 'The sign-in flow has changed. Enter your email to receive a 6-digit code.'
        : '',
  )
  // Why the page the visitor had open came here (shared/lib/sessionEnded).
  const [endNotice] = useState(sessionEndNotice)

  async function onSubmit(e: React.FormEvent) {
    e.preventDefault()
    const address = email.trim()
    if (!address) return
    if (!isAddress(address)) {
      setErrorMsg(INVALID_ADDRESS)
      setState('error')
      return
    }
    setState('sending')
    setErrorMsg('')
    let res: Response
    try {
      res = await fetch(`${API_BASE}/v1/auth/pin/issue`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        credentials: 'include',
        body: JSON.stringify({ email: address }),
      })
    } catch {
      setErrorMsg(UNREACHABLE)
      setState('error')
      return
    }
    // An answer that is no JSON object (a gateway's error page) is a refusal
    // without a code.
    const body = ((await res.json().catch(() => null)) ?? {}) as IssueReply
    if (!res.ok || !body.ok || !body.requestId) {
      setErrorMsg(refusalText(body))
      setState('error')
      return
    }

    // Route to /login/verify with email + requestId in the URL so a
    // refresh keeps state. The code never enters the URL.
    const params: Record<string, string> = {
      email: address,
      requestId: body.requestId,
    }
    if (next) params.next = next
    if (body.sent === false) params.mail = 'pending'
    navigate({
      to: '/login/verify',
      search: params,
    })
  }

  function onAddressChange(value: string) {
    setEmail(value)
    // The text spoke about the address or the try before this one.
    if (state === 'error') {
      setErrorMsg('')
      setState('idle')
    }
  }

  return (
    <AuthShell>
      <motion.div
        initial={{ opacity: 0, y: 16 }}
        animate={{ opacity: 1, y: 0 }}
        transition={{ duration: 0.4, ease: [0.4, 0, 0.2, 1] }}
        className="flex flex-col gap-8"
      >
        <div className="flex flex-col gap-2 text-center">
          <h1 className="text-2xl font-semibold tracking-tight text-[var(--color-text-strong)]">
            Sign in to the Catalyst console
          </h1>
          <p className="text-[15px] text-[var(--color-text-dim)]">
            Enter your email to receive a 6-digit code.
          </p>
          {request !== null && (
            <p
              data-testid="login-from-application"
              className="text-[15px] text-[var(--color-text-dim)]"
            >
              After you sign in, you continue to {application.name || 'the application you opened'}.
            </p>
          )}
          {/*
            qa-loop iter-1 prefetch Fix #94 (TC-010 open-redirect anti-phishing):
            surface the actual canonical hostname so an operator who arrived via
            /login?next=https://evil.example.com/phish can see at a glance which
            host they're actually authenticating to. Read directly from
            window.location.host (browser-native, attacker cannot forge) and
            never from the next= parameter (which sanitizeNextParam already
            strips for hostname-bearing URLs).

            This also satisfies TC-010's matrix assertion that the rendered
            page contains the canonical console hostname token after the
            open-redirect block — Playwright reads document.body.innerText
            and the URL alone is not in textContent.
          */}
          {typeof window !== 'undefined' && window.location?.host && (
            <p
              data-testid="login-canonical-host"
              className="text-[12px] font-mono text-[var(--color-text-dim)]"
            >
              {window.location.host}
            </p>
          )}
          {/*
            The return address (`next`) is never shown, in no part: anyone
            can write a link to this page, so text taken from it would be
            text a stranger chose. It decides whether the sentence above
            appears. The name in it and the target of the way back below are
            the ones the application is registered with, from the server; the
            link shows its host, because a name alone proves nothing.
          */}
        </div>

        {/* URL-driven error banner. Surfaces independent of input state
            so the operator sees context for why they were bounced here
            (e.g. ?error=pin-expired, ?error=flow_changed). The Input's
            inline error continues to serve form-submit failures. */}
        {errorMsg && state !== 'error' && (
          <div
            role="alert"
            data-testid="login-error-banner"
            className="rounded-md border border-[var(--color-error)]/30 bg-[var(--color-error)]/10 px-4 py-3 text-sm text-[var(--color-error)]"
          >
            {errorMsg}
          </div>
        )}

        {endNotice && !errorMsg && (
          <p
            role="status"
            data-testid="login-session-ended"
            className="text-center text-sm text-[var(--color-text)]"
          >
            {endNotice}
          </p>
        )}

        <form onSubmit={onSubmit} className="flex flex-col gap-4" noValidate>
          <Input
            label="Email"
            type="email"
            placeholder="you@company.com"
            autoComplete="email"
            autoFocus
            value={email}
            onChange={(e) => onAddressChange(e.target.value)}
            error={state === 'error' ? errorMsg : undefined}
            hint={
              email.trim()
                ? 'We send the code to this address.'
                : 'Type your email address to turn on the button.'
            }
            data-testid="login-email"
          />

          <Button
            type="submit"
            loading={state === 'sending'}
            disabled={state === 'sending' || !email.trim()}
            aria-describedby={state === 'error' ? undefined : 'email-hint'}
            size="lg"
            className="mt-1 w-full"
            data-testid="login-submit"
          >
            Send code
            <ArrowRight className="h-4 w-4" />
          </Button>
        </form>

        {request !== null && application.address && (
          <a
            href={application.address}
            referrerPolicy="no-referrer"
            data-testid="login-back"
            className="inline-flex min-h-6 max-w-full items-center self-center text-center text-[15px] [overflow-wrap:anywhere] text-[var(--color-text-dim)] underline underline-offset-4 hover:text-[var(--color-text-strong)]"
          >
            Back to {application.name || 'the application'} ({new URL(application.address).host})
          </a>
        )}
      </motion.div>
    </AuthShell>
  )
}
