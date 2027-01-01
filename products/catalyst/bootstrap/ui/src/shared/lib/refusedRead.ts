/**
 * refusedRead — the words a page shows when it could not read a list.
 *
 * A page that prints the error of its read shows an address, a status and a
 * raw body, and a page that shows its empty state instead claims something
 * the server never said. A read throws a ReadError, which keeps the status,
 * and the page shows unreadableText.
 */

/** ReadError — a read the server answered with a status other than 2xx. */
export class ReadError extends Error {
  readonly status: number

  constructor(status: number, message: string) {
    super(message)
    this.name = 'ReadError'
    this.status = status
  }
}

/** isRefused — the server knows the caller, and the role may not read this. */
export function isRefused(error: unknown): boolean {
  return error instanceof ReadError && error.status === 403
}

/** unreadableText — one sentence for the reader. `what` follows "the". */
export function unreadableText(error: unknown, what: string): string {
  if (isRefused(error)) return `Your role may not see the ${what}.`
  if (!(error instanceof ReadError)) return `The ${what} could not be read.`
  if (error.status === 401) return `You are signed out. Sign in again to see the ${what}.`
  return `The ${what} could not be read: the server answered ${error.status}.`
}
