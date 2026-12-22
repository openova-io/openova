/**
 * _shared.test.tsx — Escape acts by what the dialog on the screen says, from
 * the moment it says it.
 */
import { useLayoutEffect } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render } from '@testing-library/react'
import { ModalShell } from './_shared'

afterEach(cleanup)

/** Presses Escape in the commit that changes `busy` to false, as a user (or a
 *  test) that reacts to the first sign of the answer does. */
function PressEscapeWhenDone({ busy }: { busy: boolean }) {
  useLayoutEffect(() => {
    if (!busy) document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
  }, [busy])
  return null
}

function Dialog({ busy, onClose }: { busy: boolean; onClose: () => void }) {
  return (
    <>
      <ModalShell
        id="probe"
        open
        title="Probe"
        onClose={() => {
          if (!busy) onClose()
        }}
      >
        <p>{busy ? 'busy' : 'done'}</p>
      </ModalShell>
      <PressEscapeWhenDone busy={busy} />
    </>
  )
}

describe('ModalShell', () => {
  it('closes on an Escape that comes with the render that made the dialog closable', () => {
    const onClose = vi.fn()
    const view = render(<Dialog busy onClose={onClose} />)
    expect(onClose).not.toHaveBeenCalled()
    view.rerender(<Dialog busy={false} onClose={onClose} />)
    expect(onClose).toHaveBeenCalledTimes(1)
  })
})
