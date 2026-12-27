/**
 * consoleFrameContext — how a page inside the signed-in console talks to
 * the frame its layout route already mounted.
 *
 * SovereignConsoleLayout mounts ONE ConsoleFrame around every signed-in
 * console route. A page that uses PortalShell finds this context and only
 * fills the frame's header slots; a page that does not still sits inside
 * the frame. Outside the layout the context is null and PortalShell draws
 * the frame itself.
 */

import { createContext } from 'react'

/** What the page on screen knows better than the layout does. */
export interface ConsoleFramePageScope {
  deploymentId: string
  sovereignFQDN?: string | null
}

export interface ConsoleFrameContextValue {
  /** Header-left DOM node (title and left slot); null before the first commit. */
  leftSlot: HTMLElement | null
  /** Header-right DOM node, before the readiness chip; null before the first commit. */
  rightSlot: HTMLElement | null
  /** Stable setter: the page reports its scope, null when it unmounts. */
  setPageScope: (scope: ConsoleFramePageScope | null) => void
}

export const ConsoleFrameContext = createContext<ConsoleFrameContextValue | null>(null)
