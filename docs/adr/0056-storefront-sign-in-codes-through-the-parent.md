# ADR-0056 — The storefront's sign-in codes leave the way the console's do

Status: Accepted
Date: 2026-12-27

This record adds to [ADR-0045](0045-sign-in-codes-of-a-child-with-its-own-mail-server.md) and replaces one sentence of its decision 2, "Everything else that sends mail keeps the own mail server.", for one kind of mail: the storefront's sign-in code.

## Context

- A customer signs in at the storefront with a code by mail. The sign-in service `auth` knew only SMTP, so the code left from the Sovereign's own mail server, whose domain receivers do not trust yet. It composed that mail and dialled the mail server itself, a second sender of the same kind of mail with a mail login of its own. The code of the console already leaves through the parent (ADR-0045).
- The parent knows one subject per caller, the account of catalyst-api, and the network lets only the pods of catalyst-api reach it.

## Decision

1. **auth hands the code to its own Sovereign's catalyst-api**, `POST /api/v1/internal/sign-in-codes`, with a projected ServiceAccount token made for the audience `sign-in-codes` alone. catalyst-api checks the token with a TokenReview for that audience and admits no account but that of auth. The path is called inside the cluster only, so every public route closes it with a rule that has no backend.
2. **catalyst-api sends the code with its one sender**, by the rule it uses for the console's codes: as a notice through the notification service where this Sovereign is a caller of one, else as its own mail over the Sovereign's mail server (a mailbox on that server, and an installation without a notification service). That mail checks the server's certificate before it sends the login, and has a Message-ID and a declared encoding. auth has no composer and no mail account.
3. **No second try after a refusal.** catalyst-api waits for the real outcome of the send, up to half a minute. When the notification service refuses, does not answer, or leaves the outcome unknown, the storefront says that the code could not be sent; a code is never reported sent that may not have left. If the mail arrives after all, its code is valid until it lapses or a newer one replaces it. An address the service refuses, or that is no mail address, is told to the customer as such. No second way is tried for that code (ADR-0045). Only the answer that the code was sent counts as sent; a catalyst-api without the route is an error.
4. **The chart wires it on every installation**, whatever the mail mode: the address, the token and the rule of the network policy. auth gets no mail login, in its environment or as a file.
5. **Everything else** that sends mail, the order and payment mails of the storefront included, keeps the own mail server.

**Not chosen:** a second subject per caller at the parent. It needs a change of the parent's table, contract and registrar, a second way out of the Sovereign, and a parent of the new version before any child gains from it.

**Patterns.** Ambassador at a trust boundary: one workload holds the one identity and the one way out to the parent. One sender for one kind of mail, and least privilege: the workload the internet reaches first holds no mail login. At most once: no second send after an unknown outcome. Synchronous request, because the person waits for the answer. Workload identity by TokenReview, no static token.

## Consequences

- An existing parent serves it without a change; it sees the calls of the storefront as calls of the same caller.
- The storefront's code needs catalyst-api on every installation. While catalyst-api is down, a customer is told that the code could not be sent and asks again.
- The per-caller limit of the parent now covers the codes of the console and of the storefront together.
