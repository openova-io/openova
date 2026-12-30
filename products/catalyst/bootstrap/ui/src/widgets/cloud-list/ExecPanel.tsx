/**
 * ExecPanel — EPIC-4 Slice E2 (#1099). Pod Exec tab content.
 *
 * The panel first reads the access targets and grants of the Sovereign
 * (access.api, the routes of the primary region):
 *
 *   - A read is refused with access-not-installed (the Sovereign does not
 *     serve both access kinds): the direct shell as before. Open Shell opens
 *     the WebSocket
 *     GET /api/v1/sovereigns/{id}/k8s/exec/{ns}/{pod}/{container}?command=/bin/sh
 *     (execWebSocketURL) and mounts xterm.js on it; the shell is not recorded.
 *   - The access kinds are installed: a shell into a pod is an access session.
 *     With a grant of the signed-in person in force on a pod target of the
 *     namespace the panel links to the access client (clientURL); without one
 *     it opens the request dialog. Only an owner may still open the direct
 *     shell, with a reason of at least 10 characters (&reason=): the route
 *     audits its opening as break-glass and refuses anyone else.
 *   - Any other refusal of the read: its sentence and a way to read again,
 *     never the direct shell.
 *
 * A socket error or a close of the socket by the server shows an error (with
 * the close code and reason) and Retry, which dials again the same way.
 *
 * Per docs/INVIOLABLE-PRINCIPLES.md #5 (RBAC) the server is the
 * authoritative gate (tier developer or higher, and owner with a reason for
 * the break-glass shell); this UI disables the buttons when canExec is false.
 */

import { useEffect, useRef, useState } from 'react'
import { Terminal } from 'xterm'
import { FitAddon } from '@xterm/addon-fit'
import 'xterm/css/xterm.css'

import { execWebSocketURL } from '@/pages/sovereign/cloud-list/resource.api'
import {
  AccessError,
  NOT_INSTALLED,
  atLeast,
  callerTier,
  clientURL,
  isPending,
  sentenceOf,
  useAccessGrants,
  useAccessRefresh,
  useAccessTargets,
} from '@/pages/sovereign/access/access.api'
import { RequestAccessDialog } from '@/pages/sovereign/access/RequestAccessDialog'
import { DETECTED_MODE } from '@/shared/lib/detectMode'
import { useSession } from '@/shared/lib/useSession'
import { checkSession } from '@/shared/lib/sessionEnded'

export interface ExecPanelProps {
  deploymentId: string
  ns: string
  pod: string
  /** Container name. Pod's first container when omitted at call site. */
  container: string
  /** Caller's tier-developer-or-higher check. UI courtesy hide; the
   *  server is the authoritative gate. */
  canExec?: boolean
  /** Test seam — substitute the WebSocket constructor. */
  websocketFactory?: (url: string) => WebSocket
  /** Test seam — disable terminal mounting. */
  disableTerminal?: boolean
}

type Phase = 'idle' | 'connecting' | 'ready' | 'error'

/** The least length of a break-glass reason, as the route reads it (clusterwrite.MinReasonLength). */
const MIN_REASON = 10

const openClass =
  'mt-3 rounded bg-[var(--color-accent)] px-3 py-1.5 text-sm font-medium text-[var(--color-accent-text)] disabled:opacity-50'
const dimClass = 'mt-2 text-xs text-[var(--color-text-dim)]'

export function ExecPanel(props: ExecPanelProps) {
  const {
    deploymentId,
    ns,
    pod,
    container,
    canExec = true,
    websocketFactory,
    disableTerminal = false,
  } = props

  const session = useSession()
  const targets = useAccessTargets(deploymentId)
  const grants = useAccessGrants(deploymentId)
  const refresh = useAccessRefresh()
  const fqdn = DETECTED_MODE.sovereignFQDN ?? null

  const [phase, setPhase] = useState<Phase>('idle')
  const [error, setError] = useState<string | null>(null)
  // Each click of Open Shell, Emergency shell or Retry is one connection
  // attempt. The socket lives as long as its attempt: a phase change does
  // not close it.
  const [attempt, setAttempt] = useState(0)
  // The reason the attempt dials with: null for the direct shell of a
  // Sovereign without the access kinds, the break-glass reason otherwise.
  const [dialReason, setDialReason] = useState<string | null>(null)
  const [reason, setReason] = useState('')
  const [asking, setAsking] = useState(false)
  // The effect dials again when the pod coordinates change after an attempt
  // (the caller passes a placeholder container until the pod loads), so the
  // phase starts again at connecting, which renders the terminal first.
  const target = `${deploymentId}/${ns}/${pod}/${container}`
  const [dialed, setDialed] = useState(target)
  if (dialed !== target) {
    setDialed(target)
    if (attempt > 0) {
      setError(null)
      setPhase('connecting')
    }
  }

  const termContainerRef = useRef<HTMLDivElement | null>(null)

  function dial(withReason: string | null) {
    setDialReason(withReason)
    setError(null)
    setPhase('connecting')
    setAttempt((n) => n + 1)
  }

  useEffect(() => {
    if (attempt === 0) return

    // The handlers act only while this attempt is current: the panel's own
    // close (a new attempt, the unmount) is not a failure of the shell.
    let current = true

    // 1. Always open the WebSocket — even in test mode where the
    //    terminal is disabled, the WS lifecycle is the contract part
    //    we actually exercise.
    const factory = websocketFactory ?? ((u: string) => new WebSocket(u))
    const url = execWebSocketURL(deploymentId, ns, pod, container)
    let ws: WebSocket
    try {
      ws = factory(dialReason === null ? url : `${url}&reason=${encodeURIComponent(dialReason)}`)
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e))
      setPhase('error')
      return
    }
    ws.binaryType = 'arraybuffer'
    ws.onopen = () => {
      if (current) setPhase('ready')
    }
    ws.onerror = () => {
      if (!current) return
      setError('WebSocket error')
      setPhase('error')
    }
    ws.onclose = (ev: CloseEvent) => {
      // The server ends the shell with a close frame (1000 when the exec
      // stream ends, 1011 with the apiserver error), which fires no error
      // event. Don't auto-reconnect — exec sessions are 1:1.
      if (!current) return
      const closed = `the shell closed: ${ev.code}${ev.reason ? ` ${ev.reason}` : ''}`
      setError((prev) => prev ?? closed)
      setPhase('error')
      if (ev.code !== 1000) void checkSession() // the close may be the end of the session
    }
    const release = (why: string) => {
      current = false
      try {
        ws.close(1000, why)
      } catch {
        /* noop */
      }
    }

    // 2. In tests we skip terminal mount; the WS is enough to exercise.
    if (disableTerminal) {
      return () => release('unmount')
    }

    if (!termContainerRef.current) {
      // No terminal to attach the shell to: never leave a socket open
      // that nothing renders.
      release('no-container')
      setError('the terminal could not be mounted')
      setPhase('error')
      return
    }

    const term = new Terminal({
      convertEol: true,
      scrollback: 5_000,
      fontFamily:
        'JetBrains Mono, ui-monospace, SFMono-Regular, Menlo, Consolas, monospace',
      fontSize: 12,
      theme: { background: '#0c0d10', foreground: '#d8dee9' },
    })
    const fit = new FitAddon()
    term.loadAddon(fit)
    term.open(termContainerRef.current)
    try {
      fit.fit()
    } catch {
      /* noop */
    }
    ws.onmessage = (ev) => {
      term.write(decodeFrame(ev.data))
    }
    // Wire stdin: every keystroke → WS.
    const stdinDisposable = term.onData((data: string) => {
      try {
        ws.send(new TextEncoder().encode(data))
      } catch {
        /* noop */
      }
    })

    return () => {
      try {
        stdinDisposable.dispose()
      } catch {
        /* noop */
      }
      release('unmount')
      try {
        term.dispose()
      } catch {
        /* noop */
      }
    }
  }, [attempt, dialReason, deploymentId, ns, pod, container, websocketFactory, disableTerminal])

  // The access state of the Sovereign. As on the route, the kinds count as
  // installed only when both are served. A refusal other than
  // access-not-installed is never read as "not installed".
  const notInstalled = [targets.error, grants.error].some((e) => e instanceof AccessError && e.code === NOT_INSTALLED)
  const readError = notInstalled ? null : (targets.error ?? grants.error ?? null)
  const access = notInstalled
    ? 'direct'
    : readError
      ? 'failed'
      : targets.data === undefined || grants.data === undefined || session.loading
        ? 'loading'
        : 'installed'

  let idle = null
  if (access === 'direct') {
    idle = (
      <>
        <p className="text-sm text-[var(--color-text-dim)]">
          Click <strong>Open Shell</strong> to open a shell into{' '}
          <code>{pod}/{container}</code>. The session is not recorded.
        </p>
        <button type="button" data-testid="exec-panel-open" onClick={() => dial(null)} disabled={!canExec} className={openClass}>
          Open Shell
        </button>
        {!canExec && (
          <p className="mt-2 text-xs text-rose-300">
            You need tier-developer or higher to open a shell session.
          </p>
        )}
      </>
    )
  } else if (access === 'loading') {
    idle = (
      <p data-testid="exec-panel-loading" className="text-sm text-[var(--color-text-dim)]">
        Reading the access state of this pod…
      </p>
    )
  } else if (access === 'failed') {
    idle = (
      <div data-testid="exec-panel-access-error" className="text-sm">
        <p>The access state could not be read, so no shell opens: {sentenceOf(readError)}</p>
        <button
          type="button"
          data-testid="exec-panel-access-retry"
          onClick={() => {
            void targets.refetch()
            void grants.refetch()
          }}
          className="mt-2 rounded border border-[var(--color-border)] px-2 py-1 text-xs"
        >
          Read again
        </button>
      </div>
    )
  } else {
    const me = (session.email ?? '').toLowerCase()
    const owner = atLeast(callerTier(session.tier ?? '', session.roles ?? []), 'owner')
    const podTargets = (targets.data ?? []).filter((t) => t.kind === 'pod' && t.namespace === ns)
    const names = new Set(podTargets.map((t) => t.name))
    const mine = (grants.data ?? []).filter((g) => me !== '' && g.subject.toLowerCase() === me && g.namespace === ns && names.has(g.target))
    const live = mine.find((g) => g.phase === 'Active' && g.inForce && !g.suspended)
    const waiting = mine.find(isPending)
    const mayAsk = podTargets.some((t) => t.mayRequest)
    const why = podTargets.length === 0 ? `No access target covers the pods of the namespace ${ns}.` : 'No access target of these pods lets your tier ask for access.'
    const reasonOK = reason.trim().length >= MIN_REASON
    idle = (
      <>
        <p className="text-sm text-[var(--color-text-dim)]">
          On this Sovereign a shell into <code>{pod}/{container}</code> opens as an access session in the access client.
        </p>
        {live && fqdn ? (
          <a data-testid="exec-panel-connect" href={clientURL(fqdn, live.namespace, live.name)} target="_blank" rel="noopener noreferrer" className={`inline-block ${openClass}`}>
            Open access session
          </a>
        ) : null}
        {live && !fqdn ? (
          <p data-testid="exec-panel-connect-reason" className={dimClass}>
            The address of this Sovereign is not known here, so the access session cannot open.
          </p>
        ) : null}
        {live ? null : (
          <>
            <button type="button" data-testid="exec-panel-request" onClick={() => setAsking(true)} disabled={!canExec || !mayAsk} className={openClass}>
              Request access
            </button>
            {mayAsk ? null : (
              <p data-testid="exec-panel-request-reason" className={dimClass}>
                {why}
              </p>
            )}
            {waiting ? (
              <p data-testid="exec-panel-waiting" className={dimClass}>
                Your request for {waiting.target} waits for approval ({(waiting.approvals ?? []).length} of {waiting.approvalsNeeded}).
              </p>
            ) : null}
          </>
        )}
        {owner ? (
          <div data-testid="exec-panel-break-glass" className="mt-4 border-t border-[var(--color-border)] pt-3">
            <label className="block text-xs text-[var(--color-text-dim)]">
              Emergency shell without an access session: the reason (at least {MIN_REASON} characters) is audited as break-glass.
              <input
                data-testid="exec-panel-reason"
                value={reason}
                onChange={(e) => setReason(e.target.value)}
                className="mt-1 w-full rounded border border-[var(--color-border)] bg-[var(--color-bg)] p-1 text-sm"
              />
            </label>
            <button
              type="button"
              data-testid="exec-panel-emergency"
              onClick={() => dial(reason.trim())}
              disabled={!canExec || !reasonOK}
              className="mt-2 rounded border border-rose-400 px-3 py-1.5 text-sm text-rose-200 disabled:opacity-50"
            >
              Emergency shell
            </button>
          </div>
        ) : (
          <p data-testid="exec-panel-owner-only" className={dimClass}>
            Only an owner may open a shell without an access session.
          </p>
        )}
        {asking ? (
          <RequestAccessDialog id={deploymentId} targets={podTargets} onClose={() => setAsking(false)} onSent={refresh} />
        ) : null}
      </>
    )
  }

  const kind =
    dialReason === null
      ? 'direct shell, not recorded.'
      : 'emergency shell: its opening is audited as break-glass, the session is not recorded.'

  return (
    <div className="space-y-3" data-testid="exec-panel" data-phase={phase} data-access={access}>
      {phase === 'idle' && (
        <div className="rounded-lg border border-[var(--color-border)] bg-[var(--color-bg-2)] p-6">{idle}</div>
      )}

      {phase === 'error' && (
        <div data-testid="exec-panel-error" className="rounded-lg border border-rose-500 bg-[var(--color-bg-2)] p-6 text-sm text-rose-300">
          Error: {error}
          <button
            type="button"
            onClick={() => dial(dialReason)}
            className="ml-4 rounded border border-rose-400 px-2 py-1 text-xs text-rose-200"
          >
            Retry
          </button>
        </div>
      )}

      {(phase === 'connecting' || phase === 'ready') && (
        <div className="space-y-2">
          <div data-testid="exec-panel-banner" className="rounded bg-amber-500/10 px-3 py-2 text-xs text-amber-300">
            {phase === 'connecting' ? 'Connecting…' : 'Connected'} — {kind}
          </div>
          <div
            data-testid="exec-panel-terminal"
            ref={termContainerRef}
            tabIndex={0}
            className="h-[480px] w-full rounded border border-[var(--color-border)] bg-[#0c0d10] p-1"
          />
        </div>
      )}
    </div>
  )
}

function decodeFrame(data: unknown): string {
  if (typeof data === 'string') return data
  if (data instanceof ArrayBuffer) return new TextDecoder().decode(data)
  return ''
}
