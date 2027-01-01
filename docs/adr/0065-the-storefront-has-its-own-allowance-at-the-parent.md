# ADR-0065 — The storefront's sign-in codes have an allowance of their own at the parent

Status: Accepted
Date: 2026-12-28

This record adds to [ADR-0056](0056-storefront-sign-in-codes-through-the-parent.md) and replaces the last sentence of its consequences, "The per-caller limit of the parent now covers the codes of the console and of the storefront together."

## Context

- The parent limits the notices of each caller, and a Sovereign is one caller. Many customers at the storefront could use that limit up, and then nobody could sign in at the console.
- A second identity for the storefront was refused in ADR-0056, and the reasons still hold.

## Decision

1. `POST /v1/notices` takes an optional header `Notice-Allowance`. The value `storefront` counts the notice against a limit of its own, as large as the common one, for the same caller.
2. **The set of values is closed** and stands in the service. A name the service does not know counts against the common limit, so a caller cannot make limits up.
3. catalyst-api sends the header for the codes that the storefront's sign-in service hands to it, and for no other.
4. The limit per recipient does not change: one address gets no more codes than before.

**Not chosen:** a field in the body, because a parent of an older version refuses a body with a field it does not know; a second type of notice, because the mail is the same.

**Patterns.** Bulkhead: two uses of one caller, each with a limit of its own. Tolerant reader: an older parent ignores the header.

## Consequences

- A Sovereign may send up to twice as many sign-in codes as before, half of them for the storefront.
- With a parent of an older version the two uses share one limit, as before.
- A parent that itself hands the notice on to its own parent does not pass the header on.
