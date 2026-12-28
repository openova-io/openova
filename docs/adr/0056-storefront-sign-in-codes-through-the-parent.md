# ADR-0056 — The storefront's sign-in codes leave through the parent as the console's do

Status: Accepted
Date: 2026-12-27

This record adds to [ADR-0045](0045-sign-in-codes-of-a-child-with-its-own-mail-server.md) and replaces one sentence of its decision 2, "Everything else that sends mail keeps the own mail server.", for one kind of mail: the storefront's sign-in code.

## Context

- A customer signs in at the storefront with a code by mail. The sign-in service `auth` knew only SMTP, so the code left from the Sovereign's own mail server, whose domain receivers do not trust yet. The code of the console already leaves through the parent (ADR-0045).
- The parent knows one subject per caller, the account of catalyst-api, and the network lets only the pods of catalyst-api reach it.

## Decision

1. **auth hands the code to its own Sovereign's catalyst-api**, `POST /api/v1/internal/sign-in-codes`, with a projected ServiceAccount token made for the audience `sign-in-codes` alone. catalyst-api checks the token with a TokenReview for that audience and admits no account but that of auth. The path is called inside the cluster only, so every public route closes it with a rule that has no backend.
2. **catalyst-api decides who carries the code** by the rule it uses for the console's codes. A mailbox on the Sovereign's own mail server stays there: the answer says so and auth sends by SMTP, as before.
3. **No second try after a refusal.** catalyst-api waits for the real outcome of the send, up to half a minute. When the notification service refuses, does not answer, or leaves the outcome unknown, the storefront says that the code could not be sent; a code is never reported sent that may not have left. If the mail arrives after all, its code is valid until it lapses or a newer one replaces it. An address the service refuses, or that is no mail address, is told to the customer as such. The own mail server is not tried for that code (ADR-0045). A catalyst-api that does not know the route yet counts as "the own mail server carries it".
4. **The chart wires it only where a parent carries the codes**: the parent's address with the mode `local`, or the mode `parent`. The address, the token and the rule of the network policy appear together. Everywhere else auth renders as before.
5. **Everything else** that sends mail, the order and payment mails of the storefront included, keeps the own mail server.

**Not chosen:** a second subject per caller at the parent. It needs a change of the parent's table, contract and registrar, a second way out of the Sovereign, and a parent of the new version before any child gains from it.

**Patterns.** Ambassador at a trust boundary: one workload holds the one identity and the one way out to the parent. Synchronous request, because the person waits for the answer. Workload identity by TokenReview, no static token.

## Consequences

- An existing parent serves it without a change; it sees the calls of the storefront as calls of the same caller.
- Where it is wired, the storefront's code needs catalyst-api. While catalyst-api is down, a customer is told that the code could not be sent and asks again.
- The per-caller limit of the parent now covers the codes of the console and of the storefront together.
