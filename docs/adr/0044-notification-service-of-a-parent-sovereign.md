# ADR-0044 — The notification service a Sovereign offers to its children

Status: Accepted
Date: 2026-12-25

Written for the founder's design of 25 December 2026. A new Sovereign must be able to send its first sign-in code on day 1, on every cloud. This record says how: one notification service with one request shape, which every Sovereign runs, and which a parent Sovereign also offers to the Sovereigns it created. It decides the service, the trust between child and parent, the message templates, the DNS records and what happens at the hand-over. It contains no code; the code stories stand under "Shipped via".

## Context

- **The problem.** A new Sovereign runs its own mail server (`MAIL_MODE=local`) and sends sign-in codes directly on port 25 from an address nobody knows. On a cloud that closes port 25 nothing leaves. Where the port is open, the new domain has no MX, SPF, DKIM or reverse name: `platform/stalwart-sovereign/chart/templates/dns-records-configmap.yaml` only lists the records in a ConfigMap. The owner cannot sign in.
- **Six places send mail today**, each with its own SMTP code or settings:

  | # | Place | What it sends |
  |---|---|---|
  | 1 | `products/catalyst/bootstrap/api/internal/signinmail/message.go` (`Send`) | the sign-in code of the console |
  | 2 | `core/services/auth/handlers/handlers.go` | the sign-in code and link of the storefront |
  | 3 | `core/services/notification/handlers/smtp.go` | welcome, provisioning, payment, invitation and voucher notices |
  | 4 | `products/chargeback/internal/mail/mail.go` | the notices of billing |
  | 5 | `platform/keycloak/chart/templates/configmap-sovereign-realm.yaml` (`smtpServer`) | Keycloak's own mails, Sovereign realm |
  | 6 | `platform/keycloak/chart/templates/configmap-tenant-realm.yaml` (`smtpServer`) | Keycloak's own mails, Organization realm |

  A seventh place sends a test message: the independence proof, `core/cmd/sovereign-ops/internal/proof/proof.go` (`mail`).
- **A notification service exists** (place 3): an internal route `POST /notification/send` and consumers of domain events. It speaks only SMTP and has no delivery state, quota or meter.
- **A relay mode exists** (`MAIL_MODE=relay`, `core/controllers/pkg/mailsettings`): SMTP with a stored login. Offered by a parent, it would put a static password of the parent into every child, and it knows no notice, state, quota or meter.
- **Parent and child at create.** The child's bootstrap sends its kubeconfig to the parent once, with a single-use bearer (`internal/handler/kubeconfig.go`), so until the hand-over the parent can read the child's API server. The child is born with the parent's hand-over public key. In the other direction, child to parent, only static bearers exist today.
- **ADR-0017** says that the parent is never a running dependency of the child, that after the hand-over the parent holds nothing of the child and stays silent, and that the independence proof runs inside a deny-egress hold. This record states one bounded exception, in N9 and N10.

Patterns: one bounded context for notifications; ports and adapters; an anti-corruption layer at each provider; a transactional outbox; federated workload identity; choreography by events inside a Sovereign.

## Decision

### The service and its shape

| # | Decision |
|---|---|
| N1 | **One bounded context, one service, in every Sovereign.** The existing `notification` service grows into the Blueprint `bp-notification`. It alone owns notices, their state, the callers and their quotas, in its own PostgreSQL database on CNPG. No other service opens an SMTP connection or knows a provider. |
| N2 | **Callers always call the service of their own Sovereign.** That service sends either through its own channel adapters or through the adapter `parent`, which passes the same request to the parent's service. So a call site moves once, one workload holds the identity towards the parent, one egress rule (port 443) is opened, and a change of route is a change of configuration. |
| N3 | **The same API serves every kind of child.** A caller is a platform service, an Organization of this Sovereign, or a child Sovereign. They differ in how they prove who they are (N7) and in their quota, not in the request. A Sovereign that itself sends through its parent serves its own services and Organizations, but does not offer the service to other Sovereigns: who offers it answers for the sending domain. |
| N4 | **Synchronous intake, asynchronous delivery.** `POST /v1/notices` checks the request, writes the notice and its outbox row in one transaction and answers 202. A dispatcher delivers. A person who waits for a sign-in code needs an early answer, so a caller may send `Prefer: wait=10` (RFC 7240): the answer then carries the state reached within that many seconds, ten at most. |
| N5 | **At-least-once, with a key of the caller.** `Idempotency-Key` is required and holds for 24 hours per caller. The same key with the same request returns the first notice; with another request it returns 409. The hop to the parent uses the notice's id as its key. A crash between a provider's acceptance and our commit can send a message twice; a second copy of the same code does no harm, a lost one does. |
| N6 | **A channel is a port, a provider is an adapter.** The core depends on one Go interface: which kinds of recipient it takes, render, send, translate a report. Each adapter is an anti-corruption layer: provider names, codes and settings end there and become the states and reasons of this record. Mail comes first; SMS, WhatsApp and push are one adapter with its own message templates each. The channel port of `products/chargeback/internal/notify/channel.go` is the precedent and is replaced by this one. |

The sovereign-admin orders the channels per kind of recipient. The caller gives an address and never a channel. For push the adapter looks up the devices registered for that address, so the request does not change either.

### Who the caller is

**N7. A child proves itself with a token of its own cluster; no secret is issued.** This is workload identity federation, the "JWT authentication between clusters" of ADR-0018 S8.

1. *At create.* Once the child's kubeconfig has arrived, the parent reads the public signing keys of the child's API server (`/openid/v1/jwks`), for each region's cluster, and registers them with its notification service under the caller id, which is the deployment id. Only public keys are kept. Nothing is added to the bootstrap file.
2. *At each call.* The child's notification service presents a projected service-account token that lives ten minutes. Its audience is `<parent's notification URL>/callers/<caller id>`. The parent takes the caller id from the audience, checks the signature against the keys of that caller only, and requires the one subject `system:serviceaccount:<namespace>:notification`. The issuer name does not tell children apart, because clusters may share the default issuer name; the key set does. A key already registered for one caller is refused for another.
3. *Rotation.* The kubelet renews the token. When the cluster gets a new signing key, the child publishes the new key set with `PUT /v1/caller/keys`, authenticated by a token of a key that is still registered; old and new overlap until the last old token has expired. If the child has lost all registered keys, the parent's sovereign-admin registers the new set.
4. *Least privilege.* The registration permits sending notices to that caller's quota and reading that caller's own notices. It opens no other API of the parent. A foreign notice id answers 404.
5. *End.* The wipe of the child, the move to its own service (N9) or a sovereign-admin deletes the registration. It takes effect at the next call.
6. *A child that exists already.* A Sovereign created before its parent offered the service is registered the same way, without a new create: while the parent still holds the child's kubeconfig it reads the keys as in step 1; afterwards the parent's sovereign-admin registers the key set the child's sovereign-admin hands over (`PUT /v1/callers/{id}`). The child then changes to the mode `parent` by configuration.

Inside a Sovereign a caller is checked by TokenReview; an Organization is derived from the namespace of the service account, never from a field of the request.

### Request, answers and routes

```http
POST /v1/notices
Authorization: Bearer <projected service-account token>
Idempotency-Key: 01JFZ8Q2T6M4W9C3K7R5X1B0ND
Prefer: wait=10
```

```json
{
  "notice": "sign-in-code",
  "to": { "mail": "owner@example.org" },
  "language": "en",
  "values": { "code": "000000", "validMinutes": 10 },
  "expiresAt": "2026-12-25T09:10:00Z"
}
```

```json
{
  "id": "01JFZ8Q3A1V7H2N5P8S4D6E9GK",
  "state": "sent",
  "channel": "mail",
  "reason": "",
  "updatedAt": "2026-12-25T09:00:02Z"
}
```

| Field | Rule |
|---|---|
| `notice` | The name of a notice of the catalogue. Required. |
| `to` | `mail`, `phone` (E.164), or both. With both, the second is used when the first channel fails. At least one is required. |
| `language` | BCP 47. A language without a message template falls back to the notice's default language. |
| `values` | Exactly the values the notice declares, checked by its schema. There is no free text, subject, sender or HTML. |
| `expiresAt` | After this time the notice is never sent. Required for a notice marked `credential`. |

**States.** `queued`, `sent` (the provider or the recipient's server took it), `delivered` (a delivery report proves it), `failed` with a reason. Many mail servers give no delivery report, so for mail `sent` can be the last state; the service never reports `delivered` by assumption.

| Case | Answer |
|---|---|
| Unknown notice; missing or unknown value; malformed recipient | 422 `unknown-notice`, `invalid-values`, `invalid-recipient` |
| No channel for this kind of recipient | 422 `no-channel` |
| Quota exceeded | 429 `quota-exceeded` with `Retry-After` |
| Recipient refused by its server, or on the suppression list | state `failed`, reason `recipient-refused` or `recipient-suppressed` |
| Provider down | state `queued`; after `expiresAt` or the last attempt `failed`, reason `expired` or `channel-unavailable` |
| Same key, other request | 409 `idempotency-conflict` |
| Token missing or invalid; caller suspended | 401; 403 `caller-suspended` |

An error has the form `{"error": "<code>", "message": "<one sentence>"}` and never repeats a value or a recipient.

| Route (C9: to be registered) | Purpose | Write class |
|---|---|---|
| `POST /v1/notices` | send one notice | `database` |
| `GET /v1/notices/{id}` | the state of one notice | none |
| `GET /v1/deliveries` | the caller's state changes as server-sent events; `Last-Event-ID` resumes | none |
| `GET /v1/notice-types` | the catalogue: names, values, languages, channels | none |
| `GET /v1/quota` | limits and use of the caller | none |
| `PUT /v1/caller/keys` | the caller's new public keys | `database` |
| `POST /v1/recipient-erasures` | erase one recipient; a body, so that no address stands in a URL | `database` |
| `PUT /v1/callers/{id}`, `DELETE /v1/callers/{id}` | sovereign-admin: register a caller with its public keys, quota, suspend, remove | `database` |

`POST /notification/send` is removed with its last caller. The OpenAPI document of these routes is published in `docs/contracts/`.

**N8. The state comes back over a connection the child opened.** The child's service holds the stream `GET /v1/deliveries` to its parent, so nobody polls, the parent never opens a connection to a child, and "the parent stays silent" keeps its meaning. Inside each Sovereign the change is an event:

| Subject (C3: to be registered) | Producer, consumer | Payload |
|---|---|---|
| `catalyst.notification.accepted.v1` | notification, notification (its dispatcher) | notice id, caller id |
| `catalyst.notification.delivery_changed.v1` | notification, the calling services | notice id, caller id, notice name, channel, state, reason |
| `catalyst.usage.recorded.v1` (exists) | notification as a further producer, chargeback | caller, meter `notify.<channel>.messages`, quantity |

All go through the outbox to the one stream `CATALYST_ORG`, in the CloudEvents envelope, at least once, to durable consumers with explicit acknowledgement. The order is kept per notice id; a consumer ignores a state older than the one it has. No payload holds a recipient, a value or a text.

### The hand-over and independence

**N9. The parent's service is a start, not a foundation.** A new Sovereign starts in the mode `parent`. Before its independence chain begins, its sovereign-admin records one of two choices, with name and time, in the Sovereign's own Git root:

- **`own`**: its service sends through its own mail adapter, from a subdomain delegated to it (N12). The choice is accepted only after a test notice has arrived at an outside mailbox with SPF, DKIM and DMARC passing. The mode changes in the same commit as the three keys of ADR-0017 D5, before the hold; the parent then deletes the registration.
- **`parent`**: it stays on the parent's service. The choice is accepted only when the sovereign-admin has a way to sign in that needs no message: a passkey, or recovery codes kept by the owner. It can be changed to `own` at any later time.

Without a recorded choice the chain does not start and says which choice is missing. There is no silent default: `own` could lock the owner out, and `parent` would be a hidden dependency.

**N10. What the egress proof says.** The hold denies the parent as it does today.

| Choice | Result of the check `mail` | What else is proven inside the hold |
|---|---|---|
| `own` | `pass`: one notice is sent by the Sovereign's own service | nothing more |
| `parent` | `kept:parent-notification`, never `pass` | a sign-in without a message succeeds; the Sovereign's own service accepts a notice, holds it as `queued` and sends it after the hold |

With `parent` the Sovereign's status lists `parent-notification` as a kept dependency, and the parent's custody report lists the registration: public keys and a quota, no secret. The chain can complete, because Principle 11 is held where it counts: with the parent gone the Sovereign runs, its sovereign-admin signs in and nothing is lost but messages that wait. The one loss is stated openly: users who have only a code cannot sign in during an outage of the parent. No report calls such a Sovereign fully independent.

### Message templates and credentials

**N11. Notices are code of the Blueprint, not data of the caller.**

- A notice is a folder of the Blueprint: its name, the schema of its values, the mark `credential` where it applies, and one message template per channel and language. It ships in the signed image. A change of a value's meaning is a new notice name; values are only ever added as optional ones.
- The platform adds a notice by a pull request. A sovereign-admin can add notices of the own Sovereign through its Git root; they work with its own adapters only. A child cannot bring a text to its parent: the parent's domain signs only texts the parent has.
- Values are escaped per channel. A link value must point to a host registered for that caller. The display name is the child's registered name, not a field of the request.
- A child can be newer than its parent. It reads `GET /v1/notice-types` and reports a notice its parent does not know; `sign-in-code` is part of the first version and keeps its name and values.

**A sign-in code is a credential.** For a notice marked `credential`:

- its values are encrypted in the database with a key from OpenBao, mounted as a file, and are deleted as soon as the notice is `sent` or `failed`, at the latest at `expiresAt`, which may lie 15 minutes ahead at most;
- it is never logged at any level, never in an event, a trace, an error or an answer of the API;
- it stands in the body of the message and no longer in the subject line, because mail servers log subjects;
- without a working channel the send fails. The present fallback that writes the message to the log (`products/chargeback/internal/mail/mail.go`) is removed.

The parent sees the codes of its children in passing, as every mail provider does. That is a reason for `own`, and the choice page says so.

### Sending domain

**N12. One subdomain for notices, apart from the mail of people.** The sender is `no-reply@notify.<parent domain>` with the child's name as display name. The records:

| Record | Name | Value |
|---|---|---|
| MX | `notify.<parent domain>` | the mail server that receives delivery reports |
| TXT (SPF) | `notify.<parent domain>` | the sending addresses, `-all` |
| TXT (DKIM) | `<selector>._domainkey.notify.<parent domain>` | the public key of this subdomain only; two selectors, so that a key can be rotated |
| TXT (DMARC) | `_dmarc.notify.<parent domain>` | `p=reject`, strict alignment, a report address |
| A and PTR | the sending host | must agree. The reverse name is set at the cloud that owns the address |

- **Who creates them.** Where the Sovereign's own PowerDNS serves the domain, the notification controller writes the records with the client the platform already has. Otherwise the sovereign-admin delegates `notify.<domain>` once, by NS records at the present DNS provider, and the platform writes everything below it. The service is offered to children only when all records resolve from outside and a test message passed; the PTR is checked and, where no adapter can set it, shown to the sovereign-admin as one step.
- **How the mail leaves.** The mail adapter first uses the mail server the parent already has, through a send-only identity: it may send as `no-reply@notify.<parent domain>` and nothing else, has no mailbox and cannot read. Its login is the parent's own, from OpenBao as a mounted file; no child ever sees it. A mail provider with an HTTP API is a second adapter.
- **Delivery reports.** The envelope sender carries the notice id. A hard refusal sets `failed` and puts a keyed hash of the address on the suppression list.
- A bare new domain is not used as a sender. A Sovereign without an established domain has the choice `parent`, or its own relay.

### Quota, data and operation

| # | Decision |
|---|---|
| N13 | **Quota: a token bucket per caller and channel, in Valkey.** Sign-in notices have their own bucket, so that a burst of other notices cannot shut people out. A third bucket per recipient, keyed by a hash, stops the flooding of one address. Every caller has a limit from the first day, also while the service is free. When Valkey is down, each replica applies a small local bucket: the service stays up and the limit is approximate. |
| N14 | **Meter.** One usage event per notice that a channel accepted, per caller and channel, with a quantity and no price. Chargeback rates it, at zero at first. The event is written in the transaction that sets `sent`, so meter and state cannot differ; the bucket is never the meter. |
| N15 | **Data kept.** The recipient's address: 7 days after the last state, then a keyed hash. The notice without address: 90 days. Values: until the last state. The suppression list: hashes, 12 months. An erasure request removes address and hash at once and is passed on to the parent; to keep an address suppressed against its owner's wish is not a purpose of the list. Billing keeps quantities only. |
| N16 | **Consistency.** Notices, keys and callers are consistent before they are available (PostgreSQL with one writer; PC/EC): during a database failover the intake answers 503 and the caller repeats with the same key. Dispatchers claim rows with `SKIP LOCKED`, so replicas do not send one notice twice in normal running. |
| N17 | **Objective.** The intake answers 99.9 % of valid requests per month. 95 % of the sign-in notices are `sent` within 10 seconds and 99 % within 60. These are targets of this record, not measurements; the service publishes the metrics, and the error budget is shown per caller. |
| N18 | **Degraded path.** Retries with exponential backoff and jitter until `expiresAt`; a circuit breaker per adapter; the next channel when the request holds a second address; otherwise `queued`, visible in the console of the child and of the parent. The sign-in page states that the message is delayed and offers the passkey. A child does not switch by itself from its parent to its own unproven mail server. |

**Threats of the new surface (STRIDE):**

| Threat | Answer |
|---|---|
| Spoofing: one child speaks for another | the caller's own key set, an audience that names the caller, one permitted subject (N7) |
| Tampering: a child sends its own text, for example to deceive people, under the parent's name | no free text, checked values, links only to the caller's hosts, a fixed display name (N11) |
| Repudiation: "we never sent that" | notice id, caller, state changes and the usage event are kept (N14, N15) |
| Information disclosure: codes or addresses leak | nothing in logs or events, encryption, short retention, 404 for foreign ids (N11, N15) |
| Denial of service: one child uses up the parent, or damages its reputation | buckets per caller, notice class and recipient; the suppression list; suspension at a high rate of refusals (N13) |
| Elevation of privilege: the token opens more at the parent | its audience is valid for this API only; the service has no right in the parent's cluster beyond TokenReview and its own DNS records |

### What changes in the create of a Sovereign

**N19. A new value `parent` of `MAIL_MODE`, and it is the default when the parent offers the service.**

- The variables document (contract C5) gets the value `parent` and the key `ORIGIN_PARENT_NOTIFY_URL`. The value is valid only with that key, as the parent's model gateway is switched on only with its address. `local`, `relay` and `none` keep their meaning; `relay` stays for a sovereign-admin who brings an own relay.
- The create registers the child's keys (N7) before it reports the console as ready, and proves the path with one notice to the owner. A create with no proven way to send is refused at the start, in plain words, rather than ending in a console nobody can enter.
- A parent that does not offer the service cannot give `parent`; the create then needs a relay, or `local` on a cloud where port 25 is known to be open.
- In the mode `parent` the kit does not install the Sovereign's own mail server, as with `relay` today.
- An existing Sovereign that keeps its own mail server may be made a caller of its parent's service: its API then has the address of the service and a caller token file of its own, and hands its sign-in codes there in every mode, with no way back to SMTP. A code for a receiver in the domain of its own mail server stays with that server, which alone can deliver it. The chart values for that follow in their own change.
- The network policies of the notification service open port 443 to the parent; the policies for port 587 of the other services go when their call sites have moved.

**N20. Which call sites move.** Places 1 to 4 call the service of their own Sovereign. Place 1 keeps its behaviour through `Prefer: wait`: the state `failed` with `recipient-refused` is its answer 422, everything else that is not `sent` or `queued` is its 502 and rolls the code back. Places 5 and 6 are Keycloak, which speaks only SMTP: in the mode `parent` the realm has no mail server and Keycloak sends nothing. People sign in through the platform's own code, so Keycloak's mails are not on that path; an action that needs a message becomes a notice of the platform. The test message of the proof changes as in N10.

## Alternatives rejected

- **N1.** (a) A second, new service beside the existing one: two owners of one thing. (b) A library in each service: six copies of provider settings and no common state or quota.
- **N2.** Every service of the child calls the parent directly: six identities, six egress rules, and all call sites change again at the hand-over.
- **N4.** A purely synchronous send: a slow provider holds the caller's request, and a crash loses the notice.
- **N7.** (a) A static API key or SMTP password per child: a secret of the parent in every child, against ADR-0018 and `SOV-G06`. (b) A one-time enrolment token in the bootstrap file: one more secret in user data, though the parent can already read the public keys. (c) Mutual TLS: a second certificate authority between parent and child to run and rotate. (d) SPIRE: rejected by ADR-0018.
- **N8.** (a) A webhook to the child: the parent would call into a child that must not hear from it after the hand-over, and the child needs a public entry. (b) Polling: against the platform's rules. (c) One event bus across both Sovereigns: a coupling far wider than notices.
- **N9.** (a) Always `own` at the hand-over: locks out an owner on a cloud without port 25. (b) Always `parent`: breaks Principle 11. (c) Take `parent` as default and only note it: a dependency nobody chose.
- **N11.** Message templates sent by the caller: turns the parent's domain into an open mail relay.
- **N12.** (a) The parent's main domain as sender: one child's mistakes damage the mail of the parent's people. (b) The child's new domain: no reputation. (c) `p=none` for DMARC: others could send in the name of the subdomain.
- **N13.** The key-value store of JetStream for the buckets: no atomic refill in one step. Part VI.3 of the principles names it for the control plane's cache, so the use of Valkey is stated here as a decision.
- **N20.** (a) An SMTP entry in the notification service for Keycloak: free text would pass, against N11. (b) A Keycloak extension: new Java code, which the platform's language rule does not allow.

## Consequences

- An owner of a new Sovereign gets the first code on every cloud, from a domain with a reputation, without a password shared between parent and child.
- The parent carries the sending reputation for its children. It needs the suppression list and the power to suspend from the first day.
- The existing notification service gets a database, a cache and an outbox. It becomes necessary for sign-in, so it runs with two replicas and a disruption budget and starts before the console is reported ready.
- ADR-0017 gets a pointer to N9 and N10 when this record is accepted: its sentence that the parent is never a running dependency then has one named, chosen and revocable exception.
- A way to sign in without a message becomes a requirement. The realm already carries the passkey registration actions; people who sign in with a code are not led to them today.

**Not decided here:** the providers for SMS, WhatsApp and push; prices; the numbers of the default quotas; marketing mail, which this service does not carry; mailboxes for people; the page layout in the consoles.

## Shipped via

Nothing yet. The order of the code stories; each is usable by itself:

1. **Sign-in code through the service, inside one Sovereign.** The API, database, outbox, mail adapter over the existing mail settings, the notice `sign-in-code`, and call sites 1 and 2.
2. **The parent offers it.** Subdomain records, send-only identity, key registration at create, quota per caller, the adapter `parent`, `MAIL_MODE=parent` and the proof notice of the create. After this story an owner can sign in on a cloud without port 25.
3. **Delivery state to the caller.** Delivery reports, suppression list, the stream `GET /v1/deliveries`, the event and its view in the console.
4. **The choice at the hand-over.** Sign-in without a message, the recorded choice, the move to `own`, and the results of the egress proof.
5. **The other notices.** Call sites 3 and 4, Keycloak's realm settings, removal of `POST /notification/send` and of the old egress rules.
6. **Meter** to chargeback, with the quota page.
7. **One story per further channel**: SMS, WhatsApp, push.
