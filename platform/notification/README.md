# bp-notification

The notification service of a Sovereign: it takes the platform's own notices, today the console's sign-in code, and the notices of the products of its Organizations, and gets them to the person by mail.

**Role in Catalyst.** Platform service of the control plane, installed by the bootstrap kit in the primary region, never from the catalogue. The decision is [ADR-0044](../../docs/adr/0044-notification-service-of-a-parent-sovereign.md); the program is [`core/services/notification`](../../core/services/notification) (command `/notices`); how it is built is in [DESIGN.md](DESIGN.md); where it stands in the model is [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md).

## Why a Sovereign may need its parent

Many clouds close port 25 outwards. A Sovereign there cannot deliver mail itself, and the owner never gets the code that opens the console. Such a Sovereign (the child) hands the notice over HTTPS to the notification service of the Sovereign that created it (the parent), which sends it from its own mail domain.

| Mode | Set by | Where a notice goes |
|---|---|---|
| `own` | `mailMode` `local`, `relay` or `none` | the Sovereign's own mail server, submission port 587; only while `offer.domain` is set |
| `parent` | `mailMode: parent` | `POST /v1/notices` at `parent.url`, port 443, with a service-account token issued for this one caller |

The console uses this service only in the mode `parent`. With `relay` it keeps its direct way to the mail server, and with `local` too, unless a parent offers its service.

**`local` below a parent that offers its service** is what a create gives without a choice ([ADR-0045](../../docs/adr/0045-sign-in-codes-of-a-child-with-its-own-mail-server.md)). The new Sovereign keeps its own mail server. Its variables carry the parent's address (`ORIGIN_PARENT_NOTIFY_URL`), and catalyst-api itself sends the sign-in codes for mailboxes outside that server to it, with a token of the audience `<address>/callers/<deployment id>`. The parent's catalyst-api registers the child for the account of that API; a child in the mode `parent` is registered for the account of its notification service.

## Configuration

| Value | Meaning |
|---|---|
| `mailMode` | `local` (default), `relay`, `none` or `parent` |
| `onlyWhenUsed` | `false` (default): the release installs the service. `true`, as kit slot 13g sets it: only with `offer.domain` or in the mode `parent`; elsewhere the release holds nothing |
| `offer.domain` | parent only: the mail domain it sends its children's notices from, for example `notify.example.org`; empty = it serves no child |
| `offer.publicRoute` | the HTTPRoute `notification.<sovereign-fqdn>`; renders only with `offer.domain` |
| `parent.url`, `parent.callerId` | child only: the parent's address, `https://<host>`, and the name under which the parent registered this Sovereign |
| `parent.tokenExpirationSeconds` | life of the token shown to the parent, 600 |
| `mail.*` | host, port, namespace and Pod labels of the mail server. An empty `mail.namespace` = a relay outside the cluster, admitted by its host name |
| `mail.envelopeSender` | `notice` (default): each mail leaves as `<notice id>@<offer.domain>`, so that a bounce names its notice and the notice says `waiting`, `delivered` or `failed` afterwards (the mail server hands its delivery reports to port 2525); the mail server must let the login send as every address of that domain. `sender`: each mail leaves as the sender address itself, for a mail server that lets a login send only as its own address; a later bounce then goes to that mailbox and is not attributed to its notice, which stays `sent`. Not for the platform's own mail server with its domain for notices, which has no such mailbox (`DESIGN.md`, Risks) |
| `api.namespace` | the namespace of this Sovereign's catalyst-api, `catalyst-system`: the network policy admits the API from there |
| `adminSubjects` | the identities that may register callers; the default is the account of catalyst-api in `api.namespace` |
| `parentDomains` | the parent domains of the Sovereign, `[{name: <apex>, role: <primary\|org-pool>}]`: pass the kit's `PARENT_DOMAINS_YAML`. No product may send from one of them, from the Sovereign's own name or from `offer.domain`, nor from a name above or below. With `offer.domain` and an empty list the render stops |
| `poolDomains` | the kit's `ORG_POOL_DOMAINS`, domains by commas: pool domains that the Sovereign serves, reserved like the parent domains |
| `senderDomains.reserved` | more domains that no product may send from |
| `vaultKeys.current`, `vaultKeys.ids` | the key that seals now, and every key that may still open a value |
| `cnpg.*` | the chart's own CloudNativePG cluster |
| `networkPolicy.enabled` | must stay `true`: the service carries sign-in codes |

No credential is a value. The vault keys, the database login and the mail login are files that the Secrets Store driver mounts from OpenBao; the chart renders no Secret object.

## The way to a child that signs in through its parent

Each step is proven before the next one starts. The parent comes before the child, and the registration of the child's keys comes before the child's mode: in the other order every sign-in at the child answers 502. No step needs the child's console.

| # | Where | Step | Proof | Way back |
|---|---|---|---|---|
| 1 | release | The release holds the image with `/notices` and the charts of this service, the mail server, the platform and the network policies | the release is published and signed | none needed |
| 2 | parent | Upgrade; `MAIL_MODE` stays as it is | `/readyz` answers 200 at two replicas, the parent's own sign-in works | the former release |
| 3 | parent | `NOTIFY_OFFER_DOMAIN=notify.<parent domain>`, with `parentDomains` filled: the mail server makes the domain, its two DKIM keys and the send-only user; the platform writes MX, SPF, DKIM, DMARC and A. PTR and A must agree; where the provider has no API for the PTR record, it is set by hand | every record answers from an outside resolver | empty the value, remove the records |
| 4 | parent | One test mail to a mailbox outside. Port 25 outwards must be open at the parent; else its mail server sends through its relay | it arrived; SPF, DKIM and DMARC say pass | as step 3 |
| 5 | parent | The public route is on | from outside: `POST /v1/notices` without a token answers 401, `/v1/callers/x` answers 404 | `offer.publicRoute: false` |
| 6 | parent | Register the child: `POST /api/v1/deployments/{id}/notification-caller` | the registration names one key set per region of the child | `DELETE /v1/callers/{id}` from inside |
| 7 | child | Upgrade; `MAIL_MODE` stays `local` | `/readyz` answers 200 | the former release |
| 8 | child | In its Git desired state, never by hand on the cluster: `ORIGIN_PARENT_NOTIFY_URL=https://notification.<parent FQDN>` and `MAIL_MODE=parent` | `/readyz` says `"path":"open"` | `MAIL_MODE=local` |
| 9 | child | The owner asks for a sign-in code | the code is in the inbox; the notice is `sent` at the child and at the parent; the sealed values are gone in both databases | as step 8 |

`MAIL_MODE=parent` takes the child's own mail server away in step 8. **Its volume claim must stay until step 9 is proven**, or the way back in step 8 starts with an empty mail store.

**A parent whose catalyst-api is applied from the literal manifest** (`products/catalyst/chart/templates/api-deployment-kustomize.yaml`, namespace `catalyst`) has no kit variables. It installs this chart with `api.namespace: catalyst` and keeps in its Git desired state the ConfigMap `notification-offer` in the namespace of the API, with both keys: `url`, the service's address inside the cluster, for example `http://notification.notification.svc.cluster.local:8080`, and `publicURL`, `https://<host>` without port or path, the address its children call. The token of the API is part of the manifest. Without the ConfigMap nothing is offered; with `publicURL` alone the children would be sent to a service that does not know them.

## A product's own notices

A product of an Organization sends its own notices with its own service account; no key is handed out. The Organization is the one whose namespace holds the service account, and a request that names another one is refused.

1. Give the Pod a projected service-account token with the audience `notification` and send it as the bearer token to `notification.notification.svc.cluster.local:8080`. The Pod and its service account live in the namespace of the Organization on the host cluster. A Pod inside the Organization's vCluster holds a token of the virtual API server, which this service cannot check.
2. `PUT /v1/caller` with `{"displayName":"Acme Shop"}`: the name its recipients read as the sender. Until then it is the name of the Organization's namespace.
3. `PUT /v1/notice-types/welcome` registers the type `welcome`: its text for each language and the schema of its values. The same definition again changes nothing, so a product registers at each start.

   ```json
   {"defaultLanguage": "en",
    "values": {"name": {"type": "string", "pattern": "[A-Za-z]+"}},
    "texts": {"en": {"subject": "Welcome to {{caller}}", "text": "Hello {{name}}, your account is ready."}}}
   ```

4. `POST /v1/notices` with an `Idempotency-Key` sends it: `{"notice":"welcome","to":{"mail":"owner@example.org"},"language":"en","values":{"name":"Ann"}}`. A type that this service account did not register is answered 422 `unknown-notice`.

`GET /v1/notice-types` lists the types of the caller and `GET /v1/quota` what is left for it. Each caller has a limit of its own; above it the answer is 429 `quota-exceeded` with `Retry-After`. Without a sender domain of its own (next section) the mail leaves from the environment's own sender address. The requests, the kinds of value and every limit are in [`notification-v1.openapi.yaml`](../../docs/contracts/notification-v1.openapi.yaml).

## A product's own sender domain

A product may send its own notices from a domain of its Organization. Take a name that serves this one purpose, such as `mail.<company domain>`: it needs a DMARC record of its own, and nothing else depends on it.

1. `PUT /v1/sender-domain` with `{"domain":"mail.example.com"}`. The answer names the records to publish, each with its purpose, type, name, value and state:

   | Record | Name | Value |
   |---|---|---|
   | TXT, `dkim` | `notice-<id>._domainkey.mail.example.com` | the public key made for this registration |
   | TXT, `dmarc` | `_dmarc.mail.example.com` | `v=DMARC1; p=reject; adkim=s`; a record that is there with another policy counts too |

   The key is longer than 255 characters. A DNS console that refuses it wants it in several quoted strings of one record.
2. Publish them. The service reads DNS by itself, each minute in the first hour, and at `GET /v1/sender-domain` when the last reading is 30 seconds old.
3. `state` is `verified`: from the next notice on the mail leaves from the same mailbox name at this domain, signed with its key. Until then, and whenever the domain is not `verified`, it leaves from the environment's own sender.

| `state` | Meaning |
|---|---|
| `pending` | a record is `missing`, `different` from the one asked for (also: there are two of them), or `unread` because DNS gave no answer |
| `verified` | the domain is in use |
| `taken` | another product sends from it; with `"reserved": true` it is one of the environment's own, or lies above or below one |
| `unusable` | the service cannot open the private key; ask for the next key, or when one waits already remove the domain and name it again |

- The records stay published. They are read again each hour; when one is gone, the notices leave from the environment's sender again. That is an answer of the DNS; while it gives none (no reply, a server that fails or refuses) the domain stays in use for 24 hours after the records were last read, and not longer. No notice is lost in either case, and the domain is in use again once the records are read.
- A domain may become one of the environment's own after a product has proven it, for example because a sovereign-admin adds it, or the domain above it, as a parent domain. From the moment the service holds the longer list it signs nothing more with that domain: the notices leave from the environment's sender, the state is `taken` with `"reserved": true`, and a next key is refused. Nothing is deleted; the product names another domain, or gives this one back.
- Another domain replaces the former one and starts again with a new key. The same domain again changes nothing. `DELETE /v1/sender-domain` gives it back.
- The domain belongs to the service account itself, not to its name. A service account that is deleted and made again names the domain again and publishes the new key; an Organization that takes the name of a deleted one gets nothing of its domain.
- No SPF record is needed: the envelope sender, where a bounce goes, stays the environment's own, and DMARC passes by the signature.
- A Sovereign in the mode `parent` sends no notices of products, so a domain has no use there.
- The mail server must take a mail from its login whose `From` header names another domain than the envelope.

### Change the key

1. `PUT /v1/sender-domain/next-key`, without a body. `nextKey.record` in the answer is the record to publish; it has a name of its own, so the record in use stays as it is. Asked again while that key waits, the answer is 409 `key-change-waits` with the time it was asked for; `GET /v1/sender-domain` shows its record.
2. Publish it beside the others. The mails go on with the key in use. When the service has read the new record for 10 minutes it signs with the new key; `GET /v1/sender-domain` then shows that key in `records` and no `nextKey` any more. The private half of the old key is deleted.
3. Leave the old record until `oldKey.keepUntil`, 7 days later: a mail that is still on its way was signed with it. Then remove it.

A new record that is never published, or is wrong, changes nothing. After a second change within the 7 days `oldKey` names the later of the two old records only; the first stays its 7 days too.

## Operation

- **Health.** `/healthz` says that the process lives. `/readyz` answers 200 while the service's own database answers; its field `path` says whether a notice can leave (`open` or `closed`). A closed path does not take the Pods out of service: notices are kept and sent once it opens, as long as they are valid.
- **Function test.** `helm test` waits for `/readyz` and, in the mode `parent`, for `"path":"open"`. It sends no mail.
- **Scaling.** Two replicas; the worker takes notices with row locks, so more replicas share the work. The database has one instance.
- **Regions.** One installation in the primary region. The console of the other region calls the same Service name over the cluster mesh; the stub is `services.notification` of [bp-catalyst-edge-routes](../catalyst-edge-routes).
- **Backup.** A notice lives 15 minutes at most and its content is deleted once it is sent, so nothing in the database must be restored for service. What a restore would bring back is the register of callers (step 6 writes it again), the notice types of the products (each product registers them again at its start), the sender domains and the record of past notices. A sender domain that is lost with the database is named again by its product and gets a new key, so its DKIM record is published anew; meanwhile the notices leave from the environment's sender.
- **A deleted Organization.** Its notices, notice types, caller names, sender domains with their private keys, and counters go when the organization-controller's event of the deletion arrives, also when it arrives again or late, or when NATS was away for the whole removal. The sender domains go first and need the database only. While NATS or Valkey does not answer the rest waits and is repeated for up to 14 days; the log says so with the Organization's name.
- **New vault key.** Add `notification-vault-<id>` to `generatedSecrets` and the id to `vaultKeys.ids`; when it is mounted set `vaultKeys.current`; remove the old id after two hours: by then no notice needs it and the hourly check has sealed the key of each sender domain with the new one.

## Tests

`chart/tests/render.sh` (objects, policies and route of each mode, every refusal) and `chart/tests/function-test-render.sh`.
