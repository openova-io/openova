# bp-notification: design

The decision is [ADR-0044](../../docs/adr/0044-notification-service-of-a-parent-sovereign.md).
This page holds what the chart and its operator need to know about the reasons; the
[README](README.md) holds the way of one message, the configuration and the operation.

## Bounded context

The service owns one thing: a notice (a sign-in code, or a product's own) from the moment a caller hands it
over until it is sent, failed or expired. It owns its database, its keys and its delivery state.
It does not own users, sessions or the decision that a code is needed, and no other service reads
its tables. In a Sovereign it is the only way from the console to a mailbox once the console is
switched to it; until then the console uses it only in mode `parent`.

## Patterns

| Question | Decision | Reason |
|---|---|---|
| Delivery | At least once: a transactional outbox in the service's own PostgreSQL, a dispatcher with a lease, and an idempotent receiver at the parent (the caller's id plus the notice's key) | A process may die between the send and the note of the send. A second mail with the same code does no harm, a lost code locks a user out |
| Coupling | Asynchronous for the caller: `POST /v1/notices` answers after the write, the state is read by id | The mail server's answer time must not hold the sign-in page |
| A deleted Organization, an erased person | The service's part of a saga by choreography: a durable consumer for each event, at least once; each step and its counters in one transaction; the time of the event is the limit of what goes | A step cut in the middle ends the same when the event comes again, and an old event cannot touch a newer Organization of the same name |
| Two Sovereigns | The child calls the parent over HTTPS with a token of its own issuer; the parent verifies it against the key set registered for exactly that child | No shared secret between two Sovereigns, and one child cannot speak for another |
| Inside one Sovereign | Projected service-account tokens with the audience `notification`, checked by TokenReview | No static token exists |
| A product's notice type | An immutable version per definition; a notice keeps the version it was taken with | A product changes its text while notices wait; none may leave with values of one version and the text of another |
| A product's sender domain | Proof of control by a key in DNS: each registration has a key pair of its own, and the domain counts only while its public key and a DMARC record are read there. The mail adapter asks a port for the sender of a caller | Only who controls the DNS of a domain can publish the key; a request names no sender, so it cannot name a wrong one. The key that proves the domain is the key that signs |
| The next key of a sender domain | Expand and contract: the new key waits beside the one in use, under a record name of its own, and takes its place in one statement once its record was read for 10 minutes | No moment without a published key that signs. A domain with two keys in use would need a choice at each mail |
| DNS that gives no answer | The last good answer holds for 24 hours, counted from the last reading of both records; then the state of a missing record | A failed lookup says nothing about the owner. Without an end, a domain that changed hands behind a dead name server would stay in use |
| Without a verified domain | Graceful degradation: the notice leaves from the environment's own sender | A missing record must not hold a notice back |
| Many products | A caller is one service account, with its own types, name and limit (bulkhead) | One product can neither send as another nor use up its limit |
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
- The registered notice types of a caller stay until the product removes them. A replaced or
  removed version goes with the next registration of its Organization, an hour later at the
  earliest and when no notice needs it any more. The name of a caller without a type goes when
  another caller needs the room. Neither holds a recipient or a value.
- The private key of a sender domain is sealed with the vault key and bound to its registration. It
  goes when the product names another domain or removes it, when its next key takes over, or when its
  caller goes. A key that waits for its record is never replaced by another next key, also when one
  replica cannot open it yet. A caller with a sender domain keeps its place.
- A registration and a notice hold the identity (UID) of the service account behind the name. It is
  read from the token after the TokenReview accepted that token, so the API server vouches for it.
  A registration without an identity belongs to nobody and signs nothing; naming the domain again
  replaces it, with a new key to prove.
- When an Organization is deleted (`catalyst.tenant.deleted`), the notices, types, names and sender
  domains of its callers and their counters go with it. The sender domains go first, in a transaction
  that touches no other store, so they go while Valkey is away. The controller sends the event twice, as
  the removal begins and once the Organization's namespace is gone: what a product registered in
  between goes with the second. Both wait in the controller's outbox while the bus is away. Only the
  event of the organization-controller counts: the tenant service sends the same type for an order,
  which can have the name of an Organization that is not its own. Only what is older than the deletion goes,
  so an Organization that takes the name later keeps what it sends and registers itself. A sender domain
  is as old as its registration: neither naming the same domain again nor a next key makes it younger,
  so the later Organization proves the domain itself, with a key of its own. The two times compared are this
  service's (the row) and the organization-controller's (the deletion); no request carries either.
- When a person is erased (`catalyst.erasure.requested.v1`), every notice to the address goes, with
  its hash, and the service answers what it removed. The request carries digests, never the
  address: it finds a person to whom a notice of the last 7 days went. Older notices alone hold
  only a keyed hash, which the digest cannot name, and go after 90 days. A notice to a telephone
  number alone goes when the number stands beside the address in another notice of these 7 days,
  or when the request names it.
- A notice to somebody else can name the erased person in its values. Where the values hold the
  address, or a number or a name the request names, they are deleted and the notice stays. A notice
  that is not sent yet keeps them, since it cannot leave without; the answer says how many and until
  when. The values of a credential are sealed and are not searched: they go when it is sent, after
  15 minutes at the latest. The answer names the
  copies a parent Sovereign still holds; passing the erasure on to the parent is not built yet.
- An event that has not left yet outlives its notice. It names ids and states, no person.

## Surface and fences

| Threat | Fence |
|---|---|
| Someone else asks for a mail (spoofing) | TokenReview inside, the registered key set between Sovereigns; the audience is checked in both |
| A child floods the parent | A limit for each caller and each recipient in Valkey |
| A product floods people, or takes the room of the others | The same limits for each service account; at most 20 callers for each Organization, 50 types for each caller and 4,000 versions of types for each Organization |
| A type takes the memory of the service with its patterns | The length of a pattern says little about its size, so a definition is limited by what its patterns compile to, before anything is compiled; a list of types holds no compiled pattern, a notice compiles one at a time |
| A product sends as another one | Types and quota belong to the service account that the TokenReview names; the Organization is its namespace, and a request that names one is refused. A name of the platform's own catalogue cannot be registered. The visible name is free text and not unique: the last line of the mail names the Organization |
| A product sends from the domain of another product | The domain is looked up by the caller that the TokenReview names. A second product gets a key and a record name of its own, so the records of the first prove nothing for it. The identity of the service account is compared too, so a later Organization of the same name can neither read, remove nor sign with the domain of the former one, also before the deletion is told; one product at a time can hold a domain (unique index), also when both can publish there |
| A product sends as the environment | The Sovereign's name, the mail domain, every parent domain and `senderDomains.reserved` are refused with every name above and below them, at the registration, at each check and at each mail. Names that only the cluster answers for are refused too. A notice of the platform's own catalogue never takes a product's domain |
| A domain changes hands | The records are read again each hour, an answer without them ends the use at once, silence of the DNS after 24 hours |
| A product keeps the service busy with keys and DNS questions | One new key in 10 seconds for each Organization and replica, one check in 30 seconds for each domain, one domain for each caller |
| A product's value carries a link of an attacker | The text is the registered one; a value fits its schema, a string holds no `://`, and a link is https to a host that the type names. A mail program may turn a bare host name into a link, so a product keeps its patterns narrow |
| Any Pod of the cluster calls the service | Port 8080 is open to the console and to namespaces with an Organization's tier label only |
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

## What a notice says after the mail server took it

`sent` with the delivery `accepted` means: the mail server took the mail, and no more is known. The
mail leaves as `<notice id>@<offer.domain>` and asks for delivery reports (RFC 3461). The service
greets the mail server a second time after the login, because the platform's mail server offers the
reports only to a session that is logged in. The mail server hands every report it writes about the
mail to port 2525 of this service, and also one that a later server sends back, where its own port
25 is open to that server. The notice moves:

| Report (RFC 3464) | The notice |
|---|---|
| `delayed` | `sent`, delivery `waiting` |
| `delivered` | `delivered`: the next mail server took the mail. That is the recipient's server where the mail server delivers directly, and the relay where it sends through one; that the mail lies in the mailbox is not proven |
| `relayed`, `expanded` | no change: the next server sends no report about the end |
| `failed` | `failed` with a reason; the last word, also after `delivered`, because the mail server says `delivered` when the next server took the mail |

- A report is handed in at least once and applied once: the same report twice changes nothing. A
  report that cannot be stored now is answered 451, and the mail server keeps it.
- The port takes mail with an empty sender to a notice of this service only and never sends one, so
  it cannot be used as a relay and answers no bounce with a bounce.
- A child reads the state of its own notice through the connection it opens to its parent, when it
  is asked for it. The parent opens none, and nobody polls. While the parent is away, that answer
  takes up to 5 seconds and gives the state known so far.

## Risks that are kept

- A Pod inside an Organization's vCluster cannot be a caller: its token comes from the virtual API
  server, which the TokenReview of the host does not accept. Such a product needs a service account in
  the Organization's namespace on the host.
- A service account that is deleted keeps its place among the 20 callers of its Organization as long
  as it has a registered type. A caller that removed its types gives its place away after an hour.
- A delivery report carries no proof of who wrote it. Who knows the id of a notice can write a
  report about it and so make its state wrong; the ids are random, and the state sends nothing and
  opens nothing.
- A sender domain is trusted as far as the DNS answer is: the service asks the name servers of its
  cluster and does not check DNSSEC itself. After the owner took a record away the domain can stay in
  use for an hour and the life of the record in the DNS caches.
- A zone in which the Sovereign serves names for an Organization and that is no parent domain must
  stand in `senderDomains.reserved`: the chart cannot know it.
- The deletion of an Organization takes effect here when its event arrives; until then a sender
  domain stays with its service account, and the types and the visible name with the caller's name.
- The database keeps a deleted row on disk until it is vacuumed, and its archive and backups for
  their retention. What they hold of a sender domain is the sealed key, never the open one.
- The mail server may add a signature of the envelope's domain; that of the product's domain is the
  one DMARC counts.
- The parent sees the code of its child's user while it sends it. It is sealed at rest, and the
  child chose this parent.
- A parent whose own cloud closes port 25, or whose address has no reverse name, needs a relay
  (`mailMode: relay`); the chart cannot detect either.
- With `mail.envelopeSender: sender` every mail leaves with the sender's own address in the
  envelope, because some mail servers let a login send only as that address. A bounce that comes
  later then goes to that mailbox and names no notice: the notice stays `sent` with the delivery
  `accepted`, and no delivery report turns it into `failed`. The same holds for a relay outside the
  cluster (`mail.namespace` empty), which does not reach the port for the reports. With the
  platform's own mail server and its domain for notices the mode `sender` has no mailbox to return
  to: that server sends mail for the domain to the port for the reports, which this mode does not
  open, and gives a bounce up after 3 days. Keep `notice` there. A refusal while
  the mail is handed over is recorded in both modes. Addresses per notice need a sender domain of
  the service's own at such a server.
- Logs are JSON on standard output. Metrics and traces over OTLP come with the story of ADR-0044
  that adds the service's objectives; until then the state is read from `/readyz` and the logs.
