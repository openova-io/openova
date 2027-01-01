# ioGrid

A network of home machines whose owners share idle bandwidth and compute. This item is its control plane:
the website for providers and customers, the console of the administrators, and the API that machines,
phones and customers call. The machines run elsewhere and connect to it.

- **Role:** Application Blueprint. It is not part of the platform.
- **Model:** Application Blueprints, section 7 of [the architecture](../../docs/ARCHITECTURE.md), and section 3 of
  [the runbooks](../../docs/RUNBOOKS.md), which says how one is made.
- **State:** the twelve images are not built by the platform yet, so do not order it
  (`catalyst.openova.io/image-state: not-built` in [blueprint.yaml](blueprint.yaml)). The card is unlisted, but the
  platform does not refuse such an order: it never becomes ready, and its databases may be made all the same. What the images
  must be able to do before that line goes: [Needed from the images](#needed-from-the-images).

| Workload | Does | Runs |
|---|---|---|
| `web`, `admin` | the website and the console of the administrators | yes |
| `gateway-bff` | the public API; checks every caller | yes |
| `identity-svc` | accounts, workspaces, sign-in links, tokens | yes |
| `providers-svc` | machines, their pairing and state | yes |
| `workloads-svc` | jobs, and the stream to each machine | yes |
| `billing-svc` | API keys, metering, the record of what providers earned | yes |
| `vpn-svc`, `vpn-gateway` | VPN sessions between phones and machines | yes |
| `antiabuse-svc` | checks destinations | yes |
| `build-gateway` | iOS builds | [when switched on](#ios-builds) |
| `proxy-gateway` | the proxy for customers' connections | [when switched on](#the-proxy) |

## Before you order it: what a removal deletes

**Whoever removes ioGrid can delete all of its data, at once.** The console warns, names the databases of `bp-postgres-managed` that go, and
asks for the name of the Application; nothing stops the removal after that. Where the databases are decides it. The order chooses that for
each of them, and no later step moves the data from one place to the other. This item cannot bring a protection of its own: the platform
takes the databases away before it takes ioGrid away.

| When ioGrid is removed | with `bp-postgres-managed`, as in the order below | with `bp-postgres` |
|---|---|---|
| Its eight databases: accounts, API keys, credit, what providers earned, VPN | **are deleted with it.** The server goes too when nobody else has a database on it | stay. Each is an Application of its own |
| Copies of them | the backups that the cloud makes, for 7 days. Only whoever runs the Sovereign gets at them | none: an order names no place for them |
| The cache, and the event server with its record of the abuse checks | stay. Each is an Application of its own | the same |
| What it needs all the time | one server outside the cluster for all eight | eight servers in the cluster, each with 500m and 512Mi |

So with `bp-postgres-managed` ioGrid is removed only while nobody has used it, or after a dump of the eight databases. Only whoever runs the
Sovereign can take that dump, because the server answers nobody outside the network of the cluster, and the platform has no ready way for it yet.

## Order it

**First its two servers**, each for ioGrid alone and in the same namespace. The item brings neither. Order them and wait
until both are installed: the platform looks for them at the moment ioGrid is ordered, writes the two it finds into
`spec.dependsOn` of the new Application, and opens the way to these two alone. A server that comes later is left out without a
word, and the same order sent again does not bring it in. Only an ioGrid that is removed and ordered again gets it, and
[that deletes the databases](#before-you-order-it-what-a-removal-deletes) of `bp-postgres-managed`: do it while nobody has used ioGrid. Those of
`bp-postgres` stay, and the new order takes them. An Organization that has two instances of `bp-valkey-instance` or
of `bp-nats-jetstream` cannot order ioGrid today: the platform refuses the order, because it does not know which one is meant.

```json
{
  "blueprint": "bp-valkey-instance", "org": "acme", "environment": "acme-prod", "name": "grid-cache", "topology": "singleton",
  "values": {"profile": "durable", "maxmemoryMiB": 192}
}
```

The cache holds request limits and sign-in challenges, which may be lost at any time. For them the profile `cache` is enough. While
[the proxy](#the-proxy) is on, it also holds usage that the event server could not take, and that is income: the profile `cache`
throws the oldest away when it is full, and everything when it restarts. The profile cannot be changed later, and another cache would be
a server that comes later. So take `durable` unless the proxy will never be switched on.

```json
{
  "blueprint": "bp-nats-jetstream", "org": "acme", "environment": "acme-prod", "name": "grid-events", "topology": "singleton",
  "values": {"productInstance": {"servers": 1, "storage": {"size": "10Gi"}}}
}
```

The event server alone holds the record of the abuse checks, for 90 days, and usage that is not billed yet. The
catalog makes it the server of a product, with a password of its own. Number of servers and size stay as they are after the order.

**What ioGrid has to be told of them** follows from the names of their releases. The platform calls a release after the order and
the cluster it runs on, here `grid-cache-rtz-a` and `grid-events-rtz-a`. The page of the Application in the console shows the name under
HR, and so does `kubectl get application grid-cache -n <namespace> -o jsonpath='{.status.perCluster[*].hr}'`.

| Setting | `cache` | `events` |
|---|---|---|
| `host` | `<release>-valkey` | `<release>-nats`, or `<release>` when that name has `nats` in it |
| `username` | | `product` |
| `passwordClass` | `<release>-valkey-password` | `<release>-nats-client` |
| `podLabels` | `app.kubernetes.io/instance: <release>`; it stays when other labels of the pods change | the same |
| `clientLabels` | `<release>-valkey-client: "true"` | |

A class works only in its own namespace. For a server elsewhere, or one of your own, store the password and name it in
`cache.credential` or `events.credential` in place of the class.

Then ioGrid. It needs eight databases, one for each alias of `spec.requires`. They are small and meant to live on
**one** server. Choose `bp-postgres-managed` for all eight where the catalog offers it: each alias gets a
database of its own on one server that the cloud runs. That server has a private address outside the cluster,
so name the range of that network in `databaseRanges`, or no service reaches its database.

```json
{
  "blueprint": "bp-iogrid", "org": "acme", "environment": "acme-prod", "name": "grid",
  "values": {
    "admins": {"emails": ["admin@example.org"]},
    "cache": {
      "host": "grid-cache-rtz-a-valkey", "passwordClass": "grid-cache-rtz-a-valkey-password",
      "podLabels": {"app.kubernetes.io/instance": "grid-cache-rtz-a"}, "clientLabels": {"grid-cache-rtz-a-valkey-client": "true"}
    },
    "events": {
      "host": "grid-events-rtz-a-nats", "username": "product", "passwordClass": "grid-events-rtz-a-nats-client",
      "podLabels": {"app.kubernetes.io/instance": "grid-events-rtz-a"}
    },
    "databaseRanges": ["10.20.0.0/16"]
  },
  "backing": [
    {"capability": "postgres", "alias": "identity", "implementation": "bp-postgres-managed", "mode": "create"},
    {"capability": "postgres", "alias": "providers", "implementation": "bp-postgres-managed", "mode": "create"},
    {"capability": "postgres", "alias": "workloads", "implementation": "bp-postgres-managed", "mode": "create"},
    {"capability": "postgres", "alias": "antiabuse", "implementation": "bp-postgres-managed", "mode": "create"},
    {"capability": "postgres", "alias": "billing", "implementation": "bp-postgres-managed", "mode": "create"},
    {"capability": "postgres", "alias": "vpn", "implementation": "bp-postgres-managed", "mode": "create"},
    {"capability": "postgres", "alias": "web", "implementation": "bp-postgres-managed", "mode": "create"},
    {"capability": "postgres", "alias": "admin", "implementation": "bp-postgres-managed", "mode": "create"}
  ]
}
```

- **`environment`** is the name of the Environment object, here `acme-prod`.
- **An order without the two servers** is refused at once, with the settings that are missing. What only the chart can check, it
  says in one list in the condition of the HelmRelease: one source for each password, whole pairs, names and addresses.
- **Your own `bp-postgres` for all eight:** the platform refuses an order in which two aliases reuse the
  same instance (409 `context-exists`). With `"mode": "create"` and `bp-postgres` it makes eight servers,
  which together ask for more than the rest of ioGrid.
- **The chart installed by hand**, without an order, can use one server for all: one `bp-postgres` with eight
  entries in `databases`, each with an alias of its own such as `iogrid-identity`. Write what an order would have
  written: for each database `bindings.identity: {capability: postgres, contract: v1, path:
  mounted/data/<namespace>/shared/binding-iogrid-identity/e1, mountPath: /bindings/identity}`, and the names in
  `route.hosts`. Without bindings Helm installs nothing and says so.
- **Sign-in:** the people of the Organization sign in with their account of the platform, without a setting
  ([Sign-in at the platform](#sign-in-at-the-platform)). Providers and customers from outside need a mail server
  (`mail.host`) or Google (`google.clientId`). With none of the three nobody can sign in.
- **`databaseRanges`** is not shown in the form of the catalog. Whoever runs the Sovereign gives it with the order.
- **Images** are named in full and need no registry. A Sovereign that fetches through one of its own sets
  `global.imageRegistry`, and the chart then asks that one: `<registry>/openova-io/…` for those of the platform,
  `<registry>/proxy-ghcr/…` and `<registry>/proxy-dockerhub/…` for the others.
- **Images you built yourself**, for a trial before the platform builds them: set `images.<name>.repository`,
  `tag` and `digest`, and for private ones the Secret with their login in `imagePullSecrets`. An order cannot carry
  these values, nor `global`.
- **Name:** at most 42 characters, small letters, digits and hyphens, and a letter in front. The platform also takes an order that begins with
  a digit, but no Service may have such a name: ioGrid then installs nothing and says so. The hosts are `<name>`, `api-<name>`, `admin-<name>` and
  `build-<name>` below the domain of the Organization.
- **The release has another name.** The platform adds the cluster: the order `grid` makes the release `grid-rtz-a`, and its
  objects are `grid-rtz-a-web` and so on. From here on `<release>` is that name, or by hand the one you gave to Helm, of at most 48
  characters.

| Size, without the databases and the two servers | CPU | Memory |
|---|---|---|
| Requests | 380m | 1088Mi |
| Limits | 5000m | 3584Mi |

The function test adds 20m and 64Mi while it runs, with limits of 250m and 192Mi, and an update one more pod of `web`, `admin` and `gateway-bff` for as long as it takes.

## Settings

In the form of the catalog:

| Setting | Default | Meaning |
|---|---|---|
| `admins.emails` | none | Who may use the console of the administrators. Empty: nobody |
| `mail.host`, `mail.port` | none, 587 | The mail server that sends sign-in links, at a port with STARTTLS; 465 does not work. Without a host nobody signs in by mail |
| `mail.tls` | `true` | Encrypt the connection. A server that offers no encryption is refused **only with a login**: without one the mail, and the link in it, goes out unencrypted, and whoever reads the link can sign in with it. `false` is refused together with a login. `web` and `admin` do not know this setting and always act as with `true` |
| `mail.sender` | `no-reply@<web host>` | The From line |
| `mail.username`, `mail.credential` | none | Login at the mail server. Both or neither: with neither, no service logs in, also when the server offers it |
| `alarms.email` | none | Gets a mail about each new alarm, for example a build that ran without credit; needs `mail.host`. Empty: nobody. An alarm then only stands on the first page of the console until an administrator closes it there |
| `google.clientId`, `google.credential` | none | Sign-in with Google. Both or neither. Its callback is `https://<web host>/api/auth/callback/google`, for the console the same path at the admin host |
| `blockedDomains` | none | Destinations that customers' traffic may not reach, such as `*.example.org` |
| `cache.host`, `cache.port` | needed, 6379 | The address of the cache that you ordered |
| `events.host`, `events.port`, `events.username` | needed, 4222, needed | The address of the event server that you ordered, and the user whose password it is. A NATS credentials file is not taken |
| `cache.podLabels`, `events.podLabels` | needed | The labels of the pods of the server: no network policy could open the way without them |
| `cache.passwordClass`, `events.passwordClass` | none | The `SecretProviderClass` that came with the server. Its file `password` is mounted |
| `cache.credential`, `events.credential` | none | In place of the class: the name under which you stored the password. One of the two, never both |
| `cache.clientLabels` | none | Labels that the cache wants to see on the pods that may reach it |
| `cache.namespace`, `events.namespace` | the own one | The namespace of a server that is elsewhere. Its password then has to be stored |
| `builds.*` | off | [iOS builds](#ios-builds) |
| `proxy.*` | off | [The proxy](#the-proxy) |
| `privateBeta` | `false` | The website shows that ioGrid is in private beta wherever people would sign in, with a link to its makers. It hides pages and is no lock |

A `…credential` is a **name**, never the secret: the value is stored in the Organization's part of OpenBao
at `mounted/data/<namespace>/shared/user-<name>/e1`, key `value`.

For whoever runs the Sovereign, all in [values.yaml](chart/values.yaml) with their meaning. The form does not
show them, but an order through the API can carry them:

| Setting | Default | Meaning |
|---|---|---|
| `databaseRanges` | none | Address ranges of a database server outside the cluster, with prefixes from /8 to /32 |
| `secretsBirth.epochs` | 1 each | Raise a number to replace a password, for example `{service-token: 2}`. An unknown name is refused |
| `credit.*` | see there | Limits of the credit that iOS builds are paid from: per API key, per workspace, and for what administrators give. No build draws from it yet |
| `telemetry.enabled` | `true` | The services send traces to the collector of the platform, over OTLP. They do not wait for it |
| `networkPolicy.denyOthers` | `true` | See [Who may call whom](#who-may-call-whom) |

## Sign-in at the platform

The website and the console send people to the Keycloak of the platform. Its address, the issuer, decides who owns
an e-mail address: any address, also the one of an administrator. So no order can name it.

**An order** needs nothing. The platform writes the realm of the Organization into `openova.identity` once that
realm is ready, and the chart takes it from there. The release carries the registration `<release>-sso-registration`;
the bridge of the platform makes the client `<namespace>-<release>` in that realm and hands its secret over as the
Secret `<release>-oidc`. The platform takes 63 characters for a client: a longer name is cut and ends in a short sum of the whole. It looks every minute, and the pods of `web` and `admin` wait for the Secret, well within the
15 minutes that the platform gives an installation. If the bridge refuses the registration, an event in the namespace
says why, the two never start, and the installation fails: it does not come up without its sign-in. While the
realm is still being set up, the first installation waits for it (`spec.sso.waitForRealm` of the Blueprint). An
Organization whose realm is switched off gets ioGrid without this sign-in, and the sign-in by itself once it has a realm.

**By hand** nobody writes that, and a release has five minutes unless one says more. So it takes two steps in the
values of the chart, and `signIn.issuer` always wins over the platform's:

1. `signIn.issuer`, which is `https://<sign-in host>/realms/<realm of the Organization>`, and `signIn.name`, the text
   on the button. No pod changes. The release then carries the registration `<release>-sso-registration`; the bridge
   of the platform makes the client `<release>` in that realm and hands its secret over as the Secret `<release>-oidc`.
2. `signIn.enabled: true`, once that Secret exists. The new pods of `web` and `admin` do not start without it, and
   whoever installs with a time limit then takes the whole update back, not the sign-in alone.

- The address must be marked as verified at the issuer. Whoever has it there gets the account it has here,
  whichever way that account was made; administrators are still only those of `admins.emails`.
- A person who is locked out at the issuer keeps an open session here until it ends, 30 days after the sign-in.
  A new `web-session` and `admin-session` end all of them ([Operation](#operation)).
- The secret of the client is read once, at the start: restart `web` and `admin` when it changes.
- With Cilium the two reach the issuer by its name and nothing else; without it, port 443 of the internet.

## Needed from the images

Build them from code in which:

- `gateway-bff`, `identity-svc`, `providers-svc`, `workloads-svc`, `vpn-svc` and `billing-svc` refuse the token of the
  services on a request with the header `X-Iogrid-From-Outside`. Without that, whoever has this token is any user or an
  administrator at the public API. The function test shows it for each of them.
- Every service reads its passwords, `identity-svc` also the key it signs with (`JWT_SIGNING_SECRET`),
  and the address of its database from files, and makes its own tables on an empty database.
- Every service takes the list of its files from `SETTINGS_FILES`. An older one ignores the variable and starts
  without its passwords, or not at all.
- `billing-svc`, `gateway-bff` and `admin` have the credit and the alarms. With older ones the function test fails at
  the alarm.
- `web` and `admin` are ready only when their database has answered. An older one would take the place of a pod that
  works although it cannot reach its database.
- `gateway-bff` answers 403 `builds_off` to the paths of the builds while it is given `BUILDS_OFF`. `builds.enabled` sets that and
  the way of the address for builds together, and the function test asks it.
- `build-gateway` and `gateway-bff` have the links that install an app on an iPhone. With older ones the paths for them end in 404.
- `billing-svc` and `providers-svc` put an event that they can never store aside, on the subject
  `iogrid.deadletter.<consumer>`, with an alarm for the administrators. Older ones write it into their log and drop it.
- `web`, `admin` and `gateway-bff` take the public addresses from `IOGRID_API_URL`, `IOGRID_SITE_URL` and
  `PROXY_ENDPOINT`. Older ones show the customer those of another installation.

Not in the code of the services yet. When it is, a new version of this item follows:

| Missing | Until then |
|---|---|
| `identity-svc` starts without a mail server | it is given a name that no server can have. A request for a link at the API host is answered with `accepted`, and nothing is sent |
| `identity-svc` finds the cache again by itself | when it did not reach the cache in its first 30 seconds, it counts tries and keeps sign-in challenges in memory until it starts again. The function test then fails and says so |
| `identity-svc` refuses a mail server without encryption also when it does not log in; `web` and `admin` know `mail.tls` | see `mail.tls` above |
| `web` has the page behind a link that installs an app | whoever opens such a link in a browser is told that there is no such page |

## After the first installation

The function test runs after every installation and update of an order. It is the Job `<release>-function-test`, which runs it again,
at most five minutes apart, until it passes or seven days are over. `Complete` means passed. The release is Ready also while it fails, and
the HelmRelease does not show a late pass, so read the Job; why the last run failed is in
`kubectl -n <namespace> logs job/<release>-function-test --previous`. By hand it is `helm test <release>`. Each run leaves an API key that is
revoked and an alarm that is closed.

It signs in at the cache and finds a sign-in challenge of `identity-svc` there, signs a test person in, writes and reads accounts, API keys and
machines, raises an alarm and closes it the way the console does, reads jobs and VPN sessions, and sees an abuse
check arrive in the event store. With `alarms.email` set, a mail about that alarm may go out. The test shows that
calls without a token are refused, and that the token of the services is refused on a call with the mark that
the public routes write. It stays inside the namespace. The way through the public gateway needs a look from
outside:

```bash
A=https://api-grid.acme.example.org U=11111111-1111-4111-8111-111111111111
code() { curl -sS -o /dev/null -w '%{http_code} HTTP/%{http_version}\n' "$@"; }
code $A/healthz                                                         # 200 HTTP/2
code $A/metrics                                                         # 404
code -X POST $A/v1/vpn/sessions/$U/settle                               # 404
code -X POST $A/api/v1/providers/$U/capabilities                        # 401
code -X POST $A/iogrid.workloads.v1.WorkloadDispatchService/Dispatch    # 401 HTTP/2
code -X POST $A/iogrid.providers.v1.SchedulingService/StreamHeartbeats  # 401 HTTP/2
code http://${A#https://}/healthz                                       # not 200
curl -s $A/api/v1/providers/address                                     # the public address you call from
```

**Another address in the last line** is that of a load balancer that hides who calls. Then no home can offer the
proxy or the VPN ([Limits](#limits)).

**A machine needs HTTP/2 the whole way**, because it keeps two streams open in both directions:

| Instead | Means |
|---|---|
| `HTTP/1.1` in the first line | The gateway does not offer HTTP/2, so no machine can connect. Cilium offers it with `gatewayAPI.enableAlpn`, for the whole cluster |
| 505 in the fifth or sixth line | The gateway speaks HTTP/1.1 to the services. Cilium reads `appProtocol` of their Services with `gatewayAPI.enableAppProtocol` |
| 404 in the fourth line | This gateway prefers a prefix to a regular expression, so the call ended at `gateway-bff` |
| 200 in the seventh line | The route hangs on a listener for plain HTTP. The chart always names the listener, `console-https-<Organization>` or `route.parentRef.sectionName` |

How long the gateway lets a stream live shows only with a paired machine, after a day.

## Operation

- **Data:** in the eight databases and in the event server. [What a removal deletes](#before-you-order-it-what-a-removal-deletes) stands
  above. The event server holds every metering record for 14 days, also
  after `billing-svc` has stored it, and the record of the abuse checks for 90 days. This record is in no database, and
  ioGrid's terms on data processing promise it for these 90 days: whoever moves to another event server
  [takes it along](#move-from-an-installation-with-its-own-servers). When its volume is full, new records are refused until old ones expire: give it more
  in time. The cache may be lost at any time; only while the proxy is on does it hold something of value, usage that
  the event server could not store yet, and then its profile has to be `durable`.
- **Backup:** the eight databases, and the volume of the event server as its README says. Without that volume the record
  of the abuse checks is gone, and usage that was not billed yet.
- **A new password of one of the two servers:** the file changes by itself, but a service reads it only when it starts.
  Restart those that use the server ([Who may call whom](#who-may-call-whom)).
- **Dead letters:** an event that a service can never store. It is kept for 30 days with the reason, and an alarm on the
  first page of the console names it. `kubectl exec deploy/<release>-billing-svc -- /usr/local/bin/billing-svc dead-letters` lists them; with
  `replay` it plays them in again, and records who did it and why. An event that has waited for an hour raises an alarm too.
- **Scaling:** see [Copies](#copies).
- **Update:** each service stops for some seconds while its new version changes its tables. Machines and
  phones connect again by themselves; a running job is reported as failed. `web`, `admin`, `gateway-bff` and
  `proxy-gateway` go on: their old pods stop when the new ones are ready, and answer for 10 seconds more, until the
  public gateway has let go of them.
- **Credit and alarms:** administrators give credit, give a charge back and stop a workspace on the page `/credit`
  of the console. Open alarms stand on its first page. `billing-svc` keeps both in its database.
- **Measurements:** every service except `web` and `admin` has them at `/metrics` on port 8080, never at a public
  host, and its pods carry the annotations `prometheus.io/*` that say so. The collector of the platform does not
  read Applications today, so the network policies open nothing for it.
- **Traces:** the same services send them. `web` and `admin` send none.
- **Regions:** one (`singleton`).
- **Passwords and keys:** made once by a Job, in OpenBao, and read as files. No Kubernetes Secret holds
  one, except the client secret of the [sign-in at the platform](#sign-in-at-the-platform): the bridge has no other
  way to hand it over (`iogrid-sso-client` in the platform's register of exceptions). A new number in
  `secretsBirth.epochs` makes a new value and restarts its readers. With a new `web-session` or `admin-session`
  everybody signs in again.
- **Lists of files:** each `SecretProviderClass` has a sum of its content in its name. After a change the old one
  stays, so that old pods and a way back still find it, and it stays when the Application is removed. It holds paths
  and no values. `kubectl get secretproviderclass -l app.kubernetes.io/instance=<release>` shows them all.
- **Going back:** `helm rollback <release> <revision> --server-side=true --force-conflicts`, with Helm 4.2 or newer. Helm 3
  ends with an error at a list that was kept. When Flux does it and the release was first installed by Helm 3
  (`helm get metadata <release>` shows `APPLY_METHOD: client-side apply`), its HelmRelease needs
  `upgrade.serverSideApply: enabled` and `rollback.serverSideApply: enabled`. No table of a database goes back.
- **Internet:** `antiabuse-svc` fetches public lists of phishing sites over port 443. When it cannot, it
  works with `blockedDomains` alone. The chart opens the way out for it, and for the mail server and Google
  once they are set; private and link-local addresses stay closed.
- **Cut off from the public registries:** every image comes through `global.imageRegistry` once it is set.

## Move from an installation with its own servers

Earlier versions ran a cache and an event server of their own, as `<release>-cache` and `<release>-events`. This one runs neither, and
refuses the values of such an installation: nothing changes until the two servers are named. The upgrade that names them
**removes the old event server**. Its volume stays, but no pod reads it any more, so its record moves first. You need `kubectl`,
Helm, `jq` and the NATS command line [`nats`](https://github.com/nats-io/natscli) (these commands ran with 0.5.2). Everything runs in
one shell of bash.

1. Order the two servers ([Order it](#order-it)) and wait until they run.
2. Open a way to both event servers. The passwords go from the pods into the environment of `nats` alone:

   ```bash
   NS=acme NAME=grid NEW=grid-events-rtz-a
   kubectl -n $NS port-forward deploy/$NAME-events 4222:4222 >/dev/null &
   kubectl -n $NS port-forward pod/$NEW-nats-0 4223:4222 >/dev/null &
   old() { NATS_URL=nats://127.0.0.1:4222 NATS_USER=iogrid NATS_PASSWORD="$(kubectl -n $NS exec deploy/$NAME-events -- cat /var/run/secrets/iogrid/events-password)" nats "$@"; }
   new() { NATS_URL=nats://127.0.0.1:4223 NATS_USER=product NATS_PASSWORD="$(kubectl -n $NS exec $NEW-nats-0 -c nats -- cat /var/run/secrets/openova/password)" nats "$@"; }
   sleep 5
   old stream report
   new stream report
   ```

3. Stop everything that writes events. From here on ioGrid takes no job and opens no VPN session until step 6. `billing-svc` and
   `providers-svc` go on and read what is left. With the proxy on, leave `$NAME-proxy-gateway` out of the line and stop it a minute
   later in the same way: it sends what the cache still keeps of its usage.

   ```bash
   kubectl -n $NS scale deploy $NAME-antiabuse-svc $NAME-vpn-svc $NAME-build-gateway $NAME-proxy-gateway --replicas=0
   ```

4. Wait until both readers have read everything: each line has to end in two zeros. `BILLING` then holds nothing that is not in the
   database of `billing-svc`, and stays behind.

   ```bash
   old consumer info BILLING billing-svc-metering --json | jq -r '"BILLING \(.num_pending) \(.num_ack_pending)"'
   old consumer info AUDIT providers-svc-abuse-bridge --json | jq -r '"AUDIT \(.num_pending) \(.num_ack_pending)"'
   ```

5. Copy the record of the abuse checks. It has to be there before the upgrade: ioGrid makes an empty stream at its first start, and a
   stream that exists cannot be restored. Both numbers have to be the same.

   ```bash
   old backup stream AUDIT ./audit
   new backup restore stream ./audit
   old stream info AUDIT --json | jq .state.messages
   new stream info AUDIT --json | jq .state.messages
   ```

6. Upgrade. Take the settings that ended out of your values (the chart names each one it finds, and what to do instead), and name the
   two servers in `cache` and `events`. `imagesDirect` is one of them: with `global.imageRegistry` set, **every** image now comes
   through that registry; leave it empty when the registry does not have yours. Then run `helm test`.

   ```bash
   helm upgrade $NAME <chart> -n $NS -f values.yaml
   ```

   It also starts the pods again that step 3 stopped.

7. Keep `./audit` and the volume `<release>-events` until the new server has held the record for 90 days, then remove both; the volume is a
   PersistentVolumeClaim that no release removes. Until then `helm rollback` ([Operation](#operation)) brings the old server back with its volume.
   What was written after the move is in the new one only.

The cache has nothing to move: limits start again, and a sign-in that was under way begins anew.

## Copies

Two pods on two nodes, and a disruption budget, where the code of a service allows it. The numbers are in the
table `iogrid.workloads` of [_helpers.tpl](chart/templates/_helpers.tpl) and no setting: a second copy of the
others does harm.

| Workload | Pods | Why |
|---|---|---|
| `web`, `admin` | 2 | A session is a signed cookie that both can read. Sign-in links are in the database, and the first of them sets it up under a lock. Two versions can run side by side |
| `billing-svc` | 2 | Everything is in its database. Both read one queue of the event server, and a record that comes twice counts once. An update stops both before the new version changes the tables |
| `gateway-bff` | 1 | It counts requests in memory, so two would allow twice as many. It also remembers there which workspace it made for a new customer: the other copy would make a second one, with a second key. It forgets both at every start; for the seconds of an update, when the old and the new pod answer side by side, that is no different |
| `identity-svc` | 1 | When the cache does not answer in the first 30 seconds, it counts tries and keeps sign-in challenges in memory from then on. A challenge of one copy is unknown to the other |
| `providers-svc` | 1 | What a machine reports is in the pod that has its stream, and so are the readers of the live lists |
| `workloads-svc` | 1 | It has the stream to each machine. Jobs and connections for a machine pass through that one pod |
| `vpn-svc` | 1 | It changes its tables at start without a lock, so two that start together would do it at once |
| `vpn-gateway` | 1 | Its key and the customers it has written configurations for are in memory |
| `antiabuse-svc` | 1 | Each copy would fetch the public lists itself, from addresses that count requests. One without them lets pass what the other blocks |
| `build-gateway` | 1 | Not tried with two |
| `proxy-gateway` | 1 | Not tried with two |

## Switched off until their needs are met

The form shows both and says what they need. While one is off it has no pods. The address for builds, `build-<name>`,
then answers 403 `builds_off`, and 404 to the iPhone that wants to install an app; the proxy has no address before `proxy.address` names one.

### iOS builds

`builds.enabled` needs a ninth database, a bucket, one stored API key, and the ids of the workspace and user whose
builds it accepts. The chart refuses the installation while one of them is missing. The platform binds at most eight databases, so its address
(`postgres://…`) is stored as a credential, `builds.databaseCredential`; a binding with the alias `build`
wins once there is one.

| Setting | Meaning |
|---|---|
| `builds.storageAddress` | `https://<host>` of an S3 store that is reached over the internet. The network policies let nobody reach one inside the cluster or on another port than 443 |
| `builds.storageBucket`, `builds.storageRegion` | A bucket for nothing else. Only `build-gateway` reads it |
| `builds.storagePathStyle` | `true`: `https://<host>/<bucket>/`. `false`: `https://<bucket>.<host>/` |
| `builds.storageKeyIdCredential`, `builds.storageKeyCredential` | The names under which the id and the secret of a key for this bucket are stored |
| `builds.storageMegabytes` | 5000. What all builds together may keep, below the quota of the bucket |

A source is deleted when its build ends, a finished app after three days. Customers' signing keys are encrypted with
`build-secrets-key`, which the installation makes once: a new `secretsBirth.epochs.build-secrets-key` makes the keys of
builds that have not ended unreadable. The other limits are those of the service: 300 MB for a source, 500 MB for a
result, 2500 MB for one customer. The routes set no time limit, and a firewall in front of the gateway must let
requests of that size pass. No build has gone through this chart yet, neither with a store nor with a Mac.

**An app on an iPhone.** The customer asks for a link to a finished app, with the API key or signed in at the website. It works once and for 24
hours. The iPhone hands it in at the address for builds, without an API key, and gets the app: the link is the right to it, so it stands in
no address and in no log. Only a build of a Mac that is trusted gets one. These files stay as long as somebody has the app, up to a year. Up
to 1000 MB of them are kept for one customer, and about half of `builds.storageMegabytes` is meant for all of them.

### The proxy

`proxy.enabled` needs a public address of its own that hands TLS through untouched, a certificate for it
(`proxy.certificateCredential`, `proxy.keyCredential`, both PEM), and `proxy.address`, the
`<host>:<port>` that customers are told. The gateway of an Organization ends TLS itself, so it cannot carry
the proxy. The Service `<release>-proxy-gateway` listens on 443 inside the cluster; nothing leads to it from
outside. While the proxy is off no page and no answer offers one, also when `proxy.address` is set.

## Who may call whom

One table in [_helpers.tpl](chart/templates/_helpers.tpl), `iogrid.workloads`, makes the Deployments and the
network policies. A new call between two workloads needs a line there and one in
[tests/network.sh](chart/tests/network.sh).

| Workload | Calls | Also reaches |
|---|---|---|
| `web` | `gateway-bff`, `identity-svc` | database, mail, Google, the issuer of the platform |
| `admin` | `gateway-bff`, `providers-svc` | database, mail, Google, the issuer of the platform |
| `gateway-bff` | `identity-svc`, `providers-svc`, `workloads-svc`, `vpn-svc`, `vpn-gateway`, `billing-svc`, `antiabuse-svc`, `build-gateway` | API server |
| `identity-svc` | | database, cache, mail, Google, API server |
| `providers-svc` | | database, events |
| `workloads-svc` | `providers-svc`, `build-gateway` | database, API server |
| `vpn-svc` | `providers-svc`, `billing-svc` | database, events |
| `billing-svc` | | database, events, mail for alarms, API server |
| `antiabuse-svc` | | database, cache, events, internet |
| `build-gateway` | `identity-svc`, `providers-svc`, `workloads-svc`, `billing-svc` | database, events, internet, API server |
| `proxy-gateway` | `workloads-svc` (also 9091), `billing-svc`, `antiabuse-svc` | cache, events |

The rules of an Organization open its namespace to itself, and network policies only add up. Services
such as `billing-svc` rely on the network policies, so on a cluster with Cilium the chart also **denies**
everything else, neighbours in the namespace included. A tool of yours in the same namespace cannot reach a
service of ioGrid except through its public host. `networkPolicy.denyOthers: false` gives that up.

**Which service calls.** The services share one token, so a receiver cannot tell its callers apart by it. Five of them therefore also
count who calls: the caller sends a token that Kubernetes signs for its pod, for one receiver and ten minutes, and the receiver checks
it with the keys that the API server publishes. **Nobody is refused because of it.** The count is
`iogrid_workload_calls_total{receiver, caller, result}` at `/metrics`, and `result` says `ok`, or what was wrong: `keys` means that the
receiver cannot reach the API server. Only these five have a token of the Kubernetes API and a way to it, and their accounts may
do nothing there but what every account may. Cilium knows the API server by itself. On any other cluster no label names it, and the
way is open to every address on port 6443: put its own address and port into `networkPolicy.kubernetesApi`. Not tried in a vCluster.

## Public paths

`iogrid.routes` in [_helpers.tpl](chart/templates/_helpers.tpl) is a closed list. The services trust callers
inside the release, so a whole prefix of one is never published. A new path goes there and into the open
paths of [tests/routes.sh](chart/tests/routes.sh), whose second half names what must stay closed.

Every public route also writes `X-Iogrid-From-Outside: 1` into the request and takes out the headers with
which the services tell each other who the user is and which service calls. Every pod in the namespace of the Organization can
read the token that the services share; with the mark it is worth nothing at a public host.

## Limits

- `telemetry-svc` is not part of this item: the pages below `/status` that show uptime stay empty.
- Requests are counted by the address of the caller, which is the last one in `X-Forwarded-For`: the gateway writes it.
  Behind a load balancer that hides who calls, all people share one limit.
- A home learns its public address from the same entry and offers proxy and VPN only while it knows it. Behind such a
  load balancer it is told the address of that, takes a private one for no answer, and offers nothing. The platform's
  module for AWS hides the caller (`preserve_client_ip` in `infra/providers/aws/main.tf`). Everything else works there.
- Three owners under one public address count as a mistake of the gateway, and their homes offer nothing. When a mobile
  or cable carrier really puts many homes behind one address, name it in `carrierNatAddresses`.
- Machines have no country or region: `providers-svc` is given no table of places. A job that prefers a region
  gets any machine that fits otherwise. The regions of the VPN are another thing: the owner of a machine writes
  one into its settings, else it says `us-east-1`.
- The VPN of the phone apps goes from the phone to a provider's machine. There is none for other WireGuard programs:
  `GET /api/v1/vpn/config-for-platform` answers 503 and says so. The item opens no public UDP port.
- Nothing pays providers: `billing-svc` records what they earned, and no program of this item moves money. Card
  payments and paid lists of abuse are not offered either.
- What `proxy-gateway` blocks and what `antiabuse-svc` checks go to one stream, `AUDIT`. When the event
  server is away, checks go on and their record is lost.
- Every stream of events has one copy, also on an event server of three: the services make their streams without replicas. While
  that one server restarts, events wait.
- The item does not encrypt its connections to the cache and to the event server. What the network of the cluster encrypts is
  encrypted, and the password goes over the same connection.
- The images of `web` and `admin` exist for amd64 only.

## Change it

```bash
scripts/helm-dep.sh build products/iogrid/chart   # function-test-render needs Node 22, servers needs Go
for t in render routes network function-test-render servers; do bash products/iogrid/chart/tests/$t.sh; done
```
