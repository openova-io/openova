/**
 * complianceRedirects.ts — the addresses of the compliance pages that
 * CMP-053 deleted (the SRE dashboard and the policy drill-down) and the tab
 * of the posture hub each one opens now, so a bookmark or a link of the old
 * console lands on the hub and not on a 404:
 *
 *   /sre/compliance, /app/sre/compliance, /admin/compliance/sre → /posture
 *   /compliance/policy/<name>, /admin/compliance/policy/<name>  → /posture/policies?open=<name>
 *
 * router.tsx mounts the routes of complianceRedirectRoutes under the parent
 * each address names; the test mounts the same routes under stand-ins.
 */
import { createRoute, redirect, type AnyRoute } from '@tanstack/react-router'

/** The parent route of an old address: the root, the console layout, or /app (the mothership's fleet tree). */
export type RedirectParent = 'root' | 'console' | 'app'

/** The old addresses, by the parent route each one is mounted under. */
export const COMPLIANCE_REDIRECTS: readonly { parent: RedirectParent; path: string }[] = [
  { parent: 'root', path: '/admin/compliance/sre' },
  { parent: 'root', path: '/admin/compliance/policy/$policyName' },
  { parent: 'console', path: '/sre/compliance' },
  { parent: 'console', path: '/compliance/policy/$policyName' },
  { parent: 'app', path: '/sre/compliance' },
]

/** Where an old address goes: a policy opens on the Policies tab, a dashboard on the Overview. */
export function complianceTarget(params: { policyName?: string }): { to: string; search: { open?: string } } {
  return params.policyName ? { to: '/posture/policies', search: { open: params.policyName } } : { to: '/posture', search: {} }
}

/** The redirect routes of the old addresses mounted under the parent, which getParent returns. */
export function complianceRedirectRoutes(parent: RedirectParent, getParent: () => AnyRoute): AnyRoute[] {
  return COMPLIANCE_REDIRECTS.filter((r) => r.parent === parent).map((r) =>
    createRoute({
      getParentRoute: getParent,
      path: r.path,
      component: () => null,
      beforeLoad: ({ params }) => {
        const target = complianceTarget(params as { policyName?: string })
        throw redirect({ to: target.to as never, search: target.search as never, replace: true })
      },
    }) as unknown as AnyRoute,
  )
}
