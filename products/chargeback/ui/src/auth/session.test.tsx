// @vitest-environment happy-dom
import { act, createElement } from 'react'
import { createRoot } from 'react-dom/client'
import { describe, expect, it, vi } from 'vitest'

/**
 * The session reads GET /api/v1/me (BSS-150): the menu is built from its
 * answer. A 401 is "no session"; any other failure is an error the shell
 * shows as such, never a principal of nothing.
 */

;(globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT: boolean }).IS_REACT_ACT_ENVIRONMENT = true

let answer: () => Promise<unknown> = async () => ({})
const paths: string[] = []
vi.mock('../api/client', async (original) => {
  const real = await original<typeof import('../api/client')>()
  return {
    ...real,
    api: {
      ...real.api,
      get: (path: string) => {
        paths.push(path)
        return answer()
      },
    },
  }
})

import { ApiError } from '../api/client'
import { SessionProvider, useSession } from './session'

function Probe() {
  const { me, loading, error } = useSession()
  return createElement('p', null, loading ? 'loading' : `me=${me?.email ?? 'none'} error=${error ?? 'none'}`)
}

async function mount(): Promise<string> {
  const el = document.createElement('div')
  const root = createRoot(el)
  await act(async () => {
    root.render(createElement(SessionProvider, null, createElement(Probe)))
  })
  const text = el.textContent ?? ''
  act(() => root.unmount())
  return text
}

describe('the session reads GET /api/v1/me', () => {
  it('keeps the principal it answers', async () => {
    paths.length = 0
    answer = async () => ({ email: 'ops@nc.example', role: 'operator', modules: ['capacity'] })
    expect(await mount()).toBe('me=ops@nc.example error=none')
    expect(paths).toEqual(['/me'])
  })

  it('a 401 is no session, and no error', async () => {
    answer = async () => {
      throw new ApiError(401, 'sign in required', { error: 'sign in required' })
    }
    expect(await mount()).toBe('me=none error=none')
  })

  it('any other failure is an error, with what the read answered', async () => {
    answer = async () => {
      throw new ApiError(502, 'HTTP 502', null)
    }
    expect(await mount()).toBe('me=none error=HTTP 502')
    answer = async () => {
      throw new TypeError('Failed to fetch')
    }
    expect(await mount()).toBe('me=none error=Failed to fetch')
  })
})
