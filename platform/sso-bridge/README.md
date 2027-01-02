# bp-sso-bridge — Catalyst SSO framework

**What:** Auto-provisions a Keycloak OIDC Client for every Catalyst
Blueprint that opts in via `sso.enabled: true`, distributes the client
secret through OpenBao + External Secrets Operator, and grants the
`sovereign-admin` the application's `admin` role.

**Role in Catalyst:** Mandatory infra. Implements the App-level SSO
contract from [`docs/SECURITY.md`](../../docs/SECURITY.md) §6.3.

**Canonical reference:** [`docs/SECURITY.md`](../../docs/SECURITY.md) §6,
[`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md).

## Contract for an app author

A Blueprint opts in with a single value:

```yaml
sso:
  enabled: true
```

That's it. bp-sso-bridge owns:

- Reconciling the Keycloak `Client` CR in the Sovereign realm,
  derived from the HelmRelease name:
  - `clientId = <HR name with optional 'bp-' prefix stripped>`
  - `redirectURIs = [https://<clientId>.<sovereignFqdn>/...]` — broad
    set covering OAuth2, OIDC, Gitea, Grafana, Harbor, etc.
- Default OIDC scopes: `openid profile email groups org`
- ProtocolMappers for username, email, groups, org
- Storing the OAuth client secret at OpenBao `secret/sso/<clientId>`
- Emitting an `ExternalSecret` named `<clientId>-sso-oidc-credentials`
  in the app's namespace; bp-external-secrets writes a regular K8s
  Secret with keys `client_id`, `client_secret`, `issuer_url`,
  `authorize_url`, `token_url`, `userinfo_url`, `end_session_url`
- Granting the `sovereign-admin` the application's `admin` role —
  the admin email is sourced from the per-Sovereign `sovereign-fqdn`
  ConfigMap key `orgEmail` (set by catalyst-api Phase-1 watcher from
  `deployment.request.OrgEmail`)

## How an app consumes it

The app's chart references the rendered Secret by name:

```yaml
gitea:
  oauth2:
    enabled: true
    credentialsSecret: gitea-sso-oidc-credentials   # the ExternalSecret target
```

Each app chart owns its own translation from Secret keys to its OIDC
config block — see `platform/gitea/chart/values.yaml` and
`platform/harbor/chart/values.yaml` for canonical patterns.

## Reconcile loop

Single-replica Deployment in the `sso-bridge` namespace. 60s tick.
On each tick:

1. Mint a Keycloak admin token via `client_credentials` grant against the
   catalyst-api-server SA client (mirrored from `keycloak` ns via
   emberstack/reflector).
2. Authenticate to OpenBao via Kubernetes-SA-token auth.
3. `kubectl get hr -A -o json` → filter `.spec.values.sso.enabled == true`.
   Only a HelmRelease that lies in `appRegistration.releaseNamespaces` gets a client.
4. For each app:
   - upsert Keycloak Client (POST new / PUT existing)
   - PUT `secret/sso/<clientId>` in OpenBao with full URL bundle
   - apply ExternalSecret CR in the HR's namespace
   - grant the `sovereign-admin` the client's `admin` role (best-effort —
     deferred if the sovereign-admin user not yet provisioned in the realm)
5. Sweep `bp-sso-bridge.openova.io/managed=true` ExternalSecrets whose
   `client-id` label is no longer in the managed set; delete those.

## Which namespace may register a client in which realm

A chart registers a sign-in client with a ConfigMap labelled
`sso.openova.io/app-registration=<client-id>` (`data.realm`, `data.client.json`).
The ConfigMap is a request; the bridge decides:

| Namespace of the ConfigMap | Realm it may register in |
|---|---|
| of an Organization (label `openova.io/organization`) | the Organization's own realm; in the platform's realm (`keycloak.realm`) only its workspace client `agenity-<slug>` |
| of an internal Organization | also its other clients in the platform's realm, except the client ids of the platform and of other Organizations (`agenity-<slug>`, `<slug>-broker`) |
| on `appRegistration.platformNamespaces` (a closed list, `values.schema.json`) | the platform's realm |
| any other | none |

- Whether an Organization is internal is `spec.kind` of the Organization. In a
  region whose API server does not serve `orgs.openova.io` (it runs no control
  plane) it is the label `openova.io/organization-kind` of the namespace, which
  the organization-controller renders and Flux applies in every region. The
  admission policy `organization-namespace-label` of bp-openbao refuses the
  label to every identity but Flux's kustomize-controller.
- Keycloak's administration realm and its built-in clients are never a target.
- Realm and client id are lower-case DNS labels.
- A client that an Organization registers in the platform's realm is a plain
  browser login: https redirect addresses with a fixed host, no direct, implicit
  or service-account grant, only the audience mapper of the client itself.
- A client that an Organization registers in its own realm is a plain browser
  login too. `data.client.json` may carry only the following; anything else is
  refused:

  | Setting | Allowed |
  |---|---|
  | `clientId`, `name`, `description`, `enabled`, `publicClient`, `standardFlowEnabled` | as the application needs |
  | `protocol` | `openid-connect` |
  | `directAccessGrantsEnabled`, `implicitFlowEnabled`, `serviceAccountsEnabled`, `fullScopeAllowed` | `false` |
  | `redirectUris` | exact https addresses: a fixed host, no `*`, no `#` |
  | `webOrigins` | exact https origins (below) |
  | `defaultClientScopes`, `optionalClientScopes` | the scopes that every realm has: `acr`, `address`, `basic`, `email`, `groups`, `microprofile-jwt`, `offline_access`, `openid`, `org`, `organization`, `phone`, `profile`, `roles`, `web-origins` |
  | `protocolMappers` | `oidc-audience-mapper` alone; the audience is the client itself (`included.client.audience`) or the name of another application (`included.custom.audience`, a DNS label), never a client of Keycloak or of the platform |
  | `attributes` | `access.token.lifespan` (seconds; above 900 it becomes 900), `access.token.signed.response.alg` (RS, PS or ES), `pkce.code.challenge.method` (`S256`), `post.logout.redirect.uris` (`+` or exact https addresses), `backchannel.logout.url` (`http://<service>.<namespace>.svc.cluster.local[:port]/<path>`, a Service of the Organization's own namespace) |

  The bridge does not compare a redirect host with the Organization's host names:
  an application may have a domain of its own, and the sign-in of a browser
  extension returns to an address of the browser's maker.
- In that realm the bridge states every other grant as closed (direct, implicit,
  service account, authorization services, device, CIBA, token exchange) on every
  tick, so that one set in Keycloak does not stay.
- A client that exists gets, on every tick, the settings a new one would get:
  its default client scopes, and so the claims of its tokens, are those of
  `data.client.json` (a scope added in Keycloak by hand goes, but `basic`; a
  registration without `defaultClientScopes` leaves them). No token lives longer
  than 900 seconds, whatever the registration asks for.
- Keycloak tells an application of a sign-out at an address inside the cluster
  only (`backchannel.logout.url`): a public address is refused, and one that an
  older client still holds is removed. An application without such an address
  learns of a sign-out when it renews its token, at the latest when that ends.
- Every client of a registration, in any realm, has a narrow scope: the bridge
  writes `fullScopeAllowed: false` when it creates, adopts and updates the client,
  on every tick. `data.client.json` may leave the field out or state it as
  `false`; any other value is refused. A token of the client then holds what its
  client scopes and mappers give (`groups`, `email`, `profile`, its audience) and
  no role of the realm or of another client, also with the client scope `roles`.
  An application decides by `groups`. One that needs a realm role in the token
  needs that role in the client's scope mappings, which the bridge neither
  writes nor removes.
- A client belongs to the namespace that registered it. The bridge records it on
  the client as the attribute `bp-sso-bridge.owner-namespace` and refuses every
  other namespace. A client without the attribute (registered before the
  attribute existed) is adopted by the namespace that the table allows.
- The attribute `bp-sso-bridge.public-page` names a page of an application that a
  visitor opens without an account; the sign-in page then leads back to it. Only
  the platform's own registrations carry it (the first is Harbor, in the realm of
  `platform/keycloak`): the bridge removes it from what a namespace submits.
- One such client is not adopted as it is: a client of an Organization, in the
  platform's realm or in its own, that holds more than the rules above allow
  (another grant, authorization services, a mapper of another kind, in the
  platform's realm also one for another audience). The
  bridge removes it once and creates it anew from the registration. Its client
  secret changes: the bridge writes the new one to OpenBao in the same tick, and
  the application signs in again once it has read it.
- The origins of a client (`webOrigins`), in any realm, are exact: each entry is
  `https://<host>` or `https://<host>:<port>`, without a path and without a
  trailing slash. `+` (Keycloak: the origins of all redirect addresses) and `*`
  (every origin) are refused, and so is every address of a browser extension's own
  scheme (`chrome-extension://...`), in `webOrigins` and in `redirectUris`.
- A client without a secret (`publicClient: true`), in any realm, must state all
  of this, or it is refused: `standardFlowEnabled: true`; `implicitFlowEnabled`,
  `directAccessGrantsEnabled` and `serviceAccountsEnabled` `false`; the attribute
  `pkce.code.challenge.method: S256`; at least one entry in `redirectUris`, each
  an https address with a fixed host and no wildcard; `webOrigins` (it may be
  empty). `post.logout.redirect.uris` is absent, `+` or exact https addresses.
  Other grants, attributes and fields than the ones of a browser login are
  refused, and the bridge closes the device, CIBA and token-exchange grants on
  the client at every tick.
- A browser extension registers as a client without a secret. Its sign-in does not
  need the extension's own origin: `webOrigins` holds https origins or is empty.
  The redirect address of the browser's own web-auth flow is an https address,
  `https://<extension id>.chromiumapp.org/<path>`, and is accepted in
  `redirectUris` as any other, letter for letter.
- The OpenBao path `sso/<realm>/<client-id>` of a client without a secret holds
  `client_id`, `public_client` (`"true"`), `issuer_url`, `realm` and the four
  endpoint addresses. It has no `client_secret`, `session_secret`,
  `cookie_secret` or `crypto_secret`; an `externalSecret.json` that asks for one
  of these is refused. A workload that reads the path finds no such field, so it
  must not ask for one.
- When its owner changes `publicClient` in the registration, in either direction,
  the bridge updates the client in place: its id and what a sovereign-admin added
  to it stay. Keycloak removes the secret of a client that becomes public and
  generates a new one for a client that becomes confidential; the bridge writes
  the path in OpenBao in the same tick. An absent `publicClient` means `false`.
- `externalSecret.json` may name only the ConfigMap's own namespace.
- A refusal writes nothing to Keycloak or OpenBao. It is a line `REFUSED` in the
  bridge's log and a Warning Event `AppRegistrationRefused` on the ConfigMap
  or the HelmRelease (`kubectl describe configmap <name>`, `kubectl describe
  helmrelease <name>`).
- To move a client to another namespace, a sovereign-admin removes the attribute
  `bp-sso-bridge.owner-namespace` from the client in Keycloak after the old
  ConfigMap is gone.

One more request goes through the same decision, with its own closed list of
namespaces, and never from the namespace of an Organization:

- A HelmRelease with `values.sso` gets the client `<release name without bp->` in
  the platform's realm only when the HelmRelease itself lies in
  `appRegistration.releaseNamespaces`. Its `targetNamespace` does not count. The
  client ids of these releases are reserved: no Organization registers them.

The realm of an Organization is not made here: the organization-controller makes,
corrects and removes it (ADR-0069). This bridge registers applications in it with
the client `application-registrar` of that realm. Its secret lies in OpenBao at
`sso-bridge/sa/sso-bridge-reconciler/realm-registrar-<realm>/e1`, readable by this
service account alone, and no registration takes that client id. Until it is there, a registration waits for the next tick
and the log says why. The bridge holds no administrator's password.

## Dependencies (Flux ordering)

- `bp-keycloak` (Sovereign realm + catalyst-api-server SA Client)
- `bp-openbao` (KV v2 store at `secret/`)
- `bp-external-secrets-stores` (ClusterSecretStore `vault-region1`)

## Issue trail

- G91.1 #2652 — framework (this chart)
- G91.gitea #2653 — bp-gitea opt-in
- G91.harbor #2654 — bp-harbor opt-in
- G91.openbao #2655 — bp-openbao opt-in (queued)
- G91.grafana #2656 — bp-grafana opt-in (queued)

Refs: SECURITY.md §6.3 (App-level SSO contract); ARCHITECTURE.md
naming conventions; `platform/keycloak/chart/templates/configmap-sovereign-realm.yaml`
(catalyst-api-server SA Client + reflector chain).
