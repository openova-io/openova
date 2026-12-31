/**
 * PayBackAction — a sovereign-admin pays an order back whose launch failed for
 * good. The reason is asked first, because it is kept in the record.
 */
import { useState, type FormEvent } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { payBackOrder } from '@/lib/bss.api'

const MAX_REASON = 500

const BUTTON =
  'rounded border border-[var(--color-border)] px-2 py-0.5 text-xs text-[var(--color-text)] hover:border-[var(--color-accent)] disabled:opacity-50'

export function PayBackAction({ orderId }: { orderId: string }) {
  const [open, setOpen] = useState(false)
  const [reason, setReason] = useState('')
  const queryClient = useQueryClient()
  const payBack = useMutation({
    mutationFn: () => payBackOrder(orderId, reason.trim()),
    onSuccess: () => setOpen(false),
    // Also after a refusal: the Organization may run by now.
    onSettled: () => queryClient.invalidateQueries({ queryKey: ['bss-orders'] }),
  })

  if (!open) {
    return (
      <button
        type="button"
        className={`${BUTTON} ml-2`}
        data-testid={`bss-orders-pay-back-${orderId}`}
        onClick={() => setOpen(true)}
      >
        Pay back
      </button>
    )
  }

  const submit = (e: FormEvent) => {
    e.preventDefault()
    payBack.mutate()
  }
  return (
    <form className="mt-2 flex max-w-md flex-col gap-2" onSubmit={submit}>
      <p className="text-xs text-[var(--color-text-dim)]">
        The Organization of this order is closed for good, the whole payment goes back to the
        customer&apos;s credit and a voucher used with the order gets its credit back. An
        Organization that runs is kept, and nothing is paid back.
      </p>
      <input
        autoFocus
        required
        maxLength={MAX_REASON}
        value={reason}
        onChange={(e) => setReason(e.target.value)}
        placeholder="Reason, kept in the record"
        aria-label="Reason for the pay-back"
        data-testid={`bss-orders-pay-back-reason-${orderId}`}
        className="rounded border border-[var(--color-border)] bg-[var(--color-surface)] px-2 py-1 text-xs text-[var(--color-text)]"
      />
      {payBack.isError ? (
        <p role="alert" className="text-xs text-[var(--color-error)]">
          {payBack.error.message}
        </p>
      ) : null}
      <span className="flex gap-2">
        <button
          type="submit"
          className={BUTTON}
          disabled={payBack.isPending || !reason.trim()}
          data-testid={`bss-orders-pay-back-confirm-${orderId}`}
        >
          {payBack.isPending ? 'Paying back…' : 'Pay the order back'}
        </button>
        <button type="button" className={BUTTON} disabled={payBack.isPending} onClick={() => setOpen(false)}>
          Cancel
        </button>
      </span>
    </form>
  )
}
