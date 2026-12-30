import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from 'react'
import { api, ApiError } from '../api/client'
import type { Me } from '../api/types'
import { noteServerBuild } from '../lib/build'

interface SessionState {
  me: Me | null
  loading: boolean
  /** Why GET /api/v1/me failed, when it failed with anything but 401 (BSS-150). */
  error?: string | null
  refresh: () => Promise<Me | null>
  logout: () => Promise<void>
}

const Ctx = createContext<SessionState>({
  me: null,
  loading: true,
  error: null,
  refresh: async () => null,
  logout: async () => {},
})

export function SessionProvider({ children }: { children: ReactNode }) {
  const [me, setMe] = useState<Me | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)

  const refresh = useCallback(async () => {
    try {
      // GET /api/v1/me: the principal, its permissions and the provider
      // modules that are on, which the menu is built from (BSS-150).
      const m = await api.get<Me>('/me')
      // The session document has carried the server's version since it was
      // written; it is the same value the response header carries, and this
      // is the first call the console makes (lib/build.ts).
      noteServerBuild(m.version)
      setMe(m)
      setError(null)
      return m
    } catch (e) {
      // 401 = no session. Anything else is a read that failed: the shell
      // says so rather than build a menu from nothing (BSS-150).
      const failed = !(e instanceof ApiError) || e.status !== 401
      if (failed) console.warn('me', e)
      setError(failed ? (e instanceof Error ? e.message : String(e)) : null)
      setMe(null)
      return null
    } finally {
      setLoading(false)
    }
  }, [])

  const logout = useCallback(async () => {
    try {
      await api.post('/auth/logout')
    } finally {
      setMe(null)
    }
  }, [])

  useEffect(() => {
    void refresh()
  }, [refresh])

  const value = useMemo(() => ({ me, loading, error, refresh, logout }), [me, loading, error, refresh, logout])
  return <Ctx.Provider value={value}>{children}</Ctx.Provider>
}

export function useSession() {
  return useContext(Ctx)
}

// The home route follows the lens: any Sovereign-scoped binding lands on the
// Sovereign overview, everyone else on their own (DESIGN.md §10.9).
export { homeFor } from '../lib/access'
