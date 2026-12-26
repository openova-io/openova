# ADR-0045 — A child Sovereign with its own mail server sends its sign-in codes through its parent

Status: Accepted
Date: 2026-12-26

This record adds to [ADR-0044](0044-notification-service-of-a-parent-sovereign.md) and replaces one line of it: the mail mode a create takes when nobody chooses one. The service, its request, its templates and its trust stay as ADR-0044 decides them.

## Context

- The owner of a new Sovereign must get his sign-in code by mail from the first minute, with no step by a person. A new Sovereign with its own mail server sends from a domain no mailbox provider knows yet, and the code does not arrive.
- ADR-0044 answers with `MAIL_MODE=parent`: the child runs its own notification service, which forwards to the parent, and it runs no mail server. The bootstrap kit does not install that service on a child yet. A child created in that mode today has neither a mail server nor a service that forwards, so nobody could sign in.
- The API of a Sovereign can already call a notification service itself. With an address and a token file it sends a code for a mailbox outside its own mail server there, and a code for a mailbox on that server stays there.

## Decision

1. **The default stays `local`.** A create without a mail mode takes `relay` when it names a relay and else `local`, also where the parent offers its service. `"mailMode": "parent"` stays a choice and works as before.
2. **The child's API is the caller.** In the mode `local`, with the parent's address in the variables document (`ORIGIN_PARENT_NOTIFY_URL`) and no service offered by the Sovereign itself, the chart gives catalyst-api that address and a token file. Everything else that sends mail keeps the own mail server.
3. **The token** is a projected service-account token of ten minutes for the audience `<address>/callers/<deployment id>`. The kubelet renews it. No secret is made, stored or handed over.
4. **The parent registers the account that calls.** A caller has one subject. The parent's API registers a child in the mode `local` for the account of its catalyst-api, and a child in the mode `parent` or `relay` for the account of its notification service. It registers when a region of the child reports its cluster and again at its own start, as ADR-0044 says.
5. **An API that is a caller registers nobody.** A Sovereign has either its parent's address with a token, or the address of its own service. One that offers a service itself (`NOTIFY_OFFER_DOMAIN`) keeps the second.
6. **The network** lets the pods of catalyst-api, and no others, reach the parent's host by its exact name on 443.
7. **Each region gets the same address**, so the API of the second region sends in the same way after a failover.

**Why `local` stays the default:** `parent` may become the default only when the kit installs the notification service on a child and a fresh Sovereign has shown a sign-in through it. Until then `local` keeps a second way: a mailbox on the Sovereign's own mail server gets its code without the parent.

**Patterns.** A trust boundary with workload identity federation: the parent holds the child's public keys, the child holds nothing of the parent. Delivery is at least once with the `Idempotency-Key` of ADR-0044. Graceful degradation: when the parent does not answer, the sign-in page says that the code could not be sent and the person asks again; the own mail server is not tried for that code, because a code that is sent and never arrives looks like a success.

## Consequences

- A create on a parent that offers its service needs no step by a person for the owner's first code.
- The parent sees the mailbox and the code of a sign-in on the child for the life of the request, as ADR-0044 accepts for the mode `parent`. A Sovereign that must not have this is created with no offer, or later empties `ORIGIN_PARENT_NOTIFY_URL`.
- A Sovereign without the address, or one that chose another mode, renders as before.
- The parent must run its service and register callers before the child asks for its first code. A child it could not register is refused, and the parent tries again.
