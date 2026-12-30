/**
 * HandoverOpenButton — the button that opens the Sovereign console.
 *
 * It is a button and not a link: the address does not exist before the
 * click (see `useHandoverLink`), and a link would let a dead one be copied
 * or opened in a new tab. While the link is being read the button keeps the
 * keyboard focus and says what happens; after a failure it reads
 * "Try again", next to the words of `link.problem`.
 */
import type { HandoverLink } from './useHandoverLink'

const LABEL: Record<HandoverLink['phase'], string> = {
  idle: 'Open your Sovereign console →',
  opening: 'Opening your Sovereign console…',
  failed: 'Try again',
}

export interface HandoverOpenButtonProps {
  link: HandoverLink
  className: string
  testId: string
  /** Defaults to `link.open`. */
  onOpen?: () => void
}

export function HandoverOpenButton({ link, className, testId, onOpen }: HandoverOpenButtonProps) {
  return (
    <button
      type="button"
      className={className}
      data-testid={testId}
      aria-disabled={link.phase === 'opening'}
      onClick={onOpen ?? link.open}
    >
      {LABEL[link.phase]}
    </button>
  )
}
