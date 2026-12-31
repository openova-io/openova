import { afterEach, describe, expect, it, vi } from 'vitest'
import { reloadWhenRestored } from './restoredPage'

function pageshow(persisted: boolean) {
  window.dispatchEvent(Object.assign(new Event('pageshow'), { persisted }))
}

afterEach(() => {
  vi.unstubAllGlobals()
  document.documentElement.style.visibility = ''
})

describe('reloadWhenRestored', () => {
  it('hides and reloads a page that the Back button brings back from memory, and only that', () => {
    const reload = vi.fn()
    vi.stubGlobal('location', { ...window.location, reload })
    reloadWhenRestored()

    pageshow(false)
    expect(reload).not.toHaveBeenCalled()
    expect(document.documentElement.style.visibility).toBe('')

    pageshow(true)
    expect(reload).toHaveBeenCalledTimes(1)
    expect(document.documentElement.style.visibility).toBe('hidden')
  })
})
