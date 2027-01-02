# Ping

Peer-to-peer money transfer settled in USDC on Solana, claimed by a link. `bp-ping` is an Application
Blueprint, not part of the control plane: an Organization installs it, and one release brings the 14
back-end services, the claim pages, the public site, the back office behind the sign-in gate and the
scheduled jobs. Its databases and its two caches are Applications of their own.
[docs/ARCHITECTURE.md](../../docs/ARCHITECTURE.md) says where Blueprints stand in the platform.

This folder holds the card ([blueprint.yaml](blueprint.yaml)) and the chart ([chart/](chart/)). The
code, the images and the runbooks of the product live in the Ping repository
([ping-cash/ping-cash](https://github.com/ping-cash/ping-cash)).

The card is `unlisted` and carries `catalyst.openova.io/image-state: not-built`: no build publishes
the images yet, so nobody can install it. The change that publishes them removes the annotation,
makes the card `listed`, fills the tag and digest of each image in `services` and adds the images to
`artifacthub.io/images` in Chart.yaml. Not before: a release stops at an image no registry knows.

```bash
bash scripts/helm-dep.sh build products/ping/chart
helm template ping products/ping/chart -f products/ping/chart/ci/render-values.yaml
bash products/ping/chart/tests/render.sh
helm test ping
```

## What an installation needs

| Need | Where it is named | What it must be |
|---|---|---|
| A cluster with Cilium | `networkPolicy.enabled` | An install without `cilium.io/v2` is refused, see [Network rules](#network-rules) |
| Four PostgreSQL databases | `requires` of the card: the aliases `ledger`, `offramp`, `transfer`, `usersvc` | Ordered with Ping, see [The order](#the-order). All four or none, that of the payouts also while they are off. The role owns its database: four services run their migrations with it |
| Two instances of [bp-valkey-instance](../../platform/valkey-instance/) | `cache.instance`, `cache.authInstance` | Ordered before Ping in the same Organization, each with the profile `durable`, see [Cache](#cache) |
| Images of Ping | `services.<name>.image` | Built and signed by the platform as `ghcr.io/openova-io/openova/ping-<name>`, by tag and digest. A bound release refuses a service whose image is not published. All of one commit, and one that knows the seeds of the [sign-in](#sign-in): older ones do not start |
| The registry address of the installation | `global.imageRegistry` of the chart | The platform supplies it; an order that names it is refused. It takes the place of `ghcr.io` in every image under `ghcr.io/openova-io/`, and oauth2-proxy and curl come through its proxy paths. An image whose repository names a host of its own keeps its address and may need a further name in `imagePullSecrets`; so can a private copy of one of the two. The render refuses an empty registry as soon as something that runs one of the two without such a copy is on |
| The three switches below | `secretsBirth.enabled`, `functionTest.enabled`, `services.back-office.enabled` | All off by default |
| Every address outside the cluster | Entries of `vendors` | None is open by default, not even the public Solana network. Without a provider of text messages, which carry the sign-in code, nobody can sign in |
| A Gateway and hosts | `gateway.parentRefs`; `hosts`, or the endpoints of the card | Without a host an entry point is not public. A route hangs on the encrypted listener alone, see [Public paths](#public-paths) |

Nothing bound, the chart renders its ServiceAccounts and the network fence, and no workload.

| Switch | Turns on | While it is off |
|---|---|---|
| `secretsBirth.enabled` | The Job that makes the random values in OpenBao, once | The pods wait for values nobody makes |
| `functionTest.enabled` | The Job of `helm test` | Nothing tests the release |
| `services.back-office.enabled` | The back office and its sign-in gate | See [Back office](#back-office) |

**Payouts are off** (`services.offramp`): without a provider the service still answers that a payout
is under way, though nobody pays, so it stays off until that is repaired and a provider is given.
Meanwhile `wallet` refuses a withdrawal and `claim` a payout. Turned on, it needs the address that
collects the money, `settings.OFFRAMP_TREASURY_USDC_ADDRESS`: the chart has none, or it would collect
the money of this installation's customers for somebody else. On the main network the render refuses the
payout service, whatever `VENDORS_LIVE` says: see [Cache](#cache).

**Payments from 200 USD are refused:** they need an identity check, and Ping has none here yet. Who
names the address of that check gets the phone number and country of every customer, and his answer
alone lifts the limit, so it is no setting. It comes as a service of this chart or as an item of the
catalog.

Size: 15 pods, requests of 545m CPU and 824 MiB, limits of 6.9 CPU and 4.1 GiB, no volume. The payout
service adds 30m CPU and 48 MiB, the back office and its gate 25m and 48 MiB. On top come each server of
`bp-postgres` and the two cache instances, each by default with requests of 100m CPU and 1 GiB, a limit of
2 GiB and a volume of 5 GiB; a smaller `maxmemoryMiB` at their order makes them smaller. An update of every service needs 545m CPU and 824 MiB
more for its time. The requests must fit the quota of the Organization's plan. They are what a system
with few users asks for; of the memory only that of `compliance` is measured, while it loads its list.
Look at the use of an installation before many people pay with it.

## The order

**First the two caches.** Order `bp-valkey-instance` twice in the same Organization with
`"values": {"profile": "durable"}`, here under the names `ping-data` and `ping-auth`. A name has at most 39
characters. Ping takes the name of the release, which is the name of the Application and the letter of its
place, such as `ping-data-rtz-a`.

**Then Ping,** with `POST /catalyst/v1/apps/instances`. The install dialog of the sovereign-admin console
uses the same address and asks for each alias whether to create a database or to reuse one, but it
sends no `values`, and without the names of its caches Ping does not render.

```json
{
  "blueprint": "bp-ping", "org": "acme", "name": "ping", "topology": "singleton",
  "values": {
    "cache": {"instance": "ping-data-rtz-a", "authInstance": "ping-auth-rtz-a"},
    "secretsBirth": {"enabled": true},
    "functionTest": {"enabled": true},
    "vendors": {}
  },
  "backing": [
    {"capability": "postgres", "alias": "ledger", "mode": "reuse", "instance": "ping-db"},
    {"capability": "postgres", "alias": "offramp", "mode": "reuse", "instance": "ping-db"},
    {"capability": "postgres", "alias": "transfer", "mode": "reuse", "instance": "ping-db"},
    {"capability": "postgres", "alias": "usersvc", "mode": "reuse", "instance": "ping-db"}
  ]
}
```

`ping-db` is a server of `bp-postgres` ordered before. It holds four databases, each with an owner of its
own: with one owner for all, the service that holds the names of the customers could write into the ledger.
With `"mode": "create"` and no `instance` an alias gets a server of its own. The chart is the same in both
cases: it reads the files of each alias and never the name of a server.

**One server for each alias does not fit any plan today.** Four servers request 2000m CPU, the two caches
200m and Ping 545m, and the largest plan admits 2073m for everything its products run. With one server it is
1245m.

**The Application must name both caches in `spec.dependsOn`, and the order cannot do that yet.** The platform
fences each release: its pods reach the pods of another release only when the Application depends on that
one. The install route writes such an entry for a server in `backing` and for a Blueprint of which the
Organization has one instance, and takes none from the request. Until it does, the two entries are added to
the file of the Application in the Git repository of the Organization. Without them no service that uses a
cache becomes ready.

The entries of `vendors` are confidential and belong in the order, never into this repository. **Left
empty as here, the install fails:** `wallet` waits for the Solana network and `compliance` for the
sanctions list, and no host is open to them ([Outside providers and hosts](#outside-providers-and-hosts)).

## Credentials

Every credential is one file under `/run/secrets`, mounted from OpenBao by the Secrets Store driver.
The chart has no Secret object, no ExternalSecret and no credential in an environment variable. A
service finds the path of each credential in `<VARIABLE>_FILE`.

| Kind | Where it comes from | Who can mount it |
|---|---|---|
| Databases | The binding of each alias, mounted at `/bindings/<alias>`. Its path ends with `binding-<alias>`, or with `binding-<release>-<alias>` where products share a namespace: they share this tier too | The namespace |
| `generatedSecrets` | Made in OpenBao by the Job of [secrets-lib](../../platform/secrets-lib/), once per release, with `secretsBirth.enabled`. In the folder `ping` | The one ServiceAccount that reads it |
| The passwords of the two caches | The class `<instance>-valkey-password` of each instance, at `/run/secrets/cache` | The namespace |
| `vendors.<name>.credentials` | An entry of the Organization's credential store. The value here is the name of that entry. In the folder `vendors/<name>`, a volume of its own that exists only while the entry is enabled | The namespace |

The entries of `vendors` lie in the shared tier of the namespace: any pod of the Organization's
namespace that mounts them by name can read them. **So the signing key of a treasury is not among the
names `vendors` takes**, not before the platform has a place for values from outside that one
ServiceAccount alone can read.

To change a generated value, raise its `epoch`: the affected services get new pods. How to change the
seeds of the sign-in without signing anybody out stands [below](#sign-in).

The name of each SecretProviderClass ends with a hash of its content. An update applies the classes after
the Deployments, and a pod mounts its files once: under a fixed name a new pod could start with the old
list. So it waits for a class of its own, and the old pod serves until the new one is ready.

- **Not so the gate:** its old pod stops first, and until the new one runs the back office is away.
- **The old class stays.** An old pod that is evicted, drained or deleted before the new one is ready
  still finds its own list, and so does the pod of a scheduled job. No later update removes a class, nor
  does an uninstall: they hold paths and no values, and whoever removes a release names those that stay.
- **The way back needs two settings in the HelmRelease**, `upgrade: {serverSideApply: enabled}` and
  `rollback: {serverSideApply: enabled}`, or it stops at a class that was kept. The words of that fault
  and the way by hand stand in [values.yaml](chart/values.yaml), at `openbao`.
- **A class that changes replaces its pods.** The address of OpenBao stands in every class. When the
  platform changes `global.openbaoListenerStage` and the address changes with it, every Deployment with
  a credential gets new pods at once, and each cache instance restarts for the same reason. **So the stage
  stays as it is until the images of `transfer` and `wallet` contain Ping's commit `ac7e86f2`**, see
  [Cache](#cache). No test of the chart sees that change, because the value comes from the platform.

**Only an update shows such a fault.** A render, a test with the images and a first installation all pass,
because there every pod waits for a class that does not exist yet. So a change to what a pod mounts is
tried as an update of an installation that runs.

## Sign-in

`auth` signs every sign-in, and seven services check it: `user`, `wallet`, `transfer`, `notify`,
`gamification`, `offramp` and `earn-vault`. They share no secret for that.

- **Two seeds, `sign-seed-a` and `sign-seed-b`.** The birth Job makes both, nobody ever sees one, and `auth`
  works a pair of keys out from each. `auth` has a ServiceAccount of its own, and the store shows the seeds
  to that one alone.
- **The seven ask `auth` for the public halves** at `http://<release>-auth/.well-known/jwks.json`, at their
  start and every five minutes. Until the first answer they are not ready. When `auth` is away later, they go
  on for an hour.
- **Whoever answered at that address in the place of `auth` could sign in as anybody.** So no value names
  another one, no public path leads there, and `tests/payments.sh` (A2, A3) is red when it leads to any pod but
  those of `auth`. The border is the right to create pods and Services in the namespace.
- **`auth` calls `user` and `wallet` with a token of its account** that lives ten minutes, and has none of the
  secrets of the others. They check it with the public keys of the cluster.

**Change the key, and nobody is signed out:** two updates, never both in one.

1. The other word in `signInSeed` (`a` or `b`): that seed signs from now on. Then wait seven days, as long as a
   session can be renewed.
2. One more at the `epoch` of the seed that no longer signs. The next change can begin when every pod of
   `auth` is new and five minutes have passed.

**Somebody may have seen a seed:** then he may have seen both. One more at both epochs, in one update. That
signs every user out.

**In a vCluster it does not work.** There a token lives ten years, whatever is asked, and `user` refuses that
of `auth`: people sign in, and a new customer gets no record. The [function test](#function-test) finds that.

## Outside providers and hosts

`vendors` is empty: the chart names no provider and opens no host outside the cluster. Which ones an
installation works with, and what it calls their credentials, comes with its order. An entry:

```yaml
vendors:
  acme-payout: # a name of your choice
    enabled: true
    services: [offramp] # these get the credentials and may call the hosts
    hosts: [api.acme.example] # a host, or the setting whose value holds the address
    credentials: # variable of the service: name of the entry in the credential store
      ACMEPAY_API_KEY: ping-acme-payout-api-key
```

The variables are a closed list: `SOLANA_RPC_URL`, `DEVNET_SOLANA_RPC_URL`, `MAINNET_SOLANA_RPC_URL`,
`BACK_OFFICE_ADMIN_TOKEN`, `GITHUB_RELEASE_TOKEN`, and for a provider `<PROVIDER>_` with one of the
endings in `ping.names` ([_helpers.tpl](chart/templates/_helpers.tpl)), such as `_API_KEY` or
`_WEBHOOK_SECRET`. `<PROVIDER>` is one word in capitals: this repository names no provider. A name our
code does not know has no effect.

1. A sovereign-admin writes each credential with the credential route of the Application
   (`PUT /api/v1/organizations/{org}/applications/{app}/credentials/{name}`) under the name the entry
   gives it.
2. Set `enabled: true`. The services get new pods, with the file and its path in
   `ACMEPAY_API_KEY_FILE`.

- Every service of an entry gets all its credentials. One that needs fewer gets an entry of its own.
- An entry without `hosts` opens nothing: right for a secret that only checks calls that come in. One
  without `credentials` only opens its hosts: right for a public address.
- **Public addresses need such an entry too:** the Solana network for `claim`, `earn-vault`,
  `gamification`, `offramp` and `wallet`; the prices for `fx` and `wallet`; the exchange for `wallet`;
  the push service of the app for `notify`; the public sanctions list for `compliance`, with every
  host its download is sent on to. Without the first `wallet` never becomes ready, without the last
  `compliance` never does.
- An address that is itself a credential, such as a Solana node with an access key in its path, needs
  its host under `hosts`, and in `settings` it stays empty. Every service that has it in
  `requiredSettings` must be named, or the render fails: the code would then take the main network.
- The render also fails on a service that uses no provider and on a variable a service would get twice.
- From `enabled: true` on, a name missing in the store keeps the pods from starting, so a provider is
  never silently off. A changed credential counts from the next start of the pods.

## Settings

`settings` becomes one ConfigMap for the 14 back-end services. **It takes the names of this table and
no other**, and of each only the values named here. An order with anything else is refused.

| Name | Value | Why an installation chooses it |
|---|---|---|
| `LOG_LEVEL` | `debug`, `info`, `warn`, `error` | More lines while a fault is looked for |
| `TRUSTED_PROXY_HOPS` | `"0"` | Nothing to choose until the gateway passes the caller's address on, see below |
| `VENDORS_LIVE` | `"true"`, `"false"` | Whether money is real. Only with the main network and without test phones |
| `SOLANA_CLUSTER` | `devnet`, `mainnet-beta` | The network of the server's own work. The default is the test network |
| `SOLANA_RPC_URL`, `DEVNET_SOLANA_RPC_URL`, `MAINNET_SOLANA_RPC_URL` | `https://<host>` | A Solana node of its own. Empty: the public one |
| `OFFRAMP_TREASURY_USDC_ADDRESS` | An address on Solana | Where the money of a payout is collected. Required by the payout service |
| `MIN_APP_BUILD_IOS`, `MIN_APP_BUILD_ANDROID` | A whole number | The lowest build of each app that may move money: an older one is told to update. The main network needs both, the test network does not look at them |
| `<PROVIDER>_API_BASE_URL` | `https://<host>` | The test or the live address of a provider in `vendors`. With `VENDORS_LIVE` no service starts on a test address, and two providers have one built in: a live order names the live address of each |

An address ends with its host. What follows one, or a user before it, can hold a key, and every pod of
the namespace can read the settings: such an address belongs into `vendors`.

A list of what is forbidden was tried first and missed names twice: a name can make Node.js or npm run
other code, send the internal secret of Ping to a foreign host, name another sanctions list or turn off
a check. So the chart holds the names that are allowed. One more is a change of the chart, in
[blueprint.yaml](blueprint.yaml), [values.schema.json](chart/values.schema.json) and `ping.names`; the
test compares the three.

What follows from the table is filled in and is no part of an order: the claim links and the browser
origins from the hosts, and the addresses of tokens, pool and vault from the network (`solana` in
[values.yaml](chart/values.yaml)). The main network has only its USDC there, because Ping has nothing
of its own on it yet. `testPhones.numbers` takes at most ten complete numbers from `+447700900000` to
`+447700900999`, the range reserved for fiction, because each of them signs in with a fixed code.

A value is text: `{{` in it stays as it is written.

**`services.<name>.env`, `serviceDefaults.env` and `services.<name>.secrets` are closed as well.** `env` takes
ten names. Eight have the one value of [values.yaml](chart/values.yaml); only `IOS_BUILD` and `ANDROID_BUILD`
can be chosen, each as a file and its SHA-256. `secrets` takes the two credentials that Ping makes for itself.
Any other name or value fails the render, so no setting goes past this table and no credential stands there in
clear text: one of a provider is named under `vendors` and reaches the pod as a mounted file.

## Real money

**One value says that the money is real: `settings.SOLANA_CLUSTER` is `mainnet-beta`.** `VENDORS_LIVE` is
refused with the other network, so it cannot say it alone. The render then stops, bound or not, and names what
is missing, unless all of this is in place. No value turns one of these rules off:

| In place | The render refuses |
|---|---|
| The network rules | `networkPolicy.enabled` off; in `gatewayEntities` anything but `ingress`; in `stores` an entry that is not one namespace, named by its label `kubernetes.io/metadata.name` |
| The refusal of all other traffic | `networkPolicy.denyOthers` off |
| The check of the persons | `services.compliance` off or without a pod; no entry of `vendors` that opens the host of its sanctions list; `claim`, `offramp` or `wallet` without `compliance` in `calls` or without its `COMPLIANCE_SERVICE_TOKEN` |
| No claim link, see [Claim links](#claim-links) | `claimLinks` other than `closed`; the address of the escrow |
| No payout, see [Cache](#cache) | `services.offramp` on |
| An app that is new enough | `MIN_APP_BUILD_IOS` or `MIN_APP_BUILD_ANDROID` empty |
| No way in for a test | `testPhones` on; the payment gateway for other products on |

The chart sees what is ordered and not whether it works: whether the rules close and the list of sanctions is
the right one, `helm test` and a look at `compliance` have to show.

## Claim links

A claim link sends money to somebody who is not on Ping: a program on the chain keeps it until the link is
opened. `claimLinks` says whether new links are made, for `transfer` and `wallet` at once. Links that hold
money are paid out with every word. It is no part of an order, and neither is the address of that program.

| Word | |
|---|---|
| `closed` | No new link. The default |
| `wallet` | No new link, but whoever has begun a transfer can still put its money aside |
| `open` | New links |

- **From `closed` to `wallet` to `open` and back, one word at a time, each an update of its own.** Helm
  changes the two services in no fixed order, and `transfer` opened first shows "sent" while no money has
  left. To stop new links, `wallet` is enough.
- `wallet` and `open` need the address of the program,
  `solana.networks.<network>.CLAIM_ESCROW_PROGRAM_ID`, and `claim`, `transfer` and `wallet` switched on, or the
  render stops. The chart names no address by itself. **Name it only together with images that contain Ping's
  commit `404e1320`:** older ones open claim links as soon as they see it, whatever `claimLinks` says, and those from
  before `ab92c2c6` have the address on the test network built in and open them in any case.
- **From `wallet` on there is no way back** to a chart, values or images from before, nor to a network without
  the address: a link that holds money could not be paid out.
- **On the main network the render refuses `wallet`, `open` and the address of the program.** A claim stands in
  the cache and nowhere else ([Cache](#cache)): one that is lost there leaves real money on the chain that
  nobody can claim. No value lifts this, only a chart that keeps claims in a database.

`TRUSTED_PROXY_HOPS` is `"0"` and takes nothing else: no `X-Forwarded-For` is believed. The balancer in
front of the gateway passes its own address on, not that of the caller, so everybody behind the gateway
counts as one caller, and the limits are made for that. With `"1"` they would be those of a single
person: five sign-ins in ten minutes for all customers together.

The value `"1"` comes back into the chart when the gateway passes the address on. The web server of the public
site shows it: send `curl -H 'X-Forwarded-For: 192.0.2.1' https://<host of the site>/` from an address you
know, and read the last field of that line in the log of `web`. It has to end with your own address.

## Cache

Ping keeps claims and run-time settings in the cache and nowhere else: `cache.instance`. The record that
keeps a payout from being made twice stands in the database `offramp`; the cache holds the marks that show
that this database lost one. `auth` keeps sessions and paired devices in one of its own,
`cache.authInstance`. The render refuses one name for both. So each instance is a store and needs the
profile `durable`: an append-only file on a volume, no eviction, one server. The chart cannot see the
profile of an instance; with `cache` it would lose everything at a restart.

- **The file is written once a second,** not before each answer. A server that dies can forget its last
  second, also the mark of a payout that has just gone out.
- **The render refuses the payout service on the main network.** When the cache is lost together with the
  database, or the database goes back to an older state just after a mark was lost, nothing shows that a payout
  was made, and it can go out twice. This chart makes no backup of either.
- **Losing the volume of the first loses the claims and those marks;** losing that of `auth` signs every
  user out. No backup of either exists; until one does and was restored once, move test money only. The volumes stay
  when an instance is removed.
- **Every ServiceAccount of the namespace can mount both passwords,** also those of another product of the
  Organization, and so read the sessions. Give Ping a namespace it shares with nobody before real money
  moves.
- **A new password:** raise `generatedSecrets.password.epoch` of the instance, then restart the pods of
  Ping that use it. They read the file at their start.
- **An instance that restarts keeps its data.** `transfer` and `wallet` find it again only with images that
  contain Ping's commit `ac7e86f2`: older ones give a cache up for good after 1.2 seconds, and somebody has to
  start them anew.

**What a backup must hold:** the databases `ledger`, `offramp`, `transfer` and `usersvc`, and the volume of the first
instance, all of one moment. The platform makes none by installing Ping.

## Public paths

`routes` in values.yaml lists every public path, and the test holds the same list. `ledger`,
`compliance`, `token`, `earn-vault`, `config` and `back-office` are `internalOnly`: a route to one of
them fails the render.

`/wallet/cron`, `/wallet/internal`, `/users/internal`, `/claims/internal` and `/notify/dispatch` lie
under public paths. Only the internal secret protects them.

**Every route hangs on one named listener, the encrypted one.** Without a name it would hang on the
listener for plain http as well. The chart takes `console-https-<label>` from the hosts the platform
writes for the endpoints, `<name>.<label>.<parent domain>`. A `sectionName` in `gateway.parentRefs`
wins. A host that does not lie directly under that domain fails the render unless the listener is
named. If the Gateway has no such listener, the route is not accepted and Ping is not reachable:
an Organization without a parent domain has none. Plain http is not redirected.

No two entry points share a host. The site and the claim pages lead to each other by `APP_ORIGIN` and
`SITE_ORIGIN`, which the chart fills in from `hosts`. An older image ignores them and leads to the
live installation of Ping. While the site is off or has no host, `SITE_ORIGIN` is left out, and the
privacy, terms and help pages are those of the live site.

## Back office

`services.back-office` is off by default. An order turns it on and names the group of the staff. The
platform supplies the rest: the realm, its issuer, and the registry address, because the gate is an
image that is not ours. The render stops and names what is missing.

**Turn it on only with an image that holds Ping's change 409** (pull request 409 of its repository,
not merged on 24 December 2026). The page asks its staff for the token that changes settings. An older
image sends that token to the live installation of Ping, whatever the host is; a newer one calls the
host it was opened on. The chart cannot tell the two apart: a tag is a commit and has no order. One
look can, before anybody types a token: `grep -rl 'https://api\.' /usr/share/nginx/html` inside the pod
must find nothing.

When it is on, oauth2-proxy owns its host. It sends a browser to the sign-in realm of the staff,
admits the members of `gate.allowedGroups` alone, and passes `/config` and `/admin/config` to the
config service and the rest to the page. The client is public with PKCE S256 and one exact redirect
address; [bp-sso-bridge](../../platform/sso-bridge/) registers it from the ConfigMap
`<release>-gate-sso-registration`.

**The name of the group must be the only one of its kind in the realm.** Several Organizations can
share a realm, and the token carries the short name of a group: with `staff` in two of them, the staff
of one opens the back office of the other. So the chart has no default; take a name with that of the
Organization in it, create the group in the realm and add the staff. An order without a group is
refused, because the gate would admit every user of the realm.

A change of a setting also needs the token `BACK_OFFICE_ADMIN_TOKEN`, at least 32 characters, from an
entry of `vendors` for `config`.

The realm is `gate.realm` of the chart and its issuer `gate.issuerURL`. An order that names one is
refused: where the staff of an installation is, the platform knows. bp-sso-bridge refuses the realm of
another Organization, and that of the platform to all but an internal one. The chart takes them neither
from the name of the Organization nor from `openova.identity`, the realm of customers. Several
Organizations can share a realm, so the client is named `<release>-<namespace>-<hash>`, and no two
releases share one. The bridge gives a client only to the namespace that registered it. When it refuses
a registration it says why in an Event: `kubectl describe configmap <release>-gate-sso-registration`.

## Workloads

One template makes every Deployment and its Service from `services` on top of `serviceDefaults`.

- **One pod each.** `services.<name>.replicas: 2` adds a second one, a spread over two machines and
  a disruption budget.
- **One region.** The card allows `singleton` alone: each cache instance runs once, on one volume.
- **An update stops nothing.** The new pod must be ready before the old one goes
  (`serviceDefaults.rollingUpdate`), and one that never becomes ready replaces nothing. This needs
  room for a second pod of what changes: a changed setting restarts the 14 back-end services, new
  images restart all. The quota lets in as many new pods as fit and the others wait, so an update
  passes in the end when the largest single one fits, `web-claim` with its 100m CPU. Without that room
  the old pod goes on and the update never ends: give it a smaller request, for example
  `services.web-claim.resources.requests.cpu: 50m`.
- **An update that is not ready after 15 minutes is taken back:** Flux installs the version before it
  and tries the update up to three times more. The databases do not go back: a migration that ran
  stays, which is one more reason for the rule on migrations below.
- **Two copies of a service do no harm** in that time. Two of them do something by themselves: the
  claim repair of `transfer` never makes a second claim, and `compliance` replaces the sanctions
  list in one step. `strategy: Recreate` is there for a service of which this is not true.
- **The gate stops first:** with one pod the platform's own check asks it. An update of the gate leaves
  only the back office away for a moment.
- **A cache instance that restarts** leaves the services that use it without it until it is back, and
  while that of `auth` is away nobody can sign in.
- **The images of the gate and curl are not ours.** They stand in
  [values.yaml](chart/values.yaml) and [Chart.yaml](chart/Chart.yaml) by tag and digest, and no bot of
  this repository reads them there. The team of Ping, which maintains this card, follows the security
  notices of the two projects and raises them with a change of this chart. The gate matters most: it
  stands before the staff's sign-in. v7.15.5 is the first version outside every notice its project had
  published by 24 December 2026, and the chart takes v7.15.6, which also has the newer Go.
- **`compliance` is ready once it has seen a whole sanctions list.** A new pod finds it in the cache.
  The first one loads it, so the list needs its entry in `vendors` from the start.
- **Migrations run at the start** of `ledger`, `offramp`, `transfer` and `user`, which have 300 seconds for it.
  The old pod works on meanwhile, so a migration must suit the version before it as well.
- **The root file system is read-only.** Each folder a program writes to is an `emptyDir` with a
  size limit.

`services.<name>.enabled: false` takes a service away with its public paths and its address at the
services that call it. `auth` cannot go while one of the seven that check a sign-in is on.

`services` takes the seventeen services of Ping and no other name: the render refuses an unknown one, so no
order and no values file runs a program that the rules and tests of this chart do not know.

To add a service is a change of the chart: its name in `ping.names` and in
[values.schema.json](chart/values.schema.json), an entry under `services` with its `calls` and `secrets`, a
line under `routes` if it is public, and the tables of [chart/tests/render.sh](chart/tests/render.sh).

## Payments for other products

`merchant` is the payment gateway: a shop creates a payment over `/v1`, its buyer pays with Ping, and
signed events tell the shop. It is off, no order from the catalog can turn it on, and the render
refuses it on the main network. The program and its contract live in the repository of Ping.

| It needs | Value | |
|---|---|---|
| A public name | `merchant.host` | One name for shops and buyers. Port 8081 is for `wallet` and the probes: it has a Service of its own, no route, and only the pod of `wallet` reaches it |
| Two logins of one PostgreSQL server | `merchant.database` | Two entries of `bp-postgres`, each with a login and a database. The first owns the database: only the container `migrate` mounts it, which ends before the program starts. The program enters that database with the second login, which can delete no record; the second database stays empty. That login gets its rights when the tables are made, once: a different one later gets none |
| The shops | `merchant.shops` | The program reads the list at its start, so a change starts new pods. `eventUrl` is the only thing that opens a way out, to its host on port 443. The program refuses an address inside the cluster, so a shop beside it is reached by its public name. The first `wallet` of a shop is written into the database and stays: another one for the same id stops the start, and so does one wallet for two shops |
| The shops once more | `wallet.merchants` | The list that `wallet` keeps for itself: it lets nobody pay a receiver that this list does not name. A second person writes it, nobody copies it, and the render stops when the two differ. A shop that is off needs its entry too, with the same wallet, because the program writes down the first wallet of that one as well. With a shop in it `wallet` and the gateway show each other a token of their account, for ten minutes, and check it with the public keys of the cluster, so `networkPolicy.denyOthers` has to stay on |
| Whether the app pays them | `merchant.payInApp` | `true`. With `false` `wallet` and the gateway have no way to each other: no token, no rule, no Service for port 8081, and `helm test` does not ask for one. The two lists are compared all the same. It is `false` as long as the image of one of the two does not hold these payments (that of `wallet` does when its source reads `MERCHANT_LIST_PATH`), and for no other reason |

**The birth Job makes the two secrets of a shop**, 48 letters and digits each, and nobody carries
them. The shop mounts the same paths with a SecretProviderClass of its own, key `password`:

| What | Path |
|---|---|
| The token for `Authorization: Bearer` | `mounted/data/<namespace>/shared/<release>-shop-<id>-token/e<tokenEpoch>` |
| The key that signs its events, without `whsec_` in front | `mounted/data/<namespace>/shared/<release>-shop-<id>-events/e<eventKeyEpoch>` |

Every pod of the namespace can read this tier, also the token of another shop and the login of the
owner. That is enough for test money and not for real money. The third secret, from which the ids of
all payments follow, belongs to the program alone and never changes, so it has no epoch to raise.

**When the database comes back from a backup**, turn `merchant.enabled` off first: started right away,
the program could tell a shop something else than before. The runbook of the program says what the shops
are asked and with which setting `migrate` runs, as a Job by hand, before it is turned on again.

## Network rules

Every pod is closed in both directions, but for the namespace, DNS and OpenBao as targets. Open are
the calls of `calls`, the way of each service to its cache instance, the API of the cluster for those that check a token with its
public keys (`user`, `wallet` and the payment gateway), the jobs that are on, the gate, the gateway for the
public services, and the hosts of `vendors`, by name on TCP 443.

Rules only add up, and the baseline of an Organization lets all pods of its namespace talk to each
other, those of another product too. In Cilium a deny wins over every allow, so
`networkPolicy.denyOthers` (on) takes that back with two objects:

| Object | Closes |
|---|---|
| `<release>-fence-deny` | Every pod of Ping, for every pod that is not of this release. The gateway is no pod and still reaches the public services |
| `<release>-alone-deny` | The way from the claim pages, the site and every service without database, cache and `calls` to any pod but DNS, and to the Kubernetes API |

Neither one covers the PostgreSQL server and the two caches: their pods belong to other releases. A pod of
the namespace that belongs to no release can open a connection to them, and the password keeps it out.

**To see them work on a cluster**, set `networkPolicy.testTarget` to the PostgreSQL server
(`<name>-rw:5432`) and run `helm test`. Two Pods then open connections and send nothing:

| Pod | It is | Must be closed | Must be open |
|---|---|---|---|
| `<release>-fence-test` | A pod of somebody else, by its labels | `auth`, `user`, the payment gateway | The PostgreSQL server |
| `<release>-alone-test` | A claim page, by its labels, that no Service sends a buyer to | `user`, the PostgreSQL server, the Kubernetes API | DNS |

The result is the exit code, the last line of the log and the termination message of each Pod. With
`denyOthers` off the same test wants every target open, and its last line says `WITHOUT the deny rules`:
that shows that these rules close them and nothing else does. With a shop in `wallet.merchants` turn
`merchant.enabled` off for that run, or the chart refuses it.

Both Pods stay until the next test, also after `helm uninstall`. Helm stops at the first Pod that fails,
so read the revision and the time in the last line: the other Pod may be from an earlier test.

The hosts of a service come from each enabled entry of `vendors` that names it. The name of a setting
stands there for the host in its value, so a new address in `settings` opens its own host and closes
the old one. A host inside the cluster is refused in both, by the last word of its name.

**An install on a cluster that does not serve `CiliumNetworkPolicy` is refused.** No other rule can name a
host, or open the API of the cluster for a few pods alone. A render without a cluster contains every rule.
`networkPolicy.enabled: false` takes all of them away, for a cluster whose rules somebody else writes. On the
main network it is refused, and so is `denyOthers: false` ([Real money](#real-money)).

## Jobs

Each entry of `jobs.items` asks one internal route of a service, and all are off. An installation that
asks these routes from outside stops doing so when the job here goes on.

| Job | An order can turn it on | Fails when |
|---|---|---|
| `grid-scan` | Yes | The service is away, the scan failed, or the answer does not say how it ended |
| `receive-scan` | Yes | The same |
| `cctp-rebalance` | Not yet | The service is away, or its answer says that money is stuck or a step failed |
| `treasury-check` | Not yet | The treasury of the test network holds less than 1 SOL, or its balance is unread |

The log of a run holds the part of the answer that `expect` matches and nothing else: the answer of a scan
names each person with the wallet. What a run found stands in the log of `wallet`. The two scans need images
that contain Ping's commit `215652e1`; older ones do not say how a scan ended.

The last two need the signing key of a treasury, for which there is no place yet
([Credentials](#credentials)). `treasury-check` only looks: fill the treasury by hand at
<https://faucet.solana.com>.

curl puts the secret from the mounted file into the header itself, and the awk of the same image
reads the answer: no shell, no program of ours, no secret on a command line.

## Function test

With `functionTest.enabled`, `helm test` starts one Job. It runs its Pod again until the test passes, for
seven days at the most, and stays until the next test. The Pod waits until `auth`, `claim`, `ledger`,
`transfer` and `user` say that they reach their stores, and `offramp` while the payout service is on: that
is its database, the fourth binding. Then it asks the `user` service for a phone
number nobody has: without the internal secret it must be refused, with it the answer must be
"nobody". So a wrong secret, a database that is away or a missing table is found. The test writes
nothing and needs no internet, so it says nothing about Solana or a provider.

Last it asks `user` with a token of its own account, which must be refused with 401. The token has to live as
long as was asked and to name the issuer that Ping expects (`clusterIssuer`). When one of these fails, `user`
refuses the token of `auth` as well. Nothing else shows that: `auth` goes on, and only its log says that a new
customer has no record.

With the payment gateway on, `merchant.testShop` names a shop, and a second Pod makes the first calls
of that shop by the public name, with the token from the path the shop mounts: without a token and with
a wrong one it must be refused, then it creates a payment, asks the same once more, uses its key for
another order, plays it paid, reads, refunds and lists it. It takes a bit more than a minute, because
the list holds only what is a minute old. Each run leaves one played payment, and its events go to the
`eventUrl` of that shop.
