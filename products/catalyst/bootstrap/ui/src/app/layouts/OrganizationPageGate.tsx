/**
 * OrganizationPageGate: the pages of the installation's administrators are not
 * opened in an Organization's console (ACC-623).
 *
 * The roles and grants of the whole Sovereign, the publishing of Blueprints to
 * its catalog and its billing belong to its administrators, and the API
 * refuses their calls to an Organization session. The gate says so in one
 * sentence instead of mounting a page whose every read fails. It follows the
 * router, so a link inside the console is held as well as a typed address. The
 * API stays the boundary; this is the part a person sees.
 */
import type { ReactNode } from 'react'
import { Link, useRouterState } from '@tanstack/react-router'
import { pathRelativeToBasepath } from '@/shared/lib/basepathRelative'

const ADMINISTRATOR_PATHS: readonly { path: RegExp; subject: string }[] = [
  { path: /^\/rbac(\/|$)/, subject: 'The roles and grants of this installation' },
  { path: /^\/blueprints(\/|$)/, subject: 'The Blueprints of this installation' },
  { path: /^\/(billing|bss)(\/|$)/, subject: 'The invoices and orders of this installation' },
]

export function OrganizationPageGate({ children }: { children: ReactNode }) {
  const pathname = useRouterState({ select: (s) => s.location.pathname })
  const here = pathRelativeToBasepath(pathname)
  const held = ADMINISTRATOR_PATHS.find((p) => p.path.test(here))
  if (!held) return <>{children}</>
  return (
    <div className="flex flex-col gap-3 p-6 text-sm" data-testid="administrator-page">
      <p>{held.subject} are managed by its administrators, not from the console of an Organization.</p>
      <Link to={'/apps' as never} className="text-[var(--color-accent)]" data-testid="administrator-page-back">
        Back to your applications
      </Link>
    </div>
  )
}
