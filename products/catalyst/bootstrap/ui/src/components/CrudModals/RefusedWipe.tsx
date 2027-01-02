/**
 * RefusedWipe: the whole sentence of a wipe that was refused or did not end,
 * and, where the sentence names it, the one step that is left: the record of an
 * installation whose cloud account nothing tells any more is closed alone.
 * catalyst-api judges whether the record may be closed; the typed domain is the
 * confirmation it asks for.
 */

import { useState } from 'react'
import { closeRecord, namesClosing } from '@/lib/wipe.api'

export interface RefusedWipeProps {
  deploymentId: string
  /** The domain the person typed to confirm. */
  confirmed: string
  error: string
  testId: string
}

export function RefusedWipe({ deploymentId, confirmed, error, testId }: RefusedWipeProps) {
  const [busy, setBusy] = useState(false)
  const [answer, setAnswer] = useState<{ closed: boolean; text: string } | null>(null)

  async function close() {
    setBusy(true)
    try {
      setAnswer(await closeRecord(deploymentId, confirmed))
    } catch (e) {
      setAnswer({ closed: false, text: e instanceof Error ? e.message : String(e) })
    } finally {
      setBusy(false)
    }
  }

  return (
    <div>
      <pre
        data-testid={testId}
        role="alert"
        style={{
          marginTop: 8, padding: 8, fontSize: 11, background: 'var(--color-bg-2)', color: 'var(--color-danger)',
          borderRadius: 4, whiteSpace: 'pre-wrap', overflowWrap: 'anywhere',
        }}
      >
        {error}
      </pre>
      {namesClosing(deploymentId, error) && !answer?.closed ? (
        <button
          type="button"
          data-testid={`${testId}-close-record`}
          onClick={close}
          disabled={busy}
          style={{
            marginTop: 8, padding: '4px 10px', fontSize: 12, fontWeight: 600, borderRadius: 5,
            border: '1px solid var(--color-danger)', background: 'transparent', color: 'var(--color-danger)',
            cursor: busy ? 'not-allowed' : 'pointer',
          }}
        >
          {busy ? 'Closing the record…' : 'Delete record only'}
        </button>
      ) : null}
      {answer ? (
        <p data-testid={`${testId}-close-answer`} role="status" style={{ marginTop: 8, fontSize: 12, overflowWrap: 'anywhere' }}>
          {answer.text}
        </p>
      ) : null}
    </div>
  )
}
