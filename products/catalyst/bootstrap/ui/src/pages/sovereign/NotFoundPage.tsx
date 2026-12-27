/**
 * NotFoundPage — an address the console does not know.
 *
 * It mounts SovereignConsoleLayout itself, because an unmatched address
 * belongs to no layout route: a signed-in person keeps the menu and the
 * sign-out, a person without a session is sent to sign-in like anywhere
 * else.
 */

import { Link } from '@tanstack/react-router'
import { SovereignConsoleLayout } from '@/app/layouts/SovereignConsoleLayout'
import { DETECTED_MODE } from '@/shared/lib/detectMode'

export function NotFoundPage() {
  // On the mother console `/` leads to its own start page.
  const isSovereign = DETECTED_MODE.mode === 'sovereign'
  return (
    <SovereignConsoleLayout>
      <div data-testid="not-found-page" className="flex max-w-xl flex-col items-start gap-3">
        <h1 className="text-xl font-semibold text-[var(--color-text-strong)]">
          This page does not exist
        </h1>
        <p className="text-sm text-[var(--color-text-dim)]">
          The address may be mistyped, or the page may have moved.
        </p>
        <Link
          to={(isSovereign ? '/dashboard' : '/') as never}
          data-testid="not-found-home-link"
          className="text-sm text-[var(--color-accent)] underline"
        >
          {isSovereign ? 'Go to the dashboard' : 'Go to the start page'}
        </Link>
      </div>
    </SovereignConsoleLayout>
  )
}
