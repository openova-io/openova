import { type HTMLAttributes } from 'react'
import { cva, type VariantProps } from 'class-variance-authority'
import { cn } from '@/shared/lib/utils'

const badgeVariants = cva(
  'inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-xs font-medium ring-1 ring-inset',
  {
    variants: {
      variant: {
        default: 'bg-[var(--color-surface-2)] text-[var(--color-text-secondary)] ring-[var(--color-surface-border)]',
        brand: 'bg-[var(--color-brand-500)]/15 text-[var(--color-brand-300)] ring-[var(--color-brand-500)]/30',
        success: 'bg-[var(--color-success)]/10 text-[var(--color-success)] ring-[var(--color-success)]/25',
        warning: 'bg-[var(--color-warning)]/10 text-[var(--color-warning)] ring-[var(--color-warning)]/25',
        error: 'bg-[var(--color-error)]/10 text-[var(--color-error)] ring-[var(--color-error)]/25',
        info: 'bg-[var(--color-info)]/10 text-[var(--color-info)] ring-[var(--color-info)]/25',
        outline: 'bg-transparent text-[oklch(70%_0.01_250)] ring-[var(--color-surface-border)]',
      },
    },
    defaultVariants: { variant: 'default' },
  }
)

interface BadgeProps
  extends HTMLAttributes<HTMLSpanElement>,
    VariantProps<typeof badgeVariants> {}

function Badge({ className, variant, ...props }: BadgeProps) {
  return <span className={cn(badgeVariants({ variant }), className)} {...props} />
}

export { Badge, badgeVariants }
export type { BadgeProps }
