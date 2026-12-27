/**
 * PortalShell — pixel-port of core/console/src/components/PortalShell.svelte.
 *
 * Layout contract (matches canonical 1:1):
 *   • flex min-h-screen wrapper
 *   • left rail: <Sidebar /> w-56 fixed
 *   • main: ml-56 flex-1 with a 56px sticky header band hosting the
 *     NotificationBell + ThemeToggle + ProfileMenu (top-right) and the
 *     page title left-aligned at the start of the band.
 *
 * Per founder mandate #531 (2026-05-02), the page title is left-aligned
 * (sat in the LEFT slot), and a NotificationBell is rendered to the
 * LEFT of the ThemeToggle in the right slot. The previous 3-slot
 * centred-title layout (#366 item 2) has been retired — operators
 * universally read titles from the upper-left of the surface, and the
 * centred treatment was cited as one of the polish bugs to remove.
 *
 * Header layout (left → right):
 *   • title (h1, left)            — `pageTitle`
 *   • optional left slot          — `headerSlotLeft` (breadcrumb / sub-nav)
 *   • flex spacer
 *   • optional right slot         — `headerSlotRight` (FQDN switcher etc.)
 *   • <NotificationBell />        — global notifications affordance
 *   • <ThemeToggle />             — theme switcher
 *   • <ProfileMenu />             — signed-in user identity (#750)
 *
 * Issue #750 — identity placement: the provisioning surface previously
 * embedded a bespoke "Operator / Provisioning session" card in the
 * bottom-left of the Sidebar. That widget is gone; the canonical
 * <ProfileMenu /> (the same widget the wizard header uses) now lives
 * in the top-right of this shell so identity placement is consistent
 * across wizard + provisioning + Sovereign-console.
 *
 * The canonical shell handles auth + org-console resolution; in the
 * Sovereign-provision wizard context that's not relevant — the wizard
 * runs unauthenticated and the deploymentId IS the org-console identity. The shell
 * therefore only needs the deployment id + an optional resolved
 * sovereign FQDN to mirror the same chrome.
 *
 * Inside the signed-in console the frame is NOT this component's job:
 * SovereignConsoleLayout mounts one ConsoleFrame around every route, and
 * PortalShell only fills that frame's header slots. It draws the frame
 * itself only for the routes outside that layout (`/provision/...`,
 * `/app/...`), so there is never a frame inside a frame.
 *
 * Per docs/INVIOLABLE-PRINCIPLES.md #4 (never hardcode), every layout
 * value is a Tailwind utility (so it follows core/console's CSS), not
 * an inlined px / hex.
 */

import { useContext, useEffect } from 'react'
import type { ReactNode } from 'react'
import { createPortal } from 'react-dom'
import { ConsoleFrameChrome } from './ConsoleFrame'
import { ConsoleFrameContext } from './consoleFrameContext'

interface PortalShellProps {
  /** Stable deploymentId from the URL parameter. */
  deploymentId: string
  /** Resolved Sovereign FQDN (passed through to Sidebar's estate slot). */
  sovereignFQDN?: string | null
  /** Page title shown left-aligned at the start of the header. */
  pageTitle?: string
  /** Optional left slot — breadcrumb / sub-nav / back link. Renders to
   *  the right of the title so a back-link reads as a sub-affordance
   *  of the page's identity. */
  headerSlotLeft?: ReactNode
  /** Optional right slot — FQDN switcher / page-specific affordances.
   *  Rendered LEFT of the NotificationBell + ThemeToggle. */
  headerSlotRight?: ReactNode
  children: ReactNode
}

export function PortalShell({
  deploymentId,
  sovereignFQDN,
  pageTitle,
  headerSlotLeft,
  headerSlotRight,
  children,
}: PortalShellProps) {
  const frame = useContext(ConsoleFrameContext)
  const setPageScope = frame?.setPageScope

  useEffect(() => {
    if (!setPageScope) return
    setPageScope({ deploymentId, sovereignFQDN })
    return () => setPageScope(null)
  }, [setPageScope, deploymentId, sovereignFQDN])

  const headerLeft = (
    <>
      {pageTitle ? (
        <h1
          data-testid="portal-header-title"
          className="truncate text-base font-semibold text-[var(--color-text-strong)]"
        >
          {pageTitle}
        </h1>
      ) : null}
      {headerSlotLeft}
    </>
  )

  if (frame) {
    return (
      <>
        {frame.leftSlot ? createPortal(headerLeft, frame.leftSlot) : null}
        {frame.rightSlot ? createPortal(headerSlotRight, frame.rightSlot) : null}
        {children}
      </>
    )
  }

  return (
    <ConsoleFrameChrome
      deploymentId={deploymentId}
      sovereignFQDN={sovereignFQDN}
      headerLeft={headerLeft}
      headerRight={headerSlotRight}
    >
      {children}
    </ConsoleFrameChrome>
  )
}
