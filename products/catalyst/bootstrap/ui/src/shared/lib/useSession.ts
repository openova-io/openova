/**
 * useSession — small React Query hook around GET /api/v1/whoami (issue #689).
 *
 * The wizard surface is anonymous-first; the ProfileMenu in the header
 * needs to know whether the visitor has a session cookie so it can
 * either render a "Sign in" button (anonymous) or the operator's
 * email-initial avatar with a sign-out menu.
 *
 * Returns:
 *   - signedIn       — boolean, true when /whoami returned 200
 *   - email          — string | null, the authenticated email (200 path) or null
 *   - sub            — string | null, the Keycloak user id
 *   - loading        — boolean, true on first fetch
 *   - refetch        — () => void, force a re-poll (post-PIN-verify)
 *   - signOut        — async () => void, DELETE /auth/session + invalidate cache
 *
 * The query key is shared so any component reading the session sees the
 * same cached value.  Sovereign mode (console.<sov-fqdn>) is handled
 * separately via OIDC and doesn't share this hook — the catalyst-zero
 * detection is intentionally NOT in the hook because the hook is also
 * used by ProfileMenu in non-Catalyst-Zero contexts when present.
 */

import { useCallback } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { clearAuthed } from '@/app/auth-gate'
import { API_BASE, path as basePath } from '@/shared/config/urls'
import { clearTokens, loadTokens } from '@/shared/lib/oidc'

export interface SessionState {
  signedIn: boolean
  email: string | null
  sub: string | null
  /**
   * #3375 — the operator's Catalyst tier (viewer < developer < operator <
   * admin < owner), lower-cased, from GET /whoami. Empty string when the
   * session carries no tier claim. Threaded into the AppDetail Topology tab
   * so the DR Switchover control enables for the owner/admin tier instead of
   * rendering permanently disabled "Owner tier required".
   */
  tier: string
  /** #3375 — Keycloak realm-access roles (e.g. catalyst-owner) from /whoami. */
  roles: string[]
  loading: boolean
  refetch: () => void
  signOut: () => Promise<void>
}

interface WhoamiResponse {
  email: string
  sub: string
  verified: boolean
  /** Catalyst tier (#3375) — present on PIN-derived + chroot sessions. */
  tier?: string
  /** Keycloak realm-access claim (#3375). */
  realm_access?: { roles?: string[] }
}

const SESSION_QUERY_KEY = ['catalyst', 'session', 'whoami'] as const

async function fetchWhoami(): Promise<WhoamiResponse | null> {
  const res = await fetch(`${API_BASE}/v1/whoami`, {
    method: 'GET',
    credentials: 'include',
    headers: { Accept: 'application/json' },
  })
  if (res.status === 401) return null
  if (!res.ok) {
    // Treat 5xx as "session unknown — render the anonymous chrome but
    // don't lock anyone out". Throwing here would put the query in an
    // error state which the ProfileMenu would render as "signed out",
    // mirroring the desired behaviour.
    throw new Error(`whoami: HTTP ${res.status}`)
  }
  return (await res.json()) as WhoamiResponse
}

export function useSession(): SessionState {
  const qc = useQueryClient()
  const q = useQuery({
    queryKey: SESSION_QUERY_KEY,
    queryFn: fetchWhoami,
    // Re-fetch on window focus — if the operator signs in via the PIN
    // modal in another tab, the wizard tab picks it up on focus.
    refetchOnWindowFocus: true,
    // Don't retry hard on 5xx — one attempt is enough; the user can
    // refresh manually.
    retry: 1,
    staleTime: 30_000,
    // Treat null (401 from API) as a fully-resolved value, not an error.
    // We only enter the error branch on 5xx / network failures.
    networkMode: 'always',
  })

  const refetch = useCallback(() => {
    void qc.invalidateQueries({ queryKey: SESSION_QUERY_KEY })
  }, [qc])

  const signOut = useCallback(async () => {
    // Two-hop sign-out (caught live 2026-05-04: ending only the local
    // cookies left the operator silently re-authenticated as the same
    // identity on next page load because the Keycloak SSO session was
    // still alive and the OIDC PKCE auth-guard re-fetched a session
    // for it).
    //
    //   Hop 1 — DELETE /api/v1/auth/session: server records the
    //           session as ended (the old cookie is refused from then
    //           on), clears the
    //           catalyst_session + catalyst_refresh cookies (with the
    //           EXACT same Domain/Path/SameSite they were set with —
    //           a Domain mismatch silently no-ops the clear) and
    //           returns the Keycloak end_session_endpoint URL.
    //
    //   Hop 2 — window.location.replace(keycloakLogoutURL): hard-
    //           navigate to KC so it drops its SSO session, then KC
    //           redirects back to /login. Hard navigation (not the
    //           SPA router) is required because we need the browser
    //           to send the freshly-cleared cookie state on the next
    //           page load and to bypass any in-flight TanStack Query
    //           cache.
    // The id token names the session to the sign-in server; without it
    // that server asks "Do you want to log out?" on a page of its own.
    const idToken = loadTokens()?.idToken
    let next = basePath('login')
    try {
      const res = await fetch(`${API_BASE}/v1/auth/session`, {
        method: 'DELETE',
        credentials: 'include',
      })
      // Read on a refusal too: a 503 says that the session could not be
      // recorded as ended, and still names the sign-in server's address.
      const body = (await res.json().catch(() => ({}))) as {
        keycloakLogoutURL?: string
      }
      if (body.keycloakLogoutURL) {
        const url = new URL(body.keycloakLogoutURL, window.location.origin)
        if (idToken) url.searchParams.set('id_token_hint', idToken)
        next = url.toString()
      }
    } catch {
      // Network errors don't block client-side sign-out — fall through
      // to the local clear + hard navigate to /login.
    }
    // Nothing of the session stays in the tab: the realm tokens, the marker
    // that lets the route gate skip its check, and every cached answer.
    clearTokens()
    clearAuthed()
    qc.setQueryData(SESSION_QUERY_KEY, null)
    qc.clear()
    // Issue #3086: bare `/login` dropped the `/sovereign` basepath on
    // Catalyst-Zero (nginx serves the SPA only under `/sovereign/*`) →
    // 404 instead of the login screen. basePath('login') resolves to
    // `/sovereign/login` on Catalyst-Zero and `/login` on Sovereign
    // clusters — same basepath-aware target the route guard uses.
    //
    // replace, not href: the page that was signed in is not an entry the
    // Back button returns to.
    window.location.replace(next)
  }, [qc])

  const data = q.data ?? null
  return {
    signedIn: data !== null,
    email: data?.email ?? null,
    sub: data?.sub ?? null,
    // #3375 — expose tier + realm roles so the DR Switchover control can
    // enable for the owner/admin tier. The whoami handler already returns
    // both (auth.go HandleWhoami: Tier + realm_access.roles).
    tier: (data?.tier ?? '').toLowerCase(),
    roles: data?.realm_access?.roles ?? [],
    loading: q.isLoading,
    refetch,
    signOut,
  }
}
