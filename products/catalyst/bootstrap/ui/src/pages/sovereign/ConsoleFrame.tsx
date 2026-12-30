/**
 * ConsoleFrame — the console's sidebar, header and <main>, in one place.
 *
 *   • ConsoleFrame       — mounted once by SovereignConsoleLayout around
 *                          every signed-in console route, so a page cannot
 *                          forget the menu or the sign-out control.
 *   • ConsoleFrameChrome — the markup alone; PortalShell draws it for the
 *                          routes outside that layout (`/provision/...`).
 */

import { useMemo, useState } from 'react'
import type { ReactNode, Ref } from 'react'
import { Sidebar } from './Sidebar'
import { SovereignSidebar } from './SovereignSidebar'
import { ThemeToggle } from '@/components/ThemeToggle'
import { NotificationBell } from '@/shared/ui/notifications'
import { ProfileMenu } from '@/widgets/auth/ProfileMenu'
import { DETECTED_MODE } from '@/shared/lib/detectMode'
import { useConsoleScope } from '@/shared/lib/useConsoleScope'
import { useResolvedDeploymentId } from '@/shared/lib/useResolvedDeploymentId'
import { ReadinessChip, OperationBanner } from '@/components/ReadinessChip'
import { ConsoleFrameContext } from './consoleFrameContext'
import type { ConsoleFramePageScope } from './consoleFrameContext'

interface ConsoleFrameChromeProps {
  deploymentId: string
  sovereignFQDN?: string | null
  headerLeft?: ReactNode
  headerRight?: ReactNode
  headerLeftRef?: Ref<HTMLDivElement>
  children: ReactNode
}

export function ConsoleFrameChrome({
  deploymentId,
  sovereignFQDN,
  headerLeft,
  headerRight,
  headerLeftRef,
  children,
}: ConsoleFrameChromeProps) {
  // SovereignSidebar uses the sovereign-mode URLs (/dashboard, /apps, ...);
  // Sidebar carries the mother-side /provision/$id/* URLs.
  const isSovereign = DETECTED_MODE.mode === 'sovereign'
  // The state of the installation is a sovereign-admin's: the server refuses
  // the read to a member of an Organization. So a console asks for it only
  // once it knows that the session is not an Organization's.
  const { orgScoped, loading: scopeLoading } = useConsoleScope()
  const readinessId = isSovereign && (scopeLoading || orgScoped) ? '' : deploymentId
  return (
    <div
      className="flex min-h-screen bg-[var(--color-bg)] text-[var(--color-text)]"
      data-testid="sov-portal-shell"
    >
      {isSovereign ? (
        <SovereignSidebar sovereignFQDN={sovereignFQDN ?? ''} />
      ) : (
        <Sidebar deploymentId={deploymentId} sovereignFQDN={sovereignFQDN} />
      )}
      <div className="ml-56 flex flex-1 flex-col">
        <header
          data-testid="portal-header"
          className="sticky top-0 z-40 flex h-14 items-center gap-3 border-b border-[var(--color-border)] bg-[var(--color-bg-2)]/90 px-4 backdrop-blur"
        >
          <div
            ref={headerLeftRef}
            data-testid="portal-header-left"
            className="flex min-w-0 flex-1 items-center gap-3"
          >
            {headerLeft}
          </div>
          <div
            data-testid="portal-header-right"
            className="flex shrink-0 items-center gap-3"
          >
            {headerRight}
            {/* #3925 surface D — the readiness chip shows on every page of a
                sovereign-admin once a deploymentId is resolved. */}
            {readinessId ? <ReadinessChip deploymentId={readinessId} /> : null}
            <NotificationBell />
            <ThemeToggle />
            {/* #750 — the signed-in person's identity and sign-out. */}
            <ProfileMenu />
          </div>
        </header>
        {/* #3925 surface D — operation-in-progress banner; renders null
            except in the `operation` phase. */}
        {readinessId ? <OperationBanner deploymentId={readinessId} /> : null}
        <main className="flex-1 p-8">{children}</main>
      </div>
    </div>
  )
}

export function ConsoleFrame({ children }: { children: ReactNode }) {
  const { deploymentId: resolvedId } = useResolvedDeploymentId()
  const [leftSlot, setLeftSlot] = useState<HTMLElement | null>(null)
  const [rightSlot, setRightSlot] = useState<HTMLElement | null>(null)
  const [pageScope, setPageScope] = useState<ConsoleFramePageScope | null>(null)

  const context = useMemo(
    () => ({ leftSlot, rightSlot, setPageScope }),
    [leftSlot, rightSlot],
  )

  return (
    <ConsoleFrameContext.Provider value={context}>
      <ConsoleFrameChrome
        deploymentId={pageScope?.deploymentId || resolvedId || ''}
        sovereignFQDN={pageScope?.sovereignFQDN}
        headerLeftRef={setLeftSlot}
        headerRight={<div ref={setRightSlot} className="contents" />}
      >
        {children}
      </ConsoleFrameChrome>
    </ConsoleFrameContext.Provider>
  )
}
