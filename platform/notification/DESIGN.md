# bp-notification: design

The decision is [ADR-0044](../../docs/adr/0044-notification-service-of-a-parent-sovereign.md).
This page holds what the chart and its operator need to know about the reasons; the
[README](README.md) holds the way of one message, the configuration and the operation.

## Bounded context

The service owns one thing: a notice (a sign-in code today) from the moment a caller hands it
over until it is sent, failed or expired. It owns its database, its keys and its delivery state.
It does not own users, sessions or the decision that a code is needed, and no other service reads
its tables. In a Sovereign it is the only way from the console to a mailbox once the console is
switched to it; until then the console uses it only in mode `parent`.

## Patterns

| Question | Decision | Reason |
|---|---|---|
| Delivery | At least once: a transactional outbox in the service's own PostgreSQL, a dispatcher with a lease, and an idempotent receiver at the parent (the caller's id plus the notice's key) | A process may die between the send and the note of the send. A second mail with the same code does no harm, a lost code locks a user out |
| Coupling | Asynchronous for the caller: `POST /v1/notices` answers after the write, the state is read by id | The mail server's answer time must not hold the sign-in page |
| Two Sovereigns | The child calls the parent over HTTPS with a token of its own issuer; the parent verifies it against the key set registered for exactly that child | No shared secret between two Sovereigns, and one child cannot speak for another |
| Inside one Sovereign | Projected service-account tokens with the audience `notification`, checked by TokenReview | No static token exists |
| CAP | Consistency before availability: without its database the service takes no notice and `/readyz` is red | A notice taken into memory only could be lost silently |
| Ordering | None across notices | Each code is valid by itself until it expires |

Rejected: a synchronous relay without a store (a restart of the parent loses a code and nobody
knows), and opening the parent's mail server to the children (a mail login in every child, no
limit for each child, and an open relay after one mistake).

## What is kept, and for how long

- The content of a notice is sealed with a key of the service before it is written, and is
  deleted when the notice is sent. A notice that is not sent expires after 15 minutes at most.
- The vault keys and the key that hides a recipient's address are born in OpenBao by the chart's
  birth Job and reach the Pod as files in memory. The mail login is written to OpenBao by the
  mail server's release and is mounted as one file, its password only.
- No Kubernetes Secret object is created by this chart. A code never stands in a log line, an
  error, an event, a subject or a metric.

## Surface and fences

| Threat | Fence |
|---|---|
| Someone else asks for a mail (spoofing) | TokenReview inside, the registered key set between Sovereigns; the audience is checked in both |
| A child floods the parent | A limit for each caller and each recipient in Valkey |
| The admin routes are reached from outside | The public route carries three method and path pairs: `POST /v1/notices`, `GET /v1/notices/…` and `PUT /v1/caller/keys`. `/v1/callers` and the probes are not published |
| A code is read in transit or at rest | TLS between the Sovereigns; sealed content; a database that only this service reaches |
| The Pod is misused as a way out | The CiliumNetworkPolicy names each peer: the database, Valkey, NATS, DNS, the API server and exactly one way for the mail (own mail server, relay, or parent). `networkPolicy.enabled: false` fails the render |

## Shape of the release

- One image holds two commands: `/notification`, the present consumer of the storefront's events
  and still the image's entry point, and `/notices`, which this chart starts. They become one when
  the storefront moves to the service (a later story of ADR-0044).
- One database instance by default. While its machine is replaced no notice is taken and
  sign-in by mail waits. `cnpg.cluster.instances` raises it.
- The service runs in the primary region only. In a second region the edge route reaches it through
  a Service without endpoints of its own, which Cilium's cluster mesh fills.
- The Namespace is an object of this chart and is kept when the release is removed, because the
  database and its volume live in it.
- `mailMode` decides the way of the mail: `local` and `relay` are the service's mode `own`,
  `parent` is its mode `parent`, `none` closes the path. `/readyz` names the path as open or closed
  and depends on the database only, so a missing mail login never takes the service down.

## Risks that are kept

- The parent sees the code of its child's user while it sends it. It is sealed at rest, and the
  child chose this parent.
- A parent whose own cloud closes port 25, or whose address has no reverse name, needs a relay
  (`mailMode: relay`); the chart cannot detect either.
- With `mail.envelopeSender: sender` every mail leaves with the sender's own address in the
  envelope, because some mail servers let a login send only as that address. A bounce that comes
  later then goes to that mailbox and names no notice: the notice stays `sent`, and the delivery
  reports of ADR-0044 will not be able to turn it into `failed` or to stop sending to that
  address. A refusal while the mail is handed over is recorded in both modes. Addresses per notice
  need a sender domain of the service's own at such a server.
- Logs are JSON on standard output. Metrics and traces over OTLP come with the story of ADR-0044
  that adds the service's objectives; until then the state is read from `/readyz` and the logs.
