/**
 * Drawer — the record a row of the posture hub opens (CMP-052). It is shown
 * while the address carries open=; closing it clears the key.
 */
import type { ReactNode } from 'react'

export function Drawer({ title, onClose, children }: { title: string; onClose: () => void; children: ReactNode }) {
  return (
    <aside
      data-testid="posture-drawer"
      aria-label={title}
      className="fixed right-0 top-0 z-40 h-full w-[32rem] max-w-full overflow-y-auto border-l border-[var(--color-border)] bg-[var(--color-bg-2)] p-4 shadow-xl"
    >
      <div className="mb-3 flex items-start justify-between gap-2">
        <h3 className="text-sm font-semibold text-[var(--color-text-strong)]">{title}</h3>
        <button type="button" data-testid="posture-drawer-close" onClick={onClose} className="text-xs text-[var(--color-text-dim)]">
          Close
        </button>
      </div>
      {children}
    </aside>
  )
}
